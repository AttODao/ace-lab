// Command ace-fake-acp is a test-only standalone ACP JSON-RPC 2.0 subprocess binary
// supporting --add-dir .agents/hooks.json execution, --run-hook helper mode,
// fake_ready readiness frames, and all test directives specified in design.md §5.6.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/mcp"
)

type fakeSession struct {
	cwd           string
	mcpServers    []acp.MCPServerSpec
	staticPrefix  string
	history       []string
	configOptions []acp.SessionConfigOption
}

func defaultFakeConfigOptions() []acp.SessionConfigOption {
	rawLevels := strings.TrimSpace(os.Getenv("ACE_FAKE_THOUGHT_LEVELS"))
	if strings.EqualFold(rawLevels, "none") {
		return nil
	}
	levels := []string{"low", "medium", "high", "xhigh"}
	if rawLevels != "" {
		var parsed []string
		for _, part := range strings.Split(rawLevels, ",") {
			if v := strings.TrimSpace(part); v != "" {
				parsed = append(parsed, v)
			}
		}
		if len(parsed) > 0 {
			levels = parsed
		}
	}
	opts := make([]acp.SessionConfigOptionValue, 0, len(levels))
	curVal := strings.TrimSpace(os.Getenv("ACE_FAKE_THOUGHT_CURRENT"))
	hasCurrent := false
	hasHigh := false
	for _, lv := range levels {
		label := strings.ToUpper(lv[:1]) + lv[1:]
		if lv == "xhigh" {
			label = "XHigh"
		}
		opts = append(opts, acp.SessionConfigOptionValue{Value: lv, Name: label})
		if curVal != "" && lv == curVal {
			hasCurrent = true
		}
		if lv == "high" {
			hasHigh = true
		}
	}
	if !hasCurrent {
		if hasHigh {
			curVal = "high"
		} else {
			curVal = levels[0]
		}
	}
	return []acp.SessionConfigOption{
		{
			ID:           "thought_level",
			Name:         "Thought Level",
			Category:     "thought_level",
			Type:         "select",
			CurrentValue: curVal,
			Options:      opts,
		},
	}
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(v string) error {
	if trimmed := strings.TrimSpace(v); trimmed != "" {
		*s = append(*s, trimmed)
	}
	return nil
}

func cloneFakeConfigOptions(src []acp.SessionConfigOption) []acp.SessionConfigOption {
	if len(src) == 0 {
		return nil
	}
	out := make([]acp.SessionConfigOption, len(src))
	for i, opt := range src {
		cp := opt
		if len(opt.Options) > 0 {
			cp.Options = append([]acp.SessionConfigOptionValue(nil), opt.Options...)
		}
		out[i] = cp
	}
	return out
}

type fakeServer struct {
	addDirs     []string
	captureFile string
	stateDir    string

	outMu sync.Mutex
	out   io.Writer

	capMu sync.Mutex

	pendingMu sync.Mutex
	nextReqID int64
	pending   map[string]chan acp.WireMessage
	eofClosed bool

	wg sync.WaitGroup

	mu       sync.Mutex
	sessions map[string]*fakeSession
	nextSID  int
}

func main() {
	if err := runMain(os.Args[1:]); err != nil {
		if _, werr := fmt.Fprintf(os.Stderr, "ace-fake-acp: %v\n", err); werr != nil {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

// parkForever blocks indefinitely using a long-period ticker so Go's runtime
// deadlock detector never terminates parked helper processes prematurely.
func parkForever() {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for range ticker.C {
	}
}

func runMain(args []string) error {
	// Internal self-reexec modes for process-group / SIG_IGN grandchild tests.
	if len(args) >= 1 && args[0] == "--fake-sleep" {
		parkForever()
		return nil
	}
	if len(args) >= 2 && args[0] == "--sigign-grandchild" {
		return runSigIgnGrandchild(args[1])
	}
	if len(args) >= 2 && args[0] == "--sigign-leaf" {
		return runSigIgnLeaf(args[1])
	}
	if len(args) >= 2 && args[0] == "ctl" && args[1] == "mcp-stdio" {
		fs := flag.NewFlagSet("mcp-stdio", flag.ContinueOnError)
		sess := fs.String("session", os.Getenv("ACE_LAB_SESSION_ID"), "session ID")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		return mcp.ProxyStdioToUnixIPC(
			context.Background(),
			os.Getenv("ACE_LAB_IPC_SOCK"),
			*sess,
			os.Getenv("ACE_LAB_IPC_TOKEN"),
			os.Stdin,
			os.Stdout,
		)
	}

	fs := flag.NewFlagSet("ace-fake-acp", flag.ContinueOnError)
	var addDirs stringSliceFlag
	fs.Var(&addDirs, "add-dir", "directory containing .agents/hooks.json or .agents/skills (repeatable)")
	runHook := fs.String("run-hook", "", "execute hook helper (pre-invocation-hook, post-invocation-hook, stop-hook, or pre-tool-use-hook)")
	captureFile := fs.String("capture-file", os.Getenv("ACE_FAKE_CAPTURE_FILE"), "optional JSONL file recording received wire frames")
	stateDir := fs.String("state-dir", os.Getenv("ACE_FAKE_STATE_DIR"), "optional state directory for *_ONCE directives")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *runHook != "" {
		ctx := context.Background()
		switch *runHook {
		case "pre-invocation-hook":
			return acp.RunPreInvocationHook(ctx, os.Stdin, os.Stdout, os.Getenv("ACE_LAB_STEER_DIR"))
		case "post-invocation-hook":
			return acp.RunPostInvocationHook(ctx, os.Stdin, os.Stdout, os.Getenv("ACE_LAB_STEER_DIR"))
		case "stop-hook":
			return acp.RunStopHook(ctx, os.Stdin, os.Stdout, os.Getenv("ACE_LAB_STEER_DIR"))
		case "pre-tool-use-hook":
			nativeDeny := os.Getenv("ACE_FAKE_NATIVE_SHELL_DENY_FATAL") == "true"
			return acp.RunPreToolUseHook(ctx, os.Stdin, os.Stdout,
				os.Getenv("ACE_LAB_IPC_SOCK"),
				os.Getenv("ACE_LAB_IPC_TOKEN"),
				os.Getenv("ACE_LAB_SESSION_ID"),
				nativeDeny,
			)
		default:
			return fmt.Errorf("unknown --run-hook %q", *runHook)
		}
	}

	srv := &fakeServer{
		addDirs:     append([]string(nil), addDirs...),
		captureFile: *captureFile,
		stateDir:    *stateDir,
		out:         os.Stdout,
		pending:     make(map[string]chan acp.WireMessage),
		sessions:    make(map[string]*fakeSession),
	}
	if srv.captureFile != "" {
		srv.recordCapture(map[string]any{
			"kind": "process_start",
			"args": os.Args,
			"env":  os.Environ(),
		})
	}
	return srv.serve(os.Stdin)
}

func runSigIgnGrandchild(pidFile string) error {
	signal.Ignore(syscall.SIGTERM)
	if err := appendPIDFsync(pidFile, os.Getpid()); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	leaf := exec.Command(exe, "--sigign-leaf", pidFile)
	readyR, readyW, err := os.Pipe()
	if err != nil {
		return err
	}
	leaf.ExtraFiles = []*os.File{readyW}
	if err := leaf.Start(); err != nil {
		c1 := readyR.Close()
		c2 := readyW.Close()
		return errors.Join(err, c1, c2)
	}
	if err := readyW.Close(); err != nil {
		c1 := readyR.Close()
		return errors.Join(err, c1)
	}
	buf := make([]byte, 16)
	if _, err := io.ReadFull(readyR, buf[:2]); err != nil {
		c1 := readyR.Close()
		return errors.Join(fmt.Errorf("wait leaf ready: %w", err), c1)
	}
	if err := readyR.Close(); err != nil {
		return err
	}
	// Signal parent (fd 3) that both grandchild and great-grandchild have SIG_IGN installed and PIDs fsynced.
	parentPipe := os.NewFile(3, "parent-ready")
	if parentPipe != nil {
		if _, err := parentPipe.Write([]byte("OK")); err != nil {
			c1 := parentPipe.Close()
			return errors.Join(err, c1)
		}
		if err := parentPipe.Close(); err != nil {
			return err
		}
	}
	parkForever()
	return nil
}

func runSigIgnLeaf(pidFile string) error {
	signal.Ignore(syscall.SIGTERM)
	if err := appendPIDFsync(pidFile, os.Getpid()); err != nil {
		return err
	}
	parentPipe := os.NewFile(3, "grandchild-ready")
	if parentPipe != nil {
		if _, err := parentPipe.Write([]byte("OK")); err != nil {
			c1 := parentPipe.Close()
			return errors.Join(err, c1)
		}
		if err := parentPipe.Close(); err != nil {
			return err
		}
	}
	parkForever()
	return nil
}

func appendPIDFsync(path string, pid int) (retErr error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); cerr != nil {
			retErr = errors.Join(retErr, cerr)
		}
	}()
	if _, err := fmt.Fprintf(f, "%d\n", pid); err != nil {
		return err
	}
	return f.Sync()
}

func (s *fakeServer) recordCapture(entry any) {
	if s.captureFile == "" {
		return
	}
	s.capMu.Lock()
	defer s.capMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.captureFile), 0o700); err != nil {
		return
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	data = append(data, '\n')
	f, err := os.OpenFile(s.captureFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	if _, werr := f.Write(data); werr != nil {
		if cerr := f.Close(); cerr != nil {
			return
		}
		return
	}
	if serr := f.Sync(); serr != nil {
		if cerr := f.Close(); cerr != nil {
			return
		}
		return
	}
	if cerr := f.Close(); cerr != nil {
		return
	}
}

func (s *fakeServer) sendJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	s.outMu.Lock()
	defer s.outMu.Unlock()
	_, err = s.out.Write(data)
	return err
}

func (s *fakeServer) sendUpdate(sid, kind, ready, text string) error {
	params := map[string]any{"sessionId": sid}
	if kind != "" {
		params["kind"] = kind
	}
	if ready != "" {
		params["ready"] = ready
	}
	if text != "" {
		params["text"] = text
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return s.sendJSON(acp.WireMessage{
		JSONRPC: acp.JSONRPCVersion,
		Method:  "session/update",
		Params:  raw,
	})
}

func (s *fakeServer) replyResult(id json.RawMessage, result any) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return s.sendJSON(acp.WireMessage{
		JSONRPC: acp.JSONRPCVersion,
		ID:      id,
		Result:  raw,
	})
}

func (s *fakeServer) replyError(id json.RawMessage, code int, msg string) error {
	return s.sendJSON(acp.WireMessage{
		JSONRPC: acp.JSONRPCVersion,
		ID:      id,
		Error:   &acp.RPCError{Code: code, Message: msg},
	})
}

func (s *fakeServer) serve(r io.Reader) error {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var msg acp.WireMessage
			if jerr := json.Unmarshal(trimmed, &msg); jerr != nil {
				return fmt.Errorf("decode wire message: %w", jerr)
			}
			s.recordCapture(map[string]any{
				"kind": "wire_in",
				"msg":  json.RawMessage(append([]byte(nil), trimmed...)),
			})
			if msg.Method == "" && len(bytes.TrimSpace(msg.ID)) > 0 {
				key := string(bytes.TrimSpace(msg.ID))
				s.pendingMu.Lock()
				ch, ok := s.pending[key]
				if ok {
					delete(s.pending, key)
				}
				s.pendingMu.Unlock()
				if ok {
					ch <- msg
					close(ch)
				}
			} else if msg.Method == "session/prompt" {
				// Run prompts concurrently with the stdin reader so engine->client callbacks
				// (session/request_permission, session/questions) can receive replies.
				s.wg.Add(1)
				go func(m acp.WireMessage) {
					defer s.wg.Done()
					if herr := s.handleMessage(m); herr != nil {
						if _, werr := fmt.Fprintf(os.Stderr, "ace-fake-acp: prompt error: %v\n", herr); werr != nil {
							return
						}
					}
				}(msg)
			} else if herr := s.handleMessage(msg); herr != nil {
				return herr
			}
		}
		if errors.Is(err, io.EOF) {
			s.closeAllPending()
			s.wg.Wait()
			return nil
		}
		if err != nil {
			s.closeAllPending()
			s.wg.Wait()
			return err
		}
	}
}

