package procutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// WriteFileAtomic writes data to a temporary file in path's directory, sets
// perm, fsyncs and closes the temp file, and atomically renames it over path.
func WriteFileAtomic(path, tmpPattern string, data []byte, perm os.FileMode) (retErr error) {
	if tmpPattern == "" {
		tmpPattern = ".ace-atomic-*.tmp"
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, tmpPattern)
	if err != nil {
		return fmt.Errorf("procutil: create temp file in %s: %w", dir, err)
	}
	tmpPath := f.Name()
	closed := false
	renamed := false
	defer func() {
		if !closed {
			if cerr := f.Close(); cerr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("procutil: close temp file %s: %w", tmpPath, cerr))
			}
		}
		if !renamed {
			if rerr := os.Remove(tmpPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				retErr = errors.Join(retErr, fmt.Errorf("procutil: remove temp file %s: %w", tmpPath, rerr))
			}
		}
	}()
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("procutil: write temp file %s: %w", tmpPath, err)
	}
	if err := f.Chmod(perm); err != nil {
		return fmt.Errorf("procutil: chmod temp file %s: %w", tmpPath, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("procutil: sync temp file %s: %w", tmpPath, err)
	}
	if err := f.Close(); err != nil {
		closed = true
		return fmt.Errorf("procutil: close temp file %s: %w", tmpPath, err)
	}
	closed = true
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("procutil: rename %s to %s: %w", tmpPath, path, err)
	}
	renamed = true
	return nil
}

// SyncDir opens dir and calls Sync to flush directory entries to disk.
func SyncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("procutil: open dir %s: %w", dir, err)
	}
	serr := f.Sync()
	cerr := f.Close()
	if serr != nil || cerr != nil {
		var sWrap, cWrap error
		if serr != nil {
			sWrap = fmt.Errorf("procutil: fsync dir %s: %w", dir, serr)
		}
		if cerr != nil {
			cWrap = fmt.Errorf("procutil: close dir %s: %w", dir, cerr)
		}
		return errors.Join(sWrap, cWrap)
	}
	return nil
}
