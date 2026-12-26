package mcp_test

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

func TestProxyStdioToUnixIPCConcurrentAndHTTP400Resilience(t *testing.T) {
	sockDir := t.TempDir()
	sockPath := filepath.Join(sockDir, "ipc.sock")
	ln, err := mcp.ListenUnixIPC(sockPath)
	if err != nil {
		t.Fatalf("ListenUnixIPC: %v", err)
	}

	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/ipc/mcp", func(w http.ResponseWriter, r *http.Request) {
		var req mcp.RPCRequest
		if derr := json.NewDecoder(r.Body).Decode(&req); derr != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "slow":
			close(slowStarted)
			<-releaseSlow
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(mcp.RPCResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"done": "slow"}}); err != nil {
				return
			}
		case "fast":
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(mcp.RPCResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"done": "fast"}}); err != nil {
				return
			}
		case "fail_http":
			http.Error(w, "upstream temporary failure", http.StatusInternalServerError)
		case "after_fail":
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(mcp.RPCResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"done": "after_fail"}}); err != nil {
				return
			}
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	httpSrv := &http.Server{Handler: mux}
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		if serr := httpSrv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			t.Errorf("httpSrv.Serve: %v", serr)
		}
	}()
	t.Cleanup(func() {
		if cerr := httpSrv.Close(); cerr != nil {
			t.Errorf("httpSrv.Close: %v", cerr)
		}
		<-srvDone
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	proxyErrCh := make(chan error, 1)
	go func() {
		err := mcp.ProxyStdioToUnixIPC(context.Background(), sockPath, "sid-1", "tok-1", inR, outW)
		if cerr := outW.Close(); cerr != nil {
			t.Errorf("close outW: %v", cerr)
		}
		proxyErrCh <- err
	}()

	responses := make(chan mcp.RPCResponse, 8)
	readDone := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			var resp mcp.RPCResponse
			if jerr := json.Unmarshal(sc.Bytes(), &resp); jerr != nil {
				readDone <- jerr
				return
			}
			responses <- resp
		}
		readDone <- sc.Err()
	}()

	writeReq := func(line string) {
		t.Helper()
		if _, werr := io.WriteString(inW, line+"\n"); werr != nil {
			t.Fatalf("write input frame: %v", werr)
		}
	}

	// Send slow request #1, wait until handler is blocked, then send fast request #2.
	writeReq(`{"jsonrpc":"2.0","id":1,"method":"slow"}`)
	select {
	case <-slowStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("slow request never reached IPC handler")
	}
	writeReq(`{"jsonrpc":"2.0","id":2,"method":"fast"}`)

	// Request #2 MUST complete BEFORE slow request #1 is unblocked (zero head-of-line blocking).
	select {
	case r2 := <-responses:
		if string(r2.ID) != "2" || r2.Error != nil {
			t.Fatalf("expected fast response id=2 first, got %+v", r2)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fast request was head-of-line blocked by slow request")
	}

	// Send HTTP 500 failing request #3, then normal request #4, then unblock slow #1.
	writeReq(`{"jsonrpc":"2.0","id":3,"method":"fail_http"}`)
	writeReq(`{"jsonrpc":"2.0","id":4,"method":"after_fail"}`)
	close(releaseSlow)
	if cerr := inW.Close(); cerr != nil {
		t.Fatalf("close inW: %v", cerr)
	}

	gotByID := map[string]mcp.RPCResponse{}
	for i := 0; i < 3; i++ {
		select {
		case resp := <-responses:
			gotByID[string(resp.ID)] = resp
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for remaining responses (%d/3 received)", i)
		}
	}
	if rerr := <-readDone; rerr != nil {
		t.Fatalf("scanner err: %v", rerr)
	}
	if perr := <-proxyErrCh; perr != nil {
		t.Fatalf("ProxyStdioToUnixIPC returned error on HTTP >= 400: %v", perr)
	}
	if r3, ok := gotByID["3"]; !ok || r3.Error == nil || r3.Error.Code != -32000 {
		t.Fatalf("expected JSON-RPC -32000 error frame for id=3, got %+v", r3)
	}
	if r4, ok := gotByID["4"]; !ok || r4.Error != nil {
		t.Fatalf("expected request id=4 to succeed after HTTP 500, got %+v", r4)
	}
	if r1, ok := gotByID["1"]; !ok || r1.Error != nil {
		t.Fatalf("expected slow request id=1 to succeed, got %+v", r1)
	}
}

