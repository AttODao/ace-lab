package server

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/procutil"
)

const (
	// maxManagedAPIKeyBytes bounds the accepted api_key length for managed credentials.
	maxManagedAPIKeyBytes = 8192
	// credentialProbeTimeout bounds a single connectivity probe request.
	credentialProbeTimeout = 10 * time.Second
	// credentialProbeDrainBytes bounds how much of a probe response body is drained.
	credentialProbeDrainBytes = 64 * 1024
	// credentialHintReadBytes bounds how much of a key file is read to compute a hint.
	credentialHintReadBytes = 8192
	// credentialRedacted replaces any scrubbed credential material in messages.
	credentialRedacted = "[REDACTED]"
)

// managedEngineIDPattern constrains engine IDs accepted by the credential endpoints so
// that they can never escape the managed credentials directory.
var managedEngineIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

// engineCredentialView is the masked, API-safe view of one engine's credential state.
type engineCredentialView struct {
	EngineID           string `json:"engine_id"`
	DisplayName        string `json:"display_name"`
	Kind               string `json:"kind"`
	EndpointHost       string `json:"endpoint_host"`
	Configured         bool   `json:"configured"`
	Source             string `json:"source"`
	MaskedHint         string `json:"masked_hint"`
	ExternalConfigured bool   `json:"external_configured"`
	UpdatedAt          int64  `json:"updated_at"`
	PluginID           string `json:"plugin_id"`
}

// credentialTestResponse reports the outcome of a zero-redirect connectivity probe.
type credentialTestResponse struct {
	OK         bool   `json:"ok"`
	StatusCode int    `json:"status_code"`
	LatencyMS  int64  `json:"latency_ms"`
	Message    string `json:"message"`
}

// putEngineCredentialRequest is the JSON body accepted by the credential write/test routes.
type putEngineCredentialRequest struct {
	APIKey string `json:"api_key"`
}

// maskAPIKeyHint returns a masked hint exposing at most the last 4 runes of raw.
// Keys shorter than 12 runes never reveal any characters.
func maskAPIKeyHint(raw string) string {
	trimmed := strings.Trim(raw, " \t\r\n")
	if trimmed == "" {
		return ""
	}
	runes := []rune(trimmed)
	if utf8.RuneCountInString(trimmed) < 12 {
		return "••••"
	}
	return "••••" + string(runes[len(runes)-4:])
}

// buildCredentialProbeURL derives the OpenAI-compatible /models probe URL from an
// engine endpoint, tolerating trailing slashes and an optional /chat/completions suffix.
func buildCredentialProbeURL(endpoint string) (string, error) {
	raw := strings.TrimSpace(endpoint)
	if raw == "" {
		return "", errors.New("engine endpoint is not configured")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid engine endpoint: %w", err)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
	default:
		return "", errors.New("engine endpoint must use http or https")
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return "", errors.New("engine endpoint must include a host")
	}
	base := strings.TrimRight(parsed.Path, "/")
	base = strings.TrimSuffix(base, "/chat/completions")
	base = strings.TrimRight(base, "/")
	parsed.Path = base + "/models"
	parsed.RawPath = ""
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String(), nil
}

// scrubCredentialMessage removes the literal key, its query-escaped form, and any
// well-known secret shapes from an operator-visible message.
func scrubCredentialMessage(msg, key string) string {
	out := msg
	if trimmed := strings.TrimSpace(key); trimmed != "" {
		out = strings.ReplaceAll(out, trimmed, credentialRedacted)
		if escaped := url.QueryEscape(trimmed); escaped != "" && escaped != trimmed {
			out = strings.ReplaceAll(out, escaped, credentialRedacted)
		}
	}
	return procutil.ScrubSecrets(out)
}

// validateManagedEngineID rejects engine IDs that are unsafe as credential file stems.
func validateManagedEngineID(engineID string) error {
	if !managedEngineIDPattern.MatchString(engineID) {
		return fmt.Errorf("invalid engine id %q", engineID)
	}
	return nil
}

// sanitizeCredentialInput validates a submitted api_key and returns the normalized key.
func sanitizeCredentialInput(raw string) (string, string, string) {
	key := strings.Trim(raw, "\r\n")
	if key == "" {
		return "", "invalid_api_key", "api_key must be non-empty"
	}
	if len(key) > maxManagedAPIKeyBytes {
		return "", "invalid_api_key", "api_key exceeds the maximum allowed length"
	}
	for _, rn := range key {
		if rn < 0x20 || rn == 0x7f {
			return "", "invalid_api_key", "api_key must not contain control characters"
		}
	}
	return key, "", ""
}

// managedCredentialsDir returns <data_dir>/credentials, or "" when no data dir is set.
func (s *Server) managedCredentialsDir() string {
	if s == nil {
		return ""
	}
	dir := strings.TrimSpace(s.cfg.DataDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "credentials")
}

