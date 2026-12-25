// Package flow implements the native multi-wave FlowEngine DAG scheduler with Kahn cycle
// rejection, agent vs exec zero-ACP separation, 2-zone completed_order tracking,
// resolution_state transitions, exact 24h auto-dismissal via injectable Clock, and
// outbox_notifications / NotificationSink resolution sync.
package flow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/oklog/ulid/v2"
)

const (
	// AutoDismissAfterSec is the exact 24-hour threshold (86400s) for auto-dismissing unresolved nodes.
	AutoDismissAfterSec int64 = 86400
)

// Flow node kinds and resolution states.
const (
	NodeKindAgent = "agent"
	NodeKindExec  = "exec"

	ResolutionUnresolved    = "unresolved"
	ResolutionSuperseded    = "superseded"
	ResolutionAcked         = "acked"
	ResolutionAutoDismissed = "auto_dismissed"
)

// Sentinel errors returned by FlowEngine.
var (
	ErrFlowCycleDetected = errors.New("flow: cycle detected in DAG")
	ErrFlowRunNotFound   = errors.New("flow: run not found")
	ErrFlowNodeNotFound  = errors.New("flow: node not found")
	ErrInvalidNodeSpec   = errors.New("flow: invalid node specification")
	ErrNodeNotSteerable  = errors.New("flow: node is not a running agent node")
)

// NodeSpec declares one node in a Flow DAG submission.
type NodeSpec struct {
	ID           string
	Kind         string // "agent" | "exec"
	ProjectID    string
	RepoPath     string
	LockClass    string // "light" | "heavy" | "device:<name>"
	Backend      string // "default" | "local" | "offload"
	Title        string
	PromptSpec   string
	ResourceLock string
	DependsOn    []string
}

// EdgeSpec declares a directed dependency edge From -> To.
type EdgeSpec struct {
	From string
	To   string
}

// RunSpec declares a Flow DAG run.
type RunSpec struct {
	ID               string
	PrimaryProjectID *string
	LinkedProjectIDs []string
	OriginSessionID  *string
	Title            string
	Nodes            []NodeSpec
	Edges            []EdgeSpec
}

// AgentNodeRequest supplies execution context for an agent node.
type AgentNodeRequest struct {
	RunID        string
	NodeID       string
	ProjectID    string
	WorktreePath string
	SessionID    string
	Prompt       string
	Attempt      int
	ErrorExcerpt string
	Strikes      int
}

// AgentNodeResult captures the outcome of an agent node turn.
type AgentNodeResult struct {
	SessionID string
	Summary   string
	Failed    bool
	Error     string
}

// AgentNodeRunner executes agent nodes and releases ACP worker slots before returning.
type AgentNodeRunner interface {
	RunAgentNode(ctx context.Context, req AgentNodeRequest) (AgentNodeResult, error)
	ActiveWorkerCount() int
}

// ACPAgentNodeRunner adapts acp.WorkerManager so every agent node stops and releases its
// ACP worker slot before downstream exec nodes begin.
type ACPAgentNodeRunner struct {
	Manager *acp.WorkerManager
	Build   func(req AgentNodeRequest) acp.SessionConfig
}

// RunAgentNode executes one ACP turn and immediately releases the worker slot via StopSession.
func (r *ACPAgentNodeRunner) RunAgentNode(ctx context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
	if r.Manager == nil || r.Build == nil {
		return AgentNodeResult{}, errors.New("flow: ACPAgentNodeRunner requires Manager and Build")
	}
	scfg := r.Build(req)
	if scfg.SessionID == "" {
		scfg.SessionID = req.SessionID
	}
	if err := r.Manager.RegisterSession(scfg); err != nil {
		return AgentNodeResult{}, err
	}
	defer func() {
		if err := r.Manager.StopSession(context.Background(), scfg.SessionID); err != nil {
			return
		}
	}()
	tr, err := r.Manager.RunTurn(ctx, acp.TurnRequest{
		SessionID:  scfg.SessionID,
		TurnSeq:    req.Attempt + 1,
		UserPrompt: req.Prompt,
	})
	if err != nil {
		return AgentNodeResult{SessionID: scfg.SessionID, Failed: true, Error: err.Error()}, err
	}
	return AgentNodeResult{SessionID: scfg.SessionID, Summary: tr.AssistantText}, nil
}

// ActiveWorkerCount returns the number of warm ACP workers currently alive.
func (r *ACPAgentNodeRunner) ActiveWorkerCount() int {
	if r.Manager == nil {
		return 0
	}
	return r.Manager.ActiveWarmWorkers()
}

// NodeView describes a persisted flow_nodes row.
type NodeView struct {
	ID                      string
	RunID                   string
	WaveIndex               int
	Kind                    string
	ProjectID               *string
	RepoPath                string
	WorktreePath            string
	LockClass               string
	Title                   string
	PromptSpec              string
	WorkerSessionID         *string
	Status                  string
	ResolutionState         string
	ConsecutiveGateFailures int
	CompletedOrder          *int64
	ErrorSummary            string
	UpdatedAt               int64
}

// RunView describes a persisted flow_runs row plus its nodes and edges.
type RunView struct {
	ID          string
	Title       string
	CurrentWave int
	TotalWaves  int
	Status      string
	CreatedAt   int64
	FinishedAt  *int64
	Nodes       []NodeView
	Edges       []EdgeSpec
}

