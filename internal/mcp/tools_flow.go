package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
)

const (
	// DefaultFlowWaitTimeoutSec is the default wait duration for ace_flow_wait.
	DefaultFlowWaitTimeoutSec = 120
	// MaxFlowWaitTimeoutSec bounds ace_flow_wait blocking duration per call.
	MaxFlowWaitTimeoutSec = 300
)

// FlowNodeSpec describes one node in an ace_flow_create DAG request.
type FlowNodeSpec struct {
	ID             string            `json:"id"`
	Kind           string            `json:"kind,omitempty"`
	ProjectID      string            `json:"project_id,omitempty"`
	RepoPath       string            `json:"repo_path,omitempty"`
	LockClass      string            `json:"lock_class,omitempty"`
	Backend        string            `json:"backend,omitempty"`
	Title          string            `json:"title"`
	PromptSpec     string            `json:"prompt_spec"`
	TargetPaths    []string          `json:"target_paths,omitempty"`
	Argv           []string          `json:"argv,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	ResourceLock   string            `json:"resource_lock,omitempty"`
	DependsOn      []string          `json:"depends_on,omitempty"`
	Engine         string            `json:"engine,omitempty"`
	Model          string            `json:"model,omitempty"`
	Effort         string            `json:"effort,omitempty"`
	FallbackEngine string            `json:"fallback_engine,omitempty"`
	FallbackModel  string            `json:"fallback_model,omitempty"`
	FallbackEffort string            `json:"fallback_effort,omitempty"`
}

// FlowEdgeSpec declares a directed dependency edge From -> To.
type FlowEdgeSpec struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// FlowCreateRequest carries a validated ace_flow_create request to FlowController.
type FlowCreateRequest struct {
	OriginSessionID  string
	PrimaryProjectID *string
	LinkedProjectIDs []string
	Title            string
	Nodes            []FlowNodeSpec
	Edges            []FlowEdgeSpec
	Start            bool
}

// FlowAddNodesRequest carries a validated ace_flow_add_nodes request to FlowController.
type FlowAddNodesRequest struct {
	RunID string
	Nodes []FlowNodeSpec
	Edges []FlowEdgeSpec
	Start bool
}

// FlowNodeInfo is the normalized node snapshot returned by ace_flow_* tools.
type FlowNodeInfo struct {
	ID                      string  `json:"id"`
	WaveIndex               int     `json:"wave_index"`
	Kind                    string  `json:"kind"`
	ProjectID               *string `json:"project_id,omitempty"`
	RepoPath                string  `json:"repo_path,omitempty"`
	WorktreePath            string  `json:"worktree_path,omitempty"`
	LockClass               string  `json:"lock_class,omitempty"`
	Backend                 string  `json:"backend,omitempty"`
	ResourceLock            string  `json:"resource_lock,omitempty"`
	Engine                  string  `json:"engine,omitempty"`
	Model                   string  `json:"model,omitempty"`
	Effort                  string  `json:"effort,omitempty"`
	FallbackEngine          string  `json:"fallback_engine,omitempty"`
	FallbackModel           string  `json:"fallback_model,omitempty"`
	FallbackEffort          string  `json:"fallback_effort,omitempty"`
	Title                   string  `json:"title"`
	WorkerSessionID         *string `json:"worker_session_id,omitempty"`
	Status                  string  `json:"status"`
	ResolutionState         string  `json:"resolution_state"`
	ConsecutiveGateFailures int     `json:"consecutive_gate_failures"`
	ErrorSummary            string  `json:"error_summary,omitempty"`
	LastSummary             string  `json:"last_summary,omitempty"`
	StartedAt               *int64  `json:"started_at,omitempty"`
	FinishedAt              *int64  `json:"finished_at,omitempty"`
	ExitCode                *int    `json:"exit_code,omitempty"`
	GitBranch               string  `json:"git_branch,omitempty"`
}

// FlowRunInfo is the normalized Flow DAG run snapshot returned by ace_flow_* tools.
type FlowRunInfo struct {
	ID              string         `json:"id"`
	OriginSessionID *string        `json:"origin_session_id,omitempty"`
	Title           string         `json:"title"`
	CurrentWave     int            `json:"current_wave"`
	TotalWaves      int            `json:"total_waves"`
	Status          string         `json:"status"`
	CreatedAt       int64          `json:"created_at"`
	FinishedAt      *int64         `json:"finished_at,omitempty"`
	WaitElapsed     bool           `json:"wait_elapsed,omitempty"`
	StillRunning    bool           `json:"still_running,omitempty"`
	Hint            string         `json:"hint,omitempty"`
	Nodes           []FlowNodeInfo `json:"nodes"`
	Edges           []FlowEdgeSpec `json:"edges"`
}

// FlowRunSummary describes a Flow run entry returned by ace_flow_list.
type FlowRunSummary struct {
	ID               string  `json:"id"`
	PrimaryProjectID *string `json:"primary_project_id,omitempty"`
	OriginSessionID  *string `json:"origin_session_id,omitempty"`
	Title            string  `json:"title"`
	CurrentWave      int     `json:"current_wave"`
	TotalWaves       int     `json:"total_waves"`
	Status           string  `json:"status"`
	CreatedAt        int64   `json:"created_at"`
	FinishedAt       *int64  `json:"finished_at,omitempty"`
}

// FlowNodeActionRequest carries an ace_flow_node_action request to FlowController.
type FlowNodeActionRequest struct {
	RunID  string
	NodeID string
	Action string // "steer" | "retry" | "skip" | "cancel" | "ack"
	Text   string
	Reason string
}

// FlowNodeActionResult captures the outcome of ace_flow_node_action.
type FlowNodeActionResult struct {
	RunID           string `json:"run_id"`
	NodeID          string `json:"node_id"`
	Action          string `json:"action"`
	Delivery        string `json:"delivery,omitempty"`
	QueueID         string `json:"queue_id,omitempty"`
	Status          string `json:"status,omitempty"`
	ResolutionState string `json:"resolution_state,omitempty"`
}

// FlowController is the consumer-defined interface allowing internal/mcp to orchestrate
// multi-wave Flow DAG runs without importing internal/flow.
type FlowController interface {
	CreateAndStart(ctx context.Context, req FlowCreateRequest) (FlowRunInfo, error)
	AddNodes(ctx context.Context, req FlowAddNodesRequest) (FlowRunInfo, error)
	ListRuns(ctx context.Context, activeOnly bool, originSessionID string) ([]FlowRunSummary, error)
	GetRun(ctx context.Context, runID string) (FlowRunInfo, error)
	WaitRun(ctx context.Context, runID string, timeout time.Duration, stopOnFailure bool) (FlowRunInfo, error)
	NodeAction(ctx context.Context, req FlowNodeActionRequest) (FlowNodeActionResult, error)
	CancelRun(ctx context.Context, runID string) error
	ActiveRunForSession(ctx context.Context, sessionID string) (string, error)
}

// isOrchestratorPreset reports whether profile's tool preset exposes the orchestration
// surface: the 7 Flow tools, the 5 coordinator Swarm tools, session-scoped
// ace_session_projects_set, and the per-turn plan-swarm gate. "standard" (including empty
// or unrecognized presets) keeps the full set; "orchestrator" exposes the same
// orchestration surface without the 7 remaining workspace-admin tools.
func isOrchestratorPreset(profile config.ModelBehaviorProfile) bool {
	preset := normalizedToolPreset(profile)
	return preset == "standard" || preset == "orchestrator"
}

// isWorkspaceAdminPreset reports whether profile's tool preset exposes the 7 remaining
// workspace admin tools (ace_project_* x5, ace_settings_* x2). Only "standard" (including
// empty or unrecognized presets) does; "orchestrator" (which still exposes session-scoped
// ace_session_projects_set), "coding", and "minimal" omit them.
func isWorkspaceAdminPreset(profile config.ModelBehaviorProfile) bool {
	return normalizedToolPreset(profile) == "standard"
}

func flowNodesInputSchema() map[string]any {
	return map[string]any{
		"type":     "array",
		"minItems": 1,
		"items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":              map[string]any{"type": "string", "description": "Unique safe node identifier (e.g. 'impl', 'test')."},
				"kind":            map[string]any{"type": "string", "enum": []string{"agent", "exec", "select"}, "description": "Node kind: 'agent' runs an ACP worker in an isolated worktree; 'exec' runs a command with 0 ACP slots; 'select' joins >= 2 probe branches (0-token single winner or quota-guarded anonymous selection)."},
				"project_id":      map[string]any{"type": "string", "description": "Configured project ID (defaults to session primary project)."},
				"repo_path":       map[string]any{"type": "string", "description": "Optional repository path (defaults to project_id's configured root_path)."},
				"lock_class":      map[string]any{"type": "string", "description": "Concurrency class for exec nodes: 'light' (default), 'heavy', or 'device:<name>'."},
				"backend":         map[string]any{"type": "string", "enum": []string{"default", "local", "offload"}},
				"title":           map[string]any{"type": "string", "description": "Concise human-facing node title displayed on the Flow DAG card, written in the user's configured or conversation language (keep technical identifiers/paths as-is)."},
				"prompt_spec":     map[string]any{"type": "string", "description": "Task instructions for kind='agent' (required), shell command for kind='exec' (required unless argv is provided), or optional selection criteria for kind='select'."},
				"target_paths":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional repository paths this node is expected to touch. Recorded on success as the session's active flow target files; a later single-agent ace_flow_add_nodes wave that re-touches only these files can skip the per-turn plan swarm when workflow_policy.plan_swarm_exempt_max_files > 0."},
				"argv":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"env":             map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"resource_lock":   map[string]any{"type": "string"},
				"depends_on":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Upstream node IDs that must finish before this node starts; link nodes explicitly so the entire implementation workflow connects with arrows without orphan nodes."},
				"engine":          map[string]any{"type": "string", "description": "Optional engine override for agent nodes; omit to use the configured flow_agent feature slot."},
				"model":           map[string]any{"type": "string", "description": "Optional model override for agent nodes; omit to use the configured flow_agent feature slot."},
				"effort":          map[string]any{"type": "string", "enum": []string{"low", "medium", "high", "xhigh", "max"}, "description": "Optional reasoning effort override for agent nodes."},
				"fallback_engine": map[string]any{"type": "string", "description": "Optional fallback engine override."},
				"fallback_model":  map[string]any{"type": "string", "description": "Optional fallback model override."},
				"fallback_effort": map[string]any{"type": "string", "enum": []string{"low", "medium", "high", "xhigh", "max"}, "description": "Optional fallback reasoning effort level."},
			},
			"required": []string{"id", "title"},
		},
	}
}

func flowEdgesInputSchema() map[string]any {
	return map[string]any{
		"type": "array",
		"items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"from": map[string]any{"type": "string"},
				"to":   map[string]any{"type": "string"},
			},
			"required": []string{"from", "to"},
		},
	}
}

func flowToolSpecs() []ToolSpec {
	return []ToolSpec{
		{
			Name: "ace_flow_create",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isOrchestratorPreset(profile) || profile.EditStrategy.Mode == edit.ModeReadOnly {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_flow_create",
					Description: "Create and start ONE multi-wave Flow DAG run per implementation task/session, linked to this chat session. Wire ALL nodes together via explicit depends_on or edges so every step's relationship is visible with arrows and no node is left orphaned. Reuse the same run via ace_flow_add_nodes for follow-up, review-fix, or verification waves instead of spawning separate disconnected runs. Write the flow and node title fields in the user's configured or conversation language (keep technical identifiers and paths as-is). Split implementation into kind='agent' nodes (each gets an isolated git worktree/branch), build/test/lint verification into downstream kind='exec' nodes (0 ACP slots, inherits upstream agent worktree via depends_on), and optional kind='select' nodes joining >= 2 probe branches (0-token single winner or quota-guarded anonymous selection). Launching kind='agent' nodes for any new task or for a follow-up user fix/addition reply REQUIRES a fresh ace_swarm_start(preset=\"plan\" or preset=\"explore\") in the current turn first; exec-only/select-only waves and same-turn fix waves are exempt. Then call ace_flow_wait to monitor completion.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"title":              map[string]any{"type": "string", "description": "Concise human-facing title of the flow run in the user's configured or conversation language."},
							"primary_project_id": map[string]any{"type": "string", "description": "Optional project ID (defaults to current session project)."},
							"linked_project_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"start":              map[string]any{"type": "boolean", "description": "Start executing immediately (default true)."},
							"nodes":              flowNodesInputSchema(),
							"edges":              flowEdgesInputSchema(),
						},
						"required": []string{"title", "nodes"},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolFlowCreate(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_flow_add_nodes",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isOrchestratorPreset(profile) || profile.EditStrategy.Mode == edit.ModeReadOnly {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_flow_add_nodes",
					Description: "Dynamically append follow-up waves, review-fix steps, or verification nodes and dependency edges to an existing non-cancelled Flow run (live-injected into active runs or reopening completed/failed runs when start=true). Prefer this over calling ace_flow_create again for the same task, link new nodes to prior-wave leaf nodes via depends_on so the DAG stays connected with arrows, and write node titles in the user's configured or conversation language (keep technical identifiers and paths as-is). Adding kind='agent' nodes for a new task or a follow-up user fix/addition reply REQUIRES a fresh ace_swarm_start(preset=\"plan\" or preset=\"explore\") in the current turn first (a review/final_review swarm or an agent flow already launched this turn also counts); exec-only/select-only waves and same-turn fix waves are exempt.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"run_id": map[string]any{"type": "string", "description": "Flow run ID (optional; defaults to current session's active_flow_run_id)."},
							"nodes":  flowNodesInputSchema(),
							"edges":  flowEdgesInputSchema(),
							"start":  map[string]any{"type": "boolean", "description": "Start/resume executing immediately if not live-injected into an active run (default true)."},
						},
						"required": []string{"nodes"},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolFlowAddNodes(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_flow_list",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isOrchestratorPreset(profile) {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_flow_list",
					Description: "List Flow DAG runs with wave progress and status (optionally filtered to active runs or current chat session).",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"active_only":         map[string]any{"type": "boolean"},
							"origin_session_only": map[string]any{"type": "boolean"},
						},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolFlowList(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_flow_get",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isOrchestratorPreset(profile) {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_flow_get",
					Description: "Inspect full status, wave progress, node worktree paths, summaries, and errors of a Flow DAG run (defaults to this session's active flow run).",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"run_id": map[string]any{"type": "string", "description": "Flow run ID (optional; defaults to current session's active_flow_run_id)."},
						},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolFlowGet(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_flow_wait",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isOrchestratorPreset(profile) {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_flow_wait",
					Description: "Wait for a Flow DAG run to finish or encounter a node failure (bounded by timeout_sec, default 120s, max 300s) and return the updated run snapshot. Pass timeout_sec <= 150 when the ACP client enforces a 180s MCP tool call timeout, so the call returns a snapshot instead of being cancelled by the client.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"run_id":          map[string]any{"type": "string", "description": "Flow run ID (optional; defaults to current session's active_flow_run_id)."},
							"timeout_sec":     map[string]any{"type": "integer", "minimum": 1, "maximum": MaxFlowWaitTimeoutSec, "description": "Maximum seconds to wait (default 120, range 1..300). Use <= 150 to stay under a 180s ACP client MCP tool call timeout."},
							"stop_on_failure": map[string]any{"type": "boolean", "description": "Return early if any node fails (default true)."},
						},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolFlowWait(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_flow_node_action",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isOrchestratorPreset(profile) || profile.EditStrategy.Mode == edit.ModeReadOnly {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_flow_node_action",
					Description: "Control a Flow DAG node: steer a running agent node, retry a failed node, skip/cancel a node, or ack a failed/skipped node. Skipping requires a non-empty reason, and skipping a running exec node via MCP is forbidden (call ace_flow_wait to keep waiting, or ace_flow_cancel to stop the run).",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"run_id":  map[string]any{"type": "string", "description": "Flow run ID (optional; defaults to current session's active_flow_run_id)."},
							"node_id": map[string]any{"type": "string"},
							"action":  map[string]any{"type": "string", "enum": []string{"steer", "retry", "skip", "cancel", "ack"}},
							"text":    map[string]any{"type": "string", "description": "Guidance text (required when action='steer')."},
							"reason":  map[string]any{"type": "string", "description": "Required explanation when action='skip'. Skipping a running exec node via MCP is forbidden."},
						},
						"required": []string{"node_id", "action"},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolFlowNodeAction(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_flow_cancel",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isOrchestratorPreset(profile) || profile.EditStrategy.Mode == edit.ModeReadOnly {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_flow_cancel",
					Description: "Cancel a running or failed Flow DAG run, stopping all active node executors.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"run_id": map[string]any{"type": "string", "description": "Flow run ID (optional; defaults to current session's active_flow_run_id)."},
						},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolFlowCancel(ctx, state, rawArgs)
			},
		},
	}
}

func (s *Server) registerFlowTools() error {
	for _, spec := range flowToolSpecs() {
		if _, exists := s.registry.Lookup(spec.Name); exists {
			continue
		}
		if err := s.registry.Register(spec); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) flowController() FlowController {
	s.mu.RLock()
	fc := s.flow
	s.mu.RUnlock()
	return fc
}

// flowNodesHaveAgent reports whether any normalized node spec spins up an ACP worker.
func flowNodesHaveAgent(nodes []FlowNodeSpec) bool {
	for _, n := range nodes {
		if strings.ToLower(strings.TrimSpace(n.Kind)) == "agent" {
			return true
		}
	}
	return false
}

// checkPlanSwarmGate enforces the per-turn plan-swarm freshness guard before a flow launch
// that would spawn kind="agent" workers. It returns ("", false) when the launch is in scope
// but allowed by this turn's own swarm credit (PlanSwarmGen, or AgentFlowGen /
// ReviewSwarmGen for add_nodes), ("", true) when the launch is allowed strictly by the
// bounded plan_swarm_exempt_max_files follow-up exemption, and a denial message otherwise,
// always before any flow side effect happens. Callers MUST NOT grant per-turn agent-flow
// credit when exempted is true, so a single bounded exempt wave can never escalate the rest
// of the turn into unlimited ace_flow_add_nodes launches.
func (s *Server) checkPlanSwarmGate(state *SessionState, toolName string, nodes []FlowNodeSpec, isAddNodes bool) (string, bool) {
	if state == nil || s.swarmController() == nil {
		return "", false
	}
	state.mu.Lock()
	ephemeral := state.EphemeralNoSessionRow
	profile := state.Profile
	sessionID := state.Policy.SessionID
	state.mu.Unlock()
	if ephemeral || !isOrchestratorPreset(profile) {
		return "", false
	}
	if !flowNodesHaveAgent(nodes) {
		return "", false
	}
	pol := s.resolveSwarmReviewPolicy(sessionID)
	if pol.PlanRounds == 0 {
		return "", false
	}
	state.mu.Lock()
	turnGen := state.ensureTurnGenLocked()
	planGen := state.PlanSwarmGen
	planClean := state.PlanSwarmClean
	planRoundsCompleted := state.PlanSwarmRoundsCompleted
	planLastActionable := state.PlanSwarmLastActionableCount
	agentGen := state.AgentFlowGen
	reviewGen := state.ReviewSwarmGen
	worktreePath := state.Policy.WorktreePath
	// A bounded follow-up exemption is only reachable once this session has really launched
	// at least one kind="agent" flow; an exec-only flow or a main-session ace_edit can never
	// widen the exemption set.
	agentFlowLaunched := state.AgentFlowGen > 0
	activeTargets := map[string]bool{}
	if isAddNodes && agentFlowLaunched && profile.WorkflowPolicy.PlanSwarmExemptMaxFiles > 0 {
		// Only paths recorded from kind="agent" flow nodes count; EditedFiles is
		// deliberately excluded so un-vetted main-session edits never unlock exemption.
		for p := range state.ActiveFlowTargetPaths {
			activeTargets[p] = true
		}
	}
	state.mu.Unlock()

	addNodesCredit := isAddNodes && (agentGen == turnGen || reviewGen == turnGen)
	allowed := false
	switch {
	case pol.PlanRounds == 1:
		allowed = planGen == turnGen || addNodesCredit
	case pol.PlanRounds > 1:
		allowed = (planGen == turnGen && (planClean || planRoundsCompleted >= pol.PlanRounds)) || addNodesCredit
		if !allowed && planGen == turnGen && !planClean && planRoundsCompleted < pol.PlanRounds {
			return fmt.Sprintf("%s: plan swarm review has completed %d/%d configured rounds with %d actionable findings; refine the plan and run another ace_swarm_start(preset=\"plan\" or preset=\"explore\") (stops early when 0 actionable findings remain)", toolName, planRoundsCompleted, pol.PlanRounds, planLastActionable), false
		}
	case pol.PlanRounds == config.SwarmReviewRoundsUnlimited:
		allowed = (planGen == turnGen && planClean) || addNodesCredit
		if !allowed && planGen == turnGen && !planClean {
			return fmt.Sprintf("%s: unlimited plan swarm review requires refining the plan and running another ace_swarm_start(preset=\"plan\" or preset=\"explore\") until 0 actionable findings remain", toolName), false
		}
	}
	if allowed {
		return "", false
	}
	if isAddNodes && agentFlowLaunched && s.planSwarmExemptAllowed(profile, nodes, worktreePath, activeTargets) {
		return "", true
	}
	return fmt.Sprintf("%s: run a read-only planning/exploration swarm via ace_swarm_start (preset=\"plan\" or preset=\"explore\") for this request before launching kind=\"agent\" implementation nodes", toolName), false
}

// planSwarmExemptAllowed reports whether a bounded follow-up ace_flow_add_nodes wave may skip
// the per-turn plan swarm. It is strictly opt-in (WorkflowPolicy.PlanSwarmExemptMaxFiles > 0),
// allows exactly one kind="agent" node, requires 1..MaxFiles canonical target paths on that
// node, and requires every one of them to already be an active flow target file recorded from
// a prior kind="agent" flow node of this session (callers must additionally prove a prior
// Plan-Swarm-authorized agent flow via state.AgentFlowGen > 0). Any new untouched file, extra
// agent node, or empty target_paths fails closed.
func (s *Server) planSwarmExemptAllowed(profile config.ModelBehaviorProfile, nodes []FlowNodeSpec, worktreePath string, activeTargets map[string]bool) bool {
	maxFiles := profile.WorkflowPolicy.PlanSwarmExemptMaxFiles
	if maxFiles <= 0 || len(activeTargets) == 0 || s.policy == nil {
		return false
	}
	var agent *FlowNodeSpec
	for i := range nodes {
		if strings.ToLower(strings.TrimSpace(nodes[i].Kind)) == "agent" {
			if agent != nil {
				return false
			}
			agent = &nodes[i]
		}
	}
	if agent == nil || len(agent.TargetPaths) == 0 {
		return false
	}
	seen := make(map[string]bool, len(agent.TargetPaths))
	for _, raw := range agent.TargetPaths {
		canon, err := s.policy.ResolveCanonicalPath(worktreePath, raw)
		if err != nil || strings.TrimSpace(canon) == "" {
			return false
		}
		if !activeTargets[canon] {
			return false
		}
		seen[canon] = true
		if len(seen) > maxFiles {
			return false
		}
	}
	return len(seen) > 0
}

// recordActiveFlowTargetPaths folds a successful flow launch's kind="agent" target_paths into
// the session's active flow target set so a later bounded follow-up wave can be exempted from
// the per-turn plan swarm. exec/select nodes never contribute (their paths are not written by
// an ACP worker), and every candidate path must pass the Policy Broker write check before it
// is recorded. When replace is true (a brand-new ace_flow_create run) the set is reset first,
// even when the new run contributes no agent targets, so ActiveFlowTargetPaths strictly
// reflects the active flow run's touched agent files.
func (s *Server) recordActiveFlowTargetPaths(state *SessionState, pctx policy.SessionContext, nodes []FlowNodeSpec, replace bool) {
	if state == nil || s.policy == nil {
		return
	}
	recorded := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if strings.ToLower(strings.TrimSpace(n.Kind)) != "agent" {
			continue
		}
		for _, raw := range n.TargetPaths {
			// Policy-denied or out-of-worktree paths are dropped on purpose: only paths an
			// agent node is actually allowed to write may widen the exemption set.
			if err := s.policy.CheckPathAccess(pctx, raw, policy.AccessWrite); err != nil {
				continue
			}
			if canon, err := s.policy.ResolveCanonicalPath(pctx.WorktreePath, raw); err == nil && strings.TrimSpace(canon) != "" {
				recorded = append(recorded, canon)
			}
		}
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	switch {
	case replace:
		state.ActiveFlowTargetPaths = make(map[string]bool, len(recorded))
	case state.ActiveFlowTargetPaths == nil:
		state.ActiveFlowTargetPaths = make(map[string]bool, len(recorded))
	}
	for _, canon := range recorded {
		state.ActiveFlowTargetPaths[canon] = true
	}
}

// recordFlowAgentCredit consumes the current turn's plan/review swarm credit once a flow
// launch containing at least one kind="agent" node succeeded. Every consumed run ID is also
// burned in CreditedSwarmRunIDs so a wait=false ("running"/"queued") swarm already spent by
// a Flow can never be re-credited by a later ace_swarm_wait("done").
func recordFlowAgentCredit(state *SessionState, nodes []FlowNodeSpec, isAddNodes bool) {
	if state == nil || !flowNodesHaveAgent(nodes) {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	turnGen := state.ensureTurnGenLocked()
	state.AgentFlowGen = turnGen
	state.ReviewSwarmClean = false
	burnSwarmRunIDLocked(state, state.PlanSwarmRunID)
	state.PlanSwarmConsumed = true
	if isAddNodes && state.ReviewSwarmGen == turnGen {
		burnSwarmRunIDLocked(state, state.ReviewSwarmRunID)
		state.ReviewSwarmConsumed = true
	}
}

// burnSwarmRunIDLocked marks a consumed/rejected swarm run ID as permanently spent so it can
// never grant a second plan or review credit. Callers must hold state.mu.
func burnSwarmRunIDLocked(state *SessionState, runID string) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return
	}
	if state.CreditedSwarmRunIDs == nil {
		state.CreditedSwarmRunIDs = make(map[string]bool)
	}
	state.CreditedSwarmRunIDs[runID] = true
}

func decodeOptionalStrictArgs(raw json.RawMessage, dst any) error {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	return decodeStrictArgs(raw, dst)
}

func (s *Server) resolveFlowRunID(ctx context.Context, fc FlowController, sessionID, explicit string) (string, error) {
	if id := strings.TrimSpace(explicit); id != "" {
		return id, nil
	}
	id, err := fc.ActiveRunForSession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("run_id is required (no active flow run linked to session %s)", sessionID)
	}
	return id, nil
}

// normalizeFlowNodeTargetPaths trims, de-duplicates, and validate-checks a node's target_paths.
// Blank entries are rejected fail-closed so a caller cannot smuggle an unvalidated path into
// the bounded follow-up exemption.
func normalizeFlowNodeTargetPaths(toolName, nodeID string, raw []string) ([]string, string) {
	if len(raw) == 0 {
		return nil, ""
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for i, p := range raw {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			return nil, fmt.Sprintf("%s: node %q target_paths[%d] must be non-empty", toolName, nodeID, i)
		}
		if seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out, ""
}

func normalizeAndValidateFlowNode(toolName string, n FlowNodeSpec) (FlowNodeSpec, string) {
	kind := strings.TrimSpace(n.Kind)
	if kind == "" {
		kind = "agent"
	}
	nodeID := strings.TrimSpace(n.ID)
	switch kind {
	case "agent":
		if strings.TrimSpace(n.PromptSpec) == "" {
			return FlowNodeSpec{}, fmt.Sprintf("%s: node %q (kind=agent) requires non-empty prompt_spec", toolName, nodeID)
		}
	case "exec":
		hasArgv := len(n.Argv) > 0 && strings.TrimSpace(n.Argv[0]) != ""
		if strings.TrimSpace(n.PromptSpec) == "" && !hasArgv {
			return FlowNodeSpec{}, fmt.Sprintf("%s: node %q (kind=exec) requires non-empty prompt_spec or argv", toolName, nodeID)
		}
	case "select":
		// prompt_spec is optional for kind="select".
	default:
		return FlowNodeSpec{}, fmt.Sprintf("%s: node %q unsupported kind %q (must be agent, exec, or select)", toolName, nodeID, kind)
	}
	n.Kind = kind
	n.Engine = strings.TrimSpace(n.Engine)
	n.Model = strings.TrimSpace(n.Model)
	n.Effort = strings.TrimSpace(n.Effort)
	n.FallbackEngine = strings.TrimSpace(n.FallbackEngine)
	n.FallbackModel = strings.TrimSpace(n.FallbackModel)
	n.FallbackEffort = strings.TrimSpace(n.FallbackEffort)
	targetPaths, pathErr := normalizeFlowNodeTargetPaths(toolName, nodeID, n.TargetPaths)
	if pathErr != "" {
		return FlowNodeSpec{}, pathErr
	}
	n.TargetPaths = targetPaths
	if n.Effort != "" && !config.IsValidEffortLevel(n.Effort) {
		return FlowNodeSpec{}, fmt.Sprintf("%s: node %q invalid effort %q (must be low, medium, high, xhigh, or max)", toolName, nodeID, n.Effort)
	}
	if n.FallbackEffort != "" && !config.IsValidEffortLevel(n.FallbackEffort) {
		return FlowNodeSpec{}, fmt.Sprintf("%s: node %q invalid fallback_effort %q (must be low, medium, high, xhigh, or max)", toolName, nodeID, n.FallbackEffort)
	}
	return n, ""
}

func (s *Server) toolFlowCreate(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	fc := s.flowController()
	if fc == nil {
		return "ace_flow_create: flow controller not configured", true
	}
	state.mu.Lock()
	pctx := state.Policy
	isFlowWorker := state.IsFlowWorker
	state.mu.Unlock()

	if isFlowWorker {
		return "ace_flow_create: refused inside an active flow worker node; execute this node directly in your assigned worktree", true
	}
	if pctx.Mode == "ask_plan" || pctx.EditStrategyMode == edit.ModeReadOnly {
		return "ace_flow_create: refused in read-only / ask_plan mode; switch to act mode to launch a flow", true
	}
	if pctx.ConsecutiveGateFailures >= 3 {
		return "ace_flow_create: refused while 3-strike edit hard lock is active; unlock session first", true
	}

	var args struct {
		Title            string         `json:"title"`
		PrimaryProjectID string         `json:"primary_project_id"`
		LinkedProjectIDs []string       `json:"linked_project_ids"`
		Nodes            []FlowNodeSpec `json:"nodes"`
		Edges            []FlowEdgeSpec `json:"edges"`
		Start            *bool          `json:"start"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return "ace_flow_create: " + err.Error(), true
	}
	title := strings.TrimSpace(args.Title)
	if title == "" {
		return "ace_flow_create: title is required", true
	}
	if len(args.Nodes) == 0 {
		return "ace_flow_create: nodes must be non-empty", true
	}

	var primaryPtr *string
	if pid := strings.TrimSpace(args.PrimaryProjectID); pid != "" {
		primaryPtr = &pid
	} else if pctx.PrimaryProjectID != nil && strings.TrimSpace(*pctx.PrimaryProjectID) != "" {
		pid := strings.TrimSpace(*pctx.PrimaryProjectID)
		primaryPtr = &pid
	}

	nodes := make([]FlowNodeSpec, len(args.Nodes))
	for i, n := range args.Nodes {
		if strings.TrimSpace(n.ProjectID) == "" && primaryPtr != nil {
			n.ProjectID = *primaryPtr
		}
		validated, errMsg := normalizeAndValidateFlowNode("ace_flow_create", n)
		if errMsg != "" {
			return errMsg, true
		}
		nodes[i] = validated
	}
	if denyMsg, _ := s.checkPlanSwarmGate(state, "ace_flow_create", nodes, false); denyMsg != "" {
		return denyMsg, true
	}

	start := true
	if args.Start != nil {
		start = *args.Start
	}

	info, err := fc.CreateAndStart(ctx, FlowCreateRequest{
		OriginSessionID:  pctx.SessionID,
		PrimaryProjectID: primaryPtr,
		LinkedProjectIDs: args.LinkedProjectIDs,
		Title:            title,
		Nodes:            nodes,
		Edges:            args.Edges,
		Start:            start,
	})
	if err != nil {
		return fmt.Sprintf("ace_flow_create: %v", err), true
	}
	recordFlowAgentCredit(state, nodes, false)
	s.recordActiveFlowTargetPaths(state, pctx, nodes, true)
	out, merr := json.Marshal(info)
	if merr != nil {
		return fmt.Sprintf("ace_flow_create: marshal result: %v", merr), true
	}
	return string(out), false
}