// managedCredentialFile resolves the managed credential path and reports its Lstat info
// only when it exists as a regular, non-symlink, non-empty file.
func managedCredentialFile(dir, engineID string) (string, os.FileInfo) {
	if strings.TrimSpace(dir) == "" {
		return "", nil
	}
	path, err := acp.ResolveManagedCredentialPath(dir, engineID)
	if err != nil {
		return "", nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() <= 0 {
		return "", nil
	}
	return path, info
}

// externalCredentialFile reports the configured external api_key_file when it exists as a
// regular, non-symlink, non-empty file.
func externalCredentialFile(rawPath string) (string, os.FileInfo) {
	path := strings.TrimSpace(rawPath)
	if path == "" {
		return "", nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() <= 0 {
		return "", nil
	}
	return path, info
}

// readCredentialKey reads a bounded credential file and returns the trimmed key.
// A file that cannot be read or closed is reported as "no key" so callers fall through
// to the next credential source instead of failing the request.
func readCredentialKey(path string) (string, bool) {
	if strings.TrimSpace(path) == "" {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	buf := make([]byte, credentialHintReadBytes)
	n, rerr := f.Read(buf)
	cerr := f.Close()
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return "", false
	}
	if cerr != nil {
		return "", false
	}
	key := strings.Trim(string(buf[:max(n, 0)]), "\r\n")
	if strings.TrimSpace(key) == "" {
		return "", false
	}
	return key, true
}

// credentialEndpointHost returns the host portion of an engine endpoint for display.
func credentialEndpointHost(endpoint string) string {
	parsed, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(parsed.Host)
}

// buildEngineCredentialViews returns masked credential views for every openai_http engine,
// sorted by engine ID.
func (s *Server) buildEngineCredentialViews() []engineCredentialView {
	views := make([]engineCredentialView, 0)
	if s == nil {
		return views
	}
	pluginByEngine := make(map[string]string)
	for _, plugin := range s.bundle.Plugins {
		for _, provided := range plugin.ProvidedEngines {
			if _, exists := pluginByEngine[provided]; !exists {
				pluginByEngine[provided] = plugin.ID
			}
		}
	}
	ids := make([]string, 0, len(s.bundle.Engines.Engines))
	for id, spec := range s.bundle.Engines.Engines {
		if strings.TrimSpace(spec.Kind) != acp.OpenAIHTTPDriverKind {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	dir := s.managedCredentialsDir()
	for _, id := range ids {
		spec := s.bundle.Engines.Engines[id]
		view := engineCredentialView{
			EngineID:     id,
			DisplayName:  id,
			Kind:         strings.TrimSpace(spec.Kind),
			EndpointHost: credentialEndpointHost(spec.Endpoint),
			Source:       "none",
			PluginID:     pluginByEngine[id],
		}
		if view.DisplayName == "" {
			view.DisplayName = id
		}
		managedPath, managedInfo := managedCredentialFile(dir, id)
		externalPath, externalInfo := externalCredentialFile(spec.APIKeyFile)
		view.ExternalConfigured = externalInfo != nil
		switch {
		case managedInfo != nil:
			view.Source = "settings_ui"
			view.Configured = true
			view.UpdatedAt = managedInfo.ModTime().Unix()
			if key, ok := readCredentialKey(managedPath); ok {
				view.MaskedHint = maskAPIKeyHint(key)
			}
		case externalInfo != nil:
			view.Source = "external_file"
			view.Configured = true
			view.UpdatedAt = externalInfo.ModTime().Unix()
			if key, ok := readCredentialKey(externalPath); ok {
				view.MaskedHint = maskAPIKeyHint(key)
			}
		}
		views = append(views, view)
	}
	return views
}

// engineCredentialViewFor returns the masked view for a single engine.
func (s *Server) engineCredentialViewFor(engineID string) engineCredentialView {
	for _, view := range s.buildEngineCredentialViews() {
		if view.EngineID == engineID {
			return view
		}
	}
	return engineCredentialView{EngineID: engineID, Source: "none"}
}

// lookupHTTPEngine validates engineID and resolves an openai_http engine spec, writing the
// appropriate error response when the engine is unknown or not HTTP-based.
func (s *Server) lookupHTTPEngine(w http.ResponseWriter, engineID string) (config.EngineSpec, bool) {
	if err := validateManagedEngineID(engineID); err != nil {
		writeJSONError(w, http.StatusNotFound, "engine_not_found", "unknown engine id")
		return config.EngineSpec{}, false
	}
	spec, ok := s.bundle.Engines.Engines[engineID]
	if !ok {
		writeJSONError(w, http.StatusNotFound, "engine_not_found", "unknown engine id")
		return config.EngineSpec{}, false
	}
	if strings.TrimSpace(spec.Kind) != acp.OpenAIHTTPDriverKind {
		writeJSONError(w, http.StatusUnprocessableEntity, "engine_not_http", "engine does not use the openai_http driver")
		return config.EngineSpec{}, false
	}
	return spec, true
}

// publishCredentialsUpdated notifies clients that credential state changed. The payload
// carries settings only; credential material is never published.
func (s *Server) publishCredentialsUpdated() {
	cur, rev := s.CurrentSettings()
	s.publishSettingsUpdated(cur, rev, time.Now().Unix())
}

// writeCredentialFileAtomic writes key to a temp file inside dir, fsyncs it, and renames it
// onto target so readers observe either the old or the new credential, never a partial one.
// Cleanup failures (close, temp-file removal) are joined into the returned error instead of
// being discarded.
func writeCredentialFileAtomic(dir, target, key string) (err error) {
	tmp, err := os.CreateTemp(dir, ".credential-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	// closeTmp closes tmp on a failure path and joins the close error with the cause that
	// triggered the cleanup, so a close failure is never silently swallowed.
	closeTmp := func(cause error) error {
		if cerr := tmp.Close(); cerr != nil {
			return errors.Join(cause, cerr)
		}
		return cause
	}
	defer func() {
		if cleanup {
			if rerr := os.Remove(tmpName); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				err = errors.Join(err, rerr)
			}
		}
	}()
	if cerr := tmp.Chmod(0o600); cerr != nil {
		return closeTmp(cerr)
	}
	if _, werr := tmp.Write([]byte(key)); werr != nil {
		return closeTmp(werr)
	}
	if serr := tmp.Sync(); serr != nil {
		return closeTmp(serr)
	}
	if cerr := tmp.Close(); cerr != nil {
		return cerr
	}
	cleanup = false
	if rerr := os.Rename(tmpName, target); rerr != nil {
		return rerr
	}
	return nil
}

// prepareCredentialsDir creates the managed credentials directory with owner-only
// permissions and rejects symlinked directories.
func (s *Server) prepareCredentialsDir(w http.ResponseWriter) (string, bool) {
	dir := s.managedCredentialsDir()
	if dir == "" {
		writeJSONError(w, http.StatusInternalServerError, "credentials_dir_unavailable", "managed credentials directory is not configured")
		return "", false
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		s.reportErr(fmt.Errorf("server: create managed credentials dir: %w", err))
		writeJSONError(w, http.StatusInternalServerError, "credentials_dir_unavailable", "failed to prepare managed credentials directory")
		return "", false
	}
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		writeJSONError(w, http.StatusInternalServerError, "credentials_dir_unavailable", "managed credentials directory is not a real directory")
		return "", false
	}
	return dir, true
}

// loadEffectiveEngineKey returns the effective credential for engineID, preferring the
// managed settings_ui file over an external api_key_file.
func (s *Server) loadEffectiveEngineKey(engineID string, spec config.EngineSpec) (string, bool) {
	managedPath, managedInfo := managedCredentialFile(s.managedCredentialsDir(), engineID)
	if managedInfo != nil {
		if key, ok := readCredentialKey(managedPath); ok {
			return key, true
		}
	}
	externalPath, externalInfo := externalCredentialFile(spec.APIKeyFile)
	if externalInfo != nil {
		if key, ok := readCredentialKey(externalPath); ok {
			return key, true
		}
	}
	return "", false
}

// credentialProbeHTTPClient builds a probe client that never follows redirects.
func (s *Server) credentialProbeHTTPClient() *http.Client {
	var transport http.RoundTripper
	if s.credentialProbeClient != nil {
		transport = s.credentialProbeClient.Transport
	}
	return &http.Client{
		Timeout:   credentialProbeTimeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// handlePutEngineCredential stores a managed api_key for an openai_http engine.
func (s *Server) handlePutEngineCredential(w http.ResponseWriter, r *http.Request) {
	engineID := strings.TrimSpace(r.PathValue("engineID"))
	if _, ok := s.lookupHTTPEngine(w, engineID); !ok {
		return
	}
	var req putEngineCredentialRequest
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	key, code, msg := sanitizeCredentialInput(req.APIKey)
	if code != "" {
		writeJSONError(w, http.StatusUnprocessableEntity, code, msg)
		return
	}
	dir, ok := s.prepareCredentialsDir(w)
	if !ok {
		return
	}
	target, err := acp.ResolveManagedCredentialPath(dir, engineID)
	if err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_engine_id", "engine id is not usable for a managed credential")
		return
	}
	if info, lerr := os.Lstat(target); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
		writeJSONError(w, http.StatusConflict, "credentials_path_unsafe", "managed credential path must not be a symlink")
		return
	}
	if err := writeCredentialFileAtomic(dir, target, key); err != nil {
		s.reportErr(fmt.Errorf("server: write managed credential: %w", err))
		writeJSONError(w, http.StatusInternalServerError, "credentials_write_failed", "failed to persist managed credential")
		return
	}
	if s.acp != nil {
		s.acp.InvalidateAPIKeyCache(engineID)
	}
	s.publishCredentialsUpdated()
	s.writeJSON(w, http.StatusOK, s.engineCredentialViewFor(engineID))
}

// handleDeleteEngineCredential removes the managed api_key for an openai_http engine.
func (s *Server) handleDeleteEngineCredential(w http.ResponseWriter, r *http.Request) {
	engineID := strings.TrimSpace(r.PathValue("engineID"))
	if _, ok := s.lookupHTTPEngine(w, engineID); !ok {
		return
	}
	if dir := s.managedCredentialsDir(); dir != "" {
		target, err := acp.ResolveManagedCredentialPath(dir, engineID)
		if err != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_engine_id", "engine id is not usable for a managed credential")
			return
		}
		info, lerr := os.Lstat(target)
		switch {
		case errors.Is(lerr, os.ErrNotExist):
			// Nothing to remove; still refresh caches and report current state.
		case lerr != nil:
			s.reportErr(fmt.Errorf("server: stat managed credential: %w", lerr))
			writeJSONError(w, http.StatusInternalServerError, "credentials_delete_failed", "failed to inspect managed credential")
			return
		case info.Mode()&os.ModeSymlink != 0:
			writeJSONError(w, http.StatusConflict, "credentials_path_unsafe", "managed credential path must not be a symlink")
			return
		default:
			if rerr := os.Remove(target); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				s.reportErr(fmt.Errorf("server: remove managed credential: %w", rerr))
				writeJSONError(w, http.StatusInternalServerError, "credentials_delete_failed", "failed to delete managed credential")
				return
			}
		}
	}
	if s.acp != nil {
		s.acp.InvalidateAPIKeyCache(engineID)
	}
	s.publishCredentialsUpdated()
	s.writeJSON(w, http.StatusOK, s.engineCredentialViewFor(engineID))
}

// handleTestEngineCredential probes an engine endpoint with a candidate or stored key.
// Redirects are never followed so a credential can only be sent to the configured host.
func (s *Server) handleTestEngineCredential(w http.ResponseWriter, r *http.Request) {
	engineID := strings.TrimSpace(r.PathValue("engineID"))
	spec, ok := s.lookupHTTPEngine(w, engineID)
	if !ok {
		return
	}
	var req putEngineCredentialRequest
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	key := ""
	if strings.TrimSpace(req.APIKey) != "" {
		sanitized, code, msg := sanitizeCredentialInput(req.APIKey)
		if code != "" {
			writeJSONError(w, http.StatusUnprocessableEntity, code, msg)
			return
		}
		key = sanitized
	} else {
		stored, found := s.loadEffectiveEngineKey(engineID, spec)
		if !found {
			writeJSONError(w, http.StatusUnprocessableEntity, "credentials_not_configured", "no managed or external credential is configured for this engine")
			return
		}
		key = stored
	}
	probeURL, err := buildCredentialProbeURL(spec.Endpoint)
	if err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_endpoint", scrubCredentialMessage(err.Error(), key))
		return
	}
	probeReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, probeURL, nil)
	if err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_endpoint", scrubCredentialMessage(err.Error(), key))
		return
	}
	probeReq.Header.Set("Authorization", "Bearer "+key)
	probeReq.Header.Set("Accept", "application/json")
	start := time.Now()
	resp, err := s.credentialProbeHTTPClient().Do(probeReq)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		s.writeJSON(w, http.StatusOK, credentialTestResponse{
			OK:         false,
			StatusCode: 0,
			LatencyMS:  latency,
			Message:    scrubCredentialMessage(err.Error(), key),
		})
		return
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			s.reportErr(fmt.Errorf("server: close credential probe response body: %w", cerr))
		}
	}()
	if _, derr := io.Copy(io.Discard, io.LimitReader(resp.Body, credentialProbeDrainBytes)); derr != nil {
		s.reportErr(fmt.Errorf("server: drain credential probe response body: %w", derr))
	}
	okStatus := resp.StatusCode >= 200 && resp.StatusCode < 300
	s.writeJSON(w, http.StatusOK, credentialTestResponse{
		OK:         okStatus,
		StatusCode: resp.StatusCode,
		LatencyMS:  latency,
		Message:    scrubCredentialMessage(fmt.Sprintf("endpoint responded with HTTP %d", resp.StatusCode), key),
	})
}

