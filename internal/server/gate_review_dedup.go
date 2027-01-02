package server

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/AttODao/ace-lab/internal/mcp"
)

// completedReviewSwarmReuse inspects ONLY the most recent review/final_review swarm run
// for sessionID (newest-first from ListRuns) and returns its run id + workspace
// fingerprint when that run is a clean verified review:
//
//   - status == "done" (a newer failed/canceled/partial review run never falls back to an
//     older done run),
//   - not workspace_drifted and failed_count == 0,
//   - non-empty workspace_fingerprint,
//   - healthy anchor adjudication (anchor_adjudicated true, or a clean skip reason
//     "no_findings" / "no_actionable_findings" — timeouts, failures, and empty skip
//     reasons are rejected), and
//   - zero unresolved blocking consensus findings: only refuted findings and findings at
//     severity "p2" / "info" are non-blocking, so P0, P1, an empty severity, or any unknown
//     severity keeps the run unresolved (fail-closed parity with
//     swarm.hasActionablePhase1Findings).
//
// Any non-clean or unavailable latest run returns empty values so the gate reviewer
// launches a fresh swarm.
func (s *Server) completedReviewSwarmReuse(ctx context.Context, sessionID string) (runID, fingerprint string) {
	if s == nil || s.swarm == nil || strings.TrimSpace(sessionID) == "" {
		return "", ""
	}
	runs, err := s.swarm.ListRuns(ctx, false, sessionID, 20)
	if err != nil {
		return "", ""
	}
	var latest *mcp.SwarmRunSummary
	for i := range runs {
		preset := strings.ToLower(strings.TrimSpace(runs[i].Preset))
		if preset != "review" && preset != "final_review" && !strings.EqualFold(strings.TrimSpace(runs[i].Kind), "review") {
			continue
		}
		latest = &runs[i]
		break
	}
	if latest == nil || latest.Status != "done" {
		return "", ""
	}
	info, gerr := s.swarm.GetRun(ctx, latest.ID, false, 0, 1)
	if gerr != nil {
		return "", ""
	}
	var digest struct {
		WorkspaceFingerprint string `json:"workspace_fingerprint"`
		WorkspaceDrifted     bool   `json:"workspace_drifted"`
		FailedCount          int    `json:"failed_count"`
		AnchorAdjudicated    bool   `json:"anchor_adjudicated"`
		AnchorSkipReason     string `json:"anchor_skip_reason"`
		ConsensusFindings    []struct {
			Severity      string `json:"severity"`
			AnchorVerdict string `json:"anchor_verdict"`
		} `json:"consensus_findings"`
	}
	if len(info.Digest) == 0 || json.Unmarshal(info.Digest, &digest) != nil {
		return "", ""
	}
	if digest.WorkspaceDrifted || digest.FailedCount != 0 {
		return "", ""
	}
	if !digest.AnchorAdjudicated {
		switch strings.TrimSpace(digest.AnchorSkipReason) {
		case "no_findings", "no_actionable_findings":
		default:
			return "", ""
		}
	}
	fp := strings.TrimSpace(digest.WorkspaceFingerprint)
	if fp == "" {
		return "", ""
	}
	for _, f := range digest.ConsensusFindings {
		if strings.EqualFold(strings.TrimSpace(f.AnchorVerdict), "refuted") {
			continue
		}
		// Fail-closed parity with swarm.hasActionablePhase1Findings: only P2 and info
		// findings are non-blocking, so an empty or unknown severity keeps the review
		// unresolved and forces a fresh swarm launch.
		switch strings.ToLower(strings.TrimSpace(f.Severity)) {
		case "p2", "info":
		default:
			return "", ""
		}
	}
	return latest.ID, fp
}
