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

func TestMinRemainingRatioZeroFloor(t *testing.T) {
	isolateEnv(t)

	// Direct ratio validation with min_remaining_ratio = 0.0.
	for _, raw := range []float64{0.0001, 0.0454} {
		got, err := ValidateAndNormalizeRatio(raw, 0.0)
		if err != nil {
			t.Fatalf("ValidateAndNormalizeRatio(%v, 0.0): unexpected err %v", raw, err)
		}
		if got != raw {
			t.Fatalf("ValidateAndNormalizeRatio(%v, 0.0) = %v, want %v", raw, got, raw)
		}
	}
	if got, err := ValidateAndNormalizeRatio(0.0, 0.0); !errors.Is(err, ErrQuotaExhausted) || got != 0.0 {
		t.Fatalf("ValidateAndNormalizeRatio(0.0, 0.0) = (%v, %v), want (0.0, ErrQuotaExhausted)", got, err)
	}

	// End-to-end CommandQuotaGuard with MinRemainingRatio = 0.0.
	engines := config.EnginesConfig{
		Engines: map[string]config.EngineSpec{
			"primary": {Command: "fake-cli", QuotaBucket: "agy:gemini"},
		},
	}
	qcfg := config.QuotaConfig{
		Mode:               "command",
		MinRemainingRatio:  0.0,
		WarnRemainingRatio: 0.30,
		ProbeCommand:       []string{"usage-cli", "--json"},
		ProbeCacheTTLS:     0,
	}
	fc := config.NewFakeClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
	var payload []byte
	cg := NewCommandQuotaGuard(qcfg, engines, WithCommandClock(fc), WithProbeRunner(func(_ context.Context, _ []string) ([]byte, error) {
		return payload, nil
	}))
	ctx := context.Background()

	payload = []byte(`{"agy:gemini":0.0001}`)
	st, err := cg.CheckBeforeTurn(ctx, "primary", "gemini-pro")
	if err != nil || !st.Allowed || !st.QuotaWarning || st.RemainingRatio != 0.0001 {
		t.Fatalf("0.0001 with min=0.0: got (%+v, %v), want Allowed=true QuotaWarning=true RemainingRatio=0.0001", st, err)
	}

	payload = []byte(`{"agy:gemini":0.0454}`)
	st, err = cg.CheckBeforeTurn(ctx, "primary", "gemini-pro")
	if err != nil || !st.Allowed || !st.QuotaWarning || st.RemainingRatio != 0.0454 {
		t.Fatalf("0.0454 with min=0.0: got (%+v, %v), want Allowed=true QuotaWarning=true RemainingRatio=0.0454", st, err)
	}

	payload = []byte(`{"agy:gemini":0.0}`)
	st, err = cg.CheckBeforeTurn(ctx, "primary", "gemini-pro")
	if !errors.Is(err, ErrQuotaExhausted) || st.Allowed || !st.QuotaWarning || st.RemainingRatio != 0.0 {
		t.Fatalf("0.0 with min=0.0: got (%+v, %v), want Allowed=false ErrQuotaExhausted", st, err)
	}
}

