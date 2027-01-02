//go:build !unix

package procutil

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
)

// ErrFileIdentityMismatch is returned when an opened file's stat identity does not
// match the pre-open FileInfo (indicating a TOCTOU swap or replacement).
var ErrFileIdentityMismatch = errors.New("procutil: file identity mismatch")

// OpenFileNoFollow opens path after verifying via Lstat that the final path component
// is not a symlink, and re-verifying file identity after open when the file existed.
func OpenFileNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	expected, lerr := os.Lstat(path)
	if lerr == nil && expected.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("procutil: refusing to follow symlink %q", path)
	}
	if lerr != nil && !errors.Is(lerr, os.ErrNotExist) {
		return nil, lerr
	}
	f, err := os.OpenFile(path, flag, perm)
	if err != nil {
		return nil, err
	}
	if lerr == nil {
		actual, serr := f.Stat()
		if serr != nil {
			if cerr := f.Close(); cerr != nil {
				return nil, errors.Join(serr, cerr)
			}
			return nil, serr
		}
		if ierr := VerifySameFileIdentity(expected, actual); ierr != nil {
			if cerr := f.Close(); cerr != nil {
				return nil, errors.Join(ierr, cerr)
			}
			return nil, ierr
		}
	}
	return f, nil
}

// OpenFileNoFollowReadOnly opens path read-only without following a final-component symlink.
func OpenFileNoFollowReadOnly(path string) (*os.File, error) {
	return OpenFileNoFollow(path, os.O_RDONLY, 0)
}

// VerifySameFileIdentity verifies that expected and actual describe the same
// underlying file via os.SameFile.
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
// swapped between check and open. When maxBytes > 0, at most maxBytes are returned
// and truncated reports whether additional bytes existed. When maxBytes == 0, the
// entire file is read. Negative maxBytes is rejected.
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
