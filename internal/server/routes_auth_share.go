package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/visual"
)

const (
	// Canonical API token scopes.
	ScopeAdmin         = "admin"
	ScopeSessionRead   = "session:read"
	ScopeSessionSteer  = "session:steer"
	ScopeSessionUnlock = "session:unlock"
	ScopeSessionWrite  = "session:write"
	ScopeFlowWrite     = "flow:write"
	ScopeConfigWrite   = "config:write"
	ScopeOpsWrite      = "ops:write"

	apiTokenPrefix              = "acelab_tok_"
	DefaultWSTicketTTL          = 30 * time.Second
	MaxWSTickets                = 4096
	apiTokenLastUsedThrottleSec = int64(60)
	maxTokenOrShareTTLSeconds   = int64(10 * 365 * 24 * 60 * 60) // 10 years
)

var canonicalScopeSet = map[string]struct{}{
	ScopeAdmin:         {},
	ScopeSessionRead:   {},
	ScopeSessionSteer:  {},
	ScopeSessionUnlock: {},
	ScopeSessionWrite:  {},
	ScopeFlowWrite:     {},
	ScopeConfigWrite:   {},
	ScopeOpsWrite:      {},
}

var globalOnlyScopeSet = map[string]struct{}{
	ScopeAdmin:       {},
	ScopeConfigWrite: {},
	ScopeOpsWrite:    {},
	ScopeFlowWrite:   {},
}

type authPrincipalContextKey struct{}

type authPrincipal struct {
	IsMaster  bool
	TokenID   string
	Scopes    map[string]struct{}
	SessionID string
	ExpiresAt *int64
}

func masterPrincipal() *authPrincipal {
	all := make(map[string]struct{}, len(canonicalScopeSet))
	for sc := range canonicalScopeSet {
		all[sc] = struct{}{}
	}
	return &authPrincipal{
		IsMaster: true,
		Scopes:   all,
	}
}

func withAuthPrincipal(ctx context.Context, p *authPrincipal) context.Context {
	return context.WithValue(ctx, authPrincipalContextKey{}, p)
}

func authPrincipalFromContext(ctx context.Context) *authPrincipal {
	p, _ := ctx.Value(authPrincipalContextKey{}).(*authPrincipal)
	return p
}

func (p *authPrincipal) hasScope(scope string) bool {
	if p == nil {
		return false
	}
	if p.IsMaster {
		return true
	}
	if _, ok := p.Scopes[ScopeAdmin]; ok {
		return true
	}
	_, ok := p.Scopes[scope]
	return ok
}

func (p *authPrincipal) hasAnyScope(scopes ...string) bool {
	for _, sc := range scopes {
		if p.hasScope(sc) {
			return true
		}
	}
	return false
}

type wsTicket struct {
	IsMaster  bool
	TokenID   string
	Scopes    map[string]struct{}
	SessionID string
	ExpiresAt time.Time
}

func (s *Server) registerAuthAndShareRoutes() {
	s.mux.HandleFunc("POST /api/v1/auth/tokens", s.handleCreateAPIToken)
	s.mux.HandleFunc("GET /api/v1/auth/tokens", s.handleListAPITokens)
	s.mux.HandleFunc("DELETE /api/v1/auth/tokens/{id}", s.handleDeleteAPIToken)
	s.mux.HandleFunc("POST /api/v1/auth/ws-ticket", s.handleCreateWSTicket)

	s.mux.HandleFunc("POST /api/v1/sessions/{id}/share-links", s.handleCreateShareLink)
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/share-links", s.handleListShareLinks)
	s.mux.HandleFunc("DELETE /api/v1/sessions/{id}/share-links/{link_id}", s.handleDeleteShareLink)

	s.mux.HandleFunc("GET /api/v1/share/{token}", s.handleGetSharedSession)
	s.mux.HandleFunc("GET /api/v1/share/{token}/blobs/{hash}", s.handleGetSharedBlob)
}

