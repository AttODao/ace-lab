package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/policy"
)

const (
	// DefaultSwarmWaitTimeoutSec is the default wait duration for ace_swarm_start when wait=true.
	// It stays safely below ACP clients' 180s MCP tool call timeout (matching DefaultFlowWaitTimeoutSec).
	DefaultSwarmWaitTimeoutSec = 120
	// MaxSwarmWaitTimeoutSec bounds blocking wait duration for ace_swarm_start and ace_swarm_wait.
	MaxSwarmWaitTimeoutSec = 300
	// MaxSwarmReviewWorkers caps total worker count (lenses plus any anchor) for review swarms.
	MaxSwarmReviewWorkers = 5
	// DefaultSwarmBoardLimit is the default page size for ace_swarm_board.
	DefaultSwarmBoardLimit = 50
	// MaxSwarmBoardLimit caps page size for ace_swarm_board.
	MaxSwarmBoardLimit = 200
	// DefaultSwarmBoardMaxBytes bounds the serialized ace_swarm_board JSON payload so
	// responses stay well below ACP client inline thresholds (~8 KiB on agy-acp, which
	// otherwise spills oversized tool results into unreadable files).
	DefaultSwarmBoardMaxBytes = 6144

	defaultSwarmWaitCallTimeoutSec = 120
)

// SwarmLensSpec describes an individual lens or anchor member configuration for a swarm run.
type SwarmLensSpec struct {
	ID              string `json:"id,omitempty"`
	Title           string `json:"title,omitempty"`
	Role            string `json:"role,omitempty"`
	Engine          string `json:"engine,omitempty"`
	Model           string `json:"model,omitempty"`
	Effort          string `json:"effort,omitempty"`
	BehaviorProfile string `json:"behavior_profile,omitempty"`
	PromptFocus     string `json:"prompt_focus,omitempty"`
	Extra           string `json:"extra,omitempty"`
	MaxToolSteps    int    `json:"max_tool_steps,omitempty"`
}

// SwarmWorkerExtra carries a lightweight per-worker delta brief appended onto a worker's
// prompt focus after the shared Goal without duplicating the shared goal text.
type SwarmWorkerExtra struct {
	ID    string `json:"id,omitempty"`
	Title string `json:"title,omitempty"`
	Role  string `json:"role,omitempty"`
	Extra string `json:"extra,omitempty"`
}

// SwarmStartRequest carries a validated ace_swarm_start request to SwarmController.
type SwarmStartRequest struct {
	OriginSessionID   string
	PrimaryProjectID  *string
	WorktreePath      string
	Preset            string
	Kind              string
	Title             string
	Goal              string
	DiffRef           string
	IsolationMode     string
	WorkerCount       *int
	IncludeAnchor     *bool
	AnchorAdjudicates *bool
	Lenses            []SwarmLensSpec
	WorkerExtras      []SwarmWorkerExtra
	Anchor            *SwarmLensSpec
	TimeoutSec        int
	MaxCostUSD        float64
	Quorum            int
	Wait              bool
	WaitTimeoutSec    int
}

// SwarmEntryInput carries a validated board entry posted by a swarm worker via ace_swarm_post.
type SwarmEntryInput struct {
	RunID             string `json:"run_id,omitempty"`
	MemberID          string `json:"member_id,omitempty"`
	EntryKind         string `json:"entry_kind"`
	Severity          string `json:"severity,omitempty"`
	Category          string `json:"category,omitempty"`
	FilePath          string `json:"file_path,omitempty"`
	LineStart         int    `json:"line_start,omitempty"`
	LineEnd           int    `json:"line_end,omitempty"`
	Symbol            string `json:"symbol,omitempty"`
	Title             string `json:"title,omitempty"`
	Detail            string `json:"detail,omitempty"`
	EvidenceSnippet   string `json:"evidence_snippet,omitempty"`
	SuggestedFix      string `json:"suggested_fix,omitempty"`
	Confidence        string `json:"confidence,omitempty"`
	PayloadBlobSHA256 string `json:"payload_blob_sha256,omitempty"`
}

// SwarmBoardEntry is a persisted swarm board entry returned by ace_swarm_post, ace_swarm_board, and ace_swarm_get.
type SwarmBoardEntry struct {
	Seq                int64  `json:"seq"`
	RunID              string `json:"run_id"`
	MemberID           string `json:"member_id"`
	EntryKind          string `json:"entry_kind"`
	Severity           string `json:"severity,omitempty"`
	Category           string `json:"category,omitempty"`
	FilePath           string `json:"file_path,omitempty"`
	LineStart          int    `json:"line_start,omitempty"`
	LineEnd            int    `json:"line_end,omitempty"`
	Symbol             string `json:"symbol,omitempty"`
	Title              string `json:"title,omitempty"`
	Detail             string `json:"detail,omitempty"`
	EvidenceSnippet    string `json:"evidence_snippet,omitempty"`
	SuggestedFix       string `json:"suggested_fix,omitempty"`
	Confidence         string `json:"confidence,omitempty"`
	VerificationStatus string `json:"verification_status,omitempty"`
	CreatedAt          int64  `json:"created_at"`
}

// SwarmBoardResponse is the serialized ace_swarm_board payload.
// HasMore is emitted only when byte-bounded pagination dropped fetched entries.
type SwarmBoardResponse struct {
	Entries []SwarmBoardEntry `json:"entries"`
	NextSeq int64             `json:"next_seq"`
	HasMore bool              `json:"has_more,omitempty"`
}

