package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/ship"
)

// apiError is a transport-neutral HTTP error descriptor returned by the domain services in
// this file. A Status of 0 means "no response should be written" (the client already went
// away), which mirrors the handlers that return silently on a cancelled request context.
type apiError struct {
	Status int
	Code   string
	Msg    string
}

func newAPIError(status int, code, msg string) *apiError {
	return &apiError{Status: status, Code: code, Msg: msg}
}

// handoffReplyRequest is the decoded JSON body of POST /api/v1/sessions/{id}/handoff/reply.
type handoffReplyRequest struct {
	CardID         string `json:"card_id"`
	ReplyID        string `json:"reply_id"`
	FreeText       string `json:"free_text"`
	RunVerifyProbe *bool  `json:"run_verify_probe"`
}

// consumeHandoffReplyService enforces the exact 5-step handoff-reply security sequence:
//
//  1. Scoped lookup by (card_id, session_id) so cross-session IDOR returns 404 and a
//     non-pending card returns 409.
//  2. Server-stored quick_replies / free_text authorisation (400); DisallowUnknownFields in
//     the transport adapter blocks a forged verify_probe field.
//  3. Policy Broker Check #2 (ValidateReadOnlyProbe) strictly BEFORE the SQLite CAS, so a
//     rejected probe leaves the card pending with zero probe executions.
//  4. Atomic SQLite CAS pending -> answered plus outbox resolution (409 on replay or race).
//  5. Direct non-shell exec.CommandContext(ctx, argv[0], argv[1:]...) whose non-zero exit
//     blocks completion.
//
// The level-1 per-session state-transition mutex is held from step 1 through step 4 so a
// concurrent rewind or project promotion cannot interleave with the CAS, and is released
// before step 5 because probe execution and turn dispatch are long-running work.
func (s *Server) consumeHandoffReplyService(ctx context.Context, sessionID string, req handoffReplyRequest) (map[string]any, *apiError) {
	if strings.TrimSpace(req.CardID) == "" {
		return nil, newAPIError(http.StatusBadRequest, "bad_request", "card_id is required")
	}

	releaseTransition := s.acquireSessionTransition(sessionID)
	transitionHeld := true
	defer func() {
		if transitionHeld {
			releaseTransition()
		}
	}()

	// Step 1: Scoped lookup by (card_id, session_id). Cross-session IDOR returns 404.
	var status, cardJSON string
	err := s.store.Reader().QueryRowContext(ctx,
		`SELECT status, card_json FROM handoff_cards WHERE id = ? AND session_id = ?;`,
		req.CardID, sessionID,
	).Scan(&status, &cardJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, newAPIError(http.StatusNotFound, "not_found", "handoff card not found for session")
	}
	if err != nil {
		return nil, newAPIError(http.StatusInternalServerError, "db_error", err.Error())
	}
	if status != "pending" {
		return nil, newAPIError(http.StatusConflict, "already_consumed", fmt.Sprintf("handoff card already %s", status))
	}

	var card mcp.HandoffCardPayload
	if jerr := json.Unmarshal([]byte(cardJSON), &card); jerr != nil {
		return nil, newAPIError(http.StatusInternalServerError, "corrupt_card", "failed to decode stored handoff card")
	}

	// Step 2: Validate reply_id XOR free_text against server-stored card definition.
	hasReplyID := strings.TrimSpace(req.ReplyID) != ""
	hasFreeText := strings.TrimSpace(req.FreeText) != ""
	if hasReplyID == hasFreeText {
		return nil, newAPIError(http.StatusBadRequest, "bad_request", "exactly one of reply_id or free_text must be provided")
	}

	var replyText string
	var matchedIntent string
	var shouldRunProbe bool
	if hasReplyID {
		var matched *mcp.QuickReply
		for i := range card.QuickReplies {
			if card.QuickReplies[i].ID == req.ReplyID {
				matched = &card.QuickReplies[i]
				break
			}
		}
		if matched == nil {
			return nil, newAPIError(http.StatusBadRequest, "invalid_reply_id", fmt.Sprintf("reply_id %q not found on handoff card", req.ReplyID))
		}
		if matched.RunVerifyProbe && (matched.Intent != "confirm" || matched.ActionMode != "send") {
			return nil, newAPIError(http.StatusUnprocessableEntity, "policy_denied", "stored quick reply improperly requests verify_probe")
		}
		if req.RunVerifyProbe != nil {
			if *req.RunVerifyProbe {
				if matched.Intent != "confirm" || matched.ActionMode != "send" || !matched.RunVerifyProbe {
					return nil, newAPIError(http.StatusBadRequest, "probe_not_allowed", "run_verify_probe=true is forbidden for this quick reply")
				}
			} else if matched.Intent == "confirm" && matched.ActionMode == "send" && matched.RunVerifyProbe {
				return nil, newAPIError(http.StatusBadRequest, "probe_bypass_rejected", "cannot disable required verify_probe on confirm reply")
			}
		}
		replyText = matched.ReplyText
		matchedIntent = matched.Intent
		shouldRunProbe = matched.RunVerifyProbe
	} else {
		if req.RunVerifyProbe != nil && *req.RunVerifyProbe {
			return nil, newAPIError(http.StatusBadRequest, "probe_not_allowed", "run_verify_probe=true is forbidden with free_text")
		}
		replyText = strings.TrimSpace(req.FreeText)
		matchedIntent = "free_text"
		shouldRunProbe = false
	}

	// Load session row for Policy Broker context.
	row, lerr := s.loadSessionRow(ctx, sessionID)
	if lerr != nil {
		if errors.Is(lerr, db.ErrSessionNotFound) {
			return nil, newAPIError(http.StatusNotFound, "not_found", lerr.Error())
		}
		return nil, newAPIError(http.StatusInternalServerError, "db_error", lerr.Error())
	}
	if row.AttentionState == "archived" {
		return nil, newAPIError(http.StatusConflict, "session_archived", "cannot reply to handoff card on an archived session")
	}
	if row.AttentionState == "blocked" {
		return nil, newAPIError(http.StatusConflict, "session_locked", "session is blocked; unlock via POST /api/v1/sessions/{id}/unlock")
	}
	pctx := s.buildPolicyContext(ctx, row)

	// Step 3: Policy Broker Check #2 STRICTLY BEFORE atomic SQLite CAS.
	var resolvedArgv []string
	var probeTimeout time.Duration
	if shouldRunProbe {
		if card.VerifyProbe == nil || strings.TrimSpace(card.VerifyProbe.Cmd) == "" {
			return nil, newAPIError(http.StatusUnprocessableEntity, "policy_denied", "missing verify_probe command on card")
		}
		resolvedArgv, err = s.policy.ValidateReadOnlyProbe(pctx, card.VerifyProbe.Cmd)
		if err != nil {
			return nil, newAPIError(http.StatusUnprocessableEntity, "policy_denied", "verify_probe rejected by policy: "+err.Error())
		}
		if card.VerifyProbe.TimeoutSec > 0 {
			probeTimeout = time.Duration(card.VerifyProbe.TimeoutSec) * time.Second
		} else {
			probeTimeout = DefaultHandoffProbeTimeout
		}
		if row.AttentionState == "running" || row.AttentionState == "waiting_exec" {
			return nil, newAPIError(http.StatusConflict, "session_busy", "cannot run verify_probe while session is "+row.AttentionState)
		}
	}

	// Step 4: Atomic SQLite CAS transition pending -> answered.
	nowUnix := s.clock.Now().Unix()
	if cerr := s.store.ConsumeHandoffCard(ctx, sessionID, req.CardID, nowUnix); cerr != nil {
		if errors.Is(cerr, db.ErrHandoffNotFound) {
			return nil, newAPIError(http.StatusNotFound, "not_found", cerr.Error())
		}
		if errors.Is(cerr, db.ErrHandoffAlreadyConsumed) {
			return nil, newAPIError(http.StatusConflict, "already_consumed", cerr.Error())
		}
		return nil, newAPIError(http.StatusInternalServerError, "db_error", cerr.Error())
	}
	if _, rerr := s.resolveOutbox(ctx, "session:"+sessionID); rerr != nil {
		s.reportErr(rerr)
	}
	// The card is durably consumed; step 5 may run a probe subprocess and dispatch a turn, so
	// the transition mutex must not be held across it.
	releaseTransition()
	transitionHeld = false

	// Step 5: Direct non-shell execution of validated probe argv (never /bin/sh -c).
	cardID := card.CardID
	if strings.TrimSpace(cardID) == "" {
		cardID = req.CardID
	}
	var replyPayloadJSON *string
	if b, merr := json.Marshal(map[string]any{
		"card_id":      cardID,
		"card_title":   card.Title,
		"reply_id":     req.ReplyID,
		"intent":       matchedIntent,
		"is_free_text": hasFreeText,
	}); merr != nil {
		s.reportErr(merr)
	} else {
		pj := string(b)
		replyPayloadJSON = &pj
	}

	resp := map[string]any{
		"card_id":    req.CardID,
		"status":     "answered",
		"reply_text": replyText,
		"probe_ran":  shouldRunProbe,
	}
	if !shouldRunProbe {
		if s.acp == nil || s.fixtureMode {
			if _, uerr := s.store.Writer().ExecContext(ctx,
				`UPDATE sessions SET attention_state = 'idle', attention_summary = NULL, updated_at = ? WHERE id = ? AND attention_state = 'handoff' AND attention_state NOT IN ('running', 'waiting_exec', 'blocked', 'archived');`,
				nowUnix, sessionID,
			); uerr != nil {
				s.reportErr(uerr)
			}
			if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
				SessionID:   sessionID,
				TurnSeq:     row.TurnCount,
				Layer:       1,
				Kind:        "handoff_reply",
				SummaryText: replyText,
				PayloadJSON: replyPayloadJSON,
				CreatedAt:   nowUnix,
			}); eerr != nil {
				s.reportErr(eerr)
			}
			resp["dispatched"] = false
			return resp, nil
		}
		s.dispatchHandoffReplyTurn(ctx, row, replyText, replyText, replyPayloadJSON, false, "", nowUnix, resp)
		return resp, nil
	}

	if s.onProbeExec != nil {
		s.onProbeExec(append([]string(nil), resolvedArgv...))
	}
	probeRes, perr := execDirectProbe(ctx, pctx.WorktreePath, resolvedArgv, probeTimeout)
	stdoutStr := string(probeRes.Stdout)
	stderrStr := string(probeRes.Stderr)
	resp["probe_exit_code"] = probeRes.ExitCode
	resp["probe_stdout"] = stdoutStr
	resp["probe_stderr"] = stderrStr

	if perr != nil || probeRes.ExitCode != 0 {
		s.recordHandoffProbeFailure(ctx, sessionID, row.TurnCount, cardID, card.Title, probeRes.ExitCode, stdoutStr, stderrStr, perr, nowUnix, resp)
		return resp, nil
	}
	resp["verification_status"] = "passed"
	resp["completion_blocked"] = false
	trimmedStdout := strings.TrimSpace(stdoutStr)
	if s.acp == nil || s.fixtureMode {
		ures, uerr := s.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET attention_state = 'idle', attention_summary = NULL, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec', 'blocked', 'archived');`,
			nowUnix, sessionID,
		)
		if uerr != nil {
			s.reportErr(uerr)
		} else if affected, aerr := ures.RowsAffected(); aerr != nil {
			s.reportErr(aerr)
		} else if affected > 0 {
			s.publishSessionUpdated(sessionID, "handoff_resolved", nowUnix)
		}
		if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   sessionID,
			TurnSeq:     row.TurnCount,
			Layer:       1,
			Kind:        "handoff_reply",
			SummaryText: replyText,
			PayloadJSON: replyPayloadJSON,
			CreatedAt:   nowUnix,
		}); eerr != nil {
			s.reportErr(eerr)
		}
		if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   sessionID,
			TurnSeq:     row.TurnCount,
			Layer:       1,
			Kind:        "probe_result",
			SummaryText: "verify_probe passed: " + trimmedStdout,
			CreatedAt:   nowUnix,
		}); eerr != nil {
			s.reportErr(eerr)
		}
		resp["dispatched"] = false
	} else {
		dispatchPrompt := fmt.Sprintf("%s\n\n[verify_probe passed (exit 0)]", replyText)
		if trimmedStdout != "" {
			dispatchPrompt = fmt.Sprintf("%s\n\n[verify_probe passed (exit 0)]: %s", replyText, trimmedStdout)
		}
		s.dispatchHandoffReplyTurn(ctx, row, dispatchPrompt, replyText, replyPayloadJSON, true, trimmedStdout, nowUnix, resp)
	}
	return resp, nil
}

