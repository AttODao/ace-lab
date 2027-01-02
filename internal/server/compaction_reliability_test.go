package server

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/notify"
)

// TestCompactionSummarizerDisablesToolsAndPreservesModelEffort verifies Stage 2 compaction
// summarization binds with DisableAllTools=true (no MCP servers, tool calls denied) while
// keeping the configured handoff model and effort verbatim.
func TestCompactionSummarizerDisablesToolsAndPreservesModelEffort(t *testing.T) {
	t.Parallel()
	var (
		mu              sync.Mutex
		summarizerParms []acp.DriverSessionParams
		summarizerTools []bool
	)
	var h *dispatchHarness
	drv := &flexStubDriver{
		onNewSession: func(_ context.Context, p acp.DriverSessionParams) (string, error) {
			if strings.HasPrefix(p.SessionID, "handoff-compact-") {
				pol, ok := h.mgr.PreToolUsePolicyLookup(p.SessionID)
				mu.Lock()
				summarizerParms = append(summarizerParms, p)
				summarizerTools = append(summarizerTools, ok && pol.DisableAllTools)
				mu.Unlock()
			}
			return "compact-acp-" + p.SessionID, nil
		},
		onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
			if strings.Contains(blocksText(blocks), "<untrusted-history>") {
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "COMPACT-SUMMARY"}, nil
			}
			// 800 input tokens over a 1000-token window -> 80% >= 75% handoff threshold.
			return acp.SessionPromptResult{
				StopReason: "end_turn",
				Text:       "ack",
				Usage:      &acp.SessionPromptUsage{InputTokens: 800},
			}, nil
		},
	}
	h = newDispatchHarness(t, dispatchHarnessOpts{driver: drv, supportsSessionLoad: true})
	sess := h.createSession("compact summarizer config", "act", false)
	// A frontier handoff model must be used with its configured effort verbatim.
	h.srv.bundle.Routing.Roles[config.RoleArchitect] = config.RoleBinding{
		Engine:          "flex-eng",
		Model:           "m-arch-frontier",
		BehaviorProfile: "test-prof",
		DefaultEffort:   "xhigh",
	}
	patchProfileContextPolicy(t, h, map[string]any{
		"context_policy": map[string]any{
			"handoff_threshold_pct": 75,
			"context_window_tokens": 1000,
		},
	})
	postSessionTurn(t, h, sess.ID, "turn one prompt")

	if got := len(queryCompactionEvents(t, h, sess.ID)); got != 1 {
		t.Fatalf("compaction events = %d, want 1", got)
	}
	mu.Lock()
	parms := append([]acp.DriverSessionParams(nil), summarizerParms...)
	noTools := append([]bool(nil), summarizerTools...)
	mu.Unlock()
	if len(parms) != 1 {
		t.Fatalf("bound summarizer sessions = %d, want 1", len(parms))
	}
	p := parms[0]
	if p.ModelID != "m-arch-frontier" {
		t.Fatalf("summarizer model = %q, want configured handoff model %q", p.ModelID, "m-arch-frontier")
	}
	if p.Effort != "xhigh" {
		t.Fatalf("summarizer effort = %q, want configured handoff effort %q", p.Effort, "xhigh")
	}
	if len(p.MCPServers) != 0 {
		t.Fatalf("summarizer MCP servers = %+v, want 0 (DisableAllTools)", p.MCPServers)
	}
	if p.Mode != "ask_plan" {
		t.Fatalf("summarizer mode = %q, want ask_plan", p.Mode)
	}
	if len(noTools) != 1 || !noTools[0] {
		t.Fatalf("summarizer PreToolUse DisableAllTools = %v, want [true]", noTools)
	}
}