// SwarmMemberInfo is a normalized member snapshot returned inside SwarmRunInfo.
type SwarmMemberInfo struct {
	MemberID          string  `json:"member_id"`
	Title             string  `json:"title"`
	RoleKind          string  `json:"role_kind"`
	EngineID          string  `json:"engine_id"`
	ModelID           string  `json:"model_id"`
	Effort            string  `json:"effort,omitempty"`
	PromptFocus       string  `json:"prompt_focus,omitempty"`
	Status            string  `json:"status"`
	Phase             string  `json:"phase,omitempty"`
	ToolCalls         int     `json:"tool_calls"`
	InputTokens       int64   `json:"input_tokens"`
	CachedInputTokens int64   `json:"cached_input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	EstCostUSD        float64 `json:"est_cost_usd"`
	SummaryText       string  `json:"summary_text,omitempty"`
	ErrorSummary      string  `json:"error_summary,omitempty"`
	StartedAt         *int64  `json:"started_at,omitempty"`
	FinishedAt        *int64  `json:"finished_at,omitempty"`
}

// SwarmReviewRoundStatus reports the current planning/implementation Swarm review round
// accounting after a terminal plan/explore or review swarm has been booked.
type SwarmReviewRoundStatus struct {
	Phase               string `json:"phase"`
	ConfiguredMaxRounds int    `json:"configured_max_rounds"`
	RoundCompleted      int    `json:"round_completed"`
	ActionableFindings  int    `json:"actionable_findings"`
	ShouldContinue      bool   `json:"should_continue"`
	StopReason          string `json:"stop_reason"` // "zero_actionable_findings" | "max_rounds" | "disabled" | "continue_findings_remain"
}

// SwarmRunInfo is the full swarm run snapshot returned by ace_swarm_* tools.
type SwarmRunInfo struct {
	ID                string                  `json:"id"`
	OriginSessionID   *string                 `json:"origin_session_id,omitempty"`
	PrimaryProjectID  *string                 `json:"primary_project_id,omitempty"`
	Kind              string                  `json:"kind"`
	Preset            string                  `json:"preset,omitempty"`
	IsolationMode     string                  `json:"isolation_mode"`
	Title             string                  `json:"title"`
	Goal              string                  `json:"goal"`
	WorktreePath      string                  `json:"worktree_path,omitempty"`
	BaseHeadSHA       string                  `json:"base_head_sha,omitempty"`
	DiffRef           string                  `json:"diff_ref,omitempty"`
	Status            string                  `json:"status"`
	Quorum            int                     `json:"quorum"`
	MaxCostUSD        float64                 `json:"max_cost_usd"`
	EstCostUSD        float64                 `json:"est_cost_usd"`
	AnchorAdjudicated bool                    `json:"anchor_adjudicated"`
	Digest            json.RawMessage         `json:"digest,omitempty"`
	ErrorSummary      string                  `json:"error_summary,omitempty"`
	CreatedAt         int64                   `json:"created_at"`
	StartedAt         *int64                  `json:"started_at,omitempty"`
	FinishedAt        *int64                  `json:"finished_at,omitempty"`
	WaitElapsed       bool                    `json:"wait_elapsed,omitempty"`
	StillRunning      bool                    `json:"still_running,omitempty"`
	Hint              string                  `json:"hint,omitempty"`
	Members           []SwarmMemberInfo       `json:"members"`
	Entries           []SwarmBoardEntry       `json:"entries,omitempty"`
	ReviewRoundStatus *SwarmReviewRoundStatus `json:"review_round_status,omitempty"`
}

// SwarmRunSummary describes a swarm run entry returned by ace_swarm_list.
type SwarmRunSummary struct {
	ID                string  `json:"id"`
	OriginSessionID   *string `json:"origin_session_id,omitempty"`
	PrimaryProjectID  *string `json:"primary_project_id,omitempty"`
	Kind              string  `json:"kind"`
	Preset            string  `json:"preset,omitempty"`
	IsolationMode     string  `json:"isolation_mode"`
	Title             string  `json:"title"`
	Status            string  `json:"status"`
	MemberCount       int     `json:"member_count"`
	DoneCount         int     `json:"done_count"`
	EstCostUSD        float64 `json:"est_cost_usd"`
	AnchorAdjudicated bool    `json:"anchor_adjudicated"`
	CreatedAt         int64   `json:"created_at"`
	FinishedAt        *int64  `json:"finished_at,omitempty"`
}

// SwarmControlRequest carries a validated ace_swarm_control request to SwarmController.
type SwarmControlRequest struct {
	RunID    string
	Action   string // "steer" | "add_member" | "cancel_member" | "cancel"
	MemberID string
	Text     string
	Member   *SwarmLensSpec
}

// SwarmController is the consumer-defined interface allowing internal/mcp to orchestrate
// read-only multi-agent swarms without importing internal/swarm.
type SwarmController interface {
	StartRun(ctx context.Context, req SwarmStartRequest) (SwarmRunInfo, error)
	WaitRun(ctx context.Context, runID string, timeout time.Duration) (SwarmRunInfo, error)
	GetRun(ctx context.Context, runID string, includeEntries bool, sinceSeq int64, limit int) (SwarmRunInfo, error)
	ListRuns(ctx context.Context, activeOnly bool, originSessionID string, limit int) ([]SwarmRunSummary, error)
	ControlRun(ctx context.Context, req SwarmControlRequest) (SwarmRunInfo, error)
	PostEntry(ctx context.Context, sessionID string, entry SwarmEntryInput) (SwarmBoardEntry, error)
	ReadBoard(ctx context.Context, sessionID string, sinceSeq int64, limit int) ([]SwarmBoardEntry, int64, error)
}

func swarmLensInputSchema(description string) map[string]any {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id":               map[string]any{"type": "string", "description": "Optional unique member identifier within the swarm."},
			"title":            map[string]any{"type": "string", "description": "Optional human-readable member title written in the user's configured or conversation language (e.g. concise Japanese for Japanese users)."},
			"role":             map[string]any{"type": "string", "description": "Optional capability role (architect, implementer, reviewer, fast) or a configured optional profile name. Omitting engine and model lets the configured swarm_lens / swarm_anchor / review feature slot and preset lens defaults apply even over a generic capability role; a named optional profile still applies its own engine and model when requested."},
			"engine":           map[string]any{"type": "string", "description": "Optional engine override."},
			"model":            map[string]any{"type": "string", "description": "Optional model override."},
			"effort":           map[string]any{"type": "string", "enum": []string{"low", "medium", "high", "xhigh", "max"}, "description": "Optional reasoning effort level."},
			"behavior_profile": map[string]any{"type": "string", "description": "Optional behavior profile override."},
			"prompt_focus":     map[string]any{"type": "string", "description": "Optional lens-specific focus instructions."},
			"extra":            map[string]any{"type": "string", "description": "Optional per-worker delta instructions appended to this worker's focus without duplicating the shared goal."},
			"max_tool_steps":   map[string]any{"type": "integer", "minimum": 0, "description": "Optional cap on read-only tool steps for this member."},
		},
	}
	if description != "" {
		schema["description"] = description
	}
	return schema
}

func swarmWorkerExtraInputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id":    map[string]any{"type": "string", "description": "Optional unique member identifier within the swarm."},
			"title": map[string]any{"type": "string", "description": "Optional human-readable member title written in the user's configured or conversation language."},
			"role":  map[string]any{"type": "string", "description": "Optional capability role (architect, implementer, reviewer, fast) or a configured optional profile name."},
			"extra": map[string]any{"type": "string", "description": "Optional per-worker delta instructions appended after the shared goal without duplicating the goal."},
		},
	}
}

func swarmToolSpecs() []ToolSpec {
	return []ToolSpec{
		{
			Name: "ace_swarm_start",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isOrchestratorPreset(profile) {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_swarm_start",
					Description: "Start a read-only multi-agent swarm run (explore, plan, review, or custom) linked to this chat session. Use preset=\"explore\" or preset=\"plan\" for pre-plan codebase exploration and plan review (lens-only by default, so no anchor runs unless include_anchor=true); use preset=\"review\" or preset=\"final_review\" for adversarial code review before commit/ship (capped at 5 total workers including any anchor, so at most 4 lenses when an anchor is enabled). Defaults to wait=true (up to wait_timeout_sec, default 120s, max 300s; recommend <= 150s when called from ACP clients whose MCP tool call timeout is 180s).",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"preset":             map[string]any{"type": "string", "description": "Optional named swarm preset (e.g. explore, plan, review, final_review)."},
							"kind":               map[string]any{"type": "string", "enum": []string{"explore", "plan", "review", "custom"}, "description": "Swarm kind."},
							"title":              map[string]any{"type": "string", "description": "Optional concise human-readable title for the swarm run, written in the user's configured or conversation language (e.g. concise Japanese for Japanese users)."},
							"goal":               map[string]any{"type": "string", "description": "Required objective or question for the swarm members."},
							"primary_project_id": map[string]any{"type": "string", "description": "Optional project ID (defaults to current session project)."},
							"worktree_path":      map[string]any{"type": "string", "description": "Optional target worktree path."},
							"diff_ref":           map[string]any{"type": "string", "description": "Optional git diff ref or range for review swarms."},
							"isolation_mode":     map[string]any{"type": "string", "enum": []string{"blind", "shared_board"}, "description": "Member isolation mode ('blind' or 'shared_board')."},
							"worker_count":       map[string]any{"type": "integer", "minimum": 1, "description": "Optional number of lens workers (>= 1; review swarms are capped at 5 total workers including any anchor, so at most 4 lenses when an anchor is enabled)."},
							"include_anchor":     map[string]any{"type": "boolean", "description": "Whether to include an anchor member."},
							"anchor_adjudicates": map[string]any{"type": "boolean", "description": "Whether the anchor adjudicates worker findings."},
							"lenses":             map[string]any{"type": "array", "items": swarmLensInputSchema(""), "description": "Optional explicit lens member specifications (review swarms are capped at 5 total workers including any anchor, so at most 4 lenses when an anchor is enabled). Omit engine, model, and effort by default so the configured swarm_lens feature slot applies."},
							"worker_extras":      map[string]any{"type": "array", "items": swarmWorkerExtraInputSchema(), "description": "Optional lightweight per-worker delta briefs appended onto each worker's focus after the shared goal without repeating the goal (review swarms are capped at 5 total workers including any anchor)."},
							"anchor":             swarmLensInputSchema("Optional explicit anchor member specification. Omit engine, model, and effort on review swarms so the configured review feature slot applies."),
							"timeout_sec":        map[string]any{"type": "integer", "minimum": 0, "description": "Optional swarm member timeout in seconds."},
							"max_cost_usd":       map[string]any{"type": "number", "minimum": 0, "description": "Optional estimated cost cap in USD."},
							"quorum":             map[string]any{"type": "integer", "minimum": 0, "description": "Optional minimum completed lens workers required for quorum."},
							"wait":               map[string]any{"type": "boolean", "description": "Wait for the swarm run to finish before returning (default true)."},
							"wait_timeout_sec":   map[string]any{"type": "integer", "minimum": 1, "maximum": MaxSwarmWaitTimeoutSec, "description": "Maximum seconds to wait when wait=true (default 120, range 1..300; recommend <= 150 when called from ACP clients whose MCP tool call timeout is 180s)."},
						},
						"required": []string{"goal"},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolSwarmStart(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_swarm_wait",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isOrchestratorPreset(profile) {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_swarm_wait",
					Description: "Wait for a swarm run to reach a terminal state (bounded by timeout_sec, default 120s, max 300s; recommend <= 150s when called from ACP clients whose MCP tool call timeout is 180s) and return the updated run snapshot.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"run_id":      map[string]any{"type": "string", "description": "Swarm run ID."},
							"timeout_sec": map[string]any{"type": "integer", "minimum": 1, "maximum": MaxSwarmWaitTimeoutSec, "description": "Maximum seconds to wait (default 120, range 1..300; recommend <= 150 when called from ACP clients whose MCP tool call timeout is 180s)."},
						},
						"required": []string{"run_id"},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolSwarmWait(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_swarm_get",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isOrchestratorPreset(profile) {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_swarm_get",
					Description: "Inspect full status, members, digest, and optional board entries of a swarm run.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"run_id":          map[string]any{"type": "string", "description": "Swarm run ID."},
							"include_entries": map[string]any{"type": "boolean", "description": "Include swarm board entries in the response."},
							"since_seq":       map[string]any{"type": "integer", "minimum": 0, "description": "Return entries with seq > since_seq when include_entries=true."},
							"limit":           map[string]any{"type": "integer", "minimum": 0, "maximum": MaxSwarmBoardLimit, "description": "Maximum board entries to include."},
						},
						"required": []string{"run_id"},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolSwarmGet(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_swarm_list",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isOrchestratorPreset(profile) {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_swarm_list",
					Description: "List swarm runs with member progress and status (optionally filtered to active runs or the current chat session).",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"active_only":         map[string]any{"type": "boolean"},
							"origin_session_only": map[string]any{"type": "boolean"},
							"limit":               map[string]any{"type": "integer", "minimum": 0, "maximum": MaxSwarmBoardLimit},
						},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolSwarmList(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_swarm_control",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isOrchestratorPreset(profile) {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_swarm_control",
					Description: "Control a running swarm: steer members, add a new member, cancel a specific member, or cancel the entire swarm run.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"run_id":    map[string]any{"type": "string", "description": "Swarm run ID."},
							"action":    map[string]any{"type": "string", "enum": []string{"steer", "add_member", "cancel_member", "cancel"}, "description": "Control action to apply."},
							"member_id": map[string]any{"type": "string", "description": "Target member ID (required for cancel_member; optional for steer)."},
							"text":      map[string]any{"type": "string", "description": "Guidance text (required when action='steer')."},
							"member":    swarmLensInputSchema("Member specification (required when action='add_member')."),
						},
						"required": []string{"run_id", "action"},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolSwarmControl(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_swarm_post",
			BuildDefinition: func(_ config.ModelBehaviorProfile) (ToolDefinition, bool) {
				return ToolDefinition{
					Name:        "ace_swarm_post",
					Description: "Post a structured finding, note, question, answer, claim, or adjudication to the current swarm run board (swarm workers only; entry_kind defaults to \"finding\" when omitted).",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"entry_kind":          map[string]any{"type": "string", "enum": []string{"finding", "note", "question", "answer", "claim", "adjudication"}, "description": "Optional entry kind (defaults to \"finding\" when omitted)."},
							"severity":            map[string]any{"type": "string", "enum": []string{"P0", "P1", "P2", "info"}, "description": "Optional severity level (P0, P1, P2, or info; omit if not applicable)."},
							"category":            map[string]any{"type": "string"},
							"file_path":           map[string]any{"type": "string"},
							"line_start":          map[string]any{"type": "integer", "minimum": 0},
							"line_end":            map[string]any{"type": "integer", "minimum": 0},
							"symbol":              map[string]any{"type": "string"},
							"title":               map[string]any{"type": "string"},
							"detail":              map[string]any{"type": "string"},
							"evidence_snippet":    map[string]any{"type": "string"},
							"suggested_fix":       map[string]any{"type": "string"},
							"confidence":          map[string]any{"type": "string", "enum": []string{"high", "medium", "low"}, "description": "Optional confidence level (high, medium, or low; defaults to medium when omitted)."},
							"payload_blob_sha256": map[string]any{"type": "string"},
						},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolSwarmPost(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_swarm_board",
			BuildDefinition: func(_ config.ModelBehaviorProfile) (ToolDefinition, bool) {
				return ToolDefinition{
					Name:        "ace_swarm_board",
					Description: "Read board entries posted by swarm members after since_seq (swarm workers in shared_board mode or adjudicating anchor). Responses are byte-bounded to ~6 KiB per page; when the payload would exceed that, only a leading prefix of entries is returned with has_more=true and next_seq set to the last included entry so calling again with since_seq: next_seq continues with no gaps or duplicates.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"since_seq": map[string]any{"type": "integer", "minimum": 0, "description": "Return entries with seq > since_seq (default 0)."},
							"limit":     map[string]any{"type": "integer", "minimum": 1, "maximum": MaxSwarmBoardLimit, "description": "Maximum entries to return (default 50, clamped 1..200)."},
						},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolSwarmBoard(ctx, state, rawArgs)
			},
		},
	}
}

func (s *Server) registerSwarmTools() error {
	for _, spec := range swarmToolSpecs() {
		if _, exists := s.registry.Lookup(spec.Name); exists {
			continue
		}
		if err := s.registry.Register(spec); err != nil {
			return err
		}
	}
	return nil
}

func normalizeAndValidateSwarmLens(toolName, fieldName string, spec SwarmLensSpec) (SwarmLensSpec, string) {
	spec.ID = strings.TrimSpace(spec.ID)
	spec.Title = strings.TrimSpace(spec.Title)
	spec.Role = strings.TrimSpace(spec.Role)
	spec.Engine = strings.TrimSpace(spec.Engine)
	spec.Model = strings.TrimSpace(spec.Model)
	spec.Effort = strings.TrimSpace(spec.Effort)
	spec.BehaviorProfile = strings.TrimSpace(spec.BehaviorProfile)
	spec.PromptFocus = strings.TrimSpace(spec.PromptFocus)
	spec.Extra = strings.TrimSpace(spec.Extra)
	if spec.Effort != "" && !config.IsValidEffortLevel(spec.Effort) {
		return SwarmLensSpec{}, fmt.Sprintf("%s: %s invalid effort %q (must be low, medium, high, xhigh, or max)", toolName, fieldName, spec.Effort)
	}
	if spec.MaxToolSteps < 0 {
		return SwarmLensSpec{}, fmt.Sprintf("%s: %s max_tool_steps must be >= 0", toolName, fieldName)
	}
	return spec, ""
}

func isReviewSwarmStart(preset, kind, diffRef, isolationMode string, anchorAdjudicates *bool) bool {
	if strings.EqualFold(preset, "review") || strings.EqualFold(preset, "final_review") {
		return true
	}
	if kind == "review" {
		return true
	}
	if strings.TrimSpace(diffRef) != "" {
		return true
	}
	if anchorAdjudicates != nil && *anchorAdjudicates {
		return true
	}
	if isolationMode == "blind" {
		return true
	}
	return false
}

// annotateSwarmWaitResult flags a still-active swarm run returned by a wait call so callers
// know the wait window elapsed and they should keep waiting rather than assume completion.
func annotateSwarmWaitResult(info SwarmRunInfo) SwarmRunInfo {
	if info.Status == "queued" || info.Status == "running" {
		info.WaitElapsed = true
		info.StillRunning = true
		info.Hint = "Swarm run is still active; call ace_swarm_wait again to keep waiting."
	}
	return info
}

func marshalSwarmRunInfo(toolName string, info SwarmRunInfo) (string, bool) {
	if info.Members == nil {
		info.Members = []SwarmMemberInfo{}
	}
	out, err := json.Marshal(info)
	if err != nil {
		return fmt.Sprintf("%s: marshal result: %v", toolName, err), true
	}
	return string(out), false
}

func (s *Server) authorizeSwarmProject(ctx context.Context, pctx policy.SessionContext, stateLinkedIDs []string, explicitPID string) error {
	if pctx.PrimaryProjectID != nil && strings.TrimSpace(*pctx.PrimaryProjectID) == explicitPID {
		return nil
	}
	for _, lid := range stateLinkedIDs {
		if strings.TrimSpace(lid) == explicitPID {
			return nil
		}
	}
	if s.db != nil && s.db.Reader() != nil && strings.TrimSpace(pctx.SessionID) != "" {
		var linkedJSON string
		err := s.db.Reader().QueryRowContext(ctx, `SELECT linked_project_ids FROM sessions WHERE id = ?;`, strings.TrimSpace(pctx.SessionID)).Scan(&linkedJSON)
		if err == nil {
			trimmed := strings.TrimSpace(linkedJSON)
			if trimmed != "" && trimmed != "[]" {
				var linkedIDs []string
				if jerr := json.Unmarshal([]byte(trimmed), &linkedIDs); jerr != nil {
					return fmt.Errorf("decode session linked_project_ids: %w", jerr)
				}
				for _, lid := range linkedIDs {
					if strings.TrimSpace(lid) == explicitPID {
						return nil
					}
				}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("lookup session linked_project_ids: %w", err)
		}
	}
	return fmt.Errorf("%w: primary_project_id %q is not authorized for this session", policy.ErrPolicyDenied, explicitPID)
}

// swarmRunOriginSessionID returns the trimmed origin session ID carried by a swarm run
// snapshot, or "" when the snapshot omits it.
func swarmRunOriginSessionID(info SwarmRunInfo) string {
	if info.OriginSessionID == nil {
		return ""
	}
	return strings.TrimSpace(*info.OriginSessionID)
}

// countActionableDigestFindings counts actionable consensus findings in a raw Swarm digest.
// It returns known=false when the digest is empty, cannot be decoded, or cannot attest a
// clean result: a bare `{}` object must never be misclassified as a clean zero-finding digest.
//
// Fail-closed on non-terminal digests: actionable findings (count > 0) are always reported as
// known regardless of the digest status, but a zero-finding digest is trusted only when the
// digest itself reports status "done". A "partial_done", "failed", "timed_out", "degraded", or
// status-less digest with zero findings stays unknown so it can never clear the review rounds.
func countActionableDigestFindings(raw json.RawMessage) (count int, known bool) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return 0, false
	}
	var digest struct {
		Status            string `json:"status"`
		ConsensusFindings *[]struct {
			Severity           string `json:"severity"`
			VerificationStatus string `json:"verification_status"`
		} `json:"consensus_findings"`
	}
	if err := json.Unmarshal(raw, &digest); err != nil {
		return 0, false
	}
	if digest.ConsensusFindings != nil {
		for _, f := range *digest.ConsensusFindings {
			if strings.ToLower(strings.TrimSpace(f.Severity)) != "info" &&
				strings.ToLower(strings.TrimSpace(f.VerificationStatus)) != "refuted" {
				count++
			}
		}
	}
	if count > 0 {
		return count, true
	}
	if strings.ToLower(strings.TrimSpace(digest.Status)) != "done" {
		return 0, false
	}
	return 0, true
}

// recordSwarmPlanCredit books a plan/explore/review swarm against the session's current
// turn generation so the flow launch gate can credit implementation work in this turn.
// Classification is strict: only an explicit plan/explore preset or kind grants an
// implementation credit, and only review/final_review grants a review-fix credit.
// Cross-session snapshots are rejected, only terminal statuses are accepted from
// ace_swarm_wait ("done" or "partial_done"), and a run ID that already granted a terminal
// credit is never replayed for a second credit.
//
// Fail-closed provenance: an ace_swarm_wait snapshot must carry both a run ID and an origin
// session ID equal to the caller's session ID, so an anonymous or foreign snapshot can never
// grant credit.
//
// Burn-on-terminal: CreditedSwarmRunIDs burns a run ID only once that run reached a terminal
// status ("done"/"partial_done"). An in-flight ("running"/"queued") run stays unburned so its
// eventual ace_swarm_wait("done"|"partial_done") promotes the credit exactly once into that
// turn's generation and burns the run ID from then on; replaying it is impossible.
//
// callerSID MUST be read from state.Policy.SessionID by the caller while holding state.mu, so
// the session ID is never read racily: this function resolves the review policy before locking
// state.mu and then locks it exactly once for the whole read-check-write below.
func (s *Server) recordSwarmPlanCredit(state *SessionState, callerSID string, info *SwarmRunInfo, fromWait bool) {
	if state == nil || info == nil {
		return
	}
	runID := strings.TrimSpace(info.ID)
	originSessionID := swarmRunOriginSessionID(*info)
	status := strings.ToLower(strings.TrimSpace(info.Status))
	kind := strings.ToLower(strings.TrimSpace(info.Kind))
	preset := strings.ToLower(strings.TrimSpace(info.Preset))
	terminal := status == "done" || status == "partial_done"
	// Resolve the Swarm review round policy before taking state.mu so state.mu is locked
	// exactly once for the whole read-check-write below (no unlock/relock window mid-update
	// that could interleave a TurnGen bump).
	callerSID = strings.TrimSpace(callerSID)
	pol := s.resolveSwarmReviewPolicy(callerSID)
	state.mu.Lock()
	defer state.mu.Unlock()
	if fromWait {
		if runID == "" || callerSID == "" || originSessionID == "" || originSessionID != callerSID {
			return
		}
		if !terminal {
			return
		}
	} else {
		if originSessionID != "" && callerSID != "" && originSessionID != callerSID {
			return
		}
		switch status {
		case "done", "partial_done", "running", "queued":
		default:
			return
		}
	}
	if terminal && runID != "" && state.CreditedSwarmRunIDs[runID] {
		return
	}
	phase := ""
	switch {
	case kind == "plan" || preset == "plan":
		state.PlanSwarmGen = state.ensureTurnGenLocked()
		state.PlanSwarmRunID = runID
		state.PlanSwarmKind = "plan"
		state.PlanSwarmFromAskPlan = state.Policy.Mode == "ask_plan"
		state.PlanSwarmConsumed = false
		state.PlanSwarmCarriedOnce = false
		phase = "plan"
	case kind == "explore" || preset == "explore":
		state.PlanSwarmGen = state.ensureTurnGenLocked()
		state.PlanSwarmRunID = runID
		state.PlanSwarmKind = "explore"
		state.PlanSwarmFromAskPlan = state.Policy.Mode == "ask_plan"
		state.PlanSwarmConsumed = false
		state.PlanSwarmCarriedOnce = false
		phase = "plan"
	case kind == "review" || preset == "review" || preset == "final_review":
		state.ReviewSwarmGen = state.ensureTurnGenLocked()
		state.ReviewSwarmRunID = runID
		state.ReviewSwarmConsumed = false
		state.ReviewSwarmCarriedOnce = false
		phase = "impl"
	default:
		return
	}
	if terminal && runID != "" {
		if state.CreditedSwarmRunIDs == nil {
			state.CreditedSwarmRunIDs = make(map[string]bool)
		}
		state.CreditedSwarmRunIDs[runID] = true
	}
	if !terminal {
		return
	}
	actionable, known := countActionableDigestFindings(info.Digest)
	lastActionable := -1
	if known {
		lastActionable = actionable
	}
	clean := known && actionable == 0
	var polRounds, completed int
	if phase == "plan" {
		state.PlanSwarmRoundsCompleted++
		state.PlanSwarmLastActionableCount = lastActionable
		state.PlanSwarmClean = clean
		polRounds = pol.PlanRounds
		completed = state.PlanSwarmRoundsCompleted
	} else {
		state.ReviewSwarmRoundsCompleted++
		state.ReviewSwarmLastActionableCount = lastActionable
		state.ReviewSwarmClean = clean
		polRounds = pol.ImplRounds
		completed = state.ReviewSwarmRoundsCompleted
	}
	statusInfo := &SwarmReviewRoundStatus{
		Phase:               phase,
		ConfiguredMaxRounds: polRounds,
		RoundCompleted:      completed,
		ActionableFindings:  lastActionable,
	}
	switch {
	case polRounds == 0:
		// Review rounds are disabled by policy (e.g. an explore swarm under
		// plan_swarm_review_rounds=0): never ask the caller to continue another round.
		statusInfo.ShouldContinue = false
		statusInfo.StopReason = "disabled"
	case clean:
		statusInfo.ShouldContinue = false
		statusInfo.StopReason = "zero_actionable_findings"
	case polRounds > 0 && completed >= polRounds:
		statusInfo.ShouldContinue = false
		statusInfo.StopReason = "max_rounds"
	default:
		statusInfo.ShouldContinue = true
		statusInfo.StopReason = "continue_findings_remain"
	}
	info.ReviewRoundStatus = statusInfo
}

// revokeSwarmPlanCredit drops a plan/review credit that the named run issued after the run
// was observed failed or canceled. The run ID is always burned in CreditedSwarmRunIDs, even
// when it no longer matches the booked PlanSwarmRunID/ReviewSwarmRunID, so a failed or
// canceled run can never be replayed for a fresh credit.
func revokeSwarmPlanCredit(state *SessionState, runID string) {
	if state == nil {
		return
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	burnSwarmRunIDLocked(state, runID)
	if state.PlanSwarmRunID != "" && state.PlanSwarmRunID == runID {
		state.PlanSwarmGen = 0
		state.PlanSwarmRunID = ""
		state.PlanSwarmKind = ""
		state.PlanSwarmFromAskPlan = false
		state.PlanSwarmConsumed = false
		state.PlanSwarmCarriedOnce = false
	}
	if state.ReviewSwarmRunID != "" && state.ReviewSwarmRunID == runID {
		state.ReviewSwarmGen = 0
		state.ReviewSwarmRunID = ""
		state.ReviewSwarmConsumed = false
		state.ReviewSwarmCarriedOnce = false
	}
}

func (s *Server) toolSwarmStart(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	sc := s.swarmController()
	if sc == nil {
		return "ace_swarm_start: swarm controller not configured", true
	}
	if state == nil {
		return "ace_swarm_start: missing session state", true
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
	isSwarmWorker := state.IsSwarmWorker
	ephemeral := state.EphemeralNoSessionRow
	state.mu.Unlock()

	if isFlowWorker || isSwarmWorker {
		return "ace_swarm_start: refused inside a flow or swarm worker session", true
	}
	if ephemeral {
		return "ace_swarm_start: refused inside an ephemeral session", true
	}

	var args struct {
		Preset            string             `json:"preset"`
		Kind              string             `json:"kind"`
		Title             string             `json:"title"`
		Goal              string             `json:"goal"`
		PrimaryProjectID  string             `json:"primary_project_id"`
		WorktreePath      string             `json:"worktree_path"`
		DiffRef           string             `json:"diff_ref"`
		IsolationMode     string             `json:"isolation_mode"`
		WorkerCount       *int               `json:"worker_count"`
		IncludeAnchor     *bool              `json:"include_anchor"`
		AnchorAdjudicates *bool              `json:"anchor_adjudicates"`
		Lenses            []SwarmLensSpec    `json:"lenses"`
		WorkerExtras      []SwarmWorkerExtra `json:"worker_extras"`
		Anchor            *SwarmLensSpec     `json:"anchor"`
		TimeoutSec        int                `json:"timeout_sec"`
		MaxCostUSD        float64            `json:"max_cost_usd"`
		Quorum            int                `json:"quorum"`
		Wait              *bool              `json:"wait"`
		WaitTimeoutSec    *int               `json:"wait_timeout_sec"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return "ace_swarm_start: " + err.Error(), true
	}
	goal := strings.TrimSpace(args.Goal)
	if goal == "" {
		return "ace_swarm_start: goal is required", true
	}
	preset := strings.TrimSpace(args.Preset)
	kind := strings.TrimSpace(args.Kind)
	if kind != "" {
		switch kind {
		case "explore", "plan", "review", "custom":
		default:
			return fmt.Sprintf("ace_swarm_start: invalid kind %q (must be explore, plan, review, or custom)", kind), true
		}
	}
	isolationMode := strings.TrimSpace(args.IsolationMode)
	if isolationMode != "" {
		switch isolationMode {
		case "blind", "shared_board":
		default:
			return fmt.Sprintf("ace_swarm_start: invalid isolation_mode %q (must be blind or shared_board)", isolationMode), true
		}
	}
	diffRef := strings.TrimSpace(args.DiffRef)
	title := strings.TrimSpace(args.Title)

	if args.WorkerCount != nil && *args.WorkerCount < 1 {
		return "ace_swarm_start: worker_count must be >= 1", true
	}
	if args.TimeoutSec < 0 {
		return "ace_swarm_start: timeout_sec must be >= 0", true
	}
	if math.IsNaN(args.MaxCostUSD) || math.IsInf(args.MaxCostUSD, 0) || args.MaxCostUSD < 0 {
		return "ace_swarm_start: max_cost_usd must be finite and >= 0", true
	}
	if args.Quorum < 0 {
		return "ace_swarm_start: quorum must be >= 0", true
	}

	wait := true
	if args.Wait != nil {
		wait = *args.Wait
	}
	waitTimeoutSec := DefaultSwarmWaitTimeoutSec
	if args.WaitTimeoutSec != nil {
		if *args.WaitTimeoutSec < 1 || *args.WaitTimeoutSec > MaxSwarmWaitTimeoutSec {
			return fmt.Sprintf("ace_swarm_start: wait_timeout_sec must be in 1..%d", MaxSwarmWaitTimeoutSec), true
		}
		waitTimeoutSec = *args.WaitTimeoutSec
	}

	seenIDs := make(map[string]bool)
	var lenses []SwarmLensSpec
	if len(args.Lenses) > 0 {
		lenses = make([]SwarmLensSpec, len(args.Lenses))
		for i, rawLens := range args.Lenses {
			norm, errMsg := normalizeAndValidateSwarmLens("ace_swarm_start", fmt.Sprintf("lenses[%d]", i), rawLens)
			if errMsg != "" {
				return errMsg, true
			}
			if norm.ID != "" {
				if seenIDs[norm.ID] {
					return fmt.Sprintf("ace_swarm_start: duplicate lens id %q", norm.ID), true
				}
				seenIDs[norm.ID] = true
			}
			lenses[i] = norm
		}
	}
	var workerExtras []SwarmWorkerExtra
	seenExtraIDs := make(map[string]bool)
	if len(args.WorkerExtras) > 0 {
		workerExtras = make([]SwarmWorkerExtra, len(args.WorkerExtras))
		for i, rawExtra := range args.WorkerExtras {
			norm := SwarmWorkerExtra{
				ID:    strings.TrimSpace(rawExtra.ID),
				Title: strings.TrimSpace(rawExtra.Title),
				Role:  strings.TrimSpace(rawExtra.Role),
				Extra: strings.TrimSpace(rawExtra.Extra),
			}
			if norm.ID != "" {
				if seenExtraIDs[norm.ID] {
					return fmt.Sprintf("ace_swarm_start: duplicate worker_extras id %q", norm.ID), true
				}
				seenExtraIDs[norm.ID] = true
			}
			workerExtras[i] = norm
		}
	}
	var anchor *SwarmLensSpec
	if args.Anchor != nil {
		norm, errMsg := normalizeAndValidateSwarmLens("ace_swarm_start", "anchor", *args.Anchor)
		if errMsg != "" {
			return errMsg, true
		}
		if norm.ID != "" && (seenIDs[norm.ID] || seenExtraIDs[norm.ID]) {
			return fmt.Sprintf("ace_swarm_start: anchor id %q duplicates a lens id", norm.ID), true
		}
		anchor = &norm
	}

	if isReviewSwarmStart(preset, kind, diffRef, isolationMode, args.AnchorAdjudicates) {
		anchorExplicit := (args.IncludeAnchor != nil && *args.IncludeAnchor) || anchor != nil || (args.AnchorAdjudicates != nil && *args.AnchorAdjudicates)
		anchorSlots := 0
		if anchorExplicit {
			anchorSlots = 1
		}
		if args.WorkerCount != nil && *args.WorkerCount > MaxSwarmReviewWorkers {
			return fmt.Sprintf("ace_swarm_start: review swarm worker_count %d exceeds maximum %d", *args.WorkerCount, MaxSwarmReviewWorkers), true
		}
		if len(lenses) > MaxSwarmReviewWorkers {
			return fmt.Sprintf("ace_swarm_start: review swarm lenses count %d exceeds maximum %d", len(lenses), MaxSwarmReviewWorkers), true
		}
		if len(workerExtras)+anchorSlots > MaxSwarmReviewWorkers {
			return fmt.Sprintf("ace_swarm_start: review swarm worker_extras total workers %d exceeds maximum %d", len(workerExtras)+anchorSlots, MaxSwarmReviewWorkers), true
		}
		if len(lenses) > 0 && len(workerExtras) > 0 {
			effectiveLenses := len(lenses)
			for i, we := range workerExtras {
				if we.ID != "" {
					if !seenIDs[we.ID] {
						effectiveLenses++
					}
				} else if i >= len(lenses) {
					effectiveLenses++
				}
			}
			if effectiveLenses+anchorSlots > MaxSwarmReviewWorkers {
				return fmt.Sprintf("ace_swarm_start: review swarm total workers %d exceeds maximum %d", effectiveLenses+anchorSlots, MaxSwarmReviewWorkers), true
			}
		}
	}

	// Mechanical Swarm review round enforcement (L3): planning (plan/explore) and
	// implementation (review/final_review) rounds obey the session's resolved policy.
	// explore is always allowed even when plan review rounds are disabled.
	isPlanReview := strings.EqualFold(kind, "plan") || strings.EqualFold(preset, "plan")
	isExploreStart := strings.EqualFold(kind, "explore") || strings.EqualFold(preset, "explore")
	pol := s.resolveSwarmReviewPolicy(pctx.SessionID)
	if isPlanReview && !isExploreStart {
		if pol.PlanRounds == 0 {
			return "ace_swarm_start: plan swarm review is disabled for this session (plan_swarm_review_rounds=0); skip plan review and proceed directly", true
		}
		state.mu.Lock()
		turnGen := state.ensureTurnGenLocked()
		planClean := state.PlanSwarmClean
		planGen := state.PlanSwarmGen
		planRoundsCompleted := state.PlanSwarmRoundsCompleted
		agentFlowGen := state.AgentFlowGen
		planConsumed := state.PlanSwarmConsumed
		state.mu.Unlock()
		if planClean && planGen == turnGen && agentFlowGen != turnGen {
			return "ace_swarm_start: plan swarm review already completed with 0 actionable findings (early stop); proceed to implementation", true
		}
		if pol.PlanRounds > 0 && planGen == turnGen && planRoundsCompleted >= pol.PlanRounds && agentFlowGen != turnGen && !planConsumed {
			return fmt.Sprintf("ace_swarm_start: plan swarm review already reached the configured maximum (%d/%d rounds) for this turn; proceed to implementation", planRoundsCompleted, pol.PlanRounds), true
		}
	} else if isReviewSwarmStart(preset, kind, diffRef, isolationMode, args.AnchorAdjudicates) {
		if pol.ImplRounds == 0 {
			return "ace_swarm_start: implementation review swarm is disabled for this session (impl_swarm_review_rounds=0); skip review swarm and proceed", true
		}
		state.mu.Lock()
		turnGen := state.ensureTurnGenLocked()
		reviewClean := state.ReviewSwarmClean
		reviewGen := state.ReviewSwarmGen
		reviewRoundsCompleted := state.ReviewSwarmRoundsCompleted
		state.mu.Unlock()
		if reviewClean && reviewGen == turnGen {
			return "ace_swarm_start: implementation review swarm already completed with 0 actionable findings (early stop); stop reviewing and proceed", true
		}
		if pol.ImplRounds > 0 && reviewGen == turnGen && reviewRoundsCompleted >= pol.ImplRounds {
			return fmt.Sprintf("ace_swarm_start: implementation review swarm already reached the configured maximum (%d/%d rounds) for this turn; stop reviewing and proceed", reviewRoundsCompleted, pol.ImplRounds), true
		}
	}

	explicitPID := strings.TrimSpace(args.PrimaryProjectID)
	var primaryPtr *string
	if explicitPID != "" {
		if err := s.authorizeSwarmProject(ctx, pctx, linkedProjectIDs, explicitPID); err != nil {
			return "ace_swarm_start: primary_project_id denied by policy: " + err.Error(), true
		}
		primaryPtr = &explicitPID
	} else if pctx.PrimaryProjectID != nil && strings.TrimSpace(*pctx.PrimaryProjectID) != "" {
		pid := strings.TrimSpace(*pctx.PrimaryProjectID)
		primaryPtr = &pid
	}

	explicitWorktree := strings.TrimSpace(args.WorktreePath)
	targetWorktree := explicitWorktree
	isCallerPrimary := explicitPID == "" || (pctx.PrimaryProjectID != nil && explicitPID == strings.TrimSpace(*pctx.PrimaryProjectID))
	// Resolve the authorized target project's root_path so the read policy context covers
	// that project's root and its managed worktree (<DataDir>/worktrees/<project_id>/...).
	lookupPID := explicitPID
	if lookupPID == "" && primaryPtr != nil {
		lookupPID = strings.TrimSpace(*primaryPtr)
	}
	resolvedProjectRoot := ""
	if lookupPID != "" && (!isCallerPrimary || explicitWorktree != "") && s.db != nil && s.db.Reader() != nil {
		var rp string
		if err := s.db.Reader().QueryRowContext(ctx, `SELECT root_path FROM projects WHERE id = ?;`, lookupPID).Scan(&rp); err == nil {
			resolvedProjectRoot = strings.TrimSpace(rp)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Sprintf("ace_swarm_start: resolve linked project %q root_path: %v", lookupPID, err), true
		}
	}
	if targetWorktree == "" {
		if isCallerPrimary {
			targetWorktree = strings.TrimSpace(pctx.WorktreePath)
		} else {
			targetWorktree = resolvedProjectRoot
		}
	}
	if targetWorktree == "" && !isCallerPrimary {
		// Fail closed: a linked project whose root_path could not be resolved (missing DB row or
		// empty root_path) must never start a swarm with an empty worktree.
		return fmt.Sprintf("ace_swarm_start: worktree_path could not be resolved for project %q", lookupPID), true
	}
	if targetWorktree != "" {
		// Relative worktree paths and symlink canonicalization resolve against the target
		// project's own root, not the caller's primary worktree.
		baseDir := strings.TrimSpace(pctx.WorktreePath)
		if !isCallerPrimary && resolvedProjectRoot != "" {
			baseDir = resolvedProjectRoot
		}
		if s.policy != nil {
			readCtx := pctx
			readCtx.WorktreePath = baseDir
			if primaryPtr != nil && strings.TrimSpace(*primaryPtr) != "" {
				pid := strings.TrimSpace(*primaryPtr)
				readCtx.PrimaryProjectID = &pid
			}
			if resolvedProjectRoot != "" && !slices.Contains(readCtx.LinkedProjectPaths, resolvedProjectRoot) {
				readCtx.LinkedProjectPaths = append(append([]string(nil), readCtx.LinkedProjectPaths...), resolvedProjectRoot)
			}
			if err := s.policy.CheckPathAccess(readCtx, targetWorktree, policy.AccessRead); err != nil {
				return "ace_swarm_start: worktree_path denied by policy: " + err.Error(), true
			}
			canonWT, err := s.policy.ResolveCanonicalPath(baseDir, targetWorktree)
			if err != nil {
				return "ace_swarm_start: worktree_path denied by policy: " + err.Error(), true
			}
			targetWorktree = canonWT
		} else if explicitWorktree != "" && explicitWorktree != strings.TrimSpace(pctx.WorktreePath) {
			return "ace_swarm_start: worktree_path denied by policy: policy broker not configured", true
		}
	}

	var workerCount *int
	if args.WorkerCount != nil {
		wc := *args.WorkerCount
		workerCount = &wc
	}
	var includeAnchor *bool
	if args.IncludeAnchor != nil {
		ia := *args.IncludeAnchor
		includeAnchor = &ia
	}
	var anchorAdjudicates *bool
	if args.AnchorAdjudicates != nil {
		aa := *args.AnchorAdjudicates
		anchorAdjudicates = &aa
	}

	info, err := sc.StartRun(ctx, SwarmStartRequest{
		OriginSessionID:   pctx.SessionID,
		PrimaryProjectID:  primaryPtr,
		WorktreePath:      targetWorktree,
		Preset:            preset,
		Kind:              kind,
		Title:             title,
		Goal:              goal,
		DiffRef:           diffRef,
		IsolationMode:     isolationMode,
		WorkerCount:       workerCount,
		IncludeAnchor:     includeAnchor,
		AnchorAdjudicates: anchorAdjudicates,
		Lenses:            lenses,
		WorkerExtras:      workerExtras,
		Anchor:            anchor,
		TimeoutSec:        args.TimeoutSec,
		MaxCostUSD:        args.MaxCostUSD,
		Quorum:            args.Quorum,
		Wait:              wait,
		WaitTimeoutSec:    waitTimeoutSec,
	})
	if err != nil {
		return fmt.Sprintf("ace_swarm_start: %v", err), true
	}
	s.recordSwarmPlanCredit(state, pctx.SessionID, &info, false)
	if wait {
		info = annotateSwarmWaitResult(info)
	}
	return marshalSwarmRunInfo("ace_swarm_start", info)
}

