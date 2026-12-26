package acp

import (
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
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

// PreToolUseIPCPath is the Unix socket endpoint queried by pre-tool-use-hook.
const PreToolUseIPCPath = "/internal/ipc/pre-tool-use"

func shellQuoteArg(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		isSafe := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '/' || c == ':' || c == '=' || c == '-'
		if !isSafe {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func formatShellCommand(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = shellQuoteArg(a)
	}
	return strings.Join(quoted, " ")
}

// HookCommandHandler describes one command hook handler inside .agents/hooks.json.
type HookCommandHandler struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

// HookMatcherGroup groups command handlers under a tool matcher (used by PreToolUse).
type HookMatcherGroup struct {
	Matcher string               `json:"matcher"`
	Hooks   []HookCommandHandler `json:"hooks"`
}

// HookSpec holds the configured hook arrays for a single hooks.json entry.
type HookSpec struct {
	PreToolUse     []HookMatcherGroup   `json:"PreToolUse,omitempty"`
	PreInvocation  []HookCommandHandler `json:"PreInvocation,omitempty"`
	PostInvocation []HookCommandHandler `json:"PostInvocation,omitempty"`
	Stop           []HookCommandHandler `json:"Stop,omitempty"`
}

// HooksFile is the JSON schema written to <runtimeDir>/add-dirs/<sessionID>/.agents/hooks.json.
type HooksFile struct {
	Hooks HookSpec `json:"hooks"`
}

// WriteAddDirHooks writes <runtimeDir>/add-dirs/<safe_session_id>/.agents/hooks.json (0600)
// without touching the git worktree. Returns "" if neither PreToolUse nor MidTurnSteer is enabled.
func WriteAddDirHooks(runtimeDir, sessionID, hookBin string, hookArgsPrefix []string, spec config.EngineSpec) (string, error) {
	if !spec.SupportsPreToolUseHook && !spec.SupportsMidTurnSteer {
		return "", nil
	}
	if strings.TrimSpace(runtimeDir) == "" || strings.TrimSpace(sessionID) == "" {
		return "", errors.New("acp: runtimeDir and sessionID are required for --add-dir hooks")
	}
	safeSID := SanitizeSessionID(sessionID)
	addDir := filepath.Join(runtimeDir, "add-dirs", safeSID)
	return writeAddDirHooksInDir(addDir, hookBin, hookArgsPrefix, spec)
}

func writeAddDirHooksInDir(addDir, hookBin string, hookArgsPrefix []string, spec config.EngineSpec) (string, error) {
	if !spec.SupportsPreToolUseHook && !spec.SupportsMidTurnSteer {
		return "", nil
	}
	if strings.TrimSpace(addDir) == "" {
		return "", errors.New("acp: addDir is required for --add-dir hooks")
	}
	if strings.TrimSpace(hookBin) == "" {
		hookBin = "ace-lab"
	}
	prefix := append([]string(nil), hookArgsPrefix...)
	if len(prefix) == 0 && filepath.Base(hookBin) != "ace-ctl" {
		prefix = []string{"ctl"}
	}
	agentsDir := filepath.Join(addDir, ".agents")
	if err := os.MkdirAll(agentsDir, 0o700); err != nil {
		return "", fmt.Errorf("acp: mkdir add-dir .agents: %w", err)
	}

	var hookSpec HookSpec
	if spec.SupportsPreToolUseHook {
		argv := append(append([]string{hookBin}, prefix...), "pre-tool-use-hook")
		hookSpec.PreToolUse = []HookMatcherGroup{{
			Matcher: "*",
			Hooks: []HookCommandHandler{{
				Type:    "command",
				Command: formatShellCommand(argv),
			}},
		}}
	}
	if spec.SupportsMidTurnSteer {
		preInvArgv := append(append([]string{hookBin}, prefix...), "pre-invocation-hook")
		postInvArgv := append(append([]string{hookBin}, prefix...), "post-invocation-hook")
		stopArgv := append(append([]string{hookBin}, prefix...), "stop-hook")
		hookSpec.PreInvocation = []HookCommandHandler{{
			Type:    "command",
			Command: formatShellCommand(preInvArgv),
		}}
		hookSpec.PostInvocation = []HookCommandHandler{{
			Type:    "command",
			Command: formatShellCommand(postInvArgv),
		}}
		hookSpec.Stop = []HookCommandHandler{{
			Type:    "command",
			Command: formatShellCommand(stopArgv),
		}}
	}
	data, err := json.MarshalIndent(HooksFile{Hooks: hookSpec}, "", "  ")
	if err != nil {
		return "", fmt.Errorf("acp: marshal hooks.json: %w", err)
	}
	data = append(data, '\n')
	if err := writeFileAtomic0600(filepath.Join(agentsDir, "hooks.json"), data); err != nil {
		return "", fmt.Errorf("acp: write hooks.json: %w", err)
	}
	return addDir, nil
}

// PreToolUseToolRef holds tool-name aliases within a hook payload or nested object.
type PreToolUseToolRef struct {
	Tool     string `json:"tool,omitempty"`
	ToolName string `json:"toolName,omitempty"`
	Name     string `json:"name,omitempty"`
	ToolAlt  string `json:"tool_name,omitempty"`
}

func (r PreToolUseToolRef) name() string {
	for _, s := range []string{r.Tool, r.ToolName, r.Name, r.ToolAlt} {
		if strings.TrimSpace(s) != "" {
			return strings.ToLower(strings.TrimSpace(s))
		}
	}
	return ""
}

// PreToolUseRequest is the JSON body accepted by /internal/ipc/pre-tool-use.
type PreToolUseRequest struct {
	Tool     string             `json:"tool,omitempty"`
	ToolName string             `json:"toolName,omitempty"`
	Name     string             `json:"name,omitempty"`
	ToolAlt  string             `json:"tool_name,omitempty"`
	ToolCall *PreToolUseToolRef `json:"toolCall,omitempty"`
	Params   *struct {
		Tool     string             `json:"tool,omitempty"`
		ToolName string             `json:"toolName,omitempty"`
		Name     string             `json:"name,omitempty"`
		ToolAlt  string             `json:"tool_name,omitempty"`
		ToolCall *PreToolUseToolRef `json:"toolCall,omitempty"`
	} `json:"params,omitempty"`
}

func (r PreToolUseRequest) effectiveToolName() string {
	top := PreToolUseToolRef{Tool: r.Tool, ToolName: r.ToolName, Name: r.Name, ToolAlt: r.ToolAlt}
	if n := top.name(); n != "" {
		return n
	}
	if r.ToolCall != nil {
		if n := r.ToolCall.name(); n != "" {
			return n
		}
	}
	if r.Params != nil {
		p := PreToolUseToolRef{Tool: r.Params.Tool, ToolName: r.Params.ToolName, Name: r.Params.Name, ToolAlt: r.Params.ToolAlt}
		if n := p.name(); n != "" {
			return n
		}
		if r.Params.ToolCall != nil {
			if n := r.Params.ToolCall.name(); n != "" {
				return n
			}
		}
	}
	return ""
}

// PreToolUsePolicy holds the effective per-session flags used to evaluate PreToolUse decisions.
type PreToolUsePolicy struct {
	Session              policy.SessionContext
	NativeShellDenyFatal bool
	DisableNativeTools   bool
	AllowedToolNames     map[string]bool
	AllowedToolPrefixes  []string
}

// PreToolUseDecision is the JSON response emitted by pre-tool-use-hook.
type PreToolUseDecision struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}

// EvaluatePreToolUseWithPolicy enforces a default-deny policy for native engine tools while
// allowing built-in ace_* tools and explicitly allowlisted custom/plugin MCP tool names/prefixes.
func EvaluatePreToolUseWithPolicy(toolName string, pol PreToolUsePolicy) PreToolUseDecision {
	name := strings.ToLower(strings.TrimSpace(toolName))
	if len(pol.AllowedToolNames) > 0 {
		if name != "" && pol.AllowedToolNames[name] {
			return PreToolUseDecision{Decision: "allow"}
		}
	} else if strings.HasPrefix(name, "ace_") && len(name) > len("ace_") {
		return PreToolUseDecision{Decision: "allow"}
	}
	for _, pfx := range pol.AllowedToolPrefixes {
		p := strings.ToLower(strings.TrimSpace(pfx))
		if p != "" && strings.HasPrefix(name, p) && len(name) > len(p) {
			return PreToolUseDecision{Decision: "allow"}
		}
	}
	if isNativeShellTool(name) {
		if pol.NativeShellDenyFatal {
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   "Native shell denied (fatal guard active); use MCP ace_shell / ace_exec / ace_edit.",
			}
		}
		return PreToolUseDecision{
			Decision: "deny",
			Reason:   "Use MCP ace_shell / ace_exec / ace_edit.",
		}
	}
	if isNativeWriteTool(name) {
		return PreToolUseDecision{
			Decision: "deny",
			Reason:   "Use MCP ace_edit (native write tools bypass Policy Broker).",
		}
	}
	if isSafeReadOnlyNativeTool(name) {
		if pol.DisableNativeTools {
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   "Native tools disabled; use MCP ace_read.",
			}
		}
		return PreToolUseDecision{Decision: "allow"}
	}
	return PreToolUseDecision{
		Decision: "deny",
		Reason:   "Native tool denied by default; use MCP ace_* tools.",
	}
}

