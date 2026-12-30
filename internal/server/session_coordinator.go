package server

import (
	"context"
	"sync"

	"github.com/AttODao/ace-lab/internal/acp"
)

// stopSessionSLATimeout bounds every StopSession / StopAllWorkers resource teardown so the
// REST handler answers within the documented 2.5s SLA even when an ACP worker refuses to
// exit or an execution lease is still being cancelled. It is derived from the ACP runtime's
// own DefaultStopSLA so the two budgets can never drift apart.
const stopSessionSLATimeout = acp.DefaultStopSLA

// sessionGuard is the ref-counted per-session state-transition mutex holder. sem is a
// 1-buffered channel so waiters can honour context cancellation; refs counts holders plus
// waiters so an idle guard can be reclaimed from the coordinator map.
type sessionGuard struct {
	sem  chan struct{}
	refs int
}

// SessionCoordinator centralises the per-session server state that must either be
// serialised (state transitions) or interrupted without waiting (stop / steer).
//
// Level 1 - state-transition mutex (AcquireTransition / WithTransition):
//
//	Serialises validation and application of attention_state transitions (idle, running,
//	waiting_exec, blocked, handoff, errored, archived) across the four state planes: SQLite
//	rows, acp.WorkerManager sessions, policy/mcp session state, and
//	<runtime_dir>/steer/*.queue. It is held only for the short validate-and-apply critical
//	section and is never held across an in-flight LLM turn. Guards are ref-counted and
//	removed from the map when the last holder releases, so memory stays bounded across
//	session lifetimes.
//
// Level 2 - fast path (BeginStopping / EndStopping / IsStopping / ActiveDispatch /
// RegisterActiveDispatch / FinishActiveDispatch / CancelActiveDispatchForStop):
//
//	A single short-lived mutex over stop markers and active dispatch handles. StopSession
//	(<= 2.5s SLA) and Steer only ever take this path, so they never wait for an in-flight
//	LLM turn and never wait for a held transition mutex.
//
// The zero value is ready to use, which keeps bare Server{} literals in tests safe.
type SessionCoordinator struct {
	mu     sync.Mutex
	guards map[string]*sessionGuard

	dispatchMu       sync.Mutex
	dispatchGen      uint64
	activeDispatches map[string]*activeDispatch
	stoppingSessions map[string]int
}

// newSessionCoordinator returns a coordinator with its level-2 maps pre-allocated.
func newSessionCoordinator() *SessionCoordinator {
	return &SessionCoordinator{
		guards:           make(map[string]*sessionGuard),
		activeDispatches: make(map[string]*activeDispatch),
		stoppingSessions: make(map[string]int),
	}
}

// guardFor returns the guard for sessionID and registers one reference on it.
func (c *SessionCoordinator) guardFor(sessionID string) *sessionGuard {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.guards == nil {
		c.guards = make(map[string]*sessionGuard)
	}
	g, ok := c.guards[sessionID]
	if !ok {
		g = &sessionGuard{sem: make(chan struct{}, 1)}
		c.guards[sessionID] = g
	}
	g.refs++
	return g
}

// releaseGuard drops one reference and reclaims the guard once nothing references it.
func (c *SessionCoordinator) releaseGuard(sessionID string, g *sessionGuard) {
	c.mu.Lock()
	g.refs--
	if g.refs <= 0 {
		if cur, ok := c.guards[sessionID]; ok && cur == g {
			delete(c.guards, sessionID)
		}
	}
	c.mu.Unlock()
}

// AcquireTransition blocks until the per-session state-transition mutex is held and returns
// an idempotent release func. Callers must release it before any long-running work such as
// an LLM turn, and must never re-acquire the same session's mutex while holding it.
func (c *SessionCoordinator) AcquireTransition(sessionID string) func() {
	g := c.guardFor(sessionID)
	g.sem <- struct{}{}
	var once sync.Once
	return func() {
		once.Do(func() {
			<-g.sem
			c.releaseGuard(sessionID, g)
		})
	}
}

// WithTransition runs fn while holding the per-session state-transition mutex. Waiting for
// the mutex honours ctx cancellation and returns ctx.Err() without running fn.
func (c *SessionCoordinator) WithTransition(ctx context.Context, sessionID string, fn func(context.Context) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	g := c.guardFor(sessionID)
	select {
	case g.sem <- struct{}{}:
	case <-ctx.Done():
		c.releaseGuard(sessionID, g)
		return ctx.Err()
	}
	defer func() {
		<-g.sem
		c.releaseGuard(sessionID, g)
	}()
	return fn(ctx)
}

