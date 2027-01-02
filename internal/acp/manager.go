package acp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
)

// OpenAIHTTPDriverKind is the built-in in-process OpenAI-compatible HTTP engine driver kind.
const OpenAIHTTPDriverKind = "openai_http"

// SwarmMCPServerName is declared in protocol.go; Swarm worker sessions select it as the
// single built-in MCP server allowed by PreToolUsePolicyLookup.

// FallbackCandidate defines one resolved fallback engine/model/profile/effort candidate
// tried in order when the primary model is quota-blocked or fails during spawn/turn execution.
type FallbackCandidate struct {
	EngineID     string
	EngineSpec   config.EngineSpec
	ModelID      string
	Effort       string
	Profile      config.ModelBehaviorProfile
	StaticPrefix string
}

// SubprocessLane identifies the subprocess concurrency lane a session runs in.
// Dedicated lanes own isolated 1-slot semaphores so auxiliary work (auto_title,
// side_session, compaction) can never be starved by, or starve, main-lane chat turns.
type SubprocessLane string

const (
	// SubprocessLaneMain is the default shared lane used by regular chat and worker sessions.
	SubprocessLaneMain SubprocessLane = ""
	// SubprocessLaneAutoTitle is the isolated 1-slot lane for session auto-titling.
	SubprocessLaneAutoTitle SubprocessLane = "auto_title"
	// SubprocessLaneSideSession is the isolated 1-slot lane for read-only side sessions.
	SubprocessLaneSideSession SubprocessLane = "side_session"
	// SubprocessLaneCompaction is the isolated 1-slot lane for session context compaction.
	SubprocessLaneCompaction SubprocessLane = "compaction"
)

// dedicatedLaneSubprocessCap is the single source of truth for a dedicated lane's
// subprocess concurrency cap AND its warm-driver budget: exactly one isolated slot.
// Both the lane semaphore construction and the per-lane LRU warm limit derive from it.
const dedicatedLaneSubprocessCap = 1

// normalizeSubprocessLane maps any lane value onto one of the known lanes.
func normalizeSubprocessLane(lane SubprocessLane) SubprocessLane {
	switch strings.ToLower(strings.TrimSpace(string(lane))) {
	case string(SubprocessLaneAutoTitle):
		return SubprocessLaneAutoTitle
	case string(SubprocessLaneSideSession):
		return SubprocessLaneSideSession
	case string(SubprocessLaneCompaction):
		return SubprocessLaneCompaction
	default:
		return SubprocessLaneMain
	}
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
	ACPSessionRef   string
	StaticPrefix    string
	ExtraMCPServers []MCPServerSpec
	ACECommand      string // binary used for built-in "ace" MCP server (default "ace-lab")
	HookBinary      string // binary used for .agents/hooks.json (default ACECommand)
	HookArgsPrefix  []string
	IPCSock         string
	IPCToken        string
	RuntimeDir      string
	SteerDir        string
	SkillsAddDir    string
	KnowledgeDir    string
	VendorSkillsDir string
	Mode            string // "act" | "ask_plan"
	Effort          string
	AgentLanguage   string // "" | "default" | "en" | "ja"
	UILanguage      string // "" | "auto" | "en" | "ja"
	UnattendedMode  bool
	DisableAllTools bool
	Ephemeral       bool
	PinOnTurnEnd    bool
	Visibility      *mcp.ToolVisibilityContext
	SubprocessDepth int
	// SubprocessLane selects the dedicated subprocess concurrency lane for this session.
	// Main-lane sessions (SubprocessLaneMain) share the general subprocess semaphore, while
	// auto_title, side_session, and compaction sessions each get their own isolated 1-slot
	// lane so they never starve or block chat turns.
	SubprocessLane SubprocessLane
	MaxToolSteps   int
	// WrapUpMargin is the optional soft-deadline wrap-up margin for bounded/swarm workers:
	// once the remaining turn time budget drops to or below this margin, PreToolUse denies
	// further tool calls so the worker can post verified findings and conclude.
	WrapUpMargin   time.Duration
	MaxCostUSD     float64
	PolicyContext  policy.SessionContext
	FlowRunID      string
	FlowNodeID     string
	KnowledgeRules []knowledge.RuleDoc
	ExtraEnv       []EnvPair
	Callbacks      WorkerCallbacks
	Fallbacks      []FallbackCandidate
}

// ProjectSwarmReviewPolicy associates a linked project ID with its resolved
// Swarm review round policy for dynamic tail rendering on top-level turns.
type ProjectSwarmReviewPolicy struct {
	ProjectID string
	Policy    config.SwarmReviewPolicy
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
	// CompactionSummary optionally carries a compacted summary of earlier turns; it is
	// injected as a <system-state-delta kind="compaction"> block on a fresh-session replay.
	CompactionSummary    string
	EffortOverride       string
	MaxToolStepsOverride int
	MaxCostUSDOverride   float64
	// WrapUpMarginOverride optionally overrides SessionConfig.WrapUpMargin for this turn
	// (for example Phase 2 adjudication turns with a tighter soft-deadline margin).
	WrapUpMarginOverride time.Duration
	// TurnTimeout optionally bounds execution AFTER quota wait, pre-turn command, and
	// subprocess permit acquisition so queued turns do not burn their execution timeout while waiting.
	TurnTimeout time.Duration
	// OnTurnExecutionStart is optionally invoked once per candidate right after subprocess permit
	// acquisition and execution deadline setup, receiving the effective deadline (zero if unbounded).
	OnTurnExecutionStart func(deadline time.Time)
	// BeforeTurn, when non-nil, is invoked once after acquiring the turn slot and BEFORE
	// prompt preparation or driver execution begins; returning an error aborts the turn.
	BeforeTurn func(ctx context.Context, sessionID string) error
	// SwarmReviewPolicy optionally carries the resolved plan/implementation Swarm review round
	// limits rendered into the dynamic tail block for top-level non-ephemeral sessions.
	SwarmReviewPolicy *config.SwarmReviewPolicy
	// LinkedProjectSwarmReviewPolicies optionally carries resolved Swarm review policies
	// for linked projects in a multi-project session; entries whose Policy differs from
	// SwarmReviewPolicy are rendered as deterministic per-scope overrides in the dynamic tail.
	LinkedProjectSwarmReviewPolicies []ProjectSwarmReviewPolicy
}

// TurnResult captures the outcome of a completed turn.
type TurnResult struct {
	SessionID           string
	EngineID            string
	ModelID             string
	Effort              string
	FallbackIndex       int
	FallbackReason      string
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
	Trace               *TurnTrace
	UnconsumedSteers    []string
}

// DeliveryResult reports whether a mid-turn Steer was delivered immediately or queued in prompt_queue.
type DeliveryResult struct {
	Mode    string // "steer" | "queue"
	QueueID string
	TurnSeq int
}

type managedSession struct {
	mu                 sync.Mutex
	steerMu            sync.Mutex
	cfg                SessionConfig
	driver             EngineDriver
	acpSessionID       string
	frozenPrefixSHA256 string
	lastMode           string
	lastUnattended     bool
	lastAgentLanguage  string
	lastUILanguage     string
	running            bool
	activeMCPCalls     int
	acceptingSteer     bool
	// stopping is true while StopSession holds the session inside its stop window. It is
	// guarded by steerMu and makes a racing Steer abort instead of inserting a
	// prompt_queue row or enqueueing a .queue file after the stop began.
	stopping            bool
	turnSeq             int
	attemptSteers       []string
	ephemeralSteerQueue []string
	regGen              uint64
	loadingSession      bool
	reviewerPinDrv      EngineDriver
	turnEndPinned       bool
	turnEndPinDrv       EngineDriver
	turnEndPermit       *subprocPermit
	adoptedPinCount     int
	adoptedPinDrv       EngineDriver
	adoptedPinPermit    *subprocPermit
	spawnedPermitDrv    EngineDriver
	spawnedPermit       *subprocPermit
	spawnedAttached     bool
	turnCancel          context.CancelFunc
	turnDone            chan struct{}
	activeTurn          *liveTurnState
	knowledgeTracker    *knowledge.SessionKnowledgeTracker
	replanTracker       *ReplanTracker
	pendingDeltas       []string
	pendingTouchedPaths map[string]struct{}
	history             []TurnRecord
	preToolDenyTurn     int
	preToolDenyCounts   map[string]int
	baselineEffort      string
	stopNudgeFiredTurn  int64
	lastToolFailed      bool
	lastToolName        string
	dirtyEditedPaths    map[string]struct{}
	turnToolSteps       int
	// turnMaxToolSteps is the effective per-turn tool step budget for the running turn
	// (MaxToolStepsOverride when set, otherwise cfg.MaxToolSteps); 0 when no turn is active.
	turnMaxToolSteps int
	// turnDeadline is the absolute soft deadline of the running turn (zero when unbounded);
	// turnWrapUpMargin is the per-turn wrap-up margin override (0 falls back to cfg.WrapUpMargin).
	turnDeadline     time.Time
	turnWrapUpMargin time.Duration
	// turnCtl owns the per-turn step budget, soft-deadline wrap-up gate, and usage
	// accounting for the running turn. Both the PreToolUse hook path and the in-process
	// openai_http loop delegate to it instead of duplicating the budget math.
	turnCtl *TurnController
}

