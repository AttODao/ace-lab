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
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/oklog/ulid/v2"
)

const (
	defaultOpenAIMaxConcurrent = 8
	defaultOpenAIMaxTokens     = 32768
	defaultOpenAIReadOnlyToks  = 16384
	defaultOpenAIMaxToolSteps  = 100
	defaultOpenAIReadOnlySteps = 25
	openAIMaxSSELineBytes      = 4 << 20
	openAIMaxRetries           = 3
	openAIMaxSteerFollowups    = 5
	openAILoopGuardWindow      = 12
	openAIMaxParallelTools     = 4
	openAIErrorBodyMaxBytes    = 8 * 1024
)

var (
	errSSELineTooLong = errors.New("acp: openai_http SSE line exceeds 4 MiB limit")
	// errOpenAIPreHeaderTimeout marks a retryable transport timeout raised before the
	// provider sent any response headers (for example Transport.ResponseHeaderTimeout).
	errOpenAIPreHeaderTimeout = errors.New("acp: openai_http response header timeout")

	openAIReservedSessionIDHeaders = map[string]bool{
		"authorization":     true,
		"x-api-key":         true,
		"host":              true,
		"content-length":    true,
		"content-type":      true,
		"transfer-encoding": true,
	}
	openAIReservedExtraHeaders = map[string]bool{
		"authorization":     true,
		"x-api-key":         true,
		"host":              true,
		"content-length":    true,
		"transfer-encoding": true,
	}
)

type openAIHTTPEngineLimiter struct {
	sem    chan struct{}
	maxRPM int
	clock  config.Clock

	rpmMu    sync.Mutex
	nextSlot time.Time

	keyMu      sync.Mutex
	keyPath    string
	keyModTime time.Time
	keySize    int64
	keyValue   string
	keyLoaded  bool
	// keyCacheGen is bumped on every explicit invalidation; keyEntryGen records the
	// generation at which the cached entry was loaded so the cache key covers it.
	keyCacheGen uint64
	keyEntryGen uint64
}

func newOpenAIHTTPEngineLimiter(maxConcurrent, maxRPM int, clock config.Clock) *openAIHTTPEngineLimiter {
	if maxConcurrent <= 0 {
		maxConcurrent = defaultOpenAIMaxConcurrent
	}
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	if clock == nil {
		clock = config.RealClock{}
	}
	return &openAIHTTPEngineLimiter{
		sem:    make(chan struct{}, maxConcurrent),
		maxRPM: maxRPM,
		clock:  clock,
	}
}

func (l *openAIHTTPEngineLimiter) acquireConcurrency(ctx context.Context) (func(), error) {
	if l == nil || cap(l.sem) == 0 {
		return func() {}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case l.sem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-l.sem
			return nil, err
		}
		var once sync.Once
		return func() {
			once.Do(func() {
				<-l.sem
			})
		}, nil
	}
}

func (l *openAIHTTPEngineLimiter) waitRPM(ctx context.Context) error {
	if l == nil || l.maxRPM <= 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	interval := time.Minute / time.Duration(l.maxRPM)
	if interval <= 0 {
		interval = time.Nanosecond
	}
	for {
		l.rpmMu.Lock()
		now := l.clock.Now()
		if l.nextSlot.IsZero() || !now.Before(l.nextSlot) {
			l.nextSlot = now.Add(interval)
			l.rpmMu.Unlock()
			return nil
		}
		wait := l.nextSlot.Sub(now)
		timerCh := l.clock.After(wait)
		l.rpmMu.Unlock()

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timerCh:
		}
	}
}

func (l *openAIHTTPEngineLimiter) loadAPIKey(rawPath string) (string, error) {
	if rawPath == "" {
		return "", nil
	}
	p := strings.TrimSpace(rawPath)
	if p == "" || strings.ContainsRune(rawPath, 0) {
		return "", errors.New("acp: openai_http api_key_file is invalid")
	}
	info, err := os.Stat(p)
	if err != nil {
		l.invalidateKeyCacheForPath(p)
		return "", fmt.Errorf("acp: stat api_key_file %q: %w", p, err)
	}
	modTime := info.ModTime()
	size := info.Size()

	l.keyMu.Lock()
	if l.keyLoaded && l.keyEntryGen == l.keyCacheGen && l.keyPath == p && l.keyModTime.Equal(modTime) && l.keySize == size {
		val := l.keyValue
		l.keyMu.Unlock()
		return val, nil
	}
	l.keyMu.Unlock()

	raw, err := os.ReadFile(p)
	if err != nil {
		l.invalidateKeyCacheForPath(p)
		return "", fmt.Errorf("acp: read api_key_file %q: %w", p, err)
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		l.invalidateKeyCacheForPath(p)
		return "", fmt.Errorf("acp: api_key_file %q is empty", p)
	}
	l.keyMu.Lock()
	l.keyPath = p
	l.keyModTime = modTime
	l.keySize = size
	l.keyValue = key
	l.keyLoaded = true
	l.keyEntryGen = l.keyCacheGen
	l.keyMu.Unlock()
	return key, nil
}

// invalidateKeyCache drops the cached credential and bumps the cache generation so any
// in-flight reader that already observed the old generation must reload from disk.
func (l *openAIHTTPEngineLimiter) invalidateKeyCache() {
	l.keyMu.Lock()
	l.keyCacheGen++
	l.keyLoaded = false
	l.keyValue = ""
	l.keyPath = ""
	l.keyMu.Unlock()
}

func (l *openAIHTTPEngineLimiter) invalidateKeyCacheForPath(path string) {
	l.keyMu.Lock()
	if l.keyPath == path {
		l.keyCacheGen++
		l.keyLoaded = false
		l.keyValue = ""
	}
	l.keyMu.Unlock()
}

// managedCredentialEngineIDPattern constrains managed credential file names to a
// conservative, path-safe character set so engine IDs can never escape the credentials dir.
var managedCredentialEngineIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

// ResolveManagedCredentialPath returns the managed credential file path
// <credentialsDir>/<engineID>.key after validating engineID.
func ResolveManagedCredentialPath(credentialsDir, engineID string) (string, error) {
	dir := strings.TrimSpace(credentialsDir)
	if dir == "" {
		return "", errors.New("acp: managed credentials dir is required")
	}
	if !managedCredentialEngineIDPattern.MatchString(engineID) {
		return "", fmt.Errorf("acp: invalid managed credential engine id %q", engineID)
	}
	return filepath.Join(dir, engineID+".key"), nil
}

// ResolveEffectiveAPIKeyFile prefers the managed per-engine credential file over the
// externally configured api_key_file. The managed file wins only when it exists as a
// regular, non-symlink file with non-zero size; otherwise externalPath is returned as-is.
func ResolveEffectiveAPIKeyFile(managedDir, engineID, externalPath string) string {
	if strings.TrimSpace(managedDir) == "" {
		return externalPath
	}
	managed, err := ResolveManagedCredentialPath(managedDir, engineID)
	if err != nil {
		return externalPath
	}
	info, lerr := os.Lstat(managed)
	if lerr != nil {
		return externalPath
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return externalPath
	}
	return managed
}

// WithManagedCredentialsDir configures the directory holding managed per-engine
// credential files (<dir>/<engineID>.key) used by the openai_http driver.
func WithManagedCredentialsDir(dir string) ManagerOption {
	return func(m *WorkerManager) {
		if m == nil {
			return
		}
		m.managedCredentialsDir = strings.TrimSpace(dir)
	}
}

func (m *WorkerManager) getManagedCredentialsDir() string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	dir := m.managedCredentialsDir
	m.mu.Unlock()
	return dir
}

// InvalidateAPIKeyCache drops cached api_key_file contents for engineID so the next
// request re-reads the credential from disk. An empty engineID invalidates every limiter.
func (m *WorkerManager) InvalidateAPIKeyCache(engineID string) {
	if m == nil {
		return
	}
	target := strings.TrimSpace(engineID)
	m.openAIHTTPMu.Lock()
	defer m.openAIHTTPMu.Unlock()
	for key, lim := range m.openAIHTTPLimiters {
		if lim == nil {
			continue
		}
		if target == "" || key == target {
			lim.invalidateKeyCache()
		}
	}
}

// openAIResponseHeaderTimeout bounds the wait for response headers on an
// openai_http request. It tracks the configured engine activity timeout,
// clamped to [180s, 300s], so a silent proxy/provider hang fails fast enough
// to be retried while long-thinking models still get time to emit headers.
func openAIResponseHeaderTimeout(spec config.EngineSpec) time.Duration {
	if spec.ActivityTimeoutS <= 0 {
		return 180 * time.Second
	}
	d := time.Duration(spec.ActivityTimeoutS) * time.Second
	if d > 300*time.Second {
		d = 300 * time.Second
	}
	if d < 180*time.Second {
		d = 180 * time.Second
	}
	return d
}

func (m *WorkerManager) getOpenAIHTTPResources(engineID string, spec config.EngineSpec, clock config.Clock) (*http.Client, *openAIHTTPEngineLimiter) {
	if clock == nil {
		clock = config.RealClock{}
	}
	maxConc := spec.MaxConcurrentRequests
	if maxConc <= 0 {
		maxConc = defaultOpenAIMaxConcurrent
	}
	key := strings.TrimSpace(engineID)
	if key == "" {
		key = strings.TrimSpace(spec.Endpoint)
	}
	if key == "" {
		key = OpenAIHTTPDriverKind
	}

	m.openAIHTTPMu.Lock()
	defer m.openAIHTTPMu.Unlock()
	if m.openAIHTTPClients == nil {
		m.openAIHTTPClients = make(map[string]*http.Client)
	}
	if m.openAIHTTPLimiters == nil {
		m.openAIHTTPLimiters = make(map[string]*openAIHTTPEngineLimiter)
	}

	client := m.openAIHTTPClient
	if client == nil {
		client = m.openAIHTTPClients[key]
		if client == nil {
			tr := &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          100,
				MaxIdleConnsPerHost:   max(maxConc*2, 16),
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   15 * time.Second,
				ExpectContinueTimeout: 1 * time.Second,
				// Bound the wait for response headers so a silent proxy/provider hang fails
				// fast and gets retried instead of burning the whole turn timeout.
				ResponseHeaderTimeout: openAIResponseHeaderTimeout(spec),
			}
			client = &http.Client{Transport: tr}
			m.openAIHTTPClients[key] = client
		}
	}

	lim := m.openAIHTTPLimiters[key]
	if lim == nil {
		lim = newOpenAIHTTPEngineLimiter(maxConc, spec.MaxRPM, clock)
		m.openAIHTTPLimiters[key] = lim
	}
	return client, lim
}

func (m *WorkerManager) newOpenAIHTTPDriver(_ context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error) {
	if _, err := openAIChatCompletionsURL(cfg.EngineSpec.Endpoint); err != nil {
		return nil, err
	}
	clock := limits.Clock
	if clock == nil {
		if m != nil && m.clock != nil {
			clock = m.clock
		} else {
			clock = config.RealClock{}
		}
	}
	limits.Clock = clock
	if limits.ActivityTimeout <= 0 {
		limits.ActivityTimeout = DefaultActivityTimeout
	}
	var client *http.Client
	var lim *openAIHTTPEngineLimiter
	if m != nil {
		client, lim = m.getOpenAIHTTPResources(cfg.EngineID, cfg.EngineSpec, clock)
	} else {
		client = &http.Client{}
		lim = newOpenAIHTTPEngineLimiter(cfg.EngineSpec.MaxConcurrentRequests, cfg.EngineSpec.MaxRPM, clock)
	}
	effort := ""
	if cfg.EngineSpec.SupportsReasoningEffort {
		effort = strings.TrimSpace(cfg.Effort)
	}
	return &openAIHTTPDriver{
		manager:         m,
		cfg:             cfg,
		limits:          limits,
		clock:           clock,
		client:          client,
		limiter:         lim,
		lastUsed:        clock.Now(),
		unattended:      cfg.UnattendedMode,
		effort:          effort,
		effortFallbacks: make(map[openAIEffortFallbackKey]string),
		sessions:        make(map[string]*openAIHTTPSession),
	}, nil
}

