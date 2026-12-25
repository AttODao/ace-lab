// Package mcp implements the built-in "ace" MCP server with per-session IPC bearer auth,
// lexicographically sorted tool presets, Policy Broker enforcement, HandoffCard validation,
// immediate line truncation, and >16 KiB CAS blob spilling.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/oklog/ulid/v2"
)

const (
	// ProtocolVersion is the MCP JSON-RPC protocol version advertised by initialize.
	ProtocolVersion = "2024-11-05"
	// MaxIPCBodyBytes caps incoming /internal/ipc/mcp JSON requests.
	MaxIPCBodyBytes = 1 << 20
	// DefaultShellTimeout bounds ace_shell execution.
	DefaultShellTimeout = 30 * time.Second
	// MaxHandoffTitleRunes caps HandoffCard.title length in UTF-8 runes.
	MaxHandoffTitleRunes = 120
	// MaxQuickReplyLabelRunes caps HandoffCard.quick_replies[i].label length in UTF-8 runes.
	MaxQuickReplyLabelRunes = 18
	// MaxUnixSocketPathLen bounds IPC Unix socket path length for portable SUN_LEN safety.
	MaxUnixSocketPathLen = 104
)

// ExecRequest describes an ace_exec command dispatched to ExecSubmitter.
type ExecRequest struct {
	SessionID    string
	WorktreePath string
	Cmd          string
	Backend      string
	LockClass    string
}

// ExecResult captures the outcome of an ace_exec submission.
type ExecResult struct {
	Status   string // "passed" | "failed" | "infra_error" | "detached_queued" | "detached_running"
	ExitCode int
	Output   string
	JobID    string
}

// ExecSubmitter is the consumer-defined interface implemented by internal/gate.
type ExecSubmitter interface {
	SubmitOrRun(ctx context.Context, req ExecRequest) (ExecResult, error)
}

// EventNotification carries published session events for subscribers.
type EventNotification struct {
	Seq       int64
	SessionID string
	TurnSeq   int
	Kind      string
	Summary   string
	Payload   string
}

// EventPublisher is the consumer-defined interface implemented by internal/notify.EventBus.
type EventPublisher interface {
	Publish(ev EventNotification)
}

// SessionState holds mutable per-session MCP runtime state guarded by a mutex.
// editMu serializes toolEdit plan-gate checks, disk mutations, and EditedFiles updates
// without holding mu across disk I/O or git locks.
type SessionState struct {
	mu           sync.Mutex
	editMu       sync.Mutex
	Policy       policy.SessionContext
	Profile      config.ModelBehaviorProfile
	TurnSeq      int
	PlanRecorded bool
	EditedFiles  map[string]bool
}

// HandoffCommand describes a human-run instruction inside ace_request_handoff.
type HandoffCommand struct {
	Cmd       string `json:"cmd"`
	HostHint  string `json:"host_hint,omitempty"`
	Copyable  bool   `json:"copyable"`
	RiskBadge string `json:"risk_badge"`
}

