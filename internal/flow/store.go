package flow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/oklog/ulid/v2"
)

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

// WithNodeExecutor registers a custom NodeExecutor for its Kind() on FlowEngine.
func WithNodeExecutor(exec NodeExecutor) EngineOption {
	return func(e *FlowEngine) {
		if exec != nil && strings.TrimSpace(exec.Kind()) != "" {
			e.executors[strings.TrimSpace(exec.Kind())] = exec
		}
	}
}

// WithSelector attaches a gate.Selector used by NodeKindSelect nodes when >= 2 candidates pass.
func WithSelector(sel gate.Selector) EngineOption {
	return func(e *FlowEngine) { e.selector = sel }
}

// WithQuotaRemainingFunc attaches a quota check invoked by NodeKindSelect before spending selector tokens.
func WithQuotaRemainingFunc(fn func(ctx context.Context) (float64, error)) EngineOption {
	return func(e *FlowEngine) { e.quotaRemainingFn = fn }
}

// WorktreeIncludeProvider returns optional worktree-include options (extra glob patterns and
// a Policy-Broker-backed ship.PathAuthorizer) for a newly created node worktree.
// Returning (nil, nil) skips worktreeinclude copying for that worktree.
type WorktreeIncludeProvider func(projectID, repoPath, worktreePath string) (*ship.WorktreeIncludeOptions, error)

// WithWorktreeIncludeProvider attaches an optional WorktreeIncludeProvider invoked right after
// git worktree add succeeds in allocateNodeWorktree.
func WithWorktreeIncludeProvider(fn WorktreeIncludeProvider) EngineOption {
	return func(e *FlowEngine) { e.worktreeIncludeFn = fn }
}

// FlowEngine schedules multi-wave DAG runs, manages 2-zone completed_order,
// coordinates agent/exec zero-ACP separation, and synchronizes resolution_state with outbox.
type FlowEngine struct {
	store             *db.Store
	clock             config.Clock
	worktreesRoot     string
	backend           gate.ExecutionBackend
	agents            AgentNodeRunner
	selector          gate.Selector
	quotaRemainingFn  func(ctx context.Context) (float64, error)
	worktreeIncludeFn WorktreeIncludeProvider
	bus               *notify.EventBus
	outbox            *notify.OutboxWorker
	checkpoints       *ship.CheckpointManager
	autoRepair        bool
	executors         map[string]NodeExecutor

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
	// Preserve execution backend, argv, env, and node telemetry metadata across restarts without altering 0001_v5_core.sql tables.
	// The foreign key mirrors the v9 schema (PRIMARY KEY (run_id, id) on flow_nodes) so that
	// distinct runs may reuse identical node IDs without a foreign key mismatch.
	if _, err := store.Writer().ExecContext(context.Background(), `
		CREATE TABLE IF NOT EXISTS flow_node_meta (
			run_id         TEXT NOT NULL REFERENCES flow_runs(id) ON DELETE CASCADE,
			node_id        TEXT NOT NULL,
			backend        TEXT NOT NULL DEFAULT '',
			argv_json      TEXT NOT NULL DEFAULT '',
			env_json       TEXT NOT NULL DEFAULT '',
			started_at     INTEGER NOT NULL DEFAULT 0,
			finished_at    INTEGER NOT NULL DEFAULT 0,
			exit_code      INTEGER,
			output_excerpt TEXT NOT NULL DEFAULT '',
			git_branch     TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (run_id, node_id),
			FOREIGN KEY (run_id, node_id) REFERENCES flow_nodes(run_id, id) ON DELETE CASCADE
		);`); err != nil {
		return nil, fmt.Errorf("flow: ensure flow_node_meta table: %w", err)
	}
	if err := ensureFlowNodeMetaColumns(context.Background(), store); err != nil {
		return nil, err
	}
	e := &FlowEngine{
		store:         store,
		clock:         config.RealClock{},
		executors:     make(map[string]NodeExecutor),
		activeRuns:    make(map[string]*activeRun),
		nodeMeta:      make(map[string]NodeSpec),
		resourceLocks: make(map[string]chan struct{}),
	}
	e.executors[NodeKindAgent] = &agentNodeExecutor{e: e}
	e.executors[NodeKindExec] = &execNodeExecutor{e: e}
	e.executors[NodeKindSelect] = &selectNodeExecutor{e: e}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e, nil
}

func (e *FlowEngine) registeredKinds() map[string]bool {
	kinds := make(map[string]bool, len(e.executors))
	for k := range e.executors {
		kinds[k] = true
	}
	return kinds
}

