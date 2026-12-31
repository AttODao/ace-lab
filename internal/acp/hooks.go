package acp

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

// PreToolUseIPCPath is the Unix socket endpoint queried by pre-tool-use-hook.
const PreToolUseIPCPath = "/internal/ipc/pre-tool-use"

// SteerDrainedIPCPath is the Unix socket endpoint notified when mid-turn steer hooks drain queued steers.
const SteerDrainedIPCPath = "/internal/ipc/steer-drained"

// StopCheckIPCPath is the Unix socket endpoint queried by stop-hook to decide whether
// a verification nudge should force the agent to continue before stopping.
const StopCheckIPCPath = "/internal/ipc/stop-check"

// maxHookBodyBytes caps incoming IPC hook JSON request bodies (1 MiB).
const maxHookBodyBytes = 1 << 20

// subagentRedirectReason is the single redirect notice emitted for every denied
// invoke_subagent call so engines fall back to MCP ace_swarm_start / ace_flow_create.
const subagentRedirectReason = `Native invoke_subagent is denied; use MCP ace_swarm_start (preset="explore"/"plan"/"review"/"final_review") for read-only parallel exploration/planning/review or ace_flow_create for implementation (only image-generator is allowed in act mode).`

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

// HooksFile is the JSON schema written to <runtimeDir>/add-dirs/<sessionID>/<HooksRelPath>
// (default .agents/hooks.json).
type HooksFile struct {
	Hooks HookSpec `json:"hooks"`
}

// WriteAddDirHooks writes <runtimeDir>/add-dirs/<safe_session_id>/<HooksRelPath> (0600),
// where HooksRelPath comes from spec.EffectiveACPDialect() (default .agents/hooks.json),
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
	hooksRelPath := spec.EffectiveACPDialect().HooksRelPath
	hooksDir := filepath.Dir(filepath.Join(addDir, hooksRelPath))
	if err := os.MkdirAll(hooksDir, 0o700); err != nil {
		return "", fmt.Errorf("acp: mkdir add-dir hooks dir: %w", err)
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
	if err := writeFileAtomic0600(filepath.Join(addDir, hooksRelPath), data); err != nil {
		return "", fmt.Errorf("acp: write hooks.json: %w", err)
	}
	return addDir, nil
}

// PreToolUseToolRef holds tool-name and raw argument aliases within a hook payload or nested object.
type PreToolUseToolRef struct {
	Tool        string          `json:"tool,omitempty"`
	ToolName    string          `json:"toolName,omitempty"`
	Name        string          `json:"name,omitempty"`
	ToolAlt     string          `json:"tool_name,omitempty"`
	Args        json.RawMessage `json:"args,omitempty"`
	Arguments   json.RawMessage `json:"arguments,omitempty"`
	Input       json.RawMessage `json:"input,omitempty"`
	RawInput    json.RawMessage `json:"rawInput,omitempty"`
	RawInputAlt json.RawMessage `json:"raw_input,omitempty"`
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
	ConversationID    string             `json:"conversationId,omitempty"`
	ConversationIDAlt string             `json:"conversation_id,omitempty"`
	SessionID         string             `json:"sessionId,omitempty"`
	SessionIDAlt      string             `json:"session_id,omitempty"`
	Tool              string             `json:"tool,omitempty"`
	ToolName          string             `json:"toolName,omitempty"`
	Name              string             `json:"name,omitempty"`
	ToolAlt           string             `json:"tool_name,omitempty"`
	Args              json.RawMessage    `json:"args,omitempty"`
	Arguments         json.RawMessage    `json:"arguments,omitempty"`
	Input             json.RawMessage    `json:"input,omitempty"`
	ToolInput         json.RawMessage    `json:"tool_input,omitempty"`
	ToolInputAlt      json.RawMessage    `json:"toolInput,omitempty"`
	RawInput          json.RawMessage    `json:"rawInput,omitempty"`
	RawInputAlt       json.RawMessage    `json:"raw_input,omitempty"`
	ToolCall          *PreToolUseToolRef `json:"toolCall,omitempty"`
	Params            *struct {
		ConversationID    string             `json:"conversationId,omitempty"`
		ConversationIDAlt string             `json:"conversation_id,omitempty"`
		SessionID         string             `json:"sessionId,omitempty"`
		SessionIDAlt      string             `json:"session_id,omitempty"`
		Tool              string             `json:"tool,omitempty"`
		ToolName          string             `json:"toolName,omitempty"`
		Name              string             `json:"name,omitempty"`
		ToolAlt           string             `json:"tool_name,omitempty"`
		Args              json.RawMessage    `json:"args,omitempty"`
		Arguments         json.RawMessage    `json:"arguments,omitempty"`
		Input             json.RawMessage    `json:"input,omitempty"`
		ToolInput         json.RawMessage    `json:"tool_input,omitempty"`
		ToolInputAlt      json.RawMessage    `json:"toolInput,omitempty"`
		RawInput          json.RawMessage    `json:"rawInput,omitempty"`
		RawInputAlt       json.RawMessage    `json:"raw_input,omitempty"`
		ToolCall          *PreToolUseToolRef `json:"toolCall,omitempty"`
	} `json:"params,omitempty"`
}

