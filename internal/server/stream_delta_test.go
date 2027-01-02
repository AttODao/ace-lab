package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/coder/websocket"
)

type stubStreamDriver struct {
	mu       sync.Mutex
	clock    config.Clock
	lastUsed time.Time
	onUpdate func(acp.UpdateEvent)
	midReady chan struct{}
	release  chan struct{}
}

func (d *stubStreamDriver) PID() int { return 0 }
func (d *stubStreamDriver) LastUsed() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastUsed
}
func (d *stubStreamDriver) Touch() {
	d.mu.Lock()
	d.lastUsed = d.clock.Now()
	d.mu.Unlock()
}
func (d *stubStreamDriver) NewSession(_ context.Context, _ acp.DriverSessionParams) (string, error) {
	return "stub-acp-sess-1", nil
}
func (d *stubStreamDriver) LoadSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *stubStreamDriver) ForkSession(_ context.Context, _ acp.DriverSessionParams) (string, error) {
	return "", acp.ErrForkUnsupported
}
func (d *stubStreamDriver) Steer(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}
func (d *stubStreamDriver) CancelSession(_ string) error { return nil }
func (d *stubStreamDriver) Close()                       {}

func (d *stubStreamDriver) Prompt(ctx context.Context, providerSID string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	emit := func(ev acp.UpdateEvent) {
		ev.SessionID = providerSID
		if d.onUpdate != nil {
			d.onUpdate(ev)
		}
	}

	emit(acp.UpdateEvent{
		Kind:      "agent_thought_chunk",
		Reasoning: "Checking repository files...",
	})
	emit(acp.UpdateEvent{
		Kind:       "tool_call",
		ToolCallID: "tc-read-1",
		ToolName:   "read_file",
		ToolTitle:  "Read README.md",
		ToolKind:   "read",
		Status:     "in_progress",
		RawInput:   json.RawMessage(`{"path":"README.md"}`),
		Locations:  []acp.ToolLocation{{Path: "README.md", Line: 1}},
	})
	emit(acp.UpdateEvent{
		Kind:       "tool_call_update",
		ToolCallID: "tc-read-1",
		ToolName:   "Read README.md",
		ToolTitle:  "Read README.md",
		Status:     "completed",
		RawOutput:  json.RawMessage(`"hello"`),
	})
	emit(acp.UpdateEvent{
		Kind:      "agent_thought_chunk",
		Reasoning: "Synthesizing summary...",
	})
	emit(acp.UpdateEvent{
		Kind: "agent_message_chunk",
		Text: "First ",
	})

	// Pause mid-turn so test can deterministically inspect GET /api/v1/sessions/{id} active_turn.
	close(d.midReady)
	select {
	case <-d.release:
	case <-ctx.Done():
		return acp.SessionPromptResult{}, ctx.Err()
	}

	emit(acp.UpdateEvent{
		Kind: "agent_message_chunk",
		Text: "answer.",
	})
	emit(acp.UpdateEvent{
		Kind:      "usage_update",
		UsageUsed: 48000,
		UsageSize: 200000,
	})

	return acp.SessionPromptResult{
		StopReason: "end_turn",
		Text:       "First answer.",
		ToolCalls:  1,
		Usage: &acp.SessionPromptUsage{
			InputTokens:  120,
			OutputTokens: 25,
			TotalTokens:  145,
		},
	}, nil
}

func TestStreamDeltaLiveWSPersistedTraceActiveTurnAndClientID(t *testing.T) {
	t.Parallel()
	midReady := make(chan struct{})
	release := make(chan struct{})
	subReady := make(chan struct{}, 1)

	env := newTestEnv(t, envConfig{
		onStreamSubscribed: func() {
			select {
			case subReady <- struct{}{}:
			default:
			}
		},
	})
	// Re-create ACP WorkerManager with our deterministic streaming driver factory.
	acpMgr := acp.NewWorkerManager(
		acp.WithStore(env.store),
		acp.WithBlobStore(env.blobStore),
		acp.WithEventBus(env.bus),
		acp.WithClock(env.clock),
		acp.WithDriverFactory(acp.DefaultDriverKind, func(_ context.Context, cfg acp.SessionConfig, limits acp.DriverLimits) (acp.EngineDriver, error) {
			return &stubStreamDriver{
				clock:    limits.Clock,
				lastUsed: limits.Clock.Now(),
				onUpdate: cfg.Callbacks.OnUpdate,
				midReady: midReady,
				release:  release,
			}, nil
		}),
	)
	t.Cleanup(func() {
		acpMgr.Shutdown(context.Background())
	})
	env.server.acp = acpMgr
	env.server.fixtureMode = false
	if st, raw := env.doJSON(http.MethodPatch, "/api/v1/settings", map[string]any{"auto_title_interval": 0}); st != http.StatusOK {
		t.Fatalf("disable auto_title_interval status=%d body=%s", st, string(raw))
	}

	// 1. Connect WebSocket subscriber before sending message.
	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/api/v1/stream?after_seq=0"
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer wsCancel()
	conn, resp, err := websocket.Dial(wsCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	if resp != nil && resp.Body != nil {
		if cerr := resp.Body.Close(); cerr != nil {
			t.Fatalf("close ws upgrade body: %v", cerr)
		}
	}
	defer func() {
		if cerr := conn.CloseNow(); cerr != nil {
			t.Logf("ws close: %v", cerr)
		}
	}()
	select {
	case <-subReady:
	case <-wsCtx.Done():
		t.Fatalf("timed out waiting for WS subscription ready")
	}

	var framesMu sync.Mutex
	var deltaFrames []acp.StreamDeltaPayload
	var eventFrames []streamEventFrame
	assistantPersisted := make(chan streamEventFrame, 1)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			_, data, rerr := conn.Read(wsCtx)
			if rerr != nil {
				return
			}
			var fr streamEventFrame
			if jerr := json.Unmarshal(data, &fr); jerr != nil {
				return
			}
			if fr.Type == "stream_delta" {
				if fr.Seq != 0 || fr.Kind != "stream_delta" {
					t.Errorf("unexpected stream_delta frame envelope: %+v", fr)
				}
				var dp acp.StreamDeltaPayload
				if jerr := json.Unmarshal([]byte(fr.Payload), &dp); jerr != nil {
					t.Errorf("unmarshal stream_delta payload: %v", jerr)
					continue
				}
				framesMu.Lock()
				deltaFrames = append(deltaFrames, dp)
				framesMu.Unlock()
			} else if fr.Type == "event" {
				framesMu.Lock()
				eventFrames = append(eventFrames, fr)
				framesMu.Unlock()
				if fr.Kind == "assistant_message" {
					select {
					case assistantPersisted <- fr:
					default:
					}
				}
			}
		}
	}()

	// 2. Create session with initial_message + client_id (test client_id on handleCreateSession too).
	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": nil,
		"title":              "Stream Delta Test",
	})
	if st != http.StatusCreated {
		t.Fatalf("create session status=%d body=%s", st, string(raw))
	}
	var sess sessionView
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}

	// Upload a tiny blob so we can verify attachment_hashes + client_id merge in user_message payload_json.
	blobReq, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/blobs", bytes.NewReader([]byte("sample")))
	if err != nil {
		t.Fatalf("new blob req: %v", err)
	}
	blobReq.Header.Set("Content-Type", "text/plain")
	blobResp, err := env.ts.Client().Do(blobReq)
	if err != nil {
		t.Fatalf("upload blob: %v", err)
	}
	blobRaw, rerr := io.ReadAll(blobResp.Body)
	cerr := blobResp.Body.Close()
	if rerr != nil || cerr != nil || blobResp.StatusCode != http.StatusCreated {
		t.Fatalf("upload blob status=%d rerr=%v cerr=%v body=%s", blobResp.StatusCode, rerr, cerr, string(blobRaw))
	}
	var blobRec struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(blobRaw, &blobRec); err != nil || blobRec.SHA256 == "" {
		t.Fatalf("decode blob upload %q: %v", string(blobRaw), err)
	}
	blobHash := blobRec.SHA256

	// 3. POST /api/v1/sessions/{id}/messages with client_id + attachment_hashes.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"content":           "Summarize README.md",
		"delivery":          "send",
		"client_id":         "cid-optimistic-1",
		"attachment_hashes": []string{blobHash},
	})
	if st != http.StatusAccepted {
		t.Fatalf("post message status=%d body=%s", st, string(raw))
	}
	var postResp map[string]any
	if err := json.Unmarshal(raw, &postResp); err != nil {
		t.Fatalf("decode post response: %v", err)
	}
	if postResp["client_id"] != "cid-optimistic-1" {
		t.Fatalf("POST /messages client_id = %v, want cid-optimistic-1", postResp["client_id"])
	}

	// Verify user_message payload_json persisted BOTH client_id and attachment_hashes.
	var userPayloadStr string
	if err := env.store.Reader().QueryRow(
		`SELECT COALESCE(payload_json, '') FROM events WHERE session_id = ? AND turn_seq = 1 AND kind = 'user_message';`,
		sess.ID,
	).Scan(&userPayloadStr); err != nil {
		t.Fatalf("query user_message payload_json: %v", err)
	}
	var userPayload map[string]any
	if err := json.Unmarshal([]byte(userPayloadStr), &userPayload); err != nil {
		t.Fatalf("unmarshal user_message payload_json %q: %v", userPayloadStr, err)
	}
	if userPayload["client_id"] != "cid-optimistic-1" {
		t.Fatalf("user_message payload_json client_id = %v, want cid-optimistic-1", userPayload["client_id"])
	}
	hashesVal, ok := userPayload["attachment_hashes"].([]any)
	if !ok || len(hashesVal) != 1 || hashesVal[0] != blobHash {
		t.Fatalf("user_message payload_json attachment_hashes = %#v, want [%s]", userPayload["attachment_hashes"], blobHash)
	}

	// 4. Wait deterministically for mid-turn pause, then GET /api/v1/sessions/{id} and verify active_turn snapshot!
	select {
	case <-midReady:
	case <-wsCtx.Done():
		t.Fatalf("timed out waiting for mid-turn pause")
	}

	st, raw = env.doJSON(http.MethodGet, "/api/v1/sessions/"+sess.ID, nil)
	if st != http.StatusOK {
		t.Fatalf("GET session mid-turn status=%d body=%s", st, string(raw))
	}
	var getResp struct {
		Session    sessionView    `json:"session"`
		ActiveTurn *acp.TurnTrace `json:"active_turn"`
	}
	if err := json.Unmarshal(raw, &getResp); err != nil {
		t.Fatalf("decode GET session mid-turn: %v", err)
	}
	if getResp.ActiveTurn == nil {
		t.Fatalf("expected non-nil active_turn mid-turn, body=%s", string(raw))
	}
	if getResp.ActiveTurn.TurnSeq != 1 || getResp.ActiveTurn.Phase != "streaming" || getResp.ActiveTurn.UpdateSeq < 5 {
		t.Fatalf("unexpected active_turn header: %+v", getResp.ActiveTurn)
	}
	if getResp.ActiveTurn.Reasoning != "Checking repository files...Synthesizing summary..." || getResp.ActiveTurn.Text != "First " {
		t.Fatalf("unexpected active_turn content: reasoning=%q text=%q", getResp.ActiveTurn.Reasoning, getResp.ActiveTurn.Text)
	}
	if len(getResp.ActiveTurn.ToolCalls) != 1 || getResp.ActiveTurn.ToolCalls[0].Name != "read_file" || getResp.ActiveTurn.ToolCalls[0].Status != "completed" {
		t.Fatalf("unexpected active_turn tool_calls: %+v", getResp.ActiveTurn.ToolCalls)
	}
	if len(getResp.ActiveTurn.Steps) != 4 ||
		getResp.ActiveTurn.Steps[0].Kind != "thinking" || getResp.ActiveTurn.Steps[0].ID != "th-1" || getResp.ActiveTurn.Steps[0].Text != "Checking repository files..." ||
		getResp.ActiveTurn.Steps[1].Kind != "tool" || getResp.ActiveTurn.Steps[1].ID != "tc-read-1" ||
		getResp.ActiveTurn.Steps[2].Kind != "thinking" || getResp.ActiveTurn.Steps[2].ID != "th-2" || getResp.ActiveTurn.Steps[2].Text != "Synthesizing summary..." ||
		getResp.ActiveTurn.Steps[3].Kind != "text" || getResp.ActiveTurn.Steps[3].ID != "tx-1" || getResp.ActiveTurn.Steps[3].TextOffset != 0 || getResp.ActiveTurn.Steps[3].TextLen != len("First ") {
		t.Fatalf("unexpected active_turn.steps: %+v", getResp.ActiveTurn.Steps)
	}

	// 5. Release turn completion and await assistant_message event over WS.
	close(release)
	var assistantFrame streamEventFrame
	select {
	case assistantFrame = <-assistantPersisted:
	case <-wsCtx.Done():
		t.Fatalf("timed out waiting for assistant_message WS event")
	}

	requireEventually(t, 5*time.Second, "session idle after turn", func() bool {
		row, lerr := env.server.loadSessionRow(context.Background(), sess.ID)
		return lerr == nil && row.AttentionState == "idle"
	})

	// 6. Verify live WS stream_delta sequence arrived cleanly.
	framesMu.Lock()
	gotDeltas := append([]acp.StreamDeltaPayload(nil), deltaFrames...)
	framesMu.Unlock()
	wantKinds := []string{"turn_start", "thought_delta", "tool_upsert", "tool_upsert", "thought_delta", "text_delta", "text_delta", "usage"}
	if len(gotDeltas) != len(wantKinds) {
		t.Fatalf("got %d stream_delta frames (%+v), want %d (%v)", len(gotDeltas), gotDeltas, len(wantKinds), wantKinds)
	}
	for i, wk := range wantKinds {
		if gotDeltas[i].DeltaKind != wk {
			t.Fatalf("delta[%d].DeltaKind = %q, want %q (all=%+v)", i, gotDeltas[i].DeltaKind, wk, gotDeltas)
		}
	}
	if gotDeltas[1].Text != "Checking repository files..." || gotDeltas[1].StepID != "th-1" {
		t.Fatalf("thought_delta[0] = (text=%q, step_id=%q)", gotDeltas[1].Text, gotDeltas[1].StepID)
	}
	if gotDeltas[2].Tool == nil || gotDeltas[2].Tool.Name != "read_file" || gotDeltas[2].Tool.Status != "in_progress" {
		t.Fatalf("tool_upsert[0] = %+v", gotDeltas[2].Tool)
	}
	if gotDeltas[3].Tool == nil || gotDeltas[3].Tool.Name != "read_file" || gotDeltas[3].Tool.Status != "completed" {
		t.Fatalf("tool_upsert[1] = %+v", gotDeltas[3].Tool)
	}
	if gotDeltas[4].Text != "Synthesizing summary..." || gotDeltas[4].StepID != "th-2" {
		t.Fatalf("thought_delta[1] = (text=%q, step_id=%q)", gotDeltas[4].Text, gotDeltas[4].StepID)
	}
	if gotDeltas[7].ContextPct != 24 {
		t.Fatalf("usage delta context_pct = %d, want 24", gotDeltas[7].ContextPct)
	}

	// 7. Verify persisted assistant_message.payload_json contains TurnTrace with Text=="" and context_usage_pct updated!
	if assistantFrame.Payload == "" {
		t.Fatalf("expected non-empty payload on assistant_message WS event")
	}
	var dbTraceStr string
	if err := env.store.Reader().QueryRow(
		`SELECT COALESCE(payload_json, '') FROM events WHERE session_id = ? AND turn_seq = 1 AND kind = 'assistant_message';`,
		sess.ID,
	).Scan(&dbTraceStr); err != nil {
		t.Fatalf("query assistant_message payload_json: %v", err)
	}
	if len(dbTraceStr) == 0 || len(dbTraceStr) > maxPersistedTurnTraceBytes {
		t.Fatalf("persisted trace len = %d, want in (0, %d]", len(dbTraceStr), maxPersistedTurnTraceBytes)
	}
	var persistedTrace acp.TurnTrace
	if err := json.Unmarshal([]byte(dbTraceStr), &persistedTrace); err != nil {
		t.Fatalf("unmarshal persisted TurnTrace: %v", err)
	}
	if persistedTrace.V != 1 || persistedTrace.Phase != "done" || persistedTrace.Text != "" {
		t.Fatalf("persistedTrace header/text = %+v (Text must be empty to avoid duplicating summary_text)", persistedTrace)
	}
	if persistedTrace.Reasoning != "Checking repository files...Synthesizing summary..." || persistedTrace.ContextPct != 24 {
		t.Fatalf("persistedTrace reasoning/pct = (%q, %d)", persistedTrace.Reasoning, persistedTrace.ContextPct)
	}
	if persistedTrace.Usage == nil || persistedTrace.Usage.TotalTokens != 145 {
		t.Fatalf("persistedTrace usage = %+v, want TotalTokens=145", persistedTrace.Usage)
	}
	if len(persistedTrace.ToolCalls) != 1 || persistedTrace.ToolCalls[0].ID != "tc-read-1" || persistedTrace.ToolCalls[0].Name != "read_file" {
		t.Fatalf("persistedTrace tool_calls = %+v", persistedTrace.ToolCalls)
	}
	if len(persistedTrace.Steps) != 4 ||
		persistedTrace.Steps[0].Kind != "thinking" || persistedTrace.Steps[0].ID != "th-1" || persistedTrace.Steps[0].Text != "Checking repository files..." ||
		persistedTrace.Steps[1].Kind != "tool" || persistedTrace.Steps[1].ID != "tc-read-1" ||
		persistedTrace.Steps[2].Kind != "thinking" || persistedTrace.Steps[2].ID != "th-2" || persistedTrace.Steps[2].Text != "Synthesizing summary..." ||
		persistedTrace.Steps[3].Kind != "text" || persistedTrace.Steps[3].ID != "tx-1" || persistedTrace.Steps[3].TextOffset != 0 || persistedTrace.Steps[3].TextLen != len("First answer.") {
		t.Fatalf("persistedTrace.Steps = %+v", persistedTrace.Steps)
	}

	var ctxPct int
	if err := env.store.Reader().QueryRow(`SELECT context_usage_pct FROM sessions WHERE id = ?;`, sess.ID).Scan(&ctxPct); err != nil {
		t.Fatalf("query context_usage_pct: %v", err)
	}
	if ctxPct != 24 {
		t.Fatalf("sessions.context_usage_pct = %d, want 24", ctxPct)
	}

	// After completion, GET /api/v1/sessions/{id} must omit active_turn.
	st, raw = env.doJSON(http.MethodGet, "/api/v1/sessions/"+sess.ID, nil)
	if st != http.StatusOK {
		t.Fatalf("GET session post-turn status=%d", st)
	}
	var afterResp map[string]any
	if err := json.Unmarshal(raw, &afterResp); err != nil {
		t.Fatalf("decode post-turn GET: %v", err)
	}
	if _, hasActive := afterResp["active_turn"]; hasActive {
		t.Fatalf("expected active_turn omitted after turn completion, got %v", afterResp["active_turn"])
	}

	// 8. Also verify handleCreateSession persists client_id when initial_message is provided (fixture-free check via nil ACP).
	env.server.acp = nil
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": nil,
		"title":              "Init ClientID",
		"initial_message":    "hello init",
		"client_id":          "cid-create-1",
	})
	if st != http.StatusCreated {
		t.Fatalf("create session with initial_message status=%d body=%s", st, string(raw))
	}
	var createdInit sessionView
	if err := json.Unmarshal(raw, &createdInit); err != nil {
		t.Fatalf("decode createdInit: %v", err)
	}
	var initPayloadStr string
	if err := env.store.Reader().QueryRow(
		`SELECT COALESCE(payload_json, '') FROM events WHERE session_id = ? AND kind = 'user_message';`,
		createdInit.ID,
	).Scan(&initPayloadStr); err != nil {
		t.Fatalf("query initial user_message payload_json: %v", err)
	}
	if !strings.Contains(initPayloadStr, `"client_id":"cid-create-1"`) {
		t.Fatalf("initial user_message payload_json = %q, want client_id=cid-create-1", initPayloadStr)
	}

	wsCancel()
	<-readDone
}

