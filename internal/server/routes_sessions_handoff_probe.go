package server

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os/exec"
	"syscall"
	"time"

	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/quota"
)

// handleHandoffReply is the thin REST adapter over consumeHandoffReplyService, which
// enforces the exact 5-step handoff-reply security sequence:
// 1. Scoped lookup (IDOR -> 404; non-pending -> 409)
// 2. Server-stored quick_replies / free_text auth (400; DisallowUnknownFields blocks forged verify_probe)
// 3. Policy Broker Check #2 BEFORE SQLite CAS (422 leaves card pending & 0 probe executions)
// 4. Atomic SQLite CAS pending -> answered (409 on replay/race & 0 probe executions)
// 5. Direct non-shell exec.CommandContext(ctx, argv[0], argv[1:]...) (non-zero exit blocks completion)
func (s *Server) handleHandoffReply(w http.ResponseWriter, r *http.Request) {
	var req handoffReplyRequest
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	resp, aerr := s.consumeHandoffReplyService(r.Context(), r.PathValue("id"), req)
	if aerr != nil {
		writeJSONError(w, aerr.Status, aerr.Code, aerr.Msg)
		return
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

	// execTransition applies an attention_state transition UPDATE and reports
	// whether a row actually changed, so session_updated is only published when
	// the guarded UPDATE genuinely moved the session out of its old state.
	execTransition := func(updateSQL string, args ...any) (bool, error) {
		res, uerr := s.store.Writer().ExecContext(ctx, updateSQL, args...)
		if uerr != nil {
			return false, uerr
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return false, aerr
		}
		return affected > 0, nil
	}

	if s.acp == nil || s.fixtureMode {
		updateSQL := `UPDATE sessions SET attention_state = 'idle', attention_summary = NULL, updated_at = ? WHERE id = ? AND attention_state = 'handoff' AND attention_state NOT IN ('running', 'waiting_exec', 'blocked', 'archived');`
		if probeRan {
			updateSQL = `UPDATE sessions SET attention_state = 'idle', attention_summary = NULL, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec', 'blocked', 'archived');`
		}
		if changed, uerr := execTransition(updateSQL, nowUnix, row.ID); uerr != nil {
			s.reportErr(uerr)
		} else if changed {
			s.publishSessionUpdated(row.ID, "handoff_resolved", nowUnix)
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
		if changed, uerr := execTransition(updateSQL, nowUnix, row.ID); uerr != nil {
			s.reportErr(uerr)
		} else if changed {
			s.publishSessionUpdated(row.ID, "handoff_resolved", nowUnix)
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
				changed, uerr := execTransition(
					`UPDATE sessions SET attention_state = 'errored', attention_summary = ?, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec', 'blocked', 'archived');`,
					procutil.TruncateUTF8Bytes(qerr.Error(), 512), nowUnix, row.ID,
				)
				if uerr != nil {
					s.reportErr(uerr)
				} else if changed {
					s.publishSessionUpdated(row.ID, "turn_errored", nowUnix)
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
		s.publishSessionUpdated(row.ID, "turn_running", nowUnix)
		recordReplyEvents(row.TurnCount)
		if s.mcp != nil {
			s.mcp.AdvanceTurnWithMode(row.ID, row.TurnCount, row.Mode)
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
