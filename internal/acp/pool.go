package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/notify"
)

type driverHealthChecker interface {
	Alive() bool
}

type inProcessHTTPDriver interface {
	IsInProcessHTTP() bool
}

func isInProcessHTTP(d EngineDriver, cfg SessionConfig) bool {
	if strings.TrimSpace(cfg.EngineSpec.Kind) == OpenAIHTTPDriverKind {
		return true
	}
	if d != nil {
		if h, ok := d.(inProcessHTTPDriver); ok && h.IsInProcessHTTP() {
			return true
		}
	}
	return false
}

func isDriverAlive(d EngineDriver) bool {
	if d == nil {
		return false
	}
	if hc, ok := d.(driverHealthChecker); ok {
		return hc.Alive()
	}
	return true
}

// isSessionLoadNotFoundErr reports whether err represents a stale or missing
// provider session (as opposed to an unexpected transport/protocol failure).
func isSessionLoadNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		msg := strings.ToLower(strings.TrimSpace(rpcErr.Message))
		if rpcErr.Code == -32002 || rpcErr.Code == -32004 {
			// Known session-scoped RPC codes: accept an empty or session-scoped
			// message, but never swallow unrelated resource failures such as
			// "model not found", "token expired" or "quota expired".
			if msg == "" ||
				strings.Contains(msg, "session") ||
				msg == "not found" ||
				msg == "resource not found" {
				return true
			}
		}
		return hasSessionScopedNotFoundPhrase(msg)
	}
	return hasSessionScopedNotFoundPhrase(strings.ToLower(err.Error()))
}

// hasSessionScopedNotFoundPhrase reports whether msg contains explicit
// session-scoped missing/expired phrasing, so that generic provider errors
// (for example "model not found" or "quota expired") are never misclassified
// as a stale provider session.
func hasSessionScopedNotFoundPhrase(msg string) bool {
	for _, needle := range []string{
		"session not found",
		"no such session",
		"unknown session",
		"session does not exist",
		"session expired",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return strings.Contains(msg, "openai_http session") && strings.Contains(msg, "not found")
}

// dedicatedLaneWarmLimit is the warm-driver budget of an isolated dedicated lane
// (auto_title, side_session, compaction): exactly one warm driver per lane. It is a pure alias of
// dedicatedLaneSubprocessCap so the lane's concurrency cap and its warm budget can never
// drift apart.
const dedicatedLaneWarmLimit = dedicatedLaneSubprocessCap

// ActiveWarmWorkers returns the number of unique currently live warm engine drivers.
// Only main-lane non-HTTP drivers count toward the warm pool budget; dedicated lane
// drivers (auto_title, side_session, compaction) own isolated slots and are excluded.
func (m *WorkerManager) ActiveWarmWorkers() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := make(map[EngineDriver]struct{}, len(m.sessions))
	for _, ms := range m.sessions {
		ms.mu.Lock()
		if isDriverAlive(ms.driver) && !isInProcessHTTP(ms.driver, ms.cfg) &&
			normalizeSubprocessLane(ms.cfg.SubprocessLane) == SubprocessLaneMain {
			seen[ms.driver] = struct{}{}
		}
		ms.mu.Unlock()
	}
	return len(seen)
}

// ActiveTurnCount returns the number of currently active in-flight turns across managed sessions.
func (m *WorkerManager) ActiveTurnCount() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, ms := range m.sessions {
		if ms == nil {
			continue
		}
		ms.mu.Lock()
		if ms.running {
			count++
		}
		ms.mu.Unlock()
	}
	return count
}

func (m *WorkerManager) publishWorkersUpdated() {
	if m == nil || m.bus == nil {
		return
	}
	warm := m.ActiveWarmWorkers()
	m.mu.Lock()
	maxWarm := m.maxWarm
	m.mu.Unlock()
	if maxWarm < 1 {
		maxWarm = 3
	}
	payload, err := json.Marshal(map[string]int{
		"warm":     warm,
		"max_warm": maxWarm,
	})
	if err != nil {
		return
	}
	m.bus.PublishEphemeral(notify.Event{
		Seq:       0,
		Layer:     1,
		Kind:      "workers_updated",
		Summary:   fmt.Sprintf("Warm workers: %d/%d", warm, maxWarm),
		Payload:   string(payload),
		CreatedAt: m.clock.Now().Unix(),
	})
}

