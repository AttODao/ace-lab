package procutil_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/procutil"
)

func TestOpenFileNoFollowTriModal(t *testing.T) {
	dir := t.TempDir()
	regularPath := filepath.Join(dir, "regular.txt")
	if err := os.WriteFile(regularPath, []byte("hello world"), 0o600); err != nil {
		t.Fatalf("write regular file: %v", err)
	}
	linkPath := filepath.Join(dir, "link.txt")
	if err := os.Symlink(regularPath, linkPath); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	danglingPath := filepath.Join(dir, "dangling.txt")
	if err := os.Symlink(filepath.Join(dir, "missing.txt"), danglingPath); err != nil {
		t.Fatalf("create dangling symlink: %v", err)
	}

	t.Run("positive_regular_file", func(t *testing.T) {
		f, err := procutil.OpenFileNoFollow(regularPath, os.O_RDONLY, 0)
		if err != nil {
			t.Fatalf("OpenFileNoFollow(regular) error = %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close regular file: %v", err)
		}
	})

	t.Run("negative_symlink_rejected", func(t *testing.T) {
		f, err := procutil.OpenFileNoFollow(linkPath, os.O_RDONLY, 0)
		if err == nil {
			if cerr := f.Close(); cerr != nil {
				t.Errorf("close unexpected file: %v", cerr)
			}
			t.Fatal("OpenFileNoFollow(symlink) succeeded, want error")
		}
		if runtime.GOOS == "linux" || runtime.GOOS == "darwin" || runtime.GOOS == "freebsd" {
			if !errors.Is(err, syscall.ELOOP) {
				t.Fatalf("OpenFileNoFollow(symlink) err = %v, want syscall.ELOOP", err)
			}
		}
	})

	t.Run("negative_dangling_symlink_create_rejected_zero_side_effects", func(t *testing.T) {
		target := filepath.Join(dir, "missing.txt")
		f, err := procutil.OpenFileNoFollow(danglingPath, os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			if cerr := f.Close(); cerr != nil {
				t.Errorf("close unexpected file: %v", cerr)
			}
			t.Fatal("OpenFileNoFollow(dangling symlink, O_CREATE) succeeded, want error")
		}
		if _, statErr := os.Lstat(target); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("dangling symlink target side-effect check: statErr = %v, want ErrNotExist", statErr)
		}
	})

	t.Run("boundary_nonexistent_file", func(t *testing.T) {
		f, err := procutil.OpenFileNoFollow(filepath.Join(dir, "does-not-exist.txt"), os.O_RDONLY, 0)
		if !errors.Is(err, os.ErrNotExist) {
			if f != nil {
				if cerr := f.Close(); cerr != nil {
					t.Errorf("close unexpected file: %v", cerr)
				}
			}
			t.Fatalf("OpenFileNoFollow(missing) err = %v, want os.ErrNotExist", err)
		}
	})
}

func TestVerifySameFileIdentityTriModal(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "a.txt")
	pathB := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(pathA, []byte("alpha"), 0o600); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	if err := os.WriteFile(pathB, []byte("beta"), 0o600); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}

	infoA1, err := os.Lstat(pathA)
	if err != nil {
		t.Fatalf("lstat a.txt: %v", err)
	}
	fA, err := procutil.OpenFileNoFollow(pathA, os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("open a.txt: %v", err)
	}
	infoA2, err := fA.Stat()
	if err != nil {
		if cerr := fA.Close(); cerr != nil {
			t.Errorf("close a.txt: %v", cerr)
		}
		t.Fatalf("fstat a.txt: %v", err)
	}
	if err := fA.Close(); err != nil {
		t.Fatalf("close a.txt: %v", err)
	}
	infoB, err := os.Lstat(pathB)
	if err != nil {
		t.Fatalf("lstat b.txt: %v", err)
	}

	if err := procutil.VerifySameFileIdentity(infoA1, infoA2); err != nil {
		t.Fatalf("VerifySameFileIdentity(same inode) = %v, want nil", err)
	}
	if err := procutil.VerifySameFileIdentity(infoA1, infoB); !errors.Is(err, procutil.ErrFileIdentityMismatch) {
		t.Fatalf("VerifySameFileIdentity(different inodes) = %v, want ErrFileIdentityMismatch", err)
	}
	if err := procutil.VerifySameFileIdentity(nil, infoA2); !errors.Is(err, procutil.ErrFileIdentityMismatch) {
		t.Fatalf("VerifySameFileIdentity(nil, actual) = %v, want ErrFileIdentityMismatch", err)
	}
	if err := procutil.VerifySameFileIdentity(infoA1, nil); !errors.Is(err, procutil.ErrFileIdentityMismatch) {
		t.Fatalf("VerifySameFileIdentity(expected, nil) = %v, want ErrFileIdentityMismatch", err)
	}
}