func TestParseQuotaProbeDetailsResetTimeRules(t *testing.T) {
	isolateEnv(t)

	groupMap := map[string]string{
		"Gemini Models": "agy:gemini",
	}
	t2h := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	t5d := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	// 1. Both 5h and weekly exhausted -> pick the LATEST exhausted reset_time (5d), regardless of order.
	bothExhaustedA := []byte(`{
		"command": {"data": {"groups": [{
			"name": "Gemini Models",
			"buckets": [
				{"window": "5h", "remaining_fraction": 0.0, "reset_time": "2026-12-25T12:00:00Z"},
				{"window": "weekly", "remaining_fraction": 0.0, "reset_time": "2026-12-30T10:00:00Z"}
			]
		}]}}
	}`)
	bothExhaustedB := []byte(`{
		"command": {"data": {"groups": [{
			"name": "Gemini Models",
			"buckets": [
				{"window": "weekly", "remaining_fraction": 0.0, "reset_time": "2026-12-30T10:00:00Z"},
				{"window": "5h", "remaining_fraction": 0.0, "reset_time": "2026-12-25T12:00:00Z"}
			]
		}]}}
	}`)
	for name, raw := range map[string][]byte{"5h_then_weekly": bothExhaustedA, "weekly_then_5h": bothExhaustedB} {
		details, err := ParseQuotaProbeDetails(raw, groupMap, 0.0)
		if err != nil {
			t.Fatalf("%s: ParseQuotaProbeDetails: %v", name, err)
		}
		snap := details["agy:gemini"]
		if snap.RemainingRatio != 0.0 || snap.ResetAt == nil || !snap.ResetAt.Equal(t5d) {
			t.Fatalf("%s: got (%v, %v), want (0.0, %v)", name, snap.RemainingRatio, snap.ResetAt, t5d)
		}
	}

	// 2. Only 5h exhausted -> pick 5h reset_time even though weekly resets later.
	only5hA := []byte(`{
		"command": {"data": {"groups": [{
			"name": "Gemini Models",
			"buckets": [
				{"window": "5h", "remaining_fraction": 0.0, "reset_time": "2026-12-25T12:00:00Z"},
				{"window": "weekly", "remaining_fraction": 0.65, "reset_time": "2026-12-30T10:00:00Z"}
			]
		}]}}
	}`)
	only5hB := []byte(`{
		"command": {"data": {"groups": [{
			"name": "Gemini Models",
			"buckets": [
				{"window": "weekly", "remaining_fraction": 0.65, "reset_time": "2026-12-30T10:00:00Z"},
				{"window": "5h", "remaining_fraction": 0.0, "reset_time": "2026-12-25T12:00:00Z"}
			]
		}]}}
	}`)
	for name, raw := range map[string][]byte{"only5h_first": only5hA, "only5h_second": only5hB} {
		details, err := ParseQuotaProbeDetails(raw, groupMap, 0.0)
		if err != nil {
			t.Fatalf("%s: ParseQuotaProbeDetails: %v", name, err)
		}
		snap := details["agy:gemini"]
		if snap.RemainingRatio != 0.0 || snap.ResetAt == nil || !snap.ResetAt.Equal(t2h) {
			t.Fatalf("%s: got (%v, %v), want (0.0, %v)", name, snap.RemainingRatio, snap.ResetAt, t2h)
		}
	}

	// 3. Non-exhausted multi-window -> pick min-ratio window's reset_time.
	nonExhausted5hMin := []byte(`{
		"command": {"data": {"groups": [{
			"name": "Gemini Models",
			"buckets": [
				{"window": "weekly", "remaining_fraction": 0.70, "reset_time": "2026-12-30T10:00:00Z"},
				{"window": "5h", "remaining_fraction": 0.25, "reset_time": "2026-12-25T12:00:00Z"}
			]
		}]}}
	}`)
	details, err := ParseQuotaProbeDetails(nonExhausted5hMin, groupMap, 0.0)
	if err != nil {
		t.Fatalf("nonExhausted5hMin: %v", err)
	}
	if snap := details["agy:gemini"]; snap.RemainingRatio != 0.25 || snap.ResetAt == nil || !snap.ResetAt.Equal(t2h) {
		t.Fatalf("nonExhausted5hMin: got (%v, %v), want (0.25, %v)", snap.RemainingRatio, snap.ResetAt, t2h)
	}

	nonExhaustedWeeklyMin := []byte(`{
		"command": {"data": {"groups": [{
			"name": "Gemini Models",
			"buckets": [
				{"window": "5h", "remaining_fraction": 0.80, "reset_time": "2026-12-25T12:00:00Z"},
				{"window": "weekly", "remaining_fraction": 0.15, "reset_time": "2026-12-30T10:00:00Z"}
			]
		}]}}
	}`)
	details, err = ParseQuotaProbeDetails(nonExhaustedWeeklyMin, groupMap, 0.0)
	if err != nil {
		t.Fatalf("nonExhaustedWeeklyMin: %v", err)
	}
	if snap := details["agy:gemini"]; snap.RemainingRatio != 0.15 || snap.ResetAt == nil || !snap.ResetAt.Equal(t5d) {
		t.Fatalf("nonExhaustedWeeklyMin: got (%v, %v), want (0.15, %v)", snap.RemainingRatio, snap.ResetAt, t5d)
	}

	// 4. Schema 2 reset_times (including timezone normalization to UTC and malformed reset_time ignored safely).
	schema2 := []byte(`{
		"buckets": {"agy:gemini": 0.0, "agy:claude": 0.40, "agy:badts": 0.50},
		"reset_times": {
			"agy:gemini": "2026-12-25T21:00:00+09:00",
			"agy:claude": "2026-12-30T10:00:00.5Z",
			"agy:badts": "not-a-timestamp"
		}
	}`)
	details, err = ParseQuotaProbeDetails(schema2, groupMap, 0.0)
	if err != nil {
		t.Fatalf("schema2: %v", err)
	}
	if snap := details["agy:gemini"]; snap.RemainingRatio != 0.0 || snap.ResetAt == nil || !snap.ResetAt.Equal(t2h) || snap.ResetAt.Location() != time.UTC {
		t.Fatalf("schema2 gemini: got (%v, %v), want (0.0, %v UTC)", snap.RemainingRatio, snap.ResetAt, t2h)
	}
	wantNano := time.Date(2026, 12, 30, 10, 0, 0, 500_000_000, time.UTC)
	if snap := details["agy:claude"]; snap.RemainingRatio != 0.40 || snap.ResetAt == nil || !snap.ResetAt.Equal(wantNano) {
		t.Fatalf("schema2 claude: got (%v, %v), want (0.40, %v)", snap.RemainingRatio, snap.ResetAt, wantNano)
	}
	if snap := details["agy:badts"]; snap.RemainingRatio != 0.50 || snap.ResetAt != nil {
		t.Fatalf("schema2 badts: got (%v, %v), want (0.50, nil)", snap.RemainingRatio, snap.ResetAt)
	}

	// 5. Malformed reset_time in Schema 1 is ignored safely without failing ratio parsing.
	malformedNested := []byte(`{
		"command": {"data": {"groups": [{
			"name": "Gemini Models",
			"buckets": [
				{"window": "5h", "remaining_fraction": 0.0, "reset_time": "garbage-time"}
			]
		}]}}
	}`)
	details, err = ParseQuotaProbeDetails(malformedNested, groupMap, 0.0)
	if err != nil {
		t.Fatalf("malformedNested: unexpected err %v", err)
	}
	if snap := details["agy:gemini"]; snap.RemainingRatio != 0.0 || snap.ResetAt != nil {
		t.Fatalf("malformedNested: got (%v, %v), want (0.0, nil)", snap.RemainingRatio, snap.ResetAt)
	}
}