func (m *WorkerManager) sessionTurnSeq(sessionID string) int {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return 0
	}
	m.mu.Lock()
	ms := m.sessions[sessionID]
	m.mu.Unlock()
	if ms == nil {
		return 0
	}
	ms.steerMu.Lock()
	seq := ms.turnSeq
	ms.steerMu.Unlock()
	return seq
}

func (m *WorkerManager) sessionIsRunning(sessionID string) bool {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	m.mu.Lock()
	ms := m.sessions[sessionID]
	m.mu.Unlock()
	if ms == nil {
		return false
	}
	ms.mu.Lock()
	running := ms.running
	ms.mu.Unlock()
	return running
}

func (m *WorkerManager) sessionLiveStrictReadOnly(cfg SessionConfig) bool {
	if m != nil && strings.TrimSpace(cfg.SessionID) != "" {
		m.mu.Lock()
		ms := m.sessions[cfg.SessionID]
		m.mu.Unlock()
		if ms != nil {
			ms.mu.Lock()
			cfg = ms.cfg
			ms.mu.Unlock()
		}
	}
	return strings.TrimSpace(cfg.Mode) == "ask_plan" ||
		strings.TrimSpace(cfg.Profile.EditStrategy.Mode) == "read_only" ||
		strings.TrimSpace(cfg.PolicyContext.Mode) == "ask_plan" ||
		strings.TrimSpace(cfg.PolicyContext.EditStrategyMode) == "read_only"
}

func openAIChatCompletionsURL(endpoint string) (string, error) {
	base := strings.TrimSpace(endpoint)
	if base == "" {
		return "", errors.New("acp: openai_http endpoint is empty")
	}
	trimmed := strings.TrimRight(base, "/")
	if strings.HasSuffix(trimmed, "/chat/completions") {
		return trimmed, nil
	}
	return trimmed + "/chat/completions", nil
}

func validateOpenAIHeaderName(name string, reserved map[string]bool) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("acp: openai_http header name is empty")
	}
	for _, r := range name {
		if r == 0 || r == '\r' || r == '\n' || unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("acp: openai_http header name %q contains invalid characters", name)
		}
	}
	if reserved[strings.ToLower(name)] {
		return fmt.Errorf("acp: openai_http header %q is reserved", name)
	}
	return nil
}

func validateOpenAIHeaderValue(name, val string) error {
	for _, r := range val {
		if r == 0 || r == '\r' || r == '\n' {
			return fmt.Errorf("acp: openai_http header %q value contains CR, LF, or NUL", name)
		}
	}
	return nil
}

type openAIToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}

type openAIToolDef struct {
	Type     string             `json:"type"`
	Function openAIToolFunction `json:"function"`
}

type openAIFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAIToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Function openAIFunctionCall `json:"function"`
}

type openAIImageURL struct {
	URL string `json:"url"`
}

type openAIContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL *openAIImageURL `json:"image_url,omitempty"`
}

type openAIMessage struct {
	Role             string
	ContentText      string
	ContentParts     []openAIContentPart
	HasContent       bool
	ReasoningContent *string
	ToolCalls        []openAIToolCall
	ToolCallID       string
}

func (m openAIMessage) MarshalJSON() ([]byte, error) {
	if len(m.ContentParts) > 0 {
		return json.Marshal(struct {
			Role             string              `json:"role"`
			Content          []openAIContentPart `json:"content"`
			ReasoningContent *string             `json:"reasoning_content,omitempty"`
			ToolCalls        []openAIToolCall    `json:"tool_calls,omitempty"`
			ToolCallID       string              `json:"tool_call_id,omitempty"`
		}{
			Role:             m.Role,
			Content:          m.ContentParts,
			ReasoningContent: m.ReasoningContent,
			ToolCalls:        m.ToolCalls,
			ToolCallID:       m.ToolCallID,
		})
	}
	if m.Role == "tool" || m.Role == "user" || m.Role == "system" || m.HasContent || len(m.ToolCalls) == 0 {
		return json.Marshal(struct {
			Role             string           `json:"role"`
			Content          string           `json:"content"`
			ReasoningContent *string          `json:"reasoning_content,omitempty"`
			ToolCalls        []openAIToolCall `json:"tool_calls,omitempty"`
			ToolCallID       string           `json:"tool_call_id,omitempty"`
		}{
			Role:             m.Role,
			Content:          m.ContentText,
			ReasoningContent: m.ReasoningContent,
			ToolCalls:        m.ToolCalls,
			ToolCallID:       m.ToolCallID,
		})
	}
	return json.Marshal(struct {
		Role             string           `json:"role"`
		Content          *string          `json:"content,omitempty"`
		ReasoningContent *string          `json:"reasoning_content,omitempty"`
		ToolCalls        []openAIToolCall `json:"tool_calls,omitempty"`
		ToolCallID       string           `json:"tool_call_id,omitempty"`
	}{
		Role:             m.Role,
		ReasoningContent: m.ReasoningContent,
		ToolCalls:        m.ToolCalls,
		ToolCallID:       m.ToolCallID,
	})
}

type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIChatRequest struct {
	Model           string               `json:"model"`
	Messages        []openAIMessage      `json:"messages"`
	Stream          bool                 `json:"stream"`
	StreamOptions   *openAIStreamOptions `json:"stream_options,omitempty"`
	MaxTokens       int                  `json:"max_tokens,omitempty"`
	Tools           []openAIToolDef      `json:"tools,omitempty"`
	ToolChoice      string               `json:"tool_choice,omitempty"`
	ReasoningEffort string               `json:"reasoning_effort,omitempty"`
}

type openAIUsageWire struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	TotalTokens         int64 `json:"total_tokens"`
	PromptCacheHitToks  int64 `json:"prompt_cache_hit_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

type openAISSEToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments,omitempty"`
	} `json:"function"`
}

type openAISSEChunk struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role             string                   `json:"role,omitempty"`
			Content          string                   `json:"content,omitempty"`
			ReasoningContent string                   `json:"reasoning_content,omitempty"`
			ToolCalls        []openAISSEToolCallDelta `json:"tool_calls,omitempty"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *openAIUsageWire `json:"usage,omitempty"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error,omitempty"`
}

type openAIHTTPSession struct {
	providerSID   string
	modelID       string
	systemPrompt  string
	tools         []openAIToolDef
	messages      []openAIMessage
	lastTurnSeq   int
	callbacks     WorkerCallbacks
	activeTurn    bool
	activeCancel  context.CancelFunc
	pendingSteers []SteerEntry
}

type openAIEffortFallbackKey struct {
	model  string
	effort string
}

type openAIHTTPDriver struct {
	manager *WorkerManager
	cfg     SessionConfig
	limits  DriverLimits
	clock   config.Clock
	client  *http.Client
	limiter *openAIHTTPEngineLimiter

	mu               sync.Mutex
	closed           bool
	lastUsed         time.Time
	unattended       bool
	effort           string
	effortFallbacks  map[openAIEffortFallbackKey]string
	turnSeq          int
	turnSeqSet       bool
	turnMaxSteps     int
	turnMaxCost      float64
	turnWrapUpMargin time.Duration
	activeActivityCh chan struct{}
	sessions         map[string]*openAIHTTPSession
}

func (d *openAIHTTPDriver) resolveCachedEffort(model, requestedEffort string) string {
	req := strings.TrimSpace(requestedEffort)
	if d == nil || req == "" {
		return req
	}
	key := openAIEffortFallbackKey{
		model:  strings.TrimSpace(model),
		effort: strings.ToLower(req),
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if cached, ok := d.effortFallbacks[key]; ok {
		return cached
	}
	return req
}

func (d *openAIHTTPDriver) cacheFallbackEffort(model, requestedEffort, effectiveEffort string) {
	req := strings.TrimSpace(requestedEffort)
	if d == nil || req == "" {
		return
	}
	key := openAIEffortFallbackKey{
		model:  strings.TrimSpace(model),
		effort: strings.ToLower(req),
	}
	d.mu.Lock()
	if d.effortFallbacks == nil {
		d.effortFallbacks = make(map[openAIEffortFallbackKey]string)
	}
	d.effortFallbacks[key] = strings.TrimSpace(effectiveEffort)
	d.mu.Unlock()
}

type pendingSteerDrainer interface {
	DrainPendingSteers(providerSID string) []string
}

// effectiveAPIKeyFile resolves the credential file used for this driver's engine: the
// managed per-engine credential file wins over the engine's api_key_file when present.
func (d *openAIHTTPDriver) effectiveAPIKeyFile() string {
	managedDir := ""
	if d.manager != nil {
		managedDir = d.manager.getManagedCredentialsDir()
	}
	return ResolveEffectiveAPIKeyFile(managedDir, d.cfg.EngineID, d.cfg.EngineSpec.APIKeyFile)
}

var (
	_ EngineDriver         = (*openAIHTTPDriver)(nil)
	_ inProcessHTTPDriver  = (*openAIHTTPDriver)(nil)
	_ driverHealthChecker  = (*openAIHTTPDriver)(nil)
	_ UnattendedSetter     = (*openAIHTTPDriver)(nil)
	_ EffortUpdater        = (*openAIHTTPDriver)(nil)
	_ EffortInspector      = (*openAIHTTPDriver)(nil)
	_ activityNotifier     = (*openAIHTTPDriver)(nil)
	_ pendingSteerDrainer  = (*openAIHTTPDriver)(nil)
	_ ephemeralSteerDriver = (*openAIHTTPDriver)(nil)
)

func (d *openAIHTTPDriver) PID() int              { return 0 }
func (d *openAIHTTPDriver) IsInProcessHTTP() bool { return true }

func (d *openAIHTTPDriver) Alive() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.closed
}

func (d *openAIHTTPDriver) LastUsed() time.Time {
	if d == nil {
		return time.Time{}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastUsed
}

// now returns the driver clock's current time, falling back to the wall clock when no
// injectable clock is configured. It is the time source for the per-turn TurnController.
func (d *openAIHTTPDriver) now() time.Time {
	if d != nil && d.clock != nil {
		return d.clock.Now()
	}
	return time.Now()
}

func (d *openAIHTTPDriver) Touch() {
	if d == nil {
		return
	}
	now := d.clock.Now()
	d.mu.Lock()
	d.lastUsed = now
	d.mu.Unlock()
}

func (d *openAIHTTPDriver) NotifyActivity() {
	if d == nil {
		return
	}
	d.Touch()
	d.mu.Lock()
	ch := d.activeActivityCh
	d.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (d *openAIHTTPDriver) SetUnattended(v bool) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.unattended = v
	d.mu.Unlock()
}

func (d *openAIHTTPDriver) SetEffort(ctx context.Context, _ string, effort string) error {
	if d == nil {
		return ErrWorkerClosed
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ErrWorkerClosed
	}
	if !d.cfg.EngineSpec.SupportsReasoningEffort {
		return nil
	}
	trimmed := strings.TrimSpace(effort)
	if trimmed != "" {
		d.effort = trimmed
	}
	return nil
}

func (d *openAIHTTPDriver) CurrentEffort(_ string) string {
	if d == nil {
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.cfg.EngineSpec.SupportsReasoningEffort {
		return ""
	}
	return d.effort
}

func (d *openAIHTTPDriver) SetTurnOptions(turnSeq, maxToolSteps int, maxCostUSD float64) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.turnSeq = turnSeq
	d.turnSeqSet = true
	d.turnMaxSteps = maxToolSteps
	d.turnMaxCost = maxCostUSD
	d.mu.Unlock()
}

func (d *openAIHTTPDriver) SetTurnWrapUpMargin(dur time.Duration) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.turnWrapUpMargin = dur
	d.mu.Unlock()
}

