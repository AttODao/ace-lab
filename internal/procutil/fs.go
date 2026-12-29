package procutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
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

// SystemPressure reports host memory, disk, load average, and CPU count telemetry.
type SystemPressure struct {
	MemAvailableBytes uint64  `json:"mem_available_bytes"`
	DiskFreeBytes     uint64  `json:"disk_free_bytes"`
	LoadAvg1          float64 `json:"load_avg_1"`
	CPUs              int     `json:"cpus"`
}

// PruneGoBuildCache removes expired regular cache files from 2-hex-digit
// bucket directories under cacheDir without following symlinks or touching
// non-hex metadata entries.
func PruneGoBuildCache(cacheDir string, maxAge time.Duration, now time.Time) (int, int64, error) {
	trimmed := strings.TrimSpace(cacheDir)
	if trimmed == "" || maxAge <= 0 {
		return 0, 0, nil
	}
	trimmed = filepath.Clean(trimmed)
	if now.IsZero() {
		now = time.Now()
	}

	info, err := os.Lstat(trimmed)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("procutil: lstat cache dir %s: %w", trimmed, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return 0, 0, nil
	}

	buckets, err := os.ReadDir(trimmed)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("procutil: read cache dir %s: %w", trimmed, err)
	}

	prunedFiles := 0
	var prunedBytes int64
	var errs []error

	for _, bucket := range buckets {
		name := bucket.Name()
		if !isLowerHexPair(name) {
			continue
		}
		bucketPath := filepath.Join(trimmed, name)
		bInfo, bErr := os.Lstat(bucketPath)
		if bErr != nil {
			if errors.Is(bErr, os.ErrNotExist) {
				continue
			}
			errs = append(errs, fmt.Errorf("procutil: lstat cache bucket %s: %w", bucketPath, bErr))
			continue
		}
		if bInfo.Mode()&os.ModeSymlink != 0 || !bInfo.IsDir() {
			continue
		}

		entries, rErr := os.ReadDir(bucketPath)
		if rErr != nil {
			if errors.Is(rErr, os.ErrNotExist) {
				continue
			}
			errs = append(errs, fmt.Errorf("procutil: read cache bucket %s: %w", bucketPath, rErr))
			continue
		}

		for _, entry := range entries {
			entryPath := filepath.Join(bucketPath, entry.Name())
			st, stErr := os.Lstat(entryPath)
			if stErr != nil {
				if errors.Is(stErr, os.ErrNotExist) {
					continue
				}
				errs = append(errs, fmt.Errorf("procutil: lstat cache entry %s: %w", entryPath, stErr))
				continue
			}
			if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
				continue
			}
			if now.Sub(st.ModTime()) > maxAge {
				if rmErr := os.Remove(entryPath); rmErr != nil {
					if errors.Is(rmErr, os.ErrNotExist) {
						continue
					}
					errs = append(errs, fmt.Errorf("procutil: remove cache entry %s: %w", entryPath, rmErr))
					continue
				}
				prunedFiles++
				prunedBytes += st.Size()
			}
		}
	}

	return prunedFiles, prunedBytes, errors.Join(errs...)
}

func isLowerHexPair(name string) bool {
	if len(name) != 2 {
		return false
	}
	return isLowerHexDigit(name[0]) && isLowerHexDigit(name[1])
}

func isLowerHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')
}
