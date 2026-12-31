package server

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/swarm"
)

func (s *Server) registerSwarmRoutes() {
	s.mux.HandleFunc("GET /api/v1/swarms", s.handleListSwarms)
	s.mux.HandleFunc("POST /api/v1/swarms", s.handleStartSwarm)
	s.mux.HandleFunc("GET /api/v1/swarms/{id}", s.handleGetSwarm)
	s.mux.HandleFunc("POST /api/v1/swarms/{id}/control", s.handleControlSwarm)
	s.mux.HandleFunc("DELETE /api/v1/swarms/{id}", s.handleDeleteSwarm)
}

func isPathStrictlyUnderManagedRoot(cand, managedRoot string) bool {
	root := filepath.Clean(managedRoot)
	if !filepath.IsAbs(cand) || !filepath.IsAbs(root) {
		return false
	}
	evalRoot := root
	if er, err := filepath.EvalSymlinks(root); err == nil {
		evalRoot = filepath.Clean(er)
	} else if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	if !isStrictWithinPath(cand, root) && !isStrictWithinPath(cand, evalRoot) {
		return false
	}
	check := cand
	for {
		if evalCheck, err := filepath.EvalSymlinks(check); err == nil {
			evalCheck = filepath.Clean(evalCheck)
			if check == cand {
				return isStrictWithinPath(evalCheck, evalRoot)
			}
			return isStrictWithinPath(evalCheck, evalRoot) || evalCheck == evalRoot
		}
		if _, lerr := os.Lstat(check); lerr == nil || !errors.Is(lerr, os.ErrNotExist) {
			return false
		}
		parent := filepath.Dir(check)
		if parent == check {
			break
		}
		check = parent
	}
	return false
}

func (s *Server) isAllowedSwarmWorktreePath(worktreePath string, projMap map[string]projectView) bool {
	trimmed := strings.TrimSpace(worktreePath)
	if trimmed == "" {
		return false
	}
	cand := filepath.Clean(trimmed)
	if !filepath.IsAbs(cand) {
		return false
	}
	if s.isAllowedRepoPathWithProjects(cand, projMap) {
		return true
	}
	if strings.TrimSpace(s.cfg.DataDir) == "" {
		return false
	}
	if isPathStrictlyUnderManagedRoot(cand, s.worktreesRoot()) {
		return true
	}
	scratchRoot := filepath.Clean(filepath.Join(s.cfg.DataDir, "scratch"))
	return isPathStrictlyUnderManagedRoot(cand, scratchRoot)
}

func parseOptionalBoolQuery(raw string, defaultVal bool) (bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultVal, nil
	}
	switch strings.ToLower(trimmed) {
	case "true", "1":
		return true, nil
	case "false", "0":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean value %q", raw)
	}
}

func parseNonNegativeInt64Query(r *http.Request, name string) (int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid %s %q (must be non-negative integer)", name, raw)
	}
	return n, nil
}

func normalizeAndValidateRestSwarmLens(fieldName string, spec mcp.SwarmLensSpec) (mcp.SwarmLensSpec, string) {
	spec.ID = strings.TrimSpace(spec.ID)
	spec.Title = strings.TrimSpace(spec.Title)
	spec.Role = strings.TrimSpace(spec.Role)
	spec.Engine = strings.TrimSpace(spec.Engine)
	spec.Model = strings.TrimSpace(spec.Model)
	spec.Effort = strings.TrimSpace(spec.Effort)
	spec.BehaviorProfile = strings.TrimSpace(spec.BehaviorProfile)
	spec.PromptFocus = strings.TrimSpace(spec.PromptFocus)
	if spec.Effort != "" && !config.IsValidEffortLevel(spec.Effort) {
		return mcp.SwarmLensSpec{}, fmt.Sprintf("%s invalid effort %q (must be low, medium, high, xhigh, or max)", fieldName, spec.Effort)
	}
	if spec.MaxToolSteps < 0 {
		return mcp.SwarmLensSpec{}, fmt.Sprintf("%s max_tool_steps must be >= 0", fieldName)
	}
	return spec, ""
}

func (s *Server) writeSwarmErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	code := "swarm_error"
	switch {
	case errors.Is(err, swarm.ErrSwarmNotFound), errors.Is(err, swarm.ErrSwarmMemberNotFound):
		status = http.StatusNotFound
		code = "not_found"
	case errors.Is(err, swarm.ErrSwarmPhaseClosed):
		status = http.StatusConflict
		code = "conflict"
	case errors.Is(err, swarm.ErrSwarmCapExceeded), errors.Is(err, swarm.ErrSwarmInvalidSpec):
		status = http.StatusBadRequest
		code = "bad_request"
	}
	writeJSONError(w, status, code, procutil.ScrubSecrets(err.Error()))
}