func (d *openAIHTTPDriver) buildFrozenTools() []openAIToolDef {
	if d.cfg.DisableAllTools {
		return nil
	}
	defs := d.manager.toolDefsForConfig(d.cfg)
	if len(defs) == 0 {
		return nil
	}
	sorted := append([]mcp.ToolDefinition(nil), defs...)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Name < sorted[j].Name
	})
	tools := make([]openAIToolDef, 0, len(sorted))
	for _, def := range sorted {
		params := def.InputSchema
		if params == nil {
			params = map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			}
		}
		tools = append(tools, openAIToolDef{
			Type: "function",
			Function: openAIToolFunction{
				Name:        def.Name,
				Description: def.Description,
				Parameters:  params,
			},
		})
	}
	return tools
}

func (d *openAIHTTPDriver) NewSession(ctx context.Context, p DriverSessionParams) (string, error) {
	if d == nil {
		return "", ErrWorkerClosed
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	providerSID := ulid.Make().String()
	tools := d.buildFrozenTools()
	var msgs []openAIMessage
	if p.StaticPrefix != "" {
		msgs = append(msgs, openAIMessage{
			Role:        "system",
			ContentText: p.StaticPrefix,
			HasContent:  true,
		})
	}
	cb := p.Callbacks
	if cb.OnUpdate == nil {
		cb = d.cfg.Callbacks
	}
	modelID := firstNonEmpty(p.ModelID, d.cfg.ModelID)

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return "", ErrWorkerClosed
	}
	if d.cfg.EngineSpec.SupportsReasoningEffort {
		if eff := strings.TrimSpace(p.Effort); eff != "" {
			d.effort = eff
		}
	}
	d.lastUsed = d.clock.Now()
	d.sessions[providerSID] = &openAIHTTPSession{
		providerSID:  providerSID,
		modelID:      modelID,
		systemPrompt: p.StaticPrefix,
		tools:        tools,
		messages:     msgs,
		callbacks:    cb,
	}
	d.mu.Unlock()
	return providerSID, nil
}

func (d *openAIHTTPDriver) LoadSession(ctx context.Context, p DriverSessionParams) (string, error) {
	if d == nil {
		return "", ErrWorkerClosed
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	sid := strings.TrimSpace(p.ProviderSessionID)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return "", ErrWorkerClosed
	}
	sess, ok := d.sessions[sid]
	if !ok || sess == nil {
		return "", fmt.Errorf("acp: openai_http session %q not found", sid)
	}
	if p.Callbacks.OnUpdate != nil {
		sess.callbacks = p.Callbacks
	}
	if m := strings.TrimSpace(p.ModelID); m != "" {
		sess.modelID = m
	}
	if d.cfg.EngineSpec.SupportsReasoningEffort {
		if eff := strings.TrimSpace(p.Effort); eff != "" {
			d.effort = eff
		}
	}
	d.lastUsed = d.clock.Now()
	return sid, nil
}

func (d *openAIHTTPDriver) ForkSession(_ context.Context, _ DriverSessionParams) (string, error) {
	return "", ErrForkUnsupported
}

func (d *openAIHTTPDriver) enqueueSteer(ctx context.Context, providerSID, text string, noContinueOnStop bool) (bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	if d == nil {
		return false, nil
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false, nil
	}
	sid := strings.TrimSpace(providerSID)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return false, nil
	}
	sess := d.sessions[sid]
	if sess == nil || !sess.activeTurn {
		return false, nil
	}
	sess.pendingSteers = append(sess.pendingSteers, SteerEntry{
		Text:             trimmed,
		NoContinueOnStop: noContinueOnStop,
	})
	return true, nil
}

func (d *openAIHTTPDriver) Steer(ctx context.Context, providerSID, text string) (bool, error) {
	return d.enqueueSteer(ctx, providerSID, text, false)
}

// SteerEphemeral mirrors Steer but queues the steer entry with NoContinueOnStop=true so an
// active worker receives the wrap-up nudge between tool steps while a finished turn
// (len(stepRes.ToolCalls) == 0) is never forced into a follow-up completion.
func (d *openAIHTTPDriver) SteerEphemeral(ctx context.Context, providerSID, text string) (bool, error) {
	return d.enqueueSteer(ctx, providerSID, text, true)
}

func (d *openAIHTTPDriver) DrainPendingSteers(providerSID string) []string {
	if d == nil {
		return nil
	}
	sid := strings.TrimSpace(providerSID)
	d.mu.Lock()
	defer d.mu.Unlock()
	sess := d.sessions[sid]
	if sess == nil || len(sess.pendingSteers) == 0 {
		return nil
	}
	var drained []string
	for _, entry := range sess.pendingSteers {
		if !entry.NoContinueOnStop {
			drained = append(drained, entry.Text)
		}
	}
	sess.pendingSteers = nil
	return drained
}

