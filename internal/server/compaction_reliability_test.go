package server

import (
	"bytes"
	"context"
	"errors"
	"net/http"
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

// TestBackgroundAutoCompactIdlesImmediatelyThenCommits verifies that when prompt_queue is
// empty after a turn crossing the handoff threshold, the session transitions to 'idle' and
// publishes assistant_message immediately even while Stage 2 summarization is blocked; once
// unblocked, the compaction checkpoint commits and publishes state_delta + session_updated("compacted").
func TestBackgroundAutoCompactIdlesImmediatelyThenCommits(t *testing.T) {
	t.Parallel()
	summarizerEntered := make(chan struct{}, 1)
	summarizerRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseSummarizer := func() { releaseOnce.Do(func() { close(summarizerRelease) }) }
	defer releaseSummarizer()

	drv := &flexStubDriver{
		onPrompt: func(ctx context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
			if strings.Contains(blocksText(blocks), "<untrusted-history>") {
				summarizerEntered <- struct{}{}
				select {
				case <-summarizerRelease:
				case <-ctx.Done():
					return acp.SessionPromptResult{}, ctx.Err()
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "BG-COMPACT-SUMMARY"}, nil
			}
			return acp.SessionPromptResult{
				StopReason: "end_turn",
				Text:       "turn-1-immediate-answer",
				Usage:      &acp.SessionPromptUsage{InputTokens: 850},
			}, nil
		},
	}
	h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv, supportsSessionLoad: true})
	sess := h.createSession("bg auto compact immediate idle", "act", false)
	patchProfileContextPolicy(t, h, map[string]any{
		"context_policy": map[string]any{
			"handoff_threshold_pct": 75,
			"context_window_tokens": 1000,
		},
	})

	sub := h.bus.Subscribe(64)
	defer sub.Close()

	st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"content":  "turn 1 crossing threshold",
		"delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("post turn 1 status=%d body=%s", st, string(raw))
	}

	select {
	case <-summarizerEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("background compaction summarizer never started")
	}

	// While Stage 2 summarizer is still blocked, the session must already be idle and have
	// published both assistant_message and session_updated("turn_idle").
	if got := h.queryAttentionState(sess.ID); got != "idle" {
		t.Fatalf("attention_state while background summarizer is blocked = %q, want idle", got)
	}
	if h.srv.hasActiveDispatch(sess.ID) {
		t.Fatal("expected hasActiveDispatch == false while background auto-compaction runs")
	}
	waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
		return ev.SessionID == sess.ID && ev.Kind == "assistant_message" && ev.Summary == "turn-1-immediate-answer"
	})
	waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
		return ev.SessionID == sess.ID && ev.Kind == "session_updated" && strings.Contains(ev.Payload, `"turn_idle"`)
	})
	if got := len(queryCompactionEvents(t, h, sess.ID)); got != 0 {
		t.Fatalf("compaction events before summarizer release = %d, want 0", got)
	}

	releaseSummarizer()
	h.srv.bgWG.Wait()

	evs := queryCompactionEvents(t, h, sess.ID)
	if len(evs) != 1 || evs[0].summary != "BG-COMPACT-SUMMARY" {
		t.Fatalf("compaction events after release = %+v, want 1 with BG-COMPACT-SUMMARY", evs)
	}
	waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
		return ev.SessionID == sess.ID && ev.Kind == "state_delta" && strings.Contains(ev.Payload, `"context_compaction"`)
	})
	waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
		return ev.SessionID == sess.ID && ev.Kind == "session_updated" && strings.Contains(ev.Payload, `"compacted"`)
	})
}

