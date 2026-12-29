package quota

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
)

// CompositeOption configures a CompositeGuard.
type CompositeOption func(*CompositeGuard)

// WithCompositeClock sets an injectable Clock on CompositeGuard.
func WithCompositeClock(clock config.Clock) CompositeOption {
	return func(g *CompositeGuard) {
		if clock != nil {
			g.clock = clock
		}
	}
}

// WithDefaultGuard supplies the fallback Guard used for buckets not configured in cfg.Buckets
// and for per-bucket command-mode entries.
func WithDefaultGuard(defaultGuard Guard) CompositeOption {
	return func(g *CompositeGuard) {
		if defaultGuard != nil {
			g.defaultGuard = defaultGuard
		}
	}
}

// CompositeGuard combines per-bucket billing-cycle budget tracking, rolling 24h limits,
// soft daily fallback/warn enforcement, and 429 TTL cooldowns with a fallback Guard.
type CompositeGuard struct {
	cfg          config.QuotaConfig
	engines      config.EnginesConfig
	store        UsageStore
	clock        config.Clock
	defaultGuard Guard
	cmdGuard     Guard

	mu        sync.Mutex
	cooldowns cooldownBreaker
	memUsage  map[string]map[int64]DetailedUsage
}

var (
	_ Guard                 = (*CompositeGuard)(nil)
	_ CacheInvalidator      = (*CompositeGuard)(nil)
	_ BucketPolicyInspector = (*CompositeGuard)(nil)
	_ DetailedUsageRecorder = (*CompositeGuard)(nil)
	_ TTLRatelimitRecorder  = (*CompositeGuard)(nil)
	_ TelemetrySnapshotter  = (*CompositeGuard)(nil)
)

// NewCompositeGuard constructs a CompositeGuard backed by store (or an in-memory hourly
// map when store is nil). When no default guard is supplied via WithDefaultGuard, it
// initializes one via NewGuardFromConfig(cfg, engines, clock) and constructs a dedicated
// command-mode guard when any bucket configures Mode == "command" under a non-command
// top-level mode.
func NewCompositeGuard(
	cfg config.QuotaConfig,
	engines config.EnginesConfig,
	store UsageStore,
	opts ...CompositeOption,
) *CompositeGuard {
	g := &CompositeGuard{
		cfg:       cfg,
		engines:   engines,
		store:     store,
		clock:     config.RealClock{},
		cooldowns: newCooldownBreaker(),
		memUsage:  make(map[string]map[int64]DetailedUsage),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(g)
		}
	}
	defaultInjected := g.defaultGuard != nil
	if !defaultInjected {
		g.defaultGuard = NewGuardFromConfig(cfg, engines, g.clock)
	}
	hasCommandBucket := false
	for _, bcfg := range cfg.Buckets {
		if bcfg.Mode == "command" {
			hasCommandBucket = true
			break
		}
	}
	if hasCommandBucket {
		if defaultInjected || cfg.Mode == "command" {
			g.cmdGuard = g.defaultGuard
		} else {
			cmdCfg := cfg
			cmdCfg.Mode = "command"
			g.cmdGuard = NewGuardFromConfig(cmdCfg, engines, g.clock)
		}
	}
	return g
}

func (g *CompositeGuard) commandGuard() Guard {
	if g.cmdGuard != nil {
		return g.cmdGuard
	}
	return g.defaultGuard
}

// resolveBucket checks explicit EngineSpec.QuotaBucket against cfg.Buckets BEFORE
// falling back to ResolveBucket (cfg.BucketModelGlobs -> EngineSpec.QuotaBucket).
func (g *CompositeGuard) resolveBucket(spec config.EngineSpec, modelID string) (string, error) {
	if explicit := strings.TrimSpace(spec.QuotaBucket); explicit != "" {
		if _, ok := g.cfg.Buckets[spec.QuotaBucket]; ok {
			return spec.QuotaBucket, nil
		}
		if _, ok := g.cfg.Buckets[explicit]; ok {
			return explicit, nil
		}
	}
	return ResolveBucket(spec, g.cfg, modelID)
}

func (g *CompositeGuard) isUnlimited(bucket string) bool {
	trimmed := strings.TrimSpace(bucket)
	if trimmed == "unlimited" {
		return true
	}
	if bcfg, ok := g.cfg.Buckets[trimmed]; ok {
		return bcfg.Mode == "unlimited"
	}
	return isUnlimitedBucket(g.cfg, g.engines, trimmed)
}

