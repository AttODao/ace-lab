package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/swarm"
)

type stubSideSwarmRuntime struct {
	mu      sync.Mutex
	runs    []mcp.SwarmRunSummary
	details map[string]mcp.SwarmRunInfo
}

func (s *stubSideSwarmRuntime) StartRun(context.Context, mcp.SwarmStartRequest) (mcp.SwarmRunInfo, error) {
	return mcp.SwarmRunInfo{}, nil
}
func (s *stubSideSwarmRuntime) WaitRun(context.Context, string, time.Duration) (mcp.SwarmRunInfo, error) {
	return mcp.SwarmRunInfo{}, nil
}
func (s *stubSideSwarmRuntime) GetRun(_ context.Context, runID string, _ bool, _ int64, _ int) (mcp.SwarmRunInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if info, ok := s.details[runID]; ok {
		return info, nil
	}
	return mcp.SwarmRunInfo{}, swarm.ErrSwarmNotFound
}
func (s *stubSideSwarmRuntime) ListRuns(_ context.Context, _ bool, originSessionID string, limit int) ([]mcp.SwarmRunSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []mcp.SwarmRunSummary{}
	for _, r := range s.runs {
		if originSessionID != "" {
			if r.OriginSessionID == nil || *r.OriginSessionID != originSessionID {
				continue
			}
		}
		out = append(out, r)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}
func (s *stubSideSwarmRuntime) ControlRun(context.Context, mcp.SwarmControlRequest) (mcp.SwarmRunInfo, error) {
	return mcp.SwarmRunInfo{}, nil
}
func (s *stubSideSwarmRuntime) PostEntry(context.Context, string, mcp.SwarmEntryInput) (mcp.SwarmBoardEntry, error) {
	return mcp.SwarmBoardEntry{}, nil
}
func (s *stubSideSwarmRuntime) ReadBoard(context.Context, string, int64, int) ([]mcp.SwarmBoardEntry, int64, error) {
	return nil, 0, nil
}
func (s *stubSideSwarmRuntime) DeleteRun(context.Context, string) error { return nil }
func (s *stubSideSwarmRuntime) CancelAll(context.Context) int           { return 0 }
func (s *stubSideSwarmRuntime) CancelByOriginSession(context.Context, string) int {
	return 0
}
func (s *stubSideSwarmRuntime) ActiveRunCount() int { return 0 }

func TestSideSessionCRUDIsolationSyncAndWorktreeProtection(t *testing.T) {
	env := newTestEnv(t, envConfig{})
	// Add a read-only profile and model to the test bundle for side_session slot sync testing.
	env.server.bundle.Profiles["ro-prof"] = config.ModelBehaviorProfile{
		ProfileID:    "ro-prof",
		EditStrategy: config.EditStrategyConfig{Mode: "read_only", BlockShellFileMutation: true},
		ToolPreset:   config.ToolPresetConfig{Preset: "standard", ToolOutputMaxLines: 200},
	}
	env.server.bundle.Routing.Models = append(env.server.bundle.Routing.Models, config.ModelCatalogEntry{
		Model:           "model-ro",
		DisplayName:     "ReadOnly Model",
		Engine:          "eng-a",
		BehaviorProfile: "ro-prof",
		Efforts:         []string{"low", "medium"},
		DefaultEffort:   "low",
	})

	// Create a managed worktree directory inside worktreesRoot to prove side-session delete NEVER removes it.
	parentWorktree := filepath.Join(env.server.worktreesRoot(), "pf", "parent-wt-guard")
	if err := os.MkdirAll(parentWorktree, 0o700); err != nil {
		t.Fatalf("mkdir parentWorktree: %v", err)
	}
	sentinelFile := filepath.Join(parentWorktree, "keep.txt")
	if err := os.WriteFile(sentinelFile, []byte("do-not-delete"), 0o600); err != nil {
		t.Fatalf("write sentinelFile: %v", err)
	}

	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": "pf",
		"linked_project_ids": []string{"df"},
		"title":              "Parent Session",
	})
	if st != http.StatusCreated {
		t.Fatalf("create parent status=%d body=%s", st, string(raw))
	}
	var parent sessionView
	if err := json.Unmarshal(raw, &parent); err != nil {
		t.Fatalf("decode parent: %v", err)
	}
	if _, err := env.store.Writer().Exec(
		`UPDATE sessions SET worktree_path = ? WHERE id = ?;`,
		parentWorktree, parent.ID,
	); err != nil {
		t.Fatalf("update parent worktree_path: %v", err)
	}

	// 1. GET before creation -> exists: false.
	st, raw = env.doJSON(http.MethodGet, "/api/v1/sessions/"+parent.ID+"/side-session", nil)
	if st != http.StatusOK {
		t.Fatalf("GET missing side-session status=%d body=%s", st, string(raw))
	}
	var getEmpty struct {
		Exists          bool            `json:"exists"`
		ParentSessionID string          `json:"parent_session_id"`
		ConfiguredSlot  featureSlotView `json:"configured_slot"`
		Events          []eventView     `json:"events"`
	}
	if err := json.Unmarshal(raw, &getEmpty); err != nil {
		t.Fatalf("decode empty side-session: %v", err)
	}
	if getEmpty.Exists || getEmpty.ParentSessionID != parent.ID || getEmpty.ConfiguredSlot.Slot != config.FeatureSlotSideSession || len(getEmpty.Events) != 0 {
		t.Fatalf("unexpected empty side-session response: %+v", getEmpty)
	}

	// 2. POST with empty body -> 201 Created.
	st, raw = env.doRawJSON(http.MethodPost, "/api/v1/sessions/"+parent.ID+"/side-session", "", nil)
	if st != http.StatusCreated {
		t.Fatalf("POST create side-session status=%d body=%s", st, string(raw))
	}
	var createdSide struct {
		Exists          bool            `json:"exists"`
		ParentSessionID string          `json:"parent_session_id"`
		Session         sessionView     `json:"session"`
		Events          []eventView     `json:"events"`
		ConfiguredSlot  featureSlotView `json:"configured_slot"`
	}
	if err := json.Unmarshal(raw, &createdSide); err != nil {
		t.Fatalf("decode created side-session: %v", err)
	}
	side := createdSide.Session
	if !createdSide.Exists || createdSide.ParentSessionID != parent.ID || side.ID == "" || side.Source != "side_session" || side.Mode != "ask_plan" || side.UnattendedMode {
		t.Fatalf("unexpected created side-session: %+v", createdSide)
	}
	if side.ParentSessionID == nil || *side.ParentSessionID != parent.ID || side.WorktreePath != parentWorktree {
		t.Fatalf("side session did not inherit parent linkage/worktree: %+v", side)
	}
	if side.PrimaryProjectID == nil || *side.PrimaryProjectID != "pf" || len(side.LinkedProjectIDs) != 1 || side.LinkedProjectIDs[0] != "df" {
		t.Fatalf("side session did not inherit parent projects: %+v", side)
	}

	// 3. POST again -> 200 idempotent return of same side session.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+parent.ID+"/side-session", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("POST idempotent side-session status=%d body=%s", st, string(raw))
	}
	var sameSide struct {
		Session sessionView `json:"session"`
	}
	if err := json.Unmarshal(raw, &sameSide); err != nil {
		t.Fatalf("decode idempotent side-session: %v", err)
	}
	if sameSide.Session.ID != side.ID {
		t.Fatalf("idempotent POST returned different side ID %q, want %q", sameSide.Session.ID, side.ID)
	}

	// 4. Hidden from /api/v1/bootstrap and /api/v1/sessions.
	st, raw = env.doJSON(http.MethodGet, "/api/v1/bootstrap", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /api/v1/bootstrap status=%d body=%s", st, string(raw))
	}
	if strings.Contains(string(raw), side.ID) {
		t.Fatalf("side session %s leaked into /api/v1/bootstrap", side.ID)
	}
	st, raw = env.doJSON(http.MethodGet, "/api/v1/sessions?include_archive=true", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions status=%d body=%s", st, string(raw))
	}
	if strings.Contains(string(raw), side.ID) {
		t.Fatalf("side session %s leaked into /api/v1/sessions", side.ID)
	}

	// 5. Reject nested side sessions and read-only mutations on side session.
	for _, tc := range []struct {
		method string
		path   string
		body   any
		code   string
	}{
		{http.MethodGet, "/api/v1/sessions/" + side.ID + "/side-session", nil, "nested_side_session_forbidden"},
		{http.MethodPost, "/api/v1/sessions/" + side.ID + "/side-session", map[string]any{}, "nested_side_session_forbidden"},
		{http.MethodDelete, "/api/v1/sessions/" + side.ID + "/side-session", nil, "nested_side_session_forbidden"},
		{http.MethodPatch, "/api/v1/sessions/" + side.ID, map[string]any{"mode": "act"}, "side_session_read_only"},
		{http.MethodPost, "/api/v1/sessions/" + side.ID + "/messages", map[string]any{"content": "hi", "mode": "act"}, "side_session_read_only"},
		{http.MethodPatch, "/api/v1/sessions/" + side.ID + "/project", map[string]any{"linked_project_ids": []string{}}, "side_session_read_only"},
		{http.MethodPost, "/api/v1/sessions/" + side.ID + "/rewind", map[string]any{"turn_seq": 1, "mode": "preview"}, "side_session_read_only"},
		{http.MethodPost, "/api/v1/sessions/" + side.ID + "/handoff", map[string]any{}, "side_session_read_only"},
	} {
		st, raw = env.doJSON(tc.method, tc.path, tc.body)
		if st != http.StatusUnprocessableEntity {
			t.Fatalf("%s %s status=%d want 422 body=%s", tc.method, tc.path, st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, tc.code)
	}

	// 6. Updating feature_models.side_session to read_only model syncs the existing side session & clears acp_session_ref.
	if _, err := env.store.Writer().Exec(`UPDATE sessions SET acp_session_ref = 'old-acp-ref' WHERE id = ?;`, side.ID); err != nil {
		t.Fatalf("seed acp_session_ref: %v", err)
	}
	st, raw = env.doJSON(http.MethodPatch, "/api/v1/settings", map[string]any{
		"feature_models": map[string]any{
			"side_session": map[string]any{"engine": "eng-a", "model": "model-ro", "effort": "low"},
		},
	})
	if st != http.StatusOK {
		t.Fatalf("PATCH feature_models.side_session status=%d body=%s", st, string(raw))
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+parent.ID+"/side-session", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("POST get side-session after slot update status=%d body=%s", st, string(raw))
	}
	var synced struct {
		Session sessionView `json:"session"`
	}
	if err := json.Unmarshal(raw, &synced); err != nil {
		t.Fatalf("decode synced side-session: %v", err)
	}
	if synced.Session.ModelID != "model-ro" || synced.Session.BehaviorProfileID != "ro-prof" || synced.Session.Effort != "low" || synced.Session.ACPSessionRef != nil {
		t.Fatalf("side session did not sync new slot or clear acp_session_ref: %+v", synced.Session)
	}

	// 7. Reset replaces side session with a new ID and preserves parent's managed worktree.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+parent.ID+"/side-session", map[string]any{"reset": true})
	if st != http.StatusCreated {
		t.Fatalf("POST reset side-session status=%d body=%s", st, string(raw))
	}
	var resetResp struct {
		Session sessionView `json:"session"`
	}
	if err := json.Unmarshal(raw, &resetResp); err != nil {
		t.Fatalf("decode reset side-session: %v", err)
	}
	if resetResp.Session.ID == "" || resetResp.Session.ID == side.ID {
		t.Fatalf("reset did not create a new side session: old=%q new=%q", side.ID, resetResp.Session.ID)
	}
	if _, err := os.Stat(sentinelFile); err != nil {
		t.Fatalf("reset side session deleted parent worktree sentinel: %v", err)
	}

	// 8. DELETE /api/v1/sessions/{sideID} directly must NOT remove parent's managed worktree.
	st, raw = env.doJSON(http.MethodDelete, "/api/v1/sessions/"+resetResp.Session.ID, nil)
	if st != http.StatusOK {
		t.Fatalf("DELETE direct side session status=%d body=%s", st, string(raw))
	}
	if _, err := os.Stat(sentinelFile); err != nil {
		t.Fatalf("direct DELETE side session removed parent worktree sentinel: %v", err)
	}

	// 9. Create again, delete via DELETE /side-session -> deleted_count=1, parent worktree intact.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+parent.ID+"/side-session", map[string]any{})
	if st != http.StatusCreated {
		t.Fatalf("POST recreate side-session status=%d body=%s", st, string(raw))
	}
	st, raw = env.doJSON(http.MethodDelete, "/api/v1/sessions/"+parent.ID+"/side-session", nil)
	if st != http.StatusOK {
		t.Fatalf("DELETE side-session status=%d body=%s", st, string(raw))
	}
	var delSideResp struct {
		Deleted      bool `json:"deleted"`
		DeletedCount int  `json:"deleted_count"`
	}
	if err := json.Unmarshal(raw, &delSideResp); err != nil {
		t.Fatalf("decode delete side-session: %v", err)
	}
	if !delSideResp.Deleted || delSideResp.DeletedCount != 1 {
		t.Fatalf("unexpected delete side-session response: %+v", delSideResp)
	}
	if _, err := os.Stat(sentinelFile); err != nil {
		t.Fatalf("DELETE /side-session removed parent worktree sentinel: %v", err)
	}

	// 10. Deleting parent cascades deletion of child side session.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+parent.ID+"/side-session", map[string]any{})
	if st != http.StatusCreated {
		t.Fatalf("POST side-session before parent delete status=%d body=%s", st, string(raw))
	}
	var cascadeSide struct {
		Session sessionView `json:"session"`
	}
	if err := json.Unmarshal(raw, &cascadeSide); err != nil {
		t.Fatalf("decode cascade side-session: %v", err)
	}
	st, raw = env.doJSON(http.MethodDelete, "/api/v1/sessions/"+parent.ID, nil)
	if st != http.StatusOK {
		t.Fatalf("DELETE parent status=%d body=%s", st, string(raw))
	}
	if _, err := env.server.loadSessionRow(context.Background(), cascadeSide.Session.ID); err == nil {
		t.Fatalf("child side session %s survived parent deletion", cascadeSide.Session.ID)
	}

	// 11. Archived parent rejects side-session creation with 409.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"title": "To Archive"})
	if st != http.StatusCreated {
		t.Fatalf("create arch parent status=%d body=%s", st, string(raw))
	}
	var archParent sessionView
	if err := json.Unmarshal(raw, &archParent); err != nil {
		t.Fatalf("decode arch parent: %v", err)
	}
	st, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+archParent.ID, map[string]any{"attention_state": "archived"})
	if st != http.StatusOK {
		t.Fatalf("archive parent status=%d body=%s", st, string(raw))
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+archParent.ID+"/side-session", map[string]any{})
	if st != http.StatusConflict {
		t.Fatalf("POST side-session on archived parent status=%d want 409 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "session_archived")
}

func mustMarshalJSONString(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(b)
}

func TestInspectParentContextScopingAndMCPWiring(t *testing.T) {
	env := newTestEnv(t, envConfig{})
	ctx := context.Background()

	// Add a 3rd unlinked project ("extra") that must NEVER leak into parent's context.
	extraRoot := filepath.Join(env.tmp, "extra-proj")
	if err := os.MkdirAll(extraRoot, 0o700); err != nil {
		t.Fatalf("mkdir extraRoot: %v", err)
	}
	if _, err := env.store.Writer().ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, created_at)
		VALUES ('extra', 'EX', 'app', 'Extra Unlinked', ?, '["secret"]', 'red', 1750000000);`, extraRoot,
	); err != nil {
		t.Fatalf("insert extra project: %v", err)
	}

	// Write .ace/project.toml gate for primary project "pf".
	pfCfg, ok := env.server.projectConfigByID("pf")
	if !ok {
		t.Fatalf("project pf missing")
	}
	if err := os.MkdirAll(filepath.Join(pfCfg.RootPath, ".ace"), 0o700); err != nil {
		t.Fatalf("mkdir pf .ace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pfCfg.RootPath, ".ace", "project.toml"), []byte("[[gates]]\nname = \"unit\"\ncmd = \"go test ./...\"\n"), 0o600); err != nil {
		t.Fatalf("write pf project.toml: %v", err)
	}

	// Create parent session (primary=pf, linked=[df]) and an unrelated other session.
	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": "pf",
		"linked_project_ids": []string{"df"},
		"title":              "Scoped Parent",
	})
	if st != http.StatusCreated {
		t.Fatalf("create parent status=%d body=%s", st, string(raw))
	}
	var parent sessionView
	if err := json.Unmarshal(raw, &parent); err != nil {
		t.Fatalf("decode parent: %v", err)
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": "extra",
		"title":              "Unrelated Session",
	})
	if st != http.StatusCreated {
		t.Fatalf("create other status=%d body=%s", st, string(raw))
	}
	var other sessionView
	if err := json.Unmarshal(raw, &other); err != nil {
		t.Fatalf("decode other: %v", err)
	}

	seq1, err := env.store.InsertEvent(ctx, db.EventRecord{
		SessionID: parent.ID, TurnSeq: 1, Layer: 1, Kind: "user_message", SummaryText: "parent turn 1", CreatedAt: 1750000010,
	})
	if err != nil {
		t.Fatalf("insert parent event 1: %v", err)
	}
	seq2, err := env.store.InsertEvent(ctx, db.EventRecord{
		SessionID: parent.ID, TurnSeq: 1, Layer: 1, Kind: "assistant_message", SummaryText: "parent reply 1", CreatedAt: 1750000011,
	})
	if err != nil {
		t.Fatalf("insert parent event 2: %v", err)
	}
	if _, err := env.store.Writer().ExecContext(ctx, `
		INSERT INTO checkpoints(session_id, turn_seq, user_prompt_raw, changed_files_text, verification_status, created_at)
		VALUES (?, 1, 'parent turn 1', 'main.go', 'passed', 1750000012);`, parent.ID,
	); err != nil {
		t.Fatalf("insert checkpoint: %v", err)
	}
	if _, err := env.store.Writer().ExecContext(ctx, `
		INSERT INTO flow_runs(id, primary_project_id, origin_session_id, title, current_wave, total_waves, status, created_at)
		VALUES ('run-parent', 'pf', ?, 'Parent Flow', 0, 1, 'running', 1750000015),
		       ('run-other', 'extra', ?, 'Other Flow', 0, 1, 'running', 1750000016);`,
		parent.ID, other.ID,
	); err != nil {
		t.Fatalf("insert flow_runs: %v", err)
	}
	if _, err := env.store.Writer().ExecContext(ctx, `
		INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, worktree_path, lock_class, title, prompt_spec, status, error_summary, updated_at)
		VALUES ('n-parent', 'run-parent', 0, 'agent', 'pf', '/wt/p', 'light', 'Parent Node', 'spec', 'failed', 'lint failed', 1750000017),
		       ('n-other', 'run-other', 0, 'agent', 'extra', '/wt/o', 'light', 'Other Node', 'spec', 'running', '', 1750000018);`,
	); err != nil {
		t.Fatalf("insert flow_nodes: %v", err)
	}

	parentIDCopy := parent.ID
	otherIDCopy := other.ID
	env.server.swarm = &stubSideSwarmRuntime{
		runs: []mcp.SwarmRunSummary{
			{ID: "sw-parent", OriginSessionID: &parentIDCopy, Title: "Parent Swarm", Status: "completed", Kind: "explore"},
			{ID: "sw-other", OriginSessionID: &otherIDCopy, Title: "Other Swarm", Status: "running", Kind: "review"},
		},
		details: map[string]mcp.SwarmRunInfo{
			"sw-parent": {
				ID:              "sw-parent",
				OriginSessionID: &parentIDCopy,
				Title:           "Parent Swarm",
				Status:          "completed",
				Members:         []mcp.SwarmMemberInfo{{MemberID: "lens-1", Title: "Lens 1", Status: "completed"}},
			},
		},
	}

	ovAny, err := env.server.InspectParentContext(ctx, mcp.ParentContextRequest{ParentSessionID: parent.ID, Section: "overview"})
	if err != nil {
		t.Fatalf("InspectParentContext overview: %v", err)
	}
	ovStr := mustMarshalJSONString(t, ovAny)
	if !strings.Contains(ovStr, "Scoped Parent") || !strings.Contains(ovStr, "run-parent") || !strings.Contains(ovStr, "sw-parent") {
		t.Fatalf("overview missing expected parent data: %s", ovStr)
	}
	if strings.Contains(ovStr, "extra") || strings.Contains(ovStr, "run-other") || strings.Contains(ovStr, "sw-other") {
		t.Fatalf("overview leaked unrelated project/flow/swarm: %s", ovStr)
	}

	evAny, err := env.server.InspectParentContext(ctx, mcp.ParentContextRequest{ParentSessionID: parent.ID, Section: "events", AfterSeq: seq1, Limit: 10})
	if err != nil {
		t.Fatalf("InspectParentContext events: %v", err)
	}
	evStr := mustMarshalJSONString(t, evAny)
	if !strings.Contains(evStr, "parent reply 1") || strings.Contains(evStr, "parent turn 1") || seq2 <= seq1 {
		t.Fatalf("events pagination unexpected: %s", evStr)
	}

	cpAny, err := env.server.InspectParentContext(ctx, mcp.ParentContextRequest{ParentSessionID: parent.ID, Section: "checkpoints"})
	if err != nil {
		t.Fatalf("InspectParentContext checkpoints: %v", err)
	}
	if cpStr := mustMarshalJSONString(t, cpAny); !strings.Contains(cpStr, "main.go") {
		t.Fatalf("checkpoints missing expected file: %s", cpStr)
	}

	projAny, err := env.server.InspectParentContext(ctx, mcp.ParentContextRequest{ParentSessionID: parent.ID, Section: "projects"})
	if err != nil {
		t.Fatalf("InspectParentContext projects: %v", err)
	}
	projStr := mustMarshalJSONString(t, projAny)
	if !strings.Contains(projStr, `"id":"pf"`) || !strings.Contains(projStr, `"id":"df"`) || !strings.Contains(projStr, `"name":"unit"`) {
		t.Fatalf("projects section missing pf/df/gates: %s", projStr)
	}
	if strings.Contains(projStr, `"id":"extra"`) {
		t.Fatalf("projects section leaked unlinked project extra: %s", projStr)
	}

	flowAny, err := env.server.InspectParentContext(ctx, mcp.ParentContextRequest{ParentSessionID: parent.ID, Section: "flows"})
	if err != nil {
		t.Fatalf("InspectParentContext flows: %v", err)
	}
	flowStr := mustMarshalJSONString(t, flowAny)
	if !strings.Contains(flowStr, "n-parent") || !strings.Contains(flowStr, "lint failed") || strings.Contains(flowStr, "run-other") || strings.Contains(flowStr, "n-other") {
		t.Fatalf("flows section scoping mismatch: %s", flowStr)
	}

	swAny, err := env.server.InspectParentContext(ctx, mcp.ParentContextRequest{ParentSessionID: parent.ID, Section: "swarms"})
	if err != nil {
		t.Fatalf("InspectParentContext swarms: %v", err)
	}
	swStr := mustMarshalJSONString(t, swAny)
	if !strings.Contains(swStr, "sw-parent") || !strings.Contains(swStr, "lens-1") || strings.Contains(swStr, "sw-other") {
		t.Fatalf("swarms section scoping mismatch: %s", swStr)
	}

	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+parent.ID+"/side-session", map[string]any{})
	if st != http.StatusCreated {
		t.Fatalf("create side session status=%d body=%s", st, string(raw))
	}
	var sideResp struct {
		Session sessionView `json:"session"`
	}
	if err := json.Unmarshal(raw, &sideResp); err != nil {
		t.Fatalf("decode side session: %v", err)
	}
	if _, err := env.server.InspectParentContext(ctx, mcp.ParentContextRequest{ParentSessionID: sideResp.Session.ID, Section: "overview"}); err == nil {
		t.Fatalf("InspectParentContext unexpectedly accepted a side session as parent")
	}

	// Verify server.New wired SetParentContextProvider so ace_parent_context is registered on MCP for side sessions.
	sideTools := env.mcpSrv.ListToolsForContext(mcp.ToolVisibilityContext{
		IsSideSession:   true,
		ParentSessionID: parent.ID,
	})
	foundParentCtxTool := false
	for _, td := range sideTools {
		if td.Name == "ace_parent_context" {
			foundParentCtxTool = true
			break
		}
	}
	if !foundParentCtxTool {
		t.Fatalf("ace_parent_context not registered on MCP for side sessions: %+v", sideTools)
	}
}

func TestSettingsAutoTitleIntervalAndReadOnlySlots(t *testing.T) {
	env := newTestEnv(t, envConfig{})
	env.server.bundle.Profiles["ro-prof"] = config.ModelBehaviorProfile{
		ProfileID:    "ro-prof",
		EditStrategy: config.EditStrategyConfig{Mode: "read_only", BlockShellFileMutation: true},
		ToolPreset:   config.ToolPresetConfig{Preset: "standard", ToolOutputMaxLines: 200},
	}
	env.server.bundle.Routing.Models = append(env.server.bundle.Routing.Models, config.ModelCatalogEntry{
		Model:           "model-ro",
		DisplayName:     "ReadOnly Model",
		Engine:          "eng-a",
		BehaviorProfile: "ro-prof",
		Efforts:         []string{"low", "medium"},
		DefaultEffort:   "low",
	})

	sub := env.bus.Subscribe(32)
	defer sub.Close()

	// Valid bounds: 0, 1, 50.
	for _, validVal := range []int{0, 1, 50} {
		st, raw := env.doJSON(http.MethodPatch, "/api/v1/settings", map[string]any{"auto_title_interval": validVal})
		if st != http.StatusOK {
			t.Fatalf("PATCH auto_title_interval=%d status=%d body=%s", validVal, st, string(raw))
		}
		var resp settingsResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("decode PATCH response: %v", err)
		}
		if resp.Settings.AutoTitleInterval != validVal {
			t.Fatalf("auto_title_interval = %d, want %d", resp.Settings.AutoTitleInterval, validVal)
		}
	}
	if evs := collectBusEvents(sub); len(evs) != 3 {
		t.Fatalf("valid auto_title_interval PATCHes emitted %d bus events, want 3", len(evs))
	}

	// Invalid bounds: -1 and 51 -> 422 invalid_auto_title_interval with zero side effects.
	beforeSet, beforeRev := env.server.CurrentSettings()
	for _, badVal := range []int{-1, 51} {
		st, raw := env.doJSON(http.MethodPatch, "/api/v1/settings", map[string]any{"auto_title_interval": badVal})
		if st != http.StatusUnprocessableEntity {
			t.Fatalf("PATCH auto_title_interval=%d status=%d want 422 body=%s", badVal, st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, "invalid_auto_title_interval")
	}
	afterSet, afterRev := env.server.CurrentSettings()
	if afterRev != beforeRev || afterSet.AutoTitleInterval != beforeSet.AutoTitleInterval {
		t.Fatalf("invalid auto_title_interval mutated state: before=(%d,rev=%d) after=(%d,rev=%d)", beforeSet.AutoTitleInterval, beforeRev, afterSet.AutoTitleInterval, afterRev)
	}
	if evs := collectBusEvents(sub); len(evs) != 0 {
		t.Fatalf("invalid auto_title_interval emitted %d bus events, want 0", len(evs))
	}

	// WorkspaceAdminController.UpdateSettings forwards AutoTitleInterval.
	ctrl := env.server.NewWorkspaceAdminController()
	four := 4
	resAny, err := ctrl.UpdateSettings(context.Background(), mcp.SettingsPatchRequest{AutoTitleInterval: &four})
	if err != nil {
		t.Fatalf("UpdateSettings(auto_title_interval=4): %v", err)
	}
	resTyped, ok := resAny.(settingsResponse)
	if !ok || resTyped.Settings.AutoTitleInterval != 4 {
		t.Fatalf("UpdateSettings result mismatch: %+v", resAny)
	}
	bad := 51
	if _, err := ctrl.UpdateSettings(context.Background(), mcp.SettingsPatchRequest{AutoTitleInterval: &bad}); err == nil {
		t.Fatalf("UpdateSettings(auto_title_interval=51) unexpectedly succeeded")
	}

	// Read-only models are accepted for feature_models.side_session and feature_models.auto_title.
	st, raw := env.doJSON(http.MethodPatch, "/api/v1/settings", map[string]any{
		"feature_models": map[string]any{
			"side_session": map[string]any{"engine": "eng-a", "model": "model-ro", "effort": "low"},
			"auto_title":   map[string]any{"engine": "eng-a", "model": "model-ro", "effort": "medium"},
		},
	})
	if st != http.StatusOK {
		t.Fatalf("PATCH read_only side_session/auto_title status=%d body=%s", st, string(raw))
	}
	var roResp settingsResponse
	if err := json.Unmarshal(raw, &roResp); err != nil {
		t.Fatalf("decode roResp: %v", err)
	}
	sideSlot := findFeatureSlot(t, roResp.FeatureSlots, config.FeatureSlotSideSession)
	titleSlot := findFeatureSlot(t, roResp.FeatureSlots, config.FeatureSlotAutoTitle)
	if !sideSlot.Overridden || sideSlot.Effective.ModelID != "model-ro" || sideSlot.Effective.Effort != "low" {
		t.Fatalf("unexpected side_session slot: %+v", sideSlot)
	}
	if !titleSlot.Overridden || titleSlot.Effective.ModelID != "model-ro" || titleSlot.Effective.Effort != "medium" {
		t.Fatalf("unexpected auto_title slot: %+v", titleSlot)
	}
}

func TestSanitizeAutoTitle(t *testing.T) {
	longInput := strings.Repeat("あ", 100)
	wantLong := strings.Repeat("あ", 80)
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "Fix login redirect loop", "Fix login redirect loop"},
		{"code_fence_and_multiline", "```text\n\"Title: Debug SQLite WAL lock\"\nSecond line ignored\n```", "Debug SQLite WAL lock"},
		{"japanese_quotes_and_prefix", "タイトル：「サイドセッション機能の実装」", "サイドセッション機能の実装"},
		{"markdown_heading_and_backticks", "## `Auto Title   Spacing\tTest`", "Auto Title Spacing Test"},
		{"bullet_and_session_title", "- Session Title: 'Add tests'", "Add tests"},
		{"truncate_80_runes", longInput, wantLong},
		{"empty_fences_only", "```\n   \n```", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeAutoTitle(tc.in); got != tc.want {
				t.Fatalf("sanitizeAutoTitle(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

type autoTitleTestDriver struct {
	sessionID    string
	staticPrefix string
	tracker      *autoTitleTestTracker
}

type autoTitleTestTracker struct {
	mu               sync.Mutex
	autoTitleCount   atomic.Int64
	titleReplies     []string
	sidePrefixes     []string
	autoTitleEntered chan struct{}
	autoTitleRelease chan struct{}
	blockNextAuto    bool
}

func (d *autoTitleTestDriver) PID() int            { return 0 }
func (d *autoTitleTestDriver) LastUsed() time.Time { return time.Now() }
func (d *autoTitleTestDriver) Touch()              {}
func (d *autoTitleTestDriver) Close()              {}
func (d *autoTitleTestDriver) NewSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "acp-" + d.sessionID, nil
}
func (d *autoTitleTestDriver) LoadSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *autoTitleTestDriver) ForkSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "", acp.ErrForkUnsupported
}
func (d *autoTitleTestDriver) Steer(context.Context, string, string) (bool, error) { return false, nil }
func (d *autoTitleTestDriver) CancelSession(string) error                          { return nil }
func (d *autoTitleTestDriver) Prompt(_ context.Context, _ string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	if strings.HasPrefix(d.sessionID, "auto-title-") {
		n := int(d.tracker.autoTitleCount.Add(1))
		d.tracker.mu.Lock()
		block := d.tracker.blockNextAuto
		d.tracker.blockNextAuto = false
		entered := d.tracker.autoTitleEntered
		release := d.tracker.autoTitleRelease
		reply := "Generated Title"
		if n-1 < len(d.tracker.titleReplies) {
			reply = d.tracker.titleReplies[n-1]
		}
		d.tracker.mu.Unlock()
		if block && entered != nil {
			close(entered)
			<-release
		}
		return acp.SessionPromptResult{StopReason: "end_turn", Text: reply}, nil
	}
	if strings.Contains(d.staticPrefix, "Side Session Mode") {
		d.tracker.mu.Lock()
		d.tracker.sidePrefixes = append(d.tracker.sidePrefixes, d.staticPrefix)
		d.tracker.mu.Unlock()
	}
	return acp.SessionPromptResult{StopReason: "end_turn", Text: "chat reply ok"}, nil
}

