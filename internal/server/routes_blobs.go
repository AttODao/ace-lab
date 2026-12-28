package server

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/AttODao/ace-lab/internal/blobs"
)

func (s *Server) registerBlobRoutes() {
	s.mux.HandleFunc("POST /api/v1/blobs", s.handleUploadBlob)
	s.mux.HandleFunc("GET /api/v1/blobs/{sha256}", s.handleGetBlob)
}

func normalizeUploadMIME(ct string) string {
	ct = strings.TrimSpace(ct)
	if ct == "" {
		return "application/octet-stream"
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil || mt == "" {
		return ""
	}
	return strings.ToLower(mt)
}

func isSafeInlineBlobMIME(mimeType string) bool {
	switch mimeType {
	case "image/png", "image/jpeg", "image/webp", "text/plain", "application/json", "application/pdf":
		return true
	default:
		return false
	}
}

func containsActiveMarkup(head []byte) bool {
	lower := strings.ToLower(string(head))
	return strings.Contains(lower, "<svg") ||
		strings.Contains(lower, "<html") ||
		strings.Contains(lower, "<script") ||
		strings.Contains(lower, "<!doctype html")
}

func matchesClaimedMagic(claimedMIME string, data []byte) bool {
	switch claimedMIME {
	case "image/png":
		return len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	case "image/jpeg":
		return len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff
	case "image/webp":
		return len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP"
	case "application/pdf":
		return len(data) >= 5 && string(data[:5]) == "%PDF-"
	default:
		return true
	}
}

func effectiveBlobMIMEAndDisposition(sha, storedMIME string, data []byte) (servedMIME, disposition string) {
	normMIME := normalizeUploadMIME(storedMIME)
	if normMIME == "" {
		normMIME = "application/octet-stream"
	}
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	detected := normalizeUploadMIME(http.DetectContentType(head))
	active := containsActiveMarkup(head)
	forceAttachment := !isSafeInlineBlobMIME(normMIME)

	switch normMIME {
	case "image/png", "image/jpeg", "image/webp", "application/pdf":
		if !matchesClaimedMagic(normMIME, data) || active {
			normMIME = "application/octet-stream"
			forceAttachment = true
		}
	case "image/svg+xml":
		forceAttachment = true
	default:
		if active {
			if strings.Contains(strings.ToLower(string(head)), "<svg") {
				normMIME = "image/svg+xml"
			} else if normMIME == "text/plain" || normMIME == "application/json" || detected == "text/html" {
				normMIME = "application/octet-stream"
			}
			forceAttachment = true
		} else if detected == "text/html" {
			normMIME = "application/octet-stream"
			forceAttachment = true
		}
	}

	if forceAttachment {
		ext := blobs.ExtensionForMIME(normMIME, blobs.CompressionNone)
		disposition = fmt.Sprintf(`attachment; filename="%s%s"`, sha, ext)
	}
	return normMIME, disposition
}

func (s *Server) handleUploadBlob(w http.ResponseWriter, r *http.Request) {
	if s.blobs == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "blob store not configured")
		return
	}
	mimeType := normalizeUploadMIME(r.Header.Get("Content-Type"))
	if mimeType == "" {
		writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "invalid Content-Type header")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, MaxBlobBodyBytes)
	rec, err := s.blobs.Put(r.Context(), r.Body, mimeType)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "blob exceeds 16 MiB limit")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "blob_error", err.Error())
		return
	}
	if err := s.store.RecordAttachment(r.Context(), rec, s.clock.Now().Unix()); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusCreated, map[string]any{
		"sha256":           rec.SHA256,
		"mime_type":        rec.MIMEType,
		"byte_size":        rec.ByteSize,
		"compression":      rec.Compression,
		"storage_rel_path": rec.StorageRelPath,
	})
}

func (s *Server) handleGetBlob(w http.ResponseWriter, r *http.Request) {
	if s.blobs == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "blob store not configured")
		return
	}
	sha := r.PathValue("sha256")
	if !blobs.IsBareSHA256Hex(sha) {
		writeJSONError(w, http.StatusBadRequest, "invalid_sha256", "blob identifier must match ^[0-9a-f]{64}$")
		return
	}
	mimeType, rc, err := s.openAttachmentBlob(r.Context(), sha)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeJSONError(w, http.StatusNotFound, "not_found", "blob not found")
			return
		}
		if errors.Is(err, blobs.ErrBlobNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", "blob file missing")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "blob_error", err.Error())
		return
	}
	defer func() {
		if cerr := rc.Close(); cerr != nil {
			s.reportErr(cerr)
		}
	}()

	headBuf := make([]byte, 512)
	nHead, readErr := io.ReadFull(rc, headBuf)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		writeJSONError(w, http.StatusInternalServerError, "blob_error", readErr.Error())
		return
	}
	head := headBuf[:nHead]

	normMIME, disposition := effectiveBlobMIMEAndDisposition(sha, mimeType, head)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Content-Type", normMIME)
	if disposition != "" {
		w.Header().Set("Content-Disposition", disposition)
	}
	w.WriteHeader(http.StatusOK)
	if len(head) > 0 {
		if _, werr := w.Write(head); werr != nil {
			s.reportErr(werr)
			return
		}
	}
	if readErr == nil {
		if _, cerr := io.Copy(w, rc); cerr != nil {
			s.reportErr(cerr)
		}
	}
}
