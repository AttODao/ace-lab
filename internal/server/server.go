// Package server implements the Layer 7 HTTP/1.1 REST API, gapless WebSocket event stream,
// Unix socket IPC router, optional :9119 compatibility status listener, and fixture seeder.
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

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
	DefaultStreamBufferSize = 512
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
	StreamBufferSize      int
	StreamWriteTimeout    time.Duration
	OnReplaySnapshotTaken func()
	OnStreamSubscribed    func()
	OnACPUpdate           func(sessionID string, ev acp.UpdateEvent)
	OnProbeExec           func(argv []string)
	OnError               func(err error)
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

	authToken          string
	authCookieName     string
	streamBufSize      int
	streamWriteTimeout time.Duration
	onReplaySnapshot   func()
	onStreamSubscribed func()
	onACPUpdate        func(string, acp.UpdateEvent)
	onProbeExec        func(argv []string)
	onError            func(error)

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

	bgCtx, bgCancel := context.WithCancel(context.Background())
	s := &Server{
		bundle:             opts.Bundle,
		cfg:                opts.Bundle.Daemon,
		configDir:          opts.ConfigDir,
		store:              opts.Store,
		blobs:              opts.Blobs,
		policy:             opts.Policy,
		bus:                opts.Bus,
		outbox:             opts.Outbox,
		quota:              opts.Quota,
		mcp:                opts.MCP,
		acp:                opts.ACP,
		backend:            opts.Backend,
		checkpoints:        opts.Checkpoints,
		flow:               opts.Flow,
		staticFS:           opts.StaticFS,
		clock:              opts.Clock,
		fixtureMode:        opts.FixtureMode,
		aceBinary:          opts.ACEBinary,
		authToken:          opts.AuthToken,
		authCookieName:     cookieName,
		streamBufSize:      opts.StreamBufferSize,
		streamWriteTimeout: opts.StreamWriteTimeout,
		onReplaySnapshot:   opts.OnReplaySnapshotTaken,
		onStreamSubscribed: opts.OnStreamSubscribed,
		onACPUpdate:        opts.OnACPUpdate,
		onProbeExec:        opts.OnProbeExec,
		onError:            opts.OnError,
		stopTokens:         make(map[string]time.Time),
		ipcTokens:          make(map[string]string),
		webhookDeliveries:  make(map[string]time.Time),
		wsClients:          make(map[*websocket.Conn]struct{}),
		bgCtx:              bgCtx,
		bgCancel:           bgCancel,
		mux:                http.NewServeMux(),
		compatMux:          http.NewServeMux(),
		ipcMux:             http.NewServeMux(),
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

func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/") {
			isForgejoWebhook := r.Method == http.MethodPost && r.URL.Path == "/api/v1/webhooks/forgejo"
			if !isForgejoWebhook {
				if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
					writeJSONError(w, http.StatusForbidden, "csrf_rejected", "cross-site request rejected")
					return
				}
				if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
					u, err := url.Parse(origin)
					if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
						writeJSONError(w, http.StatusForbidden, "origin_rejected", "cross-origin request rejected")
						return
					}
				}
				if s.authToken != "" && !s.verifyRequestAuth(r) {
					writeJSONError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid authentication token")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) verifyRequestAuth(r *http.Request) bool {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		tok := strings.TrimPrefix(auth, "Bearer ")
		if subtle.ConstantTimeCompare([]byte(tok), []byte(s.authToken)) == 1 {
			return true
		}
		return false
	}
	if c, err := r.Cookie(s.authCookieName); err == nil {
		if subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.authToken)) == 1 {
			return true
		}
	}
	return false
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

// ActiveWSClients returns the number of currently tracked WebSocket connections.
func (s *Server) ActiveWSClients() int {
	s.wsMu.Lock()
	defer s.wsMu.Unlock()
	return len(s.wsClients)
}