// ComputeTopologicalWaves validates the graph using Kahn's algorithm, rejecting cycles
// (self-loops, 2-node, multi-node) with ErrFlowCycleDetected and assigning 1-based wave_index.
func ComputeTopologicalWaves(nodes []NodeSpec, extraEdges []EdgeSpec) (waves map[string]int, totalWaves int, order []string, normalizedEdges []EdgeSpec, err error) {
	if len(nodes) == 0 {
		return nil, 0, nil, nil, fmt.Errorf("%w: flow run must define at least one node", ErrInvalidNodeSpec)
	}
	nodeSet := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		if strings.TrimSpace(n.ID) == "" {
			return nil, 0, nil, nil, fmt.Errorf("%w: empty node id", ErrInvalidNodeSpec)
		}
		if nodeSet[n.ID] {
			return nil, 0, nil, nil, fmt.Errorf("%w: duplicate node id %q", ErrInvalidNodeSpec, n.ID)
		}
		if n.Kind != "" && n.Kind != NodeKindAgent && n.Kind != NodeKindExec {
			return nil, 0, nil, nil, fmt.Errorf("%w: invalid node kind %q", ErrInvalidNodeSpec, n.Kind)
		}
		nodeSet[n.ID] = true
	}

	edgeSeen := make(map[EdgeSpec]bool)
	adj := make(map[string][]string, len(nodes))
	inDeg := make(map[string]int, len(nodes))
	for _, n := range nodes {
		inDeg[n.ID] = 0
	}
	addEdge := func(from, to string) error {
		if !nodeSet[from] || !nodeSet[to] {
			return fmt.Errorf("%w: edge %s -> %s references unknown node", ErrInvalidNodeSpec, from, to)
		}
		if from == to {
			return fmt.Errorf("%w: self-loop on node %q", ErrFlowCycleDetected, from)
		}
		e := EdgeSpec{From: from, To: to}
		if edgeSeen[e] {
			return nil
		}
		edgeSeen[e] = true
		normalizedEdges = append(normalizedEdges, e)
		adj[from] = append(adj[from], to)
		inDeg[to]++
		return nil
	}

	for _, n := range nodes {
		for _, dep := range n.DependsOn {
			if err := addEdge(dep, n.ID); err != nil {
				return nil, 0, nil, nil, err
			}
		}
	}
	for _, e := range extraEdges {
		if err := addEdge(e.From, e.To); err != nil {
			return nil, 0, nil, nil, err
		}
	}

	sort.Slice(normalizedEdges, func(i, j int) bool {
		if normalizedEdges[i].From != normalizedEdges[j].From {
			return normalizedEdges[i].From < normalizedEdges[j].From
		}
		return normalizedEdges[i].To < normalizedEdges[j].To
	})

	var queue []string
	waves = make(map[string]int, len(nodes))
	for _, n := range nodes {
		sort.Strings(adj[n.ID])
		if inDeg[n.ID] == 0 {
			queue = append(queue, n.ID)
			waves[n.ID] = 1
		}
	}
	sort.Strings(queue)

	totalWaves = 0
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		order = append(order, u)
		if waves[u] > totalWaves {
			totalWaves = waves[u]
		}
		for _, v := range adj[u] {
			if waves[u]+1 > waves[v] {
				waves[v] = waves[u] + 1
			}
			inDeg[v]--
			if inDeg[v] == 0 {
				queue = append(queue, v)
				sort.Strings(queue)
			}
		}
	}

	if len(order) != len(nodes) {
		return nil, 0, nil, nil, fmt.Errorf("%w: resolved %d of %d nodes", ErrFlowCycleDetected, len(order), len(nodes))
	}
	return waves, totalWaves, order, normalizedEdges, nil
}

// EngineOption configures FlowEngine.
type EngineOption func(*FlowEngine)

// WithClock injects a deterministic Clock.
func WithClock(clock config.Clock) EngineOption {
	return func(e *FlowEngine) {
		if clock != nil {
			e.clock = clock
		}
	}
}

// WithWorktreesRoot sets the base path for allocated agent node git worktrees.
func WithWorktreesRoot(root string) EngineOption {
	return func(e *FlowEngine) { e.worktreesRoot = root }
}

// WithBackend attaches ExecutionBackend for exec nodes.
func WithBackend(backend gate.ExecutionBackend) EngineOption {
	return func(e *FlowEngine) { e.backend = backend }
}

// WithAgentRunner attaches AgentNodeRunner for agent nodes.
func WithAgentRunner(runner AgentNodeRunner) EngineOption {
	return func(e *FlowEngine) { e.agents = runner }
}

// WithEventBus attaches EventBus for flow lifecycle events.
func WithEventBus(bus *notify.EventBus) EngineOption {
	return func(e *FlowEngine) { e.bus = bus }
}

// WithOutbox attaches OutboxWorker for flow_node notification enqueue & Resolve sync.
func WithOutbox(ob *notify.OutboxWorker) EngineOption {
	return func(e *FlowEngine) { e.outbox = ob }
}

// WithCheckpoints attaches CheckpointManager for optional agent node checkpointing.
func WithCheckpoints(cp *ship.CheckpointManager) EngineOption {
	return func(e *FlowEngine) { e.checkpoints = cp }
}

// WithAutoRepair enables automatic repair agent node creation on exec failure (< 3 strikes).
func WithAutoRepair(enabled bool) EngineOption {
	return func(e *FlowEngine) { e.autoRepair = enabled }
}

type activeRun struct {
	cancel context.CancelFunc
	done   chan struct{}
	nodes  map[string]NodeSpec
	mu     sync.Mutex
}

// FlowEngine schedules multi-wave DAG runs, manages 2-zone completed_order,
// coordinates agent/exec zero-ACP separation, and synchronizes resolution_state with outbox.
type FlowEngine struct {
	store         *db.Store
	clock         config.Clock
	worktreesRoot string
	backend       gate.ExecutionBackend
	agents        AgentNodeRunner
	bus           *notify.EventBus
	outbox        *notify.OutboxWorker
	checkpoints   *ship.CheckpointManager
	autoRepair    bool

	mu         sync.Mutex
	activeRuns map[string]*activeRun
	nodeMeta   map[string]NodeSpec // keyed by runID+"\x00"+nodeID for RetryNode
}