func TestAutoTitleTriggerTimingManualRenameAndSideSessionDispatch(t *testing.T) {
	env := newTestEnv(t, envConfig{})
	ctx := context.Background()
	tracker := &autoTitleTestTracker{
		titleReplies: []string{
			`"Title: Alpha Goal"`,
			"Beta Refined Goal",
			"Gamma Final Goal",
			"Stale AI Title",
		},
	}

	acpMgr := acp.NewWorkerManager(
		acp.WithStore(env.store),
		acp.WithBlobStore(env.blobStore),
		acp.WithEventBus(env.bus),
		acp.WithClock(env.clock),
		acp.WithDriverFactory(acp.DefaultDriverKind, func(_ context.Context, cfg acp.SessionConfig, _ acp.DriverLimits) (acp.EngineDriver, error) {
			return &autoTitleTestDriver{
				sessionID:    cfg.SessionID,
				staticPrefix: cfg.StaticPrefix,
				tracker:      tracker,
			}, nil
		}),
	)
	t.Cleanup(func() {
		acpMgr.Shutdown(context.Background())
	})
	env.acpMgr = acpMgr
	env.server.acp = acpMgr
	env.server.fixtureMode = false

	busSub := env.bus.Subscribe(128)
	defer busSub.Close()

	// 1. Interval=2 (default): send 1 triggers auto-title, updates sessions.title + events_fts + publishes session_updated.
	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": "pf",
		"title":              "Initial Title",
		"initial_message":    "Help me debug the alpha pipeline",
	})
	if st != http.StatusCreated {
		t.Fatalf("create session status=%d body=%s", st, string(raw))
	}
	var sess sessionView
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	requireEventually(t, 5*time.Second, "turn 1 idle and title updated to Alpha Goal", func() bool {
		r, err := env.server.loadSessionRow(ctx, sess.ID)
		return err == nil && r.AttentionState == "idle" && r.TurnCount == 1 && r.Title == "Alpha Goal"
	})
	if got := tracker.autoTitleCount.Load(); got != 1 {
		t.Fatalf("autoTitleCount after send 1 = %d, want 1", got)
	}
	hits, err := env.store.SearchEvents(ctx, "ALL", "Alpha Goal")
	if err != nil || len(hits) == 0 {
		t.Fatalf("events_fts not updated for auto-title: hits=%+v err=%v", hits, err)
	}
	sawTitleEvent := false
	for _, ev := range collectBusEvents(busSub) {
		if ev.SessionID == sess.ID && ev.Kind == "session_updated" && strings.Contains(ev.Payload, `"title"`) {
			sawTitleEvent = true
		}
	}
	if !sawTitleEvent {
		t.Fatalf("missing session_updated reason=title event after auto-title")
	}

	sendAndWaitTurn := func(sid, msg string, wantTurn int) {
		t.Helper()
		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sid+"/messages", map[string]any{
			"content":  msg,
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send turn %d status=%d body=%s", wantTurn, st, string(raw))
		}
		requireEventually(t, 5*time.Second, "turn idle", func() bool {
			r, lerr := env.server.loadSessionRow(ctx, sid)
			return lerr == nil && r.AttentionState == "idle" && r.TurnCount == wantTurn
		})
	}

	// Send 2: must NOT trigger auto-title (interval=2 triggers 1, 3, 5).
	sendAndWaitTurn(sess.ID, "follow-up turn 2", 2)
	if got := tracker.autoTitleCount.Load(); got != 1 {
		t.Fatalf("autoTitleCount after send 2 = %d, want 1", got)
	}

	// Send 3: triggers auto-title #2 -> "Beta Refined Goal".
	sendAndWaitTurn(sess.ID, "follow-up turn 3", 3)
	requireEventually(t, 5*time.Second, "title updated on send 3", func() bool {
		r, lerr := env.server.loadSessionRow(ctx, sess.ID)
		return lerr == nil && r.Title == "Beta Refined Goal"
	})
	if got := tracker.autoTitleCount.Load(); got != 2 {
		t.Fatalf("autoTitleCount after send 3 = %d, want 2", got)
	}

	// Send 4: must NOT trigger auto-title.
	sendAndWaitTurn(sess.ID, "follow-up turn 4", 4)
	if got := tracker.autoTitleCount.Load(); got != 2 {
		t.Fatalf("autoTitleCount after send 4 = %d, want 2", got)
	}

	// Send 5: triggers auto-title #3 -> "Gamma Final Goal".
	sendAndWaitTurn(sess.ID, "follow-up turn 5", 5)
	requireEventually(t, 5*time.Second, "title updated on send 5", func() bool {
		r, lerr := env.server.loadSessionRow(ctx, sess.ID)
		return lerr == nil && r.Title == "Gamma Final Goal"
	})
	if got := tracker.autoTitleCount.Load(); got != 3 {
		t.Fatalf("autoTitleCount after send 5 = %d, want 3", got)
	}

	// 2. Manual rename while auto-title is in flight must NOT be clobbered.
	tracker.mu.Lock()
	tracker.blockNextAuto = true
	tracker.autoTitleEntered = make(chan struct{})
	tracker.autoTitleRelease = make(chan struct{})
	tracker.mu.Unlock()

	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": "pf",
		"title":              "Original Before Race",
		"initial_message":    "Race manual rename test",
	})
	if st != http.StatusCreated {
		t.Fatalf("create race session status=%d body=%s", st, string(raw))
	}
	var raceSess sessionView
	if err := json.Unmarshal(raw, &raceSess); err != nil {
		t.Fatalf("decode raceSess: %v", err)
	}
	select {
	case <-tracker.autoTitleEntered:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for auto-title to enter stub")
	}
	st, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+raceSess.ID, map[string]any{"title": "My Manual Title"})
	if st != http.StatusOK {
		t.Fatalf("manual rename status=%d body=%s", st, string(raw))
	}
	close(tracker.autoTitleRelease)
	requireEventually(t, 5*time.Second, "raceSess turn 1 idle", func() bool {
		r, lerr := env.server.loadSessionRow(ctx, raceSess.ID)
		return lerr == nil && r.AttentionState == "idle"
	})
	env.server.bgWG.Wait()
	if got := tracker.autoTitleCount.Load(); got != 4 {
		t.Fatalf("autoTitleCount after manual rename race = %d, want 4", got)
	}
	raceRow, err := env.server.loadSessionRow(ctx, raceSess.ID)
	if err != nil {
		t.Fatalf("load raceRow: %v", err)
	}
	if raceRow.Title != "My Manual Title" {
		t.Fatalf("manual rename was clobbered by in-flight auto-title: got %q, want %q", raceRow.Title, "My Manual Title")
	}

	// 3. Side session turn dispatch enforces read-only MCP state, side prompt, and NEVER triggers auto-title.
	beforeSideAutoCount := tracker.autoTitleCount.Load()
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/side-session", map[string]any{})
	if st != http.StatusCreated {
		t.Fatalf("create side session status=%d body=%s", st, string(raw))
	}
	var sideCreated struct {
		Session sessionView `json:"session"`
	}
	if err := json.Unmarshal(raw, &sideCreated); err != nil {
		t.Fatalf("decode sideCreated: %v", err)
	}
	sendAndWaitTurn(sideCreated.Session.ID, "What is happening in the parent session?", 1)
	env.server.bgWG.Wait()
	if got := tracker.autoTitleCount.Load(); got != beforeSideAutoCount {
		t.Fatalf("side session unexpectedly triggered auto-title: got=%d want=%d", got, beforeSideAutoCount)
	}
	tracker.mu.Lock()
	sidePrefixCount := len(tracker.sidePrefixes)
	tracker.mu.Unlock()
	if sidePrefixCount == 0 {
		t.Fatalf("side session did not receive Side Session Mode system prompt")
	}
	vctx, ok := env.mcpSrv.SessionVisibilityContext(sideCreated.Session.ID)
	if !ok || !vctx.IsSideSession || vctx.ParentSessionID != sess.ID || vctx.Profile.EditStrategy.Mode != "read_only" {
		t.Fatalf("unexpected side session MCP visibility context: ok=%v %+v", ok, vctx)
	}

	// 4. Flow worker sessions and interval=0 NEVER trigger auto-title.
	env.server.maybeScheduleAutoTitle(sessionRow{ID: "flow-worker-1", Source: "flow", AttentionState: "running"}, 1)
	st, raw = env.doJSON(http.MethodPatch, "/api/v1/settings", map[string]any{"auto_title_interval": 0})
	if st != http.StatusOK {
		t.Fatalf("PATCH auto_title_interval=0 status=%d body=%s", st, string(raw))
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": "pf",
		"title":              "Disabled AutoTitle",
		"initial_message":    "Should not auto-title when interval=0",
	})
	if st != http.StatusCreated {
		t.Fatalf("create disabled session status=%d body=%s", st, string(raw))
	}
	var disSess sessionView
	if err := json.Unmarshal(raw, &disSess); err != nil {
		t.Fatalf("decode disSess: %v", err)
	}
	requireEventually(t, 5*time.Second, "disSess turn 1 idle", func() bool {
		r, lerr := env.server.loadSessionRow(ctx, disSess.ID)
		return lerr == nil && r.AttentionState == "idle"
	})
	env.server.bgWG.Wait()
	if got := tracker.autoTitleCount.Load(); got != beforeSideAutoCount {
		t.Fatalf("interval=0 or flow worker triggered auto-title: got=%d want=%d", got, beforeSideAutoCount)
	}
}