func (s *Server) lookupScopedPrincipalByRawToken(ctx context.Context, rawToken string) (*authPrincipal, int, string, string) {
	if s.store == nil || strings.TrimSpace(rawToken) == "" {
		return nil, http.StatusUnauthorized, "unauthorized", "missing or invalid authentication token"
	}
	rec, found, err := s.store.LookupAPITokenByHash(ctx, hashTokenSHA256Hex(rawToken))
	if err != nil {
		s.reportErr(err)
		return nil, http.StatusInternalServerError, "db_error", "failed to verify API token"
	}
	if !found {
		return nil, http.StatusUnauthorized, "unauthorized", "missing or invalid authentication token"
	}
	if rec.RevokedAt != nil {
		return nil, http.StatusUnauthorized, "token_revoked", "API token has been revoked"
	}
	nowUnix := s.clock.Now().Unix()
	if rec.ExpiresAt != nil && nowUnix >= *rec.ExpiresAt {
		return nil, http.StatusUnauthorized, "token_expired", "API token has expired"
	}
	if rec.LastUsedAt == nil || nowUnix-*rec.LastUsedAt >= apiTokenLastUsedThrottleSec {
		if err := s.store.TouchAPITokenLastUsed(ctx, rec.ID, nowUnix); err != nil {
			s.reportErr(err)
		}
	}
	scopes := make(map[string]struct{}, len(rec.Scopes))
	for _, sc := range rec.Scopes {
		scopes[sc] = struct{}{}
	}
	var sid string
	if rec.SessionID != nil {
		sid = *rec.SessionID
	}
	return &authPrincipal{
		TokenID:   rec.ID,
		Scopes:    scopes,
		SessionID: sid,
		ExpiresAt: rec.ExpiresAt,
	}, 0, "", ""
}

func (s *Server) purgeWSTicketsForToken(tokenID string) {
	tokenID = strings.TrimSpace(tokenID)
	if tokenID == "" {
		return
	}
	s.wsTicketMu.Lock()
	for k, existing := range s.wsTickets {
		if existing.TokenID == tokenID {
			delete(s.wsTickets, k)
		}
	}
	s.wsTicketMu.Unlock()
}

func (s *Server) consumeWSTicket(ctx context.Context, rawTicket string) (*authPrincipal, bool) {
	rawTicket = strings.TrimSpace(rawTicket)
	if rawTicket == "" {
		return nil, false
	}
	now := s.clock.Now()
	s.wsTicketMu.Lock()
	t, found := s.wsTickets[rawTicket]
	if found {
		delete(s.wsTickets, rawTicket)
	}
	s.wsTicketMu.Unlock()
	if !found || !now.Before(t.ExpiresAt) {
		return nil, false
	}
	if t.TokenID != "" {
		if s.store == nil {
			return nil, false
		}
		var revokedAt, expiresAt sql.NullInt64
		err := s.store.Reader().QueryRowContext(ctx, `
			SELECT revoked_at, expires_at
			FROM api_tokens
			WHERE id = ?;`, t.TokenID).Scan(&revokedAt, &expiresAt)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				s.reportErr(err)
			}
			return nil, false
		}
		if revokedAt.Valid {
			return nil, false
		}
		if expiresAt.Valid && now.Unix() >= expiresAt.Int64 {
			return nil, false
		}
	}
	scopes := make(map[string]struct{}, len(t.Scopes))
	for sc := range t.Scopes {
		scopes[sc] = struct{}{}
	}
	return &authPrincipal{
		IsMaster:  t.IsMaster,
		TokenID:   t.TokenID,
		Scopes:    scopes,
		SessionID: t.SessionID,
	}, true
}

