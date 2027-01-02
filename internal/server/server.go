// Package server implements the Layer 7 HTTP/1.1 REST API, gapless WebSocket event stream,
// Unix socket IPC router, optional :9119 compatibility status listener, and fixture seeder.
package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/AttODao/ace-lab/internal/swarm"
	"github.com/AttODao/ace-lab/internal/web"
	"github.com/coder/websocket"
)

const (
	// MaxJSONBodyBytes caps JSON REST request bodies at 1 MiB.
	MaxJSONBodyBytes int64 = 1 << 20
	// MaxBlobBodyBytes caps raw blob upload payloads at 16 MiB.
	MaxBlobBodyBytes int64 = 16 << 20
	// DefaultStreamBufferSize is the default per-WebSocket EventBus subscriber buffer.
	DefaultStreamBufferSize = 2048
	// DefaultStreamWriteTimeout bounds individual WebSocket frame writes before disconnecting stalled clients.
	DefaultStreamWriteTimeout = 5 * time.Second
	// DefaultAuthCookieName is the default cookie name checked when Options.AuthToken is set.
	DefaultAuthCookieName = "ace_lab_auth"
	// DefaultWebhookDeliveryTTL retains seen X-Forgejo-Delivery / X-Gitea-Delivery replay IDs.
	DefaultWebhookDeliveryTTL = 24 * time.Hour
	// DefaultStopAllTokenTTL bounds the single-use confirmation token for POST /api/v1/workers/stop-all.
	DefaultStopAllTokenTTL = 30 * time.Second
	// DefaultIncidentCooldownSec is the 4-hour default alert cooldown window.
	DefaultIncidentCooldownSec int64 = 14400
	// DefaultHandoffProbeTimeout bounds direct verify_probe execution when unspecified.
	DefaultHandoffProbeTimeout = 10 * time.Second

	profileOverridesSettingKey      = "profile_overrides_v1"
	scheduledJobOverridesSettingKey = "scheduled_job_overrides_v1"
	scheduledJobRunsSettingKey      = "scheduled_job_runs_v1"
)

// SwarmRuntime defines the swarm orchestration contract consumed by Server.
type SwarmRuntime interface {
	mcp.SwarmController
	DeleteRun(ctx context.Context, runID string) error
	CancelAll(ctx context.Context) int
	CancelByOriginSession(ctx context.Context, originSessionID string) int
	ActiveRunCount() int
}

var _ SwarmRuntime = (*swarm.SwarmEngine)(nil)

// Options wires dependencies into Server.
type Options struct {
	Bundle      config.Bundle
	ConfigDir   string
	Store       *db.Store
	Blobs       *blobs.Store
	Policy      *policy.Broker
	Bus         *notify.EventBus
	Outbox      *notify.OutboxWorker
	Quota       quota.Guard
	MCP         *mcp.Server
	ACP         *acp.WorkerManager
	Backend     gate.ExecutionBackend
	GateRunner  *gate.GateRunner
	Checkpoints *ship.CheckpointManager
	Flow        *flow.FlowEngine
	Swarm       SwarmRuntime
	Adjudicator *gate.ProposalAdjudicator
	StaticFS    fs.FS
	Clock       config.Clock
	FixtureMode bool
	ACEBinary   string

	AuthToken             string
	AuthCookieName        string
	AllowedOrigins        []string
	ListenAddr            string
	CompatListenAddr      string
	TrustedProxies        []string
	ShareSigningKey       []byte
	StreamBufferSize      int
	StreamWriteTimeout    time.Duration
	OnReplaySnapshotTaken func()
	OnStreamSubscribed    func()
	OnACPUpdate           func(sessionID string, ev acp.UpdateEvent)
	OnProbeExec           func(argv []string)
	OnError               func(err error)
	TaskRunner            func(ctx context.Context, job config.ScheduledJobConfig) (exitCode int, output string, err error)

	// ExtraRouteGroups mounts additional domain routes onto the primary mux
	// behind securityMiddleware and ahead of the /api/ JSON 404 fallback.
	ExtraRouteGroups []func(*http.ServeMux)
	// WebhookProviders registers or overrides named webhook providers mounted
	// at POST /api/v1/webhooks/{provider} (with "forgejo" pre-registered).
	WebhookProviders map[string]WebhookProvider

	// BaseModelsDirs and ExtraPluginDirs mirror the daemon's plugin discovery
	// roots so settings dry-run validation resolves the same plugin graph.
	BaseModelsDirs  []string
	ExtraPluginDirs []string
	// PluginBootFallbackError records a non-fatal plugin boot failure surfaced
	// to the settings UI so operators can see degraded plugin state.
	PluginBootFallbackError string
	// CredentialProbeClient performs outbound engine credential probes.
	CredentialProbeClient *http.Client

	// CompactionTimeout is an opt-in wall-clock cap (docs/contracts/timeouts.md Class A.2)
	// for Stage 2 LLM summarization inside autoCompactTurn. Default 0 disables the cap so
	// automatic compaction runs directly under turnCtx (bounded by user cancellation and
	// engine activity_timeout_s).
	CompactionTimeout time.Duration

	// StopCheckFailClosed enables explicit fail-closed handling on POST /internal/ipc/stop-check:
	// timeouts, context errors, unavailable ACP runtime, or stop-check hook errors return HTTP 503
	// with decision="deny" instead of silently returning allow. Default false preserves fail-open.
	StopCheckFailClosed bool
	// StopCheckTimeout optionally bounds stop-check evaluation (0 = inherit request context).
	StopCheckTimeout time.Duration
	// StopCheckFn optionally overrides stop-check evaluation (primarily for tests/custom hooks).
	StopCheckFn func(ctx context.Context, sessionID string) (nudge bool, reason string, err error)

	// WorktreeIncludeProvider optionally returns policy-guarded worktreeinclude options
	// applied during ship.PreparePromotedWorktreeWithOptions on projectless session promotion.
	WorktreeIncludeProvider func(projectID, repoPath, worktreePath string) (*ship.WorktreeIncludeOptions, error)
}

// Server serves /api/v1/*, WebSocket /api/v1/stream, optional static SPA assets,
// Unix-socket IPC endpoints, and the optional :9119 compatibility status endpoint.
type Server struct {
	bundle      config.Bundle
	cfg         config.DaemonConfig
	configDir   string
	store       *db.Store
	blobs       *blobs.Store
	policy      *policy.Broker
	bus         *notify.EventBus
	outbox      *notify.OutboxWorker
	quota       quota.Guard
	mcp         *mcp.Server
	acp         *acp.WorkerManager
	backend     gate.ExecutionBackend
	gateRunner  *gate.GateRunner
	checkpoints *ship.CheckpointManager
	flow        *flow.FlowEngine
	swarm       SwarmRuntime
	staticFS    fs.FS
	clock       config.Clock
	fixtureMode bool
	aceBinary   string

	authToken             string
	authCookieName        string
	allowedOrigins        map[string]struct{}
	allowedOriginPatterns []string
	listenAddr            string
	compatListenAddr      string
	trustedProxies        []netip.Prefix
	shareSigningKey       []byte
	streamBufSize         int
	streamWriteTimeout    time.Duration
	onReplaySnapshot      func()
	onStreamSubscribed    func()
	onACPUpdate           func(string, acp.UpdateEvent)
	onProbeExec           func(argv []string)
	onError               func(error)

	extraRouteGroups []func(*http.ServeMux)
	webhookProviders map[string]WebhookProvider

	baseModelsDirs          []string
	extraPluginDirs         []string
	pluginBootFallbackError string
	credentialProbeClient   *http.Client
	compactionTimeout       time.Duration
	stopCheckFailClosed     atomic.Bool
	stopCheckTimeout        time.Duration
	stopCheckFn             func(ctx context.Context, sessionID string) (bool, string, error)
	worktreeIncludeFn       func(projectID, repoPath, worktreePath string) (*ship.WorktreeIncludeOptions, error)

	draining atomic.Bool

	stopTokenMu sync.Mutex
	stopTokens  map[string]time.Time

	passkeyChallengeMu sync.Mutex
	passkeyChallenges  map[string]passkeyChallenge

	wsTicketMu sync.Mutex
	wsTickets  map[string]wsTicket

	ipcTokenMu       sync.Mutex
	ipcTokens        map[string]string
	mcpStates        map[string]*mcp.SessionState
	stagedSkillsDirs map[string]string

	// coord owns every per-session state guard: the ref-counted state-transition mutex
	// (level 1) and the lock-free stop / active-dispatch plane (level 2). It is a pointer
	// because SessionCoordinator embeds mutexes and must never be copied by value.
	coord *SessionCoordinator
	// coordOnce guards the lazy construction in coordinator() so concurrent first calls on a
	// zero-value Server{} literal stay race-free; a coordinator installed by NewServer wins.
	coordOnce sync.Once

	incidentMu sync.Mutex

	webhookMu         sync.Mutex
	webhookDeliveries map[string]time.Time

	wsMu      sync.Mutex
	wsClients map[*websocket.Conn]struct{}

	staticCacheMu sync.RWMutex
	staticCache   map[string]cachedStaticAsset

	settingsWriteMu  sync.Mutex
	settingsMu       sync.RWMutex
	settings         config.UserSettings
	settingsRevision int64

	profilesMu       sync.RWMutex
	profileOverrides map[string]config.ModelBehaviorProfile

	taskMu        sync.RWMutex
	taskOverrides map[string]config.ScheduledJobOverride
	taskRuns      map[string]config.ScheduledJobRunRecord

	taskRunMu      sync.Mutex
	activeTaskRuns map[string]bool
	taskRunner     func(context.Context, config.ScheduledJobConfig) (int, string, error)

	knowledgeMu sync.Mutex

	adjudicatorMu sync.RWMutex
	adjudicator   *gate.ProposalAdjudicator

	consolidateMu  sync.Mutex
	consolidateJob *consolidateJobStatus

	sideSessionMu sync.Mutex

	autoTitleMu  sync.Mutex
	autoTitleGen map[string]uint64

	// gcSemOnce lazily initialises gcSem; gcSem is a 1-buffered semaphore that
	// serializes storage GC so the periodic daemon GC and POST /api/v1/ops/gc
	// never run concurrently. A channel (rather than a sync.Mutex) is used so
	// waiters can abort as soon as their context is cancelled during shutdown.
	gcSemOnce sync.Once
	gcSem     chan struct{}

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup

	mux       *http.ServeMux
	compatMux *http.ServeMux
	ipcMux    *http.ServeMux
}

