package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/oklog/ulid/v2"
)

const maxWebhookDeliveries = 4096

// WebhookProvider handles inbound webhook payloads for a named provider mounted
// at POST /api/v1/webhooks/{provider}.
type WebhookProvider interface {
	DeliveryID(h http.Header) string
	VerifyAndHandle(ctx context.Context, s *Server, w http.ResponseWriter, r *http.Request, body []byte)
}

// WebhookSignatureVerifier is an optional interface implemented by WebhookProvider
// instances that verify request signatures before delivery deduplication.
type WebhookSignatureVerifier interface {
	VerifySignature(w http.ResponseWriter, r *http.Request, body []byte) bool
}

type statusCapturingResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusCapturingResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCapturingResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(p)
}

func (s *Server) registerWebhookRoutes() {
	s.mux.HandleFunc("POST /api/v1/webhooks/{provider}", s.handleWebhook)
}

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	providerName := strings.TrimSpace(r.PathValue("provider"))
	provider, ok := s.webhookProviders[providerName]
	if !ok {
		writeJSONError(w, http.StatusNotFound, "not_found", "webhook provider not found")
		return
	}
	if s.IsDraining() {
		writeJSONError(w, http.StatusServiceUnavailable, "draining", "server is draining; refusing webhook delivery")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, MaxJSONBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "webhook body exceeds 1 MiB limit")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "bad_request", "failed to read webhook body")
		return
	}

	if sv, hasVerifier := provider.(WebhookSignatureVerifier); hasVerifier {
		if !sv.VerifySignature(w, r, body) {
			return
		}
	}

	deliveryID := strings.TrimSpace(provider.DeliveryID(r.Header))
	dedupKey := ""
	var claimExpiry time.Time
	if deliveryID != "" {
		dedupKey = escapeWebhookNamespaceComponent(providerName) + ":" + deliveryID
		now := s.clock.Now()
		s.webhookMu.Lock()
		for k, exp := range s.webhookDeliveries {
			if !now.Before(exp) {
				delete(s.webhookDeliveries, k)
			}
		}
		if exp, seen := s.webhookDeliveries[dedupKey]; seen && now.Before(exp) {
			s.webhookMu.Unlock()
			s.writeJSON(w, http.StatusOK, map[string]any{
				"status":      "deduplicated",
				"delivery_id": deliveryID,
			})
			return
		}
		s.evictWebhookDeliveriesToCapLocked()
		claimExpiry = now.Add(DefaultWebhookDeliveryTTL)
		s.webhookDeliveries[dedupKey] = claimExpiry
		s.webhookMu.Unlock()
	}

	sw := &statusCapturingResponseWriter{ResponseWriter: w, status: http.StatusOK}
	completed := false
	if dedupKey != "" {
		defer func() {
			if !completed {
				s.webhookMu.Lock()
				if cur, exists := s.webhookDeliveries[dedupKey]; exists && cur.Equal(claimExpiry) {
					delete(s.webhookDeliveries, dedupKey)
				}
				s.webhookMu.Unlock()
			}
		}()
	}
	provider.VerifyAndHandle(r.Context(), s, sw, r, body)
	completed = true

	if dedupKey != "" {
		s.webhookMu.Lock()
		if sw.status >= http.StatusBadRequest {
			if cur, exists := s.webhookDeliveries[dedupKey]; exists && cur.Equal(claimExpiry) {
				delete(s.webhookDeliveries, dedupKey)
			}
		} else {
			now := s.clock.Now()
			for k, exp := range s.webhookDeliveries {
				if !now.Before(exp) {
					delete(s.webhookDeliveries, k)
				}
			}
			newExpiry := now.Add(DefaultWebhookDeliveryTTL)
			if cur, exists := s.webhookDeliveries[dedupKey]; !exists {
				s.evictWebhookDeliveriesToCapLocked()
				s.webhookDeliveries[dedupKey] = newExpiry
			} else if !cur.After(newExpiry) {
				s.webhookDeliveries[dedupKey] = newExpiry
			}
		}
		s.webhookMu.Unlock()
	}
}

func (s *Server) evictWebhookDeliveriesToCapLocked() {
	for len(s.webhookDeliveries) >= maxWebhookDeliveries {
		var oldestKey string
		var oldestExp time.Time
		first := true
		for k, exp := range s.webhookDeliveries {
			if first || exp.Before(oldestExp) {
				oldestKey = k
				oldestExp = exp
				first = false
			}
		}
		if first {
			break
		}
		delete(s.webhookDeliveries, oldestKey)
	}
}

// escapeWebhookNamespaceComponent encodes a single ':'-delimited webhook namespace
// component injectively. Because url.PathEscape percent-encodes '%' as "%25" and leaves
// ':' unescaped, replacing ':' with "%3A" guarantees a strictly injective, ':'-free encoding.
func escapeWebhookNamespaceComponent(s string) string {
	return strings.ReplaceAll(url.PathEscape(s), ":", "%3A")
}

