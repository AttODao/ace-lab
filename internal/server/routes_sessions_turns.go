package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/oklog/ulid/v2"
)

func (s *Server) getOrCreateIPCToken(sessionID string) (token string, created bool, err error) {
	s.ipcTokenMu.Lock()
	defer s.ipcTokenMu.Unlock()
	if tok, ok := s.ipcTokens[sessionID]; ok && tok != "" {
		return tok, false, nil
	}
	tok, err := mcp.GenerateIPCToken()
	if err != nil {
		return "", false, err
	}
	s.ipcTokens[sessionID] = tok
	return tok, true, nil
}

func (s *Server) clearIPCToken(sessionID string) {
	s.ipcTokenMu.Lock()
	delete(s.ipcTokens, sessionID)
	s.ipcTokenMu.Unlock()
}

func (s *Server) clearAllIPCTokens() []string {
	s.ipcTokenMu.Lock()
	ids := make([]string, 0, len(s.ipcTokens))
	for id := range s.ipcTokens {
		ids = append(ids, id)
		delete(s.ipcTokens, id)
	}
	s.ipcTokenMu.Unlock()
	return ids
}

func (s *Server) stopSessionResources(ctx context.Context, sessionID string) {
	if s.acp != nil {
		if err := s.acp.StopSession(ctx, sessionID); err != nil && !errors.Is(err, acp.ErrSessionNotFound) {
			s.reportErr(err)
		}
	}
	if s.backend != nil {
		if err := s.backend.StopSession(ctx, sessionID); err != nil {
			s.reportErr(err)
		}
	}
	if s.mcp != nil {
		s.mcp.UnregisterSession(sessionID)
	}
	s.clearIPCToken(sessionID)
}

