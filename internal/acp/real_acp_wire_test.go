package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
)

type realACPCaptureRecord struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// runRealACPWireHelperProcess emulates a real `agy acp` JSON-RPC 2.0 server over stdio
// for deterministic unit tests without requiring external binaries or sleeps.
func runRealACPWireHelperProcess() int {
	capPath := os.Getenv("ACE_REAL_ACP_CAPTURE")
	mode := os.Getenv("ACE_REAL_ACP_SCENARIO")
	counterPath := os.Getenv("ACE_REAL_ACP_COUNTER")

	var outMu sync.Mutex
	writeFrame := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		b = append(b, '\n')
		outMu.Lock()
		defer outMu.Unlock()
		_, err = os.Stdout.Write(b)
		return err
	}
	recordCall := func(method string, params json.RawMessage) error {
		if capPath == "" {
			return nil
		}
		rec := realACPCaptureRecord{Method: method, Params: params}
		b, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		b = append(b, '\n')
		f, err := os.OpenFile(capPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, werr := f.Write(b)
		cerr := f.Close()
		return errors.Join(werr, cerr)
	}
	nextPromptAttempt := func() int {
		if counterPath == "" {
			return 1
		}
		data, err := os.ReadFile(counterPath)
		n := 0
		if err == nil {
			if _, serr := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &n); serr != nil {
				n = 0
			}
		}
		n++
		if werr := os.WriteFile(counterPath, []byte(fmt.Sprintf("%d\n", n)), 0o600); werr != nil {
			return n
		}
		return n
	}

	br := bufio.NewReader(os.Stdin)
	var pendingMu sync.Mutex
	pendingClientCalls := make(map[string]chan WireMessage)
	var nextClientID int64

	callClient := func(method string, params any) (WireMessage, error) {
		pBytes, err := json.Marshal(params)
		if err != nil {
			return WireMessage{}, err
		}
		pendingMu.Lock()
		nextClientID++
		idStr := fmt.Sprintf(`"srv-%d"`, nextClientID)
		ch := make(chan WireMessage, 1)
		pendingClientCalls[idStr] = ch
		pendingMu.Unlock()

		if err := writeFrame(WireMessage{
			JSONRPC: JSONRPCVersion,
			ID:      json.RawMessage(idStr),
			Method:  method,
			Params:  pBytes,
		}); err != nil {
			return WireMessage{}, err
		}
		resp, ok := <-ch
		if !ok {
			return WireMessage{}, io.EOF
		}
		return resp, nil
	}

	replyResult := func(id json.RawMessage, result any) error {
		resBytes, err := json.Marshal(result)
		if err != nil {
			return err
		}
		return writeFrame(WireMessage{
			JSONRPC: JSONRPCVersion,
			ID:      id,
			Result:  resBytes,
		})
	}
	sendRawUpdate := func(rawParams string) error {
		return writeFrame(WireMessage{
			JSONRPC: JSONRPCVersion,
			Method:  "session/update",
			Params:  json.RawMessage(rawParams),
		})
	}

	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		line, err := br.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var msg WireMessage
			if jerr := json.Unmarshal(trimmed, &msg); jerr != nil {
				return 2
			}
			// Response to a server->client callback request.
			if msg.Method == "" && len(bytes.TrimSpace(msg.ID)) > 0 {
				key := normalizeRPCID(msg.ID)
				pendingMu.Lock()
				ch, ok := pendingClientCalls[key]
				if ok {
					delete(pendingClientCalls, key)
				}
				pendingMu.Unlock()
				if ok {
					ch <- msg
					close(ch)
				}
			} else if msg.Method != "" {
				if rerr := recordCall(msg.Method, msg.Params); rerr != nil {
					return 3
				}
				switch msg.Method {
				case "initialize":
					if rerr := replyResult(msg.ID, map[string]any{
						"protocolVersion": ProtocolVersion,
						"agentCapabilities": map[string]any{
							"promptCapabilities": map[string]any{"image": true},
						},
					}); rerr != nil {
						return 4
					}
				case "session/new":
					modes := []map[string]string{
						{"id": "default", "name": "Default"},
						{"id": "accept-edits", "name": "Accept Edits"},
						{"id": "plan", "name": "Plan"},
					}
					if mode == "no_accept_edits" {
						modes = []map[string]string{
							{"id": "default", "name": "Default"},
							{"id": "plan", "name": "Plan"},
						}
					}
					modelsPayload := map[string]any{
						"currentModelId": "default-model",
						"availableModels": []map[string]string{
							{"modelId": "default-model", "name": "Default"},
							{"modelId": "target-model-pro", "name": "Target Pro"},
						},
					}
					if mode == "model_effort_fallback" {
						modelsPayload = map[string]any{
							"currentModelId": "alpha-model-high",
							"availableModels": []map[string]string{
								{"modelId": "alpha-model-low", "name": "Alpha Low"},
								{"modelId": "alpha-model-medium", "name": "Alpha Medium"},
								{"modelId": "alpha-model-high", "name": "Alpha High"},
								{"modelId": "alpha-model-xhigh", "name": "Alpha XHigh"},
							},
						}
					}
					if rerr := replyResult(msg.ID, map[string]any{
						"sessionId": "agy-sess-1",
						"models":    modelsPayload,
						"modes": map[string]any{
							"currentModeId":  "default",
							"availableModes": modes,
						},
					}); rerr != nil {
						return 5
					}
				case "session/load":
					var lp SessionLoadParams
					if jerr := json.Unmarshal(msg.Params, &lp); jerr != nil {
						return 6
					}
					modes := []map[string]string{
						{"id": "default", "name": "Default"},
						{"id": "plan", "name": "Plan"},
					}
					if rerr := replyResult(msg.ID, map[string]any{
						"sessionId": lp.SessionID,
						"models": map[string]any{
							"currentModelId": "default-model",
							"availableModels": []map[string]string{
								{"modelId": "default-model", "name": "Default"},
								{"modelId": "target-model-pro", "name": "Target Pro"},
							},
						},
						"modes": map[string]any{
							"currentModeId":  "default",
							"availableModes": modes,
						},
					}); rerr != nil {
						return 7
					}
				case "session/set_model", "session/set_mode":
					if rerr := replyResult(msg.ID, map[string]any{}); rerr != nil {
						return 8
					}
				case "session/cancel":
					// Notification; no response.
				case "session/prompt":
					reqID := append(json.RawMessage(nil), msg.ID...)
					rawParams := append(json.RawMessage(nil), msg.Params...)
					wg.Add(1)
					go func() {
						defer wg.Done()
						var pp SessionPromptParams
						if jerr := json.Unmarshal(rawParams, &pp); jerr != nil {
							return
						}
						sid := pp.SessionID
						switch mode {
						case "stream_chunks":
							updates := []string{
								fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"Thinking about greeting..."},"messageId":"m-0"}}`, sid),
								fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"tool_call","toolCallId":"tc-42","name":"read_file","title":"Read README.md","status":"in_progress","content":[{"type":"content","content":{"type":"text","text":"ignored tool content"}}]}}`, sid),
								fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"tool_call_update","toolCallId":"tc-42","title":"Read README.md","status":"completed"}}`, sid),
								fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"こんに"},"messageId":"m-1"}}`, sid),
								fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ちは！"},"messageId":"m-1"}}`, sid),
								fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"usage_update","used":128,"size":200000}}`, sid),
							}
							for _, u := range updates {
								if uerr := sendRawUpdate(u); uerr != nil {
									return
								}
							}
							if rerr := replyResult(reqID, map[string]any{
								"stopReason": "end_turn",
								"usage": map[string]any{
									"inputTokens":       42,
									"outputTokens":      18,
									"cachedReadTokens":  10,
									"cachedWriteTokens": 5,
									"thoughtTokens":     7,
									"totalTokens":       82,
								},
							}); rerr != nil {
								return
							}
						case "empty_always":
							// Send thought + usage updates only (0 text chunks, 0 tool calls) -> MUST still trigger ErrEmptySuccess.
							if uerr := sendRawUpdate(fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"just thinking"}}}`, sid)); uerr != nil {
								return
							}
							if uerr := sendRawUpdate(fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"usage_update","used":10,"size":200000}}`, sid)); uerr != nil {
								return
							}
							if rerr := replyResult(reqID, map[string]any{
								"stopReason": "end_turn",
								"usage":      map[string]any{"inputTokens": 10, "outputTokens": 0, "totalTokens": 10},
							}); rerr != nil {
								return
							}
						case "empty_once":
							attempt := nextPromptAttempt()
							if attempt == 1 {
								if rerr := replyResult(reqID, map[string]any{
									"stopReason": "end_turn",
									"usage":      map[string]any{"inputTokens": 10, "outputTokens": 0, "totalTokens": 10},
								}); rerr != nil {
									return
								}
								return
							}
							if uerr := sendRawUpdate(fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"recovered via chunks"}}}`, sid)); uerr != nil {
								return
							}
							if rerr := replyResult(reqID, map[string]any{"stopReason": "end_turn"}); rerr != nil {
								return
							}
						case "perm_and_questions":
							permResp, perr := callClient("session/request_permission", map[string]any{
								"sessionId": sid,
								"toolCall": map[string]any{
									"toolCallId": "tc-perm-1",
									"name":       "ace_shell",
									"title":      "Run command",
									"kind":       "execute",
									"rawInput":   map[string]any{"cmd": "go test"},
								},
								"options": []map[string]string{
									{"optionId": "reject-once", "name": "Reject", "kind": "reject_once"},
									{"optionId": "allow-once", "name": "Allow Once", "kind": "allow_once"},
								},
							})
							if perr != nil || permResp.Error != nil {
								return
							}
							var pOut PermissionResponse
							if jerr := json.Unmarshal(permResp.Result, &pOut); jerr != nil {
								return
							}
							qResp, qerr := callClient("session/questions", map[string]any{
								"sessionId": sid,
								"questions": []map[string]any{
									{
										"id":       "env",
										"question": "Select deployment target",
										"options": []map[string]string{
											{"label": "staging", "description": "Staging environment"},
											{"label": "production", "description": "Production environment"},
										},
									},
								},
							})
							if qerr != nil || qResp.Error != nil {
								return
							}
							var qOut QuestionsResponse
							if jerr := json.Unmarshal(qResp.Result, &qOut); jerr != nil {
								return
							}
							summary := fmt.Sprintf("perm=%s:%s env=%s", pOut.Outcome.Outcome, pOut.Outcome.OptionID, qOut.Answers["env"])
							if uerr := sendRawUpdate(fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%q}}}`, sid, summary)); uerr != nil {
								return
							}
							if rerr := replyResult(reqID, map[string]any{"stopReason": "end_turn"}); rerr != nil {
								return
							}
						case "no_accept_edits", "model_effort_fallback":
							if uerr := sendRawUpdate(fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ok"}}}`, sid)); uerr != nil {
								return
							}
							if rerr := replyResult(reqID, map[string]any{"stopReason": "end_turn"}); rerr != nil {
								return
							}
						}
					}()
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0
			}
			return 1
		}
	}
}

