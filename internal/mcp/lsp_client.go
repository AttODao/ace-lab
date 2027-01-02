package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/procutil"
)

const (
	defaultLSPIdleTimeout  = 5 * time.Minute
	defaultLSPDiagTimeout  = 3 * time.Second
	defaultLSPReapInterval = 30 * time.Second
	minLSPReapInterval     = 100 * time.Millisecond
	defaultLSPFormatMax    = 20
	lspMaxMessageBytes     = 16 << 20 // 16 MiB cap per JSON-RPC frame
	lspStderrTailBytes     = 8192
	lspShutdownGrace       = 500 * time.Millisecond
	lspExitGrace           = 300 * time.Millisecond
	lspCloseJoinTimeout    = 1 * time.Second
)

// ErrLSPManagerClosed is returned when DiagnosticsAfterEdit is called on a closed LSPManager.
var ErrLSPManagerClosed = errors.New("lsp: manager is closed")

// LSPServerSpec configures one on-demand stdio LSP language server scoped to a project.
type LSPServerSpec struct {
	ProjectID   string
	Name        string
	Command     []string
	Extensions  []string
	IdleTimeout time.Duration
	DiagTimeout time.Duration
}

// LSPDiagnostic represents one concise diagnostic reported by an LSP server.
// Line and Col are 1-based inclusive coordinates matching ace_read / ace_edit.
type LSPDiagnostic struct {
	Line     int
	Col      int
	Severity string
	Code     string
	Source   string
	Message  string
}

type lspExtKey struct {
	projectID string
	ext       string
}

type lspClientKey struct {
	projectID     string
	specName      string
	workspaceRoot string
}

// LSPManager manages on-demand stdio JSON-RPC 2.0 LSP server processes keyed by
// (projectID, spec.Name, workspaceRoot), with deterministic idle reaping via an injectable Clock.
type LSPManager struct {
	mu            sync.Mutex
	specs         []LSPServerSpec
	extIndex      map[lspExtKey]LSPServerSpec
	clock         config.Clock
	ctx           context.Context
	cancel        context.CancelFunc
	clients       map[lspClientKey]*lspClient
	starting      map[lspClientKey]chan struct{}
	spawnWG       sync.WaitGroup
	reaperWG      sync.WaitGroup
	closingWG     sync.WaitGroup
	asyncCloseErr error
	closed        bool
}

