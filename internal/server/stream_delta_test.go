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
	if len(getResp.ActiveTurn.Steps) != 3 ||
		getResp.ActiveTurn.Steps[0].Kind != "thinking" || getResp.ActiveTurn.Steps[0].ID != "th-1" || getResp.ActiveTurn.Steps[0].Text != "Checking repository files..." ||
		getResp.ActiveTurn.Steps[1].Kind != "tool" || getResp.ActiveTurn.Steps[1].ID != "tc-read-1" ||
		getResp.ActiveTurn.Steps[2].Kind != "thinking" || getResp.ActiveTurn.Steps[2].ID != "th-2" || getResp.ActiveTurn.Steps[2].Text != "Synthesizing summary..." {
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
	if len(persistedTrace.Steps) != 3 ||
		persistedTrace.Steps[0].Kind != "thinking" || persistedTrace.Steps[0].ID != "th-1" || persistedTrace.Steps[0].Text != "Checking repository files..." ||
		persistedTrace.Steps[1].Kind != "tool" || persistedTrace.Steps[1].ID != "tc-read-1" ||
		persistedTrace.Steps[2].Kind != "thinking" || persistedTrace.Steps[2].ID != "th-2" || persistedTrace.Steps[2].Text != "Synthesizing summary..." {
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

func TestStopSessionIdempotentStateDelta(t *testing.T) {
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
