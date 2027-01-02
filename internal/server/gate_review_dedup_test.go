package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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
		id           string
		kind         string
		preset       string
		status       string
		worktreePath string
		digest       json.RawMessage
	}
	cases := []struct {
		name      string
		queryWT   string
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
					WorktreePath:    r.worktreePath,
					Kind:            kind,
					Preset:          r.preset,
					Status:          r.status,
					Digest:          r.digest,
				})
			}
			srv := &Server{swarm: stub}
			gotRunID, gotFP := srv.completedReviewSwarmReuse(ctx, sid, tc.queryWT)
			if gotRunID != tc.wantRunID || gotFP != tc.wantFP {
				t.Fatalf("completedReviewSwarmReuse = (%q, %q), want (%q, %q)", gotRunID, gotFP, tc.wantRunID, tc.wantFP)
			}
		})
	}
}

// legacyEmptySummarySwarmRuntime simulates a legacy SwarmRuntime whose ListRuns leaves
// WorktreePath empty while GetRun returns the true info.WorktreePath (or a mismatched one).
type legacyEmptySummarySwarmRuntime struct {
	*stubSwarmRuntime
	overrideSummaryWT map[string]string
}

func (l *legacyEmptySummarySwarmRuntime) ListRuns(ctx context.Context, activeOnly bool, originSessionID string, limit int) ([]mcp.SwarmRunSummary, error) {
	runs, err := l.stubSwarmRuntime.ListRuns(ctx, activeOnly, originSessionID, limit)
	if err != nil {
		return nil, err
	}
	for i := range runs {
		if l.overrideSummaryWT != nil {
			if wt, ok := l.overrideSummaryWT[runs[i].ID]; ok {
				runs[i].WorktreePath = wt
				continue
			}
		}
		runs[i].WorktreePath = ""
	}
	return runs, nil
}