func (d *openAIHTTPDriver) CancelSession(providerSID string) error {
	if d == nil {
		return nil
	}
	sid := strings.TrimSpace(providerSID)
	d.mu.Lock()
	var cancel context.CancelFunc
	if sess := d.sessions[sid]; sess != nil {
		cancel = sess.activeCancel
	}
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (d *openAIHTTPDriver) Close() {
	if d == nil {
		return
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	cancels := make([]context.CancelFunc, 0, len(d.sessions))
	for _, sess := range d.sessions {
		if sess != nil && sess.activeCancel != nil {
			cancels = append(cancels, sess.activeCancel)
			sess.activeCancel = nil
		}
	}
	d.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func buildOpenAIUserMessage(blocks []PromptContentBlock) openAIMessage {
	hasImage := false
	for _, blk := range blocks {
		if blk.Type == "image" {
			hasImage = true
			break
		}
	}
	if !hasImage {
		if len(blocks) == 1 {
			return openAIMessage{Role: "user", ContentText: blocks[0].Text, HasContent: true}
		}
		var parts []string
		for _, blk := range blocks {
			if blk.Text != "" {
				parts = append(parts, blk.Text)
			}
		}
		return openAIMessage{Role: "user", ContentText: strings.Join(parts, "\n"), HasContent: true}
	}
	parts := make([]openAIContentPart, 0, len(blocks))
	for _, blk := range blocks {
		if blk.Type == "image" {
			mime := strings.TrimSpace(blk.MIMEType)
			if mime == "" {
				mime = "image/png"
			}
			url := blk.Data
			if !strings.HasPrefix(url, "data:") {
				url = "data:" + mime + ";base64," + blk.Data
			}
			parts = append(parts, openAIContentPart{
				Type:     "image_url",
				ImageURL: &openAIImageURL{URL: url},
			})
		} else if blk.Text != "" {
			parts = append(parts, openAIContentPart{
				Type: "text",
				Text: blk.Text,
			})
		}
	}
	if len(parts) == 0 {
		return openAIMessage{Role: "user", ContentText: "", HasContent: true}
	}
	return openAIMessage{Role: "user", ContentParts: parts, HasContent: true}
}

func (d *openAIHTTPDriver) Prompt(ctx context.Context, providerSID string, blocks []PromptContentBlock) (retRes SessionPromptResult, retErr error) {
	if d == nil {
		return SessionPromptResult{}, ErrWorkerClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SessionPromptResult{}, err
	}
	sid := strings.TrimSpace(providerSID)

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return SessionPromptResult{}, ErrWorkerClosed
	}
	sess := d.sessions[sid]
	if sess == nil {
		d.mu.Unlock()
		return SessionPromptResult{}, fmt.Errorf("acp: unknown openai_http session %q", sid)
	}
	if sess.activeTurn {
		d.mu.Unlock()
		return SessionPromptResult{}, ErrAlreadyRunning
	}
	optTurnSeq := d.turnSeq
	optTurnSeqSet := d.turnSeqSet
	turnMaxSteps := d.turnMaxSteps
	turnMaxCost := d.turnMaxCost
	turnWrapUp := d.turnWrapUpMargin
	d.turnSeqSet = false
	d.turnMaxSteps = 0
	d.turnMaxCost = 0
	d.turnWrapUpMargin = 0

	turnCtx, turnCancel := context.WithCancel(ctx)
	sess.activeTurn = true
	sess.activeCancel = turnCancel
	sess.pendingSteers = nil
	callbacks := sess.callbacks
	d.lastUsed = d.clock.Now()
	d.mu.Unlock()

	defer func() {
		turnCancel()
		d.mu.Lock()
		sess.activeTurn = false
		sess.activeCancel = nil
		d.activeActivityCh = nil
		d.lastUsed = d.clock.Now()
		d.mu.Unlock()
	}()

	curTurnSeq := 0
	if optTurnSeqSet && optTurnSeq > 0 {
		curTurnSeq = optTurnSeq
	} else if mgrSeq := d.manager.sessionTurnSeq(d.cfg.SessionID); mgrSeq > 0 {
		curTurnSeq = mgrSeq
	} else {
		curTurnSeq = sess.lastTurnSeq + 1
	}

	reasoningMode := strings.TrimSpace(d.cfg.Profile.EnginePassthrough.ReasoningTraceMode)
	if curTurnSeq > sess.lastTurnSeq {
		if reasoningMode == "purge_on_user_turn" || reasoningMode == "none" {
			for i := range sess.messages {
				if sess.messages[i].Role == "assistant" {
					sess.messages[i].ReasoningContent = nil
				}
			}
		}
		sess.lastTurnSeq = curTurnSeq
	}

	preTurnMsgLen := len(sess.messages)
	defer func() {
		if retErr != nil && len(sess.messages) > preTurnMsgLen {
			sess.messages = sess.messages[:preTurnMsgLen]
		}
	}()
	sess.messages = append(sess.messages, buildOpenAIUserMessage(blocks))

	strictReadOnly := d.manager.sessionLiveStrictReadOnly(d.cfg)
	maxTokens := d.cfg.EngineSpec.DefaultMaxTokens
	if strictReadOnly {
		maxTokens = d.cfg.EngineSpec.ReadOnlyMaxTokens
		if maxTokens <= 0 {
			maxTokens = defaultOpenAIReadOnlyToks
		}
	} else if maxTokens <= 0 {
		maxTokens = defaultOpenAIMaxTokens
	}

	// Soft-deadline wrap-up: once the remaining turn time budget drops to or below the
	// wrap-up margin, reading tools are disabled and the worker is steered to post its
	// verified findings and conclude. The step budget, wrap-up gate, and usage accounting
	// all live in one TurnController shared with the acp_stdio hook path.
	turnDeadline, _ := turnCtx.Deadline()
	wrapUpMargin := turnWrapUp
	if wrapUpMargin <= 0 {
		wrapUpMargin = d.cfg.WrapUpMargin
	}
	// Step-budget precedence mirrors the acp_stdio path (turnControllerFor): the per-turn
	// override wins, then the session-configured cfg.MaxToolSteps, and only then does the
	// driver default apply.
	maxToolSteps := turnMaxSteps
	if maxToolSteps <= 0 {
		maxToolSteps = d.cfg.MaxToolSteps
	}
	turnCtl := NewTurnController(TurnBudget{
		MaxToolSteps:    maxToolSteps,
		StepCap:         defaultOpenAIMaxToolSteps,
		ReadOnlyStepCap: defaultOpenAIReadOnlySteps,
		Deadline:        turnDeadline,
		WrapUpMargin:    wrapUpMargin,
		IsSwarmWorker:   d.cfg.Visibility != nil && d.cfg.Visibility.IsSwarmWorker,
		StrictReadOnly:  strictReadOnly,
		Now:             d.now,
	})

	effectiveMaxSteps := turnCtl.EffectiveMaxSteps(strictReadOnly)

	effectiveMaxCostUSD := turnMaxCost
	if effectiveMaxCostUSD <= 0 {
		effectiveMaxCostUSD = d.cfg.MaxCostUSD
	}

	var turnTextBuf strings.Builder
	var turnUsage SessionPromptUsage
	var turnCostUSD float64
	totalToolCalls := 0
	toolStep := 0
	httpCallIdx := 0
	steerFollowups := 0
	stopNudges := 0
	var loopWindow []string

	// partialResult preserves whatever the turn has produced so far so that error paths do
	// not discard streamed text, executed tool calls, or accrued usage.
	partialResult := func(stopReason string) SessionPromptResult {
		if totalToolCalls > 0 || turnUsage.TotalTokens > 0 || turnUsage.InputTokens > 0 || turnUsage.OutputTokens > 0 {
			uCopy := turnUsage
			return SessionPromptResult{
				Text:       turnTextBuf.String(),
				ToolCalls:  totalToolCalls,
				StopReason: stopReason,
				Usage:      &uCopy,
			}
		}
		return SessionPromptResult{}
	}

	checkPreCallBudget := func(isFirstCall bool) (string, error) {
		if !isFirstCall && effectiveMaxCostUSD > 0 && turnCostUSD >= effectiveMaxCostUSD {
			return "max_cost_usd", nil
		}
		if d.manager != nil && d.manager.quota != nil {
			if !isFirstCall || !d.manager.sessionIsRunning(d.cfg.SessionID) {
				st, qerr := d.manager.quota.CheckBeforeTurn(turnCtx, d.cfg.EngineID, d.cfg.ModelID)
				if qerr != nil || !st.Allowed {
					if isFirstCall {
						if qerr != nil {
							return "", qerr
						}
						return "", fmt.Errorf("%w: %s", quota.ErrQuotaExhausted, st.Reason)
					}
					return "quota_exceeded", nil
				}
			}
		}
		return "", nil
	}

	appendAssistantStep := func(stepRes openAIStepResult) {
		if stepRes.Content != "" {
			turnTextBuf.WriteString(stepRes.Content)
			if containsPlanBlock(stepRes.Content) && d.manager != nil {
				// The live stream path may already have reported this <plan> block for the
				// active turn; recordPlanBlockOnce deduplicates so each plan is recorded once.
				d.manager.recordPlanBlockOnce(d.cfg.SessionID)
			}
		}
		asst := openAIMessage{
			Role:        "assistant",
			ContentText: stepRes.Content,
			HasContent:  stepRes.Content != "" || len(stepRes.ToolCalls) == 0,
			ToolCalls:   stepRes.ToolCalls,
		}
		if stepRes.Reasoning != "" && reasoningMode != "none" {
			r := stepRes.Reasoning
			asst.ReasoningContent = &r
		}
		sess.messages = append(sess.messages, asst)
	}

	runFinalSynthesis := func(forcedStopReason string) (SessionPromptResult, error) {
		stopReason, berr := checkPreCallBudget(false)
		if berr != nil {
			return partialResult(""), berr
		}
		if stopReason != "" {
			return SessionPromptResult{
				Text:       turnTextBuf.String(),
				ToolCalls:  totalToolCalls,
				StopReason: stopReason,
				Usage:      &turnUsage,
			}, nil
		}
		effort := d.CurrentEffort(sid)
		stepRes, serr := d.doStreamingStep(turnCtx, sess, callbacks, maxTokens, effort, true, nil, httpCallIdx, effectiveMaxCostUSD, &turnUsage, &turnCostUSD, turnCtl)
		httpCallIdx++
		if serr != nil {
			return partialResult(""), serr
		}
		appendAssistantStep(stepRes)
		finalReason := forcedStopReason
		if stepRes.BudgetAbort {
			finalReason = "max_cost_usd"
		}
		return SessionPromptResult{
			Text:       turnTextBuf.String(),
			ToolCalls:  totalToolCalls,
			StopReason: finalReason,
			Usage:      &turnUsage,
		}, nil
	}

	// runSwarmWrapUp forces the turn into a wrap-up phase: swarm workers may only publish
	// findings through ace_swarm_post before emitting a tool-free final summary, so reading
	// tools are dropped from the tool list for the rest of the turn.
	runSwarmWrapUp := func(forcedStopReason, wrapMsg string) (SessionPromptResult, error) {
		if d.cfg.Visibility != nil && d.cfg.Visibility.IsSwarmWorker {
			if postTools := swarmPostOnlyTools(sess.tools); len(postTools) > 0 {
				sess.messages = append(sess.messages, openAIMessage{
					Role:        "user",
					ContentText: wrapMsg,
					HasContent:  true,
				})
				stopReason, berr := checkPreCallBudget(false)
				if berr != nil {
					return partialResult(""), berr
				}
				if stopReason != "" {
					return partialResult(stopReason), nil
				}
				stepRes, serr := d.doStreamingStep(turnCtx, sess, callbacks, maxTokens, d.CurrentEffort(sid), false, postTools, httpCallIdx, effectiveMaxCostUSD, &turnUsage, &turnCostUSD, turnCtl)
				httpCallIdx++
				if serr != nil {
					return partialResult(""), serr
				}
				appendAssistantStep(stepRes)
				if stepRes.BudgetAbort {
					d.mu.Lock()
					sess.activeTurn = false
					d.mu.Unlock()
					return partialResult("max_cost_usd"), nil
				}
				if len(stepRes.ToolCalls) == 0 {
					d.mu.Lock()
					sess.activeTurn = false
					d.mu.Unlock()
					return SessionPromptResult{
						Text:       turnTextBuf.String(),
						ToolCalls:  totalToolCalls,
						StopReason: forcedStopReason,
						Usage:      &turnUsage,
					}, nil
				}
				allowedPostCalls := make([]openAIToolCall, 0, len(stepRes.ToolCalls))
				for _, tc := range stepRes.ToolCalls {
					if turnCtl.IsWrapUpAllowedTool(tc.Function.Name) {
						allowedPostCalls = append(allowedPostCalls, tc)
					}
				}
				var postMsgs []openAIMessage
				if len(allowedPostCalls) > 0 {
					msgs, terr := d.runToolCalls(turnCtx, allowedPostCalls, strictReadOnly)
					if terr != nil {
						return partialResult(""), terr
					}
					postMsgs = msgs
				}
				totalToolCalls += len(allowedPostCalls)
				// Re-attach tool results in the original tool_call order; rejected non-post
				// calls get an explanatory tool message so the assistant turn stays valid.
				postIdx := 0
				for _, tc := range stepRes.ToolCalls {
					if turnCtl.IsWrapUpAllowedTool(tc.Function.Name) {
						if postIdx < len(postMsgs) {
							sess.messages = append(sess.messages, postMsgs[postIdx])
						}
						postIdx++
						continue
					}
					sess.messages = append(sess.messages, openAIMessage{
						Role:        "tool",
						ToolCallID:  tc.ID,
						ContentText: "Reading tools are disabled during wrap-up; call ace_swarm_post or conclude now.",
						HasContent:  true,
					})
				}
				sess.messages = append(sess.messages, openAIMessage{
					Role:        "user",
					ContentText: "Now output your concise final summary without calling any tools.",
					HasContent:  true,
				})
				return runFinalSynthesis(forcedStopReason)
			}
		}
		sess.messages = append(sess.messages, openAIMessage{
			Role:        "user",
			ContentText: wrapMsg,
			HasContent:  true,
		})
		return runFinalSynthesis(forcedStopReason)
	}

	checkSoftDeadline := func() (SessionPromptResult, bool, error) {
		triggered, remSec := turnCtl.CheckSoftDeadline(d.now())
		if !triggered {
			return SessionPromptResult{}, false, nil
		}
		msg := fmt.Sprintf("Time budget wrap-up (%ds remaining before deadline). Reading tools are now disabled. Post any remaining verified findings via ace_swarm_post now, then output your concise final summary.", remSec)
		res, err := runSwarmWrapUp("deadline_wrapup", msg)
		return res, true, err
	}

	for {
		if err := turnCtx.Err(); err != nil {
			return partialResult(""), err
		}
		if httpCallIdx > 0 {
			if res, triggered, derr := checkSoftDeadline(); triggered {
				return res, derr
			}
		}
		stopReason, berr := checkPreCallBudget(httpCallIdx == 0)
		if berr != nil {
			return partialResult(""), berr
		}
		if stopReason != "" {
			return SessionPromptResult{
				Text:       turnTextBuf.String(),
				ToolCalls:  totalToolCalls,
				StopReason: stopReason,
				Usage:      &turnUsage,
			}, nil
		}

		effort := d.CurrentEffort(sid)
		stepRes, serr := d.doStreamingStep(turnCtx, sess, callbacks, maxTokens, effort, false, nil, httpCallIdx, effectiveMaxCostUSD, &turnUsage, &turnCostUSD, turnCtl)
		httpCallIdx++
		if serr != nil {
			return partialResult(""), serr
		}
		appendAssistantStep(stepRes)
		if stepRes.BudgetAbort {
			d.mu.Lock()
			sess.activeTurn = false
			d.mu.Unlock()
			return SessionPromptResult{
				Text:       turnTextBuf.String(),
				ToolCalls:  totalToolCalls,
				StopReason: "max_cost_usd",
				Usage:      &turnUsage,
			}, nil
		}

		if len(stepRes.ToolCalls) == 0 {
			var steers []string
			d.mu.Lock()
			if steerFollowups < openAIMaxSteerFollowups && len(sess.pendingSteers) > 0 {
				for _, entry := range sess.pendingSteers {
					if !entry.NoContinueOnStop {
						steers = append(steers, entry.Text)
					}
				}
				sess.pendingSteers = nil
				if len(steers) > 0 {
					steerFollowups++
				}
			}
			d.mu.Unlock()
			if len(steers) > 0 {
				sess.messages = append(sess.messages, openAIMessage{
					Role:        "user",
					ContentText: "[User mid-turn steer]: " + strings.Join(steers, "\n"),
					HasContent:  true,
				})
				continue
			}
			if !strictReadOnly && !d.cfg.Ephemeral && stopNudges == 0 && d.manager != nil {
				if nudge, reason := d.manager.ShouldNudgeStopVerification(d.cfg.SessionID); nudge {
					stopNudges++
					msg := strings.TrimSpace(reason)
					if msg == "" {
						msg = "Files were edited and the last tool/verification failed; run verification to confirm your changes pass before finishing."
					}
					sess.messages = append(sess.messages, openAIMessage{
						Role:        "user",
						ContentText: "[Verification required]: " + msg,
						HasContent:  true,
					})
					continue
				}
			}
			d.mu.Lock()
			if steerFollowups < openAIMaxSteerFollowups && len(sess.pendingSteers) > 0 {
				for _, entry := range sess.pendingSteers {
					if !entry.NoContinueOnStop {
						steers = append(steers, entry.Text)
					}
				}
				sess.pendingSteers = nil
				if len(steers) > 0 {
					steerFollowups++
					d.mu.Unlock()
					sess.messages = append(sess.messages, openAIMessage{
						Role:        "user",
						ContentText: "[User mid-turn steer]: " + strings.Join(steers, "\n"),
						HasContent:  true,
					})
					continue
				}
			}
			sess.activeTurn = false
			d.mu.Unlock()
			return SessionPromptResult{
				Text:       turnTextBuf.String(),
				ToolCalls:  totalToolCalls,
				StopReason: mapOpenAIFinishReason(stepRes.FinishReason),
				Usage:      &turnUsage,
			}, nil
		}

		maxRepeat := 0
		for _, tc := range stepRes.ToolCalls {
			sig := openAIToolCallSignature(tc.Function.Name, tc.Function.Arguments)
			loopWindow = append(loopWindow, sig)
			if len(loopWindow) > openAILoopGuardWindow {
				loopWindow = loopWindow[len(loopWindow)-openAILoopGuardWindow:]
			}
			cnt := 0
			for _, prev := range loopWindow {
				if prev == sig {
					cnt++
				}
			}
			if cnt > maxRepeat {
				maxRepeat = cnt
			}
		}
		if maxRepeat >= 4 {
			for _, tc := range stepRes.ToolCalls {
				sess.messages = append(sess.messages, openAIMessage{
					Role:        "tool",
					ToolCallID:  tc.ID,
					ContentText: "Loop guard triggered: identical tool call repeated 4 times. Stop calling tools and synthesize your final answer.",
					HasContent:  true,
				})
			}
			sess.messages = append(sess.messages, openAIMessage{
				Role:        "user",
				ContentText: "Loop guard reached: synthesize your final answer now without calling additional tools.",
				HasContent:  true,
			})
			return runFinalSynthesis("loop_guard")
		}

		toolMsgs, terr := d.runToolCalls(turnCtx, stepRes.ToolCalls, strictReadOnly)
		if terr != nil {
			return partialResult(""), terr
		}
		sess.messages = append(sess.messages, toolMsgs...)
		totalToolCalls += len(stepRes.ToolCalls)

		toolStep = turnCtl.CountToolStep()
		if toolStep >= effectiveMaxSteps {
			if d.cfg.Visibility != nil && d.cfg.Visibility.IsSwarmWorker && len(swarmPostOnlyTools(sess.tools)) > 0 {
				return runSwarmWrapUp("max_tool_steps", "Tool step budget reached. Reading tools are now disabled. Post any remaining verified findings via ace_swarm_post now, then output your concise final summary.")
			}
			sess.messages = append(sess.messages, openAIMessage{
				Role:        "user",
				ContentText: "Tool step budget reached. Synthesize your final answer now without calling any tools.",
				HasContent:  true,
			})
			return runFinalSynthesis("max_tool_steps")
		}

		if res, triggered, derr := checkSoftDeadline(); triggered {
			return res, derr
		}

		var notices []string
		var midSteers []string
		d.mu.Lock()
		if len(sess.pendingSteers) > 0 {
			midSteers = make([]string, 0, len(sess.pendingSteers))
			for _, entry := range sess.pendingSteers {
				midSteers = append(midSteers, entry.Text)
			}
			sess.pendingSteers = nil
		}
		d.mu.Unlock()
		if len(midSteers) > 0 {
			notices = append(notices, "[User mid-turn steer]: "+strings.Join(midSteers, "\n"))
		}
		// The TurnController owns the one-shot step-budget and soft-deadline advisories.
		notices = append(notices, turnCtl.TakeNotices()...)
		if maxRepeat >= 3 {
			notices = append(notices, "Loop guard warning: an identical tool call has repeated 3 times. Change strategy or wrap up and synthesize your final answer without repeating the same tool call.")
		}
		if len(notices) > 0 {
			sess.messages = append(sess.messages, openAIMessage{
				Role:        "user",
				ContentText: strings.Join(notices, "\n\n"),
				HasContent:  true,
			})
		}
	}
}

type openAIStepResult struct {
	Content      string
	Reasoning    string
	ToolCalls    []openAIToolCall
	FinishReason string
	BudgetAbort  bool
}

type openAIRetryableHTTPError struct {
	statusCode    int
	retryAfter    time.Duration
	hasRetryAfter bool
	excerpt       string
	ioErr         error
}

func (e *openAIRetryableHTTPError) Error() string {
	if e.excerpt != "" {
		return fmt.Sprintf("acp: openai_http HTTP %d: %s", e.statusCode, e.excerpt)
	}
	return fmt.Sprintf("acp: openai_http HTTP %d", e.statusCode)
}

type openAIHTTPStatusError struct {
	statusCode int
	excerpt    string
	ioErr      error
}

func (e *openAIHTTPStatusError) Error() string {
	base := fmt.Sprintf("acp: openai_http HTTP %d", e.statusCode)
	if e.excerpt != "" {
		base += ": " + e.excerpt
	}
	if e.ioErr != nil {
		return base + "\n" + e.ioErr.Error()
	}
	return base
}

func (e *openAIHTTPStatusError) Unwrap() error { return e.ioErr }

type openAIRetryableStreamError struct {
	err         error
	onExhausted func()
}

func (e *openAIRetryableStreamError) Error() string { return e.err.Error() }
func (e *openAIRetryableStreamError) Unwrap() error { return e.err }

func scrubOpenAIErrorText(s, apiKey string) string {
	if s == "" {
		return ""
	}
	out := s
	if len(apiKey) >= 4 {
		out = strings.ReplaceAll(out, apiKey, "[REDACTED]")
	}
	return procutil.ScrubSecrets(out)
}

// fallbackOpenAIReasoningEffort decides whether an HTTP status error should be
// answered by stepping the requested reasoning_effort down instead of failing.
// It only triggers for HTTP 400 responses that explicitly mention the
// reasoning_effort parameter, and only when the current effort is non-empty.
func fallbackOpenAIReasoningEffort(currentEffort string, statusCode int, excerpt string) (string, bool) {
	if statusCode != http.StatusBadRequest {
		return "", false
	}
	if strings.TrimSpace(currentEffort) == "" {
		return "", false
	}
	low := strings.ToLower(excerpt)
	if !strings.Contains(low, "reasoning_effort") && !strings.Contains(low, "reasoning effort") {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(currentEffort)) {
	case "max", "xhigh":
		return "high", true
	default:
		return "", true
	}
}

// swarmPostOnlyTools narrows a frozen tool list down to the swarm board posting tool so a
// wrap-up step can still publish verified findings while all reading tools are disabled.
func swarmPostOnlyTools(tools []openAIToolDef) []openAIToolDef {
	var out []openAIToolDef
	for _, t := range tools {
		if strings.TrimSpace(t.Function.Name) == "ace_swarm_post" {
			out = append(out, t)
		}
	}
	return out
}

func (d *openAIHTTPDriver) buildChatRequestBody(sess *openAIHTTPSession, maxTokens int, effort string, omitTools bool, overrideTools []openAIToolDef) ([]byte, error) {
	reqBody := openAIChatRequest{
		Model:         sess.modelID,
		Messages:      sess.messages,
		Stream:        true,
		StreamOptions: &openAIStreamOptions{IncludeUsage: true},
		MaxTokens:     maxTokens,
	}
	if !omitTools {
		tools := sess.tools
		if len(overrideTools) > 0 {
			tools = overrideTools
		}
		if len(tools) > 0 {
			reqBody.Tools = tools
			if d.cfg.Profile.EnginePassthrough.ForceToolChoiceAuto {
				reqBody.ToolChoice = "auto"
			}
		}
	}
	if d.cfg.EngineSpec.SupportsReasoningEffort && strings.TrimSpace(effort) != "" {
		reqBody.ReasoningEffort = strings.TrimSpace(effort)
	}
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("acp: marshal openai_http request: %w", err)
	}
	return raw, nil
}

func (d *openAIHTTPDriver) applyOpenAIHeaders(req *http.Request, apiKey, providerSID string) error {
	spec := d.cfg.EngineSpec
	if len(spec.ExtraHeaders) > 0 {
		keys := make([]string, 0, len(spec.ExtraHeaders))
		for k := range spec.ExtraHeaders {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := validateOpenAIHeaderName(k, openAIReservedExtraHeaders); err != nil {
				return err
			}
			v := spec.ExtraHeaders[k]
			if err := validateOpenAIHeaderValue(k, v); err != nil {
				return err
			}
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if spec.SessionIDHeader != "" {
		if err := validateOpenAIHeaderName(spec.SessionIDHeader, openAIReservedSessionIDHeaders); err != nil {
			return err
		}
		if err := validateOpenAIHeaderValue(spec.SessionIDHeader, providerSID); err != nil {
			return err
		}
		req.Header.Set(spec.SessionIDHeader, providerSID)
	}
	return nil
}

func (d *openAIHTTPDriver) doStreamingStep(
	ctx context.Context,
	sess *openAIHTTPSession,
	callbacks WorkerCallbacks,
	maxTokens int,
	effort string,
	omitTools bool,
	overrideTools []openAIToolDef,
	stepIdx int,
	effectiveMaxCostUSD float64,
	turnUsage *SessionPromptUsage,
	turnCostUSD *float64,
	ctl *TurnController,
) (openAIStepResult, error) {
	url, err := openAIChatCompletionsURL(d.cfg.EngineSpec.Endpoint)
	if err != nil {
		return openAIStepResult{}, err
	}
	requestedEffort := strings.TrimSpace(effort)
	effectiveEffort := requestedEffort
	modelID := ""
	if sess != nil {
		modelID = strings.TrimSpace(sess.modelID)
	}
	if modelID == "" {
		modelID = strings.TrimSpace(d.cfg.ModelID)
	}
	if d.cfg.EngineSpec.SupportsReasoningEffort && requestedEffort != "" {
		effectiveEffort = d.resolveCachedEffort(modelID, requestedEffort)
	}
	effortFallbacks := 0
	bodyBytes, err := d.buildChatRequestBody(sess, maxTokens, effectiveEffort, omitTools, overrideTools)
	if err != nil {
		return openAIStepResult{}, err
	}

	for attempt := 0; attempt <= openAIMaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return openAIStepResult{}, err
		}
		apiKey, kerr := d.limiter.loadAPIKey(d.effectiveAPIKeyFile())
		if kerr != nil {
			return openAIStepResult{}, kerr
		}

		res, herr := func() (openAIStepResult, error) {
			releaseConc, aerr := d.limiter.acquireConcurrency(ctx)
			if aerr != nil {
				return openAIStepResult{}, aerr
			}
			var releaseOnce sync.Once
			safeRelease := func() {
				releaseOnce.Do(releaseConc)
			}
			defer safeRelease()

			if rerr := d.limiter.waitRPM(ctx); rerr != nil {
				return openAIStepResult{}, rerr
			}
			stepRes, stepErr := d.executeSingleHTTPAttempt(ctx, url, bodyBytes, apiKey, sess.providerSID, callbacks, stepIdx, effectiveMaxCostUSD, turnUsage, turnCostUSD, ctl)
			safeRelease()
			return stepRes, stepErr
		}()
		if herr == nil {
			return res, nil
		}

		var statusErr *openAIHTTPStatusError
		if errors.As(herr, &statusErr) && d.cfg.EngineSpec.SupportsReasoningEffort && effortFallbacks < 2 {
			if nextEffort, ok := fallbackOpenAIReasoningEffort(effectiveEffort, statusErr.statusCode, statusErr.excerpt); ok {
				prevEffort := effectiveEffort
				effectiveEffort = nextEffort
				effortFallbacks++
				d.cacheFallbackEffort(modelID, requestedEffort, effectiveEffort)
				if !strings.EqualFold(prevEffort, requestedEffort) {
					d.cacheFallbackEffort(modelID, prevEffort, effectiveEffort)
				}
				nextBody, berr := d.buildChatRequestBody(sess, maxTokens, effectiveEffort, omitTools, overrideTools)
				if berr != nil {
					return openAIStepResult{}, berr
				}
				bodyBytes = nextBody
				attempt--
				continue
			}
		}

		var retryErr *openAIRetryableHTTPError
		var retryStreamErr *openAIRetryableStreamError
		isRetryHTTP := errors.As(herr, &retryErr)
		isRetryStream := !isRetryHTTP && errors.As(herr, &retryStreamErr)
		if !isRetryHTTP && !isRetryStream {
			return openAIStepResult{}, herr
		}
		if attempt < openAIMaxRetries {
			clk := d.clock
			if clk == nil {
				clk = config.RealClock{}
			}
			delay := time.Second << uint(attempt+1)
			if isRetryHTTP && retryErr.hasRetryAfter {
				// An explicit Retry-After header is honored verbatim: no jitter is applied.
				delay = retryErr.retryAfter
			} else if openAIRetryJitterEnabled(clk) {
				// Bounded 0.75..1.0 jitter only on the real wall clock; FakeClock unit
				// tests keep exact 2s/4s/8s backoff so they stay fully deterministic.
				delay = applyOpenAIRetryJitter(delay)
			}
			// Only wait when the retry still fits inside the remaining turn budget.
			// ctx.Deadline() is always derived from the real wall clock (never from
			// d.clock), so compare with time.Until instead of d.clock.Now(); mixing a
			// FakeClock timestamp with a real deadline would misclassify every retry.
			if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > delay {
				timerCh := clk.After(delay)
				select {
				case <-ctx.Done():
					if isRetryStream && retryStreamErr.onExhausted != nil {
						retryStreamErr.onExhausted()
					}
					if isRetryHTTP {
						d.record429Cooldown(retryErr)
					}
					return openAIStepResult{}, ctx.Err()
				case <-timerCh:
					continue
				}
			}
			// Waiting would sleep past the context deadline, so skip the sleep and fall through to
			// the terminal error handling below: the underlying HTTP/stream error is surfaced (and
			// 429 quota accounting still runs) instead of context.DeadlineExceeded masking it.
		}
		if isRetryStream {
			if retryStreamErr.onExhausted != nil {
				retryStreamErr.onExhausted()
			}
			return openAIStepResult{}, herr
		}
		d.record429Cooldown(retryErr)
		if retryErr.excerpt != "" {
			return openAIStepResult{}, errors.Join(
				fmt.Errorf("acp: openai_http HTTP %d after %d retries: %s", retryErr.statusCode, attempt, retryErr.excerpt),
				retryErr.ioErr,
			)
		}
		return openAIStepResult{}, errors.Join(
			fmt.Errorf("acp: openai_http HTTP %d after %d retries", retryErr.statusCode, attempt),
			retryErr.ioErr,
		)
	}
	return openAIStepResult{}, errors.New("acp: openai_http retry loop terminated unexpectedly")
}

func (d *openAIHTTPDriver) record429Cooldown(retryErr *openAIRetryableHTTPError) {
	if retryErr == nil || retryErr.statusCode != http.StatusTooManyRequests || d.manager == nil || d.manager.quota == nil {
		return
	}
	bucket, _, _, _ := d.resolveQuotaBucketAndPricing()
	var ttl time.Duration
	if retryErr.hasRetryAfter {
		ttl = retryErr.retryAfter
	}
	if rec, ok := d.manager.quota.(quota.TTLRatelimitRecorder); ok {
		rec.Record429WithTTL(bucket, ttl)
	} else {
		d.manager.quota.Record429(bucket)
	}
}

// isRetryableOpenAIStatus reports whether an HTTP status returned by an
// OpenAI-compatible endpoint is transient and worth retrying. The set matches the
// retry policies of openai-go and anthropic-sdk-go: 408, 409, 429, 500, 502, 503,
// 504 and 529 (Anthropic-style "overloaded").
func isRetryableOpenAIStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable,
		http.StatusGatewayTimeout, 529:
		return true
	default:
		return false
	}
}

