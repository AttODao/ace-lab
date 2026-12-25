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
	"os"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/oklog/ulid/v2"
)

const (
	// ZstdThresholdBytes is the minimum payload size (strictly greater) before zstd compression applies.
	ZstdThresholdBytes = 16384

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

// NewStore prepares <blobsDir>/sha256 and <blobsDir>/tmp and returns a Store.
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
	return &Store{root: absRoot, tmpDir: tmpDir}, nil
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
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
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

// Get reads and optionally decompresses the blob at relPath.
func (s *Store) Get(relPath, compression string) (out []byte, retErr error) {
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
	defer func() {
		if cerr := f.Close(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("blobs: close %s: %w", relPath, cerr))
		}
	}()

	switch compression {
	case CompressionNone, "":
		data, rerr := io.ReadAll(f)
		if rerr != nil {
			return nil, fmt.Errorf("blobs: read %s: %w", relPath, rerr)
		}
		return data, nil
	case CompressionZstd:
		zr, zerr := zstd.NewReader(f)
		if zerr != nil {
			return nil, fmt.Errorf("blobs: init zstd reader: %w", zerr)
		}
		defer zr.Close()
		data, rerr := io.ReadAll(zr)
		if rerr != nil {
			return nil, fmt.Errorf("blobs: decompress %s: %w", relPath, rerr)
		}
		return data, nil
	default:
		return nil, fmt.Errorf("blobs: unsupported compression %q", compression)
	}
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