func readRealACPCapture(t *testing.T, path string) []realACPCaptureRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read capture %s: %v", path, err)
	}
	var out []realACPCaptureRecord
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec realACPCaptureRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal capture line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func TestRealACPWireFlowStreamedChunksSetModelSetModeAndToolDedup(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	bus := notify.NewEventBus(32)
	ctx := context.Background()

	sid := "s-real-acp-stream"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())
	capFile := filepath.Join(base, "real-acp-capture.jsonl")

	var updatesMu sync.Mutex
	var updates []UpdateEvent

	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs), WithEventBus(bus))
	defer mgr.Shutdown(ctx)

	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sid,
		EngineID:  "agy-real",
		EngineSpec: config.EngineSpec{
			Command: os.Args[0],
			Env: map[string]string{
				"ACE_REAL_ACP_WIRE_HELPER": "1",
				"ACE_REAL_ACP_SCENARIO":    "stream_chunks",
				"ACE_REAL_ACP_CAPTURE":     capFile,
			},
		},
		ModelID:      "target-model-pro",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		Mode:         "act",
		Callbacks: WorkerCallbacks{
			OnUpdate: func(ev UpdateEvent) {
				updatesMu.Lock()
				updates = append(updates, ev)
				updatesMu.Unlock()
			},
		},
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	res, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sid,
		TurnSeq:    1,
		UserPrompt: "こんにちは",
	})
	if err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}
	if res.Retries != 0 {
		t.Fatalf("Retries = %d, want 0", res.Retries)
	}
	if res.AssistantText != "こんにちは！" {
		t.Fatalf("AssistantText = %q, want %q", res.AssistantText, "こんにちは！")
	}
	if res.ToolCalls != 1 {
		t.Fatalf("ToolCalls = %d, want 1 (tool_call + tool_call_update deduped by toolCallId)", res.ToolCalls)
	}
	if res.StopReason != "end_turn" {
		t.Fatalf("StopReason = %q, want end_turn", res.StopReason)
	}

	updatesMu.Lock()
	gotUpdates := append([]UpdateEvent(nil), updates...)
	updatesMu.Unlock()
	if len(gotUpdates) != 6 {
		t.Fatalf("len(updates) = %d, want 6: %+v", len(gotUpdates), gotUpdates)
	}
	if gotUpdates[0].Kind != "agent_thought_chunk" || gotUpdates[0].Reasoning != "Thinking about greeting..." || gotUpdates[0].Text != "" {
		t.Fatalf("update[0] = %+v, want agent_thought_chunk reasoning only", gotUpdates[0])
	}
	if gotUpdates[1].Kind != "tool_call" || gotUpdates[1].ToolCallID != "tc-42" || gotUpdates[1].ToolName != "read_file" || gotUpdates[1].Status != "in_progress" || gotUpdates[1].Text != "" {
		t.Fatalf("update[1] = %+v, want tool_call tc-42 read_file in_progress", gotUpdates[1])
	}
	if gotUpdates[2].Kind != "tool_call_update" || gotUpdates[2].ToolCallID != "tc-42" || gotUpdates[2].ToolName != "Read README.md" || gotUpdates[2].Status != "completed" {
		t.Fatalf("update[2] = %+v, want tool_call_update tc-42 fallback title completed", gotUpdates[2])
	}
	if gotUpdates[3].Kind != "agent_message_chunk" || gotUpdates[3].Text != "こんに" {
		t.Fatalf("update[3] = %+v, want agent_message_chunk こんに", gotUpdates[3])
	}
	if gotUpdates[4].Kind != "agent_message_chunk" || gotUpdates[4].Text != "ちは！" {
		t.Fatalf("update[4] = %+v, want agent_message_chunk ちは！", gotUpdates[4])
	}
	if gotUpdates[5].Kind != "usage_update" || gotUpdates[5].UsageUsed != 128 || gotUpdates[5].UsageSize != 200000 {
		t.Fatalf("update[5] = %+v, want usage_update used=128 size=200000", gotUpdates[5])
	}

	// Switch mode on warm session to ask_plan and run Turn 2: MUST call session/set_mode("plan") without rebuilding session/new.
	if err := mgr.SetSessionMode(sid, "ask_plan"); err != nil {
		t.Fatalf("SetSessionMode: %v", err)
	}
	res2, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sid,
		TurnSeq:    2,
		UserPrompt: "plan next step",
	})
	if err != nil {
		t.Fatalf("Turn 2 failed: %v", err)
	}
	if res2.AssistantText != "こんにちは！" || res2.ToolCalls != 1 {
		t.Fatalf("Turn 2 result = %+v, want AssistantText=こんにちは！ ToolCalls=1", res2)
	}
	if mgr.SessionNewCount() != 1 {
		t.Fatalf("SessionNewCount = %d, want 1 (warm session reused on mode switch)", mgr.SessionNewCount())
	}

	records := readRealACPCapture(t, capFile)
	var setModels []SessionSetModelParams
	var setModes []SessionSetModeParams
	for _, r := range records {
		switch r.Method {
		case "session/set_model":
			var p SessionSetModelParams
			if err := json.Unmarshal(r.Params, &p); err != nil {
				t.Fatalf("unmarshal set_model: %v", err)
			}
			setModels = append(setModels, p)
		case "session/set_mode":
			var p SessionSetModeParams
			if err := json.Unmarshal(r.Params, &p); err != nil {
				t.Fatalf("unmarshal set_mode: %v", err)
			}
			setModes = append(setModes, p)
		}
	}
	if len(setModels) != 1 || setModels[0].SessionID != "agy-sess-1" || setModels[0].ModelID != "target-model-pro" {
		t.Fatalf("session/set_model calls = %+v, want exactly 1 call for target-model-pro", setModels)
	}
	wantModes := []SessionSetModeParams{
		{SessionID: "agy-sess-1", ModeID: "accept-edits"},
		{SessionID: "agy-sess-1", ModeID: "plan"},
	}
	if !reflect.DeepEqual(setModes, wantModes) {
		t.Fatalf("session/set_mode calls = %+v, want %+v", setModes, wantModes)
	}
}