func (r PreToolUseRequest) effectiveACPSessionID() string {
	for _, cand := range []string{r.ConversationID, r.ConversationIDAlt, r.SessionID, r.SessionIDAlt} {
		if trimmed := strings.TrimSpace(cand); trimmed != "" {
			return trimmed
		}
	}
	if r.Params != nil {
		for _, cand := range []string{r.Params.ConversationID, r.Params.ConversationIDAlt, r.Params.SessionID, r.Params.SessionIDAlt} {
			if trimmed := strings.TrimSpace(cand); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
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

func firstNonEmptyJSONObject(cands ...json.RawMessage) json.RawMessage {
	var emptyObj json.RawMessage
	for _, raw := range cands {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' || !json.Valid(trimmed) {
			continue
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
			continue
		}
		if len(obj) > 0 {
			return trimmed
		}
		if len(emptyObj) == 0 {
			emptyObj = trimmed
		}
	}
	return emptyObj
}

func (r PreToolUseRequest) effectiveToolArgs() json.RawMessage {
	var cands []json.RawMessage
	if r.ToolCall != nil {
		cands = append(cands, r.ToolCall.Args, r.ToolCall.Arguments, r.ToolCall.Input, r.ToolCall.RawInput, r.ToolCall.RawInputAlt)
	}
	if r.Params != nil {
		if r.Params.ToolCall != nil {
			cands = append(cands, r.Params.ToolCall.Args, r.Params.ToolCall.Arguments, r.Params.ToolCall.Input, r.Params.ToolCall.RawInput, r.Params.ToolCall.RawInputAlt)
		}
		cands = append(cands, r.Params.Args, r.Params.Arguments, r.Params.Input, r.Params.ToolInput, r.Params.ToolInputAlt, r.Params.RawInput, r.Params.RawInputAlt)
	}
	cands = append(cands, r.Args, r.Arguments, r.Input, r.ToolInput, r.ToolInputAlt, r.RawInput, r.RawInputAlt)
	return firstNonEmptyJSONObject(cands...)
}

// PreToolUsePolicy holds the effective per-session flags used to evaluate PreToolUse decisions.
type PreToolUsePolicy struct {
	Session              policy.SessionContext
	NativeShellDenyFatal bool
	DisableNativeTools   bool
	DisableAllTools      bool
	SkillsMountDir       string
	OnSkillRead          func(skillSlug string)
	AllowedToolNames     map[string]bool
	AllowedToolPrefixes  []string
	AllowedMCPServers    map[string]bool
	// DenySubagent blocks invoke_subagent inside Flow/Swarm worker sessions, where
	// nested engine subagents bypass the parent orchestration and tool budget.
	DenySubagent bool
	// DenyNativeWebSearch blocks the native search_web tool when a configured
	// web_search backend is active, steering traffic to MCP ace_web_search / ace_web_fetch.
	DenyNativeWebSearch bool
	// CheckToolStepBudget, when non-nil, is consulted for every would-be-allowed
	// tool call so a worker can be stopped once its per-turn tool step budget is spent.
	CheckToolStepBudget func(toolName string) (allowed bool, reason string)
}

// PreToolUseDecision is the JSON response emitted by pre-tool-use-hook.
type PreToolUseDecision struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}

func relWithinRoot(cleanRoot, cleanTarget string) (string, bool) {
	if filepath.IsAbs(cleanRoot) != filepath.IsAbs(cleanTarget) {
		return "", false
	}
	r, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil {
		return "", false
	}
	slashed := filepath.ToSlash(r)
	if slashed == "" || slashed == "." || slashed == ".." || strings.HasPrefix(slashed, "../") || strings.HasPrefix(slashed, "/") {
		return "", false
	}
	return slashed, true
}

func extractSkillSlugUnderDir(rootDir, rawPath string, strictSkillFile bool) (string, bool) {
	root := strings.TrimSpace(rootDir)
	target := strings.TrimSpace(rawPath)
	if root == "" || target == "" || strings.ContainsRune(root, 0) || strings.ContainsRune(target, 0) {
		return "", false
	}
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)
	if cleanRoot == "" || cleanRoot == "." || cleanRoot == "/" {
		return "", false
	}
	rel, ok := relWithinRoot(cleanRoot, cleanTarget)
	if !ok {
		evalRoot, rerr := filepath.EvalSymlinks(cleanRoot)
		evalTarget, terr := filepath.EvalSymlinks(cleanTarget)
		if rerr != nil || terr != nil {
			return "", false
		}
		rel, ok = relWithinRoot(filepath.Clean(evalRoot), filepath.Clean(evalTarget))
		if !ok {
			return "", false
		}
	}
	parts := strings.Split(rel, "/")
	if len(parts) < 2 {
		return "", false
	}
	slug := parts[0]
	if slug == "" || slug == "." || slug == ".." || strings.HasPrefix(slug, ".") || slug == "scripts" {
		return "", false
	}
	if strictSkillFile {
		isSkillMD := len(parts) == 2 && parts[1] == "SKILL.md"
		isRefFile := len(parts) >= 3 && parts[1] == "references" && parts[len(parts)-1] != ""
		if !isSkillMD && !isRefFile {
			return "", false
		}
	}
	return slug, true
}

func extractSkillReadPath(obj map[string]json.RawMessage) string {
	return extractPreToolUseStringArg(obj,
		"Path", "path",
		"AbsolutePath", "absolute_path", "absolutePath",
		"file_path", "filePath",
		"TargetFile", "target_file", "targetFile",
	)
}

