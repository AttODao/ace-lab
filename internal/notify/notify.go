// Package notify provides the non-blocking in-process EventBus, SQLite-backed
// OutboxWorker with deduplication and upsert resolution, and outbound NotificationSinks
// (Webhook HMAC-SHA256, WebPush, and Desktop).
package notify

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
)

const (
	// DefaultSubscriberBuffer is the default per-subscriber EventBus channel capacity.
	DefaultSubscriberBuffer = 64
	// DefaultOutboxPollInterval is the default OutboxWorker polling interval.
	DefaultOutboxPollInterval = 5 * time.Second
	// DefaultOutboxRetryBackoff is the default initial backoff before retrying a failed delivery.
	DefaultOutboxRetryBackoff = 10 * time.Second
	// DefaultOutboxMaxRetryBackoff is the default cap for exponential retry backoff.
	DefaultOutboxMaxRetryBackoff = 5 * time.Minute
	// MaxOutboxSinks bounds sink count so delivered_mask fits in a positive signed 64-bit SQLite integer.
	MaxOutboxSinks = 62
	// SignatureHeader is the HTTP header carrying the HMAC-SHA256 webhook signature.
	SignatureHeader = "X-Ace-Signature-256"
	// maxSinkResponseBytes limits draining HTTP error/success bodies from notification sinks.
	maxSinkResponseBytes = 4096
)