func (s *Server) toolSwarmWait(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	sc := s.swarmController()
	if sc == nil {
		return "ace_swarm_wait: swarm controller not configured", true
	}
	if state == nil {
		return "ace_swarm_wait: missing session state", true
	}
	state.mu.Lock()
	isFlowWorker := state.IsFlowWorker
	isSwarmWorker := state.IsSwarmWorker
	ephemeral := state.EphemeralNoSessionRow
	callerSID := state.Policy.SessionID
	state.mu.Unlock()
	if isFlowWorker || isSwarmWorker {
		return "ace_swarm_wait: refused inside a flow or swarm worker session", true
	}
	if ephemeral {
		return "ace_swarm_wait: refused inside an ephemeral session", true
	}

	var args struct {
		RunID      string `json:"run_id"`
		TimeoutSec *int   `json:"timeout_sec"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return "ace_swarm_wait: " + err.Error(), true
	}
	runID := strings.TrimSpace(args.RunID)
	if runID == "" {
		return "ace_swarm_wait: run_id is required", true
	}
	timeoutSec := defaultSwarmWaitCallTimeoutSec
	if args.TimeoutSec != nil {
		if *args.TimeoutSec < 1 || *args.TimeoutSec > MaxSwarmWaitTimeoutSec {
			return fmt.Sprintf("ace_swarm_wait: timeout_sec must be in 1..%d", MaxSwarmWaitTimeoutSec), true
		}
		timeoutSec = *args.TimeoutSec
	}
	info, err := sc.WaitRun(ctx, runID, time.Duration(timeoutSec)*time.Second)
	if err != nil {
		return fmt.Sprintf("ace_swarm_wait: %v", err), true
	}
	switch strings.ToLower(strings.TrimSpace(info.Status)) {
	case "failed", "canceled":
		revokeID := strings.TrimSpace(info.ID)
		if revokeID == "" {
			revokeID = runID
		}
		revokeSwarmPlanCredit(state, revokeID)
	default:
		s.recordSwarmPlanCredit(state, callerSID, &info, true)
	}
	return marshalSwarmRunInfo("ace_swarm_wait", annotateSwarmWaitResult(info))
}

func (s *Server) toolSwarmGet(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	sc := s.swarmController()
	if sc == nil {
		return "ace_swarm_get: swarm controller not configured", true
	}
	if state == nil {
		return "ace_swarm_get: missing session state", true
	}
	state.mu.Lock()
	isFlowWorker := state.IsFlowWorker
	isSwarmWorker := state.IsSwarmWorker
	ephemeral := state.EphemeralNoSessionRow
	isSideSession := state.IsSideSession
	parentSessionID := strings.TrimSpace(state.ParentSessionID)
	state.mu.Unlock()
	if isFlowWorker || isSwarmWorker {
		return "ace_swarm_get: refused inside a flow or swarm worker session", true
	}
	if ephemeral {
		return "ace_swarm_get: refused inside an ephemeral session", true
	}
	if isSideSession && parentSessionID == "" {
		return "ace_swarm_get: side session is missing parent_session_id", true
	}

	var args struct {
		RunID          string `json:"run_id"`
		IncludeEntries bool   `json:"include_entries"`
		SinceSeq       int64  `json:"since_seq"`
		Limit          int    `json:"limit"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return "ace_swarm_get: " + err.Error(), true
	}
	runID := strings.TrimSpace(args.RunID)
	if runID == "" {
		return "ace_swarm_get: run_id is required", true
	}
	if args.SinceSeq < 0 {
		return "ace_swarm_get: since_seq must be >= 0", true
	}
	if args.Limit < 0 {
		return "ace_swarm_get: limit must be >= 0", true
	}
	limit := args.Limit
	if limit > MaxSwarmBoardLimit {
		limit = MaxSwarmBoardLimit
	}
	info, err := sc.GetRun(ctx, runID, args.IncludeEntries, args.SinceSeq, limit)
	if err != nil {
		return fmt.Sprintf("ace_swarm_get: %v", err), true
	}
	if isSideSession {
		if info.OriginSessionID == nil || strings.TrimSpace(*info.OriginSessionID) != parentSessionID {
			return "ace_swarm_get: swarm run is not accessible from this side session", true
		}
	}
	return marshalSwarmRunInfo("ace_swarm_get", info)
}

