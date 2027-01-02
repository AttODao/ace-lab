package flow

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/ship"
)

func initFlowWorktreeTestRepo(t *testing.T, repoDir string) {
	t.Helper()
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatalf("mkdir repoDir: %v", err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	if err := os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte(".env.local\n.env.secret\nconfig/*.json\nextra.local\nlink.local\n"), 0o644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".worktreeinclude"), []byte(".env.local\n.env.secret\nconfig/*.json\nlink.local\n"), 0o644); err != nil {
		t.Fatalf("write .worktreeinclude: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	runGit("add", ".gitignore", ".worktreeinclude", "README.md")
	runGit("commit", "-m", "initial")

	if err := os.MkdirAll(filepath.Join(repoDir, "config"), 0o700); err != nil {
		t.Fatalf("mkdir config: %v", err)
	}
	for rel, body := range map[string]string{
		".env.local":      "MODE=dev\n",
		".env.secret":     "TOP_SECRET=1\n",
		"config/dev.json": `{"ok":true}` + "\n",
		"extra.local":     "from-extra\n",
	} {
		if err := os.WriteFile(filepath.Join(repoDir, filepath.FromSlash(rel)), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	outside := filepath.Join(filepath.Dir(repoDir), "outside-secret.txt")
	if err := os.WriteFile(outside, []byte("outside-data\n"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(repoDir, "link.local")); err != nil {
		t.Fatalf("symlink link.local: %v", err)
	}
}

func TestFlowAllocateNodeWorktreeIncludeWiringAndRollback(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
	base, store, bus, outbox, _ := setupFlowEnv(t, clock)
	ctx := context.Background()

	repoDir := filepath.Join(base, "repo")
	initFlowWorktreeTestRepo(t, repoDir)
	wtRoot := filepath.Join(base, "worktrees")

	t.Run("positive_applies_include_with_policy_and_symlink_guards", func(t *testing.T) {
		var called bool
		provider := func(projectID, rPath, wtPath string) (*ship.WorktreeIncludeOptions, error) {
			called = true
			if projectID != "p1" || rPath != repoDir || !strings.HasPrefix(wtPath, wtRoot) {
				t.Errorf("unexpected provider args: project=%q repo=%q wt=%q", projectID, rPath, wtPath)
			}
			return &ship.WorktreeIncludeOptions{
				ExtraPatterns: []string{"extra.local"},
				Authorizer: func(p string) error {
					if filepath.Base(p) == ".env.secret" {
						return errors.New("denied by policy")
					}
					return nil
				},
			}, nil
		}
		eng, err := NewFlowEngine(store,
			WithClock(clock),
			WithWorktreesRoot(wtRoot),
			WithEventBus(bus),
			WithOutbox(outbox),
			WithWorktreeIncludeProvider(provider),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		wtPath, err := eng.allocateNodeWorktree(ctx, repoDir, "p1", "run1", "n1")
		if err != nil {
			t.Fatalf("allocateNodeWorktree: %v", err)
		}
		if !called {
			t.Fatal("expected WorktreeIncludeProvider to be invoked")
		}
		for rel, want := range map[string]string{
			".env.local":      "MODE=dev\n",
			"config/dev.json": `{"ok":true}` + "\n",
			"extra.local":     "from-extra\n",
		} {
			got, rerr := os.ReadFile(filepath.Join(wtPath, filepath.FromSlash(rel)))
			if rerr != nil {
				t.Fatalf("expected copied file %s: %v", rel, rerr)
			}
			if string(got) != want {
				t.Fatalf("copied %s = %q, want %q", rel, string(got), want)
			}
		}
		// Policy-denied file and symlink must NOT be copied.
		for _, forbidden := range []string{".env.secret", "link.local"} {
			if _, serr := os.Lstat(filepath.Join(wtPath, forbidden)); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("forbidden file %s should not exist in worktree, lstat err=%v", forbidden, serr)
			}
		}
	})

	t.Run("negative_nil_authorizer_fails_closed_and_rolls_back_worktree", func(t *testing.T) {
		eng, err := NewFlowEngine(store,
			WithClock(clock),
			WithWorktreesRoot(wtRoot),
			WithWorktreeIncludeProvider(func(_, _, _ string) (*ship.WorktreeIncludeOptions, error) {
				return &ship.WorktreeIncludeOptions{Authorizer: nil}, nil
			}),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		wtPath, err := eng.allocateNodeWorktree(ctx, repoDir, "p1", "run2", "n-fail-nil")
		if !errors.Is(err, ship.ErrWorktreeIncludeNilAuthorizer) {
			t.Fatalf("allocateNodeWorktree err = %v, want ErrWorktreeIncludeNilAuthorizer", err)
		}
		if wtPath != "" {
			t.Fatalf("expected empty wtPath on error, got %q", wtPath)
		}
		expectedDir := filepath.Join(wtRoot, "p1", "run2-n-fail-nil")
		if _, serr := os.Lstat(expectedDir); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("failed worktree dir %s was not rolled back: lstat err=%v", expectedDir, serr)
		}
	})

	t.Run("negative_provider_error_fails_closed_and_rolls_back_worktree", func(t *testing.T) {
		sentinel := errors.New("provider boom")
		eng, err := NewFlowEngine(store,
			WithClock(clock),
			WithWorktreesRoot(wtRoot),
			WithWorktreeIncludeProvider(func(_, _, _ string) (*ship.WorktreeIncludeOptions, error) {
				return nil, sentinel
			}),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		if _, err := eng.allocateNodeWorktree(ctx, repoDir, "p1", "run3", "n-fail-prov"); !errors.Is(err, sentinel) {
			t.Fatalf("allocateNodeWorktree err = %v, want %v", err, sentinel)
		}
		expectedDir := filepath.Join(wtRoot, "p1", "run3-n-fail-prov")
		if _, serr := os.Lstat(expectedDir); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("failed worktree dir %s was not rolled back: lstat err=%v", expectedDir, serr)
		}
	})

	t.Run("negative_canceled_ctx_during_include_rolls_back_worktree", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		eng, err := NewFlowEngine(store,
			WithClock(clock),
			WithWorktreesRoot(wtRoot),
			WithWorktreeIncludeProvider(func(_, _, _ string) (*ship.WorktreeIncludeOptions, error) {
				return &ship.WorktreeIncludeOptions{
					Authorizer: func(string) error {
						cancel()
						return nil
					},
				}, nil
			}),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		if _, err := eng.allocateNodeWorktree(cancelCtx, repoDir, "p1", "run4", "n-fail-cancel"); !errors.Is(err, context.Canceled) {
			t.Fatalf("allocateNodeWorktree err = %v, want context.Canceled", err)
		}
		expectedDir := filepath.Join(wtRoot, "p1", "run4-n-fail-cancel")
		if _, serr := os.Lstat(expectedDir); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("failed worktree dir %s was not rolled back under canceled ctx: lstat err=%v", expectedDir, serr)
		}
	})

	t.Run("fallback_removeall_and_prune_inside_lock_clears_metadata", func(t *testing.T) {
		eng, err := NewFlowEngine(store,
			WithClock(clock),
			WithWorktreesRoot(wtRoot),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		wtPath, err := eng.allocateNodeWorktree(ctx, repoDir, "p1", "run5", "n-corrupt-rollback")
		if err != nil {
			t.Fatalf("allocateNodeWorktree: %v", err)
		}
		// Remove .git pointer inside the worktree so git worktree remove --force fails
		// and exercises the in-lock fallback os.RemoveAll + git worktree prune path.
		if err := os.Remove(filepath.Join(wtPath, ".git")); err != nil {
			t.Fatalf("remove worktree .git pointer: %v", err)
		}
		gitCommonDir := filepath.Join(repoDir, ".git")
		if err := cleanupFailedFlowWorktree(ctx, repoDir, gitCommonDir, wtPath); err != nil {
			t.Fatalf("cleanupFailedFlowWorktree fallback err = %v, want nil", err)
		}
		if _, serr := os.Lstat(wtPath); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("corrupted worktree dir %s still exists after fallback cleanup: %v", wtPath, serr)
		}
		metaDir := filepath.Join(gitCommonDir, "worktrees", filepath.Base(wtPath))
		if _, serr := os.Lstat(metaDir); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("leaked .git/worktrees metadata %s after fallback cleanup: %v", metaDir, serr)
		}
		out, lerr := exec.Command("git", "-C", repoDir, "worktree", "list", "--porcelain").CombinedOutput()
		if lerr != nil {
			t.Fatalf("git worktree list: %v: %s", lerr, string(out))
		}
		if strings.Contains(string(out), filepath.Base(wtPath)) {
			t.Fatalf("worktree list still references pruned worktree %s:\n%s", wtPath, string(out))
		}
	})
}