func (ms *managedSession) getBaselineEffort() string {
	if ms == nil {
		return ""
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.baselineEffort
}

func (ms *managedSession) setBaselineEffort(effort string) {
	if ms == nil {
		return
	}
	ms.mu.Lock()
	ms.baselineEffort = strings.TrimSpace(effort)
	ms.mu.Unlock()
}

func (ms *managedSession) setLastToolFailed(failed bool) {
	if ms == nil {
		return
	}
	ms.mu.Lock()
	ms.lastToolFailed = failed
	ms.mu.Unlock()
}

func (ms *managedSession) isLastToolFailed() bool {
	if ms == nil {
		return false
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.lastToolFailed
}

// SetLastToolName records the name of the most recently executed tool on sessionID.
func (m *WorkerManager) SetLastToolName(sessionID, toolName string) {
	if m == nil {
		return
	}
	if strings.TrimSpace(sessionID) == "" {
		return
	}
	ms, err := m.getSession(sessionID)
	if err != nil || ms == nil {
		return
	}
	ms.mu.Lock()
	ms.lastToolName = strings.TrimSpace(toolName)
	ms.mu.Unlock()
}

// sessionLastToolName returns the last executed tool name recorded for ms.
func (m *WorkerManager) sessionLastToolName(ms *managedSession) string {
	if ms == nil {
		return ""
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.lastToolName
}

func (ms *managedSession) recordDirtyEditedPath(rel string) {
	if ms == nil || strings.TrimSpace(rel) == "" {
		return
	}
	ms.mu.Lock()
	if ms.dirtyEditedPaths == nil {
		ms.dirtyEditedPaths = make(map[string]struct{})
	}
	ms.dirtyEditedPaths[rel] = struct{}{}
	ms.mu.Unlock()
}

func (ms *managedSession) clearDirtyEditedPaths() {
	if ms == nil {
		return
	}
	ms.mu.Lock()
	ms.dirtyEditedPaths = make(map[string]struct{})
	ms.mu.Unlock()
}

type detachedSession struct {
	runtimeDir   string
	steerDir     string
	sessionID    string
	acpSessionID string
}

type workerSlot struct {
	d          EngineDriver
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

// WithQuotaWaitConfig configures automatic quota recovery waiting on exhaustion and mid-turn 429 errors.
func WithQuotaWaitConfig(cfg config.QuotaConfig) ManagerOption {
	return func(m *WorkerManager) { m.quotaWait = cfg }
}

// WithQuotaWaitCallback registers a callback invoked whenever RunTurn pauses to wait for quota recovery.
func WithQuotaWaitCallback(fn func(sessionID string, st quota.Status, nextCheck time.Time, attempt int)) ManagerOption {
	return func(m *WorkerManager) { m.quotaWaitCallback = fn }
}

// WithQuotaWaitSleep overrides the sleep function used during quota recovery waits.
func WithQuotaWaitSleep(fn func(ctx context.Context, d time.Duration) error) ManagerOption {
	return func(m *WorkerManager) { m.quotaWaitSleep = fn }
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
	return func(m *WorkerManager) { m.onReap = fn }
}

// WithOnReaperArmedHook registers a callback invoked after StartIdleReaper registers its ticker.
func WithOnReaperArmedHook(fn func()) ManagerOption {
	return func(m *WorkerManager) { m.onReaperArmed = fn }
}

// WithDriverFactory registers a custom EngineDriver factory for the specified engine kind.
func WithDriverFactory(kind string, fn DriverFactory) ManagerOption {
	return func(m *WorkerManager) {
		k := strings.TrimSpace(kind)
		if k != "" && fn != nil {
			m.driverFactories[k] = fn
		}
	}
}

// InProcessToolCaller dispatches an authenticated built-in MCP tool call in-process.
type InProcessToolCaller func(ctx context.Context, sessionID, token, toolName string, rawArgs json.RawMessage) (mcp.CallToolResult, error)

// ToolVisibilityLister returns tool definitions visible for the given ToolVisibilityContext.
type ToolVisibilityLister func(vctx mcp.ToolVisibilityContext) []mcp.ToolDefinition

// PlanRecorder marks that a <plan> has been emitted for sessionID during the current turn.
type PlanRecorder func(sessionID string) bool

// WithToolLister overrides the tool definition lister used for frozen prefix hashing and PreToolUse policy.
func WithToolLister(fn func(config.ModelBehaviorProfile) []mcp.ToolDefinition) ManagerOption {
	return func(m *WorkerManager) {
		if fn != nil {
			m.toolLister = fn
		}
	}
}

// WithInProcessToolCaller wires an in-process MCP tool caller (e.g. mcpSrv.CallToolInProcess).
func WithInProcessToolCaller(fn InProcessToolCaller) ManagerOption {
	return func(m *WorkerManager) { m.inProcessToolCaller = fn }
}

// WithToolVisibilityLister overrides context-aware tool listing when SessionConfig.Visibility is set.
func WithToolVisibilityLister(fn ToolVisibilityLister) ManagerOption {
	return func(m *WorkerManager) { m.toolVisibilityLister = fn }
}

// WithPlanRecorder registers a callback invoked when an in-process driver observes a <plan> block.
func WithPlanRecorder(fn PlanRecorder) ManagerOption {
	return func(m *WorkerManager) { m.planRecorder = fn }
}

// WithMaxConcurrentSubprocesses configures the global subprocess concurrency cap.
// Values <= 0 fall back to max(maxWarm+2, 5). Values == 1 are clamped to 2 to
// guarantee at least 1 top-level slot and 1 child-reserved slot so depth-0 -> depth-1
// cannot self-deadlock.
func WithMaxConcurrentSubprocesses(n int) ManagerOption {
	return func(m *WorkerManager) {
		if n > 0 {
			if n == 1 {
				n = 2
			}
			m.maxConcurrentSubprocesses = n
		}
	}
}

// WithOpenAIHTTPClient configures the HTTP client used by the openai_http in-process driver.
func WithOpenAIHTTPClient(client *http.Client) ManagerOption {
	return func(m *WorkerManager) {
		if client != nil {
			m.openAIHTTPClient = client
		}
	}
}

// SkillHitHook is invoked whenever a session reads a staged or repository skill document.
type SkillHitHook = func(ctx context.Context, sessionID, projectID, skillSlug string)

// WithSkillHitHook registers a callback invoked when a session reads a skill document under
// <SkillsMountDir>/<slug>/, <KnowledgeDir>/skills/<slug>/, or <VendorSkillsDir>/<slug>/.
func WithSkillHitHook(fn SkillHitHook) ManagerOption {
	return func(m *WorkerManager) { m.skillHitHook = fn }
}

// WithKnowledgeDirs configures fallback knowledge and vendor-skills directories used for
// skill-hit detection when a SessionConfig does not specify them directly.
func WithKnowledgeDirs(knowledgeDir, vendorSkillsDir string) ManagerOption {
	return func(m *WorkerManager) {
		m.knowledgeDir = strings.TrimSpace(knowledgeDir)
		m.vendorSkillsDir = strings.TrimSpace(vendorSkillsDir)
	}
}

// WithStopVerifyNudgeEnabled configures learning.stop_verify_nudge_enabled for the manager so
// ShouldNudgeStopVerification reports (false, "") whenever the feature is disabled. The default
// (when the option is not supplied) is enabled, preserving existing behavior.
func WithStopVerifyNudgeEnabled(enabled bool) ManagerOption {
	return func(m *WorkerManager) { m.stopVerifyNudgeEnabled = enabled }
}

// WithDenyNativeWebSearch blocks the native search_web tool in PreToolUse for every
// session of this manager (used when a configured web_search backend is active, so
// traffic must go through MCP ace_web_search / ace_web_fetch).
func WithDenyNativeWebSearch(deny bool) ManagerOption {
	return func(m *WorkerManager) { m.denyNativeWebSearch = deny }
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

// WorkerManager owns warm engine drivers, enforces LRU eviction and idle_ttl reaping,
// isolates quota checks, handles mid-turn steer vs queue fallback, and runs 1-retry recovery.
type WorkerManager struct {
	store                     *db.Store
	blobs                     *blobs.Store
	bus                       *notify.EventBus
	quota                     quota.Guard
	quotaWait                 config.QuotaConfig
	quotaWaitCallback         func(sessionID string, st quota.Status, nextCheck time.Time, attempt int)
	quotaWaitSleep            func(ctx context.Context, d time.Duration) error
	middleware                *MiddlewareChain
	clock                     config.Clock
	toolLister                func(config.ModelBehaviorProfile) []mcp.ToolDefinition
	inProcessToolCaller       InProcessToolCaller
	toolVisibilityLister      ToolVisibilityLister
	planRecorder              PlanRecorder
	maxConcurrentSubprocesses int
	openAIHTTPClient          *http.Client
	openAIHTTPMu              sync.Mutex
	openAIHTTPClients         map[string]*http.Client
	openAIHTTPLimiters        map[string]*openAIHTTPEngineLimiter
	subprocSem                *subprocessSemaphore
	autoTitleSem              *subprocessSemaphore
	sideSessionSem            *subprocessSemaphore
	compactionSem             *subprocessSemaphore
	driverFactories           map[string]DriverFactory
	maxWarm                   int
	idleTTL                   time.Duration
	activityTimeout           time.Duration
	cancelGrace               time.Duration
	sigtermGrace              time.Duration
	onReap                    func(reaped int)
	onReaperArmed             func()
	skillHitHook              SkillHitHook
	knowledgeDir              string
	vendorSkillsDir           string
	managedCredentialsDir     string
	stopVerifyNudgeEnabled    bool
	denyNativeWebSearch       bool

	mu                sync.Mutex
	shuttingDown      bool
	sessions          map[string]*managedSession
	ephemeralSessions sync.Map
	driverPins        map[EngineDriver]int
	driverRefs        map[EngineDriver]int
	nextRegGen        uint64
	forkCount         atomic.Int64
	newCount          atomic.Int64
}

// NewWorkerManager constructs a WorkerManager.
func NewWorkerManager(opts ...ManagerOption) *WorkerManager {
	m := &WorkerManager{
		clock:              config.RealClock{},
		toolLister:         mcp.ListTools,
		driverFactories:    map[string]DriverFactory{DefaultDriverKind: newACPStdioDriver},
		openAIHTTPClients:  make(map[string]*http.Client),
		openAIHTTPLimiters: make(map[string]*openAIHTTPEngineLimiter),
		maxWarm:            3,
		idleTTL:            600 * time.Second,
		activityTimeout:    DefaultActivityTimeout,
		cancelGrace:        DefaultCancelGrace,
		sigtermGrace:       DefaultSIGTERMGrace,
		sessions:           make(map[string]*managedSession),
		driverPins:         make(map[EngineDriver]int),
		driverRefs:         make(map[EngineDriver]int),
		subprocSem:         &subprocessSemaphore{},
		autoTitleSem:       newDedicatedSubprocessSemaphore(dedicatedLaneSubprocessCap),
		sideSessionSem:     newDedicatedSubprocessSemaphore(dedicatedLaneSubprocessCap),
		compactionSem:      newDedicatedSubprocessSemaphore(dedicatedLaneSubprocessCap),

		stopVerifyNudgeEnabled: true,
	}
	m.driverFactories[OpenAIHTTPDriverKind] = m.newOpenAIHTTPDriver
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	m.subprocSem = newSubprocessSemaphore(m.subprocessCapLocked())
	for kind, fn := range m.driverFactories {
		if kind != OpenAIHTTPDriverKind && fn != nil {
			m.driverFactories[kind] = m.wrapSubprocessFactory(fn)
		}
	}
	if m.middleware != nil && m.bus != nil {
		m.middleware.setOnWarningIfNil(func(mwID, stage string, mctx MiddlewareContext, err error) {
			summary := procutil.TruncateUTF8Bytes(fmt.Sprintf("middleware %s (%s) failed open: %v", mwID, stage, err), db.MaxEventSummaryBytes)
			m.bus.PublishEphemeral(notify.Event{
				SessionID: mctx.SessionID,
				TurnSeq:   mctx.TurnSeq,
				Kind:      "warning",
				Summary:   summary,
				CreatedAt: m.clock.Now().Unix(),
			})
		})
	}
	return m
}

// ForkCount returns the total number of session/fork calls executed.
func (m *WorkerManager) ForkCount() int64 { return m.forkCount.Load() }

// SessionNewCount returns the total number of session/new calls executed.
func (m *WorkerManager) SessionNewCount() int64 { return m.newCount.Load() }

// MaxWarmWorkers returns the configured maximum number of warm engine drivers.
func (m *WorkerManager) MaxWarmWorkers() int {
	if m == nil {
		return 3
	}
	m.mu.Lock()
	n := m.maxWarm
	m.mu.Unlock()
	if n <= 0 {
		return 3
	}
	return n
}

// SetMaxWarmWorkers updates the maximum number of warm engine drivers and immediately
// evicts excess idle unpinned drivers without interrupting active turns.
func (m *WorkerManager) SetMaxWarmWorkers(n int) {
	if m == nil || n < 1 {
		return
	}
	m.mu.Lock()
	m.maxWarm = n
	sem := m.subprocSem
	capVal := m.subprocessCapLocked()
	m.mu.Unlock()
	if sem != nil {
		sem.mu.Lock()
		sem.wakeEligibleLocked(capVal)
		sem.mu.Unlock()
	}
	m.evictLRUWithReserve("", 0)
}

type subprocWaiter struct {
	depth   int
	ch      chan struct{}
	granted bool
}

type subprocessSemaphore struct {
	mu       sync.Mutex
	maxTotal int
	inUse    int
	// dedicated marks a fixed 1-slot lane semaphore owned by a single auxiliary
	// feature (auto_title, side_session). Dedicated semaphores ignore the depth-aware
	// slot reservation math and never clamp their maxTotal to 2.
	dedicated bool
	waiters   []*subprocWaiter
}

func newSubprocessSemaphore(maxTotal int) *subprocessSemaphore {
	if maxTotal == 1 {
		maxTotal = 2
	}
	return &subprocessSemaphore{maxTotal: maxTotal}
}

// newDedicatedSubprocessSemaphore constructs a dedicated lane semaphore. Unlike the
// shared main semaphore it never clamps 1 to 2, because the lane guarantees a fixed
// isolated slot count.
func newDedicatedSubprocessSemaphore(maxTotal int) *subprocessSemaphore {
	if maxTotal < 1 {
		maxTotal = 1
	}
	return &subprocessSemaphore{dedicated: true, maxTotal: maxTotal}
}

// eligibleLocked reports whether a new permit can be granted right now.
// Dedicated lanes only compare against their own fixed slot budget.
func (s *subprocessSemaphore) eligibleLocked(depth, capVal int) bool {
	if s.dedicated {
		return s.maxTotal > 0 && s.inUse < s.maxTotal
	}
	return subprocEligible(s.inUse, depth, capVal)
}

type subprocPermit struct {
	sem  *subprocessSemaphore
	once sync.Once
}

func (p *subprocPermit) releaseWithCap(capVal int) bool {
	if p == nil || p.sem == nil {
		return false
	}
	if p.sem.dedicated {
		// A dedicated-lane permit must never wake waiters using the main-lane capacity;
		// it always releases against its own fixed slot budget. Non-dedicated permits keep
		// the caller-provided cap, because a dedicated lane's caller passes the live main
		// capacity explicitly (subprocessSemAndCapForLane) and must not be clobbered with a
		// stale or zero sem.maxTotal before wakeOneLocked's 1->2 clamp.
		capVal = p.sem.maxTotal
	}
	released := false
	p.once.Do(func() {
		p.sem.mu.Lock()
		p.sem.releaseLocked(capVal)
		p.sem.mu.Unlock()
		released = true
	})
	return released
}

func (p *subprocPermit) release(m *WorkerManager) {
	if p == nil || p.sem == nil {
		return
	}
	capVal := p.sem.maxTotal
	if m != nil && !p.sem.dedicated {
		_, capVal = m.subprocessSemAndCap()
	}
	p.releaseWithCap(capVal)
}

func subprocReservedSlots(capVal int) int {
	if capVal == 1 {
		capVal = 2
	}
	if capVal < 2 {
		return 0
	}
	r := capVal / 2
	if r > 2 {
		r = 2
	}
	return r
}

func subprocEligible(inUse, depth, capVal int) bool {
	if capVal <= 0 {
		return false
	}
	if capVal == 1 {
		capVal = 2
	}
	reserved := subprocReservedSlots(capVal)
	if depth >= 1 {
		return inUse < capVal
	}
	return inUse < capVal-reserved
}

func (s *subprocessSemaphore) grantWaiterLocked(idx int) {
	w := s.waiters[idx]
	copy(s.waiters[idx:], s.waiters[idx+1:])
	s.waiters[len(s.waiters)-1] = nil
	s.waiters = s.waiters[:len(s.waiters)-1]
	w.granted = true
	s.inUse++
	w.ch <- struct{}{}
}

func (s *subprocessSemaphore) removeWaiterLocked(target *subprocWaiter) {
	for i, w := range s.waiters {
		if w == target {
			copy(s.waiters[i:], s.waiters[i+1:])
			s.waiters[len(s.waiters)-1] = nil
			s.waiters = s.waiters[:len(s.waiters)-1]
			return
		}
	}
}

func (s *subprocessSemaphore) wakeOneLocked(capVal int) bool {
	if s.dedicated {
		if len(s.waiters) == 0 || s.inUse >= s.maxTotal {
			return false
		}
		s.grantWaiterLocked(0)
		return true
	}
	if capVal == 1 {
		capVal = 2
	}
	if len(s.waiters) == 0 || s.inUse >= capVal {
		return false
	}
	reserved := subprocReservedSlots(capVal)
	topLimit := capVal - reserved
	if s.inUse >= topLimit {
		for i, w := range s.waiters {
			if w.depth >= 1 {
				s.grantWaiterLocked(i)
				return true
			}
		}
		return false
	}
	s.grantWaiterLocked(0)
	return true
}

func (s *subprocessSemaphore) wakeEligibleLocked(capVal int) {
	for s.wakeOneLocked(capVal) {
	}
}

func (s *subprocessSemaphore) releaseLocked(capVal int) {
	if s.inUse > 0 {
		s.inUse--
	}
	s.wakeEligibleLocked(capVal)
}

func (m *WorkerManager) subprocessCapLocked() int {
	if m.maxConcurrentSubprocesses > 0 {
		if m.maxConcurrentSubprocesses == 1 {
			return 2
		}
		return m.maxConcurrentSubprocesses
	}
	c := m.maxWarm + 2
	if c < 5 {
		c = 5
	}
	return c
}

func (m *WorkerManager) clearTurnEndPinLocked(ms *managedSession) *subprocPermit {
	var permit *subprocPermit
	if ms.turnEndPermit != nil {
		permit = ms.turnEndPermit
		ms.turnEndPermit = nil
	}
	if ms.turnEndPinned {
		if ms.turnEndPinDrv != nil && ms.reviewerPinDrv == ms.turnEndPinDrv {
			m.clearReviewerPinLocked(ms)
		}
		ms.turnEndPinned = false
		ms.turnEndPinDrv = nil
	}
	return permit
}

func (m *WorkerManager) clearAdoptedPinLocked(ms *managedSession) *subprocPermit {
	var permit *subprocPermit
	if ms.adoptedPinPermit != nil {
		permit = ms.adoptedPinPermit
		ms.adoptedPinPermit = nil
	}
	if ms.adoptedPinDrv != nil && ms.adoptedPinCount > 0 {
		d := ms.adoptedPinDrv
		if n := m.driverPins[d] - ms.adoptedPinCount; n <= 0 {
			delete(m.driverPins, d)
		} else {
			m.driverPins[d] = n
		}
	}
	ms.adoptedPinCount = 0
	ms.adoptedPinDrv = nil
	return permit
}

func (m *WorkerManager) collectDetachedPermitsLocked() []*subprocPermit {
	var toRelease []*subprocPermit
	for _, ms := range m.sessions {
		if ms == nil {
			continue
		}
		ms.mu.Lock()
		if ms.spawnedPermit != nil && ((ms.spawnedAttached && ms.driver != ms.spawnedPermitDrv) || !isDriverAlive(ms.spawnedPermitDrv)) {
			toRelease = append(toRelease, ms.spawnedPermit)
			ms.spawnedPermit = nil
			ms.spawnedPermitDrv = nil
			ms.spawnedAttached = false
		}
		if (ms.turnEndPermit != nil || ms.turnEndPinned) && (ms.driver != ms.turnEndPinDrv || !isDriverAlive(ms.turnEndPinDrv)) {
			if p := m.clearTurnEndPinLocked(ms); p != nil {
				toRelease = append(toRelease, p)
			}
		}
		if (ms.adoptedPinPermit != nil || ms.adoptedPinCount > 0 || ms.adoptedPinDrv != nil) && (ms.driver != ms.adoptedPinDrv || !isDriverAlive(ms.adoptedPinDrv)) {
			if p := m.clearAdoptedPinLocked(ms); p != nil {
				toRelease = append(toRelease, p)
			}
		}
		ms.mu.Unlock()
	}
	return toRelease
}

func (m *WorkerManager) subprocessSemAndCap() (*subprocessSemaphore, int) {
	m.mu.Lock()
	capVal := m.subprocessCapLocked()
	if m.subprocSem == nil {
		m.subprocSem = newSubprocessSemaphore(capVal)
	}
	sem := m.subprocSem
	detached := m.collectDetachedPermitsLocked()
	m.mu.Unlock()
	for _, p := range detached {
		p.releaseWithCap(capVal)
	}
	return sem, capVal
}

// AvailableChildSlots reports how many main-lane subprocess permits are currently free.
//
// Child workers (depth >= 1) are eligible for the full capVal: subprocEligible only
// subtracts subprocReservedSlots for depth == 0 top-level sessions, so capVal - inUse is
// the true child-slot capacity available to a swarm or flow worker fan-out.
func (m *WorkerManager) AvailableChildSlots() int {
	if m == nil {
		return 0
	}
	sem, capVal := m.subprocessSemAndCap()
	if sem == nil {
		return 0
	}
	sem.mu.Lock()
	inUse := sem.inUse
	sem.mu.Unlock()
	avail := capVal - inUse
	if avail < 0 {
		return 0
	}
	return avail
}

// subprocessSemAndCapForLane returns the semaphore and release capacity for lane.
// Dedicated lanes (auto_title, side_session, compaction) own an isolated 1-slot semaphore
// so they never contend with the shared main lane; all other values resolve to the main lane.
func (m *WorkerManager) subprocessSemAndCapForLane(lane SubprocessLane) (*subprocessSemaphore, int) {
	lane = normalizeSubprocessLane(lane)
	if lane == SubprocessLaneMain {
		return m.subprocessSemAndCap()
	}
	m.mu.Lock()
	capVal := dedicatedLaneSubprocessCap
	// Detached permits collected below may belong to the shared main semaphore, so they
	// must be released with the live main-lane capacity: releasing a main permit with the
	// dedicated 1-slot cap would under-wake main waiters. Dedicated permits still clamp
	// their release to their own fixed budget inside releaseWithCap.
	mainCap := m.subprocessCapLocked()
	var sem *subprocessSemaphore
	switch lane {
	case SubprocessLaneSideSession:
		if m.sideSessionSem == nil {
			m.sideSessionSem = newDedicatedSubprocessSemaphore(capVal)
		}
		sem = m.sideSessionSem
	case SubprocessLaneCompaction:
		if m.compactionSem == nil {
			m.compactionSem = newDedicatedSubprocessSemaphore(capVal)
		}
		sem = m.compactionSem
	default:
		if m.autoTitleSem == nil {
			m.autoTitleSem = newDedicatedSubprocessSemaphore(capVal)
		}
		sem = m.autoTitleSem
	}
	detached := m.collectDetachedPermitsLocked()
	m.mu.Unlock()
	for _, p := range detached {
		p.releaseWithCap(mainCap)
	}
	return sem, capVal
}

func (m *WorkerManager) preemptIdlePinnedSubprocess(sem *subprocessSemaphore) bool {
	if m == nil {
		return false
	}
	var (
		victim         *managedSession
		victimSID      string
		victimLastUsed time.Time
		victimHasTime  bool
	)
	var (
		cfg         SessionConfig
		toRelease   []*subprocPermit
		drvsToClose []EngineDriver
		detached    []detachedSession
		capVal      int
	)

	m.mu.Lock()
	for sid, ms := range m.sessions {
		if ms == nil {
			continue
		}
		ms.mu.Lock()
		eligible := !ms.running && ms.activeMCPCalls == 0 && (ms.turnEndPermit != nil || ms.adoptedPinPermit != nil)
		if eligible && sem != nil {
			eligible = (ms.turnEndPermit != nil && ms.turnEndPermit.sem == sem) ||
				(ms.adoptedPinPermit != nil && ms.adoptedPinPermit.sem == sem)
		}
		var candTime time.Time
		hasTime := false
		if eligible && ms.driver != nil {
			candTime = ms.driver.LastUsed()
			hasTime = true
		}
		ms.mu.Unlock()
		if !eligible {
			continue
		}
		if victim == nil ||
			(!hasTime && victimHasTime) ||
			(hasTime == victimHasTime && (candTime.Before(victimLastUsed) || (candTime.Equal(victimLastUsed) && sid < victimSID))) {
			victim = ms
			victimSID = sid
			victimLastUsed = candTime
			victimHasTime = hasTime
		}
	}
	if victim == nil {
		m.mu.Unlock()
		return false
	}

	var drvsToSync []EngineDriver
	addDrvToSync := func(d EngineDriver) {
		if d == nil {
			return
		}
		for _, existing := range drvsToSync {
			if existing == d {
				return
			}
		}
		drvsToSync = append(drvsToSync, d)
	}

	victim.mu.Lock()
	if !victim.running && victim.activeMCPCalls == 0 && (victim.turnEndPermit != nil || victim.adoptedPinPermit != nil) {
		drv := victim.driver
		cfg = victim.cfg
		oldACPSID := victim.acpSessionID
		addDrvToSync(drv)
		addDrvToSync(victim.turnEndPinDrv)
		addDrvToSync(victim.adoptedPinDrv)
		if p := m.clearTurnEndPinLocked(victim); p != nil {
			toRelease = append(toRelease, p)
		}
		if p := m.clearAdoptedPinLocked(victim); p != nil {
			toRelease = append(toRelease, p)
		}
		if victim.reviewerPinDrv != nil && victim.reviewerPinDrv == drv {
			m.clearReviewerPinLocked(victim)
		}
		if victim.spawnedPermit != nil && (drv == nil || victim.spawnedPermitDrv == drv) {
			toRelease = append(toRelease, victim.spawnedPermit)
			victim.spawnedPermit = nil
			victim.spawnedPermitDrv = nil
			victim.spawnedAttached = false
		}
		if drv != nil {
			victim.driver = nil
			if !victim.cfg.EngineSpec.SupportsSessionLoad {
				victim.acpSessionID = ""
			}
			detached = append(detached, detachedSession{
				runtimeDir:   cfg.RuntimeDir,
				steerDir:     cfg.SteerDir,
				sessionID:    cfg.SessionID,
				acpSessionID: oldACPSID,
			})
		}
	}
	victim.mu.Unlock()

	for _, d := range drvsToSync {
		refs, anyRunning := m.syncDriverRefsLocked(d)
		if refs == 0 && !anyRunning {
			drvsToClose = append(drvsToClose, d)
		}
	}
	capVal = m.subprocessCapLocked()
	m.mu.Unlock()

	publishedNonHTTP := false
	mainLane := normalizeSubprocessLane(cfg.SubprocessLane) == SubprocessLaneMain
	for _, d := range drvsToClose {
		d.Close()
		// Only main-lane non-HTTP drivers count toward the warm pool, so only their
		// eviction changes the workers_updated counters.
		if mainLane && !isInProcessHTTP(d, cfg) {
			publishedNonHTTP = true
		}
	}
	if publishedNonHTTP {
		m.publishWorkersUpdated()
	}
	if len(detached) > 0 {
		m.cleanupDetached(context.Background(), detached)
	}
	releasedAny := false
	for _, p := range toRelease {
		if p.releaseWithCap(capVal) {
			releasedAny = true
		}
	}
	return releasedAny
}

func (m *WorkerManager) preemptIdlePinnedForWaiters() {
	m.preemptIdlePinnedForWaitersForLane(SubprocessLaneMain)
}

// preemptIdlePinnedForWaitersForLane preempts idle pinned drivers whose held permits
// belong to lane's semaphore, so waiters on that lane can make progress.
func (m *WorkerManager) preemptIdlePinnedForWaitersForLane(lane SubprocessLane) {
	if m == nil {
		return
	}
	sem, _ := m.subprocessSemAndCapForLane(lane)
	if sem == nil {
		return
	}
	for {
		sem.mu.Lock()
		hasWaiters := len(sem.waiters) > 0
		sem.mu.Unlock()
		if !hasWaiters || !m.preemptIdlePinnedSubprocess(sem) {
			break
		}
	}
}

func (m *WorkerManager) acquireSubprocessPermitHandle(ctx context.Context, depth int, lane SubprocessLane) (*subprocPermit, error) {
	if m == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sem, capVal := m.subprocessSemAndCapForLane(lane)

		sem.mu.Lock()
		sem.wakeEligibleLocked(capVal)
		if sem.eligibleLocked(depth, capVal) {
			sem.inUse++
			sem.mu.Unlock()
			return &subprocPermit{sem: sem}, nil
		}
		sem.mu.Unlock()

		if m.preemptIdlePinnedSubprocess(sem) {
			continue
		}

		sem, capVal = m.subprocessSemAndCapForLane(lane)
		sem.mu.Lock()
		sem.wakeEligibleLocked(capVal)
		if sem.eligibleLocked(depth, capVal) {
			sem.inUse++
			sem.mu.Unlock()
			return &subprocPermit{sem: sem}, nil
		}
		w := &subprocWaiter{
			depth: depth,
			ch:    make(chan struct{}, 1),
		}
		sem.waiters = append(sem.waiters, w)
		sem.mu.Unlock()

		// Close the race where a running pinned turn became idle between our
		// preemption scan and registering w in sem.waiters.
		for {
			sem.mu.Lock()
			granted := w.granted
			sem.mu.Unlock()
			if granted || !m.preemptIdlePinnedSubprocess(sem) {
				break
			}
		}

		select {
		case <-w.ch:
			if err := ctx.Err(); err != nil {
				_, relCap := m.subprocessSemAndCapForLane(lane)
				sem.mu.Lock()
				sem.releaseLocked(relCap)
				sem.mu.Unlock()
				return nil, err
			}
			return &subprocPermit{sem: sem}, nil
		case <-ctx.Done():
			_, relCap := m.subprocessSemAndCapForLane(lane)
			sem.mu.Lock()
			if w.granted {
				sem.releaseLocked(relCap)
				sem.mu.Unlock()
				return nil, ctx.Err()
			}
			sem.removeWaiterLocked(w)
			sem.mu.Unlock()
			return nil, ctx.Err()
		}
	}
}

func (m *WorkerManager) wrapSubprocessFactory(fn DriverFactory) DriverFactory {
	return func(ctx context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error) {
		if strings.TrimSpace(cfg.EngineSpec.Kind) == OpenAIHTTPDriverKind {
			return fn(ctx, cfg, limits)
		}
		var ms *managedSession
		m.mu.Lock()
		if m.sessions != nil {
			ms = m.sessions[cfg.SessionID]
		}
		m.mu.Unlock()
		inTurn := false
		if ms != nil {
			ms.mu.Lock()
			inTurn = ms.running
			ms.mu.Unlock()
		}
		if inTurn {
			return fn(ctx, cfg, limits)
		}
		permit, perr := m.acquireSubprocessPermitHandle(ctx, cfg.SubprocessDepth, cfg.SubprocessLane)
		if perr != nil {
			return nil, perr
		}
		origOnExit := cfg.Callbacks.OnExit
		var boundMu sync.Mutex
		var boundDrv EngineDriver
		exitedEarly := false
		cfg.Callbacks.OnExit = func() {
			boundMu.Lock()
			d := boundDrv
			if d == nil {
				exitedEarly = true
			}
			boundMu.Unlock()
			if d != nil {
				m.releaseSessionDriverPermit(ms, d)
			} else {
				permit.release(m)
			}
			if origOnExit != nil {
				origOnExit()
			}
		}
		drv, derr := fn(ctx, cfg, limits)
		if derr != nil {
			permit.release(m)
			return nil, derr
		}
		if isInProcessHTTP(drv, cfg) {
			permit.release(m)
			return drv, nil
		}
		boundMu.Lock()
		boundDrv = drv
		early := exitedEarly
		boundMu.Unlock()
		if early || !isDriverAlive(drv) {
			permit.release(m)
			return drv, nil
		}
		if ms != nil {
			var prevPermit *subprocPermit
			m.mu.Lock()
			ms.mu.Lock()
			prevPermit = ms.spawnedPermit
			ms.spawnedPermitDrv = drv
			ms.spawnedPermit = permit
			ms.spawnedAttached = false
			ms.mu.Unlock()
			capVal := m.subprocessCapLocked()
			m.mu.Unlock()
			if prevPermit != nil {
				prevPermit.releaseWithCap(capVal)
			}
		} else {
			permit.release(m)
		}
		return drv, nil
	}
}

func (m *WorkerManager) releaseSessionDriverPermit(ms *managedSession, drv EngineDriver) {
	if m == nil || ms == nil || drv == nil {
		return
	}
	var toRelease []*subprocPermit
	m.mu.Lock()
	ms.mu.Lock()
	if ms.spawnedPermit != nil && ms.spawnedPermitDrv == drv {
		toRelease = append(toRelease, ms.spawnedPermit)
		ms.spawnedPermit = nil
		ms.spawnedPermitDrv = nil
		ms.spawnedAttached = false
	}
	if (ms.turnEndPermit != nil || ms.turnEndPinned) && ms.turnEndPinDrv == drv {
		if p := m.clearTurnEndPinLocked(ms); p != nil {
			toRelease = append(toRelease, p)
		}
	}
	if (ms.adoptedPinPermit != nil || ms.adoptedPinCount > 0) && ms.adoptedPinDrv == drv {
		if p := m.clearAdoptedPinLocked(ms); p != nil {
			toRelease = append(toRelease, p)
		}
	}
	ms.mu.Unlock()
	capVal := m.subprocessCapLocked()
	m.mu.Unlock()
	for _, p := range toRelease {
		p.releaseWithCap(capVal)
	}
}

func (m *WorkerManager) takeOrAcquireTurnPermit(ctx context.Context, ms *managedSession, depth int, lane SubprocessLane) (permit *subprocPermit, borrowedAdopted bool, err error) {
	if m != nil && ms != nil {
		targetSem, _ := m.subprocessSemAndCapForLane(lane)
		var stale []*subprocPermit
		m.mu.Lock()
		ms.mu.Lock()
		if ms.spawnedPermit != nil {
			if ms.spawnedPermit.sem == targetSem && ms.driver != nil && ms.spawnedPermitDrv == ms.driver && isDriverAlive(ms.driver) {
				p := ms.spawnedPermit
				ms.spawnedPermit = nil
				ms.spawnedPermitDrv = nil
				ms.spawnedAttached = false
				ms.mu.Unlock()
				m.mu.Unlock()
				return p, false, nil
			}
			stale = append(stale, ms.spawnedPermit)
			ms.spawnedPermit = nil
			ms.spawnedPermitDrv = nil
			ms.spawnedAttached = false
		}
		if ms.adoptedPinPermit != nil && ms.adoptedPinPermit.sem == targetSem && ms.driver != nil && ms.adoptedPinDrv == ms.driver && isDriverAlive(ms.driver) {
			borrowedAdopted = true
		}
		if ms.adoptedPinPermit != nil && (ms.adoptedPinPermit.sem != targetSem || ms.driver == nil || ms.adoptedPinDrv != ms.driver || !isDriverAlive(ms.driver)) {
			// The adopted pin no longer matches this lane or its driver (driver restarted,
			// detached, or the session moved to another lane): hand the permit back to the
			// semaphore so it is released instead of leaking a slot for the driver's lifetime.
			if p := m.clearAdoptedPinLocked(ms); p != nil {
				stale = append(stale, p)
			}
		}
		ms.mu.Unlock()
		capVal := m.subprocessCapLocked()
		m.mu.Unlock()
		for _, p := range stale {
			if p != nil {
				p.releaseWithCap(capVal)
			}
		}
		if borrowedAdopted {
			return nil, true, nil
		}
	}
	p, err := m.acquireSubprocessPermitHandle(ctx, depth, lane)
	return p, false, err
}

func (m *WorkerManager) releaseAdoptedPinPermit(ms *managedSession, drv EngineDriver) {
	if m == nil || ms == nil {
		return
	}
	var toRelease *subprocPermit
	m.mu.Lock()
	ms.mu.Lock()
	if ms.adoptedPinPermit != nil && (drv == nil || ms.adoptedPinDrv == drv) {
		toRelease = ms.adoptedPinPermit
		ms.adoptedPinPermit = nil
	}
	ms.mu.Unlock()
	capVal := m.subprocessCapLocked()
	m.mu.Unlock()
	if toRelease != nil {
		toRelease.releaseWithCap(capVal)
	}
}

func (m *WorkerManager) pinTurnEndDriver(ms *managedSession, drv EngineDriver, permit *subprocPermit) {
	if m == nil || ms == nil || drv == nil {
		if permit != nil {
			permit.release(m)
		}
		return
	}
	var releaseUnused *subprocPermit
	m.mu.Lock()
	ms.mu.Lock()
	if ms.driver == drv {
		if ms.adoptedPinCount > 0 && ms.adoptedPinDrv == drv {
			if permit != nil {
				if ms.adoptedPinPermit == nil {
					ms.adoptedPinPermit = permit
				} else if ms.adoptedPinPermit != permit {
					releaseUnused = permit
				}
			}
		} else if !ms.turnEndPinned || ms.turnEndPinDrv != drv {
			if m.driverPins == nil {
				m.driverPins = make(map[EngineDriver]int)
			}
			if ms.reviewerPinDrv != nil {
				m.clearReviewerPinLocked(ms)
			}
			if ms.turnEndPermit != nil && ms.turnEndPermit != permit {
				releaseUnused = ms.turnEndPermit
			}
			m.driverPins[drv]++
			ms.reviewerPinDrv = drv
			ms.turnEndPinned = true
			ms.turnEndPinDrv = drv
			ms.turnEndPermit = permit
		} else if permit != nil && ms.turnEndPermit != permit {
			releaseUnused = permit
		}
	} else {
		releaseUnused = permit
	}
	ms.mu.Unlock()
	m.syncDriverRefsLocked(drv)
	capVal := m.subprocessCapLocked()
	m.mu.Unlock()
	if releaseUnused != nil {
		releaseUnused.releaseWithCap(capVal)
	}
}

// PinSessionDriver pins sessionID's active warm driver so LRU eviction and idle reaping
// cannot close it while the returned idempotent unpin function has not been called.
// When the session was pinned atomically via SessionConfig.PinOnTurnEnd, PinSessionDriver
// adopts that pin (and any held subprocess permit) without double-pinning.
func (m *WorkerManager) PinSessionDriver(sessionID string) (unpin func(), ok bool) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return nil, false
	}
	m.mu.Lock()
	ms, exists := m.sessions[sessionID]
	if !exists || ms == nil {
		m.mu.Unlock()
		return nil, false
	}
	ms.mu.Lock()
	drv := ms.driver
	cfg := ms.cfg
	alive := isDriverAlive(drv)
	var heldPermit *subprocPermit
	adoptedTurnEnd := false
	if drv != nil && alive && ms.turnEndPinned && ms.turnEndPinDrv == drv {
		adoptedTurnEnd = true
		ms.turnEndPinned = false
		ms.turnEndPinDrv = nil
		transferredPin := false
		if ms.reviewerPinDrv == drv {
			ms.reviewerPinDrv = nil
			transferredPin = true
		}
		heldPermit = ms.turnEndPermit
		ms.turnEndPermit = nil
		ms.adoptedPinCount++
		ms.adoptedPinDrv = drv
		if heldPermit != nil {
			ms.adoptedPinPermit = heldPermit
		}
		if !transferredPin {
			if m.driverPins == nil {
				m.driverPins = make(map[EngineDriver]int)
			}
			m.driverPins[drv]++
		}
	}
	ms.mu.Unlock()
	if drv == nil || !alive {
		if drv != nil {
			m.syncDriverRefsLocked(drv)
		}
		m.mu.Unlock()
		return nil, false
	}
	if !adoptedTurnEnd {
		if m.driverPins == nil {
			m.driverPins = make(map[EngineDriver]int)
		}
		m.driverPins[drv]++
	}
	m.syncDriverRefsLocked(drv)
	m.mu.Unlock()

	var once sync.Once
	unpin = func() {
		once.Do(func() {
			var closeDrv bool
			var permitToRelease *subprocPermit
			var capVal int
			m.mu.Lock()
			decrementPin := true
			if adoptedTurnEnd {
				decrementPin = false
				ms.mu.Lock()
				if ms.adoptedPinDrv == drv && ms.adoptedPinCount > 0 {
					ms.adoptedPinCount--
					decrementPin = true
					if ms.adoptedPinCount == 0 {
						ms.adoptedPinDrv = nil
					}
					if heldPermit != nil {
						if ms.adoptedPinPermit == heldPermit {
							ms.adoptedPinPermit = nil
						}
						permitToRelease = heldPermit
					} else if ms.adoptedPinCount == 0 && ms.adoptedPinPermit != nil {
						permitToRelease = ms.adoptedPinPermit
						ms.adoptedPinPermit = nil
					}
				}
				ms.mu.Unlock()
			}
			if decrementPin {
				if n := m.driverPins[drv] - 1; n <= 0 {
					delete(m.driverPins, drv)
				} else {
					m.driverPins[drv] = n
				}
				refs, anyRunning := m.syncDriverRefsLocked(drv)
				if refs == 0 && !anyRunning {
					closeDrv = true
				}
			}
			capVal = m.subprocessCapLocked()
			m.mu.Unlock()
			if closeDrv {
				drv.Close()
				// Dedicated-lane and in-process HTTP drivers never count toward the main
				// warm pool, so their release must not broadcast workers_updated.
				if !isInProcessHTTP(drv, cfg) && normalizeSubprocessLane(cfg.SubprocessLane) == SubprocessLaneMain {
					m.publishWorkersUpdated()
				}
			}
			if permitToRelease != nil {
				permitToRelease.releaseWithCap(capVal)
			}
		})
	}
	return unpin, true
}

func (m *WorkerManager) toolDefsForConfig(cfg SessionConfig) []mcp.ToolDefinition {
	if cfg.DisableAllTools {
		return nil
	}
	if cfg.Visibility != nil {
		if m != nil && m.toolVisibilityLister != nil {
			return m.toolVisibilityLister(*cfg.Visibility)
		}
		return mcp.DefaultRegistry().ListToolsForContext(*cfg.Visibility)
	}
	if m != nil && m.toolLister != nil {
		return m.toolLister(cfg.Profile)
	}
	return mcp.ListTools(cfg.Profile)
}

func (m *WorkerManager) toolNamesForConfig(cfg SessionConfig) []string {
	defs := m.toolDefsForConfig(cfg)
	if len(defs) == 0 {
		return nil
	}
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.Name
	}
	return names
}

// RegisterSession registers or updates static configuration for a managed session.
func (m *WorkerManager) RegisterSession(cfg SessionConfig) error {
	if strings.TrimSpace(cfg.SessionID) == "" {
		return errors.New("acp: sessionID is required")
	}
	cfg = normalizeSessionConfig(cfg)
	m.populatePersistedACPRef(&cfg)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.registerSessionLocked(cfg)
	return nil
}

// BindSessionWithMCP registers cfg on WorkerManager and binds its session state on mcpSrv.
func (m *WorkerManager) BindSessionWithMCP(mcpSrv *mcp.Server, cfg SessionConfig) error {
	if strings.TrimSpace(cfg.SessionID) == "" {
		return errors.New("acp: sessionID is required")
	}
	if mcpSrv != nil && strings.TrimSpace(cfg.IPCToken) == "" {
		return errors.New("acp: IPCToken is required when binding MCP server")
	}
	cfg = normalizeSessionConfig(cfg)
	cfg.PolicyContext.SessionID = cfg.SessionID
	cfg.PolicyContext.Mode = cfg.Mode
	m.populatePersistedACPRef(&cfg)

	m.mu.Lock()
	prev, existed := m.sessions[cfg.SessionID]
	var prevCfg SessionConfig
	var prevACPSessionID string
	var prevTracker *knowledge.SessionKnowledgeTracker
	var prevReplan *ReplanTracker
	var prevLastMode string
	var prevLastUnattended bool
	var prevLastAgentLang string
	var prevLastUILang string
	var prevPendingDeltas []string
	var prevBaselineEffort string
	var prevRegGen uint64
	if existed {
		prev.mu.Lock()
		prevCfg = prev.cfg
		prevACPSessionID = prev.acpSessionID
		prevTracker = prev.knowledgeTracker
		prevReplan = prev.replanTracker
		prevLastMode = prev.lastMode
		prevLastUnattended = prev.lastUnattended
		prevLastAgentLang = prev.lastAgentLanguage
		prevLastUILang = prev.lastUILanguage
		prevPendingDeltas = append([]string(nil), prev.pendingDeltas...)
		prevBaselineEffort = prev.baselineEffort
		prevRegGen = prev.regGen
		prev.mu.Unlock()
	}
	registered := m.registerSessionLocked(cfg)
	registered.mu.Lock()
	newRegGen := registered.regGen
	registered.mu.Unlock()
	m.mu.Unlock()

	if mcpSrv != nil {
		st := &mcp.SessionState{
			Policy:                cfg.PolicyContext,
			Profile:               cfg.Profile,
			EphemeralNoSessionRow: cfg.Ephemeral,
			FlowRunID:             strings.TrimSpace(cfg.FlowRunID),
			FlowNodeID:            strings.TrimSpace(cfg.FlowNodeID),
		}
		if cfg.Visibility != nil {
			st.IsFlowWorker = cfg.Visibility.IsFlowWorker
			st.IsSwarmWorker = cfg.Visibility.IsSwarmWorker
			st.SwarmIsolationMode = cfg.Visibility.SwarmIsolationMode
			st.SwarmBoardReadable = cfg.Visibility.SwarmBoardReadable
			st.Interactive = cfg.Visibility.Interactive
			if cfg.Visibility.EphemeralNoSessionRow {
				st.EphemeralNoSessionRow = true
			}
		}
		if err := mcpSrv.RegisterSession(cfg.SessionID, cfg.IPCToken, st); err != nil {
			m.mu.Lock()
			if existed {
				prev.mu.Lock()
				if prev.regGen == newRegGen {
					prev.cfg = prevCfg
					prev.acpSessionID = prevACPSessionID
					prev.knowledgeTracker = prevTracker
					prev.replanTracker = prevReplan
					prev.lastMode = prevLastMode
					prev.lastUnattended = prevLastUnattended
					prev.lastAgentLanguage = prevLastAgentLang
					prev.lastUILanguage = prevLastUILang
					prev.pendingDeltas = prevPendingDeltas
					prev.baselineEffort = prevBaselineEffort
					prev.regGen = prevRegGen
					if prevCfg.Ephemeral {
						m.ephemeralSessions.Store(cfg.SessionID, struct{}{})
					} else {
						m.ephemeralSessions.Delete(cfg.SessionID)
					}
				}
				prev.mu.Unlock()
			} else if cur, ok := m.sessions[cfg.SessionID]; ok && cur == registered {
				cur.mu.Lock()
				same := cur.regGen == newRegGen && !cur.running && cur.driver == nil
				cur.mu.Unlock()
				if same {
					delete(m.sessions, cfg.SessionID)
					m.ephemeralSessions.Delete(cfg.SessionID)
				}
			}
			m.mu.Unlock()
			return err
		}
	}
	return nil
}

// RegisterIPCRoutes mounts the built-in MCP, PreToolUse, steer-drained, and stop-check IPC handlers onto mux.
func RegisterIPCRoutes(mux *http.ServeMux, mcpSrv *mcp.Server, mgr *WorkerManager) {
	if mux == nil {
		return
	}
	if mcpSrv != nil {
		mux.Handle("POST /internal/ipc/mcp", wrapMCPActivityKeepalive(mcpSrv.NewIPCHandler(), mcpSrv, mgr))
	}
	if mgr != nil {
		mux.HandleFunc("POST "+PreToolUseIPCPath, wrapPreToolUseActivity(
			wrapPreToolUseRecorder(
				NewPreToolUseIPCHandlerWithPolicyAndResolver(mcpSrv, mgr.PreToolUsePolicyLookup, mgr.ResolveACPSessionID),
				mgr,
			),
			mcpSrv,
			mgr,
		))
		mux.HandleFunc("POST "+SteerDrainedIPCPath, wrapPreToolUseActivity(
			wrapSteerDrainedRecorder(NewSteerDrainedIPCHandlerWithResolver(mcpSrv, mgr, mgr.ResolveACPSessionID), mgr),
			mcpSrv,
			mgr,
		))
		mux.HandleFunc("POST "+StopCheckIPCPath, wrapPreToolUseActivity(
			newStopCheckIPCHandlerWithResolver(mcpSrv, mgr.sessionIPCToken, mgr.ShouldNudgeStopVerification, mgr.ResolveACPSessionID).ServeHTTP,
			mcpSrv,
			mgr,
		))
	}
}

// syncDriverRefsLocked refreshes m.driverRefs[d] from active sessions and pins,
// and releases any reviewer-spawned, turn-end, or adopted-pin subprocess permits
// whose driver has been detached or closed. Caller must hold m.mu.
func (m *WorkerManager) syncDriverRefsLocked(d EngineDriver) (refs int, anyRunning bool) {
	if d == nil {
		return 0, false
	}
	var toRelease []*subprocPermit
	for _, ms := range m.sessions {
		if ms == nil {
			continue
		}
		ms.mu.Lock()
		if ms.spawnedPermit != nil && ms.spawnedPermitDrv == d {
			if ms.driver == d {
				ms.spawnedAttached = true
			} else if ms.spawnedAttached || !isDriverAlive(d) {
				toRelease = append(toRelease, ms.spawnedPermit)
				ms.spawnedPermit = nil
				ms.spawnedPermitDrv = nil
				ms.spawnedAttached = false
			}
		}
		if (ms.turnEndPermit != nil || ms.turnEndPinned) && ms.turnEndPinDrv == d {
			if ms.driver != d || !isDriverAlive(d) {
				if p := m.clearTurnEndPinLocked(ms); p != nil {
					toRelease = append(toRelease, p)
				}
			}
		}
		if (ms.adoptedPinPermit != nil || ms.adoptedPinCount > 0) && ms.adoptedPinDrv == d {
			if ms.driver != d || !isDriverAlive(d) {
				if p := m.clearAdoptedPinLocked(ms); p != nil {
					toRelease = append(toRelease, p)
				}
			}
		}
		ms.mu.Unlock()
	}
	if len(toRelease) > 0 {
		capVal := m.subprocessCapLocked()
		for _, p := range toRelease {
			p.releaseWithCap(capVal)
		}
	}
	refs, anyRunning = m.driverRefsLocked(d)
	if m.driverRefs == nil {
		m.driverRefs = make(map[EngineDriver]int)
	}
	if refs <= 0 {
		delete(m.driverRefs, d)
	} else {
		m.driverRefs[d] = refs
	}
	return refs, anyRunning
}

// ResolveACPSessionID returns the ace-lab session ID that currently owns acpSessionID
// for shared-driver IPC routing.
func (m *WorkerManager) ResolveACPSessionID(acpSessionID string) (string, bool) {
	if m == nil {
		return "", false
	}
	target := strings.TrimSpace(acpSessionID)
	if target == "" {
		return "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var fallback string
	for sid, ms := range m.sessions {
		if ms == nil {
			continue
		}
		ms.mu.Lock()
		match := ms.acpSessionID == target
		if !match && ms.driver != nil && ms.acpSessionID == "" {
			if sd, ok := ms.driver.(*acpStdioDriver); ok && sd.worker != nil {
				match = sd.worker.ACPSessionID() == target
			}
		}
		hasDriver := ms.driver != nil
		ms.mu.Unlock()
		if match {
			if hasDriver {
				return sid, true
			}
			if fallback == "" {
				fallback = sid
			}
		}
	}
	if fallback != "" {
		return fallback, true
	}
	return "", false
}

// QueueStateDelta appends delta to sessionID's pending <system-state-delta> slice for
// injection on the next turn, creating a placeholder session entry if needed.
func (m *WorkerManager) QueueStateDelta(sessionID, delta string) {
	if m == nil {
		return
	}
	sid := strings.TrimSpace(sessionID)
	d := strings.TrimSpace(delta)
	if sid == "" || d == "" {
		return
	}
	m.mu.Lock()
	ms, ok := m.sessions[sid]
	if !ok || ms == nil {
		m.nextRegGen++
		ms = &managedSession{
			cfg:                 SessionConfig{SessionID: sid},
			pendingTouchedPaths: make(map[string]struct{}),
			dirtyEditedPaths:    make(map[string]struct{}),
			regGen:              m.nextRegGen,
		}
		m.sessions[sid] = ms
	}
	ms.mu.Lock()
	ms.pendingDeltas = append(ms.pendingDeltas, d)
	ms.mu.Unlock()
	m.mu.Unlock()
}

func inspectSteerDrainedRequest(r *http.Request) (acpSID string, texts []string, tooLarge bool) {
	if r.Body == nil {
		return "", nil, false
	}
	origBody := r.Body
	bodyBytes, err := io.ReadAll(io.LimitReader(origBody, maxHookBodyBytes+1))
	r.Body = &restoredReadCloser{
		Reader: io.MultiReader(bytes.NewReader(bodyBytes), origBody),
		orig:   origBody,
	}
	var maxErr *http.MaxBytesError
	if len(bodyBytes) > maxHookBodyBytes || errors.As(err, &maxErr) {
		return "", nil, true
	}
	if err != nil || len(bodyBytes) == 0 {
		return "", nil, false
	}
	var req struct {
		Texts             []string `json:"texts"`
		ConversationID    string   `json:"conversationId,omitempty"`
		ConversationIDAlt string   `json:"conversation_id,omitempty"`
		SessionID         string   `json:"sessionId,omitempty"`
		SessionIDAlt      string   `json:"session_id,omitempty"`
		Params            *struct {
			ConversationID    string `json:"conversationId,omitempty"`
			ConversationIDAlt string `json:"conversation_id,omitempty"`
			SessionID         string `json:"sessionId,omitempty"`
			SessionIDAlt      string `json:"session_id,omitempty"`
		} `json:"params,omitempty"`
	}
	if jerr := json.Unmarshal(bodyBytes, &req); jerr != nil {
		return "", nil, false
	}
	for _, cand := range []string{req.ConversationID, req.ConversationIDAlt, req.SessionID, req.SessionIDAlt} {
		if trimmed := strings.TrimSpace(cand); trimmed != "" {
			acpSID = trimmed
			break
		}
	}
	if acpSID == "" && req.Params != nil {
		for _, cand := range []string{req.Params.ConversationID, req.Params.ConversationIDAlt, req.Params.SessionID, req.Params.SessionIDAlt} {
			if trimmed := strings.TrimSpace(cand); trimmed != "" {
				acpSID = trimmed
				break
			}
		}
	}
	return acpSID, req.Texts, false
}

func wrapSteerDrainedRecorder(next http.HandlerFunc, mgr *WorkerManager) http.HandlerFunc {
	if mgr == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		acpSID, texts, tooLarge := inspectSteerDrainedRequest(r)
		if tooLarge {
			writeIPCJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "IPC request body exceeds limit")
			return
		}
		capW := &mcpResponseCapture{
			ResponseWriter: w,
			limit:          0,
		}
		next(capW, r)
		if capW.status == http.StatusOK && len(texts) > 0 {
			headerSID, _ := mcp.ExtractIPCSessionID(r)
			targetSID := resolveIPCSessionID(headerSID, acpSID, mgr.ResolveACPSessionID)
			if targetSID != "" {
				if targetSID != headerSID {
					mgr.NotifySessionActivity(targetSID)
				}
				mgr.RecordSteerDrained(targetSID, texts...)
			}
		}
	}
}

