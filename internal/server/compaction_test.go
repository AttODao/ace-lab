package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
)

// doRawJSON sends an optional raw JSON body to path; the trailing headers argument is
// accepted (and ignored) so call sites read like testEnv.doRawJSON.
func (h *dispatchHarness) doRawJSON(method, path, rawBody string, _ map[string]string) (int, []byte) {
	h.t.Helper()
	var rdr io.Reader
	if rawBody != "" {
		rdr = strings.NewReader(rawBody)
	}
	req, err := http.NewRequest(method, h.ts.URL+path, rdr)
	if err != nil {
		h.t.Fatalf("new raw req %s %s: %v", method, path, err)
	}
	if rawBody != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		h.t.Fatalf("do raw %s %s: %v", method, path, err)
	}
	raw, rerr := io.ReadAll(resp.Body)
	if rerr != nil {
		h.t.Fatalf("read raw resp %s %s: %v", method, path, rerr)
	}
	if cerr := resp.Body.Close(); cerr != nil {
		h.t.Fatalf("close raw resp %s %s: %v", method, path, cerr)
	}
	return resp.StatusCode, raw
}

// compactionEventRow is one persisted kind='state_delta' context_compaction checkpoint.
type compactionEventRow struct {
	seq         int64
	turnSeq     int
	summary     string
	payloadJSON string
}

// queryCompactionEvents returns every context_compaction checkpoint event for sid in seq order.
func queryCompactionEvents(t *testing.T, h *dispatchHarness, sid string) []compactionEventRow {
	t.Helper()
	rows, err := h.store.Reader().QueryContext(context.Background(), `
		SELECT seq, turn_seq, summary_text, payload_json
		FROM events
		WHERE session_id = ? AND kind = 'state_delta' AND payload_json LIKE '%"context_compaction"%'
		ORDER BY seq ASC;`, sid)
	if err != nil {
		t.Fatalf("query compaction events: %v", err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			t.Errorf("close compaction rows: %v", cerr)
		}
	}()
	var out []compactionEventRow
	for rows.Next() {
		var r compactionEventRow
		var payload sql.NullString
		if serr := rows.Scan(&r.seq, &r.turnSeq, &r.summary, &payload); serr != nil {
			t.Fatalf("scan compaction event: %v", serr)
		}
		r.payloadJSON = payload.String
		out = append(out, r)
	}
	if rerr := rows.Err(); rerr != nil {
		t.Fatalf("iterate compaction events: %v", rerr)
	}
	return out
}

func decodeCompactionPayload(t *testing.T, raw string) contextCompactionPayload {
	t.Helper()
	var payload contextCompactionPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("decode compaction payload %q: %v", raw, err)
	}
	return payload
}

// querySessionContextState reports whether acp_session_ref / frozen_prefix_sha256 are set
// plus the persisted context_usage_pct.
func querySessionContextState(t *testing.T, h *dispatchHarness, sid string) (refSet, prefixSet bool, pct int) {
	t.Helper()
	var ref, prefix sql.NullString
	var usagePct int
	if err := h.store.Reader().QueryRowContext(context.Background(),
		`SELECT acp_session_ref, frozen_prefix_sha256, context_usage_pct FROM sessions WHERE id = ?;`, sid,
	).Scan(&ref, &prefix, &usagePct); err != nil {
		t.Fatalf("query session context state: %v", err)
	}
	return ref.Valid && ref.String != "", prefix.Valid && prefix.String != "", usagePct
}

// blocksText concatenates every text block of a captured prompt.
func blocksText(blocks []acp.PromptContentBlock) string {
	var b strings.Builder
	for _, blk := range blocks {
		if blk.Text != "" {
			b.WriteString(blk.Text)
			b.WriteString("\n")
		}
	}
	return b.String()
}

func patchProfileContextPolicy(t *testing.T, h *dispatchHarness, body map[string]any) profileView {
	t.Helper()
	st, raw := h.doJSON(http.MethodPatch, "/api/v1/profiles/test-prof", body)
	if st != http.StatusOK {
		t.Fatalf("PATCH profile status=%d body=%s", st, string(raw))
	}
	var view profileView
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("decode profileView: %v", err)
	}
	return view
}

func postSessionTurn(t *testing.T, h *dispatchHarness, sid, content string) {
	t.Helper()
	st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sid+"/messages", map[string]any{
		"content":  content,
		"delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("post message %q status=%d body=%s", content, st, string(raw))
	}
	h.srv.bgWG.Wait()
}