// Event represents a session, flow, or system event broadcast over EventBus.
type Event struct {
	Seq       int64  `json:"seq"`
	SessionID string `json:"session_id"`
	TurnSeq   int    `json:"turn_seq"`
	Layer     int    `json:"layer"`
	Kind      string `json:"kind"`
	Summary   string `json:"summary"`
	Payload   string `json:"payload,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

// Subscription receives events from EventBus until closed or evicted for being slow.
type Subscription struct {
	bus     *EventBus
	id      uint64
	ch      chan Event
	closed  bool
	evicted atomic.Bool
}

// C returns the read-only event channel for this subscription.
func (s *Subscription) C() <-chan Event {
	return s.ch
}

// Evicted reports whether the subscriber was dropped because its buffer filled up.
func (s *Subscription) Evicted() bool {
	return s.evicted.Load()
}

// Close unsubscribes and closes the subscription channel. Safe to call multiple times.
func (s *Subscription) Close() {
	s.bus.unsubscribe(s)
}

// EventBus is a non-blocking, goroutine-free in-process pub/sub bus that evicts
// slow subscribers instead of blocking Publish.
type EventBus struct {
	mu           sync.Mutex
	nextID       uint64
	defaultBuf   int
	subs         map[uint64]*Subscription
	evictedCount atomic.Int64
}

// NewEventBus constructs an EventBus with the given default subscriber buffer size.
func NewEventBus(defaultBuf int) *EventBus {
	if defaultBuf <= 0 {
		defaultBuf = DefaultSubscriberBuffer
	}
	return &EventBus{
		defaultBuf: defaultBuf,
		subs:       make(map[uint64]*Subscription),
	}
}

// Subscribe registers a new subscriber with bufferSize (defaults when <= 0).
func (b *EventBus) Subscribe(bufferSize int) *Subscription {
	if bufferSize <= 0 {
		bufferSize = b.defaultBuf
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nextID++
	sub := &Subscription{
		bus: b,
		id:  b.nextID,
		ch:  make(chan Event, bufferSize),
	}
	b.subs[sub.id] = sub
	return sub
}

func (b *EventBus) unsubscribe(sub *Subscription) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if sub.closed {
		return
	}
	sub.closed = true
	delete(b.subs, sub.id)
	close(sub.ch)
}

// Publish delivers ev to every active subscriber without blocking.
// Any subscriber whose buffer is full is immediately evicted and its channel closed.
func (b *EventBus) Publish(ev Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, sub := range b.subs {
		if sub.closed {
			delete(b.subs, id)
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			sub.evicted.Store(true)
			sub.closed = true
			delete(b.subs, id)
			close(sub.ch)
			b.evictedCount.Add(1)
		}
	}
}

// SubscriberCount returns the current number of active subscribers.
func (b *EventBus) SubscriberCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs)
}

// EvictedCount returns the total number of subscribers evicted due to slow reads.
func (b *EventBus) EvictedCount() int64 {
	return b.evictedCount.Load()
}

// Notification represents a persistent outbox notification row.
type Notification struct {
	ID                int64  `json:"id"`
	EventDedupKey     string `json:"event_dedup_key"`
	ExternalUpsertKey string `json:"external_upsert_key"`
	Tier              int    `json:"tier"`
	SessionID         string `json:"session_id,omitempty"`
	PayloadJSON       string `json:"payload_json"`
	DeliveredMask     int64  `json:"delivered_mask"`
}

// NotificationSink delivers outbox notifications and resolves them by external_upsert_key.
type NotificationSink interface {
	Name() string
	Deliver(ctx context.Context, n Notification) error
	Resolve(ctx context.Context, externalUpsertKey string) error
}

// EnqueueParams specifies a notification to insert into outbox_notifications.
type EnqueueParams struct {
	EventDedupKey     string
	ExternalUpsertKey string
	Tier              int
	SessionID         *string
	PayloadJSON       string
}

// OutboxOption configures an OutboxWorker.
type OutboxOption func(*OutboxWorker)

// WithClock sets an injectable Clock for OutboxWorker polling, backoff, and resolution timestamps.
func WithClock(clock config.Clock) OutboxOption {
	return func(w *OutboxWorker) {
		if clock != nil {
			w.clock = clock
		}
	}
}

// WithPollInterval configures the ticker interval used by Run.
func WithPollInterval(d time.Duration) OutboxOption {
	return func(w *OutboxWorker) {
		if d > 0 {
			w.pollInterval = d
		}
	}
}

// WithRetryBackoff configures the initial delay before retrying a notification after sink failure.
func WithRetryBackoff(d time.Duration) OutboxOption {
	return func(w *OutboxWorker) {
		if d >= 0 {
			w.retryBackoff = d
		}
	}
}

// WithMaxRetryBackoff configures the maximum cap for exponential retry backoff.
func WithMaxRetryBackoff(d time.Duration) OutboxOption {
	return func(w *OutboxWorker) {
		if d > 0 {
			w.maxRetryBackoff = d
		}
	}
}

// WithOnStartHook registers a callback invoked in Run immediately after its ticker is armed.
func WithOnStartHook(fn func()) OutboxOption {
	return func(w *OutboxWorker) {
		w.onStart = fn
	}
}

// WithOnPassHook registers a callback invoked after each ProcessOnce cycle in Run.
func WithOnPassHook(fn func(delivered, failed int, err error)) OutboxOption {
	return func(w *OutboxWorker) {
		w.onPass = fn
	}
}

// OutboxWorker delivers unresolved outbox_notifications rows to configured sinks with
// event_dedup_key deduplication, per-sink delivered_mask bit tracking, and injectable-clock retry.
type OutboxWorker struct {
	store           *db.Store
	sinks           []NotificationSink
	clock           config.Clock
	pollInterval    time.Duration
	retryBackoff    time.Duration
	maxRetryBackoff time.Duration
	onStart         func()
	onPass          func(delivered, failed int, err error)

	mu          sync.Mutex
	nextRetryAt map[int64]time.Time
	retryCounts map[int64]int
}

// NewOutboxWorker constructs an OutboxWorker bound to store and sinks.
func NewOutboxWorker(store *db.Store, sinks []NotificationSink, opts ...OutboxOption) (*OutboxWorker, error) {
	if store == nil {
		return nil, errors.New("notify: nil db store")
	}
	if len(sinks) > MaxOutboxSinks {
		return nil, fmt.Errorf("notify: too many sinks (%d > %d)", len(sinks), MaxOutboxSinks)
	}
	for i, s := range sinks {
		if s == nil {
			return nil, fmt.Errorf("notify: sink[%d] is nil", i)
		}
	}
	w := &OutboxWorker{
		store:           store,
		sinks:           append([]NotificationSink(nil), sinks...),
		clock:           config.RealClock{},
		pollInterval:    DefaultOutboxPollInterval,
		retryBackoff:    DefaultOutboxRetryBackoff,
		maxRetryBackoff: DefaultOutboxMaxRetryBackoff,
		nextRetryAt:     make(map[int64]time.Time),
		retryCounts:     make(map[int64]int),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	return w, nil
}

// Enqueue inserts a notification row deduplicated by EventDedupKey.
// Returns deduplicated == true when a row with the same EventDedupKey already exists.
func (w *OutboxWorker) Enqueue(ctx context.Context, p EnqueueParams) (id int64, deduplicated bool, err error) {
	if strings.TrimSpace(p.EventDedupKey) == "" {
		return 0, false, errors.New("notify: event_dedup_key is required")
	}
	if strings.TrimSpace(p.ExternalUpsertKey) == "" {
		return 0, false, errors.New("notify: external_upsert_key is required")
	}
	payload := p.PayloadJSON
	if payload == "" {
		payload = "{}"
	}
	if !json.Valid([]byte(payload)) {
		return 0, false, errors.New("notify: payload_json must be valid JSON")
	}
	var sessionID sql.NullString
	if p.SessionID != nil && *p.SessionID != "" {
		sessionID = sql.NullString{String: *p.SessionID, Valid: true}
	}

	res, err := w.store.Writer().ExecContext(ctx, `
		INSERT INTO outbox_notifications(event_dedup_key, external_upsert_key, tier, session_id, payload_json, delivered_mask, resolved_at)
		VALUES (?, ?, ?, ?, ?, 0, NULL)
		ON CONFLICT(event_dedup_key) DO NOTHING;`,
		p.EventDedupKey, p.ExternalUpsertKey, p.Tier, sessionID, payload,
	)
	if err != nil {
		return 0, false, fmt.Errorf("notify: insert outbox notification: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, false, fmt.Errorf("notify: outbox rows affected: %w", err)
	}
	if affected > 0 {
		newID, lerr := res.LastInsertId()
		if lerr != nil {
			return 0, false, fmt.Errorf("notify: outbox last insert id: %w", lerr)
		}
		return newID, false, nil
	}

	if qerr := w.store.Reader().QueryRowContext(ctx,
		`SELECT id FROM outbox_notifications WHERE event_dedup_key = ?;`,
		p.EventDedupKey,
	).Scan(&id); qerr != nil {
		return 0, true, fmt.Errorf("notify: lookup deduplicated outbox id: %w", qerr)
	}
	return id, true, nil
}

// ProcessOnce attempts delivery of all due, unresolved notifications across all sinks
// whose bit is not yet set in delivered_mask.
func (w *OutboxWorker) ProcessOnce(ctx context.Context) (delivered int, failed int, retErr error) {
	if len(w.sinks) == 0 {
		return 0, 0, nil
	}
	var allMask int64
	for i := range w.sinks {
		allMask |= 1 << uint(i)
	}

	rows, err := w.store.Reader().QueryContext(ctx, `
		SELECT id, event_dedup_key, external_upsert_key, tier, session_id, payload_json, delivered_mask
		FROM outbox_notifications
		WHERE resolved_at IS NULL AND (delivered_mask & ?) != ?
		ORDER BY id ASC;`,
		allMask, allMask,
	)
	if err != nil {
		return 0, 0, fmt.Errorf("notify: query pending outbox rows: %w", err)
	}

	var pending []Notification
	for rows.Next() {
		var n Notification
		var sid sql.NullString
		if serr := rows.Scan(&n.ID, &n.EventDedupKey, &n.ExternalUpsertKey, &n.Tier, &sid, &n.PayloadJSON, &n.DeliveredMask); serr != nil {
			cerr := rows.Close()
			return 0, 0, errors.Join(fmt.Errorf("notify: scan outbox row: %w", serr), cerr)
		}
		if sid.Valid {
			n.SessionID = sid.String
		}
		pending = append(pending, n)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return 0, 0, errors.Join(fmt.Errorf("notify: iterate outbox rows: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return 0, 0, fmt.Errorf("notify: close outbox rows: %w", cerr)
	}

	now := w.clock.Now()
	var errs []error
	for _, n := range pending {
		w.mu.Lock()
		retryAt, hasRetry := w.nextRetryAt[n.ID]
		w.mu.Unlock()
		if hasRetry && now.Before(retryAt) {
			continue
		}

		mask := n.DeliveredMask
		rowFailed := false
		for i, sink := range w.sinks {
			bit := int64(1) << uint(i)
			if mask&bit != 0 {
				continue
			}
			if derr := sink.Deliver(ctx, n); derr != nil {
				rowFailed = true
				failed++
				errs = append(errs, fmt.Errorf("notify: sink %q deliver id=%d: %w", sink.Name(), n.ID, derr))
				continue
			}
			if _, uerr := w.store.Writer().ExecContext(ctx,
				`UPDATE outbox_notifications SET delivered_mask = delivered_mask | ? WHERE id = ?;`,
				bit, n.ID,
			); uerr != nil {
				rowFailed = true
				failed++
				errs = append(errs, fmt.Errorf("notify: persist delivered_mask id=%d: %w", n.ID, uerr))
				continue
			}
			mask |= bit
			delivered++
		}

		w.mu.Lock()
		if rowFailed {
			w.retryCounts[n.ID]++
			if w.retryBackoff > 0 {
				delay := w.computeRetryDelay(w.retryCounts[n.ID])
				w.nextRetryAt[n.ID] = w.clock.Now().Add(delay)
			}
		} else if (mask & allMask) == allMask {
			delete(w.nextRetryAt, n.ID)
			delete(w.retryCounts, n.ID)
		}
		w.mu.Unlock()
	}
	return delivered, failed, errors.Join(errs...)
}

func (w *OutboxWorker) computeRetryDelay(failures int) time.Duration {
	if w.retryBackoff <= 0 || failures <= 0 {
		return 0
	}
	shift := failures - 1
	if shift > 8 {
		shift = 8
	}
	maxDelay := w.maxRetryBackoff
	if maxDelay <= 0 {
		maxDelay = DefaultOutboxMaxRetryBackoff
	}
	delay := w.retryBackoff
	for i := 0; i < shift; i++ {
		if delay >= maxDelay || delay > maxDelay/2 {
			return maxDelay
		}
		delay *= 2
	}
	if delay > maxDelay {
		return maxDelay
	}
	return delay
}

// Run polls ProcessOnce on each clock tick until ctx is canceled.
func (w *OutboxWorker) Run(ctx context.Context) error {
	ticker := w.clock.NewTicker(w.pollInterval)
	defer ticker.Stop()
	if w.onStart != nil {
		w.onStart()
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C():
			deliv, fail, err := w.ProcessOnce(ctx)
			if w.onPass != nil {
				w.onPass(deliv, fail, err)
			}
		}
	}
}

// Resolve marks all unresolved outbox rows matching externalUpsertKey with resolved_at
// and invokes Resolve on every configured sink.
func (w *OutboxWorker) Resolve(ctx context.Context, externalUpsertKey string) (int64, error) {
	if strings.TrimSpace(externalUpsertKey) == "" {
		return 0, errors.New("notify: external_upsert_key is required")
	}
	nowUnix := w.clock.Now().Unix()

	rows, err := w.store.Reader().QueryContext(ctx,
		`SELECT id FROM outbox_notifications WHERE external_upsert_key = ? AND resolved_at IS NULL;`,
		externalUpsertKey,
	)
	if err != nil {
		return 0, fmt.Errorf("notify: query unresolved outbox ids: %w", err)
	}
	var resolvedIDs []int64
	for rows.Next() {
		var id int64
		if serr := rows.Scan(&id); serr != nil {
			cerr := rows.Close()
			return 0, errors.Join(fmt.Errorf("notify: scan unresolved outbox id: %w", serr), cerr)
		}
		resolvedIDs = append(resolvedIDs, id)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return 0, errors.Join(fmt.Errorf("notify: iterate unresolved outbox ids: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return 0, fmt.Errorf("notify: close unresolved outbox rows: %w", cerr)
	}

	res, err := w.store.Writer().ExecContext(ctx, `
		UPDATE outbox_notifications
		SET resolved_at = ?
		WHERE external_upsert_key = ? AND resolved_at IS NULL;`,
		nowUnix, externalUpsertKey,
	)
	if err != nil {
		return 0, fmt.Errorf("notify: resolve outbox notifications: %w", err)
	}
	count, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("notify: resolve rows affected: %w", err)
	}

	w.mu.Lock()
	for _, id := range resolvedIDs {
		delete(w.nextRetryAt, id)
		delete(w.retryCounts, id)
	}
	w.mu.Unlock()

	var sinkErrs []error
	for _, sink := range w.sinks {
		if rerr := sink.Resolve(ctx, externalUpsertKey); rerr != nil {
			sinkErrs = append(sinkErrs, fmt.Errorf("notify: sink %q resolve %q: %w", sink.Name(), externalUpsertKey, rerr))
		}
	}
	return count, errors.Join(sinkErrs...)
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
	title := fmt.Sprintf("ace-lab [tier %d]", n.Tier)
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
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	cmd.WaitDelay = 500 * time.Millisecond
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("notify: desktop command %q failed: %w: %s", s.command, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Resolve is a no-op for OS desktop notifications.
func (s *DesktopSink) Resolve(_ context.Context, _ string) error {
	return nil
}
