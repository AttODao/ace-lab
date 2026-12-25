package quota_test

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/quota"
)

type funcProbeAdapter func(ctx context.Context) (map[string]float64, error)

func (f funcProbeAdapter) FetchBuckets(ctx context.Context) (map[string]float64, error) {
	return f(ctx)
}

func TestWithProbeAdapterValidationAndErrorWrapping(t *testing.T) {
	ctx := context.Background()
	qCfg := config.QuotaConfig{
		Mode:               "command",
		MinRemainingRatio:  0.05,
		WarnRemainingRatio: 0.30,
		ProbeCacheTTLS:     30,
		CircuitBreaker429S: 10,
	}
	engs := config.EnginesConfig{
		Engines: map[string]config.EngineSpec{
			"eng": {Command: "fake", QuotaBucket: "b1"},
		},
	}

	// Empty map rejected with ErrInvalidQuotaRatio.
	gEmpty := quota.NewCommandQuotaGuard(qCfg, engs, quota.WithProbeAdapter(funcProbeAdapter(func(context.Context) (map[string]float64, error) {
		return map[string]float64{}, nil
	})))
	if _, err := gEmpty.CheckBeforeTurn(ctx, "eng", "m1"); !errors.Is(err, quota.ErrInvalidQuotaRatio) {
		t.Fatalf("empty adapter map err = %v, want ErrInvalidQuotaRatio", err)
	}

	// NaN ratio rejected with ErrInvalidQuotaRatio and NOT cached.
	calls := 0
	gNaN := quota.NewCommandQuotaGuard(qCfg, engs, quota.WithProbeAdapter(funcProbeAdapter(func(context.Context) (map[string]float64, error) {
		calls++
		return map[string]float64{"b1": math.NaN()}, nil
	})))
	if _, err := gNaN.CheckBeforeTurn(ctx, "eng", "m1"); !errors.Is(err, quota.ErrInvalidQuotaRatio) {
		t.Fatalf("NaN adapter map err = %v, want ErrInvalidQuotaRatio", err)
	}
	if snap := gNaN.Snapshot(); len(snap) != 0 {
		t.Fatalf("invalid adapter output must not be cached, got snapshot %+v", snap)
	}

	// Non-sentinel adapter error wrapped with ErrQuotaProbeFailed.
	customErr := errors.New("upstream transport down")
	gErr := quota.NewCommandQuotaGuard(qCfg, engs, quota.WithProbeAdapter(funcProbeAdapter(func(context.Context) (map[string]float64, error) {
		return nil, customErr
	})))
	if _, err := gErr.CheckBeforeTurn(ctx, "eng", "m1"); !errors.Is(err, quota.ErrQuotaProbeFailed) || !errors.Is(err, customErr) {
		t.Fatalf("non-sentinel adapter err = %v, want wrapped ErrQuotaProbeFailed", err)
	}

	// Clamping > 1.0 to 1.0 and 429 cooldown expiry cleanup.
	clk := config.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	gOK := quota.NewCommandQuotaGuard(qCfg, engs, quota.WithCommandClock(clk), quota.WithProbeAdapter(funcProbeAdapter(func(context.Context) (map[string]float64, error) {
		return map[string]float64{"b1": 1.5}, nil
	})))
	st, err := gOK.CheckBeforeTurn(ctx, "eng", "m1")
	if err != nil || !st.Allowed || st.RemainingRatio != 1.0 {
		t.Fatalf("expected clamped 1.0 allowed, got st=%+v err=%v", st, err)
	}
	gOK.Record429("b1")
	if _, err := gOK.CheckBeforeTurn(ctx, "eng", "m1"); !errors.Is(err, quota.ErrRateLimitCooldown) {
		t.Fatalf("expected ErrRateLimitCooldown, got %v", err)
	}
	clk.Advance(15 * time.Second)
	st2, err := gOK.CheckBeforeTurn(ctx, "eng", "m1")
	if err != nil || !st2.Allowed {
		t.Fatalf("expected allowed after cooldown expiry, got st=%+v err=%v", st2, err)
	}
}