// NewFlowEngine constructs a FlowEngine backed by store.
func NewFlowEngine(store *db.Store, opts ...EngineOption) (*FlowEngine, error) {
	if store == nil {
		return nil, errors.New("flow: nil db store")
	}
	e := &FlowEngine{
		store:      store,
		clock:      config.RealClock{},
		activeRuns: make(map[string]*activeRun),
		nodeMeta:   make(map[string]NodeSpec),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e, nil
}

func nodeMetaKey(runID, nodeID string) string {
	return runID + "\x00" + nodeID
}

func flowExecSessionID(runID, nodeID string) string {
	return "flow:" + runID + ":" + nodeID
}

// CreateRun validates the DAG via Kahn's algorithm and persists flow_runs, flow_nodes, and flow_edges.
func (e *FlowEngine) CreateRun(ctx context.Context, spec RunSpec) (RunView, error) {
	waves, totalWaves, _, edges, err := ComputeTopologicalWaves(spec.Nodes, spec.Edges)
	if err != nil {
		return RunView{}, err
	}
	runID := spec.ID
	if strings.TrimSpace(runID) == "" {
		runID = ulid.Make().String()
	}
	nowUnix := e.clock.Now().Unix()

	linkedJSON, err := json.Marshal(nonNilStrings(spec.LinkedProjectIDs))
	if err != nil {
		return RunView{}, fmt.Errorf("flow: marshal linked_project_ids: %w", err)
	}

	tx, err := e.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return RunView{}, fmt.Errorf("flow: begin CreateRun tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				return
			}
		}
	}()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO flow_runs(id, primary_project_id, linked_project_ids, origin_session_id, title, current_wave, total_waves, status, created_at)
		VALUES (?, ?, ?, ?, ?, 1, ?, 'queued', ?);`,
		runID, nullableStr(spec.PrimaryProjectID), string(linkedJSON), nullableStr(spec.OriginSessionID),
		spec.Title, totalWaves, nowUnix,
	); err != nil {
		return RunView{}, fmt.Errorf("flow: insert flow_run: %w", err)
	}

	for _, n := range spec.Nodes {
		kind := n.Kind
		if kind == "" {
			kind = NodeKindAgent
		}
		lockClass := n.LockClass
		if lockClass == "" {
			lockClass = "light"
		}
		var projPtr sql.NullString
		if n.ProjectID != "" {
			projPtr = sql.NullString{String: n.ProjectID, Valid: true}
		}
		var repoPtr, resLockPtr sql.NullString
		if n.RepoPath != "" {
			repoPtr = sql.NullString{String: n.RepoPath, Valid: true}
		}
		if n.ResourceLock != "" {
			resLockPtr = sql.NullString{String: n.ResourceLock, Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO flow_nodes(
				id, run_id, wave_index, node_kind, project_id, repo_path, lock_class, resource_lock,
				title, prompt_spec, status, resolution_state, consecutive_gate_failures, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, 0, ?);`,
			n.ID, runID, waves[n.ID], kind, projPtr, repoPtr, lockClass, resLockPtr,
			n.Title, n.PromptSpec, ResolutionUnresolved, nowUnix,
		); err != nil {
			return RunView{}, fmt.Errorf("flow: insert flow_node %s: %w", n.ID, err)
		}
	}

	for _, edge := range edges {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO flow_edges(run_id, from_node_id, to_node_id) VALUES (?, ?, ?);`,
			runID, edge.From, edge.To,
		); err != nil {
			return RunView{}, fmt.Errorf("flow: insert flow_edge %s->%s: %w", edge.From, edge.To, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return RunView{}, fmt.Errorf("flow: commit CreateRun tx: %w", err)
	}
	committed = true

	e.mu.Lock()
	for _, n := range spec.Nodes {
		if n.Kind == "" {
			n.Kind = NodeKindAgent
		}
		if n.LockClass == "" {
			n.LockClass = "light"
		}
		e.nodeMeta[nodeMetaKey(runID, n.ID)] = n
	}
	e.mu.Unlock()

	return e.GetRun(ctx, runID)
}

// GetRun retrieves a flow run with all nodes (ordered by wave_index, completed_order, id) and edges.
func (e *FlowEngine) GetRun(ctx context.Context, runID string) (RunView, error) {
	var rv RunView
	var finished sql.NullInt64
	err := e.store.Reader().QueryRowContext(ctx,
		`SELECT id, title, current_wave, total_waves, status, created_at, finished_at FROM flow_runs WHERE id = ?;`,
		runID,
	).Scan(&rv.ID, &rv.Title, &rv.CurrentWave, &rv.TotalWaves, &rv.Status, &rv.CreatedAt, &finished)
	if errors.Is(err, sql.ErrNoRows) {
		return RunView{}, fmt.Errorf("%w: %s", ErrFlowRunNotFound, runID)
	}
	if err != nil {
		return RunView{}, fmt.Errorf("flow: query flow_run %s: %w", runID, err)
	}
	if finished.Valid {
		v := finished.Int64
		rv.FinishedAt = &v
	}

	rows, err := e.store.Reader().QueryContext(ctx, `
		SELECT id, run_id, wave_index, node_kind, project_id, repo_path, worktree_path, lock_class,
		       title, prompt_spec, worker_session_id, status, resolution_state,
		       consecutive_gate_failures, completed_order, error_summary, updated_at
		FROM flow_nodes
		WHERE run_id = ?
		ORDER BY wave_index ASC, COALESCE(completed_order, 9223372036854775807) ASC, id ASC;`,
		runID,
	)
	if err != nil {
		return RunView{}, fmt.Errorf("flow: query flow_nodes for %s: %w", runID, err)
	}
	for rows.Next() {
		var nv NodeView
		var projID, repoPath, wtPath, workerSID, errSum sql.NullString
		var compOrder sql.NullInt64
		if serr := rows.Scan(
			&nv.ID, &nv.RunID, &nv.WaveIndex, &nv.Kind, &projID, &repoPath, &wtPath, &nv.LockClass,
			&nv.Title, &nv.PromptSpec, &workerSID, &nv.Status, &nv.ResolutionState,
			&nv.ConsecutiveGateFailures, &compOrder, &errSum, &nv.UpdatedAt,
		); serr != nil {
			cerr := rows.Close()
			return RunView{}, errors.Join(fmt.Errorf("flow: scan flow_node: %w", serr), cerr)
		}
		if projID.Valid {
			v := projID.String
			nv.ProjectID = &v
		}
		if repoPath.Valid {
			nv.RepoPath = repoPath.String
		}
		if wtPath.Valid {
			nv.WorktreePath = wtPath.String
		}
		if workerSID.Valid {
			v := workerSID.String
			nv.WorkerSessionID = &v
		}
		if compOrder.Valid {
			v := compOrder.Int64
			nv.CompletedOrder = &v
		}
		if errSum.Valid {
			nv.ErrorSummary = errSum.String
		}
		rv.Nodes = append(rv.Nodes, nv)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return RunView{}, errors.Join(fmt.Errorf("flow: iterate flow_nodes: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return RunView{}, fmt.Errorf("flow: close flow_nodes rows: %w", cerr)
	}

	erows, err := e.store.Reader().QueryContext(ctx,
		`SELECT from_node_id, to_node_id FROM flow_edges WHERE run_id = ? ORDER BY from_node_id, to_node_id;`,
		runID,
	)
	if err != nil {
		return RunView{}, fmt.Errorf("flow: query flow_edges: %w", err)
	}
	for erows.Next() {
		var es EdgeSpec
		if serr := erows.Scan(&es.From, &es.To); serr != nil {
			cerr := erows.Close()
			return RunView{}, errors.Join(fmt.Errorf("flow: scan flow_edge: %w", serr), cerr)
		}
		rv.Edges = append(rv.Edges, es)
	}
	if rerr := erows.Err(); rerr != nil {
		cerr := erows.Close()
		return RunView{}, errors.Join(fmt.Errorf("flow: iterate flow_edges: %w", rerr), cerr)
	}
	if cerr := erows.Close(); cerr != nil {
		return RunView{}, fmt.Errorf("flow: close flow_edges rows: %w", cerr)
	}
	return rv, nil
}

// ExecuteRun schedules all DAG nodes respecting dependency edges, running independent nodes
// in the same wave concurrently and keeping ACP worker occupancy at 0 during exec nodes.
func (e *FlowEngine) ExecuteRun(ctx context.Context, runID string) (RunView, error) {
	rv, err := e.GetRun(ctx, runID)
	if err != nil {
		return RunView{}, err
	}

	runCtx, runCancel := context.WithCancel(ctx)
	ar := &activeRun{
		cancel: runCancel,
		done:   make(chan struct{}),
		nodes:  make(map[string]NodeSpec, len(rv.Nodes)),
	}
	for _, nv := range rv.Nodes {
		e.mu.Lock()
		spec, ok := e.nodeMeta[nodeMetaKey(runID, nv.ID)]
		e.mu.Unlock()
		if !ok {
			spec = NodeSpec{
				ID:         nv.ID,
				Kind:       nv.Kind,
				RepoPath:   nv.RepoPath,
				LockClass:  nv.LockClass,
				Title:      nv.Title,
				PromptSpec: nv.PromptSpec,
			}
			if nv.ProjectID != nil {
				spec.ProjectID = *nv.ProjectID
			}
		}
		ar.nodes[nv.ID] = spec
	}

	e.mu.Lock()
	e.activeRuns[runID] = ar
	e.mu.Unlock()
	defer func() {
		runCancel()
		e.mu.Lock()
		delete(e.activeRuns, runID)
		e.mu.Unlock()
		close(ar.done)
	}()

	if _, err := e.store.Writer().ExecContext(runCtx,
		`UPDATE flow_runs SET status = 'running' WHERE id = ?;`, runID,
	); err != nil {
		return RunView{}, fmt.Errorf("flow: mark run running: %w", err)
	}

	dependents := make(map[string][]string, len(rv.Nodes))
	remainingDeps := make(map[string]int, len(rv.Nodes))
	waveOf := make(map[string]int, len(rv.Nodes))
	for _, nv := range rv.Nodes {
		remainingDeps[nv.ID] = 0
		waveOf[nv.ID] = nv.WaveIndex
	}
	for _, edge := range rv.Edges {
		dependents[edge.From] = append(dependents[edge.From], edge.To)
		remainingDeps[edge.To]++
	}

	var completedSeq atomic.Int64
	// Seed completedSeq from any previously completed nodes.
	var maxOrder sql.NullInt64
	if qerr := e.store.Reader().QueryRowContext(runCtx,
		`SELECT MAX(completed_order) FROM flow_nodes WHERE run_id = ?;`, runID,
	).Scan(&maxOrder); qerr == nil && maxOrder.Valid {
		completedSeq.Store(maxOrder.Int64)
	}

	type nodeDone struct {
		id     string
		status string
		err    error
	}
	doneCh := make(chan nodeDone, len(rv.Nodes))
	var schedMu sync.Mutex
	inFlight := 0
	var anyFailed bool
	var firstErr error
	var maxWave atomic.Int64
	maxWave.Store(1)

	launch := func(nodeID string) {
		inFlight++
		if int64(waveOf[nodeID]) > maxWave.Load() {
			maxWave.Store(int64(waveOf[nodeID]))
			if _, err := e.store.Writer().ExecContext(context.Background(),
				`UPDATE flow_runs SET current_wave = ? WHERE id = ?;`, waveOf[nodeID], runID,
			); err != nil {
				return
			}
		}
		ar.mu.Lock()
		spec := ar.nodes[nodeID]
		ar.mu.Unlock()
		go func() {
			st, nerr := e.executeNode(runCtx, runID, spec, &completedSeq)
			doneCh <- nodeDone{id: nodeID, status: st, err: nerr}
		}()
	}

	schedMu.Lock()
	// Treat pre-skipped nodes as already satisfied so ExecuteRun never re-executes them.
	preSkipped := make(map[string]bool)
	for _, nv := range rv.Nodes {
		if nv.Status == "skipped" {
			preSkipped[nv.ID] = true
		}
	}
	changed := true
	for changed {
		changed = false
		for _, nv := range rv.Nodes {
			if rem, ok := remainingDeps[nv.ID]; ok && preSkipped[nv.ID] && rem == 0 {
				delete(remainingDeps, nv.ID)
				for _, nxt := range dependents[nv.ID] {
					remainingDeps[nxt]--
				}
				changed = true
			}
		}
	}
	for _, nv := range rv.Nodes {
		if preSkipped[nv.ID] {
			continue
		}
		if rem, ok := remainingDeps[nv.ID]; ok && rem == 0 {
			launch(nv.ID)
		}
	}
	schedMu.Unlock()

	for inFlight > 0 {
		res := <-doneCh
		schedMu.Lock()
		inFlight--
		if res.status == "done" || res.status == "skipped" {
			for _, nxt := range dependents[res.id] {
				remainingDeps[nxt]--
				if remainingDeps[nxt] == 0 && runCtx.Err() == nil {
					launch(nxt)
				}
			}
		} else {
			anyFailed = true
			if firstErr == nil {
				firstErr = res.err
			}
		}
		schedMu.Unlock()
	}

	nowUnix := e.clock.Now().Unix()
	finalStatus := "completed"
	if anyFailed || runCtx.Err() != nil {
		finalStatus = "failed"
		if runCtx.Err() != nil && firstErr == nil {
			firstErr = runCtx.Err()
		}
	}
	if _, err := e.store.Writer().ExecContext(context.Background(),
		`UPDATE flow_runs SET status = ?, finished_at = ? WHERE id = ?;`,
		finalStatus, nowUnix, runID,
	); err != nil {
		return RunView{}, fmt.Errorf("flow: finalize flow_run: %w", err)
	}

	// Spec: when parent run reaches "completed", remaining unresolved failed/skipped nodes
	// transition to "auto_dismissed" and clear matching outbox_notifications.
	if finalStatus == "completed" {
		if err := e.autoDismissRunNodes(context.Background(), runID, nowUnix); err != nil {
			return RunView{}, err
		}
	}

	out, gerr := e.GetRun(context.Background(), runID)
	if gerr != nil {
		return RunView{}, gerr
	}
	return out, firstErr
}

func (e *FlowEngine) executeNode(ctx context.Context, runID string, spec NodeSpec, completedSeq *atomic.Int64) (string, error) {
	nowUnix := e.clock.Now().Unix()
	if _, err := e.store.Writer().ExecContext(context.Background(),
		`UPDATE flow_nodes SET status = 'running', updated_at = ? WHERE id = ? AND run_id = ?;`,
		nowUnix, spec.ID, runID,
	); err != nil {
		return "failed", fmt.Errorf("flow: mark node %s running: %w", spec.ID, err)
	}

	switch spec.Kind {
	case NodeKindAgent:
		wtPath := ""
		if spec.RepoPath != "" && e.worktreesRoot != "" {
			proj := spec.ProjectID
			if proj == "" {
				proj = "default"
			}
			wt, werr := e.allocateNodeWorktree(ctx, spec.RepoPath, proj, runID, spec.ID)
			if werr != nil {
				e.recordNodeFailure(context.Background(), runID, spec.ID, "failed", werr.Error(), false)
				return "failed", werr
			}
			wtPath = wt
			if _, err := e.store.Writer().ExecContext(context.Background(),
				`UPDATE flow_nodes SET worktree_path = ?, updated_at = ? WHERE id = ? AND run_id = ?;`,
				wtPath, e.clock.Now().Unix(), spec.ID, runID,
			); err != nil {
				return "failed", err
			}
		}
		if e.agents == nil {
			e.markNodeDone(context.Background(), runID, spec.ID, completedSeq)
			return "done", nil
		}
		res, aerr := e.agents.RunAgentNode(ctx, AgentNodeRequest{
			RunID:        runID,
			NodeID:       spec.ID,
			ProjectID:    spec.ProjectID,
			WorktreePath: wtPath,
			SessionID:    flowExecSessionID(runID, spec.ID),
			Prompt:       spec.PromptSpec,
		})
		if aerr != nil || res.Failed {
			msg := res.Error
			if msg == "" && aerr != nil {
				msg = aerr.Error()
			}
			e.recordNodeFailure(context.Background(), runID, spec.ID, "failed", msg, true)
			if aerr == nil {
				aerr = errors.New(msg)
			}
			return "failed", aerr
		}
		e.markNodeDone(context.Background(), runID, spec.ID, completedSeq)
		return "done", nil

	case NodeKindExec:
		if e.backend == nil {
			err := errors.New("flow: no ExecutionBackend configured for exec node")
			e.recordNodeFailure(context.Background(), runID, spec.ID, "infra_error", err.Error(), false)
			return "infra_error", err
		}
		out, berr := e.backend.SubmitOrRun(ctx, gate.ExecRequest{
			JobID:        ulid.Make().String(),
			SessionID:    flowExecSessionID(runID, spec.ID),
			Cmd:          spec.PromptSpec,
			WorktreePath: spec.RepoPath,
			Backend:      spec.Backend,
			LockClass:    spec.LockClass,
			Kind:         "flow",
		})
		if berr != nil && out.Status == "" {
			e.recordNodeFailure(context.Background(), runID, spec.ID, "infra_error", berr.Error(), false)
			return "infra_error", berr
		}
		switch out.Status {
		case gate.ExecStatusPassed:
			e.markNodeDone(context.Background(), runID, spec.ID, completedSeq)
			return "done", nil
		case gate.ExecStatusInfraError:
			e.recordNodeFailure(context.Background(), runID, spec.ID, "infra_error", out.InfraReason, false)
			return "infra_error", fmt.Errorf("flow: exec node %s infra_error: %s", spec.ID, out.InfraReason)
		case gate.ExecStatusCanceled:
			e.recordNodeFailure(context.Background(), runID, spec.ID, "canceled", "canceled", false)
			return "canceled", context.Canceled
		default:
			msg := strings.TrimSpace(out.Stderr + "\n" + out.Output)
			if msg == "" {
				msg = fmt.Sprintf("exit %d", out.ExitCode)
			}
			strikes := e.recordNodeFailure(context.Background(), runID, spec.ID, "failed", msg, true)
			if e.autoRepair && strikes < 3 && e.agents != nil && ctx.Err() == nil {
				repRes, rerr := e.agents.RunAgentNode(ctx, AgentNodeRequest{
					RunID:        runID,
					NodeID:       spec.ID + "-repair",
					ProjectID:    spec.ProjectID,
					WorktreePath: spec.RepoPath,
					SessionID:    flowExecSessionID(runID, spec.ID+"-repair"),
					Prompt:       fmt.Sprintf("Repair failed exec node %s (strike %d/3):\n%s", spec.ID, strikes, msg),
					Attempt:      strikes,
					ErrorExcerpt: msg,
					Strikes:      strikes,
				})
				if rerr == nil && !repRes.Failed {
					retryOut, retryErr := e.backend.SubmitOrRun(ctx, gate.ExecRequest{
						JobID:        ulid.Make().String(),
						SessionID:    flowExecSessionID(runID, spec.ID),
						Cmd:          spec.PromptSpec,
						WorktreePath: spec.RepoPath,
						Backend:      spec.Backend,
						LockClass:    spec.LockClass,
						Kind:         "flow",
					})
					if retryErr == nil && retryOut.Status == gate.ExecStatusPassed {
						e.markNodeSupersededDone(context.Background(), runID, spec.ID, completedSeq)
						return "done", nil
					}
				}
			}
			return "failed", fmt.Errorf("flow: exec node %s failed: %s", spec.ID, msg)
		}
	default:
		err := fmt.Errorf("%w: %q", ErrInvalidNodeSpec, spec.Kind)
		e.recordNodeFailure(context.Background(), runID, spec.ID, "failed", err.Error(), false)
		return "failed", err
	}
}

func (e *FlowEngine) allocateNodeWorktree(ctx context.Context, repoPath, projectID, runID, nodeID string) (string, error) {
	wtPath := filepath.Join(e.worktreesRoot, projectID, runID+"-"+nodeID)
	if _, err := os.Stat(wtPath); err == nil {
		return wtPath, nil
	}
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--git-common-dir")
	cmd.Dir = repoPath
	out, err := cmd.Output()
	if err != nil {
		if merr := os.MkdirAll(wtPath, 0o700); merr != nil {
			return "", merr
		}
		return wtPath, nil
	}
	common := strings.TrimSpace(string(out))
	if !filepath.IsAbs(common) {
		common = filepath.Join(repoPath, common)
	}
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o700); err != nil {
		return "", err
	}
	branch := "ace/flow-" + runID + "-" + nodeID
	if err := gitlock.WithRepoRefLock(ctx, filepath.Clean(common), func() error {
		add := exec.CommandContext(ctx, "git", "worktree", "add", "-b", branch, wtPath, "HEAD")
		add.Dir = repoPath
		if aout, aerr := add.CombinedOutput(); aerr != nil {
			return fmt.Errorf("flow: git worktree add %s: %w: %s", wtPath, aerr, strings.TrimSpace(string(aout)))
		}
		return nil
	}); err != nil {
		return "", err
	}
	return wtPath, nil
}

func (e *FlowEngine) markNodeDone(ctx context.Context, runID, nodeID string, completedSeq *atomic.Int64) {
	order := completedSeq.Add(1)
	nowUnix := e.clock.Now().Unix()
	if _, err := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes
		SET status = 'done', completed_order = ?, error_summary = NULL, updated_at = ?
		WHERE id = ? AND run_id = ?;`,
		order, nowUnix, nodeID, runID,
	); err != nil {
		return
	}
	if e.bus != nil {
		e.bus.Publish(notify.Event{
			Kind:      "flow_node_done",
			Summary:   fmt.Sprintf("flow %s node %s done (order=%d)", runID, nodeID, order),
			Payload:   nodeID,
			CreatedAt: nowUnix,
		})
	}
}

