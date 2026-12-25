// Package gitlock provides advisory flock-based serialization for git worktrees
// and shared git-common-dir ref updates.
package gitlock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	repoRefLockFile  = "ace-refs.lock"
	worktreeLockFile = "ace-worktree.lock"
	flockPollEvery   = 1 * time.Millisecond
)

// ErrNilCallback is returned when a lock helper is invoked with a nil function.
var ErrNilCallback = errors.New("gitlock: nil callback")

// WithWorktreeLock acquires an exclusive advisory flock for worktreePath and runs fn.
// If worktreePath is a git worktree, the lockfile is placed inside its gitdir so
// `git status --porcelain` stays completely clean. Otherwise a deterministic lockfile
// in os.TempDir() is used.
func WithWorktreeLock(ctx context.Context, worktreePath string, fn func() error) error {
	if fn == nil {
		return ErrNilCallback
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	lockPath, err := resolveWorktreeLockPath(worktreePath)
	if err != nil {
		return err
	}
	return withFlock(ctx, lockPath, fn)
}

// WithRepoRefLock acquires an exclusive advisory flock on <gitCommonDir>/ace-refs.lock
// and runs fn. The lockfile is persistent and never unlinked to avoid inode races.
func WithRepoRefLock(ctx context.Context, gitCommonDir string, fn func() error) error {
	if fn == nil {
		return ErrNilCallback
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(gitCommonDir) == "" {
		return errors.New("gitlock: empty git common dir")
	}
	cleanDir := filepath.Clean(gitCommonDir)
	if err := os.MkdirAll(cleanDir, 0o700); err != nil {
		return fmt.Errorf("gitlock: mkdir %s: %w", cleanDir, err)
	}
	return withFlock(ctx, filepath.Join(cleanDir, repoRefLockFile), fn)
}

// WithFileLock acquires an exclusive advisory flock on lockPath and runs fn.
// The parent directory is created if needed; the lockfile is never unlinked.
func WithFileLock(ctx context.Context, lockPath string, fn func() error) error {
	if fn == nil {
		return ErrNilCallback
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(lockPath) == "" {
		return errors.New("gitlock: empty lock path")
	}
	cleanPath := filepath.Clean(lockPath)
	if err := os.MkdirAll(filepath.Dir(cleanPath), 0o700); err != nil {
		return fmt.Errorf("gitlock: mkdir %s: %w", filepath.Dir(cleanPath), err)
	}
	return withFlock(ctx, cleanPath, fn)
}

func resolveWorktreeLockPath(worktreePath string) (string, error) {
	if strings.TrimSpace(worktreePath) == "" {
		return "", errors.New("gitlock: empty worktree path")
	}
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return "", fmt.Errorf("gitlock: abs %s: %w", worktreePath, err)
	}
	dotGit := filepath.Join(absWT, ".git")
	info, err := os.Stat(dotGit)
	if err == nil {
		if info.IsDir() {
			return filepath.Join(dotGit, worktreeLockFile), nil
		}
		if info.Mode().IsRegular() {
			data, rerr := os.ReadFile(dotGit)
			if rerr != nil {
				return "", fmt.Errorf("gitlock: read %s: %w", dotGit, rerr)
			}
			firstLine, _, _ := strings.Cut(string(data), "\n")
			firstLine = strings.TrimSpace(firstLine)
			if rawDir, ok := strings.CutPrefix(firstLine, "gitdir:"); ok {
				gitDir := strings.TrimSpace(rawDir)
				if gitDir != "" {
					if !filepath.IsAbs(gitDir) {
						gitDir = filepath.Join(absWT, gitDir)
					}
					gitDir = filepath.Clean(gitDir)
					if err := os.MkdirAll(gitDir, 0o700); err != nil {
						return "", fmt.Errorf("gitlock: mkdir gitdir %s: %w", gitDir, err)
					}
					return filepath.Join(gitDir, worktreeLockFile), nil
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("gitlock: stat %s: %w", dotGit, err)
	}

	sum := sha256.Sum256([]byte(absWT))
	return filepath.Join(os.TempDir(), "ace-lab-wtlock-"+hex.EncodeToString(sum[:8])+".lock"), nil
}

func withFlock(ctx context.Context, lockPath string, fn func() error) (retErr error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("gitlock: open %s: %w", lockPath, err)
	}
	locked := false
	defer func() {
		var unlockErr error
		if locked {
			if uerr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); uerr != nil {
				unlockErr = fmt.Errorf("gitlock: unlock %s: %w", lockPath, uerr)
			}
		}
		var closeErr error
		if cerr := f.Close(); cerr != nil {
			closeErr = fmt.Errorf("gitlock: close %s: %w", lockPath, cerr)
		}
		retErr = errors.Join(retErr, unlockErr, closeErr)
	}()

	fd := int(f.Fd())
	ticker := time.NewTicker(flockPollEvery)
	defer ticker.Stop()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			locked = true
			break
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("gitlock: flock %s: %w", lockPath, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}

	return fn()
}