type forgejoWebhookProvider struct {
	server *Server
}

func (p forgejoWebhookProvider) adapter() InboundEventAdapter {
	secPath := ""
	if p.server != nil {
		secPath = p.server.cfg.ForgejoWebhookSecretFile
	}
	return NewForgejoInboundAdapter(secPath)
}

func (p forgejoWebhookProvider) DeliveryID(h http.Header) string {
	return p.adapter().DeliveryID(h)
}

func (p forgejoWebhookProvider) VerifySignature(w http.ResponseWriter, r *http.Request, body []byte) bool {
	return p.adapter().VerifySignature(w, r, body)
}

func (p forgejoWebhookProvider) VerifyAndHandle(ctx context.Context, s *Server, w http.ResponseWriter, r *http.Request, body []byte) {
	(&inboundEventProvider{adapter: p.adapter()}).VerifyAndHandle(ctx, s, w, r, body)
}

func (s *Server) handleNormalizedInboundEvent(ctx context.Context, w http.ResponseWriter, providerName string, ev *InboundEvent, handled bool) {
	providerName = strings.TrimSpace(providerName)
	if providerName == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "webhook provider name is required")
		return
	}
	if !handled || ev == nil || ev.Status == InboundStatusIgnored {
		reason := "ignored"
		if ev != nil {
			if cleaned := sanitizeWebhookIdentifier(ev.IgnoreReason, 64); cleaned != "" {
				reason = cleaned
			}
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"status": "ignored",
			"reason": reason,
		})
		return
	}

	repo := sanitizeWebhookIdentifier(ev.Repo, maxWebhookIdentRunes)
	if repo == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "repository name is required")
		return
	}
	wf := sanitizeWebhookIdentifier(ev.Workflow, maxWebhookIdentRunes)
	if wf == "" {
		if providerName == "generic" {
			wf = "webhook"
		} else {
			wf = "ci"
		}
	}
	branch := sanitizeWebhookIdentifier(ev.Branch, maxWebhookIdentRunes)
	sha := sanitizeWebhookIdentifier(ev.CommitSHA, maxWebhookIdentRunes)
	fpExtra := sanitizeWebhookIdentifier(ev.FingerprintExtra, maxWebhookIdentRunes)
	eventType := sanitizeWebhookIdentifier(ev.EventType, maxWebhookIdentRunes)
	runID := sanitizeWebhookIdentifier(ev.RunID, maxWebhookIdentRunes)
	conclusion := sanitizeWebhookIdentifier(ev.Conclusion, maxWebhookIdentRunes)
	safeURL := sanitizeWebhookURL(ev.URL, maxWebhookURLRunes)
	summary := sanitizeWebhookSummary(ev.Summary, maxWebhookSummaryRunes)

	// Namespace prefix is always derived from the route-matched registered providerName,
	// never from adapter self-report or untrusted payload fields.
	var jobID, fp string
	if providerName == "forgejo" {
		jobID = "forgejo:" + repo + ":" + wf
		fp = "ci:" + repo + ":" + wf + ":" + sha
	} else {
		escProvider := escapeWebhookNamespaceComponent(providerName)
		escRepo := escapeWebhookNamespaceComponent(repo)
		escWF := escapeWebhookNamespaceComponent(wf)
		escSHA := escapeWebhookNamespaceComponent(sha)
		jobID = escProvider + ":" + escRepo + ":" + escWF
		fp = "ci:" + escProvider + ":" + escRepo + ":" + escWF + ":" + escSHA
		if fpExtra != "" {
			fp += ":" + escapeWebhookNamespaceComponent(fpExtra)
		}
	}

	if ev.Status == InboundStatusSuccess {
		_, _, _, _, resolved, ierr := s.ingestIncident(ctx, jobID, "ok", "CI passed", 0, nil, DefaultIncidentCooldownSec)
		if ierr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", procutil.ScrubSecrets(ierr.Error()))
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"status":          "resolved",
			"incident_job_id": jobID,
			"resolved_outbox": resolved,
		})
		return
	}
	if ev.Status != InboundStatusFailure {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"status": "ignored",
			"reason": "non_failure",
		})
		return
	}

	if summary == "" {
		summary = fmt.Sprintf("CI failure in %s workflow %s", repo, wf)
	}
	if safeURL != "" && !strings.Contains(summary, safeURL) {
		summary = procutil.TruncateRunes(summary+" ("+safeURL+")", maxWebhookSummaryRunes)
	}

	status, _, dedup, rollingSID, _, ierr := s.ingestIncident(ctx, jobID, fp, summary, 2, nil, DefaultIncidentCooldownSec)
	if ierr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", procutil.ScrubSecrets(ierr.Error()))
		return
	}
	if dedup {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"status":             "deduplicated",
			"incident_job_id":    jobID,
			"rolling_session_id": rollingSID,
		})
		return
	}

	var flowRunID string
	if s.flow != nil {
		if nodeSpec, launch := s.buildInboundReproNodeSpec(providerName, repo, branch, wf, sha, eventType, ev.Status, safeURL, runID, conclusion, jobID, rollingSID); launch {
			rv, ferr := s.flow.CreateRun(ctx, flow.RunSpec{
				OriginSessionID: &rollingSID,
				Title:           "CI Repro: " + repo + " / " + wf,
				Nodes:           []flow.NodeSpec{nodeSpec},
			})
			if ferr != nil {
				s.reportErr(ferr)
			} else {
				flowRunID = rv.ID
				if !s.fixtureMode {
					runIDCopy := rv.ID
					s.bgWG.Add(1)
					go func() {
						defer s.bgWG.Done()
						if _, eerr := s.flow.ExecuteRun(s.bgCtx, runIDCopy); eerr != nil && !errors.Is(eerr, context.Canceled) {
							s.reportErr(eerr)
						}
					}()
				}
			}
		}
	}
	s.writeJSON(w, http.StatusAccepted, map[string]any{
		"status":             status,
		"incident_job_id":    jobID,
		"rolling_session_id": rollingSID,
		"flow_run_id":        flowRunID,
	})
}