func (s *fakeServer) closeAllPending() {
	s.pendingMu.Lock()
	s.eofClosed = true
	for k, ch := range s.pending {
		delete(s.pending, k)
		close(ch)
	}
	s.pendingMu.Unlock()
}

func (s *fakeServer) callClient(method string, params any) (json.RawMessage, error) {
	pBytes, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	s.pendingMu.Lock()
	if s.eofClosed {
		s.pendingMu.Unlock()
		return nil, errors.New("client stdin closed")
	}
	s.nextReqID++
	key := fmt.Sprintf("\"srv-%d\"", s.nextReqID)
	ch := make(chan acp.WireMessage, 1)
	s.pending[key] = ch
	s.pendingMu.Unlock()

	if werr := s.sendJSON(acp.WireMessage{
		JSONRPC: acp.JSONRPCVersion,
		ID:      json.RawMessage(key),
		Method:  method,
		Params:  pBytes,
	}); werr != nil {
		s.pendingMu.Lock()
		delete(s.pending, key)
		s.pendingMu.Unlock()
		return nil, werr
	}
	resp, ok := <-ch
	if !ok {
		return nil, errors.New("client closed before responding to " + method)
	}
	if resp.Error != nil {
		return nil, resp.Error
	}
	return resp.Result, nil
}

