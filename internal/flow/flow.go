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
	ErrFlowCycleDetected     = errors.New("flow: cycle detected in DAG")
	ErrFlowRunNotFound       = errors.New("flow: run not found")
	ErrFlowNodeNotFound      = errors.New("flow: node not found")
	ErrInvalidNodeSpec       = errors.New("flow: invalid node specification")
	ErrNodeNotSteerable      = errors.New("flow: node is not a running agent node")
	ErrFlowRunAlreadyRunning = errors.New("flow: run already executing")
	ErrInvalidNodeState      = errors.New("flow: invalid node state transition")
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
	// AfterTurn, when non-nil, is invoked by ACPAgentNodeRunner right after RunTurn
	// succeeds and BEFORE StopSession releases the ACP worker (for checkpoint capture).
	AfterTurn func(ctx context.Context, res AgentNodeResult) error
}

// AgentNodeResult captures the outcome of an agent node turn.
type AgentNodeResult struct {
	SessionID string
	Summary   string
	Failed    bool
	Error     string
}

// AgentNodeRunner executes, steers, and stops agent nodes while releasing ACP worker slots cleanly.
type AgentNodeRunner interface {
	RunAgentNode(ctx context.Context, req AgentNodeRequest) (AgentNodeResult, error)
	SteerAgentNode(ctx context.Context, sessionID, text string) (acp.DeliveryResult, error)
	StopAgentNode(ctx context.Context, sessionID string) error
	ActiveWorkerCount() int
}

// ACPAgentNodeRunner adapts acp.WorkerManager so every agent node captures checkpoints via
// AfterTurn and immediately releases its ACP worker slot via StopSession before returning.
type ACPAgentNodeRunner struct {
	Manager *acp.WorkerManager
	Build   func(req AgentNodeRequest) acp.SessionConfig
}

// RunAgentNode executes one ACP turn, runs optional req.AfterTurn before teardown,
// and releases the worker slot via StopSession (joining any teardown error).
func (r *ACPAgentNodeRunner) RunAgentNode(ctx context.Context, req AgentNodeRequest) (out AgentNodeResult, retErr error) {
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
		if serr := r.Manager.StopSession(context.Background(), scfg.SessionID); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
			retErr = errors.Join(retErr, fmt.Errorf("flow: stop agent session %s: %w", scfg.SessionID, serr))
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
	out = AgentNodeResult{SessionID: scfg.SessionID, Summary: tr.AssistantText}
	if req.AfterTurn != nil {
		if aerr := req.AfterTurn(ctx, out); aerr != nil {
			out.Failed = true
			out.Error = aerr.Error()
			return out, aerr
		}
	}
	return out, nil
}

// SteerAgentNode delegates mid-turn steering (or prompt_queue fallback) to acp.WorkerManager.Steer.
func (r *ACPAgentNodeRunner) SteerAgentNode(ctx context.Context, sessionID, text string) (acp.DeliveryResult, error) {
	if r.Manager == nil {
		return acp.DeliveryResult{}, errors.New("flow: ACPAgentNodeRunner requires Manager")
	}
	return r.Manager.Steer(ctx, sessionID, text)
}