// VerifyProbe describes an optional Read-Only probe attached to a HandoffCard.
type VerifyProbe struct {
	Cmd        string `json:"cmd"`
	Backend    string `json:"backend,omitempty"`
	LockClass  string `json:"lock_class,omitempty"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
}

// QuickReply describes one context-specific button inside ace_request_handoff.
type QuickReply struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	ReplyText      string `json:"reply_text"`
	Intent         string `json:"intent"`
	ActionMode     string `json:"action_mode"`
	RunVerifyProbe bool   `json:"run_verify_probe"`
}

// HandoffCardPayload is the validated schema stored in handoff_cards.card_json.
type HandoffCardPayload struct {
	CardID       string           `json:"card_id"`
	Title        string           `json:"title"`
	Reason       string           `json:"reason"`
	Commands     []HandoffCommand `json:"commands,omitempty"`
	VerifyProbe  *VerifyProbe     `json:"verify_probe,omitempty"`
	QuickReplies []QuickReply     `json:"quick_replies"`
}

// RPCRequest is a JSON-RPC 2.0 request accepted by the built-in "ace" MCP server.
type RPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// RPCError represents a JSON-RPC 2.0 protocol error.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// RPCResponse is a JSON-RPC 2.0 response returned by the built-in "ace" MCP server.
type RPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// ToolDefinition describes a single MCP tool returned in tools/list.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// ContentBlock represents a single MCP content item.
type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// CallToolResult is the MCP tools/call result payload.
type CallToolResult struct {
	Content []ContentBlock `json:"content"`
	IsError bool           `json:"isError,omitempty"`
}

type registeredSession struct {
	token string
	state *SessionState
}

// Option configures a Server instance.
type Option func(*Server)

// WithExecSubmitter wires the ExecutionBackend implementation for ace_exec.
func WithExecSubmitter(sub ExecSubmitter) Option {
	return func(s *Server) { s.exec = sub }
}

// WithEventPublisher wires the EventBus implementation for handoff/tool events.
func WithEventPublisher(pub EventPublisher) Option {
	return func(s *Server) { s.events = pub }
}

// WithKnowledgeOptions sets stale-term/grandfathered lint rules for ace_fact_append.
func WithKnowledgeOptions(opts knowledge.LinterOptions) Option {
	return func(s *Server) { s.knowledgeOpts = opts }
}

// WithClock configures an injectable Clock for event and card timestamps.
func WithClock(clock config.Clock) Option {
	return func(s *Server) {
		if clock != nil {
			s.clock = clock
		}
	}
}

// WithShellTimeout overrides DefaultShellTimeout for ace_shell.
func WithShellTimeout(d time.Duration) Option {
	return func(s *Server) {
		if d > 0 {
			s.shellTimeout = d
		}
	}
}

// Server implements the built-in "ace" MCP tool server and authenticated IPC endpoint.
type Server struct {
	db            *db.Store
	blobs         *blobs.Store
	policy        *policy.Broker
	exec          ExecSubmitter
	events        EventPublisher
	knowledgeOpts knowledge.LinterOptions
	clock         config.Clock
	shellTimeout  time.Duration

	mu       sync.RWMutex
	sessions map[string]*registeredSession
}

// NewServer constructs a built-in "ace" MCP server.
func NewServer(store *db.Store, blobStore *blobs.Store, broker *policy.Broker, opts ...Option) *Server {
	s := &Server{
		db:           store,
		blobs:        blobStore,
		policy:       broker,
		clock:        config.RealClock{},
		shellTimeout: DefaultShellTimeout,
		sessions:     make(map[string]*registeredSession),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// GenerateIPCToken generates a cryptographically random 256-bit lowercase hex bearer token.
func GenerateIPCToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("mcp: generate ipc token: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

// RegisterSession binds a sessionID to its IPC bearer token and mutable state.
func (s *Server) RegisterSession(sessionID, token string, state *SessionState) error {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(token) == "" || state == nil {
		return errors.New("mcp: sessionID, token, and state are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if state.EditedFiles == nil {
		state.EditedFiles = make(map[string]bool)
	}
	s.sessions[sessionID] = &registeredSession{token: token, state: state}
	return nil
}

// UnregisterSession removes a session's IPC registration.
func (s *Server) UnregisterSession(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, sessionID)
}

// RecordPlan marks that a <plan> has been emitted for the current turn, lifting
// require_plan_above_files and clearing ReplanRequired.
func (s *Server) RecordPlan(sessionID string) bool {
	rs := s.lookup(sessionID)
	if rs == nil {
		return false
	}
	rs.state.mu.Lock()
	defer rs.state.mu.Unlock()
	rs.state.PlanRecorded = true
	rs.state.Policy.ReplanRequired = false
	return true
}

// UpdateSessionPolicy applies fn to sessionID's Policy context under lock.
func (s *Server) UpdateSessionPolicy(sessionID string, fn func(*policy.SessionContext)) bool {
	rs := s.lookup(sessionID)
	if rs == nil {
		return false
	}
	rs.state.mu.Lock()
	defer rs.state.mu.Unlock()
	if fn != nil {
		fn(&rs.state.Policy)
	}
	return true
}

// AdvanceTurn updates TurnSeq and resets per-turn plan-gate tracking state.
func (s *Server) AdvanceTurn(sessionID string, turnSeq int) bool {
	rs := s.lookup(sessionID)
	if rs == nil {
		return false
	}
	rs.state.mu.Lock()
	defer rs.state.mu.Unlock()
	rs.state.TurnSeq = turnSeq
	rs.state.PlanRecorded = false
	rs.state.EditedFiles = make(map[string]bool)
	return true
}

func (s *Server) lookup(sessionID string) *registeredSession {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessions[sessionID]
}

// Authenticate checks that sessionID is registered and token matches in constant time.
// Returns HTTP status (0 on success, 401 when missing, 403 when invalid/cross-session).
func (s *Server) Authenticate(sessionID, authHeader string) int {
	if strings.TrimSpace(authHeader) == "" {
		return http.StatusUnauthorized
	}
	token, ok := strings.CutPrefix(authHeader, "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		return http.StatusUnauthorized
	}
	rs := s.lookup(sessionID)
	if rs == nil {
		return http.StatusForbidden
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(rs.token)) != 1 {
		return http.StatusForbidden
	}
	return 0
}

// NewIPCHandler returns an http.Handler serving authenticated POST /internal/ipc/mcp requests.
func (s *Server) NewIPCHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/ipc/mcp", s.handleIPCMCP)
	return mux
}

func (s *Server) handleIPCMCP(w http.ResponseWriter, r *http.Request) {
	hdrSID := strings.TrimSpace(r.Header.Get("X-Ace-Session-ID"))
	qrySID := strings.TrimSpace(r.URL.Query().Get("session"))
	if hdrSID != "" && qrySID != "" && hdrSID != qrySID {
		writeJSONError(w, http.StatusForbidden, "forbidden", "conflicting session identifiers")
		return
	}
	sessionID := hdrSID
	if sessionID == "" {
		sessionID = qrySID
	}
	if status := s.Authenticate(sessionID, r.Header.Get("Authorization")); status != 0 {
		code := "unauthorized"
		if status == http.StatusForbidden {
			code = "forbidden"
		}
		writeJSONError(w, status, code, "missing or invalid IPC session bearer token")
		return
	}
	if sessionID == "" {
		writeJSONError(w, http.StatusForbidden, "forbidden", "missing session id")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxIPCBodyBytes)
	var req RPCRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON-RPC request: "+err.Error())
		return
	}
	resp, hasResp := s.HandleRPCMessage(r.Context(), sessionID, req)
	if !hasResp {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		return
	}
}

// ListenUnixIPC creates a mode-0600 Unix domain socket at sockPath enforcing SUN_LEN <= 104.
func ListenUnixIPC(sockPath string) (net.Listener, error) {
	if strings.TrimSpace(sockPath) == "" || strings.ContainsRune(sockPath, 0) {
		return nil, errors.New("mcp: invalid unix socket path")
	}
	if len(sockPath) > MaxUnixSocketPathLen {
		return nil, fmt.Errorf("mcp: unix socket path length %d exceeds SUN_LEN safety limit %d", len(sockPath), MaxUnixSocketPathLen)
	}
	dir := filepath.Dir(sockPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("mcp: mkdir unix socket dir: %w", err)
	}
	if info, err := os.Lstat(sockPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("mcp: refusing to remove non-socket file %q", sockPath)
		}
		if rerr := os.Remove(sockPath); rerr != nil {
			return nil, fmt.Errorf("mcp: remove stale socket %q: %w", sockPath, rerr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("mcp: stat socket %q: %w", sockPath, err)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("mcp: listen unix %q: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		cerr := ln.Close()
		rerr := os.Remove(sockPath)
		return nil, errors.Join(fmt.Errorf("mcp: chmod 0600 socket %q: %w", sockPath, err), cerr, rerr)
	}
	return ln, nil
}

// ServeStdio serves newline-delimited JSON-RPC 2.0 frames directly over r/w for sessionID.
// JSON-RPC notifications produce no output frame.
func (s *Server) ServeStdio(ctx context.Context, sessionID string, r io.Reader, w io.Writer) error {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var req RPCRequest
			if jerr := json.Unmarshal(bytes.TrimSpace(line), &req); jerr != nil {
				errResp := RPCResponse{
					JSONRPC: "2.0",
					Error:   &RPCError{Code: -32700, Message: "parse error: " + jerr.Error()},
				}
				if werr := writeJSONLine(w, errResp); werr != nil {
					return werr
				}
			} else {
				resp, hasResp := s.HandleRPCMessage(ctx, sessionID, req)
				if hasResp {
					if werr := writeJSONLine(w, resp); werr != nil {
						return werr
					}
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("mcp: read stdio frame: %w", err)
		}
	}
}

func writeJSONLine(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("mcp: marshal frame: %w", err)
	}
	data = append(data, '\n')
	if _, err := w.Write(data); err != nil {
		return fmt.Errorf("mcp: write stdio frame: %w", err)
	}
	return nil
}

// ProxyStdioToUnixIPC bridges newline-delimited MCP stdio frames to POST /internal/ipc/mcp
// over the Unix domain socket at sockPath, suppressing output for HTTP 204 notification responses.
func ProxyStdioToUnixIPC(ctx context.Context, sockPath, sessionID, bearerToken string, r io.Reader, w io.Writer) error {
	if strings.TrimSpace(sockPath) == "" || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(bearerToken) == "" {
		return errors.New("mcp: sockPath, sessionID, and bearerToken are required")
	}
	if len(sockPath) > MaxUnixSocketPathLen {
		return fmt.Errorf("mcp: unix socket path length %d exceeds SUN_LEN safety limit %d", len(sockPath), MaxUnixSocketPathLen)
	}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(dctx, "unix", sockPath)
			},
		},
	}
	defer client.CloseIdleConnections()

	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		payload := bytes.TrimSpace(line)
		if len(payload) > 0 {
			req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/internal/ipc/mcp", bytes.NewReader(payload))
			if rerr != nil {
				return fmt.Errorf("mcp: build ipc request: %w", rerr)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+bearerToken)
			req.Header.Set("X-Ace-Session-ID", sessionID)

			resp, derr := client.Do(req)
			if derr != nil {
				return fmt.Errorf("mcp: ipc request failed: %w", derr)
			}
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			closeErr := resp.Body.Close()
			if readErr != nil {
				return errors.Join(fmt.Errorf("mcp: read ipc response: %w", readErr), closeErr)
			}
			if closeErr != nil {
				return fmt.Errorf("mcp: close ipc response: %w", closeErr)
			}
			if resp.StatusCode == http.StatusNoContent {
				// JSON-RPC notification acknowledged with no response frame.
			} else if resp.StatusCode >= 400 {
				return fmt.Errorf("mcp: ipc HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
			} else {
				trimmed := bytes.TrimRight(body, "\r\n")
				out := make([]byte, len(trimmed)+1)
				copy(out, trimmed)
				out[len(trimmed)] = '\n'
				if _, werr := w.Write(out); werr != nil {
					return fmt.Errorf("mcp: write proxied response: %w", werr)
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("mcp: read stdio input: %w", err)
		}
	}
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": msg,
		},
	}); err != nil {
		return
	}
}

// HandleRPC processes a single JSON-RPC 2.0 request for an already-authenticated session.
func (s *Server) HandleRPC(ctx context.Context, sessionID string, req RPCRequest) RPCResponse {
	resp, _ := s.HandleRPCMessage(ctx, sessionID, req)
	return resp
}

// HandleRPCMessage processes a single JSON-RPC 2.0 request or notification.
// It returns hasResp == false for valid JSON-RPC 2.0 notifications (len(req.ID) == 0).
func (s *Server) HandleRPCMessage(ctx context.Context, sessionID string, req RPCRequest) (RPCResponse, bool) {
	if req.JSONRPC != "2.0" {
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &RPCError{Code: -32600, Message: "invalid jsonrpc version; must be \"2.0\""},
		}, true
	}
	isNotification := len(bytes.TrimSpace(req.ID)) == 0
	if isNotification {
		return RPCResponse{}, false
	}
	rs := s.lookup(sessionID)
	if rs == nil {
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &RPCError{Code: -32001, Message: "unknown session"},
		}, true
	}

	switch req.Method {
	case "initialize":
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": ProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "ace", "version": "0.1.0"},
			},
		}, true
	case "ping":
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}, true
	case "tools/list":
		rs.state.mu.Lock()
		prof := rs.state.Profile
		rs.state.mu.Unlock()
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": ListTools(prof)},
		}, true
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return RPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &RPCError{Code: -32602, Message: "invalid tools/call params: " + err.Error()},
			}, true
		}
		res := s.callTool(ctx, rs.state, params.Name, params.Arguments)
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  res,
		}, true
	default:
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &RPCError{Code: -32601, Message: fmt.Sprintf("method %q not found", req.Method)},
		}, true
	}
}

// ListTools returns the lexicographically sorted tool schemas matching profile's preset and edit strategy.
func ListTools(profile config.ModelBehaviorProfile) []ToolDefinition {
	preset := profile.ToolPreset.Preset
	if preset == "" {
		preset = "standard"
	}
	readOnly := profile.EditStrategy.Mode == edit.ModeReadOnly

	tools := []ToolDefinition{
		{
			Name:        "ace_exec",
			Description: "Submit a build/test/capture command to ExecutionBackend without holding an ACP slot on detach.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"cmd":        map[string]any{"type": "string"},
					"backend":    map[string]any{"type": "string", "enum": []string{"default", "local", "offload"}},
					"lock_class": map[string]any{"type": "string"},
				},
				"required": []string{"cmd"},
			},
		},
		{
			Name:        "ace_read",
			Description: "Read a file authorized by Policy Broker (optionally formatted with line:hash4 prefixes).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string"},
					"mode": map[string]any{"type": "string", "enum": []string{"raw", "hashline"}},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        "ace_request_handoff",
			Description: "Request human intervention with 2-4 context-specific quick replies and an optional Read-Only verify probe.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":  map[string]any{"type": "string", "maxLength": MaxHandoffTitleRunes},
					"reason": map[string]any{"type": "string"},
					"commands": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"cmd":        map[string]any{"type": "string"},
								"host_hint":  map[string]any{"type": "string"},
								"copyable":   map[string]any{"type": "boolean"},
								"risk_badge": map[string]any{"type": "string", "enum": []string{"privileged_or_destructive", "standard"}},
							},
							"required": []string{"cmd"},
						},
					},
					"verify_probe": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"cmd":         map[string]any{"type": "string"},
							"backend":     map[string]any{"type": "string", "enum": []string{"default", "local", "offload"}},
							"lock_class":  map[string]any{"type": "string"},
							"timeout_sec": map[string]any{"type": "integer", "minimum": 1},
						},
						"required": []string{"cmd"},
					},
					"quick_replies": map[string]any{
						"type":     "array",
						"minItems": 2,
						"maxItems": 4,
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"id":               map[string]any{"type": "string"},
								"label":            map[string]any{"type": "string", "maxLength": MaxQuickReplyLabelRunes},
								"reply_text":       map[string]any{"type": "string"},
								"intent":           map[string]any{"type": "string", "enum": []string{"confirm", "error", "defer", "branch"}},
								"action_mode":      map[string]any{"type": "string", "enum": []string{"send", "prefill_input"}},
								"run_verify_probe": map[string]any{"type": "boolean"},
							},
							"required": []string{"id", "label", "reply_text", "intent", "action_mode"},
						},
					},
				},
				"required": []string{"title", "reason", "quick_replies"},
			},
		},
		{
			Name:        "ace_shell",
			Description: "Run a Policy-Broker-checked shell command in the session worktree.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"cmd": map[string]any{"type": "string"},
				},
				"required": []string{"cmd"},
			},
		},
	}

	if !readOnly {
		var editSchema map[string]any
		switch profile.EditStrategy.Mode {
		case edit.ModeHashline:
			editSchema = map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":        map[string]any{"type": "string"},
					"start_ref":   map[string]any{"type": "string"},
					"end_ref":     map[string]any{"type": "string"},
					"replacement": map[string]any{"type": "string"},
				},
				"required": []string{"path", "start_ref", "end_ref", "replacement"},
			}
		case edit.ModeV4AApplyPatch:
			editSchema = map[string]any{
				"type": "object",
				"properties": map[string]any{
					"patch": map[string]any{"type": "string"},
				},
				"required": []string{"patch"},
			}
		default:
			editSchema = map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":     map[string]any{"type": "string"},
					"old_text": map[string]any{"type": "string"},
					"new_text": map[string]any{"type": "string"},
				},
				"required": []string{"path", "old_text", "new_text"},
			}
		}
		tools = append(tools, ToolDefinition{
			Name:        "ace_edit",
			Description: "Edit file(s) using the profile's configured edit strategy with atomic writes and Policy Broker checks.",
			InputSchema: editSchema,
		})
	}
	if preset == "standard" {
		tools = append(tools, ToolDefinition{
			Name:        "ace_fact_append",
			Description: "Append a linted verified fact to <worktree>/.ace/facts.md and commit it under repo locks.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"entry": map[string]any{"type": "string"},
				},
				"required": []string{"entry"},
			},
		})
	}

	sort.Slice(tools, func(i, j int) bool {
		return tools[i].Name < tools[j].Name
	})
	return tools
}

func (s *Server) callTool(ctx context.Context, state *SessionState, name string, rawArgs json.RawMessage) CallToolResult {
	var rawOutput string
	var isErr bool

	switch name {
	case "ace_read":
		rawOutput, isErr = s.toolRead(state, rawArgs)
	case "ace_edit":
		rawOutput, isErr = s.toolEdit(ctx, state, rawArgs)
	case "ace_shell":
		rawOutput, isErr = s.toolShell(ctx, state, rawArgs)
	case "ace_exec":
		rawOutput, isErr = s.toolExec(ctx, state, rawArgs)
	case "ace_request_handoff":
		rawOutput, isErr = s.toolRequestHandoff(ctx, state, rawArgs)
	case "ace_fact_append":
		rawOutput, isErr = s.toolFactAppend(ctx, state, rawArgs)
	default:
		rawOutput, isErr = fmt.Sprintf("unknown tool %q", name), true
	}

	finalText, spillErr := s.spillAndTruncate(ctx, state, name, rawOutput)
	if spillErr != nil {
		return CallToolResult{
			Content: []ContentBlock{{Type: "text", Text: fmt.Sprintf("output persistence failed: %v", spillErr)}},
			IsError: true,
		}
	}
	return CallToolResult{
		Content: []ContentBlock{{Type: "text", Text: finalText}},
		IsError: isErr,
	}
}

func (s *Server) toolRead(state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Path string `json:"path"`
		Mode string `json:"mode"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}
	if strings.TrimSpace(args.Path) == "" {
		return "ace_read: path is required", true
	}
	switch args.Mode {
	case "", "raw", "hashline":
	default:
		return fmt.Sprintf("ace_read: invalid mode %q (want raw or hashline)", args.Mode), true
	}
	state.mu.Lock()
	pctx := state.Policy
	editMode := state.Profile.EditStrategy.Mode
	state.mu.Unlock()

	if err := s.policy.CheckPathAccess(pctx, args.Path, policy.AccessRead); err != nil {
		return err.Error(), true
	}
	canon, err := s.policy.ResolveCanonicalPath(pctx.WorktreePath, args.Path)
	if err != nil {
		return err.Error(), true
	}
	info, err := os.Lstat(canon)
	if err != nil {
		return fmt.Sprintf("ace_read: %v", err), true
	}
	if !info.Mode().IsRegular() {
		return fmt.Sprintf("ace_read: %q is not a regular file", args.Path), true
	}
	data, err := os.ReadFile(canon)
	if err != nil {
		return fmt.Sprintf("ace_read: %v", err), true
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return fmt.Sprintf("ace_read: binary or invalid UTF-8 file %q rejected", args.Path), true
	}
	content := string(data)
	mode := args.Mode
	if mode == "" && editMode == edit.ModeHashline {
		mode = "hashline"
	}
	if mode == "hashline" {
		return edit.FormatHashlines(content), false
	}
	return content, false
}