// EvaluatePreToolUse enforces a default-deny policy for native engine tools.
func EvaluatePreToolUse(toolName string, session policy.SessionContext, nativeShellDenyFatal bool, disableNativeTools ...bool) PreToolUseDecision {
	disableNative := len(disableNativeTools) > 0 && disableNativeTools[0]
	return EvaluatePreToolUseWithPolicy(toolName, PreToolUsePolicy{
		Session:              session,
		NativeShellDenyFatal: nativeShellDenyFatal,
		DisableNativeTools:   disableNative,
	})
}

func isNativeShellTool(name string) bool {
	switch name {
	case "bash", "sh", "zsh", "dash", "fish", "ksh", "csh", "tcsh",
		"shell", "run_command", "terminal", "execute_command", "exec_command",
		"execute_code", "exec", "command", "powershell", "pwsh", "cmd",
		"python", "python3", "node", "deno", "bun", "perl", "ruby", "php", "lua",
		"sed", "awk", "tee":
		return true
	default:
		return false
	}
}

func isNativeWriteTool(name string) bool {
	switch name {
	case "write_file", "edit_file", "replace_file", "create_file",
		"delete_file", "remove_file", "move_file", "rename_file",
		"patch", "apply_patch", "multi_edit", "write", "edit",
		"str_replace_editor", "str_replace_based_edit_tool", "notebook_edit":
		return true
	default:
		return false
	}
}

