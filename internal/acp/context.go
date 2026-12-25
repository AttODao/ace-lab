package acp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
)

// FormatSystemStateDelta wraps one or more append-only state transition entries.
func FormatSystemStateDelta(items ...string) string {
	var clean []string
	for _, it := range items {
		t := strings.TrimSpace(it)
		if t != "" {
			clean = append(clean, t)
		}
	}
	if len(clean) == 0 {
		return ""
	}
	return "<system-state-delta>\n" + strings.Join(clean, "\n") + "\n</system-state-delta>"
}

// UnattendedDeltaBlock returns the append-only system-state-delta instructing unattended mode behavior.
func UnattendedDeltaBlock() string {
	return `<system-state-delta mode="unattended">
For reversible, non-destructive ambiguities, proceed without halting and emit <autonomous-decision>{"topic":"...","decision":"...","rationale":"...","impact":"low|medium"}</autonomous-decision>. For privileged, destructive, or 2FA boundaries, you MUST still call ace_request_handoff.
</system-state-delta>`
}

// FormatReanchor renders a dynamic tail reanchor template using allowlisted {var} substitutions.
func FormatReanchor(tmpl string, vars map[string]string) string {
	t := strings.TrimSpace(tmpl)
	if t == "" {
		return ""
	}
	rendered := t
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		rendered = strings.ReplaceAll(rendered, "{"+k+"}", vars[k])
	}
	trimmedRendered := strings.TrimSpace(rendered)
	if strings.HasPrefix(trimmedRendered, "<reanchor") && strings.HasSuffix(trimmedRendered, "</reanchor>") {
		return trimmedRendered
	}
	return "<reanchor>\n" + rendered + "\n</reanchor>"
}

// AutonomousDecision represents a validated <autonomous-decision> ledger record.
type AutonomousDecision struct {
	Topic     string `json:"topic"`
	Decision  string `json:"decision"`
	Rationale string `json:"rationale"`
	Impact    string `json:"impact"`
}

var autonomousDecisionRE = regexp.MustCompile(`(?s)<autonomous-decision>\s*(.*?)\s*</autonomous-decision>`)

// ParseAutonomousDecisions extracts and validates all <autonomous-decision> blocks from text.
func ParseAutonomousDecisions(text string) ([]AutonomousDecision, []string) {
	matches := autonomousDecisionRE.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil, nil
	}
	var decisions []AutonomousDecision
	var errs []string
	for i, m := range matches {
		var d AutonomousDecision
		dec := json.NewDecoder(strings.NewReader(m[1]))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&d); err != nil {
			errs = append(errs, fmt.Sprintf("autonomous-decision[%d]: invalid JSON: %v", i, err))
			continue
		}
		if strings.TrimSpace(d.Topic) == "" || strings.TrimSpace(d.Decision) == "" || strings.TrimSpace(d.Rationale) == "" {
			errs = append(errs, fmt.Sprintf("autonomous-decision[%d]: topic, decision, and rationale are required", i))
			continue
		}
		if d.Impact != "low" && d.Impact != "medium" {
			errs = append(errs, fmt.Sprintf("autonomous-decision[%d]: impact %q must be low or medium", i, d.Impact))
			continue
		}
		decisions = append(decisions, d)
	}
	return decisions, errs
}

// MiddlewareContext identifies the turn and stage passed to Middleware plugins.
type MiddlewareContext struct {
	SessionID string
	TurnSeq   int
	Stage     string // "pre_prompt" | "post_response"
	RoleID    string
	ModelID   string
}

// Middleware transforms outgoing user prompt text or final assistant summary text.
type Middleware interface {
	ID() string
	PrePrompt(ctx context.Context, mctx MiddlewareContext, prompt string) (string, error)
	PostResponse(ctx context.Context, mctx MiddlewareContext, response string) (string, error)
}

type specMiddleware struct {
	spec   config.MiddlewareSpec
	client *http.Client
}

// NewMiddlewareFromSpec instantiates an http_json or command_stdio Middleware from config.
func NewMiddlewareFromSpec(spec config.MiddlewareSpec) (Middleware, error) {
	switch spec.Kind {
	case "http_json", "command_stdio":
		return &specMiddleware{
			spec:   spec,
			client: &http.Client{},
		}, nil
	default:
		return nil, fmt.Errorf("acp: unsupported middleware kind %q", spec.Kind)
	}
}

func (m *specMiddleware) ID() string { return m.spec.ID }

func (m *specMiddleware) enabledFor(stage string) bool {
	return m.spec.Stage == "" || m.spec.Stage == "both" || m.spec.Stage == stage
}

