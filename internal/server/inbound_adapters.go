package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/procutil"
)

const (
	// InboundStatusFailure indicates a failing CI/webhook event that should trigger an incident.
	InboundStatusFailure = "failure"
	// InboundStatusSuccess indicates a passing/recovered event that auto-resolves an open incident.
	InboundStatusSuccess = "success"
	// InboundStatusIgnored indicates a recognized non-actionable event with zero side effects.
	InboundStatusIgnored = "ignored"

	maxWebhookIdentRunes   = 256
	maxWebhookSummaryRunes = 1024
	maxWebhookURLRunes     = 1024
)

// InboundEvent is the normalized representation of an inbound webhook delivery.
type InboundEvent struct {
	Provider         string
	EventType        string
	Repo             string
	Branch           string
	CommitSHA        string
	Workflow         string
	Status           string // "failure" | "success" | "ignored"
	Summary          string
	URL              string
	DeliveryID       string
	FingerprintExtra string

	// IgnoreReason optionally carries a machine-readable reason when Status == "ignored".
	IgnoreReason string
	// RunID and Conclusion preserve Forgejo-specific metadata for ACE_FORGEJO_* compatibility.
	RunID      string
	Conclusion string
}

// InboundEventAdapter authenticates and parses inbound webhooks for a specific provider
// into a normalized InboundEvent.
type InboundEventAdapter interface {
	Name() string
	DeliveryID(h http.Header) string
	VerifySignature(w http.ResponseWriter, r *http.Request, body []byte) bool
	ParseEvent(h http.Header, body []byte) (*InboundEvent, bool, error)
}

type inboundEventProvider struct {
	adapter InboundEventAdapter
}

// NewInboundEventProvider wraps any InboundEventAdapter into a WebhookProvider that also
// implements WebhookSignatureVerifier, sharing handleWebhook's body cap, draining refusal,
// pre-deduplication signature verification, incident ledger, outbox scrubbing, and green auto-resolve.
func NewInboundEventProvider(adapter InboundEventAdapter) WebhookProvider {
	return &inboundEventProvider{adapter: adapter}
}

func (p *inboundEventProvider) DeliveryID(h http.Header) string {
	if p == nil || p.adapter == nil {
		return ""
	}
	return p.adapter.DeliveryID(h)
}

func (p *inboundEventProvider) VerifySignature(w http.ResponseWriter, r *http.Request, body []byte) bool {
	if p == nil || p.adapter == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "webhook_not_configured", "webhook adapter is not configured")
		return false
	}
	return p.adapter.VerifySignature(w, r, body)
}

func (p *inboundEventProvider) VerifyAndHandle(ctx context.Context, s *Server, w http.ResponseWriter, r *http.Request, body []byte) {
	if p == nil || p.adapter == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "webhook_not_configured", "webhook adapter is not configured")
		return
	}
	// Always derive the namespace prefix from the route-matched registered provider name,
	// never from adapter self-report or untrusted payload fields.
	providerName := strings.TrimSpace(r.PathValue("provider"))
	if providerName == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "webhook provider route parameter is required")
		return
	}
	ev, handled, err := p.adapter.ParseEvent(r.Header, body)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", procutil.ScrubSecrets(err.Error()))
		return
	}
	s.handleNormalizedInboundEvent(ctx, w, providerName, ev, handled)
}

func readWebhookSecretFile(w http.ResponseWriter, secPath string) ([]byte, bool) {
	secPath = strings.TrimSpace(secPath)
	if secPath == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "webhook_not_configured", "webhook secret file is not configured")
		return nil, false
	}
	resolvedPath, err := config.ExpandHomePrefix(secPath)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "config_error", "failed to resolve webhook secret file path")
		return nil, false
	}
	secret, truncated, rerr := procutil.ReadFileNoFollow(resolvedPath, config.MaxWebhookSecretFileBytes)
	if rerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "config_error", "failed to read webhook secret file")
		return nil, false
	}
	if truncated {
		writeJSONError(w, http.StatusInternalServerError, "config_error", "webhook secret file exceeds size limit")
		return nil, false
	}
	trimmed := bytes.TrimSpace(secret)
	if len(trimmed) == 0 {
		writeJSONError(w, http.StatusInternalServerError, "config_error", "webhook secret file is empty")
		return nil, false
	}
	return trimmed, true
}