func (s *Server) handleListSwarms(w http.ResponseWriter, r *http.Request) {
	activeOnly, err := parseOptionalBoolQuery(r.URL.Query().Get("active_only"), false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid active_only value")
		return
	}
	limit, err := parseEventLimit(r, mcp.DefaultSwarmBoardLimit, mcp.MaxSwarmBoardLimit)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	originSessionID := strings.TrimSpace(r.URL.Query().Get("origin_session_id"))
	if s.swarm == nil {
		s.writeJSON(w, http.StatusOK, map[string]any{"swarms": []mcp.SwarmRunSummary{}})
		return
	}
	list, err := s.swarm.ListRuns(r.Context(), activeOnly, originSessionID, limit)
	if err != nil {
		s.writeSwarmErr(w, err)
		return
	}
	if list == nil {
		list = []mcp.SwarmRunSummary{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"swarms": list})
}

type startSwarmRequest struct {
	Preset            string              `json:"preset"`
	Kind              string              `json:"kind"`
	Title             string              `json:"title"`
	Goal              string              `json:"goal"`
	PrimaryProjectID  *string             `json:"primary_project_id"`
	WorktreePath      string              `json:"worktree_path"`
	DiffRef           string              `json:"diff_ref"`
	IsolationMode     string              `json:"isolation_mode"`
	WorkerCount       *int                `json:"worker_count"`
	IncludeAnchor     *bool               `json:"include_anchor"`
	AnchorAdjudicates *bool               `json:"anchor_adjudicates"`
	Lenses            []mcp.SwarmLensSpec `json:"lenses"`
	Anchor            *mcp.SwarmLensSpec  `json:"anchor"`
	TimeoutSec        int                 `json:"timeout_sec"`
	MaxCostUSD        float64             `json:"max_cost_usd"`
	Quorum            int                 `json:"quorum"`
	OriginSessionID   string              `json:"origin_session_id"`
	Wait              bool                `json:"wait"`
	WaitTimeoutSec    int                 `json:"wait_timeout_sec"`
}