// TestAutoCompactTurnUsesTurnCtxWithoutDeadlineAndCancelsCleanly verifies automatic
// compaction inherits the turn context unchanged (no artificial compaction timeout) and
// aborts without committing a checkpoint when that context is canceled.
func TestAutoCompactTurnUsesTurnCtxWithoutDeadlineAndCancelsCleanly(t *testing.T) {
	t.Parallel()
	t.Run("no artificial compaction deadline", func(t *testing.T) {
		var hasDeadline atomic.Bool
		var summarizerCalls atomic.Int32
		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				if strings.Contains(blocksText(blocks), "<untrusted-history>") {
					summarizerCalls.Add(1)
					_, dl := ctx.Deadline()
					hasDeadline.Store(dl)
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "DIRECT-SUMMARY"}, nil
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv, supportsSessionLoad: true})
		sess := h.createSession("auto compact no deadline", "act", false)
		postSessionTurn(t, h, sess.ID, "seed history prompt")
		row, lerr := h.srv.loadSessionRow(context.Background(), sess.ID)
		if lerr != nil {
			t.Fatalf("loadSessionRow: %v", lerr)
		}
		publish := h.srv.autoCompactTurn(context.Background(), row, row.TurnCount, 80)
		if publish == nil {
			t.Fatal("autoCompactTurn publish callback = nil, want committed checkpoint callback")
		}
		if got := summarizerCalls.Load(); got != 1 {
			t.Fatalf("summarizer calls = %d, want 1", got)
		}
		if hasDeadline.Load() {
			t.Fatal("summarizer turn context carried a deadline, want none (no artificial compaction timeout)")
		}
		publish()
		if got := len(queryCompactionEvents(t, h, sess.ID)); got != 1 {
			t.Fatalf("compaction events = %d, want 1", got)
		}
	})

	t.Run("turn cancellation aborts without committing", func(t *testing.T) {
		started := make(chan struct{}, 1)
		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				if strings.Contains(blocksText(blocks), "<untrusted-history>") {
					started <- struct{}{}
					<-ctx.Done()
					return acp.SessionPromptResult{}, ctx.Err()
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv, supportsSessionLoad: true})
		sess := h.createSession("auto compact canceled", "act", false)
		postSessionTurn(t, h, sess.ID, "cancel seed prompt")
		row, lerr := h.srv.loadSessionRow(context.Background(), sess.ID)
		if lerr != nil {
			t.Fatalf("loadSessionRow: %v", lerr)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan func(), 1)
		go func() { done <- h.srv.autoCompactTurn(ctx, row, row.TurnCount, 80) }()
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("compaction summarizer never started")
		}
		cancel()
		var publish func()
		select {
		case publish = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("autoCompactTurn did not return after turn context cancellation")
		}
		if publish != nil {
			t.Fatal("canceled auto-compaction returned a publish callback, want nil (no commit)")
		}
		if got := len(queryCompactionEvents(t, h, sess.ID)); got != 0 {
			t.Fatalf("compaction events after cancellation = %d, want 0", got)
		}
		refSet, prefixSet, pct := querySessionContextState(t, h, sess.ID)
		if !refSet || !prefixSet {
			t.Fatalf("canceled compaction must keep the live ACP session: ref=%v prefix=%v", refSet, prefixSet)
		}
		if pct != 0 {
			t.Fatalf("context_usage_pct after canceled compaction = %d, want 0", pct)
		}
	})
}