// isOpenAIContextOverflowStatus reports whether an HTTP status code can carry a provider
// context-window overflow rejection.
func isOpenAIContextOverflowStatus(code int) bool {
	switch code {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

// transientOpenAIPreHeaderSentinel returns the canonical sentinel describing a
// transient transport error raised before any response headers arrived: the peer
// closed or reset the connection, a broken pipe occurred, or the error is a
// net.Error timeout (for example Transport.ResponseHeaderTimeout). Returning the
// sentinel keeps the wrapped retryable error message scrubbed while still matching
// errors.Is on the original cause. A nil result means the error is not retryable.
func transientOpenAIPreHeaderSentinel(err error) error {
	if err == nil {
		return nil
	}
	for _, target := range []error{io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET, syscall.ECONNABORTED, syscall.EPIPE} {
		if errors.Is(err, target) {
			return target
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return errOpenAIPreHeaderTimeout
	}
	return nil
}

func (d *openAIHTTPDriver) executeSingleHTTPAttempt(
	ctx context.Context,
	url string,
	bodyBytes []byte,
	apiKey, providerSID string,
	callbacks WorkerCallbacks,
	stepIdx int,
	effectiveMaxCostUSD float64,
	turnUsage *SessionPromptUsage,
	turnCostUSD *float64,
	ctl *TurnController,
) (openAIStepResult, error) {
	clk := d.clock
	if clk == nil {
		clk = config.RealClock{}
	}
	actTimeout := effectiveActivityTimeout(d.limits.ActivityTimeout, ctx, clk)
	attemptCtx, attemptCancel := context.WithCancel(ctx)
	var timedOut atomic.Bool
	activityCh := make(chan struct{}, 1)
	wdStop := make(chan struct{})
	wdDone := make(chan struct{})

	d.mu.Lock()
	d.activeActivityCh = activityCh
	d.mu.Unlock()

	go func() {
		defer close(wdDone)
		armed := false
		for {
			timerCh := clk.After(actTimeout)
			if !armed {
				armed = true
				if callbacks.OnWatchdogArmed != nil {
					callbacks.OnWatchdogArmed()
				}
			}
			select {
			case <-wdStop:
				return
			case <-attemptCtx.Done():
				return
			case <-activityCh:
			case <-timerCh:
				select {
				case <-activityCh:
					continue
				default:
				}
				timedOut.Store(true)
				attemptCancel()
				return
			}
		}
	}()

	defer func() {
		close(wdStop)
		<-wdDone
		attemptCancel()
		d.mu.Lock()
		if d.activeActivityCh == activityCh {
			d.activeActivityCh = nil
		}
		d.mu.Unlock()
	}()

	pokeActivity := func() {
		d.Touch()
		select {
		case activityCh <- struct{}{}:
		default:
		}
	}

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return openAIStepResult{}, fmt.Errorf("acp: build openai_http request: %s", scrubOpenAIErrorText(err.Error(), apiKey))
	}
	if err := d.applyOpenAIHeaders(req, apiKey, providerSID); err != nil {
		return openAIStepResult{}, err
	}

	resp, err := d.client.Do(req)
	if err != nil {
		if timedOut.Load() {
			return openAIStepResult{}, &openAIRetryableStreamError{
				err: fmt.Errorf("%w: openai_http stream silent for %s", ErrActivityTimeout, actTimeout),
			}
		}
		if cerr := ctx.Err(); cerr != nil {
			return openAIStepResult{}, cerr
		}
		if cerr := attemptCtx.Err(); cerr != nil {
			return openAIStepResult{}, cerr
		}
		scrubbed := scrubOpenAIErrorText(err.Error(), apiKey)
		if sentinel := transientOpenAIPreHeaderSentinel(err); sentinel != nil {
			return openAIStepResult{}, &openAIRetryableStreamError{
				err: fmt.Errorf("acp: openai_http request failed: %s: %w", scrubbed, sentinel),
			}
		}
		return openAIStepResult{}, fmt.Errorf("acp: openai_http request failed: %s", scrubbed)
	}
	pokeActivity()

	if isRetryableOpenAIStatus(resp.StatusCode) {
		rawErr, readErr := io.ReadAll(io.LimitReader(resp.Body, openAIErrorBodyMaxBytes))
		_, drainErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		closeErr := resp.Body.Close()
		retryDur, hasRetryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), clk.Now())
		scrubbedBody := scrubOpenAIErrorText(strings.TrimSpace(string(rawErr)), apiKey)
		excerpt := strings.TrimSpace(procutil.TruncateUTF8Preview(scrubbedBody, 512))
		return openAIStepResult{}, &openAIRetryableHTTPError{
			statusCode:    resp.StatusCode,
			retryAfter:    retryDur,
			hasRetryAfter: hasRetryAfter,
			excerpt:       excerpt,
			ioErr:         errors.Join(readErr, drainErr, closeErr),
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, readErr := io.ReadAll(io.LimitReader(resp.Body, openAIErrorBodyMaxBytes))
		_, drainErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		closeErr := resp.Body.Close()
		scrubbedBody := scrubOpenAIErrorText(strings.TrimSpace(string(rawErr)), apiKey)
		excerpt := strings.TrimSpace(procutil.TruncateUTF8Preview(scrubbedBody, 512))
		statusErr := &openAIHTTPStatusError{
			statusCode: resp.StatusCode,
			excerpt:    excerpt,
			ioErr:      errors.Join(readErr, drainErr, closeErr),
		}
		if isOpenAIContextOverflowStatus(resp.StatusCode) && IsContextLengthExceededMessage(scrubbedBody) {
			return openAIStepResult{}, fmt.Errorf("%w: %w", ErrContextLengthExceeded, statusErr)
		}
		return openAIStepResult{}, statusErr
	}

	stepRes, serr := d.readSSEStream(attemptCtx, attemptCancel, resp.Body, apiKey, providerSID, callbacks, stepIdx, int64(len(bodyBytes)), effectiveMaxCostUSD, pokeActivity, &timedOut, actTimeout, turnUsage, turnCostUSD, ctl)
	var drainErr error
	if serr == nil && !stepRes.BudgetAbort {
		_, drainErr = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	}
	closeErr := resp.Body.Close()
	if serr != nil {
		return openAIStepResult{}, errors.Join(serr, closeErr)
	}
	if stepRes.BudgetAbort {
		if closeErr != nil && !errors.Is(closeErr, context.Canceled) {
			return openAIStepResult{}, fmt.Errorf("acp: close openai_http response body: %w", closeErr)
		}
		return stepRes, nil
	}
	if err := errors.Join(drainErr, closeErr); err != nil {
		return openAIStepResult{}, fmt.Errorf("acp: close openai_http response body: %w", err)
	}
	return stepRes, nil
}

type sseLineCapReader struct {
	r         io.Reader
	remaining int
}

func (l *sseLineCapReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		return 0, errSSELineTooLong
	}
	if len(p) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= n
	return n, err
}

