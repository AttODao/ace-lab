// Package mcp implements the built-in "ace" MCP server with per-session IPC bearer auth,
// lexicographically sorted tool presets, Policy Broker enforcement, HandoffCard validation,
// immediate line truncation, and >16 KiB CAS blob spilling.
package mcp

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
)

const (
	// ProtocolVersion is the MCP JSON-RPC protocol version advertised by initialize.
	ProtocolVersion = "2024-11-05"
	// MaxIPCBodyBytes caps incoming /internal/ipc/mcp JSON requests.
	MaxIPCBodyBytes = 1 << 20
	// DefaultShellTimeout bounds ace_shell execution; 0 disables the artificial
	// wall-clock kill while preserving caller ctx cancellation and PGID reap.
	DefaultShellTimeout = 0
	// MaxHandoffTitleRunes caps HandoffCard.title length in UTF-8 runes.
	MaxHandoffTitleRunes = 120
	// MaxQuickReplyLabelRunes caps HandoffCard.quick_replies[i].label length in UTF-8 runes.
	MaxQuickReplyLabelRunes = 18
	// MaxUnixSocketPathLen bounds IPC Unix socket path length for portable SUN_LEN safety.
	MaxUnixSocketPathLen = 104
	// DefaultParentContextLimit is the default item limit for ace_parent_context.
	DefaultParentContextLimit = 40
	// MaxParentContextLimit caps item limit for ace_parent_context.
	MaxParentContextLimit = 200
)

// ExecRequest describes an ace_exec command dispatched to ExecSubmitter.
type ExecRequest struct {
	SessionID    string
	WorktreePath string
	Cmd          string
	Backend      string
	LockClass    string
	Sandbox      *procutil.SandboxPolicy
}

// ExecResult captures the outcome of an ace_exec submission.
type ExecResult struct {
	Status          string // "passed" | "failed" | "infra_error" | "detached_queued" | "detached_running"
	ExitCode        int
	Output          string
	JobID           string
	ExecutedBackend string
	RoutingReason   string
}

// ExecSubmitter is the consumer-defined interface implemented by internal/gate.
type ExecSubmitter interface {
	SubmitOrRun(ctx context.Context, req ExecRequest) (ExecResult, error)
}

// EventNotification carries published session events for subscribers.
type EventNotification struct {
	Seq       int64
	SessionID string
	TurnSeq   int
	Layer     int
	Kind      string
	Summary   string
	Payload   string
	CreatedAt int64
}

// EventPublisher is the consumer-defined interface implemented by internal/notify.EventBus.
type EventPublisher interface {
	Publish(ev EventNotification)
}

// SkillHitHook is invoked when ace_read successfully reads a skill document
// (SKILL.md or references/*) under a configured skills root.
type SkillHitHook func(ctx context.Context, sessionID, projectID, skillSlug string)

// ProjectGatesLoader optionally resolves .ace/project.toml verification gates for a project ID.
type ProjectGatesLoader func(projectID string) []config.GateSpec

// HandoffOutboxEnqueuer enqueues a HandoffCard into the daemon notification outbox so
// humans are notified even when no UI session is open. It is injected by cmd/ace-lab so
// internal/mcp never imports internal/notify.
type HandoffOutboxEnqueuer func(ctx context.Context, sessionID, cardID, projectID string, card HandoffCardPayload) error

// ParentContextRequest carries a validated ace_parent_context inspection request to ParentContextProvider.
type ParentContextRequest struct {
	ParentSessionID string
	Section         string // "overview" | "events" | "checkpoints" | "projects" | "flows" | "swarms"
	AfterSeq        int64
	Limit           int
}

// ParentContextProvider is the consumer-defined interface allowing internal/mcp to inspect
// a side session's parent session context without importing internal/server.
type ParentContextProvider interface {
	InspectParentContext(ctx context.Context, req ParentContextRequest) (any, error)
}

// SwarmReviewPolicyProvider resolves the effective plan/implementation Swarm review
// round policy for a session ID and optional target project ID. It is injected by higher
// layers so internal/mcp never imports internal/server or internal/db for settings resolution.
type SwarmReviewPolicyProvider func(sessionID, targetProjectID string) config.SwarmReviewPolicy

// PlanScopeState tracks per-scope planning/exploration Swarm review rounds and credits.
type PlanScopeState struct {
	Gen                 int
	LastRunGen          int
	RunID               string
	Kind                string
	FromAskPlan         bool
	Consumed            bool
	CarriedOnce         bool
	RoundsCompleted     int
	LastActionableCount int
	Clean               bool
	PendingConsumeCount int
	InFlightRunIDs      map[string]bool
	ConsumedRunIDs      map[string]bool
}

// ReviewScopeState tracks per-scope implementation review Swarm rounds and credits.
type ReviewScopeState struct {
	Gen                 int
	RunID               string
	ProjectID           string
	Consumed            bool
	CarriedOnce         bool
	RoundsCompleted     int
	LastActionableCount int
	Clean               bool
	WorktreePath        string
	FlowRunID           string
	InFlightRunIDs      map[string]bool
	ConsumedRunIDs      map[string]bool
}

// FlowScopeState tracks per-Flow run scoping metadata, per-target same-turn plan
// authorizations, and policy-validated agent targets. ProjectID and AgentFlowGen are
// metadata/summary fields only and are NEVER used for per-target authorization.
type FlowScopeState struct {
	RunID             string
	ProjectID         string
	AgentFlowGen      int
	HasLaunchedAgent  bool
	AuthorizedTargets map[string]int
	RepoPaths         map[string]bool
	WorktreePaths     map[string]bool
	ActiveTargetPaths map[string]bool
}

// SwarmRunScopeBinding binds a launched Swarm run ID to its deterministic structural scope.
type SwarmRunScopeBinding struct {
	Phase        string // "plan" | "impl"
	ScopeKey     string
	ProjectID    string
	WorktreePath string
	FlowRunID    string
}