func (m *specMiddleware) PrePrompt(ctx context.Context, mctx MiddlewareContext, prompt string) (string, error) {
	if !m.enabledFor("pre_prompt") {
		return prompt, nil
	}
	return m.invoke(ctx, mctx, "pre_prompt", prompt)
}

func (m *specMiddleware) PostResponse(ctx context.Context, mctx MiddlewareContext, response string) (string, error) {
	if !m.enabledFor("post_response") {
		return response, nil
	}
	return m.invoke(ctx, mctx, "post_response", response)
}

func (m *specMiddleware) invoke(ctx context.Context, mctx MiddlewareContext, stage, text string) (string, error) {
	timeout := time.Duration(m.spec.TimeoutS) * time.Second
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	reqBytes, err := json.Marshal(struct {
		SessionID string `json:"session_id"`
		TurnSeq   int    `json:"turn_seq"`
		Stage     string `json:"stage"`
		Text      string `json:"text"`
	}{
		SessionID: mctx.SessionID,
		TurnSeq:   mctx.TurnSeq,
		Stage:     stage,
		Text:      text,
	})
	if err != nil {
		return text, fmt.Errorf("%w: %s marshal: %v", ErrMiddlewareFailed, m.spec.ID, err)
	}

	var respBytes []byte
	switch m.spec.Kind {
	case "http_json":
		req, rerr := http.NewRequestWithContext(runCtx, http.MethodPost, m.spec.Endpoint, bytes.NewReader(reqBytes))
		if rerr != nil {
			return m.handleTransportErr(text, rerr)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, derr := m.client.Do(req)
		if derr != nil {
			return m.handleTransportErr(text, derr)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		closeErr := resp.Body.Close()
		if readErr != nil || closeErr != nil {
			return m.handleTransportErr(text, errors.Join(readErr, closeErr))
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return m.handleTransportErr(text, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
		}
		respBytes = body
	case "command_stdio":
		if len(m.spec.Command) == 0 {
			return m.handleTransportErr(text, errors.New("empty middleware command"))
		}
		cmd := exec.CommandContext(runCtx, m.spec.Command[0], m.spec.Command[1:]...)
		cmd.SysProcAttr = newWorkerSysProcAttr()
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			kerr := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if errors.Is(kerr, syscall.ESRCH) {
				return nil
			}
			return kerr
		}
		cmd.WaitDelay = 500 * time.Millisecond
		cmd.Stdin = bytes.NewReader(reqBytes)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if rerr := cmd.Run(); rerr != nil {
			return m.handleTransportErr(text, fmt.Errorf("%v: %s", rerr, strings.TrimSpace(stderr.String())))
		}
		respBytes = stdout.Bytes()
	}

	var out struct {
		Text string `json:"text"`
	}
	if jerr := json.Unmarshal(respBytes, &out); jerr != nil {
		return m.handleTransportErr(text, fmt.Errorf("decode middleware response: %w", jerr))
	}
	return out.Text, nil
}

func (m *specMiddleware) handleTransportErr(orig string, err error) (string, error) {
	if m.spec.FailOpen {
		return orig, nil
	}
	return orig, fmt.Errorf("%w: %s: %v", ErrMiddlewareFailed, m.spec.ID, err)
}

// MiddlewareChain runs only middlewares explicitly listed in profile.WorkflowPolicy.Middleware.
type MiddlewareChain struct {
	registry map[string]Middleware
}

// NewMiddlewareChain constructs a MiddlewareChain from instantiated middlewares.
func NewMiddlewareChain(middlewares ...Middleware) *MiddlewareChain {
	reg := make(map[string]Middleware, len(middlewares))
	for _, mw := range middlewares {
		if mw != nil {
			reg[mw.ID()] = mw
		}
	}
	return &MiddlewareChain{registry: reg}
}

// RunPrePrompt executes each configured middleware ID in order over prompt.
func (c *MiddlewareChain) RunPrePrompt(ctx context.Context, ids []string, mctx MiddlewareContext, prompt string) (string, error) {
	if c == nil || len(ids) == 0 {
		return prompt, nil
	}
	mctx.Stage = "pre_prompt"
	cur := prompt
	for _, id := range ids {
		mw, ok := c.registry[id]
		if !ok {
			continue
		}
		next, err := mw.PrePrompt(ctx, mctx, cur)
		if err != nil {
			return cur, err
		}
		cur = next
	}
	return cur, nil
}

// RunPostResponse executes each configured middleware ID in order over response.
func (c *MiddlewareChain) RunPostResponse(ctx context.Context, ids []string, mctx MiddlewareContext, response string) (string, error) {
	if c == nil || len(ids) == 0 {
		return response, nil
	}
	mctx.Stage = "post_response"
	cur := response
	for _, id := range ids {
		mw, ok := c.registry[id]
		if !ok {
			continue
		}
		next, err := mw.PostResponse(ctx, mctx, cur)
		if err != nil {
			return cur, err
		}
		cur = next
	}
	return cur, nil
}

var (
	ansiRE     = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	tempPathRE = regexp.MustCompile(`(?:/tmp|/var/tmp|/var/folders)/[^\s:'"]+`)
	isoTSRE    = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`)
	hexPrefRE  = regexp.MustCompile(`(?i)\b0x[0-9a-f]+\b`)
	hexHashRE  = regexp.MustCompile(`(?i)\b[0-9a-f]{12,64}\b`)
	lineColRE  = regexp.MustCompile(`:\d+(?::\d+)?\b`)
	lineNumRE  = regexp.MustCompile(`(?i)\bline\s+\d+\b`)
	wsRE       = regexp.MustCompile(`\s+`)
)

// NormalizeErrorFingerprint normalizes raw error text (first 4 KiB, backed off to a valid UTF-8
// rune boundary) by stripping ANSI escapes, configured and ephemeral temp paths, timestamps,
// hex addresses/hashes, and line/column numbers, returning a deterministic 16-char lowercase hex
// SHA-256 prefix.
func NormalizeErrorFingerprint(raw string, pathsToStrip ...string) string {
	if len(raw) > 4096 {
		cut := 4096
		for cut > 0 && !utf8.RuneStart(raw[cut]) {
			cut--
		}
		raw = raw[:cut]
	}
	s := ansiRE.ReplaceAllString(raw, "")
	if len(pathsToStrip) > 0 {
		sorted := append([]string(nil), pathsToStrip...)
		sort.Slice(sorted, func(i, j int) bool {
			return len(sorted[i]) > len(sorted[j])
		})
		for _, p := range sorted {
			if p != "" {
				s = strings.ReplaceAll(s, p, "<PATH>")
			}
		}
	}
	s = tempPathRE.ReplaceAllString(s, "<PATH>")
	s = isoTSRE.ReplaceAllString(s, "<TS>")
	s = hexPrefRE.ReplaceAllString(s, "<HEX>")
	s = hexHashRE.ReplaceAllString(s, "<HEX>")
	s = lineColRE.ReplaceAllString(s, ":<LINE>")
	s = lineNumRE.ReplaceAllString(s, ":<LINE>")
	s = strings.ToLower(strings.TrimSpace(wsRE.ReplaceAllString(s, " ")))
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// ReplanTracker tracks consecutive identical normalized error fingerprints and emits a
// replan <system-state-delta> when max_same_error_before_replan is reached.
type ReplanTracker struct {
	mu      sync.Mutex
	lastFP  string
	count   int
	maxSame int
}

// NewReplanTracker constructs a ReplanTracker with threshold maxSameErrorBeforeReplan.
func NewReplanTracker(maxSameErrorBeforeReplan int) *ReplanTracker {
	return &ReplanTracker{maxSame: maxSameErrorBeforeReplan}
}

// RecordFailure records an error string and returns (true, fp, delta) when consecutive repeats
// reach max_same_error_before_replan.
func (t *ReplanTracker) RecordFailure(raw string, pathsToStrip ...string) (trigger bool, fp string, delta string) {
	fp = NormalizeErrorFingerprint(raw, pathsToStrip...)
	t.mu.Lock()
	defer t.mu.Unlock()
	if fp == t.lastFP {
		t.count++
	} else {
		t.lastFP = fp
		t.count = 1
	}
	if t.maxSame > 0 && t.count >= t.maxSame {
		return true, fp, FormatSystemStateDelta(fmt.Sprintf(
			"Identical error fingerprint %s repeated %d times. Output a revised <plan> with a new root-cause hypothesis before editing.",
			fp, t.count,
		))
	}
	return false, fp, ""
}

// Reset clears the consecutive error tracking state after a green step or plan revision.
func (t *ReplanTracker) Reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lastFP = ""
	t.count = 0
}

var inlineAPIErrorTokens = []string{
	"api error:",
	"upstream api error",
	"overloaded_error",
	"rate_limit_error",
	"resource_exhausted",
	"invalid_request_error",
	"\"type\":\"api_error\"",
	"\"type\": \"api_error\"",
	"internal_server_error",
}

// DetectInlineAPIError checks whether assistant text contains inline upstream API error poison.
func DetectInlineAPIError(text string) (string, bool) {
	lower := strings.ToLower(text)
	for _, tok := range inlineAPIErrorTokens {
		if strings.Contains(lower, tok) {
			return tok, true
		}
	}
	return "", false
}

// ToolOutput represents one historical tool output inside a TurnRecord.
type ToolOutput struct {
	ToolName  string
	Content   string
	CASSHA256 string // optional bare 64-hex digest if already spilled to CAS
}

// TurnRecord represents a single historical turn used for Stage 1 pruning and replay/handoff prep.
type TurnRecord struct {
	TurnSeq     int
	UserPrompt  string
	Assistant   string
	ToolOutputs []ToolOutput
}

// PruneHistoryStage1 applies zero-LLM Stage 1 pruning strictly to turns where
// turn.TurnSeq < currentTurn - pruneAfterTurns and tool output line count > 20.
// Larger tool outputs are spilled to CAS (when blobStore != nil and not already spilled)
// and replaced with "[Pruned Turn K: N lines, cas:sha256:<64hex>; head/tail 10 lines]".
func PruneHistoryStage1(
	ctx context.Context,
	turns []TurnRecord,
	currentTurn, pruneAfterTurns int,
	blobStore *blobs.Store,
	dbStore *db.Store,
	nowUnix int64,
) ([]TurnRecord, error) {
	cutoff := currentTurn - pruneAfterTurns
	out := make([]TurnRecord, len(turns))
	for i, tr := range turns {
		cp := TurnRecord{
			TurnSeq:     tr.TurnSeq,
			UserPrompt:  tr.UserPrompt,
			Assistant:   tr.Assistant,
			ToolOutputs: make([]ToolOutput, len(tr.ToolOutputs)),
		}
		for j, to := range tr.ToolOutputs {
			if tr.TurnSeq >= cutoff {
				cp.ToolOutputs[j] = to
				continue
			}
			lines := splitLinesNoTrailingEmpty(to.Content)
			if len(lines) <= 20 {
				cp.ToolOutputs[j] = to
				continue
			}
			bareSHA := to.CASSHA256
			if bareSHA != "" {
				norm, err := blobs.NormalizeSHA256Hex(bareSHA)
				if err != nil {
					return nil, fmt.Errorf("acp: invalid tool output sha256: %w", err)
				}
				bareSHA = norm
			} else if blobStore != nil {
				rec, err := blobStore.PutBytes(ctx, []byte(to.Content), "text/plain")
				if err != nil {
					return nil, fmt.Errorf("acp: spill pruned tool output turn %d: %w", tr.TurnSeq, err)
				}
				if dbStore != nil {
					if err := dbStore.RecordAttachment(ctx, rec, nowUnix); err != nil {
						return nil, fmt.Errorf("acp: record pruned tool attachment turn %d: %w", tr.TurnSeq, err)
					}
				}
				bareSHA = rec.SHA256
			} else {
				sum := sha256.Sum256([]byte(to.Content))
				bareSHA = hex.EncodeToString(sum[:])
			}
			head := strings.Join(lines[:10], "\n")
			tail := strings.Join(lines[len(lines)-10:], "\n")
			cp.ToolOutputs[j] = ToolOutput{
				ToolName:  to.ToolName,
				CASSHA256: bareSHA,
				Content: fmt.Sprintf(
					"[Pruned Turn %d: %d lines, cas:sha256:%s; head/tail 10 lines]\n%s\n...\n%s",
					tr.TurnSeq, len(lines), bareSHA, head, tail,
				),
			}
		}
		out[i] = cp
	}
	return out, nil
}

func splitLinesNoTrailingEmpty(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// FormatReplayContext renders Stage 1 pruned history plus optional git status/diff summary
// for retry recovery or session replay.
func FormatReplayContext(turns []TurnRecord, gitStatus, gitDiffStat string) string {
	var b strings.Builder
	b.WriteString("<system-state-delta kind=\"replay\">\n")
	for _, tr := range turns {
		if tr.UserPrompt != "" {
			fmt.Fprintf(&b, "[Turn %d User]: %s\n", tr.TurnSeq, tr.UserPrompt)
		}
		for _, to := range tr.ToolOutputs {
			fmt.Fprintf(&b, "[Turn %d Tool %s]:\n%s\n", tr.TurnSeq, to.ToolName, to.Content)
		}
		if tr.Assistant != "" {
			fmt.Fprintf(&b, "[Turn %d Assistant]: %s\n", tr.TurnSeq, tr.Assistant)
		}
	}
	if strings.TrimSpace(gitStatus) != "" {
		fmt.Fprintf(&b, "[git status --short]:\n%s\n", strings.TrimSpace(gitStatus))
	}
	if strings.TrimSpace(gitDiffStat) != "" {
		fmt.Fprintf(&b, "[git diff --stat]:\n%s\n", strings.TrimSpace(gitDiffStat))
	}
	b.WriteString("</system-state-delta>")
	return b.String()
}