// NewLSPManager creates a project-scoped on-demand LSPManager. When clock is nil,
// config.RealClock is used. When at least one valid spec is configured, NewLSPManager
// starts a clock-driven background idle reaper goroutine joined by Close().
func NewLSPManager(specs []LSPServerSpec, clock config.Clock) *LSPManager {
	if clock == nil {
		clock = config.RealClock{}
	}
	copied := make([]LSPServerSpec, 0, len(specs))
	extIndex := make(map[lspExtKey]LSPServerSpec, len(specs)*2)
	var minIdle time.Duration
	for _, raw := range specs {
		projectID := strings.TrimSpace(raw.ProjectID)
		name := strings.TrimSpace(raw.Name)
		if projectID == "" || name == "" || len(raw.Command) == 0 || strings.TrimSpace(raw.Command[0]) == "" {
			continue
		}
		cmdCopy := make([]string, len(raw.Command))
		copy(cmdCopy, raw.Command)
		exts := make([]string, 0, len(raw.Extensions))
		for _, ext := range raw.Extensions {
			e := strings.ToLower(strings.TrimSpace(ext))
			if e == "" {
				continue
			}
			if !strings.HasPrefix(e, ".") {
				e = "." + e
			}
			exts = append(exts, e)
		}
		if len(exts) == 0 {
			continue
		}
		idle := raw.IdleTimeout
		if idle <= 0 {
			idle = defaultLSPIdleTimeout
		}
		if minIdle == 0 || idle < minIdle {
			minIdle = idle
		}
		diag := raw.DiagTimeout
		if diag <= 0 {
			diag = defaultLSPDiagTimeout
		}
		spec := LSPServerSpec{
			ProjectID:   projectID,
			Name:        name,
			Command:     cmdCopy,
			Extensions:  exts,
			IdleTimeout: idle,
			DiagTimeout: diag,
		}
		copied = append(copied, spec)
		for _, e := range exts {
			ek := lspExtKey{projectID: projectID, ext: e}
			if _, exists := extIndex[ek]; !exists {
				extIndex[ek] = spec
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &LSPManager{
		specs:    copied,
		extIndex: extIndex,
		clock:    clock,
		ctx:      ctx,
		cancel:   cancel,
		clients:  make(map[lspClientKey]*lspClient),
		starting: make(map[lspClientKey]chan struct{}),
	}
	if len(copied) > 0 {
		reapInterval := minIdle / 2
		if reapInterval > defaultLSPReapInterval {
			reapInterval = defaultLSPReapInterval
		}
		if reapInterval < minLSPReapInterval {
			reapInterval = minLSPReapInterval
		}
		ticker := clock.NewTicker(reapInterval)
		m.reaperWG.Add(1)
		go func() {
			defer m.reaperWG.Done()
			defer ticker.Stop()
			for {
				select {
				case <-m.ctx.Done():
					return
				case now := <-ticker.C():
					m.ReapIdle(now)
				}
			}
		}()
	}
	return m
}

// ActiveClients reports the number of currently live LSP server processes managed by m.
func (m *LSPManager) ActiveClients() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, c := range m.clients {
		if c.isAlive() {
			count++
		}
	}
	return count
}

// HandlesPath reports whether m has a configured LSP server for projectID matching filePath's extension.
func (m *LSPManager) HandlesPath(projectID, filePath string) bool {
	projectID = strings.TrimSpace(projectID)
	if m == nil || projectID == "" {
		return false
	}
	ext := strings.ToLower(filepath.Ext(filePath))
	_, ok := m.extIndex[lspExtKey{projectID: projectID, ext: ext}]
	return ok
}

// DiagnosticsAfterEdit ensures an LSP client for (projectID, filePath's extension, workspaceRoot)
// is running, synchronizes content via didOpen or incrementing-version didChange, and waits up
// to the spec's DiagTimeout (or ctx) for the matching textDocument/publishDiagnostics notification.
// It returns (nil, nil) when projectID is empty or no configured spec matches (projectID, ext).
func (m *LSPManager) DiagnosticsAfterEdit(ctx context.Context, projectID, workspaceRoot, filePath, content string) ([]LSPDiagnostic, error) {
	projectID = strings.TrimSpace(projectID)
	if m == nil || projectID == "" {
		return nil, nil
	}
	ext := strings.ToLower(filepath.Ext(filePath))
	spec, ok := m.extIndex[lspExtKey{projectID: projectID, ext: ext}]
	if !ok {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	absRoot, absFile, err := resolveLSPPaths(workspaceRoot, filePath)
	if err != nil {
		return nil, err
	}
	m.ReapIdle(m.clock.Now())
	key := lspClientKey{projectID: spec.ProjectID, specName: spec.Name, workspaceRoot: absRoot}
	client, err := m.acquireClient(ctx, spec, absRoot)
	if err != nil {
		return nil, err
	}
	defer func() {
		client.touchAndRelease(m.clock.Now())
	}()

	return client.syncAndAwaitDiagnostics(ctx, m.clock, absFile, content, spec.DiagTimeout, func() {
		m.evictClientAsync(key, client)
	})
}

func (m *LSPManager) evictClientAsync(key lspClientKey, c *lspClient) {
	if m == nil || c == nil {
		return
	}
	c.markStdinHung()
	m.mu.Lock()
	if cur, ok := m.clients[key]; ok && cur == c {
		delete(m.clients, key)
	}
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closingWG.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.closingWG.Done()
		if err := c.close(); err != nil {
			m.mu.Lock()
			m.asyncCloseErr = errors.Join(m.asyncCloseErr, err)
			m.mu.Unlock()
		}
	}()
}

func resolveLSPPaths(workspaceRoot, filePath string) (absRoot, absFile string, err error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return "", "", errors.New("lsp: workspaceRoot is required")
	}
	if strings.TrimSpace(filePath) == "" {
		return "", "", errors.New("lsp: filePath is required")
	}
	absRoot, err = filepath.Abs(workspaceRoot)
	if err != nil {
		return "", "", fmt.Errorf("lsp: resolve workspaceRoot: %w", err)
	}
	absRoot = filepath.Clean(absRoot)
	if filepath.IsAbs(filePath) {
		absFile = filepath.Clean(filePath)
	} else {
		absFile = filepath.Clean(filepath.Join(absRoot, filePath))
	}
	return absRoot, absFile, nil
}

func (m *LSPManager) acquireClient(ctx context.Context, spec LSPServerSpec, absRoot string) (*lspClient, error) {
	key := lspClientKey{projectID: spec.ProjectID, specName: spec.Name, workspaceRoot: absRoot}
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, ErrLSPManagerClosed
		}
		if existing, ok := m.clients[key]; ok {
			if existing.isAlive() {
				existing.incInFlight(m.clock.Now())
				m.mu.Unlock()
				return existing, nil
			}
			delete(m.clients, key)
			m.closingWG.Add(1)
			m.mu.Unlock()
			// Reap dead client outside manager lock.
			cerr := existing.close()
			m.closingWG.Done()
			if cerr != nil {
				return nil, fmt.Errorf("lsp %s: reap exited server: %w", spec.Name, cerr)
			}
			continue
		}
		if waitCh, busy := m.starting[key]; busy {
			m.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-m.ctx.Done():
				return nil, ErrLSPManagerClosed
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		startCh := make(chan struct{})
		m.starting[key] = startCh
		m.spawnWG.Add(1)
		m.mu.Unlock()

		// Derive spawn context from m.ctx and caller ctx so manager Close() or caller
		// cancellation promptly aborts in-flight startup / initialize.
		spawnCtx, spawnCancel := context.WithCancel(m.ctx)
		stopCallerWatch := context.AfterFunc(ctx, spawnCancel)
		client, err := spawnLSPClient(spawnCtx, spec, absRoot, m.clock)
		stopCallerWatch()
		spawnCancel()

		if err != nil {
			m.mu.Lock()
			delete(m.starting, key)
			close(startCh)
			m.mu.Unlock()
			m.spawnWG.Done()
			if m.ctx.Err() != nil {
				return nil, ErrLSPManagerClosed
			}
			return nil, err
		}

		m.mu.Lock()
		if m.closed {
			// Keep startCh open until late-arriving client.close() finishes so Close()
			// never returns while this child process is still alive.
			delete(m.starting, key)
			m.mu.Unlock()
			cerr := client.close()
			close(startCh)
			m.spawnWG.Done()
			if cerr != nil {
				return nil, errors.Join(ErrLSPManagerClosed, cerr)
			}
			return nil, ErrLSPManagerClosed
		}
		client.incInFlight(m.clock.Now())
		m.clients[key] = client
		delete(m.starting, key)
		close(startCh)
		m.mu.Unlock()
		m.spawnWG.Done()
		return client, nil
	}
}

