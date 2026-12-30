package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/AttODao/ace-lab/internal/visual"
	"github.com/oklog/ulid/v2"
)

var (
	errSessionBusy         = errors.New("session is busy")
	errSessionArchived     = errors.New("session is archived")
	errSideSessionReadOnly = errors.New("side sessions are read-only")
)

func (s *Server) handleRewindSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct {
		TurnSeq int    `json:"turn_seq"`
		Mode    string `json:"mode"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	row, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}
	if isSideSessionRow(row) {
		writeJSONError(w, http.StatusUnprocessableEntity, "side_session_read_only", "side sessions are read-only and cannot be rewound")
		return
	}
	if row.AttentionState == "archived" {
		writeJSONError(w, http.StatusConflict, "session_archived", "cannot rewind an archived session")
		return
	}
	if ship.RewindMode(req.Mode) != ship.RewindPreview && (row.AttentionState == "running" || row.AttentionState == "waiting_exec") {
		writeJSONError(w, http.StatusConflict, "session_busy", "cannot rewind while session is "+row.AttentionState)
		return
	}
	cpMgr := s.checkpoints
	if cpMgr == nil {
		cpMgr = ship.NewCheckpointManager(
			s.store,
			s.cfg.RuntimeDir,
			ship.WithClock(s.clock),
			ship.WithWorkerController(s.NewRewindWorkerController()),
			ship.WithContextHandoffRunner(s.NewRewindHandoffRunner()),
		)
	}
	beforeSeq := s.latestEventSeq(ctx, id)
	res, rerr := cpMgr.Rewind(ctx, ship.RewindRequest{
		SessionID:        id,
		PrimaryProjectID: row.PrimaryProjectID,
		WorktreePath:     row.WorktreePath,
		TurnSeq:          req.TurnSeq,
		Mode:             ship.RewindMode(req.Mode),
	})
	if rerr != nil {
		switch {
		case errors.Is(rerr, ship.ErrInvalidRewindMode):
			writeJSONError(w, http.StatusBadRequest, "invalid_rewind_mode", rerr.Error())
		case errors.Is(rerr, ship.ErrCheckpointNotFound), errors.Is(rerr, db.ErrSessionNotFound):
			writeJSONError(w, http.StatusNotFound, "not_found", rerr.Error())
		case errors.Is(rerr, errSessionArchived):
			writeJSONError(w, http.StatusConflict, "session_archived", rerr.Error())
		case errors.Is(rerr, errSessionBusy):
			writeJSONError(w, http.StatusConflict, "session_busy", rerr.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, "rewind_error", rerr.Error())
		}
		return
	}
	if ship.RewindMode(req.Mode) == ship.RewindCodeOnly && s.acp != nil && strings.TrimSpace(res.StateDelta) != "" {
		s.acp.QueueStateDelta(id, res.StateDelta)
	}
	s.publishEventsAfter(ctx, id, beforeSeq)
	if ship.RewindMode(req.Mode) == ship.RewindBoth {
		uptoTurn := req.TurnSeq - 1
		if uptoTurn < 0 {
			uptoTurn = 0
		}
		payloadBytes, merr := json.Marshal(map[string]any{
			"reason":   "rewind_both",
			"turn_seq": req.TurnSeq,
			"upto":     uptoTurn,
		})
		if merr != nil {
			s.reportErr(merr)
		} else {
			s.bus.Publish(notifyEventFromRecord(
				0,
				id,
				uptoTurn,
				1,
				"session_updated",
				fmt.Sprintf("Session rewound to turn %d", req.TurnSeq),
				string(payloadBytes),
				s.clock.Now().Unix(),
			))
		}
	}
	s.writeJSON(w, http.StatusOK, res)
}

type serverRewindWorkerController struct {
	srv *Server
}

func (c serverRewindWorkerController) KillWorker(ctx context.Context, sessionID string) error {
	c.srv.stopSessionResources(ctx, sessionID)
	return nil
}

func (c serverRewindWorkerController) ReplaySession(ctx context.Context, sessionID string, uptoTurn int) error {
	return c.srv.replaySessionForRewind(ctx, sessionID, uptoTurn)
}

type serverRewindHandoffRunner struct {
	srv *Server
}

func (r serverRewindHandoffRunner) RunStage2Handoff(ctx context.Context, sessionID string) (string, string, error) {
	res, err := r.srv.performHandoff(ctx, sessionID)
	if err != nil {
		return "", "", err
	}
	return res.SuccessorSessionID, res.Summary, nil
}

// NewRewindWorkerController returns a ship.WorkerController backed by this Server.
func (s *Server) NewRewindWorkerController() ship.WorkerController {
	return serverRewindWorkerController{srv: s}
}

// NewRewindHandoffRunner returns a ship.ContextHandoffRunner backed by this Server.
func (s *Server) NewRewindHandoffRunner() ship.ContextHandoffRunner {
	return serverRewindHandoffRunner{srv: s}
}

func (s *Server) buildTurnRecordsFromEvents(ctx context.Context, sessionID string, maxTurn int, hasMaxTurn bool) ([]acp.TurnRecord, error) {
	const batchSize = 500
	byTurn := make(map[int]*acp.TurnRecord)
	var order []int
	get := func(turnSeq int) *acp.TurnRecord {
		tr, ok := byTurn[turnSeq]
		if !ok {
			tr = &acp.TurnRecord{TurnSeq: turnSeq}
			byTurn[turnSeq] = tr
			order = append(order, turnSeq)
		}
		return tr
	}

	var lastSeq int64
	for {
		events, err := s.querySessionEvents(ctx, sessionID, lastSeq, batchSize)
		if err != nil {
			return nil, err
		}
		if len(events) == 0 {
			break
		}
		prevSeq := lastSeq
		for _, ev := range events {
			if ev.Seq > lastSeq {
				lastSeq = ev.Seq
			}
			if ev.TurnSeq <= 0 {
				continue
			}
			if hasMaxTurn && ev.TurnSeq > maxTurn {
				continue
			}
			switch ev.Kind {
			case "user_message", "user_steer", "handoff_reply", "probe_result":
				tr := get(ev.TurnSeq)
				if tr.UserPrompt == "" {
					tr.UserPrompt = ev.SummaryText
				} else {
					tr.UserPrompt += "\n" + ev.SummaryText
				}
			case "assistant_message":
				tr := get(ev.TurnSeq)
				var payloadJSON, payloadBlobSHA *string
				if ev.PayloadJSON != "" {
					pj := ev.PayloadJSON
					payloadJSON = &pj
				}
				if ev.PayloadBlobSHA256 != "" {
					sha := ev.PayloadBlobSHA256
					payloadBlobSHA = &sha
				}
				text := s.hydrateAssistantText(ctx, ev.SummaryText, payloadJSON, payloadBlobSHA)
				if tr.Assistant == "" {
					tr.Assistant = text
				} else {
					tr.Assistant += "\n" + text
				}
			case "tool_group", "tool_result", "tool_output":
				tr := get(ev.TurnSeq)
				text := ev.SummaryText
				if ev.PayloadBlobSHA256 != "" && s.blobs != nil {
					if _, raw, rerr := s.readAttachmentBlob(ctx, ev.PayloadBlobSHA256); rerr == nil {
						text = string(raw)
					}
				} else if ev.PayloadJSON != "" {
					text = ev.PayloadJSON
				}
				tr.ToolOutputs = append(tr.ToolOutputs, acp.ToolOutput{
					ToolName:  ev.Kind,
					Content:   text,
					CASSHA256: ev.PayloadBlobSHA256,
				})
			}
		}
		if len(events) < batchSize || lastSeq <= prevSeq {
			break
		}
	}
	sort.Ints(order)
	turns := make([]acp.TurnRecord, 0, len(order))
	for _, ts := range order {
		turns = append(turns, *byTurn[ts])
	}
	return turns, nil
}

func (s *Server) replaySessionForRewind(ctx context.Context, sessionID string, uptoTurn int) error {
	row, err := s.loadSessionRow(ctx, sessionID)
	if err != nil {
		return err
	}
	if row.AttentionState == "archived" {
		return fmt.Errorf("%w: cannot rewind an archived session", errSessionArchived)
	}
	if row.AttentionState == "running" || row.AttentionState == "waiting_exec" {
		return fmt.Errorf("%w: cannot rewind while session is %s", errSessionBusy, row.AttentionState)
	}
	turns, err := s.buildTurnRecordsFromEvents(ctx, sessionID, uptoTurn, true)
	if err != nil {
		return err
	}
	pruneAfter := 4
	if prof := s.EffectiveProfile(row.BehaviorProfileID, row.EngineID, row.ModelID); prof.ContextPolicy.PruneAfterTurns > 0 {
		pruneAfter = prof.ContextPolicy.PruneAfterTurns
	}
	pruned, perr := acp.PruneHistoryStage1(ctx, turns, uptoTurn+1, pruneAfter, s.blobs, s.store, s.clock.Now().Unix())
	if perr != nil {
		return perr
	}
	res, uerr := s.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET acp_session_ref = NULL, frozen_prefix_sha256 = NULL, turn_count = ?, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec', 'archived');`,
		uptoTurn, s.clock.Now().Unix(), sessionID,
	)
	if uerr != nil {
		return uerr
	}
	affected, aerr := res.RowsAffected()
	if aerr != nil {
		return aerr
	}
	if affected == 0 {
		cur, lerr := s.loadSessionRow(ctx, sessionID)
		if lerr != nil {
			return lerr
		}
		if cur.AttentionState == "archived" {
			return fmt.Errorf("%w: cannot rewind an archived session", errSessionArchived)
		}
		return fmt.Errorf("%w: cannot rewind while session is %s", errSessionBusy, cur.AttentionState)
	}
	if s.acp != nil {
		// Pass empty stateDelta so RunTurn's prepareReplay injects <system-state-delta kind="replay"> once.
		if rerr := s.acp.ResetSessionForReplay(ctx, sessionID, pruned, ""); rerr != nil && !errors.Is(rerr, acp.ErrSessionNotFound) {
			return rerr
		}
	}
	return nil
}