// BroadcastReconnectHint concurrently notifies all active WebSocket clients and closes them
// with StatusGoingAway before graceful shutdown.
func (s *Server) BroadcastReconnectHint(retryMS int) {
	payload, err := json.Marshal(map[string]any{
		"type":     "reconnect_hint",
		"retry_ms": retryMS,
	})
	if err != nil {
		s.reportErr(fmt.Errorf("server: marshal reconnect_hint: %w", err))
		return
	}
	s.wsMu.Lock()
	conns := make([]*websocket.Conn, 0, len(s.wsClients))
	for c := range s.wsClients {
		conns = append(conns, c)
	}
	s.wsMu.Unlock()
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func(conn *websocket.Conn) {
			defer wg.Done()
			wctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			if werr := conn.Write(wctx, websocket.MessageText, payload); werr != nil {
				s.reportErr(werr)
			}
			cancel()
			if cerr := conn.Close(websocket.StatusGoingAway, "server shutting down"); cerr != nil {
				s.reportErr(cerr)
			}
		}(c)
	}
	wg.Wait()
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
	s.mux.HandleFunc("GET /api/v1/bootstrap", s.handleBootstrap)
	s.mux.HandleFunc("GET /api/v1/stream", s.handleStreamWS)

	s.mux.HandleFunc("GET /api/v1/sessions", s.handleListSessions)
	s.mux.HandleFunc("POST /api/v1/sessions", s.handleCreateSession)
	s.mux.HandleFunc("GET /api/v1/sessions/{id}", s.handleGetSession)
	s.mux.HandleFunc("PATCH /api/v1/sessions/{id}", s.handlePatchSession)
	s.mux.HandleFunc("DELETE /api/v1/sessions/{id}", s.handleDeleteSession)

	s.mux.HandleFunc("POST /api/v1/sessions/{id}/messages", s.handlePostMessage)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/handoff-reply", s.handleHandoffReply)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/stop", s.handleStopSession)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/unlock", s.handleUnlockSession)
	s.mux.HandleFunc("PATCH /api/v1/sessions/{id}/model", s.handlePatchSessionModel)
	s.mux.HandleFunc("PATCH /api/v1/sessions/{id}/project", s.handlePatchSessionProject)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/rewind", s.handleRewindSession)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/handoff", s.handleHandoffSession)
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/evidence", s.handleGetEvidence)

	s.mux.HandleFunc("POST /api/v1/workers/stop-all", s.handleStopAllWorkers)

	s.mux.HandleFunc("POST /api/v1/blobs", s.handleUploadBlob)
	s.mux.HandleFunc("GET /api/v1/blobs/{sha256}", s.handleGetBlob)

	s.mux.HandleFunc("GET /api/v1/flows", s.handleListFlows)
	s.mux.HandleFunc("POST /api/v1/flows", s.handleCreateFlow)
	s.mux.HandleFunc("GET /api/v1/flows/{run_id}", s.handleGetFlow)
	s.mux.HandleFunc("DELETE /api/v1/flows/{run_id}", s.handleDeleteFlow)
	s.mux.HandleFunc("POST /api/v1/flows/{run_id}/nodes/{node_id}/steer", s.handleSteerFlowNode)
	s.mux.HandleFunc("POST /api/v1/flows/{run_id}/nodes/{node_id}/ack", s.handleAckFlowNode)

	s.mux.HandleFunc("GET /api/v1/ops", s.handleGetOps)
	s.mux.HandleFunc("POST /api/v1/incidents/ingest", s.handleIngestIncident)
	s.mux.HandleFunc("POST /api/v1/webhooks/forgejo", s.handleForgejoWebhook)
	s.mux.HandleFunc("POST /api/v1/facts/{sha}/undo", s.handleUndoFact)
	s.mux.HandleFunc("POST /api/v1/skills/trial", s.handleMountTrialSkill)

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
	if s.mcp != nil {
		s.ipcMux.Handle("POST /internal/ipc/mcp", s.mcp.NewIPCHandler())
		lookup := func(sessionID string) (acp.PreToolUsePolicy, bool) {
			if s.acp != nil {
				if pol, ok := s.acp.PreToolUsePolicyLookup(sessionID); ok {
					return pol, true
				}
			}
			return acp.PreToolUsePolicy{}, false
		}
		s.ipcMux.HandleFunc("POST /internal/ipc/pre-tool-use", acp.NewPreToolUseIPCHandlerWithPolicy(s.mcp, lookup))
	} else {
		unavailable := func(w http.ResponseWriter, _ *http.Request) {
			writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "MCP server not configured")
		}
		s.ipcMux.HandleFunc("POST /internal/ipc/mcp", unavailable)
		s.ipcMux.HandleFunc("POST /internal/ipc/pre-tool-use", unavailable)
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

type apiErrorEnvelope struct {
	Error apiErrorBody `json:"error"`
}

type apiErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(apiErrorEnvelope{
		Error: apiErrorBody{
			Code:    code,
			Message: msg,
		},
	}); err != nil {
		return
	}
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		s.reportErr(fmt.Errorf("server: encode json response: %w", err))
	}
}

func (s *Server) reportErr(err error) {
	if err != nil && s.onError != nil {
		s.onError(err)
	}
}

func isJSONContentType(header string) bool {
	if strings.TrimSpace(header) == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(header)
	if err != nil {
		return false
	}
	return mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
}