// ReapIdle shuts down and reaps any managed LSP servers that have been idle for at least
// their configured IdleTimeout as of now (or have already exited). It returns the number
// of clients reaped.
func (m *LSPManager) ReapIdle(now time.Time) int {
	if m == nil {
		return 0
	}
	var toClose []*lspClient
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return 0
	}
	for key, c := range m.clients {
		if !c.isAlive() || c.isIdleAt(now) {
			delete(m.clients, key)
			toClose = append(toClose, c)
		}
	}
	if len(toClose) > 0 {
		m.closingWG.Add(1)
	}
	m.mu.Unlock()

	if len(toClose) > 0 {
		defer m.closingWG.Done()
	}
	for _, c := range toClose {
		if err := c.close(); err != nil {
			// ReapIdle reports count; ensure reap attempt completed before moving on.
			continue
		}
	}
	return len(toClose)
}

// Close shuts down and reaps every managed LSP server process, cancels and awaits all
// in-flight spawns and idle reaps, stops the background idle reaper, and prevents future spawns.
// Calling Close multiple times is safe and idempotent.
func (m *LSPManager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	m.closed = true
	m.cancel()
	toClose := make([]*lspClient, 0, len(m.clients))
	for key, c := range m.clients {
		delete(m.clients, key)
		toClose = append(toClose, c)
	}
	pendingStarts := make([]chan struct{}, 0, len(m.starting))
	for _, ch := range m.starting {
		pendingStarts = append(pendingStarts, ch)
	}
	if len(toClose) > 0 {
		m.closingWG.Add(1)
	}
	m.mu.Unlock()

	var joined error
	if len(toClose) > 0 {
		for _, c := range toClose {
			if err := c.close(); err != nil {
				joined = errors.Join(joined, err)
			}
		}
		m.closingWG.Done()
	}

	for _, ch := range pendingStarts {
		<-ch
	}
	m.spawnWG.Wait()
	m.reaperWG.Wait()
	m.closingWG.Wait()

	m.mu.Lock()
	if m.asyncCloseErr != nil {
		joined = errors.Join(joined, m.asyncCloseErr)
		m.asyncCloseErr = nil
	}
	var stragglers []*lspClient
	for key, c := range m.clients {
		delete(m.clients, key)
		stragglers = append(stragglers, c)
	}
	m.mu.Unlock()
	for _, c := range stragglers {
		if err := c.close(); err != nil {
			joined = errors.Join(joined, err)
		}
	}
	return joined
}

// FormatLSPDiagnostics renders a concise diagnostics block ready to append to ace_edit output.
// Returns "" when diags is empty.
func FormatLSPDiagnostics(displayPath string, diags []LSPDiagnostic, maxItems int) string {
	if len(diags) == 0 {
		return ""
	}
	if maxItems <= 0 {
		maxItems = defaultLSPFormatMax
	}
	noun := "issues"
	if len(diags) == 1 {
		noun = "issue"
	}
	limit := len(diags)
	if limit > maxItems {
		limit = maxItems
	}
	var b strings.Builder
	fmt.Fprintf(&b, "LSP diagnostics (%s: %d %s):", displayPath, len(diags), noun)
	for i := 0; i < limit; i++ {
		d := diags[i]
		sev := d.Severity
		if sev == "" {
			sev = "info"
		}
		msg := collapseOutlineSpace(d.Message)
		fmt.Fprintf(&b, "\n  %s:%d:%d [%s] %s", displayPath, d.Line, d.Col, sev, msg)
		switch {
		case d.Source != "" && d.Code != "":
			fmt.Fprintf(&b, " (%s/%s)", d.Source, d.Code)
		case d.Source != "":
			fmt.Fprintf(&b, " (%s)", d.Source)
		case d.Code != "":
			fmt.Fprintf(&b, " (%s)", d.Code)
		}
	}
	if len(diags) > limit {
		fmt.Fprintf(&b, "\n  ... and %d more diagnostics", len(diags)-limit)
	}
	return b.String()
}

// --- Per-process stdio JSON-RPC 2.0 LSP client ---