func extractNestedMCPArgs(obj map[string]json.RawMessage) (map[string]json.RawMessage, bool) {
	for _, k := range []string{"Arguments", "arguments", "Args", "args", "Input", "input"} {
		if raw, ok := obj[k]; ok {
			if inner, valid := parsePreToolUseArgsMap(raw); valid {
				return inner, true
			}
		}
	}
	return nil, false
}

func maybeNotifySkillRead(pol PreToolUsePolicy, obj map[string]json.RawMessage) {
	if pol.OnSkillRead == nil || len(obj) == 0 {
		return
	}
	mountDir := strings.TrimSpace(pol.SkillsMountDir)
	if mountDir == "" {
		mountDir = strings.TrimSpace(pol.Session.SkillsMountDir)
	}
	if mountDir == "" {
		return
	}
	rawPath := extractSkillReadPath(obj)
	if rawPath == "" {
		return
	}
	if slug, ok := extractSkillSlugUnderDir(mountDir, rawPath, true); ok {
		pol.OnSkillRead(slug)
	}
}

// isBuiltInACEMCPServer reports whether serverName names one of the built-in
// ACE MCP stdio servers ("ace" for regular/Flow sessions, the Swarm server name
// for Swarm worker sessions).
func isBuiltInACEMCPServer(serverName string) bool {
	sn := strings.ToLower(strings.TrimSpace(serverName))
	return sn == strings.ToLower(DefaultMCPServerName) || sn == strings.ToLower(SwarmMCPServerName)
}

func isAllowedMCPServer(serverName string, pol PreToolUsePolicy) bool {
	sn := strings.ToLower(strings.TrimSpace(serverName))
	if sn == "" {
		return false
	}
	if len(pol.AllowedMCPServers) > 0 {
		return pol.AllowedMCPServers[sn]
	}
	return sn == strings.ToLower(DefaultMCPServerName)
}

func parsePreToolUseArgsMap(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

func extractPreToolUseStringArg(obj map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		raw, ok := obj[k]
		if !ok {
			continue
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// isStrictSubagentToken reports whether s is a non-empty token carrying no
// leading/trailing whitespace and no ASCII control characters (0x00-0x1f, 0x7f).
func isStrictSubagentToken(s string) bool {
	if s == "" || strings.TrimSpace(s) != s {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c <= 0x1f || c == 0x7f {
			return false
		}
	}
	return true
}

// strictJSONStringArg reports whether raw is a JSON string scalar and returns its value.
func strictJSONStringArg(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", false
	}
	return s, true
}

// extractSingleStrictSubagentArgs token-scans the top-level JSON object of raw and
// returns the single subagent type-name and optional workspace values. It fails closed
// on malformed input, non-objects, trailing tokens, ANY duplicate JSON key (exact or
// case-insensitive), non-string or blank/control-character values, and on 0 or 2+
// type-name keys (case-insensitive typename/type_name/type-name) or 2+ workspace keys
// (workspace/workspace_mode/workspacemode). Callers lowercase only after success.
func extractSingleStrictSubagentArgs(raw json.RawMessage) (typeName, workspace string, ok bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", "", false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return "", "", false
	}
	if d, isDelim := tok.(json.Delim); !isDelim || d != '{' {
		return "", "", false
	}
	seenKeys := make(map[string]struct{})
	typeNameCount, workspaceCount := 0, 0
	for dec.More() {
		keyTok, kerr := dec.Token()
		if kerr != nil {
			return "", "", false
		}
		key, isStr := keyTok.(string)
		if !isStr {
			return "", "", false
		}
		lowerKey := strings.ToLower(key)
		if _, dup := seenKeys[lowerKey]; dup {
			return "", "", false
		}
		seenKeys[lowerKey] = struct{}{}
		var valRaw json.RawMessage
		if derr := dec.Decode(&valRaw); derr != nil {
			return "", "", false
		}
		kind := ""
		switch lowerKey {
		case "typename", "type_name", "type-name":
			kind = "type"
		case "workspace", "workspace_mode", "workspacemode":
			kind = "workspace"
		}
		if kind == "" {
			continue
		}
		s, isString := strictJSONStringArg(valRaw)
		if !isString || !isStrictSubagentToken(s) {
			return "", "", false
		}
		if kind == "type" {
			typeNameCount++
			typeName = s
			continue
		}
		workspaceCount++
		workspace = s
	}
	tok, err = dec.Token()
	if err != nil {
		return "", "", false
	}
	if d, isDelim := tok.(json.Delim); !isDelim || d != '}' {
		return "", "", false
	}
	if _, terr := dec.Token(); terr != io.EOF {
		return "", "", false
	}
	if typeNameCount != 1 || workspaceCount > 1 {
		return "", "", false
	}
	return typeName, workspace, true
}

// allowWithBudget routes every would-be-allowed tool call through the optional
// per-session tool step budget before returning an allow decision.
func allowWithBudget(pol PreToolUsePolicy, effectiveToolName string) PreToolUseDecision {
	if pol.CheckToolStepBudget != nil {
		if allowed, reason := pol.CheckToolStepBudget(effectiveToolName); !allowed {
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   reason,
			}
		}
	}
	return PreToolUseDecision{Decision: "allow"}
}