// TransitionGuardCount reports how many per-session transition guards are currently live.
// It exists so tests can assert that idle guards are reclaimed.
func (c *SessionCoordinator) TransitionGuardCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.guards)
}

// BeginStopping marks sessionID as having an in-flight stop so concurrent dispatch
// bookkeeping (waiting_exec lease clears, prompt-queue drains) backs off.
func (c *SessionCoordinator) BeginStopping(sessionID string) {
	c.dispatchMu.Lock()
	if c.stoppingSessions == nil {
		c.stoppingSessions = make(map[string]int)
	}
	c.stoppingSessions[sessionID]++
	c.dispatchMu.Unlock()
}

// EndStopping releases one stop marker for sessionID.
func (c *SessionCoordinator) EndStopping(sessionID string) {
	c.dispatchMu.Lock()
	if n := c.stoppingSessions[sessionID]; n <= 1 {
		delete(c.stoppingSessions, sessionID)
	} else {
		c.stoppingSessions[sessionID] = n - 1
	}
	c.dispatchMu.Unlock()
}

// IsStopping reports whether a stop is currently in flight for sessionID.
func (c *SessionCoordinator) IsStopping(sessionID string) bool {
	c.dispatchMu.Lock()
	n := c.stoppingSessions[sessionID]
	c.dispatchMu.Unlock()
	return n > 0
}

// ActiveDispatch returns the in-flight dispatch handle for sessionID, if any.
func (c *SessionCoordinator) ActiveDispatch(sessionID string) *activeDispatch {
	c.dispatchMu.Lock()
	d := c.activeDispatches[sessionID]
	c.dispatchMu.Unlock()
	return d
}

// ShouldSkipWaitingExecClear reports whether a waiting_exec lease clear must be ignored
// because the session is being stopped or a newer dispatch owns the session.
func (c *SessionCoordinator) ShouldSkipWaitingExecClear(sessionID string) bool {
	c.dispatchMu.Lock()
	skip := c.stoppingSessions[sessionID] > 0 || c.activeDispatches[sessionID] != nil
	c.dispatchMu.Unlock()
	return skip
}

// RegisterActiveDispatch installs a fresh dispatch handle for sessionID derived from parent
// and cancels any previous handle so at most one turn owns the session.
func (c *SessionCoordinator) RegisterActiveDispatch(sessionID string, parent context.Context) (context.Context, *activeDispatch) {
	if parent == nil {
		parent = context.Background()
	}
	turnCtx, cancel := context.WithCancel(parent)
	c.dispatchMu.Lock()
	if c.activeDispatches == nil {
		c.activeDispatches = make(map[string]*activeDispatch)
	}
	prev := c.activeDispatches[sessionID]
	c.dispatchGen++
	d := &activeDispatch{
		cancel: cancel,
		done:   make(chan struct{}),
		gen:    c.dispatchGen,
	}
	c.activeDispatches[sessionID] = d
	c.dispatchMu.Unlock()
	if prev != nil {
		prev.cancel()
	}
	return turnCtx, d
}

// FinishActiveDispatch removes d from the active map (only when it still owns the session),
// cancels its turn context, and closes its done channel exactly once.
func (c *SessionCoordinator) FinishActiveDispatch(sessionID string, d *activeDispatch) {
	if d == nil {
		return
	}
	d.cancel()
	c.dispatchMu.Lock()
	if cur, ok := c.activeDispatches[sessionID]; ok && cur == d && cur.gen == d.gen {
		delete(c.activeDispatches, sessionID)
	}
	c.dispatchMu.Unlock()
	close(d.done)
}

// CancelActiveDispatchForStop marks the in-flight dispatch as stopped by the caller and
// cancels its turn context without waiting for the turn goroutine to unwind.
func (c *SessionCoordinator) CancelActiveDispatchForStop(sessionID string) *activeDispatch {
	d := c.ActiveDispatch(sessionID)
	if d == nil {
		return nil
	}
	d.stoppedByCaller.Store(true)
	d.cancel()
	return d
}
