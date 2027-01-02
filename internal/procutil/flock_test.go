package procutil

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestTryAcquireExclusiveFileLockTriModal(t *testing.T) {
	t.Run("positive_acquire_contention_release_reacquire", func(t *testing.T) {
		lockPath := filepath.Join(t.TempDir(), "nested", "gc.lock")

		lk1, err := TryAcquireExclusiveFileLock(lockPath)
		if err != nil {
			t.Fatalf("first TryAcquireExclusiveFileLock(%s): %v", lockPath, err)
		}
		if lk1.Path() != filepath.Clean(lockPath) {
			t.Fatalf("lock.Path() = %q, want %q", lk1.Path(), filepath.Clean(lockPath))
		}
		if _, serr := os.Stat(lockPath); serr != nil {
			t.Fatalf("stat lockfile %s: %v", lockPath, serr)
		}

		// Negative: second non-blocking acquisition while held must fail with ErrFileLocked.
		lk2, err := TryAcquireExclusiveFileLock(lockPath)
		if !errors.Is(err, ErrFileLocked) {
			if lk2 != nil {
				if rerr := lk2.Release(); rerr != nil {
					t.Errorf("release unexpected second lock: %v", rerr)
				}
			}
			t.Fatalf("second TryAcquireExclusiveFileLock err = %v, want ErrFileLocked", err)
		}
		if lk2 != nil {
			t.Fatalf("second TryAcquireExclusiveFileLock returned non-nil lock on error")
		}

		// Release and verify idempotent double-release.
		if err := lk1.Release(); err != nil {
			t.Fatalf("first Release: %v", err)
		}
		if err := lk1.Release(); err != nil {
			t.Fatalf("second (idempotent) Release: %v", err)
		}

		// Positive: re-acquire succeeds cleanly after release.
		lk3, err := TryAcquireExclusiveFileLock(lockPath)
		if err != nil {
			t.Fatalf("re-acquire TryAcquireExclusiveFileLock: %v", err)
		}
		if err := lk3.Release(); err != nil {
			t.Fatalf("re-acquired Release: %v", err)
		}
	})

	t.Run("boundary_empty_nil_and_invalid_parent", func(t *testing.T) {
		if lk, err := TryAcquireExclusiveFileLock("   "); err == nil || lk != nil {
			t.Fatalf("empty path = (%v, %v), want (nil, error)", lk, err)
		}
		var nilLock *FileLock
		if err := nilLock.Release(); err != nil {
			t.Fatalf("nil Release: %v", err)
		}
		if got := nilLock.Path(); got != "" {
			t.Fatalf("nil Path() = %q, want empty", got)
		}

		blockerFile := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blockerFile, []byte("x"), 0o600); err != nil {
			t.Fatalf("write blocker file: %v", err)
		}
		if lk, err := TryAcquireExclusiveFileLock(filepath.Join(blockerFile, "gc.lock")); err == nil || lk != nil {
			t.Fatalf("file-as-parent = (%v, %v), want (nil, error)", lk, err)
		}
	})

	t.Run("concurrent_single_winner_and_zero_races", func(t *testing.T) {
		lockPath := filepath.Join(t.TempDir(), "concurrent.lock")
		const workers = 16
		start := make(chan struct{})
		releaseWinners := make(chan struct{})
		var winners atomic.Int32
		var lockedErrs atomic.Int32
		var otherErrs atomic.Int32

		var attemptWG sync.WaitGroup
		attemptWG.Add(workers)
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				<-start
				lk, err := TryAcquireExclusiveFileLock(lockPath)
				if err != nil {
					attemptWG.Done()
					if errors.Is(err, ErrFileLocked) {
						lockedErrs.Add(1)
					} else {
						otherErrs.Add(1)
					}
					return
				}
				winners.Add(1)
				attemptWG.Done()
				<-releaseWinners
				if rerr := lk.Release(); rerr != nil {
					otherErrs.Add(1)
				}
			}()
		}
		close(start)

		// Wait until every worker has either acquired the lock or failed with ErrFileLocked
		// before releasing the winner, deterministically guaranteeing exactly 1 winner.
		attemptWG.Wait()
		close(releaseWinners)
		wg.Wait()

		if otherErrs.Load() != 0 {
			t.Fatalf("unexpected non-ErrFileLocked errors: %d", otherErrs.Load())
		}
		if winners.Load() != 1 {
			t.Fatalf("winners = %d, want 1", winners.Load())
		}
		if int(lockedErrs.Load()) != workers-1 {
			t.Fatalf("lockedErrs = %d, want %d", lockedErrs.Load(), workers-1)
		}
	})
}
