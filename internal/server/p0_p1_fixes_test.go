package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/quota"
)

func TestForgejoWebhookFailClosedAndDraining(t *testing.T) {
	// 1. Unconfigured ForgejoWebhookSecretFile == "" MUST fail closed with 503 webhook_not_configured and 0 side effects.
	env := newTestEnv(t, envConfig{withWebhookSec: false})
	payload := `{"action":"completed","repository":{"full_name":"org/app"},"workflow_run":{"name":"ci","conclusion":"failure","head_sha":"abc123"}}`

	req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/webhooks/forgejo", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forgejo-Event", "workflow_run")
	resp, err := env.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("do req: %v", err)
	}
	body, rerr := io.ReadAll(resp.Body)
	cerr := resp.Body.Close()
	if rerr != nil || cerr != nil {
		t.Fatalf("read/close: %v %v", rerr, cerr)
	}
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured webhook status = %d, want 503 body=%s", resp.StatusCode, string(body))
	}
	assertAPIErrorEnvelope(t, body, "webhook_not_configured")

	for _, table := range []string{"sessions", "events", "flow_runs", "incident_fingerprints"} {
		var n int
		if err := env.store.Reader().QueryRow("SELECT COUNT(*) FROM " + table + ";").Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if n != 0 {
			t.Fatalf("fail-closed webhook created %d rows in %s, want 0", n, table)
		}
	}

	// 2. Configured webhook while server is draining MUST return 503 draining and 0 side effects.
	drainEnv := newTestEnv(t, envConfig{withWebhookSec: true})
	drainEnv.server.SetDraining(true)
	sig := notify.ComputeHMACSignature([]byte("top-secret-hmac-key"), []byte(payload))
	dreq, err := http.NewRequest(http.MethodPost, drainEnv.ts.URL+"/api/v1/webhooks/forgejo", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("new draining req: %v", err)
	}
	dreq.Header.Set("Content-Type", "application/json")
	dreq.Header.Set("X-Forgejo-Event", "workflow_run")
	dreq.Header.Set("X-Forgejo-Signature", sig)
	dresp, err := drainEnv.ts.Client().Do(dreq)
	if err != nil {
		t.Fatalf("do draining req: %v", err)
	}
	dbody, rerr := io.ReadAll(dresp.Body)
	cerr = dresp.Body.Close()
	if rerr != nil || cerr != nil {
		t.Fatalf("read/close draining: %v %v", rerr, cerr)
	}
	if dresp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("draining webhook status = %d, want 503 body=%s", dresp.StatusCode, string(dbody))
	}
	assertAPIErrorEnvelope(t, dbody, "draining")
	for _, table := range []string{"sessions", "events", "flow_runs", "incident_fingerprints"} {
		var n int
		if err := drainEnv.store.Reader().QueryRow("SELECT COUNT(*) FROM " + table + ";").Scan(&n); err != nil {
			t.Fatalf("count draining %s: %v", table, err)
		}
		if n != 0 {
			t.Fatalf("draining webhook created %d rows in %s, want 0", n, table)
		}
	}
}

type controllableFlowExecBackend struct {
	mu          sync.Mutex
	failCmd     map[string]bool
	gateCmd     string
	gateStarted chan struct{}
	gateRelease chan struct{}
	doneCmd     string
	doneCh      chan struct{}
}

func (b *controllableFlowExecBackend) SubmitOrRun(ctx context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	b.mu.Lock()
	isGate := b.gateCmd != "" && req.Cmd == b.gateCmd
	started := b.gateStarted
	release := b.gateRelease
	shouldFail := b.failCmd[req.Cmd]
	isDone := b.doneCmd != "" && req.Cmd == b.doneCmd
	doneCh := b.doneCh
	b.mu.Unlock()

	if isGate {
		if started != nil {
			select {
			case started <- struct{}{}:
			default:
			}
		}
		if release != nil {
			select {
			case <-release:
			case <-ctx.Done():
				return gate.ExecOutcome{Status: gate.ExecStatusCanceled}, ctx.Err()
			}
		}
	}
	if shouldFail {
		return gate.ExecOutcome{Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "fail"}, nil
	}
	if isDone && doneCh != nil {
		select {
		case doneCh <- struct{}{}:
		default:
		}
	}
	return gate.ExecOutcome{Status: gate.ExecStatusPassed, ExitCode: 0, Output: "ok"}, nil
}

func (b *controllableFlowExecBackend) StopSession(_ context.Context, _ string) error { return nil }

