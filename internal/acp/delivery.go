package acp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/oklog/ulid/v2"
)

// Steer delivers text via the active EngineDriver when the session is actively accepting
// mid-turn steers with a non-empty provider session ID and the driver accepts mid-turn
// steering; otherwise falls back to inserting mode='queue' into prompt_queue.
func (m *WorkerManager) Steer(ctx context.Context, sessionID, text string) (DeliveryResult, error) {
	if err := ctx.Err(); err != nil {
		return DeliveryResult{}, err
	}
	ms, err := m.getSession(sessionID)
	if err != nil {
		return DeliveryResult{}, err
	}

	ms.steerMu.Lock()
	if err := ctx.Err(); err != nil {
		ms.steerMu.Unlock()
		return DeliveryResult{}, err
	}
	// A steer that arrives after StopSession opened its stop window must never fall back
	// to a prompt_queue insert or an orphaned .queue file, because the driver is already
	// detached and the stop owns the teardown of the session's runtime artifacts.
	if ms.stopping {
		ms.steerMu.Unlock()
		return DeliveryResult{}, fmt.Errorf("%w: %s", ErrSessionStopping, sessionID)
	}
	accepting := ms.acceptingSteer
	turnSeq := ms.turnSeq
	var drv EngineDriver
	var acpSID string
	if accepting {
		ms.mu.Lock()
		acpSID = ms.acpSessionID
		drv = ms.driver
		if acpSID == "" && drv != nil {
			if sd, ok := drv.(*acpStdioDriver); ok && sd.worker != nil {
				acpSID = sd.worker.ACPSessionID()
			}
		}
		ms.mu.Unlock()
	}

	if accepting && drv != nil && acpSID != "" {
		delivered, serr := drv.Steer(ctx, acpSID, text)
		if serr != nil {
			ms.steerMu.Unlock()
			return DeliveryResult{}, serr
		}
		if delivered {
			_, isStdio := drv.(*acpStdioDriver)
			if !isStdio {
				if trimmed := strings.TrimSpace(text); trimmed != "" {
					ms.attemptSteers = append(ms.attemptSteers, trimmed)
				}
			}
			ms.steerMu.Unlock()
			if !isStdio {
				m.RecordMidTurnSteer(sessionID, text)
			}
			return DeliveryResult{Mode: "steer", TurnSeq: turnSeq}, nil
		}
	}
	// Queue fallback. steerMu stays held across the fallback decision and the insert so a
	// concurrent StopSession cannot set stopping=true and run CleanupSteerQueueOnly between
	// our acceptingSteer/driver snapshot and our own queue mutation.
	if err := ctx.Err(); err != nil {
		ms.steerMu.Unlock()
		return DeliveryResult{}, err
	}
	if ms.stopping {
		ms.steerMu.Unlock()
		return DeliveryResult{}, fmt.Errorf("%w: %s", ErrSessionStopping, sessionID)
	}

	qid := ulid.Make().String()
	ms.mu.Lock()
	ephemeral := ms.cfg.Ephemeral
	if ephemeral {
		if trimmed := strings.TrimSpace(text); trimmed != "" {
			ms.ephemeralSteerQueue = append(ms.ephemeralSteerQueue, trimmed)
		}
	}
	ms.mu.Unlock()
	if ephemeral {
		ms.steerMu.Unlock()
		return DeliveryResult{Mode: "queue", QueueID: qid}, nil
	}
	if m.store != nil {
		if ierr := m.store.InsertPromptQueueItem(ctx, db.PromptQueueRecord{
			ID:        qid,
			SessionID: sessionID,
			Mode:      "queue",
			Content:   text,
			CreatedAt: m.clock.Now().Unix(),
		}); ierr != nil {
			ms.steerMu.Unlock()
			return DeliveryResult{}, ierr
		}
	}
	ms.steerMu.Unlock()
	return DeliveryResult{Mode: "queue", QueueID: qid}, nil
}

// ephemeralSteerDriver is an optional EngineDriver capability that queues a steer marked
// NoContinueOnStop: an active worker still receives the injected SystemMessage, but a
// stopping worker is never forced to continue the finished turn. Drivers that do not
// implement it fall back to the plain Steer path.
type ephemeralSteerDriver interface {
	SteerEphemeral(ctx context.Context, providerSID, text string) (bool, error)
}