func TestMCPServerActivityHookStartAndPeriodicTicker(t *testing.T) {
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	broker := policy.NewBroker(&config.DaemonConfig{})
	started := make(chan struct{})
	release := make(chan struct{})

	var mu sync.Mutex
	var touched []string
	var touchCount atomic.Int64
	tickCh := make(chan int64, 16)

	srv := mcp.NewServer(nil, nil, broker,
		mcp.WithClock(fc),
		mcp.WithActivityHeartbeatInterval(5*time.Second),
		mcp.WithActivityHook(func(sessionID string) {
			mu.Lock()
			touched = append(touched, sessionID)
			mu.Unlock()
			n := touchCount.Add(1)
			tickCh <- n
		}),
		mcp.WithExtraTools(mcp.ToolSpec{
			Name: "slow_probe",
			BuildDefinition: func(_ config.ModelBehaviorProfile) (mcp.ToolDefinition, bool) {
				return mcp.ToolDefinition{Name: "slow_probe", InputSchema: map[string]any{"type": "object"}}, true
			},
			Handler: func(_ context.Context, _ *mcp.Server, _ *mcp.SessionState, _ json.RawMessage) (string, bool) {
				close(started)
				<-release
				return "ok", false
			},
		}),
	)
	if err := srv.RegisterSession("sess-hb", "tok-hb", &mcp.SessionState{
		Policy: policy.SessionContext{SessionID: "sess-hb", Mode: "act"},
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	callDone := make(chan mcp.RPCResponse, 1)
	go func() {
		callDone <- srv.HandleRPC(context.Background(), "sess-hb", mcp.RPCRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage("1"),
			Method:  "tools/call",
			Params:  json.RawMessage(`{"name":"slow_probe","arguments":{}}`),
		})
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow_probe never started")
	}
	select {
	case n := <-tickCh:
		if n != 1 {
			t.Fatalf("expected initial hook count=1, got %d", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expected activity hook fired on call start")
	}

	for want := int64(2); want <= 3; want++ {
		fc.Advance(5 * time.Second)
		select {
		case n := <-tickCh:
			if n != want {
				t.Fatalf("expected periodic tick count=%d, got %d", want, n)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for periodic activity tick %d", want)
		}
	}
	close(release)
	resp := <-callDone
	if resp.Error != nil {
		t.Fatalf("slow_probe RPC error: %+v", resp.Error)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, sid := range touched {
		if sid != "sess-hb" {
			t.Fatalf("unexpected sessionID in activity hook: %q", sid)
		}
	}
}

func TestMCPRequestHandoffSetsSessionStateAndExpiresPriorPending(t *testing.T) {
	var prof config.ModelBehaviorProfile
	prof.ToolPreset.Preset = "standard"
	prof.EditStrategy.Mode = edit.ModeFuzzy4Stage

	srv, store, _, sid, _, _ := setupMCPFixture(t, prof, false, &stubExec{})
	ctx := context.Background()

	replies := []mcp.QuickReply{
		{ID: "ok", Label: "Done", ReplyText: "Completed", Intent: "confirm", ActionMode: "send"},
		{ID: "defer", Label: "Later", ReplyText: "Deferred", Intent: "defer", ActionMode: "send"},
	}

	// 1. First ace_request_handoff transitions session attention_state -> 'handoff' with attention_summary = title.
	res1 := callMCPTool(t, srv, sid, "ace_request_handoff", map[string]any{
		"title":         "First handoff title",
		"reason":        "Need human action #1",
		"quick_replies": replies,
	})
	if res1.IsError {
		t.Fatalf("first ace_request_handoff failed: %s", res1.Content[0].Text)
	}
	var out1 struct {
		CardID string `json:"card_id"`
	}
	if err := json.Unmarshal([]byte(res1.Content[0].Text), &out1); err != nil || out1.CardID == "" {
		t.Fatalf("decode first card resp: err=%v raw=%s", err, res1.Content[0].Text)
	}

	var attnState string
	var attnSummary sql.NullString
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT attention_state, attention_summary FROM sessions WHERE id = ?;`, sid,
	).Scan(&attnState, &attnSummary); err != nil {
		t.Fatalf("query session after first handoff: %v", err)
	}
	if attnState != "handoff" || !attnSummary.Valid || attnSummary.String != "First handoff title" {
		t.Fatalf("session state after first handoff = (%q, %v), want ('handoff', 'First handoff title')", attnState, attnSummary)
	}

	// 2. Second ace_request_handoff expires prior pending card (with resolved_at set) and updates attention_summary.
	res2 := callMCPTool(t, srv, sid, "ace_request_handoff", map[string]any{
		"title":         "Second handoff title",
		"reason":        "Need human action #2",
		"quick_replies": replies,
	})
	if res2.IsError {
		t.Fatalf("second ace_request_handoff failed: %s", res2.Content[0].Text)
	}
	var out2 struct {
		CardID string `json:"card_id"`
	}
	if err := json.Unmarshal([]byte(res2.Content[0].Text), &out2); err != nil || out2.CardID == "" || out2.CardID == out1.CardID {
		t.Fatalf("decode second card resp: err=%v raw=%s", err, res2.Content[0].Text)
	}

	var c1Status, c2Status string
	var c1Resolved, c2Resolved sql.NullInt64
	if err := store.Reader().QueryRowContext(ctx, `SELECT status, resolved_at FROM handoff_cards WHERE id = ?;`, out1.CardID).Scan(&c1Status, &c1Resolved); err != nil {
		t.Fatalf("query card1: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT status, resolved_at FROM handoff_cards WHERE id = ?;`, out2.CardID).Scan(&c2Status, &c2Resolved); err != nil {
		t.Fatalf("query card2: %v", err)
	}
	if c1Status != "expired" || !c1Resolved.Valid {
		t.Fatalf("card1 after superseding = (status=%q, resolved_at=%v), want ('expired', non-null)", c1Status, c1Resolved)
	}
	if c2Status != "pending" || c2Resolved.Valid {
		t.Fatalf("card2 = (status=%q, resolved_at=%v), want ('pending', null)", c2Status, c2Resolved)
	}
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT attention_state, attention_summary FROM sessions WHERE id = ?;`, sid,
	).Scan(&attnState, &attnSummary); err != nil {
		t.Fatalf("query session after second handoff: %v", err)
	}
	if attnState != "handoff" || !attnSummary.Valid || attnSummary.String != "Second handoff title" {
		t.Fatalf("session state after second handoff = (%q, %v), want ('handoff', 'Second handoff title')", attnState, attnSummary)
	}

	// 3. Rejected ace_request_handoff must leave card2 pending and session summary untouched (0 side effects).
	badRes := callMCPTool(t, srv, sid, "ace_request_handoff", map[string]any{
		"title":         "Rejected handoff",
		"reason":        "Bad probe",
		"verify_probe":  map[string]any{"cmd": "sudo rm -rf /", "timeout_sec": 10},
		"quick_replies": replies,
	})
	if !badRes.IsError {
		t.Fatal("expected invalid ace_request_handoff to fail")
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT status FROM handoff_cards WHERE id = ?;`, out2.CardID).Scan(&c2Status); err != nil || c2Status != "pending" {
		t.Fatalf("card2 status changed after rejected handoff: %q err=%v", c2Status, err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT attention_summary FROM sessions WHERE id = ?;`, sid).Scan(&attnSummary); err != nil || !attnSummary.Valid || attnSummary.String != "Second handoff title" {
		t.Fatalf("session summary changed after rejected handoff: %v err=%v", attnSummary, err)
	}
}