type lspDiagWaiter struct {
	minVersion int
	ch         chan []LSPDiagnostic
}

type lspRPCResponse struct {
	Result json.RawMessage
	Err    *RPCError
}

type lspClient struct {
	spec          LSPServerSpec
	workspaceRoot string

	cmd        *exec.Cmd
	procCancel context.CancelFunc
	pgid       int
	stdin      io.WriteCloser
	stdout     io.ReadCloser
	stderr     io.ReadCloser

	writeMu   sync.Mutex
	docSem    chan struct{}
	stdinHung atomic.Bool

	stateMu     sync.Mutex
	pending     map[int64]chan lspRPCResponse
	diagWaiters map[string][]lspDiagWaiter
	docs        map[string]int
	lastUsed    time.Time
	inFlight    int
	initialized bool
	closed      bool
	waitErr     error
	stderrBuf   bytes.Buffer

	nextID atomic.Int64

	done         chan struct{}
	waitResultCh chan error
	readerDone   chan struct{}
	stderrDone   chan struct{}
	writeWG      sync.WaitGroup
	wg           sync.WaitGroup
	closeOnce    sync.Once
	closeErr     error
}

func reapStartedCmd(specName string, started *exec.Cmd, cancel context.CancelFunc, extraClosers ...io.Closer) error {
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- started.Wait()
		close(waitCh)
	}()
	var closeErr error
	if started.Process != nil {
		kerr := procutil.KillProcessGroup(started.Process.Pid, time.After, 100*time.Millisecond, 250*time.Millisecond, 2*time.Second, waitCh)
		if procutil.PGIDAlive(started.Process.Pid) {
			closeErr = errors.Join(closeErr, fmt.Errorf("lsp %s: pgid -%d survived startup cleanup: %w", specName, started.Process.Pid, kerr))
		}
	}
	cancel()
	for _, cl := range extraClosers {
		if cerr := cl.Close(); cerr != nil && !errors.Is(cerr, os.ErrClosed) {
			closeErr = errors.Join(closeErr, cerr)
		}
	}
	waitDoneWithTimeout(waitCh, lspCloseJoinTimeout)
	return closeErr
}

func spawnLSPClient(ctx context.Context, spec LSPServerSpec, absRoot string, clock config.Clock) (*lspClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("lsp %s: stdin pipe: %w", spec.Name, err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("lsp %s: stdout pipe: %w", spec.Name, err), stdinR.Close(), stdinW.Close())
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("lsp %s: stderr pipe: %w", spec.Name, err),
			stdinR.Close(), stdinW.Close(), stdoutR.Close(), stdoutW.Close())
	}

	procCtx, procCancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, spec.Command[0], spec.Command[1:]...)
	cmd.Dir = absRoot
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	procutil.ConfigureCmdPGID(cmd, 2*time.Second)

	if err := cmd.Start(); err != nil {
		procCancel()
		return nil, errors.Join(
			fmt.Errorf("lsp %s: start %q: %w", spec.Name, spec.Command[0], err),
			stdinR.Close(), stdinW.Close(), stdoutR.Close(), stdoutW.Close(), stderrR.Close(), stderrW.Close(),
		)
	}
	// Close child-side pipe fds in the parent so EOF fires cleanly when the child exits.
	// On any post-Start failure, kill the process group and reap cmd.Wait() to avoid zombies.
	if err := errors.Join(stdinR.Close(), stdoutW.Close(), stderrW.Close()); err != nil {
		return nil, errors.Join(err, reapStartedCmd(spec.Name, cmd, procCancel, stdinW, stdoutR, stderrR))
	}

	c := &lspClient{
		spec:          spec,
		workspaceRoot: absRoot,
		cmd:           cmd,
		procCancel:    procCancel,
		pgid:          cmd.Process.Pid,
		stdin:         stdinW,
		stdout:        stdoutR,
		stderr:        stderrR,
		docSem:        make(chan struct{}, 1),
		pending:       make(map[int64]chan lspRPCResponse),
		diagWaiters:   make(map[string][]lspDiagWaiter),
		docs:          make(map[string]int),
		lastUsed:      clock.Now(),
		done:          make(chan struct{}),
		waitResultCh:  make(chan error, 1),
		readerDone:    make(chan struct{}),
		stderrDone:    make(chan struct{}),
	}

	go func() {
		werr := cmd.Wait()
		c.stateMu.Lock()
		c.waitErr = werr
		c.stateMu.Unlock()
		close(c.done)
		c.waitResultCh <- werr
		close(c.waitResultCh)
	}()
	go c.drainStderr()
	go c.readLoop()

	initTimeout := spec.DiagTimeout
	if initTimeout < 5*time.Second {
		initTimeout = 5 * time.Second
	}
	if err := c.initialize(ctx, clock, initTimeout); err != nil {
		if cerr := c.close(); cerr != nil {
			return nil, errors.Join(err, cerr)
		}
		return nil, err
	}
	c.stateMu.Lock()
	c.initialized = true
	c.stateMu.Unlock()
	return c, nil
}

