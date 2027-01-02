package server

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/quota"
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
	delete(s.mcpStates, sessionID)
	s.ipcTokenMu.Unlock()
}

func (s *Server) setMCPSessionState(sessionID string, st *mcp.SessionState) {
	s.ipcTokenMu.Lock()
	if s.mcpStates == nil {
		s.mcpStates = make(map[string]*mcp.SessionState)
	}
	if st == nil {
		delete(s.mcpStates, sessionID)
	} else {
		s.mcpStates[sessionID] = st
	}
	s.ipcTokenMu.Unlock()
}

func (s *Server) getMCPSessionState(sessionID string) *mcp.SessionState {
	s.ipcTokenMu.Lock()
	st := s.mcpStates[sessionID]
	s.ipcTokenMu.Unlock()
	return st
}

func syncPolicyWithEffectiveProfile(pctx *policy.SessionContext, prof config.ModelBehaviorProfile) {
	if pctx == nil || (prof.ProfileID == "" && prof.EditStrategy.Mode == "") {
		return
	}
	if prof.EditStrategy.Mode != "" {
		pctx.EditStrategyMode = prof.EditStrategy.Mode
	}
	pctx.BlockShellFileMutation = prof.EditStrategy.BlockShellFileMutation
}

func (s *Server) refreshMCPSessionState(sessionID string, pctx policy.SessionContext, prof config.ModelBehaviorProfile) {
	if s.mcp == nil {
		return
	}
	st := s.getMCPSessionState(sessionID)
	clonedProf := cloneModelBehaviorProfile(prof)
	s.mcp.UpdateSessionPolicy(sessionID, func(pc *policy.SessionContext) {
		*pc = pctx
		if st != nil && &st.Policy == pc {
			st.Profile = clonedProf
		}
	})
}

func (s *Server) refreshMCPSessionStateWithSide(sessionID string, pctx policy.SessionContext, prof config.ModelBehaviorProfile, isSide bool, parentID string) {
	if s.mcp == nil {
		return
	}
	st := s.getMCPSessionState(sessionID)
	clonedProf := cloneModelBehaviorProfile(prof)
	s.mcp.UpdateSessionPolicy(sessionID, func(pc *policy.SessionContext) {
		*pc = pctx
		if st != nil && &st.Policy == pc {
			st.Profile = clonedProf
			st.IsSideSession = isSide
			st.ParentSessionID = parentID
		}
	})
}

func (s *Server) stopSessionResources(ctx context.Context, sessionID string) {
	s.beginStoppingSession(sessionID)
	defer s.endStoppingSession(sessionID)
	active := s.cancelActiveDispatchForStop(sessionID)
	s.coordinator().CancelAutoCompact(sessionID)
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
	if s.swarm != nil {
		s.swarm.CancelByOriginSession(ctx, sessionID)
	}
	if active != nil {
		if ctx == nil {
			<-active.done
		} else {
			select {
			case <-active.done:
			case <-ctx.Done():
			}
		}
	}
	if s.mcp != nil {
		s.mcp.UnregisterSession(sessionID)
	}
	s.clearIPCToken(sessionID)
	s.cleanupSessionSkillsDir(sessionID)
}

var errReadOnlyActMode = errors.New("server: read_only behavior profile cannot be used in act mode")

type readOnlyActModeError struct {
	profileID string
}

func (e readOnlyActModeError) Error() string {
	return fmt.Sprintf("behavior_profile %q is read_only and cannot be used in act mode", e.profileID)
}

func (e readOnlyActModeError) Unwrap() error {
	return errReadOnlyActMode
}

// effectiveProfileRLocked resolves the effective ModelBehaviorProfile identically to
// EffectiveProfile while the caller already holds s.profilesMu.RLock().
func (s *Server) effectiveProfileRLocked(profileID, engineID, modelID string) config.ModelBehaviorProfile {
	if profileID != "" {
		if ov, ok := s.profileOverrides[profileID]; ok {
			return cloneModelBehaviorProfile(ov)
		}
		if base, ok := s.bundle.Profiles[profileID]; ok {
			return cloneModelBehaviorProfile(base)
		}
	}
	all := make(map[string]config.ModelBehaviorProfile, len(s.bundle.Profiles))
	for id, base := range s.bundle.Profiles {
		if ov, ok := s.profileOverrides[id]; ok {
			all[id] = cloneModelBehaviorProfile(ov)
		} else {
			all[id] = cloneModelBehaviorProfile(base)
		}
	}
	effBundle := s.effectiveBundleWith(all)
	if cat, hasCat := effBundle.FindModelCatalogEntry(engineID, modelID); hasCat {
		if cat.BehaviorProfile != "" {
			if prof, ok := effBundle.Profiles[cat.BehaviorProfile]; ok {
				return prof
			}
		}
	}
	if modelID != "" {
		keys := make([]string, 0, len(all))
		for k := range all {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			prof := all[k]
			for _, pat := range prof.MatchPatterns {
				if matched, err := glob.MatchGlobstar(pat, modelID); err == nil && matched {
					return prof
				}
			}
		}
	}
	return config.ModelBehaviorProfile{}
}

func checkReadOnlyActModeWithProfile(mode, fallbackProfileID string, effProf config.ModelBehaviorProfile) error {
	if mode != "act" || effProf.EditStrategy.Mode != "read_only" {
		return nil
	}
	profName := effProf.ProfileID
	if profName == "" {
		profName = fallbackProfileID
	}
	return readOnlyActModeError{profileID: profName}
}

func (s *Server) checkReadOnlyActMode(mode, profileID, engineID, modelID string) error {
	if mode != "act" {
		return nil
	}
	return checkReadOnlyActModeWithProfile(mode, profileID, s.EffectiveProfile(profileID, engineID, modelID))
}

func (s *Server) checkReadOnlyActModeRLocked(mode, profileID, engineID, modelID string) error {
	if mode != "act" {
		return nil
	}
	return checkReadOnlyActModeWithProfile(mode, profileID, s.effectiveProfileRLocked(profileID, engineID, modelID))
}

func (s *Server) clearMatchingSessionDraftOnMessageSend(ctx context.Context, sessionID, content string, _ []string) {
	deleted, effectiveUpdatedAt, applied, err := s.store.ClearMatchingSessionDraftInput(ctx, sessionID, strings.TrimSpace(content), s.clock.Now().UnixMilli())
	if err != nil {
		s.reportErr(fmt.Errorf("server: clear matching session draft input for %s: %w", sessionID, err))
		return
	}
	if !applied || !deleted {
		return
	}
	s.publishDraftsUpdated(map[string]any{
		"scope":            "session_input",
		"op":               "delete",
		"session_id":       sessionID,
		"updated_at":       effectiveUpdatedAt,
		"source_client_id": "",
	})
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
		ClientID         string   `json:"client_id"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	clientID := strings.TrimSpace(req.ClientID)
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
	if isSideSessionRow(row) {
		if req.Mode != nil && *req.Mode == "act" {
			writeJSONError(w, http.StatusUnprocessableEntity, "side_session_read_only", "side sessions are strictly read-only and cannot use act mode")
			return
		}
		if row.ParentSessionID == nil || strings.TrimSpace(*row.ParentSessionID) == "" {
			writeJSONError(w, http.StatusConflict, "parent_session_missing", "side session has no parent session")
			return
		}
		parentID := strings.TrimSpace(*row.ParentSessionID)
		parentRow, perr := s.loadSessionRow(ctx, parentID)
		if perr != nil {
			if errors.Is(perr, db.ErrSessionNotFound) {
				writeJSONError(w, http.StatusConflict, "parent_session_missing", "parent session no longer exists")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "db_error", perr.Error())
			return
		}
		if parentRow.AttentionState == "archived" {
			writeJSONError(w, http.StatusConflict, "parent_session_archived", "cannot send messages to a side session while its parent session is archived")
			return
		}
		if row.AttentionState != "running" && row.AttentionState != "waiting_exec" {
			s.sideSessionMu.Lock()
			synced, serr := s.syncSideSessionFromParentAndSlot(ctx, row, parentRow)
			s.sideSessionMu.Unlock()
			if serr != nil {
				if errors.Is(serr, db.ErrSessionNotFound) {
					writeJSONError(w, http.StatusNotFound, "not_found", "session not found")
					return
				}
				writeJSONError(w, http.StatusInternalServerError, "db_error", serr.Error())
				return
			}
			row = synced
		}
	}
	if row.AttentionState == "blocked" {
		writeJSONError(w, http.StatusConflict, "session_locked", "session is blocked; unlock via POST /api/v1/sessions/{id}/unlock")
		return
	}
	if row.AttentionState == "archived" {
		writeJSONError(w, http.StatusConflict, "session_archived", "cannot send messages to an archived session")
		return
	}
	// Symmetric lock guard: a user-facing session at the 3-strike hard-lock threshold is
	// rejected exactly like a 'blocked' one, even when attention_state never moved to
	// 'blocked'. claimSendTurnTx enforces the same predicate inside its writer transaction.
	if strikeLockActiveForSession(row.AttentionState, row.ConsecutiveGateFailures, row.Source, row.FlowNodeID) {
		writeJSONError(w, http.StatusConflict, "session_locked", unlockStrikeLockedMessage)
		return
	}
	targetMode := row.Mode
	if req.Mode != nil {
		targetMode = *req.Mode
	}
	if err := s.checkReadOnlyActMode(targetMode, row.BehaviorProfileID, row.EngineID, row.ModelID); err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_profile", err.Error())
		return
	}
	if (row.AttentionState == "running" || row.AttentionState == "waiting_exec") && row.Mode == "act" {
		if err := s.checkReadOnlyActMode(row.Mode, row.BehaviorProfileID, row.EngineID, row.ModelID); err != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_profile", err.Error())
			return
		}
	}

	// Enforce QuotaGuard before accepting any turn/steer/send.
	if delivery == "send" && s.IsDraining() {
		writeJSONError(w, http.StatusServiceUnavailable, "draining", "server is draining; refusing new turn dispatch")
		return
	}
	if s.quota != nil {
		if _, qerr := s.quota.CheckBeforeTurn(ctx, row.EngineID, row.ModelID); qerr != nil {
			if !s.cfg.Quota.WaitOnExhaustion || !quota.IsWaitableExhaustion(qerr) {
				writeJSONError(w, http.StatusTooManyRequests, "quota_exhausted", qerr.Error())
				return
			}
		}
	}

	nowUnix := s.clock.Now().Unix()
	applyModesIfNonRunning := func() bool {
		var (
			curState          string
			curMode           string
			curUnattendedInt  int
			curProfileID      string
			curEngineID       string
			curModelID        string
			modeUpdated       bool
			unattendedUpdated bool
		)
		txErr := func() (retErr error) {
			s.profilesMu.RLock()
			defer s.profilesMu.RUnlock()

			tx, err := s.store.Writer().BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			committed := false
			defer func() {
				if !committed {
					if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
						retErr = errors.Join(retErr, rerr)
					}
				}
			}()

			if qerr := tx.QueryRowContext(ctx,
				`SELECT attention_state, mode, unattended_mode, behavior_profile_id, engine_id, model_id FROM sessions WHERE id = ?;`,
				id,
			).Scan(&curState, &curMode, &curUnattendedInt, &curProfileID, &curEngineID, &curModelID); qerr != nil {
				return qerr
			}
			if curState == "blocked" || curState == "archived" {
				return nil
			}
			effMode := curMode
			if req.Mode != nil {
				effMode = *req.Mode
			}
			if rerr := s.checkReadOnlyActModeRLocked(effMode, curProfileID, curEngineID, curModelID); rerr != nil {
				return rerr
			}
			if (curState == "running" || curState == "waiting_exec") && curMode == "act" {
				if rerr := s.checkReadOnlyActModeRLocked(curMode, curProfileID, curEngineID, curModelID); rerr != nil {
					return rerr
				}
			}
			if curState == "running" || curState == "waiting_exec" {
				return nil
			}
			curUnattended := curUnattendedInt != 0
			wrote := false
			if req.Mode != nil && *req.Mode != curMode {
				res, uerr := tx.ExecContext(ctx,
					`UPDATE sessions SET mode = ?, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec');`,
					*req.Mode, nowUnix, id,
				)
				if uerr != nil {
					return uerr
				}
				n, aerr := res.RowsAffected()
				if aerr != nil {
					return aerr
				}
				if n > 0 {
					modeUpdated = true
					wrote = true
				}
			}
			if req.UnattendedMode != nil && *req.UnattendedMode != curUnattended {
				val := 0
				if *req.UnattendedMode {
					val = 1
				}
				res, uerr := tx.ExecContext(ctx,
					`UPDATE sessions SET unattended_mode = ?, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec');`,
					val, nowUnix, id,
				)
				if uerr != nil {
					return uerr
				}
				n, aerr := res.RowsAffected()
				if aerr != nil {
					return aerr
				}
				if n > 0 {
					unattendedUpdated = true
					wrote = true
				}
			}
			if wrote {
				if cerr := tx.Commit(); cerr != nil {
					return cerr
				}
				committed = true
			}
			return nil
		}()
		if txErr != nil {
			switch {
			case errors.Is(txErr, sql.ErrNoRows):
				writeJSONError(w, http.StatusNotFound, "not_found", "session not found")
			case errors.Is(txErr, errReadOnlyActMode):
				writeJSONError(w, http.StatusUnprocessableEntity, "invalid_profile", txErr.Error())
			default:
				writeJSONError(w, http.StatusInternalServerError, "db_error", txErr.Error())
			}
			return false
		}
		if curState == "blocked" {
			writeJSONError(w, http.StatusConflict, "session_locked", "session is blocked; unlock via POST /api/v1/sessions/{id}/unlock")
			return false
		}
		if curState == "archived" {
			writeJSONError(w, http.StatusConflict, "session_archived", "cannot send messages to an archived session")
			return false
		}
		row.Mode = curMode
		row.UnattendedMode = curUnattendedInt != 0
		row.BehaviorProfileID = curProfileID
		row.EngineID = curEngineID
		row.ModelID = curModelID
		if modeUpdated {
			if s.acp != nil {
				if err := s.acp.SetSessionMode(id, *req.Mode); err != nil && !errors.Is(err, acp.ErrSessionNotFound) {
					s.reportErr(err)
				}
			}
			if s.mcp != nil {
				s.mcp.UpdateSessionPolicy(id, func(pc *policy.SessionContext) {
					pc.Mode = *req.Mode
				})
			}
			row.Mode = *req.Mode
		}
		if unattendedUpdated {
			if s.acp != nil {
				if err := s.acp.SetUnattendedMode(id, *req.UnattendedMode); err != nil && !errors.Is(err, acp.ErrSessionNotFound) {
					s.reportErr(err)
				}
			}
			row.UnattendedMode = *req.UnattendedMode
		}
		return true
	}

	switch delivery {
	case "queue":
		if !applyModesIfNonRunning() {
			return
		}
		qid, qerr := s.enqueuePrompt(ctx, id, "queue", content, normHashes, nowUnix)
		if qerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
			return
		}
		if !s.fixtureMode && s.acp != nil && !s.IsDraining() {
			s.tryDrainPromptQueue(ctx, id, true)
		}
		s.clearMatchingSessionDraftOnMessageSend(ctx, id, content, normHashes)
		resp := map[string]any{
			"delivery": "queue",
			"queue_id": qid,
			"status":   "queued",
		}
		if clientID != "" {
			resp["client_id"] = clientID
		}
		s.writeJSON(w, http.StatusAccepted, resp)
		return

	case "steer":
		if !applyModesIfNonRunning() {
			return
		}
		// B7: Steer requests with attachments must downgrade to queue so attachments are preserved intact.
		if len(normHashes) == 0 && s.acp != nil && !s.fixtureMode {
			dr, serr := s.acp.Steer(ctx, id, content)
			if serr == nil {
				if dr.Mode == "steer" {
					steerTurnSeq := dr.TurnSeq
					if steerTurnSeq <= 0 {
						steerTurnSeq = row.TurnCount
					}
					steerPayload, _ := s.buildUserMessagePayload(nil, clientID)
					seq, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
						SessionID:   id,
						TurnSeq:     steerTurnSeq,
						Layer:       1,
						Kind:        "user_steer",
						SummaryText: content,
						PayloadJSON: steerPayload,
						CreatedAt:   nowUnix,
					})
					if eerr != nil {
						s.reportErr(eerr)
					}
					s.clearMatchingSessionDraftOnMessageSend(ctx, id, content, normHashes)
					resp := map[string]any{
						"delivery":  "steer",
						"status":    "steered",
						"event_seq": seq,
					}
					if clientID != "" {
						resp["client_id"] = clientID
					}
					s.writeJSON(w, http.StatusOK, resp)
					return
				}
				s.publishQueueUpdated(id, "enqueued", dr.QueueID, nowUnix)
				if !s.IsDraining() {
					s.tryDrainPromptQueue(ctx, id, true)
				}
				s.clearMatchingSessionDraftOnMessageSend(ctx, id, content, normHashes)
				resp := map[string]any{
					"delivery":        "queue",
					"downgraded_from": "steer",
					"queue_id":        dr.QueueID,
					"status":          "queued",
				}
				if clientID != "" {
					resp["client_id"] = clientID
				}
				s.writeJSON(w, http.StatusAccepted, resp)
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
		if !s.fixtureMode && s.acp != nil && !s.IsDraining() {
			s.tryDrainPromptQueue(ctx, id, true)
		}
		s.clearMatchingSessionDraftOnMessageSend(ctx, id, content, normHashes)
		resp := map[string]any{
			"delivery":        "queue",
			"downgraded_from": "steer",
			"queue_id":        qid,
			"status":          "queued",
		}
		if clientID != "" {
			resp["client_id"] = clientID
		}
		s.writeJSON(w, http.StatusAccepted, resp)
		return

	default: // "send"
		if !s.fixtureMode && s.acp != nil {
			claimRes, cerr := s.claimSendTurnTx(ctx, id, content, normHashes, clientID, req.Mode, req.UnattendedMode, nowUnix)
			if cerr != nil {
				if errors.Is(cerr, errReadOnlyActMode) {
					writeJSONError(w, http.StatusUnprocessableEntity, "invalid_profile", cerr.Error())
					return
				}
				writeJSONError(w, http.StatusInternalServerError, "db_error", cerr.Error())
				return
			}
			switch claimRes.outcome {
			case sendClaimNotFound:
				writeJSONError(w, http.StatusNotFound, "not_found", "session not found")
				return
			case sendClaimBlocked:
				writeJSONError(w, http.StatusConflict, "session_locked", "session is blocked; unlock via POST /api/v1/sessions/{id}/unlock")
				return
			case sendClaimArchived:
				writeJSONError(w, http.StatusConflict, "session_archived", "cannot send messages to an archived session")
				return
			case sendClaimStrikeLocked:
				writeJSONError(w, http.StatusConflict, "session_locked", unlockStrikeLockedMessage)
				return
			case sendClaimEnqueued:
				s.publishQueueUpdated(id, "enqueued", claimRes.newQueueID, nowUnix)
				s.clearMatchingSessionDraftOnMessageSend(ctx, id, content, normHashes)
				resp := map[string]any{
					"delivery": "queue",
					"queue_id": claimRes.newQueueID,
					"status":   "queued",
				}
				if clientID != "" {
					resp["client_id"] = clientID
				}
				s.writeJSON(w, http.StatusAccepted, resp)
				return
			case sendClaimDispatchedDirect, sendClaimDispatchedFIFO:
				if claimRes.prevState == "handoff" {
					if _, rerr := s.resolveOutbox(ctx, "session:"+id); rerr != nil {
						s.reportErr(rerr)
					}
				}
				if claimRes.modeChanged {
					if err := s.acp.SetSessionMode(id, claimRes.nextMode); err != nil && !errors.Is(err, acp.ErrSessionNotFound) {
						s.reportErr(err)
					}
					if s.mcp != nil {
						s.mcp.UpdateSessionPolicy(id, func(pc *policy.SessionContext) {
							pc.Mode = claimRes.nextMode
						})
					}
				}
				if claimRes.unattendedChanged {
					if err := s.acp.SetUnattendedMode(id, claimRes.nextUnattended); err != nil && !errors.Is(err, acp.ErrSessionNotFound) {
						s.reportErr(err)
					}
				}
				if claimRes.outcome == sendClaimDispatchedFIFO {
					s.publishQueueUpdated(id, "enqueued", claimRes.newQueueID, nowUnix)
				}
				s.bus.Publish(notifyEventFromRecord(claimRes.eventSeq, id, claimRes.turnSeq, 1, "user_message", claimRes.eventSummary, claimRes.eventPayload, nowUnix))
				s.publishSessionUpdated(id, "turn_running", nowUnix)
				row.TurnCount = claimRes.turnSeq
				row.AttentionState = "running"
				row.AttentionSummary = nil
				row.Mode = claimRes.nextMode
				row.UnattendedMode = claimRes.nextUnattended
				row.BehaviorProfileID = claimRes.profileID
				row.EngineID = claimRes.engineID
				row.ModelID = claimRes.modelID
				s.dispatchTurnAsync(row, claimRes.dispatchPrompt, claimRes.dispatchHashes)
				s.maybeScheduleAutoTitle(row, claimRes.turnSeq)
				s.clearMatchingSessionDraftOnMessageSend(ctx, id, content, normHashes)
				if claimRes.outcome == sendClaimDispatchedFIFO {
					resp := map[string]any{
						"delivery": "queue",
						"queue_id": claimRes.newQueueID,
						"status":   "queued",
					}
					if clientID != "" {
						resp["client_id"] = clientID
					}
					s.writeJSON(w, http.StatusAccepted, resp)
					return
				}
				resp := map[string]any{
					"delivery":  "send",
					"event_seq": claimRes.eventSeq,
					"status":    "accepted",
				}
				if clientID != "" {
					resp["client_id"] = clientID
				}
				s.writeJSON(w, http.StatusAccepted, resp)
				return
			}
		}

		if row.AttentionState == "running" || row.AttentionState == "waiting_exec" {
			qid, qerr := s.enqueuePrompt(ctx, id, "queue", content, normHashes, nowUnix)
			if qerr != nil {
				writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
				return
			}
			s.clearMatchingSessionDraftOnMessageSend(ctx, id, content, normHashes)
			resp := map[string]any{
				"delivery": "queue",
				"queue_id": qid,
				"status":   "queued",
			}
			if clientID != "" {
				resp["client_id"] = clientID
			}
			s.writeJSON(w, http.StatusAccepted, resp)
			return
		}
		if !applyModesIfNonRunning() {
			return
		}
		payloadJSON, payloadBlob := s.buildUserMessagePayload(normHashes, clientID)
		seq, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:         id,
			TurnSeq:           row.TurnCount + 1,
			Layer:             1,
			Kind:              "user_message",
			SummaryText:       content,
			PayloadJSON:       payloadJSON,
			PayloadBlobSHA256: payloadBlob,
			CreatedAt:         nowUnix,
		})
		if eerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", eerr.Error())
			return
		}
		if _, uerr := s.store.Writer().ExecContext(ctx, `
			UPDATE sessions
			SET turn_count = turn_count + 1,
			    attention_state = CASE WHEN attention_state = 'handoff' THEN 'idle' ELSE attention_state END,
			    attention_summary = CASE WHEN attention_state = 'handoff' THEN NULL ELSE attention_summary END,
			    updated_at = ?
			WHERE id = ?;`,
			nowUnix, id,
		); uerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
			return
		}
		if row.AttentionState == "handoff" {
			if _, herr := s.store.Writer().ExecContext(ctx,
				`UPDATE handoff_cards SET status = 'expired', resolved_at = ? WHERE session_id = ? AND status = 'pending';`,
				nowUnix, id,
			); herr != nil {
				s.reportErr(herr)
			}
			if _, rerr := s.resolveOutbox(ctx, "session:"+id); rerr != nil {
				s.reportErr(rerr)
			}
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
		s.clearMatchingSessionDraftOnMessageSend(ctx, id, content, normHashes)
		resp := map[string]any{
			"delivery":  "send",
			"event_seq": seq,
			"status":    "accepted",
		}
		if clientID != "" {
			resp["client_id"] = clientID
		}
		s.writeJSON(w, http.StatusAccepted, resp)
	}
}

