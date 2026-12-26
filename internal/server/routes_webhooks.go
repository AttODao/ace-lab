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
	"slices"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/notify"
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
	if deliveryID != "" {
		dedupKey = providerName + ":" + deliveryID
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
		s.webhookMu.Unlock()
	}

	sw := &statusCapturingResponseWriter{ResponseWriter: w, status: http.StatusOK}
	provider.VerifyAndHandle(r.Context(), s, sw, r, body)

	if dedupKey != "" && sw.status < http.StatusBadRequest {
		now := s.clock.Now()
		s.webhookMu.Lock()
		for k, exp := range s.webhookDeliveries {
			if !now.Before(exp) {
				delete(s.webhookDeliveries, k)
			}
		}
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
		s.webhookDeliveries[dedupKey] = now.Add(DefaultWebhookDeliveryTTL)
		s.webhookMu.Unlock()
	}
}

type forgejoWebhookProvider struct {
	server *Server
}

func (forgejoWebhookProvider) DeliveryID(h http.Header) string {
	if id := strings.TrimSpace(h.Get("X-Forgejo-Delivery")); id != "" {
		return id
	}
	return strings.TrimSpace(h.Get("X-Gitea-Delivery"))
}

func (p forgejoWebhookProvider) VerifySignature(w http.ResponseWriter, r *http.Request, body []byte) bool {
	if p.server == nil || strings.TrimSpace(p.server.cfg.ForgejoWebhookSecretFile) == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "webhook_not_configured", "webhook secret file is not configured")
		return false
	}
	secPath := strings.TrimSpace(p.server.cfg.ForgejoWebhookSecretFile)
	secret, rerr := os.ReadFile(secPath)
	if rerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "config_error", "failed to read webhook secret file")
		return false
	}
	trimmedSecret := bytes.TrimSpace(secret)
	if len(trimmedSecret) == 0 {
		writeJSONError(w, http.StatusInternalServerError, "config_error", "webhook secret file is empty")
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

func (forgejoWebhookProvider) VerifyAndHandle(ctx context.Context, s *Server, w http.ResponseWriter, r *http.Request, body []byte) {
	event := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forgejo-Event")))
	if event == "" {
		event = strings.ToLower(strings.TrimSpace(r.Header.Get("X-GitHub-Event")))
	}
	if event == "ping" {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"status": "ignored",
			"reason": "ping",
		})
		return
	}
	if event != "" && event != "workflow_run" && event != "check_run" {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"status": "ignored",
			"reason": "unsupported_event",
		})
		return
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
		} `json:"workflow_run"`
		Workflow string `json:"workflow"`
		Summary  string `json:"summary"`
	}
	if jerr := json.Unmarshal(body, &payload); jerr != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid webhook JSON: "+jerr.Error())
		return
	}

	action := strings.ToLower(strings.TrimSpace(payload.Action))
	if action == "" {
		action = strings.ToLower(strings.TrimSpace(payload.WorkflowRun.Action))
	}
	if action != "" && action != "completed" {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"status": "ignored",
			"reason": "not_completed",
		})
		return
	}

	repo := strings.TrimSpace(payload.Repository.FullName)
	if repo == "" {
		repo = strings.TrimSpace(payload.Repository.Name)
	}
	if repo == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "repository name is required")
		return
	}
	wf := strings.TrimSpace(payload.WorkflowRun.Name)
	if wf == "" {
		wf = strings.TrimSpace(payload.Workflow)
	}
	if wf == "" {
		wf = "ci"
	}
	conclusion := strings.ToLower(strings.TrimSpace(payload.WorkflowRun.Conclusion))
	if conclusion == "" {
		conclusion = strings.ToLower(strings.TrimSpace(payload.Conclusion))
	}
	if conclusion == "" {
		conclusion = strings.ToLower(strings.TrimSpace(payload.WorkflowRun.Status))
	}

	jobID := "forgejo:" + repo + ":" + wf
	if conclusion == "success" || conclusion == "passed" {
		_, _, _, _, resolved, ierr := s.ingestIncident(ctx, jobID, "ok", "CI passed", 0, nil, DefaultIncidentCooldownSec)
		if ierr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", ierr.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"status":          "resolved",
			"incident_job_id": jobID,
			"resolved_outbox": resolved,
		})
		return
	}
	if conclusion == "cancelled" || conclusion == "skipped" || conclusion == "neutral" {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"status": "ignored",
			"reason": "non_failure",
		})
		return
	}

	summary := strings.TrimSpace(payload.Summary)
	if summary == "" {
		summary = fmt.Sprintf("CI failure in %s workflow %s", repo, wf)
	}
	fp := "ci:" + repo + ":" + wf + ":" + payload.WorkflowRun.HeadSHA
	status, _, dedup, rollingSID, _, ierr := s.ingestIncident(ctx, jobID, fp, summary, 2, nil, DefaultIncidentCooldownSec)
	if ierr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", ierr.Error())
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

	runIDStr := strings.Trim(strings.TrimSpace(string(payload.WorkflowRun.ID)), `"`)
	var flowRunID string
	if s.flow != nil {
		backend := "local"
		if len(s.cfg.ForgejoReproCommand) == 0 && strings.TrimSpace(s.cfg.Execution.OffloadBrokerURL) != "" {
			backend = "offload"
		}
		reproNodeID := "repro-" + strings.ToLower(ulid.Make().String())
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
				"ACE_FORGEJO_HEAD_SHA":   payload.WorkflowRun.HeadSHA,
				"ACE_FORGEJO_RUN_ID":     runIDStr,
				"ACE_FORGEJO_CONCLUSION": conclusion,
				"ACE_FORGEJO_JOB_ID":     jobID,
				"ACE_FORGEJO_SESSION_ID": rollingSID,
			}
		}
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
				runID := rv.ID
				s.bgWG.Add(1)
				go func() {
					defer s.bgWG.Done()
					if _, eerr := s.flow.ExecuteRun(s.bgCtx, runID); eerr != nil && !errors.Is(eerr, context.Canceled) {
						s.reportErr(eerr)
					}
				}()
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
