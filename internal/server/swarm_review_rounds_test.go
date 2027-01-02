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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
)

// requireBusEventsKind drains all queued bus events and asserts the drained count and kinds so
// review-round mutations are verified to publish exactly the expected WS events (never discarded).
func requireBusEventsKind(t *testing.T, sub *notify.Subscription, kind string, want int) []notify.Event {
	t.Helper()
	evs := collectBusEvents(sub)
	if len(evs) != want {
		t.Fatalf("drained %d bus event(s), want %d %q: %+v", len(evs), want, kind, evs)
	}
	for i, ev := range evs {
		if ev.Kind != kind {
			t.Fatalf("bus event[%d] kind = %q, want %q: %+v", i, ev.Kind, kind, ev)
		}
	}
	return evs
}

func decodeSettingsResp(t *testing.T, raw []byte) settingsResponse {
	t.Helper()
	var resp settingsResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode settings response: %v body=%s", err, string(raw))
	}
	return resp
}

func queryIntCols(t *testing.T, env *testEnv, query string, args ...any) (sql.NullInt64, sql.NullInt64) {
	t.Helper()
	var a, b sql.NullInt64
	if err := env.store.Reader().QueryRowContext(context.Background(), query, args...).Scan(&a, &b); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return a, b
}

func TestSwarmReviewRoundsGlobalSettingsPatchDelete(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, envConfig{})
	busSub := env.bus.Subscribe(64)
	defer busSub.Close()

	st, raw := env.doJSON(http.MethodGet, "/api/v1/settings", nil)
	if st != http.StatusOK {
		t.Fatalf("GET settings status=%d body=%s", st, string(raw))
	}
	getResp := decodeSettingsResp(t, raw)
	if getResp.Settings.PlanSwarmReviewRounds != 1 || getResp.Settings.ImplSwarmReviewRounds != 2 {
		t.Fatalf("defaults = (%d,%d), want (1,2)", getResp.Settings.PlanSwarmReviewRounds, getResp.Settings.ImplSwarmReviewRounds)
	}

	patch := func(body map[string]any, wantStatus int) []byte {
		t.Helper()
		st, raw := env.doJSON(http.MethodPatch, "/api/v1/settings", body)
		if st != wantStatus {
			t.Fatalf("PATCH settings %v status=%d want=%d body=%s", body, st, wantStatus, string(raw))
		}
		return raw
	}

	resp := decodeSettingsResp(t, patch(map[string]any{"plan_swarm_review_rounds": 0, "impl_swarm_review_rounds": 3}, http.StatusOK))
	if resp.Settings.PlanSwarmReviewRounds != 0 || resp.Settings.ImplSwarmReviewRounds != 3 {
		t.Fatalf("after patch 0/3 settings=(%d,%d)", resp.Settings.PlanSwarmReviewRounds, resp.Settings.ImplSwarmReviewRounds)
	}
	persisted, found, lerr := env.store.LoadUserSettings(context.Background())
	if lerr != nil || !found || persisted.PlanSwarmReviewRounds != 0 || persisted.ImplSwarmReviewRounds != 3 {
		t.Fatalf("persisted settings found=%v err=%v settings=(%d,%d)", found, lerr, persisted.PlanSwarmReviewRounds, persisted.ImplSwarmReviewRounds)
	}
	requireBusEventsKind(t, busSub, "settings_updated", 1)

	resp = decodeSettingsResp(t, patch(map[string]any{"plan_swarm_review_rounds": -1, "impl_swarm_review_rounds": 0}, http.StatusOK))
	if resp.Settings.PlanSwarmReviewRounds != -1 || resp.Settings.ImplSwarmReviewRounds != 0 {
		t.Fatalf("after patch -1/0 settings=(%d,%d)", resp.Settings.PlanSwarmReviewRounds, resp.Settings.ImplSwarmReviewRounds)
	}
	requireBusEventsKind(t, busSub, "settings_updated", 1)

	for _, tc := range []struct {
		field string
		val   int
	}{
		{"plan_swarm_review_rounds", -2},
		{"plan_swarm_review_rounds", 51},
		{"impl_swarm_review_rounds", -2},
		{"impl_swarm_review_rounds", 51},
	} {
		raw := patch(map[string]any{tc.field: tc.val}, http.StatusUnprocessableEntity)
		assertAPIErrorEnvelope(t, raw, "invalid_settings")
		cur, _ := env.server.CurrentSettings()
		if cur.PlanSwarmReviewRounds != -1 || cur.ImplSwarmReviewRounds != 0 {
			t.Fatalf("invalid patch mutated live settings: (%d,%d)", cur.PlanSwarmReviewRounds, cur.ImplSwarmReviewRounds)
		}
		persisted, _, lerr := env.store.LoadUserSettings(context.Background())
		if lerr != nil || persisted.PlanSwarmReviewRounds != -1 || persisted.ImplSwarmReviewRounds != 0 {
			t.Fatalf("invalid patch mutated DB settings: err=%v (%d,%d)", lerr, persisted.PlanSwarmReviewRounds, persisted.ImplSwarmReviewRounds)
		}
		if evs := collectBusEvents(busSub); len(evs) != 0 {
			t.Fatalf("invalid patch %s=%d published WS events: %+v", tc.field, tc.val, evs)
		}
	}

	st, raw = env.doJSON(http.MethodDelete, "/api/v1/settings", nil)
	if st != http.StatusOK {
		t.Fatalf("DELETE settings status=%d body=%s", st, string(raw))
	}
	resetResp := decodeSettingsResp(t, raw)
	if resetResp.Settings.PlanSwarmReviewRounds != 1 || resetResp.Settings.ImplSwarmReviewRounds != 2 {
		t.Fatalf("after DELETE settings=(%d,%d), want (1,2)", resetResp.Settings.PlanSwarmReviewRounds, resetResp.Settings.ImplSwarmReviewRounds)
	}
	requireBusEventsKind(t, busSub, "settings_updated", 1)
}

