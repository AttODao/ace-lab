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

// ExpandHomePath expands a leading "~" or "~/" using HOME (or os.UserHomeDir).
func ExpandHomePath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if trimmed != "~" && !strings.HasPrefix(trimmed, "~/") {
		return filepath.Clean(trimmed)
	}
	home := strings.TrimSpace(os.Getenv("HOME"))
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = strings.TrimSpace(h)
		}
	}
	if home == "" {
		return filepath.Clean(trimmed)
	}
	if trimmed == "~" {
		return filepath.Clean(home)
	}
	return filepath.Clean(filepath.Join(home, trimmed[2:]))
}

var unsafeCachePruneRoots = map[string]bool{
	"/":          true,
	"/bin":       true,
	"/boot":      true,
	"/dev":       true,
	"/etc":       true,
	"/home":      true,
	"/lib":       true,
	"/lib64":     true,
	"/nix":       true,
	"/nix/store": true,
	"/opt":       true,
	"/proc":      true,
	"/root":      true,
	"/run":       true,
	"/sbin":      true,
	"/sys":       true,
	"/tmp":       true,
	"/usr":       true,
	"/Users":     true,
	"/var":       true,
	"/var/lib":   true,
	"/var/tmp":   true,
}

// IsUnsafeCachePruneRoot reports whether dir is a system/mount root or user home directory
// that must never be pruned directly.
func IsUnsafeCachePruneRoot(dir string) bool {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." || clean == ".." {
		return true
	}
	if unsafeCachePruneRoots[clean] {
		return true
	}
	if home := strings.TrimSpace(os.Getenv("HOME")); home != "" && clean == filepath.Clean(home) {
		return true
	}
	return false
}

func isLockFileName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return lower == "lock" || strings.HasSuffix(lower, ".lock")
}

// PruneCacheDir recursively removes expired regular files (older than maxAge) under cacheDir
// without following symlinks, skipping lockfiles, and pruning empty subdirectories below cacheDir
// while preserving cacheDir itself.
func PruneCacheDir(cacheDir string, maxAge time.Duration, now time.Time) (int, int64, error) {
	trimmed := ExpandHomePath(cacheDir)
	if trimmed == "" || maxAge <= 0 {
		return 0, 0, nil
	}
	if IsUnsafeCachePruneRoot(trimmed) {
		return 0, 0, fmt.Errorf("procutil: refusing unsafe cache prune root %s", trimmed)
	}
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

	return pruneCacheSubtree(trimmed, maxAge, now)
}

func pruneCacheSubtree(dir string, maxAge time.Duration, now time.Time) (int, int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("procutil: read cache dir %s: %w", dir, err)
	}

	prunedFiles := 0
	var prunedBytes int64
	var errs []error

	for _, entry := range entries {
		name := entry.Name()
		entryPath := filepath.Join(dir, name)
		st, stErr := os.Lstat(entryPath)
		if stErr != nil {
			if errors.Is(stErr, os.ErrNotExist) {
				continue
			}
			errs = append(errs, fmt.Errorf("procutil: lstat cache entry %s: %w", entryPath, stErr))
			continue
		}
		if st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if st.IsDir() {
			subFiles, subBytes, subErr := pruneCacheSubtree(entryPath, maxAge, now)
			prunedFiles += subFiles
			prunedBytes += subBytes
			if subErr != nil {
				errs = append(errs, subErr)
			}
			rem, rErr := os.ReadDir(entryPath)
			if rErr == nil && len(rem) == 0 && (subFiles > 0 || now.Sub(st.ModTime()) > maxAge) {
				if rmErr := os.Remove(entryPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					errs = append(errs, fmt.Errorf("procutil: remove empty cache dir %s: %w", entryPath, rmErr))
				}
			}
			continue
		}
		if !st.Mode().IsRegular() || isLockFileName(name) {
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
	return prunedFiles, prunedBytes, errors.Join(errs...)
}

// PruneOrphanSubdirs removes direct child directories (or files) under rootDir whose names
// are absent from liveNames and whose newest descendant modification time is strictly older
// than maxAge. Symlinks and hidden entries are skipped; read-only directory trees are made
// writable prior to removal.
func PruneOrphanSubdirs(rootDir string, liveNames map[string]bool, maxAge time.Duration, now time.Time) (int, int64, error) {
	trimmed := filepath.Clean(strings.TrimSpace(rootDir))
	if trimmed == "" || maxAge <= 0 {
		return 0, 0, nil
	}
	if IsUnsafeCachePruneRoot(trimmed) {
		return 0, 0, fmt.Errorf("procutil: refusing unsafe orphan prune root %s", trimmed)
	}
	if now.IsZero() {
		now = time.Now()
	}

	rootInfo, err := os.Lstat(trimmed)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("procutil: lstat orphan root %s: %w", trimmed, err)
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return 0, 0, nil
	}

	entries, err := os.ReadDir(trimmed)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("procutil: read orphan root %s: %w", trimmed, err)
	}

	pruned := 0
	var prunedBytes int64
	var errs []error

	for _, entry := range entries {
		name := entry.Name()
		if name == "" || name == "." || name == ".." || strings.HasPrefix(name, ".") {
			continue
		}
		if liveNames != nil && liveNames[name] {
			continue
		}
		childPath := filepath.Join(trimmed, name)
		st, stErr := os.Lstat(childPath)
		if stErr != nil {
			if errors.Is(stErr, os.ErrNotExist) {
				continue
			}
			errs = append(errs, fmt.Errorf("procutil: lstat orphan candidate %s: %w", childPath, stErr))
			continue
		}
		if st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if st.IsDir() {
			newest, sizeBytes, scanErr := scanSubtreeAgeAndBytes(childPath, st.ModTime())
			if scanErr != nil {
				errs = append(errs, scanErr)
				continue
			}
			if now.Sub(newest) <= maxAge {
				continue
			}
			if err := removeTreeRelaxingPerms(childPath); err != nil {
				errs = append(errs, fmt.Errorf("procutil: remove orphan dir %s: %w", childPath, err))
				continue
			}
			pruned++
			prunedBytes += sizeBytes
			continue
		}
		if st.Mode().IsRegular() && !isLockFileName(name) && now.Sub(st.ModTime()) > maxAge {
			if rmErr := os.Remove(childPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("procutil: remove orphan file %s: %w", childPath, rmErr))
				continue
			}
			pruned++
			prunedBytes += st.Size()
		}
	}

	return pruned, prunedBytes, errors.Join(errs...)
}