// SteerActiveTurn delivers text directly to the active turn's EngineDriver only when
// the session is currently accepting mid-turn steers and (if expectedTurnSeq > 0) its
// active turn sequence matches expectedTurnSeq. Unlike Steer, it never falls back to
// ephemeralSteerQueue or prompt_queue, so a stale turn's steer can never leak into a
// subsequent turn on the same warm session.
func (m *WorkerManager) SteerActiveTurn(ctx context.Context, sessionID string, expectedTurnSeq int, text string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	ms, err := m.getSession(sessionID)
	if err != nil {
		return false, err
	}

	ms.steerMu.Lock()
	if err := ctx.Err(); err != nil {
		ms.steerMu.Unlock()
		return false, err
	}
	accepting := ms.acceptingSteer && (expectedTurnSeq <= 0 || ms.turnSeq == expectedTurnSeq)
	if !accepting {
		ms.steerMu.Unlock()
		return false, nil
	}

	ms.mu.Lock()
	acpSID := ms.acpSessionID
	drv := ms.driver
	if acpSID == "" && drv != nil {
		if sd, ok := drv.(*acpStdioDriver); ok && sd.worker != nil {
			acpSID = sd.worker.ACPSessionID()
		}
	}
	ms.mu.Unlock()

	if drv == nil || acpSID == "" {
		ms.steerMu.Unlock()
		return false, nil
	}

	var delivered bool
	var serr error
	if ed, ok := drv.(ephemeralSteerDriver); ok {
		delivered, serr = ed.SteerEphemeral(ctx, acpSID, text)
	} else {
		delivered, serr = drv.Steer(ctx, acpSID, text)
	}
	if serr != nil {
		ms.steerMu.Unlock()
		return false, serr
	}
	if delivered {
		// This path delivers ephemeral soft-deadline wrap-up steers only. They must never
		// leak into the attempt's steer history (ms.attemptSteers is replayed by
		// preserveSteersForRetry and retry replay), so unlike Steer we deliberately skip
		// both ms.attemptSteers and RecordMidTurnSteer here.
		ms.steerMu.Unlock()
		return true, nil
	}
	ms.steerMu.Unlock()
	return false, nil
}

// RecordSteerDrained records mid-turn steer texts drained via IPC hooks into the active
// attempt's steer history so retryable turn failures preserve them across attempts.
func (m *WorkerManager) RecordSteerDrained(sessionID string, texts ...string) {
	if m == nil || strings.TrimSpace(sessionID) == "" || len(texts) == 0 {
		return
	}
	m.mu.Lock()
	ms, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok || ms == nil {
		return
	}
	ms.steerMu.Lock()
	for _, raw := range texts {
		if t := strings.TrimSpace(raw); t != "" {
			ms.attemptSteers = append(ms.attemptSteers, t)
		}
	}
	ms.steerMu.Unlock()
}

// QueuedPrompt represents one prompt item popped from prompt_queue with its attachment hashes.
type QueuedPrompt struct {
	Content          string
	AttachmentHashes []string
}

// DequeueNextPrompt atomically pops the earliest queued prompt content for sessionID from prompt_queue.
func (m *WorkerManager) DequeueNextPrompt(ctx context.Context, sessionID string) (string, bool, error) {
	item, ok, err := m.DequeueNextPromptItem(ctx, sessionID)
	if err != nil || !ok {
		return "", ok, err
	}
	return item.Content, true, nil
}