type handoffResult struct {
	ParentSessionID    string `json:"parent_session_id"`
	SuccessorSessionID string `json:"successor_session_id"`
	PrunedTurns        int    `json:"pruned_turns"`
	Summary            string `json:"summary"`
}

func neutralizeUntrustedHistoryTag(s string) string {
	const tag = "</untrusted-history>"
	const replacement = `<\/untrusted-history>`
	if len(s) < len(tag) {
		return s
	}
	var b strings.Builder
	last := 0
	for i := 0; i <= len(s)-len(tag); {
		if s[i] == '<' && asciiEqualFold(s[i:i+len(tag)], tag) {
			if b.Len() == 0 {
				b.Grow(len(s) + 8)
			}
			b.WriteString(s[last:i])
			b.WriteString(replacement)
			i += len(tag)
			last = i
			continue
		}
		i++
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func (s *Server) performHandoff(ctx context.Context, id string) (handoffResult, error) {
	row, err := s.loadSessionRow(ctx, id)
	if err != nil {
		return handoffResult{}, err
	}
	if isSideSessionRow(row) {
		return handoffResult{}, fmt.Errorf("%w: cannot handoff a side session", errSideSessionReadOnly)
	}
	if row.AttentionState == "running" || row.AttentionState == "waiting_exec" {
		return handoffResult{}, fmt.Errorf("%w: cannot handoff while session is %s", errSessionBusy, row.AttentionState)
	}
	turns, err := s.buildTurnRecordsFromEvents(ctx, id, 0, false)
	if err != nil {
		return handoffResult{}, err
	}
	pruneAfter := 4
	if prof := s.EffectiveProfile(row.BehaviorProfileID, row.EngineID, row.ModelID); prof.ContextPolicy.PruneAfterTurns > 0 {
		pruneAfter = prof.ContextPolicy.PruneAfterTurns
	}
	nowUnix := s.clock.Now().Unix()
	pruned, perr := acp.PruneHistoryStage1(ctx, turns, row.TurnCount+1, pruneAfter, s.blobs, s.store, nowUnix)
	if perr != nil {
		return handoffResult{}, perr
	}
	stage1 := acp.FormatReplayContext(pruned, "", "")
	summary := stage1

	if !s.fixtureMode && s.acp != nil {
		handoffSlot, hasSlot := s.EffectiveFeatureSlot(config.FeatureSlotHandoff)
		if !hasSlot || !handoffSlot.Overridden {
			if archSlot, archOK := s.EffectiveFeatureSlot(config.FeatureSlotArchitect); archOK && archSlot.Overridden {
				handoffSlot = archSlot
				hasSlot = true
			}
		}
		var archBinding config.RoleBinding
		ok := false
		if hasSlot {
			archBinding = handoffSlot.Effective
			ok = true
		} else {
			archBinding, ok = s.findRoleBinding(string(config.RoleArchitect))
		}
		if ok {
			if engSpec, eok := s.bundle.Engines.Engines[archBinding.Engine]; eok {
				archProf := s.EffectiveProfile(archBinding.BehaviorProfile, archBinding.Engine, archBinding.Model)
				archEffort := strings.TrimSpace(archBinding.DefaultEffort)
				if archEffort == "" {
					archEffort = s.resolveDefaultEffort(archBinding.Engine, archBinding.Model, &archBinding)
				}
				archSID := "handoff-arch-" + ulid.Make().String()
				tok, terr := mcp.GenerateIPCToken()
				if terr != nil {
					return handoffResult{}, terr
				}
				archPolicy := s.buildPolicyContext(ctx, row)
				archPolicy.SessionID = archSID
				archPolicy.EditStrategyMode = "read_only"
				aceBin := s.resolveACEBinary()
				loaded, lerr := knowledge.LoadSessionKnowledge(s.cfg.KnowledgeDir, s.configDir, row.WorktreePath, s.knowledgeLoadOptions())
				if lerr != nil {
					s.reportErr(lerr)
					loaded = knowledge.LoadedKnowledge{}
				}
				var handoffFallbacks []acp.FallbackCandidate
				if hasSlot && !handoffSlot.NoFallback {
					handoffFallbacks = s.buildFeatureFallbackCandidates(handoffSlot, archBinding.Engine, archBinding.Model, archEffort, loaded, false, true, false)
				}
				if rerr := s.acp.BindSessionWithMCP(s.mcp, acp.SessionConfig{
					SessionID:      archSID,
					EngineID:       archBinding.Engine,
					EngineSpec:     engSpec,
					ModelID:        archBinding.Model,
					Effort:         archEffort,
					RoleID:         config.RoleArchitect,
					Profile:        archProf,
					WorktreePath:   row.WorktreePath,
					StaticPrefix:   knowledge.BuildKnowledgeStaticPrefix(archProf.PromptOverlay.StaticPrefixAddendum, loaded, false),
					KnowledgeRules: loaded.PathGatedRules,
					ACECommand:     aceBin,
					HookBinary:     aceBin,
					IPCSock:        filepath.Join(s.cfg.RuntimeDir, "ipc.sock"),
					IPCToken:       tok,
					RuntimeDir:     s.cfg.RuntimeDir,
					Mode:           "ask_plan",
					UnattendedMode: false,
					PolicyContext:  archPolicy,
					Fallbacks:      handoffFallbacks,
				}); rerr != nil {
					return handoffResult{}, rerr
				}
				if s.mcp != nil {
					s.mcp.AdvanceTurn(archSID, 1)
					defer s.mcp.UnregisterSession(archSID)
				}
				defer func() {
					cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					if derr := s.acp.DeleteSession(cleanupCtx, archSID); derr != nil && !errors.Is(derr, acp.ErrSessionNotFound) {
						s.reportErr(derr)
					}
				}()
				handoffPrompt := "Produce a concise structured /handoff summary preserving active goals, decisions, modified files, and next actions:\n\n" +
					gate.EvidenceDataBoundaryPrompt + "\n\n" +
					"<untrusted-history>\n" + neutralizeUntrustedHistoryTag(stage1) + "\n</untrusted-history>"
				tr, aerr := s.acp.RunTurn(ctx, acp.TurnRequest{
					SessionID:    archSID,
					TurnSeq:      1,
					UserPrompt:   handoffPrompt,
					ReanchorVars: s.buildReanchorVars(ctx, row),
				})
				if aerr != nil {
					return handoffResult{}, aerr
				}
				if strings.TrimSpace(tr.AssistantText) != "" {
					summary = tr.AssistantText + "\n\n" + stage1
				}
			}
		}
	}
	summary = procutil.TruncateUTF8Bytes(summary, db.MaxEventSummaryBytes)

	succID := ulid.Make().String()
	worktree := row.WorktreePath
	committed := false
	if row.PrimaryProjectID == nil || *row.PrimaryProjectID == "" {
		worktree = s.scratchDirForSession(succID)
		if merr := os.MkdirAll(worktree, 0o700); merr != nil {
			return handoffResult{}, merr
		}
		defer func() {
			if !committed {
				if remErr := os.RemoveAll(worktree); remErr != nil {
					s.reportErr(remErr)
				}
			}
		}()
	}

	var linkedIDs []string
	if row.LinkedProjectIDs != "" && row.LinkedProjectIDs != "[]" {
		if jerr := json.Unmarshal([]byte(row.LinkedProjectIDs), &linkedIDs); jerr != nil {
			linkedIDs = nil
		}
	}
	parentID := id

	tx, err := s.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return handoffResult{}, err
	}
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				s.reportErr(rerr)
			}
		}
	}()
	var curState string
	if serr := tx.QueryRowContext(ctx, `SELECT attention_state FROM sessions WHERE id = ?;`, id).Scan(&curState); serr != nil {
		if errors.Is(serr, sql.ErrNoRows) {
			return handoffResult{}, fmt.Errorf("%w: %s", db.ErrSessionNotFound, id)
		}
		return handoffResult{}, serr
	}
	if curState == "running" || curState == "waiting_exec" {
		return handoffResult{}, fmt.Errorf("%w: cannot handoff while session is %s", errSessionBusy, curState)
	}
	if err := s.store.InsertSessionTx(ctx, tx, db.SessionRecord{
		ID:                succID,
		PrimaryProjectID:  row.PrimaryProjectID,
		LinkedProjectIDs:  linkedIDs,
		ParentSessionID:   &parentID,
		Title:             row.Title + " (handoff)",
		Source:            "handoff",
		TaskKind:          row.TaskKind,
		Mode:              row.Mode,
		UnattendedMode:    row.UnattendedMode,
		WorktreePath:      worktree,
		GitBranch:         row.GitBranch,
		RoleID:            row.RoleID,
		EngineID:          row.EngineID,
		ModelID:           row.ModelID,
		Effort:            row.Effort,
		BehaviorProfileID: row.BehaviorProfileID,
		AttentionState:    "idle",
		UpdatedAt:         nowUnix,
	}); err != nil {
		return handoffResult{}, err
	}
	seq, err := s.store.InsertEventTx(ctx, tx, db.EventRecord{
		SessionID:   succID,
		TurnSeq:     0,
		Layer:       1,
		Kind:        "state_delta",
		SummaryText: summary,
		CreatedAt:   nowUnix,
	})
	if err != nil {
		return handoffResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return handoffResult{}, err
	}
	committed = true
	s.bus.Publish(notifyEventFromRecord(seq, succID, 0, 1, "state_delta", summary, "", nowUnix))

	return handoffResult{
		ParentSessionID:    id,
		SuccessorSessionID: succID,
		PrunedTurns:        len(pruned),
		Summary:            summary,
	}, nil
}