func stripASCIIControls(s string, replaceWhitespace bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == 0x7f {
			continue
		}
		if r < 0x20 {
			if replaceWhitespace && (r == '\t' || r == '\n' || r == '\r') {
				b.WriteByte(' ')
			}
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func sanitizeWebhookIdentifier(raw string, maxRunes int) string {
	cleaned, _ := procutil.StripInvisibleUnicode(raw)
	cleaned = stripASCIIControls(cleaned, false)
	cleaned = strings.TrimSpace(cleaned)
	cleaned = procutil.ScrubSecrets(cleaned)
	return procutil.TruncateRunes(cleaned, maxRunes)
}

func sanitizeWebhookSummary(raw string, maxRunes int) string {
	cleaned, _ := procutil.StripInvisibleUnicode(raw)
	cleaned = stripASCIIControls(cleaned, true)
	cleaned = strings.TrimSpace(cleaned)
	cleaned = procutil.ScrubSecrets(cleaned)
	return procutil.TruncateRunes(cleaned, maxRunes)
}

func sanitizeWebhookURL(raw string, maxRunes int) string {
	cleaned, _ := procutil.StripInvisibleUnicode(raw)
	cleaned = stripASCIIControls(cleaned, false)
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return ""
	}
	u, err := url.Parse(cleaned)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return ""
	}
	if strings.TrimSpace(u.Host) == "" || u.Opaque != "" {
		return ""
	}
	u.User = nil
	out := procutil.ScrubSecrets(u.String())
	return procutil.TruncateRunes(out, maxRunes)
}

// --- ForgejoInboundAdapter ---

// ForgejoInboundAdapter handles Forgejo and Gitea workflow_run/check_run webhooks.
type ForgejoInboundAdapter struct {
	secretFile string
}

// NewForgejoInboundAdapter returns an InboundEventAdapter for Forgejo/Gitea webhooks.
func NewForgejoInboundAdapter(secretFile string) *ForgejoInboundAdapter {
	return &ForgejoInboundAdapter{secretFile: strings.TrimSpace(secretFile)}
}

// NewForgejoWebhookProvider constructs a WebhookProvider backed by ForgejoInboundAdapter.
func NewForgejoWebhookProvider(secretFile string) WebhookProvider {
	return NewInboundEventProvider(NewForgejoInboundAdapter(secretFile))
}

func (*ForgejoInboundAdapter) Name() string { return "forgejo" }

func (*ForgejoInboundAdapter) DeliveryID(h http.Header) string {
	if id := strings.TrimSpace(h.Get("X-Forgejo-Delivery")); id != "" {
		return id
	}
	return strings.TrimSpace(h.Get("X-Gitea-Delivery"))
}

func (a *ForgejoInboundAdapter) VerifySignature(w http.ResponseWriter, r *http.Request, body []byte) bool {
	trimmedSecret, ok := readWebhookSecretFile(w, a.secretFile)
	if !ok {
		return false
	}
	sig := strings.TrimSpace(r.Header.Get("X-Forgejo-Signature"))
	if sig == "" {
		sig = strings.TrimSpace(r.Header.Get("X-Gitea-Signature"))
	}
	if sig == "" {
		sig = strings.TrimSpace(r.Header.Get("X-Hub-Signature-256"))
	}
	if sig != "" && !strings.HasPrefix(sig, "sha256=") {
		sig = "sha256=" + sig
	}
	if !notify.VerifyHMACSignature(trimmedSecret, body, sig) {
		writeJSONError(w, http.StatusUnauthorized, "invalid_signature", "webhook HMAC-SHA256 verification failed")
		return false
	}
	return true
}

