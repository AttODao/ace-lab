package flow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/procutil"
)

// NodeExecContext supplies runtime callbacks and metadata to a NodeExecutor.
type NodeExecContext struct {
	RunID                string
	Spec                 NodeSpec
	ResolveExecWorktree  func(ctx context.Context) string
	AllocateNodeWorktree func(ctx context.Context, repoPath, projectID string) (string, error)
	RecordWorktree       func(ctx context.Context, wtPath string) error
}

// NodeOutcome captures the normalized execution outcome returned by a NodeExecutor.
type NodeOutcome struct {
	Status          string // "done" | "superseded_done" | "failed" | "infra_error" | "canceled"
	ErrSummary      string
	ExitCode        *int
	OutputExcerpt   string
	AddStrike       bool
	Err             error
	AlreadyRecorded bool
}

// NodeExecutor implements execution, mid-turn steering, and stopping for a single node kind.
type NodeExecutor interface {
	Kind() string
	Execute(ctx context.Context, nctx NodeExecContext) NodeOutcome
	Steer(ctx context.Context, runID string, nv NodeView, text string) (acp.DeliveryResult, error)
	Stop(ctx context.Context, runID string, nv NodeView) error
}

type nodeDone struct {
	id     string
	status string
	err    error
}

type pendingAddBatch struct {
	nodes []NodeSpec
	edges []EdgeSpec
	waves map[string]int
}

type nodeStateTransition struct {
	nodeID string
	status string
}

type activeRun struct {
	cancel           context.CancelFunc
	canceled         atomic.Bool
	done             chan struct{}
	wakeCh           chan struct{}
	mu               sync.Mutex
	nodes            map[string]NodeSpec
	nodeCancels      map[string]context.CancelFunc
	nodeDone         map[string]chan struct{}
	stopped          map[string]bool
	skipped          map[string]bool
	nodeWT           map[string]string
	edges            []EdgeSpec
	doneQueue        []nodeDone
	pendingAdds      []pendingAddBatch
	stateTransitions []nodeStateTransition
	finalizing       bool
}

func (ar *activeRun) signalWake() {
	if ar == nil || ar.wakeCh == nil {
		return
	}
	select {
	case ar.wakeCh <- struct{}{}:
	default:
	}
}

type runTerminalHookState struct {
	mu            sync.Mutex
	onRunTerminal func(ctx context.Context, rv RunView)
	firedRuns     map[string]bool
}

var (
	runTerminalHooksMu sync.Mutex
	runTerminalHooks   = make(map[weak.Pointer[FlowEngine]]*runTerminalHookState)
)

func cleanupRunTerminalHook(wp weak.Pointer[FlowEngine]) {
	runTerminalHooksMu.Lock()
	delete(runTerminalHooks, wp)
	runTerminalHooksMu.Unlock()
}

func (e *FlowEngine) runTerminalState(create bool) *runTerminalHookState {
	if e == nil {
		return nil
	}
	wp := weak.Make(e)
	runTerminalHooksMu.Lock()
	st, ok := runTerminalHooks[wp]
	if !ok && create {
		st = &runTerminalHookState{
			firedRuns: make(map[string]bool),
		}
		runTerminalHooks[wp] = st
		runtime.AddCleanup(e, cleanupRunTerminalHook, wp)
	}
	runTerminalHooksMu.Unlock()
	runtime.KeepAlive(e)
	return st
}

// WithOnRunTerminal attaches an optional callback invoked at most once per flow_run
// when the run transitions to a terminal state ("completed" or "failed") and has at
// least one executed node (status in 'done', 'failed', 'infra_error').
func WithOnRunTerminal(fn func(ctx context.Context, rv RunView)) EngineOption {
	return func(e *FlowEngine) {
		e.SetOnRunTerminal(fn)
	}
}

// SetOnRunTerminal sets or clears the optional callback invoked at most once per
// flow_run when the run transitions to a terminal state ("completed" or "failed")
// with at least one executed node.
func (e *FlowEngine) SetOnRunTerminal(fn func(ctx context.Context, rv RunView)) {
	if e == nil {
		return
	}
	st := e.runTerminalState(fn != nil)
	if st == nil {
		return
	}
	st.mu.Lock()
	st.onRunTerminal = fn
	st.mu.Unlock()
	runtime.KeepAlive(e)
}

func isTerminalEpochRunStatus(status string) bool {
	return status == "completed" || status == "failed"
}

func isPriorTerminalRunStatus(status string) bool {
	return status == "completed" || status == "failed" || status == "cancelled"
}

func (e *FlowEngine) maybeNotifyRunTerminal(ctx context.Context, priorStatus string, rv RunView) error {
	if e == nil || e.store == nil {
		return nil
	}
	if isPriorTerminalRunStatus(priorStatus) || !isTerminalEpochRunStatus(rv.Status) {
		return nil
	}
	st := e.runTerminalState(false)
	if st == nil {
		return nil
	}
	st.mu.Lock()
	fn := st.onRunTerminal
	alreadyFired := st.firedRuns[rv.ID]
	st.mu.Unlock()
	if fn == nil || alreadyFired {
		runtime.KeepAlive(e)
		return nil
	}

	cbCtx := context.Background()
	if ctx != nil {
		cbCtx = context.WithoutCancel(ctx)
	}
	executed, err := e.store.CountExecutedFlowNodes(cbCtx, rv.ID)
	if err != nil {
		runtime.KeepAlive(e)
		return fmt.Errorf("flow: count executed nodes for terminal run %s: %w", rv.ID, err)
	}
	if executed < 1 {
		runtime.KeepAlive(e)
		return nil
	}

	st.mu.Lock()
	if st.firedRuns[rv.ID] || st.onRunTerminal == nil {
		st.mu.Unlock()
		runtime.KeepAlive(e)
		return nil
	}
	st.firedRuns[rv.ID] = true
	fn = st.onRunTerminal
	st.mu.Unlock()
	runtime.KeepAlive(e)

	cbRV := rv
	cbRV.Nodes = slices.Clone(rv.Nodes)
	cbRV.Edges = slices.Clone(rv.Edges)
	fn(cbCtx, cbRV)
	return nil
}