func TestFlowCancelNonDestructiveDeleteWorktreeCleanupAsyncRetryResumeAndDBProjects(t *testing.T) {
	be := &controllableFlowExecBackend{
		failCmd: map[string]bool{"step-fail": true},
		doneCmd: "step-down",
		doneCh:  make(chan struct{}, 2),
	}
	env := newTestEnv(t, envConfig{withFlowBackend: be})

	// 1. DB-registered project (NOT present in s.cfg.Projects!) is accepted by POST /api/v1/flows.
	dbRepo := filepath.Join(env.tmp, "repo-db-only")
	initGitRepo(t, dbRepo)
	if _, err := env.store.Writer().Exec(
		`INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, created_at) VALUES ('dbp', 'DB', 'app', 'DBOnlyProj', ?, '[]', 'blue', ?);`,
		dbRepo, env.clock.Now().Unix(),
	); err != nil {
		t.Fatalf("insert db-only project: %v", err)
	}

	st, raw := env.doJSON(http.MethodPost, "/api/v1/flows", map[string]any{
		"id":                 "flow-db-proj",
		"primary_project_id": "dbp",
		"title":              "DB Registered Project Flow",
		"nodes": []map[string]any{
			{"id": "n-a", "kind": "agent", "project_id": "dbp", "title": "Agent WT", "prompt_spec": "edit"},
			{"id": "n-f", "kind": "exec", "project_id": "dbp", "title": "Check", "prompt_spec": "step-fail", "depends_on": []string{"n-a"}},
			{"id": "n-d", "kind": "exec", "project_id": "dbp", "title": "Downstream", "prompt_spec": "step-down", "depends_on": []string{"n-f"}},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create flow with DB-only project status=%d body=%s", st, string(raw))
	}

	// Execute run until n-f fails (n-a allocates real git worktree & branch ace/flow-flow-db-proj-n-a).
	if _, err := env.flowEng.ExecuteRun(context.Background(), "flow-db-proj"); err == nil {
		t.Fatal("expected initial ExecuteRun to fail at n-f")
	}
	wtPath := filepath.Join(env.server.worktreesRoot(), "dbp", "flow-db-proj-n-a")
	if _, err := os.Stat(wtPath); err != nil {
		t.Fatalf("expected managed node worktree %s to exist: %v", wtPath, err)
	}

	// 2. Non-destructive POST /api/v1/flows/{run_id}/cancel on a separate flow leaves rows in SQLite.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows", map[string]any{
		"id":    "flow-cancel-keep",
		"title": "Cancel Non-Destructive",
		"nodes": []map[string]any{{"id": "c1", "kind": "exec", "prompt_spec": "echo ok"}},
	})
	if st != http.StatusCreated {
		t.Fatalf("create cancel flow status=%d body=%s", st, string(raw))
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows/flow-cancel-keep/cancel", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("POST /cancel status=%d body=%s", st, string(raw))
	}
	var canceledFlow flowRunJSON
	if err := json.Unmarshal(raw, &canceledFlow); err != nil {
		t.Fatalf("decode canceled flow: %v", err)
	}
	if canceledFlow.Status != "cancelled" {
		t.Fatalf("canceled flow status = %q, want cancelled", canceledFlow.Status)
	}
	st, raw = env.doJSON(http.MethodGet, "/api/v1/flows/flow-cancel-keep", nil)
	if st != http.StatusOK || !strings.Contains(string(raw), `"status":"cancelled"`) {
		t.Fatalf("expected canceled flow row preserved in SQLite, GET status=%d body=%s", st, string(raw))
	}

	// 3. Retry n-f while client disconnects mid-retry: detached RetryNode still succeeds AND ResumeRun executes n-d!
	gateStarted := make(chan struct{}, 1)
	gateRelease := make(chan struct{})
	be.mu.Lock()
	delete(be.failCmd, "step-fail")
	be.gateCmd = "step-fail"
	be.gateStarted = gateStarted
	be.gateRelease = gateRelease
	be.mu.Unlock()

	reqCtx, reqCancel := context.WithCancel(context.Background())
	retryReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, env.ts.URL+"/api/v1/flows/flow-db-proj/nodes/n-f/steer", strings.NewReader(`{"action":"retry"}`))
	if err != nil {
		t.Fatalf("new retry req: %v", err)
	}
	retryReq.Header.Set("Content-Type", "application/json")
	clientDone := make(chan error, 1)
	go func() {
		resp, derr := env.ts.Client().Do(retryReq)
		if resp != nil {
			if cerr := resp.Body.Close(); cerr != nil {
				clientDone <- cerr
				return
			}
		}
		clientDone <- derr
	}()

	select {
	case <-gateStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("retried node n-f never started")
	}
	// Disconnect HTTP client mid-retry!
	reqCancel()
	if cerr := <-clientDone; cerr != nil && !errors.Is(cerr, context.Canceled) {
		t.Fatalf("unexpected client retry error: %v", cerr)
	}
	// Allow detached retry to complete; downstream n-d MUST execute automatically via ResumeRun!
	close(gateRelease)

	select {
	case <-be.doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("downstream node n-d was never resumed after detached retry succeeded")
	}

	// Wait for flow_runs status to settle to completed via EventBus / poll-free wait.
	deadline := time.Now().Add(5 * time.Second)
	for {
		rv, gerr := env.flowEng.GetRun(context.Background(), "flow-db-proj")
		if gerr != nil {
			t.Fatalf("GetRun: %v", gerr)
		}
		if rv.Status == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("flow-db-proj status = %q, want completed", rv.Status)
		}
		sub := env.bus.Subscribe(8)
		select {
		case <-sub.C():
		case <-time.After(50 * time.Millisecond):
		}
		sub.Close()
	}

	// 4. DELETE /api/v1/flows/{run_id} removes DB rows AND cleans up managed git worktree + branch!
	st, raw = env.doJSON(http.MethodDelete, "/api/v1/flows/flow-db-proj", nil)
	if st != http.StatusOK {
		t.Fatalf("DELETE flow status=%d body=%s", st, string(raw))
	}
	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Fatalf("expected managed worktree %s removed on flow delete, err=%v", wtPath, err)
	}
	checkBranch := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/ace/flow-flow-db-proj-n-a")
	checkBranch.Dir = dbRepo
	if checkBranch.Run() == nil {
		t.Fatal("expected branch ace/flow-flow-db-proj-n-a removed on flow delete")
	}
}

