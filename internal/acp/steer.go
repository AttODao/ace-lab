package acp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/gitlock"
)

// SanitizeSessionID converts an arbitrary session/conversation ID into a safe single
// path component containing only [A-Za-z0-9._-] bytes. Whenever sanitization alters
// the trimmed ID or exceeds 96 bytes, it truncates the safe prefix to <= 96 bytes and
// appends "_<16-hex-sha256>" to prevent collisions and ENAMETOOLONG.
func SanitizeSessionID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		sum := sha256.Sum256([]byte(raw))
		return "sid_" + hex.EncodeToString(sum[:8])
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	sanitized := b.String()
	if sanitized == "." || sanitized == ".." {
		sum := sha256.Sum256([]byte(raw))
		return "sid_" + hex.EncodeToString(sum[:8])
	}
	if trimmed != sanitized || len(sanitized) > 96 {
		prefix := sanitized
		if len(prefix) > 96 {
			prefix = prefix[:96]
		}
		sum := sha256.Sum256([]byte(raw))
		return prefix + "_" + hex.EncodeToString(sum[:8])
	}
	return sanitized
}

// CleanupSessionRuntimeDir removes per-session --add-dir hooks, default passthrough JSON,
// and any unconsumed steer queue file (under its persistent .queue.lock).
func CleanupSessionRuntimeDir(ctx context.Context, runtimeDir, steerDir, sessionID, acpSessionID string) error {
	var errs []error
	if strings.TrimSpace(runtimeDir) != "" && strings.TrimSpace(sessionID) != "" {
		safeSID := SanitizeSessionID(sessionID)
		addDir := filepath.Join(runtimeDir, "add-dirs", safeSID)
		if err := os.RemoveAll(addDir); err != nil {
			errs = append(errs, fmt.Errorf("acp: remove add-dir %s: %w", addDir, err))
		}
		ptFile := filepath.Join(runtimeDir, "passthrough", safeSID+".json")
		if err := os.Remove(ptFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("acp: remove passthrough %s: %w", ptFile, err))
		}
	}
	if serr := CleanupSteerQueueOnly(ctx, runtimeDir, steerDir, acpSessionID); serr != nil {
		errs = append(errs, serr)
	}
	return errors.Join(errs...)
}

// CleanupSteerQueueOnly removes only the session's unconsumed steer .queue file under its
// sidecar lock, leaving shared --add-dir hooks and passthrough files intact.
func CleanupSteerQueueOnly(ctx context.Context, runtimeDir, steerDir, acpSessionID string) error {
	if strings.TrimSpace(steerDir) == "" && strings.TrimSpace(runtimeDir) != "" {
		steerDir = filepath.Join(runtimeDir, "steer")
	}
	if strings.TrimSpace(steerDir) == "" || strings.TrimSpace(acpSessionID) == "" {
		return nil
	}
	queuePath, lockPath := steerPaths(steerDir, acpSessionID)
	// Only acquire sidecar lock if the queue file exists (avoid creating stray .lock files for unused sessions).
	if _, serr := os.Stat(queuePath); serr == nil {
		baseCtx := context.Background()
		if ctx != nil {
			baseCtx = context.WithoutCancel(ctx)
		}
		lockCtx, cancel := context.WithTimeout(baseCtx, 2*time.Second)
		lerr := gitlock.WithFileLock(lockCtx, lockPath, func() error {
			if rerr := os.Remove(queuePath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				return fmt.Errorf("acp: remove steer queue %s: %w", queuePath, rerr)
			}
			return nil
		})
		cancel()
		if lerr != nil {
			return lerr
		}
	} else if !errors.Is(serr, os.ErrNotExist) {
		return fmt.Errorf("acp: stat steer queue %s: %w", queuePath, serr)
	}
	return nil
}

// WorkerIPCEnv returns the canonical ACE_LAB_* env pairs injected into both
// the ACP worker subprocess cmd.Env and mcpServers["ace"].env.
func WorkerIPCEnv(ipcSock, ipcToken, sessionID, steerDir string) []EnvPair {
	return []EnvPair{
		{Name: "ACE_LAB_IPC_SOCK", Value: ipcSock},
		{Name: "ACE_LAB_IPC_TOKEN", Value: ipcToken},
		{Name: "ACE_LAB_SESSION_ID", Value: sessionID},
		{Name: "ACE_LAB_STEER_DIR", Value: steerDir},
	}
}