func TestMarshalCappedTurnTraceEnforces64KiBLimit(t *testing.T) {
	t.Parallel()
	huge := &acp.TurnTrace{
		V:           1,
		TurnSeq:     3,
		UpdateSeq:   99,
		Phase:       "done",
		StartedAtMS: 1000,
		DurationMS:  2500,
		Reasoning:   strings.Repeat("あ", 30000), // 90 KiB multibyte UTF-8
		Text:        "should be stripped",
		ContextPct:  55,
		ToolCalls: []acp.TurnToolTrace{
			{
				ID:            "t1",
				Name:          "ace_edit",
				Kind:          "edit",
				Status:        "completed",
				InputPreview:  strings.Repeat("x", 4096),
				OutputPreview: strings.Repeat("y", 4096),
				DiffPath:      "main.go",
				DiffPatch:     strings.Repeat("z", 8192),
			},
		},
	}
	outPtr, err := marshalCappedTurnTrace(huge, maxPersistedTurnTraceBytes)
	if err != nil {
		t.Fatalf("marshalCappedTurnTrace: %v", err)
	}
	if outPtr == nil {
		t.Fatalf("expected non-nil JSON string")
	}
	if len(*outPtr) > maxPersistedTurnTraceBytes {
		t.Fatalf("marshaled trace len = %d > %d", len(*outPtr), maxPersistedTurnTraceBytes)
	}
	if !utf8.ValidString(*outPtr) {
		t.Fatalf("marshaled trace is not valid UTF-8")
	}
	var decoded acp.TurnTrace
	if err := json.Unmarshal([]byte(*outPtr), &decoded); err != nil {
		t.Fatalf("decoded trimmed trace invalid JSON: %v", err)
	}
	if decoded.Text != "" || decoded.ContextPct != 55 || decoded.TurnSeq != 3 {
		t.Fatalf("decoded trimmed trace = %+v", decoded)
	}

	// Pass 2 with interleaved Steps: preserves Steps ordering and valid UTF-8 under 64 KiB cap while mutating neither source Reasoning nor source Steps.
	step1Orig := strings.Repeat("あ", 15000) // 45 KiB UTF-8
	step2Orig := strings.Repeat("漢", 15000) // 45 KiB UTF-8
	interleaved := &acp.TurnTrace{
		V:           1,
		TurnSeq:     4,
		UpdateSeq:   100,
		Phase:       "done",
		StartedAtMS: 2000,
		DurationMS:  3000,
		Reasoning:   step1Orig + step2Orig,
		Text:        "strip me",
		ToolCalls: []acp.TurnToolTrace{
			{ID: "t1", Name: "ace_read", Kind: "read", Status: "completed"},
		},
		Steps: []acp.TurnStepTrace{
			{Kind: "thinking", ID: "th-1", Text: step1Orig, ThinkingMS: 120},
			{Kind: "tool", ID: "t1"},
			{Kind: "thinking", ID: "th-2", Text: step2Orig, ThinkingMS: 180},
		},
	}
	outSteps, err := marshalCappedTurnTrace(interleaved, maxPersistedTurnTraceBytes)
	if err != nil {
		t.Fatalf("marshalCappedTurnTrace interleaved: %v", err)
	}
	if len(*outSteps) > maxPersistedTurnTraceBytes || !utf8.ValidString(*outSteps) {
		t.Fatalf("interleaved trace len=%d validUTF8=%v", len(*outSteps), utf8.ValidString(*outSteps))
	}
	// Verify deep copy did not mutate source Steps.
	if interleaved.Steps[0].Text != step1Orig || interleaved.Steps[2].Text != step2Orig {
		t.Fatalf("marshalCappedTurnTrace mutated caller Steps")
	}
	var decSteps acp.TurnTrace
	if err := json.Unmarshal([]byte(*outSteps), &decSteps); err != nil {
		t.Fatalf("unmarshal interleaved trace: %v", err)
	}
	if len(decSteps.Steps) != 3 || decSteps.Steps[0].ID != "th-1" || decSteps.Steps[1].ID != "t1" || decSteps.Steps[2].ID != "th-2" {
		t.Fatalf("interleaved steps structure lost: %+v", decSteps.Steps)
	}
	if decSteps.Steps[0].Text == "" || decSteps.Steps[2].Text == "" {
		t.Fatalf("expected non-empty trimmed thinking steps: %+v", decSteps.Steps)
	}

	// Pass 3: when trailing ToolCalls are trimmed, pruned tool IDs are dropped from Steps too.
	manyTools := make([]acp.TurnToolTrace, 120)
	manySteps := make([]acp.TurnStepTrace, 0, 121)
	manySteps = append(manySteps, acp.TurnStepTrace{Kind: "thinking", ID: "th-1", Text: "plan"})
	for i := range manyTools {
		id := fmt.Sprintf("tool-%03d", i)
		manyTools[i] = acp.TurnToolTrace{
			ID:     id,
			Name:   "ace_read",
			Title:  "Read file " + strings.Repeat("a", 40) + id,
			Kind:   "read",
			Status: "completed",
		}
		manySteps = append(manySteps, acp.TurnStepTrace{Kind: "tool", ID: id})
	}
	trimmedToolsTrace := &acp.TurnTrace{
		V:         1,
		TurnSeq:   5,
		Phase:     "done",
		ToolCalls: manyTools,
		Steps:     manySteps,
	}
	outMany, err := marshalCappedTurnTrace(trimmedToolsTrace, 2048)
	if err != nil {
		t.Fatalf("marshalCappedTurnTrace Pass 3: %v", err)
	}
	if len(*outMany) > 2048 {
		t.Fatalf("Pass 3 trace len=%d > 2048", len(*outMany))
	}
	var decMany acp.TurnTrace
	if err := json.Unmarshal([]byte(*outMany), &decMany); err != nil {
		t.Fatalf("unmarshal Pass 3 trace: %v", err)
	}
	keptToolIDs := make(map[string]bool, len(decMany.ToolCalls))
	for _, tc := range decMany.ToolCalls {
		keptToolIDs[tc.ID] = true
	}
	for _, st := range decMany.Steps {
		if st.Kind == "tool" && !keptToolIDs[st.ID] {
			t.Fatalf("Pass 3 left dangling tool step %q not in ToolCalls (kept=%d)", st.ID, len(decMany.ToolCalls))
		}
	}
}