// TestBackgroundAutoCompactCanceledOnStopAndNewTurn verifies that an in-flight background
// auto-compaction is canceled cleanly when StopSession is called or when a new user turn
// starts, leaving zero leaked summarizer sessions and zero stale compaction commits (S9).
func TestBackgroundAutoCompactCanceledOnStopAndNewTurn(t *testing.T) {
	t.Parallel()
	setupBlockedBGCompact := func(t *testing.T) (
		h *dispatchHarness,
		sessID string,
		summarizerSIDCh <-chan string,
		summarizerEntered <-chan struct{},
		summarizerCanceled <-chan struct{},
	) {
		t.Helper()
		sidCh := make(chan string, 2)
		entered := make(chan struct{}, 2)
		canceled := make(chan struct{}, 2)
		drv := &flexStubDriver{
			onNewSession: func(_ context.Context, p acp.DriverSessionParams) (string, error) {
				if strings.HasPrefix(p.SessionID, "handoff-compact-") {
					sidCh <- p.SessionID
				}
				return "acp-" + p.SessionID, nil
			},
			onPrompt: func(ctx context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				text := blocksText(blocks)
				if strings.Contains(text, "<untrusted-history>") {
					entered <- struct{}{}
					<-ctx.Done()
					canceled <- struct{}{}
					return acp.SessionPromptResult{}, ctx.Err()
				}
				if strings.Contains(text, "turn 2 supersedes") {
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-2-ok"}, nil
				}
				return acp.SessionPromptResult{
					StopReason: "end_turn",
					Text:       "turn-1-ok",
					Usage:      &acp.SessionPromptUsage{InputTokens: 850},
				}, nil
			},
		}
		h = newDispatchHarness(t, dispatchHarnessOpts{driver: drv, supportsSessionLoad: true})
		sess := h.createSession("bg compact cancel", "act", false)
		patchProfileContextPolicy(t, h, map[string]any{
			"context_policy": map[string]any{
				"handoff_threshold_pct": 75,
				"context_window_tokens": 1000,
			},
		})
		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "turn 1 trigger bg compact",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("post turn 1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("background summarizer never entered Prompt")
		}
		return h, sess.ID, sidCh, entered, canceled
	}

	t.Run("canceled_on_stop_session", func(t *testing.T) {
		t.Parallel()
		h, sessID, sidCh, _, canceled := setupBlockedBGCompact(t)
		sumSID := <-sidCh

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sessID+"/stop", map[string]any{})
		if st != http.StatusOK {
			t.Fatalf("stop status=%d body=%s", st, string(raw))
		}
		select {
		case <-canceled:
		case <-time.After(10 * time.Second):
			t.Fatal("background summarizer was not canceled by StopSession")
		}
		h.srv.bgWG.Wait()

		if got := len(queryCompactionEvents(t, h, sessID)); got != 0 {
			t.Fatalf("compaction events after StopSession cancel = %d, want 0", got)
		}
		if _, ok := h.mgr.PreToolUsePolicyLookup(sumSID); ok {
			t.Fatalf("summarizer session %s leaked in WorkerManager after StopSession", sumSID)
		}
	})

	t.Run("canceled_on_new_turn", func(t *testing.T) {
		t.Parallel()
		h, sessID, sidCh, _, canceled := setupBlockedBGCompact(t)
		sumSID := <-sidCh

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sessID+"/messages", map[string]any{
			"content":  "turn 2 supersedes bg compact",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("post turn 2 status=%d body=%s", st, string(raw))
		}
		select {
		case <-canceled:
		case <-time.After(10 * time.Second):
			t.Fatal("background summarizer was not canceled when Turn 2 started")
		}
		h.srv.bgWG.Wait()

		if got := h.queryAttentionState(sessID); got != "idle" {
			t.Fatalf("attention_state after Turn 2 = %q, want idle", got)
		}
		if got := len(queryCompactionEvents(t, h, sessID)); got != 0 {
			t.Fatalf("stale Turn 1 compaction events after Turn 2 = %d, want 0", got)
		}
		if _, ok := h.mgr.PreToolUsePolicyLookup(sumSID); ok {
			t.Fatalf("summarizer session %s leaked in WorkerManager after Turn 2", sumSID)
		}
	})
}