func extractStaticPrefix(meta map[string]any) string {
	if meta == nil {
		return ""
	}
	ag, ok := meta["antigravity"].(map[string]any)
	if !ok {
		return ""
	}
	sp, ok := ag["systemPrompt"].(map[string]any)
	if !ok {
		return ""
	}
	appendText, _ := sp["append"].(string)
	return appendText
}

func (s *fakeServer) handleMessage(msg acp.WireMessage) error {
	if msg.Method == "" {
		return nil
	}
	switch msg.Method {
	case "initialize":
		var res acp.InitializeResult
		res.ProtocolVersion = acp.ProtocolVersion
		res.AgentCapabilities.PromptCapabilities.Image = true
		res.AgentCapabilities.PromptCapabilities.EmbeddedContext = true
		res.AgentCapabilities.Meta = map[string]json.RawMessage{
			"antigravity": json.RawMessage(`{"systemPrompt":{"append":true}}`),
		}
		return s.replyResult(msg.ID, res)

	case "session/new":
		var params acp.SessionNewParams
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			return s.replyError(msg.ID, -32602, err.Error())
		}
		opts := defaultFakeConfigOptions()
		s.mu.Lock()
		s.nextSID++
		sid := fmt.Sprintf("fake-acp-sid-%d", s.nextSID)
		s.sessions[sid] = &fakeSession{
			cwd:           params.Cwd,
			mcpServers:    params.MCPServers,
			staticPrefix:  extractStaticPrefix(params.Meta),
			configOptions: opts,
		}
		s.mu.Unlock()
		return s.replyResult(msg.ID, acp.SessionIDResult{
			SessionID:     sid,
			ConfigOptions: cloneFakeConfigOptions(opts),
		})

	case "session/load":
		var params acp.SessionLoadParams
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			return s.replyError(msg.ID, -32602, err.Error())
		}
		s.mu.Lock()
		sess, ok := s.sessions[params.SessionID]
		if !ok {
			sess = &fakeSession{
				staticPrefix:  extractStaticPrefix(params.Meta),
				configOptions: defaultFakeConfigOptions(),
			}
			s.sessions[params.SessionID] = sess
		} else {
			if p := extractStaticPrefix(params.Meta); p != "" {
				sess.staticPrefix = p
			}
			if len(sess.configOptions) == 0 {
				sess.configOptions = defaultFakeConfigOptions()
			}
		}
		sess.cwd = params.Cwd
		sess.mcpServers = params.MCPServers
		opts := cloneFakeConfigOptions(sess.configOptions)
		s.mu.Unlock()
		return s.replyResult(msg.ID, acp.SessionIDResult{
			SessionID:     params.SessionID,
			ConfigOptions: opts,
		})

	case "session/fork":
		var params acp.SessionForkParams
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			return s.replyError(msg.ID, -32602, err.Error())
		}
		if params.Cwd == "" || len(params.MCPServers) == 0 {
			return s.replyError(msg.ID, -32602, "cwd and mcpServers required for session/fork")
		}
		s.mu.Lock()
		s.nextSID++
		sid := fmt.Sprintf("fake-fork-sid-%d", s.nextSID)
		var clonedHistory []string
		var clonedPrefix string
		var clonedOpts []acp.SessionConfigOption
		if parent, ok := s.sessions[params.SessionID]; ok {
			clonedHistory = append([]string(nil), parent.history...)
			clonedPrefix = parent.staticPrefix
			clonedOpts = cloneFakeConfigOptions(parent.configOptions)
		}
		if len(clonedOpts) == 0 {
			clonedOpts = defaultFakeConfigOptions()
		}
		s.sessions[sid] = &fakeSession{
			cwd:           params.Cwd,
			mcpServers:    params.MCPServers,
			staticPrefix:  clonedPrefix,
			history:       clonedHistory,
			configOptions: clonedOpts,
		}
		opts := cloneFakeConfigOptions(clonedOpts)
		s.mu.Unlock()
		return s.replyResult(msg.ID, acp.SessionIDResult{
			SessionID:     sid,
			ConfigOptions: opts,
		})

	case "session/set_config_option":
		var params acp.SessionSetConfigOptionParams
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			return s.replyError(msg.ID, -32602, err.Error())
		}
		s.mu.Lock()
		sess, ok := s.sessions[params.SessionID]
		if !ok {
			s.mu.Unlock()
			return s.replyError(msg.ID, -32602, "unknown sessionId: "+params.SessionID)
		}
		optIdx := -1
		for i := range sess.configOptions {
			if sess.configOptions[i].ID == params.ConfigID {
				optIdx = i
				break
			}
		}
		if optIdx < 0 {
			s.mu.Unlock()
			return s.replyError(msg.ID, -32602, "unknown configId: "+params.ConfigID)
		}
		validVal := false
		for _, v := range sess.configOptions[optIdx].Options {
			if v.Value == params.Value {
				validVal = true
				break
			}
		}
		if !validVal {
			s.mu.Unlock()
			return s.replyError(msg.ID, -32602, "unknown value for "+params.ConfigID+": "+params.Value)
		}
		sess.configOptions[optIdx].CurrentValue = params.Value
		updated := cloneFakeConfigOptions(sess.configOptions)
		s.mu.Unlock()
		return s.replyResult(msg.ID, acp.SessionSetConfigOptionResult{ConfigOptions: updated})

	case "session/cancel":
		// Notification; never send a response.
		return nil

	case "session/prompt":
		var params acp.SessionPromptParams
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			return s.replyError(msg.ID, -32602, err.Error())
		}
		return s.handlePrompt(msg.ID, params)

	default:
		if len(bytes.TrimSpace(msg.ID)) > 0 {
			return s.replyError(msg.ID, -32601, "method not found: "+msg.Method)
		}
		return nil
	}
}