func TestMarshalCappedTurnTracePreservesSteerSteps(t *testing.T) {
	t.Parallel()
	// 1. Pass 2 (thought trimming) preserves Kind=="steer" text untouched.
	pass2Trace := &acp.TurnTrace{
		V:         1,
		TurnSeq:   1,
		UpdateSeq: 4,
		Phase:     "done",
		Reasoning: strings.Repeat("thinking-prose-", 600),
		Steps: []acp.TurnStepTrace{
			{Kind: "thinking", Text: strings.Repeat("step-think-", 400)},
			{Kind: "steer", Text: "Use pure-Go sqlite driver only."},
		},
	}
	out2, err := marshalCappedTurnTrace(pass2Trace, 2048)
	if err != nil {
		t.Fatalf("marshalCappedTurnTrace Pass 2 steer: %v", err)
	}
	if len(*out2) > 2048 {
		t.Fatalf("Pass 2 steer len=%d > 2048", len(*out2))
	}
	var dec2 acp.TurnTrace
	if err := json.Unmarshal([]byte(*out2), &dec2); err != nil {
		t.Fatalf("unmarshal Pass 2 steer: %v", err)
	}
	foundSteer := false
	for _, st := range dec2.Steps {
		if st.Kind == "steer" && st.Text == "Use pure-Go sqlite driver only." {
			foundSteer = true
		}
	}
	if !foundSteer {
		t.Fatalf("Pass 2 dropped or truncated steer step: %+v", dec2.Steps)
	}

	// 2. Pass 3 (tool pruning) keeps steer steps while dropping pruned tool steps.
	tools3 := make([]acp.TurnToolTrace, 0, 50)
	steps3 := []acp.TurnStepTrace{{Kind: "steer", Text: "Keep steer marker across tool prune."}}
	for i := 0; i < 50; i++ {
		id := fmt.Sprintf("tc-prune-%02d", i)
		tools3 = append(tools3, acp.TurnToolTrace{
			ID:     id,
			Name:   "read_file",
			Title:  fmt.Sprintf("Read file %02d", i),
			Status: "completed",
		})
		steps3 = append(steps3, acp.TurnStepTrace{Kind: "tool", ID: id})
	}
	out3, err := marshalCappedTurnTrace(&acp.TurnTrace{
		V:         1,
		TurnSeq:   2,
		UpdateSeq: 10,
		Phase:     "done",
		ToolCalls: tools3,
		Steps:     steps3,
	}, 1024)
	if err != nil {
		t.Fatalf("marshalCappedTurnTrace Pass 3 steer: %v", err)
	}
	if len(*out3) > 1024 {
		t.Fatalf("Pass 3 steer len=%d > 1024", len(*out3))
	}
	var dec3 acp.TurnTrace
	if err := json.Unmarshal([]byte(*out3), &dec3); err != nil {
		t.Fatalf("unmarshal Pass 3 steer: %v", err)
	}
	foundSteer = false
	for _, st := range dec3.Steps {
		if st.Kind == "steer" && st.Text == "Keep steer marker across tool prune." {
			foundSteer = true
		}
	}
	if !foundSteer {
		t.Fatalf("Pass 3 dropped steer step: %+v", dec3.Steps)
	}

	// 3. Final minimal fallback: hundreds of empty thinking steps force Pass 3 to exhaust ToolCalls
	// and fall into minimal fallback, which MUST still preserve steer steps when <= maxBytes.
	fallbackSteps := make([]acp.TurnStepTrace, 0, 120)
	for i := 0; i < 100; i++ {
		fallbackSteps = append(fallbackSteps, acp.TurnStepTrace{Kind: "thinking", Text: ""})
	}
	fallbackSteps = append(fallbackSteps,
		acp.TurnStepTrace{Kind: "steer", Text: "First steer survives minimal fallback."},
		acp.TurnStepTrace{Kind: "steer", Text: "Second steer survives minimal fallback."},
	)
	outMin, err := marshalCappedTurnTrace(&acp.TurnTrace{
		V:         1,
		TurnSeq:   3,
		UpdateSeq: 20,
		Phase:     "done",
		ToolCalls: []acp.TurnToolTrace{{ID: "tc-only", Name: "bash", Title: "Run", Status: "completed"}},
		Steps:     fallbackSteps,
	}, 512)
	if err != nil {
		t.Fatalf("marshalCappedTurnTrace minimal fallback steer: %v", err)
	}
	if len(*outMin) > 512 {
		t.Fatalf("minimal fallback steer len=%d > 512", len(*outMin))
	}
	var decMin acp.TurnTrace
	if err := json.Unmarshal([]byte(*outMin), &decMin); err != nil {
		t.Fatalf("unmarshal minimal fallback steer: %v", err)
	}
	if len(decMin.Steps) != 2 ||
		decMin.Steps[0].Kind != "steer" || decMin.Steps[0].Text != "First steer survives minimal fallback." ||
		decMin.Steps[1].Kind != "steer" || decMin.Steps[1].Text != "Second steer survives minimal fallback." {
		t.Fatalf("minimal fallback steps = %+v, want both steer markers preserved", decMin.Steps)
	}

	// 4. When even steer steps exceed maxBytes, minimal fallback drops them so cap is respected.
	outTiny, err := marshalCappedTurnTrace(&acp.TurnTrace{
		V:       1,
		TurnSeq: 4,
		Phase:   "done",
		Steps: []acp.TurnStepTrace{
			{Kind: "steer", Text: strings.Repeat("huge-steer-", 100)},
		},
	}, 200)
	if err != nil {
		t.Fatalf("marshalCappedTurnTrace oversized steer fallback: %v", err)
	}
	if len(*outTiny) > 200 {
		t.Fatalf("oversized steer fallback len=%d > 200", len(*outTiny))
	}
	var decTiny acp.TurnTrace
	if err := json.Unmarshal([]byte(*outTiny), &decTiny); err != nil {
		t.Fatalf("unmarshal oversized steer fallback: %v", err)
	}
	if len(decTiny.Steps) != 0 {
		t.Fatalf("expected oversized steer steps dropped to respect cap, got %+v", decTiny.Steps)
	}
}

func TestMarshalCappedTurnTraceMinimalFallbackPreservesSteerAndTextSteps(t *testing.T) {
	t.Parallel()
	// 1. Minimal fallback keeps both kind=="steer" and kind=="text" steps in chronological order
	// while dropping bulky thinking and tool steps when Passes 1-3 exceed maxBytes.
	bulkySteps := make([]acp.TurnStepTrace, 0, 90)
	bulkyTools := make([]acp.TurnToolTrace, 0, 20)
	for i := 0; i < 60; i++ {
		bulkySteps = append(bulkySteps, acp.TurnStepTrace{
			Kind: "thinking",
			ID:   fmt.Sprintf("th-%d", i+1),
			Text: strings.Repeat("reasoning-chunk-", 12),
		})
	}
	bulkySteps = append(bulkySteps, acp.TurnStepTrace{
		Kind:       "text",
		ID:         "tx-1",
		TextOffset: 0,
		TextLen:    12,
	})
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("tc-%02d", i+1)
		bulkyTools = append(bulkyTools, acp.TurnToolTrace{
			ID:            id,
			Name:          "read_file",
			Title:         "Read " + id,
			Kind:          "read",
			Status:        "completed",
			InputPreview:  strings.Repeat("i", 128),
			OutputPreview: strings.Repeat("o", 128),
		})
		bulkySteps = append(bulkySteps, acp.TurnStepTrace{Kind: "tool", ID: id})
	}
	bulkySteps = append(bulkySteps,
		acp.TurnStepTrace{
			Kind:       "steer",
			ID:         "st-1",
			Text:       "Use pure Go.",
			TextOffset: 12,
		},
		acp.TurnStepTrace{
			Kind:       "text",
			ID:         "tx-2",
			TextOffset: 12,
			TextLen:    18,
		},
	)

	out, err := marshalCappedTurnTrace(&acp.TurnTrace{
		V:          1,
		TurnSeq:    7,
		UpdateSeq:  42,
		Phase:      "done",
		ContextPct: 33,
		Reasoning:  strings.Repeat("thought-", 200),
		ToolCalls:  bulkyTools,
		Steps:      bulkySteps,
	}, 512)
	if err != nil {
		t.Fatalf("marshalCappedTurnTrace minimal fallback steer+text: %v", err)
	}
	if out == nil || len(*out) > 512 {
		t.Fatalf("minimal fallback len=%d, want <= 512", len(*out))
	}
	var dec acp.TurnTrace
	if err := json.Unmarshal([]byte(*out), &dec); err != nil {
		t.Fatalf("unmarshal minimal fallback: %v", err)
	}
	if len(dec.ToolCalls) != 0 || dec.Reasoning != "" {
		t.Fatalf("minimal fallback must drop ToolCalls and Reasoning, got tools=%d reasoning=%q", len(dec.ToolCalls), dec.Reasoning)
	}
	if len(dec.Steps) != 3 ||
		dec.Steps[0] != (acp.TurnStepTrace{Kind: "text", ID: "tx-1", TextOffset: 0, TextLen: 12}) ||
		dec.Steps[1] != (acp.TurnStepTrace{Kind: "steer", ID: "st-1", Text: "Use pure Go.", TextOffset: 12}) ||
		dec.Steps[2] != (acp.TurnStepTrace{Kind: "text", ID: "tx-2", TextOffset: 12, TextLen: 18}) {
		t.Fatalf("minimal fallback steps = %+v, want [tx-1, st-1, tx-2]", dec.Steps)
	}

	// 2. Adjacent text steps before a steer are coalesced in minimal fallback so they fit within maxBytes;
	// if coalesced steer+text steps still exceed maxBytes, minimal fallback falls back to steer-only.
	manyTextSteps := make([]acp.TurnStepTrace, 0, 50)
	for i := 0; i < 40; i++ {
		manyTextSteps = append(manyTextSteps, acp.TurnStepTrace{
			Kind:       "text",
			ID:         fmt.Sprintf("tx-%02d", i+1),
			TextOffset: i * 5,
			TextLen:    5,
		})
	}
	manyTextSteps = append(manyTextSteps, acp.TurnStepTrace{
		Kind:       "steer",
		ID:         "st-keep",
		Text:       "Steer survives text overflow.",
		TextOffset: 200,
	})
	outCoalesced, err := marshalCappedTurnTrace(&acp.TurnTrace{
		V:         1,
		TurnSeq:   8,
		UpdateSeq: 50,
		Phase:     "done",
		Steps:     manyTextSteps,
	}, 260)
	if err != nil {
		t.Fatalf("marshalCappedTurnTrace coalesced steer+text fallback: %v", err)
	}
	if outCoalesced == nil || len(*outCoalesced) > 260 {
		t.Fatalf("coalesced steer+text fallback len=%d, want <= 260", len(*outCoalesced))
	}
	var decCoalesced acp.TurnTrace
	if err := json.Unmarshal([]byte(*outCoalesced), &decCoalesced); err != nil {
		t.Fatalf("unmarshal coalesced steer+text fallback: %v", err)
	}
	if len(decCoalesced.Steps) != 2 ||
		decCoalesced.Steps[0] != (acp.TurnStepTrace{Kind: "text", ID: "tx-01", TextOffset: 0, TextLen: 200}) ||
		decCoalesced.Steps[1] != (acp.TurnStepTrace{Kind: "steer", ID: "st-keep", Text: "Steer survives text overflow.", TextOffset: 200}) {
		t.Fatalf("coalesced steer+text fallback steps = %+v, want [tx-01(0,200), st-keep]", decCoalesced.Steps)
	}

	outSteerOnly, err := marshalCappedTurnTrace(&acp.TurnTrace{
		V:         1,
		TurnSeq:   8,
		UpdateSeq: 50,
		Phase:     "done",
		Steps:     manyTextSteps,
	}, 195)
	if err != nil {
		t.Fatalf("marshalCappedTurnTrace steer-only fallback: %v", err)
	}
	if outSteerOnly == nil || len(*outSteerOnly) > 195 {
		t.Fatalf("steer-only fallback len=%d, want <= 195", len(*outSteerOnly))
	}
	var decSteerOnly acp.TurnTrace
	if err := json.Unmarshal([]byte(*outSteerOnly), &decSteerOnly); err != nil {
		t.Fatalf("unmarshal steer-only fallback: %v", err)
	}
	if len(decSteerOnly.Steps) != 1 ||
		decSteerOnly.Steps[0] != (acp.TurnStepTrace{Kind: "steer", ID: "st-keep", Text: "Steer survives text overflow.", TextOffset: 200}) {
		t.Fatalf("steer-only fallback steps = %+v, want [st-keep]", decSteerOnly.Steps)
	}
}

