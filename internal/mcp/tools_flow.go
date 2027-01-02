package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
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

type flowTargetScope struct {
	projectID        string
	canonRepoPath    string
	canonProjectRoot string
	exactPlanKey     string
	projectPlanKey   string
}

func planScopeSatisfies(ps *PlanScopeState, turnGen, planRounds int) bool {
	if ps == nil || ps.Consumed || ps.PendingConsumeCount > 0 || ps.Gen != turnGen {
		return false
	}
	if strings.TrimSpace(ps.RunID) == "" && ps.RoundsCompleted == 0 {
		return false
	}
	switch {
	case planRounds == 1:
		return true
	case planRounds > 1:
		return ps.Clean || ps.RoundsCompleted >= planRounds
	case planRounds == config.SwarmReviewRoundsUnlimited:
		return ps.Clean
	default:
		return false
	}
}

func formatPlanGateDenial(toolName string, pol config.SwarmReviewPolicy, cand *PlanScopeState) string {
	if cand != nil {
		if pol.PlanRounds > 1 && !cand.Clean && cand.RoundsCompleted < pol.PlanRounds {
			return fmt.Sprintf("%s: plan swarm review has completed %d/%d configured rounds with %d actionable findings; refine the plan and run another ace_swarm_start(preset=\"plan\" or preset=\"explore\") (stops early when 0 actionable findings remain)", toolName, cand.RoundsCompleted, pol.PlanRounds, cand.LastActionableCount)
		}
		if pol.PlanRounds == config.SwarmReviewRoundsUnlimited && !cand.Clean {
			return fmt.Sprintf("%s: unlimited plan swarm review requires refining the plan and running another ace_swarm_start(preset=\"plan\" or preset=\"explore\") until 0 actionable findings remain", toolName)
		}
	}
	return fmt.Sprintf("%s: run a read-only planning/exploration swarm via ace_swarm_start (preset=\"plan\" or preset=\"explore\") for this request before launching kind=\"agent\" implementation nodes", toolName)
}

// validateFlowNodeRepoPath binds an explicit node repo_path strictly to targetProjectID's
// own root and managed worktrees (<DataDir>/worktrees/<targetProjectID>/...) using a
// project-scoped policy context (LinkedProjectPaths = nil). Empty repo_path is allowed.
func (s *Server) validateFlowNodeRepoPath(ctx context.Context, pctx policy.SessionContext, toolName, nodeID, targetProjectID, rawRepoPath string) string {
	rp := strings.TrimSpace(rawRepoPath)
	if rp == "" {
		return ""
	}
	if s.policy == nil {
		if rp != strings.TrimSpace(pctx.WorktreePath) {
			return fmt.Sprintf("%s: node %q repo_path denied by policy: policy broker not configured", toolName, nodeID)
		}
		return ""
	}
	targetRoot := s.resolveProjectRootPath(ctx, pctx, targetProjectID)
	if targetRoot == "" {
		return fmt.Sprintf("%s: node %q repo_path denied by policy: root_path could not be resolved for project %q", toolName, nodeID, strings.TrimSpace(targetProjectID))
	}
	scopedPctx := projectScopedPolicyContext(pctx, targetProjectID, targetRoot)
	checkTarget := rp
	if !filepath.IsAbs(checkTarget) {
		checkTarget = filepath.Join(targetRoot, checkTarget)
	}
	if err := s.policy.CheckPathAccess(scopedPctx, checkTarget, policy.AccessRead); err != nil {
		return fmt.Sprintf("%s: node %q repo_path denied by policy: %v", toolName, nodeID, err)
	}
	if _, err := s.policy.ResolveCanonicalPath(targetRoot, rp); err != nil {
		return fmt.Sprintf("%s: node %q repo_path denied by policy: %v", toolName, nodeID, err)
	}
	return ""
}

func (s *Server) collectFlowAgentTargets(ctx context.Context, pctx policy.SessionContext, defaultProjectID string, nodes []FlowNodeSpec) []flowTargetScope {
	seen := make(map[string]bool)
	var out []flowTargetScope
	for _, n := range nodes {
		if strings.ToLower(strings.TrimSpace(n.Kind)) != "agent" {
			continue
		}
		pid := strings.TrimSpace(n.ProjectID)
		if pid == "" {
			pid = strings.TrimSpace(defaultProjectID)
		}
		if pid == "" && pctx.PrimaryProjectID != nil {
			pid = strings.TrimSpace(*pctx.PrimaryProjectID)
		}
		canonRoot := s.resolveProjectRootPath(ctx, pctx, pid)
		isCallerPrimary := pid == "" || (pctx.PrimaryProjectID != nil && strings.TrimSpace(*pctx.PrimaryProjectID) == pid)
		baseDir := canonRoot
		if baseDir == "" && isCallerPrimary {
			baseDir = strings.TrimSpace(pctx.WorktreePath)
		}
		canonRepo := canonRoot
		if rp := strings.TrimSpace(n.RepoPath); rp != "" {
			if s.policy != nil && baseDir != "" {
				scopedPctx := projectScopedPolicyContext(pctx, pid, baseDir)
				checkTarget := rp
				if !filepath.IsAbs(checkTarget) {
					checkTarget = filepath.Join(baseDir, checkTarget)
				}
				if err := s.policy.CheckPathAccess(scopedPctx, checkTarget, policy.AccessRead); err == nil {
					canonRepo = resolveGitWorktreeRoot(s.canonicalizeScopePath(baseDir, rp))
				}
			} else if baseDir != "" {
				canonRepo = resolveGitWorktreeRoot(s.canonicalizeScopePath(baseDir, rp))
			}
		}
		dedupKey := pid + "\x00" + canonRepo
		if seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true
		out = append(out, flowTargetScope{
			projectID:        pid,
			canonRepoPath:    canonRepo,
			canonProjectRoot: canonRoot,
			exactPlanKey:     buildPlanScopeKey(pid, canonRepo, canonRoot),
			projectPlanKey:   "plan:" + pid,
		})
	}
	return out
}