type activityNotifier interface {
	NotifyActivity()
}

// NotifySessionActivity resets the active worker's inactivity watchdog and LRU timestamp for sessionID.
func (m *WorkerManager) NotifySessionActivity(sessionID string) {
	m.TouchSession(sessionID)
}

// beginSessionMCPCall marks an in-flight MCP IPC request on sessionID so LRU eviction,
// idle TTL reaping, and idle pinned preemption cannot close its warm driver until the call completes.
func (m *WorkerManager) beginSessionMCPCall(sessionID string) func() {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return func() {}
	}
	m.mu.Lock()
	ms := m.sessions[sessionID]
	m.mu.Unlock()
	if ms == nil {
		return func() {}
	}
	ms.mu.Lock()
	ms.activeMCPCalls++
	ms.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			ms.mu.Lock()
			if ms.activeMCPCalls > 0 {
				ms.activeMCPCalls--
			}
			ms.mu.Unlock()
		})
	}
}

func (m *WorkerManager) sessionActivityKeepaliveInterval(sessionID string) time.Duration {
	const defaultInterval = 30 * time.Second
	if m == nil {
		return defaultInterval
	}
	timeout := m.activityTimeout
	m.mu.Lock()
	ms, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if ok {
		ms.mu.Lock()
		if ms.cfg.EngineSpec.ActivityTimeoutS > 0 {
			timeout = time.Duration(ms.cfg.EngineSpec.ActivityTimeoutS) * time.Second
		}
		ms.mu.Unlock()
	}
	if timeout > 0 && timeout/3 < defaultInterval {
		iv := timeout / 3
		if iv < 10*time.Millisecond {
			iv = 10 * time.Millisecond
		}
		return iv
	}
	return defaultInterval
}

