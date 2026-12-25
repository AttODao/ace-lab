package acp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/oklog/ulid/v2"
)

// LeaderLock holds the exclusive non-blocking flock on <runtimeDir>/leader.lock.
type LeaderLock struct {
	file *os.File
	path string
}

// AcquireLeaderLock acquires LOCK_EX|LOCK_NB on <runtimeDir>/leader.lock.
func AcquireLeaderLock(runtimeDir string) (*LeaderLock, error) {
	if strings.TrimSpace(runtimeDir) == "" {
		return nil, errors.New("acp: runtimeDir required for leader.lock")
	}
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		return nil, fmt.Errorf("acp: mkdir runtime dir: %w", err)
	}
	lockPath := filepath.Join(runtimeDir, "leader.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("acp: open leader.lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		cerr := f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errors.Join(fmt.Errorf("%w: %s", ErrLeaderLockHeld, lockPath), cerr)
		}
		return nil, errors.Join(fmt.Errorf("acp: flock leader.lock: %w", err), cerr)
	}
	return &LeaderLock{file: f, path: lockPath}, nil
}

// Release unlocks and closes the leader lockfile (leaving the file on disk to avoid inode races).
func (l *LeaderLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	uerr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	cerr := l.file.Close()
	l.file = nil
	return errors.Join(uerr, cerr)
}

// SessionConfig defines the static and runtime parameters for an ACP-managed session.
type SessionConfig struct {
	SessionID       string
	EngineID        string
	EngineSpec      config.EngineSpec
	ModelID         string
	RoleID          config.RoleID
	Profile         config.ModelBehaviorProfile
	WorktreePath    string
	StaticPrefix    string
	ExtraMCPServers []MCPServerSpec
	ACECommand      string // binary used for built-in "ace" MCP server (default "ace-lab")
	HookBinary      string // binary used for .agents/hooks.json (default ACECommand)
	HookArgsPrefix  []string
	IPCSock         string
	IPCToken        string
	RuntimeDir      string
	SteerDir        string
	Mode            string // "act" | "ask_plan"
	UnattendedMode  bool
	PolicyContext   policy.SessionContext
	KnowledgeRules  []knowledge.RuleDoc
	ExtraEnv        []EnvPair
	Callbacks       WorkerCallbacks
}

// TurnRequest defines one turn submitted to WorkerManager.RunTurn.
type TurnRequest struct {
	SessionID    string
	TurnSeq      int
	UserPrompt   string
	Images       []PromptContentBlock
	StateDeltas  []string
	TouchedPaths []string
	ReanchorVars map[string]string
	History      []TurnRecord
}

// TurnResult captures the outcome of a completed turn.
type TurnResult struct {
	SessionID           string
	ACPSessionID        string
	FrozenPrefixSHA256  string
	AssistantText       string
	ToolCalls           int
	StopReason          string
	Retries             int
	AutonomousDecisions []AutonomousDecision
	DecisionErrors      []string
	PromptSent          string
	StateDeltaAppended  bool
	ReplanTriggered     bool
	ReplanFingerprint   string
}

// DeliveryResult reports whether a mid-turn Steer was written to .queue or fell back to prompt_queue.
type DeliveryResult struct {
	Mode    string // "steer" | "queue"
	QueueID string
}

type managedSession struct {
	mu                 sync.Mutex
	cfg                SessionConfig
	worker             *Worker
	acpSessionID       string
	frozenPrefixSHA256 string
	lastMode           string
	lastUnattended     bool
	running            bool
	turnCancel         context.CancelFunc
	turnDone           chan struct{}
	knowledgeTracker   *knowledge.SessionKnowledgeTracker
	replanTracker      *ReplanTracker
	pendingDeltas      []string
	history            []TurnRecord
}

type detachedSession struct {
	runtimeDir   string
	steerDir     string
	sessionID    string
	acpSessionID string
}

type workerSlot struct {
	w          *Worker
	lastUsed   time.Time
	anyRunning bool
	excluded   bool
	pinned     bool
	sessions   []*managedSession
}

// ManagerOption configures WorkerManager.
type ManagerOption func(*WorkerManager)

// WithStore attaches the SQLite store for events, session state, checkpoints, and prompt_queue fallback.
func WithStore(store *db.Store) ManagerOption {
	return func(m *WorkerManager) { m.store = store }
}

// WithBlobStore attaches the CAS blob store for Stage 1 pruned tool output spilling.
func WithBlobStore(bs *blobs.Store) ManagerOption {
	return func(m *WorkerManager) { m.blobs = bs }
}

// WithEventBus attaches the notify.EventBus for real-time event broadcasting.
func WithEventBus(bus *notify.EventBus) ManagerOption {
	return func(m *WorkerManager) { m.bus = bus }
}

// WithQuotaGuard attaches a QuotaGuard checked before every turn start.
func WithQuotaGuard(qg quota.Guard) ManagerOption {
	return func(m *WorkerManager) { m.quota = qg }
}

// WithMiddlewareChain attaches a MiddlewareChain invoked strictly per profile.WorkflowPolicy.Middleware.
func WithMiddlewareChain(chain *MiddlewareChain) ManagerOption {
	return func(m *WorkerManager) { m.middleware = chain }
}

// WithClock configures an injectable Clock for watchdog, LRU, and idle TTL reaping.
func WithClock(clock config.Clock) ManagerOption {
	return func(m *WorkerManager) {
		if clock != nil {
			m.clock = clock
		}
	}
}

// WithOnReapHook registers a callback invoked after each StartIdleReaper sweep.
func WithOnReapHook(fn func(reaped int)) ManagerOption {
	return func(m *WorkerManager) {
		m.onReap = fn
	}
}

// WithOnReaperArmedHook registers a callback invoked after StartIdleReaper registers its ticker.
func WithOnReaperArmedHook(fn func()) ManagerOption {
	return func(m *WorkerManager) {
		m.onReaperArmed = fn
	}
}

// WithManagerLimits overrides MaxWarmWorkers, IdleTTL, ActivityTimeout, and teardown graces.
func WithManagerLimits(maxWarm int, idleTTL, activityTimeout, cancelGrace, sigtermGrace time.Duration) ManagerOption {
	return func(m *WorkerManager) {
		if maxWarm > 0 {
			m.maxWarm = maxWarm
		}
		if idleTTL > 0 {
			m.idleTTL = idleTTL
		}
		if activityTimeout > 0 {
			m.activityTimeout = activityTimeout
		}
		if cancelGrace > 0 {
			m.cancelGrace = cancelGrace
		}
		if sigtermGrace > 0 {
			m.sigtermGrace = sigtermGrace
		}
	}
}

// WorkerManager owns warm ACP workers, enforces LRU eviction and idle_ttl reaping,
// isolates quota checks, handles mid-turn steer vs queue fallback, and runs 1-retry recovery.
type WorkerManager struct {
	store           *db.Store
	blobs           *blobs.Store
	bus             *notify.EventBus
	quota           quota.Guard
	middleware      *MiddlewareChain
	clock           config.Clock
	maxWarm         int
	idleTTL         time.Duration
	activityTimeout time.Duration
	cancelGrace     time.Duration
	sigtermGrace    time.Duration
	onReap          func(reaped int)
	onReaperArmed   func()

	mu           sync.Mutex
	shuttingDown bool
	sessions     map[string]*managedSession
	workerPins   map[*Worker]int
	forkCount    atomic.Int64
	newCount     atomic.Int64
}