func (s *Server) handlePostMessage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct {
		Content          string   `json:"content"`
		Delivery         string   `json:"delivery"`
		Mode             *string  `json:"mode"`
		UnattendedMode   *bool    `json:"unattended_mode"`
		AttachmentHashes []string `json:"attachment_hashes"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	content := strings.TrimSpace(req.Content)
	if content == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "content must not be empty")
		return
	}
	delivery := req.Delivery
	if delivery == "" {
		delivery = "send"
	}
	if delivery != "send" && delivery != "steer" && delivery != "queue" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "delivery must be send, steer, or queue")
		return
	}
	if req.Mode != nil && *req.Mode != "act" && *req.Mode != "ask_plan" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "mode must be act or ask_plan")
		return
	}

	normHashes := make([]string, 0, len(req.AttachmentHashes))
	for _, h := range req.AttachmentHashes {
		norm, herr := blobs.NormalizeSHA256Hex(h)
		if herr != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_attachment_hash", herr.Error())
			return
		}
		normHashes = append(normHashes, norm)
	}

	row, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}

	// Enforce QuotaGuard before accepting any turn/steer/send.
	if delivery == "send" && s.IsDraining() {
		writeJSONError(w, http.StatusServiceUnavailable, "draining", "server is draining; refusing new turn dispatch")
		return
	}
	if s.quota != nil {
		if _, qerr := s.quota.CheckBeforeTurn(ctx, row.EngineID, row.ModelID); qerr != nil {
			writeJSONError(w, http.StatusTooManyRequests, "quota_exhausted", qerr.Error())
			return
		}
	}

	nowUnix := s.clock.Now().Unix()
	if req.Mode != nil && *req.Mode != row.Mode {
		if uerr := s.syncSessionMode(ctx, id, *req.Mode, nowUnix); uerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
			return
		}
		row.Mode = *req.Mode
	}
	if req.UnattendedMode != nil && *req.UnattendedMode != row.UnattendedMode {
		if uerr := s.syncUnattendedMode(ctx, id, *req.UnattendedMode, nowUnix); uerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
			return
		}
		row.UnattendedMode = *req.UnattendedMode
	}

	switch delivery {
	case "queue":
		qid, qerr := s.enqueuePrompt(ctx, id, "queue", content, normHashes, nowUnix)
		if qerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
			return
		}
		s.writeJSON(w, http.StatusAccepted, map[string]any{
			"delivery": "queue",
			"queue_id": qid,
			"status":   "queued",
		})
		return

	case "steer":
		if s.acp != nil {
			dr, serr := s.acp.Steer(ctx, id, content)
			if serr == nil {
				if dr.Mode == "steer" {
					if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
						SessionID:   id,
						TurnSeq:     row.TurnCount,
						Layer:       1,
						Kind:        "user_steer",
						SummaryText: content,
						CreatedAt:   nowUnix,
					}); eerr != nil {
						s.reportErr(eerr)
					}
					s.writeJSON(w, http.StatusOK, map[string]any{
						"delivery": "steer",
						"status":   "steered",
					})
					return
				}
				if len(normHashes) > 0 && dr.QueueID != "" {
					if hb, herr := json.Marshal(normHashes); herr == nil {
						if _, uerr := s.store.Writer().ExecContext(ctx,
							`UPDATE prompt_queue SET attachment_hashes = ? WHERE id = ?;`,
							string(hb), dr.QueueID,
						); uerr != nil {
							s.reportErr(uerr)
						}
					} else {
						s.reportErr(herr)
					}
				}
				s.writeJSON(w, http.StatusAccepted, map[string]any{
					"delivery":        "queue",
					"downgraded_from": "steer",
					"queue_id":        dr.QueueID,
					"status":          "queued",
				})
				return
			}
			if !errors.Is(serr, acp.ErrSessionNotFound) {
				writeJSONError(w, http.StatusInternalServerError, "steer_error", serr.Error())
				return
			}
		}
		qid, qerr := s.enqueuePrompt(ctx, id, "queue", content, normHashes, nowUnix)
		if qerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
			return
		}
		s.writeJSON(w, http.StatusAccepted, map[string]any{
			"delivery":        "queue",
			"downgraded_from": "steer",
			"queue_id":        qid,
			"status":          "queued",
		})
		return

	default: // "send"
		if !s.fixtureMode && s.acp != nil {
			res, uerr := s.store.Writer().ExecContext(ctx,
				`UPDATE sessions SET attention_state = 'running', turn_count = turn_count + 1, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec');`,
				nowUnix, id,
			)
			if uerr != nil {
				writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
				return
			}
			affected, aerr := res.RowsAffected()
			if aerr != nil {
				writeJSONError(w, http.StatusInternalServerError, "db_error", aerr.Error())
				return
			}
			if affected == 0 {
				qid, qerr := s.enqueuePrompt(ctx, id, "queue", content, normHashes, nowUnix)
				if qerr != nil {
					writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
					return
				}
				s.writeJSON(w, http.StatusAccepted, map[string]any{
					"delivery": "queue",
					"queue_id": qid,
					"status":   "queued",
				})
				return
			}
			newTurn := row.TurnCount + 1
			seq, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
				SessionID:   id,
				TurnSeq:     newTurn,
				Layer:       1,
				Kind:        "user_message",
				SummaryText: content,
				CreatedAt:   nowUnix,
			})
			if eerr != nil {
				if _, rerr := s.store.Writer().ExecContext(ctx,
					`UPDATE sessions SET attention_state = ?, turn_count = ?, updated_at = ? WHERE id = ?;`,
					row.AttentionState, row.TurnCount, nowUnix, id,
				); rerr != nil {
					s.reportErr(rerr)
				}
				writeJSONError(w, http.StatusInternalServerError, "db_error", eerr.Error())
				return
			}
			row.TurnCount = newTurn
			row.AttentionState = "running"
			s.dispatchTurnAsync(row, content)
			s.writeJSON(w, http.StatusAccepted, map[string]any{
				"delivery":  "send",
				"event_seq": seq,
				"status":    "accepted",
			})
			return
		}

		if row.AttentionState == "running" || row.AttentionState == "waiting_exec" {
			qid, qerr := s.enqueuePrompt(ctx, id, "queue", content, normHashes, nowUnix)
			if qerr != nil {
				writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
				return
			}
			s.writeJSON(w, http.StatusAccepted, map[string]any{
				"delivery": "queue",
				"queue_id": qid,
				"status":   "queued",
			})
			return
		}
		seq, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   id,
			TurnSeq:     row.TurnCount + 1,
			Layer:       1,
			Kind:        "user_message",
			SummaryText: content,
			CreatedAt:   nowUnix,
		})
		if eerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", eerr.Error())
			return
		}
		if _, uerr := s.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET turn_count = turn_count + 1, updated_at = ? WHERE id = ?;`,
			nowUnix, id,
		); uerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
			return
		}
		if s.fixtureMode {
			if _, aerr := s.recordAndPublishEvent(ctx, db.EventRecord{
				SessionID:   id,
				TurnSeq:     row.TurnCount + 1,
				Layer:       1,
				Kind:        "assistant_message",
				SummaryText: "Fixture acknowledgment: " + content,
				CreatedAt:   nowUnix,
			}); aerr != nil {
				s.reportErr(aerr)
			}
		}
		s.writeJSON(w, http.StatusAccepted, map[string]any{
			"delivery":  "send",
			"event_seq": seq,
			"status":    "accepted",
		})
	}
}

func (s *Server) enqueuePrompt(ctx context.Context, sessionID, mode, content string, hashes []string, nowUnix int64) (string, error) {
	var nextPos int
	if err := s.store.Reader().QueryRowContext(ctx,
		`SELECT COALESCE(MAX(position), 0) + 1 FROM prompt_queue WHERE session_id = ?;`,
		sessionID,
	).Scan(&nextPos); err != nil {
		return "", err
	}
	qid := ulid.Make().String()
	if err := s.store.InsertPromptQueueItem(ctx, db.PromptQueueRecord{
		ID:               qid,
		SessionID:        sessionID,
		Mode:             mode,
		Content:          content,
		AttachmentHashes: hashes,
		Position:         nextPos,
		CreatedAt:        nowUnix,
	}); err != nil {
		return "", err
	}
	return qid, nil
}

func (s *Server) markSessionErrored(sessionID, summary string) {
	summary = procutil.TruncateUTF8Bytes(summary, 512)
	if _, uerr := s.store.Writer().ExecContext(context.Background(),
		`UPDATE sessions SET attention_state = 'errored', attention_summary = ?, updated_at = ? WHERE id = ? AND attention_state = 'running';`,
		summary, s.clock.Now().Unix(), sessionID,
	); uerr != nil {
		s.reportErr(uerr)
	}
}

func (s *Server) dispatchTurnAsync(row sessionRow, prompt string) {
	engSpec, ok := s.bundle.Engines.Engines[row.EngineID]
	if !ok {
		err := fmt.Errorf("server: unknown engine %q for session %s", row.EngineID, row.ID)
		s.reportErr(err)
		s.markSessionErrored(row.ID, err.Error())
		return
	}
	prof := s.bundle.Profiles[row.BehaviorProfileID]
	pctx := s.buildPolicyContext(s.bgCtx, row)
	ipcToken, created, err := s.getOrCreateIPCToken(row.ID)
	if err != nil {
		s.reportErr(err)
		s.markSessionErrored(row.ID, err.Error())
		return
	}
	if s.mcp != nil {
		if created {
			if rerr := s.mcp.RegisterSession(row.ID, ipcToken, &mcp.SessionState{
				Policy:  pctx,
				Profile: prof,
				TurnSeq: row.TurnCount,
			}); rerr != nil {
				s.clearIPCToken(row.ID)
				s.reportErr(rerr)
				s.markSessionErrored(row.ID, rerr.Error())
				return
			}
		} else if !s.mcp.AdvanceTurn(row.ID, row.TurnCount) {
			if rerr := s.mcp.RegisterSession(row.ID, ipcToken, &mcp.SessionState{
				Policy:  pctx,
				Profile: prof,
				TurnSeq: row.TurnCount,
			}); rerr != nil {
				s.reportErr(rerr)
				s.markSessionErrored(row.ID, rerr.Error())
				return
			}
		} else {
			s.mcp.UpdateSessionPolicy(row.ID, func(pc *policy.SessionContext) {
				*pc = pctx
			})
		}
	}
	aceBin := s.resolveACEBinary()
	ipcSock := filepath.Join(s.cfg.RuntimeDir, "ipc.sock")
	var callbacks acp.WorkerCallbacks
	if s.onACPUpdate != nil {
		sid := row.ID
		fn := s.onACPUpdate
		callbacks.OnUpdate = func(ev acp.UpdateEvent) {
			fn(sid, ev)
		}
	}
	if rerr := s.acp.RegisterSession(acp.SessionConfig{
		SessionID:      row.ID,
		EngineID:       row.EngineID,
		EngineSpec:     engSpec,
		ModelID:        row.ModelID,
		RoleID:         config.RoleID(row.RoleID),
		Profile:        prof,
		WorktreePath:   row.WorktreePath,
		StaticPrefix:   prof.PromptOverlay.StaticPrefixAddendum,
		ACECommand:     aceBin,
		HookBinary:     aceBin,
		IPCSock:        ipcSock,
		IPCToken:       ipcToken,
		RuntimeDir:     s.cfg.RuntimeDir,
		Mode:           row.Mode,
		UnattendedMode: row.UnattendedMode,
		PolicyContext:  pctx,
		Callbacks:      callbacks,
	}); rerr != nil {
		if created {
			if s.mcp != nil {
				s.mcp.UnregisterSession(row.ID)
			}
			s.clearIPCToken(row.ID)
		}
		s.reportErr(rerr)
		s.markSessionErrored(row.ID, rerr.Error())
		return
	}

	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		curTurn := row.TurnCount
		curPrompt := prompt
		for {
			res, terr := s.acp.RunTurn(s.bgCtx, acp.TurnRequest{
				SessionID:  row.ID,
				TurnSeq:    curTurn,
				UserPrompt: curPrompt,
			})
			nowUnix := s.clock.Now().Unix()
			if terr != nil {
				if s.bgCtx.Err() == nil && !errors.Is(terr, context.Canceled) {
					if _, eerr := s.recordAndPublishEvent(context.Background(), db.EventRecord{
						SessionID:   row.ID,
						TurnSeq:     curTurn,
						Layer:       1,
						Kind:        "error",
						SummaryText: terr.Error(),
						CreatedAt:   nowUnix,
					}); eerr != nil {
						s.reportErr(eerr)
					}
					s.markSessionErrored(row.ID, terr.Error())
				}
				return
			}
			if _, eerr := s.recordAndPublishEvent(context.Background(), db.EventRecord{
				SessionID:   row.ID,
				TurnSeq:     curTurn,
				Layer:       1,
				Kind:        "assistant_message",
				SummaryText: res.AssistantText,
				CreatedAt:   nowUnix,
			}); eerr != nil {
				s.reportErr(eerr)
			}

			if s.IsDraining() || s.bgCtx.Err() != nil {
				return
			}
			var attnState string
			if qerr := s.store.Reader().QueryRowContext(context.Background(),
				`SELECT attention_state FROM sessions WHERE id = ?;`, row.ID,
			).Scan(&attnState); qerr != nil {
				s.reportErr(qerr)
				return
			}
			if attnState != "running" {
				return
			}

			nextPrompt, ok, derr := s.acp.DequeueNextPrompt(s.bgCtx, row.ID)
			if derr != nil {
				s.reportErr(derr)
				break
			}
			if !ok {
				break
			}
			if s.quota != nil {
				if _, qerr := s.quota.CheckBeforeTurn(s.bgCtx, row.EngineID, row.ModelID); qerr != nil {
					if _, uerr := s.store.Writer().ExecContext(context.Background(),
						`UPDATE sessions SET attention_state = 'blocked', attention_summary = ?, updated_at = ? WHERE id = ? AND attention_state = 'running';`,
						qerr.Error(), s.clock.Now().Unix(), row.ID,
					); uerr != nil {
						s.reportErr(uerr)
					}
					return
				}
			}
			curTurn++
			nextNow := s.clock.Now().Unix()
			if _, uerr := s.store.Writer().ExecContext(context.Background(),
				`UPDATE sessions SET turn_count = ?, updated_at = ? WHERE id = ?;`,
				curTurn, nextNow, row.ID,
			); uerr != nil {
				s.reportErr(uerr)
				break
			}
			if _, eerr := s.recordAndPublishEvent(context.Background(), db.EventRecord{
				SessionID:   row.ID,
				TurnSeq:     curTurn,
				Layer:       1,
				Kind:        "user_message",
				SummaryText: nextPrompt,
				CreatedAt:   nextNow,
			}); eerr != nil {
				s.reportErr(eerr)
			}
			if s.mcp != nil {
				s.mcp.AdvanceTurn(row.ID, curTurn)
			}
			curPrompt = nextPrompt
		}
		if _, uerr := s.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'idle', updated_at = ? WHERE id = ? AND attention_state = 'running';`,
			s.clock.Now().Unix(), row.ID,
		); uerr != nil {
			s.reportErr(uerr)
		}
	}()
}