// EvaluatePreToolUseRequestWithPolicy enforces a default-deny policy for native engine tools,
// unwraps call_mcp_tool/mcp_tool/use_mcp_tool against AllowedMCPServers and built-in ace_* allowlists,
// gates MCP resource tools and mutating subagents in ask_plan/read_only modes, and permits safe
// orchestration and read-only native tools when native tools are enabled.
func EvaluatePreToolUseRequestWithPolicy(req PreToolUseRequest, pol PreToolUsePolicy) PreToolUseDecision {
	if pol.DisableAllTools {
		return PreToolUseDecision{
			Decision: "deny",
			Reason:   "tools disabled for isolated critic/adjudicator session",
		}
	}

	name := req.effectiveToolName()

	// Case A: MCP wrapper tools (call_mcp_tool / mcp_tool / use_mcp_tool) must unwrap and validate server+tool.
	switch name {
	case "call_mcp_tool", "mcp_tool", "use_mcp_tool":
		obj, ok := parsePreToolUseArgsMap(req.effectiveToolArgs())
		if !ok {
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   "MCP wrapper tool requires valid JSON object arguments.",
			}
		}
		serverName := strings.ToLower(extractPreToolUseStringArg(obj, "ServerName", "serverName", "server_name", "server"))
		toolName := strings.ToLower(extractPreToolUseStringArg(obj, "ToolName", "toolName", "tool_name", "name"))
		if serverName == "" || toolName == "" {
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   "MCP wrapper tool requires non-empty ServerName and ToolName.",
			}
		}
		if !isAllowedMCPServer(serverName, pol) {
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   "MCP server not allowlisted",
			}
		}
		if isBuiltInACEMCPServer(serverName) {
			allowed := false
			if len(pol.AllowedToolNames) > 0 {
				allowed = pol.AllowedToolNames[toolName]
			} else {
				allowed = strings.HasPrefix(toolName, "ace_") && len(toolName) > len("ace_")
			}
			if !allowed {
				return PreToolUseDecision{
					Decision: "deny",
					Reason:   "MCP tool not allowlisted for built-in ace server.",
				}
			}
			dec := allowWithBudget(pol, toolName)
			// Skill-hit side effects must never fire for a call the step budget already denied.
			if dec.Decision == "allow" && toolName == "ace_read" {
				if inner, valid := extractNestedMCPArgs(obj); valid {
					maybeNotifySkillRead(pol, inner)
				}
			}
			return dec
		}
		return allowWithBudget(pol, toolName)
	}

	// Case B: Direct MCP tool name matching AllowedToolNames / ace_* / AllowedToolPrefixes.
	// Namespaced MCP tool names ("mcp__<server>__<tool>") targeting a built-in ACE server are
	// unwrapped and validated against AllowedMCPServers (failing closed) plus the ace_* allowlist,
	// so a swarm-only server name can never be used from a normal session and vice versa.
	if rest, ok := strings.CutPrefix(name, "mcp__"); ok {
		if idx := strings.Index(rest, "__"); idx > 0 {
			srv := rest[:idx]
			inner := rest[idx+2:]
			if isBuiltInACEMCPServer(srv) {
				if !isAllowedMCPServer(srv, pol) {
					return PreToolUseDecision{
						Decision: "deny",
						Reason:   "MCP server not allowlisted",
					}
				}
				allowed := false
				if len(pol.AllowedToolNames) > 0 {
					allowed = pol.AllowedToolNames[inner]
				} else {
					allowed = strings.HasPrefix(inner, "ace_") && len(inner) > len("ace_")
				}
				if !allowed {
					return PreToolUseDecision{
						Decision: "deny",
						Reason:   "MCP tool not allowlisted for built-in ace server.",
					}
				}
				dec := allowWithBudget(pol, inner)
				if dec.Decision == "allow" && inner == "ace_read" {
					if obj, ok := parsePreToolUseArgsMap(req.effectiveToolArgs()); ok {
						maybeNotifySkillRead(pol, obj)
					}
				}
				return dec
			}
		}
	}
	if len(pol.AllowedToolNames) > 0 {
		if name != "" && pol.AllowedToolNames[name] && !isNativeDeniedToolName(name) {
			dec := allowWithBudget(pol, name)
			// Skill-hit side effects must never fire for a call the step budget already denied.
			if dec.Decision == "allow" && name == "ace_read" {
				if obj, ok := parsePreToolUseArgsMap(req.effectiveToolArgs()); ok {
					maybeNotifySkillRead(pol, obj)
				}
			}
			return dec
		}
	} else if strings.HasPrefix(name, "ace_") && len(name) > len("ace_") {
		dec := allowWithBudget(pol, name)
		if dec.Decision == "allow" && name == "ace_read" {
			if obj, ok := parsePreToolUseArgsMap(req.effectiveToolArgs()); ok {
				maybeNotifySkillRead(pol, obj)
			}
		}
		return dec
	}
	for _, pfx := range pol.AllowedToolPrefixes {
		p := strings.ToLower(strings.TrimSpace(pfx))
		if p != "" && strings.HasPrefix(name, p) && len(name) > len(p) {
			// Prefix allowlists (plugin/custom MCP tool prefixes) must never re-open
			// native denied tools such as invoke_subagent, run_command, or swarm.
			if isNativeDeniedToolName(name) {
				break
			}
			return allowWithBudget(pol, name)
		}
	}

	// Case C: Native shell and native write tools are always denied.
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

	// Case D: MCP resource inspection tools require an allowlisted ServerName.
	if name == "list_resources" || name == "read_resource" {
		if pol.DisableNativeTools {
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   "Native tools disabled; MCP resource tools denied.",
			}
		}
		obj, ok := parsePreToolUseArgsMap(req.effectiveToolArgs())
		if !ok {
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   "MCP resource tool requires valid JSON object arguments.",
			}
		}
		serverName := extractPreToolUseStringArg(obj, "ServerName", "serverName", "server_name", "server")
		if !isAllowedMCPServer(serverName, pol) {
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   "MCP server not allowlisted",
			}
		}
		return allowWithBudget(pol, name)
	}

	// Case E: invoke_subagent is fail-closed; only image-generator is allowed, and only
	// outside read-only/ask_plan sessions. Every other type redirects to swarm/flow MCP tools.
	if name == "invoke_subagent" {
		if pol.DisableNativeTools {
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   "Native tools disabled; invoke_subagent denied.",
			}
		}
		if pol.DenySubagent {
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   "invoke_subagent denied inside Flow/Swarm worker.",
			}
		}
		typeNameRaw, workspaceRaw, strict := extractSingleStrictSubagentArgs(req.effectiveToolArgs())
		if !strict {
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   "invoke_subagent requires a strict single type-name JSON object argument; " + subagentRedirectReason,
			}
		}
		typeName := strings.ToLower(typeNameRaw)
		workspace := strings.ToLower(workspaceRaw)
		if pol.Session.Mode == "ask_plan" || pol.Session.EditStrategyMode == "read_only" {
			if typeName == "image-generator" || workspace == "branch" || workspace == "share" {
				return PreToolUseDecision{
					Decision: "deny",
					Reason:   "Mutating subagent type/workspace denied in read-only/ask_plan mode",
				}
			}
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   subagentRedirectReason,
			}
		}
		if typeName == "image-generator" {
			return allowWithBudget(pol, name)
		}
		return PreToolUseDecision{
			Decision: "deny",
			Reason:   subagentRedirectReason,
		}
	}

	// Case F: Safe orchestration native tools (explicitly excluding swarm, schedule, run_workflow).
	if isSafeOrchestrationNativeTool(name) {
		if name == "search_web" && pol.DenyNativeWebSearch {
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   "Native search_web denied (configured web_search backend active); use MCP ace_web_search / ace_web_fetch.",
			}
		}
		if pol.DisableNativeTools {
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   "Native tools disabled; orchestration tool denied.",
			}
		}
		return allowWithBudget(pol, name)
	}

	// Case G: Safe read-only native tools.
	if isSafeReadOnlyNativeTool(name) {
		if pol.DisableNativeTools {
			// Deadlock fix: engines like agy-acp spill large MCP tool outputs to
			// <brain-dir>/.system_generated/steps/<N>/output.txt, and Swarm workers
			// with native tools disabled can only recover them through the native
			// read_file/view_file tools. Allow strictly that spill shape through the
			// step budget; every other path and tool stays denied.
			if name == "read_file" || name == "view_file" {
				if obj, ok := parsePreToolUseArgsMap(req.effectiveToolArgs()); ok {
					targetPath, single := extractSingleStrictSpillPath(preToolUseAnyArgs(obj))
					if single && isEngineStepSpillOutputPath(targetPath, pol.Session.WorktreePath) {
						// Budget guards still apply; skill-hit side effects stay off (not a skill file).
						return allowWithBudget(pol, name)
					}
				}
			}
			return PreToolUseDecision{
				Decision: "deny",
				Reason:   "Native tools disabled; use MCP ace_read.",
			}
		}
		if name == "read_file" || name == "view_file" {
			dec := allowWithBudget(pol, name)
			// Skill-hit side effects must never fire for a call the step budget already denied.
			if dec.Decision == "allow" {
				if obj, ok := parsePreToolUseArgsMap(req.effectiveToolArgs()); ok {
					maybeNotifySkillRead(pol, obj)
				}
			}
			return dec
		}
		return allowWithBudget(pol, name)
	}

	return PreToolUseDecision{
		Decision: "deny",
		Reason:   "Native tool denied by default; use MCP ace_* tools.",
	}
}

