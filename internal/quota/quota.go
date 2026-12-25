// Package quota enforces QuotaGuard rules via CommandQuotaGuard (including nested
// agy-style usage JSON parsing and multi-bucket isolation) and BudgetRateGuard
// (daily/monthly token and cost caps plus per-bucket HTTP 429 cooldown circuit breaker).
package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/glob"
)

// Sentinel errors returned by quota validation, parsing, and guards.
var (
	ErrInvalidQuotaRatio = errors.New("quota: invalid remaining ratio")
	ErrQuotaExhausted    = errors.New("quota: exhausted")
	ErrQuotaProbeFailed  = errors.New("quota: probe failed")
	ErrRateLimitCooldown = errors.New("quota: upstream 429 cooldown active")
)

// Status describes the result of a pre-turn quota check or current bucket snapshot.
type Status struct {
	Allowed        bool    `json:"allowed"`
	Bucket         string  `json:"bucket"`
	RemainingRatio float64 `json:"remaining_ratio"`
	QuotaWarning   bool    `json:"quota_warning"`
	Reason         string  `json:"reason,omitempty"`
}

// Guard checks quota before spawning a turn and tracks usage/429 events.
type Guard interface {
	CheckBeforeTurn(ctx context.Context, engineID, modelID string) (Status, error)
	RecordUsage(bucket string, tokens int64, costUSD float64)
	Record429(bucket string)
	Snapshot() []Status
}

// ValidateAndNormalizeRatio rejects NaN, ±Inf, and negative ratios (ErrInvalidQuotaRatio),
// clamps ratios > 1.0 to 1.0, and hard-stops inclusively at raw <= minRatio (ErrQuotaExhausted).
func ValidateAndNormalizeRatio(raw, minRatio float64) (float64, error) {
	if math.IsNaN(raw) || math.IsInf(raw, 0) || raw < 0.0 {
		return 0, fmt.Errorf("%w: got %v", ErrInvalidQuotaRatio, raw)
	}
	if math.IsNaN(minRatio) || math.IsInf(minRatio, 0) || minRatio < 0.0 || minRatio > 1.0 {
		return 0, fmt.Errorf("%w: invalid minRatio %v", ErrInvalidQuotaRatio, minRatio)
	}
	if raw > 1.0 {
		raw = 1.0
	}
	if raw <= minRatio {
		return raw, fmt.Errorf("%w: remaining ratio %.4f <= min %.4f", ErrQuotaExhausted, raw, minRatio)
	}
	return raw, nil
}

func normalizeRatioNoThreshold(raw float64) (float64, error) {
	if math.IsNaN(raw) || math.IsInf(raw, 0) || raw < 0.0 {
		return 0, fmt.Errorf("%w: got %v", ErrInvalidQuotaRatio, raw)
	}
	if raw > 1.0 {
		return 1.0, nil
	}
	return raw, nil
}