func (a *ForgejoInboundAdapter) ParseEvent(h http.Header, body []byte) (*InboundEvent, bool, error) {
	event := strings.ToLower(strings.TrimSpace(h.Get("X-Forgejo-Event")))
	if event == "" {
		event = strings.ToLower(strings.TrimSpace(h.Get("X-GitHub-Event")))
	}
	if event == "ping" {
		return &InboundEvent{
			Provider:     a.Name(),
			EventType:    "ping",
			Status:       InboundStatusIgnored,
			DeliveryID:   a.DeliveryID(h),
			IgnoreReason: "ping",
		}, false, nil
	}
	if event != "" && event != "workflow_run" && event != "check_run" {
		return &InboundEvent{
			Provider:     a.Name(),
			EventType:    event,
			Status:       InboundStatusIgnored,
			DeliveryID:   a.DeliveryID(h),
			IgnoreReason: "unsupported_event",
		}, false, nil
	}

	var payload struct {
		Action     string `json:"action"`
		Conclusion string `json:"conclusion"`
		Repository struct {
			FullName string `json:"full_name"`
			Name     string `json:"name"`
		} `json:"repository"`
		WorkflowRun struct {
			ID         json.RawMessage `json:"id"`
			Action     string          `json:"action"`
			Name       string          `json:"name"`
			Conclusion string          `json:"conclusion"`
			Status     string          `json:"status"`
			HeadSHA    string          `json:"head_sha"`
			HeadBranch string          `json:"head_branch"`
			HTMLURL    string          `json:"html_url"`
		} `json:"workflow_run"`
		CheckRun struct {
			Name       string `json:"name"`
			Conclusion string `json:"conclusion"`
			Status     string `json:"status"`
			HeadSHA    string `json:"head_sha"`
			HTMLURL    string `json:"html_url"`
		} `json:"check_run"`
		Workflow string `json:"workflow"`
		Summary  string `json:"summary"`
	}
	if jerr := json.Unmarshal(body, &payload); jerr != nil {
		return nil, false, fmt.Errorf("invalid webhook JSON: %w", jerr)
	}

	action := strings.ToLower(strings.TrimSpace(payload.Action))
	if action == "" {
		action = strings.ToLower(strings.TrimSpace(payload.WorkflowRun.Action))
	}
	if action != "" && action != "completed" {
		return &InboundEvent{
			Provider:     a.Name(),
			EventType:    event,
			Status:       InboundStatusIgnored,
			DeliveryID:   a.DeliveryID(h),
			IgnoreReason: "not_completed",
		}, false, nil
	}

	repo := strings.TrimSpace(payload.Repository.FullName)
	if repo == "" {
		repo = strings.TrimSpace(payload.Repository.Name)
	}
	if repo == "" {
		return nil, false, errors.New("repository name is required")
	}
	wf := strings.TrimSpace(payload.WorkflowRun.Name)
	if wf == "" {
		wf = strings.TrimSpace(payload.CheckRun.Name)
	}
	if wf == "" {
		wf = strings.TrimSpace(payload.Workflow)
	}
	if wf == "" {
		wf = "ci"
	}
	conclusion := strings.ToLower(strings.TrimSpace(payload.WorkflowRun.Conclusion))
	if conclusion == "" {
		conclusion = strings.ToLower(strings.TrimSpace(payload.CheckRun.Conclusion))
	}
	if conclusion == "" {
		conclusion = strings.ToLower(strings.TrimSpace(payload.Conclusion))
	}
	if conclusion == "" {
		conclusion = strings.ToLower(strings.TrimSpace(payload.WorkflowRun.Status))
	}
	if conclusion == "" {
		conclusion = strings.ToLower(strings.TrimSpace(payload.CheckRun.Status))
	}
	sha := strings.TrimSpace(payload.WorkflowRun.HeadSHA)
	if sha == "" {
		sha = strings.TrimSpace(payload.CheckRun.HeadSHA)
	}
	linkURL := strings.TrimSpace(payload.WorkflowRun.HTMLURL)
	if linkURL == "" {
		linkURL = strings.TrimSpace(payload.CheckRun.HTMLURL)
	}
	runIDStr := strings.Trim(strings.TrimSpace(string(payload.WorkflowRun.ID)), `"`)
	if event == "" {
		event = "workflow_run"
	}

	ev := &InboundEvent{
		Provider:   a.Name(),
		EventType:  event,
		Repo:       repo,
		Branch:     strings.TrimSpace(payload.WorkflowRun.HeadBranch),
		CommitSHA:  sha,
		Workflow:   wf,
		Summary:    strings.TrimSpace(payload.Summary),
		URL:        linkURL,
		DeliveryID: a.DeliveryID(h),
		RunID:      runIDStr,
		Conclusion: conclusion,
	}

	switch conclusion {
	case "success", "passed":
		ev.Status = InboundStatusSuccess
		return ev, true, nil
	case "cancelled", "skipped", "neutral":
		ev.Status = InboundStatusIgnored
		ev.IgnoreReason = "non_failure"
		return ev, false, nil
	default:
		ev.Status = InboundStatusFailure
		return ev, true, nil
	}
}

// --- GitHubInboundAdapter ---

