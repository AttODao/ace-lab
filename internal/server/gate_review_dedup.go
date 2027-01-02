package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/AttODao/ace-lab/internal/mcp"
)

func resolveGitWorktreeRoot(cleaned string) string {
	if !filepath.IsAbs(cleaned) {
		return cleaned
	}
	cur := cleaned
	if st, err := os.Stat(cur); err == nil && !st.IsDir() {
		cur = filepath.Dir(cur)
	}
	for {
		if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil {
			if resolved, rerr := filepath.EvalSymlinks(cur); rerr == nil && strings.TrimSpace(resolved) != "" {
				return filepath.Clean(resolved)
			}
			return filepath.Clean(cur)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned
		}
		cur = parent
	}
}

func normalizeReuseWorktreePath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	cleaned := filepath.Clean(trimmed)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil && strings.TrimSpace(resolved) != "" {
		cleaned = filepath.Clean(resolved)
	}
	return resolveGitWorktreeRoot(cleaned)
}

// completedReviewSwarmReuse inspects ONLY the most recent review/final_review swarm run
// for sessionID scoped to worktreePath (newest-first from ListRuns) and returns its run
// id + workspace fingerprint when that run is a clean verified review:
//
//   - when worktreePath is non-empty, worktree paths are canonicalized to their Git
//     worktree top-level root (or clean canonical path when not inside a Git worktree);
//     non-matching and unattributed review runs (empty WorktreePath on both summary and
//     GetRun) are skipped (fail-closed — never matched against an explicit worktreePath),
//     and GetRun info.WorktreePath must be non-empty and equal to the target worktree,
//   - status == "done" on the newest matching review run (a newer failed/canceled/partial/
//     running review run on the same worktree never falls back to an older done run),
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
// Any non-clean or unavailable latest matching run returns empty values so the gate
// reviewer launches a fresh swarm.
func (s *Server) completedReviewSwarmReuse(ctx context.Context, sessionID, worktreePath string) (runID, fingerprint string) {
	if s == nil || s.swarm == nil || strings.TrimSpace(sessionID) == "" {
		return "", ""
	}
	runs, err := s.swarm.ListRuns(ctx, false, sessionID, 200)
	if err != nil {
		return "", ""
	}
	wantWT := normalizeReuseWorktreePath(worktreePath)
	var (
		latest     *mcp.SwarmRunSummary
		latestInfo *mcp.SwarmRunInfo
	)
	for i := range runs {
		preset := strings.ToLower(strings.TrimSpace(runs[i].Preset))
		if preset != "review" && preset != "final_review" && !strings.EqualFold(strings.TrimSpace(runs[i].Kind), "review") {
			continue
		}
		if wantWT != "" {
			if summaryWT := normalizeReuseWorktreePath(runs[i].WorktreePath); summaryWT != "" {
				if summaryWT != wantWT {
					continue
				}
			} else {
				info, gerr := s.swarm.GetRun(ctx, runs[i].ID, false, 0, 1)
				if gerr != nil {
					return "", ""
				}
				infoWT := normalizeReuseWorktreePath(info.WorktreePath)
				if infoWT == "" || infoWT != wantWT {
					continue
				}
				latestInfo = &info
			}
		}
		latest = &runs[i]
		break
	}
	if latest == nil || latest.Status != "done" {
		return "", ""
	}
	var info mcp.SwarmRunInfo
	if latestInfo != nil {
		info = *latestInfo
	} else {
		var gerr error
		info, gerr = s.swarm.GetRun(ctx, latest.ID, false, 0, 1)
		if gerr != nil {
			return "", ""
		}
	}
	if info.Status != "" && info.Status != "done" {
		return "", ""
	}
	if wantWT != "" {
		infoWT := normalizeReuseWorktreePath(info.WorktreePath)
		if infoWT == "" || infoWT != wantWT {
			return "", ""
		}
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