// EvaluatePreToolUseWithPolicy enforces a default-deny policy for native engine tools while
// allowing built-in ace_* tools and explicitly allowlisted custom/plugin MCP tool names/prefixes.
func EvaluatePreToolUseWithPolicy(toolName string, pol PreToolUsePolicy) PreToolUseDecision {
	return EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{Tool: toolName}, pol)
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

func isSafeOrchestrationNativeTool(name string) bool {
	switch name {
	case "manage_subagents", "send_message",
		"update_steps", "ask_question", "manage_task", "search_web":
		return true
	default:
		return false
	}
}

// isNativeDeniedToolName reports whether name is a native tool that PreToolUse always
// denies (native shell/write, nested subagent invocation/definition, and the engine's
// own swarm/schedule/workflow orchestration tools). No allowlist or prefix may re-open it.
func isNativeDeniedToolName(name string) bool {
	if isNativeShellTool(name) || isNativeWriteTool(name) {
		return true
	}
	switch name {
	case "invoke_subagent", "define_subagent", "swarm", "schedule", "run_workflow":
		return true
	default:
		return false
	}
}

// engineStepSpillOutputRe strictly matches engine step spill output files
// (<brain-dir>/.system_generated/steps/<digits>/output.txt) at the end of an absolute path.
var engineStepSpillOutputRe = regexp.MustCompile(`^/[^\x00-\x1f\x7f]+/\.system_generated/steps/[0-9]+/output\.txt$`)

