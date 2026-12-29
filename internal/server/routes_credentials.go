package server

import (
	"errors"
	"fmt"
	"io"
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