func (c *lspClient) isAlive() bool {
	select {
	case <-c.done:
		return false
	default:
	}
	c.stateMu.Lock()
	closed := c.closed
	c.stateMu.Unlock()
	return !closed
}

func (c *lspClient) incInFlight(now time.Time) {
	c.stateMu.Lock()
	c.inFlight++
	c.lastUsed = now
	c.stateMu.Unlock()
}

func (c *lspClient) touchAndRelease(now time.Time) {
	c.stateMu.Lock()
	if c.inFlight > 0 {
		c.inFlight--
	}
	c.lastUsed = now
	c.stateMu.Unlock()
}

func (c *lspClient) isIdleAt(now time.Time) bool {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.inFlight > 0 || c.spec.IdleTimeout <= 0 {
		return false
	}
	return !now.Before(c.lastUsed.Add(c.spec.IdleTimeout))
}

func (c *lspClient) getExitErr() error {
	c.stateMu.Lock()
	werr := c.waitErr
	tail := strings.TrimSpace(c.stderrBuf.String())
	c.stateMu.Unlock()
	if werr == nil {
		if tail != "" {
			return fmt.Errorf("exited cleanly (stderr: %s)", tail)
		}
		return errors.New("exited")
	}
	if tail != "" {
		return fmt.Errorf("%w (stderr: %s)", werr, tail)
	}
	return werr
}

func (c *lspClient) initialize(ctx context.Context, clock config.Clock, timeout time.Duration) error {
	rootURI := pathToFileURI(c.workspaceRoot)
	params := map[string]any{
		"processId": os.Getpid(),
		"rootPath":  c.workspaceRoot,
		"rootUri":   rootURI,
		"workspaceFolders": []map[string]string{
			{"uri": rootURI, "name": filepath.Base(c.workspaceRoot)},
		},
		"capabilities": map[string]any{
			"textDocument": map[string]any{
				"synchronization": map[string]any{
					"dynamicRegistration": false,
					"didSave":             true,
				},
				"publishDiagnostics": map[string]any{
					"versionSupport": true,
				},
			},
		},
	}
	if _, err := c.sendRequest(ctx, clock.After(timeout), "initialize", params); err != nil {
		return fmt.Errorf("lsp %s: initialize: %w", c.spec.Name, err)
	}
	if err := c.sendNotification("initialized", map[string]any{}); err != nil {
		return fmt.Errorf("lsp %s: initialized: %w", c.spec.Name, err)
	}
	return nil
}

func (c *lspClient) markStdinHung() {
	c.stdinHung.Store(true)
	c.stateMu.Lock()
	c.closed = true
	c.stateMu.Unlock()
}

func (c *lspClient) syncAndAwaitDiagnostics(
	ctx context.Context,
	clock config.Clock,
	absFile, content string,
	diagTimeout time.Duration,
	onHung func(),
) ([]LSPDiagnostic, error) {
	uri := pathToFileURI(absFile)
	normURI := normalizeFileURI(uri)
	waitCh := make(chan []LSPDiagnostic, 1)
	timerCh := clock.After(diagTimeout)

	select {
	case c.docSem <- struct{}{}:
	case <-timerCh:
		if onHung != nil {
			onHung()
		}
		return nil, fmt.Errorf("lsp %s: sync timed out after %s for %s: %w",
			c.spec.Name, diagTimeout, absFile, context.DeadlineExceeded)
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, fmt.Errorf("lsp %s: server exited before sync: %w", c.spec.Name, c.getExitErr())
	}

	c.stateMu.Lock()
	if c.closed || c.stdinHung.Load() {
		c.stateMu.Unlock()
		<-c.docSem
		return nil, ErrLSPManagerClosed
	}
	prevVer, opened := c.docs[normURI]
	nextVer := 1
	if opened {
		nextVer = prevVer + 1
	}
	c.docs[normURI] = nextVer
	c.diagWaiters[normURI] = append(c.diagWaiters[normURI], lspDiagWaiter{
		minVersion: nextVer,
		ch:         waitCh,
	})
	c.writeWG.Add(1)
	c.stateMu.Unlock()

	defer c.removeDiagWaiter(normURI, waitCh)

	var method string
	var params any
	if !opened {
		method = "textDocument/didOpen"
		params = map[string]any{
			"textDocument": map[string]any{
				"uri":        uri,
				"languageId": languageIDForPath(absFile),
				"version":    nextVer,
				"text":       content,
			},
		}
	} else {
		method = "textDocument/didChange"
		params = map[string]any{
			"textDocument": map[string]any{
				"uri":     uri,
				"version": nextVer,
			},
			"contentChanges": []map[string]string{
				{"text": content},
			},
		}
	}

	writeDone := make(chan error, 1)
	go func() {
		defer c.writeWG.Done()
		writeDone <- c.sendNotification(method, params)
	}()

	var sendErr error
	var writeTimedOutOrCanceled bool
	select {
	case sendErr = <-writeDone:
	case <-timerCh:
		writeTimedOutOrCanceled = true
		sendErr = fmt.Errorf("lsp %s: sync timed out after %s for %s: %w",
			c.spec.Name, diagTimeout, absFile, context.DeadlineExceeded)
	case <-ctx.Done():
		writeTimedOutOrCanceled = true
		sendErr = ctx.Err()
	case <-c.done:
		sendErr = fmt.Errorf("lsp %s: server exited during sync: %w", c.spec.Name, c.getExitErr())
	}

	if writeTimedOutOrCanceled {
		c.markStdinHung()
		if onHung != nil {
			onHung()
		}
	}
	<-c.docSem

	if sendErr != nil {
		if writeTimedOutOrCanceled {
			return nil, sendErr
		}
		return nil, fmt.Errorf("lsp %s: sync %s: %w", c.spec.Name, absFile, sendErr)
	}

	select {
	case diags := <-waitCh:
		return diags, nil
	case <-timerCh:
		return nil, fmt.Errorf("lsp %s: diagnostics timed out after %s for %s: %w",
			c.spec.Name, diagTimeout, absFile, context.DeadlineExceeded)
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, fmt.Errorf("lsp %s: server exited before diagnostics: %w", c.spec.Name, c.getExitErr())
	}
}

