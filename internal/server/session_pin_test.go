package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// newPinTestEnv builds a server test environment plus a buffered signal that fires once a
// WebSocket stream client has finished subscribing, so WS assertions stay deterministic.
func newPinTestEnv(t *testing.T) (*testEnv, <-chan struct{}) {
	t.Helper()
	subReady := make(chan struct{}, 1)
	env := newTestEnv(t, envConfig{
		onStreamSubscribed: func() {
			select {
			case subReady <- struct{}{}:
			default:
			}
		},
	})
	return env, subReady
}

// createPinTestSession creates a projectless idle session through the real HTTP surface.
func createPinTestSession(t *testing.T, env *testEnv, title string) sessionView {
	t.Helper()
	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": nil,
		"title":              title,
	})
	if st != http.StatusCreated {
		t.Fatalf("POST /api/v1/sessions (%s) status=%d body=%s", title, st, string(raw))
	}
	var sv sessionView
	if err := json.Unmarshal(raw, &sv); err != nil {
		t.Fatalf("decode created session %q: %v body=%s", title, err, string(raw))
	}
	if sv.ID == "" {
		t.Fatalf("created session %q has empty id: %s", title, string(raw))
	}
	return sv
}

// pinTestSessionState reads pinned_at and updated_at straight from the sessions row.
func pinTestSessionState(t *testing.T, env *testEnv, sessionID string) (sql.NullInt64, int64) {
	t.Helper()
	var pinned sql.NullInt64
	var updatedAt int64
	if err := env.store.Reader().QueryRowContext(context.Background(),
		`SELECT pinned_at, updated_at FROM sessions WHERE id = ?;`, sessionID).Scan(&pinned, &updatedAt); err != nil {
		t.Fatalf("query pinned_at/updated_at for %s: %v", sessionID, err)
	}
	return pinned, updatedAt
}

// pinTestSessionAttentionAndPin reads attention_state alongside pinned_at for one session row.
func pinTestSessionAttentionAndPin(t *testing.T, env *testEnv, sessionID string) (string, sql.NullInt64) {
	t.Helper()
	var state string
	var pinned sql.NullInt64
	if err := env.store.Reader().QueryRowContext(context.Background(),
		`SELECT attention_state, pinned_at FROM sessions WHERE id = ?;`, sessionID).Scan(&state, &pinned); err != nil {
		t.Fatalf("query attention_state/pinned_at for %s: %v", sessionID, err)
	}
	return state, pinned
}

// pinTestExec runs a direct SQL mutation against the writer pool (state setup only).
func pinTestExec(t *testing.T, env *testEnv, query string, args ...any) {
	t.Helper()
	if _, err := env.store.Writer().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("exec %q (%v): %v", query, args, err)
	}
}

// pinTestPatch sends PATCH /api/v1/sessions/{id} and decodes the returned session view.
func pinTestPatch(t *testing.T, env *testEnv, sessionID string, body map[string]any, wantStatus int) sessionView {
	t.Helper()
	st, raw := env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sessionID, body)
	if st != wantStatus {
		t.Fatalf("PATCH /api/v1/sessions/%s %v status=%d want=%d body=%s", sessionID, body, st, wantStatus, string(raw))
	}
	var view sessionView
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("decode PATCH %s view: %v body=%s", sessionID, err, string(raw))
	}
	return view
}

// pinTestWaitSessionUpdatedReason waits for the next WS session_updated frame belonging to
// sessionID and returns its decoded reason.
func pinTestWaitSessionUpdatedReason(t *testing.T, wsConn *websocket.Conn, sessionID string) string {
	t.Helper()
	frame := readWSFrameMatching(t, wsConn, 5*time.Second, func(f streamEventFrame) bool {
		return f.SessionID == sessionID && f.Kind == "session_updated"
	})
	if frame.Seq != 0 || frame.Layer != 1 {
		t.Fatalf("WS session_updated frame seq=%d layer=%d, want 0/1 (session=%s)", frame.Seq, frame.Layer, sessionID)
	}
	return decodeSessionUpdatedReason(t, frame.Payload)
}