// SessionState holds mutable per-session MCP runtime state guarded by a mutex.
// editMu serializes toolEdit plan-gate checks, disk mutations, and EditedFiles updates
// without holding mu across disk I/O or git locks.
type SessionState struct {
	mu                    sync.Mutex
	editMu                sync.Mutex
	Policy                policy.SessionContext
	LinkedProjectIDs      []string
	Profile               config.ModelBehaviorProfile
	TurnSeq               int
	PlanRecorded          bool
	EditedFiles           map[string]bool
	IsFlowWorker          bool
	FlowRunID             string
	FlowNodeID            string
	IsSwarmWorker         bool
	IsSideSession         bool
	ParentSessionID       string
	SwarmIsolationMode    string
	SwarmBoardReadable    bool
	Interactive           bool
	EphemeralNoSessionRow bool
	OnBlobSpilled         func(sha256 string) error
	// EnforceMaxToolSteps enables the per-turn MCP tool-step budget for this session.
	EnforceMaxToolSteps bool
	// MaxToolSteps is the per-turn cap on counted (non-exempt) tool steps; <= 0 disables the cap.
	MaxToolSteps int
	// ToolStepsUsed counts budgeted tool steps consumed in the current turn.
	ToolStepsUsed int
	// SwarmPostCount counts ace_swarm_post calls made in the current turn.
	SwarmPostCount int
	// TurnDeadline is the soft wall-clock deadline for the current turn; the zero value disables time-budget enforcement.
	TurnDeadline time.Time
	// TurnWarnMargin is how far before TurnDeadline a non-exempt tool call appends a wrap-up warning.
	TurnWarnMargin time.Duration
	// TurnWrapUpMargin is how far before TurnDeadline non-exempt tools are denied fail-closed.
	TurnWrapUpMargin time.Duration
	// TurnGen is the monotonic per-turn generation counter (always >= 1 once registered).
	// Flow launches require a plan/explore/review swarm credit issued in the current generation.
	TurnGen int
	// RewindEpoch increments on every ResetSessionAfterRewind so concurrent StartRun /
	// WaitRun / Flow mutation calls started before a rewind cannot leak credits or mutate
	// post-rewind scopes after the rewind commits.
	RewindEpoch uint64
	// LastTurnSeq is the last TurnSeq applied by AdvanceTurnWithMode; 0 when unknown.
	LastTurnSeq int
	// PlanScopes tracks per-scope planning/exploration Swarm review rounds and credits.
	PlanScopes map[string]*PlanScopeState
	// ReviewScopes tracks per-scope implementation review Swarm rounds and credits.
	ReviewScopes map[string]*ReviewScopeState
	// FlowScopes tracks per-Flow-run agent launch generations, paths, and target_paths.
	FlowScopes map[string]*FlowScopeState
	// SwarmRunScopes maps Swarm run IDs to their server-derived structural scope bindings.
	SwarmRunScopes map[string]SwarmRunScopeBinding
	// PendingSwarmStarts tracks pre-StartRun concurrency reservations keyed by
	// "plan|<scopeKey>" or "impl|<scopeKey>" -> set of unique pending tokens, kept strictly
	// separate from committed PlanScopes/ReviewScopes so failed starts never leave ghost scopes.
	PendingSwarmStarts map[string]map[string]bool
	// CreditedSwarmRunIDs records every run ID that already granted or revoked a plan/review
	// credit this session so a later ace_swarm_wait cannot replay it across scopes or after rewind.
	CreditedSwarmRunIDs map[string]bool
	toolFailCounts      map[string]int
	failedTools         map[string]bool
	recoveredTools      map[string]bool
}

// ensureTurnGenLocked defensively initializes TurnGen to >= 1. Callers must hold st.mu.
func (st *SessionState) ensureTurnGenLocked() int {
	if st.TurnGen < 1 {
		st.TurnGen = 1
	}
	return st.TurnGen
}

// ensureScopesLocked defensively initializes per-scope maps on SessionState. Callers must hold st.mu.
func (st *SessionState) ensureScopesLocked() {
	if st.PlanScopes == nil {
		st.PlanScopes = make(map[string]*PlanScopeState)
	}
	if st.ReviewScopes == nil {
		st.ReviewScopes = make(map[string]*ReviewScopeState)
	}
	if st.FlowScopes == nil {
		st.FlowScopes = make(map[string]*FlowScopeState)
	}
	if st.SwarmRunScopes == nil {
		st.SwarmRunScopes = make(map[string]SwarmRunScopeBinding)
	}
	if st.PendingSwarmStarts == nil {
		st.PendingSwarmStarts = make(map[string]map[string]bool)
	}
	if st.CreditedSwarmRunIDs == nil {
		st.CreditedSwarmRunIDs = make(map[string]bool)
	}
}

