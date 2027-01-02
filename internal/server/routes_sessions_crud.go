package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/oklog/ulid/v2"
)

func (s *Server) registerSessionRoutes() {
	s.mux.HandleFunc("GET /api/v1/sessions", s.handleListSessions)
	s.mux.HandleFunc("POST /api/v1/sessions", s.handleCreateSession)
	s.mux.HandleFunc("GET /api/v1/sessions/{id}", s.handleGetSession)
	s.mux.HandleFunc("PATCH /api/v1/sessions/{id}", s.handlePatchSession)
	s.mux.HandleFunc("DELETE /api/v1/sessions/{id}", s.handleDeleteSession)

	s.mux.HandleFunc("GET /api/v1/sessions/{id}/side-session", s.handleGetSideSession)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/side-session", s.handleCreateOrGetSideSession)
	s.mux.HandleFunc("DELETE /api/v1/sessions/{id}/side-session", s.handleDeleteSideSession)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/messages", s.handlePostMessage)
	s.mux.HandleFunc("DELETE /api/v1/sessions/{id}/queue/{queue_id}", s.handleDeletePromptQueueItem)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/handoff-reply", s.handleHandoffReply)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/stop", s.handleStopSession)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/unlock", s.handleUnlockSession)
	s.mux.HandleFunc("PATCH /api/v1/sessions/{id}/model", s.handlePatchSessionModel)
	s.mux.HandleFunc("PATCH /api/v1/sessions/{id}/project", s.handlePatchSessionProject)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/rewind", s.handleRewindSession)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/handoff", s.handleHandoffSession)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/compact", s.handleCompactSession)
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/evidence", s.handleGetEvidence)
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/files", s.handleListSessionFiles)
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/file", s.handleGetSessionFile)
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/file/raw", s.handleGetSessionFileRaw)

	s.mux.HandleFunc("POST /api/v1/workers/stop-all", s.handleStopAllWorkers)
}

func (s *Server) projectConfigByID(id string) (config.ProjectConfig, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return config.ProjectConfig{}, false
	}
	if s.store != nil {
		var pc config.ProjectConfig
		var tagsJSON string
		var pinned, planRounds, implRounds sql.NullInt64
		err := s.store.Reader().QueryRowContext(context.Background(), `
			SELECT id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, pinned_rank, plan_swarm_review_rounds, impl_swarm_review_rounds
			FROM projects
			WHERE id = ?;`, id,
		).Scan(&pc.ID, &pc.Monogram, &pc.CategoryGlyph, &pc.DisplayName, &pc.RootPath, &tagsJSON, &pc.AccentToken, &pinned, &planRounds, &implRounds)
		if err == nil {
			if tagsJSON != "" {
				if jerr := json.Unmarshal([]byte(tagsJSON), &pc.CapabilityTags); jerr != nil {
					pc.CapabilityTags = []string{}
				}
			}
			if pc.CapabilityTags == nil {
				pc.CapabilityTags = []string{}
			}
			if pinned.Valid {
				v := int(pinned.Int64)
				pc.PinnedRank = &v
			}
			pc.PlanSwarmReviewRounds = nullIntPtr(planRounds)
			pc.ImplSwarmReviewRounds = nullIntPtr(implRounds)
			return pc, true
		}
		if !errors.Is(err, sql.ErrNoRows) {
			s.reportErr(fmt.Errorf("server: query project %s: %w", id, err))
		}
		if deleted, derr := s.store.LoadDeletedProjectIDs(context.Background()); derr != nil {
			s.reportErr(derr)
		} else if deleted[id] {
			return config.ProjectConfig{}, false
		}
	}
	for _, p := range s.cfg.Projects {
		if p.ID == id {
			return p, true
		}
	}
	return config.ProjectConfig{}, false
}

func (s *Server) findRoleBinding(roleID string) (config.RoleBinding, bool) {
	if b, ok := s.bundle.Routing.Roles[config.RoleID(roleID)]; ok {
		return b, true
	}
	if b, ok := s.bundle.Routing.OptionalProfiles[roleID]; ok {
		return b, true
	}
	return config.RoleBinding{}, false
}

func (s *Server) resolveDefaultEffort(engineID, modelID string, roleBinding *config.RoleBinding) string {
	if roleBinding != nil && engineID == roleBinding.Engine && modelID == roleBinding.Model {
		if eff := strings.TrimSpace(roleBinding.DefaultEffort); eff != "" {
			return eff
		}
	}
	effBundle := s.effectiveBundle()
	if cat, ok := effBundle.FindModelCatalogEntry(engineID, modelID); ok {
		return strings.TrimSpace(cat.DefaultEffort)
	}
	return ""
}

func (s *Server) buildPolicyContext(ctx context.Context, row sessionRow) policy.SessionContext {
	var linkedPaths []string
	var linkedIDs []string
	if row.LinkedProjectIDs != "" && row.LinkedProjectIDs != "[]" {
		if err := json.Unmarshal([]byte(row.LinkedProjectIDs), &linkedIDs); err == nil {
			for _, lid := range linkedIDs {
				if pc, ok := s.projectConfigByID(lid); ok && pc.RootPath != "" {
					linkedPaths = append(linkedPaths, pc.RootPath)
				} else {
					var rp string
					if qerr := s.store.Reader().QueryRowContext(ctx, `SELECT root_path FROM projects WHERE id = ?;`, lid).Scan(&rp); qerr == nil && rp != "" {
						linkedPaths = append(linkedPaths, rp)
					}
				}
			}
		}
	}
	_, skillsMountDir := acp.SessionSkillsAddDir(s.cfg.RuntimeDir, row.ID)
	pctx := policy.SessionContext{
		SessionID:               row.ID,
		PrimaryProjectID:        row.PrimaryProjectID,
		WorktreePath:            row.WorktreePath,
		LinkedProjectPaths:      linkedPaths,
		SkillsMountDir:          skillsMountDir,
		Mode:                    row.Mode,
		EditStrategyMode:        "fuzzy_4stage",
		BlockShellFileMutation:  true,
		ConsecutiveGateFailures: row.ConsecutiveGateFailures,
	}
	syncPolicyWithEffectiveProfile(&pctx, s.EffectiveProfile(row.BehaviorProfileID, row.EngineID, row.ModelID))
	return pctx
}

func (s *Server) worktreesRoot() string {
	return filepath.Join(s.cfg.DataDir, "worktrees")
}

func (s *Server) scratchDirForSession(sessionID string) string {
	return filepath.Join(s.cfg.DataDir, "scratch", sessionID)
}