// acquireGCLock serialises storage GC runs. It returns a release func once the
// semaphore slot is held, or ctx.Err() if the context is cancelled while waiting
// so periodic sweep goroutines exit promptly during daemon shutdown instead of
// blocking bgWG.Wait() behind an in-flight HTTP POST /api/v1/ops/gc.
func (s *Server) acquireGCLock(ctx context.Context) (func(), error) {
	s.gcSemOnce.Do(func() {
		s.gcSem = make(chan struct{}, 1)
	})
	sem := s.gcSem
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// New constructs a Server with all routes registered.
func New(opts Options) (*Server, error) {
	if opts.Store == nil {
		return nil, errors.New("server: db store is required")
	}
	if opts.Clock == nil {
		opts.Clock = config.RealClock{}
	}
	if opts.Policy == nil {
		var pOpts []policy.Option
		if opts.ConfigDir != "" {
			pOpts = append(pOpts, policy.WithConfigDir(opts.ConfigDir))
		}
		opts.Policy = policy.NewBroker(&opts.Bundle.Daemon, pOpts...)
	}
	if opts.Bus == nil {
		opts.Bus = notify.NewEventBus(DefaultStreamBufferSize)
	}
	if opts.StreamBufferSize <= 0 {
		opts.StreamBufferSize = DefaultStreamBufferSize
	}
	if opts.StreamWriteTimeout <= 0 {
		opts.StreamWriteTimeout = DefaultStreamWriteTimeout
	}
	cookieName := strings.TrimSpace(opts.AuthCookieName)
	if cookieName == "" {
		cookieName = DefaultAuthCookieName
	}

	rawOrigins := opts.AllowedOrigins
	if len(rawOrigins) == 0 {
		rawOrigins = opts.Bundle.Daemon.AllowedOrigins
	}
	allowedOrigins, allowedOriginPatterns := normalizeAllowedOrigins(rawOrigins)

	rawTrustedProxies := opts.TrustedProxies
	if rawTrustedProxies == nil {
		rawTrustedProxies = opts.Bundle.Daemon.TrustedProxies
	}
	trustedProxies, err := parseTrustedProxies(rawTrustedProxies)
	if err != nil {
		return nil, err
	}
	listenAddr := strings.TrimSpace(opts.ListenAddr)
	if listenAddr == "" {
		listenAddr = strings.TrimSpace(opts.Bundle.Daemon.ListenAddr)
	}
	compatListenAddr := strings.TrimSpace(opts.CompatListenAddr)
	if compatListenAddr == "" {
		compatListenAddr = strings.TrimSpace(opts.Bundle.Daemon.CompatStatusListen)
	}
	var shareKey []byte
	if len(opts.ShareSigningKey) > 0 {
		shareKey = slices.Clone(opts.ShareSigningKey)
	} else if opts.AuthToken != "" {
		mac := hmac.New(sha256.New, []byte(opts.AuthToken))
		mac.Write([]byte("ace-lab:share-link-signing-key:v1"))
		shareKey = mac.Sum(nil)
	} else {
		shareKey = make([]byte, 32)
		if _, rerr := rand.Read(shareKey); rerr != nil {
			return nil, fmt.Errorf("server: generate share signing key: %w", rerr)
		}
	}

	providers := make(map[string]WebhookProvider, len(opts.WebhookProviders)+1)
	for name, prov := range opts.WebhookProviders {
		k := strings.TrimSpace(name)
		if k != "" && prov != nil {
			providers[k] = prov
		}
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	s := &Server{
		bundle:                opts.Bundle,
		cfg:                   opts.Bundle.Daemon,
		configDir:             opts.ConfigDir,
		store:                 opts.Store,
		blobs:                 opts.Blobs,
		policy:                opts.Policy,
		bus:                   opts.Bus,
		outbox:                opts.Outbox,
		quota:                 opts.Quota,
		mcp:                   opts.MCP,
		acp:                   opts.ACP,
		backend:               opts.Backend,
		gateRunner:            opts.GateRunner,
		checkpoints:           opts.Checkpoints,
		flow:                  opts.Flow,
		swarm:                 opts.Swarm,
		adjudicator:           opts.Adjudicator,
		staticFS:              opts.StaticFS,
		clock:                 opts.Clock,
		fixtureMode:           opts.FixtureMode,
		aceBinary:             opts.ACEBinary,
		authToken:             opts.AuthToken,
		authCookieName:        cookieName,
		allowedOrigins:        allowedOrigins,
		allowedOriginPatterns: allowedOriginPatterns,
		listenAddr:            listenAddr,
		compatListenAddr:      compatListenAddr,
		trustedProxies:        trustedProxies,
		shareSigningKey:       shareKey,
		streamBufSize:         opts.StreamBufferSize,
		streamWriteTimeout:    opts.StreamWriteTimeout,
		onReplaySnapshot:      opts.OnReplaySnapshotTaken,
		onStreamSubscribed:    opts.OnStreamSubscribed,
		onACPUpdate:           opts.OnACPUpdate,
		onProbeExec:           opts.OnProbeExec,
		onError:               opts.OnError,
		extraRouteGroups:      slices.Clone(opts.ExtraRouteGroups),
		webhookProviders:      providers,
		stopTokens:            make(map[string]time.Time),
		passkeyChallenges:     make(map[string]passkeyChallenge),
		wsTickets:             make(map[string]wsTicket),
		ipcTokens:             make(map[string]string),
		mcpStates:             make(map[string]*mcp.SessionState),
		stagedSkillsDirs:      make(map[string]string),
		webhookDeliveries:     make(map[string]time.Time),
		wsClients:             make(map[*websocket.Conn]struct{}),
		staticCache:           make(map[string]cachedStaticAsset),
		settings:              config.DefaultUserSettings(),
		profileOverrides:      make(map[string]config.ModelBehaviorProfile),
		taskOverrides:         make(map[string]config.ScheduledJobOverride),
		taskRuns:              make(map[string]config.ScheduledJobRunRecord),
		activeTaskRuns:        make(map[string]bool),
		taskRunner:            opts.TaskRunner,
		autoTitleGen:          make(map[string]uint64),
		bgCtx:                 bgCtx,
		bgCancel:              bgCancel,
		mux:                   http.NewServeMux(),
		compatMux:             http.NewServeMux(),
		ipcMux:                http.NewServeMux(),
	}
	s.baseModelsDirs = slices.Clone(opts.BaseModelsDirs)
	s.extraPluginDirs = slices.Clone(opts.ExtraPluginDirs)
	s.pluginBootFallbackError = opts.PluginBootFallbackError
	s.credentialProbeClient = opts.CredentialProbeClient
	if opts.CompactionTimeout > 0 {
		s.compactionTimeout = opts.CompactionTimeout
	}
	s.stopCheckFailClosed.Store(opts.StopCheckFailClosed)
	if opts.StopCheckTimeout > 0 {
		s.stopCheckTimeout = opts.StopCheckTimeout
	}
	s.stopCheckFn = opts.StopCheckFn
	s.worktreeIncludeFn = opts.WorktreeIncludeProvider
	s.coord = newSessionCoordinator()
	if loadedSettings, _, loadErr := s.store.LoadUserSettings(context.Background()); loadErr != nil {
		s.reportErr(loadErr)
	} else {
		s.settings = loadedSettings
	}
	var loadedProfiles map[string]config.ModelBehaviorProfile
	if found, loadErr := s.store.LoadAppSettingJSON(context.Background(), profileOverridesSettingKey, &loadedProfiles); loadErr != nil {
		s.reportErr(loadErr)
	} else if found {
		for id, prof := range loadedProfiles {
			base, ok := s.bundle.Profiles[id]
			if !ok {
				continue
			}
			cp := cloneModelBehaviorProfile(prof)
			if cp.ProfileID == "" {
				cp.ProfileID = base.ProfileID
			}
			if cp.ProfileID == "" {
				cp.ProfileID = id
			}
			cp.Inherits = base.Inherits
			s.profileOverrides[id] = cp
		}
	}
	var loadedTaskOverrides map[string]config.ScheduledJobOverride
	if found, loadErr := s.store.LoadAppSettingJSON(context.Background(), scheduledJobOverridesSettingKey, &loadedTaskOverrides); loadErr != nil {
		s.reportErr(loadErr)
	} else if found {
		for id, ov := range loadedTaskOverrides {
			if _, ok := s.findScheduledJob(id); !ok {
				continue
			}
			if ov.Enabled == nil && ov.Schedule == nil && ov.Description == nil {
				continue
			}
			s.taskOverrides[id] = cloneScheduledJobOverride(ov)
		}
	}
	var loadedTaskRuns map[string]config.ScheduledJobRunRecord
	if found, loadErr := s.store.LoadAppSettingJSON(context.Background(), scheduledJobRunsSettingKey, &loadedTaskRuns); loadErr != nil {
		s.reportErr(loadErr)
	} else if found {
		for id, rec := range loadedTaskRuns {
			s.taskRuns[id] = rec
		}
	}
	s.applyRuntimeConcurrency(s.settings)
	if _, hasForgejo := s.webhookProviders["forgejo"]; !hasForgejo {
		s.webhookProviders["forgejo"] = forgejoWebhookProvider{server: s}
	}

	s.wireWaitingExecCallback(s.backend)
	if s.mcp != nil {
		if err := s.mcp.SetParentContextProvider(s); err != nil {
			s.reportErr(err)
		}
		s.mcp.SetSwarmReviewPolicyProvider(s.ResolveSessionSwarmReviewPolicyForProject)
	}
	s.registerRoutes()
	s.registerCompatRoutes()
	s.registerIPCRoutes()
	return s, nil
}

type activeDispatch struct {
	cancel          context.CancelFunc
	done            chan struct{}
	gen             uint64
	stoppedByCaller atomic.Bool
}

type waitingExecClearNotifier interface {
	SetOnWaitingExecCleared(fn func(sessionID, leaseID string))
}

type waitingExecTurnActiveChecker interface {
	SetIsTurnActive(fn func(string) bool)
}

type sessionExecInspector interface {
	HasActiveSessionExec(sessionID, leaseID string) bool
}

// backendUnwrapper is implemented by custom ExecutionBackend wrappers that front other
// backends (for example the daemon's backendRouter). The server recurses through
// UnwrapBackends so inner executors still receive SetIsTurnActive/SetOnWaitingExecCleared,
// concurrency limits, and StopAll.
type backendUnwrapper interface {
	UnwrapBackends() []gate.ExecutionBackend
}

type concurrencyLimiter interface {
	SetConcurrencyLimits(light, heavy int)
}

func (s *Server) defaultConcurrency() (maxWarm, light, heavy int) {
	maxWarm = s.cfg.MaxWarmWorkers
	if maxWarm < 1 {
		maxWarm = 3
	}
	light = s.cfg.Execution.LightConcurrency
	if light < 1 {
		light = 4
	}
	heavy = s.cfg.Execution.HeavyConcurrency
	if heavy < 1 {
		heavy = 1
	}
	return maxWarm, light, heavy
}

func (s *Server) effectiveConcurrencyFor(settings config.UserSettings) (maxWarm, light, heavy int) {
	maxWarm, light, heavy = s.defaultConcurrency()
	if settings.MaxWarmWorkers > 0 {
		maxWarm = settings.MaxWarmWorkers
	}
	if settings.LightConcurrency > 0 {
		light = settings.LightConcurrency
	}
	if settings.HeavyConcurrency > 0 {
		heavy = settings.HeavyConcurrency
	}
	return maxWarm, light, heavy
}

// EffectiveConcurrency returns the effective (maxWarm, light, heavy) concurrency limits,
// applying positive persisted UserSettings overrides on top of config.toml defaults.
func (s *Server) EffectiveConcurrency() (maxWarm, light, heavy int) {
	cur, _ := s.CurrentSettings()
	return s.effectiveConcurrencyFor(cur)
}

// EffectiveRetention returns the effective (flowSessionSec, flowNodeSec, flowNodeAutoDismissSec, sessionAutoArchiveSec)
// retention durations in seconds, applying persisted UserSettings overrides on top of defaults.
func (s *Server) EffectiveRetention() (flowSessionSec, flowNodeSec, flowNodeAutoDismissSec, sessionAutoArchiveSec int64) {
	cur, _ := s.CurrentSettings()
	return config.EffectiveFlowSessionRetentionSec(cur),
		config.EffectiveFlowNodeRetentionSec(cur),
		config.EffectiveFlowNodeAutoDismissSec(cur),
		config.EffectiveSessionAutoArchiveSec(cur)
}

func (s *Server) quotaBucketsTelemetry(ctx context.Context) []quota.BucketTelemetry {
	if s == nil || s.quota == nil {
		return []quota.BucketTelemetry{}
	}
	if ts, ok := s.quota.(quota.TelemetrySnapshotter); ok {
		if ctx == nil {
			ctx = context.Background()
		}
		if snaps := ts.BucketTelemetrySnapshot(ctx); len(snaps) > 0 {
			return snaps
		}
	}
	return []quota.BucketTelemetry{}
}

func applyBackendConcurrency(b gate.ExecutionBackend, light, heavy int) {
	if b == nil {
		return
	}
	if cl, ok := b.(concurrencyLimiter); ok {
		cl.SetConcurrencyLimits(light, heavy)
		return
	}
	if router, ok := b.(*gate.ExecutionRouter); ok {
		if router == nil {
			return
		}
		applyBackendConcurrency(router.Local, light, heavy)
		applyBackendConcurrency(router.Offload, light, heavy)
		for _, extra := range router.Extra {
			applyBackendConcurrency(extra, light, heavy)
		}
		return
	}
	if u, ok := b.(backendUnwrapper); ok && u != nil {
		for _, child := range u.UnwrapBackends() {
			applyBackendConcurrency(child, light, heavy)
		}
	}
}

func (s *Server) applyRuntimeConcurrency(settings config.UserSettings) {
	maxWarm, light, heavy := s.effectiveConcurrencyFor(settings)
	if s.acp != nil {
		s.acp.SetMaxWarmWorkers(maxWarm)
	}
	if s.backend != nil {
		applyBackendConcurrency(s.backend, light, heavy)
	}
}

// coordinator returns the per-session coordinator, constructing one on demand so a bare
// Server{} literal that never went through NewServer still cannot nil-panic. Construction is
// guarded by coordOnce so concurrent first calls on a zero-value Server{} are race-free, and a
// coordinator already installed by NewServer is returned unchanged.
func (s *Server) coordinator() *SessionCoordinator {
	s.coordOnce.Do(func() {
		if s.coord == nil {
			s.coord = newSessionCoordinator()
		}
	})
	return s.coord
}

func (s *Server) hasActiveDispatch(sessionID string) bool {
	if s.coordinator().ActiveDispatch(sessionID) != nil {
		return true
	}
	return s.acp != nil && s.acp.HasActiveTurn(sessionID)
}

func backendHasActiveSessionExec(b gate.ExecutionBackend, sessionID, leaseID string) bool {
	if b == nil {
		return false
	}
	if insp, ok := b.(sessionExecInspector); ok {
		return insp.HasActiveSessionExec(sessionID, leaseID)
	}
	if u, ok := b.(backendUnwrapper); ok && u != nil {
		for _, child := range u.UnwrapBackends() {
			if backendHasActiveSessionExec(child, sessionID, leaseID) {
				return true
			}
		}
	}
	return false
}

func (s *Server) hasActiveSessionExec(sessionID, leaseID string) bool {
	if s == nil || s.backend == nil {
		return false
	}
	return backendHasActiveSessionExec(s.backend, sessionID, leaseID)
}

const (
	attentionSQLRetryAttempts = 5
	attentionSQLRetryDelay    = 10 * time.Millisecond
)

func isSQLiteBusyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "sqlite_locked") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

func (s *Server) execAttentionSQLWithRetry(ctx context.Context, fn func(context.Context) (sql.Result, error)) (sql.Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	clk := s.clock
	if clk == nil {
		clk = config.RealClock{}
	}
	var (
		res sql.Result
		err error
	)
	for attempt := 0; attempt < attentionSQLRetryAttempts; attempt++ {
		res, err = fn(ctx)
		if err == nil || !isSQLiteBusyErr(err) {
			return res, err
		}
		if attempt+1 < attentionSQLRetryAttempts {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-clk.After(attentionSQLRetryDelay):
			}
		}
	}
	return res, err
}

type staleAttentionCandidate struct {
	id             string
	attentionState string
	leaseID        string
	turnCount      int
	updatedAt      int64
	source         string
	flowNodeID     string
}

// ReconcileStaleRunningSessions inspects SQLite for sessions stranded in 'running' or
// 'waiting_exec' beyond grace whose runtime owners (SessionCoordinator.ActiveDispatch,
// WorkerManager.HasActiveTurn, ExecutionBackend.HasActiveSessionExec, and active SQLite
// flow_nodes) are all inactive. Each confirmed orphan is healed back to 'idle' via an
// atomic 5-tuple CAS (id, attention_state, turn_count, updated_at, execution_lease_id) that
// also clears acp_session_ref and frozen_prefix_sha256, followed by a
// session_updated("reconciled_idle") notification and prompt_queue drain for interactive
// sessions.
func (s *Server) ReconcileStaleRunningSessions(ctx context.Context, grace time.Duration) (int, error) {
	if s == nil || s.store == nil {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	clk := s.clock
	if clk == nil {
		clk = config.RealClock{}
	}
	nowUnix := clk.Now().Unix()

	query := `
		SELECT id, attention_state, COALESCE(execution_lease_id, ''), turn_count, updated_at,
		       COALESCE(source, ''), COALESCE(flow_node_id, '')
		FROM sessions
		WHERE attention_state IN ('running', 'waiting_exec')`
	args := make([]any, 0, 1)
	if grace > 0 {
		query += ` AND updated_at <= ?`
		args = append(args, nowUnix-int64(grace.Seconds()))
	}
	query += `
		  AND (
			NOT (COALESCE(source, '') = 'flow' OR TRIM(COALESCE(flow_node_id, '')) != '')
			OR NOT EXISTS (
				SELECT 1 FROM flow_nodes fn
				WHERE fn.worker_session_id = sessions.id
				  AND fn.status IN ('queued', 'running')
			)
		  );`

	rows, err := s.store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	var candidates []staleAttentionCandidate
	for rows.Next() {
		var c staleAttentionCandidate
		if serr := rows.Scan(&c.id, &c.attentionState, &c.leaseID, &c.turnCount, &c.updatedAt, &c.source, &c.flowNodeID); serr != nil {
			if cerr := rows.Close(); cerr != nil {
				return 0, errors.Join(serr, cerr)
			}
			return 0, serr
		}
		candidates = append(candidates, c)
	}
	if rerr := rows.Err(); rerr != nil {
		if cerr := rows.Close(); cerr != nil {
			return 0, errors.Join(rerr, cerr)
		}
		return 0, rerr
	}
	if cerr := rows.Close(); cerr != nil {
		return 0, cerr
	}

	recovered := 0
	var errs []error
	hasActiveExec := func(sessionID, leaseID string) bool {
		if s.hasActiveSessionExec(sessionID, leaseID) {
			return true
		}
		return leaseID != "" && s.hasActiveSessionExec(sessionID, "")
	}
	for _, cand := range candidates {
		if cerr := ctx.Err(); cerr != nil {
			return recovered, cerr
		}
		if s.coordinator().IsStopping(cand.id) || s.hasActiveDispatch(cand.id) || hasActiveExec(cand.id, cand.leaseID) {
			continue
		}
		isFlowWorker := cand.source == "flow" || strings.TrimSpace(cand.flowNodeID) != ""

		didRecover := false
		terr := s.coordinator().WithTransition(ctx, cand.id, func(tctx context.Context) error {
			if s.coordinator().IsStopping(cand.id) || s.hasActiveDispatch(cand.id) || hasActiveExec(cand.id, cand.leaseID) {
				return nil
			}
			dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(tctx), 5*time.Second)
			defer dbCancel()
			res, uerr := s.execAttentionSQLWithRetry(dbCtx, func(c context.Context) (sql.Result, error) {
				return s.store.Writer().ExecContext(c, `
					UPDATE sessions
					SET attention_state = 'idle', execution_lease_id = NULL, acp_session_ref = NULL, frozen_prefix_sha256 = NULL, updated_at = ?
					WHERE id = ? AND attention_state = ? AND turn_count = ? AND updated_at = ?
					  AND COALESCE(execution_lease_id, '') = ?
					  AND (
						NOT (COALESCE(source, '') = 'flow' OR TRIM(COALESCE(flow_node_id, '')) != '')
						OR NOT EXISTS (
							SELECT 1 FROM flow_nodes fn
							WHERE fn.worker_session_id = sessions.id
							  AND fn.status IN ('queued', 'running')
						)
					  );`,
					nowUnix, cand.id, cand.attentionState, cand.turnCount, cand.updatedAt, cand.leaseID,
				)
			})
			if uerr != nil {
				return uerr
			}
			affected, aerr := res.RowsAffected()
			if aerr != nil {
				return aerr
			}
			didRecover = affected > 0
			return nil
		})
		if terr != nil {
			if ctx.Err() != nil {
				return recovered, ctx.Err()
			}
			errs = append(errs, terr)
			continue
		}
		if didRecover {
			recovered++
			log.Printf("server: reconciled orphaned session=%s prev_state=%s lease=%q turn=%d -> idle",
				cand.id, cand.attentionState, cand.leaseID, cand.turnCount)
			s.publishSessionUpdated(cand.id, "reconciled_idle", nowUnix)
			if !isFlowWorker && !s.fixtureMode && s.acp != nil && !s.IsDraining() {
				s.tryDrainPromptQueue(ctx, cand.id, false)
			}
		}
	}
	return recovered, errors.Join(errs...)
}