// ExecuteRun schedules all DAG nodes respecting dependency edges, running independent nodes
// in the same wave concurrently and keeping ACP worker occupancy at 0 during exec nodes.
func (e *FlowEngine) ExecuteRun(ctx context.Context, runID string) (RunView, error) {
	return e.executeRunInternal(ctx, runID, false)
}

// ResumeRun restarts execution of any remaining queued nodes in a non-active run whose
// upstream dependencies are satisfied (done/skipped), hydrating node worktrees from SQLite.
func (e *FlowEngine) ResumeRun(ctx context.Context, runID string) error {
	_, err := e.executeRunInternal(ctx, runID, true)
	return err
}

func (e *FlowEngine) executeRunInternal(ctx context.Context, runID string, queuedOnly bool) (RunView, error) {
	runCtx, runCancel := context.WithCancel(ctx)
	ar := &activeRun{
		cancel:      runCancel,
		done:        make(chan struct{}),
		wakeCh:      make(chan struct{}, 1),
		nodes:       make(map[string]NodeSpec),
		nodeCancels: make(map[string]context.CancelFunc),
		nodeDone:    make(map[string]chan struct{}),
		stopped:     make(map[string]bool),
		skipped:     make(map[string]bool),
		nodeWT:      make(map[string]string),
	}

	e.mu.Lock()
	if _, running := e.activeRuns[runID]; running {
		e.mu.Unlock()
		runCancel()
		return RunView{}, fmt.Errorf("%w: %s", ErrFlowRunAlreadyRunning, runID)
	}
	e.activeRuns[runID] = ar
	e.mu.Unlock()
	defer func() {
		runCancel()
		ar.mu.Lock()
		ar.finalizing = true
		ar.mu.Unlock()
		e.mu.Lock()
		delete(e.activeRuns, runID)
		e.mu.Unlock()
		close(ar.done)
	}()

	rv, err := e.GetRun(ctx, runID)
	if err != nil {
		return RunView{}, err
	}
	priorStatus := rv.Status

	for _, nv := range rv.Nodes {
		e.mu.Lock()
		spec, ok := e.nodeMeta[nodeMetaKey(runID, nv.ID)]
		e.mu.Unlock()
		if !ok {
			spec = nodeSpecFromView(nv)
		} else {
			spec = cloneNodeSpec(spec)
			if spec.Backend == "" && nv.Backend != "" {
				spec.Backend = nv.Backend
			}
			if spec.ResourceLock == "" && nv.ResourceLock != "" {
				spec.ResourceLock = nv.ResourceLock
			}
			if len(spec.Argv) == 0 && len(nv.Argv) > 0 {
				spec.Argv = slices.Clone(nv.Argv)
			}
			if len(spec.Env) == 0 && len(nv.Env) > 0 {
				spec.Env = maps.Clone(nv.Env)
			}
		}
		ar.mu.Lock()
		ar.nodes[nv.ID] = spec
		if nv.WorktreePath != "" {
			ar.nodeWT[nv.ID] = nv.WorktreePath
		}
		ar.mu.Unlock()
	}
	ar.mu.Lock()
	ar.edges = append([]EdgeSpec(nil), rv.Edges...)
	ar.mu.Unlock()

	dependents := make(map[string][]string, len(rv.Nodes))
	dependencies := make(map[string][]string, len(rv.Nodes))
	remainingDeps := make(map[string]int, len(rv.Nodes))
	waveOf := make(map[string]int, len(rv.Nodes))
	statusOf := make(map[string]string, len(rv.Nodes))
	supersededFailed := make(map[string]bool)
	existingEdges := make(map[EdgeSpec]bool, len(rv.Edges))
	decrementedEdge := make(map[EdgeSpec]bool, len(rv.Edges))
	autoSkippedFailedTrack := make(map[string]bool)
	errSummaryOf := make(map[string]string, len(rv.Nodes))

	for _, nv := range rv.Nodes {
		remainingDeps[nv.ID] = 0
		waveOf[nv.ID] = nv.WaveIndex
		statusOf[nv.ID] = nv.Status
		errSummaryOf[nv.ID] = nv.ErrorSummary
		if nv.Status == "skipped" && isAutoCascadeSkipped(nv.ErrorSummary) {
			// Resume/prepass: keep auto-cascade skips distinct from manual skips so a
			// resume neither re-cascades through them nor mistakes them for operator skips.
			autoSkippedFailedTrack[nv.ID] = true
		}
		if (nv.Status == "failed" || nv.Status == "infra_error") && nv.ResolutionState == ResolutionSuperseded {
			supersededFailed[nv.ID] = true
		}
	}
	for _, edge := range rv.Edges {
		if existingEdges[edge] {
			continue
		}
		existingEdges[edge] = true
		dependents[edge.From] = append(dependents[edge.From], edge.To)
		dependencies[edge.To] = append(dependencies[edge.To], edge.From)
		remainingDeps[edge.To]++
	}

	satisfyEdge := func(from, to string) bool {
		if _, ok := remainingDeps[to]; !ok {
			return false
		}
		edge := EdgeSpec{From: from, To: to}
		if decrementedEdge[edge] {
			return false
		}
		decrementedEdge[edge] = true
		remainingDeps[to]--
		return remainingDeps[to] == 0
	}

	exclusiveSelectBranch := make(map[string]bool, len(rv.Nodes))
	recomputeExclusiveSelectBranch := func() {
		ar.mu.Lock()
		kinds := make(map[string]NodeSpec, len(ar.nodes))
		for id, spec := range ar.nodes {
			kinds[id] = spec
		}
		ar.mu.Unlock()
		clear(exclusiveSelectBranch)
		maps.Copy(exclusiveSelectBranch, computeExclusiveSelectBranch(kinds, dependencies, dependents))
	}
	recomputeExclusiveSelectBranch()

	// cascadeFailedUpstream propagates a failed (or infra_error) node across the DAG. Select
	// dependents always get their edge satisfied so they can still pick a surviving branch,
	// while dependents living exclusively on a select branch are auto-skipped transitively
	// when skipDependents is set. infra_error must never cascade auto-skips: an
	// infrastructure failure leaves downstream probes queued for a later resume.
	// It reports select dependents that became ready to launch, whether the dependency
	// bookkeeping changed (fixed-point callers), and any DB error.
	cascadeFailedUpstream := func(seed string, skipDependents bool) ([]string, bool, error) {
		var ready []string
		changed := false
		queue := []string{seed}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, nxt := range dependents[cur] {
				if _, stillPending := remainingDeps[nxt]; !stillPending {
					continue
				}
				ar.mu.Lock()
				nxtKind := ar.nodes[nxt].Kind
				ar.mu.Unlock()
				if nxtKind == NodeKindSelect {
					edge := EdgeSpec{From: cur, To: nxt}
					if decrementedEdge[edge] {
						continue
					}
					decrementedEdge[edge] = true
					remainingDeps[nxt]--
					changed = true
					if remainingDeps[nxt] == 0 && runCtx.Err() == nil && !ar.canceled.Load() {
						ready = append(ready, nxt)
					}
					continue
				}
				if !skipDependents || !exclusiveSelectBranch[nxt] {
					continue
				}
				nxtStatus := statusOf[nxt]
				if nxtStatus == "done" || nxtStatus == "failed" || nxtStatus == "infra_error" {
					continue
				}
				if nxtStatus != "skipped" {
					skipped, persistedSummary, serr := e.markNodeSkippedWithSummaryDB(context.Background(), runID, nxt, autoCascadeSkipSummary)
					if serr != nil {
						return ready, changed, serr
					}
					if !skipped {
						// The node is running or done: never overwrite it, never cascade through it.
						continue
					}
					statusOf[nxt] = "skipped"
					errSummaryOf[nxt] = persistedSummary
				}
				if !autoSkippedFailedTrack[nxt] && !isAutoCascadeSkipped(errSummaryOf[nxt]) {
					// A pre-existing manual skip ([ui_skip]/[mcp_skip]) is not a failed-track
					// cascade node: never re-tag it and never propagate the failure through it.
					continue
				}
				ar.mu.Lock()
				ar.skipped[nxt] = true
				ar.mu.Unlock()
				autoSkippedFailedTrack[nxt] = true
				delete(remainingDeps, nxt)
				changed = true
				queue = append(queue, nxt)
			}
		}
		return ready, changed, nil
	}

	preSatisfied := make(map[string]bool)
	for _, nv := range rv.Nodes {
		if nv.Status == "done" || nv.Status == "skipped" {
			preSatisfied[nv.ID] = true
		}
	}
	prePropagatedFailed := make(map[string]bool)
	changed := true
	for changed {
		changed = false
		for _, nv := range rv.Nodes {
			st := statusOf[nv.ID]
			if rem, ok := remainingDeps[nv.ID]; ok && preSatisfied[nv.ID] && !autoSkippedFailedTrack[nv.ID] && rem == 0 {
				delete(remainingDeps, nv.ID)
				for _, nxt := range dependents[nv.ID] {
					if _, stillPending := remainingDeps[nxt]; !stillPending {
						continue
					}
					edge := EdgeSpec{From: nv.ID, To: nxt}
					if !decrementedEdge[edge] {
						decrementedEdge[edge] = true
						remainingDeps[nxt]--
					}
				}
				changed = true
			} else if queuedOnly && !prePropagatedFailed[nv.ID] && (st == "failed" || st == "infra_error" || autoSkippedFailedTrack[nv.ID]) {
				rem, inRem := remainingDeps[nv.ID]
				if !inRem || rem == 0 {
					prePropagatedFailed[nv.ID] = true
					delete(remainingDeps, nv.ID)
					// ready is intentionally ignored here: initialReady below derives the
					// launchable set directly from remainingDeps. infra_error satisfies
					// select edges (skipDependents=false) without auto-skipping non-select
					// dependents, matching the live failure loop.
					_, cascadeChanged, cerr := cascadeFailedUpstream(nv.ID, st != "infra_error")
					if cerr != nil {
						return RunView{}, cerr
					}
					if cascadeChanged {
						changed = true
					}
				}
			}
		}
	}

	if queuedOnly {
		hasReadyQueued := false
		allSatisfied := true
		for _, nv := range rv.Nodes {
			st := statusOf[nv.ID]
			if st != "done" && st != "skipped" && !supersededFailed[nv.ID] {
				allSatisfied = false
			}
			if st == "queued" {
				if rem, ok := remainingDeps[nv.ID]; ok && rem == 0 {
					hasReadyQueued = true
				}
			}
		}
		if !hasReadyQueued {
			ar.mu.Lock()
			hasPending := len(ar.pendingAdds) > 0 || len(ar.stateTransitions) > 0
			if !hasPending {
				ar.finalizing = true
			}
			ar.mu.Unlock()
			if !hasPending {
				if allSatisfied && rv.Status != "completed" {
					nowUnix := e.clock.Now().Unix()
					if _, uerr := e.store.Writer().ExecContext(context.Background(),
						`UPDATE flow_runs SET status = 'completed', finished_at = ? WHERE id = ?;`,
						nowUnix, runID,
					); uerr != nil {
						return RunView{}, fmt.Errorf("flow: finalize completed flow_run: %w", uerr)
					}
					if derr := e.autoDismissRunNodes(context.Background(), runID, nowUnix); derr != nil {
						return RunView{}, derr
					}
					if derr := e.autoDismissPriorFailedRunNodes(context.Background(), runID, nowUnix); derr != nil {
						return RunView{}, derr
					}
					e.persistFlowMilestoneEvent(context.Background(), runID, fmt.Sprintf("flow %s completed", runID))
					out, gerr := e.GetRun(context.Background(), runID)
					if gerr != nil {
						return RunView{}, gerr
					}
					if nerr := e.maybeNotifyRunTerminal(ctx, priorStatus, out); nerr != nil {
						return out, nerr
					}
					return out, nil
				}
				return rv, nil
			}
		}
	}

	if _, err := e.store.Writer().ExecContext(runCtx,
		`UPDATE flow_runs SET status = 'running', finished_at = NULL WHERE id = ?;`, runID,
	); err != nil {
		return RunView{}, fmt.Errorf("flow: mark run running: %w", err)
	}
	e.publishFlowProgress(context.Background(), runID, fmt.Sprintf("flow %s running", runID))

	var schedMu sync.Mutex
	inFlight := 0
	var schedErr error
	var failedOrder []string
	failedNodeErrs := make(map[string]error)
	var maxWave atomic.Int64
	maxWave.Store(max(1, int64(rv.CurrentWave)))

	launchOrPropagate := func(seeds ...string) {
		queue := append([]string(nil), seeds...)
		for len(queue) > 0 {
			nodeID := queue[0]
			queue = queue[1:]
			rem, ok := remainingDeps[nodeID]
			if !ok || rem != 0 {
				continue
			}
			ar.mu.Lock()
			isStopped := ar.stopped[nodeID]
			isSkipped := ar.skipped[nodeID]
			spec := ar.nodes[nodeID]
			ar.mu.Unlock()

			st := statusOf[nodeID]
			if st == "running" {
				continue
			}
			if preSatisfied[nodeID] || st == "done" || st == "skipped" || isSkipped {
				if isSkipped && st != "done" && st != "skipped" {
					if serr := e.ensureNodeSkippedDB(context.Background(), runID, nodeID); serr != nil {
						schedErr = errors.Join(schedErr, serr)
						return
					}
					statusOf[nodeID] = "skipped"
				}
				delete(remainingDeps, nodeID)
				for _, nxt := range dependents[nodeID] {
					if satisfyEdge(nodeID, nxt) && runCtx.Err() == nil && !ar.canceled.Load() {
						queue = append(queue, nxt)
					}
				}
				continue
			}
			if isStopped || st == "canceled" || (queuedOnly && st != "queued") || runCtx.Err() != nil || ar.canceled.Load() {
				continue
			}
			if int64(waveOf[nodeID]) > maxWave.Load() {
				if _, err := e.store.Writer().ExecContext(context.Background(),
					`UPDATE flow_runs SET current_wave = ? WHERE id = ?;`, waveOf[nodeID], runID,
				); err != nil {
					schedErr = errors.Join(schedErr, fmt.Errorf("flow: update current_wave: %w", err))
					return
				}
				maxWave.Store(int64(waveOf[nodeID]))
			}
			nodeCtx, nodeCancel := context.WithCancel(runCtx)
			ndone := make(chan struct{})
			ar.mu.Lock()
			if ar.skipped[nodeID] {
				ar.mu.Unlock()
				nodeCancel()
				close(ndone)
				queue = append(queue, nodeID)
				continue
			}
			if ar.stopped[nodeID] {
				ar.mu.Unlock()
				nodeCancel()
				close(ndone)
				continue
			}
			ar.nodeCancels[nodeID] = nodeCancel
			ar.nodeDone[nodeID] = ndone
			ar.mu.Unlock()

			statusOf[nodeID] = "running"
			inFlight++
			go func(id string, s NodeSpec, nctx context.Context, ncancel context.CancelFunc, nd chan struct{}) {
				defer func() {
					ncancel()
					ar.mu.Lock()
					delete(ar.nodeCancels, id)
					delete(ar.nodeDone, id)
					ar.mu.Unlock()
					close(nd)
				}()
				resStatus, nerr := e.executeNode(nctx, ar, runID, s)
				ar.mu.Lock()
				ar.doneQueue = append(ar.doneQueue, nodeDone{id: id, status: resStatus, err: nerr})
				ar.mu.Unlock()
				ar.signalWake()
			}(nodeID, spec, nodeCtx, nodeCancel, ndone)
		}
	}

	drainPendingAdds := func(batch pendingAddBatch) {
		var addedNodes []string
		for _, spec := range batch.nodes {
			if _, exists := statusOf[spec.ID]; exists {
				continue
			}
			statusOf[spec.ID] = "queued"
			remainingDeps[spec.ID] = 0
			w := batch.waves[spec.ID]
			if w < 1 {
				w = 1
			}
			waveOf[spec.ID] = w
			addedNodes = append(addedNodes, spec.ID)
		}
		var newEdges []EdgeSpec
		for _, edge := range batch.edges {
			if existingEdges[edge] {
				continue
			}
			existingEdges[edge] = true
			dependents[edge.From] = append(dependents[edge.From], edge.To)
			dependencies[edge.To] = append(dependencies[edge.To], edge.From)
			if _, stillPending := remainingDeps[edge.To]; stillPending {
				remainingDeps[edge.To]++
			}
			newEdges = append(newEdges, edge)
		}
		if len(newEdges) > 0 {
			ar.mu.Lock()
			ar.edges = append(ar.edges, newEdges...)
			ar.mu.Unlock()
		}
		if len(addedNodes) > 0 || len(newEdges) > 0 {
			recomputeExclusiveSelectBranch()
		}
		if runCtx.Err() != nil || ar.canceled.Load() {
			return
		}

		// Iterative fixed-point pre-propagation so already-done/skipped upstreams decrement
		// remainingDeps and already-failed upstreams propagate into exclusiveSelectBranch/select.
		propChanged := true
		for propChanged {
			propChanged = false
			for _, id := range slices.Sorted(maps.Keys(statusOf)) {
				st := statusOf[id]
				rem, inRem := remainingDeps[id]
				if inRem && rem != 0 {
					continue
				}
				if (st == "done" || st == "skipped") && !autoSkippedFailedTrack[id] {
					if inRem {
						delete(remainingDeps, id)
						propChanged = true
					}
					for _, nxt := range dependents[id] {
						if _, stillPending := remainingDeps[nxt]; !stillPending {
							continue
						}
						edge := EdgeSpec{From: id, To: nxt}
						if !decrementedEdge[edge] {
							decrementedEdge[edge] = true
							remainingDeps[nxt]--
							propChanged = true
						}
					}
				} else if st == "failed" || st == "infra_error" || autoSkippedFailedTrack[id] {
					if inRem {
						delete(remainingDeps, id)
						propChanged = true
					}
					// infra_error satisfies select edges without auto-skipping non-select
					// dependents, matching the queuedOnly resume prepass and the live loop.
					_, cascadeChanged, cerr := cascadeFailedUpstream(id, st != "infra_error")
					if cerr != nil {
						schedErr = errors.Join(schedErr, cerr)
						continue
					}
					if cascadeChanged {
						propChanged = true
					}
				}
			}
		}

		var ready []string
		for _, id := range addedNodes {
			if rem, ok := remainingDeps[id]; ok && rem == 0 {
				ready = append(ready, id)
			}
		}
		if len(ready) > 0 {
			launchOrPropagate(ready...)
		}
	}

	var initialReady []string
	schedMu.Lock()
	for _, nv := range rv.Nodes {
		if preSatisfied[nv.ID] {
			continue
		}
		if rem, ok := remainingDeps[nv.ID]; ok && rem == 0 {
			initialReady = append(initialReady, nv.ID)
		}
	}
	if len(initialReady) > 0 {
		launchOrPropagate(initialReady...)
	}
	schedMu.Unlock()

	for {
		schedMu.Lock()
		ar.mu.Lock()
		doneBatch := ar.doneQueue
		ar.doneQueue = nil
		addBatches := ar.pendingAdds
		ar.pendingAdds = nil
		transBatch := ar.stateTransitions
		ar.stateTransitions = nil
		if len(doneBatch) == 0 && len(addBatches) == 0 && len(transBatch) == 0 {
			if inFlight == 0 {
				ar.finalizing = true
				ar.mu.Unlock()
				schedMu.Unlock()
				break
			}
			ar.mu.Unlock()
			schedMu.Unlock()
			<-ar.wakeCh
			continue
		}
		ar.mu.Unlock()

		for _, res := range doneBatch {
			inFlight--
			ar.mu.Lock()
			isSkipped := ar.skipped[res.id]
			nodeKind := ar.nodes[res.id].Kind
			ar.mu.Unlock()
			if res.status != "done" && isSkipped {
				if serr := e.ensureNodeSkippedDB(context.Background(), runID, res.id); serr != nil {
					schedErr = errors.Join(schedErr, serr)
					continue
				}
				res.status = "skipped"
			}
			statusOf[res.id] = res.status
			if res.status == "done" || res.status == "skipped" {
				if res.status == "done" && nodeKind == NodeKindSelect {
					if serr := e.supersedeFailedUpstreams(context.Background(), runID, res.id, dependencies, statusOf, supersededFailed); serr != nil {
						schedErr = errors.Join(schedErr, serr)
					}
				}
				delete(remainingDeps, res.id)
				var ready []string
				for _, nxt := range dependents[res.id] {
					if satisfyEdge(res.id, nxt) && runCtx.Err() == nil && !ar.canceled.Load() {
						ready = append(ready, nxt)
					}
				}
				if len(ready) > 0 {
					launchOrPropagate(ready...)
				}
			} else {
				failedOrder = append(failedOrder, res.id)
				failedNodeErrs[res.id] = res.err
				if res.status == "failed" || res.status == "infra_error" {
					delete(remainingDeps, res.id)
					ready, _, cerr := cascadeFailedUpstream(res.id, res.status == "failed")
					if cerr != nil {
						schedErr = errors.Join(schedErr, cerr)
					}
					if len(ready) > 0 {
						launchOrPropagate(ready...)
					}
				}
			}
		}

		for _, batch := range addBatches {
			drainPendingAdds(batch)
		}

		for _, tr := range transBatch {
			if tr.status != "skipped" {
				continue
			}
			curStatus, exists := statusOf[tr.nodeID]
			if !exists || curStatus == "done" {
				continue
			}
			statusOf[tr.nodeID] = "skipped"
			supersededFailed[tr.nodeID] = true
			if rem, ok := remainingDeps[tr.nodeID]; ok && rem > 0 {
				continue
			}
			delete(remainingDeps, tr.nodeID)
			var ready []string
			for _, nxt := range dependents[tr.nodeID] {
				if satisfyEdge(tr.nodeID, nxt) && runCtx.Err() == nil && !ar.canceled.Load() {
					ready = append(ready, nxt)
				}
			}
			if len(ready) > 0 {
				launchOrPropagate(ready...)
			}
		}

		schedMu.Unlock()
	}

	var anyFailed bool
	var launchedFailed bool
	var firstErr error
	if schedErr != nil {
		anyFailed = true
		launchedFailed = true
		firstErr = schedErr
	}
	var remainingNodeErrs []error
	for _, id := range failedOrder {
		if supersededFailed[id] {
			continue
		}
		anyFailed = true
		launchedFailed = true
		if err := failedNodeErrs[id]; err != nil {
			remainingNodeErrs = append(remainingNodeErrs, err)
		}
	}
	if firstErr == nil && len(remainingNodeErrs) > 0 {
		if len(remainingNodeErrs) == 1 {
			firstErr = remainingNodeErrs[0]
		} else {
			firstErr = errors.Join(remainingNodeErrs...)
		}
	}

	// Ensure unsatisfied nodes (e.g. previously failed/canceled blocking dependents) fail the run cleanly.
	var unsatisfiedIDs []string
	for id, st := range statusOf {
		if st != "done" && st != "skipped" && !supersededFailed[id] {
			anyFailed = true
			unsatisfiedIDs = append(unsatisfiedIDs, id)
		}
	}

	nowUnix := e.clock.Now().Unix()
	finalStatus := "completed"
	if ar.canceled.Load() {
		finalStatus = "cancelled"
		if firstErr == nil {
			firstErr = context.Canceled
		}
	} else if anyFailed || runCtx.Err() != nil {
		finalStatus = "failed"
		if firstErr == nil {
			if runCtx.Err() != nil {
				firstErr = runCtx.Err()
			} else if len(unsatisfiedIDs) > 0 {
				sort.Strings(unsatisfiedIDs)
				firstErr = fmt.Errorf("flow: run %s failed with unsatisfied nodes: %s", runID, strings.Join(unsatisfiedIDs, ", "))
			} else {
				firstErr = fmt.Errorf("flow: run %s failed", runID)
			}
		}
	}
	if finalStatus == "cancelled" {
		if _, err := e.store.Writer().ExecContext(context.Background(),
			`UPDATE flow_nodes SET status = 'canceled', updated_at = ? WHERE run_id = ? AND status IN ('queued', 'running');`,
			nowUnix, runID,
		); err != nil {
			return RunView{}, fmt.Errorf("flow: cancel remaining nodes: %w", err)
		}
	}
	if _, err := e.store.Writer().ExecContext(context.Background(),
		`UPDATE flow_runs SET status = ?, finished_at = ? WHERE id = ?;`,
		finalStatus, nowUnix, runID,
	); err != nil {
		return RunView{}, fmt.Errorf("flow: finalize flow_run: %w", err)
	}

	// Spec: when parent run reaches "completed", remaining unresolved failed/skipped nodes
	// transition to "auto_dismissed" and clear matching outbox_notifications. Earlier failed runs
	// in the same origin session are auto-dismissed too, so a successful retry clears stale alerts.
	if finalStatus == "completed" {
		if err := e.autoDismissRunNodes(context.Background(), runID, nowUnix); err != nil {
			return RunView{}, err
		}
		if err := e.autoDismissPriorFailedRunNodes(context.Background(), runID, nowUnix); err != nil {
			return RunView{}, err
		}
	}
	e.persistFlowMilestoneEvent(context.Background(), runID, fmt.Sprintf("flow %s %s", runID, finalStatus))

	out, gerr := e.GetRun(context.Background(), runID)
	if gerr != nil {
		return RunView{}, gerr
	}
	nerr := e.maybeNotifyRunTerminal(ctx, priorStatus, out)
	if queuedOnly && !launchedFailed && !ar.canceled.Load() && runCtx.Err() == nil {
		return out, nerr
	}
	if nerr != nil {
		firstErr = errors.Join(firstErr, nerr)
	}
	return out, firstErr
}