func TestCompactAutoThresholdInPlaceFreshReplayAndWorkerCleanup(t *testing.T) {
	t.Parallel()
	const windowTokens = 1000
	// 400 bytes / 4 = 100 estimated tokens -> exactly 10% of a 1000-token window.
	summaryText := strings.Repeat("S", 400)
	var summarizerCalls atomic.Int32
	var mu sync.Mutex
	sessionTurns := 0
	drv := &flexStubDriver{
		onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
			text := blocksText(blocks)
			if strings.Contains(text, "<untrusted-history>") {
				if n := summarizerCalls.Add(1); n > 1 {
					t.Errorf("compaction summarizer called %d times, want 1", n)
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: summaryText}, nil
			}
			mu.Lock()
			sessionTurns++
			n := sessionTurns
			mu.Unlock()
			res := acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("assistant-turn-%d", n)}
			if n == 1 {
				// 800 input tokens over a 1000-token window -> 80% >= 75% threshold.
				res.Usage = &acp.SessionPromptUsage{InputTokens: 800}
			}
			return res, nil
		},
	}
	h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv, supportsSessionLoad: true})
	sess := h.createSession("auto compaction", "act", false)
	view := patchProfileContextPolicy(t, h, map[string]any{
		"context_policy": map[string]any{
			"context_window_tokens": windowTokens,
			"handoff_threshold_pct": 75,
		},
	})
	if view.Effective.ContextPolicy.ContextWindowTokens != windowTokens ||
		view.Effective.ContextPolicy.HandoffThresholdPct != 75 || !view.Overridden {
		t.Fatalf("patched profile = %+v, want window=%d threshold=75 overridden=true",
			view.Effective.ContextPolicy, windowTokens)
	}

	// Turn 1 crosses the threshold: auto compaction fires in place.
	postSessionTurn(t, h, sess.ID, "Turn 1 user prompt")

	events := queryCompactionEvents(t, h, sess.ID)
	if len(events) != 1 {
		t.Fatalf("compaction events after Turn 1 = %d, want 1: %+v", len(events), events)
	}
	if events[0].turnSeq != 1 || events[0].summary != summaryText {
		t.Fatalf("checkpoint turn/summary = (%d, %q), want (1, %q)", events[0].turnSeq, events[0].summary, summaryText)
	}
	payload := decodeCompactionPayload(t, events[0].payloadJSON)
	want := contextCompactionPayload{
		Kind:                 "context_compaction",
		CompactedThroughTurn: 1,
		BeforeContextPct:     80,
		AfterContextPct:      10,
		Trigger:              "auto_threshold",
		PrunedTurns:          1,
		SummarizerUsed:       true,
	}
	if payload != want {
		t.Fatalf("compaction payload = %+v, want %+v", payload, want)
	}
	if strings.Contains(events[0].summary, "[Turn 1 User]") || strings.Contains(events[0].summary, "<system-state-delta") {
		t.Fatalf("checkpoint summary must be ONLY the concise LLM summary, got %q", events[0].summary)
	}
	refSet, prefixSet, pct := querySessionContextState(t, h, sess.ID)
	if refSet || prefixSet {
		t.Fatalf("acp_session_ref/frozen_prefix_sha256 not cleared: ref=%v prefix=%v", refSet, prefixSet)
	}
	if pct != 10 {
		t.Fatalf("context_usage_pct after compaction = %d, want 10 (below 75 threshold)", pct)
	}
	if warm := h.mgr.ActiveWarmWorkers(); warm != 0 {
		t.Fatalf("active warm workers after LLM summarizer = %d, want 0 (no leaked summarizer session)", warm)
	}

	// Turn 2 (N+1) starts a fresh ACP session and injects ONLY the concise summary.
	postSessionTurn(t, h, sess.ID, "Turn 2 user prompt")

	prompts := drv.snapshotPrompts()
	var turn1ACP, turn2ACP, turn2Text string
	for _, p := range prompts {
		text := blocksText(p.Blocks)
		switch {
		case strings.Contains(text, "Turn 1 user prompt"):
			turn1ACP = p.ACPSessionID
		case strings.Contains(text, "Turn 2 user prompt"):
			turn2ACP = p.ACPSessionID
			turn2Text = text
		}
	}
	if turn1ACP == "" || turn2ACP == "" {
		t.Fatalf("missing captured session prompts (turn1=%q turn2=%q)", turn1ACP, turn2ACP)
	}
	if turn1ACP == turn2ACP {
		t.Fatalf("Turn 2 reused ACP session %q; compaction must start a fresh session", turn2ACP)
	}
	wantBlock := "<system-state-delta kind=\"compaction\">\n" + summaryText
	if !strings.Contains(turn2Text, wantBlock) {
		t.Fatalf("Turn 2 prompt missing concise compaction block %q: %q", wantBlock, turn2Text)
	}
	if strings.Contains(turn2Text, "Turn 1 user prompt") || strings.Contains(turn2Text, "[Turn 1 User]") {
		t.Fatalf("Turn 2 prompt re-expanded compacted Turn 1 history: %q", turn2Text)
	}

	// Turn 3 (N+2) runs on the live worker and must NOT re-inject the compaction block.
	postSessionTurn(t, h, sess.ID, "Turn 3 user prompt")
	var turn3Text string
	for _, p := range drv.snapshotPrompts() {
		text := blocksText(p.Blocks)
		if strings.Contains(text, "Turn 3 user prompt") {
			turn3Text = text
		}
	}
	if turn3Text == "" {
		t.Fatal("missing captured Turn 3 prompt")
	}
	if strings.Contains(turn3Text, "kind=\"compaction\"") {
		t.Fatalf("Turn 3 prompt re-injected the compaction block: %q", turn3Text)
	}
	if got := len(queryCompactionEvents(t, h, sess.ID)); got != 1 {
		t.Fatalf("compaction events after Turn 3 = %d, want 1", got)
	}

	// Replay on Turn 4 (N+3) returns Compaction(1) + Turns 2..3 ONLY, never Turn 1.
	replaySummary, replayHist := h.srv.loadReplayContext(context.Background(), sess.ID, 4)
	if replaySummary != summaryText {
		t.Fatalf("replay compaction summary = %q, want %q", replaySummary, summaryText)
	}
	if len(replayHist) != 2 {
		t.Fatalf("replay history len = %d, want 2 (turns 2..3): %+v", len(replayHist), replayHist)
	}
	if replayHist[0].TurnSeq != 2 || replayHist[0].UserPrompt != "Turn 2 user prompt" || replayHist[0].Assistant != "assistant-turn-2" {
		t.Fatalf("replayHist[0] = %+v, want Turn 2 only", replayHist[0])
	}
	if replayHist[1].TurnSeq != 3 || replayHist[1].UserPrompt != "Turn 3 user prompt" || replayHist[1].Assistant != "assistant-turn-3" {
		t.Fatalf("replayHist[1] = %+v, want Turn 3 only", replayHist[1])
	}
}

