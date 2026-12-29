package quota

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
)

// ErrSoftQuotaFallback indicates a soft daily quota limit was reached and the caller
// should fall back to an alternate engine/model rather than waiting on exhaustion.
// It intentionally does not wrap ErrQuotaExhausted so IsWaitableExhaustion returns false.
var ErrSoftQuotaFallback = errors.New("quota: soft daily limit reached; fallback required")

// DetailedUsage captures structured request, token, and estimated USD usage totals.
type DetailedUsage struct {
	Requests            int64   `json:"requests"`
	UncachedInputTokens int64   `json:"uncached_input_tokens"`
	CachedInputTokens   int64   `json:"cached_input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	ReasoningTokens     int64   `json:"reasoning_tokens"`
	EstimatedUSD        float64 `json:"estimated_usd"`
}

// UsageStore persists and queries hourly aggregated bucket usage totals.
type UsageStore interface {
	AddHourlyUsage(ctx context.Context, bucket string, hourUnix int64, delta DetailedUsage, nowUnix int64) error
	QueryUsageWindow(ctx context.Context, bucket string, sinceHourUnix, untilHourUnix int64) (DetailedUsage, error)
}

// BucketPolicy describes resolved quota enforcement, fallback, and pricing policy for an engine/model.
type BucketPolicy struct {
	Bucket                 string  `json:"bucket"`
	Mode                   string  `json:"mode"`
	WaitOnExhaustion       bool    `json:"wait_on_exhaustion"`
	FallbackEngine         string  `json:"fallback_engine,omitempty"`
	FallbackModel          string  `json:"fallback_model,omitempty"`
	FallbackEffort         string  `json:"fallback_effort,omitempty"`
	PricingInputPerM       float64 `json:"pricing_input_per_m,omitempty"`
	PricingCachedInputPerM float64 `json:"pricing_cached_input_per_m,omitempty"`
	PricingOutputPerM      float64 `json:"pricing_output_per_m,omitempty"`
	DailyCostUSDLimit      float64 `json:"daily_cost_usd_limit,omitempty"`
	Rolling24hCostUSDLimit float64 `json:"rolling_24h_cost_usd_limit,omitempty"`
	MonthlyCostUSDLimit    float64 `json:"monthly_cost_usd_limit,omitempty"`
	SoftDailyLimit         bool    `json:"soft_daily_limit,omitempty"`
	OnSoftDailyLimit       string  `json:"on_soft_daily_limit,omitempty"`
}

// BucketPolicyInspector exposes resolved per-bucket quota policy for an engine/model pair.
type BucketPolicyInspector interface {
	InspectBucketPolicy(engineID, modelID string) (BucketPolicy, bool)
}

// DetailedUsageRecorder records structured token and estimated USD usage for a bucket.
type DetailedUsageRecorder interface {
	RecordDetailedUsage(ctx context.Context, bucket string, usage DetailedUsage) error
}

// TTLRatelimitRecorder trips a bucket's HTTP 429 cooldown with an explicit TTL.
type TTLRatelimitRecorder interface {
	Record429WithTTL(bucket string, ttl time.Duration)
}

// BucketTelemetry captures comprehensive per-bucket quota status, spend windows,
// cache efficiency, and fallback routing metadata for observability.
type BucketTelemetry struct {
	Bucket             string     `json:"bucket"`
	Mode               string     `json:"mode"`
	Allowed            bool       `json:"allowed"`
	QuotaWarning       bool       `json:"quota_warning"`
	RemainingRatio     float64    `json:"remaining_ratio"`
	Reason             string     `json:"reason,omitempty"`
	ResetAt            *time.Time `json:"reset_at,omitempty"`
	DailyUsedUSD       float64    `json:"daily_used_usd"`
	DailyLimitUSD      float64    `json:"daily_limit_usd"`
	SoftDailyLimit     bool       `json:"soft_daily_limit"`
	Rolling24hUsedUSD  float64    `json:"rolling_24h_used_usd"`
	Rolling24hLimitUSD float64    `json:"rolling_24h_limit_usd"`
	MonthlyUsedUSD     float64    `json:"monthly_used_usd"`
	MonthlyLimitUSD    float64    `json:"monthly_limit_usd"`
	BillingCycleStart  *time.Time `json:"billing_cycle_start,omitempty"`
	BillingCycleEnd    *time.Time `json:"billing_cycle_end,omitempty"`
	CacheHitRatio24h   float64    `json:"cache_hit_ratio_24h"`
	FallbackEngine     string     `json:"fallback_engine,omitempty"`
	FallbackModel      string     `json:"fallback_model,omitempty"`
	FallbackEffort     string     `json:"fallback_effort,omitempty"`
}

// TelemetrySnapshotter returns a deterministic per-bucket telemetry snapshot.
type TelemetrySnapshotter interface {
	BucketTelemetrySnapshot(ctx context.Context) []BucketTelemetry
}

// EstimateCostUSD normalizes token counts, attributes any excess total tokens beyond
// prompt+completion as reasoning tokens billed at the output rate, and estimates USD cost.
func EstimateCostUSD(
	promptTokens, cachedPromptTokens, completionTokens, totalTokens int64,
	pricingInputPerM, pricingCachedPerM, pricingOutputPerM float64,
) (DetailedUsage, float64) {
	if promptTokens < 0 {
		promptTokens = 0
	}
	if cachedPromptTokens < 0 {
		cachedPromptTokens = 0
	}
	if completionTokens < 0 {
		completionTokens = 0
	}
	if totalTokens < 0 {
		totalTokens = 0
	}

	cached := cachedPromptTokens
	if cached > promptTokens {
		cached = promptTokens
	}
	uncached := promptTokens - cached

	var excess int64
	if totalTokens > promptTokens && totalTokens-promptTokens > completionTokens {
		excess = totalTokens - promptTokens - completionTokens
	}
	effectiveOut := completionTokens + excess

	inPerM := sanitizePositiveFloat(pricingInputPerM)
	cachedPerM := sanitizePositiveFloat(pricingCachedPerM)
	outPerM := sanitizePositiveFloat(pricingOutputPerM)

	cost := (float64(uncached)*inPerM + float64(cached)*cachedPerM + float64(effectiveOut)*outPerM) / 1e6
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
		cost = 0
	}

	usage := DetailedUsage{
		Requests:            1,
		UncachedInputTokens: uncached,
		CachedInputTokens:   cached,
		OutputTokens:        completionTokens,
		ReasoningTokens:     excess,
		EstimatedUSD:        cost,
	}
	return usage, cost
}

func sanitizePositiveFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

// Status describes the result of a pre-turn quota check or current bucket snapshot.
type Status struct {
	Allowed        bool       `json:"allowed"`
	Bucket         string     `json:"bucket"`
	RemainingRatio float64    `json:"remaining_ratio"`
	QuotaWarning   bool       `json:"quota_warning"`
	Reason         string     `json:"reason,omitempty"`
	ResetAt        *time.Time `json:"reset_at,omitempty"`
}

// Guard checks quota before spawning a turn and tracks usage/429 events.
type Guard interface {
	CheckBeforeTurn(ctx context.Context, engineID, modelID string) (Status, error)
	RecordUsage(bucket string, tokens int64, costUSD float64)
	Record429(bucket string)
	Snapshot() []Status
}

// cooldownBreaker tracks per-bucket HTTP 429 cooldown expirations normalized to UTC.
type cooldownBreaker struct {
	until map[string]time.Time
}

func newCooldownBreaker() cooldownBreaker {
	return cooldownBreaker{until: make(map[string]time.Time)}
}

func (cb *cooldownBreaker) trip(bucket string, now time.Time, ttl time.Duration) {
	if ttl <= 0 {
		ttl = 120 * time.Second
	}
	cb.until[bucket] = now.UTC().Add(ttl)
}

func (cb *cooldownBreaker) active(bucket string, now time.Time) (time.Time, bool) {
	u, ok := cb.until[bucket]
	if !ok {
		return time.Time{}, false
	}
	if !now.UTC().Before(u) {
		delete(cb.until, bucket)
		return time.Time{}, false
	}
	return u, true
}

func (cb *cooldownBreaker) activeBuckets(now time.Time) []string {
	utcNow := now.UTC()
	var keys []string
	for k, u := range cb.until {
		if utcNow.Before(u) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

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
			g.adapter = nil
		}
	}
}

// WithProbeAdapter supplies a custom ProbeAdapter (e.g. HTTP/SDK quota fetcher).
func WithProbeAdapter(a ProbeAdapter) CommandQuotaOption {
	return func(g *CommandQuotaGuard) {
		if a != nil {
			g.adapter = a
		}
	}
}

// CommandQuotaGuard executes a configured quota probe command (or ProbeAdapter),
// caches valid snapshots for ProbeCacheTTLS, isolates per-bucket limits via
// glob.MatchGlobstar, and fails closed on any probe, JSON, or ratio error.
type CommandQuotaGuard struct {
	cfg     config.QuotaConfig
	engines config.EnginesConfig
	clock   config.Clock
	runner  ProbeRunner
	adapter ProbeAdapter

	mu            sync.Mutex
	cached        map[string]float64
	cachedResetAt map[string]*time.Time
	cachedAt      time.Time
	hasCache      bool
	cooldowns     cooldownBreaker
	tokens        int64
	costUSD       float64
}

// NewCommandQuotaGuard constructs a CommandQuotaGuard.
func NewCommandQuotaGuard(cfg config.QuotaConfig, engines config.EnginesConfig, opts ...CommandQuotaOption) *CommandQuotaGuard {
	g := &CommandQuotaGuard{
		cfg:       cfg,
		engines:   engines,
		clock:     config.RealClock{},
		cooldowns: newCooldownBreaker(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(g)
		}
	}
	if g.adapter == nil {
		g.adapter = NewCommandProbeAdapter(cfg, g.runner)
	}
	return g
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
		if until, cooling := g.cooldowns.active(bucket, now); cooling {
			g.mu.Unlock()
			u := until.UTC()
			reason := fmt.Sprintf("bucket %s in 429 cooldown until %s", bucket, u.Format(time.RFC3339))
			return Status{Allowed: false, Bucket: bucket, QuotaWarning: true, Reason: reason, ResetAt: &u}, fmt.Errorf("%w: %w: %s", ErrQuotaExhausted, ErrRateLimitCooldown, reason)
		}
	}
	useCache := g.hasCache && g.cfg.ProbeCacheTTLS > 0 && now.Sub(g.cachedAt) < time.Duration(g.cfg.ProbeCacheTTLS)*time.Second
	var buckets map[string]float64
	var resetAts map[string]*time.Time
	if useCache {
		buckets = cloneFloatMap(g.cached)
		resetAts = cloneTimeMap(g.cachedResetAt)
	}
	g.mu.Unlock()

	if !useCache {
		var parsed map[string]float64
		var parsedResetAts map[string]*time.Time
		var ferr error
		if detailed, ok := g.adapter.(DetailedProbeAdapter); ok {
			var details map[string]BucketSnapshot
			details, ferr = detailed.FetchBucketDetails(ctx)
			if ferr == nil {
				parsed = make(map[string]float64, len(details))
				parsedResetAts = make(map[string]*time.Time, len(details))
				for k, snap := range details {
					parsed[k] = snap.RemainingRatio
					if snap.ResetAt != nil {
						parsedResetAts[k] = cloneTimePtr(snap.ResetAt)
					}
				}
			}
		} else {
			parsed, ferr = g.adapter.FetchBuckets(ctx)
		}
		if ferr != nil {
			if !errors.Is(ferr, ErrQuotaProbeFailed) &&
				!errors.Is(ferr, ErrInvalidQuotaRatio) &&
				!errors.Is(ferr, ErrQuotaExhausted) &&
				!errors.Is(ferr, ErrRateLimitCooldown) {
				ferr = fmt.Errorf("%w: %w", ErrQuotaProbeFailed, ferr)
			}
			return Status{Allowed: false, Bucket: bucket, Reason: ferr.Error()}, ferr
		}
		normalized, nerr := normalizeProbeBuckets(parsed)
		if nerr != nil {
			return Status{Allowed: false, Bucket: bucket, Reason: nerr.Error()}, nerr
		}
		buckets = normalized
		resetAts = parsedResetAts
		g.mu.Lock()
		g.cached = cloneFloatMap(normalized)
		g.cachedResetAt = cloneTimeMap(parsedResetAts)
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

	resetAt := resetAts[bucket]
	norm, verr := ValidateAndNormalizeRatio(ratio, g.cfg.MinRemainingRatio)
	warn := norm <= g.cfg.WarnRemainingRatio
	if verr != nil {
		return Status{
			Allowed:        false,
			Bucket:         bucket,
			RemainingRatio: norm,
			QuotaWarning:   true,
			Reason:         verr.Error(),
			ResetAt:        cloneTimePtr(resetAt),
		}, verr
	}
	return Status{
		Allowed:        true,
		Bucket:         bucket,
		RemainingRatio: norm,
		QuotaWarning:   warn,
		ResetAt:        cloneTimePtr(resetAt),
	}, nil
}

// InvalidateCache clears the cached probe state so the next CheckBeforeTurn re-probes.
func (g *CommandQuotaGuard) InvalidateCache() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hasCache = false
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
	g.Record429WithTTL(bucket, 0)
}

// Record429WithTTL trips the per-bucket cooldown breaker for ttl (defaulting to
// CircuitBreaker429S when ttl <= 0; no-op for blank or unlimited buckets).
func (g *CommandQuotaGuard) Record429WithTTL(bucket string, ttl time.Duration) {
	b := strings.TrimSpace(bucket)
	if b == "" || isUnlimitedBucket(g.cfg, g.engines, b) {
		return
	}
	if ttl <= 0 {
		ttl = time.Duration(g.cfg.CircuitBreaker429S) * time.Second
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cooldowns.trip(b, g.clock.Now(), ttl)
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
		until, cooling := g.cooldowns.active(k, now)
		allowed := err == nil && !cooling
		var reason string
		var resetAt *time.Time
		if cooling {
			reason = "429 cooldown"
			u := until.UTC()
			resetAt = &u
		} else {
			if err != nil {
				reason = err.Error()
			}
			resetAt = cloneTimePtr(g.cachedResetAt[k])
		}
		out = append(out, Status{
			Allowed:        allowed,
			Bucket:         k,
			RemainingRatio: norm,
			QuotaWarning:   norm <= g.cfg.WarnRemainingRatio || cooling,
			Reason:         reason,
			ResetAt:        resetAt,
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
	cooldowns   cooldownBreaker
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
		cooldowns:   newCooldownBreaker(),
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
	if until, cooling := g.cooldowns.active(bucket, now); cooling {
		u := until.UTC()
		reason := fmt.Sprintf("bucket %s in 429 cooldown until %s", bucket, u.Format(time.RFC3339))
		return Status{Allowed: false, Bucket: bucket, QuotaWarning: true, Reason: reason, ResetAt: &u},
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
		resetAt := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
		return Status{Allowed: false, Bucket: bucket, RemainingRatio: 0, QuotaWarning: true, Reason: "daily token limit reached", ResetAt: &resetAt},
			fmt.Errorf("%w: daily token limit %d reached (%d used)", ErrQuotaExhausted, g.cfg.DailyTokenLimit, dTok)
	}
	if g.cfg.MonthlyTokenLimit > 0 && mTok >= g.cfg.MonthlyTokenLimit {
		resetAt := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		return Status{Allowed: false, Bucket: bucket, RemainingRatio: 0, QuotaWarning: true, Reason: "monthly token limit reached", ResetAt: &resetAt},
			fmt.Errorf("%w: monthly token limit %d reached (%d used)", ErrQuotaExhausted, g.cfg.MonthlyTokenLimit, mTok)
	}
	if g.cfg.DailyCostUSDLimit > 0 && dCost >= g.cfg.DailyCostUSDLimit {
		resetAt := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
		return Status{Allowed: false, Bucket: bucket, RemainingRatio: 0, QuotaWarning: true, Reason: "daily cost limit reached", ResetAt: &resetAt},
			fmt.Errorf("%w: daily cost limit %.4f reached (%.4f used)", ErrQuotaExhausted, g.cfg.DailyCostUSDLimit, dCost)
	}
	if g.cfg.MonthlyCostUSDLimit > 0 && mCost >= g.cfg.MonthlyCostUSDLimit {
		resetAt := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		return Status{Allowed: false, Bucket: bucket, RemainingRatio: 0, QuotaWarning: true, Reason: "monthly cost limit reached", ResetAt: &resetAt},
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
	g.Record429WithTTL(bucket, 0)
}

// Record429WithTTL trips the per-bucket cooldown circuit breaker for ttl (defaulting to
// CircuitBreaker429S when ttl <= 0; no-op for blank or unlimited buckets).
func (g *BudgetRateGuard) Record429WithTTL(bucket string, ttl time.Duration) {
	b := strings.TrimSpace(bucket)
	if b == "" || isUnlimitedBucket(g.cfg, g.engines, b) {
		return
	}
	if ttl <= 0 {
		ttl = time.Duration(g.cfg.CircuitBreaker429S) * time.Second
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cooldowns.trip(b, g.clock.Now(), ttl)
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
	for _, k := range g.cooldowns.activeBuckets(now) {
		if until, ok := g.cooldowns.active(k, now); ok {
			u := until.UTC()
			out = append(out, Status{
				Allowed:        false,
				Bucket:         k,
				RemainingRatio: minRem,
				QuotaWarning:   true,
				Reason:         "429 cooldown until " + u.Format(time.RFC3339),
				ResetAt:        &u,
			})
		}
	}
	return out
}

// GuardFactory constructs a Guard for a quota mode.
type GuardFactory func(cfg config.QuotaConfig, engines config.EnginesConfig, clock config.Clock) Guard

var defaultGuardFactories = map[string]GuardFactory{
	"command": func(cfg config.QuotaConfig, engines config.EnginesConfig, clock config.Clock) Guard {
		return NewCommandQuotaGuard(cfg, engines, WithCommandClock(clock))
	},
	"budget_rate": func(cfg config.QuotaConfig, engines config.EnginesConfig, clock config.Clock) Guard {
		return NewBudgetRateGuard(cfg, engines, clock)
	},
	"unlimited": func(cfg config.QuotaConfig, engines config.EnginesConfig, clock config.Clock) Guard {
		return NewBudgetRateGuard(cfg, engines, clock)
	},
}

// NewGuardFromConfig constructs the configured QuotaGuard implementation.
func NewGuardFromConfig(cfg config.QuotaConfig, engines config.EnginesConfig, clock config.Clock) Guard {
	if fn, ok := defaultGuardFactories[cfg.Mode]; ok {
		return fn(cfg, engines, clock)
	}
	return NewBudgetRateGuard(cfg, engines, clock)
}

func normalizeProbeBuckets(raw map[string]float64) (map[string]float64, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty buckets map from probe adapter", ErrInvalidQuotaRatio)
	}
	out := make(map[string]float64, len(raw))
	for k, v := range raw {
		if strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("%w: empty bucket key from probe adapter", ErrInvalidQuotaRatio)
		}
		norm, err := normalizeRatioNoThreshold(v)
		if err != nil {
			return nil, fmt.Errorf("bucket %q: %w", k, err)
		}
		out[k] = norm
	}
	return out, nil
}

func cloneFloatMap(src map[string]float64) map[string]float64 {
	dst := make(map[string]float64, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func cloneTimeMap(src map[string]*time.Time) map[string]*time.Time {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]*time.Time, len(src))
	for k, v := range src {
		if v != nil {
			dst[k] = cloneTimePtr(v)
		}
	}
	return dst
}

// CacheInvalidator is optionally implemented by guards that cache quota probe responses.
type CacheInvalidator interface {
	InvalidateCache()
}

var (
	_ Guard                = (*CommandQuotaGuard)(nil)
	_ CacheInvalidator     = (*CommandQuotaGuard)(nil)
	_ TTLRatelimitRecorder = (*CommandQuotaGuard)(nil)
	_ Guard                = (*BudgetRateGuard)(nil)
	_ TTLRatelimitRecorder = (*BudgetRateGuard)(nil)
)

// WaitOptions configures quota exhaustion waiting behavior in WaitUntilAvailable.
type WaitOptions struct {
	WaitOnExhaustion bool
	PollInterval     time.Duration
	MaxWait          time.Duration
	MaxSleepChunk    time.Duration
	Clock            config.Clock
	Sleep            func(ctx context.Context, d time.Duration) error
	OnWait           func(st Status, nextCheck time.Time, attempt int)
}

// IsWaitableExhaustion reports whether err represents a recoverable quota exhaustion
// or upstream HTTP 429 cooldown condition.
func IsWaitableExhaustion(err error) bool {
	return errors.Is(err, ErrQuotaExhausted) || errors.Is(err, ErrRateLimitCooldown)
}

func defaultWaitSleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(d)
	defer func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// WaitUntilAvailable checks quota via g.CheckBeforeTurn and, when opts.WaitOnExhaustion
// is enabled and the error is waitable exhaustion or 429 cooldown, sleeps in bounded chunks
// (preferring st.ResetAt + 2s when available) until quota recovers, MaxWait is exceeded,
// ctx is cancelled, or an unrecoverable error occurs.
func WaitUntilAvailable(ctx context.Context, g Guard, engineID, modelID string, opts WaitOptions) (Status, error) {
	if g == nil {
		return Status{Allowed: true}, nil
	}
	st, err := g.CheckBeforeTurn(ctx, engineID, modelID)
	if err == nil {
		return st, nil
	}
	if !opts.WaitOnExhaustion || !IsWaitableExhaustion(err) {
		return st, err
	}

	clock := opts.Clock
	if clock == nil {
		clock = config.RealClock{}
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = 60 * time.Second
	}
	maxChunk := opts.MaxSleepChunk
	if maxChunk <= 0 {
		maxChunk = 5 * time.Minute
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = defaultWaitSleep
	}

	start := clock.Now()
	attempt := 0
	consecutiveProbeErrs := 0

	for {
		now := clock.Now()
		if opts.MaxWait > 0 && now.Sub(start) >= opts.MaxWait {
			return st, err
		}

		var d time.Duration
		if st.ResetAt != nil {
			untilReset := st.ResetAt.Sub(now)
			if untilReset > 0 {
				d = untilReset + 2*time.Second
				if d > maxChunk {
					d = maxChunk
				}
			} else {
				d = poll
			}
		} else {
			d = poll
		}

		if opts.MaxWait > 0 {
			rem := opts.MaxWait - now.Sub(start)
			if rem <= 0 {
				return st, err
			}
			if d > rem {
				d = rem
			}
		}

		attempt++
		if opts.OnWait != nil {
			opts.OnWait(st, now.Add(d), attempt)
		}

		if sleepErr := sleepFn(ctx, d); sleepErr != nil {
			return Status{}, sleepErr
		}

		if inv, ok := g.(CacheInvalidator); ok {
			inv.InvalidateCache()
		}

		st, err = g.CheckBeforeTurn(ctx, engineID, modelID)
		if err == nil {
			return st, nil
		}
		if IsWaitableExhaustion(err) {
			consecutiveProbeErrs = 0
			continue
		}
		if errors.Is(err, ErrQuotaProbeFailed) {
			consecutiveProbeErrs++
			if consecutiveProbeErrs > 5 {
				return st, err
			}
			continue
		}
		return st, err
	}
}