type sendClaimOutcome int

const (
	sendClaimNotFound sendClaimOutcome = iota
	sendClaimBlocked
	sendClaimArchived
	sendClaimEnqueued
	sendClaimDispatchedDirect
	sendClaimDispatchedFIFO
	sendClaimStrikeLocked
)

type sendClaimResult struct {
	outcome           sendClaimOutcome
	prevState         string
	newQueueID        string
	turnSeq           int
	eventSeq          int64
	eventSummary      string
	eventPayload      string
	dispatchPrompt    string
	dispatchHashes    []string
	modeChanged       bool
	nextMode          string
	unattendedChanged bool
	nextUnattended    bool
	profileID         string
	engineID          string
	modelID           string
}

func (s *Server) claimSendTurnTx(
	ctx context.Context,
	sessionID, content string,
	normHashes []string,
	clientID string,
	reqMode *string,
	reqUnattended *bool,
	nowUnix int64,
) (res sendClaimResult, retErr error) {
	s.profilesMu.RLock()
	defer s.profilesMu.RUnlock()

	tx, err := s.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return sendClaimResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, rerr)
			}
		}
	}()

	var curState, curMode, curProfileID, curEngineID, curModelID string
	var curSource, curFlowNodeID string
	var curTurn, curUnattendedInt, curStrikes int
	if qerr := tx.QueryRowContext(ctx,
		`SELECT attention_state, turn_count, mode, unattended_mode, behavior_profile_id, engine_id, model_id, consecutive_gate_failures, COALESCE(source, ''), COALESCE(flow_node_id, '') FROM sessions WHERE id = ?;`,
		sessionID,
	).Scan(&curState, &curTurn, &curMode, &curUnattendedInt, &curProfileID, &curEngineID, &curModelID, &curStrikes, &curSource, &curFlowNodeID); qerr != nil {
		if errors.Is(qerr, sql.ErrNoRows) {
			return sendClaimResult{outcome: sendClaimNotFound}, nil
		}
		return sendClaimResult{}, qerr
	}
	switch curState {
	case "blocked":
		return sendClaimResult{outcome: sendClaimBlocked}, nil
	case "archived":
		return sendClaimResult{outcome: sendClaimArchived}, nil
	}
	if strikeLockActiveForSession(curState, curStrikes, curSource, &curFlowNodeID) {
		return sendClaimResult{outcome: sendClaimStrikeLocked}, nil
	}

	nextMode := curMode
	modeChanged := false
	if reqMode != nil && *reqMode != curMode {
		nextMode = *reqMode
		modeChanged = true
	}
	if rerr := s.checkReadOnlyActModeRLocked(nextMode, curProfileID, curEngineID, curModelID); rerr != nil {
		return sendClaimResult{}, rerr
	}
	if curState == "running" || curState == "waiting_exec" {
		if curMode == "act" {
			if rerr := s.checkReadOnlyActModeRLocked(curMode, curProfileID, curEngineID, curModelID); rerr != nil {
				return sendClaimResult{}, rerr
			}
		}
		hashesJSON, herr := db.NormalizeHashListJSON(normHashes)
		if herr != nil {
			return sendClaimResult{}, herr
		}
		newQID := ulid.Make().String()
		if _, ierr := tx.ExecContext(ctx, `
			INSERT INTO prompt_queue(id, session_id, mode, content, attachment_hashes, position, created_at)
			VALUES (?, ?, 'queue', ?, ?, (SELECT COALESCE(MAX(position), 0) + 1 FROM prompt_queue WHERE session_id = ?), ?);`,
			newQID, sessionID, content, hashesJSON, sessionID, nowUnix,
		); ierr != nil {
			return sendClaimResult{}, ierr
		}
		if serr := db.SyncBlobRefsTx(ctx, tx, db.BlobRefOwnerPromptQueue, newQID, []string{hashesJSON}, nowUnix); serr != nil {
			return sendClaimResult{}, serr
		}
		if cerr := tx.Commit(); cerr != nil {
			return sendClaimResult{}, cerr
		}
		committed = true
		return sendClaimResult{outcome: sendClaimEnqueued, newQueueID: newQID}, nil
	}

	curUnattended := curUnattendedInt != 0
	nextUnattended := curUnattended
	unattendedChanged := false
	if reqUnattended != nil && *reqUnattended != curUnattended {
		nextUnattended = *reqUnattended
		unattendedChanged = true
	}
	nextUnattendedInt := 0
	if nextUnattended {
		nextUnattendedInt = 1
	}

	// Enforce strict FIFO order (Q1 -> Q2 -> M3) when prompt_queue already has pending items.
	var headID, headContent, headHashesJSON string
	hasQueuedHead := false
	qerr := tx.QueryRowContext(ctx,
		`SELECT id, content, attachment_hashes FROM prompt_queue WHERE session_id = ? ORDER BY position ASC, created_at ASC LIMIT 1;`,
		sessionID,
	).Scan(&headID, &headContent, &headHashesJSON)
	if qerr == nil {
		hasQueuedHead = true
	} else if !errors.Is(qerr, sql.ErrNoRows) {
		return sendClaimResult{}, qerr
	}

	newTurn := curTurn + 1
	var newQID string
	var dispatchPrompt string
	var dispatchHashes []string
	var payloadJSON, payloadBlob *string
	var outcome sendClaimOutcome

	if hasQueuedHead {
		hashesJSON, herr := db.NormalizeHashListJSON(normHashes)
		if herr != nil {
			return sendClaimResult{}, herr
		}
		newQID = ulid.Make().String()
		if _, ierr := tx.ExecContext(ctx, `
			INSERT INTO prompt_queue(id, session_id, mode, content, attachment_hashes, position, created_at)
			VALUES (?, ?, 'queue', ?, ?, (SELECT COALESCE(MAX(position), 0) + 1 FROM prompt_queue WHERE session_id = ?), ?);`,
			newQID, sessionID, content, hashesJSON, sessionID, nowUnix,
		); ierr != nil {
			return sendClaimResult{}, ierr
		}
		if serr := db.SyncBlobRefsTx(ctx, tx, db.BlobRefOwnerPromptQueue, newQID, []string{hashesJSON}, nowUnix); serr != nil {
			return sendClaimResult{}, serr
		}
		if _, derr := tx.ExecContext(ctx,
			`DELETE FROM prompt_queue WHERE id = ? AND session_id = ?;`,
			headID, sessionID,
		); derr != nil {
			return sendClaimResult{}, derr
		}
		var headHashes []string
		if headHashesJSON != "" && headHashesJSON != "[]" {
			if jerr := json.Unmarshal([]byte(headHashesJSON), &headHashes); jerr != nil {
				headHashes = nil
			}
		}
		dispatchPrompt = headContent
		dispatchHashes = headHashes
		payloadJSON, payloadBlob = s.buildDequeuedUserMessagePayload(headID, headHashes)
		outcome = sendClaimDispatchedFIFO
	} else {
		dispatchPrompt = content
		dispatchHashes = normHashes
		payloadJSON, payloadBlob = s.buildUserMessagePayload(normHashes, clientID)
		outcome = sendClaimDispatchedDirect
	}

	updRes, uerr := tx.ExecContext(ctx, `
		UPDATE sessions
		SET attention_state = 'running',
		    attention_summary = NULL,
		    turn_count = ?,
		    mode = ?,
		    unattended_mode = ?,
		    updated_at = ?
		WHERE id = ? AND attention_state = ? AND turn_count = ?;`,
		newTurn, nextMode, nextUnattendedInt, nowUnix, sessionID, curState, curTurn,
	)
	if uerr != nil {
		return sendClaimResult{}, uerr
	}
	updN, aerr := updRes.RowsAffected()
	if aerr != nil {
		return sendClaimResult{}, aerr
	}
	if updN == 0 {
		return sendClaimResult{}, errors.New("server: concurrent session state mutation during send claim")
	}
	if curState == "handoff" {
		if _, herr := tx.ExecContext(ctx,
			`UPDATE handoff_cards SET status = 'expired', resolved_at = ? WHERE session_id = ? AND status = 'pending';`,
			nowUnix, sessionID,
		); herr != nil {
			return sendClaimResult{}, herr
		}
	}

	evSummary := procutil.TruncateUTF8Bytes(dispatchPrompt, db.MaxEventSummaryBytes)
	evSeq, eerr := s.store.InsertEventTx(ctx, tx, db.EventRecord{
		SessionID:         sessionID,
		TurnSeq:           newTurn,
		Layer:             1,
		Kind:              "user_message",
		SummaryText:       evSummary,
		PayloadJSON:       payloadJSON,
		PayloadBlobSHA256: payloadBlob,
		CreatedAt:         nowUnix,
	})
	if eerr != nil {
		return sendClaimResult{}, eerr
	}
	if cerr := tx.Commit(); cerr != nil {
		return sendClaimResult{}, cerr
	}
	committed = true

	payloadStr := ""
	if payloadJSON != nil {
		payloadStr = *payloadJSON
	}
	return sendClaimResult{
		outcome:           outcome,
		prevState:         curState,
		newQueueID:        newQID,
		turnSeq:           newTurn,
		eventSeq:          evSeq,
		eventSummary:      evSummary,
		eventPayload:      payloadStr,
		dispatchPrompt:    dispatchPrompt,
		dispatchHashes:    dispatchHashes,
		modeChanged:       modeChanged,
		nextMode:          nextMode,
		unattendedChanged: unattendedChanged,
		nextUnattended:    nextUnattended,
		profileID:         curProfileID,
		engineID:          curEngineID,
		modelID:           curModelID,
	}, nil
}