func (s *fakeServer) onceTriggered(key string) bool {
	if s.stateDir == "" {
		return false
	}
	if err := os.MkdirAll(s.stateDir, 0o700); err != nil {
		return false
	}
	marker := filepath.Join(s.stateDir, "once-"+acp.SanitizeSessionID(key))
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return true
	}
	if cerr := f.Close(); cerr != nil {
		return false
	}
	return false
}

func (s *fakeServer) handlePrompt(id json.RawMessage, params acp.SessionPromptParams) error {
	var textParts []string
	for _, b := range params.Prompt {
		if b.Type == "text" {
			textParts = append(textParts, b.Text)
		}
	}
	fullText := strings.Join(textParts, "\n")
	directiveText := stripUntrustedHistoryBlocks(fullText)

	if strings.HasPrefix(fullText, "Produce a concise structured /handoff summary") {
		s.mu.Lock()
		if sess, ok := s.sessions[params.SessionID]; ok {
			sess.history = append(sess.history, fullText)
		}
		s.mu.Unlock()
		return s.replyResult(id, acp.SessionPromptResult{StopReason: "end_turn", Text: "handoff summary: preserved context"})
	}

	if strings.Contains(directiveText, "[FAKE:MID_JSON_EXIT_137_ALWAYS]") {
		s.dirtyWorktreeFile(params.SessionID, "dirty.txt", "partial crash work\n")
		s.outMu.Lock()
		_, werr := io.WriteString(s.out, `{"jsonrpc":"2.0","method":"session/up`)
		s.outMu.Unlock()
		if werr != nil {
			return werr
		}
		os.Exit(137)
	}

	if strings.Contains(directiveText, "[FAKE:MID_JSON_EXIT_137]") {
		if !s.onceTriggered("mid_json_exit_137") {
			s.dirtyWorktreeFile(params.SessionID, "dirty.txt", "surviving edit\n")
			s.outMu.Lock()
			_, werr := io.WriteString(s.out, `{"jsonrpc":"2.0","method":"session/up`)
			s.outMu.Unlock()
			if werr != nil {
				return werr
			}
			os.Exit(137)
		}
		return s.replyResult(id, acp.SessionPromptResult{StopReason: "end_turn", Text: "recovered after mid-json crash"})
	}

	if strings.Contains(directiveText, "[FAKE:ERROR_-32603_ONCE]") {
		if !s.onceTriggered("error_32603_once") {
			return s.replyError(id, -32603, "simulated internal error")
		}
		return s.replyResult(id, acp.SessionPromptResult{StopReason: "end_turn", Text: "recovered after -32603"})
	}

	if strings.Contains(directiveText, "[FAKE:EMPTY_SUCCESS_ONCE]") {
		if !s.onceTriggered("empty_success_once") {
			return s.replyResult(id, acp.SessionPromptResult{StopReason: "end_turn"})
		}
		return s.replyResult(id, acp.SessionPromptResult{StopReason: "end_turn", Text: "recovered after empty success"})
	}

	if strings.Contains(directiveText, "[FAKE:INLINE_API_ERROR_ONCE]") {
		if !s.onceTriggered("inline_api_error_once") {
			return s.replyResult(id, acp.SessionPromptResult{
				StopReason: "end_turn",
				Text:       "API Error: upstream overloaded_error (529)",
			})
		}
		return s.replyResult(id, acp.SessionPromptResult{StopReason: "end_turn", Text: "recovered after inline api error"})
	}

	if strings.Contains(directiveText, "[FAKE:STDERR_FLOOD_256K]") {
		const total = 262144
		buf := make([]byte, total)
		for i := range buf {
			buf[i] = byte('A' + (i % 26))
		}
		if _, err := os.Stderr.Write(buf); err != nil {
			return err
		}
		return s.replyResult(id, acp.SessionPromptResult{StopReason: "end_turn", Text: "stderr flood complete"})
	}

	if pidFile, ok := extractDirectiveArg(directiveText, "SPAWN_GRANDCHILD_SLEEP"); ok {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		child := exec.Command(exe, "--fake-sleep")
		if err := child.Start(); err != nil {
			return err
		}
		if err := appendPIDFsync(pidFile, os.Getpid()); err != nil {
			return err
		}
		if err := appendPIDFsync(pidFile, child.Process.Pid); err != nil {
			return err
		}
		if err := s.sendUpdate(params.SessionID, "fake_ready", "grandchild_armed", ""); err != nil {
			return err
		}
		parkForever()
		return nil
	}

	if pidFile, ok := extractDirectiveArg(directiveText, "SPAWN_SIGIGN_GRANDCHILD"); ok {
		if err := appendPIDFsync(pidFile, os.Getpid()); err != nil {
			return err
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		gc := exec.Command(exe, "--sigign-grandchild", pidFile)
		readyR, readyW, err := os.Pipe()
		if err != nil {
			return err
		}
		gc.ExtraFiles = []*os.File{readyW}
		if err := gc.Start(); err != nil {
			c1 := readyR.Close()
			c2 := readyW.Close()
			return errors.Join(err, c1, c2)
		}
		if err := readyW.Close(); err != nil {
			c1 := readyR.Close()
			return errors.Join(err, c1)
		}
		buf := make([]byte, 16)
		if _, err := io.ReadFull(readyR, buf[:2]); err != nil {
			c1 := readyR.Close()
			return errors.Join(fmt.Errorf("wait grandchild sigign ready: %w", err), c1)
		}
		if err := readyR.Close(); err != nil {
			return err
		}
		if err := s.sendUpdate(params.SessionID, "fake_ready", "grandchild_armed", ""); err != nil {
			return err
		}
		parkForever()
		return nil
	}

	if pidFile, ok := extractDirectiveArg(directiveText, "HANG_STDOUT"); ok {
		if err := appendPIDFsync(pidFile, os.Getpid()); err != nil {
			return err
		}
		if err := s.sendUpdate(params.SessionID, "fake_ready", "hang_stdout", ""); err != nil {
			return err
		}
		parkForever()
		return nil
	}

	if ctrlSock, ok := extractDirectiveArg(directiveText, "HEARTBEAT_STREAM"); ok {
		return s.runHeartbeatStream(id, params.SessionID, ctrlSock)
	}

	if releasePath, ok := extractDirectiveArg(directiveText, "WAIT_RELEASE"); ok {
		if err := s.sendUpdate(params.SessionID, "fake_ready", "wait_release", ""); err != nil {
			return err
		}
		if err := waitForFile(releasePath); err != nil {
			return err
		}
		if !strings.Contains(directiveText, "[FAKE:STOP_HOOK") && !strings.Contains(directiveText, "[FAKE:EMIT_UPDATES:") {
			return s.replyResult(id, acp.SessionPromptResult{StopReason: "end_turn", Text: "released: " + fullText})
		}
	}

	if rawUpdates, ok := extractDirectiveJSON(directiveText, "EMIT_UPDATES", '[', ']'); ok {
		var items []map[string]any
		if err := json.Unmarshal([]byte(rawUpdates), &items); err != nil {
			return s.replyError(id, -32602, "invalid EMIT_UPDATES JSON: "+err.Error())
		}
		for _, item := range items {
			if item == nil {
				continue
			}
			if _, exists := item["sessionId"]; !exists {
				item["sessionId"] = params.SessionID
			}
			rawItem, merr := json.Marshal(item)
			if merr != nil {
				return s.replyError(id, -32603, "marshal emitted update: "+merr.Error())
			}
			if serr := s.sendJSON(acp.WireMessage{
				JSONRPC: acp.JSONRPCVersion,
				Method:  "session/update",
				Params:  rawItem,
			}); serr != nil {
				return serr
			}
		}
		if !strings.Contains(directiveText, "[FAKE:STOP_HOOK") {
			return s.replyResult(id, acp.SessionPromptResult{StopReason: "end_turn", Text: "updates emitted"})
		}
	}

	if rawStop, ok := extractDirectiveJSON(directiveText, "STOP_HOOK_TWICE", '{', '}'); ok {
		payload, perr := buildFakeStopHookPayload(params.SessionID, rawStop)
		if perr != nil {
			return s.replyError(id, -32602, "invalid STOP_HOOK_TWICE JSON: "+perr.Error())
		}
		firstOut, herr1 := s.runHook("Stop", payload)
		if herr1 != nil {
			return s.replyError(id, -32603, "Stop hook (1st) failed: "+herr1.Error())
		}
		secondOut, herr2 := s.runHook("Stop", payload)
		if herr2 != nil {
			return s.replyError(id, -32603, "Stop hook (2nd) failed: "+herr2.Error())
		}
		return s.replyResult(id, acp.SessionPromptResult{
			StopReason: "end_turn",
			Text:       strings.TrimSpace(string(firstOut)) + "\n" + strings.TrimSpace(string(secondOut)),
		})
	}

	if rawStop, ok := extractDirectiveJSON(directiveText, "STOP_HOOK", '{', '}'); ok {
		payload, perr := buildFakeStopHookPayload(params.SessionID, rawStop)
		if perr != nil {
			return s.replyError(id, -32602, "invalid STOP_HOOK JSON: "+perr.Error())
		}
		out, herr := s.runHook("Stop", payload)
		if herr != nil {
			return s.replyError(id, -32603, "Stop hook failed: "+herr.Error())
		}
		return s.replyResult(id, acp.SessionPromptResult{
			StopReason: "end_turn",
			Text:       strings.TrimSpace(string(out)),
		})
	}

	if strings.Contains(directiveText, "[FAKE:STOP_HOOK]") {
		payload, perr := buildFakeStopHookPayload(params.SessionID, "")
		if perr != nil {
			return s.replyError(id, -32602, "invalid STOP_HOOK payload: "+perr.Error())
		}
		out, herr := s.runHook("Stop", payload)
		if herr != nil {
			return s.replyError(id, -32603, "Stop hook failed: "+herr.Error())
		}
		return s.replyResult(id, acp.SessionPromptResult{
			StopReason: "end_turn",
			Text:       strings.TrimSpace(string(out)),
		})
	}

	if strings.Contains(directiveText, "[FAKE:HOLD_SIBLING]") {
		if err := s.sendUpdate(params.SessionID, "fake_ready", "sibling_alive", ""); err != nil {
			return err
		}
		parkForever()
		return nil
	}

	if strings.Contains(directiveText, "[FAKE:WAIT_STEER]") {
		if err := s.sendUpdate(params.SessionID, "fake_ready", "wait_steer", ""); err != nil {
			return err
		}
		steered, err := s.pollPreInvocationHook(params.SessionID)
		if err != nil {
			return s.replyError(id, -32603, err.Error())
		}
		if err := s.sendUpdate(params.SessionID, "delta", "", steered); err != nil {
			return err
		}
		return s.replyResult(id, acp.SessionPromptResult{StopReason: "end_turn", Text: "steered: " + steered})
	}

	if strings.Contains(directiveText, "[FAKE:PRE_TOOL_NATIVE_SHELL]") {
		dec, err := s.runHook("PreToolUse", map[string]any{"tool": "bash", "input": map[string]string{"cmd": "ls"}})
		if err != nil {
			return s.replyError(id, -32603, "PreToolUse hook failed: "+err.Error())
		}
		var parsed acp.PreToolUseDecision
		if jerr := json.Unmarshal(dec, &parsed); jerr != nil {
			return s.replyError(id, -32603, "decode PreToolUse decision: "+jerr.Error())
		}
		if parsed.Decision != "deny" {
			return s.replyError(id, -32603, fmt.Sprintf("expected PreToolUse deny, got %q", parsed.Decision))
		}
		mcpOut, merr := s.callMCPTool(params.SessionID, "ace_shell", map[string]string{"cmd": "echo from-ace-shell"})
		if merr != nil {
			return s.replyError(id, -32603, "ace_shell fallback failed: "+merr.Error())
		}
		if err := s.sendUpdate(params.SessionID, "delta", "", mcpOut); err != nil {
			return err
		}
		return s.replyResult(id, acp.SessionPromptResult{
			StopReason: "end_turn",
			Text:       fmt.Sprintf("denied(%s) -> ace_shell(%s)", parsed.Reason, strings.TrimSpace(mcpOut)),
			ToolCalls:  1,
		})
	}

	if rest, ok := extractCallMCPDirective(directiveText); ok {
		toolName, rawArgs, found := strings.Cut(rest, ":")
		if !found {
			return s.replyError(id, -32602, "CALL_MCP requires tool:json_args")
		}
		var argObj any
		if err := json.Unmarshal([]byte(rawArgs), &argObj); err != nil {
			return s.replyError(id, -32602, "invalid CALL_MCP JSON: "+err.Error())
		}
		out, err := s.callMCPTool(params.SessionID, toolName, argObj)
		if err != nil {
			return s.replyError(id, -32603, err.Error())
		}
		return s.replyResult(id, acp.SessionPromptResult{StopReason: "end_turn", Text: out, ToolCalls: 1})
	}

	if strings.Contains(directiveText, "[FAKE:REQUEST_PERMISSION]") {
		raw, err := s.callClient("session/request_permission", acp.PermissionRequest{
			SessionID: params.SessionID,
			ToolName:  "ace_shell",
			Options: []acp.PermissionOption{
				{OptionID: "deny-once", Name: "Deny", Kind: "reject"},
				{OptionID: "allow-once", Name: "Allow Once", Kind: "allow_once"},
			},
		})
		if err != nil {
			return s.replyError(id, -32603, "permission callback failed: "+err.Error())
		}
		var resp acp.PermissionResponse
		if jerr := json.Unmarshal(raw, &resp); jerr != nil {
			return s.replyError(id, -32603, "decode permission response: "+jerr.Error())
		}
		return s.replyResult(id, acp.SessionPromptResult{
			StopReason: "end_turn",
			Text:       fmt.Sprintf("permission=%s:%s", resp.Outcome.Outcome, resp.Outcome.OptionID),
		})
	}

	if strings.Contains(directiveText, "[FAKE:ASK_QUESTIONS]") {
		raw, err := s.callClient("session/questions", acp.QuestionsRequest{
			SessionID: params.SessionID,
			Questions: []acp.QuestionItem{
				{ID: "q1", Prompt: "Pick mode?", Options: []string{"fast", "thorough"}, Default: "thorough"},
			},
		})
		if err != nil {
			return s.replyError(id, -32603, "questions callback failed: "+err.Error())
		}
		var resp acp.QuestionsResponse
		if jerr := json.Unmarshal(raw, &resp); jerr != nil {
			return s.replyError(id, -32603, "decode questions response: "+jerr.Error())
		}
		ansJSON, merr := json.Marshal(resp.Answers)
		if merr != nil {
			return s.replyError(id, -32603, "marshal answers: "+merr.Error())
		}
		return s.replyResult(id, acp.SessionPromptResult{
			StopReason: "end_turn",
			Text:       "answers=" + string(ansJSON),
		})
	}

	if strings.Contains(directiveText, "[FAKE:AUTONOMOUS_DECISION]") {
		reply := "Proceeding unattended.\n" +
			`<autonomous-decision>{"topic":"logging","decision":"preserve structured json","rationale":"matches existing daemon format","impact":"low"}</autonomous-decision>`
		return s.replyResult(id, acp.SessionPromptResult{StopReason: "end_turn", Text: reply})
	}

	s.mu.Lock()
	sess, ok := s.sessions[params.SessionID]
	var prior []string
	var prefix string
	if ok {
		prior = append([]string(nil), sess.history...)
		prefix = sess.staticPrefix
		sess.history = append(sess.history, fullText)
	}
	s.mu.Unlock()
	replyText := "echo: " + fullText
	if prefix != "" || len(prior) > 0 {
		replyText = fmt.Sprintf("echo: %s [session=%s prefix=%q history=%s]", fullText, params.SessionID, prefix, strings.Join(prior, " | "))
	}
	return s.replyResult(id, acp.SessionPromptResult{StopReason: "end_turn", Text: replyText})
}

func (s *fakeServer) dirtyWorktreeFile(sid, name, content string) {
	s.mu.Lock()
	var cwd string
	if sess, ok := s.sessions[sid]; ok {
		cwd = sess.cwd
	}
	s.mu.Unlock()
	if cwd == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(cwd, name), []byte(content), 0o600); err != nil {
		return
	}
}

