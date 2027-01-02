//go:build !unix

package procutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ErrFileLocked is returned by TryAcquireExclusiveFileLock when the target lockfile
// is already held.
var ErrFileLocked = errors.New("procutil: file lock is held")

// FileLock holds an exclusive lockfile created with O_CREATE|O_EXCL on non-Unix platforms.
type FileLock struct {
	mu   sync.Mutex
	file *os.File
	path string
}

// TryAcquireExclusiveFileLock creates path exclusively (O_CREATE|O_EXCL) on non-Unix
// platforms. If the lockfile already exists, it returns an error wrapping ErrFileLocked.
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
	f, err := os.OpenFile(cleanPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("%w: %s", ErrFileLocked, cleanPath)
		}
		return nil, fmt.Errorf("procutil: create lock file %s: %w", cleanPath, err)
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

// Release closes and removes the fallback lockfile. Release is idempotent and safe on nil.
func (l *FileLock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	f := l.file
	l.file = nil
	path := l.path
	l.mu.Unlock()
	if f == nil {
		return nil
	}
	cerr := f.Close()
	rerr := os.Remove(path)
	if errors.Is(rerr, os.ErrNotExist) {
		rerr = nil
	}
	return errors.Join(cerr, rerr)
}