func (s *Server) buildInboundReproNodeSpec(providerName, repo, branch, wf, sha, eventType, status, safeURL, runID, conclusion, jobID, rollingSID string) (flow.NodeSpec, bool) {
	reproNodeID := "repro-" + strings.ToLower(ulid.Make().String())
	if providerName == "forgejo" {
		backend := "local"
		if len(s.cfg.ForgejoReproCommand) == 0 && strings.TrimSpace(s.cfg.Execution.OffloadBrokerURL) != "" {
			backend = "offload"
		}
		nodeSpec := flow.NodeSpec{
			ID:         reproNodeID,
			Kind:       flow.NodeKindExec,
			LockClass:  "light",
			Backend:    backend,
			Title:      "Reproduce " + wf,
			PromptSpec: "echo ci-repro-queued",
		}
		if len(s.cfg.ForgejoReproCommand) > 0 {
			nodeSpec.Argv = slices.Clone(s.cfg.ForgejoReproCommand)
			nodeSpec.PromptSpec = strings.Join(s.cfg.ForgejoReproCommand, " ")
			nodeSpec.Env = map[string]string{
				"ACE_FORGEJO_REPO":       repo,
				"ACE_FORGEJO_WORKFLOW":   wf,
				"ACE_FORGEJO_HEAD_SHA":   sha,
				"ACE_FORGEJO_RUN_ID":     runID,
				"ACE_FORGEJO_CONCLUSION": conclusion,
				"ACE_FORGEJO_JOB_ID":     jobID,
				"ACE_FORGEJO_SESSION_ID": rollingSID,
			}
		}
		return nodeSpec, true
	}

	var enabled bool
	var reproCmd string
	switch providerName {
	case "github":
		enabled = s.cfg.GitHubReproEnabled
		reproCmd = strings.TrimSpace(s.cfg.GitHubReproCommand)
	case "gitlab":
		enabled = s.cfg.GitLabReproEnabled
		reproCmd = strings.TrimSpace(s.cfg.GitLabReproCommand)
	case "generic":
		enabled = s.cfg.GenericReproEnabled
		reproCmd = strings.TrimSpace(s.cfg.GenericReproCommand)
	}
	if !enabled || reproCmd == "" {
		return flow.NodeSpec{}, false
	}

	nodeSpec := flow.NodeSpec{
		ID:         reproNodeID,
		Kind:       flow.NodeKindExec,
		LockClass:  "light",
		Backend:    "local",
		Title:      "Reproduce " + wf,
		PromptSpec: reproCmd,
		Env: map[string]string{
			"ACE_WEBHOOK_PROVIDER":   providerName,
			"ACE_WEBHOOK_EVENT":      eventType,
			"ACE_WEBHOOK_REPO":       repo,
			"ACE_WEBHOOK_BRANCH":     branch,
			"ACE_WEBHOOK_WORKFLOW":   wf,
			"ACE_WEBHOOK_COMMIT_SHA": sha,
			"ACE_WEBHOOK_STATUS":     status,
			"ACE_WEBHOOK_URL":        safeURL,
			"ACE_WEBHOOK_JOB_ID":     jobID,
			"ACE_WEBHOOK_SESSION_ID": rollingSID,
		},
	}
	return nodeSpec, true
}
