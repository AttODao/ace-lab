package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/policy"
)

const (
	// MaxFileTextReadBytes caps text/code/markdown payloads returned inline in JSON.
	MaxFileTextReadBytes int64 = 2 << 20 // 2 MiB
	// MaxFileRawReadBytes caps raw file downloads and previews served via /file/raw.
	MaxFileRawReadBytes int64 = 16 << 20 // 16 MiB
	// MaxDirListEntries bounds directory listing responses.
	MaxDirListEntries = 500
)

type sessionFileRoot struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Monogram string `json:"monogram"`
	Tone     string `json:"accent_token"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"read_only"`
}

type sessionFileEntry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	RelPath string `json:"rel_path"`
	IsDir   bool   `json:"is_dir"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mod_time"`
	Ext     string `json:"ext,omitempty"`
	Kind    string `json:"kind"`
}

func (s *Server) buildSessionFileRoots(ctx context.Context, row sessionRow) []sessionFileRoot {
	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		projMap = nil
	}
	roots := make([]sessionFileRoot, 0, 4)
	primaryLabel := "Scratch"
	primaryMono := "GN"
	primaryTone := "neutral"
	if row.PrimaryProjectID != nil && *row.PrimaryProjectID != "" {
		if pv, ok := projMap[*row.PrimaryProjectID]; ok {
			primaryLabel = pv.DisplayName
			primaryMono = pv.Monogram
			primaryTone = pv.AccentToken
		} else if pc, ok := s.projectConfigByID(*row.PrimaryProjectID); ok {
			primaryLabel = pc.DisplayName
			primaryMono = pc.Monogram
			primaryTone = pc.AccentToken
		} else {
			primaryLabel = *row.PrimaryProjectID
		}
	}
	if strings.TrimSpace(row.WorktreePath) != "" {
		roots = append(roots, sessionFileRoot{
			ID:       "worktree",
			Label:    primaryLabel,
			Monogram: primaryMono,
			Tone:     primaryTone,
			Path:     row.WorktreePath,
			ReadOnly: false,
		})
	}
	if row.LinkedProjectIDs != "" && row.LinkedProjectIDs != "[]" {
		var linkedIDs []string
		if jerr := json.Unmarshal([]byte(row.LinkedProjectIDs), &linkedIDs); jerr == nil {
			for _, lid := range linkedIDs {
				var rootPath, label, mono, tone string
				if pv, ok := projMap[lid]; ok {
					rootPath = pv.RootPath
					label = pv.DisplayName
					mono = pv.Monogram
					tone = pv.AccentToken
				} else if pc, ok := s.projectConfigByID(lid); ok {
					rootPath = pc.RootPath
					label = pc.DisplayName
					mono = pc.Monogram
					tone = pc.AccentToken
				}
				if strings.TrimSpace(rootPath) != "" {
					roots = append(roots, sessionFileRoot{
						ID:       "linked:" + lid,
						Label:    label,
						Monogram: mono,
						Tone:     tone,
						Path:     rootPath,
						ReadOnly: true,
					})
				}
			}
		}
	}
	return roots
}

func selectRootDir(roots []sessionFileRoot, rootID string) (sessionFileRoot, bool) {
	if len(roots) == 0 {
		return sessionFileRoot{}, false
	}
	rootID = strings.TrimSpace(rootID)
	if rootID == "" {
		return roots[0], true
	}
	for _, rt := range roots {
		if rt.ID == rootID {
			return rt, true
		}
	}
	return sessionFileRoot{}, false
}

func (s *Server) resolveAuthorizedSessionPath(
	pctx policy.SessionContext,
	roots []sessionFileRoot,
	rootID string,
	rawPath string,
	allowEmpty bool,
) (canonPath string, activeRoot sessionFileRoot, relPath string, status int, code string, err error) {
	rt, ok := selectRootDir(roots, rootID)
	if !ok {
		return "", sessionFileRoot{}, "", http.StatusBadRequest, "invalid_root", errors.New("unknown file root")
	}

	cleaned := strings.TrimSpace(rawPath)
	if strings.HasPrefix(strings.ToLower(cleaned), "file://") {
		if u, uerr := url.Parse(cleaned); uerr == nil && u.Path != "" {
			cleaned = u.Path
		}
	}
	if cleaned == "" {
		if !allowEmpty {
			return "", rt, "", http.StatusBadRequest, "bad_request", errors.New("path query parameter is required")
		}
		cleaned = rt.Path
	} else if !filepath.IsAbs(cleaned) {
		cleaned = filepath.Join(rt.Path, cleaned)
	}

	if perr := s.policy.CheckPathAccess(pctx, cleaned, policy.AccessRead); perr != nil {
		return "", rt, "", http.StatusForbidden, "policy_denied", perr
	}
	canon, cerr := s.policy.ResolveCanonicalPath(rt.Path, cleaned)
	if cerr != nil {
		return "", rt, "", http.StatusForbidden, "policy_denied", cerr
	}

	// Determine matching root for display-friendly relative path.
	matchedRoot := rt
	rel := canon
	for _, cand := range roots {
		canonRoot, rerr := s.policy.ResolveCanonicalPath("", cand.Path)
		if rerr != nil {
			continue
		}
		if canon == canonRoot {
			matchedRoot = cand
			rel = ""
			break
		}
		prefix := canonRoot + string(filepath.Separator)
		if strings.HasPrefix(canon, prefix) {
			matchedRoot = cand
			rel = filepath.ToSlash(strings.TrimPrefix(canon, prefix))
			break
		}
	}
	return canon, matchedRoot, rel, http.StatusOK, "", nil
}