type blockingSideTurnDriver struct {
	sessionID   string
	cancelCount *atomic.Int64
	entered     chan struct{}
	release     chan struct{}
	once        *sync.Once
}

func (d *blockingSideTurnDriver) PID() int            { return 0 }
func (d *blockingSideTurnDriver) LastUsed() time.Time { return time.Now() }
func (d *blockingSideTurnDriver) Touch()              {}
func (d *blockingSideTurnDriver) Close()              {}
func (d *blockingSideTurnDriver) NewSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "acp-" + d.sessionID, nil
}
func (d *blockingSideTurnDriver) LoadSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *blockingSideTurnDriver) ForkSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "", acp.ErrForkUnsupported
}
func (d *blockingSideTurnDriver) Steer(context.Context, string, string) (bool, error) {
	return false, nil
}
func (d *blockingSideTurnDriver) CancelSession(string) error {
	d.cancelCount.Add(1)
	return nil
}
func (d *blockingSideTurnDriver) Prompt(ctx context.Context, _ string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	d.once.Do(func() { close(d.entered) })
	select {
	case <-d.release:
		return acp.SessionPromptResult{StopReason: "end_turn", Text: "side turn finished intact"}, nil
	case <-ctx.Done():
		return acp.SessionPromptResult{}, ctx.Err()
	}
}