func (c *lspClient) removeDiagWaiter(normURI string, ch chan []LSPDiagnostic) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	list := c.diagWaiters[normURI]
	if len(list) == 0 {
		return
	}
	out := list[:0]
	for _, w := range list {
		if w.ch != ch {
			out = append(out, w)
		}
	}
	if len(out) == 0 {
		delete(c.diagWaiters, normURI)
	} else {
		c.diagWaiters[normURI] = out
	}
}

func (c *lspClient) sendRequest(ctx context.Context, timeoutCh <-chan time.Time, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	respCh := make(chan lspRPCResponse, 1)

	c.stateMu.Lock()
	if c.closed {
		c.stateMu.Unlock()
		return nil, ErrLSPManagerClosed
	}
	c.pending[id] = respCh
	c.stateMu.Unlock()

	defer func() {
		c.stateMu.Lock()
		delete(c.pending, id)
		c.stateMu.Unlock()
	}()

	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	if err := c.writeJSON(req); err != nil {
		return nil, err
	}

	select {
	case resp := <-respCh:
		if resp.Err != nil {
			return nil, fmt.Errorf("rpc error %d: %s", resp.Err.Code, resp.Err.Message)
		}
		return resp.Result, nil
	case <-timeoutCh:
		return nil, fmt.Errorf("%s timed out: %w", method, context.DeadlineExceeded)
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, fmt.Errorf("%s failed: server exited: %w", method, c.getExitErr())
	}
}

func (c *lspClient) sendNotification(method string, params any) error {
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	}
	return c.writeJSON(msg)
}

func (c *lspClient) writeJSON(v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return writeLSPMessage(c.stdin, payload)
}