func (s *Server) isModelDisallowed(modelID string) (bool, error) {
	for _, pat := range s.bundle.Routing.DisallowModels {
		ok, err := glob.MatchGlobstar(pat, modelID)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func (s *Server) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	afterSeq, err := parseAfterSeq(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	projMap, projList, err := s.loadProjectMap(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	// One read-only SQLite transaction pins a single MVCC snapshot so sessions,
	// events_delta and latest_seq are always mutually consistent.
	tx, err := s.store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	txOpen := true
	closeSnapshot := func() error {
		if !txOpen {
			return nil
		}
		txOpen = false
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			return fmt.Errorf("server: rollback bootstrap snapshot: %w", rerr)
		}
		return nil
	}
	defer func() {
		if cerr := closeSnapshot(); cerr != nil {
			s.reportErr(cerr)
		}
	}()

	rows, err := s.queryAllSessionsWith(ctx, tx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	queryLatestSeq := func() (int64, error) {
		var seq int64
		if qerr := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events;`).Scan(&seq); qerr != nil {
			// Report the detailed SQLite error internally but return a sanitized
			// message so internal errors are not leaked in the HTTP response.
			s.reportErr(fmt.Errorf("server: query latest seq: %w", qerr))
			return 0, errors.New("failed to query latest seq")
		}
		return seq, nil
	}
	hasMore := false
	var eventsDelta []eventView
	var latestSeq int64
	if afterSeq > 0 {
		eventsDelta, err = s.queryEventsAfterWith(ctx, tx, afterSeq, 501)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
		if len(eventsDelta) > 500 {
			hasMore = true
			eventsDelta = eventsDelta[:500]
			latestSeq = eventsDelta[len(eventsDelta)-1].Seq
		} else if latestSeq, err = queryLatestSeq(); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
	} else {
		if latestSeq, err = queryLatestSeq(); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
	}
	// Release the snapshot before hydrating payload text or loading unrelated
	// bootstrap payloads, so the reader pool is never held across extra reads.
	if cerr := closeSnapshot(); cerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", cerr.Error())
		return
	}
	if eventsDelta == nil {
		eventsDelta = []eventView{}
	}
	s.hydrateEventViews(ctx, eventsDelta)

	general := generalBucketView{
		ID:          nil,
		Monogram:    "GN",
		DisplayName: "General",
		AccentToken: "neutral",
	}
	needsAttn := []sessionView{}
	activeNow := []sessionView{}
	recent := []sessionView{}
	offloadLeases := []map[string]string{}
	runningCount := 0

	projCounts := make(map[string]int)
	projAttn := make(map[string]int)
	for _, r := range rows {
		if isSideSessionRow(r) {
			continue
		}
		sv := s.toSessionView(r, projMap)
		if r.ExecutionLeaseID != nil && *r.ExecutionLeaseID != "" {
			offloadLeases = append(offloadLeases, map[string]string{
				"session_id": r.ID,
				"lease_id":   *r.ExecutionLeaseID,
			})
		}
		isFlowWorker := isFlowWorkerSessionRow(r)
		isAttn := !isFlowWorker && (r.AttentionState == "handoff" || r.AttentionState == "blocked" || r.AttentionState == "errored")
		if r.AttentionState == "running" || r.AttentionState == "waiting_exec" {
			runningCount++
		}
		if r.AttentionState != "archived" {
			if r.PrimaryProjectID == nil || *r.PrimaryProjectID == "" {
				general.SessionCount++
				if isAttn {
					general.NeedsAttentionCount++
				}
			} else {
				projCounts[*r.PrimaryProjectID]++
				if isAttn {
					projAttn[*r.PrimaryProjectID]++
				}
			}
		}
		switch r.AttentionState {
		case "handoff", "blocked", "errored":
			if isFlowWorker {
				recent = append(recent, sv)
			} else {
				needsAttn = append(needsAttn, sv)
			}
		case "running", "waiting_exec":
			activeNow = append(activeNow, sv)
		case "archived":
			// Excluded from active sidebar hydration.
		default:
			recent = append(recent, sv)
		}
	}
	for i := range projList {
		projList[i].SessionCount = projCounts[projList[i].ID]
		projList[i].NeedsAttentionCount = projAttn[projList[i].ID]
	}
	if projList == nil {
		projList = []projectView{}
	}

	flows, err := s.listFlowSummaries(ctx, true)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	swarms := []mcp.SwarmRunSummary{}
	activeSwarms := 0
	if s.swarm != nil {
		listed, serr := s.swarm.ListRuns(ctx, false, "", 50)
		if serr != nil {
			s.reportErr(serr)
		} else if len(listed) > 0 {
			swarms = listed
		}
		activeSwarms = s.swarm.ActiveRunCount()
	}

	var quotaSnap []quota.Status
	if s.quota != nil {
		quotaSnap = s.quota.Snapshot()
	}
	if quotaSnap == nil {
		quotaSnap = []quota.Status{}
	}
	quotaBuckets := s.quotaBucketsTelemetry(ctx)
	if quotaBuckets == nil {
		quotaBuckets = []quota.BucketTelemetry{}
	}

	warmWorkers := 0
	if s.acp != nil {
		warmWorkers = s.acp.ActiveWarmWorkers()
	}
	effWarm, _, _ := s.EffectiveConcurrency()
	curSettings, settingsRev := s.CurrentSettings()
	promptDrafts, sessionInputs := s.loadSharedDraftsPayload(ctx)

	s.writeJSON(w, http.StatusOK, map[string]any{
		"projects":       projList,
		"general_bucket": general,
		"workers_summary": map[string]int{
			"warm":          warmWorkers,
			"max_warm":      effWarm,
			"running":       runningCount,
			"active_swarms": activeSwarms,
		},
		"quota":          quotaSnap,
		"quota_buckets":  quotaBuckets,
		"offload_leases": offloadLeases,
		"sessions": map[string]any{
			"needs_attention": needsAttn,
			"active_now":      activeNow,
			"recent":          recent,
		},
		"active_flows":       flows,
		"swarms":             swarms,
		"available_models":   s.writableAvailableModelViews(),
		"settings":           curSettings,
		"settings_revision":  settingsRev,
		"default_chat_model": s.defaultChatModelView(curSettings),
		"prompt_drafts":      promptDrafts,
		"session_inputs":     sessionInputs,
		"events_delta":       eventsDelta,
		"has_more":           hasMore,
		"latest_seq":         latestSeq,
	})
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectFilter := strings.TrimSpace(r.URL.Query().Get("project"))
	if projectFilter == "" {
		projectFilter = "ALL"
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	includeArchive := false
	if raw := strings.TrimSpace(r.URL.Query().Get("include_archive")); raw != "" {
		switch strings.ToLower(raw) {
		case "true", "1":
			includeArchive = true
		case "false", "0":
			includeArchive = false
		default:
			writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid include_archive value")
			return
		}
	}
	excludeFlow := false
	if raw := strings.TrimSpace(r.URL.Query().Get("exclude_flow")); raw != "" {
		switch strings.ToLower(raw) {
		case "true", "1":
			excludeFlow = true
		case "false", "0":
			excludeFlow = false
		default:
			writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid exclude_flow value")
			return
		}
	}

	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	allRows, err := s.queryAllSessions(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	var matchedIDs map[string]bool
	lowerQuery := strings.ToLower(query)
	if query != "" {
		hits, serr := s.store.SearchEvents(ctx, "ALL", query)
		if serr != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", serr.Error())
			return
		}
		matchedIDs = make(map[string]bool, len(hits))
		for _, h := range hits {
			matchedIDs[h.SessionID] = true
		}
	}

	results := []sessionView{}
	for _, row := range allRows {
		if isSideSessionRow(row) {
			continue
		}
		if !includeArchive && row.AttentionState == "archived" {
			continue
		}
		if excludeFlow && isFlowWorkerSessionRow(row) {
			continue
		}
		sv := s.toSessionView(row, projMap)
		if projectFilter != "ALL" {
			if projectFilter == "GENERAL" {
				if row.PrimaryProjectID != nil && *row.PrimaryProjectID != "" {
					continue
				}
			} else if !sessionMatchesMonogram(sv, projectFilter, projMap) {
				continue
			}
		}
		if matchedIDs != nil {
			if !matchedIDs[row.ID] && !strings.Contains(strings.ToLower(row.Title), lowerQuery) {
				continue
			}
		}
		results = append(results, sv)
	}

	if includeArchive && s.store.Archive() != nil {
		archViews, aerr := s.queryArchiveSessions(ctx, projectFilter, query, excludeFlow)
		if aerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "archive_error", aerr.Error())
			return
		}
		results = append(results, archViews...)
	}

	// Non-archived rows always sort before archived rows; pinned non-archived sessions float to
	// the top (newest pin first), then the historical updated_at DESC, id ASC ordering — identical
	// to the SQL ordering in queryAllSessions. Archived rows are never treated as pinned.
	pinnedTS := func(v sessionView) int64 {
		if !v.Pinned || v.PinnedAt == nil {
			return 0
		}
		return *v.PinnedAt
	}
	sort.Slice(results, func(i, j int) bool {
		a, b := results[i], results[j]
		if a.Archived != b.Archived {
			return b.Archived
		}
		if a.Pinned != b.Pinned {
			return a.Pinned
		}
		if ap, bp := pinnedTS(a), pinnedTS(b); ap != bp {
			return ap > bp
		}
		if a.UpdatedAt != b.UpdatedAt {
			return a.UpdatedAt > b.UpdatedAt
		}
		return a.ID < b.ID
	})
	s.writeJSON(w, http.StatusOK, map[string]any{
		"sessions": results,
	})
}

const duplicateActiveSessionWindowSec int64 = 15

func validateOptionalClientToken(field, raw string) (string, error) {
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '/' || c == '\\' || c < 0x20 || c == 0x7f {
			return "", fmt.Errorf("%s contains invalid characters", field)
		}
	}
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	if len(v) > 128 {
		return "", fmt.Errorf("%s must be at most 128 characters", field)
	}
	return v, nil
}

func computeSessionCreateRequestHash(
	primaryProjectID string,
	linkedProjectIDs []string,
	mode string,
	unattendedMode bool,
	taskKind string,
	roleID string,
	engineID string,
	modelID string,
	effort string,
	behaviorProfileID string,
	initialMessage string,
	attachmentHashes []string,
	planSwarmReviewRounds *int,
	implSwarmReviewRounds *int,
) string {
	if linkedProjectIDs == nil {
		linkedProjectIDs = []string{}
	}
	if attachmentHashes == nil {
		attachmentHashes = []string{}
	}
	payload := struct {
		PrimaryProjectID      string   `json:"primary_project_id"`
		LinkedProjectIDs      []string `json:"linked_project_ids"`
		Mode                  string   `json:"mode"`
		UnattendedMode        bool     `json:"unattended_mode"`
		TaskKind              string   `json:"task_kind"`
		RoleID                string   `json:"role_id"`
		EngineID              string   `json:"engine_id"`
		ModelID               string   `json:"model_id"`
		Effort                string   `json:"effort"`
		BehaviorProfileID     string   `json:"behavior_profile_id"`
		InitialMessage        string   `json:"initial_message"`
		AttachmentHashes      []string `json:"attachment_hashes"`
		PlanSwarmReviewRounds *int     `json:"plan_swarm_review_rounds"`
		ImplSwarmReviewRounds *int     `json:"impl_swarm_review_rounds"`
	}{
		PrimaryProjectID:      strings.TrimSpace(primaryProjectID),
		LinkedProjectIDs:      linkedProjectIDs,
		Mode:                  mode,
		UnattendedMode:        unattendedMode,
		TaskKind:              taskKind,
		RoleID:                roleID,
		EngineID:              engineID,
		ModelID:               modelID,
		Effort:                effort,
		BehaviorProfileID:     behaviorProfileID,
		InitialMessage:        strings.TrimSpace(initialMessage),
		AttachmentHashes:      attachmentHashes,
		PlanSwarmReviewRounds: planSwarmReviewRounds,
		ImplSwarmReviewRounds: implSwarmReviewRounds,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// lookupSessionCreateIdempotencyRequestHash returns the request hash recorded for the first
// candidate idempotency key that maps to a live session. ok reports that a row matched; an
// empty hash (legacy or hash-less rows) never conflicts with a new request.
func (s *Server) lookupSessionCreateIdempotencyRequestHash(ctx context.Context, keys []string) (string, bool, error) {
	return s.store.LookupSessionCreateIdempotencyRequestHash(ctx, keys)
}

// sessionCreateIdempotencyConflictTx reports whether the idempotency keys already resolve to a
// live session recorded for a different request hash. It re-runs the check inside the
// create-session writer transaction so a key claimed by a concurrent request between the
// pre-transaction lookup and the tx cannot silently replay a mismatched body.
func (s *Server) sessionCreateIdempotencyConflictTx(ctx context.Context, tx *sql.Tx, keys []string, requestHash string) (bool, error) {
	if strings.TrimSpace(requestHash) == "" {
		return false, nil
	}
	storedHash, found, err := s.store.LookupSessionCreateIdempotencyRequestHashTx(ctx, tx, keys)
	if err != nil {
		return false, err
	}
	if !found || storedHash == "" {
		return false, nil
	}
	return storedHash != requestHash, nil
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PrimaryProjectID      *string  `json:"primary_project_id"`
		LinkedProjectIDs      []string `json:"linked_project_ids"`
		Title                 string   `json:"title"`
		Mode                  string   `json:"mode"`
		UnattendedMode        *bool    `json:"unattended_mode"`
		TaskKind              string   `json:"task_kind"`
		RoleID                string   `json:"role_id"`
		ModelID               string   `json:"model_id"`
		EngineID              string   `json:"engine_id"`
		BehaviorProfileID     string   `json:"behavior_profile_id"`
		Effort                string   `json:"effort"`
		AttachmentHashes      []string `json:"attachment_hashes"`
		InitialMessage        *string  `json:"initial_message"`
		ClientID              string   `json:"client_id"`
		DraftID               string   `json:"draft_id"`
		IdempotencyKey        string   `json:"idempotency_key"`
		SourceClientID        string   `json:"source_client_id"`
		PlanSwarmReviewRounds *int     `json:"plan_swarm_review_rounds"`
		ImplSwarmReviewRounds *int     `json:"impl_swarm_review_rounds"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if req.PlanSwarmReviewRounds != nil && !config.IsValidSwarmReviewRounds(*req.PlanSwarmReviewRounds) {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_review_rounds", fmt.Sprintf("invalid plan_swarm_review_rounds %d (must be -1 or 0..%d)", *req.PlanSwarmReviewRounds, config.MaxSwarmReviewRounds))
		return
	}
	if req.ImplSwarmReviewRounds != nil && !config.IsValidSwarmReviewRounds(*req.ImplSwarmReviewRounds) {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_review_rounds", fmt.Sprintf("invalid impl_swarm_review_rounds %d (must be -1 or 0..%d)", *req.ImplSwarmReviewRounds, config.MaxSwarmReviewRounds))
		return
	}
	clientID := strings.TrimSpace(req.ClientID)
	draftID, err := validateOptionalClientToken("draft_id", req.DraftID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	bodyIdemKey, err := validateOptionalClientToken("idempotency_key", req.IdempotencyKey)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	headerIdemKey, err := validateOptionalClientToken("Idempotency-Key", r.Header.Get("Idempotency-Key"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	sourceClientID, err := validateOptionalClientToken("source_client_id", req.SourceClientID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if headerIdemKey != "" && bodyIdemKey != "" && headerIdemKey != bodyIdemKey {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "conflicting Idempotency-Key header and idempotency_key field")
		return
	}
	explicitIdemKey := headerIdemKey
	if explicitIdemKey == "" {
		explicitIdemKey = bodyIdemKey
	}
	candidateKeys := make([]string, 0, 3)
	appendCandidateKey := func(k string) {
		if k != "" && !slices.Contains(candidateKeys, k) {
			candidateKeys = append(candidateKeys, k)
		}
	}
	if explicitIdemKey != "" {
		appendCandidateKey("idem:" + explicitIdemKey)
	}
	if draftID != "" {
		appendCandidateKey("draft:" + draftID)
	}
	if clientID != "" {
		appendCandidateKey("client:" + clientID)
	}
	ctx := r.Context()
	curSettings, _ := s.CurrentSettings()

	unattended := curSettings.DefaultUnattended
	if req.UnattendedMode != nil {
		unattended = *req.UnattendedMode
	}

	mode := req.Mode
	if mode == "" {
		mode = curSettings.DefaultMode
		if mode == "" {
			mode = "act"
		}
	}
	if mode != "act" && mode != "ask_plan" {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_mode", "mode must be act or ask_plan")
		return
	}
	taskKind := req.TaskKind
	if taskKind == "" {
		taskKind = "general"
	}
	roleID := req.RoleID
	if roleID == "" {
		roleID = string(config.RoleImplementer)
	}
	reqEngine := strings.TrimSpace(req.EngineID)
	reqModel := strings.TrimSpace(req.ModelID)
	reqProfile := strings.TrimSpace(req.BehaviorProfileID)

	var binding config.RoleBinding
	var ok bool
	if reqModel == "" {
		switch roleID {
		case string(config.RoleImplementer):
			if eff, _, _, _, effOK := s.EffectiveFeatureBinding(config.FeatureSlotChat); effOK {
				binding, ok = eff, true
			}
		case string(config.RoleArchitect):
			if eff, _, _, _, effOK := s.EffectiveFeatureBinding(config.FeatureSlotArchitect); effOK {
				binding, ok = eff, true
			}
		}
	}
	if !ok {
		binding, ok = s.findRoleBinding(roleID)
	}
	if !ok {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_role", fmt.Sprintf("unknown role %q", roleID))
		return
	}

	effBundle := s.effectiveBundle()
	engineID := binding.Engine
	modelID := binding.Model
	profileID := binding.BehaviorProfile
	if reqModel != "" {
		modelID = reqModel
		if reqEngine == "" || reqProfile == "" {
			if cat, hasCat := effBundle.FindModelCatalogEntry(reqEngine, reqModel); hasCat {
				if reqEngine == "" && strings.TrimSpace(cat.Engine) != "" {
					engineID = strings.TrimSpace(cat.Engine)
				}
				if reqProfile == "" && strings.TrimSpace(cat.BehaviorProfile) != "" {
					profileID = strings.TrimSpace(cat.BehaviorProfile)
				}
			}
		}
	}
	if reqEngine != "" {
		engineID = reqEngine
	}
	if _, exists := s.bundle.Engines.Engines[engineID]; !exists {
		writeJSONError(w, http.StatusUnprocessableEntity, "unknown_engine", fmt.Sprintf("unknown engine %q", engineID))
		return
	}
	if reqProfile != "" {
		profileID = reqProfile
	}
	if _, exists := s.EffectiveProfileByID(profileID); !exists {
		writeJSONError(w, http.StatusUnprocessableEntity, "unknown_profile", fmt.Sprintf("unknown behavior_profile_id %q", profileID))
		return
	}
	if disallowed, derr := s.isModelDisallowed(modelID); derr != nil {
		writeJSONError(w, http.StatusInternalServerError, "config_error", derr.Error())
		return
	} else if disallowed {
		writeJSONError(w, http.StatusUnprocessableEntity, "disallowed_model", fmt.Sprintf("model %q is disallowed", modelID))
		return
	}
	effProf := s.EffectiveProfile(profileID, engineID, modelID)
	if mode == "act" && effProf.EditStrategy.Mode == "read_only" {
		profName := effProf.ProfileID
		if profName == "" {
			profName = profileID
		}
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_profile", fmt.Sprintf("behavior_profile %q is read_only and cannot be used in act mode", profName))
		return
	}

	cat, hasCat := effBundle.FindModelCatalogEntry(engineID, modelID)
	effort := strings.TrimSpace(req.Effort)
	if effort != "" {
		if !config.IsValidEffortLevel(effort) {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_effort", fmt.Sprintf("invalid effort %q", effort))
			return
		}
		if hasCat && (len(cat.Efforts) == 0 || !slices.Contains(cat.Efforts, effort)) {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_effort", fmt.Sprintf("effort %q is not supported by model %q", effort, modelID))
			return
		}
	} else {
		effort = s.resolveDefaultEffort(engineID, modelID, &binding)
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

	hasInitMsg := req.InitialMessage != nil && strings.TrimSpace(*req.InitialMessage) != ""
	writeIdempotentReplay := func(existingSessionID string, projMap map[string]projectView) bool {
		if projMap == nil {
			loaded, _, perr := s.loadProjectMap(ctx)
			if perr != nil {
				writeJSONError(w, http.StatusInternalServerError, "db_error", perr.Error())
				return true
			}
			projMap = loaded
		}
		existingRow, lerr := s.loadSessionRow(ctx, existingSessionID)
		if lerr != nil {
			if errors.Is(lerr, sql.ErrNoRows) || errors.Is(lerr, db.ErrSessionNotFound) {
				return false
			}
			writeJSONError(w, http.StatusInternalServerError, "db_error", lerr.Error())
			return true
		}
		w.Header().Set("X-Ace-Idempotent-Replay", "true")
		s.writeJSON(w, http.StatusOK, s.toSessionView(existingRow, projMap))
		return true
	}

	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	var primaryPtr *string
	if req.PrimaryProjectID != nil && strings.TrimSpace(*req.PrimaryProjectID) != "" {
		pid := strings.TrimSpace(*req.PrimaryProjectID)
		if _, exists := projMap[pid]; !exists {
			writeJSONError(w, http.StatusUnprocessableEntity, "unknown_project", fmt.Sprintf("unknown primary_project_id %q", pid))
			return
		}
		primaryPtr = &pid
	}
	dedupLinked := make([]string, 0, len(req.LinkedProjectIDs))
	seenLinked := make(map[string]bool)
	if primaryPtr != nil && req.LinkedProjectIDs == nil {
		for _, lid := range projMap[*primaryPtr].DefaultLinkedProjectIDs {
			lid = strings.TrimSpace(lid)
			if lid == "" || seenLinked[lid] || lid == *primaryPtr {
				continue
			}
			if _, exists := projMap[lid]; !exists {
				continue
			}
			seenLinked[lid] = true
			dedupLinked = append(dedupLinked, lid)
		}
	} else {
		for _, lid := range req.LinkedProjectIDs {
			lid = strings.TrimSpace(lid)
			if lid == "" || seenLinked[lid] || (primaryPtr != nil && lid == *primaryPtr) {
				continue
			}
			if _, exists := projMap[lid]; !exists {
				writeJSONError(w, http.StatusUnprocessableEntity, "unknown_project", fmt.Sprintf("unknown linked_project_id %q", lid))
				return
			}
			seenLinked[lid] = true
			dedupLinked = append(dedupLinked, lid)
		}
	}

	// The request hash covers every field that changes the created session, including the
	// per-session Swarm review round overrides, so a replay with a conflicting body is
	// detected instead of silently returning the earlier session.
	var requestHash string
	if hasInitMsg || len(candidateKeys) > 0 {
		primaryID := ""
		if primaryPtr != nil {
			primaryID = *primaryPtr
		}
		initMsg := ""
		if req.InitialMessage != nil {
			initMsg = strings.TrimSpace(*req.InitialMessage)
		}
		requestHash = computeSessionCreateRequestHash(
			primaryID,
			dedupLinked,
			mode,
			unattended,
			taskKind,
			roleID,
			engineID,
			modelID,
			effort,
			profileID,
			initMsg,
			normHashes,
			req.PlanSwarmReviewRounds,
			req.ImplSwarmReviewRounds,
		)
	}

	if len(candidateKeys) > 0 {
		existingID, found, lerr := s.store.LookupSessionCreateIdempotency(ctx, candidateKeys)
		if lerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", lerr.Error())
			return
		}
		if found {
			// An idempotency key already bound to a session may only be replayed with an
			// identical request: a conflicting body (for example a different
			// plan_swarm_review_rounds / impl_swarm_review_rounds) is rejected with 409
			// instead of silently replaying the earlier session.
			storedHash, hashFound, herr := s.lookupSessionCreateIdempotencyRequestHash(ctx, candidateKeys)
			if herr != nil {
				writeJSONError(w, http.StatusInternalServerError, "db_error", herr.Error())
				return
			}
			if hashFound && storedHash != "" && requestHash != "" && storedHash != requestHash {
				writeJSONError(w, http.StatusConflict, "idempotency_conflict", "Idempotency-Key was already used for a session created with a different request")
				return
			}
		}
		if found && writeIdempotentReplay(existingID, nil) {
			return
		}
	}
	if hasInitMsg && s.IsDraining() {
		writeJSONError(w, http.StatusServiceUnavailable, "draining", "server is draining; refusing new turn dispatch")
		return
	}

	// Validate quota BEFORE creating any DB rows or scratch directories (S9 hygiene).
	if hasInitMsg && s.quota != nil {
		if _, qerr := s.quota.CheckBeforeTurn(ctx, engineID, modelID); qerr != nil {
			if !s.cfg.Quota.WaitOnExhaustion || !quota.IsWaitableExhaustion(qerr) {
				writeJSONError(w, http.StatusTooManyRequests, "quota_exhausted", qerr.Error())
				return
			}
		}
	}

	sessionID := ulid.Make().String()
	title := strings.TrimSpace(req.Title)
	if title == "" {
		if primaryPtr == nil {
			title = "General"
		} else {
			title = projMap[*primaryPtr].DisplayName
		}
	}

	var worktreePath string
	var gitBranch *string
	if primaryPtr == nil {
		worktreePath = s.scratchDirForSession(sessionID)
	} else {
		pv := projMap[*primaryPtr]
		worktreePath = pv.RootPath
		b := "ace/" + sessionID
		gitBranch = &b
	}

	nowUnix := s.clock.Now().Unix()
	attnState := "idle"
	turnCount := 0
	if hasInitMsg {
		turnCount = 1
		if !s.fixtureMode && s.acp != nil {
			attnState = "running"
		}
	}

	committed := false
	scratchCreated := false
	defer func() {
		if !committed && scratchCreated {
			if remErr := os.RemoveAll(worktreePath); remErr != nil {
				s.reportErr(remErr)
			}
		}
	}()

	tx, err := s.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	defer func() {
		if !committed && tx != nil {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				s.reportErr(rerr)
			}
		}
	}()

	var replaySessionID string
	var replayFound bool
	if len(candidateKeys) > 0 {
		existingID, found, lerr := s.store.LookupSessionCreateIdempotencyTx(ctx, tx, candidateKeys)
		if lerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", lerr.Error())
			return
		}
		if found {
			// Re-check the request hash inside the writer tx: a concurrent request can claim the
			// same Idempotency-Key with a different body between the pre-tx lookup and this tx,
			// so a mismatched body must still be rejected with 409 instead of replaying.
			conflict, cerr := s.sessionCreateIdempotencyConflictTx(ctx, tx, candidateKeys, requestHash)
			if cerr != nil {
				writeJSONError(w, http.StatusInternalServerError, "db_error", cerr.Error())
				return
			}
			if conflict {
				writeJSONError(w, http.StatusConflict, "idempotency_conflict", "Idempotency-Key was already used for a session created with a different request")
				return
			}
			replaySessionID = existingID
			replayFound = true
		}
	}
	if !replayFound && hasInitMsg && explicitIdemKey == "" && requestHash != "" {
		existingID, found, lerr := s.store.LookupRecentActiveSessionByRequestHashTx(ctx, tx, requestHash, nowUnix-duplicateActiveSessionWindowSec)
		if lerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", lerr.Error())
			return
		}
		if found {
			replaySessionID = existingID
			replayFound = true
		}
	}
	if replayFound {
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			s.reportErr(rerr)
		}
		if writeIdempotentReplay(replaySessionID, projMap) {
			return
		}
		tx, err = s.store.Writer().BeginTx(ctx, nil)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
	}

	if primaryPtr == nil {
		if err := os.MkdirAll(worktreePath, 0o700); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "io_error", "failed to create scratch directory: "+err.Error())
			return
		}
		scratchCreated = true
	}

	if err := s.store.InsertSessionTx(ctx, tx, db.SessionRecord{
		ID:                    sessionID,
		PrimaryProjectID:      primaryPtr,
		LinkedProjectIDs:      dedupLinked,
		Title:                 title,
		Source:                "web",
		TaskKind:              taskKind,
		Mode:                  mode,
		UnattendedMode:        unattended,
		WorktreePath:          worktreePath,
		GitBranch:             gitBranch,
		RoleID:                roleID,
		EngineID:              engineID,
		ModelID:               modelID,
		Effort:                effort,
		BehaviorProfileID:     profileID,
		AttentionState:        attnState,
		UpdatedAt:             nowUnix,
		PlanSwarmReviewRounds: req.PlanSwarmReviewRounds,
		ImplSwarmReviewRounds: req.ImplSwarmReviewRounds,
	}); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", "failed to create session: "+err.Error())
		return
	}
	if turnCount > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET turn_count = ? WHERE id = ?;`, turnCount, sessionID); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
	}

	summary := "Session created"
	evTurnSeq := 0
	evKind := "state_delta"
	var evPayloadJSON *string
	var evPayloadBlob *string
	var evPayloadStr string
	if hasInitMsg {
		summary = procutil.TruncateUTF8Bytes(strings.TrimSpace(*req.InitialMessage), db.MaxEventSummaryBytes)
		evTurnSeq = 1
		evKind = "user_message"
		pj, pb := s.buildUserMessagePayload(normHashes, clientID)
		evPayloadJSON = pj
		evPayloadBlob = pb
		if pj != nil {
			evPayloadStr = *pj
		}
	}
	seq, err := s.store.InsertEventTx(ctx, tx, db.EventRecord{
		SessionID:         sessionID,
		TurnSeq:           evTurnSeq,
		Layer:             1,
		Kind:              evKind,
		SummaryText:       summary,
		PayloadJSON:       evPayloadJSON,
		PayloadBlobSHA256: evPayloadBlob,
		CreatedAt:         nowUnix,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if err := s.store.RecordSessionCreateIdempotencyTx(ctx, tx, sessionID, draftID, requestHash, candidateKeys, nowUnix); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if draftID != "" {
		if _, err := s.store.DeletePromptDraftTx(ctx, tx, draftID); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	committed = true

	row, err := s.loadSessionRow(ctx, sessionID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.bus.Publish(notifyEventFromRecord(seq, sessionID, evTurnSeq, 1, evKind, summary, evPayloadStr, nowUnix))
	// Only a session created into the running state announces a state change;
	// idle sessions created without an initial message must stay silent.
	if hasInitMsg && attnState == "running" {
		s.publishSessionUpdated(sessionID, "turn_running", nowUnix)
	}
	if draftID != "" {
		s.publishDraftsUpdated(map[string]any{
			"scope":              "prompt",
			"op":                 "delete",
			"id":                 draftID,
			"created_session_id": sessionID,
			"source_client_id":   sourceClientID,
		})
	}

	if hasInitMsg && !s.fixtureMode && s.acp != nil {
		s.dispatchTurnAsync(row, strings.TrimSpace(*req.InitialMessage), normHashes)
		s.maybeScheduleAutoTitle(row, 1)
	}

	s.writeJSON(w, http.StatusCreated, s.toSessionView(row, projMap))
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	afterSeq, err := parseAfterSeq(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	beforeSeq, err := parseBeforeSeq(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if afterSeq > 0 && beforeSeq > 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "after_seq and before_seq are mutually exclusive")
		return
	}
	limit, err := parseEventLimit(r, 200, 500)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	row, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}
	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	events, hasMore, err := s.querySessionEventsPage(ctx, id, afterSeq, beforeSeq, limit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	var oldestSeq, latestSeq int64
	if len(events) > 0 {
		oldestSeq = events[0].Seq
		latestSeq = events[len(events)-1].Seq
	}
	checkpoints, err := s.querySessionCheckpoints(ctx, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	queue, err := s.queryPromptQueue(ctx, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	pendingCard, err := s.queryPendingHandoffCard(ctx, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	resp := map[string]any{
		"session":      s.toSessionView(row, projMap),
		"events":       events,
		"has_more":     hasMore,
		"oldest_seq":   oldestSeq,
		"latest_seq":   latestSeq,
		"checkpoints":  checkpoints,
		"handoff_card": pendingCard,
		"prompt_queue": queue,
	}
	if s.acp != nil {
		if snap, ok := s.acp.ActiveTurnSnapshot(id); ok {
			resp["active_turn"] = snap
		}
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePatchSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct {
		Title                 *string       `json:"title"`
		Mode                  *string       `json:"mode"`
		UnattendedMode        *bool         `json:"unattended_mode"`
		ReproEvidenceRef      *string       `json:"repro_evidence_ref"`
		AttentionState        *string       `json:"attention_state"`
		Pinned                *bool         `json:"pinned"`
		PlanSwarmReviewRounds optionalField `json:"plan_swarm_review_rounds"`
		ImplSwarmReviewRounds optionalField `json:"impl_swarm_review_rounds"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	row, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}

	nowUnix := s.clock.Now().Unix()
	if isSideSessionRow(row) && (req.PlanSwarmReviewRounds.Set || req.ImplSwarmReviewRounds.Set) {
		writeJSONError(w, http.StatusUnprocessableEntity, "side_session_read_only", "side sessions are read-only and cannot set Swarm review rounds")
		return
	}
	var planRoundsPtr, implRoundsPtr *int
	planRoundsSet := req.PlanSwarmReviewRounds.Set
	if planRoundsSet && !req.PlanSwarmReviewRounds.IsNull {
		var v int
		if err := json.Unmarshal(req.PlanSwarmReviewRounds.Raw, &v); err != nil || !config.IsValidSwarmReviewRounds(v) {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_review_rounds", fmt.Sprintf("invalid plan_swarm_review_rounds (must be -1 or 0..%d)", config.MaxSwarmReviewRounds))
			return
		}
		planRoundsPtr = &v
	}
	implRoundsSet := req.ImplSwarmReviewRounds.Set
	if implRoundsSet && !req.ImplSwarmReviewRounds.IsNull {
		var v int
		if err := json.Unmarshal(req.ImplSwarmReviewRounds.Raw, &v); err != nil || !config.IsValidSwarmReviewRounds(v) {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_review_rounds", fmt.Sprintf("invalid impl_swarm_review_rounds (must be -1 or 0..%d)", config.MaxSwarmReviewRounds))
			return
		}
		implRoundsPtr = &v
	}
	if isSideSessionRow(row) && req.Mode != nil && *req.Mode == "act" {
		writeJSONError(w, http.StatusUnprocessableEntity, "side_session_read_only", "side sessions are strictly read-only and cannot switch to act mode")
		return
	}
	if req.Mode != nil && *req.Mode != "act" && *req.Mode != "ask_plan" {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_mode", "mode must be act or ask_plan")
		return
	}
	if req.Mode != nil && *req.Mode == "act" {
		effProf := s.EffectiveProfile(row.BehaviorProfileID, row.EngineID, row.ModelID)
		if effProf.EditStrategy.Mode == "read_only" {
			profName := effProf.ProfileID
			if profName == "" {
				profName = row.BehaviorProfileID
			}
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_profile", fmt.Sprintf("behavior_profile %q is read_only and cannot be used in act mode", profName))
			return
		}
	}
	if req.Title != nil && strings.TrimSpace(*req.Title) == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "title must not be blank")
		return
	}
	if req.AttentionState != nil {
		if *req.AttentionState != "archived" && *req.AttentionState != "idle" {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_attention_state", "attention_state must be archived or idle")
			return
		}
		if row.AttentionState == "running" || row.AttentionState == "waiting_exec" {
			writeJSONError(w, http.StatusConflict, "session_busy", "cannot change attention_state while session is "+row.AttentionState)
			return
		}
		if row.AttentionState == "blocked" && *req.AttentionState == "idle" {
			writeJSONError(w, http.StatusConflict, "session_locked", "blocked session requires POST /api/v1/sessions/{id}/unlock")
			return
		}
	}
	// Pin authorization is decided from the effective post-request archived state before any
	// DB mutation runs, so rejected requests stay side-effect free.
	if req.Pinned != nil && *req.Pinned {
		if isSideSessionRow(row) {
			writeJSONError(w, http.StatusUnprocessableEntity, "side_session_not_pinnable", "side sessions cannot be pinned")
			return
		}
		targetArchived := (req.AttentionState != nil && *req.AttentionState == "archived") || (req.AttentionState == nil && row.AttentionState == "archived")
		if targetArchived {
			writeJSONError(w, http.StatusUnprocessableEntity, "archived_session_not_pinnable", "archived sessions cannot be pinned")
			return
		}
	}
	archiving := false
	// wasPinned mirrors the post-archive view of the pre-mutation row so a no-op pin request
	// never publishes a redundant session_updated frame.
	wasPinned := row.AttentionState != "archived" && row.PinnedAt != nil && *row.PinnedAt > 0
	if req.AttentionState != nil {
		updateSQL := `UPDATE sessions SET attention_state = ?, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec');`
		if *req.AttentionState == "idle" {
			updateSQL = `UPDATE sessions SET attention_state = ?, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec', 'blocked');`
		} else {
			// Archiving always drops any pin so archived sessions are never left pinned.
			updateSQL = `UPDATE sessions SET attention_state = ?, pinned_at = NULL, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec');`
		}
		res, err := s.store.Writer().ExecContext(ctx, updateSQL, *req.AttentionState, nowUnix, id)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", aerr.Error())
			return
		}
		if affected == 0 {
			cur, lerr := s.loadSessionRow(ctx, id)
			if errors.Is(lerr, db.ErrSessionNotFound) {
				writeJSONError(w, http.StatusNotFound, "not_found", "session not found")
				return
			}
			if lerr != nil {
				writeJSONError(w, http.StatusInternalServerError, "db_error", lerr.Error())
				return
			}
			if cur.AttentionState == "blocked" && *req.AttentionState == "idle" {
				writeJSONError(w, http.StatusConflict, "session_locked", "blocked session requires POST /api/v1/sessions/{id}/unlock")
				return
			}
			writeJSONError(w, http.StatusConflict, "session_busy", "cannot change attention_state while session is "+cur.AttentionState)
			return
		}
		archiving = *req.AttentionState == "archived"
		if archiving {
			s.coordinator().CancelAutoCompact(id)
		}
	}
	if req.Pinned != nil && !archiving {
		if perr := s.store.SetSessionPinned(ctx, id, *req.Pinned, nowUnix); perr != nil {
			// The atomic SET guard in SetSessionPinned can reject under concurrency even though
			// the pre-mutation validation above already passed.
			switch {
			case errors.Is(perr, db.ErrSessionNotFound):
				writeJSONError(w, http.StatusNotFound, "not_found", "session not found")
			case errors.Is(perr, db.ErrSideSessionNotPinnable):
				writeJSONError(w, http.StatusUnprocessableEntity, "side_session_not_pinnable", "side sessions cannot be pinned")
			case errors.Is(perr, db.ErrSessionArchivedNotPinnable):
				writeJSONError(w, http.StatusUnprocessableEntity, "archived_session_not_pinnable", "archived sessions cannot be pinned")
			default:
				writeJSONError(w, http.StatusInternalServerError, "db_error", perr.Error())
			}
			return
		}
	}
	if req.Title != nil {
		title := strings.TrimSpace(*req.Title)
		s.autoTitleMu.Lock()
		if s.autoTitleGen == nil {
			s.autoTitleGen = make(map[string]uint64)
		}
		s.autoTitleGen[id]++
		err := s.store.UpdateSessionTitle(ctx, id, title, nowUnix)
		s.autoTitleMu.Unlock()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
	}
	if req.Mode != nil && *req.Mode != row.Mode {
		if err := s.syncSessionMode(ctx, id, *req.Mode, nowUnix); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
		if _, err := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   id,
			TurnSeq:     row.TurnCount,
			Layer:       1,
			Kind:        "state_delta",
			SummaryText: "Mode switched to " + *req.Mode,
			CreatedAt:   nowUnix,
		}); err != nil {
			s.reportErr(err)
		}
	}
	if req.UnattendedMode != nil && *req.UnattendedMode != row.UnattendedMode {
		if err := s.syncUnattendedMode(ctx, id, *req.UnattendedMode, nowUnix); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
	}
	if req.ReproEvidenceRef != nil {
		if _, err := s.store.Writer().ExecContext(ctx, `UPDATE sessions SET repro_evidence_ref = ?, updated_at = ? WHERE id = ?;`, *req.ReproEvidenceRef, nowUnix, id); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
	}
	reviewRoundsChanged := false
	if planRoundsSet || implRoundsSet {
		nextPlan := row.PlanSwarmReviewRounds
		if planRoundsSet {
			nextPlan = planRoundsPtr
			if !sameNullableInt(nextPlan, row.PlanSwarmReviewRounds) {
				reviewRoundsChanged = true
			}
		}
		nextImpl := row.ImplSwarmReviewRounds
		if implRoundsSet {
			nextImpl = implRoundsPtr
			if !sameNullableInt(nextImpl, row.ImplSwarmReviewRounds) {
				reviewRoundsChanged = true
			}
		}
		// A no-op PATCH (same values as stored) must neither write a redundant row nor bump
		// updated_at without publishing a matching WS event.
		if reviewRoundsChanged {
			if _, err := s.store.Writer().ExecContext(ctx,
				`UPDATE sessions SET plan_swarm_review_rounds = ?, impl_swarm_review_rounds = ?, updated_at = ? WHERE id = ?;`,
				nullableIntArg(nextPlan), nullableIntArg(nextImpl), nowUnix, id,
			); err != nil {
				writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
				return
			}
		}
	}

	updated, err := s.loadSessionRow(ctx, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if req.AttentionState != nil {
		s.publishSessionUpdated(id, "attention_state", nowUnix)
	}
	if req.Title != nil {
		s.publishSessionUpdated(id, "title", nowUnix)
	}
	if reviewRoundsChanged {
		s.publishSessionUpdated(id, "swarm_review_rounds", nowUnix)
	}
	// Only publish when the effective pinned state actually changed, so re-pin / re-unpin no-ops
	// never trigger a client-side bootstrap resync.
	nowPinned := updated.AttentionState != "archived" && updated.PinnedAt != nil && *updated.PinnedAt > 0
	if wasPinned != nowPinned {
		s.publishSessionUpdated(id, "pinned", nowUnix)
	}
	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, s.toSessionView(updated, projMap))
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	row, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}

	stopCtx, cancel := context.WithTimeout(ctx, stopSessionSLATimeout)
	defer cancel()
	s.stopSessionResources(stopCtx, id)

	s.sideSessionMu.Lock()
	if !isSideSessionRow(row) {
		if _, serr := s.deleteSideSessionsForParent(ctx, id); serr != nil {
			s.sideSessionMu.Unlock()
			writeJSONError(w, http.StatusInternalServerError, "db_error", serr.Error())
			return
		}
	}
	err := s.store.DeleteSession(ctx, id)
	s.sideSessionMu.Unlock()
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			s.deleteAutoTitleGen(id)
			s.coordinator().DeleteSessionState(id)
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.deleteAutoTitleGen(id)
	if s.acp != nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if derr := s.acp.DeleteSession(cleanupCtx, id); derr != nil && !errors.Is(derr, acp.ErrSessionNotFound) {
			s.reportErr(derr)
		}
		cleanupCancel()
	}
	s.publishSessionUpdated(id, "deleted", s.clock.Now().Unix())

	if !isSideSessionRow(row) {
		if err := s.removeSessionScratchDir(id); err != nil {
			s.reportErr(err)
		}
	}
	if strings.TrimSpace(s.cfg.RuntimeDir) != "" {
		if addDir, _ := acp.SessionSkillsAddDir(s.cfg.RuntimeDir, id); addDir != "" {
			if err := removeReadOnlyDirTree(addDir); err != nil {
				s.reportErr(err)
			}
		}
		var acpRef string
		if row.ACPSessionRef != nil {
			acpRef = strings.TrimSpace(*row.ACPSessionRef)
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if err := acp.CleanupSessionRuntimeDir(cleanupCtx, s.cfg.RuntimeDir, "", id, acpRef); err != nil {
			s.reportErr(err)
		}
		cleanupCancel()
		if !strings.ContainsAny(id, `/\`) && id != "." && id != ".." {
			if err := knowledge.CleanupTrialSkills(s.cfg.RuntimeDir, id); err != nil {
				s.reportErr(err)
			}
		}
	}
	if !isSideSessionRow(row) && row.PrimaryProjectID != nil && row.WorktreePath != "" {
		wtRoot := s.worktreesRoot()
		cleanWT := filepath.Clean(row.WorktreePath)
		cleanRoot := filepath.Clean(wtRoot)
		if strings.HasPrefix(cleanWT, cleanRoot+string(filepath.Separator)) {
			branch := ""
			if row.GitBranch != nil {
				branch = *row.GitBranch
			}
			if pc, ok := s.projectConfigByID(*row.PrimaryProjectID); ok && pc.RootPath != "" {
				s.removeManagedWorktree(ctx, pc.RootPath, cleanWT, branch)
			} else if rmErr := os.RemoveAll(cleanWT); rmErr != nil {
				s.reportErr(rmErr)
			}
		}
	}

	if _, derr := s.store.DeleteSessionDraftInput(ctx, id); derr != nil {
		s.reportErr(derr)
	}
	s.coordinator().DeleteSessionState(id)

	s.writeJSON(w, http.StatusOK, map[string]any{
		"deleted":    true,
		"session_id": id,
	})
}

func (s *Server) removeManagedWorktree(ctx context.Context, repoPath, worktreePath, branch string) {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	gitCommonDir := filepath.Join(repoPath, ".git")
	revCmd := exec.CommandContext(cleanCtx, "git", "rev-parse", "--git-common-dir")
	revCmd.Dir = repoPath
	if out, err := revCmd.Output(); err == nil {
		raw := strings.TrimSpace(string(out))
		if raw != "" {
			if filepath.IsAbs(raw) {
				gitCommonDir = raw
			} else {
				gitCommonDir = filepath.Join(repoPath, raw)
			}
		}
	}

	lerr := gitlock.WithRepoRefLock(cleanCtx, gitCommonDir, func() error {
		rmCmd := exec.CommandContext(cleanCtx, "git", "worktree", "remove", "--force", "--", worktreePath)
		rmCmd.Dir = repoPath
		if out, rerr := rmCmd.CombinedOutput(); rerr != nil {
			s.reportErr(fmt.Errorf("server: git worktree remove %s: %v: %s", worktreePath, rerr, strings.TrimSpace(string(out))))
			if rmErr := os.RemoveAll(worktreePath); rmErr != nil {
				s.reportErr(rmErr)
			}
			pruneCmd := exec.CommandContext(cleanCtx, "git", "worktree", "prune")
			pruneCmd.Dir = repoPath
			if pout, perr := pruneCmd.CombinedOutput(); perr != nil {
				s.reportErr(fmt.Errorf("server: git worktree prune: %v: %s", perr, strings.TrimSpace(string(pout))))
			}
		}
		if strings.TrimSpace(branch) != "" {
			checkCmd := exec.CommandContext(cleanCtx, "git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
			checkCmd.Dir = repoPath
			if checkCmd.Run() == nil {
				bcmd := exec.CommandContext(cleanCtx, "git", "branch", "-D", "--", branch)
				bcmd.Dir = repoPath
				if out, berr := bcmd.CombinedOutput(); berr != nil {
					s.reportErr(fmt.Errorf("server: git branch -D %s: %v: %s", branch, berr, strings.TrimSpace(string(out))))
				}
			}
		}
		return nil
	})
	if lerr != nil {
		s.reportErr(fmt.Errorf("server: worktree cleanup lock: %w", lerr))
	}
}

func (s *Server) removeSessionScratchDir(sessionID string) error {
	if strings.TrimSpace(sessionID) == "" || sessionID == "." || sessionID == ".." || strings.ContainsAny(sessionID, `/\`) {
		return nil
	}
	scratchRoot := filepath.Clean(filepath.Join(s.cfg.DataDir, "scratch"))
	target := filepath.Clean(filepath.Join(scratchRoot, sessionID))
	if !strings.HasPrefix(target, scratchRoot+string(filepath.Separator)) {
		return fmt.Errorf("server: refusing to remove scratch path outside root: %s", target)
	}
	return os.RemoveAll(target)
}

// ===== Shared Cross-Browser Drafts & Unsent Session Replies =====

type sharedDraftAttachment struct {
	SHA256   string `json:"sha256"`
	MimeType string `json:"mime_type,omitempty"`
	ByteSize int64  `json:"byte_size,omitempty"`
	Name     string `json:"name,omitempty"`
}

type sharedPromptDraftView struct {
	ID                     string                  `json:"id"`
	PrimaryProjectID       *string                 `json:"primary_project_id"`
	LinkedProjectIDs       []string                `json:"linked_project_ids"`
	Title                  string                  `json:"title"`
	Text                   string                  `json:"text"`
	Attachments            []sharedDraftAttachment `json:"attachments"`
	Mode                   string                  `json:"mode"`
	UnattendedMode         bool                    `json:"unattended_mode"`
	UserOverriddenControls bool                    `json:"user_overridden_controls"`
	RoleID                 string                  `json:"role_id"`
	ModelID                *string                 `json:"model_id"`
	EngineID               *string                 `json:"engine_id"`
	BehaviorProfileID      *string                 `json:"behavior_profile_id"`
	Effort                 string                  `json:"effort"`
	PlanSwarmReviewRounds  *int                    `json:"plan_swarm_review_rounds"`
	ImplSwarmReviewRounds  *int                    `json:"impl_swarm_review_rounds"`
	ExplicitlySaved        bool                    `json:"explicitly_saved"`
	CreatedAt              int64                   `json:"created_at"`
	UpdatedAt              int64                   `json:"updated_at"`
}

type sharedSessionInputView struct {
	Text        string                  `json:"text"`
	Attachments []sharedDraftAttachment `json:"attachments"`
	UpdatedAt   int64                   `json:"updated_at"`
}

func (s *Server) loadSharedDraftsPayload(ctx context.Context) ([]sharedPromptDraftView, map[string]sharedSessionInputView) {
	prompts := []sharedPromptDraftView{}
	inputs := map[string]sharedSessionInputView{}
	if s.store == nil {
		return prompts, inputs
	}
	if rows, err := s.store.ListPromptDrafts(ctx, 50); err != nil {
		s.reportErr(err)
	} else {
		for _, rec := range rows {
			var view sharedPromptDraftView
			if jerr := json.Unmarshal([]byte(rec.PayloadJSON), &view); jerr != nil {
				continue
			}
			view.ID = rec.ID
			view.PrimaryProjectID = rec.PrimaryProjectID
			view.CreatedAt = rec.CreatedAt
			view.UpdatedAt = rec.UpdatedAt
			if view.LinkedProjectIDs == nil {
				view.LinkedProjectIDs = []string{}
			}
			if view.Attachments == nil {
				view.Attachments = []sharedDraftAttachment{}
			}
			prompts = append(prompts, view)
		}
	}
	if rows, err := s.store.ListSessionDraftInputs(ctx, 100); err != nil {
		s.reportErr(err)
	} else {
		for _, rec := range rows {
			var atts []sharedDraftAttachment
			if rec.AttachmentsJSON != "" {
				if jerr := json.Unmarshal([]byte(rec.AttachmentsJSON), &atts); jerr != nil {
					atts = []sharedDraftAttachment{}
				}
			}
			if atts == nil {
				atts = []sharedDraftAttachment{}
			}
			if strings.TrimSpace(rec.Text) == "" && len(atts) == 0 {
				continue
			}
			inputs[rec.SessionID] = sharedSessionInputView{
				Text:        rec.Text,
				Attachments: atts,
				UpdatedAt:   rec.UpdatedAt,
			}
		}
	}
	return prompts, inputs
}

func (s *Server) publishDraftsUpdated(payload map[string]any) {
	if s.bus == nil {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		s.reportErr(fmt.Errorf("server: marshal drafts_updated payload: %w", err))
		return
	}
	s.bus.Publish(notify.Event{
		Seq:       0,
		Kind:      "drafts_updated",
		Summary:   "Drafts updated.",
		Payload:   string(raw),
		CreatedAt: s.clock.Now().Unix(),
	})
}

func (s *Server) handleGetDrafts(w http.ResponseWriter, r *http.Request) {
	prompts, inputs := s.loadSharedDraftsPayload(r.Context())
	s.writeJSON(w, http.StatusOK, map[string]any{
		"prompt_drafts":  prompts,
		"session_inputs": inputs,
	})
}

func (s *Server) handlePutPromptDraft(w http.ResponseWriter, r *http.Request) {
	draftID := strings.TrimSpace(r.PathValue("id"))
	if draftID == "" || len(draftID) > 128 || strings.ContainsAny(draftID, `/\`) {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid draft id")
		return
	}
	var req struct {
		PrimaryProjectID       *string                 `json:"primary_project_id"`
		LinkedProjectIDs       []string                `json:"linked_project_ids"`
		Title                  string                  `json:"title"`
		Text                   string                  `json:"text"`
		Attachments            []sharedDraftAttachment `json:"attachments"`
		Mode                   string                  `json:"mode"`
		UnattendedMode         bool                    `json:"unattended_mode"`
		UserOverriddenControls bool                    `json:"user_overridden_controls"`
		RoleID                 string                  `json:"role_id"`
		ModelID                *string                 `json:"model_id"`
		EngineID               *string                 `json:"engine_id"`
		BehaviorProfileID      *string                 `json:"behavior_profile_id"`
		Effort                 string                  `json:"effort"`
		PlanSwarmReviewRounds  *int                    `json:"plan_swarm_review_rounds"`
		ImplSwarmReviewRounds  *int                    `json:"impl_swarm_review_rounds"`
		ExplicitlySaved        bool                    `json:"explicitly_saved"`
		CreatedAt              int64                   `json:"created_at"`
		UpdatedAt              int64                   `json:"updated_at"`
		SourceClientID         string                  `json:"source_client_id"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if req.PlanSwarmReviewRounds != nil && !config.IsValidSwarmReviewRounds(*req.PlanSwarmReviewRounds) {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_review_rounds", fmt.Sprintf("invalid plan_swarm_review_rounds %d (must be -1 or 0..%d)", *req.PlanSwarmReviewRounds, config.MaxSwarmReviewRounds))
		return
	}
	if req.ImplSwarmReviewRounds != nil && !config.IsValidSwarmReviewRounds(*req.ImplSwarmReviewRounds) {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_review_rounds", fmt.Sprintf("invalid impl_swarm_review_rounds %d (must be -1 or 0..%d)", *req.ImplSwarmReviewRounds, config.MaxSwarmReviewRounds))
		return
	}
	if req.UpdatedAt < 0 || req.UpdatedAt > db.MaxDraftUpdatedAtMs {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid updated_at")
		return
	}
	nowMs := s.clock.Now().UnixMilli()
	createdAt := req.CreatedAt
	if createdAt <= 0 {
		createdAt = nowMs
	}
	updatedAt := req.UpdatedAt
	if updatedAt <= 0 {
		updatedAt = nowMs
	}
	mode := "act"
	if req.Mode == "ask_plan" {
		mode = "ask_plan"
	}
	roleID := strings.TrimSpace(req.RoleID)
	if roleID == "" {
		roleID = "implementer"
	}
	linked := req.LinkedProjectIDs
	if linked == nil {
		linked = []string{}
	}
	atts := req.Attachments
	if atts == nil {
		atts = []sharedDraftAttachment{}
	}
	view := sharedPromptDraftView{
		ID:                     draftID,
		PrimaryProjectID:       req.PrimaryProjectID,
		LinkedProjectIDs:       linked,
		Title:                  req.Title,
		Text:                   req.Text,
		Attachments:            atts,
		Mode:                   mode,
		UnattendedMode:         req.UnattendedMode,
		UserOverriddenControls: req.UserOverriddenControls,
		RoleID:                 roleID,
		ModelID:                req.ModelID,
		EngineID:               req.EngineID,
		BehaviorProfileID:      req.BehaviorProfileID,
		Effort:                 strings.ToLower(strings.TrimSpace(req.Effort)),
		PlanSwarmReviewRounds:  req.PlanSwarmReviewRounds,
		ImplSwarmReviewRounds:  req.ImplSwarmReviewRounds,
		ExplicitlySaved:        req.ExplicitlySaved,
		CreatedAt:              createdAt,
		UpdatedAt:              updatedAt,
	}
	payloadBytes, err := json.Marshal(view)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "encode_error", err.Error())
		return
	}
	consumedSessionID, applied, err := s.store.UpsertPromptDraftIfNotConsumed(r.Context(), db.PromptDraftRecord{
		ID:               draftID,
		PrimaryProjectID: req.PrimaryProjectID,
		PayloadJSON:      string(payloadBytes),
		CreatedAt:        createdAt,
		UpdatedAt:        updatedAt,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if consumedSessionID != "" {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"consumed":   true,
			"session_id": consumedSessionID,
		})
		return
	}
	if !applied {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"draft": view,
			"stale": true,
		})
		return
	}
	s.publishDraftsUpdated(map[string]any{
		"scope":            "prompt",
		"op":               "upsert",
		"draft":            view,
		"source_client_id": req.SourceClientID,
	})
	s.writeJSON(w, http.StatusOK, map[string]any{"draft": view})
}