func (s *Server) toolFlowAddNodes(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	fc := s.flowController()
	if fc == nil {
		return "ace_flow_add_nodes: flow controller not configured", true
	}
	state.mu.Lock()
	pctx := state.Policy
	isFlowWorker := state.IsFlowWorker
	state.mu.Unlock()

	if isFlowWorker {
		return "ace_flow_add_nodes: refused inside an active flow worker node; execute this node directly in your assigned worktree", true
	}
	if pctx.Mode == "ask_plan" || pctx.EditStrategyMode == edit.ModeReadOnly {
		return "ace_flow_add_nodes: refused in read-only / ask_plan mode; switch to act mode to modify a flow", true
	}
	if pctx.ConsecutiveGateFailures >= 3 {
		return "ace_flow_add_nodes: refused while 3-strike edit hard lock is active; unlock session first", true
	}

	var args struct {
		RunID string         `json:"run_id"`
		Nodes []FlowNodeSpec `json:"nodes"`
		Edges []FlowEdgeSpec `json:"edges"`
		Start *bool          `json:"start"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return "ace_flow_add_nodes: " + err.Error(), true
	}
	if len(args.Nodes) == 0 {
		return "ace_flow_add_nodes: nodes must be non-empty", true
	}

	nodes := make([]FlowNodeSpec, len(args.Nodes))
	for i, n := range args.Nodes {
		validated, errMsg := normalizeAndValidateFlowNode("ace_flow_add_nodes", n)
		if errMsg != "" {
			return errMsg, true
		}
		nodes[i] = validated
	}
	denyMsg, exempted := s.checkPlanSwarmGate(state, "ace_flow_add_nodes", nodes, true)
	if denyMsg != "" {
		return denyMsg, true
	}

	runID, err := s.resolveFlowRunID(ctx, fc, pctx.SessionID, args.RunID)
	if err != nil {
		return fmt.Sprintf("ace_flow_add_nodes: %v", err), true
	}

	start := true
	if args.Start != nil {
		start = *args.Start
	}

	info, err := fc.AddNodes(ctx, FlowAddNodesRequest{
		RunID: runID,
		Nodes: nodes,
		Edges: args.Edges,
		Start: start,
	})
	if err != nil {
		return fmt.Sprintf("ace_flow_add_nodes: %v", err), true
	}
	if !exempted {
		// A bounded plan_swarm_exempt_max_files follow-up must never arm per-turn agent-flow
		// credit: otherwise one exempted single-file wave in turn N would unlock unlimited
		// multi-agent / untouched-file ace_flow_add_nodes launches for the rest of turn N.
		recordFlowAgentCredit(state, nodes, true)
	}
	s.recordActiveFlowTargetPaths(state, pctx, nodes, false)
	out, merr := json.Marshal(info)
	if merr != nil {
		return fmt.Sprintf("ace_flow_add_nodes: marshal result: %v", merr), true
	}
	return string(out), false
}

func (s *Server) toolFlowList(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	fc := s.flowController()
	if fc == nil {
		return "ace_flow_list: flow controller not configured", true
	}
	if state == nil {
		return "ace_flow_list: missing session state", true
	}
	var args struct {
		ActiveOnly        bool `json:"active_only"`
		OriginSessionOnly bool `json:"origin_session_only"`
	}
	if err := decodeOptionalStrictArgs(rawArgs, &args); err != nil {
		return "ace_flow_list: " + err.Error(), true
	}
	state.mu.Lock()
	sessionID := state.Policy.SessionID
	isSideSession := state.IsSideSession
	parentSessionID := strings.TrimSpace(state.ParentSessionID)
	state.mu.Unlock()

	originSID := ""
	if isSideSession {
		if parentSessionID == "" {
			return "ace_flow_list: side session is missing parent_session_id", true
		}
		originSID = parentSessionID
	} else if args.OriginSessionOnly {
		originSID = sessionID
	}
	runs, err := fc.ListRuns(ctx, args.ActiveOnly, originSID)
	if err != nil {
		return fmt.Sprintf("ace_flow_list: %v", err), true
	}
	if runs == nil {
		runs = []FlowRunSummary{}
	}
	out, merr := json.Marshal(map[string]any{"flows": runs})
	if merr != nil {
		return fmt.Sprintf("ace_flow_list: marshal result: %v", merr), true
	}
	return string(out), false
}

func (s *Server) toolFlowGet(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	fc := s.flowController()
	if fc == nil {
		return "ace_flow_get: flow controller not configured", true
	}
	if state == nil {
		return "ace_flow_get: missing session state", true
	}
	var args struct {
		RunID string `json:"run_id"`
	}
	if err := decodeOptionalStrictArgs(rawArgs, &args); err != nil {
		return "ace_flow_get: " + err.Error(), true
	}
	state.mu.Lock()
	sessionID := state.Policy.SessionID
	isSideSession := state.IsSideSession
	parentSessionID := strings.TrimSpace(state.ParentSessionID)
	state.mu.Unlock()

	lookupSessionID := sessionID
	if isSideSession {
		if parentSessionID == "" {
			return "ace_flow_get: side session is missing parent_session_id", true
		}
		lookupSessionID = parentSessionID
	}

	runID, err := s.resolveFlowRunID(ctx, fc, lookupSessionID, args.RunID)
	if err != nil {
		return fmt.Sprintf("ace_flow_get: %v", err), true
	}
	info, err := fc.GetRun(ctx, runID)
	if err != nil {
		return fmt.Sprintf("ace_flow_get: %v", err), true
	}
	if isSideSession {
		if info.OriginSessionID == nil || strings.TrimSpace(*info.OriginSessionID) != parentSessionID {
			return "ace_flow_get: flow run is not accessible from this side session", true
		}
	}
	out, merr := json.Marshal(info)
	if merr != nil {
		return fmt.Sprintf("ace_flow_get: marshal result: %v", merr), true
	}
	return string(out), false
}

func (s *Server) toolFlowWait(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	fc := s.flowController()
	if fc == nil {
		return "ace_flow_wait: flow controller not configured", true
	}
	var args struct {
		RunID         string `json:"run_id"`
		TimeoutSec    *int   `json:"timeout_sec"`
		StopOnFailure *bool  `json:"stop_on_failure"`
	}
	if err := decodeOptionalStrictArgs(rawArgs, &args); err != nil {
		return "ace_flow_wait: " + err.Error(), true
	}
	timeoutSec := DefaultFlowWaitTimeoutSec
	if args.TimeoutSec != nil {
		if *args.TimeoutSec < 1 || *args.TimeoutSec > MaxFlowWaitTimeoutSec {
			return fmt.Sprintf("ace_flow_wait: timeout_sec must be in 1..%d", MaxFlowWaitTimeoutSec), true
		}
		timeoutSec = *args.TimeoutSec
	}
	stopOnFailure := true
	if args.StopOnFailure != nil {
		stopOnFailure = *args.StopOnFailure
	}
	state.mu.Lock()
	sessionID := state.Policy.SessionID
	state.mu.Unlock()

	runID, err := s.resolveFlowRunID(ctx, fc, sessionID, args.RunID)
	if err != nil {
		return fmt.Sprintf("ace_flow_wait: %v", err), true
	}
	info, err := fc.WaitRun(ctx, runID, time.Duration(timeoutSec)*time.Second, stopOnFailure)
	if err != nil {
		return fmt.Sprintf("ace_flow_wait: %v", err), true
	}
	if info.Status == "queued" || info.Status == "running" {
		info.WaitElapsed = true
		info.StillRunning = true
		info.Hint = "Flow run is still active; call ace_flow_wait again to keep waiting. Do NOT skip running exec nodes."
	}
	out, merr := json.Marshal(info)
	if merr != nil {
		return fmt.Sprintf("ace_flow_wait: marshal result: %v", merr), true
	}
	return string(out), false
}

func (s *Server) toolFlowNodeAction(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	fc := s.flowController()
	if fc == nil {
		return "ace_flow_node_action: flow controller not configured", true
	}
	state.mu.Lock()
	pctx := state.Policy
	isFlowWorker := state.IsFlowWorker
	state.mu.Unlock()
	if isFlowWorker {
		return "ace_flow_node_action: refused inside an active flow worker node", true
	}
	if pctx.Mode == "ask_plan" || pctx.EditStrategyMode == edit.ModeReadOnly {
		return "ace_flow_node_action: refused in read-only / ask_plan mode", true
	}
	if pctx.ConsecutiveGateFailures >= 3 {
		return "ace_flow_node_action: refused while 3-strike edit hard lock is active", true
	}

	var args struct {
		RunID  string `json:"run_id"`
		NodeID string `json:"node_id"`
		Action string `json:"action"`
		Text   string `json:"text"`
		Reason string `json:"reason"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return "ace_flow_node_action: " + err.Error(), true
	}
	nodeID := strings.TrimSpace(args.NodeID)
	if nodeID == "" {
		return "ace_flow_node_action: node_id is required", true
	}
	action := strings.TrimSpace(args.Action)
	switch action {
	case "steer", "retry", "skip", "cancel", "ack":
	default:
		return fmt.Sprintf("ace_flow_node_action: unsupported action %q", action), true
	}
	if action == "steer" && strings.TrimSpace(args.Text) == "" {
		return "ace_flow_node_action: text is required for steer", true
	}
	reason := strings.TrimSpace(args.Reason)
	if action == "skip" {
		reason = strings.TrimSpace(procutil.ScrubSecrets(args.Reason))
		if reason == "" {
			return "ace_flow_node_action: reason is required for skip", true
		}
	}
	runID, err := s.resolveFlowRunID(ctx, fc, pctx.SessionID, args.RunID)
	if err != nil {
		return fmt.Sprintf("ace_flow_node_action: %v", err), true
	}
	if action == "skip" {
		info, gerr := fc.GetRun(ctx, runID)
		if gerr != nil {
			return fmt.Sprintf("ace_flow_node_action: %v", gerr), true
		}
		for _, n := range info.Nodes {
			if n.ID == nodeID && n.Kind == "exec" && n.Status == "running" {
				return fmt.Sprintf("ace_flow_node_action: cannot skip running exec node %s via MCP; call ace_flow_wait to wait or cancel instead", nodeID), true
			}
		}
	}
	res, err := fc.NodeAction(ctx, FlowNodeActionRequest{
		RunID:  runID,
		NodeID: nodeID,
		Action: action,
		Text:   args.Text,
		Reason: reason,
	})
	if err != nil {
		return fmt.Sprintf("ace_flow_node_action: %v", err), true
	}
	out, merr := json.Marshal(res)
	if merr != nil {
		return fmt.Sprintf("ace_flow_node_action: marshal result: %v", merr), true
	}
	return string(out), false
}