func TestRealACPWireLoadSessionAndModeFallbackAndUsage(t *testing.T) {
	base, _, worktree := newIsolatedEnv(t)
	ctx := context.Background()
	capFile := filepath.Join(base, "load-capture.jsonl")

	// Direct Worker test verifying SessionPromptResult.Usage decoding.
	w, err := SpawnWorker(WorkerConfig{
		Command: os.Args[0],
		Cwd:     worktree,
		Env: []EnvPair{
			{Name: "ACE_REAL_ACP_WIRE_HELPER", Value: "1"},
			{Name: "ACE_REAL_ACP_SCENARIO", Value: "stream_chunks"},
			{Name: "ACE_REAL_ACP_CAPTURE", Value: capFile},
		},
	})
	if err != nil {
		t.Fatalf("SpawnWorker: %v", err)
	}
	defer w.KillWorkerGroup()

	if _, err := w.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sid, err := w.SessionNew(ctx, worktree, nil, "", false)
	if err != nil {
		t.Fatalf("SessionNew: %v", err)
	}
	pr, err := w.SessionPrompt(ctx, sid, []PromptContentBlock{{Type: "text", Text: "hi"}})
	if err != nil {
		t.Fatalf("SessionPrompt: %v", err)
	}
	if pr.Text != "こんにちは！" || pr.ToolCalls != 1 {
		t.Fatalf("SessionPrompt text/toolCalls = (%q, %d), want (%q, 1)", pr.Text, pr.ToolCalls, "こんにちは！")
	}
	if pr.Usage == nil || pr.Usage.InputTokens != 42 || pr.Usage.OutputTokens != 18 ||
		pr.Usage.CachedReadTokens != 10 || pr.Usage.CachedWriteTokens != 5 ||
		pr.Usage.ThoughtTokens != 7 || pr.Usage.TotalTokens != 82 {
		t.Fatalf("SessionPrompt Usage = %+v, want {42 18 10 5 7 82}", pr.Usage)
	}

	// Test acpStdioDriver.LoadSession when availableModes only has ["default", "plan"]:
	// mode="act" maps to "default" (already currentModeId -> no session/set_mode),
	// model="target-model-pro" differs from "default-model" -> calls session/set_model.
	loadCapFile := filepath.Join(base, "driver-load-capture.jsonl")
	drv, err := newACPStdioDriver(ctx, SessionConfig{
		SessionID:    "s-load-mode",
		WorktreePath: worktree,
		Mode:         "act",
		EngineSpec: config.EngineSpec{
			Command: os.Args[0],
			Env: map[string]string{
				"ACE_REAL_ACP_WIRE_HELPER": "1",
				"ACE_REAL_ACP_SCENARIO":    "no_accept_edits",
				"ACE_REAL_ACP_CAPTURE":     loadCapFile,
			},
		},
	}, DriverLimits{Clock: config.RealClock{}})
	if err != nil {
		t.Fatalf("newACPStdioDriver: %v", err)
	}
	defer drv.Close()

	loadedSID, err := drv.LoadSession(ctx, DriverSessionParams{
		SessionID:         "s-load-mode",
		ProviderSessionID: "agy-existing-9",
		ModelID:           "target-model-pro",
		Mode:              "act",
		WorktreePath:      worktree,
	})
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if loadedSID != "agy-existing-9" {
		t.Fatalf("LoadSession returned %q, want agy-existing-9", loadedSID)
	}
	loadRecs := readRealACPCapture(t, loadCapFile)
	setModelCount := 0
	setModeCount := 0
	for _, r := range loadRecs {
		if r.Method == "session/set_model" {
			setModelCount++
		}
		if r.Method == "session/set_mode" {
			setModeCount++
		}
	}
	if setModelCount != 1 {
		t.Fatalf("LoadSession set_model count = %d, want 1", setModelCount)
	}
	if setModeCount != 0 {
		t.Fatalf("LoadSession set_mode count = %d, want 0 (act -> default already active)", setModeCount)
	}
}