// GitHubInboundAdapter handles GitHub workflow_run, check_run, and push webhooks.
type GitHubInboundAdapter struct {
	secretFile string
}

// NewGitHubInboundAdapter returns an InboundEventAdapter for GitHub webhooks.
func NewGitHubInboundAdapter(secretFile string) *GitHubInboundAdapter {
	return &GitHubInboundAdapter{secretFile: strings.TrimSpace(secretFile)}
}

// NewGitHubWebhookProvider constructs a WebhookProvider backed by GitHubInboundAdapter.
func NewGitHubWebhookProvider(secretFile string) WebhookProvider {
	return NewInboundEventProvider(NewGitHubInboundAdapter(secretFile))
}

func (*GitHubInboundAdapter) Name() string { return "github" }

func (*GitHubInboundAdapter) DeliveryID(h http.Header) string {
	return strings.TrimSpace(h.Get("X-GitHub-Delivery"))
}

func (a *GitHubInboundAdapter) VerifySignature(w http.ResponseWriter, r *http.Request, body []byte) bool {
	trimmedSecret, ok := readWebhookSecretFile(w, a.secretFile)
	if !ok {
		return false
	}
	sig := strings.TrimSpace(r.Header.Get("X-Hub-Signature-256"))
	if !notify.VerifyHMACSignature(trimmedSecret, body, sig) {
		writeJSONError(w, http.StatusUnauthorized, "invalid_signature", "webhook HMAC-SHA256 verification failed")
		return false
	}
	return true
}

