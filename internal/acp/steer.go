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

// EnqueueSteer appends {"text":"..."}\n to <steerDir>/<safe_acp_sid>.queue while holding
// syscall.Flock(LOCK_EX) on the separate persistent sidecar lockfile <queue>.lock.
func EnqueueSteer(ctx context.Context, steerDir, acpSessionID, text string) error {
	if strings.TrimSpace(steerDir) == "" || strings.TrimSpace(acpSessionID) == "" {
		return errors.New("acp: steerDir and acpSessionID are required")
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("acp: steer text must not be empty")
	}
	queuePath, lockPath := steerPaths(steerDir, acpSessionID)
	line, err := json.Marshal(struct {
		Text string `json:"text"`
	}{Text: text})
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

// RunPreInvocationHook reads {"conversationId":"<acp_sid>"} from stdin, drains and unlinks
// <steerDir>/<safe_acp_sid>.queue under <queue>.lock LOCK_EX, and writes the injectSteps payload
// (or "{}" when empty) to stdout.
func RunPreInvocationHook(ctx context.Context, stdin io.Reader, stdout io.Writer, steerDir string) error {
	if strings.TrimSpace(steerDir) == "" {
		steerDir = os.Getenv("ACE_LAB_STEER_DIR")
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil {
		return fmt.Errorf("acp: read pre-invocation stdin: %w", err)
	}
	var req struct {
		ConversationID string `json:"conversationId"`
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if jerr := json.Unmarshal(raw, &req); jerr != nil {
			return fmt.Errorf("acp: decode pre-invocation stdin: %w", jerr)
		}
	}
	if strings.TrimSpace(steerDir) == "" || strings.TrimSpace(req.ConversationID) == "" {
		_, werr := io.WriteString(stdout, "{}\n")
		return werr
	}

	queuePath, lockPath := steerPaths(steerDir, req.ConversationID)
	var texts []string
	err = gitlock.WithFileLock(ctx, lockPath, func() (retErr error) {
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
			var item struct {
				Text string `json:"text"`
			}
			if jerr := json.Unmarshal(line, &item); jerr != nil {
				cerr := qf.Close()
				return errors.Join(fmt.Errorf("acp: decode steer line: %w", jerr), cerr)
			}
			if item.Text != "" {
				texts = append(texts, item.Text)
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
		return err
	}

	if len(texts) == 0 {
		_, werr := io.WriteString(stdout, "{}\n")
		return werr
	}
	msg := "[User mid-turn steer]: " + strings.Join(texts, "\n")
	resp := struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
		TerminationBehavior string `json:"terminationBehavior"`
	}{
		TerminationBehavior: "",
	}
	step := struct {
		SystemMessage struct {
			SystemMessage string `json:"systemMessage"`
		} `json:"systemMessage"`
	}{}
	step.SystemMessage.SystemMessage = msg
	resp.InjectSteps = append(resp.InjectSteps, step)

	out, merr := json.Marshal(resp)
	if merr != nil {
		return fmt.Errorf("acp: marshal pre-invocation response: %w", merr)
	}
	out = append(out, '\n')
	_, werr := stdout.Write(out)
	return werr
}