func TestSwarmReviewRoundsProjectAPI(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, envConfig{})
	busSub := env.bus.Subscribe(64)
	defer busSub.Close()

	repo := filepath.Join(t.TempDir(), "rp")
	initGitRepo(t, repo)

	st, raw := env.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
		"id": "rp", "display_name": "Review Project", "root_path": repo, "monogram": "RP",
		"plan_swarm_review_rounds": 0, "impl_swarm_review_rounds": 4,
	})
	if st != http.StatusCreated {
		t.Fatalf("POST project status=%d body=%s", st, string(raw))
	}
	requireBusEventsKind(t, busSub, "projects_updated", 1)
	var pv struct {
		Project projectView `json:"project"`
	}
	if err := json.Unmarshal(raw, &pv); err != nil {
		t.Fatalf("decode project: %v", err)
	}
	if pv.Project.PlanSwarmReviewRounds == nil || *pv.Project.PlanSwarmReviewRounds != 0 ||
		pv.Project.ImplSwarmReviewRounds == nil || *pv.Project.ImplSwarmReviewRounds != 4 {
		t.Fatalf("created project rounds = (%v,%v), want (0,4)", pv.Project.PlanSwarmReviewRounds, pv.Project.ImplSwarmReviewRounds)
	}
	planDB, implDB := queryIntCols(t, env, `SELECT plan_swarm_review_rounds, impl_swarm_review_rounds FROM projects WHERE id = 'rp';`)
	if !planDB.Valid || planDB.Int64 != 0 || !implDB.Valid || implDB.Int64 != 4 {
		t.Fatalf("DB project rounds = (%+v,%+v), want (0,4)", planDB, implDB)
	}

	patchProject := func(body map[string]any, want int) []byte {
		t.Helper()
		st, raw := env.doJSON(http.MethodPatch, "/api/v1/projects/rp", body)
		if st != want {
			t.Fatalf("PATCH project %v status=%d want=%d body=%s", body, st, want, string(raw))
		}
		return raw
	}
	var patched struct {
		Project projectView `json:"project"`
	}
	if err := json.Unmarshal(patchProject(map[string]any{"plan_swarm_review_rounds": -1, "impl_swarm_review_rounds": nil}, http.StatusOK), &patched); err != nil {
		t.Fatalf("decode patch: %v", err)
	}
	if patched.Project.PlanSwarmReviewRounds == nil || *patched.Project.PlanSwarmReviewRounds != -1 || patched.Project.ImplSwarmReviewRounds != nil {
		t.Fatalf("patched project rounds = (%v,%v), want (-1,nil)", patched.Project.PlanSwarmReviewRounds, patched.Project.ImplSwarmReviewRounds)
	}
	planDB, implDB = queryIntCols(t, env, `SELECT plan_swarm_review_rounds, impl_swarm_review_rounds FROM projects WHERE id = 'rp';`)
	if !planDB.Valid || planDB.Int64 != -1 || implDB.Valid {
		t.Fatalf("DB project rounds after null = (%+v,%+v), want (-1,NULL)", planDB, implDB)
	}
	requireBusEventsKind(t, busSub, "projects_updated", 1)

	// Omitted fields preserve the existing overrides.
	if err := json.Unmarshal(patchProject(map[string]any{"display_name": "Review Project 2"}, http.StatusOK), &patched); err != nil {
		t.Fatalf("decode omitted patch: %v", err)
	}
	if patched.Project.PlanSwarmReviewRounds == nil || *patched.Project.PlanSwarmReviewRounds != -1 || patched.Project.ImplSwarmReviewRounds != nil {
		t.Fatalf("omitted patch changed project rounds: (%v,%v)", patched.Project.PlanSwarmReviewRounds, patched.Project.ImplSwarmReviewRounds)
	}
	requireBusEventsKind(t, busSub, "projects_updated", 1)

	// Invalid project POST/PATCH -> 422 invalid_review_rounds with zero DB/WS mutations.
	var beforeCount int
	if err := env.store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM projects;`).Scan(&beforeCount); err != nil {
		t.Fatalf("count projects: %v", err)
	}
	for _, body := range []map[string]any{
		{"id": "bad1", "root_path": repo, "plan_swarm_review_rounds": 51},
		{"id": "bad2", "root_path": repo, "impl_swarm_review_rounds": -2},
	} {
		st, raw := env.doJSON(http.MethodPost, "/api/v1/projects", body)
		if st != http.StatusUnprocessableEntity {
			t.Fatalf("invalid POST project status=%d body=%s", st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, "invalid_review_rounds")
	}
	if evs := collectBusEvents(busSub); len(evs) != 0 {
		t.Fatalf("invalid project POST published WS events: %+v", evs)
	}
	for _, body := range []map[string]any{
		{"plan_swarm_review_rounds": 51},
		{"impl_swarm_review_rounds": -2},
	} {
		raw := patchProject(body, http.StatusUnprocessableEntity)
		assertAPIErrorEnvelope(t, raw, "invalid_review_rounds")
	}
	if evs := collectBusEvents(busSub); len(evs) != 0 {
		t.Fatalf("invalid project PATCH published WS events: %+v", evs)
	}
	var afterCount int
	if err := env.store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM projects;`).Scan(&afterCount); err != nil {
		t.Fatalf("count projects after: %v", err)
	}
	if afterCount != beforeCount {
		t.Fatalf("invalid project POST inserted rows: before=%d after=%d", beforeCount, afterCount)
	}
	planDB, implDB = queryIntCols(t, env, `SELECT plan_swarm_review_rounds, impl_swarm_review_rounds FROM projects WHERE id = 'rp';`)
	if !planDB.Valid || planDB.Int64 != -1 || implDB.Valid {
		t.Fatalf("invalid project PATCH mutated DB: (%+v,%+v)", planDB, implDB)
	}
}

