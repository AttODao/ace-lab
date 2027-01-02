package server

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/AttODao/ace-lab/internal/swarm"
)

func TestCompletedReviewSwarmReuseFilters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const sid = "s-dedup"

	digestJSON := func(t *testing.T, fields map[string]any) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatalf("marshal digest: %v", err)
		}
		return raw
	}
	cleanDigest := func(t *testing.T) json.RawMessage {
		return digestJSON(t, map[string]any{
			"workspace_fingerprint": "fp-clean",
			"workspace_drifted":     false,
			"failed_count":          0,
			"anchor_adjudicated":    true,
			"consensus_findings":    []any{},
		})
	}

	type runSpec struct {
		id     string
		kind   string
		preset string
		status string
		digest json.RawMessage
	}
	cases := []struct {
		name      string
		runs      []runSpec
		wantRunID string
		wantFP    string
	}{
		{
			name: "clean_anchor_adjudicated_accepted",
			runs: []runSpec{{id: "r1", preset: "review", status: "done", digest: cleanDigest(t)}},
			// ListRuns returns newest-first; a single run is both newest and latest.
			wantRunID: "r1", wantFP: "fp-clean",
		},
		{
			name: "clean_no_findings_skip_accepted",
			runs: []runSpec{{id: "r1", preset: "final_review", status: "done", digest: digestJSON(t, map[string]any{
				"workspace_fingerprint": "fp-clean",
				"anchor_adjudicated":    false,
				"anchor_skip_reason":    "no_findings",
			})}},
			wantRunID: "r1", wantFP: "fp-clean",
		},
		{
			name: "clean_no_actionable_findings_skip_accepted",
			runs: []runSpec{{id: "r1", preset: "review", status: "done", digest: digestJSON(t, map[string]any{
				"workspace_fingerprint": "fp-clean",
				"anchor_adjudicated":    false,
				"anchor_skip_reason":    "no_actionable_findings",
			})}},
			wantRunID: "r1", wantFP: "fp-clean",
		},
		{
			name: "drifted_rejected",
			runs: []runSpec{{id: "r1", preset: "review", status: "done", digest: digestJSON(t, map[string]any{
				"workspace_fingerprint": "fp-clean",
				"workspace_drifted":     true,
				"anchor_adjudicated":    true,
			})}},
		},
		{
			name: "failed_member_rejected",
			runs: []runSpec{{id: "r1", preset: "review", status: "done", digest: digestJSON(t, map[string]any{
				"workspace_fingerprint": "fp-clean",
				"failed_count":          1,
				"anchor_adjudicated":    true,
			})}},
		},
		{
			name: "anchor_timeout_rejected",
			runs: []runSpec{{id: "r1", preset: "review", status: "done", digest: digestJSON(t, map[string]any{
				"workspace_fingerprint": "fp-clean",
				"anchor_adjudicated":    false,
				"anchor_skip_reason":    "phase2 adjudication timed out",
			})}},
		},
		{
			name: "anchor_failed_empty_skip_reason_rejected",
			runs: []runSpec{{id: "r1", preset: "review", status: "done", digest: digestJSON(t, map[string]any{
				"workspace_fingerprint": "fp-clean",
				"anchor_adjudicated":    false,
				"anchor_skip_reason":    "",
			})}},
		},
		{
			name: "p1_finding_rejected",
			runs: []runSpec{{id: "r1", preset: "review", status: "done", digest: digestJSON(t, map[string]any{
				"workspace_fingerprint": "fp-clean",
				"anchor_adjudicated":    true,
				"consensus_findings":    []any{map[string]any{"severity": "P1"}},
			})}},
		},
		{
			// Fail-closed parity with hasActionablePhase1Findings: an unrefuted finding
			// without a severity label is still unresolved and must not be reused.
			name: "empty_severity_unrefuted_finding_rejected",
			runs: []runSpec{{id: "r1", preset: "review", status: "done", digest: digestJSON(t, map[string]any{
				"workspace_fingerprint": "fp-clean",
				"anchor_adjudicated":    true,
				"consensus_findings":    []any{map[string]any{"severity": "", "anchor_verdict": "confirmed"}},
			})}},
		},
		{
			name: "missing_severity_key_unrefuted_finding_rejected",
			runs: []runSpec{{id: "r1", preset: "review", status: "done", digest: digestJSON(t, map[string]any{
				"workspace_fingerprint": "fp-clean",
				"anchor_adjudicated":    true,
				"consensus_findings":    []any{map[string]any{"anchor_verdict": "unverified"}},
			})}},
		},
		{
			name: "unknown_severity_finding_rejected",
			runs: []runSpec{{id: "r1", preset: "review", status: "done", digest: digestJSON(t, map[string]any{
				"workspace_fingerprint": "fp-clean",
				"anchor_adjudicated":    true,
				"consensus_findings":    []any{map[string]any{"severity": "critical"}},
			})}},
		},
		{
			// Only P2, info, and anchor-refuted findings are non-blocking.
			name: "p2_info_and_refuted_findings_accepted",
			runs: []runSpec{{id: "r1", preset: "review", status: "done", digest: digestJSON(t, map[string]any{
				"workspace_fingerprint": "fp-clean",
				"anchor_adjudicated":    true,
				"consensus_findings": []any{
					map[string]any{"severity": "P2", "anchor_verdict": "confirmed"},
					map[string]any{"severity": "info", "anchor_verdict": "confirmed"},
					map[string]any{"severity": "P0", "anchor_verdict": "refuted"},
					map[string]any{"severity": "", "anchor_verdict": "refuted"},
				},
			})}},
			wantRunID: "r1", wantFP: "fp-clean",
		},
		{
			name: "empty_fingerprint_rejected",
			runs: []runSpec{{id: "r1", preset: "review", status: "done", digest: digestJSON(t, map[string]any{
				"workspace_fingerprint": "",
				"anchor_adjudicated":    true,
			})}},
		},
		{
			name: "newer_failed_run_blocks_older_done_run",
			runs: []runSpec{
				{id: "r-new", preset: "review", status: "failed", digest: cleanDigest(t)},
				{id: "r-old", preset: "review", status: "done", digest: cleanDigest(t)},
			},
		},
		{
			name: "older_done_run_after_newer_clean_run_and_nonreview_runs_ignored",
			runs: []runSpec{
				{id: "r-explore", kind: "explore", preset: "explore", status: "running", digest: nil},
				{id: "r-new", preset: "review", status: "done", digest: digestJSON(t, map[string]any{
					"workspace_fingerprint": "fp-new",
					"anchor_adjudicated":    true,
				})},
				{id: "r-old", preset: "review", status: "done", digest: cleanDigest(t)},
			},
			wantRunID: "r-new", wantFP: "fp-new",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := newStubSwarmRuntime(1)
			origin := sid
			for _, r := range tc.runs {
				kind := r.kind
				if kind == "" {
					kind = "review"
					switch r.preset {
					case "explore", "plan":
						kind = r.preset
					}
				}
				stub.seedRun(mcp.SwarmRunInfo{
					ID:              r.id,
					OriginSessionID: &origin,
					Kind:            kind,
					Preset:          r.preset,
					Status:          r.status,
					Digest:          r.digest,
				})
			}
			srv := &Server{swarm: stub}
			gotRunID, gotFP := srv.completedReviewSwarmReuse(ctx, sid)
			if gotRunID != tc.wantRunID || gotFP != tc.wantFP {
				t.Fatalf("completedReviewSwarmReuse = (%q, %q), want (%q, %q)", gotRunID, gotFP, tc.wantRunID, tc.wantFP)
			}
		})
	}
}