func (c *lspClient) drainStderr() {
	defer close(c.stderrDone)
	buf := make([]byte, 2048)
	for {
		n, err := c.stderr.Read(buf)
		if n > 0 {
			c.stateMu.Lock()
			if c.stderrBuf.Len() < lspStderrTailBytes {
				remain := lspStderrTailBytes - c.stderrBuf.Len()
				if n > remain {
					n = remain
				}
				if _, werr := c.stderrBuf.Write(buf[:n]); werr != nil {
					c.stateMu.Unlock()
					return
				}
			}
			c.stateMu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

type lspIncomingEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

func (c *lspClient) readLoop() {
	defer close(c.readerDone)
	br := bufio.NewReader(c.stdout)
	for {
		payload, err := readLSPMessage(br)
		if err != nil {
			return
		}
		var env lspIncomingEnvelope
		if err := json.Unmarshal(payload, &env); err != nil {
			continue
		}
		hasID := len(env.ID) > 0 && string(bytes.TrimSpace(env.ID)) != "null"
		switch {
		case env.Method != "" && hasID:
			// Server-to-client request (e.g. workspace/configuration, client/registerCapability).
			reqID := append(json.RawMessage(nil), env.ID...)
			c.wg.Add(1)
			go func() {
				defer c.wg.Done()
				resp := map[string]any{
					"jsonrpc": "2.0",
					"id":      reqID,
					"result":  nil,
				}
				if werr := c.writeJSON(resp); werr != nil {
					return
				}
			}()
		case env.Method != "" && !hasID:
			if env.Method == "textDocument/publishDiagnostics" {
				c.handlePublishDiagnostics(env.Params)
			}
		case env.Method == "" && hasID:
			var id int64
			if err := json.Unmarshal(env.ID, &id); err != nil {
				continue
			}
			c.stateMu.Lock()
			ch, ok := c.pending[id]
			if ok {
				delete(c.pending, id)
			}
			c.stateMu.Unlock()
			if ok {
				ch <- lspRPCResponse{Result: env.Result, Err: env.Error}
			}
		}
	}
}

type lspPublishDiagnosticsParams struct {
	URI         string             `json:"uri"`
	Version     *int               `json:"version,omitempty"`
	Diagnostics []lspRawDiagnostic `json:"diagnostics"`
}

type lspRawDiagnostic struct {
	Range struct {
		Start struct {
			Line      int `json:"line"`
			Character int `json:"character"`
		} `json:"start"`
	} `json:"range"`
	Severity int             `json:"severity"`
	Code     json.RawMessage `json:"code,omitempty"`
	Source   string          `json:"source,omitempty"`
	Message  string          `json:"message"`
}

func (c *lspClient) handlePublishDiagnostics(raw json.RawMessage) {
	var params lspPublishDiagnosticsParams
	if err := json.Unmarshal(raw, &params); err != nil || params.URI == "" {
		return
	}
	diags := make([]LSPDiagnostic, 0, len(params.Diagnostics))
	for _, rd := range params.Diagnostics {
		diags = append(diags, LSPDiagnostic{
			Line:     rd.Range.Start.Line + 1,
			Col:      rd.Range.Start.Character + 1,
			Severity: lspSeverityString(rd.Severity),
			Code:     decodeLSPCode(rd.Code),
			Source:   strings.TrimSpace(rd.Source),
			Message:  strings.TrimSpace(rd.Message),
		})
	}
	sortLSPDiagnostics(diags)

	normURI := normalizeFileURI(params.URI)
	c.stateMu.Lock()
	waiters := c.diagWaiters[normURI]
	if len(waiters) == 0 {
		c.stateMu.Unlock()
		return
	}
	remaining := waiters[:0]
	for _, w := range waiters {
		if params.Version != nil && *params.Version < w.minVersion {
			remaining = append(remaining, w)
			continue
		}
		cp := make([]LSPDiagnostic, len(diags))
		copy(cp, diags)
		select {
		case w.ch <- cp:
		default:
		}
	}
	if len(remaining) == 0 {
		delete(c.diagWaiters, normURI)
	} else {
		c.diagWaiters[normURI] = remaining
	}
	c.stateMu.Unlock()
}

func waitDoneWithTimeout[T any](ch <-chan T, timeout time.Duration) bool {
	select {
	case <-ch:
		return true
	default:
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	}
}

func (c *lspClient) close() error {
	c.closeOnce.Do(func() {
		c.stateMu.Lock()
		c.closed = true
		initialized := c.initialized
		c.stateMu.Unlock()

		// Graceful shutdown/exit in a helper goroutine guarded by a wall-clock grace timer so
		// neither a blocked stdin write nor a wedged writeMu can deadlock close().
		alreadyExited := false
		select {
		case <-c.done:
			alreadyExited = true
		default:
		}
		var shutdownDone chan struct{}
		var gracefulOK atomic.Bool
		if !alreadyExited && initialized && !c.stdinHung.Load() {
			shutdownDone = make(chan struct{})
			shutdownAbort := make(chan struct{})
			graceTimer := time.NewTimer(lspShutdownGrace)
			go func() {
				defer close(shutdownDone)
				if _, err := c.sendShutdownRequest(shutdownAbort); err == nil {
					gracefulOK.Store(true)
					if werr := c.sendNotification("exit", nil); werr != nil {
						return
					}
				}
			}()
			select {
			case <-shutdownDone:
			case <-c.done:
				alreadyExited = true
			case <-graceTimer.C:
			}
			graceTimer.Stop()
			close(shutdownAbort)
		}

		// If graceful shutdown completed cleanly, close stdin and give the child a brief
		// exit window before escalating to PGID kill.
		if gracefulOK.Load() && !alreadyExited {
			if err := c.stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
				c.closeErr = errors.Join(c.closeErr, err)
			}
			exitTimer := time.NewTimer(lspExitGrace)
			select {
			case <-c.done:
			case <-exitTimer.C:
			}
			exitTimer.Stop()
		}

		// If the child is unresponsive or still alive, kill the process group FIRST without
		// acquiring c.writeMu so any blocked stdin writes immediately break with EPIPE.
		leaderReaped := false
		select {
		case <-c.done:
			leaderReaped = true
		default:
		}

		if !leaderReaped || procutil.PGIDAlive(c.pgid) {
			var waitCh <-chan error
			if !leaderReaped {
				waitCh = c.waitResultCh
			}
			kerr := procutil.KillProcessGroup(c.pgid, time.After, 250*time.Millisecond, 500*time.Millisecond, 2*time.Second, waitCh)
			if procutil.PGIDAlive(c.pgid) {
				c.closeErr = errors.Join(c.closeErr, fmt.Errorf("lsp %s: pgid -%d survived reap: %w", c.spec.Name, c.pgid, kerr))
			}
		}

		// Cancel procCtx and close all parent-side pipes unconditionally so blocked readers or
		// writers unblock even if an inherited grandchild FD survived.
		c.procCancel()
		if err := c.stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			c.closeErr = errors.Join(c.closeErr, err)
		}
		if err := c.stdout.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			c.closeErr = errors.Join(c.closeErr, err)
		}
		if err := c.stderr.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			c.closeErr = errors.Join(c.closeErr, err)
		}

		// Reap cmd.Wait() and join background goroutines with a bounded timeout.
		waitDoneWithTimeout(c.done, lspCloseJoinTimeout)
		readerExited := waitDoneWithTimeout(c.readerDone, lspCloseJoinTimeout)
		waitDoneWithTimeout(c.stderrDone, lspCloseJoinTimeout)
		if shutdownDone != nil {
			waitDoneWithTimeout(shutdownDone, lspCloseJoinTimeout)
		}
		writeWGDone := make(chan struct{})
		go func() {
			c.writeWG.Wait()
			close(writeWGDone)
		}()
		waitDoneWithTimeout(writeWGDone, lspCloseJoinTimeout)
		if readerExited {
			wgDone := make(chan struct{})
			go func() {
				c.wg.Wait()
				close(wgDone)
			}()
			waitDoneWithTimeout(wgDone, lspCloseJoinTimeout)
		}
	})
	return c.closeErr
}