func classifyFileExt(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".md", ".markdown", ".mdx":
		return "markdown"
	case ".html", ".htm":
		return "html"
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		return "image"
	case ".pdf":
		return "pdf"
	case ".go", ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx", ".css", ".scss",
		".json", ".toml", ".yaml", ".yml", ".xml", ".sql", ".sh", ".bash", ".zsh",
		".py", ".rs", ".c", ".h", ".cpp", ".hpp", ".java", ".nix", ".diff", ".patch",
		".txt", ".log", ".csv", ".env", ".gitignore", ".dockerfile":
		return "code"
	default:
		return "file"
	}
}

func detectFileKindAndMIME(name string, data []byte) (kind, mimeType string) {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".png":
		if matchesClaimedMagic("image/png", data) && !containsActiveMarkup(data[:minInt(len(data), 512)]) {
			return "image", "image/png"
		}
	case ".jpg", ".jpeg":
		if matchesClaimedMagic("image/jpeg", data) && !containsActiveMarkup(data[:minInt(len(data), 512)]) {
			return "image", "image/jpeg"
		}
	case ".webp":
		if matchesClaimedMagic("image/webp", data) && !containsActiveMarkup(data[:minInt(len(data), 512)]) {
			return "image", "image/webp"
		}
	case ".gif":
		if len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a") && !containsActiveMarkup(data[:minInt(len(data), 512)]) {
			return "image", "image/gif"
		}
	case ".pdf":
		if matchesClaimedMagic("application/pdf", data) {
			return "pdf", "application/pdf"
		}
	}

	isText := utf8.Valid(data) && !bytes.ContainsRune(data, 0)
	if isText {
		switch ext {
		case ".md", ".markdown", ".mdx":
			return "markdown", "text/markdown; charset=utf-8"
		case ".html", ".htm":
			return "html", "text/html; charset=utf-8"
		case ".json":
			return "code", "application/json; charset=utf-8"
		default:
			return "code", "text/plain; charset=utf-8"
		}
	}
	return "binary", "application/octet-stream"
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func sanitizeDownloadFilename(name string) string {
	base := filepath.Base(name)
	var b strings.Builder
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" || out == "." || out == ".." {
		return "download.bin"
	}
	return out
}

func (s *Server) handleListSessionFiles(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	row, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}
	pctx := s.buildPolicyContext(ctx, row)
	roots := s.buildSessionFileRoots(ctx, row)
	canonDir, activeRoot, relDir, status, code, err := s.resolveAuthorizedSessionPath(
		pctx, roots, r.URL.Query().Get("root"), r.URL.Query().Get("path"), true,
	)
	if err != nil {
		writeJSONError(w, status, code, err.Error())
		return
	}

	info, serr := os.Stat(canonDir)
	if serr != nil {
		if errors.Is(serr, os.ErrNotExist) {
			writeJSONError(w, http.StatusNotFound, "not_found", "directory not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "io_error", serr.Error())
		return
	}
	if !info.IsDir() {
		writeJSONError(w, http.StatusBadRequest, "not_a_directory", "requested path is not a directory")
		return
	}

	dirEntries, rerr := os.ReadDir(canonDir)
	if rerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "io_error", rerr.Error())
		return
	}

	entries := make([]sessionFileEntry, 0, len(dirEntries))
	truncated := false
	for _, de := range dirEntries {
		name := de.Name()
		if name == ".git" {
			continue
		}
		fullPath := filepath.Join(canonDir, name)
		if perr := s.policy.CheckPathAccess(pctx, fullPath, policy.AccessRead); perr != nil {
			continue
		}
		fi, ierr := os.Stat(fullPath)
		if ierr != nil {
			continue
		}
		entryRel := name
		if relDir != "" {
			entryRel = relDir + "/" + name
		}
		kind := "dir"
		ext := ""
		if !fi.IsDir() {
			ext = strings.ToLower(filepath.Ext(name))
			kind = classifyFileExt(name)
		}
		entries = append(entries, sessionFileEntry{
			Name:    name,
			Path:    fullPath,
			RelPath: entryRel,
			IsDir:   fi.IsDir(),
			Size:    fi.Size(),
			ModTime: fi.ModTime().Unix(),
			Ext:     ext,
			Kind:    kind,
		})
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	if len(entries) > MaxDirListEntries {
		entries = entries[:MaxDirListEntries]
		truncated = true
	}

	parentRel := ""
	if relDir != "" {
		p := filepath.ToSlash(filepath.Dir(relDir))
		if p != "." && p != "/" {
			parentRel = p
		}
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"session_id": id,
		"root":       activeRoot,
		"roots":      roots,
		"path":       canonDir,
		"rel_path":   relDir,
		"parent_rel": parentRel,
		"truncated":  truncated,
		"entries":    entries,
	})
}