func (s *Server) handleStartSwarm(w http.ResponseWriter, r *http.Request) {
	if s.swarm == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "swarm_unavailable", "swarm engine not configured")
		return
	}
	var req startSwarmRequest
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if s.IsDraining() {
		writeJSONError(w, http.StatusServiceUnavailable, "draining", "server is draining; refusing new swarm start")
		return
	}
	goal := strings.TrimSpace(req.Goal)
	if goal == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "goal is required")
		return
	}
	preset := strings.TrimSpace(req.Preset)
	kind := strings.TrimSpace(req.Kind)
	if kind != "" {
		switch kind {
		case "explore", "plan", "review", "custom":
		default:
			writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("invalid kind %q (must be explore, plan, review, or custom)", kind))
			return
		}
	}
	isolationMode := strings.TrimSpace(req.IsolationMode)
	if isolationMode != "" {
		switch isolationMode {
		case swarm.IsolationBlind, swarm.IsolationSharedBoard:
		default:
			writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("invalid isolation_mode %q (must be blind or shared_board)", isolationMode))
			return
		}
	}
	diffRef := strings.TrimSpace(req.DiffRef)
	title := strings.TrimSpace(req.Title)

	if req.WorkerCount != nil && *req.WorkerCount < 1 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "worker_count must be >= 1")
		return
	}
	if req.TimeoutSec < 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "timeout_sec must be >= 0")
		return
	}
	if math.IsNaN(req.MaxCostUSD) || math.IsInf(req.MaxCostUSD, 0) || req.MaxCostUSD < 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "max_cost_usd must be finite and >= 0")
		return
	}
	if req.Quorum < 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "quorum must be >= 0")
		return
	}
	if req.WaitTimeoutSec < 0 || req.WaitTimeoutSec > mcp.MaxSwarmWaitTimeoutSec {
		writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("wait_timeout_sec must be in 0..%d", mcp.MaxSwarmWaitTimeoutSec))
		return
	}

	seenIDs := make(map[string]bool)
	var lenses []mcp.SwarmLensSpec
	if len(req.Lenses) > 0 {
		lenses = make([]mcp.SwarmLensSpec, len(req.Lenses))
		for i, rawLens := range req.Lenses {
			norm, errMsg := normalizeAndValidateRestSwarmLens(fmt.Sprintf("lenses[%d]", i), rawLens)
			if errMsg != "" {
				writeJSONError(w, http.StatusBadRequest, "bad_request", errMsg)
				return
			}
			if norm.ID != "" {
				if seenIDs[norm.ID] {
					writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("duplicate lens id %q", norm.ID))
					return
				}
				seenIDs[norm.ID] = true
			}
			lenses[i] = norm
		}
	}
	var anchor *mcp.SwarmLensSpec
	if req.Anchor != nil {
		norm, errMsg := normalizeAndValidateRestSwarmLens("anchor", *req.Anchor)
		if errMsg != "" {
			writeJSONError(w, http.StatusBadRequest, "bad_request", errMsg)
			return
		}
		if norm.ID != "" && seenIDs[norm.ID] {
			writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("anchor id %q duplicates a lens id", norm.ID))
			return
		}
		anchor = &norm
	}
	var presetCfg config.SwarmPresetConfig
	hasPreset := false
	if preset != "" && len(s.bundle.Daemon.Swarm.Presets) > 0 {
		if p, ok := s.bundle.Daemon.Swarm.Presets[preset]; ok {
			presetCfg = p
			hasPreset = true
		}
	}
	effectiveKind := kind
	if effectiveKind == "" && hasPreset {
		effectiveKind = strings.TrimSpace(presetCfg.Kind)
	}
	effectiveIsolationMode := isolationMode
	if effectiveIsolationMode == "" && hasPreset {
		effectiveIsolationMode = strings.TrimSpace(presetCfg.IsolationMode)
	}
	effectiveAnchorAdj := false
	if req.AnchorAdjudicates != nil {
		effectiveAnchorAdj = *req.AnchorAdjudicates
	} else if hasPreset {
		effectiveAnchorAdj = presetCfg.AnchorAdjudicates
	}
	effectiveIncludeAnchor := false
	switch {
	case req.IncludeAnchor != nil:
		effectiveIncludeAnchor = *req.IncludeAnchor
	case req.Anchor != nil:
		effectiveIncludeAnchor = true
	case req.AnchorAdjudicates != nil && *req.AnchorAdjudicates:
		effectiveIncludeAnchor = true
	case hasPreset && presetCfg.IncludeAnchor != nil:
		// An explicit preset include_anchor decides whether the preset anchor runs
		// next to the lenses, even when the preset declares an anchor template.
		effectiveIncludeAnchor = *presetCfg.IncludeAnchor
	case hasPreset && presetCfg.Anchor != nil:
		// Legacy presets without include_anchor keep shipping their anchor.
		effectiveIncludeAnchor = true
	}
	// A disabled anchor cannot adjudicate, so drop the adjudication flag before it
	// can widen the run into a review swarm.
	if !effectiveIncludeAnchor {
		effectiveAnchorAdj = false
	}
	anchorCount := 0
	if effectiveIncludeAnchor {
		anchorCount = 1
	}
	if swarm.IsReviewSwarm(preset, effectiveKind, diffRef, effectiveIsolationMode, effectiveAnchorAdj) {
		reviewCap := swarm.MaxReviewWorkersHardCap
		if cfgCap := s.bundle.Daemon.Swarm.MaxReviewWorkers; cfgCap > 0 && cfgCap < reviewCap {
			reviewCap = cfgCap
		}
		if req.WorkerCount != nil && *req.WorkerCount+anchorCount > reviewCap {
			if anchorCount > 0 {
				writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("review swarm worker_count %d plus anchor (%d total) exceeds maximum %d", *req.WorkerCount, *req.WorkerCount+anchorCount, reviewCap))
			} else {
				writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("review swarm worker_count %d exceeds maximum %d", *req.WorkerCount, reviewCap))
			}
			return
		}
		if len(lenses)+anchorCount > reviewCap {
			if anchorCount > 0 {
				writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("review swarm lenses count %d plus anchor (%d total) exceeds maximum %d", len(lenses), len(lenses)+anchorCount, reviewCap))
			} else {
				writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("review swarm lenses count %d exceeds maximum %d", len(lenses), reviewCap))
			}
			return
		}
	}
	var primaryPtr *string
	if req.PrimaryProjectID != nil && strings.TrimSpace(*req.PrimaryProjectID) != "" {
		pid := strings.TrimSpace(*req.PrimaryProjectID)
		primaryPtr = &pid
	}
	worktreePath := strings.TrimSpace(req.WorktreePath)
	if primaryPtr != nil || worktreePath != "" {
		projMap, _, err := s.loadProjectMap(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
		if primaryPtr != nil {
			if _, ok := s.lookupProjectRootPath(*primaryPtr, projMap); !ok {
				writeJSONError(w, http.StatusUnprocessableEntity, "unknown_project", fmt.Sprintf("unknown primary_project_id %q", *primaryPtr))
				return
			}
		}
		if worktreePath != "" {
			if !s.isAllowedSwarmWorktreePath(worktreePath, projMap) {
				writeJSONError(w, http.StatusBadRequest, "bad_request", "worktree_path must match a configured project, managed worktree, or managed scratch directory")
				return
			}
			worktreePath = filepath.Clean(worktreePath)
		}
	}
	var workerCount *int
	if req.WorkerCount != nil {
		wc := *req.WorkerCount
		workerCount = &wc
	}
	var includeAnchor *bool
	if req.IncludeAnchor != nil {
		ia := *req.IncludeAnchor
		includeAnchor = &ia
	}
	var anchorAdjudicates *bool
	if req.AnchorAdjudicates != nil {
		aa := *req.AnchorAdjudicates
		anchorAdjudicates = &aa
	}
	waitTimeoutSec := req.WaitTimeoutSec
	if req.Wait && waitTimeoutSec == 0 {
		waitTimeoutSec = mcp.DefaultSwarmWaitTimeoutSec
	}

	info, err := s.swarm.StartRun(r.Context(), mcp.SwarmStartRequest{
		OriginSessionID:   strings.TrimSpace(req.OriginSessionID),
		PrimaryProjectID:  primaryPtr,
		WorktreePath:      worktreePath,
		Preset:            preset,
		Kind:              kind,
		Title:             title,
		Goal:              goal,
		DiffRef:           diffRef,
		IsolationMode:     isolationMode,
		WorkerCount:       workerCount,
		IncludeAnchor:     includeAnchor,
		AnchorAdjudicates: anchorAdjudicates,
		Lenses:            lenses,
		Anchor:            anchor,
		TimeoutSec:        req.TimeoutSec,
		MaxCostUSD:        req.MaxCostUSD,
		Quorum:            req.Quorum,
		Wait:              req.Wait,
		WaitTimeoutSec:    waitTimeoutSec,
	})
	if err != nil {
		s.writeSwarmErr(w, err)
		return
	}
	if info.Members == nil {
		info.Members = []mcp.SwarmMemberInfo{}
	}
	s.writeJSON(w, http.StatusCreated, info)
}