func (s *Server) tryDrainPromptQueue(ctx context.Context, sessionID string, quotaAlreadyChecked bool) {
	if s.acp == nil || s.fixtureMode || s.IsDraining() || s.bgCtx.Err() != nil {
		return
	}
	curRow, err := s.loadSessionRow(ctx, sessionID)
	if err != nil {
		if !errors.Is(err, db.ErrSessionNotFound) && !errors.Is(err, context.Canceled) {
			s.reportErr(err)
		}
		return
	}
	if curRow.AttentionState != "idle" && curRow.AttentionState != "errored" && curRow.AttentionState != "handoff" {
		return
	}
	_, _, hasItem, perr := s.peekNextPromptItem(ctx, sessionID)
	if perr != nil {
		if !errors.Is(perr, context.Canceled) {
			s.reportErr(perr)
		}
		return
	}
	if !hasItem {
		return
	}
	if !quotaAlreadyChecked && s.quota != nil {
		if _, qerr := s.quota.CheckBeforeTurn(ctx, curRow.EngineID, curRow.ModelID); qerr != nil {
			if !s.cfg.Quota.WaitOnExhaustion || !quota.IsWaitableExhaustion(qerr) {
				var remaining int
				if cerr := s.store.Reader().QueryRowContext(context.Background(),
					`SELECT COUNT(*) FROM prompt_queue WHERE session_id = ?;`, sessionID,
				).Scan(&remaining); cerr != nil {
					s.reportErr(cerr)
					return
				}
				if remaining == 0 {
					return
				}
				nowUnix := s.clock.Now().Unix()
				summary := procutil.TruncateUTF8Bytes(qerr.Error(), 512)
				updRes, uerr := s.store.Writer().ExecContext(context.Background(),
					`UPDATE sessions SET attention_state = 'errored', attention_summary = ?, updated_at = ? WHERE id = ? AND attention_state IN ('idle', 'errored', 'handoff');`,
					summary, nowUnix, sessionID,
				)
				if uerr != nil {
					s.reportErr(uerr)
				} else if updated, aerr := updRes.RowsAffected(); aerr != nil {
					s.reportErr(aerr)
				} else if updated > 0 {
					s.publishSessionUpdated(sessionID, "turn_errored", nowUnix)
				}
				if _, eerr := s.recordAndPublishEvent(context.Background(), db.EventRecord{
					SessionID:   sessionID,
					TurnSeq:     curRow.TurnCount,
					Layer:       1,
					Kind:        "error",
					SummaryText: qerr.Error(),
					CreatedAt:   nowUnix,
				}); eerr != nil {
					s.reportErr(eerr)
				}
				return
			}
		}
	}

	nowUnix := s.clock.Now().Unix()
	var (
		prevState        string
		dbTurn           int
		curMode          string
		curProfileID     string
		curEngineID      string
		curModelID       string
		headID           string
		headContent      string
		headHashesJSON   string
		headHashes       []string
		evSummary        string
		evSeq            int64
		payloadStr       string
		newTurn          int
		readOnlyBlockErr error
		dispatched       bool
	)
	func() {
		s.profilesMu.RLock()
		defer s.profilesMu.RUnlock()

		tx, err := s.store.Writer().BeginTx(ctx, nil)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				s.reportErr(err)
			}
			return
		}
		committed := false
		defer func() {
			if !committed {
				if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
					s.reportErr(rerr)
				}
			}
		}()

		if qerr := tx.QueryRowContext(ctx,
			`SELECT attention_state, turn_count, mode, behavior_profile_id, engine_id, model_id FROM sessions WHERE id = ?;`, sessionID,
		).Scan(&prevState, &dbTurn, &curMode, &curProfileID, &curEngineID, &curModelID); qerr != nil {
			if !errors.Is(qerr, sql.ErrNoRows) && !errors.Is(qerr, context.Canceled) {
				s.reportErr(qerr)
			}
			return
		}
		if prevState != "idle" && prevState != "errored" && prevState != "handoff" {
			return
		}

		if qerr := tx.QueryRowContext(ctx,
			`SELECT id, content, attachment_hashes FROM prompt_queue WHERE session_id = ? ORDER BY position ASC, created_at ASC LIMIT 1;`,
			sessionID,
		).Scan(&headID, &headContent, &headHashesJSON); qerr != nil {
			if !errors.Is(qerr, sql.ErrNoRows) && !errors.Is(qerr, context.Canceled) {
				s.reportErr(qerr)
			}
			return
		}
		if rerr := s.checkReadOnlyActModeRLocked(curMode, curProfileID, curEngineID, curModelID); rerr != nil {
			readOnlyBlockErr = rerr
			return
		}
		delRes, derr := tx.ExecContext(ctx,
			`DELETE FROM prompt_queue WHERE id = ? AND session_id = ?;`,
			headID, sessionID,
		)
		if derr != nil {
			s.reportErr(derr)
			return
		}
		delN, aerr := delRes.RowsAffected()
		if aerr != nil || delN == 0 {
			if aerr != nil {
				s.reportErr(aerr)
			}
			return
		}

		newTurn = dbTurn + 1
		updRes, uerr := tx.ExecContext(ctx, `
			UPDATE sessions
			SET attention_state = 'running', attention_summary = NULL, turn_count = ?, updated_at = ?
			WHERE id = ? AND attention_state = ? AND turn_count = ?;`,
			newTurn, nowUnix, sessionID, prevState, dbTurn,
		)
		if uerr != nil {
			s.reportErr(uerr)
			return
		}
		updN, aerr2 := updRes.RowsAffected()
		if aerr2 != nil || updN == 0 {
			if aerr2 != nil {
				s.reportErr(aerr2)
			}
			return
		}
		if prevState == "handoff" {
			if _, herr := tx.ExecContext(ctx,
				`UPDATE handoff_cards SET status = 'expired', resolved_at = ? WHERE session_id = ? AND status = 'pending';`,
				nowUnix, sessionID,
			); herr != nil {
				s.reportErr(herr)
				return
			}
		}

		if headHashesJSON != "" && headHashesJSON != "[]" {
			if jerr := json.Unmarshal([]byte(headHashesJSON), &headHashes); jerr != nil {
				headHashes = nil
			}
		}
		payloadJSON, payloadBlob := s.buildDequeuedUserMessagePayload(headID, headHashes)
		evSummary = procutil.TruncateUTF8Bytes(headContent, db.MaxEventSummaryBytes)
		var eerr error
		evSeq, eerr = s.store.InsertEventTx(ctx, tx, db.EventRecord{
			SessionID:         sessionID,
			TurnSeq:           newTurn,
			Layer:             1,
			Kind:              "user_message",
			SummaryText:       evSummary,
			PayloadJSON:       payloadJSON,
			PayloadBlobSHA256: payloadBlob,
			CreatedAt:         nowUnix,
		})
		if eerr != nil {
			s.reportErr(eerr)
			return
		}
		if cerr := tx.Commit(); cerr != nil {
			s.reportErr(cerr)
			return
		}
		committed = true
		if payloadJSON != nil {
			payloadStr = *payloadJSON
		}
		dispatched = true
	}()
	if readOnlyBlockErr != nil {
		summary := procutil.TruncateUTF8Bytes(readOnlyBlockErr.Error(), 512)
		updRes, uerr := s.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'errored', attention_summary = ?, updated_at = ? WHERE id = ? AND attention_state IN ('idle', 'errored', 'handoff');`,
			summary, nowUnix, sessionID,
		)
		if uerr != nil {
			s.reportErr(uerr)
		} else if updated, aerr := updRes.RowsAffected(); aerr != nil {
			s.reportErr(aerr)
		} else if updated > 0 {
			s.publishSessionUpdated(sessionID, "turn_errored", nowUnix)
		}
		if _, eerr := s.recordAndPublishEvent(context.Background(), db.EventRecord{
			SessionID:   sessionID,
			TurnSeq:     dbTurn,
			Layer:       1,
			Kind:        "error",
			SummaryText: readOnlyBlockErr.Error(),
			CreatedAt:   nowUnix,
		}); eerr != nil {
			s.reportErr(eerr)
		}
		return
	}
	if !dispatched {
		return
	}
	s.bus.Publish(notifyEventFromRecord(evSeq, sessionID, newTurn, 1, "user_message", evSummary, payloadStr, nowUnix))
	s.publishSessionUpdated(sessionID, "turn_running", nowUnix)
	if prevState == "handoff" {
		if _, rerr := s.resolveOutbox(ctx, "session:"+sessionID); rerr != nil {
			s.reportErr(rerr)
		}
	}
	curRow.TurnCount = newTurn
	curRow.AttentionState = "running"
	curRow.AttentionSummary = nil
	curRow.Mode = curMode
	curRow.BehaviorProfileID = curProfileID
	curRow.EngineID = curEngineID
	curRow.ModelID = curModelID
	s.dispatchTurnAsync(curRow, headContent, headHashes)
	s.maybeScheduleAutoTitle(curRow, newTurn)
}

func (s *Server) publishQueueUpdated(sessionID, action, queueID string, nowUnix int64) {
	if s.bus == nil {
		return
	}
	payloadBytes, err := json.Marshal(map[string]any{
		"action":   action,
		"queue_id": queueID,
	})
	if err != nil {
		s.reportErr(err)
		return
	}
	s.bus.Publish(notifyEventFromRecord(0, sessionID, 0, 1, "queue_updated", "Prompt queue updated.", string(payloadBytes), nowUnix))
}

func (s *Server) enqueuePrompt(ctx context.Context, sessionID, mode, content string, hashes []string, nowUnix int64) (string, error) {
	qid := ulid.Make().String()
	if err := s.store.InsertPromptQueueItem(ctx, db.PromptQueueRecord{
		ID:               qid,
		SessionID:        sessionID,
		Mode:             mode,
		Content:          content,
		AttachmentHashes: hashes,
		CreatedAt:        nowUnix,
	}); err != nil {
		return "", err
	}
	s.publishQueueUpdated(sessionID, "enqueued", qid, nowUnix)
	return qid, nil
}

func (s *Server) handleDeletePromptQueueItem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	queueID := strings.TrimSpace(r.PathValue("queue_id"))
	if queueID == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "queue_id is required")
		return
	}
	if _, ok := s.requireSession(ctx, w, id); !ok {
		return
	}
	res, err := s.store.Writer().ExecContext(ctx,
		`DELETE FROM prompt_queue WHERE id = ? AND session_id = ?;`,
		queueID, id,
	)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	n, aerr := res.RowsAffected()
	if aerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", aerr.Error())
		return
	}
	if n == 0 {
		writeJSONError(w, http.StatusNotFound, "not_found", "queued prompt not found")
		return
	}
	s.publishQueueUpdated(id, "deleted", queueID, s.clock.Now().Unix())
	s.writeJSON(w, http.StatusOK, map[string]any{
		"deleted":    true,
		"session_id": id,
		"queue_id":   queueID,
	})
}

func (s *Server) peekNextPromptItem(ctx context.Context, sessionID string) (id string, item acp.QueuedPrompt, ok bool, err error) {
	var content, hashesJSON string
	qerr := s.store.Reader().QueryRowContext(ctx,
		`SELECT id, content, attachment_hashes FROM prompt_queue WHERE session_id = ? ORDER BY position ASC, created_at ASC LIMIT 1;`,
		sessionID,
	).Scan(&id, &content, &hashesJSON)
	if errors.Is(qerr, sql.ErrNoRows) {
		return "", acp.QueuedPrompt{}, false, nil
	}
	if qerr != nil {
		return "", acp.QueuedPrompt{}, false, qerr
	}
	var hashes []string
	if hashesJSON != "" && hashesJSON != "[]" {
		if jerr := json.Unmarshal([]byte(hashesJSON), &hashes); jerr != nil {
			hashes = nil
		}
	}
	return id, acp.QueuedPrompt{Content: content, AttachmentHashes: hashes}, true, nil
}

func (s *Server) markSessionErrored(sessionID, summary string) {
	summary = procutil.TruncateUTF8Bytes(summary, 512)
	nowUnix := s.clock.Now().Unix()
	updRes, uerr := s.store.Writer().ExecContext(context.Background(),
		`UPDATE sessions SET attention_state = 'errored', attention_summary = ?, acp_session_ref = NULL, frozen_prefix_sha256 = NULL, updated_at = ? WHERE id = ? AND attention_state IN ('running', 'waiting_exec', 'errored');`,
		summary, nowUnix, sessionID,
	)
	if uerr != nil {
		s.reportErr(uerr)
		return
	}
	updated, aerr := updRes.RowsAffected()
	if aerr != nil {
		s.reportErr(aerr)
		return
	}
	if updated > 0 {
		s.publishSessionUpdated(sessionID, "turn_errored", nowUnix)
	}
}

func (s *Server) buildAttachmentPromptInputs(ctx context.Context, hashes []string) (images []acp.PromptContentBlock, textNotes []string) {
	if len(hashes) == 0 {
		return nil, nil
	}
	const maxInlineTextBytes = 32 * 1024
	for _, rawHash := range hashes {
		sha, herr := blobs.NormalizeSHA256Hex(rawHash)
		if herr != nil {
			s.reportErr(herr)
			continue
		}
		storedMIME, data, err := s.readAttachmentBlob(ctx, sha)
		if err != nil {
			s.reportErr(fmt.Errorf("server: read attachment %s: %w", sha, err))
			textNotes = append(textNotes, fmt.Sprintf("[Attachment cas:sha256:%s unavailable: %v]", sha, err))
			continue
		}
		normMIME := normalizeUploadMIME(storedMIME)
		if normMIME == "" {
			normMIME = "application/octet-stream"
		}
		switch normMIME {
		case "image/png", "image/jpeg", "image/webp", "image/gif":
			images = append(images, acp.PromptContentBlock{
				Type:     "image",
				Data:     base64.StdEncoding.EncodeToString(data),
				MIMEType: normMIME,
			})
		default:
			if (strings.HasPrefix(normMIME, "text/") || normMIME == "application/json") && utf8.Valid(data) {
				body := procutil.TruncateUTF8Bytes(string(data), maxInlineTextBytes)
				textNotes = append(textNotes, fmt.Sprintf("[Attached %s cas:sha256:%s (%d bytes)]\n%s", normMIME, sha, len(data), body))
			} else {
				textNotes = append(textNotes, fmt.Sprintf("[Attached file: cas:sha256:%s mime=%s bytes=%d]", sha, normMIME, len(data)))
			}
		}
	}
	return images, textNotes
}

func (s *Server) buildReanchorVars(ctx context.Context, row sessionRow) map[string]string {
	remaining := 3 - row.ConsecutiveGateFailures
	if remaining < 0 {
		remaining = 0
	}
	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		projMap = nil
	}
	var monograms []string
	seenMono := make(map[string]bool)
	addMono := func(pid string) {
		pid = strings.TrimSpace(pid)
		if pid == "" {
			return
		}
		mono := pid
		if pv, ok := projMap[pid]; ok && strings.TrimSpace(pv.Monogram) != "" {
			mono = strings.TrimSpace(pv.Monogram)
		} else if pc, ok := s.projectConfigByID(pid); ok && strings.TrimSpace(pc.Monogram) != "" {
			mono = strings.TrimSpace(pc.Monogram)
		}
		if !seenMono[mono] {
			seenMono[mono] = true
			monograms = append(monograms, mono)
		}
	}
	if row.PrimaryProjectID != nil && strings.TrimSpace(*row.PrimaryProjectID) != "" {
		addMono(*row.PrimaryProjectID)
	} else {
		seenMono["GN"] = true
		monograms = append(monograms, "GN")
	}
	if row.LinkedProjectIDs != "" && row.LinkedProjectIDs != "[]" {
		var linkedIDs []string
		if jerr := json.Unmarshal([]byte(row.LinkedProjectIDs), &linkedIDs); jerr == nil {
			for _, lid := range linkedIDs {
				addMono(lid)
			}
		}
	}

	targetPaths := "none"
	var changedFiles string
	if qerr := s.store.Reader().QueryRowContext(ctx,
		`SELECT changed_files_text FROM checkpoints WHERE session_id = ? AND changed_files_text != '' ORDER BY turn_seq DESC LIMIT 1;`,
		row.ID,
	).Scan(&changedFiles); qerr == nil && strings.TrimSpace(changedFiles) != "" {
		var files []string
		for _, ln := range strings.Split(strings.ReplaceAll(changedFiles, "\r\n", "\n"), "\n") {
			if f := strings.TrimSpace(ln); f != "" {
				files = append(files, f)
			}
		}
		if len(files) > 0 {
			targetPaths = strings.Join(files, ", ")
		}
	} else if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		s.reportErr(qerr)
	}

	gateNames := loadRepoGateNames(row.WorktreePath)
	if gateNames == "none" && row.PrimaryProjectID != nil && strings.TrimSpace(*row.PrimaryProjectID) != "" {
		if pv, ok := projMap[*row.PrimaryProjectID]; ok && pv.RootPath != "" && pv.RootPath != row.WorktreePath {
			gateNames = loadRepoGateNames(pv.RootPath)
		} else if pc, ok := s.projectConfigByID(*row.PrimaryProjectID); ok && pc.RootPath != "" && pc.RootPath != row.WorktreePath {
			gateNames = loadRepoGateNames(pc.RootPath)
		}
	}

	wt := strings.TrimSpace(row.WorktreePath)
	if wt == "" {
		wt = "none"
	}
	return map[string]string{
		"project_monograms": strings.Join(monograms, ", "),
		"worktree_path":     wt,
		"target_paths":      targetPaths,
		"gate_names":        gateNames,
		"remaining_strikes": strconv.Itoa(remaining),
	}
}

func loadRepoGateNames(repoRoot string) string {
	repoRoot = strings.TrimSpace(repoRoot)
	if repoRoot == "" {
		return "none"
	}
	pt := filepath.Join(repoRoot, ".ace", "project.toml")
	if _, serr := os.Stat(pt); serr != nil {
		return "none"
	}
	rcfg, err := config.LoadProjectRepoConfig(pt)
	if err != nil || len(rcfg.Gates) == 0 {
		return "none"
	}
	names := make([]string, 0, len(rcfg.Gates))
	for _, g := range rcfg.Gates {
		if n := strings.TrimSpace(g.Name); n != "" {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// loadReplayContext returns the latest compaction checkpoint summary plus the replay
// history strictly after that boundary and before beforeTurn. Callers that only need the
// turn records delegate to this via loadReplayHistory.
func (s *Server) loadReplayContext(ctx context.Context, sessionID string, beforeTurn int) (string, []acp.TurnRecord) {
	if beforeTurn <= 1 || s.store == nil {
		return "", nil
	}
	lastCompactedTurn, summary, found, cErr := s.loadLatestCompactionCheckpoint(ctx, sessionID, beforeTurn, false)
	if cErr != nil {
		s.reportErr(cErr)
		return "", s.loadReplayHistoryFromEvents(ctx, sessionID, 0, beforeTurn)
	}
	if !found {
		summary = ""
		lastCompactedTurn = 0
	}
	return summary, s.loadReplayHistoryFromEvents(ctx, sessionID, lastCompactedTurn, beforeTurn)
}

func (s *Server) loadReplayHistory(ctx context.Context, sessionID string, beforeTurn int) []acp.TurnRecord {
	_, history := s.loadReplayContext(ctx, sessionID, beforeTurn)
	return history
}

func (s *Server) loadReplayHistoryFromEvents(ctx context.Context, sessionID string, afterTurn, beforeTurn int) []acp.TurnRecord {
	if beforeTurn <= 1 || s.store == nil {
		return nil
	}
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT turn_seq, kind, summary_text, payload_json, payload_blob_sha256
		FROM events
		WHERE session_id = ? AND turn_seq > ? AND turn_seq < ? AND kind IN ('user_message', 'user_steer', 'handoff_reply', 'probe_result', 'assistant_message')
		ORDER BY turn_seq ASC, seq ASC;`,
		sessionID, afterTurn, beforeTurn,
	)
	if err != nil {
		s.reportErr(err)
		return nil
	}
	type replayRow struct {
		turnSeq        int
		kind           string
		summary        string
		payloadJSON    *string
		payloadBlobSHA *string
	}
	var scanned []replayRow
	for rows.Next() {
		var r replayRow
		var payloadJSON, payloadBlobSHA sql.NullString
		if serr := rows.Scan(&r.turnSeq, &r.kind, &r.summary, &payloadJSON, &payloadBlobSHA); serr != nil {
			s.reportErr(errors.Join(serr, rows.Close()))
			return nil
		}
		r.payloadJSON = nullStrPtr(payloadJSON)
		r.payloadBlobSHA = nullStrPtr(payloadBlobSHA)
		scanned = append(scanned, r)
	}
	if rerr := rows.Err(); rerr != nil {
		s.reportErr(errors.Join(rerr, rows.Close()))
		return nil
	}
	if cerr := rows.Close(); cerr != nil {
		s.reportErr(cerr)
	}
	var records []acp.TurnRecord
	idxByTurn := make(map[int]int)
	for _, r := range scanned {
		idx, exists := idxByTurn[r.turnSeq]
		if !exists {
			idx = len(records)
			idxByTurn[r.turnSeq] = idx
			records = append(records, acp.TurnRecord{TurnSeq: r.turnSeq})
		}
		switch r.kind {
		case "user_message", "user_steer", "handoff_reply", "probe_result":
			if records[idx].UserPrompt == "" {
				records[idx].UserPrompt = r.summary
			} else {
				records[idx].UserPrompt += "\n" + r.summary
			}
		case "assistant_message":
			text := s.hydrateAssistantText(ctx, r.summary, r.payloadJSON, r.payloadBlobSHA)
			if records[idx].Assistant == "" {
				records[idx].Assistant = text
			} else {
				records[idx].Assistant += "\n" + text
			}
		}
	}
	for i := range records {
		if strings.TrimSpace(records[i].UserPrompt) != "" && strings.TrimSpace(records[i].Assistant) == "" {
			records[i].Assistant = "[Turn stopped/canceled before response]"
		}
	}
	return records
}