func (s *Server) handleGetSessionFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	row, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}
	pctx := s.buildPolicyContext(ctx, row)
	roots := s.buildSessionFileRoots(ctx, row)
	canonPath, activeRoot, relPath, status, code, err := s.resolveAuthorizedSessionPath(
		pctx, roots, r.URL.Query().Get("root"), r.URL.Query().Get("path"), false,
	)
	if err != nil {
		writeJSONError(w, status, code, err.Error())
		return
	}

	fi, serr := os.Stat(canonPath)
	if serr != nil {
		if errors.Is(serr, os.ErrNotExist) {
			writeJSONError(w, http.StatusNotFound, "not_found", "file not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "io_error", serr.Error())
		return
	}
	if fi.IsDir() {
		writeJSONError(w, http.StatusBadRequest, "is_directory", "requested path is a directory")
		return
	}

	f, oerr := os.Open(canonPath)
	if oerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "io_error", oerr.Error())
		return
	}
	data, rerr := io.ReadAll(io.LimitReader(f, MaxFileTextReadBytes+1))
	cerr := f.Close()
	if rerr != nil || cerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "io_error", errors.Join(rerr, cerr).Error())
		return
	}
	truncated := int64(len(data)) > MaxFileTextReadBytes
	if truncated {
		data = data[:MaxFileTextReadBytes]
	}

	name := filepath.Base(canonPath)
	kind, mimeType := detectFileKindAndMIME(name, data)
	content := ""
	if kind == "markdown" || kind == "html" || kind == "code" {
		content = string(data)
	}

	baseRaw := fmt.Sprintf("/api/v1/sessions/%s/file/raw?path=%s", url.PathEscape(id), url.QueryEscape(canonPath))
	previewURL := ""
	switch kind {
	case "html":
		previewURL = baseRaw + "&mode=preview"
	case "image", "pdf":
		previewURL = baseRaw
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"session_id":  id,
		"root":        activeRoot,
		"path":        canonPath,
		"rel_path":    relPath,
		"name":        name,
		"ext":         strings.ToLower(filepath.Ext(name)),
		"size":        fi.Size(),
		"mod_time":    fi.ModTime().Unix(),
		"kind":        kind,
		"mime_type":   mimeType,
		"truncated":   truncated,
		"content":     content,
		"raw_url":     baseRaw + "&mode=download",
		"preview_url": previewURL,
	})
}

func (s *Server) handleGetSessionFileRaw(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	row, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}
	pctx := s.buildPolicyContext(ctx, row)
	roots := s.buildSessionFileRoots(ctx, row)
	canonPath, _, _, status, code, err := s.resolveAuthorizedSessionPath(
		pctx, roots, r.URL.Query().Get("root"), r.URL.Query().Get("path"), false,
	)
	if err != nil {
		writeJSONError(w, status, code, err.Error())
		return
	}

	fi, serr := os.Stat(canonPath)
	if serr != nil {
		if errors.Is(serr, os.ErrNotExist) {
			writeJSONError(w, http.StatusNotFound, "not_found", "file not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "io_error", serr.Error())
		return
	}
	if fi.IsDir() {
		writeJSONError(w, http.StatusBadRequest, "is_directory", "requested path is a directory")
		return
	}
	if fi.Size() > MaxFileRawReadBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "file_too_large", "file exceeds 16 MiB raw limit")
		return
	}

	f, oerr := os.Open(canonPath)
	if oerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "io_error", oerr.Error())
		return
	}
	data, rerr := io.ReadAll(io.LimitReader(f, MaxFileRawReadBytes+1))
	cerr := f.Close()
	if rerr != nil || cerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "io_error", errors.Join(rerr, cerr).Error())
		return
	}
	if int64(len(data)) > MaxFileRawReadBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "file_too_large", "file exceeds 16 MiB raw limit")
		return
	}

	name := filepath.Base(canonPath)
	kind, mimeType := detectFileKindAndMIME(name, data)
	mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))

	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")

	if mode == "preview" && kind == "html" {
		// Isolated opaque-origin sandbox: allows interactive self-contained HTML mocks
		// without same-origin cookies, API calls, or parent DOM access.
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data: blob:; font-src data:; connect-src 'none'; form-action 'none'")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	} else if mode != "download" && kind == "image" {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		w.Header().Set("Content-Type", mimeType)
	} else if mode != "download" && kind == "pdf" {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; object-src 'self'; frame-ancestors 'self'")
		w.Header().Set("Content-Type", mimeType)
	} else {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, sanitizeDownloadFilename(name)))
	}

	w.WriteHeader(http.StatusOK)
	if _, werr := w.Write(data); werr != nil {
		s.reportErr(werr)
	}
}
