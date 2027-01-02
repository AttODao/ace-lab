//go:build unix

package procutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// ErrFileLocked is returned by TryAcquireExclusiveFileLock when another process or
// handle already holds the exclusive advisory flock on the target path.
var ErrFileLocked = errors.New("procutil: file lock is held")

// FileLock holds an acquired exclusive non-blocking advisory flock.
// The lock file itself is intentionally left on disk on Release to avoid inode races.
type FileLock struct {
	mu   sync.Mutex
	file *os.File
	path string
}

// TryAcquireExclusiveFileLock opens or creates path (creating parent directories as
// needed) and attempts a non-blocking exclusive advisory flock (LOCK_EX|LOCK_NB).
// If the lock is already held, it returns an error wrapping ErrFileLocked.
func TryAcquireExclusiveFileLock(path string) (*FileLock, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, errors.New("procutil: lock path is required")
	}
	cleanPath := filepath.Clean(trimmed)
	if dir := filepath.Dir(cleanPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("procutil: mkdir lock parent %s: %w", dir, err)
		}
	}
	f, err := os.OpenFile(cleanPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("procutil: open lock file %s: %w", cleanPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		cerr := f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errors.Join(fmt.Errorf("%w: %s", ErrFileLocked, cleanPath), cerr)
		}
		return nil, errors.Join(fmt.Errorf("procutil: flock %s: %w", cleanPath, err), cerr)
	}
	return &FileLock{file: f, path: cleanPath}, nil
}

// Path returns the cleaned filesystem path of the lockfile.
func (l *FileLock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Release unlocks and closes the underlying file handle. Release is idempotent and
// safe to call on a nil receiver. The lockfile is left on disk to avoid inode races.
func (l *FileLock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	f := l.file
	l.file = nil
	l.mu.Unlock()
	if f == nil {
		return nil
	}
	uerr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	cerr := f.Close()
	return errors.Join(uerr, cerr)
}