func TestCompletedReviewSwarmReuseWorktreeScoping(t *testing.T) {
	ctx := context.Background()
	const sid = "s-wt-dedup"

	tmp := t.TempDir()
	wtA := filepath.Join(tmp, "wt-a")
	wtB := filepath.Join(tmp, "wt-b")
	if err := os.MkdirAll(wtA, 0o700); err != nil {
		t.Fatalf("mkdir wtA: %v", err)
	}
	if err := os.MkdirAll(wtB, 0o700); err != nil {
		t.Fatalf("mkdir wtB: %v", err)
	}
	wtASymlink := filepath.Join(tmp, "wt-a-link")
	if err := os.Symlink(wtA, wtASymlink); err != nil {
		t.Fatalf("symlink wtA: %v", err)
	}

	makeDigest := func(fp string, findings []any) json.RawMessage {
		raw, err := json.Marshal(map[string]any{
			"workspace_fingerprint": fp,
			"workspace_drifted":     false,
			"failed_count":          0,
			"anchor_adjudicated":    true,
			"consensus_findings":    findings,
		})
		if err != nil {
			t.Fatalf("marshal digest: %v", err)
		}
		return raw
	}
	cleanA := makeDigest("fp-same", []any{})
	findingB := makeDigest("fp-b", []any{map[string]any{"severity": "P1", "anchor_verdict": "confirmed"}})

	t.Run("wtA_clean_survives_newer_wtB_failed_running_and_finding_reviews", func(t *testing.T) {
		stub := newStubSwarmRuntime(1)
		orig := sid
		stub.seedRun(mcp.SwarmRunInfo{ID: "wtB-fail", OriginSessionID: &orig, WorktreePath: wtB, Kind: "review", Preset: "review", Status: swarm.StatusFailed, Digest: cleanA})
		stub.seedRun(mcp.SwarmRunInfo{ID: "wtB-run", OriginSessionID: &orig, WorktreePath: wtB, Kind: "review", Preset: "review", Status: swarm.StatusRunning, Digest: cleanA})
		stub.seedRun(mcp.SwarmRunInfo{ID: "wtB-p1", OriginSessionID: &orig, WorktreePath: wtB, Kind: "review", Preset: "final_review", Status: swarm.StatusDone, Digest: findingB})
		stub.seedRun(mcp.SwarmRunInfo{ID: "wtA-clean", OriginSessionID: &orig, WorktreePath: wtA, Kind: "review", Preset: "review", Status: swarm.StatusDone, Digest: cleanA})

		srv := &Server{swarm: stub}
		gotID, gotFP := srv.completedReviewSwarmReuse(ctx, sid, wtASymlink+string(os.PathSeparator))
		if gotID != "wtA-clean" || gotFP != "fp-same" {
			t.Fatalf("wtA reuse = (%q, %q), want (%q, %q)", gotID, gotFP, "wtA-clean", "fp-same")
		}
	})

	t.Run("identical_fingerprint_on_wtB_never_reused_for_wtA", func(t *testing.T) {
		stub := newStubSwarmRuntime(1)
		orig := sid
		stub.seedRun(mcp.SwarmRunInfo{ID: "wtB-clean", OriginSessionID: &orig, WorktreePath: wtB, Kind: "review", Preset: "review", Status: swarm.StatusDone, Digest: cleanA})

		srv := &Server{swarm: stub}
		gotID, gotFP := srv.completedReviewSwarmReuse(ctx, sid, wtA)
		if gotID != "" || gotFP != "" {
			t.Fatalf("wtB run reused for wtA = (%q, %q), want (\"\", \"\")", gotID, gotFP)
		}
	})

	t.Run("newer_nondone_on_wtA_fails_closed_no_fallback_to_older_done_wtA", func(t *testing.T) {
		for _, badStatus := range []string{swarm.StatusFailed, swarm.StatusRunning, swarm.StatusPartialDone, swarm.StatusCanceled} {
			t.Run(badStatus, func(t *testing.T) {
				stub := newStubSwarmRuntime(1)
				orig := sid
				stub.seedRun(mcp.SwarmRunInfo{ID: "wtA-new-" + badStatus, OriginSessionID: &orig, WorktreePath: wtA, Kind: "review", Preset: "review", Status: badStatus, Digest: cleanA})
				stub.seedRun(mcp.SwarmRunInfo{ID: "wtA-old-done", OriginSessionID: &orig, WorktreePath: wtA, Kind: "review", Preset: "review", Status: swarm.StatusDone, Digest: cleanA})

				srv := &Server{swarm: stub}
				gotID, gotFP := srv.completedReviewSwarmReuse(ctx, sid, wtA)
				if gotID != "" || gotFP != "" {
					t.Fatalf("status=%s fell back to (%q, %q), want (\"\", \"\")", badStatus, gotID, gotFP)
				}
			})
		}
	})

	t.Run("over_20_runs_on_other_worktrees_and_kinds_do_not_evict_wtA", func(t *testing.T) {
		stub := newStubSwarmRuntime(1)
		orig := sid
		for i := 0; i < 25; i++ {
			kind, preset := "review", "review"
			if i%2 == 0 {
				kind, preset = "explore", "explore"
			}
			stub.seedRun(mcp.SwarmRunInfo{
				ID:              fmt.Sprintf("other-%02d", i),
				OriginSessionID: &orig,
				WorktreePath:    wtB,
				Kind:            kind,
				Preset:          preset,
				Status:          swarm.StatusDone,
				Digest:          cleanA,
			})
		}
		stub.seedRun(mcp.SwarmRunInfo{ID: "wtA-deep-clean", OriginSessionID: &orig, WorktreePath: wtA, Kind: "review", Preset: "review", Status: swarm.StatusDone, Digest: cleanA})

		srv := &Server{swarm: stub}
		gotID, gotFP := srv.completedReviewSwarmReuse(ctx, sid, wtA)
		if gotID != "wtA-deep-clean" || gotFP != "fp-same" {
			t.Fatalf("wtA reuse past 25 runs = (%q, %q), want (%q, %q)", gotID, gotFP, "wtA-deep-clean", "fp-same")
		}
		if len(stub.listCalls) != 1 || stub.listCalls[0].limit != 200 {
			t.Fatalf("ListRuns calls = %+v, want single call with limit=200", stub.listCalls)
		}
	})

	t.Run("legacy_empty_summary_worktree_falls_back_to_GetRun_and_fails_closed", func(t *testing.T) {
		base := newStubSwarmRuntime(1)
		orig := sid
		base.seedRun(mcp.SwarmRunInfo{ID: "wtB-fail", OriginSessionID: &orig, WorktreePath: wtB, Kind: "review", Preset: "review", Status: swarm.StatusFailed, Digest: cleanA})
		base.seedRun(mcp.SwarmRunInfo{ID: "wtA-clean", OriginSessionID: &orig, WorktreePath: wtA, Kind: "review", Preset: "review", Status: swarm.StatusDone, Digest: cleanA})
		srv := &Server{swarm: &legacyEmptySummarySwarmRuntime{stubSwarmRuntime: base}}

		gotID, gotFP := srv.completedReviewSwarmReuse(ctx, sid, wtA)
		if gotID != "wtA-clean" || gotFP != "fp-same" {
			t.Fatalf("legacy GetRun fallback = (%q, %q), want (%q, %q)", gotID, gotFP, "wtA-clean", "fp-same")
		}

		// Defense-in-depth: mismatched GetRun info.WorktreePath rejects even if summary claimed wtA.
		baseMismatch := newStubSwarmRuntime(1)
		baseMismatch.seedRun(mcp.SwarmRunInfo{ID: "mismatch-1", OriginSessionID: &orig, WorktreePath: wtB, Kind: "review", Preset: "review", Status: swarm.StatusDone, Digest: cleanA})
		srvMismatch := &Server{swarm: &legacyEmptySummarySwarmRuntime{
			stubSwarmRuntime:  baseMismatch,
			overrideSummaryWT: map[string]string{"mismatch-1": wtA},
		}}
		if gotID, gotFP := srvMismatch.completedReviewSwarmReuse(ctx, sid, wtA); gotID != "" || gotFP != "" {
			t.Fatalf("mismatched GetRun WorktreePath reused (%q, %q), want (\"\", \"\")", gotID, gotFP)
		}
	})

	t.Run("empty_worktree_on_summary_and_GetRun_fails_closed", func(t *testing.T) {
		orig := sid
		// Both summary and GetRun report empty WorktreePath: must NOT match explicit wtA.
		stubEmpty := newStubSwarmRuntime(1)
		stubEmpty.seedRun(mcp.SwarmRunInfo{
			ID:              "unattributed-done",
			OriginSessionID: &orig,
			WorktreePath:    "",
			Kind:            "review",
			Preset:          "review",
			Status:          swarm.StatusDone,
			Digest:          cleanA,
		})
		srvEmpty := &Server{swarm: stubEmpty}
		if gotID, gotFP := srvEmpty.completedReviewSwarmReuse(ctx, sid, wtA); gotID != "" || gotFP != "" {
			t.Fatalf("empty WorktreePath reused for explicit wtA = (%q, %q), want (\"\", \"\")", gotID, gotFP)
		}

		// Defense-in-depth: even if summary claims wtA, empty GetRun info.WorktreePath fails closed.
		baseEmptyInfo := newStubSwarmRuntime(1)
		baseEmptyInfo.seedRun(mcp.SwarmRunInfo{
			ID:              "summary-claims-wtA-info-empty",
			OriginSessionID: &orig,
			WorktreePath:    "",
			Kind:            "review",
			Preset:          "review",
			Status:          swarm.StatusDone,
			Digest:          cleanA,
		})
		srvEmptyInfo := &Server{swarm: &legacyEmptySummarySwarmRuntime{
			stubSwarmRuntime:  baseEmptyInfo,
			overrideSummaryWT: map[string]string{"summary-claims-wtA-info-empty": wtA},
		}}
		if gotID, gotFP := srvEmptyInfo.completedReviewSwarmReuse(ctx, sid, wtA); gotID != "" || gotFP != "" {
			t.Fatalf("empty GetRun WorktreePath reused despite summary claim = (%q, %q), want (\"\", \"\")", gotID, gotFP)
		}

		// Newer unattributed run is skipped as non-matching rather than masking a clean wtA run.
		stubSkip := newStubSwarmRuntime(1)
		stubSkip.seedRun(mcp.SwarmRunInfo{ID: "unattributed-new", OriginSessionID: &orig, WorktreePath: "", Kind: "review", Preset: "review", Status: swarm.StatusDone, Digest: cleanA})
		stubSkip.seedRun(mcp.SwarmRunInfo{ID: "wtA-attributed-clean", OriginSessionID: &orig, WorktreePath: wtA, Kind: "review", Preset: "review", Status: swarm.StatusDone, Digest: cleanA})
		srvSkip := &Server{swarm: stubSkip}
		if gotID, gotFP := srvSkip.completedReviewSwarmReuse(ctx, sid, wtA); gotID != "wtA-attributed-clean" || gotFP != "fp-same" {
			t.Fatalf("unattributed run skipped = (%q, %q), want (%q, %q)", gotID, gotFP, "wtA-attributed-clean", "fp-same")
		}
	})

	t.Run("git_worktree_subdirectory_normalizes_to_worktree_root", func(t *testing.T) {
		orig := sid
		gitWT := filepath.Join(tmp, "git-wt")
		gitSub := filepath.Join(gitWT, "pkg", "sub")
		otherGitWT := filepath.Join(tmp, "git-wt-other")
		if err := os.MkdirAll(filepath.Join(gitWT, ".git"), 0o700); err != nil {
			t.Fatalf("mkdir gitWT/.git: %v", err)
		}
		if err := os.MkdirAll(gitSub, 0o700); err != nil {
			t.Fatalf("mkdir gitSub: %v", err)
		}
		if err := os.MkdirAll(otherGitWT, 0o700); err != nil {
			t.Fatalf("mkdir otherGitWT: %v", err)
		}
		if err := os.WriteFile(filepath.Join(otherGitWT, ".git"), []byte("gitdir: /dev/null\n"), 0o600); err != nil {
			t.Fatalf("write otherGitWT/.git: %v", err)
		}

		stub := newStubSwarmRuntime(1)
		stub.seedRun(mcp.SwarmRunInfo{ID: "other-git-fail", OriginSessionID: &orig, WorktreePath: otherGitWT, Kind: "review", Preset: "review", Status: swarm.StatusFailed, Digest: cleanA})
		stub.seedRun(mcp.SwarmRunInfo{ID: "git-sub-clean", OriginSessionID: &orig, WorktreePath: gitSub, Kind: "review", Preset: "review", Status: swarm.StatusDone, Digest: cleanA})
		srv := &Server{swarm: stub}

		if gotID, gotFP := srv.completedReviewSwarmReuse(ctx, sid, gitWT); gotID != "git-sub-clean" || gotFP != "fp-same" {
			t.Fatalf("root query against subdir run = (%q, %q), want (%q, %q)", gotID, gotFP, "git-sub-clean", "fp-same")
		}
		if gotID, gotFP := srv.completedReviewSwarmReuse(ctx, sid, gitSub); gotID != "git-sub-clean" || gotFP != "fp-same" {
			t.Fatalf("subdir query against subdir run = (%q, %q), want (%q, %q)", gotID, gotFP, "git-sub-clean", "fp-same")
		}
		if gotID, gotFP := srv.completedReviewSwarmReuse(ctx, sid, otherGitWT); gotID != "" || gotFP != "" {
			t.Fatalf("other git worktree query = (%q, %q), want (\"\", \"\")", gotID, gotFP)
		}
	})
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
	// Seed a newer failed review run on another worktree (repoDF) plus the clean review
	// run on worktree (repoPF): repoDF's failure must not block repoPF reuse.
	stub.seedRun(mcp.SwarmRunInfo{
		ID:              "other-wt-failed-run",
		OriginSessionID: &origin,
		WorktreePath:    env.repoDF,
		Kind:            "review",
		Preset:          "review",
		Status:          swarm.StatusFailed,
		Digest:          digestJSON,
	})
	stub.seedRun(mcp.SwarmRunInfo{
		ID:              "completed-run-9",
		OriginSessionID: &origin,
		WorktreePath:    worktree,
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

	// Switching the session worktree to repoDF where the newest review run failed must NOT
	// reuse repoPF's completed-run-9 even if the fingerprint is identical.
	if _, err := env.store.Writer().ExecContext(ctx, `UPDATE sessions SET worktree_path = ? WHERE id = ?;`, env.repoDF, sess.ID); err != nil {
		t.Fatalf("update worktree_path to repoDF: %v", err)
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/review", map[string]any{
		"changed_files": []string{"README.md"},
		"changed_lines": 5,
	})
	if st != http.StatusOK {
		t.Fatalf("POST /sessions/{id}/review on repoDF status=%d body=%s", st, string(raw))
	}
	if got := swarmRev.calls.Load(); got != 1 {
		t.Fatalf("stage B2 review swarm launches on repoDF = %d, want 1 (never reuse repoPF run)", got)
	}
}