func (s *Server) handleGetSwarm(w http.ResponseWriter, r *http.Request) {
	if s.swarm == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "swarm_unavailable", "swarm engine not configured")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "swarm id is required")
		return
	}
	includeEntries, err := parseOptionalBoolQuery(r.URL.Query().Get("include_entries"), true)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid include_entries value")
		return
	}
	sinceSeq, err := parseNonNegativeInt64Query(r, "since_seq")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	limit, err := parseEventLimit(r, mcp.DefaultSwarmBoardLimit, mcp.MaxSwarmBoardLimit)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	info, err := s.swarm.GetRun(r.Context(), id, includeEntries, sinceSeq, limit)
	if err != nil {
		s.writeSwarmErr(w, err)
		return
	}
	if info.Members == nil {
		info.Members = []mcp.SwarmMemberInfo{}
	}
	s.writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleControlSwarm(w http.ResponseWriter, r *http.Request) {
	if s.swarm == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "swarm_unavailable", "swarm engine not configured")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "swarm id is required")
		return
	}
	var req struct {
		Action   string             `json:"action"`
		MemberID string             `json:"member_id"`
		Text     string             `json:"text"`
		Member   *mcp.SwarmLensSpec `json:"member"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	action := strings.TrimSpace(req.Action)
	memberID := strings.TrimSpace(req.MemberID)
	text := strings.TrimSpace(req.Text)
	var member *mcp.SwarmLensSpec
	switch action {
	case "steer":
		if text == "" {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "text is required for steer")
			return
		}
	case "add_member":
		if s.IsDraining() {
			writeJSONError(w, http.StatusServiceUnavailable, "draining", "server is draining; refusing new swarm member")
			return
		}
		if req.Member == nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "member is required for add_member")
			return
		}
		norm, errMsg := normalizeAndValidateRestSwarmLens("member", *req.Member)
		if errMsg != "" {
			writeJSONError(w, http.StatusBadRequest, "bad_request", errMsg)
			return
		}
		member = &norm
	case "cancel_member":
		if memberID == "" {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "member_id is required for cancel_member")
			return
		}
	case "cancel":
	default:
		writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("unsupported action %q (must be steer, add_member, cancel_member, or cancel)", action))
		return
	}

	info, err := s.swarm.ControlRun(r.Context(), mcp.SwarmControlRequest{
		RunID:    id,
		Action:   action,
		MemberID: memberID,
		Text:     text,
		Member:   member,
	})
	if err != nil {
		s.writeSwarmErr(w, err)
		return
	}
	if info.Members == nil {
		info.Members = []mcp.SwarmMemberInfo{}
	}
	s.writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleDeleteSwarm(w http.ResponseWriter, r *http.Request) {
	if s.swarm == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "swarm_unavailable", "swarm engine not configured")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "swarm id is required")
		return
	}
	if err := s.swarm.DeleteRun(r.Context(), id); err != nil {
		s.writeSwarmErr(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"id":      id,
	})
}