func TestSwarmReviewRoundsSessionAPI(t *testing.T) {
	t.Parallel()
	subReady := make(chan struct{}, 1)
	env := newTestEnv(t, envConfig{onStreamSubscribed: func() {
		select {
		case subReady <- struct{}{}:
		default:
		}
	}})
	wsConn := dialStreamWS(t, env.ts.URL, subReady)
	busSub := env.bus.Subscribe(64)
	defer busSub.Close()

	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": "pf", "title": "Session rounds",
		"plan_swarm_review_rounds": 0, "impl_swarm_review_rounds": 5,
	})
	if st != http.StatusCreated {
		t.Fatalf("POST session status=%d body=%s", st, string(raw))
	}
	var sv sessionView
	if err := json.Unmarshal(raw, &sv); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	if sv.PlanSwarmReviewRounds == nil || *sv.PlanSwarmReviewRounds != 0 ||
		sv.ImplSwarmReviewRounds == nil || *sv.ImplSwarmReviewRounds != 5 ||
		sv.EffectivePlanSwarmReviewRounds != 0 || sv.EffectiveImplSwarmReviewRounds != 5 {
		t.Fatalf("created session rounds = override(%v,%v) effective(%d,%d), want (0,5)/(0,5)",
			sv.PlanSwarmReviewRounds, sv.ImplSwarmReviewRounds, sv.EffectivePlanSwarmReviewRounds, sv.EffectiveImplSwarmReviewRounds)
	}
	planDB, implDB := queryIntCols(t, env, `SELECT plan_swarm_review_rounds, impl_swarm_review_rounds FROM sessions WHERE id = ?;`, sv.ID)
	if !planDB.Valid || planDB.Int64 != 0 || !implDB.Valid || implDB.Int64 != 5 {
		t.Fatalf("DB session rounds = (%+v,%+v), want (0,5)", planDB, implDB)
	}
	if evs := requireBusEventsKind(t, busSub, "state_delta", 1); evs[0].SessionID != sv.ID || evs[0].Summary != "Session created" {
		t.Fatalf("POST session bus event = %+v, want state_delta Session created for %s", evs[0], sv.ID)
	}

	st, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sv.ID, map[string]any{"plan_swarm_review_rounds": -1})
	if st != http.StatusOK {
		t.Fatalf("PATCH session plan=-1 status=%d body=%s", st, string(raw))
	}
	if err := json.Unmarshal(raw, &sv); err != nil {
		t.Fatalf("decode patched session: %v", err)
	}
	if sv.PlanSwarmReviewRounds == nil || *sv.PlanSwarmReviewRounds != -1 || sv.EffectivePlanSwarmReviewRounds != -1 || sv.EffectiveImplSwarmReviewRounds != 5 {
		t.Fatalf("patched session rounds=%+v", sv)
	}
	frame := readWSFrameMatching(t, wsConn, 5*time.Second, func(f streamEventFrame) bool {
		return f.SessionID == sv.ID && f.Kind == "session_updated"
	})
	if reason := decodeSessionUpdatedReason(t, frame.Payload); reason != "swarm_review_rounds" {
		t.Fatalf("WS session_updated reason = %q, want swarm_review_rounds", reason)
	}
	planEvs := requireBusEventsKind(t, busSub, "session_updated", 1)
	if reason := decodeSessionUpdatedReason(t, planEvs[0].Payload); reason != "swarm_review_rounds" {
		t.Fatalf("PATCH session plan bus reason = %q, want swarm_review_rounds", reason)
	}

	// null clears override back to inherit (defaults 1/2 for project pf without overrides).
	st, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sv.ID, map[string]any{"plan_swarm_review_rounds": nil, "impl_swarm_review_rounds": nil})
	if st != http.StatusOK {
		t.Fatalf("PATCH session null status=%d body=%s", st, string(raw))
	}
	if err := json.Unmarshal(raw, &sv); err != nil {
		t.Fatalf("decode null patched session: %v", err)
	}
	if sv.PlanSwarmReviewRounds != nil || sv.ImplSwarmReviewRounds != nil || sv.EffectivePlanSwarmReviewRounds != 1 || sv.EffectiveImplSwarmReviewRounds != 2 {
		t.Fatalf("null cleared session = override(%v,%v) effective(%d,%d), want nil/nil & (1,2)",
			sv.PlanSwarmReviewRounds, sv.ImplSwarmReviewRounds, sv.EffectivePlanSwarmReviewRounds, sv.EffectiveImplSwarmReviewRounds)
	}
	planDB, implDB = queryIntCols(t, env, `SELECT plan_swarm_review_rounds, impl_swarm_review_rounds FROM sessions WHERE id = ?;`, sv.ID)
	if planDB.Valid || implDB.Valid {
		t.Fatalf("DB session rounds after null = (%+v,%+v), want NULL/NULL", planDB, implDB)
	}
	nullEvs := requireBusEventsKind(t, busSub, "session_updated", 1)
	if reason := decodeSessionUpdatedReason(t, nullEvs[0].Payload); reason != "swarm_review_rounds" {
		t.Fatalf("PATCH session null bus reason = %q, want swarm_review_rounds", reason)
	}

	// Invalid session POST/PATCH -> 422 invalid_review_rounds with zero DB mutations.
	var beforeSessions int
	if err := env.store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM sessions;`).Scan(&beforeSessions); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	for _, body := range []map[string]any{
		{"title": "bad plan", "plan_swarm_review_rounds": -2},
		{"title": "bad impl", "impl_swarm_review_rounds": 51},
	} {
		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", body)
		if st != http.StatusUnprocessableEntity {
			t.Fatalf("invalid POST session status=%d body=%s", st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, "invalid_review_rounds")
	}
	for _, body := range []map[string]any{
		{"plan_swarm_review_rounds": -2},
		{"impl_swarm_review_rounds": 51},
	} {
		st, raw := env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sv.ID, body)
		if st != http.StatusUnprocessableEntity {
			t.Fatalf("invalid PATCH session status=%d body=%s", st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, "invalid_review_rounds")
	}
	if evs := collectBusEvents(busSub); len(evs) != 0 {
		t.Fatalf("invalid session requests published WS events: %+v", evs)
	}
	var afterSessions int
	if err := env.store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM sessions;`).Scan(&afterSessions); err != nil {
		t.Fatalf("count sessions after: %v", err)
	}
	if afterSessions != beforeSessions {
		t.Fatalf("invalid session POST inserted rows: before=%d after=%d", beforeSessions, afterSessions)
	}

	// Side session rejects review round modification with 422 side_session_read_only.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sv.ID+"/side-session", map[string]any{})
	if st != http.StatusCreated && st != http.StatusOK {
		t.Fatalf("POST side-session status=%d body=%s", st, string(raw))
	}
	var sideResp struct {
		Session sessionView `json:"session"`
	}
	if err := json.Unmarshal(raw, &sideResp); err != nil {
		t.Fatalf("decode side session: %v", err)
	}
	for _, body := range []map[string]any{{"plan_swarm_review_rounds": 2}, {"impl_swarm_review_rounds": nil}} {
		st, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sideResp.Session.ID, body)
		if st != http.StatusUnprocessableEntity {
			t.Fatalf("PATCH side session %v status=%d body=%s", body, st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, "side_session_read_only")
	}
	if evs := collectBusEvents(busSub); len(evs) != 0 {
		t.Fatalf("side session PATCH published WS events: %+v", evs)
	}
}