// StartAttentionReconciler launches a background goroutine tracked by s.bgWG that
// periodically runs ReconcileStaleRunningSessions every interval with the given grace
// window until ctx or s.bgCtx is cancelled. Non-positive interval is a no-op.
func (s *Server) StartAttentionReconciler(ctx context.Context, interval, grace time.Duration) {
	if s == nil || interval <= 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	clk := s.clock
	if clk == nil {
		clk = config.RealClock{}
	}
	nextTick := clk.After(interval)
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		if s.bgCtx != nil {
			if s.bgCtx.Err() != nil {
				return
			}
			stopBG := context.AfterFunc(s.bgCtx, cancel)
			defer stopBG()
		}
		for {
			select {
			case <-runCtx.Done():
				return
			case <-nextTick:
			}
			if runCtx.Err() != nil || s.IsDraining() {
				return
			}
			if _, err := s.ReconcileStaleRunningSessions(runCtx, grace); err != nil && !errors.Is(err, context.Canceled) {
				s.reportErr(err)
			}
			nextTick = clk.After(interval)
		}
	}()
}

func (s *Server) beginStoppingSession(sessionID string) {
	s.coordinator().BeginStopping(sessionID)
}

func (s *Server) endStoppingSession(sessionID string) {
	s.coordinator().EndStopping(sessionID)
}

// acquireSessionTransition takes the level-1 per-session state-transition mutex and returns
// its release func. It is used for the short validate-and-apply critical section of an
// attention_state transition and must never span an in-flight LLM turn.
func (s *Server) acquireSessionTransition(sessionID string) func() {
	return s.coordinator().AcquireTransition(sessionID)
}

func (s *Server) wireWaitingExecCallback(b gate.ExecutionBackend) {
	if b == nil {
		return
	}
	wiredClear, wiredTurnActive := false, false
	if n, ok := b.(waitingExecClearNotifier); ok {
		n.SetOnWaitingExecCleared(s.onWaitingExecCleared)
		wiredClear = true
	}
	if t, ok := b.(waitingExecTurnActiveChecker); ok {
		t.SetIsTurnActive(s.hasActiveDispatch)
		wiredTurnActive = true
	}
	if router, ok := b.(*gate.ExecutionRouter); ok {
		if router == nil {
			return
		}
		s.wireWaitingExecCallback(router.Local)
		s.wireWaitingExecCallback(router.Offload)
		for _, extra := range router.Extra {
			s.wireWaitingExecCallback(extra)
		}
		return
	}
	// Custom wrappers (for example the daemon's backendRouter) are not *ExecutionRouter,
	// so recurse through UnwrapBackends whenever either callback was not wired directly.
	if u, ok := b.(backendUnwrapper); ok && u != nil && !(wiredClear && wiredTurnActive) {
		for _, child := range u.UnwrapBackends() {
			s.wireWaitingExecCallback(child)
		}
	}
}

func stopAllBackend(ctx context.Context, b gate.ExecutionBackend) error {
	if b == nil {
		return nil
	}
	if sa, ok := b.(interface{ StopAll(context.Context) error }); ok {
		return sa.StopAll(ctx)
	}
	if router, ok := b.(*gate.ExecutionRouter); ok {
		if router == nil {
			return nil
		}
		var errs []error
		if err := stopAllBackend(ctx, router.Local); err != nil {
			errs = append(errs, err)
		}
		if err := stopAllBackend(ctx, router.Offload); err != nil {
			errs = append(errs, err)
		}
		for _, extra := range router.Extra {
			if err := stopAllBackend(ctx, extra); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	if u, ok := b.(backendUnwrapper); ok && u != nil {
		var errs []error
		for _, child := range u.UnwrapBackends() {
			if err := stopAllBackend(ctx, child); err != nil {
				errs = append(errs, err)
			}
		}
		if sd, sok := b.(interface{ Shutdown(context.Context) error }); sok {
			if err := sd.Shutdown(ctx); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	if sd, ok := b.(interface{ Shutdown(context.Context) error }); ok {
		return sd.Shutdown(ctx)
	}
	return nil
}

func (s *Server) onWaitingExecCleared(sessionID, leaseID string) {
	if s.bgCtx.Err() != nil {
		return
	}
	if s.coordinator().ShouldSkipWaitingExecClear(sessionID) {
		return
	}
	row, err := s.loadSessionRow(s.bgCtx, sessionID)
	if err != nil {
		if !errors.Is(err, db.ErrSessionNotFound) && !errors.Is(err, context.Canceled) {
			s.reportErr(err)
		}
		return
	}
	nowUnix := s.clock.Now().Unix()
	var payloadJSON *string
	if trimmedLease := strings.TrimSpace(leaseID); trimmedLease != "" {
		if b, merr := json.Marshal(map[string]any{"lease_id": trimmedLease}); merr == nil {
			pj := string(b)
			payloadJSON = &pj
		} else {
			s.reportErr(merr)
		}
	}
	if _, eerr := s.recordAndPublishEvent(s.bgCtx, db.EventRecord{
		SessionID:   sessionID,
		TurnSeq:     row.TurnCount,
		Layer:       1,
		Kind:        "state_delta",
		SummaryText: "Background execution completed.",
		PayloadJSON: payloadJSON,
		CreatedAt:   nowUnix,
	}); eerr != nil && !errors.Is(eerr, context.Canceled) {
		s.reportErr(eerr)
	}
	s.publishSessionUpdated(sessionID, "waiting_exec_cleared", nowUnix)
	if !s.fixtureMode && s.acp != nil && !s.IsDraining() {
		s.tryDrainPromptQueue(s.bgCtx, sessionID, false)
	}
}

func (s *Server) registerActiveDispatch(sessionID string) (context.Context, *activeDispatch) {
	return s.coordinator().RegisterActiveDispatch(sessionID, s.bgCtx)
}

func (s *Server) finishActiveDispatch(sessionID string, d *activeDispatch) {
	s.coordinator().FinishActiveDispatch(sessionID, d)
}

func (s *Server) cancelActiveDispatchForStop(sessionID string) *activeDispatch {
	return s.coordinator().CancelActiveDispatchForStop(sessionID)
}

// Handler returns the main HTTP/WS handler for /api/v1/* and optional embedded SPA assets,
// wrapped in CSWSH/CSRF origin checks and optional constant-time bearer/cookie verification.
func (s *Server) Handler() http.Handler {
	return s.securityMiddleware(s.mux)
}

// CompatStatusHandler returns the optional compatibility status listener handler (GET /api/status).
func (s *Server) CompatStatusHandler() http.Handler {
	return s.compatMux
}

// IPCHandler returns the Unix domain socket handler (/internal/ipc/mcp, /internal/ipc/pre-tool-use,
// /internal/ipc/steer-drained, and /internal/ipc/stop-check).
func (s *Server) IPCHandler() http.Handler {
	return s.ipcMux
}

// SetProposalAdjudicator sets or replaces the optional ProposalAdjudicator used by RunConsolidation.
func (s *Server) SetProposalAdjudicator(adj *gate.ProposalAdjudicator) {
	if s == nil {
		return
	}
	s.adjudicatorMu.Lock()
	s.adjudicator = adj
	s.adjudicatorMu.Unlock()
}

func (s *Server) getProposalAdjudicator() *gate.ProposalAdjudicator {
	if s == nil {
		return nil
	}
	s.adjudicatorMu.RLock()
	adj := s.adjudicator
	s.adjudicatorMu.RUnlock()
	return adj
}

func (s *Server) lookupSessionIPCToken(sessionID string) (string, bool) {
	s.ipcTokenMu.Lock()
	tok, ok := s.ipcTokens[sessionID]
	s.ipcTokenMu.Unlock()
	if ok && strings.TrimSpace(tok) != "" {
		return tok, true
	}
	return "", false
}

// SetDraining switches gateway_state to "draining" for shutdown and /api/status reporting.
func (s *Server) SetDraining(draining bool) {
	s.draining.Store(draining)
}

// IsDraining reports whether the server is draining and rejecting new turn dispatches.
func (s *Server) IsDraining() bool {
	return s.draining.Load()
}

// Shutdown cancels background server tasks (flows, turns) and waits for them to complete.
func (s *Server) Shutdown(ctx context.Context) error {
	s.consolidateMu.Lock()
	s.SetDraining(true)
	s.bgCancel()
	s.consolidateMu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.bgWG.Wait()
	}()
	select {
	case <-done:
		s.cleanupAllStagedSkillsDirs()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func removeReadOnlyDirTree(dir string) error {
	cleanDir := strings.TrimSpace(dir)
	if cleanDir == "" {
		return nil
	}
	info, err := os.Lstat(cleanDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return os.Remove(cleanDir)
	}
	if info.IsDir() {
		if werr := filepath.WalkDir(cleanDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			if d.IsDir() {
				if cerr := os.Chmod(p, 0o700); cerr != nil && !errors.Is(cerr, os.ErrNotExist) {
					return cerr
				}
			}
			return nil
		}); werr != nil {
			return werr
		}
	}
	return os.RemoveAll(cleanDir)
}

func (s *Server) trackStagedSkillsDir(sessionID, addDir string) {
	sid := strings.TrimSpace(sessionID)
	dir := strings.TrimSpace(addDir)
	if sid == "" || dir == "" {
		return
	}
	s.ipcTokenMu.Lock()
	if s.stagedSkillsDirs == nil {
		s.stagedSkillsDirs = make(map[string]string)
	}
	s.stagedSkillsDirs[sid] = dir
	s.ipcTokenMu.Unlock()
}

func (s *Server) cleanupSessionSkillsDir(sessionID string) {
	s.ipcTokenMu.Lock()
	dir := s.stagedSkillsDirs[sessionID]
	delete(s.stagedSkillsDirs, sessionID)
	s.ipcTokenMu.Unlock()
	if dir != "" {
		if err := removeReadOnlyDirTree(dir); err != nil {
			s.reportErr(err)
		}
	}
}

func (s *Server) cleanupAllStagedSkillsDirs() {
	s.ipcTokenMu.Lock()
	dirs := make([]string, 0, len(s.stagedSkillsDirs))
	for k, dir := range s.stagedSkillsDirs {
		if dir != "" {
			dirs = append(dirs, dir)
		}
		delete(s.stagedSkillsDirs, k)
	}
	s.ipcTokenMu.Unlock()
	for _, dir := range dirs {
		if err := removeReadOnlyDirTree(dir); err != nil {
			s.reportErr(err)
		}
	}
}

// SyncProjects inserts configured projects from config.toml into the SQLite projects table
// without overwriting existing runtime edits.
func (s *Server) SyncProjects(ctx context.Context) error {
	deleted, err := s.store.LoadDeletedProjectIDs(ctx)
	if err != nil {
		return fmt.Errorf("server: load deleted project IDs: %w", err)
	}
	nowUnix := s.clock.Now().Unix()
	for _, p := range s.cfg.Projects {
		if deleted[strings.TrimSpace(p.ID)] {
			continue
		}
		tags := p.CapabilityTags
		if tags == nil {
			tags = []string{}
		}
		tagsJSON, err := json.Marshal(tags)
		if err != nil {
			return fmt.Errorf("server: marshal capability_tags for %s: %w", p.ID, err)
		}
		var pinned any
		if p.PinnedRank != nil {
			pinned = *p.PinnedRank
		}
		var planRounds any
		if p.PlanSwarmReviewRounds != nil {
			planRounds = *p.PlanSwarmReviewRounds
		}
		var implRounds any
		if p.ImplSwarmReviewRounds != nil {
			implRounds = *p.ImplSwarmReviewRounds
		}
		if _, err := s.store.Writer().ExecContext(ctx, `
			INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, pinned_rank, plan_swarm_review_rounds, impl_swarm_review_rounds, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO NOTHING;`,
			p.ID, p.Monogram, p.CategoryGlyph, p.DisplayName, p.RootPath, string(tagsJSON), p.AccentToken, pinned, planRounds, implRounds, nowUnix,
		); err != nil {
			return fmt.Errorf("server: sync project %s: %w", p.ID, err)
		}
	}
	return nil
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/v1/auth/status", s.handleAuthStatus)
	s.mux.HandleFunc("POST /api/v1/auth/session", s.handleAuthSession)
	s.mux.HandleFunc("POST /api/v1/auth/logout", s.handleAuthLogout)
	s.mux.HandleFunc("GET /api/v1/auth/passkeys", s.handleListPasskeys)
	s.mux.HandleFunc("POST /api/v1/auth/passkeys/register/options", s.handlePasskeyRegisterOptions)
	s.mux.HandleFunc("POST /api/v1/auth/passkeys/register/finish", s.handlePasskeyRegisterFinish)
	s.mux.HandleFunc("PATCH /api/v1/auth/passkeys/{id}", s.handleRenamePasskey)
	s.mux.HandleFunc("DELETE /api/v1/auth/passkeys/{id}", s.handleDeletePasskey)
	s.mux.HandleFunc("POST /api/v1/auth/passkeys/login/options", s.handlePasskeyLoginOptions)
	s.mux.HandleFunc("POST /api/v1/auth/passkeys/login/finish", s.handlePasskeyLoginFinish)
	s.mux.HandleFunc("GET /api/v1/bootstrap", s.handleBootstrap)
	s.mux.HandleFunc("GET /api/v1/drafts", s.handleGetDrafts)
	s.mux.HandleFunc("PUT /api/v1/drafts/prompts/{id}", s.handlePutPromptDraft)
	s.mux.HandleFunc("DELETE /api/v1/drafts/prompts/{id}", s.handleDeletePromptDraft)
	s.mux.HandleFunc("PUT /api/v1/drafts/sessions/{id}", s.handlePutSessionDraftInput)
	s.mux.HandleFunc("DELETE /api/v1/drafts/sessions/{id}", s.handleDeleteSessionDraftInput)
	s.mux.HandleFunc("GET /api/v1/stream", s.handleStreamWS)
	s.mux.HandleFunc("GET /api/v1/settings", s.handleGetSettings)
	s.mux.HandleFunc("PATCH /api/v1/settings", s.handlePatchSettings)
	s.mux.HandleFunc("DELETE /api/v1/settings", s.handleDeleteSettings)
	s.mux.HandleFunc("PUT /api/v1/settings/credentials/{engineID}", s.handlePutEngineCredential)
	s.mux.HandleFunc("DELETE /api/v1/settings/credentials/{engineID}", s.handleDeleteEngineCredential)
	s.mux.HandleFunc("POST /api/v1/settings/credentials/{engineID}/test", s.handleTestEngineCredential)

	s.registerSessionRoutes()
	s.registerAuthAndShareRoutes()
	s.registerProjectRoutes()
	s.registerBlobRoutes()
	s.registerFlowRoutes()
	s.registerSwarmRoutes()
	s.registerOpsRoutes()
	s.registerWebhookRoutes()

	for _, reg := range s.extraRouteGroups {
		if reg != nil {
			reg(s.mux)
		}
	}

	// Return uniform JSON 404 for unknown API paths instead of SPA fallback.
	s.mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONError(w, http.StatusNotFound, "not_found", "API endpoint not found")
	})

	s.mux.HandleFunc("/", s.handleStatic)
}

func (s *Server) registerCompatRoutes() {
	s.compatMux.HandleFunc("GET /api/status", s.handleCompatStatus)
	s.compatMux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONError(w, http.StatusNotFound, "not_found", "endpoint not found")
	})
}