type openAIToolCallAcc struct {
	id   string
	typ  string
	name string
	args strings.Builder
}

func (d *openAIHTTPDriver) readSSEStream(
	attemptCtx context.Context,
	attemptCancel context.CancelFunc,
	body io.Reader,
	apiKey string,
	providerSID string,
	callbacks WorkerCallbacks,
	stepIdx int,
	promptBytes int64,
	effectiveMaxCostUSD float64,
	pokeActivity func(),
	timedOut *atomic.Bool,
	actTimeout time.Duration,
	turnUsage *SessionPromptUsage,
	turnCostUSD *float64,
	ctl *TurnController,
) (openAIStepResult, error) {
	lr := &sseLineCapReader{
		r:         body,
		remaining: openAIMaxSSELineBytes + 1,
	}
	br := bufio.NewReaderSize(lr, 32*1024)

	bucket, inPerM, cachedPerM, outPerM := d.resolveQuotaBucketAndPricing()
	estPromptTokens := promptBytes / 4
	if promptBytes > 0 && estPromptTokens < 1 {
		estPromptTokens = 1
	}

	var contentBuf strings.Builder
	var reasoningBuf strings.Builder
	toolMap := make(map[int]*openAIToolCallAcc)
	var finishReason string
	var lastUsage *openAIUsageWire
	sawUsage := false
	sawDone := false
	emittedDelta := false
	var outputBytes int64
	var rawSSEDataBytes int64
	recordedUsage := false
	// lastContextTokens is the prompt size reported for the latest usage frame of this
	// step (or the abort estimate). It measures context occupancy for the live
	// usage_update stream while turnUsage.InputTokens stays cumulative for billing.
	var lastContextTokens int64

	estimateOutputTokens := func() int64 {
		estBytes := outputBytes
		if estBytes == 0 {
			estBytes = rawSSEDataBytes
		}
		if estBytes == 0 {
			return 0
		}
		estOut := estBytes / 4
		if estOut < 1 {
			estOut = 1
		}
		return estOut
	}

	// emitLiveUsage streams the running turn usage to the client as soon as it changes so
	// the UI can show live token consumption instead of waiting for the turn to finish.
	emitLiveUsage := func() {
		if callbacks.OnUpdate == nil || turnUsage == nil {
			return
		}
		if turnUsage.InputTokens <= 0 && turnUsage.OutputTokens <= 0 {
			return
		}
		uCopy := *turnUsage
		used := lastContextTokens
		if used <= 0 {
			used = uCopy.InputTokens
		}
		ev := UpdateEvent{
			SessionID: providerSID,
			Kind:      "usage_update",
			UsageUsed: used,
			Usage:     &uCopy,
		}
		if window := int64(d.cfg.Profile.ContextPolicy.ContextWindowTokens); window > 0 {
			ev.UsageSize = window
		}
		callbacks.OnUpdate(ev)
	}

	recordAbortEstimate := func() {
		if recordedUsage || sawUsage {
			return
		}
		estOut := estimateOutputTokens()
		if estPromptTokens == 0 && estOut == 0 {
			return
		}
		recordedUsage = true
		totalEst := estPromptTokens + estOut
		detailed, costUSD := quota.EstimateCostUSD(estPromptTokens, 0, estOut, totalEst, inPerM, cachedPerM, outPerM)
		d.recordQuotaUsage(attemptCtx, bucket, detailed, totalEst, costUSD)
		turnUsage.InputTokens += estPromptTokens
		turnUsage.OutputTokens += estOut
		turnUsage.TotalTokens += totalEst
		*turnCostUSD += costUSD
		lastContextTokens = estPromptTokens
		emitLiveUsage()
	}

	for {
		rem := (openAIMaxSSELineBytes + 1) - br.Buffered()
		if rem < 1 {
			rem = 1
		}
		lr.remaining = rem

		rawLine, rerr := br.ReadBytes('\n')
		if len(rawLine) > openAIMaxSSELineBytes || errors.Is(rerr, errSSELineTooLong) {
			recordAbortEstimate()
			return openAIStepResult{}, errSSELineTooLong
		}
		if len(rawLine) > 0 {
			pokeActivity()
			line := strings.TrimRight(string(rawLine), "\r\n")
			if line != "" && !strings.HasPrefix(line, ":") && strings.HasPrefix(line, "data:") {
				payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if payload == "[DONE]" {
					sawDone = true
					break
				}
				if payload != "" {
					rawSSEDataBytes += int64(len(payload))
					var chunk openAISSEChunk
					if jerr := json.Unmarshal([]byte(payload), &chunk); jerr != nil {
						recordAbortEstimate()
						return openAIStepResult{}, fmt.Errorf("acp: decode openai_http SSE chunk: %w", jerr)
					}
					if chunk.Error != nil && strings.TrimSpace(chunk.Error.Message) != "" {
						recordAbortEstimate()
						rawMsg := strings.TrimSpace(chunk.Error.Message)
						msg := scrubOpenAIErrorText(rawMsg, apiKey)
						streamErr := fmt.Errorf("acp: openai_http stream error: %s", msg)
						if IsContextLengthExceededMessage(rawMsg) || IsContextLengthExceededMessage(msg) {
							// In-stream error chunks surface context overflow without an HTTP
							// status, so wrap the sentinel here to keep isRetryableTurnErr's
							// single fresh-session recovery retry consistent.
							return openAIStepResult{}, fmt.Errorf("%w: %w", ErrContextLengthExceeded, streamErr)
						}
						return openAIStepResult{}, streamErr
					}
					for _, ch := range chunk.Choices {
						if ch.Delta.ReasoningContent != "" {
							emittedDelta = true
							reasoningBuf.WriteString(ch.Delta.ReasoningContent)
							outputBytes += int64(len(ch.Delta.ReasoningContent))
							if callbacks.OnUpdate != nil {
								callbacks.OnUpdate(UpdateEvent{
									SessionID: providerSID,
									Kind:      "agent_thought_chunk",
									Reasoning: ch.Delta.ReasoningContent,
								})
							}
						}
						if ch.Delta.Content != "" {
							emittedDelta = true
							contentBuf.WriteString(ch.Delta.Content)
							outputBytes += int64(len(ch.Delta.Content))
							if callbacks.OnUpdate != nil {
								callbacks.OnUpdate(UpdateEvent{
									SessionID: providerSID,
									Kind:      "agent_message_chunk",
									Text:      ch.Delta.Content,
								})
							}
						}
						for _, tcd := range ch.Delta.ToolCalls {
							if tcd.ID != "" || tcd.Function.Name != "" || tcd.Function.Arguments != "" {
								emittedDelta = true
							}
							acc := toolMap[tcd.Index]
							if acc == nil {
								acc = &openAIToolCallAcc{}
								toolMap[tcd.Index] = acc
							}
							if tcd.ID != "" {
								acc.id = tcd.ID
							}
							if tcd.Type != "" {
								acc.typ = tcd.Type
							}
							if tcd.Function.Name != "" {
								acc.name += tcd.Function.Name
								outputBytes += int64(len(tcd.Function.Name))
							}
							if tcd.Function.Arguments != "" {
								acc.args.WriteString(tcd.Function.Arguments)
								outputBytes += int64(len(tcd.Function.Arguments))
							}
						}
						if ch.FinishReason != nil && strings.TrimSpace(*ch.FinishReason) != "" {
							finishReason = strings.TrimSpace(*ch.FinishReason)
						}
					}
					if chunk.Usage != nil {
						u := *chunk.Usage
						lastUsage = &u
						sawUsage = true
						if u.PromptTokens > 0 {
							lastContextTokens = u.PromptTokens
						}
					}
					if effectiveMaxCostUSD > 0 {
						var estRunningUSD float64
						if sawUsage && lastUsage != nil {
							var cached int64
							if lastUsage.PromptTokensDetails != nil && lastUsage.PromptTokensDetails.CachedTokens > 0 {
								cached = lastUsage.PromptTokensDetails.CachedTokens
							} else if lastUsage.PromptCacheHitToks > 0 {
								cached = lastUsage.PromptCacheHitToks
							}
							tot := lastUsage.TotalTokens
							if tot <= 0 && (lastUsage.PromptTokens > 0 || lastUsage.CompletionTokens > 0) {
								tot = lastUsage.PromptTokens + lastUsage.CompletionTokens
							}
							_, estRunningUSD = quota.EstimateCostUSD(lastUsage.PromptTokens, cached, lastUsage.CompletionTokens, tot, inPerM, cachedPerM, outPerM)
						} else {
							estOut := estimateOutputTokens()
							_, estRunningUSD = quota.EstimateCostUSD(estPromptTokens, 0, estOut, estPromptTokens+estOut, inPerM, cachedPerM, outPerM)
						}
						if *turnCostUSD+estRunningUSD >= effectiveMaxCostUSD {
							if attemptCancel != nil {
								attemptCancel()
							}
							if sawUsage && lastUsage != nil {
								recordedUsage = true
								d.applyOpenAIUsage(attemptCtx, lastUsage, turnUsage, turnCostUSD)
								emitLiveUsage()
							} else {
								recordAbortEstimate()
							}
							return openAIStepResult{
								Content:      contentBuf.String(),
								Reasoning:    reasoningBuf.String(),
								FinishReason: "max_cost_usd",
								BudgetAbort:  true,
							}, nil
						}
					}
				}
			}
		}

		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			if timedOut.Load() {
				if !emittedDelta {
					return openAIStepResult{}, &openAIRetryableStreamError{
						err:         fmt.Errorf("%w: openai_http stream silent for %s", ErrActivityTimeout, actTimeout),
						onExhausted: recordAbortEstimate,
					}
				}
				recordAbortEstimate()
				return openAIStepResult{}, fmt.Errorf("%w: openai_http stream silent for %s", ErrActivityTimeout, actTimeout)
			}
			if cerr := attemptCtx.Err(); cerr != nil {
				recordAbortEstimate()
				return openAIStepResult{}, cerr
			}
			if errors.Is(rerr, io.ErrUnexpectedEOF) && !emittedDelta {
				return openAIStepResult{}, &openAIRetryableStreamError{
					err:         fmt.Errorf("acp: read openai_http SSE stream: %w", rerr),
					onExhausted: recordAbortEstimate,
				}
			}
			recordAbortEstimate()
			if errors.Is(rerr, io.ErrUnexpectedEOF) {
				return openAIStepResult{}, fmt.Errorf("acp: read openai_http SSE stream: %w", rerr)
			}
			return openAIStepResult{}, fmt.Errorf("acp: read openai_http SSE stream: %s", scrubOpenAIErrorText(rerr.Error(), apiKey))
		}
	}

	if !sawDone {
		if timedOut.Load() {
			if !emittedDelta {
				return openAIStepResult{}, &openAIRetryableStreamError{
					err:         fmt.Errorf("%w: openai_http stream silent for %s", ErrActivityTimeout, actTimeout),
					onExhausted: recordAbortEstimate,
				}
			}
			recordAbortEstimate()
			return openAIStepResult{}, fmt.Errorf("%w: openai_http stream silent for %s", ErrActivityTimeout, actTimeout)
		}
		if cerr := attemptCtx.Err(); cerr != nil {
			recordAbortEstimate()
			return openAIStepResult{}, cerr
		}
		if finishReason == "" {
			if !emittedDelta {
				return openAIStepResult{}, &openAIRetryableStreamError{
					err:         fmt.Errorf("acp: openai_http SSE stream ended before [DONE]: %w", io.ErrUnexpectedEOF),
					onExhausted: recordAbortEstimate,
				}
			}
			recordAbortEstimate()
			return openAIStepResult{}, &openAIRetryableStreamError{
				err: fmt.Errorf("acp: openai_http SSE stream ended before [DONE]: %w", io.ErrUnexpectedEOF),
			}
		}
	}

	if sawUsage && lastUsage != nil {
		recordedUsage = true
		d.applyOpenAIUsage(attemptCtx, lastUsage, turnUsage, turnCostUSD)
		emitLiveUsage()
	} else {
		recordAbortEstimate()
	}

	var toolCalls []openAIToolCall
	if len(toolMap) > 0 {
		indices := make([]int, 0, len(toolMap))
		for idx := range toolMap {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		toolCalls = make([]openAIToolCall, 0, len(indices))
		for _, idx := range indices {
			acc := toolMap[idx]
			id := strings.TrimSpace(acc.id)
			if id == "" {
				id = fmt.Sprintf("call_%d_%d", stepIdx, idx)
			}
			typ := strings.TrimSpace(acc.typ)
			if typ == "" {
				typ = "function"
			}
			name := strings.TrimSpace(acc.name)
			args := strings.TrimSpace(acc.args.String())
			if args == "" {
				args = "{}"
			}
			if !json.Valid([]byte(args)) {
				if finishReason == "length" {
					return openAIStepResult{}, fmt.Errorf("acp: openai_http tool_call %q arguments truncated at max_tokens (finish_reason=length)", name)
				}
				if !sawDone {
					return openAIStepResult{}, &openAIRetryableStreamError{
						err: fmt.Errorf("acp: openai_http tool_call %q arguments truncated before [DONE]: %w", name, io.ErrUnexpectedEOF),
					}
				}
				return openAIStepResult{}, fmt.Errorf("acp: openai_http tool_call %q has invalid JSON arguments", name)
			}
			toolCalls = append(toolCalls, openAIToolCall{
				ID:   id,
				Type: typ,
				Function: openAIFunctionCall{
					Name:      name,
					Arguments: args,
				},
			})
		}
	}

	return openAIStepResult{
		Content:      contentBuf.String(),
		Reasoning:    reasoningBuf.String(),
		ToolCalls:    toolCalls,
		FinishReason: finishReason,
	}, nil
}