type restoredReadCloser struct {
	io.Reader
	orig io.Closer
}

func (r *restoredReadCloser) Close() error {
	if r.orig == nil {
		return nil
	}
	return r.orig.Close()
}

type mcpResponseCapture struct {
	http.ResponseWriter
	status int
	buf    []byte
	limit  int
}

func (c *mcpResponseCapture) WriteHeader(code int) {
	c.status = code
	c.ResponseWriter.WriteHeader(code)
}

func (c *mcpResponseCapture) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	if rem := c.limit - len(c.buf); rem > 0 {
		chunk := p
		if len(chunk) > rem {
			chunk = chunk[:rem]
		}
		c.buf = append(c.buf, chunk...)
	}
	return c.ResponseWriter.Write(p)
}

func writeIPCJSONError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": msg,
		},
	}); err != nil {
		return
	}
}

func isMacroRunAction(argsJSON string) bool {
	trimmed := strings.TrimSpace(argsJSON)
	if trimmed == "" {
		return false
	}
	var a struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal([]byte(trimmed), &a); err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(a.Action), "run")
}

func inspectMCPToolCallRequest(r *http.Request) (toolName, inputPreview, touchedPath, argsJSON string, tooLarge bool) {
	if r.Body == nil {
		return "", "", "", "", false
	}
	origBody := r.Body
	bodyBytes, err := io.ReadAll(io.LimitReader(origBody, mcp.MaxIPCBodyBytes+1))
	r.Body = &restoredReadCloser{
		Reader: io.MultiReader(bytes.NewReader(bodyBytes), origBody),
		orig:   origBody,
	}
	if len(bodyBytes) > mcp.MaxIPCBodyBytes {
		return "", "", "", "", true
	}
	if err != nil || len(bodyBytes) == 0 {
		return "", "", "", "", false
	}
	var rpcReq struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if jerr := json.Unmarshal(bodyBytes, &rpcReq); jerr != nil || rpcReq.Method != "tools/call" {
		return "", "", "", "", false
	}
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if jerr := json.Unmarshal(rpcReq.Params, &params); jerr != nil || strings.TrimSpace(params.Name) == "" {
		return "", "", "", "", false
	}
	name := strings.TrimSpace(params.Name)
	if name == "ace_read" || name == "ace_edit" {
		var pathArg struct {
			Path string `json:"path"`
		}
		if jerr := json.Unmarshal(params.Arguments, &pathArg); jerr == nil {
			touchedPath = strings.TrimSpace(pathArg.Path)
		}
	}
	return name, formatRawJSONPreview(params.Arguments, MaxToolPreviewBytes), touchedPath, string(bytes.TrimSpace(params.Arguments)), false
}

