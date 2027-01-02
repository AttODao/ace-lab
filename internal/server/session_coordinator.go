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
// RegisterActiveDispatch / FinishActiveDispatch / CancelActiveDispatchForStop /
// TurnGen / BumpTurnGen):
//
//	A single short-lived mutex over stop markers, active dispatch handles, and the
//	monotonic per-session TurnGen counter. StopSession (<= 2.5s SLA) and Steer only ever
//	take this path, so they never wait for an in-flight LLM turn, never wait for a held
//	transition mutex, and never wait for a 10s session mutation lock.
//
// Level 3 - per-session mutation lock (LockSessionMutation / LockSessionMutationContext):
//
//	Serialises ONLY next-turn dispatch setup/replay loading, compactSession, and
//	RewindSession across SQLite commit + detached 10s ResetSessionForReplay so a delayed
//	post-commit worker reset can never race a newly dispatched turn or concurrent rewind.
//	Lock order is strictly Level 1 (AcquireTransition, if held) -> Level 3
//	(LockSessionMutation) -> Level 2 (dispatchMu). StopSession MUST NEVER acquire
//	LockSessionMutation.
//
// The zero value is ready to use, which keeps bare Server{} literals in tests safe.
type SessionCoordinator struct {
	mu     sync.Mutex
	guards map[string]*sessionGuard

	mutMu     sync.Mutex
	mutGuards map[string]*sessionGuard

	dispatchMu         sync.Mutex
	dispatchGen        uint64
	activeDispatches   map[string]*activeDispatch
	stoppingSessions   map[string]int
	turnGen            map[string]uint64
	autoCompactCancels map[string]context.CancelFunc
	autoCompactGen     map[string]uint64
}

// newSessionCoordinator returns a coordinator with its maps pre-allocated.
func newSessionCoordinator() *SessionCoordinator {
	return &SessionCoordinator{
		guards:             make(map[string]*sessionGuard),
		mutGuards:          make(map[string]*sessionGuard),
		activeDispatches:   make(map[string]*activeDispatch),
		stoppingSessions:   make(map[string]int),
		turnGen:            make(map[string]uint64),
		autoCompactCancels: make(map[string]context.CancelFunc),
		autoCompactGen:     make(map[string]uint64),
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
	if err := ctx.Err(); err != nil {
		return err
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

func (c *SessionCoordinator) mutationGuardFor(sessionID string) *sessionGuard {
	c.mutMu.Lock()
	defer c.mutMu.Unlock()
	if c.mutGuards == nil {
		c.mutGuards = make(map[string]*sessionGuard)
	}
	g, ok := c.mutGuards[sessionID]
	if !ok {
		g = &sessionGuard{sem: make(chan struct{}, 1)}
		c.mutGuards[sessionID] = g
	}
	g.refs++
	return g
}

func (c *SessionCoordinator) releaseMutationGuard(sessionID string, g *sessionGuard) {
	c.mutMu.Lock()
	g.refs--
	if g.refs <= 0 {
		if cur, ok := c.mutGuards[sessionID]; ok && cur == g {
			delete(c.mutGuards, sessionID)
		}
	}
	c.mutMu.Unlock()
}

// LockSessionMutation acquires the per-session mutation lock used to serialize next-turn
// dispatch setup, compactSession, and RewindSession across DB commit + detached 10s
// ResetSessionForReplay. StopSession MUST NEVER call this method.
func (c *SessionCoordinator) LockSessionMutation(sessionID string) func() {
	g := c.mutationGuardFor(sessionID)
	g.sem <- struct{}{}
	var once sync.Once
	return func() {
		once.Do(func() {
			<-g.sem
			c.releaseMutationGuard(sessionID, g)
		})
	}
}

// LockSessionMutationContext acquires the per-session mutation lock while honoring ctx
// cancellation so waiting turn dispatches abort immediately when StopSession cancels turnCtx.
func (c *SessionCoordinator) LockSessionMutationContext(ctx context.Context, sessionID string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g := c.mutationGuardFor(sessionID)
	select {
	case g.sem <- struct{}{}:
	case <-ctx.Done():
		c.releaseMutationGuard(sessionID, g)
		return nil, ctx.Err()
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			<-g.sem
			c.releaseMutationGuard(sessionID, g)
		})
	}, nil
}

// MutationGuardCount reports how many per-session mutation guards are currently live.
func (c *SessionCoordinator) MutationGuardCount() int {
	c.mutMu.Lock()
	defer c.mutMu.Unlock()
	return len(c.mutGuards)
}

// TurnGen returns the current monotonic Level-2 generation counter for sessionID.
func (c *SessionCoordinator) TurnGen(sessionID string) uint64 {
	c.dispatchMu.Lock()
	gen := c.turnGen[sessionID]
	c.dispatchMu.Unlock()
	return gen
}

// BumpTurnGen increments and returns the Level-2 generation counter for sessionID.
// It never waits on Level-1 or Level-3 locks so StopSession stays on the fast path.
func (c *SessionCoordinator) BumpTurnGen(sessionID string) uint64 {
	c.dispatchMu.Lock()
	if c.turnGen == nil {
		c.turnGen = make(map[string]uint64)
	}
	c.turnGen[sessionID]++
	gen := c.turnGen[sessionID]
	c.dispatchMu.Unlock()
	return gen
}

// BeginStopping marks sessionID as having an in-flight stop and bumps its Level-2 TurnGen
// so concurrent dispatch bookkeeping backs off and in-flight post-commit resets observe
// the stop generation without StopSession ever waiting on LockSessionMutation.
func (c *SessionCoordinator) BeginStopping(sessionID string) {
	c.dispatchMu.Lock()
	if c.stoppingSessions == nil {
		c.stoppingSessions = make(map[string]int)
	}
	if c.turnGen == nil {
		c.turnGen = make(map[string]uint64)
	}
	c.stoppingSessions[sessionID]++
	c.turnGen[sessionID]++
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

// CancelActiveDispatchForStop marks the in-flight dispatch as stopped by the caller,
// bumps the session's Level-2 TurnGen, and cancels its turn context without waiting for
// the turn goroutine or any session mutation lock to unwind.
func (c *SessionCoordinator) CancelActiveDispatchForStop(sessionID string) *activeDispatch {
	c.dispatchMu.Lock()
	if c.turnGen == nil {
		c.turnGen = make(map[string]uint64)
	}
	c.turnGen[sessionID]++
	d := c.activeDispatches[sessionID]
	c.dispatchMu.Unlock()
	if d == nil {
		return nil
	}
	d.stoppedByCaller.Store(true)
	d.cancel()
	return d
}

// RegisterAutoCompact installs a per-session cancellable child context for background
// auto-compaction, cancelling any prior background auto-compaction for sessionID. The
// returned cleanup function cancels ctx and removes the map entry only when gen still
// matches the active registration.
func (c *SessionCoordinator) RegisterAutoCompact(sessionID string, parent context.Context) (context.Context, uint64, func()) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	c.dispatchMu.Lock()
	if c.autoCompactCancels == nil {
		c.autoCompactCancels = make(map[string]context.CancelFunc)
	}
	if c.autoCompactGen == nil {
		c.autoCompactGen = make(map[string]uint64)
	}
	prev := c.autoCompactCancels[sessionID]
	c.autoCompactGen[sessionID]++
	gen := c.autoCompactGen[sessionID]
	c.autoCompactCancels[sessionID] = cancel
	c.dispatchMu.Unlock()
	if prev != nil {
		prev()
	}
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			cancel()
			c.dispatchMu.Lock()
			if c.autoCompactGen[sessionID] == gen {
				delete(c.autoCompactCancels, sessionID)
			}
			c.dispatchMu.Unlock()
		})
	}
	return ctx, gen, cleanup
}

