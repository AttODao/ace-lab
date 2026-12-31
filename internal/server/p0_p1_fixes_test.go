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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/coder/websocket"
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
	execCount   atomic.Int64
}

func (b *controllableFlowExecBackend) SubmitOrRun(ctx context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	b.execCount.Add(1)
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

func TestPostFlowAddNodesHTTPContract(t *testing.T) {
	be := &controllableFlowExecBackend{
		doneCmd: "cmd-n3",
		doneCh:  make(chan struct{}, 2),
	}
	env := newTestEnv(t, envConfig{withFlowBackend: be})

	countRunRows := func(runID string) (int, int) {
		t.Helper()
		var nodesN, edgesN int
		if err := env.store.Reader().QueryRow(`SELECT COUNT(*) FROM flow_nodes WHERE run_id = ?;`, runID).Scan(&nodesN); err != nil {
			t.Fatalf("count flow_nodes(%s): %v", runID, err)
		}
		if err := env.store.Reader().QueryRow(`SELECT COUNT(*) FROM flow_edges WHERE run_id = ?;`, runID).Scan(&edgesN); err != nil {
			t.Fatalf("count flow_edges(%s): %v", runID, err)
		}
		return nodesN, edgesN
	}

	// Create base run without starting.
	st, raw := env.doJSON(http.MethodPost, "/api/v1/flows", map[string]any{
		"id":                 "flow-add-base",
		"primary_project_id": "pf",
		"title":              "Add Nodes Base",
		"start":              false,
		"nodes": []map[string]any{
			{"id": "an-1", "kind": "exec", "title": "Step 1", "prompt_spec": "cmd-n1"},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create base flow status=%d body=%s", st, string(raw))
	}

	// 1. Happy path with start: false -> 201, inherits primary_project_id & repo_path, 0 execs launched.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows/flow-add-base/nodes", map[string]any{
		"start": false,
		"nodes": []map[string]any{
			{"id": "an-2", "kind": "exec", "title": "Step 2", "prompt_spec": "cmd-n2"},
		},
		"edges": []map[string]any{
			{"from": "an-1", "to": "an-2"},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("POST /nodes start=false status=%d want 201 body=%s", st, string(raw))
	}
	var addedNoStart flowRunJSON
	if err := json.Unmarshal(raw, &addedNoStart); err != nil {
		t.Fatalf("decode start=false response: %v", err)
	}
	if addedNoStart.TotalWaves != 2 || len(addedNoStart.Nodes) != 2 || len(addedNoStart.Edges) != 1 {
		t.Fatalf("unexpected graph after start=false add: %+v", addedNoStart)
	}
	if addedNoStart.Nodes[1].ID != "an-2" || addedNoStart.Nodes[1].ProjectID == nil || *addedNoStart.Nodes[1].ProjectID != "pf" || addedNoStart.Nodes[1].RepoPath != env.repoPF || addedNoStart.Nodes[1].Status != "queued" {
		t.Fatalf("expected an-2 to inherit project pf & repoPF and remain queued, got %+v", addedNoStart.Nodes[1])
	}
	if got := be.execCount.Load(); got != 0 {
		t.Fatalf("start=false executed %d nodes, want 0", got)
	}

	// Mark an-1 & an-2 done and run completed so default start=true reopens and executes an-3 via launchResumeFlowAsync.
	if _, err := env.store.Writer().Exec(`
		UPDATE flow_nodes SET status = 'done', completed_order = 1 WHERE run_id = 'flow-add-base' AND id = 'an-1';
		UPDATE flow_nodes SET status = 'done', completed_order = 2 WHERE run_id = 'flow-add-base' AND id = 'an-2';
		UPDATE flow_runs SET status = 'completed', current_wave = 2, finished_at = ? WHERE id = 'flow-add-base';`,
		env.clock.Now().Unix(),
	); err != nil {
		t.Fatalf("mark base completed: %v", err)
	}

	// 2. Happy path with start omitted (defaults to true) -> 201 and async execution completes an-3.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows/flow-add-base/nodes", map[string]any{
		"nodes": []map[string]any{
			{"id": "an-3", "kind": "exec", "title": "Step 3", "prompt_spec": "cmd-n3", "depends_on": []string{"an-2"}},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("POST /nodes default start=true status=%d want 201 body=%s", st, string(raw))
	}
	var addedDefaultStart flowRunJSON
	if err := json.Unmarshal(raw, &addedDefaultStart); err != nil {
		t.Fatalf("decode default start response: %v", err)
	}
	if addedDefaultStart.TotalWaves != 3 || len(addedDefaultStart.Nodes) != 3 {
		t.Fatalf("unexpected graph after default start add: %+v", addedDefaultStart)
	}
	select {
	case <-be.doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("default start=true did not execute newly added node an-3")
	}

	// Wait for flow-add-base to settle to completed via EventBus.
	deadline := time.Now().Add(5 * time.Second)
	for {
		rv, gerr := env.flowEng.GetRun(context.Background(), "flow-add-base")
		if gerr != nil {
			t.Fatalf("GetRun: %v", gerr)
		}
		if rv.Status == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("flow-add-base status=%q, want completed", rv.Status)
		}
		sub := env.bus.Subscribe(8)
		select {
		case <-sub.C():
		case <-time.After(50 * time.Millisecond):
		}
		sub.Close()
	}

	// 3. Rejection paths: assert exact HTTP status, error code, and ZERO DB/exec side effects!
	nodesBefore, edgesBefore := countRunRows("flow-add-base")
	execsBefore := be.execCount.Load()

	// 3a. Unknown run -> 404 not_found.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows/no-such-run/nodes", map[string]any{
		"nodes": []map[string]any{{"id": "x1", "kind": "exec", "prompt_spec": "echo x"}},
	})
	if st != http.StatusNotFound {
		t.Fatalf("unknown run status=%d want 404 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "not_found")

	// 3b. Cycle -> 422 cycle_detected.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows/flow-add-base/nodes", map[string]any{
		"nodes": []map[string]any{
			{"id": "cyc-a", "kind": "exec", "prompt_spec": "echo a", "depends_on": []string{"cyc-b"}},
			{"id": "cyc-b", "kind": "exec", "prompt_spec": "echo b", "depends_on": []string{"cyc-a"}},
		},
	})
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("cycle status=%d want 422 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "cycle_detected")

	// 3c. Invalid repo_path -> 422 invalid_repo_path.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows/flow-add-base/nodes", map[string]any{
		"nodes": []map[string]any{
			{"id": "bad-repo", "kind": "exec", "repo_path": "/etc", "prompt_spec": "echo bad"},
		},
	})
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("invalid repo_path status=%d want 422 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "invalid_repo_path")

	// 3d. Unknown project_id -> 422 unknown_project.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows/flow-add-base/nodes", map[string]any{
		"nodes": []map[string]any{
			{"id": "bad-proj", "kind": "exec", "project_id": "nonexistent", "prompt_spec": "echo bad"},
		},
	})
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("unknown project_id status=%d want 422 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "unknown_project")

	// 3e. Empty nodes -> 422 invalid_node_spec.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows/flow-add-base/nodes", map[string]any{
		"nodes": []map[string]any{},
	})
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("empty nodes status=%d want 422 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "invalid_node_spec")

	// 3f. Draining -> 503 draining (default start=true).
	env.server.SetDraining(true)
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows/flow-add-base/nodes", map[string]any{
		"nodes": []map[string]any{
			{"id": "drain-n", "kind": "exec", "prompt_spec": "echo drain"},
		},
	})
	env.server.SetDraining(false)
	if st != http.StatusServiceUnavailable {
		t.Fatalf("draining status=%d want 503 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "draining")

	nodesAfter, edgesAfter := countRunRows("flow-add-base")
	if nodesAfter != nodesBefore || edgesAfter != edgesBefore || be.execCount.Load() != execsBefore {
		t.Fatalf("rejected requests caused side effects: nodes %d->%d edges %d->%d execs %d->%d",
			nodesBefore, nodesAfter, edgesBefore, edgesAfter, execsBefore, be.execCount.Load())
	}

	// 3g. Cancelled run -> 409 invalid_node_state and 0 rows added.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows", map[string]any{
		"id":    "flow-add-canceled",
		"title": "Cancelled Target",
		"nodes": []map[string]any{{"id": "cn-1", "kind": "exec", "prompt_spec": "echo c"}},
	})
	if st != http.StatusCreated {
		t.Fatalf("create cancel target status=%d body=%s", st, string(raw))
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows/flow-add-canceled/cancel", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("cancel target status=%d body=%s", st, string(raw))
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows/flow-add-canceled/nodes", map[string]any{
		"nodes": []map[string]any{{"id": "cn-2", "kind": "exec", "prompt_spec": "echo c2"}},
	})
	if st != http.StatusConflict {
		t.Fatalf("cancelled run add status=%d want 409 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "invalid_node_state")
	cNodes, cEdges := countRunRows("flow-add-canceled")
	if cNodes != 1 || cEdges != 0 {
		t.Fatalf("cancelled run mutated on rejection: nodes=%d edges=%d, want 1 0", cNodes, cEdges)
	}
}

func TestGetFlowNodeDetailAndCrossRunIDOR(t *testing.T) {
	env := newTestEnv(t, envConfig{})
	ctx := context.Background()
	nowUnix := env.clock.Now().Unix()

	st, raw := env.doJSON(http.MethodPost, "/api/v1/flows", map[string]any{
		"id":                 "flow-detail-a",
		"primary_project_id": "pf",
		"title":              "Detail Run A",
		"nodes": []map[string]any{
			{"id": "det-up", "kind": "agent", "title": "Upstream Plan", "prompt_spec": "plan"},
			{
				"id":          "det-mid",
				"kind":        "exec",
				"title":       "Middle Exec",
				"prompt_spec": "run tests",
				"argv":        []string{"curl", "--token=ghp_1234567890abcdefghij123456"},
				"env":         map[string]string{"CI": "true", "API_SECRET": "mid-secret-val"},
				"depends_on":  []string{"det-up"},
			},
			{"id": "det-down", "kind": "exec", "title": "Downstream Ship", "prompt_spec": "ship", "depends_on": []string{"det-mid"}},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create flow-detail-a status=%d body=%s", st, string(raw))
	}

	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows", map[string]any{
		"id":                 "flow-detail-b",
		"primary_project_id": "df",
		"title":              "Detail Run B",
		"nodes": []map[string]any{
			{"id": "det-other", "kind": "exec", "title": "Other Run Node", "prompt_spec": "echo b"},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create flow-detail-b status=%d body=%s", st, string(raw))
	}

	explicitSID := "ws-det-mid-explicit"
	fallbackSID := "flow:flow-detail-a:det-mid"
	repairSID := "flow:flow-detail-a:det-mid-repair"
	for _, srec := range []db.SessionRecord{
		{
			ID: explicitSID, Title: "Explicit Worker Session", Source: "flow", TaskKind: "feature", Mode: "act",
			WorktreePath: env.repoPF, RoleID: "implementer", EngineID: "eng-a", ModelID: "model-a", Effort: "high",
			BehaviorProfileID: "default-prof", AttentionState: "idle", UpdatedAt: nowUnix + 5,
		},
		{
			ID: fallbackSID, Title: "Fallback Exec Session", Source: "flow", TaskKind: "ops", Mode: "act",
			WorktreePath: env.repoPF, RoleID: "implementer", EngineID: "eng-b", ModelID: "model-b", Effort: "low",
			BehaviorProfileID: "default-prof", AttentionState: "running", UpdatedAt: nowUnix + 2,
		},
		{
			ID: repairSID, Title: "Repair Session", Source: "flow", TaskKind: "bugfix", Mode: "act",
			WorktreePath: env.repoPF, RoleID: "implementer", EngineID: "eng-a", ModelID: "model-a",
			BehaviorProfileID: "default-prof", AttentionState: "idle", UpdatedAt: nowUnix + 3,
		},
	} {
		if err := env.store.InsertSession(ctx, srec); err != nil {
			t.Fatalf("InsertSession(%s): %v", srec.ID, err)
		}
	}
	if _, err := env.store.Writer().Exec(
		`UPDATE sessions SET turn_count = 3, context_usage_pct = 42 WHERE id = ?;`, explicitSID,
	); err != nil {
		t.Fatalf("update explicit session metrics: %v", err)
	}

	if _, err := env.store.Writer().Exec(`
		UPDATE flow_nodes
		SET worker_session_id = ?,
		    status = 'done',
		    completed_order = 1,
		    error_summary = 'warn https://alice:topsecretpw@git.example.com/org/repo',
		    review_verdict_json = '{"verdict":"pass"}'
		WHERE run_id = 'flow-detail-a' AND id = 'det-mid';`,
		explicitSID,
	); err != nil {
		t.Fatalf("update det-mid node: %v", err)
	}
	if _, err := env.store.Writer().Exec(`
		INSERT INTO flow_node_meta(run_id, node_id, started_at, finished_at, exit_code, output_excerpt, git_branch)
		VALUES ('flow-detail-a', 'det-mid', ?, ?, 0, 'Header Bearer leak-excerpt-token ok', 'ace/flow-detail-a-det-mid')
		ON CONFLICT(run_id, node_id) DO UPDATE SET
			started_at = excluded.started_at,
			finished_at = excluded.finished_at,
			exit_code = excluded.exit_code,
			output_excerpt = excluded.output_excerpt,
			git_branch = excluded.git_branch;`,
		nowUnix-40, nowUnix-10,
	); err != nil {
		t.Fatalf("seed det-mid meta: %v", err)
	}

	secretPayload := `{"raw_secret":"never-expose-payload-json"}`
	var allSeqs []int64
	for i := 1; i <= 20; i++ {
		sid := explicitSID
		if i%3 == 0 {
			sid = repairSID
		}
		summary := fmt.Sprintf("event-%02d ok", i)
		if i == 19 {
			summary = "auth Authorization: Bearer leak-event-token-19"
		}
		if i == 20 {
			summary = "clone https://bob:leak-pass-20@host.example/repo"
		}
		seq, err := env.store.InsertEvent(ctx, db.EventRecord{
			SessionID: sid, TurnSeq: i, Layer: 1, Kind: "tool_result",
			SummaryText: summary, PayloadJSON: &secretPayload, CreatedAt: nowUnix + int64(i),
		})
		if err != nil {
			t.Fatalf("InsertEvent %d: %v", i, err)
		}
		allSeqs = append(allSeqs, seq)
	}

	if err := env.store.UpsertCheckpoint(ctx, db.CheckpointRecord{
		SessionID: explicitSID, TurnSeq: 1, UserPromptRaw: "turn 1",
		ChangedFilesText: "a.go\nb.go, a.go\r\n  c.go ", VerificationStatus: "passed", CreatedAt: nowUnix + 1,
	}); err != nil {
		t.Fatalf("UpsertCheckpoint 1: %v", err)
	}
	if err := env.store.UpsertCheckpoint(ctx, db.CheckpointRecord{
		SessionID: repairSID, TurnSeq: 2, UserPromptRaw: "turn 2",
		ChangedFilesText: "b.go, d.go\n e.go ", VerificationStatus: "passed", CreatedAt: nowUnix + 2,
	}); err != nil {
		t.Fatalf("UpsertCheckpoint 2: %v", err)
	}

	st, raw = env.doJSON(http.MethodGet, "/api/v1/flows/flow-detail-a/nodes/det-mid", nil)
	if st != http.StatusOK {
		t.Fatalf("GET node detail status=%d body=%s", st, string(raw))
	}
	rawStr := string(raw)
	for _, forbidden := range []string{
		`"payload_json"`, "never-expose-payload-json", "leak-event-token-19", "leak-pass-20",
		"leak-excerpt-token", "topsecretpw", "mid-secret-val", "ghp_1234567890abcdefghij123456",
	} {
		if strings.Contains(rawStr, forbidden) {
			t.Fatalf("node detail leaked forbidden token %q in body=%s", forbidden, rawStr)
		}
	}

	var detail flowNodeDetailResponse
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.Node.ID != "det-mid" || detail.Node.RunID != "flow-detail-a" ||
		detail.Node.StartedAt == nil || *detail.Node.StartedAt != nowUnix-40 ||
		detail.Node.FinishedAt == nil || *detail.Node.FinishedAt != nowUnix-10 ||
		detail.Node.ExitCode == nil || *detail.Node.ExitCode != 0 ||
		detail.Node.ReviewVerdictJSON != `{"verdict":"pass"}` {
		t.Fatalf("unexpected detail.Node: %+v", detail.Node)
	}
	if detail.Run.ID != "flow-detail-a" || detail.Run.Title != "Detail Run A" || detail.Run.TotalWaves != 3 {
		t.Fatalf("unexpected detail.Run: %+v", detail.Run)
	}
	if len(detail.UpstreamNodes) != 1 || detail.UpstreamNodes[0].ID != "det-up" || detail.UpstreamNodes[0].WaveIndex != 1 {
		t.Fatalf("unexpected upstream_nodes: %+v", detail.UpstreamNodes)
	}
	if len(detail.DownstreamNodes) != 1 || detail.DownstreamNodes[0].ID != "det-down" || detail.DownstreamNodes[0].WaveIndex != 3 {
		t.Fatalf("unexpected downstream_nodes: %+v", detail.DownstreamNodes)
	}
	if detail.WorkerSession == nil || detail.WorkerSession.ID != explicitSID ||
		detail.WorkerSession.Title != "Explicit Worker Session" ||
		detail.WorkerSession.EngineID != "eng-a" || detail.WorkerSession.ModelID != "model-a" ||
		detail.WorkerSession.Effort != "high" || detail.WorkerSession.TurnCount != 3 ||
		detail.WorkerSession.ContextUsagePct != 42 {
		t.Fatalf("unexpected worker_session: %+v", detail.WorkerSession)
	}
	if len(detail.RecentEvents) != 15 {
		t.Fatalf("len(recent_events) = %d, want 15", len(detail.RecentEvents))
	}
	wantSeqs := allSeqs[5:]
	for i, ev := range detail.RecentEvents {
		if ev.Seq != wantSeqs[i] {
			t.Fatalf("recent_events[%d].Seq = %d, want %d (chronological ASC)", i, ev.Seq, wantSeqs[i])
		}
	}
	if !strings.Contains(detail.RecentEvents[13].SummaryText, "Bearer [REDACTED]") ||
		!strings.Contains(detail.RecentEvents[14].SummaryText, "://[REDACTED]@host.example/repo") {
		t.Fatalf("expected scrubbed summaries on last two events, got %q and %q",
			detail.RecentEvents[13].SummaryText, detail.RecentEvents[14].SummaryText)
	}
	if !slices.Equal(detail.ChangedFiles, []string{"a.go", "b.go", "c.go", "d.go", "e.go"}) {
		t.Fatalf("changed_files = %v, want [a.go b.go c.go d.go e.go]", detail.ChangedFiles)
	}
	if detail.GitBranch != "ace/flow-detail-a-det-mid" {
		t.Fatalf("git_branch = %q, want ace/flow-detail-a-det-mid", detail.GitBranch)
	}

	// Node without sessions/events/checkpoints returns non-nil [] arrays and omits worker_session.
	st, raw = env.doJSON(http.MethodGet, "/api/v1/flows/flow-detail-a/nodes/det-up", nil)
	if st != http.StatusOK {
		t.Fatalf("GET det-up detail status=%d body=%s", st, string(raw))
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		t.Fatalf("decode raw det-up: %v", err)
	}
	if _, hasWS := rawMap["worker_session"]; hasWS {
		t.Fatalf("expected worker_session omitted when no session exists, got %s", string(raw))
	}
	for _, key := range []string{"upstream_nodes", "recent_events", "changed_files"} {
		if string(rawMap[key]) != "[]" {
			t.Fatalf("expected %s to marshal as [], got %s", key, string(rawMap[key]))
		}
	}

	// Cross-run IDOR (det-other belongs to flow-detail-b, NOT flow-detail-a) -> 404 not_found.
	st, raw = env.doJSON(http.MethodGet, "/api/v1/flows/flow-detail-a/nodes/det-other", nil)
	if st != http.StatusNotFound {
		t.Fatalf("cross-run IDOR status=%d want 404 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "not_found")

	// Unknown node & unknown run -> 404 not_found.
	st, raw = env.doJSON(http.MethodGet, "/api/v1/flows/flow-detail-a/nodes/no-such-node", nil)
	if st != http.StatusNotFound {
		t.Fatalf("unknown node status=%d want 404 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "not_found")

	st, raw = env.doJSON(http.MethodGet, "/api/v1/flows/no-such-run/nodes/det-mid", nil)
	if st != http.StatusNotFound {
		t.Fatalf("unknown run status=%d want 404 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "not_found")
}

func TestFlowBoundaryRedactionAndLeanIncludeGraph(t *testing.T) {
	env := newTestEnv(t, envConfig{})
	nowUnix := env.clock.Now().Unix()

	st, raw := env.doJSON(http.MethodPost, "/api/v1/flows", map[string]any{
		"id":                 "flow-redact",
		"primary_project_id": "pf",
		"title":              "Boundary Redaction Run",
		"nodes": []map[string]any{
			{
				"id":          "red-n1",
				"kind":        "exec",
				"title":       "Secret Exec",
				"prompt_spec": "deploy --token=prompt-secret-111 with Bearer prompt-bearer-222",
				"argv": []string{
					"mytool",
					"--token=secret-eq-val",
					"--password=my secret phrase",
					"--SECRET=multi word secret",
					"--api-key", "secret-space-val",
					"https://bob:hunter2@repo.internal/a",
					"Bearer bearer-secret-123",
					"sk-1234567890abcdef",
				},
				"env": map[string]string{
					"CI":           "1",
					"TERM":         "xterm-256color",
					"LANG":         "C.UTF-8",
					"LC_ALL":       "C.UTF-8",
					"TZ":           "UTC",
					"GOFLAGS":      "-mod=readonly",
					"NO_COLOR":     "1",
					"SECRET_KEY":   "do-not-leak",
					"DATABASE_URL": "postgres://u:p@db",
					"CUSTOM_VAR":   "private-value",
				},
			},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create flow-redact status=%d body=%s", st, string(raw))
	}

	if _, err := env.store.Writer().Exec(`
		UPDATE flow_nodes
		SET status = 'failed',
		    error_summary = 'cmd failed --password=pw-secret-789',
		    review_verdict_json = '{"verdict":"fail","detail":"Authorization: Bearer verdict-bearer-333 sk-verdict1234567890"}'
		WHERE run_id = 'flow-redact' AND id = 'red-n1';`); err != nil {
		t.Fatalf("update red-n1: %v", err)
	}
	if _, err := env.store.Writer().Exec(`
		INSERT INTO flow_node_meta(run_id, node_id, started_at, finished_at, exit_code, output_excerpt, git_branch)
		VALUES ('flow-redact', 'red-n1', ?, ?, 2, 'failed with Bearer out-secret-456 and ghp_123456789012345678901234', 'ace/flow-redact-red-n1')
		ON CONFLICT(run_id, node_id) DO UPDATE SET
			started_at = excluded.started_at,
			finished_at = excluded.finished_at,
			exit_code = excluded.exit_code,
			output_excerpt = excluded.output_excerpt,
			git_branch = excluded.git_branch;`,
		nowUnix-50, nowUnix-20,
	); err != nil {
		t.Fatalf("seed red-n1 meta: %v", err)
	}

	forbiddenSecrets := []string{
		"do-not-leak", "postgres://u:p@db", "private-value",
		"secret-eq-val", "my secret phrase", "secret phrase", "multi word secret",
		"secret-space-val", "hunter2",
		"bearer-secret-123", "sk-1234567890abcdef",
		"out-secret-456", "ghp_123456789012345678901234", "pw-secret-789",
		"prompt-secret-111", "prompt-bearer-222",
		"verdict-bearer-333", "sk-verdict1234567890",
	}

	assertRedactedNode := func(label string, rawBody []byte, n flowNodeJSON) {
		t.Helper()
		bodyStr := string(rawBody)
		for _, sec := range forbiddenSecrets {
			if strings.Contains(bodyStr, sec) {
				t.Fatalf("%s leaked secret %q in body=%s", label, sec, bodyStr)
			}
		}
		wantEnv := map[string]string{
			"CI":           "1",
			"TERM":         "xterm-256color",
			"LANG":         "C.UTF-8",
			"LC_ALL":       "C.UTF-8",
			"TZ":           "UTC",
			"GOFLAGS":      "-mod=readonly",
			"NO_COLOR":     "1",
			"SECRET_KEY":   "[REDACTED]",
			"DATABASE_URL": "[REDACTED]",
			"CUSTOM_VAR":   "[REDACTED]",
		}
		if len(n.Env) != len(wantEnv) {
			t.Fatalf("%s env len=%d, want %d: %+v", label, len(n.Env), len(wantEnv), n.Env)
		}
		for k, wantV := range wantEnv {
			if n.Env[k] != wantV {
				t.Fatalf("%s env[%q] = %q, want %q", label, k, n.Env[k], wantV)
			}
		}
		wantArgv := []string{
			"mytool",
			"--token=[REDACTED]",
			"--password=[REDACTED]",
			"--SECRET=[REDACTED]",
			"--api-key", "[REDACTED]",
			"https://[REDACTED]@repo.internal/a",
			"Bearer [REDACTED]",
			"[REDACTED]",
		}
		if !slices.Equal(n.Argv, wantArgv) {
			t.Fatalf("%s argv = %#v, want %#v", label, n.Argv, wantArgv)
		}
		if n.PromptSpec != "deploy --token=[REDACTED] with Bearer [REDACTED]" {
			t.Fatalf("%s prompt_spec = %q", label, n.PromptSpec)
		}
		if n.OutputExcerpt != "failed with Bearer [REDACTED] and [REDACTED]" {
			t.Fatalf("%s output_excerpt = %q", label, n.OutputExcerpt)
		}
		if n.ErrorSummary != "cmd failed --password=[REDACTED]" {
			t.Fatalf("%s error_summary = %q", label, n.ErrorSummary)
		}
		wantVerdict := `{"verdict":"fail","detail":"Authorization: Bearer [REDACTED] [REDACTED]"}`
		if n.StartedAt == nil || *n.StartedAt != nowUnix-50 || n.FinishedAt == nil || *n.FinishedAt != nowUnix-20 ||
			n.ExitCode == nil || *n.ExitCode != 2 || n.GitBranch != "ace/flow-redact-red-n1" || n.ReviewVerdictJSON != wantVerdict {
			t.Fatalf("%s telemetry mismatch: %+v", label, n)
		}
	}

	// 1. Check GET /api/v1/flows/{run_id}.
	st, raw = env.doJSON(http.MethodGet, "/api/v1/flows/flow-redact", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /flows/flow-redact status=%d body=%s", st, string(raw))
	}
	var runResp flowRunJSON
	if err := json.Unmarshal(raw, &runResp); err != nil {
		t.Fatalf("decode runResp: %v", err)
	}
	if len(runResp.Nodes) != 1 {
		t.Fatalf("expected 1 node, got %d", len(runResp.Nodes))
	}
	assertRedactedNode("GET /flows/{run_id}", raw, runResp.Nodes[0])

	// 2. Check GET /api/v1/flows/{run_id}/nodes/{node_id}.
	st, raw = env.doJSON(http.MethodGet, "/api/v1/flows/flow-redact/nodes/red-n1", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /flows/flow-redact/nodes/red-n1 status=%d body=%s", st, string(raw))
	}
	var detailResp flowNodeDetailResponse
	if err := json.Unmarshal(raw, &detailResp); err != nil {
		t.Fatalf("decode detailResp: %v", err)
	}
	assertRedactedNode("GET /flows/{run_id}/nodes/{node_id}", raw, detailResp.Node)

	// Verify toFlowNodeJSON does NOT mutate underlying NodeView.Env or NodeView.Argv maps/slices.
	rawRV, err := env.flowEng.GetRun(context.Background(), "flow-redact")
	if err != nil {
		t.Fatalf("flowEng.GetRun: %v", err)
	}
	redactedCopy := toFlowNodeJSON(rawRV.Nodes[0])
	if redactedCopy.Env["SECRET_KEY"] != "[REDACTED]" {
		t.Fatalf("expected redacted copy SECRET_KEY=[REDACTED], got %q", redactedCopy.Env["SECRET_KEY"])
	}
	if rawRV.Nodes[0].Env["SECRET_KEY"] != "do-not-leak" {
		t.Fatalf("toFlowNodeJSON mutated underlying Env map: got %q", rawRV.Nodes[0].Env["SECRET_KEY"])
	}
	if rawRV.Nodes[0].Argv[1] != "--token=secret-eq-val" || rawRV.Nodes[0].Argv[2] != "--password=my secret phrase" {
		t.Fatalf("toFlowNodeJSON mutated underlying Argv slice: got %#v", rawRV.Nodes[0].Argv)
	}

	// 3. Lean GET /api/v1/flows?include_graph=true: includes scalar telemetry, omits heavy/secret fields, scrubs error_summary and prompt_spec.
	st, raw = env.doJSON(http.MethodGet, "/api/v1/flows?include_graph=true", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /flows?include_graph=true status=%d body=%s", st, string(raw))
	}
	for _, sec := range []string{"pw-secret-789", "prompt-secret-111", "prompt-bearer-222"} {
		if strings.Contains(string(raw), sec) {
			t.Fatalf("include_graph=true leaked unscrubbed secret %q: %s", sec, string(raw))
		}
	}
	var leanRaw struct {
		Flows []struct {
			ID    string                       `json:"id"`
			Nodes []map[string]json.RawMessage `json:"nodes"`
		} `json:"flows"`
	}
	if err := json.Unmarshal(raw, &leanRaw); err != nil {
		t.Fatalf("decode lean raw: %v", err)
	}
	if len(leanRaw.Flows) != 1 || len(leanRaw.Flows[0].Nodes) != 1 {
		t.Fatalf("unexpected lean graph count: %+v", leanRaw)
	}
	nRaw := leanRaw.Flows[0].Nodes[0]
	for _, omitted := range []string{"output_excerpt", "argv", "env", "review_verdict_json"} {
		if _, exists := nRaw[omitted]; exists {
			t.Fatalf("include_graph=true MUST omit %q, got %s", omitted, string(raw))
		}
	}
	for _, required := range []string{"started_at", "finished_at", "exit_code", "git_branch"} {
		if _, exists := nRaw[required]; !exists {
			t.Fatalf("include_graph=true MUST include %q, got %s", required, string(raw))
		}
	}
	var leanTyped struct {
		Flows []flowRunJSON `json:"flows"`
	}
	if err := json.Unmarshal(raw, &leanTyped); err != nil {
		t.Fatalf("decode lean typed: %v", err)
	}
	ln := leanTyped.Flows[0].Nodes[0]
	if ln.StartedAt == nil || *ln.StartedAt != nowUnix-50 || ln.FinishedAt == nil || *ln.FinishedAt != nowUnix-20 ||
		ln.ExitCode == nil || *ln.ExitCode != 2 || ln.GitBranch != "ace/flow-redact-red-n1" ||
		ln.ErrorSummary != "cmd failed --password=[REDACTED]" ||
		ln.PromptSpec != "deploy --token=[REDACTED] with Bearer [REDACTED]" {
		t.Fatalf("unexpected lean node fields: %+v", ln)
	}

	// 4. Verify SeedFixture populates flow_node_meta telemetry visible on Inspector detail & lean include_graph.
	if err := SeedFixture(context.Background(), env.server); err != nil {
		t.Fatalf("SeedFixture: %v", err)
	}
	st, raw = env.doJSON(http.MethodGet, "/api/v1/flows/fix-flow-01/nodes/test", nil)
	if st != http.StatusOK {
		t.Fatalf("GET fixture test node detail status=%d body=%s", st, string(raw))
	}
	var fixDetail flowNodeDetailResponse
	if err := json.Unmarshal(raw, &fixDetail); err != nil {
		t.Fatalf("decode fixture detail: %v", err)
	}
	if fixDetail.Node.StartedAt == nil || fixDetail.Node.FinishedAt == nil ||
		fixDetail.Node.ExitCode == nil || *fixDetail.Node.ExitCode != 1 ||
		fixDetail.Node.OutputExcerpt == "" || fixDetail.GitBranch == "" {
		t.Fatalf("fixture flow_node_meta telemetry missing on fix-flow-01/test: %+v", fixDetail)
	}
}

func TestListFlowsIncludeGraphNilFlowEngine(t *testing.T) {
	tmp := t.TempDir()
	_, _, dataDir, runDir := isolateXDG(t, tmp, false)
	clock := config.NewFakeClock(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))
	nowUnix := clock.Now().Unix()

	store, err := db.Open(context.Background(), filepath.Join(dataDir, "db", "core.db"), nil, db.WithClock(clock))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})

	var metaTables int
	if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'flow_node_meta';`).Scan(&metaTables); err != nil {
		t.Fatalf("query sqlite_master: %v", err)
	}
	if metaTables != 0 {
		t.Fatalf("expected flow_node_meta absent when FlowEngine is nil, got %d", metaTables)
	}

	srv, err := New(Options{
		Bundle: config.Bundle{
			Daemon: config.DaemonConfig{
				DataDir:    dataDir,
				RuntimeDir: runDir,
			},
		},
		Store: store,
		Bus:   notify.NewEventBus(16),
		Clock: clock,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		if serr := srv.Shutdown(context.Background()); serr != nil && !errors.Is(serr, context.Canceled) {
			t.Errorf("srv.Shutdown: %v", serr)
		}
	})

	repoDir := filepath.Join(tmp, "repo-pf")
	wtDir := filepath.Join(dataDir, "worktrees", "pf", "wt-nil-1")
	if _, err := store.Writer().Exec(
		`INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, created_at) VALUES ('pf', 'PF', 'app', 'ProjPF', ?, '[]', 'aqua', ?);`,
		repoDir, nowUnix,
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if err := store.InsertSession(context.Background(), db.SessionRecord{
		ID: "sess-nil-flow", Title: "Nil Flow Worker", Source: "flow", TaskKind: "feature", Mode: "act",
		WorktreePath: wtDir, RoleID: "implementer", EngineID: "eng-a", ModelID: "model-a",
		BehaviorProfileID: "default-prof", AttentionState: "idle", UpdatedAt: nowUnix,
	}); err != nil {
		t.Fatalf("InsertSession: %v", err)
	}
	if _, err := store.Writer().Exec(`
		INSERT INTO flow_runs(id, primary_project_id, origin_session_id, title, current_wave, total_waves, status, created_at, finished_at)
		VALUES ('flow-nil-eng', 'pf', 'sess-nil-flow', 'Nil Engine Run', 1, 2, 'running', ?, NULL);`,
		nowUnix-30,
	); err != nil {
		t.Fatalf("insert flow_runs: %v", err)
	}
	if _, err := store.Writer().Exec(`
		INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, repo_path, worktree_path, lock_class, resource_lock, title, prompt_spec, worker_session_id, status, resolution_state, consecutive_gate_failures, completed_order, error_summary, updated_at)
		VALUES
			('n-nil-1', 'flow-nil-eng', 1, 'agent', 'pf', ?, ?, 'light', 'lock-a', 'Node One', 'run --token=nil-prompt-tok ok', 'sess-nil-flow', 'failed', 'unresolved', 2, 1, 'auth https://u:nil-err-pass@git.example/r', ?),
			('n-nil-2', 'flow-nil-eng', 2, 'exec', NULL, NULL, NULL, 'heavy', NULL, 'Node Two', 'Authorization: Bearer nil-bearer-2', NULL, 'queued', 'unresolved', 0, NULL, NULL, ?);`,
		repoDir, wtDir, nowUnix-10, nowUnix-5,
	); err != nil {
		t.Fatalf("insert flow_nodes: %v", err)
	}
	if _, err := store.Writer().Exec(`INSERT INTO flow_edges(run_id, from_node_id, to_node_id) VALUES ('flow-nil-eng', 'n-nil-1', 'n-nil-2');`); err != nil {
		t.Fatalf("insert flow_edges: %v", err)
	}

	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1/api/v1/flows?include_graph=true", nil)
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	rec := &responseRecorderStub{header: http.Header{}}
	srv.Handler().ServeHTTP(rec, req)
	if rec.status != http.StatusOK {
		t.Fatalf("GET /api/v1/flows?include_graph=true with s.flow==nil status=%d body=%s", rec.status, rec.body.String())
	}
	bodyStr := rec.body.String()
	for _, secret := range []string{"nil-prompt-tok", "nil-err-pass", "nil-bearer-2"} {
		if strings.Contains(bodyStr, secret) {
			t.Fatalf("s.flow==nil include_graph leaked secret %q in body=%s", secret, bodyStr)
		}
	}

	var resp struct {
		Flows []flowRunJSON `json:"flows"`
	}
	if err := json.Unmarshal(rec.body.Bytes(), &resp); err != nil {
		t.Fatalf("decode flows response: %v", err)
	}
	if len(resp.Flows) != 1 || resp.Flows[0].ID != "flow-nil-eng" || len(resp.Flows[0].Nodes) != 2 || len(resp.Flows[0].Edges) != 1 {
		t.Fatalf("unexpected flows payload: %+v", resp.Flows)
	}
	n1 := resp.Flows[0].Nodes[0]
	if n1.ID != "n-nil-1" || n1.RunID != "flow-nil-eng" || n1.WaveIndex != 1 || n1.Kind != "agent" ||
		n1.ProjectID == nil || *n1.ProjectID != "pf" || n1.RepoPath != repoDir || n1.WorktreePath != wtDir ||
		n1.LockClass != "light" || n1.Backend != "" || n1.ResourceLock != "lock-a" || n1.Title != "Node One" ||
		n1.PromptSpec != "run --token=[REDACTED] ok" || n1.WorkerSessionID == nil || *n1.WorkerSessionID != "sess-nil-flow" ||
		n1.Status != "failed" || n1.ResolutionState != "unresolved" || n1.ConsecutiveGateFailures != 2 ||
		n1.CompletedOrder == nil || *n1.CompletedOrder != 1 ||
		n1.ErrorSummary != "auth https://[REDACTED]@git.example/r" || n1.UpdatedAt != nowUnix-10 ||
		n1.StartedAt != nil || n1.FinishedAt != nil || n1.ExitCode != nil || n1.GitBranch != "" {
		t.Fatalf("unexpected n1 column parity: %+v", n1)
	}
	n2 := resp.Flows[0].Nodes[1]
	if n2.ID != "n-nil-2" || n2.WaveIndex != 2 || n2.Kind != "exec" || n2.ProjectID != nil ||
		n2.RepoPath != "" || n2.WorktreePath != "" || n2.LockClass != "heavy" || n2.Backend != "" ||
		n2.ResourceLock != "" || n2.PromptSpec != "Authorization: Bearer [REDACTED]" ||
		n2.WorkerSessionID != nil || n2.CompletedOrder != nil || n2.ErrorSummary != "" ||
		n2.StartedAt != nil || n2.FinishedAt != nil || n2.ExitCode != nil || n2.GitBranch != "" {
		t.Fatalf("unexpected n2 column parity: %+v", n2)
	}
	if resp.Flows[0].Edges[0] != (flowEdgeJSON{From: "n-nil-1", To: "n-nil-2"}) {
		t.Fatalf("unexpected edges: %+v", resp.Flows[0].Edges)
	}
}

func TestFlowSteerRetryDrainingAndCleanupCustomGitBranch(t *testing.T) {
	be := &controllableFlowExecBackend{
		failCmd: map[string]bool{"step-drain-fail": true},
	}
	env := newTestEnv(t, envConfig{withFlowBackend: be})

	// 1. POST /api/v1/flows/{run_id}/nodes/{node_id}/steer {"action":"retry"} returns 503 draining when draining.
	st, raw := env.doJSON(http.MethodPost, "/api/v1/flows", map[string]any{
		"id":                 "flow-drain-retry",
		"primary_project_id": "pf",
		"title":              "Draining Retry Guard",
		"nodes": []map[string]any{
			{"id": "dr-1", "kind": "exec", "title": "Fail Step", "prompt_spec": "step-drain-fail"},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create flow-drain-retry status=%d body=%s", st, string(raw))
	}
	if _, err := env.flowEng.ExecuteRun(context.Background(), "flow-drain-retry"); err == nil {
		t.Fatal("expected initial ExecuteRun to fail on dr-1")
	}
	execsBefore := be.execCount.Load()
	if execsBefore != 1 {
		t.Fatalf("execCount after initial fail = %d, want 1", execsBefore)
	}

	env.server.SetDraining(true)
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows/flow-drain-retry/nodes/dr-1/steer", map[string]any{
		"action": "retry",
	})
	env.server.SetDraining(false)
	if st != http.StatusServiceUnavailable {
		t.Fatalf("draining retry status=%d, want 503 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "draining")
	if got := be.execCount.Load(); got != execsBefore {
		t.Fatalf("draining retry executed backend %d times, want 0 additional executions", got-execsBefore)
	}
	var drStatus string
	if err := env.store.Reader().QueryRow(`SELECT status FROM flow_nodes WHERE run_id = 'flow-drain-retry' AND id = 'dr-1';`).Scan(&drStatus); err != nil {
		t.Fatalf("query dr-1 status: %v", err)
	}
	if drStatus != "failed" {
		t.Fatalf("dr-1 status after draining retry rejection = %q, want failed", drStatus)
	}

	// 2. cleanupFlowNodeWorktrees prefers nv.GitBranch and falls back to ace/flow-<run>-<node>.
	wtCustom := filepath.Join(env.server.worktreesRoot(), "pf", "custom-wt-p24")
	wtFallback := filepath.Join(env.server.worktreesRoot(), "pf", "fallback-wt-p24")
	if err := os.MkdirAll(filepath.Dir(wtCustom), 0o755); err != nil {
		t.Fatalf("mkdir worktrees dir: %v", err)
	}
	addWT := func(branch, wtPath string) {
		t.Helper()
		cmd := exec.Command("git", "worktree", "add", "-b", branch, wtPath, "HEAD")
		cmd.Dir = env.repoPF
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git worktree add %s (%s): %v\n%s", wtPath, branch, err, string(out))
		}
	}
	customBranch := "ace/custom-branch-p24"
	fallbackBranch := "ace/flow-flow-p24-branch-n-fallback"
	addWT(customBranch, wtCustom)
	addWT(fallbackBranch, wtFallback)

	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows", map[string]any{
		"id":                 "flow-p24-branch",
		"primary_project_id": "pf",
		"title":              "Custom GitBranch Cleanup",
		"nodes": []map[string]any{
			{"id": "n-custom", "kind": "agent", "title": "Custom Branch", "prompt_spec": "edit"},
			{"id": "n-fallback", "kind": "agent", "title": "Fallback Branch", "prompt_spec": "edit"},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create flow-p24-branch status=%d body=%s", st, string(raw))
	}
	if _, err := env.store.Writer().Exec(`UPDATE flow_nodes SET worktree_path = ? WHERE run_id = 'flow-p24-branch' AND id = 'n-custom';`, wtCustom); err != nil {
		t.Fatalf("set n-custom worktree: %v", err)
	}
	if _, err := env.store.Writer().Exec(`UPDATE flow_nodes SET worktree_path = ? WHERE run_id = 'flow-p24-branch' AND id = 'n-fallback';`, wtFallback); err != nil {
		t.Fatalf("set n-fallback worktree: %v", err)
	}
	if _, err := env.store.Writer().Exec(`
		INSERT INTO flow_node_meta(run_id, node_id, git_branch) VALUES
			('flow-p24-branch', 'n-custom', ?),
			('flow-p24-branch', 'n-fallback', '')
		ON CONFLICT(run_id, node_id) DO UPDATE SET git_branch = excluded.git_branch;`,
		customBranch,
	); err != nil {
		t.Fatalf("seed flow_node_meta git_branch: %v", err)
	}

	st, raw = env.doJSON(http.MethodDelete, "/api/v1/flows/flow-p24-branch", nil)
	if st != http.StatusOK {
		t.Fatalf("DELETE flow-p24-branch status=%d body=%s", st, string(raw))
	}
	for _, wt := range []string{wtCustom, wtFallback} {
		if _, err := os.Stat(wt); !os.IsNotExist(err) {
			t.Fatalf("expected worktree %s removed on delete, err=%v", wt, err)
		}
	}
	for _, br := range []string{customBranch, fallbackBranch} {
		check := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/"+br)
		check.Dir = env.repoPF
		if check.Run() == nil {
			t.Fatalf("expected branch %s removed on flow delete", br)
		}
	}
}

func TestStreamWSWarningFrameIsolatedFromPersistedEventStream(t *testing.T) {
	subReady := make(chan struct{}, 1)
	env := newTestEnv(t, envConfig{
		onStreamSubscribed: func() {
			select {
			case subReady <- struct{}{}:
			default:
			}
		},
	})
	ctx := context.Background()
	now := env.clock.Now().Unix()

	if err := env.store.InsertSession(ctx, db.SessionRecord{
		ID:                "s-ws-warn",
		Title:             "WS Warning Frame Isolation",
		Source:            "web",
		TaskKind:          "general",
		Mode:              "act",
		WorktreePath:      env.tmp,
		RoleID:            "implementer",
		EngineID:          "eng-a",
		ModelID:           "model-a",
		BehaviorProfileID: "default-prof",
		AttentionState:    "idle",
		UpdatedAt:         now,
	}); err != nil {
		t.Fatalf("InsertSession: %v", err)
	}

	// Persist seq 1 before WS connect so snapshot replay and live tail are both exercised.
	seq1, err := env.server.recordAndPublishEvent(ctx, db.EventRecord{
		SessionID:   "s-ws-warn",
		TurnSeq:     1,
		Layer:       1,
		Kind:        "user_message",
		SummaryText: "persisted-1",
		CreatedAt:   now,
	})
	if err != nil || seq1 != 1 {
		t.Fatalf("recordAndPublishEvent seq1 = (%d, %v), want (1, nil)", seq1, err)
	}

	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/api/v1/stream?after_seq=0"
	wsCtx, wsCancel := context.WithTimeout(ctx, 5*time.Second)
	defer wsCancel()
	conn, resp, err := websocket.Dial(wsCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	if resp != nil && resp.Body != nil {
		if cerr := resp.Body.Close(); cerr != nil {
			t.Fatalf("close ws upgrade body: %v", cerr)
		}
	}
	closed := false
	defer func() {
		if !closed {
			if cerr := conn.CloseNow(); cerr != nil {
				t.Logf("ws close cleanup: %v", cerr)
			}
		}
	}()

	select {
	case <-subReady:
	case <-wsCtx.Done():
		t.Fatal("timed out waiting for WS subscription ready")
	}

	// Publish persisted seq 2, an unnumbered ephemeral warning (seq 0), and persisted seq 3.
	seq2, err := env.server.recordAndPublishEvent(ctx, db.EventRecord{
		SessionID:   "s-ws-warn",
		TurnSeq:     1,
		Layer:       1,
		Kind:        "assistant_message",
		SummaryText: "persisted-2",
		CreatedAt:   now + 1,
	})
	if err != nil || seq2 != 2 {
		t.Fatalf("recordAndPublishEvent seq2 = (%d, %v), want (2, nil)", seq2, err)
	}

	env.bus.PublishEphemeral(notify.Event{
		Seq:       0,
		SessionID: "s-ws-warn",
		TurnSeq:   1,
		Layer:     2,
		Kind:      "warning",
		Summary:   "ephemeral runtime warning",
		Payload:   `{"code":"runtime_warning"}`,
		CreatedAt: now + 2,
	})

	seq3, err := env.server.recordAndPublishEvent(ctx, db.EventRecord{
		SessionID:   "s-ws-warn",
		TurnSeq:     2,
		Layer:       1,
		Kind:        "assistant_message",
		SummaryText: "persisted-3",
		CreatedAt:   now + 3,
	})
	if err != nil || seq3 != 3 {
		t.Fatalf("recordAndPublishEvent seq3 = (%d, %v), want (3, nil)", seq3, err)
	}

	var eventFrames []streamEventFrame
	var warningFrames []streamEventFrame
	for len(eventFrames)+len(warningFrames) < 4 {
		_, data, rerr := conn.Read(wsCtx)
		if rerr != nil {
			t.Fatalf("ws read frame %d: %v", len(eventFrames)+len(warningFrames), rerr)
		}
		var fr streamEventFrame
		if jerr := json.Unmarshal(data, &fr); jerr != nil {
			t.Fatalf("unmarshal ws frame %q: %v", string(data), jerr)
		}
		switch fr.Type {
		case "event":
			if fr.Seq == 0 {
				t.Fatalf("received forbidden type=event frame with seq=0: %+v", fr)
			}
			eventFrames = append(eventFrames, fr)
		case "warning":
			warningFrames = append(warningFrames, fr)
		default:
			t.Fatalf("unexpected ws frame type %q: %+v", fr.Type, fr)
		}
	}

	closed = true
	if cerr := conn.Close(websocket.StatusNormalClosure, "done"); cerr != nil {
		t.Fatalf("ws close: %v", cerr)
	}

	if len(warningFrames) != 1 {
		t.Fatalf("warning frame count = %d, want 1 (%+v)", len(warningFrames), warningFrames)
	}
	wf := warningFrames[0]
	if wf.Type != "warning" || wf.Seq != 0 || wf.Kind != "warning" || wf.SessionID != "s-ws-warn" ||
		wf.Summary != "ephemeral runtime warning" || wf.Payload != `{"code":"runtime_warning"}` {
		t.Fatalf("unexpected warning frame: %+v", wf)
	}

	if len(eventFrames) != 3 {
		t.Fatalf("event frame count = %d, want 3 (%+v)", len(eventFrames), eventFrames)
	}
	gotSeqs := []int64{eventFrames[0].Seq, eventFrames[1].Seq, eventFrames[2].Seq}
	wantSeqs := []int64{1, 2, 3}
	if !slices.Equal(gotSeqs, wantSeqs) {
		t.Fatalf("event sequences = %v, want exact gapless %v", gotSeqs, wantSeqs)
	}
	wantSummaries := []string{"persisted-1", "persisted-2", "persisted-3"}
	for i, wantSummary := range wantSummaries {
		if eventFrames[i].Summary != wantSummary {
			t.Fatalf("event[%d].Summary = %q, want %q", i, eventFrames[i].Summary, wantSummary)
		}
	}
}

func TestGetBlobStreamsLargeZstdAndSandboxedSVG(t *testing.T) {
	env := newTestEnv(t, envConfig{})

	type uploadResp struct {
		SHA256      string `json:"sha256"`
		MIMEType    string `json:"mime_type"`
		ByteSize    int64  `json:"byte_size"`
		Compression string `json:"compression"`
	}

	uploadBlob := func(contentType string, payload []byte) uploadResp {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/blobs", bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("new upload req (%s): %v", contentType, err)
		}
		req.Header.Set("Content-Type", contentType)
		resp, err := env.ts.Client().Do(req)
		if err != nil {
			t.Fatalf("do upload req (%s): %v", contentType, err)
		}
		raw, rerr := io.ReadAll(resp.Body)
		cerr := resp.Body.Close()
		if rerr != nil || cerr != nil {
			t.Fatalf("read/close upload (%s): rerr=%v cerr=%v", contentType, rerr, cerr)
		}
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("upload (%s) status=%d want 201 body=%s", contentType, resp.StatusCode, string(raw))
		}
		var out uploadResp
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode upload (%s): %v body=%s", contentType, err, string(raw))
		}
		if !blobs.IsBareSHA256Hex(out.SHA256) {
			t.Fatalf("upload (%s) invalid sha256 %q", contentType, out.SHA256)
		}
		return out
	}

	// 1. Large (>32 KiB) compressible text blob stored with zstd streams back byte-for-byte accurately.
	largePayload := bytes.Repeat([]byte("ace-lab-large-zstd-stream-line-0123456789abcdef\n"), 1024)
	if len(largePayload) <= 32*1024 {
		t.Fatalf("largePayload len = %d, want > 32768", len(largePayload))
	}
	largeUp := uploadBlob("text/plain", largePayload)
	if largeUp.Compression != blobs.CompressionZstd {
		t.Fatalf("large blob compression = %q, want %q", largeUp.Compression, blobs.CompressionZstd)
	}
	if largeUp.ByteSize != int64(len(largePayload)) || largeUp.MIMEType != "text/plain" {
		t.Fatalf("large blob upload metadata mismatch: %+v", largeUp)
	}

	resp, err := env.ts.Client().Get(env.ts.URL + "/api/v1/blobs/" + largeUp.SHA256)
	if err != nil {
		t.Fatalf("GET large blob: %v", err)
	}
	gotLarge, rerr := io.ReadAll(resp.Body)
	cerr := resp.Body.Close()
	if rerr != nil || cerr != nil {
		t.Fatalf("read/close large blob: rerr=%v cerr=%v", rerr, cerr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET large blob status=%d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/plain" {
		t.Fatalf("large blob Content-Type = %q, want text/plain", got)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("large blob X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := resp.Header.Get("Content-Security-Policy"); got != "default-src 'none'; sandbox" {
		t.Fatalf("large blob CSP = %q, want sandbox CSP", got)
	}
	if got := resp.Header.Get("Content-Disposition"); got != "" {
		t.Fatalf("large blob Content-Disposition = %q, want empty", got)
	}
	if !bytes.Equal(gotLarge, largePayload) {
		t.Fatalf("large blob body mismatch: got %d bytes, want %d bytes", len(gotLarge), len(largePayload))
	}

	// 2. image/svg+xml blob streams byte-for-byte with Content-Disposition: attachment and sandbox CSP.
	svgPayload := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><script>alert('xss')</script><rect width="24" height="24"/></svg>`)
	svgUp := uploadBlob("image/svg+xml", svgPayload)
	if svgUp.ByteSize != int64(len(svgPayload)) || svgUp.MIMEType != "image/svg+xml" {
		t.Fatalf("svg upload metadata mismatch: %+v", svgUp)
	}

	svgResp, err := env.ts.Client().Get(env.ts.URL + "/api/v1/blobs/" + svgUp.SHA256)
	if err != nil {
		t.Fatalf("GET svg blob: %v", err)
	}
	gotSVG, rerr := io.ReadAll(svgResp.Body)
	cerr = svgResp.Body.Close()
	if rerr != nil || cerr != nil {
		t.Fatalf("read/close svg blob: rerr=%v cerr=%v", rerr, cerr)
	}
	if svgResp.StatusCode != http.StatusOK {
		t.Fatalf("GET svg blob status=%d, want 200", svgResp.StatusCode)
	}
	if got := svgResp.Header.Get("Content-Type"); got != "image/svg+xml" {
		t.Fatalf("svg Content-Type = %q, want image/svg+xml", got)
	}
	if got := svgResp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("svg X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := svgResp.Header.Get("Content-Security-Policy"); got != "default-src 'none'; sandbox" {
		t.Fatalf("svg CSP = %q, want sandbox CSP", got)
	}
	wantDisp := fmt.Sprintf(`attachment; filename="%s.svg"`, svgUp.SHA256)
	if got := svgResp.Header.Get("Content-Disposition"); got != wantDisp {
		t.Fatalf("svg Content-Disposition = %q, want %q", got, wantDisp)
	}
	if !bytes.Equal(gotSVG, svgPayload) {
		t.Fatalf("svg body mismatch: got=%q want=%q", string(gotSVG), string(svgPayload))
	}
}
