package gitlock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func countOpenFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	return len(entries)
}

func TestGitLockWorktreeAndRepoRefConcurrency(t *testing.T) {
	t.Run("20 goroutine mutual exclusion, cancel, and zero fd leak on repo ref lock", func(t *testing.T) {
		commonDir := filepath.Join(t.TempDir(), ".git")
		if err := os.MkdirAll(commonDir, 0o700); err != nil {
			t.Fatalf("mkdir commonDir: %v", err)
		}
		// Warm up once before FD snapshot so runtime lazy descriptors are settled.
		if err := WithRepoRefLock(context.Background(), commonDir, func() error { return nil }); err != nil {
			t.Fatalf("warmup lock failed: %v", err)
		}
		lockFile := filepath.Join(commonDir, repoRefLockFile)
		if _, err := os.Stat(lockFile); err != nil {
			t.Fatalf("expected %s to exist: %v", lockFile, err)
		}
		beforeFDs := countOpenFDs(t)

		const workers = 20
		startCh := make(chan struct{})
		var inCrit atomic.Int32
		var maxCrit atomic.Int32
		var runs atomic.Int32
		var wg sync.WaitGroup
		errCh := make(chan error, workers)

		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				err := WithRepoRefLock(context.Background(), commonDir, func() error {
					cur := inCrit.Add(1)
					for {
						prev := maxCrit.Load()
						if cur <= prev || maxCrit.CompareAndSwap(prev, cur) {
							break
						}
					}
					// Force contention via yield/compute without time.Sleep.
					runs.Add(1)
					inCrit.Add(-1)
					return nil
				})
				if err != nil {
					errCh <- err
				}
			}()
		}
		close(startCh)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("unexpected lock error: %v", err)
		}
		if maxCrit.Load() != 1 {
			t.Fatalf("max concurrent critical-section count = %d, want 1", maxCrit.Load())
		}
		if runs.Load() != workers {
			t.Fatalf("completed runs = %d, want %d", runs.Load(), workers)
		}

		// Context cancellation while lock is held must abort waiter promptly and not deadlock next caller.
		heldCh := make(chan struct{})
		releaseCh := make(chan struct{})
		var holderWG sync.WaitGroup
		holderWG.Add(1)
		holderErrCh := make(chan error, 1)
		go func() {
			defer holderWG.Done()
			holderErrCh <- WithRepoRefLock(context.Background(), commonDir, func() error {
				close(heldCh)
				<-releaseCh
				return nil
			})
		}()
		<-heldCh

		waitCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		waitErr := WithRepoRefLock(waitCtx, commonDir, func() error {
			return errors.New("canceled waiter must not enter critical section")
		})
		if !errors.Is(waitErr, context.DeadlineExceeded) {
			t.Fatalf("canceled waiter err = %v, want context.DeadlineExceeded", waitErr)
		}

		close(releaseCh)
		holderWG.Wait()
		if err := <-holderErrCh; err != nil {
			t.Fatalf("holder err = %v", err)
		}

		// Subsequent caller must acquire cleanly.
		acquired := false
		if err := WithRepoRefLock(context.Background(), commonDir, func() error {
			acquired = true
			return nil
		}); err != nil || !acquired {
			t.Fatalf("post-cancel acquire failed: acquired=%v err=%v", acquired, err)
		}

		afterFDs := countOpenFDs(t)
		if afterFDs != beforeFDs {
			t.Fatalf("FD leak detected on repo ref lock: before=%d after=%d", beforeFDs, afterFDs)
		}
	})

	t.Run("20 goroutine mutual exclusion on worktree lock with gitdir file and clean status", func(t *testing.T) {
		base := t.TempDir()
		realGitDir := filepath.Join(base, "real-git-dir")
		if err := os.MkdirAll(realGitDir, 0o700); err != nil {
			t.Fatalf("mkdir realGitDir: %v", err)
		}
		wt := filepath.Join(base, "wt")
		if err := os.MkdirAll(wt, 0o700); err != nil {
			t.Fatalf("mkdir wt: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+realGitDir+"\n"), 0o600); err != nil {
			t.Fatalf("write .git file: %v", err)
		}

		// Warm up.
		if err := WithWorktreeLock(context.Background(), wt, func() error { return nil }); err != nil {
			t.Fatalf("warmup worktree lock failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(realGitDir, worktreeLockFile)); err != nil {
			t.Fatalf("expected worktree lock inside gitdir: %v", err)
		}
		entries, err := os.ReadDir(wt)
		if err != nil {
			t.Fatalf("readdir wt: %v", err)
		}
		if len(entries) != 1 || entries[0].Name() != ".git" {
			t.Fatalf("worktree polluted by lockfile: %v", entries)
		}

		beforeFDs := countOpenFDs(t)
		const workers = 20
		startCh := make(chan struct{})
		var inCrit atomic.Int32
		var maxCrit atomic.Int32
		var runs atomic.Int32
		var wg sync.WaitGroup
		errCh := make(chan error, workers)

		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				err := WithWorktreeLock(context.Background(), wt, func() error {
					cur := inCrit.Add(1)
					for {
						prev := maxCrit.Load()
						if cur <= prev || maxCrit.CompareAndSwap(prev, cur) {
							break
						}
					}
					runs.Add(1)
					inCrit.Add(-1)
					return nil
				})
				if err != nil {
					errCh <- err
				}
			}()
		}
		close(startCh)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("unexpected worktree lock error: %v", err)
		}
		if maxCrit.Load() != 1 || runs.Load() != workers {
			t.Fatalf("maxCrit=%d runs=%d, want 1 and %d", maxCrit.Load(), runs.Load(), workers)
		}
		if afterFDs := countOpenFDs(t); afterFDs != beforeFDs {
			t.Fatalf("FD leak detected on worktree lock: before=%d after=%d", beforeFDs, afterFDs)
		}
	})

	t.Run("non-git worktree falls back cleanly without polluting directory", func(t *testing.T) {
		wt := filepath.Join(t.TempDir(), "scratch")
		if err := os.MkdirAll(wt, 0o700); err != nil {
			t.Fatalf("mkdir scratch: %v", err)
		}
		wantPath, err := resolveWorktreeLockPath(wt)
		if err != nil {
			t.Fatalf("resolveWorktreeLockPath: %v", err)
		}
		t.Cleanup(func() {
			if rerr := os.Remove(wantPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				t.Errorf("cleanup temp lockfile %s: %v", wantPath, rerr)
			}
		})
		if err := WithWorktreeLock(context.Background(), wt, func() error { return nil }); err != nil {
			t.Fatalf("WithWorktreeLock scratch: %v", err)
		}
		entries, err := os.ReadDir(wt)
		if err != nil {
			t.Fatalf("readdir scratch: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("scratch polluted: %v", entries)
		}
	})

	t.Run("rejects nil callback and precanceled context", func(t *testing.T) {
		dir := t.TempDir()
		if err := WithRepoRefLock(context.Background(), dir, nil); !errors.Is(err, ErrNilCallback) {
			t.Fatalf("nil cb err = %v, want ErrNilCallback", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := WithWorktreeLock(ctx, dir, func() error { return nil }); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled err = %v, want context.Canceled", err)
		}
	})
}