// DequeueNextPromptItem atomically pops the earliest queued prompt and its attachment hashes for sessionID.
func (m *WorkerManager) DequeueNextPromptItem(ctx context.Context, sessionID string) (QueuedPrompt, bool, error) {
	if m.store == nil {
		return QueuedPrompt{}, false, nil
	}
	tx, err := m.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return QueuedPrompt{}, false, fmt.Errorf("acp: begin dequeue tx: %w", err)
	}
	var id, content, hashesJSON string
	qerr := tx.QueryRowContext(ctx,
		`SELECT id, content, attachment_hashes FROM prompt_queue WHERE session_id = ? ORDER BY position ASC, created_at ASC LIMIT 1;`,
		sessionID,
	).Scan(&id, &content, &hashesJSON)
	if qerr != nil {
		rerr := tx.Rollback()
		if errors.Is(qerr, sql.ErrNoRows) {
			if rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				return QueuedPrompt{}, false, rerr
			}
			return QueuedPrompt{}, false, nil
		}
		if rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			return QueuedPrompt{}, false, errors.Join(fmt.Errorf("acp: query prompt_queue: %w", qerr), rerr)
		}
		return QueuedPrompt{}, false, fmt.Errorf("acp: query prompt_queue: %w", qerr)
	}
	if _, derr := tx.ExecContext(ctx, `DELETE FROM prompt_queue WHERE id = ?;`, id); derr != nil {
		rerr := tx.Rollback()
		return QueuedPrompt{}, false, errors.Join(fmt.Errorf("acp: delete dequeued prompt: %w", derr), rerr)
	}
	if cerr := tx.Commit(); cerr != nil {
		return QueuedPrompt{}, false, fmt.Errorf("acp: commit dequeue tx: %w", cerr)
	}
	var hashes []string
	if hashesJSON != "" && hashesJSON != "[]" {
		if jerr := json.Unmarshal([]byte(hashesJSON), &hashes); jerr != nil {
			hashes = nil
		}
	}
	return QueuedPrompt{Content: content, AttachmentHashes: hashes}, true, nil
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
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	ms, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	m.mu.Unlock()

	// Open the stop window before the driver is detached. Taking steerMu here (never
	// holding m.mu or ms.mu across it, and never holding it across the driver teardown or
	// the doneCh wait below) guarantees two things at once: an in-flight Steer that still
	// holds steerMu completes its insert before stopping flips, and every later Steer sees
	// stopping=true and aborts with ErrSessionStopping instead of inserting a rogue
	// prompt_queue row or writing an orphaned .queue file after ms.driver became nil.
	ms.steerMu.Lock()
	ms.stopping = true
	ms.acceptingSteer = false
	ms.steerMu.Unlock()

	m.mu.Lock()
	ms.mu.Lock()
	cancel := ms.turnCancel
	doneCh := ms.turnDone
	drv := ms.driver
	acpSID := ms.acpSessionID
	cfg := ms.cfg
	var toRelease []*subprocPermit
	m.clearReviewerPinLocked(ms)
	if p := m.clearTurnEndPinLocked(ms); p != nil {
		toRelease = append(toRelease, p)
	}
	if p := m.clearAdoptedPinLocked(ms); p != nil {
		toRelease = append(toRelease, p)
	}
	if ms.spawnedPermit != nil && (drv == nil || ms.spawnedPermitDrv == drv) {
		toRelease = append(toRelease, ms.spawnedPermit)
		ms.spawnedPermit = nil
		ms.spawnedPermitDrv = nil
		ms.spawnedAttached = false
	}
	ms.driver = nil
	ms.acpSessionID = ""
	ms.mu.Unlock()

	shouldClose := false
	if drv != nil {
		refs, anyRunning := m.syncDriverRefsLocked(drv)
		shouldClose = refs == 0 && !anyRunning
	}
	capVal := m.subprocessCapLocked()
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
		// The detached driver only affects the published warm-pool counters when it is a
		// main-lane non-HTTP driver; dedicated-lane and in-process HTTP drivers are excluded.
		if !isInProcessHTTP(drv, cfg) && normalizeSubprocessLane(cfg.SubprocessLane) == SubprocessLaneMain {
			m.publishWorkersUpdated()
		}
	}
	for _, p := range toRelease {
		p.releaseWithCap(capVal)
	}
	var waitErr error
	if doneCh != nil {
		select {
		case <-doneCh:
		default:
			select {
			case <-doneCh:
			case <-ctx.Done():
				waitErr = ctx.Err()
			}
		}
	}
	ms.steerMu.Lock()
	cleanupErr := CleanupSteerQueueOnly(ctx, cfg.RuntimeDir, cfg.SteerDir, acpSID)
	// The stop window closes only after the steer queue artifact cleanup has run, so a
	// Steer that resumes after the window reopens cannot race a late cleanup.
	ms.stopping = false
	ms.steerMu.Unlock()
	return errors.Join(cancelErr, waitErr, cleanupErr)
}