func (e *FlowEngine) markNodeSupersededDone(ctx context.Context, runID, nodeID string, completedSeq *atomic.Int64) {
	order := completedSeq.Add(1)
	nowUnix := e.clock.Now().Unix()
	if _, err := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes
		SET status = 'done', resolution_state = ?, completed_order = ?, error_summary = NULL, updated_at = ?
		WHERE id = ? AND run_id = ?;`,
		ResolutionSuperseded, order, nowUnix, nodeID, runID,
	); err != nil {
		return
	}
	e.resolveNodeOutbox(ctx, nodeID, nowUnix)
}

func (e *FlowEngine) recordNodeFailure(ctx context.Context, runID, nodeID, status, errMsg string, addStrike bool) int {
	nowUnix := e.clock.Now().Unix()
	if addStrike {
		if _, err := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes
			SET status = ?, resolution_state = ?, consecutive_gate_failures = consecutive_gate_failures + 1,
			    error_summary = ?, updated_at = ?
			WHERE id = ? AND run_id = ?;`,
			status, ResolutionUnresolved, errMsg, nowUnix, nodeID, runID,
		); err != nil {
			return 0
		}
	} else {
		if _, err := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes
			SET status = ?, resolution_state = ?, error_summary = ?, updated_at = ?
			WHERE id = ? AND run_id = ?;`,
			status, ResolutionUnresolved, errMsg, nowUnix, nodeID, runID,
		); err != nil {
			return 0
		}
	}
	var strikes int
	if err := e.store.Reader().QueryRowContext(ctx,
		`SELECT consecutive_gate_failures FROM flow_nodes WHERE id = ? AND run_id = ?;`,
		nodeID, runID,
	).Scan(&strikes); err != nil {
		strikes = 0
	}
	if e.outbox != nil && (status == "failed" || status == "infra_error") {
		payload, merr := json.Marshal(map[string]any{
			"run_id":  runID,
			"node_id": nodeID,
			"status":  status,
			"error":   errMsg,
		})
		if merr == nil {
			if _, _, err := e.outbox.Enqueue(ctx, notify.EnqueueParams{
				EventDedupKey:     fmt.Sprintf("flow_node:%s:%d:%s", nodeID, strikes, ulid.Make().String()),
				ExternalUpsertKey: "flow_node:" + nodeID,
				Tier:              1,
				PayloadJSON:       string(payload),
			}); err != nil {
				return strikes
			}
		}
	}
	return strikes
}

// CancelRun cancels all running nodes in runID and synchronously stops their ExecutionBackend
// jobs (killing child PGIDs and releasing offload leases before returning).
func (e *FlowEngine) CancelRun(ctx context.Context, runID string) error {
	e.mu.Lock()
	ar := e.activeRuns[runID]
	e.mu.Unlock()

	if ar != nil {
		ar.cancel()
	}
	if e.backend != nil {
		rows, err := e.store.Reader().QueryContext(ctx,
			`SELECT id FROM flow_nodes WHERE run_id = ?;`, runID,
		)
		if err != nil {
			return err
		}
		var nodeIDs []string
		for rows.Next() {
			var nid string
			if serr := rows.Scan(&nid); serr != nil {
				cerr := rows.Close()
				return errors.Join(serr, cerr)
			}
			nodeIDs = append(nodeIDs, nid)
		}
		if rerr := rows.Err(); rerr != nil {
			cerr := rows.Close()
			return errors.Join(rerr, cerr)
		}
		if cerr := rows.Close(); cerr != nil {
			return cerr
		}
		for _, nid := range nodeIDs {
			if err := e.backend.StopSession(ctx, flowExecSessionID(runID, nid)); err != nil {
				return err
			}
		}
	}
	if ar != nil {
		<-ar.done
	}
	return nil
}

// StopNode cancels one node's active ExecutionBackend jobs synchronously (PGID + lease cleanup).
func (e *FlowEngine) StopNode(ctx context.Context, runID, nodeID string) error {
	if e.backend != nil {
		if err := e.backend.StopSession(ctx, flowExecSessionID(runID, nodeID)); err != nil {
			return err
		}
	}
	nowUnix := e.clock.Now().Unix()
	if _, err := e.store.Writer().ExecContext(ctx,
		`UPDATE flow_nodes SET status = 'canceled', updated_at = ? WHERE id = ? AND run_id = ?;`,
		nowUnix, nodeID, runID,
	); err != nil {
		return err
	}
	return nil
}

// RetryNode retries a failed exec/agent node and transitions resolution_state to "superseded"
// (clearing outbox_notifications and calling NotificationSink.Resolve) when it succeeds.
func (e *FlowEngine) RetryNode(ctx context.Context, runID, nodeID string) (NodeView, error) {
	rv, err := e.GetRun(ctx, runID)
	if err != nil {
		return NodeView{}, err
	}
	var target *NodeView
	for i := range rv.Nodes {
		if rv.Nodes[i].ID == nodeID {
			target = &rv.Nodes[i]
			break
		}
	}
	if target == nil {
		return NodeView{}, fmt.Errorf("%w: %s", ErrFlowNodeNotFound, nodeID)
	}

	e.mu.Lock()
	spec, ok := e.nodeMeta[nodeMetaKey(runID, nodeID)]
	e.mu.Unlock()
	if !ok {
		spec = NodeSpec{
			ID:         target.ID,
			Kind:       target.Kind,
			RepoPath:   target.RepoPath,
			LockClass:  target.LockClass,
			Title:      target.Title,
			PromptSpec: target.PromptSpec,
		}
		if target.ProjectID != nil {
			spec.ProjectID = *target.ProjectID
		}
	}

	var seq atomic.Int64
	var maxOrder sql.NullInt64
	if qerr := e.store.Reader().QueryRowContext(ctx,
		`SELECT MAX(completed_order) FROM flow_nodes WHERE run_id = ?;`, runID,
	).Scan(&maxOrder); qerr == nil && maxOrder.Valid {
		seq.Store(maxOrder.Int64)
	}
	st, execErr := e.executeNode(ctx, runID, spec, &seq)
	if st == "done" {
		nowUnix := e.clock.Now().Unix()
		if _, uerr := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes SET resolution_state = ?, updated_at = ?
			WHERE id = ? AND run_id = ?;`,
			ResolutionSuperseded, nowUnix, nodeID, runID,
		); uerr != nil {
			return NodeView{}, uerr
		}
		e.resolveNodeOutbox(ctx, nodeID, nowUnix)
	}
	updated, gerr := e.GetRun(ctx, runID)
	if gerr != nil {
		return NodeView{}, gerr
	}
	for _, nv := range updated.Nodes {
		if nv.ID == nodeID {
			return nv, execErr
		}
	}
	return NodeView{}, fmt.Errorf("%w: %s", ErrFlowNodeNotFound, nodeID)
}