func TestRealACPWireEmptySuccessStillRetriesAndFails(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()

	// Case 1: Always empty (even with thought + usage updates) -> retries once then returns ErrRetryLimitReached wrapping ErrEmptySuccess.
	sidFail := "s-real-empty-fail"
	seedSessionRow(t, store, sidFail, worktree, time.Now().Unix())
	mgrFail := NewWorkerManager(WithStore(store), WithBlobStore(bs))
	defer mgrFail.Shutdown(ctx)

	if err := mgrFail.RegisterSession(SessionConfig{
		SessionID: sidFail,
		EngineID:  "agy-real",
		EngineSpec: config.EngineSpec{
			Command: os.Args[0],
			Env: map[string]string{
				"ACE_REAL_ACP_WIRE_HELPER": "1",
				"ACE_REAL_ACP_SCENARIO":    "empty_always",
			},
		},
		ModelID:      "default-model",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		Mode:         "act",
	}); err != nil {
		t.Fatalf("RegisterSession fail: %v", err)
	}
	_, err := mgrFail.RunTurn(ctx, TurnRequest{SessionID: sidFail, TurnSeq: 1, UserPrompt: "hello"})
	if !errors.Is(err, ErrRetryLimitReached) || !errors.Is(err, ErrEmptySuccess) {
		t.Fatalf("RunTurn empty_always err = %v, want ErrRetryLimitReached wrapping ErrEmptySuccess", err)
	}
	if mgrFail.SessionNewCount() != 2 {
		t.Fatalf("SessionNewCount = %d, want 2 (1 initial + 1 retry)", mgrFail.SessionNewCount())
	}

	// Case 2: Empty on attempt 1, streams text on retry -> succeeds with Retries == 1.
	sidRecover := "s-real-empty-recover"
	seedSessionRow(t, store, sidRecover, worktree, time.Now().Unix())
	counterFile := filepath.Join(base, "empty-once-counter.txt")
	mgrRec := NewWorkerManager(WithStore(store), WithBlobStore(bs))
	defer mgrRec.Shutdown(ctx)

	if err := mgrRec.RegisterSession(SessionConfig{
		SessionID: sidRecover,
		EngineID:  "agy-real",
		EngineSpec: config.EngineSpec{
			Command: os.Args[0],
			Env: map[string]string{
				"ACE_REAL_ACP_WIRE_HELPER": "1",
				"ACE_REAL_ACP_SCENARIO":    "empty_once",
				"ACE_REAL_ACP_COUNTER":     counterFile,
			},
		},
		ModelID:      "default-model",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		Mode:         "act",
	}); err != nil {
		t.Fatalf("RegisterSession recover: %v", err)
	}
	res, err := mgrRec.RunTurn(ctx, TurnRequest{SessionID: sidRecover, TurnSeq: 1, UserPrompt: "hello"})
	if err != nil {
		t.Fatalf("RunTurn empty_once err = %v, want nil", err)
	}
	if res.Retries != 1 || res.AssistantText != "recovered via chunks" {
		t.Fatalf("RunTurn empty_once res = %+v, want Retries=1 AssistantText=%q", res, "recovered via chunks")
	}
}

func TestRealACPWirePermissionAndQuestionsRoundTrip(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()

	sid := "s-real-perm-q"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())
	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
	defer mgr.Shutdown(ctx)

	var gotPerm PermissionRequest
	var gotQuestions QuestionsRequest
	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sid,
		EngineID:  "agy-real",
		EngineSpec: config.EngineSpec{
			Command: os.Args[0],
			Env: map[string]string{
				"ACE_REAL_ACP_WIRE_HELPER": "1",
				"ACE_REAL_ACP_SCENARIO":    "perm_and_questions",
			},
		},
		ModelID:      "default-model",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		Mode:         "act",
		Callbacks: WorkerCallbacks{
			OnPermission: func(req PermissionRequest) PermissionResponse {
				gotPerm = req
				return defaultPermissionChoice(req)
			},
			OnQuestions: func(req QuestionsRequest) QuestionsResponse {
				gotQuestions = req
				return defaultQuestionsResponse(req, true)
			},
		},
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "deploy"})
	if err != nil {
		t.Fatalf("RunTurn perm_and_questions failed: %v", err)
	}
	if gotPerm.ToolName != "ace_shell" {
		t.Fatalf("PermissionRequest.ToolName = %q, want ace_shell", gotPerm.ToolName)
	}
	if gotPerm.ToolCall == nil || gotPerm.ToolCall.ToolCallID != "tc-perm-1" || gotPerm.ToolCall.Kind != "execute" {
		t.Fatalf("PermissionRequest.ToolCall = %+v, want tc-perm-1 execute", gotPerm.ToolCall)
	}
	if len(gotQuestions.Questions) != 1 {
		t.Fatalf("len(Questions) = %d, want 1", len(gotQuestions.Questions))
	}
	q := gotQuestions.Questions[0]
	if q.ID != "env" || q.Prompt != "Select deployment target" || !reflect.DeepEqual(q.Options, []string{"staging", "production"}) {
		t.Fatalf("QuestionItem = %+v, want id=env prompt='Select deployment target' options=[staging production]", q)
	}
	if res.AssistantText != "perm=selected:allow-once env=staging" {
		t.Fatalf("AssistantText = %q, want %q", res.AssistantText, "perm=selected:allow-once env=staging")
	}
}

func TestProtocolUnmarshalDualFormatUnit(t *testing.T) {
	// 1. PermissionRequest fallback from toolCall.title when toolName and toolCall.name are empty.
	var perm PermissionRequest
	if err := json.Unmarshal([]byte(`{"sessionId":"s1","toolCall":{"toolCallId":"t1","title":"Write file","args":{"path":"a.go"}},"options":[{"optionId":"ok","kind":"allow_once"}]}`), &perm); err != nil {
		t.Fatalf("unmarshal nested permission: %v", err)
	}
	if perm.ToolName != "Write file" || perm.ToolCall == nil || perm.ToolCall.ToolCallID != "t1" {
		t.Fatalf("perm = %+v, want ToolName='Write file' ToolCallID=t1", perm)
	}

	// 2. Legacy flat PermissionRequest stays intact.
	var flatPerm PermissionRequest
	if err := json.Unmarshal([]byte(`{"sessionId":"s1","toolName":"ace_shell","options":[{"optionId":"ok"}]}`), &flatPerm); err != nil {
		t.Fatalf("unmarshal flat permission: %v", err)
	}
	if flatPerm.ToolName != "ace_shell" || flatPerm.ToolCall != nil {
		t.Fatalf("flatPerm = %+v, want ToolName=ace_shell ToolCall=nil", flatPerm)
	}

	// 3. Legacy flat QuestionItem with string options stays intact.
	var flatQ QuestionItem
	if err := json.Unmarshal([]byte(`{"id":"q1","prompt":"Pick mode?","options":["fast","thorough"],"default":"thorough"}`), &flatQ); err != nil {
		t.Fatalf("unmarshal flat question: %v", err)
	}
	if flatQ.ID != "q1" || flatQ.Prompt != "Pick mode?" || !reflect.DeepEqual(flatQ.Options, []string{"fast", "thorough"}) || flatQ.Default != "thorough" {
		t.Fatalf("flatQ = %+v", flatQ)
	}

	// 4. Legacy flat UpdateEvent stays intact.
	var flatEv UpdateEvent
	if err := json.Unmarshal([]byte(`{"sessionId":"s1","kind":"fake_ready","ready":"wait_release","text":"hi"}`), &flatEv); err != nil {
		t.Fatalf("unmarshal flat update: %v", err)
	}
	if flatEv.SessionID != "s1" || flatEv.Kind != "fake_ready" || flatEv.Ready != "wait_release" || flatEv.Text != "hi" {
		t.Fatalf("flatEv = %+v", flatEv)
	}

	// 5. Tool-call accumulation without toolCallId counts tool_call only (not tool_call_update).
	w := &Worker{
		activePrompt: &promptAccumulator{
			sessionID:   "s1",
			seenToolIDs: make(map[string]struct{}),
		},
	}
	w.accumulateUpdate(UpdateEvent{SessionID: "s1", Kind: "tool_call"})
	w.accumulateUpdate(UpdateEvent{SessionID: "s1", Kind: "tool_call_update"})
	w.accumulateUpdate(UpdateEvent{SessionID: "other-session", Kind: "tool_call"})
	w.accumulateUpdate(UpdateEvent{SessionID: "", Kind: "text_delta", Text: "abc"})
	w.accumulateUpdate(UpdateEvent{SessionID: "s1", Kind: "assistant_delta", Text: "def"})
	if w.activePrompt.toolCalls != 1 {
		t.Fatalf("toolCalls = %d, want 1", w.activePrompt.toolCalls)
	}
	if w.activePrompt.text.String() != "abcdef" {
		t.Fatalf("accumulated text = %q, want abcdef", w.activePrompt.text.String())
	}

	// 6. Enriched tool_call / tool_call_update wire decoding preserves ToolName fallback and parses
	// ToolTitle, ToolKind, RawInput/Args, RawOutput, Locations, and ToolBlocks without touching Text.
	var enrichedTool UpdateEvent
	if err := json.Unmarshal([]byte(`{
		"sessionId": "s1",
		"update": {
			"sessionUpdate": "tool_call",
			"toolCallId": "tc-edit-1",
			"name": "edit_file",
			"title": "Edit main.go",
			"kind": "edit",
			"status": "completed",
			"args": {"path": "main.go"},
			"rawOutput": {"ok": true},
			"locations": [{"path": "main.go", "line": 42}],
			"content": [
				{"type": "diff", "path": "main.go", "oldText": "line1\nold\n", "newText": "line1\nnew1\nnew2\n"},
				{"type": "content", "content": {"type": "text", "text": "applied patch"}}
			]
		}
	}`), &enrichedTool); err != nil {
		t.Fatalf("unmarshal enriched tool_call: %v", err)
	}
	if enrichedTool.ToolName != "edit_file" || enrichedTool.ToolTitle != "Edit main.go" || enrichedTool.ToolKind != "edit" {
		t.Fatalf("enriched tool identity = (%q, %q, %q)", enrichedTool.ToolName, enrichedTool.ToolTitle, enrichedTool.ToolKind)
	}
	if enrichedTool.Text != "" {
		t.Fatalf("enriched tool_call must not populate Text, got %q", enrichedTool.Text)
	}
	if string(enrichedTool.RawInput) != `{"path": "main.go"}` || string(enrichedTool.RawOutput) != `{"ok": true}` {
		t.Fatalf("RawInput=%s RawOutput=%s", string(enrichedTool.RawInput), string(enrichedTool.RawOutput))
	}
	if len(enrichedTool.Locations) != 1 || enrichedTool.Locations[0].Path != "main.go" || enrichedTool.Locations[0].Line != 42 {
		t.Fatalf("Locations = %+v", enrichedTool.Locations)
	}
	if len(enrichedTool.ToolBlocks) != 2 || enrichedTool.ToolBlocks[0].Type != "diff" || enrichedTool.ToolBlocks[0].Path != "main.go" ||
		enrichedTool.ToolBlocks[1].Type != "text" || enrichedTool.ToolBlocks[1].Text != "applied patch" {
		t.Fatalf("ToolBlocks = %+v", enrichedTool.ToolBlocks)
	}
}

