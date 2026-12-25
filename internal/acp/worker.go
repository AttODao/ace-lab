package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/config"
)

const (
	// StderrRingSize is the fixed 64 KiB asynchronous stderr drain ring buffer size.
	StderrRingSize = 64 * 1024
	// DefaultCancelGrace is the 200ms deadline for best-effort session/cancel notification.
	DefaultCancelGrace = 200 * time.Millisecond
	// DefaultSIGTERMGGrace is the 1.8s SIGTERM grace before SIGKILL escalation (2.0s total <= 2.5s SLA).
	DefaultSIGTERMGrace = 1800 * time.Millisecond
	// DefaultActivityTimeout is the default 180s inactivity watchdog threshold.
	DefaultActivityTimeout = 180 * time.Second
)

// Ring64K is a thread-safe fixed-capacity ring buffer that always retains the exact
// last 65536 bytes written without blocking the writer.
type Ring64K struct {
	mu    sync.Mutex
	buf   [StderrRingSize]byte
	pos   int
	full  bool
	total int64
}

// Write appends p into the ring buffer, overwriting the oldest bytes when full.
func (r *Ring64K) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total += int64(len(p))
	if len(p) >= len(r.buf) {
		copy(r.buf[:], p[len(p)-len(r.buf):])
		r.pos = 0
		r.full = true
		return len(p), nil
	}
	n := copy(r.buf[r.pos:], p)
	if n < len(p) {
		copy(r.buf[:], p[n:])
		r.pos = len(p) - n
		r.full = true
	} else {
		r.pos += n
		if r.pos == len(r.buf) {
			r.pos = 0
			r.full = true
		}
	}
	return len(p), nil
}

// Bytes returns a chronological copy of the retained bytes (at most 65536).
func (r *Ring64K) Bytes() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.full {
		out := make([]byte, r.pos)
		copy(out, r.buf[:r.pos])
		return out
	}
	out := make([]byte, len(r.buf))
	n := copy(out, r.buf[r.pos:])
	copy(out[n:], r.buf[:r.pos])
	return out
}

// String returns the retained bytes as a string.
func (r *Ring64K) String() string { return string(r.Bytes()) }

// TotalWritten returns the total byte count observed since creation.
func (r *Ring64K) TotalWritten() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

// WorkerCallbacks allows callers/tests to handle streaming updates, permission requests, and questions.
type WorkerCallbacks struct {
	OnUpdate        func(ev UpdateEvent)
	OnPermission    func(req PermissionRequest) PermissionResponse
	OnQuestions     func(req QuestionsRequest) QuestionsResponse
	OnWatchdogArmed func()
	OnWatchdogTick  func(elapsed, remaining time.Duration)
	Unattended      bool
}

// WorkerConfig configures a single spawned ACP subprocess worker.
type WorkerConfig struct {
	Command         string
	Args            []string
	Cwd             string
	Env             []EnvPair
	Clock           config.Clock
	CancelGrace     time.Duration
	SIGTERMGrace    time.Duration
	ActivityTimeout time.Duration
	Callbacks       WorkerCallbacks
}

type pendingCall struct {
	ch chan WireMessage
}

// Worker owns one live ACP JSON-RPC 2.0 subprocess running in its own process group.
type Worker struct {
	cmd          *exec.Cmd
	pgid         int
	stdin        io.WriteCloser
	stderrRing   *Ring64K
	clock        config.Clock
	cancelGrace  time.Duration
	sigtermGrace time.Duration
	actTimeout   time.Duration
	callbacks    WorkerCallbacks

	writeMu     sync.Mutex
	stdinClosed bool

	pendingMu sync.Mutex
	nextID    int64
	pending   map[string]*pendingCall
	closed    bool
	closeErr  error

	acpSessionID atomic.Value // string
	lastUsedNano atomic.Int64

	activityCh chan struct{}
	lastActMu  sync.Mutex
	lastAct    time.Time
	turnSem    chan struct{}

	stdoutDone chan struct{}
	stderrDone chan struct{}
	waitDone   chan struct{}
	cbWG       sync.WaitGroup

	killOnce sync.Once
	killed   atomic.Bool

	exitErrMu sync.Mutex
	exitErr   error
}

