// Package server implements the Layer 7 HTTP/1.1 REST API, gapless WebSocket event stream,
// Unix socket IPC router, optional :9119 compatibility status listener, and fixture seeder.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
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
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/AttODao/ace-lab/internal/ship"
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
)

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
	Checkpoints *ship.CheckpointManager
	Flow        *flow.FlowEngine
	StaticFS    fs.FS
	Clock       config.Clock
	FixtureMode bool
	ACEBinary   string

	AuthToken             string
	AuthCookieName        string
	AllowedOrigins        []string
	StreamBufferSize      int
	StreamWriteTimeout    time.Duration
	OnReplaySnapshotTaken func()
	OnStreamSubscribed    func()
	OnACPUpdate           func(sessionID string, ev acp.UpdateEvent)
	OnProbeExec           func(argv []string)
	OnError               func(err error)

	// ExtraRouteGroups mounts additional domain routes onto the primary mux
	// behind securityMiddleware and ahead of the /api/ JSON 404 fallback.
	ExtraRouteGroups []func(*http.ServeMux)
	// WebhookProviders registers or overrides named webhook providers mounted
	// at POST /api/v1/webhooks/{provider} (with "forgejo" pre-registered).
	WebhookProviders map[string]WebhookProvider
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
	checkpoints *ship.CheckpointManager
	flow        *flow.FlowEngine
	staticFS    fs.FS
	clock       config.Clock
	fixtureMode bool
	aceBinary   string

	authToken             string
	authCookieName        string
	allowedOrigins        map[string]struct{}
	allowedOriginPatterns []string
	streamBufSize         int
	streamWriteTimeout    time.Duration
	onReplaySnapshot      func()
	onStreamSubscribed    func()
	onACPUpdate           func(string, acp.UpdateEvent)
	onProbeExec           func(argv []string)
	onError               func(error)

	extraRouteGroups []func(*http.ServeMux)
	webhookProviders map[string]WebhookProvider

	draining atomic.Bool

	stopTokenMu sync.Mutex
	stopTokens  map[string]time.Time

	ipcTokenMu sync.Mutex
	ipcTokens  map[string]string

	incidentMu sync.Mutex

	webhookMu         sync.Mutex
	webhookDeliveries map[string]time.Time

	wsMu      sync.Mutex
	wsClients map[*websocket.Conn]struct{}

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup

	mux       *http.ServeMux
	compatMux *http.ServeMux
	ipcMux    *http.ServeMux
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
		checkpoints:           opts.Checkpoints,
		flow:                  opts.Flow,
		staticFS:              opts.StaticFS,
		clock:                 opts.Clock,
		fixtureMode:           opts.FixtureMode,
		aceBinary:             opts.ACEBinary,
		authToken:             opts.AuthToken,
		authCookieName:        cookieName,
		allowedOrigins:        allowedOrigins,
		allowedOriginPatterns: allowedOriginPatterns,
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
		ipcTokens:             make(map[string]string),
		webhookDeliveries:     make(map[string]time.Time),
		wsClients:             make(map[*websocket.Conn]struct{}),
		bgCtx:                 bgCtx,
		bgCancel:              bgCancel,
		mux:                   http.NewServeMux(),
		compatMux:             http.NewServeMux(),
		ipcMux:                http.NewServeMux(),
	}
	if _, hasForgejo := s.webhookProviders["forgejo"]; !hasForgejo {
		s.webhookProviders["forgejo"] = forgejoWebhookProvider{server: s}
	}

	s.registerRoutes()
	s.registerCompatRoutes()
	s.registerIPCRoutes()
	return s, nil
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

