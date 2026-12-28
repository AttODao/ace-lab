package blobs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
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

func TestBlobsOpenReaderStreamingAndIdempotentClose(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	ctx := context.Background()

	// Uncompressed blob streaming with small chunks and idempotent double-Close.
	plainPayload := []byte("streaming uncompressed blob content across multiple small reads\n")
	recPlain, err := store.PutBytes(ctx, plainPayload, "text/plain")
	if err != nil {
		t.Fatalf("PutBytes plain: %v", err)
	}
	if recPlain.Compression != CompressionNone {
		t.Fatalf("plain compression = %q, want %q", recPlain.Compression, CompressionNone)
	}

	rcPlain, err := store.OpenReader(recPlain.StorageRelPath, recPlain.Compression)
	if err != nil {
		t.Fatalf("OpenReader plain: %v", err)
	}
	var gotPlain bytes.Buffer
	nPlain, err := io.CopyBuffer(&gotPlain, rcPlain, make([]byte, 7))
	if err != nil {
		t.Fatalf("CopyBuffer plain: %v", err)
	}
	if nPlain != int64(len(plainPayload)) || !bytes.Equal(gotPlain.Bytes(), plainPayload) {
		t.Fatalf("plain stream mismatch: copied=%d got=%q want=%q", nPlain, gotPlain.Bytes(), plainPayload)
	}
	if err := rcPlain.Close(); err != nil {
		t.Fatalf("first Close plain: %v", err)
	}
	if err := rcPlain.Close(); err != nil {
		t.Fatalf("second Close plain: %v", err)
	}

	// Zstd-compressed blob streaming with small chunks and idempotent double-Close.
	zstdPayload := bytes.Repeat([]byte("zstd-streaming-payload-0123456789abcdef\n"), 2000)
	recZstd, err := store.PutBytes(ctx, zstdPayload, "text/plain")
	if err != nil {
		t.Fatalf("PutBytes zstd: %v", err)
	}
	if recZstd.Compression != CompressionZstd {
		t.Fatalf("zstd compression = %q, want %q", recZstd.Compression, CompressionZstd)
	}

	rcZstd, err := store.OpenReader(recZstd.StorageRelPath, recZstd.Compression)
	if err != nil {
		t.Fatalf("OpenReader zstd: %v", err)
	}
	var gotZstd bytes.Buffer
	nZstd, err := io.CopyBuffer(&gotZstd, rcZstd, make([]byte, 256))
	if err != nil {
		t.Fatalf("CopyBuffer zstd: %v", err)
	}
	if nZstd != int64(len(zstdPayload)) || !bytes.Equal(gotZstd.Bytes(), zstdPayload) {
		t.Fatalf("zstd stream mismatch: copied=%d gotLen=%d wantLen=%d", nZstd, gotZstd.Len(), len(zstdPayload))
	}
	if err := rcZstd.Close(); err != nil {
		t.Fatalf("first Close zstd: %v", err)
	}
	if err := rcZstd.Close(); err != nil {
		t.Fatalf("second Close zstd: %v", err)
	}

	// Error paths: missing blob, traversal path, unsupported compression.
	if _, err := store.OpenReader("sha256/00/0000000000000000000000000000000000000000000000000000000000000000.txt", CompressionNone); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("OpenReader missing err = %v, want ErrBlobNotFound", err)
	}
	if _, err := store.OpenReader("../escape", CompressionNone); !errors.Is(err, ErrInvalidRelPath) {
		t.Fatalf("OpenReader traversal err = %v, want ErrInvalidRelPath", err)
	}
	if _, err := store.OpenReader(recPlain.StorageRelPath, "gzip"); err == nil {
		t.Fatalf("OpenReader unsupported compression = nil, want error")
	}
}