func (s *Server) lookupSessionIDByIPCToken(token string) (string, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return "", false
	}
	s.ipcTokenMu.Lock()
	defer s.ipcTokenMu.Unlock()
	for sid, tok := range s.ipcTokens {
		if tok != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(token)) == 1 {
			return sid, true
		}
	}
	return "", false
}

const maxIPCSessionIDTraverseDepth = 16

var (
	errIPCInvalidJSON = errors.New("invalid JSON in IPC request body")
	errIPCNestingDeep = errors.New("IPC request body exceeds maximum JSON nesting depth")
)

func isIPCSessionIDKey(k string) bool {
	return strings.EqualFold(k, "session_id") ||
		strings.EqualFold(k, "sessionId") ||
		strings.EqualFold(k, "conversation_id") ||
		strings.EqualFold(k, "conversationId")
}

func scanIPCSessionIDToken(dec *json.Decoder, tok json.Token, depth int, out *[]string) error {
	d, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	nextDepth := depth + 1
	if nextDepth > maxIPCSessionIDTraverseDepth {
		return errIPCNestingDeep
	}
	switch d {
	case '{':
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return fmt.Errorf("%w: %v", errIPCInvalidJSON, err)
			}
			key, ok := keyTok.(string)
			if !ok {
				return errIPCInvalidJSON
			}
			valTok, err := dec.Token()
			if err != nil {
				return fmt.Errorf("%w: %v", errIPCInvalidJSON, err)
			}
			if isIPCSessionIDKey(key) {
				if str, isStr := valTok.(string); isStr {
					if trimmed := strings.TrimSpace(str); trimmed != "" {
						*out = append(*out, trimmed)
					}
					continue
				}
			}
			if err := scanIPCSessionIDToken(dec, valTok, nextDepth, out); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("%w: %v", errIPCInvalidJSON, err)
		}
		if endTok != json.Delim('}') {
			return errIPCInvalidJSON
		}
		return nil
	case '[':
		for dec.More() {
			elemTok, err := dec.Token()
			if err != nil {
				return fmt.Errorf("%w: %v", errIPCInvalidJSON, err)
			}
			if err := scanIPCSessionIDToken(dec, elemTok, nextDepth, out); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("%w: %v", errIPCInvalidJSON, err)
		}
		if endTok != json.Delim(']') {
			return errIPCInvalidJSON
		}
		return nil
	default:
		return errIPCInvalidJSON
	}
}

func extractBodyIPCSessionIDs(body []byte) ([]string, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errIPCInvalidJSON, err)
	}
	var out []string
	if err := scanIPCSessionIDToken(dec, tok, 0, &out); err != nil {
		return nil, err
	}
	if extra, err := dec.Token(); err != io.EOF {
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errIPCInvalidJSON, err)
		}
		return nil, fmt.Errorf("%w: unexpected trailing token %v", errIPCInvalidJSON, extra)
	}
	return out, nil
}

func (s *Server) ipcCandidateMatchesBoundSession(cand, boundSessionID string) bool {
	if cand == "" || cand == boundSessionID {
		return true
	}
	if s.acp != nil {
		if resolved, ok := s.acp.ResolveACPSessionID(cand); ok && strings.TrimSpace(resolved) == boundSessionID {
			return true
		}
	}
	return false
}

func (s *Server) wrapIPCSessionBinding(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headerSID, conflict := mcp.ExtractIPCSessionID(r)
		if conflict {
			writeJSONError(w, http.StatusForbidden, "forbidden", "conflicting session identifiers")
			return
		}
		authHeader := r.Header.Get("Authorization")
		token, hasBearer := strings.CutPrefix(authHeader, "Bearer ")
		token = strings.TrimSpace(token)
		if !hasBearer || token == "" {
			next.ServeHTTP(w, r)
			return
		}

		boundSessionID, bound := s.lookupSessionIDByIPCToken(token)
		if !bound && headerSID != "" && s.mcp != nil && s.mcp.Authenticate(headerSID, authHeader) == 0 {
			boundSessionID = headerSID
			bound = true
		}
		if !bound {
			next.ServeHTTP(w, r)
			return
		}

		if headerSID != "" && !s.ipcCandidateMatchesBoundSession(headerSID, boundSessionID) {
			writeJSONError(w, http.StatusForbidden, "session_binding_mismatch", "IPC bearer token is bound to a different session")
			return
		}

		if r.Body != nil {
			limited := io.LimitReader(r.Body, mcp.MaxIPCBodyBytes+1)
			bodyBytes, err := io.ReadAll(limited)
			if cerr := r.Body.Close(); cerr != nil {
				s.reportErr(cerr)
			}
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, "bad_request", "failed to read IPC request body")
				return
			}
			if int64(len(bodyBytes)) > mcp.MaxIPCBodyBytes {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "IPC request body exceeds limit")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(bodyBytes))

			cands, parseErr := extractBodyIPCSessionIDs(bodyBytes)
			if parseErr != nil {
				writeJSONError(w, http.StatusBadRequest, "bad_request", parseErr.Error())
				return
			}
			for _, cand := range cands {
				if !s.ipcCandidateMatchesBoundSession(cand, boundSessionID) {
					writeJSONError(w, http.StatusForbidden, "session_binding_mismatch", "IPC request target session_id does not match bearer token session binding")
					return
				}
			}
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) registerIPCRoutes() {
	if s.mcp != nil && s.acp != nil {
		baseMux := http.NewServeMux()
		acp.RegisterIPCRoutes(baseMux, s.mcp, s.acp)
		s.ipcMux.Handle("POST /internal/ipc/mcp", s.wrapIPCSessionBinding(baseMux))
		s.ipcMux.Handle("POST "+acp.PreToolUseIPCPath, s.wrapIPCSessionBinding(baseMux))
		s.ipcMux.Handle("POST "+acp.SteerDrainedIPCPath, s.wrapIPCSessionBinding(baseMux))
	} else if s.mcp != nil {
		s.ipcMux.Handle("POST /internal/ipc/mcp", s.wrapIPCSessionBinding(s.mcp.NewIPCHandler()))
		s.ipcMux.Handle("POST "+acp.PreToolUseIPCPath, s.wrapIPCSessionBinding(acp.NewPreToolUseIPCHandlerWithPolicy(s.mcp, func(string) (acp.PreToolUsePolicy, bool) {
			return acp.PreToolUsePolicy{}, false
		})))
	} else {
		unavailable := func(w http.ResponseWriter, _ *http.Request) {
			writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "MCP server not configured")
		}
		s.ipcMux.HandleFunc("POST /internal/ipc/mcp", unavailable)
		s.ipcMux.HandleFunc("POST "+acp.PreToolUseIPCPath, unavailable)
	}
	s.ipcMux.Handle("POST "+acp.StopCheckIPCPath, s.wrapIPCSessionBinding(http.HandlerFunc(s.handleIPCStopCheck)))
	s.ipcMux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONError(w, http.StatusNotFound, "not_found", "IPC endpoint not found")
	})
}

type stopCheckResponseBuffer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (b *stopCheckResponseBuffer) Header() http.Header {
	if b.header == nil {
		b.header = make(http.Header)
	}
	return b.header
}

func (b *stopCheckResponseBuffer) WriteHeader(code int) {
	if b.status == 0 {
		b.status = code
	}
}

func (b *stopCheckResponseBuffer) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.body.Write(p)
}

// SetStopCheckFailClosed toggles explicit fail-closed handling for POST /internal/ipc/stop-check.
func (s *Server) SetStopCheckFailClosed(enabled bool) {
	s.stopCheckFailClosed.Store(enabled)
}

func writeStopCheckFailClosed(w http.ResponseWriter, code, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	if err := json.NewEncoder(w).Encode(map[string]string{
		"decision": "deny",
		"error":    code,
		"message":  reason,
		"reason":   reason,
	}); err != nil {
		return
	}
}

func (s *Server) handleIPCStopCheck(w http.ResponseWriter, r *http.Request) {
	failClosed := s.stopCheckFailClosed.Load()
	if failClosed {
		if ctxErr := r.Context().Err(); ctxErr != nil {
			writeStopCheckFailClosed(w, "stop_check_timeout", ctxErr.Error())
			return
		}
	}

	authHeader := r.Header.Get("Authorization")
	lookupFor := func(sessionID string) (string, bool) {
		if tok, ok := s.lookupSessionIPCToken(sessionID); ok {
			return tok, true
		}
		if s.mcp != nil && s.mcp.Authenticate(sessionID, authHeader) == 0 {
			if tok, ok := strings.CutPrefix(authHeader, "Bearer "); ok && strings.TrimSpace(tok) != "" {
				return tok, true
			}
		}
		return "", false
	}
	tokenLookup := func(sessionID string) (string, bool) {
		if tok, ok := lookupFor(sessionID); ok {
			return tok, true
		}
		if s.acp != nil {
			if mapped, ok := s.acp.ResolveACPSessionID(sessionID); ok && mapped != "" && mapped != sessionID {
				return lookupFor(mapped)
			}
		}
		return "", false
	}

	var (
		failClosedErr  error
		failClosedCode string
	)
	checkFn := func(sessionID string) (bool, string) {
		checkCtx := r.Context()
		var checkCancel context.CancelFunc
		if s.stopCheckTimeout > 0 {
			checkCtx, checkCancel = context.WithTimeout(checkCtx, s.stopCheckTimeout)
			defer checkCancel()
		}
		if s.stopCheckFn != nil {
			type stopCheckOutcome struct {
				nudge  bool
				reason string
				err    error
			}
			ch := make(chan stopCheckOutcome, 1)
			go func() {
				n, reason, err := s.stopCheckFn(checkCtx, sessionID)
				ch <- stopCheckOutcome{nudge: n, reason: reason, err: err}
			}()
			select {
			case out := <-ch:
				if out.err != nil {
					if failClosed {
						failClosedErr = out.err
						if errors.Is(out.err, context.DeadlineExceeded) || errors.Is(out.err, context.Canceled) {
							failClosedCode = "stop_check_timeout"
						} else {
							failClosedCode = "stop_check_failed"
						}
					}
					return false, ""
				}
				return out.nudge, out.reason
			case <-checkCtx.Done():
				if failClosed {
					failClosedErr = checkCtx.Err()
					failClosedCode = "stop_check_timeout"
				}
				return false, ""
			}
		}
		if s.acp != nil {
			if mapped, ok := s.acp.ResolveACPSessionID(sessionID); ok && mapped != "" {
				sessionID = mapped
			}
			s.acp.TouchSession(sessionID)
		}
		if failClosed {
			if ctxErr := checkCtx.Err(); ctxErr != nil {
				failClosedErr = ctxErr
				failClosedCode = "stop_check_timeout"
				return false, ""
			}
			if s.acp == nil {
				failClosedErr = errors.New("stop-check unavailable: ACP manager not configured")
				failClosedCode = "stop_check_unavailable"
				return false, ""
			}
		}
		if !s.cfg.Learning.StopVerifyNudgeEnabled || s.acp == nil {
			return false, ""
		}
		return s.acp.ShouldNudgeStopVerification(sessionID)
	}

	if !failClosed {
		acp.NewStopCheckIPCHandler(tokenLookup, checkFn).ServeHTTP(w, r)
		return
	}

	var buf stopCheckResponseBuffer
	acp.NewStopCheckIPCHandler(tokenLookup, checkFn).ServeHTTP(&buf, r)
	if failClosedErr != nil {
		if failClosedCode == "" {
			failClosedCode = "stop_check_failed"
		}
		writeStopCheckFailClosed(w, failClosedCode, failClosedErr.Error())
		return
	}
	for k, vals := range buf.Header() {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	status := buf.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if _, err := w.Write(buf.body.Bytes()); err != nil {
		return
	}
}

type cachedStaticAsset struct {
	data        []byte
	etag        string
	contentType string
}

func stripWeakETagPrefix(tag string) string {
	tag = strings.TrimSpace(tag)
	if rest, ok := strings.CutPrefix(tag, "W/"); ok {
		return rest
	}
	return tag
}

// ifNoneMatchMatches evaluates RFC 9110 §8.8.3.2 weak entity-tag comparison
// against a comma-separated If-None-Match header (respecting quoted strings) or "*".
func ifNoneMatchMatches(header, etag string) bool {
	header = strings.TrimSpace(header)
	if header == "" {
		return false
	}
	target := stripWeakETagPrefix(etag)
	if target == "" {
		return false
	}
	checkToken := func(raw string) bool {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			return false
		}
		if tok == "*" {
			return true
		}
		return stripWeakETagPrefix(tok) == target
	}
	inQuotes := false
	start := 0
	for i := 0; i < len(header); i++ {
		switch header[i] {
		case '"':
			inQuotes = !inQuotes
		case ',':
			if !inQuotes {
				if checkToken(header[start:i]) {
					return true
				}
				start = i + 1
			}
		}
	}
	return checkToken(header[start:])
}

func (s *Server) loadStaticAsset(assetPath string) (cachedStaticAsset, error) {
	s.staticCacheMu.RLock()
	asset, ok := s.staticCache[assetPath]
	s.staticCacheMu.RUnlock()
	if ok {
		return asset, nil
	}

	data, err := fs.ReadFile(s.staticFS, assetPath)
	if err != nil {
		return cachedStaticAsset{}, err
	}
	sum := sha256.Sum256(data)
	ct := mime.TypeByExtension(path.Ext(assetPath))
	if ct == "" {
		ct = http.DetectContentType(data)
	}
	asset = cachedStaticAsset{
		data:        data,
		etag:        `"` + hex.EncodeToString(sum[:8]) + `"`,
		contentType: ct,
	}

	s.staticCacheMu.Lock()
	if s.staticCache == nil {
		s.staticCache = make(map[string]cachedStaticAsset)
	}
	s.staticCache[assetPath] = asset
	s.staticCacheMu.Unlock()
	return asset, nil
}