// NewWorkerManager constructs a WorkerManager.
func NewWorkerManager(opts ...ManagerOption) *WorkerManager {
	m := &WorkerManager{
		clock:           config.RealClock{},
		maxWarm:         3,
		idleTTL:         600 * time.Second,
		activityTimeout: DefaultActivityTimeout,
		cancelGrace:     DefaultCancelGrace,
		sigtermGrace:    DefaultSIGTERMGrace,
		sessions:        make(map[string]*managedSession),
		workerPins:      make(map[*Worker]int),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

// ForkCount returns the total number of session/fork calls executed.
func (m *WorkerManager) ForkCount() int64 { return m.forkCount.Load() }

// SessionNewCount returns the total number of session/new calls executed.
func (m *WorkerManager) SessionNewCount() int64 { return m.newCount.Load() }

// RegisterSession registers or updates static configuration for a managed session.
func (m *WorkerManager) RegisterSession(cfg SessionConfig) error {
	if strings.TrimSpace(cfg.SessionID) == "" {
		return errors.New("acp: sessionID is required")
	}
	cfg = normalizeSessionConfig(cfg)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.registerSessionLocked(cfg)
	return nil
}

func normalizeSessionConfig(cfg SessionConfig) SessionConfig {
	if cfg.Mode == "" {
		cfg.Mode = "act"
	}
	if cfg.SteerDir == "" && cfg.RuntimeDir != "" {
		cfg.SteerDir = filepath.Join(cfg.RuntimeDir, "steer")
	}
	if cfg.ACECommand == "" {
		cfg.ACECommand = "ace-lab"
	}
	if cfg.HookBinary == "" {
		cfg.HookBinary = cfg.ACECommand
	}
	return cfg
}

func (m *WorkerManager) registerSessionLocked(cfg SessionConfig) *managedSession {
	if existing, ok := m.sessions[cfg.SessionID]; ok {
		existing.mu.Lock()
		existing.cfg = cfg
		existing.mu.Unlock()
		return existing
	}
	ms := &managedSession{
		cfg:              cfg,
		lastMode:         cfg.Mode,
		lastUnattended:   cfg.UnattendedMode,
		knowledgeTracker: knowledge.NewSessionKnowledgeTracker(cfg.KnowledgeRules, cfg.Profile.ContextPolicy.MaxActiveSkills),
		replanTracker:    NewReplanTracker(cfg.Profile.WorkflowPolicy.MaxSameErrorBeforeReplan),
	}
	m.sessions[cfg.SessionID] = ms
	return ms
}

// PreToolUsePolicyLookup returns the effective PreToolUsePolicy for sessionID,
// combining EngineSpec.NativeShellDenyFatal || Profile.ToolPreset.NativeShellDenyFatal.
func (m *WorkerManager) PreToolUsePolicyLookup(sessionID string) (PreToolUsePolicy, bool) {
	ms, err := m.getSession(sessionID)
	if err != nil {
		return PreToolUsePolicy{}, false
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return PreToolUsePolicy{
		Session:              ms.cfg.PolicyContext,
		NativeShellDenyFatal: ms.cfg.EngineSpec.NativeShellDenyFatal || ms.cfg.Profile.ToolPreset.NativeShellDenyFatal,
		DisableNativeTools:   ms.cfg.Profile.EnginePassthrough.DisableNativeTools,
	}, true
}

// PreToolUseSessionLookup returns (PolicyContext, nativeShellDenyFatal, ok) for sessionID.
func (m *WorkerManager) PreToolUseSessionLookup(sessionID string) (policy.SessionContext, bool, bool) {
	pol, ok := m.PreToolUsePolicyLookup(sessionID)
	if !ok {
		return policy.SessionContext{}, false, false
	}
	return pol.Session, pol.NativeShellDenyFatal, true
}

// SetSessionMode switches act <-> ask_plan without rebuilding the frozen session prefix.
// The mode change is appended as a <system-state-delta> on the next turn.
func (m *WorkerManager) SetSessionMode(sessionID, mode string) error {
	ms, err := m.getSession(sessionID)
	if err != nil {
		return err
	}
	if mode != "act" && mode != "ask_plan" {
		return fmt.Errorf("acp: invalid mode %q", mode)
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.cfg.Mode != mode {
		ms.cfg.Mode = mode
		ms.cfg.PolicyContext.Mode = mode
		ms.pendingDeltas = append(ms.pendingDeltas, fmt.Sprintf("Mode switched to %s.", mode))
		ms.lastMode = mode
	}
	return nil
}

// UnlockSession clears 3-Strike lock counters and replan state on sessionID's managed
// context, resets its ReplanTracker, and queues the unlock <system-state-delta> for the next turn.
func (m *WorkerManager) UnlockSession(sessionID, stateDelta string) error {
	ms, err := m.getSession(sessionID)
	if err != nil {
		return err
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	ms.cfg.PolicyContext.ConsecutiveGateFailures = 0
	ms.cfg.PolicyContext.ReplanRequired = false
	if ms.replanTracker != nil {
		ms.replanTracker.Reset()
	}
	if strings.TrimSpace(stateDelta) != "" {
		ms.pendingDeltas = append(ms.pendingDeltas, stateDelta)
	}
	return nil
}

// UpdateSessionPolicyContext mutates sessionID's PolicyContext under lock.
func (m *WorkerManager) UpdateSessionPolicyContext(sessionID string, fn func(*policy.SessionContext)) bool {
	ms, err := m.getSession(sessionID)
	if err != nil {
		return false
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if fn != nil {
		fn(&ms.cfg.PolicyContext)
	}
	return true
}

// ResetSessionForReplay detaches any live worker for sessionID, replaces its replay history,
// and queues optional state delta text for the next fresh session/new turn.
func (m *WorkerManager) ResetSessionForReplay(ctx context.Context, sessionID string, history []TurnRecord, stateDelta string) error {
	if err := m.StopSession(ctx, sessionID); err != nil && !errors.Is(err, ErrSessionNotFound) {
		return err
	}
	ms, err := m.getSession(sessionID)
	if err != nil {
		return err
	}
	ms.mu.Lock()
	ms.history = append([]TurnRecord(nil), history...)
	if strings.TrimSpace(stateDelta) != "" {
		ms.pendingDeltas = append(ms.pendingDeltas, stateDelta)
	}
	ms.acpSessionID = ""
	ms.frozenPrefixSHA256 = ""
	ms.mu.Unlock()
	return nil
}

// SetUnattendedMode toggles unattended mode without rebuilding the frozen session prefix.
func (m *WorkerManager) SetUnattendedMode(sessionID string, enabled bool) error {
	ms, err := m.getSession(sessionID)
	if err != nil {
		return err
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.cfg.UnattendedMode != enabled {
		ms.cfg.UnattendedMode = enabled
		ms.lastUnattended = enabled
		if enabled {
			ms.pendingDeltas = append(ms.pendingDeltas, "Unattended mode enabled.")
		} else {
			ms.pendingDeltas = append(ms.pendingDeltas, "Unattended mode disabled.")
		}
	}
	return nil
}

// ActiveWarmWorkers returns the number of unique currently live warm ACP subprocess workers.
func (m *WorkerManager) ActiveWarmWorkers() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := make(map[*Worker]struct{}, len(m.sessions))
	for _, ms := range m.sessions {
		ms.mu.Lock()
		if ms.worker != nil {
			seen[ms.worker] = struct{}{}
		}
		ms.mu.Unlock()
	}
	return len(seen)
}

// workerRefsLocked counts managed sessions referencing w plus active fork pins. Caller must hold m.mu.
func (m *WorkerManager) workerRefsLocked(w *Worker) (refs int, anyRunning bool) {
	refs = m.workerPins[w]
	for _, ms := range m.sessions {
		ms.mu.Lock()
		if ms.worker == w {
			refs++
			if ms.running {
				anyRunning = true
			}
		}
		ms.mu.Unlock()
	}
	return refs, anyRunning
}

// collectWorkerSlotsLocked groups live workers with their attached sessions. Caller must hold m.mu.
func (m *WorkerManager) collectWorkerSlotsLocked(excludeID string) map[*Worker]*workerSlot {
	slots := make(map[*Worker]*workerSlot)
	for id, ms := range m.sessions {
		ms.mu.Lock()
		w := ms.worker
		running := ms.running
		ms.mu.Unlock()
		if w == nil {
			continue
		}
		slot, ok := slots[w]
		if !ok {
			slot = &workerSlot{
				w:        w,
				lastUsed: w.LastUsed(),
				pinned:   m.workerPins[w] > 0,
			}
			slots[w] = slot
		}
		if running {
			slot.anyRunning = true
		}
		if id == excludeID {
			slot.excluded = true
		}
		slot.sessions = append(slot.sessions, ms)
	}
	return slots
}

func (m *WorkerManager) cleanupDetached(ctx context.Context, detached []detachedSession) {
	for _, d := range detached {
		if cerr := CleanupSessionRuntimeDir(ctx, d.runtimeDir, d.steerDir, d.sessionID, d.acpSessionID); cerr != nil {
			if m.bus != nil {
				m.bus.Publish(notify.Event{
					SessionID: d.sessionID,
					Kind:      "warning",
					Summary:   cerr.Error(),
					CreatedAt: m.clock.Now().Unix(),
				})
			}
		}
	}
}

// TouchSession updates the LRU timestamp for sessionID's warm worker.
func (m *WorkerManager) TouchSession(sessionID string) {
	m.mu.Lock()
	ms := m.sessions[sessionID]
	m.mu.Unlock()
	if ms == nil {
		return
	}
	ms.mu.Lock()
	if ms.worker != nil {
		ms.worker.Touch()
	}
	ms.mu.Unlock()
}

// WorkerPID returns the live worker PID (0 if no worker is running for sessionID).
func (m *WorkerManager) WorkerPID(sessionID string) int {
	m.mu.Lock()
	ms := m.sessions[sessionID]
	m.mu.Unlock()
	if ms == nil {
		return 0
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.worker == nil {
		return 0
	}
	return ms.worker.PID()
}

func (m *WorkerManager) getSession(sessionID string) (*managedSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ms, ok := m.sessions[sessionID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	return ms, nil
}

func (m *WorkerManager) buildCanonicalMCPServers(cfg SessionConfig) []MCPServerSpec {
	servers := make([]MCPServerSpec, 0, 1+len(cfg.ExtraMCPServers))
	servers = append(servers, BuildBuiltinMCPServer(cfg.ACECommand, cfg.SessionID, cfg.IPCSock, cfg.IPCToken, cfg.SteerDir))
	servers = append(servers, cfg.ExtraMCPServers...)
	return CanonicalizeMCPServers(servers)
}

func (m *WorkerManager) toolNamesForProfile(prof config.ModelBehaviorProfile) []string {
	defs := mcp.ListTools(prof)
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.Name
	}
	return names
}

func (m *WorkerManager) evictLRUIfNeeded(excludeID string) {
	var toKill []*Worker
	var detached []detachedSession
	m.mu.Lock()
	slots := m.collectWorkerSlotsLocked(excludeID)
	for len(slots) >= m.maxWarm {
		var oldest *workerSlot
		for _, slot := range slots {
			if slot.excluded || slot.anyRunning || slot.pinned {
				continue
			}
			if oldest == nil || slot.lastUsed.Before(oldest.lastUsed) {
				oldest = slot
			}
		}
		if oldest == nil {
			break
		}
		delete(slots, oldest.w)
		for _, ms := range oldest.sessions {
			ms.mu.Lock()
			if ms.worker == oldest.w && !ms.running {
				detached = append(detached, detachedSession{
					runtimeDir:   ms.cfg.RuntimeDir,
					steerDir:     ms.cfg.SteerDir,
					sessionID:    ms.cfg.SessionID,
					acpSessionID: ms.acpSessionID,
				})
				ms.worker = nil
			}
			ms.mu.Unlock()
		}
		toKill = append(toKill, oldest.w)
	}
	m.mu.Unlock()

	for _, w := range toKill {
		w.KillWorkerGroup()
	}
	m.cleanupDetached(context.Background(), detached)
}

// ReapIdle kills all idle unpinned warm workers whose LastUsed age is >= idleTTL according to m.clock.
func (m *WorkerManager) ReapIdle() int {
	now := m.clock.Now()
	var toKill []*Worker
	var detached []detachedSession
	m.mu.Lock()
	slots := m.collectWorkerSlotsLocked("")
	for _, slot := range slots {
		if slot.anyRunning || slot.pinned || now.Sub(slot.lastUsed) < m.idleTTL {
			continue
		}
		for _, ms := range slot.sessions {
			ms.mu.Lock()
			if ms.worker == slot.w && !ms.running {
				detached = append(detached, detachedSession{
					runtimeDir:   ms.cfg.RuntimeDir,
					steerDir:     ms.cfg.SteerDir,
					sessionID:    ms.cfg.SessionID,
					acpSessionID: ms.acpSessionID,
				})
				ms.worker = nil
			}
			ms.mu.Unlock()
		}
		toKill = append(toKill, slot.w)
	}
	m.mu.Unlock()

	for _, w := range toKill {
		w.KillWorkerGroup()
	}
	m.cleanupDetached(context.Background(), detached)
	return len(toKill)
}

// StartIdleReaper periodically calls ReapIdle using m.clock.NewTicker(interval) until ctx is canceled.
func (m *WorkerManager) StartIdleReaper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := m.clock.NewTicker(interval)
	defer ticker.Stop()
	if m.onReaperArmed != nil {
		m.onReaperArmed()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C():
			reaped := m.ReapIdle()
			if m.onReap != nil {
				m.onReap(reaped)
			}
		}
	}
}

func (m *WorkerManager) ensureWorker(ctx context.Context, ms *managedSession, forceNew bool) (*Worker, string, string, error) {
	ms.mu.Lock()
	cfg := ms.cfg
	existing := ms.worker
	existingSID := ms.acpSessionID
	existingHash := ms.frozenPrefixSHA256
	ms.mu.Unlock()

	if existing != nil && !forceNew {
		existing.Touch()
		return existing, existingSID, existingHash, nil
	}
	if existing != nil && forceNew {
		shouldKill := false
		m.mu.Lock()
		ms.mu.Lock()
		if ms.worker == existing {
			ms.worker = nil
			ms.acpSessionID = ""
		}
		ms.mu.Unlock()
		refs, anyRunning := m.workerRefsLocked(existing)
		shouldKill = refs == 0 && !anyRunning
		m.mu.Unlock()

		if shouldKill {
			existing.KillWorkerGroup()
		} else if serr := existing.SendCancelNotification(existingSID); serr != nil && !errors.Is(serr, ErrWorkerClosed) {
			if m.bus != nil {
				m.bus.Publish(notify.Event{
					SessionID: cfg.SessionID,
					Kind:      "warning",
					Summary:   serr.Error(),
					CreatedAt: m.clock.Now().Unix(),
				})
			}
		}
		if cerr := CleanupSessionRuntimeDir(ctx, cfg.RuntimeDir, cfg.SteerDir, cfg.SessionID, existingSID); cerr != nil {
			return nil, "", "", cerr
		}
	}

	m.evictLRUIfNeeded(cfg.SessionID)

	servers := m.buildCanonicalMCPServers(cfg)
	toolNames := m.toolNamesForProfile(cfg.Profile)
	prefixSHA, err := ComputeFrozenPrefixSHA256(cfg.StaticPrefix, servers, toolNames)
	if err != nil {
		return nil, "", "", err
	}

	args := append([]string(nil), cfg.EngineSpec.Args...)
	addDir, herr := WriteAddDirHooks(cfg.RuntimeDir, cfg.SessionID, cfg.HookBinary, cfg.HookArgsPrefix, cfg.EngineSpec)
	if herr != nil {
		cerr := CleanupSessionRuntimeDir(ctx, cfg.RuntimeDir, cfg.SteerDir, cfg.SessionID, "")
		return nil, "", "", errors.Join(herr, cerr)
	}
	if addDir != "" {
		args = append(args, "--add-dir", addDir)
	}

	pt, perr := RenderPassthrough(cfg.EngineSpec, cfg.Profile, cfg.RuntimeDir, cfg.SessionID)
	if perr != nil {
		cerr := CleanupSessionRuntimeDir(ctx, cfg.RuntimeDir, cfg.SteerDir, cfg.SessionID, "")
		return nil, "", "", errors.Join(perr, cerr)
	}

	env := make([]EnvPair, 0, len(cfg.EngineSpec.Env)+len(pt.Env)+len(cfg.ExtraEnv)+4)
	for k, v := range cfg.EngineSpec.Env {
		env = append(env, EnvPair{Name: k, Value: v})
	}
	env = append(env, WorkerIPCEnv(cfg.IPCSock, cfg.IPCToken, cfg.SessionID, cfg.SteerDir)...)
	env = append(env, pt.Env...)
	env = append(env, cfg.ExtraEnv...)

	cb := cfg.Callbacks
	cb.Unattended = cfg.UnattendedMode
	origUpdate := cb.OnUpdate
	cb.OnUpdate = func(ev UpdateEvent) {
		if origUpdate != nil {
			origUpdate(ev)
		}
		if m.bus != nil && ev.Kind == "fake_ready" {
			m.bus.Publish(notify.Event{
				SessionID: cfg.SessionID,
				Kind:      "fake_ready",
				Summary:   ev.Ready,
				CreatedAt: m.clock.Now().Unix(),
			})
		}
		if m.bus != nil && ev.Text != "" {
			m.bus.Publish(notify.Event{
				SessionID: cfg.SessionID,
				Kind:      "delta",
				Summary:   ev.Text,
				CreatedAt: m.clock.Now().Unix(),
			})
		}
	}

	w, serr := SpawnWorker(WorkerConfig{
		Command:         cfg.EngineSpec.Command,
		Args:            args,
		Cwd:             cfg.WorktreePath,
		Env:             env,
		Clock:           m.clock,
		CancelGrace:     m.cancelGrace,
		SIGTERMGrace:    m.sigtermGrace,
		ActivityTimeout: m.activityTimeout,
		Callbacks:       cb,
	})
	if serr != nil {
		cerr := CleanupSessionRuntimeDir(ctx, cfg.RuntimeDir, cfg.SteerDir, cfg.SessionID, "")
		return nil, "", "", errors.Join(serr, cerr)
	}

	caps, ierr := w.Initialize(ctx)
	if ierr != nil {
		w.KillWorkerGroup()
		cerr := CleanupSessionRuntimeDir(ctx, cfg.RuntimeDir, cfg.SteerDir, cfg.SessionID, "")
		return nil, "", "", errors.Join(ierr, cerr)
	}

	includeAppend := cfg.EngineSpec.SupportsSystemPromptAppend || caps.SystemPromptAppend
	var acpSID string
	var nerr error
	if !forceNew && existingSID != "" && cfg.EngineSpec.SupportsSessionLoad {
		acpSID, nerr = w.SessionLoad(ctx, existingSID, cfg.WorktreePath, servers, cfg.StaticPrefix, includeAppend)
	} else {
		acpSID, nerr = w.SessionNew(ctx, cfg.WorktreePath, servers, cfg.StaticPrefix, includeAppend)
		if nerr == nil {
			m.newCount.Add(1)
		}
	}
	if nerr != nil {
		w.KillWorkerGroup()
		cerr := CleanupSessionRuntimeDir(ctx, cfg.RuntimeDir, cfg.SteerDir, cfg.SessionID, existingSID)
		return nil, "", "", errors.Join(nerr, cerr)
	}

	m.mu.Lock()
	if ctx.Err() != nil || m.shuttingDown {
		m.mu.Unlock()
		w.KillWorkerGroup()
		cerr := CleanupSessionRuntimeDir(ctx, cfg.RuntimeDir, cfg.SteerDir, cfg.SessionID, acpSID)
		if ctx.Err() != nil {
			return nil, "", "", errors.Join(ctx.Err(), cerr)
		}
		return nil, "", "", errors.Join(ErrWorkerClosed, cerr)
	}
	ms.mu.Lock()
	ms.worker = w
	ms.acpSessionID = acpSID
	ms.frozenPrefixSHA256 = prefixSHA
	ms.mu.Unlock()
	m.mu.Unlock()

	if m.store != nil {
		if _, err := m.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET acp_session_ref = ?, frozen_prefix_sha256 = ?, updated_at = ? WHERE id = ?;`,
			acpSID, prefixSHA, m.clock.Now().Unix(), cfg.SessionID,
		); err != nil {
			m.mu.Lock()
			ms.mu.Lock()
			if ms.worker == w {
				ms.worker = nil
				ms.acpSessionID = ""
				ms.frozenPrefixSHA256 = ""
			}
			ms.mu.Unlock()
			m.mu.Unlock()
			w.KillWorkerGroup()
			cerr := CleanupSessionRuntimeDir(ctx, cfg.RuntimeDir, cfg.SteerDir, cfg.SessionID, acpSID)
			return nil, "", "", errors.Join(fmt.Errorf("acp: persist session acp ref: %w", err), cerr)
		}
	}
	return w, acpSID, prefixSHA, nil
}

// SpawnReadOnlySubtask forks a warm parent session via session/fork when supported and allowed
// by ContextPolicy.SubtaskPrefixSharing (sharing and refcounting the warm parent Worker),
// and forces edit_strategy.mode = "read_only" in the Policy Broker.
func (m *WorkerManager) SpawnReadOnlySubtask(ctx context.Context, parentSessionID, childSessionID string) (acpSID string, err error) {
	m.mu.Lock()
	if m.shuttingDown {
		m.mu.Unlock()
		return "", ErrWorkerClosed
	}
	parent, ok := m.sessions[parentSessionID]
	if !ok {
		m.mu.Unlock()
		return "", fmt.Errorf("%w: %s", ErrSessionNotFound, parentSessionID)
	}
	parent.mu.Lock()
	pcfg := parent.cfg
	parentACPSID := parent.acpSessionID
	parentFrozen := parent.frozenPrefixSHA256
	pw := parent.worker
	parent.mu.Unlock()

	if !pcfg.EngineSpec.SupportsSessionFork || !pcfg.Profile.ContextPolicy.SubtaskPrefixSharing || pw == nil || parentACPSID == "" {
		m.mu.Unlock()
		return "", ErrForkUnsupported
	}
	// Pin pw so concurrent LRU eviction / idle reaping cannot kill it mid-fork.
	m.workerPins[pw]++
	m.mu.Unlock()

	defer func() {
		var kill bool
		m.mu.Lock()
		if n := m.workerPins[pw] - 1; n <= 0 {
			delete(m.workerPins, pw)
		} else {
			m.workerPins[pw] = n
		}
		refs, anyRunning := m.workerRefsLocked(pw)
		if refs == 0 && !anyRunning {
			kill = true
		}
		m.mu.Unlock()
		if kill {
			pw.KillWorkerGroup()
		}
	}()

	childCfg := pcfg
	childCfg.SessionID = childSessionID
	childCfg.Profile.EditStrategy.Mode = "read_only"
	childCfg.Profile.EditStrategy.MaxSingleEditLines = 0
	childCfg.PolicyContext.SessionID = childSessionID
	childCfg.PolicyContext.EditStrategyMode = "read_only"
	childCfg = normalizeSessionConfig(childCfg)

	servers := m.buildCanonicalMCPServers(childCfg)
	forkedSID, ferr := pw.SessionFork(ctx, parentACPSID, childCfg.WorktreePath, servers)
	if ferr != nil {
		return "", ferr
	}
	m.forkCount.Add(1)

	m.mu.Lock()
	parent.mu.Lock()
	parentStillBound := parent.worker == pw
	parent.mu.Unlock()
	if m.shuttingDown || ctx.Err() != nil || !parentStillBound {
		m.mu.Unlock()
		if serr := pw.SendCancelNotification(forkedSID); serr != nil && !errors.Is(serr, ErrWorkerClosed) {
			if ctx.Err() != nil {
				return "", errors.Join(ctx.Err(), serr)
			}
			return "", errors.Join(ErrWorkerClosed, serr)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", ErrWorkerClosed
	}
	childMS := m.registerSessionLocked(childCfg)
	childMS.mu.Lock()
	childMS.worker = pw
	childMS.acpSessionID = forkedSID
	childMS.frozenPrefixSHA256 = parentFrozen
	childMS.mu.Unlock()
	m.mu.Unlock()

	if m.store != nil {
		if _, uerr := m.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET acp_session_ref = ?, frozen_prefix_sha256 = ?, updated_at = ? WHERE id = ?;`,
			forkedSID, parentFrozen, m.clock.Now().Unix(), childSessionID,
		); uerr != nil {
			m.mu.Lock()
			childMS.mu.Lock()
			if childMS.worker == pw {
				childMS.worker = nil
				childMS.acpSessionID = ""
				childMS.frozenPrefixSHA256 = ""
			}
			childMS.mu.Unlock()
			m.mu.Unlock()
			if serr := pw.SendCancelNotification(forkedSID); serr != nil && !errors.Is(serr, ErrWorkerClosed) {
				return "", errors.Join(fmt.Errorf("acp: persist forked session acp ref: %w", uerr), serr)
			}
			return "", fmt.Errorf("acp: persist forked session acp ref: %w", uerr)
		}
	}
	return forkedSID, nil
}

// SpawnReviewerSession ALWAYS starts a fresh clean-context session/new (never session/fork)
// enforcing read_only edit strategy.
func (m *WorkerManager) SpawnReviewerSession(ctx context.Context, cfg SessionConfig) (acpSID string, err error) {
	cfg.Profile.EditStrategy.Mode = "read_only"
	cfg.Profile.EditStrategy.MaxSingleEditLines = 0
	cfg.PolicyContext.EditStrategyMode = "read_only"
	cfg.PolicyContext.SessionID = cfg.SessionID
	if err := m.RegisterSession(cfg); err != nil {
		return "", err
	}
	ms, err := m.getSession(cfg.SessionID)
	if err != nil {
		return "", err
	}
	_, acpSID, _, err = m.ensureWorker(ctx, ms, true)
	return acpSID, err
}

// RunTurn checks QuotaGuard, runs Middleware PrePrompt, appends <system-state-delta> / <reanchor>,
// executes session/prompt with at most 1 retry on crash/empty-SUCCESS/inline-poison/-32603,
// parses <autonomous-decision> blocks, and runs Middleware PostResponse.
func (m *WorkerManager) RunTurn(ctx context.Context, req TurnRequest) (TurnResult, error) {
	ms, err := m.getSession(req.SessionID)
	if err != nil {
		return TurnResult{}, err
	}
	ms.mu.Lock()
	if ms.running {
		ms.mu.Unlock()
		return TurnResult{}, ErrAlreadyRunning
	}
	cfg := ms.cfg
	turnCtx, turnCancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	ms.running = true
	ms.turnCancel = turnCancel
	ms.turnDone = doneCh
	pendingDeltas := append([]string(nil), ms.pendingDeltas...)
	ms.pendingDeltas = nil
	ms.mu.Unlock()

	deltasDispatched := false
	defer func() {
		turnCancel()
		ms.mu.Lock()
		if !deltasDispatched && len(pendingDeltas) > 0 {
			ms.pendingDeltas = append(pendingDeltas, ms.pendingDeltas...)
		}
		ms.running = false
		ms.turnCancel = nil
		ms.turnDone = nil
		ms.mu.Unlock()
		close(doneCh)
	}()

	// QuotaGuard hard stop before spawning any worker subprocess.
	if m.quota != nil {
		if _, qerr := m.quota.CheckBeforeTurn(turnCtx, cfg.EngineID, cfg.ModelID); qerr != nil {
			return TurnResult{SessionID: req.SessionID}, qerr
		}
	}

	// Engine PreTurnCommand fail-closed hook before spawning or prompting the ACP worker.
	if len(cfg.EngineSpec.PreTurnCommand) > 0 {
		if perr := runEnginePreTurnCommand(turnCtx, cfg.EngineID, cfg.EngineSpec, cfg.WorktreePath); perr != nil {
			return TurnResult{SessionID: req.SessionID}, perr
		}
	}

	userText := req.UserPrompt
	if m.middleware != nil {
		var merr error
		userText, merr = m.middleware.RunPrePrompt(turnCtx, cfg.Profile.WorkflowPolicy.Middleware, MiddlewareContext{
			SessionID: cfg.SessionID,
			TurnSeq:   req.TurnSeq,
			RoleID:    string(cfg.RoleID),
			ModelID:   cfg.ModelID,
		}, userText)
		if merr != nil {
			return TurnResult{SessionID: req.SessionID}, merr
		}
	}

	// Collect append-only state deltas (mode switches, newly matched paths: rules, unattended mode).
	var deltaParts []string
	deltaParts = append(deltaParts, pendingDeltas...)
	deltaParts = append(deltaParts, req.StateDeltas...)

	if len(req.TouchedPaths) > 0 && ms.knowledgeTracker != nil {
		newRules, rerr := ms.knowledgeTracker.MatchNewRules(req.TouchedPaths)
		if rerr != nil {
			return TurnResult{SessionID: req.SessionID}, rerr
		}
		if ruleBlock := knowledge.FormatRuleStateDelta(newRules); ruleBlock != "" {
			deltaParts = append(deltaParts, ruleBlock)
		}
	}

	var sections []string
	stateDeltaAppended := false
	if len(deltaParts) > 0 {
		stateDeltaAppended = true
		var plain []string
		for _, dp := range deltaParts {
			if strings.HasPrefix(strings.TrimSpace(dp), "<system-state-delta") {
				sections = append(sections, strings.TrimSpace(dp))
			} else {
				plain = append(plain, dp)
			}
		}
		if blk := FormatSystemStateDelta(plain...); blk != "" {
			sections = append(sections, blk)
		}
	}
	if cfg.UnattendedMode {
		stateDeltaAppended = true
		sections = append(sections, UnattendedDeltaBlock())
	}
	if reanchor := FormatReanchor(cfg.Profile.PromptOverlay.DynamicTailReanchor, req.ReanchorVars); reanchor != "" {
		sections = append(sections, reanchor)
	}
	if stateDeltaAppended && m.store != nil {
		deltaSummary := strings.Join(deltaParts, "; ")
		if deltaSummary == "" {
			deltaSummary = "unattended mode active"
		}
		deltaSummary = procutil.TruncateUTF8Bytes(deltaSummary, db.MaxEventSummaryBytes)
		if _, err := m.store.InsertEvent(turnCtx, db.EventRecord{
			SessionID:   cfg.SessionID,
			TurnSeq:     req.TurnSeq,
			Layer:       1,
			Kind:        "state_delta",
			SummaryText: deltaSummary,
			CreatedAt:   m.clock.Now().Unix(),
		}); err != nil {
			return TurnResult{SessionID: req.SessionID}, fmt.Errorf("acp: record state_delta event: %w", err)
		}
	}

	buildPrompt := func(replayPrefix string) string {
		var parts []string
		if replayPrefix != "" {
			parts = append(parts, replayPrefix)
		}
		parts = append(parts, sections...)
		parts = append(parts, userText)
		return strings.Join(parts, "\n\n")
	}

	var lastErr error
	var replayPrefix string
	retries := 0
	for attempt := 0; attempt < 2; attempt++ {
		forceNew := attempt > 0
		w, acpSID, prefixSHA, werr := m.ensureWorker(turnCtx, ms, forceNew)
		if werr != nil {
			lastErr = werr
			if turnCtx.Err() != nil {
				return TurnResult{SessionID: req.SessionID}, turnCtx.Err()
			}
			if attempt == 0 && isRetryableTurnErr(werr) {
				retries++
				replayPrefix = m.prepareReplay(turnCtx, ms, cfg, req)
				continue
			}
			break
		}
		fullPrompt := buildPrompt(replayPrefix)
		blocks := make([]PromptContentBlock, 0, 1+len(req.Images))
		blocks = append(blocks, PromptContentBlock{Type: "text", Text: fullPrompt})
		blocks = append(blocks, req.Images...)

		deltasDispatched = true
		res, perr := w.SessionPrompt(turnCtx, acpSID, blocks)
		if perr == nil {
			if strings.TrimSpace(res.Text) == "" && res.ToolCalls == 0 {
				perr = ErrEmptySuccess
			} else if tok, poisoned := DetectInlineAPIError(res.Text); poisoned {
				perr = fmt.Errorf("%w: matched %q", ErrInlineAPIError, tok)
			}
		}
		if perr != nil {
			if turnCtx.Err() != nil {
				shouldKill := false
				m.mu.Lock()
				ms.mu.Lock()
				if ms.worker == w {
					ms.worker = nil
					ms.acpSessionID = ""
				}
				ms.mu.Unlock()
				refs, anyRunning := m.workerRefsLocked(w)
				shouldKill = refs == 0 && !anyRunning
				m.mu.Unlock()
				if shouldKill {
					w.KillWorkerGroup()
				} else if serr := w.SendCancelNotification(acpSID); serr != nil && !errors.Is(serr, ErrWorkerClosed) {
					return TurnResult{SessionID: req.SessionID}, errors.Join(turnCtx.Err(), serr)
				}
				return TurnResult{SessionID: req.SessionID}, turnCtx.Err()
			}

			if isRetryableTurnErr(perr) {
				// Poisoned/crashed subprocess: detach all sessions sharing w and reap PGID immediately.
				var detached []detachedSession
				m.mu.Lock()
				for _, other := range m.sessions {
					other.mu.Lock()
					if other.worker == w {
						if other != ms {
							detached = append(detached, detachedSession{
								runtimeDir:   other.cfg.RuntimeDir,
								steerDir:     other.cfg.SteerDir,
								sessionID:    other.cfg.SessionID,
								acpSessionID: other.acpSessionID,
							})
						}
						other.worker = nil
						other.acpSessionID = ""
					}
					other.mu.Unlock()
				}
				m.mu.Unlock()
				w.KillWorkerGroup()
				m.cleanupDetached(turnCtx, detached)
				if cerr := CleanupSessionRuntimeDir(turnCtx, cfg.RuntimeDir, cfg.SteerDir, cfg.SessionID, acpSID); cerr != nil {
					if m.bus != nil {
						m.bus.Publish(notify.Event{
							SessionID: cfg.SessionID,
							Kind:      "warning",
							Summary:   cerr.Error(),
							CreatedAt: m.clock.Now().Unix(),
						})
					}
				}
			} else {
				shouldKill := false
				m.mu.Lock()
				ms.mu.Lock()
				if ms.worker == w {
					ms.worker = nil
					ms.acpSessionID = ""
				}
				ms.mu.Unlock()
				refs, anyRunning := m.workerRefsLocked(w)
				shouldKill = refs == 0 && !anyRunning
				m.mu.Unlock()
				if shouldKill {
					w.KillWorkerGroup()
				} else if serr := w.SendCancelNotification(acpSID); serr != nil && !errors.Is(serr, ErrWorkerClosed) {
					perr = errors.Join(perr, serr)
				}
			}

			lastErr = perr
			if attempt == 0 && isRetryableTurnErr(perr) {
				retries++
				replayPrefix = m.prepareReplay(turnCtx, ms, cfg, req)
				continue
			}
			break
		}

		assistantText := res.Text
		var decisions []AutonomousDecision
		var decErrs []string
		if cfg.UnattendedMode {
			decisions, decErrs = ParseAutonomousDecisions(assistantText)
		}
		if m.middleware != nil {
			var merr error
			assistantText, merr = m.middleware.RunPostResponse(turnCtx, cfg.Profile.WorkflowPolicy.Middleware, MiddlewareContext{
				SessionID: cfg.SessionID,
				TurnSeq:   req.TurnSeq,
				RoleID:    string(cfg.RoleID),
				ModelID:   cfg.ModelID,
			}, assistantText)
			if merr != nil {
				return TurnResult{SessionID: req.SessionID}, merr
			}
		}
		if m.store != nil && len(decisions) > 0 {
			decJSON, merr := json.Marshal(decisions)
			if merr != nil {
				return TurnResult{SessionID: req.SessionID}, fmt.Errorf("acp: marshal autonomous decisions: %w", merr)
			}
			if _, uerr := m.store.Writer().ExecContext(turnCtx,
				`UPDATE checkpoints SET autonomous_decisions_json = ? WHERE session_id = ? AND turn_seq = ?;`,
				string(decJSON), cfg.SessionID, req.TurnSeq,
			); uerr != nil {
				return TurnResult{SessionID: req.SessionID}, fmt.Errorf("acp: persist autonomous decisions: %w", uerr)
			}
		}
		ms.mu.Lock()
		ms.history = append(ms.history, TurnRecord{
			TurnSeq:    req.TurnSeq,
			UserPrompt: req.UserPrompt,
			Assistant:  assistantText,
		})
		ms.mu.Unlock()
		ms.replanTracker.Reset()
		return TurnResult{
			SessionID:           cfg.SessionID,
			ACPSessionID:        acpSID,
			FrozenPrefixSHA256:  prefixSHA,
			AssistantText:       assistantText,
			ToolCalls:           res.ToolCalls,
			StopReason:          res.StopReason,
			Retries:             retries,
			AutonomousDecisions: decisions,
			DecisionErrors:      decErrs,
			PromptSent:          fullPrompt,
			StateDeltaAppended:  stateDeltaAppended,
		}, nil
	}

	if turnCtx.Err() != nil {
		return TurnResult{SessionID: req.SessionID}, turnCtx.Err()
	}
	// Transition session to errored only on non-canceled failure.
	if m.store != nil {
		if _, uerr := m.store.Writer().ExecContext(turnCtx,
			`UPDATE sessions SET attention_state = 'errored', attention_summary = ?, updated_at = ? WHERE id = ?;`,
			lastErr.Error(), m.clock.Now().Unix(), cfg.SessionID,
		); uerr != nil {
			return TurnResult{SessionID: req.SessionID}, errors.Join(lastErr, fmt.Errorf("acp: mark session errored: %w", uerr))
		}
	}
	if retries > 0 {
		return TurnResult{SessionID: req.SessionID}, fmt.Errorf("%w: %w", ErrRetryLimitReached, lastErr)
	}
	return TurnResult{SessionID: req.SessionID}, lastErr
}

func isRetryableTurnErr(err error) bool {
	if errors.Is(err, ErrWorkerCrashed) || errors.Is(err, ErrEmptySuccess) || errors.Is(err, ErrInlineAPIError) {
		return true
	}
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == -32603 {
		return true
	}
	return false
}

func (m *WorkerManager) prepareReplay(ctx context.Context, ms *managedSession, cfg SessionConfig, req TurnRequest) string {
	history := req.History
	if len(history) == 0 {
		ms.mu.Lock()
		history = append([]TurnRecord(nil), ms.history...)
		ms.mu.Unlock()
	}
	var pruned []TurnRecord
	if len(history) > 0 {
		p, err := PruneHistoryStage1(ctx, history, req.TurnSeq, cfg.Profile.ContextPolicy.PruneAfterTurns, m.blobs, m.store, m.clock.Now().Unix())
		if err == nil {
			pruned = p
		} else {
			pruned = history
		}
	}
	var gitStatus, gitDiffStat string
	if cfg.WorktreePath != "" {
		gitStatus = runQuietGit(ctx, cfg.WorktreePath, "status", "--short")
		gitDiffStat = runQuietGit(ctx, cfg.WorktreePath, "diff", "--stat")
	}
	return FormatReplayContext(pruned, gitStatus, gitDiffStat)
}

func runQuietGit(ctx context.Context, dir string, args ...string) string {
	gctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(gctx, "git", args...)
	cmd.Dir = dir
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return ""
	}
	return stdout.String()
}

func runEnginePreTurnCommand(ctx context.Context, engineID string, spec config.EngineSpec, cwd string) error {
	if len(spec.PreTurnCommand) == 0 {
		return nil
	}
	timeoutSec := spec.PreTurnTimeoutS
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	cmdCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	cmd := exec.Command(spec.PreTurnCommand[0], spec.PreTurnCommand[1:]...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.SysProcAttr = newWorkerSysProcAttr()
	if len(spec.Env) > 0 {
		extra := make([]EnvPair, 0, len(spec.Env))
		for k, v := range spec.Env {
			extra = append(extra, EnvPair{Name: k, Value: v})
		}
		cmd.Env = mergeProcessEnv(os.Environ(), extra)
	}
	outBuf := &Ring64K{}
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf
	cmd.WaitDelay = 500 * time.Millisecond

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("acp: pre_turn_command for engine %q start failed: %w", engineID, err)
	}
	pgid := cmd.Process.Pid

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	select {
	case err := <-waitCh:
		if err == nil {
			return nil
		}
		excerpt := strings.TrimSpace(truncatePreview(strings.TrimSpace(outBuf.String()), 512))
		if excerpt != "" {
			return fmt.Errorf("acp: pre_turn_command for engine %q failed: %w (output: %s)", engineID, err, excerpt)
		}
		return fmt.Errorf("acp: pre_turn_command for engine %q failed: %w", engineID, err)
	case <-cmdCtx.Done():
		killProcessGroup(pgid, waitCh)
		excerpt := strings.TrimSpace(truncatePreview(strings.TrimSpace(outBuf.String()), 512))
		if excerpt != "" {
			return fmt.Errorf("acp: pre_turn_command for engine %q aborted: %w (output: %s)", engineID, cmdCtx.Err(), excerpt)
		}
		return fmt.Errorf("acp: pre_turn_command for engine %q aborted: %w", engineID, cmdCtx.Err())
	}
}

func killProcessGroup(pgid int, waitCh <-chan error) {
	if pgid <= 0 {
		return
	}
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		// Escalate to SIGKILL below regardless.
	}
	grace := time.NewTimer(200 * time.Millisecond)
	defer grace.Stop()
	reaped := false
	select {
	case werr := <-waitCh:
		reaped = true
		if werr != nil {
			// Expected non-zero/signaled exit after SIGTERM.
		}
	case <-grace.C:
	}
	if !reaped || pgidAlive(pgid) {
		if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			// Best-effort reap wait below.
		}
		if !reaped {
			waitDeadline := time.NewTimer(2 * time.Second)
			defer waitDeadline.Stop()
			select {
			case werr := <-waitCh:
				if werr != nil {
					// Expected non-zero/signaled exit after SIGKILL.
				}
			case <-waitDeadline.C:
				return
			}
		}
		reapDeadline := time.NewTimer(250 * time.Millisecond)
		defer reapDeadline.Stop()
		poll := time.NewTicker(5 * time.Millisecond)
		defer poll.Stop()
		for pgidAlive(pgid) {
			select {
			case <-reapDeadline.C:
				return
			case <-poll.C:
			}
		}
	}
}

// Steer delivers text via sidecar-locked .queue when the session is actively running with
// supports_mid_turn_steer == true and a non-empty acp_session_ref; otherwise falls back to
// inserting mode='queue' into prompt_queue.
func (m *WorkerManager) Steer(ctx context.Context, sessionID, text string) (DeliveryResult, error) {
	ms, err := m.getSession(sessionID)
	if err != nil {
		return DeliveryResult{}, err
	}
	ms.mu.Lock()
	running := ms.running
	acpSID := ms.acpSessionID
	if acpSID == "" && ms.worker != nil {
		acpSID = ms.worker.ACPSessionID()
	}
	cfg := ms.cfg
	ms.mu.Unlock()

	if running && acpSID != "" && cfg.EngineSpec.SupportsMidTurnSteer {
		if err := EnqueueSteer(ctx, cfg.SteerDir, acpSID, text); err != nil {
			return DeliveryResult{}, err
		}
		return DeliveryResult{Mode: "steer"}, nil
	}

	qid := ulid.Make().String()
	if m.store != nil {
		var nextPos int
		if qerr := m.store.Reader().QueryRowContext(ctx,
			`SELECT COALESCE(MAX(position), 0) + 1 FROM prompt_queue WHERE session_id = ?;`,
			sessionID,
		).Scan(&nextPos); qerr != nil {
			return DeliveryResult{}, fmt.Errorf("acp: query next queue position: %w", qerr)
		}
		if ierr := m.store.InsertPromptQueueItem(ctx, db.PromptQueueRecord{
			ID:        qid,
			SessionID: sessionID,
			Mode:      "queue",
			Content:   text,
			Position:  nextPos,
			CreatedAt: m.clock.Now().Unix(),
		}); ierr != nil {
			return DeliveryResult{}, ierr
		}
	}
	return DeliveryResult{Mode: "queue", QueueID: qid}, nil
}

// DequeueNextPrompt atomically pops the earliest queued prompt for sessionID from prompt_queue.
func (m *WorkerManager) DequeueNextPrompt(ctx context.Context, sessionID string) (string, bool, error) {
	if m.store == nil {
		return "", false, nil
	}
	tx, err := m.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return "", false, fmt.Errorf("acp: begin dequeue tx: %w", err)
	}
	var id, content string
	qerr := tx.QueryRowContext(ctx,
		`SELECT id, content FROM prompt_queue WHERE session_id = ? ORDER BY position ASC, created_at ASC LIMIT 1;`,
		sessionID,
	).Scan(&id, &content)
	if qerr != nil {
		rerr := tx.Rollback()
		if errors.Is(qerr, sql.ErrNoRows) {
			if rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				return "", false, rerr
			}
			return "", false, nil
		}
		if rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			return "", false, errors.Join(fmt.Errorf("acp: query prompt_queue: %w", qerr), rerr)
		}
		return "", false, fmt.Errorf("acp: query prompt_queue: %w", qerr)
	}
	if _, derr := tx.ExecContext(ctx, `DELETE FROM prompt_queue WHERE id = ?;`, id); derr != nil {
		rerr := tx.Rollback()
		return "", false, errors.Join(fmt.Errorf("acp: delete dequeued prompt: %w", derr), rerr)
	}
	if cerr := tx.Commit(); cerr != nil {
		return "", false, fmt.Errorf("acp: commit dequeue tx: %w", cerr)
	}
	return content, true, nil
}