func TestBlobsGetLimitedZstdBombAndExactBoundary(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	ctx := context.Background()

	// Highly-compressible 256 KiB payload compresses to a tiny zstd file on disk.
	const uncompressedSize = 256 * 1024
	payload := bytes.Repeat([]byte("Z"), uncompressedSize)
	rec, err := store.PutBytes(ctx, payload, "text/plain")
	if err != nil {
		t.Fatalf("PutBytes compressible: %v", err)
	}
	if rec.Compression != CompressionZstd {
		t.Fatalf("compression = %q, want %q", rec.Compression, CompressionZstd)
	}
	if rec.ByteSize != uncompressedSize {
		t.Fatalf("ByteSize = %d, want %d", rec.ByteSize, uncompressedSize)
	}
	absPath, err := store.AbsPath(rec.StorageRelPath)
	if err != nil {
		t.Fatalf("AbsPath: %v", err)
	}
	st, err := os.Stat(absPath)
	if err != nil {
		t.Fatalf("Stat compressed blob: %v", err)
	}
	if st.Size() >= 1024 {
		t.Fatalf("compressed file size = %d, want < 1024 for highly compressible payload", st.Size())
	}

	// Limit larger than on-disk compressed size but smaller than uncompressed size must return ErrBlobTooLarge.
	if got, err := store.GetLimited(rec.StorageRelPath, rec.Compression, 4096); !errors.Is(err, ErrBlobTooLarge) || got != nil {
		t.Fatalf("GetLimited(4096) = (%d bytes, %v), want (nil, ErrBlobTooLarge)", len(got), err)
	}
	// Limit one byte below uncompressed size must return ErrBlobTooLarge.
	if got, err := store.GetLimited(rec.StorageRelPath, rec.Compression, uncompressedSize-1); !errors.Is(err, ErrBlobTooLarge) || got != nil {
		t.Fatalf("GetLimited(%d) = (%d bytes, %v), want (nil, ErrBlobTooLarge)", uncompressedSize-1, len(got), err)
	}
	// Exact boundary (len == maxBytes) must succeed with byte-exact content.
	gotExact, err := store.GetLimited(rec.StorageRelPath, rec.Compression, uncompressedSize)
	if err != nil {
		t.Fatalf("GetLimited(%d) unexpected error: %v", uncompressedSize, err)
	}
	if !bytes.Equal(gotExact, payload) {
		t.Fatalf("GetLimited exact boundary mismatch: got %d bytes, want %d bytes", len(gotExact), len(payload))
	}

	// Uncompressed exact boundary vs +1 overflow.
	plain := bytes.Repeat([]byte("P"), 1024)
	recPlain, err := store.PutBytes(ctx, plain, "text/plain")
	if err != nil {
		t.Fatalf("PutBytes plain: %v", err)
	}
	if recPlain.Compression != CompressionNone {
		t.Fatalf("plain compression = %q, want %q", recPlain.Compression, CompressionNone)
	}
	if got, err := store.GetLimited(recPlain.StorageRelPath, recPlain.Compression, 1023); !errors.Is(err, ErrBlobTooLarge) || got != nil {
		t.Fatalf("GetLimited plain(1023) = (%d bytes, %v), want (nil, ErrBlobTooLarge)", len(got), err)
	}
	gotPlain, err := store.GetLimited(recPlain.StorageRelPath, recPlain.Compression, 1024)
	if err != nil {
		t.Fatalf("GetLimited plain(1024) unexpected error: %v", err)
	}
	if !bytes.Equal(gotPlain, plain) {
		t.Fatalf("GetLimited plain exact boundary mismatch")
	}

	// Non-positive maxBytes rejected.
	if _, err := store.GetLimited(recPlain.StorageRelPath, recPlain.Compression, 0); err == nil {
		t.Fatalf("GetLimited(0) = nil, want error")
	}
}

func TestBlobsSweepStaleUploadsAndStartupSweep(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	tmpDir := filepath.Join(store.Root(), "tmp")
	refNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	maxAge := time.Hour

	writeTimedFile := func(dir, name string, modTime time.Time) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("tmp"), 0o600); err != nil {
			t.Fatalf("WriteFile(%s): %v", name, err)
		}
		if err := os.Chtimes(p, modTime, modTime); err != nil {
			t.Fatalf("Chtimes(%s): %v", name, err)
		}
		return p
	}

	stale1 := writeTimedFile(tmpDir, "upload-stale-1", refNow.Add(-2*time.Hour))
	stale2 := writeTimedFile(tmpDir, "upload-stale-2", refNow.Add(-maxAge-time.Second))
	boundary := writeTimedFile(tmpDir, "upload-boundary", refNow.Add(-maxAge))
	recent := writeTimedFile(tmpDir, "upload-recent", refNow.Add(-30*time.Minute))
	nonUpload := writeTimedFile(tmpDir, "keep-other-stale", refNow.Add(-24*time.Hour))
	uploadSubdir := filepath.Join(tmpDir, "upload-dir")
	if err := os.Mkdir(uploadSubdir, 0o700); err != nil {
		t.Fatalf("Mkdir upload-dir: %v", err)
	}
	if err := os.Chtimes(uploadSubdir, refNow.Add(-24*time.Hour), refNow.Add(-24*time.Hour)); err != nil {
		t.Fatalf("Chtimes upload-dir: %v", err)
	}

	if removed, err := store.SweepStaleUploads(-time.Second, refNow); err == nil || removed != 0 {
		t.Fatalf("SweepStaleUploads(-1s) = (%d, %v), want (0, error)", removed, err)
	}

	removed, err := store.SweepStaleUploads(maxAge, refNow)
	if err != nil {
		t.Fatalf("SweepStaleUploads: %v", err)
	}
	if removed != 2 {
		t.Fatalf("SweepStaleUploads removed = %d, want 2", removed)
	}

	for _, deleted := range []string{stale1, stale2} {
		if _, err := os.Stat(deleted); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be deleted, stat err = %v", filepath.Base(deleted), err)
		}
	}
	for _, kept := range []string{boundary, recent, nonUpload, uploadSubdir} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s to be preserved, stat err = %v", filepath.Base(kept), err)
		}
	}

	// Verify NewStore runs startup sweep automatically with DefaultStaleUploadMaxAge.
	startupRoot := filepath.Join(t.TempDir(), "blobs-startup")
	startupTmp := filepath.Join(startupRoot, "tmp")
	if err := os.MkdirAll(startupTmp, 0o700); err != nil {
		t.Fatalf("MkdirAll startupTmp: %v", err)
	}
	now := time.Now()
	startupStale := writeTimedFile(startupTmp, "upload-startup-stale", now.Add(-2*DefaultStaleUploadMaxAge))
	startupRecent := writeTimedFile(startupTmp, "upload-startup-recent", now.Add(-5*time.Minute))
	startupNonUpload := writeTimedFile(startupTmp, "other-startup-stale", now.Add(-48*time.Hour))

	if _, err := NewStore(startupRoot); err != nil {
		t.Fatalf("NewStore startup sweep: %v", err)
	}
	if _, err := os.Stat(startupStale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be deleted on NewStore startup sweep, stat err = %v", filepath.Base(startupStale), err)
	}
	for _, kept := range []string{startupRecent, startupNonUpload} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s to be preserved on NewStore startup sweep, stat err = %v", filepath.Base(kept), err)
		}
	}
}