// SpawnWorker starts the ACP subprocess inside a dedicated process group (Setpgid: true),
// launches asynchronous stdout parsing and 64 KiB stderr draining, and returns the Worker.
func SpawnWorker(cfg WorkerConfig) (*Worker, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return nil, errors.New("acp: worker command is required")
	}
	if cfg.Clock == nil {
		cfg.Clock = config.RealClock{}
	}
	if cfg.CancelGrace <= 0 {
		cfg.CancelGrace = DefaultCancelGrace
	}
	if cfg.SIGTERMGrace <= 0 {
		cfg.SIGTERMGrace = DefaultSIGTERMGrace
	}
	if cfg.ActivityTimeout <= 0 {
		cfg.ActivityTimeout = DefaultActivityTimeout
	}

	cmd := exec.Command(cfg.Command, cfg.Args...)
	if cfg.Cwd != "" {
		cmd.Dir = cfg.Cwd
	}
	cmd.SysProcAttr = newWorkerSysProcAttr()
	cmd.Env = mergeProcessEnv(os.Environ(), cfg.Env)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("acp: stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		cerr := stdinPipe.Close()
		return nil, errors.Join(fmt.Errorf("acp: stdout pipe: %w", err), cerr)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		c1 := stdinPipe.Close()
		c2 := stdoutPipe.Close()
		return nil, errors.Join(fmt.Errorf("acp: stderr pipe: %w", err), c1, c2)
	}

	if err := cmd.Start(); err != nil {
		c1 := stdinPipe.Close()
		c2 := stdoutPipe.Close()
		c3 := stderrPipe.Close()
		return nil, errors.Join(fmt.Errorf("acp: start %q: %w", cfg.Command, err), c1, c2, c3)
	}

	now := cfg.Clock.Now()
	w := &Worker{
		cmd:          cmd,
		pgid:         cmd.Process.Pid,
		stdin:        stdinPipe,
		stderrRing:   &Ring64K{},
		clock:        cfg.Clock,
		cancelGrace:  cfg.CancelGrace,
		sigtermGrace: cfg.SIGTERMGrace,
		actTimeout:   cfg.ActivityTimeout,
		callbacks:    cfg.Callbacks,
		pending:      make(map[string]*pendingCall),
		activityCh:   make(chan struct{}, 1),
		lastAct:      now,
		turnSem:      make(chan struct{}, 1),
		stdoutDone:   make(chan struct{}),
		stderrDone:   make(chan struct{}),
		waitDone:     make(chan struct{}),
	}
	w.acpSessionID.Store("")
	w.lastUsedNano.Store(now.UnixNano())

	go w.drainStderr(stderrPipe)
	go w.readStdout(stdoutPipe)
	go w.waitProcess()

	return w, nil
}

func mergeProcessEnv(base []string, extra []EnvPair) []string {
	if len(extra) == 0 {
		return base
	}
	idx := make(map[string]int, len(base))
	out := make([]string, len(base))
	copy(out, base)
	for i, kv := range out {
		if k, _, ok := strings.Cut(kv, "="); ok {
			idx[k] = i
		}
	}
	for _, ep := range extra {
		entry := ep.Name + "=" + ep.Value
		if pos, exists := idx[ep.Name]; exists {
			out[pos] = entry
		} else {
			idx[ep.Name] = len(out)
			out = append(out, entry)
		}
	}
	return out
}

// PID returns the OS process ID (equal to the process group ID).
func (w *Worker) PID() int { return w.pgid }

// ACPSessionID returns the engine-assigned sessionId (empty before session/new or session/load).
func (w *Worker) ACPSessionID() string {
	v, _ := w.acpSessionID.Load().(string)
	return v
}