func (m *WorkerManager) handleDriverExit(drv EngineDriver) {
	if m == nil || drv == nil {
		return
	}
	var detached []detachedSession
	stillReferencedRunning := false
	anyNonHTTP := false
	m.mu.Lock()
	for _, ms := range m.sessions {
		if ms == nil {
			continue
		}
		ms.mu.Lock()
		if ms.driver == drv {
			// Only main-lane non-HTTP drivers are counted by ActiveWarmWorkers, so only
			// their exit can change the published warm-worker counters.
			if !isInProcessHTTP(drv, ms.cfg) && normalizeSubprocessLane(ms.cfg.SubprocessLane) == SubprocessLaneMain {
				anyNonHTTP = true
			}
			if !ms.running {
				detached = append(detached, detachedSession{
					runtimeDir:   ms.cfg.RuntimeDir,
					steerDir:     ms.cfg.SteerDir,
					sessionID:    ms.cfg.SessionID,
					acpSessionID: ms.acpSessionID,
				})
				ms.driver = nil
				if !ms.cfg.EngineSpec.SupportsSessionLoad {
					ms.acpSessionID = ""
				}
				m.clearReviewerPinLocked(ms)
			} else {
				stillReferencedRunning = true
			}
		}
		ms.mu.Unlock()
	}
	if len(detached) > 0 {
		m.syncDriverRefsLocked(drv)
	}
	m.mu.Unlock()

	if len(detached) > 0 {
		m.cleanupDetached(context.Background(), detached)
	}
	if (len(detached) > 0 || stillReferencedRunning) && anyNonHTTP {
		m.publishWorkersUpdated()
	}
}

// driverRefsLocked counts managed sessions referencing d plus active fork pins. Caller must hold m.mu.
func (m *WorkerManager) driverRefsLocked(d EngineDriver) (refs int, anyRunning bool) {
	refs = m.driverPins[d]
	for _, ms := range m.sessions {
		ms.mu.Lock()
		if ms.driver == d {
			refs++
			if ms.running || ms.activeMCPCalls > 0 {
				anyRunning = true
			}
		}
		ms.mu.Unlock()
	}
	return refs, anyRunning
}

// collectDriverSlotsLocked groups live drivers with their attached sessions. Caller must hold m.mu.
// When filterLane is true, sessions whose normalized subprocess lane differs from lane are skipped
// so dedicated-lane eviction only ever considers drivers belonging to that lane.
func (m *WorkerManager) collectDriverSlotsLocked(excludeID string, lane SubprocessLane, filterLane bool) map[EngineDriver]*workerSlot {
	slots := make(map[EngineDriver]*workerSlot)
	wantLane := normalizeSubprocessLane(lane)
	for id, ms := range m.sessions {
		ms.mu.Lock()
		d := ms.driver
		busy := ms.running || ms.activeMCPCalls > 0
		httpDriver := isInProcessHTTP(d, ms.cfg)
		sessionLane := normalizeSubprocessLane(ms.cfg.SubprocessLane)
		ms.mu.Unlock()
		if d == nil || httpDriver {
			continue
		}
		if filterLane && sessionLane != wantLane {
			continue
		}
		slot, ok := slots[d]
		if !ok {
			slot = &workerSlot{
				d:        d,
				lastUsed: d.LastUsed(),
				pinned:   m.driverPins[d] > 0,
			}
			slots[d] = slot
		}
		if busy {
			slot.anyRunning = true
		}
		if id == excludeID {
			slot.excluded = true
		}
		slot.sessions = append(slot.sessions, ms)
	}
	return slots
}

func (m *WorkerManager) clearReviewerPinLocked(ms *managedSession) {
	if ms.reviewerPinDrv == nil {
		return
	}
	d := ms.reviewerPinDrv
	ms.reviewerPinDrv = nil
	if n := m.driverPins[d] - 1; n <= 0 {
		delete(m.driverPins, d)
	} else {
		m.driverPins[d] = n
	}
}

