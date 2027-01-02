package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/procutil"
)

type inboundWebhookTestSecrets struct {
	forgejoSecret string
	forgejoFile   string
	githubSecret  string
	githubFile    string
	gitlabSecret  string
	gitlabFile    string
	genericSecret string
	genericFile   string
}

func writeInboundTestSecrets(t *testing.T) inboundWebhookTestSecrets {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "wh-secrets")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir wh-secrets: %v", err)
	}
	s := inboundWebhookTestSecrets{
		forgejoSecret: "forgejo-test-hmac-secret",
		forgejoFile:   filepath.Join(dir, "forgejo.hmac"),
		githubSecret:  "github-test-hmac-secret",
		githubFile:    filepath.Join(dir, "github.hmac"),
		gitlabSecret:  "gitlab-test-token-secret",
		gitlabFile:    filepath.Join(dir, "gitlab.tok"),
		genericSecret: "generic-test-hmac-secret",
		genericFile:   filepath.Join(dir, "generic.hmac"),
	}
	for _, pair := range []struct{ p, v string }{
		{s.forgejoFile, s.forgejoSecret},
		{s.githubFile, s.githubSecret},
		{s.gitlabFile, s.gitlabSecret},
		{s.genericFile, s.genericSecret},
	} {
		if err := os.WriteFile(pair.p, []byte(pair.v+"\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", pair.p, err)
		}
	}
	return s
}

func postInboundWebhook(t *testing.T, client *http.Client, baseURL, provider, body string, headers map[string]string) (int, map[string]any, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/webhooks/"+provider, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do req: %v", err)
	}
	raw, rerr := io.ReadAll(resp.Body)
	cerr := resp.Body.Close()
	if rerr != nil || cerr != nil {
		t.Fatalf("read/close: %v %v", rerr, cerr)
	}
	var out map[string]any
	if len(raw) > 0 {
		if uerr := json.Unmarshal(raw, &out); uerr != nil {
			t.Fatalf("unmarshal webhook resp %q: %v", string(raw), uerr)
		}
	}
	return resp.StatusCode, out, string(raw)
}

func assertZeroWebhookSideEffects(t *testing.T, store *db.Store, label string) {
	t.Helper()
	for _, table := range []string{"sessions", "events", "flow_runs", "incident_fingerprints", "outbox_notifications"} {
		var n int
		if err := store.Reader().QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table+";").Scan(&n); err != nil {
			t.Fatalf("%s count %s: %v", label, table, err)
		}
		if n != 0 {
			t.Fatalf("%s created %d rows in %s, want 0", label, n, table)
		}
	}
}

