// Package swarm implements L6 read-only multi-agent swarm orchestration,
// SQLite persistence, and zero-token shared-context pre-hydration.
package swarm

import (
	"errors"
	"strings"

	"github.com/AttODao/ace-lab/internal/mcp"
)

// SwarmLensSpec aliases mcp.SwarmLensSpec so package swarm callers share the exact MCP spec type.
type SwarmLensSpec = mcp.SwarmLensSpec

// SwarmWorkerExtra aliases mcp.SwarmWorkerExtra for per-worker delta briefs.
type SwarmWorkerExtra = mcp.SwarmWorkerExtra

// MergePromptFocusWithExtra cleanly appends per-worker delta instructions (extra) onto a
// member's base promptFocus without duplicating identical text or repeating the shared goal.
func MergePromptFocusWithExtra(promptFocus, extra string) string {
	focus := strings.TrimSpace(promptFocus)
	delta := strings.TrimSpace(extra)
	if delta == "" {
		return focus
	}
	if focus == "" {
		return delta
	}
	if focus == delta {
		return focus
	}
	return focus + "\n\n" + delta
}

// Swarm run lifecycle statuses matching swarm_runs.status CHECK constraint.
const (
	StatusQueued       = "queued"
	StatusRunning      = "running"
	StatusAdjudicating = "adjudicating"
	StatusSynthesizing = "synthesizing"
	StatusDone         = "done"
	StatusPartialDone  = "partial_done"
	StatusFailed       = "failed"
	StatusCanceled     = "canceled"
)

// Swarm member lifecycle statuses matching swarm_members.status CHECK constraint.
const (
	MemberQueued       = "queued"
	MemberRunning      = "running"
	MemberAdjudicating = "adjudicating"
	MemberDone         = "done"
	MemberFailed       = "failed"
	MemberCanceled     = "canceled"
	MemberTimedOut     = "timed_out"
)

// Swarm isolation modes matching swarm_runs.isolation_mode CHECK constraint.
const (
	IsolationBlind       = "blind"
	IsolationSharedBoard = "shared_board"
)

// Swarm member role kinds matching swarm_members.role_kind CHECK constraint.
const (
	RoleLens   = "lens"
	RoleAnchor = "anchor"
)

// Swarm board entry kinds matching swarm_entries.entry_kind CHECK constraint.
const (
	EntryFinding      = "finding"
	EntryNote         = "note"
	EntryQuestion     = "question"
	EntryAnswer       = "answer"
	EntryClaim        = "claim"
	EntryAdjudication = "adjudication"
)

// Swarm entry verification statuses matching swarm_entries.verification_status CHECK constraint.
const (
	VerifyUnverified      = "unverified"
	VerifyVerified        = "verified"
	VerifySnippetMismatch = "snippet_mismatch"
	VerifyFileMissing     = "file_missing"
	VerifyRefuted         = "refuted"
	VerifyConfirmed       = "confirmed"
)

// Hard limits and retention defaults for swarm runs.
const (
	MaxReviewWorkersHardCap = 5
	MaxSharedContextBytes   = 32 * 1024
	DefaultRetentionHours   = 168
)

// Sentinel errors returned by swarm store and engine operations.
var (
	ErrSwarmNotFound       = errors.New("swarm: run not found")
	ErrSwarmInvalidSpec    = errors.New("swarm: invalid spec")
	ErrSwarmPhaseClosed    = errors.New("swarm: phase closed")
	ErrSwarmCapExceeded    = errors.New("swarm: cap exceeded")
	ErrSwarmMemberNotFound = errors.New("swarm: member not found")
)

// RunRow mirrors a persisted row in swarm_runs.
type RunRow struct {
	ID                string  `json:"id"`
	OriginSessionID   *string `json:"origin_session_id,omitempty"`
	PrimaryProjectID  *string `json:"primary_project_id,omitempty"`
	Kind              string  `json:"kind"`
	Preset            string  `json:"preset,omitempty"`
	IsolationMode     string  `json:"isolation_mode"`
	Title             string  `json:"title"`
	Goal              string  `json:"goal"`
	WorktreePath      string  `json:"worktree_path,omitempty"`
	BaseHeadSHA       string  `json:"base_head_sha,omitempty"`
	DiffRef           string  `json:"diff_ref,omitempty"`
	Status            string  `json:"status"`
	Quorum            int     `json:"quorum"`
	MaxCostUSD        float64 `json:"max_cost_usd"`
	EstCostUSD        float64 `json:"est_cost_usd"`
	AnchorAdjudicated bool    `json:"anchor_adjudicated"`
	DigestJSON        string  `json:"digest_json,omitempty"`
	ErrorSummary      string  `json:"error_summary,omitempty"`
	CreatedAt         int64   `json:"created_at"`
	StartedAt         *int64  `json:"started_at,omitempty"`
	FinishedAt        *int64  `json:"finished_at,omitempty"`
}

// MemberRow mirrors a persisted row in swarm_members.
type MemberRow struct {
	RunID                 string  `json:"run_id"`
	MemberID              string  `json:"member_id"`
	Title                 string  `json:"title"`
	RoleKind              string  `json:"role_kind"`
	EngineID              string  `json:"engine_id"`
	ModelID               string  `json:"model_id"`
	Effort                string  `json:"effort,omitempty"`
	BehaviorProfileID     string  `json:"behavior_profile_id,omitempty"`
	PromptFocus           string  `json:"prompt_focus,omitempty"`
	Status                string  `json:"status"`
	Phase                 string  `json:"phase,omitempty"`
	ToolCalls             int     `json:"tool_calls"`
	InputTokens           int64   `json:"input_tokens"`
	CachedInputTokens     int64   `json:"cached_input_tokens"`
	OutputTokens          int64   `json:"output_tokens"`
	EstCostUSD            float64 `json:"est_cost_usd"`
	SummaryText           string  `json:"summary_text,omitempty"`
	ErrorSummary          string  `json:"error_summary,omitempty"`
	SpilledBlobHashesJSON string  `json:"spilled_blob_hashes_json,omitempty"`
	StartedAt             *int64  `json:"started_at,omitempty"`
	FinishedAt            *int64  `json:"finished_at,omitempty"`
}