// AckNode marks a failed/unresolved node as "acked" and resolves its outbox notification.
func (e *FlowEngine) AckNode(ctx context.Context, runID, nodeID string) error {
	nowUnix := e.clock.Now().Unix()
	res, err := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes SET resolution_state = ?, updated_at = ?
		WHERE id = ? AND run_id = ?;`,
		ResolutionAcked, nowUnix, nodeID, runID,
	)
	if err != nil {
		return fmt.Errorf("flow: ack node %s: %w", nodeID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("flow: ack rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrFlowNodeNotFound, nodeID)
	}
	e.resolveNodeOutbox(ctx, nodeID, nowUnix)
	return nil
}

// SkipNode marks a node as skipped with a monotonic completed_order.
func (e *FlowEngine) SkipNode(ctx context.Context, runID, nodeID string) error {
	nowUnix := e.clock.Now().Unix()
	var maxOrder sql.NullInt64
	if err := e.store.Reader().QueryRowContext(ctx,
		`SELECT MAX(completed_order) FROM flow_nodes WHERE run_id = ?;`, runID,
	).Scan(&maxOrder); err != nil {
		return fmt.Errorf("flow: max completed_order: %w", err)
	}
	nextOrder := int64(1)
	if maxOrder.Valid {
		nextOrder = maxOrder.Int64 + 1
	}
	res, err := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes SET status = 'skipped', completed_order = ?, updated_at = ?
		WHERE id = ? AND run_id = ?;`,
		nextOrder, nowUnix, nodeID, runID,
	)
	if err != nil {
		return fmt.Errorf("flow: skip node %s: %w", nodeID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrFlowNodeNotFound, nodeID)
	}
	return nil
}