// spillPathLikeArgKeys lists the lowercased tool-argument key names that carry a
// filesystem path. Case G accepts a spill path only when exactly one such key is
// present so an attacker cannot pair a valid spill path with a second key that the
// engine (or a different resolver) might prefer.
var spillPathLikeArgKeys = map[string]struct{}{
	"path":          {},
	"file_path":     {},
	"filepath":      {},
	"absolute_path": {},
	"absolutepath":  {},
	"target_file":   {},
	"targetfile":    {},
	"file":          {},
	"filename":      {},
	"uri":           {},
	"target_path":   {},
	"targetpath":    {},
	"source_path":   {},
	"sourcepath":    {},
}

// preToolUseAnyArgs converts raw JSON tool arguments into a plain value map so path
// extraction can reject non-string values instead of silently skipping them.
func preToolUseAnyArgs(obj map[string]json.RawMessage) map[string]any {
	out := make(map[string]any, len(obj))
	for k, raw := range obj {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			v = nil
		}
		out[k] = v
	}
	return out
}

// extractSingleStrictSpillPath returns the single path-like argument value of obj.
// It fails closed unless exactly one key has a path-like lowercased name and its
// value is a non-empty string: 0 keys, 2+ keys, and non-string values all deny.
func extractSingleStrictSpillPath(obj map[string]any) (string, bool) {
	count := 0
	value := ""
	for k, v := range obj {
		if _, ok := spillPathLikeArgKeys[strings.ToLower(k)]; !ok {
			continue
		}
		count++
		if count > 1 {
			return "", false
		}
		s, ok := v.(string)
		if !ok {
			return "", false
		}
		value = s
	}
	if count != 1 || value == "" {
		return "", false
	}
	return value, true
}

// pathWithinRoot reports whether target is root itself or lexically nested under root.
func pathWithinRoot(target, root string) bool {
	if strings.TrimSpace(root) == "" || target == "" {
		return false
	}
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)
	if filepath.IsAbs(cleanRoot) != filepath.IsAbs(cleanTarget) {
		return false
	}
	if cleanTarget == cleanRoot {
		return true
	}
	_, ok := relWithinRoot(cleanRoot, cleanTarget)
	return ok
}

// isEngineStepSpillOutputPath reports whether rawPath is a real engine step spill
// output file: an absolute, normalized, traversal-free, whitespace- and control-char-free
// path matching /.system_generated/steps/<digits>/output.txt that exists on disk as a
// regular file outside worktreePath, whose symlink-resolved canonical path also matches
// the spill shape and stays outside worktreePath.
func isEngineStepSpillOutputPath(rawPath, worktreePath string) bool {
	// Whitespace and control characters are rejected verbatim; never TrimSpace first,
	// because trimming would silently accept "\n<valid path>\t".
	if rawPath == "" || !strings.HasPrefix(rawPath, "/") || !filepath.IsAbs(rawPath) {
		return false
	}
	for i := 0; i < len(rawPath); i++ {
		c := rawPath[i]
		if c == 0 || c < 0x20 || c == 0x7f {
			return false
		}
	}
	if strings.TrimLeft(rawPath, " \t\r\n") != rawPath || strings.TrimRight(rawPath, " \t\r\n") != rawPath {
		return false
	}
	for _, seg := range strings.Split(rawPath, "/") {
		if seg == ".." {
			return false
		}
	}
	if filepath.ToSlash(filepath.Clean(rawPath)) != filepath.ToSlash(rawPath) {
		return false
	}
	if !engineStepSpillOutputRe.MatchString(filepath.ToSlash(rawPath)) {
		return false
	}
	if worktreePath != "" && pathWithinRoot(rawPath, worktreePath) {
		return false
	}
	// The file must exist on disk as a regular file: this rejects missing files,
	// directories, FIFOs, and any symlink at the spill path itself.
	fi, err := os.Lstat(rawPath)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	// Symlinks elsewhere in the path (e.g. an ancestor directory pointing at a secret
	// directory) must still resolve to a canonical spill output path outside the worktree.
	resolved, err := filepath.EvalSymlinks(rawPath)
	if err != nil {
		return false
	}
	resolved = filepath.ToSlash(resolved)
	if !engineStepSpillOutputRe.MatchString(resolved) {
		return false
	}
	if worktreePath != "" {
		if pathWithinRoot(resolved, worktreePath) {
			return false
		}
		if evalWorktree, werr := filepath.EvalSymlinks(filepath.Clean(worktreePath)); werr == nil {
			if pathWithinRoot(resolved, evalWorktree) {
				return false
			}
		} else if pathWithinRoot(resolved, filepath.Clean(worktreePath)) {
			return false
		}
	}
	return true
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

func resolveIPCSessionID(headerSessionID, acpSessionID string, resolve func(acpSessionID string) (string, bool)) string {
	if resolve != nil && acpSessionID != "" {
		if resolved, ok := resolve(acpSessionID); ok {
			if trimmed := strings.TrimSpace(resolved); trimmed != "" {
				return trimmed
			}
		}
	}
	return headerSessionID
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
	return NewPreToolUseIPCHandlerWithPolicyAndResolver(mcpSrv, lookup, nil)
}

// NewPreToolUseIPCHandlerWithPolicyAndResolver serves POST /internal/ipc/pre-tool-use using full
// PreToolUsePolicy flags, resolving the true ace-lab session ID from the hook payload's
// conversationId/sessionId via resolve before falling back to the IPC request session ID.
func NewPreToolUseIPCHandlerWithPolicyAndResolver(
	mcpSrv *mcp.Server,
	lookup func(sessionID string) (PreToolUsePolicy, bool),
	resolve func(acpSessionID string) (string, bool),
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID, conflict := mcp.ExtractIPCSessionID(r)
		if conflict {
			writeIPCJSONError(w, http.StatusForbidden, "forbidden", "conflicting session identifiers")
			return
		}
		if mcpSrv != nil {
			if status := mcpSrv.Authenticate(sessionID, r.Header.Get("Authorization")); status != 0 {
				code := "unauthorized"
				if status == http.StatusForbidden {
					code = "forbidden"
				}
				writeIPCJSONError(w, status, code, "missing or invalid IPC session bearer token")
				return
			}
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxHookBodyBytes)
		var req PreToolUseRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeIPCJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "IPC request body exceeds limit")
				return
			}
			writeIPCJSONError(w, http.StatusBadRequest, "bad_request", "invalid pre-tool-use JSON: "+err.Error())
			return
		}
		targetSessionID := resolveIPCSessionID(sessionID, req.effectiveACPSessionID(), resolve)
		if lookup == nil {
			writeIPCJSONError(w, http.StatusForbidden, "forbidden", "unknown session")
			return
		}
		pol, ok := lookup(targetSessionID)
		if !ok {
			writeIPCJSONError(w, http.StatusForbidden, "forbidden", "unknown session")
			return
		}
		decision := EvaluatePreToolUseRequestWithPolicy(req, pol)
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(decision); err != nil {
			return
		}
	}
}

