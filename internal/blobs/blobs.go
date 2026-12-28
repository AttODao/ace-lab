// Package blobs implements a content-addressed SHA-256 blob store with optional zstd compression
// and atomic no-overwrite publishing (os.Link + os.Remove).
package blobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/oklog/ulid/v2"
)

const (
	// ZstdThresholdBytes is the minimum payload size (strictly greater) before zstd compression applies.
	ZstdThresholdBytes = 16384

	// DefaultMaxInMemoryBlobBytes caps uncompressed bytes read into memory by Store.Get.
	DefaultMaxInMemoryBlobBytes int64 = 32 << 20

	// DefaultStaleUploadMaxAge is the age threshold for sweeping stale temp upload files on startup.
	DefaultStaleUploadMaxAge = time.Hour

	CompressionNone = "none"
	CompressionZstd = "zstd"
)

var (
	// ErrInvalidSHA256 is returned when a digest is not canonical bare 64-char lowercase hex.
	ErrInvalidSHA256 = errors.New("blobs: invalid sha256 hex")
	// ErrBlobNotFound is returned when a blob file does not exist on disk.
	ErrBlobNotFound = errors.New("blobs: not found")
	// ErrInvalidRelPath is returned when a storage relative path escapes the blob store.
	ErrInvalidRelPath = errors.New("blobs: invalid storage path")
	// ErrBlobTooLarge is returned when a blob's uncompressed size exceeds the requested read limit.
	ErrBlobTooLarge = errors.New("blobs: blob exceeds maximum read size")
)

// Record describes a stored CAS blob.
type Record struct {
	SHA256         string // canonical bare 64-char lowercase hex
	MIMEType       string
	ByteSize       int64  // uncompressed payload length in bytes
	Compression    string // CompressionNone or CompressionZstd
	StorageRelPath string // "sha256/<prefix2>/<sha256>.<ext>"
	Existed        bool   // true when an existing CAS file was preserved unchanged
}

// Store manages SHA-256 content-addressed files under a root directory.
type Store struct {
	root   string
	tmpDir string
}

// NewStore prepares <blobsDir>/sha256 and <blobsDir>/tmp, sweeps stale temp uploads, and returns a Store.
func NewStore(blobsDir string) (*Store, error) {
	if strings.TrimSpace(blobsDir) == "" {
		return nil, errors.New("blobs: empty blobs directory")
	}
	absRoot, err := filepath.Abs(blobsDir)
	if err != nil {
		return nil, fmt.Errorf("blobs: abs %s: %w", blobsDir, err)
	}
	tmpDir := filepath.Join(absRoot, "tmp")
	if err := os.MkdirAll(filepath.Join(absRoot, "sha256"), 0o700); err != nil {
		return nil, fmt.Errorf("blobs: mkdir sha256: %w", err)
	}
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return nil, fmt.Errorf("blobs: mkdir tmp: %w", err)
	}
	store := &Store{root: absRoot, tmpDir: tmpDir}
	if _, err := store.SweepStaleUploads(DefaultStaleUploadMaxAge, time.Now()); err != nil {
		return nil, err
	}
	return store, nil
}

// Root returns the absolute root directory of the blob store.
func (s *Store) Root() string {
	return s.root
}

// IsBareSHA256Hex reports whether s matches ^[0-9a-f]{64}$.
func IsBareSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// NormalizeSHA256Hex strips at most one "cas:sha256:" or "sha256:" prefix at external boundaries
// and validates that the remaining digest is bare 64-char lowercase hex.
func NormalizeSHA256Hex(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if rest, ok := strings.CutPrefix(s, "cas:sha256:"); ok {
		s = rest
	} else if rest, ok := strings.CutPrefix(s, "sha256:"); ok {
		s = rest
	}
	if !IsBareSHA256Hex(s) {
		return "", fmt.Errorf("%w: %q", ErrInvalidSHA256, raw)
	}
	return s, nil
}