func (s *Server) toolSwarmList(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	sc := s.swarmController()
	if sc == nil {
		return "ace_swarm_list: swarm controller not configured", true
	}
	if state == nil {
		return "ace_swarm_list: missing session state", true
	}
	state.mu.Lock()
	sessionID := state.Policy.SessionID
	isFlowWorker := state.IsFlowWorker
	isSwarmWorker := state.IsSwarmWorker
	ephemeral := state.EphemeralNoSessionRow
	isSideSession := state.IsSideSession
	parentSessionID := strings.TrimSpace(state.ParentSessionID)
	state.mu.Unlock()
	if isFlowWorker || isSwarmWorker {
		return "ace_swarm_list: refused inside a flow or swarm worker session", true
	}
	if ephemeral {
		return "ace_swarm_list: refused inside an ephemeral session", true
	}

	var args struct {
		ActiveOnly        bool `json:"active_only"`
		OriginSessionOnly bool `json:"origin_session_only"`
		Limit             int  `json:"limit"`
	}
	if err := decodeOptionalStrictArgs(rawArgs, &args); err != nil {
		return "ace_swarm_list: " + err.Error(), true
	}
	if args.Limit < 0 {
		return "ace_swarm_list: limit must be >= 0", true
	}
	limit := args.Limit
	if limit > MaxSwarmBoardLimit {
		limit = MaxSwarmBoardLimit
	}
	originSID := ""
	if isSideSession {
		if parentSessionID == "" {
			return "ace_swarm_list: side session is missing parent_session_id", true
		}
		originSID = parentSessionID
	} else if args.OriginSessionOnly {
		originSID = sessionID
	}
	runs, err := sc.ListRuns(ctx, args.ActiveOnly, originSID, limit)
	if err != nil {
		return fmt.Sprintf("ace_swarm_list: %v", err), true
	}
	if runs == nil {
		runs = []SwarmRunSummary{}
	}
	out, merr := json.Marshal(map[string]any{"swarms": runs})
	if merr != nil {
		return fmt.Sprintf("ace_swarm_list: marshal result: %v", merr), true
	}
	return string(out), false
}