// pinTestExpectNoSessionUpdated asserts that no WS session_updated frame for sessionID arrives
// before d elapses. A coder/websocket Read that times out closes the connection, so callers must
// treat this as the final assertion on wsConn.
func pinTestExpectNoSessionUpdated(t *testing.T, wsConn *websocket.Conn, sessionID string, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	for {
		_, data, err := wsConn.Read(ctx)
		if err != nil {
			return // deadline (or close) reached with no matching frame: success
		}
		var frame streamEventFrame
		if jerr := json.Unmarshal(data, &frame); jerr != nil {
			t.Fatalf("unmarshal ws frame %s: %v", string(data), jerr)
		}
		if frame.SessionID == sessionID && frame.Kind == "session_updated" {
			t.Fatalf("unexpected WS session_updated frame for %s (reason=%s); no-op pin updates must not publish",
				sessionID, decodeSessionUpdatedReason(t, frame.Payload))
		}
	}
}

// pinTestPatchRaw issues a PATCH without touching *testing.T so it is safe from spawned
// goroutines (t.Fatalf must never run off the test goroutine).
func pinTestPatchRaw(client *http.Client, baseURL, sessionID string, body map[string]any) (int, []byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequest(http.MethodPatch, baseURL+"/api/v1/sessions/"+sessionID, bytes.NewReader(raw))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	data, rerr := io.ReadAll(resp.Body)
	cerr := resp.Body.Close()
	if rerr != nil {
		return resp.StatusCode, nil, rerr
	}
	if cerr != nil {
		return resp.StatusCode, data, cerr
	}
	return resp.StatusCode, data, nil
}