func (a *GitHubInboundAdapter) ParseEvent(h http.Header, body []byte) (*InboundEvent, bool, error) {
	event := strings.ToLower(strings.TrimSpace(h.Get("X-GitHub-Event")))
	if event == "ping" {
		return &InboundEvent{
			Provider:     a.Name(),
			EventType:    "ping",
			Status:       InboundStatusIgnored,
			DeliveryID:   a.DeliveryID(h),
			IgnoreReason: "ping",
		}, false, nil
	}
	if event != "" && event != "workflow_run" && event != "check_run" && event != "push" {
		return &InboundEvent{
			Provider:     a.Name(),
			EventType:    event,
			Status:       InboundStatusIgnored,
			DeliveryID:   a.DeliveryID(h),
			IgnoreReason: "unsupported_event",
		}, false, nil
	}

	var payload struct {
		Action     string `json:"action"`
		Ref        string `json:"ref"`
		After      string `json:"after"`
		Compare    string `json:"compare"`
		Summary    string `json:"summary"`
		Repository struct {
			FullName string `json:"full_name"`
			Name     string `json:"name"`
		} `json:"repository"`
		Workflow struct {
			Name string `json:"name"`
		} `json:"workflow"`
		WorkflowRun struct {
			Action     string `json:"action"`
			Name       string `json:"name"`
			Conclusion string `json:"conclusion"`
			Status     string `json:"status"`
			HeadSHA    string `json:"head_sha"`
			HeadBranch string `json:"head_branch"`
			HTMLURL    string `json:"html_url"`
		} `json:"workflow_run"`
		CheckRun struct {
			Name       string `json:"name"`
			Conclusion string `json:"conclusion"`
			Status     string `json:"status"`
			HeadSHA    string `json:"head_sha"`
			HTMLURL    string `json:"html_url"`
			DetailsURL string `json:"details_url"`
			CheckSuite struct {
				HeadBranch string `json:"head_branch"`
			} `json:"check_suite"`
			Output struct {
				Title   string `json:"title"`
				Summary string `json:"summary"`
			} `json:"output"`
		} `json:"check_run"`
		HeadCommit struct {
			ID      string `json:"id"`
			Message string `json:"message"`
			URL     string `json:"url"`
		} `json:"head_commit"`
	}
	if jerr := json.Unmarshal(body, &payload); jerr != nil {
		return nil, false, fmt.Errorf("invalid webhook JSON: %w", jerr)
	}

	if event == "" {
		switch {
		case payload.WorkflowRun.Name != "" || payload.WorkflowRun.Conclusion != "" || payload.WorkflowRun.Status != "":
			event = "workflow_run"
		case payload.CheckRun.Name != "" || payload.CheckRun.Conclusion != "" || payload.CheckRun.Status != "":
			event = "check_run"
		case payload.Ref != "" || payload.After != "":
			event = "push"
		default:
			return &InboundEvent{
				Provider:     a.Name(),
				EventType:    "",
				Status:       InboundStatusIgnored,
				DeliveryID:   a.DeliveryID(h),
				IgnoreReason: "unsupported_event",
			}, false, nil
		}
	}

	repo := strings.TrimSpace(payload.Repository.FullName)
	if repo == "" {
		repo = strings.TrimSpace(payload.Repository.Name)
	}
	if repo == "" {
		return nil, false, errors.New("repository name is required")
	}

	switch event {
	case "push":
		branch := strings.TrimPrefix(strings.TrimSpace(payload.Ref), "refs/heads/")
		sha := strings.TrimSpace(payload.After)
		if sha == "" {
			sha = strings.TrimSpace(payload.HeadCommit.ID)
		}
		linkURL := strings.TrimSpace(payload.Compare)
		if linkURL == "" {
			linkURL = strings.TrimSpace(payload.HeadCommit.URL)
		}
		summary := strings.TrimSpace(payload.HeadCommit.Message)
		if summary == "" {
			summary = fmt.Sprintf("GitHub push on %s (%s)", repo, branch)
		}
		return &InboundEvent{
			Provider:     a.Name(),
			EventType:    "push",
			Repo:         repo,
			Branch:       branch,
			CommitSHA:    sha,
			Workflow:     "push",
			Status:       InboundStatusIgnored,
			Summary:      summary,
			URL:          linkURL,
			DeliveryID:   a.DeliveryID(h),
			IgnoreReason: "non_failure",
		}, true, nil

	case "check_run":
		action := strings.ToLower(strings.TrimSpace(payload.Action))
		if action != "" && action != "completed" {
			return &InboundEvent{
				Provider:     a.Name(),
				EventType:    "check_run",
				Repo:         repo,
				Status:       InboundStatusIgnored,
				DeliveryID:   a.DeliveryID(h),
				IgnoreReason: "not_completed",
			}, false, nil
		}
		wf := strings.TrimSpace(payload.CheckRun.Name)
		if wf == "" {
			wf = "check_run"
		}
		conclusion := strings.ToLower(strings.TrimSpace(payload.CheckRun.Conclusion))
		if conclusion == "" {
			conclusion = strings.ToLower(strings.TrimSpace(payload.CheckRun.Status))
		}
		linkURL := strings.TrimSpace(payload.CheckRun.HTMLURL)
		if linkURL == "" {
			linkURL = strings.TrimSpace(payload.CheckRun.DetailsURL)
		}
		summary := strings.TrimSpace(payload.CheckRun.Output.Title)
		if summary == "" {
			summary = strings.TrimSpace(payload.CheckRun.Output.Summary)
		}
		if summary == "" {
			summary = fmt.Sprintf("GitHub check_run %s %s on %s", wf, conclusion, repo)
		}
		ev := &InboundEvent{
			Provider:   a.Name(),
			EventType:  "check_run",
			Repo:       repo,
			Branch:     strings.TrimSpace(payload.CheckRun.CheckSuite.HeadBranch),
			CommitSHA:  strings.TrimSpace(payload.CheckRun.HeadSHA),
			Workflow:   wf,
			Summary:    summary,
			URL:        linkURL,
			DeliveryID: a.DeliveryID(h),
			Conclusion: conclusion,
		}
		return finalizeGitHubConclusion(ev, conclusion)

	default: // workflow_run
		action := strings.ToLower(strings.TrimSpace(payload.Action))
		if action == "" {
			action = strings.ToLower(strings.TrimSpace(payload.WorkflowRun.Action))
		}
		if action != "" && action != "completed" {
			return &InboundEvent{
				Provider:     a.Name(),
				EventType:    "workflow_run",
				Repo:         repo,
				Status:       InboundStatusIgnored,
				DeliveryID:   a.DeliveryID(h),
				IgnoreReason: "not_completed",
			}, false, nil
		}
		wf := strings.TrimSpace(payload.WorkflowRun.Name)
		if wf == "" {
			wf = strings.TrimSpace(payload.Workflow.Name)
		}
		if wf == "" {
			wf = "ci"
		}
		conclusion := strings.ToLower(strings.TrimSpace(payload.WorkflowRun.Conclusion))
		if conclusion == "" {
			conclusion = strings.ToLower(strings.TrimSpace(payload.WorkflowRun.Status))
		}
		summary := strings.TrimSpace(payload.Summary)
		if summary == "" {
			summary = fmt.Sprintf("GitHub workflow_run %s %s on %s", wf, conclusion, repo)
		}
		ev := &InboundEvent{
			Provider:   a.Name(),
			EventType:  "workflow_run",
			Repo:       repo,
			Branch:     strings.TrimSpace(payload.WorkflowRun.HeadBranch),
			CommitSHA:  strings.TrimSpace(payload.WorkflowRun.HeadSHA),
			Workflow:   wf,
			Summary:    summary,
			URL:        strings.TrimSpace(payload.WorkflowRun.HTMLURL),
			DeliveryID: a.DeliveryID(h),
			Conclusion: conclusion,
		}
		return finalizeGitHubConclusion(ev, conclusion)
	}
}