// computeExclusiveSelectBranch returns the set of nodes that exist only to feed a select
// node: each such node reaches at least one select node and every outgoing path from it
// ends at select nodes only. Only these nodes may be auto-skipped when an upstream fails,
// because skipping them can never suppress downstream non-select work.
func computeExclusiveSelectBranch(nodes map[string]NodeSpec, dependencies, dependents map[string][]string) map[string]bool {
	reachesSelect := make(map[string]bool, len(nodes))
	var queue []string
	for id, spec := range nodes {
		if spec.Kind != NodeKindSelect {
			continue
		}
		for _, dep := range dependencies[id] {
			if !reachesSelect[dep] {
				reachesSelect[dep] = true
				queue = append(queue, dep)
			}
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, dep := range dependencies[cur] {
			if !reachesSelect[dep] {
				reachesSelect[dep] = true
				queue = append(queue, dep)
			}
		}
	}

	// escapesSelect marks nodes that can reach a non-select terminal (a node with no
	// dependents that is not itself a select node), i.e. nodes whose downstream work would
	// be lost if they were skipped. Select nodes are a barrier: skipping a branch node only
	// removes a candidate from the select, which still tolerates the losing branch, so work
	// behind a select is never suppressed by such a skip.
	escapesSelect := make(map[string]bool, len(nodes))
	escQueue := make([]string, 0, len(nodes))
	for id, spec := range nodes {
		if spec.Kind == NodeKindSelect || len(dependents[id]) > 0 {
			continue
		}
		escapesSelect[id] = true
		escQueue = append(escQueue, id)
	}
	for len(escQueue) > 0 {
		cur := escQueue[0]
		escQueue = escQueue[1:]
		for _, dep := range dependencies[cur] {
			if nodes[dep].Kind == NodeKindSelect || escapesSelect[dep] {
				continue
			}
			escapesSelect[dep] = true
			escQueue = append(escQueue, dep)
		}
	}

	branch := make(map[string]bool, len(nodes))
	for id, spec := range nodes {
		if spec.Kind == NodeKindSelect || !reachesSelect[id] || escapesSelect[id] {
			continue
		}
		branch[id] = true
	}
	return branch
}

// markNodeSkippedWithSummaryDB moves a still-queued node to skipped with errSummary and
// reports whether the node is (now or already) skipped along with the persisted
// error_summary. A running or done node is never overwritten: the CAS fails and the caller
// must leave it alone.
func (e *FlowEngine) markNodeSkippedWithSummaryDB(ctx context.Context, runID, nodeID, errSummary string) (bool, string, error) {
	nowUnix := e.clock.Now().Unix()
	res, err := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes
		SET status = 'skipped',
		    completed_order = COALESCE(completed_order, (SELECT COALESCE(MAX(completed_order), 0) + 1 FROM flow_nodes WHERE run_id = ?)),
		    error_summary = ?,
		    updated_at = ?
		WHERE id = ? AND run_id = ? AND status = 'queued';`,
		runID, errSummary, nowUnix, nodeID, runID,
	)
	if err != nil {
		return false, "", fmt.Errorf("flow: mark node %s skipped: %w", nodeID, err)
	}
	affected, aerr := res.RowsAffected()
	if aerr != nil {
		return false, "", fmt.Errorf("flow: mark node %s skipped rows affected: %w", nodeID, aerr)
	}
	if affected == 0 {
		var status, summary string
		if qerr := e.store.Reader().QueryRowContext(ctx,
			`SELECT status, COALESCE(error_summary, '') FROM flow_nodes WHERE id = ? AND run_id = ?;`, nodeID, runID,
		).Scan(&status, &summary); qerr != nil {
			if errors.Is(qerr, sql.ErrNoRows) {
				return false, "", nil
			}
			return false, "", fmt.Errorf("flow: read node %s status after skip CAS: %w", nodeID, qerr)
		}
		return status == "skipped", summary, nil
	}
	e.publishFlowProgress(ctx, runID, fmt.Sprintf("flow %s node %s skipped", runID, nodeID))
	return true, errSummary, nil
}

func (e *FlowEngine) supersedeFailedUpstreams(
	ctx context.Context,
	runID string,
	selectNodeID string,
	dependencies map[string][]string,
	statusOf map[string]string,
	supersededFailed map[string]bool,
) error {
	passingAncestors := make(map[string]bool)
	var passQueue []string
	var losingSeeds []string
	for _, upID := range dependencies[selectNodeID] {
		if statusOf[upID] == "done" {
			if !passingAncestors[upID] {
				passingAncestors[upID] = true
				passQueue = append(passQueue, upID)
			}
		} else if st := statusOf[upID]; st == "failed" || st == "infra_error" || st == "skipped" {
			losingSeeds = append(losingSeeds, upID)
		}
	}
	for len(passQueue) > 0 {
		cur := passQueue[0]
		passQueue = passQueue[1:]
		for _, dep := range dependencies[cur] {
			if !passingAncestors[dep] {
				passingAncestors[dep] = true
				passQueue = append(passQueue, dep)
			}
		}
	}

	visited := make(map[string]bool)
	var toSupersede []string
	loseQueue := append([]string(nil), losingSeeds...)
	for len(loseQueue) > 0 {
		cur := loseQueue[0]
		loseQueue = loseQueue[1:]
		if visited[cur] || passingAncestors[cur] {
			continue
		}
		visited[cur] = true
		st := statusOf[cur]
		if st == "failed" || st == "infra_error" || st == "skipped" {
			toSupersede = append(toSupersede, cur)
		}
		for _, dep := range dependencies[cur] {
			if !visited[dep] && !passingAncestors[dep] {
				loseQueue = append(loseQueue, dep)
			}
		}
	}

	nowUnix := e.clock.Now().Unix()
	for _, nodeID := range toSupersede {
		if _, err := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes
			SET resolution_state = ?, updated_at = ?
			WHERE id = ? AND run_id = ? AND status IN ('failed', 'infra_error', 'skipped');`,
			ResolutionSuperseded, nowUnix, nodeID, runID,
		); err != nil {
			return fmt.Errorf("flow: supersede upstream node %s: %w", nodeID, err)
		}
		if err := e.resolveNodeOutbox(ctx, nodeID, nowUnix); err != nil {
			return err
		}
		supersededFailed[nodeID] = true
	}
	return nil
}