func parseMCPToolCallResponse(raw []byte) (outputPreview string, isErr bool) {
	var rpcResp struct {
		Error  *RPCError `json:"error,omitempty"`
		Result *struct {
			IsError bool `json:"isError,omitempty"`
			Content []struct {
				Type string `json:"type,omitempty"`
				Text string `json:"text,omitempty"`
			} `json:"content,omitempty"`
		} `json:"result,omitempty"`
	}
	if err := json.Unmarshal(raw, &rpcResp); err != nil {
		return procutil.TruncateUTF8Bytes(string(bytes.TrimSpace(raw)), MaxToolPreviewBytes), false
	}
	if rpcResp.Error != nil {
		return procutil.TruncateUTF8Bytes(rpcResp.Error.Message, MaxToolPreviewBytes), true
	}
	if rpcResp.Result == nil {
		return "", false
	}
	var parts []string
	for _, c := range rpcResp.Result.Content {
		if c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	return procutil.TruncateUTF8Bytes(strings.Join(parts, "\n"), MaxToolPreviewBytes), rpcResp.Result.IsError
}

func wrapMCPActivityKeepalive(next http.Handler, mcpSrv *mcp.Server, mgr *WorkerManager) http.Handler {
	if mgr == nil && mcpSrv == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sessionID, conflict := mcp.ExtractIPCSessionID(r)
		if conflict {
			writeIPCJSONError(w, http.StatusForbidden, "forbidden", "conflicting session identifiers")
			return
		}
		if mcpSrv != nil {
			if status := mcpSrv.Authenticate(sessionID, r.Header.Get("Authorization")); status != 0 {
				code := "unauthorized"
				if status == http.StatusForbidden {
					code = "forbidden"
				}
				writeIPCJSONError(w, status, code, "missing or invalid IPC session bearer token")
				return
			}
		}
		if sessionID == "" {
			next.ServeHTTP(w, r)
			return
		}
		toolName, inputPreview, touchedPath, argsJSON, tooLarge := inspectMCPToolCallRequest(r)
		if tooLarge {
			writeIPCJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "IPC request body exceeds limit")
			return
		}
		if mgr == nil {
			next.ServeHTTP(w, r)
			return
		}
		startMS := mgr.clock.Now().UnixMilli()
		endMCP := mgr.beginSessionMCPCall(sessionID)
		defer endMCP()

		mgr.NotifySessionActivity(sessionID)
		stopCh := make(chan struct{})
		doneCh := make(chan struct{})
		interval := mgr.sessionActivityKeepaliveInterval(sessionID)
		go func() {
			defer close(doneCh)
			ticker := mgr.clock.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-stopCh:
					return
				case <-r.Context().Done():
					return
				case <-ticker.C():
					mgr.NotifySessionActivity(sessionID)
				}
			}
		}()
		defer func() {
			close(stopCh)
			<-doneCh
			mgr.NotifySessionActivity(sessionID)
		}()
		if toolName == "" {
			next.ServeHTTP(w, r)
			return
		}
		capW := &mcpResponseCapture{
			ResponseWriter: w,
			limit:          64 * 1024,
		}
		next.ServeHTTP(capW, r)
		if capW.status == http.StatusOK {
			outPreview, isErr := parseMCPToolCallResponse(capW.buf)
			durMS := mgr.clock.Now().UnixMilli() - startMS
			if durMS < 0 {
				durMS = 0
			}
			mgr.RecordMCPToolCall(sessionID, toolName, inputPreview, outPreview, isErr, startMS, durMS)
			if isErr {
				// A failed tool call must never suppress post-tool continuation recovery or
				// stop-verification nudging (e.g. a rejected ace_swarm_post or
				// ace_request_handoff), so clear the terminal self-contained tool marker.
				mgr.SetLastToolName(sessionID, "")
			} else {
				mgr.SetLastToolName(sessionID, toolName)
			}
			if touchedPath != "" {
				mgr.RecordTouchedPath(sessionID, touchedPath)
				if toolName == "ace_read" && !isErr {
					mgr.RecordSkillReadHit(r.Context(), sessionID, touchedPath)
				}
				if toolName == "ace_edit" && !isErr {
					mgr.RecordEditedPath(sessionID, touchedPath)
				}
			}
			if isErr {
				mgr.SetLastToolFailed(sessionID, true)
			} else if toolName == "ace_exec" || toolName == "ace_shell" || (toolName == "ace_macro" && isMacroRunAction(argsJSON)) {
				mgr.SetLastToolFailed(sessionID, false)
			}
		}
	})
}