// SubtreeAgeAndBytes inspects target (without following symlinks) and returns its
// newest modification time and total regular-file bytes across the subtree.
func SubtreeAgeAndBytes(target string) (time.Time, int64, error) {
	st, err := os.Lstat(target)
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("procutil: lstat %s: %w", target, err)
	}
	newest := st.ModTime()
	if st.Mode()&os.ModeSymlink != 0 {
		return newest, 0, nil
	}
	if !st.IsDir() {
		if st.Mode().IsRegular() {
			return newest, st.Size(), nil
		}
		return newest, 0, nil
	}
	return scanSubtreeAgeAndBytes(target, newest)
}

func scanSubtreeAgeAndBytes(dir string, newest time.Time) (time.Time, int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return newest, 0, nil
		}
		return newest, 0, fmt.Errorf("procutil: read orphan subtree %s: %w", dir, err)
	}
	var totalBytes int64
	for _, entry := range entries {
		p := filepath.Join(dir, entry.Name())
		st, stErr := os.Lstat(p)
		if stErr != nil {
			if errors.Is(stErr, os.ErrNotExist) {
				continue
			}
			return newest, totalBytes, fmt.Errorf("procutil: lstat orphan subtree entry %s: %w", p, stErr)
		}
		if st.ModTime().After(newest) {
			newest = st.ModTime()
		}
		if st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if st.IsDir() {
			subNewest, subBytes, subErr := scanSubtreeAgeAndBytes(p, newest)
			if subErr != nil {
				return newest, totalBytes, subErr
			}
			if subNewest.After(newest) {
				newest = subNewest
			}
			totalBytes += subBytes
		} else if st.Mode().IsRegular() {
			totalBytes += st.Size()
		}
	}
	return newest, totalBytes, nil
}

// RemoveTreeRelaxingPerms removes target recursively, relaxing read-only directory
// permissions along the way without following symlinks.
func RemoveTreeRelaxingPerms(target string) error {
	return removeTreeRelaxingPerms(target)
}

func removeTreeRelaxingPerms(target string) error {
	if err := os.Chmod(target, 0o700); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		p := filepath.Join(target, entry.Name())
		st, stErr := os.Lstat(p)
		if stErr != nil {
			if errors.Is(stErr, os.ErrNotExist) {
				continue
			}
			return stErr
		}
		if st.Mode()&os.ModeSymlink == 0 && st.IsDir() {
			if err := removeTreeRelaxingPerms(p); err != nil {
				return err
			}
		}
	}
	return os.RemoveAll(target)
}
