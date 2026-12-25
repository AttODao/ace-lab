package acp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"

	"github.com/AttODao/ace-lab/internal/db"
	"github.com/oklog/ulid/v2"
)

// Steer delivers text via the active EngineDriver when the session is actively running with
// a non-empty provider session ID and the driver accepts mid-turn steering; otherwise falls
// back to inserting mode='queue' into prompt_queue.
func (m *WorkerManager) Steer(ctx context.Context, sessionID, text string) (DeliveryResult, error) {
	ms, err := m.getSession(sessionID)
	if err != nil {
		return DeliveryResult{}, err
	}
	ms.mu.Lock()
	running := ms.running
	acpSID := ms.acpSessionID
	drv := ms.driver
	if acpSID == "" && drv != nil {
		if sd, ok := drv.(*acpStdioDriver); ok && sd.worker != nil {
			acpSID = sd.worker.ACPSessionID()
		}
	}
	ms.mu.Unlock()

	if running && acpSID != "" && drv != nil {
		delivered, serr := drv.Steer(ctx, acpSID, text)
		if serr != nil {
			return DeliveryResult{}, serr
		}
		if delivered {
			return DeliveryResult{Mode: "steer"}, nil
		}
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

// StopSession cancels the active turn for sessionID, detaches its driver (sending
// CancelSession if shared with another session, or closing the driver when the last owner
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
	drv := ms.driver
	acpSID := ms.acpSessionID
	cfg := ms.cfg
	m.clearReviewerPinLocked(ms)
	ms.driver = nil
	ms.acpSessionID = ""
	ms.mu.Unlock()

	shouldClose := false
	var deferred []detachedSession
	if drv != nil {
		refs, anyRunning := m.driverRefsLocked(drv)
		shouldClose = refs == 0 && !anyRunning
		if shouldClose {
			deferred = m.takeDeferredCleanupLocked(drv)
		} else {
			m.deferCleanupLocked(drv, detachedSession{
				runtimeDir: cfg.RuntimeDir,
				steerDir:   cfg.SteerDir,
				sessionID:  cfg.SessionID,
			})
		}
	}
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	var cancelErr error
	if drv != nil {
		if shouldClose {
			drv.Close()
		} else if serr := drv.CancelSession(acpSID); serr != nil && !errors.Is(serr, ErrWorkerClosed) {
			cancelErr = serr
		}
	}
	if doneCh != nil {
		<-doneCh
	}
	var cleanupErr error
	if drv == nil || shouldClose {
		cleanupErr = CleanupSessionRuntimeDir(ctx, cfg.RuntimeDir, cfg.SteerDir, cfg.SessionID, acpSID)
		for _, d := range deferred {
			cleanupErr = errors.Join(cleanupErr, CleanupSessionRuntimeDir(ctx, d.runtimeDir, d.steerDir, d.sessionID, d.acpSessionID))
		}
	} else {
		cleanupErr = CleanupSteerQueueOnly(ctx, cfg.RuntimeDir, cfg.SteerDir, acpSID)
	}
	return errors.Join(cancelErr, cleanupErr)
}

// StopAll closes all unique warm drivers in parallel and removes runtime dirs
// without marking the WorkerManager as permanently shutting down.
func (m *WorkerManager) StopAll(ctx context.Context) {
	m.stopAll(ctx, false)
}

// Shutdown closes all unique warm drivers in parallel and removes runtime dirs.
func (m *WorkerManager) Shutdown(ctx context.Context) {
	m.stopAll(ctx, true)
}

func (m *WorkerManager) stopAll(ctx context.Context, markShutdown bool) {
	m.mu.Lock()
	if markShutdown {
		m.shuttingDown = true
	}
	seen := make(map[EngineDriver]struct{})
	var drivers []EngineDriver
	var cancels []context.CancelFunc
	var dones []chan struct{}
	var detached []detachedSession
	for _, ms := range m.sessions {
		ms.mu.Lock()
		m.clearReviewerPinLocked(ms)
		if ms.turnCancel != nil {
			cancels = append(cancels, ms.turnCancel)
		}
		if ms.turnDone != nil {
			dones = append(dones, ms.turnDone)
		}
		if ms.driver != nil {
			if _, exists := seen[ms.driver]; !exists {
				seen[ms.driver] = struct{}{}
				drivers = append(drivers, ms.driver)
			}
			detached = append(detached, detachedSession{
				runtimeDir:   ms.cfg.RuntimeDir,
				steerDir:     ms.cfg.SteerDir,
				sessionID:    ms.cfg.SessionID,
				acpSessionID: ms.acpSessionID,
			})
			ms.driver = nil
			ms.acpSessionID = ""
		}
		ms.mu.Unlock()
	}
	for drv, list := range m.deferredCleanup {
		detached = append(detached, list...)
		delete(m.deferredCleanup, drv)
	}
	m.mu.Unlock()

	for _, c := range cancels {
		c()
	}
	var wg sync.WaitGroup
	for _, d := range drivers {
		wg.Add(1)
		go func(drv EngineDriver) {
			defer wg.Done()
			drv.Close()
		}(d)
	}
	wg.Wait()
	for _, d := range dones {
		<-d
	}
	m.cleanupDetached(ctx, detached)
}

// SpawnReadOnlySubtask forks a warm parent session via session/fork when supported and allowed
// by ContextPolicy.SubtaskPrefixSharing (sharing and refcounting the warm parent EngineDriver),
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
	pd := parent.driver
	parent.mu.Unlock()

	if !pcfg.EngineSpec.SupportsSessionFork || !pcfg.Profile.ContextPolicy.SubtaskPrefixSharing || pd == nil || parentACPSID == "" {
		m.mu.Unlock()
		return "", ErrForkUnsupported
	}
	// Pin pd so concurrent LRU eviction / idle reaping cannot close it mid-fork.
	m.driverPins[pd]++
	m.mu.Unlock()

	defer func() {
		var closeDrv bool
		var deferred []detachedSession
		m.mu.Lock()
		if n := m.driverPins[pd] - 1; n <= 0 {
			delete(m.driverPins, pd)
		} else {
			m.driverPins[pd] = n
		}
		refs, anyRunning := m.driverRefsLocked(pd)
		if refs == 0 && !anyRunning {
			closeDrv = true
			deferred = m.takeDeferredCleanupLocked(pd)
		}
		m.mu.Unlock()
		if closeDrv {
			pd.Close()
			m.cleanupDetached(context.Background(), deferred)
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
	forkedSID, ferr := pd.ForkSession(ctx, DriverSessionParams{
		SessionID:         childSessionID,
		ProviderSessionID: parentACPSID,
		ModelID:           childCfg.ModelID,
		WorktreePath:      childCfg.WorktreePath,
		MCPServers:        servers,
		Profile:           childCfg.Profile,
	})
	if ferr != nil {
		return "", ferr
	}
	m.forkCount.Add(1)

	m.mu.Lock()
	parent.mu.Lock()
	parentStillBound := parent.driver == pd
	parent.mu.Unlock()
	if m.shuttingDown || ctx.Err() != nil || !parentStillBound {
		m.mu.Unlock()
		if serr := pd.CancelSession(forkedSID); serr != nil && !errors.Is(serr, ErrWorkerClosed) {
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
	var prevDrv EngineDriver
	var closePrev bool
	var prevDeferred []detachedSession
	if existingChild, exists := m.sessions[childSessionID]; exists {
		existingChild.mu.Lock()
		if existingChild.running {
			existingChild.mu.Unlock()
			m.mu.Unlock()
			if serr := pd.CancelSession(forkedSID); serr != nil && !errors.Is(serr, ErrWorkerClosed) {
				return "", errors.Join(ErrAlreadyRunning, serr)
			}
			return "", ErrAlreadyRunning
		}
		m.clearReviewerPinLocked(existingChild)
		prevDrv = existingChild.driver
		existingChild.driver = nil
		existingChild.acpSessionID = ""
		existingChild.mu.Unlock()
		if prevDrv != nil && prevDrv != pd {
			refs, anyRunning := m.driverRefsLocked(prevDrv)
			if refs == 0 && !anyRunning {
				closePrev = true
				prevDeferred = m.takeDeferredCleanupLocked(prevDrv)
			}
		}
	}
	childMS := m.registerSessionLocked(childCfg)
	childMS.mu.Lock()
	childMS.driver = pd
	childMS.acpSessionID = forkedSID
	childMS.frozenPrefixSHA256 = parentFrozen
	childMS.mu.Unlock()
	m.mu.Unlock()
	if closePrev && prevDrv != nil {
		prevDrv.Close()
		m.cleanupDetached(context.Background(), prevDeferred)
	}

	if m.store != nil {
		if _, uerr := m.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET acp_session_ref = ?, frozen_prefix_sha256 = ?, updated_at = ? WHERE id = ?;`,
			forkedSID, parentFrozen, m.clock.Now().Unix(), childSessionID,
		); uerr != nil {
			m.mu.Lock()
			childMS.mu.Lock()
			if childMS.driver == pd {
				childMS.driver = nil
				childMS.acpSessionID = ""
				childMS.frozenPrefixSHA256 = ""
			}
			childMS.mu.Unlock()
			m.mu.Unlock()
			if serr := pd.CancelSession(forkedSID); serr != nil && !errors.Is(serr, ErrWorkerClosed) {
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
	drv, acpSID, _, err := m.ensureDriver(ctx, ms, true)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	ms.mu.Lock()
	if ms.driver == drv && !ms.running && ms.reviewerPinDrv != drv {
		m.clearReviewerPinLocked(ms)
		m.driverPins[drv]++
		ms.reviewerPinDrv = drv
	}
	ms.mu.Unlock()
	m.mu.Unlock()
	return acpSID, nil
}