func (s *Server) toolEdit(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Path        string `json:"path"`
		StartRef    string `json:"start_ref"`
		EndRef      string `json:"end_ref"`
		Replacement string `json:"replacement"`
		OldText     string `json:"old_text"`
		NewText     string `json:"new_text"`
		Patch       string `json:"patch"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}

	// Serialize plan-gate check, disk mutation, and EditedFiles update per session.
	state.editMu.Lock()
	defer state.editMu.Unlock()

	state.mu.Lock()
	pctx := state.Policy
	prof := rsProfileCopy(state.Profile)
	planRecorded := state.PlanRecorded
	existingEdited := make(map[string]bool, len(state.EditedFiles))
	for k, v := range state.EditedFiles {
		existingEdited[k] = v
	}
	state.mu.Unlock()

	if prof.EditStrategy.Mode == edit.ModeReadOnly {
		return edit.ApplyReadOnly().Error(), true
	}
	if pctx.ConsecutiveGateFailures >= 3 {
		return fmt.Errorf("%w: %w", policy.ErrPolicyDenied, policy.ErrEditHardLocked).Error(), true
	}
	if pctx.Mode == "ask_plan" {
		return fmt.Errorf("%w: %w", policy.ErrPolicyDenied, policy.ErrReadOnlyMode).Error(), true
	}
	if pctx.ReplanRequired {
		return fmt.Errorf("%w: %w: output a revised <plan> before editing", policy.ErrPolicyDenied, policy.ErrReplanRequired).Error(), true
	}

	threshold := prof.WorkflowPolicy.RequirePlanAboveFiles
	maxLines := prof.EditStrategy.MaxSingleEditLines
	auth := func(p string) error {
		return s.policy.CheckPathAccess(pctx, p, policy.AccessWrite)
	}

	checkPlanGate := func(targets []string) error {
		if threshold <= 0 || planRecorded {
			return nil
		}
		projected := len(existingEdited)
		seen := make(map[string]bool, len(targets))
		for _, t := range targets {
			canon, err := s.policy.ResolveCanonicalPath(pctx.WorktreePath, t)
			if err != nil {
				return err
			}
			if !existingEdited[canon] && !seen[canon] {
				seen[canon] = true
				projected++
			}
		}
		if projected >= threshold {
			return fmt.Errorf("plan required: editing %d distinct files reaches require_plan_above_files=%d; emit a concise <plan> first", projected, threshold)
		}
		return nil
	}

	recordEdited := func(targets []string) {
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.EditedFiles == nil {
			state.EditedFiles = make(map[string]bool)
		}
		for _, t := range targets {
			canon, err := s.policy.ResolveCanonicalPath(pctx.WorktreePath, t)
			if err != nil {
				continue
			}
			state.EditedFiles[canon] = true
		}
	}

	withLock := func(fn func() error) error {
		if pctx.WorktreePath != "" {
			return gitlock.WithWorktreeLock(ctx, pctx.WorktreePath, fn)
		}
		return fn()
	}

	switch prof.EditStrategy.Mode {
	case edit.ModeHashline:
		if strings.TrimSpace(args.Path) == "" {
			return "ace_edit(hashline): path is required", true
		}
		if err := checkPlanGate([]string{args.Path}); err != nil {
			return err.Error(), true
		}
		canon, err := s.policy.ResolveCanonicalPath(pctx.WorktreePath, args.Path)
		if err != nil {
			return err.Error(), true
		}
		if err := withLock(func() error {
			_, eerr := edit.ApplyHashlineFile(canon, args.StartRef, args.EndRef, args.Replacement, maxLines, auth)
			return eerr
		}); err != nil {
			return err.Error(), true
		}
		recordEdited([]string{args.Path})
		return fmt.Sprintf("edited %s (hashline)", args.Path), false

	case edit.ModeV4AApplyPatch:
		if strings.TrimSpace(args.Patch) == "" {
			return "ace_edit(v4a_apply_patch): patch is required", true
		}
		targets, err := edit.ExtractV4APatchPaths(args.Patch)
		if err != nil {
			return err.Error(), true
		}
		if err := checkPlanGate(targets); err != nil {
			return err.Error(), true
		}
		var touched []string
		if err := withLock(func() error {
			var eerr error
			touched, eerr = edit.ApplyV4APatch(pctx.WorktreePath, args.Patch, maxLines, auth)
			return eerr
		}); err != nil {
			return err.Error(), true
		}
		recordEdited(touched)
		return fmt.Sprintf("applied v4a patch to %d file(s): %s", len(touched), strings.Join(touched, ", ")), false

	default:
		// fuzzy_4stage or acp_native fallback.
		if strings.TrimSpace(args.Path) == "" {
			return "ace_edit: path is required", true
		}
		if err := checkPlanGate([]string{args.Path}); err != nil {
			return err.Error(), true
		}
		canon, err := s.policy.ResolveCanonicalPath(pctx.WorktreePath, args.Path)
		if err != nil {
			return err.Error(), true
		}
		var stage int
		if err := withLock(func() error {
			var eerr error
			_, stage, eerr = edit.ApplyFuzzy4StageFile(canon, args.OldText, args.NewText, maxLines, auth)
			return eerr
		}); err != nil {
			return err.Error(), true
		}
		recordEdited([]string{args.Path})
		return fmt.Sprintf("edited %s (stage %d)", args.Path, stage), false
	}
}

func (s *Server) toolShell(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Cmd string `json:"cmd"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}
	state.mu.Lock()
	pctx := state.Policy
	state.mu.Unlock()

	if err := s.policy.CheckShellCommand(pctx, args.Cmd); err != nil {
		return err.Error(), true
	}

	runCtx, cancel := context.WithTimeout(ctx, s.shellTimeout)
	defer cancel()

	proc := exec.CommandContext(runCtx, "sh", "-c", args.Cmd)
	proc.Dir = pctx.WorktreePath
	proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	proc.Cancel = func() error {
		if proc.Process == nil {
			return nil
		}
		err := syscall.Kill(-proc.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	proc.WaitDelay = 500 * time.Millisecond

	var combined bytes.Buffer
	proc.Stdout = &combined
	proc.Stderr = &combined
	runErr := proc.Run()
	out := combined.String()
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			return fmt.Sprintf("[exit %d]\n%s", exitErr.ExitCode(), out), true
		}
		return fmt.Sprintf("ace_shell: %v\n%s", runErr, out), true
	}
	return out, false
}