// DeleteSession stops any active turn/driver for sessionID and removes sessionID from
// WorkerManager's session map unless the session was concurrently re-registered or is
// still running.
func (m *WorkerManager) DeleteSession(ctx context.Context, sessionID string) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	ms, ok := m.sessions[sessionID]
	if !ok || ms == nil {
		m.mu.Unlock()
		return nil
	}
	ms.mu.Lock()
	gen := ms.regGen
	ms.mu.Unlock()
	m.mu.Unlock()

	stopErr := m.StopSession(ctx, sessionID)
	if errors.Is(stopErr, ErrSessionNotFound) {
		stopErr = nil
	}

	m.mu.Lock()
	if cur, exists := m.sessions[sessionID]; exists && cur == ms {
		cur.mu.Lock()
		canDelete := cur.regGen == gen && !cur.running && cur.driver == nil
		cur.mu.Unlock()
		if canDelete {
			delete(m.sessions, sessionID)
			m.ephemeralSessions.Delete(sessionID)
		}
	}
	m.mu.Unlock()
	return stopErr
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
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if markShutdown {
		m.shuttingDown = true
	}
	seen := make(map[EngineDriver]struct{})
	var drivers []EngineDriver
	var sessions []*managedSession
	var cancels []context.CancelFunc
	var dones []chan struct{}
	var detached []detachedSession
	detachedMainLaneNonHTTP := false
	for _, ms := range m.sessions {
		sessions = append(sessions, ms)
		ms.mu.Lock()
		m.clearReviewerPinLocked(ms)
		if ms.turnCancel != nil {
			cancels = append(cancels, ms.turnCancel)
		}
		if ms.turnDone != nil {
			dones = append(dones, ms.turnDone)
		}
		if ms.driver != nil || ms.acpSessionID != "" {
			if ms.driver != nil {
				if _, exists := seen[ms.driver]; !exists {
					seen[ms.driver] = struct{}{}
					drivers = append(drivers, ms.driver)
				}
				delete(m.driverRefs, ms.driver)
				// Only main-lane non-HTTP detachments change the published warm-pool counters.
				if !isInProcessHTTP(ms.driver, ms.cfg) && normalizeSubprocessLane(ms.cfg.SubprocessLane) == SubprocessLaneMain {
					detachedMainLaneNonHTTP = true
				}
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
	m.mu.Unlock()

	for _, ms := range sessions {
		ms.steerMu.Lock()
		ms.acceptingSteer = false
		ms.steerMu.Unlock()
	}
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
	m.mu.Lock()
	permitsToRelease := m.collectDetachedPermitsLocked()
	capVal := m.subprocessCapLocked()
	m.mu.Unlock()
	for _, p := range permitsToRelease {
		p.releaseWithCap(capVal)
	}
	if !markShutdown && len(drivers) > 0 && detachedMainLaneNonHTTP {
		m.publishWorkersUpdated()
	}
	for _, d := range dones {
		select {
		case <-d:
		default:
			select {
			case <-d:
			case <-ctx.Done():
			}
		}
		if ctx.Err() != nil {
			break
		}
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
		m.mu.Lock()
		if n := m.driverPins[pd] - 1; n <= 0 {
			delete(m.driverPins, pd)
		} else {
			m.driverPins[pd] = n
		}
		refs, anyRunning := m.syncDriverRefsLocked(pd)
		if refs == 0 && !anyRunning {
			closeDrv = true
		}
		m.mu.Unlock()
		if closeDrv {
			pd.Close()
			m.publishWorkersUpdated()
		}
	}()

	childCfg := pcfg
	childCfg.SessionID = childSessionID
	childCfg.Profile.EditStrategy.Mode = "read_only"
	childCfg.Profile.EditStrategy.MaxSingleEditLines = 0
	childCfg.PolicyContext.SessionID = childSessionID
	childCfg.PolicyContext.EditStrategyMode = "read_only"
	// Forked subtasks always run one level below their parent so they may use the
	// reserved child subprocess slots instead of competing with root-level turns.
	childCfg.SubprocessDepth = max(1, pcfg.SubprocessDepth+1)
	// A forked child runs on the shared main lane: inheriting a 1-slot dedicated lane
	// (auto_title / side_session) from the parent would deadlock the child behind its own
	// parent's slot. Copy Visibility so the parent's context is never mutated.
	childCfg.SubprocessLane = SubprocessLaneMain
	if childCfg.Visibility != nil {
		v := *childCfg.Visibility
		v.IsSideSession = false
		childCfg.Visibility = &v
	}
	childCfg = normalizeSessionConfig(childCfg)

	servers := m.buildCanonicalMCPServers(childCfg)
	forkedSID, ferr := pd.ForkSession(ctx, DriverSessionParams{
		SessionID:         childSessionID,
		ProviderSessionID: parentACPSID,
		ModelID:           childCfg.ModelID,
		Mode:              childCfg.Mode,
		Effort:            childCfg.Effort,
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
			refs, anyRunning := m.syncDriverRefsLocked(prevDrv)
			if refs == 0 && !anyRunning {
				closePrev = true
			}
		}
	}
	childMS := m.registerSessionLocked(childCfg)
	childMS.mu.Lock()
	childMS.driver = pd
	childMS.acpSessionID = forkedSID
	childMS.frozenPrefixSHA256 = parentFrozen
	childMS.mu.Unlock()
	m.syncDriverRefsLocked(pd)
	m.mu.Unlock()
	if closePrev && prevDrv != nil {
		prevDrv.Close()
		m.publishWorkersUpdated()
	}

	if m.store != nil && !childCfg.Ephemeral {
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
			m.syncDriverRefsLocked(pd)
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
// enforcing read_only edit strategy. When cfg.Fallbacks is populated, it tries the primary
// candidate and up to 2 fallback candidates in order on quota-block or spawn errors (never
// on caller context cancellation), keeping any untried fallbacks attached for RunTurn.
func (m *WorkerManager) SpawnReviewerSession(ctx context.Context, cfg SessionConfig) (acpSID string, err error) {
	cfg.Profile.EditStrategy.Mode = "read_only"
	cfg.Profile.EditStrategy.MaxSingleEditLines = 0
	cfg.PolicyContext.EditStrategyMode = "read_only"
	cfg.PolicyContext.SessionID = cfg.SessionID
	// Clean-context reviewer/adjudicator/swarm subprocesses default to depth 1 so that
	// interactive root turns remain depth 0 while nested workers are depth-limited.
	if cfg.SubprocessDepth <= 0 {
		cfg.SubprocessDepth = 1
	}
	// Reviewers never run in a 1-slot dedicated lane: a reviewer spawned from an
	// auto_title or side_session parent would otherwise deadlock on its own parent's slot.
	cfg.SubprocessLane = SubprocessLaneMain
	cfg = normalizeSessionConfig(cfg)

	fallbacks := append([]FallbackCandidate(nil), cfg.Fallbacks...)
	total := 1 + len(fallbacks)
	var lastErr error
	for idx := 0; idx < total; idx++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if idx > 0 {
			// Before retrying on a fallback candidate, detach/stop any leftover driver from the
			// failed primary/prior attempt and clear the stale ACP session id and frozen prefix
			// so the fallback candidate starts from a completely clean state.
			if prevMS, perr := m.getSession(cfg.SessionID); perr == nil && prevMS != nil {
				prevMS.mu.Lock()
				staleDrv := prevMS.driver
				staleSID := prevMS.acpSessionID
				prevMS.mu.Unlock()
				if staleDrv != nil {
					if derr := m.detachOrCancelDriver(prevMS, staleDrv, staleSID); derr != nil {
						log.Printf("acp: detach failed reviewer driver for %s: %v", cfg.SessionID, derr)
					}
				}
				prevMS.mu.Lock()
				prevMS.acpSessionID = ""
				prevMS.frozenPrefixSHA256 = ""
				prevMS.mu.Unlock()
			}
		}
		var candCfg SessionConfig
		if idx == 0 {
			candCfg = cfg
		} else {
			var remaining []FallbackCandidate
			if idx < len(fallbacks) {
				remaining = fallbacks[idx:]
			}
			candCfg = applyFallbackCandidate(cfg, fallbacks[idx-1], remaining)
		}
		candCfg.SubprocessLane = SubprocessLaneMain
		candCfg.Profile.EditStrategy.Mode = "read_only"
		candCfg.Profile.EditStrategy.MaxSingleEditLines = 0
		candCfg.PolicyContext.EditStrategyMode = "read_only"
		candCfg.PolicyContext.SessionID = candCfg.SessionID
		if candCfg.SubprocessDepth <= 0 {
			candCfg.SubprocessDepth = 1
		}

		hasNext := idx+1 < total
		if hasNext && m.quota != nil {
			st, qerr := m.quota.CheckBeforeTurn(ctx, candCfg.EngineID, candCfg.ModelID)
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if qerr != nil || !st.Allowed {
				if qerr != nil {
					lastErr = qerr
				} else {
					lastErr = fmt.Errorf("%w: %s", quota.ErrQuotaExhausted, strings.TrimSpace(st.Reason))
				}
				continue
			}
		}

		if rerr := m.RegisterSession(candCfg); rerr != nil {
			lastErr = rerr
			if !hasNext || ctx.Err() != nil {
				return "", rerr
			}
			continue
		}
		ms, gerr := m.getSession(candCfg.SessionID)
		if gerr != nil {
			return "", gerr
		}
		drv, sid, _, _, derr := m.ensureDriver(ctx, ms, true)
		if derr != nil {
			lastErr = derr
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if hasNext {
				continue
			}
			return "", derr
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
		return sid, nil
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", errors.New("acp: no reviewer candidate available")
}