func (s *Server) handleDeletePromptDraft(w http.ResponseWriter, r *http.Request) {
	draftID := strings.TrimSpace(r.PathValue("id"))
	if draftID == "" || len(draftID) > 128 || strings.ContainsAny(draftID, `/\`) {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid draft id")
		return
	}
	updatedAt := s.clock.Now().UnixMilli()
	hasUpdatedAt := false
	if rawUpdatedAt := r.URL.Query().Get("updated_at"); rawUpdatedAt != "" {
		parsed, perr := strconv.ParseInt(rawUpdatedAt, 10, 64)
		if perr != nil || parsed <= 0 || parsed > db.MaxDraftUpdatedAtMs {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid updated_at")
			return
		}
		updatedAt = parsed
		hasUpdatedAt = true
	}
	deleted, effectiveUpdatedAt, applied, err := s.store.DeletePromptDraftIfNotNewer(r.Context(), draftID, updatedAt, !hasUpdatedAt)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	sourceClientID := strings.TrimSpace(r.URL.Query().Get("source_client_id"))
	if applied {
		s.publishDraftsUpdated(map[string]any{
			"scope":            "prompt",
			"op":               "delete",
			"id":               draftID,
			"updated_at":       effectiveUpdatedAt,
			"source_client_id": sourceClientID,
		})
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"deleted":    deleted,
		"id":         draftID,
		"updated_at": effectiveUpdatedAt,
		"stale":      !applied,
	})
}

func (s *Server) handlePutSessionDraftInput(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimSpace(r.PathValue("id"))
	if sid == "" || len(sid) > 128 || strings.ContainsAny(sid, `/\`) {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid session id")
		return
	}
	var req struct {
		Text           string                  `json:"text"`
		Attachments    []sharedDraftAttachment `json:"attachments"`
		UpdatedAt      int64                   `json:"updated_at"`
		SourceClientID string                  `json:"source_client_id"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if req.UpdatedAt < 0 || req.UpdatedAt > db.MaxDraftUpdatedAtMs {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid updated_at")
		return
	}
	atts := req.Attachments
	if atts == nil {
		atts = []sharedDraftAttachment{}
	}
	nowMs := s.clock.Now().UnixMilli()
	updatedAt := req.UpdatedAt
	if updatedAt <= 0 {
		updatedAt = nowMs
	}
	if strings.TrimSpace(req.Text) == "" && len(atts) == 0 {
		deleted, effectiveUpdatedAt, applied, err := s.store.ClearSessionDraftInput(r.Context(), sid, updatedAt, req.UpdatedAt <= 0)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
		if !applied {
			s.writeJSON(w, http.StatusOK, map[string]any{
				"session_id": sid,
				"deleted":    false,
				"stale":      true,
				"updated_at": effectiveUpdatedAt,
			})
			return
		}
		s.publishDraftsUpdated(map[string]any{
			"scope":            "session_input",
			"op":               "delete",
			"session_id":       sid,
			"updated_at":       effectiveUpdatedAt,
			"source_client_id": req.SourceClientID,
		})
		s.writeJSON(w, http.StatusOK, map[string]any{
			"session_id": sid,
			"deleted":    deleted,
			"updated_at": effectiveUpdatedAt,
			"stale":      false,
		})
		return
	}
	attBytes, err := json.Marshal(atts)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "encode_error", err.Error())
		return
	}
	applied, err := s.store.UpsertSessionDraftInputApplied(r.Context(), db.SessionDraftInputRecord{
		SessionID:       sid,
		Text:            req.Text,
		AttachmentsJSON: string(attBytes),
		UpdatedAt:       updatedAt,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if !applied {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"session_id": sid,
			"stale":      true,
		})
		return
	}
	view := sharedSessionInputView{
		Text:        req.Text,
		Attachments: atts,
		UpdatedAt:   updatedAt,
	}
	s.publishDraftsUpdated(map[string]any{
		"scope":            "session_input",
		"op":               "upsert",
		"session_id":       sid,
		"input":            view,
		"source_client_id": req.SourceClientID,
	})
	s.writeJSON(w, http.StatusOK, map[string]any{"session_id": sid, "input": view})
}

