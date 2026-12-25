package acp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

const (
	// PreToolUseIPCPath is the Unix socket endpoint queried by pre-tool-use-hook.
	PreToolUseIPCPath = "/internal/ipc/pre-tool-use"
	hookFlockPoll     = 1 * time.Millisecond
)

// SanitizeSessionID converts an arbitrary session/conversation ID into a safe single
// path component containing only [A-Za-z0-9._-] bytes. Whenever sanitization alters
// the trimmed ID or exceeds 96 bytes, it truncates the safe prefix to <= 96 bytes and
// appends "_<16-hex-sha256>" to prevent collisions and ENAMETOOLONG.
func SanitizeSessionID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		sum := sha256.Sum256([]byte(raw))
		return "sid_" + hex.EncodeToString(sum[:8])
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	sanitized := b.String()
	if sanitized == "." || sanitized == ".." {
		sum := sha256.Sum256([]byte(raw))
		return "sid_" + hex.EncodeToString(sum[:8])
	}
	if trimmed != sanitized || len(sanitized) > 96 {
		prefix := sanitized
		if len(prefix) > 96 {
			prefix = prefix[:96]
		}
		sum := sha256.Sum256([]byte(raw))
		return prefix + "_" + hex.EncodeToString(sum[:8])
	}
	return sanitized
}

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

// HookEntry describes one hook invocation inside .agents/hooks.json.
type HookEntry struct {
	Command string   `json:"command"`
	Argv    []string `json:"argv"`
}

// HooksFile is the JSON schema written to <runtimeDir>/add-dirs/<sessionID>/.agents/hooks.json.
type HooksFile struct {
	Hooks map[string][]HookEntry `json:"hooks"`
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
	if strings.TrimSpace(hookBin) == "" {
		hookBin = "ace-lab"
	}
	prefix := append([]string(nil), hookArgsPrefix...)
	if len(prefix) == 0 && filepath.Base(hookBin) != "ace-ctl" {
		prefix = []string{"ctl"}
	}
	safeSID := SanitizeSessionID(sessionID)
	addDir := filepath.Join(runtimeDir, "add-dirs", safeSID)
	agentsDir := filepath.Join(addDir, ".agents")
	if err := os.MkdirAll(agentsDir, 0o700); err != nil {
		return "", fmt.Errorf("acp: mkdir add-dir .agents: %w", err)
	}

	hooks := make(map[string][]HookEntry)
	if spec.SupportsPreToolUseHook {
		argv := append(append([]string{hookBin}, prefix...), "pre-tool-use-hook")
		hooks["PreToolUse"] = []HookEntry{{Command: formatShellCommand(argv), Argv: argv}}
	}
	if spec.SupportsMidTurnSteer {
		argv := append(append([]string{hookBin}, prefix...), "pre-invocation-hook")
		hooks["PreInvocation"] = []HookEntry{{Command: formatShellCommand(argv), Argv: argv}}
	}
	data, err := json.MarshalIndent(HooksFile{Hooks: hooks}, "", "  ")
	if err != nil {
		return "", fmt.Errorf("acp: marshal hooks.json: %w", err)
	}
	data = append(data, '\n')
	if err := writeFileAtomic0600(filepath.Join(agentsDir, "hooks.json"), data); err != nil {
		return "", fmt.Errorf("acp: write hooks.json: %w", err)
	}
	return addDir, nil
}

// CleanupSessionRuntimeDir removes per-session --add-dir hooks, default passthrough JSON,
// and any unconsumed steer queue file (under its persistent .queue.lock).
func CleanupSessionRuntimeDir(ctx context.Context, runtimeDir, steerDir, sessionID, acpSessionID string) error {
	var errs []error
	if strings.TrimSpace(runtimeDir) != "" && strings.TrimSpace(sessionID) != "" {
		safeSID := SanitizeSessionID(sessionID)
		addDir := filepath.Join(runtimeDir, "add-dirs", safeSID)
		if err := os.RemoveAll(addDir); err != nil {
			errs = append(errs, fmt.Errorf("acp: remove add-dir %s: %w", addDir, err))
		}
		ptFile := filepath.Join(runtimeDir, "passthrough", safeSID+".json")
		if err := os.Remove(ptFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("acp: remove passthrough %s: %w", ptFile, err))
		}
	}
	if strings.TrimSpace(steerDir) == "" && strings.TrimSpace(runtimeDir) != "" {
		steerDir = filepath.Join(runtimeDir, "steer")
	}
	if strings.TrimSpace(steerDir) != "" && strings.TrimSpace(acpSessionID) != "" {
		queuePath, lockPath := steerPaths(steerDir, acpSessionID)
		// Only acquire sidecar lock if the queue file exists (avoid creating stray .lock files for unused sessions).
		if _, serr := os.Stat(queuePath); serr == nil {
			baseCtx := context.Background()
			if ctx != nil {
				baseCtx = context.WithoutCancel(ctx)
			}
			lockCtx, cancel := context.WithTimeout(baseCtx, 2*time.Second)
			lerr := withSidecarLock(lockCtx, lockPath, func() error {
				if rerr := os.Remove(queuePath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
					return fmt.Errorf("acp: remove steer queue %s: %w", queuePath, rerr)
				}
				return nil
			})
			cancel()
			if lerr != nil {
				errs = append(errs, lerr)
			}
		} else if !errors.Is(serr, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("acp: stat steer queue %s: %w", queuePath, serr))
		}
	}
	return errors.Join(errs...)
}

