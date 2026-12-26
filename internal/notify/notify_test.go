package notify

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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
	deadline := time.Now().Add(500 * time.Millisecond)
	for runtime.NumGoroutine() > goroutinesBefore && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	goroutinesAfter := runtime.NumGoroutine()
	if goroutinesAfter > goroutinesBefore {
		t.Fatalf("goroutine leak: before=%d after=%d", goroutinesBefore, goroutinesAfter)
	}
}

func TestEventBusPublishEphemeralDropsAt75PctWithoutEvicting(t *testing.T) {
	isolateEnv(t)

	bus := NewEventBus(64)
	healthy := bus.Subscribe(64)
	defer healthy.Close()
	// Buffer capacity 8 => 75% threshold is (8*3)/4 = 6.
	slow := bus.Subscribe(8)
	defer slow.Close()

	// Publish 10 ephemeral events: slow must accept first 6 and drop remaining 4 without eviction.
	for i := 1; i <= 10; i++ {
		bus.PublishEphemeral(Event{
			Seq:       0,
			SessionID: "s-eph",
			TurnSeq:   1,
			Layer:     1,
			Kind:      "stream_delta",
			Summary:   "eph-" + strconv.Itoa(i),
		})
	}

	if slow.Evicted() {
		t.Fatalf("slow subscriber must not be evicted by PublishEphemeral")
	}
	if bus.EvictedCount() != 0 {
		t.Fatalf("EvictedCount after PublishEphemeral = %d, want 0", bus.EvictedCount())
	}
	if bus.SubscriberCount() != 2 {
		t.Fatalf("SubscriberCount after PublishEphemeral = %d, want 2", bus.SubscriberCount())
	}
	if gotLen := len(slow.C()); gotLen != 6 {
		t.Fatalf("slow subscriber len = %d, want 6 (75%% of 8)", gotLen)
	}

	// Publish 2 persisted events: fills remaining 2 slots (6 -> 8) without evicting.
	for i := 1; i <= 2; i++ {
		bus.Publish(Event{
			Seq:       int64(i),
			SessionID: "s-eph",
			TurnSeq:   1,
			Layer:     1,
			Kind:      "assistant_message",
			Summary:   "crit-" + strconv.Itoa(i),
		})
	}
	if slow.Evicted() || bus.EvictedCount() != 0 {
		t.Fatalf("slow subscriber evicted prematurely at 100%% fill: evicted=%v count=%d", slow.Evicted(), bus.EvictedCount())
	}

	// One more persisted event overflows slow (100% full) and MUST evict it.
	bus.Publish(Event{
		Seq:       3,
		SessionID: "s-eph",
		TurnSeq:   1,
		Layer:     1,
		Kind:      "assistant_message",
		Summary:   "crit-3",
	})
	if !slow.Evicted() {
		t.Fatalf("expected slow subscriber to be evicted by Publish at 100%% fill")
	}
	if bus.EvictedCount() != 1 {
		t.Fatalf("EvictedCount = %d, want 1", bus.EvictedCount())
	}
	if bus.SubscriberCount() != 1 {
		t.Fatalf("SubscriberCount = %d, want 1", bus.SubscriberCount())
	}

	// Drain slow channel: must contain exact 6 ephemeral + 2 critical events, then closed.
	var slowEvents []Event
	for ev := range slow.C() {
		slowEvents = append(slowEvents, ev)
	}
	if len(slowEvents) != 8 {
		t.Fatalf("slow drained %d events, want 8", len(slowEvents))
	}
	for i := 0; i < 6; i++ {
		want := "eph-" + strconv.Itoa(i+1)
		if slowEvents[i].Kind != "stream_delta" || slowEvents[i].Summary != want {
			t.Fatalf("slow[%d] = (%q, %q), want (stream_delta, %q)", i, slowEvents[i].Kind, slowEvents[i].Summary, want)
		}
	}
	if slowEvents[6].Seq != 1 || slowEvents[7].Seq != 2 {
		t.Fatalf("slow critical tail = (%d, %d), want (1, 2)", slowEvents[6].Seq, slowEvents[7].Seq)
	}

	// Healthy subscriber must have received all 10 ephemeral + 3 critical events in order.
	if gotHealthy := len(healthy.C()); gotHealthy != 13 {
		t.Fatalf("healthy subscriber len = %d, want 13", gotHealthy)
	}
	for i := 1; i <= 10; i++ {
		ev := <-healthy.C()
		want := "eph-" + strconv.Itoa(i)
		if ev.Kind != "stream_delta" || ev.Summary != want {
			t.Fatalf("healthy eph %d = (%q, %q), want (stream_delta, %q)", i, ev.Kind, ev.Summary, want)
		}
	}
	for i := int64(1); i <= 3; i++ {
		ev := <-healthy.C()
		if ev.Seq != i {
			t.Fatalf("healthy crit seq = %d, want %d", ev.Seq, i)
		}
	}
}