// EntryRow mirrors a persisted row in swarm_entries.
type EntryRow struct {
	Seq                int64   `json:"seq"`
	RunID              string  `json:"run_id"`
	MemberID           string  `json:"member_id"`
	EntryKind          string  `json:"entry_kind"`
	Severity           string  `json:"severity,omitempty"`
	Category           string  `json:"category,omitempty"`
	FilePath           string  `json:"file_path,omitempty"`
	LineStart          int     `json:"line_start,omitempty"`
	LineEnd            int     `json:"line_end,omitempty"`
	Symbol             string  `json:"symbol,omitempty"`
	Title              string  `json:"title,omitempty"`
	Detail             string  `json:"detail,omitempty"`
	EvidenceSnippet    string  `json:"evidence_snippet,omitempty"`
	SuggestedFix       string  `json:"suggested_fix,omitempty"`
	Confidence         string  `json:"confidence,omitempty"`
	VerificationStatus string  `json:"verification_status,omitempty"`
	PayloadBlobSHA256  *string `json:"payload_blob_sha256,omitempty"`
	CreatedAt          int64   `json:"created_at"`
}

// ConsensusFinding represents a deduplicated, verified, and optionally anchor-adjudicated swarm finding.
type ConsensusFinding struct {
	Severity           string   `json:"severity,omitempty"`
	Category           string   `json:"category,omitempty"`
	FilePath           string   `json:"file_path,omitempty"`
	LineStart          int      `json:"line_start,omitempty"`
	LineEnd            int      `json:"line_end,omitempty"`
	Symbol             string   `json:"symbol,omitempty"`
	Title              string   `json:"title"`
	Detail             string   `json:"detail,omitempty"`
	SuggestedFix       string   `json:"suggested_fix,omitempty"`
	Confidence         string   `json:"confidence,omitempty"`
	VerificationStatus string   `json:"verification_status,omitempty"`
	AnchorVerdict      string   `json:"anchor_verdict,omitempty"`
	MemberIDs          []string `json:"member_ids,omitempty"`
	EntrySeqs          []int64  `json:"entry_seqs,omitempty"`
	AgreementCount     int      `json:"agreement_count"`
}

// Digest is the final synthesized JSON summary persisted in swarm_runs.digest_json.
type Digest struct {
	Status               string             `json:"status"`
	Summary              string             `json:"summary"`
	MemberCount          int                `json:"member_count"`
	DoneCount            int                `json:"done_count"`
	FailedCount          int                `json:"failed_count"`
	Quorum               int                `json:"quorum"`
	AnchorAdjudicated    bool               `json:"anchor_adjudicated"`
	AnchorSkipReason     string             `json:"anchor_skip_reason,omitempty"`
	WorkspaceDrifted     bool               `json:"workspace_drifted"`
	DriftWarning         string             `json:"drift_warning,omitempty"`
	WorkspaceFingerprint string             `json:"workspace_fingerprint,omitempty"`
	CacheHitRatio        float64            `json:"cache_hit_ratio"`
	EstCostUSD           float64            `json:"est_cost_usd"`
	ConsensusFindings    []ConsensusFinding `json:"consensus_findings"`
	RejectedFindings     []ConsensusFinding `json:"rejected_findings,omitempty"`
	Notes                []string           `json:"notes,omitempty"`
	OpenQuestions        []string           `json:"open_questions,omitempty"`
}

// MemberDeltaPayload is the ephemeral streaming payload published for live swarm member progress.
type MemberDeltaPayload struct {
	RunID             string  `json:"run_id"`
	MemberID          string  `json:"member_id"`
	Phase             string  `json:"phase,omitempty"`
	Status            string  `json:"status"`
	ToolCalls         int     `json:"tool_calls"`
	TextPreview       string  `json:"text_preview,omitempty"`
	ReasoningPreview  string  `json:"reasoning_preview,omitempty"`
	InputTokens       int64   `json:"input_tokens"`
	CachedInputTokens int64   `json:"cached_input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	EstCostUSD        float64 `json:"est_cost_usd"`
	TSMS              int64   `json:"ts_ms"`
}

// IsReviewSwarm reports whether the requested swarm triggers the review worker hard cap.
func IsReviewSwarm(preset, kind, diffRef, isolationMode string, anchorAdjudicates bool) bool {
	p := strings.TrimSpace(preset)
	if strings.EqualFold(p, "review") || strings.EqualFold(p, "final_review") {
		return true
	}
	if strings.TrimSpace(kind) == "review" {
		return true
	}
	if strings.TrimSpace(diffRef) != "" {
		return true
	}
	if anchorAdjudicates {
		return true
	}
	if strings.TrimSpace(isolationMode) == IsolationBlind {
		return true
	}
	return false
}

// IsTerminalRunStatus reports whether status is a terminal swarm_runs state.
func IsTerminalRunStatus(status string) bool {
	switch status {
	case StatusDone, StatusPartialDone, StatusFailed, StatusCanceled:
		return true
	default:
		return false
	}
}

// IsTerminalMemberStatus reports whether status is a terminal swarm_members state.
func IsTerminalMemberStatus(status string) bool {
	switch status {
	case MemberDone, MemberFailed, MemberCanceled, MemberTimedOut:
		return true
	default:
		return false
	}
}