func finalizeGitHubConclusion(ev *InboundEvent, conclusion string) (*InboundEvent, bool, error) {
	switch conclusion {
	case "success", "passed":
		ev.Status = InboundStatusSuccess
		return ev, true, nil
	case "failure", "timed_out", "action_required", "startup_failure", "error":
		ev.Status = InboundStatusFailure
		return ev, true, nil
	default:
		ev.Status = InboundStatusIgnored
		ev.IgnoreReason = "non_failure"
		return ev, false, nil
	}
}

// --- GitLabInboundAdapter ---

// GitLabInboundAdapter handles GitLab Pipeline Hook and Job Hook webhooks.
type GitLabInboundAdapter struct {
	secretFile string
}

// NewGitLabInboundAdapter returns an InboundEventAdapter for GitLab webhooks.
func NewGitLabInboundAdapter(secretFile string) *GitLabInboundAdapter {
	return &GitLabInboundAdapter{secretFile: strings.TrimSpace(secretFile)}
}

// NewGitLabWebhookProvider constructs a WebhookProvider backed by GitLabInboundAdapter.
func NewGitLabWebhookProvider(secretFile string) WebhookProvider {
	return NewInboundEventProvider(NewGitLabInboundAdapter(secretFile))
}

func (*GitLabInboundAdapter) Name() string { return "gitlab" }

func (*GitLabInboundAdapter) DeliveryID(h http.Header) string {
	return strings.TrimSpace(h.Get("X-Gitlab-Event-UUID"))
}

func (a *GitLabInboundAdapter) VerifySignature(w http.ResponseWriter, r *http.Request, body []byte) bool {
	trimmedSecret, ok := readWebhookSecretFile(w, a.secretFile)
	if !ok {
		return false
	}
	if sig := strings.TrimSpace(r.Header.Get("X-Gitlab-Signature-256")); sig != "" {
		if !strings.HasPrefix(sig, "sha256=") || !notify.VerifyHMACSignature(trimmedSecret, body, sig) {
			writeJSONError(w, http.StatusUnauthorized, "invalid_signature", "webhook HMAC-SHA256 verification failed")
			return false
		}
		return true
	}
	tok := strings.TrimSpace(r.Header.Get("X-Gitlab-Token"))
	if tok == "" || subtle.ConstantTimeCompare([]byte(tok), trimmedSecret) != 1 {
		writeJSONError(w, http.StatusUnauthorized, "invalid_signature", "webhook token verification failed")
		return false
	}
	return true
}

