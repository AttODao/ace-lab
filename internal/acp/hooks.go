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
// path component containing only [A-Za-z0-9._-] bytes.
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
	s := b.String()
	if s == "." || s == ".." {
		sum := sha256.Sum256([]byte(raw))
		return "sid_" + hex.EncodeToString(sum[:8])
	}
	return s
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
	safeSID := SanitizeSessionID(sessionID)
	addDir := filepath.Join(runtimeDir, "add-dirs", safeSID)
	agentsDir := filepath.Join(addDir, ".agents")
	if err := os.MkdirAll(agentsDir, 0o700); err != nil {
		return "", fmt.Errorf("acp: mkdir add-dir .agents: %w", err)
	}

	hooks := make(map[string][]HookEntry)
	if spec.SupportsPreToolUseHook {
		argv := append(append([]string{hookBin}, hookArgsPrefix...), "pre-tool-use-hook")
		hooks["PreToolUse"] = []HookEntry{{Command: strings.Join(argv, " "), Argv: argv}}
	}
	if spec.SupportsMidTurnSteer {
		argv := append(append([]string{hookBin}, hookArgsPrefix...), "pre-invocation-hook")
		hooks["PreInvocation"] = []HookEntry{{Command: strings.Join(argv, " "), Argv: argv}}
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

// PreToolUseRequest is the JSON body accepted by /internal/ipc/pre-tool-use.
type PreToolUseRequest struct {
	Tool     string `json:"tool,omitempty"`
	ToolName string `json:"toolName,omitempty"`
	Name     string `json:"name,omitempty"`
	ToolAlt  string `json:"tool_name,omitempty"`
}

func (r PreToolUseRequest) effectiveToolName() string {
	for _, s := range []string{r.Tool, r.ToolName, r.Name, r.ToolAlt} {
		if strings.TrimSpace(s) != "" {
			return strings.ToLower(strings.TrimSpace(s))
		}
	}
	return ""
}

// PreToolUseDecision is the JSON response emitted by pre-tool-use-hook.
type PreToolUseDecision struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}

// EvaluatePreToolUse decides whether a native engine tool call is allowed or redirected to MCP.
func EvaluatePreToolUse(toolName string, pctx policy.SessionContext, nativeShellDenyFatal bool) PreToolUseDecision {
	name := strings.ToLower(strings.TrimSpace(toolName))
	if strings.HasPrefix(name, "ace_") {
		return PreToolUseDecision{Decision: "allow"}
	}
	isShell := isNativeShellTool(name)
	isWrite := isNativeWriteTool(name)
	mutationBlocked := pctx.Mode == "ask_plan" ||
		pctx.EditStrategyMode == "read_only" ||
		pctx.ConsecutiveGateFailures >= 3 ||
		pctx.ReplanRequired

	if isShell && (nativeShellDenyFatal || mutationBlocked) {
		return PreToolUseDecision{
			Decision: "deny",
			Reason:   "Use MCP ace_shell / ace_exec / ace_edit.",
		}
	}
	if isWrite && mutationBlocked {
		return PreToolUseDecision{
			Decision: "deny",
			Reason:   "Write blocked by Policy Broker; use MCP ace_edit or resolve lock.",
		}
	}
	return PreToolUseDecision{Decision: "allow"}
}

func isNativeShellTool(name string) bool {
	switch name {
	case "bash", "sh", "zsh", "shell", "run_command", "terminal", "execute_command", "command":
		return true
	default:
		return false
	}
}

func isNativeWriteTool(name string) bool {
	switch name {
	case "write_file", "edit_file", "replace_file", "create_file", "delete_file", "apply_patch", "multi_edit":
		return true
	default:
		return false
	}
}

// NewPreToolUseIPCHandler serves POST /internal/ipc/pre-tool-use with constant-time bearer auth.
func NewPreToolUseIPCHandler(mcpSrv *mcp.Server, lookup func(sessionID string) (policy.SessionContext, bool, bool)) http.HandlerFunc {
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
		pctx, nativeDeny, ok := lookup(sessionID)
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
		decision := EvaluatePreToolUse(req.effectiveToolName(), pctx, nativeDeny)
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(decision); err != nil {
			return
		}
	}
}

// RunPreToolUseHook reads the tool call JSON from stdin, queries <ipcSock>/internal/ipc/pre-tool-use
// when ipcSock is configured (falling back to local nativeShellDenyFatal denial only when ipcSock is empty),
// and writes {"decision":"allow"|"deny","reason":"..."} to stdout.
func RunPreToolUseHook(ctx context.Context, stdin io.Reader, stdout io.Writer, ipcSock, ipcToken, sessionID string, nativeShellDenyFatal bool) error {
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
		return fmt.Errorf("acp: read pre-tool-use stdin: %w", err)
	}
	var toolReq PreToolUseRequest
	if len(bytes.TrimSpace(raw)) > 0 {
		if jerr := json.Unmarshal(raw, &toolReq); jerr != nil {
			return fmt.Errorf("acp: decode pre-tool-use stdin: %w", jerr)
		}
	}

	var decision PreToolUseDecision
	if strings.TrimSpace(ipcSock) != "" {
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
			return fmt.Errorf("acp: marshal pre-tool-use request: %w", merr)
		}
		hreq, rerr := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix"+PreToolUseIPCPath, bytes.NewReader(reqBody))
		if rerr != nil {
			return fmt.Errorf("acp: build pre-tool-use IPC request: %w", rerr)
		}
		hreq.Header.Set("Content-Type", "application/json")
		hreq.Header.Set("Authorization", "Bearer "+ipcToken)
		hreq.Header.Set("X-Ace-Session-ID", sessionID)

		resp, derr := client.Do(hreq)
		if derr != nil {
			return fmt.Errorf("acp: pre-tool-use IPC failed: %w", derr)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		closeErr := resp.Body.Close()
		if readErr != nil {
			return errors.Join(fmt.Errorf("acp: read pre-tool-use IPC response: %w", readErr), closeErr)
		}
		if closeErr != nil {
			return fmt.Errorf("acp: close pre-tool-use IPC response: %w", closeErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("acp: pre-tool-use IPC HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		if jerr := json.Unmarshal(body, &decision); jerr != nil {
			return fmt.Errorf("acp: decode pre-tool-use decision: %w", jerr)
		}
	} else {
		decision = EvaluatePreToolUse(toolReq.effectiveToolName(), policy.SessionContext{SessionID: sessionID}, nativeShellDenyFatal)
	}

	out, merr := json.Marshal(decision)
	if merr != nil {
		return fmt.Errorf("acp: marshal pre-tool-use decision: %w", merr)
	}
	out = append(out, '\n')
	_, werr := stdout.Write(out)
	return werr
}
