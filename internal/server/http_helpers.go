package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/coder/websocket"
)

func normalizeOrigin(raw string) (string, string, bool) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return "", "", false
	}
	if strings.ContainsAny(raw, "*?[]\\#") {
		return "", "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Hostname() == "" || u.User != nil ||
		u.ForceQuery || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || (u.RawPath != "" && u.RawPath != "/") {
		return "", "", false
	}
	host := strings.ToLower(u.Host)
	return scheme + "://" + host, host, true
}

func normalizeAllowedOrigins(origins []string) (map[string]struct{}, []string) {
	if len(origins) == 0 {
		return nil, nil
	}
	allowed := make(map[string]struct{}, len(origins))
	patterns := make([]string, 0, len(origins))
	for _, raw := range origins {
		key, _, ok := normalizeOrigin(raw)
		if !ok {
			continue
		}
		if _, exists := allowed[key]; !exists {
			allowed[key] = struct{}{}
			patterns = append(patterns, key)
		}
	}
	return allowed, patterns
}

func (s *Server) isConfiguredAllowedOrigin(origin string) bool {
	if len(s.allowedOrigins) == 0 {
		return false
	}
	key, _, ok := normalizeOrigin(origin)
	if !ok {
		return false
	}
	_, allowed := s.allowedOrigins[key]
	return allowed
}

func (s *Server) isAllowedOrigin(origin, reqHost string) bool {
	key, host, ok := normalizeOrigin(origin)
	if !ok {
		return false
	}
	if strings.EqualFold(host, reqHost) {
		return true
	}
	_, allowed := s.allowedOrigins[key]
	return allowed
}

func isAuthBootstrapRequest(r *http.Request) bool {
	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/auth/status" {
		return true
	}
	if r.Method == http.MethodPost {
		switch r.URL.Path {
		case "/api/v1/auth/session",
			"/api/v1/auth/logout",
			"/api/v1/auth/passkeys/login/options",
			"/api/v1/auth/passkeys/login/finish":
			return true
		}
	}
	return false
}

func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if !s.isRegisteredWebhookRequest(r) {
				origin := strings.TrimSpace(r.Header.Get("Origin"))
				if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
					if origin == "" || !s.isConfiguredAllowedOrigin(origin) {
						writeJSONError(w, http.StatusForbidden, "csrf_rejected", "cross-site request rejected")
						return
					}
				}
				if origin != "" {
					if !s.isAllowedOrigin(origin, r.Host) {
						writeJSONError(w, http.StatusForbidden, "origin_rejected", "cross-origin request rejected")
						return
					}
				}
				if !isAuthBootstrapRequest(r) && s.authToken != "" && !s.verifyRequestAuth(r) {
					writeJSONError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid authentication token")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) setAuthSessionCookie(w http.ResponseWriter, r *http.Request) {
	if s.authToken == "" {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     s.authCookieName,
		Value:    s.authToken,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https"),
	})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	required := s.authToken != ""
	authenticated := !required || s.verifyRequestAuth(r)
	passkeyCount := 0
	if s.store != nil {
		if cnt, err := s.store.CountPasskeys(r.Context()); err == nil {
			passkeyCount = cnt
		} else {
			s.reportErr(err)
		}
	}
	resp := map[string]any{
		"auth_required":     required,
		"authenticated":     authenticated,
		"passkey_available": passkeyCount > 0,
	}
	if authenticated {
		resp["passkey_count"] = passkeyCount
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if s.authToken != "" && subtle.ConstantTimeCompare([]byte(req.Token), []byte(s.authToken)) != 1 {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid authentication token")
		return
	}
	s.setAuthSessionCookie(w, r)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.authCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https"),
	})
	s.writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": s.authToken == "",
	})
}

func (s *Server) isRegisteredWebhookRequest(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	provider, ok := strings.CutPrefix(r.URL.Path, "/api/v1/webhooks/")
	if !ok || provider == "" || strings.Contains(provider, "/") {
		return false
	}
	_, registered := s.webhookProviders[provider]
	return registered
}

func (s *Server) verifyRequestAuth(r *http.Request) bool {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		tok := strings.TrimPrefix(auth, "Bearer ")
		return subtle.ConstantTimeCompare([]byte(tok), []byte(s.authToken)) == 1
	}
	if c, err := r.Cookie(s.authCookieName); err == nil {
		return subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.authToken)) == 1
	}
	return false
}

type apiErrorEnvelope struct {
	Error apiErrorBody `json:"error"`
}

type apiErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(apiErrorEnvelope{
		Error: apiErrorBody{
			Code:    code,
			Message: msg,
		},
	}); err != nil {
		return
	}
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		if isBenignDisconnectErr(err) {
			// Client hung up mid-response; not a server fault worth logging.
			return
		}
		s.reportErr(fmt.Errorf("server: encode json response: %w", err))
	}
}