func wrapPreToolUseActivity(next http.HandlerFunc, mcpSrv *mcp.Server, mgr *WorkerManager) http.HandlerFunc {
	if mgr == nil && mcpSrv == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID, conflict := mcp.ExtractIPCSessionID(r)
		if conflict {
			writeIPCJSONError(w, http.StatusForbidden, "forbidden", "conflicting session identifiers")
			return
		}
		if mcpSrv != nil {
			if status := mcpSrv.Authenticate(sessionID, r.Header.Get("Authorization")); status != 0 {
				code := "unauthorized"
				if status == http.StatusForbidden {
					code = "forbidden"
				}
				writeIPCJSONError(w, status, code, "missing or invalid IPC session bearer token")
				return
			}
		}
		if mgr != nil && sessionID != "" {
			mgr.NotifySessionActivity(sessionID)
			defer mgr.NotifySessionActivity(sessionID)
		}
		next(w, r)
	}
}

const maxPreToolUseDenialsPerToolPerTurn = 3

func inspectPreToolUseRequest(r *http.Request) (acpSID, toolName string, tooLarge bool) {
	if r.Body == nil {
		return "", "", false
	}
	origBody := r.Body
	bodyBytes, err := io.ReadAll(io.LimitReader(origBody, maxHookBodyBytes+1))
	r.Body = &restoredReadCloser{
		Reader: io.MultiReader(bytes.NewReader(bodyBytes), origBody),
		orig:   origBody,
	}
	var maxErr *http.MaxBytesError
	if len(bodyBytes) > maxHookBodyBytes || errors.As(err, &maxErr) {
		return "", "", true
	}
	if err != nil || len(bodyBytes) == 0 {
		return "", "", false
	}
	var req PreToolUseRequest
	if jerr := json.Unmarshal(bodyBytes, &req); jerr != nil {
		return "", "", false
	}
	return req.effectiveACPSessionID(), req.effectiveToolName(), false
}

func wrapPreToolUseRecorder(next http.HandlerFunc, mgr *WorkerManager) http.HandlerFunc {
	if mgr == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		acpSID, toolName, tooLarge := inspectPreToolUseRequest(r)
		if tooLarge {
			writeIPCJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "IPC request body exceeds limit")
			return
		}
		capW := &mcpResponseCapture{
			ResponseWriter: w,
			limit:          64 * 1024,
		}
		next(capW, r)
		if capW.status != http.StatusOK || len(capW.buf) == 0 {
			return
		}
		var dec PreToolUseDecision
		if err := json.Unmarshal(capW.buf, &dec); err != nil || dec.Decision != "deny" {
			return
		}
		headerSID, _ := mcp.ExtractIPCSessionID(r)
		targetSID := resolveIPCSessionID(headerSID, acpSID, mgr.ResolveACPSessionID)
		if targetSID == "" {
			return
		}
		if targetSID != headerSID {
			mgr.NotifySessionActivity(targetSID)
		}
		mgr.recordPreToolUseDenial(r.Context(), targetSID, toolName, dec.Reason)
	}
}

func (m *WorkerManager) recordPreToolUseDenial(ctx context.Context, sessionID, toolName, rawReason string) {
	if m == nil || m.store == nil {
		return
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	tool := strings.TrimSpace(toolName)
	if tool == "" {
		tool = "unknown"
	}

	m.mu.Lock()
	ms, ok := m.sessions[sid]
	m.mu.Unlock()
	if !ok || ms == nil {
		return
	}

	ms.steerMu.Lock()
	steerTurnSeq := ms.turnSeq
	ms.steerMu.Unlock()

	ms.mu.Lock()
	if ms.cfg.Ephemeral {
		ms.mu.Unlock()
		return
	}
	curTurn := 0
	if ms.activeTurn != nil && ms.activeTurn.turnSeq > 0 {
		curTurn = ms.activeTurn.turnSeq
	} else if steerTurnSeq > 0 {
		curTurn = steerTurnSeq
	}
	if curTurn <= 0 {
		curTurn = 1
	}
	worktreePath := ms.cfg.WorktreePath
	if ms.preToolDenyTurn != curTurn {
		ms.preToolDenyTurn = curTurn
		ms.preToolDenyCounts = make(map[string]int)
	}
	if ms.preToolDenyCounts == nil {
		ms.preToolDenyCounts = make(map[string]int)
	}
	if ms.preToolDenyCounts[tool] >= maxPreToolUseDenialsPerToolPerTurn {
		ms.mu.Unlock()
		return
	}
	ms.preToolDenyCounts[tool]++
	ms.mu.Unlock()

	sanitizedReason := sanitizeACPToolPreview(rawReason, worktreePath)
	payloadBytes, err := json.Marshal(struct {
		Source       string `json:"source"`
		Tool         string `json:"tool"`
		Category     string `json:"category"`
		ErrorPreview string `json:"error_preview"`
		TurnSeq      int    `json:"turn_seq"`
		WorktreePath string `json:"worktree_path"`
	}{
		Source:       "pre_tool_use",
		Tool:         tool,
		Category:     "policy_denied",
		ErrorPreview: sanitizedReason,
		TurnSeq:      curTurn,
		WorktreePath: worktreePath,
	})
	if err != nil {
		log.Printf("acp: marshal pre_tool_use tool_failure payload for session %s tool %s: %v", sid, tool, err)
		return
	}
	payloadStr := string(payloadBytes)
	summary := procutil.TruncateUTF8Bytes(fmt.Sprintf("pre_tool_use denied %s", tool), db.MaxEventSummaryBytes)
	nowUnix := time.Now().Unix()
	if m.clock != nil {
		nowUnix = m.clock.Now().Unix()
	}
	seq, err := m.store.InsertEvent(ctx, db.EventRecord{
		SessionID:         sid,
		TurnSeq:           curTurn,
		Layer:             2,
		Kind:              "tool_failure",
		SummaryText:       summary,
		ErrorOrCmdExcerpt: sanitizedReason,
		PayloadJSON:       &payloadStr,
		CreatedAt:         nowUnix,
	})
	if err != nil {
		if !errors.Is(err, db.ErrSessionNotFound) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			log.Printf("acp: insert pre_tool_use tool_failure event for session %s tool %s: %v", sid, tool, err)
		}
		return
	}
	if m.bus != nil {
		m.bus.Publish(notify.Event{
			Seq:       seq,
			SessionID: sid,
			TurnSeq:   curTurn,
			Layer:     2,
			Kind:      "tool_failure",
			Summary:   summary,
			Payload:   payloadStr,
			CreatedAt: nowUnix,
		})
	}
}

func (m *WorkerManager) populatePersistedACPRef(cfg *SessionConfig) {
	if m == nil || m.store == nil || cfg == nil || cfg.Ephemeral || strings.TrimSpace(cfg.ACPSessionRef) != "" {
		return
	}
	// Never hydrate a persisted provider session ref for an engine that cannot
	// resume via session/load: loading a foreign provider session id surfaces as
	// a repeated "session/load -32002" (session not found) error loop.
	if !cfg.EngineSpec.SupportsSessionLoad {
		return
	}
	m.mu.Lock()
	existing, alreadyTracked := m.sessions[cfg.SessionID]
	if alreadyTracked && existing != nil {
		existing.mu.Lock()
		alreadyTracked = existing.replanTracker != nil
		existing.mu.Unlock()
	}
	m.mu.Unlock()
	if alreadyTracked {
		return
	}
	var dbEngineID, dbModelID string
	var ref sql.NullString
	if err := m.store.Reader().QueryRowContext(context.Background(),
		`SELECT COALESCE(engine_id, ''), COALESCE(model_id, ''), acp_session_ref FROM sessions WHERE id = ?;`, cfg.SessionID,
	).Scan(&dbEngineID, &dbModelID, &ref); err == nil && ref.Valid && strings.TrimSpace(ref.String) != "" {
		// Only reuse the persisted provider session ref when the stored session
		// belongs to the same engine and model; an engine or model switch/escalation
		// (for example switching from an HTTP driver to an acp_stdio driver or
		// changing models on the same engine) must start from a fresh provider session.
		sameEngine := strings.TrimSpace(dbEngineID) != "" && strings.TrimSpace(dbEngineID) == strings.TrimSpace(cfg.EngineID)
		dbModel := strings.TrimSpace(dbModelID)
		cfgModel := strings.TrimSpace(cfg.ModelID)
		modelMismatch := dbModel != "" && cfgModel != "" && dbModel != cfgModel
		if sameEngine && !modelMismatch {
			cfg.ACPSessionRef = strings.TrimSpace(ref.String)
		}
	}
}

// SessionSkillsAddDirForDialect returns the session-scoped --add-dir path and its nested
// skills mount directory for runtimeDir, sessionID, and dialect skillsRelDir.
// When skillsRelDir is empty, it falls back to ".agents/skills".
func SessionSkillsAddDirForDialect(runtimeDir, sessionID, skillsRelDir string) (addDir, skillsDir string) {
	rt := strings.TrimSpace(runtimeDir)
	sid := strings.TrimSpace(sessionID)
	if rt == "" || sid == "" {
		return "", ""
	}
	addDir = filepath.Join(rt, "add-dirs", SanitizeSessionID(sid))
	rel := strings.TrimSpace(skillsRelDir)
	if rel == "" {
		skillsDir = filepath.Join(addDir, ".agents", "skills")
	} else {
		skillsDir = filepath.Join(addDir, filepath.FromSlash(rel))
	}
	return addDir, skillsDir
}

// SessionSkillsAddDir returns the session-scoped --add-dir path and its nested
// .agents/skills mount directory for runtimeDir and sessionID.
func SessionSkillsAddDir(runtimeDir, sessionID string) (addDir, skillsMountDir string) {
	return SessionSkillsAddDirForDialect(runtimeDir, sessionID, "")
}

func resolveSessionSkillsMountDir(cfg SessionConfig) string {
	if mount := strings.TrimSpace(cfg.PolicyContext.SkillsMountDir); mount != "" {
		return mount
	}
	skillsRelDir := strings.TrimSpace(cfg.EngineSpec.EffectiveACPDialect().SkillsRelDir)
	if addDir := strings.TrimSpace(cfg.SkillsAddDir); addDir != "" {
		if skillsRelDir == "" {
			return filepath.Join(addDir, ".agents", "skills")
		}
		return filepath.Join(addDir, filepath.FromSlash(skillsRelDir))
	}
	if !cfg.DisableAllTools && strings.TrimSpace(cfg.RuntimeDir) != "" && strings.TrimSpace(cfg.SessionID) != "" {
		_, mount := SessionSkillsAddDirForDialect(cfg.RuntimeDir, cfg.SessionID, skillsRelDir)
		return mount
	}
	return ""
}

func normalizeSessionConfig(cfg SessionConfig) SessionConfig {
	if cfg.Mode == "" {
		cfg.Mode = "act"
	}
	cfg.Effort = strings.TrimSpace(cfg.Effort)
	cfg.FlowRunID = strings.TrimSpace(cfg.FlowRunID)
	cfg.FlowNodeID = strings.TrimSpace(cfg.FlowNodeID)
	cfg.AgentLanguage = strings.TrimSpace(cfg.AgentLanguage)
	cfg.UILanguage = strings.TrimSpace(cfg.UILanguage)
	cfg.SkillsAddDir = strings.TrimSpace(cfg.SkillsAddDir)
	cfg.KnowledgeDir = strings.TrimSpace(cfg.KnowledgeDir)
	cfg.VendorSkillsDir = strings.TrimSpace(cfg.VendorSkillsDir)
	cfg.SubprocessLane = normalizeSubprocessLane(cfg.SubprocessLane)
	if cfg.SubprocessLane == SubprocessLaneMain && cfg.Visibility != nil && cfg.Visibility.IsSideSession {
		// Read-only side sessions always run in their own dedicated 1-slot lane so they
		// never compete with main-lane chat turns.
		cfg.SubprocessLane = SubprocessLaneSideSession
	}
	if cfg.Visibility != nil {
		v := *cfg.Visibility
		cfg.Visibility = &v
		// Flow and swarm workers are nested agents; they must never run at depth 0
		// or they would consume root-level subprocess slots.
		if cfg.SubprocessDepth <= 0 && (cfg.Visibility.IsFlowWorker || cfg.Visibility.IsSwarmWorker) {
			cfg.SubprocessDepth = 1
		}
	}
	if cfg.SteerDir == "" && cfg.RuntimeDir != "" {
		cfg.SteerDir = filepath.Join(cfg.RuntimeDir, "steer")
	}
	if !cfg.DisableAllTools && cfg.SkillsAddDir == "" && strings.TrimSpace(cfg.RuntimeDir) != "" && strings.TrimSpace(cfg.SessionID) != "" {
		cfg.SkillsAddDir, _ = SessionSkillsAddDirForDialect(cfg.RuntimeDir, cfg.SessionID, cfg.EngineSpec.EffectiveACPDialect().SkillsRelDir)
	}
	if cfg.ACECommand == "" {
		cfg.ACECommand = "ace-lab"
	}
	if cfg.HookBinary == "" {
		cfg.HookBinary = cfg.ACECommand
	}
	if len(cfg.Fallbacks) > 0 {
		cleaned := make([]FallbackCandidate, 0, min(len(cfg.Fallbacks), config.MaxFeatureModelFallbacks))
		for _, fb := range cfg.Fallbacks {
			eng := strings.TrimSpace(fb.EngineID)
			mod := strings.TrimSpace(fb.ModelID)
			if eng == "" || mod == "" {
				continue
			}
			fb.EngineID = eng
			fb.ModelID = mod
			fb.Effort = strings.TrimSpace(fb.Effort)
			cleaned = append(cleaned, fb)
			if len(cleaned) >= config.MaxFeatureModelFallbacks {
				break
			}
		}
		cfg.Fallbacks = cleaned
	} else {
		cfg.Fallbacks = nil
	}
	return cfg
}