func (s *Server) handleStopSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct{}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	row, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}

	stopCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	s.stopSessionResources(stopCtx, id)

	nowUnix := s.clock.Now().Unix()
	if _, uerr := s.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'idle', execution_lease_id = NULL, updated_at = ? WHERE id = ? AND attention_state IN ('running', 'waiting_exec');`,
		nowUnix, id,
	); uerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
		return
	}
	if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
		SessionID:   id,
		TurnSeq:     row.TurnCount,
		Layer:       1,
		Kind:        "state_delta",
		SummaryText: "Session stopped by user; prompt_queue preserved.",
		CreatedAt:   nowUnix,
	}); eerr != nil {
		s.reportErr(eerr)
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"stopped":    true,
		"session_id": id,
	})
}

func (s *Server) handleStopAllWorkers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		Arm          bool   `json:"arm"`
		ConfirmToken string `json:"confirm_token"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if req.Arm && strings.TrimSpace(req.ConfirmToken) != "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "specify either arm or confirm_token, not both")
		return
	}

	now := s.clock.Now()
	if req.Arm {
		tok, err := generateHexToken(32)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		s.stopTokenMu.Lock()
		for k, exp := range s.stopTokens {
			if !now.Before(exp) {
				delete(s.stopTokens, k)
			}
		}
		s.stopTokens[tok] = now.Add(DefaultStopAllTokenTTL)
		s.stopTokenMu.Unlock()

		active := 0
		if s.acp != nil {
			active = s.acp.ActiveWarmWorkers()
		}
		s.writeJSON(w, http.StatusAccepted, map[string]any{
			"confirm_token":  tok,
			"expires_in_sec": int(DefaultStopAllTokenTTL.Seconds()),
			"active_workers": active,
		})
		return
	}

	provided := strings.TrimSpace(req.ConfirmToken)
	if provided == "" {
		writeJSONError(w, http.StatusForbidden, "invalid_confirm_token", "confirm_token is required")
		return
	}
	var matchedKey string
	s.stopTokenMu.Lock()
	for k, exp := range s.stopTokens {
		if !now.Before(exp) {
			delete(s.stopTokens, k)
			continue
		}
		if subtle.ConstantTimeCompare([]byte(provided), []byte(k)) == 1 {
			matchedKey = k
			delete(s.stopTokens, k)
			break
		}
	}
	s.stopTokenMu.Unlock()
	if matchedKey == "" {
		writeJSONError(w, http.StatusForbidden, "invalid_confirm_token", "confirm_token invalid, expired, or already used")
		return
	}

	stoppedWorkers := 0
	if s.acp != nil {
		stoppedWorkers = s.acp.ActiveWarmWorkers()
	}
	rows, err := s.queryAllSessions(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	stopCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	var stopWG sync.WaitGroup
	for _, row := range rows {
		if row.AttentionState == "running" || row.AttentionState == "waiting_exec" || (row.ExecutionLeaseID != nil && *row.ExecutionLeaseID != "") {
			stopWG.Add(1)
			go func(sid string) {
				defer stopWG.Done()
				s.stopSessionResources(stopCtx, sid)
			}(row.ID)
		}
	}
	if s.flow != nil {
		frows, ferr := s.store.Reader().QueryContext(ctx, `SELECT id FROM flow_runs WHERE status IN ('queued', 'running');`)
		if ferr != nil {
			s.reportErr(ferr)
		} else {
			var runIDs []string
			for frows.Next() {
				var rid string
				if serr := frows.Scan(&rid); serr != nil {
					s.reportErr(serr)
					break
				}
				runIDs = append(runIDs, rid)
			}
			if rerr := frows.Err(); rerr != nil {
				s.reportErr(rerr)
			}
			if cerr := frows.Close(); cerr != nil {
				s.reportErr(cerr)
			}
			for _, rid := range runIDs {
				stopWG.Add(1)
				go func(runID string) {
					defer stopWG.Done()
					if cerr := s.flow.CancelRun(stopCtx, runID); cerr != nil && !errors.Is(cerr, flow.ErrInvalidNodeState) && !errors.Is(cerr, flow.ErrFlowRunNotFound) {
						s.reportErr(cerr)
					}
				}(rid)
			}
		}
	}
	stopWG.Wait()
	if s.acp != nil {
		s.acp.StopAll(stopCtx)
	}
	for _, sid := range s.clearAllIPCTokens() {
		if s.mcp != nil {
			s.mcp.UnregisterSession(sid)
		}
	}
	if _, uerr := s.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'idle', execution_lease_id = NULL, updated_at = ? WHERE attention_state IN ('running', 'waiting_exec');`,
		now.Unix(),
	); uerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"stopped":         true,
		"stopped_workers": stoppedWorkers,
	})
}

func (s *Server) handleUnlockSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct {
		Guidance string `json:"guidance"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	guidance := strings.TrimSpace(req.Guidance)
	if guidance == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "guidance must not be blank")
		return
	}
	row, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}

	nowUnix := s.clock.Now().Unix()
	if _, uerr := s.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET consecutive_gate_failures = 0, attention_state = 'idle', attention_summary = NULL, updated_at = ? WHERE id = ?;`,
		nowUnix, id,
	); uerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
		return
	}
	if s.mcp != nil {
		s.mcp.UpdateSessionPolicy(id, func(pc *policy.SessionContext) {
			pc.ConsecutiveGateFailures = 0
			pc.ReplanRequired = false
		})
	}
	delta := acp.FormatSystemStateDelta("3-Strike lock cleared by user. Guidance: " + guidance)
	if s.acp != nil {
		if uerr := s.acp.UnlockSession(id, delta); uerr != nil && !errors.Is(uerr, acp.ErrSessionNotFound) {
			s.reportErr(uerr)
		}
	}
	if _, rerr := s.resolveOutbox(ctx, "session:"+id); rerr != nil {
		s.reportErr(rerr)
	}
	if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
		SessionID:   id,
		TurnSeq:     row.TurnCount,
		Layer:       1,
		Kind:        "state_delta",
		SummaryText: delta,
		CreatedAt:   nowUnix,
	}); eerr != nil {
		s.reportErr(eerr)
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"unlocked":                  true,
		"session_id":                id,
		"consecutive_gate_failures": 0,
		"state_delta":               delta,
	})
}