// decodeStrictJSON enforces Content-Type: application/json (when non-empty or required),
// http.MaxBytesReader (1 MiB -> 413), DisallowUnknownFields(), and single-object EOF.
func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) bool {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct != "" {
		if !isJSONContentType(ct) {
			writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
			return false
		}
	} else if !allowEmpty {
		if r.ContentLength != 0 {
			writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
			return false
		}
	}

	r.Body = http.MaxBytesReader(w, r.Body, MaxJSONBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "JSON body exceeds 1 MiB limit")
			return false
		}
		writeJSONError(w, http.StatusBadRequest, "bad_request", "failed to read request body: "+err.Error())
		return false
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == 0 {
		if allowEmpty {
			return true
		}
		writeJSONError(w, http.StatusBadRequest, "bad_request", "request body must be non-empty JSON")
		return false
	}
	if !isJSONContentType(ct) {
		writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return false
	}
	if trimmed[0] != '{' {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "request body must be a JSON object")
		return false
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON payload: "+err.Error())
		return false
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "request body must contain a single JSON object")
		return false
	}
	return true
}

func parseAfterSeq(r *http.Request) (int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("after_seq"))
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid after_seq %q (must be non-negative integer)", raw)
	}
	return n, nil
}

func generateHexToken(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (s *Server) projectConfigByID(id string) (config.ProjectConfig, bool) {
	for _, p := range s.cfg.Projects {
		if p.ID == id {
			return p, true
		}
	}
	return config.ProjectConfig{}, false
}

func (s *Server) findRoleBinding(roleID string) (config.RoleBinding, bool) {
	if b, ok := s.bundle.Routing.Roles[config.RoleID(roleID)]; ok {
		return b, true
	}
	if b, ok := s.bundle.Routing.OptionalProfiles[roleID]; ok {
		return b, true
	}
	return config.RoleBinding{}, false
}

func (s *Server) buildPolicyContext(ctx context.Context, row sessionRow) policy.SessionContext {
	var linkedPaths []string
	var linkedIDs []string
	if row.LinkedProjectIDs != "" && row.LinkedProjectIDs != "[]" {
		if err := json.Unmarshal([]byte(row.LinkedProjectIDs), &linkedIDs); err == nil {
			for _, lid := range linkedIDs {
				if pc, ok := s.projectConfigByID(lid); ok && pc.RootPath != "" {
					linkedPaths = append(linkedPaths, pc.RootPath)
				} else {
					var rp string
					if qerr := s.store.Reader().QueryRowContext(ctx, `SELECT root_path FROM projects WHERE id = ?;`, lid).Scan(&rp); qerr == nil && rp != "" {
						linkedPaths = append(linkedPaths, rp)
					}
				}
			}
		}
	}
	editMode := "fuzzy_4stage"
	blockMut := true
	if prof, ok := s.bundle.Profiles[row.BehaviorProfileID]; ok {
		if prof.EditStrategy.Mode != "" {
			editMode = prof.EditStrategy.Mode
		}
		blockMut = prof.EditStrategy.BlockShellFileMutation
	}
	return policy.SessionContext{
		SessionID:               row.ID,
		PrimaryProjectID:        row.PrimaryProjectID,
		WorktreePath:            row.WorktreePath,
		LinkedProjectPaths:      linkedPaths,
		Mode:                    row.Mode,
		EditStrategyMode:        editMode,
		BlockShellFileMutation:  blockMut,
		ConsecutiveGateFailures: row.ConsecutiveGateFailures,
	}
}

func (s *Server) trackWS(c *websocket.Conn) {
	s.wsMu.Lock()
	s.wsClients[c] = struct{}{}
	s.wsMu.Unlock()
}

func (s *Server) untrackWS(c *websocket.Conn) {
	s.wsMu.Lock()
	delete(s.wsClients, c)
	s.wsMu.Unlock()
}

type streamEventFrame struct {
	Type      string `json:"type"`
	Seq       int64  `json:"seq"`
	SessionID string `json:"session_id"`
	TurnSeq   int    `json:"turn_seq"`
	Layer     int    `json:"layer"`
	Kind      string `json:"kind"`
	Summary   string `json:"summary"`
	Payload   string `json:"payload,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

func (s *Server) handleStreamWS(w http.ResponseWriter, r *http.Request) {
	afterSeq, err := parseAfterSeq(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}

	// Subscribe BEFORE websocket.Accept and BEFORE taking the SQLite snapshot so events
	// published during upgrade, snapshot replay, or onReplaySnapshot are buffered seamlessly
	// with zero gaps and zero duplicates.
	sub := s.bus.Subscribe(s.streamBufSize)
	defer sub.Close()

	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		s.reportErr(fmt.Errorf("server: ws accept: %w", err))
		return
	}
	s.trackWS(conn)
	defer func() {
		s.untrackWS(conn)
		if cerr := conn.CloseNow(); cerr != nil {
			s.reportErr(cerr)
		}
	}()

	ctx := conn.CloseRead(r.Context())

	const replayPageSize = 500
	cursor := afterSeq
	snapshotMaxSeq := afterSeq
	var snapshot []eventView
	for {
		batch, qerr := s.queryEventsAfter(ctx, cursor, replayPageSize)
		if qerr != nil {
			if cerr := conn.Close(websocket.StatusInternalError, "snapshot query failed"); cerr != nil {
				s.reportErr(cerr)
			}
			return
		}
		for _, ev := range batch {
			snapshot = append(snapshot, ev)
			if ev.Seq > snapshotMaxSeq {
				snapshotMaxSeq = ev.Seq
			}
		}
		if len(batch) < replayPageSize {
			break
		}
		cursor = batch[len(batch)-1].Seq
	}

	// Deterministic overlap test hook fired strictly between SQLite snapshot and live loop entry.
	if s.onReplaySnapshot != nil {
		s.onReplaySnapshot()
	}

	for _, ev := range snapshot {
		if werr := s.writeWSJSON(ctx, conn, streamEventFrame{
			Type:      "event",
			Seq:       ev.Seq,
			SessionID: ev.SessionID,
			TurnSeq:   ev.TurnSeq,
			Layer:     ev.Layer,
			Kind:      ev.Kind,
			Summary:   ev.SummaryText,
			Payload:   ev.PayloadJSON,
			CreatedAt: ev.CreatedAt,
		}); werr != nil {
			if ctx.Err() == nil && errors.Is(werr, context.DeadlineExceeded) {
				if cerr := conn.Close(websocket.StatusPolicyViolation, "slow consumer write timeout"); cerr != nil {
					s.reportErr(cerr)
				}
			}
			return
		}
	}

	if s.onStreamSubscribed != nil {
		s.onStreamSubscribed()
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.bgCtx.Done():
			return
		case ev, ok := <-sub.C():
			if !ok {
				status := websocket.StatusNormalClosure
				reason := "stream closed"
				if sub.Evicted() {
					status = websocket.StatusPolicyViolation
					reason = "slow consumer evicted"
				}
				if cerr := conn.Close(status, reason); cerr != nil {
					s.reportErr(cerr)
				}
				return
			}
			// Deduplicate strictly against snapshotMaxSeq (never advancing on live frames)
			// so out-of-order concurrent live commits are never dropped.
			if ev.Seq > 0 && ev.Seq <= snapshotMaxSeq {
				continue
			}
			if werr := s.writeWSJSON(ctx, conn, streamEventFrame{
				Type:      "event",
				Seq:       ev.Seq,
				SessionID: ev.SessionID,
				TurnSeq:   ev.TurnSeq,
				Layer:     ev.Layer,
				Kind:      ev.Kind,
				Summary:   ev.Summary,
				Payload:   ev.Payload,
				CreatedAt: ev.CreatedAt,
			}); werr != nil {
				if ctx.Err() == nil && errors.Is(werr, context.DeadlineExceeded) {
					if cerr := conn.Close(websocket.StatusPolicyViolation, "slow consumer write timeout"); cerr != nil {
						s.reportErr(cerr)
					}
				}
				return
			}
		}
	}
}

func (s *Server) writeWSJSON(ctx context.Context, conn *websocket.Conn, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, s.streamWriteTimeout)
	defer cancel()
	return conn.Write(wctx, websocket.MessageText, data)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func (s *Server) recordAndPublishEvent(ctx context.Context, ev db.EventRecord) (int64, error) {
	if ev.CreatedAt == 0 {
		ev.CreatedAt = s.clock.Now().Unix()
	}
	ev.SummaryText = truncateUTF8Bytes(ev.SummaryText, db.MaxEventSummaryBytes)
	seq, err := s.store.InsertEvent(ctx, ev)
	if err != nil {
		return 0, err
	}
	payload := ""
	if ev.PayloadJSON != nil {
		payload = *ev.PayloadJSON
	}
	s.bus.Publish(notify.Event{
		Seq:       seq,
		SessionID: ev.SessionID,
		TurnSeq:   ev.TurnSeq,
		Layer:     ev.Layer,
		Kind:      ev.Kind,
		Summary:   ev.SummaryText,
		Payload:   payload,
		CreatedAt: ev.CreatedAt,
	})
	return seq, nil
}

func (s *Server) resolveOutbox(ctx context.Context, upsertKey string) (int64, error) {
	if s.outbox != nil {
		return s.outbox.Resolve(ctx, upsertKey)
	}
	res, err := s.store.Writer().ExecContext(ctx,
		`UPDATE outbox_notifications SET resolved_at = ? WHERE external_upsert_key = ? AND resolved_at IS NULL;`,
		s.clock.Now().Unix(), upsertKey,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Server) worktreesRoot() string {
	return filepath.Join(s.cfg.DataDir, "worktrees")
}

func (s *Server) scratchDirForSession(sessionID string) string {
	return filepath.Join(s.cfg.DataDir, "scratch", sessionID)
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