// estimateContextPctFromEventBytes estimates context occupancy for engines that never
// report token usage: persisted event bytes strictly after lastCompactedTurn (plus the
// latest compaction summary) divided by 4 tokens per byte against the profile window.
// Text is measured in exact UTF-8 bytes (LENGTH(CAST(... AS BLOB))) so multibyte prose is
// not undercounted. Spilled >16 KiB assistant/tool payloads are counted once via
// MAX(summary_text preview, CAS text byte_size) or MAX(summary_text, payload_json), and
// binary user attachments (non-text/* MIME) are excluded so images/PDFs never trigger
// false 100% compaction. It returns 0 when the profile declares no context_window_tokens.
func (s *Server) estimateContextPctFromEventBytes(ctx context.Context, sessionID string, lastCompactedTurn, windowTokens int, compactionSummary string) int {
	if windowTokens <= 0 || s.store == nil {
		return 0
	}
	var eventBytes int64
	if qerr := s.store.Reader().QueryRowContext(ctx, `
		SELECT COALESCE(SUM(
			CASE
				WHEN e.kind IN ('assistant_message', 'tool_group', 'tool_result', 'tool_output')
				     AND e.payload_blob_sha256 IS NOT NULL AND e.payload_blob_sha256 != ''
				     AND a.byte_size IS NOT NULL AND a.mime_type LIKE 'text/%'
				  THEN MAX(LENGTH(CAST(e.summary_text AS BLOB)), a.byte_size)
				     + CASE WHEN e.payload_json IS NOT NULL THEN LENGTH(CAST(e.payload_json AS BLOB)) ELSE 0 END
				WHEN e.kind = 'assistant_message'
				     AND e.payload_json IS NOT NULL AND INSTR(e.payload_json, '"full_text"') > 0
				  THEN MAX(LENGTH(CAST(e.summary_text AS BLOB)), LENGTH(CAST(e.payload_json AS BLOB)))
				ELSE LENGTH(CAST(e.summary_text AS BLOB))
				     + CASE WHEN e.kind IN ('assistant_message', 'tool_group', 'tool_result', 'tool_output') AND e.payload_json IS NOT NULL
				            THEN LENGTH(CAST(e.payload_json AS BLOB)) ELSE 0 END
			END
		), 0)
		FROM events e
		LEFT JOIN attachments a ON a.sha256 = e.payload_blob_sha256
		WHERE e.session_id = ?
		  AND e.turn_seq > ?
		  AND e.kind IN ('user_message', 'user_steer', 'handoff_reply', 'probe_result', 'assistant_message', 'tool_group', 'tool_result', 'tool_output');`,
		sessionID, lastCompactedTurn,
	).Scan(&eventBytes); qerr != nil {
		s.reportErr(qerr)
		return 0
	}
	totalBytes := eventBytes + int64(len(compactionSummary))
	if totalBytes <= 0 {
		return 0
	}
	pct := int(((totalBytes+3)/4)*100) / windowTokens
	if pct < 1 {
		return 1
	}
	if pct > 100 {
		return 100
	}
	return pct
}