func (s *Server) toolSwarmControl(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	sc := s.swarmController()
	if sc == nil {
		return "ace_swarm_control: swarm controller not configured", true
	}
	if state == nil {
		return "ace_swarm_control: missing session state", true
	}
	state.mu.Lock()
	isFlowWorker := state.IsFlowWorker
	isSwarmWorker := state.IsSwarmWorker
	ephemeral := state.EphemeralNoSessionRow
	state.mu.Unlock()
	if isFlowWorker || isSwarmWorker {
		return "ace_swarm_control: refused inside a flow or swarm worker session", true
	}
	if ephemeral {
		return "ace_swarm_control: refused inside an ephemeral session", true
	}

	var args struct {
		RunID    string         `json:"run_id"`
		Action   string         `json:"action"`
		MemberID string         `json:"member_id"`
		Text     string         `json:"text"`
		Member   *SwarmLensSpec `json:"member"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return "ace_swarm_control: " + err.Error(), true
	}
	runID := strings.TrimSpace(args.RunID)
	if runID == "" {
		return "ace_swarm_control: run_id is required", true
	}
	action := strings.TrimSpace(args.Action)
	memberID := strings.TrimSpace(args.MemberID)
	text := strings.TrimSpace(args.Text)
	var member *SwarmLensSpec
	switch action {
	case "steer":
		if text == "" {
			return "ace_swarm_control: text is required for steer", true
		}
	case "add_member":
		if args.Member == nil {
			return "ace_swarm_control: member is required for add_member", true
		}
		norm, errMsg := normalizeAndValidateSwarmLens("ace_swarm_control", "member", *args.Member)
		if errMsg != "" {
			return errMsg, true
		}
		member = &norm
	case "cancel_member":
		if memberID == "" {
			return "ace_swarm_control: member_id is required for cancel_member", true
		}
	case "cancel":
	default:
		return fmt.Sprintf("ace_swarm_control: unsupported action %q (must be steer, add_member, cancel_member, or cancel)", action), true
	}
	info, err := sc.ControlRun(ctx, SwarmControlRequest{
		RunID:    runID,
		Action:   action,
		MemberID: memberID,
		Text:     text,
		Member:   member,
	})
	if err != nil {
		return fmt.Sprintf("ace_swarm_control: %v", err), true
	}
	if strings.EqualFold(action, "cancel") {
		revokeSwarmPlanCredit(state, runID)
	}
	return marshalSwarmRunInfo("ace_swarm_control", info)
}

func (s *Server) toolSwarmPost(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	sc := s.swarmController()
	if sc == nil {
		return "ace_swarm_post: swarm controller not configured", true
	}
	if state == nil {
		return "ace_swarm_post: missing session state", true
	}
	state.mu.Lock()
	sessionID := state.Policy.SessionID
	isSwarmWorker := state.IsSwarmWorker
	state.mu.Unlock()
	if !isSwarmWorker {
		return "ace_swarm_post: only available to swarm worker sessions", true
	}

	var args struct {
		EntryKind         *string `json:"entry_kind"`
		Severity          string  `json:"severity"`
		Category          string  `json:"category"`
		FilePath          string  `json:"file_path"`
		LineStart         int     `json:"line_start"`
		LineEnd           int     `json:"line_end"`
		Symbol            string  `json:"symbol"`
		Title             string  `json:"title"`
		Detail            string  `json:"detail"`
		EvidenceSnippet   string  `json:"evidence_snippet"`
		SuggestedFix      string  `json:"suggested_fix"`
		Confidence        string  `json:"confidence"`
		PayloadBlobSHA256 string  `json:"payload_blob_sha256"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return "ace_swarm_post: " + err.Error(), true
	}

	entryKind := "finding"
	if args.EntryKind != nil {
		entryKind = strings.TrimSpace(*args.EntryKind)
	}
	switch entryKind {
	case "finding", "note", "question", "answer", "claim", "adjudication":
	default:
		return fmt.Sprintf("ace_swarm_post: invalid entry_kind %q (must be finding, note, question, answer, claim, or adjudication)", entryKind), true
	}
	severity := strings.TrimSpace(args.Severity)
	switch severity {
	case "", "P0", "P1", "P2", "info":
	default:
		return fmt.Sprintf("ace_swarm_post: invalid severity %q (must be empty, P0, P1, P2, or info)", severity), true
	}
	confidence := strings.TrimSpace(args.Confidence)
	switch confidence {
	case "", "high", "medium", "low":
	default:
		return fmt.Sprintf("ace_swarm_post: invalid confidence %q (must be empty, high, medium, or low)", confidence), true
	}
	title := strings.TrimSpace(args.Title)
	detail := strings.TrimSpace(args.Detail)
	if title == "" && detail == "" {
		return "ace_swarm_post: title or detail is required", true
	}
	if args.LineStart < 0 || args.LineEnd < 0 {
		return "ace_swarm_post: line_start and line_end must be >= 0", true
	}
	if args.LineEnd > 0 && args.LineStart > args.LineEnd {
		return "ace_swarm_post: line_end must be >= line_start", true
	}

	posted, err := sc.PostEntry(ctx, sessionID, SwarmEntryInput{
		EntryKind:         entryKind,
		Severity:          severity,
		Category:          strings.TrimSpace(args.Category),
		FilePath:          strings.TrimSpace(args.FilePath),
		LineStart:         args.LineStart,
		LineEnd:           args.LineEnd,
		Symbol:            strings.TrimSpace(args.Symbol),
		Title:             title,
		Detail:            detail,
		EvidenceSnippet:   args.EvidenceSnippet,
		SuggestedFix:      args.SuggestedFix,
		Confidence:        confidence,
		PayloadBlobSHA256: strings.TrimSpace(args.PayloadBlobSHA256),
	})
	if err != nil {
		return fmt.Sprintf("ace_swarm_post: %v", err), true
	}
	out, merr := json.Marshal(posted)
	if merr != nil {
		return fmt.Sprintf("ace_swarm_post: marshal result: %v", merr), true
	}
	return string(out), false
}