// CancelAutoCompact bumps sessionID's auto-compaction generation and cancels any active
// background auto-compaction without blocking.
func (c *SessionCoordinator) CancelAutoCompact(sessionID string) {
	c.dispatchMu.Lock()
	if c.autoCompactGen == nil {
		c.autoCompactGen = make(map[string]uint64)
	}
	c.autoCompactGen[sessionID]++
	prev := c.autoCompactCancels[sessionID]
	delete(c.autoCompactCancels, sessionID)
	c.dispatchMu.Unlock()
	if prev != nil {
		prev()
	}
}

// AutoCompactGen returns the current monotonic background auto-compaction generation for sessionID.
func (c *SessionCoordinator) AutoCompactGen(sessionID string) uint64 {
	c.dispatchMu.Lock()
	gen := c.autoCompactGen[sessionID]
	c.dispatchMu.Unlock()
	return gen
}

// DeleteSessionState cancels any active background auto-compaction for sessionID and
// deletes its per-session coordinator map entries so deleted sessions cannot leak state.
func (c *SessionCoordinator) DeleteSessionState(sessionID string) {
	c.dispatchMu.Lock()
	prev := c.autoCompactCancels[sessionID]
	delete(c.autoCompactCancels, sessionID)
	delete(c.autoCompactGen, sessionID)
	delete(c.turnGen, sessionID)
	c.dispatchMu.Unlock()
	if prev != nil {
		prev()
	}
}

// registerAutoCompactIfUnchanged installs a background auto-compaction context only if
// sessionID's autoCompactGen still equals expectedGen, closing the race where a new turn
// or StopSession called CancelAutoCompact right after running -> idle committed.
func (c *SessionCoordinator) registerAutoCompactIfUnchanged(sessionID string, parent context.Context, expectedGen uint64) (context.Context, uint64, func(), bool) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	c.dispatchMu.Lock()
	if c.autoCompactCancels == nil {
		c.autoCompactCancels = make(map[string]context.CancelFunc)
	}
	if c.autoCompactGen == nil {
		c.autoCompactGen = make(map[string]uint64)
	}
	if c.autoCompactGen[sessionID] != expectedGen {
		c.dispatchMu.Unlock()
		cancel()
		return nil, 0, nil, false
	}
	prev := c.autoCompactCancels[sessionID]
	c.autoCompactGen[sessionID]++
	gen := c.autoCompactGen[sessionID]
	c.autoCompactCancels[sessionID] = cancel
	c.dispatchMu.Unlock()
	if prev != nil {
		prev()
	}
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			cancel()
			c.dispatchMu.Lock()
			if c.autoCompactGen[sessionID] == gen {
				delete(c.autoCompactCancels, sessionID)
			}
			c.dispatchMu.Unlock()
		})
	}
	return ctx, gen, cleanup, true
}