func TestSwarmReviewRoundsThreeScopePrecedenceWiring(t *testing.T) {
	t.Parallel()
	captureFile := filepath.Join(t.TempDir(), "fake-acp-swarm-policy.jsonl")
	stub := newStubSwarmRuntime(1750000000)
	swarmRev := &countingSwarmReviewer{}
	rev := &scriptedSessionReviewer{}
	rev.setFunc(func(gate.ReviewerRequest) (gate.ReviewerResponse, error) {
		return gate.ReviewerResponse{Verdict: "pass"}, nil
	})
	env := newTestEnv(t, envConfig{
		withFakeACP:   true,
		reviewer:      rev,
		swarmRuntime:  stub,
		swarmReviewer: swarmRev,
		engAEnv:       map[string]string{"ACE_FAKE_CAPTURE_FILE": captureFile},
	})
	if st, raw := env.doJSON(http.MethodPatch, "/api/v1/settings", map[string]any{"auto_title_interval": 0}); st != http.StatusOK {
		t.Fatalf("disable auto_title status=%d body=%s", st, string(raw))
	}

	patchProject := func(id string, body map[string]any) {
		t.Helper()
		st, raw := env.doJSON(http.MethodPatch, "/api/v1/projects/"+id, body)
		if st != http.StatusOK {
			t.Fatalf("PATCH project %s status=%d body=%s", id, st, string(raw))
		}
	}
	createSession := func(body map[string]any) sessionView {
		t.Helper()
		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", body)
		if st != http.StatusCreated {
			t.Fatalf("POST session %v status=%d body=%s", body, st, string(raw))
		}
		var sv sessionView
		if err := json.Unmarshal(raw, &sv); err != nil {
			t.Fatalf("decode session: %v body=%s", err, string(raw))
		}
		return sv
	}

	// Global plan=1 impl=2; project pf plan=3 impl=4.
	patchProject("pf", map[string]any{"plan_swarm_review_rounds": 3, "impl_swarm_review_rounds": 4})

	// Session override wins over project: plan=5, impl=-1.
	sOverride := createSession(map[string]any{
		"primary_project_id": "pf", "title": "override",
		"plan_swarm_review_rounds": 5, "impl_swarm_review_rounds": -1,
	})
	if sOverride.EffectivePlanSwarmReviewRounds != 5 || sOverride.EffectiveImplSwarmReviewRounds != -1 {
		t.Fatalf("session override effective=(%d,%d), want (5,-1)", sOverride.EffectivePlanSwarmReviewRounds, sOverride.EffectiveImplSwarmReviewRounds)
	}
	if pol := env.server.ResolveSessionSwarmReviewPolicy(sOverride.ID); pol.PlanRounds != 5 || pol.ImplRounds != -1 {
		t.Fatalf("ResolveSessionSwarmReviewPolicy override=(%d,%d), want (5,-1)", pol.PlanRounds, pol.ImplRounds)
	}

	// Project override wins over global.
	sInherit := createSession(map[string]any{"primary_project_id": "pf", "title": "inherit"})
	if sInherit.PlanSwarmReviewRounds != nil || sInherit.ImplSwarmReviewRounds != nil ||
		sInherit.EffectivePlanSwarmReviewRounds != 3 || sInherit.EffectiveImplSwarmReviewRounds != 4 {
		t.Fatalf("inherited session effective=(%d,%d), want (3,4)", sInherit.EffectivePlanSwarmReviewRounds, sInherit.EffectiveImplSwarmReviewRounds)
	}
	if pol := env.server.ResolveSessionSwarmReviewPolicy(sInherit.ID); pol.PlanRounds != 3 || pol.ImplRounds != 4 {
		t.Fatalf("ResolveSessionSwarmReviewPolicy project=(%d,%d), want (3,4)", pol.PlanRounds, pol.ImplRounds)
	}
	// Bootstrap and list payloads carry effective fields.
	st, raw := env.doJSON(http.MethodGet, "/api/v1/sessions?include_archive=false", nil)
	if st != http.StatusOK {
		t.Fatalf("GET sessions status=%d body=%s", st, string(raw))
	}
	var listResp struct {
		Sessions []sessionView `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &listResp); err != nil {
		t.Fatalf("decode sessions list: %v", err)
	}
	foundList := false
	for _, v := range listResp.Sessions {
		if v.ID == sInherit.ID {
			foundList = true
			if v.EffectivePlanSwarmReviewRounds != 3 || v.EffectiveImplSwarmReviewRounds != 4 {
				t.Fatalf("list session effective=(%d,%d), want (3,4)", v.EffectivePlanSwarmReviewRounds, v.EffectiveImplSwarmReviewRounds)
			}
		}
	}
	if !foundList {
		t.Fatalf("session %s missing from GET /api/v1/sessions", sInherit.ID)
	}

	// Global review_swarm_enabled=false zeroes the inherited implementation baseline, but
	// explicit project/session overrides still win.
	if st, raw := env.doJSON(http.MethodPatch, "/api/v1/settings", map[string]any{"review_swarm_enabled": false}); st != http.StatusOK {
		t.Fatalf("disable review_swarm_enabled status=%d body=%s", st, string(raw))
	}
	sProjectless := createSession(map[string]any{"primary_project_id": nil, "title": "projectless"})
	if sProjectless.EffectivePlanSwarmReviewRounds != 1 || sProjectless.EffectiveImplSwarmReviewRounds != 0 {
		t.Fatalf("projectless with review_swarm_enabled=false effective=(%d,%d), want (1,0)",
			sProjectless.EffectivePlanSwarmReviewRounds, sProjectless.EffectiveImplSwarmReviewRounds)
	}
	if pol := env.server.ResolveSessionSwarmReviewPolicy(sProjectless.ID); pol.PlanRounds != 1 || pol.ImplRounds != 0 {
		t.Fatalf("ResolveSessionSwarmReviewPolicy disabled baseline=(%d,%d), want (1,0)", pol.PlanRounds, pol.ImplRounds)
	}
	if pol := env.server.ResolveSessionSwarmReviewPolicy(sInherit.ID); pol.PlanRounds != 3 || pol.ImplRounds != 4 {
		t.Fatalf("project override under disabled baseline=(%d,%d), want (3,4)", pol.PlanRounds, pol.ImplRounds)
	}
	sOverrideDisabled := createSession(map[string]any{
		"primary_project_id": "pf", "title": "override disabled",
		"impl_swarm_review_rounds": 7,
	})
	if sOverrideDisabled.EffectiveImplSwarmReviewRounds != 7 {
		t.Fatalf("session override under disabled baseline effective impl=%d, want 7", sOverrideDisabled.EffectiveImplSwarmReviewRounds)
	}

	// GateRunner.Run receives ImplSwarmReviewRounds via ResolveSessionSwarmReviewPolicy:
	// session impl=0 skips review swarms; impl=1 launches exactly one review swarm.
	sGateZero := createSession(map[string]any{
		"primary_project_id": "pf", "title": "gate zero", "impl_swarm_review_rounds": 0,
	})
	sGateOne := createSession(map[string]any{
		"primary_project_id": "pf", "title": "gate one", "impl_swarm_review_rounds": 1,
	})
	runReview := func(sid string) {
		t.Helper()
		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sid+"/review", map[string]any{
			"changed_files": []string{"README.md"},
			"changed_lines": 3,
		})
		if st != http.StatusOK {
			t.Fatalf("POST review %s status=%d body=%s", sid, st, string(raw))
		}
	}
	runReview(sGateZero.ID)
	if got := swarmRev.calls.Load(); got != 0 {
		t.Fatalf("gate review swarm launches with impl=0 = %d, want 0", got)
	}
	env.clock.Advance(2 * time.Second)
	runReview(sGateOne.ID)
	if got := swarmRev.calls.Load(); got != 1 {
		t.Fatalf("gate review swarm launches with impl=1 = %d, want 1", got)
	}

	// ACP RunTurn receives the resolved policy and renders <swarm-review-policy>.
	sACP := createSession(map[string]any{
		"primary_project_id": "pf", "title": "acp policy",
		"plan_swarm_review_rounds": 9, "impl_swarm_review_rounds": 8,
	})
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sACP.ID+"/messages", map[string]any{
		"content": "hello", "delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("POST message status=%d body=%s", st, string(raw))
	}
	wantPolicyFragment := "swarm-review-policy"
	wantRoundsFragment := "plan_rounds=9 | impl_rounds=8"
	requireEventually(t, 15*time.Second, "ACP prompt carries resolved swarm review policy", func() bool {
		data, err := os.ReadFile(captureFile)
		if err != nil {
			return false
		}
		s := string(data)
		return strings.Contains(s, wantPolicyFragment) && strings.Contains(s, wantRoundsFragment)
	})
}

func TestSwarmReviewRoundsBootstrapProjectOverridesAndSessionEffective(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, envConfig{})

	if st, raw := env.doJSON(http.MethodPatch, "/api/v1/projects/pf", map[string]any{
		"plan_swarm_review_rounds": 3, "impl_swarm_review_rounds": 4,
	}); st != http.StatusOK {
		t.Fatalf("PATCH project pf status=%d body=%s", st, string(raw))
	}

	var sessions []sessionView
	for _, body := range []map[string]any{
		{"primary_project_id": "pf", "title": "bootstrap inherit"},
		{"primary_project_id": "pf", "title": "bootstrap override", "plan_swarm_review_rounds": 5, "impl_swarm_review_rounds": 0},
	} {
		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", body)
		if st != http.StatusCreated {
			t.Fatalf("POST session %v status=%d body=%s", body, st, string(raw))
		}
		var sv sessionView
		if err := json.Unmarshal(raw, &sv); err != nil {
			t.Fatalf("decode session: %v body=%s", err, string(raw))
		}
		sessions = append(sessions, sv)
	}
	if sessions[0].EffectivePlanSwarmReviewRounds != 3 || sessions[0].EffectiveImplSwarmReviewRounds != 4 {
		t.Fatalf("inherited session effective=(%d,%d), want (3,4)", sessions[0].EffectivePlanSwarmReviewRounds, sessions[0].EffectiveImplSwarmReviewRounds)
	}

	st, raw := env.doJSON(http.MethodGet, "/api/v1/bootstrap", nil)
	if st != http.StatusOK {
		t.Fatalf("GET bootstrap status=%d body=%s", st, string(raw))
	}
	var boot struct {
		Projects []projectView `json:"projects"`
		Sessions struct {
			NeedsAttention []sessionView `json:"needs_attention"`
			ActiveNow      []sessionView `json:"active_now"`
			Recent         []sessionView `json:"recent"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &boot); err != nil {
		t.Fatalf("decode bootstrap: %v", err)
	}
	foundProject := false
	for _, pv := range boot.Projects {
		if pv.ID != "pf" {
			continue
		}
		foundProject = true
		if pv.PlanSwarmReviewRounds == nil || *pv.PlanSwarmReviewRounds != 3 ||
			pv.ImplSwarmReviewRounds == nil || *pv.ImplSwarmReviewRounds != 4 {
			t.Fatalf("bootstrap project pf overrides=(%v,%v), want (3,4)", pv.PlanSwarmReviewRounds, pv.ImplSwarmReviewRounds)
		}
	}
	if !foundProject {
		t.Fatalf("bootstrap projects missing pf: %+v", boot.Projects)
	}
	byID := make(map[string]sessionView)
	for _, bucket := range [][]sessionView{boot.Sessions.NeedsAttention, boot.Sessions.ActiveNow, boot.Sessions.Recent} {
		for _, sv := range bucket {
			byID[sv.ID] = sv
		}
	}
	inherit, ok := byID[sessions[0].ID]
	if !ok {
		t.Fatalf("bootstrap sessions missing %s", sessions[0].ID)
	}
	if inherit.PlanSwarmReviewRounds != nil || inherit.ImplSwarmReviewRounds != nil ||
		inherit.EffectivePlanSwarmReviewRounds != 3 || inherit.EffectiveImplSwarmReviewRounds != 4 {
		t.Fatalf("bootstrap inherited session override=(%v,%v) effective=(%d,%d), want nil/nil (3,4)",
			inherit.PlanSwarmReviewRounds, inherit.ImplSwarmReviewRounds,
			inherit.EffectivePlanSwarmReviewRounds, inherit.EffectiveImplSwarmReviewRounds)
	}
	override, ok := byID[sessions[1].ID]
	if !ok {
		t.Fatalf("bootstrap sessions missing %s", sessions[1].ID)
	}
	if override.PlanSwarmReviewRounds == nil || *override.PlanSwarmReviewRounds != 5 ||
		override.ImplSwarmReviewRounds == nil || *override.ImplSwarmReviewRounds != 0 ||
		override.EffectivePlanSwarmReviewRounds != 5 || override.EffectiveImplSwarmReviewRounds != 0 {
		t.Fatalf("bootstrap override session override=(%v,%v) effective=(%d,%d), want (5,0)/(5,0)",
			override.PlanSwarmReviewRounds, override.ImplSwarmReviewRounds,
			override.EffectivePlanSwarmReviewRounds, override.EffectiveImplSwarmReviewRounds)
	}
}