func reviewScopeProjectID(scopeKey string, rs *ReviewScopeState) string {
	if rs != nil {
		if pid := strings.TrimSpace(rs.ProjectID); pid != "" {
			return pid
		}
	}
	if rest, ok := strings.CutPrefix(scopeKey, "flow:"); ok {
		if idx := strings.IndexByte(rest, ':'); idx >= 0 {
			return strings.TrimSpace(rest[:idx])
		}
		return strings.TrimSpace(rest)
	}
	if rest, ok := strings.CutPrefix(scopeKey, "wt:"); ok {
		if idx := strings.IndexByte(rest, ':'); idx >= 0 {
			return strings.TrimSpace(rest[:idx])
		}
		return strings.TrimSpace(rest)
	}
	return ""
}

func reviewScopeBelongsToFlow(scopeKey string, rs *ReviewScopeState, runID, targetProjectID string, existingFlowWorktrees, existingFlowRepos map[string]bool) bool {
	if rs == nil {
		return false
	}
	targetProj := strings.TrimSpace(targetProjectID)
	scopeProj := reviewScopeProjectID(scopeKey, rs)
	if targetProj != "" || scopeProj != "" {
		if scopeProj != targetProj {
			return false
		}
	}
	runID = strings.TrimSpace(runID)
	if runID != "" && strings.TrimSpace(rs.FlowRunID) != "" {
		return strings.TrimSpace(rs.FlowRunID) == runID
	}
	if runID != "" && strings.HasPrefix(scopeKey, "flow:") {
		return strings.HasSuffix(scopeKey, ":"+runID)
	}
	rest, ok := strings.CutPrefix(scopeKey, "wt:")
	if !ok {
		return false
	}
	scopeWT := ""
	if idx := strings.IndexByte(rest, ':'); idx >= 0 {
		scopeWT = rest[idx+1:]
	}
	wt := resolveGitWorktreeRoot(rs.WorktreePath)
	if wt == "" {
		wt = resolveGitWorktreeRoot(scopeWT)
	}
	if wt == "" {
		return false
	}
	return existingFlowWorktrees[wt] || existingFlowRepos[wt]
}

// planConsumeLatch binds a PendingConsumeCount latch to the exact *PlanScopeState pointer
// and snapshots its active run IDs at gate-check time so rollbacks and commits never mutate
// a brand-new post-turn or post-rewind *PlanScopeState at the same map key.
type planConsumeLatch struct {
	scopeKey    string
	scope       *PlanScopeState
	runID       string
	inFlightIDs []string
}

type reviewConsumeSnap struct {
	scopeKey    string
	scope       *ReviewScopeState
	runID       string
	inFlightIDs []string
}

func latchPlanScopeLocked(scopeKey string, ps *PlanScopeState) planConsumeLatch {
	ps.PendingConsumeCount++
	var inFlight []string
	if len(ps.InFlightRunIDs) > 0 {
		inFlight = make([]string, 0, len(ps.InFlightRunIDs))
		for id := range ps.InFlightRunIDs {
			inFlight = append(inFlight, id)
		}
	}
	return planConsumeLatch{
		scopeKey:    scopeKey,
		scope:       ps,
		runID:       strings.TrimSpace(ps.RunID),
		inFlightIDs: inFlight,
	}
}

func snapshotReviewScopeLocked(scopeKey string, rs *ReviewScopeState) reviewConsumeSnap {
	var inFlight []string
	if len(rs.InFlightRunIDs) > 0 {
		inFlight = make([]string, 0, len(rs.InFlightRunIDs))
		for id := range rs.InFlightRunIDs {
			inFlight = append(inFlight, id)
		}
	}
	return reviewConsumeSnap{
		scopeKey:    scopeKey,
		scope:       rs,
		runID:       strings.TrimSpace(rs.RunID),
		inFlightIDs: inFlight,
	}
}