func floorHourUnix(t time.Time) int64 {
	u := t.UTC().Unix()
	rem := u % 3600
	if rem == 0 {
		return u
	}
	if u < 0 {
		return u - rem - 3600
	}
	return u - rem
}

func ceilHourUnix(t time.Time) int64 {
	u := t.UTC().Unix()
	if u%3600 == 0 {
		return u
	}
	return floorHourUnix(t) + 3600
}

func loadBucketLocation(tz string) *time.Location {
	trimmed := strings.TrimSpace(tz)
	if trimmed == "" || strings.EqualFold(trimmed, "UTC") {
		return time.UTC
	}
	loc, err := time.LoadLocation(trimmed)
	if err != nil {
		return time.UTC
	}
	return loc
}

func daysInMonth(year int, month time.Month, loc *time.Location) int {
	if loc == nil {
		loc = time.UTC
	}
	return time.Date(year, month+1, 0, 0, 0, 0, 0, loc).Day()
}

func prevMonth(year int, month time.Month) (int, time.Month) {
	if month == time.January {
		return year - 1, time.December
	}
	return year, month - 1
}

func nextMonth(year int, month time.Month) (int, time.Month) {
	if month == time.December {
		return year + 1, time.January
	}
	return year, month + 1
}

func cycleAnchor(year int, month time.Month, cycleDay int, loc *time.Location) time.Time {
	dim := daysInMonth(year, month, loc)
	day := cycleDay
	if day > dim {
		day = dim
	}
	return time.Date(year, month, day, 0, 0, 0, 0, loc)
}

// billingCycleWindow computes the half-open billing cycle [start, end) containing now
// in loc using pure integer year/month arithmetic (never time.AddDate(0, +/-1, 0)),
// clamping cycleDay to each month's actual day count.
func billingCycleWindow(now time.Time, cycleDay int, loc *time.Location) (start, end time.Time) {
	if loc == nil {
		loc = time.UTC
	}
	if cycleDay < 1 {
		cycleDay = 1
	} else if cycleDay > 31 {
		cycleDay = 31
	}
	nowInLoc := now.In(loc)
	y, m, _ := nowInLoc.Date()
	anchor := cycleAnchor(y, m, cycleDay, loc)
	if nowInLoc.Before(anchor) {
		py, pm := prevMonth(y, m)
		return cycleAnchor(py, pm, cycleDay, loc), anchor
	}
	ny, nm := nextMonth(y, m)
	return anchor, cycleAnchor(ny, nm, cycleDay, loc)
}

func dailyWindow(now time.Time, loc *time.Location) (start, end time.Time) {
	if loc == nil {
		loc = time.UTC
	}
	nowInLoc := now.In(loc)
	y, m, d := nowInLoc.Date()
	start = time.Date(y, m, d, 0, 0, 0, 0, loc)
	end = time.Date(y, m, d+1, 0, 0, 0, 0, loc)
	return start, end
}

func addDetailedUsage(dst, src DetailedUsage) DetailedUsage {
	return DetailedUsage{
		Requests:            dst.Requests + src.Requests,
		UncachedInputTokens: dst.UncachedInputTokens + src.UncachedInputTokens,
		CachedInputTokens:   dst.CachedInputTokens + src.CachedInputTokens,
		OutputTokens:        dst.OutputTokens + src.OutputTokens,
		ReasoningTokens:     dst.ReasoningTokens + src.ReasoningTokens,
		EstimatedUSD:        dst.EstimatedUSD + src.EstimatedUSD,
	}
}

func detailedTotalTokens(u DetailedUsage) int64 {
	return u.UncachedInputTokens + u.CachedInputTokens + u.OutputTokens + u.ReasoningTokens
}

func cacheHitRatio(u DetailedUsage) float64 {
	denom := u.UncachedInputTokens + u.CachedInputTokens
	if denom <= 0 || u.CachedInputTokens <= 0 {
		return 0
	}
	r := float64(u.CachedInputTokens) / float64(denom)
	if r > 1 {
		return 1
	}
	return r
}