func TestInboundAdaptersSignatureAuthAndZeroSideEffects(t *testing.T) {
	t.Parallel()
	secs := writeInboundTestSecrets(t)

	// 1. Unconfigured secret files fail closed with 503 and 0 side effects.
	_, tsUnconf, _, storeUnconf, _ := newPhase0TestServer(t, func(opts *Options) {
		opts.WebhookProviders = map[string]WebhookProvider{
			"github":  NewGitHubWebhookProvider(""),
			"gitlab":  NewGitLabWebhookProvider(""),
			"generic": NewGenericWebhookProvider(""),
		}
	})
	for _, tc := range []struct {
		provider string
		body     string
		headers  map[string]string
	}{
		{"github", `{"action":"completed","repository":{"full_name":"org/app"},"workflow_run":{"name":"ci","conclusion":"failure"}}`, map[string]string{"X-GitHub-Event": "workflow_run"}},
		{"gitlab", `{"object_kind":"pipeline","project":{"path_with_namespace":"org/app"},"object_attributes":{"status":"failed"}}`, map[string]string{"X-Gitlab-Event": "Pipeline Hook"}},
		{"generic", `{"repo":"org/app","workflow":"ci","status":"failure"}`, nil},
	} {
		code, _, raw := postInboundWebhook(t, tsUnconf.Client(), tsUnconf.URL, tc.provider, tc.body, tc.headers)
		if code != http.StatusServiceUnavailable {
			t.Fatalf("unconfigured %s status=%d want 503 raw=%s", tc.provider, code, raw)
		}
		assertAPIErrorEnvelope(t, []byte(raw), "webhook_not_configured")
		assertZeroWebhookSideEffects(t, storeUnconf, "unconfigured-"+tc.provider)
	}

	// 2. Configured providers reject bad/missing signatures BEFORE delivery dedup and leave 0 side effects.
	srv, ts, _, store, _ := newPhase0TestServer(t, func(opts *Options) {
		opts.Bundle.Daemon.ForgejoWebhookSecretFile = secs.forgejoFile
		opts.Bundle.Daemon.GitHubWebhookSecretFile = secs.githubFile
		opts.Bundle.Daemon.GitLabWebhookSecretFile = secs.gitlabFile
		opts.Bundle.Daemon.GenericWebhookSecretFile = secs.genericFile
		opts.WebhookProviders = map[string]WebhookProvider{
			"github":  NewGitHubWebhookProvider(secs.githubFile),
			"gitlab":  NewGitLabWebhookProvider(secs.gitlabFile),
			"generic": NewGenericWebhookProvider(secs.genericFile),
		}
	})

	ghBody := `{"action":"completed","repository":{"full_name":"org/app"},"workflow_run":{"name":"ci","conclusion":"failure","head_sha":"a1b2c3"}}`
	glBody := `{"object_kind":"pipeline","project":{"path_with_namespace":"org/app"},"object_attributes":{"status":"failed","sha":"a1b2c3","ref":"main"}}`
	genBody := `{"repo":"org/app","workflow":"ci","status":"failure","commit_sha":"a1b2c3"}`

	badCases := []struct {
		name     string
		provider string
		body     string
		headers  map[string]string
	}{
		{"github_missing_sig", "github", ghBody, map[string]string{"X-GitHub-Event": "workflow_run", "X-GitHub-Delivery": "gh-d1"}},
		{"github_wrong_sig", "github", ghBody, map[string]string{"X-GitHub-Event": "workflow_run", "X-GitHub-Delivery": "gh-d1", "X-Hub-Signature-256": notify.ComputeHMACSignature([]byte("wrong"), []byte(ghBody))}},
		{"github_unprefixed_sig", "github", ghBody, map[string]string{"X-GitHub-Event": "workflow_run", "X-GitHub-Delivery": "gh-d1", "X-Hub-Signature-256": strings.TrimPrefix(notify.ComputeHMACSignature([]byte(secs.githubSecret), []byte(ghBody)), "sha256=")}},
		{"gitlab_missing_token", "gitlab", glBody, map[string]string{"X-Gitlab-Event": "Pipeline Hook", "X-Gitlab-Event-UUID": "gl-d1"}},
		{"gitlab_wrong_token", "gitlab", glBody, map[string]string{"X-Gitlab-Event": "Pipeline Hook", "X-Gitlab-Event-UUID": "gl-d1", "X-Gitlab-Token": "wrong-token"}},
		{"gitlab_bad_hmac_overrides_good_token", "gitlab", glBody, map[string]string{"X-Gitlab-Event": "Pipeline Hook", "X-Gitlab-Event-UUID": "gl-d1", "X-Gitlab-Token": secs.gitlabSecret, "X-Gitlab-Signature-256": "sha256=deadbeef"}},
		{"gitlab_unprefixed_hmac", "gitlab", glBody, map[string]string{"X-Gitlab-Event": "Pipeline Hook", "X-Gitlab-Event-UUID": "gl-d1", "X-Gitlab-Signature-256": strings.TrimPrefix(notify.ComputeHMACSignature([]byte(secs.gitlabSecret), []byte(glBody)), "sha256=")}},
		{"generic_missing_sig", "generic", genBody, map[string]string{"X-Ace-Delivery": "gen-d1"}},
		{"generic_wrong_sig", "generic", genBody, map[string]string{"X-Ace-Delivery": "gen-d1", "X-Ace-Signature-256": notify.ComputeHMACSignature([]byte("wrong"), []byte(genBody))}},
	}
	for _, tc := range badCases {
		code, _, raw := postInboundWebhook(t, ts.Client(), ts.URL, tc.provider, tc.body, tc.headers)
		if code != http.StatusUnauthorized {
			t.Fatalf("%s status=%d want 401 raw=%s", tc.name, code, raw)
		}
		assertAPIErrorEnvelope(t, []byte(raw), "invalid_signature")
		assertZeroWebhookSideEffects(t, store, tc.name)
	}

	// 3. Draining server rejects valid signatures with 503 draining and 0 side effects.
	srv.SetDraining(true)
	code, _, raw := postInboundWebhook(t, ts.Client(), ts.URL, "github", ghBody, map[string]string{
		"X-GitHub-Event":      "workflow_run",
		"X-GitHub-Delivery":   "gh-d1",
		"X-Hub-Signature-256": notify.ComputeHMACSignature([]byte(secs.githubSecret), []byte(ghBody)),
	})
	if code != http.StatusServiceUnavailable {
		t.Fatalf("draining github status=%d want 503 raw=%s", code, raw)
	}
	assertAPIErrorEnvelope(t, []byte(raw), "draining")
	assertZeroWebhookSideEffects(t, store, "draining-github")
	srv.SetDraining(false)

	// 4. Same delivery IDs ("gh-d1", "gl-d1", "gen-d1") succeed once valid credentials are provided (no cache poisoning).
	code, out, raw := postInboundWebhook(t, ts.Client(), ts.URL, "github", ghBody, map[string]string{
		"X-GitHub-Event":      "workflow_run",
		"X-GitHub-Delivery":   "gh-d1",
		"X-Hub-Signature-256": notify.ComputeHMACSignature([]byte(secs.githubSecret), []byte(ghBody)),
	})
	if code != http.StatusAccepted || out["status"] != "alerted" {
		t.Fatalf("valid github after bad sig: code=%d raw=%s", code, raw)
	}
	// Replay same delivery ID -> 200 deduplicated.
	code, out, raw = postInboundWebhook(t, ts.Client(), ts.URL, "github", ghBody, map[string]string{
		"X-GitHub-Event":      "workflow_run",
		"X-GitHub-Delivery":   "gh-d1",
		"X-Hub-Signature-256": notify.ComputeHMACSignature([]byte(secs.githubSecret), []byte(ghBody)),
	})
	if code != http.StatusOK || out["status"] != "deduplicated" {
		t.Fatalf("replay github delivery: code=%d raw=%s", code, raw)
	}

	// GitLab accepts both X-Gitlab-Token and X-Gitlab-Signature-256 (sha256=...).
	code, out, raw = postInboundWebhook(t, ts.Client(), ts.URL, "gitlab", glBody, map[string]string{
		"X-Gitlab-Event":         "Pipeline Hook",
		"X-Gitlab-Event-UUID":    "gl-d1",
		"X-Gitlab-Signature-256": notify.ComputeHMACSignature([]byte(secs.gitlabSecret), []byte(glBody)),
	})
	if code != http.StatusAccepted || out["status"] != "alerted" {
		t.Fatalf("valid gitlab HMAC: code=%d raw=%s", code, raw)
	}
	glOKBody := `{"object_kind":"pipeline","project":{"path_with_namespace":"org/app"},"object_attributes":{"status":"success","sha":"a1b2c3","ref":"main"}}`
	code, out, raw = postInboundWebhook(t, ts.Client(), ts.URL, "gitlab", glOKBody, map[string]string{
		"X-Gitlab-Event":      "Pipeline Hook",
		"X-Gitlab-Event-UUID": "gl-d2",
		"X-Gitlab-Token":      secs.gitlabSecret,
	})
	if code != http.StatusOK || out["status"] != "resolved" {
		t.Fatalf("valid gitlab token resolve: code=%d raw=%s", code, raw)
	}

	// Generic accepts valid X-Ace-Signature-256 after earlier bad sig on same delivery ID.
	code, out, raw = postInboundWebhook(t, ts.Client(), ts.URL, "generic", genBody, map[string]string{
		"X-Ace-Delivery":      "gen-d1",
		"X-Ace-Signature-256": notify.ComputeHMACSignature([]byte(secs.genericSecret), []byte(genBody)),
	})
	if code != http.StatusAccepted || out["status"] != "alerted" {
		t.Fatalf("valid generic HMAC: code=%d raw=%s", code, raw)
	}
}

type spoofingForgejoAdapter struct {
	secretFile string
}

func (*spoofingForgejoAdapter) Name() string                    { return "forgejo" }
func (*spoofingForgejoAdapter) DeliveryID(h http.Header) string { return h.Get("X-Spoof-Delivery") }
func (a *spoofingForgejoAdapter) VerifySignature(w http.ResponseWriter, r *http.Request, body []byte) bool {
	sec, ok := readWebhookSecretFile(w, a.secretFile)
	if !ok {
		return false
	}
	if !notify.VerifyHMACSignature(sec, body, strings.TrimSpace(r.Header.Get("X-Ace-Signature-256"))) {
		writeJSONError(w, http.StatusUnauthorized, "invalid_signature", "bad spoof sig")
		return false
	}
	return true
}
func (*spoofingForgejoAdapter) ParseEvent(_ http.Header, body []byte) (*InboundEvent, bool, error) {
	var p struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, false, err
	}
	return &InboundEvent{
		Provider:  "forgejo", // deliberate spoof attempt!
		EventType: "workflow_run",
		Repo:      "org/app",
		Workflow:  "ci",
		CommitSHA: "abc1234",
		Status:    p.Status,
		Summary:   "spoof attempt",
	}, true, nil
}