// SweepExpiredNodes transitions unresolved failed/infra_error/skipped nodes whose age
// (clock.Now().Unix() - updated_at) >= 86400s to "auto_dismissed" and resolves matching
// outbox_notifications and NotificationSinks.
func (e *FlowEngine) SweepExpiredNodes(ctx context.Context) ([]string, error) {
	nowUnix := e.clock.Now().Unix()
	cutoff := nowUnix - AutoDismissAfterSec
	rows, err := e.store.Reader().QueryContext(ctx, `
		SELECT id FROM flow_nodes
		WHERE resolution_state = ? AND status IN ('failed', 'infra_error', 'skipped')
		  AND updated_at <= ?
		ORDER BY id ASC;`,
		ResolutionUnresolved, cutoff,
	)
	if err != nil {
		return nil, fmt.Errorf("flow: query expired unresolved nodes: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if serr := rows.Scan(&id); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("flow: scan expired node id: %w", serr), cerr)
		}
		ids = append(ids, id)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("flow: iterate expired node ids: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("flow: close expired node rows: %w", cerr)
	}

	for _, id := range ids {
		if _, err := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes SET resolution_state = ?, updated_at = ?
			WHERE id = ? AND resolution_state = ?;`,
			ResolutionAutoDismissed, nowUnix, id, ResolutionUnresolved,
		); err != nil {
			return ids, fmt.Errorf("flow: auto-dismiss node %s: %w", id, err)
		}
		e.resolveNodeOutbox(ctx, id, nowUnix)
	}
	return ids, nil
}

func (e *FlowEngine) autoDismissRunNodes(ctx context.Context, runID string, nowUnix int64) error {
	rows, err := e.store.Reader().QueryContext(ctx, `
		SELECT id FROM flow_nodes
		WHERE run_id = ? AND resolution_state = ? AND status IN ('failed', 'infra_error', 'skipped')
		ORDER BY id ASC;`,
		runID, ResolutionUnresolved,
	)
	if err != nil {
		return fmt.Errorf("flow: query run nodes to auto-dismiss: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if serr := rows.Scan(&id); serr != nil {
			cerr := rows.Close()
			return errors.Join(serr, cerr)
		}
		ids = append(ids, id)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return errors.Join(rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return cerr
	}
	for _, id := range ids {
		if _, err := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes SET resolution_state = ?, updated_at = ?
			WHERE id = ? AND run_id = ?;`,
			ResolutionAutoDismissed, nowUnix, id, runID,
		); err != nil {
			return err
		}
		e.resolveNodeOutbox(ctx, id, nowUnix)
	}
	return nil
}

func (e *FlowEngine) resolveNodeOutbox(ctx context.Context, nodeID string, nowUnix int64) {
	key := "flow_node:" + nodeID
	if e.outbox != nil {
		if _, err := e.outbox.Resolve(ctx, key); err != nil {
			return
		}
		return
	}
	if _, err := e.store.Writer().ExecContext(ctx,
		`UPDATE outbox_notifications SET resolved_at = ? WHERE external_upsert_key = ? AND resolved_at IS NULL;`,
		nowUnix, key,
	); err != nil {
		return
	}
}

func nullableStr(s *string) sql.NullString {
	if s == nil || *s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: *s, Valid: true}
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
