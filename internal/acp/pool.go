package acp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/notify"
)

// ActiveWarmWorkers returns the number of unique currently live warm engine drivers.
func (m *WorkerManager) ActiveWarmWorkers() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := make(map[EngineDriver]struct{}, len(m.sessions))
	for _, ms := range m.sessions {
		ms.mu.Lock()
		if ms.driver != nil {
			seen[ms.driver] = struct{}{}
		}
		ms.mu.Unlock()
	}
	return len(seen)
}

// driverRefsLocked counts managed sessions referencing d plus active fork pins. Caller must hold m.mu.
func (m *WorkerManager) driverRefsLocked(d EngineDriver) (refs int, anyRunning bool) {
	refs = m.driverPins[d]
	for _, ms := range m.sessions {
		ms.mu.Lock()
		if ms.driver == d {
			refs++
			if ms.running {
				anyRunning = true
			}
		}
		ms.mu.Unlock()
	}
	return refs, anyRunning
}

// collectDriverSlotsLocked groups live drivers with their attached sessions. Caller must hold m.mu.
func (m *WorkerManager) collectDriverSlotsLocked(excludeID string) map[EngineDriver]*workerSlot {
	slots := make(map[EngineDriver]*workerSlot)
	for id, ms := range m.sessions {
		ms.mu.Lock()
		d := ms.driver
		running := ms.running
		ms.mu.Unlock()
		if d == nil {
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

func (m *WorkerManager) deferCleanupLocked(drv EngineDriver, d detachedSession) {
	if m.deferredCleanup == nil {
		m.deferredCleanup = make(map[EngineDriver][]detachedSession)
	}
	m.deferredCleanup[drv] = append(m.deferredCleanup[drv], d)
}

func (m *WorkerManager) takeDeferredCleanupLocked(drv EngineDriver) []detachedSession {
	if m.deferredCleanup == nil {
		return nil
	}
	out := m.deferredCleanup[drv]
	delete(m.deferredCleanup, drv)
	return out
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

// TouchSession updates the LRU timestamp for sessionID's warm driver.
func (m *WorkerManager) TouchSession(sessionID string) {
	m.mu.Lock()
	ms := m.sessions[sessionID]
	m.mu.Unlock()
	if ms == nil {
		return
	}
	ms.mu.Lock()
	if ms.driver != nil {
		ms.driver.Touch()
	}
	ms.mu.Unlock()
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
	servers := make([]MCPServerSpec, 0, 1+len(cfg.ExtraMCPServers))
	servers = append(servers, BuildBuiltinMCPServer(cfg.ACECommand, cfg.SessionID, cfg.IPCSock, cfg.IPCToken, cfg.SteerDir))
	servers = append(servers, cfg.ExtraMCPServers...)
	return CanonicalizeMCPServers(servers)
}

func (m *WorkerManager) toolNamesForProfile(prof config.ModelBehaviorProfile) []string {
	defs := m.toolLister(prof)
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.Name
	}
	return names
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
	m.evictLRUWithLimit(excludeID, m.maxWarm-1)
}

func (m *WorkerManager) evictLRUWithLimit(excludeID string, maxAllowed int) {
	if maxAllowed < 0 {
		maxAllowed = 0
	}
	var toClose []EngineDriver
	var detached []detachedSession
	m.mu.Lock()
	slots := m.collectDriverSlotsLocked(excludeID)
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
			if ms.driver == oldest.d && !ms.running {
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
		detached = append(detached, m.takeDeferredCleanupLocked(oldest.d)...)
		toClose = append(toClose, oldest.d)
	}
	m.mu.Unlock()

	for _, d := range toClose {
		d.Close()
	}
	m.cleanupDetached(context.Background(), detached)
}

// ReapIdle closes all idle unpinned warm drivers whose LastUsed age is >= idleTTL according to m.clock.
func (m *WorkerManager) ReapIdle() int {
	now := m.clock.Now()
	var toClose []EngineDriver
	var detached []detachedSession
	m.mu.Lock()
	slots := m.collectDriverSlotsLocked("")
	for _, slot := range slots {
		if slot.anyRunning || slot.pinned || now.Sub(slot.lastUsed) < m.idleTTL {
			continue
		}
		for _, ms := range slot.sessions {
			ms.mu.Lock()
			if ms.driver == slot.d && !ms.running {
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
		detached = append(detached, m.takeDeferredCleanupLocked(slot.d)...)
		toClose = append(toClose, slot.d)
	}
	m.mu.Unlock()

	for _, d := range toClose {
		d.Close()
	}
	m.cleanupDetached(context.Background(), detached)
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

func (m *WorkerManager) ensureDriver(ctx context.Context, ms *managedSession, forceNew bool) (EngineDriver, string, string, error) {
	ms.mu.Lock()
	cfg := ms.cfg
	existing := ms.driver
	existingSID := ms.acpSessionID
	existingHash := ms.frozenPrefixSHA256
	ms.mu.Unlock()

	if existing != nil && !forceNew {
		existing.Touch()
		return existing, existingSID, existingHash, nil
	}
	if existing != nil && forceNew {
		shouldClose := false
		var deferred []detachedSession
		m.mu.Lock()
		ms.mu.Lock()
		m.clearReviewerPinLocked(ms)
		if ms.driver == existing {
			ms.driver = nil
			ms.acpSessionID = ""
		}
		ms.mu.Unlock()
		refs, anyRunning := m.driverRefsLocked(existing)
		shouldClose = refs == 0 && !anyRunning
		if shouldClose {
			deferred = m.takeDeferredCleanupLocked(existing)
		} else {
			m.deferCleanupLocked(existing, detachedSession{
				runtimeDir: cfg.RuntimeDir,
				steerDir:   cfg.SteerDir,
				sessionID:  cfg.SessionID,
			})
		}
		m.mu.Unlock()

		if shouldClose {
			existing.Close()
			if cerr := CleanupSessionRuntimeDir(ctx, cfg.RuntimeDir, cfg.SteerDir, cfg.SessionID, existingSID); cerr != nil {
				return nil, "", "", cerr
			}
			for _, d := range deferred {
				if cerr := CleanupSessionRuntimeDir(ctx, d.runtimeDir, d.steerDir, d.sessionID, d.acpSessionID); cerr != nil {
					return nil, "", "", cerr
				}
			}
		} else {
			if serr := existing.CancelSession(existingSID); serr != nil && !errors.Is(serr, ErrWorkerClosed) {
				if m.bus != nil {
					m.bus.Publish(notify.Event{
						SessionID: cfg.SessionID,
						Kind:      "warning",
						Summary:   serr.Error(),
						CreatedAt: m.clock.Now().Unix(),
					})
				}
			}
			if cerr := CleanupSteerQueueOnly(ctx, cfg.RuntimeDir, cfg.SteerDir, existingSID); cerr != nil {
				return nil, "", "", cerr
			}
		}
	}

	m.evictLRUIfNeeded(cfg.SessionID)

	servers := m.buildCanonicalMCPServers(cfg)
	toolNames := m.toolNamesForProfile(cfg.Profile)
	prefixSHA, err := ComputeFrozenPrefixSHA256(cfg.StaticPrefix, servers, toolNames)
	if err != nil {
		return nil, "", "", err
	}

	factory, ferr := m.driverFactoryFor(cfg.EngineSpec.Kind)
	if ferr != nil {
		return nil, "", "", ferr
	}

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
	driverCfg := cfg
	driverCfg.Callbacks = cb

	drv, derr := factory(ctx, driverCfg, DriverLimits{
		Clock:           m.clock,
		CancelGrace:     m.cancelGrace,
		SIGTERMGrace:    m.sigtermGrace,
		ActivityTimeout: m.activityTimeout,
	})
	if derr != nil {
		return nil, "", "", derr
	}

	sessParams := DriverSessionParams{
		SessionID:         cfg.SessionID,
		ProviderSessionID: existingSID,
		ModelID:           cfg.ModelID,
		WorktreePath:      cfg.WorktreePath,
		StaticPrefix:      cfg.StaticPrefix,
		MCPServers:        servers,
		Profile:           cfg.Profile,
		Callbacks:         cb,
	}

	var acpSID string
	var nerr error
	if !forceNew && existingSID != "" && cfg.EngineSpec.SupportsSessionLoad {
		acpSID, nerr = drv.LoadSession(ctx, sessParams)
	} else {
		acpSID, nerr = drv.NewSession(ctx, sessParams)
		if nerr == nil {
			m.newCount.Add(1)
		}
	}
	if nerr != nil {
		drv.Close()
		cerr := CleanupSessionRuntimeDir(ctx, cfg.RuntimeDir, cfg.SteerDir, cfg.SessionID, existingSID)
		return nil, "", "", errors.Join(nerr, cerr)
	}

	m.mu.Lock()
	if ctx.Err() != nil || m.shuttingDown {
		m.mu.Unlock()
		drv.Close()
		cerr := CleanupSessionRuntimeDir(ctx, cfg.RuntimeDir, cfg.SteerDir, cfg.SessionID, acpSID)
		if ctx.Err() != nil {
			return nil, "", "", errors.Join(ctx.Err(), cerr)
		}
		return nil, "", "", errors.Join(ErrWorkerClosed, cerr)
	}
	ms.mu.Lock()
	ms.driver = drv
	ms.acpSessionID = acpSID
	ms.frozenPrefixSHA256 = prefixSHA
	ms.mu.Unlock()
	m.mu.Unlock()
	m.evictLRUWithLimit(cfg.SessionID, m.maxWarm)

	if m.store != nil {
		if _, err := m.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET acp_session_ref = ?, frozen_prefix_sha256 = ?, updated_at = ? WHERE id = ?;`,
			acpSID, prefixSHA, m.clock.Now().Unix(), cfg.SessionID,
		); err != nil {
			m.mu.Lock()
			ms.mu.Lock()
			if ms.driver == drv {
				ms.driver = nil
				ms.acpSessionID = ""
				ms.frozenPrefixSHA256 = ""
			}
			ms.mu.Unlock()
			refs, anyRunning := m.driverRefsLocked(drv)
			shouldClose := refs == 0 && !anyRunning
			var deferred []detachedSession
			if shouldClose {
				deferred = m.takeDeferredCleanupLocked(drv)
			} else {
				m.deferCleanupLocked(drv, detachedSession{
					runtimeDir: cfg.RuntimeDir,
					steerDir:   cfg.SteerDir,
					sessionID:  cfg.SessionID,
				})
			}
			m.mu.Unlock()
			var cerr error
			if shouldClose {
				drv.Close()
				cerr = CleanupSessionRuntimeDir(ctx, cfg.RuntimeDir, cfg.SteerDir, cfg.SessionID, acpSID)
				for _, d := range deferred {
					cerr = errors.Join(cerr, CleanupSessionRuntimeDir(ctx, d.runtimeDir, d.steerDir, d.sessionID, d.acpSessionID))
				}
			} else {
				cerr = CleanupSteerQueueOnly(ctx, cfg.RuntimeDir, cfg.SteerDir, acpSID)
			}
			return nil, "", "", errors.Join(fmt.Errorf("acp: persist session acp ref: %w", err), cerr)
		}
	}
	return drv, acpSID, prefixSHA, nil
}