func (s *Server) authenticateRequest(r *http.Request) (*authPrincipal, int, string, string) {
	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/stream" {
		if rawTicket := strings.TrimSpace(r.URL.Query().Get("ticket")); rawTicket != "" {
			p, ok := s.consumeWSTicket(r.Context(), rawTicket)
			if !ok {
				return nil, http.StatusUnauthorized, "invalid_ws_ticket", "missing, expired, or already used WebSocket ticket"
			}
			return p, 0, "", ""
		}
	}

	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		tok := strings.TrimPrefix(auth, "Bearer ")
		if s.authToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(s.authToken)) == 1 {
			return masterPrincipal(), 0, "", ""
		}
		p, status, code, msg := s.lookupScopedPrincipalByRawToken(r.Context(), tok)
		if status == 0 {
			return p, 0, "", ""
		}
		if s.authToken != "" || status != http.StatusUnauthorized || strings.HasPrefix(tok, apiTokenPrefix) || code != "unauthorized" {
			return nil, status, code, msg
		}
	}

	if c, err := r.Cookie(s.authCookieName); err == nil && c.Value != "" {
		if s.authToken != "" && subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.authToken)) == 1 {
			return masterPrincipal(), 0, "", ""
		}
		p, status, code, msg := s.lookupScopedPrincipalByRawToken(r.Context(), c.Value)
		if status == 0 {
			return p, 0, "", ""
		}
		if s.authToken != "" || status != http.StatusUnauthorized || strings.HasPrefix(c.Value, apiTokenPrefix) || code != "unauthorized" {
			return nil, status, code, msg
		}
	}

	if s.authToken == "" {
		return masterPrincipal(), 0, "", ""
	}
	return nil, http.StatusUnauthorized, "unauthorized", "missing or invalid authentication token"
}

func requiredScopesForRequest(method, reqPath string) (anyOf []string, targetSessionID string) {
	isRead := method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
	cleanPath := path.Clean("/" + strings.TrimPrefix(reqPath, "/"))
	rest, ok := strings.CutPrefix(cleanPath, "/api/v1/")
	if !ok {
		if isRead {
			return []string{ScopeSessionRead}, ""
		}
		return []string{ScopeAdmin}, ""
	}
	segs := strings.Split(strings.Trim(rest, "/"), "/")
	if len(segs) == 0 || segs[0] == "" {
		if isRead {
			return []string{ScopeSessionRead}, ""
		}
		return []string{ScopeAdmin}, ""
	}

	switch segs[0] {
	case "auth":
		if len(segs) >= 2 && segs[1] == "ws-ticket" && method == http.MethodPost {
			return nil, ""
		}
		return []string{ScopeAdmin}, ""
	case "bootstrap", "stream":
		if isRead {
			return []string{ScopeSessionRead}, ""
		}
		return []string{ScopeAdmin}, ""
	case "blobs":
		if isRead {
			return []string{ScopeSessionRead}, ""
		}
		return []string{ScopeSessionWrite}, ""
	case "drafts":
		var sid string
		if len(segs) >= 3 && segs[1] == "sessions" {
			sid = segs[2]
		}
		if isRead {
			return []string{ScopeSessionRead}, sid
		}
		return []string{ScopeSessionWrite}, sid
	case "sessions":
		if len(segs) == 1 {
			if isRead {
				return []string{ScopeSessionRead}, ""
			}
			return []string{ScopeSessionWrite}, ""
		}
		sid := segs[1]
		if len(segs) == 2 {
			if isRead {
				return []string{ScopeSessionRead}, sid
			}
			return []string{ScopeSessionWrite}, sid
		}
		sub := segs[2]
		if isRead {
			if sub == "share-links" {
				return []string{ScopeSessionRead, ScopeSessionWrite}, sid
			}
			return []string{ScopeSessionRead}, sid
		}
		switch sub {
		case "unlock":
			return []string{ScopeSessionUnlock, ScopeSessionWrite}, sid
		case "messages", "handoff-reply", "stop", "queue":
			return []string{ScopeSessionSteer, ScopeSessionWrite}, sid
		default:
			return []string{ScopeSessionWrite}, sid
		}
	case "flows", "swarms":
		if isRead {
			return []string{ScopeSessionRead}, ""
		}
		return []string{ScopeFlowWrite}, ""
	case "settings", "projects", "profiles":
		if isRead {
			return []string{ScopeSessionRead}, ""
		}
		return []string{ScopeConfigWrite}, ""
	case "tasks":
		if isRead {
			return []string{ScopeSessionRead}, ""
		}
		if len(segs) >= 3 && segs[2] == "run" {
			return []string{ScopeOpsWrite}, ""
		}
		return []string{ScopeConfigWrite}, ""
	case "ops", "proposals", "incidents", "facts", "skills", "knowledge", "workers":
		if isRead {
			return []string{ScopeSessionRead}, ""
		}
		return []string{ScopeOpsWrite}, ""
	}

	if isRead {
		return []string{ScopeSessionRead}, ""
	}
	return []string{ScopeAdmin}, ""
}