func sanitizeDetailedUsage(u DetailedUsage) DetailedUsage {
	clean := DetailedUsage{
		Requests:            max(int64(0), u.Requests),
		UncachedInputTokens: max(int64(0), u.UncachedInputTokens),
		CachedInputTokens:   max(int64(0), u.CachedInputTokens),
		OutputTokens:        max(int64(0), u.OutputTokens),
		ReasoningTokens:     max(int64(0), u.ReasoningTokens),
	}
	if !math.IsNaN(u.EstimatedUSD) && !math.IsInf(u.EstimatedUSD, 0) && u.EstimatedUSD > 0 {
		clean.EstimatedUSD = u.EstimatedUSD
	}
	return clean
}

func isZeroUsage(u DetailedUsage) bool {
	return u.Requests == 0 &&
		u.UncachedInputTokens == 0 &&
		u.CachedInputTokens == 0 &&
		u.OutputTokens == 0 &&
		u.ReasoningTokens == 0 &&
		u.EstimatedUSD == 0
}

func effectiveBucketMode(bcfg config.QuotaBucketConfig) string {
	if strings.TrimSpace(bcfg.Mode) == "" {
		return "budget_rate"
	}
	return bcfg.Mode
}

func (g *CompositeGuard) recordMemUsage(bucket string, hourUnix int64, delta DetailedUsage) {
	g.mu.Lock()
	defer g.mu.Unlock()
	hours := g.memUsage[bucket]
	if hours == nil {
		hours = make(map[int64]DetailedUsage)
		g.memUsage[bucket] = hours
	}
	hours[hourUnix] = addDetailedUsage(hours[hourUnix], delta)
}

func (g *CompositeGuard) queryMemWindow(bucket string, sinceHourUnix, untilHourUnix int64) DetailedUsage {
	g.mu.Lock()
	defer g.mu.Unlock()
	hours := g.memUsage[bucket]
	var total DetailedUsage
	for h, u := range hours {
		if h >= sinceHourUnix && h < untilHourUnix {
			total = addDetailedUsage(total, u)
		}
	}
	return total
}

func (g *CompositeGuard) queryWindow(ctx context.Context, bucket string, sinceHourUnix, untilHourUnix int64) (DetailedUsage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	mem := g.queryMemWindow(bucket, sinceHourUnix, untilHourUnix)
	if g.store != nil {
		u, err := g.store.QueryUsageWindow(ctx, bucket, sinceHourUnix, untilHourUnix)
		if err != nil {
			return DetailedUsage{}, fmt.Errorf("%w: query usage window for bucket %q: %w", ErrQuotaProbeFailed, bucket, err)
		}
		return addDetailedUsage(u, mem), nil
	}
	return mem, nil
}

type bucketWindows struct {
	dayStart   time.Time
	dayEnd     time.Time
	cycleStart time.Time
	cycleEnd   time.Time
	nowHour    int64
	daily      DetailedUsage
	rolling24h DetailedUsage
	cycle      DetailedUsage
}

func (g *CompositeGuard) loadBucketWindows(ctx context.Context, bucket string, bcfg config.QuotaBucketConfig, now time.Time) (bucketWindows, error) {
	loc := loadBucketLocation(bcfg.BillingTimezone)
	dayStart, dayEnd := dailyWindow(now, loc)
	cycleStart, cycleEnd := billingCycleWindow(now, bcfg.BillingCycleDay, loc)
	nowHour := floorHourUnix(now)

	daily, err := g.queryWindow(ctx, bucket, floorHourUnix(dayStart), ceilHourUnix(dayEnd))
	if err != nil {
		return bucketWindows{}, err
	}
	rolling, err := g.queryWindow(ctx, bucket, nowHour-23*3600, nowHour+3600)
	if err != nil {
		return bucketWindows{}, err
	}
	cycle, err := g.queryWindow(ctx, bucket, floorHourUnix(cycleStart), ceilHourUnix(cycleEnd))
	if err != nil {
		return bucketWindows{}, err
	}

	return bucketWindows{
		dayStart:   dayStart,
		dayEnd:     dayEnd,
		cycleStart: cycleStart,
		cycleEnd:   cycleEnd,
		nowHour:    nowHour,
		daily:      daily,
		rolling24h: rolling,
		cycle:      cycle,
	}, nil
}