func (s *Server) loadHandoffInitialDeltas(ctx context.Context, sessionID string) []string {
	if s.store == nil {
		return nil
	}
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT summary_text
		FROM events
		WHERE session_id = ? AND turn_seq = 0 AND kind = 'state_delta'
		ORDER BY seq ASC;`,
		sessionID,
	)
	if err != nil {
		s.reportErr(err)
		return nil
	}
	var deltas []string
	for rows.Next() {
		var summary string
		if serr := rows.Scan(&summary); serr != nil {
			s.reportErr(errors.Join(serr, rows.Close()))
			return nil
		}
		if trimmed := strings.TrimSpace(summary); trimmed != "" {
			deltas = append(deltas, trimmed)
		}
	}
	if rerr := rows.Err(); rerr != nil {
		s.reportErr(errors.Join(rerr, rows.Close()))
		return nil
	}
	if cerr := rows.Close(); cerr != nil {
		s.reportErr(cerr)
	}
	return deltas
}

func isFlowWorkerSession(row sessionRow) bool {
	return row.Source == "flow" || (row.FlowNodeID != nil && strings.TrimSpace(*row.FlowNodeID) != "")
}

func isInteractiveSession(row sessionRow) bool {
	return !isFlowWorkerSession(row) && (row.Source == "web" || row.Source == "handoff")
}

func shouldApplyAgentLanguage(row sessionRow) bool {
	return isInteractiveSession(row) || isSideSessionRow(row) || (!isFlowWorkerSession(row) && row.Source == "incident")
}

func isEphemeralSessionID(sessionID string) bool {
	sid := strings.TrimSpace(sessionID)
	for _, pref := range []string{"rev-", "sel-", "adj-", "arch-", "flow:", "swarm-", "auto-title-"} {
		if strings.HasPrefix(sid, pref) {
			return true
		}
	}
	return false
}

func formatSkillMacroParamsSummary(params []policy.MacroParamSpec) string {
	if len(params) == 0 {
		return ""
	}
	parts := make([]string, 0, len(params))
	for _, p := range params {
		name := strings.TrimSpace(p.Name)
		if name == "" {
			continue
		}
		kind := strings.TrimSpace(p.Kind)
		if kind != "" {
			parts = append(parts, name+":"+kind)
		} else {
			parts = append(parts, name)
		}
	}
	return strings.Join(parts, ", ")
}

func (s *Server) collectActiveSkillMacros(ctx context.Context, primaryProjectID, worktreePath string) []knowledge.SkillMacroSummary {
	pid := strings.TrimSpace(primaryProjectID)
	byName := make(map[string]knowledge.SkillMacroSummary)
	if pid != "" {
		for _, gm := range s.loadProjectGateMacros(ctx, pid, worktreePath) {
			if _, exists := byName[gm.Name]; exists {
				continue
			}
			byName[gm.Name] = knowledge.SkillMacroSummary{
				Name:        gm.Name,
				Description: gm.Description,
				Runner:      gm.Runner,
				ReadOnly:    gm.ReadOnly,
				Origin:      gm.Origin,
			}
		}
	}
	if s.store != nil {
		scopes := make([]string, 0, 2)
		if pid != "" {
			scopes = append(scopes, "project:"+pid)
		}
		scopes = append(scopes, "global")
		for _, sc := range scopes {
			rows, err := s.store.ListToolMacros(ctx, sc, "active")
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					s.reportErr(err)
				}
				continue
			}
			for _, m := range rows {
				if _, exists := byName[m.Name]; exists {
					continue
				}
				byName[m.Name] = knowledge.SkillMacroSummary{
					Name:          m.Name,
					Description:   m.Description,
					Runner:        m.Runner,
					ReadOnly:      m.ReadOnly,
					Origin:        s.lookupOpsMacroOrigin(ctx, m.ID),
					ParamsSummary: formatSkillMacroParamsSummary(parseOpsMacroParams(m.ParamsSchemaJSON)),
				}
			}
		}
	}
	if len(byName) == 0 {
		return nil
	}
	out := make([]knowledge.SkillMacroSummary, 0, len(byName))
	for _, m := range byName {
		out = append(out, m)
	}
	return out
}

func (s *Server) stageSessionSkills(ctx context.Context, row sessionRow) (addDir, skillsMountDir string) {
	if strings.TrimSpace(s.cfg.RuntimeDir) == "" || strings.TrimSpace(row.ID) == "" {
		return "", ""
	}
	var skillsRelDir string
	if spec, ok := s.bundle.Engines.Engines[strings.TrimSpace(row.EngineID)]; ok {
		skillsRelDir = spec.EffectiveACPDialect().SkillsRelDir
	}
	addDir, skillsMountDir = acp.SessionSkillsAddDirForDialect(s.cfg.RuntimeDir, row.ID, skillsRelDir)
	if addDir == "" || skillsMountDir == "" {
		return "", ""
	}
	var primaryProjectID string
	if row.PrimaryProjectID != nil {
		primaryProjectID = strings.TrimSpace(*row.PrimaryProjectID)
	}
	macros := s.collectActiveSkillMacros(ctx, primaryProjectID, row.WorktreePath)
	_, warns, err := knowledge.StageDriverSkillsDirBestEffort(skillsMountDir, s.cfg.KnowledgeDir, s.cfg.VendorSkillsDir, primaryProjectID, macros)
	for _, w := range warns {
		s.reportErr(w)
	}
	if err != nil {
		s.reportErr(err)
		return "", ""
	}
	s.trackStagedSkillsDir(row.ID, addDir)
	return addDir, skillsMountDir
}

func (s *Server) buildACPSessionConfig(row sessionRow, engSpec config.EngineSpec, prof config.ModelBehaviorProfile, pctx policy.SessionContext, ipcToken, skillsAddDir string, interactive bool) acp.SessionConfig {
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
	var acpRef string
	if row.ACPSessionRef != nil {
		acpRef = strings.TrimSpace(*row.ACPSessionRef)
	}
	var primaryProjectID string
	if row.PrimaryProjectID != nil {
		primaryProjectID = strings.TrimSpace(*row.PrimaryProjectID)
	}
	loaded, err := knowledge.LoadSessionKnowledgeForProject(s.cfg.KnowledgeDir, s.configDir, row.WorktreePath, primaryProjectID, s.knowledgeLoadOptions())
	if err != nil {
		s.reportErr(err)
		loaded = knowledge.LoadedKnowledge{}
	}
	var agentLang, uiLang string
	if shouldApplyAgentLanguage(row) {
		curSettings, _ := s.CurrentSettings()
		agentLang = curSettings.AgentLanguage
		uiLang = curSettings.UILanguage
	}
	isSide := isSideSessionRow(row)
	var parentID string
	var sideVisibility *mcp.ToolVisibilityContext
	staticPrefix := knowledge.BuildKnowledgeStaticPrefix(prof.PromptOverlay.StaticPrefixAddendum, loaded, interactive)
	var sessionFallbacks []acp.FallbackCandidate
	if isSide {
		row.Mode = "ask_plan"
		row.UnattendedMode = false
		prof.EditStrategy.Mode = "read_only"
		prof.EditStrategy.MaxSingleEditLines = 0
		prof.EditStrategy.BlockShellFileMutation = true
		pctx.Mode = "ask_plan"
		pctx.EditStrategyMode = "read_only"
		pctx.BlockShellFileMutation = true
		var parentRow sessionRow
		if row.ParentSessionID != nil {
			parentID = strings.TrimSpace(*row.ParentSessionID)
			if parentID != "" {
				if pr, perr := s.loadSessionRow(context.Background(), parentID); perr == nil {
					parentRow = pr
				} else {
					parentRow = sessionRow{ID: parentID}
				}
			}
		}
		sidePrompt := s.buildSideSessionSystemPrompt(context.Background(), row, parentRow)
		if staticPrefix == "" {
			staticPrefix = sidePrompt
		} else {
			staticPrefix = staticPrefix + "\n\n" + sidePrompt
		}
		if slotRes, ok := s.EffectiveFeatureSlot(config.FeatureSlotSideSession); ok && !slotRes.NoFallback {
			sessionFallbacks = s.buildFeatureFallbackCandidates(slotRes, row.EngineID, row.ModelID, row.Effort, loaded, false, true, false)
		}
		sideVisibility = &mcp.ToolVisibilityContext{
			Profile:         prof,
			IsSideSession:   true,
			ParentSessionID: parentID,
		}
	} else if slot := featureSlotForSessionRole(row.RoleID); slot != "" {
		if slotRes, ok := s.EffectiveFeatureSlot(slot); ok && !slotRes.NoFallback {
			sessionFallbacks = s.buildFeatureFallbackCandidates(slotRes, row.EngineID, row.ModelID, row.Effort, loaded, interactive, false, false)
		}
	}
	if !isSide {
		// Top-level non-worker sessions using a standard/orchestrator tool preset get the
		// canonical threshold-driven routing instructions in the frozen Layer A prefix.
		staticPrefix = acp.ComposeTopLevelFrozenPrefix(staticPrefix, prof)
	}
	// Side sessions get their own dedicated acp_stdio subprocess lane; interactive
	// sessions keep the zero value (default lane).
	subprocessLane := acp.SubprocessLaneSideSession
	if !isSide {
		subprocessLane = ""
	}
	return acp.SessionConfig{
		SessionID:       row.ID,
		SubprocessLane:  subprocessLane,
		EngineID:        row.EngineID,
		EngineSpec:      engSpec,
		ModelID:         row.ModelID,
		Effort:          row.Effort,
		RoleID:          config.RoleID(row.RoleID),
		Profile:         prof,
		WorktreePath:    row.WorktreePath,
		ACPSessionRef:   acpRef,
		StaticPrefix:    staticPrefix,
		KnowledgeRules:  loaded.PathGatedRules,
		AgentLanguage:   agentLang,
		UILanguage:      uiLang,
		ACECommand:      aceBin,
		HookBinary:      aceBin,
		IPCSock:         ipcSock,
		IPCToken:        ipcToken,
		RuntimeDir:      s.cfg.RuntimeDir,
		SkillsAddDir:    skillsAddDir,
		KnowledgeDir:    s.cfg.KnowledgeDir,
		VendorSkillsDir: s.cfg.VendorSkillsDir,
		Mode:            row.Mode,
		UnattendedMode:  row.UnattendedMode,
		Visibility:      sideVisibility,
		PolicyContext:   pctx,
		Callbacks:       callbacks,
		Fallbacks:       sessionFallbacks,
	}
}

func featureSlotForSessionRole(roleID string) string {
	switch config.RoleID(strings.TrimSpace(roleID)) {
	case config.RoleArchitect:
		return config.FeatureSlotArchitect
	case config.RoleImplementer, "":
		return config.FeatureSlotChat
	default:
		return ""
	}
}

type dequeueTurnOutcome int

const (
	dequeueOutcomeOK dequeueTurnOutcome = iota
	dequeueOutcomeLostOwnership
	dequeueOutcomeItemMissing
)

func (s *Server) dequeueAndAdvanceTurnTx(
	turnCtx context.Context,
	sessionID string,
	expectedTurn, nextTurn int,
	queueID, summary string,
	payloadJSON, payloadBlob *string,
	nowUnix int64,
) (evSeq int64, outcome dequeueTurnOutcome, retErr error) {
	tx, err := s.store.Writer().BeginTx(context.Background(), nil)
	if err != nil {
		return 0, dequeueOutcomeLostOwnership, err
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, rerr)
			}
		}
	}()
	if turnCtx.Err() != nil {
		return 0, dequeueOutcomeLostOwnership, nil
	}
	updRes, uerr := tx.ExecContext(context.Background(),
		`UPDATE sessions SET turn_count = ?, updated_at = ? WHERE id = ? AND attention_state = 'running' AND turn_count = ?;`,
		nextTurn, nowUnix, sessionID, expectedTurn,
	)
	if uerr != nil {
		return 0, dequeueOutcomeLostOwnership, uerr
	}
	updN, aerr := updRes.RowsAffected()
	if aerr != nil {
		return 0, dequeueOutcomeLostOwnership, aerr
	}
	if updN == 0 {
		return 0, dequeueOutcomeLostOwnership, nil
	}
	delRes, derr := tx.ExecContext(context.Background(),
		`DELETE FROM prompt_queue WHERE id = ? AND session_id = ?;`,
		queueID, sessionID,
	)
	if derr != nil {
		return 0, dequeueOutcomeLostOwnership, derr
	}
	delN, aerr2 := delRes.RowsAffected()
	if aerr2 != nil {
		return 0, dequeueOutcomeLostOwnership, aerr2
	}
	if delN == 0 {
		return 0, dequeueOutcomeItemMissing, nil
	}
	seq, eerr := s.store.InsertEventTx(context.Background(), tx, db.EventRecord{
		SessionID:         sessionID,
		TurnSeq:           nextTurn,
		Layer:             1,
		Kind:              "user_message",
		SummaryText:       summary,
		PayloadJSON:       payloadJSON,
		PayloadBlobSHA256: payloadBlob,
		CreatedAt:         nowUnix,
	})
	if eerr != nil {
		return 0, dequeueOutcomeLostOwnership, eerr
	}
	if cerr := tx.Commit(); cerr != nil {
		return 0, dequeueOutcomeLostOwnership, cerr
	}
	committed = true
	return seq, dequeueOutcomeOK, nil
}

func (s *Server) prepareAssistantMessagePersistence(assistantText string, tracePayloadJSON *string, nowUnix int64) (summary string, payloadJSON *string, blobSHA *string) {
	summary = procutil.TruncateUTF8Bytes(assistantText, db.MaxEventSummaryBytes)
	payloadJSON = tracePayloadJSON
	if len(assistantText) <= db.MaxEventSummaryBytes {
		return summary, payloadJSON, nil
	}
	// B9: Spill >16 KiB assistant prose to CAS when available, or preserve full text in payload_json.
	if s.blobs != nil {
		rec, perr := s.blobs.PutBytes(context.Background(), []byte(assistantText), "text/plain")
		if perr != nil {
			s.reportErr(perr)
		} else if rerr := s.store.RecordAttachment(context.Background(), rec, nowUnix); rerr != nil {
			s.reportErr(rerr)
		} else {
			sha := rec.SHA256
			blobSHA = &sha
		}
	}
	if blobSHA == nil {
		merged := make(map[string]any)
		if payloadJSON != nil && strings.TrimSpace(*payloadJSON) != "" {
			if jerr := json.Unmarshal([]byte(*payloadJSON), &merged); jerr != nil {
				s.reportErr(jerr)
				merged = make(map[string]any)
			}
		}
		merged["full_text"] = assistantText
		if b, merr := json.Marshal(merged); merr != nil {
			s.reportErr(merr)
		} else {
			pj := string(b)
			payloadJSON = &pj
		}
	}
	return summary, payloadJSON, blobSHA
}

func (s *Server) buildDequeuedUserMessagePayload(queueID string, hashes []string) (payloadJSON *string, payloadBlob *string) {
	payload := make(map[string]any, 2)
	if qid := strings.TrimSpace(queueID); qid != "" {
		payload["queue_id"] = qid
	}
	if len(hashes) > 0 {
		pb := hashes[0]
		payloadBlob = &pb
		payload["attachment_hashes"] = hashes
	}
	if len(payload) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(payload)
	if err != nil {
		s.reportErr(err)
		return nil, payloadBlob
	}
	pj := string(b)
	return &pj, payloadBlob
}

func (s *Server) ensureProjectlessScratchDir(row sessionRow) error {
	if row.PrimaryProjectID != nil && strings.TrimSpace(*row.PrimaryProjectID) != "" {
		return nil
	}
	wt := strings.TrimSpace(row.WorktreePath)
	if wt == "" {
		return nil
	}
	if filepath.Clean(wt) != filepath.Clean(s.scratchDirForSession(row.ID)) {
		return nil
	}
	if err := os.MkdirAll(filepath.Clean(wt), 0o700); err != nil {
		return fmt.Errorf("server: ensure scratch directory %s for session %s: %w", wt, row.ID, err)
	}
	return nil
}

var preSpawnTurnHook atomic.Pointer[func(sessionID string)]

func (s *Server) dispatchTurnAsync(row sessionRow, prompt string, attachmentHashes []string) {
	s.coordinator().CancelAutoCompact(row.ID)
	turnCtx, dispatch := s.registerActiveDispatch(row.ID)
	spawned := false
	finishedPreSpawn := false
	defer func() {
		if !spawned && !finishedPreSpawn {
			s.finishActiveDispatch(row.ID, dispatch)
		}
	}()
	if hook := preSpawnTurnHook.Load(); hook != nil && *hook != nil {
		(*hook)(row.ID)
	}
	if turnCtx.Err() != nil {
		s.finishActiveDispatch(row.ID, dispatch)
		finishedPreSpawn = true
		if s.bgCtx.Err() == nil && !dispatch.stoppedByCaller.Load() && !s.hasActiveDispatch(row.ID) {
			nowUnix := s.clock.Now().Unix()
			dbCtx, dbCancel := context.WithTimeout(context.Background(), 5*time.Second)
			res, uerr := s.execAttentionSQLWithRetry(dbCtx, func(c context.Context) (sql.Result, error) {
				return s.store.Writer().ExecContext(c,
					`UPDATE sessions SET attention_state = 'idle', updated_at = ? WHERE id = ? AND attention_state = 'running' AND turn_count = ?;`,
					nowUnix, row.ID, row.TurnCount,
				)
			})
			dbCancel()
			if uerr != nil {
				s.reportErr(uerr)
			} else if affected, aerr := res.RowsAffected(); aerr != nil {
				s.reportErr(aerr)
			} else if affected > 0 {
				s.publishSessionUpdated(row.ID, "turn_idle", nowUnix)
			}
		}
		return
	}

	failPreSpawn := func(cause error) {
		s.reportErr(cause)
		s.markSessionErrored(row.ID, cause.Error())
		nowUnix := s.clock.Now().Unix()
		if _, eerr := s.recordAndPublishEvent(context.Background(), db.EventRecord{
			SessionID:   row.ID,
			TurnSeq:     row.TurnCount,
			Layer:       1,
			Kind:        "error",
			SummaryText: cause.Error(),
			CreatedAt:   nowUnix,
		}); eerr != nil {
			s.reportErr(eerr)
			s.publishSessionUpdated(row.ID, "errored", nowUnix)
		}
	}

	engSpec, ok := s.bundle.Engines.Engines[row.EngineID]
	if !ok {
		failPreSpawn(fmt.Errorf("server: unknown engine %q for session %s", row.EngineID, row.ID))
		return
	}

	spawned = true
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		curRow := row
		curTurn := row.TurnCount
		curPrompt := prompt
		curHashes := append([]string(nil), attachmentHashes...)
		sessionRegistered := false
		turnCompletedNormally := false
		wasCanceledBeforeFinish := false
		resetRunningCanceled := func(nowUnix int64) bool {
			dbCtx, dbCancel := context.WithTimeout(context.Background(), 5*time.Second)
			res, uerr := s.execAttentionSQLWithRetry(dbCtx, func(c context.Context) (sql.Result, error) {
				return s.store.Writer().ExecContext(c,
					`UPDATE sessions SET attention_state = 'idle', acp_session_ref = NULL, frozen_prefix_sha256 = NULL, updated_at = ? WHERE id = ? AND attention_state = 'running' AND turn_count = ?;`,
					nowUnix, row.ID, curTurn,
				)
			})
			dbCancel()
			if uerr != nil {
				s.reportErr(uerr)
				return false
			}
			affected, aerr := res.RowsAffected()
			if aerr != nil {
				s.reportErr(aerr)
				return false
			}
			if affected > 0 {
				if _, eerr := s.recordAndPublishEvent(context.Background(), db.EventRecord{
					SessionID:   row.ID,
					TurnSeq:     curTurn,
					Layer:       1,
					Kind:        "state_delta",
					SummaryText: "Turn canceled; prompt_queue preserved.",
					CreatedAt:   nowUnix,
				}); eerr != nil {
					s.reportErr(eerr)
				}
				s.publishSessionUpdated(row.ID, "turn_idle", nowUnix)
				return true
			}
			return false
		}
		resetOrphanedWaitingExec := func(nowUnix int64, clearACPState, dismissFlows bool) bool {
			dbCtx, dbCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer dbCancel()
			var (
				curState string
				leaseID  string
			)
			if qerr := s.store.Reader().QueryRowContext(dbCtx,
				`SELECT attention_state, COALESCE(execution_lease_id, '') FROM sessions WHERE id = ? AND turn_count = ?;`,
				row.ID, curTurn,
			).Scan(&curState, &leaseID); qerr != nil {
				if !errors.Is(qerr, sql.ErrNoRows) {
					s.reportErr(qerr)
				}
				return false
			}
			if curState != "waiting_exec" {
				return false
			}
			if s.hasActiveSessionExec(row.ID, leaseID) {
				return false
			}
			updateSQL := `UPDATE sessions SET attention_state = 'idle', execution_lease_id = NULL, updated_at = ? WHERE id = ? AND attention_state = 'waiting_exec' AND turn_count = ? AND COALESCE(execution_lease_id, '') = ?;`
			if clearACPState {
				updateSQL = `UPDATE sessions SET attention_state = 'idle', execution_lease_id = NULL, acp_session_ref = NULL, frozen_prefix_sha256 = NULL, updated_at = ? WHERE id = ? AND attention_state = 'waiting_exec' AND turn_count = ? AND COALESCE(execution_lease_id, '') = ?;`
			}
			res, uerr := s.execAttentionSQLWithRetry(dbCtx, func(c context.Context) (sql.Result, error) {
				return s.store.Writer().ExecContext(c, updateSQL, nowUnix, row.ID, curTurn, leaseID)
			})
			if uerr != nil {
				s.reportErr(uerr)
				return false
			}
			affected, aerr := res.RowsAffected()
			if aerr != nil {
				s.reportErr(aerr)
				return false
			}
			if affected > 0 {
				if dismissFlows {
					s.autoDismissHandledSessionFlows(row.ID)
				}
				s.publishSessionUpdated(row.ID, "turn_idle", nowUnix)
				return true
			}
			return false
		}
		defer func() {
			// Runs after finishActiveDispatch (so isTurnActive is false) and before bgWG.Done()
			// to close the Dekker TOCTOU window where LocalExecutor observed isTurnActive == true
			// and transitioned waiting_exec -> running just before dispatchTurnAsync exited.
			if s.bgCtx.Err() != nil || dispatch.stoppedByCaller.Load() {
				return
			}
			nowUnix := s.clock.Now().Unix()
			if turnCompletedNormally {
				dbCtx, dbCancel := context.WithTimeout(context.Background(), 5*time.Second)
				res, uerr := s.execAttentionSQLWithRetry(dbCtx, func(c context.Context) (sql.Result, error) {
					return s.store.Writer().ExecContext(c,
						`UPDATE sessions SET attention_state = 'idle', updated_at = ? WHERE id = ? AND attention_state = 'running' AND turn_count = ?;`,
						nowUnix, row.ID, curTurn,
					)
				})
				dbCancel()
				if uerr != nil {
					s.reportErr(uerr)
					return
				}
				affected, aerr := res.RowsAffected()
				if aerr != nil {
					s.reportErr(aerr)
					return
				}
				recoveredToIdle := false
				if affected > 0 {
					recoveredToIdle = true
					// Fallback idle completion: dismiss handled flow failures before notifying
					// clients or draining the prompt queue, matching finishOrDequeueNextTurn.
					s.autoDismissHandledSessionFlows(row.ID)
					s.publishSessionUpdated(row.ID, "turn_idle", nowUnix)
				} else if resetOrphanedWaitingExec(nowUnix, false, true) {
					recoveredToIdle = true
				}
				if recoveredToIdle && !wasCanceledBeforeFinish && !s.fixtureMode && s.acp != nil && !s.IsDraining() {
					s.tryDrainPromptQueue(s.bgCtx, row.ID, false)
				}
				return
			}
			if !resetRunningCanceled(nowUnix) {
				resetOrphanedWaitingExec(nowUnix, true, false)
			}
		}()
		defer s.finishActiveDispatch(row.ID, dispatch)
		defer func() {
			wasCanceledBeforeFinish = turnCtx.Err() != nil
			// B4 safety net: reset attention_state to 'idle' if exiting unexpectedly while still
			// owning (attention_state='running', turn_count=curTurn) outside server shutdown/stop.
			if turnCompletedNormally {
				return
			}
			if s.bgCtx.Err() == nil && !dispatch.stoppedByCaller.Load() {
				nowUnix := s.clock.Now().Unix()
				if resetRunningCanceled(nowUnix) {
					return
				}
				dbCtx, dbCancel := context.WithTimeout(context.Background(), 5*time.Second)
				wres, werr := s.execAttentionSQLWithRetry(dbCtx, func(c context.Context) (sql.Result, error) {
					return s.store.Writer().ExecContext(c,
						`UPDATE sessions SET acp_session_ref = NULL, frozen_prefix_sha256 = NULL, updated_at = ? WHERE id = ? AND attention_state = 'waiting_exec' AND turn_count = ?;`,
						nowUnix, row.ID, curTurn,
					)
				})
				dbCancel()
				if werr != nil {
					s.reportErr(werr)
					return
				}
				wAffected, waerr := wres.RowsAffected()
				if waerr != nil {
					s.reportErr(waerr)
					return
				}
				if wAffected > 0 {
					resetOrphanedWaitingExec(nowUnix, true, false)
					return
				}
				// Catch a waiting_exec -> running transition that raced between the two UPDATEs.
				resetRunningCanceled(nowUnix)
			}
		}()
		for {
			turnCompletedNormally = false
			if turnCtx.Err() != nil {
				return
			}
			if werr := s.acp.WaitTurnDone(turnCtx, row.ID); werr != nil {
				return
			}
			if turnCtx.Err() != nil {
				return
			}
			// Serialize next-turn setup/replay loading against compactSession and RewindSession
			// (DB commit + detached 10s ResetSessionForReplay) while honoring turnCtx cancellation
			// so StopSession stays on Level 2 fast path and never waits for the mutation lock.
			releaseMut, lockErr := s.coordinator().LockSessionMutationContext(turnCtx, row.ID)
			if lockErr != nil {
				return
			}
			if turnCtx.Err() != nil {
				releaseMut()
				return
			}
			// B1: Verify DB ownership (attention_state=='running' && turn_count==curTurn) before RunTurn.
			freshRow, lerr := s.loadSessionRow(turnCtx, row.ID)
			if lerr != nil {
				releaseMut()
				if !errors.Is(lerr, db.ErrSessionNotFound) && !errors.Is(lerr, context.Canceled) {
					s.reportErr(lerr)
				}
				return
			}
			curRow = freshRow
			if curRow.AttentionState != "running" || curRow.TurnCount != curTurn {
				releaseMut()
				return
			}
			if !sessionRegistered {
				if serr := s.ensureProjectlessScratchDir(curRow); serr != nil {
					releaseMut()
					failPreSpawn(serr)
					return
				}
				isSide := isSideSessionRow(curRow)
				var parentID string
				if isSide && curRow.ParentSessionID != nil {
					parentID = strings.TrimSpace(*curRow.ParentSessionID)
				}
				prof := s.EffectiveProfile(curRow.BehaviorProfileID, curRow.EngineID, curRow.ModelID)
				pctx := s.buildPolicyContext(turnCtx, curRow)
				syncPolicyWithEffectiveProfile(&pctx, prof)
				if isSide {
					curRow.Mode = "ask_plan"
					curRow.UnattendedMode = false
					prof.EditStrategy.Mode = "read_only"
					prof.EditStrategy.MaxSingleEditLines = 0
					prof.EditStrategy.BlockShellFileMutation = true
					pctx.Mode = "ask_plan"
					pctx.EditStrategyMode = "read_only"
					pctx.BlockShellFileMutation = true
				}
				skillsAddDir, skillsMountDir := s.stageSessionSkills(turnCtx, curRow)
				pctx.SkillsMountDir = skillsMountDir
				ipcToken, created, err := s.getOrCreateIPCToken(row.ID)
				if err != nil {
					releaseMut()
					failPreSpawn(err)
					return
				}
				if turnCtx.Err() != nil {
					if created {
						s.clearIPCToken(row.ID)
					}
					releaseMut()
					return
				}
				interactive := isInteractiveSession(curRow)
				isFlowWorker := curRow.Source == "flow" || (curRow.FlowNodeID != nil && strings.TrimSpace(*curRow.FlowNodeID) != "")
				if s.mcp != nil {
					if created {
						st := &mcp.SessionState{
							Policy:          pctx,
							Profile:         cloneModelBehaviorProfile(prof),
							TurnSeq:         curTurn,
							IsFlowWorker:    isFlowWorker,
							IsSideSession:   isSide,
							ParentSessionID: parentID,
							Interactive:     interactive,
						}
						if rerr := s.mcp.RegisterSession(row.ID, ipcToken, st); rerr != nil {
							s.clearIPCToken(row.ID)
							releaseMut()
							failPreSpawn(rerr)
							return
						}
						s.setMCPSessionState(row.ID, st)
					} else if !s.mcp.AdvanceTurnWithMode(row.ID, curTurn, curRow.Mode) {
						st := &mcp.SessionState{
							Policy:          pctx,
							Profile:         cloneModelBehaviorProfile(prof),
							TurnSeq:         curTurn,
							IsFlowWorker:    isFlowWorker,
							IsSideSession:   isSide,
							ParentSessionID: parentID,
							Interactive:     interactive,
						}
						if rerr := s.mcp.RegisterSession(row.ID, ipcToken, st); rerr != nil {
							releaseMut()
							failPreSpawn(rerr)
							return
						}
						s.setMCPSessionState(row.ID, st)
					} else {
						s.refreshMCPSessionStateWithSide(row.ID, pctx, prof, isSide, parentID)
					}
				}
				if turnCtx.Err() != nil {
					if created {
						if s.mcp != nil {
							s.mcp.UnregisterSession(row.ID)
						}
						s.clearIPCToken(row.ID)
					}
					releaseMut()
					return
				}
				if rerr := s.acp.RegisterSession(s.buildACPSessionConfig(curRow, engSpec, prof, pctx, ipcToken, skillsAddDir, interactive)); rerr != nil {
					if created {
						if s.mcp != nil {
							s.mcp.UnregisterSession(row.ID)
						}
						s.clearIPCToken(row.ID)
					}
					releaseMut()
					failPreSpawn(rerr)
					return
				}
				sessionRegistered = true
			}
			s.coordinator().BumpTurnGen(row.ID)

			images, textNotes := s.buildAttachmentPromptInputs(turnCtx, curHashes)
			effectivePrompt := curPrompt
			if len(textNotes) > 0 {
				effectivePrompt = effectivePrompt + "\n\n" + strings.Join(textNotes, "\n\n")
			}
			reanchorVars := s.buildReanchorVars(turnCtx, curRow)
			var replayHistory []acp.TurnRecord
			compactionSummary := ""
			if curTurn > 1 {
				compactionSummary, replayHistory = s.loadReplayContext(turnCtx, row.ID, curTurn)
			}
			var stateDeltas []string
			if curTurn == 1 && curRow.Source == "handoff" {
				stateDeltas = s.loadHandoffInitialDeltas(turnCtx, row.ID)
			}
			if turnCtx.Err() != nil {
				releaseMut()
				return
			}
			if serr := s.ensureProjectlessScratchDir(curRow); serr != nil {
				releaseMut()
				s.reportErr(serr)
				if turnCtx.Err() == nil && s.bgCtx.Err() == nil {
					s.markSessionErrored(row.ID, serr.Error())
					if _, eerr := s.recordAndPublishEvent(context.Background(), db.EventRecord{
						SessionID:   row.ID,
						TurnSeq:     curTurn,
						Layer:       1,
						Kind:        "error",
						SummaryText: serr.Error(),
						CreatedAt:   s.clock.Now().Unix(),
					}); eerr != nil {
						s.reportErr(eerr)
					}
				}
				return
			}
			// Release the per-session mutation lock before launching the long-running LLM turn.
			releaseMut()
			turnReq := acp.TurnRequest{
				SessionID:         row.ID,
				TurnSeq:           curTurn,
				UserPrompt:        effectivePrompt,
				Images:            images,
				StateDeltas:       stateDeltas,
				ReanchorVars:      reanchorVars,
				History:           replayHistory,
				CompactionSummary: compactionSummary,
			}
			if s.shouldEscalateTurnEffort(curRow) {
				effectiveEffort := strings.TrimSpace(curRow.Effort)
				if effectiveEffort == "" && s.acp != nil {
					effectiveEffort = strings.TrimSpace(s.acp.SessionBaselineEffort(curRow.ID))
				}
				if effectiveEffort == "" {
					effectiveEffort = s.resolveDefaultEffort(curRow.EngineID, curRow.ModelID, nil)
				}
				turnReq.EffortOverride = acp.EscalateEffortLevel(effectiveEffort)
			}
			pol := s.ResolveSessionSwarmReviewPolicy(curRow.ID)
			turnReq.SwarmReviewPolicy = &pol
			turnReq.LinkedProjectSwarmReviewPolicies = s.resolveLinkedProjectSwarmReviewPolicies(curRow, pol)
			res, terr := s.acp.RunTurn(turnCtx, turnReq)
			nowUnix := s.clock.Now().Unix()
			if terr != nil {
				if turnCtx.Err() == nil && s.bgCtx.Err() == nil && !errors.Is(terr, context.Canceled) {
					// B5: Commit errored state BEFORE publishing error event to WS.
					s.markSessionErrored(row.ID, terr.Error())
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
				}
				return
			}
			if turnCtx.Err() != nil {
				return
			}

			var tracePayloadJSON *string
			if res.Trace != nil {
				pj, merr := marshalCappedTurnTrace(res.Trace, maxPersistedTurnTraceBytes)
				if merr != nil {
					s.reportErr(merr)
				} else {
					tracePayloadJSON = pj
				}
			}
			effectiveContextPct := 0
			if res.Trace != nil && res.Trace.ContextPct > 0 {
				effectiveContextPct = res.Trace.ContextPct
			}

			// B9 & B5: Persist assistant_message to SQLite FIRST (spilling >16 KiB prose to CAS
			// or payload_json), deferring EventBus publish until after atomic running->idle check.
			assistantSummary, assistantPayloadJSON, assistantBlobSHA := s.prepareAssistantMessagePersistence(res.AssistantText, tracePayloadJSON, nowUnix)
			assistantSeq, assistantErr := s.store.InsertEvent(context.Background(), db.EventRecord{
				SessionID:         row.ID,
				TurnSeq:           curTurn,
				Layer:             1,
				Kind:              "assistant_message",
				SummaryText:       assistantSummary,
				PayloadJSON:       assistantPayloadJSON,
				PayloadBlobSHA256: assistantBlobSHA,
				CreatedAt:         nowUnix,
			})
			if assistantErr != nil {
				s.reportErr(assistantErr)
			}
			publishAssistant := func() {
				if assistantErr != nil || assistantSeq <= 0 {
					return
				}
				payload := ""
				if assistantPayloadJSON != nil {
					payload = *assistantPayloadJSON
				}
				s.bus.Publish(notifyEventFromRecord(assistantSeq, row.ID, curTurn, 1, "assistant_message", res.AssistantText, payload, nowUnix))
				assistantSeq = 0
			}

			// Fallback context estimation for engines that never report token usage:
			// measure persisted event bytes strictly after the last compaction boundary.
			if effectiveContextPct == 0 && isInteractiveSession(curRow) && !isEphemeralSessionID(curRow.ID) {
				prof := s.EffectiveProfile(curRow.BehaviorProfileID, curRow.EngineID, curRow.ModelID)
				if prof.ContextPolicy.ContextWindowTokens > 0 {
					lastTurn, compSummary, _, lerr := s.loadLatestCompactionCheckpoint(turnCtx, row.ID, curTurn, true)
					if lerr != nil {
						s.reportErr(lerr)
					} else {
						effectiveContextPct = s.estimateContextPctFromEventBytes(turnCtx, row.ID, lastTurn, prof.ContextPolicy.ContextWindowTokens, compSummary)
					}
				}
			}
			if effectiveContextPct > 0 {
				if _, uerr := s.store.Writer().ExecContext(context.Background(),
					`UPDATE sessions SET context_usage_pct = ?, updated_at = ? WHERE id = ?;`,
					effectiveContextPct, nowUnix, row.ID,
				); uerr != nil {
					s.reportErr(uerr)
				}
			}

			if res.ToolCalls > 0 && isInteractiveSession(curRow) && !isEphemeralSessionID(curRow.ID) {
				s.recordInteractiveTurnActivityEpoch(curRow, curTurn, res, nowUnix)
			}

			// B2: Re-enqueue any unconsumed steers BEFORE the atomic running->idle check.
			for _, st := range res.UnconsumedSteers {
				trimmed := strings.TrimSpace(st)
				if trimmed == "" {
					continue
				}
				if _, qerr := s.enqueuePrompt(context.Background(), row.ID, "queue", trimmed, nil, s.clock.Now().Unix()); qerr != nil {
					s.reportErr(qerr)
				}
			}

			// Layer 7 auto-compaction: decide whether the just-finished turn crossed the
			// profile handoff threshold. When prompt_queue is empty, transition the session
			// to 'idle' and publish assistant_message immediately, then run compaction in the
			// background (cancelable on Stop/Delete/Rewind/next turn). Only when a queued
			// follow-up turn is about to dequeue synchronously do we compact inline before
			// Turn N+1 starts.
			shouldAutoCompact := false
			if isInteractiveSession(curRow) && !isEphemeralSessionID(curRow.ID) && !isSideSessionRow(curRow) &&
				!s.IsDraining() && turnCtx.Err() == nil {
				prof := s.EffectiveProfile(curRow.BehaviorProfileID, curRow.EngineID, curRow.ModelID)
				threshold := prof.ContextPolicy.HandoffThresholdPct
				if threshold > 0 && effectiveContextPct >= threshold {
					shouldAutoCompact = true
				}
			}

			turnCompletedNormally = true
			if s.IsDraining() || turnCtx.Err() != nil {
				if s.IsDraining() && s.bgCtx.Err() == nil && !dispatch.stoppedByCaller.Load() {
					idleCtx, idleCancel := context.WithTimeout(context.Background(), 5*time.Second)
					idleRes, uerr := s.execAttentionSQLWithRetry(idleCtx, func(c context.Context) (sql.Result, error) {
						return s.store.Writer().ExecContext(c,
							`UPDATE sessions SET attention_state = 'idle', updated_at = ? WHERE id = ? AND attention_state = 'running' AND turn_count = ?;`,
							s.clock.Now().Unix(), row.ID, curTurn,
						)
					})
					idleCancel()
					if uerr != nil {
						s.reportErr(uerr)
					} else if idleAffected, aerr := idleRes.RowsAffected(); aerr != nil {
						s.reportErr(aerr)
					} else if idleAffected > 0 {
						// Draining normal completion: the turn finished cleanly, so dismiss any
						// flow failures it was responsible for before notifying the UI.
						s.autoDismissHandledSessionFlows(row.ID)
						s.publishSessionUpdated(row.ID, "turn_idle", s.clock.Now().Unix())
					}
				}
				publishAssistant()
				return
			}

			expectedCompactGen := s.coordinator().AutoCompactGen(row.ID)
			var (
				syncCompactOnce sync.Once
				syncCompactRan  bool
				beforeDequeue   func() func()
			)
			if shouldAutoCompact {
				compactRow := curRow
				compactTurn := curTurn
				compactPct := effectiveContextPct
				beforeDequeue = func() func() {
					var publishCompact func()
					syncCompactOnce.Do(func() {
						syncCompactRan = true
						publishCompact = s.autoCompactTurn(turnCtx, compactRow, compactTurn, compactPct)
					})
					return publishCompact
				}
			}

			nextTurn, nextPrompt, nextHashes, cont, wentIdle := s.finishOrDequeueNextTurn(turnCtx, row.ID, curTurn, publishAssistant, beforeDequeue)
			if !cont {
				if wentIdle && shouldAutoCompact && !syncCompactRan {
					s.scheduleBackgroundAutoCompact(curRow, curTurn, effectiveContextPct, expectedCompactGen)
				}
				return
			}
			curTurn = nextTurn
			curPrompt = nextPrompt
			curHashes = nextHashes
		}
	}()
}

// resolveLinkedProjectSwarmReviewPolicies resolves per-project Swarm review policies for
// linked projects on row, returning only entries whose policy differs from basePolicy in
// deterministic sorted ProjectID order.
func (s *Server) resolveLinkedProjectSwarmReviewPolicies(row sessionRow, basePolicy config.SwarmReviewPolicy) []acp.ProjectSwarmReviewPolicy {
	raw := strings.TrimSpace(row.LinkedProjectIDs)
	if raw == "" || raw == "[]" {
		return nil
	}
	var linkedIDs []string
	if err := json.Unmarshal([]byte(raw), &linkedIDs); err != nil || len(linkedIDs) == 0 {
		return nil
	}
	primaryPID := ""
	if row.PrimaryProjectID != nil {
		primaryPID = strings.TrimSpace(*row.PrimaryProjectID)
	}
	seen := make(map[string]struct{}, len(linkedIDs))
	if primaryPID != "" {
		seen[primaryPID] = struct{}{}
	}
	var out []acp.ProjectSwarmReviewPolicy
	for _, item := range linkedIDs {
		lid := strings.TrimSpace(item)
		if lid == "" {
			continue
		}
		if _, dup := seen[lid]; dup {
			continue
		}
		seen[lid] = struct{}{}
		lpol := s.ResolveSessionSwarmReviewPolicyForProject(row.ID, lid)
		if lpol == basePolicy {
			continue
		}
		out = append(out, acp.ProjectSwarmReviewPolicy{
			ProjectID: lid,
			Policy:    lpol,
		})
	}
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, func(a, b acp.ProjectSwarmReviewPolicy) int {
		return strings.Compare(a.ProjectID, b.ProjectID)
	})
	return out
}

// scheduleBackgroundAutoCompact runs post-turn automatic compaction asynchronously once a
// session has transitioned back to 'idle' with an empty prompt_queue. It is tracked in
// s.bgWG and registered on SessionCoordinator so Stop/Delete/Rewind/manual compact/next turn
// cancels it without blocking.
func (s *Server) scheduleBackgroundAutoCompact(row sessionRow, throughTurn, effectiveContextPct int, expectedGen uint64) {
	if s.IsDraining() {
		return
	}
	baseCtx := s.bgCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if baseCtx.Err() != nil {
		return
	}
	compactCtx, _, cleanup, ok := s.coordinator().registerAutoCompactIfUnchanged(row.ID, baseCtx, expectedGen)
	if !ok {
		return
	}
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		defer cleanup()
		if compactCtx.Err() != nil || s.IsDraining() {
			return
		}
		if publishCompact := s.autoCompactTurnWithOptions(compactCtx, row, throughTurn, effectiveContextPct, true); publishCompact != nil {
			publishCompact()
		}
	}()
}

// autoCompactTurn runs Layer 7 automatic in-place compaction governed by turnCtx: a user Stop
// or daemon drain cancels it, and the engine activity_timeout_s watchdog still bounds a
// stalled summarizer, so full-quality Stage 2 summarization is never truncated by an
// artificial compaction deadline. It returns the deferred EventBus publish callback (nil
// when nothing was committed).
func (s *Server) autoCompactTurn(turnCtx context.Context, row sessionRow, curTurn, effectiveContextPct int) func() {
	return s.autoCompactTurnWithOptions(turnCtx, row, curTurn, effectiveContextPct, false)
}

func (s *Server) autoCompactTurnWithOptions(turnCtx context.Context, row sessionRow, curTurn, effectiveContextPct int, publishUnderMutationLock bool) func() {
	prof := s.EffectiveProfile(row.BehaviorProfileID, row.EngineID, row.ModelID)
	if threshold := prof.ContextPolicy.HandoffThresholdPct; threshold > 0 {
		lastCompactedTurn, _, found, cErr := s.loadLatestCompactionCheckpoint(turnCtx, row.ID, curTurn, true)
		if cErr == nil && found && curTurn-lastCompactedTurn < acp.MinTurnsBetweenAutoCompactions {
			emergency := threshold + acp.CompactionHysteresisMarginPct
			if emergency > 95 {
				emergency = 95
			}
			if effectiveContextPct < emergency {
				// Hysteresis cooldown: the previous auto-compaction is too recent to
				// re-trigger unless the emergency margin was crossed.
				return nil
			}
		}
	}
	startedAt := s.clock.Now()
	res, publishCompact, cerr := s.compactSessionInPlaceWithOptions(turnCtx, row, curTurn, effectiveContextPct, "auto_threshold", s.compactionTimeout, publishUnderMutationLock)
	durationMS := s.clock.Now().Sub(startedAt).Milliseconds()
	if cerr != nil {
		if turnCtx.Err() == nil &&
			!errors.Is(cerr, errSessionBusy) &&
			!errors.Is(cerr, errSessionArchived) &&
			!errors.Is(cerr, db.ErrSessionNotFound) &&
			!errors.Is(cerr, context.Canceled) {
			s.reportErr(cerr)
			log.Printf("server: auto-compact session=%s turn=%d failed (%dms): %v", row.ID, curTurn, durationMS, cerr)
		}
		return nil
	}
	log.Printf("server: auto-compact session=%s turn=%d trigger=%s before_pct=%d after_pct=%d summarizer=%t already=%t duration_ms=%d",
		row.ID, curTurn, res.Trigger, res.BeforeContextPct, res.AfterContextPct, res.SummarizerUsed, res.AlreadyCompacted, durationMS)
	return publishCompact
}

// publishAssistantThenCompactOnce composes the deferred assistant_message publish with a
// once-guarded context_compaction state_delta publish. The assistant message may legitimately
// be re-published by the dequeuing retry loop in finishOrDequeueNextTurn, but the compaction
// state_delta event must reach the EventBus strictly once per committed checkpoint.
func publishAssistantThenCompactOnce(publishAssistant, publishCompact func()) func() {
	var publishCompactOnce sync.Once
	return func() {
		publishAssistant()
		publishCompactOnce.Do(publishCompact)
	}
}

// autoDismissHandledSessionFlows dismisses unresolved failed nodes of failed flow runs
// originated by sessionID. It is only invoked on normal running -> idle transitions, so
// blocked/errored sessions keep their flow failures visible.
func (s *Server) autoDismissHandledSessionFlows(sessionID string) {
	if s.flow == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	baseCtx := s.bgCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	// Bound the dismissal so a stuck DB can never wedge the turn goroutine.
	ctx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
	defer cancel()
	if _, err := s.flow.AutoDismissSessionFailedNodes(ctx, sessionID); err != nil {
		// Clean shutdown cancellation is expected and must not be reported as a failure.
		if s.IsDraining() && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return
		}
		s.reportErr(err)
	}
}

func (s *Server) finishOrDequeueNextTurn(
	turnCtx context.Context,
	sessionID string,
	curTurn int,
	publishAssistant func(),
	beforeDequeue func() func(),
) (nextTurn int, nextPrompt string, nextHashes []string, cont bool, wentIdle bool) {
	for {
		if turnCtx.Err() != nil || s.IsDraining() {
			publishAssistant()
			return 0, "", nil, false, false
		}
		idleCtx, idleCancel := context.WithTimeout(context.Background(), 5*time.Second)
		idleRes, uerr := s.execAttentionSQLWithRetry(idleCtx, func(c context.Context) (sql.Result, error) {
			return s.store.Writer().ExecContext(c, `
				UPDATE sessions
				SET attention_state = 'idle', updated_at = ?
				WHERE id = ? AND attention_state = 'running' AND turn_count = ?
				  AND NOT EXISTS (SELECT 1 FROM prompt_queue WHERE session_id = ?);`,
				s.clock.Now().Unix(), sessionID, curTurn, sessionID,
			)
		})
		idleCancel()
		if uerr != nil {
			s.reportErr(uerr)
			publishAssistant()
			return 0, "", nil, false, false
		}
		idleAffected, aerr := idleRes.RowsAffected()
		if aerr != nil {
			s.reportErr(aerr)
			publishAssistant()
			return 0, "", nil, false, false
		}
		if idleAffected > 0 {
			// A normal turn just transitioned running -> idle: flow failures it was
			// responsible for are handled, so dismiss them before notifying the UI.
			s.autoDismissHandledSessionFlows(sessionID)
			// B5: Publish assistant_message AFTER atomic running -> idle commit.
			publishAssistant()
			s.publishSessionUpdated(sessionID, "turn_idle", s.clock.Now().Unix())
			return 0, "", nil, false, true
		}

		freshRow, lerr := s.loadSessionRow(context.Background(), sessionID)
		if lerr != nil {
			if !errors.Is(lerr, db.ErrSessionNotFound) {
				s.reportErr(lerr)
			}
			publishAssistant()
			return 0, "", nil, false, false
		}
		if freshRow.AttentionState != "running" || freshRow.TurnCount != curTurn {
			publishAssistant()
			return 0, "", nil, false, false
		}

		peekID, peeked, hasItem, perr := s.peekNextPromptItem(turnCtx, sessionID)
		if perr != nil {
			if turnCtx.Err() == nil {
				s.reportErr(perr)
			}
			publishAssistant()
			return 0, "", nil, false, false
		}
		if !hasItem {
			// Concurrent DELETE emptied prompt_queue; retry atomic running -> idle.
			continue
		}

		// Session still owns ('running', curTurn) with pending queue items: run any
		// pre-dequeue hook (e.g., synchronous auto-compaction before Turn N+1) and
		// compose its EventBus callback strictly after Turn N's assistant_message.
		if beforeDequeue != nil {
			if publishCompact := beforeDequeue(); publishCompact != nil {
				publishAssistant = publishAssistantThenCompactOnce(publishAssistant, publishCompact)
			}
		}
		// Publish Turn N's assistant_message (and any synchronous compaction checkpoint)
		// before Turn N+1's user_message (or queued-turn quota error).
		publishAssistant()
		if turnCtx.Err() != nil || s.IsDraining() {
			return 0, "", nil, false, false
		}
		if s.quota != nil {
			if _, qerr := s.quota.CheckBeforeTurn(turnCtx, freshRow.EngineID, freshRow.ModelID); qerr != nil {
				if turnCtx.Err() != nil {
					return 0, "", nil, false, false
				}
				if !s.cfg.Quota.WaitOnExhaustion || !quota.IsWaitableExhaustion(qerr) {
					// B2: Re-verify prompt_queue is still non-empty before marking errored.
					var remaining int
					if cerr := s.store.Reader().QueryRowContext(context.Background(),
						`SELECT COUNT(*) FROM prompt_queue WHERE session_id = ?;`, sessionID,
					).Scan(&remaining); cerr != nil {
						s.reportErr(cerr)
					} else if remaining == 0 {
						continue
					}
					// B5: Commit errored state BEFORE publishing error event.
					s.markSessionErrored(sessionID, qerr.Error())
					if _, eerr := s.recordAndPublishEvent(context.Background(), db.EventRecord{
						SessionID:   sessionID,
						TurnSeq:     curTurn,
						Layer:       1,
						Kind:        "error",
						SummaryText: qerr.Error(),
						CreatedAt:   s.clock.Now().Unix(),
					}); eerr != nil {
						s.reportErr(eerr)
					}
					return 0, "", nil, false, false
				}
			}
		}

		candidateTurn := curTurn + 1
		nextNow := s.clock.Now().Unix()
		nextPayloadJSON, nextPayloadBlob := s.buildDequeuedUserMessagePayload(peekID, peeked.AttachmentHashes)
		nextSummary := procutil.TruncateUTF8Bytes(peeked.Content, db.MaxEventSummaryBytes)
		evSeq, outcome, txErr := s.dequeueAndAdvanceTurnTx(turnCtx, sessionID, curTurn, candidateTurn, peekID, nextSummary, nextPayloadJSON, nextPayloadBlob, nextNow)
		if txErr != nil {
			if turnCtx.Err() == nil {
				s.reportErr(txErr)
			}
			return 0, "", nil, false, false
		}
		switch outcome {
		case dequeueOutcomeLostOwnership:
			return 0, "", nil, false, false
		case dequeueOutcomeItemMissing:
			continue
		case dequeueOutcomeOK:
			payloadStr := ""
			if nextPayloadJSON != nil {
				payloadStr = *nextPayloadJSON
			}
			s.bus.Publish(notifyEventFromRecord(evSeq, sessionID, candidateTurn, 1, "user_message", nextSummary, payloadStr, nextNow))
			// A queued follow-up turn that starts seamlessly out of the previous turn's
			// completion never returns to idle, so announce the new running turn here to
			// let every client synchronize the incremented turn_count immediately.
			s.publishSessionUpdated(sessionID, "turn_running", nextNow)
			isSide := isSideSessionRow(freshRow)
			var parentID string
			if isSide && freshRow.ParentSessionID != nil {
				parentID = strings.TrimSpace(*freshRow.ParentSessionID)
			}
			nextProf := s.EffectiveProfile(freshRow.BehaviorProfileID, freshRow.EngineID, freshRow.ModelID)
			nextPctx := s.buildPolicyContext(turnCtx, freshRow)
			syncPolicyWithEffectiveProfile(&nextPctx, nextProf)
			if isSide {
				nextProf.EditStrategy.Mode = "read_only"
				nextProf.EditStrategy.MaxSingleEditLines = 0
				nextProf.EditStrategy.BlockShellFileMutation = true
				nextPctx.Mode = "ask_plan"
				nextPctx.EditStrategyMode = "read_only"
				nextPctx.BlockShellFileMutation = true
			}
			_, nextSkillsMountDir := s.stageSessionSkills(turnCtx, freshRow)
			nextPctx.SkillsMountDir = nextSkillsMountDir
			if s.mcp != nil && s.mcp.AdvanceTurnWithMode(sessionID, candidateTurn, freshRow.Mode) {
				s.refreshMCPSessionStateWithSide(sessionID, nextPctx, nextProf, isSide, parentID)
			}
			if s.acp != nil {
				s.acp.UpdateSessionPolicyContext(sessionID, func(pc *policy.SessionContext) {
					*pc = nextPctx
				})
			}
			freshRow.TurnCount = candidateTurn
			s.maybeScheduleAutoTitle(freshRow, candidateTurn)
			return candidateTurn, peeked.Content, peeked.AttachmentHashes, true, false
		}
	}
}

func (s *Server) shouldEscalateTurnEffort(curRow sessionRow) bool {
	if !s.cfg.Learning.AdaptiveEffortEscalation || !isInteractiveSession(curRow) {
		return false
	}
	if curRow.ConsecutiveGateFailures >= 2 {
		return true
	}
	if s.mcp != nil {
		var mcpTrigger bool
		s.mcp.UpdateSessionPolicy(curRow.ID, func(pc *policy.SessionContext) {
			if pc.ReplanRequired || pc.ConsecutiveGateFailures >= 2 {
				mcpTrigger = true
			}
		})
		if mcpTrigger {
			return true
		}
	}
	if s.acp != nil {
		if pol, ok := s.acp.PreToolUsePolicyLookup(curRow.ID); ok {
			if pol.Session.ReplanRequired || pol.Session.ConsecutiveGateFailures >= 2 {
				return true
			}
		}
	}
	return false
}

func normalizeTurnRelPath(worktreePath, rawPath string) string {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return ""
	}
	var rel string
	if filepath.IsAbs(trimmed) {
		wt := strings.TrimSpace(worktreePath)
		if wt == "" {
			return ""
		}
		r, err := filepath.Rel(filepath.Clean(wt), filepath.Clean(trimmed))
		if err != nil {
			return ""
		}
		rel = filepath.ToSlash(r)
	} else {
		rel = filepath.ToSlash(filepath.Clean(trimmed))
	}
	rel = strings.TrimPrefix(rel, "./")
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return ""
	}
	return rel
}

func (s *Server) recordInteractiveTurnActivityEpoch(curRow sessionRow, turnSeq int, res acp.TurnResult, nowUnix int64) {
	if s.store == nil {
		return
	}
	epochCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var primaryProjectID string
	if curRow.PrimaryProjectID != nil {
		primaryProjectID = strings.TrimSpace(*curRow.PrimaryProjectID)
	}

	var touchedPaths []string
	var editedPaths []string
	var executedCmds []string
	addTouched := func(raw string) {
		if rel := normalizeTurnRelPath(curRow.WorktreePath, raw); rel != "" {
			touchedPaths = append(touchedPaths, rel)
		}
	}
	addEdited := func(raw string) {
		if rel := normalizeTurnRelPath(curRow.WorktreePath, raw); rel != "" {
			touchedPaths = append(touchedPaths, rel)
			editedPaths = append(editedPaths, rel)
		}
	}

	if res.Trace != nil {
		for _, tc := range res.Trace.ToolCalls {
			isEdit := tc.Kind == "edit" && tc.Status != "failed"
			for _, loc := range tc.Locations {
				if isEdit {
					addEdited(loc.Path)
				} else {
					addTouched(loc.Path)
				}
			}
			if strings.TrimSpace(tc.DiffPath) != "" {
				addEdited(tc.DiffPath)
			}
			if preview := strings.TrimSpace(tc.InputPreview); strings.HasPrefix(preview, "{") {
				var obj map[string]any
				if jerr := json.Unmarshal([]byte(preview), &obj); jerr == nil {
					for _, k := range []string{"path", "file_path", "target"} {
						if sv, ok := obj[k].(string); ok && strings.TrimSpace(sv) != "" {
							if isEdit {
								addEdited(sv)
							} else {
								addTouched(sv)
							}
						}
					}
					for _, k := range []string{"cmd", "command"} {
						if sv, ok := obj[k].(string); ok && strings.TrimSpace(sv) != "" {
							executedCmds = append(executedCmds, strings.TrimSpace(sv))
						}
					}
				}
			}
			if tc.Kind == "execute" && strings.TrimSpace(tc.Title) != "" {
				executedCmds = append(executedCmds, strings.TrimSpace(tc.Title))
			}
		}
	}

	cmdRows, qerr := s.store.Reader().QueryContext(epochCtx,
		`SELECT command_text FROM tool_command_log WHERE session_id = ? AND turn_seq = ?;`,
		curRow.ID, turnSeq,
	)
	if qerr != nil {
		s.reportErr(qerr)
	} else {
		for cmdRows.Next() {
			var cmdText string
			if serr := cmdRows.Scan(&cmdText); serr != nil {
				s.reportErr(errors.Join(serr, cmdRows.Close()))
				cmdRows = nil
				break
			}
			if trimmed := strings.TrimSpace(cmdText); trimmed != "" {
				executedCmds = append(executedCmds, trimmed)
			}
		}
		if cmdRows != nil {
			if rerr := cmdRows.Err(); rerr != nil {
				s.reportErr(rerr)
			}
			if cerr := cmdRows.Close(); cerr != nil {
				s.reportErr(cerr)
			}
		}
	}

	var changedFilesText string
	var cpVerifStatus string
	cpErr := s.store.Reader().QueryRowContext(epochCtx,
		`SELECT changed_files_text, verification_status FROM checkpoints WHERE session_id = ? AND turn_seq = ?;`,
		curRow.ID, turnSeq,
	).Scan(&changedFilesText, &cpVerifStatus)
	if cpErr == nil {
		for _, ln := range strings.Split(strings.ReplaceAll(changedFilesText, "\r\n", "\n"), "\n") {
			if f := strings.TrimSpace(ln); f != "" {
				addEdited(f)
			}
		}
	} else if !errors.Is(cpErr, sql.ErrNoRows) {
		s.reportErr(cpErr)
	}

	threeStrikeOrRoll := curRow.AttentionState == "blocked" || curRow.ConsecutiveGateFailures >= 3 || cpVerifStatus == "rolled_back"
	if !threeStrikeOrRoll {
		if postRow, lerr := s.loadSessionRow(epochCtx, curRow.ID); lerr == nil {
			if postRow.AttentionState == "blocked" || postRow.ConsecutiveGateFailures >= 3 {
				threeStrikeOrRoll = true
			}
		} else if !errors.Is(lerr, db.ErrSessionNotFound) {
			s.reportErr(lerr)
		}
	}
	if !threeStrikeOrRoll {
		var rollCount int
		if rerr := s.store.Reader().QueryRowContext(epochCtx,
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND turn_seq = ? AND kind IN ('rollback', 'checkpoint_rollback');`,
			curRow.ID, turnSeq,
		).Scan(&rollCount); rerr != nil {
			s.reportErr(rerr)
		} else if rollCount > 0 {
			threeStrikeOrRoll = true
		}
	}

	if _, err := gate.AdvanceActivityEpochAndUsage(epochCtx, s.store, gate.ActivityEpochInput{
		ProjectID:         primaryProjectID,
		TouchedPaths:      touchedPaths,
		EditedPaths:       editedPaths,
		ExecutedCommands:  executedCmds,
		AssistantText:     res.AssistantText,
		Succeeded:         !threeStrikeOrRoll && !res.ReplanTriggered,
		ThreeStrikeOrRoll: threeStrikeOrRoll,
		NowUnix:           nowUnix,
	}); err != nil {
		s.reportErr(err)
	}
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

	stopCtx, cancel := context.WithTimeout(ctx, stopSessionSLATimeout)
	defer cancel()
	s.stopSessionResources(stopCtx, id)

	nowUnix := s.clock.Now().Unix()
	dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer dbCancel()
	res, uerr := s.execAttentionSQLWithRetry(dbCtx, func(c context.Context) (sql.Result, error) {
		return s.store.Writer().ExecContext(c,
			`UPDATE sessions SET attention_state = 'idle', execution_lease_id = NULL, acp_session_ref = NULL, frozen_prefix_sha256 = NULL, updated_at = ? WHERE id = ? AND attention_state IN ('running', 'waiting_exec');`,
			nowUnix, id,
		)
	})
	if uerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
		return
	}
	affected, aerr := res.RowsAffected()
	if aerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", aerr.Error())
		return
	}
	if affected > 0 {
		if _, eerr := s.recordAndPublishEvent(dbCtx, db.EventRecord{
			SessionID:   id,
			TurnSeq:     row.TurnCount,
			Layer:       1,
			Kind:        "state_delta",
			SummaryText: "Session stopped by user; prompt_queue preserved.",
			CreatedAt:   nowUnix,
		}); eerr != nil {
			s.reportErr(eerr)
		}
	} else {
		if row.AttentionState == "running" || row.AttentionState == "waiting_exec" {
			if _, cerr := s.execAttentionSQLWithRetry(dbCtx, func(c context.Context) (sql.Result, error) {
				return s.store.Writer().ExecContext(c,
					`UPDATE sessions SET acp_session_ref = NULL, frozen_prefix_sha256 = NULL, updated_at = ? WHERE id = ? AND attention_state = 'idle' AND (acp_session_ref IS NOT NULL OR frozen_prefix_sha256 IS NOT NULL);`,
					nowUnix, id,
				)
			}); cerr != nil {
				writeJSONError(w, http.StatusInternalServerError, "db_error", cerr.Error())
				return
			}
		}
		s.publishSessionUpdated(id, "stopped", nowUnix)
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

		warmWorkers := 0
		if s.acp != nil {
			warmWorkers = s.acp.ActiveWarmWorkers()
		}
		var activeSessions int
		if qerr := s.store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sessions WHERE attention_state IN ('running', 'waiting_exec');`,
		).Scan(&activeSessions); qerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
			return
		}
		activeSwarms := 0
		if s.swarm != nil {
			activeSwarms = s.swarm.ActiveRunCount()
		}
		s.writeJSON(w, http.StatusAccepted, map[string]any{
			"confirm_token":  tok,
			"expires_in_sec": int(DefaultStopAllTokenTTL.Seconds()),
			"active_workers": max(warmWorkers, activeSessions) + activeSwarms,
			"active_swarms":  activeSwarms,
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

	warmWorkers := 0
	if s.acp != nil {
		warmWorkers = s.acp.ActiveWarmWorkers()
	}
	type activeStopTarget struct {
		id        string
		turnCount int
	}
	srows, err := s.store.Reader().QueryContext(ctx,
		`SELECT id, turn_count FROM sessions WHERE attention_state IN ('running', 'waiting_exec');`,
	)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	var activeSessions []activeStopTarget
	for srows.Next() {
		var tgt activeStopTarget
		if serr := srows.Scan(&tgt.id, &tgt.turnCount); serr != nil {
			if cerr := srows.Close(); cerr != nil {
				s.reportErr(cerr)
			}
			writeJSONError(w, http.StatusInternalServerError, "db_error", serr.Error())
			return
		}
		activeSessions = append(activeSessions, tgt)
	}
	if rerr := srows.Err(); rerr != nil {
		if cerr := srows.Close(); cerr != nil {
			s.reportErr(cerr)
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", rerr.Error())
		return
	}
	if cerr := srows.Close(); cerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", cerr.Error())
		return
	}

	stopCtx, cancel := context.WithTimeout(ctx, stopSessionSLATimeout)
	defer cancel()
	swarmsCanceled := 0
	if s.swarm != nil {
		swarmsCanceled = s.swarm.CancelAll(stopCtx)
	}
	var stopWG sync.WaitGroup
	for _, tgt := range activeSessions {
		stopWG.Add(1)
		go func(sid string) {
			defer stopWG.Done()
			s.stopSessionResources(stopCtx, sid)
		}(tgt.id)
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
	if s.backend != nil {
		if berr := stopAllBackend(stopCtx, s.backend); berr != nil && !errors.Is(berr, context.Canceled) {
			s.reportErr(berr)
		}
	}

	nowUnix := now.Unix()
	dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer dbCancel()
	stoppedEventsEmitted := 0
	resetStoppedTarget := func(tgt activeStopTarget) bool {
		res, uerr := s.store.Writer().ExecContext(dbCtx,
			`UPDATE sessions SET attention_state = 'idle', execution_lease_id = NULL, acp_session_ref = NULL, frozen_prefix_sha256 = NULL, updated_at = ? WHERE id = ? AND attention_state IN ('running', 'waiting_exec');`,
			nowUnix, tgt.id,
		)
		if uerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
			return false
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", aerr.Error())
			return false
		}
		if affected > 0 {
			if _, eerr := s.recordAndPublishEvent(dbCtx, db.EventRecord{
				SessionID:   tgt.id,
				TurnSeq:     tgt.turnCount,
				Layer:       1,
				Kind:        "state_delta",
				SummaryText: "Session stopped by Stop All; prompt_queue preserved.",
				CreatedAt:   nowUnix,
			}); eerr != nil {
				s.reportErr(eerr)
			} else {
				stoppedEventsEmitted++
			}
		}
		return true
	}
	for _, tgt := range activeSessions {
		if !resetStoppedTarget(tgt) {
			return
		}
	}

	// Follow-up sweep: catch any sessions that entered running/waiting_exec during the snapshot stop window.
	remRows, remErr := s.store.Reader().QueryContext(dbCtx,
		`SELECT id, turn_count FROM sessions WHERE attention_state IN ('running', 'waiting_exec');`,
	)
	if remErr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", remErr.Error())
		return
	}
	var remainingSessions []activeStopTarget
	for remRows.Next() {
		var tgt activeStopTarget
		if serr := remRows.Scan(&tgt.id, &tgt.turnCount); serr != nil {
			if cerr := remRows.Close(); cerr != nil {
				s.reportErr(cerr)
			}
			writeJSONError(w, http.StatusInternalServerError, "db_error", serr.Error())
			return
		}
		remainingSessions = append(remainingSessions, tgt)
	}
	if rerr := remRows.Err(); rerr != nil {
		if cerr := remRows.Close(); cerr != nil {
			s.reportErr(cerr)
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", rerr.Error())
		return
	}
	if cerr := remRows.Close(); cerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", cerr.Error())
		return
	}
	if len(remainingSessions) > 0 {
		var remWG sync.WaitGroup
		for _, tgt := range remainingSessions {
			remWG.Add(1)
			go func(sid string) {
				defer remWG.Done()
				s.stopSessionResources(stopCtx, sid)
			}(tgt.id)
		}
		remWG.Wait()
		if s.acp != nil {
			s.acp.StopAll(stopCtx)
		}
		if s.backend != nil {
			if berr := stopAllBackend(stopCtx, s.backend); berr != nil && !errors.Is(berr, context.Canceled) {
				s.reportErr(berr)
			}
		}
		for _, tgt := range remainingSessions {
			if !resetStoppedTarget(tgt) {
				return
			}
		}
	}
	if stoppedEventsEmitted == 0 && (warmWorkers > 0 || len(activeSessions) > 0 || len(remainingSessions) > 0 || swarmsCanceled > 0) {
		s.publishSessionUpdated("", "stop_all", nowUnix)
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"stopped":         true,
		"stopped_workers": max(warmWorkers, len(activeSessions)+len(remainingSessions)),
		"swarms_canceled": swarmsCanceled,
	})
}

// unlockStrikeLockedMessage is the 409 payload for a send rejected by the symmetric
// 3-strike hard lock on a user-facing session.
const unlockStrikeLockedMessage = "session is locked after 3 consecutive gate failures; unlock via POST /api/v1/sessions/{id}/unlock"

// neutralizeUnlockDeltaCloseTag rewrites every embedded `</system-state-delta>` closing
// tag (case-insensitive) so operator guidance can never break out of the
// `<system-state-delta>` wrapper built by acp.FormatSystemStateDelta and spoof extra
// system-state instructions. It matches the neutralization internal/acp applies to
// compaction summaries (that helper is unexported, so the server keeps a local copy
// instead of crossing the package boundary).
func neutralizeUnlockDeltaCloseTag(s string) string {
	const closeTag = "</system-state-delta>"
	if len(s) < len(closeTag) {
		return s
	}
	var b strings.Builder
	last := 0
	for i := 0; i <= len(s)-len(closeTag); {
		if s[i] == '<' && strings.EqualFold(s[i:i+len(closeTag)], closeTag) {
			if b.Len() == 0 {
				b.Grow(len(s) + 8)
			}
			b.WriteString(s[last:i])
			b.WriteString(`<\/system-state-delta>`)
			i += len(closeTag)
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

// strikeLockActiveForSession reports whether a session is locked by the 3-strike hard
// lock even though its attention_state never moved to 'blocked' (legacy rows, rows that
// survived a daemon restart). It mirrors the Policy Broker hard-lock trigger and the
// symmetric `POST /unlock` predicate: archived and already-blocked sessions are handled
// by their own branches, and flow worker sessions (whose strikes are owned by the flow
// engine) are never struck-locked from the chat surface.
func strikeLockActiveForSession(attentionState string, strikes int, source string, flowNodeID *string) bool {
	if attentionState == "archived" || attentionState == "blocked" {
		return false
	}
	if strikes < 3 {
		return false
	}
	return !isFlowWorkerSessionRow(sessionRow{Source: source, FlowNodeID: flowNodeID})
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
	// The lock clears when the session is explicitly blocked (handoff/visual rejection)
	// or when the 3-strike counter reached the hard-lock threshold, but never while a
	// turn is in flight or after the session has been archived. The CAS UPDATE and the
	// zero-row classification re-read share one writer transaction so a concurrent state
	// change can never be misclassified (no TOCTOU window between the two statements).
	// Unlocking clears the strike counter and normalizes the attention state back to
	// 'idle', except for a session still waiting on a handoff card: its 'handoff' state
	// and summary survive so unanswered handoff cards are never orphaned.
	tx, terr := s.store.Writer().BeginTx(ctx, nil)
	if terr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", terr.Error())
		return
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			s.reportErr(rerr)
		}
	}()
	res, uerr := tx.ExecContext(ctx,
		`UPDATE sessions SET consecutive_gate_failures = 0, attention_state = CASE WHEN attention_state = 'handoff' THEN 'handoff' ELSE 'idle' END, attention_summary = CASE WHEN attention_state = 'handoff' THEN attention_summary ELSE NULL END, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec', 'archived') AND (attention_state = 'blocked' OR consecutive_gate_failures >= 3);`,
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
		var curState string
		qerr := tx.QueryRowContext(ctx, `SELECT attention_state FROM sessions WHERE id = ?;`, id).Scan(&curState)
		if errors.Is(qerr, sql.ErrNoRows) {
			writeJSONError(w, http.StatusNotFound, "not_found", "session not found")
			return
		}
		if qerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
			return
		}
		switch curState {
		case "running", "waiting_exec":
			writeJSONError(w, http.StatusConflict, "session_busy", "cannot unlock session while session is "+curState)
		case "archived":
			writeJSONError(w, http.StatusConflict, "session_archived", "cannot unlock an archived session")
		default:
			writeJSONError(w, http.StatusConflict, "session_not_blocked", "session is not blocked (current state: "+curState+")")
		}
		return
	}
	if cerr := tx.Commit(); cerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", cerr.Error())
		return
	}
	committed = true
	if s.mcp != nil {
		s.mcp.UpdateSessionPolicy(id, func(pc *policy.SessionContext) {
			pc.ConsecutiveGateFailures = 0
			pc.ReplanRequired = false
		})
	}
	// The unlock notice mirrors the two lock modes: the 3-strike hard lock and a plain
	// blocked unlock carry distinct copy, and operator guidance is neutralized so it can
	// never terminate the <system-state-delta> wrapper early.
	deltaPrefix := "Session lock cleared by user. Guidance: "
	if row.ConsecutiveGateFailures >= 3 {
		deltaPrefix = "3-Strike lock cleared by user. Guidance: "
	}
	delta := acp.FormatSystemStateDelta(deltaPrefix + neutralizeUnlockDeltaCloseTag(guidance))
	if s.acp != nil {
		if uerr := s.acp.UnlockSession(id, delta); uerr != nil && !errors.Is(uerr, acp.ErrSessionNotFound) {
			s.reportErr(uerr)
		}
	}
	if _, rerr := s.resolveOutbox(ctx, "session:"+id); rerr != nil {
		s.reportErr(rerr)
	}
	priorSummary := ""
	if row.AttentionSummary != nil {
		priorSummary = *row.AttentionSummary
	}
	var unlockPayload *string
	if b, merr := json.Marshal(map[string]any{
		"kind":          "human_unlock",
		"guidance":      guidance,
		"prior_strikes": row.ConsecutiveGateFailures,
		"prior_summary": priorSummary,
	}); merr != nil {
		s.reportErr(merr)
	} else {
		pj := string(b)
		unlockPayload = &pj
	}
	if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
		SessionID:   id,
		TurnSeq:     row.TurnCount,
		Layer:       1,
		Kind:        "state_delta",
		SummaryText: delta,
		PayloadJSON: unlockPayload,
		CreatedAt:   nowUnix,
	}); eerr != nil {
		s.reportErr(eerr)
	}
	s.publishSessionUpdated(id, "unlocked", nowUnix)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"unlocked":                  true,
		"session_id":                id,
		"consecutive_gate_failures": 0,
		"state_delta":               delta,
	})
}