func (a *GitLabInboundAdapter) ParseEvent(h http.Header, body []byte) (*InboundEvent, bool, error) {
	rawEvent := strings.TrimSpace(h.Get("X-Gitlab-Event"))
	eventLower := strings.ToLower(rawEvent)
	if eventLower != "" && eventLower != "pipeline hook" && eventLower != "job hook" {
		return &InboundEvent{
			Provider:     a.Name(),
			EventType:    rawEvent,
			Status:       InboundStatusIgnored,
			DeliveryID:   a.DeliveryID(h),
			IgnoreReason: "unsupported_event",
		}, false, nil
	}

	var payload struct {
		ObjectKind string `json:"object_kind"`
		Project    struct {
			PathWithNamespace string `json:"path_with_namespace"`
			Name              string `json:"name"`
			WebURL            string `json:"web_url"`
		} `json:"project"`
		Repository struct {
			Name     string `json:"name"`
			Homepage string `json:"homepage"`
		} `json:"repository"`
		ObjectAttributes struct {
			ID     json.RawMessage `json:"id"`
			Ref    string          `json:"ref"`
			SHA    string          `json:"sha"`
			Status string          `json:"status"`
			URL    string          `json:"url"`
		} `json:"object_attributes"`
		BuildID            json.RawMessage `json:"build_id"`
		BuildName          string          `json:"build_name"`
		BuildStage         string          `json:"build_stage"`
		BuildStatus        string          `json:"build_status"`
		BuildFailureReason string          `json:"build_failure_reason"`
		Ref                string          `json:"ref"`
		SHA                string          `json:"sha"`
		ProjectName        string          `json:"project_name"`
	}
	if jerr := json.Unmarshal(body, &payload); jerr != nil {
		return nil, false, fmt.Errorf("invalid webhook JSON: %w", jerr)
	}

	kind := strings.ToLower(strings.TrimSpace(payload.ObjectKind))
	isPipeline := eventLower == "pipeline hook" || (eventLower == "" && kind == "pipeline")
	isJob := eventLower == "job hook" || (eventLower == "" && kind == "build")
	if !isPipeline && !isJob {
		return &InboundEvent{
			Provider:     a.Name(),
			EventType:    kind,
			Status:       InboundStatusIgnored,
			DeliveryID:   a.DeliveryID(h),
			IgnoreReason: "unsupported_event",
		}, false, nil
	}

	if isPipeline {
		repo := firstNonEmpty(payload.Project.PathWithNamespace, payload.Project.Name, payload.Repository.Name)
		if repo == "" {
			return nil, false, errors.New("repository name is required")
		}
		branch := strings.TrimSpace(payload.ObjectAttributes.Ref)
		sha := strings.TrimSpace(payload.ObjectAttributes.SHA)
		glStatus := strings.ToLower(strings.TrimSpace(payload.ObjectAttributes.Status))
		linkURL := strings.TrimSpace(payload.ObjectAttributes.URL)
		if linkURL == "" && strings.TrimSpace(payload.Project.WebURL) != "" {
			if pid := strings.Trim(strings.TrimSpace(string(payload.ObjectAttributes.ID)), `"`); pid != "" && pid != "null" {
				linkURL = strings.TrimRight(strings.TrimSpace(payload.Project.WebURL), "/") + "/-/pipelines/" + pid
			}
		}
		summary := fmt.Sprintf("GitLab pipeline %s on %s", glStatus, repo)
		if branch != "" {
			summary = fmt.Sprintf("GitLab pipeline %s on %s (%s)", glStatus, repo, branch)
		}
		ev := &InboundEvent{
			Provider:   a.Name(),
			EventType:  "pipeline",
			Repo:       repo,
			Branch:     branch,
			CommitSHA:  sha,
			Workflow:   "pipeline",
			Summary:    summary,
			URL:        linkURL,
			DeliveryID: a.DeliveryID(h),
		}
		return finalizeGitLabStatus(ev, glStatus)
	}

	// Job Hook ("build")
	repo := firstNonEmpty(payload.Project.PathWithNamespace, payload.ProjectName, payload.Repository.Name, payload.Project.Name)
	if repo == "" {
		return nil, false, errors.New("repository name is required")
	}
	wf := firstNonEmpty(payload.BuildName, payload.BuildStage, "job")
	branch := strings.TrimSpace(payload.Ref)
	sha := strings.TrimSpace(payload.SHA)
	glStatus := strings.ToLower(strings.TrimSpace(payload.BuildStatus))
	linkURL := ""
	baseURL := firstNonEmpty(payload.Project.WebURL, payload.Repository.Homepage)
	if baseURL != "" {
		if bid := strings.Trim(strings.TrimSpace(string(payload.BuildID)), `"`); bid != "" && bid != "null" {
			linkURL = strings.TrimRight(baseURL, "/") + "/-/jobs/" + bid
		}
	}
	summary := fmt.Sprintf("GitLab job %s %s on %s", wf, glStatus, repo)
	if reason := strings.TrimSpace(payload.BuildFailureReason); reason != "" {
		summary = fmt.Sprintf("GitLab job %s %s on %s (%s)", wf, glStatus, repo, reason)
	}
	ev := &InboundEvent{
		Provider:   a.Name(),
		EventType:  "job",
		Repo:       repo,
		Branch:     branch,
		CommitSHA:  sha,
		Workflow:   wf,
		Summary:    summary,
		URL:        linkURL,
		DeliveryID: a.DeliveryID(h),
	}
	return finalizeGitLabStatus(ev, glStatus)
}