func TestSideSessionNestedDeleteParentGuardAndRunningSync(t *testing.T) {
	ctx := context.Background()

	t.Run("nested_delete_and_parent_archived_or_missing_on_post_message", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"title": "Parent"})
		if st != http.StatusCreated {
			t.Fatalf("create parent status=%d body=%s", st, string(raw))
		}
		var parent sessionView
		if err := json.Unmarshal(raw, &parent); err != nil {
			t.Fatalf("decode parent: %v", err)
		}
		st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+parent.ID+"/side-session", map[string]any{})
		if st != http.StatusCreated {
			t.Fatalf("create side status=%d body=%s", st, string(raw))
		}
		var sideResp struct {
			Session sessionView `json:"session"`
		}
		if err := json.Unmarshal(raw, &sideResp); err != nil {
			t.Fatalf("decode side: %v", err)
		}
		sideID := sideResp.Session.ID

		// Nested DELETE /side-session returns 422 nested_side_session_forbidden.
		st, raw = env.doJSON(http.MethodDelete, "/api/v1/sessions/"+sideID+"/side-session", nil)
		if st != http.StatusUnprocessableEntity {
			t.Fatalf("DELETE nested side-session status=%d want 422 body=%s", st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, "nested_side_session_forbidden")

		// Archiving parent causes POST /messages on side session to return 409 parent_session_archived.
		st, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+parent.ID, map[string]any{"attention_state": "archived"})
		if st != http.StatusOK {
			t.Fatalf("archive parent status=%d body=%s", st, string(raw))
		}
		st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sideID+"/messages", map[string]any{"content": "hello"})
		if st != http.StatusConflict {
			t.Fatalf("POST side message with archived parent status=%d want 409 body=%s", st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, "parent_session_archived")

		// Missing parent_session_id returns 409 parent_session_missing.
		if _, err := env.store.Writer().ExecContext(ctx, `UPDATE sessions SET parent_session_id = NULL WHERE id = ?;`, sideID); err != nil {
			t.Fatalf("clear parent_session_id: %v", err)
		}
		st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sideID+"/messages", map[string]any{"content": "hello"})
		if st != http.StatusConflict {
			t.Fatalf("POST side message with NULL parent status=%d want 409 body=%s", st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, "parent_session_missing")
	})

	t.Run("sync_running_side_session_does_not_stop_active_turn", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		env.server.bundle.Profiles["ro-prof"] = config.ModelBehaviorProfile{
			ProfileID:    "ro-prof",
			EditStrategy: config.EditStrategyConfig{Mode: "read_only", BlockShellFileMutation: true},
			ToolPreset:   config.ToolPresetConfig{Preset: "standard", ToolOutputMaxLines: 200},
		}
		env.server.bundle.Routing.Models = append(env.server.bundle.Routing.Models, config.ModelCatalogEntry{
			Model:           "model-ro",
			DisplayName:     "ReadOnly Model",
			Engine:          "eng-a",
			BehaviorProfile: "ro-prof",
			Efforts:         []string{"low"},
			DefaultEffort:   "low",
		})
		var cancelCount atomic.Int64
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		acpMgr := acp.NewWorkerManager(
			acp.WithStore(env.store),
			acp.WithBlobStore(env.blobStore),
			acp.WithEventBus(env.bus),
			acp.WithClock(env.clock),
			acp.WithDriverFactory(acp.DefaultDriverKind, func(_ context.Context, cfg acp.SessionConfig, _ acp.DriverLimits) (acp.EngineDriver, error) {
				return &blockingSideTurnDriver{
					sessionID:   cfg.SessionID,
					cancelCount: &cancelCount,
					entered:     entered,
					release:     release,
					once:        &once,
				}, nil
			}),
		)
		t.Cleanup(func() { acpMgr.Shutdown(context.Background()) })
		env.acpMgr = acpMgr
		env.server.acp = acpMgr
		env.server.fixtureMode = false

		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"title": "Active Side Parent"})
		if st != http.StatusCreated {
			t.Fatalf("create parent status=%d body=%s", st, string(raw))
		}
		var parent sessionView
		if err := json.Unmarshal(raw, &parent); err != nil {
			t.Fatalf("decode parent: %v", err)
		}
		st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+parent.ID+"/side-session", map[string]any{})
		if st != http.StatusCreated {
			t.Fatalf("create side status=%d body=%s", st, string(raw))
		}
		var sideResp struct {
			Session sessionView `json:"session"`
		}
		if err := json.Unmarshal(raw, &sideResp); err != nil {
			t.Fatalf("decode side: %v", err)
		}
		sideID := sideResp.Session.ID

		staleSide, err := env.server.loadSessionRow(ctx, sideID)
		if err != nil {
			t.Fatalf("load staleSide: %v", err)
		}
		parentRow, err := env.server.loadSessionRow(ctx, parent.ID)
		if err != nil {
			t.Fatalf("load parentRow: %v", err)
		}

		st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sideID+"/messages", map[string]any{"content": "inspect logs"})
		if st != http.StatusAccepted {
			t.Fatalf("start side turn status=%d body=%s", st, string(raw))
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for side turn to enter driver")
		}

		st, raw = env.doJSON(http.MethodPatch, "/api/v1/settings", map[string]any{
			"feature_models": map[string]any{
				"side_session": map[string]any{"engine": "eng-a", "model": "model-ro", "effort": "low"},
			},
		})
		if st != http.StatusOK {
			t.Fatalf("PATCH side_session slot status=%d body=%s", st, string(raw))
		}

		synced, serr := env.server.syncSideSessionFromParentAndSlot(ctx, staleSide, parentRow)
		if serr != nil {
			t.Fatalf("syncSideSessionFromParentAndSlot: %v", serr)
		}
		if synced.AttentionState != "running" || synced.ModelID == "model-ro" {
			t.Fatalf("running side session was unexpectedly mutated: %+v", synced)
		}
		if got := cancelCount.Load(); got != 0 {
			t.Fatalf("syncSideSessionFromParentAndSlot cancelled active turn: cancelCount=%d want 0", got)
		}

		close(release)
		requireEventually(t, 5*time.Second, "side turn completes intact", func() bool {
			r, lerr := env.server.loadSessionRow(ctx, sideID)
			return lerr == nil && r.AttentionState == "idle" && r.TurnCount == 1
		})
	})
}

