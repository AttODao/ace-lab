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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/procutil"
)

const (
	// StderrRingSize is the fixed 64 KiB asynchronous stderr drain ring buffer size.
	StderrRingSize = procutil.Ring64KSize
	// DefaultCancelGrace is the 200ms deadline for best-effort session/cancel notification.
	DefaultCancelGrace = 200 * time.Millisecond
	// DefaultSIGTERMGrace is the 1.8s SIGTERM grace before SIGKILL escalation (2.0s total <= 2.5s SLA).
	DefaultSIGTERMGrace = 1800 * time.Millisecond
	// DefaultStopSLA is the wall-clock budget one StopSession may spend cancelling,
	// signalling, and reaping a worker. Invariant: DefaultSIGTERMGrace < DefaultStopSLA,
	// so the SIGTERM grace and the SIGKILL reap always fit inside a single stop.
	DefaultStopSLA = 2500 * time.Millisecond
	// DefaultActivityTimeout is the default 180s inactivity watchdog threshold.
	DefaultActivityTimeout = 180 * time.Second
)

// Ring64K is an alias to procutil.Ring64K retained for backward compatibility.
type Ring64K = procutil.Ring64K

// WorkerCallbacks allows callers/tests to handle streaming updates, permission requests, and questions.
type WorkerCallbacks struct {
	OnUpdate        func(ev UpdateEvent)
	OnPermission    func(req PermissionRequest) PermissionResponse
	OnQuestions     func(req QuestionsRequest) QuestionsResponse
	OnWatchdogArmed func()
	OnWatchdogTick  func(elapsed, remaining time.Duration)
	OnExit          func()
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

type promptAccumulator struct {
	sessionID   string
	text        strings.Builder
	toolCalls   int
	seenToolIDs map[string]struct{}
}

type acpSessionMeta struct {
	hasModels      bool
	currentModelID string
	models         *SessionModelsState
	hasModes       bool
	currentModeID  string
	availableModes []string
	configOptions  []SessionConfigOption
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
	unattended   atomic.Bool

	promptAccumMu sync.Mutex
	activePrompt  *promptAccumulator

	sessionMetaMu sync.Mutex
	sessionMeta   map[string]*acpSessionMeta

	activityCh chan struct{}
	lastActMu  sync.Mutex
	lastAct    time.Time
	turnSem    chan struct{}

	stdoutDone chan struct{}
	stderrDone chan struct{}
	waitDone   chan struct{}
	cbWG       sync.WaitGroup

	killOnce         sync.Once
	killed           atomic.Bool
	exitNotifiedOnce sync.Once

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
	cmd.SysProcAttr = procutil.NewSysProcAttr()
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
		sessionMeta:  make(map[string]*acpSessionMeta),
		activityCh:   make(chan struct{}, 1),
		lastAct:      now,
		turnSem:      make(chan struct{}, 1),
		stdoutDone:   make(chan struct{}),
		stderrDone:   make(chan struct{}),
		waitDone:     make(chan struct{}),
	}
	w.acpSessionID.Store("")
	w.lastUsedNano.Store(now.UnixNano())
	w.unattended.Store(cfg.Callbacks.Unattended)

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

// SetUnattended updates the live unattended mode flag on the worker.
func (w *Worker) SetUnattended(v bool) {
	if w == nil {
		return
	}
	w.unattended.Store(v)
}

// IsUnattended reports whether unattended mode is currently enabled on the worker.
func (w *Worker) IsUnattended() bool {
	if w == nil {
		return false
	}
	return w.unattended.Load()
}

// InitializeForNamespace performs the ACP initialize handshake and parses the advertised
// agent capabilities under the engine's resolved ACP dialect _meta namespace. An empty
// namespace falls back to the canonical default namespace.
func (w *Worker) InitializeForNamespace(ctx context.Context, namespace string) (AgentCapabilities, error) {
	var res InitializeResult
	if err := w.Call(ctx, "initialize", InitializeParams{
		ProtocolVersion:    ProtocolVersion,
		ClientCapabilities: map[string]any{},
		ClientInfo:         ClientInfo{Name: ClientName, Version: ClientVersion},
	}, &res); err != nil {
		return AgentCapabilities{}, err
	}
	return res.ParsedCapabilitiesForNamespace(namespace), nil
}

func (w *Worker) isClosed() bool {
	if w == nil {
		return true
	}
	if w.killed.Load() {
		return true
	}
	w.pendingMu.Lock()
	closed := w.closed
	w.pendingMu.Unlock()
	return closed
}

// Steer enqueues a mid-turn steer entry into steerDir for providerSID (falling back
// to the worker's active ACP session ID) without waiting for stream chunks or turn locks.
func (w *Worker) Steer(ctx context.Context, steerDir, providerSID, text string) error {
	if w != nil && w.isClosed() {
		return ErrWorkerClosed
	}
	sid := strings.TrimSpace(providerSID)
	if sid == "" && w != nil {
		sid = strings.TrimSpace(w.ACPSessionID())
	}
	if sid == "" {
		return errors.New("acp: acpSessionID required for steer")
	}
	return EnqueueSteer(ctx, steerDir, sid, text)
}

// StderrTail returns the exact last <= 64 KiB captured from subprocess stderr.
func (w *Worker) StderrTail() []byte { return w.stderrRing.Bytes() }

// StderrTotalBytes returns the total byte count drained from subprocess stderr.
func (w *Worker) StderrTotalBytes() int64 { return w.stderrRing.TotalWritten() }

// Touch updates the worker's LRU last-used timestamp and resets any active turn's
// inactivity watchdog deadline from the injectable Clock.
func (w *Worker) Touch() {
	w.lastUsedNano.Store(w.clock.Now().UnixNano())
	w.NotifyActivity()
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
				readErr = fmt.Errorf("%w: malformed/truncated JSON line %q: %v", ErrWorkerCrashed, procutil.TruncateUTF8Preview(string(trimmed), 120), jerr)
				break
			}
			w.handleIncoming(msg)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				// Any complete JSON line before EOF was already parsed above.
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
	w.notifyExitOnce()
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

func (w *Worker) notifyExitOnce() {
	if w == nil {
		return
	}
	w.exitNotifiedOnce.Do(func() {
		if w.callbacks.OnExit != nil {
			w.callbacks.OnExit()
		}
	})
}

func (w *Worker) failAllPending(err error) {
	w.pendingMu.Lock()
	if w.closed {
		w.pendingMu.Unlock()
		return
	}
	w.closed = true
	w.closeErr = err
	for id, pc := range w.pending {
		delete(w.pending, id)
		close(pc.ch)
	}
	w.pendingMu.Unlock()
	w.notifyExitOnce()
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

		escalated := false
		var killErr error
		if err := syscall.Kill(-w.pgid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			escalated = true
			killErr = errors.Join(killErr, err)
		}

		waitDoneCh := w.waitDone
		leaderReaped := false

		poll := time.NewTicker(5 * time.Millisecond)
		defer poll.Stop()
		if !escalated {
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

			for {
				if waitDoneCh != nil {
					select {
					case <-waitDoneCh:
						leaderReaped = true
						waitDoneCh = nil
					default:
					}
				}
				if leaderReaped && !procutil.PGIDAlive(w.pgid) {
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
		}

		if escalated {
			if err := syscall.Kill(-w.pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				killErr = errors.Join(killErr, err)
			}
			if !leaderReaped {
				<-w.waitDone
			}
			// Wait briefly for kernel reap of SIGKILL'd descendants in the process group.
			reapDeadline := time.NewTimer(250 * time.Millisecond)
			defer reapDeadline.Stop()
			for procutil.PGIDAlive(w.pgid) {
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
		closeErr := ErrWorkerClosed
		if killErr != nil {
			closeErr = errors.Join(ErrWorkerClosed, killErr)
		}
		w.failAllPending(closeErr)
	})
}