func applyFallbackCandidate(base SessionConfig, fb FallbackCandidate, remaining []FallbackCandidate) SessionConfig {
	next := base
	next.EngineID = strings.TrimSpace(fb.EngineID)
	next.EngineSpec = fb.EngineSpec
	next.ModelID = strings.TrimSpace(fb.ModelID)
	next.Effort = strings.TrimSpace(fb.Effort)
	next.ACPSessionRef = ""
	if fb.Profile.ProfileID != "" || fb.Profile.EditStrategy.Mode != "" {
		next.Profile = fb.Profile
	}
	forceReadOnly := base.Profile.EditStrategy.Mode == "read_only" || base.PolicyContext.EditStrategyMode == "read_only"
	if forceReadOnly {
		next.Profile.EditStrategy.Mode = "read_only"
		next.Profile.EditStrategy.MaxSingleEditLines = 0
		next.PolicyContext.EditStrategyMode = "read_only"
		next.PolicyContext.BlockShellFileMutation = true
	} else if next.Profile.EditStrategy.Mode != "" {
		next.PolicyContext.EditStrategyMode = next.Profile.EditStrategy.Mode
		next.PolicyContext.BlockShellFileMutation = next.Profile.EditStrategy.BlockShellFileMutation
	}
	if strings.TrimSpace(fb.StaticPrefix) != "" {
		next.StaticPrefix = fb.StaticPrefix
	} else if strings.TrimSpace(base.StaticPrefix) == strings.TrimSpace(base.Profile.PromptOverlay.StaticPrefixAddendum) {
		next.StaticPrefix = strings.TrimSpace(next.Profile.PromptOverlay.StaticPrefixAddendum)
	} else if strings.TrimSpace(base.StaticPrefix) == strings.TrimSpace(ComposeTopLevelFrozenPrefix(base.Profile.PromptOverlay.StaticPrefixAddendum, base.Profile)) {
		// Top-level sessions compose the frozen Layer A prefix with the canonical
		// orchestration routing instructions; recompose it for the candidate profile so a
		// fallback candidate applies its own StaticPrefixAddendum plus base instructions.
		next.StaticPrefix = strings.TrimSpace(ComposeTopLevelFrozenPrefix(next.Profile.PromptOverlay.StaticPrefixAddendum, next.Profile))
	}
	if base.Visibility != nil {
		v := *base.Visibility
		v.Profile = next.Profile
		next.Visibility = &v
	}
	if !next.DisableAllTools && strings.TrimSpace(next.RuntimeDir) != "" && strings.TrimSpace(next.SessionID) != "" {
		next.SkillsAddDir, _ = SessionSkillsAddDirForDialect(next.RuntimeDir, next.SessionID, next.EngineSpec.EffectiveACPDialect().SkillsRelDir)
	}
	if len(remaining) > 0 {
		next.Fallbacks = append([]FallbackCandidate(nil), remaining...)
	} else {
		next.Fallbacks = nil
	}
	return normalizeSessionConfig(next)
}

func buildTurnCandidates(primary SessionConfig) []SessionConfig {
	out := make([]SessionConfig, 0, 1+len(primary.Fallbacks))
	out = append(out, primary)
	for i, fb := range primary.Fallbacks {
		if i >= config.MaxFeatureModelFallbacks {
			break
		}
		out = append(out, applyFallbackCandidate(primary, fb, nil))
	}
	return out
}

func (m *WorkerManager) getSkillHitHook() SkillHitHook {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	hook := m.skillHitHook
	m.mu.Unlock()
	return hook
}

func (m *WorkerManager) sessionIPCToken(sessionID string) (string, bool) {
	ms, err := m.getSession(sessionID)
	if err != nil {
		return "", false
	}
	ms.mu.Lock()
	tok := strings.TrimSpace(ms.cfg.IPCToken)
	ms.mu.Unlock()
	if tok == "" {
		return "", false
	}
	return tok, true
}

// RecordSkillReadHit extracts <slug> when rawPath falls under <SkillsMountDir>/<slug>/,
// <KnowledgeDir>/skills/<slug>/, or <VendorSkillsDir>/<slug>/ and invokes SkillHitHook.
func (m *WorkerManager) RecordSkillReadHit(ctx context.Context, sessionID, rawPath string) {
	if m == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(rawPath) == "" {
		return
	}
	hook := m.getSkillHitHook()
	if hook == nil {
		return
	}
	ms, err := m.getSession(sessionID)
	if err != nil {
		return
	}
	m.mu.Lock()
	mgrKnowDir := m.knowledgeDir
	mgrVendorDir := m.vendorSkillsDir
	m.mu.Unlock()

	ms.mu.Lock()
	cfg := ms.cfg
	ms.mu.Unlock()

	targetPath := strings.TrimSpace(rawPath)
	if !filepath.IsAbs(targetPath) && strings.TrimSpace(cfg.WorktreePath) != "" {
		targetPath = filepath.Join(strings.TrimSpace(cfg.WorktreePath), targetPath)
	}

	skillsMountDir := resolveSessionSkillsMountDir(cfg)
	knowDir := strings.TrimSpace(cfg.KnowledgeDir)
	if knowDir == "" {
		knowDir = strings.TrimSpace(mgrKnowDir)
	}
	vendorDir := strings.TrimSpace(cfg.VendorSkillsDir)
	if vendorDir == "" {
		vendorDir = strings.TrimSpace(mgrVendorDir)
	}
	if vendorDir == "" && knowDir != "" {
		vendorDir = filepath.Join(knowDir, "vendor-skills")
	}

	var roots []string
	if skillsMountDir != "" {
		roots = append(roots, skillsMountDir)
	}
	if knowDir != "" {
		roots = append(roots, filepath.Join(knowDir, "skills"))
	}
	if vendorDir != "" {
		roots = append(roots, vendorDir)
	}

	var slug string
	for _, root := range roots {
		if s, ok := extractSkillSlugUnderDir(root, targetPath, false); ok {
			slug = s
			break
		}
	}
	if slug == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var projectID string
	if cfg.PolicyContext.PrimaryProjectID != nil {
		projectID = strings.TrimSpace(*cfg.PolicyContext.PrimaryProjectID)
	}
	hook(ctx, cfg.SessionID, projectID, slug)
}

func normalizeWorktreeRelPath(worktreePath, rawPath string) (string, bool) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return "", false
	}
	var rel string
	if filepath.IsAbs(trimmed) {
		wt := strings.TrimSpace(worktreePath)
		if wt == "" {
			return "", false
		}
		r, err := filepath.Rel(filepath.Clean(wt), filepath.Clean(trimmed))
		if err != nil {
			return "", false
		}
		rel = filepath.ToSlash(r)
	} else {
		rel = filepath.ToSlash(filepath.Clean(trimmed))
	}
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return "", false
	}
	return rel, true
}

// RecordTouchedPath normalizes rawPath relative to sessionID's worktree and records it
// for Tier 1 paths:-gated KnowledgeRules evaluation on the next turn.
func (m *WorkerManager) RecordTouchedPath(sessionID, rawPath string) {
	if m == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(rawPath) == "" {
		return
	}
	m.mu.Lock()
	ms, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok || ms == nil {
		return
	}
	ms.mu.Lock()
	if rel, ok := normalizeWorktreeRelPath(ms.cfg.WorktreePath, rawPath); ok {
		if ms.pendingTouchedPaths == nil {
			ms.pendingTouchedPaths = make(map[string]struct{})
		}
		ms.pendingTouchedPaths[rel] = struct{}{}
	}
	ms.mu.Unlock()
}

// RecordEditedPath records rawPath as a dirty modified file on sessionID for stop-verification checks.
func (m *WorkerManager) RecordEditedPath(sessionID, rawPath string) {
	if m == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(rawPath) == "" {
		return
	}
	ms, err := m.getSession(sessionID)
	if err != nil {
		return
	}
	ms.mu.Lock()
	wt := ms.cfg.WorktreePath
	ms.mu.Unlock()

	rel, ok := normalizeWorktreeRelPath(wt, rawPath)
	if !ok && strings.TrimSpace(wt) == "" {
		cleaned := filepath.ToSlash(filepath.Clean(strings.TrimSpace(rawPath)))
		if cleaned != "" && cleaned != "." && cleaned != ".." && !strings.HasPrefix(cleaned, "../") {
			rel = cleaned
			ok = true
		}
	}
	if ok {
		ms.recordDirtyEditedPath(rel)
	}
}

// ClearDirtyEditedPaths clears tracked dirty modified paths for sessionID.
func (m *WorkerManager) ClearDirtyEditedPaths(sessionID string) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	ms, err := m.getSession(sessionID)
	if err != nil {
		return
	}
	ms.clearDirtyEditedPaths()
}

// SetLastToolFailed updates whether the most recent tool/verification invocation failed on sessionID.
func (m *WorkerManager) SetLastToolFailed(sessionID string, failed bool) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	ms, err := m.getSession(sessionID)
	if err != nil {
		return
	}
	ms.setLastToolFailed(failed)
}

// LastToolFailed reports whether the last tracked tool/verification invocation failed on sessionID.
func (m *WorkerManager) LastToolFailed(sessionID string) bool {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	ms, err := m.getSession(sessionID)
	if err != nil {
		return false
	}
	return ms.isLastToolFailed()
}

// SessionBaselineEffort returns the baseline reasoning effort recorded for sessionID.
func (m *WorkerManager) SessionBaselineEffort(sessionID string) string {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return ""
	}
	ms, err := m.getSession(sessionID)
	if err != nil {
		return ""
	}
	return ms.getBaselineEffort()
}

// SetSessionBaselineEffort updates the baseline reasoning effort recorded for sessionID.
func (m *WorkerManager) SetSessionBaselineEffort(sessionID, effort string) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	ms, err := m.getSession(sessionID)
	if err != nil {
		return
	}
	ms.setBaselineEffort(effort)
}

// CurrentSessionEffort returns the live reasoning effort reported by the session's active
// EffortInspector driver when an active provider session is attached (authoritative,
// including "" on fixed-effort models), falling back to the configured or baseline effort
// only when no active provider session/inspector is attached.
func (m *WorkerManager) CurrentSessionEffort(sessionID string) string {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return ""
	}
	ms, err := m.getSession(sessionID)
	if err != nil {
		return ""
	}
	ms.mu.Lock()
	drv := ms.driver
	acpSID := ms.acpSessionID
	cfgEffort := strings.TrimSpace(ms.cfg.Effort)
	baseEffort := strings.TrimSpace(ms.baselineEffort)
	ms.mu.Unlock()
	if drv != nil && strings.TrimSpace(acpSID) != "" {
		if ei, ok := drv.(EffortInspector); ok {
			return strings.TrimSpace(ei.CurrentEffort(acpSID))
		}
	}
	if cfgEffort != "" {
		return cfgEffort
	}
	return baseEffort
}

// ShouldNudgeStopVerification reports whether a stop-hook verification nudge should fire
// for sessionID. It returns (false, "") immediately when the manager was constructed with
// learning.stop_verify_nudge_enabled disabled, and otherwise atomically enforces a 1-shot
// guard per turn so at most one nudge can fire during any given turn.
func (m *WorkerManager) ShouldNudgeStopVerification(sessionID string) (nudge bool, reason string) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return false, ""
	}
	if !m.stopVerifyNudgeEnabled {
		return false, ""
	}
	ms, err := m.getSession(sessionID)
	if err != nil {
		return false, ""
	}
	ms.steerMu.Lock()
	steerTurnSeq := ms.turnSeq
	ms.steerMu.Unlock()

	ms.mu.Lock()
	defer ms.mu.Unlock()

	if ms.cfg.DisableAllTools {
		return false, ""
	}
	if isTerminalSelfContainedTool(ms.lastToolName) {
		return false, ""
	}
	if strings.TrimSpace(ms.cfg.Mode) != "act" ||
		(strings.TrimSpace(ms.cfg.PolicyContext.Mode) != "" && strings.TrimSpace(ms.cfg.PolicyContext.Mode) != "act") {
		return false, ""
	}
	if strings.TrimSpace(ms.cfg.PolicyContext.EditStrategyMode) == "read_only" ||
		strings.TrimSpace(ms.cfg.Profile.EditStrategy.Mode) == "read_only" {
		return false, ""
	}

	hasModified := len(ms.dirtyEditedPaths) > 0
	if !hasModified && ms.activeTurn != nil {
		for _, tc := range ms.activeTurn.tools {
			if (tc.Kind == "edit" && tc.Status != "failed") || strings.TrimSpace(tc.DiffPath) != "" {
				hasModified = true
				break
			}
		}
	}
	if !hasModified {
		return false, ""
	}

	lastFailed := ms.lastToolFailed
	replanReq := ms.cfg.PolicyContext.ReplanRequired
	if !lastFailed && !replanReq {
		return false, ""
	}

	curTurnSeq := int64(0)
	if ms.activeTurn != nil && ms.activeTurn.turnSeq > 0 {
		curTurnSeq = int64(ms.activeTurn.turnSeq)
	} else if steerTurnSeq > 0 {
		curTurnSeq = int64(steerTurnSeq)
	}
	if curTurnSeq <= 0 {
		curTurnSeq = 1
	}
	if ms.stopNudgeFiredTurn == curTurnSeq {
		return false, ""
	}
	ms.stopNudgeFiredTurn = curTurnSeq

	switch {
	case replanReq && lastFailed:
		return true, "Files were edited while replan is required and the last verification/tool failed; verify your changes and resolve errors before finishing."
	case replanReq:
		return true, "Files were edited while replan is required; output a revised plan and verify your changes before finishing."
	default:
		return true, "Files were edited and the last tool/verification failed; run verification to confirm your changes pass before finishing."
	}
}

