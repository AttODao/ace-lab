package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/visual"
)

// SeedFixture populates an isolated fixture database and CAS blob store dynamically from
// config.toml projects, adding a [GN] General session, a pending HandoffCard, a 2-zone
// Flow DAG, and generated PNG Visual Evidence blobs with zero external credentials.
func SeedFixture(ctx context.Context, s *Server) error {
	if err := s.SyncProjects(ctx); err != nil {
		return err
	}
	nowUnix := s.clock.Now().Unix()

	roleID := "implementer"
	engineID := "fixture-engine"
	modelID := "fixture-model"
	profID := "fixture-profile"
	effort := ""
	if b, ok := s.findRoleBinding(roleID); ok {
		engineID = b.Engine
		modelID = b.Model
		profID = b.BehaviorProfile
		effort = s.resolveDefaultEffort(engineID, modelID, &b)
	} else {
		effort = s.resolveDefaultEffort(engineID, modelID, nil)
	}

	// 1. Seed [GN] General projectless session.
	gnID := "fix-general-01"
	gnDir := s.scratchDirForSession(gnID)
	if err := os.MkdirAll(gnDir, 0o700); err != nil {
		return fmt.Errorf("fixture: mkdir general scratch: %w", err)
	}
	if _, err := s.store.Writer().ExecContext(ctx, `
		INSERT OR REPLACE INTO sessions(
			id, primary_project_id, linked_project_ids, title, source, task_kind, mode, unattended_mode,
			worktree_path, role_id, engine_id, model_id, effort, behavior_profile_id,
			attention_state, turn_count, context_usage_pct, last_event_seq, updated_at
		) VALUES (?, NULL, '[]', 'Scratch architecture notes', 'fixture', 'general', 'act', 0, ?, ?, ?, ?, ?, ?, 'idle', 1, 18, 0, ?);`,
		gnID, gnDir, roleID, engineID, modelID, effort, profID, nowUnix,
	); err != nil {
		return fmt.Errorf("fixture: insert general session: %w", err)
	}
	if _, err := s.recordAndPublishEvent(ctx, db.EventRecord{
		SessionID:   gnID,
		TurnSeq:     1,
		Layer:       1,
		Kind:        "assistant_message",
		SummaryText: "General projectless scratch session ready for promotion.",
		CreatedAt:   nowUnix,
	}); err != nil {
		return fmt.Errorf("fixture: insert general event: %w", err)
	}

	// 2. Seed handoff + visual evidence sessions bound to the first configured project (if any).
	var firstProjID *string
	if len(s.cfg.Projects) > 0 {
		pid := s.cfg.Projects[0].ID
		firstProjID = &pid
	}

	handoffSID := "fix-handoff-01"
	wtPath := filepath.Join(s.cfg.DataDir, "scratch", handoffSID)
	if firstProjID != nil {
		wtPath = s.cfg.Projects[0].RootPath
	} else if err := os.MkdirAll(wtPath, 0o700); err != nil {
		return fmt.Errorf("fixture: mkdir handoff scratch: %w", err)
	}
	if _, err := s.store.Writer().ExecContext(ctx, `
		INSERT OR REPLACE INTO sessions(
			id, primary_project_id, linked_project_ids, title, source, task_kind, mode, unattended_mode,
			worktree_path, role_id, engine_id, model_id, effort, behavior_profile_id,
			attention_state, attention_summary, turn_count, context_usage_pct, last_event_seq, updated_at
		) VALUES (?, ?, '[]', 'Verify service health before merge', 'fixture', 'ops', 'act', 0, ?, ?, ?, ?, ?, ?, 'handoff', 'Waiting for operator confirmation', 1, 34, 0, ?);`,
		handoffSID, firstProjID, wtPath, roleID, engineID, modelID, effort, profID, nowUnix-30,
	); err != nil {
		return fmt.Errorf("fixture: insert handoff session: %w", err)
	}
	cardID := "fix-card-01"
	card := mcp.HandoffCardPayload{
		CardID: cardID,
		Title:  "Confirm read-only health check",
		Reason: "Operator approval is requested before advancing the release checkpoint.",
		Commands: []mcp.HandoffCommand{
			{Cmd: "stat .", HostHint: "local", Copyable: true, RiskBadge: "standard"},
		},
		VerifyProbe: &mcp.VerifyProbe{
			Cmd:        "stat .",
			Backend:    "local",
			LockClass:  "light",
			TimeoutSec: 5,
		},
		QuickReplies: []mcp.QuickReply{
			{ID: "confirm", Label: "Confirm & Verify", ReplyText: "Confirmed; proceed with read-only probe.", Intent: "confirm", ActionMode: "send", RunVerifyProbe: true},
			{ID: "defer", Label: "Defer", ReplyText: "Deferring verification until later.", Intent: "defer", ActionMode: "send", RunVerifyProbe: false},
		},
	}
	cardJSON, err := json.Marshal(card)
	if err != nil {
		return err
	}
	if _, err := s.store.Writer().ExecContext(ctx, `
		INSERT OR REPLACE INTO handoff_cards(id, session_id, status, card_json, created_at)
		VALUES (?, ?, 'pending', ?, ?);`,
		cardID, handoffSID, string(cardJSON), nowUnix-30,
	); err != nil {
		return fmt.Errorf("fixture: insert handoff card: %w", err)
	}
	cardStr := string(cardJSON)
	if _, err := s.recordAndPublishEvent(ctx, db.EventRecord{
		SessionID:   handoffSID,
		TurnSeq:     1,
		Layer:       1,
		Kind:        "handoff_card",
		SummaryText: card.Title,
		PayloadJSON: &cardStr,
		CreatedAt:   nowUnix - 30,
	}); err != nil {
		return fmt.Errorf("fixture: insert handoff event: %w", err)
	}

	// 3. Seed Visual Evidence PNG blobs + EvidenceManifestV2.
	if s.blobs != nil {
		visSID := "fix-visual-01"
		visWT := s.scratchDirForSession(visSID)
		if firstProjID != nil {
			visWT = s.cfg.Projects[0].RootPath
		} else if err := os.MkdirAll(visWT, 0o700); err != nil {
			return fmt.Errorf("fixture: mkdir visual scratch: %w", err)
		}
		if _, err := s.store.Writer().ExecContext(ctx, `
			INSERT OR REPLACE INTO sessions(
				id, primary_project_id, linked_project_ids, title, source, task_kind, mode, unattended_mode,
				worktree_path, role_id, engine_id, model_id, effort, behavior_profile_id,
				attention_state, turn_count, context_usage_pct, last_event_seq, updated_at
			) VALUES (?, ?, '[]', 'Compact composer visual verification', 'fixture', 'feature', 'act', 0, ?, ?, ?, ?, ?, ?, 'idle', 1, 22, 0, ?);`,
			visSID, firstProjID, visWT, roleID, engineID, modelID, effort, profID, nowUnix-60,
		); err != nil {
			return fmt.Errorf("fixture: insert visual session: %w", err)
		}
		beforePNG, err := generateFixturePNG(160, 100, color.NRGBA{R: 35, G: 42, B: 46, A: 255}, color.NRGBA{R: 127, G: 187, B: 179, A: 255}, 12)
		if err != nil {
			return err
		}
		afterPNG, err := generateFixturePNG(160, 100, color.NRGBA{R: 35, G: 42, B: 46, A: 255}, color.NRGBA{R: 184, G: 214, B: 141, A: 255}, 24)
		if err != nil {
			return err
		}
		beforeRec, err := s.blobs.PutBytes(ctx, beforePNG, "image/png")
		if err != nil {
			return err
		}
		afterRec, err := s.blobs.PutBytes(ctx, afterPNG, "image/png")
		if err != nil {
			return err
		}
		if err := s.store.RecordAttachment(ctx, beforeRec, nowUnix-60); err != nil {
			return err
		}
		if err := s.store.RecordAttachment(ctx, afterRec, nowUnix-60); err != nil {
			return err
		}

		ev := visual.NewEvaluator(s.blobs, s.store, s.clock)
		res, err := ev.RunChecks(ctx, "0000000", "1111111", "fixture checks passed", []visual.CheckInput{
			{
				Spec: configVisualFixtureSpec(),
				ChangedFiles: []string{
					"web/app.css",
				},
				Captures: []visual.CaptureInput{
					{
						Viewport:    "1280x800",
						BeforeBytes: beforePNG,
						BeforeMIME:  "image/png",
						AfterBytes:  afterPNG,
						AfterMIME:   "image/png",
					},
				},
				ReviewerVision: false,
			},
		})
		if err != nil {
			return fmt.Errorf("fixture: visual eval: %w", err)
		}
		manifestPtr := res.ManifestSHA256
		if err := s.store.UpsertCheckpoint(ctx, db.CheckpointRecord{
			SessionID:            visSID,
			TurnSeq:              1,
			UserPromptRaw:        "Verify composer contrast and alignment",
			ChangedFilesText:     "web/app.css",
			VerificationStatus:   "passed",
			VisualManifestSHA256: &manifestPtr,
			EvidenceBlobHashes:   res.EvidenceBlobHashes,
			CreatedAt:            nowUnix - 60,
		}); err != nil {
			return fmt.Errorf("fixture: upsert visual checkpoint: %w", err)
		}
		if _, err := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   visSID,
			TurnSeq:     1,
			Layer:       1,
			Kind:        "visual_evidence",
			SummaryText: "Visual evidence captured (1280x800)",
			CreatedAt:   nowUnix - 60,
		}); err != nil {
			return fmt.Errorf("fixture: insert visual event: %w", err)
		}
	}

	// 4. Seed idle flow worker session and 2-zone Flow DAGs (active + completed).
	workerSID := "fix-flow-worker-01"
	workerWT := s.scratchDirForSession(workerSID)
	if firstProjID != nil {
		workerWT = s.cfg.Projects[0].RootPath
	} else if err := os.MkdirAll(workerWT, 0o700); err != nil {
		return fmt.Errorf("fixture: mkdir flow worker scratch: %w", err)
	}
	if _, err := s.store.Writer().ExecContext(ctx, `
		INSERT OR REPLACE INTO sessions(
			id, primary_project_id, linked_project_ids, active_flow_run_id, flow_node_id, title, source, task_kind, mode, unattended_mode,
			worktree_path, role_id, engine_id, model_id, effort, behavior_profile_id,
			attention_state, turn_count, context_usage_pct, last_event_seq, updated_at
		) VALUES (?, ?, '[]', 'fix-flow-01', 'plan', 'Flow worker: Draft implementation plan', 'flow', 'feature', 'act', 0, ?, ?, ?, ?, ?, ?, 'idle', 1, 12, 0, ?);`,
		workerSID, firstProjID, workerWT, roleID, engineID, modelID, effort, profID, nowUnix-90,
	); err != nil {
		return fmt.Errorf("fixture: insert flow worker session: %w", err)
	}

	if s.flow != nil {
		projStr := ""
		if firstProjID != nil {
			projStr = *firstProjID
		}

		runID := "fix-flow-01"
		var existing int
		if qerr := s.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_runs WHERE id = ?;`, runID).Scan(&existing); qerr != nil {
			return qerr
		}
		if existing == 0 {
			if _, err := s.flow.CreateRun(ctx, flow.RunSpec{
				ID:               runID,
				PrimaryProjectID: firstProjID,
				Title:            "Release Verification Pipeline",
				Nodes: []flow.NodeSpec{
					{ID: "plan", Kind: flow.NodeKindAgent, ProjectID: projStr, Title: "Draft implementation plan", PromptSpec: "plan"},
					{ID: "build", Kind: flow.NodeKindExec, ProjectID: projStr, LockClass: "light", Title: "Compile packages", PromptSpec: "echo build", DependsOn: []string{"plan"}},
					{ID: "lint", Kind: flow.NodeKindExec, ProjectID: projStr, LockClass: "light", Title: "Run static checks", PromptSpec: "echo lint", DependsOn: []string{"build"}},
					{ID: "test", Kind: flow.NodeKindExec, ProjectID: projStr, LockClass: "heavy", Title: "Execute test suite", PromptSpec: "echo test", DependsOn: []string{"build"}},
					{ID: "ship", Kind: flow.NodeKindExec, ProjectID: projStr, LockClass: "light", Title: "Publish checkpoint", PromptSpec: "echo ship", DependsOn: []string{"lint", "test"}},
				},
			}); err != nil {
				return fmt.Errorf("fixture: create flow run: %w", err)
			}
			if _, err := s.store.Writer().ExecContext(ctx, `UPDATE flow_runs SET status = 'running', current_wave = 3 WHERE id = ?;`, runID); err != nil {
				return err
			}
			if _, err := s.store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET status = 'done', completed_order = 1, worker_session_id = ? WHERE run_id = ? AND id = 'plan';`, workerSID, runID); err != nil {
				return err
			}
			if _, err := s.store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET status = 'done', completed_order = 2 WHERE run_id = ? AND id = 'build';`, runID); err != nil {
				return err
			}
			if _, err := s.store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET status = 'running' WHERE run_id = ? AND id = 'lint';`, runID); err != nil {
				return err
			}
			if _, err := s.store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET status = 'failed', resolution_state = 'unresolved', error_summary = '1 visual diff exceeded threshold' WHERE run_id = ? AND id = 'test';`, runID); err != nil {
				return err
			}
		} else {
			if _, err := s.store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET worker_session_id = ? WHERE run_id = ? AND id = 'plan';`, workerSID, runID); err != nil {
				return err
			}
		}

		// Seed an earlier completed flow run (fix-flow-02) across 2 waves with 3 nodes and edges.
		run2ID := "fix-flow-02"
		var existing2 int
		if qerr := s.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_runs WHERE id = ?;`, run2ID).Scan(&existing2); qerr != nil {
			return qerr
		}
		if existing2 == 0 {
			if _, err := s.flow.CreateRun(ctx, flow.RunSpec{
				ID:               run2ID,
				PrimaryProjectID: firstProjID,
				Title:            "Preflight Schema & Lint Gate",
				Nodes: []flow.NodeSpec{
					{ID: "preflight-schema", Kind: flow.NodeKindExec, ProjectID: projStr, LockClass: "light", Title: "Validate SQLite schema", PromptSpec: "echo schema"},
					{ID: "preflight-lint", Kind: flow.NodeKindExec, ProjectID: projStr, LockClass: "light", Title: "Run static linter", PromptSpec: "echo lint"},
					{ID: "preflight-gate", Kind: flow.NodeKindExec, ProjectID: projStr, LockClass: "light", Title: "Verify preflight gate", PromptSpec: "echo gate", DependsOn: []string{"preflight-schema", "preflight-lint"}},
				},
			}); err != nil {
				return fmt.Errorf("fixture: create flow run %s: %w", run2ID, err)
			}
			if _, err := s.store.Writer().ExecContext(ctx,
				`UPDATE flow_runs SET status = 'completed', current_wave = 2, created_at = ?, finished_at = ? WHERE id = ?;`,
				nowUnix-180, nowUnix-120, run2ID,
			); err != nil {
				return err
			}
			if _, err := s.store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET status = 'done', completed_order = 1, updated_at = ? WHERE run_id = ? AND id = 'preflight-schema';`, nowUnix-160, run2ID); err != nil {
				return err
			}
			if _, err := s.store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET status = 'done', completed_order = 2, updated_at = ? WHERE run_id = ? AND id = 'preflight-lint';`, nowUnix-150, run2ID); err != nil {
				return err
			}
			if _, err := s.store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET status = 'done', completed_order = 3, updated_at = ? WHERE run_id = ? AND id = 'preflight-gate';`, nowUnix-120, run2ID); err != nil {
				return err
			}
		}

		// Seed realistic flow_node_meta telemetry for fix-flow-01 and fix-flow-02 Inspector views.
		type fixtureNodeTelemetry struct {
			runID         string
			nodeID        string
			startedAt     int64
			finishedAt    int64
			exitCode      *int
			outputExcerpt string
			gitBranch     string
		}
		exitZero := 0
		exitOne := 1
		telemetryRows := []fixtureNodeTelemetry{
			{
				runID:         runID,
				nodeID:        "plan",
				startedAt:     nowUnix - 110,
				finishedAt:    nowUnix - 85,
				outputExcerpt: "Drafted 5-step release verification plan covering compile, lint, visual tests, and checkpoint publish.",
				gitBranch:     "ace/flow-fix-flow-01-plan",
			},
			{
				runID:         runID,
				nodeID:        "build",
				startedAt:     nowUnix - 84,
				finishedAt:    nowUnix - 62,
				exitCode:      &exitZero,
				outputExcerpt: "go build ./... completed cleanly in 22s (0 warnings).",
				gitBranch:     "ace/flow-fix-flow-01-plan",
			},
			{
				runID:         runID,
				nodeID:        "lint",
				startedAt:     nowUnix - 60,
				outputExcerpt: "golangci-lint run ./... (analyzing internal/server...)",
				gitBranch:     "ace/flow-fix-flow-01-plan",
			},
			{
				runID:         runID,
				nodeID:        "test",
				startedAt:     nowUnix - 60,
				finishedAt:    nowUnix - 25,
				exitCode:      &exitOne,
				outputExcerpt: "FAIL internal/web/visual: composer-check diff ratio 0.62 > max 0.50\n1 visual diff exceeded threshold",
				gitBranch:     "ace/flow-fix-flow-01-plan",
			},
			{
				runID:         run2ID,
				nodeID:        "preflight-schema",
				startedAt:     nowUnix - 178,
				finishedAt:    nowUnix - 160,
				exitCode:      &exitZero,
				outputExcerpt: "SQLite schema v6 verified (foreign_keys=ON, 0 migration errors).",
				gitBranch:     "main",
			},
			{
				runID:         run2ID,
				nodeID:        "preflight-lint",
				startedAt:     nowUnix - 178,
				finishedAt:    nowUnix - 150,
				exitCode:      &exitZero,
				outputExcerpt: "staticcheck and go vet passed with 0 issues.",
				gitBranch:     "main",
			},
			{
				runID:         run2ID,
				nodeID:        "preflight-gate",
				startedAt:     nowUnix - 148,
				finishedAt:    nowUnix - 120,
				exitCode:      &exitZero,
				outputExcerpt: "All preflight schema and lint checks passed; gate green.",
				gitBranch:     "main",
			},
		}
		for _, tm := range telemetryRows {
			var ec sql.NullInt64
			if tm.exitCode != nil {
				ec = sql.NullInt64{Int64: int64(*tm.exitCode), Valid: true}
			}
			if _, err := s.store.Writer().ExecContext(ctx, `
				INSERT INTO flow_node_meta(run_id, node_id, started_at, finished_at, exit_code, output_excerpt, git_branch)
				VALUES (?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(run_id, node_id) DO UPDATE SET
					started_at = excluded.started_at,
					finished_at = excluded.finished_at,
					exit_code = excluded.exit_code,
					output_excerpt = excluded.output_excerpt,
					git_branch = excluded.git_branch;`,
				tm.runID, tm.nodeID, tm.startedAt, tm.finishedAt, ec, tm.outputExcerpt, tm.gitBranch,
			); err != nil {
				return fmt.Errorf("fixture: seed flow_node_meta %s/%s: %w", tm.runID, tm.nodeID, err)
			}
		}
	}

	return nil
}

func configVisualFixtureSpec() config.VisualCheckSpec {
	return config.VisualCheckSpec{
		Name:              "composer-check",
		CaptureKind:       "playwright",
		TriggerGlobs:      []string{"web/**"},
		PresentationMode:  "before_after",
		BaselinePolicy:    "base_sha_or_last_green",
		MaxPixelDiffRatio: 0.50,
		OnInfraError:      "block_no_strike",
	}
}

func generateFixturePNG(w, h int, bg, fg color.NRGBA, barX int) ([]byte, error) {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if x >= barX && x < barX+40 && y >= 25 && y < 75 {
				img.SetNRGBA(x, y, fg)
			} else {
				img.SetNRGBA(x, y, bg)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, fmt.Errorf("fixture: encode png: %w", err)
	}
	return buf.Bytes(), nil
}