func TestStreamTraceDeltasRetryResetWarmCallbackAndMCPBridge(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	bus := notify.NewEventBus(128)
	ctx := context.Background()

	// 1. Streamed turn produces ordered stream_delta payloads + finalized TurnTrace + warm callback update on Turn 2.
	sid := "s-trace-stream"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())
	sub := bus.Subscribe(128)
	defer sub.Close()

	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs), WithEventBus(bus))
	defer mgr.Shutdown(ctx)

	var turn1CBCount, turn2CBCount int
	var cbMu sync.Mutex
	var snapDuringTurn *TurnTrace

	baseCfg := SessionConfig{
		SessionID: sid,
		EngineID:  "agy-real",
		EngineSpec: config.EngineSpec{
			Command: os.Args[0],
			Env: map[string]string{
				"ACE_REAL_ACP_WIRE_HELPER": "1",
				"ACE_REAL_ACP_SCENARIO":    "stream_chunks",
			},
		},
		ModelID:      "default-model",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		Mode:         "act",
		Callbacks: WorkerCallbacks{
			OnUpdate: func(ev UpdateEvent) {
				cbMu.Lock()
				turn1CBCount++
				cbMu.Unlock()
				if ev.Kind == "tool_call_update" {
					mgr.RecordMCPToolCall(sid, "ace_read", `{"path":"README.md"}`, "hello", false, 0, 5)
					if snap, ok := mgr.ActiveTurnSnapshot(sid); ok {
						cbMu.Lock()
						snapDuringTurn = snap
						cbMu.Unlock()
					}
				}
			},
		},
	}
	if err := mgr.RegisterSession(baseCfg); err != nil {
		t.Fatalf("RegisterSession Turn 1: %v", err)
	}

	res1, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "hello"})
	if err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}
	if res1.Trace == nil {
		t.Fatalf("expected non-nil TurnResult.Trace")
	}
	if res1.Trace.V != TurnTraceVersion || res1.Trace.TurnSeq != 1 || res1.Trace.Phase != "done" {
		t.Fatalf("Trace header = %+v", res1.Trace)
	}
	if res1.Trace.Reasoning != "Thinking about greeting..." {
		t.Fatalf("Trace.Reasoning = %q", res1.Trace.Reasoning)
	}
	if res1.Trace.Text != "こんにちは！" {
		t.Fatalf("Trace.Text = %q, want こんにちは！", res1.Trace.Text)
	}
	if res1.Trace.Usage == nil || res1.Trace.Usage.TotalTokens != 82 {
		t.Fatalf("Trace.Usage = %+v, want TotalTokens=82", res1.Trace.Usage)
	}
	if len(res1.Trace.ToolCalls) != 2 {
		t.Fatalf("Trace.ToolCalls len = %d, want 2 (1 ACP + 1 MCP): %+v", len(res1.Trace.ToolCalls), res1.Trace.ToolCalls)
	}
	// ACP tool call must keep original name "read_file" after tool_call_update title fallback.
	if res1.Trace.ToolCalls[0].ID != "tc-42" || res1.Trace.ToolCalls[0].Name != "read_file" || res1.Trace.ToolCalls[0].Title != "Read README.md" || res1.Trace.ToolCalls[0].Kind != "read" || res1.Trace.ToolCalls[0].Status != "completed" {
		t.Fatalf("ToolCalls[0] = %+v", res1.Trace.ToolCalls[0])
	}
	if res1.Trace.ToolCalls[1].Name != "ace_read" || res1.Trace.ToolCalls[1].Kind != "read" || res1.Trace.ToolCalls[1].Status != "completed" || res1.Trace.ToolCalls[1].OutputPreview != "hello" {
		t.Fatalf("ToolCalls[1] (MCP) = %+v", res1.Trace.ToolCalls[1])
	}
	// After turn finishes, ActiveTurnSnapshot must report false.
	if snap, ok := mgr.ActiveTurnSnapshot(sid); ok || snap != nil {
		t.Fatalf("expected no active turn after completion, got %+v", snap)
	}
	// Mid-turn snapshot captured during tool_call must have reasoning + tools and be an isolated deep copy.
	cbMu.Lock()
	midSnap := snapDuringTurn
	cbMu.Unlock()
	if midSnap == nil || midSnap.Reasoning != "Thinking about greeting..." || len(midSnap.ToolCalls) < 1 {
		t.Fatalf("mid-turn snapshot = %+v", midSnap)
	}

	// Verify emitted stream_delta kinds in order (plus the workers_updated broadcast on warm driver start).
	var deltaKinds []string
	var lastUpdateSeq int64
	workersUpdatedCount := 0