func TestSwarmReviewRoundsSessionCreateIdempotency(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, envConfig{})
	postSession := func(body map[string]any, idemKey string) (int, []byte) {
		t.Helper()
		rawReq, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal create session body: %v", err)
		}
		return env.doRawJSON(http.MethodPost, "/api/v1/sessions", string(rawReq), map[string]string{"Idempotency-Key": idemKey})
	}

	body := map[string]any{
		"primary_project_id":       "pf",
		"title":                    "idem rounds",
		"plan_swarm_review_rounds": 4,
		"impl_swarm_review_rounds": 6,
	}
	st, raw := postSession(body, "review-rounds-idem")
	if st != http.StatusCreated {
		t.Fatalf("POST session with Idempotency-Key status=%d body=%s", st, string(raw))
	}
	var created sessionView
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("decode created session: %v body=%s", err, string(raw))
	}
	if created.PlanSwarmReviewRounds == nil || *created.PlanSwarmReviewRounds != 4 ||
		created.ImplSwarmReviewRounds == nil || *created.ImplSwarmReviewRounds != 6 {
		t.Fatalf("created overrides=(%v,%v), want (4,6)", created.PlanSwarmReviewRounds, created.ImplSwarmReviewRounds)
	}

	st, raw = postSession(body, "review-rounds-idem")
	if st != http.StatusOK {
		t.Fatalf("replayed POST status=%d body=%s, want 200", st, string(raw))
	}
	var replayed sessionView
	if err := json.Unmarshal(raw, &replayed); err != nil {
		t.Fatalf("decode replayed session: %v body=%s", err, string(raw))
	}
	if replayed.ID != created.ID ||
		replayed.PlanSwarmReviewRounds == nil || *replayed.PlanSwarmReviewRounds != 4 ||
		replayed.ImplSwarmReviewRounds == nil || *replayed.ImplSwarmReviewRounds != 6 ||
		replayed.EffectivePlanSwarmReviewRounds != 4 || replayed.EffectiveImplSwarmReviewRounds != 6 {
		t.Fatalf("replayed session id=%s override=(%v,%v) effective=(%d,%d), want id=%s override=(4,6) effective=(4,6)",
			replayed.ID, replayed.PlanSwarmReviewRounds, replayed.ImplSwarmReviewRounds,
			replayed.EffectivePlanSwarmReviewRounds, replayed.EffectiveImplSwarmReviewRounds, created.ID)
	}

	// Conflicting review-round overrides under the same Idempotency-Key are rejected with 409.
	for _, conflictBody := range []map[string]any{
		{"primary_project_id": "pf", "title": "idem rounds", "plan_swarm_review_rounds": 7, "impl_swarm_review_rounds": 6},
		{"primary_project_id": "pf", "title": "idem rounds", "plan_swarm_review_rounds": 4, "impl_swarm_review_rounds": 8},
	} {
		st, raw = postSession(conflictBody, "review-rounds-idem")
		if st != http.StatusConflict {
			t.Fatalf("conflicting POST %v status=%d body=%s, want 409", conflictBody, st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, "idempotency_conflict")
	}
}