func (s *Server) toolFlowCancel(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	fc := s.flowController()
	if fc == nil {
		return "ace_flow_cancel: flow controller not configured", true
	}
	state.mu.Lock()
	pctx := state.Policy
	isFlowWorker := state.IsFlowWorker
	state.mu.Unlock()
	if isFlowWorker {
		return "ace_flow_cancel: refused inside an active flow worker node", true
	}
	if pctx.Mode == "ask_plan" || pctx.EditStrategyMode == edit.ModeReadOnly {
		return "ace_flow_cancel: refused in read-only / ask_plan mode", true
	}
	if pctx.ConsecutiveGateFailures >= 3 {
		return "ace_flow_cancel: refused while 3-strike edit hard lock is active", true
	}

	var args struct {
		RunID string `json:"run_id"`
	}
	if err := decodeOptionalStrictArgs(rawArgs, &args); err != nil {
		return "ace_flow_cancel: " + err.Error(), true
	}
	runID, err := s.resolveFlowRunID(ctx, fc, pctx.SessionID, args.RunID)
	if err != nil {
		return fmt.Sprintf("ace_flow_cancel: %v", err), true
	}
	if err := fc.CancelRun(ctx, runID); err != nil {
		return fmt.Sprintf("ace_flow_cancel: %v", err), true
	}
	out, merr := json.Marshal(map[string]any{
		"run_id": runID,
		"status": "cancelled",
	})
	if merr != nil {
		return fmt.Sprintf("ace_flow_cancel: marshal result: %v", merr), true
	}
	return string(out), false
}