func (s *Server) toolSwarmBoard(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	sc := s.swarmController()
	if sc == nil {
		return "ace_swarm_board: swarm controller not configured", true
	}
	if state == nil {
		return "ace_swarm_board: missing session state", true
	}
	state.mu.Lock()
	sessionID := state.Policy.SessionID
	isSwarmWorker := state.IsSwarmWorker
	isolationMode := state.SwarmIsolationMode
	boardReadable := state.SwarmBoardReadable
	state.mu.Unlock()
	if !isSwarmWorker {
		return "ace_swarm_board: only available to swarm worker sessions", true
	}
	if isolationMode != "shared_board" && !boardReadable {
		return "ace_swarm_board: disabled unless swarm isolation_mode is shared_board or board reading is enabled", true
	}

	var args struct {
		SinceSeq int64 `json:"since_seq"`
		Limit    *int  `json:"limit"`
	}
	if err := decodeOptionalStrictArgs(rawArgs, &args); err != nil {
		return "ace_swarm_board: " + err.Error(), true
	}
	if args.SinceSeq < 0 {
		return "ace_swarm_board: since_seq must be >= 0", true
	}
	limit := DefaultSwarmBoardLimit
	if args.Limit != nil {
		limit = *args.Limit
		if limit < 1 {
			limit = 1
		}
		if limit > MaxSwarmBoardLimit {
			limit = MaxSwarmBoardLimit
		}
	}

	entries, nextSeq, err := sc.ReadBoard(ctx, sessionID, args.SinceSeq, limit)
	if err != nil {
		return fmt.Sprintf("ace_swarm_board: %v", err), true
	}
	if entries == nil {
		entries = []SwarmBoardEntry{}
	}
	// Byte-bounded pagination: keep a leading prefix of the fetched entries whose
	// serialized payload fits DefaultSwarmBoardMaxBytes, always retaining at least one
	// entry so since_seq=next_seq makes forward progress even for a single oversized entry.
	page := make([]SwarmBoardEntry, 0, len(entries))
	truncated := false
	for i := range entries {
		trial := make([]SwarmBoardEntry, i+1)
		copy(trial, entries[:i+1])
		probe, perr := json.Marshal(SwarmBoardResponse{
			Entries: trial,
			NextSeq: nextSeq,
			HasMore: i < len(entries)-1,
		})
		if perr != nil {
			return fmt.Sprintf("ace_swarm_board: marshal result: %v", perr), true
		}
		if len(probe) > DefaultSwarmBoardMaxBytes && len(page) > 0 {
			truncated = true
			break
		}
		page = trial
	}
	resp := SwarmBoardResponse{Entries: page, NextSeq: nextSeq}
	if truncated {
		// Resume at the exact next entry: since_seq must equal the last included entry's seq.
		resp.NextSeq = page[len(page)-1].Seq
		resp.HasMore = true
	}
	out, merr := json.Marshal(resp)
	if merr != nil {
		return fmt.Sprintf("ace_swarm_board: marshal result: %v", merr), true
	}
	return string(out), false
}