func (m *WorkerManager) registerSessionLocked(cfg SessionConfig) *managedSession {
	if existing, ok := m.sessions[cfg.SessionID]; ok {
		m.nextRegGen++
		existing.mu.Lock()
		existing.regGen = m.nextRegGen
		if existing.driver == nil {
			engineChanged := existing.cfg.EngineID != "" && cfg.EngineID != "" && existing.cfg.EngineID != cfg.EngineID
			modelChanged := existing.cfg.ModelID != "" && cfg.ModelID != "" && existing.cfg.ModelID != cfg.ModelID
			if engineChanged || modelChanged {
				existing.acpSessionID = ""
				existing.frozenPrefixSHA256 = ""
			}
			if !engineChanged && !modelChanged && existing.acpSessionID == "" && strings.TrimSpace(cfg.ACPSessionRef) != "" {
				existing.acpSessionID = strings.TrimSpace(cfg.ACPSessionRef)
			}
		}
		preservedPrefix := existing.cfg.StaticPrefix
		prevEffort := strings.TrimSpace(existing.cfg.Effort)
		hasActiveOrResumable := existing.acpSessionID != ""
		wasPlaceholder := existing.replanTracker == nil
		existing.cfg = cfg
		prevLang := strings.TrimSpace(existing.lastAgentLanguage)
		nextLang := strings.TrimSpace(cfg.AgentLanguage)
		prevUILang := strings.TrimSpace(existing.lastUILanguage)
		nextUILang := strings.TrimSpace(cfg.UILanguage)
		if hasActiveOrResumable && !wasPlaceholder {
			existing.cfg.StaticPrefix = preservedPrefix
			if (prevLang == "en" || prevLang == "ja") && (nextLang == "" || nextLang == "default") {
				existing.pendingDeltas = append(existing.pendingDeltas, "Agent response language preference cleared; follow user prompt context.")
			}
			if nextLang == "" || nextLang == "default" {
				if (prevUILang == "en" || prevUILang == "ja") && (nextUILang == "" || nextUILang == "auto") {
					existing.pendingDeltas = append(existing.pendingDeltas, "UI title language preference cleared; follow user prompt context.")
				}
			}
		} else {
			existing.knowledgeTracker = knowledge.NewSessionKnowledgeTracker(cfg.KnowledgeRules, cfg.Profile.ContextPolicy.MaxActiveSkills)
		}
		if wasPlaceholder {
			existing.replanTracker = NewReplanTracker(cfg.Profile.WorkflowPolicy.MaxSameErrorBeforeReplan)
			existing.lastMode = cfg.Mode
			existing.lastUnattended = cfg.UnattendedMode
			existing.baselineEffort = cfg.Effort
		} else if cfg.Effort != "" && (existing.baselineEffort == "" || cfg.Effort != prevEffort) {
			existing.baselineEffort = cfg.Effort
		}
		existing.lastAgentLanguage = nextLang
		existing.lastUILanguage = nextUILang
		if existing.pendingTouchedPaths == nil {
			existing.pendingTouchedPaths = make(map[string]struct{})
		}
		if existing.dirtyEditedPaths == nil {
			existing.dirtyEditedPaths = make(map[string]struct{})
		}
		existing.mu.Unlock()
		if cfg.Ephemeral {
			m.ephemeralSessions.Store(cfg.SessionID, struct{}{})
		} else {
			m.ephemeralSessions.Delete(cfg.SessionID)
		}
		return existing
	}
	m.nextRegGen++
	ms := &managedSession{
		cfg:                 cfg,
		acpSessionID:        strings.TrimSpace(cfg.ACPSessionRef),
		lastMode:            cfg.Mode,
		lastUnattended:      cfg.UnattendedMode,
		lastAgentLanguage:   strings.TrimSpace(cfg.AgentLanguage),
		lastUILanguage:      strings.TrimSpace(cfg.UILanguage),
		baselineEffort:      cfg.Effort,
		regGen:              m.nextRegGen,
		knowledgeTracker:    knowledge.NewSessionKnowledgeTracker(cfg.KnowledgeRules, cfg.Profile.ContextPolicy.MaxActiveSkills),
		replanTracker:       NewReplanTracker(cfg.Profile.WorkflowPolicy.MaxSameErrorBeforeReplan),
		pendingTouchedPaths: make(map[string]struct{}),
		dirtyEditedPaths:    make(map[string]struct{}),
	}
	m.sessions[cfg.SessionID] = ms
	if cfg.Ephemeral {
		m.ephemeralSessions.Store(cfg.SessionID, struct{}{})
	} else {
		m.ephemeralSessions.Delete(cfg.SessionID)
	}
	return ms
}

// turnControllerFor returns the TurnController governing the session's running turn,
// creating a config-derived one when the session has none yet (a PreToolUse hook lookup
// outside an active turn). It returns nil when no per-turn step budget, soft deadline, or
// wrap-up gate applies to the session, so the hook stays off for unconstrained sessions.
func (m *WorkerManager) turnControllerFor(ms *managedSession, cfg SessionConfig, maxSteps int, deadline time.Time, wrapUpMargin time.Duration) *TurnController {
	if ms == nil {
		return nil
	}
	ms.mu.Lock()
	ctl := ms.turnCtl
	if ctl == nil {
		if maxSteps <= 0 {
			maxSteps = cfg.MaxToolSteps
		}
		ctl = NewTurnController(TurnBudget{
			MaxToolSteps:  maxSteps,
			Deadline:      deadline,
			WrapUpMargin:  wrapUpMargin,
			IsSwarmWorker: cfg.Visibility != nil && cfg.Visibility.IsSwarmWorker,
			Now:           m.clock.Now,
		})
		ms.turnCtl = ctl
	}
	ms.mu.Unlock()
	if !ctl.BudgetActive() {
		return nil
	}
	return ctl
}

// PreToolUsePolicyLookup returns the effective PreToolUsePolicy for sessionID,
// combining EngineSpec.NativeShellDenyFatal || Profile.ToolPreset.NativeShellDenyFatal,
// DisableAllTools, SkillsMountDir/OnSkillRead skill-hit callback, and registered MCP allowlists.
func (m *WorkerManager) PreToolUsePolicyLookup(sessionID string) (PreToolUsePolicy, bool) {
	ms, err := m.getSession(sessionID)
	if err != nil {
		return PreToolUsePolicy{}, false
	}
	ms.mu.Lock()
	cfg := ms.cfg
	turnMaxToolSteps := ms.turnMaxToolSteps
	turnDeadline := ms.turnDeadline
	turnWrapUpMargin := ms.turnWrapUpMargin
	ms.mu.Unlock()
	// The per-turn wrap-up margin override wins over the session-configured margin.
	wrapUpMargin := turnWrapUpMargin
	if wrapUpMargin <= 0 {
		wrapUpMargin = cfg.WrapUpMargin
	}

	toolNames := m.toolNamesForConfig(cfg)
	allowedNames := make(map[string]bool, len(toolNames))
	for _, n := range toolNames {
		allowedNames[strings.ToLower(strings.TrimSpace(n))] = true
	}
	// Swarm worker sessions register the isolated built-in swarm MCP server instead of the
	// default "ace" server, so the PreToolUse allowlist must follow the session visibility.
	builtinServer := DefaultMCPServerName
	if cfg.Visibility != nil && cfg.Visibility.IsSwarmWorker {
		builtinServer = SwarmMCPServerName
	}
	allowedServers := map[string]bool{
		strings.ToLower(builtinServer): true,
	}
	var prefixes []string
	for _, srv := range cfg.ExtraMCPServers {
		name := strings.ToLower(strings.TrimSpace(srv.Name))
		if name != "" {
			allowedServers[name] = true
			prefixes = append(prefixes, name+"_", "mcp__"+name+"__")
		}
	}

	skillsMountDir := resolveSessionSkillsMountDir(cfg)
	var onSkillRead func(string)
	if hook := m.getSkillHitHook(); hook != nil {
		sid := cfg.SessionID
		var projectID string
		if cfg.PolicyContext.PrimaryProjectID != nil {
			projectID = strings.TrimSpace(*cfg.PolicyContext.PrimaryProjectID)
		}
		onSkillRead = func(slug string) {
			hook(context.Background(), sid, projectID, slug)
		}
	}

	// Swarm worker sessions get a per-turn tool step budget and a soft-deadline wrap-up
	// gate owned by the session's TurnController — the same implementation the
	// in-process openai_http tool loop uses. The per-turn override
	// (TurnRequest.MaxToolStepsOverride) wins over cfg.MaxToolSteps, and the board-posting
	// tools stay exempt so a member can still publish verified findings and conclude.
	var checkBudget func(toolName string) (bool, string)
	if ctl := m.turnControllerFor(ms, cfg, turnMaxToolSteps, turnDeadline, wrapUpMargin); ctl != nil {
		checkBudget = func(toolName string) (bool, string) {
			allowed, reason := ctl.CheckToolStep(toolName)
			ms.mu.Lock()
			ms.turnToolSteps = ctl.ToolSteps()
			ms.mu.Unlock()
			if notices := ctl.TakeNotices(); len(notices) > 0 {
				log.Printf("acp: session %s tool budget notice: %s", cfg.SessionID, strings.Join(notices, " | "))
			}
			return allowed, reason
		}
	}

	return PreToolUsePolicy{
		Session:              cfg.PolicyContext,
		NativeShellDenyFatal: cfg.EngineSpec.NativeShellDenyFatal || cfg.Profile.ToolPreset.NativeShellDenyFatal,
		DisableNativeTools:   cfg.Profile.EnginePassthrough.DisableNativeTools,
		DisableAllTools:      cfg.DisableAllTools,
		SkillsMountDir:       skillsMountDir,
		OnSkillRead:          onSkillRead,
		AllowedToolNames:     allowedNames,
		AllowedToolPrefixes:  prefixes,
		AllowedMCPServers:    allowedServers,
		DenySubagent:         cfg.Visibility != nil && (cfg.Visibility.IsFlowWorker || cfg.Visibility.IsSwarmWorker),
		DenyNativeWebSearch:  m.denyNativeWebSearch,
		CheckToolStepBudget:  checkBudget,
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

// UpdateSessionEffort updates the configured effort for sessionID and, if an idle warm
// worker implementing EffortUpdater is active, applies the change live without restarting it.
// When an idle live EffortUpdater is attached, configured and baseline effort are committed
// only after SetEffort succeeds.
func (m *WorkerManager) UpdateSessionEffort(ctx context.Context, sessionID, effort string) error {
	effort = strings.TrimSpace(effort)
	m.mu.Lock()
	ms, ok := m.sessions[sessionID]
	if !ok || ms == nil {
		m.mu.Unlock()
		return nil
	}
	ms.mu.Lock()
	drv := ms.driver
	cfg := ms.cfg
	providerSID := ms.acpSessionID
	running := ms.running
	regGen := ms.regGen
	eu, isUpdater := drv.(EffortUpdater)
	if drv == nil || running || providerSID == "" || effort == "" || !isUpdater {
		ms.cfg.Effort = effort
		if effort == "" || effortLadderIndex(effort) >= 0 {
			ms.baselineEffort = effort
		}
		ms.mu.Unlock()
		m.mu.Unlock()
		return nil
	}
	ms.mu.Unlock()
	m.driverPins[drv]++
	m.mu.Unlock()

	defer func() {
		var closeDrv bool
		m.mu.Lock()
		if n := m.driverPins[drv] - 1; n <= 0 {
			delete(m.driverPins, drv)
		} else {
			m.driverPins[drv] = n
		}
		refs, anyRunning := m.syncDriverRefsLocked(drv)
		if refs == 0 && !anyRunning {
			closeDrv = true
		}
		m.mu.Unlock()
		if closeDrv {
			drv.Close()
			if !isInProcessHTTP(drv, cfg) {
				m.publishWorkersUpdated()
			}
		}
	}()

	if err := eu.SetEffort(ctx, providerSID, effort); err != nil {
		return err
	}
	ms.mu.Lock()
	if ms.regGen == regGen {
		ms.cfg.Effort = effort
		if effort == "" || effortLadderIndex(effort) >= 0 {
			ms.baselineEffort = effort
		}
	}
	ms.mu.Unlock()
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
		var delta string
		if mode == "act" {
			delta = "Mode switched to act. Before kind=\"agent\" Flow nodes via ace_flow_create/ace_flow_add_nodes (including follow-up user replies) run a fresh ace_swarm_start (preset=\"plan\" or \"explore\", lens-only by default) — full form: preset=\"plan\" or preset=\"explore\"; keep one Flow DAG per task and ace_flow_wait; before committing non-trivial diffs run ace_swarm_start (preset=\"review\" or preset=\"final_review\", sized to diff scope)."
		} else {
			delta = "Mode switched to ask_plan. For non-trivial investigation or pre-plan validation run ace_swarm_start (preset=\"explore\" or preset=\"plan\", lens-only by default) instead of solo exhaustive reads or native invoke_subagent."
		}
		ms.pendingDeltas = append(ms.pendingDeltas, delta)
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

// ResetSessionForReplay detaches any live driver for sessionID, clears any persisted ACP
// session reference, replaces its replay history, and queues optional state delta text
// for the next fresh session/new turn.
//
// Every cleanup step runs even when an earlier step fails (a failed driver teardown or an
// already-canceled ctx), so a post-commit reset can never leave stale persisted or in-memory
// session state behind; all failures are joined into the returned error.
func (m *WorkerManager) ResetSessionForReplay(ctx context.Context, sessionID string, history []TurnRecord, stateDelta string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var errs []error
	if err := m.StopSession(ctx, sessionID); err != nil && !errors.Is(err, ErrSessionNotFound) {
		errs = append(errs, err)
	}
	if m.store != nil {
		// Run the UPDATE on a detached bounded context so a caller canceled right after a
		// checkpoint commit can never skip clearing the persisted ACP session reference.
		dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer dbCancel()
		if _, uerr := m.store.Writer().ExecContext(dbCtx,
			`UPDATE sessions SET acp_session_ref = NULL, frozen_prefix_sha256 = NULL WHERE id = ?;`,
			sessionID,
		); uerr != nil {
			errs = append(errs, fmt.Errorf("acp: clear persisted session ref for replay: %w", uerr))
		}
	}
	ms, err := m.getSession(sessionID)
	if err != nil {
		// Never let ErrSessionNotFound mask an earlier StopSession or DB failure that
		// callers distinguish with errors.Is(err, ErrSessionNotFound).
		if len(errs) == 0 || !errors.Is(err, ErrSessionNotFound) {
			errs = append(errs, err)
		}
		return errors.Join(errs...)
	}
	ms.mu.Lock()
	ms.history = append([]TurnRecord(nil), history...)
	if strings.TrimSpace(stateDelta) != "" {
		ms.pendingDeltas = append(ms.pendingDeltas, stateDelta)
	}
	ms.cfg.ACPSessionRef = ""
	ms.acpSessionID = ""
	ms.frozenPrefixSHA256 = ""
	ms.lastToolFailed = false
	ms.stopNudgeFiredTurn = 0
	ms.dirtyEditedPaths = make(map[string]struct{})
	ms.mu.Unlock()
	clearContextPressureState(ms)
	return errors.Join(errs...)
}

// DeleteQueuedPrompt deletes a single prompt_queue entry matching (sessionID, queueID)
// without disturbing any other queued prompts for the session.
func (m *WorkerManager) DeleteQueuedPrompt(ctx context.Context, sessionID, queueID string) error {
	if m == nil || m.store == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(queueID) == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := m.store.Writer().ExecContext(ctx,
		`DELETE FROM prompt_queue WHERE session_id = ? AND id = ?;`,
		sessionID, queueID,
	); err != nil {
		return fmt.Errorf("acp: delete prompt_queue item %s: %w", queueID, err)
	}
	return nil
}

// SetUnattendedMode toggles unattended mode without rebuilding the frozen session prefix
// and propagates the live flag to any active driver implementing UnattendedSetter.
func (m *WorkerManager) SetUnattendedMode(sessionID string, enabled bool) error {
	ms, err := m.getSession(sessionID)
	if err != nil {
		return err
	}
	ms.mu.Lock()
	if ms.cfg.UnattendedMode != enabled {
		ms.cfg.UnattendedMode = enabled
		ms.lastUnattended = enabled
		if enabled {
			ms.pendingDeltas = append(ms.pendingDeltas, "Unattended mode enabled.")
		} else {
			ms.pendingDeltas = append(ms.pendingDeltas, "Unattended mode disabled.")
		}
	}
	drv := ms.driver
	ms.mu.Unlock()
	if drv != nil {
		if us, ok := drv.(UnattendedSetter); ok {
			us.SetUnattended(enabled)
		}
	}
	return nil
}