func (s *Server) handleDeleteSessionDraftInput(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimSpace(r.PathValue("id"))
	if sid == "" || len(sid) > 128 || strings.ContainsAny(sid, `/\`) {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid session id")
		return
	}
	sourceClientID := strings.TrimSpace(r.URL.Query().Get("source_client_id"))
	var (
		deleted            bool
		effectiveUpdatedAt int64
		applied            bool
		err                error
	)
	if rawUpdatedAt := r.URL.Query().Get("updated_at"); rawUpdatedAt != "" {
		parsed, perr := strconv.ParseInt(rawUpdatedAt, 10, 64)
		if perr != nil || parsed <= 0 || parsed > db.MaxDraftUpdatedAtMs {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid updated_at")
			return
		}
		deleted, effectiveUpdatedAt, applied, err = s.store.ClearSessionDraftInput(r.Context(), sid, parsed, false)
	} else {
		deleted, effectiveUpdatedAt, applied, err = s.store.ClearSessionDraftInput(r.Context(), sid, s.clock.Now().UnixMilli(), true)
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if applied {
		s.publishDraftsUpdated(map[string]any{
			"scope":            "session_input",
			"op":               "delete",
			"session_id":       sid,
			"updated_at":       effectiveUpdatedAt,
			"source_client_id": sourceClientID,
		})
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"deleted":    deleted,
		"session_id": sid,
		"updated_at": effectiveUpdatedAt,
		"stale":      !applied,
	})
}
