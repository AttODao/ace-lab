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

	mu        sync.Mutex
	sessions  map[string]*managedSession
	forkCount atomic.Int64
	newCount  atomic.Int64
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
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.sessions[cfg.SessionID]; ok {
		existing.mu.Lock()
		existing.cfg = cfg
		existing.mu.Unlock()
		return nil
	}
	m.sessions[cfg.SessionID] = &managedSession{
		cfg:              cfg,
		lastMode:         cfg.Mode,
		lastUnattended:   cfg.UnattendedMode,
		knowledgeTracker: knowledge.NewSessionKnowledgeTracker(cfg.KnowledgeRules, cfg.Profile.ContextPolicy.MaxActiveSkills),
		replanTracker:    NewReplanTracker(cfg.Profile.WorkflowPolicy.MaxSameErrorBeforeReplan),
	}
	return nil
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

// ActiveWarmWorkers returns the number of currently live warm ACP subprocess workers.
func (m *WorkerManager) ActiveWarmWorkers() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, ms := range m.sessions {
		ms.mu.Lock()
		if ms.worker != nil {
			count++
		}
		ms.mu.Unlock()
	}
	return count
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
	m.mu.Lock()
	for {
		warmCount := 0
		var oldestMS *managedSession
		var oldestTime time.Time
		for id, ms := range m.sessions {
			ms.mu.Lock()
			if ms.worker != nil {
				warmCount++
				if id != excludeID && !ms.running {
					lu := ms.worker.LastUsed()
					if oldestMS == nil || lu.Before(oldestTime) {
						oldestMS = ms
						oldestTime = lu
					}
				}
			}
			ms.mu.Unlock()
		}
		if warmCount < m.maxWarm || oldestMS == nil {
			break
		}
		oldestMS.mu.Lock()
		if oldestMS.worker != nil && !oldestMS.running {
			toKill = append(toKill, oldestMS.worker)
			oldestMS.worker = nil
		}
		oldestMS.mu.Unlock()
	}
	m.mu.Unlock()

	for _, w := range toKill {
		w.KillWorkerGroup()
	}
}

// ReapIdle kills all idle warm workers whose LastUsed age is >= idleTTL according to m.clock.
func (m *WorkerManager) ReapIdle() int {
	now := m.clock.Now()
	var toKill []*Worker
	m.mu.Lock()
	for _, ms := range m.sessions {
		ms.mu.Lock()
		if ms.worker != nil && !ms.running && now.Sub(ms.worker.LastUsed()) >= m.idleTTL {
			toKill = append(toKill, ms.worker)
			ms.worker = nil
		}
		ms.mu.Unlock()
	}
	m.mu.Unlock()

	for _, w := range toKill {
		w.KillWorkerGroup()
	}
	return len(toKill)
}