// TestPublishAssistantThenCompactOncePublishesContextCompactionOnce verifies the retry loop
// wrapper republishes the assistant message on every call but publishes the
// context_compaction state_delta event exactly once and strictly after the first assistant
// message.
func TestPublishAssistantThenCompactOncePublishesContextCompactionOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newDispatchHarness(t, dispatchHarnessOpts{})
	sess := h.createSession("compact publish once", "act", false)
	sub := h.bus.Subscribe(64)
	defer sub.Close()

	payloadJSON := `{"kind":"context_compaction","trigger":"auto_threshold"}`
	var assistantPublishes, compactPublishes atomic.Int32
	publishAssistant := func() {
		assistantPublishes.Add(1)
		if _, err := h.srv.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   sess.ID,
			TurnSeq:     1,
			Layer:       1,
			Kind:        "assistant_message",
			SummaryText: "assistant prose",
		}); err != nil {
			t.Errorf("publish assistant_message: %v", err)
		}
	}
	publishCompact := func() {
		compactPublishes.Add(1)
		pj := payloadJSON
		if _, err := h.srv.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   sess.ID,
			TurnSeq:     1,
			Layer:       1,
			Kind:        "state_delta",
			SummaryText: "COMPACT-ONCE",
			PayloadJSON: &pj,
		}); err != nil {
			t.Errorf("publish context_compaction: %v", err)
		}
	}

	wrapped := publishAssistantThenCompactOnce(publishAssistant, publishCompact)
	wrapped()
	wrapped()
	wrapped()

	if got := assistantPublishes.Load(); got != 3 {
		t.Fatalf("assistant publishes = %d, want 3", got)
	}
	if got := compactPublishes.Load(); got != 1 {
		t.Fatalf("compaction publishes = %d, want 1", got)
	}
	var rows int
	if qerr := h.store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND payload_json LIKE '%"context_compaction"%';`, sess.ID,
	).Scan(&rows); qerr != nil {
		t.Fatalf("count state_delta events: %v", qerr)
	}
	if rows != 1 {
		t.Fatalf("persisted state_delta events = %d, want 1", rows)
	}
	var kinds []string
	for i := 0; i < 4; i++ {
		ev := waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool { return ev.SessionID == sess.ID })
		kinds = append(kinds, ev.Kind)
	}
	wantKinds := []string{"assistant_message", "state_delta", "assistant_message", "assistant_message"}
	if strings.Join(kinds, ",") != strings.Join(wantKinds, ",") {
		t.Fatalf("EventBus event order = %v, want %v", kinds, wantKinds)
	}
	select {
	case extra := <-sub.C():
		t.Fatalf("unexpected extra EventBus event: %+v", extra)
	default:
	}
}

// TestEstimateContextPctCountsSpilledPayloadAndAttachmentBytes verifies the event-byte
// fallback estimation counts inlined payload_json and the CAS attachment byte_size of
// spilled >16 KiB events instead of undercounting them.
func TestEstimateContextPctCountsSpilledPayloadAndAttachmentBytes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newDispatchHarness(t, dispatchHarnessOpts{})
	sess := h.createSession("estimate spilled bytes", "act", false)

	const windowTokens = 10000
	inlineSummary := strings.Repeat("a", 1000)
	inlinePayload := `{"full_text":"` + strings.Repeat("b", 3000) + `"}`
	if _, err := h.store.InsertEvent(ctx, db.EventRecord{
		SessionID:   sess.ID,
		TurnSeq:     1,
		Layer:       1,
		Kind:        "assistant_message",
		SummaryText: inlineSummary,
		PayloadJSON: &inlinePayload,
		CreatedAt:   1,
	}); err != nil {
		t.Fatalf("insert inline event: %v", err)
	}

	const spilledBytes = 20000
	rec, perr := h.blobStore.PutBytes(ctx, bytes.Repeat([]byte("c"), spilledBytes), "text/plain")
	if perr != nil {
		t.Fatalf("blobs PutBytes: %v", perr)
	}
	if err := h.store.RecordAttachment(ctx, rec, 1); err != nil {
		t.Fatalf("RecordAttachment: %v", err)
	}
	if rec.ByteSize != spilledBytes {
		t.Fatalf("attachment byte_size = %d, want %d", rec.ByteSize, spilledBytes)
	}
	sha := rec.SHA256
	spilledSummary := strings.Repeat("d", 500)
	if _, err := h.store.InsertEvent(ctx, db.EventRecord{
		SessionID:         sess.ID,
		TurnSeq:           2,
		Layer:             1,
		Kind:              "assistant_message",
		SummaryText:       spilledSummary,
		PayloadBlobSHA256: &sha,
		CreatedAt:         2,
	}); err != nil {
		t.Fatalf("insert spilled event: %v", err)
	}

	// Non-double-counted total: MAX(summary_text, payload_json) for the inline full_text
	// event plus MAX(summary_text, CAS byte_size) for the spilled event.
	totalBytes := int64(len(inlinePayload) + spilledBytes)
	wantPct := int((((totalBytes + 3) / 4) * 100) / int64(windowTokens))
	doubleCounted := int64(len(inlineSummary) + len(inlinePayload) + len(spilledSummary) + spilledBytes)
	doublePct := int((((doubleCounted + 3) / 4) * 100) / int64(windowTokens))
	if doublePct == wantPct {
		t.Fatalf("test window too coarse: wantPct %d equals double-counted pct %d", wantPct, doublePct)
	}
	got := h.srv.estimateContextPctFromEventBytes(ctx, sess.ID, 0, windowTokens, "")
	if got != wantPct {
		t.Fatalf("estimateContextPctFromEventBytes = %d, want %d (exact non-double-counted total %d bytes)", got, wantPct, totalBytes)
	}
	if got == doublePct {
		t.Fatalf("estimate = %d equals double-counted pct %d (summary preview + payload counted twice)", got, doublePct)
	}
	// An event at or below the compaction boundary must not be counted.
	if boundary := h.srv.estimateContextPctFromEventBytes(ctx, sess.ID, 2, windowTokens, ""); boundary != 0 {
		t.Fatalf("estimate after turn 2 = %d, want 0 (no events strictly after the boundary)", boundary)
	}
}

// TestEstimateContextPctExcludesBinaryAttachments verifies binary user attachments
// (images/PDFs) and non-text CAS blobs never count toward context bytes, so a large PNG
// cannot trigger false 100% compaction.
func TestEstimateContextPctExcludesBinaryAttachments(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newDispatchHarness(t, dispatchHarnessOpts{})
	sess := h.createSession("estimate binary attachment", "act", false)

	const windowTokens = 10000
	const pngBytes = 2 << 20
	rec, perr := h.blobStore.PutBytes(ctx, bytes.Repeat([]byte("\x89PNG"), pngBytes/4), "image/png")
	if perr != nil {
		t.Fatalf("blobs PutBytes: %v", perr)
	}
	if err := h.store.RecordAttachment(ctx, rec, 1); err != nil {
		t.Fatalf("RecordAttachment: %v", err)
	}
	sha := rec.SHA256

	userText := strings.Repeat("u", 1000)
	if _, err := h.store.InsertEvent(ctx, db.EventRecord{
		SessionID:         sess.ID,
		TurnSeq:           1,
		Layer:             1,
		Kind:              "user_message",
		SummaryText:       userText,
		PayloadBlobSHA256: &sha,
		CreatedAt:         1,
	}); err != nil {
		t.Fatalf("insert user_message event: %v", err)
	}
	toolText := strings.Repeat("t", 1000)
	if _, err := h.store.InsertEvent(ctx, db.EventRecord{
		SessionID:         sess.ID,
		TurnSeq:           2,
		Layer:             1,
		Kind:              "tool_output",
		SummaryText:       toolText,
		PayloadBlobSHA256: &sha,
		CreatedAt:         2,
	}); err != nil {
		t.Fatalf("insert tool_output event: %v", err)
	}

	wantBytes := int64(len(userText) + len(toolText))
	wantPct := int((((wantBytes + 3) / 4) * 100) / int64(windowTokens))
	if wantPct != 5 {
		t.Fatalf("expected wantPct = 5 for %d text bytes, computed %d", wantBytes, wantPct)
	}
	got := h.srv.estimateContextPctFromEventBytes(ctx, sess.ID, 0, windowTokens, "")
	if got != wantPct {
		t.Fatalf("estimateContextPctFromEventBytes = %d, want %d (2 MiB PNG attachment must be excluded)", got, wantPct)
	}
	if got >= 100 {
		t.Fatalf("estimate = %d, want < 100 (binary attachment counted toward context)", got)
	}
}

// TestEstimateContextPctDoesNotDoubleCountSpilledAssistant verifies spilled >16 KiB
// assistant messages count their full text exactly once whether it lives in a CAS blob or
// in payload_json["full_text"].
func TestEstimateContextPctDoesNotDoubleCountSpilledAssistant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("spilled CAS text blob", func(t *testing.T) {
		h := newDispatchHarness(t, dispatchHarnessOpts{})
		sess := h.createSession("estimate spilled cas", "act", false)

		const windowTokens = 40000
		const previewBytes = 16 * 1024
		const fullBytes = 32 * 1024
		preview := strings.Repeat("p", previewBytes)
		rec, perr := h.blobStore.PutBytes(ctx, bytes.Repeat([]byte("x"), fullBytes), "text/plain")
		if perr != nil {
			t.Fatalf("blobs PutBytes: %v", perr)
		}
		if err := h.store.RecordAttachment(ctx, rec, 1); err != nil {
			t.Fatalf("RecordAttachment: %v", err)
		}
		sha := rec.SHA256
		if _, err := h.store.InsertEvent(ctx, db.EventRecord{
			SessionID:         sess.ID,
			TurnSeq:           1,
			Layer:             1,
			Kind:              "assistant_message",
			SummaryText:       preview,
			PayloadBlobSHA256: &sha,
			CreatedAt:         1,
		}); err != nil {
			t.Fatalf("insert spilled assistant event: %v", err)
		}

		wantBytes := int64(fullBytes)
		wantPct := int((((wantBytes + 3) / 4) * 100) / int64(windowTokens))
		if wantPct != 20 {
			t.Fatalf("expected wantPct = 20 for %d bytes, computed %d", wantBytes, wantPct)
		}
		doublePct := int((((int64(previewBytes+fullBytes) + 3) / 4) * 100) / int64(windowTokens))
		if doublePct != 30 {
			t.Fatalf("expected double-counted pct 30, computed %d", doublePct)
		}
		got := h.srv.estimateContextPctFromEventBytes(ctx, sess.ID, 0, windowTokens, "")
		if got != wantPct {
			t.Fatalf("estimateContextPctFromEventBytes = %d, want %d (MAX(preview, CAS bytes), not %d double-counted)", got, wantPct, doublePct)
		}
	})

	t.Run("spilled payload_json full_text", func(t *testing.T) {
		h := newDispatchHarness(t, dispatchHarnessOpts{})
		sess := h.createSession("estimate payload full_text", "act", false)

		const windowTokens = 40000
		const previewBytes = 16 * 1024
		const fullTextBytes = 32 * 1024
		preview := strings.Repeat("p", previewBytes)
		payload := `{"full_text":"` + strings.Repeat("y", fullTextBytes) + `"}`
		if _, err := h.store.InsertEvent(ctx, db.EventRecord{
			SessionID:   sess.ID,
			TurnSeq:     1,
			Layer:       1,
			Kind:        "assistant_message",
			SummaryText: preview,
			PayloadJSON: &payload,
			CreatedAt:   1,
		}); err != nil {
			t.Fatalf("insert spilled payload_json event: %v", err)
		}

		wantBytes := int64(len(payload))
		wantPct := int((((wantBytes + 3) / 4) * 100) / int64(windowTokens))
		if wantPct != 20 {
			t.Fatalf("expected wantPct = 20 for %d payload bytes, computed %d", wantBytes, wantPct)
		}
		doublePct := int((((int64(len(payload)+previewBytes) + 3) / 4) * 100) / int64(windowTokens))
		if doublePct != 30 {
			t.Fatalf("expected double-counted pct 30, computed %d", doublePct)
		}
		got := h.srv.estimateContextPctFromEventBytes(ctx, sess.ID, 0, windowTokens, "")
		if got != wantPct {
			t.Fatalf("estimateContextPctFromEventBytes = %d, want %d (MAX(summary_text, payload_json), not %d double-counted)", got, wantPct, doublePct)
		}
	})
}

// TestEstimateContextPctCountsUTF8Bytes verifies multibyte Japanese text is measured in
// UTF-8 bytes (3 bytes/char), not SQLite character counts.
func TestEstimateContextPctCountsUTF8Bytes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newDispatchHarness(t, dispatchHarnessOpts{})
	sess := h.createSession("estimate utf8 bytes", "act", false)

	const windowTokens = 10000
	userText := strings.Repeat("あ", 1000)
	assistantText := strings.Repeat("漢", 500)
	if len(userText) != 3000 || len(assistantText) != 1500 {
		t.Fatalf("unexpected UTF-8 lengths: user=%d assistant=%d", len(userText), len(assistantText))
	}
	if _, err := h.store.InsertEvent(ctx, db.EventRecord{
		SessionID:   sess.ID,
		TurnSeq:     1,
		Layer:       1,
		Kind:        "user_message",
		SummaryText: userText,
		CreatedAt:   1,
	}); err != nil {
		t.Fatalf("insert japanese user_message: %v", err)
	}
	if _, err := h.store.InsertEvent(ctx, db.EventRecord{
		SessionID:   sess.ID,
		TurnSeq:     2,
		Layer:       1,
		Kind:        "assistant_message",
		SummaryText: assistantText,
		CreatedAt:   2,
	}); err != nil {
		t.Fatalf("insert japanese assistant_message: %v", err)
	}

	wantBytes := int64(len(userText) + len(assistantText))
	wantPct := int((((wantBytes + 3) / 4) * 100) / int64(windowTokens))
	if wantPct != 11 {
		t.Fatalf("expected wantPct = 11 for %d UTF-8 bytes, computed %d", wantBytes, wantPct)
	}
	charCountPct := int((((int64(1000 + 500)) + 3) / 4) * 100 / int64(windowTokens))
	if charCountPct != 3 {
		t.Fatalf("expected character-count pct 3, computed %d", charCountPct)
	}
	got := h.srv.estimateContextPctFromEventBytes(ctx, sess.ID, 0, windowTokens, "")
	if got != wantPct {
		t.Fatalf("estimateContextPctFromEventBytes = %d, want %d (UTF-8 bytes, not %d character count)", got, wantPct, charCountPct)
	}
}