func TestGuardsResetAtAndInvalidateCache(t *testing.T) {
	isolateEnv(t)
	ctx := context.Background()

	// 1. CommandQuotaGuard: ResetAt on exhausted, 429 cooldown, Snapshot, and InvalidateCache forcing fresh probe.
	start := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	fc := config.NewFakeClock(start)
	engines := config.EnginesConfig{
		Engines: map[string]config.EngineSpec{
			"primary": {Command: "fake-cli", QuotaBucket: "agy:gemini"},
		},
	}
	qcfg := config.QuotaConfig{
		Mode:               "command",
		MinRemainingRatio:  0.0,
		WarnRemainingRatio: 0.30,
		CircuitBreaker429S: 120,
		ProbeCommand:       []string{"usage-cli", "--json"},
		ProbeCacheTTLS:     300,
		GroupMap:           map[string]string{"Gemini Models": "agy:gemini"},
	}

	resetT1 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	resetT2 := time.Date(2026, 12, 25, 15, 0, 0, 0, time.UTC)
	var probeCalls atomic.Int32
	currentPayload := []byte(`{
		"command": {"data": {"groups": [{
			"name": "Gemini Models",
			"buckets": [{"window": "5h", "remaining_fraction": 0.0, "reset_time": "2026-12-25T12:00:00Z"}]
		}]}}
	}`)
	cg := NewCommandQuotaGuard(qcfg, engines, WithCommandClock(fc), WithProbeRunner(func(_ context.Context, _ []string) ([]byte, error) {
		probeCalls.Add(1)
		return currentPayload, nil
	}))

	st, err := cg.CheckBeforeTurn(ctx, "primary", "gemini-pro")
	if !errors.Is(err, ErrQuotaExhausted) || st.Allowed || st.ResetAt == nil || !st.ResetAt.Equal(resetT1) {
		t.Fatalf("exhausted CheckBeforeTurn = (%+v, %v), want ErrQuotaExhausted with ResetAt=%v", st, err, resetT1)
	}
	if probeCalls.Load() != 1 {
		t.Fatalf("probeCalls = %d, want 1", probeCalls.Load())
	}

	// Still within 300s TTL -> cached result reused even after payload changes.
	currentPayload = []byte(`{
		"command": {"data": {"groups": [{
			"name": "Gemini Models",
			"buckets": [{"window": "5h", "remaining_fraction": 0.85, "reset_time": "2026-12-25T15:00:00Z"}]
		}]}}
	}`)
	stCached, errCached := cg.CheckBeforeTurn(ctx, "primary", "gemini-pro")
	if !errors.Is(errCached, ErrQuotaExhausted) || stCached.Allowed || probeCalls.Load() != 1 {
		t.Fatalf("expected cached exhaustion (probeCalls=1), got (%+v, %v, calls=%d)", stCached, errCached, probeCalls.Load())
	}

	// InvalidateCache forces immediate re-probe within TTL.
	cg.InvalidateCache()
	stFresh, errFresh := cg.CheckBeforeTurn(ctx, "primary", "gemini-pro")
	if errFresh != nil || !stFresh.Allowed || stFresh.RemainingRatio != 0.85 || stFresh.ResetAt == nil || !stFresh.ResetAt.Equal(resetT2) {
		t.Fatalf("after InvalidateCache = (%+v, %v), want Allowed=true 0.85 ResetAt=%v", stFresh, errFresh, resetT2)
	}
	if probeCalls.Load() != 2 {
		t.Fatalf("probeCalls after InvalidateCache = %d, want 2", probeCalls.Load())
	}

	// 429 cooldown populates ResetAt = now + 120s.
	cg.Record429("agy:gemini")
	want429Reset := start.Add(120 * time.Second)
	st429, err429 := cg.CheckBeforeTurn(ctx, "primary", "gemini-pro")
	if !errors.Is(err429, ErrRateLimitCooldown) || !errors.Is(err429, ErrQuotaExhausted) || st429.ResetAt == nil || !st429.ResetAt.Equal(want429Reset) {
		t.Fatalf("CommandQuotaGuard 429 = (%+v, %v), want ResetAt=%v", st429, err429, want429Reset)
	}
	snap := cg.Snapshot()
	if len(snap) != 1 || snap[0].ResetAt == nil || !snap[0].ResetAt.Equal(want429Reset) {
		t.Fatalf("CommandQuotaGuard Snapshot during 429 = %+v, want ResetAt=%v", snap, want429Reset)
	}

	// 2. BudgetRateGuard: ResetAt on daily token, daily cost, monthly cost, monthly token, and 429 cooldown.
	bgStart := time.Date(2026, 12, 25, 15, 30, 0, 0, time.UTC)
	bgClock := config.NewFakeClock(bgStart)
	bgEngines := config.EnginesConfig{
		Engines: map[string]config.EngineSpec{
			"cloud": {Command: "cloud-cli", QuotaBucket: "cloud:a"},
		},
	}
	bgCfg := config.QuotaConfig{
		Mode:                "budget_rate",
		WarnRemainingRatio:  0.30,
		DailyTokenLimit:     1000,
		MonthlyTokenLimit:   2500,
		DailyCostUSDLimit:   1.00,
		MonthlyCostUSDLimit: 2.00,
		CircuitBreaker429S:  90,
	}
	bg := NewBudgetRateGuard(bgCfg, bgEngines, bgClock)

	// Daily token limit -> next UTC midnight (2026-12-26T00:00:00Z).
	bg.RecordUsage("cloud:a", 1000, 0.10)
	wantNextDay := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	stDT, errDT := bg.CheckBeforeTurn(ctx, "cloud", "m1")
	if !errors.Is(errDT, ErrQuotaExhausted) || stDT.ResetAt == nil || !stDT.ResetAt.Equal(wantNextDay) {
		t.Fatalf("daily token limit = (%+v, %v), want ResetAt=%v", stDT, errDT, wantNextDay)
	}

	// Advance to 2026-12-26T12:00:00Z and hit daily cost limit -> 2026-12-27T00:00:00Z.
	bgClock.Advance(20*time.Hour + 30*time.Minute)
	bg.RecordUsage("cloud:a", 100, 1.00)
	wantDay27 := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	stDC, errDC := bg.CheckBeforeTurn(ctx, "cloud", "m1")
	if !errors.Is(errDC, ErrQuotaExhausted) || stDC.ResetAt == nil || !stDC.ResetAt.Equal(wantDay27) {
		t.Fatalf("daily cost limit = (%+v, %v), want ResetAt=%v", stDC, errDC, wantDay27)
	}

	// Advance to 2026-12-27T12:00:00Z and hit monthly cost limit ($2.00) -> 2027-01-01T00:00:00Z.
	bgClock.Advance(24 * time.Hour)
	bg.RecordUsage("cloud:a", 100, 0.95) // daily cost=0.95 (<1.00), month cost=2.05 (>=2.00)
	wantNextMonth := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	stMC, errMC := bg.CheckBeforeTurn(ctx, "cloud", "m1")
	if !errors.Is(errMC, ErrQuotaExhausted) || stMC.ResetAt == nil || !stMC.ResetAt.Equal(wantNextMonth) {
		t.Fatalf("monthly cost limit = (%+v, %v), want ResetAt=%v", stMC, errMC, wantNextMonth)
	}

	// Advance into Jan 2027 and hit monthly token limit (2500) across 3 days -> 2027-02-01T00:00:00Z.
	bgClock.Advance(5 * 24 * time.Hour) // 2027-01-01T12:00:00Z
	bg.RecordUsage("cloud:a", 900, 0.05)
	bgClock.Advance(24 * time.Hour)
	bg.RecordUsage("cloud:a", 900, 0.05)
	bgClock.Advance(24 * time.Hour)
	bg.RecordUsage("cloud:a", 700, 0.05) // day=700 (<1000), month=2500 (==2500)
	wantFeb := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	stMT, errMT := bg.CheckBeforeTurn(ctx, "cloud", "m1")
	if !errors.Is(errMT, ErrQuotaExhausted) || stMT.ResetAt == nil || !stMT.ResetAt.Equal(wantFeb) {
		t.Fatalf("monthly token limit = (%+v, %v), want ResetAt=%v", stMT, errMT, wantFeb)
	}

	// Advance into Feb 2027 and trigger 429 cooldown -> now + 90s.
	bgClock.Advance(31 * 24 * time.Hour)
	bgNow := bgClock.Now().UTC()
	bg.Record429("cloud:a")
	wantBG429 := bgNow.Add(90 * time.Second)
	stBG429, errBG429 := bg.CheckBeforeTurn(ctx, "cloud", "m1")
	if !errors.Is(errBG429, ErrRateLimitCooldown) || stBG429.ResetAt == nil || !stBG429.ResetAt.Equal(wantBG429) {
		t.Fatalf("BudgetRateGuard 429 = (%+v, %v), want ResetAt=%v", stBG429, errBG429, wantBG429)
	}
}