// TestQueuedFollowUpAutoCompactsBeforeDequeueOnCompactionLane verifies that when prompt_queue
// is non-empty, post-turn auto-compaction runs synchronously BEFORE dequeuing Turn N+1 and
// executes on acp.SubprocessLaneCompaction (unblocked even while SubprocessLaneMain is 100%
// saturated by another active session).
func TestQueuedFollowUpAutoCompactsBeforeDequeueOnCompactionLane(t *testing.T) {
	t.Parallel()
	blockerEntered := make(chan struct{}, 1)
	blockerRelease := make(chan struct{})
	turn1Entered := make(chan struct{}, 1)
	turn1Release := make(chan struct{})
	summarizerDone := make(chan struct{}, 1)
	turn2PromptCh := make(chan string, 1)

	var releaseBlockerOnce, releaseTurn1Once sync.Once
	releaseBlocker := func() { releaseBlockerOnce.Do(func() { close(blockerRelease) }) }
	releaseTurn1 := func() { releaseTurn1Once.Do(func() { close(turn1Release) }) }
	defer releaseBlocker()
	defer releaseTurn1()

	var (
		mu    sync.Mutex
		order []string
	)
	recordStep := func(step string) {
		mu.Lock()
		order = append(order, step)
		mu.Unlock()
	}

	drv := &flexStubDriver{
		onPrompt: func(ctx context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
			text := blocksText(blocks)
			switch {
			case strings.Contains(text, "BLOCKER_HOLD_MAIN_LANE"):
				blockerEntered <- struct{}{}
				select {
				case <-blockerRelease:
				case <-ctx.Done():
					return acp.SessionPromptResult{}, ctx.Err()
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "blocker-done"}, nil
			case strings.Contains(text, "<untrusted-history>"):
				recordStep("summarizer")
				defer func() { summarizerDone <- struct{}{} }()
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "QUEUED-COMPACT-SUMMARY"}, nil
			case strings.Contains(text, "QUEUED_TURN_2_PROMPT"):
				recordStep("turn2")
				turn2PromptCh <- text
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn2-done"}, nil
			default:
				recordStep("turn1")
				turn1Entered <- struct{}{}
				select {
				case <-turn1Release:
				case <-ctx.Done():
					return acp.SessionPromptResult{}, ctx.Err()
				}
				return acp.SessionPromptResult{
					StopReason: "end_turn",
					Text:       "turn1-done",
					Usage:      &acp.SessionPromptUsage{InputTokens: 850},
				}, nil
			}
		},
	}

	h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv, supportsSessionLoad: true})
	h.mgr.SetMaxWarmWorkers(2)

	blocker := h.createSession("main lane blocker", "act", false)
	sess := h.createSession("queued compact session", "act", false)
	patchProfileContextPolicy(t, h, map[string]any{
		"context_policy": map[string]any{
			"handoff_threshold_pct": 75,
			"context_window_tokens": 1000,
		},
	})

	st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+blocker.ID+"/messages", map[string]any{
		"content": "BLOCKER_HOLD_MAIN_LANE", "delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("post blocker status=%d body=%s", st, string(raw))
	}
	<-blockerEntered

	st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"content": "TURN_1_HIGH_USAGE", "delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("post turn1 status=%d body=%s", st, string(raw))
	}
	<-turn1Entered

	// Queue Turn 2 while Turn 1 is active, then shrink main lane cap to 1 so blocker
	// saturates SubprocessLaneMain 1/1 once Turn 1 finishes.
	st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"content": "QUEUED_TURN_2_PROMPT", "delivery": "queue",
	})
	if st != http.StatusAccepted {
		t.Fatalf("queue turn2 status=%d body=%s", st, string(raw))
	}
	h.mgr.SetMaxWarmWorkers(1)

	// Release Turn 1: compaction MUST succeed on SubprocessLaneCompaction even while
	// SubprocessLaneMain is 100% saturated by blocker.
	releaseTurn1()
	select {
	case <-summarizerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("queued compaction summarizer blocked on saturated SubprocessLaneMain instead of running on SubprocessLaneCompaction")
	}

	releaseBlocker()
	var turn2Text string
	select {
	case turn2Text = <-turn2PromptCh:
	case <-time.After(10 * time.Second):
		t.Fatal("queued Turn 2 never ran after compaction")
	}
	h.srv.bgWG.Wait()

	if !strings.Contains(turn2Text, "QUEUED-COMPACT-SUMMARY") {
		t.Fatalf("Turn 2 prompt did not include compacted summary:\n%s", turn2Text)
	}
	mu.Lock()
	gotOrder := append([]string(nil), order...)
	mu.Unlock()
	if len(gotOrder) != 3 || gotOrder[0] != "turn1" || gotOrder[1] != "summarizer" || gotOrder[2] != "turn2" {
		t.Fatalf("execution order = %v, want [turn1 summarizer turn2]", gotOrder)
	}
	if got := len(queryCompactionEvents(t, h, sess.ID)); got != 1 {
		t.Fatalf("compaction events = %d, want 1", got)
	}
}