// SetACPSessionID records the engine-assigned sessionId.
func (w *Worker) SetACPSessionID(sid string) {
	w.acpSessionID.Store(sid)
}

// StderrTail returns the exact last <= 64 KiB captured from subprocess stderr.
func (w *Worker) StderrTail() []byte { return w.stderrRing.Bytes() }

// StderrTotalBytes returns the total byte count drained from subprocess stderr.
func (w *Worker) StderrTotalBytes() int64 { return w.stderrRing.TotalWritten() }

// Touch updates the worker's LRU last-used timestamp from the injectable Clock.
func (w *Worker) Touch() {
	w.lastUsedNano.Store(w.clock.Now().UnixNano())
}

// LastUsed returns the LRU last-used timestamp.
func (w *Worker) LastUsed() time.Time {
	return time.Unix(0, w.lastUsedNano.Load())
}

// WaitDone returns a channel closed after stdout/stderr drain and cmd.Wait() complete.
func (w *Worker) WaitDone() <-chan struct{} { return w.waitDone }

// NotifyActivity resets the active turn's Activity Watchdog deadline.
func (w *Worker) NotifyActivity() {
	w.lastActMu.Lock()
	w.lastAct = w.clock.Now()
	w.lastActMu.Unlock()
	select {
	case w.activityCh <- struct{}{}:
	default:
	}
}

func (w *Worker) drainStderr(r io.ReadCloser) {
	defer close(w.stderrDone)
	_, copyErr := io.Copy(w.stderrRing, r)
	closeErr := r.Close()
	if copyErr != nil || closeErr != nil {
		// Record only if stdout hasn't already failed; EOF/closed on kill is normal.
		return
	}
}

func (w *Worker) readStdout(r io.ReadCloser) {
	defer close(w.stdoutDone)
	br := bufio.NewReader(r)
	var readErr error

	for {
		line, err := br.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			w.NotifyActivity()
			var msg WireMessage
			if jerr := json.Unmarshal(trimmed, &msg); jerr != nil {
				readErr = fmt.Errorf("%w: malformed/truncated JSON line %q: %v", ErrWorkerCrashed, truncatePreview(string(trimmed), 120), jerr)
				break
			}
			w.handleIncoming(msg)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(trimmed) > 0 && readErr == nil {
					// Already parsed a valid complete JSON line without trailing newline.
				}
				break
			}
			readErr = fmt.Errorf("%w: stdout read error: %v", ErrWorkerCrashed, err)
			break
		}
	}

	if cerr := r.Close(); cerr != nil && readErr == nil && !errors.Is(cerr, os.ErrClosed) {
		readErr = fmt.Errorf("%w: stdout close: %v", ErrWorkerCrashed, cerr)
	}
	if readErr == nil {
		readErr = ErrWorkerClosed
	}
	w.failAllPending(readErr)
}

func (w *Worker) handleIncoming(msg WireMessage) {
	hasID := len(bytes.TrimSpace(msg.ID)) > 0
	if msg.Method != "" && !hasID {
		// Notification (e.g., session/update).
		if msg.Method == "session/update" {
			var ev UpdateEvent
			if err := json.Unmarshal(msg.Params, &ev); err == nil {
				ev.Raw = append(json.RawMessage(nil), msg.Params...)
				if w.callbacks.OnUpdate != nil {
					w.callbacks.OnUpdate(ev)
				}
			}
		}
		return
	}
	if msg.Method != "" && hasID {
		// Engine -> Client request callback (run asynchronously bounded by cbWG so stdout never stalls).
		reqID := append(json.RawMessage(nil), msg.ID...)
		method := msg.Method
		params := append(json.RawMessage(nil), msg.Params...)
		w.cbWG.Add(1)
		go func() {
			defer w.cbWG.Done()
			w.handleEngineRequest(reqID, method, params)
		}()
		return
	}
	if hasID {
		key := normalizeRPCID(msg.ID)
		w.pendingMu.Lock()
		pc, ok := w.pending[key]
		if ok {
			delete(w.pending, key)
		}
		w.pendingMu.Unlock()
		if ok {
			pc.ch <- msg
			close(pc.ch)
		}
	}
}