const maxPersistedTurnTraceBytes = 64 * 1024

func (s *Server) buildUserMessagePayload(normHashes []string, clientID string) (payloadJSON *string, payloadBlob *string) {
	payload := make(map[string]any, 2)
	if len(normHashes) > 0 {
		pb := normHashes[0]
		payloadBlob = &pb
		payload["attachment_hashes"] = normHashes
	}
	if clientID != "" {
		payload["client_id"] = clientID
	}
	if len(payload) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(payload)
	if err != nil {
		s.reportErr(err)
		return nil, payloadBlob
	}
	pj := string(b)
	return &pj, payloadBlob
}

func cloneTurnTraceWithoutText(src *acp.TurnTrace) acp.TurnTrace {
	cp := *src
	cp.Text = ""
	if src.Usage != nil {
		u := *src.Usage
		cp.Usage = &u
	}
	if len(src.ToolCalls) > 0 {
		cp.ToolCalls = make([]acp.TurnToolTrace, len(src.ToolCalls))
		for i, tc := range src.ToolCalls {
			tcCopy := tc
			if len(tc.Locations) > 0 {
				tcCopy.Locations = append([]acp.ToolLocation(nil), tc.Locations...)
			}
			cp.ToolCalls[i] = tcCopy
		}
	}
	if len(src.Steps) > 0 {
		cp.Steps = make([]acp.TurnStepTrace, len(src.Steps))
		copy(cp.Steps, src.Steps)
	}
	return cp
}

