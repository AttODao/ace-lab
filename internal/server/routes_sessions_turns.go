package server

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/knowledge"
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
		if s.acp != nil {
			dr, serr := s.acp.Steer(ctx, id, content)
			if serr == nil {
				if dr.Mode == "steer" {
					steerPayload, _ := s.buildUserMessagePayload(nil, clientID)
					if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
						SessionID:   id,
						TurnSeq:     row.TurnCount,
						Layer:       1,
						Kind:        "user_steer",
						SummaryText: content,
						PayloadJSON: steerPayload,
						CreatedAt:   nowUnix,
					}); eerr != nil {
						s.reportErr(eerr)
					}
					resp := map[string]any{
						"delivery": "steer",
						"status":   "steered",
					}
					if clientID != "" {
						resp["client_id"] = clientID
					}
					s.writeJSON(w, http.StatusOK, resp)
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
			newTurn := row.TurnCount + 1
			payloadJSON, payloadBlob := s.buildUserMessagePayload(normHashes, clientID)
			seq, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
				SessionID:         id,
				TurnSeq:           newTurn,
				Layer:             1,
				Kind:              "user_message",
				SummaryText:       content,
				PayloadJSON:       payloadJSON,
				PayloadBlobSHA256: payloadBlob,
				CreatedAt:         nowUnix,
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
			s.dispatchTurnAsync(row, content, normHashes)
			resp := map[string]any{
				"delivery":  "send",
				"event_seq": seq,
				"status":    "accepted",
			}
			if clientID != "" {
				resp["client_id"] = clientID
			}
			s.writeJSON(w, http.StatusAccepted, resp)
			return
		}

		if row.AttentionState == "running" || row.AttentionState == "waiting_exec" {
			qid, qerr := s.enqueuePrompt(ctx, id, "queue", content, normHashes, nowUnix)
			if qerr != nil {
				writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
				return
			}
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
	if _, uerr := s.store.Writer().ExecContext(context.Background(),
		`UPDATE sessions SET attention_state = 'errored', attention_summary = ?, updated_at = ? WHERE id = ? AND attention_state = 'running';`,
		summary, s.clock.Now().Unix(), sessionID,
	); uerr != nil {
		s.reportErr(uerr)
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

func (s *Server) loadReplayHistory(ctx context.Context, sessionID string, beforeTurn int) []acp.TurnRecord {
	if beforeTurn <= 1 || s.store == nil {
		return nil
	}
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT turn_seq, kind, summary_text
		FROM events
		WHERE session_id = ? AND turn_seq > 0 AND turn_seq < ? AND kind IN ('user_message', 'user_steer', 'handoff_reply', 'probe_result', 'assistant_message')
		ORDER BY turn_seq ASC, seq ASC;`,
		sessionID, beforeTurn,
	)
	if err != nil {
		s.reportErr(err)
		return nil
	}
	var records []acp.TurnRecord
	idxByTurn := make(map[int]int)
	for rows.Next() {
		var tseq int
		var kind, summary string
		if serr := rows.Scan(&tseq, &kind, &summary); serr != nil {
			s.reportErr(errors.Join(serr, rows.Close()))
			return nil
		}
		idx, exists := idxByTurn[tseq]
		if !exists {
			idx = len(records)
			idxByTurn[tseq] = idx
			records = append(records, acp.TurnRecord{TurnSeq: tseq})
		}
		switch kind {
		case "user_message", "user_steer", "handoff_reply", "probe_result":
			if records[idx].UserPrompt == "" {
				records[idx].UserPrompt = summary
			} else {
				records[idx].UserPrompt += "\n" + summary
			}
		case "assistant_message":
			if records[idx].Assistant == "" {
				records[idx].Assistant = summary
			} else {
				records[idx].Assistant += "\n" + summary
			}
		}
	}
	if rerr := rows.Err(); rerr != nil {
		s.reportErr(errors.Join(rerr, rows.Close()))
		return nil
	}
	if cerr := rows.Close(); cerr != nil {
		s.reportErr(cerr)
	}
	return records
}

func isFlowWorkerSession(row sessionRow) bool {
	return row.Source == "flow" || (row.FlowNodeID != nil && strings.TrimSpace(*row.FlowNodeID) != "")
}

func isInteractiveSession(row sessionRow) bool {
	return !isFlowWorkerSession(row) && (row.Source == "web" || row.Source == "handoff")
}

func shouldApplyAgentLanguage(row sessionRow) bool {
	return isInteractiveSession(row) || (!isFlowWorkerSession(row) && row.Source == "incident")
}

func (s *Server) buildACPSessionConfig(row sessionRow, engSpec config.EngineSpec, prof config.ModelBehaviorProfile, pctx policy.SessionContext, ipcToken string, interactive bool) acp.SessionConfig {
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
	loaded, err := knowledge.LoadSessionKnowledge(s.cfg.KnowledgeDir, s.configDir, row.WorktreePath)
	if err != nil {
		s.reportErr(err)
		loaded = knowledge.LoadedKnowledge{}
	}
	var agentLang string
	if shouldApplyAgentLanguage(row) {
		curSettings, _ := s.CurrentSettings()
		agentLang = curSettings.AgentLanguage
	}
	return acp.SessionConfig{
		SessionID:      row.ID,
		EngineID:       row.EngineID,
		EngineSpec:     engSpec,
		ModelID:        row.ModelID,
		Effort:         row.Effort,
		RoleID:         config.RoleID(row.RoleID),
		Profile:        prof,
		WorktreePath:   row.WorktreePath,
		ACPSessionRef:  acpRef,
		StaticPrefix:   knowledge.BuildKnowledgeStaticPrefix(prof.PromptOverlay.StaticPrefixAddendum, loaded, interactive),
		KnowledgeRules: loaded.PathGatedRules,
		AgentLanguage:  agentLang,
		ACECommand:     aceBin,
		HookBinary:     aceBin,
		IPCSock:        ipcSock,
		IPCToken:       ipcToken,
		RuntimeDir:     s.cfg.RuntimeDir,
		Mode:           row.Mode,
		UnattendedMode: row.UnattendedMode,
		PolicyContext:  pctx,
		Callbacks:      callbacks,
	}
}

func (s *Server) dispatchTurnAsync(row sessionRow, prompt string, attachmentHashes []string) {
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
	interactive := isInteractiveSession(row)
	isFlowWorker := row.Source == "flow" || (row.FlowNodeID != nil && strings.TrimSpace(*row.FlowNodeID) != "")
	if s.mcp != nil {
		if created {
			if rerr := s.mcp.RegisterSession(row.ID, ipcToken, &mcp.SessionState{
				Policy:       pctx,
				Profile:      prof,
				TurnSeq:      row.TurnCount,
				IsFlowWorker: isFlowWorker,
				Interactive:  interactive,
			}); rerr != nil {
				s.clearIPCToken(row.ID)
				s.reportErr(rerr)
				s.markSessionErrored(row.ID, rerr.Error())
				return
			}
		} else if !s.mcp.AdvanceTurn(row.ID, row.TurnCount) {
			if rerr := s.mcp.RegisterSession(row.ID, ipcToken, &mcp.SessionState{
				Policy:       pctx,
				Profile:      prof,
				TurnSeq:      row.TurnCount,
				IsFlowWorker: isFlowWorker,
				Interactive:  interactive,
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
	if rerr := s.acp.RegisterSession(s.buildACPSessionConfig(row, engSpec, prof, pctx, ipcToken, interactive)); rerr != nil {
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
		curRow := row
		curTurn := row.TurnCount
		curPrompt := prompt
		curHashes := append([]string(nil), attachmentHashes...)
		for {
			if werr := s.acp.WaitTurnDone(s.bgCtx, row.ID); werr != nil {
				return
			}
			if freshRow, lerr := s.loadSessionRow(s.bgCtx, row.ID); lerr == nil {
				curRow = freshRow
			}
			images, textNotes := s.buildAttachmentPromptInputs(s.bgCtx, curHashes)
			effectivePrompt := curPrompt
			if len(textNotes) > 0 {
				effectivePrompt = effectivePrompt + "\n\n" + strings.Join(textNotes, "\n\n")
			}
			reanchorVars := s.buildReanchorVars(s.bgCtx, curRow)
			var replayHistory []acp.TurnRecord
			if curTurn > 1 {
				replayHistory = s.loadReplayHistory(s.bgCtx, row.ID, curTurn)
			}
			res, terr := s.acp.RunTurn(s.bgCtx, acp.TurnRequest{
				SessionID:    row.ID,
				TurnSeq:      curTurn,
				UserPrompt:   effectivePrompt,
				Images:       images,
				ReanchorVars: reanchorVars,
				History:      replayHistory,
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
			var tracePayloadJSON *string
			if res.Trace != nil {
				pj, merr := marshalCappedTurnTrace(res.Trace, maxPersistedTurnTraceBytes)
				if merr != nil {
					s.reportErr(merr)
				} else {
					tracePayloadJSON = pj
				}
				if res.Trace.ContextPct > 0 {
					if _, uerr := s.store.Writer().ExecContext(context.Background(),
						`UPDATE sessions SET context_usage_pct = ?, updated_at = ? WHERE id = ?;`,
						res.Trace.ContextPct, nowUnix, row.ID,
					); uerr != nil {
						s.reportErr(uerr)
					}
				}
			}
			if _, eerr := s.recordAndPublishEvent(context.Background(), db.EventRecord{
				SessionID:   row.ID,
				TurnSeq:     curTurn,
				Layer:       1,
				Kind:        "assistant_message",
				SummaryText: res.AssistantText,
				PayloadJSON: tracePayloadJSON,
				CreatedAt:   nowUnix,
			}); eerr != nil {
				s.reportErr(eerr)
			}

			if s.IsDraining() || s.bgCtx.Err() != nil {
				return
			}
			var attnState string
			var dbTurnCount int
			if qerr := s.store.Reader().QueryRowContext(context.Background(),
				`SELECT attention_state, turn_count FROM sessions WHERE id = ?;`, row.ID,
			).Scan(&attnState, &dbTurnCount); qerr != nil {
				s.reportErr(qerr)
				return
			}
			if attnState != "running" || dbTurnCount != curTurn {
				return
			}

			if freshRow, lerr := s.loadSessionRow(s.bgCtx, row.ID); lerr == nil {
				curRow = freshRow
			}
			var nextItem acp.QueuedPrompt
			var dequeued bool
			for {
				peekID, peeked, hasItem, perr := s.peekNextPromptItem(s.bgCtx, row.ID)
				if perr != nil {
					s.reportErr(perr)
					break
				}
				if !hasItem {
					break
				}
				if s.quota != nil {
					if _, qerr := s.quota.CheckBeforeTurn(s.bgCtx, curRow.EngineID, curRow.ModelID); qerr != nil {
						if _, eerr := s.recordAndPublishEvent(context.Background(), db.EventRecord{
							SessionID:   row.ID,
							TurnSeq:     curTurn,
							Layer:       1,
							Kind:        "error",
							SummaryText: qerr.Error(),
							CreatedAt:   s.clock.Now().Unix(),
						}); eerr != nil {
							s.reportErr(eerr)
						}
						s.markSessionErrored(row.ID, qerr.Error())
						return
					}
				}
				res, derr := s.store.Writer().ExecContext(context.Background(),
					`DELETE FROM prompt_queue WHERE id = ? AND session_id = ?;`,
					peekID, row.ID,
				)
				if derr != nil {
					s.reportErr(derr)
					break
				}
				affected, aerr := res.RowsAffected()
				if aerr != nil {
					s.reportErr(aerr)
					break
				}
				if affected == 0 {
					// Queued item was concurrently cancelled before dispatch; inspect next item.
					continue
				}
				nextItem = peeked
				dequeued = true
				break
			}
			if !dequeued {
				break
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
			var nextPayloadJSON, nextPayloadBlob *string
			if len(nextItem.AttachmentHashes) > 0 {
				pb := nextItem.AttachmentHashes[0]
				nextPayloadBlob = &pb
				if b, merr := json.Marshal(map[string]any{"attachment_hashes": nextItem.AttachmentHashes}); merr == nil {
					pj := string(b)
					nextPayloadJSON = &pj
				} else {
					s.reportErr(merr)
				}
			}
			if _, eerr := s.recordAndPublishEvent(context.Background(), db.EventRecord{
				SessionID:         row.ID,
				TurnSeq:           curTurn,
				Layer:             1,
				Kind:              "user_message",
				SummaryText:       nextItem.Content,
				PayloadJSON:       nextPayloadJSON,
				PayloadBlobSHA256: nextPayloadBlob,
				CreatedAt:         nextNow,
			}); eerr != nil {
				s.reportErr(eerr)
			}
			if s.mcp != nil {
				s.mcp.AdvanceTurn(row.ID, curTurn)
			}
			curPrompt = nextItem.Content
			curHashes = nextItem.AttachmentHashes
		}
		if _, uerr := s.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'idle', updated_at = ? WHERE id = ? AND attention_state = 'running' AND turn_count = ?;`,
			s.clock.Now().Unix(), row.ID, curTurn,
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
	res, uerr := s.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'idle', execution_lease_id = NULL, updated_at = ? WHERE id = ? AND attention_state IN ('running', 'waiting_exec');`,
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
	if affected > 0 {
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
		cp.Steps = filterStepsToKeptTools(cp.Steps, cp.ToolCalls)
		b, err = json.Marshal(cp)
		if err != nil {
			return nil, err
		}
		if len(b) <= maxBytes {
			s := string(b)
			return &s, nil
		}
	}

	// Final minimal fallback: preserve steer markers if they still fit within maxBytes.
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
	var steerSteps []acp.TurnStepTrace
	for _, st := range cp.Steps {
		if st.Kind == "steer" {
			steerSteps = append(steerSteps, st)
		}
	}
	if len(steerSteps) > 0 {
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
	b, err = json.Marshal(minimal)
	if err != nil {
		return nil, err
	}
	s := string(b)
	return &s, nil
}
