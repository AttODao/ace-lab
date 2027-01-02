package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/procutil"
)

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

// MiddlewareFactory constructs a Middleware from a MiddlewareSpec.
type MiddlewareFactory func(spec config.MiddlewareSpec) (Middleware, error)

var (
	mwFactoryMu sync.RWMutex
	mwFactories = map[string]MiddlewareFactory{
		"http_json":     newSpecMiddleware,
		"command_stdio": newSpecMiddleware,
	}
)

// RegisterMiddlewareFactory registers a custom MiddlewareFactory for kind.
func RegisterMiddlewareFactory(kind string, fn MiddlewareFactory) {
	k := strings.TrimSpace(kind)
	if k == "" || fn == nil {
		return
	}
	mwFactoryMu.Lock()
	mwFactories[k] = fn
	mwFactoryMu.Unlock()
}

type middlewareWarningSink func(mwID, stage string, mctx MiddlewareContext, err error)

type mwWarningKey struct{}

func withMiddlewareWarning(ctx context.Context, fn middlewareWarningSink) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, mwWarningKey{}, fn)
}

func emitMiddlewareWarning(ctx context.Context, mwID, stage string, mctx MiddlewareContext, err error) {
	if ctx == nil {
		return
	}
	if fn, ok := ctx.Value(mwWarningKey{}).(middlewareWarningSink); ok && fn != nil {
		fn(mwID, stage, mctx, err)
	}
}

type specMiddleware struct {
	spec   config.MiddlewareSpec
	client *http.Client
}

func newSpecMiddleware(spec config.MiddlewareSpec) (Middleware, error) {
	return &specMiddleware{
		spec: spec,
		client: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// NewMiddlewareFromSpec instantiates a Middleware from config using registered factories.
func NewMiddlewareFromSpec(spec config.MiddlewareSpec) (Middleware, error) {
	mwFactoryMu.RLock()
	fn, ok := mwFactories[spec.Kind]
	mwFactoryMu.RUnlock()
	if !ok || fn == nil {
		return nil, fmt.Errorf("acp: unsupported middleware kind %q", spec.Kind)
	}
	return fn(spec)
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
		RoleID    string `json:"role_id,omitempty"`
		ModelID   string `json:"model_id,omitempty"`
		Text      string `json:"text"`
	}{
		SessionID: mctx.SessionID,
		TurnSeq:   mctx.TurnSeq,
		Stage:     stage,
		RoleID:    mctx.RoleID,
		ModelID:   mctx.ModelID,
		Text:      text,
	})
	if err != nil {
		return text, fmt.Errorf("%w: %s marshal: %w", ErrMiddlewareFailed, m.spec.ID, err)
	}

	var respBytes []byte
	switch m.spec.Kind {
	case "http_json":
		req, rerr := http.NewRequestWithContext(runCtx, http.MethodPost, m.spec.Endpoint, bytes.NewReader(reqBytes))
		if rerr != nil {
			return m.handleTransportErr(ctx, mctx, stage, text, rerr)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, derr := m.client.Do(req)
		if derr != nil {
			return m.handleTransportErr(ctx, mctx, stage, text, derr)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20+1))
		closeErr := resp.Body.Close()
		if readErr != nil || closeErr != nil {
			return m.handleTransportErr(ctx, mctx, stage, text, errors.Join(readErr, closeErr))
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			excerpt := procutil.TruncateUTF8Bytes(strings.TrimSpace(string(body)), 512)
			return m.handleTransportErr(ctx, mctx, stage, text, fmt.Errorf("HTTP %d: %s", resp.StatusCode, excerpt))
		}
		if len(body) > 4<<20 {
			return m.handleTransportErr(ctx, mctx, stage, text, errors.New("middleware response exceeds 4 MiB limit"))
		}
		respBytes = body
	case "command_stdio":
		if len(m.spec.Command) == 0 {
			return m.handleTransportErr(ctx, mctx, stage, text, errors.New("empty middleware command"))
		}
		cmd := exec.CommandContext(runCtx, m.spec.Command[0], m.spec.Command[1:]...)
		procutil.ConfigureCmdPGID(cmd, 500*time.Millisecond)
		cmd.Stdin = bytes.NewReader(reqBytes)
		stdout := procutil.NewCappedBuffer(4<<20 + 1)
		stderr := procutil.NewCappedBuffer(4096)
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		if rerr := cmd.Run(); rerr != nil {
			excerpt := procutil.TruncateUTF8Bytes(strings.TrimSpace(stderr.String()), 512)
			if runCtx.Err() != nil && !errors.Is(rerr, runCtx.Err()) {
				rerr = errors.Join(runCtx.Err(), rerr)
			}
			return m.handleTransportErr(ctx, mctx, stage, text, fmt.Errorf("%w: %s", rerr, excerpt))
		}
		respBytes = stdout.Bytes()
		if len(respBytes) > 4<<20 {
			return m.handleTransportErr(ctx, mctx, stage, text, errors.New("middleware response exceeds 4 MiB limit"))
		}
	default:
		return m.handleTransportErr(ctx, mctx, stage, text, fmt.Errorf("unsupported middleware kind %q", m.spec.Kind))
	}

	var out struct {
		Text *string `json:"text"`
	}
	if jerr := json.Unmarshal(respBytes, &out); jerr != nil {
		return m.handleTransportErr(ctx, mctx, stage, text, fmt.Errorf("decode middleware response: %w", jerr))
	}
	if out.Text == nil {
		return m.handleTransportErr(ctx, mctx, stage, text, errors.New(`decode middleware response: missing required "text" string field`))
	}
	return *out.Text, nil
}