func releasePlanConsumeLatch(state *SessionState, latches []planConsumeLatch) {
	if state == nil || len(latches) == 0 {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	for _, l := range latches {
		if l.scope != nil && l.scope.PendingConsumeCount > 0 {
			l.scope.PendingConsumeCount--
		}
	}
}

// checkPlanSwarmGateForCreate atomically enforces the per-target plan-swarm freshness guard
// before ace_flow_create spawns kind="agent" workers. Every distinct (projectID, canonRepoPath)
// target must be either exempt (plan_rounds=0) or backed by an unconsumed, unlatched
// PlanScopeState matching exact "plan:<proj>:<canonRepoPath>" or project-wide "plan:<proj>".
// On success, it atomically increments PendingConsumeCount on all matched *PlanScopeState
// pointers under one state.mu acquisition and returns the snapshotted gateTurnGen and gateRewindEpoch.
func (s *Server) checkPlanSwarmGateForCreate(ctx context.Context, state *SessionState, pctx policy.SessionContext, toolName, defaultProjectID string, nodes []FlowNodeSpec) (string, []planConsumeLatch, int, uint64) {
	if state == nil {
		return "", nil, 0, 0
	}
	state.mu.Lock()
	ephemeral := state.EphemeralNoSessionRow
	profile := state.Profile
	sessionID := state.Policy.SessionID
	rewindEpoch := state.RewindEpoch
	state.mu.Unlock()
	if s.swarmController() == nil || ephemeral || !isOrchestratorPreset(profile) || !flowNodesHaveAgent(nodes) {
		return "", nil, 0, rewindEpoch
	}
	targets := s.collectFlowAgentTargets(ctx, pctx, defaultProjectID, nodes)
	pols := make([]config.SwarmReviewPolicy, len(targets))
	for i, tgt := range targets {
		pols[i] = s.resolveSwarmReviewPolicy(sessionID, tgt.projectID)
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	turnGen := state.ensureTurnGenLocked()
	gateRewindEpoch := state.RewindEpoch
	matchedKeys := make([]string, 0, len(targets))
	matchedSet := make(map[string]bool)
	for i, tgt := range targets {
		pol := pols[i]
		if pol.PlanRounds == 0 {
			continue
		}
		psExact := state.PlanScopes[tgt.exactPlanKey]
		var psProj *PlanScopeState
		if tgt.exactPlanKey != tgt.projectPlanKey {
			psProj = state.PlanScopes[tgt.projectPlanKey]
		}
		var matchedKey string
		switch {
		case planScopeSatisfies(psExact, turnGen, pol.PlanRounds):
			matchedKey = tgt.exactPlanKey
		case planScopeSatisfies(psProj, turnGen, pol.PlanRounds):
			matchedKey = tgt.projectPlanKey
		default:
			var cand *PlanScopeState
			if psExact != nil && !psExact.Consumed && psExact.PendingConsumeCount == 0 && psExact.Gen == turnGen {
				cand = psExact
			} else if psProj != nil && !psProj.Consumed && psProj.PendingConsumeCount == 0 && psProj.Gen == turnGen {
				cand = psProj
			}
			return formatPlanGateDenial(toolName, pol, cand), nil, 0, gateRewindEpoch
		}
		if matchedKey != "" && !matchedSet[matchedKey] {
			matchedSet[matchedKey] = true
			matchedKeys = append(matchedKeys, matchedKey)
		}
	}
	latches := make([]planConsumeLatch, 0, len(matchedKeys))
	for _, pk := range matchedKeys {
		if ps := state.PlanScopes[pk]; ps != nil {
			latches = append(latches, latchPlanScopeLocked(pk, ps))
		}
	}
	return "", latches, turnGen, gateRewindEpoch
}

type addNodesGateResult struct {
	denyMsg           string
	exempted          bool
	matchedPlanLatch  []planConsumeLatch
	matchedReviews    []reviewConsumeSnap
	authorizedTargets map[string]int
	gateTurnGen       int
	gateRewindEpoch   uint64
}

// checkPlanSwarmGateForAddNodes enforces the per-target plan/review/flow gate for
// ace_flow_add_nodes against the specific target runID.
func (s *Server) checkPlanSwarmGateForAddNodes(
	ctx context.Context,
	state *SessionState,
	pctx policy.SessionContext,
	toolName, runID, flowProjectID string,
	existingFlowWorktrees, existingFlowRepos map[string]bool,
	nodes []FlowNodeSpec,
) addNodesGateResult {
	if state == nil {
		return addNodesGateResult{}
	}
	state.mu.Lock()
	ephemeral := state.EphemeralNoSessionRow
	profile := state.Profile
	sessionID := state.Policy.SessionID
	rewindEpoch := state.RewindEpoch
	state.mu.Unlock()
	if s.swarmController() == nil || ephemeral || !isOrchestratorPreset(profile) || !flowNodesHaveAgent(nodes) {
		return addNodesGateResult{gateRewindEpoch: rewindEpoch}
	}
	targets := s.collectFlowAgentTargets(ctx, pctx, flowProjectID, nodes)
	pols := make([]config.SwarmReviewPolicy, len(targets))
	for i, tgt := range targets {
		pols[i] = s.resolveSwarmReviewPolicy(sessionID, tgt.projectID)
	}

	matchedPlanSet := make(map[string]bool)
	matchedReviewSet := make(map[string]bool)
	var matchedPlanKeys []string
	var matchedReviewKeys []string
	authTargets := make(map[string]int)
	var firstDeny string

	state.mu.Lock()
	turnGen := state.ensureTurnGenLocked()
	gateRewindEpoch := state.RewindEpoch
	fs := state.FlowScopes[runID]
	for i, tgt := range targets {
		pol := pols[i]
		if pol.PlanRounds == 0 {
			continue
		}
		allowed := false
		if fs != nil && len(fs.AuthorizedTargets) > 0 {
			if fs.AuthorizedTargets[tgt.exactPlanKey] == turnGen {
				allowed = true
				authTargets[tgt.exactPlanKey] = turnGen
			} else if fs.AuthorizedTargets[tgt.projectPlanKey] == turnGen {
				allowed = true
				authTargets[tgt.projectPlanKey] = turnGen
			}
		}
		if !allowed {
			for rKey, rs := range state.ReviewScopes {
				if rs != nil && rs.Gen == turnGen && (strings.TrimSpace(rs.RunID) != "" || rs.RoundsCompleted > 0) &&
					reviewScopeBelongsToFlow(rKey, rs, runID, tgt.projectID, existingFlowWorktrees, existingFlowRepos) {
					allowed = true
					if !matchedReviewSet[rKey] {
						matchedReviewSet[rKey] = true
						matchedReviewKeys = append(matchedReviewKeys, rKey)
					}
					authTargets[tgt.exactPlanKey] = turnGen
				}
			}
		}
		if !allowed {
			psExact := state.PlanScopes[tgt.exactPlanKey]
			var psProj *PlanScopeState
			if tgt.exactPlanKey != tgt.projectPlanKey {
				psProj = state.PlanScopes[tgt.projectPlanKey]
			}
			switch {
			case planScopeSatisfies(psExact, turnGen, pol.PlanRounds):
				allowed = true
				if !matchedPlanSet[tgt.exactPlanKey] {
					matchedPlanSet[tgt.exactPlanKey] = true
					matchedPlanKeys = append(matchedPlanKeys, tgt.exactPlanKey)
				}
				authTargets[tgt.exactPlanKey] = turnGen
			case planScopeSatisfies(psProj, turnGen, pol.PlanRounds):
				allowed = true
				if !matchedPlanSet[tgt.projectPlanKey] {
					matchedPlanSet[tgt.projectPlanKey] = true
					matchedPlanKeys = append(matchedPlanKeys, tgt.projectPlanKey)
				}
				authTargets[tgt.projectPlanKey] = turnGen
			default:
				if firstDeny == "" {
					var cand *PlanScopeState
					if psExact != nil && !psExact.Consumed && psExact.PendingConsumeCount == 0 && psExact.Gen == turnGen {
						cand = psExact
					} else if psProj != nil && !psProj.Consumed && psProj.PendingConsumeCount == 0 && psProj.Gen == turnGen {
						cand = psProj
					}
					firstDeny = formatPlanGateDenial(toolName, pol, cand)
				}
			}
		}
	}
	if firstDeny == "" {
		planLatches := make([]planConsumeLatch, 0, len(matchedPlanKeys))
		for _, pk := range matchedPlanKeys {
			if ps := state.PlanScopes[pk]; ps != nil {
				planLatches = append(planLatches, latchPlanScopeLocked(pk, ps))
			}
		}
		reviewSnaps := make([]reviewConsumeSnap, 0, len(matchedReviewKeys))
		for _, rk := range matchedReviewKeys {
			if rs := state.ReviewScopes[rk]; rs != nil {
				reviewSnaps = append(reviewSnaps, snapshotReviewScopeLocked(rk, rs))
			}
		}
		state.mu.Unlock()
		return addNodesGateResult{
			matchedPlanLatch:  planLatches,
			matchedReviews:    reviewSnaps,
			authorizedTargets: authTargets,
			gateTurnGen:       turnGen,
			gateRewindEpoch:   gateRewindEpoch,
		}
	}

	// Bounded follow-up exemption matches strictly against FlowScopes[runID].ActiveTargetPaths
	// resolved against that Flow/project's worktree root, NEVER another Flow's targets.
	flowAgentLaunched := fs != nil && (len(fs.AuthorizedTargets) > 0 || fs.HasLaunchedAgent || fs.AgentFlowGen > 0)
	var activeTargets map[string]bool
	if flowAgentLaunched && profile.WorkflowPolicy.PlanSwarmExemptMaxFiles > 0 && len(fs.ActiveTargetPaths) > 0 {
		activeTargets = make(map[string]bool, len(fs.ActiveTargetPaths))
		for p := range fs.ActiveTargetPaths {
			activeTargets[p] = true
		}
	}
	state.mu.Unlock()

	if flowAgentLaunched && len(activeTargets) > 0 {
		exemptRoot := pctx.WorktreePath
		exemptPID := flowProjectID
		if len(targets) == 1 {
			if targets[0].canonRepoPath != "" {
				exemptRoot = targets[0].canonRepoPath
			}
			if targets[0].projectID != "" {
				exemptPID = targets[0].projectID
			}
		}
		targetPctx := projectScopedPolicyContext(pctx, exemptPID, exemptRoot)
		if s.planSwarmExemptAllowed(profile, targetPctx, nodes, exemptRoot, activeTargets) {
			return addNodesGateResult{exempted: true, gateRewindEpoch: gateRewindEpoch}
		}
	}
	return addNodesGateResult{denyMsg: firstDeny, gateRewindEpoch: gateRewindEpoch}
}

// planSwarmExemptAllowed reports whether a bounded follow-up ace_flow_add_nodes wave may skip
// the per-turn plan swarm. It is strictly opt-in (WorkflowPolicy.PlanSwarmExemptMaxFiles > 0),
// allows exactly one kind="agent" node, requires 1..MaxFiles canonical target paths on that
// node, requires every canonical target path to stay inside the target node's worktree
// boundary (both pathHasDirPrefix against canonical worktree root and Policy Broker
// CheckPathAccess write check under targetPctx), and requires every one of them to already be
// an active flow target file recorded from a prior kind="agent" flow node of this Flow run
// (callers must additionally prove a prior Plan-Swarm-authorized agent flow via
// FlowScopeState.HasLaunchedAgent / AuthorizedTargets). Any new untouched file, cross-worktree
// or cross-project path, extra agent node, or empty target_paths fails closed.
func (s *Server) planSwarmExemptAllowed(profile config.ModelBehaviorProfile, targetPctx policy.SessionContext, nodes []FlowNodeSpec, worktreePath string, activeTargets map[string]bool) bool {
	maxFiles := profile.WorkflowPolicy.PlanSwarmExemptMaxFiles
	if maxFiles <= 0 || len(activeTargets) == 0 || s.policy == nil {
		return false
	}
	canonWT, err := s.policy.ResolveCanonicalPath("", worktreePath)
	if err != nil || strings.TrimSpace(canonWT) == "" {
		return false
	}
	exemptRoot := resolveGitWorktreeRoot(canonWT)
	if exemptRoot == "" {
		return false
	}
	targetPctx.WorktreePath = exemptRoot
	targetPctx.LinkedProjectPaths = nil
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
		if !pathHasDirPrefix(canon, exemptRoot) {
			return false
		}
		if err := s.policy.CheckPathAccess(targetPctx, canon, policy.AccessWrite); err != nil {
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

// collectValidatedAgentTargetPaths resolves and Policy-Broker-validates target_paths from
// kind="agent" nodes against each node's policy-validated target project/repo worktree root.
// An invalid or unauthorized n.RepoPath fails closed and never widens nodePctx.WorktreePath.
// exec/select nodes never contribute.
func (s *Server) collectValidatedAgentTargetPaths(ctx context.Context, pctx policy.SessionContext, defaultProjectID string, nodes []FlowNodeSpec) map[string]bool {
	out := make(map[string]bool)
	if s.policy == nil {
		return out
	}
	for _, n := range nodes {
		if strings.ToLower(strings.TrimSpace(n.Kind)) != "agent" || len(n.TargetPaths) == 0 {
			continue
		}
		pid := strings.TrimSpace(n.ProjectID)
		if pid == "" {
			pid = strings.TrimSpace(defaultProjectID)
		}
		if pid == "" && pctx.PrimaryProjectID != nil {
			pid = strings.TrimSpace(*pctx.PrimaryProjectID)
		}
		canonRoot := s.resolveProjectRootPath(ctx, pctx, pid)
		isCallerPrimary := pid == "" || (pctx.PrimaryProjectID != nil && strings.TrimSpace(*pctx.PrimaryProjectID) == pid)
		baseRoot := canonRoot
		if baseRoot == "" && isCallerPrimary {
			baseRoot = strings.TrimSpace(pctx.WorktreePath)
		}
		if baseRoot == "" {
			continue
		}
		basePctx := projectScopedPolicyContext(pctx, pid, baseRoot)
		nodeRoot := baseRoot
		nodePctx := basePctx
		if rp := strings.TrimSpace(n.RepoPath); rp != "" {
			checkTarget := rp
			if !filepath.IsAbs(checkTarget) {
				checkTarget = filepath.Join(baseRoot, checkTarget)
			}
			if err := s.policy.CheckPathAccess(basePctx, checkTarget, policy.AccessRead); err != nil {
				continue
			}
			canonRP, err := s.policy.ResolveCanonicalPath(baseRoot, rp)
			if err != nil || strings.TrimSpace(canonRP) == "" {
				continue
			}
			nodeRoot = filepath.Clean(canonRP)
			nodePctx = projectScopedPolicyContext(pctx, pid, nodeRoot)
		}
		for _, raw := range n.TargetPaths {
			if err := s.policy.CheckPathAccess(nodePctx, raw, policy.AccessWrite); err != nil {
				continue
			}
			if canon, err := s.policy.ResolveCanonicalPath(nodeRoot, raw); err == nil && strings.TrimSpace(canon) != "" {
				out[canon] = true
			}
		}
	}
	return out
}

func (s *Server) collectFlowPathsFromNodes(ctx context.Context, pctx policy.SessionContext, defaultProjectID string, specs []FlowNodeSpec, infoNodes []FlowNodeInfo) (projectIDs, worktrees, repos map[string]bool) {
	projectIDs = make(map[string]bool)
	worktrees = make(map[string]bool)
	repos = make(map[string]bool)
	addProj := func(pid string) string {
		pid = strings.TrimSpace(pid)
		if pid == "" {
			pid = strings.TrimSpace(defaultProjectID)
		}
		if pid == "" && pctx.PrimaryProjectID != nil {
			pid = strings.TrimSpace(*pctx.PrimaryProjectID)
		}
		if pid != "" {
			projectIDs[pid] = true
		}
		return s.resolveProjectRootPath(ctx, pctx, pid)
	}
	for _, n := range specs {
		canonRoot := addProj(n.ProjectID)
		base := canonRoot
		if base == "" {
			base = strings.TrimSpace(pctx.WorktreePath)
		}
		if rp := strings.TrimSpace(n.RepoPath); rp != "" {
			if cp := resolveGitWorktreeRoot(s.canonicalizeScopePath(base, rp)); cp != "" {
				repos[cp] = true
			}
		} else if canonRoot != "" {
			repos[canonRoot] = true
		}
	}
	for _, n := range infoNodes {
		pid := ""
		if n.ProjectID != nil {
			pid = *n.ProjectID
		}
		canonRoot := addProj(pid)
		base := canonRoot
		if base == "" {
			base = strings.TrimSpace(pctx.WorktreePath)
		}
		hasExplicitPath := false
		if wt := strings.TrimSpace(n.WorktreePath); wt != "" {
			hasExplicitPath = true
			if cp := resolveGitWorktreeRoot(s.canonicalizeScopePath(base, wt)); cp != "" {
				worktrees[cp] = true
			}
		}
		if rp := strings.TrimSpace(n.RepoPath); rp != "" {
			hasExplicitPath = true
			if cp := resolveGitWorktreeRoot(s.canonicalizeScopePath(base, rp)); cp != "" {
				repos[cp] = true
			}
		}
		if !hasExplicitPath && canonRoot != "" {
			repos[canonRoot] = true
		}
	}
	return projectIDs, worktrees, repos
}

func collectAgentNodeProjectIDs(pctx policy.SessionContext, defaultProjectID string, nodes []FlowNodeSpec) map[string]bool {
	out := make(map[string]bool)
	for _, n := range nodes {
		if strings.ToLower(strings.TrimSpace(n.Kind)) != "agent" {
			continue
		}
		pid := strings.TrimSpace(n.ProjectID)
		if pid == "" {
			pid = strings.TrimSpace(defaultProjectID)
		}
		if pid == "" && pctx.PrimaryProjectID != nil {
			pid = strings.TrimSpace(*pctx.PrimaryProjectID)
		}
		out[pid] = true
	}
	return out
}

func consumePlanLatchLocked(state *SessionState, l planConsumeLatch) {
	ps := l.scope
	if ps == nil {
		return
	}
	ps.Consumed = true
	if ps.ConsumedRunIDs == nil {
		ps.ConsumedRunIDs = make(map[string]bool)
	}
	mark := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		// Keep active wait=false runs in InFlightRunIDs until terminal/revoked (preserving
		// plan_rounds concurrency enforcement), while marking them in ConsumedRunIDs so a
		// later ace_swarm_wait releases and burns them WITHOUT resurrecting Consumed=false.
		if ps.InFlightRunIDs[id] {
			ps.ConsumedRunIDs[id] = true
		} else {
			burnSwarmRunIDLocked(state, id)
		}
	}
	mark(l.runID)
	mark(ps.RunID)
	for _, id := range l.inFlightIDs {
		mark(id)
	}
}

func consumeReviewSnapLocked(state *SessionState, r reviewConsumeSnap) {
	rs := r.scope
	if rs == nil {
		return
	}
	rs.Consumed = true
	if rs.ConsumedRunIDs == nil {
		rs.ConsumedRunIDs = make(map[string]bool)
	}
	mark := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		// Do NOT delete active wait=false runs from InFlightRunIDs or prematurely burn them
		// before their eventual ace_swarm_wait counts RoundsCompleted++ and computes Clean;
		// mark ConsumedRunIDs so completion keeps Consumed=true and cannot grant a 2nd credit.
		if rs.InFlightRunIDs[id] {
			rs.ConsumedRunIDs[id] = true
		} else {
			burnSwarmRunIDLocked(state, id)
		}
	}
	mark(r.runID)
	mark(rs.RunID)
	for _, id := range r.inFlightIDs {
		mark(id)
	}
}

// recordFlowCreateSuccess updates FlowScopes[info.ID] (without wiping other Flows' scopes),
// releases pending plan consumption latches on their exact *PlanScopeState pointers,
// consumes ONLY the matched PlanScopes, records per-target AuthorizedTargets at gateTurnGen,
// and clears Clean=false ONLY on ReviewScopes matching the newly created Flow's agent targets
// when it contains kind="agent" nodes. If a rewind occurred while CreateAndStart was in flight,
// latches are released without mutating post-rewind live scopes.
func (s *Server) recordFlowCreateSuccess(
	ctx context.Context,
	state *SessionState,
	pctx policy.SessionContext,
	primaryProjectID string,
	nodes []FlowNodeSpec,
	info FlowRunInfo,
	matchedLatches []planConsumeLatch,
	gateTurnGen int,
	gateRewindEpoch uint64,
) {
	if state == nil {
		return
	}
	hasAgent := flowNodesHaveAgent(nodes)
	_, worktrees, repos := s.collectFlowPathsFromNodes(ctx, pctx, primaryProjectID, nodes, info.Nodes)
	agentProjIDs := collectAgentNodeProjectIDs(pctx, primaryProjectID, nodes)
	targets := s.collectValidatedAgentTargetPaths(ctx, pctx, primaryProjectID, nodes)

	state.mu.Lock()
	defer state.mu.Unlock()
	state.ensureScopesLocked()

	for _, l := range matchedLatches {
		if l.scope != nil && l.scope.PendingConsumeCount > 0 {
			l.scope.PendingConsumeCount--
		}
	}
	if state.RewindEpoch != gateRewindEpoch {
		return
	}

	runID := strings.TrimSpace(info.ID)
	authTargets := make(map[string]int, len(matchedLatches))
	if hasAgent && gateTurnGen > 0 {
		for _, l := range matchedLatches {
			if l.scopeKey != "" {
				authTargets[l.scopeKey] = gateTurnGen
			}
		}
	}
	hasAuthorizedAgent := len(authTargets) > 0
	if runID != "" {
		agentGen := 0
		if hasAuthorizedAgent {
			agentGen = gateTurnGen
		}
		state.FlowScopes[runID] = &FlowScopeState{
			RunID:             runID,
			ProjectID:         strings.TrimSpace(primaryProjectID),
			AgentFlowGen:      agentGen,
			HasLaunchedAgent:  hasAuthorizedAgent,
			AuthorizedTargets: authTargets,
			RepoPaths:         repos,
			WorktreePaths:     worktrees,
			ActiveTargetPaths: targets,
		}
	}
	if !hasAgent {
		return
	}
	for _, l := range matchedLatches {
		consumePlanLatchLocked(state, l)
	}
	for rKey, rs := range state.ReviewScopes {
		if rs == nil || !rs.Clean {
			continue
		}
		for pid := range agentProjIDs {
			if reviewScopeBelongsToFlow(rKey, rs, runID, pid, worktrees, repos) {
				rs.Clean = false
				break
			}
		}
	}
}

// recordFlowAddNodesSuccess updates FlowScopes[runID], releases latches and consumes matched
// plan/review credits unless exempted, records per-target AuthorizedTargets at gateTurnGen,
// and clears Clean=false ONLY on ReviewScopes matching the added agent projects and post-merge
// flow worktrees/repos.
func (s *Server) recordFlowAddNodesSuccess(
	ctx context.Context,
	state *SessionState,
	pctx policy.SessionContext,
	runID, flowProjectID string,
	existingFlowWorktrees, existingFlowRepos map[string]bool,
	nodes []FlowNodeSpec,
	info FlowRunInfo,
	gateRes addNodesGateResult,
) {
	if state == nil || !flowNodesHaveAgent(nodes) {
		return
	}
	_, worktrees, repos := s.collectFlowPathsFromNodes(ctx, pctx, flowProjectID, nodes, info.Nodes)
	addedAgentProjIDs := collectAgentNodeProjectIDs(pctx, flowProjectID, nodes)
	targets := s.collectValidatedAgentTargetPaths(ctx, pctx, flowProjectID, nodes)

	state.mu.Lock()
	defer state.mu.Unlock()
	state.ensureScopesLocked()

	for _, l := range gateRes.matchedPlanLatch {
		if l.scope != nil && l.scope.PendingConsumeCount > 0 {
			l.scope.PendingConsumeCount--
		}
	}
	if state.RewindEpoch != gateRes.gateRewindEpoch {
		return
	}

	fs := state.FlowScopes[runID]
	if fs == nil {
		fs = &FlowScopeState{
			RunID:             runID,
			ProjectID:         strings.TrimSpace(flowProjectID),
			AuthorizedTargets: make(map[string]int),
			RepoPaths:         make(map[string]bool),
			WorktreePaths:     make(map[string]bool),
			ActiveTargetPaths: make(map[string]bool),
		}
		state.FlowScopes[runID] = fs
	}
	if fs.AuthorizedTargets == nil {
		fs.AuthorizedTargets = make(map[string]int)
	}
	if fs.RepoPaths == nil {
		fs.RepoPaths = make(map[string]bool)
	}
	if fs.WorktreePaths == nil {
		fs.WorktreePaths = make(map[string]bool)
	}
	if fs.ActiveTargetPaths == nil {
		fs.ActiveTargetPaths = make(map[string]bool)
	}
	for p := range repos {
		fs.RepoPaths[p] = true
	}
	for p := range worktrees {
		fs.WorktreePaths[p] = true
	}
	for p := range targets {
		fs.ActiveTargetPaths[p] = true
	}
	if !gateRes.exempted {
		// Bounded plan_swarm_exempt_max_files follow-ups must NEVER arm AuthorizedTargets or AgentFlowGen.
		for k, gen := range gateRes.authorizedTargets {
			if k != "" && gen > 0 {
				fs.AuthorizedTargets[k] = gen
			}
		}
		if len(gateRes.authorizedTargets) > 0 && gateRes.gateTurnGen > 0 {
			fs.HasLaunchedAgent = true
			fs.AgentFlowGen = gateRes.gateTurnGen
		}
		for _, l := range gateRes.matchedPlanLatch {
			consumePlanLatchLocked(state, l)
		}
		for _, r := range gateRes.matchedReviews {
			consumeReviewSnapLocked(state, r)
		}
	}
	// Clear Clean=false on ReviewScopes matching added agent projects and POST-merge flow paths
	// so newly targeted worktrees/repos also have stale Clean=true invalidated.
	mergedWorktrees := make(map[string]bool, len(existingFlowWorktrees)+len(fs.WorktreePaths))
	for p := range existingFlowWorktrees {
		mergedWorktrees[p] = true
	}
	for p := range fs.WorktreePaths {
		mergedWorktrees[p] = true
	}
	mergedRepos := make(map[string]bool, len(existingFlowRepos)+len(fs.RepoPaths))
	for p := range existingFlowRepos {
		mergedRepos[p] = true
	}
	for p := range fs.RepoPaths {
		mergedRepos[p] = true
	}
	for rKey, rs := range state.ReviewScopes {
		if rs == nil || !rs.Clean {
			continue
		}
		for pid := range addedAgentProjIDs {
			if reviewScopeBelongsToFlow(rKey, rs, runID, pid, mergedWorktrees, mergedRepos) {
				rs.Clean = false
				break
			}
		}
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

// resolveFlowRunIDForMutation fails closed on ListRuns errors, multi-active-flow ambiguity,
// GetRun errors, and nil/empty/mismatched OriginSessionID ownership. When explicit run_id
// is provided, it also returns the fetched FlowRunInfo so callers avoid redundant lookups.
func (s *Server) resolveFlowRunIDForMutation(ctx context.Context, fc FlowController, sessionID, explicit string) (string, *FlowRunInfo, error) {
	if id := strings.TrimSpace(explicit); id != "" {
		info, err := fc.GetRun(ctx, id)
		if err != nil {
			return "", nil, err
		}
		callerSID := strings.TrimSpace(sessionID)
		if callerSID == "" || info.OriginSessionID == nil || strings.TrimSpace(*info.OriginSessionID) == "" || strings.TrimSpace(*info.OriginSessionID) != callerSID {
			return "", nil, fmt.Errorf("run_id denied by policy: flow run does not belong to this session")
		}
		return id, &info, nil
	}
	runs, err := fc.ListRuns(ctx, true, sessionID)
	if err != nil {
		return "", nil, err
	}
	if len(runs) >= 2 {
		ids := make([]string, 0, len(runs))
		for _, r := range runs {
			if rid := strings.TrimSpace(r.ID); rid != "" {
				ids = append(ids, rid)
			}
		}
		return "", nil, fmt.Errorf("multiple active flow runs (%d: %s) exist for session %s; specify run_id explicitly", len(runs), strings.Join(ids, ", "), sessionID)
	}
	id, err := s.resolveFlowRunID(ctx, fc, sessionID, "")
	if err != nil {
		return "", nil, err
	}
	return id, nil, nil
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
	if state.Policy.PrimaryProjectID != nil {
		pidCopy := *state.Policy.PrimaryProjectID
		pctx.PrimaryProjectID = &pidCopy
	}
	if len(state.Policy.LinkedProjectPaths) > 0 {
		pctx.LinkedProjectPaths = append([]string(nil), state.Policy.LinkedProjectPaths...)
	}
	var linkedProjectIDs []string
	if len(state.LinkedProjectIDs) > 0 {
		linkedProjectIDs = append([]string(nil), state.LinkedProjectIDs...)
	}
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
	primaryPID := ""
	if pid := strings.TrimSpace(args.PrimaryProjectID); pid != "" {
		if err := s.authorizeSwarmProject(ctx, pctx, linkedProjectIDs, pid); err != nil {
			return "ace_flow_create: primary_project_id denied by policy: " + err.Error(), true
		}
		primaryPtr = &pid
		primaryPID = pid
	} else if pctx.PrimaryProjectID != nil && strings.TrimSpace(*pctx.PrimaryProjectID) != "" {
		pid := strings.TrimSpace(*pctx.PrimaryProjectID)
		primaryPtr = &pid
		primaryPID = pid
	}

	var validatedLinkedIDs []string
	if len(args.LinkedProjectIDs) > 0 {
		validatedLinkedIDs = make([]string, 0, len(args.LinkedProjectIDs))
		for _, rawLID := range args.LinkedProjectIDs {
			lid := strings.TrimSpace(rawLID)
			if lid == "" {
				continue
			}
			if err := s.authorizeSwarmProject(ctx, pctx, linkedProjectIDs, lid); err != nil {
				return fmt.Sprintf("ace_flow_create: linked_project_ids %q denied by policy: %v", lid, err), true
			}
			validatedLinkedIDs = append(validatedLinkedIDs, lid)
		}
	}

	nodes := make([]FlowNodeSpec, len(args.Nodes))
	for i, n := range args.Nodes {
		n.ProjectID = strings.TrimSpace(n.ProjectID)
		if n.ProjectID == "" && primaryPtr != nil {
			n.ProjectID = *primaryPtr
		}
		validated, errMsg := normalizeAndValidateFlowNode("ace_flow_create", n)
		if errMsg != "" {
			return errMsg, true
		}
		if validated.ProjectID != "" {
			if err := s.authorizeSwarmProject(ctx, pctx, linkedProjectIDs, validated.ProjectID); err != nil {
				return fmt.Sprintf("ace_flow_create: node %q project_id denied by policy: %v", validated.ID, err), true
			}
		}
		if errMsg := s.validateFlowNodeRepoPath(ctx, pctx, "ace_flow_create", validated.ID, validated.ProjectID, validated.RepoPath); errMsg != "" {
			return errMsg, true
		}
		nodes[i] = validated
	}
	denyMsg, matchedLatches, gateTurnGen, gateRewindEpoch := s.checkPlanSwarmGateForCreate(ctx, state, pctx, "ace_flow_create", primaryPID, nodes)
	if denyMsg != "" {
		return denyMsg, true
	}

	start := true
	if args.Start != nil {
		start = *args.Start
	}

	info, err := fc.CreateAndStart(ctx, FlowCreateRequest{
		OriginSessionID:  pctx.SessionID,
		PrimaryProjectID: primaryPtr,
		LinkedProjectIDs: validatedLinkedIDs,
		Title:            title,
		Nodes:            nodes,
		Edges:            args.Edges,
		Start:            start,
	})
	if err != nil {
		releasePlanConsumeLatch(state, matchedLatches)
		return fmt.Sprintf("ace_flow_create: %v", err), true
	}
	s.recordFlowCreateSuccess(ctx, state, pctx, primaryPID, nodes, info, matchedLatches, gateTurnGen, gateRewindEpoch)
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
	if state.Policy.PrimaryProjectID != nil {
		pidCopy := *state.Policy.PrimaryProjectID
		pctx.PrimaryProjectID = &pidCopy
	}
	if len(state.Policy.LinkedProjectPaths) > 0 {
		pctx.LinkedProjectPaths = append([]string(nil), state.Policy.LinkedProjectPaths...)
	}
	var linkedProjectIDs []string
	if len(state.LinkedProjectIDs) > 0 {
		linkedProjectIDs = append([]string(nil), state.LinkedProjectIDs...)
	}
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
		n.ProjectID = strings.TrimSpace(n.ProjectID)
		validated, errMsg := normalizeAndValidateFlowNode("ace_flow_add_nodes", n)
		if errMsg != "" {
			return errMsg, true
		}
		nodes[i] = validated
	}

	// Resolve runID FIRST (fail-closed on ListRuns/GetRun errors, multi-active-flow ambiguity,
	// and cross-session OriginSessionID ownership) before authorization or plan-gate checks.
	runID, runInfo, err := s.resolveFlowRunIDForMutation(ctx, fc, pctx.SessionID, args.RunID)
	if err != nil {
		return fmt.Sprintf("ace_flow_add_nodes: %v", err), true
	}
	if runInfo == nil {
		fetched, gerr := fc.GetRun(ctx, runID)
		if gerr != nil {
			return fmt.Sprintf("ace_flow_add_nodes: %v", gerr), true
		}
		callerSID := strings.TrimSpace(pctx.SessionID)
		if callerSID == "" || fetched.OriginSessionID == nil || strings.TrimSpace(*fetched.OriginSessionID) == "" || strings.TrimSpace(*fetched.OriginSessionID) != callerSID {
			return "ace_flow_add_nodes: run_id denied by policy: flow run does not belong to this session", true
		}
		runInfo = &fetched
	}

	// Determine owning project and strictly existing worktree/repo paths from FlowScopes[runID] + GetRun.
	flowProjectID := ""
	flowWorktrees := make(map[string]bool)
	flowRepos := make(map[string]bool)
	state.mu.Lock()
	if fs := state.FlowScopes[runID]; fs != nil {
		flowProjectID = strings.TrimSpace(fs.ProjectID)
		for p := range fs.WorktreePaths {
			if cp := resolveGitWorktreeRoot(p); cp != "" {
				flowWorktrees[cp] = true
			}
		}
		for p := range fs.RepoPaths {
			if cp := resolveGitWorktreeRoot(p); cp != "" {
				flowRepos[cp] = true
			}
		}
	}
	state.mu.Unlock()
	for _, n := range runInfo.Nodes {
		nodePID := ""
		if n.ProjectID != nil {
			nodePID = strings.TrimSpace(*n.ProjectID)
		}
		if flowProjectID == "" && nodePID != "" {
			flowProjectID = nodePID
		}
		hasExplicitPath := false
		if wt := strings.TrimSpace(n.WorktreePath); wt != "" {
			hasExplicitPath = true
			if cp := resolveGitWorktreeRoot(s.canonicalizeScopePath("", wt)); cp != "" {
				flowWorktrees[cp] = true
			}
		}
		if rp := strings.TrimSpace(n.RepoPath); rp != "" {
			hasExplicitPath = true
			if cp := resolveGitWorktreeRoot(s.canonicalizeScopePath("", rp)); cp != "" {
				flowRepos[cp] = true
			}
		}
		if !hasExplicitPath {
			effNodePID := nodePID
			if effNodePID == "" {
				effNodePID = flowProjectID
			}
			if root := s.resolveProjectRootPath(ctx, pctx, effNodePID); root != "" {
				flowRepos[root] = true
			}
		}
	}
	if flowProjectID == "" && pctx.PrimaryProjectID != nil {
		flowProjectID = strings.TrimSpace(*pctx.PrimaryProjectID)
	}

	// Authorize EVERY node's explicit/effective project_id and repo_path regardless of kind
	// (agent/exec/select) fail-closed BEFORE plan gate or controller calls.
	for _, n := range nodes {
		effPID := strings.TrimSpace(n.ProjectID)
		if effPID == "" {
			effPID = flowProjectID
		}
		if effPID != "" {
			if aerr := s.authorizeSwarmProject(ctx, pctx, linkedProjectIDs, effPID); aerr != nil {
				return fmt.Sprintf("ace_flow_add_nodes: node %q project_id denied by policy: %v", n.ID, aerr), true
			}
		}
		if errMsg := s.validateFlowNodeRepoPath(ctx, pctx, "ace_flow_add_nodes", n.ID, effPID, n.RepoPath); errMsg != "" {
			return errMsg, true
		}
	}

	gateRes := s.checkPlanSwarmGateForAddNodes(
		ctx, state, pctx, "ace_flow_add_nodes", runID, flowProjectID, flowWorktrees, flowRepos, nodes,
	)
	if gateRes.denyMsg != "" {
		return gateRes.denyMsg, true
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
		releasePlanConsumeLatch(state, gateRes.matchedPlanLatch)
		return fmt.Sprintf("ace_flow_add_nodes: %v", err), true
	}
	s.recordFlowAddNodesSuccess(ctx, state, pctx, runID, flowProjectID, flowWorktrees, flowRepos, nodes, info, gateRes)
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
	runID, runInfo, err := s.resolveFlowRunIDForMutation(ctx, fc, pctx.SessionID, args.RunID)
	if err != nil {
		return fmt.Sprintf("ace_flow_node_action: %v", err), true
	}
	if action == "skip" {
		if runInfo == nil {
			fetched, gerr := fc.GetRun(ctx, runID)
			if gerr != nil {
				return fmt.Sprintf("ace_flow_node_action: %v", gerr), true
			}
			runInfo = &fetched
		}
		for _, n := range runInfo.Nodes {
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
	runID, _, err := s.resolveFlowRunIDForMutation(ctx, fc, pctx.SessionID, args.RunID)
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