func trimThoughtTextToBudget(origReasoning string, origSteps []acp.TurnStepTrace, dstSteps []acp.TurnStepTrace, totalBudget int) string {
	origReasoningBytes := len(origReasoning)
	origStepsBytes := 0
	for _, st := range origSteps {
		if st.Kind == "thinking" {
			origStepsBytes += len(st.Text)
		}
	}
	totalOrig := origReasoningBytes + origStepsBytes
	if totalOrig == 0 || totalBudget <= 0 {
		for i := range dstSteps {
			if dstSteps[i].Kind == "thinking" {
				dstSteps[i].Text = ""
			}
		}
		return ""
	}

	stepsBudget := 0
	if origStepsBytes > 0 {
		stepsBudget = (totalBudget * origStepsBytes) / totalOrig
	}
	reasoningBudget := totalBudget - stepsBudget
	if origReasoningBytes == 0 {
		stepsBudget = totalBudget
		reasoningBudget = 0
	}

	if origStepsBytes > 0 {
		remSteps := stepsBudget
		for i := range dstSteps {
			if dstSteps[i].Kind != "thinking" {
				continue
			}
			srcText := origSteps[i].Text
			if srcText == "" || remSteps <= 0 {
				dstSteps[i].Text = ""
				continue
			}
			share := (stepsBudget * len(srcText)) / origStepsBytes
			if share > remSteps {
				share = remSteps
			}
			if share <= 0 {
				dstSteps[i].Text = ""
				continue
			}
			dstSteps[i].Text = procutil.TruncateUTF8Bytes(srcText, share)
			remSteps -= len(dstSteps[i].Text)
		}
	}

	if origReasoningBytes == 0 || reasoningBudget <= 0 {
		return ""
	}
	return procutil.TruncateUTF8Bytes(origReasoning, reasoningBudget)
}

