// Package acp implements the real ACP JSON-RPC 2.0 subprocess client, --add-dir hooks,
// sidecar-locked mid-turn steer, append-only state deltas, middleware chain, Stage 1 pruning,
// activity watchdog, LRU/idle reaper, and bounded process-group teardown.
package acp

import (
	"bytes"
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
	// SwarmMCPServerName is the isolated built-in MCP server name registered for Swarm
	// worker sessions so concurrent agy-acp workers do not clobber the shared
	// <appDataDir>/mcp/ace/*.json server definition file.
	SwarmMCPServerName = "ace-swarm"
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
	ErrModelMismatch     = errors.New("acp: session/set_model active model mismatch")
	ErrMiddlewareFailed  = errors.New("acp: middleware failed")
	ErrForkUnsupported   = errors.New("acp: engine does not support session/fork")
	ErrAlreadyRunning    = errors.New("acp: session already has an active turn")
	ErrLeaderLockHeld    = errors.New("acp: leader.lock already held by another daemon")
	ErrProtocolError     = errors.New("acp: JSON-RPC protocol error")
	ErrRetryLimitReached = errors.New("acp: turn failed after maximum 1 retry")

	// ErrContextLengthExceeded reports that the upstream provider rejected a prompt because
	// the model context window was exceeded, so RunTurn can recover via a fresh-session replay.
	ErrContextLengthExceeded = errors.New("acp: context length exceeded")

	// ErrSessionStopping is returned by Steer while StopSession holds the session inside
	// its stop window, so a racing steer aborts instead of inserting a rogue prompt_queue
	// row or writing an orphaned .queue file after the driver has been detached.
	ErrSessionStopping = errors.New("acp: session is stopping")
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
// AgentCapabilities.Meta is kept as raw JSON per namespace so that engine-specific
// _meta namespaces (see config.EngineSpec.EffectiveACPDialect) can be negotiated
// without hardcoding a single vendor key.
type InitializeResult struct {
	ProtocolVersion   int `json:"protocolVersion"`
	AgentCapabilities struct {
		PromptCapabilities PromptCapabilities         `json:"promptCapabilities"`
		Meta               map[string]json.RawMessage `json:"_meta,omitempty"`
	} `json:"agentCapabilities"`
}

// defaultSystemPromptMetaNamespace is the ACP _meta namespace used when an engine
// dialect does not configure one explicitly.
const defaultSystemPromptMetaNamespace = "antigravity"

// SupportsSystemPromptAppend reports whether the agent advertised
// _meta.<namespace>.systemPrompt.append in its initialize capabilities.
// An empty namespace falls back to the canonical "antigravity" namespace.
func (r InitializeResult) SupportsSystemPromptAppend(namespace string) bool {
	ns := strings.TrimSpace(namespace)
	if ns == "" {
		ns = defaultSystemPromptMetaNamespace
	}
	raw, ok := r.AgentCapabilities.Meta[ns]
	if !ok || len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	var probe struct {
		SystemPrompt struct {
			Append bool `json:"append"`
		} `json:"systemPrompt"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return false
	}
	return probe.SystemPrompt.Append
}

// ParsedCapabilities extracts normalized capability flags from InitializeResult
// using the default _meta namespace.
func (r InitializeResult) ParsedCapabilities() AgentCapabilities {
	return r.ParsedCapabilitiesForNamespace("")
}

// ParsedCapabilitiesForNamespace extracts normalized capability flags from
// InitializeResult for the given _meta namespace (empty selects the default).
func (r InitializeResult) ParsedCapabilitiesForNamespace(namespace string) AgentCapabilities {
	return AgentCapabilities{
		SystemPromptAppend: r.SupportsSystemPromptAppend(namespace),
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
	return BuildBuiltinMCPServerNamed(DefaultMCPServerName, command, sessionID, ipcSock, ipcToken, steerDir)
}

// BuildBuiltinMCPServerNamed constructs the built-in stdio MCP server entry under an
// explicit server name. An empty or whitespace-only serverName falls back to
// DefaultMCPServerName.
func BuildBuiltinMCPServerNamed(serverName, command, sessionID, ipcSock, ipcToken, steerDir string) MCPServerSpec {
	serverName = strings.TrimSpace(serverName)
	if serverName == "" {
		serverName = DefaultMCPServerName
	}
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
		Name:    serverName,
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

// BuildSystemPromptMeta returns the _meta object carrying the frozen static prefix append
// under the default _meta namespace.
func BuildSystemPromptMeta(staticPrefix string) map[string]any {
	return BuildSystemPromptMetaWithNamespace(staticPrefix, "")
}

// BuildSystemPromptMetaWithNamespace returns the _meta object carrying the frozen static
// prefix append under the given engine _meta namespace (empty selects the default).
func BuildSystemPromptMetaWithNamespace(staticPrefix, namespace string) map[string]any {
	if staticPrefix == "" {
		return nil
	}
	ns := strings.TrimSpace(namespace)
	if ns == "" {
		ns = defaultSystemPromptMetaNamespace
	}
	return map[string]any{
		ns: map[string]any{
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

// SessionModelInfo describes one available model advertised by session/new or session/load.
type SessionModelInfo struct {
	ModelID string `json:"modelId"`
	Name    string `json:"name,omitempty"`
}

// SessionModelsState captures the optional models state returned by session/new or session/load.
type SessionModelsState struct {
	CurrentModelID  string             `json:"currentModelId,omitempty"`
	AvailableModels []SessionModelInfo `json:"availableModels,omitempty"`
}

// SessionModeInfo describes one available mode advertised by session/new or session/load.
type SessionModeInfo struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// SessionModesState captures the optional modes state returned by session/new or session/load.
type SessionModesState struct {
	CurrentModeID  string            `json:"currentModeId,omitempty"`
	AvailableModes []SessionModeInfo `json:"availableModes,omitempty"`
}

// SessionConfigOptionValue describes one selectable value inside a SessionConfigOption.
type SessionConfigOptionValue struct {
	Value       string `json:"value"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

// SessionConfigOption describes one session configuration option advertised by an ACP engine.
type SessionConfigOption struct {
	ID           string                     `json:"id"`
	Name         string                     `json:"name,omitempty"`
	Description  string                     `json:"description,omitempty"`
	Category     string                     `json:"category,omitempty"`
	Type         string                     `json:"type,omitempty"`
	CurrentValue string                     `json:"currentValue,omitempty"`
	Options      []SessionConfigOptionValue `json:"options,omitempty"`
}

// SessionSetConfigOptionParams is the wire payload of ACP session/set_config_option.
type SessionSetConfigOptionParams struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     string `json:"value"`
}

// SessionSetConfigOptionResult captures the response of ACP session/set_config_option.
type SessionSetConfigOptionResult struct {
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
}

func cloneSessionConfigOptions(src []SessionConfigOption) []SessionConfigOption {
	if len(src) == 0 {
		return nil
	}
	out := make([]SessionConfigOption, len(src))
	for i, opt := range src {
		cp := opt
		if len(opt.Options) > 0 {
			cp.Options = append([]SessionConfigOptionValue(nil), opt.Options...)
		}
		out[i] = cp
	}
	return out
}

func cloneSessionModelsState(src *SessionModelsState) *SessionModelsState {
	if src == nil {
		return nil
	}
	cp := &SessionModelsState{
		CurrentModelID: src.CurrentModelID,
	}
	if len(src.AvailableModels) > 0 {
		cp.AvailableModels = append([]SessionModelInfo(nil), src.AvailableModels...)
	}
	return cp
}

// SessionIDResult is returned by session/new, session/load, and session/fork.
type SessionIDResult struct {
	SessionID     string                `json:"sessionId"`
	Models        *SessionModelsState   `json:"models,omitempty"`
	Modes         *SessionModesState    `json:"modes,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
}

// SessionSetModelParams is the wire payload of ACP session/set_model.
type SessionSetModelParams struct {
	SessionID string `json:"sessionId"`
	ModelID   string `json:"modelId"`
}

// SessionSetModelResult captures the optional session/set_model response payload used to
// detect silent model-alias substitution by the engine ({}, null, or an explicit model state).
type SessionSetModelResult struct {
	CurrentModelID string              `json:"currentModelId,omitempty"`
	Models         *SessionModelsState `json:"models,omitempty"`
}

// SessionSetModeParams is the wire payload of ACP session/set_mode.
type SessionSetModeParams struct {
	SessionID string `json:"sessionId"`
	ModeID    string `json:"modeId"`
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

// SessionPromptUsage captures optional token usage metadata returned by ACP session/prompt.
type SessionPromptUsage struct {
	InputTokens       int64 `json:"inputTokens,omitempty"`
	OutputTokens      int64 `json:"outputTokens,omitempty"`
	CachedReadTokens  int64 `json:"cachedReadTokens,omitempty"`
	CachedWriteTokens int64 `json:"cachedWriteTokens,omitempty"`
	ThoughtTokens     int64 `json:"thoughtTokens,omitempty"`
	TotalTokens       int64 `json:"totalTokens,omitempty"`
}

// SessionPromptResult captures the response of ACP session/prompt.
type SessionPromptResult struct {
	StopReason string              `json:"stopReason,omitempty"`
	Text       string              `json:"text,omitempty"`
	ToolCalls  int                 `json:"toolCalls,omitempty"`
	Usage      *SessionPromptUsage `json:"usage,omitempty"`
}

// SessionCancelParams is the wire payload of the session/cancel notification (no id field).
type SessionCancelParams struct {
	SessionID string `json:"sessionId"`
}

// ToolLocation identifies a file path and optional 1-based line number associated with a tool call.
type ToolLocation struct {
	Path string `json:"path,omitempty"`
	Line int    `json:"line,omitempty"`
}

// ToolContentBlock represents a structured content block (diff or text) carried by a tool call update.
type ToolContentBlock struct {
	Type    string `json:"type,omitempty"`
	Path    string `json:"path,omitempty"`
	OldText string `json:"oldText,omitempty"`
	NewText string `json:"newText,omitempty"`
	Text    string `json:"text,omitempty"`
}

// UpdateEvent represents a parsed session/update notification payload.
type UpdateEvent struct {
	SessionID     string                `json:"sessionId"`
	Kind          string                `json:"kind,omitempty"`
	Ready         string                `json:"ready,omitempty"`
	Text          string                `json:"text,omitempty"`
	Reasoning     string                `json:"reasoning,omitempty"`
	ToolName      string                `json:"toolName,omitempty"`
	ToolTitle     string                `json:"toolTitle,omitempty"`
	ToolKind      string                `json:"toolKind,omitempty"`
	ToolCallID    string                `json:"toolCallId,omitempty"`
	Status        string                `json:"status,omitempty"`
	RawInput      json.RawMessage       `json:"rawInput,omitempty"`
	RawOutput     json.RawMessage       `json:"rawOutput,omitempty"`
	Locations     []ToolLocation        `json:"locations,omitempty"`
	ToolBlocks    []ToolContentBlock    `json:"toolBlocks,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
	UsageUsed     int64                 `json:"used,omitempty"`
	UsageSize     int64                 `json:"size,omitempty"`
	// Usage carries structured token usage streamed live by session/update usage_update frames.
	Usage *SessionPromptUsage `json:"usage,omitempty"`
	Raw   json.RawMessage     `json:"-"`
}

type updateContentWire struct {
	Type string `json:"type,omitempty"`
	Text string `json:"text,omitempty"`
}

type toolContentBlockWire struct {
	Type    string `json:"type,omitempty"`
	Path    string `json:"path,omitempty"`
	OldText string `json:"oldText,omitempty"`
	NewText string `json:"newText,omitempty"`
	Text    string `json:"text,omitempty"`
	Content *struct {
		Type    string `json:"type,omitempty"`
		Path    string `json:"path,omitempty"`
		OldText string `json:"oldText,omitempty"`
		NewText string `json:"newText,omitempty"`
		Text    string `json:"text,omitempty"`
	} `json:"content,omitempty"`
}

type nestedSessionUpdateWire struct {
	SessionUpdate string                `json:"sessionUpdate,omitempty"`
	Content       json.RawMessage       `json:"content,omitempty"`
	Text          string                `json:"text,omitempty"`
	Reasoning     string                `json:"reasoning,omitempty"`
	ToolCallID    string                `json:"toolCallId,omitempty"`
	Name          string                `json:"name,omitempty"`
	Title         string                `json:"title,omitempty"`
	Kind          string                `json:"kind,omitempty"`
	Status        string                `json:"status,omitempty"`
	RawInput      json.RawMessage       `json:"rawInput,omitempty"`
	Args          json.RawMessage       `json:"args,omitempty"`
	RawOutput     json.RawMessage       `json:"rawOutput,omitempty"`
	Locations     []ToolLocation        `json:"locations,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
	Used          int64                 `json:"used,omitempty"`
	Size          int64                 `json:"size,omitempty"`
}

func hasJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func parseToolContentBlocks(trimmed []byte) []ToolContentBlock {
	var rawBlocks []toolContentBlockWire
	if err := json.Unmarshal(trimmed, &rawBlocks); err != nil || len(rawBlocks) == 0 {
		return nil
	}
	blocks := make([]ToolContentBlock, 0, len(rawBlocks))
	for _, rb := range rawBlocks {
		switch {
		case rb.Type == "diff":
			blocks = append(blocks, ToolContentBlock{
				Type:    "diff",
				Path:    rb.Path,
				OldText: rb.OldText,
				NewText: rb.NewText,
			})
		case rb.Type == "content" && rb.Content != nil:
			if rb.Content.Type == "diff" {
				blocks = append(blocks, ToolContentBlock{
					Type:    "diff",
					Path:    rb.Content.Path,
					OldText: rb.Content.OldText,
					NewText: rb.Content.NewText,
				})
			} else if rb.Content.Text != "" {
				typ := rb.Content.Type
				if typ == "" {
					typ = "text"
				}
				blocks = append(blocks, ToolContentBlock{
					Type: typ,
					Text: rb.Content.Text,
				})
			}
		case rb.Text != "":
			typ := rb.Type
			if typ == "" {
				typ = "text"
			}
			blocks = append(blocks, ToolContentBlock{
				Type: typ,
				Text: rb.Text,
			})
		case rb.Type != "":
			blocks = append(blocks, ToolContentBlock{
				Type:    rb.Type,
				Path:    rb.Path,
				OldText: rb.OldText,
				NewText: rb.NewText,
			})
		}
	}
	if len(blocks) == 0 {
		return nil
	}
	return blocks
}

// UnmarshalJSON decodes both real ACP nested params.update notifications and
// legacy flat ace-fake-acp session/update payloads.
func (e *UpdateEvent) UnmarshalJSON(data []byte) error {
	type updateEventAlias UpdateEvent
	var wire struct {
		updateEventAlias
		Update *nestedSessionUpdateWire `json:"update,omitempty"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*e = UpdateEvent(wire.updateEventAlias)
	if u := wire.Update; u != nil {
		if e.Kind == "" && u.SessionUpdate != "" {
			e.Kind = u.SessionUpdate
		}
		if e.ToolCallID == "" && u.ToolCallID != "" {
			e.ToolCallID = u.ToolCallID
		}
		if e.Status == "" && u.Status != "" {
			e.Status = u.Status
		}
		if u.Title != "" {
			e.ToolTitle = u.Title
		}
		if e.ToolKind == "" && u.Kind != "" {
			e.ToolKind = u.Kind
		}
		if e.ToolName == "" {
			if u.Name != "" {
				e.ToolName = u.Name
			} else if (e.Kind == "tool_call" || e.Kind == "tool_call_update") && u.Title != "" {
				e.ToolName = u.Title
			}
		}
		if !hasJSONValue(e.RawInput) {
			if hasJSONValue(u.RawInput) {
				e.RawInput = append(json.RawMessage(nil), bytes.TrimSpace(u.RawInput)...)
			} else if hasJSONValue(u.Args) {
				e.RawInput = append(json.RawMessage(nil), bytes.TrimSpace(u.Args)...)
			}
		}
		if !hasJSONValue(e.RawOutput) && hasJSONValue(u.RawOutput) {
			e.RawOutput = append(json.RawMessage(nil), bytes.TrimSpace(u.RawOutput)...)
		}
		if len(e.Locations) == 0 && len(u.Locations) > 0 {
			e.Locations = append([]ToolLocation(nil), u.Locations...)
		}
		if len(e.ConfigOptions) == 0 && len(u.ConfigOptions) > 0 {
			e.ConfigOptions = cloneSessionConfigOptions(u.ConfigOptions)
		}
		if e.UsageUsed == 0 && u.Used != 0 {
			e.UsageUsed = u.Used
		}
		if e.UsageSize == 0 && u.Size != 0 {
			e.UsageSize = u.Size
		}

		var contentText string
		trimmedContent := bytes.TrimSpace(u.Content)
		if len(trimmedContent) > 0 && trimmedContent[0] == '{' {
			var cw updateContentWire
			if err := json.Unmarshal(trimmedContent, &cw); err == nil {
				contentText = cw.Text
			}
		}

		switch e.Kind {
		case "agent_thought_chunk":
			if e.Reasoning == "" {
				if contentText != "" {
					e.Reasoning = contentText
				} else if u.Reasoning != "" {
					e.Reasoning = u.Reasoning
				} else if u.Text != "" {
					e.Reasoning = u.Text
				}
			}
		case "agent_message_chunk", "text_delta", "assistant_delta", "delta":
			if e.Text == "" {
				if contentText != "" {
					e.Text = contentText
				} else if u.Text != "" {
					e.Text = u.Text
				}
			}
		case "tool_call", "tool_call_update":
			// Tool call updates carry structured metadata/blocks, not assistant text chunks.
			if len(e.ToolBlocks) == 0 && len(trimmedContent) > 0 && trimmedContent[0] == '[' {
				e.ToolBlocks = parseToolContentBlocks(trimmedContent)
			}
		case "config_option_update":
			// Config option updates carry structured session config options, not assistant text chunks.
		case "usage_update":
			// Usage updates carry structured metadata, not assistant text chunks.
		default:
			if e.Text == "" && u.Text != "" {
				e.Text = u.Text
			}
			if e.Reasoning == "" && u.Reasoning != "" {
				e.Reasoning = u.Reasoning
			}
		}
	}
	return nil
}

// PermissionOption describes one selectable option inside session/request_permission.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name,omitempty"`
	Kind     string `json:"kind,omitempty"`
}

// PermissionToolCall captures the nested toolCall object sent by real ACP engines
// inside session/request_permission.
type PermissionToolCall struct {
	ToolCallID string          `json:"toolCallId,omitempty"`
	Name       string          `json:"name,omitempty"`
	Title      string          `json:"title,omitempty"`
	Kind       string          `json:"kind,omitempty"`
	Args       json.RawMessage `json:"args,omitempty"`
	RawInput   json.RawMessage `json:"rawInput,omitempty"`
}

// PermissionRequest matches session/request_permission params from the ACP engine.
type PermissionRequest struct {
	SessionID string              `json:"sessionId"`
	ToolName  string              `json:"toolName,omitempty"`
	ToolCall  *PermissionToolCall `json:"toolCall,omitempty"`
	Options   []PermissionOption  `json:"options"`
}

// UnmarshalJSON decodes both flat ace-fake-acp permission requests and real ACP
// requests carrying a nested toolCall object.
func (r *PermissionRequest) UnmarshalJSON(data []byte) error {
	type permissionRequestAlias PermissionRequest
	var wire permissionRequestAlias
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*r = PermissionRequest(wire)
	if r.ToolName == "" && r.ToolCall != nil {
		if r.ToolCall.Name != "" {
			r.ToolName = r.ToolCall.Name
		} else if r.ToolCall.Title != "" {
			r.ToolName = r.ToolCall.Title
		}
	}
	return nil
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

// UnmarshalJSON decodes both legacy ace-fake-acp QuestionItem payloads ("prompt", []string options)
// and real ACP payloads ("question", [{"label":...,"description":...}] options).
func (q *QuestionItem) UnmarshalJSON(data []byte) error {
	var wire struct {
		ID       string            `json:"id"`
		Prompt   string            `json:"prompt,omitempty"`
		Question string            `json:"question,omitempty"`
		Options  []json.RawMessage `json:"options,omitempty"`
		Default  string            `json:"default,omitempty"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	q.ID = wire.ID
	q.Prompt = wire.Prompt
	if q.Prompt == "" {
		q.Prompt = wire.Question
	}
	q.Default = wire.Default
	if len(wire.Options) > 0 {
		opts := make([]string, 0, len(wire.Options))
		for _, rawOpt := range wire.Options {
			trimmed := bytes.TrimSpace(rawOpt)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				continue
			}
			if trimmed[0] == '"' {
				var s string
				if err := json.Unmarshal(trimmed, &s); err != nil {
					return err
				}
				opts = append(opts, s)
				continue
			}
			var obj struct {
				Label       string `json:"label,omitempty"`
				Description string `json:"description,omitempty"`
				Value       string `json:"value,omitempty"`
				Name        string `json:"name,omitempty"`
				ID          string `json:"id,omitempty"`
			}
			if err := json.Unmarshal(trimmed, &obj); err != nil {
				return err
			}
			switch {
			case obj.Label != "":
				opts = append(opts, obj.Label)
			case obj.Value != "":
				opts = append(opts, obj.Value)
			case obj.Name != "":
				opts = append(opts, obj.Name)
			case obj.ID != "":
				opts = append(opts, obj.ID)
			}
		}
		q.Options = opts
	} else {
		q.Options = nil
	}
	return nil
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
	Effort                         string `json:"effort,omitempty"`
}

// BuildPassthroughEnv builds deterministic Layer B engine passthrough environment variables.
func BuildPassthroughEnv(payload PassthroughPayload, cfgPath string) []EnvPair {
	env := []EnvPair{
		{Name: "ACE_PASSTHROUGH_CACHE_HINT_MODE", Value: payload.CacheHintMode},
		{Name: "ACE_PASSTHROUGH_DISABLE_NATIVE_TOOLS", Value: fmt.Sprintf("%t", payload.DisableNativeTools)},
		{Name: "ACE_PASSTHROUGH_FORCE_TOOL_CHOICE_AUTO", Value: fmt.Sprintf("%t", payload.ForceToolChoiceAuto)},
		{Name: "ACE_PASSTHROUGH_REASONING_TRACE_MODE", Value: payload.ReasoningTraceMode},
	}
	if effort := strings.TrimSpace(payload.Effort); effort != "" {
		env = append(env, EnvPair{Name: "ACE_PASSTHROUGH_EFFORT", Value: effort})
	}
	if cfgPath != "" {
		env = append(env, EnvPair{Name: "ACE_LAB_PASSTHROUGH_CONFIG", Value: cfgPath})
	}
	sort.Slice(env, func(i, j int) bool { return env[i].Name < env[j].Name })
	return env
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
	return renderPassthroughWithDefaultPath(spec, profile, defaultPath, "")
}

func renderPassthroughWithDefaultPath(spec config.EngineSpec, profile config.ModelBehaviorProfile, defaultCfgPath, effort string) (RenderedPassthrough, error) {
	payload := PassthroughPayload{
		ReasoningTraceMode:             profile.EnginePassthrough.ReasoningTraceMode,
		CacheHintMode:                  profile.EnginePassthrough.CacheHintMode,
		ForceToolChoiceAuto:            profile.EnginePassthrough.ForceToolChoiceAuto,
		DisableNativeTools:             profile.EnginePassthrough.DisableNativeTools,
		EngineSupportsNativeToolDisabl: spec.SupportsNativeToolDisable,
		Effort:                         strings.TrimSpace(effort),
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
	env := BuildPassthroughEnv(payload, cfgPath)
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
	if strings.TrimSpace(spec.Kind) == "openai_http" {
		if strings.TrimSpace(rep.Command) == "" {
			rep.Command = spec.Endpoint
		}
		if strings.TrimSpace(spec.Endpoint) == "" {
			rep.Passed = false
			rep.Warnings = append(rep.Warnings, "engine endpoint is empty")
		}
		return rep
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