// recordHandoffProbeFailure persists the blocked-completion outcome of a failed verify_probe
// (attention_state -> blocked, checkpoint verification_status -> failed, probe_result event).
func (s *Server) recordHandoffProbeFailure(
	ctx context.Context,
	sessionID string,
	turnCount int,
	cardID, cardTitle string,
	exitCode int,
	stdoutStr, stderrStr string,
	runErr error,
	nowUnix int64,
	resp map[string]any,
) {
	excerpt := strings.TrimSpace(stderrStr)
	if excerpt == "" {
		excerpt = strings.TrimSpace(stdoutStr)
	}
	if runErr != nil {
		if excerpt != "" {
			excerpt += ": "
		}
		excerpt += runErr.Error()
	}
	resp["verification_status"] = "failed"
	resp["completion_blocked"] = true
	resp["dispatched"] = false
	if ures, uerr := s.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'blocked', attention_summary = ?, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec', 'archived');`,
		fmt.Sprintf("verify_probe failed (exit %d)", exitCode), nowUnix, sessionID,
	); uerr != nil {
		s.reportErr(uerr)
	} else if affected, aerr := ures.RowsAffected(); aerr != nil {
		s.reportErr(aerr)
	} else if affected > 0 {
		s.publishSessionUpdated(sessionID, "probe_blocked", nowUnix)
	}
	if _, uerr := s.store.Writer().ExecContext(ctx, `
		UPDATE checkpoints SET verification_status = 'failed'
		WHERE session_id = ? AND turn_seq = (SELECT MAX(turn_seq) FROM checkpoints WHERE session_id = ?);`,
		sessionID, sessionID,
	); uerr != nil {
		s.reportErr(uerr)
	}
	var probePayloadJSON *string
	if b, merr := json.Marshal(map[string]any{
		"kind":       "handoff_verify_probe",
		"card_id":    cardID,
		"card_title": cardTitle,
		"exit_code":  exitCode,
	}); merr != nil {
		s.reportErr(merr)
	} else {
		pj := string(b)
		probePayloadJSON = &pj
	}
	summary := fmt.Sprintf("verify_probe failed (exit %d): %s", exitCode, excerpt)
	if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
		SessionID:         sessionID,
		TurnSeq:           turnCount,
		Layer:             1,
		Kind:              "probe_result",
		SummaryText:       summary,
		PayloadJSON:       probePayloadJSON,
		ErrorOrCmdExcerpt: excerpt,
		CreatedAt:         nowUnix,
	}); eerr != nil {
		s.reportErr(eerr)
	}
}