func (w *Worker) handleEngineRequest(id json.RawMessage, method string, params json.RawMessage) {
	switch method {
	case "session/request_permission":
		var req PermissionRequest
		if err := json.Unmarshal(params, &req); err != nil {
			w.replyError(id, -32602, "invalid permission params: "+err.Error())
			return
		}
		var resp PermissionResponse
		if w.callbacks.OnPermission != nil {
			resp = w.callbacks.OnPermission(req)
		} else {
			resp = defaultPermissionChoice(req)
		}
		w.replyResult(id, resp)
	case "session/questions":
		var req QuestionsRequest
		if err := json.Unmarshal(params, &req); err != nil {
			w.replyError(id, -32602, "invalid questions params: "+err.Error())
			return
		}
		var resp QuestionsResponse
		if w.callbacks.OnQuestions != nil {
			resp = w.callbacks.OnQuestions(req)
		} else {
			resp = defaultQuestionsResponse(req, w.callbacks.Unattended)
		}
		w.replyResult(id, resp)
	default:
		w.replyError(id, -32601, fmt.Sprintf("client method %q not supported", method))
	}
}

func defaultPermissionChoice(req PermissionRequest) PermissionResponse {
	var resp PermissionResponse
	resp.Outcome.Outcome = "selected"
	for _, opt := range req.Options {
		if strings.Contains(strings.ToLower(opt.Kind), "allow") || strings.Contains(strings.ToLower(opt.OptionID), "allow") {
			resp.Outcome.OptionID = opt.OptionID
			return resp
		}
	}
	if len(req.Options) > 0 {
		resp.Outcome.OptionID = req.Options[0].OptionID
		return resp
	}
	resp.Outcome.Outcome = "cancelled"
	return resp
}

func defaultQuestionsResponse(req QuestionsRequest, unattended bool) QuestionsResponse {
	ans := make(map[string]string, len(req.Questions))
	for _, q := range req.Questions {
		if unattended {
			if q.Default != "" {
				ans[q.ID] = q.Default
			} else if len(q.Options) > 0 {
				ans[q.ID] = q.Options[0]
			}
		}
	}
	return QuestionsResponse{Answers: ans}
}

func (w *Worker) replyResult(id json.RawMessage, result any) {
	resBytes, err := json.Marshal(result)
	if err != nil {
		w.replyError(id, -32603, "marshal response: "+err.Error())
		return
	}
	if werr := w.writeMessage(WireMessage{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Result:  resBytes,
	}); werr != nil {
		return
	}
}

func (w *Worker) replyError(id json.RawMessage, code int, msg string) {
	if werr := w.writeMessage(WireMessage{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Error:   &RPCError{Code: code, Message: msg},
	}); werr != nil {
		return
	}
}

func (w *Worker) failAllPending(err error) {
	w.pendingMu.Lock()
	defer w.pendingMu.Unlock()
	if w.closed {
		return
	}
	w.closed = true
	w.closeErr = err
	for id, pc := range w.pending {
		delete(w.pending, id)
		close(pc.ch)
	}
}

func (w *Worker) waitProcess() {
	defer close(w.waitDone)
	<-w.stdoutDone
	<-w.stderrDone
	w.cbWG.Wait()
	err := w.cmd.Wait()
	w.exitErrMu.Lock()
	w.exitErr = err
	w.exitErrMu.Unlock()
	w.writeMu.Lock()
	w.stdinClosed = true
	w.writeMu.Unlock()
}

// ExitError returns the subprocess exit error once WaitDone is closed.
func (w *Worker) ExitError() error {
	w.exitErrMu.Lock()
	defer w.exitErrMu.Unlock()
	return w.exitErr
}