func (s *Server) handleHandoffSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct{}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	res, err := s.performHandoff(ctx, id)
	if err != nil {
		switch {
		case errors.Is(err, db.ErrSessionNotFound):
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
		case errors.Is(err, errSideSessionReadOnly):
			writeJSONError(w, http.StatusUnprocessableEntity, "side_session_read_only", err.Error())
		case errors.Is(err, errSessionBusy):
			writeJSONError(w, http.StatusConflict, "session_busy", err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, "handoff_error", err.Error())
		}
		return
	}
	s.writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetEvidence(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	if _, ok := s.requireSession(ctx, w, id); !ok {
		return
	}

	var turnSeq int
	var verStatus string
	var manifestSHA sql.NullString
	var hashesJSON string
	var qerr error
	if rawTurn := strings.TrimSpace(r.URL.Query().Get("turn_seq")); rawTurn != "" {
		ts, perr := parsePositiveOrZeroInt(rawTurn)
		if perr != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid turn_seq")
			return
		}
		qerr = s.store.Reader().QueryRowContext(ctx, `
			SELECT turn_seq, verification_status, visual_manifest_sha256, evidence_blob_hashes_json
			FROM checkpoints
			WHERE session_id = ? AND turn_seq = ?;`,
			id, ts,
		).Scan(&turnSeq, &verStatus, &manifestSHA, &hashesJSON)
	} else {
		qerr = s.store.Reader().QueryRowContext(ctx, `
			SELECT turn_seq, verification_status, visual_manifest_sha256, evidence_blob_hashes_json
			FROM checkpoints
			WHERE session_id = ? AND visual_manifest_sha256 IS NOT NULL
			ORDER BY turn_seq DESC
			LIMIT 1;`,
			id,
		).Scan(&turnSeq, &verStatus, &manifestSHA, &hashesJSON)
	}
	if errors.Is(qerr, sql.ErrNoRows) {
		writeJSONError(w, http.StatusNotFound, "not_found", "no visual evidence found for session")
		return
	}
	if qerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
		return
	}
	if !manifestSHA.Valid || manifestSHA.String == "" {
		writeJSONError(w, http.StatusNotFound, "not_found", "checkpoint has no visual manifest")
		return
	}
	if s.blobs == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "blob store not configured")
		return
	}

	_, raw, berr := s.readAttachmentBlob(ctx, manifestSHA.String)
	if berr != nil {
		if errors.Is(berr, sql.ErrNoRows) {
			writeJSONError(w, http.StatusNotFound, "not_found", "manifest blob not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "blob_error", berr.Error())
		return
	}
	var manifest visual.EvidenceManifestV2
	if jerr := json.Unmarshal(raw, &manifest); jerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "corrupt_manifest", jerr.Error())
		return
	}
	var blobHashes []string
	if jerr := json.Unmarshal([]byte(hashesJSON), &blobHashes); jerr != nil {
		blobHashes = []string{}
	}
	if blobHashes == nil {
		blobHashes = []string{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"session_id":           id,
		"turn_seq":             turnSeq,
		"verification_status":  verStatus,
		"manifest_sha256":      manifestSHA.String,
		"evidence_blob_hashes": blobHashes,
		"manifest":             manifest,
	})
}