// NewSteerDrainedIPCHandler serves POST /internal/ipc/steer-drained with constant-time bearer auth.
func NewSteerDrainedIPCHandler(mcpSrv *mcp.Server, mgr *WorkerManager) http.HandlerFunc {
	return NewSteerDrainedIPCHandlerWithResolver(mcpSrv, mgr, nil)
}

// NewSteerDrainedIPCHandlerWithResolver serves POST /internal/ipc/steer-drained with constant-time
// bearer auth, resolving the true ace-lab session ID from the payload's conversationId/sessionId
// via resolve before falling back to the IPC request session ID.
func NewSteerDrainedIPCHandlerWithResolver(
	mcpSrv *mcp.Server,
	mgr *WorkerManager,
	resolve func(acpSessionID string) (string, bool),
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID, conflict := mcp.ExtractIPCSessionID(r)
		if conflict {
			writeIPCJSONError(w, http.StatusForbidden, "forbidden", "conflicting session identifiers")
			return
		}
		if mcpSrv != nil {
			if status := mcpSrv.Authenticate(sessionID, r.Header.Get("Authorization")); status != 0 {
				code := "unauthorized"
				if status == http.StatusForbidden {
					code = "forbidden"
				}
				writeIPCJSONError(w, status, code, "missing or invalid IPC session bearer token")
				return
			}
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxHookBodyBytes)
		var req struct {
			Texts             []string `json:"texts"`
			ConversationID    string   `json:"conversationId,omitempty"`
			ConversationIDAlt string   `json:"conversation_id,omitempty"`
			SessionID         string   `json:"sessionId,omitempty"`
			SessionIDAlt      string   `json:"session_id,omitempty"`
			Params            *struct {
				ConversationID    string `json:"conversationId,omitempty"`
				ConversationIDAlt string `json:"conversation_id,omitempty"`
				SessionID         string `json:"sessionId,omitempty"`
				SessionIDAlt      string `json:"session_id,omitempty"`
			} `json:"params,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeIPCJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "IPC request body exceeds limit")
				return
			}
			writeIPCJSONError(w, http.StatusBadRequest, "bad_request", "invalid steer-drained JSON: "+err.Error())
			return
		}
		var acpSID string
		for _, cand := range []string{req.ConversationID, req.ConversationIDAlt, req.SessionID, req.SessionIDAlt} {
			if trimmed := strings.TrimSpace(cand); trimmed != "" {
				acpSID = trimmed
				break
			}
		}
		if acpSID == "" && req.Params != nil {
			for _, cand := range []string{req.Params.ConversationID, req.Params.ConversationIDAlt, req.Params.SessionID, req.Params.SessionIDAlt} {
				if trimmed := strings.TrimSpace(cand); trimmed != "" {
					acpSID = trimmed
					break
				}
			}
		}
		targetSessionID := resolveIPCSessionID(sessionID, acpSID, resolve)
		if targetSessionID == "" {
			writeIPCJSONError(w, http.StatusForbidden, "forbidden", "unknown session")
			return
		}
		if mgr != nil {
			if _, err := mgr.getSession(targetSessionID); err != nil {
				writeIPCJSONError(w, http.StatusForbidden, "forbidden", "unknown session")
				return
			}
		}
		if mgr != nil && len(req.Texts) > 0 {
			mgr.RecordMidTurnSteer(targetSessionID, req.Texts...)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]bool{"ok": true}); err != nil {
			return
		}
	}
}

// StopCheckRequest is the JSON body accepted by POST /internal/ipc/stop-check.
type StopCheckRequest struct {
	SessionID         string `json:"session_id,omitempty"`
	TerminationReason string `json:"termination_reason,omitempty"`
	ExecutionNum      int    `json:"execution_num,omitempty"`
}

// StopCheckResponse is the JSON response emitted by POST /internal/ipc/stop-check.
type StopCheckResponse struct {
	Decision string `json:"decision,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

func authenticateStopCheckToken(authHeader, sessionID string, tokenLookup func(sessionID string) (string, bool)) int {
	if strings.TrimSpace(authHeader) == "" {
		return http.StatusUnauthorized
	}
	token, ok := strings.CutPrefix(authHeader, "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		return http.StatusUnauthorized
	}
	if tokenLookup == nil || strings.TrimSpace(sessionID) == "" {
		return http.StatusForbidden
	}
	expected, found := tokenLookup(sessionID)
	if !found || strings.TrimSpace(expected) == "" {
		return http.StatusForbidden
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(expected)) != 1 {
		return http.StatusForbidden
	}
	return 0
}

// NewStopCheckIPCHandler serves POST /internal/ipc/stop-check with constant-time session bearer auth.
func NewStopCheckIPCHandler(
	tokenLookup func(sessionID string) (string, bool),
	check func(sessionID string) (bool, string),
) http.Handler {
	return newStopCheckIPCHandlerWithResolver(nil, tokenLookup, check, nil)
}

func newStopCheckIPCHandlerWithResolver(
	mcpSrv *mcp.Server,
	tokenLookup func(sessionID string) (string, bool),
	check func(sessionID string) (bool, string),
	resolve func(acpSessionID string) (string, bool),
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headerSID, conflict := mcp.ExtractIPCSessionID(r)
		if conflict {
			writeIPCJSONError(w, http.StatusForbidden, "forbidden", "conflicting session identifiers")
			return
		}
		authHeader := r.Header.Get("Authorization")
		if strings.TrimSpace(authHeader) == "" {
			writeIPCJSONError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid IPC session bearer token")
			return
		}
		if tok, ok := strings.CutPrefix(authHeader, "Bearer "); !ok || strings.TrimSpace(tok) == "" {
			writeIPCJSONError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid IPC session bearer token")
			return
		}

		authenticated := false
		if headerSID != "" {
			var status int
			if mcpSrv != nil {
				status = mcpSrv.Authenticate(headerSID, authHeader)
			} else {
				status = authenticateStopCheckToken(authHeader, headerSID, tokenLookup)
			}
			if status != 0 {
				code := "unauthorized"
				if status == http.StatusForbidden {
					code = "forbidden"
				}
				writeIPCJSONError(w, status, code, "missing or invalid IPC session bearer token")
				return
			}
			authenticated = true
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxHookBodyBytes)
		var wire struct {
			StopCheckRequest
			SessionIDAlt         string `json:"sessionId,omitempty"`
			ConversationID       string `json:"conversationId,omitempty"`
			ConversationIDAlt    string `json:"conversation_id,omitempty"`
			TerminationReasonAlt string `json:"terminationReason,omitempty"`
			ExecutionNumAlt      int    `json:"executionNum,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeIPCJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "IPC request body exceeds limit")
				return
			}
			writeIPCJSONError(w, http.StatusBadRequest, "bad_request", "invalid stop-check JSON: "+err.Error())
			return
		}
		var bodySID string
		for _, cand := range []string{wire.SessionID, wire.SessionIDAlt, wire.ConversationID, wire.ConversationIDAlt} {
			if trimmed := strings.TrimSpace(cand); trimmed != "" {
				bodySID = trimmed
				break
			}
		}

		if !authenticated {
			if bodySID == "" {
				writeIPCJSONError(w, http.StatusForbidden, "forbidden", "unknown session")
				return
			}
			var status int
			if mcpSrv != nil {
				status = mcpSrv.Authenticate(bodySID, authHeader)
			} else {
				status = authenticateStopCheckToken(authHeader, bodySID, tokenLookup)
			}
			if status != 0 {
				code := "unauthorized"
				if status == http.StatusForbidden {
					code = "forbidden"
				}
				writeIPCJSONError(w, status, code, "missing or invalid IPC session bearer token")
				return
			}
		}

		baseSID := headerSID
		if baseSID == "" {
			baseSID = bodySID
		}
		targetSessionID := resolveIPCSessionID(baseSID, bodySID, resolve)
		if targetSessionID == "" {
			writeIPCJSONError(w, http.StatusForbidden, "forbidden", "unknown session")
			return
		}

		resp := StopCheckResponse{Decision: "allow"}
		if check != nil {
			if nudge, reason := check(targetSessionID); nudge {
				resp = StopCheckResponse{
					Decision: "continue",
					Reason:   reason,
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			return
		}
	})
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
