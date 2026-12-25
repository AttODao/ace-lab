package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
)

const (
	// DefaultOutboxPollInterval is the default OutboxWorker polling interval.
	DefaultOutboxPollInterval = 5 * time.Second
	// DefaultOutboxRetryBackoff is the default initial backoff before retrying a failed delivery.
	DefaultOutboxRetryBackoff = 10 * time.Second
	// DefaultOutboxMaxRetryBackoff is the default cap for exponential retry backoff.
	DefaultOutboxMaxRetryBackoff = 5 * time.Minute
	// MaxOutboxSinks bounds sink count so delivered_mask fits in a positive signed 64-bit SQLite integer.
	MaxOutboxSinks = 62
)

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