func (st *SessionState) visibilityContext() ToolVisibilityContext {
	if st == nil {
		return ToolVisibilityContext{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return ToolVisibilityContext{
		Profile:               rsProfileCopy(st.Profile),
		IsFlowWorker:          st.IsFlowWorker,
		IsSwarmWorker:         st.IsSwarmWorker,
		IsSideSession:         st.IsSideSession,
		ParentSessionID:       st.ParentSessionID,
		SwarmIsolationMode:    st.SwarmIsolationMode,
		SwarmBoardReadable:    st.SwarmBoardReadable,
		Interactive:           st.Interactive,
		EphemeralNoSessionRow: st.EphemeralNoSessionRow,
	}
}

type registeredSession struct {
	token string
	state *SessionState
}

// Option configures a Server instance.
type Option func(*Server)

// WithExecSubmitter wires the ExecutionBackend implementation for ace_exec.
func WithExecSubmitter(sub ExecSubmitter) Option {
	return func(s *Server) { s.exec = sub }
}

// WithFlowController wires the FlowController implementation and registers ace_flow_* tools.
func WithFlowController(fc FlowController) Option {
	return func(s *Server) {
		if fc == nil {
			return
		}
		s.flow = fc
		if err := s.registerFlowTools(); err != nil {
			s.extraToolErrs = append(s.extraToolErrs, err)
		}
	}
}

// WithSwarmController wires the SwarmController implementation and registers ace_swarm_* tools.
func WithSwarmController(sc SwarmController) Option {
	return func(s *Server) {
		if sc == nil {
			return
		}
		s.swarm = sc
		if err := s.registerSwarmTools(); err != nil {
			s.extraToolErrs = append(s.extraToolErrs, err)
		}
	}
}

// WithSwarmReviewPolicyProvider wires the Swarm review round policy resolver. When nil,
// resolveSwarmReviewPolicy falls back to the config defaults (plan 1, impl 2).
func WithSwarmReviewPolicyProvider(fn SwarmReviewPolicyProvider) Option {
	return func(s *Server) {
		s.mu.Lock()
		s.swarmReviewPolicyProvider = fn
		s.mu.Unlock()
	}
}

// WithWorkspaceAdminController wires the WorkspaceAdminController implementation and
// registers the workspace admin MCP tools.
func WithWorkspaceAdminController(c WorkspaceAdminController) Option {
	return func(s *Server) {
		if c == nil {
			return
		}
		s.admin = c
		if err := s.registerWorkspaceAdminTools(); err != nil {
			s.extraToolErrs = append(s.extraToolErrs, err)
		}
	}
}

// WithParentContextProvider wires the ParentContextProvider implementation and
// registers the ace_parent_context MCP tool for read-only side sessions.
func WithParentContextProvider(p ParentContextProvider) Option {
	return func(s *Server) {
		if p == nil {
			return
		}
		s.parentContext = p
		if err := s.registerParentContextTool(); err != nil {
			s.extraToolErrs = append(s.extraToolErrs, err)
		}
	}
}

// WithPeerMailboxProvider wires the PeerMailboxProvider implementation and
// registers ace_peer_send and ace_peer_inbox for authenticated Flow workers.
func WithPeerMailboxProvider(p PeerMailboxProvider) Option {
	return func(s *Server) {
		if p == nil {
			return
		}
		s.peerMailbox = p
		if err := s.registerPeerMailboxTools(); err != nil {
			s.extraToolErrs = append(s.extraToolErrs, err)
		}
	}
}

// WithEventPublisher wires the EventBus implementation for handoff/tool events.
func WithEventPublisher(pub EventPublisher) Option {
	return func(s *Server) { s.events = pub }
}

// WithKnowledgeOptions sets stale-term/grandfathered lint rules for ace_fact_append.
func WithKnowledgeOptions(opts knowledge.LinterOptions) Option {
	return func(s *Server) { s.knowledgeOpts = opts }
}

// WithKnowledgeDir configures the global knowledge directory for ace_fact_append scope="global".
func WithKnowledgeDir(dir string) Option {
	return func(s *Server) { s.knowledgeDir = strings.TrimSpace(dir) }
}

// WithVendorSkillsDir configures the vendor skills directory for skill-hit attribution on ace_read.
func WithVendorSkillsDir(dir string) Option {
	return func(s *Server) { s.vendorSkillsDir = strings.TrimSpace(dir) }
}

// WithSkillHitHook registers a callback invoked when ace_read reads a skill SKILL.md or
// references/* document under SkillsMountDir, <knowledgeDir>/skills, or vendorSkillsDir.
func WithSkillHitHook(fn func(ctx context.Context, sessionID, projectID, skillSlug string)) Option {
	return func(s *Server) {
		s.skillHitHook = fn
	}
}

// WithProjectGatesLoader registers a callback that returns project verification gates for
// deterministic gate:<name> shortcuts in ace_macro. When unset, ace_macro loads
// <worktree>/.ace/project.toml via config.LoadProjectRepoConfig.
func WithProjectGatesLoader(fn func(projectID string) []config.GateSpec) Option {
	return func(s *Server) {
		s.projectGatesLoader = fn
	}
}

// WithHandoffOutboxEnqueuer wires the outbox callback used to deliver ace_request_handoff
// cards to notification sinks.
func WithHandoffOutboxEnqueuer(fn HandoffOutboxEnqueuer) Option {
	return func(s *Server) { s.handoffOutbox = fn }
}

// WithClock configures an injectable Clock for event and card timestamps.
func WithClock(clock config.Clock) Option {
	return func(s *Server) {
		if clock != nil {
			s.clock = clock
		}
	}
}

// WithShellTimeout overrides DefaultShellTimeout for ace_shell.
func WithShellTimeout(d time.Duration) Option {
	return func(s *Server) {
		if d > 0 {
			s.shellTimeout = d
		}
	}
}

// WithWebSearchConfig configures the optional web search / page fetch backend. The web tools
// (ace_web_search, ace_web_fetch) are only listed and dispatchable while Endpoint is non-empty.
func WithWebSearchConfig(cfg config.WebSearchConfig) Option {
	return func(s *Server) {
		s.webSearch = cfg
	}
}

// WithWebHTTPClient overrides the HTTP client used by ace_web_search and ace_web_fetch.
func WithWebHTTPClient(client *http.Client) Option {
	return func(s *Server) {
		if client != nil {
			s.webHTTPClient = client
		}
	}
}

// WithRGPath pins the ripgrep binary used for fast search. An empty bin explicitly forces the
// pure-Go ace_search fallback, which keeps tests hermetic on hosts that do have rg installed.
func WithRGPath(bin string) Option {
	return func(s *Server) {
		s.rgBin = bin
		s.rgBinSet = true
	}
}

// WithRTKPath pins the rtk binary used for ace_shell output compression. An empty bin explicitly
// disables rtk so tests observe uncompressed shell output.
func WithRTKPath(bin string) Option {
	return func(s *Server) {
		s.rtkBin = bin
		s.rtkBinSet = true
	}
}

// webSearchEnabled reports whether a web search endpoint is configured on this server.
func (s *Server) webSearchEnabled() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	ep := s.webSearch.Endpoint
	s.mu.RUnlock()
	return strings.TrimSpace(ep) != ""
}

// webSearchConfig returns a copy of the configured web search backend settings.
func (s *Server) webSearchConfig() config.WebSearchConfig {
	if s == nil {
		return config.WebSearchConfig{}
	}
	s.mu.RLock()
	cfg := s.webSearch
	s.mu.RUnlock()
	return cfg
}

// webHTTPClientOrDefault returns the injected web HTTP client, falling back to a shared default.
func (s *Server) webHTTPClientOrDefault() *http.Client {
	if s != nil {
		s.mu.RLock()
		c := s.webHTTPClient
		s.mu.RUnlock()
		if c != nil {
			return c
		}
	}
	return defaultWebHTTPClient
}

// WithAutoOffload configures automatic offload routing for heavy commands.
func WithAutoOffload(enabled bool, patterns []string) Option {
	return func(s *Server) {
		s.autoOffloadEnabled = enabled
		s.autoOffloadPatterns = append([]string(nil), patterns...)
	}
}

// WithSandboxPolicy configures the OS-native subprocess isolation policy applied to local
// ace_shell/ace_macro shell execution and forwarded on ace_exec ExecRequest.Sandbox.
func WithSandboxPolicy(p *procutil.SandboxPolicy) Option {
	return func(s *Server) {
		if p == nil {
			s.sandboxPolicy = nil
			return
		}
		cloned := *p
		cloned.ExtraWritablePaths = append([]string(nil), p.ExtraWritablePaths...)
		cloned.DeniedReadPaths = append([]string(nil), p.DeniedReadPaths...)
		s.sandboxPolicy = &cloned
	}
}

func (s *Server) effectiveSandboxPolicy(worktreePath string) (*procutil.SandboxPolicy, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.RLock()
	base := s.sandboxPolicy
	s.mu.RUnlock()
	if base == nil {
		return nil, false
	}
	mode, err := procutil.NormalizeSandboxMode(base.Mode)
	if err != nil {
		// Fail closed on invalid mode by returning the policy so PrepareSandboxedCommand rejects it.
		cloned := *base
		cloned.ExtraWritablePaths = append([]string(nil), base.ExtraWritablePaths...)
		cloned.DeniedReadPaths = append([]string(nil), base.DeniedReadPaths...)
		return &cloned, true
	}
	if mode == procutil.SandboxModeOff {
		return nil, false
	}
	cloned := *base
	cloned.Mode = mode
	cloned.ExtraWritablePaths = append([]string(nil), base.ExtraWritablePaths...)
	cloned.DeniedReadPaths = append([]string(nil), base.DeniedReadPaths...)
	if strings.TrimSpace(cloned.WorktreePath) == "" {
		cloned.WorktreePath = worktreePath
	}
	return &cloned, true
}

// WithExtraTools registers additional MCP tools onto the server's cloned ToolRegistry.
func WithExtraTools(specs ...ToolSpec) Option {
	return func(s *Server) {
		for _, spec := range specs {
			if err := s.registry.Register(spec); err != nil {
				s.extraToolErrs = append(s.extraToolErrs, err)
			}
		}
	}
}

// WithActivityHook registers a callback invoked on MCP tool call start, periodic heartbeat ticks
// while a tool call executes, and completion, keeping ACP worker watchdogs alive.
func WithActivityHook(fn func(sessionID string)) Option {
	return func(s *Server) {
		s.activityHook = fn
	}
}

// WithActivityHeartbeatInterval overrides the periodic activity heartbeat interval during tool calls.
func WithActivityHeartbeatInterval(d time.Duration) Option {
	return func(s *Server) {
		if d > 0 {
			s.activityInterval = d
		}
	}
}

// WithLSPServers configures project-scoped on-demand stdio LSP language servers for post-edit diagnostics.
func WithLSPServers(specs []LSPServerSpec) Option {
	return func(s *Server) {
		s.lspManager = nil
		if len(specs) == 0 {
			s.lspSpecs = nil
			return
		}
		copied := make([]LSPServerSpec, len(specs))
		for i, sp := range specs {
			sp.Command = append([]string(nil), sp.Command...)
			sp.Extensions = append([]string(nil), sp.Extensions...)
			copied[i] = sp
		}
		s.lspSpecs = copied
	}
}

// WithLSPManager attaches a pre-constructed LSPManager for post-edit diagnostics.
func WithLSPManager(m *LSPManager) Option {
	return func(s *Server) {
		s.lspSpecs = nil
		s.lspManager = m
	}
}

// Server implements the built-in "ace" MCP tool server and authenticated IPC endpoint.
type Server struct {
	db                  *db.Store
	blobs               *blobs.Store
	policy              *policy.Broker
	exec                ExecSubmitter
	flow                FlowController
	swarm               SwarmController
	admin               WorkspaceAdminController
	parentContext       ParentContextProvider
	peerMailbox         PeerMailboxProvider
	events              EventPublisher
	knowledgeOpts       knowledge.LinterOptions
	knowledgeDir        string
	vendorSkillsDir     string
	clock               config.Clock
	shellTimeout        time.Duration
	sandboxPolicy       *procutil.SandboxPolicy
	autoOffloadEnabled  bool
	autoOffloadPatterns []string
	activityInterval    time.Duration
	activityHook        func(sessionID string)
	skillHitHook        func(ctx context.Context, sessionID, projectID, skillSlug string)
	projectGatesLoader  func(projectID string) []config.GateSpec
	handoffOutbox       HandoffOutboxEnqueuer
	registry            *ToolRegistry
	extraToolErrs       []error
	webSearch           config.WebSearchConfig
	webHTTPClient       *http.Client
	rgBin               string
	rgBinSet            bool
	rtkBin              string
	rtkBinSet           bool
	lspSpecs            []LSPServerSpec
	lspManager          *LSPManager

	mu                        sync.RWMutex
	swarmReviewPolicyProvider SwarmReviewPolicyProvider
	sessions                  map[string]*registeredSession
}

// NewServer constructs a built-in "ace" MCP server.
func NewServer(store *db.Store, blobStore *blobs.Store, broker *policy.Broker, opts ...Option) *Server {
	s := &Server{
		db:               store,
		blobs:            blobStore,
		policy:           broker,
		clock:            config.RealClock{},
		shellTimeout:     DefaultShellTimeout,
		activityInterval: 30 * time.Second,
		registry:         DefaultRegistry(),
		sessions:         make(map[string]*registeredSession),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.lspManager == nil && len(s.lspSpecs) > 0 {
		s.lspManager = NewLSPManager(s.lspSpecs, s.clock)
	}
	return s
}

// Close releases long-lived server resources including any active LSP server processes.
func (s *Server) Close() error {
	if s == nil || s.lspManager == nil {
		return nil
	}
	return s.lspManager.Close()
}

// SetSwarmReviewPolicyProvider attaches or updates the Swarm review round policy resolver
// after Server construction. It is safe for concurrent use.
func (s *Server) SetSwarmReviewPolicyProvider(fn SwarmReviewPolicyProvider) {
	s.mu.Lock()
	s.swarmReviewPolicyProvider = fn
	s.mu.Unlock()
}

// SetActivityHook attaches or updates the tool-call activity callback after Server construction.
func (s *Server) SetActivityHook(fn func(sessionID string)) {
	s.mu.Lock()
	s.activityHook = fn
	s.mu.Unlock()
}

func (s *Server) getActivityHook() (func(sessionID string), time.Duration) {
	s.mu.RLock()
	fn := s.activityHook
	iv := s.activityInterval
	s.mu.RUnlock()
	if iv <= 0 {
		iv = 30 * time.Second
	}
	return fn, iv
}

// SetSkillHitHook attaches or updates the ace_read skill-hit callback after Server construction.
func (s *Server) SetSkillHitHook(fn func(ctx context.Context, sessionID, projectID, skillSlug string)) {
	s.mu.Lock()
	s.skillHitHook = fn
	s.mu.Unlock()
}

func (s *Server) getSkillHitHook() func(ctx context.Context, sessionID, projectID, skillSlug string) {
	s.mu.RLock()
	fn := s.skillHitHook
	s.mu.RUnlock()
	return fn
}

// SetProjectGatesLoader attaches or updates the project gates loader after Server construction.
func (s *Server) SetProjectGatesLoader(fn func(projectID string) []config.GateSpec) {
	s.mu.Lock()
	s.projectGatesLoader = fn
	s.mu.Unlock()
}

func (s *Server) getProjectGatesLoader() func(projectID string) []config.GateSpec {
	s.mu.RLock()
	fn := s.projectGatesLoader
	s.mu.RUnlock()
	return fn
}

// RegisterMacroTool registers the built-in ace_macro tool on this Server's registry if not already present.
func (s *Server) RegisterMacroTool() error {
	if _, exists := s.registry.Lookup("ace_macro"); exists {
		return nil
	}
	return s.registry.Register(MacroToolSpec())
}

// RegisterTool registers a tool on this Server's registry (rejecting duplicates).
func (s *Server) RegisterTool(spec ToolSpec) error {
	return s.registry.Register(spec)
}

// SetFlowController attaches a FlowController after Server construction and registers ace_flow_* tools.
func (s *Server) SetFlowController(fc FlowController) error {
	if fc == nil {
		return errors.New("mcp: flow controller is required")
	}
	s.mu.Lock()
	s.flow = fc
	s.mu.Unlock()
	return s.registerFlowTools()
}

// SetSwarmController attaches a SwarmController after Server construction and registers ace_swarm_* tools.
func (s *Server) SetSwarmController(sc SwarmController) error {
	if s == nil {
		return errors.New("mcp: nil server")
	}
	if sc == nil {
		return errors.New("mcp: swarm controller is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.swarm = sc
	return s.registerSwarmTools()
}

func (s *Server) swarmController() SwarmController {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	sc := s.swarm
	s.mu.RUnlock()
	return sc
}

// SetWorkspaceAdminController attaches a WorkspaceAdminController after Server construction
// and registers the workspace admin MCP tools.
func (s *Server) SetWorkspaceAdminController(c WorkspaceAdminController) error {
	if c == nil {
		return errors.New("mcp: workspace admin controller is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.admin = c
	return s.registerWorkspaceAdminTools()
}

// SetParentContextProvider attaches a ParentContextProvider after Server construction
// and registers ace_parent_context idempotently.
func (s *Server) SetParentContextProvider(p ParentContextProvider) error {
	if s == nil {
		return errors.New("mcp: nil server")
	}
	if p == nil {
		return errors.New("mcp: parent context provider is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.parentContext = p
	return s.registerParentContextTool()
}

func (s *Server) parentContextProvider() ParentContextProvider {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	p := s.parentContext
	s.mu.RUnlock()
	return p
}

// SetPeerMailboxProvider attaches a PeerMailboxProvider after Server construction
// and registers ace_peer_send and ace_peer_inbox idempotently.
func (s *Server) SetPeerMailboxProvider(p PeerMailboxProvider) error {
	if s == nil {
		return errors.New("mcp: nil server")
	}
	if p == nil {
		return errors.New("mcp: peer mailbox provider is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.peerMailbox = p
	return s.registerPeerMailboxTools()
}

func (s *Server) peerMailboxProvider() PeerMailboxProvider {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	p := s.peerMailbox
	s.mu.RUnlock()
	return p
}

func (s *Server) registerParentContextTool() error {
	if _, exists := s.registry.Lookup("ace_parent_context"); exists {
		return nil
	}
	return s.registry.Register(ToolSpec{
		Name: "ace_parent_context",
		BuildDefinition: func(_ config.ModelBehaviorProfile) (ToolDefinition, bool) {
			return ToolDefinition{
				Name:        "ace_parent_context",
				Description: "Inspect read-only context from the parent session of this side session (overview, events, checkpoints, projects, flows, or swarms).",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"section": map[string]any{
							"type":        "string",
							"enum":        []string{"overview", "events", "checkpoints", "projects", "flows", "swarms"},
							"description": "Parent context section to inspect (default \"overview\").",
						},
						"after_seq": map[string]any{
							"type":        "integer",
							"minimum":     0,
							"description": "Optional event sequence cursor for section=\"events\" (return events with seq > after_seq, default 0).",
						},
						"limit": map[string]any{
							"type":        "integer",
							"minimum":     1,
							"maximum":     MaxParentContextLimit,
							"description": "Maximum items to return (default 40, bounded 1..200).",
						},
					},
				},
			}, true
		},
		Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
			return s.toolParentContext(ctx, state, rawArgs)
		},
	})
}

func (s *Server) toolParentContext(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	p := s.parentContextProvider()
	if p == nil {
		return "ace_parent_context: parent context provider not configured", true
	}
	if state == nil {
		return "ace_parent_context: missing session state", true
	}
	state.mu.Lock()
	isSide := state.IsSideSession
	parentSessionID := strings.TrimSpace(state.ParentSessionID)
	state.mu.Unlock()
	if !isSide || parentSessionID == "" {
		return "ace_parent_context: only available to side sessions with a parent session", true
	}

	var args struct {
		Section  string `json:"section"`
		AfterSeq int64  `json:"after_seq"`
		Limit    *int   `json:"limit"`
	}
	if err := decodeOptionalStrictArgs(rawArgs, &args); err != nil {
		return "ace_parent_context: " + err.Error(), true
	}
	section := strings.TrimSpace(args.Section)
	if section == "" {
		section = "overview"
	}
	switch section {
	case "overview", "events", "checkpoints", "projects", "flows", "swarms":
	default:
		return fmt.Sprintf("ace_parent_context: invalid section %q (must be overview, events, checkpoints, projects, flows, or swarms)", section), true
	}
	if args.AfterSeq < 0 {
		return "ace_parent_context: after_seq must be >= 0", true
	}
	limit := DefaultParentContextLimit
	if args.Limit != nil {
		limit = *args.Limit
		if limit < 1 {
			limit = 1
		}
		if limit > MaxParentContextLimit {
			limit = MaxParentContextLimit
		}
	}

	res, err := p.InspectParentContext(ctx, ParentContextRequest{
		ParentSessionID: parentSessionID,
		Section:         section,
		AfterSeq:        args.AfterSeq,
		Limit:           limit,
	})
	if err != nil {
		return fmt.Sprintf("ace_parent_context: %v", err), true
	}
	if res == nil {
		return "{}", false
	}
	out, merr := json.Marshal(res)
	if merr != nil {
		return fmt.Sprintf("ace_parent_context: marshal result: %v", merr), true
	}
	return string(out), false
}

// ExtraToolErrors returns a copy of any registration errors accumulated by WithExtraTools.
func (s *Server) ExtraToolErrors() []error {
	if s == nil || len(s.extraToolErrs) == 0 {
		return nil
	}
	return append([]error(nil), s.extraToolErrs...)
}

// ListTools returns the lexicographically sorted tool schemas registered on this Server
// for the given profile. ace_web_search / ace_web_fetch are included only when a web search
// endpoint is configured.
func (s *Server) ListTools(prof config.ModelBehaviorProfile) []ToolDefinition {
	if s == nil {
		return nil
	}
	return s.registry.listToolsForProfile(prof, s.webSearchEnabled())
}

// ListToolsForContext returns the lexicographically sorted tool schemas registered
// on this Server that are enabled and allowed for vctx.
func (s *Server) ListToolsForContext(vctx ToolVisibilityContext) []ToolDefinition {
	if s == nil {
		return nil
	}
	vctx.WebSearchEnabled = s.webSearchEnabled()
	return s.registry.ListToolsForContext(vctx)
}

// SessionVisibilityContext snapshots the ToolVisibilityContext for a registered session.
func (s *Server) SessionVisibilityContext(sessionID string) (ToolVisibilityContext, bool) {
	if s == nil {
		return ToolVisibilityContext{}, false
	}
	rs := s.lookup(sessionID)
	if rs == nil || rs.state == nil {
		return ToolVisibilityContext{}, false
	}
	vctx := rs.state.visibilityContext()
	vctx.WebSearchEnabled = s.webSearchEnabled()
	return vctx, true
}

// ListToolsForSession returns the lexicographically sorted tool schemas visible to sessionID,
// or nil if sessionID is not registered.
func (s *Server) ListToolsForSession(sessionID string) []ToolDefinition {
	vctx, ok := s.SessionVisibilityContext(sessionID)
	if !ok {
		return nil
	}
	return s.ListToolsForContext(vctx)
}

// GenerateIPCToken generates a cryptographically random 256-bit lowercase hex bearer token.
func GenerateIPCToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("mcp: generate ipc token: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

// RegisterSession binds a sessionID to its IPC bearer token and mutable state.
func (s *Server) RegisterSession(sessionID, token string, state *SessionState) error {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(token) == "" || state == nil {
		return errors.New("mcp: sessionID, token, and state are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state.mu.Lock()
	if state.EditedFiles == nil {
		state.EditedFiles = make(map[string]bool)
	}
	if state.toolFailCounts == nil {
		state.toolFailCounts = make(map[string]int)
	}
	if state.failedTools == nil {
		state.failedTools = make(map[string]bool)
	}
	if state.recoveredTools == nil {
		state.recoveredTools = make(map[string]bool)
	}
	state.ensureScopesLocked()
	state.ensureTurnGenLocked()
	if state.TurnSeq > 0 {
		state.LastTurnSeq = state.TurnSeq
	}
	if state.IsSideSession {
		state.Profile.ToolPreset.Preset = "standard"
		state.Profile.EditStrategy.Mode = edit.ModeReadOnly
		state.Profile.EditStrategy.BlockShellFileMutation = true
		state.Policy.Mode = "ask_plan"
		state.Policy.EditStrategyMode = edit.ModeReadOnly
		state.Policy.BlockShellFileMutation = true
	}
	state.mu.Unlock()
	s.sessions[sessionID] = &registeredSession{token: token, state: state}
	return nil
}

// UnregisterSession removes a session's IPC registration.
func (s *Server) UnregisterSession(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, sessionID)
}

// RecordPlan marks that a <plan> has been emitted for the current turn, lifting
// require_plan_above_files and clearing ReplanRequired.
func (s *Server) RecordPlan(sessionID string) bool {
	rs := s.lookup(sessionID)
	if rs == nil {
		return false
	}
	rs.state.mu.Lock()
	defer rs.state.mu.Unlock()
	rs.state.PlanRecorded = true
	rs.state.Policy.ReplanRequired = false
	return true
}

// UpdateSessionPolicy applies fn to sessionID's Policy context under lock.
func (s *Server) UpdateSessionPolicy(sessionID string, fn func(*policy.SessionContext)) bool {
	rs := s.lookup(sessionID)
	if rs == nil {
		return false
	}
	rs.state.mu.Lock()
	defer rs.state.mu.Unlock()
	if fn != nil {
		fn(&rs.state.Policy)
	}
	if rs.state.IsSideSession {
		rs.state.Policy.Mode = "ask_plan"
		rs.state.Policy.EditStrategyMode = edit.ModeReadOnly
		rs.state.Policy.BlockShellFileMutation = true
	}
	return true
}

// resolveSwarmReviewPolicy returns the effective plan/implementation Swarm review round
// policy for sessionID and optional targetProjectID, defaulting to config defaults when
// no provider is configured.
func (s *Server) resolveSwarmReviewPolicy(sessionID, targetProjectID string) config.SwarmReviewPolicy {
	def := config.SwarmReviewPolicy{
		PlanRounds: config.DefaultPlanSwarmReviewRounds,
		ImplRounds: config.DefaultImplSwarmReviewRounds,
	}
	s.mu.RLock()
	fn := s.swarmReviewPolicyProvider
	s.mu.RUnlock()
	if fn == nil {
		return def
	}
	pol := fn(strings.TrimSpace(sessionID), strings.TrimSpace(targetProjectID))
	if !config.IsValidSwarmReviewRounds(pol.PlanRounds) {
		pol.PlanRounds = def.PlanRounds
	}
	if !config.IsValidSwarmReviewRounds(pol.ImplRounds) {
		pol.ImplRounds = def.ImplRounds
	}
	return pol
}

// AdvanceTurn updates TurnSeq and resets per-turn plan-gate and tool-failure tracking state.
func (s *Server) AdvanceTurn(sessionID string, turnSeq int) bool {
	return s.AdvanceTurnWithMode(sessionID, turnSeq, "")
}

// AdvanceTurnWithMode bumps the per-turn generation, applies per-scope plan/review swarm
// carry-forward rules, prunes expired scope entries, and resets per-turn plan-gate and
// tool-failure tracking state. newMode is the mode the new turn enters with ("" falls back
// to the session policy mode). Duplicate calls for the same positive turnSeq are idempotent:
// they never bump TurnGen or drop unused plan/review/flow generation credits.
func (s *Server) AdvanceTurnWithMode(sessionID string, turnSeq int, newMode string) bool {
	rs := s.lookup(sessionID)
	if rs == nil {
		return false
	}
	rs.state.mu.Lock()
	defer rs.state.mu.Unlock()
	effectiveNewMode := strings.TrimSpace(newMode)
	if effectiveNewMode == "" {
		effectiveNewMode = strings.TrimSpace(rs.state.Policy.Mode)
	}
	if turnSeq > 0 && turnSeq == rs.state.LastTurnSeq {
		return true
	}
	rs.state.ensureScopesLocked()
	prevGen := rs.state.ensureTurnGenLocked()
	rs.state.TurnGen = prevGen + 1
	if turnSeq > 0 {
		rs.state.LastTurnSeq = turnSeq
	}
	// Carry forward unused per-scope plan/review swarm credits so the new turn never forces
	// a duplicate swarm, while pruning expired/consumed scopes so maps stay bounded.
	for key, ps := range rs.state.PlanScopes {
		if ps == nil {
			delete(rs.state.PlanScopes, key)
			continue
		}
		if ps.Gen > 0 && !ps.Consumed && ps.FromAskPlan {
			// Carry forward ps.Gen without bumping ps.LastRunGen so ask_plan turn 2+
			// is never locked out of running a new plan/explore swarm while still
			// preserving carried-forward credit for ace_flow_create.
			ps.Gen = rs.state.TurnGen
			if effectiveNewMode == "act" {
				// The ask_plan credit survives the ask_plan->act crossing once, preserving
				// RoundsCompleted/Clean/LastActionableCount/InFlightRunIDs, and must not hop a second time.
				ps.FromAskPlan = false
				ps.CarriedOnce = true
			}
			continue
		}
		if ps.Gen == prevGen && !ps.Consumed && (ps.Kind == "plan" || ps.Kind == "explore") && !ps.CarriedOnce {
			// 1-hop act->act carry-forward preserves RoundsCompleted, LastActionableCount,
			// Clean, and active InFlightRunIDs without bumping ps.LastRunGen so plan_rounds > 1
			// and -1 carried credits still satisfy planScopeSatisfies while allowing a fresh
			// plan/explore swarm in the next turn.
			ps.Gen = rs.state.TurnGen
			ps.CarriedOnce = true
			continue
		}
		if len(ps.InFlightRunIDs) > 0 || ps.PendingConsumeCount > 0 {
			// Credit expired or consumed, but active in-flight swarms or a pending flow
			// consumption latch remain on this scope: retain InFlightRunIDs and ConsumedRunIDs
			// intact with Gen=0 so it cannot unlock new flow creation while still capping round budgets.
			ps.Gen = 0
			ps.LastRunGen = 0
			ps.RunID = ""
			ps.Kind = ""
			ps.FromAskPlan = false
			ps.CarriedOnce = false
			ps.RoundsCompleted = 0
			ps.LastActionableCount = -1
			ps.Clean = false
			continue
		}
		delete(rs.state.PlanScopes, key)
	}
	for key, rev := range rs.state.ReviewScopes {
		if rev == nil {
			delete(rs.state.ReviewScopes, key)
			continue
		}
		if rev.Gen == prevGen && !rev.Consumed && !rev.CarriedOnce {
			rev.Gen = rs.state.TurnGen
			rev.CarriedOnce = true
			rev.RoundsCompleted = 0
			rev.LastActionableCount = -1
			rev.Clean = false
			// Preserve rev.InFlightRunIDs so in-flight wait=false swarms crossing a turn
			// boundary continue counting against configured_max_rounds.
			continue
		}
		if len(rev.InFlightRunIDs) > 0 {
			rev.Gen = 0
			rev.RunID = ""
			rev.CarriedOnce = false
			rev.RoundsCompleted = 0
			rev.LastActionableCount = -1
			rev.Clean = false
			continue
		}
		delete(rs.state.ReviewScopes, key)
	}
	// Prune already-burned SwarmRunScopes so bindings never grow unbounded across turns,
	// while keeping in-flight unburned bindings intact for cross-turn ace_swarm_wait promotion.
	for runID := range rs.state.SwarmRunScopes {
		if rs.state.CreditedSwarmRunIDs[runID] {
			delete(rs.state.SwarmRunScopes, runID)
		}
	}
	// FlowScopes (including ActiveTargetPaths) are preserved across turns; AuthorizedTargets
	// and AgentFlowGen naturally stop matching the bumped TurnGen.
	rs.state.TurnSeq = turnSeq
	rs.state.PlanRecorded = false
	rs.state.ToolStepsUsed = 0
	rs.state.SwarmPostCount = 0
	rs.state.TurnDeadline = time.Time{}
	rs.state.TurnWarnMargin = 0
	rs.state.TurnWrapUpMargin = 0
	rs.state.EditedFiles = make(map[string]bool)
	rs.state.toolFailCounts = make(map[string]int)
	rs.state.recoveredTools = make(map[string]bool)
	return true
}

// ResetSessionAfterRewind clears every per-turn credit and counter and re-seats the
// session at newTurnSeq after a conversation rewind. TurnGen always advances so stale
// credits can never match the new generation, and LastTurnSeq is re-seated so the next
// advance to a turn number used before the rewind is not mistaken for a duplicate.
// Per-turn soft-deadline state (TurnDeadline/TurnWarnMargin/TurnWrapUpMargin) is cleared
// exactly as AdvanceTurnWithMode does, while CreditedSwarmRunIDs is deliberately preserved
// so a pre-rewind run_id can never be replayed for a fresh credit.
func (s *Server) ResetSessionAfterRewind(sessionID string, newTurnSeq int) bool {
	rs := s.lookup(sessionID)
	if rs == nil || rs.state == nil {
		return false
	}
	rs.state.mu.Lock()
	defer rs.state.mu.Unlock()
	rs.state.RewindEpoch++
	// Burn ALL bound, active, and in-flight run IDs before clearing scope maps so no
	// pre-rewind wait=false run can later promote via ace_swarm_wait after rewind.
	for runID := range rs.state.SwarmRunScopes {
		burnSwarmRunIDLocked(rs.state, runID)
	}
	for _, ps := range rs.state.PlanScopes {
		if ps == nil {
			continue
		}
		burnSwarmRunIDLocked(rs.state, ps.RunID)
		for runID := range ps.InFlightRunIDs {
			burnSwarmRunIDLocked(rs.state, runID)
		}
		for runID := range ps.ConsumedRunIDs {
			burnSwarmRunIDLocked(rs.state, runID)
		}
	}
	for _, rev := range rs.state.ReviewScopes {
		if rev == nil {
			continue
		}
		burnSwarmRunIDLocked(rs.state, rev.RunID)
		for runID := range rev.InFlightRunIDs {
			burnSwarmRunIDLocked(rs.state, runID)
		}
		for runID := range rev.ConsumedRunIDs {
			burnSwarmRunIDLocked(rs.state, runID)
		}
	}
	rs.state.TurnGen = rs.state.ensureTurnGenLocked() + 1
	rs.state.TurnSeq = newTurnSeq
	if newTurnSeq > 0 {
		rs.state.LastTurnSeq = newTurnSeq
	} else {
		rs.state.LastTurnSeq = 0
	}
	rs.state.PlanScopes = make(map[string]*PlanScopeState)
	rs.state.ReviewScopes = make(map[string]*ReviewScopeState)
	rs.state.FlowScopes = make(map[string]*FlowScopeState)
	rs.state.SwarmRunScopes = make(map[string]SwarmRunScopeBinding)
	rs.state.PendingSwarmStarts = make(map[string]map[string]bool)
	rs.state.PlanRecorded = false
	rs.state.EditedFiles = make(map[string]bool)
	rs.state.ToolStepsUsed = 0
	rs.state.SwarmPostCount = 0
	rs.state.TurnDeadline = time.Time{}
	rs.state.TurnWarnMargin = 0
	rs.state.TurnWrapUpMargin = 0
	rs.state.toolFailCounts = make(map[string]int)
	rs.state.failedTools = make(map[string]bool)
	rs.state.recoveredTools = make(map[string]bool)
	return true
}

// SetSessionToolStepLimit updates the per-turn tool-step cap for a registered session.
// A non-positive maxSteps disables the cap while leaving enforcement flag untouched.
func (s *Server) SetSessionToolStepLimit(sessionID string, maxSteps int) bool {
	rs := s.lookup(sessionID)
	if rs == nil || rs.state == nil {
		return false
	}
	rs.state.mu.Lock()
	defer rs.state.mu.Unlock()
	rs.state.MaxToolSteps = maxSteps
	return true
}

// SetSessionTurnDeadline installs the per-turn soft wall-clock deadline and its warning /
// wrap-up margins for a registered session. A zero deadline disables time-budget enforcement.
func (s *Server) SetSessionTurnDeadline(sessionID string, deadline time.Time, warnMargin, wrapUpMargin time.Duration) bool {
	rs := s.lookup(sessionID)
	if rs == nil || rs.state == nil {
		return false
	}
	rs.state.mu.Lock()
	defer rs.state.mu.Unlock()
	rs.state.TurnDeadline = deadline
	rs.state.TurnWarnMargin = warnMargin
	rs.state.TurnWrapUpMargin = wrapUpMargin
	return true
}

func (s *Server) lookup(sessionID string) *registeredSession {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessions[sessionID]
}

// Authenticate checks that sessionID is registered and token matches in constant time.
// Returns HTTP status (0 on success, 401 when missing, 403 when invalid/cross-session).
func (s *Server) Authenticate(sessionID, authHeader string) int {
	if strings.TrimSpace(authHeader) == "" {
		return http.StatusUnauthorized
	}
	token, ok := strings.CutPrefix(authHeader, "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		return http.StatusUnauthorized
	}
	rs := s.lookup(sessionID)
	if rs == nil {
		return http.StatusForbidden
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(rs.token)) != 1 {
		return http.StatusForbidden
	}
	return 0
}

// CallToolInProcess authenticates an in-process tool invocation using the session's
// IPC bearer token and dispatches it through the standard MCP callTool pipeline.
func (s *Server) CallToolInProcess(ctx context.Context, sessionID, token, toolName string, rawArgs json.RawMessage) (CallToolResult, error) {
	if s == nil {
		return CallToolResult{}, errors.New("mcp: nil server")
	}
	if status := s.Authenticate(sessionID, "Bearer "+token); status != 0 {
		if status == http.StatusUnauthorized {
			return CallToolResult{}, errors.New("mcp: unauthorized in-process tool call")
		}
		if status == http.StatusForbidden {
			return CallToolResult{}, errors.New("mcp: forbidden in-process tool call")
		}
		return CallToolResult{}, fmt.Errorf("mcp: in-process tool call authentication failed (status %d)", status)
	}
	rs := s.lookup(sessionID)
	if rs == nil || rs.state == nil {
		return CallToolResult{}, fmt.Errorf("mcp: unknown session %q", sessionID)
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(rs.token)) != 1 {
		return CallToolResult{}, errors.New("mcp: forbidden in-process tool call")
	}
	res := s.callTool(ctx, rs.state, toolName, rawArgs)
	return res, nil
}