// RecordTurnError feeds a gate/turn error into the session's ReplanTracker and returns
// (triggered, fingerprint). When triggered, the replan <system-state-delta> is queued for the
// next turn.
func (m *WorkerManager) RecordTurnError(sessionID, rawErr string, pathsToStrip ...string) (bool, string, error) {
	ms, err := m.getSession(sessionID)
	if err != nil {
		return false, "", err
	}
	trigger, fp, delta := ms.replanTracker.RecordFailure(rawErr, pathsToStrip...)
	if trigger {
		ms.mu.Lock()
		ms.pendingDeltas = append(ms.pendingDeltas, delta)
		ms.mu.Unlock()
	}
	return trigger, fp, nil
}

// StopSession cancels the active turn for sessionID, detaches its worker (sending
// session/cancel if shared with another session, or killing the PGID when the last owner
// detaches), and cleans up per-session runtime artifacts.
func (m *WorkerManager) StopSession(ctx context.Context, sessionID string) error {
	m.mu.Lock()
	ms, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	ms.mu.Lock()
	cancel := ms.turnCancel
	doneCh := ms.turnDone
	w := ms.worker
	acpSID := ms.acpSessionID
	cfg := ms.cfg
	ms.worker = nil
	ms.acpSessionID = ""
	ms.mu.Unlock()

	shouldKill := false
	if w != nil {
		refs, anyRunning := m.workerRefsLocked(w)
		shouldKill = refs == 0 && !anyRunning
	}
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	var cancelErr error
	if w != nil {
		if shouldKill {
			w.KillWorkerGroup()
		} else if serr := w.SendCancelNotification(acpSID); serr != nil && !errors.Is(serr, ErrWorkerClosed) {
			cancelErr = serr
		}
	}
	if doneCh != nil {
		<-doneCh
	}
	cleanupErr := CleanupSessionRuntimeDir(ctx, cfg.RuntimeDir, cfg.SteerDir, cfg.SessionID, acpSID)
	return errors.Join(cancelErr, cleanupErr)
}