// WorkerIPCEnv returns the canonical ACE_LAB_* env pairs injected into both
// the ACP worker subprocess cmd.Env and mcpServers["ace"].env.
func WorkerIPCEnv(ipcSock, ipcToken, sessionID, steerDir string) []EnvPair {
	return []EnvPair{
		{Name: "ACE_LAB_IPC_SOCK", Value: ipcSock},
		{Name: "ACE_LAB_IPC_TOKEN", Value: ipcToken},
		{Name: "ACE_LAB_SESSION_ID", Value: sessionID},
		{Name: "ACE_LAB_STEER_DIR", Value: steerDir},
	}
}

func steerPaths(steerDir, acpSessionID string) (queuePath, lockPath string) {
	safe := SanitizeSessionID(acpSessionID)
	queuePath = filepath.Join(steerDir, safe+".queue")
	lockPath = queuePath + ".lock"
	return queuePath, lockPath
}

func withSidecarLock(ctx context.Context, lockPath string, fn func() error) (retErr error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return fmt.Errorf("acp: mkdir steer dir: %w", err)
	}
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("acp: open sidecar lock %s: %w", lockPath, err)
	}
	locked := false
	defer func() {
		var unlockErr error
		if locked {
			if uerr := syscall.Flock(int(lf.Fd()), syscall.LOCK_UN); uerr != nil {
				unlockErr = fmt.Errorf("acp: unlock sidecar %s: %w", lockPath, uerr)
			}
		}
		var closeErr error
		if cerr := lf.Close(); cerr != nil {
			closeErr = fmt.Errorf("acp: close sidecar %s: %w", lockPath, cerr)
		}
		retErr = errors.Join(retErr, unlockErr, closeErr)
	}()

	fd := int(lf.Fd())
	ticker := time.NewTicker(hookFlockPoll)
	defer ticker.Stop()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ferr := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if ferr == nil {
			locked = true
			break
		}
		if errors.Is(ferr, syscall.EINTR) {
			continue
		}
		if !errors.Is(ferr, syscall.EWOULDBLOCK) && !errors.Is(ferr, syscall.EAGAIN) {
			return fmt.Errorf("acp: flock sidecar %s: %w", lockPath, ferr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return fn()
}

// EnqueueSteer appends {"text":"..."}\n to <steerDir>/<safe_acp_sid>.queue while holding
// syscall.Flock(LOCK_EX) on the separate persistent sidecar lockfile <queue>.lock.
func EnqueueSteer(ctx context.Context, steerDir, acpSessionID, text string) error {
	if strings.TrimSpace(steerDir) == "" || strings.TrimSpace(acpSessionID) == "" {
		return errors.New("acp: steerDir and acpSessionID are required")
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("acp: steer text must not be empty")
	}
	queuePath, lockPath := steerPaths(steerDir, acpSessionID)
	line, err := json.Marshal(struct {
		Text string `json:"text"`
	}{Text: text})
	if err != nil {
		return fmt.Errorf("acp: marshal steer entry: %w", err)
	}
	line = append(line, '\n')

	return withSidecarLock(ctx, lockPath, func() (retErr error) {
		qf, oerr := os.OpenFile(queuePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if oerr != nil {
			return fmt.Errorf("acp: open steer queue %s: %w", queuePath, oerr)
		}
		defer func() {
			if cerr := qf.Close(); cerr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("acp: close steer queue: %w", cerr))
			}
		}()
		if _, werr := qf.Write(line); werr != nil {
			return fmt.Errorf("acp: write steer queue: %w", werr)
		}
		if serr := qf.Sync(); serr != nil {
			return fmt.Errorf("acp: sync steer queue: %w", serr)
		}
		return nil
	})
}