func (w *Worker) writeMessage(msg WireMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("acp: marshal wire message: %w", err)
	}
	data = append(data, '\n')
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if w.stdinClosed || w.stdin == nil {
		return ErrWorkerClosed
	}
	if _, err := w.stdin.Write(data); err != nil {
		return fmt.Errorf("%w: write stdin: %v", ErrWorkerCrashed, err)
	}
	return nil
}

func (w *Worker) closeStdinOnce() {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if w.stdinClosed || w.stdin == nil {
		return
	}
	w.stdinClosed = true
	if err := w.stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		return
	}
}

func normalizeRPCID(raw json.RawMessage) string {
	return string(bytes.TrimSpace(raw))
}

// Call sends a JSON-RPC 2.0 request and waits for its matching response, ctx cancellation,
// or worker exit.
func (w *Worker) Call(ctx context.Context, method string, params any, out any) error {
	paramBytes, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("acp: marshal %s params: %w", method, err)
	}

	w.pendingMu.Lock()
	if w.closed {
		cerr := w.closeErr
		w.pendingMu.Unlock()
		return cerr
	}
	w.nextID++
	idNum := strconv.FormatInt(w.nextID, 10)
	idRaw := json.RawMessage(idNum)
	pc := &pendingCall{ch: make(chan WireMessage, 1)}
	w.pending[idNum] = pc
	w.pendingMu.Unlock()

	if werr := w.writeMessage(WireMessage{
		JSONRPC: JSONRPCVersion,
		ID:      idRaw,
		Method:  method,
		Params:  paramBytes,
	}); werr != nil {
		w.pendingMu.Lock()
		delete(w.pending, idNum)
		w.pendingMu.Unlock()
		return werr
	}

	select {
	case <-ctx.Done():
		w.pendingMu.Lock()
		delete(w.pending, idNum)
		w.pendingMu.Unlock()
		return ctx.Err()
	case resp, ok := <-pc.ch:
		if !ok {
			w.pendingMu.Lock()
			cerr := w.closeErr
			w.pendingMu.Unlock()
			if cerr == nil || errors.Is(cerr, ErrWorkerClosed) {
				return fmt.Errorf("%w: connection closed during %s", ErrWorkerCrashed, method)
			}
			return cerr
		}
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil && len(bytes.TrimSpace(resp.Result)) > 0 {
			if jerr := json.Unmarshal(resp.Result, out); jerr != nil {
				return fmt.Errorf("%w: decode %s result: %v", ErrInvalidWireFrame, method, jerr)
			}
		}
		w.Touch()
		return nil
	}
}

// SendCancelNotification writes a JSON-RPC 2.0 session/cancel notification with NO "id" field.
func (w *Worker) SendCancelNotification(sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	paramBytes, err := json.Marshal(SessionCancelParams{SessionID: sessionID})
	if err != nil {
		return fmt.Errorf("acp: marshal session/cancel: %w", err)
	}
	return w.writeMessage(WireMessage{
		JSONRPC: JSONRPCVersion,
		Method:  "session/cancel",
		Params:  paramBytes,
	})
}

// Initialize performs the ACP initialize handshake.
func (w *Worker) Initialize(ctx context.Context) (AgentCapabilities, error) {
	var res InitializeResult
	err := w.Call(ctx, "initialize", InitializeParams{
		ProtocolVersion:    ProtocolVersion,
		ClientCapabilities: map[string]any{},
		ClientInfo:         ClientInfo{Name: ClientName, Version: ClientVersion},
	}, &res)
	if err != nil {
		return AgentCapabilities{}, err
	}
	return res.ParsedCapabilities(), nil
}

// SessionNew starts a frozen ACP session with lexicographically sorted stdio mcpServers.
func (w *Worker) SessionNew(ctx context.Context, cwd string, servers []MCPServerSpec, staticPrefix string, includeAppendMeta bool) (string, error) {
	params := SessionNewParams{
		Cwd:        cwd,
		MCPServers: CanonicalizeMCPServers(servers),
	}
	if includeAppendMeta && staticPrefix != "" {
		params.Meta = BuildSystemPromptMeta(staticPrefix)
	}
	var res SessionIDResult
	if err := w.Call(ctx, "session/new", params, &res); err != nil {
		return "", err
	}
	if strings.TrimSpace(res.SessionID) == "" {
		return "", fmt.Errorf("%w: session/new returned empty sessionId", ErrInvalidWireFrame)
	}
	w.SetACPSessionID(res.SessionID)
	return res.SessionID, nil
}