// ===== WebAuthn / Passkey Authentication (Pure-Go RFC 8949 CBOR + COSE) =====

const (
	passkeyChallengeTTL     = 5 * time.Minute
	maxPasskeyChallenges    = 128
	webAuthnUserIDKey       = "webauthn_user_id_v1"
	webAuthnRPDisplayName   = "Ace Lab"
	coseAlgES256            = -7
	coseAlgEdDSA            = -8
	coseAlgRS256            = -257
	cborMaxDepth            = 16
	cborMaxItems            = 1024
	cborMaxByteStringLength = 65536
)

type passkeyChallenge struct {
	Challenge string
	Kind      string // "registration" or "authentication"
	RPID      string
	Origin    string
	Name      string
	ExpiresAt time.Time
}

func decodeBase64URL(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("empty base64url value")
	}
	s = strings.TrimRight(s, "=")
	return base64.RawURLEncoding.DecodeString(s)
}

func decodeCBOR(data []byte, depth int) (any, []byte, error) {
	if depth > cborMaxDepth {
		return nil, nil, errors.New("cbor: nesting too deep")
	}
	if len(data) == 0 {
		return nil, nil, errors.New("cbor: unexpected EOF")
	}
	head := data[0]
	major := head >> 5
	ai := head & 0x1f
	rest := data[1:]

	readUint := func() (uint64, error) {
		switch {
		case ai < 24:
			return uint64(ai), nil
		case ai == 24:
			if len(rest) < 1 {
				return 0, errors.New("cbor: truncated uint8")
			}
			v := uint64(rest[0])
			rest = rest[1:]
			return v, nil
		case ai == 25:
			if len(rest) < 2 {
				return 0, errors.New("cbor: truncated uint16")
			}
			v := uint64(binary.BigEndian.Uint16(rest[:2]))
			rest = rest[2:]
			return v, nil
		case ai == 26:
			if len(rest) < 4 {
				return 0, errors.New("cbor: truncated uint32")
			}
			v := uint64(binary.BigEndian.Uint32(rest[:4]))
			rest = rest[4:]
			return v, nil
		case ai == 27:
			if len(rest) < 8 {
				return 0, errors.New("cbor: truncated uint64")
			}
			v := binary.BigEndian.Uint64(rest[:8])
			rest = rest[8:]
			return v, nil
		default:
			return 0, fmt.Errorf("cbor: unsupported additional info %d", ai)
		}
	}

	switch major {
	case 0:
		u, err := readUint()
		if err != nil {
			return nil, nil, err
		}
		if u > math.MaxInt64 {
			return u, rest, nil
		}
		return int64(u), rest, nil
	case 1:
		u, err := readUint()
		if err != nil {
			return nil, nil, err
		}
		if u > math.MaxInt64 {
			return nil, nil, errors.New("cbor: negative integer overflow")
		}
		return -1 - int64(u), rest, nil
	case 2:
		n, err := readUint()
		if err != nil {
			return nil, nil, err
		}
		if n > cborMaxByteStringLength || uint64(len(rest)) < n {
			return nil, nil, errors.New("cbor: invalid byte string length")
		}
		return append([]byte(nil), rest[:n]...), rest[n:], nil
	case 3:
		n, err := readUint()
		if err != nil {
			return nil, nil, err
		}
		if n > cborMaxByteStringLength || uint64(len(rest)) < n {
			return nil, nil, errors.New("cbor: invalid text string length")
		}
		return string(rest[:n]), rest[n:], nil
	case 4:
		n, err := readUint()
		if err != nil {
			return nil, nil, err
		}
		if n > cborMaxItems {
			return nil, nil, errors.New("cbor: array too large")
		}
		arr := make([]any, 0, n)
		for i := uint64(0); i < n; i++ {
			var elem any
			elem, rest, err = decodeCBOR(rest, depth+1)
			if err != nil {
				return nil, nil, err
			}
			arr = append(arr, elem)
		}
		return arr, rest, nil
	case 5:
		n, err := readUint()
		if err != nil {
			return nil, nil, err
		}
		if n > cborMaxItems {
			return nil, nil, errors.New("cbor: map too large")
		}
		m := make(map[any]any, n)
		for i := uint64(0); i < n; i++ {
			var k, v any
			k, rest, err = decodeCBOR(rest, depth+1)
			if err != nil {
				return nil, nil, err
			}
			v, rest, err = decodeCBOR(rest, depth+1)
			if err != nil {
				return nil, nil, err
			}
			switch kt := k.(type) {
			case int64, uint64, string:
				m[kt] = v
			default:
				return nil, nil, fmt.Errorf("cbor: unsupported map key type %T", k)
			}
		}
		return m, rest, nil
	case 7:
		switch ai {
		case 20:
			return false, rest, nil
		case 21:
			return true, rest, nil
		case 22, 23:
			return nil, rest, nil
		default:
			return nil, nil, fmt.Errorf("cbor: unsupported simple value %d", ai)
		}
	default:
		return nil, nil, fmt.Errorf("cbor: unsupported major type %d", major)
	}
}

