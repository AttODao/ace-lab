package notify

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
)

// WebPushSubscription represents a browser Web Push endpoint registration.
type WebPushSubscription struct {
	Endpoint string `json:"endpoint"`
}

// WebPushSink sends Web Push notification HTTP requests with optional VAPID ES256 auth headers.
type WebPushSink struct {
	publicKey  string
	privateKey *ecdsa.PrivateKey
	subject    string
	clock      config.Clock
	client     *http.Client

	mu   sync.RWMutex
	subs []WebPushSubscription
}

// NewWebPushSink constructs a WebPushSink using optional VAPID configuration.
func NewWebPushSink(publicKey, privateKeyFile, subject string, clock config.Clock, client *http.Client) (*WebPushSink, error) {
	if clock == nil {
		clock = config.RealClock{}
	}
	client = cloneNoRedirectClient(client, 10*time.Second)
	var priv *ecdsa.PrivateKey
	if strings.TrimSpace(privateKeyFile) != "" {
		raw, err := os.ReadFile(privateKeyFile)
		if err != nil {
			return nil, fmt.Errorf("notify: read webpush private key %s: %w", privateKeyFile, err)
		}
		block, _ := pem.Decode(raw)
		if block == nil {
			return nil, fmt.Errorf("notify: invalid PEM in webpush private key %s", privateKeyFile)
		}
		if k, eerr := x509.ParseECPrivateKey(block.Bytes); eerr == nil {
			priv = k
		} else if pkcs8, perr := x509.ParsePKCS8PrivateKey(block.Bytes); perr == nil {
			ec, ok := pkcs8.(*ecdsa.PrivateKey)
			if !ok {
				return nil, fmt.Errorf("notify: webpush private key %s is not ECDSA", privateKeyFile)
			}
			priv = ec
		} else {
			return nil, fmt.Errorf("notify: parse webpush private key %s: %w", privateKeyFile, errors.Join(eerr, perr))
		}
		if priv.Curve != elliptic.P256() {
			return nil, fmt.Errorf("notify: webpush private key %s must use P-256 curve, got %s", privateKeyFile, priv.Curve.Params().Name)
		}
	}
	return &WebPushSink{
		publicKey:  strings.TrimSpace(publicKey),
		privateKey: priv,
		subject:    strings.TrimSpace(subject),
		clock:      clock,
		client:     client,
	}, nil
}

// Name returns the sink name.
func (s *WebPushSink) Name() string { return "webpush" }

// AddSubscription registers a validated http(s) push endpoint.
func (s *WebPushSink) AddSubscription(sub WebPushSubscription) error {
	u, err := url.Parse(sub.Endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("notify: invalid webpush endpoint %q", sub.Endpoint)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subs = append(s.subs, sub)
	return nil
}

// Deliver posts the notification JSON payload to every registered Web Push endpoint.
func (s *WebPushSink) Deliver(ctx context.Context, n Notification) error {
	payload := json.RawMessage(n.PayloadJSON)
	if len(bytes.TrimSpace(payload)) == 0 {
		payload = json.RawMessage("{}")
	}
	return s.broadcast(ctx, map[string]any{
		"event_dedup_key":     n.EventDedupKey,
		"external_upsert_key": n.ExternalUpsertKey,
		"tier":                n.Tier,
		"session_id":          n.SessionID,
		"resolved":            false,
		"payload":             payload,
	})
}

// Resolve posts a resolution event for externalUpsertKey to every registered endpoint.
func (s *WebPushSink) Resolve(ctx context.Context, externalUpsertKey string) error {
	return s.broadcast(ctx, map[string]any{
		"external_upsert_key": externalUpsertKey,
		"resolved":            true,
	})
}

func (s *WebPushSink) broadcast(ctx context.Context, payload map[string]any) error {
	s.mu.RLock()
	subs := append([]WebPushSubscription(nil), s.subs...)
	s.mu.RUnlock()
	if len(subs) == 0 {
		return nil
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("notify: marshal webpush body: %w", err)
	}
	var errs []error
	for _, sub := range subs {
		if err := s.sendOne(ctx, sub.Endpoint, body); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *WebPushSink) sendOne(ctx context.Context, endpoint string, body []byte) error {
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("notify: build webpush request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("TTL", "60")
	if s.privateKey != nil && s.publicKey != "" {
		auth, aerr := s.buildVAPIDHeader(endpoint)
		if aerr != nil {
			return aerr
		}
		req.Header.Set("Authorization", auth)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("notify: webpush POST %s: %w", endpoint, err)
	}
	_, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, maxSinkResponseBytes))
	closeErr := resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.Join(fmt.Errorf("notify: webpush HTTP %d from %s", resp.StatusCode, endpoint), copyErr, closeErr)
	}
	return errors.Join(copyErr, closeErr)
}

func (s *WebPushSink) buildVAPIDHeader(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("notify: parse webpush audience: %w", err)
	}
	aud := u.Scheme + "://" + u.Host
	headerJSON, err := json.Marshal(map[string]string{"typ": "JWT", "alg": "ES256"})
	if err != nil {
		return "", fmt.Errorf("notify: marshal vapid header: %w", err)
	}
	claimsJSON, err := json.Marshal(map[string]any{
		"aud": aud,
		"exp": s.clock.Now().Add(12 * time.Hour).Unix(),
		"sub": s.subject,
	})
	if err != nil {
		return "", fmt.Errorf("notify: marshal vapid claims: %w", err)
	}
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	sum := sha256.Sum256([]byte(signingInput))
	r, sv, err := ecdsa.Sign(rand.Reader, s.privateKey, sum[:])
	if err != nil {
		return "", fmt.Errorf("notify: sign vapid jwt: %w", err)
	}
	var sig [64]byte
	r.FillBytes(sig[:32])
	sv.FillBytes(sig[32:])
	jwt := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig[:])
	return fmt.Sprintf("vapid t=%s, k=%s", jwt, s.publicKey), nil
}