// TestBackgroundAutoCompactArchiveCancelAndDeleteCleanup verifies that archiving a session
// cancels any in-flight background auto-compaction with 0 reportErr calls and 0 commits (S9),
// and deleting a session cleans up SessionCoordinator map entries.
func TestBackgroundAutoCompactArchiveCancelAndDeleteCleanup(t *testing.T) {
	t.Parallel()

	t.Run("archive_cancels_bg_compaction_with_zero_errors", func(t *testing.T) {
		t.Parallel()
		summarizerEntered := make(chan struct{}, 1)
		summarizerCanceled := make(chan struct{}, 1)
		var (
			errMu   sync.Mutex
			repErrs []error
		)
		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				if strings.Contains(blocksText(blocks), "<untrusted-history>") {
					summarizerEntered <- struct{}{}
					<-ctx.Done()
					summarizerCanceled <- struct{}{}
					return acp.SessionPromptResult{}, ctx.Err()
				}
				return acp.SessionPromptResult{
					StopReason: "end_turn",
					Text:       "turn-1-answer",
					Usage:      &acp.SessionPromptUsage{InputTokens: 850},
				}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{
			driver:              drv,
			supportsSessionLoad: true,
			onError: func(err error) {
				errMu.Lock()
				repErrs = append(repErrs, err)
				errMu.Unlock()
			},
		})
		sess := h.createSession("archive cancels bg compact", "act", false)
		patchProfileContextPolicy(t, h, map[string]any{
			"context_policy": map[string]any{
				"handoff_threshold_pct": 75,
				"context_window_tokens": 1000,
			},
		})

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "trigger bg compact", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("post turn status=%d body=%s", st, string(raw))
		}
		select {
		case <-summarizerEntered:
		case <-time.After(10 * time.Second):
			t.Fatal("background compaction summarizer never started")
		}

		// Archive the session while background compaction is in flight.
		st, raw = h.doJSON(http.MethodPatch, "/api/v1/sessions/"+sess.ID, map[string]any{
			"attention_state": "archived",
		})
		if st != http.StatusOK {
			t.Fatalf("PATCH archive status=%d body=%s", st, string(raw))
		}
		select {
		case <-summarizerCanceled:
		case <-time.After(5 * time.Second):
			t.Fatal("archiving did not cancel in-flight background auto-compaction")
		}
		h.srv.bgWG.Wait()

		if got := len(queryCompactionEvents(t, h, sess.ID)); got != 0 {
			t.Fatalf("compaction events after archive cancel = %d, want 0 (S9)", got)
		}
		errMu.Lock()
		gotErrs := append([]error(nil), repErrs...)
		errMu.Unlock()
		if len(gotErrs) != 0 {
			t.Fatalf("reportErr calls after archive cancel = %v, want 0", gotErrs)
		}
	})

	t.Run("delete_session_cleans_up_coordinator_maps", func(t *testing.T) {
		t.Parallel()
		h := newDispatchHarness(t, dispatchHarnessOpts{})
		sess := h.createSession("delete cleans coordinator", "act", false)

		coord := h.srv.coordinator()
		coord.BumpTurnGen(sess.ID)
		_, _, cleanup := coord.RegisterAutoCompact(sess.ID, context.Background())
		defer cleanup()

		st, raw := h.doJSON(http.MethodDelete, "/api/v1/sessions/"+sess.ID, nil)
		if st != http.StatusOK {
			t.Fatalf("DELETE session status=%d body=%s", st, string(raw))
		}

		coord.dispatchMu.Lock()
		_, hasCancel := coord.autoCompactCancels[sess.ID]
		_, hasGen := coord.autoCompactGen[sess.ID]
		_, hasTurnGen := coord.turnGen[sess.ID]
		coord.dispatchMu.Unlock()
		if hasCancel || hasGen || hasTurnGen {
			t.Fatalf("coordinator map entries survived delete: cancel=%t gen=%t turnGen=%t",
				hasCancel, hasGen, hasTurnGen)
		}
	})
}