// TestSwarmReviewRoundsSessionCreateIdempotencyTxConflict exercises the writer-transaction
// idempotency re-check: a key claimed by a concurrent request between the pre-transaction
// lookup and the create transaction must still be detected as a conflicting body.
func TestSwarmReviewRoundsSessionCreateIdempotencyTxConflict(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, envConfig{})
	body := map[string]any{
		"primary_project_id":       "pf",
		"title":                    "tx idem conflict",
		"plan_swarm_review_rounds": 4,
		"impl_swarm_review_rounds": 6,
	}
	rawReq, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal create session body: %v", err)
	}
	const key = "review-rounds-tx-idem"
	st, raw := env.doRawJSON(http.MethodPost, "/api/v1/sessions", string(rawReq), map[string]string{"Idempotency-Key": key})
	if st != http.StatusCreated {
		t.Fatalf("POST session status=%d body=%s", st, string(raw))
	}
	keys := []string{"idem:" + key}
	ctx := context.Background()

	storedHash, found, herr := env.store.LookupSessionCreateIdempotencyRequestHash(ctx, keys)
	if herr != nil || !found || storedHash == "" {
		t.Fatalf("stored request hash = (%q, %v, %v), want a recorded hash", storedHash, found, herr)
	}
	if _, found, lerr := env.store.LookupSessionCreateIdempotencyRequestHashTx(ctx, nil, keys); lerr == nil {
		t.Fatalf("LookupSessionCreateIdempotencyRequestHashTx(nil tx) = (%v), want error", found)
	}

	tx, err := env.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() {
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			t.Fatalf("rollback: %v", rerr)
		}
	}()

	// A conflicting body observed inside the tx (the pre-tx lookup already ran before the row
	// existed) must be reported as a conflict so the handler answers 409 idempotency_conflict.
	conflict, cerr := env.server.sessionCreateIdempotencyConflictTx(ctx, tx, keys, storedHash+"-different")
	if cerr != nil || !conflict {
		t.Fatalf("conflicting request hash in tx = (%v, %v), want (true, nil)", conflict, cerr)
	}
	if conflict, cerr := env.server.sessionCreateIdempotencyConflictTx(ctx, tx, keys, storedHash); cerr != nil || conflict {
		t.Fatalf("identical request hash in tx = (%v, %v), want (false, nil)", conflict, cerr)
	}
	if conflict, cerr := env.server.sessionCreateIdempotencyConflictTx(ctx, tx, keys, ""); cerr != nil || conflict {
		t.Fatalf("empty request hash in tx = (%v, %v), want (false, nil)", conflict, cerr)
	}
	if conflict, cerr := env.server.sessionCreateIdempotencyConflictTx(ctx, tx, []string{"absent-key"}, "any"); cerr != nil || conflict {
		t.Fatalf("unknown idempotency key in tx = (%v, %v), want (false, nil)", conflict, cerr)
	}
}

func TestSwarmReviewRoundsPatchSessionAdvancesUpdatedAt(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, envConfig{})
	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": "pf", "title": "updated_at rounds",
	})
	if st != http.StatusCreated {
		t.Fatalf("POST session status=%d body=%s", st, string(raw))
	}
	var sv sessionView
	if err := json.Unmarshal(raw, &sv); err != nil {
		t.Fatalf("decode session: %v body=%s", err, string(raw))
	}
	baseUpdatedAt := sv.UpdatedAt

	patchRounds := func(body map[string]any) sessionView {
		t.Helper()
		st, raw := env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sv.ID, body)
		if st != http.StatusOK {
			t.Fatalf("PATCH session %v status=%d body=%s", body, st, string(raw))
		}
		var out sessionView
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode patched session: %v body=%s", err, string(raw))
		}
		return out
	}

	env.clock.Advance(2 * time.Second)
	planTS := env.clock.Now().Unix()
	planPatched := patchRounds(map[string]any{"plan_swarm_review_rounds": 6})
	if planPatched.UpdatedAt != planTS || planPatched.UpdatedAt <= baseUpdatedAt {
		t.Fatalf("PATCH plan updated_at=%d, want %d (> base %d)", planPatched.UpdatedAt, planTS, baseUpdatedAt)
	}
	if planPatched.PlanSwarmReviewRounds == nil || *planPatched.PlanSwarmReviewRounds != 6 {
		t.Fatalf("PATCH plan override=%v, want 6", planPatched.PlanSwarmReviewRounds)
	}

	env.clock.Advance(2 * time.Second)
	implTS := env.clock.Now().Unix()
	implPatched := patchRounds(map[string]any{"impl_swarm_review_rounds": 8})
	if implPatched.UpdatedAt != implTS || implPatched.UpdatedAt <= planTS {
		t.Fatalf("PATCH impl updated_at=%d, want %d (> plan %d)", implPatched.UpdatedAt, implTS, planTS)
	}
	if implPatched.ImplSwarmReviewRounds == nil || *implPatched.ImplSwarmReviewRounds != 8 {
		t.Fatalf("PATCH impl override=%v, want 8", implPatched.ImplSwarmReviewRounds)
	}

	// A no-op PATCH (same stored values) must neither bump updated_at nor publish a WS event.
	noopSub := env.bus.Subscribe(64)
	defer noopSub.Close()
	collectBusEvents(noopSub)

	env.clock.Advance(2 * time.Second)
	noopPatched := patchRounds(map[string]any{
		"plan_swarm_review_rounds": 6,
		"impl_swarm_review_rounds": 8,
	})
	if noopPatched.UpdatedAt != implTS {
		t.Fatalf("no-op PATCH bumped updated_at to %d, want %d", noopPatched.UpdatedAt, implTS)
	}
	if noopPatched.PlanSwarmReviewRounds == nil || *noopPatched.PlanSwarmReviewRounds != 6 ||
		noopPatched.ImplSwarmReviewRounds == nil || *noopPatched.ImplSwarmReviewRounds != 8 {
		t.Fatalf("no-op PATCH changed overrides to (%v,%v), want (6,8)", noopPatched.PlanSwarmReviewRounds, noopPatched.ImplSwarmReviewRounds)
	}
	if evs := collectBusEvents(noopSub); len(evs) != 0 {
		t.Fatalf("no-op PATCH emitted %d WS event(s): %+v", len(evs), evs)
	}
}

type countingFlowControllerStub struct {
	createCalls atomic.Int64
}

func (c *countingFlowControllerStub) CreateAndStart(_ context.Context, req mcp.FlowCreateRequest) (mcp.FlowRunInfo, error) {
	n := c.createCalls.Add(1)
	orig := req.OriginSessionID
	return mcp.FlowRunInfo{
		ID:              fmt.Sprintf("flow-stub-%d", n),
		OriginSessionID: &orig,
		Title:           req.Title,
		Status:          "running",
	}, nil
}

