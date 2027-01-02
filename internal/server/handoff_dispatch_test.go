package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/quota"
)

type denyingQuotaGuard struct {
	err error
}

func (g denyingQuotaGuard) CheckBeforeTurn(context.Context, string, string) (quota.Status, error) {
	return quota.Status{Allowed: false}, g.err
}

func (g denyingQuotaGuard) RecordUsage(string, int64, float64) {}
func (g denyingQuotaGuard) Record429(string)                   {}
func (g denyingQuotaGuard) Snapshot() []quota.Status           { return nil }

func TestHTTPHandoffReplyRealACPDispatchAndProbeFlow(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, envConfig{withFakeACP: true})
	ctx := context.Background()

	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": "pf",
		"title":              "Handoff real ACP dispatch",
	})
	if st != http.StatusCreated {
		t.Fatalf("create session status=%d body=%s", st, string(raw))
	}
	var sess sessionView
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}

	// 1. Non-probe free-text reply dispatches a real ACP turn and produces assistant_message.
	seedHandoffTestCard(t, env, sess.ID, "card-nonprobe", "testprobe ok")
	if _, err := env.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'handoff', attention_summary = 'waiting' WHERE id = ?;`,
		sess.ID,
	); err != nil {
		t.Fatalf("set handoff state: %v", err)
	}

	st, body := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/handoff-reply", map[string]any{
		"card_id":   "card-nonprobe",
		"free_text": "Restarted service manually",
	})
	if st != http.StatusOK {
		t.Fatalf("non-probe handoff-reply status=%d body=%s", st, string(body))
	}
	var nonProbeResp struct {
		Dispatched bool   `json:"dispatched"`
		Delivery   string `json:"delivery"`
		TurnSeq    int    `json:"turn_seq"`
		ProbeRan   bool   `json:"probe_ran"`
	}
	if err := json.Unmarshal(body, &nonProbeResp); err != nil {
		t.Fatalf("decode nonProbeResp: %v", err)
	}
	if !nonProbeResp.Dispatched || nonProbeResp.Delivery != "send" || nonProbeResp.TurnSeq != 1 || nonProbeResp.ProbeRan {
		t.Fatalf("unexpected nonProbeResp: %+v body=%s", nonProbeResp, string(body))
	}

	// Deterministically wait for the dispatched background turn goroutine to finish (zero time.Sleep).
	env.server.bgWG.Wait()

	var replySummary, assistantSummary string
	if err := env.store.Reader().QueryRowContext(ctx,
		`SELECT summary_text FROM events WHERE session_id = ? AND turn_seq = 1 AND kind = 'handoff_reply';`,
		sess.ID,
	).Scan(&replySummary); err != nil || replySummary != "Restarted service manually" {
		t.Fatalf("handoff_reply event turn 1 got (%q, %v)", replySummary, err)
	}
	if err := env.store.Reader().QueryRowContext(ctx,
		`SELECT summary_text FROM events WHERE session_id = ? AND turn_seq = 1 AND kind = 'assistant_message';`,
		sess.ID,
	).Scan(&assistantSummary); err != nil || !strings.Contains(assistantSummary, "Restarted service manually") {
		t.Fatalf("assistant_message event turn 1 got (%q, %v), want echo of reply", assistantSummary, err)
	}
	var attnState string
	if err := env.store.Reader().QueryRowContext(ctx, `SELECT attention_state FROM sessions WHERE id = ?;`, sess.ID).Scan(&attnState); err != nil || attnState != "idle" {
		t.Fatalf("session attention_state after turn 1 = %q err=%v, want idle", attnState, err)
	}

	// 2. Passing verify_probe confirm reply executes probe, records handoff_reply + probe_result, and dispatches ACP turn with probe output.
	seedHandoffTestCard(t, env, sess.ID, "card-probe-pass", "testprobe probe-verified-ok")
	if _, err := env.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'handoff', attention_summary = 'waiting probe' WHERE id = ?;`,
		sess.ID,
	); err != nil {
		t.Fatalf("set handoff state for probe: %v", err)
	}

	st, body = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/handoff-reply", map[string]any{
		"card_id":  "card-probe-pass",
		"reply_id": "confirm",
	})
	if st != http.StatusOK {
		t.Fatalf("passing probe handoff-reply status=%d body=%s", st, string(body))
	}
	var passResp struct {
		Dispatched         bool   `json:"dispatched"`
		Delivery           string `json:"delivery"`
		TurnSeq            int    `json:"turn_seq"`
		ProbeRan           bool   `json:"probe_ran"`
		VerificationStatus string `json:"verification_status"`
		CompletionBlocked  bool   `json:"completion_blocked"`
	}
	if err := json.Unmarshal(body, &passResp); err != nil {
		t.Fatalf("decode passResp: %v", err)
	}
	if !passResp.Dispatched || passResp.Delivery != "send" || passResp.TurnSeq != 2 || !passResp.ProbeRan || passResp.VerificationStatus != "passed" || passResp.CompletionBlocked {
		t.Fatalf("unexpected passResp: %+v body=%s", passResp, string(body))
	}

	env.server.bgWG.Wait()

	var probeEv, turn2Reply, turn2Assistant string
	if err := env.store.Reader().QueryRowContext(ctx,
		`SELECT summary_text FROM events WHERE session_id = ? AND turn_seq = 2 AND kind = 'handoff_reply';`,
		sess.ID,
	).Scan(&turn2Reply); err != nil || turn2Reply != "Confirmed" {
		t.Fatalf("turn 2 handoff_reply got (%q, %v)", turn2Reply, err)
	}
	if err := env.store.Reader().QueryRowContext(ctx,
		`SELECT summary_text FROM events WHERE session_id = ? AND turn_seq = 2 AND kind = 'probe_result';`,
		sess.ID,
	).Scan(&probeEv); err != nil || !strings.Contains(probeEv, "verify_probe passed: probe-verified-ok") {
		t.Fatalf("turn 2 probe_result got (%q, %v)", probeEv, err)
	}
	if err := env.store.Reader().QueryRowContext(ctx,
		`SELECT summary_text FROM events WHERE session_id = ? AND turn_seq = 2 AND kind = 'assistant_message';`,
		sess.ID,
	).Scan(&turn2Assistant); err != nil {
		t.Fatalf("turn 2 assistant_message query err=%v", err)
	}
	if !strings.Contains(turn2Assistant, "Confirmed") || !strings.Contains(turn2Assistant, "[verify_probe passed (exit 0)]: probe-verified-ok") {
		t.Fatalf("turn 2 assistant_message missing reply or probe stdout: %q", turn2Assistant)
	}

	// 3. Failing verify_probe sets attention_state='blocked', completion_blocked=true, and dispatches ZERO ACP turns.
	var assistantsBefore int
	if err := env.store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'assistant_message';`,
		sess.ID,
	).Scan(&assistantsBefore); err != nil {
		t.Fatalf("count assistant_message before fail: %v", err)
	}

	seedHandoffTestCard(t, env, sess.ID, "card-probe-fail", "testprobe fail")
	st, body = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/handoff-reply", map[string]any{
		"card_id":  "card-probe-fail",
		"reply_id": "confirm",
	})
	if st != http.StatusOK {
		t.Fatalf("failing probe status=%d body=%s", st, string(body))
	}
	var failResp struct {
		Dispatched         bool   `json:"dispatched"`
		VerificationStatus string `json:"verification_status"`
		CompletionBlocked  bool   `json:"completion_blocked"`
	}
	if err := json.Unmarshal(body, &failResp); err != nil {
		t.Fatalf("decode failResp: %v", err)
	}
	if failResp.Dispatched || failResp.VerificationStatus != "failed" || !failResp.CompletionBlocked {
		t.Fatalf("unexpected failResp: %+v body=%s", failResp, string(body))
	}
	env.server.bgWG.Wait()

	var assistantsAfter, turnCountAfter int
	if err := env.store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'assistant_message';`,
		sess.ID,
	).Scan(&assistantsAfter); err != nil {
		t.Fatalf("count assistant_message after fail: %v", err)
	}
	if err := env.store.Reader().QueryRowContext(ctx,
		`SELECT attention_state, turn_count FROM sessions WHERE id = ?;`,
		sess.ID,
	).Scan(&attnState, &turnCountAfter); err != nil {
		t.Fatalf("query session after fail: %v", err)
	}
	if assistantsAfter != assistantsBefore || attnState != "blocked" || turnCountAfter != 2 {
		t.Fatalf("failing probe violated zero-dispatch contract: assistants %d->%d state=%q turns=%d",
			assistantsBefore, assistantsAfter, attnState, turnCountAfter)
	}

	// 4. Verify loadReplayHistory and buildTurnRecordsFromEvents include handoff_reply and probe_result.
	hist := env.server.loadReplayHistory(ctx, sess.ID, 3)
	if len(hist) != 2 {
		t.Fatalf("loadReplayHistory len=%d, want 2: %+v", len(hist), hist)
	}
	if !strings.Contains(hist[0].UserPrompt, "Restarted service manually") {
		t.Fatalf("loadReplayHistory turn 1 missing handoff_reply: %+v", hist[0])
	}
	if !strings.Contains(hist[1].UserPrompt, "Confirmed") || !strings.Contains(hist[1].UserPrompt, "verify_probe passed: probe-verified-ok") {
		t.Fatalf("loadReplayHistory turn 2 missing handoff_reply/probe_result: %+v", hist[1])
	}
	turns, err := env.server.buildTurnRecordsFromEvents(ctx, sess.ID, 2, true)
	if err != nil {
		t.Fatalf("buildTurnRecordsFromEvents: %v", err)
	}
	foundTurn2 := false
	for _, tr := range turns {
		if tr.TurnSeq == 2 {
			foundTurn2 = true
			if !strings.Contains(tr.UserPrompt, "Confirmed") || !strings.Contains(tr.UserPrompt, "verify_probe passed: probe-verified-ok") {
				t.Fatalf("buildTurnRecordsFromEvents turn 2 missing handoff_reply/probe_result: %+v", tr)
			}
		}
	}
	if !foundTurn2 {
		t.Fatalf("buildTurnRecordsFromEvents missing turn 2: %+v", turns)
	}

	// 5. Verify queryPendingHandoffCard tie-breaks deterministically by id DESC when created_at is equal.
	seedHandoffTestCard(t, env, sess.ID, "01TESTCARD0000000000000001", "testprobe ok")
	seedHandoffTestCard(t, env, sess.ID, "01TESTCARD0000000000000002", "testprobe ok")
	pendingCard, err := env.server.queryPendingHandoffCard(ctx, sess.ID)
	if err != nil || pendingCard == nil || pendingCard.ID != "01TESTCARD0000000000000002" {
		t.Fatalf("queryPendingHandoffCard tie-break = (%+v, %v), want 01TESTCARD0000000000000002", pendingCard, err)
	}
}