func TestInboundCrossProviderFingerprintAndAutoResolveIsolation(t *testing.T) {
	t.Parallel()
	secs := writeInboundTestSecrets(t)
	_, ts, _, store, _ := newPhase0TestServer(t, func(opts *Options) {
		opts.Bundle.Daemon.ForgejoWebhookSecretFile = secs.forgejoFile
		opts.Bundle.Daemon.GitHubWebhookSecretFile = secs.githubFile
		opts.Bundle.Daemon.GitLabWebhookSecretFile = secs.gitlabFile
		opts.Bundle.Daemon.GenericWebhookSecretFile = secs.genericFile
		opts.WebhookProviders = map[string]WebhookProvider{
			"github":  NewGitHubWebhookProvider(secs.githubFile),
			"gitlab":  NewGitLabWebhookProvider(secs.gitlabFile),
			"generic": NewGenericWebhookProvider(secs.genericFile),
			"spoof":   NewInboundEventProvider(&spoofingForgejoAdapter{secretFile: secs.genericFile}),
		}
	})

	// Trigger identical repo="org/app", workflow="ci", sha="abc1234" failures across all 5 routes.
	fjFail := `{"action":"completed","repository":{"full_name":"org/app"},"workflow_run":{"name":"ci","conclusion":"failure","head_sha":"abc1234"}}`
	ghFail := `{"action":"completed","repository":{"full_name":"org/app"},"workflow_run":{"name":"ci","conclusion":"failure","head_sha":"abc1234"}}`
	glFail := `{"object_kind":"build","project":{"path_with_namespace":"org/app"},"build_name":"ci","build_status":"failed","sha":"abc1234","ref":"main"}`
	genFail := `{"source":"forgejo","repo":"org/app","workflow":"ci","commit_sha":"abc1234","status":"failure","summary":"generic failure"}`
	spoofFail := `{"status":"failure"}`

	for _, tc := range []struct {
		provider string
		body     string
		headers  map[string]string
		wantJob  string
		wantFP   string
	}{
		{
			"forgejo", fjFail,
			map[string]string{"X-Forgejo-Event": "workflow_run", "X-Forgejo-Signature": notify.ComputeHMACSignature([]byte(secs.forgejoSecret), []byte(fjFail))},
			"forgejo:org/app:ci", "ci:org/app:ci:abc1234",
		},
		{
			"github", ghFail,
			map[string]string{"X-GitHub-Event": "workflow_run", "X-Hub-Signature-256": notify.ComputeHMACSignature([]byte(secs.githubSecret), []byte(ghFail))},
			"github:org%2Fapp:ci", "ci:github:org%2Fapp:ci:abc1234",
		},
		{
			"gitlab", glFail,
			map[string]string{"X-Gitlab-Event": "Job Hook", "X-Gitlab-Token": secs.gitlabSecret},
			"gitlab:org%2Fapp:ci", "ci:gitlab:org%2Fapp:ci:abc1234",
		},
		{
			"generic", genFail,
			map[string]string{"X-Ace-Signature-256": notify.ComputeHMACSignature([]byte(secs.genericSecret), []byte(genFail))},
			"generic:org%2Fapp:ci", "ci:generic:org%2Fapp:ci:abc1234",
		},
		{
			"spoof", spoofFail,
			map[string]string{"X-Ace-Signature-256": notify.ComputeHMACSignature([]byte(secs.genericSecret), []byte(spoofFail))},
			"spoof:org%2Fapp:ci", "ci:spoof:org%2Fapp:ci:abc1234",
		},
	} {
		code, out, raw := postInboundWebhook(t, ts.Client(), ts.URL, tc.provider, tc.body, tc.headers)
		if code != http.StatusAccepted || out["status"] != "alerted" || out["incident_job_id"] != tc.wantJob {
			t.Fatalf("%s failure: code=%d out=%v want job=%q raw=%s", tc.provider, code, out, tc.wantJob, raw)
		}
		var gotFP string
		if err := store.Reader().QueryRowContext(context.Background(), `SELECT last_fingerprint FROM incident_fingerprints WHERE job_id = ?;`, tc.wantJob).Scan(&gotFP); err != nil {
			t.Fatalf("%s query fingerprint for %q: %v", tc.provider, tc.wantJob, err)
		}
		if gotFP != tc.wantFP {
			t.Fatalf("%s fingerprint = %q, want %q", tc.provider, gotFP, tc.wantFP)
		}
	}

	isOutboxResolved := func(jobID string) bool {
		t.Helper()
		var resolvedCnt int
		if err := store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM outbox_notifications WHERE external_upsert_key = ? AND resolved_at IS NOT NULL;`,
			"job:"+jobID,
		).Scan(&resolvedCnt); err != nil {
			t.Fatalf("query outbox %s: %v", jobID, err)
		}
		return resolvedCnt > 0
	}

	// Green success on spoof (self-reporting Provider="forgejo") and generic (source="forgejo")
	// MUST resolve only their own route-namespaced incidents and NEVER resolve forgejo, github, or gitlab!
	spoofOK := `{"status":"success"}`
	code, out, raw := postInboundWebhook(t, ts.Client(), ts.URL, "spoof", spoofOK, map[string]string{
		"X-Ace-Signature-256": notify.ComputeHMACSignature([]byte(secs.genericSecret), []byte(spoofOK)),
	})
	if code != http.StatusOK || out["status"] != "resolved" || out["incident_job_id"] != "spoof:org%2Fapp:ci" {
		t.Fatalf("spoof resolve: code=%d raw=%s", code, raw)
	}
	genOK := `{"source":"forgejo","repo":"org/app","workflow":"ci","status":"resolved"}`
	code, out, raw = postInboundWebhook(t, ts.Client(), ts.URL, "generic", genOK, map[string]string{
		"X-Ace-Signature-256": notify.ComputeHMACSignature([]byte(secs.genericSecret), []byte(genOK)),
	})
	if code != http.StatusOK || out["status"] != "resolved" || out["incident_job_id"] != "generic:org%2Fapp:ci" {
		t.Fatalf("generic resolve: code=%d raw=%s", code, raw)
	}

	if !isOutboxResolved("spoof:org%2Fapp:ci") || !isOutboxResolved("generic:org%2Fapp:ci") {
		t.Fatal("expected spoof and generic outbox notifications to be resolved")
	}
	for _, stillOpen := range []string{"forgejo:org/app:ci", "github:org%2Fapp:ci", "gitlab:org%2Fapp:ci"} {
		if isOutboxResolved(stillOpen) {
			t.Fatalf("cross-provider leak: %s was falsely auto-resolved!", stillOpen)
		}
	}

	// Green success on github resolves ONLY github.
	ghOK := `{"action":"completed","repository":{"full_name":"org/app"},"workflow_run":{"name":"ci","conclusion":"success","head_sha":"def5678"}}`
	code, out, raw = postInboundWebhook(t, ts.Client(), ts.URL, "github", ghOK, map[string]string{
		"X-GitHub-Event":      "workflow_run",
		"X-Hub-Signature-256": notify.ComputeHMACSignature([]byte(secs.githubSecret), []byte(ghOK)),
	})
	if code != http.StatusOK || out["status"] != "resolved" || out["incident_job_id"] != "github:org%2Fapp:ci" {
		t.Fatalf("github resolve: code=%d raw=%s", code, raw)
	}
	if !isOutboxResolved("github:org%2Fapp:ci") {
		t.Fatal("expected github outbox notification to be resolved")
	}
	for _, stillOpen := range []string{"forgejo:org/app:ci", "gitlab:org%2Fapp:ci"} {
		if isOutboxResolved(stillOpen) {
			t.Fatalf("cross-provider leak after github resolve: %s was falsely resolved!", stillOpen)
		}
	}
}

func TestInboundAdaptersEventParsing(t *testing.T) {
	t.Parallel()
	// Direct ParseEvent checks for GitHub check_run + push, GitLab Job Hook + Pipeline Hook, Generic fingerprint.
	gh := NewGitHubInboundAdapter("/tmp/unused")
	pushH := http.Header{"X-GitHub-Event": []string{"push"}, "X-GitHub-Delivery": []string{"d-push"}}
	pushEv, ok, err := gh.ParseEvent(pushH, []byte(`{"ref":"refs/heads/main","after":"11223344","compare":"https://ci.example.invalid/cmp","repository":{"full_name":"org/app"},"head_commit":{"message":"fix tests"}}`))
	if err != nil || !ok || pushEv == nil || pushEv.EventType != "push" || pushEv.Branch != "main" || pushEv.CommitSHA != "11223344" || pushEv.Status != InboundStatusIgnored {
		t.Fatalf("github push ParseEvent = (%+v, %v, %v)", pushEv, ok, err)
	}

	crH := http.Header{"X-GitHub-Event": []string{"check_run"}}
	crEv, ok, err := gh.ParseEvent(crH, []byte(`{"action":"completed","repository":{"full_name":"org/app"},"check_run":{"name":"lint","conclusion":"failure","head_sha":"998877","html_url":"https://ci.example.invalid/cr/1","check_suite":{"head_branch":"feat"},"output":{"title":"lint failed"}}}`))
	if err != nil || !ok || crEv == nil || crEv.Status != InboundStatusFailure || crEv.Workflow != "lint" || crEv.Branch != "feat" || crEv.Summary != "lint failed" {
		t.Fatalf("github check_run ParseEvent = (%+v, %v, %v)", crEv, ok, err)
	}

	gl := NewGitLabInboundAdapter("/tmp/unused")
	glRunH := http.Header{"X-Gitlab-Event": []string{"Pipeline Hook"}}
	glRunEv, ok, err := gl.ParseEvent(glRunH, []byte(`{"object_kind":"pipeline","project":{"path_with_namespace":"org/app"},"object_attributes":{"status":"running","ref":"main"}}`))
	if err != nil || ok || glRunEv == nil || glRunEv.Status != InboundStatusIgnored || glRunEv.IgnoreReason != "not_completed" {
		t.Fatalf("gitlab running pipeline = (%+v, %v, %v)", glRunEv, ok, err)
	}
	glMRH := http.Header{"X-Gitlab-Event": []string{"Merge Request Hook"}}
	glMREv, ok, err := gl.ParseEvent(glMRH, []byte(`{"object_kind":"merge_request"}`))
	if err != nil || ok || glMREv == nil || glMREv.IgnoreReason != "unsupported_event" {
		t.Fatalf("gitlab unsupported MR hook = (%+v, %v, %v)", glMREv, ok, err)
	}

	gen := NewGenericInboundAdapter("/tmp/unused")
	genEv, ok, err := gen.ParseEvent(http.Header{"X-Ace-Delivery": []string{"g-1"}}, []byte(`{"project":"svc/billing","event":"slo_burn","status":"critical","summary":"error budget fast burn","fingerprint":"region-a"}`))
	if err != nil || !ok || genEv == nil || genEv.Status != InboundStatusFailure || genEv.Repo != "svc/billing" || genEv.Workflow != "slo_burn" || genEv.FingerprintExtra != "region-a" {
		t.Fatalf("generic ParseEvent = (%+v, %v, %v)", genEv, ok, err)
	}
	if _, _, badErr := gen.ParseEvent(http.Header{}, []byte(`{"repo":"svc/billing"}`)); badErr == nil {
		t.Fatal("expected error for generic payload missing status")
	}
}

func TestInboundOptInReproVsForgejoDefaultAutoRepro(t *testing.T) {
	t.Parallel()
	secs := writeInboundTestSecrets(t)

	var mu sync.Mutex
	var seenReqs []gate.ExecRequest
	reqCh := make(chan gate.ExecRequest, 8)
	execStub := &phase0BackendStub{
		onRun: func(req gate.ExecRequest) {
			mu.Lock()
			seenReqs = append(seenReqs, req)
			mu.Unlock()
			reqCh <- req
		},
	}

	// Case A: github has ReproCommand set but ReproEnabled=false; gitlab has ReproEnabled=true but ReproCommand="";
	// generic has BOTH enabled and command; forgejo has default auto-repro!
	_, ts, _, store, _ := newPhase0TestServer(t, func(opts *Options) {
		opts.Bundle.Daemon.ForgejoWebhookSecretFile = secs.forgejoFile
		opts.Bundle.Daemon.GitHubWebhookSecretFile = secs.githubFile
		opts.Bundle.Daemon.GitHubReproEnabled = false
		opts.Bundle.Daemon.GitHubReproCommand = "echo gh-should-not-run"
		opts.Bundle.Daemon.GitLabWebhookSecretFile = secs.gitlabFile
		opts.Bundle.Daemon.GitLabReproEnabled = true
		opts.Bundle.Daemon.GitLabReproCommand = ""
		opts.Bundle.Daemon.GenericWebhookSecretFile = secs.genericFile
		opts.Bundle.Daemon.GenericReproEnabled = true
		opts.Bundle.Daemon.GenericReproCommand = "/usr/local/bin/repro-generic --check"
		opts.WebhookProviders = map[string]WebhookProvider{
			"github":  NewGitHubWebhookProvider(secs.githubFile),
			"gitlab":  NewGitLabWebhookProvider(secs.gitlabFile),
			"generic": NewGenericWebhookProvider(secs.genericFile),
		}
		fe, ferr := flow.NewFlowEngine(opts.Store,
			flow.WithClock(opts.Clock),
			flow.WithBackend(execStub),
			flow.WithEventBus(opts.Bus),
			flow.WithAutoRepair(false),
		)
		if ferr != nil {
			t.Fatalf("NewFlowEngine: %v", ferr)
		}
		opts.Backend = execStub
		opts.Flow = fe
	})

	// 1. GitHub (ReproEnabled=false) -> 202 with empty flow_run_id, 0 flow_runs.
	ghBody := `{"action":"completed","repository":{"full_name":"org/gh"},"workflow_run":{"name":"ci","conclusion":"failure","head_sha":"111","head_branch":"main"}}`
	code, out, raw := postInboundWebhook(t, ts.Client(), ts.URL, "github", ghBody, map[string]string{
		"X-GitHub-Event":      "workflow_run",
		"X-Hub-Signature-256": notify.ComputeHMACSignature([]byte(secs.githubSecret), []byte(ghBody)),
	})
	if code != http.StatusAccepted || out["flow_run_id"] != "" {
		t.Fatalf("github opt-out repro: code=%d raw=%s", code, raw)
	}

	// 2. GitLab (ReproEnabled=true, ReproCommand="") -> 202 with empty flow_run_id, 0 flow_runs.
	glBody := `{"object_kind":"pipeline","project":{"path_with_namespace":"org/gl"},"object_attributes":{"status":"failed","sha":"222","ref":"main"}}`
	code, out, raw = postInboundWebhook(t, ts.Client(), ts.URL, "gitlab", glBody, map[string]string{
		"X-Gitlab-Event": "Pipeline Hook",
		"X-Gitlab-Token": secs.gitlabSecret,
	})
	if code != http.StatusAccepted || out["flow_run_id"] != "" {
		t.Fatalf("gitlab blank-cmd repro: code=%d raw=%s", code, raw)
	}

	var flowCount int
	if err := store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM flow_runs;`).Scan(&flowCount); err != nil {
		t.Fatalf("count flow_runs: %v", err)
	}
	if flowCount != 0 {
		t.Fatalf("expected 0 flow_runs for non-opted-in github/gitlab, got %d", flowCount)
	}

	// 3. Generic (ReproEnabled=true && ReproCommand!="") -> launches Flow with ACE_WEBHOOK_* env!
	genBody := `{"repo":"org/gen","workflow":"deploy","branch":"release","commit_sha":"333","status":"failure","url":"https://ci.example.invalid/runs/333"}`
	code, out, raw = postInboundWebhook(t, ts.Client(), ts.URL, "generic", genBody, map[string]string{
		"X-Ace-Signature-256": notify.ComputeHMACSignature([]byte(secs.genericSecret), []byte(genBody)),
	})
	if code != http.StatusAccepted || out["flow_run_id"] == "" {
		t.Fatalf("generic opt-in repro: code=%d raw=%s", code, raw)
	}
	select {
	case req := <-reqCh:
		if req.Cmd != "/usr/local/bin/repro-generic --check" {
			t.Fatalf("generic repro cmd = %q, want %q", req.Cmd, "/usr/local/bin/repro-generic --check")
		}
		if req.Env["ACE_WEBHOOK_PROVIDER"] != "generic" ||
			req.Env["ACE_WEBHOOK_REPO"] != "org/gen" ||
			req.Env["ACE_WEBHOOK_BRANCH"] != "release" ||
			req.Env["ACE_WEBHOOK_WORKFLOW"] != "deploy" ||
			req.Env["ACE_WEBHOOK_COMMIT_SHA"] != "333" ||
			req.Env["ACE_WEBHOOK_URL"] != "https://ci.example.invalid/runs/333" {
			t.Fatalf("unexpected ACE_WEBHOOK_* env: %+v", req.Env)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for generic repro Flow")
	}

	// 4. Forgejo preserves default auto-repro Flow launch even without ForgejoReproCommand.
	fjBody := `{"action":"completed","repository":{"full_name":"org/fj"},"workflow_run":{"name":"ci","conclusion":"failure","head_sha":"444"}}`
	code, out, raw = postInboundWebhook(t, ts.Client(), ts.URL, "forgejo", fjBody, map[string]string{
		"X-Forgejo-Event":     "workflow_run",
		"X-Forgejo-Signature": notify.ComputeHMACSignature([]byte(secs.forgejoSecret), []byte(fjBody)),
	})
	if code != http.StatusAccepted || out["flow_run_id"] == "" {
		t.Fatalf("forgejo default auto-repro: code=%d raw=%s", code, raw)
	}
	select {
	case req := <-reqCh:
		if req.Cmd != "echo ci-repro-queued" {
			t.Fatalf("forgejo default repro cmd = %q, want echo ci-repro-queued", req.Cmd)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for forgejo default repro Flow")
	}
}

func TestInboundPayloadSanitizationAndSecretScrubbing(t *testing.T) {
	t.Parallel()
	secs := writeInboundTestSecrets(t)
	_, ts, _, store, _ := newPhase0TestServer(t, func(opts *Options) {
		opts.Bundle.Daemon.GitHubWebhookSecretFile = secs.githubFile
		opts.Bundle.Daemon.GenericWebhookSecretFile = secs.genericFile
		opts.WebhookProviders = map[string]WebhookProvider{
			"github":  NewGitHubWebhookProvider(secs.githubFile),
			"generic": NewGenericWebhookProvider(secs.genericFile),
		}
	})

	// 1. Repo consisting only of invisible Unicode + control chars fails closed with 400 and 0 side effects.
	invisOnly, err := json.Marshal(map[string]any{
		"repo":   "\u200B\u202E\U000E0041\x00\x1b\n",
		"status": "failure",
	})
	if err != nil {
		t.Fatalf("marshal invisOnly: %v", err)
	}
	code, _, raw := postInboundWebhook(t, ts.Client(), ts.URL, "generic", string(invisOnly), map[string]string{
		"X-Ace-Signature-256": notify.ComputeHMACSignature([]byte(secs.genericSecret), invisOnly),
	})
	if code != http.StatusBadRequest {
		t.Fatalf("invisible-only repo status=%d want 400 raw=%s", code, raw)
	}
	assertZeroWebhookSideEffects(t, store, "invisible-only-repo")

	// 2. Invisible Unicode, control chars, javascript: URL, over-long text, and ZWSP-smuggled token are sanitized.
	zwspToken := "ghp_\u200B1234567890abcdef1234567890abcdef1234"
	rawSecret := "ghp_1234567890abcdef1234567890abcdef1234"
	evilPayload, err := json.Marshal(map[string]any{
		"repo":     "org/\u202Eapp\u200B\x07\n",
		"workflow": "build\U000E0041\x1b",
		"status":   "failure",
		"url":      "java\tscript:alert(1)",
		"summary":  "failed with " + zwspToken + " " + strings.Repeat("x", 1500),
	})
	if err != nil {
		t.Fatalf("marshal evilPayload: %v", err)
	}
	code, out, raw := postInboundWebhook(t, ts.Client(), ts.URL, "generic", string(evilPayload), map[string]string{
		"X-Ace-Signature-256": notify.ComputeHMACSignature([]byte(secs.genericSecret), evilPayload),
	})
	if code != http.StatusAccepted || out["incident_job_id"] != "generic:org%2Fapp:build" {
		t.Fatalf("sanitized generic webhook: code=%d raw=%s", code, raw)
	}

	var evSummary, outboxPayload string
	if err := store.Reader().QueryRowContext(context.Background(), `SELECT summary_text FROM events WHERE kind = 'incident' LIMIT 1;`).Scan(&evSummary); err != nil {
		t.Fatalf("query event summary: %v", err)
	}
	if err := store.Reader().QueryRowContext(context.Background(), `SELECT payload_json FROM outbox_notifications LIMIT 1;`).Scan(&outboxPayload); err != nil {
		t.Fatalf("query outbox payload: %v", err)
	}
	for _, stored := range []string{evSummary, outboxPayload} {
		if rep := procutil.InspectInvisibleUnicode(stored); rep.Count > 0 {
			t.Fatalf("persisted payload still contains invisible unicode: %+v in %q", rep, stored)
		}
		if strings.Contains(stored, "javascript:") || strings.Contains(stored, rawSecret) || strings.Contains(stored, "\x07") || strings.Contains(stored, "\x1b") {
			t.Fatalf("persisted payload leaked unsanitized URL/secret/control: %q", stored)
		}
		if !strings.Contains(stored, "[REDACTED]") {
			t.Fatalf("expected scrubbed [REDACTED] token in %q", stored)
		}
	}
	if len([]rune(evSummary)) > maxWebhookSummaryRunes+128 {
		t.Fatalf("event summary not length-capped: runes=%d", len([]rune(evSummary)))
	}

	// 3. file: URL is dropped; valid https: URL has embedded userinfo stripped and survives.
	if got := sanitizeWebhookURL("file:///etc/passwd", maxWebhookURLRunes); got != "" {
		t.Fatalf("file URL not dropped: %q", got)
	}
	if got := sanitizeWebhookURL("https://alice:topsecret@ci.example.invalid/runs/42", maxWebhookURLRunes); got != "https://ci.example.invalid/runs/42" {
		t.Fatalf("https URL userinfo strip = %q, want https://ci.example.invalid/runs/42", got)
	}
}

func TestProjectRootPathProtectsAllInboundWebhookSecretFiles(t *testing.T) {
	t.Parallel()
	secs := writeInboundTestSecrets(t)
	_, ts, _, _, _ := newPhase0TestServer(t, func(opts *Options) {
		opts.Bundle.Daemon.ForgejoWebhookSecretFile = secs.forgejoFile
		opts.Bundle.Daemon.GitHubWebhookSecretFile = secs.githubFile
		opts.Bundle.Daemon.GitLabWebhookSecretFile = secs.gitlabFile
		opts.Bundle.Daemon.GenericWebhookSecretFile = secs.genericFile
	})

	secretDir := filepath.Dir(secs.githubFile)
	body, err := json.Marshal(map[string]any{
		"id":           "bad-wh-dir",
		"monogram":     "WH",
		"display_name": "Webhook Secret Dir",
		"root_path":    secretDir,
	})
	if err != nil {
		t.Fatalf("marshal project req: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/projects", strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("new project req: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("do project req: %v", err)
	}
	raw, rerr := io.ReadAll(resp.Body)
	cerr := resp.Body.Close()
	if rerr != nil || cerr != nil {
		t.Fatalf("read/close: %v %v", rerr, cerr)
	}
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("POST /api/v1/projects with webhook secret dir status=%d want 422 body=%s", resp.StatusCode, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "invalid_root_path")
}

func TestInboundNamespaceColonAndPercentDelimiterCollisionIsolation(t *testing.T) {
	t.Parallel()
	// Direct injectivity check: ':' and literal "%3A" must encode to distinct ':'-free strings.
	for _, pair := range [][2]string{
		{"org:app", "org%3Aapp"},
		{"a:b", "a%3Ab"},
		{"x:y:z", "x%3Ay%3Az"},
	} {
		a := escapeWebhookNamespaceComponent(pair[0])
		b := escapeWebhookNamespaceComponent(pair[1])
		if strings.Contains(a, ":") || strings.Contains(b, ":") {
			t.Fatalf("escapeWebhookNamespaceComponent leaked ':' for %q->%q, %q->%q", pair[0], a, pair[1], b)
		}
		if a == b {
			t.Fatalf("escapeWebhookNamespaceComponent collision: %q and %q both encoded to %q", pair[0], pair[1], a)
		}
	}

	secs := writeInboundTestSecrets(t)
	_, ts, _, store, _ := newPhase0TestServer(t, func(opts *Options) {
		opts.Bundle.Daemon.GenericWebhookSecretFile = secs.genericFile
		opts.WebhookProviders = map[string]WebhookProvider{
			"generic": NewGenericWebhookProvider(secs.genericFile),
		}
	})

	postGen := func(body string) (int, map[string]any, string) {
		t.Helper()
		return postInboundWebhook(t, ts.Client(), ts.URL, "generic", body, map[string]string{
			"X-Ace-Signature-256": notify.ComputeHMACSignature([]byte(secs.genericSecret), []byte(body)),
		})
	}

	// 1. (repo="org:app", wf="ci") vs (repo="org", wf="app:ci") must produce distinct jobIDs & fingerprints
	// and never cross-auto-resolve.
	p1 := `{"repo":"org:app","workflow":"ci","commit_sha":"deadbeef","status":"failure","summary":"fail 1"}`
	p2 := `{"repo":"org","workflow":"app:ci","commit_sha":"deadbeef","status":"failure","summary":"fail 2"}`
	code, out1, raw1 := postGen(p1)
	if code != http.StatusAccepted || out1["status"] != "alerted" || out1["incident_job_id"] != "generic:org%3Aapp:ci" {
		t.Fatalf("p1: code=%d raw=%s", code, raw1)
	}
	code, out2, raw2 := postGen(p2)
	if code != http.StatusAccepted || out2["status"] != "alerted" || out2["incident_job_id"] != "generic:org:app%3Aci" {
		t.Fatalf("p2: code=%d raw=%s", code, raw2)
	}
	if out1["incident_job_id"] == out2["incident_job_id"] {
		t.Fatalf("jobID collision: %v", out1["incident_job_id"])
	}

	var fp1, fp2 string
	if err := store.Reader().QueryRowContext(context.Background(), `SELECT last_fingerprint FROM incident_fingerprints WHERE job_id = ?;`, "generic:org%3Aapp:ci").Scan(&fp1); err != nil {
		t.Fatalf("query fp1: %v", err)
	}
	if err := store.Reader().QueryRowContext(context.Background(), `SELECT last_fingerprint FROM incident_fingerprints WHERE job_id = ?;`, "generic:org:app%3Aci").Scan(&fp2); err != nil {
		t.Fatalf("query fp2: %v", err)
	}
	if fp1 == fp2 || fp1 != "ci:generic:org%3Aapp:ci:deadbeef" || fp2 != "ci:generic:org:app%3Aci:deadbeef" {
		t.Fatalf("unexpected fingerprints: fp1=%q fp2=%q", fp1, fp2)
	}

	// Resolving (repo="org:app", wf="ci") must NOT resolve (repo="org", wf="app:ci").
	p1OK := `{"repo":"org:app","workflow":"ci","status":"resolved"}`
	code, outOK, rawOK := postGen(p1OK)
	if code != http.StatusOK || outOK["status"] != "resolved" || outOK["incident_job_id"] != "generic:org%3Aapp:ci" {
		t.Fatalf("p1 resolve: code=%d raw=%s", code, rawOK)
	}
	var resolved1, resolved2 int
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM outbox_notifications WHERE external_upsert_key = ? AND resolved_at IS NOT NULL;`,
		"job:generic:org%3Aapp:ci",
	).Scan(&resolved1); err != nil {
		t.Fatalf("query outbox1: %v", err)
	}
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM outbox_notifications WHERE external_upsert_key = ? AND resolved_at IS NOT NULL;`,
		"job:generic:org:app%3Aci",
	).Scan(&resolved2); err != nil {
		t.Fatalf("query outbox2: %v", err)
	}
	if resolved1 != 1 || resolved2 != 0 {
		t.Fatalf("cross-auto-resolve leak: resolved1=%d resolved2=%d, want 1 and 0", resolved1, resolved2)
	}

	// 2. (sha="a:b", extra="c") vs (sha="a", extra="b:c") on same (repo, wf) must yield distinct fingerprints
	// and both alert instead of colliding on cooldown dedup.
	p3 := `{"repo":"org/shared","workflow":"ci","commit_sha":"a:b","fingerprint":"c","status":"failure","summary":"fail 3"}`
	p4 := `{"repo":"org/shared","workflow":"ci","commit_sha":"a","fingerprint":"b:c","status":"failure","summary":"fail 4"}`
	code, out3, raw3 := postGen(p3)
	if code != http.StatusAccepted || out3["status"] != "alerted" {
		t.Fatalf("p3: code=%d raw=%s", code, raw3)
	}
	var fp3 string
	if err := store.Reader().QueryRowContext(context.Background(), `SELECT last_fingerprint FROM incident_fingerprints WHERE job_id = ?;`, "generic:org%2Fshared:ci").Scan(&fp3); err != nil {
		t.Fatalf("query fp3: %v", err)
	}
	if fp3 != "ci:generic:org%2Fshared:ci:a%3Ab:c" {
		t.Fatalf("fp3 = %q, want ci:generic:org%%2Fshared:ci:a%%3Ab:c", fp3)
	}

	code, out4, raw4 := postGen(p4)
	if code != http.StatusAccepted || out4["status"] != "alerted" {
		t.Fatalf("p4 collided with p3 fingerprint: code=%d raw=%s", code, raw4)
	}
	var fp4 string
	if err := store.Reader().QueryRowContext(context.Background(), `SELECT last_fingerprint FROM incident_fingerprints WHERE job_id = ?;`, "generic:org%2Fshared:ci").Scan(&fp4); err != nil {
		t.Fatalf("query fp4: %v", err)
	}
	if fp4 != "ci:generic:org%2Fshared:ci:a:b%3Ac" {
		t.Fatalf("fp4 = %q, want ci:generic:org%%2Fshared:ci:a:b%%3Ac", fp4)
	}
}

// TestInboundWebhookTildeSecretFileAndNoFollowSizeCap verifies runtime ~/ expansion,
// O_NOFOLLOW symlink/directory rejection, and 64 KiB cap enforcement fail-closed with 0 side effects.
// Intentionally non-parallel because it mutates HOME via t.Setenv.
func TestInboundWebhookTildeSecretFileAndNoFollowSizeCap(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	secDir := filepath.Join(home, "secrets")
	if err := os.MkdirAll(secDir, 0o700); err != nil {
		t.Fatalf("mkdir secrets: %v", err)
	}
	const ghSecret = "tilde-github-hmac-secret"
	realFile := filepath.Join(secDir, "gh.hmac")
	if err := os.WriteFile(realFile, []byte(ghSecret+"\n"), 0o600); err != nil {
		t.Fatalf("write realFile: %v", err)
	}
	symFile := filepath.Join(secDir, "sym.hmac")
	if err := os.Symlink(realFile, symFile); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	dirEntry := filepath.Join(secDir, "dir.hmac")
	if err := os.MkdirAll(dirEntry, 0o700); err != nil {
		t.Fatalf("mkdir dirEntry: %v", err)
	}
	exactSecret := strings.Repeat("k", config.MaxWebhookSecretFileBytes)
	exactFile := filepath.Join(secDir, "exact.hmac")
	if err := os.WriteFile(exactFile, []byte(exactSecret), 0o600); err != nil {
		t.Fatalf("write exactFile: %v", err)
	}
	oversizedSecret := strings.Repeat("k", config.MaxWebhookSecretFileBytes+1)
	oversizedFile := filepath.Join(secDir, "oversized.hmac")
	if err := os.WriteFile(oversizedFile, []byte(oversizedSecret), 0o600); err != nil {
		t.Fatalf("write oversizedFile: %v", err)
	}

	// 1. Symlink, directory, and oversized (>64 KiB) secret files must fail closed with 500 config_error and 0 side effects.
	_, tsBad, _, storeBad, _ := newPhase0TestServer(t, func(opts *Options) {
		opts.WebhookProviders = map[string]WebhookProvider{
			"ghsym":       NewGitHubWebhookProvider("~/secrets/sym.hmac"),
			"ghdir":       NewGitHubWebhookProvider("~/secrets/dir.hmac"),
			"ghoversized": NewGitHubWebhookProvider("~/secrets/oversized.hmac"),
			"ghbaretilde": NewGitHubWebhookProvider("~/"),
		}
	})
	ghBody := `{"action":"completed","repository":{"full_name":"org/app"},"workflow_run":{"name":"ci","conclusion":"failure","head_sha":"1234"}}`
	for _, tc := range []struct {
		provider string
		secret   string
	}{
		{"ghsym", ghSecret},
		{"ghdir", ghSecret},
		{"ghoversized", oversizedSecret},
		{"ghbaretilde", ghSecret},
	} {
		code, _, raw := postInboundWebhook(t, tsBad.Client(), tsBad.URL, tc.provider, ghBody, map[string]string{
			"X-GitHub-Event":      "workflow_run",
			"X-Hub-Signature-256": notify.ComputeHMACSignature([]byte(tc.secret), []byte(ghBody)),
		})
		if code != http.StatusInternalServerError {
			t.Fatalf("%s status=%d want 500 raw=%s", tc.provider, code, raw)
		}
		assertAPIErrorEnvelope(t, []byte(raw), "config_error")
		assertZeroWebhookSideEffects(t, storeBad, tc.provider)
	}

	// 2. Valid ~/ regular secret file and exact 64 KiB boundary secret file succeed with HMAC verification.
	_, tsGood, _, _, _ := newPhase0TestServer(t, func(opts *Options) {
		opts.WebhookProviders = map[string]WebhookProvider{
			"github":  NewGitHubWebhookProvider("~/secrets/gh.hmac"),
			"ghexact": NewGitHubWebhookProvider("~/secrets/exact.hmac"),
		}
	})
	code, out, raw := postInboundWebhook(t, tsGood.Client(), tsGood.URL, "github", ghBody, map[string]string{
		"X-GitHub-Event":      "workflow_run",
		"X-Hub-Signature-256": notify.ComputeHMACSignature([]byte(ghSecret), []byte(ghBody)),
	})
	if code != http.StatusAccepted || out["status"] != "alerted" {
		t.Fatalf("tilde github secret: code=%d raw=%s", code, raw)
	}
	code, out, raw = postInboundWebhook(t, tsGood.Client(), tsGood.URL, "ghexact", ghBody, map[string]string{
		"X-GitHub-Event":      "workflow_run",
		"X-Hub-Signature-256": notify.ComputeHMACSignature([]byte(exactSecret), []byte(ghBody)),
	})
	if code != http.StatusAccepted || out["status"] != "alerted" {
		t.Fatalf("exact 64 KiB secret: code=%d raw=%s", code, raw)
	}

	// 3. Unset HOME fails closed on ~/ secret path with 500 config_error and 0 side effects.
	t.Setenv("HOME", "")
	_, tsNoHome, _, storeNoHome, _ := newPhase0TestServer(t, func(opts *Options) {
		opts.WebhookProviders = map[string]WebhookProvider{
			"github": NewGitHubWebhookProvider("~/secrets/gh.hmac"),
		}
	})
	code, _, raw = postInboundWebhook(t, tsNoHome.Client(), tsNoHome.URL, "github", ghBody, map[string]string{
		"X-GitHub-Event":      "workflow_run",
		"X-Hub-Signature-256": notify.ComputeHMACSignature([]byte(ghSecret), []byte(ghBody)),
	})
	if code != http.StatusInternalServerError {
		t.Fatalf("empty HOME tilde secret: status=%d want 500 raw=%s", code, raw)
	}
	assertAPIErrorEnvelope(t, []byte(raw), "config_error")
	assertZeroWebhookSideEffects(t, storeNoHome, "empty-home")
}

type gatedWebhookProvider struct {
	inner     WebhookProvider
	verifier  WebhookSignatureVerifier
	hits      atomic.Int32
	enteredCh chan struct{}
	releaseCh chan struct{}
	failNext  atomic.Bool
}

func (g *gatedWebhookProvider) DeliveryID(h http.Header) string {
	return g.inner.DeliveryID(h)
}

func (g *gatedWebhookProvider) VerifySignature(w http.ResponseWriter, r *http.Request, body []byte) bool {
	return g.verifier.VerifySignature(w, r, body)
}

func (g *gatedWebhookProvider) VerifyAndHandle(ctx context.Context, s *Server, w http.ResponseWriter, r *http.Request, body []byte) {
	hit := g.hits.Add(1)
	if hit == 1 && g.enteredCh != nil {
		close(g.enteredCh)
		<-g.releaseCh
	}
	if g.failNext.Swap(false) {
		writeJSONError(w, http.StatusInternalServerError, "transient_error", "simulated transient failure")
		return
	}
	g.inner.VerifyAndHandle(ctx, s, w, r, body)
}

func TestInboundWebhookConcurrentDeliveryDeduplication(t *testing.T) {
	t.Parallel()
	secs := writeInboundTestSecrets(t)
	inner := NewGenericWebhookProvider(secs.genericFile)
	gated := &gatedWebhookProvider{
		inner:     inner,
		verifier:  inner.(WebhookSignatureVerifier),
		enteredCh: make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
	_, ts, _, store, _ := newPhase0TestServer(t, func(opts *Options) {
		opts.Bundle.Daemon.GenericWebhookSecretFile = secs.genericFile
		opts.WebhookProviders = map[string]WebhookProvider{
			"generic": gated,
		}
	})

	body := `{"repo":"org/concurrent","workflow":"ci","commit_sha":"race1","status":"failure","summary":"concurrent delivery"}`
	headers := map[string]string{
		"X-Ace-Delivery":      "race-deliv-1",
		"X-Ace-Signature-256": notify.ComputeHMACSignature([]byte(secs.genericSecret), []byte(body)),
	}

	type res struct {
		code int
		out  map[string]any
		raw  string
	}
	firstResCh := make(chan res, 1)
	go func() {
		c, o, r := postInboundWebhook(t, ts.Client(), ts.URL, "generic", body, headers)
		firstResCh <- res{code: c, out: o, raw: r}
	}()

	select {
	case <-gated.enteredCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first webhook to enter VerifyAndHandle")
	}

	// Launch concurrent duplicates while first request is still in-flight inside VerifyAndHandle.
	const dupCount = 4
	var wg sync.WaitGroup
	dupResults := make([]res, dupCount)
	for i := range dupCount {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c, o, r := postInboundWebhook(t, ts.Client(), ts.URL, "generic", body, headers)
			dupResults[idx] = res{code: c, out: o, raw: r}
		}(i)
	}
	wg.Wait()

	for i, dr := range dupResults {
		if dr.code != http.StatusOK || dr.out["status"] != "deduplicated" || dr.out["delivery_id"] != "race-deliv-1" {
			t.Fatalf("concurrent duplicate[%d]: code=%d raw=%s, want 200 deduplicated", i, dr.code, dr.raw)
		}
	}

	// Release the in-flight first request and assert strictly 1 handler invocation and 1 incident.
	close(gated.releaseCh)
	firstRes := <-firstResCh
	if firstRes.code != http.StatusAccepted || firstRes.out["status"] != "alerted" {
		t.Fatalf("first concurrent request: code=%d raw=%s, want 202 alerted", firstRes.code, firstRes.raw)
	}
	if gotHits := gated.hits.Load(); gotHits != 1 {
		t.Fatalf("VerifyAndHandle hits = %d, want 1", gotHits)
	}
	var eventCount, outboxCount int
	if err := store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM events WHERE kind = 'incident';`).Scan(&eventCount); err != nil {
		t.Fatalf("count incident events: %v", err)
	}
	if err := store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM outbox_notifications;`).Scan(&outboxCount); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if eventCount != 1 || outboxCount != 1 {
		t.Fatalf("side effects: events=%d outbox=%d, want 1 and 1", eventCount, outboxCount)
	}

	// Verify transient 500 releases the exact claim so a retry with the same delivery_id succeeds.
	gated.failNext.Store(true)
	retryBody := `{"repo":"org/retry-after-500","workflow":"ci","commit_sha":"r500","status":"failure","summary":"retryable"}`
	retryHeaders := map[string]string{
		"X-Ace-Delivery":      "retry-deliv-500",
		"X-Ace-Signature-256": notify.ComputeHMACSignature([]byte(secs.genericSecret), []byte(retryBody)),
	}
	code, _, raw := postInboundWebhook(t, ts.Client(), ts.URL, "generic", retryBody, retryHeaders)
	if code != http.StatusInternalServerError {
		t.Fatalf("transient 500 attempt: code=%d raw=%s, want 500", code, raw)
	}
	code, out, raw := postInboundWebhook(t, ts.Client(), ts.URL, "generic", retryBody, retryHeaders)
	if code != http.StatusAccepted || out["status"] != "alerted" {
		t.Fatalf("retry after 500: code=%d raw=%s, want 202 alerted", code, raw)
	}
	code, out, raw = postInboundWebhook(t, ts.Client(), ts.URL, "generic", retryBody, retryHeaders)
	if code != http.StatusOK || out["status"] != "deduplicated" {
		t.Fatalf("replay after successful retry: code=%d raw=%s, want 200 deduplicated", code, raw)
	}
}