drainLoop:
	for {
		select {
		case ev := <-sub.C():
			if ev.Kind == "workers_updated" {
				workersUpdatedCount++
				if ev.Seq != 0 || ev.Layer != 1 || ev.Payload != `{"max_warm":3,"warm":1}` {
					t.Fatalf("unexpected workers_updated event: %+v", ev)
				}
				continue
			}
			if ev.Kind != "stream_delta" || ev.Seq != 0 || ev.SessionID != sid || ev.TurnSeq != 1 {
				t.Fatalf("unexpected bus event: %+v", ev)
			}
			var dp StreamDeltaPayload
			if jerr := json.Unmarshal([]byte(ev.Payload), &dp); jerr != nil {
				t.Fatalf("unmarshal stream_delta payload: %v", jerr)
			}
			if dp.UpdateSeq <= lastUpdateSeq {
				t.Fatalf("non-monotonic update_seq %d <= %d", dp.UpdateSeq, lastUpdateSeq)
			}
			lastUpdateSeq = dp.UpdateSeq
			deltaKinds = append(deltaKinds, dp.DeltaKind)
		default:
			break drainLoop
		}
	}
	if workersUpdatedCount != 1 {
		t.Fatalf("workersUpdatedCount = %d, want 1", workersUpdatedCount)
	}
	wantKinds := []string{"turn_start", "thought_delta", "tool_upsert", "tool_upsert", "tool_upsert", "text_delta", "text_delta", "usage"}
	if !reflect.DeepEqual(deltaKinds, wantKinds) {
		t.Fatalf("deltaKinds = %v, want %v", deltaKinds, wantKinds)
	}

	// Re-register session with a new OnUpdate callback on the SAME warm driver and run Turn 2.
	turn2Cfg := baseCfg
	turn2Cfg.Callbacks = WorkerCallbacks{
		OnUpdate: func(UpdateEvent) {
			cbMu.Lock()
			turn2CBCount++
			cbMu.Unlock()
		},
	}
	if err := mgr.RegisterSession(turn2Cfg); err != nil {
		t.Fatalf("RegisterSession Turn 2: %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 2, UserPrompt: "second"}); err != nil {
		t.Fatalf("Turn 2 failed: %v", err)
	}
	cbMu.Lock()
	c1, c2 := turn1CBCount, turn2CBCount
	cbMu.Unlock()
	if c1 != 6 || c2 != 6 {
		t.Fatalf("warm callback routing counts = (turn1=%d, turn2=%d), want (6, 6)", c1, c2)
	}

	// 2. Retry scenario (empty_once) MUST emit turn_start -> turn_reset -> text_delta.
	sidRetry := "s-trace-retry"
	seedSessionRow(t, store, sidRetry, worktree, time.Now().Unix())
	counterFile := filepath.Join(base, "retry-trace-counter.txt")
	subRetry := bus.Subscribe(64)
	defer subRetry.Close()

	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sidRetry,
		EngineID:  "agy-real",
		EngineSpec: config.EngineSpec{
			Command: os.Args[0],
			Env: map[string]string{
				"ACE_REAL_ACP_WIRE_HELPER": "1",
				"ACE_REAL_ACP_SCENARIO":    "empty_once",
				"ACE_REAL_ACP_COUNTER":     counterFile,
			},
		},
		ModelID:      "default-model",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		Mode:         "act",
	}); err != nil {
		t.Fatalf("RegisterSession retry: %v", err)
	}
	resRetry, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sidRetry, TurnSeq: 1, UserPrompt: "retry me"})
	if err != nil {
		t.Fatalf("RunTurn retry failed: %v", err)
	}
	if resRetry.Retries != 1 || resRetry.Trace == nil || resRetry.Trace.Text != "recovered via chunks" {
		t.Fatalf("resRetry = %+v", resRetry)
	}
	var retryKinds []string
drainRetry:
	for {
		select {
		case ev := <-subRetry.C():
			if ev.SessionID != sidRetry || ev.Kind != "stream_delta" {
				continue
			}
			var dp StreamDeltaPayload
			if jerr := json.Unmarshal([]byte(ev.Payload), &dp); jerr != nil {
				t.Fatalf("unmarshal retry delta: %v", jerr)
			}
			retryKinds = append(retryKinds, dp.DeltaKind)
		default:
			break drainRetry
		}
	}
	wantRetryKinds := []string{"turn_start", "turn_reset", "text_delta"}
	if !reflect.DeepEqual(retryKinds, wantRetryKinds) {
		t.Fatalf("retryKinds = %v, want %v", retryKinds, wantRetryKinds)
	}
}

func TestConfigOptionUpdateDecodeAndModelEffortFallback(t *testing.T) {
	// 1. UpdateEvent decodes sessionUpdate == "config_option_update" without touching Text/Reasoning.
	var cfgEv UpdateEvent
	if err := json.Unmarshal([]byte(`{
		"sessionId": "s-cfg",
		"update": {
			"sessionUpdate": "config_option_update",
			"configOptions": [
				{
					"id": "thought_level",
					"category": "thought_level",
					"type": "select",
					"currentValue": "xhigh",
					"options": [
						{"value": "low", "name": "Low"},
						{"value": "xhigh", "name": "XHigh"}
					]
				}
			]
		}
	}`), &cfgEv); err != nil {
		t.Fatalf("unmarshal config_option_update: %v", err)
	}
	if cfgEv.SessionID != "s-cfg" || cfgEv.Kind != "config_option_update" || cfgEv.Text != "" || cfgEv.Reasoning != "" {
		t.Fatalf("cfgEv header = %+v", cfgEv)
	}
	if len(cfgEv.ConfigOptions) != 1 || cfgEv.ConfigOptions[0].ID != "thought_level" || cfgEv.ConfigOptions[0].CurrentValue != "xhigh" || len(cfgEv.ConfigOptions[0].Options) != 2 {
		t.Fatalf("cfgEv.ConfigOptions = %+v", cfgEv.ConfigOptions)
	}

	// 2. When engine advertises no configOptions, SetEffort falls back to <baseModel>-<effort> model variant.
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()

	sid := "s-model-effort-fallback"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())
	capFile := filepath.Join(base, "model-effort-fallback.jsonl")

	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
	defer mgr.Shutdown(ctx)

	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sid,
		EngineID:  "agy-real",
		EngineSpec: config.EngineSpec{
			Command: os.Args[0],
			Env: map[string]string{
				"ACE_REAL_ACP_WIRE_HELPER": "1",
				"ACE_REAL_ACP_SCENARIO":    "model_effort_fallback",
				"ACE_REAL_ACP_CAPTURE":     capFile,
			},
		},
		ModelID:      "alpha-model-high",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		Mode:         "act",
		Effort:       "xhigh",
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "turn 1"}); err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}
	pid1 := mgr.WorkerPID(sid)
	if pid1 <= 0 {
		t.Fatalf("WorkerPID = %d, want > 0", pid1)
	}

	if err := mgr.UpdateSessionEffort(ctx, sid, "low"); err != nil {
		t.Fatalf("UpdateSessionEffort(low): %v", err)
	}
	if gotPID := mgr.WorkerPID(sid); gotPID != pid1 {
		t.Fatalf("WorkerPID changed on model fallback effort update: got %d, want %d", gotPID, pid1)
	}

	// Turn 2 on the warm worker must NOT revert or emit redundant session/set_model calls.
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 2, UserPrompt: "turn 2"}); err != nil {
		t.Fatalf("Turn 2 failed: %v", err)
	}

	recs := readRealACPCapture(t, capFile)
	var setModels []string
	for _, r := range recs {
		if r.Method == "session/set_model" {
			var p SessionSetModelParams
			if err := json.Unmarshal(r.Params, &p); err != nil {
				t.Fatalf("unmarshal set_model: %v", err)
			}
			setModels = append(setModels, p.ModelID)
		}
	}
	wantModels := []string{"alpha-model-xhigh", "alpha-model-low"}
	if !reflect.DeepEqual(setModels, wantModels) {
		t.Fatalf("session/set_model sequence = %v, want %v", setModels, wantModels)
	}
}