func (c *countingFlowControllerStub) AddNodes(_ context.Context, req mcp.FlowAddNodesRequest) (mcp.FlowRunInfo, error) {
	return mcp.FlowRunInfo{ID: req.RunID, Status: "running"}, nil
}
func (c *countingFlowControllerStub) GetRun(_ context.Context, runID string) (mcp.FlowRunInfo, error) {
	return mcp.FlowRunInfo{ID: runID, Status: "running"}, nil
}
func (c *countingFlowControllerStub) WaitRun(_ context.Context, runID string, _ time.Duration, _ bool) (mcp.FlowRunInfo, error) {
	return mcp.FlowRunInfo{ID: runID, Status: "done"}, nil
}
func (c *countingFlowControllerStub) ListRuns(_ context.Context, _ bool, _ string) ([]mcp.FlowRunSummary, error) {
	return nil, nil
}
func (c *countingFlowControllerStub) CancelRun(_ context.Context, _ string) error {
	return nil
}
func (c *countingFlowControllerStub) NodeAction(_ context.Context, req mcp.FlowNodeActionRequest) (mcp.FlowNodeActionResult, error) {
	return mcp.FlowNodeActionResult{RunID: req.RunID, NodeID: req.NodeID, Action: req.Action}, nil
}
func (c *countingFlowControllerStub) ActiveRunForSession(_ context.Context, _ string) (string, error) {
	return "", nil
}

func callServerMCPTool(t *testing.T, srv *mcp.Server, sessionID, tool string, args map[string]any) mcp.CallToolResult {
	t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	rawParams, err := json.Marshal(map[string]any{
		"name":      tool,
		"arguments": json.RawMessage(rawArgs),
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	resp := srv.HandleRPC(context.Background(), sessionID, mcp.RPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "tools/call",
		Params:  rawParams,
	})
	if resp.Error != nil {
		t.Fatalf("rpc error on %s: %+v", tool, resp.Error)
	}
	rawResult, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatalf("marshal rpc result: %v", err)
	}
	var out mcp.CallToolResult
	if err := json.Unmarshal(rawResult, &out); err != nil {
		t.Fatalf("decode CallToolResult %s: %v", string(rawResult), err)
	}
	return out
}