// ExtensionForMIME returns the canonical storage file extension for mimeType and compression.
func ExtensionForMIME(mimeType, compression string) string {
	if compression == CompressionZstd {
		return ".zst"
	}
	base := normalizeMIME(mimeType)
	switch base {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/svg+xml":
		return ".svg"
	case "application/json":
		return ".json"
	case "text/plain":
		return ".txt"
	case "text/html":
		return ".html"
	case "application/javascript", "text/javascript":
		return ".js"
	case "text/css":
		return ".css"
	case "application/pdf":
		return ".pdf"
	default:
		return ".bin"
	}
}

func normalizeMIME(mimeType string) string {
	base, _, _ := strings.Cut(mimeType, ";")
	base = strings.ToLower(strings.TrimSpace(base))
	if base == "" {
		return "application/octet-stream"
	}
	return base
}

func shouldCompress(mimeType string) bool {
	switch normalizeMIME(mimeType) {
	case "image/png", "image/jpeg", "image/webp":
		return false
	default:
		return true
	}
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (cr ctxReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	return cr.r.Read(p)
}

// PutBytes stores data into the CAS and returns its metadata record.
func (s *Store) PutBytes(ctx context.Context, data []byte, mimeType string) (Record, error) {
	return s.Put(ctx, bytes.NewReader(data), mimeType)
}

// Put streams r into a temp file under <root>/tmp/upload-<ulid>, compresses payloads strictly
// larger than 16384 bytes with zstd (except pre-compressed raster image types), fsyncs, and
// publishes atomically via os.Link + os.Remove without overwriting existing CAS files.
func (s *Store) Put(ctx context.Context, r io.Reader, mimeType string) (rec Record, retErr error) {
	if r == nil {
		return Record{}, errors.New("blobs: nil reader")
	}
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	normMIME := normalizeMIME(mimeType)

	// Read up to ZstdThresholdBytes+1 to decide whether compression applies without buffering large streams.
	probeBuf := make([]byte, ZstdThresholdBytes+1)
	cr := ctxReader{ctx: ctx, r: r}
	nProbe, readErr := io.ReadFull(cr, probeBuf)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return Record{}, fmt.Errorf("blobs: read input: %w", readErr)
	}
	head := probeBuf[:nProbe]

	compression := CompressionNone
	if nProbe > ZstdThresholdBytes && shouldCompress(normMIME) {
		compression = CompressionZstd
	}

	tmpPath := filepath.Join(s.tmpDir, "upload-"+ulid.Make().String())
	tmpFile, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return Record{}, fmt.Errorf("blobs: create temp file: %w", err)
	}
	tmpRemoved := false
	tmpClosed := false
	defer func() {
		if !tmpClosed {
			if cerr := tmpFile.Close(); cerr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("blobs: close temp file: %w", cerr))
			}
		}
		if !tmpRemoved {
			if rerr := os.Remove(tmpPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				retErr = errors.Join(retErr, fmt.Errorf("blobs: remove temp file: %w", rerr))
			}
		}
	}()

	hasher := sha256.New()
	if _, err := hasher.Write(head); err != nil {
		return Record{}, fmt.Errorf("blobs: hash head: %w", err)
	}
	byteSize := int64(len(head))

	var dst io.Writer = tmpFile
	var zw *zstd.Encoder
	if compression == CompressionZstd {
		zw, err = zstd.NewWriter(tmpFile)
		if err != nil {
			return Record{}, fmt.Errorf("blobs: init zstd writer: %w", err)
		}
		dst = zw
	}

	if len(head) > 0 {
		if _, err := dst.Write(head); err != nil {
			if zw != nil {
				retErr = errors.Join(err, zw.Close())
				return Record{}, fmt.Errorf("blobs: write head: %w", retErr)
			}
			return Record{}, fmt.Errorf("blobs: write head: %w", err)
		}
	}

	if readErr == nil {
		copied, copyErr := io.Copy(dst, io.TeeReader(cr, hasher))
		if copyErr != nil {
			if zw != nil {
				retErr = errors.Join(copyErr, zw.Close())
				return Record{}, fmt.Errorf("blobs: stream body: %w", retErr)
			}
			return Record{}, fmt.Errorf("blobs: stream body: %w", copyErr)
		}
		byteSize += copied
	}

	if zw != nil {
		if err := zw.Close(); err != nil {
			return Record{}, fmt.Errorf("blobs: close zstd writer: %w", err)
		}
	}
	if err := tmpFile.Sync(); err != nil {
		return Record{}, fmt.Errorf("blobs: sync temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		tmpClosed = true
		return Record{}, fmt.Errorf("blobs: close temp file: %w", err)
	}
	tmpClosed = true

	digest := hex.EncodeToString(hasher.Sum(nil))
	ext := ExtensionForMIME(normMIME, compression)
	relPath := filepath.ToSlash(filepath.Join("sha256", digest[:2], digest+ext))
	dstPath := filepath.Join(s.root, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return Record{}, fmt.Errorf("blobs: mkdir bucket: %w", err)
	}

	existed := false
	if err := os.Link(tmpPath, dstPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			existed = true
		} else {
			return Record{}, fmt.Errorf("blobs: link cas file: %w", err)
		}
	}
	if !existed {
		if err := syncDir(filepath.Dir(dstPath)); err != nil {
			return Record{}, err
		}
	}

	if err := os.Remove(tmpPath); err != nil {
		return Record{}, fmt.Errorf("blobs: unlink temp file: %w", err)
	}
	tmpRemoved = true

	return Record{
		SHA256:         digest,
		MIMEType:       normMIME,
		ByteSize:       byteSize,
		Compression:    compression,
		StorageRelPath: relPath,
		Existed:        existed,
	}, nil
}