func independentHMAC(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestOutboxWorkerWebhookHMACDedupAndExternalUpsertResolve(t *testing.T) {
	base := isolateEnv(t)
	start := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	fc := config.NewFakeClock(start)
	store := openTestStore(t, base, fc)
	ctx := context.Background()

	// Verify ComputeHMACSignature and VerifyHMACSignature against a fixed known-answer vector.
	const knownSig = "sha256=f7bc83f430538424b13298e6aa6fb143ef4d59a14946175997479dbc2d1a3cd8"
	gotKnown := ComputeHMACSignature([]byte("key"), []byte("The quick brown fox jumps over the lazy dog"))
	if !strings.HasPrefix(gotKnown, "sha256=") || len(gotKnown) != 71 || gotKnown != knownSig {
		t.Fatalf("known-answer HMAC = %q, want %q", gotKnown, knownSig)
	}
	if !VerifyHMACSignature([]byte("key"), []byte("The quick brown fox jumps over the lazy dog"), knownSig) {
		t.Fatalf("VerifyHMACSignature rejected valid known-answer vector")
	}
	for _, bad := range []string{
		"",
		"sha1=f7bc83f430538424b13298e6aa6fb143ef4d59a14946175997479dbc2d1a3cd8",
		"sha256=deadbeef",
		"sha256=" + strings.Repeat("z", 64),
		"sha256=0000000000000000000000000000000000000000000000000000000000000000",
	} {
		if VerifyHMACSignature([]byte("key"), []byte("The quick brown fox jumps over the lazy dog"), bad) {
			t.Fatalf("VerifyHMACSignature accepted invalid signature %q", bad)
		}
	}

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
	var failRemaining atomic.Int32
	failRemaining.Store(2)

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
		if failRemaining.Load() > 0 {
			failRemaining.Add(-1)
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
	var pushBody []byte
	pushSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pushAuth = r.Header.Get("Authorization")
		var rerr error
		pushBody, rerr = io.ReadAll(r.Body)
		if rerr != nil {
			t.Errorf("read push body: %v", rerr)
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

	type passResult struct {
		delivered int
		failed    int
		err       error
	}
	startedCh := make(chan struct{})
	passCh := make(chan passResult, 16)
	worker, err := NewOutboxWorker(
		store,
		[]NotificationSink{whSink, desktopSink, wpSink},
		WithClock(fc),
		WithPollInterval(10*time.Second),
		WithRetryBackoff(30*time.Second),
		WithMaxRetryBackoff(90*time.Second),
		WithOnStartHook(func() {
			close(startedCh)
		}),
		WithOnPassHook(func(delivered, failed int, err error) {
			passCh <- passResult{delivered: delivered, failed: failed, err: err}
		}),
	)
	if err != nil {
		t.Fatalf("NewOutboxWorker: %v", err)
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() {
		runDone <- worker.Run(runCtx)
	}()
	select {
	case <-startedCh:
	case <-time.After(5 * time.Second):
		cancelRun()
		t.Fatalf("timed out waiting for OutboxWorker.Run ticker to arm")
	}
	awaitPass := func() passResult {
		t.Helper()
		select {
		case pr := <-passCh:
			return pr
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for OutboxWorker.Run pass")
			return passResult{}
		}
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

	// Pass 1 (driven via worker.Run + FakeClock): Webhook returns 503 (#1 -> 1x=30s backoff),
	// while desktop (bit 1) and webpush (bit 2) succeed.
	fc.Advance(10 * time.Second)
	p1 := awaitPass()
	if p1.err == nil || p1.failed != 1 || p1.delivered != 2 {
		t.Fatalf("pass 1 = (%+v), want (delivered=2, failed=1, err!=nil)", p1)
	}
	if !strings.HasPrefix(pushAuth, "vapid t=") || !strings.Contains(pushAuth, ", k=BPubKeyTest") {
		t.Fatalf("unexpected VAPID Authorization header: %q", pushAuth)
	}
	var pushParsed map[string]any
	if err := json.Unmarshal(pushBody, &pushParsed); err != nil {
		t.Fatalf("unmarshal webpush body: %v", err)
	}
	nestedPushPayload, ok := pushParsed["payload"].(map[string]any)
	if !ok || nestedPushPayload["title"] != "Approval needed" || nestedPushPayload["summary"] != "Check status" {
		t.Fatalf("webpush payload was double-encoded or wrong: %#v", pushParsed["payload"])
	}
	var mask int64
	if err := store.Reader().QueryRowContext(ctx, `SELECT delivered_mask FROM outbox_notifications WHERE id = ?;`, id1).Scan(&mask); err != nil {
		t.Fatalf("query delivered_mask: %v", err)
	}
	if mask != (1<<1)|(1<<2) {
		t.Fatalf("delivered_mask after pass 1 = %b, want %b", mask, (1<<1)|(1<<2))
	}

	// Before 1x retry backoff elapses (advance 20s < 30s -> 2 poll ticks), must skip retry.
	fc.Advance(10 * time.Second)
	if pr := awaitPass(); pr.err != nil || pr.delivered != 0 || pr.failed != 0 {
		t.Fatalf("1x backoff hold +10s = %+v, want (0, 0, nil)", pr)
	}
	fc.Advance(10 * time.Second)
	if pr := awaitPass(); pr.err != nil || pr.delivered != 0 || pr.failed != 0 {
		t.Fatalf("1x backoff hold +20s = %+v, want (0, 0, nil)", pr)
	}

	// Advance to +30s (1x backoff): Webhook returns 503 (#2 -> 2x=60s backoff).
	fc.Advance(10 * time.Second)
	p2 := awaitPass()
	if p2.err == nil || p2.delivered != 0 || p2.failed != 1 {
		t.Fatalf("pass 2 (2nd 503) = %+v, want (0, 1, err!=nil)", p2)
	}

	// Verify 2x backoff (60s): ticks at +10s..+50s MUST skip retry.
	for step := 1; step <= 5; step++ {
		fc.Advance(10 * time.Second)
		if pr := awaitPass(); pr.err != nil || pr.delivered != 0 || pr.failed != 0 {
			t.Fatalf("2x backoff hold +%ds = %+v, want (0, 0, nil)", step*10, pr)
		}
	}

	// Advance to +60s (2x backoff elapsed): webhook returns 200, delivered_mask becomes 0b111.
	fc.Advance(10 * time.Second)
	p3 := awaitPass()
	if p3.err != nil || p3.delivered != 1 || p3.failed != 0 {
		t.Fatalf("pass 3 (recovery 200) = %+v, want (1, 0, nil)", p3)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT delivered_mask FROM outbox_notifications WHERE id = ?;`, id1).Scan(&mask); err != nil {
		t.Fatalf("query delivered_mask after retry: %v", err)
	}
	if mask != 0b111 {
		t.Fatalf("delivered_mask after retry = %b, want 111", mask)
	}
	worker.mu.Lock()
	_, hasRetryAt := worker.nextRetryAt[id1]
	_, hasRetryCnt := worker.retryCounts[id1]
	worker.mu.Unlock()
	if hasRetryAt || hasRetryCnt {
		t.Fatalf("expected retry maps cleaned on full delivery: hasRetryAt=%v hasRetryCnt=%v", hasRetryAt, hasRetryCnt)
	}

	cancelRun()
	if rerr := <-runDone; !errors.Is(rerr, context.Canceled) {
		t.Fatalf("worker.Run exit err = %v, want context.Canceled", rerr)
	}

	// Verify exact single HTTP delivery and exact X-Ace-Signature-256 HMAC using independent oracle.
	mu.Lock()
	if len(deliverReqs) != 1 {
		mu.Unlock()
		t.Fatalf("got %d successful deliveries, want 1", len(deliverReqs))
	}
	dreq := deliverReqs[0]
	mu.Unlock()
	wantSig := independentHMAC(secret, dreq.body)
	if !strings.HasPrefix(dreq.sig, "sha256=") || len(dreq.sig) != 71 || dreq.sig != wantSig {
		t.Fatalf("X-Ace-Signature-256 = %q, want %q", dreq.sig, wantSig)
	}
	if !VerifyHMACSignature(secret, dreq.body, dreq.sig) {
		t.Fatalf("VerifyHMACSignature failed on delivered request")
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
	wantResolveSig := independentHMAC(secret, rreq.body)
	if !strings.HasPrefix(rreq.sig, "sha256=") || len(rreq.sig) != 71 || rreq.sig != wantResolveSig {
		t.Fatalf("resolve HMAC = %q, want %q", rreq.sig, wantResolveSig)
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

func TestNotificationSinksSafetyAndWebPushJSON(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()

	// 1. Redirect rejection (3xx must fail as non-2xx without following redirect) for WebhookSink and WebPushSink.
	var redirectHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL, http.StatusFound)
	}))
	defer redirSrv.Close()

	whSink, err := NewWebhookSink(config.WebhookSinkConfig{
		Name:     "redir-hook",
		URL:      redirSrv.URL,
		TimeoutS: 5,
	}, redirSrv.Client())
	if err != nil {
		t.Fatalf("NewWebhookSink: %v", err)
	}
	if derr := whSink.Deliver(ctx, Notification{EventDedupKey: "d1", ExternalUpsertKey: "k1", PayloadJSON: `{"a":1}`}); derr == nil || !strings.Contains(derr.Error(), "302") {
		t.Fatalf("WebhookSink redirect err = %v, want HTTP 302 error", derr)
	}

	wpRedir, err := NewWebPushSink("", "", "", nil, redirSrv.Client())
	if err != nil {
		t.Fatalf("NewWebPushSink: %v", err)
	}
	if err := wpRedir.AddSubscription(WebPushSubscription{Endpoint: redirSrv.URL}); err != nil {
		t.Fatalf("AddSubscription: %v", err)
	}
	if derr := wpRedir.Deliver(ctx, Notification{EventDedupKey: "d1", ExternalUpsertKey: "k1", PayloadJSON: `{"a":1}`}); derr == nil || !strings.Contains(derr.Error(), "302") {
		t.Fatalf("WebPushSink redirect err = %v, want HTTP 302 error", derr)
	}
	if redirectHits.Load() != 0 {
		t.Fatalf("redirect target was hit %d times, want 0", redirectHits.Load())
	}

	// 2. WebPushSink rejects non-P256 private key at init.
	p384Key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey P384: %v", err)
	}
	der384, err := x509.MarshalECPrivateKey(p384Key)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey P384: %v", err)
	}
	p384File := filepath.Join(base, "vapid-p384.pem")
	if err := os.WriteFile(p384File, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der384}), 0o600); err != nil {
		t.Fatalf("write p384 pem: %v", err)
	}
	if _, err := NewWebPushSink("pub", p384File, "mailto:ops@example.invalid", nil, nil); err == nil || !strings.Contains(err.Error(), "P-256") {
		t.Fatalf("NewWebPushSink(P-384) err = %v, want P-256 rejection", err)
	}

	// 3. WebPushSink defaults empty/whitespace PayloadJSON to {} JSON object (not string).
	var gotEmptyBody []byte
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rerr error
		gotEmptyBody, rerr = io.ReadAll(r.Body)
		if rerr != nil {
			t.Errorf("read body: %v", rerr)
		}
		if cerr := r.Body.Close(); cerr != nil {
			t.Errorf("close body: %v", cerr)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer okSrv.Close()
	wpOK, err := NewWebPushSink("", "", "", nil, okSrv.Client())
	if err != nil {
		t.Fatalf("NewWebPushSink ok: %v", err)
	}
	if err := wpOK.AddSubscription(WebPushSubscription{Endpoint: okSrv.URL}); err != nil {
		t.Fatalf("AddSubscription ok: %v", err)
	}
	if err := wpOK.Deliver(ctx, Notification{EventDedupKey: "d2", ExternalUpsertKey: "k2", PayloadJSON: "   "}); err != nil {
		t.Fatalf("WebPushSink.Deliver empty payload: %v", err)
	}
	var parsedEmpty map[string]any
	if err := json.Unmarshal(gotEmptyBody, &parsedEmpty); err != nil {
		t.Fatalf("unmarshal empty payload body: %v", err)
	}
	obj, ok := parsedEmpty["payload"].(map[string]any)
	if !ok || len(obj) != 0 {
		t.Fatalf("empty WebPush payload = %#v, want empty JSON object {}", parsedEmpty["payload"])
	}

	// 4. DesktopSink passes "--" before title/body and kills process group on timeout/cancel.
	argsOut := filepath.Join(base, "desktop-args.txt")
	scriptPath := filepath.Join(base, "fake-notify-send.sh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + strconv.Quote(argsOut) + "\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake-notify-send.sh: %v", err)
	}
	ds := NewDesktopSink(true, scriptPath)
	if err := ds.Deliver(ctx, Notification{
		Tier:        1,
		PayloadJSON: `{"title":"--urgency=critical","summary":"hello"}`,
	}); err != nil {
		t.Fatalf("DesktopSink.Deliver: %v", err)
	}
	rawArgs, err := os.ReadFile(argsOut)
	if err != nil {
		t.Fatalf("read desktop args: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(rawArgs), "\n"), "\n")
	if len(lines) != 3 || lines[0] != "--" || lines[1] != "--urgency=critical" || lines[2] != "hello" {
		t.Fatalf("DesktopSink argv = %q, want [-- --urgency=critical hello]", lines)
	}

	childPIDFile := filepath.Join(base, "desktop-child.pid")
	childPIDTmp := childPIDFile + ".tmp"
	hangScript := filepath.Join(base, "fake-notify-hang.sh")
	hangBody := "#!/bin/sh\nsleep 60 &\necho $! > " + strconv.Quote(childPIDTmp) + " && mv " + strconv.Quote(childPIDTmp) + " " + strconv.Quote(childPIDFile) + "\nwait\n"
	if err := os.WriteFile(hangScript, []byte(hangBody), 0o700); err != nil {
		t.Fatalf("write fake-notify-hang.sh: %v", err)
	}
	dsHang := NewDesktopSink(true, hangScript)
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	deliverErrCh := make(chan error, 1)
	go func() {
		deliverErrCh <- dsHang.Deliver(cancelCtx, Notification{Tier: 1, PayloadJSON: `{"title":"t","summary":"s"}`})
	}()

	waitPIDCtx, waitPIDCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitPIDCancel()
	pidTick := time.NewTicker(5 * time.Millisecond)
	defer pidTick.Stop()
	for {
		if _, serr := os.Stat(childPIDFile); serr == nil {
			break
		} else if !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("stat desktop child pid file: %v", serr)
		}
		select {
		case derr := <-deliverErrCh:
			t.Fatalf("DesktopSink.Deliver exited before writing child pid: %v", derr)
		case <-waitPIDCtx.Done():
			t.Fatalf("timed out waiting for %s", childPIDFile)
		case <-pidTick.C:
		}
	}

	pidBytes, err := os.ReadFile(childPIDFile)
	if err != nil {
		t.Fatalf("read desktop child pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid desktop child pid %q: err=%v", strings.TrimSpace(string(pidBytes)), err)
	}

	cancel()
	select {
	case derr := <-deliverErrCh:
		if derr == nil {
			t.Fatalf("expected DesktopSink cancel error")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for canceled DesktopSink.Deliver to return")
	}

	checkCtx, checkCancel := context.WithTimeout(ctx, 2*time.Second)
	defer checkCancel()
	tk := time.NewTicker(5 * time.Millisecond)
	defer tk.Stop()
	for {
		kerr := syscall.Kill(pid, 0)
		if errors.Is(kerr, syscall.ESRCH) {
			break
		}
		if kerr != nil {
			t.Fatalf("unexpected kill(%d, 0) error: %v", pid, kerr)
		}
		select {
		case <-checkCtx.Done():
			t.Fatalf("desktop child pid %d survived process-group kill", pid)
		case <-tk.C:
		}
	}
}