func evalBucketLimits(bucket string, bcfg config.QuotaBucketConfig, w bucketWindows) (Status, error) {
	cycleTokens := detailedTotalTokens(w.cycle)
	dailyTokens := detailedTotalTokens(w.daily)

	// Hard limits take strict precedence over soft daily limits.
	if bcfg.MonthlyCostUSDLimit > 0 && w.cycle.EstimatedUSD >= bcfg.MonthlyCostUSDLimit {
		resetAt := w.cycleEnd.UTC()
		reason := fmt.Sprintf("monthly cost limit %.4f reached (%.4f used)", bcfg.MonthlyCostUSDLimit, w.cycle.EstimatedUSD)
		return Status{
			Allowed:        false,
			Bucket:         bucket,
			RemainingRatio: 0,
			QuotaWarning:   true,
			Reason:         reason,
			ResetAt:        &resetAt,
		}, fmt.Errorf("%w: %s", ErrQuotaExhausted, reason)
	}
	if bcfg.MonthlyTokenLimit > 0 && cycleTokens >= bcfg.MonthlyTokenLimit {
		resetAt := w.cycleEnd.UTC()
		reason := fmt.Sprintf("monthly token limit %d reached (%d used)", bcfg.MonthlyTokenLimit, cycleTokens)
		return Status{
			Allowed:        false,
			Bucket:         bucket,
			RemainingRatio: 0,
			QuotaWarning:   true,
			Reason:         reason,
			ResetAt:        &resetAt,
		}, fmt.Errorf("%w: %s", ErrQuotaExhausted, reason)
	}
	if bcfg.Rolling24hCostUSDLimit > 0 && w.rolling24h.EstimatedUSD >= bcfg.Rolling24hCostUSDLimit {
		resetAt := time.Unix(w.nowHour+3600, 0).UTC()
		reason := fmt.Sprintf("rolling 24h cost limit %.4f reached (%.4f used)", bcfg.Rolling24hCostUSDLimit, w.rolling24h.EstimatedUSD)
		return Status{
			Allowed:        false,
			Bucket:         bucket,
			RemainingRatio: 0,
			QuotaWarning:   true,
			Reason:         reason,
			ResetAt:        &resetAt,
		}, fmt.Errorf("%w: %s", ErrQuotaExhausted, reason)
	}

	var softWarn bool
	var softReason string
	var dailyReason string
	switch {
	case bcfg.DailyCostUSDLimit > 0 && w.daily.EstimatedUSD >= bcfg.DailyCostUSDLimit:
		dailyReason = fmt.Sprintf("daily cost limit %.4f reached (%.4f used)", bcfg.DailyCostUSDLimit, w.daily.EstimatedUSD)
	case bcfg.DailyTokenLimit > 0 && dailyTokens >= bcfg.DailyTokenLimit:
		dailyReason = fmt.Sprintf("daily token limit %d reached (%d used)", bcfg.DailyTokenLimit, dailyTokens)
	}
	if dailyReason != "" {
		action := strings.ToLower(strings.TrimSpace(bcfg.OnSoftDailyLimit))
		if bcfg.SoftDailyLimit && action == "" {
			action = "fallback"
		}
		switch {
		case bcfg.SoftDailyLimit && action == "fallback":
			resetAt := w.dayEnd.UTC()
			return Status{
				Allowed:        false,
				Bucket:         bucket,
				RemainingRatio: 0,
				QuotaWarning:   true,
				Reason:         dailyReason,
				ResetAt:        &resetAt,
			}, fmt.Errorf("%w: %s", ErrSoftQuotaFallback, dailyReason)
		case bcfg.SoftDailyLimit && action == "warn":
			softWarn = true
			softReason = dailyReason
		default:
			resetAt := w.dayEnd.UTC()
			return Status{
				Allowed:        false,
				Bucket:         bucket,
				RemainingRatio: 0,
				QuotaWarning:   true,
				Reason:         dailyReason,
				ResetAt:        &resetAt,
			}, fmt.Errorf("%w: %s", ErrQuotaExhausted, dailyReason)
		}
	}

	minRem := 1.0
	updateMin := func(used, limit float64) {
		if limit <= 0 {
			return
		}
		rem := (limit - used) / limit
		if rem < 0 {
			rem = 0
		}
		if rem > 1 {
			rem = 1
		}
		if rem < minRem {
			minRem = rem
		}
	}
	updateMin(w.daily.EstimatedUSD, bcfg.DailyCostUSDLimit)
	updateMin(float64(dailyTokens), float64(bcfg.DailyTokenLimit))
	updateMin(w.rolling24h.EstimatedUSD, bcfg.Rolling24hCostUSDLimit)
	updateMin(w.cycle.EstimatedUSD, bcfg.MonthlyCostUSDLimit)
	updateMin(float64(cycleTokens), float64(bcfg.MonthlyTokenLimit))

	return Status{
		Allowed:        true,
		Bucket:         bucket,
		RemainingRatio: minRem,
		QuotaWarning:   softWarn || minRem <= bcfg.WarnRemainingRatio,
		Reason:         softReason,
	}, nil
}