func (s *fakeServer) runHeartbeatStream(id json.RawMessage, sid, ctrlSock string) error {
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := ln.Close(); cerr != nil {
			return
		}
		if rerr := os.Remove(ctrlSock); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return
		}
	}()
	if err := s.sendUpdate(sid, "fake_ready", "heartbeat_stream", ""); err != nil {
		return err
	}
	conn, err := ln.Accept()
	if err != nil {
		return err
	}
	defer func() {
		if cerr := conn.Close(); cerr != nil {
			return
		}
	}()
	br := bufio.NewReader(conn)
	hbCount := 0
	for {
		line, rerr := br.ReadString('\n')
		cmd := strings.TrimSpace(line)
		switch cmd {
		case "hb":
			hbCount++
			if uerr := s.sendUpdate(sid, "heartbeat", "", fmt.Sprintf("hb-%d", hbCount)); uerr != nil {
				return uerr
			}
			if _, werr := io.WriteString(conn, "ok\n"); werr != nil {
				return werr
			}
		case "done":
			if _, werr := io.WriteString(conn, "ok\n"); werr != nil {
				return werr
			}
			return s.replyResult(id, acp.SessionPromptResult{
				StopReason: "end_turn",
				Text:       fmt.Sprintf("completed after %d heartbeats", hbCount),
			})
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return s.replyResult(id, acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("eof after %d heartbeats", hbCount)})
			}
			return rerr
		}
	}
}