func (s *Server) serveSyntheticStaticAsset(w http.ResponseWriter, r *http.Request, body []byte, contentType string) {
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", etag)
	w.Header().Set("Content-Type", contentType)
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(body); err != nil {
		s.reportErr(err)
	}
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}

	reqClean := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if reqClean == "favicon.svg" || reqClean == "manifest.webmanifest" {
		if s.staticFS != nil {
			if info, err := fs.Stat(s.staticFS, reqClean); err == nil && !info.IsDir() {
				if asset, lerr := s.loadStaticAsset(reqClean); lerr == nil {
					s.serveSyntheticStaticAsset(w, r, asset.data, asset.contentType)
					return
				}
			}
		}
		if reqClean == "favicon.svg" {
			s.serveSyntheticStaticAsset(w, r, []byte(web.FaviconSVG), "image/svg+xml; charset=utf-8")
			return
		}
		s.serveSyntheticStaticAsset(w, r, []byte(web.WebManifestJSON), "application/manifest+json; charset=utf-8")
		return
	}

	if s.staticFS == nil {
		const fallbackHTML = "<!doctype html><html><head><title>Ace Lab</title><link rel=\"icon\" type=\"image/svg+xml\" href=\"/favicon.svg\" /></head><body><h1>Ace Lab server running</h1></body></html>\n"
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(fallbackHTML)))
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		if _, err := io.WriteString(w, fallbackHTML); err != nil {
			s.reportErr(err)
		}
		return
	}

	cleanPath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if cleanPath == "" {
		cleanPath = "index.html"
	}
	if !fs.ValidPath(cleanPath) {
		writeJSONError(w, http.StatusNotFound, "not_found", "asset not found")
		return
	}

	assetPath := cleanPath
	if info, err := fs.Stat(s.staticFS, cleanPath); err != nil || info.IsDir() {
		if !strings.Contains(path.Base(cleanPath), ".") {
			assetPath = "index.html"
		} else {
			writeJSONError(w, http.StatusNotFound, "not_found", "asset not found")
			return
		}
	}

	asset, err := s.loadStaticAsset(assetPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeJSONError(w, http.StatusNotFound, "not_found", "asset not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "failed to load static asset")
		return
	}

	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", asset.etag)
	w.Header().Set("Content-Type", asset.contentType)

	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), asset.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(asset.data)))
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusOK)
	if _, werr := w.Write(asset.data); werr != nil {
		s.reportErr(werr)
	}
}

// CompatStatusResponse matches the optional :9119 status deck compatibility schema verbatim.
type CompatStatusResponse struct {
	Overall          string                    `json:"overall"`
	GatewayState     string                    `json:"gateway_state"`
	GatewayBusy      bool                      `json:"gateway_busy"`
	ActiveAgents     int                       `json:"active_agents"`
	ActiveSessions   int                       `json:"active_sessions"`
	ActiveSwarms     int                       `json:"active_swarms"`
	GatewayPlatforms map[string]CompatPlatform `json:"gateway_platforms"`
	Memory           CompatMemoryStatus        `json:"memory"`
	CanUpdateLegacy  bool                      `json:"can_update_hermes"`
}

// CompatPlatform reports transport readiness inside CompatStatusResponse.
type CompatPlatform struct {
	State string `json:"state"`
}

// CompatMemoryStatus reports resident memory usage inside CompatStatusResponse.
type CompatMemoryStatus struct {
	GatewayRSSMB float64 `json:"gateway_rss_mb"`
	Pressure     string  `json:"pressure"`
}

func readProcessRSSMB() float64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			fields := strings.Fields(rest)
			if len(fields) >= 1 {
				kb, perr := strconv.ParseFloat(fields[0], 64)
				if perr == nil {
					return kb / 1024.0
				}
			}
		}
	}
	return 0
}