func TestCompactEventByteFallbackEstimation(t *testing.T) {
	t.Parallel()
	t.Run("estimates percentage and skips compaction below threshold", func(t *testing.T) {
		assistantText := strings.Repeat("a", 4000)
		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				return acp.SessionPromptResult{StopReason: "end_turn", Text: assistantText}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv, supportsSessionLoad: true})
		sess := h.createSession("byte fallback below threshold", "act", false)
		patchProfileContextPolicy(t, h, map[string]any{
			"context_policy": map[string]any{
				"context_window_tokens": 8000,
				"handoff_threshold_pct": 75,
			},
		})
		postSessionTurn(t, h, sess.ID, "byte fallback prompt")

		// 4000 assistant bytes + 19 prompt bytes = 4019 -> 1005 tokens -> 12% of 8000.
		refSet, prefixSet, pct := querySessionContextState(t, h, sess.ID)
		if pct != 12 {
			t.Fatalf("event-byte estimated context_usage_pct = %d, want 12", pct)
		}
		if !refSet || !prefixSet {
			t.Fatalf("below-threshold turn must keep the live ACP session: ref=%v prefix=%v", refSet, prefixSet)
		}
		if got := len(queryCompactionEvents(t, h, sess.ID)); got != 0 {
			t.Fatalf("compaction events below threshold = %d, want 0", got)
		}
	})

	t.Run("triggers auto compaction when bytes cross the threshold", func(t *testing.T) {
		assistantText := strings.Repeat("a", 4000)
		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				if strings.Contains(blocksText(blocks), "<untrusted-history>") {
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "BYTE-FALLBACK-COMPACTED"}, nil
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: assistantText}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv, supportsSessionLoad: true})
		sess := h.createSession("byte fallback trigger", "act", false)
		patchProfileContextPolicy(t, h, map[string]any{
			"context_policy": map[string]any{
				"context_window_tokens": 400,
				"handoff_threshold_pct": 50,
			},
		})
		postSessionTurn(t, h, sess.ID, "byte fallback prompt")

		events := queryCompactionEvents(t, h, sess.ID)
		if len(events) != 1 {
			t.Fatalf("compaction events = %d, want 1: %+v", len(events), events)
		}
		payload := decodeCompactionPayload(t, events[0].payloadJSON)
		// 4019 bytes -> 1005 tokens -> 251% of 400 clamped to 100.
		if payload.BeforeContextPct != 100 || payload.CompactedThroughTurn != 1 ||
			payload.Trigger != "auto_threshold" || !payload.SummarizerUsed {
			t.Fatalf("compaction payload = %+v, want before=100 through=1 trigger=auto_threshold summarizer=true", payload)
		}
		// 23 summary bytes -> 6 tokens -> 1% of 400.
		if payload.AfterContextPct != 1 {
			t.Fatalf("after_context_pct = %d, want 1", payload.AfterContextPct)
		}
		_, _, pct := querySessionContextState(t, h, sess.ID)
		if pct != 1 {
			t.Fatalf("context_usage_pct after compaction = %d, want 1", pct)
		}
	})

	t.Run("stays zero without context_window_tokens", func(t *testing.T) {
		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				return acp.SessionPromptResult{StopReason: "end_turn", Text: strings.Repeat("b", 4000)}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv, supportsSessionLoad: true})
		sess := h.createSession("no context window", "act", false)
		patchProfileContextPolicy(t, h, map[string]any{
			"context_policy": map[string]any{"handoff_threshold_pct": 1},
		})
		postSessionTurn(t, h, sess.ID, "no window prompt")

		_, _, pct := querySessionContextState(t, h, sess.ID)
		if pct != 0 {
			t.Fatalf("context_usage_pct without context_window_tokens = %d, want 0", pct)
		}
		if got := len(queryCompactionEvents(t, h, sess.ID)); got != 0 {
			t.Fatalf("compaction events without context_window_tokens = %d, want 0", got)
		}
	})
}

