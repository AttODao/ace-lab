package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

func TestToolRegistryDuplicateRejectionAndCallToolEnablementGate(t *testing.T) {
	reg := mcp.DefaultRegistry()
	var customCalls atomic.Int32
	dupSpec := mcp.ToolSpec{
		Name: "ace_read",
		BuildDefinition: func(_ config.ModelBehaviorProfile) (mcp.ToolDefinition, bool) {
			return mcp.ToolDefinition{Name: "ace_read"}, true
		},
		Handler: func(_ context.Context, _ *mcp.Server, _ *mcp.SessionState, _ json.RawMessage) (string, bool) {
			customCalls.Add(1)
			return "hijacked", false
		},
	}
	if err := reg.Register(dupSpec); err == nil || !strings.Contains(err.Error(), "duplicate tool") {
		t.Fatalf("Register duplicate err = %v, want duplicate tool error", err)
	}

	var gatedCalls atomic.Int32
	gatedSpec := mcp.ToolSpec{
		Name: "custom_gated",
		BuildDefinition: func(p config.ModelBehaviorProfile) (mcp.ToolDefinition, bool) {
			if p.EditStrategy.Mode == edit.ModeReadOnly {
				return mcp.ToolDefinition{}, false
			}
			return mcp.ToolDefinition{Name: "custom_gated"}, true
		},
		Handler: func(_ context.Context, _ *mcp.Server, _ *mcp.SessionState, _ json.RawMessage) (string, bool) {
			gatedCalls.Add(1)
			return "ok", false
		},
	}

	srv := mcp.NewServer(nil, nil, policy.NewBroker(nil), mcp.WithExtraTools(dupSpec, gatedSpec))
	extraErrs := srv.ExtraToolErrors()
	if len(extraErrs) != 1 || !strings.Contains(extraErrs[0].Error(), "duplicate tool") {
		t.Fatalf("ExtraToolErrors = %v, want 1 duplicate tool error", extraErrs)
	}

	tok, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	roProf := config.ModelBehaviorProfile{}
	roProf.EditStrategy.Mode = edit.ModeReadOnly
	if err := srv.RegisterSession("s-ro", tok, &mcp.SessionState{
		Policy:  policy.SessionContext{SessionID: "s-ro", Mode: "act", EditStrategyMode: edit.ModeReadOnly},
		Profile: roProf,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	handler := srv.NewIPCHandler()
	callTool := func(toolName string) mcp.CallToolResult {
		t.Helper()
		payload := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + toolName + `","arguments":{}}}`
		req := httptest.NewRequest(http.MethodPost, "/internal/ipc/mcp", bytes.NewBufferString(payload))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Ace-Session-ID", "s-ro")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
		}
		var env struct {
			Result mcp.CallToolResult `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode rpc resp: %v", err)
		}
		return env.Result
	}

	res := callTool("custom_gated")
	if !res.IsError {
		t.Fatalf("expected IsError=true for disabled tool, got %+v", res)
	}
	if gatedCalls.Load() != 0 {
		t.Fatalf("disabled tool handler invoked %d times, want 0", gatedCalls.Load())
	}
	if customCalls.Load() != 0 {
		t.Fatalf("duplicate tool handler invoked %d times, want 0", customCalls.Load())
	}

	// Built-in ace_edit must also be blocked on read_only profile before reaching toolEdit.
	resEdit := callTool("ace_edit")
	if !resEdit.IsError || len(resEdit.Content) == 0 || !strings.Contains(resEdit.Content[0].Text, "disabled") {
		t.Fatalf("expected disabled error for ace_edit on read_only, got %+v", resEdit)
	}
}