func validateBackendAndLockClass(backend, lockClass string) (string, string, error) {
	b := backend
	if b == "" {
		b = "default"
	}
	switch b {
	case "default", "local", "offload":
	default:
		return "", "", fmt.Errorf("invalid backend %q (want default, local, or offload)", backend)
	}
	lc := lockClass
	if lc == "" {
		lc = "light"
	}
	switch lc {
	case "light", "heavy":
	default:
		if dev, ok := strings.CutPrefix(lc, "device:"); !ok || strings.TrimSpace(dev) == "" {
			return "", "", fmt.Errorf("invalid lock_class %q (want light, heavy, or device:<name>)", lockClass)
		}
	}
	return b, lc, nil
}

func (s *Server) toolExec(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Cmd       string `json:"cmd"`
		Backend   string `json:"backend"`
		LockClass string `json:"lock_class"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}
	if strings.TrimSpace(args.Cmd) == "" {
		return "ace_exec: cmd is required", true
	}
	backend, lockClass, verr := validateBackendAndLockClass(args.Backend, args.LockClass)
	if verr != nil {
		return "ace_exec: " + verr.Error(), true
	}

	state.mu.Lock()
	pctx := state.Policy
	state.mu.Unlock()

	if err := s.policy.CheckShellCommand(pctx, args.Cmd); err != nil {
		return err.Error(), true
	}
	if s.exec == nil {
		return "ace_exec: execution backend unavailable", true
	}

	res, err := s.exec.SubmitOrRun(ctx, ExecRequest{
		SessionID:    pctx.SessionID,
		WorktreePath: pctx.WorktreePath,
		Cmd:          args.Cmd,
		Backend:      backend,
		LockClass:    lockClass,
	})
	if err != nil {
		return fmt.Sprintf("ace_exec: %v", err), true
	}
	if res.Status == "detached_queued" || res.Status == "detached_running" {
		b, merr := json.Marshal(map[string]string{
			"status": res.Status,
			"job_id": res.JobID,
		})
		if merr != nil {
			return fmt.Sprintf("ace_exec: marshal detached result: %v", merr), true
		}
		return string(b), false
	}
	if res.Status != "passed" {
		if res.Output == "" {
			return fmt.Sprintf("[status %s exit %d]", res.Status, res.ExitCode), true
		}
		return res.Output, true
	}
	return res.Output, false
}

// ClassifyCommandRisk server-side classifies a human-facing handoff command.
// Any client-supplied risk_badge is always ignored.
func ClassifyCommandRisk(cmd string) string {
	lower := strings.ToLower(cmd)
	if strings.Contains(lower, "| sh") || strings.Contains(lower, "| bash") ||
		strings.Contains(lower, "| zsh") || strings.Contains(lower, "| dash") ||
		strings.Contains(lower, "| sudo") || strings.Contains(lower, "|sh") ||
		strings.Contains(lower, "|bash") || strings.Contains(lower, "|zsh") ||
		strings.Contains(lower, "|dash") || strings.Contains(lower, "|sudo") {
		return "privileged_or_destructive"
	}
	for _, tok := range strings.Fields(lower) {
		clean := strings.Trim(tok, ";&|()\"'")
		if idx := strings.LastIndexByte(clean, '/'); idx >= 0 {
			clean = clean[idx+1:]
		}
		switch clean {
		case "sudo", "su", "pkexec", "doas", "run0", "rm", "rmdir", "dd",
			"reboot", "shutdown", "poweroff", "systemctl", "chmod", "chown", "mount", "umount":
			return "privileged_or_destructive"
		default:
			if strings.HasPrefix(clean, "mkfs") {
				return "privileged_or_destructive"
			}
		}
	}
	return "standard"
}

func (s *Server) toolRequestHandoff(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Title        string           `json:"title"`
		Reason       string           `json:"reason"`
		Commands     []HandoffCommand `json:"commands"`
		VerifyProbe  *VerifyProbe     `json:"verify_probe"`
		QuickReplies []QuickReply     `json:"quick_replies"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}

	title := strings.TrimSpace(args.Title)
	if title == "" {
		return "ace_request_handoff: title is required", true
	}
	if utf8.RuneCountInString(title) > MaxHandoffTitleRunes {
		return fmt.Sprintf("ace_request_handoff: title exceeds %d runes", MaxHandoffTitleRunes), true
	}
	if strings.TrimSpace(args.Reason) == "" {
		return "ace_request_handoff: reason is required", true
	}
	if len(args.QuickReplies) < 2 || len(args.QuickReplies) > 4 {
		return fmt.Sprintf("ace_request_handoff: quick_replies count must be 2..4, got %d", len(args.QuickReplies)), true
	}

	seenReplyID := make(map[string]bool, len(args.QuickReplies))
	for i, qr := range args.QuickReplies {
		if strings.TrimSpace(qr.ID) == "" {
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].id is empty", i), true
		}
		if seenReplyID[qr.ID] {
			return fmt.Sprintf("ace_request_handoff: duplicate quick_replies id %q", qr.ID), true
		}
		seenReplyID[qr.ID] = true

		if strings.TrimSpace(qr.Label) == "" {
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].label must not be blank", i), true
		}
		labelLen := utf8.RuneCountInString(qr.Label)
		if labelLen < 1 || labelLen > MaxQuickReplyLabelRunes {
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].label length %d must be 1..%d runes", i, labelLen, MaxQuickReplyLabelRunes), true
		}
		if strings.TrimSpace(qr.ReplyText) == "" {
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].reply_text is empty", i), true
		}
		switch qr.Intent {
		case "confirm", "error", "defer", "branch":
		default:
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].intent %q invalid", i, qr.Intent), true
		}
		switch qr.ActionMode {
		case "send", "prefill_input":
		default:
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].action_mode %q invalid", i, qr.ActionMode), true
		}
		if qr.RunVerifyProbe && (qr.Intent != "confirm" || qr.ActionMode != "send") {
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].run_verify_probe allowed only when intent==\"confirm\" and action_mode==\"send\"", i), true
		}
		if qr.RunVerifyProbe && args.VerifyProbe == nil {
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].run_verify_probe requires verify_probe", i), true
		}
	}

	// Validate commands non-empty and always overwrite risk_badge server-side.
	commands := make([]HandoffCommand, len(args.Commands))
	for i, c := range args.Commands {
		if strings.TrimSpace(c.Cmd) == "" {
			return fmt.Sprintf("ace_request_handoff: commands[%d].cmd is required", i), true
		}
		c.RiskBadge = ClassifyCommandRisk(c.Cmd)
		commands[i] = c
	}

	state.mu.Lock()
	pctx := state.Policy
	turnSeq := state.TurnSeq
	state.mu.Unlock()

	// Policy Broker Check #1: validate verify_probe fields and cmd BEFORE inserting any handoff_cards row.
	if args.VerifyProbe != nil {
		if strings.TrimSpace(args.VerifyProbe.Cmd) == "" {
			return "ace_request_handoff: verify_probe.cmd is required", true
		}
		if _, _, verr := validateBackendAndLockClass(args.VerifyProbe.Backend, args.VerifyProbe.LockClass); verr != nil {
			return "ace_request_handoff: verify_probe " + verr.Error(), true
		}
		if args.VerifyProbe.TimeoutSec <= 0 {
			return "ace_request_handoff: verify_probe.timeout_sec must be > 0", true
		}
		if _, err := s.policy.ValidateReadOnlyProbe(pctx, args.VerifyProbe.Cmd); err != nil {
			return fmt.Sprintf("ace_request_handoff: verify_probe rejected by policy: %v", err), true
		}
	}

	cardID := ulid.Make().String()
	card := HandoffCardPayload{
		CardID:       cardID,
		Title:        title,
		Reason:       args.Reason,
		Commands:     commands,
		VerifyProbe:  args.VerifyProbe,
		QuickReplies: args.QuickReplies,
	}
	cardJSONBytes, err := json.Marshal(card)
	if err != nil {
		return fmt.Sprintf("ace_request_handoff: marshal card: %v", err), true
	}
	cardJSON := string(cardJSONBytes)
	nowUnix := s.clock.Now().Unix()

	var seq int64
	if s.db != nil {
		tx, err := s.db.Writer().BeginTx(ctx, nil)
		if err != nil {
			return fmt.Sprintf("ace_request_handoff: begin tx: %v", err), true
		}
		rollback := func(primary error) (string, bool) {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				return fmt.Sprintf("ace_request_handoff: %v (rollback: %v)", primary, rerr), true
			}
			return fmt.Sprintf("ace_request_handoff: %v", primary), true
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO handoff_cards(id, session_id, status, card_json, created_at)
			VALUES (?, ?, 'pending', ?, ?);`,
			cardID, pctx.SessionID, cardJSON, nowUnix,
		); err != nil {
			return rollback(fmt.Errorf("insert handoff_card: %w", err))
		}
		seq, err = s.db.InsertEventTx(ctx, tx, db.EventRecord{
			SessionID:   pctx.SessionID,
			TurnSeq:     turnSeq,
			Layer:       1,
			Kind:        "handoff_card",
			SummaryText: title,
			PayloadJSON: &cardJSON,
			CreatedAt:   nowUnix,
		})
		if err != nil {
			return rollback(fmt.Errorf("insert event: %w", err))
		}
		if err := tx.Commit(); err != nil {
			return fmt.Sprintf("ace_request_handoff: commit tx: %v", err), true
		}
	}

	if s.events != nil {
		s.events.Publish(EventNotification{
			Seq:       seq,
			SessionID: pctx.SessionID,
			TurnSeq:   turnSeq,
			Kind:      "handoff_card",
			Summary:   title,
			Payload:   cardJSON,
		})
	}

	respBytes, err := json.Marshal(map[string]any{
		"card_id":  cardID,
		"status":   "pending",
		"commands": commands,
	})
	if err != nil {
		return fmt.Sprintf("ace_request_handoff: marshal response: %v", err), true
	}
	return string(respBytes), false
}

func (s *Server) toolFactAppend(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Entry string `json:"entry"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}
	state.mu.Lock()
	pctx := state.Policy
	state.mu.Unlock()

	if pctx.PrimaryProjectID == nil || *pctx.PrimaryProjectID == "" {
		return "ace_fact_append: refused on Projectless General session (no git repository)", true
	}
	kopts := s.knowledgeOpts
	if kopts.Clock == nil {
		kopts.Clock = s.clock
	}
	sha, err := knowledge.AppendFact(ctx, pctx.WorktreePath, args.Entry, kopts)
	if err != nil {
		return fmt.Sprintf("ace_fact_append: %v", err), true
	}
	b, merr := json.Marshal(map[string]string{
		"commit_sha": sha,
		"path":       knowledge.FactsFileRelPath,
	})
	if merr != nil {
		return fmt.Sprintf("ace_fact_append: marshal result: %v", merr), true
	}
	return string(b), false
}