func TestReadFileNoFollowTriModal(t *testing.T) {
	dir := t.TempDir()
	regularPath := filepath.Join(dir, "payload.txt")
	payload := []byte("0123456789abcdef")
	if err := os.WriteFile(regularPath, payload, 0o600); err != nil {
		t.Fatalf("write payload.txt: %v", err)
	}
	linkPath := filepath.Join(dir, "payload-link.txt")
	if err := os.Symlink(regularPath, linkPath); err != nil {
		t.Fatalf("symlink payload-link.txt: %v", err)
	}
	subDir := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}

	t.Run("positive_unlimited_read", func(t *testing.T) {
		got, trunc, err := procutil.ReadFileNoFollow(regularPath, 0)
		if err != nil {
			t.Fatalf("ReadFileNoFollow(unlimited) err = %v", err)
		}
		if trunc {
			t.Fatal("ReadFileNoFollow(unlimited) truncated = true, want false")
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("ReadFileNoFollow(unlimited) = %q, want %q", got, payload)
		}
	})

	t.Run("boundary_exact_max_bytes_not_truncated", func(t *testing.T) {
		got, trunc, err := procutil.ReadFileNoFollow(regularPath, int64(len(payload)))
		if err != nil {
			t.Fatalf("ReadFileNoFollow(exact) err = %v", err)
		}
		if trunc {
			t.Fatal("ReadFileNoFollow(exact) truncated = true, want false")
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("ReadFileNoFollow(exact) = %q, want %q", got, payload)
		}
	})

	t.Run("boundary_capped_truncates_cleanly", func(t *testing.T) {
		got, trunc, err := procutil.ReadFileNoFollow(regularPath, 5)
		if err != nil {
			t.Fatalf("ReadFileNoFollow(5) err = %v", err)
		}
		if !trunc {
			t.Fatal("ReadFileNoFollow(5) truncated = false, want true")
		}
		if !bytes.Equal(got, []byte("01234")) {
			t.Fatalf("ReadFileNoFollow(5) = %q, want %q", got, "01234")
		}
	})

	t.Run("negative_symlink_rejected", func(t *testing.T) {
		got, trunc, err := procutil.ReadFileNoFollow(linkPath, 0)
		if err == nil {
			t.Fatalf("ReadFileNoFollow(symlink) = %q, want error", got)
		}
		if trunc || len(got) != 0 {
			t.Fatalf("ReadFileNoFollow(symlink) leaked data=%q trunc=%v", got, trunc)
		}
	})

	t.Run("negative_directory_rejected", func(t *testing.T) {
		got, trunc, err := procutil.ReadFileNoFollow(subDir, 0)
		if err == nil {
			t.Fatalf("ReadFileNoFollow(dir) = %q, want error", got)
		}
		if trunc || len(got) != 0 {
			t.Fatalf("ReadFileNoFollow(dir) leaked data=%q trunc=%v", got, trunc)
		}
	})

	t.Run("negative_negative_max_bytes", func(t *testing.T) {
		got, trunc, err := procutil.ReadFileNoFollow(regularPath, -1)
		if err == nil {
			t.Fatalf("ReadFileNoFollow(-1) = %q, want error", got)
		}
		if trunc || len(got) != 0 {
			t.Fatalf("ReadFileNoFollow(-1) leaked data=%q trunc=%v", got, trunc)
		}
	})

	t.Run("negative_fifo_rejected_without_blocking", func(t *testing.T) {
		fifoPath := filepath.Join(dir, "pipe.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo %q: %v", fifoPath, err)
		}
		type result struct {
			data  []byte
			trunc bool
			err   error
		}
		done := make(chan result, 1)
		go func() {
			data, trunc, err := procutil.ReadFileNoFollow(fifoPath, 0)
			done <- result{data: data, trunc: trunc, err: err}
		}()
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case res := <-done:
			if res.err == nil {
				t.Fatalf("ReadFileNoFollow(fifo) = %q, want error", res.data)
			}
			if res.trunc || len(res.data) != 0 {
				t.Fatalf("ReadFileNoFollow(fifo) leaked data=%q trunc=%v", res.data, res.trunc)
			}
		case <-timer.C:
			t.Fatal("ReadFileNoFollow(fifo) blocked on FIFO open")
		}
	})

	t.Run("negative_fifo_swap_toctou_never_blocks", func(t *testing.T) {
		regSrc := filepath.Join(dir, "swap-reg.txt")
		if err := os.WriteFile(regSrc, payload, 0o600); err != nil {
			t.Fatalf("write swap-reg.txt: %v", err)
		}
		fifoSrc := filepath.Join(dir, "swap-pipe.fifo")
		if err := syscall.Mkfifo(fifoSrc, 0o600); err != nil {
			t.Fatalf("mkfifo swap-pipe.fifo: %v", err)
		}
		target := filepath.Join(dir, "swap-target")
		if err := os.Link(regSrc, target); err != nil {
			t.Fatalf("link initial swap-target: %v", err)
		}

		stop := make(chan struct{})
		swapErrCh := make(chan error, 1)
		go func() {
			tmp := filepath.Join(dir, "swap-tmp")
			useFIFO := true
			for {
				select {
				case <-stop:
					swapErrCh <- nil
					return
				default:
				}
				if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
					swapErrCh <- err
					return
				}
				src := regSrc
				if useFIFO {
					src = fifoSrc
				}
				useFIFO = !useFIFO
				if err := os.Link(src, tmp); err != nil {
					swapErrCh <- err
					return
				}
				if err := os.Rename(tmp, target); err != nil {
					swapErrCh <- err
					return
				}
			}
		}()

		done := make(chan error, 1)
		go func() {
			for i := 0; i < 200; i++ {
				got, trunc, err := procutil.ReadFileNoFollow(target, 0)
				if err == nil {
					if trunc || !bytes.Equal(got, payload) {
						done <- errors.New("unexpected payload or truncation during FIFO swap")
						return
					}
				} else if trunc || len(got) != 0 {
					done <- errors.New("leaked data on rejected FIFO swap read")
					return
				}
			}
			done <- nil
		}()

		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		var readErr error
		select {
		case readErr = <-done:
		case <-timer.C:
			close(stop)
			t.Fatal("ReadFileNoFollow blocked during concurrent regular/FIFO swap TOCTOU")
		}
		close(stop)
		if swapErr := <-swapErrCh; swapErr != nil {
			t.Fatalf("swapper error: %v", swapErr)
		}
		if readErr != nil {
			t.Fatalf("ReadFileNoFollow swap check failed: %v", readErr)
		}
	})
}