func steerPaths(steerDir, acpSessionID string) (queuePath, lockPath string) {
	safe := SanitizeSessionID(acpSessionID)
	queuePath = filepath.Join(steerDir, safe+".queue")
	lockPath = queuePath + ".lock"
	return queuePath, lockPath
}

// SteerOptions controls optional per-entry behavior of a queued mid-turn steer.
type SteerOptions struct {
	// NoContinueOnStop marks the entry as ephemeral: an active worker still receives the
	// injected SystemMessage, but a stopping worker is not forced to continue the turn and
	// the Stop hook discards the entry instead of reopening a finished turn.
	NoContinueOnStop bool
}

// SteerEntry is one JSONL line in <steerDir>/<safe_acp_sid>.queue. Legacy lines written as
// {"text":"..."} decode with NoContinueOnStop=false.
type SteerEntry struct {
	Text             string `json:"text"`
	NoContinueOnStop bool   `json:"no_continue_on_stop,omitempty"`
}

// EnqueueSteerWithOptions appends one SteerEntry JSONL line to <steerDir>/<safe_acp_sid>.queue
// while holding syscall.Flock(LOCK_EX) on the separate persistent sidecar lockfile <queue>.lock.
func EnqueueSteerWithOptions(ctx context.Context, steerDir, acpSessionID, text string, opts SteerOptions) error {
	if strings.TrimSpace(steerDir) == "" || strings.TrimSpace(acpSessionID) == "" {
		return errors.New("acp: steerDir and acpSessionID are required")
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("acp: steer text must not be empty")
	}
	queuePath, lockPath := steerPaths(steerDir, acpSessionID)
	line, err := json.Marshal(SteerEntry{Text: text, NoContinueOnStop: opts.NoContinueOnStop})
	if err != nil {
		return fmt.Errorf("acp: marshal steer entry: %w", err)
	}
	line = append(line, '\n')

	return gitlock.WithFileLock(ctx, lockPath, func() (retErr error) {
		qf, oerr := os.OpenFile(queuePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if oerr != nil {
			return fmt.Errorf("acp: open steer queue %s: %w", queuePath, oerr)
		}
		defer func() {
			if cerr := qf.Close(); cerr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("acp: close steer queue: %w", cerr))
			}
		}()
		if _, werr := qf.Write(line); werr != nil {
			return fmt.Errorf("acp: write steer queue: %w", werr)
		}
		if serr := qf.Sync(); serr != nil {
			return fmt.Errorf("acp: sync steer queue: %w", serr)
		}
		return nil
	})
}

// EnqueueSteer appends {"text":"..."}\n to <steerDir>/<safe_acp_sid>.queue while holding
// syscall.Flock(LOCK_EX) on the separate persistent sidecar lockfile <queue>.lock.
func EnqueueSteer(ctx context.Context, steerDir, acpSessionID, text string) error {
	return EnqueueSteerWithOptions(ctx, steerDir, acpSessionID, text, SteerOptions{})
}