// rewindSessionService applies a checkpoint rewind in one of the four modes (preview,
// code_only, both, context_only). Side sessions are read-only (422), archived sessions are
// rejected (409), and every non-preview mode refuses to run while a turn is active (409).
//
// The level-1 transition mutex guards validation plus the disk/DB/worker mutation. It is
// released before a context_only rewind because that mode runs a stage-2 handoff, i.e. a
// full LLM turn.
func (s *Server) rewindSessionService(ctx context.Context, id string, turnSeq int, mode ship.RewindMode) (ship.RewindResult, *apiError) {
	releaseTransition := s.acquireSessionTransition(id)
	transitionHeld := true
	defer func() {
		if transitionHeld {
			releaseTransition()
		}
	}()

	row, err := s.loadSessionRow(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			return ship.RewindResult{}, newAPIError(http.StatusNotFound, "not_found", err.Error())
		}
		return ship.RewindResult{}, newAPIError(http.StatusInternalServerError, "db_error", err.Error())
	}
	if isSideSessionRow(row) {
		return ship.RewindResult{}, newAPIError(http.StatusUnprocessableEntity, "side_session_read_only", "side sessions are read-only and cannot be rewound")
	}
	if row.AttentionState == "archived" {
		return ship.RewindResult{}, newAPIError(http.StatusConflict, "session_archived", "cannot rewind an archived session")
	}
	if mode != ship.RewindPreview && (row.AttentionState == "running" || row.AttentionState == "waiting_exec") {
		return ship.RewindResult{}, newAPIError(http.StatusConflict, "session_busy", "cannot rewind while session is "+row.AttentionState)
	}
	if mode != ship.RewindPreview {
		s.coordinator().CancelAutoCompact(id)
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
	if mode == ship.RewindContextOnly {
		// context_only runs a stage-2 handoff LLM turn; never hold the transition mutex across it.
		releaseTransition()
		transitionHeld = false
	}
	beforeSeq := s.latestEventSeq(ctx, id)
	res, rerr := cpMgr.Rewind(ctx, ship.RewindRequest{
		SessionID:        id,
		PrimaryProjectID: row.PrimaryProjectID,
		WorktreePath:     row.WorktreePath,
		TurnSeq:          turnSeq,
		Mode:             mode,
	})
	if rerr != nil {
		switch {
		case errors.Is(rerr, ship.ErrInvalidRewindMode):
			return ship.RewindResult{}, newAPIError(http.StatusBadRequest, "invalid_rewind_mode", rerr.Error())
		case errors.Is(rerr, ship.ErrCheckpointNotFound), errors.Is(rerr, db.ErrSessionNotFound):
			return ship.RewindResult{}, newAPIError(http.StatusNotFound, "not_found", rerr.Error())
		case errors.Is(rerr, errSessionArchived):
			return ship.RewindResult{}, newAPIError(http.StatusConflict, "session_archived", rerr.Error())
		case errors.Is(rerr, errSessionBusy):
			return ship.RewindResult{}, newAPIError(http.StatusConflict, "session_busy", rerr.Error())
		default:
			return ship.RewindResult{}, newAPIError(http.StatusInternalServerError, "rewind_error", rerr.Error())
		}
	}
	if mode == ship.RewindCodeOnly && s.acp != nil && strings.TrimSpace(res.StateDelta) != "" {
		s.acp.QueueStateDelta(id, res.StateDelta)
	}
	s.publishEventsAfter(ctx, id, beforeSeq)
	if mode == ship.RewindCodeOnly || mode == ship.RewindContextOnly {
		// code_only and context_only never run replaySessionForRewind, so the in-memory per-turn
		// guard state must be re-seated here: otherwise a pre-rewind plan/review Swarm credit
		// stays live after the rewind and ace_flow_create could still spend it. Both modes leave
		// sessions.turn_count untouched (code_only only restores the tree and appends a
		// state_delta; context_only only runs the stage-2 handoff into a successor session), so
		// the post-rewind row turn_count is re-seated as LastTurnSeq while TurnGen advances to
		// clear every stale credit.
		if s.mcp != nil {
			turnCount := row.TurnCount
			if cur, lerr := s.loadSessionRow(ctx, id); lerr == nil {
				turnCount = cur.TurnCount
			}
			s.mcp.ResetSessionAfterRewind(id, turnCount)
		}
	}
	if mode == ship.RewindBoth {
		uptoTurn := turnSeq - 1
		if uptoTurn < 0 {
			uptoTurn = 0
		}
		payloadBytes, merr := json.Marshal(map[string]any{
			"reason":   "rewind_both",
			"turn_seq": turnSeq,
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
				fmt.Sprintf("Session rewound to turn %d", turnSeq),
				string(payloadBytes),
				s.clock.Now().Unix(),
			))
		}
	}
	return res, nil
}