func isSafeReadOnlyNativeTool(name string) bool {
	switch name {
	case "read_file", "view_file", "view_file_outline", "view_code_item",
		"list_dir", "ls", "find_by_name", "glob",
		"grep_search", "grep", "rg", "ripgrep", "search_files",
		"get_file", "stat_file", "cat_file", "head_file", "tail_file",
		"codebase_search", "semantic_search":
		return true
	default:
		return false
	}
}

// NewPreToolUseIPCHandler serves POST /internal/ipc/pre-tool-use with constant-time bearer auth.
func NewPreToolUseIPCHandler(mcpSrv *mcp.Server, lookup func(sessionID string) (policy.SessionContext, bool, bool)) http.HandlerFunc {
	return NewPreToolUseIPCHandlerWithPolicy(mcpSrv, func(sessionID string) (PreToolUsePolicy, bool) {
		pctx, nativeDeny, ok := lookup(sessionID)
		return PreToolUsePolicy{
			Session:              pctx,
			NativeShellDenyFatal: nativeDeny,
		}, ok
	})
}

// NewPreToolUseIPCHandlerWithPolicy serves POST /internal/ipc/pre-tool-use using full PreToolUsePolicy flags.
func NewPreToolUseIPCHandlerWithPolicy(mcpSrv *mcp.Server, lookup func(sessionID string) (PreToolUsePolicy, bool)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID := strings.TrimSpace(r.Header.Get("X-Ace-Session-ID"))
		if mcpSrv != nil {
			if status := mcpSrv.Authenticate(sessionID, r.Header.Get("Authorization")); status != 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				if err := json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]string{
						"code":    "unauthorized",
						"message": "missing or invalid IPC session bearer token",
					},
				}); err != nil {
					return
				}
				return
			}
		}
		pol, ok := lookup(sessionID)
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			if err := json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]string{
					"code":    "forbidden",
					"message": "unknown session",
				},
			}); err != nil {
				return
			}
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var req PreToolUseRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			if eerr := json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]string{
					"code":    "bad_request",
					"message": "invalid pre-tool-use JSON: " + err.Error(),
				},
			}); eerr != nil {
				return
			}
			return
		}
		decision := EvaluatePreToolUseWithPolicy(req.effectiveToolName(), pol)
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(decision); err != nil {
			return
		}
	}
}