func finalizeGitLabStatus(ev *InboundEvent, glStatus string) (*InboundEvent, bool, error) {
	switch glStatus {
	case "success", "passed":
		ev.Status = InboundStatusSuccess
		return ev, true, nil
	case "failed", "failure":
		ev.Status = InboundStatusFailure
		return ev, true, nil
	case "pending", "running", "created", "waiting_for_resource", "preparing", "scheduled":
		ev.Status = InboundStatusIgnored
		ev.IgnoreReason = "not_completed"
		return ev, false, nil
	default:
		ev.Status = InboundStatusIgnored
		ev.IgnoreReason = "non_failure"
		return ev, false, nil
	}
}

// --- GenericInboundAdapter ---

// GenericInboundAdapter handles HMAC-authenticated generic JSON webhooks
// suitable for self-hosted issue trackers, chatops, alerting, or custom integrations.
type GenericInboundAdapter struct {
	secretFile string
}

// NewGenericInboundAdapter returns an InboundEventAdapter for generic JSON webhooks.
func NewGenericInboundAdapter(secretFile string) *GenericInboundAdapter {
	return &GenericInboundAdapter{secretFile: strings.TrimSpace(secretFile)}
}

// NewGenericWebhookProvider constructs a WebhookProvider backed by GenericInboundAdapter.
func NewGenericWebhookProvider(secretFile string) WebhookProvider {
	return NewInboundEventProvider(NewGenericInboundAdapter(secretFile))
}

func (*GenericInboundAdapter) Name() string { return "generic" }

func (*GenericInboundAdapter) DeliveryID(h http.Header) string {
	return strings.TrimSpace(h.Get("X-Ace-Delivery"))
}

func (a *GenericInboundAdapter) VerifySignature(w http.ResponseWriter, r *http.Request, body []byte) bool {
	trimmedSecret, ok := readWebhookSecretFile(w, a.secretFile)
	if !ok {
		return false
	}
	sig := strings.TrimSpace(r.Header.Get("X-Ace-Signature-256"))
	if !notify.VerifyHMACSignature(trimmedSecret, body, sig) {
		writeJSONError(w, http.StatusUnauthorized, "invalid_signature", "webhook HMAC-SHA256 verification failed")
		return false
	}
	return true
}

func (a *GenericInboundAdapter) ParseEvent(h http.Header, body []byte) (*InboundEvent, bool, error) {
	var payload struct {
		Source      string `json:"source"`
		Repo        string `json:"repo"`
		Project     string `json:"project"`
		Workflow    string `json:"workflow"`
		Event       string `json:"event"`
		Branch      string `json:"branch"`
		CommitSHA   string `json:"commit_sha"`
		Status      string `json:"status"`
		Summary     string `json:"summary"`
		URL         string `json:"url"`
		Fingerprint string `json:"fingerprint"`
	}
	if jerr := json.Unmarshal(body, &payload); jerr != nil {
		return nil, false, fmt.Errorf("invalid webhook JSON: %w", jerr)
	}

	repo := firstNonEmpty(payload.Repo, payload.Project, payload.Source)
	if repo == "" {
		return nil, false, errors.New("repo or project is required")
	}
	wf := firstNonEmpty(payload.Workflow, payload.Event, "webhook")
	eventType := firstNonEmpty(payload.Event, h.Get("X-Ace-Event"), "generic")
	rawStatus := strings.ToLower(strings.TrimSpace(payload.Status))
	if rawStatus == "" {
		return nil, false, errors.New("status is required")
	}

	ev := &InboundEvent{
		Provider:         a.Name(),
		EventType:        eventType,
		Repo:             repo,
		Branch:           strings.TrimSpace(payload.Branch),
		CommitSHA:        strings.TrimSpace(payload.CommitSHA),
		Workflow:         wf,
		Summary:          strings.TrimSpace(payload.Summary),
		URL:              strings.TrimSpace(payload.URL),
		DeliveryID:       a.DeliveryID(h),
		FingerprintExtra: strings.TrimSpace(payload.Fingerprint),
	}

	switch rawStatus {
	case "failure", "failed", "error", "critical", "firing", "alert", "unhealthy":
		ev.Status = InboundStatusFailure
		return ev, true, nil
	case "success", "passed", "ok", "resolved", "healthy", "recovered":
		ev.Status = InboundStatusSuccess
		return ev, true, nil
	default:
		ev.Status = InboundStatusIgnored
		ev.IgnoreReason = "non_failure"
		return ev, false, nil
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
