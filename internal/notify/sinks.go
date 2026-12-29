package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/procutil"
)

const (
	// SignatureHeader is the HTTP header carrying the HMAC-SHA256 webhook signature.
	SignatureHeader = "X-Ace-Signature-256"
	// maxSinkResponseBytes limits draining HTTP error/success bodies from notification sinks.
	maxSinkResponseBytes = 4096
)

// Sink is an alias for NotificationSink for concise registration APIs.
type Sink = NotificationSink

// SinkBuildDeps supplies optional runtime dependencies to SinkBuilders.
type SinkBuildDeps struct {
	Clock      config.Clock
	HTTPClient *http.Client
}

// SinkBuilder constructs zero or more Sinks from NotificationsConfig.
type SinkBuilder func(cfg config.NotificationsConfig, deps SinkBuildDeps) ([]Sink, error)

type namedSinkBuilder struct {
	name    string
	builder SinkBuilder
}

// SinkRegistry holds ordered named SinkBuilders and validates built sinks.
type SinkRegistry struct {
	builders []namedSinkBuilder
}

// NewSinkRegistry creates a SinkRegistry pre-populated with the built-in
// webhooks, webpush, and desktop builders.
func NewSinkRegistry() *SinkRegistry {
	r := &SinkRegistry{}
	r.Register("webhooks", buildWebhookSinks)
	r.Register("webpush", buildWebPushSinks)
	r.Register("desktop", buildDesktopSinks)
	return r
}

// Register adds or replaces a named SinkBuilder in registration order.
func (r *SinkRegistry) Register(name string, b SinkBuilder) {
	if r == nil || strings.TrimSpace(name) == "" || b == nil {
		return
	}
	for i := range r.builders {
		if r.builders[i].name == name {
			r.builders[i].builder = b
			return
		}
	}
	r.builders = append(r.builders, namedSinkBuilder{name: name, builder: b})
}

// Build invokes all registered SinkBuilders and validates non-nil sinks,
// unique sink names, and the MaxOutboxSinks bitmask bound.
func (r *SinkRegistry) Build(cfg config.NotificationsConfig, deps SinkBuildDeps) ([]Sink, error) {
	if r == nil {
		return nil, errors.New("notify: nil sink registry")
	}
	var out []Sink
	seen := make(map[string]bool)
	for _, nb := range r.builders {
		built, err := nb.builder(cfg, deps)
		if err != nil {
			return nil, fmt.Errorf("notify: build %s sinks: %w", nb.name, err)
		}
		for _, s := range built {
			if s == nil {
				return nil, fmt.Errorf("notify: builder %q returned nil sink", nb.name)
			}
			sname := strings.TrimSpace(s.Name())
			if sname == "" {
				return nil, fmt.Errorf("notify: builder %q returned sink with empty name", nb.name)
			}
			if seen[sname] {
				return nil, fmt.Errorf("notify: duplicate sink name %q", sname)
			}
			seen[sname] = true
			out = append(out, s)
			if len(out) > MaxOutboxSinks {
				return nil, fmt.Errorf("notify: too many sinks (%d > %d)", len(out), MaxOutboxSinks)
			}
		}
	}
	return out, nil
}

func buildWebhookSinks(cfg config.NotificationsConfig, deps SinkBuildDeps) ([]Sink, error) {
	out := make([]Sink, 0, len(cfg.Webhooks))
	for _, wh := range cfg.Webhooks {
		sink, err := NewWebhookSink(wh, deps.HTTPClient)
		if err != nil {
			return nil, err
		}
		out = append(out, sink)
	}
	return out, nil
}

func buildWebPushSinks(cfg config.NotificationsConfig, deps SinkBuildDeps) ([]Sink, error) {
	if strings.TrimSpace(cfg.WebPushVAPIDPublicKey) == "" && strings.TrimSpace(cfg.WebPushVAPIDPrivateKeyFile) == "" {
		return nil, nil
	}
	sink, err := NewWebPushSink(cfg.WebPushVAPIDPublicKey, cfg.WebPushVAPIDPrivateKeyFile, cfg.WebPushSubject, deps.Clock, deps.HTTPClient)
	if err != nil {
		return nil, err
	}
	return []Sink{sink}, nil
}

func buildDesktopSinks(cfg config.NotificationsConfig, _ SinkBuildDeps) ([]Sink, error) {
	if !cfg.DesktopEnabled {
		return nil, nil
	}
	return []Sink{NewDesktopSink(true, cfg.DesktopCommand)}, nil
}