func (s *Server) handleCompatStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	activeAgents := 0
	if s.acp != nil {
		activeAgents = s.acp.ActiveWarmWorkers()
	}
	activeSwarms := 0
	if s.swarm != nil {
		activeSwarms = s.swarm.ActiveRunCount()
	}
	var activeSessions int
	if err := s.store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sessions WHERE attention_state IN ('running', 'waiting_exec');`,
	).Scan(&activeSessions); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", "failed to query active sessions")
		return
	}

	rssMB := readProcessRSSMB()
	pressure := "normal"
	overall := "healthy"
	if rssMB > 100.0 {
		pressure = "high"
		overall = "critical"
	} else if rssMB >= 75.0 {
		pressure = "elevated"
		overall = "degraded"
	}

	draining := s.draining.Load()
	gwState := "running"
	if draining {
		gwState = "draining"
		if overall == "healthy" {
			overall = "degraded"
		}
	}

	s.writeJSON(w, http.StatusOK, CompatStatusResponse{
		Overall:        overall,
		GatewayState:   gwState,
		GatewayBusy:    activeAgents > 0 || activeSessions > 0 || activeSwarms > 0,
		ActiveAgents:   activeAgents,
		ActiveSessions: activeSessions,
		ActiveSwarms:   activeSwarms,
		GatewayPlatforms: map[string]CompatPlatform{
			"web": {State: "connected"},
		},
		Memory: CompatMemoryStatus{
			GatewayRSSMB: rssMB,
			Pressure:     pressure,
		},
		CanUpdateLegacy: !draining && activeAgents == 0 && activeSessions == 0 && activeSwarms == 0,
	})
}

// CurrentSettings returns a deep copy of the current user settings and its monotonic revision.
func (s *Server) CurrentSettings() (config.UserSettings, int64) {
	s.settingsMu.RLock()
	cur := config.CloneUserSettings(s.settings)
	rev := s.settingsRevision
	s.settingsMu.RUnlock()
	return cur, rev
}

// EffectiveFeatureSlot resolves the complete feature-slot binding (primary, no_fallback,
// and up to 2 ordered fallbacks) given current user settings and live profile overrides.
func (s *Server) EffectiveFeatureSlot(slot string) (config.ResolvedFeatureSlot, bool) {
	cur, _ := s.CurrentSettings()
	effBundle := s.effectiveBundle()
	return config.ResolveFeatureSlot(&effBundle, cur, slot)
}

// EffectiveFeatureBinding resolves the effective RoleBinding for a feature slot given the
// current persisted user settings and live profile overrides.
func (s *Server) EffectiveFeatureBinding(slot string) (effective config.RoleBinding, baseline config.RoleBinding, overridden bool, staleReason string, ok bool) {
	cur, _ := s.CurrentSettings()
	effBundle := s.effectiveBundle()
	return config.ResolveFeatureBinding(&effBundle, cur, slot)
}

func (s *Server) buildFeatureFallbackCandidates(
	res config.ResolvedFeatureSlot,
	primaryEngine, primaryModel, primaryEffort string,
	loaded knowledge.LoadedKnowledge,
	interactive bool,
	forceReadOnly bool,
	requireVision bool,
) []acp.FallbackCandidate {
	if res.NoFallback {
		return nil
	}
	validFBs := res.ValidFallbacks()
	if len(validFBs) == 0 {
		return nil
	}
	out := make([]acp.FallbackCandidate, 0, len(validFBs))
	for _, fb := range validFBs {
		if requireVision && !fb.Vision {
			continue
		}
		eng := strings.TrimSpace(fb.Engine)
		mod := strings.TrimSpace(fb.Model)
		eff := strings.TrimSpace(fb.DefaultEffort)
		if eng == "" || mod == "" {
			continue
		}
		if eng == primaryEngine && mod == primaryModel && eff == primaryEffort {
			continue
		}
		engSpec, eok := s.bundle.Engines.Engines[eng]
		if !eok {
			continue
		}
		prof, pok := s.EffectiveProfileByID(fb.BehaviorProfile)
		if !pok {
			prof = s.EffectiveProfile(fb.BehaviorProfile, eng, mod)
		}
		if forceReadOnly {
			prof.EditStrategy.Mode = "read_only"
			prof.EditStrategy.MaxSingleEditLines = 0
			prof.EditStrategy.BlockShellFileMutation = true
		}
		out = append(out, acp.FallbackCandidate{
			EngineID:     eng,
			EngineSpec:   engSpec,
			ModelID:      mod,
			Effort:       eff,
			Profile:      prof,
			StaticPrefix: knowledge.BuildKnowledgeStaticPrefix(prof.PromptOverlay.StaticPrefixAddendum, loaded, interactive),
		})
		if len(out) >= config.MaxFeatureModelFallbacks {
			break
		}
	}
	return out
}

func (s *Server) effectiveBundleWith(profiles map[string]config.ModelBehaviorProfile) config.Bundle {
	b := s.bundle
	b.Profiles = profiles
	return b
}

func (s *Server) effectiveBundle() config.Bundle {
	return s.effectiveBundleWith(s.EffectiveProfilesMap())
}

func cloneModelBehaviorProfile(p config.ModelBehaviorProfile) config.ModelBehaviorProfile {
	cp := p
	cp.MatchPatterns = slices.Clone(p.MatchPatterns)
	cp.WorkflowPolicy.Middleware = slices.Clone(p.WorkflowPolicy.Middleware)
	return cp
}

func cloneScheduledJobOverride(ov config.ScheduledJobOverride) config.ScheduledJobOverride {
	var cp config.ScheduledJobOverride
	if ov.Enabled != nil {
		v := *ov.Enabled
		cp.Enabled = &v
	}
	if ov.Schedule != nil {
		v := *ov.Schedule
		cp.Schedule = &v
	}
	if ov.Description != nil {
		v := *ov.Description
		cp.Description = &v
	}
	return cp
}

// EffectiveProfileByID returns the effective ModelBehaviorProfile for profileID,
// applying any persisted runtime override on top of the baseline bundle profile.
func (s *Server) EffectiveProfileByID(profileID string) (config.ModelBehaviorProfile, bool) {
	if profileID == "" {
		return config.ModelBehaviorProfile{}, false
	}
	s.profilesMu.RLock()
	ov, hasOv := s.profileOverrides[profileID]
	s.profilesMu.RUnlock()
	if hasOv {
		return cloneModelBehaviorProfile(ov), true
	}
	if base, ok := s.bundle.Profiles[profileID]; ok {
		return cloneModelBehaviorProfile(base), true
	}
	return config.ModelBehaviorProfile{}, false
}

// EffectiveProfilesMap returns a fresh map of all baseline bundle profiles overlaid with
// any active runtime overrides.
func (s *Server) EffectiveProfilesMap() map[string]config.ModelBehaviorProfile {
	s.profilesMu.RLock()
	defer s.profilesMu.RUnlock()
	out := make(map[string]config.ModelBehaviorProfile, len(s.bundle.Profiles))
	for id, base := range s.bundle.Profiles {
		if ov, ok := s.profileOverrides[id]; ok {
			out[id] = cloneModelBehaviorProfile(ov)
		} else {
			out[id] = cloneModelBehaviorProfile(base)
		}
	}
	return out
}

// EffectiveProfile resolves the effective ModelBehaviorProfile using a deterministic fallback chain:
// 1) exact profileID match (override -> baseline),
// 2) model catalog lookup for (engineID, modelID) -> EffectiveProfileByID(cat.BehaviorProfile),
// 3) sorted scan of EffectiveProfilesMap() matching modelID against MatchPatterns via glob.MatchGlobstar,
// 4) zero ModelBehaviorProfile if no match exists.
func (s *Server) EffectiveProfile(profileID, engineID, modelID string) config.ModelBehaviorProfile {
	if prof, ok := s.EffectiveProfileByID(profileID); ok {
		return prof
	}
	effBundle := s.effectiveBundle()
	if cat, hasCat := effBundle.FindModelCatalogEntry(engineID, modelID); hasCat {
		if cat.BehaviorProfile != "" {
			if prof, ok := effBundle.Profiles[cat.BehaviorProfile]; ok {
				return prof
			}
		}
	}
	if modelID != "" {
		all := effBundle.Profiles
		keys := make([]string, 0, len(all))
		for k := range all {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			prof := all[k]
			for _, pat := range prof.MatchPatterns {
				if matched, err := glob.MatchGlobstar(pat, modelID); err == nil && matched {
					return prof
				}
			}
		}
	}
	return config.ModelBehaviorProfile{}
}

type chatModelView struct {
	EngineID          string `json:"engine_id"`
	ModelID           string `json:"model_id"`
	DisplayName       string `json:"display_name"`
	BehaviorProfileID string `json:"behavior_profile_id"`
	Effort            string `json:"effort"`
}

type featureBindingView struct {
	EngineID          string `json:"engine_id"`
	ModelID           string `json:"model_id"`
	DisplayName       string `json:"display_name"`
	BehaviorProfileID string `json:"behavior_profile_id"`
	Effort            string `json:"effort"`
	Vision            bool   `json:"vision"`
}

type featureFallbackView struct {
	EngineID          string `json:"engine_id"`
	ModelID           string `json:"model_id"`
	DisplayName       string `json:"display_name"`
	BehaviorProfileID string `json:"behavior_profile_id"`
	Effort            string `json:"effort"`
	Vision            bool   `json:"vision"`
	StaleReason       string `json:"stale_reason,omitempty"`
}

type featureSlotView struct {
	Slot              string                `json:"slot"`
	BaselineRole      string                `json:"baseline_role"`
	Baseline          featureBindingView    `json:"baseline"`
	Effective         featureBindingView    `json:"effective"`
	Overridden        bool                  `json:"overridden"`
	PrimaryOverridden bool                  `json:"primary_overridden"`
	StaleReason       string                `json:"stale_reason"`
	NoFallback        bool                  `json:"no_fallback"`
	Fallbacks         []featureFallbackView `json:"fallbacks"`
}

type settingsSystemInfoView struct {
	EnginesCount                           int    `json:"engines_count"`
	ProjectsCount                          int    `json:"projects_count"`
	QuotaMode                              string `json:"quota_mode"`
	AuthEnabled                            bool   `json:"auth_enabled"`
	ArchiveAttached                        bool   `json:"archive_attached"`
	DisallowModelsCount                    int    `json:"disallow_models_count"`
	DefaultMaxWarmWorkers                  int    `json:"default_max_warm_workers"`
	DefaultLightConcurrency                int    `json:"default_light_concurrency"`
	DefaultHeavyConcurrency                int    `json:"default_heavy_concurrency"`
	EffectiveMaxWarmWorkers                int    `json:"effective_max_warm_workers"`
	EffectiveLightConcurrency              int    `json:"effective_light_concurrency"`
	EffectiveHeavyConcurrency              int    `json:"effective_heavy_concurrency"`
	DefaultFlowSessionRetentionHours       int    `json:"default_flow_session_retention_hours"`
	DefaultFlowNodeRetentionHours          int    `json:"default_flow_node_retention_hours"`
	DefaultFlowNodeAutoDismissHours        int    `json:"default_flow_node_auto_dismiss_hours"`
	DefaultSessionAutoArchiveHours         int    `json:"default_session_auto_archive_hours"`
	DefaultArchivedSessionRetentionHours   int    `json:"default_archived_session_retention_hours"`
	DefaultSwarmRetentionHours             int    `json:"default_swarm_retention_hours"`
	DefaultSwarmMaxRetainedRuns            int    `json:"default_swarm_max_retained_runs"`
	DefaultBlobGCGraceHours                int    `json:"default_blob_gc_grace_hours"`
	DefaultCheckpointRetentionHours        int    `json:"default_checkpoint_retention_hours"`
	DefaultCacheRetentionHours             int    `json:"default_cache_retention_hours"`
	EffectiveFlowSessionRetentionHours     int    `json:"effective_flow_session_retention_hours"`
	EffectiveFlowNodeRetentionHours        int    `json:"effective_flow_node_retention_hours"`
	EffectiveFlowNodeAutoDismissHours      int    `json:"effective_flow_node_auto_dismiss_hours"`
	EffectiveSessionAutoArchiveHours       int    `json:"effective_session_auto_archive_hours"`
	EffectiveArchivedSessionRetentionHours int    `json:"effective_archived_session_retention_hours"`
	EffectiveSwarmRetentionHours           int    `json:"effective_swarm_retention_hours"`
	EffectiveSwarmMaxRetainedRuns          int    `json:"effective_swarm_max_retained_runs"`
	EffectiveBlobGCGraceHours              int    `json:"effective_blob_gc_grace_hours"`
	EffectiveCheckpointRetentionHours      int    `json:"effective_checkpoint_retention_hours"`
	EffectiveCacheRetentionHours           int    `json:"effective_cache_retention_hours"`
}

type settingsStorageInfoView struct {
	DiskFreeBytes       uint64 `json:"disk_free_bytes"`
	CachePruneDirsCount int    `json:"cache_prune_dirs_count"`
}

type settingsResponse struct {
	Revision                int64                   `json:"revision"`
	Settings                config.UserSettings     `json:"settings"`
	Defaults                config.UserSettings     `json:"defaults"`
	DefaultChatModel        chatModelView           `json:"default_chat_model"`
	FeatureSlots            []featureSlotView       `json:"feature_slots"`
	AvailableModels         []modelCatalogItemView  `json:"available_models"`
	ReviewAvailableModels   []modelCatalogItemView  `json:"review_available_models"`
	EngineCredentials       []engineCredentialView  `json:"engine_credentials"`
	Plugins                 []pluginView            `json:"plugins"`
	PluginBootFallbackError string                  `json:"plugin_boot_fallback_error,omitempty"`
	SystemInfo              settingsSystemInfoView  `json:"system_info"`
	Storage                 settingsStorageInfoView `json:"storage"`
}

// pluginView is the settings wire representation of a discovered drop-in plugin.
type pluginView struct {
	ID                   string   `json:"id"`
	Version              string   `json:"version"`
	Category             string   `json:"category"`
	Description          string   `json:"description,omitempty"`
	Enabled              bool     `json:"enabled"`
	ManifestEnabled      bool     `json:"manifest_enabled"`
	SavedEnabled         bool     `json:"saved_enabled"`
	PendingRestart       bool     `json:"pending_restart"`
	ProvidedEngines      []string `json:"provided_engines"`
	ProvidedModelsCount  int      `json:"provided_models_count"`
	ProvidedBucketsCount int      `json:"provided_buckets_count"`
	ProvidedPresetsCount int      `json:"provided_presets_count"`
	ProvidedJobsCount    int      `json:"provided_jobs_count"`
	HasCredentials       bool     `json:"has_credentials"`
}

// buildPluginViews renders every discovered plugin with its effective runtime
// enablement, the persisted override (when any), and whether a restart is
// required for the saved override to take effect.
func (s *Server) buildPluginViews(cur config.UserSettings) []pluginView {
	out := make([]pluginView, 0, len(s.bundle.Plugins))
	for _, p := range s.bundle.Plugins {
		engines := p.ProvidedEngines
		if engines == nil {
			engines = []string{}
		}
		saved := p.ManifestEnabled
		if v, ok := cur.PluginEnabled[p.ID]; ok {
			saved = v
		}
		out = append(out, pluginView{
			ID:                   p.ID,
			Version:              p.Version,
			Category:             p.Category,
			Description:          p.Description,
			Enabled:              p.Enabled,
			ManifestEnabled:      p.ManifestEnabled,
			SavedEnabled:         saved,
			PendingRestart:       saved != p.Enabled,
			ProvidedEngines:      engines,
			ProvidedModelsCount:  p.ProvidedModelsCount,
			ProvidedBucketsCount: p.ProvidedBucketsCount,
			ProvidedPresetsCount: p.ProvidedPresetsCount,
			ProvidedJobsCount:    p.ProvidedJobsCount,
			HasCredentials:       p.HasCredentials,
		})
	}
	return out
}

func (s *Server) toFeatureBindingView(b config.RoleBinding) featureBindingView {
	displayName := b.Model
	vision := b.Vision
	effort := strings.TrimSpace(b.DefaultEffort)
	effBundle := s.effectiveBundle()
	if cat, hasCat := findReviewModelCatalogEntry(&effBundle, b.Engine, b.Model); hasCat {
		if dn := strings.TrimSpace(cat.DisplayName); dn != "" {
			displayName = dn
		}
		if effort == "" {
			effort = strings.TrimSpace(cat.DefaultEffort)
		}
		if !vision && cat.Vision != nil && *cat.Vision {
			vision = true
		}
	}
	return featureBindingView{
		EngineID:          b.Engine,
		ModelID:           b.Model,
		DisplayName:       displayName,
		BehaviorProfileID: b.BehaviorProfile,
		Effort:            effort,
		Vision:            vision,
	}
}

type reviewModelCatalogProvider interface {
	ResolvedReviewModelCatalog() []config.ModelCatalogEntry
}

func resolveReviewModelCatalog(bundle *config.Bundle) []config.ModelCatalogEntry {
	if bundle == nil {
		return nil
	}
	if p, ok := any(bundle).(reviewModelCatalogProvider); ok {
		return p.ResolvedReviewModelCatalog()
	}
	entries := bundle.ResolvedModelCatalog()
	baseCount := len(entries)
	out := make([]config.ModelCatalogEntry, 0, baseCount+len(bundle.Routing.Roles)+len(bundle.Routing.OptionalProfiles))
	type engModelKey struct {
		engine string
		model  string
	}
	indexByKey := make(map[engModelKey]int, baseCount)
	for _, entry := range entries {
		indexByKey[engModelKey{engine: entry.Engine, model: entry.Model}] = len(out)
		out = append(out, entry)
	}
	appendRoleBinding := func(rb config.RoleBinding) {
		if strings.TrimSpace(rb.Engine) == "" || strings.TrimSpace(rb.Model) == "" {
			return
		}
		key := engModelKey{engine: rb.Engine, model: rb.Model}
		if idx, exists := indexByKey[key]; exists {
			if idx >= baseCount {
				if eff := strings.TrimSpace(rb.DefaultEffort); eff != "" {
					if out[idx].DefaultEffort == "" {
						out[idx].DefaultEffort = eff
					}
					if !slices.Contains(out[idx].Efforts, eff) {
						out[idx].Efforts = append(out[idx].Efforts, eff)
					}
				}
				if (out[idx].Vision == nil || !*out[idx].Vision) && rb.Vision {
					v := true
					out[idx].Vision = &v
				}
			}
			return
		}
		var visionPtr *bool
		if rb.Vision {
			v := true
			visionPtr = &v
		}
		var efforts []string
		eff := strings.TrimSpace(rb.DefaultEffort)
		if eff != "" {
			efforts = []string{eff}
		}
		indexByKey[key] = len(out)
		out = append(out, config.ModelCatalogEntry{
			Model:           rb.Model,
			Engine:          rb.Engine,
			BehaviorProfile: rb.BehaviorProfile,
			Efforts:         efforts,
			DefaultEffort:   eff,
			Vision:          visionPtr,
		})
	}
	for _, role := range []config.RoleID{config.RoleImplementer, config.RoleArchitect, config.RoleFast, config.RoleReviewer} {
		if rb, ok := bundle.Routing.Roles[role]; ok {
			appendRoleBinding(rb)
		}
	}
	optKeys := make([]string, 0, len(bundle.Routing.OptionalProfiles))
	for k := range bundle.Routing.OptionalProfiles {
		optKeys = append(optKeys, k)
	}
	slices.Sort(optKeys)
	for _, k := range optKeys {
		appendRoleBinding(bundle.Routing.OptionalProfiles[k])
	}
	return out
}

func findReviewModelCatalogEntry(bundle *config.Bundle, engineID, modelID string) (config.ModelCatalogEntry, bool) {
	if bundle == nil || modelID == "" {
		return config.ModelCatalogEntry{}, false
	}
	for _, entry := range resolveReviewModelCatalog(bundle) {
		if entry.Model != modelID {
			continue
		}
		if engineID == "" || entry.Engine == engineID {
			return entry, true
		}
	}
	return config.ModelCatalogEntry{}, false
}

func (s *Server) buildReviewAvailableModelViews(bundle *config.Bundle) []modelCatalogItemView {
	if bundle == nil {
		return []modelCatalogItemView{}
	}
	entries := resolveReviewModelCatalog(bundle)
	out := make([]modelCatalogItemView, 0, len(entries))
	for _, entry := range entries {
		displayName := strings.TrimSpace(entry.DisplayName)
		if displayName == "" {
			displayName = entry.Model
		}
		efforts := entry.Efforts
		if efforts == nil {
			efforts = []string{}
		}
		vision := entry.Vision != nil && *entry.Vision
		supportsSteer := bundle.Engines.Engines[entry.Engine].SupportsMidTurnSteer
		readOnly := false
		if entry.BehaviorProfile != "" {
			if prof, ok := bundle.Profiles[entry.BehaviorProfile]; ok {
				readOnly = prof.EditStrategy.Mode == "read_only"
			} else if effProf := s.EffectiveProfile(entry.BehaviorProfile, entry.Engine, entry.Model); effProf.EditStrategy.Mode == "read_only" {
				readOnly = true
			}
		} else if effProf := s.EffectiveProfile("", entry.Engine, entry.Model); effProf.EditStrategy.Mode == "read_only" {
			readOnly = true
		}
		out = append(out, modelCatalogItemView{
			ModelID:              entry.Model,
			DisplayName:          displayName,
			EngineID:             entry.Engine,
			BehaviorProfileID:    entry.BehaviorProfile,
			Efforts:              efforts,
			DefaultEffort:        entry.DefaultEffort,
			SupportsMidTurnSteer: supportsSteer,
			Vision:               vision,
			ReadOnly:             readOnly,
		})
	}
	return out
}

func (s *Server) defaultChatModelView(settings config.UserSettings) chatModelView {
	effBundle := s.effectiveBundle()
	eff, _, _, _, ok := config.ResolveFeatureBinding(&effBundle, settings, config.FeatureSlotChat)
	if !ok {
		if b, found := s.findRoleBinding(string(config.RoleImplementer)); found {
			eff = b
		}
	}
	bv := s.toFeatureBindingView(eff)
	return chatModelView{
		EngineID:          bv.EngineID,
		ModelID:           bv.ModelID,
		DisplayName:       bv.DisplayName,
		BehaviorProfileID: bv.BehaviorProfileID,
		Effort:            bv.Effort,
	}
}

func (s *Server) writableAvailableModelViews() []modelCatalogItemView {
	effBundle := s.effectiveBundle()
	allModels := s.availableModelViews(&effBundle)
	writableModels := make([]modelCatalogItemView, 0, len(allModels))
	for _, m := range allModels {
		if m.BehaviorProfileID != "" {
			if prof, ok := effBundle.Profiles[m.BehaviorProfileID]; ok {
				if prof.EditStrategy.Mode == "read_only" {
					continue
				}
				writableModels = append(writableModels, m)
				continue
			}
		}
		if effProf := s.EffectiveProfile(m.BehaviorProfileID, m.EngineID, m.ModelID); effProf.EditStrategy.Mode == "read_only" {
			continue
		}
		writableModels = append(writableModels, m)
	}
	return writableModels
}

func (s *Server) buildFeatureSlotViewWithBundle(effBundle *config.Bundle, cur config.UserSettings, slot string) featureSlotView {
	baselineRole, _ := config.BaselineRoleForFeatureSlot(slot)
	res, _ := config.ResolveFeatureSlot(effBundle, cur, slot)
	fbViews := make([]featureFallbackView, 0, len(res.Fallbacks))
	for _, fb := range res.Fallbacks {
		bv := s.toFeatureBindingView(fb.Binding)
		fbViews = append(fbViews, featureFallbackView{
			EngineID:          bv.EngineID,
			ModelID:           bv.ModelID,
			DisplayName:       bv.DisplayName,
			BehaviorProfileID: bv.BehaviorProfileID,
			Effort:            bv.Effort,
			Vision:            bv.Vision,
			StaleReason:       fb.StaleReason,
		})
	}
	return featureSlotView{
		Slot:              slot,
		BaselineRole:      string(baselineRole),
		Baseline:          s.toFeatureBindingView(res.Baseline),
		Effective:         s.toFeatureBindingView(res.Effective),
		Overridden:        res.Overridden,
		PrimaryOverridden: res.PrimaryOverridden,
		StaleReason:       res.StaleReason,
		NoFallback:        res.NoFallback,
		Fallbacks:         fbViews,
	}
}

func (s *Server) buildFeatureSlotView(cur config.UserSettings, slot string) featureSlotView {
	effBundle := s.effectiveBundle()
	return s.buildFeatureSlotViewWithBundle(&effBundle, config.CloneUserSettings(cur), slot)
}

func (s *Server) buildSettingsResponse(cur config.UserSettings, rev int64) settingsResponse {
	cleanCur := config.CloneUserSettings(cur)
	effBundle := s.effectiveBundle()
	slots := make([]featureSlotView, 0, len(config.AllFeatureSlots))
	for _, slot := range config.AllFeatureSlots {
		slots = append(slots, s.buildFeatureSlotViewWithBundle(&effBundle, cleanCur, slot))
	}
	writableModels := s.writableAvailableModelViews()
	reviewModels := s.buildReviewAvailableModelViews(&effBundle)
	quotaMode := strings.TrimSpace(s.cfg.Quota.Mode)
	if quotaMode == "" {
		quotaMode = "budget_rate"
	}
	projectsCount := len(s.cfg.Projects)
	if s.store != nil {
		var dbCount int
		if err := s.store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM projects;`).Scan(&dbCount); err == nil {
			projectsCount = dbCount
		}
	}
	defWarm, defLight, defHeavy := s.defaultConcurrency()
	effWarm, effLight, effHeavy := s.effectiveConcurrencyFor(cleanCur)
	defSwarmRet := config.DefaultSwarmRetentionHoursFor(s.cfg.Swarm)
	defSwarmMaxRuns := config.DefaultSwarmMaxRetainedRunsFor(s.cfg.Swarm)
	defCheckpointRet := config.DefaultCheckpointRetentionHoursFor(s.cfg.Ship)
	var diskFreeBytes uint64
	if strings.TrimSpace(s.cfg.DataDir) != "" {
		if pressure, perr := procutil.ReadSystemPressure(s.cfg.DataDir); perr == nil || pressure.DiskFreeBytes > 0 {
			diskFreeBytes = pressure.DiskFreeBytes
		}
	}
	return settingsResponse{
		Revision:                rev,
		Settings:                cleanCur,
		Defaults:                config.DefaultUserSettings(),
		DefaultChatModel:        s.defaultChatModelView(cleanCur),
		FeatureSlots:            slots,
		AvailableModels:         writableModels,
		ReviewAvailableModels:   reviewModels,
		EngineCredentials:       s.buildEngineCredentialViews(),
		Plugins:                 s.buildPluginViews(cleanCur),
		PluginBootFallbackError: s.pluginBootFallbackError,
		SystemInfo: settingsSystemInfoView{
			EnginesCount:                           len(s.bundle.Engines.Engines),
			ProjectsCount:                          projectsCount,
			QuotaMode:                              quotaMode,
			AuthEnabled:                            s.authToken != "",
			ArchiveAttached:                        s.store != nil && s.store.Archive() != nil,
			DisallowModelsCount:                    len(s.bundle.Routing.DisallowModels),
			DefaultMaxWarmWorkers:                  defWarm,
			DefaultLightConcurrency:                defLight,
			DefaultHeavyConcurrency:                defHeavy,
			EffectiveMaxWarmWorkers:                effWarm,
			EffectiveLightConcurrency:              effLight,
			EffectiveHeavyConcurrency:              effHeavy,
			DefaultFlowSessionRetentionHours:       config.DefaultFlowSessionRetentionHours,
			DefaultFlowNodeRetentionHours:          config.DefaultFlowNodeRetentionHours,
			DefaultFlowNodeAutoDismissHours:        config.DefaultFlowNodeAutoDismissHours,
			DefaultSessionAutoArchiveHours:         config.DefaultSessionAutoArchiveHours,
			DefaultArchivedSessionRetentionHours:   config.DefaultArchivedSessionRetentionHours,
			DefaultSwarmRetentionHours:             defSwarmRet,
			DefaultSwarmMaxRetainedRuns:            defSwarmMaxRuns,
			DefaultBlobGCGraceHours:                config.DefaultBlobGCGraceHours,
			DefaultCheckpointRetentionHours:        defCheckpointRet,
			DefaultCacheRetentionHours:             config.DefaultCacheRetentionHours,
			EffectiveFlowSessionRetentionHours:     int(config.EffectiveFlowSessionRetentionSec(cleanCur) / 3600),
			EffectiveFlowNodeRetentionHours:        int(config.EffectiveFlowNodeRetentionSec(cleanCur) / 3600),
			EffectiveFlowNodeAutoDismissHours:      int(config.EffectiveFlowNodeAutoDismissSec(cleanCur) / 3600),
			EffectiveSessionAutoArchiveHours:       int(config.EffectiveSessionAutoArchiveSec(cleanCur) / 3600),
			EffectiveArchivedSessionRetentionHours: int(config.EffectiveArchivedSessionRetentionSec(cleanCur) / 3600),
			EffectiveSwarmRetentionHours:           int(config.EffectiveSwarmRetentionSec(cleanCur, s.cfg.Swarm) / 3600),
			EffectiveSwarmMaxRetainedRuns:          config.EffectiveSwarmMaxRetainedRuns(cleanCur, s.cfg.Swarm),
			EffectiveBlobGCGraceHours:              int(config.EffectiveBlobGCGraceSec(cleanCur) / 3600),
			EffectiveCheckpointRetentionHours:      int(config.EffectiveCheckpointRetentionSec(cleanCur, s.cfg.Ship) / 3600),
			EffectiveCacheRetentionHours:           int(config.EffectiveCacheRetentionSec(cleanCur) / 3600),
		},
		Storage: settingsStorageInfoView{
			DiskFreeBytes:       diskFreeBytes,
			CachePruneDirsCount: len(s.cfg.CachePruneDirs),
		},
	}
}