func filterStepsToKeptTools(steps []acp.TurnStepTrace, tools []acp.TurnToolTrace) []acp.TurnStepTrace {
	if len(steps) == 0 {
		return steps
	}
	kept := make(map[string]struct{}, len(tools))
	for _, tc := range tools {
		kept[tc.ID] = struct{}{}
	}
	filtered := make([]acp.TurnStepTrace, 0, len(steps))
	for _, st := range steps {
		if st.Kind == "tool" {
			if _, ok := kept[st.ID]; !ok {
				continue
			}
		}
		filtered = append(filtered, st)
	}
	return filtered
}

func coalesceAdjacentTextSteps(steps []acp.TurnStepTrace) []acp.TurnStepTrace {
	if len(steps) < 2 {
		return steps
	}
	out := make([]acp.TurnStepTrace, 0, len(steps))
	for _, cur := range steps {
		if len(out) > 0 {
			prev := &out[len(out)-1]
			if prev.Kind == "text" && cur.Kind == "text" && prev.TextOffset+prev.TextLen == cur.TextOffset {
				prev.TextLen += cur.TextLen
				continue
			}
		}
		out = append(out, cur)
	}
	return out
}

func marshalCappedTurnTrace(trace *acp.TurnTrace, maxBytes int) (*string, error) {
	if trace == nil {
		return nil, nil
	}
	if maxBytes <= 0 {
		maxBytes = maxPersistedTurnTraceBytes
	}
	cp := cloneTurnTraceWithoutText(trace)
	b, err := json.Marshal(cp)
	if err != nil {
		return nil, err
	}
	if len(b) <= maxBytes {
		s := string(b)
		return &s, nil
	}

	// Pass 1: progressively trim tool diff patches and previews.
	for _, limits := range [][2]int{{1024, 512}, {0, 256}, {0, 0}} {
		for i := range cp.ToolCalls {
			cp.ToolCalls[i].DiffPatch = procutil.TruncateUTF8Bytes(cp.ToolCalls[i].DiffPatch, limits[0])
			cp.ToolCalls[i].InputPreview = procutil.TruncateUTF8Bytes(cp.ToolCalls[i].InputPreview, limits[1])
			cp.ToolCalls[i].OutputPreview = procutil.TruncateUTF8Bytes(cp.ToolCalls[i].OutputPreview, limits[1])
		}
		b, err = json.Marshal(cp)
		if err != nil {
			return nil, err
		}
		if len(b) <= maxBytes {
			s := string(b)
			return &s, nil
		}
	}

	// Pass 2: trim reasoning and cumulative thinking step texts together to fit budget while preserving tool summaries.
	origReasoning := cp.Reasoning
	var origSteps []acp.TurnStepTrace
	hasThinkingStepText := false
	if len(cp.Steps) > 0 {
		origSteps = make([]acp.TurnStepTrace, len(cp.Steps))
		copy(origSteps, cp.Steps)
		for _, st := range cp.Steps {
			if st.Kind == "thinking" && st.Text != "" {
				hasThinkingStepText = true
				break
			}
		}
	}
	if origReasoning != "" || hasThinkingStepText {
		baseNoThought := cp
		baseNoThought.Reasoning = ""
		if len(cp.Steps) > 0 {
			baseSteps := make([]acp.TurnStepTrace, len(cp.Steps))
			copy(baseSteps, cp.Steps)
			for i := range baseSteps {
				if baseSteps[i].Kind == "thinking" {
					baseSteps[i].Text = ""
				}
			}
			baseNoThought.Steps = baseSteps
		}
		baseBytes, merr := json.Marshal(baseNoThought)
		if merr != nil {
			return nil, merr
		}
		if len(baseBytes) < maxBytes {
			budget := maxBytes - len(baseBytes)
			// Account for JSON escaping overhead iteratively.
			for budget > 0 {
				cp.Reasoning = trimThoughtTextToBudget(origReasoning, origSteps, cp.Steps, budget)
				b, err = json.Marshal(cp)
				if err != nil {
					return nil, err
				}
				if len(b) <= maxBytes {
					s := string(b)
					return &s, nil
				}
				curThoughtBytes := len(cp.Reasoning)
				for _, st := range cp.Steps {
					if st.Kind == "thinking" {
						curThoughtBytes += len(st.Text)
					}
				}
				excess := len(b) - maxBytes
				if excess < 64 {
					excess = 64
				}
				nextBudget := curThoughtBytes - excess
				if nextBudget >= budget {
					nextBudget = budget - excess
				}
				budget = nextBudget
			}
		}
		cp.Reasoning = ""
		for i := range cp.Steps {
			if cp.Steps[i].Kind == "thinking" {
				cp.Steps[i].Text = ""
			}
		}
		b, err = json.Marshal(cp)
		if err != nil {
			return nil, err
		}
		if len(b) <= maxBytes {
			s := string(b)
			return &s, nil
		}
	}

	// Pass 3: trim trailing tool calls if there are still too many, dropping pruned tool IDs from Steps.
	for len(cp.ToolCalls) > 0 {
		cp.ToolCalls = cp.ToolCalls[:len(cp.ToolCalls)/2]
		cp.Steps = coalesceAdjacentTextSteps(filterStepsToKeptTools(cp.Steps, cp.ToolCalls))
		b, err = json.Marshal(cp)
		if err != nil {
			return nil, err
		}
		if len(b) <= maxBytes {
			s := string(b)
			return &s, nil
		}
	}

	// Final minimal fallback: preserve steer and coalesced text markers when steer steps exist
	// and fit within maxBytes, falling back to steer-only if both don't fit, then minimal.
	// When 0 steer steps exist, omit Steps since all thinking and tool steps have been dropped.
	minimal := acp.TurnTrace{
		V:           cp.V,
		TurnSeq:     cp.TurnSeq,
		UpdateSeq:   cp.UpdateSeq,
		Phase:       cp.Phase,
		StartedAtMS: cp.StartedAtMS,
		ThinkingMS:  cp.ThinkingMS,
		DurationMS:  cp.DurationMS,
		Usage:       cp.Usage,
		ContextPct:  cp.ContextPct,
	}
	var steerAndTextSteps []acp.TurnStepTrace
	var steerSteps []acp.TurnStepTrace
	for _, st := range cp.Steps {
		if st.Kind == "steer" || st.Kind == "text" {
			steerAndTextSteps = append(steerAndTextSteps, st)
		}
		if st.Kind == "steer" {
			steerSteps = append(steerSteps, st)
		}
	}
	if len(steerSteps) == 0 {
		minimal.Steps = nil
		b, err = json.Marshal(minimal)
		if err != nil {
			return nil, err
		}
		s := string(b)
		return &s, nil
	}
	steerAndTextSteps = coalesceAdjacentTextSteps(steerAndTextSteps)
	if len(steerAndTextSteps) > 0 {
		withMarkers := minimal
		withMarkers.Steps = steerAndTextSteps
		mb, merr := json.Marshal(withMarkers)
		if merr != nil {
			return nil, merr
		}
		if len(mb) <= maxBytes {
			s := string(mb)
			return &s, nil
		}
	}
	if len(steerSteps) < len(steerAndTextSteps) {
		withSteers := minimal
		withSteers.Steps = steerSteps
		sb, serr := json.Marshal(withSteers)
		if serr != nil {
			return nil, serr
		}
		if len(sb) <= maxBytes {
			s := string(sb)
			return &s, nil
		}
	}
	minimal.Steps = nil
	b, err = json.Marshal(minimal)
	if err != nil {
		return nil, err
	}
	s := string(b)
	return &s, nil
}
