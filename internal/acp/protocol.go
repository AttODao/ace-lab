// Package acp implements the real ACP JSON-RPC 2.0 subprocess client, --add-dir hooks,
// sidecar-locked mid-turn steer, append-only state deltas, middleware chain, Stage 1 pruning,
// activity watchdog, LRU/idle reaper, and bounded process-group teardown.
package acp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/AttODao/ace-lab/internal/config"
)

const (
	// JSONRPCVersion is the ACP wire protocol version.
	JSONRPCVersion = "2.0"
	// ProtocolVersion is the ACP initialize protocolVersion integer.
	ProtocolVersion = 1
	// ClientName identifies ace-lab in ACP initialize clientInfo.
	ClientName = "ace-lab"
	// ClientVersion identifies the ace-lab version in ACP initialize clientInfo.
	ClientVersion = "0.1.0"
	// DefaultMCPServerName is the built-in MCP server name registered in session/new.
	DefaultMCPServerName = "ace"
)

// Sentinel errors returned by ACP runtime components.
var (
	ErrWorkerClosed      = errors.New("acp: worker closed")
	ErrWorkerCrashed     = errors.New("acp: worker crashed")
	ErrEmptySuccess      = errors.New("acp: empty SUCCESS response (0 text, 0 tool calls)")
	ErrInlineAPIError    = errors.New("acp: inline upstream API error detected")
	ErrActivityTimeout   = errors.New("acp: activity timeout")
	ErrSessionNotFound   = errors.New("acp: session not found")
	ErrInvalidWireFrame  = errors.New("acp: invalid JSON-RPC wire frame")
	ErrMiddlewareFailed  = errors.New("acp: middleware failed")
	ErrForkUnsupported   = errors.New("acp: engine does not support session/fork")
	ErrAlreadyRunning    = errors.New("acp: session already has an active turn")
	ErrLeaderLockHeld    = errors.New("acp: leader.lock already held by another daemon")
	ErrProtocolError     = errors.New("acp: JSON-RPC protocol error")
	ErrRetryLimitReached = errors.New("acp: turn failed after maximum 1 retry")
)

// RPCError represents a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("%s (%d): %s", ErrProtocolError.Error(), e.Code, e.Message)
}

func (e *RPCError) Unwrap() error { return ErrProtocolError }

// WireMessage represents a generic JSON-RPC 2.0 request, notification, or response frame.
// For notifications (such as session/cancel), ID MUST be empty so "id" is omitted on the wire.
type WireMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// ClientInfo is sent inside ACP initialize params.
type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// InitializeParams is the wire payload of ACP initialize.
type InitializeParams struct {
	ProtocolVersion    int            `json:"protocolVersion"`
	ClientCapabilities map[string]any `json:"clientCapabilities"`
	ClientInfo         ClientInfo     `json:"clientInfo"`
}

// PromptCapabilities describes optional multimodal prompt block support reported by initialize.
type PromptCapabilities struct {
	Image           bool `json:"image"`
	Audio           bool `json:"audio"`
	EmbeddedContext bool `json:"embeddedContext"`
}

// AgentCapabilities summarizes parsed capabilities returned from ACP initialize.
type AgentCapabilities struct {
	SystemPromptAppend bool
	Prompt             PromptCapabilities
}

// InitializeResult matches the ACP initialize result schema.
type InitializeResult struct {
	ProtocolVersion   int `json:"protocolVersion"`
	AgentCapabilities struct {
		PromptCapabilities PromptCapabilities `json:"promptCapabilities"`
		Meta               struct {
			Antigravity struct {
				SystemPrompt struct {
					Append bool `json:"append"`
				} `json:"systemPrompt"`
			} `json:"antigravity"`
		} `json:"_meta"`
	} `json:"agentCapabilities"`
}

// ParsedCapabilities extracts normalized capability flags from InitializeResult.
func (r InitializeResult) ParsedCapabilities() AgentCapabilities {
	return AgentCapabilities{
		SystemPromptAppend: r.AgentCapabilities.Meta.Antigravity.SystemPrompt.Append,
		Prompt:             r.AgentCapabilities.PromptCapabilities,
	}
}

// EnvPair is a deterministic {name, value} env entry for stdio MCP servers.
type EnvPair struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// MCPServerSpec is the ACP stdio mcpServers wire representation (never HTTP URLs).
type MCPServerSpec struct {
	Name    string    `json:"name"`
	Command string    `json:"command"`
	Args    []string  `json:"args"`
	Env     []EnvPair `json:"env"`
}