func (g *CompositeGuard) activeCooldown(bucket string, now time.Time) (time.Time, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cooldowns.active(bucket, now)
}

// CheckBeforeTurn enforces per-bucket cooldowns, hard billing-cycle and rolling 24h limits,
// and soft/hard daily limits for buckets configured in cfg.Buckets, delegating unconfigured
// buckets to defaultGuard and command-mode buckets to cmdGuard (or an injected defaultGuard).
func (g *CompositeGuard) CheckBeforeTurn(ctx context.Context, engineID, modelID string) (Status, error) {
	spec, ok := g.engines.Engines[engineID]
	if !ok {
		err := fmt.Errorf("%w: unknown engine %q", ErrQuotaProbeFailed, engineID)
		return Status{Allowed: false, Reason: err.Error()}, err
	}
	if spec.UnlimitedQuota {
		return Status{Allowed: true, Bucket: "unlimited", RemainingRatio: 1.0}, nil
	}

	bucket, err := g.resolveBucket(spec, modelID)
	if err != nil {
		return Status{Allowed: false, Reason: err.Error()}, err
	}

	bcfg, inBuckets := g.cfg.Buckets[bucket]
	if !inBuckets {
		if g.defaultGuard == nil {
			err := fmt.Errorf("%w: missing default quota guard for bucket %q", ErrQuotaProbeFailed, bucket)
			return Status{Allowed: false, Bucket: bucket, Reason: err.Error()}, err
		}
		return g.defaultGuard.CheckBeforeTurn(ctx, engineID, modelID)
	}

	if bcfg.Mode == "unlimited" {
		return Status{Allowed: true, Bucket: bucket, RemainingRatio: 1.0}, nil
	}

	now := g.clock.Now()
	if until, cooling := g.activeCooldown(bucket, now); cooling {
		u := until.UTC()
		reason := fmt.Sprintf("bucket %s in 429 cooldown until %s", bucket, u.Format(time.RFC3339))
		return Status{
			Allowed:      false,
			Bucket:       bucket,
			QuotaWarning: true,
			Reason:       reason,
			ResetAt:      &u,
		}, fmt.Errorf("%w: %w: %s", ErrQuotaExhausted, ErrRateLimitCooldown, reason)
	}

	if bcfg.Mode == "command" {
		target := g.commandGuard()
		if target == nil {
			err := fmt.Errorf("%w: missing command quota guard for command bucket %q", ErrQuotaProbeFailed, bucket)
			return Status{Allowed: false, Bucket: bucket, Reason: err.Error()}, err
		}
		delegateModelID := modelID
		if _, isCmdGuard := target.(*CommandQuotaGuard); isCmdGuard && strings.TrimSpace(spec.QuotaBucket) != "" && spec.QuotaBucket == bucket {
			delegateModelID = ""
		}
		return target.CheckBeforeTurn(ctx, engineID, delegateModelID)
	}

	w, err := g.loadBucketWindows(ctx, bucket, bcfg, now)
	if err != nil {
		return Status{Allowed: false, Bucket: bucket, Reason: err.Error()}, err
	}
	return evalBucketLimits(bucket, bcfg, w)
}