func TestWP4Stage1PreCompactionGateAndHysteresis(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const windowTokens = 8000

	newGateHarness := func(t *testing.T) (*dispatchHarness, sessionView, *atomic.Int32) {
		t.Helper()
		var summarizerCalls atomic.Int32
		drv := &flexStubDriver{onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
			if strings.Contains(blocksText(blocks), "<untrusted-history>") {
				summarizerCalls.Add(1)
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "LLM-COMPACT-SUMMARY"}, nil
			}
			return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
		}}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv, supportsSessionLoad: true})
		sess := h.createSession("wp4 compaction", "act", false)
		patchProfileContextPolicy(t, h, map[string]any{
			"context_policy": map[string]any{
				"handoff_threshold_pct": 50,
				"context_window_tokens": windowTokens,
				"prune_after_turns":     1,
			},
		})
		return h, sess, &summarizerCalls
	}
	seedEvent := func(t *testing.T, h *dispatchHarness, sid string, turn int, kind, text string) {
		t.Helper()
		if _, err := h.store.Writer().ExecContext(ctx,
			`INSERT INTO events (session_id, turn_seq, layer, kind, summary_text, created_at) VALUES (?, ?, 1, ?, ?, 1);`,
			sid, turn, kind, text); err != nil {
			t.Fatalf("seed event turn %d kind %s: %v", turn, kind, err)
		}
	}
	setTurnCount := func(t *testing.T, h *dispatchHarness, sid string, turn int) {
		t.Helper()
		if _, err := h.store.Writer().ExecContext(ctx, `UPDATE sessions SET turn_count = ? WHERE id = ?;`, turn, sid); err != nil {
			t.Fatalf("set turn_count: %v", err)
		}
	}
	bigToolLines := func() string {
		lines := make([]string, 0, 60)
		for i := 1; i <= 60; i++ {
			lines = append(lines, fmt.Sprintf("tool-line-%02d %s", i, strings.Repeat("x", 380)))
		}
		return strings.Join(lines, "\n")
	}
	smallPrunedLines := func() string {
		lines := make([]string, 0, 25)
		for i := 1; i <= 25; i++ {
			lines = append(lines, fmt.Sprintf("tiny-%02d", i))
		}
		return strings.Join(lines, "\n")
	}

	t.Run("stage1_gate_skips_stage2_llm", func(t *testing.T) {
		h, sess, calls := newGateHarness(t)
		seedEvent(t, h, sess.ID, 1, "tool_result", bigToolLines())
		seedEvent(t, h, sess.ID, 2, "user_message", "turn 2 prompt")
		setTurnCount(t, h, sess.ID, 2)
		row, err := h.srv.loadSessionRow(ctx, sess.ID)
		if err != nil {
			t.Fatalf("loadSessionRow: %v", err)
		}
		res, publish, cerr := h.srv.compactSessionInPlaceDeferred(ctx, row, 2, 80, "auto_threshold")
		if cerr != nil {
			t.Fatalf("compactSessionInPlaceDeferred: %v", cerr)
		}
		if publish != nil {
			publish()
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("summarizer calls = %d, want 0 when Stage 1 pruning drops below threshold-10%%", got)
		}
		if res.SummarizerUsed || res.Trigger != "auto_stage1" {
			t.Fatalf("result = (summarizer=%v trigger=%q), want (false, auto_stage1)", res.SummarizerUsed, res.Trigger)
		}
		if res.AfterContextPct > 40 {
			t.Fatalf("after pct = %d, want <= 40 (threshold 50 - hysteresis margin 10)", res.AfterContextPct)
		}
	})

	t.Run("insufficient_savings_falls_through_to_stage2", func(t *testing.T) {
		h, sess, calls := newGateHarness(t)
		seedEvent(t, h, sess.ID, 1, "tool_result", smallPrunedLines())
		seedEvent(t, h, sess.ID, 2, "user_message", "turn 2 prompt")
		setTurnCount(t, h, sess.ID, 2)
		row, err := h.srv.loadSessionRow(ctx, sess.ID)
		if err != nil {
			t.Fatalf("loadSessionRow: %v", err)
		}
		res, publish, cerr := h.srv.compactSessionInPlaceDeferred(ctx, row, 2, 80, "auto_threshold")
		if cerr != nil {
			t.Fatalf("compactSessionInPlaceDeferred: %v", cerr)
		}
		if publish != nil {
			publish()
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("summarizer calls = %d, want 1 when Stage 1 savings are insufficient", got)
		}
		if !res.SummarizerUsed || res.Trigger != "auto_threshold" {
			t.Fatalf("result = (summarizer=%v trigger=%q), want (true, auto_threshold)", res.SummarizerUsed, res.Trigger)
		}
	})

	t.Run("oversized_stage1_input_falls_through_to_stage2", func(t *testing.T) {
		h, sess, calls := newGateHarness(t)
		// Prunable big tool output in turn 1 plus an oversized non-prunable user message so
		// the Stage 1 transcript exceeds maxCompactionSummaryBytes while pruning alone still
		// drops usage far below the gate threshold: the gate must not fire, otherwise the
		// newest active turns would be silently truncated at the tail.
		seedEvent(t, h, sess.ID, 1, "tool_result", bigToolLines())
		seedEvent(t, h, sess.ID, 1, "user_message", strings.Repeat("oversized-user-context ", 900))
		seedEvent(t, h, sess.ID, 2, "user_message", "turn 2 prompt")
		setTurnCount(t, h, sess.ID, 2)
		row, err := h.srv.loadSessionRow(ctx, sess.ID)
		if err != nil {
			t.Fatalf("loadSessionRow: %v", err)
		}
		res, publish, cerr := h.srv.compactSessionInPlaceDeferred(ctx, row, 2, 80, "auto_threshold")
		if cerr != nil {
			t.Fatalf("compactSessionInPlaceDeferred: %v", cerr)
		}
		if publish != nil {
			publish()
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("summarizer calls = %d, want 1 when Stage 1 input exceeds maxCompactionSummaryBytes", got)
		}
		if !res.SummarizerUsed || res.Trigger != "auto_threshold" {
			t.Fatalf("result = (summarizer=%v trigger=%q), want (true, auto_threshold)", res.SummarizerUsed, res.Trigger)
		}
	})

	t.Run("manual_trigger_always_runs_stage2", func(t *testing.T) {
		h, sess, calls := newGateHarness(t)
		seedEvent(t, h, sess.ID, 1, "tool_result", bigToolLines())
		seedEvent(t, h, sess.ID, 2, "user_message", "turn 2 prompt")
		setTurnCount(t, h, sess.ID, 2)
		row, err := h.srv.loadSessionRow(ctx, sess.ID)
		if err != nil {
			t.Fatalf("loadSessionRow: %v", err)
		}
		res, publish, cerr := h.srv.compactSessionInPlaceDeferred(ctx, row, 2, 80, "manual")
		if cerr != nil {
			t.Fatalf("compactSessionInPlaceDeferred manual: %v", cerr)
		}
		if publish != nil {
			publish()
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("manual summarizer calls = %d, want 1 even when Stage 1 pruning suffices", got)
		}
		if !res.SummarizerUsed || res.Trigger != "manual" {
			t.Fatalf("manual result = (summarizer=%v trigger=%q), want (true, manual)", res.SummarizerUsed, res.Trigger)
		}
	})

	t.Run("hysteresis_cooldown_blocks_thrash_until_emergency", func(t *testing.T) {
		h, sess, _ := newGateHarness(t)
		seedEvent(t, h, sess.ID, 1, "tool_result", bigToolLines())
		seedEvent(t, h, sess.ID, 2, "user_message", "turn 2 prompt")
		setTurnCount(t, h, sess.ID, 2)
		row, err := h.srv.loadSessionRow(ctx, sess.ID)
		if err != nil {
			t.Fatalf("loadSessionRow: %v", err)
		}
		if _, publish, cerr := h.srv.compactSessionInPlaceDeferred(ctx, row, 2, 80, "auto_threshold"); cerr != nil {
			t.Fatalf("initial compaction: %v", cerr)
		} else if publish != nil {
			publish()
		}
		seedEvent(t, h, sess.ID, 3, "user_message", "turn 3 prompt")
		setTurnCount(t, h, sess.ID, 3)
		row, err = h.srv.loadSessionRow(ctx, sess.ID)
		if err != nil {
			t.Fatalf("loadSessionRow turn 3: %v", err)
		}
		// curTurn 3 - lastCompactedTurn 2 = 1 < MinTurnsBetweenAutoCompactions (2) and the
		// effective pct is below the emergency threshold+margin (60): no thrashing compaction.
		if publish := h.srv.autoCompactTurn(ctx, row, 3, 55); publish != nil {
			t.Fatal("autoCompactTurn within cooldown returned a publish callback, want nil (skipped)")
		}
		if got := len(queryCompactionEvents(t, h, sess.ID)); got != 1 {
			t.Fatalf("compaction events after cooldown skip = %d, want 1", got)
		}
		// Crossing the emergency margin (threshold 50 + 10 = 60) bypasses the cooldown.
		if publish := h.srv.autoCompactTurn(ctx, row, 3, 70); publish == nil {
			t.Fatal("autoCompactTurn above emergency margin returned nil, want compaction publish callback")
		}
		if got := len(queryCompactionEvents(t, h, sess.ID)); got != 2 {
			t.Fatalf("compaction events after emergency compaction = %d, want 2", got)
		}
	})
}