func (d *openAIHTTPDriver) resolveQuotaBucketAndPricing() (bucket string, inPerM, cachedPerM, outPerM float64) {
	if d.manager != nil && d.manager.quota != nil {
		if insp, ok := d.manager.quota.(quota.BucketPolicyInspector); ok {
			if bp, found := insp.InspectBucketPolicy(d.cfg.EngineID, d.cfg.ModelID); found {
				b := strings.TrimSpace(bp.Bucket)
				if b == "" {
					b = strings.TrimSpace(d.cfg.EngineSpec.QuotaBucket)
				}
				if b == "" {
					b = strings.TrimSpace(d.cfg.EngineID)
				}
				return b, bp.PricingInputPerM, bp.PricingCachedInputPerM, bp.PricingOutputPerM
			}
		}
	}
	b := strings.TrimSpace(d.cfg.EngineSpec.QuotaBucket)
	if b == "" {
		b = strings.TrimSpace(d.cfg.EngineID)
	}
	return b, 0, 0, 0
}

func (d *openAIHTTPDriver) recordQuotaUsage(ctx context.Context, bucket string, detailed quota.DetailedUsage, totalTokens int64, costUSD float64) {
	if d.manager == nil || d.manager.quota == nil {
		return
	}
	if rec, ok := d.manager.quota.(quota.DetailedUsageRecorder); ok {
		if err := rec.RecordDetailedUsage(context.WithoutCancel(ctx), bucket, detailed); err != nil {
			log.Printf("acp: openai_http record detailed usage for bucket %s: %v", bucket, err)
		}
		return
	}
	d.manager.quota.RecordUsage(bucket, totalTokens, costUSD)
}