func cborMapInt(m map[any]any, key int64) (int64, bool) {
	v, ok := m[key]
	if !ok {
		return 0, false
	}
	iv, ok := v.(int64)
	return iv, ok
}

func cborMapBytes(m map[any]any, key int64) ([]byte, bool) {
	v, ok := m[key]
	if !ok {
		return nil, false
	}
	bv, ok := v.([]byte)
	return bv, ok
}

func parseCOSEPublicKey(coseBytes []byte) (alg int, pub any, err error) {
	val, _, err := decodeCBOR(coseBytes, 0)
	if err != nil {
		return 0, nil, fmt.Errorf("decode COSE key: %w", err)
	}
	m, ok := val.(map[any]any)
	if !ok {
		return 0, nil, errors.New("COSE key must be a CBOR map")
	}
	kty, ok := cborMapInt(m, 1)
	if !ok {
		return 0, nil, errors.New("COSE key missing kty")
	}
	alg64, ok := cborMapInt(m, 3)
	if !ok {
		return 0, nil, errors.New("COSE key missing alg")
	}
	switch alg64 {
	case coseAlgES256:
		crv, ok := cborMapInt(m, -1)
		if !ok || kty != 2 || crv != 1 {
			return 0, nil, errors.New("ES256 key requires kty=2 and crv=1 (P-256)")
		}
		x, okX := cborMapBytes(m, -2)
		y, okY := cborMapBytes(m, -3)
		if !okX || !okY || len(x) != 32 || len(y) != 32 {
			return 0, nil, errors.New("ES256 key requires 32-byte x and y coordinates")
		}
		uncompressed := make([]byte, 1+32+32)
		uncompressed[0] = 0x04
		copy(uncompressed[1:33], x)
		copy(uncompressed[33:65], y)
		ecPub, cerr := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), uncompressed)
		if cerr != nil {
			return 0, nil, fmt.Errorf("ES256 point invalid on P-256: %w", cerr)
		}
		return coseAlgES256, ecPub, nil
	case coseAlgEdDSA:
		crv, ok := cborMapInt(m, -1)
		if !ok || kty != 1 || crv != 6 {
			return 0, nil, errors.New("EdDSA key requires kty=1 and crv=6 (Ed25519)")
		}
		x, okX := cborMapBytes(m, -2)
		if !okX || len(x) != ed25519.PublicKeySize {
			return 0, nil, errors.New("EdDSA key requires 32-byte public key")
		}
		return coseAlgEdDSA, ed25519.PublicKey(append([]byte(nil), x...)), nil
	case coseAlgRS256:
		if kty != 3 {
			return 0, nil, errors.New("RS256 key requires kty=3 (RSA)")
		}
		nBytes, okN := cborMapBytes(m, -1)
		eBytes, okE := cborMapBytes(m, -2)
		if !okN || !okE || len(nBytes) < 128 || len(nBytes) > 1024 || len(eBytes) == 0 || len(eBytes) > 8 {
			return 0, nil, errors.New("RS256 key has invalid modulus or exponent length")
		}
		eBig := new(big.Int).SetBytes(eBytes)
		if !eBig.IsInt64() || eBig.Int64() < 3 || eBig.Int64()%2 == 0 || eBig.Int64() > math.MaxInt32 {
			return 0, nil, errors.New("RS256 key has invalid public exponent")
		}
		return coseAlgRS256, &rsa.PublicKey{
			N: new(big.Int).SetBytes(nBytes),
			E: int(eBig.Int64()),
		}, nil
	default:
		return 0, nil, fmt.Errorf("unsupported COSE algorithm %d", alg64)
	}
}