// CanonicalizeMCPServers returns a deep copy sorted lexicographically by server Name,
// with each server's Env array sorted lexicographically by EnvPair.Name.
func CanonicalizeMCPServers(servers []MCPServerSpec) []MCPServerSpec {
	out := make([]MCPServerSpec, len(servers))
	for i, s := range servers {
		argsCopy := make([]string, len(s.Args))
		copy(argsCopy, s.Args)
		envCopy := make([]EnvPair, len(s.Env))
		copy(envCopy, s.Env)
		sort.Slice(envCopy, func(a, b int) bool {
			if envCopy[a].Name != envCopy[b].Name {
				return envCopy[a].Name < envCopy[b].Name
			}
			return envCopy[a].Value < envCopy[b].Value
		})
		out[i] = MCPServerSpec{
			Name:    s.Name,
			Command: s.Command,
			Args:    argsCopy,
			Env:     envCopy,
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// BuildBuiltinMCPServer constructs the standard built-in "ace" stdio MCP server entry.
func BuildBuiltinMCPServer(command, sessionID, ipcSock, ipcToken, steerDir string) MCPServerSpec {
	if strings.TrimSpace(command) == "" {
		command = "ace-lab"
	}
	env := []EnvPair{
		{Name: "ACE_LAB_IPC_SOCK", Value: ipcSock},
		{Name: "ACE_LAB_IPC_TOKEN", Value: ipcToken},
		{Name: "ACE_LAB_SESSION_ID", Value: sessionID},
		{Name: "ACE_LAB_STEER_DIR", Value: steerDir},
	}
	sort.Slice(env, func(i, j int) bool { return env[i].Name < env[j].Name })
	return MCPServerSpec{
		Name:    DefaultMCPServerName,
		Command: command,
		Args:    []string{"ctl", "mcp-stdio", "--session", sessionID},
		Env:     env,
	}
}

// ComputeFrozenPrefixSHA256 computes the bare 64-char lowercase hex SHA-256 of
// staticPrefix + "\x00" + canonicalToolAndServerNamesJSON.
func ComputeFrozenPrefixSHA256(staticPrefix string, servers []MCPServerSpec, toolNames []string) (string, error) {
	sortedServers := CanonicalizeMCPServers(servers)
	serverNames := make([]string, len(sortedServers))
	for i, s := range sortedServers {
		serverNames[i] = s.Name
	}
	sortedTools := append([]string(nil), toolNames...)
	sort.Strings(sortedTools)

	canonJSON, err := json.Marshal(struct {
		MCPServers []string `json:"mcp_servers"`
		Tools      []string `json:"tools"`
	}{
		MCPServers: serverNames,
		Tools:      sortedTools,
	})
	if err != nil {
		return "", fmt.Errorf("acp: marshal frozen prefix metadata: %w", err)
	}
	h := sha256.New()
	h.Write([]byte(staticPrefix))
	h.Write([]byte{0})
	h.Write(canonJSON)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SessionNewParams is the wire payload of ACP session/new.
type SessionNewParams struct {
	Cwd        string          `json:"cwd"`
	MCPServers []MCPServerSpec `json:"mcpServers"`
	Meta       map[string]any  `json:"_meta,omitempty"`
}

// BuildSystemPromptMeta returns the _meta object carrying the frozen static prefix append.
func BuildSystemPromptMeta(staticPrefix string) map[string]any {
	if staticPrefix == "" {
		return nil
	}
	return map[string]any{
		"antigravity": map[string]any{
			"systemPrompt": map[string]any{
				"append": staticPrefix,
			},
		},
	}
}

// SessionLoadParams is the wire payload of ACP session/load.
type SessionLoadParams struct {
	SessionID  string          `json:"sessionId"`
	Cwd        string          `json:"cwd"`
	MCPServers []MCPServerSpec `json:"mcpServers"`
	Meta       map[string]any  `json:"_meta,omitempty"`
}

// SessionForkParams is the wire payload of ACP session/fork (cwd and mcpServers mandatory).
type SessionForkParams struct {
	SessionID  string          `json:"sessionId"`
	Cwd        string          `json:"cwd"`
	MCPServers []MCPServerSpec `json:"mcpServers"`
}

// SessionIDResult is returned by session/new, session/load, and session/fork.
type SessionIDResult struct {
	SessionID string `json:"sessionId"`
}

// PromptContentBlock represents one text or base64 image block in session/prompt.
type PromptContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
}

// SessionPromptParams is the wire payload of ACP session/prompt.
type SessionPromptParams struct {
	SessionID string               `json:"sessionId"`
	Prompt    []PromptContentBlock `json:"prompt"`
}

// SessionPromptResult captures the response of ACP session/prompt.
type SessionPromptResult struct {
	StopReason string `json:"stopReason,omitempty"`
	Text       string `json:"text,omitempty"`
	ToolCalls  int    `json:"toolCalls,omitempty"`
}

// SessionCancelParams is the wire payload of the session/cancel notification (no id field).
type SessionCancelParams struct {
	SessionID string `json:"sessionId"`
}

// UpdateEvent represents a parsed session/update notification payload.
type UpdateEvent struct {
	SessionID string          `json:"sessionId"`
	Kind      string          `json:"kind,omitempty"`
	Ready     string          `json:"ready,omitempty"`
	Text      string          `json:"text,omitempty"`
	Reasoning string          `json:"reasoning,omitempty"`
	ToolName  string          `json:"toolName,omitempty"`
	Raw       json.RawMessage `json:"-"`
}

// PermissionOption describes one selectable option inside session/request_permission.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name,omitempty"`
	Kind     string `json:"kind,omitempty"`
}

// PermissionRequest matches session/request_permission params from the ACP engine.
type PermissionRequest struct {
	SessionID string             `json:"sessionId"`
	ToolName  string             `json:"toolName,omitempty"`
	Options   []PermissionOption `json:"options"`
}

// PermissionResponse is the wire reply to session/request_permission.
type PermissionResponse struct {
	Outcome struct {
		Outcome  string `json:"outcome"`
		OptionID string `json:"optionId"`
	} `json:"outcome"`
}

// QuestionItem represents a single question inside session/questions.
type QuestionItem struct {
	ID      string   `json:"id"`
	Prompt  string   `json:"prompt"`
	Options []string `json:"options,omitempty"`
	Default string   `json:"default,omitempty"`
}

// QuestionsRequest matches session/questions params from the ACP engine.
type QuestionsRequest struct {
	SessionID string         `json:"sessionId"`
	Questions []QuestionItem `json:"questions"`
}

// QuestionsResponse is the wire reply to session/questions.
type QuestionsResponse struct {
	Answers map[string]string `json:"answers"`
}

// PassthroughPayload is the Layer B engine-owned config file written for passthrough auditing.
type PassthroughPayload struct {
	ReasoningTraceMode             string `json:"reasoning_trace_mode"`
	CacheHintMode                  string `json:"cache_hint_mode"`
	ForceToolChoiceAuto            bool   `json:"force_tool_choice_auto"`
	DisableNativeTools             bool   `json:"disable_native_tools"`
	EngineSupportsNativeToolDisabl bool   `json:"engine_supports_native_tool_disable"`
}

// RenderedPassthrough holds the rendered Layer B env vars, optional config path, and payload.
type RenderedPassthrough struct {
	ConfigPath string
	Env        []EnvPair
	Payload    PassthroughPayload
}

// RenderPassthrough writes Layer B engine_passthrough JSON atomically and returns deterministic
// child env vars for the ACP subprocess.
func RenderPassthrough(spec config.EngineSpec, profile config.ModelBehaviorProfile, runtimeDir, sessionID string) (RenderedPassthrough, error) {
	defaultPath := ""
	if strings.TrimSpace(runtimeDir) != "" && strings.TrimSpace(sessionID) != "" {
		safeSID := SanitizeSessionID(sessionID)
		defaultPath = filepath.Join(runtimeDir, "passthrough", safeSID+".json")
	}
	return renderPassthroughWithDefaultPath(spec, profile, defaultPath)
}

func renderPassthroughWithDefaultPath(spec config.EngineSpec, profile config.ModelBehaviorProfile, defaultCfgPath string) (RenderedPassthrough, error) {
	payload := PassthroughPayload{
		ReasoningTraceMode:             profile.EnginePassthrough.ReasoningTraceMode,
		CacheHintMode:                  profile.EnginePassthrough.CacheHintMode,
		ForceToolChoiceAuto:            profile.EnginePassthrough.ForceToolChoiceAuto,
		DisableNativeTools:             profile.EnginePassthrough.DisableNativeTools,
		EngineSupportsNativeToolDisabl: spec.SupportsNativeToolDisable,
	}
	cfgPath := strings.TrimSpace(spec.PassthroughConfigPath)
	if cfgPath == "" {
		cfgPath = strings.TrimSpace(defaultCfgPath)
	}
	if cfgPath != "" {
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
			return RenderedPassthrough{}, fmt.Errorf("acp: mkdir passthrough parent: %w", err)
		}
		data, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			return RenderedPassthrough{}, fmt.Errorf("acp: marshal passthrough config: %w", err)
		}
		data = append(data, '\n')
		if err := writeFileAtomic0600(cfgPath, data); err != nil {
			return RenderedPassthrough{}, fmt.Errorf("acp: write passthrough config: %w", err)
		}
	}
	env := []EnvPair{
		{Name: "ACE_PASSTHROUGH_CACHE_HINT_MODE", Value: payload.CacheHintMode},
		{Name: "ACE_PASSTHROUGH_DISABLE_NATIVE_TOOLS", Value: fmt.Sprintf("%t", payload.DisableNativeTools)},
		{Name: "ACE_PASSTHROUGH_FORCE_TOOL_CHOICE_AUTO", Value: fmt.Sprintf("%t", payload.ForceToolChoiceAuto)},
		{Name: "ACE_PASSTHROUGH_REASONING_TRACE_MODE", Value: payload.ReasoningTraceMode},
	}
	if cfgPath != "" {
		env = append(env, EnvPair{Name: "ACE_LAB_PASSTHROUGH_CONFIG", Value: cfgPath})
	}
	sort.Slice(env, func(i, j int) bool { return env[i].Name < env[j].Name })
	return RenderedPassthrough{
		ConfigPath: cfgPath,
		Env:        env,
		Payload:    payload,
	}, nil
}