func syncDir(dirPath string) error {
	dir, err := os.Open(dirPath)
	if err != nil {
		return fmt.Errorf("blobs: open bucket dir: %w", err)
	}
	syncErr := dir.Sync()
	closeErr := dir.Close()
	if syncErr != nil {
		syncErr = fmt.Errorf("blobs: sync bucket dir: %w", syncErr)
	}
	if closeErr != nil {
		closeErr = fmt.Errorf("blobs: close bucket dir: %w", closeErr)
	}
	return errors.Join(syncErr, closeErr)
}

// SweepStaleUploads removes regular upload-* files under <root>/tmp whose ModTime is strictly
// older than now.Add(-maxAge), ignoring concurrent ErrNotExist races.
func (s *Store) SweepStaleUploads(maxAge time.Duration, now time.Time) (int, error) {
	if maxAge < 0 {
		return 0, fmt.Errorf("blobs: invalid maxAge %v", maxAge)
	}
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.Add(-maxAge)
	entries, err := os.ReadDir(s.tmpDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("blobs: read tmp dir: %w", err)
	}
	removed := 0
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "upload-") {
			continue
		}
		info, ierr := entry.Info()
		if ierr != nil {
			if errors.Is(ierr, os.ErrNotExist) {
				continue
			}
			errs = append(errs, fmt.Errorf("blobs: stat tmp %s: %w", name, ierr))
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if rerr := os.Remove(filepath.Join(s.tmpDir, name)); rerr != nil {
				if errors.Is(rerr, os.ErrNotExist) {
					continue
				}
				errs = append(errs, fmt.Errorf("blobs: remove stale tmp %s: %w", name, rerr))
				continue
			}
			removed++
		}
	}
	return removed, errors.Join(errs...)
}