func TestInterleavedTurnTraceStepsAndThoughtDeltaStepID(t *testing.T) {
	fc := config.NewFakeClock(time.Unix(1700000000, 0))
	bus := notify.NewEventBus(64)
	sub := bus.Subscribe(64)
	defer sub.Close()

	mgr := NewWorkerManager(WithEventBus(bus), WithClock(fc))
	sid := "s-interleaved-steps"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sid,
		EngineID:  "stub",
		ModelID:   "m1",
		RoleID:    config.RoleImplementer,
		Profile:   defaultProfile(),
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	ms, err := mgr.getSession(sid)
	if err != nil {
		t.Fatalf("getSession: %v", err)
	}

	// Sequence: Thought 1 -> Tool 1 (pending -> completed) -> Thought 2 -> MCP Tool 2 -> Thought 3 -> Text
	mgr.beginTurnTrace(ms, sid, 1)

	// Thought 1 (2 chunks, 100ms apart)
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_thought_chunk", Reasoning: "Thought 1a "})
	fc.Advance(100 * time.Millisecond)
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_thought_chunk", Reasoning: "Thought 1b"})
	fc.Advance(50 * time.Millisecond)

	// Tool 1 (auto ID tc-1: pending -> completed; update must NOT append duplicate step)
	mgr.handleDriverUpdate(sid, UpdateEvent{
		Kind:     "tool_call",
		ToolName: "read_file",
		ToolKind: "read",
		Status:   "pending",
	})
	fc.Advance(200 * time.Millisecond)
	mgr.handleDriverUpdate(sid, UpdateEvent{
		Kind:     "tool_call_update",
		ToolName: "read_file",
		Status:   "completed",
	})
	fc.Advance(50 * time.Millisecond)

	// Thought 2
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_thought_chunk", Reasoning: "Thought 2"})
	fc.Advance(120 * time.Millisecond)

	// MCP Tool 2 (auto ID mcp-2)
	mgr.RecordMCPToolCall(sid, "ace_read", `{"path":"a.go"}`, "package a", false, fc.Now().UnixMilli(), 15)
	fc.Advance(30 * time.Millisecond)

	// Thought 3
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_thought_chunk", Reasoning: "Thought 3"})
	fc.Advance(80 * time.Millisecond)

	// Mid-turn snapshot deep-copy isolation check
	midSnap, ok := mgr.ActiveTurnSnapshot(sid)
	if !ok || midSnap == nil {
		t.Fatalf("expected active turn snapshot")
	}
	if len(midSnap.Steps) != 5 || midSnap.Steps[4].ID != "th-3" || midSnap.Steps[4].ThinkingMS != 80 {
		t.Fatalf("midSnap.Steps = %+v", midSnap.Steps)
	}
	midSnap.Steps[0].Text = "MUTATED"

	// Final assistant text
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_message_chunk", Text: "Final answer"})

	trace := mgr.finalizeTurnTrace(ms, "Final answer", nil)
	if trace == nil {
		t.Fatalf("expected finalized TurnTrace")
	}

	wantSteps := []TurnStepTrace{
		{Kind: "thinking", ID: "th-1", Text: "Thought 1a Thought 1b", ThinkingMS: 150},
		{Kind: "tool", ID: "tc-1"},
		{Kind: "thinking", ID: "th-2", Text: "Thought 2", ThinkingMS: 120},
		{Kind: "tool", ID: "mcp-2"},
		{Kind: "thinking", ID: "th-3", Text: "Thought 3", ThinkingMS: 80},
		{Kind: "text", ID: "tx-1", TextOffset: 0, TextLen: utf16Len("Final answer")},
	}
	if !reflect.DeepEqual(trace.Steps, wantSteps) {
		t.Fatalf("trace.Steps = %+v, want %+v", trace.Steps, wantSteps)
	}
	if trace.Reasoning != "Thought 1a Thought 1bThought 2Thought 3" {
		t.Fatalf("trace.Reasoning = %q, want concatenated reasoning", trace.Reasoning)
	}
	if trace.ThinkingMS != 350 {
		t.Fatalf("trace.ThinkingMS = %d, want 350", trace.ThinkingMS)
	}
	if len(trace.ToolCalls) != 2 || trace.ToolCalls[0].ID != "tc-1" || trace.ToolCalls[0].Status != "completed" ||
		trace.ToolCalls[1].ID != "mcp-2" || trace.ToolCalls[1].Name != "ace_read" {
		t.Fatalf("trace.ToolCalls = %+v, want [tc-1(completed), mcp-2(ace_read)]", trace.ToolCalls)
	}

	// Verify emitted stream_delta frames carry step_id and step_thinking_ms on thought_delta.
	type thoughtMeta struct {
		stepID         string
		stepThinkingMS int64
		text           string
	}
	var gotThoughtDeltas []thoughtMeta
drainSteps:
	for {
		select {
		case ev := <-sub.C():
			if ev.Kind != "stream_delta" {
				continue
			}
			var dp StreamDeltaPayload
			if err := json.Unmarshal([]byte(ev.Payload), &dp); err != nil {
				t.Fatalf("unmarshal stream_delta: %v", err)
			}
			if dp.DeltaKind == "thought_delta" {
				gotThoughtDeltas = append(gotThoughtDeltas, thoughtMeta{
					stepID:         dp.StepID,
					stepThinkingMS: dp.StepThinkingMS,
					text:           dp.Text,
				})
			}
		default:
			break drainSteps
		}
	}
	wantThoughtDeltas := []thoughtMeta{
		{stepID: "th-1", stepThinkingMS: 0, text: "Thought 1a "},
		{stepID: "th-1", stepThinkingMS: 100, text: "Thought 1b"},
		{stepID: "th-2", stepThinkingMS: 0, text: "Thought 2"},
		{stepID: "th-3", stepThinkingMS: 0, text: "Thought 3"},
	}
	if !reflect.DeepEqual(gotThoughtDeltas, wantThoughtDeltas) {
		t.Fatalf("thought_delta stream metadata = %+v, want %+v", gotThoughtDeltas, wantThoughtDeltas)
	}

	// Verify reset() clears steps and restarts step numbering at th-1.
	mgr.beginTurnTrace(ms, sid, 2)
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_thought_chunk", Reasoning: "before reset"})
	mgr.resetTurnTrace(ms, sid)
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_thought_chunk", Reasoning: "after reset"})
	resetTrace := mgr.finalizeTurnTrace(ms, "done", nil)
	if len(resetTrace.Steps) != 1 || resetTrace.Steps[0].ID != "th-1" || resetTrace.Steps[0].Text != "after reset" {
		t.Fatalf("after reset Steps = %+v, want single th-1 'after reset'", resetTrace.Steps)
	}
}