func verifyCOSEAssertion(coseBytes, authData, clientDataJSON, signature []byte) error {
	alg, pub, err := parseCOSEPublicKey(coseBytes)
	if err != nil {
		return err
	}
	clientHash := sha256.Sum256(clientDataJSON)
	signedData := make([]byte, len(authData)+len(clientHash))
	copy(signedData, authData)
	copy(signedData[len(authData):], clientHash[:])

	switch alg {
	case coseAlgES256:
		ecPub, ok := pub.(*ecdsa.PublicKey)
		if !ok {
			return errors.New("invalid ES256 key")
		}
		digest := sha256.Sum256(signedData)
		if !ecdsa.VerifyASN1(ecPub, digest[:], signature) {
			return errors.New("ES256 signature verification failed")
		}
		return nil
	case coseAlgEdDSA:
		edPub, ok := pub.(ed25519.PublicKey)
		if !ok {
			return errors.New("invalid EdDSA key")
		}
		if !ed25519.Verify(edPub, signedData, signature) {
			return errors.New("EdDSA signature verification failed")
		}
		return nil
	case coseAlgRS256:
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("invalid RS256 key")
		}
		digest := sha256.Sum256(signedData)
		if err := rsa.VerifyPKCS1v15(rsaPub, crypto.SHA256, digest[:], signature); err != nil {
			return fmt.Errorf("RS256 signature verification failed: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("unsupported COSE algorithm %d", alg)
	}
}

func (s *Server) resolveWebAuthnRPAndOrigin(r *http.Request) (rpID, expectedOrigin string, err error) {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		norm, hostPort, ok := normalizeOrigin(origin)
		if !ok || !s.isAllowedOrigin(origin, r.Host) {
			return "", "", errors.New("origin not allowed for WebAuthn")
		}
		rp := hostPort
		if h, _, serr := net.SplitHostPort(hostPort); serr == nil {
			rp = h
		}
		rp = strings.Trim(strings.ToLower(rp), "[]")
		if rp == "" {
			return "", "", errors.New("empty relying party ID")
		}
		return rp, norm, nil
	}
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return "", "", errors.New("missing Host header for WebAuthn")
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		scheme = "https"
	}
	norm, hostPort, ok := normalizeOrigin(scheme + "://" + host)
	if !ok {
		return "", "", errors.New("invalid Host header for WebAuthn")
	}
	rp := hostPort
	if h, _, serr := net.SplitHostPort(hostPort); serr == nil {
		rp = h
	}
	rp = strings.Trim(strings.ToLower(rp), "[]")
	return rp, norm, nil
}