func TestSessionPinPatchIdleRePinUnpinHTTPDBWS(t *testing.T) {
	t.Parallel()
	env, subReady := newPinTestEnv(t)
	wsConn := dialStreamWS(t, env.ts.URL, subReady)

	sess := createPinTestSession(t, env, "ピン留め対象セッション")
	if sess.Pinned || sess.PinnedAt != nil {
		t.Fatalf("fresh session view pinned=%v pinned_at=%v, want false/nil", sess.Pinned, sess.PinnedAt)
	}
	createdPinned, createdUpdated := pinTestSessionState(t, env, sess.ID)
	if createdPinned.Valid {
		t.Fatalf("fresh session pinned_at = %d, want NULL", createdPinned.Int64)
	}

	// --- 1. Pin the idle session: HTTP view, DB row (updated_at untouched), and WS event. ---
	env.clock.Advance(time.Second)
	pinTS := env.clock.Now().Unix()
	st, raw := env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sess.ID, map[string]any{"pinned": true})
	if st != http.StatusOK {
		t.Fatalf("PATCH pinned=true status=%d body=%s", st, string(raw))
	}
	if !strings.Contains(string(raw), `"pinned":true`) {
		t.Fatalf("pinned response missing pinned:true: %s", string(raw))
	}
	var pinnedView sessionView
	if err := json.Unmarshal(raw, &pinnedView); err != nil {
		t.Fatalf("decode pinned view: %v body=%s", err, string(raw))
	}
	if !pinnedView.Pinned || pinnedView.PinnedAt == nil || *pinnedView.PinnedAt != pinTS {
		t.Fatalf("pinned view = {pinned:%v pinned_at:%v}, want {true, %d}", pinnedView.Pinned, pinnedView.PinnedAt, pinTS)
	}
	dbPinned, dbUpdated := pinTestSessionState(t, env, sess.ID)
	if !dbPinned.Valid || dbPinned.Int64 != pinTS {
		t.Fatalf("DB pinned_at = %v, want %d", dbPinned, pinTS)
	}
	if dbUpdated != createdUpdated {
		t.Fatalf("DB updated_at = %d, want %d unchanged after pin", dbUpdated, createdUpdated)
	}
	if got := pinTestWaitSessionUpdatedReason(t, wsConn, sess.ID); got != "pinned" {
		t.Fatalf("WS session_updated reason after pin = %q, want pinned", got)
	}

	// --- 2. Re-pin at a later clock tick keeps the original pinned_at. ---
	env.clock.Advance(2 * time.Second)
	rePinTS := env.clock.Now().Unix()
	if rePinTS <= pinTS {
		t.Fatalf("fake clock did not advance: rePinTS=%d pinTS=%d", rePinTS, pinTS)
	}
	st, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sess.ID, map[string]any{"pinned": true})
	if st != http.StatusOK {
		t.Fatalf("re-pin PATCH status=%d body=%s", st, string(raw))
	}
	var rePinView sessionView
	if err := json.Unmarshal(raw, &rePinView); err != nil {
		t.Fatalf("decode re-pin view: %v body=%s", err, string(raw))
	}
	if !rePinView.Pinned || rePinView.PinnedAt == nil || *rePinView.PinnedAt != pinTS {
		t.Fatalf("re-pin view = {pinned:%v pinned_at:%v}, want {true, %d} (idempotent pin)", rePinView.Pinned, rePinView.PinnedAt, pinTS)
	}
	dbPinned, dbUpdated = pinTestSessionState(t, env, sess.ID)
	if !dbPinned.Valid || dbPinned.Int64 != pinTS {
		t.Fatalf("DB pinned_at after re-pin = %v, want %d", dbPinned, pinTS)
	}
	if dbUpdated != createdUpdated {
		t.Fatalf("DB updated_at after re-pin = %d, want %d unchanged", dbUpdated, createdUpdated)
	}
	// A no-op re-pin must not publish a redundant session_updated frame; that suppression is
	// asserted with a dedicated read deadline in TestSessionPinNoopRepinDoesNotPublishWS (a
	// timed-out WS read closes the connection, so it must be the last assertion on a socket).

	// --- 3. Unpin clears pinned_at in the DB and omits pinned_at from the JSON view. ---
	env.clock.Advance(time.Second)
	st, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sess.ID, map[string]any{"pinned": false})
	if st != http.StatusOK {
		t.Fatalf("unpin PATCH status=%d body=%s", st, string(raw))
	}
	if strings.Contains(string(raw), `"pinned_at"`) {
		t.Fatalf("unpinned view must omit pinned_at: %s", string(raw))
	}
	var unpinnedView sessionView
	if err := json.Unmarshal(raw, &unpinnedView); err != nil {
		t.Fatalf("decode unpinned view: %v body=%s", err, string(raw))
	}
	if unpinnedView.Pinned || unpinnedView.PinnedAt != nil {
		t.Fatalf("unpinned view = {pinned:%v pinned_at:%v}, want {false, nil}", unpinnedView.Pinned, unpinnedView.PinnedAt)
	}
	dbPinned, dbUpdated = pinTestSessionState(t, env, sess.ID)
	if dbPinned.Valid {
		t.Fatalf("DB pinned_at after unpin = %d, want NULL", dbPinned.Int64)
	}
	if dbUpdated != createdUpdated {
		t.Fatalf("DB updated_at after unpin = %d, want %d unchanged", dbUpdated, createdUpdated)
	}
	if got := pinTestWaitSessionUpdatedReason(t, wsConn, sess.ID); got != "pinned" {
		t.Fatalf("WS session_updated reason after unpin = %q, want pinned", got)
	}
}