// IPCHandler returns the Unix domain socket handler (/internal/ipc/mcp and /internal/ipc/pre-tool-use).
func (s *Server) IPCHandler() http.Handler {
	return s.ipcMux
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
	s.SetDraining(true)
	s.bgCancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.bgWG.Wait()
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SyncProjects upserts configured projects from config.toml into the SQLite projects table.
func (s *Server) SyncProjects(ctx context.Context) error {
	nowUnix := s.clock.Now().Unix()
	for _, p := range s.cfg.Projects {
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
		if _, err := s.store.Writer().ExecContext(ctx, `
			INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, pinned_rank, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				monogram = excluded.monogram,
				category_glyph = excluded.category_glyph,
				display_name = excluded.display_name,
				root_path = excluded.root_path,
				capability_tags = excluded.capability_tags,
				accent_token = excluded.accent_token,
				pinned_rank = excluded.pinned_rank;`,
			p.ID, p.Monogram, p.CategoryGlyph, p.DisplayName, p.RootPath, string(tagsJSON), p.AccentToken, pinned, nowUnix,
		); err != nil {
			return fmt.Errorf("server: sync project %s: %w", p.ID, err)
		}
	}
	return nil
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/v1/auth/status", s.handleAuthStatus)
	s.mux.HandleFunc("POST /api/v1/auth/session", s.handleAuthSession)
	s.mux.HandleFunc("GET /api/v1/bootstrap", s.handleBootstrap)
	s.mux.HandleFunc("GET /api/v1/stream", s.handleStreamWS)

	s.registerSessionRoutes()
	s.registerBlobRoutes()
	s.registerFlowRoutes()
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

func (s *Server) registerIPCRoutes() {
	if s.mcp != nil && s.acp != nil {
		acp.RegisterIPCRoutes(s.ipcMux, s.mcp, s.acp)
	} else if s.mcp != nil {
		s.ipcMux.Handle("POST /internal/ipc/mcp", s.mcp.NewIPCHandler())
		s.ipcMux.HandleFunc("POST "+acp.PreToolUseIPCPath, acp.NewPreToolUseIPCHandlerWithPolicy(s.mcp, func(string) (acp.PreToolUsePolicy, bool) {
			return acp.PreToolUsePolicy{}, false
		}))
	} else {
		unavailable := func(w http.ResponseWriter, _ *http.Request) {
			writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "MCP server not configured")
		}
		s.ipcMux.HandleFunc("POST /internal/ipc/mcp", unavailable)
		s.ipcMux.HandleFunc("POST "+acp.PreToolUseIPCPath, unavailable)
	}
	s.ipcMux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONError(w, http.StatusNotFound, "not_found", "IPC endpoint not found")
	})
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if s.staticFS == nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if _, err := io.WriteString(w, "<!doctype html><html><head><title>ace-lab</title></head><body><h1>ace-lab server running</h1></body></html>\n"); err != nil {
			s.reportErr(err)
		}
		return
	}

	reqPath := strings.TrimPrefix(r.URL.Path, "/")
	if reqPath == "" {
		reqPath = "index.html"
	}
	if info, err := fs.Stat(s.staticFS, reqPath); err == nil && !info.IsDir() {
		http.FileServerFS(s.staticFS).ServeHTTP(w, r)
		return
	}
	// SPA fallback to index.html for extension-less routes.
	if !strings.Contains(filepath.Base(reqPath), ".") {
		data, err := fs.ReadFile(s.staticFS, "index.html")
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "failed to load index.html")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if _, werr := w.Write(data); werr != nil {
			s.reportErr(werr)
		}
		return
	}
	writeJSONError(w, http.StatusNotFound, "not_found", "asset not found")
}

// CompatStatusResponse matches the optional :9119 status deck compatibility schema verbatim.
type CompatStatusResponse struct {
	Overall          string                    `json:"overall"`
	GatewayState     string                    `json:"gateway_state"`
	GatewayBusy      bool                      `json:"gateway_busy"`
	ActiveAgents     int                       `json:"active_agents"`
	ActiveSessions   int                       `json:"active_sessions"`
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
		GatewayBusy:    activeAgents > 0 || activeSessions > 0,
		ActiveAgents:   activeAgents,
		ActiveSessions: activeSessions,
		GatewayPlatforms: map[string]CompatPlatform{
			"web": {State: "connected"},
		},
		Memory: CompatMemoryStatus{
			GatewayRSSMB: rssMB,
			Pressure:     pressure,
		},
		CanUpdateLegacy: !draining && activeAgents == 0 && activeSessions == 0,
	})
}