// countingSwarmReviewer counts Gate Stage B2 review-swarm launches.
type countingSwarmReviewer struct {
	calls atomic.Int64
}

func (c *countingSwarmReviewer) RunReviewSwarm(_ context.Context, _ gate.SwarmReviewRequest) (gate.SwarmReviewResult, error) {
	c.calls.Add(1)
	return gate.SwarmReviewResult{RunID: "fresh-swarm-run", Status: "completed", Summary: "fresh lens swarm"}, nil
}

// TestHandleSessionReviewPopulatesDeltaSnapshotAndDedupsStageB2 proves the HTTP review
// route captures a base-"" worktree delta snapshot and reuses a clean completed review
// swarm whose fingerprint matches it, so no second review swarm is launched.
func TestHandleSessionReviewPopulatesDeltaSnapshotAndDedupsStageB2(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stub := newStubSwarmRuntime(1)
	swarmRev := &countingSwarmReviewer{}
	rev := &scriptedSessionReviewer{}
	rev.setFunc(func(gate.ReviewerRequest) (gate.ReviewerResponse, error) {
		return gate.ReviewerResponse{Verdict: "pass"}, nil
	})
	env := newTestEnv(t, envConfig{reviewer: rev, swarmRuntime: stub, swarmReviewer: swarmRev})

	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": "pf", "title": "review dedup session",
	})
	if st != http.StatusCreated {
		t.Fatalf("create session status=%d body=%s", st, string(raw))
	}
	var sess sessionView
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	worktree := env.repoPF
	if _, err := env.store.Writer().ExecContext(ctx, `UPDATE sessions SET worktree_path = ?, turn_count = 1 WHERE id = ?;`, worktree, sess.ID); err != nil {
		t.Fatalf("set worktree_path: %v", err)
	}
	snap, serr := ship.CaptureWorktreeDeltaSnapshot(ctx, worktree, "")
	if serr != nil || snap == nil || snap.WorkspaceFingerprint == "" {
		t.Fatalf("capture worktree delta snapshot: snap=%+v err=%v", snap, serr)
	}
	digestJSON, derr := json.Marshal(map[string]any{
		"workspace_fingerprint": snap.WorkspaceFingerprint,
		"workspace_drifted":     false,
		"failed_count":          0,
		"anchor_adjudicated":    true,
		"consensus_findings":    []any{},
	})
	if derr != nil {
		t.Fatalf("marshal digest: %v", derr)
	}
	origin := sess.ID
	stub.seedRun(mcp.SwarmRunInfo{
		ID:              "completed-run-9",
		OriginSessionID: &origin,
		Kind:            "review",
		Preset:          "review",
		Status:          swarm.StatusDone,
		Digest:          digestJSON,
	})

	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/review", map[string]any{
		"changed_files": []string{"README.md"},
		"changed_lines": 5,
	})
	if st != http.StatusOK {
		t.Fatalf("POST /sessions/{id}/review status=%d body=%s", st, string(raw))
	}
	var resp struct {
		ReviewVerdict gate.ReviewVerdictRecord `json:"review_verdict"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode review response: %v", err)
	}
	if got := swarmRev.calls.Load(); got != 0 {
		t.Fatalf("stage B2 review swarm launches = %d, want 0 on matching fingerprint", got)
	}
	if resp.ReviewVerdict.SwarmRunID != "completed-run-9" {
		t.Fatalf("review verdict SwarmRunID = %q, want reused completed-run-9", resp.ReviewVerdict.SwarmRunID)
	}
}