// RunPreInvocationHook reads {"conversationId":"<acp_sid>"} from stdin, drains and unlinks
// <steerDir>/<safe_acp_sid>.queue under <queue>.lock LOCK_EX, and writes the injectSteps payload
// (or "{}" when empty) to stdout.
func RunPreInvocationHook(ctx context.Context, stdin io.Reader, stdout io.Writer, steerDir string) error {
	if strings.TrimSpace(steerDir) == "" {
		steerDir = os.Getenv("ACE_LAB_STEER_DIR")
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil {
		return fmt.Errorf("acp: read pre-invocation stdin: %w", err)
	}
	var req struct {
		ConversationID string `json:"conversationId"`
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if jerr := json.Unmarshal(raw, &req); jerr != nil {
			return fmt.Errorf("acp: decode pre-invocation stdin: %w", jerr)
		}
	}
	if strings.TrimSpace(steerDir) == "" || strings.TrimSpace(req.ConversationID) == "" {
		_, werr := io.WriteString(stdout, "{}\n")
		return werr
	}

	queuePath, lockPath := steerPaths(steerDir, req.ConversationID)
	var texts []string
	err = withSidecarLock(ctx, lockPath, func() (retErr error) {
		qf, oerr := os.Open(queuePath)
		if errors.Is(oerr, os.ErrNotExist) {
			return nil
		}
		if oerr != nil {
			return fmt.Errorf("acp: open steer queue for drain: %w", oerr)
		}
		scanner := bufio.NewScanner(qf)
		scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			var item struct {
				Text string `json:"text"`
			}
			if jerr := json.Unmarshal(line, &item); jerr != nil {
				cerr := qf.Close()
				return errors.Join(fmt.Errorf("acp: decode steer line: %w", jerr), cerr)
			}
			if item.Text != "" {
				texts = append(texts, item.Text)
			}
		}
		scanErr := scanner.Err()
		closeErr := qf.Close()
		if scanErr != nil {
			return errors.Join(fmt.Errorf("acp: scan steer queue: %w", scanErr), closeErr)
		}
		if closeErr != nil {
			return fmt.Errorf("acp: close steer queue: %w", closeErr)
		}
		// Unlink .queue while still holding LOCK_EX on the separate persistent .queue.lock.
		if rerr := os.Remove(queuePath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return fmt.Errorf("acp: unlink drained steer queue: %w", rerr)
		}
		return nil
	})
	if err != nil {
		return err
	}

	if len(texts) == 0 {
		_, werr := io.WriteString(stdout, "{}\n")
		return werr
	}
	msg := "[User mid-turn steer]: " + strings.Join(texts, "\n")
	resp := struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
		TerminationBehavior string `json:"terminationBehavior"`
	}{
		TerminationBehavior: "",
	}
	step := struct {
		SystemMessage struct {
			SystemMessage string `json:"systemMessage"`
		} `json:"systemMessage"`
	}{}
	step.SystemMessage.SystemMessage = msg
	resp.InjectSteps = append(resp.InjectSteps, step)

	out, merr := json.Marshal(resp)
	if merr != nil {
		return fmt.Errorf("acp: marshal pre-invocation response: %w", merr)
	}
	out = append(out, '\n')
	_, werr := stdout.Write(out)
	return werr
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
}

// PreToolUseDecision is the JSON response emitted by pre-tool-use-hook.
type PreToolUseDecision struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}

// EvaluatePreToolUse enforces a default-deny policy for native engine tools:
//   - Allows ace_* MCP tools (enforced server-side by Policy Broker).
//   - Unconditionally denies/redirects all native shell/exec/write/edit/patch/delete tools
//     even in act mode so Policy Broker is never bypassed.
//   - Allows explicitly safe read-only native inspection tools ONLY when !disableNativeTools.
//   - Denies all empty or unrecognized native tools by default.
func EvaluatePreToolUse(toolName string, _ policy.SessionContext, nativeShellDenyFatal bool, disableNativeTools ...bool) PreToolUseDecision {
	name := strings.ToLower(strings.TrimSpace(toolName))
	if strings.HasPrefix(name, "ace_") && len(name) > len("ace_") {
		return PreToolUseDecision{Decision: "allow"}
	}
	disableNative := len(disableNativeTools) > 0 && disableNativeTools[0]
	if isNativeShellTool(name) {
		if nativeShellDenyFatal {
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
		if disableNative {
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
		decision := EvaluatePreToolUse(req.effectiveToolName(), pol.Session, pol.NativeShellDenyFatal, pol.DisableNativeTools)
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