func TestSwarmReviewRoundsTargetProjectPolicyAndLinkedACP(t *testing.T) {
	captureFile := filepath.Join(t.TempDir(), "fake-acp-linked-policy.jsonl")
	stubSwarm := newStubSwarmRuntime(1750000000)
	env := newTestEnv(t, envConfig{
		withFakeACP:  true,
		swarmRuntime: stubSwarm,
		engAEnv:      map[string]string{"ACE_FAKE_CAPTURE_FILE": captureFile},
	})
	if st, raw := env.doJSON(http.MethodPatch, "/api/v1/settings", map[string]any{"auto_title_interval": 0}); st != http.StatusOK {
		t.Fatalf("disable auto_title status=%d body=%s", st, string(raw))
	}

	// Add two extra projects ("zz" with distinct overrides, "same" matching primary "pf") so
	// we can test target-project resolution, sorting, and matching-policy omission.
	repoZZ := filepath.Join(env.tmp, "repos", "zz")
	repoSame := filepath.Join(env.tmp, "repos", "same")
	initGitRepo(t, repoZZ)
	initGitRepo(t, repoSame)
	for _, p := range []struct {
		id, mono, name, root string
	}{
		{"zz", "ZZ", "ProjZZ", repoZZ},
		{"same", "SM", "ProjSame", repoSame},
	} {
		st, raw := env.doJSON(http.MethodPost, "/api/v1/projects", map[string]any{
			"id": p.id, "monogram": p.mono, "category_glyph": "app",
			"display_name": p.name, "root_path": p.root, "accent_token": "aqua",
		})
		if st != http.StatusCreated {
			t.Fatalf("POST project %s status=%d body=%s", p.id, st, string(raw))
		}
	}

	patchProject := func(id string, body map[string]any) {
		t.Helper()
		st, raw := env.doJSON(http.MethodPatch, "/api/v1/projects/"+id, body)
		if st != http.StatusOK {
			t.Fatalf("PATCH project %s status=%d body=%s", id, st, string(raw))
		}
	}
	createSession := func(body map[string]any) sessionView {
		t.Helper()
		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", body)
		if st != http.StatusCreated {
			t.Fatalf("POST session %v status=%d body=%s", body, st, string(raw))
		}
		var sv sessionView
		if err := json.Unmarshal(raw, &sv); err != nil {
			t.Fatalf("decode session: %v body=%s", err, string(raw))
		}
		return sv
	}

	// Global defaults: plan=1, impl=2.
	// pf: plan=3, impl=4; df: plan=0, impl=5; zz: plan=2, impl=-1; same: plan=3, impl=4.
	patchProject("pf", map[string]any{"plan_swarm_review_rounds": 3, "impl_swarm_review_rounds": 4})
	patchProject("df", map[string]any{"plan_swarm_review_rounds": 0, "impl_swarm_review_rounds": 5})
	patchProject("zz", map[string]any{"plan_swarm_review_rounds": 2, "impl_swarm_review_rounds": -1})
	patchProject("same", map[string]any{"plan_swarm_review_rounds": 3, "impl_swarm_review_rounds": 4})

	// 1. Session overrides NULL -> targetProjectID beats primary project and global.
	sInherit := createSession(map[string]any{
		"primary_project_id": "pf",
		"linked_project_ids": []string{"zz", "df", "same"},
		"title":              "multi-proj inherit",
	})
	if pol := env.server.ResolveSessionSwarmReviewPolicyForProject(sInherit.ID, ""); pol.PlanRounds != 3 || pol.ImplRounds != 4 {
		t.Fatalf("empty targetProjectID = %+v, want (3,4) from primary pf", pol)
	}
	if pol := env.server.ResolveSessionSwarmReviewPolicyForProject(sInherit.ID, "df"); pol.PlanRounds != 0 || pol.ImplRounds != 5 {
		t.Fatalf("targetProjectID=df = %+v, want (0,5)", pol)
	}
	if pol := env.server.ResolveSessionSwarmReviewPolicyForProject(sInherit.ID, "zz"); pol.PlanRounds != 2 || pol.ImplRounds != -1 {
		t.Fatalf("targetProjectID=zz = %+v, want (2,-1)", pol)
	}

	// 2. Session overrides non-NULL -> session beats targetProjectID; partial override inherits targetProjectID.
	sFullOverride := createSession(map[string]any{
		"primary_project_id":       "pf",
		"linked_project_ids":       []string{"df"},
		"title":                    "full override",
		"plan_swarm_review_rounds": 6,
		"impl_swarm_review_rounds": 7,
	})
	if pol := env.server.ResolveSessionSwarmReviewPolicyForProject(sFullOverride.ID, "df"); pol.PlanRounds != 6 || pol.ImplRounds != 7 {
		t.Fatalf("full session override on df = %+v, want (6,7)", pol)
	}
	sPartialOverride := createSession(map[string]any{
		"primary_project_id":       "pf",
		"linked_project_ids":       []string{"df"},
		"title":                    "partial override",
		"plan_swarm_review_rounds": 6,
	})
	if pol := env.server.ResolveSessionSwarmReviewPolicyForProject(sPartialOverride.ID, "df"); pol.PlanRounds != 6 || pol.ImplRounds != 5 {
		t.Fatalf("partial session override on df = %+v, want (6,5)", pol)
	}

	// 3. Unknown/empty session fails open to global (or explicit targetProjectID over global).
	if pol := env.server.ResolveSessionSwarmReviewPolicyForProject("missing-session", ""); pol.PlanRounds != 1 || pol.ImplRounds != 2 {
		t.Fatalf("missing session empty target = %+v, want global (1,2)", pol)
	}
	if pol := env.server.ResolveSessionSwarmReviewPolicyForProject("missing-session", "df"); pol.PlanRounds != 0 || pol.ImplRounds != 5 {
		t.Fatalf("missing session target=df = %+v, want (0,5)", pol)
	}

	// 4. Legacy review_swarm_enabled=false interaction with targetProjectID override vs NULL.
	if st, raw := env.doJSON(http.MethodPatch, "/api/v1/settings", map[string]any{"review_swarm_enabled": false}); st != http.StatusOK {
		t.Fatalf("disable review_swarm_enabled status=%d body=%s", st, string(raw))
	}
	if pol := env.server.ResolveSessionSwarmReviewPolicyForProject(sInherit.ID, "df"); pol.PlanRounds != 0 || pol.ImplRounds != 5 {
		t.Fatalf("df explicit override under review_swarm_enabled=false = %+v, want (0,5)", pol)
	}
	patchProject("df", map[string]any{"impl_swarm_review_rounds": nil})
	if pol := env.server.ResolveSessionSwarmReviewPolicyForProject(sInherit.ID, "df"); pol.PlanRounds != 0 || pol.ImplRounds != 0 {
		t.Fatalf("df NULL impl under review_swarm_enabled=false = %+v, want (0,0)", pol)
	}
	if st, raw := env.doJSON(http.MethodPatch, "/api/v1/settings", map[string]any{"review_swarm_enabled": true}); st != http.StatusOK {
		t.Fatalf("re-enable review_swarm_enabled status=%d body=%s", st, string(raw))
	}
	patchProject("df", map[string]any{"impl_swarm_review_rounds": 5})

	// 5. End-to-end Server -> MCP tool call targeting linked project df obeys df policy (plan=0)
	// while pf (plan=3) remains blocked without a plan swarm (scope isolation + 0 side effects).
	flowStub := &countingFlowControllerStub{}
	if err := env.mcpSrv.SetFlowController(flowStub); err != nil {
		t.Fatalf("SetFlowController: %v", err)
	}
	if err := env.mcpSrv.SetSwarmController(stubSwarm); err != nil {
		t.Fatalf("SetSwarmController: %v", err)
	}
	primaryPF := "pf"
	if err := env.mcpSrv.RegisterSession(sInherit.ID, "tok-"+sInherit.ID, &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:          sInherit.ID,
			PrimaryProjectID:   &primaryPF,
			WorktreePath:       env.repoPF,
			LinkedProjectPaths: []string{env.repoDF, repoZZ, repoSame},
			Mode:               "act",
			EditStrategyMode:   edit.ModeFuzzy4Stage,
		},
		LinkedProjectIDs: []string{"zz", "df", "same"},
		Profile: config.ModelBehaviorProfile{
			ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
			EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
		},
		TurnSeq:     1,
		Interactive: true,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	if res := callServerMCPTool(t, env.mcpSrv, sInherit.ID, "ace_flow_create", map[string]any{
		"title":              "PF実装",
		"primary_project_id": "pf",
		"nodes":              []map[string]any{{"id": "n-pf", "kind": "agent", "title": "PF", "prompt_spec": "implement pf"}},
	}); !res.IsError || flowStub.createCalls.Load() != 0 {
		t.Fatalf("pf flow create without plan should be blocked: calls=%d res=%+v", flowStub.createCalls.Load(), res)
	}
	if res := callServerMCPTool(t, env.mcpSrv, sInherit.ID, "ace_flow_create", map[string]any{
		"title":              "DF実装",
		"primary_project_id": "df",
		"nodes":              []map[string]any{{"id": "n-df", "kind": "agent", "title": "DF", "prompt_spec": "implement df"}},
	}); res.IsError || flowStub.createCalls.Load() != 1 {
		t.Fatalf("df flow create with plan=0 should succeed: calls=%d res=%+v", flowStub.createCalls.Load(), res)
	}
	if res := callServerMCPTool(t, env.mcpSrv, sInherit.ID, "ace_flow_create", map[string]any{
		"title":              "PF実装2",
		"primary_project_id": "pf",
		"nodes":              []map[string]any{{"id": "n-pf2", "kind": "agent", "title": "PF2", "prompt_spec": "implement pf 2"}},
	}); !res.IsError || flowStub.createCalls.Load() != 1 {
		t.Fatalf("pf flow create after df flow should remain blocked: calls=%d res=%+v", flowStub.createCalls.Load(), res)
	}

	// 6. Linked-project ACP TurnRequest helper + end-to-end dynamic tail rendering.
	basePol := env.server.ResolveSessionSwarmReviewPolicy(sInherit.ID)
	linkedPols := env.server.resolveLinkedProjectSwarmReviewPolicies(sessionRow{
		ID:               sInherit.ID,
		PrimaryProjectID: &primaryPF,
		LinkedProjectIDs: `["zz"," ", "pf", "df", "zz", "same"]`,
	}, basePol)
	wantLinked := []acp.ProjectSwarmReviewPolicy{
		{ProjectID: "df", Policy: config.SwarmReviewPolicy{PlanRounds: 0, ImplRounds: 5}},
		{ProjectID: "zz", Policy: config.SwarmReviewPolicy{PlanRounds: 2, ImplRounds: -1}},
	}
	if len(linkedPols) != len(wantLinked) {
		t.Fatalf("resolveLinkedProjectSwarmReviewPolicies = %+v, want %+v", linkedPols, wantLinked)
	}
	for i := range wantLinked {
		if linkedPols[i] != wantLinked[i] {
			t.Fatalf("linkedPols[%d] = %+v, want %+v", i, linkedPols[i], wantLinked[i])
		}
	}

	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sInherit.ID+"/messages", map[string]any{
		"content": "check linked policies", "delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("POST message status=%d body=%s", st, string(raw))
	}
	wantInner := "plan_rounds=3 | impl_rounds=4 (stop early when 0 actionable findings remain); per-scope overrides: df(plan=0,impl=5), zz(plan=2,impl=unlimited)"
	requireEventually(t, 15*time.Second, "ACP prompt carries sorted linked-project swarm review overrides", func() bool {
		data, err := os.ReadFile(captureFile)
		if err != nil {
			return false
		}
		text := string(data)
		return strings.Contains(text, "swarm-review-policy") &&
			strings.Contains(text, wantInner) &&
			!strings.Contains(text, "same(")
	})
}
