package blobs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

func TestBlobsNormalizeAndValidation(t *testing.T) {
	hex64 := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	validCases := []string{
		hex64,
		"sha256:" + hex64,
		"cas:sha256:" + hex64,
		"  " + hex64 + "\n",
	}
	for _, raw := range validCases {
		got, err := NormalizeSHA256Hex(raw)
		if err != nil {
			t.Fatalf("NormalizeSHA256Hex(%q) unexpected error: %v", raw, err)
		}
		if got != hex64 {
			t.Fatalf("NormalizeSHA256Hex(%q) = %q, want %q", raw, got, hex64)
		}
	}

	invalidCases := []string{
		"",
		"abc",
		"sha256:abc",
		"sha256:sha256:" + hex64,
		"0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF",
		"../core.db",
	}
	for _, raw := range invalidCases {
		if _, err := NormalizeSHA256Hex(raw); !errors.Is(err, ErrInvalidSHA256) {
			t.Fatalf("NormalizeSHA256Hex(%q) err = %v, want ErrInvalidSHA256", raw, err)
		}
	}

	store, err := NewStore(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if _, err := store.Get("../escape", CompressionNone); !errors.Is(err, ErrInvalidRelPath) {
		t.Fatalf("Get traversal err = %v, want ErrInvalidRelPath", err)
	}
	if err := store.Delete("../../etc/passwd"); !errors.Is(err, ErrInvalidRelPath) {
		t.Fatalf("Delete traversal err = %v, want ErrInvalidRelPath", err)
	}
}

func TestBlobsPutZstdThresholdRasterSkipAndInodePreservation(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	ctx := context.Background()

	// Exactly 16384 bytes stays uncompressed.
	exactLimit := bytes.Repeat([]byte("A"), ZstdThresholdBytes)
	recExact, err := store.PutBytes(ctx, exactLimit, "text/plain")
	if err != nil {
		t.Fatalf("PutBytes exact limit: %v", err)
	}
	if recExact.Compression != CompressionNone {
		t.Fatalf("16384B compression = %q, want %q", recExact.Compression, CompressionNone)
	}

	// 64 KiB repetitive text compresses heavily with zstd and round-trips byte-exact.
	bigText := bytes.Repeat([]byte("ace-lab-cas-compress-"), 3200)
	rec1, err := store.PutBytes(ctx, bigText, "text/plain")
	if err != nil {
		t.Fatalf("PutBytes bigText #1: %v", err)
	}
	if rec1.Compression != CompressionZstd {
		t.Fatalf("bigText compression = %q, want zstd", rec1.Compression)
	}
	if !IsBareSHA256Hex(rec1.SHA256) {
		t.Fatalf("SHA256 not bare lowercase 64-hex: %q", rec1.SHA256)
	}
	abs1, err := store.AbsPath(rec1.StorageRelPath)
	if err != nil {
		t.Fatalf("AbsPath: %v", err)
	}
	st1, err := os.Stat(abs1)
	if err != nil {
		t.Fatalf("Stat rec1: %v", err)
	}
	if st1.Size() >= 4096 {
		t.Fatalf("compressed size = %d, want < 4096", st1.Size())
	}
	sys1, ok := st1.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("expected *syscall.Stat_t")
	}

	// Second Put preserves existing inode via atomic os.Link no-overwrite.
	rec2, err := store.PutBytes(ctx, bigText, "text/plain")
	if err != nil {
		t.Fatalf("PutBytes bigText #2: %v", err)
	}
	if !rec2.Existed || rec2.SHA256 != rec1.SHA256 {
		t.Fatalf("second Put = %+v, want Existed=true sha=%s", rec2, rec1.SHA256)
	}
	st2, err := os.Stat(abs1)
	if err != nil {
		t.Fatalf("Stat rec2: %v", err)
	}
	sys2, ok := st2.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("expected *syscall.Stat_t")
	}
	if sys2.Ino != sys1.Ino {
		t.Fatalf("inode changed on duplicate Put: before=%d after=%d", sys1.Ino, sys2.Ino)
	}

	got, err := store.Get(rec1.StorageRelPath, rec1.Compression)
	if err != nil {
		t.Fatalf("Get bigText: %v", err)
	}
	if !bytes.Equal(got, bigText) {
		t.Fatalf("Get bigText content mismatch: got %d bytes, want %d bytes", len(got), len(bigText))
	}

	// 24 KiB PNG skips zstd compression.
	pngBytes := bytes.Repeat([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, 3072)
	recPNG, err := store.PutBytes(ctx, pngBytes, "image/png; charset=binary")
	if err != nil {
		t.Fatalf("PutBytes png: %v", err)
	}
	if recPNG.Compression != CompressionNone {
		t.Fatalf("PNG compression = %q, want none", recPNG.Compression)
	}
	if filepath.Ext(recPNG.StorageRelPath) != ".png" {
		t.Fatalf("PNG relpath ext = %q, want .png", recPNG.StorageRelPath)
	}

	// 20-goroutine concurrent Put of same 32 KiB payload leaves 0 tmp files and preserves 1 CAS file.
	payload32 := bytes.Repeat([]byte("concurrent-blob-payload-01234567"), 1024)
	const writers = 20
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	recs := make([]Record, writers)
	errs := make([]error, writers)
	for i := range writers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			recs[idx], errs[idx] = store.PutBytes(ctx, payload32, "text/plain")
		}(i)
	}
	close(startCh)
	wg.Wait()

	newCount := 0
	for i := range writers {
		if errs[i] != nil {
			t.Fatalf("concurrent Put[%d] err: %v", i, errs[i])
		}
		if recs[i].SHA256 != recs[0].SHA256 {
			t.Fatalf("digest mismatch: %s vs %s", recs[i].SHA256, recs[0].SHA256)
		}
		if !recs[i].Existed {
			newCount++
		}
	}
	if newCount != 1 {
		t.Fatalf("expected exactly 1 writer to create CAS file, got %d", newCount)
	}

	tmpEntries, err := os.ReadDir(filepath.Join(store.Root(), "tmp"))
	if err != nil {
		t.Fatalf("readdir tmp: %v", err)
	}
	if len(tmpEntries) != 0 {
		t.Fatalf("leftover tmp files: %v", tmpEntries)
	}
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

func TestBlobsPutFailureLeavesNoTempResidue(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	sentinel := errors.New("boom read error")
	if _, err := store.Put(context.Background(), failingReader{err: sentinel}, "text/plain"); !errors.Is(err, sentinel) {
		t.Fatalf("Put failingReader err = %v, want sentinel", err)
	}
	tmpEntries, err := os.ReadDir(filepath.Join(store.Root(), "tmp"))
	if err != nil {
		t.Fatalf("readdir tmp: %v", err)
	}
	if len(tmpEntries) != 0 {
		t.Fatalf("leftover tmp files after failed Put: %v", tmpEntries)
	}
}