// SessionLoad resumes an existing ACP session with frozen stdio mcpServers.
func (w *Worker) SessionLoad(ctx context.Context, acpSessionID, cwd string, servers []MCPServerSpec, staticPrefix string, includeAppendMeta bool) (string, error) {
	params := SessionLoadParams{
		SessionID:  acpSessionID,
		Cwd:        cwd,
		MCPServers: CanonicalizeMCPServers(servers),
	}
	if includeAppendMeta && staticPrefix != "" {
		params.Meta = BuildSystemPromptMeta(staticPrefix)
	}
	var res SessionIDResult
	if err := w.Call(ctx, "session/load", params, &res); err != nil {
		return "", err
	}
	sid := res.SessionID
	if sid == "" {
		sid = acpSessionID
	}
	w.SetACPSessionID(sid)
	return sid, nil
}

// SessionFork forks a warm parent ACP session (cwd and mcpServers are mandatory).
func (w *Worker) SessionFork(ctx context.Context, parentACPSID, cwd string, servers []MCPServerSpec) (string, error) {
	if strings.TrimSpace(parentACPSID) == "" {
		return "", errors.New("acp: parentACPSID required for session/fork")
	}
	var res SessionIDResult
	if err := w.Call(ctx, "session/fork", SessionForkParams{
		SessionID:  parentACPSID,
		Cwd:        cwd,
		MCPServers: CanonicalizeMCPServers(servers),
	}, &res); err != nil {
		return "", err
	}
	if strings.TrimSpace(res.SessionID) == "" {
		return "", fmt.Errorf("%w: session/fork returned empty sessionId", ErrInvalidWireFrame)
	}
	// Do NOT overwrite w.acpSessionID here: the parent session retains ownership of its own sessionId.
	return res.SessionID, nil
}

// SessionPrompt executes a single session/prompt turn guarded by a per-Worker turn semaphore
// (so shared forked sessions never collide on watchdog state) and the injectable-Clock Activity
// Watchdog. It resets the watchdog on every frame or heartbeat.
func (w *Worker) SessionPrompt(ctx context.Context, acpSessionID string, blocks []PromptContentBlock) (SessionPromptResult, error) {
	select {
	case w.turnSem <- struct{}{}:
		defer func() { <-w.turnSem }()
	case <-ctx.Done():
		return SessionPromptResult{}, ctx.Err()
	}
	if acpSessionID == "" {
		acpSessionID = w.ACPSessionID()
	}
	promptCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Drain any stale activity notification before arming watchdog.
	select {
	case <-w.activityCh:
	default:
	}
	w.lastActMu.Lock()
	w.lastAct = w.clock.Now()
	w.lastActMu.Unlock()

	var timedOut atomic.Bool
	watchdogDone := make(chan struct{})
	go w.runActivityWatchdog(promptCtx, cancel, &timedOut, watchdogDone)

	var res SessionPromptResult
	callErr := w.Call(promptCtx, "session/prompt", SessionPromptParams{
		SessionID: acpSessionID,
		Prompt:    blocks,
	}, &res)
	cancel()
	<-watchdogDone

	if timedOut.Load() {
		w.KillWorkerGroup()
		return SessionPromptResult{}, fmt.Errorf("%w: silent for %s", ErrActivityTimeout, w.actTimeout)
	}
	if callErr != nil {
		return SessionPromptResult{}, callErr
	}
	return res, nil
}