func TestMarshalCappedTurnTraceCoalescesTextAndOmitsMinimalStepsWithoutSteers(t *testing.T) {
	t.Parallel()
	// 1. Direct unit check: contiguous adjacent text steps merge; non-contiguous or separated do not.
	gotDirect := coalesceAdjacentTextSteps([]acp.TurnStepTrace{
		{Kind: "text", ID: "tx-1", TextOffset: 0, TextLen: 5},
		{Kind: "text", ID: "tx-2", TextOffset: 5, TextLen: 7},
		{Kind: "text", ID: "tx-3", TextOffset: 15, TextLen: 4}, // gap at 12..15: must not merge
		{Kind: "steer", ID: "st-1", Text: "Pivot", TextOffset: 19},
		{Kind: "text", ID: "tx-4", TextOffset: 19, TextLen: 3},
		{Kind: "text", ID: "tx-5", TextOffset: 22, TextLen: 8},
	})
	wantDirect := []acp.TurnStepTrace{
		{Kind: "text", ID: "tx-1", TextOffset: 0, TextLen: 12},
		{Kind: "text", ID: "tx-3", TextOffset: 15, TextLen: 4},
		{Kind: "steer", ID: "st-1", Text: "Pivot", TextOffset: 19},
		{Kind: "text", ID: "tx-4", TextOffset: 19, TextLen: 11},
	}
	if len(gotDirect) != len(wantDirect) {
		t.Fatalf("coalesceAdjacentTextSteps len = %d, want %d (got=%+v)", len(gotDirect), len(wantDirect), gotDirect)
	}
	for i := range wantDirect {
		if gotDirect[i] != wantDirect[i] {
			t.Fatalf("coalesceAdjacentTextSteps[%d] = %+v, want %+v", i, gotDirect[i], wantDirect[i])
		}
	}

	// 2. Pass 3 tool pruning coalesces text steps that become adjacent when trailing tools are dropped.
	tools := []acp.TurnToolTrace{
		{ID: "tc-00", Name: "read_file", Title: "Read " + strings.Repeat("a", 80), Kind: "read", Status: "completed"},
		{ID: "tc-01", Name: "read_file", Title: "Read " + strings.Repeat("b", 80), Kind: "read", Status: "completed"},
		{ID: "tc-02", Name: "read_file", Title: "Read " + strings.Repeat("c", 80), Kind: "read", Status: "completed"},
		{ID: "tc-03", Name: "read_file", Title: "Read " + strings.Repeat("d", 80), Kind: "read", Status: "completed"},
	}
	steps := []acp.TurnStepTrace{
		{Kind: "text", ID: "tx-1", TextOffset: 0, TextLen: 10},
		{Kind: "tool", ID: "tc-00"},
		{Kind: "text", ID: "tx-2", TextOffset: 10, TextLen: 12},
		{Kind: "tool", ID: "tc-01"},
		{Kind: "text", ID: "tx-3", TextOffset: 22, TextLen: 8},
		{Kind: "tool", ID: "tc-02"},
		{Kind: "text", ID: "tx-4", TextOffset: 30, TextLen: 15},
		{Kind: "tool", ID: "tc-03"},
		{Kind: "text", ID: "tx-5", TextOffset: 45, TextLen: 5},
	}
	tracePass3 := &acp.TurnTrace{
		V:         1,
		TurnSeq:   9,
		UpdateSeq: 12,
		Phase:     "done",
		ToolCalls: tools,
		Steps:     steps,
	}
	fullBytes, err := json.Marshal(tracePass3)
	if err != nil {
		t.Fatalf("marshal full tracePass3: %v", err)
	}
	halfTrace := &acp.TurnTrace{
		V:         1,
		TurnSeq:   9,
		UpdateSeq: 12,
		Phase:     "done",
		ToolCalls: tools[:2],
		Steps: []acp.TurnStepTrace{
			{Kind: "text", ID: "tx-1", TextOffset: 0, TextLen: 10},
			{Kind: "tool", ID: "tc-00"},
			{Kind: "text", ID: "tx-2", TextOffset: 10, TextLen: 12},
			{Kind: "tool", ID: "tc-01"},
			{Kind: "text", ID: "tx-3", TextOffset: 22, TextLen: 28},
		},
	}
	halfBytes, err := json.Marshal(halfTrace)
	if err != nil {
		t.Fatalf("marshal half tracePass3: %v", err)
	}
	if len(halfBytes) >= len(fullBytes) {
		t.Fatalf("expected halfBytes (%d) < fullBytes (%d)", len(halfBytes), len(fullBytes))
	}
	capBytes := len(halfBytes) + 16
	if capBytes >= len(fullBytes) {
		capBytes = len(halfBytes)
	}
	outPass3, err := marshalCappedTurnTrace(tracePass3, capBytes)
	if err != nil {
		t.Fatalf("marshalCappedTurnTrace Pass 3 coalesce: %v", err)
	}
	if outPass3 == nil || len(*outPass3) > capBytes {
		t.Fatalf("Pass 3 coalesce len=%d, want <= %d", len(*outPass3), capBytes)
	}
	var decPass3 acp.TurnTrace
	if err := json.Unmarshal([]byte(*outPass3), &decPass3); err != nil {
		t.Fatalf("unmarshal Pass 3 coalesce: %v", err)
	}
	if len(decPass3.ToolCalls) != 2 || decPass3.ToolCalls[0].ID != "tc-00" || decPass3.ToolCalls[1].ID != "tc-01" {
		t.Fatalf("Pass 3 ToolCalls = %+v, want [tc-00, tc-01]", decPass3.ToolCalls)
	}
	if len(decPass3.Steps) != len(halfTrace.Steps) {
		t.Fatalf("Pass 3 coalesced Steps = %+v, want %+v", decPass3.Steps, halfTrace.Steps)
	}
	for i := range halfTrace.Steps {
		if decPass3.Steps[i] != halfTrace.Steps[i] {
			t.Fatalf("Pass 3 coalesced Steps[%d] = %+v, want %+v", i, decPass3.Steps[i], halfTrace.Steps[i])
		}
	}

	// 3. Minimal fallback with 0 steer steps MUST omit Steps even when text steps would fit.
	noSteerSteps := make([]acp.TurnStepTrace, 0, 70)
	for i := 0; i < 60; i++ {
		noSteerSteps = append(noSteerSteps, acp.TurnStepTrace{
			Kind: "thinking",
			ID:   fmt.Sprintf("th-ns-%d", i+1),
			Text: strings.Repeat("thought-", 8),
		})
	}
	noSteerSteps = append(noSteerSteps,
		acp.TurnStepTrace{Kind: "text", ID: "tx-a", TextOffset: 0, TextLen: 14},
		acp.TurnStepTrace{Kind: "tool", ID: "tc-only"},
		acp.TurnStepTrace{Kind: "text", ID: "tx-b", TextOffset: 14, TextLen: 16},
	)
	outNoSteer, err := marshalCappedTurnTrace(&acp.TurnTrace{
		V:          1,
		TurnSeq:    10,
		UpdateSeq:  60,
		Phase:      "done",
		ContextPct: 44,
		Reasoning:  strings.Repeat("r", 512),
		ToolCalls:  []acp.TurnToolTrace{{ID: "tc-only", Name: "bash", Title: "Run", Status: "completed"}},
		Steps:      noSteerSteps,
	}, 512)
	if err != nil {
		t.Fatalf("marshalCappedTurnTrace minimal no-steer: %v", err)
	}
	if outNoSteer == nil || len(*outNoSteer) > 512 {
		t.Fatalf("minimal no-steer len=%d, want <= 512", len(*outNoSteer))
	}
	if strings.Contains(*outNoSteer, `"steps"`) {
		t.Fatalf("expected minimal fallback with 0 steers to omit steps JSON field, got %s", *outNoSteer)
	}
	var decNoSteer acp.TurnTrace
	if err := json.Unmarshal([]byte(*outNoSteer), &decNoSteer); err != nil {
		t.Fatalf("unmarshal minimal no-steer: %v", err)
	}
	if decNoSteer.Steps != nil || len(decNoSteer.ToolCalls) != 0 || decNoSteer.Reasoning != "" ||
		decNoSteer.TurnSeq != 10 || decNoSteer.ContextPct != 44 {
		t.Fatalf("unexpected minimal no-steer trace: %+v", decNoSteer)
	}
}

func TestStopSessionIdempotentStateDelta(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, envConfig{})
	sub := env.bus.Subscribe(32)
	defer sub.Close()

	drainBusEvents := func() {
		for {
			select {
			case <-sub.C():
			default:
				return
			}
		}
	}
	drainStateDeltaCount := func(sessionID string) int {
		count := 0
		for {
			select {
			case ev := <-sub.C():
				if ev.SessionID == sessionID && ev.Kind == "state_delta" {
					count++
				}
			default:
				return count
			}
		}
	}
	queryStopEventCount := func(sessionID string) int {
		var cnt int
		if err := env.store.Reader().QueryRow(
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Session stopped by user; prompt_queue preserved.';`,
			sessionID,
		).Scan(&cnt); err != nil {
			t.Fatalf("count stop state_delta for %s: %v", sessionID, err)
		}
		return cnt
	}

	// Case 1: Stopping a running session twice records state_delta exactly once.
	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": nil,
		"title":              "Stop Running Twice",
	})
	if st != http.StatusCreated {
		t.Fatalf("create s1 status=%d body=%s", st, string(raw))
	}
	var s1 sessionView
	if err := json.Unmarshal(raw, &s1); err != nil {
		t.Fatalf("decode s1: %v", err)
	}
	if _, err := env.store.Writer().Exec(
		`UPDATE sessions SET attention_state = 'running', execution_lease_id = 'lease-1' WHERE id = ?;`,
		s1.ID,
	); err != nil {
		t.Fatalf("mark s1 running: %v", err)
	}
	drainBusEvents()

	// First stop: running -> idle, 1 state_delta recorded and published.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+s1.ID+"/stop", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("first stop s1 status=%d body=%s", st, string(raw))
	}
	var stopResp map[string]any
	if err := json.Unmarshal(raw, &stopResp); err != nil {
		t.Fatalf("decode first stop response: %v", err)
	}
	if stopResp["stopped"] != true || stopResp["session_id"] != s1.ID {
		t.Fatalf("first stop response = %+v, want stopped=true session_id=%s", stopResp, s1.ID)
	}
	if got := queryStopEventCount(s1.ID); got != 1 {
		t.Fatalf("after first stop DB state_delta count = %d, want 1", got)
	}
	if got := drainStateDeltaCount(s1.ID); got != 1 {
		t.Fatalf("after first stop EventBus state_delta count = %d, want 1", got)
	}
	var state1 string
	var lease1 *string
	if err := env.store.Reader().QueryRow(
		`SELECT attention_state, execution_lease_id FROM sessions WHERE id = ?;`, s1.ID,
	).Scan(&state1, &lease1); err != nil {
		t.Fatalf("query s1 after first stop: %v", err)
	}
	if state1 != "idle" || lease1 != nil {
		t.Fatalf("s1 state after first stop = (%q, %v), want (idle, nil)", state1, lease1)
	}

	// Second stop: already idle -> HTTP 200, 0 additional state_delta events.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+s1.ID+"/stop", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("second stop s1 status=%d body=%s", st, string(raw))
	}
	if got := queryStopEventCount(s1.ID); got != 1 {
		t.Fatalf("after second stop DB state_delta count = %d, want 1", got)
	}
	if got := drainStateDeltaCount(s1.ID); got != 0 {
		t.Fatalf("after second stop EventBus state_delta count = %d, want 0", got)
	}

	// Case 2: Stopping an already-idle session records 0 state_delta events.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": nil,
		"title":              "Stop Already Idle",
	})
	if st != http.StatusCreated {
		t.Fatalf("create s2 status=%d body=%s", st, string(raw))
	}
	var s2 sessionView
	if err := json.Unmarshal(raw, &s2); err != nil {
		t.Fatalf("decode s2: %v", err)
	}
	drainBusEvents()

	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+s2.ID+"/stop", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("stop idle s2 status=%d body=%s", st, string(raw))
	}
	if got := queryStopEventCount(s2.ID); got != 0 {
		t.Fatalf("stop already-idle DB state_delta count = %d, want 0", got)
	}
	if got := drainStateDeltaCount(s2.ID); got != 0 {
		t.Fatalf("stop already-idle EventBus state_delta count = %d, want 0", got)
	}

	// Case 3: Stopping a waiting_exec session records 1 state_delta on first stop, 0 on second.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": nil,
		"title":              "Stop Waiting Exec",
	})
	if st != http.StatusCreated {
		t.Fatalf("create s3 status=%d body=%s", st, string(raw))
	}
	var s3 sessionView
	if err := json.Unmarshal(raw, &s3); err != nil {
		t.Fatalf("decode s3: %v", err)
	}
	if _, err := env.store.Writer().Exec(
		`UPDATE sessions SET attention_state = 'waiting_exec', execution_lease_id = 'lease-3' WHERE id = ?;`,
		s3.ID,
	); err != nil {
		t.Fatalf("mark s3 waiting_exec: %v", err)
	}
	drainBusEvents()

	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+s3.ID+"/stop", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("first stop s3 status=%d body=%s", st, string(raw))
	}
	if got := queryStopEventCount(s3.ID); got != 1 {
		t.Fatalf("waiting_exec first stop DB state_delta count = %d, want 1", got)
	}
	if got := drainStateDeltaCount(s3.ID); got != 1 {
		t.Fatalf("waiting_exec first stop EventBus state_delta count = %d, want 1", got)
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+s3.ID+"/stop", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("second stop s3 status=%d body=%s", st, string(raw))
	}
	if got := queryStopEventCount(s3.ID); got != 1 {
		t.Fatalf("waiting_exec second stop DB state_delta count = %d, want 1", got)
	}
	if got := drainStateDeltaCount(s3.ID); got != 0 {
		t.Fatalf("waiting_exec second stop EventBus state_delta count = %d, want 0", got)
	}
}

type stubWarmSyncDriver struct {
	mu       sync.Mutex
	clock    config.Clock
	lastUsed time.Time
}

func (d *stubWarmSyncDriver) PID() int { return 0 }
func (d *stubWarmSyncDriver) LastUsed() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastUsed
}
func (d *stubWarmSyncDriver) Touch() {
	d.mu.Lock()
	d.lastUsed = d.clock.Now()
	d.mu.Unlock()
}
func (d *stubWarmSyncDriver) NewSession(_ context.Context, _ acp.DriverSessionParams) (string, error) {
	return "warm-sync-acp-sess", nil
}
func (d *stubWarmSyncDriver) LoadSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *stubWarmSyncDriver) ForkSession(_ context.Context, _ acp.DriverSessionParams) (string, error) {
	return "", acp.ErrForkUnsupported
}
func (d *stubWarmSyncDriver) Prompt(_ context.Context, _ string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	return acp.SessionPromptResult{StopReason: "end_turn", Text: "done"}, nil
}
func (d *stubWarmSyncDriver) Steer(_ context.Context, _, _ string) (bool, error) { return false, nil }
func (d *stubWarmSyncDriver) CancelSession(_ string) error                       { return nil }
func (d *stubWarmSyncDriver) Close()                                             {}