// RecordDetailedUsage persists structured token and USD usage into the current UTC hour
// bucket via UsageStore (or the in-memory hourly map when store is nil), ignoring unlimited
// or blank buckets.
func (g *CompositeGuard) RecordDetailedUsage(ctx context.Context, bucket string, usage DetailedUsage) error {
	b := strings.TrimSpace(bucket)
	if b == "" || g.isUnlimited(b) {
		return nil
	}
	clean := sanitizeDetailedUsage(usage)
	if isZeroUsage(clean) {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := g.clock.Now().UTC()
	nowUnix := now.Unix()
	hourUnix := floorHourUnix(now)

	if g.store != nil {
		return g.store.AddHourlyUsage(ctx, b, hourUnix, clean, nowUnix)
	}
	g.recordMemUsage(b, hourUnix, clean)
	return nil
}

// RecordUsage records aggregate token and USD usage, delegating to RecordDetailedUsage for
// non-command buckets in cfg.Buckets, to cmdGuard for command buckets, and to defaultGuard otherwise.
func (g *CompositeGuard) RecordUsage(bucket string, tokens int64, costUSD float64) {
	b := strings.TrimSpace(bucket)
	if b == "" || g.isUnlimited(b) {
		return
	}
	if bcfg, ok := g.cfg.Buckets[b]; ok {
		if bcfg.Mode == "command" {
			if target := g.commandGuard(); target != nil {
				target.RecordUsage(b, tokens, costUSD)
			}
			return
		}
		cleanTokens := max(int64(0), tokens)
		cleanCost := sanitizePositiveFloat(costUSD)
		if cleanTokens == 0 && cleanCost == 0 {
			return
		}
		usage := DetailedUsage{
			Requests:            1,
			UncachedInputTokens: cleanTokens,
			EstimatedUSD:        cleanCost,
		}
		if err := g.RecordDetailedUsage(context.Background(), b, usage); err != nil {
			g.recordMemUsage(b, floorHourUnix(g.clock.Now().UTC()), usage)
		}
		return
	}
	if g.defaultGuard != nil {
		g.defaultGuard.RecordUsage(b, tokens, costUSD)
	}
}

// Record429 trips the cooldown breaker for bucket using the configured default TTL.
func (g *CompositeGuard) Record429(bucket string) {
	g.Record429WithTTL(bucket, 0)
}

// Record429WithTTL trips the cooldown breaker for bucket using ttl (defaulting to
// CircuitBreaker429S when ttl <= 0). Configured buckets use composite cooldowns
// (checked before budget evaluation and command-mode delegation); unconfigured
// buckets delegate to defaultGuard.
func (g *CompositeGuard) Record429WithTTL(bucket string, ttl time.Duration) {
	b := strings.TrimSpace(bucket)
	if b == "" || g.isUnlimited(b) {
		return
	}
	if _, ok := g.cfg.Buckets[b]; ok {
		if ttl <= 0 {
			ttl = time.Duration(g.cfg.CircuitBreaker429S) * time.Second
		}
		g.mu.Lock()
		g.cooldowns.trip(b, g.clock.Now(), ttl)
		g.mu.Unlock()
		return
	}
	if g.defaultGuard != nil {
		if rec, ok := g.defaultGuard.(TTLRatelimitRecorder); ok {
			rec.Record429WithTTL(b, ttl)
		} else {
			g.defaultGuard.Record429(b)
		}
	}
}

// InspectBucketPolicy resolves the effective quota policy for (engineID, modelID).
// WaitOnExhaustion honors per-bucket *bool overrides when non-nil and falls back to
// top-level cfg.WaitOnExhaustion otherwise.
func (g *CompositeGuard) InspectBucketPolicy(engineID, modelID string) (BucketPolicy, bool) {
	spec, ok := g.engines.Engines[engineID]
	if !ok {
		return BucketPolicy{}, false
	}
	if spec.UnlimitedQuota {
		return BucketPolicy{
			Bucket:           "unlimited",
			Mode:             "unlimited",
			WaitOnExhaustion: false,
		}, true
	}
	bucket, err := g.resolveBucket(spec, modelID)
	if err != nil {
		return BucketPolicy{}, false
	}
	if bcfg, ok := g.cfg.Buckets[bucket]; ok {
		waitOnExhaustion := g.cfg.WaitOnExhaustion
		if bcfg.WaitOnExhaustion != nil {
			waitOnExhaustion = *bcfg.WaitOnExhaustion
		}
		onSoft := bcfg.OnSoftDailyLimit
		if onSoft == "" && bcfg.SoftDailyLimit {
			onSoft = "fallback"
		}
		return BucketPolicy{
			Bucket:                 bucket,
			Mode:                   effectiveBucketMode(bcfg),
			WaitOnExhaustion:       waitOnExhaustion,
			FallbackEngine:         bcfg.FallbackEngine,
			FallbackModel:          bcfg.FallbackModel,
			FallbackEffort:         bcfg.FallbackEffort,
			PricingInputPerM:       bcfg.PricingInputPerM,
			PricingCachedInputPerM: bcfg.PricingCachedInputPerM,
			PricingOutputPerM:      bcfg.PricingOutputPerM,
			DailyCostUSDLimit:      bcfg.DailyCostUSDLimit,
			Rolling24hCostUSDLimit: bcfg.Rolling24hCostUSDLimit,
			MonthlyCostUSDLimit:    bcfg.MonthlyCostUSDLimit,
			SoftDailyLimit:         bcfg.SoftDailyLimit,
			OnSoftDailyLimit:       onSoft,
		}, true
	}
	mode := g.cfg.Mode
	if strings.TrimSpace(mode) == "" {
		mode = "budget_rate"
	}
	return BucketPolicy{
		Bucket:           bucket,
		Mode:             mode,
		WaitOnExhaustion: g.cfg.WaitOnExhaustion,
	}, true
}

// Snapshot returns combined statuses from defaultGuard and all configured cfg.Buckets,
// sorted deterministically by bucket name.
func (g *CompositeGuard) Snapshot() []Status {
	telemetry := g.BucketTelemetrySnapshot(context.Background())
	if len(telemetry) == 0 {
		return nil
	}
	out := make([]Status, 0, len(telemetry))
	for _, t := range telemetry {
		out = append(out, Status{
			Allowed:        t.Allowed,
			Bucket:         t.Bucket,
			RemainingRatio: t.RemainingRatio,
			QuotaWarning:   t.QuotaWarning,
			Reason:         t.Reason,
			ResetAt:        cloneTimePtr(t.ResetAt),
		})
	}
	return out
}

// BucketTelemetrySnapshot returns rich per-bucket quota and spend telemetry combining
// defaultGuard statuses and all configured cfg.Buckets sorted deterministically by bucket.
func (g *CompositeGuard) BucketTelemetrySnapshot(ctx context.Context) []BucketTelemetry {
	if ctx == nil {
		ctx = context.Background()
	}
	now := g.clock.Now()

	defaultByBucket := make(map[string]Status)
	if g.defaultGuard != nil {
		for _, st := range g.defaultGuard.Snapshot() {
			defaultByBucket[st.Bucket] = st
		}
	}
	cmdByBucket := defaultByBucket
	if g.cmdGuard != nil && g.cmdGuard != g.defaultGuard {
		cmdByBucket = make(map[string]Status)
		for _, st := range g.cmdGuard.Snapshot() {
			cmdByBucket[st.Bucket] = st
		}
	}

	defaultMode := g.cfg.Mode
	if strings.TrimSpace(defaultMode) == "" {
		defaultMode = "budget_rate"
	}

	telemetryByBucket := make(map[string]BucketTelemetry, len(defaultByBucket)+len(g.cfg.Buckets))
	for bucket, st := range defaultByBucket {
		mode := defaultMode
		if bucket == "unlimited" {
			mode = "unlimited"
		}
		telemetryByBucket[bucket] = BucketTelemetry{
			Bucket:         bucket,
			Mode:           mode,
			Allowed:        st.Allowed,
			QuotaWarning:   st.QuotaWarning,
			RemainingRatio: st.RemainingRatio,
			Reason:         st.Reason,
			ResetAt:        cloneTimePtr(st.ResetAt),
		}
	}

	for bucket, bcfg := range g.cfg.Buckets {
		mode := effectiveBucketMode(bcfg)
		if mode == "unlimited" {
			telemetryByBucket[bucket] = BucketTelemetry{
				Bucket:         bucket,
				Mode:           "unlimited",
				Allowed:        true,
				RemainingRatio: 1.0,
				FallbackEngine: bcfg.FallbackEngine,
				FallbackModel:  bcfg.FallbackModel,
				FallbackEffort: bcfg.FallbackEffort,
			}
			continue
		}
		if mode == "command" {
			st, ok := cmdByBucket[bucket]
			if !ok {
				st = Status{
					Allowed:        true,
					Bucket:         bucket,
					RemainingRatio: 1.0,
				}
			}
			if until, cooling := g.activeCooldown(bucket, now); cooling {
				u := until.UTC()
				st.Allowed = false
				st.QuotaWarning = true
				st.ResetAt = &u
				st.Reason = fmt.Sprintf("bucket %s in 429 cooldown until %s", bucket, u.Format(time.RFC3339))
			}
			nowHour := floorHourUnix(now)
			rolling, rerr := g.queryWindow(ctx, bucket, nowHour-23*3600, nowHour+3600)
			if rerr != nil {
				st.Allowed = false
				st.QuotaWarning = true
				st.Reason = rerr.Error()
			}
			telemetryByBucket[bucket] = BucketTelemetry{
				Bucket:             bucket,
				Mode:               "command",
				Allowed:            st.Allowed,
				QuotaWarning:       st.QuotaWarning,
				RemainingRatio:     st.RemainingRatio,
				Reason:             st.Reason,
				ResetAt:            cloneTimePtr(st.ResetAt),
				Rolling24hUsedUSD:  rolling.EstimatedUSD,
				Rolling24hLimitUSD: bcfg.Rolling24hCostUSDLimit,
				CacheHitRatio24h:   cacheHitRatio(rolling),
				FallbackEngine:     bcfg.FallbackEngine,
				FallbackModel:      bcfg.FallbackModel,
				FallbackEffort:     bcfg.FallbackEffort,
			}
			continue
		}

		w, err := g.loadBucketWindows(ctx, bucket, bcfg, now)
		if err != nil {
			telemetryByBucket[bucket] = BucketTelemetry{
				Bucket:             bucket,
				Mode:               mode,
				Allowed:            false,
				QuotaWarning:       true,
				RemainingRatio:     0,
				Reason:             err.Error(),
				DailyLimitUSD:      bcfg.DailyCostUSDLimit,
				SoftDailyLimit:     bcfg.SoftDailyLimit,
				Rolling24hLimitUSD: bcfg.Rolling24hCostUSDLimit,
				MonthlyLimitUSD:    bcfg.MonthlyCostUSDLimit,
				FallbackEngine:     bcfg.FallbackEngine,
				FallbackModel:      bcfg.FallbackModel,
				FallbackEffort:     bcfg.FallbackEffort,
			}
			continue
		}

		st, evalErr := evalBucketLimits(bucket, bcfg, w)
		if evalErr != nil && st.Reason == "" {
			st.Reason = evalErr.Error()
		}
		if until, cooling := g.activeCooldown(bucket, now); cooling {
			u := until.UTC()
			st.Allowed = false
			st.QuotaWarning = true
			st.ResetAt = &u
			st.Reason = fmt.Sprintf("bucket %s in 429 cooldown until %s", bucket, u.Format(time.RFC3339))
		}

		cycleStart := w.cycleStart
		cycleEnd := w.cycleEnd
		telemetryByBucket[bucket] = BucketTelemetry{
			Bucket:             bucket,
			Mode:               mode,
			Allowed:            st.Allowed,
			QuotaWarning:       st.QuotaWarning,
			RemainingRatio:     st.RemainingRatio,
			Reason:             st.Reason,
			ResetAt:            cloneTimePtr(st.ResetAt),
			DailyUsedUSD:       w.daily.EstimatedUSD,
			DailyLimitUSD:      bcfg.DailyCostUSDLimit,
			SoftDailyLimit:     bcfg.SoftDailyLimit,
			Rolling24hUsedUSD:  w.rolling24h.EstimatedUSD,
			Rolling24hLimitUSD: bcfg.Rolling24hCostUSDLimit,
			MonthlyUsedUSD:     w.cycle.EstimatedUSD,
			MonthlyLimitUSD:    bcfg.MonthlyCostUSDLimit,
			BillingCycleStart:  &cycleStart,
			BillingCycleEnd:    &cycleEnd,
			CacheHitRatio24h:   cacheHitRatio(w.rolling24h),
			FallbackEngine:     bcfg.FallbackEngine,
			FallbackModel:      bcfg.FallbackModel,
			FallbackEffort:     bcfg.FallbackEffort,
		}
	}

	if len(telemetryByBucket) == 0 {
		return nil
	}
	out := make([]BucketTelemetry, 0, len(telemetryByBucket))
	for _, t := range telemetryByBucket {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Bucket < out[j].Bucket
	})
	return out
}

// InvalidateCache forwards cache invalidation to defaultGuard and cmdGuard when they
// implement CacheInvalidator.
func (g *CompositeGuard) InvalidateCache() {
	if inv, ok := g.defaultGuard.(CacheInvalidator); ok {
		inv.InvalidateCache()
	}
	if g.cmdGuard != nil && g.cmdGuard != g.defaultGuard {
		if inv, ok := g.cmdGuard.(CacheInvalidator); ok {
			inv.InvalidateCache()
		}
	}
}