func (w *Worker) runActivityWatchdog(ctx context.Context, cancel context.CancelFunc, timedOut *atomic.Bool, done chan struct{}) {
	defer close(done)
	waitDur := w.actTimeout
	timerCh := w.clock.After(waitDur)
	if w.callbacks.OnWatchdogArmed != nil {
		w.callbacks.OnWatchdogArmed()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.activityCh:
			// Activity updated lastAct; check again when current timer fires or re-arm later.
		case <-timerCh:
			w.lastActMu.Lock()
			elapsed := w.clock.Now().Sub(w.lastAct)
			w.lastActMu.Unlock()
			if elapsed >= w.actTimeout {
				timedOut.Store(true)
				cancel()
				return
			}
			remaining := w.actTimeout - elapsed
			if remaining <= 0 {
				remaining = w.actTimeout
			}
			timerCh = w.clock.After(remaining)
			if w.callbacks.OnWatchdogTick != nil {
				w.callbacks.OnWatchdogTick(elapsed, remaining)
			}
		}
	}
}

// KillWorkerGroup executes the bounded <= 2.0s teardown sequence:
// 1. Best-effort session/cancel notification (no id) with <= 200ms deadline, then close stdin.
// 2. syscall.Kill(-pgid, SIGTERM).
// 3. Wait up to sigtermGrace (default 1.8s) on waitDone; escalate to SIGKILL on -pgid if still alive.
// 4. Wait for full process, stdout/stderr pipe, and helper goroutine cleanup.
func (w *Worker) KillWorkerGroup() {
	w.killOnce.Do(func() {
		w.killed.Store(true)
		killStart := time.Now()
		sid := w.ACPSessionID()

		cancelDone := make(chan struct{})
		go func() {
			defer close(cancelDone)
			if sid != "" {
				if err := w.SendCancelNotification(sid); err != nil {
					return
				}
			}
		}()

		cancelTimer := time.NewTimer(w.cancelGrace)
		defer cancelTimer.Stop()
		select {
		case <-cancelDone:
			w.closeStdinOnce()
		case <-cancelTimer.C:
			// Proceed straight to SIGTERM; wait for cancelDone after SIGTERM/SIGKILL breaks the pipe.
		}

		if err := syscall.Kill(-w.pgid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			// Continue to wait/SIGKILL escalation regardless.
		}

		deadlineCh := w.clock.After(w.sigtermGrace)
		wallWait := w.sigtermGrace
		if budget := w.cancelGrace + w.sigtermGrace - time.Since(killStart); budget < wallWait {
			wallWait = budget
		}
		if wallWait < 0 {
			wallWait = 0
		}
		sigtermWallTimer := time.NewTimer(wallWait)
		defer sigtermWallTimer.Stop()

		waitDoneCh := w.waitDone
		leaderReaped := false
		escalated := false

		poll := time.NewTicker(5 * time.Millisecond)
		defer poll.Stop()
		for {
			if waitDoneCh != nil {
				select {
				case <-waitDoneCh:
					leaderReaped = true
					waitDoneCh = nil
				default:
				}
			}
			if leaderReaped && !pgidAlive(w.pgid) {
				break
			}
			select {
			case <-waitDoneCh:
				leaderReaped = true
				waitDoneCh = nil
			case <-deadlineCh:
				escalated = true
			case <-sigtermWallTimer.C:
				escalated = true
			case <-poll.C:
			}
			if escalated {
				break
			}
		}

		if escalated {
			if err := syscall.Kill(-w.pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				// Proceed to waitDone and reap wait below.
			}
			if !leaderReaped {
				<-w.waitDone
			}
			// Wait briefly for kernel reap of SIGKILL'd descendants in the process group.
			reapDeadline := time.NewTimer(250 * time.Millisecond)
			defer reapDeadline.Stop()
			for pgidAlive(w.pgid) {
				select {
				case <-reapDeadline.C:
					goto doneReap
				case <-poll.C:
				}
			}
		}
	doneReap:

		<-cancelDone
		w.closeStdinOnce()
		w.failAllPending(ErrWorkerClosed)
	})
}

func pgidAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	return !errors.Is(err, syscall.ESRCH)
}

func truncatePreview(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max] + "..."
}