// AbsPath validates relPath stays within the store root and returns its absolute path.
func (s *Store) AbsPath(relPath string) (string, error) {
	if relPath == "" || strings.ContainsRune(relPath, 0) {
		return "", fmt.Errorf("%w: %q", ErrInvalidRelPath, relPath)
	}
	cleanRel := filepath.Clean(filepath.FromSlash(relPath))
	if filepath.IsAbs(cleanRel) || cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q", ErrInvalidRelPath, relPath)
	}
	absPath := filepath.Join(s.root, cleanRel)
	relCheck, err := filepath.Rel(s.root, absPath)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q", ErrInvalidRelPath, relPath)
	}
	return absPath, nil
}

type blobReadCloser struct {
	r        io.Reader
	zr       *zstd.Decoder
	f        *os.File
	relPath  string
	once     sync.Once
	closeErr error
}

func (b *blobReadCloser) Read(p []byte) (int, error) {
	return b.r.Read(p)
}

func (b *blobReadCloser) Close() error {
	b.once.Do(func() {
		if b.zr != nil {
			b.zr.Close()
		}
		if b.f != nil {
			if cerr := b.f.Close(); cerr != nil {
				b.closeErr = fmt.Errorf("blobs: close %s: %w", b.relPath, cerr)
			}
		}
	})
	return b.closeErr
}

// OpenReader opens a streaming reader for the blob at relPath, transparently decompressing zstd
// payloads. Close is idempotent and closes both the decoder and underlying file descriptor.
func (s *Store) OpenReader(relPath, compression string) (io.ReadCloser, error) {
	absPath, err := s.AbsPath(relPath)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrBlobNotFound, relPath)
		}
		return nil, fmt.Errorf("blobs: open %s: %w", relPath, err)
	}

	switch compression {
	case CompressionNone, "":
		return &blobReadCloser{r: f, f: f, relPath: relPath}, nil
	case CompressionZstd:
		zr, zerr := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
		if zerr != nil {
			cerr := f.Close()
			return nil, errors.Join(fmt.Errorf("blobs: init zstd reader: %w", zerr), cerr)
		}
		return &blobReadCloser{r: zr, zr: zr, f: f, relPath: relPath}, nil
	default:
		cerr := f.Close()
		return nil, errors.Join(fmt.Errorf("blobs: unsupported compression %q", compression), cerr)
	}
}

// GetLimited reads and optionally decompresses the blob at relPath up to maxBytes uncompressed bytes.
// It returns ErrBlobTooLarge if the uncompressed payload exceeds maxBytes.
func (s *Store) GetLimited(relPath, compression string, maxBytes int64) (out []byte, retErr error) {
	if maxBytes <= 0 {
		return nil, fmt.Errorf("blobs: maxBytes must be positive, got %d", maxBytes)
	}
	rc, err := s.OpenReader(relPath, compression)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := rc.Close(); cerr != nil {
			retErr = errors.Join(retErr, cerr)
		}
	}()

	limit := maxBytes + 1
	if maxBytes == math.MaxInt64 {
		limit = math.MaxInt64
	}
	data, rerr := io.ReadAll(io.LimitReader(rc, limit))
	if rerr != nil {
		if compression == CompressionZstd {
			return nil, fmt.Errorf("blobs: decompress %s: %w", relPath, rerr)
		}
		return nil, fmt.Errorf("blobs: read %s: %w", relPath, rerr)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrBlobTooLarge, relPath, maxBytes)
	}
	return data, nil
}

// Get reads and optionally decompresses the blob at relPath up to DefaultMaxInMemoryBlobBytes.
func (s *Store) Get(relPath, compression string) ([]byte, error) {
	return s.GetLimited(relPath, compression, DefaultMaxInMemoryBlobBytes)
}

// Delete removes the blob file at relPath.
func (s *Store) Delete(relPath string) error {
	absPath, err := s.AbsPath(relPath)
	if err != nil {
		return err
	}
	if err := os.Remove(absPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrBlobNotFound, relPath)
		}
		return fmt.Errorf("blobs: delete %s: %w", relPath, err)
	}
	return nil
}