func (s *Server) publishSettingsUpdated(cur config.UserSettings, rev int64, nowUnix int64) {
	if s.bus == nil {
		return
	}
	effWarm, _, _ := s.effectiveConcurrencyFor(cur)
	warmWorkers := 0
	if s.acp != nil {
		warmWorkers = s.acp.ActiveWarmWorkers()
	}
	payloadBytes, err := json.Marshal(map[string]any{
		"revision":           rev,
		"settings":           cur,
		"default_chat_model": s.defaultChatModelView(cur),
		"max_warm_workers":   effWarm,
		"warm_workers":       warmWorkers,
	})
	if err != nil {
		s.reportErr(fmt.Errorf("server: marshal settings_updated payload: %w", err))
		return
	}
	s.bus.Publish(notify.Event{
		Seq:       0,
		Kind:      "settings_updated",
		Summary:   "Settings updated.",
		Payload:   string(payloadBytes),
		CreatedAt: nowUnix,
	})
}

func (s *Server) publishSessionUpdated(sessionID, reason string, nowUnix int64) {
	if s.bus == nil {
		return
	}
	payloadBytes, err := json.Marshal(map[string]any{
		"reason": reason,
	})
	if err != nil {
		s.reportErr(fmt.Errorf("server: marshal session_updated payload: %w", err))
		return
	}
	s.bus.Publish(notify.Event{
		Seq:       0,
		SessionID: sessionID,
		Layer:     1,
		Kind:      "session_updated",
		Summary:   "Session updated.",
		Payload:   string(payloadBytes),
		CreatedAt: nowUnix,
	})
}

func (s *Server) handleGetSettings(w http.ResponseWriter, _ *http.Request) {
	cur, rev := s.CurrentSettings()
	s.writeJSON(w, http.StatusOK, s.buildSettingsResponse(cur, rev))
}

type patchSettingsRequest struct {
	Theme                         *string                                 `json:"theme"`
	UILanguage                    *string                                 `json:"ui_language"`
	AgentLanguage                 *string                                 `json:"agent_language"`
	DefaultMode                   *string                                 `json:"default_mode"`
	DefaultUnattended             *bool                                   `json:"default_unattended"`
	SendKey                       *string                                 `json:"send_key"`
	ThinkingDisplay               *string                                 `json:"thinking_display"`
	FontScale                     *string                                 `json:"font_scale"`
	CodeWrap                      *bool                                   `json:"code_wrap"`
	HideFlowSessions              *bool                                   `json:"hide_flow_sessions"`
	NotifyBrowser                 *bool                                   `json:"notify_browser"`
	NotifySound                   *bool                                   `json:"notify_sound"`
	NotifyLevel                   *string                                 `json:"notify_level"`
	NotifyDetail                  *string                                 `json:"notify_detail"`
	MaxWarmWorkers                *int                                    `json:"max_warm_workers"`
	LightConcurrency              *int                                    `json:"light_concurrency"`
	HeavyConcurrency              *int                                    `json:"heavy_concurrency"`
	FlowSessionRetentionHours     *int                                    `json:"flow_session_retention_hours"`
	FlowNodeRetentionHours        *int                                    `json:"flow_node_retention_hours"`
	FlowNodeAutoDismissHours      *int                                    `json:"flow_node_auto_dismiss_hours"`
	SessionAutoArchiveHours       *int                                    `json:"session_auto_archive_hours"`
	ArchivedSessionRetentionHours *int                                    `json:"archived_session_retention_hours"`
	SwarmRetentionHours           *int                                    `json:"swarm_retention_hours"`
	SwarmMaxRetainedRuns          *int                                    `json:"swarm_max_retained_runs"`
	BlobGCGraceHours              *int                                    `json:"blob_gc_grace_hours"`
	CheckpointRetentionHours      *int                                    `json:"checkpoint_retention_hours"`
	CacheRetentionHours           *int                                    `json:"cache_retention_hours"`
	AutoAdjudicate                *bool                                   `json:"auto_adjudicate"`
	FullAutoConsolidate           *bool                                   `json:"full_auto_consolidate"`
	AutoMacroSynthesis            *bool                                   `json:"auto_macro_synthesis"`
	PruneIdleEpochs               *int                                    `json:"prune_idle_epochs"`
	PlanSwarmReviewRounds         *int                                    `json:"plan_swarm_review_rounds"`
	ImplSwarmReviewRounds         *int                                    `json:"impl_swarm_review_rounds"`
	ReviewSwarmEnabled            *bool                                   `json:"review_swarm_enabled"`
	AutoTitleInterval             *int                                    `json:"auto_title_interval"`
	PluginEnabled                 map[string]*bool                        `json:"plugin_enabled"`
	FeatureModels                 map[string]*config.FeatureModelOverride `json:"feature_models"`
}