type nestedUsageEnvelope struct {
	Command *struct {
		Data *struct {
			Groups []struct {
				Name    string `json:"name"`
				Buckets []struct {
					Window            string   `json:"window"`
					RemainingFraction *float64 `json:"remaining_fraction"`
				} `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
	Buckets map[string]*float64 `json:"buckets"`
}

// ParseQuotaProbeJSON parses nested usage JSON (command.data.groups[].buckets[].remaining_fraction,
// computing min across all window buckets per group), pre-normalized {"buckets":{...}}, or flat
// {"<bucket>": <ratio>} JSON. Every value is checked for NaN/±Inf/<0 and clamped >1.0 -> 1.0.
// Threshold checks (<= minRatio) are performed per-bucket by CheckBeforeTurn so one exhausted
// bucket never masks healthy isolated buckets.
func ParseQuotaProbeJSON(data []byte, groupMap map[string]string, minRatio float64) (map[string]float64, error) {
	if math.IsNaN(minRatio) || math.IsInf(minRatio, 0) || minRatio < 0.0 || minRatio > 1.0 {
		return nil, fmt.Errorf("%w: invalid minRatio %v", ErrInvalidQuotaRatio, minRatio)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty probe JSON", ErrQuotaProbeFailed)
	}

	var env nestedUsageEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, fmt.Errorf("%w: invalid probe JSON: %v", ErrQuotaProbeFailed, err)
	}

	// Schema 1: nested command.data.groups[].buckets[].
	if env.Command != nil && env.Command.Data != nil && env.Command.Data.Groups != nil {
		if len(env.Command.Data.Groups) == 0 {
			return nil, fmt.Errorf("%w: empty groups array in probe JSON", ErrInvalidQuotaRatio)
		}
		out := make(map[string]float64, len(env.Command.Data.Groups))
		for _, g := range env.Command.Data.Groups {
			if len(g.Buckets) == 0 {
				return nil, fmt.Errorf("%w: group %q has no buckets", ErrInvalidQuotaRatio, g.Name)
			}
			bucketName := g.Name
			if mapped, ok := groupMap[g.Name]; ok && strings.TrimSpace(mapped) != "" {
				bucketName = mapped
			}
			if strings.TrimSpace(bucketName) == "" {
				return nil, fmt.Errorf("%w: empty group/bucket name", ErrInvalidQuotaRatio)
			}
			groupMin := 1.0
			for i, b := range g.Buckets {
				if b.RemainingFraction == nil {
					return nil, fmt.Errorf("%w: group %q bucket[%d] (%q) missing remaining_fraction", ErrInvalidQuotaRatio, g.Name, i, b.Window)
				}
				norm, err := normalizeRatioNoThreshold(*b.RemainingFraction)
				if err != nil {
					return nil, fmt.Errorf("group %q window %q: %w", g.Name, b.Window, err)
				}
				if i == 0 || norm < groupMin {
					groupMin = norm
				}
			}
			if existing, exists := out[bucketName]; exists && existing < groupMin {
				out[bucketName] = existing
			} else {
				out[bucketName] = groupMin
			}
		}
		return out, nil
	}

	// Schema 2: pre-normalized {"buckets": {"bucket": ratio}}.
	if env.Buckets != nil {
		if len(env.Buckets) == 0 {
			return nil, fmt.Errorf("%w: empty buckets map in probe JSON", ErrInvalidQuotaRatio)
		}
		out := make(map[string]float64, len(env.Buckets))
		for k, v := range env.Buckets {
			if strings.TrimSpace(k) == "" {
				return nil, fmt.Errorf("%w: empty bucket key in buckets map", ErrInvalidQuotaRatio)
			}
			if v == nil {
				return nil, fmt.Errorf("%w: bucket %q is null", ErrInvalidQuotaRatio, k)
			}
			norm, err := normalizeRatioNoThreshold(*v)
			if err != nil {
				return nil, fmt.Errorf("bucket %q: %w", k, err)
			}
			out[k] = norm
		}
		return out, nil
	}

	// Schema 3: flat {"bucket": ratio}.
	var flat map[string]*float64
	if err := json.Unmarshal(trimmed, &flat); err != nil {
		return nil, fmt.Errorf("%w: unrecognized flat probe JSON: %v", ErrQuotaProbeFailed, err)
	}
	if len(flat) == 0 {
		return nil, fmt.Errorf("%w: empty flat probe JSON", ErrInvalidQuotaRatio)
	}
	out := make(map[string]float64, len(flat))
	for k, v := range flat {
		if strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("%w: empty bucket key in flat probe JSON", ErrInvalidQuotaRatio)
		}
		if v == nil {
			return nil, fmt.Errorf("%w: bucket %q is null", ErrInvalidQuotaRatio, k)
		}
		norm, err := normalizeRatioNoThreshold(*v)
		if err != nil {
			return nil, fmt.Errorf("bucket %q: %w", k, err)
		}
		out[k] = norm
	}
	return out, nil
}

// ResolveBucket resolves the quota bucket for (engineSpec, modelID).
// BucketModelGlobs are checked first (deterministic sorted bucket order, case-insensitive)
// so multi-model engines route each model to its isolated bucket before falling back to
// engineSpec.QuotaBucket.
func ResolveBucket(engineSpec config.EngineSpec, cfg config.QuotaConfig, modelID string) (string, error) {
	if modelID != "" && len(cfg.BucketModelGlobs) > 0 {
		buckets := make([]string, 0, len(cfg.BucketModelGlobs))
		for b := range cfg.BucketModelGlobs {
			buckets = append(buckets, b)
		}
		sort.Strings(buckets)
		lowerModel := strings.ToLower(modelID)
		for _, bucket := range buckets {
			for _, pat := range cfg.BucketModelGlobs[bucket] {
				ok, err := glob.MatchGlobstar(strings.ToLower(pat), lowerModel)
				if err != nil {
					return "", fmt.Errorf("quota: invalid bucket glob %q for %q: %w", pat, bucket, err)
				}
				if ok {
					return bucket, nil
				}
			}
		}
	}
	if strings.TrimSpace(engineSpec.QuotaBucket) != "" {
		return engineSpec.QuotaBucket, nil
	}
	return "", nil
}

// ProbeRunner executes a quota probe command and returns its raw stdout bytes.
type ProbeRunner func(ctx context.Context, argv []string) ([]byte, error)

// CommandQuotaOption configures a CommandQuotaGuard.
type CommandQuotaOption func(*CommandQuotaGuard)

// WithCommandClock sets an injectable Clock on CommandQuotaGuard.
func WithCommandClock(clock config.Clock) CommandQuotaOption {
	return func(g *CommandQuotaGuard) {
		if clock != nil {
			g.clock = clock
		}
	}
}

// WithProbeRunner overrides subprocess execution for probe tests.
func WithProbeRunner(runner ProbeRunner) CommandQuotaOption {
	return func(g *CommandQuotaGuard) {
		if runner != nil {
			g.runner = runner
		}
	}
}

// CommandQuotaGuard executes a configured quota probe command, caches valid snapshots
// for ProbeCacheTTLS, isolates per-bucket limits via glob.MatchGlobstar, and fails closed
// on any probe, JSON, or ratio error.
type CommandQuotaGuard struct {
	cfg     config.QuotaConfig
	engines config.EnginesConfig
	clock   config.Clock
	runner  ProbeRunner

	mu        sync.Mutex
	cached    map[string]float64
	cachedAt  time.Time
	hasCache  bool
	cooldowns map[string]time.Time
	tokens    int64
	costUSD   float64
}

// NewCommandQuotaGuard constructs a CommandQuotaGuard.
func NewCommandQuotaGuard(cfg config.QuotaConfig, engines config.EnginesConfig, opts ...CommandQuotaOption) *CommandQuotaGuard {
	g := &CommandQuotaGuard{
		cfg:       cfg,
		engines:   engines,
		clock:     config.RealClock{},
		cooldowns: make(map[string]time.Time),
	}
	g.runner = g.defaultRunProbe
	for _, opt := range opts {
		if opt != nil {
			opt(g)
		}
	}
	return g
}

func (g *CommandQuotaGuard) defaultRunProbe(ctx context.Context, argv []string) ([]byte, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return nil, fmt.Errorf("%w: empty probe command", ErrQuotaProbeFailed)
	}
	timeout := time.Duration(g.cfg.ProbeTimeoutS) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	cmd.WaitDelay = 500 * time.Millisecond

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%w: %v: %s", ErrQuotaProbeFailed, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func isUnlimitedBucket(cfg config.QuotaConfig, engines config.EnginesConfig, bucket string) bool {
	trimmed := strings.TrimSpace(bucket)
	if cfg.Mode == "unlimited" || trimmed == "unlimited" {
		return true
	}
	if trimmed == "" {
		return false
	}
	for engID, spec := range engines.Engines {
		if spec.UnlimitedQuota && (engID == trimmed || spec.QuotaBucket == trimmed) {
			return true
		}
	}
	return false
}

// CheckBeforeTurn fails closed when the engine is unknown, the target bucket is exhausted,
// cooling down after 429, missing from probe output, or when the probe fails or returns invalid data.
func (g *CommandQuotaGuard) CheckBeforeTurn(ctx context.Context, engineID, modelID string) (Status, error) {
	spec, ok := g.engines.Engines[engineID]
	if !ok {
		err := fmt.Errorf("%w: unknown engine %q", ErrQuotaProbeFailed, engineID)
		return Status{Allowed: false, Reason: err.Error()}, err
	}
	if g.cfg.Mode == "unlimited" || spec.UnlimitedQuota {
		return Status{Allowed: true, Bucket: "unlimited", RemainingRatio: 1.0}, nil
	}

	bucket, err := ResolveBucket(spec, g.cfg, modelID)
	if err != nil {
		return Status{Allowed: false, Reason: err.Error()}, err
	}

	g.mu.Lock()
	now := g.clock.Now()
	if bucket != "" {
		if until, ok := g.cooldowns[bucket]; ok && now.Before(until) {
			g.mu.Unlock()
			reason := fmt.Sprintf("bucket %s in 429 cooldown until %s", bucket, until.UTC().Format(time.RFC3339))
			return Status{Allowed: false, Bucket: bucket, QuotaWarning: true, Reason: reason}, fmt.Errorf("%w: %w: %s", ErrQuotaExhausted, ErrRateLimitCooldown, reason)
		}
	}
	useCache := g.hasCache && g.cfg.ProbeCacheTTLS > 0 && now.Sub(g.cachedAt) < time.Duration(g.cfg.ProbeCacheTTLS)*time.Second
	var buckets map[string]float64
	if useCache {
		buckets = cloneFloatMap(g.cached)
	}
	g.mu.Unlock()

	if !useCache {
		if len(g.cfg.ProbeCommand) == 0 || strings.TrimSpace(g.cfg.ProbeCommand[0]) == "" {
			return Status{Allowed: false, Bucket: bucket, Reason: "missing probe_command"}, fmt.Errorf("%w: missing probe_command", ErrQuotaProbeFailed)
		}
		raw, rerr := g.runner(ctx, g.cfg.ProbeCommand)
		if rerr != nil {
			if errors.Is(rerr, ErrQuotaProbeFailed) {
				return Status{Allowed: false, Bucket: bucket, Reason: rerr.Error()}, rerr
			}
			wrapped := fmt.Errorf("%w: %v", ErrQuotaProbeFailed, rerr)
			return Status{Allowed: false, Bucket: bucket, Reason: wrapped.Error()}, wrapped
		}
		parsed, perr := ParseQuotaProbeJSON(raw, g.cfg.GroupMap, g.cfg.MinRemainingRatio)
		if perr != nil {
			return Status{Allowed: false, Bucket: bucket, Reason: perr.Error()}, perr
		}
		buckets = parsed
		g.mu.Lock()
		g.cached = cloneFloatMap(parsed)
		g.cachedAt = g.clock.Now()
		g.hasCache = true
		g.mu.Unlock()
	}

	if bucket == "" {
		// Fail closed if model cannot be mapped to a bucket when probe returned buckets.
		return Status{Allowed: false, Reason: "unable to resolve quota bucket"}, fmt.Errorf("%w: unmapped engine=%q model=%q", ErrQuotaProbeFailed, engineID, modelID)
	}
	ratio, ok := buckets[bucket]
	if !ok {
		return Status{Allowed: false, Bucket: bucket, Reason: "bucket missing from probe output"}, fmt.Errorf("%w: bucket %q absent from probe output", ErrQuotaProbeFailed, bucket)
	}

	norm, verr := ValidateAndNormalizeRatio(ratio, g.cfg.MinRemainingRatio)
	warn := norm <= g.cfg.WarnRemainingRatio
	if verr != nil {
		return Status{
			Allowed:        false,
			Bucket:         bucket,
			RemainingRatio: norm,
			QuotaWarning:   true,
			Reason:         verr.Error(),
		}, verr
	}
	return Status{
		Allowed:        true,
		Bucket:         bucket,
		RemainingRatio: norm,
		QuotaWarning:   warn,
	}, nil
}

// RecordUsage records positive token/cost usage for telemetry (no-op for unlimited buckets).
func (g *CommandQuotaGuard) RecordUsage(bucket string, tokens int64, costUSD float64) {
	if isUnlimitedBucket(g.cfg, g.engines, bucket) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if tokens > 0 {
		g.tokens += tokens
	}
	if !math.IsNaN(costUSD) && !math.IsInf(costUSD, 0) && costUSD > 0 {
		g.costUSD += costUSD
	}
}

// Record429 trips the per-bucket cooldown breaker for CircuitBreaker429S (no-op for unlimited buckets).
func (g *CommandQuotaGuard) Record429(bucket string) {
	if strings.TrimSpace(bucket) == "" || isUnlimitedBucket(g.cfg, g.engines, bucket) {
		return
	}
	ttl := time.Duration(g.cfg.CircuitBreaker429S) * time.Second
	if ttl <= 0 {
		ttl = 120 * time.Second
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cooldowns[bucket] = g.clock.Now().Add(ttl)
}

// Snapshot returns the last cached bucket statuses sorted by bucket name.
func (g *CommandQuotaGuard) Snapshot() []Status {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.cached) == 0 {
		return nil
	}
	keys := make([]string, 0, len(g.cached))
	for k := range g.cached {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	now := g.clock.Now()
	out := make([]Status, 0, len(keys))
	for _, k := range keys {
		raw := g.cached[k]
		norm, err := ValidateAndNormalizeRatio(raw, g.cfg.MinRemainingRatio)
		cooling := false
		if until, ok := g.cooldowns[k]; ok && now.Before(until) {
			cooling = true
		}
		allowed := err == nil && !cooling
		var reason string
		if cooling {
			reason = "429 cooldown"
		} else if err != nil {
			reason = err.Error()
		}
		out = append(out, Status{
			Allowed:        allowed,
			Bucket:         k,
			RemainingRatio: norm,
			QuotaWarning:   norm <= g.cfg.WarnRemainingRatio || cooling,
			Reason:         reason,
		})
	}
	return out
}

// BudgetRateGuard enforces daily/monthly token and USD cost limits plus per-bucket HTTP 429 cooldown.
type BudgetRateGuard struct {
	cfg     config.QuotaConfig
	engines config.EnginesConfig
	clock   config.Clock

	mu          sync.Mutex
	dailyTokens map[string]int64
	monthTokens map[string]int64
	dailyCost   map[string]float64
	monthCost   map[string]float64
	cooldowns   map[string]time.Time
}

// NewBudgetRateGuard constructs a BudgetRateGuard with an optional injectable Clock.
func NewBudgetRateGuard(cfg config.QuotaConfig, engines config.EnginesConfig, clock config.Clock) *BudgetRateGuard {
	if clock == nil {
		clock = config.RealClock{}
	}
	return &BudgetRateGuard{
		cfg:         cfg,
		engines:     engines,
		clock:       clock,
		dailyTokens: make(map[string]int64),
		monthTokens: make(map[string]int64),
		dailyCost:   make(map[string]float64),
		monthCost:   make(map[string]float64),
		cooldowns:   make(map[string]time.Time),
	}
}

// CheckBeforeTurn fails closed on unknown engines, checks unlimited flags, per-bucket 429 cooldown,
// and daily/monthly budgets.
func (g *BudgetRateGuard) CheckBeforeTurn(_ context.Context, engineID, modelID string) (Status, error) {
	spec, ok := g.engines.Engines[engineID]
	if !ok {
		err := fmt.Errorf("%w: unknown engine %q", ErrQuotaProbeFailed, engineID)
		return Status{Allowed: false, Reason: err.Error()}, err
	}
	if g.cfg.Mode == "unlimited" || spec.UnlimitedQuota {
		return Status{Allowed: true, Bucket: "unlimited", RemainingRatio: 1.0}, nil
	}

	bucket, err := ResolveBucket(spec, g.cfg, modelID)
	if err != nil {
		return Status{Allowed: false, Reason: err.Error()}, err
	}
	if bucket == "" {
		bucket = engineID
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock.Now().UTC()
	if until, ok := g.cooldowns[bucket]; ok && now.Before(until) {
		reason := fmt.Sprintf("bucket %s in 429 cooldown until %s", bucket, until.Format(time.RFC3339))
		return Status{Allowed: false, Bucket: bucket, QuotaWarning: true, Reason: reason},
			fmt.Errorf("%w: %w: %s", ErrQuotaExhausted, ErrRateLimitCooldown, reason)
	}

	dayKey := now.Format("2006-01-02")
	monthKey := now.Format("2006-01")
	dTok := g.dailyTokens[dayKey]
	mTok := g.monthTokens[monthKey]
	dCost := g.dailyCost[dayKey]
	mCost := g.monthCost[monthKey]

	minRem := 1.0
	updateMin := func(used, limit float64) {
		if limit <= 0 {
			return
		}
		rem := (limit - used) / limit
		if rem < 0 {
			rem = 0
		}
		if rem < minRem {
			minRem = rem
		}
	}

	if g.cfg.DailyTokenLimit > 0 && dTok >= g.cfg.DailyTokenLimit {
		return Status{Allowed: false, Bucket: bucket, RemainingRatio: 0, QuotaWarning: true, Reason: "daily token limit reached"},
			fmt.Errorf("%w: daily token limit %d reached (%d used)", ErrQuotaExhausted, g.cfg.DailyTokenLimit, dTok)
	}
	if g.cfg.MonthlyTokenLimit > 0 && mTok >= g.cfg.MonthlyTokenLimit {
		return Status{Allowed: false, Bucket: bucket, RemainingRatio: 0, QuotaWarning: true, Reason: "monthly token limit reached"},
			fmt.Errorf("%w: monthly token limit %d reached (%d used)", ErrQuotaExhausted, g.cfg.MonthlyTokenLimit, mTok)
	}
	if g.cfg.DailyCostUSDLimit > 0 && dCost >= g.cfg.DailyCostUSDLimit {
		return Status{Allowed: false, Bucket: bucket, RemainingRatio: 0, QuotaWarning: true, Reason: "daily cost limit reached"},
			fmt.Errorf("%w: daily cost limit %.4f reached (%.4f used)", ErrQuotaExhausted, g.cfg.DailyCostUSDLimit, dCost)
	}
	if g.cfg.MonthlyCostUSDLimit > 0 && mCost >= g.cfg.MonthlyCostUSDLimit {
		return Status{Allowed: false, Bucket: bucket, RemainingRatio: 0, QuotaWarning: true, Reason: "monthly cost limit reached"},
			fmt.Errorf("%w: monthly cost limit %.4f reached (%.4f used)", ErrQuotaExhausted, g.cfg.MonthlyCostUSDLimit, mCost)
	}

	updateMin(float64(dTok), float64(g.cfg.DailyTokenLimit))
	updateMin(float64(mTok), float64(g.cfg.MonthlyTokenLimit))
	updateMin(dCost, g.cfg.DailyCostUSDLimit)
	updateMin(mCost, g.cfg.MonthlyCostUSDLimit)

	return Status{
		Allowed:        true,
		Bucket:         bucket,
		RemainingRatio: minRem,
		QuotaWarning:   minRem <= g.cfg.WarnRemainingRatio,
	}, nil
}

// RecordUsage accumulates token and USD cost usage for the current UTC day and month
// (no-op for unlimited buckets).
func (g *BudgetRateGuard) RecordUsage(bucket string, tokens int64, costUSD float64) {
	if isUnlimitedBucket(g.cfg, g.engines, bucket) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock.Now().UTC()
	dayKey := now.Format("2006-01-02")
	monthKey := now.Format("2006-01")
	if tokens > 0 {
		g.dailyTokens[dayKey] += tokens
		g.monthTokens[monthKey] += tokens
	}
	if !math.IsNaN(costUSD) && !math.IsInf(costUSD, 0) && costUSD > 0 {
		g.dailyCost[dayKey] += costUSD
		g.monthCost[monthKey] += costUSD
	}
}

// Record429 trips the per-bucket cooldown circuit breaker for CircuitBreaker429S seconds
// (no-op for unlimited buckets).
func (g *BudgetRateGuard) Record429(bucket string) {
	if strings.TrimSpace(bucket) == "" || isUnlimitedBucket(g.cfg, g.engines, bucket) {
		return
	}
	ttl := time.Duration(g.cfg.CircuitBreaker429S) * time.Second
	if ttl <= 0 {
		ttl = 120 * time.Second
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cooldowns[bucket] = g.clock.Now().UTC().Add(ttl)
}

// Snapshot returns current budget utilization and any active 429 cooldown buckets.
func (g *BudgetRateGuard) Snapshot() []Status {
	if g.cfg.Mode == "unlimited" {
		return []Status{{
			Allowed:        true,
			Bucket:         "unlimited",
			RemainingRatio: 1.0,
		}}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock.Now().UTC()
	dayKey := now.Format("2006-01-02")
	monthKey := now.Format("2006-01")
	minRem := 1.0
	check := func(used, limit float64) {
		if limit <= 0 {
			return
		}
		rem := (limit - used) / limit
		if rem < 0 {
			rem = 0
		}
		if rem < minRem {
			minRem = rem
		}
	}
	check(float64(g.dailyTokens[dayKey]), float64(g.cfg.DailyTokenLimit))
	check(float64(g.monthTokens[monthKey]), float64(g.cfg.MonthlyTokenLimit))
	check(g.dailyCost[dayKey], g.cfg.DailyCostUSDLimit)
	check(g.monthCost[monthKey], g.cfg.MonthlyCostUSDLimit)

	out := []Status{{
		Allowed:        minRem > 0 || g.cfg.Mode == "unlimited",
		Bucket:         "budget",
		RemainingRatio: minRem,
		QuotaWarning:   minRem <= g.cfg.WarnRemainingRatio,
	}}
	keys := make([]string, 0, len(g.cooldowns))
	for k := range g.cooldowns {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		until := g.cooldowns[k]
		if now.Before(until) {
			out = append(out, Status{
				Allowed:        false,
				Bucket:         k,
				RemainingRatio: minRem,
				QuotaWarning:   true,
				Reason:         "429 cooldown until " + until.Format(time.RFC3339),
			})
		}
	}
	return out
}

// NewGuardFromConfig constructs the configured QuotaGuard implementation.
func NewGuardFromConfig(cfg config.QuotaConfig, engines config.EnginesConfig, clock config.Clock) Guard {
	if cfg.Mode == "command" {
		return NewCommandQuotaGuard(cfg, engines, WithCommandClock(clock))
	}
	return NewBudgetRateGuard(cfg, engines, clock)
}

func cloneFloatMap(src map[string]float64) map[string]float64 {
	dst := make(map[string]float64, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