func (s *Server) ensureWebAuthnUserID(ctx context.Context) (string, error) {
	var id string
	// Atomic read-modify-write so two concurrent first requests cannot mint different WebAuthn
	// user handles and overwrite each other in app_settings.
	err := s.store.UpdateAppSettingJSON(ctx, webAuthnUserIDKey, func(existing []byte, found bool) (any, bool, error) {
		if found {
			var stored string
			if jerr := json.Unmarshal(existing, &stored); jerr != nil {
				return nil, false, fmt.Errorf("decode %s: %w", webAuthnUserIDKey, jerr)
			}
			if strings.TrimSpace(stored) != "" {
				id = stored
				return nil, false, nil
			}
		}
		raw := make([]byte, 32)
		if _, rerr := rand.Read(raw); rerr != nil {
			return nil, false, rerr
		}
		id = base64.RawURLEncoding.EncodeToString(raw)
		return id, true, nil
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

func (s *Server) issuePasskeyChallenge(kind, rpID, origin, name string) (challengeID, challengeB64 string, err error) {
	rawChal := make([]byte, 32)
	if _, err := rand.Read(rawChal); err != nil {
		return "", "", err
	}
	cid, err := generateHexToken(16)
	if err != nil {
		return "", "", err
	}
	challengeB64 = base64.RawURLEncoding.EncodeToString(rawChal)
	now := s.clock.Now()

	s.passkeyChallengeMu.Lock()
	defer s.passkeyChallengeMu.Unlock()
	if s.passkeyChallenges == nil {
		s.passkeyChallenges = make(map[string]passkeyChallenge)
	}
	for k, v := range s.passkeyChallenges {
		if now.After(v.ExpiresAt) {
			delete(s.passkeyChallenges, k)
		}
	}
	if len(s.passkeyChallenges) >= maxPasskeyChallenges {
		var oldestKey string
		var oldestExp time.Time
		for k, v := range s.passkeyChallenges {
			if oldestKey == "" || v.ExpiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.ExpiresAt
			}
		}
		if oldestKey != "" {
			delete(s.passkeyChallenges, oldestKey)
		}
	}
	s.passkeyChallenges[cid] = passkeyChallenge{
		Challenge: challengeB64,
		Kind:      kind,
		RPID:      rpID,
		Origin:    origin,
		Name:      name,
		ExpiresAt: now.Add(passkeyChallengeTTL),
	}
	return cid, challengeB64, nil
}

func (s *Server) consumePasskeyChallenge(challengeID, expectedKind string) (passkeyChallenge, bool) {
	cid := strings.TrimSpace(challengeID)
	if cid == "" {
		return passkeyChallenge{}, false
	}
	now := s.clock.Now()
	s.passkeyChallengeMu.Lock()
	defer s.passkeyChallengeMu.Unlock()
	rec, ok := s.passkeyChallenges[cid]
	if !ok {
		return passkeyChallenge{}, false
	}
	delete(s.passkeyChallenges, cid)
	if rec.Kind != expectedKind || now.After(rec.ExpiresAt) {
		return passkeyChallenge{}, false
	}
	return rec, true
}

func formatAAGUID(raw []byte) string {
	if len(raw) != 16 {
		return ""
	}
	h := hex.EncodeToString(raw)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

type webAuthnClientData struct {
	Type        string `json:"type"`
	Challenge   string `json:"challenge"`
	Origin      string `json:"origin"`
	CrossOrigin bool   `json:"crossOrigin"`
}

func verifyClientData(raw []byte, expectedType, expectedChallenge, expectedOrigin string) error {
	var cd webAuthnClientData
	if err := json.Unmarshal(raw, &cd); err != nil {
		return fmt.Errorf("invalid clientDataJSON: %w", err)
	}
	if cd.Type != expectedType {
		return fmt.Errorf("clientData type %q does not match %q", cd.Type, expectedType)
	}
	gotChal := strings.TrimRight(strings.TrimSpace(cd.Challenge), "=")
	if subtle.ConstantTimeCompare([]byte(gotChal), []byte(expectedChallenge)) != 1 {
		return errors.New("clientData challenge mismatch")
	}
	gotOrigin, _, ok := normalizeOrigin(cd.Origin)
	if !ok || gotOrigin != expectedOrigin {
		return fmt.Errorf("clientData origin %q does not match %q", cd.Origin, expectedOrigin)
	}
	if cd.CrossOrigin {
		return errors.New("cross-origin WebAuthn ceremonies are not allowed")
	}
	return nil
}

func (s *Server) handleListPasskeys(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListPasskeys(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"passkeys": list})
}

func (s *Server) handlePasskeyRegisterOptions(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	rpID, expectedOrigin, err := s.resolveWebAuthnRPAndOrigin(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_origin", err.Error())
		return
	}
	userID, err := s.ensureWebAuthnUserID(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	existing, err := s.store.ListPasskeys(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	exclude := make([]map[string]any, 0, len(existing))
	for _, pk := range existing {
		item := map[string]any{"type": "public-key", "id": pk.ID}
		if len(pk.Transports) > 0 {
			item["transports"] = pk.Transports
		}
		exclude = append(exclude, item)
	}
	cid, challenge, err := s.issuePasskeyChallenge("registration", rpID, expectedOrigin, strings.TrimSpace(req.Name))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "crypto_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"challenge_id": cid,
		"publicKey": map[string]any{
			"challenge": challenge,
			"rp": map[string]string{
				"id":   rpID,
				"name": webAuthnRPDisplayName,
			},
			"user": map[string]string{
				"id":          userID,
				"name":        "owner",
				"displayName": "Ace Lab Operator",
			},
			"pubKeyCredParams": []map[string]any{
				{"type": "public-key", "alg": coseAlgES256},
				{"type": "public-key", "alg": coseAlgEdDSA},
				{"type": "public-key", "alg": coseAlgRS256},
			},
			"timeout":            60000,
			"attestation":        "none",
			"excludeCredentials": exclude,
			"authenticatorSelection": map[string]any{
				"residentKey":        "preferred",
				"requireResidentKey": false,
				"userVerification":   "preferred",
			},
		},
	})
}

func (s *Server) handlePasskeyRegisterFinish(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ChallengeID string `json:"challenge_id"`
		Name        string `json:"name"`
		ID          string `json:"id"`
		RawID       string `json:"rawId"`
		Type        string `json:"type"`
		Response    struct {
			ClientDataJSON    string   `json:"clientDataJSON"`
			AttestationObject string   `json:"attestationObject"`
			Transports        []string `json:"transports"`
		} `json:"response"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if req.Type != "" && req.Type != "public-key" {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", "credential type must be public-key")
		return
	}
	chal, ok := s.consumePasskeyChallenge(req.ChallengeID, "registration")
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "invalid_challenge", "registration challenge missing or expired")
		return
	}
	clientDataBytes, err := decodeBase64URL(req.Response.ClientDataJSON)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", "invalid clientDataJSON encoding")
		return
	}
	if err := verifyClientData(clientDataBytes, "webauthn.create", chal.Challenge, chal.Origin); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", err.Error())
		return
	}
	attBytes, err := decodeBase64URL(req.Response.AttestationObject)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", "invalid attestationObject encoding")
		return
	}
	attVal, _, err := decodeCBOR(attBytes, 0)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", "invalid attestationObject CBOR")
		return
	}
	attMap, ok := attVal.(map[any]any)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", "attestationObject must be a CBOR map")
		return
	}
	authData, ok := attMap["authData"].([]byte)
	if !ok || len(authData) < 55 {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", "attestationObject missing valid authData")
		return
	}
	expectedRPHash := sha256.Sum256([]byte(chal.RPID))
	if subtle.ConstantTimeCompare(authData[:32], expectedRPHash[:]) != 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", "RP ID hash mismatch")
		return
	}
	flags := authData[32]
	if flags&0x01 == 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", "user presence flag not set")
		return
	}
	if flags&0x40 == 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", "attested credential data flag not set")
		return
	}
	signCount := binary.BigEndian.Uint32(authData[33:37])
	aaguid := formatAAGUID(authData[37:53])
	credIDLen := int(binary.BigEndian.Uint16(authData[53:55]))
	if credIDLen == 0 || len(authData) < 55+credIDLen+1 {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", "invalid attested credential ID length")
		return
	}
	credIDBytes := authData[55 : 55+credIDLen]
	credIDB64 := base64.RawURLEncoding.EncodeToString(credIDBytes)
	if req.ID != "" && strings.TrimRight(req.ID, "=") != credIDB64 {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", "credential ID mismatch")
		return
	}
	if req.RawID != "" && strings.TrimRight(req.RawID, "=") != credIDB64 {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", "credential rawId mismatch")
		return
	}
	pubTail := authData[55+credIDLen:]
	_, restAfterKey, err := decodeCBOR(pubTail, 0)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", "invalid COSE public key CBOR")
		return
	}
	rawCOSE := append([]byte(nil), pubTail[:len(pubTail)-len(restAfterKey)]...)
	alg, _, err := parseCOSEPublicKey(rawCOSE)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", err.Error())
		return
	}
	if _, exists, gerr := s.store.GetPasskey(r.Context(), credIDB64); gerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", gerr.Error())
		return
	} else if exists {
		writeJSONError(w, http.StatusConflict, "duplicate_passkey", "passkey is already registered")
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = strings.TrimSpace(chal.Name)
	}
	if name == "" {
		name = "Passkey"
	}
	if len(name) > 80 {
		name = name[:80]
	}
	transports := make([]string, 0, len(req.Response.Transports))
	for _, t := range req.Response.Transports {
		if tt := strings.TrimSpace(t); tt != "" {
			transports = append(transports, tt)
		}
	}
	rec := db.PasskeyRecord{
		ID:            credIDB64,
		Name:          name,
		PublicKeyCOSE: rawCOSE,
		Alg:           alg,
		AAGUID:        aaguid,
		Transports:    transports,
		SignCount:     signCount,
		CreatedAt:     s.clock.Now().Unix(),
	}
	if err := s.store.CreatePasskey(r.Context(), rec); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusCreated, map[string]any{"passkey": rec})
}

func (s *Server) handleRenamePasskey(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "missing passkey id")
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 80 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "passkey name must be 1..80 characters")
		return
	}
	updated, err := s.store.RenamePasskey(r.Context(), id, name)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if !updated {
		writeJSONError(w, http.StatusNotFound, "not_found", "passkey not found")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"id": id, "name": name})
}

func (s *Server) handleDeletePasskey(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "missing passkey id")
		return
	}
	deleted, err := s.store.DeletePasskey(r.Context(), id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if !deleted {
		writeJSONError(w, http.StatusNotFound, "not_found", "passkey not found")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func (s *Server) handlePasskeyLoginOptions(w http.ResponseWriter, r *http.Request) {
	rpID, expectedOrigin, err := s.resolveWebAuthnRPAndOrigin(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_origin", err.Error())
		return
	}
	passkeys, err := s.store.ListPasskeys(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if len(passkeys) == 0 {
		writeJSONError(w, http.StatusNotFound, "no_passkeys", "no passkeys registered")
		return
	}
	allow := make([]map[string]any, 0, len(passkeys))
	for _, pk := range passkeys {
		item := map[string]any{"type": "public-key", "id": pk.ID}
		if len(pk.Transports) > 0 {
			item["transports"] = pk.Transports
		}
		allow = append(allow, item)
	}
	cid, challenge, err := s.issuePasskeyChallenge("authentication", rpID, expectedOrigin, "")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "crypto_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"challenge_id": cid,
		"publicKey": map[string]any{
			"challenge":        challenge,
			"rpId":             rpID,
			"timeout":          60000,
			"userVerification": "preferred",
			"allowCredentials": allow,
		},
	})
}

func (s *Server) handlePasskeyLoginFinish(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ChallengeID string `json:"challenge_id"`
		ID          string `json:"id"`
		RawID       string `json:"rawId"`
		Type        string `json:"type"`
		Response    struct {
			ClientDataJSON    string `json:"clientDataJSON"`
			AuthenticatorData string `json:"authenticatorData"`
			Signature         string `json:"signature"`
			UserHandle        string `json:"userHandle"`
		} `json:"response"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if req.Type != "" && req.Type != "public-key" {
		writeJSONError(w, http.StatusBadRequest, "invalid_passkey", "credential type must be public-key")
		return
	}
	chal, ok := s.consumePasskeyChallenge(req.ChallengeID, "authentication")
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "invalid_challenge", "authentication challenge missing or expired")
		return
	}
	credID := strings.TrimRight(strings.TrimSpace(req.ID), "=")
	if credID == "" {
		credID = strings.TrimRight(strings.TrimSpace(req.RawID), "=")
	}
	rec, found, err := s.store.GetPasskey(r.Context(), credID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if !found {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "unknown passkey credential")
		return
	}
	clientDataBytes, err := decodeBase64URL(req.Response.ClientDataJSON)
	if err != nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid clientDataJSON encoding")
		return
	}
	if err := verifyClientData(clientDataBytes, "webauthn.get", chal.Challenge, chal.Origin); err != nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", err.Error())
		return
	}
	authData, err := decodeBase64URL(req.Response.AuthenticatorData)
	if err != nil || len(authData) < 37 {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid authenticatorData")
		return
	}
	expectedRPHash := sha256.Sum256([]byte(chal.RPID))
	if subtle.ConstantTimeCompare(authData[:32], expectedRPHash[:]) != 1 {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "RP ID hash mismatch")
		return
	}
	if authData[32]&0x01 == 0 {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "user presence flag not set")
		return
	}
	signCount := binary.BigEndian.Uint32(authData[33:37])
	if (rec.SignCount > 0 || signCount > 0) && signCount <= rec.SignCount {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "passkey sign count did not advance")
		return
	}
	sigBytes, err := decodeBase64URL(req.Response.Signature)
	if err != nil || len(sigBytes) == 0 {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid assertion signature")
		return
	}
	if err := verifyCOSEAssertion(rec.PublicKeyCOSE, authData, clientDataBytes, sigBytes); err != nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", err.Error())
		return
	}
	if err := s.store.UpdatePasskeyUsage(r.Context(), rec.ID, signCount, s.clock.Now().Unix()); err != nil {
		s.reportErr(err)
	}
	s.setAuthSessionCookie(w, r)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"passkey_id":    rec.ID,
	})
}
