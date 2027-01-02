//go:build unix

package procutil

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"syscall"
)

// ErrFileIdentityMismatch is returned when an opened file's stat identity does not
// match the pre-open FileInfo (indicating a TOCTOU swap or replacement).
var ErrFileIdentityMismatch = errors.New("procutil: file identity mismatch")

// OpenFileNoFollow opens path with syscall.O_NOFOLLOW added to flag so the kernel
// refuses to follow a symlink at the final path component.
func OpenFileNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag|syscall.O_NOFOLLOW, perm)
}

// OpenFileNoFollowReadOnly opens path read-only with syscall.O_NONBLOCK and
// syscall.O_NOFOLLOW so the kernel refuses to follow a final-component symlink
// and never blocks open(2) if a TOCTOU swap replaces the target with a FIFO.
func OpenFileNoFollowReadOnly(path string) (*os.File, error) {
	return OpenFileNoFollow(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

// VerifySameFileIdentity verifies that expected and actual describe the same
// underlying file inode via os.SameFile.
func VerifySameFileIdentity(expected, actual os.FileInfo) error {
	if expected == nil || actual == nil {
		return fmt.Errorf("%w: file info must be non-nil", ErrFileIdentityMismatch)
	}
	if !os.SameFile(expected, actual) {
		return fmt.Errorf("%w: opened file %q does not match expected inode for %q", ErrFileIdentityMismatch, actual.Name(), expected.Name())
	}
	return nil
}

// ReadFileNoFollow reads a regular file without following a final-component symlink
// and verifies via Lstat + f.Stat + VerifySameFileIdentity that the file was not
// swapped between check and open. Opening with syscall.O_NONBLOCK in addition to
// O_NOFOLLOW ensures a FIFO-swap TOCTOU between Lstat and open never blocks
// indefinitely before f.Stat checks Mode().IsRegular() and VerifySameFileIdentity.
// When maxBytes > 0, at most maxBytes are returned and truncated reports whether
// additional bytes existed. When maxBytes == 0, the entire file is read. Negative
// maxBytes is rejected.
func ReadFileNoFollow(path string, maxBytes int64) (data []byte, truncated bool, retErr error) {
	if maxBytes < 0 {
		return nil, false, fmt.Errorf("procutil: maxBytes must be >= 0 (got %d)", maxBytes)
	}
	expected, err := os.Lstat(path)
	if err != nil {
		return nil, false, err
	}
	if !expected.Mode().IsRegular() {
		return nil, false, fmt.Errorf("procutil: %q is not a regular file", path)
	}
	f, err := OpenFileNoFollowReadOnly(path)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		if cerr := f.Close(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("procutil: close %q: %w", path, cerr))
		}
	}()
	actual, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !actual.Mode().IsRegular() {
		return nil, false, fmt.Errorf("procutil: %q is not a regular file", path)
	}
	if err := VerifySameFileIdentity(expected, actual); err != nil {
		return nil, false, err
	}
	if maxBytes == 0 || maxBytes == math.MaxInt64 {
		raw, rerr := io.ReadAll(f)
		if rerr != nil {
			return nil, false, rerr
		}
		return raw, false, nil
	}
	raw, rerr := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if rerr != nil {
		return nil, false, rerr
	}
	if int64(len(raw)) > maxBytes {
		return raw[:maxBytes], true, nil
	}
	return raw, false, nil
}
