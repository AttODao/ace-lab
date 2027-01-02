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
	"sync/atomic"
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

	// postCommitBeforeReplayResetHook is an unexported test-only synchronization hook
	// invoked after DB commit and before ResetSessionForReplay while holding
	// LockSessionMutation so concurrency tests can fire StopSession deterministically
	// without time.Sleep.
	postCommitBeforeReplayResetHook atomic.Pointer[func(sessionID string)]
)

func (s *Server) handleRewindSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TurnSeq int    `json:"turn_seq"`
		Mode    string `json:"mode"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	res, aerr := s.rewindSessionService(r.Context(), r.PathValue("id"), req.TurnSeq, ship.RewindMode(req.Mode))
	if aerr != nil {
		writeJSONError(w, aerr.Status, aerr.Code, aerr.Msg)
		return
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
	return s.buildTurnRecordsFromEventsRange(ctx, sessionID, 0, maxTurn, hasMaxTurn)
}

// buildTurnRecordsFromEventsRange builds replay TurnRecords for events with
// afterTurn < turn_seq (and turn_seq <= maxTurn when hasMaxTurn) so callers can
// load history strictly after a compaction boundary.
func (s *Server) buildTurnRecordsFromEventsRange(ctx context.Context, sessionID string, afterTurn, maxTurn int, hasMaxTurn bool) ([]acp.TurnRecord, error) {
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
			if ev.TurnSeq <= 0 || ev.TurnSeq <= afterTurn {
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
	releaseMut, lockErr := s.coordinator().LockSessionMutationContext(ctx, sessionID)
	if lockErr != nil {
		return lockErr
	}
	defer releaseMut()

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
	// Never re-expand already-compacted turns: start the replay window at the newest
	// compaction boundary at or below the rewind target.
	afterTurn := 0
	lastCompactedTurn, _, hasCompaction, cErr := s.loadLatestCompactionCheckpoint(ctx, sessionID, uptoTurn, true)
	if cErr != nil {
		return cErr
	}
	if hasCompaction && lastCompactedTurn > 0 {
		afterTurn = lastCompactedTurn
	}
	turns, err := s.buildTurnRecordsFromEventsRange(ctx, sessionID, afterTurn, uptoTurn, true)
	if err != nil {
		return err
	}
	pruneAfter := acp.DefaultPruneAfterTurns
	if prof := s.EffectiveProfile(row.BehaviorProfileID, row.EngineID, row.ModelID); prof.ContextPolicy.PruneAfterTurns > 0 {
		pruneAfter = prof.ContextPolicy.PruneAfterTurns
	}
	pruned, perr := acp.PruneHistoryStage1(ctx, turns, uptoTurn+1, pruneAfter, s.blobs, s.store, s.clock.Now().Unix())
	if perr != nil {
		return perr
	}
	s.coordinator().BumpTurnGen(sessionID)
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
	if s.mcp != nil {
		// Rewind re-seats the MCP session at the new turn_count: every per-turn plan/review/flow
		// credit is dropped and LastTurnSeq moves back, so re-advancing to a turn number used
		// before the rewind is neither treated as a duplicate advance nor allowed to spend a
		// pre-rewind plan credit.
		s.mcp.ResetSessionAfterRewind(sessionID, uptoTurn)
	}
	if hook := postCommitBeforeReplayResetHook.Load(); hook != nil && *hook != nil {
		(*hook)(sessionID)
	}
	if s.acp != nil {
		// Pass empty stateDelta so RunTurn's prepareReplay injects <system-state-delta kind="replay"> once.
		// The DB rewind is already committed and LockSessionMutation serializes next-turn
		// dispatch, compactSession, and RewindSession: only Level-2 StopSession can bump
		// TurnGen concurrently, and StopSession does not clear WorkerManager replay state.
		// Run ResetSessionForReplay unconditionally on a detached bounded context so SQLite
		// and WorkerManager never drift out of sync, while StopSession stays on Level 2 fast path.
		resetCtx, resetCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer resetCancel()
		if rerr := s.acp.ResetSessionForReplay(resetCtx, sessionID, pruned, ""); rerr != nil && !errors.Is(rerr, acp.ErrSessionNotFound) {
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

// maxCompactionSummaryBytes caps an in-place compaction checkpoint summary. It matches
// db.MaxEventSummaryBytes so compaction summaries never spill to CAS blobs.
const maxCompactionSummaryBytes = 16 * 1024

// contextCompactionPayload is the structured payload_json persisted on kind='state_delta'
// events recording an in-place context compaction checkpoint (schema v12, no migration).
type contextCompactionPayload struct {
	Kind                 string `json:"kind"` // "context_compaction"
	CompactedThroughTurn int    `json:"compacted_through_turn"`
	BeforeContextPct     int    `json:"before_context_pct"`
	AfterContextPct      int    `json:"after_context_pct"`
	Trigger              string `json:"trigger"` // "auto_threshold" | "auto_stage1" | "manual"
	PrunedTurns          int    `json:"pruned_turns"`
	SummarizerUsed       bool   `json:"summarizer_used"`
}

// handoffSummaryPayload is the structured payload_json persisted on the Turn 0
// kind='state_delta' event of a successor session created via POST /handoff.
type handoffSummaryPayload struct {
	Kind            string `json:"kind"` // "handoff_summary"
	ParentSessionID string `json:"parent_session_id"`
	PrunedTurns     int    `json:"pruned_turns"`
}

// compactResult is the JSON response body of POST /api/v1/sessions/{id}/compact.
type compactResult struct {
	SessionID            string `json:"session_id"`
	CompactedThroughTurn int    `json:"compacted_through_turn"`
	BeforeContextPct     int    `json:"before_context_pct"`
	AfterContextPct      int    `json:"after_context_pct"`
	PrunedTurns          int    `json:"pruned_turns"`
	SummarizerUsed       bool   `json:"summarizer_used"`
	AlreadyCompacted     bool   `json:"already_compacted"`
	Summary              string `json:"summary"`
	Trigger              string `json:"trigger"`
}

// compactionCheckpointQuerier is satisfied by both *sql.DB (reader pool) and *sql.Tx so the
// compaction checkpoint lookup is shared by read-only and transactional callers.
type compactionCheckpointQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// loadLatestCompactionCheckpointTx returns the newest in-place compaction checkpoint for
// sessionID at or below maxTurn (inclusive) or strictly below maxTurn (!inclusive). Rows are
// scanned in turn_seq DESC, seq DESC order until one whose payload_json strictly decodes as
// kind="context_compaction"; the coarse LIKE prefilter also matches unrelated state_delta
// payloads that merely mention the marker inside free text.
func loadLatestCompactionCheckpointTx(ctx context.Context, q compactionCheckpointQuerier, sessionID string, maxTurn int, inclusive bool) (int, string, bool, error) {
	if q == nil || strings.TrimSpace(sessionID) == "" {
		return 0, "", false, nil
	}
	turnCond := "turn_seq < ?"
	if inclusive {
		turnCond = "turn_seq <= ?"
	}
	query := `
		SELECT turn_seq, summary_text, payload_json
		FROM events
		WHERE session_id = ? AND kind = 'state_delta' AND payload_json LIKE '%"context_compaction"%' AND ` + turnCond + `
		ORDER BY turn_seq DESC, seq DESC;`
	rows, err := q.QueryContext(ctx, query, sessionID, maxTurn)
	if err != nil {
		return 0, "", false, err
	}
	foundTurn, foundSummary, found := 0, "", false
	for rows.Next() {
		var turnSeq int
		var summaryText string
		var payloadJSON sql.NullString
		if serr := rows.Scan(&turnSeq, &summaryText, &payloadJSON); serr != nil {
			return 0, "", false, errors.Join(serr, rows.Close())
		}
		if !payloadJSON.Valid || strings.TrimSpace(payloadJSON.String) == "" {
			continue
		}
		var payload contextCompactionPayload
		if jerr := json.Unmarshal([]byte(payloadJSON.String), &payload); jerr != nil {
			// Not a checkpoint payload (only the marker string matched): keep scanning.
			continue
		}
		if payload.Kind != "context_compaction" {
			continue
		}
		foundTurn, foundSummary, found = turnSeq, summaryText, true
		break
	}
	if rerr := rows.Err(); rerr != nil {
		return 0, "", false, errors.Join(rerr, rows.Close())
	}
	if cerr := rows.Close(); cerr != nil {
		return 0, "", false, cerr
	}
	if !found {
		return 0, "", false, nil
	}
	return foundTurn, foundSummary, true, nil
}

// loadLatestCompactionCheckpoint returns the newest in-place compaction checkpoint for
// sessionID at or below maxTurn (inclusive) or strictly below maxTurn (!inclusive).
func (s *Server) loadLatestCompactionCheckpoint(ctx context.Context, sessionID string, maxTurn int, inclusive bool) (int, string, bool, error) {
	if s.store == nil {
		return 0, "", false, nil
	}
	return loadLatestCompactionCheckpointTx(ctx, s.store.Reader(), sessionID, maxTurn, inclusive)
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
	turns, err := s.buildTurnRecordsFromEventsRange(ctx, id, 0, 0, false)
	if err != nil {
		return handoffResult{}, err
	}
	lastCompactedTurn, priorCompactionSummary, hasCompaction, cErr := s.loadLatestCompactionCheckpoint(ctx, id, row.TurnCount, true)
	if cErr != nil {
		return handoffResult{}, cErr
	}
	if hasCompaction && lastCompactedTurn > 0 {
		// Never re-expand already-compacted history: only load turns strictly after the boundary.
		turns, err = s.buildTurnRecordsFromEventsRange(ctx, id, lastCompactedTurn, 0, false)
		if err != nil {
			return handoffResult{}, err
		}
	}
	pruneAfter := acp.DefaultPruneAfterTurns
	if prof := s.EffectiveProfile(row.BehaviorProfileID, row.EngineID, row.ModelID); prof.ContextPolicy.PruneAfterTurns > 0 {
		pruneAfter = prof.ContextPolicy.PruneAfterTurns
	}
	nowUnix := s.clock.Now().Unix()
	pruned, perr := acp.PruneHistoryStage1(ctx, turns, row.TurnCount+1, pruneAfter, s.blobs, s.store, nowUnix)
	if perr != nil {
		return handoffResult{}, perr
	}
	stage1 := acp.FormatReplayContext(pruned, "", "")
	if hasCompaction && lastCompactedTurn > 0 && strings.TrimSpace(priorCompactionSummary) != "" {
		stage1 = fmt.Sprintf("[Prior Compaction Summary (through Turn %d)]:\n%s\n\n%s", lastCompactedTurn, priorCompactionSummary, stage1)
	}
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
	handoffRawPayload, hErr := json.Marshal(handoffSummaryPayload{
		Kind:            "handoff_summary",
		ParentSessionID: id,
		PrunedTurns:     len(pruned),
	})
	if hErr != nil {
		return handoffResult{}, hErr
	}
	payloadJSON := string(handoffRawPayload)
	seq, err := s.store.InsertEventTx(ctx, tx, db.EventRecord{
		SessionID:   succID,
		TurnSeq:     0,
		Layer:       1,
		Kind:        "state_delta",
		SummaryText: summary,
		PayloadJSON: &payloadJSON,
		CreatedAt:   nowUnix,
	})
	if err != nil {
		return handoffResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return handoffResult{}, err
	}
	committed = true
	s.bus.Publish(notifyEventFromRecord(seq, succID, 0, 1, "state_delta", summary, payloadJSON, nowUnix))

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

// compactSessionInPlace performs Layer 7 manual in-place context compaction and publishes the
// resulting state_delta event on the EventBus before returning.
func (s *Server) compactSessionInPlace(ctx context.Context, row sessionRow, throughTurn, beforePct int, trigger string) (compactResult, error) {
	res, publishEvent, err := s.compactSessionInPlaceDeferred(ctx, row, throughTurn, beforePct, trigger)
	if publishEvent != nil {
		publishEvent()
	}
	return res, err
}

// compactSessionInPlaceDeferred performs Layer 7 automatic/manual in-place context compaction:
// Stage 1 pruning of (lastCompactedTurn, throughTurn] plus Stage 2 LLM summarization,
// persisted as a kind='state_delta' checkpoint event with structured payload_json.
//
// It returns an optional publishEvent callback instead of publishing directly so async turn
// dispatch can order the context_compaction notification strictly after its assistant_message
// event on the EventBus (monotonic seq). A nil callback means nothing was committed.
func (s *Server) compactSessionInPlaceDeferred(ctx context.Context, row sessionRow, throughTurn, beforePct int, trigger string) (compactResult, func(), error) {
	return s.compactSessionInPlaceDeferredWithStage2Timeout(ctx, row, throughTurn, beforePct, trigger, 0)
}

func (s *Server) compactSessionInPlaceDeferredWithStage2Timeout(ctx context.Context, row sessionRow, throughTurn, beforePct int, trigger string, stage2Timeout time.Duration) (compactResult, func(), error) {
	return s.compactSessionInPlaceWithOptions(ctx, row, throughTurn, beforePct, trigger, stage2Timeout, false)
}

func (s *Server) compactSessionInPlaceWithOptions(ctx context.Context, row sessionRow, throughTurn, beforePct int, trigger string, stage2Timeout time.Duration, publishUnderMutationLock bool) (compactResult, func(), error) {
	if isSideSessionRow(row) {
		return compactResult{}, nil, fmt.Errorf("%w: cannot compact a side session", errSideSessionReadOnly)
	}
	if row.AttentionState == "archived" {
		return compactResult{}, nil, fmt.Errorf("%w: cannot compact an archived session", errSessionArchived)
	}
	noopResult := func(compactedThrough int) compactResult {
		return compactResult{
			SessionID:            row.ID,
			CompactedThroughTurn: compactedThrough,
			BeforeContextPct:     beforePct,
			AfterContextPct:      beforePct,
			Trigger:              trigger,
			AlreadyCompacted:     true,
		}
	}
	lastCompactedTurn, priorSummary, found, cErr := s.loadLatestCompactionCheckpoint(ctx, row.ID, throughTurn, true)
	if cErr != nil {
		return compactResult{}, nil, cErr
	}
	if throughTurn <= 0 || (found && throughTurn <= lastCompactedTurn) {
		// Idempotent no-op: a checkpoint at or beyond throughTurn already covers this range.
		return noopResult(lastCompactedTurn), nil, nil
	}
	turns, tErr := s.buildTurnRecordsFromEventsRange(ctx, row.ID, lastCompactedTurn, throughTurn, true)
	if tErr != nil {
		return compactResult{}, nil, tErr
	}
	if len(turns) == 0 {
		// No persisted turns in (lastCompactedTurn, throughTurn]: never write an empty
		// checkpoint, report the idempotent no-op instead.
		return noopResult(lastCompactedTurn), nil, nil
	}
	prof := s.EffectiveProfile(row.BehaviorProfileID, row.EngineID, row.ModelID)
	pruneAfter := acp.DefaultPruneAfterTurns
	if prof.ContextPolicy.PruneAfterTurns > 0 {
		pruneAfter = prof.ContextPolicy.PruneAfterTurns
	}
	nowUnix := s.clock.Now().Unix()
	pruned, pErr := acp.PruneHistoryStage1(ctx, turns, throughTurn+1, pruneAfter, s.blobs, s.store, nowUnix)
	if pErr != nil {
		return compactResult{}, nil, pErr
	}
	rawToolBytes, stage1ToolBytes, prunedOutputs := 0, 0, 0
	for i := range turns {
		for j := range turns[i].ToolOutputs {
			rawToolBytes += len(turns[i].ToolOutputs[j].Content)
		}
		for j := range pruned[i].ToolOutputs {
			stage1ToolBytes += len(pruned[i].ToolOutputs[j].Content)
			if j < len(turns[i].ToolOutputs) && pruned[i].ToolOutputs[j].Content != turns[i].ToolOutputs[j].Content {
				prunedOutputs++
			}
		}
	}
	bytesSaved := rawToolBytes - stage1ToolBytes
	stage1Pct := beforePct
	if window := prof.ContextPolicy.ContextWindowTokens; window > 0 && bytesSaved > 0 {
		savedTokens := int64((bytesSaved + 3) / 4)
		savedPct := int(savedTokens * 100 / int64(window))
		stage1Pct = beforePct - savedPct
		if stage1Pct < 0 {
			stage1Pct = 0
		}
	}
	// Stage 1 Pre-Compaction Gate: when Stage 1 pruning alone already dropped the
	// session at least CompactionHysteresisMarginPct below the handoff threshold, skip
	// the Stage 2 LLM summarizer and commit the lightweight Stage 1 checkpoint with zero
	// LLM tokens. The manual trigger always runs Stage 2 LLM summarization when available.
	//
	// The gate may only fire when the full Stage 1 transcript fits in the checkpoint
	// summary budget: otherwise the lightweight checkpoint would silently truncate the
	// newest active turns at the tail, so the run falls through to Stage 2 LLM
	// summarization to summarize the whole window coherently. When
	// throughTurn - lastCompactedTurn <= pruneAfter every turn in the window is
	// intentionally recent and kept verbatim (Stage 2 summarizes if the window is full).
	stage1Input := acp.FormatReplayContext(pruned, "", "")
	if found && strings.TrimSpace(priorSummary) != "" {
		stage1Input = fmt.Sprintf("[Prior Compaction Summary (through Turn %d)]:\n%s\n\n%s", lastCompactedTurn, priorSummary, stage1Input)
	}
	effectiveTrigger := trigger
	stage1Gate := false
	if trigger == "auto_threshold" && prunedOutputs > 0 && len(stage1Input) <= maxCompactionSummaryBytes {
		if threshold := prof.ContextPolicy.HandoffThresholdPct; threshold > 0 && stage1Pct <= threshold-acp.CompactionHysteresisMarginPct {
			stage1Gate = true
		}
	}
	summary := procutil.TruncateUTF8Bytes(stage1Input, maxCompactionSummaryBytes)
	summarizerUsed := false
	if !stage1Gate && !s.fixtureMode && s.acp != nil {
		stage2Ctx := ctx
		var stage2Cancel context.CancelFunc
		if stage2Timeout > 0 {
			stage2Ctx, stage2Cancel = context.WithTimeout(ctx, stage2Timeout)
		}
		llmSummary, ok := s.summarizeCompactionContext(stage2Ctx, row, stage1Input)
		if stage2Cancel != nil {
			stage2Cancel()
		}
		if err := ctx.Err(); err != nil {
			return compactResult{}, nil, err
		}
		if ok {
			// Keep ONLY the concise LLM summary; never re-append the raw Stage 1 transcript.
			summary = procutil.TruncateUTF8Bytes(llmSummary, maxCompactionSummaryBytes)
			summarizerUsed = true
		}
	}
	postPct := 0
	if stage1Gate {
		effectiveTrigger = "auto_stage1"
		postPct = stage1Pct
	} else if window := prof.ContextPolicy.ContextWindowTokens; window > 0 {
		maxPostPct := prof.ContextPolicy.HandoffThresholdPct - 1
		if maxPostPct < 0 {
			maxPostPct = 0
		}
		postPct = int(((int64(len(summary)) + 3) / 4) * 100 / int64(window))
		if postPct > maxPostPct {
			postPct = maxPostPct
		}
		if postPct < 0 {
			postPct = 0
		}
	}
	payload := contextCompactionPayload{
		Kind:                 "context_compaction",
		CompactedThroughTurn: throughTurn,
		BeforeContextPct:     beforePct,
		AfterContextPct:      postPct,
		Trigger:              effectiveTrigger,
		PrunedTurns:          len(pruned),
		SummarizerUsed:       summarizerUsed,
	}
	rawPayload, mErr := json.Marshal(payload)
	if mErr != nil {
		return compactResult{}, nil, mErr
	}
	payloadJSON := string(rawPayload)

	releaseMut, lockErr := s.coordinator().LockSessionMutationContext(ctx, row.ID)
	if lockErr != nil {
		return compactResult{}, nil, lockErr
	}
	defer releaseMut()

	tx, bErr := s.store.Writer().BeginTx(ctx, nil)
	if bErr != nil {
		return compactResult{}, nil, bErr
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				s.reportErr(rerr)
			}
		}
	}()
	var curState string
	var curTurnCount int
	if serr := tx.QueryRowContext(ctx, `SELECT attention_state, turn_count FROM sessions WHERE id = ?;`, row.ID).Scan(&curState, &curTurnCount); serr != nil {
		if errors.Is(serr, sql.ErrNoRows) {
			return compactResult{}, nil, fmt.Errorf("%w: %s", db.ErrSessionNotFound, row.ID)
		}
		return compactResult{}, nil, serr
	}
	if curState == "archived" {
		return compactResult{}, nil, fmt.Errorf("%w: cannot compact an archived session", errSessionArchived)
	}
	if curTurnCount != throughTurn {
		// A newer user turn advanced turn_count while the summary was being generated: the
		// checkpoint would cover a stale range, so roll back without writing anything.
		return compactResult{}, nil, fmt.Errorf("%w: turn_count advanced to %d while compacting through %d", errSessionBusy, curTurnCount, throughTurn)
	}
	if trigger == "manual" && (curState == "running" || curState == "waiting_exec") {
		return compactResult{}, nil, fmt.Errorf("%w: cannot compact while session is %s", errSessionBusy, curState)
	}
	txLastCompacted, _, txFound, txErr := loadLatestCompactionCheckpointTx(ctx, tx, row.ID, throughTurn, true)
	if txErr != nil {
		return compactResult{}, nil, txErr
	}
	if txFound && throughTurn <= txLastCompacted {
		// A concurrent /compact committed the same range first: return the idempotent no-op
		// instead of inserting a duplicate checkpoint event.
		return noopResult(txLastCompacted), nil, nil
	}
	commitUnix := s.clock.Now().Unix()
	seq, iErr := s.store.InsertEventTx(ctx, tx, db.EventRecord{
		SessionID:   row.ID,
		TurnSeq:     throughTurn,
		Layer:       1,
		Kind:        "state_delta",
		SummaryText: summary,
		PayloadJSON: &payloadJSON,
		CreatedAt:   commitUnix,
	})
	if iErr != nil {
		return compactResult{}, nil, iErr
	}
	if _, uErr := tx.ExecContext(ctx,
		`UPDATE sessions SET acp_session_ref = NULL, frozen_prefix_sha256 = NULL, context_usage_pct = ?, updated_at = ? WHERE id = ?;`,
		postPct, commitUnix, row.ID,
	); uErr != nil {
		return compactResult{}, nil, uErr
	}
	s.coordinator().BumpTurnGen(row.ID)
	if cmErr := tx.Commit(); cmErr != nil {
		return compactResult{}, nil, cmErr
	}
	committed = true
	publishEvent := func() {
		s.bus.Publish(notifyEventFromRecord(seq, row.ID, throughTurn, 1, "state_delta", summary, payloadJSON, commitUnix))
	}
	if publishUnderMutationLock {
		publishEvent()
		s.publishSessionUpdated(row.ID, "compacted", commitUnix)
		publishEvent = nil
	}
	if hook := postCommitBeforeReplayResetHook.Load(); hook != nil && *hook != nil {
		(*hook)(row.ID)
	}
	if s.acp != nil {
		// The checkpoint is already committed and LockSessionMutation serializes next-turn
		// dispatch, compactSession, and RewindSession: only Level-2 StopSession can bump
		// TurnGen concurrently, and StopSession does not clear WorkerManager replay state.
		// Run ResetSessionForReplay unconditionally on a detached bounded context so a
		// concurrent StopSession or disconnect right after commit can never leave stale
		// in-memory acpSessionID/history behind, while StopSession stays on Level 2 fast path.
		resetCtx, resetCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer resetCancel()
		if rerr := s.acp.ResetSessionForReplay(resetCtx, row.ID, nil, ""); rerr != nil && !errors.Is(rerr, acp.ErrSessionNotFound) {
			// The checkpoint is already committed: a failed worker reset is reported but
			// must never turn a successful compaction into a failed HTTP request.
			s.reportErr(rerr)
		}
	}
	return compactResult{
		SessionID:            row.ID,
		CompactedThroughTurn: throughTurn,
		BeforeContextPct:     beforePct,
		AfterContextPct:      postPct,
		PrunedTurns:          len(pruned),
		SummarizerUsed:       summarizerUsed,
		AlreadyCompacted:     false,
		Summary:              summary,
		Trigger:              effectiveTrigger,
	}, publishEvent, nil
}

// summarizeCompactionContext runs Stage 2 structured LLM summarization over the Stage 1
// pruned history on a short-lived read-only architect session bound with DisableAllTools
// (the configured handoff model and effort are preserved verbatim). Failures are reported and
// returned as ok=false so callers fail open to the truncated Stage 1 transcript.
func (s *Server) summarizeCompactionContext(ctx context.Context, row sessionRow, stage1Input string) (string, bool) {
	slot, hasSlot := s.EffectiveFeatureSlot(config.FeatureSlotHandoff)
	if !hasSlot || !slot.Overridden {
		if archSlot, archOK := s.EffectiveFeatureSlot(config.FeatureSlotArchitect); archOK && archSlot.Overridden {
			slot = archSlot
			hasSlot = true
		}
	}
	var binding config.RoleBinding
	ok := false
	if hasSlot {
		binding = slot.Effective
		ok = true
	} else {
		binding, ok = s.findRoleBinding(string(config.RoleArchitect))
	}
	if !ok {
		return "", false
	}
	engSpec, eok := s.bundle.Engines.Engines[binding.Engine]
	if !eok {
		return "", false
	}
	prof := s.EffectiveProfile(binding.BehaviorProfile, binding.Engine, binding.Model)
	effort := strings.TrimSpace(binding.DefaultEffort)
	if effort == "" {
		effort = s.resolveDefaultEffort(binding.Engine, binding.Model, &binding)
	}
	sid := "handoff-compact-" + ulid.Make().String()
	tok, terr := mcp.GenerateIPCToken()
	if terr != nil {
		s.reportErr(terr)
		return "", false
	}
	policyCtx := s.buildPolicyContext(ctx, row)
	policyCtx.SessionID = sid
	policyCtx.EditStrategyMode = "read_only"
	aceBin := s.resolveACEBinary()
	loaded, lerr := knowledge.LoadSessionKnowledge(s.cfg.KnowledgeDir, s.configDir, row.WorktreePath, s.knowledgeLoadOptions())
	if lerr != nil {
		s.reportErr(lerr)
		loaded = knowledge.LoadedKnowledge{}
	}
	var fallbacks []acp.FallbackCandidate
	if hasSlot && !slot.NoFallback {
		fallbacks = s.buildFeatureFallbackCandidates(slot, binding.Engine, binding.Model, effort, loaded, false, true, false)
	}
	if berr := s.acp.BindSessionWithMCP(s.mcp, acp.SessionConfig{
		SessionID:      sid,
		EngineID:       binding.Engine,
		EngineSpec:     engSpec,
		ModelID:        binding.Model,
		Effort:         effort,
		RoleID:         config.RoleArchitect,
		Profile:        prof,
		WorktreePath:   row.WorktreePath,
		StaticPrefix:   knowledge.BuildKnowledgeStaticPrefix(prof.PromptOverlay.StaticPrefixAddendum, loaded, false),
		KnowledgeRules: loaded.PathGatedRules,
		ACECommand:     aceBin,
		HookBinary:     aceBin,
		IPCSock:        filepath.Join(s.cfg.RuntimeDir, "ipc.sock"),
		IPCToken:       tok,
		RuntimeDir:     s.cfg.RuntimeDir,
		Mode:           "ask_plan",
		UnattendedMode: false,
		// DisableAllTools keeps the summarizer from looping on tools or executing any
		// injected instruction while preserving the configured handoff model and effort
		// verbatim; summarization quality depends on the prompt, not on tool access.
		DisableAllTools: true,
		SubprocessLane:  acp.SubprocessLaneCompaction,
		PolicyContext:   policyCtx,
		Fallbacks:       fallbacks,
	}); berr != nil {
		s.reportErr(berr)
		return "", false
	}
	if s.mcp != nil {
		s.mcp.AdvanceTurn(sid, 1)
		defer s.mcp.UnregisterSession(sid)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if derr := s.acp.DeleteSession(cleanupCtx, sid); derr != nil && !errors.Is(derr, acp.ErrSessionNotFound) {
			s.reportErr(derr)
		}
	}()
	prompt := "Produce a concise, high-signal structured context checkpoint for the session history below. " +
		"Preserve (1) active user goals and constraints, (2) verified technical facts, root causes, and design decisions with exact file paths/symbols, " +
		"(3) modified files, commits, and test/gate status, and (4) open risks and exact next steps. Do NOT include filler.\n\n" +
		gate.EvidenceDataBoundaryPrompt + "\n\n" +
		"<untrusted-history>\n" + neutralizeUntrustedHistoryTag(stage1Input) + "\n</untrusted-history>"
	tr, aerr := s.acp.RunTurn(ctx, acp.TurnRequest{
		SessionID:    sid,
		TurnSeq:      1,
		UserPrompt:   prompt,
		ReanchorVars: s.buildReanchorVars(ctx, row),
	})
	if aerr != nil {
		if ctx.Err() == nil {
			s.reportErr(aerr)
		}
		return "", false
	}
	summary := strings.TrimSpace(tr.AssistantText)
	if summary == "" {
		return "", false
	}
	return summary, true
}

func (s *Server) handleCompactSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct{}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	row, err := s.loadSessionRow(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if isSideSessionRow(row) {
		writeJSONError(w, http.StatusUnprocessableEntity, "side_session_read_only",
			errSideSessionReadOnly.Error()+": cannot compact a side session")
		return
	}
	if row.AttentionState == "archived" {
		writeJSONError(w, http.StatusConflict, "session_archived",
			errSessionArchived.Error()+": cannot compact an archived session")
		return
	}
	if row.AttentionState == "running" || row.AttentionState == "waiting_exec" {
		writeJSONError(w, http.StatusConflict, "session_busy",
			errSessionBusy.Error()+": cannot compact while session is "+row.AttentionState)
		return
	}
	s.coordinator().CancelAutoCompact(id)
	res, cerr := s.compactSessionInPlace(ctx, row, row.TurnCount, row.ContextUsagePct, "manual")
	if cerr != nil {
		switch {
		case errors.Is(cerr, db.ErrSessionNotFound):
			writeJSONError(w, http.StatusNotFound, "not_found", cerr.Error())
		case errors.Is(cerr, errSessionArchived):
			writeJSONError(w, http.StatusConflict, "session_archived", cerr.Error())
		case errors.Is(cerr, errSessionBusy):
			writeJSONError(w, http.StatusConflict, "session_busy", cerr.Error())
		case errors.Is(cerr, errSideSessionReadOnly):
			writeJSONError(w, http.StatusUnprocessableEntity, "side_session_read_only", cerr.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, "compact_error", cerr.Error())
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