// StartIdleReaper periodically calls ReapIdle using m.clock.NewTicker(interval) until ctx is canceled.
func (m *WorkerManager) StartIdleReaper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := m.clock.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C():
			m.ReapIdle()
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
		ms.mu.Lock()
		if ms.worker == existing {
			ms.worker = nil
			ms.acpSessionID = ""
		}
		ms.mu.Unlock()
		existing.KillWorkerGroup()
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
		return nil, "", "", herr
	}
	if addDir != "" {
		args = append(args, "--add-dir", addDir)
	}

	pt, perr := RenderPassthrough(cfg.EngineSpec, cfg.Profile, cfg.RuntimeDir, cfg.SessionID)
	if perr != nil {
		return nil, "", "", perr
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
		return nil, "", "", serr
	}

	caps, ierr := w.Initialize(ctx)
	if ierr != nil {
		w.KillWorkerGroup()
		return nil, "", "", ierr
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
		return nil, "", "", nerr
	}

	ms.mu.Lock()
	ms.worker = w
	ms.acpSessionID = acpSID
	ms.frozenPrefixSHA256 = prefixSHA
	ms.mu.Unlock()

	if m.store != nil {
		if _, err := m.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET acp_session_ref = ?, frozen_prefix_sha256 = ?, updated_at = ? WHERE id = ?;`,
			acpSID, prefixSHA, m.clock.Now().Unix(), cfg.SessionID,
		); err != nil {
			w.KillWorkerGroup()
			return nil, "", "", fmt.Errorf("acp: persist session acp ref: %w", err)
		}
	}
	return w, acpSID, prefixSHA, nil
}

// SpawnReadOnlySubtask forks a warm parent session via session/fork when supported
// (sharing the parent KV prefix) and forces edit_strategy.mode = "read_only" in the Policy Broker.
func (m *WorkerManager) SpawnReadOnlySubtask(ctx context.Context, parentSessionID, childSessionID string) (acpSID string, err error) {
	parent, err := m.getSession(parentSessionID)
	if err != nil {
		return "", err
	}
	parent.mu.Lock()
	pcfg := parent.cfg
	parentACPSID := parent.acpSessionID
	parentFrozen := parent.frozenPrefixSHA256
	pw := parent.worker
	parent.mu.Unlock()

	if !pcfg.EngineSpec.SupportsSessionFork || pw == nil || parentACPSID == "" {
		return "", ErrForkUnsupported
	}

	childCfg := pcfg
	childCfg.SessionID = childSessionID
	childCfg.Profile.EditStrategy.Mode = "read_only"
	childCfg.Profile.EditStrategy.MaxSingleEditLines = 0
	childCfg.PolicyContext.SessionID = childSessionID
	childCfg.PolicyContext.EditStrategyMode = "read_only"

	servers := m.buildCanonicalMCPServers(childCfg)
	forkedSID, ferr := pw.SessionFork(ctx, parentACPSID, childCfg.WorktreePath, servers)
	if ferr != nil {
		return "", ferr
	}
	m.forkCount.Add(1)

	if err := m.RegisterSession(childCfg); err != nil {
		return "", err
	}
	childMS, err := m.getSession(childSessionID)
	if err != nil {
		return "", err
	}
	childMS.mu.Lock()
	childMS.acpSessionID = forkedSID
	childMS.frozenPrefixSHA256 = parentFrozen
	childMS.mu.Unlock()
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

	defer func() {
		turnCancel()
		ms.mu.Lock()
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
		if len(deltaSummary) > db.MaxEventSummaryBytes {
			deltaSummary = deltaSummary[:db.MaxEventSummaryBytes]
		}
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
	for attempt := 0; attempt < 2; attempt++ {
		forceNew := attempt > 0
		w, acpSID, prefixSHA, werr := m.ensureWorker(turnCtx, ms, forceNew)
		if werr != nil {
			lastErr = werr
			if attempt == 0 && isRetryableTurnErr(werr) && turnCtx.Err() == nil {
				replayPrefix = m.prepareReplay(turnCtx, cfg, req)
				continue
			}
			break
		}
		fullPrompt := buildPrompt(replayPrefix)
		blocks := make([]PromptContentBlock, 0, 1+len(req.Images))
		blocks = append(blocks, PromptContentBlock{Type: "text", Text: fullPrompt})
		blocks = append(blocks, req.Images...)

		res, perr := w.SessionPrompt(turnCtx, acpSID, blocks)
		if perr == nil {
			if strings.TrimSpace(res.Text) == "" && res.ToolCalls == 0 {
				perr = ErrEmptySuccess
			} else if tok, poisoned := DetectInlineAPIError(res.Text); poisoned {
				perr = fmt.Errorf("%w: matched %q", ErrInlineAPIError, tok)
			}
		}
		if perr != nil {
			// Discard and reap the poisoned/crashed worker immediately (never recycle).
			ms.mu.Lock()
			if ms.worker == w {
				ms.worker = nil
				ms.acpSessionID = ""
			}
			ms.mu.Unlock()
			w.KillWorkerGroup()

			lastErr = perr
			if attempt == 0 && isRetryableTurnErr(perr) && turnCtx.Err() == nil {
				replayPrefix = m.prepareReplay(turnCtx, cfg, req)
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
		ms.replanTracker.Reset()
		return TurnResult{
			SessionID:           cfg.SessionID,
			ACPSessionID:        acpSID,
			FrozenPrefixSHA256:  prefixSHA,
			AssistantText:       assistantText,
			ToolCalls:           res.ToolCalls,
			StopReason:          res.StopReason,
			Retries:             attempt,
			AutonomousDecisions: decisions,
			DecisionErrors:      decErrs,
			PromptSent:          fullPrompt,
			StateDeltaAppended:  stateDeltaAppended,
		}, nil
	}

	// 2 consecutive failures -> transition session to errored.
	if m.store != nil && ctx.Err() == nil {
		if _, uerr := m.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET attention_state = 'errored', attention_summary = ?, updated_at = ? WHERE id = ?;`,
			lastErr.Error(), m.clock.Now().Unix(), cfg.SessionID,
		); uerr != nil {
			return TurnResult{SessionID: req.SessionID}, errors.Join(lastErr, fmt.Errorf("acp: mark session errored: %w", uerr))
		}
	}
	return TurnResult{SessionID: req.SessionID}, fmt.Errorf("%w: %w", ErrRetryLimitReached, lastErr)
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

func (m *WorkerManager) prepareReplay(ctx context.Context, cfg SessionConfig, req TurnRequest) string {
	var pruned []TurnRecord
	if len(req.History) > 0 {
		p, err := PruneHistoryStage1(ctx, req.History, req.TurnSeq, cfg.Profile.ContextPolicy.PruneAfterTurns, m.blobs, m.store, m.clock.Now().Unix())
		if err == nil {
			pruned = p
		} else {
			pruned = req.History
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

// StopSession cancels the active turn for sessionID and kills only its worker process group
// (leaving all sibling sessions unharmed).
func (m *WorkerManager) StopSession(_ context.Context, sessionID string) error {
	ms, err := m.getSession(sessionID)
	if err != nil {
		return err
	}
	ms.mu.Lock()
	cancel := ms.turnCancel
	doneCh := ms.turnDone
	w := ms.worker
	ms.worker = nil
	ms.acpSessionID = ""
	ms.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if w != nil {
		w.KillWorkerGroup()
	}
	if doneCh != nil {
		<-doneCh
	}
	return nil
}

// Shutdown stops all warm workers in parallel via KillWorkerGroup.
func (m *WorkerManager) Shutdown(_ context.Context) {
	m.mu.Lock()
	var workers []*Worker
	var cancels []context.CancelFunc
	var dones []chan struct{}
	for _, ms := range m.sessions {
		ms.mu.Lock()
		if ms.turnCancel != nil {
			cancels = append(cancels, ms.turnCancel)
		}
		if ms.turnDone != nil {
			dones = append(dones, ms.turnDone)
		}
		if ms.worker != nil {
			workers = append(workers, ms.worker)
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
}