func TestSessionPinAllowedForEveryActiveAttentionState(t *testing.T) {
	t.Parallel()
	env, _ := newPinTestEnv(t)
	sess := createPinTestSession(t, env, "稼働状態ピン留め")
	_, createdUpdated := pinTestSessionState(t, env, sess.ID)

	for _, state := range []string{"idle", "running", "waiting_exec", "handoff", "blocked", "errored"} {
		pinTestExec(t, env, `UPDATE sessions SET attention_state = ?, pinned_at = NULL WHERE id = ?;`, state, sess.ID)
		env.clock.Advance(time.Second)
		pinTS := env.clock.Now().Unix()
		view := pinTestPatch(t, env, sess.ID, map[string]any{"pinned": true}, http.StatusOK)
		if !view.Pinned || view.PinnedAt == nil || *view.PinnedAt != pinTS {
			t.Fatalf("pin while %s: view = {pinned:%v pinned_at:%v}, want {true, %d}", state, view.Pinned, view.PinnedAt, pinTS)
		}
		if view.AttentionState != state {
			t.Fatalf("pin while %s changed attention_state to %q", state, view.AttentionState)
		}
		dbPinned, dbUpdated := pinTestSessionState(t, env, sess.ID)
		if !dbPinned.Valid || dbPinned.Int64 != pinTS {
			t.Fatalf("pin while %s: DB pinned_at = %v, want %d", state, dbPinned, pinTS)
		}
		if dbUpdated != createdUpdated {
			t.Fatalf("pin while %s: DB updated_at = %d, want %d unchanged", state, dbUpdated, createdUpdated)
		}
	}
}

func TestSessionPinOrdersBeforeNewerUnpinnedInListAndBootstrap(t *testing.T) {
	t.Parallel()
	env, _ := newPinTestEnv(t)
	pinnedSess := createPinTestSession(t, env, "古いがピン留め")
	env.clock.Advance(time.Second)
	pinTS := env.clock.Now().Unix()
	view := pinTestPatch(t, env, pinnedSess.ID, map[string]any{"pinned": true}, http.StatusOK)
	if !view.Pinned || view.PinnedAt == nil || *view.PinnedAt != pinTS {
		t.Fatalf("pin view = {pinned:%v pinned_at:%v}, want {true, %d}", view.Pinned, view.PinnedAt, pinTS)
	}

	env.clock.Advance(time.Minute)
	newerSess := createPinTestSession(t, env, "新しい未ピン留め")
	if newerSess.UpdatedAt <= pinnedSess.UpdatedAt {
		t.Fatalf("newer session updated_at = %d, want > pinned session updated_at %d", newerSess.UpdatedAt, pinnedSess.UpdatedAt)
	}

	assertOrdering := func(label string, views []sessionView) {
		t.Helper()
		pinnedIdx, newerIdx := -1, -1
		for i, sv := range views {
			switch sv.ID {
			case pinnedSess.ID:
				pinnedIdx = i
				if !sv.Pinned || sv.PinnedAt == nil || *sv.PinnedAt != pinTS {
					t.Fatalf("%s: pinned session view = {pinned:%v pinned_at:%v}, want {true, %d}", label, sv.Pinned, sv.PinnedAt, pinTS)
				}
			case newerSess.ID:
				newerIdx = i
				if sv.Pinned || sv.PinnedAt != nil {
					t.Fatalf("%s: newer session must stay unpinned, got {pinned:%v pinned_at:%v}", label, sv.Pinned, sv.PinnedAt)
				}
			}
		}
		if pinnedIdx < 0 || newerIdx < 0 {
			t.Fatalf("%s: missing sessions in payload (pinned idx=%d, newer idx=%d)", label, pinnedIdx, newerIdx)
		}
		if pinnedIdx > newerIdx {
			t.Fatalf("%s: pinned session index=%d must sort before newer unpinned index=%d", label, pinnedIdx, newerIdx)
		}
	}

	st, raw := env.doJSON(http.MethodGet, "/api/v1/sessions", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions status=%d body=%s", st, string(raw))
	}
	var listResp struct {
		Sessions []sessionView `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &listResp); err != nil {
		t.Fatalf("decode sessions list: %v body=%s", err, string(raw))
	}
	assertOrdering("GET /api/v1/sessions", listResp.Sessions)

	st, raw = env.doJSON(http.MethodGet, "/api/v1/bootstrap", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /api/v1/bootstrap status=%d body=%s", st, string(raw))
	}
	var bootResp struct {
		Sessions struct {
			NeedsAttention []sessionView `json:"needs_attention"`
			ActiveNow      []sessionView `json:"active_now"`
			Recent         []sessionView `json:"recent"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &bootResp); err != nil {
		t.Fatalf("decode bootstrap: %v body=%s", err, string(raw))
	}
	// Both sessions are idle, so the recent bucket carries the shared ordering.
	assertOrdering("GET /api/v1/bootstrap sessions.recent", bootResp.Sessions.Recent)
}