func attachStubWarmACP(t *testing.T, env *testEnv) *acp.WorkerManager {
	t.Helper()
	mgr := acp.NewWorkerManager(
		acp.WithStore(env.store),
		acp.WithBlobStore(env.blobStore),
		acp.WithEventBus(env.bus),
		acp.WithClock(env.clock),
		acp.WithDriverFactory(acp.DefaultDriverKind, func(_ context.Context, _ acp.SessionConfig, limits acp.DriverLimits) (acp.EngineDriver, error) {
			return &stubWarmSyncDriver{clock: limits.Clock, lastUsed: limits.Clock.Now()}, nil
		}),
	)
	t.Cleanup(func() {
		mgr.Shutdown(context.Background())
	})
	env.acpMgr = mgr
	env.server.acp = mgr
	env.server.fixtureMode = false
	if st, raw := env.doJSON(http.MethodPatch, "/api/v1/settings", map[string]any{"auto_title_interval": 0}); st != http.StatusOK {
		t.Fatalf("disable auto_title_interval status=%d body=%s", st, string(raw))
	}
	return mgr
}

func spawnWarmIdleSession(t *testing.T, env *testEnv, title string) sessionView {
	t.Helper()
	sub := env.bus.Subscribe(64)
	defer sub.Close()

	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": nil,
		"title":              title,
		"initial_message":    "warm up",
	})
	if st != http.StatusCreated {
		t.Fatalf("create session %q status=%d body=%s", title, st, string(raw))
	}
	var sess sessionView
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatalf("decode session %q: %v", title, err)
	}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case ev, ok := <-sub.C():
			if !ok {
				t.Fatalf("bus closed while waiting for assistant_message on %s", sess.ID)
			}
			if ev.SessionID == sess.ID && ev.Kind == "assistant_message" {
				return sess
			}
		case <-deadline.C:
			t.Fatalf("timed out waiting for assistant_message on %s", sess.ID)
		}
	}
}

func collectBusEvents(sub *notify.Subscription) []notify.Event {
	var out []notify.Event
	for {
		select {
		case ev, ok := <-sub.C():
			if !ok {
				return out
			}
			out = append(out, ev)
		default:
			return out
		}
	}
}

func decodeSessionUpdatedReason(t *testing.T, payload string) string {
	t.Helper()
	var body struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(payload), &body); err != nil {
		t.Fatalf("unmarshal session_updated payload %q: %v", payload, err)
	}
	return body.Reason
}