func TestWaitUntilAvailable(t *testing.T) {
	isolateEnv(t)
	ctx := context.Background()

	// 0. Nil guard and IsWaitableExhaustion helper.
	if st, err := WaitUntilAvailable(ctx, nil, "eng", "m", WaitOptions{WaitOnExhaustion: true}); err != nil || !st.Allowed {
		t.Fatalf("nil guard = (%+v, %v), want Allowed=true nil err", st, err)
	}
	if !IsWaitableExhaustion(ErrQuotaExhausted) || !IsWaitableExhaustion(ErrRateLimitCooldown) {
		t.Fatalf("IsWaitableExhaustion returned false for waitable sentinels")
	}
	if IsWaitableExhaustion(nil) || IsWaitableExhaustion(ErrQuotaProbeFailed) || IsWaitableExhaustion(ErrInvalidQuotaRatio) {
		t.Fatalf("IsWaitableExhaustion returned true for non-waitable errors")
	}

	engines := config.EnginesConfig{
		Engines: map[string]config.EngineSpec{
			"primary": {Command: "fake-cli", QuotaBucket: "agy:gemini"},
		},
	}
	baseCfg := config.QuotaConfig{
		Mode:               "command",
		MinRemainingRatio:  0.0,
		WarnRemainingRatio: 0.30,
		CircuitBreaker429S: 120,
		ProbeCommand:       []string{"usage-cli", "--json"},
		ProbeCacheTTLS:     3600, // 1 hour cache TTL to verify InvalidateCache() is called during wait.
		GroupMap:           map[string]string{"Gemini Models": "agy:gemini"},
	}

	// 1. Immediate pass (0 sleeps, 0 OnWait calls).
	t.Run("immediate_pass", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
		var sleepCalls, waitCalls int
		cg := NewCommandQuotaGuard(baseCfg, engines, WithCommandClock(fc), WithProbeRunner(func(_ context.Context, _ []string) ([]byte, error) {
			return []byte(`{"agy:gemini":0.75}`), nil
		}))
		st, err := WaitUntilAvailable(ctx, cg, "primary", "gemini-pro", WaitOptions{
			WaitOnExhaustion: true,
			Clock:            fc,
			Sleep: func(_ context.Context, _ time.Duration) error {
				sleepCalls++
				return nil
			},
			OnWait: func(_ Status, _ time.Time, _ int) { waitCalls++ },
		})
		if err != nil || !st.Allowed || st.RemainingRatio != 0.75 || sleepCalls != 0 || waitCalls != 0 {
			t.Fatalf("immediate_pass = (%+v, %v, sleeps=%d, waits=%d)", st, err, sleepCalls, waitCalls)
		}
	})

	// 2. WaitOnExhaustion=false returns exhaustion immediately with 0 sleeps.
	t.Run("wait_disabled_immediate_error", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
		var sleepCalls int
		cg := NewCommandQuotaGuard(baseCfg, engines, WithCommandClock(fc), WithProbeRunner(func(_ context.Context, _ []string) ([]byte, error) {
			return []byte(`{"agy:gemini":0.0}`), nil
		}))
		st, err := WaitUntilAvailable(ctx, cg, "primary", "gemini-pro", WaitOptions{
			WaitOnExhaustion: false,
			Clock:            fc,
			Sleep: func(_ context.Context, _ time.Duration) error {
				sleepCalls++
				return nil
			},
		})
		if !errors.Is(err, ErrQuotaExhausted) || st.Allowed || sleepCalls != 0 {
			t.Fatalf("wait_disabled = (%+v, %v, sleeps=%d), want ErrQuotaExhausted with 0 sleeps", st, err, sleepCalls)
		}
	})

	// 3. Fail-closed on unknown engine, invalid ratio, and initial probe failure (0 sleeps).
	t.Run("fail_closed_non_waitable", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
		failCases := []struct {
			name   string
			engine string
			runner ProbeRunner
			want   error
		}{
			{
				name:   "unknown_engine",
				engine: "does-not-exist",
				runner: func(_ context.Context, _ []string) ([]byte, error) { return []byte(`{"agy:gemini":0.5}`), nil },
				want:   ErrQuotaProbeFailed,
			},
			{
				name:   "invalid_ratio",
				engine: "primary",
				runner: func(_ context.Context, _ []string) ([]byte, error) { return []byte(`{"agy:gemini":-0.5}`), nil },
				want:   ErrInvalidQuotaRatio,
			},
			{
				name:   "initial_probe_failure",
				engine: "primary",
				runner: func(_ context.Context, _ []string) ([]byte, error) { return nil, errors.New("probe boom") },
				want:   ErrQuotaProbeFailed,
			},
		}
		for _, tc := range failCases {
			var sleepCalls int
			cg := NewCommandQuotaGuard(baseCfg, engines, WithCommandClock(fc), WithProbeRunner(tc.runner))
			st, err := WaitUntilAvailable(ctx, cg, tc.engine, "gemini-pro", WaitOptions{
				WaitOnExhaustion: true,
				Clock:            fc,
				Sleep: func(_ context.Context, _ time.Duration) error {
					sleepCalls++
					return nil
				},
			})
			if !errors.Is(err, tc.want) || st.Allowed || sleepCalls != 0 {
				t.Fatalf("%s = (%+v, %v, sleeps=%d), want %v with 0 sleeps", tc.name, st, err, sleepCalls, tc.want)
			}
		}
	})

	// 4. Waits ResetAt + 2s capped by MaxSleepChunk, calls InvalidateCache(), and resumes on recovery.
	t.Run("reset_at_chunked_invalidate_and_recover", func(t *testing.T) {
		t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		resetAt := t0.Add(12 * time.Minute)
		fc := config.NewFakeClock(t0)

		var probeCalls atomic.Int32
		cg := NewCommandQuotaGuard(baseCfg, engines, WithCommandClock(fc), WithProbeRunner(func(_ context.Context, _ []string) ([]byte, error) {
			probeCalls.Add(1)
			if !fc.Now().Before(resetAt) {
				return []byte(`{"buckets":{"agy:gemini":0.95}}`), nil
			}
			return []byte(`{"buckets":{"agy:gemini":0.0},"reset_times":{"agy:gemini":"2026-12-25T10:12:00Z"}}`), nil
		}))

		var sleeps []time.Duration
		type waitEvent struct {
			attempt   int
			nextCheck time.Time
		}
		var events []waitEvent
		st, err := WaitUntilAvailable(ctx, cg, "primary", "gemini-pro", WaitOptions{
			WaitOnExhaustion: true,
			PollInterval:     1 * time.Minute,
			MaxSleepChunk:    5 * time.Minute,
			Clock:            fc,
			Sleep: func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				fc.Advance(d)
				return nil
			},
			OnWait: func(_ Status, nextCheck time.Time, attempt int) {
				events = append(events, waitEvent{attempt: attempt, nextCheck: nextCheck})
			},
		})
		if err != nil || !st.Allowed || st.RemainingRatio != 0.95 {
			t.Fatalf("recovery = (%+v, %v), want Allowed=true RemainingRatio=0.95", st, err)
		}
		wantSleeps := []time.Duration{5 * time.Minute, 5 * time.Minute, 2*time.Minute + 2*time.Second}
		if len(sleeps) != len(wantSleeps) {
			t.Fatalf("sleeps = %v, want %v", sleeps, wantSleeps)
		}
		for i := range wantSleeps {
			if sleeps[i] != wantSleeps[i] {
				t.Fatalf("sleeps[%d] = %v, want %v", i, sleeps[i], wantSleeps[i])
			}
		}
		if len(events) != 3 || events[0].attempt != 1 || !events[0].nextCheck.Equal(t0.Add(5*time.Minute)) ||
			events[1].attempt != 2 || !events[1].nextCheck.Equal(t0.Add(10*time.Minute)) ||
			events[2].attempt != 3 || !events[2].nextCheck.Equal(t0.Add(12*time.Minute+2*time.Second)) {
			t.Fatalf("unexpected OnWait events: %+v", events)
		}
		// Cache TTL is 3600s, so 4 probe calls proves InvalidateCache() ran after each sleep.
		if probeCalls.Load() != 4 {
			t.Fatalf("probeCalls = %d, want 4 (initial + 3 invalidated re-probes)", probeCalls.Load())
		}
	})

	// 5. Cancels immediately on ctx.Done() using the real timer sleep path (Sleep == nil, deterministic sync).
	t.Run("cancel_immediately_on_ctx_done", func(t *testing.T) {
		t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		fc := config.NewFakeClock(t0)
		var probeCalls atomic.Int32
		cg := NewCommandQuotaGuard(baseCfg, engines, WithCommandClock(fc), WithProbeRunner(func(_ context.Context, _ []string) ([]byte, error) {
			probeCalls.Add(1)
			return []byte(`{"buckets":{"agy:gemini":0.0},"reset_times":{"agy:gemini":"2026-12-25T11:00:00Z"}}`), nil
		}))

		waitCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		st, err := WaitUntilAvailable(waitCtx, cg, "primary", "gemini-pro", WaitOptions{
			WaitOnExhaustion: true,
			MaxSleepChunk:    5 * time.Minute,
			Clock:            fc,
			// Sleep intentionally nil to exercise default time.NewTimer + ctx.Done() select.
			OnWait: func(_ Status, _ time.Time, _ int) {
				cancel()
			},
		})
		if !errors.Is(err, context.Canceled) || st.Allowed {
			t.Fatalf("cancelled wait = (%+v, %v), want Status{} and context.Canceled", st, err)
		}
		if probeCalls.Load() != 1 {
			t.Fatalf("probeCalls after immediate cancel = %d, want 1", probeCalls.Load())
		}

		// Also verify mid-timer cancellation from another goroutine while blocked in select.
		midCtx, midCancel := context.WithCancel(ctx)
		defer midCancel()
		entered := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, werr := WaitUntilAvailable(midCtx, cg, "primary", "gemini-pro", WaitOptions{
				WaitOnExhaustion: true,
				MaxSleepChunk:    5 * time.Minute,
				Clock:            fc,
				OnWait: func(_ Status, _ time.Time, _ int) {
					close(entered)
				},
			})
			done <- werr
		}()
		<-entered
		midCancel()
		if werr := <-done; !errors.Is(werr, context.Canceled) {
			t.Fatalf("mid-timer cancel err = %v, want context.Canceled", werr)
		}
	})

	// 6. Respects MaxWait by clamping the final sleep chunk and stopping once elapsed >= MaxWait.
	t.Run("respects_max_wait", func(t *testing.T) {
		t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		fc := config.NewFakeClock(t0)
		cg := NewCommandQuotaGuard(baseCfg, engines, WithCommandClock(fc), WithProbeRunner(func(_ context.Context, _ []string) ([]byte, error) {
			return []byte(`{"buckets":{"agy:gemini":0.0},"reset_times":{"agy:gemini":"2026-12-25T11:00:00Z"}}`), nil
		}))

		var sleeps []time.Duration
		st, err := WaitUntilAvailable(ctx, cg, "primary", "gemini-pro", WaitOptions{
			WaitOnExhaustion: true,
			MaxSleepChunk:    5 * time.Minute,
			MaxWait:          8 * time.Minute,
			Clock:            fc,
			Sleep: func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				fc.Advance(d)
				return nil
			},
		})
		if !errors.Is(err, ErrQuotaExhausted) || st.Allowed {
			t.Fatalf("max_wait = (%+v, %v), want ErrQuotaExhausted", st, err)
		}
		wantSleeps := []time.Duration{5 * time.Minute, 3 * time.Minute}
		if len(sleeps) != len(wantSleeps) || sleeps[0] != wantSleeps[0] || sleeps[1] != wantSleeps[1] {
			t.Fatalf("max_wait sleeps = %v, want %v", sleeps, wantSleeps)
		}
	})

	// 7. Tolerates <= 5 consecutive transient ErrQuotaProbeFailed during wait, then recovers;
	// fails immediately on the 6th consecutive ErrQuotaProbeFailed.
	t.Run("transient_probe_errors_tolerance_and_fail_on_6th", func(t *testing.T) {
		// 7a: 5 transient probe errors -> recovers on next probe.
		t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		fc := config.NewFakeClock(t0)
		var callNum atomic.Int32
		cgRecover := NewCommandQuotaGuard(baseCfg, engines, WithCommandClock(fc), WithProbeRunner(func(_ context.Context, _ []string) ([]byte, error) {
			n := callNum.Add(1)
			switch {
			case n == 1:
				return []byte(`{"agy:gemini":0.0}`), nil
			case n >= 2 && n <= 6:
				return nil, errors.New("transient network blip")
			default:
				return []byte(`{"agy:gemini":0.60}`), nil
			}
		}))
		var sleeps []time.Duration
		st, err := WaitUntilAvailable(ctx, cgRecover, "primary", "gemini-pro", WaitOptions{
			WaitOnExhaustion: true,
			PollInterval:     30 * time.Second,
			Clock:            fc,
			Sleep: func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				fc.Advance(d)
				return nil
			},
		})
		if err != nil || !st.Allowed || st.RemainingRatio != 0.60 {
			t.Fatalf("5 transient errors then recover = (%+v, %v), want Allowed=true 0.60", st, err)
		}
		if len(sleeps) != 6 || callNum.Load() != 7 {
			t.Fatalf("5 transient errors: sleeps=%d calls=%d, want 6 and 7", len(sleeps), callNum.Load())
		}
		for i, d := range sleeps {
			if d != 30*time.Second {
				t.Fatalf("sleeps[%d] = %v, want 30s", i, d)
			}
		}

		// 7b: 6 consecutive transient probe errors -> fails on the 6th.
		fc2 := config.NewFakeClock(t0)
		var callNum2 atomic.Int32
		cgFail := NewCommandQuotaGuard(baseCfg, engines, WithCommandClock(fc2), WithProbeRunner(func(_ context.Context, _ []string) ([]byte, error) {
			n := callNum2.Add(1)
			if n == 1 {
				return []byte(`{"agy:gemini":0.0}`), nil
			}
			return nil, errors.New("persistent probe failure")
		}))
		var sleeps2 []time.Duration
		st2, err2 := WaitUntilAvailable(ctx, cgFail, "primary", "gemini-pro", WaitOptions{
			WaitOnExhaustion: true,
			PollInterval:     30 * time.Second,
			Clock:            fc2,
			Sleep: func(_ context.Context, d time.Duration) error {
				sleeps2 = append(sleeps2, d)
				fc2.Advance(d)
				return nil
			},
		})
		if !errors.Is(err2, ErrQuotaProbeFailed) || st2.Allowed {
			t.Fatalf("6th probe failure = (%+v, %v), want ErrQuotaProbeFailed", st2, err2)
		}
		if len(sleeps2) != 6 || callNum2.Load() != 7 {
			t.Fatalf("6th probe failure: sleeps=%d calls=%d, want 6 and 7", len(sleeps2), callNum2.Load())
		}

		// 7c: Waitable exhaustion resets consecutiveProbeErrs counter.
		fc3 := config.NewFakeClock(t0)
		var callNum3 atomic.Int32
		cgReset := NewCommandQuotaGuard(baseCfg, engines, WithCommandClock(fc3), WithProbeRunner(func(_ context.Context, _ []string) ([]byte, error) {
			n := callNum3.Add(1)
			switch {
			case n == 1 || n == 6:
				return []byte(`{"agy:gemini":0.0}`), nil
			case (n >= 2 && n <= 5) || (n >= 7 && n <= 10):
				return nil, errors.New("intermittent probe error")
			default:
				return []byte(`{"agy:gemini":0.50}`), nil
			}
		}))
		st3, err3 := WaitUntilAvailable(ctx, cgReset, "primary", "gemini-pro", WaitOptions{
			WaitOnExhaustion: true,
			PollInterval:     10 * time.Second,
			Clock:            fc3,
			Sleep: func(_ context.Context, d time.Duration) error {
				fc3.Advance(d)
				return nil
			},
		})
		if err3 != nil || !st3.Allowed || st3.RemainingRatio != 0.50 {
			t.Fatalf("reset counter on exhaustion = (%+v, %v), want Allowed=true 0.50", st3, err3)
		}

		// 7d: Non-waitable ErrInvalidQuotaRatio during wait fails immediately without retrying.
		fc4 := config.NewFakeClock(t0)
		var callNum4 atomic.Int32
		cgBadRatio := NewCommandQuotaGuard(baseCfg, engines, WithCommandClock(fc4), WithProbeRunner(func(_ context.Context, _ []string) ([]byte, error) {
			if callNum4.Add(1) == 1 {
				return []byte(`{"agy:gemini":0.0}`), nil
			}
			return []byte(`{"agy:gemini":-1.0}`), nil
		}))
		var sleeps4 int
		st4, err4 := WaitUntilAvailable(ctx, cgBadRatio, "primary", "gemini-pro", WaitOptions{
			WaitOnExhaustion: true,
			PollInterval:     10 * time.Second,
			Clock:            fc4,
			Sleep: func(_ context.Context, d time.Duration) error {
				sleeps4++
				fc4.Advance(d)
				return nil
			},
		})
		if !errors.Is(err4, ErrInvalidQuotaRatio) || st4.Allowed || sleeps4 != 1 {
			t.Fatalf("mid-wait invalid ratio = (%+v, %v, sleeps=%d), want ErrInvalidQuotaRatio with 1 sleep", st4, err4, sleeps4)
		}
	})

	// 8. 429 cooldown waits ResetAt+2s and recovers; past ResetAt falls back to default 60s PollInterval.
	t.Run("cooldown_recovery_and_past_reset_fallback", func(t *testing.T) {
		t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		fc := config.NewFakeClock(t0)
		bg := NewBudgetRateGuard(config.QuotaConfig{
			Mode:               "budget_rate",
			CircuitBreaker429S: 45,
		}, engines, fc)
		bg.Record429("agy:gemini")

		var sleeps []time.Duration
		st, err := WaitUntilAvailable(ctx, bg, "primary", "gemini-pro", WaitOptions{
			WaitOnExhaustion: true,
			Clock:            fc,
			Sleep: func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				fc.Advance(d)
				return nil
			},
		})
		if err != nil || !st.Allowed {
			t.Fatalf("429 cooldown wait = (%+v, %v), want Allowed=true", st, err)
		}
		if len(sleeps) != 1 || sleeps[0] != 47*time.Second {
			t.Fatalf("429 cooldown sleeps = %v, want [47s]", sleeps)
		}

		// Past ResetAt with PollInterval<=0 falls back to default 60s poll.
		fcPast := config.NewFakeClock(t0)
		var calls atomic.Int32
		cgPast := NewCommandQuotaGuard(baseCfg, engines, WithCommandClock(fcPast), WithProbeRunner(func(_ context.Context, _ []string) ([]byte, error) {
			if calls.Add(1) == 1 {
				return []byte(`{"buckets":{"agy:gemini":0.0},"reset_times":{"agy:gemini":"2026-12-25T09:55:00Z"}}`), nil
			}
			return []byte(`{"buckets":{"agy:gemini":0.50}}`), nil
		}))
		var pastSleeps []time.Duration
		stPast, errPast := WaitUntilAvailable(ctx, cgPast, "primary", "gemini-pro", WaitOptions{
			WaitOnExhaustion: true,
			Clock:            fcPast,
			Sleep: func(_ context.Context, d time.Duration) error {
				pastSleeps = append(pastSleeps, d)
				fcPast.Advance(d)
				return nil
			},
		})
		if errPast != nil || !stPast.Allowed {
			t.Fatalf("past reset wait = (%+v, %v), want Allowed=true", stPast, errPast)
		}
		if len(pastSleeps) != 1 || pastSleeps[0] != 60*time.Second {
			t.Fatalf("past reset sleeps = %v, want [60s]", pastSleeps)
		}
	})
}