func writePreToolUseDecision(stdout io.Writer, d PreToolUseDecision) error {
	out, merr := json.Marshal(d)
	if merr != nil {
		return fmt.Errorf("acp: marshal pre-tool-use decision: %w", merr)
	}
	out = append(out, '\n')
	_, werr := stdout.Write(out)
	return werr
}

// RunPreToolUseHook reads the tool call JSON from stdin, queries <ipcSock>/internal/ipc/pre-tool-use,
// and writes {"decision":"allow"|"deny","reason":"..."} to stdout. It is strictly fail-closed:
// empty/malformed stdin, empty/unrecognized tool name, missing ACE_LAB_IPC_SOCK, or any IPC
// dial/HTTP/decode error ALWAYS emits {"decision":"deny","reason":"..."} to stdout.
func RunPreToolUseHook(ctx context.Context, stdin io.Reader, stdout io.Writer, ipcSock, ipcToken, sessionID string, _ bool) error {
	deny := func(reason string) error {
		return writePreToolUseDecision(stdout, PreToolUseDecision{Decision: "deny", Reason: reason})
	}
	if strings.TrimSpace(ipcSock) == "" {
		ipcSock = os.Getenv("ACE_LAB_IPC_SOCK")
	}
	if strings.TrimSpace(ipcToken) == "" {
		ipcToken = os.Getenv("ACE_LAB_IPC_TOKEN")
	}
	if strings.TrimSpace(sessionID) == "" {
		sessionID = os.Getenv("ACE_LAB_SESSION_ID")
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil {
		return deny("failed to read pre-tool-use stdin: " + err.Error())
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return deny("empty pre-tool-use input")
	}
	var toolReq PreToolUseRequest
	if jerr := json.Unmarshal(raw, &toolReq); jerr != nil {
		return deny("malformed pre-tool-use JSON: " + jerr.Error())
	}
	toolName := toolReq.effectiveToolName()
	if toolName == "" {
		return deny("missing or unrecognized tool name")
	}
	if strings.TrimSpace(ipcSock) == "" {
		return deny("missing ACE_LAB_IPC_SOCK; failing closed")
	}

	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(dctx, "unix", ipcSock)
			},
		},
	}
	defer client.CloseIdleConnections()

	reqBody, merr := json.Marshal(toolReq)
	if merr != nil {
		return deny("failed to marshal pre-tool-use IPC request: " + merr.Error())
	}
	hreq, rerr := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix"+PreToolUseIPCPath, bytes.NewReader(reqBody))
	if rerr != nil {
		return deny("failed to build pre-tool-use IPC request: " + rerr.Error())
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Authorization", "Bearer "+ipcToken)
	hreq.Header.Set("X-Ace-Session-ID", sessionID)

	resp, derr := client.Do(hreq)
	if derr != nil {
		return deny("pre-tool-use IPC failed: " + derr.Error())
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	closeErr := resp.Body.Close()
	if readErr != nil || closeErr != nil {
		return deny("pre-tool-use IPC response read error: " + errors.Join(readErr, closeErr).Error())
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return deny(fmt.Sprintf("pre-tool-use IPC HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
	}
	var decision PreToolUseDecision
	if jerr := json.Unmarshal(body, &decision); jerr != nil {
		return deny("malformed pre-tool-use IPC decision: " + jerr.Error())
	}
	if decision.Decision != "allow" && decision.Decision != "deny" {
		return deny("invalid pre-tool-use IPC decision value")
	}
	return writePreToolUseDecision(stdout, decision)
}