func TestSessionPinArchiveClearsPinAndPublishes(t *testing.T) {
	t.Parallel()
	env, subReady := newPinTestEnv(t)
	wsConn := dialStreamWS(t, env.ts.URL, subReady)

	sess := createPinTestSession(t, env, "アーカイブでピン解除")
	_, createdUpdated := pinTestSessionState(t, env, sess.ID)
	env.clock.Advance(time.Second)
	pinTS := env.clock.Now().Unix()
	view := pinTestPatch(t, env, sess.ID, map[string]any{"pinned": true}, http.StatusOK)
	if !view.Pinned || view.PinnedAt == nil || *view.PinnedAt != pinTS {
		t.Fatalf("pin view = {pinned:%v pinned_at:%v}, want {true, %d}", view.Pinned, view.PinnedAt, pinTS)
	}
	if got := pinTestWaitSessionUpdatedReason(t, wsConn, sess.ID); got != "pinned" {
		t.Fatalf("WS session_updated reason after pin = %q, want pinned", got)
	}

	// Archiving a pinned session clears pinned_at in the same UPDATE and emits both reasons.
	env.clock.Advance(time.Second)
	archiveTS := env.clock.Now().Unix()
	st, raw := env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sess.ID, map[string]any{"attention_state": "archived"})
	if st != http.StatusOK {
		t.Fatalf("PATCH attention_state=archived status=%d body=%s", st, string(raw))
	}
	var archivedView sessionView
	if err := json.Unmarshal(raw, &archivedView); err != nil {
		t.Fatalf("decode archived view: %v body=%s", err, string(raw))
	}
	if archivedView.AttentionState != "archived" {
		t.Fatalf("archived view attention_state = %q, want archived", archivedView.AttentionState)
	}
	if archivedView.Pinned || archivedView.PinnedAt != nil {
		t.Fatalf("archived view still pinned: {pinned:%v pinned_at:%v}", archivedView.Pinned, archivedView.PinnedAt)
	}
	state, dbPinned := pinTestSessionAttentionAndPin(t, env, sess.ID)
	if state != "archived" {
		t.Fatalf("DB attention_state = %q, want archived", state)
	}
	if dbPinned.Valid {
		t.Fatalf("DB pinned_at after archive = %d, want NULL", dbPinned.Int64)
	}
	_, updatedAfterArchive := pinTestSessionState(t, env, sess.ID)
	if updatedAfterArchive != archiveTS {
		t.Fatalf("DB updated_at after archive = %d, want %d", updatedAfterArchive, archiveTS)
	}
	if updatedAfterArchive == createdUpdated {
		t.Fatalf("DB updated_at after archive = %d, want archive timestamp %d", updatedAfterArchive, archiveTS)
	}

	reasons := map[string]bool{}
	for len(reasons) < 2 {
		reasons[pinTestWaitSessionUpdatedReason(t, wsConn, sess.ID)] = true
	}
	if !reasons["attention_state"] || !reasons["pinned"] {
		t.Fatalf("WS session_updated reasons after archiving a pinned session = %v, want attention_state and pinned", reasons)
	}
}