func (m *specMiddleware) handleTransportErr(ctx context.Context, mctx MiddlewareContext, stage, orig string, err error) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return orig, ctx.Err()
	}
	if m.spec.FailOpen {
		emitMiddlewareWarning(ctx, m.spec.ID, stage, mctx, err)
		return orig, nil
	}
	return orig, fmt.Errorf("%w: %s: %w", ErrMiddlewareFailed, m.spec.ID, err)
}

// MiddlewareChain runs only middlewares explicitly listed in profile.WorkflowPolicy.Middleware.
type MiddlewareChain struct {
	mu        sync.RWMutex
	registry  map[string]Middleware
	OnWarning func(mwID, stage string, mctx MiddlewareContext, err error)
}

// NewMiddlewareChain constructs a MiddlewareChain from instantiated middlewares.
func NewMiddlewareChain(middlewares ...Middleware) *MiddlewareChain {
	reg := make(map[string]Middleware, len(middlewares))
	for _, mw := range middlewares {
		if mw != nil && strings.TrimSpace(mw.ID()) != "" {
			reg[mw.ID()] = mw
		}
	}
	return &MiddlewareChain{registry: reg}
}

// Register adds or replaces a Middleware in the chain's registry.
func (c *MiddlewareChain) Register(mw Middleware) {
	if c == nil || mw == nil || strings.TrimSpace(mw.ID()) == "" {
		return
	}
	c.mu.Lock()
	if c.registry == nil {
		c.registry = make(map[string]Middleware)
	}
	c.registry[mw.ID()] = mw
	c.mu.Unlock()
}

// SetOnWarning safely updates the fail-open warning callback under lock.
func (c *MiddlewareChain) SetOnWarning(fn func(mwID, stage string, mctx MiddlewareContext, err error)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.OnWarning = fn
	c.mu.Unlock()
}

func (c *MiddlewareChain) setOnWarningIfNil(fn func(mwID, stage string, mctx MiddlewareContext, err error)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.OnWarning == nil {
		c.OnWarning = fn
	}
	c.mu.Unlock()
}

func (c *MiddlewareChain) getOnWarning() func(mwID, stage string, mctx MiddlewareContext, err error) {
	c.mu.RLock()
	fn := c.OnWarning
	c.mu.RUnlock()
	return fn
}

func (c *MiddlewareChain) resolveChain(ids []string) ([]Middleware, error) {
	if c == nil {
		return nil, fmt.Errorf("%w: middleware chain is nil for configured middleware %q", ErrMiddlewareFailed, ids[0])
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	resolved := make([]Middleware, 0, len(ids))
	for _, id := range ids {
		mw, ok := c.registry[id]
		if !ok || mw == nil {
			return nil, fmt.Errorf("%w: unregistered middleware %q", ErrMiddlewareFailed, id)
		}
		resolved = append(resolved, mw)
	}
	return resolved, nil
}

// RunPrePrompt executes each configured middleware ID in order over prompt.
// When len(ids) == 0, prompt is returned unchanged. When len(ids) > 0, a nil chain
// or any unregistered middleware ID fails closed with ErrMiddlewareFailed regardless
// of any middleware's FailOpen setting.
func (c *MiddlewareChain) RunPrePrompt(ctx context.Context, ids []string, mctx MiddlewareContext, prompt string) (string, error) {
	if len(ids) == 0 {
		return prompt, nil
	}
	chain, err := c.resolveChain(ids)
	if err != nil {
		return prompt, err
	}
	mctx.Stage = "pre_prompt"
	runCtx := withMiddlewareWarning(ctx, c.getOnWarning())
	cur := prompt
	for _, mw := range chain {
		next, err := mw.PrePrompt(runCtx, mctx, cur)
		if err != nil {
			return cur, err
		}
		cur = next
	}
	return cur, nil
}

// RunPostResponse executes each configured middleware ID in order over response.
// When len(ids) == 0, response is returned unchanged. When len(ids) > 0, a nil chain
// or any unregistered middleware ID fails closed with ErrMiddlewareFailed regardless
// of any middleware's FailOpen setting.
func (c *MiddlewareChain) RunPostResponse(ctx context.Context, ids []string, mctx MiddlewareContext, response string) (string, error) {
	if len(ids) == 0 {
		return response, nil
	}
	chain, err := c.resolveChain(ids)
	if err != nil {
		return response, err
	}
	mctx.Stage = "post_response"
	runCtx := withMiddlewareWarning(ctx, c.getOnWarning())
	cur := response
	for _, mw := range chain {
		next, err := mw.PostResponse(runCtx, mctx, cur)
		if err != nil {
			return cur, err
		}
		cur = next
	}
	return cur, nil
}