func (m *WorkerManager) cleanupDetached(ctx context.Context, detached []detachedSession) {
	for _, d := range detached {
		if cerr := CleanupSteerQueueOnly(ctx, d.runtimeDir, d.steerDir, d.acpSessionID); cerr != nil {
			if m.bus != nil {
				m.bus.PublishEphemeral(notify.Event{
					SessionID: d.sessionID,
					Kind:      "warning",
					Summary:   cerr.Error(),
					CreatedAt: m.clock.Now().Unix(),
				})
			}
		}
	}
}

// TouchSession updates the LRU timestamp and inactivity watchdog for sessionID's warm driver.
func (m *WorkerManager) TouchSession(sessionID string) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	m.mu.Lock()
	ms := m.sessions[sessionID]
	m.mu.Unlock()
	if ms == nil {
		return
	}
	ms.mu.Lock()
	drv := ms.driver
	ms.mu.Unlock()
	if drv == nil {
		return
	}
	drv.Touch()
	if an, ok := drv.(activityNotifier); ok {
		an.NotifyActivity()
	}
}

// WorkerPID returns the live worker PID (0 if no subprocess driver is running for sessionID).
func (m *WorkerManager) WorkerPID(sessionID string) int {
	m.mu.Lock()
	ms := m.sessions[sessionID]
	m.mu.Unlock()
	if ms == nil {
		return 0
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.driver == nil {
		return 0
	}
	return ms.driver.PID()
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
	if cfg.DisableAllTools {
		return nil
	}
	servers := make([]MCPServerSpec, 0, 1+len(cfg.ExtraMCPServers))
	serverName := DefaultMCPServerName
	if cfg.Visibility != nil && cfg.Visibility.IsSwarmWorker {
		serverName = SwarmMCPServerName
	}
	servers = append(servers, BuildBuiltinMCPServerNamed(serverName, cfg.ACECommand, cfg.SessionID, cfg.IPCSock, cfg.IPCToken, cfg.SteerDir))
	servers = append(servers, cfg.ExtraMCPServers...)
	return CanonicalizeMCPServers(servers)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (m *WorkerManager) driverFactoryFor(kind string) (DriverFactory, error) {
	k := strings.TrimSpace(kind)
	if k == "" {
		k = DefaultDriverKind
	}
	fn, ok := m.driverFactories[k]
	if !ok || fn == nil {
		return nil, fmt.Errorf("acp: unsupported engine driver kind %q", k)
	}
	return fn, nil
}

func (m *WorkerManager) evictLRUIfNeeded(excludeID string) {
	m.evictLRUWithReserve(excludeID, 1)
}

func (m *WorkerManager) evictLRUWithReserve(excludeID string, reserve int) int {
	return m.evictLRUForLaneWithReserve(SubprocessLaneMain, excludeID, reserve)
}

// evictLRUForLaneWithReserve evicts idle unpinned drivers belonging to lane until the
// lane's warm budget (m.maxWarm for the main lane, dedicatedLaneSubprocessCap for
// dedicated lanes) minus reserve is satisfied. Only main-lane evictions broadcast
// workers_updated.
func (m *WorkerManager) evictLRUForLaneWithReserve(lane SubprocessLane, excludeID string, reserve int) int {
	lane = normalizeSubprocessLane(lane)
	if reserve < 0 {
		reserve = 0
	}
	var toClose []EngineDriver
	var detached []detachedSession
	m.mu.Lock()
	limit := dedicatedLaneSubprocessCap
	if lane == SubprocessLaneMain {
		limit = m.maxWarm
		if limit < 1 {
			limit = 3
		}
	}
	maxAllowed := limit - reserve
	if maxAllowed < 0 {
		maxAllowed = 0
	}
	slots := m.collectDriverSlotsLocked(excludeID, lane, true)
	for len(slots) > maxAllowed {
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
		delete(slots, oldest.d)
		for _, ms := range oldest.sessions {
			ms.mu.Lock()
			if ms.driver == oldest.d && !ms.running && ms.activeMCPCalls == 0 {
				detached = append(detached, detachedSession{
					runtimeDir:   ms.cfg.RuntimeDir,
					steerDir:     ms.cfg.SteerDir,
					sessionID:    ms.cfg.SessionID,
					acpSessionID: ms.acpSessionID,
				})
				ms.driver = nil
			}
			ms.mu.Unlock()
		}
		m.syncDriverRefsLocked(oldest.d)
		toClose = append(toClose, oldest.d)
	}
	m.mu.Unlock()

	for _, d := range toClose {
		d.Close()
	}
	m.cleanupDetached(context.Background(), detached)
	if lane == SubprocessLaneMain && len(toClose) > 0 {
		m.publishWorkersUpdated()
	}
	return len(toClose)
}

// ReapIdle closes all idle unpinned warm drivers whose LastUsed age is >= idleTTL according to m.clock.
func (m *WorkerManager) ReapIdle() int {
	now := m.clock.Now()
	var toClose []EngineDriver
	var detached []detachedSession
	reapedMainLane := false
	m.mu.Lock()
	slots := m.collectDriverSlotsLocked("", SubprocessLaneMain, false)
	for _, slot := range slots {
		if slot.anyRunning || slot.pinned || now.Sub(slot.lastUsed) < m.idleTTL {
			continue
		}
		for _, ms := range slot.sessions {
			ms.mu.Lock()
			if ms.driver == slot.d && !ms.running && ms.activeMCPCalls == 0 {
				detached = append(detached, detachedSession{
					runtimeDir:   ms.cfg.RuntimeDir,
					steerDir:     ms.cfg.SteerDir,
					sessionID:    ms.cfg.SessionID,
					acpSessionID: ms.acpSessionID,
				})
				ms.driver = nil
				if normalizeSubprocessLane(ms.cfg.SubprocessLane) == SubprocessLaneMain {
					reapedMainLane = true
				}
			}
			ms.mu.Unlock()
		}
		m.syncDriverRefsLocked(slot.d)
		toClose = append(toClose, slot.d)
	}
	m.ephemeralSessions.Range(func(k, _ any) bool {
		if sid, ok := k.(string); ok {
			if _, exists := m.sessions[sid]; !exists {
				m.ephemeralSessions.Delete(sid)
			}
		}
		return true
	})
	m.mu.Unlock()

	for _, d := range toClose {
		d.Close()
	}
	m.cleanupDetached(context.Background(), detached)
	if reapedMainLane && len(toClose) > 0 {
		m.publishWorkersUpdated()
	}
	return len(toClose)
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

func (m *WorkerManager) ensureDriver(ctx context.Context, ms *managedSession, forceNew bool, effortOverride ...string) (EngineDriver, string, string, bool, error) {
	override := ""
	if len(effortOverride) > 0 {
		override = strings.TrimSpace(effortOverride[0])
	}

	ms.mu.Lock()
	cfg := ms.cfg
	existing := ms.driver
	existingSID := ms.acpSessionID
	existingHash := ms.frozenPrefixSHA256
	baselineEffort := strings.TrimSpace(ms.baselineEffort)
	ms.mu.Unlock()

	isHTTP := strings.TrimSpace(cfg.EngineSpec.Kind) == OpenAIHTTPDriverKind
	lane := normalizeSubprocessLane(cfg.SubprocessLane)

	if existing != nil && !forceNew {
		if isDriverAlive(existing) {
			existing.Touch()
			if us, ok := existing.(UnattendedSetter); ok {
				us.SetUnattended(cfg.UnattendedMode)
			}
			if baselineEffort == "" && existingSID != "" {
				if ei, ok := existing.(EffortInspector); ok {
					if live := strings.TrimSpace(ei.CurrentEffort(existingSID)); live != "" {
						baselineEffort = live
						ms.mu.Lock()
						if ms.baselineEffort == "" {
							ms.baselineEffort = live
						}
						ms.mu.Unlock()
					}
				}
			}
			desiredEffort := firstNonEmpty(override, cfg.Effort, baselineEffort)
			if sd, ok := existing.(*acpStdioDriver); ok && existingSID != "" {
				if serr := sd.syncSessionModelAndMode(ctx, existingSID, cfg.ModelID, cfg.Mode, desiredEffort); serr != nil {
					return nil, "", "", false, serr
				}
			} else if eu, ok := existing.(EffortUpdater); ok && existingSID != "" && desiredEffort != "" {
				if serr := eu.SetEffort(ctx, existingSID, desiredEffort); serr != nil {
					return nil, "", "", false, serr
				}
			}
			return existing, existingSID, existingHash, false, nil
		}
		shouldClose := false
		m.mu.Lock()
		ms.mu.Lock()
		m.clearReviewerPinLocked(ms)
		if ms.driver == existing {
			ms.driver = nil
			if !ms.cfg.EngineSpec.SupportsSessionLoad {
				ms.acpSessionID = ""
			}
		}
		ms.mu.Unlock()
		refs, anyRunning := m.syncDriverRefsLocked(existing)
		shouldClose = refs == 0 && !anyRunning
		m.mu.Unlock()

		if shouldClose {
			existing.Close()
		}
		cerr := CleanupSteerQueueOnly(ctx, cfg.RuntimeDir, cfg.SteerDir, existingSID)
		if !isInProcessHTTP(existing, cfg) && lane == SubprocessLaneMain {
			m.publishWorkersUpdated()
		}
		if cerr != nil {
			return nil, "", "", false, cerr
		}
	}
	if existing != nil && forceNew {
		shouldClose := false
		m.mu.Lock()
		ms.mu.Lock()
		m.clearReviewerPinLocked(ms)
		if ms.driver == existing {
			ms.driver = nil
			ms.acpSessionID = ""
		}
		ms.mu.Unlock()
		refs, anyRunning := m.syncDriverRefsLocked(existing)
		shouldClose = refs == 0 && !anyRunning
		m.mu.Unlock()

		if shouldClose {
			existing.Close()
			if !isInProcessHTTP(existing, cfg) && lane == SubprocessLaneMain {
				m.publishWorkersUpdated()
			}
		} else if serr := existing.CancelSession(existingSID); serr != nil && !errors.Is(serr, ErrWorkerClosed) {
			if m.bus != nil {
				m.bus.PublishEphemeral(notify.Event{
					SessionID: cfg.SessionID,
					Kind:      "warning",
					Summary:   serr.Error(),
					CreatedAt: m.clock.Now().Unix(),
				})
			}
		}
		if cerr := CleanupSteerQueueOnly(ctx, cfg.RuntimeDir, cfg.SteerDir, existingSID); cerr != nil {
			return nil, "", "", false, cerr
		}
	}

	if !isHTTP {
		m.evictLRUForLaneWithReserve(lane, cfg.SessionID, 1)
	}

	servers := m.buildCanonicalMCPServers(cfg)
	toolNames := m.toolNamesForConfig(cfg)
	prefixSHA, err := ComputeFrozenPrefixSHA256(cfg.StaticPrefix, servers, toolNames)
	if err != nil {
		return nil, "", "", false, err
	}

	factory, ferr := m.driverFactoryFor(cfg.EngineSpec.Kind)
	if ferr != nil {
		return nil, "", "", false, ferr
	}

	cb := cfg.Callbacks
	cb.Unattended = cfg.UnattendedMode
	sessionIDForUpdates := cfg.SessionID
	cb.OnUpdate = func(ev UpdateEvent) {
		m.dispatchDriverUpdate(sessionIDForUpdates, ev)
	}
	origOnExit := cfg.Callbacks.OnExit
	var exitMu sync.Mutex
	var boundDrv EngineDriver
	exitedEarly := false
	cb.OnExit = func() {
		if origOnExit != nil {
			origOnExit()
		}
		exitMu.Lock()
		d := boundDrv
		if d == nil {
			exitedEarly = true
		}
		exitMu.Unlock()
		if d != nil {
			m.handleDriverExit(d)
		}
	}
	driverCfg := cfg
	driverCfg.Callbacks = cb
	if cfg.DisableAllTools {
		driverCfg.SkillsAddDir = ""
	} else if strings.TrimSpace(driverCfg.SkillsAddDir) == "" {
		addDir, skillsMountDir := SessionSkillsAddDir(cfg.RuntimeDir, cfg.SessionID)
		if addDir != "" {
			driverCfg.SkillsAddDir = addDir
			if strings.TrimSpace(driverCfg.PolicyContext.SkillsMountDir) == "" {
				driverCfg.PolicyContext.SkillsMountDir = skillsMountDir
			}
		}
	}

	actTimeout := m.activityTimeout
	if cfg.EngineSpec.ActivityTimeoutS > 0 {
		actTimeout = time.Duration(cfg.EngineSpec.ActivityTimeoutS) * time.Second
	}
	drv, derr := factory(ctx, driverCfg, DriverLimits{
		Clock:           m.clock,
		CancelGrace:     m.cancelGrace,
		SIGTERMGrace:    m.sigtermGrace,
		ActivityTimeout: actTimeout,
	})
	if derr != nil {
		return nil, "", "", false, derr
	}
	exitMu.Lock()
	boundDrv = drv
	early := exitedEarly
	exitMu.Unlock()
	if early {
		m.handleDriverExit(drv)
	}

	sessParams := DriverSessionParams{
		SessionID:         cfg.SessionID,
		ProviderSessionID: existingSID,
		ModelID:           cfg.ModelID,
		Mode:              cfg.Mode,
		Effort:            cfg.Effort,
		WorktreePath:      cfg.WorktreePath,
		StaticPrefix:      cfg.StaticPrefix,
		MCPServers:        servers,
		Profile:           cfg.Profile,
		Callbacks:         cb,
	}

	var acpSID string
	var nerr error
	startedFresh := false
	if !forceNew && existingSID != "" && cfg.EngineSpec.SupportsSessionLoad {
		acpSID, nerr = func() (string, error) {
			ms.mu.Lock()
			ms.loadingSession = true
			ms.mu.Unlock()
			defer func() {
				ms.mu.Lock()
				ms.loadingSession = false
				ms.mu.Unlock()
			}()
			return drv.LoadSession(ctx, sessParams)
		}()
		// A deterministic model mismatch (session/set_model reported a different active model
		// than requested) must not waste a fresh session/new fallback, so it is excluded here
		// alongside crashed/closed workers.
		if nerr != nil && ctx.Err() == nil && !errors.Is(nerr, ErrWorkerCrashed) &&
			!errors.Is(nerr, ErrWorkerClosed) && !errors.Is(nerr, ErrModelMismatch) {
			loadErr := nerr
			acpSID, nerr = drv.NewSession(ctx, sessParams)
			if nerr == nil {
				m.newCount.Add(1)
				startedFresh = true
				if isSessionLoadNotFoundErr(loadErr) {
					log.Printf("acp: session/load not found for session=%s provider_sid=%s (%v); recovered via session/new", cfg.SessionID, existingSID, loadErr)
				} else if m.bus != nil {
					m.bus.PublishEphemeral(notify.Event{
						SessionID: cfg.SessionID,
						Kind:      "warning",
						Summary:   fmt.Sprintf("session/load failed for %s (%v); falling back to session/new", existingSID, loadErr),
						CreatedAt: m.clock.Now().Unix(),
					})
				}
			}
		}
	} else {
		acpSID, nerr = drv.NewSession(ctx, sessParams)
		if nerr == nil {
			m.newCount.Add(1)
			startedFresh = true
		}
	}
	if nerr != nil {
		drv.Close()
		cerr := CleanupSteerQueueOnly(ctx, cfg.RuntimeDir, cfg.SteerDir, existingSID)
		return nil, "", "", false, errors.Join(nerr, cerr)
	}

	// Capture the driver's concrete pre-override effort immediately after session/new
	// or session/load succeeds so ms.baselineEffort holds the provider's default even
	// when cfg.Effort is empty, before Turn 1's EffortOverride is applied.
	var detectedBaseline string
	if ei, ok := drv.(EffortInspector); ok {
		detectedBaseline = strings.TrimSpace(ei.CurrentEffort(acpSID))
	}
	effectiveBaseline := baselineEffort
	if effectiveBaseline == "" && detectedBaseline != "" {
		effectiveBaseline = detectedBaseline
	}
	desiredEffort := firstNonEmpty(override, cfg.Effort, effectiveBaseline)
	if desiredEffort != "" && (override != "" || (desiredEffort != detectedBaseline && desiredEffort != strings.TrimSpace(cfg.Effort))) {
		var eerr error
		if sd, ok := drv.(*acpStdioDriver); ok {
			eerr = sd.syncSessionModelAndMode(ctx, acpSID, cfg.ModelID, cfg.Mode, desiredEffort)
		} else if eu, ok := drv.(EffortUpdater); ok {
			eerr = eu.SetEffort(ctx, acpSID, desiredEffort)
		}
		if eerr != nil {
			drv.Close()
			cerr := CleanupSteerQueueOnly(ctx, cfg.RuntimeDir, cfg.SteerDir, acpSID)
			return nil, "", "", false, errors.Join(eerr, cerr)
		}
	}

	m.mu.Lock()
	stillRegistered := m.sessions[cfg.SessionID] == ms
	if ctx.Err() != nil || m.shuttingDown || !stillRegistered {
		m.mu.Unlock()
		drv.Close()
		cerr := CleanupSteerQueueOnly(ctx, cfg.RuntimeDir, cfg.SteerDir, acpSID)
		if ctx.Err() != nil {
			return nil, "", "", false, errors.Join(ctx.Err(), cerr)
		}
		if !stillRegistered {
			return nil, "", "", false, errors.Join(fmt.Errorf("%w: %s", ErrSessionNotFound, cfg.SessionID), cerr)
		}
		return nil, "", "", false, errors.Join(ErrWorkerClosed, cerr)
	}
	ms.mu.Lock()
	ms.driver = drv
	ms.acpSessionID = acpSID
	ms.frozenPrefixSHA256 = prefixSHA
	if ms.baselineEffort == "" && detectedBaseline != "" {
		ms.baselineEffort = detectedBaseline
	}
	liveUnattended := ms.cfg.UnattendedMode
	ms.mu.Unlock()
	m.syncDriverRefsLocked(drv)
	m.mu.Unlock()
	if us, ok := drv.(UnattendedSetter); ok {
		us.SetUnattended(liveUnattended)
	}
	if !isHTTP && !isInProcessHTTP(drv, cfg) {
		m.evictLRUForLaneWithReserve(lane, cfg.SessionID, 0)
		if lane == SubprocessLaneMain {
			m.publishWorkersUpdated()
		}
	}

	if m.store != nil && !cfg.Ephemeral {
		m.mu.Lock()
		sameSession := m.sessions[cfg.SessionID] == ms
		m.mu.Unlock()
		var persistErr error
		if !sameSession {
			persistErr = fmt.Errorf("%w: %s", ErrSessionNotFound, cfg.SessionID)
		} else {
			res, err := m.store.Writer().ExecContext(ctx,
				`UPDATE sessions SET acp_session_ref = ?, frozen_prefix_sha256 = ?, updated_at = ? WHERE id = ?;`,
				acpSID, prefixSHA, m.clock.Now().Unix(), cfg.SessionID,
			)
			if err != nil {
				persistErr = fmt.Errorf("acp: persist session acp ref: %w", err)
			} else if rows, rerr := res.RowsAffected(); rerr != nil {
				persistErr = fmt.Errorf("acp: persist session acp ref rows affected: %w", rerr)
			} else if rows != 1 {
				m.mu.Lock()
				stillSame := m.sessions[cfg.SessionID] == ms
				m.mu.Unlock()
				if !stillSame || existingSID != "" {
					persistErr = fmt.Errorf("%w: %s", ErrSessionNotFound, cfg.SessionID)
				}
			}
		}
		if persistErr != nil {
			m.mu.Lock()
			ms.mu.Lock()
			detached := false
			if ms.driver == drv {
				ms.driver = nil
				ms.acpSessionID = ""
				ms.frozenPrefixSHA256 = ""
				detached = true
			}
			ms.mu.Unlock()
			refs, anyRunning := m.syncDriverRefsLocked(drv)
			shouldClose := detached && refs == 0 && !anyRunning
			m.mu.Unlock()
			if shouldClose {
				drv.Close()
			}
			if detached && !isHTTP && !isInProcessHTTP(drv, cfg) && lane == SubprocessLaneMain {
				m.publishWorkersUpdated()
			}
			cerr := CleanupSteerQueueOnly(ctx, cfg.RuntimeDir, cfg.SteerDir, acpSID)
			return nil, "", "", false, errors.Join(persistErr, cerr)
		}
	}
	return drv, acpSID, prefixSHA, startedFresh, nil
}