func TestActiveSessionsSettingsUpdatedIncludesWarmWorkersOverBusAndWS(t *testing.T) {
	t.Parallel()
	subReady := make(chan struct{}, 1)
	env := newTestEnv(t, envConfig{
		onStreamSubscribed: func() {
			select {
			case subReady <- struct{}{}:
			default:
			}
		},
	})
	mgr := attachStubWarmACP(t, env)

	spawnWarmIdleSession(t, env, "Warm 1")
	spawnWarmIdleSession(t, env, "Warm 2")
	if got := mgr.ActiveWarmWorkers(); got != 2 {
		t.Fatalf("ActiveWarmWorkers = %d, want 2", got)
	}

	busSub := env.bus.Subscribe(32)
	defer busSub.Close()

	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/api/v1/stream?after_seq=0"
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wsCancel()
	conn, resp, err := websocket.Dial(wsCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	if resp != nil && resp.Body != nil {
		if cerr := resp.Body.Close(); cerr != nil {
			t.Fatalf("close ws upgrade body: %v", cerr)
		}
	}
	defer func() {
		if cerr := conn.CloseNow(); cerr != nil {
			t.Logf("ws close: %v", cerr)
		}
	}()
	select {
	case <-subReady:
	case <-wsCtx.Done():
		t.Fatalf("timed out waiting for WS subscription ready")
	}

	wsSettingsCh := make(chan streamEventFrame, 4)
	wsReadDone := make(chan struct{})
	go func() {
		defer close(wsReadDone)
		for {
			_, data, rerr := conn.Read(wsCtx)
			if rerr != nil {
				return
			}
			var fr streamEventFrame
			if jerr := json.Unmarshal(data, &fr); jerr != nil {
				return
			}
			if fr.Kind == "settings_updated" {
				wsSettingsCh <- fr
			}
		}
	}()

	type settingsUpdatedPayload struct {
		MaxWarmWorkers *int `json:"max_warm_workers"`
		WarmWorkers    *int `json:"warm_workers"`
	}
	assertPayload := func(source, rawPayload string, wantMax, wantWarm int) {
		t.Helper()
		var p settingsUpdatedPayload
		if err := json.Unmarshal([]byte(rawPayload), &p); err != nil {
			t.Fatalf("%s unmarshal settings_updated payload %q: %v", source, rawPayload, err)
		}
		if p.MaxWarmWorkers == nil || p.WarmWorkers == nil {
			t.Fatalf("%s settings_updated missing fields: %s", source, rawPayload)
		}
		if *p.MaxWarmWorkers != wantMax || *p.WarmWorkers != wantWarm {
			t.Fatalf("%s settings_updated = (max_warm_workers=%d, warm_workers=%d), want (%d, %d)",
				source, *p.MaxWarmWorkers, *p.WarmWorkers, wantMax, wantWarm)
		}
	}

	for _, tc := range []struct {
		patchMax int
		wantWarm int
	}{
		{patchMax: 4, wantWarm: 2},
		{patchMax: 1, wantWarm: 1},
	} {
		st, raw := env.doJSON(http.MethodPatch, "/api/v1/settings", map[string]any{
			"max_warm_workers": tc.patchMax,
		})
		if st != http.StatusOK {
			t.Fatalf("PATCH /api/v1/settings (%d) status=%d body=%s", tc.patchMax, st, string(raw))
		}
		if got := mgr.ActiveWarmWorkers(); got != tc.wantWarm {
			t.Fatalf("ActiveWarmWorkers after max_warm_workers=%d = %d, want %d", tc.patchMax, got, tc.wantWarm)
		}
		var gotBus []notify.Event
		for _, ev := range collectBusEvents(busSub) {
			if ev.Kind == "settings_updated" {
				gotBus = append(gotBus, ev)
			}
		}
		if len(gotBus) != 1 || gotBus[0].Seq != 0 {
			t.Fatalf("expected 1 ephemeral settings_updated on bus for max=%d, got %+v", tc.patchMax, gotBus)
		}
		assertPayload(fmt.Sprintf("EventBus(max=%d)", tc.patchMax), gotBus[0].Payload, tc.patchMax, tc.wantWarm)

		select {
		case fr := <-wsSettingsCh:
			if fr.Type != "event" || fr.Seq != 0 || fr.Kind != "settings_updated" {
				t.Fatalf("unexpected WS settings_updated frame: %+v", fr)
			}
			assertPayload(fmt.Sprintf("WS(max=%d)", tc.patchMax), fr.Payload, tc.patchMax, tc.wantWarm)
		case <-wsCtx.Done():
			t.Fatalf("timed out waiting for WS settings_updated (max=%d)", tc.patchMax)
		}
	}

	wsCancel()
	<-wsReadDone
}

func TestActiveSessionsMutationsEmitSessionUpdated(t *testing.T) {
	t.Parallel()
	t.Run("patch_attention_state_emits_session_updated", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		sub := env.bus.Subscribe(32)
		defer sub.Close()

		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
			"primary_project_id": nil,
			"title":              "Archive Sync Test",
		})
		if st != http.StatusCreated {
			t.Fatalf("create session status=%d body=%s", st, string(raw))
		}
		var sess sessionView
		if err := json.Unmarshal(raw, &sess); err != nil {
			t.Fatalf("decode session: %v", err)
		}
		for _, ev := range collectBusEvents(sub) {
			if ev.Kind == "session_updated" {
				t.Fatalf("unexpected pre-action session_updated: %+v", ev)
			}
		}

		// Title-only PATCH emits session_updated with reason="title".
		st, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sess.ID, map[string]any{
			"title": "Renamed Only",
		})
		if st != http.StatusOK {
			t.Fatalf("PATCH title status=%d body=%s", st, string(raw))
		}
		var titleUpdated []notify.Event
		for _, ev := range collectBusEvents(sub) {
			if ev.Kind == "session_updated" {
				titleUpdated = append(titleUpdated, ev)
			}
		}
		if len(titleUpdated) != 1 {
			t.Fatalf("expected 1 session_updated on title-only PATCH, got %+v", titleUpdated)
		}
		if titleUpdated[0].Seq != 0 || titleUpdated[0].SessionID != sess.ID || titleUpdated[0].Layer != 1 || decodeSessionUpdatedReason(t, titleUpdated[0].Payload) != "title" {
			t.Fatalf("unexpected title session_updated event: %+v", titleUpdated[0])
		}

		// attention_state PATCH emits session_updated with reason="attention_state".
		st, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sess.ID, map[string]any{
			"attention_state": "archived",
		})
		if st != http.StatusOK {
			t.Fatalf("PATCH attention_state=archived status=%d body=%s", st, string(raw))
		}
		var matched []notify.Event
		for _, ev := range collectBusEvents(sub) {
			if ev.Kind == "session_updated" {
				matched = append(matched, ev)
			}
		}
		if len(matched) != 1 {
			t.Fatalf("expected 1 session_updated after PATCH attention_state, got %+v", matched)
		}
		ev := matched[0]
		if ev.Seq != 0 || ev.SessionID != sess.ID || ev.Layer != 1 || decodeSessionUpdatedReason(t, ev.Payload) != "attention_state" {
			t.Fatalf("unexpected session_updated event: %+v", ev)
		}
	})

	t.Run("delete_session_emits_session_updated", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		sub := env.bus.Subscribe(32)
		defer sub.Close()

		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
			"primary_project_id": nil,
			"title":              "Delete Sync Test",
		})
		if st != http.StatusCreated {
			t.Fatalf("create session status=%d body=%s", st, string(raw))
		}
		var sess sessionView
		if err := json.Unmarshal(raw, &sess); err != nil {
			t.Fatalf("decode session: %v", err)
		}
		for _, ev := range collectBusEvents(sub) {
			if ev.Kind == "session_updated" {
				t.Fatalf("unexpected pre-action session_updated: %+v", ev)
			}
		}

		st, raw = env.doJSON(http.MethodDelete, "/api/v1/sessions/"+sess.ID, nil)
		if st != http.StatusOK {
			t.Fatalf("DELETE session status=%d body=%s", st, string(raw))
		}
		var matched []notify.Event
		for _, ev := range collectBusEvents(sub) {
			if ev.Kind == "session_updated" {
				matched = append(matched, ev)
			}
		}
		if len(matched) != 1 {
			t.Fatalf("expected 1 session_updated after DELETE session, got %+v", matched)
		}
		ev := matched[0]
		if ev.Seq != 0 || ev.SessionID != sess.ID || ev.Layer != 1 || decodeSessionUpdatedReason(t, ev.Payload) != "deleted" {
			t.Fatalf("unexpected delete session_updated event: %+v", ev)
		}
	})

	t.Run("stop_already_idle_session_emits_session_updated", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		sub := env.bus.Subscribe(32)
		defer sub.Close()

		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
			"primary_project_id": nil,
			"title":              "Idle Stop Sync Test",
		})
		if st != http.StatusCreated {
			t.Fatalf("create session status=%d body=%s", st, string(raw))
		}
		var sess sessionView
		if err := json.Unmarshal(raw, &sess); err != nil {
			t.Fatalf("decode session: %v", err)
		}
		for _, ev := range collectBusEvents(sub) {
			if ev.Kind == "session_updated" {
				t.Fatalf("unexpected pre-action session_updated: %+v", ev)
			}
		}

		st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/stop", map[string]any{})
		if st != http.StatusOK {
			t.Fatalf("POST /stop on idle session status=%d body=%s", st, string(raw))
		}
		var matched []notify.Event
		for _, ev := range collectBusEvents(sub) {
			if ev.Kind == "state_delta" {
				t.Fatalf("unexpected state_delta on idle stop: %+v", ev)
			}
			if ev.Kind == "session_updated" {
				matched = append(matched, ev)
			}
		}
		if len(matched) != 1 {
			t.Fatalf("expected 1 session_updated after idle stop, got %+v", matched)
		}
		ev := matched[0]
		if ev.Seq != 0 || ev.SessionID != sess.ID || ev.Layer != 1 || decodeSessionUpdatedReason(t, ev.Payload) != "stopped" {
			t.Fatalf("unexpected idle stop session_updated event: %+v", ev)
		}
	})

	t.Run("stop_all_with_warm_workers_and_zero_running_db_sessions_emits_session_updated", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		mgr := attachStubWarmACP(t, env)

		spawnWarmIdleSession(t, env, "Warm Idle For StopAll")
		if got := mgr.ActiveWarmWorkers(); got != 1 {
			t.Fatalf("ActiveWarmWorkers before stop-all = %d, want 1", got)
		}
		var runningInDB int
		if err := env.store.Reader().QueryRow(
			`SELECT COUNT(*) FROM sessions WHERE attention_state IN ('running', 'waiting_exec');`,
		).Scan(&runningInDB); err != nil {
			t.Fatalf("query running sessions: %v", err)
		}
		if runningInDB != 0 {
			t.Fatalf("running sessions in DB before stop-all = %d, want 0", runningInDB)
		}

		st, raw := env.doJSON(http.MethodPost, "/api/v1/workers/stop-all", map[string]any{
			"arm": true,
		})
		if st != http.StatusAccepted {
			t.Fatalf("arm stop-all status=%d body=%s", st, string(raw))
		}
		var armResp struct {
			ConfirmToken  string `json:"confirm_token"`
			ActiveWorkers int    `json:"active_workers"`
		}
		if err := json.Unmarshal(raw, &armResp); err != nil {
			t.Fatalf("decode arm response: %v", err)
		}
		if armResp.ConfirmToken == "" || armResp.ActiveWorkers != 1 {
			t.Fatalf("unexpected arm response: %+v", armResp)
		}

		sub := env.bus.Subscribe(32)
		defer sub.Close()

		st, raw = env.doJSON(http.MethodPost, "/api/v1/workers/stop-all", map[string]any{
			"confirm_token": armResp.ConfirmToken,
		})
		if st != http.StatusOK {
			t.Fatalf("confirm stop-all status=%d body=%s", st, string(raw))
		}
		var confirmResp struct {
			Stopped        bool `json:"stopped"`
			StoppedWorkers int  `json:"stopped_workers"`
		}
		if err := json.Unmarshal(raw, &confirmResp); err != nil {
			t.Fatalf("decode confirm response: %v", err)
		}
		if !confirmResp.Stopped || confirmResp.StoppedWorkers != 1 {
			t.Fatalf("unexpected confirm response: %+v", confirmResp)
		}
		if got := mgr.ActiveWarmWorkers(); got != 0 {
			t.Fatalf("ActiveWarmWorkers after stop-all = %d, want 0", got)
		}

		var matched []notify.Event
		for _, ev := range collectBusEvents(sub) {
			if ev.Kind == "session_updated" {
				matched = append(matched, ev)
			}
		}
		if len(matched) != 1 {
			t.Fatalf("expected 1 session_updated after warm-only stop-all, got %+v", matched)
		}
		ev := matched[0]
		if ev.Seq != 0 || ev.SessionID != "" || ev.Layer != 1 || decodeSessionUpdatedReason(t, ev.Payload) != "stop_all" {
			t.Fatalf("unexpected stop_all session_updated event: %+v", ev)
		}
	})

	t.Run("stop_all_raced_idle_session_emits_session_updated", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})

		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
			"primary_project_id": nil,
			"title":              "Raced Idle For StopAll",
		})
		if st != http.StatusCreated {
			t.Fatalf("create session status=%d body=%s", st, string(raw))
		}
		var sess sessionView
		if err := json.Unmarshal(raw, &sess); err != nil {
			t.Fatalf("decode session: %v", err)
		}
		if _, err := env.store.Writer().Exec(
			`UPDATE sessions SET attention_state = 'running', turn_count = 1 WHERE id = ?;`,
			sess.ID,
		); err != nil {
			t.Fatalf("mark session running: %v", err)
		}

		// Deterministically race the session to idle during stopSessionResources, before resetStoppedTarget runs.
		var hookMu sync.Mutex
		hookCalls := 0
		env.server.backend = &raceToIdleBackend{
			onStopSession: func(ctx context.Context, sid string) error {
				if sid != sess.ID {
					return nil
				}
				hookMu.Lock()
				hookCalls++
				hookMu.Unlock()
				_, err := env.store.Writer().ExecContext(ctx,
					`UPDATE sessions SET attention_state = 'idle' WHERE id = ?;`,
					sid,
				)
				return err
			},
		}

		st, raw = env.doJSON(http.MethodPost, "/api/v1/workers/stop-all", map[string]any{
			"arm": true,
		})
		if st != http.StatusAccepted {
			t.Fatalf("arm stop-all status=%d body=%s", st, string(raw))
		}
		var armResp struct {
			ConfirmToken  string `json:"confirm_token"`
			ActiveWorkers int    `json:"active_workers"`
		}
		if err := json.Unmarshal(raw, &armResp); err != nil {
			t.Fatalf("decode arm response: %v", err)
		}
		if armResp.ConfirmToken == "" || armResp.ActiveWorkers != 1 {
			t.Fatalf("unexpected arm response: %+v", armResp)
		}

		sub := env.bus.Subscribe(32)
		defer sub.Close()

		st, raw = env.doJSON(http.MethodPost, "/api/v1/workers/stop-all", map[string]any{
			"confirm_token": armResp.ConfirmToken,
		})
		if st != http.StatusOK {
			t.Fatalf("confirm stop-all status=%d body=%s", st, string(raw))
		}
		var confirmResp struct {
			Stopped        bool `json:"stopped"`
			StoppedWorkers int  `json:"stopped_workers"`
		}
		if err := json.Unmarshal(raw, &confirmResp); err != nil {
			t.Fatalf("decode confirm response: %v", err)
		}
		if !confirmResp.Stopped || confirmResp.StoppedWorkers != 1 {
			t.Fatalf("unexpected confirm response: %+v", confirmResp)
		}
		hookMu.Lock()
		gotHookCalls := hookCalls
		hookMu.Unlock()
		if gotHookCalls != 1 {
			t.Fatalf("StopSession hook calls = %d, want 1", gotHookCalls)
		}

		var stateDeltaCount int
		if err := env.store.Reader().QueryRow(
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Session stopped by Stop All; prompt_queue preserved.';`,
			sess.ID,
		).Scan(&stateDeltaCount); err != nil {
			t.Fatalf("count state_delta events: %v", err)
		}
		if stateDeltaCount != 0 {
			t.Fatalf("stop-all state_delta count for raced idle session = %d, want 0", stateDeltaCount)
		}

		var matched []notify.Event
		for _, ev := range collectBusEvents(sub) {
			if ev.Kind == "state_delta" {
				t.Fatalf("unexpected state_delta on raced idle stop-all: %+v", ev)
			}
			if ev.Kind == "session_updated" {
				matched = append(matched, ev)
			}
		}
		if len(matched) != 1 {
			t.Fatalf("expected 1 session_updated after raced idle stop-all, got %+v", matched)
		}
		ev := matched[0]
		if ev.Seq != 0 || ev.SessionID != "" || ev.Layer != 1 || decodeSessionUpdatedReason(t, ev.Payload) != "stop_all" {
			t.Fatalf("unexpected raced stop_all session_updated event: %+v", ev)
		}
	})

	t.Run("dispatch_turn_prespawn_error_emits_error_event_and_fallback", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		attachStubWarmACP(t, env)

		// 1. Primary path: unknown engine fails pre-spawn, marks session errored, and records+publishes seq>0 error event.
		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
			"primary_project_id": nil,
			"title":              "PreSpawn Error Primary",
		})
		if st != http.StatusCreated {
			t.Fatalf("create sess1 status=%d body=%s", st, string(raw))
		}
		var sess1 sessionView
		if err := json.Unmarshal(raw, &sess1); err != nil {
			t.Fatalf("decode sess1: %v", err)
		}
		if _, err := env.store.Writer().Exec(
			`UPDATE sessions SET engine_id = 'missing-engine' WHERE id = ?;`,
			sess1.ID,
		); err != nil {
			t.Fatalf("corrupt sess1 engine_id: %v", err)
		}

		sub1 := env.bus.Subscribe(32)
		defer sub1.Close()

		st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess1.ID+"/messages", map[string]any{
			"content":  "trigger pre-spawn error",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("POST /messages sess1 status=%d body=%s", st, string(raw))
		}

		var state1, summary1 string
		if err := env.store.Reader().QueryRow(
			`SELECT attention_state, COALESCE(attention_summary, '') FROM sessions WHERE id = ?;`,
			sess1.ID,
		).Scan(&state1, &summary1); err != nil {
			t.Fatalf("query sess1 state: %v", err)
		}
		if state1 != "errored" || !strings.Contains(summary1, `unknown engine "missing-engine"`) {
			t.Fatalf("sess1 state=(%q, %q), want errored with unknown engine summary", state1, summary1)
		}

		var dbSeq int64
		var dbTurn int
		var dbSummary string
		if err := env.store.Reader().QueryRow(
			`SELECT seq, turn_seq, summary_text FROM events WHERE session_id = ? AND kind = 'error';`,
			sess1.ID,
		).Scan(&dbSeq, &dbTurn, &dbSummary); err != nil {
			t.Fatalf("query sess1 error event: %v", err)
		}
		if dbSeq <= 0 || dbTurn != 1 || !strings.Contains(dbSummary, `unknown engine "missing-engine"`) {
			t.Fatalf("sess1 DB error event = (seq=%d, turn=%d, summary=%q)", dbSeq, dbTurn, dbSummary)
		}

		var errEvents []notify.Event
		for _, ev := range collectBusEvents(sub1) {
			if ev.SessionID == sess1.ID && ev.Kind == "session_updated" {
				// Interactive turn transitions emit session_updated (turn_running on dispatch,
				// turn_errored when the error UPDATE affected the row); the "errored" fallback
				// must still NOT fire because the error event persisted.
				switch decodeSessionUpdatedReason(t, ev.Payload) {
				case "turn_running", "turn_errored":
				default:
					t.Fatalf("unexpected fallback session_updated when error event persisted: %+v", ev)
				}
			}
			if ev.SessionID == sess1.ID && ev.Kind == "error" {
				errEvents = append(errEvents, ev)
			}
		}
		if len(errEvents) != 1 {
			t.Fatalf("expected 1 error event on EventBus for sess1, got %+v", errEvents)
		}
		if errEvents[0].Seq != dbSeq || errEvents[0].TurnSeq != 1 || errEvents[0].Layer != 1 || errEvents[0].Summary != dbSummary {
			t.Fatalf("unexpected EventBus error event for sess1: %+v (want seq=%d summary=%q)", errEvents[0], dbSeq, dbSummary)
		}

		// 2. Fallback path: when DB insert of the error event fails, emit session_updated with reason="errored".
		st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
			"primary_project_id": nil,
			"title":              "PreSpawn Error Fallback",
		})
		if st != http.StatusCreated {
			t.Fatalf("create sess2 status=%d body=%s", st, string(raw))
		}
		var sess2 sessionView
		if err := json.Unmarshal(raw, &sess2); err != nil {
			t.Fatalf("decode sess2: %v", err)
		}
		if _, err := env.store.Writer().Exec(
			`UPDATE sessions SET engine_id = 'missing-engine-2' WHERE id = ?;`,
			sess2.ID,
		); err != nil {
			t.Fatalf("corrupt sess2 engine_id: %v", err)
		}
		if _, err := env.store.Writer().Exec(`
			CREATE TRIGGER fail_error_event_insert
			BEFORE INSERT ON events
			WHEN NEW.kind = 'error'
			BEGIN
				SELECT RAISE(ABORT, 'simulated error event insert failure');
			END;
		`); err != nil {
			t.Fatalf("create fail_error_event_insert trigger: %v", err)
		}

		sub2 := env.bus.Subscribe(32)
		defer sub2.Close()

		st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess2.ID+"/messages", map[string]any{
			"content":  "trigger pre-spawn error fallback",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("POST /messages sess2 status=%d body=%s", st, string(raw))
		}

		var state2, summary2 string
		if err := env.store.Reader().QueryRow(
			`SELECT attention_state, COALESCE(attention_summary, '') FROM sessions WHERE id = ?;`,
			sess2.ID,
		).Scan(&state2, &summary2); err != nil {
			t.Fatalf("query sess2 state: %v", err)
		}
		if state2 != "errored" || !strings.Contains(summary2, `unknown engine "missing-engine-2"`) {
			t.Fatalf("sess2 state=(%q, %q), want errored with unknown engine summary", state2, summary2)
		}

		var dbErrCount2 int
		if err := env.store.Reader().QueryRow(
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'error';`,
			sess2.ID,
		).Scan(&dbErrCount2); err != nil {
			t.Fatalf("count sess2 error events: %v", err)
		}
		if dbErrCount2 != 0 {
			t.Fatalf("sess2 DB error event count = %d, want 0", dbErrCount2)
		}

		var updatedEvents []notify.Event
		for _, ev := range collectBusEvents(sub2) {
			if ev.SessionID == sess2.ID && ev.Kind == "error" {
				t.Fatalf("unexpected error event when insert failed: %+v", ev)
			}
			if ev.SessionID == sess2.ID && ev.Kind == "session_updated" {
				// Turn-transition notifications (turn_running / turn_errored) are expected;
				// the "errored" fallback below must appear exactly once.
				if decodeSessionUpdatedReason(t, ev.Payload) == "errored" {
					updatedEvents = append(updatedEvents, ev)
				}
			}
		}
		if len(updatedEvents) != 1 {
			t.Fatalf("expected 1 fallback session_updated for sess2, got %+v", updatedEvents)
		}
		ev2 := updatedEvents[0]
		if ev2.Seq != 0 || ev2.SessionID != sess2.ID || ev2.Layer != 1 || decodeSessionUpdatedReason(t, ev2.Payload) != "errored" {
			t.Fatalf("unexpected fallback session_updated for sess2: %+v", ev2)
		}
	})
}

type raceToIdleBackend struct {
	onStopSession func(ctx context.Context, sessionID string) error
}

func (b *raceToIdleBackend) SubmitOrRun(_ context.Context, _ gate.ExecRequest) (gate.ExecOutcome, error) {
	return gate.ExecOutcome{}, nil
}

func (b *raceToIdleBackend) StopSession(ctx context.Context, sessionID string) error {
	if b.onStopSession != nil {
		return b.onStopSession(ctx, sessionID)
	}
	return nil
}

// stubPromptGateDriver parks an ACP turn inside Prompt until the test releases the gate, so a
// regression test can inspect a quiescent in-flight turn (attention_state='running' with exactly
// one committed user_message event) without any time.Sleep polling.
type stubPromptGateDriver struct {
	mu       sync.Mutex
	clock    config.Clock
	lastUsed time.Time
	entered  chan<- struct{}
	release  <-chan struct{}
}

func (d *stubPromptGateDriver) PID() int { return 0 }
func (d *stubPromptGateDriver) LastUsed() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastUsed
}
func (d *stubPromptGateDriver) Touch() {
	d.mu.Lock()
	d.lastUsed = d.clock.Now()
	d.mu.Unlock()
}
func (d *stubPromptGateDriver) NewSession(_ context.Context, _ acp.DriverSessionParams) (string, error) {
	return "gated-acp-sess", nil
}
func (d *stubPromptGateDriver) LoadSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *stubPromptGateDriver) ForkSession(_ context.Context, _ acp.DriverSessionParams) (string, error) {
	return "", acp.ErrForkUnsupported
}
func (d *stubPromptGateDriver) Prompt(ctx context.Context, _ string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	select {
	case d.entered <- struct{}{}:
	default:
	}
	select {
	case <-d.release:
		return acp.SessionPromptResult{StopReason: "end_turn", Text: "gated answer"}, nil
	case <-ctx.Done():
		return acp.SessionPromptResult{}, ctx.Err()
	}
}
func (d *stubPromptGateDriver) Steer(_ context.Context, _, _ string) (bool, error) { return false, nil }
func (d *stubPromptGateDriver) CancelSession(_ string) error                       { return nil }
func (d *stubPromptGateDriver) Close()                                             {}

// attachStubGateACP installs a non-fixture ACP manager whose Prompt parks until release() is
// called; entered receives one token as soon as a Prompt actually starts.
func attachStubGateACP(t *testing.T, env *testEnv) (entered <-chan struct{}, release func()) {
	t.Helper()
	enteredCh := make(chan struct{}, 4)
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	mgr := acp.NewWorkerManager(
		acp.WithStore(env.store),
		acp.WithBlobStore(env.blobStore),
		acp.WithEventBus(env.bus),
		acp.WithClock(env.clock),
		acp.WithDriverFactory(acp.DefaultDriverKind, func(_ context.Context, _ acp.SessionConfig, limits acp.DriverLimits) (acp.EngineDriver, error) {
			return &stubPromptGateDriver{
				clock:    limits.Clock,
				lastUsed: limits.Clock.Now(),
				entered:  enteredCh,
				release:  releaseCh,
			}, nil
		}),
	)
	t.Cleanup(func() {
		// Always unblock the parked turn before shutting the manager down.
		releaseFn()
		mgr.Shutdown(context.Background())
	})
	env.acpMgr = mgr
	env.server.acp = mgr
	env.server.fixtureMode = false
	if st, raw := env.doJSON(http.MethodPatch, "/api/v1/settings", map[string]any{"auto_title_interval": 0}); st != http.StatusOK {
		t.Fatalf("disable auto_title_interval status=%d body=%s", st, string(raw))
	}
	return enteredCh, releaseFn
}

// sessionUpdatedReason decodes the reason field of a session_updated payload without touching
// *testing.T so callers can decide how to report malformed payloads.
func sessionUpdatedReason(payload string) (string, error) {
	var body struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(payload), &body); err != nil {
		return "", fmt.Errorf("unmarshal session_updated payload %q: %w", payload, err)
	}
	return body.Reason, nil
}

// sessionUpdatedReasonsFor returns the ordered session_updated reasons emitted for sessionID.
func sessionUpdatedReasonsFor(t *testing.T, events []notify.Event, sessionID string) []string {
	t.Helper()
	reasons := []string{}
	for _, ev := range events {
		if ev.Kind != "session_updated" || ev.SessionID != sessionID {
			continue
		}
		reason, err := sessionUpdatedReason(ev.Payload)
		if err != nil {
			t.Fatalf("event %+v: %v", ev, err)
		}
		reasons = append(reasons, reason)
	}
	return reasons
}

// awaitSessionUpdatedReason consumes sub until sessionID emits session_updated with reason==want
// and returns every session_updated reason observed for that session up to and including it.
func awaitSessionUpdatedReason(t *testing.T, sub *notify.Subscription, sessionID, want string, timeout time.Duration) []string {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	reasons := []string{}
	for {
		select {
		case ev, ok := <-sub.C():
			if !ok {
				t.Fatalf("bus subscription closed while awaiting session_updated reason=%q on %s", want, sessionID)
			}
			if ev.Kind != "session_updated" || ev.SessionID != sessionID {
				continue
			}
			reason, err := sessionUpdatedReason(ev.Payload)
			if err != nil {
				t.Fatalf("event %+v: %v", ev, err)
			}
			reasons = append(reasons, reason)
			if reason == want {
				return reasons
			}
		case <-deadline.C:
			t.Fatalf("timed out awaiting session_updated reason=%q on %s (saw %v)", want, sessionID, reasons)
		}
	}
}

func assertSessionUpdatedReasonsEqual(t *testing.T, label string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: session_updated reasons = %v, want %v", label, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: session_updated reasons = %v, want %v", label, got, want)
		}
	}
}

// createIdleSessionViaHTTP creates a session without initial_message and asserts it stays idle.
func createIdleSessionViaHTTP(t *testing.T, env *testEnv, title string) sessionView {
	t.Helper()
	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": nil,
		"title":              title,
	})
	if st != http.StatusCreated {
		t.Fatalf("create session %q status=%d body=%s", title, st, string(raw))
	}
	var sess sessionView
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatalf("decode session %q: %v", title, err)
	}
	if sess.AttentionState != "idle" {
		t.Fatalf("session %q created without initial_message has attention_state=%q, want idle", title, sess.AttentionState)
	}
	return sess
}

func countSessionEventsOfKind(t *testing.T, env *testEnv, sessionID, kind string) int {
	t.Helper()
	var n int
	if err := env.store.Reader().QueryRow(
		`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = ?;`, sessionID, kind,
	).Scan(&n); err != nil {
		t.Fatalf("count %s events for %s: %v", kind, sessionID, err)
	}
	return n
}

func sessionAttentionState(t *testing.T, env *testEnv, sessionID string) string {
	t.Helper()
	var state string
	if err := env.store.Reader().QueryRow(
		`SELECT attention_state FROM sessions WHERE id = ?;`, sessionID,
	).Scan(&state); err != nil {
		t.Fatalf("query attention_state for %s: %v", sessionID, err)
	}
	return state
}

// TestActiveSessionsCreateWithInitialMessageEmitsTurnRunning pins the session_updated contract of
// POST /api/v1/sessions: only a create that both carries initial_message and genuinely enters the
// running state announces turn_running, and an idle create stays completely silent.
func TestActiveSessionsCreateWithInitialMessageEmitsTurnRunning(t *testing.T) {
	t.Parallel()
	t.Run("non_fixture_initial_message_emits_turn_running", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		attachStubWarmACP(t, env)
		sub := env.bus.Subscribe(64)
		defer sub.Close()

		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
			"primary_project_id": nil,
			"title":              "Create With Initial Message",
			"initial_message":    "kick off the first turn",
		})
		if st != http.StatusCreated {
			t.Fatalf("POST /api/v1/sessions status=%d body=%s", st, string(raw))
		}
		var sess sessionView
		if err := json.Unmarshal(raw, &sess); err != nil {
			t.Fatalf("decode created session: %v", err)
		}
		if sess.AttentionState != "running" {
			t.Fatalf("created session attention_state = %q, want running", sess.AttentionState)
		}

		reasons := awaitSessionUpdatedReason(t, sub, sess.ID, "turn_idle", 15*time.Second)
		assertSessionUpdatedReasonsEqual(t, "create with initial_message", reasons, []string{"turn_running", "turn_idle"})

		env.server.bgWG.Wait()
		if extra := sessionUpdatedReasonsFor(t, collectBusEvents(sub), sess.ID); len(extra) != 0 {
			t.Fatalf("unexpected trailing session_updated after the first turn: %v", extra)
		}
		if got := sessionAttentionState(t, env, sess.ID); got != "idle" {
			t.Fatalf("attention_state after the first turn = %q, want idle", got)
		}
		if n := countSessionEventsOfKind(t, env, sess.ID, "error"); n != 0 {
			t.Fatalf("error events recorded for a clean first turn = %d, want 0", n)
		}
		if n := countSessionEventsOfKind(t, env, sess.ID, "user_message"); n != 1 {
			t.Fatalf("user_message events recorded for the first turn = %d, want 1", n)
		}
	})

	t.Run("fixture_mode_initial_message_stays_silent", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		sub := env.bus.Subscribe(64)
		defer sub.Close()

		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
			"primary_project_id": nil,
			"title":              "Fixture Initial Message Silent",
			"initial_message":    "fixture mode turn",
		})
		if st != http.StatusCreated {
			t.Fatalf("POST /api/v1/sessions status=%d body=%s", st, string(raw))
		}
		var sess sessionView
		if err := json.Unmarshal(raw, &sess); err != nil {
			t.Fatalf("decode created session: %v", err)
		}
		if sess.AttentionState != "idle" {
			t.Fatalf("fixture-mode session with initial_message attention_state = %q, want idle", sess.AttentionState)
		}
		if reasons := sessionUpdatedReasonsFor(t, collectBusEvents(sub), sess.ID); len(reasons) != 0 {
			t.Fatalf("fixture-mode create emitted session_updated %v, want none", reasons)
		}
	})

	t.Run("idle_create_without_initial_message_emits_zero", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			stubACP bool
		}{
			{name: "fixture", stubACP: false},
			{name: "non_fixture_stub_acp", stubACP: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				env := newTestEnv(t, envConfig{})
				if tc.stubACP {
					attachStubWarmACP(t, env)
				}
				sub := env.bus.Subscribe(64)
				defer sub.Close()

				sess := createIdleSessionViaHTTP(t, env, "Idle Create Silent")
				var sessionUpdated []notify.Event
				for _, ev := range collectBusEvents(sub) {
					if ev.Kind == "session_updated" {
						sessionUpdated = append(sessionUpdated, ev)
					}
				}
				if len(sessionUpdated) != 0 {
					t.Fatalf("idle create emitted session_updated %+v, want 0", sessionUpdated)
				}
				if got := sessionAttentionState(t, env, sess.ID); got != "idle" {
					t.Fatalf("idle create attention_state = %q, want idle", got)
				}
				if n := countSessionEventsOfKind(t, env, sess.ID, "error"); n != 0 {
					t.Fatalf("idle create recorded %d error events, want 0", n)
				}
			})
		}
	})
}

// TestActiveSessionsMessageTurnLifecycleEmitsSessionUpdated pins the turn-lifecycle
// session_updated contract: dispatching a turn (directly or via tryDrainPromptQueue) announces
// turn_running and a normal completion announces turn_idle exactly once.
func TestActiveSessionsMessageTurnLifecycleEmitsSessionUpdated(t *testing.T) {
	t.Parallel()
	t.Run("send_emits_turn_running_then_turn_idle", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		attachStubWarmACP(t, env)
		sess := createIdleSessionViaHTTP(t, env, "Send Turn Lifecycle")
		sub := env.bus.Subscribe(64)
		defer sub.Close()

		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "run one interactive turn",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("POST /messages status=%d body=%s", st, string(raw))
		}

		reasons := awaitSessionUpdatedReason(t, sub, sess.ID, "turn_idle", 15*time.Second)
		assertSessionUpdatedReasonsEqual(t, "send turn lifecycle", reasons, []string{"turn_running", "turn_idle"})

		env.server.bgWG.Wait()
		if extra := sessionUpdatedReasonsFor(t, collectBusEvents(sub), sess.ID); len(extra) != 0 {
			t.Fatalf("unexpected trailing session_updated after the turn: %v", extra)
		}
		if got := sessionAttentionState(t, env, sess.ID); got != "idle" {
			t.Fatalf("attention_state after the turn = %q, want idle", got)
		}
		if n := countSessionEventsOfKind(t, env, sess.ID, "error"); n != 0 {
			t.Fatalf("error events recorded for a clean turn = %d, want 0", n)
		}
		if n := countSessionEventsOfKind(t, env, sess.ID, "user_message"); n != 1 {
			t.Fatalf("user_message events recorded = %d, want 1", n)
		}
		if n := countSessionEventsOfKind(t, env, sess.ID, "assistant_message"); n != 1 {
			t.Fatalf("assistant_message events recorded = %d, want 1", n)
		}
	})

	t.Run("queue_drain_emits_turn_running", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		attachStubWarmACP(t, env)
		sess := createIdleSessionViaHTTP(t, env, "Queue Drain Turn Running")
		sub := env.bus.Subscribe(64)
		defer sub.Close()

		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "queued prompt drained by tryDrainPromptQueue",
			"delivery": "queue",
		})
		if st != http.StatusAccepted {
			t.Fatalf("POST /messages delivery=queue status=%d body=%s", st, string(raw))
		}

		reasons := awaitSessionUpdatedReason(t, sub, sess.ID, "turn_idle", 15*time.Second)
		assertSessionUpdatedReasonsEqual(t, "queue drain", reasons, []string{"turn_running", "turn_idle"})

		env.server.bgWG.Wait()
		if extra := sessionUpdatedReasonsFor(t, collectBusEvents(sub), sess.ID); len(extra) != 0 {
			t.Fatalf("unexpected trailing session_updated after the drained turn: %v", extra)
		}
		// The drained queue item was consumed, so no prompt_queue side effect remains.
		var pending int
		if err := env.store.Reader().QueryRow(
			`SELECT COUNT(*) FROM prompt_queue WHERE session_id = ?;`, sess.ID,
		).Scan(&pending); err != nil {
			t.Fatalf("count prompt_queue rows: %v", err)
		}
		if pending != 0 {
			t.Fatalf("prompt_queue rows left after drain = %d, want 0", pending)
		}
		if got := sessionAttentionState(t, env, sess.ID); got != "idle" {
			t.Fatalf("attention_state after the drained turn = %q, want idle", got)
		}
		if n := countSessionEventsOfKind(t, env, sess.ID, "error"); n != 0 {
			t.Fatalf("error events recorded for a drained turn = %d, want 0", n)
		}
	})
}

// TestActiveSessionsHandoffReplyAndWaitingExecClearedEmitSessionUpdated pins the remaining
// attention_state transition notifications: a handoff -> running handoff-reply announces
// turn_running, onWaitingExecCleared announces waiting_exec_cleared, and a clear that must be
// skipped for an active dispatch produces zero side effects (S9).
func TestActiveSessionsHandoffReplyAndWaitingExecClearedEmitSessionUpdated(t *testing.T) {
	t.Parallel()
	t.Run("handoff_reply_transition_emits_turn_running", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		attachStubWarmACP(t, env)
		sess := createIdleSessionViaHTTP(t, env, "Handoff Reply Turn Running")
		seedHandoffTestCard(t, env, sess.ID, "card-anti-slop-handoff", "testprobe ok")
		if _, err := env.store.Writer().Exec(
			`UPDATE sessions SET attention_state = 'handoff', attention_summary = 'waiting on operator' WHERE id = ?;`,
			sess.ID,
		); err != nil {
			t.Fatalf("set handoff state: %v", err)
		}
		sub := env.bus.Subscribe(64)
		defer sub.Close()

		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/handoff-reply", map[string]any{
			"card_id":   "card-anti-slop-handoff",
			"free_text": "operator supplied the missing detail",
		})
		if st != http.StatusOK {
			t.Fatalf("handoff-reply status=%d body=%s", st, string(raw))
		}
		var resp struct {
			Dispatched bool   `json:"dispatched"`
			Delivery   string `json:"delivery"`
			TurnSeq    int    `json:"turn_seq"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("decode handoff-reply response: %v", err)
		}
		if !resp.Dispatched || resp.Delivery != "send" || resp.TurnSeq != 1 {
			t.Fatalf("handoff-reply response = %+v, want dispatched send turn 1 (body=%s)", resp, string(raw))
		}

		reasons := awaitSessionUpdatedReason(t, sub, sess.ID, "turn_idle", 15*time.Second)
		assertSessionUpdatedReasonsEqual(t, "handoff-reply", reasons, []string{"turn_running", "turn_idle"})

		env.server.bgWG.Wait()
		if extra := sessionUpdatedReasonsFor(t, collectBusEvents(sub), sess.ID); len(extra) != 0 {
			t.Fatalf("unexpected trailing session_updated after the handoff-reply turn: %v", extra)
		}
		if got := sessionAttentionState(t, env, sess.ID); got != "idle" {
			t.Fatalf("attention_state after the handoff-reply turn = %q, want idle", got)
		}
		if n := countSessionEventsOfKind(t, env, sess.ID, "error"); n != 0 {
			t.Fatalf("error events recorded for the handoff-reply turn = %d, want 0", n)
		}
		if n := countSessionEventsOfKind(t, env, sess.ID, "handoff_reply"); n != 1 {
			t.Fatalf("handoff_reply events recorded = %d, want 1", n)
		}
	})

	t.Run("waiting_exec_cleared_emits_session_updated", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		attachStubWarmACP(t, env)
		sess := createIdleSessionViaHTTP(t, env, "Waiting Exec Cleared")
		sub := env.bus.Subscribe(64)
		defer sub.Close()

		env.server.onWaitingExecCleared(sess.ID, "lease-anti-slop-1")

		reasons := awaitSessionUpdatedReason(t, sub, sess.ID, "waiting_exec_cleared", 10*time.Second)
		assertSessionUpdatedReasonsEqual(t, "onWaitingExecCleared", reasons, []string{"waiting_exec_cleared"})

		var summaryText, payload string
		if err := env.store.Reader().QueryRow(
			`SELECT summary_text, COALESCE(payload_json, '') FROM events WHERE session_id = ? ORDER BY seq DESC LIMIT 1;`,
			sess.ID,
		).Scan(&summaryText, &payload); err != nil {
			t.Fatalf("query waiting_exec_cleared event: %v", err)
		}
		if summaryText != "Background execution completed." || !strings.Contains(payload, "lease-anti-slop-1") {
			t.Fatalf("waiting_exec_cleared event = (%q, %q), want the background completion with lease payload", summaryText, payload)
		}

		env.server.bgWG.Wait()
		if extra := sessionUpdatedReasonsFor(t, collectBusEvents(sub), sess.ID); len(extra) != 0 {
			t.Fatalf("unexpected trailing session_updated after waiting_exec_cleared: %v", extra)
		}
		if n := countSessionEventsOfKind(t, env, sess.ID, "error"); n != 0 {
			t.Fatalf("error events recorded for waiting_exec_cleared = %d, want 0", n)
		}
	})

	t.Run("waiting_exec_cleared_skipped_during_active_dispatch", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		attachStubWarmACP(t, env)
		sess := createIdleSessionViaHTTP(t, env, "Waiting Exec Cleared Skipped")
		sub := env.bus.Subscribe(64)
		defer sub.Close()

		_, dispatch := env.server.registerActiveDispatch(sess.ID)
		env.server.onWaitingExecCleared(sess.ID, "lease-anti-slop-2")
		env.server.finishActiveDispatch(sess.ID, dispatch)

		if reasons := sessionUpdatedReasonsFor(t, collectBusEvents(sub), sess.ID); len(reasons) != 0 {
			t.Fatalf("skipped onWaitingExecCleared emitted session_updated %v, want none", reasons)
		}
		var backgroundEvents int
		if err := env.store.Reader().QueryRow(
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND summary_text = 'Background execution completed.';`,
			sess.ID,
		).Scan(&backgroundEvents); err != nil {
			t.Fatalf("count background completion events: %v", err)
		}
		if backgroundEvents != 0 {
			t.Fatalf("skipped onWaitingExecCleared recorded %d background completion events, want 0", backgroundEvents)
		}
	})
}

// TestBootstrapAtomicSnapshotRunningTurnMatchesActiveNow pins the bootstrap snapshot contract:
// sessions.active_now, workers_summary.running, events_delta and latest_seq must all come from
// the same SQLite read transaction, so a live running turn is reported consistently everywhere.
func TestBootstrapAtomicSnapshotRunningTurnMatchesActiveNow(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, envConfig{})
	entered, release := attachStubGateACP(t, env)
	sess := createIdleSessionViaHTTP(t, env, "Bootstrap Atomic Snapshot")

	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"content":  "park the turn mid-flight",
		"delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("POST /messages status=%d body=%s", st, string(raw))
	}
	select {
	case <-entered:
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out waiting for the gated ACP Prompt to start")
	}

	var userSeq, maxSeq int64
	if err := env.store.Reader().QueryRow(
		`SELECT seq FROM events WHERE session_id = ? AND kind = 'user_message' ORDER BY seq DESC LIMIT 1;`, sess.ID,
	).Scan(&userSeq); err != nil {
		t.Fatalf("query user_message seq: %v", err)
	}
	if err := env.store.Reader().QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM events;`).Scan(&maxSeq); err != nil {
		t.Fatalf("query max event seq: %v", err)
	}
	if maxSeq < userSeq {
		t.Fatalf("max event seq = %d does not cover the turn's user_message seq %d", maxSeq, userSeq)
	}

	st, raw = env.doJSON(http.MethodGet, fmt.Sprintf("/api/v1/bootstrap?after_seq=%d", userSeq-1), nil)
	if st != http.StatusOK {
		t.Fatalf("GET /api/v1/bootstrap status=%d body=%s", st, string(raw))
	}
	var boot struct {
		WorkersSummary struct {
			Running int `json:"running"`
		} `json:"workers_summary"`
		Sessions struct {
			ActiveNow      []sessionView `json:"active_now"`
			NeedsAttention []sessionView `json:"needs_attention"`
			Recent         []sessionView `json:"recent"`
		} `json:"sessions"`
		EventsDelta []eventView `json:"events_delta"`
		HasMore     bool        `json:"has_more"`
		LatestSeq   int64       `json:"latest_seq"`
	}
	if err := json.Unmarshal(raw, &boot); err != nil {
		t.Fatalf("decode GET /api/v1/bootstrap: %v", err)
	}
	if boot.HasMore {
		t.Fatalf("bootstrap has_more = true for a bounded delta window: %s", string(raw))
	}
	if boot.LatestSeq != maxSeq {
		t.Fatalf("bootstrap latest_seq = %d, want the quiescent max event seq %d", boot.LatestSeq, maxSeq)
	}
	wantDelta := int(boot.LatestSeq - userSeq + 1)
	if len(boot.EventsDelta) != wantDelta {
		t.Fatalf("bootstrap events_delta has %d events (%+v), want the contiguous window %d..%d",
			len(boot.EventsDelta), boot.EventsDelta, userSeq, boot.LatestSeq)
	}
	coveredTurnEvent := false
	for i, ev := range boot.EventsDelta {
		if ev.Seq != userSeq+int64(i) {
			t.Fatalf("bootstrap events_delta[%d].seq = %d, want %d (events_delta must be contiguous)", i, ev.Seq, userSeq+int64(i))
		}
		if ev.Seq == userSeq {
			coveredTurnEvent = true
			if ev.Kind != "user_message" || ev.SessionID != sess.ID {
				t.Fatalf("bootstrap user_message event = %+v, want kind=user_message session=%s", ev, sess.ID)
			}
		}
	}
	if !coveredTurnEvent {
		t.Fatalf("bootstrap events_delta %+v does not cover the turn's user_message seq %d", boot.EventsDelta, userSeq)
	}
	if len(boot.Sessions.ActiveNow) != 1 || boot.Sessions.ActiveNow[0].ID != sess.ID || boot.Sessions.ActiveNow[0].AttentionState != "running" {
		t.Fatalf("bootstrap sessions.active_now = %+v, want the single running session %s", boot.Sessions.ActiveNow, sess.ID)
	}
	if boot.WorkersSummary.Running != len(boot.Sessions.ActiveNow) {
		t.Fatalf("bootstrap workers_summary.running = %d, want %d to match sessions.active_now",
			boot.WorkersSummary.Running, len(boot.Sessions.ActiveNow))
	}
	if len(boot.Sessions.NeedsAttention) != 0 {
		t.Fatalf("bootstrap sessions.needs_attention = %+v, want empty for a clean running turn", boot.Sessions.NeedsAttention)
	}

	release()
	env.server.bgWG.Wait()
	if got := sessionAttentionState(t, env, sess.ID); got != "idle" {
		t.Fatalf("attention_state after releasing the gated turn = %q, want idle", got)
	}
	if n := countSessionEventsOfKind(t, env, sess.ID, "error"); n != 0 {
		t.Fatalf("error events recorded for the gated turn = %d, want 0", n)
	}
}