func TestSteerDrainedIPCAndUTF16TextOffsets(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Unix(1700001000, 0))
	store, bs := openACPStore(t, base, fc)
	ctx := context.Background()
	sid := "s-steer-ipc-utf16"
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

	bus := notify.NewEventBus(64)
	sub := bus.Subscribe(64)
	defer sub.Close()

	broker := policy.NewBroker(&config.DaemonConfig{})
	mcpSrv := mcp.NewServer(store, bs, broker)
	token, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs), WithEventBus(bus), WithClock(fc))
	steerDir := filepath.Join(runtimeDir, "steer")
	if err := mgr.BindSessionWithMCP(mcpSrv, SessionConfig{
		SessionID:     sid,
		EngineID:      "stub",
		ModelID:       "m1",
		RoleID:        config.RoleImplementer,
		Profile:       defaultProfile(),
		WorktreePath:  worktree,
		IPCToken:      token,
		Mode:          "act",
		PolicyContext: policy.SessionContext{SessionID: sid, WorktreePath: worktree, Mode: "act"},
		RuntimeDir:    runtimeDir,
		SteerDir:      steerDir,
	}); err != nil {
		t.Fatalf("BindSessionWithMCP: %v", err)
	}

	sockPath := filepath.Join(runtimeDir, "steer-ipc.sock")
	ln, err := mcp.ListenUnixIPC(sockPath)
	if err != nil {
		t.Fatalf("ListenUnixIPC: %v", err)
	}
	defer func() {
		if cerr := ln.Close(); cerr != nil && !errors.Is(cerr, net.ErrClosed) {
			t.Errorf("close ln: %v", cerr)
		}
	}()
	mux := http.NewServeMux()
	RegisterIPCRoutes(mux, mcpSrv, mgr)
	srv := &http.Server{Handler: mux}
	go func() {
		if serr := srv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			t.Errorf("serve: %v", serr)
		}
	}()
	defer func() {
		if serr := srv.Close(); serr != nil {
			t.Errorf("srv.Close: %v", serr)
		}
	}()

	// Verify /internal/ipc/steer-drained enforces constant-time bearer auth.
	unixClient := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(dctx, "unix", sockPath)
			},
		},
	}
	defer unixClient.CloseIdleConnections()

	// Verify /internal/ipc/steer-drained enforces constant-time bearer auth (401 missing, 403 wrong token).
	for _, tc := range []struct {
		name       string
		authHeader string
		wantStatus int
	}{
		{"missing_auth", "", http.StatusUnauthorized},
		{"wrong_token", "Bearer wrong-token", http.StatusForbidden},
	} {
		unauthReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix"+SteerDrainedIPCPath, strings.NewReader(`{"texts":["unauthorized"]}`))
		if err != nil {
			t.Fatalf("new %s request: %v", tc.name, err)
		}
		unauthReq.Header.Set("Content-Type", "application/json")
		if tc.authHeader != "" {
			unauthReq.Header.Set("Authorization", tc.authHeader)
		}
		unauthReq.Header.Set("X-Ace-Session-ID", sid)
		unauthResp, err := unixClient.Do(unauthReq)
		if err != nil {
			t.Fatalf("%s request failed: %v", tc.name, err)
		}
		if cerr := unauthResp.Body.Close(); cerr != nil {
			t.Fatalf("close %s resp body: %v", tc.name, cerr)
		}
		if unauthResp.StatusCode != tc.wantStatus {
			t.Fatalf("%s steer-drained status = %d, want %d", tc.name, unauthResp.StatusCode, tc.wantStatus)
		}
	}

	// Start active turn trace and stream Japanese + emoji (surrogate pair) text.
	ms, err := mgr.getSession(sid)
	if err != nil {
		t.Fatalf("getSession: %v", err)
	}
	mgr.beginTurnTrace(ms, sid, 1)
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_thought_chunk", Reasoning: "analyzing"})
	fc.Advance(40 * time.Millisecond)

	// "日本語🚀A": 3 BMP chars (3) + 1 non-BMP emoji (2) + 1 ASCII (1) = 6 UTF-16 code units.
	chunk1 := "日本語🚀A"
	if got := utf16Len(chunk1); got != 6 {
		t.Fatalf("utf16Len(%q) = %d, want 6", chunk1, got)
	}
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_message_chunk", Text: chunk1})

	// Configure IPC env for RunPreInvocationHook / RunPostInvocationHook / RunStopHook.
	t.Setenv("ACE_LAB_IPC_SOCK", sockPath)
	t.Setenv("ACE_LAB_IPC_TOKEN", token)
	t.Setenv("ACE_LAB_SESSION_ID", sid)

	acpSID := "acp-steer-utf16"
	if err := EnqueueSteer(ctx, steerDir, acpSID, "steer via pre-invocation"); err != nil {
		t.Fatalf("EnqueueSteer 1: %v", err)
	}
	var preOut bytes.Buffer
	if err := RunPreInvocationHook(ctx, strings.NewReader(`{"conversationId":"`+acpSID+`"}`), &preOut, steerDir); err != nil {
		t.Fatalf("RunPreInvocationHook: %v", err)
	}

	// Stream more emoji text: "🎉完了" = 2 + 2 = 4 UTF-16 code units -> cumulative offset 10.
	chunk2 := "🎉完了"
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_message_chunk", Text: chunk2})

	if err := EnqueueSteer(ctx, steerDir, acpSID, "steer via post-invocation"); err != nil {
		t.Fatalf("EnqueueSteer 2: %v", err)
	}
	var postOut bytes.Buffer
	if err := RunPostInvocationHook(ctx, strings.NewReader(`{"conversationId":"`+acpSID+`"}`), &postOut, steerDir); err != nil {
		t.Fatalf("RunPostInvocationHook: %v", err)
	}

	if err := EnqueueSteer(ctx, steerDir, acpSID, "steer via stop-hook"); err != nil {
		t.Fatalf("EnqueueSteer 3: %v", err)
	}
	var stopOut bytes.Buffer
	if err := RunStopHook(ctx, strings.NewReader(`{"conversationId":"`+acpSID+`"}`), &stopOut, steerDir); err != nil {
		t.Fatalf("RunStopHook: %v", err)
	}

	trace := mgr.finalizeTurnTrace(ms, chunk1+chunk2, nil)
	if trace == nil {
		t.Fatal("expected finalized TurnTrace")
	}
	wantSteps := []TurnStepTrace{
		{Kind: "thinking", ID: "th-1", Text: "analyzing", ThinkingMS: 40},
		{Kind: "text", ID: "tx-1", TextOffset: 0, TextLen: 6},
		{Kind: "steer", ID: "st-1", Text: "steer via pre-invocation", TextOffset: 6},
		{Kind: "text", ID: "tx-2", TextOffset: 6, TextLen: 4},
		{Kind: "steer", ID: "st-2", Text: "steer via post-invocation", TextOffset: 10},
		{Kind: "steer", ID: "st-3", Text: "steer via stop-hook", TextOffset: 10},
	}
	if !reflect.DeepEqual(trace.Steps, wantSteps) {
		t.Fatalf("trace.Steps = %+v, want %+v", trace.Steps, wantSteps)
	}

	var steerDeltas []StreamDeltaPayload
drainSteerDeltas:
	for {
		select {
		case ev := <-sub.C():
			if ev.Kind != "stream_delta" {
				continue
			}
			var dp StreamDeltaPayload
			if err := json.Unmarshal([]byte(ev.Payload), &dp); err != nil {
				t.Fatalf("unmarshal stream_delta: %v", err)
			}
			if dp.DeltaKind == "steer_inject" {
				steerDeltas = append(steerDeltas, dp)
			}
		default:
			break drainSteerDeltas
		}
	}
	if len(steerDeltas) != 3 ||
		steerDeltas[0].StepID != "st-1" || steerDeltas[0].TextOffset != 6 || steerDeltas[0].Text != "steer via pre-invocation" ||
		steerDeltas[1].StepID != "st-2" || steerDeltas[1].TextOffset != 10 || steerDeltas[1].Text != "steer via post-invocation" ||
		steerDeltas[2].StepID != "st-3" || steerDeltas[2].TextOffset != 10 || steerDeltas[2].Text != "steer via stop-hook" {
		t.Fatalf("steer_inject deltas = %+v", steerDeltas)
	}
}
