package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/quota"
)

// handleHandoffReply enforces the exact 5-step security sequence:
// 1. Scoped lookup (IDOR -> 404; non-pending -> 409)
// 2. Server-stored quick_replies / free_text auth (400; DisallowUnknownFields blocks forged verify_probe)
// 3. Policy Broker Check #2 BEFORE SQLite CAS (422 leaves card pending & 0 probe executions)
// 4. Atomic SQLite CAS pending -> answered (409 on replay/race & 0 probe executions)
// 5. Direct non-shell exec.CommandContext(ctx, argv[0], argv[1:]...) (non-zero exit blocks completion)
func (s *Server) handleHandoffReply(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sessionID := r.PathValue("id")
	var req struct {
		CardID         string `json:"card_id"`
		ReplyID        string `json:"reply_id"`
		FreeText       string `json:"free_text"`
		RunVerifyProbe *bool  `json:"run_verify_probe"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if strings.TrimSpace(req.CardID) == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "card_id is required")
		return
	}

	// Step 1: Scoped lookup by (card_id, session_id). Cross-session IDOR returns 404.
	var status, cardJSON string
	err := s.store.Reader().QueryRowContext(ctx,
		`SELECT status, card_json FROM handoff_cards WHERE id = ? AND session_id = ?;`,
		req.CardID, sessionID,
	).Scan(&status, &cardJSON)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSONError(w, http.StatusNotFound, "not_found", "handoff card not found for session")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if status != "pending" {
		writeJSONError(w, http.StatusConflict, "already_consumed", fmt.Sprintf("handoff card already %s", status))
		return
	}

	var card mcp.HandoffCardPayload
	if jerr := json.Unmarshal([]byte(cardJSON), &card); jerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "corrupt_card", "failed to decode stored handoff card")
		return
	}

	// Step 2: Validate reply_id XOR free_text against server-stored card definition.
	hasReplyID := strings.TrimSpace(req.ReplyID) != ""
	hasFreeText := strings.TrimSpace(req.FreeText) != ""
	if hasReplyID == hasFreeText {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "exactly one of reply_id or free_text must be provided")
		return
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
			writeJSONError(w, http.StatusBadRequest, "invalid_reply_id", fmt.Sprintf("reply_id %q not found on handoff card", req.ReplyID))
			return
		}
		if matched.RunVerifyProbe && (matched.Intent != "confirm" || matched.ActionMode != "send") {
			writeJSONError(w, http.StatusUnprocessableEntity, "policy_denied", "stored quick reply improperly requests verify_probe")
			return
		}
		if req.RunVerifyProbe != nil {
			if *req.RunVerifyProbe {
				if matched.Intent != "confirm" || matched.ActionMode != "send" || !matched.RunVerifyProbe {
					writeJSONError(w, http.StatusBadRequest, "probe_not_allowed", "run_verify_probe=true is forbidden for this quick reply")
					return
				}
			} else if matched.Intent == "confirm" && matched.ActionMode == "send" && matched.RunVerifyProbe {
				writeJSONError(w, http.StatusBadRequest, "probe_bypass_rejected", "cannot disable required verify_probe on confirm reply")
				return
			}
		}
		replyText = matched.ReplyText
		matchedIntent = matched.Intent
		shouldRunProbe = matched.RunVerifyProbe
	} else {
		if req.RunVerifyProbe != nil && *req.RunVerifyProbe {
			writeJSONError(w, http.StatusBadRequest, "probe_not_allowed", "run_verify_probe=true is forbidden with free_text")
			return
		}
		replyText = strings.TrimSpace(req.FreeText)
		matchedIntent = "free_text"
		shouldRunProbe = false
	}

	// Load session row for Policy Broker context.
	row, ok := s.requireSession(ctx, w, sessionID)
	if !ok {
		return
	}
	if row.AttentionState == "archived" {
		writeJSONError(w, http.StatusConflict, "session_archived", "cannot reply to handoff card on an archived session")
		return
	}
	if row.AttentionState == "blocked" {
		writeJSONError(w, http.StatusConflict, "session_locked", "session is blocked; unlock via POST /api/v1/sessions/{id}/unlock")
		return
	}
	pctx := s.buildPolicyContext(ctx, row)

	// Step 3: Policy Broker Check #2 STRICTLY BEFORE atomic SQLite CAS.
	var resolvedArgv []string
	var probeTimeout time.Duration
	if shouldRunProbe {
		if card.VerifyProbe == nil || strings.TrimSpace(card.VerifyProbe.Cmd) == "" {
			writeJSONError(w, http.StatusUnprocessableEntity, "policy_denied", "missing verify_probe command on card")
			return
		}
		resolvedArgv, err = s.policy.ValidateReadOnlyProbe(pctx, card.VerifyProbe.Cmd)
		if err != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "policy_denied", "verify_probe rejected by policy: "+err.Error())
			return
		}
		if card.VerifyProbe.TimeoutSec > 0 {
			probeTimeout = time.Duration(card.VerifyProbe.TimeoutSec) * time.Second
		} else {
			probeTimeout = DefaultHandoffProbeTimeout
		}
		if row.AttentionState == "running" || row.AttentionState == "waiting_exec" {
			writeJSONError(w, http.StatusConflict, "session_busy", "cannot run verify_probe while session is "+row.AttentionState)
			return
		}
	}

	// Step 4: Atomic SQLite CAS transition pending -> answered.
	nowUnix := s.clock.Now().Unix()
	if cerr := s.store.ConsumeHandoffCard(ctx, sessionID, req.CardID, nowUnix); cerr != nil {
		if errors.Is(cerr, db.ErrHandoffNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", cerr.Error())
			return
		}
		if errors.Is(cerr, db.ErrHandoffAlreadyConsumed) {
			writeJSONError(w, http.StatusConflict, "already_consumed", cerr.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", cerr.Error())
		return
	}
	if _, rerr := s.resolveOutbox(ctx, "session:"+sessionID); rerr != nil {
		s.reportErr(rerr)
	}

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
			s.writeJSON(w, http.StatusOK, resp)
			return
		}
		s.dispatchHandoffReplyTurn(ctx, row, replyText, replyText, replyPayloadJSON, false, "", nowUnix, resp)
		s.writeJSON(w, http.StatusOK, resp)
		return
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
		excerpt := strings.TrimSpace(stderrStr)
		if excerpt == "" {
			excerpt = strings.TrimSpace(stdoutStr)
		}
		if perr != nil {
			if excerpt != "" {
				excerpt += ": "
			}
			excerpt += perr.Error()
		}
		resp["verification_status"] = "failed"
		resp["completion_blocked"] = true
		resp["dispatched"] = false
		if _, uerr := s.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET attention_state = 'blocked', attention_summary = ?, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec', 'archived');`,
			fmt.Sprintf("verify_probe failed (exit %d)", probeRes.ExitCode), nowUnix, sessionID,
		); uerr != nil {
			s.reportErr(uerr)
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
			"card_title": card.Title,
			"exit_code":  probeRes.ExitCode,
		}); merr != nil {
			s.reportErr(merr)
		} else {
			pj := string(b)
			probePayloadJSON = &pj
		}
		summary := fmt.Sprintf("verify_probe failed (exit %d): %s", probeRes.ExitCode, excerpt)
		if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:         sessionID,
			TurnSeq:           row.TurnCount,
			Layer:             1,
			Kind:              "probe_result",
			SummaryText:       summary,
			PayloadJSON:       probePayloadJSON,
			ErrorOrCmdExcerpt: excerpt,
			CreatedAt:         nowUnix,
		}); eerr != nil {
			s.reportErr(eerr)
		}
	} else {
		resp["verification_status"] = "passed"
		resp["completion_blocked"] = false
		trimmedStdout := strings.TrimSpace(stdoutStr)
		if s.acp == nil || s.fixtureMode {
			if _, uerr := s.store.Writer().ExecContext(ctx,
				`UPDATE sessions SET attention_state = 'idle', attention_summary = NULL, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec', 'blocked', 'archived');`,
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
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Server) dispatchHandoffReplyTurn(
	ctx context.Context,
	row sessionRow,
	dispatchPrompt, replyText string,
	replyPayloadJSON *string,
	probeRan bool,
	probeStdout string,
	nowUnix int64,
	resp map[string]any,
) {
	recordReplyEvents := func(turnSeq int) {
		if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   row.ID,
			TurnSeq:     turnSeq,
			Layer:       1,
			Kind:        "handoff_reply",
			SummaryText: replyText,
			PayloadJSON: replyPayloadJSON,
			CreatedAt:   nowUnix,
		}); eerr != nil {
			s.reportErr(eerr)
		}
		if probeRan {
			if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
				SessionID:   row.ID,
				TurnSeq:     turnSeq,
				Layer:       1,
				Kind:        "probe_result",
				SummaryText: "verify_probe passed: " + probeStdout,
				CreatedAt:   nowUnix,
			}); eerr != nil {
				s.reportErr(eerr)
			}
		}
	}

	if s.acp == nil || s.fixtureMode {
		updateSQL := `UPDATE sessions SET attention_state = 'idle', attention_summary = NULL, updated_at = ? WHERE id = ? AND attention_state = 'handoff' AND attention_state NOT IN ('running', 'waiting_exec', 'blocked', 'archived');`
		if probeRan {
			updateSQL = `UPDATE sessions SET attention_state = 'idle', attention_summary = NULL, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec', 'blocked', 'archived');`
		}
		if _, uerr := s.store.Writer().ExecContext(ctx, updateSQL, nowUnix, row.ID); uerr != nil {
			s.reportErr(uerr)
		}
		recordReplyEvents(row.TurnCount)
		resp["dispatched"] = false
		return
	}

	if s.IsDraining() {
		updateSQL := `UPDATE sessions SET attention_state = 'idle', attention_summary = NULL, updated_at = ? WHERE id = ? AND attention_state = 'handoff' AND attention_state NOT IN ('running', 'waiting_exec', 'blocked', 'archived');`
		if probeRan {
			updateSQL = `UPDATE sessions SET attention_state = 'idle', attention_summary = NULL, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec', 'blocked', 'archived');`
		}
		if _, uerr := s.store.Writer().ExecContext(ctx, updateSQL, nowUnix, row.ID); uerr != nil {
			s.reportErr(uerr)
		}
		recordReplyEvents(row.TurnCount)
		resp["dispatched"] = false
		resp["draining"] = true
		return
	}

	if s.quota != nil {
		if _, qerr := s.quota.CheckBeforeTurn(ctx, row.EngineID, row.ModelID); qerr != nil {
			if !s.cfg.Quota.WaitOnExhaustion || !quota.IsWaitableExhaustion(qerr) {
				// B5 ordering: persist attention_state='errored' BEFORE publishing the error event.
				if _, uerr := s.store.Writer().ExecContext(ctx,
					`UPDATE sessions SET attention_state = 'errored', attention_summary = ?, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec', 'blocked', 'archived');`,
					procutil.TruncateUTF8Bytes(qerr.Error(), 512), nowUnix, row.ID,
				); uerr != nil {
					s.reportErr(uerr)
				}
				recordReplyEvents(row.TurnCount)
				if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
					SessionID:   row.ID,
					TurnSeq:     row.TurnCount,
					Layer:       1,
					Kind:        "error",
					SummaryText: qerr.Error(),
					CreatedAt:   nowUnix,
				}); eerr != nil {
					s.reportErr(eerr)
				}
				resp["dispatched"] = false
				resp["dispatch_error"] = qerr.Error()
				return
			}
		}
	}

	res, uerr := s.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'running', attention_summary = NULL, turn_count = turn_count + 1, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec', 'blocked', 'archived');`,
		nowUnix, row.ID,
	)
	if uerr != nil {
		s.reportErr(uerr)
		recordReplyEvents(row.TurnCount)
		resp["dispatched"] = false
		resp["dispatch_error"] = uerr.Error()
		return
	}
	affected, aerr := res.RowsAffected()
	if aerr != nil {
		s.reportErr(aerr)
		recordReplyEvents(row.TurnCount)
		resp["dispatched"] = false
		resp["dispatch_error"] = aerr.Error()
		return
	}
	if affected == 1 {
		row.TurnCount++
		row.AttentionState = "running"
		row.AttentionSummary = nil
		recordReplyEvents(row.TurnCount)
		if s.mcp != nil {
			s.mcp.AdvanceTurn(row.ID, row.TurnCount)
		}
		s.dispatchTurnAsync(row, dispatchPrompt, nil)
		resp["dispatched"] = true
		resp["delivery"] = "send"
		resp["turn_seq"] = row.TurnCount
		return
	}

	curRow, lerr := s.loadSessionRow(ctx, row.ID)
	if lerr != nil {
		if !errors.Is(lerr, db.ErrSessionNotFound) {
			s.reportErr(lerr)
		}
		resp["dispatched"] = false
		resp["dispatch_error"] = lerr.Error()
		return
	}
	if curRow.AttentionState == "archived" {
		resp["dispatched"] = false
		resp["dispatch_error"] = "session is archived"
		return
	}
	if curRow.AttentionState == "blocked" {
		resp["dispatched"] = false
		resp["dispatch_error"] = "session is blocked"
		return
	}
	qid, qerr := s.enqueuePrompt(ctx, row.ID, "queue", dispatchPrompt, nil, nowUnix)
	if qerr != nil {
		s.reportErr(qerr)
		recordReplyEvents(curRow.TurnCount)
		resp["dispatched"] = false
		resp["dispatch_error"] = qerr.Error()
		return
	}
	// On the queue path, omit a separate handoff_reply event on the currently running turn so the
	// queued prompt appears cleanly once when dequeued as Turn N+1.
	if probeRan {
		if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   row.ID,
			TurnSeq:     curRow.TurnCount,
			Layer:       1,
			Kind:        "probe_result",
			SummaryText: "verify_probe passed: " + probeStdout,
			CreatedAt:   nowUnix,
		}); eerr != nil {
			s.reportErr(eerr)
		}
	}
	if !s.fixtureMode && s.acp != nil && !s.IsDraining() {
		s.tryDrainPromptQueue(ctx, row.ID, false)
	}
	resp["dispatched"] = true
	resp["delivery"] = "queue"
	resp["queue_id"] = qid
}

func execDirectProbe(ctx context.Context, worktreePath string, argv []string, timeout time.Duration) (policy.ProbeResult, error) {
	if len(argv) == 0 {
		return policy.ProbeResult{ExitCode: -1}, errors.New("empty probe argv")
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	proc := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	if worktreePath != "" {
		proc.Dir = worktreePath
	}
	proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	proc.Cancel = func() error {
		if proc.Process == nil {
			return nil
		}
		err := syscall.Kill(-proc.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	proc.WaitDelay = 500 * time.Millisecond
	var stdoutBuf, stderrBuf bytes.Buffer
	proc.Stdout = &stdoutBuf
	proc.Stderr = &stderrBuf

	runErr := proc.Run()
	res := policy.ProbeResult{
		Argv:   argv,
		Stdout: stdoutBuf.Bytes(),
		Stderr: stderrBuf.Bytes(),
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		res.ExitCode = -1
		return res, runErr
	}
	return res, nil
}