func (s *Server) applySettingsPatch(ctx context.Context, req patchSettingsRequest) (settingsResponse, int, string, error) {
	s.settingsWriteMu.Lock()
	defer s.settingsWriteMu.Unlock()

	next, _ := s.CurrentSettings()
	if persisted, found, lerr := s.store.LoadUserSettings(ctx); lerr != nil {
		return settingsResponse{}, http.StatusInternalServerError, "db_error", fmt.Errorf("failed to load settings: %w", lerr)
	} else if found {
		next = config.CloneUserSettings(persisted)
	}
	if req.Theme != nil {
		if !config.IsValidTheme(*req.Theme) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid theme %q", *req.Theme)
		}
		next.Theme = *req.Theme
	}
	if req.UILanguage != nil {
		if !config.IsValidUILanguage(*req.UILanguage) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid ui_language %q", *req.UILanguage)
		}
		next.UILanguage = *req.UILanguage
	}
	if req.AgentLanguage != nil {
		if !config.IsValidAgentLanguage(*req.AgentLanguage) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid agent_language %q", *req.AgentLanguage)
		}
		next.AgentLanguage = *req.AgentLanguage
	}
	if req.DefaultMode != nil {
		if !config.IsValidDefaultMode(*req.DefaultMode) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid default_mode %q", *req.DefaultMode)
		}
		next.DefaultMode = *req.DefaultMode
	}
	if req.DefaultUnattended != nil {
		next.DefaultUnattended = *req.DefaultUnattended
	}
	if req.SendKey != nil {
		if !config.IsValidSendKey(*req.SendKey) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid send_key %q", *req.SendKey)
		}
		next.SendKey = *req.SendKey
	}
	if req.ThinkingDisplay != nil {
		if !config.IsValidThinkingDisplay(*req.ThinkingDisplay) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid thinking_display %q", *req.ThinkingDisplay)
		}
		next.ThinkingDisplay = *req.ThinkingDisplay
	}
	if req.FontScale != nil {
		if !config.IsValidFontScale(*req.FontScale) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid font_scale %q", *req.FontScale)
		}
		next.FontScale = *req.FontScale
	}
	if req.CodeWrap != nil {
		next.CodeWrap = *req.CodeWrap
	}
	if req.HideFlowSessions != nil {
		next.HideFlowSessions = *req.HideFlowSessions
	}
	if req.NotifyBrowser != nil {
		next.NotifyBrowser = *req.NotifyBrowser
	}
	if req.NotifySound != nil {
		next.NotifySound = *req.NotifySound
	}
	if req.NotifyLevel != nil {
		if !config.IsValidNotifyLevel(*req.NotifyLevel) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid notify_level %q", *req.NotifyLevel)
		}
		next.NotifyLevel = *req.NotifyLevel
	}
	if req.NotifyDetail != nil {
		if !config.IsValidNotifyDetail(*req.NotifyDetail) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid notify_detail %q", *req.NotifyDetail)
		}
		next.NotifyDetail = *req.NotifyDetail
	}
	if req.MaxWarmWorkers != nil {
		if !config.IsValidMaxWarmWorkers(*req.MaxWarmWorkers) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid max_warm_workers %d (must be 0..%d)", *req.MaxWarmWorkers, config.MaxUserWarmWorkers)
		}
		next.MaxWarmWorkers = *req.MaxWarmWorkers
	}
	if req.LightConcurrency != nil {
		if !config.IsValidLightConcurrency(*req.LightConcurrency) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid light_concurrency %d (must be 0..%d)", *req.LightConcurrency, config.MaxUserLightConcurrency)
		}
		next.LightConcurrency = *req.LightConcurrency
	}
	if req.HeavyConcurrency != nil {
		if !config.IsValidHeavyConcurrency(*req.HeavyConcurrency) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid heavy_concurrency %d (must be 0..%d)", *req.HeavyConcurrency, config.MaxUserHeavyConcurrency)
		}
		next.HeavyConcurrency = *req.HeavyConcurrency
	}
	if req.FlowSessionRetentionHours != nil {
		if !config.IsValidFlowSessionRetentionHours(*req.FlowSessionRetentionHours) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid flow_session_retention_hours %d (must be 0..%d)", *req.FlowSessionRetentionHours, config.MaxUserFlowSessionRetentionHours)
		}
		next.FlowSessionRetentionHours = *req.FlowSessionRetentionHours
	}
	if req.FlowNodeRetentionHours != nil {
		if !config.IsValidFlowNodeRetentionHours(*req.FlowNodeRetentionHours) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid flow_node_retention_hours %d (must be 0..%d)", *req.FlowNodeRetentionHours, config.MaxUserFlowNodeRetentionHours)
		}
		next.FlowNodeRetentionHours = *req.FlowNodeRetentionHours
	}
	if req.FlowNodeAutoDismissHours != nil {
		if !config.IsValidFlowNodeAutoDismissHours(*req.FlowNodeAutoDismissHours) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid flow_node_auto_dismiss_hours %d (must be 0..%d)", *req.FlowNodeAutoDismissHours, config.MaxUserFlowNodeAutoDismissHours)
		}
		next.FlowNodeAutoDismissHours = *req.FlowNodeAutoDismissHours
	}
	if req.SessionAutoArchiveHours != nil {
		if !config.IsValidSessionAutoArchiveHours(*req.SessionAutoArchiveHours) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid session_auto_archive_hours %d (must be 0..%d)", *req.SessionAutoArchiveHours, config.MaxUserSessionAutoArchiveHours)
		}
		next.SessionAutoArchiveHours = *req.SessionAutoArchiveHours
	}
	if req.ArchivedSessionRetentionHours != nil {
		if !config.IsValidArchivedSessionRetentionHours(*req.ArchivedSessionRetentionHours) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid archived_session_retention_hours %d (must be 0..%d)", *req.ArchivedSessionRetentionHours, config.MaxUserArchivedSessionRetentionHours)
		}
		next.ArchivedSessionRetentionHours = *req.ArchivedSessionRetentionHours
	}
	if req.SwarmRetentionHours != nil {
		if !config.IsValidSwarmRetentionHours(*req.SwarmRetentionHours) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid swarm_retention_hours %d (must be 0..%d)", *req.SwarmRetentionHours, config.MaxUserSwarmRetentionHours)
		}
		next.SwarmRetentionHours = *req.SwarmRetentionHours
	}
	if req.SwarmMaxRetainedRuns != nil {
		if !config.IsValidSwarmMaxRetainedRuns(*req.SwarmMaxRetainedRuns) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid swarm_max_retained_runs %d (must be 0..%d)", *req.SwarmMaxRetainedRuns, config.MaxUserSwarmMaxRetainedRuns)
		}
		next.SwarmMaxRetainedRuns = *req.SwarmMaxRetainedRuns
	}
	if req.BlobGCGraceHours != nil {
		if !config.IsValidBlobGCGraceHours(*req.BlobGCGraceHours) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid blob_gc_grace_hours %d (must be 0..%d)", *req.BlobGCGraceHours, config.MaxUserBlobGCGraceHours)
		}
		next.BlobGCGraceHours = *req.BlobGCGraceHours
	}
	if req.CheckpointRetentionHours != nil {
		if !config.IsValidCheckpointRetentionHours(*req.CheckpointRetentionHours) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid checkpoint_retention_hours %d (must be 0..%d)", *req.CheckpointRetentionHours, config.MaxUserCheckpointRetentionHours)
		}
		next.CheckpointRetentionHours = *req.CheckpointRetentionHours
	}
	if req.CacheRetentionHours != nil {
		if !config.IsValidCacheRetentionHours(*req.CacheRetentionHours) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid cache_retention_hours %d (must be 0..%d)", *req.CacheRetentionHours, config.MaxUserCacheRetentionHours)
		}
		next.CacheRetentionHours = *req.CacheRetentionHours
	}
	if req.AutoAdjudicate != nil {
		next.AutoAdjudicate = *req.AutoAdjudicate
	}
	if req.FullAutoConsolidate != nil {
		next.FullAutoConsolidate = *req.FullAutoConsolidate
	}
	if req.AutoMacroSynthesis != nil {
		next.AutoMacroSynthesis = *req.AutoMacroSynthesis
	}
	if req.PruneIdleEpochs != nil {
		if !config.IsValidPruneIdleEpochs(*req.PruneIdleEpochs) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_setting", fmt.Errorf("invalid prune_idle_epochs %d (must be 0 or 10..1000)", *req.PruneIdleEpochs)
		}
		next.PruneIdleEpochs = *req.PruneIdleEpochs
	}
	if req.ReviewSwarmEnabled != nil {
		next.ReviewSwarmEnabled = *req.ReviewSwarmEnabled
	}
	if req.PlanSwarmReviewRounds != nil {
		if !config.IsValidSwarmReviewRounds(*req.PlanSwarmReviewRounds) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_settings", fmt.Errorf("invalid plan_swarm_review_rounds %d (must be -1 or 0..%d)", *req.PlanSwarmReviewRounds, config.MaxSwarmReviewRounds)
		}
		next.PlanSwarmReviewRounds = *req.PlanSwarmReviewRounds
	}
	if req.ImplSwarmReviewRounds != nil {
		if !config.IsValidSwarmReviewRounds(*req.ImplSwarmReviewRounds) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_settings", fmt.Errorf("invalid impl_swarm_review_rounds %d (must be -1 or 0..%d)", *req.ImplSwarmReviewRounds, config.MaxSwarmReviewRounds)
		}
		next.ImplSwarmReviewRounds = *req.ImplSwarmReviewRounds
	}
	if req.AutoTitleInterval != nil {
		if !config.IsValidAutoTitleInterval(*req.AutoTitleInterval) {
			return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_auto_title_interval", fmt.Errorf("invalid auto_title_interval %d (must be 0..%d)", *req.AutoTitleInterval, config.MaxUserAutoTitleInterval)
		}
		next.AutoTitleInterval = *req.AutoTitleInterval
	}

	if len(req.PluginEnabled) > 0 {
		known := make(map[string]struct{}, len(s.bundle.Plugins))
		for _, p := range s.bundle.Plugins {
			known[p.ID] = struct{}{}
		}
		if next.PluginEnabled == nil {
			next.PluginEnabled = make(map[string]bool)
		}
		ids := make([]string, 0, len(req.PluginEnabled))
		for id := range req.PluginEnabled {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			if _, ok := known[id]; !ok {
				return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_plugin", fmt.Errorf("unknown plugin %q", id)
			}
			val := req.PluginEnabled[id]
			if val == nil {
				delete(next.PluginEnabled, id)
				continue
			}
			next.PluginEnabled[id] = *val
		}
		// Dry-run the plugin graph before persisting so a dependency or
		// capability violation rejects the whole patch with zero side effects.
		if s.configDir != "" {
			if _, derr := config.LoadConfigBundleWithPluginOverrides(s.configDir, s.baseModelsDirs, s.extraPluginDirs, next.PluginEnabled); derr != nil {
				return settingsResponse{}, http.StatusUnprocessableEntity, "plugin_dependency_violation", derr
			}
		}
	}

	if len(req.FeatureModels) > 0 {
		effBundle := s.effectiveBundle()
		if next.FeatureModels == nil {
			next.FeatureModels = make(map[string]config.FeatureModelOverride)
		}
		validateCandidate := func(slot, rawEng, rawModel, rawProf, rawEff string) (eng, model, prof, eff string, status int, code string, err error) {
			model = strings.TrimSpace(rawModel)
			if model == "" {
				return "", "", "", "", http.StatusUnprocessableEntity, "invalid_fallback", fmt.Errorf("empty model for slot %q", slot)
			}
			if disallowed, derr := s.isModelDisallowed(model); derr != nil {
				return "", "", "", "", http.StatusInternalServerError, "config_error", derr
			} else if disallowed {
				return "", "", "", "", http.StatusUnprocessableEntity, "disallowed_model", fmt.Errorf("model %q is disallowed by routing policy", model)
			}
			reqEng := strings.TrimSpace(rawEng)
			reqProf := strings.TrimSpace(rawProf)
			eng = reqEng
			prof = reqProf
			var (
				cat    config.ModelCatalogEntry
				hasCat bool
			)
			if config.FeatureSlotAllowsReadOnly(slot) {
				cat, hasCat = findReviewModelCatalogEntry(&effBundle, reqEng, model)
			} else {
				cat, hasCat = effBundle.FindModelCatalogEntry(reqEng, model)
			}
			if eng == "" && hasCat {
				eng = strings.TrimSpace(cat.Engine)
			}
			if prof == "" && hasCat {
				prof = strings.TrimSpace(cat.BehaviorProfile)
			}
			if _, exists := s.bundle.Engines.Engines[eng]; !exists {
				return "", "", "", "", http.StatusUnprocessableEntity, "unknown_engine", fmt.Errorf("unknown engine %q for slot %q", eng, slot)
			}
			profSpec, exists := s.EffectiveProfileByID(prof)
			if !exists {
				return "", "", "", "", http.StatusUnprocessableEntity, "unknown_profile", fmt.Errorf("unknown behavior_profile %q for slot %q", prof, slot)
			}
			if profSpec.EditStrategy.Mode == "read_only" && !config.FeatureSlotAllowsReadOnly(slot) {
				return "", "", "", "", http.StatusUnprocessableEntity, "invalid_profile", fmt.Errorf("behavior_profile %q is read_only and cannot be assigned to slot %q", prof, slot)
			}
			if config.FeatureSlotRequiresVision(slot) {
				hasVision := false
				if hasCat && cat.Vision != nil {
					hasVision = *cat.Vision
				} else {
					for _, rb := range effBundle.Routing.Roles {
						if rb.Engine == eng && rb.Model == model && rb.Vision {
							hasVision = true
							break
						}
					}
					if !hasVision {
						for _, rb := range effBundle.Routing.OptionalProfiles {
							if rb.Engine == eng && rb.Model == model && rb.Vision {
								hasVision = true
								break
							}
						}
					}
				}
				if !hasVision {
					return "", "", "", "", http.StatusUnprocessableEntity, "invalid_model", fmt.Errorf("model %q does not support vision and cannot be assigned to slot %q", model, slot)
				}
			}
			eff = strings.TrimSpace(rawEff)
			if eff != "" {
				if !config.IsValidEffortLevel(eff) {
					return "", "", "", "", http.StatusUnprocessableEntity, "invalid_effort", fmt.Errorf("invalid effort %q for slot %q", eff, slot)
				}
				if hasCat && (len(cat.Efforts) == 0 || !slices.Contains(cat.Efforts, eff)) {
					return "", "", "", "", http.StatusUnprocessableEntity, "invalid_effort", fmt.Errorf("effort %q is not supported by model %q", eff, model)
				}
			} else if hasCat {
				eff = strings.TrimSpace(cat.DefaultEffort)
			}
			return eng, model, prof, eff, 0, "", nil
		}

		slots := make([]string, 0, len(req.FeatureModels))
		for slot := range req.FeatureModels {
			slots = append(slots, slot)
		}
		slices.Sort(slots)
		for _, slot := range slots {
			if !config.IsValidFeatureSlot(slot) {
				return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_slot", fmt.Errorf("unknown feature slot %q", slot)
			}
			ovPtr := req.FeatureModels[slot]
			if ovPtr == nil {
				delete(next.FeatureModels, slot)
				continue
			}
			rawModel := strings.TrimSpace(ovPtr.Model)
			rawEffort := strings.TrimSpace(ovPtr.Effort)
			if rawModel == "" && rawEffort == "" && !ovPtr.NoFallback && len(ovPtr.Fallbacks) == 0 {
				delete(next.FeatureModels, slot)
				continue
			}
			if ovPtr.NoFallback && len(ovPtr.Fallbacks) > 0 {
				return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_fallback", fmt.Errorf("slot %q cannot specify fallbacks when no_fallback is true", slot)
			}
			if len(ovPtr.Fallbacks) > config.MaxFeatureModelFallbacks {
				return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_fallback", fmt.Errorf("slot %q allows at most %d fallbacks, got %d", slot, config.MaxFeatureModelFallbacks, len(ovPtr.Fallbacks))
			}

			var (
				eng, model, prof, eff string
				effPrimaryEng         string
				effPrimaryMod         string
				effPrimaryEff         string
			)
			if rawModel != "" {
				var (
					st   int
					code string
					err  error
				)
				eng, model, prof, eff, st, code, err = validateCandidate(slot, ovPtr.Engine, rawModel, ovPtr.BehaviorProfile, rawEffort)
				if err != nil {
					return settingsResponse{}, st, code, err
				}
				effPrimaryEng, effPrimaryMod, effPrimaryEff = eng, model, eff
			} else {
				base, hasBase := config.ResolveFeatureSlotBaseline(&effBundle, slot)
				if hasBase {
					effPrimaryEng = base.Engine
					effPrimaryMod = base.Model
					effPrimaryEff = base.DefaultEffort
				}
				if rawEffort != "" {
					if !config.IsValidEffortLevel(rawEffort) {
						return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_effort", fmt.Errorf("invalid effort %q for slot %q", rawEffort, slot)
					}
					if hasBase {
						var (
							cat    config.ModelCatalogEntry
							hasCat bool
						)
						if config.FeatureSlotAllowsReadOnly(slot) {
							cat, hasCat = findReviewModelCatalogEntry(&effBundle, base.Engine, base.Model)
						} else {
							cat, hasCat = effBundle.FindModelCatalogEntry(base.Engine, base.Model)
						}
						if hasCat && (len(cat.Efforts) == 0 || !slices.Contains(cat.Efforts, rawEffort)) {
							return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_effort", fmt.Errorf("effort %q is not supported by model %q", rawEffort, base.Model)
						}
					}
					eff = rawEffort
					effPrimaryEff = rawEffort
				}
			}

			var fallbacks []config.FallbackTarget
			if !ovPtr.NoFallback && len(ovPtr.Fallbacks) > 0 {
				type candKey struct {
					engine string
					model  string
					effort string
				}
				seen := map[candKey]bool{}
				if effPrimaryMod != "" {
					seen[candKey{engine: effPrimaryEng, model: effPrimaryMod, effort: effPrimaryEff}] = true
				}
				fallbacks = make([]config.FallbackTarget, 0, len(ovPtr.Fallbacks))
				for idx, fb := range ovPtr.Fallbacks {
					fbEng, fbMod, fbProf, fbEff, st, code, err := validateCandidate(slot, fb.Engine, fb.Model, fb.BehaviorProfile, fb.Effort)
					if err != nil {
						return settingsResponse{}, st, code, fmt.Errorf("slot %q fallback[%d]: %w", slot, idx, err)
					}
					k := candKey{engine: fbEng, model: fbMod, effort: fbEff}
					if seen[k] {
						return settingsResponse{}, http.StatusUnprocessableEntity, "invalid_fallback", fmt.Errorf("slot %q fallback[%d] duplicates an existing target (%s/%s)", slot, idx, fbEng, fbMod)
					}
					seen[k] = true
					fallbacks = append(fallbacks, config.FallbackTarget{
						Engine:          fbEng,
						Model:           fbMod,
						BehaviorProfile: fbProf,
						Effort:          fbEff,
					})
				}
			}

			next.FeatureModels[slot] = config.FeatureModelOverride{
				Engine:          eng,
				Model:           model,
				BehaviorProfile: prof,
				Effort:          eff,
				NoFallback:      ovPtr.NoFallback,
				Fallbacks:       fallbacks,
			}
		}
	}

	nowUnix := s.clock.Now().Unix()
	if err := s.store.SaveUserSettings(ctx, next, nowUnix); err != nil {
		return settingsResponse{}, http.StatusInternalServerError, "db_error", fmt.Errorf("failed to save settings: %w", err)
	}
	normalized := config.CloneUserSettings(config.NormalizeUserSettings(next))
	s.settingsMu.Lock()
	s.settings = normalized
	s.settingsRevision++
	rev := s.settingsRevision
	s.settingsMu.Unlock()

	s.applyRuntimeConcurrency(normalized)
	s.pruneExcessSwarmRuns(ctx)
	s.publishSettingsUpdated(normalized, rev, nowUnix)
	return s.buildSettingsResponse(normalized, rev), http.StatusOK, "", nil
}

func (s *Server) pruneExcessSwarmRuns(ctx context.Context) {
	if s == nil || s.swarm == nil {
		return
	}
	pruner, ok := s.swarm.(interface {
		PruneExcessRunsWithLimit(context.Context, int) (int64, error)
	})
	if !ok {
		return
	}
	cur, _ := s.CurrentSettings()
	limit := config.EffectiveSwarmMaxRetainedRuns(cur, s.cfg.Swarm)
	if ctx == nil {
		ctx = context.Background()
	}
	pruneCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := pruner.PruneExcessRunsWithLimit(pruneCtx, limit); err != nil && !errors.Is(err, context.Canceled) {
		s.reportErr(fmt.Errorf("server: prune excess swarm runs: %w", err))
	}
}

func (s *Server) handlePatchSettings(w http.ResponseWriter, r *http.Request) {
	var req patchSettingsRequest
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	resp, status, code, err := s.applySettingsPatch(r.Context(), req)
	if err != nil {
		if status == 0 {
			status = http.StatusInternalServerError
		}
		if code == "" {
			code = "internal_error"
		}
		writeJSONError(w, status, code, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, resp)
}

// resetUserSettings restores DefaultUserSettings. It deliberately resets only
// persisted UserSettings rows: managed engine credentials stored under
// <dataDir>/credentials/*.key are never deleted by DELETE /api/v1/settings.
func (s *Server) resetUserSettings(ctx context.Context) (settingsResponse, error) {
	s.settingsWriteMu.Lock()
	defer s.settingsWriteMu.Unlock()

	if err := s.store.DeleteUserSettings(ctx); err != nil {
		return settingsResponse{}, fmt.Errorf("failed to reset settings: %w", err)
	}
	defaults := config.DefaultUserSettings()
	s.settingsMu.Lock()
	s.settings = config.CloneUserSettings(defaults)
	s.settingsRevision++
	rev := s.settingsRevision
	s.settingsMu.Unlock()

	s.applyRuntimeConcurrency(defaults)
	s.pruneExcessSwarmRuns(ctx)
	nowUnix := s.clock.Now().Unix()
	s.publishSettingsUpdated(defaults, rev, nowUnix)
	return s.buildSettingsResponse(defaults, rev), nil
}

func (s *Server) handleDeleteSettings(w http.ResponseWriter, r *http.Request) {
	resp, err := s.resetUserSettings(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, resp)
}