// TestBootstrapEventsDeltaStaysConsistentUnderConcurrentWrites hammers GET /api/v1/bootstrap
// while a second writer connection appends events, asserting every response is an atomic
// snapshot: events_delta is exactly the contiguous seq window (after_seq, latest_seq].
func TestBootstrapEventsDeltaStaysConsistentUnderConcurrentWrites(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, envConfig{})
	sess := createIdleSessionViaHTTP(t, env, "Bootstrap Concurrent Snapshot")

	var afterSeq int64
	if err := env.store.Reader().QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM events;`).Scan(&afterSeq); err != nil {
		t.Fatalf("query baseline seq: %v", err)
	}

	const writes = 40
	writerDone := make(chan struct{})
	writerErr := make(chan error, 1)
	go func() {
		defer close(writerDone)
		for i := range writes {
			if _, err := env.store.Writer().Exec(
				`INSERT INTO events(session_id, turn_seq, layer, kind, summary_text, created_at) VALUES (?, 1, 1, 'state_delta', ?, ?);`,
				sess.ID, fmt.Sprintf("concurrent write %d", i), env.clock.Now().Unix(),
			); err != nil {
				select {
				case writerErr <- err:
				default:
				}
				return
			}
		}
	}()

	type bootstrapSnapshot struct {
		EventsDelta []eventView `json:"events_delta"`
		HasMore     bool        `json:"has_more"`
		LatestSeq   int64       `json:"latest_seq"`
	}
	readSnapshot := func(t *testing.T) bootstrapSnapshot {
		t.Helper()
		st, raw := env.doJSON(http.MethodGet, fmt.Sprintf("/api/v1/bootstrap?after_seq=%d", afterSeq), nil)
		if st != http.StatusOK {
			t.Fatalf("GET /api/v1/bootstrap status=%d body=%s", st, string(raw))
		}
		var snap bootstrapSnapshot
		if err := json.Unmarshal(raw, &snap); err != nil {
			t.Fatalf("decode GET /api/v1/bootstrap: %v", err)
		}
		if snap.HasMore {
			t.Fatalf("bootstrap has_more = true for at most %d events: %s", writes+1, string(raw))
		}
		if snap.LatestSeq < afterSeq {
			t.Fatalf("bootstrap latest_seq = %d, want >= after_seq %d", snap.LatestSeq, afterSeq)
		}
		wantLen := int(snap.LatestSeq - afterSeq)
		if len(snap.EventsDelta) != wantLen {
			t.Fatalf("bootstrap snapshot mismatch: after_seq=%d latest_seq=%d events_delta=%d, want %d",
				afterSeq, snap.LatestSeq, len(snap.EventsDelta), wantLen)
		}
		for i, ev := range snap.EventsDelta {
			if ev.Seq != afterSeq+int64(i)+1 {
				t.Fatalf("bootstrap events_delta not contiguous: index %d seq=%d, want %d (after_seq=%d latest_seq=%d)",
					i, ev.Seq, afterSeq+int64(i)+1, afterSeq, snap.LatestSeq)
			}
		}
		return snap
	}

	checks := 0
	for {
		readSnapshot(t)
		checks++
		select {
		case <-writerDone:
			select {
			case werr := <-writerErr:
				t.Fatalf("concurrent event writer failed: %v", werr)
			default:
			}
			final := readSnapshot(t)
			if want := afterSeq + int64(writes); final.LatestSeq != want {
				t.Fatalf("final bootstrap latest_seq = %d, want %d after %d writes", final.LatestSeq, want, writes)
			}
			return
		default:
		}
		if checks > 20000 {
			t.Fatalf("concurrent bootstrap sweep did not converge after %d snapshots", checks)
		}
	}
}