func TestHTTPHandoffReplyDispatchDrainingQuotaAndBusyQueue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Busy session (attention_state='running') enqueues handoff reply into prompt_queue.
	envBusy := newTestEnv(t, envConfig{withFakeACP: true})
	st, raw := envBusy.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": "pf",
		"title":              "Busy queue handoff",
	})
	if st != http.StatusCreated {
		t.Fatalf("create busy session status=%d body=%s", st, string(raw))
	}
	var sBusy sessionView
	if err := json.Unmarshal(raw, &sBusy); err != nil {
		t.Fatalf("decode sBusy: %v", err)
	}
	if _, err := envBusy.store.Writer().ExecContext(ctx, `UPDATE sessions SET attention_state = 'running' WHERE id = ?;`, sBusy.ID); err != nil {
		t.Fatalf("set running: %v", err)
	}
	seedHandoffTestCard(t, envBusy, sBusy.ID, "card-busy", "testprobe ok")
	st, body := envBusy.doJSON(http.MethodPost, "/api/v1/sessions/"+sBusy.ID+"/handoff-reply", map[string]any{
		"card_id":   "card-busy",
		"free_text": "Queued reply text",
	})
	if st != http.StatusOK {
		t.Fatalf("busy handoff-reply status=%d body=%s", st, string(body))
	}
	var busyResp struct {
		Dispatched bool   `json:"dispatched"`
		Delivery   string `json:"delivery"`
		QueueID    string `json:"queue_id"`
	}
	if err := json.Unmarshal(body, &busyResp); err != nil {
		t.Fatalf("decode busyResp: %v", err)
	}
	if !busyResp.Dispatched || busyResp.Delivery != "queue" || busyResp.QueueID == "" {
		t.Fatalf("unexpected busyResp: %+v body=%s", busyResp, string(body))
	}
	var queuedContent string
	if err := envBusy.store.Reader().QueryRowContext(ctx, `SELECT content FROM prompt_queue WHERE id = ?;`, busyResp.QueueID).Scan(&queuedContent); err != nil || queuedContent != "Queued reply text" {
		t.Fatalf("prompt_queue row got (%q, %v), want Queued reply text", queuedContent, err)
	}

	// 2. Draining server does not dispatch, transitions handoff -> idle, records event, returns draining=true.
	if _, err := envBusy.store.Writer().ExecContext(ctx, `UPDATE sessions SET attention_state = 'handoff' WHERE id = ?;`, sBusy.ID); err != nil {
		t.Fatalf("set handoff: %v", err)
	}
	envBusy.server.SetDraining(true)
	seedHandoffTestCard(t, envBusy, sBusy.ID, "card-drain", "testprobe ok")
	st, body = envBusy.doJSON(http.MethodPost, "/api/v1/sessions/"+sBusy.ID+"/handoff-reply", map[string]any{
		"card_id":   "card-drain",
		"free_text": "Draining reply",
	})
	if st != http.StatusOK {
		t.Fatalf("draining handoff-reply status=%d body=%s", st, string(body))
	}
	var drainResp struct {
		Dispatched bool `json:"dispatched"`
		Draining   bool `json:"draining"`
	}
	if err := json.Unmarshal(body, &drainResp); err != nil {
		t.Fatalf("decode drainResp: %v", err)
	}
	if drainResp.Dispatched || !drainResp.Draining {
		t.Fatalf("unexpected drainResp: %+v body=%s", drainResp, string(body))
	}
	var drainState string
	if err := envBusy.store.Reader().QueryRowContext(ctx, `SELECT attention_state FROM sessions WHERE id = ?;`, sBusy.ID).Scan(&drainState); err != nil || drainState != "idle" {
		t.Fatalf("draining session state = %q err=%v, want idle", drainState, err)
	}

	// 3. Quota exhaustion returns 200 OK (not 429), records handoff_reply + error events, sets attention_state='errored'.
	envQuota := newTestEnv(t, envConfig{
		withFakeACP: true,
		quotaGuard:  denyingQuotaGuard{err: errors.New("daily quota exhausted")},
	})
	st, raw = envQuota.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": "pf",
		"title":              "Quota handoff",
	})
	if st != http.StatusCreated {
		t.Fatalf("create quota session status=%d body=%s", st, string(raw))
	}
	var sQuota sessionView
	if err := json.Unmarshal(raw, &sQuota); err != nil {
		t.Fatalf("decode sQuota: %v", err)
	}
	seedHandoffTestCard(t, envQuota, sQuota.ID, "card-quota", "testprobe ok")
	st, body = envQuota.doJSON(http.MethodPost, "/api/v1/sessions/"+sQuota.ID+"/handoff-reply", map[string]any{
		"card_id":   "card-quota",
		"free_text": "Quota reply",
	})
	if st != http.StatusOK {
		t.Fatalf("quota handoff-reply status=%d want 200 body=%s", st, string(body))
	}
	var quotaResp struct {
		Dispatched    bool   `json:"dispatched"`
		DispatchError string `json:"dispatch_error"`
	}
	if err := json.Unmarshal(body, &quotaResp); err != nil {
		t.Fatalf("decode quotaResp: %v", err)
	}
	if quotaResp.Dispatched || !strings.Contains(quotaResp.DispatchError, "daily quota exhausted") {
		t.Fatalf("unexpected quotaResp: %+v body=%s", quotaResp, string(body))
	}
	var qState string
	if err := envQuota.store.Reader().QueryRowContext(ctx, `SELECT attention_state FROM sessions WHERE id = ?;`, sQuota.ID).Scan(&qState); err != nil || qState != "errored" {
		t.Fatalf("quota session state = %q err=%v, want errored", qState, err)
	}
	var errEvCount, replyEvCount, assistEvCount int
	if err := envQuota.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'error';`, sQuota.ID).Scan(&errEvCount); err != nil {
		t.Fatalf("count error events: %v", err)
	}
	if err := envQuota.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'handoff_reply';`, sQuota.ID).Scan(&replyEvCount); err != nil {
		t.Fatalf("count handoff_reply events: %v", err)
	}
	if err := envQuota.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'assistant_message';`, sQuota.ID).Scan(&assistEvCount); err != nil {
		t.Fatalf("count assistant_message events: %v", err)
	}
	if errEvCount != 1 || replyEvCount != 1 || assistEvCount != 0 {
		t.Fatalf("quota events mismatch: error=%d reply=%d assistant=%d", errEvCount, replyEvCount, assistEvCount)
	}

	// Ensure mcp and db imports remain anchored to exact behavior (fixture mode keeps dispatched=false).
	envFix := newTestEnv(t, envConfig{withFakeACP: false})
	st, raw = envFix.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"primary_project_id": "pf", "title": "Fixture check"})
	if st != http.StatusCreated {
		t.Fatalf("create fixture session: %d %s", st, string(raw))
	}
	var sFix sessionView
	if err := json.Unmarshal(raw, &sFix); err != nil {
		t.Fatalf("decode sFix: %v", err)
	}
	card := mcp.HandoffCardPayload{
		CardID: "card-fix",
		Title:  "Fixture card",
		Reason: "Check dispatched=false",
		QuickReplies: []mcp.QuickReply{
			{ID: "ok", Label: "OK", ReplyText: "Done", Intent: "confirm", ActionMode: "send"},
			{ID: "no", Label: "No", ReplyText: "Skip", Intent: "defer", ActionMode: "send"},
		},
	}
	cb, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal card: %v", err)
	}
	if _, err := envFix.store.Writer().ExecContext(ctx,
		`INSERT INTO handoff_cards(id, session_id, status, card_json, created_at) VALUES ('card-fix', ?, 'pending', ?, ?);`,
		sFix.ID, string(cb), envFix.clock.Now().Unix(),
	); err != nil {
		t.Fatalf("insert card-fix: %v", err)
	}
	st, body = envFix.doJSON(http.MethodPost, "/api/v1/sessions/"+sFix.ID+"/handoff-reply", map[string]any{
		"card_id":  "card-fix",
		"reply_id": "ok",
	})
	if st != http.StatusOK || !strings.Contains(string(body), `"dispatched":false`) {
		t.Fatalf("fixture mode handoff-reply status=%d body=%s, want dispatched=false", st, string(body))
	}
	var fixEv db.EventRecord
	if err := envFix.store.Reader().QueryRowContext(ctx,
		`SELECT kind, summary_text FROM events WHERE session_id = ? AND kind = 'handoff_reply';`,
		sFix.ID,
	).Scan(&fixEv.Kind, &fixEv.SummaryText); err != nil || fixEv.SummaryText != "Done" {
		t.Fatalf("fixture handoff_reply event got (%+v, %v)", fixEv, err)
	}
}