func TestSideSessionDeleteAtomicityAndAutoTitleCAS(t *testing.T) {
	ctx := context.Background()

	t.Run("delete_session_cleans_autoTitleGen_and_atomic_with_side_session_create", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"title": "Cleanup Parent"})
		if st != http.StatusCreated {
			t.Fatalf("create parent status=%d body=%s", st, string(raw))
		}
		var parent sessionView
		if err := json.Unmarshal(raw, &parent); err != nil {
			t.Fatalf("decode parent: %v", err)
		}
		st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+parent.ID+"/side-session", map[string]any{})
		if st != http.StatusCreated {
			t.Fatalf("create side status=%d body=%s", st, string(raw))
		}
		var sideResp struct {
			Session sessionView `json:"session"`
		}
		if err := json.Unmarshal(raw, &sideResp); err != nil {
			t.Fatalf("decode side: %v", err)
		}
		env.server.bumpAutoTitleGen(parent.ID)
		env.server.bumpAutoTitleGen(sideResp.Session.ID)

		st, raw = env.doJSON(http.MethodDelete, "/api/v1/sessions/"+parent.ID, nil)
		if st != http.StatusOK {
			t.Fatalf("DELETE parent status=%d body=%s", st, string(raw))
		}
		env.server.autoTitleMu.Lock()
		_, hasParentGen := env.server.autoTitleGen[parent.ID]
		_, hasSideGen := env.server.autoTitleGen[sideResp.Session.ID]
		env.server.autoTitleMu.Unlock()
		if hasParentGen || hasSideGen {
			t.Fatalf("autoTitleGen leaked entries after delete: parent=%v side=%v", hasParentGen, hasSideGen)
		}
		if _, err := env.server.loadSessionRow(ctx, sideResp.Session.ID); err == nil {
			t.Fatalf("child side session survived parent delete")
		}

		// Concurrent DELETE parent vs POST /side-session must NEVER leave an orphan side session.
		for range 8 {
			st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"title": "Race Parent"})
			if st != http.StatusCreated {
				t.Fatalf("create race parent status=%d body=%s", st, string(raw))
			}
			var rp sessionView
			if err := json.Unmarshal(raw, &rp); err != nil {
				t.Fatalf("decode race parent: %v", err)
			}
			start := make(chan struct{})
			var postStatus, delStatus atomic.Int64
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				pst, _ := env.doJSON(http.MethodPost, "/api/v1/sessions/"+rp.ID+"/side-session", map[string]any{})
				postStatus.Store(int64(pst))
			}()
			go func() {
				defer wg.Done()
				<-start
				dst, _ := env.doJSON(http.MethodDelete, "/api/v1/sessions/"+rp.ID, nil)
				delStatus.Store(int64(dst))
			}()
			close(start)
			wg.Wait()

			if got := delStatus.Load(); got != http.StatusOK {
				t.Fatalf("concurrent DELETE parent status=%d want 200", got)
			}
			if got := postStatus.Load(); got != http.StatusCreated && got != http.StatusOK && got != http.StatusNotFound {
				t.Fatalf("unexpected concurrent POST /side-session status=%d", got)
			}
			var orphanCount int
			if err := env.store.Reader().QueryRowContext(ctx,
				`SELECT COUNT(*) FROM sessions WHERE source = 'side_session';`,
			).Scan(&orphanCount); err != nil {
				t.Fatalf("count orphan side sessions: %v", err)
			}
			if orphanCount != 0 {
				t.Fatalf("concurrent delete/create left %d orphan side sessions", orphanCount)
			}
		}
	})

	t.Run("autotitle_cas_rejects_mismatched_title_and_supersedes_before_acp", func(t *testing.T) {
		env := newTestEnv(t, envConfig{})
		tracker := &autoTitleTestTracker{
			titleReplies: []string{"Clobber Attempt Title"},
		}
		acpMgr := acp.NewWorkerManager(
			acp.WithStore(env.store),
			acp.WithBlobStore(env.blobStore),
			acp.WithEventBus(env.bus),
			acp.WithClock(env.clock),
			acp.WithDriverFactory(acp.DefaultDriverKind, func(_ context.Context, cfg acp.SessionConfig, _ acp.DriverLimits) (acp.EngineDriver, error) {
				return &autoTitleTestDriver{
					sessionID:    cfg.SessionID,
					staticPrefix: cfg.StaticPrefix,
					tracker:      tracker,
				}, nil
			}),
		)
		t.Cleanup(func() { acpMgr.Shutdown(context.Background()) })
		env.acpMgr = acpMgr
		env.server.acp = acpMgr
		env.server.fixtureMode = false

		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"title": "Initial CAS"})
		if st != http.StatusCreated {
			t.Fatalf("create session status=%d body=%s", st, string(raw))
		}
		var sess sessionView
		if err := json.Unmarshal(raw, &sess); err != nil {
			t.Fatalf("decode session: %v", err)
		}
		if _, err := env.store.InsertEvent(ctx, db.EventRecord{
			SessionID:   sess.ID,
			TurnSeq:     1,
			Layer:       1,
			Kind:        "user_message",
			SummaryText: "check CAS auto title safety",
			CreatedAt:   env.clock.Now().Unix(),
		}); err != nil {
			t.Fatalf("InsertEvent: %v", err)
		}

		// 1. Pre-launch superseding: stale generation skips ACP entirely.
		oldGen := env.server.bumpAutoTitleGen(sess.ID)
		curGen := env.server.bumpAutoTitleGen(sess.ID)
		env.server.runAutoTitle(sess.ID, oldGen)
		if got := tracker.autoTitleCount.Load(); got != 0 {
			t.Fatalf("superseded runAutoTitle launched ACP %d times, want 0", got)
		}

		// 2. External/concurrent DB rename while generation still matches -> CAS rejects commit and emits 0 title events.
		tracker.mu.Lock()
		tracker.blockNextAuto = true
		tracker.autoTitleEntered = make(chan struct{})
		tracker.autoTitleRelease = make(chan struct{})
		tracker.mu.Unlock()

		busSub := env.bus.Subscribe(32)
		defer busSub.Close()

		done := make(chan struct{})
		go func() {
			defer close(done)
			env.server.runAutoTitle(sess.ID, curGen)
		}()
		select {
		case <-tracker.autoTitleEntered:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for runAutoTitle to enter driver")
		}
		if err := env.store.UpdateSessionTitle(ctx, sess.ID, "External Rename", env.clock.Now().Unix()); err != nil {
			t.Fatalf("UpdateSessionTitle: %v", err)
		}
		close(tracker.autoTitleRelease)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for runAutoTitle to finish")
		}
		afterRow, err := env.server.loadSessionRow(ctx, sess.ID)
		if err != nil {
			t.Fatalf("load afterRow: %v", err)
		}
		if afterRow.Title != "External Rename" {
			t.Fatalf("CAS failed: title = %q, want %q", afterRow.Title, "External Rename")
		}
		for _, ev := range collectBusEvents(busSub) {
			if ev.SessionID == sess.ID && ev.Kind == "session_updated" && strings.Contains(ev.Payload, `"title"`) {
				t.Fatalf("rejected auto-title published spurious session_updated title event: %+v", ev)
			}
		}
	})
}