// StopAgentNode stops an active agent session via acp.WorkerManager.StopSession.
func (r *ACPAgentNodeRunner) StopAgentNode(ctx context.Context, sessionID string) error {
	if r.Manager == nil {
		return errors.New("flow: ACPAgentNodeRunner requires Manager")
	}
	return r.Manager.StopSession(ctx, sessionID)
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
	Backend                 string
	ResourceLock            string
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

func validateSafeToken(field, val string) error {
	if val == "" || strings.TrimSpace(val) != val {
		return fmt.Errorf("%w: invalid %s %q", ErrInvalidNodeSpec, field, val)
	}
	if val == "." || val == ".." || strings.Contains(val, "..") || strings.ContainsAny(val, `/\`) {
		return fmt.Errorf("%w: unsafe path token in %s %q", ErrInvalidNodeSpec, field, val)
	}
	for i := 0; i < len(val); i++ {
		if val[i] < 0x20 || val[i] == 0x7f {
			return fmt.Errorf("%w: control byte in %s %q", ErrInvalidNodeSpec, field, val)
		}
	}
	return nil
}

// ComputeTopologicalWaves validates the graph using Kahn's algorithm, rejecting cycles
// (self-loops, 2-node, multi-node) with ErrFlowCycleDetected and assigning 1-based wave_index.
func ComputeTopologicalWaves(nodes []NodeSpec, extraEdges []EdgeSpec) (waves map[string]int, totalWaves int, order []string, normalizedEdges []EdgeSpec, err error) {
	if len(nodes) == 0 {
		return nil, 0, nil, nil, fmt.Errorf("%w: flow run must define at least one node", ErrInvalidNodeSpec)
	}
	nodeSet := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		if verr := validateSafeToken("node id", n.ID); verr != nil {
			return nil, 0, nil, nil, verr
		}
		if n.ProjectID != "" {
			if verr := validateSafeToken("project id", n.ProjectID); verr != nil {
				return nil, 0, nil, nil, verr
			}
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
	cancel      context.CancelFunc
	canceled    atomic.Bool
	done        chan struct{}
	mu          sync.Mutex
	nodes       map[string]NodeSpec
	nodeCancels map[string]context.CancelFunc
	nodeDone    map[string]chan struct{}
	stopped     map[string]bool
	skipped     map[string]bool
	nodeWT      map[string]string
	edges       []EdgeSpec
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

	mu            sync.Mutex
	activeRuns    map[string]*activeRun
	nodeMeta      map[string]NodeSpec // keyed by runID+"\x00"+nodeID for fast lookup
	resourceLocks map[string]chan struct{}
}

// NewFlowEngine constructs a FlowEngine backed by store.
func NewFlowEngine(store *db.Store, opts ...EngineOption) (*FlowEngine, error) {
	if store == nil {
		return nil, errors.New("flow: nil db store")
	}
	// Preserve execution backend metadata across restarts without altering 0001_v5_core.sql tables.
	if _, err := store.Writer().ExecContext(context.Background(), `
		CREATE TABLE IF NOT EXISTS flow_node_meta (
			run_id  TEXT NOT NULL REFERENCES flow_runs(id) ON DELETE CASCADE,
			node_id TEXT NOT NULL REFERENCES flow_nodes(id) ON DELETE CASCADE,
			backend TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (run_id, node_id)
		);`); err != nil {
		return nil, fmt.Errorf("flow: ensure flow_node_meta table: %w", err)
	}
	e := &FlowEngine{
		store:         store,
		clock:         config.RealClock{},
		activeRuns:    make(map[string]*activeRun),
		nodeMeta:      make(map[string]NodeSpec),
		resourceLocks: make(map[string]chan struct{}),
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

func (e *FlowEngine) resourceLockChan(name string) chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	ch, ok := e.resourceLocks[name]
	if !ok {
		ch = make(chan struct{}, 1)
		e.resourceLocks[name] = ch
	}
	return ch
}

// CreateRun validates the DAG via Kahn's algorithm and persists flow_runs, flow_nodes,
// flow_edges, and flow_node_meta.
func (e *FlowEngine) CreateRun(ctx context.Context, spec RunSpec) (out RunView, retErr error) {
	waves, totalWaves, _, edges, err := ComputeTopologicalWaves(spec.Nodes, spec.Edges)
	if err != nil {
		return RunView{}, err
	}
	runID := spec.ID
	if strings.TrimSpace(runID) == "" {
		runID = ulid.Make().String()
	} else if verr := validateSafeToken("run id", runID); verr != nil {
		return RunView{}, verr
	}
	if spec.PrimaryProjectID != nil && *spec.PrimaryProjectID != "" {
		if verr := validateSafeToken("primary project id", *spec.PrimaryProjectID); verr != nil {
			return RunView{}, verr
		}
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
				retErr = errors.Join(retErr, fmt.Errorf("flow: rollback CreateRun tx: %w", rerr))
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
		if _, err := tx.ExecContext(ctx, `
			INSERT OR REPLACE INTO flow_node_meta(run_id, node_id, backend) VALUES (?, ?, ?);`,
			runID, n.ID, n.Backend,
		); err != nil {
			return RunView{}, fmt.Errorf("flow: insert flow_node_meta %s: %w", n.ID, err)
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

// GetRun retrieves a flow run with all nodes ordered in 2 zones
// (completed_order IS NOT NULL ordered by completed_order ASC, then completed_order IS NULL
// ordered by wave_index ASC, id ASC) and edges.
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
		SELECT n.id, n.run_id, n.wave_index, n.node_kind, n.project_id, n.repo_path, n.worktree_path,
		       n.lock_class, COALESCE(m.backend, ''), n.resource_lock, n.title, n.prompt_spec,
		       n.worker_session_id, n.status, n.resolution_state, n.consecutive_gate_failures,
		       n.completed_order, n.error_summary, n.updated_at
		FROM flow_nodes n
		LEFT JOIN flow_node_meta m ON m.run_id = n.run_id AND m.node_id = n.id
		WHERE n.run_id = ?
		ORDER BY CASE WHEN n.completed_order IS NULL THEN 1 ELSE 0 END ASC,
		         n.completed_order ASC,
		         n.wave_index ASC,
		         n.id ASC;`,
		runID,
	)
	if err != nil {
		return RunView{}, fmt.Errorf("flow: query flow_nodes for %s: %w", runID, err)
	}
	for rows.Next() {
		var nv NodeView
		var projID, repoPath, wtPath, resLock, workerSID, errSum sql.NullString
		var compOrder sql.NullInt64
		if serr := rows.Scan(
			&nv.ID, &nv.RunID, &nv.WaveIndex, &nv.Kind, &projID, &repoPath, &wtPath,
			&nv.LockClass, &nv.Backend, &resLock, &nv.Title, &nv.PromptSpec,
			&workerSID, &nv.Status, &nv.ResolutionState, &nv.ConsecutiveGateFailures,
			&compOrder, &errSum, &nv.UpdatedAt,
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
		if resLock.Valid {
			nv.ResourceLock = resLock.String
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

func (e *FlowEngine) checkNodeExists(ctx context.Context, runID, nodeID string) (NodeView, error) {
	rv, err := e.GetRun(ctx, runID)
	if err != nil {
		return NodeView{}, err
	}
	for _, nv := range rv.Nodes {
		if nv.ID == nodeID {
			return nv, nil
		}
	}
	return NodeView{}, fmt.Errorf("%w: %s", ErrFlowNodeNotFound, nodeID)
}

func nodeSpecFromView(nv NodeView) NodeSpec {
	spec := NodeSpec{
		ID:           nv.ID,
		Kind:         nv.Kind,
		RepoPath:     nv.RepoPath,
		LockClass:    nv.LockClass,
		Backend:      nv.Backend,
		ResourceLock: nv.ResourceLock,
		Title:        nv.Title,
		PromptSpec:   nv.PromptSpec,
	}
	if nv.ProjectID != nil {
		spec.ProjectID = *nv.ProjectID
	}
	return spec
}

// RecoverInterruptedRuns reconciles orphaned status='running' flow_nodes and flow_runs
// left behind by a daemon crash/restart (skipping runs actively executing in this process).
func (e *FlowEngine) RecoverInterruptedRuns(ctx context.Context) (recoveredRuns int, recoveredNodes int, retErr error) {
	e.mu.Lock()
	activeSet := make(map[string]bool, len(e.activeRuns))
	for id := range e.activeRuns {
		activeSet[id] = true
	}
	e.mu.Unlock()

	nowUnix := e.clock.Now().Unix()
	tx, err := e.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("flow: begin RecoverInterruptedRuns tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, fmt.Errorf("flow: rollback recover tx: %w", rerr))
			}
		}
	}()

	nrows, err := tx.QueryContext(ctx, `SELECT id, run_id FROM flow_nodes WHERE status = 'running';`)
	if err != nil {
		return 0, 0, fmt.Errorf("flow: query running flow_nodes: %w", err)
	}
	type nodeRef struct{ id, runID string }
	var orphanNodes []nodeRef
	for nrows.Next() {
		var nr nodeRef
		if serr := nrows.Scan(&nr.id, &nr.runID); serr != nil {
			cerr := nrows.Close()
			return 0, 0, errors.Join(serr, cerr)
		}
		if !activeSet[nr.runID] {
			orphanNodes = append(orphanNodes, nr)
		}
	}
	if rerr := nrows.Err(); rerr != nil {
		cerr := nrows.Close()
		return 0, 0, errors.Join(rerr, cerr)
	}
	if cerr := nrows.Close(); cerr != nil {
		return 0, 0, cerr
	}

	rrows, err := tx.QueryContext(ctx, `SELECT id FROM flow_runs WHERE status = 'running';`)
	if err != nil {
		return 0, 0, fmt.Errorf("flow: query running flow_runs: %w", err)
	}
	var orphanRuns []string
	for rrows.Next() {
		var id string
		if serr := rrows.Scan(&id); serr != nil {
			cerr := rrows.Close()
			return 0, 0, errors.Join(serr, cerr)
		}
		if !activeSet[id] {
			orphanRuns = append(orphanRuns, id)
		}
	}
	if rerr := rrows.Err(); rerr != nil {
		cerr := rrows.Close()
		return 0, 0, errors.Join(rerr, cerr)
	}
	if cerr := rrows.Close(); cerr != nil {
		return 0, 0, cerr
	}

	for _, nr := range orphanNodes {
		res, uerr := tx.ExecContext(ctx, `
			UPDATE flow_nodes
			SET status = 'infra_error', resolution_state = ?, error_summary = 'interrupted by daemon restart', updated_at = ?
			WHERE id = ? AND run_id = ? AND status = 'running';`,
			ResolutionUnresolved, nowUnix, nr.id, nr.runID,
		)
		if uerr != nil {
			return 0, 0, fmt.Errorf("flow: recover node %s: %w", nr.id, uerr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return 0, 0, aerr
		}
		recoveredNodes += int(n)
	}
	for _, rid := range orphanRuns {
		res, uerr := tx.ExecContext(ctx, `
			UPDATE flow_runs SET status = 'failed', finished_at = ?
			WHERE id = ? AND status = 'running';`,
			nowUnix, rid,
		)
		if uerr != nil {
			return 0, 0, fmt.Errorf("flow: recover run %s: %w", rid, uerr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return 0, 0, aerr
		}
		recoveredRuns += int(n)
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("flow: commit RecoverInterruptedRuns tx: %w", err)
	}
	committed = true
	return recoveredRuns, recoveredNodes, nil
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
		cancel:      runCancel,
		done:        make(chan struct{}),
		nodes:       make(map[string]NodeSpec, len(rv.Nodes)),
		nodeCancels: make(map[string]context.CancelFunc),
		nodeDone:    make(map[string]chan struct{}),
		stopped:     make(map[string]bool),
		skipped:     make(map[string]bool),
		nodeWT:      make(map[string]string),
		edges:       append([]EdgeSpec(nil), rv.Edges...),
	}
	for _, nv := range rv.Nodes {
		e.mu.Lock()
		spec, ok := e.nodeMeta[nodeMetaKey(runID, nv.ID)]
		e.mu.Unlock()
		if !ok {
			spec = nodeSpecFromView(nv)
		} else {
			if spec.Backend == "" && nv.Backend != "" {
				spec.Backend = nv.Backend
			}
			if spec.ResourceLock == "" && nv.ResourceLock != "" {
				spec.ResourceLock = nv.ResourceLock
			}
		}
		ar.nodes[nv.ID] = spec
		if nv.WorktreePath != "" {
			ar.nodeWT[nv.ID] = nv.WorktreePath
		}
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
		e.mu.Lock()
		delete(e.activeRuns, runID)
		e.mu.Unlock()
		close(ar.done)
	}()

	if _, err := e.store.Writer().ExecContext(runCtx,
		`UPDATE flow_runs SET status = 'running', finished_at = NULL WHERE id = ?;`, runID,
	); err != nil {
		return RunView{}, fmt.Errorf("flow: mark run running: %w", err)
	}

	dependents := make(map[string][]string, len(rv.Nodes))
	remainingDeps := make(map[string]int, len(rv.Nodes))
	waveOf := make(map[string]int, len(rv.Nodes))
	statusOf := make(map[string]string, len(rv.Nodes))
	for _, nv := range rv.Nodes {
		remainingDeps[nv.ID] = 0
		waveOf[nv.ID] = nv.WaveIndex
		statusOf[nv.ID] = nv.Status
	}
	for _, edge := range rv.Edges {
		dependents[edge.From] = append(dependents[edge.From], edge.To)
		remainingDeps[edge.To]++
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

	preSatisfied := make(map[string]bool)
	for _, nv := range rv.Nodes {
		if nv.Status == "done" || nv.Status == "skipped" {
			preSatisfied[nv.ID] = true
		}
	}
	changed := true
	for changed {
		changed = false
		for _, nv := range rv.Nodes {
			if rem, ok := remainingDeps[nv.ID]; ok && preSatisfied[nv.ID] && rem == 0 {
				delete(remainingDeps, nv.ID)
				for _, nxt := range dependents[nv.ID] {
					remainingDeps[nxt]--
				}
				changed = true
			}
		}
	}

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
			if preSatisfied[nodeID] || st == "done" || st == "skipped" || isSkipped {
				if isSkipped && st != "done" && st != "skipped" {
					if serr := e.ensureNodeSkippedDB(context.Background(), runID, nodeID); serr != nil {
						anyFailed = true
						if firstErr == nil {
							firstErr = serr
						}
						return
					}
					statusOf[nodeID] = "skipped"
				}
				delete(remainingDeps, nodeID)
				for _, nxt := range dependents[nodeID] {
					remainingDeps[nxt]--
					if remainingDeps[nxt] == 0 && runCtx.Err() == nil && !ar.canceled.Load() {
						queue = append(queue, nxt)
					}
				}
				continue
			}
			if isStopped || st == "canceled" || runCtx.Err() != nil || ar.canceled.Load() {
				continue
			}
			if int64(waveOf[nodeID]) > maxWave.Load() {
				if _, err := e.store.Writer().ExecContext(context.Background(),
					`UPDATE flow_runs SET current_wave = ? WHERE id = ?;`, waveOf[nodeID], runID,
				); err != nil {
					anyFailed = true
					if firstErr == nil {
						firstErr = fmt.Errorf("flow: update current_wave: %w", err)
					}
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
				doneCh <- nodeDone{id: id, status: resStatus, err: nerr}
			}(nodeID, spec, nodeCtx, nodeCancel, ndone)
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

	for inFlight > 0 {
		res := <-doneCh
		schedMu.Lock()
		inFlight--
		ar.mu.Lock()
		isSkipped := ar.skipped[res.id]
		ar.mu.Unlock()
		if res.status != "done" && isSkipped {
			if serr := e.ensureNodeSkippedDB(context.Background(), runID, res.id); serr != nil {
				anyFailed = true
				if firstErr == nil {
					firstErr = serr
				}
				schedMu.Unlock()
				continue
			}
			res.status = "skipped"
		}
		statusOf[res.id] = res.status
		if res.status == "done" || res.status == "skipped" {
			delete(remainingDeps, res.id)
			var ready []string
			for _, nxt := range dependents[res.id] {
				remainingDeps[nxt]--
				if remainingDeps[nxt] == 0 && runCtx.Err() == nil && !ar.canceled.Load() {
					ready = append(ready, nxt)
				}
			}
			if len(ready) > 0 {
				launchOrPropagate(ready...)
			}
		} else {
			anyFailed = true
			if firstErr == nil {
				firstErr = res.err
			}
		}
		schedMu.Unlock()
	}

	// Ensure unsatisfied nodes (e.g. previously failed/canceled blocking dependents) fail the run cleanly.
	var unsatisfiedIDs []string
	for id, st := range statusOf {
		if st != "done" && st != "skipped" {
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

func (e *FlowEngine) resolveExecWorktree(ctx context.Context, ar *activeRun, runID string, spec NodeSpec) string {
	rv, err := e.GetRun(ctx, runID)
	if err != nil {
		return spec.RepoPath
	}
	byID := make(map[string]NodeView, len(rv.Nodes))
	parents := make(map[string][]string, len(rv.Edges))
	for _, nv := range rv.Nodes {
		byID[nv.ID] = nv
	}
	for _, edge := range rv.Edges {
		parents[edge.To] = append(parents[edge.To], edge.From)
	}
	// BFS backwards through ancestors to inherit worktree from nearest same-project/same-repo agent node.
	visited := make(map[string]bool)
	queue := append([]string(nil), parents[spec.ID]...)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if visited[cur] {
			continue
		}
		visited[cur] = true
		nv, ok := byID[cur]
		if ok && nv.Kind == NodeKindAgent {
			sameProj := (spec.ProjectID == "" && nv.ProjectID == nil) ||
				(nv.ProjectID != nil && *nv.ProjectID == spec.ProjectID)
			sameRepo := spec.RepoPath == "" || nv.RepoPath == spec.RepoPath
			if sameProj && sameRepo {
				wt := nv.WorktreePath
				if wt == "" && ar != nil {
					ar.mu.Lock()
					wt = ar.nodeWT[cur]
					ar.mu.Unlock()
				}
				if wt != "" {
					return wt
				}
			}
		}
		queue = append(queue, parents[cur]...)
	}
	return spec.RepoPath
}

func (e *FlowEngine) sessionExists(ctx context.Context, sessionID string) (bool, error) {
	if strings.TrimSpace(sessionID) == "" {
		return false, nil
	}
	var one int
	err := e.store.Reader().QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ? LIMIT 1;`, sessionID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("flow: check session exists %s: %w", sessionID, err)
	}
	return true, nil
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
				if _, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "failed", werr.Error(), false); rerr != nil {
					return "failed", errors.Join(werr, rerr)
				}
				return "failed", werr
			}
			wtPath = wt
			if ar != nil {
				ar.mu.Lock()
				ar.nodeWT[spec.ID] = wtPath
				ar.mu.Unlock()
			}
			if _, err := e.store.Writer().ExecContext(context.Background(),
				`UPDATE flow_nodes SET worktree_path = ?, updated_at = ? WHERE id = ? AND run_id = ?;`,
				wtPath, e.clock.Now().Unix(), spec.ID, runID,
			); err != nil {
				return "failed", err
			}
		}
		if e.agents == nil {
			if err := e.markNodeDone(context.Background(), runID, spec.ID); err != nil {
				return "failed", err
			}
			return "done", nil
		}

		var preSnap *ship.PreTurnSnapshot
		var projPtr *string
		if spec.ProjectID != "" {
			p := spec.ProjectID
			projPtr = &p
		}
		sessID := flowExecSessionID(runID, spec.ID)
		if e.checkpoints != nil && wtPath != "" {
			snap, serr := e.checkpoints.CapturePreTurn(ctx, ship.PreTurnRequest{
				SessionID:        sessID,
				PrimaryProjectID: projPtr,
				WorktreePath:     wtPath,
				TurnSeq:          1,
			})
			if serr != nil {
				if _, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "failed", serr.Error(), false); rerr != nil {
					return "failed", errors.Join(serr, rerr)
				}
				return "failed", serr
			}
			preSnap = &snap
		}

		var afterCalled bool
		captureNodeCP := func(cbCtx context.Context, res AgentNodeResult) error {
			afterCalled = true
			targetSID := res.SessionID
			if targetSID == "" {
				targetSID = sessID
			}
			exists, eerr := e.sessionExists(cbCtx, targetSID)
			if eerr != nil {
				return eerr
			}
			if exists {
				if _, uerr := e.store.Writer().ExecContext(context.Background(),
					`UPDATE flow_nodes SET worker_session_id = ?, updated_at = ? WHERE id = ? AND run_id = ?;`,
					targetSID, e.clock.Now().Unix(), spec.ID, runID,
				); uerr != nil {
					return fmt.Errorf("flow: persist worker_session_id: %w", uerr)
				}
				if e.checkpoints != nil && wtPath != "" {
					if _, cerr := e.checkpoints.CaptureCheckpoint(cbCtx, ship.CaptureCheckpointRequest{
						SessionID:        targetSID,
						PrimaryProjectID: projPtr,
						WorktreePath:     wtPath,
						TurnSeq:          1,
						UserPromptRaw:    spec.PromptSpec,
						PreSnapshot:      preSnap,
					}); cerr != nil {
						return cerr
					}
				}
			}
			return nil
		}

		res, aerr := e.agents.RunAgentNode(ctx, AgentNodeRequest{
			RunID:        runID,
			NodeID:       spec.ID,
			ProjectID:    spec.ProjectID,
			WorktreePath: wtPath,
			SessionID:    sessID,
			Prompt:       spec.PromptSpec,
			AfterTurn:    captureNodeCP,
		})
		if aerr != nil || res.Failed {
			if ctx.Err() != nil {
				if _, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "canceled", "canceled", false); rerr != nil {
					return "canceled", errors.Join(ctx.Err(), rerr)
				}
				return "canceled", ctx.Err()
			}
			msg := res.Error
			if msg == "" && aerr != nil {
				msg = aerr.Error()
			}
			if _, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "failed", msg, true); rerr != nil {
				if aerr == nil {
					aerr = errors.New(msg)
				}
				return "failed", errors.Join(aerr, rerr)
			}
			if aerr == nil {
				aerr = errors.New(msg)
			}
			return "failed", aerr
		}
		if !afterCalled {
			if cerr := captureNodeCP(context.Background(), res); cerr != nil {
				if _, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "failed", cerr.Error(), false); rerr != nil {
					return "failed", errors.Join(cerr, rerr)
				}
				return "failed", cerr
			}
		}
		if err := e.markNodeDone(context.Background(), runID, spec.ID); err != nil {
			return "failed", err
		}
		return "done", nil

	case NodeKindExec:
		if e.backend == nil {
			err := errors.New("flow: no ExecutionBackend configured for exec node")
			if _, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "infra_error", err.Error(), false); rerr != nil {
				return "infra_error", errors.Join(err, rerr)
			}
			return "infra_error", err
		}
		execWT := e.resolveExecWorktree(ctx, ar, runID, spec)
		hadFailure := false
		for {
			out, berr := e.backend.SubmitOrRun(ctx, gate.ExecRequest{
				JobID:        ulid.Make().String(),
				SessionID:    flowExecSessionID(runID, spec.ID),
				Cmd:          spec.PromptSpec,
				WorktreePath: execWT,
				Backend:      spec.Backend,
				LockClass:    spec.LockClass,
				Kind:         "flow",
			})
			if berr != nil && out.Status == "" {
				if _, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "infra_error", berr.Error(), false); rerr != nil {
					return "infra_error", errors.Join(berr, rerr)
				}
				return "infra_error", berr
			}
			switch out.Status {
			case gate.ExecStatusPassed:
				if hadFailure {
					if err := e.markNodeSupersededDone(context.Background(), runID, spec.ID); err != nil {
						return "failed", err
					}
				} else {
					if err := e.markNodeDone(context.Background(), runID, spec.ID); err != nil {
						return "failed", err
					}
				}
				return "done", nil
			case gate.ExecStatusInfraError:
				baseErr := fmt.Errorf("flow: exec node %s infra_error: %s", spec.ID, out.InfraReason)
				if _, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "infra_error", out.InfraReason, false); rerr != nil {
					return "infra_error", errors.Join(baseErr, rerr)
				}
				return "infra_error", baseErr
			case gate.ExecStatusCanceled:
				if _, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "canceled", "canceled", false); rerr != nil {
					return "canceled", errors.Join(context.Canceled, rerr)
				}
				return "canceled", context.Canceled
			default:
				hadFailure = true
				msg := strings.TrimSpace(out.Stderr + "\n" + out.Output)
				if msg == "" {
					msg = fmt.Sprintf("exit %d", out.ExitCode)
				}
				strikes, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "failed", msg, true)
				if rerr != nil {
					return "failed", rerr
				}
				if !e.autoRepair || strikes >= 3 || e.agents == nil || ctx.Err() != nil {
					return "failed", fmt.Errorf("flow: exec node %s failed: %s", spec.ID, msg)
				}
				repRes, agentErr := e.agents.RunAgentNode(ctx, AgentNodeRequest{
					RunID:        runID,
					NodeID:       spec.ID + "-repair",
					ProjectID:    spec.ProjectID,
					WorktreePath: execWT,
					SessionID:    flowExecSessionID(runID, spec.ID+"-repair"),
					Prompt:       fmt.Sprintf("Repair failed exec node %s (strike %d/3):\n%s", spec.ID, strikes, msg),
					Attempt:      strikes,
					ErrorExcerpt: msg,
					Strikes:      strikes,
				})
				if ctx.Err() != nil {
					if _, cerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "canceled", "canceled", false); cerr != nil {
						return "canceled", errors.Join(ctx.Err(), cerr)
					}
					return "canceled", ctx.Err()
				}
				if agentErr != nil || repRes.Failed {
					return "failed", fmt.Errorf("flow: exec node %s failed (repair error): %s", spec.ID, msg)
				}
			}
		}
	default:
		err := fmt.Errorf("%w: %q", ErrInvalidNodeSpec, spec.Kind)
		if _, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "failed", err.Error(), false); rerr != nil {
			return "failed", errors.Join(err, rerr)
		}
		return "failed", err
	}
}

func (e *FlowEngine) allocateNodeWorktree(ctx context.Context, repoPath, projectID, runID, nodeID string) (string, error) {
	if err := validateSafeToken("project id", projectID); err != nil {
		return "", err
	}
	if err := validateSafeToken("run id", runID); err != nil {
		return "", err
	}
	if err := validateSafeToken("node id", nodeID); err != nil {
		return "", err
	}
	absRoot, err := filepath.Abs(e.worktreesRoot)
	if err != nil {
		return "", fmt.Errorf("flow: abs worktreesRoot: %w", err)
	}
	wtPath := filepath.Clean(filepath.Join(absRoot, projectID, runID+"-"+nodeID))
	if !strings.HasPrefix(wtPath, absRoot+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: worktree path %q escapes worktreesRoot", ErrInvalidNodeSpec, wtPath)
	}
	if info, serr := os.Stat(wtPath); serr == nil && info.IsDir() {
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
		check := exec.CommandContext(ctx, "git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
		check.Dir = repoPath
		var add *exec.Cmd
		if check.Run() == nil {
			add = exec.CommandContext(ctx, "git", "worktree", "add", wtPath, branch)
		} else {
			add = exec.CommandContext(ctx, "git", "worktree", "add", "-b", branch, wtPath, "HEAD")
		}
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

func (e *FlowEngine) markNodeDone(ctx context.Context, runID, nodeID string) error {
	nowUnix := e.clock.Now().Unix()
	if _, err := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes
		SET status = 'done',
		    completed_order = (SELECT COALESCE(MAX(completed_order), 0) + 1 FROM flow_nodes WHERE run_id = ?),
		    error_summary = NULL,
		    updated_at = ?
		WHERE id = ? AND run_id = ?;`,
		runID, nowUnix, nodeID, runID,
	); err != nil {
		return fmt.Errorf("flow: mark node %s done: %w", nodeID, err)
	}
	if e.bus != nil {
		e.bus.Publish(notify.Event{
			Kind:      "flow_node_done",
			Summary:   fmt.Sprintf("flow %s node %s done", runID, nodeID),
			Payload:   nodeID,
			CreatedAt: nowUnix,
		})
	}
	return nil
}

func (e *FlowEngine) markNodeSupersededDone(ctx context.Context, runID, nodeID string) error {
	nowUnix := e.clock.Now().Unix()
	if _, err := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes
		SET status = 'done',
		    resolution_state = ?,
		    completed_order = (SELECT COALESCE(MAX(completed_order), 0) + 1 FROM flow_nodes WHERE run_id = ?),
		    error_summary = NULL,
		    updated_at = ?
		WHERE id = ? AND run_id = ?;`,
		ResolutionSuperseded, runID, nowUnix, nodeID, runID,
	); err != nil {
		return fmt.Errorf("flow: mark node %s superseded done: %w", nodeID, err)
	}
	return e.resolveNodeOutbox(ctx, nodeID, nowUnix)
}

func (e *FlowEngine) recordNodeFailure(ctx context.Context, runID, nodeID, status, errMsg string, addStrike bool) (int, error) {
	nowUnix := e.clock.Now().Unix()
	if addStrike {
		if _, err := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes
			SET status = ?, resolution_state = ?, consecutive_gate_failures = consecutive_gate_failures + 1,
			    error_summary = ?, updated_at = ?
			WHERE id = ? AND run_id = ?;`,
			status, ResolutionUnresolved, errMsg, nowUnix, nodeID, runID,
		); err != nil {
			return 0, fmt.Errorf("flow: record node %s failure: %w", nodeID, err)
		}
	} else {
		if _, err := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes
			SET status = ?, resolution_state = ?, error_summary = ?, updated_at = ?
			WHERE id = ? AND run_id = ?;`,
			status, ResolutionUnresolved, errMsg, nowUnix, nodeID, runID,
		); err != nil {
			return 0, fmt.Errorf("flow: record node %s status %s: %w", nodeID, status, err)
		}
	}
	var strikes int
	if err := e.store.Reader().QueryRowContext(ctx,
		`SELECT consecutive_gate_failures FROM flow_nodes WHERE id = ? AND run_id = ?;`,
		nodeID, runID,
	).Scan(&strikes); err != nil {
		return 0, fmt.Errorf("flow: read strikes for node %s: %w", nodeID, err)
	}
	if e.outbox != nil && (status == "failed" || status == "infra_error") {
		payload, merr := json.Marshal(map[string]any{
			"run_id":  runID,
			"node_id": nodeID,
			"status":  status,
			"error":   errMsg,
		})
		if merr != nil {
			return strikes, fmt.Errorf("flow: marshal failure outbox payload: %w", merr)
		}
		if _, _, err := e.outbox.Enqueue(ctx, notify.EnqueueParams{
			EventDedupKey:     fmt.Sprintf("flow_node:%s:%d:%s", nodeID, strikes, ulid.Make().String()),
			ExternalUpsertKey: "flow_node:" + nodeID,
			Tier:              1,
			PayloadJSON:       string(payload),
		}); err != nil {
			return strikes, fmt.Errorf("flow: enqueue failure outbox: %w", err)
		}
	}
	return strikes, nil
}

// SteerNode delivers mid-turn steer text (or prompt_queue fallback) to a running agent node.
func (e *FlowEngine) SteerNode(ctx context.Context, runID, nodeID, text string) (acp.DeliveryResult, error) {
	nv, err := e.checkNodeExists(ctx, runID, nodeID)
	if err != nil {
		return acp.DeliveryResult{}, err
	}
	if nv.Kind != NodeKindAgent || nv.Status != "running" {
		return acp.DeliveryResult{}, fmt.Errorf("%w: node=%s kind=%s status=%s", ErrNodeNotSteerable, nodeID, nv.Kind, nv.Status)
	}
	if e.agents == nil {
		return acp.DeliveryResult{}, errors.New("flow: no AgentNodeRunner configured")
	}
	sid := flowExecSessionID(runID, nodeID)
	if nv.WorkerSessionID != nil && *nv.WorkerSessionID != "" {
		sid = *nv.WorkerSessionID
	}
	return e.agents.SteerAgentNode(ctx, sid, text)
}

// CancelRun cancels all running nodes in runID, synchronously stops agent workers and
// ExecutionBackend jobs, finalizes flow_runs.status='cancelled', and marks queued/running nodes 'canceled'.
func (e *FlowEngine) CancelRun(ctx context.Context, runID string) error {
	rv, err := e.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	if rv.Status == "completed" {
		return fmt.Errorf("%w: cannot cancel completed run %s", ErrInvalidNodeState, runID)
	}

	e.mu.Lock()
	ar := e.activeRuns[runID]
	e.mu.Unlock()

	if ar != nil {
		ar.canceled.Store(true)
		ar.cancel()
	}

	var stopErrs []error
	for _, nv := range rv.Nodes {
		if nv.Kind == NodeKindAgent && e.agents != nil {
			sid := flowExecSessionID(runID, nv.ID)
			if nv.WorkerSessionID != nil && *nv.WorkerSessionID != "" {
				sid = *nv.WorkerSessionID
			}
			if serr := e.agents.StopAgentNode(ctx, sid); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
				stopErrs = append(stopErrs, serr)
			}
		}
		if e.backend != nil {
			if serr := e.backend.StopSession(ctx, flowExecSessionID(runID, nv.ID)); serr != nil {
				stopErrs = append(stopErrs, serr)
			}
		}
	}
	if ar != nil {
		<-ar.done
	}

	nowUnix := e.clock.Now().Unix()
	if _, uerr := e.store.Writer().ExecContext(ctx,
		`UPDATE flow_nodes SET status = 'canceled', updated_at = ? WHERE run_id = ? AND status IN ('queued', 'running');`,
		nowUnix, runID,
	); uerr != nil {
		stopErrs = append(stopErrs, fmt.Errorf("flow: mark canceled nodes: %w", uerr))
	}
	res, uerr := e.store.Writer().ExecContext(ctx,
		`UPDATE flow_runs SET status = 'cancelled', finished_at = ? WHERE id = ? AND status != 'completed';`,
		nowUnix, runID,
	)
	if uerr != nil {
		stopErrs = append(stopErrs, fmt.Errorf("flow: mark run cancelled: %w", uerr))
	} else if n, aerr := res.RowsAffected(); aerr != nil {
		stopErrs = append(stopErrs, fmt.Errorf("flow: cancel run rows affected: %w", aerr))
	} else if n == 0 {
		stopErrs = append(stopErrs, fmt.Errorf("%w: cannot cancel completed run %s", ErrInvalidNodeState, runID))
	}
	return errors.Join(stopErrs...)
}

// StopNode cancels one node's context and active agent/ExecutionBackend jobs synchronously
// and prevents ExecuteRun from launching it if queued. Completed ('done') nodes are rejected
// with ErrInvalidNodeState.
func (e *FlowEngine) StopNode(ctx context.Context, runID, nodeID string) error {
	nv, err := e.checkNodeExists(ctx, runID, nodeID)
	if err != nil {
		return err
	}
	if nv.Status == "done" {
		return fmt.Errorf("%w: cannot stop completed node %s", ErrInvalidNodeState, nodeID)
	}
	return e.stopNode(ctx, runID, nodeID, nv, true)
}

func (e *FlowEngine) stopNode(ctx context.Context, runID, nodeID string, nv NodeView, markCanceled bool) error {
	e.mu.Lock()
	ar := e.activeRuns[runID]
	e.mu.Unlock()

	var nodeCancel context.CancelFunc
	var nodeDone chan struct{}
	if ar != nil {
		ar.mu.Lock()
		ar.stopped[nodeID] = true
		nodeCancel = ar.nodeCancels[nodeID]
		nodeDone = ar.nodeDone[nodeID]
		ar.mu.Unlock()
	}
	if nodeCancel != nil {
		nodeCancel()
	}

	var stopErrs []error
	if nv.Kind == NodeKindAgent && e.agents != nil {
		sid := flowExecSessionID(runID, nodeID)
		if nv.WorkerSessionID != nil && *nv.WorkerSessionID != "" {
			sid = *nv.WorkerSessionID
		}
		if serr := e.agents.StopAgentNode(ctx, sid); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
			stopErrs = append(stopErrs, serr)
		}
	}
	if e.backend != nil {
		if serr := e.backend.StopSession(ctx, flowExecSessionID(runID, nodeID)); serr != nil {
			stopErrs = append(stopErrs, serr)
		}
	}
	if nodeDone != nil {
		<-nodeDone
	}

	if markCanceled {
		nowUnix := e.clock.Now().Unix()
		res, uerr := e.store.Writer().ExecContext(ctx,
			`UPDATE flow_nodes SET status = 'canceled', updated_at = ? WHERE id = ? AND run_id = ? AND status != 'done';`,
			nowUnix, nodeID, runID,
		)
		if uerr != nil {
			stopErrs = append(stopErrs, fmt.Errorf("flow: mark node %s canceled: %w", nodeID, uerr))
		} else if n, aerr := res.RowsAffected(); aerr != nil {
			stopErrs = append(stopErrs, fmt.Errorf("flow: stop node %s rows affected: %w", nodeID, aerr))
		} else if n == 0 {
			stopErrs = append(stopErrs, fmt.Errorf("%w: cannot stop completed node %s", ErrInvalidNodeState, nodeID))
		}
	}
	return errors.Join(stopErrs...)
}

// RetryNode retries a non-running, non-done node and transitions resolution_state to
// "superseded" (clearing outbox_notifications and calling NotificationSink.Resolve) on success.
func (e *FlowEngine) RetryNode(ctx context.Context, runID, nodeID string) (NodeView, error) {
	target, err := e.checkNodeExists(ctx, runID, nodeID)
	if err != nil {
		return NodeView{}, err
	}
	if target.Status == "running" || target.Status == "done" {
		return NodeView{}, fmt.Errorf("%w: cannot retry node %s in status %q", ErrInvalidNodeState, nodeID, target.Status)
	}

	e.mu.Lock()
	spec, ok := e.nodeMeta[nodeMetaKey(runID, nodeID)]
	e.mu.Unlock()
	if !ok {
		spec = nodeSpecFromView(target)
	} else {
		if spec.Backend == "" && target.Backend != "" {
			spec.Backend = target.Backend
		}
		if spec.ResourceLock == "" && target.ResourceLock != "" {
			spec.ResourceLock = target.ResourceLock
		}
	}

	st, execErr := e.executeNode(ctx, nil, runID, spec)
	if st == "done" {
		nowUnix := e.clock.Now().Unix()
		if _, uerr := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes SET resolution_state = ?, updated_at = ?
			WHERE id = ? AND run_id = ?;`,
			ResolutionSuperseded, nowUnix, nodeID, runID,
		); uerr != nil {
			return NodeView{}, uerr
		}
		if rerr := e.resolveNodeOutbox(ctx, nodeID, nowUnix); rerr != nil {
			return NodeView{}, rerr
		}
	}
	updated, gerr := e.checkNodeExists(ctx, runID, nodeID)
	if gerr != nil {
		return NodeView{}, gerr
	}
	return updated, execErr
}

// AckNode marks a failed/infra_error/skipped node as "acked" and resolves its outbox notification.
func (e *FlowEngine) AckNode(ctx context.Context, runID, nodeID string) error {
	nv, err := e.checkNodeExists(ctx, runID, nodeID)
	if err != nil {
		return err
	}
	switch nv.Status {
	case "failed", "infra_error", "skipped":
	default:
		return fmt.Errorf("%w: cannot ack node %s in status %q", ErrInvalidNodeState, nodeID, nv.Status)
	}
	nowUnix := e.clock.Now().Unix()
	res, err := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes SET resolution_state = ?, updated_at = ?
		WHERE id = ? AND run_id = ? AND status IN ('failed', 'infra_error', 'skipped');`,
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
		return fmt.Errorf("%w: node %s status changed before ack", ErrInvalidNodeState, nodeID)
	}
	return e.resolveNodeOutbox(ctx, nodeID, nowUnix)
}

func (e *FlowEngine) ensureNodeSkippedDB(ctx context.Context, runID, nodeID string) error {
	nowUnix := e.clock.Now().Unix()
	if _, err := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes
		SET status = 'skipped',
		    completed_order = COALESCE(completed_order, (SELECT COALESCE(MAX(completed_order), 0) + 1 FROM flow_nodes WHERE run_id = ?)),
		    updated_at = ?
		WHERE id = ? AND run_id = ? AND status != 'done';`,
		runID, nowUnix, nodeID, runID,
	); err != nil {
		return fmt.Errorf("flow: ensure node %s skipped: %w", nodeID, err)
	}
	return nil
}

// SkipNode marks a non-done node as skipped (stopping it first if running) with an atomic completed_order.
func (e *FlowEngine) SkipNode(ctx context.Context, runID, nodeID string) error {
	nv, err := e.checkNodeExists(ctx, runID, nodeID)
	if err != nil {
		return err
	}
	if nv.Status == "done" {
		return fmt.Errorf("%w: cannot skip completed node %s", ErrInvalidNodeState, nodeID)
	}

	e.mu.Lock()
	ar := e.activeRuns[runID]
	e.mu.Unlock()

	var wasSkipped, wasStopped, hasActive bool
	if ar != nil {
		ar.mu.Lock()
		wasSkipped = ar.skipped[nodeID]
		wasStopped = ar.stopped[nodeID]
		ar.skipped[nodeID] = true
		ar.stopped[nodeID] = true
		hasActive = ar.nodeCancels[nodeID] != nil || ar.nodeDone[nodeID] != nil
		ar.mu.Unlock()
	}
	restoreActive := func() {
		if ar == nil {
			return
		}
		ar.mu.Lock()
		if !wasSkipped {
			delete(ar.skipped, nodeID)
		}
		if !wasStopped {
			delete(ar.stopped, nodeID)
		}
		ar.mu.Unlock()
	}

	if nv.Status == "running" || hasActive {
		if serr := e.stopNode(ctx, runID, nodeID, nv, false); serr != nil {
			restoreActive()
			return serr
		}
	}
	nowUnix := e.clock.Now().Unix()
	res, err := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes
		SET status = 'skipped',
		    completed_order = COALESCE(completed_order, (SELECT COALESCE(MAX(completed_order), 0) + 1 FROM flow_nodes WHERE run_id = ?)),
		    updated_at = ?
		WHERE id = ? AND run_id = ? AND status != 'done';`,
		runID, nowUnix, nodeID, runID,
	)
	if err != nil {
		restoreActive()
		return fmt.Errorf("flow: skip node %s: %w", nodeID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		restoreActive()
		return err
	}
	if n == 0 {
		restoreActive()
		return fmt.Errorf("%w: cannot skip node %s", ErrInvalidNodeState, nodeID)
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

	var swept []string
	for _, id := range ids {
		res, uerr := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes SET resolution_state = ?, updated_at = ?
			WHERE id = ? AND resolution_state = ? AND status IN ('failed', 'infra_error', 'skipped') AND updated_at <= ?;`,
			ResolutionAutoDismissed, nowUnix, id, ResolutionUnresolved, cutoff,
		)
		if uerr != nil {
			return swept, fmt.Errorf("flow: auto-dismiss node %s: %w", id, uerr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return swept, fmt.Errorf("flow: auto-dismiss rows affected %s: %w", id, aerr)
		}
		if n != 1 {
			continue
		}
		if rerr := e.resolveNodeOutbox(ctx, id, nowUnix); rerr != nil {
			return swept, rerr
		}
		swept = append(swept, id)
	}
	return swept, nil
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
		res, uerr := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes SET resolution_state = ?, updated_at = ?
			WHERE id = ? AND run_id = ? AND resolution_state = ?;`,
			ResolutionAutoDismissed, nowUnix, id, runID, ResolutionUnresolved,
		)
		if uerr != nil {
			return uerr
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return aerr
		}
		if n != 1 {
			continue
		}
		if rerr := e.resolveNodeOutbox(ctx, id, nowUnix); rerr != nil {
			return rerr
		}
	}
	return nil
}

func (e *FlowEngine) resolveNodeOutbox(ctx context.Context, nodeID string, nowUnix int64) error {
	key := "flow_node:" + nodeID
	if e.outbox != nil {
		if _, err := e.outbox.Resolve(ctx, key); err != nil {
			return fmt.Errorf("flow: resolve outbox %s: %w", key, err)
		}
		return nil
	}
	if _, err := e.store.Writer().ExecContext(ctx,
		`UPDATE outbox_notifications SET resolved_at = ? WHERE external_upsert_key = ? AND resolved_at IS NULL;`,
		nowUnix, key,
	); err != nil {
		return fmt.Errorf("flow: update outbox resolved_at %s: %w", key, err)
	}
	return nil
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