func (s *Server) spillAndTruncate(ctx context.Context, state *SessionState, toolName, rawOut string) (string, error) {
	state.mu.Lock()
	sessionID := state.Policy.SessionID
	turnSeq := state.TurnSeq
	maxLines := state.Profile.ToolPreset.ToolOutputMaxLines
	state.mu.Unlock()

	var blobSHA string
	nowUnix := s.clock.Now().Unix()
	if len(rawOut) > blobs.ZstdThresholdBytes {
		if s.blobs == nil {
			return "", errors.New("mcp: blob store required to spill tool output > 16 KiB")
		}
		rec, err := s.blobs.PutBytes(ctx, []byte(rawOut), "text/plain")
		if err != nil {
			return "", fmt.Errorf("spill blob: %w", err)
		}
		if s.db != nil {
			if err := s.db.RecordAttachment(ctx, rec, nowUnix); err != nil {
				return "", fmt.Errorf("record attachment: %w", err)
			}
		}
		blobSHA = rec.SHA256
	}

	result := truncateOutput(rawOut, maxLines, blobSHA)

	if s.db != nil && blobSHA != "" {
		summary := truncateUTF8Bytes(fmt.Sprintf("%s output (%d bytes)", toolName, len(rawOut)), db.MaxEventSummaryBytes)
		shaCopy := blobSHA
		if _, err := s.db.InsertEvent(ctx, db.EventRecord{
			SessionID:         sessionID,
			TurnSeq:           turnSeq,
			Layer:             2,
			Kind:              "tool_group",
			SummaryText:       summary,
			PayloadBlobSHA256: &shaCopy,
			CreatedAt:         nowUnix,
		}); err != nil {
			return "", fmt.Errorf("insert tool spill event: %w", err)
		}
	}
	return result, nil
}

