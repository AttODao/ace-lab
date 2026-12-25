package notify

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
)

func isolateEnv(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	runDir := filepath.Join(base, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatalf("mkdir runDir: %v", err)
	}
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "data"))
	t.Setenv("XDG_RUNTIME_DIR", runDir)
	return base
}

func openTestStore(t *testing.T, base string, clock config.Clock) *db.Store {
	t.Helper()
	blobStore, err := blobs.NewStore(filepath.Join(base, "blobs"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	store, err := db.Open(context.Background(), filepath.Join(base, "db", "core.db"), blobStore, db.WithClock(clock))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	return store
}

func TestEventBusSlowSubscriberNonBlockingAndEviction(t *testing.T) {
	isolateEnv(t)
	goroutinesBefore := runtime.NumGoroutine()

	bus := NewEventBus(64)
	healthy := bus.Subscribe(512)
	defer healthy.Close()
	stalled := bus.Subscribe(4)
	defer stalled.Close()

	const total = 500
	startCh := make(chan struct{})
	var pubWG sync.WaitGroup
	// Publish sequentially from one producer for strict seq order verification while
	// concurrent observers check SubscriberCount/EvictedCount under -race.
	pubWG.Add(2)
	go func() {
		defer pubWG.Done()
		<-startCh
		for i := 1; i <= total; i++ {
			bus.Publish(Event{
				Seq:       int64(i),
				SessionID: "s1",
				Kind:      "delta",
				Summary:   "ev",
			})
		}
	}()
	go func() {
		defer pubWG.Done()
		<-startCh
		for i := 0; i < total; i++ {
			if bus.SubscriberCount() < 0 || bus.EvictedCount() < 0 {
				t.Errorf("invalid bus counts")
			}
		}
	}()
	close(startCh)
	pubWG.Wait()

	if !stalled.Evicted() {
		t.Fatalf("expected slow subscriber to be evicted")
	}
	if bus.EvictedCount() != 1 {
		t.Fatalf("EvictedCount = %d, want 1", bus.EvictedCount())
	}
	if bus.SubscriberCount() != 1 {
		t.Fatalf("SubscriberCount = %d, want 1", bus.SubscriberCount())
	}

	// Drain stalled channel and verify it was closed cleanly.
	drainedStalled := 0
	for range stalled.C() {
		drainedStalled++
	}
	if drainedStalled > 4 {
		t.Fatalf("stalled subscriber buffered %d events > cap 4", drainedStalled)
	}

	// Healthy subscriber MUST receive all 500 events in strict seq order.
	for i := 1; i <= total; i++ {
		select {
		case ev, ok := <-healthy.C():
			if !ok {
				t.Fatalf("healthy subscriber closed early at %d", i)
			}
			if ev.Seq != int64(i) {
				t.Fatalf("healthy event seq = %d, want %d", ev.Seq, i)
			}
		default:
			t.Fatalf("healthy subscriber missing event %d", i)
		}
	}
	healthy.Close()
	if bus.SubscriberCount() != 0 {
		t.Fatalf("SubscriberCount after close = %d, want 0", bus.SubscriberCount())
	}
	goroutinesAfter := runtime.NumGoroutine()
	if goroutinesAfter > goroutinesBefore {
		t.Fatalf("goroutine leak: before=%d after=%d", goroutinesBefore, goroutinesAfter)
	}
}

func TestOutboxWorkerWebhookHMACDedupAndExternalUpsertResolve(t *testing.T) {
	base := isolateEnv(t)
	start := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	fc := config.NewFakeClock(start)
	store := openTestStore(t, base, fc)
	ctx := context.Background()

	// Seed a session row so FK session_id is valid.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(id, title, source, worktree_path, engine_id, model_id, behavior_profile_id, updated_at)
		VALUES ('s-notify-1', 'Notify Session', 'web', ?, 'eng', 'mod', 'prof', ?);`,
		filepath.Join(base, "wt"), start.Unix(),
	); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	secret := []byte("super-secret-hmac-key-for-tests")
	secretFile := filepath.Join(base, "webhook.secret")
	if err := os.WriteFile(secretFile, secret, 0o600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}

	type receivedReq struct {
		sig     string
		dedup   string
		upsert  string
		body    []byte
		payload map[string]any
	}
	var mu sync.Mutex
	var deliverReqs []receivedReq
	var resolveReqs []receivedReq
	var failNext atomic.Bool
	failNext.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if cerr := r.Body.Close(); cerr != nil {
			t.Errorf("close request body: %v", cerr)
		}
		var parsed map[string]any
		if jerr := json.Unmarshal(body, &parsed); jerr != nil {
			t.Errorf("unmarshal webhook body: %v", jerr)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		rec := receivedReq{
			sig:     r.Header.Get(SignatureHeader),
			dedup:   r.Header.Get("X-Ace-Event-Dedup-Key"),
			upsert:  r.Header.Get("X-Ace-Upsert-Key"),
			body:    body,
			payload: parsed,
		}
		if resolved, _ := parsed["resolved"].(bool); resolved {
			mu.Lock()
			resolveReqs = append(resolveReqs, rec)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		}
		if failNext.CompareAndSwap(true, false) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		mu.Lock()
		deliverReqs = append(deliverReqs, rec)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	whSink, err := NewWebhookSink(config.WebhookSinkConfig{
		Name:           "primary-hook",
		URL:            srv.URL,
		HMACSecretFile: secretFile,
		UpsertCapable:  true,
		TimeoutS:       5,
	}, srv.Client())
	if err != nil {
		t.Fatalf("NewWebhookSink: %v", err)
	}

	// Also verify DesktopSink disabled no-op and WebPushSink VAPID ES256 header generation.
	desktopSink := NewDesktopSink(false, "nonexistent-notify-send")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey: %v", err)
	}
	pemFile := filepath.Join(base, "vapid.pem")
	if err := os.WriteFile(pemFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write vapid pem: %v", err)
	}
	var pushAuth string
	pushSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pushAuth = r.Header.Get("Authorization")
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Errorf("drain push body: %v", err)
		}
		if cerr := r.Body.Close(); cerr != nil {
			t.Errorf("close push body: %v", cerr)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer pushSrv.Close()
	wpSink, err := NewWebPushSink("BPubKeyTest", pemFile, "mailto:ops@example.invalid", fc, pushSrv.Client())
	if err != nil {
		t.Fatalf("NewWebPushSink: %v", err)
	}
	if err := wpSink.AddSubscription(WebPushSubscription{Endpoint: pushSrv.URL}); err != nil {
		t.Fatalf("AddSubscription: %v", err)
	}

	worker, err := NewOutboxWorker(
		store,
		[]NotificationSink{whSink, desktopSink, wpSink},
		WithClock(fc),
		WithRetryBackoff(30*time.Second),
	)
	if err != nil {
		t.Fatalf("NewOutboxWorker: %v", err)
	}

	sid := "s-notify-1"
	id1, dedup1, err := worker.Enqueue(ctx, EnqueueParams{
		EventDedupKey:     "dedup-handoff-1",
		ExternalUpsertKey: "session:s-notify-1",
		Tier:              1,
		SessionID:         &sid,
		PayloadJSON:       `{"title":"Approval needed","summary":"Check status"}`,
	})
	if err != nil || dedup1 || id1 <= 0 {
		t.Fatalf("first Enqueue = (id=%d, dedup=%v, err=%v), want (id>0, false, nil)", id1, dedup1, err)
	}
	// Duplicate event_dedup_key must be suppressed.
	id2, dedup2, err := worker.Enqueue(ctx, EnqueueParams{
		EventDedupKey:     "dedup-handoff-1",
		ExternalUpsertKey: "session:s-notify-1",
		Tier:              1,
		SessionID:         &sid,
		PayloadJSON:       `{"title":"Duplicate"}`,
	})
	if err != nil || !dedup2 || id2 != id1 {
		t.Fatalf("duplicate Enqueue = (id=%d, dedup=%v, err=%v), want (id=%d, true, nil)", id2, dedup2, err, id1)
	}

	// Pass 1: Webhook returns 503 while desktop (bit 1) and webpush (bit 2) succeed.
	deliv, fail, perr := worker.ProcessOnce(ctx)
	if perr == nil || fail != 1 || deliv != 2 {
		t.Fatalf("pass 1 ProcessOnce = (deliv=%d, fail=%d, err=%v), want (2, 1, err!=nil)", deliv, fail, perr)
	}
	if !strings.HasPrefix(pushAuth, "vapid t=") || !strings.Contains(pushAuth, ", k=BPubKeyTest") {
		t.Fatalf("unexpected VAPID Authorization header: %q", pushAuth)
	}
	var mask int64
	if err := store.Reader().QueryRowContext(ctx, `SELECT delivered_mask FROM outbox_notifications WHERE id = ?;`, id1).Scan(&mask); err != nil {
		t.Fatalf("query delivered_mask: %v", err)
	}
	if mask != (1<<1)|(1<<2) {
		t.Fatalf("delivered_mask after pass 1 = %b, want %b", mask, (1<<1)|(1<<2))
	}

	// Before retry backoff elapses (advance 29s < 30s), ProcessOnce must skip retry.
	fc.Advance(29 * time.Second)
	deliv, fail, perr = worker.ProcessOnce(ctx)
	if perr != nil || deliv != 0 || fail != 0 {
		t.Fatalf("backoff hold ProcessOnce = (%d, %d, %v), want (0, 0, nil)", deliv, fail, perr)
	}

	// Advance past backoff (+1s == 30s): webhook retry succeeds, delivered_mask becomes 0b111.
	fc.Advance(1 * time.Second)
	deliv, fail, perr = worker.ProcessOnce(ctx)
	if perr != nil || deliv != 1 || fail != 0 {
		t.Fatalf("retry ProcessOnce = (%d, %d, %v), want (1, 0, nil)", deliv, fail, perr)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT delivered_mask FROM outbox_notifications WHERE id = ?;`, id1).Scan(&mask); err != nil {
		t.Fatalf("query delivered_mask after retry: %v", err)
	}
	if mask != 0b111 {
		t.Fatalf("delivered_mask after retry = %b, want 111", mask)
	}

	// Verify exact single HTTP delivery and exact X-Ace-Signature-256 HMAC.
	mu.Lock()
	if len(deliverReqs) != 1 {
		mu.Unlock()
		t.Fatalf("got %d successful deliveries, want 1", len(deliverReqs))
	}
	dreq := deliverReqs[0]
	mu.Unlock()
	wantSig := ComputeHMACSignature(secret, dreq.body)
	if dreq.sig != wantSig {
		t.Fatalf("X-Ace-Signature-256 = %q, want %q", dreq.sig, wantSig)
	}
	if dreq.dedup != "dedup-handoff-1" || dreq.upsert != "session:s-notify-1" {
		t.Fatalf("unexpected dedup/upsert headers: %q / %q", dreq.dedup, dreq.upsert)
	}

	// Resolve by external_upsert_key across session, flow_node, and job keys.
	resolvedCount, err := worker.Resolve(ctx, "session:s-notify-1")
	if err != nil || resolvedCount != 1 {
		t.Fatalf("Resolve(session) = (%d, %v), want (1, nil)", resolvedCount, err)
	}
	var resolvedAt sql.NullInt64
	if err := store.Reader().QueryRowContext(ctx, `SELECT resolved_at FROM outbox_notifications WHERE id = ?;`, id1).Scan(&resolvedAt); err != nil {
		t.Fatalf("query resolved_at: %v", err)
	}
	if !resolvedAt.Valid || resolvedAt.Int64 != fc.Now().Unix() {
		t.Fatalf("resolved_at = %v, want %d", resolvedAt, fc.Now().Unix())
	}

	mu.Lock()
	if len(resolveReqs) != 1 {
		mu.Unlock()
		t.Fatalf("got %d webhook resolve requests, want 1", len(resolveReqs))
	}
	rreq := resolveReqs[0]
	mu.Unlock()
	if rreq.sig != ComputeHMACSignature(secret, rreq.body) {
		t.Fatalf("resolve HMAC mismatch")
	}
	if rreq.payload["external_upsert_key"] != "session:s-notify-1" || rreq.payload["resolved"] != true {
		t.Fatalf("unexpected resolve payload: %v", rreq.payload)
	}

	// Also verify flow_node:<id> and job:<id> upsert resolution.
	for _, key := range []string{"flow_node:n42", "job:backup-daily"} {
		if _, _, err := worker.Enqueue(ctx, EnqueueParams{
			EventDedupKey:     "dedup-" + key,
			ExternalUpsertKey: key,
			Tier:              2,
			PayloadJSON:       `{"title":"alert"}`,
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", key, err)
		}
		n, rerr := worker.Resolve(ctx, key)
		if rerr != nil || n != 1 {
			t.Fatalf("Resolve(%s) = (%d, %v), want (1, nil)", key, n, rerr)
		}
	}
	var totalRows int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM outbox_notifications;`).Scan(&totalRows); err != nil {
		t.Fatalf("count outbox rows: %v", err)
	}
	if totalRows != 3 {
		t.Fatalf("outbox row count = %d, want 3 (duplicate suppressed)", totalRows)
	}
}