func (e *FlowEngine) executorFor(kind string) (NodeExecutor, bool) {
	exec, ok := e.executors[kind]
	return exec, ok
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
	waves, totalWaves, _, edges, err := ComputeTopologicalWavesWithKinds(spec.Nodes, spec.Edges, e.registeredKinds())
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
	if spec.MaxPeerRoundTrips < 0 || spec.MaxPeerRoundTrips > db.MaxPeerMailboxRoundTrips {
		return RunView{}, fmt.Errorf("%w: max_peer_round_trips must be between 0 and %d, got %d",
			ErrInvalidNodeSpec, db.MaxPeerMailboxRoundTrips, spec.MaxPeerRoundTrips)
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
		INSERT INTO flow_runs(id, primary_project_id, linked_project_ids, origin_session_id, title, max_peer_round_trips, current_wave, total_waves, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 1, ?, 'queued', ?);`,
		runID, nullableStr(spec.PrimaryProjectID), string(linkedJSON), nullableStr(spec.OriginSessionID),
		spec.Title, spec.MaxPeerRoundTrips, totalWaves, nowUnix,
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
		engineID := strings.TrimSpace(n.EngineID)
		modelID := strings.TrimSpace(n.ModelID)
		effort := strings.TrimSpace(n.Effort)
		fallbackEngineID := strings.TrimSpace(n.FallbackEngineID)
		fallbackModelID := strings.TrimSpace(n.FallbackModelID)
		fallbackEffort := strings.TrimSpace(n.FallbackEffort)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO flow_nodes(
				id, run_id, wave_index, node_kind, project_id, repo_path, lock_class, resource_lock,
				title, prompt_spec, engine_id, model_id, effort,
				fallback_engine_id, fallback_model_id, fallback_effort,
				status, resolution_state, consecutive_gate_failures, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, 0, ?);`,
			n.ID, runID, waves[n.ID], kind, projPtr, repoPtr, lockClass, resLockPtr,
			n.Title, n.PromptSpec, engineID, modelID, effort,
			fallbackEngineID, fallbackModelID, fallbackEffort,
			ResolutionUnresolved, nowUnix,
		); err != nil {
			return RunView{}, fmt.Errorf("flow: insert flow_node %s: %w", n.ID, err)
		}
		var argvJSON, envJSON string
		if len(n.Argv) > 0 {
			b, merr := json.Marshal(n.Argv)
			if merr != nil {
				return RunView{}, fmt.Errorf("flow: marshal argv for %s: %w", n.ID, merr)
			}
			argvJSON = string(b)
		}
		if len(n.Env) > 0 {
			b, merr := json.Marshal(n.Env)
			if merr != nil {
				return RunView{}, fmt.Errorf("flow: marshal env for %s: %w", n.ID, merr)
			}
			envJSON = string(b)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR REPLACE INTO flow_node_meta(run_id, node_id, backend, argv_json, env_json) VALUES (?, ?, ?, ?, ?);`,
			runID, n.ID, n.Backend, argvJSON, envJSON,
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

	if spec.OriginSessionID != nil && strings.TrimSpace(*spec.OriginSessionID) != "" {
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions SET active_flow_run_id = ?, updated_at = ? WHERE id = ?;`,
			runID, nowUnix, strings.TrimSpace(*spec.OriginSessionID),
		); err != nil {
			return RunView{}, fmt.Errorf("flow: bind origin session active_flow_run_id: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return RunView{}, fmt.Errorf("flow: commit CreateRun tx: %w", err)
	}
	committed = true

	e.mu.Lock()
	for _, n := range spec.Nodes {
		c := cloneNodeSpec(n)
		if c.Kind == "" {
			c.Kind = NodeKindAgent
		}
		if c.LockClass == "" {
			c.LockClass = "light"
		}
		c.EngineID = strings.TrimSpace(c.EngineID)
		c.ModelID = strings.TrimSpace(c.ModelID)
		c.Effort = strings.TrimSpace(c.Effort)
		c.FallbackEngineID = strings.TrimSpace(c.FallbackEngineID)
		c.FallbackModelID = strings.TrimSpace(c.FallbackModelID)
		c.FallbackEffort = strings.TrimSpace(c.FallbackEffort)
		e.nodeMeta[nodeMetaKey(runID, c.ID)] = c
	}
	e.mu.Unlock()

	e.persistFlowMilestoneEvent(ctx, runID, fmt.Sprintf("flow %s created (%d nodes)", runID, len(spec.Nodes)))
	return e.GetRun(ctx, runID)
}

func (e *FlowEngine) persistFlowMilestoneEvent(ctx context.Context, runID, summary string) {
	if e == nil {
		return
	}
	if e.store == nil {
		e.publishFlowProgress(ctx, runID, summary)
		return
	}
	var originSID sql.NullString
	if err := e.store.Reader().QueryRowContext(ctx,
		`SELECT origin_session_id FROM flow_runs WHERE id = ?;`, runID,
	).Scan(&originSID); err != nil || !originSID.Valid || strings.TrimSpace(originSID.String) == "" {
		e.publishFlowProgress(ctx, runID, summary)
		return
	}
	sid := strings.TrimSpace(originSID.String)
	var turnCount int
	if err := e.store.Reader().QueryRowContext(ctx,
		`SELECT turn_count FROM sessions WHERE id = ?;`, sid,
	).Scan(&turnCount); err != nil {
		e.publishFlowProgress(ctx, runID, summary)
		return
	}
	nowUnix := e.clock.Now().Unix()
	payload := runID
	seq, err := e.store.InsertEvent(ctx, db.EventRecord{
		SessionID:   sid,
		TurnSeq:     turnCount,
		Layer:       1,
		Kind:        "flow_progress",
		SummaryText: summary,
		PayloadJSON: &payload,
		CreatedAt:   nowUnix,
	})
	if err != nil {
		e.publishFlowProgress(ctx, runID, summary)
		return
	}
	if e.bus != nil {
		e.bus.Publish(notify.Event{
			Seq:       seq,
			SessionID: sid,
			TurnSeq:   turnCount,
			Layer:     1,
			Kind:      "flow_progress",
			Summary:   summary,
			Payload:   runID,
			CreatedAt: nowUnix,
		})
	}
}

func (e *FlowEngine) publishFlowProgress(ctx context.Context, runID, summary string) {
	if e == nil || e.bus == nil {
		return
	}
	var originSID sql.NullString
	if e.store != nil {
		if err := e.store.Reader().QueryRowContext(ctx,
			`SELECT origin_session_id FROM flow_runs WHERE id = ?;`, runID,
		).Scan(&originSID); err != nil {
			originSID = sql.NullString{}
		}
	}
	e.bus.Publish(notify.Event{
		SessionID: originSID.String,
		Kind:      "flow_progress",
		Summary:   summary,
		Payload:   runID,
		CreatedAt: e.clock.Now().Unix(),
	})
}

// GetRun retrieves a flow run with all nodes ordered in 2 zones
// (completed_order IS NOT NULL ordered by completed_order ASC, then completed_order IS NULL
// ordered by wave_index ASC, id ASC) and edges.
func (e *FlowEngine) GetRun(ctx context.Context, runID string) (RunView, error) {
	var rv RunView
	var primaryProj, originSID sql.NullString
	var finished sql.NullInt64
	err := e.store.Reader().QueryRowContext(ctx,
		`SELECT id, primary_project_id, origin_session_id, title, max_peer_round_trips, current_wave, total_waves, status, created_at, finished_at FROM flow_runs WHERE id = ?;`,
		runID,
	).Scan(&rv.ID, &primaryProj, &originSID, &rv.Title, &rv.MaxPeerRoundTrips, &rv.CurrentWave, &rv.TotalWaves, &rv.Status, &rv.CreatedAt, &finished)
	if errors.Is(err, sql.ErrNoRows) {
		return RunView{}, fmt.Errorf("%w: %s", ErrFlowRunNotFound, runID)
	}
	if err != nil {
		return RunView{}, fmt.Errorf("flow: query flow_run %s: %w", runID, err)
	}
	if primaryProj.Valid && primaryProj.String != "" {
		v := primaryProj.String
		rv.PrimaryProjectID = &v
	}
	if originSID.Valid && originSID.String != "" {
		v := originSID.String
		rv.OriginSessionID = &v
	}
	if finished.Valid {
		v := finished.Int64
		rv.FinishedAt = &v
	}

	rows, err := e.store.Reader().QueryContext(ctx, `
		SELECT n.id, n.run_id, n.wave_index, n.node_kind, n.project_id, n.repo_path, n.worktree_path,
		       n.lock_class, COALESCE(m.backend, ''), COALESCE(m.argv_json, ''), COALESCE(m.env_json, ''),
		       n.resource_lock, n.title, n.prompt_spec,
		       COALESCE(n.engine_id, ''), COALESCE(n.model_id, ''), COALESCE(n.effort, ''),
		       COALESCE(n.fallback_engine_id, ''), COALESCE(n.fallback_model_id, ''), COALESCE(n.fallback_effort, ''),
		       n.worker_session_id, n.status, n.resolution_state, n.consecutive_gate_failures,
		       n.completed_order, n.error_summary, n.updated_at,
		       COALESCE(m.started_at, 0), COALESCE(m.finished_at, 0), m.exit_code,
		       COALESCE(m.output_excerpt, ''), COALESCE(m.git_branch, ''), COALESCE(n.review_verdict_json, '')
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
		var argvJSON, envJSON string
		var compOrder, exitCode sql.NullInt64
		if serr := rows.Scan(
			&nv.ID, &nv.RunID, &nv.WaveIndex, &nv.Kind, &projID, &repoPath, &wtPath,
			&nv.LockClass, &nv.Backend, &argvJSON, &envJSON,
			&resLock, &nv.Title, &nv.PromptSpec,
			&nv.EngineID, &nv.ModelID, &nv.Effort,
			&nv.FallbackEngineID, &nv.FallbackModelID, &nv.FallbackEffort,
			&workerSID, &nv.Status, &nv.ResolutionState, &nv.ConsecutiveGateFailures,
			&compOrder, &errSum, &nv.UpdatedAt,
			&nv.StartedAt, &nv.FinishedAt, &exitCode,
			&nv.OutputExcerpt, &nv.GitBranch, &nv.ReviewVerdictJSON,
		); serr != nil {
			cerr := rows.Close()
			return RunView{}, errors.Join(fmt.Errorf("flow: scan flow_node: %w", serr), cerr)
		}
		if argvJSON != "" {
			if jerr := json.Unmarshal([]byte(argvJSON), &nv.Argv); jerr != nil {
				cerr := rows.Close()
				return RunView{}, errors.Join(fmt.Errorf("flow: decode argv_json for %s: %w", nv.ID, jerr), cerr)
			}
		}
		if envJSON != "" {
			if jerr := json.Unmarshal([]byte(envJSON), &nv.Env); jerr != nil {
				cerr := rows.Close()
				return RunView{}, errors.Join(fmt.Errorf("flow: decode env_json for %s: %w", nv.ID, jerr), cerr)
			}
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
		if exitCode.Valid {
			code := int(exitCode.Int64)
			nv.ExitCode = &code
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
		ID:               nv.ID,
		Kind:             nv.Kind,
		RepoPath:         nv.RepoPath,
		LockClass:        nv.LockClass,
		Backend:          nv.Backend,
		ResourceLock:     nv.ResourceLock,
		Title:            nv.Title,
		PromptSpec:       nv.PromptSpec,
		Argv:             slices.Clone(nv.Argv),
		Env:              maps.Clone(nv.Env),
		EngineID:         nv.EngineID,
		ModelID:          nv.ModelID,
		Effort:           nv.Effort,
		FallbackEngineID: nv.FallbackEngineID,
		FallbackModelID:  nv.FallbackModelID,
		FallbackEffort:   nv.FallbackEffort,
	}
	if nv.ProjectID != nil {
		spec.ProjectID = *nv.ProjectID
	}
	return spec
}

func ensureFlowNodeMetaColumns(ctx context.Context, store *db.Store) error {
	rows, err := store.Writer().QueryContext(ctx, `PRAGMA table_info(flow_node_meta);`)
	if err != nil {
		return fmt.Errorf("flow: inspect flow_node_meta schema: %w", err)
	}
	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if serr := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); serr != nil {
			cerr := rows.Close()
			return errors.Join(fmt.Errorf("flow: scan flow_node_meta pragma: %w", serr), cerr)
		}
		cols[name] = true
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return errors.Join(fmt.Errorf("flow: iterate flow_node_meta pragma: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return fmt.Errorf("flow: close flow_node_meta pragma: %w", cerr)
	}
	if !cols["argv_json"] {
		if _, err := store.Writer().ExecContext(ctx, `ALTER TABLE flow_node_meta ADD COLUMN argv_json TEXT NOT NULL DEFAULT '';`); err != nil {
			return fmt.Errorf("flow: add flow_node_meta.argv_json: %w", err)
		}
	}
	if !cols["env_json"] {
		if _, err := store.Writer().ExecContext(ctx, `ALTER TABLE flow_node_meta ADD COLUMN env_json TEXT NOT NULL DEFAULT '';`); err != nil {
			return fmt.Errorf("flow: add flow_node_meta.env_json: %w", err)
		}
	}
	if !cols["started_at"] {
		if _, err := store.Writer().ExecContext(ctx, `ALTER TABLE flow_node_meta ADD COLUMN started_at INTEGER NOT NULL DEFAULT 0;`); err != nil {
			return fmt.Errorf("flow: add flow_node_meta.started_at: %w", err)
		}
	}
	if !cols["finished_at"] {
		if _, err := store.Writer().ExecContext(ctx, `ALTER TABLE flow_node_meta ADD COLUMN finished_at INTEGER NOT NULL DEFAULT 0;`); err != nil {
			return fmt.Errorf("flow: add flow_node_meta.finished_at: %w", err)
		}
	}
	if !cols["exit_code"] {
		if _, err := store.Writer().ExecContext(ctx, `ALTER TABLE flow_node_meta ADD COLUMN exit_code INTEGER;`); err != nil {
			return fmt.Errorf("flow: add flow_node_meta.exit_code: %w", err)
		}
	}
	if !cols["output_excerpt"] {
		if _, err := store.Writer().ExecContext(ctx, `ALTER TABLE flow_node_meta ADD COLUMN output_excerpt TEXT NOT NULL DEFAULT '';`); err != nil {
			return fmt.Errorf("flow: add flow_node_meta.output_excerpt: %w", err)
		}
	}
	if !cols["git_branch"] {
		if _, err := store.Writer().ExecContext(ctx, `ALTER TABLE flow_node_meta ADD COLUMN git_branch TEXT NOT NULL DEFAULT '';`); err != nil {
			return fmt.Errorf("flow: add flow_node_meta.git_branch: %w", err)
		}
	}
	return nil
}

func (e *FlowEngine) recordNodeStartTelemetry(ctx context.Context, runID, nodeID string, startedAt int64) error {
	if e == nil || e.store == nil {
		return nil
	}
	if _, err := e.store.Writer().ExecContext(ctx, `
		INSERT INTO flow_node_meta(run_id, node_id, started_at, finished_at, exit_code, output_excerpt)
		VALUES (?, ?, ?, 0, NULL, '')
		ON CONFLICT(run_id, node_id) DO UPDATE SET
			started_at = excluded.started_at,
			finished_at = 0,
			exit_code = NULL,
			output_excerpt = '';`,
		runID, nodeID, startedAt,
	); err != nil {
		return fmt.Errorf("flow: record start telemetry for %s: %w", nodeID, err)
	}
	if _, err := e.store.Writer().ExecContext(ctx,
		`UPDATE flow_nodes SET error_summary = NULL WHERE id = ? AND run_id = ?;`,
		nodeID, runID,
	); err != nil {
		return fmt.Errorf("flow: clear error_summary for %s: %w", nodeID, err)
	}
	return nil
}

func (e *FlowEngine) recordNodeFinishTelemetry(ctx context.Context, runID, nodeID string, finishedAt int64, exitCode *int, outputExcerpt string) error {
	if e == nil || e.store == nil {
		return nil
	}
	var exitCodeVal sql.NullInt64
	if exitCode != nil {
		exitCodeVal = sql.NullInt64{Int64: int64(*exitCode), Valid: true}
	}
	if _, err := e.store.Writer().ExecContext(ctx, `
		INSERT INTO flow_node_meta(run_id, node_id, finished_at, exit_code, output_excerpt)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(run_id, node_id) DO UPDATE SET
			finished_at = excluded.finished_at,
			exit_code = excluded.exit_code,
			output_excerpt = excluded.output_excerpt;`,
		runID, nodeID, finishedAt, exitCodeVal, outputExcerpt,
	); err != nil {
		return fmt.Errorf("flow: record finish telemetry for %s: %w", nodeID, err)
	}
	return nil
}

func (e *FlowEngine) recordNodeGitBranch(ctx context.Context, runID, nodeID, branch string) error {
	if e == nil || e.store == nil {
		return nil
	}
	trimmed := strings.TrimSpace(branch)
	if trimmed == "" {
		return nil
	}
	if _, err := e.store.Writer().ExecContext(ctx, `
		INSERT INTO flow_node_meta(run_id, node_id, git_branch)
		VALUES (?, ?, ?)
		ON CONFLICT(run_id, node_id) DO UPDATE SET git_branch = excluded.git_branch;`,
		runID, nodeID, trimmed,
	); err != nil {
		return fmt.Errorf("flow: record git_branch for %s: %w", nodeID, err)
	}
	return nil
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