func truncateOutput(rawOut string, maxLines int, blobSHA string) string {
	if rawOut == "" {
		return ""
	}
	lines := strings.Split(rawOut, "\n")
	if strings.HasSuffix(rawOut, "\n") && len(lines) > 0 {
		lines = lines[:len(lines)-1]
	}
	omitted := 0
	joined := rawOut
	if maxLines > 0 && len(lines) > maxLines {
		headCount := maxLines / 2
		tailCount := maxLines - headCount
		omitted = len(lines) - headCount - tailCount
		banner := formatTruncationBanner(omitted, len(rawOut), blobSHA)
		out := make([]string, 0, headCount+1+tailCount)
		out = append(out, lines[:headCount]...)
		out = append(out, banner)
		out = append(out, lines[len(lines)-tailCount:]...)
		joined = strings.Join(out, "\n")
	}
	if len(joined) > blobs.ZstdThresholdBytes {
		banner := formatTruncationBanner(omitted, len(rawOut), blobSHA)
		budget := blobs.ZstdThresholdBytes - len(banner) - 2
		if budget < 0 {
			budget = 0
		}
		headBudget := budget / 2
		tailBudget := budget - headBudget
		head := truncateUTF8Bytes(joined, headBudget)
		tail := suffixUTF8Bytes(joined, tailBudget)
		return head + "\n" + banner + "\n" + tail
	}
	return joined
}

func formatTruncationBanner(omittedLines, totalBytes int, blobSHA string) string {
	if blobSHA != "" {
		return fmt.Sprintf("[Truncated %d lines (%d bytes); full output stored in cas:sha256:%s]", omittedLines, totalBytes, blobSHA)
	}
	return fmt.Sprintf("[Truncated %d lines (%d bytes)]", omittedLines, totalBytes)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func suffixUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func decodeStrictArgs(raw json.RawMessage, dst any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("missing tool arguments")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid tool arguments: %w", err)
	}
	return nil
}

func rsProfileCopy(p config.ModelBehaviorProfile) config.ModelBehaviorProfile {
	return p
}