// ComputeHMACSignature returns "sha256=<lowercase hex hmac-sha256>" for body using secret.
func ComputeHMACSignature(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyHMACSignature verifies a "sha256=<hex>" HMAC-SHA256 header against body using secret
// in constant time via hmac.Equal on the decoded digest bytes.
func VerifyHMACSignature(secret, body []byte, sigHeader string) bool {
	if !strings.HasPrefix(sigHeader, "sha256=") {
		return false
	}
	gotHex := strings.TrimPrefix(sigHeader, "sha256=")
	got, err := hex.DecodeString(gotHex)
	if err != nil || len(got) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

func cloneNoRedirectClient(client *http.Client, defaultTimeout time.Duration) *http.Client {
	var cloned http.Client
	if client != nil {
		cloned = *client
	} else if defaultTimeout > 0 {
		cloned.Timeout = defaultTimeout
	}
	cloned.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &cloned
}

// WebhookSink delivers notifications and upsert resolutions over HTTP POST with optional
// HMAC-SHA256 signing via X-Ace-Signature-256.
type WebhookSink struct {
	name          string
	url           string
	secret        []byte
	upsertCapable bool
	timeout       time.Duration
	client        *http.Client
}

// NewWebhookSink constructs a WebhookSink from config.WebhookSinkConfig.
func NewWebhookSink(cfg config.WebhookSinkConfig, client *http.Client) (*WebhookSink, error) {
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, errors.New("notify: webhook URL is required")
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("notify: invalid webhook URL %q", cfg.URL)
	}
	var secret []byte
	if strings.TrimSpace(cfg.HMACSecretFile) != "" {
		raw, rerr := os.ReadFile(cfg.HMACSecretFile)
		if rerr != nil {
			return nil, fmt.Errorf("notify: read webhook secret %s: %w", cfg.HMACSecretFile, rerr)
		}
		secret = bytes.TrimSpace(raw)
	}
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = u.Host
	}
	timeout := time.Duration(cfg.TimeoutS) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &WebhookSink{
		name:          name,
		url:           cfg.URL,
		secret:        secret,
		upsertCapable: cfg.UpsertCapable,
		timeout:       timeout,
		client:        cloneNoRedirectClient(client, 0),
	}, nil
}

// Name returns the sink name.
func (s *WebhookSink) Name() string { return s.name }

type webhookDeliverBody struct {
	EventDedupKey     string          `json:"event_dedup_key"`
	ExternalUpsertKey string          `json:"external_upsert_key"`
	Tier              int             `json:"tier"`
	SessionID         string          `json:"session_id,omitempty"`
	Resolved          bool            `json:"resolved"`
	Payload           json.RawMessage `json:"payload"`
}

// Deliver posts the notification JSON payload with X-Ace-Signature-256 when a secret is configured.
func (s *WebhookSink) Deliver(ctx context.Context, n Notification) error {
	payload := json.RawMessage(n.PayloadJSON)
	if len(bytes.TrimSpace(payload)) == 0 {
		payload = json.RawMessage("{}")
	}
	body, err := json.Marshal(webhookDeliverBody{
		EventDedupKey:     n.EventDedupKey,
		ExternalUpsertKey: n.ExternalUpsertKey,
		Tier:              n.Tier,
		SessionID:         n.SessionID,
		Resolved:          false,
		Payload:           payload,
	})
	if err != nil {
		return fmt.Errorf("notify: marshal webhook body: %w", err)
	}
	return s.post(ctx, body, n.EventDedupKey, n.ExternalUpsertKey)
}

// Resolve posts an upsert resolution payload when UpsertCapable is true.
func (s *WebhookSink) Resolve(ctx context.Context, externalUpsertKey string) error {
	if !s.upsertCapable {
		return nil
	}
	body, err := json.Marshal(struct {
		ExternalUpsertKey string `json:"external_upsert_key"`
		Resolved          bool   `json:"resolved"`
	}{
		ExternalUpsertKey: externalUpsertKey,
		Resolved:          true,
	})
	if err != nil {
		return fmt.Errorf("notify: marshal webhook resolve body: %w", err)
	}
	return s.post(ctx, body, "", externalUpsertKey)
}

func (s *WebhookSink) post(ctx context.Context, body []byte, dedupKey, upsertKey string) error {
	reqCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("notify: build webhook request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if dedupKey != "" {
		req.Header.Set("X-Ace-Event-Dedup-Key", dedupKey)
	}
	if upsertKey != "" {
		req.Header.Set("X-Ace-Upsert-Key", upsertKey)
	}
	if len(s.secret) > 0 {
		req.Header.Set(SignatureHeader, ComputeHMACSignature(s.secret, body))
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("notify: webhook POST %s: %w", s.url, err)
	}
	_, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, maxSinkResponseBytes))
	closeErr := resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.Join(fmt.Errorf("notify: webhook HTTP %d from %s", resp.StatusCode, s.url), copyErr, closeErr)
	}
	return errors.Join(copyErr, closeErr)
}

// DesktopSink invokes a configured OS notification command (default "notify-send") directly without a shell.
type DesktopSink struct {
	enabled bool
	command string
}

// NewDesktopSink constructs a DesktopSink.
func NewDesktopSink(enabled bool, command string) *DesktopSink {
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		cmd = "notify-send"
	}
	return &DesktopSink{
		enabled: enabled,
		command: cmd,
	}
}

// Name returns the sink name.
func (s *DesktopSink) Name() string { return "desktop" }

// Deliver runs the desktop notification command directly when enabled.
func (s *DesktopSink) Deliver(ctx context.Context, n Notification) error {
	if !s.enabled {
		return nil
	}
	title := fmt.Sprintf("Ace Lab [tier %d]", n.Tier)
	body := n.ExternalUpsertKey
	if n.SessionID != "" {
		body = fmt.Sprintf("%s (%s)", n.ExternalUpsertKey, n.SessionID)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(n.PayloadJSON), &payload); err == nil {
		if t, ok := payload["title"].(string); ok && strings.TrimSpace(t) != "" {
			title = t
		}
		if m, ok := payload["summary"].(string); ok && strings.TrimSpace(m) != "" {
			body = m
		}
	}
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, s.command, "--", title, body)
	procutil.ConfigureCmdPGID(cmd, 500*time.Millisecond)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("notify: desktop command %q failed: %w: %s", s.command, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Resolve is a no-op for OS desktop notifications.
func (s *DesktopSink) Resolve(_ context.Context, _ string) error {
	return nil
}