// DrainSteerQueueEntries acquires the persistent sidecar lock <queue>.lock, reads all non-empty
// JSONL SteerEntry lines from <steerDir>/<safe_acp_sid>.queue, unlinks <queue> while
// holding LOCK_EX, and returns the drained entries (returning nil, nil when the queue file
// does not exist). Legacy {"text":"..."} lines decode with NoContinueOnStop=false.
func DrainSteerQueueEntries(ctx context.Context, steerDir, acpSessionID string) ([]SteerEntry, error) {
	if strings.TrimSpace(steerDir) == "" || strings.TrimSpace(acpSessionID) == "" {
		return nil, nil
	}
	queuePath, lockPath := steerPaths(steerDir, acpSessionID)
	var entries []SteerEntry
	err := gitlock.WithFileLock(ctx, lockPath, func() error {
		qf, oerr := os.Open(queuePath)
		if errors.Is(oerr, os.ErrNotExist) {
			return nil
		}
		if oerr != nil {
			return fmt.Errorf("acp: open steer queue for drain: %w", oerr)
		}
		scanner := bufio.NewScanner(qf)
		scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			var item SteerEntry
			if jerr := json.Unmarshal(line, &item); jerr != nil {
				cerr := qf.Close()
				return errors.Join(fmt.Errorf("acp: decode steer line: %w", jerr), cerr)
			}
			if item.Text != "" {
				entries = append(entries, item)
			}
		}
		scanErr := scanner.Err()
		closeErr := qf.Close()
		if scanErr != nil {
			return errors.Join(fmt.Errorf("acp: scan steer queue: %w", scanErr), closeErr)
		}
		if closeErr != nil {
			return fmt.Errorf("acp: close steer queue: %w", closeErr)
		}
		// Unlink .queue while still holding LOCK_EX on the separate persistent .queue.lock.
		if rerr := os.Remove(queuePath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return fmt.Errorf("acp: unlink drained steer queue: %w", rerr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// DrainSteerQueue drains and unlinks the session queue and returns every drained entry text.
func DrainSteerQueue(ctx context.Context, steerDir, acpSessionID string) ([]string, error) {
	entries, err := DrainSteerQueueEntries(ctx, steerDir, acpSessionID)
	if err != nil {
		return nil, err
	}
	var texts []string
	for _, entry := range entries {
		if entry.Text != "" {
			texts = append(texts, entry.Text)
		}
	}
	return texts, nil
}

// DrainSteerQueueForContinuation drains and unlinks the session queue but returns only the
// entries allowed to force a continuation (!NoContinueOnStop). Ephemeral wrap-up steers
// (NoContinueOnStop=true) are discarded so they can never reopen a finished turn or trigger
// a phantom follow-up session/prompt.
func DrainSteerQueueForContinuation(ctx context.Context, steerDir, acpSessionID string) ([]string, error) {
	entries, err := DrainSteerQueueEntries(ctx, steerDir, acpSessionID)
	if err != nil {
		return nil, err
	}
	var texts []string
	for _, entry := range entries {
		if entry.NoContinueOnStop {
			continue
		}
		if entry.Text != "" {
			texts = append(texts, entry.Text)
		}
	}
	return texts, nil
}

type steerInjectSystemMessage struct {
	SystemMessage string `json:"systemMessage"`
}

type steerInjectStep struct {
	SystemMessage steerInjectSystemMessage `json:"systemMessage"`
}

type steerInvocationResponse struct {
	InjectSteps         []steerInjectStep `json:"injectSteps"`
	TerminationBehavior string            `json:"terminationBehavior,omitempty"`
}

type steerStopResponse struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

func readSteerHookConversationID(stdin io.Reader, hookLabel string) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil {
		return "", fmt.Errorf("acp: read %s stdin: %w", hookLabel, err)
	}
	var req struct {
		ConversationID    string `json:"conversationId"`
		ConversationIDAlt string `json:"conversation_id"`
		SessionID         string `json:"sessionId"`
		SessionIDAlt      string `json:"session_id"`
		Params            *struct {
			ConversationID    string `json:"conversationId"`
			ConversationIDAlt string `json:"conversation_id"`
			SessionID         string `json:"sessionId"`
			SessionIDAlt      string `json:"session_id"`
		} `json:"params"`
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if jerr := json.Unmarshal(raw, &req); jerr != nil {
			return "", fmt.Errorf("acp: decode %s stdin: %w", hookLabel, jerr)
		}
	}
	for _, cand := range []string{req.ConversationID, req.ConversationIDAlt, req.SessionID, req.SessionIDAlt} {
		if trimmed := strings.TrimSpace(cand); trimmed != "" {
			return trimmed, nil
		}
	}
	if req.Params != nil {
		for _, cand := range []string{req.Params.ConversationID, req.Params.ConversationIDAlt, req.Params.SessionID, req.Params.SessionIDAlt} {
			if trimmed := strings.TrimSpace(cand); trimmed != "" {
				return trimmed, nil
			}
		}
	}
	return "", nil
}

func notifySteerDrainedIPC(ctx context.Context, acpSessionID string, texts []string) {
	sock := strings.TrimSpace(os.Getenv("ACE_LAB_IPC_SOCK"))
	token := strings.TrimSpace(os.Getenv("ACE_LAB_IPC_TOKEN"))
	sid := strings.TrimSpace(os.Getenv("ACE_LAB_SESSION_ID"))
	if sock == "" || sid == "" || len(texts) == 0 {
		return
	}
	acpSID := strings.TrimSpace(acpSessionID)
	payload, err := json.Marshal(struct {
		Texts          []string `json:"texts"`
		ConversationID string   `json:"conversationId,omitempty"`
		SessionID      string   `json:"sessionId,omitempty"`
	}{
		Texts:          texts,
		ConversationID: acpSID,
		SessionID:      acpSID,
	})
	if err != nil {
		return
	}
	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = ctx
	}
	reqCtx, cancel := context.WithTimeout(baseCtx, time.Second)
	defer cancel()

	client := &http.Client{
		Timeout: time.Second,
		Transport: &http.Transport{
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(dctx, "unix", sock)
			},
		},
	}
	defer client.CloseIdleConnections()

	hreq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://unix"+SteerDrainedIPCPath, bytes.NewReader(payload))
	if err != nil {
		return
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Authorization", "Bearer "+token)
	hreq.Header.Set("X-Ace-Session-ID", sid)

	resp, err := client.Do(hreq)
	if err != nil {
		return
	}
	_, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	closeErr := resp.Body.Close()
	if copyErr != nil || closeErr != nil {
		return
	}
}

func runInvocationSteerHook(ctx context.Context, stdin io.Reader, stdout io.Writer, steerDir, hookLabel, terminationBehavior string) error {
	if strings.TrimSpace(steerDir) == "" {
		steerDir = os.Getenv("ACE_LAB_STEER_DIR")
	}
	convID, err := readSteerHookConversationID(stdin, hookLabel)
	if err != nil {
		return err
	}
	if strings.TrimSpace(steerDir) == "" || convID == "" {
		_, werr := io.WriteString(stdout, "{}\n")
		return werr
	}

	entries, err := DrainSteerQueueEntries(ctx, steerDir, convID)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		_, werr := io.WriteString(stdout, "{}\n")
		return werr
	}
	texts := make([]string, 0, len(entries))
	continuationTexts := make([]string, 0, len(entries))
	forceContinue := false
	for _, entry := range entries {
		if entry.Text != "" {
			texts = append(texts, entry.Text)
			if !entry.NoContinueOnStop {
				continuationTexts = append(continuationTexts, entry.Text)
			}
		}
		if !entry.NoContinueOnStop {
			forceContinue = true
		}
	}
	if len(texts) == 0 {
		_, werr := io.WriteString(stdout, "{}\n")
		return werr
	}
	// Report only non-ephemeral steers to the daemon: ephemeral wrap-up steers
	// (NoContinueOnStop) must never leak into ms.attemptSteers via RecordSteerDrained.
	if len(continuationTexts) > 0 {
		notifySteerDrainedIPC(ctx, convID, continuationTexts)
	}

	// Ephemeral wrap-up steers (NoContinueOnStop) are still injected so an active worker
	// sees them, but when every drained entry is ephemeral we omit terminationBehavior so a
	// stopping worker is never forced to continue the finished turn.
	effectiveTermination := terminationBehavior
	if !forceContinue {
		effectiveTermination = ""
	}

	msg := "[User mid-turn steer]: " + strings.Join(texts, "\n")
	resp := steerInvocationResponse{
		InjectSteps: []steerInjectStep{{
			SystemMessage: steerInjectSystemMessage{SystemMessage: msg},
		}},
		TerminationBehavior: effectiveTermination,
	}
	out, merr := json.Marshal(resp)
	if merr != nil {
		return fmt.Errorf("acp: marshal %s response: %w", hookLabel, merr)
	}
	out = append(out, '\n')
	_, werr := stdout.Write(out)
	return werr
}

// RunPreInvocationHook reads {"conversationId":"<acp_sid>"} from stdin, drains and unlinks
// <steerDir>/<safe_acp_sid>.queue under <queue>.lock LOCK_EX, and writes the injectSteps payload
// (or "{}" when empty) to stdout without emitting an empty terminationBehavior field.
func RunPreInvocationHook(ctx context.Context, stdin io.Reader, stdout io.Writer, steerDir string) error {
	return runInvocationSteerHook(ctx, stdin, stdout, steerDir, "pre-invocation", "")
}

// RunPostInvocationHook reads {"conversationId":"<acp_sid>"} from stdin, drains and unlinks
// <steerDir>/<safe_acp_sid>.queue under <queue>.lock LOCK_EX, and writes the injectSteps payload
// with terminationBehavior="force_continue" (or "{}" when empty) to stdout.
func RunPostInvocationHook(ctx context.Context, stdin io.Reader, stdout io.Writer, steerDir string) error {
	return runInvocationSteerHook(ctx, stdin, stdout, steerDir, "post-invocation", "force_continue")
}

const stopCheckIPCTimeout = 1500 * time.Millisecond

type stopHookInput struct {
	SessionID          string `json:"sessionId"`
	SessionIDAlt       string `json:"session_id"`
	ConversationID     string `json:"conversationId"`
	ConversationIDAlt  string `json:"conversation_id"`
	TerminationReason  string `json:"terminationReason"`
	ContinuationActive bool   `json:"continuationActive"`
	ExecutionNum       int    `json:"executionNum"`
	FullyIdle          *bool  `json:"fullyIdle"`
	Error              string `json:"error"`
	Params             *struct {
		SessionID         string `json:"sessionId"`
		SessionIDAlt      string `json:"session_id"`
		ConversationID    string `json:"conversationId"`
		ConversationIDAlt string `json:"conversation_id"`
	} `json:"params"`
}

func (in stopHookInput) effectiveConversationID() string {
	for _, cand := range []string{in.ConversationID, in.ConversationIDAlt, in.SessionID, in.SessionIDAlt} {
		if trimmed := strings.TrimSpace(cand); trimmed != "" {
			return trimmed
		}
	}
	if in.Params != nil {
		for _, cand := range []string{in.Params.ConversationID, in.Params.ConversationIDAlt, in.Params.SessionID, in.Params.SessionIDAlt} {
			if trimmed := strings.TrimSpace(cand); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// QueryStopVerificationIPC queries POST /internal/ipc/stop-check over ipcSock with a 1.5s
// timeout and constant-time bearer auth, failing open ("", "", false) on any error.
func QueryStopVerificationIPC(ipcSock, bearerToken, sessionID, terminationReason string, executionNum int) (decision, reason string, ok bool) {
	return queryStopVerificationIPC(context.Background(), ipcSock, bearerToken, sessionID, sessionID, terminationReason, executionNum)
}

func queryStopVerificationIPC(
	ctx context.Context,
	ipcSock, bearerToken, headerSessionID, bodySessionID, terminationReason string,
	executionNum int,
) (decision, reason string, ok bool) {
	sock := strings.TrimSpace(ipcSock)
	if sock == "" {
		return "", "", false
	}
	bodySID := strings.TrimSpace(bodySessionID)
	headerSID := strings.TrimSpace(headerSessionID)
	if bodySID == "" {
		bodySID = headerSID
	}
	if headerSID == "" {
		headerSID = bodySID
	}
	payload, err := json.Marshal(StopCheckRequest{
		SessionID:         bodySID,
		TerminationReason: strings.TrimSpace(terminationReason),
		ExecutionNum:      executionNum,
	})
	if err != nil {
		return "", "", false
	}
	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = ctx
	}
	reqCtx, cancel := context.WithTimeout(baseCtx, stopCheckIPCTimeout)
	defer cancel()

	client := &http.Client{
		Timeout: stopCheckIPCTimeout,
		Transport: &http.Transport{
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(dctx, "unix", sock)
			},
		},
	}
	defer client.CloseIdleConnections()

	hreq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://unix"+StopCheckIPCPath, bytes.NewReader(payload))
	if err != nil {
		return "", "", false
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(bearerToken))
	if headerSID != "" {
		hreq.Header.Set("X-Ace-Session-ID", headerSID)
	}

	resp, err := client.Do(hreq)
	if err != nil {
		return "", "", false
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxHookBodyBytes))
	closeErr := resp.Body.Close()
	if readErr != nil || closeErr != nil {
		return "", "", false
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", false
	}
	var out StopCheckResponse
	if jerr := json.Unmarshal(body, &out); jerr != nil {
		return "", "", false
	}
	dec := strings.TrimSpace(out.Decision)
	if dec != "allow" && dec != "continue" {
		return "", "", false
	}
	return dec, strings.TrimSpace(out.Reason), true
}

// RunStopHook parses the Stop hook stdin JSON, first draining any queued mid-turn steers
// (when terminationReason != "USER_CANCELED") and otherwise querying /internal/ipc/stop-check
// strictly when idle, un-errored, non-continuation, executionNum == 0, and terminationReason
// is "" or "NO_TOOL_CALL". Emits {"decision":"continue","reason":"..."} or "{}" (fail-open).
func RunStopHook(ctx context.Context, stdin io.Reader, stdout io.Writer, steerDir string) error {
	if strings.TrimSpace(steerDir) == "" {
		steerDir = os.Getenv("ACE_LAB_STEER_DIR")
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, maxHookBodyBytes))
	if err != nil {
		return fmt.Errorf("acp: read stop-hook stdin: %w", err)
	}
	var in stopHookInput
	if len(bytes.TrimSpace(raw)) > 0 {
		if jerr := json.Unmarshal(raw, &in); jerr != nil {
			return fmt.Errorf("acp: decode stop-hook stdin: %w", jerr)
		}
	}

	convID := in.effectiveConversationID()
	termReason := strings.TrimSpace(in.TerminationReason)

	// Step 1: Unless the user canceled, drain any file-backed mid-turn steers first.
	// Only entries allowed to force a continuation are returned; unconsumed ephemeral
	// wrap-up steers (NoContinueOnStop) are discarded instead of reopening the turn.
	if termReason != "USER_CANCELED" && strings.TrimSpace(steerDir) != "" && convID != "" {
		texts, derr := DrainSteerQueueForContinuation(ctx, steerDir, convID)
		if derr != nil {
			return derr
		}
		if len(texts) > 0 {
			notifySteerDrainedIPC(ctx, convID, texts)
			resp := steerStopResponse{
				Decision: "continue",
				Reason:   "[User mid-turn steer]: " + strings.Join(texts, "\n"),
			}
			out, merr := json.Marshal(resp)
			if merr != nil {
				return fmt.Errorf("acp: marshal stop-hook response: %w", merr)
			}
			out = append(out, '\n')
			_, werr := stdout.Write(out)
			return werr
		}
	}

	// Step 2: Query StopCheck IPC strictly on clean idle end-of-turn stops (fail-open).
	ipcSock := strings.TrimSpace(os.Getenv("ACE_LAB_IPC_SOCK"))
	fullyIdle := in.FullyIdle == nil || *in.FullyIdle
	if (termReason == "NO_TOOL_CALL" || termReason == "") &&
		!in.ContinuationActive &&
		in.ExecutionNum == 0 &&
		fullyIdle &&
		strings.TrimSpace(in.Error) == "" &&
		ipcSock != "" {
		ipcToken := strings.TrimSpace(os.Getenv("ACE_LAB_IPC_TOKEN"))
		headerSID := strings.TrimSpace(os.Getenv("ACE_LAB_SESSION_ID"))
		if headerSID == "" {
			headerSID = convID
		}
		bodySID := convID
		if bodySID == "" {
			bodySID = headerSID
		}
		if headerSID != "" {
			if decision, reason, ok := queryStopVerificationIPC(ctx, ipcSock, ipcToken, headerSID, bodySID, termReason, in.ExecutionNum); ok && decision == "continue" && reason != "" {
				resp := steerStopResponse{
					Decision: "continue",
					Reason:   reason,
				}
				out, merr := json.Marshal(resp)
				if merr != nil {
					return fmt.Errorf("acp: marshal stop-hook response: %w", merr)
				}
				out = append(out, '\n')
				_, werr := stdout.Write(out)
				return werr
			}
		}
	}

	_, werr := io.WriteString(stdout, "{}\n")
	return werr
}