func (d *openAIHTTPDriver) applyOpenAIUsage(ctx context.Context, u *openAIUsageWire, turnUsage *SessionPromptUsage, turnCostUSD *float64) {
	if u == nil {
		return
	}
	var cachedTokens int64
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		cachedTokens = u.PromptTokensDetails.CachedTokens
	} else if u.PromptCacheHitToks > 0 {
		cachedTokens = u.PromptCacheHitToks
	}
	totalTokens := u.TotalTokens
	if totalTokens <= 0 && (u.PromptTokens > 0 || u.CompletionTokens > 0) {
		totalTokens = u.PromptTokens + u.CompletionTokens
	}
	bucket, inPerM, cachedPerM, outPerM := d.resolveQuotaBucketAndPricing()
	detailed, costUSD := quota.EstimateCostUSD(u.PromptTokens, cachedTokens, u.CompletionTokens, totalTokens, inPerM, cachedPerM, outPerM)
	if u.CompletionTokensDetails != nil && u.CompletionTokensDetails.ReasoningTokens > 0 && detailed.ReasoningTokens == 0 {
		rt := u.CompletionTokensDetails.ReasoningTokens
		detailed.ReasoningTokens = rt
		if u.CompletionTokens > rt {
			detailed.OutputTokens = u.CompletionTokens - rt
		} else {
			detailed.OutputTokens = 0
		}
	}
	d.recordQuotaUsage(ctx, bucket, detailed, totalTokens, costUSD)

	turnUsage.InputTokens += u.PromptTokens
	turnUsage.OutputTokens += u.CompletionTokens
	turnUsage.CachedReadTokens += cachedTokens
	turnUsage.TotalTokens += totalTokens
	if detailed.ReasoningTokens > 0 {
		turnUsage.ThoughtTokens += detailed.ReasoningTokens
	}
	*turnCostUSD += costUSD
}

// isParallelSafeOpenAITool reports whether name may run concurrently with sibling
// tool calls from the same model step. Read/search, web search/fetch, and swarm
// reporting tools never mutate the worktree, so they stay parallel-safe in Act mode
// (strictReadOnly=false). ace_shell is only parallel-safe under strictReadOnly, and
// every mutating tool (ace_edit, ace_exec, ace_macro, Act-mode ace_shell, ...) returns
// false so it acts as a strict ordering barrier inside a mixed batch.
func isParallelSafeOpenAITool(name string, strictReadOnly bool) bool {
	switch strings.TrimSpace(name) {
	case "ace_read", "ace_search", "ace_swarm_post", "ace_swarm_board",
		"ace_web_search", "ace_web_fetch":
		return true
	case "ace_shell":
		return strictReadOnly
	default:
		return false
	}
}

type openAIToolExecResult struct {
	call         openAIToolCall
	toolName     string
	argsStr      string
	touchedPath  string
	inputPreview string
	outText      string
	outPreview   string
	isErr        bool
	startMS      int64
	durMS        int64
	err          error
}

func (d *openAIHTTPDriver) execSingleToolCall(ctx context.Context, tc openAIToolCall) openAIToolExecResult {
	toolName := strings.TrimSpace(tc.Function.Name)
	argsStr := strings.TrimSpace(tc.Function.Arguments)
	if argsStr == "" {
		argsStr = "{}"
	}
	rawArgs := json.RawMessage(argsStr)
	var touchedPath string
	if toolName == "ace_read" || toolName == "ace_edit" {
		var pathArg struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(rawArgs, &pathArg); err == nil {
			touchedPath = strings.TrimSpace(pathArg.Path)
		}
	}

	startMS := d.clock.Now().UnixMilli()
	d.Touch()

	var outText string
	isErr := false
	if d.manager == nil || d.manager.inProcessToolCaller == nil {
		isErr = true
		outText = "tool execution unavailable: in-process tool caller not configured"
	} else {
		res, cerr := d.manager.inProcessToolCaller(ctx, d.cfg.SessionID, d.cfg.IPCToken, toolName, rawArgs)
		if cerr != nil {
			if ctx.Err() != nil {
				return openAIToolExecResult{call: tc, err: ctx.Err()}
			}
			isErr = true
			outText = cerr.Error()
		} else {
			isErr = res.IsError
			var parts []string
			for _, blk := range res.Content {
				if blk.Text != "" {
					parts = append(parts, blk.Text)
				}
			}
			outText = strings.Join(parts, "\n")
		}
	}

	d.Touch()
	durMS := d.clock.Now().UnixMilli() - startMS
	if durMS < 0 {
		durMS = 0
	}
	return openAIToolExecResult{
		call:         tc,
		toolName:     toolName,
		argsStr:      argsStr,
		touchedPath:  touchedPath,
		inputPreview: formatRawJSONPreview(rawArgs, MaxToolPreviewBytes),
		outText:      outText,
		outPreview:   procutil.TruncateUTF8Bytes(outText, MaxToolPreviewBytes),
		isErr:        isErr,
		startMS:      startMS,
		durMS:        durMS,
	}
}

func (d *openAIHTTPDriver) recordToolTelemetry(ctx context.Context, r openAIToolExecResult) {
	if d.manager == nil {
		return
	}
	sid := d.cfg.SessionID
	d.manager.RecordMCPToolCall(sid, r.toolName, r.inputPreview, r.outPreview, r.isErr, r.startMS, r.durMS)
	if r.isErr {
		// Failed tool calls clear the terminal self-contained tool marker so they never
		// suppress post-tool continuation recovery or stop-verification nudging.
		d.manager.SetLastToolName(sid, "")
	} else {
		d.manager.SetLastToolName(sid, r.toolName)
	}
	if r.touchedPath != "" {
		d.manager.RecordTouchedPath(sid, r.touchedPath)
		if r.toolName == "ace_read" && !r.isErr {
			d.manager.RecordSkillReadHit(ctx, sid, r.touchedPath)
		}
		if r.toolName == "ace_edit" && !r.isErr {
			d.manager.RecordEditedPath(sid, r.touchedPath)
		}
	}
	if r.isErr {
		d.manager.SetLastToolFailed(sid, true)
	} else if r.toolName == "ace_exec" || r.toolName == "ace_shell" || (r.toolName == "ace_macro" && isMacroRunAction(r.argsStr)) {
		d.manager.SetLastToolFailed(sid, false)
	}
}

// runToolCallGroup executes one contiguous run of parallel-safe tool calls
// concurrently, bounded by openAIMaxParallelTools, writing every result back into
// its original slot so call order and telemetry ordering stay deterministic.
func (d *openAIHTTPDriver) runToolCallGroup(ctx context.Context, group []openAIToolCall, results []openAIToolExecResult) {
	sem := make(chan struct{}, openAIMaxParallelTools)
	var wg sync.WaitGroup
	for i, tc := range group {
		wg.Add(1)
		go func(idx int, call openAIToolCall) {
			defer wg.Done()
			select {
			case <-ctx.Done():
				results[idx] = openAIToolExecResult{call: call, err: ctx.Err()}
				return
			case sem <- struct{}{}:
			}
			defer func() { <-sem }()
			results[idx] = d.execSingleToolCall(ctx, call)
		}(i, tc)
	}
	wg.Wait()
}

// runToolCalls partitions a model step's tool calls into contiguous parallel-safe
// runs and ordering barriers. Any run of >= 2 parallel-safe calls executes
// concurrently (bounded by openAIMaxParallelTools); every other call - a lone
// parallel-safe call or any non-parallel-safe tool such as ace_edit, ace_exec, or
// Act-mode ace_shell - runs strictly sequentially, so it observes all preceding
// results and completes before any later call starts. Result slots, tool messages
// and telemetry are always emitted in the model's original call order.
func (d *openAIHTTPDriver) runToolCalls(ctx context.Context, toolCalls []openAIToolCall, strictReadOnly bool) ([]openAIMessage, error) {
	results := make([]openAIToolExecResult, len(toolCalls))
	for i := 0; i < len(toolCalls); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := i
		for end < len(toolCalls) && isParallelSafeOpenAITool(toolCalls[end].Function.Name, strictReadOnly) {
			end++
		}
		if end-i >= 2 {
			d.runToolCallGroup(ctx, toolCalls[i:end], results[i:end])
			for k := i; k < end; k++ {
				if results[k].err != nil {
					return nil, results[k].err
				}
			}
			i = end
			continue
		}
		results[i] = d.execSingleToolCall(ctx, toolCalls[i])
		if results[i].err != nil {
			return nil, results[i].err
		}
		i++
	}

	for i := range results {
		if results[i].err != nil {
			return nil, results[i].err
		}
	}
	msgs := make([]openAIMessage, 0, len(results))
	for i := range results {
		d.recordToolTelemetry(ctx, results[i])
		msgs = append(msgs, openAIMessage{
			Role:        "tool",
			ToolCallID:  results[i].call.ID,
			ContentText: results[i].outText,
			HasContent:  true,
		})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return msgs, nil
}

func openAIToolCallSignature(toolName, rawArgs string) string {
	norm := strings.TrimSpace(rawArgs)
	if norm == "" {
		norm = "{}"
	}
	var parsed any
	if err := json.Unmarshal([]byte(norm), &parsed); err == nil {
		if canon, merr := json.Marshal(parsed); merr == nil {
			norm = string(canon)
		}
	}
	sum := sha256.Sum256([]byte(norm))
	return strings.TrimSpace(toolName) + "\x00" + hex.EncodeToString(sum[:])
}

func containsPlanBlock(s string) bool {
	low := strings.ToLower(s)
	openIdx := strings.Index(low, "<plan>")
	if openIdx < 0 {
		return false
	}
	return strings.Contains(low[openIdx+len("<plan>"):], "</plan>")
}

// applyOpenAIRetryJitter applies bounded 0.75..1.0 multiplicative jitter to an
// exponential backoff delay, mirroring openai-go's retry policy so concurrent
// workers do not retry in lockstep. Explicit Retry-After delays must stay exact
// and never pass through this helper.
func applyOpenAIRetryJitter(delay time.Duration) time.Duration {
	if delay <= 0 {
		return delay
	}
	return time.Duration(float64(delay) * (0.75 + 0.25*rand.Float64()))
}

// openAIRetryJitterEnabled reports whether exponential backoff delays should be
// jittered. Jitter mirrors openai-go so concurrent production workers do not retry
// in lockstep, but it must never touch a FakeClock driver: deterministic unit tests
// rely on exact 2s/4s/8s backoff steps. A nil clock means the real clock.
func openAIRetryJitterEnabled(clock config.Clock) bool {
	if clock == nil {
		return true
	}
	_, isReal := clock.(config.RealClock)
	return isReal
}

func clampRetryAfter(d time.Duration) time.Duration {
	if d < time.Second {
		return time.Second
	}
	if d > 60*time.Second {
		return 60 * time.Second
	}
	return d
}

func parseRetryAfter(val string, now time.Time) (time.Duration, bool) {
	s := strings.TrimSpace(val)
	if s == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(s); err == nil {
		return clampRetryAfter(time.Duration(secs) * time.Second), true
	}
	if t, err := http.ParseTime(s); err == nil {
		return clampRetryAfter(t.Sub(now)), true
	}
	return 0, false
}

func mapOpenAIFinishReason(reason string) string {
	switch strings.TrimSpace(reason) {
	case "", "stop":
		return "end_turn"
	case "length":
		return "max_tokens"
	default:
		return strings.TrimSpace(reason)
	}
}
