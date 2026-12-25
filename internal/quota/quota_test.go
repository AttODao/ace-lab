package quota

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
)

func isolateEnv(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	runDir := filepath.Join(base, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatalf("mkdir runDir: %v", err)
	}
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "data"))
	t.Setenv("XDG_RUNTIME_DIR", runDir)
	return base
}

func TestQuotaGuardExactBoundariesNestedAgyJSONAndMultiBucketIsolation(t *testing.T) {
	base := isolateEnv(t)
	// 1. ValidateAndNormalizeRatio exact boundary matrix.
	invalidCases := []struct {
		name string
		raw  float64
	}{
		{"NaN", math.NaN()},
		{"+Inf", math.Inf(+1)},
		{"-Inf", math.Inf(-1)},
		{"negative", -0.01},
	}
	for _, tc := range invalidCases {
		if _, err := ValidateAndNormalizeRatio(tc.raw, 0.05); !errors.Is(err, ErrInvalidQuotaRatio) {
			t.Fatalf("%s: err = %v, want ErrInvalidQuotaRatio", tc.name, err)
		}
	}

	exhaustedCases := []float64{0.0, 0.0499, 0.05}
	for _, raw := range exhaustedCases {
		if got, err := ValidateAndNormalizeRatio(raw, 0.05); !errors.Is(err, ErrQuotaExhausted) || got != raw {
			t.Fatalf("raw=%v: got (%v, %v), want (%v, ErrQuotaExhausted)", raw, got, err, raw)
		}
	}

	allowedCases := []struct {
		raw  float64
		want float64
	}{
		{0.0501, 0.0501},
		{0.30, 0.30},
		{1.0, 1.0},
		{1.5, 1.0}, // clamped to exact 1.0
	}
	for _, tc := range allowedCases {
		got, err := ValidateAndNormalizeRatio(tc.raw, 0.05)
		if err != nil {
			t.Fatalf("raw=%v: unexpected err %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("raw=%v: got %v, want %v", tc.raw, got, tc.want)
		}
	}

	// 2. Real nested usage JSON computing min(5h, weekly) per group.
	nestedJSON := []byte(`{
		"command": {
			"data": {
				"groups": [
					{
						"name": "Gemini Models",
						"buckets": [
							{"window": "weekly", "remaining_fraction": 0.68},
							{"window": "5h", "remaining_fraction": 0.05}
						]
					},
					{
						"name": "Claude and GPT models",
						"buckets": [
							{"window": "weekly", "remaining_fraction": 0.42},
							{"window": "5h", "remaining_fraction": 0.80}
						]
					}
				]
			}
		}
	}`)
	groupMap := map[string]string{
		"Gemini Models":         "agy:gemini",
		"Claude and GPT models": "agy:claude",
	}
	parsed, err := ParseQuotaProbeJSON(nestedJSON, groupMap, 0.05)
	if err != nil {
		t.Fatalf("ParseQuotaProbeJSON(nested): %v", err)
	}
	if parsed["agy:gemini"] != 0.05 {
		t.Fatalf("agy:gemini = %v, want 0.05 (min of 0.68 and 0.05)", parsed["agy:gemini"])
	}
	if parsed["agy:claude"] != 0.42 {
		t.Fatalf("agy:claude = %v, want 0.42 (min of 0.42 and 0.80)", parsed["agy:claude"])
	}

	// Pre-normalized flat JSON fallback.
	flatParsed, err := ParseQuotaProbeJSON([]byte(`{"buckets":{"agy:gemini":1.25,"agy:claude":0.30}}`), groupMap, 0.05)
	if err != nil {
		t.Fatalf("ParseQuotaProbeJSON(buckets): %v", err)
	}
	if flatParsed["agy:gemini"] != 1.0 || flatParsed["agy:claude"] != 0.30 {
		t.Fatalf("flatParsed = %v, want {agy:gemini:1.0 agy:claude:0.30}", flatParsed)
	}
	directFlat, err := ParseQuotaProbeJSON([]byte(`{"agy:gemini":0.55,"agy:claude":0.02}`), groupMap, 0.05)
	if err != nil {
		t.Fatalf("ParseQuotaProbeJSON(direct flat): %v", err)
	}
	if directFlat["agy:gemini"] != 0.55 || directFlat["agy:claude"] != 0.02 {
		t.Fatalf("directFlat = %v", directFlat)
	}

	// Missing remaining_fraction and empty buckets must fail closed with ErrInvalidQuotaRatio.
	if _, err := ParseQuotaProbeJSON([]byte(`{"command":{"data":{"groups":[{"name":"G","buckets":[]}]}}}`), nil, 0.05); !errors.Is(err, ErrInvalidQuotaRatio) {
		t.Fatalf("empty buckets err = %v, want ErrInvalidQuotaRatio", err)
	}
	if _, err := ParseQuotaProbeJSON([]byte(`{"command":{"data":{"groups":[{"name":"G","buckets":[{"window":"5h"}]}]}}}`), nil, 0.05); !errors.Is(err, ErrInvalidQuotaRatio) {
		t.Fatalf("missing remaining_fraction err = %v, want ErrInvalidQuotaRatio", err)
	}
	// Empty/whitespace keys in Schema 2 and Schema 3 must fail closed with ErrInvalidQuotaRatio.
	if _, err := ParseQuotaProbeJSON([]byte(`{"buckets":{"   ":0.5}}`), nil, 0.05); !errors.Is(err, ErrInvalidQuotaRatio) {
		t.Fatalf("schema 2 whitespace key err = %v, want ErrInvalidQuotaRatio", err)
	}
	if _, err := ParseQuotaProbeJSON([]byte(`{"":0.5}`), nil, 0.05); !errors.Is(err, ErrInvalidQuotaRatio) {
		t.Fatalf("schema 3 empty key err = %v, want ErrInvalidQuotaRatio", err)
	}
	if _, err := ParseQuotaProbeJSON([]byte(`{"\t ":0.5}`), nil, 0.05); !errors.Is(err, ErrInvalidQuotaRatio) {
		t.Fatalf("schema 3 whitespace key err = %v, want ErrInvalidQuotaRatio", err)
	}

	// 3. CommandQuotaGuard multi-bucket isolation & warning flag (<= 0.30).
	engines := config.EnginesConfig{
		Engines: map[string]config.EngineSpec{
			"primary": {Command: "fake-cli", QuotaBucket: "agy:gemini"},
			"local":   {Command: "fake-local", UnlimitedQuota: true},
		},
	}
	qcfg := config.QuotaConfig{
		Mode:               "command",
		MinRemainingRatio:  0.05,
		WarnRemainingRatio: 0.30,
		CircuitBreaker429S: 120,
		ProbeCommand:       []string{"usage-cli", "--json"},
		ProbeTimeoutS:      5,
		ProbeCacheTTLS:     30,
		GroupMap:           groupMap,
		BucketModelGlobs: map[string][]string{
			"agy:gemini": {"*gemini*"},
			"agy:claude": {"*claude*", "*gpt*"},
		},
	}
	fc := config.NewFakeClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
	var probeCalls atomic.Int32
	currentJSON := nestedJSON

	cg := NewCommandQuotaGuard(qcfg, engines, WithCommandClock(fc), WithProbeRunner(func(_ context.Context, _ []string) ([]byte, error) {
		probeCalls.Add(1)
		return currentJSON, nil
	}))
	ctx := context.Background()

	// Gemini is 0.05 <= minRatio -> ErrQuotaExhausted; Claude is 0.42 -> Allowed.
	stGem, err := cg.CheckBeforeTurn(ctx, "primary", "model-gemini-pro")
	if !errors.Is(err, ErrQuotaExhausted) || stGem.Allowed || !stGem.QuotaWarning || stGem.Bucket != "agy:gemini" {
		t.Fatalf("gemini check = (%+v, %v), want exhausted on agy:gemini", stGem, err)
	}
	stCla, err := cg.CheckBeforeTurn(ctx, "primary", "model-claude-sonnet")
	if err != nil || !stCla.Allowed || stCla.QuotaWarning || stCla.Bucket != "agy:claude" || stCla.RemainingRatio != 0.42 {
		t.Fatalf("claude check = (%+v, %v), want allowed 0.42 on agy:claude", stCla, err)
	}
	if probeCalls.Load() != 1 {
		t.Fatalf("expected cache reuse (1 probe call), got %d", probeCalls.Load())
	}

	// Advance past cache TTL: flip to Claude exhausted (0.02), Gemini healthy (0.30 -> warning true).
	fc.Advance(31 * time.Second)
	currentJSON = []byte(`{"agy:gemini":0.30,"agy:claude":0.02}`)
	stCla, err = cg.CheckBeforeTurn(ctx, "primary", "model-claude-sonnet")
	if !errors.Is(err, ErrQuotaExhausted) || stCla.Allowed {
		t.Fatalf("claude exhausted check = (%+v, %v), want ErrQuotaExhausted (zero silent downgrade)", stCla, err)
	}
	stGem, err = cg.CheckBeforeTurn(ctx, "primary", "model-gemini-pro")
	if err != nil || !stGem.Allowed || !stGem.QuotaWarning || stGem.RemainingRatio != 0.30 {
		t.Fatalf("gemini warn check = (%+v, %v), want allowed with QuotaWarning=true at 0.30", stGem, err)
	}

	// Local unlimited engine bypasses probe entirely and returns Bucket="unlimited".
	beforeUnlimited := probeCalls.Load()
	stLocal, err := cg.CheckBeforeTurn(ctx, "local", "local-small")
	if err != nil || !stLocal.Allowed || stLocal.Bucket != "unlimited" || probeCalls.Load() != beforeUnlimited {
		t.Fatalf("local unlimited check = (%+v, %v, probes=%d), want allowed unlimited with 0 extra probes", stLocal, err, probeCalls.Load()-beforeUnlimited)
	}

	// Unknown engine must fail closed.
	stUnk, unkErr := cg.CheckBeforeTurn(ctx, "nonexistent-engine", "model-gemini-pro")
	if !errors.Is(unkErr, ErrQuotaProbeFailed) || stUnk.Allowed {
		t.Fatalf("unknown engine check = (%+v, %v), want Allowed=false & ErrQuotaProbeFailed", stUnk, unkErr)
	}

	// Record429 on unlimited bucket/engine is a no-op; on real bucket sets QuotaWarning=true.
	cg.Record429("unlimited")
	cg.Record429("local")
	cg.Record429("agy:gemini")
	st429, err429 := cg.CheckBeforeTurn(ctx, "primary", "model-gemini-pro")
	if !errors.Is(err429, ErrQuotaExhausted) || !errors.Is(err429, ErrRateLimitCooldown) || st429.Allowed || !st429.QuotaWarning {
		t.Fatalf("429 cooldown check = (%+v, %v), want Allowed=false QuotaWarning=true cooldown", st429, err429)
	}

	// 4. Fail-closed on probe exit error, timeout, or invalid JSON.
	failCases := []struct {
		name string
		fn   ProbeRunner
		want error
	}{
		{"exit_error", func(_ context.Context, _ []string) ([]byte, error) { return nil, errors.New("exit status 1") }, ErrQuotaProbeFailed},
		{"timeout", func(_ context.Context, _ []string) ([]byte, error) { return nil, context.DeadlineExceeded }, ErrQuotaProbeFailed},
		{"bad_json", func(_ context.Context, _ []string) ([]byte, error) { return []byte("{bad"), nil }, ErrQuotaProbeFailed},
		{"negative_ratio", func(_ context.Context, _ []string) ([]byte, error) { return []byte(`{"agy:gemini":-0.2}`), nil }, ErrInvalidQuotaRatio},
	}
	for _, tc := range failCases {
		fg := NewCommandQuotaGuard(qcfg, engines, WithCommandClock(fc), WithProbeRunner(tc.fn))
		st, ferr := fg.CheckBeforeTurn(ctx, "primary", "model-gemini-pro")
		if !errors.Is(ferr, tc.want) || st.Allowed {
			t.Fatalf("fail-closed %s = (%+v, %v), want Allowed=false & %v", tc.name, st, ferr, tc.want)
		}
	}

	// 5. Exercise real defaultRunProbe subprocess execution (valid JSON + non-zero exit).
	okProbe := filepath.Join(base, "probe-ok.sh")
	if err := os.WriteFile(okProbe, []byte("#!/bin/sh\nprintf '{\"agy:gemini\":0.75}\\n'\n"), 0o700); err != nil {
		t.Fatalf("write okProbe: %v", err)
	}
	realCfg := qcfg
	realCfg.ProbeCommand = []string{okProbe}
	realCG := NewCommandQuotaGuard(realCfg, engines, WithCommandClock(fc))
	stReal, err := realCG.CheckBeforeTurn(ctx, "primary", "model-gemini-pro")
	if err != nil || !stReal.Allowed || stReal.RemainingRatio != 0.75 || stReal.Bucket != "agy:gemini" {
		t.Fatalf("defaultRunProbe valid = (%+v, %v), want allowed 0.75", stReal, err)
	}

	badProbe := filepath.Join(base, "probe-fail.sh")
	if err := os.WriteFile(badProbe, []byte("#!/bin/sh\necho probe-boom >&2\nexit 2\n"), 0o700); err != nil {
		t.Fatalf("write badProbe: %v", err)
	}
	badCfg := qcfg
	badCfg.ProbeCommand = []string{badProbe}
	badCG := NewCommandQuotaGuard(badCfg, engines, WithCommandClock(fc))
	stBad, berr := badCG.CheckBeforeTurn(ctx, "primary", "model-gemini-pro")
	if !errors.Is(berr, ErrQuotaProbeFailed) || stBad.Allowed || !strings.Contains(berr.Error(), "probe-boom") {
		t.Fatalf("defaultRunProbe non-zero = (%+v, %v), want ErrQuotaProbeFailed containing probe-boom", stBad, berr)
	}
}

func TestBudgetRateGuardDailyMonthlyAnd429CircuitBreaker(t *testing.T) {
	isolateEnv(t)
	start := time.Date(2026, 12, 25, 23, 0, 0, 0, time.UTC)
	fc := config.NewFakeClock(start)
	engines := config.EnginesConfig{
		Engines: map[string]config.EngineSpec{
			"cloud": {Command: "cloud-cli", QuotaBucket: "cloud:a"},
			"local": {Command: "local-cli", UnlimitedQuota: true},
		},
	}
	cfg := config.QuotaConfig{
		Mode:                "budget_rate",
		MinRemainingRatio:   0.05,
		WarnRemainingRatio:  0.30,
		DailyTokenLimit:     1000,
		MonthlyTokenLimit:   2500,
		DailyCostUSDLimit:   1.00,
		MonthlyCostUSDLimit: 2.00,
		CircuitBreaker429S:  120,
		BucketModelGlobs: map[string][]string{
			"cloud:a": {"*alpha*"},
			"cloud:b": {"*beta*"},
		},
	}
	bg := NewBudgetRateGuard(cfg, engines, fc)
	ctx := context.Background()

	// Unknown engine must fail closed.
	if stUnk, uerr := bg.CheckBeforeTurn(ctx, "unknown-engine", "model-alpha"); !errors.Is(uerr, ErrQuotaProbeFailed) || stUnk.Allowed {
		t.Fatalf("BudgetRateGuard unknown engine = (%+v, %v), want Allowed=false ErrQuotaProbeFailed", stUnk, uerr)
	}

	// Usage and 429 on "unlimited" and unlimited engine "local" must leave "cloud" budget intact.
	bg.RecordUsage("unlimited", 100000, 0)
	bg.RecordUsage("local", 100000, 0)
	bg.Record429("unlimited")
	bg.Record429("local")
	if stCloud, cerr := bg.CheckBeforeTurn(ctx, "cloud", "model-alpha"); cerr != nil || !stCloud.Allowed || stCloud.RemainingRatio != 1.0 || stCloud.QuotaWarning {
		t.Fatalf("unlimited usage leaked into cloud budget: (%+v, %v)", stCloud, cerr)
	}

	// Mode == "unlimited" Snapshot returns unlimited immediately.
	unlimCfg := cfg
	unlimCfg.Mode = "unlimited"
	unlimBG := NewBudgetRateGuard(unlimCfg, engines, fc)
	unlimBG.RecordUsage("cloud:a", 999999, 999.0)
	unlimBG.Record429("cloud:a")
	snap := unlimBG.Snapshot()
	if len(snap) != 1 || !snap[0].Allowed || snap[0].Bucket != "unlimited" || snap[0].RemainingRatio != 1.0 || snap[0].QuotaWarning {
		t.Fatalf("unlimited Snapshot = %+v, want single allowed unlimited entry", snap)
	}

	// Record valid usage below warning (800/1000 tokens -> 0.20 remaining <= 0.30 warn).
	bg.RecordUsage("cloud:a", 800, 0.20)
	// Invalid telemetry (NaN, negative) must be ignored cleanly.
	bg.RecordUsage("cloud:a", -500, math.NaN())
	bg.RecordUsage("cloud:a", 0, math.Inf(+1))

	st, err := bg.CheckBeforeTurn(ctx, "cloud", "model-alpha")
	if err != nil || !st.Allowed || !st.QuotaWarning {
		t.Fatalf("warn state = (%+v, %v), want allowed with warning", st, err)
	}

	// Hit daily token limit.
	bg.RecordUsage("cloud:a", 200, 0.10)
	st, err = bg.CheckBeforeTurn(ctx, "cloud", "model-alpha")
	if !errors.Is(err, ErrQuotaExhausted) || st.Allowed {
		t.Fatalf("daily token exhaustion = (%+v, %v), want ErrQuotaExhausted", st, err)
	}

	// Unlimited local engine must NEVER block.
	if stLocal, lerr := bg.CheckBeforeTurn(ctx, "local", "local-small"); lerr != nil || !stLocal.Allowed {
		t.Fatalf("local engine blocked: (%+v, %v)", stLocal, lerr)
	}

	// Advance to next UTC day: daily counter resets, monthly stays at 1000/2500.
	fc.Advance(2 * time.Hour)
	st, err = bg.CheckBeforeTurn(ctx, "cloud", "model-alpha")
	if err != nil || !st.Allowed {
		t.Fatalf("next day check = (%+v, %v), want allowed", st, err)
	}

	// Hit daily cost limit ($1.00).
	bg.RecordUsage("cloud:a", 10, 1.00)
	if _, err := bg.CheckBeforeTurn(ctx, "cloud", "model-alpha"); !errors.Is(err, ErrQuotaExhausted) {
		t.Fatalf("daily cost limit err = %v, want ErrQuotaExhausted", err)
	}

	// Next day: test monthly token limit (2500) and monthly cost limit ($2.00).
	fc.Advance(24 * time.Hour)
	bg.RecordUsage("cloud:a", 500, 0.80) // month tokens=1510, month cost=2.10 >= 2.00
	if _, err := bg.CheckBeforeTurn(ctx, "cloud", "model-alpha"); !errors.Is(err, ErrQuotaExhausted) {
		t.Fatalf("monthly cost limit err = %v, want ErrQuotaExhausted", err)
	}

	// Advance to next UTC month: both daily and monthly reset.
	// Stay below daily token limit (1000) each day while crossing monthly token limit (2500).
	fc.Advance(10 * 24 * time.Hour)
	bg.RecordUsage("cloud:a", 900, 0.05) // day1: 900/1000, month: 900/2500
	fc.Advance(24 * time.Hour)
	bg.RecordUsage("cloud:a", 900, 0.05) // day2: 900/1000, month: 1800/2500
	fc.Advance(24 * time.Hour)
	bg.RecordUsage("cloud:a", 700, 0.05) // day3: 700/1000 (< daily), month: 2500/2500 (== monthly)
	if _, err := bg.CheckBeforeTurn(ctx, "cloud", "model-alpha"); !errors.Is(err, ErrQuotaExhausted) {
		t.Fatalf("monthly token limit err = %v, want ErrQuotaExhausted", err)
	}

	// Clean month to verify HTTP 429 per-bucket cooldown isolation.
	fc.Advance(35 * 24 * time.Hour)
	bg.Record429("cloud:a")
	stA, errA := bg.CheckBeforeTurn(ctx, "cloud", "model-alpha")
	if !errors.Is(errA, ErrQuotaExhausted) || !errors.Is(errA, ErrRateLimitCooldown) || stA.Allowed {
		t.Fatalf("cloud:a during 429 = (%+v, %v), want ErrQuotaExhausted+ErrRateLimitCooldown", stA, errA)
	}
	// Sibling bucket cloud:b must remain unaffected.
	if stB, errB := bg.CheckBeforeTurn(ctx, "cloud", "model-beta"); errB != nil || !stB.Allowed {
		t.Fatalf("cloud:b during cloud:a 429 = (%+v, %v), want allowed", stB, errB)
	}
	// At +119s still cooling; at +120s recovered.
	fc.Advance(119 * time.Second)
	if _, errA := bg.CheckBeforeTurn(ctx, "cloud", "model-alpha"); !errors.Is(errA, ErrRateLimitCooldown) {
		t.Fatalf("cloud:a at +119s err = %v, want ErrRateLimitCooldown", errA)
	}
	fc.Advance(1 * time.Second)
	if stA, errA := bg.CheckBeforeTurn(ctx, "cloud", "model-alpha"); errA != nil || !stA.Allowed {
		t.Fatalf("cloud:a at +120s = (%+v, %v), want allowed", stA, errA)
	}
}