func TestCompactSessionManualEndpoint(t *testing.T) {
	t.Parallel()
	var blockNext atomic.Bool
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	drv := &flexStubDriver{
		onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
			if strings.Contains(blocksText(blocks), "<untrusted-history>") {
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "MANUAL-COMPACT-SUMMARY"}, nil
			}
			if blockNext.Swap(false) {
				entered <- struct{}{}
				<-release
			}
			return acp.SessionPromptResult{StopReason: "end_turn", Text: "manual-compact-turn"}, nil
		},
	}
	h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv, supportsSessionLoad: true})
	sess := h.createSession("manual compact", "act", false)
	postSessionTurn(t, h, sess.ID, "Turn 1 manual compact prompt")

	// 1. Manual compaction on an idle session succeeds and compacts in place.
	st, raw := h.doRawJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/compact", "", nil)
	if st != http.StatusOK {
		t.Fatalf("POST compact status=%d body=%s", st, string(raw))
	}
	var first compactResult
	if err := json.Unmarshal(raw, &first); err != nil {
		t.Fatalf("decode compactResult: %v", err)
	}
	wantFirst := compactResult{
		SessionID:            sess.ID,
		CompactedThroughTurn: 1,
		PrunedTurns:          1,
		SummarizerUsed:       true,
		AlreadyCompacted:     false,
		Summary:              "MANUAL-COMPACT-SUMMARY",
		Trigger:              "manual",
	}
	if first != wantFirst {
		t.Fatalf("compactResult = %+v, want %+v", first, wantFirst)
	}
	events := queryCompactionEvents(t, h, sess.ID)
	if len(events) != 1 {
		t.Fatalf("compaction events after manual compact = %d, want 1", len(events))
	}
	if payload := decodeCompactionPayload(t, events[0].payloadJSON); payload.Trigger != "manual" || payload.CompactedThroughTurn != 1 {
		t.Fatalf("manual payload = %+v, want trigger=manual through=1", payload)
	}

	// 2. Immediate second call is an idempotent no-op with 0 extra events.
	st, raw = h.doRawJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/compact", "", nil)
	if st != http.StatusOK {
		t.Fatalf("second POST compact status=%d body=%s", st, string(raw))
	}
	var second compactResult
	if err := json.Unmarshal(raw, &second); err != nil {
		t.Fatalf("decode second compactResult: %v", err)
	}
	if !second.AlreadyCompacted || second.CompactedThroughTurn != 1 ||
		second.BeforeContextPct != 0 || second.AfterContextPct != 0 {
		t.Fatalf("second compactResult = %+v, want already_compacted=true through=1 pct 0/0", second)
	}
	if got := len(queryCompactionEvents(t, h, sess.ID)); got != 1 {
		t.Fatalf("compaction events after idempotent call = %d, want 1", got)
	}

	// 3. Busy session -> 409 session_busy with 0 side effects.
	busySess := h.createSession("busy compact", "act", false)
	blockNext.Store(true)
	st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+busySess.ID+"/messages", map[string]any{
		"content":  "hold the turn open",
		"delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("busy session message status=%d body=%s", st, string(raw))
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("busy session turn never entered Prompt")
	}
	st, raw = h.doRawJSON(http.MethodPost, "/api/v1/sessions/"+busySess.ID+"/compact", "", nil)
	if st != http.StatusConflict {
		t.Fatalf("POST compact on busy session status=%d body=%s, want 409", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "session_busy")
	if got := len(queryCompactionEvents(t, h, busySess.ID)); got != 0 {
		t.Fatalf("busy rejection persisted %d compaction events, want 0", got)
	}
	close(release)
	h.srv.bgWG.Wait()

	// 4. Archived session -> 409 session_archived with 0 side effects.
	archivedSess := h.createSession("archived compact", "act", false)
	if _, err := h.store.Writer().ExecContext(context.Background(),
		`UPDATE sessions SET attention_state = 'archived' WHERE id = ?;`, archivedSess.ID,
	); err != nil {
		t.Fatalf("archive session: %v", err)
	}
	st, raw = h.doRawJSON(http.MethodPost, "/api/v1/sessions/"+archivedSess.ID+"/compact", "", nil)
	if st != http.StatusConflict {
		t.Fatalf("POST compact on archived session status=%d body=%s, want 409", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "session_archived")
	if got := len(queryCompactionEvents(t, h, archivedSess.ID)); got != 0 {
		t.Fatalf("archived rejection persisted %d compaction events, want 0", got)
	}

	// 5. Side session -> 422 side_session_read_only with 0 side effects.
	st, raw = h.doRawJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/side-session", "", nil)
	if st != http.StatusCreated {
		t.Fatalf("create side-session status=%d body=%s", st, string(raw))
	}
	var sideResp struct {
		Session sessionView `json:"session"`
	}
	if err := json.Unmarshal(raw, &sideResp); err != nil {
		t.Fatalf("decode side-session response: %v", err)
	}
	if sideResp.Session.ID == "" {
		t.Fatalf("side-session response missing session id: %s", string(raw))
	}
	st, raw = h.doRawJSON(http.MethodPost, "/api/v1/sessions/"+sideResp.Session.ID+"/compact", "", nil)
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("POST compact on side session status=%d body=%s, want 422", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "side_session_read_only")
	if got := len(queryCompactionEvents(t, h, sideResp.Session.ID)); got != 0 {
		t.Fatalf("side-session rejection persisted %d compaction events, want 0", got)
	}

	// 6. Unknown session -> 404 not_found.
	st, raw = h.doRawJSON(http.MethodPost, "/api/v1/sessions/01NOSUCHSESSION000000000000/compact", "", nil)
	if st != http.StatusNotFound {
		t.Fatalf("POST compact on unknown session status=%d body=%s, want 404", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "not_found")
}

func TestProfilePatchContextWindowTokens(t *testing.T) {
	t.Parallel()
	h := newDispatchHarness(t, dispatchHarnessOpts{driver: &flexStubDriver{}})

	// 1. PATCH updates context_policy.context_window_tokens and persists the override.
	view := patchProfileContextPolicy(t, h, map[string]any{
		"context_policy": map[string]any{"context_window_tokens": 128000},
	})
	if view.ProfileID != "test-prof" || !view.Overridden {
		t.Fatalf("profile view id/overridden = (%q, %v), want (test-prof, true)", view.ProfileID, view.Overridden)
	}
	if got := view.Effective.ContextPolicy.ContextWindowTokens; got != 128000 {
		t.Fatalf("effective context_window_tokens = %d, want 128000", got)
	}
	if got := view.Baseline.ContextPolicy.ContextWindowTokens; got != 0 {
		t.Fatalf("baseline context_window_tokens = %d, want 0", got)
	}

	st, raw := h.doRawJSON(http.MethodGet, "/api/v1/profiles", "", nil)
	if st != http.StatusOK {
		t.Fatalf("GET profiles status=%d body=%s", st, string(raw))
	}
	var list struct {
		Profiles []profileView `json:"profiles"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode profiles list: %v", err)
	}
	found := false
	for _, p := range list.Profiles {
		if p.ProfileID != "test-prof" {
			continue
		}
		found = true
		if p.Effective.ContextPolicy.ContextWindowTokens != 128000 {
			t.Fatalf("listed effective context_window_tokens = %d, want 128000", p.Effective.ContextPolicy.ContextWindowTokens)
		}
	}
	if !found {
		t.Fatal("GET /api/v1/profiles missing test-prof")
	}

	// 2. Negative values are rejected by config.ValidateProfile with 0 side effects.
	st, raw = h.doJSON(http.MethodPatch, "/api/v1/profiles/test-prof", map[string]any{
		"context_policy": map[string]any{"context_window_tokens": -1},
	})
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("PATCH negative context_window_tokens status=%d body=%s, want 422", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "invalid_profile")
	st, raw = h.doRawJSON(http.MethodGet, "/api/v1/profiles", "", nil)
	if st != http.StatusOK {
		t.Fatalf("GET profiles status=%d body=%s", st, string(raw))
	}
	var after struct {
		Profiles []profileView `json:"profiles"`
	}
	if err := json.Unmarshal(raw, &after); err != nil {
		t.Fatalf("decode profileView: %v", err)
	}
	afterWindow := -1
	for _, p := range after.Profiles {
		if p.ProfileID == "test-prof" {
			afterWindow = p.Effective.ContextPolicy.ContextWindowTokens
		}
	}
	if afterWindow != 128000 {
		t.Fatalf("effective context_window_tokens after rejection = %d, want 128000", afterWindow)
	}

	// 3. Malformed body is rejected with 400 bad_request.
	st, raw = h.doRawJSON(http.MethodPatch, "/api/v1/profiles/test-prof", `{"context_policy":`, nil)
	if st != http.StatusBadRequest {
		t.Fatalf("PATCH malformed body status=%d body=%s, want 400", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "bad_request")

	// 4. Deleting the override restores the baseline (0 = engine default).
	st, raw = h.doRawJSON(http.MethodDelete, "/api/v1/profiles/test-prof/override", "", nil)
	if st != http.StatusOK {
		t.Fatalf("DELETE profile override status=%d body=%s", st, string(raw))
	}
	var reset profileView
	if err := json.Unmarshal(raw, &reset); err != nil {
		t.Fatalf("decode reset profileView: %v", err)
	}
	if reset.Effective.ContextPolicy.ContextWindowTokens != 0 || reset.Overridden {
		t.Fatalf("after override delete: window=%d overridden=%v, want 0/false",
			reset.Effective.ContextPolicy.ContextWindowTokens, reset.Overridden)
	}
}

// compactionHTTPOutcome carries an HTTP result across a goroutine boundary without
// touching *testing.T off the test goroutine.
type compactionHTTPOutcome struct {
	status int
	body   string
	err    error
}

func TestCompactManualTOCTOURollbackOnTurnAdvance(t *testing.T) {
	t.Parallel()
	summarizerEntered := make(chan struct{}, 1)
	summarizerRelease := make(chan struct{})
	turn2Entered := make(chan struct{}, 1)
	turn2Release := make(chan struct{})
	var blockTurn2 atomic.Bool
	drv := &flexStubDriver{
		onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
			if strings.Contains(blocksText(blocks), "<untrusted-history>") {
				summarizerEntered <- struct{}{}
				<-summarizerRelease
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "TOCTOU-SUMMARY"}, nil
			}
			if blockTurn2.Swap(false) {
				turn2Entered <- struct{}{}
				<-turn2Release
			}
			return acp.SessionPromptResult{StopReason: "end_turn", Text: "toctou-turn"}, nil
		},
	}
	h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv, supportsSessionLoad: true})
	sess := h.createSession("compact toctou", "act", false)
	postSessionTurn(t, h, sess.ID, "Turn 1 toctou prompt")

	done := make(chan compactionHTTPOutcome, 1)
	go func() {
		resp, rerr := h.ts.Client().Post(h.ts.URL+"/api/v1/sessions/"+sess.ID+"/compact", "application/json", strings.NewReader(""))
		if rerr != nil {
			done <- compactionHTTPOutcome{err: rerr}
			return
		}
		raw, rerr := io.ReadAll(resp.Body)
		cerr := resp.Body.Close()
		if rerr != nil || cerr != nil {
			done <- compactionHTTPOutcome{err: errors.Join(rerr, cerr)}
			return
		}
		done <- compactionHTTPOutcome{status: resp.StatusCode, body: string(raw)}
	}()

	select {
	case <-summarizerEntered:
	case <-time.After(15 * time.Second):
		t.Fatal("manual /compact never reached the summarizer")
	}

	// A new user turn starts while the summary is in flight: turn_count advances to 2 while
	// the session becomes 'running'.
	blockTurn2.Store(true)
	st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"content":  "Turn 2 raced prompt",
		"delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("raced message status=%d body=%s, want 202", st, string(raw))
	}
	select {
	case <-turn2Entered:
	case <-time.After(15 * time.Second):
		t.Fatal("raced Turn 2 never entered Prompt")
	}
	close(summarizerRelease)

	out := <-done
	if out.err != nil {
		t.Fatalf("raced compact request error: %v", out.err)
	}
	if out.status != http.StatusConflict {
		t.Fatalf("POST compact after turn_count advanced status=%d body=%s, want 409", out.status, out.body)
	}
	assertAPIErrorEnvelope(t, []byte(out.body), "session_busy")
	if got := len(queryCompactionEvents(t, h, sess.ID)); got != 0 {
		t.Fatalf("TOCTOU rollback persisted %d compaction events, want 0", got)
	}
	// The running turn must survive the rolled-back compaction untouched.
	var state string
	var turnCount int
	if qerr := h.store.Reader().QueryRowContext(context.Background(),
		`SELECT attention_state, turn_count FROM sessions WHERE id = ?;`, sess.ID).Scan(&state, &turnCount); qerr != nil {
		t.Fatalf("query session state: %v", qerr)
	}
	if state != "running" || turnCount != 2 {
		t.Fatalf("session state after rollback = (%q, %d), want (running, 2)", state, turnCount)
	}
	close(turn2Release)
	h.srv.bgWG.Wait()
}

func TestCompactConcurrentDuplicateProducesSingleCheckpoint(t *testing.T) {
	t.Parallel()
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	defer closeRelease()
	drv := &flexStubDriver{
		onPrompt: func(ctx context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
			if strings.Contains(blocksText(blocks), "<untrusted-history>") {
				arrived <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
					return acp.SessionPromptResult{}, ctx.Err()
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "DUP-SUMMARY"}, nil
			}
			return acp.SessionPromptResult{StopReason: "end_turn", Text: "dup-turn"}, nil
		},
	}
	h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv, supportsSessionLoad: true})
	sess := h.createSession("compact duplicate", "act", false)
	postSessionTurn(t, h, sess.ID, "Turn 1 duplicate prompt")
	row, lerr := h.srv.loadSessionRow(context.Background(), sess.ID)
	if lerr != nil {
		t.Fatalf("loadSessionRow: %v", lerr)
	}

	results := make(chan compactResult, 2)
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			r, cerr := h.srv.compactSessionInPlace(context.Background(), row, row.TurnCount, row.ContextUsagePct, "manual")
			results <- r
			errs <- cerr
		}()
	}
	// SubprocessLaneCompaction is a 1-slot lane, so the first summarizer enters Prompt
	// while the second waits on the lane semaphore until the first releases.
	select {
	case <-arrived:
	case <-time.After(15 * time.Second):
		t.Fatal("concurrent compaction never reached the summarizer")
	}
	closeRelease()

	compacted, already := 0, 0
	for i := 0; i < 2; i++ {
		if cerr := <-errs; cerr != nil {
			t.Fatalf("concurrent compaction error: %v", cerr)
		}
		if r := <-results; r.AlreadyCompacted {
			already++
		} else {
			compacted++
		}
	}
	if compacted != 1 || already != 1 {
		t.Fatalf("concurrent compaction results compacted=%d already_compacted=%d, want 1/1", compacted, already)
	}
	if got := len(queryCompactionEvents(t, h, sess.ID)); got != 1 {
		t.Fatalf("compaction events after concurrent /compact = %d, want 1", got)
	}
}