func TestSessionPinNegativeAndBoundaryCases(t *testing.T) {
	t.Parallel()
	t.Run("unknown_session_returns_404", func(t *testing.T) {
		env, _ := newPinTestEnv(t)
		unknownID := "sess-pin-does-not-exist"
		st, raw := env.doJSON(http.MethodPatch, "/api/v1/sessions/"+unknownID, map[string]any{"pinned": true})
		if st != http.StatusNotFound {
			t.Fatalf("PATCH pinned on unknown session status=%d want=404 body=%s", st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, "not_found")
		var count int
		if err := env.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM sessions WHERE id = ?;`, unknownID).Scan(&count); err != nil {
			t.Fatalf("count unknown session rows: %v", err)
		}
		if count != 0 {
			t.Fatalf("unknown session rows = %d, want 0 (no row created)", count)
		}
	})

	t.Run("side_session_pin_rejected_without_db_mutation", func(t *testing.T) {
		env, _ := newPinTestEnv(t)
		sess := createPinTestSession(t, env, "サイドセッション")
		pinTestExec(t, env, `UPDATE sessions SET source = 'side_session' WHERE id = ?;`, sess.ID)
		_, updatedBefore := pinTestSessionState(t, env, sess.ID)

		env.clock.Advance(time.Second)
		st, raw := env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sess.ID, map[string]any{"pinned": true})
		if st != http.StatusUnprocessableEntity {
			t.Fatalf("PATCH pinned on side session status=%d want=422 body=%s", st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, "side_session_not_pinnable")

		state, dbPinned := pinTestSessionAttentionAndPin(t, env, sess.ID)
		if dbPinned.Valid {
			t.Fatalf("side session pinned_at = %d, want NULL (rejected request must not mutate)", dbPinned.Int64)
		}
		if state != "idle" {
			t.Fatalf("side session attention_state = %q, want idle", state)
		}
		if _, updatedAfter := pinTestSessionState(t, env, sess.ID); updatedAfter != updatedBefore {
			t.Fatalf("side session updated_at = %d, want %d unchanged", updatedAfter, updatedBefore)
		}
	})

	t.Run("archived_session_pin_rejected_without_db_mutation", func(t *testing.T) {
		env, _ := newPinTestEnv(t)
		sess := createPinTestSession(t, env, "アーカイブ済みセッション")
		env.clock.Advance(time.Second)
		archView := pinTestPatch(t, env, sess.ID, map[string]any{"attention_state": "archived"}, http.StatusOK)
		if archView.AttentionState != "archived" {
			t.Fatalf("archive PATCH attention_state = %q, want archived", archView.AttentionState)
		}
		_, updatedBefore := pinTestSessionState(t, env, sess.ID)

		env.clock.Advance(time.Second)
		st, raw := env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sess.ID, map[string]any{"pinned": true})
		if st != http.StatusUnprocessableEntity {
			t.Fatalf("PATCH pinned on archived session status=%d want=422 body=%s", st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, "archived_session_not_pinnable")

		state, dbPinned := pinTestSessionAttentionAndPin(t, env, sess.ID)
		if dbPinned.Valid {
			t.Fatalf("archived session pinned_at = %d, want NULL", dbPinned.Int64)
		}
		if state != "archived" {
			t.Fatalf("archived session attention_state = %q, want archived", state)
		}
		if _, updatedAfter := pinTestSessionState(t, env, sess.ID); updatedAfter != updatedBefore {
			t.Fatalf("archived session updated_at = %d, want %d unchanged", updatedAfter, updatedBefore)
		}
	})

	t.Run("combined_archive_and_pin_rejected_without_db_mutation", func(t *testing.T) {
		env, _ := newPinTestEnv(t)
		idle := createPinTestSession(t, env, "同時アーカイブとピン")
		_, idleUpdatedBefore := pinTestSessionState(t, env, idle.ID)

		env.clock.Advance(time.Second)
		st, raw := env.doJSON(http.MethodPatch, "/api/v1/sessions/"+idle.ID, map[string]any{
			"attention_state": "archived",
			"pinned":          true,
		})
		if st != http.StatusUnprocessableEntity {
			t.Fatalf("combined archive+pin status=%d want=422 body=%s", st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, "archived_session_not_pinnable")

		state, dbPinned := pinTestSessionAttentionAndPin(t, env, idle.ID)
		if state != "idle" {
			t.Fatalf("combined archive+pin left attention_state = %q, want idle (no mutation)", state)
		}
		if dbPinned.Valid {
			t.Fatalf("combined archive+pin left pinned_at = %d, want NULL", dbPinned.Int64)
		}
		if _, updatedAfter := pinTestSessionState(t, env, idle.ID); updatedAfter != idleUpdatedBefore {
			t.Fatalf("combined archive+pin updated_at = %d, want %d unchanged", updatedAfter, idleUpdatedBefore)
		}

		// The same rejected combo must also leave an existing pin untouched.
		pinned := createPinTestSession(t, env, "ピン済みセッション")
		env.clock.Advance(time.Second)
		pinTS := env.clock.Now().Unix()
		pinView := pinTestPatch(t, env, pinned.ID, map[string]any{"pinned": true}, http.StatusOK)
		if !pinView.Pinned || pinView.PinnedAt == nil || *pinView.PinnedAt != pinTS {
			t.Fatalf("pin view = {pinned:%v pinned_at:%v}, want {true, %d}", pinView.Pinned, pinView.PinnedAt, pinTS)
		}

		env.clock.Advance(time.Second)
		st, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+pinned.ID, map[string]any{
			"attention_state": "archived",
			"pinned":          true,
		})
		if st != http.StatusUnprocessableEntity {
			t.Fatalf("combined archive+pin on pinned session status=%d want=422 body=%s", st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, "archived_session_not_pinnable")

		state, dbPinned = pinTestSessionAttentionAndPin(t, env, pinned.ID)
		if state != "idle" {
			t.Fatalf("combined archive+pin on pinned session left attention_state = %q, want idle", state)
		}
		if !dbPinned.Valid || dbPinned.Int64 != pinTS {
			t.Fatalf("combined archive+pin on pinned session left pinned_at = %v, want %d", dbPinned, pinTS)
		}
	})
}

// TestSessionPinNoopRepinDoesNotPublishWS proves a no-op pin update (already pinned -> pin again)
// publishes zero WS session_updated frames, while the initial pin still publishes exactly one.
func TestSessionPinNoopRepinDoesNotPublishWS(t *testing.T) {
	t.Parallel()
	env, subReady := newPinTestEnv(t)
	wsConn := dialStreamWS(t, env.ts.URL, subReady)

	sess := createPinTestSession(t, env, "再ピン留め無通知")
	env.clock.Advance(time.Second)
	pinView := pinTestPatch(t, env, sess.ID, map[string]any{"pinned": true}, http.StatusOK)
	if !pinView.Pinned || pinView.PinnedAt == nil {
		t.Fatalf("pin view = {pinned:%v pinned_at:%v}, want pinned with pinned_at", pinView.Pinned, pinView.PinnedAt)
	}
	if got := pinTestWaitSessionUpdatedReason(t, wsConn, sess.ID); got != "pinned" {
		t.Fatalf("WS session_updated reason after pin = %q, want pinned", got)
	}

	env.clock.Advance(time.Second)
	rePinView := pinTestPatch(t, env, sess.ID, map[string]any{"pinned": true}, http.StatusOK)
	if !rePinView.Pinned || rePinView.PinnedAt == nil || *rePinView.PinnedAt != *pinView.PinnedAt {
		t.Fatalf("no-op re-pin view = {pinned:%v pinned_at:%v}, want {true, %d}", rePinView.Pinned, rePinView.PinnedAt, *pinView.PinnedAt)
	}
	// Terminal assertion: a timed-out WS read closes wsConn.
	pinTestExpectNoSessionUpdated(t, wsConn, sess.ID, 600*time.Millisecond)
}

// TestSessionPinArchivedPinRaceNeverLeavesArchivedPinnedRow races archive against pin across many
// sessions and rounds under -race: the atomic guarded pin UPDATE must guarantee the DB never holds
// a row that is both archived and pinned, and any rejected pin must answer 422.
func TestSessionPinArchivedPinRaceNeverLeavesArchivedPinnedRow(t *testing.T) {
	t.Parallel()
	env, _ := newPinTestEnv(t)
	client := env.ts.Client()
	baseURL := env.ts.URL

	const rounds = 3
	const sessionsPerRound = 6
	for round := 0; round < rounds; round++ {
		ids := make([]string, 0, sessionsPerRound)
		for i := 0; i < sessionsPerRound; i++ {
			ids = append(ids, createPinTestSession(t, env, fmt.Sprintf("pin-race-r%d-s%d", round, i)).ID)
		}
		// Pre-pin half of the sessions so the race also exercises archive-clears-pin.
		for i, id := range ids {
			if i%2 != 0 {
				continue
			}
			pinTestPatch(t, env, id, map[string]any{"pinned": true}, http.StatusOK)
		}

		pinStatus := make([]int, len(ids))
		pinBody := make([][]byte, len(ids))
		pinErr := make([]error, len(ids))
		archStatus := make([]int, len(ids))
		archErr := make([]error, len(ids))

		start := make(chan struct{})
		var wg sync.WaitGroup
		for i, id := range ids {
			wg.Add(2)
			go func(i int, id string) {
				defer wg.Done()
				<-start
				st, _, err := pinTestPatchRaw(client, baseURL, id, map[string]any{"attention_state": "archived"})
				archStatus[i] = st
				archErr[i] = err
			}(i, id)
			go func(i int, id string) {
				defer wg.Done()
				<-start
				st, body, err := pinTestPatchRaw(client, baseURL, id, map[string]any{"pinned": true})
				pinStatus[i] = st
				pinBody[i] = body
				pinErr[i] = err
			}(i, id)
		}
		close(start)
		wg.Wait()

		for i, id := range ids {
			if archErr[i] != nil {
				t.Fatalf("round %d archive %s: %v", round, id, archErr[i])
			}
			if archStatus[i] != http.StatusOK {
				t.Fatalf("round %d archive %s status=%d, want 200", round, id, archStatus[i])
			}
			if pinErr[i] != nil {
				t.Fatalf("round %d pin %s: %v", round, id, pinErr[i])
			}
			switch pinStatus[i] {
			case http.StatusOK:
			case http.StatusUnprocessableEntity:
				assertAPIErrorEnvelope(t, pinBody[i], "archived_session_not_pinnable")
			default:
				t.Fatalf("round %d pin %s status=%d body=%s, want 200 or 422", round, id, pinStatus[i], string(pinBody[i]))
			}
		}

		var archivedAndPinned int
		if err := env.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM sessions WHERE attention_state = 'archived' AND pinned_at IS NOT NULL;`,
		).Scan(&archivedAndPinned); err != nil {
			t.Fatalf("round %d count archived+pinned rows: %v", round, err)
		}
		if archivedAndPinned != 0 {
			t.Fatalf("round %d: %d row(s) are both archived and pinned", round, archivedAndPinned)
		}
		for _, id := range ids {
			state, dbPinned := pinTestSessionAttentionAndPin(t, env, id)
			if state != "archived" {
				t.Fatalf("round %d session %s attention_state = %q, want archived", round, id, state)
			}
			if dbPinned.Valid {
				t.Fatalf("round %d session %s pinned_at = %d, want NULL after archive", round, id, dbPinned.Int64)
			}
		}
	}
}