// isBenignDisconnectErr reports whether err is a benign client-disconnect artifact
// (peer closed the socket, broken pipe, normal WebSocket teardown) that must not be
// surfaced through reportErr. Genuine encode/marshal, bare io.EOF, or protocol errors
// return false.
func isBenignDisconnectErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && errors.Is(opErr.Err, io.EOF) {
		return true
	}
	if status := websocket.CloseStatus(err); status == websocket.StatusNormalClosure ||
		status == websocket.StatusGoingAway {
		return true
	}
	// Fallback for third-party net errors that do not wrap the sentinels above.
	msg := err.Error()
	for _, needle := range []string{
		"use of closed network connection",
		"broken pipe",
		"connection reset by peer",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func (s *Server) reportErr(err error) {
	if err != nil && s.onError != nil {
		s.onError(err)
	}
}

func isJSONContentType(header string) bool {
	if strings.TrimSpace(header) == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(header)
	if err != nil {
		return false
	}
	return mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
}

// decodeStrictJSON enforces Content-Type: application/json (when non-empty or required),
// http.MaxBytesReader (1 MiB -> 413), DisallowUnknownFields(), and single-object EOF.
func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) bool {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct != "" {
		if !isJSONContentType(ct) {
			writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
			return false
		}
	} else if !allowEmpty {
		if r.ContentLength != 0 {
			writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
			return false
		}
	}

	r.Body = http.MaxBytesReader(w, r.Body, MaxJSONBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "JSON body exceeds 1 MiB limit")
			return false
		}
		writeJSONError(w, http.StatusBadRequest, "bad_request", "failed to read request body: "+err.Error())
		return false
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == 0 {
		if allowEmpty {
			return true
		}
		writeJSONError(w, http.StatusBadRequest, "bad_request", "request body must be non-empty JSON")
		return false
	}
	if !isJSONContentType(ct) {
		writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return false
	}
	if trimmed[0] != '{' {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "request body must be a JSON object")
		return false
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON payload: "+err.Error())
		return false
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "request body must contain a single JSON object")
		return false
	}
	return true
}

func parseAfterSeq(r *http.Request) (int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("after_seq"))
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid after_seq %q (must be non-negative integer)", raw)
	}
	return n, nil
}

func parseBeforeSeq(r *http.Request) (int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("before_seq"))
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid before_seq %q (must be non-negative integer)", raw)
	}
	return n, nil
}

func parseEventLimit(r *http.Request, defaultLimit, maxLimit int) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return defaultLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid limit %q (must be positive integer)", raw)
	}
	if n > maxLimit {
		n = maxLimit
	}
	return n, nil
}

func generateHexToken(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func parsePositiveOrZeroInt(s string) (int, error) {
	var v int
	if _, err := fmt.Sscanf(s, "%d", &v); err != nil || v < 0 {
		return 0, errors.New("invalid integer")
	}
	if fmt.Sprintf("%d", v) != s {
		return 0, errors.New("invalid integer")
	}
	return v, nil
}

func nullStrPtr(ns sql.NullString) *string {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	v := ns.String
	return &v
}

func (s *Server) requireSession(ctx context.Context, w http.ResponseWriter, id string) (sessionRow, bool) {
	row, err := s.loadSessionRow(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return sessionRow{}, false
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return sessionRow{}, false
	}
	return row, true
}

func (s *Server) resolveACEBinary() string {
	if s.aceBinary != "" {
		return s.aceBinary
	}
	if exe, err := os.Executable(); err == nil {
		return exe
	}
	return "ace-lab"
}

func (s *Server) syncSessionMode(ctx context.Context, id, mode string, nowUnix int64) error {
	if _, err := s.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET mode = ?, updated_at = ? WHERE id = ?;`,
		mode, nowUnix, id,
	); err != nil {
		return err
	}
	if s.acp != nil {
		if err := s.acp.SetSessionMode(id, mode); err != nil && !errors.Is(err, acp.ErrSessionNotFound) {
			s.reportErr(err)
		}
	}
	if s.mcp != nil {
		s.mcp.UpdateSessionPolicy(id, func(pc *policy.SessionContext) {
			pc.Mode = mode
		})
	}
	return nil
}

func (s *Server) syncUnattendedMode(ctx context.Context, id string, enabled bool, nowUnix int64) error {
	val := 0
	if enabled {
		val = 1
	}
	if _, err := s.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET unattended_mode = ?, updated_at = ? WHERE id = ?;`,
		val, nowUnix, id,
	); err != nil {
		return err
	}
	if s.acp != nil {
		if err := s.acp.SetUnattendedMode(id, enabled); err != nil && !errors.Is(err, acp.ErrSessionNotFound) {
			s.reportErr(err)
		}
	}
	return nil
}