// EngineAuditReport captures the result of auditing Layer B passthrough alignment.
type EngineAuditReport struct {
	Command               string   `json:"command"`
	ReasoningTraceMode    string   `json:"reasoning_trace_mode"`
	CacheHintMode         string   `json:"cache_hint_mode"`
	ForceToolChoiceAuto   bool     `json:"force_tool_choice_auto"`
	DisableNativeTools    bool     `json:"disable_native_tools"`
	PassthroughConfigPath string   `json:"passthrough_config_path,omitempty"`
	Warnings              []string `json:"warnings,omitempty"`
	Passed                bool     `json:"passed"`
}

// AuditEnginePassthrough checks Layer B passthrough compatibility between spec and profile.
func AuditEnginePassthrough(spec config.EngineSpec, profile config.ModelBehaviorProfile) EngineAuditReport {
	rep := EngineAuditReport{
		Command:               spec.Command,
		ReasoningTraceMode:    profile.EnginePassthrough.ReasoningTraceMode,
		CacheHintMode:         profile.EnginePassthrough.CacheHintMode,
		ForceToolChoiceAuto:   profile.EnginePassthrough.ForceToolChoiceAuto,
		DisableNativeTools:    profile.EnginePassthrough.DisableNativeTools,
		PassthroughConfigPath: spec.PassthroughConfigPath,
		Passed:                true,
	}
	if strings.TrimSpace(spec.Command) == "" {
		rep.Passed = false
		rep.Warnings = append(rep.Warnings, "engine command is empty")
	}
	if profile.EnginePassthrough.DisableNativeTools && !spec.SupportsNativeToolDisable {
		rep.Warnings = append(rep.Warnings, "profile requests disable_native_tools but engine supports_native_tool_disable=false; rely on PreToolUse hook and MCP policy broker")
	}
	if (spec.NativeShellDenyFatal || profile.ToolPreset.NativeShellDenyFatal) && !spec.SupportsPreToolUseHook {
		rep.Warnings = append(rep.Warnings, "engine/profile has native_shell_deny_fatal=true without supports_pre_tool_use_hook=true")
	}
	return rep
}

func writeFileAtomic0600(path string, data []byte) (retErr error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".ace-acp-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	closed := false
	renamed := false
	defer func() {
		if !closed {
			if cerr := f.Close(); cerr != nil {
				retErr = errors.Join(retErr, cerr)
			}
		}
		if !renamed {
			if rerr := os.Remove(tmpPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				retErr = errors.Join(retErr, rerr)
			}
		}
	}()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		closed = true
		return err
	}
	closed = true
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	renamed = true
	return nil
}