// TestBackgroundAutoCompactCancelSkipsLockAndUsesCommitClock verifies that a canceled
// compaction after Stage 2 returns context.Canceled before acquiring LockSessionMutationContext,
// and that background auto-compaction stamps commit-time updated_at/created_at and publishes
// state_delta + session_updated("compacted") while holding LockSessionMutationContext.
func TestBackgroundAutoCompactCancelSkipsLockAndUsesCommitClock(t *testing.T) {
	t.Parallel()

	t.Run("canceled_compaction_skips_mutation_lock", func(t *testing.T) {
		t.Parallel()
		var (
			h         *dispatchHarness
			sessID    string
			cancelCtx context.CancelFunc
			relMut    func()
		)
		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				if strings.Contains(blocksText(blocks), "<untrusted-history>") {
					// Hold LockSessionMutation while canceling compaction ctx before returning:
					// compactSessionInPlaceDeferredWithStage2Timeout MUST check ctx.Err() before
					// acquiring LockSessionMutationContext and return immediately without blocking.
					relMut = h.srv.coordinator().LockSessionMutation(sessID)
					cancelCtx()
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "SHOULD-NOT-COMMIT"}, nil
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-1-ok"}, nil
			},
		}
		h = newDispatchHarness(t, dispatchHarnessOpts{driver: drv, supportsSessionLoad: true})
		sess := h.createSession("canceled skips mutation lock", "act", false)
		sessID = sess.ID

		if st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "turn 1", "delivery": "send",
		}); st != http.StatusAccepted {
			t.Fatalf("post turn 1 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		row, err := h.srv.loadSessionRow(context.Background(), sess.ID)
		if err != nil {
			t.Fatalf("loadSessionRow: %v", err)
		}
		compCtx, cancel := context.WithCancel(context.Background())
		cancelCtx = cancel
		defer cancel()

		doneCh := make(chan error, 1)
		go func() {
			_, _, cerr := h.srv.compactSessionInPlaceDeferredWithStage2Timeout(compCtx, row, row.TurnCount, 85, "auto_threshold", 0)
			doneCh <- cerr
		}()

		select {
		case cerr := <-doneCh:
			if !errors.Is(cerr, context.Canceled) {
				if relMut != nil {
					relMut()
				}
				t.Fatalf("compaction err = %v, want context.Canceled", cerr)
			}
		case <-time.After(5 * time.Second):
			if relMut != nil {
				relMut()
			}
			t.Fatal("canceled compaction blocked trying to acquire LockSessionMutationContext")
		}
		if relMut != nil {
			relMut()
		}
		if got := len(queryCompactionEvents(t, h, sess.ID)); got != 0 {
			t.Fatalf("compaction events after post-Stage-2 cancel = %d, want 0 (S9)", got)
		}
	})

	t.Run("background_compaction_uses_commit_time_clock", func(t *testing.T) {
		t.Parallel()
		t0 := time.Unix(1_700_600_000, 0)
		fakeClock := config.NewFakeClock(t0)
		const stage2Duration = 5 * time.Minute

		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				if strings.Contains(blocksText(blocks), "<untrusted-history>") {
					fakeClock.Advance(stage2Duration)
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "COMMIT-CLOCK-SUMMARY"}, nil
				}
				return acp.SessionPromptResult{
					StopReason: "end_turn",
					Text:       "turn-1-clock",
					Usage:      &acp.SessionPromptUsage{InputTokens: 850},
				}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{
			driver:              drv,
			clock:               fakeClock,
			supportsSessionLoad: true,
		})
		sess := h.createSession("bg compact commit clock", "act", false)
		patchProfileContextPolicy(t, h, map[string]any{
			"context_policy": map[string]any{
				"handoff_threshold_pct": 75,
				"context_window_tokens": 1000,
			},
		})
		sub := h.bus.Subscribe(64)
		defer sub.Close()

		if st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "trigger commit clock test", "delivery": "send",
		}); st != http.StatusAccepted {
			t.Fatalf("post turn status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		wantCommitUnix := t0.Add(stage2Duration).Unix()
		var gotUpdatedAt int64
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT updated_at FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&gotUpdatedAt); err != nil {
			t.Fatalf("query updated_at: %v", err)
		}
		if gotUpdatedAt != wantCommitUnix {
			t.Fatalf("sessions.updated_at = %d, want commit-time %d (pre-Stage-2 was %d)",
				gotUpdatedAt, wantCommitUnix, t0.Unix())
		}
		var gotEventCreatedAt int64
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT created_at FROM events WHERE session_id = ? AND kind = 'state_delta' AND payload_json LIKE '%"context_compaction"%' ORDER BY seq DESC LIMIT 1;`,
			sess.ID,
		).Scan(&gotEventCreatedAt); err != nil {
			t.Fatalf("query compaction event created_at: %v", err)
		}
		if gotEventCreatedAt != wantCommitUnix {
			t.Fatalf("compaction event created_at = %d, want commit-time %d", gotEventCreatedAt, wantCommitUnix)
		}
		waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sess.ID && ev.Kind == "state_delta" && strings.Contains(ev.Payload, `"context_compaction"`)
		})
		waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sess.ID && ev.Kind == "session_updated" && strings.Contains(ev.Payload, `"compacted"`)
		})
	})
}