func TestSessionEventPaginationBootstrapCursorArchiveBadgeAndTitleSearch(t *testing.T) {
	env := newTestEnv(t, envConfig{})
	ctx := context.Background()

	// Create sessions across PF, DF, and General with matching titles for title+project search.
	createSess := func(projID *string, title string) sessionView {
		t.Helper()
		payload := map[string]any{"title": title}
		if projID != nil {
			payload["primary_project_id"] = *projID
		}
		st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", payload)
		if st != http.StatusCreated {
			t.Fatalf("create session %q status=%d body=%s", title, st, string(raw))
		}
		var sv sessionView
		if err := json.Unmarshal(raw, &sv); err != nil {
			t.Fatalf("decode session: %v", err)
		}
		return sv
	}
	pfID, dfID := "pf", "df"
	sPF := createSess(&pfID, "UniqueAuroraTitle PF")
	sDF := createSess(&dfID, "UniqueAuroraTitle DF")
	sGN := createSess(nil, "UniqueAuroraTitle General")
	sArchPF := createSess(&pfID, "Archived PF Session")
	sArchGN := createSess(nil, "Archived GN Session")

	// Archive sArchPF and sArchGN.
	for _, sid := range []string{sArchPF.ID, sArchGN.ID} {
		st, raw := env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sid, map[string]any{"attention_state": "archived"})
		if st != http.StatusOK {
			t.Fatalf("archive %s status=%d body=%s", sid, st, string(raw))
		}
	}

	// 1. Title search + projectFilter enforcement (must work even when no event mentions "aurora").
	st, raw := env.doJSON(http.MethodGet, "/api/v1/sessions?q=aurora&project=PF", nil)
	if st != http.StatusOK {
		t.Fatalf("list sessions PF+q status=%d body=%s", st, string(raw))
	}
	var listResp struct {
		Sessions []sessionView `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &listResp); err != nil {
		t.Fatalf("decode listResp: %v", err)
	}
	if len(listResp.Sessions) != 1 || listResp.Sessions[0].ID != sPF.ID {
		t.Fatalf("q=aurora&project=PF returned %+v, want only %s (not %s/%s)", listResp.Sessions, sPF.ID, sDF.ID, sGN.ID)
	}

	st, raw = env.doJSON(http.MethodGet, "/api/v1/sessions?q=aurora&project=GENERAL", nil)
	if st != http.StatusOK {
		t.Fatalf("list sessions GENERAL+q status=%d body=%s", st, string(raw))
	}
	if err := json.Unmarshal(raw, &listResp); err != nil {
		t.Fatalf("decode listResp general: %v", err)
	}
	if len(listResp.Sessions) != 1 || listResp.Sessions[0].ID != sGN.ID {
		t.Fatalf("q=aurora&project=GENERAL returned %+v, want only %s", listResp.Sessions, sGN.ID)
	}

	// 2. Bootstrap excludes archived sessions from general_bucket.session_count and project.session_count.
	st, raw = env.doJSON(http.MethodGet, "/api/v1/bootstrap", nil)
	if st != http.StatusOK {
		t.Fatalf("bootstrap status=%d body=%s", st, string(raw))
	}
	var boot struct {
		GeneralBucket generalBucketView `json:"general_bucket"`
		Projects      []projectView     `json:"projects"`
		EventsDelta   []eventView       `json:"events_delta"`
		HasMore       bool              `json:"has_more"`
		LatestSeq     int64             `json:"latest_seq"`
	}
	if err := json.Unmarshal(raw, &boot); err != nil {
		t.Fatalf("decode boot: %v", err)
	}
	if boot.GeneralBucket.SessionCount != 1 {
		t.Fatalf("general_bucket.session_count = %d, want 1 (archived excluded)", boot.GeneralBucket.SessionCount)
	}
	for _, pv := range boot.Projects {
		if pv.ID == "pf" && pv.SessionCount != 1 {
			t.Fatalf("pf project session_count = %d, want 1 (archived excluded)", pv.SessionCount)
		}
	}

	// 3. Session event pagination (latest limit, before_seq, after_seq).
	var seqs []int64
	for i := 1; i <= 12; i++ {
		seq, err := env.store.InsertEvent(ctx, db.EventRecord{
			SessionID:   sPF.ID,
			TurnSeq:     i,
			Layer:       1,
			Kind:        "assistant_message",
			SummaryText: fmt.Sprintf("ev-%02d", i),
			CreatedAt:   env.clock.Now().Unix(),
		})
		if err != nil {
			t.Fatalf("InsertEvent %d: %v", i, err)
		}
		seqs = append(seqs, seq)
	}
	type sessPageResp struct {
		Events    []eventView `json:"events"`
		HasMore   bool        `json:"has_more"`
		OldestSeq int64       `json:"oldest_seq"`
		LatestSeq int64       `json:"latest_seq"`
	}
	// Latest 5 events in chronological ASC order.
	st, raw = env.doJSON(http.MethodGet, "/api/v1/sessions/"+sPF.ID+"?limit=5", nil)
	if st != http.StatusOK {
		t.Fatalf("GET session limit=5 status=%d body=%s", st, string(raw))
	}
	var p1 sessPageResp
	if err := json.Unmarshal(raw, &p1); err != nil {
		t.Fatalf("decode p1: %v", err)
	}
	if len(p1.Events) != 5 || !p1.HasMore {
		t.Fatalf("p1 len=%d hasMore=%v, want 5 true", len(p1.Events), p1.HasMore)
	}
	if p1.OldestSeq != seqs[7] || p1.LatestSeq != seqs[11] || p1.Events[0].Seq != seqs[7] || p1.Events[4].Seq != seqs[11] {
		t.Fatalf("p1 seqs = (%d..%d), want (%d..%d)", p1.OldestSeq, p1.LatestSeq, seqs[7], seqs[11])
	}
	// Older page via before_seq.
	st, raw = env.doJSON(http.MethodGet, fmt.Sprintf("/api/v1/sessions/%s?before_seq=%d&limit=5", sPF.ID, p1.OldestSeq), nil)
	if st != http.StatusOK {
		t.Fatalf("GET session before_seq status=%d body=%s", st, string(raw))
	}
	var p2 sessPageResp
	if err := json.Unmarshal(raw, &p2); err != nil {
		t.Fatalf("decode p2: %v", err)
	}
	if len(p2.Events) != 5 || !p2.HasMore || p2.OldestSeq != seqs[2] || p2.LatestSeq != seqs[6] {
		t.Fatalf("p2 unexpected: len=%d hasMore=%v (%d..%d), want 5 true (%d..%d)", len(p2.Events), p2.HasMore, p2.OldestSeq, p2.LatestSeq, seqs[2], seqs[6])
	}
	// Forward catch-up via after_seq.
	st, raw = env.doJSON(http.MethodGet, fmt.Sprintf("/api/v1/sessions/%s?after_seq=%d&limit=3", sPF.ID, seqs[4]), nil)
	if st != http.StatusOK {
		t.Fatalf("GET session after_seq status=%d body=%s", st, string(raw))
	}
	var p3 sessPageResp
	if err := json.Unmarshal(raw, &p3); err != nil {
		t.Fatalf("decode p3: %v", err)
	}
	if len(p3.Events) != 3 || !p3.HasMore || p3.OldestSeq != seqs[5] || p3.LatestSeq != seqs[7] {
		t.Fatalf("p3 unexpected: len=%d hasMore=%v (%d..%d), want 3 true (%d..%d)", len(p3.Events), p3.HasMore, p3.OldestSeq, p3.LatestSeq, seqs[5], seqs[7])
	}

	// 4. Bootstrap cursor truncation: > 500 events after after_seq sets has_more=true and latest_seq=last returned seq!
	for i := 0; i < 510; i++ {
		if _, err := env.store.InsertEvent(ctx, db.EventRecord{
			SessionID:   sDF.ID,
			TurnSeq:     1,
			Layer:       2,
			Kind:        "state_delta",
			SummaryText: fmt.Sprintf("bulk-%d", i),
			CreatedAt:   env.clock.Now().Unix(),
		}); err != nil {
			t.Fatalf("bulk InsertEvent %d: %v", i, err)
		}
	}
	var globalMaxSeq int64
	if err := env.store.Reader().QueryRow(`SELECT MAX(seq) FROM events;`).Scan(&globalMaxSeq); err != nil {
		t.Fatalf("query global max seq: %v", err)
	}
	st, raw = env.doJSON(http.MethodGet, "/api/v1/bootstrap?after_seq=1", nil)
	if st != http.StatusOK {
		t.Fatalf("bootstrap after_seq=1 status=%d body=%s", st, string(raw))
	}
	if err := json.Unmarshal(raw, &boot); err != nil {
		t.Fatalf("decode truncated boot: %v", err)
	}
	if len(boot.EventsDelta) != 500 || !boot.HasMore {
		t.Fatalf("truncated bootstrap len=%d has_more=%v, want 500 true", len(boot.EventsDelta), boot.HasMore)
	}
	lastReturned := boot.EventsDelta[len(boot.EventsDelta)-1].Seq
	if boot.LatestSeq != lastReturned || boot.LatestSeq >= globalMaxSeq {
		t.Fatalf("truncated bootstrap latest_seq=%d, want lastReturned=%d (< globalMax=%d)", boot.LatestSeq, lastReturned, globalMaxSeq)
	}
}

func TestCreateSessionDraftOverridesAndAttachments(t *testing.T) {
	env := newTestEnv(t, envConfig{
		disallowModels: []string{"banned-*"},
	})
	env.server.bundle.Profiles["prof-b"] = config.ModelBehaviorProfile{ProfileID: "prof-b"}

	countSessions := func() int {
		t.Helper()
		var n int
		if err := env.store.Reader().QueryRow(`SELECT COUNT(*) FROM sessions;`).Scan(&n); err != nil {
			t.Fatalf("count sessions: %v", err)
		}
		return n
	}

	// Rejections must create 0 sessions.
	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"model_id": "banned-99"})
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("disallowed model status=%d want 422 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "disallowed_model")

	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"engine_id": "no-such-engine"})
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("unknown engine status=%d want 422 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "unknown_engine")

	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"behavior_profile_id": "no-such-prof"})
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("unknown profile status=%d want 422 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "unknown_profile")

	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"attachment_hashes": []string{"not-a-sha"}})
	if st != http.StatusBadRequest {
		t.Fatalf("bad attachment hash status=%d want 400 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "invalid_attachment_hash")

	if countSessions() != 0 {
		t.Fatalf("expected 0 sessions created on rejected overrides, got %d", countSessions())
	}

	// Valid overrides + attachment_hashes + initial_message.
	rec, err := env.store.PutAndRecordBlob(context.Background(), []byte("attached-note"), "text/plain")
	if err != nil {
		t.Fatalf("PutAndRecordBlob: %v", err)
	}
	initMsg := "Inspect this note"
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"title":               "Draft Override",
		"engine_id":           "eng-b",
		"model_id":            "custom-model-v2",
		"behavior_profile_id": "prof-b",
		"attachment_hashes":   []string{"sha256:" + rec.SHA256},
		"initial_message":     initMsg,
	})
	if st != http.StatusCreated {
		t.Fatalf("create with overrides status=%d body=%s", st, string(raw))
	}
	var sv sessionView
	if err := json.Unmarshal(raw, &sv); err != nil {
		t.Fatalf("decode created session: %v", err)
	}
	if sv.EngineID != "eng-b" || sv.ModelID != "custom-model-v2" || sv.BehaviorProfileID != "prof-b" {
		t.Fatalf("overrides not persisted: engine=%q model=%q profile=%q", sv.EngineID, sv.ModelID, sv.BehaviorProfileID)
	}
	var payloadJSON, blobSHA string
	if err := env.store.Reader().QueryRow(
		`SELECT COALESCE(payload_json, ''), COALESCE(payload_blob_sha256, '') FROM events WHERE session_id = ? AND kind = 'user_message' LIMIT 1;`,
		sv.ID,
	).Scan(&payloadJSON, &blobSHA); err != nil {
		t.Fatalf("query initial user_message: %v", err)
	}
	if blobSHA != rec.SHA256 || !strings.Contains(payloadJSON, rec.SHA256) {
		t.Fatalf("initial user_message missing normalized attachment hash: blob=%q payload=%q want %q", blobSHA, payloadJSON, rec.SHA256)
	}
}

type countdownQuotaGuard struct {
	allowRemaining atomic.Int64
	mu             sync.Mutex
	seenModels     []string
}

func (g *countdownQuotaGuard) CheckBeforeTurn(_ context.Context, _ string, modelID string) (quota.Status, error) {
	g.mu.Lock()
	g.seenModels = append(g.seenModels, modelID)
	g.mu.Unlock()
	if g.allowRemaining.Add(-1) >= 0 {
		return quota.Status{Allowed: true, Bucket: modelID}, nil
	}
	return quota.Status{Allowed: false, Bucket: modelID}, quota.ErrQuotaExhausted
}

func (g *countdownQuotaGuard) RecordUsage(_ string, _ int64, _ float64) {}
func (g *countdownQuotaGuard) Record429(_ string)                       {}
func (g *countdownQuotaGuard) Snapshot() []quota.Status                 { return nil }

type gatingACPDriver struct {
	firstStarted chan struct{}
	releaseFirst chan struct{}
	once         sync.Once
}

func (d *gatingACPDriver) PID() int            { return 0 }
func (d *gatingACPDriver) LastUsed() time.Time { return time.Now() }
func (d *gatingACPDriver) Touch()              {}
func (d *gatingACPDriver) NewSession(_ context.Context, _ acp.DriverSessionParams) (string, error) {
	return "gate-acp-sid", nil
}
func (d *gatingACPDriver) LoadSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *gatingACPDriver) ForkSession(_ context.Context, _ acp.DriverSessionParams) (string, error) {
	return "", acp.ErrForkUnsupported
}
func (d *gatingACPDriver) Prompt(ctx context.Context, _ string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	d.once.Do(func() { close(d.firstStarted) })
	select {
	case <-d.releaseFirst:
	case <-ctx.Done():
		return acp.SessionPromptResult{}, ctx.Err()
	}
	return acp.SessionPromptResult{Text: "turn 1 done", StopReason: "end_turn"}, nil
}
func (d *gatingACPDriver) Steer(_ context.Context, _, _ string) (bool, error) { return false, nil }
func (d *gatingACPDriver) CancelSession(_ string) error                       { return nil }
func (d *gatingACPDriver) Close()                                             {}

func TestPromptQueueDeleteQuotaPreservesQueueAndSteerReplayHistory(t *testing.T) {
	// 1. DELETE /api/v1/sessions/{id}/queue/{queue_id} + loadReplayHistory includes user_steer.
	env := newTestEnv(t, envConfig{})
	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"title": "Queue Ops"})
	if st != http.StatusCreated {
		t.Fatalf("create session status=%d body=%s", st, string(raw))
	}
	var sess sessionView
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatalf("decode sess: %v", err)
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{"content": "q-one", "delivery": "queue"})
	if st != http.StatusAccepted {
		t.Fatalf("queue 1 status=%d body=%s", st, string(raw))
	}
	var q1 struct {
		QueueID string `json:"queue_id"`
	}
	if err := json.Unmarshal(raw, &q1); err != nil || q1.QueueID == "" {
		t.Fatalf("decode q1: %v body=%s", err, string(raw))
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{"content": "q-two", "delivery": "queue"})
	if st != http.StatusAccepted {
		t.Fatalf("queue 2 status=%d body=%s", st, string(raw))
	}

	st, raw = env.doJSON(http.MethodDelete, "/api/v1/sessions/"+sess.ID+"/queue/"+q1.QueueID, nil)
	if st != http.StatusOK || !strings.Contains(string(raw), `"deleted":true`) {
		t.Fatalf("DELETE queue item status=%d body=%s", st, string(raw))
	}
	st, raw = env.doJSON(http.MethodDelete, "/api/v1/sessions/"+sess.ID+"/queue/"+q1.QueueID, nil)
	if st != http.StatusNotFound {
		t.Fatalf("second DELETE queue item status=%d want 404 body=%s", st, string(raw))
	}
	remQueue, err := env.server.queryPromptQueue(context.Background(), sess.ID)
	if err != nil || len(remQueue) != 1 || remQueue[0].Content != "q-two" {
		t.Fatalf("remaining queue = %+v (err=%v), want [q-two]", remQueue, err)
	}

	// Verify loadReplayHistory includes user_steer.
	for _, ev := range []db.EventRecord{
		{SessionID: sess.ID, TurnSeq: 1, Layer: 1, Kind: "user_message", SummaryText: "initial prompt", CreatedAt: 10},
		{SessionID: sess.ID, TurnSeq: 1, Layer: 1, Kind: "user_steer", SummaryText: "steer correction", CreatedAt: 11},
		{SessionID: sess.ID, TurnSeq: 1, Layer: 1, Kind: "assistant_message", SummaryText: "done", CreatedAt: 12},
	} {
		if _, err := env.store.InsertEvent(context.Background(), ev); err != nil {
			t.Fatalf("InsertEvent(%s): %v", ev.Kind, err)
		}
	}
	hist := env.server.loadReplayHistory(context.Background(), sess.ID, 2)
	if len(hist) != 1 || !strings.Contains(hist[0].UserPrompt, "initial prompt") || !strings.Contains(hist[0].UserPrompt, "steer correction") {
		t.Fatalf("loadReplayHistory missing user_steer: %+v", hist)
	}

	// 2. Queued turn quota exhaustion: checks fresh curRow BEFORE popping, sets 'errored' (NOT 'blocked'),
	// records error event, and preserves queued prompt intact!
	qg := &countdownQuotaGuard{}
	// Allow: 1) handlePostMessage(send), 2) acp.RunTurn(turn 1), 3) handlePostMessage(queue) -> then 4th check fails!
	qg.allowRemaining.Store(3)

	drv := &gatingACPDriver{
		firstStarted: make(chan struct{}),
		releaseFirst: make(chan struct{}),
	}
	tmp := t.TempDir()
	clock := config.NewFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	store, err := db.Open(context.Background(), filepath.Join(tmp, "core.db"), nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	bus := notify.NewEventBus(64)
	acpMgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithEventBus(bus),
		acp.WithQuotaGuard(qg),
		acp.WithClock(clock),
		acp.WithDriverFactory("gating", func(_ context.Context, _ acp.SessionConfig, _ acp.DriverLimits) (acp.EngineDriver, error) {
			return drv, nil
		}),
	)
	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:        tmp,
			RuntimeDir:     filepath.Join(tmp, "run"),
			MaxWarmWorkers: 2,
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"eng-gate": {Kind: "gating"},
			},
		},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleImplementer: {Engine: "eng-gate", Model: "m-initial", BehaviorProfile: "p1"},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{
			"p1": {},
		},
	}
	srv, err := New(Options{
		Bundle: bundle,
		Store:  store,
		Bus:    bus,
		Quota:  qg,
		ACP:    acpMgr,
		Clock:  clock,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		if serr := srv.Shutdown(context.Background()); serr != nil && !errors.Is(serr, context.Canceled) {
			t.Errorf("srv.Shutdown: %v", serr)
		}
	})

	if err := store.InsertSession(context.Background(), db.SessionRecord{
		ID:                "s-qquota",
		Title:             "Queue Quota",
		Source:            "web",
		TaskKind:          "general",
		Mode:              "act",
		WorktreePath:      tmp,
		RoleID:            "implementer",
		EngineID:          "eng-gate",
		ModelID:           "m-initial",
		BehaviorProfileID: "p1",
		AttentionState:    "idle",
		UpdatedAt:         clock.Now().Unix(),
	}); err != nil {
		t.Fatalf("InsertSession: %v", err)
	}

	sub := bus.Subscribe(32)
	defer sub.Close()

	// Send turn 1 (consumes quota #1 in HTTP handler and #2 in RunTurn).
	sendReq, err := http.NewRequest(http.MethodPost, "http://127.0.0.1/api/v1/sessions/s-qquota/messages", strings.NewReader(`{"content":"turn 1","delivery":"send"}`))
	if err != nil {
		t.Fatalf("new send req: %v", err)
	}
	sendReq.Header.Set("Content-Type", "application/json")
	wRec := &responseRecorderStub{header: http.Header{}}
	srv.Handler().ServeHTTP(wRec, sendReq)
	if wRec.status != http.StatusAccepted {
		t.Fatalf("send turn 1 status=%d body=%s", wRec.status, wRec.body.String())
	}

	select {
	case <-drv.firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("turn 1 never reached driver")
	}

	// Queue turn 2 (consumes quota #3) and switch model in DB to verify fresh curRow reload.
	qReq, err := http.NewRequest(http.MethodPost, "http://127.0.0.1/api/v1/sessions/s-qquota/messages", strings.NewReader(`{"content":"queued turn 2","delivery":"queue"}`))
	if err != nil {
		t.Fatalf("new queue req: %v", err)
	}
	qReq.Header.Set("Content-Type", "application/json")
	wRec2 := &responseRecorderStub{header: http.Header{}}
	srv.Handler().ServeHTTP(wRec2, qReq)
	if wRec2.status != http.StatusAccepted {
		t.Fatalf("queue turn 2 status=%d body=%s", wRec2.status, wRec2.body.String())
	}
	if _, err := store.Writer().Exec(`UPDATE sessions SET model_id = 'm-switched' WHERE id = 's-qquota';`); err != nil {
		t.Fatalf("switch model_id: %v", err)
	}

	// Release turn 1 -> queued-turn loop checks quota on fresh curRow ('m-switched') -> fails!
	close(drv.releaseFirst)

	// Wait for the recorded error event on EventBus.
	gotErrEvent := false
	deadline := time.After(5 * time.Second)
	for !gotErrEvent {
		select {
		case ev := <-sub.C():
			if ev.SessionID == "s-qquota" && ev.Kind == "error" {
				gotErrEvent = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for error event on queued-turn quota exhaustion")
		}
	}

	// Wait for background dispatch goroutine to finish updating attention_state.
	if serr := srv.Shutdown(context.Background()); serr != nil {
		t.Fatalf("srv.Shutdown: %v", serr)
	}

	var finalState string
	if err := store.Reader().QueryRow(`SELECT attention_state FROM sessions WHERE id = 's-qquota';`).Scan(&finalState); err != nil {
		t.Fatalf("query attention_state: %v", err)
	}
	if finalState != "errored" {
		t.Fatalf("attention_state = %q, want errored (must NOT be blocked)", finalState)
	}
	leftQueue, err := srv.queryPromptQueue(context.Background(), "s-qquota")
	if err != nil || len(leftQueue) != 1 || leftQueue[0].Content != "queued turn 2" {
		t.Fatalf("expected queued prompt preserved intact on quota exhaustion, got %+v (err=%v)", leftQueue, err)
	}
	qg.mu.Lock()
	seenModels := append([]string(nil), qg.seenModels...)
	qg.mu.Unlock()
	if len(seenModels) == 0 || seenModels[len(seenModels)-1] != "m-switched" {
		t.Fatalf("expected queued-turn quota check to use fresh curRow model 'm-switched', saw %v", seenModels)
	}
}

type responseRecorderStub struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (r *responseRecorderStub) Header() http.Header  { return r.header }
func (r *responseRecorderStub) WriteHeader(code int) { r.status = code }
func (r *responseRecorderStub) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.body.Write(p)
}

func TestPDFPreviewCSPNoSandbox(t *testing.T) {
	env := newTestEnv(t, envConfig{})
	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"title": "PDF Preview"})
	if st != http.StatusCreated {
		t.Fatalf("create session status=%d body=%s", st, string(raw))
	}
	var sess sessionView
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatalf("decode sess: %v", err)
	}
	pdfBytes := []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n%%EOF\n")
	if err := os.WriteFile(filepath.Join(sess.WorktreePath, "report.pdf"), pdfBytes, 0o600); err != nil {
		t.Fatalf("write pdf: %v", err)
	}
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
	if err := os.WriteFile(filepath.Join(sess.WorktreePath, "pic.png"), pngBytes, 0o600); err != nil {
		t.Fatalf("write png: %v", err)
	}

	pdfResp, err := env.ts.Client().Get(env.ts.URL + "/api/v1/sessions/" + sess.ID + "/file/raw?path=report.pdf")
	if err != nil {
		t.Fatalf("GET pdf raw: %v", err)
	}
	if cerr := pdfResp.Body.Close(); cerr != nil {
		t.Fatalf("close pdf resp: %v", cerr)
	}
	if pdfResp.StatusCode != http.StatusOK {
		t.Fatalf("pdf raw status=%d, want 200", pdfResp.StatusCode)
	}
	if gotCT := pdfResp.Header.Get("Content-Type"); gotCT != "application/pdf" {
		t.Fatalf("pdf Content-Type = %q, want application/pdf", gotCT)
	}
	wantPDFCSP := "default-src 'none'; object-src 'self'; frame-ancestors 'self'"
	if gotCSP := pdfResp.Header.Get("Content-Security-Policy"); gotCSP != wantPDFCSP || strings.Contains(gotCSP, "sandbox") {
		t.Fatalf("pdf CSP = %q, want %q (without sandbox)", gotCSP, wantPDFCSP)
	}

	pngResp, err := env.ts.Client().Get(env.ts.URL + "/api/v1/sessions/" + sess.ID + "/file/raw?path=pic.png")
	if err != nil {
		t.Fatalf("GET png raw: %v", err)
	}
	if cerr := pngResp.Body.Close(); cerr != nil {
		t.Fatalf("close png resp: %v", cerr)
	}
	if gotCSP := pngResp.Header.Get("Content-Security-Policy"); gotCSP != "default-src 'none'; sandbox" {
		t.Fatalf("png CSP = %q, want \"default-src 'none'; sandbox\"", gotCSP)
	}
}

func TestBootstrapInitialZeroAfterSeqSkipsEventsDeltaPayloadLoad(t *testing.T) {
	env := newTestEnv(t, envConfig{})
	ctx := context.Background()

	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"title": "Bootstrap Payload Guard"})
	if st != http.StatusCreated {
		t.Fatalf("create session status=%d body=%s", st, string(raw))
	}
	var sess sessionView
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}

	largeTracePayload := fmt.Sprintf(`{"v":1,"trace":{"thinking":%q}}`, strings.Repeat("r", 32*1024))
	var firstSeq, lastSeq int64
	for i := 1; i <= 50; i++ {
		seq, err := env.store.InsertEvent(ctx, db.EventRecord{
			SessionID:   sess.ID,
			TurnSeq:     i,
			Layer:       1,
			Kind:        "assistant_message",
			SummaryText: fmt.Sprintf("persisted-turn-%02d", i),
			PayloadJSON: &largeTracePayload,
			CreatedAt:   env.clock.Now().Unix(),
		})
		if err != nil {
			t.Fatalf("InsertEvent %d: %v", i, err)
		}
		if i == 1 {
			firstSeq = seq
		}
		lastSeq = seq
	}

	type bootstrapDeltaResp struct {
		EventsDelta []eventView `json:"events_delta"`
		HasMore     bool        `json:"has_more"`
		LatestSeq   int64       `json:"latest_seq"`
	}

	for _, path := range []string{"/api/v1/bootstrap?after_seq=0", "/api/v1/bootstrap"} {
		st, raw = env.doJSON(http.MethodGet, path, nil)
		if st != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, st, string(raw))
		}
		if len(raw) >= 16*1024 {
			t.Fatalf("GET %s body size = %d bytes, want < 16384 bytes (must not dump 1.6 MiB events_delta on initial hydration)", path, len(raw))
		}
		var boot bootstrapDeltaResp
		if err := json.Unmarshal(raw, &boot); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if len(boot.EventsDelta) != 0 {
			t.Fatalf("GET %s len(events_delta) = %d, want 0", path, len(boot.EventsDelta))
		}
		if boot.HasMore {
			t.Fatalf("GET %s has_more = true, want false", path)
		}
		if boot.LatestSeq != lastSeq {
			t.Fatalf("GET %s latest_seq = %d, want %d", path, boot.LatestSeq, lastSeq)
		}
	}

	// Incremental catch-up (after_seq > 0) must continue returning full delta events unchanged.
	st, raw = env.doJSON(http.MethodGet, fmt.Sprintf("/api/v1/bootstrap?after_seq=%d", firstSeq), nil)
	if st != http.StatusOK {
		t.Fatalf("GET bootstrap after_seq=%d status=%d body=%s", firstSeq, st, string(raw))
	}
	var incremental bootstrapDeltaResp
	if err := json.Unmarshal(raw, &incremental); err != nil {
		t.Fatalf("decode incremental bootstrap: %v", err)
	}
	if len(incremental.EventsDelta) != 49 {
		t.Fatalf("incremental len(events_delta) = %d, want 49", len(incremental.EventsDelta))
	}
	if incremental.HasMore {
		t.Fatalf("incremental has_more = true, want false")
	}
	if incremental.LatestSeq != lastSeq {
		t.Fatalf("incremental latest_seq = %d, want %d", incremental.LatestSeq, lastSeq)
	}
}