func (s *Server) authorizePrincipalForRequest(p *authPrincipal, r *http.Request) (int, string, string) {
	if p == nil {
		return http.StatusUnauthorized, "unauthorized", "missing authentication principal"
	}
	cleanPath := path.Clean("/" + strings.TrimPrefix(r.URL.Path, "/"))
	anyOf, targetSessionID := requiredScopesForRequest(r.Method, cleanPath)
	if p.SessionID != "" {
		allowed := false
		switch {
		case targetSessionID != "":
			allowed = (targetSessionID == p.SessionID)
		case r.Method == http.MethodGet && cleanPath == "/api/v1/stream":
			allowed = true
		case r.Method == http.MethodPost && cleanPath == "/api/v1/auth/ws-ticket":
			allowed = true
		}
		if !allowed {
			return http.StatusForbidden, "session_scope_mismatch", "token is restricted to its bound session"
		}
	}
	if len(anyOf) > 0 && !p.hasAnyScope(anyOf...) {
		return http.StatusForbidden, "insufficient_scope", fmt.Sprintf("missing required scope (need one of: %s)", strings.Join(anyOf, ", "))
	}
	return 0, "", ""
}

func (s *Server) handleCreateAPIToken(w http.ResponseWriter, r *http.Request) {
	principal := authPrincipalFromContext(r.Context())
	if principal == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	var req struct {
		Name       string   `json:"name"`
		Scopes     []string `json:"scopes"`
		SessionID  *string  `json:"session_id,omitempty"`
		TTLSeconds *int64   `json:"ttl_seconds,omitempty"`
		ExpiresAt  *int64   `json:"expires_at,omitempty"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "name is required")
		return
	}
	if len(req.Scopes) == 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid_scopes", "scopes must be a non-empty list")
		return
	}
	var boundSessionID *string
	if req.SessionID != nil && strings.TrimSpace(*req.SessionID) != "" {
		sid := strings.TrimSpace(*req.SessionID)
		if principal.SessionID != "" && sid != principal.SessionID {
			writeJSONError(w, http.StatusForbidden, "session_scope_mismatch", "cannot mint token for a different session_id than caller")
			return
		}
		boundSessionID = &sid
	} else if principal.SessionID != "" {
		sid := principal.SessionID
		boundSessionID = &sid
	}

	normScopes := make([]string, 0, len(req.Scopes))
	seen := make(map[string]struct{}, len(req.Scopes))
	for _, rawSc := range req.Scopes {
		sc := strings.TrimSpace(rawSc)
		if _, valid := canonicalScopeSet[sc]; !valid {
			writeJSONError(w, http.StatusBadRequest, "invalid_scopes", fmt.Sprintf("unknown scope %q", rawSc))
			return
		}
		if boundSessionID != nil {
			if _, globalOnly := globalOnlyScopeSet[sc]; globalOnly {
				writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("scope %q cannot be assigned to a session-bound token", sc))
				return
			}
		}
		if !principal.hasScope(sc) {
			writeJSONError(w, http.StatusForbidden, "scope_escalation", fmt.Sprintf("cannot mint token with scope %q outside caller scopes", sc))
			return
		}
		if _, dup := seen[sc]; dup {
			continue
		}
		seen[sc] = struct{}{}
		normScopes = append(normScopes, sc)
	}

	nowUnix := s.clock.Now().Unix()
	var expiresAt *int64
	if req.TTLSeconds != nil && req.ExpiresAt != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "ttl_seconds and expires_at are mutually exclusive")
		return
	}
	if req.TTLSeconds != nil {
		if *req.TTLSeconds <= 0 {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "ttl_seconds must be positive")
			return
		}
		if *req.TTLSeconds > maxTokenOrShareTTLSeconds || *req.TTLSeconds > math.MaxInt64-nowUnix {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "ttl_seconds exceeds maximum allowed duration")
			return
		}
		exp := nowUnix + *req.TTLSeconds
		expiresAt = &exp
	} else if req.ExpiresAt != nil {
		if *req.ExpiresAt <= nowUnix {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "expires_at must be in the future")
			return
		}
		exp := *req.ExpiresAt
		expiresAt = &exp
	}
	if principal.ExpiresAt != nil {
		if expiresAt == nil {
			exp := *principal.ExpiresAt
			expiresAt = &exp
		} else if *expiresAt > *principal.ExpiresAt {
			writeJSONError(w, http.StatusForbidden, "expiry_escalation", "cannot mint token with expiry later than caller token")
			return
		}
	}

	randHex, err := generateHexToken(32)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "token_gen_error", "failed to generate token")
		return
	}
	rawToken := apiTokenPrefix + randHex
	rec, err := s.store.CreateAPIToken(r.Context(), db.APITokenRecord{
		Name:      name,
		TokenHash: hashTokenSHA256Hex(rawToken),
		Scopes:    normScopes,
		SessionID: boundSessionID,
		ExpiresAt: expiresAt,
		CreatedAt: nowUnix,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusCreated, map[string]any{
		"id":         rec.ID,
		"name":       rec.Name,
		"scopes":     rec.Scopes,
		"session_id": rec.SessionID,
		"expires_at": rec.ExpiresAt,
		"created_at": rec.CreatedAt,
		"token":      rawToken,
	})
}

func (s *Server) handleListAPITokens(w http.ResponseWriter, r *http.Request) {
	tokens, err := s.store.ListAPITokens(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"tokens": tokens,
	})
}

func (s *Server) handleDeleteAPIToken(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := s.store.RevokeAPIToken(r.Context(), id); err != nil {
		if errors.Is(err, db.ErrAPITokenNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", "API token not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.purgeWSTicketsForToken(id)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"revoked": true,
		"id":      id,
	})
}

func (s *Server) handleCreateWSTicket(w http.ResponseWriter, r *http.Request) {
	principal := authPrincipalFromContext(r.Context())
	if principal == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	var req struct {
		SessionID string `json:"session_id,omitempty"`
	}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	boundSessionID := strings.TrimSpace(req.SessionID)
	if principal.SessionID != "" {
		if boundSessionID != "" && boundSessionID != principal.SessionID {
			writeJSONError(w, http.StatusForbidden, "session_scope_mismatch", "cannot mint WS ticket for a different session_id than caller")
			return
		}
		boundSessionID = principal.SessionID
	}

	rawTicket, err := generateHexToken(32)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "ticket_gen_error", "failed to generate WS ticket")
		return
	}

	now := s.clock.Now()
	expiresAt := now.Add(DefaultWSTicketTTL)
	if principal.ExpiresAt != nil {
		callerExp := time.Unix(*principal.ExpiresAt, 0)
		if callerExp.Before(expiresAt) {
			expiresAt = callerExp
		}
	}
	scopesCopy := make(map[string]struct{}, len(principal.Scopes))
	for sc := range principal.Scopes {
		scopesCopy[sc] = struct{}{}
	}

	s.wsTicketMu.Lock()
	for k, existing := range s.wsTickets {
		if !now.Before(existing.ExpiresAt) {
			delete(s.wsTickets, k)
		}
	}
	if len(s.wsTickets) >= MaxWSTickets {
		var oldestKey string
		var oldestExp time.Time
		for k, existing := range s.wsTickets {
			if oldestKey == "" || existing.ExpiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = existing.ExpiresAt
			}
		}
		if oldestKey != "" {
			delete(s.wsTickets, oldestKey)
		}
	}
	s.wsTickets[rawTicket] = wsTicket{
		IsMaster:  principal.IsMaster,
		TokenID:   principal.TokenID,
		Scopes:    scopesCopy,
		SessionID: boundSessionID,
		ExpiresAt: expiresAt,
	}
	s.wsTicketMu.Unlock()

	resp := map[string]any{
		"ticket":      rawTicket,
		"expires_at":  expiresAt.Unix(),
		"ttl_seconds": int(DefaultWSTicketTTL.Seconds()),
	}
	if boundSessionID != "" {
		resp["session_id"] = boundSessionID
	}
	s.writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) signShareLinkToken(linkID, sessionID, secretHash string) string {
	mac := hmac.New(sha256.New, s.shareSigningKey)
	mac.Write([]byte(linkID + ":" + sessionID + ":" + secretHash))
	return linkID + "." + hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) verifyShareLinkToken(ctx context.Context, rawToken string) (db.ShareLinkRecord, bool) {
	linkID, sigHex, ok := strings.Cut(strings.TrimSpace(rawToken), ".")
	if !ok || linkID == "" || len(sigHex) != 64 || strings.Contains(sigHex, ".") {
		return db.ShareLinkRecord{}, false
	}
	providedSig, err := hex.DecodeString(sigHex)
	if err != nil || len(providedSig) != sha256.Size {
		return db.ShareLinkRecord{}, false
	}
	if s.store == nil {
		return db.ShareLinkRecord{}, false
	}
	rec, found, err := s.store.GetShareLink(ctx, linkID)
	if err != nil {
		s.reportErr(err)
		return db.ShareLinkRecord{}, false
	}
	if !found {
		return db.ShareLinkRecord{}, false
	}
	if rec.RevokedAt != nil {
		return db.ShareLinkRecord{}, false
	}
	if rec.ExpiresAt != nil && s.clock.Now().Unix() >= *rec.ExpiresAt {
		return db.ShareLinkRecord{}, false
	}
	mac := hmac.New(sha256.New, s.shareSigningKey)
	mac.Write([]byte(rec.ID + ":" + rec.SessionID + ":" + rec.SecretHash))
	expected := mac.Sum(nil)
	if subtle.ConstantTimeCompare(providedSig, expected) != 1 {
		return db.ShareLinkRecord{}, false
	}
	return rec, true
}

func (s *Server) handleCreateShareLink(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sessionID := strings.TrimSpace(r.PathValue("id"))
	if _, ok := s.requireSession(ctx, w, sessionID); !ok {
		return
	}
	var req struct {
		Label      string `json:"label,omitempty"`
		TTLSeconds *int64 `json:"ttl_seconds,omitempty"`
		ExpiresAt  *int64 `json:"expires_at,omitempty"`
	}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	nowUnix := s.clock.Now().Unix()
	var expiresAt *int64
	if req.TTLSeconds != nil && req.ExpiresAt != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "ttl_seconds and expires_at are mutually exclusive")
		return
	}
	if req.TTLSeconds != nil {
		if *req.TTLSeconds <= 0 {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "ttl_seconds must be positive")
			return
		}
		if *req.TTLSeconds > maxTokenOrShareTTLSeconds || *req.TTLSeconds > math.MaxInt64-nowUnix {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "ttl_seconds exceeds maximum allowed duration")
			return
		}
		exp := nowUnix + *req.TTLSeconds
		expiresAt = &exp
	} else if req.ExpiresAt != nil {
		if *req.ExpiresAt <= nowUnix {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "expires_at must be in the future")
			return
		}
		exp := *req.ExpiresAt
		expiresAt = &exp
	}
	if principal := authPrincipalFromContext(r.Context()); principal != nil && principal.ExpiresAt != nil {
		if expiresAt == nil {
			exp := *principal.ExpiresAt
			expiresAt = &exp
		} else if *expiresAt > *principal.ExpiresAt {
			writeJSONError(w, http.StatusForbidden, "expiry_escalation", "cannot create share link with expiry later than caller token")
			return
		}
	}

	rawSecret, err := generateHexToken(32)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "token_gen_error", "failed to generate share link secret")
		return
	}
	rec, err := s.store.CreateShareLink(ctx, db.ShareLinkRecord{
		SessionID:  sessionID,
		SecretHash: hashTokenSHA256Hex(rawSecret),
		Label:      strings.TrimSpace(req.Label),
		ExpiresAt:  expiresAt,
		CreatedAt:  nowUnix,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	token := s.signShareLinkToken(rec.ID, rec.SessionID, rec.SecretHash)
	s.writeJSON(w, http.StatusCreated, map[string]any{
		"id":         rec.ID,
		"session_id": rec.SessionID,
		"label":      rec.Label,
		"expires_at": rec.ExpiresAt,
		"created_at": rec.CreatedAt,
		"token":      token,
		"share_url":  "/api/v1/share/" + token,
	})
}

func (s *Server) handleListShareLinks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sessionID := strings.TrimSpace(r.PathValue("id"))
	if _, ok := s.requireSession(ctx, w, sessionID); !ok {
		return
	}
	links, err := s.store.ListShareLinks(ctx, sessionID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"share_links": links,
	})
}

func (s *Server) handleDeleteShareLink(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sessionID := strings.TrimSpace(r.PathValue("id"))
	linkID := strings.TrimSpace(r.PathValue("link_id"))
	if _, ok := s.requireSession(ctx, w, sessionID); !ok {
		return
	}
	if err := s.store.RevokeShareLink(ctx, sessionID, linkID); err != nil {
		if errors.Is(err, db.ErrShareLinkNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", "share link not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"revoked":    true,
		"id":         linkID,
		"session_id": sessionID,
	})
}

type sharedVisualEvidenceEntry struct {
	TurnSeq            int                       `json:"turn_seq"`
	VerificationStatus string                    `json:"verification_status"`
	ManifestSHA256     string                    `json:"manifest_sha256"`
	EvidenceBlobHashes []string                  `json:"evidence_blob_hashes"`
	Manifest           visual.EvidenceManifestV2 `json:"manifest"`
}

func normalizeBlobHashRef(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "cas:sha256:")
	s = strings.TrimPrefix(s, "sha256:")
	if !blobs.IsBareSHA256Hex(s) {
		return "", false
	}
	return s, true
}

func (s *Server) collectSharedSessionEvidenceAndBlobs(ctx context.Context, sessionID string) ([]sharedVisualEvidenceEntry, map[string]struct{}, error) {
	allowedBlobs := make(map[string]struct{})
	evidence := make([]sharedVisualEvidenceEntry, 0)

	cpRows, err := s.store.Reader().QueryContext(ctx, `
		SELECT turn_seq, verification_status, visual_manifest_sha256, evidence_blob_hashes_json
		FROM checkpoints
		WHERE session_id = ?
		  AND visual_manifest_sha256 IS NOT NULL
		  AND visual_manifest_sha256 != ''
		ORDER BY turn_seq ASC;`, sessionID)
	if err != nil {
		return nil, nil, err
	}
	for cpRows.Next() {
		var (
			turnSeq     int
			verStatus   string
			manifestSHA sql.NullString
			hashesJSON  string
		)
		if serr := cpRows.Scan(&turnSeq, &verStatus, &manifestSHA, &hashesJSON); serr != nil {
			if cerr := cpRows.Close(); cerr != nil {
				return nil, nil, errors.Join(serr, cerr)
			}
			return nil, nil, serr
		}
		if !manifestSHA.Valid {
			continue
		}
		mh, ok := normalizeBlobHashRef(manifestSHA.String)
		if !ok || s.blobs == nil {
			continue
		}
		_, raw, berr := s.readAttachmentBlob(ctx, mh)
		if berr != nil {
			continue
		}
		var manifest visual.EvidenceManifestV2
		if jerr := json.Unmarshal(raw, &manifest); jerr != nil {
			continue
		}
		manifestBlobs := make(map[string]struct{})
		allowedBlobs[mh] = struct{}{}
		manifestBlobs[mh] = struct{}{}
		for _, chk := range manifest.Checks {
			for _, capEv := range chk.Captures {
				for _, ref := range []string{capEv.BeforeBlob, capEv.AfterBlob, capEv.DiffBlob, capEv.MetricsBlob} {
					if h, ok := normalizeBlobHashRef(ref); ok {
						allowedBlobs[h] = struct{}{}
						manifestBlobs[h] = struct{}{}
					}
				}
			}
		}
		blobHashes := make([]string, 0)
		if strings.TrimSpace(hashesJSON) != "" {
			var rawHashes []string
			if jerr := json.Unmarshal([]byte(hashesJSON), &rawHashes); jerr == nil {
				for _, bh := range rawHashes {
					if h, ok := normalizeBlobHashRef(bh); ok {
						if _, inManifest := manifestBlobs[h]; inManifest {
							blobHashes = append(blobHashes, h)
						}
					}
				}
			}
		}
		evidence = append(evidence, sharedVisualEvidenceEntry{
			TurnSeq:            turnSeq,
			VerificationStatus: verStatus,
			ManifestSHA256:     mh,
			EvidenceBlobHashes: blobHashes,
			Manifest:           manifest,
		})
	}
	if rerr := cpRows.Err(); rerr != nil {
		if cerr := cpRows.Close(); cerr != nil {
			return nil, nil, errors.Join(rerr, cerr)
		}
		return nil, nil, rerr
	}
	if cerr := cpRows.Close(); cerr != nil {
		return nil, nil, cerr
	}
	return evidence, allowedBlobs, nil
}

func (s *Server) handleGetSharedSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rawToken := strings.TrimSpace(r.PathValue("token"))
	link, ok := s.verifyShareLinkToken(ctx, rawToken)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "invalid_share_token", "invalid, expired, or revoked share link")
		return
	}
	afterSeq, err := parseAfterSeq(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	beforeSeq, err := parseBeforeSeq(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if afterSeq > 0 && beforeSeq > 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "after_seq and before_seq are mutually exclusive")
		return
	}
	limit, err := parseEventLimit(r, 200, 500)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	row, found := s.requireSession(ctx, w, link.SessionID)
	if !found {
		return
	}
	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	sv := s.toSessionView(row, projMap)
	events, hasMore, err := s.querySessionEventsPage(ctx, link.SessionID, afterSeq, beforeSeq, limit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	evidence, _, err := s.collectSharedSessionEvidenceAndBlobs(ctx, link.SessionID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, map[string]any{
		"read_only": true,
		"share_link": map[string]any{
			"id":         link.ID,
			"label":      link.Label,
			"expires_at": link.ExpiresAt,
			"created_at": link.CreatedAt,
		},
		"session": map[string]any{
			"id":                 sv.ID,
			"title":              sv.Title,
			"primary_project_id": sv.PrimaryProjectID,
			"monogram":           sv.Monogram,
			"display_name":       sv.DisplayName,
			"accent_token":       sv.AccentToken,
			"mode":               sv.Mode,
			"engine_id":          sv.EngineID,
			"model_id":           sv.ModelID,
			"attention_state":    sv.AttentionState,
			"turn_count":         sv.TurnCount,
			"last_event_seq":     sv.LastEventSeq,
			"updated_at":         sv.UpdatedAt,
		},
		"events":          events,
		"has_more":        hasMore,
		"visual_evidence": evidence,
	})
}

func (s *Server) handleGetSharedBlob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rawToken := strings.TrimSpace(r.PathValue("token"))
	link, ok := s.verifyShareLinkToken(ctx, rawToken)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "invalid_share_token", "invalid, expired, or revoked share link")
		return
	}
	if s.blobs == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "blob store not configured")
		return
	}
	sha := strings.ToLower(strings.TrimSpace(r.PathValue("hash")))
	if !blobs.IsBareSHA256Hex(sha) {
		writeJSONError(w, http.StatusBadRequest, "invalid_sha256", "blob identifier must match ^[0-9a-f]{64}$")
		return
	}
	_, allowedBlobs, err := s.collectSharedSessionEvidenceAndBlobs(ctx, link.SessionID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if _, permitted := allowedBlobs[sha]; !permitted {
		writeJSONError(w, http.StatusNotFound, "not_found", "blob is not referenced by this shared session")
		return
	}

	mimeType, rc, err := s.openAttachmentBlob(ctx, sha)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, blobs.ErrBlobNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", "blob not found")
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
	w.Header().Set("Cache-Control", "no-store")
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