// StopAll stops all unique warm workers in parallel via KillWorkerGroup and removes runtime dirs
// without marking the WorkerManager as permanently shutting down.
func (m *WorkerManager) StopAll(ctx context.Context) {
	m.stopAll(ctx, false)
}

// Shutdown stops all unique warm workers in parallel via KillWorkerGroup and removes runtime dirs.
func (m *WorkerManager) Shutdown(ctx context.Context) {
	m.stopAll(ctx, true)
}

func (m *WorkerManager) stopAll(ctx context.Context, markShutdown bool) {
	m.mu.Lock()
	if markShutdown {
		m.shuttingDown = true
	}
	seen := make(map[*Worker]struct{})
	var workers []*Worker
	var cancels []context.CancelFunc
	var dones []chan struct{}
	var detached []detachedSession
	for _, ms := range m.sessions {
		ms.mu.Lock()
		if ms.turnCancel != nil {
			cancels = append(cancels, ms.turnCancel)
		}
		if ms.turnDone != nil {
			dones = append(dones, ms.turnDone)
		}
		if ms.worker != nil {
			if _, exists := seen[ms.worker]; !exists {
				seen[ms.worker] = struct{}{}
				workers = append(workers, ms.worker)
			}
			detached = append(detached, detachedSession{
				runtimeDir:   ms.cfg.RuntimeDir,
				steerDir:     ms.cfg.SteerDir,
				sessionID:    ms.cfg.SessionID,
				acpSessionID: ms.acpSessionID,
			})
			ms.worker = nil
			ms.acpSessionID = ""
		}
		ms.mu.Unlock()
	}
	m.mu.Unlock()

	for _, c := range cancels {
		c()
	}
	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Add(1)
		go func(wk *Worker) {
			defer wg.Done()
			wk.KillWorkerGroup()
		}(w)
	}
	wg.Wait()
	for _, d := range dones {
		<-d
	}
	m.cleanupDetached(ctx, detached)
}