func (e *FlowEngine) executeNode(ctx context.Context, ar *activeRun, runID string, spec NodeSpec) (string, error) {
	if spec.ResourceLock != "" {
		ch := e.resourceLockChan(spec.ResourceLock)
		select {
		case ch <- struct{}{}:
			defer func() { <-ch }()
		case <-ctx.Done():
			if _, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "canceled", "canceled", false); rerr != nil {
				return "canceled", errors.Join(ctx.Err(), rerr)
			}
			return "canceled", ctx.Err()
		}
	}

	if ctx.Err() != nil {
		if _, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "canceled", "canceled", false); rerr != nil {
			return "canceled", errors.Join(ctx.Err(), rerr)
		}
		return "canceled", ctx.Err()
	}

	nowUnix := e.clock.Now().Unix()
	if _, err := e.store.Writer().ExecContext(context.Background(),
		`UPDATE flow_nodes SET status = 'running', updated_at = ? WHERE id = ? AND run_id = ?;`,
		nowUnix, spec.ID, runID,
	); err != nil {
		return "failed", fmt.Errorf("flow: mark node %s running: %w", spec.ID, err)
	}
	if err := e.recordNodeStartTelemetry(context.Background(), runID, spec.ID, nowUnix); err != nil {
		return "failed", err
	}
	e.publishFlowProgress(context.Background(), runID, fmt.Sprintf("flow %s node %s running", runID, spec.ID))

	exec, ok := e.executorFor(spec.Kind)
	if !ok {
		err := fmt.Errorf("%w: %q", ErrInvalidNodeSpec, spec.Kind)
		var extraErr error
		if terr := e.recordNodeFinishTelemetry(context.Background(), runID, spec.ID, e.clock.Now().Unix(), nil, procutil.FormatOutputExcerpt(err.Error(), 8192)); terr != nil {
			extraErr = errors.Join(extraErr, terr)
		}
		if _, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "failed", err.Error(), false); rerr != nil {
			extraErr = errors.Join(extraErr, rerr)
		}
		if extraErr != nil {
			return "failed", errors.Join(err, extraErr)
		}
		return "failed", err
	}

	nctx := NodeExecContext{
		RunID: runID,
		Spec:  spec,
		ResolveExecWorktree: func(rctx context.Context) string {
			return e.resolveExecWorktree(rctx, ar, runID, spec)
		},
		AllocateNodeWorktree: func(actx context.Context, repoPath, projectID string) (string, error) {
			return e.allocateNodeWorktree(actx, repoPath, projectID, runID, spec.ID)
		},
		RecordWorktree: func(_ context.Context, wtPath string) error {
			if ar != nil {
				ar.mu.Lock()
				ar.nodeWT[spec.ID] = wtPath
				ar.mu.Unlock()
			}
			_, uerr := e.store.Writer().ExecContext(context.Background(),
				`UPDATE flow_nodes SET worktree_path = ?, updated_at = ? WHERE id = ? AND run_id = ?;`,
				wtPath, e.clock.Now().Unix(), spec.ID, runID,
			)
			return uerr
		},
	}

	outcome := exec.Execute(ctx, nctx)
	errMsg := outcome.ErrSummary
	if errMsg == "" && outcome.Err != nil {
		errMsg = outcome.Err.Error()
	}
	excerpt := procutil.FormatOutputExcerpt(outcome.OutputExcerpt, 8192)
	if excerpt == "" && errMsg != "" {
		excerpt = procutil.FormatOutputExcerpt(errMsg, 8192)
	}
	finishedAt := e.clock.Now().Unix()

	switch outcome.Status {
	case "done":
		if terr := e.recordNodeFinishTelemetry(context.Background(), runID, spec.ID, finishedAt, outcome.ExitCode, excerpt); terr != nil {
			return "failed", terr
		}
		if err := e.markNodeDone(context.Background(), runID, spec.ID); err != nil {
			return "failed", err
		}
		return "done", nil
	case "superseded_done":
		if terr := e.recordNodeFinishTelemetry(context.Background(), runID, spec.ID, finishedAt, outcome.ExitCode, excerpt); terr != nil {
			return "failed", terr
		}
		if err := e.markNodeSupersededDone(context.Background(), runID, spec.ID); err != nil {
			return "failed", err
		}
		return "done", nil
	default:
		status := outcome.Status
		if status == "" {
			status = "failed"
		}
		var persistErr error
		if terr := e.recordNodeFinishTelemetry(context.Background(), runID, spec.ID, finishedAt, outcome.ExitCode, excerpt); terr != nil {
			persistErr = errors.Join(persistErr, terr)
		}
		if !outcome.AlreadyRecorded {
			if _, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, status, errMsg, outcome.AddStrike); rerr != nil {
				persistErr = errors.Join(persistErr, rerr)
			}
		}
		if persistErr != nil {
			if outcome.Err == nil {
				return status, persistErr
			}
			return status, errors.Join(outcome.Err, persistErr)
		}
		if outcome.Err != nil {
			return status, outcome.Err
		}
		if errMsg != "" {
			return status, errors.New(errMsg)
		}
		return status, nil
	}
}