func (c *lspClient) sendShutdownRequest(abortCh <-chan struct{}) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	respCh := make(chan lspRPCResponse, 1)

	c.stateMu.Lock()
	c.pending[id] = respCh
	c.stateMu.Unlock()

	defer func() {
		c.stateMu.Lock()
		delete(c.pending, id)
		c.stateMu.Unlock()
	}()

	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "shutdown",
		"params":  nil,
	}
	if err := c.writeJSON(req); err != nil {
		return nil, err
	}
	select {
	case resp := <-respCh:
		if resp.Err != nil {
			return nil, fmt.Errorf("shutdown rpc error %d: %s", resp.Err.Code, resp.Err.Message)
		}
		return resp.Result, nil
	case <-abortCh:
		return nil, context.DeadlineExceeded
	case <-c.done:
		return nil, nil
	}
}

// --- JSON-RPC 2.0 Content-Length framing and helpers ---

func writeLSPMessage(w io.Writer, payload []byte) error {
	var buf bytes.Buffer
	buf.Grow(len(payload) + 32)
	fmt.Fprintf(&buf, "Content-Length: %d\r\n\r\n", len(payload))
	buf.Write(payload)
	_, err := w.Write(buf.Bytes())
	return err
}

func readLSPMessage(br *bufio.Reader) ([]byte, error) {
	contentLen := -1
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			if contentLen >= 0 {
				break
			}
			continue
		}
		colon := strings.IndexByte(trimmed, ':')
		if colon < 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(trimmed[:colon]))
		val := strings.TrimSpace(trimmed[colon+1:])
		if key == "content-length" {
			n, perr := strconv.Atoi(val)
			if perr != nil || n < 0 || n > lspMaxMessageBytes {
				return nil, fmt.Errorf("lsp: invalid Content-Length %q", val)
			}
			contentLen = n
		}
	}
	if contentLen <= 0 {
		return nil, errors.New("lsp: missing or zero Content-Length header")
	}
	payload := make([]byte, contentLen)
	if _, err := io.ReadFull(br, payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func pathToFileURI(absPath string) string {
	u := &url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(filepath.Clean(absPath)),
	}
	return u.String()
}

func normalizeFileURI(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "file") {
		return strings.TrimSpace(raw)
	}
	norm := &url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(filepath.Clean(u.Path)),
	}
	return norm.String()
}

func lspSeverityString(sev int) string {
	switch sev {
	case 1:
		return "error"
	case 2:
		return "warning"
	case 3:
		return "info"
	case 4:
		return "hint"
	default:
		return "info"
	}
}

func lspSeverityRank(sev string) int {
	switch sev {
	case "error":
		return 1
	case "warning":
		return 2
	case "info":
		return 3
	case "hint":
		return 4
	default:
		return 5
	}
}

func decodeLSPCode(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var n int64
	if err := json.Unmarshal(trimmed, &n); err == nil {
		return strconv.FormatInt(n, 10)
	}
	return string(trimmed)
}

func sortLSPDiagnostics(diags []LSPDiagnostic) {
	sort.SliceStable(diags, func(i, j int) bool {
		ri, rj := lspSeverityRank(diags[i].Severity), lspSeverityRank(diags[j].Severity)
		if ri != rj {
			return ri < rj
		}
		if diags[i].Line != diags[j].Line {
			return diags[i].Line < diags[j].Line
		}
		if diags[i].Col != diags[j].Col {
			return diags[i].Col < diags[j].Col
		}
		if diags[i].Source != diags[j].Source {
			return diags[i].Source < diags[j].Source
		}
		if diags[i].Code != diags[j].Code {
			return diags[i].Code < diags[j].Code
		}
		return diags[i].Message < diags[j].Message
	})
}

func languageIDForPath(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go":
		return "go"
	case ".ts":
		return "typescript"
	case ".tsx":
		return "typescriptreact"
	case ".js", ".mjs", ".cjs":
		return "javascript"
	case ".jsx":
		return "javascriptreact"
	case ".rs":
		return "rust"
	case ".py":
		return "python"
	case ".c":
		return "c"
	case ".h", ".hh", ".hpp", ".cc", ".cpp", ".cxx":
		return "cpp"
	case ".nix":
		return "nix"
	case ".toml":
		return "toml"
	case ".sql":
		return "sql"
	case ".md", ".markdown":
		return "markdown"
	case ".json":
		return "json"
	default:
		return "plaintext"
	}
}