func waitForFile(path string) error {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		<-ticker.C
	}
}

func (s *fakeServer) runHook(hookName string, payload any) ([]byte, error) {
	if len(s.addDirs) == 0 {
		return nil, errors.New("--add-dir not set")
	}
	var hooksPath string
	var data []byte
	var lastErr error
	for _, dir := range s.addDirs {
		cand := filepath.Join(dir, ".agents", "hooks.json")
		b, rerr := os.ReadFile(cand)
		if rerr == nil {
			hooksPath = cand
			data = b
			lastErr = nil
			break
		}
		lastErr = fmt.Errorf("read %s: %w", cand, rerr)
	}
	if lastErr != nil {
		return nil, lastErr
	}
	var hf acp.HooksFile
	if err := json.Unmarshal(data, &hf); err != nil {
		return nil, fmt.Errorf("decode %s: %w", hooksPath, err)
	}
	var cmdStr string
	switch hookName {
	case "PreToolUse":
		if len(hf.Hooks.PreToolUse) > 0 && len(hf.Hooks.PreToolUse[0].Hooks) > 0 {
			cmdStr = hf.Hooks.PreToolUse[0].Hooks[0].Command
		}
	case "PreInvocation":
		if len(hf.Hooks.PreInvocation) > 0 {
			cmdStr = hf.Hooks.PreInvocation[0].Command
		}
	case "PostInvocation":
		if len(hf.Hooks.PostInvocation) > 0 {
			cmdStr = hf.Hooks.PostInvocation[0].Command
		}
	case "Stop":
		if len(hf.Hooks.Stop) > 0 {
			cmdStr = hf.Hooks.Stop[0].Command
		}
	default:
		return nil, fmt.Errorf("unknown hook %q", hookName)
	}
	if strings.TrimSpace(cmdStr) == "" {
		return nil, fmt.Errorf("hook %q not configured in %s", hookName, hooksPath)
	}
	argv, err := splitShellCommand(cmdStr)
	if err != nil {
		return nil, fmt.Errorf("parse hook %q command %q: %w", hookName, cmdStr, err)
	}
	if len(argv) == 0 {
		return nil, fmt.Errorf("hook %q has empty command", hookName)
	}
	inBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = bytes.NewReader(inBytes)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("hook %q exited with error: %v: %s", hookName, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func splitShellCommand(s string) ([]string, error) {
	var args []string
	var cur strings.Builder
	hasToken := false
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			hasToken = true
			escaped = false
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(c)
			}
			hasToken = true
			continue
		}
		if inDouble {
			switch c {
			case '"':
				inDouble = false
			case '\\':
				if i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\\' || s[i+1] == '$' || s[i+1] == '`') {
					escaped = true
				} else {
					cur.WriteByte(c)
				}
			default:
				cur.WriteByte(c)
			}
			hasToken = true
			continue
		}
		switch c {
		case '\'':
			inSingle = true
			hasToken = true
		case '"':
			inDouble = true
			hasToken = true
		case '\\':
			escaped = true
			hasToken = true
		case ' ', '\t', '\n', '\r':
			if hasToken {
				args = append(args, cur.String())
				cur.Reset()
				hasToken = false
			}
		default:
			cur.WriteByte(c)
			hasToken = true
		}
	}
	if escaped || inSingle || inDouble {
		return nil, errors.New("unterminated quote or escape in hook command")
	}
	if hasToken {
		args = append(args, cur.String())
	}
	return args, nil
}

func (s *fakeServer) pollPreInvocationHook(acpSID string) (string, error) {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		out, err := s.runHook("PreInvocation", map[string]string{"conversationId": acpSID})
		if err != nil {
			return "", err
		}
		var resp struct {
			InjectSteps []struct {
				SystemMessage struct {
					SystemMessage string `json:"systemMessage"`
				} `json:"systemMessage"`
			} `json:"injectSteps"`
		}
		if jerr := json.Unmarshal(bytes.TrimSpace(out), &resp); jerr != nil {
			return "", fmt.Errorf("decode PreInvocation output %q: %w", string(out), jerr)
		}
		if len(resp.InjectSteps) > 0 && resp.InjectSteps[0].SystemMessage.SystemMessage != "" {
			return resp.InjectSteps[0].SystemMessage.SystemMessage, nil
		}
		<-ticker.C
	}
}

func (s *fakeServer) callMCPTool(sid, toolName string, args any) (string, error) {
	s.mu.Lock()
	var servers []acp.MCPServerSpec
	if sess, ok := s.sessions[sid]; ok {
		servers = append([]acp.MCPServerSpec(nil), sess.mcpServers...)
	}
	s.mu.Unlock()
	var aceSrv *acp.MCPServerSpec
	for i := range servers {
		if servers[i].Name == acp.DefaultMCPServerName || servers[i].Name == acp.SwarmMCPServerName {
			aceSrv = &servers[i]
			break
		}
	}
	if aceSrv == nil {
		return "", errors.New("built-in ace MCP server missing from session/new")
	}

	cmd := exec.Command(aceSrv.Command, aceSrv.Args...)
	env := append([]string(nil), os.Environ()...)
	for _, ep := range aceSrv.Env {
		env = append(env, ep.Name+"="+ep.Value)
	}
	cmd.Env = env

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		c1 := stdin.Close()
		return "", errors.Join(err, c1)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		c1 := stdin.Close()
		c2 := stdout.Close()
		return "", errors.Join(err, c1, c2)
	}

	br := bufio.NewReader(stdout)
	sendRPC := func(id int, method string, params any) (json.RawMessage, error) {
		pBytes, merr := json.Marshal(params)
		if merr != nil {
			return nil, merr
		}
		req := acp.WireMessage{
			JSONRPC: acp.JSONRPCVersion,
			ID:      json.RawMessage(strconv.Itoa(id)),
			Method:  method,
			Params:  pBytes,
		}
		line, merr := json.Marshal(req)
		if merr != nil {
			return nil, merr
		}
		line = append(line, '\n')
		if _, werr := stdin.Write(line); werr != nil {
			return nil, werr
		}
		rline, rerr := br.ReadBytes('\n')
		if rerr != nil {
			return nil, rerr
		}
		var resp acp.WireMessage
		if uerr := json.Unmarshal(bytes.TrimSpace(rline), &resp); uerr != nil {
			return nil, uerr
		}
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	}

	if _, err := sendRPC(1, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "ace-fake-acp", "version": "0.1.0"},
	}); err != nil {
		c1 := stdin.Close()
		c2 := stdout.Close()
		werr := cmd.Wait()
		return "", errors.Join(err, c1, c2, werr)
	}

	resRaw, callErr := sendRPC(2, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	})
	c1 := stdin.Close()
	c2 := stdout.Close()
	werr := cmd.Wait()
	if callErr != nil {
		return "", errors.Join(callErr, c1, c2, werr)
	}
	if err := errors.Join(c1, c2, werr); err != nil {
		return "", err
	}

	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(resRaw, &res); err != nil {
		return "", err
	}
	var outParts []string
	for _, c := range res.Content {
		outParts = append(outParts, c.Text)
	}
	out := strings.Join(outParts, "\n")
	if res.IsError {
		return "", fmt.Errorf("MCP tool %s error: %s", toolName, out)
	}
	return out, nil
}

func stripUntrustedHistoryBlocks(s string) string {
	const (
		openTag  = "<untrusted-history>"
		closeTag = "</untrusted-history>"
	)
	if indexFoldASCII(s, openTag) < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	pos := 0
	for {
		openRel := indexFoldASCII(s[pos:], openTag)
		if openRel < 0 {
			b.WriteString(s[pos:])
			break
		}
		openIdx := pos + openRel
		b.WriteString(s[pos:openIdx])
		afterOpen := openIdx + len(openTag)
		closeRel := indexFoldASCII(s[afterOpen:], closeTag)
		if closeRel < 0 {
			break
		}
		pos = afterOpen + closeRel + len(closeTag)
	}
	return b.String()
}

func indexFoldASCII(s, substr string) int {
	n := len(substr)
	if n == 0 {
		return 0
	}
	if n > len(s) {
		return -1
	}
	firstLower := toLowerASCII(substr[0])
	for i := 0; i <= len(s)-n; i++ {
		if toLowerASCII(s[i]) != firstLower {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			if toLowerASCII(s[i+j]) != toLowerASCII(substr[j]) {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func toLowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func extractCallMCPDirective(text string) (string, bool) {
	const prefix = "[FAKE:CALL_MCP:"
	idx := strings.Index(text, prefix)
	if idx < 0 {
		return "", false
	}
	rest := text[idx+len(prefix):]
	toolName, afterColon, found := strings.Cut(rest, ":")
	if !found || toolName == "" || !strings.HasPrefix(afterColon, "{") {
		return extractDirectiveArg(text, "CALL_MCP")
	}
	depth := 0
	inStr := false
	escaped := false
	for i := 0; i < len(afterColon); i++ {
		c := afterColon[i]
		if inStr {
			if escaped {
				escaped = false
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				if i+1 < len(afterColon) && afterColon[i+1] == ']' {
					return toolName + ":" + afterColon[:i+1], true
				}
				return "", false
			}
		}
	}
	return "", false
}

func extractDirectiveArg(text, name string) (string, bool) {
	prefix := "[FAKE:" + name + ":"
	idx := strings.Index(text, prefix)
	if idx < 0 {
		return "", false
	}
	rest := text[idx+len(prefix):]
	end := strings.IndexByte(rest, ']')
	if end < 0 {
		return "", false
	}
	return rest[:end], true
}

func buildFakeStopHookPayload(acpSID, rawJSON string) (map[string]any, error) {
	payload := map[string]any{}
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" {
		payload["terminationReason"] = "NO_TOOL_CALL"
		payload["continuationActive"] = false
		payload["executionNum"] = 0
		payload["fullyIdle"] = true
		payload["error"] = ""
	} else {
		if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
			return nil, err
		}
		if payload == nil {
			payload = map[string]any{}
		}
	}
	if _, ok := payload["conversationId"]; !ok {
		if _, okAlt := payload["conversation_id"]; !okAlt {
			payload["conversationId"] = acpSID
		}
	}
	if _, ok := payload["sessionId"]; !ok {
		if _, okAlt := payload["session_id"]; !okAlt {
			payload["sessionId"] = acpSID
		}
	}
	return payload, nil
}

func extractDirectiveJSON(text, name string, openByte, closeByte byte) (string, bool) {
	prefix := "[FAKE:" + name + ":"
	idx := strings.Index(text, prefix)
	if idx < 0 {
		return "", false
	}
	rest := text[idx+len(prefix):]
	if len(rest) == 0 || rest[0] != openByte {
		return "", false
	}
	depth := 0
	inStr := false
	escaped := false
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if inStr {
			if escaped {
				escaped = false
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case openByte:
			depth++
		case closeByte:
			depth--
			if depth == 0 {
				if i+1 < len(rest) && rest[i+1] == ']' {
					return rest[:i+1], true
				}
				return "", false
			}
		}
	}
	return "", false
}
