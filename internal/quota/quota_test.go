package quota

import (
	"context"
	"encoding/json"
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

type fakeUsageStore struct {
	rows     map[string]map[int64]DetailedUsage
	addErr   error
	queryErr error
	addCalls int
}

func newFakeUsageStore() *fakeUsageStore {
	return &fakeUsageStore{rows: make(map[string]map[int64]DetailedUsage)}
}

func (f *fakeUsageStore) AddHourlyUsage(_ context.Context, bucket string, hourUnix int64, delta DetailedUsage, _ int64) error {
	f.addCalls++
	if f.addErr != nil {
		return f.addErr
	}
	if f.rows[bucket] == nil {
		f.rows[bucket] = make(map[int64]DetailedUsage)
	}
	f.rows[bucket][hourUnix] = addDetailedUsage(f.rows[bucket][hourUnix], delta)
	return nil
}

func (f *fakeUsageStore) QueryUsageWindow(_ context.Context, bucket string, sinceHourUnix, untilHourUnix int64) (DetailedUsage, error) {
	if f.queryErr != nil {
		return DetailedUsage{}, f.queryErr
	}
	var out DetailedUsage
	for h, u := range f.rows[bucket] {
		if h >= sinceHourUnix && h < untilHourUnix {
			out = addDetailedUsage(out, u)
		}
	}
	return out, nil
}

func TestCompositeGuardExplicitBucketPrecedenceOverModelGlobs(t *testing.T) {
	isolateEnv(t)
	ctx := context.Background()
	fc := config.NewFakeClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))

	engines := config.EnginesConfig{
		Engines: map[string]config.EngineSpec{
			"api-direct": {Command: "api-cli", QuotaBucket: "api:direct"},
			"multi-cli":  {Command: "multi-cli", QuotaBucket: "legacy:default"},
			"local":      {Command: "local-cli", UnlimitedQuota: true},
		},
	}
	qcfg := config.QuotaConfig{
		Mode:               "command",
		MinRemainingRatio:  0.05,
		WarnRemainingRatio: 0.30,
		CircuitBreaker429S: 120,
		ProbeCommand:       []string{"usage-cli", "--json"},
		ProbeCacheTTLS:     300,
		BucketModelGlobs: map[string][]string{
			"agy:claude": {"*claude*"},
			"agy:gemini": {"*gemini*"},
		},
		Buckets: map[string]config.QuotaBucketConfig{
			"api:direct": {
				Mode:               "budget_rate",
				DailyCostUSDLimit:  10.0,
				WarnRemainingRatio: 0.30,
				BillingCycleDay:    1,
				BillingTimezone:    "UTC",
			},
		},
	}

	var probeCalls atomic.Int32
	cmdGuard := NewCommandQuotaGuard(qcfg, engines, WithCommandClock(fc), WithProbeRunner(func(_ context.Context, _ []string) ([]byte, error) {
		probeCalls.Add(1)
		return []byte(`{"agy:claude":0.01,"agy:gemini":0.80}`), nil
	}))
	cg := NewCompositeGuard(qcfg, engines, nil, WithCompositeClock(fc), WithDefaultGuard(cmdGuard))

	// Legacy ResolveBucket remains unchanged (globs checked first).
	legacyBucket, err := ResolveBucket(engines.Engines["api-direct"], qcfg, "model-claude-sonnet")
	if err != nil || legacyBucket != "agy:claude" {
		t.Fatalf("legacy ResolveBucket = (%q, %v), want (\"agy:claude\", nil)", legacyBucket, err)
	}

	// CompositeGuard must route api-direct + *claude* to explicit cfg.Buckets["api:direct"]
	// BEFORE checking BucketModelGlobs, so exhausted agy:claude does NOT block api-direct and
	// 0 probe calls occur.
	stAPI, err := cg.CheckBeforeTurn(ctx, "api-direct", "model-claude-sonnet")
	if err != nil || !stAPI.Allowed || stAPI.Bucket != "api:direct" || probeCalls.Load() != 0 {
		t.Fatalf("api-direct check = (%+v, %v, probes=%d), want Allowed on api:direct with 0 probes", stAPI, err, probeCalls.Load())
	}

	// Engine whose QuotaBucket is NOT in cfg.Buckets falls back to ResolveBucket -> BucketModelGlobs -> defaultGuard.
	stMultiCla, err := cg.CheckBeforeTurn(ctx, "multi-cli", "model-claude-sonnet")
	if !errors.Is(err, ErrQuotaExhausted) || stMultiCla.Allowed || stMultiCla.Bucket != "agy:claude" {
		t.Fatalf("multi-cli claude check = (%+v, %v), want ErrQuotaExhausted on agy:claude", stMultiCla, err)
	}
	stMultiGem, err := cg.CheckBeforeTurn(ctx, "multi-cli", "model-gemini-pro")
	if err != nil || !stMultiGem.Allowed || stMultiGem.Bucket != "agy:gemini" || stMultiGem.RemainingRatio != 0.80 {
		t.Fatalf("multi-cli gemini check = (%+v, %v), want Allowed 0.80 on agy:gemini", stMultiGem, err)
	}

	// InvalidateCache forwards to defaultGuard.
	if probeCalls.Load() != 1 {
		t.Fatalf("probeCalls before InvalidateCache = %d, want 1", probeCalls.Load())
	}
	cg.InvalidateCache()
	stMultiGem2, err := cg.CheckBeforeTurn(ctx, "multi-cli", "model-gemini-pro")
	if err != nil || !stMultiGem2.Allowed || probeCalls.Load() != 2 {
		t.Fatalf("after InvalidateCache = (%+v, %v, probes=%d), want Allowed with 2 probes", stMultiGem2, err, probeCalls.Load())
	}

	// Unknown engine fails closed; unlimited engine is always allowed.
	if stUnk, uerr := cg.CheckBeforeTurn(ctx, "missing-engine", "m"); !errors.Is(uerr, ErrQuotaProbeFailed) || stUnk.Allowed {
		t.Fatalf("unknown engine = (%+v, %v), want ErrQuotaProbeFailed", stUnk, uerr)
	}
	if stLoc, lerr := cg.CheckBeforeTurn(ctx, "local", "m"); lerr != nil || !stLoc.Allowed || stLoc.Bucket != "unlimited" {
		t.Fatalf("unlimited engine = (%+v, %v), want Allowed unlimited", stLoc, lerr)
	}
}

func TestCompositeGuardSoftDailyFallbackWarnAndHardLimits(t *testing.T) {
	isolateEnv(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 15, 10, 30, 0, 0, time.UTC)
	fc := config.NewFakeClock(t0)
	store := newFakeUsageStore()

	engines := config.EnginesConfig{
		Engines: map[string]config.EngineSpec{
			"eng-fallback": {Command: "cli", QuotaBucket: "b:fallback"},
			"eng-warn":     {Command: "cli", QuotaBucket: "b:warn"},
			"eng-hard":     {Command: "cli", QuotaBucket: "b:hard"},
		},
	}
	qcfg := config.QuotaConfig{
		Mode:               "budget_rate",
		WarnRemainingRatio: 0.30,
		CircuitBreaker429S: 60,
		Buckets: map[string]config.QuotaBucketConfig{
			"b:fallback": {
				Mode:                   "budget_rate",
				DailyCostUSDLimit:      5.0,
				Rolling24hCostUSDLimit: 8.0,
				MonthlyCostUSDLimit:    15.0,
				SoftDailyLimit:         true,
				OnSoftDailyLimit:       "fallback",
				WarnRemainingRatio:     0.30,
				BillingCycleDay:        1,
				BillingTimezone:        "UTC",
				FallbackEngine:         "fallback-local",
				FallbackModel:          "model-fast",
				FallbackEffort:         "low",
			},
			"b:warn": {
				Mode:               "budget_rate",
				DailyCostUSDLimit:  5.0,
				SoftDailyLimit:     true,
				OnSoftDailyLimit:   "warn",
				WarnRemainingRatio: 0.30,
				BillingCycleDay:    1,
				BillingTimezone:    "UTC",
			},
			"b:hard": {
				Mode:               "budget_rate",
				DailyTokenLimit:    1000,
				MonthlyTokenLimit:  2500,
				SoftDailyLimit:     false,
				WarnRemainingRatio: 0.30,
				BillingCycleDay:    1,
				BillingTimezone:    "UTC",
			},
		},
	}

	cg := NewCompositeGuard(qcfg, engines, store, WithCompositeClock(fc))

	// 1. Soft daily fallback returns ErrSoftQuotaFallback with IsWaitableExhaustion == false.
	if err := cg.RecordDetailedUsage(ctx, "b:fallback", DetailedUsage{
		Requests:            1,
		UncachedInputTokens: 600,
		CachedInputTokens:   400,
		OutputTokens:        200,
		EstimatedUSD:        5.0,
	}); err != nil {
		t.Fatalf("RecordDetailedUsage(b:fallback): %v", err)
	}
	wantDayEnd := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	stSoft, errSoft := cg.CheckBeforeTurn(ctx, "eng-fallback", "m1")
	if !errors.Is(errSoft, ErrSoftQuotaFallback) {
		t.Fatalf("soft daily err = %v, want ErrSoftQuotaFallback", errSoft)
	}
	if errors.Is(errSoft, ErrQuotaExhausted) || IsWaitableExhaustion(errSoft) {
		t.Fatalf("ErrSoftQuotaFallback must NOT wrap ErrQuotaExhausted or be waitable: err=%v", errSoft)
	}
	if stSoft.Allowed || !stSoft.QuotaWarning || stSoft.ResetAt == nil || !stSoft.ResetAt.Equal(wantDayEnd) {
		t.Fatalf("soft daily status = %+v, want Allowed=false QuotaWarning=true ResetAt=%v", stSoft, wantDayEnd)
	}

	// WaitUntilAvailable must NOT sleep on ErrSoftQuotaFallback even when WaitOnExhaustion=true.
	var sleeps int
	_, waitErr := WaitUntilAvailable(ctx, cg, "eng-fallback", "m1", WaitOptions{
		WaitOnExhaustion: true,
		Clock:            fc,
		Sleep: func(_ context.Context, _ time.Duration) error {
			sleeps++
			return nil
		},
	})
	if !errors.Is(waitErr, ErrSoftQuotaFallback) || sleeps != 0 {
		t.Fatalf("WaitUntilAvailable(soft fallback) = (%v, sleeps=%d), want ErrSoftQuotaFallback with 0 sleeps", waitErr, sleeps)
	}

	// 2. Rolling 24h hard limit takes precedence over soft daily fallback and IS waitable.
	if err := cg.RecordDetailedUsage(ctx, "b:fallback", DetailedUsage{Requests: 1, EstimatedUSD: 3.0}); err != nil {
		t.Fatalf("RecordDetailedUsage(rolling24h): %v", err)
	}
	wantRollingReset := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	stRoll, errRoll := cg.CheckBeforeTurn(ctx, "eng-fallback", "m1")
	if !errors.Is(errRoll, ErrQuotaExhausted) || !IsWaitableExhaustion(errRoll) || errors.Is(errRoll, ErrSoftQuotaFallback) {
		t.Fatalf("rolling 24h err = %v, want waitable ErrQuotaExhausted", errRoll)
	}
	if stRoll.Allowed || stRoll.ResetAt == nil || !stRoll.ResetAt.Equal(wantRollingReset) {
		t.Fatalf("rolling 24h status = %+v, want Allowed=false ResetAt=%v", stRoll, wantRollingReset)
	}

	// 3. Advance 25 hours so daily & rolling 24h clear, then cross monthly hard limit ($15).
	fc.Advance(25 * time.Hour) // 2026-12-16 11:30 UTC
	if err := cg.RecordDetailedUsage(ctx, "b:fallback", DetailedUsage{Requests: 1, EstimatedUSD: 7.0}); err != nil {
		t.Fatalf("RecordDetailedUsage(monthly): %v", err)
	}
	wantCycleEnd := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	stMon, errMon := cg.CheckBeforeTurn(ctx, "eng-fallback", "m1")
	if !errors.Is(errMon, ErrQuotaExhausted) || !IsWaitableExhaustion(errMon) || stMon.Allowed {
		t.Fatalf("monthly hard stop = (%+v, %v), want waitable ErrQuotaExhausted", stMon, errMon)
	}
	if stMon.ResetAt == nil || !stMon.ResetAt.Equal(wantCycleEnd) {
		t.Fatalf("monthly ResetAt = %v, want %v", stMon.ResetAt, wantCycleEnd)
	}

	// 4. Soft daily warn allows with QuotaWarning=true.
	cg.RecordUsage("b:warn", 100, 5.5)
	stWarn, errWarn := cg.CheckBeforeTurn(ctx, "eng-warn", "m1")
	if errWarn != nil || !stWarn.Allowed || !stWarn.QuotaWarning || stWarn.Bucket != "b:warn" {
		t.Fatalf("soft daily warn = (%+v, %v), want Allowed=true QuotaWarning=true", stWarn, errWarn)
	}

	// 5. Hard daily token limit and hard monthly token limit both return waitable ErrQuotaExhausted.
	cg.RecordUsage("b:hard", 1000, 0)
	if stHT, errHT := cg.CheckBeforeTurn(ctx, "eng-hard", "m1"); !errors.Is(errHT, ErrQuotaExhausted) || !IsWaitableExhaustion(errHT) || stHT.Allowed {
		t.Fatalf("hard daily token = (%+v, %v), want waitable ErrQuotaExhausted", stHT, errHT)
	}
	fc.Advance(24 * time.Hour)
	cg.RecordUsage("b:hard", 900, 0)
	fc.Advance(24 * time.Hour)
	cg.RecordUsage("b:hard", 600, 0) // daily=600 < 1000, monthly=2500 >= 2500
	if stMT, errMT := cg.CheckBeforeTurn(ctx, "eng-hard", "m1"); !errors.Is(errMT, ErrQuotaExhausted) || !IsWaitableExhaustion(errMT) || stMT.Allowed {
		t.Fatalf("hard monthly token = (%+v, %v), want waitable ErrQuotaExhausted", stMT, errMT)
	}

	// 6. Store query failure fails closed with ErrQuotaProbeFailed.
	store.queryErr = errors.New("sqlite busy")
	if stErr, qerr := cg.CheckBeforeTurn(ctx, "eng-warn", "m1"); !errors.Is(qerr, ErrQuotaProbeFailed) || stErr.Allowed {
		t.Fatalf("store error = (%+v, %v), want ErrQuotaProbeFailed", stErr, qerr)
	}
	store.queryErr = nil
}

func TestBillingCycleWindowCalendarBoundaries(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatalf("LoadLocation(Asia/Tokyo): %v", err)
	}

	cases := []struct {
		name      string
		now       time.Time
		cycleDay  int
		loc       *time.Location
		wantStart time.Time
		wantEnd   time.Time
	}{
		// Non-leap Feb 2027 (28 days), UTC
		{
			name:      "utc_day31_feb2027_before_anchor",
			now:       time.Date(2027, 2, 15, 12, 0, 0, 0, time.UTC),
			cycleDay:  31,
			loc:       time.UTC,
			wantStart: time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2027, 2, 28, 0, 0, 0, 0, time.UTC),
		},
		{
			name:      "utc_day31_feb2027_on_anchor",
			now:       time.Date(2027, 2, 28, 0, 0, 0, 0, time.UTC),
			cycleDay:  31,
			loc:       time.UTC,
			wantStart: time.Date(2027, 2, 28, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2027, 3, 31, 0, 0, 0, 0, time.UTC),
		},
		{
			name:      "utc_day30_feb2027_before_anchor",
			now:       time.Date(2027, 2, 27, 23, 59, 59, 0, time.UTC),
			cycleDay:  30,
			loc:       time.UTC,
			wantStart: time.Date(2027, 1, 30, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2027, 2, 28, 0, 0, 0, 0, time.UTC),
		},
		{
			name:      "utc_day29_feb2027_on_clamped_28",
			now:       time.Date(2027, 2, 28, 12, 0, 0, 0, time.UTC),
			cycleDay:  29,
			loc:       time.UTC,
			wantStart: time.Date(2027, 2, 28, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2027, 3, 29, 0, 0, 0, 0, time.UTC),
		},
		// Leap Feb 2028 (29 days), UTC
		{
			name:      "utc_day29_feb2028_before_leap_anchor",
			now:       time.Date(2028, 2, 28, 23, 59, 59, 0, time.UTC),
			cycleDay:  29,
			loc:       time.UTC,
			wantStart: time.Date(2028, 1, 29, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC),
		},
		{
			name:      "utc_day29_feb2028_on_leap_anchor",
			now:       time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC),
			cycleDay:  29,
			loc:       time.UTC,
			wantStart: time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2028, 3, 29, 0, 0, 0, 0, time.UTC),
		},
		{
			name:      "utc_day30_feb2028_on_clamped_29",
			now:       time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC),
			cycleDay:  30,
			loc:       time.UTC,
			wantStart: time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2028, 3, 30, 0, 0, 0, 0, time.UTC),
		},
		{
			name:      "utc_day31_feb2028_on_clamped_29",
			now:       time.Date(2028, 2, 29, 10, 0, 0, 0, time.UTC),
			cycleDay:  31,
			loc:       time.UTC,
			wantStart: time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2028, 3, 31, 0, 0, 0, 0, time.UTC),
		},
		// Dec -> Jan year rollover in UTC
		{
			name:      "utc_day31_dec_to_jan_after_anchor",
			now:       time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
			cycleDay:  31,
			loc:       time.UTC,
			wantStart: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC),
		},
		{
			name:      "utc_day31_jan_before_anchor_steps_to_prev_dec",
			now:       time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC),
			cycleDay:  31,
			loc:       time.UTC,
			wantStart: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC),
		},
		// Asia/Tokyo timezone boundaries (Feb 2027, Feb 2028, Dec->Jan midnight JST)
		{
			name:      "tokyo_day31_feb2027_utc_1500_is_feb28_0000_jst",
			now:       time.Date(2027, 2, 27, 15, 0, 0, 0, time.UTC),
			cycleDay:  31,
			loc:       tokyo,
			wantStart: time.Date(2027, 2, 28, 0, 0, 0, 0, tokyo),
			wantEnd:   time.Date(2027, 3, 31, 0, 0, 0, 0, tokyo),
		},
		{
			name:      "tokyo_day29_feb2028_leap_before_anchor",
			now:       time.Date(2028, 2, 28, 14, 59, 59, 0, time.UTC), // 2028-02-28 23:59:59 JST
			cycleDay:  29,
			loc:       tokyo,
			wantStart: time.Date(2028, 1, 29, 0, 0, 0, 0, tokyo),
			wantEnd:   time.Date(2028, 2, 29, 0, 0, 0, 0, tokyo),
		},
		{
			name:      "tokyo_day30_feb2028_leap_on_anchor",
			now:       time.Date(2028, 2, 28, 15, 0, 0, 0, time.UTC), // 2028-02-29 00:00:00 JST
			cycleDay:  30,
			loc:       tokyo,
			wantStart: time.Date(2028, 2, 29, 0, 0, 0, 0, tokyo),
			wantEnd:   time.Date(2028, 3, 30, 0, 0, 0, 0, tokyo),
		},
		{
			name:      "tokyo_day31_dec_to_jan_rollover_at_jst_midnight",
			now:       time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC), // 2027-01-01 00:00:00 JST
			cycleDay:  31,
			loc:       tokyo,
			wantStart: time.Date(2026, 12, 31, 0, 0, 0, 0, tokyo),
			wantEnd:   time.Date(2027, 1, 31, 0, 0, 0, 0, tokyo),
		},
		{
			name:      "tokyo_day1_dec_to_jan_rollover_at_jst_midnight",
			now:       time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC), // 2027-01-01 00:00:00 JST
			cycleDay:  1,
			loc:       tokyo,
			wantStart: time.Date(2027, 1, 1, 0, 0, 0, 0, tokyo),
			wantEnd:   time.Date(2027, 2, 1, 0, 0, 0, 0, tokyo),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotStart, gotEnd := billingCycleWindow(tc.now, tc.cycleDay, tc.loc)
			if !gotStart.Equal(tc.wantStart) || gotStart.Location() != tc.loc {
				t.Fatalf("start = %v (loc=%v), want %v (loc=%v)", gotStart, gotStart.Location(), tc.wantStart, tc.loc)
			}
			if !gotEnd.Equal(tc.wantEnd) || gotEnd.Location() != tc.loc {
				t.Fatalf("end = %v (loc=%v), want %v (loc=%v)", gotEnd, gotEnd.Location(), tc.wantEnd, tc.loc)
			}
		})
	}
}

func TestEstimateCostUSD(t *testing.T) {
	// Standard cached + uncached + reasoning excess tokens.
	// prompt=1000000, cached=400000 => uncached=600000; completion=200000, total=1500000 => excess=300000, effectiveOut=500000.
	// cost = (600000*3.0 + 400000*0.30 + 500000*15.0) / 1e6 = 1.80 + 0.12 + 7.50 = 9.42.
	u, cost := EstimateCostUSD(1_000_000, 400_000, 200_000, 1_500_000, 3.0, 0.30, 15.0)
	if u.Requests != 1 || u.UncachedInputTokens != 600_000 || u.CachedInputTokens != 400_000 ||
		u.OutputTokens != 200_000 || u.ReasoningTokens != 300_000 {
		t.Fatalf("unexpected DetailedUsage: %+v", u)
	}
	if math.Abs(cost-9.42) > 1e-9 || math.Abs(u.EstimatedUSD-9.42) > 1e-9 {
		t.Fatalf("cost = (%.9f, %.9f), want 9.42", cost, u.EstimatedUSD)
	}

	// cached > prompt clamps to prompt (uncached=0); total < prompt+completion clamps excess to 0.
	u2, cost2 := EstimateCostUSD(100_000, 250_000, 50_000, 10_000, 2.0, 0.50, 10.0)
	// cost2 = (0 + 100000*0.50 + 50000*10.0)/1e6 = 0.05 + 0.50 = 0.55.
	if u2.UncachedInputTokens != 0 || u2.CachedInputTokens != 100_000 || u2.ReasoningTokens != 0 {
		t.Fatalf("clamped cached usage = %+v", u2)
	}
	if math.Abs(cost2-0.55) > 1e-9 {
		t.Fatalf("cost2 = %.9f, want 0.55", cost2)
	}

	// Negative token counts and non-finite/negative pricing clamp cleanly to 0.
	u3, cost3 := EstimateCostUSD(-100, -50, -20, -10, math.NaN(), -1.0, math.Inf(1))
	if u3.Requests != 1 || u3.UncachedInputTokens != 0 || u3.CachedInputTokens != 0 ||
		u3.OutputTokens != 0 || u3.ReasoningTokens != 0 || cost3 != 0 || u3.EstimatedUSD != 0 {
		t.Fatalf("negative/NaN usage = (%+v, %v), want zero tokens and 0 cost", u3, cost3)
	}
}

func TestInspectBucketPolicyRecord429WithTTLAndTelemetry(t *testing.T) {
	isolateEnv(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	fc := config.NewFakeClock(t0)

	waitFalse := false
	engines := config.EnginesConfig{
		Engines: map[string]config.EngineSpec{
			"eng-no-wait":  {Command: "cli", QuotaBucket: "b:nowait"},
			"eng-inherit":  {Command: "cli", QuotaBucket: "b:inherit"},
			"eng-default":  {Command: "cli", QuotaBucket: "agy:gemini"},
			"eng-unlim-bk": {Command: "cli", QuotaBucket: "b:unlim"},
		},
	}
	qcfg := config.QuotaConfig{
		Mode:               "command",
		MinRemainingRatio:  0.05,
		WarnRemainingRatio: 0.30,
		CircuitBreaker429S: 120,
		WaitOnExhaustion:   true,
		ProbeCommand:       []string{"usage-cli", "--json"},
		ProbeCacheTTLS:     300,
		Buckets: map[string]config.QuotaBucketConfig{
			"b:nowait": {
				Mode:                   "budget_rate",
				WaitOnExhaustion:       &waitFalse,
				DailyCostUSDLimit:      10.0,
				Rolling24hCostUSDLimit: 20.0,
				MonthlyCostUSDLimit:    100.0,
				SoftDailyLimit:         true,
				OnSoftDailyLimit:       "fallback",
				WarnRemainingRatio:     0.30,
				BillingCycleDay:        15,
				BillingTimezone:        "UTC",
				FallbackEngine:         "eng-unlim-bk",
				FallbackModel:          "m-fallback",
				FallbackEffort:         "medium",
				PricingInputPerM:       3.0,
				PricingCachedInputPerM: 0.3,
				PricingOutputPerM:      15.0,
			},
			"b:inherit": {
				Mode:               "budget_rate",
				WaitOnExhaustion:   nil, // inherits top-level true
				DailyCostUSDLimit:  10.0,
				WarnRemainingRatio: 0.30,
				BillingCycleDay:    1,
				BillingTimezone:    "UTC",
			},
			"b:unlim": {
				Mode: "unlimited",
			},
		},
	}

	cmdGuard := NewCommandQuotaGuard(qcfg, engines, WithCommandClock(fc), WithProbeRunner(func(_ context.Context, _ []string) ([]byte, error) {
		return []byte(`{"agy:gemini":0.65}`), nil
	}))
	cg := NewCompositeGuard(qcfg, engines, nil, WithCompositeClock(fc), WithDefaultGuard(cmdGuard))

	// 1. InspectBucketPolicy: explicit WaitOnExhaustion=false overrides top-level true; nil inherits true.
	polNoWait, ok := cg.InspectBucketPolicy("eng-no-wait", "m1")
	if !ok || polNoWait.Bucket != "b:nowait" || polNoWait.WaitOnExhaustion ||
		polNoWait.FallbackEngine != "eng-unlim-bk" || polNoWait.FallbackModel != "m-fallback" ||
		polNoWait.FallbackEffort != "medium" || polNoWait.PricingInputPerM != 3.0 ||
		polNoWait.PricingCachedInputPerM != 0.3 || polNoWait.PricingOutputPerM != 15.0 {
		t.Fatalf("polNoWait = (%+v, %v), want WaitOnExhaustion=false and full metadata", polNoWait, ok)
	}
	polInherit, ok := cg.InspectBucketPolicy("eng-inherit", "m1")
	if !ok || polInherit.Bucket != "b:inherit" || !polInherit.WaitOnExhaustion {
		t.Fatalf("polInherit = (%+v, %v), want WaitOnExhaustion=true (inherited)", polInherit, ok)
	}
	polDefault, ok := cg.InspectBucketPolicy("eng-default", "m1")
	if !ok || polDefault.Bucket != "agy:gemini" || !polDefault.WaitOnExhaustion || polDefault.Mode != "command" {
		t.Fatalf("polDefault = (%+v, %v), want agy:gemini command WaitOnExhaustion=true", polDefault, ok)
	}
	if _, ok := cg.InspectBucketPolicy("unknown-eng", "m1"); ok {
		t.Fatalf("unknown engine InspectBucketPolicy returned ok=true, want false")
	}

	// 2. Record429WithTTL expiry via FakeClock on CompositeGuard (configured + delegated), CommandQuotaGuard, and BudgetRateGuard.
	cg.Record429WithTTL("b:unlim", 30*time.Second)
	cg.Record429WithTTL("   ", 30*time.Second)
	if st, err := cg.CheckBeforeTurn(ctx, "eng-unlim-bk", "m1"); err != nil || !st.Allowed {
		t.Fatalf("unlimited bucket must ignore 429: (%+v, %v)", st, err)
	}

	cg.Record429WithTTL("b:nowait", 45*time.Second)
	st429, err429 := cg.CheckBeforeTurn(ctx, "eng-no-wait", "m1")
	if !errors.Is(err429, ErrQuotaExhausted) || !errors.Is(err429, ErrRateLimitCooldown) || st429.Allowed ||
		st429.ResetAt == nil || !st429.ResetAt.Equal(t0.Add(45*time.Second)) {
		t.Fatalf("CompositeGuard 429 TTL = (%+v, %v), want ResetAt=+45s", st429, err429)
	}
	// Delegated command bucket uses custom TTL too.
	cg.Record429WithTTL("agy:gemini", 25*time.Second)
	stCmd429, errCmd429 := cg.CheckBeforeTurn(ctx, "eng-default", "m1")
	if !errors.Is(errCmd429, ErrRateLimitCooldown) || stCmd429.ResetAt == nil || !stCmd429.ResetAt.Equal(t0.Add(25*time.Second)) {
		t.Fatalf("delegated CommandQuotaGuard 429 TTL = (%+v, %v), want ResetAt=+25s", stCmd429, errCmd429)
	}

	// Advance +25s: agy:gemini clears, b:nowait still cooling.
	fc.Advance(25 * time.Second)
	if stCmdOK, errCmdOK := cg.CheckBeforeTurn(ctx, "eng-default", "m1"); errCmdOK != nil || !stCmdOK.Allowed {
		t.Fatalf("agy:gemini at +25s = (%+v, %v), want Allowed", stCmdOK, errCmdOK)
	}
	if _, errStill := cg.CheckBeforeTurn(ctx, "eng-no-wait", "m1"); !errors.Is(errStill, ErrRateLimitCooldown) {
		t.Fatalf("b:nowait at +25s err = %v, want ErrRateLimitCooldown", errStill)
	}
	// Advance +20s (total +45s): b:nowait clears.
	fc.Advance(20 * time.Second)
	if stOK, errOK := cg.CheckBeforeTurn(ctx, "eng-no-wait", "m1"); errOK != nil || !stOK.Allowed {
		t.Fatalf("b:nowait at +45s = (%+v, %v), want Allowed", stOK, errOK)
	}

	// BudgetRateGuard.Record429WithTTL: explicit TTL and <=0 fallback to CircuitBreaker429S.
	bgClock := config.NewFakeClock(t0)
	bg := NewBudgetRateGuard(config.QuotaConfig{Mode: "budget_rate", CircuitBreaker429S: 90}, engines, bgClock)
	bg.Record429WithTTL("b:nowait", 15*time.Second)
	stBG, errBG := bg.CheckBeforeTurn(ctx, "eng-no-wait", "m1")
	if !errors.Is(errBG, ErrRateLimitCooldown) || stBG.ResetAt == nil || !stBG.ResetAt.Equal(t0.Add(15*time.Second)) {
		t.Fatalf("BudgetRateGuard 429 explicit TTL = (%+v, %v), want +15s", stBG, errBG)
	}
	bgClock.Advance(15 * time.Second)
	if stBG2, errBG2 := bg.CheckBeforeTurn(ctx, "eng-no-wait", "m1"); errBG2 != nil || !stBG2.Allowed {
		t.Fatalf("BudgetRateGuard at +15s = (%+v, %v), want Allowed", stBG2, errBG2)
	}
	bg.Record429WithTTL("b:nowait", 0)
	stBGDef, errBGDef := bg.CheckBeforeTurn(ctx, "eng-no-wait", "m1")
	if !errors.Is(errBGDef, ErrRateLimitCooldown) || stBGDef.ResetAt == nil || !stBGDef.ResetAt.Equal(t0.Add(105*time.Second)) {
		t.Fatalf("BudgetRateGuard 429 default TTL = (%+v, %v), want +90s from t0+15s", stBGDef, errBGDef)
	}

	// 3. BucketTelemetrySnapshot & Snapshot: deterministic sort, 24h cache hit ratio, billing cycle, and JSON tags.
	if err := cg.RecordDetailedUsage(ctx, "b:nowait", DetailedUsage{
		Requests:            1,
		UncachedInputTokens: 300,
		CachedInputTokens:   700,
		OutputTokens:        100,
		EstimatedUSD:        2.5,
	}); err != nil {
		t.Fatalf("RecordDetailedUsage: %v", err)
	}
	tele := cg.BucketTelemetrySnapshot(ctx)
	wantOrder := []string{"agy:gemini", "b:inherit", "b:nowait", "b:unlim"}
	if len(tele) != len(wantOrder) {
		t.Fatalf("telemetry len = %d (%+v), want %d", len(tele), tele, len(wantOrder))
	}
	for i, want := range wantOrder {
		if tele[i].Bucket != want {
			t.Fatalf("tele[%d].Bucket = %q, want %q", i, tele[i].Bucket, want)
		}
	}
	bt := tele[2] // b:nowait
	if math.Abs(bt.CacheHitRatio24h-0.7) > 1e-9 || math.Abs(bt.DailyUsedUSD-2.5) > 1e-9 ||
		math.Abs(bt.Rolling24hUsedUSD-2.5) > 1e-9 || math.Abs(bt.MonthlyUsedUSD-2.5) > 1e-9 {
		t.Fatalf("b:nowait telemetry metrics = %+v", bt)
	}
	if bt.BillingCycleStart == nil || !bt.BillingCycleStart.Equal(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)) ||
		bt.BillingCycleEnd == nil || !bt.BillingCycleEnd.Equal(time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("b:nowait billing cycle = (%v, %v)", bt.BillingCycleStart, bt.BillingCycleEnd)
	}
	rawJSON, err := json.Marshal(bt)
	if err != nil {
		t.Fatalf("json.Marshal(BucketTelemetry): %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(BucketTelemetry): %v", err)
	}
	for _, key := range []string{
		"bucket", "mode", "allowed", "quota_warning", "remaining_ratio",
		"daily_used_usd", "daily_limit_usd", "soft_daily_limit",
		"rolling_24h_used_usd", "rolling_24h_limit_usd",
		"monthly_used_usd", "monthly_limit_usd",
		"billing_cycle_start", "billing_cycle_end", "cache_hit_ratio_24h",
		"fallback_engine", "fallback_model", "fallback_effort",
	} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("BucketTelemetry JSON missing key %q in %s", key, string(rawJSON))
		}
	}
	snap := cg.Snapshot()
	if len(snap) != len(wantOrder) || snap[0].Bucket != "agy:gemini" || snap[2].Bucket != "b:nowait" {
		t.Fatalf("CompositeGuard.Snapshot() = %+v", snap)
	}
}

func TestCompositeGuardFractionalOffsetTimezoneBoundaries(t *testing.T) {
	isolateEnv(t)
	ctx := context.Background()

	// Verify ceilHourUnix directly on exact hour, positive fractional, and negative fractional timestamps.
	exactHour := time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC)
	if got := ceilHourUnix(exactHour); got != exactHour.Unix() {
		t.Fatalf("ceilHourUnix(exact) = %d, want %d", got, exactHour.Unix())
	}
	halfHour := time.Date(2026, 12, 31, 18, 30, 0, 0, time.UTC)
	wantHalfCeil := time.Date(2026, 12, 31, 19, 0, 0, 0, time.UTC).Unix()
	if got := ceilHourUnix(halfHour); got != wantHalfCeil {
		t.Fatalf("ceilHourUnix(18:30Z) = %d, want %d", got, wantHalfCeil)
	}
	quarterHour := time.Date(2026, 12, 31, 18, 15, 0, 0, time.UTC)
	if got := ceilHourUnix(quarterHour); got != wantHalfCeil {
		t.Fatalf("ceilHourUnix(18:15Z) = %d, want %d", got, wantHalfCeil)
	}
	if got := ceilHourUnix(time.Unix(-1800, 0).UTC()); got != 0 {
		t.Fatalf("ceilHourUnix(-1800) = %d, want 0", got)
	}

	// 1. Asia/Kolkata (+05:30) at 23:45 IST on the final day of the billing cycle (2026-12-31 18:15:00Z).
	// dayEnd and cycleEnd are both 2027-01-01 00:00:00 IST == 2026-12-31 18:30:00Z.
	// Spend recorded at 18:15Z lands in hour 18:00Z and must be included in BOTH daily and cycle totals.
	tKolkata := time.Date(2026, 12, 31, 18, 15, 0, 0, time.UTC)
	wantKolkataReset := time.Date(2026, 12, 31, 18, 30, 0, 0, time.UTC)
	fcKolkata := config.NewFakeClock(tKolkata)
	storeKolkata := newFakeUsageStore()
	engines := config.EnginesConfig{
		Engines: map[string]config.EngineSpec{
			"eng-kolkata":   {Command: "cli", QuotaBucket: "b:kolkata"},
			"eng-kathmandu": {Command: "cli", QuotaBucket: "b:kathmandu"},
		},
	}
	qcfg := config.QuotaConfig{
		Mode:               "budget_rate",
		WarnRemainingRatio: 0.30,
		CircuitBreaker429S: 60,
		Buckets: map[string]config.QuotaBucketConfig{
			"b:kolkata": {
				Mode:                "budget_rate",
				DailyCostUSDLimit:   5.0,
				MonthlyCostUSDLimit: 10.0,
				SoftDailyLimit:      true,
				OnSoftDailyLimit:    "fallback",
				WarnRemainingRatio:  0.30,
				BillingCycleDay:     1,
				BillingTimezone:     "Asia/Kolkata",
				FallbackEngine:      "eng-kathmandu",
			},
			"b:kathmandu": {
				Mode:                "budget_rate",
				DailyCostUSDLimit:   4.0,
				MonthlyCostUSDLimit: 8.0,
				SoftDailyLimit:      false,
				WarnRemainingRatio:  0.30,
				BillingCycleDay:     1,
				BillingTimezone:     "Asia/Kathmandu",
			},
		},
	}

	cg := NewCompositeGuard(qcfg, engines, storeKolkata, WithCompositeClock(fcKolkata))
	if err := cg.RecordDetailedUsage(ctx, "b:kolkata", DetailedUsage{
		Requests:            1,
		UncachedInputTokens: 1000,
		EstimatedUSD:        5.0,
	}); err != nil {
		t.Fatalf("RecordDetailedUsage(b:kolkata soft): %v", err)
	}

	tele := cg.BucketTelemetrySnapshot(ctx)
	var kolkataBT *BucketTelemetry
	for i := range tele {
		if tele[i].Bucket == "b:kolkata" {
			kolkataBT = &tele[i]
			break
		}
	}
	if kolkataBT == nil {
		t.Fatalf("missing b:kolkata in telemetry: %+v", tele)
	}
	if math.Abs(kolkataBT.DailyUsedUSD-5.0) > 1e-9 || math.Abs(kolkataBT.MonthlyUsedUSD-5.0) > 1e-9 {
		t.Fatalf("b:kolkata telemetry daily=%.4f monthly=%.4f, want both 5.0", kolkataBT.DailyUsedUSD, kolkataBT.MonthlyUsedUSD)
	}

	stSoft, errSoft := cg.CheckBeforeTurn(ctx, "eng-kolkata", "m1")
	if !errors.Is(errSoft, ErrSoftQuotaFallback) || errors.Is(errSoft, ErrQuotaExhausted) || stSoft.Allowed {
		t.Fatalf("b:kolkata at 23:45 IST soft limit = (%+v, %v), want ErrSoftQuotaFallback", stSoft, errSoft)
	}
	if stSoft.ResetAt == nil || !stSoft.ResetAt.Equal(wantKolkataReset) {
		t.Fatalf("b:kolkata soft ResetAt = %v, want %v", stSoft.ResetAt, wantKolkataReset)
	}

	// Additional $5.0 at 23:45 IST reaches $10.0 monthly hard cycle limit (must also count 18:00Z in cycle).
	if err := cg.RecordDetailedUsage(ctx, "b:kolkata", DetailedUsage{
		Requests:     1,
		EstimatedUSD: 5.0,
	}); err != nil {
		t.Fatalf("RecordDetailedUsage(b:kolkata hard): %v", err)
	}
	stHard, errHard := cg.CheckBeforeTurn(ctx, "eng-kolkata", "m1")
	if !errors.Is(errHard, ErrQuotaExhausted) || errors.Is(errHard, ErrSoftQuotaFallback) || stHard.Allowed {
		t.Fatalf("b:kolkata at 23:45 IST monthly hard limit = (%+v, %v), want ErrQuotaExhausted", stHard, errHard)
	}
	if stHard.ResetAt == nil || !stHard.ResetAt.Equal(wantKolkataReset) {
		t.Fatalf("b:kolkata hard ResetAt = %v, want %v", stHard.ResetAt, wantKolkataReset)
	}

	// 2. Asia/Kathmandu (+05:45) at 23:50 NPT (2026-12-31 18:05:00Z, dayEnd/cycleEnd = 18:15:00Z).
	tKathmandu := time.Date(2026, 12, 31, 18, 5, 0, 0, time.UTC)
	wantKathmanduReset := time.Date(2026, 12, 31, 18, 15, 0, 0, time.UTC)
	fcKath := config.NewFakeClock(tKathmandu)
	cgKath := NewCompositeGuard(qcfg, engines, newFakeUsageStore(), WithCompositeClock(fcKath))
	if err := cgKath.RecordDetailedUsage(ctx, "b:kathmandu", DetailedUsage{
		Requests:     1,
		EstimatedUSD: 4.0,
	}); err != nil {
		t.Fatalf("RecordDetailedUsage(b:kathmandu): %v", err)
	}
	stKath, errKath := cgKath.CheckBeforeTurn(ctx, "eng-kathmandu", "m1")
	if !errors.Is(errKath, ErrQuotaExhausted) || stKath.Allowed || stKath.ResetAt == nil || !stKath.ResetAt.Equal(wantKathmanduReset) {
		t.Fatalf("b:kathmandu at 23:50 NPT = (%+v, %v), want ErrQuotaExhausted ResetAt=%v", stKath, errKath, wantKathmanduReset)
	}
}

type stubCommandGuard struct {
	checkCalls  int
	lastModelID string
	status      Status
	err         error
}

func (s *stubCommandGuard) CheckBeforeTurn(_ context.Context, _, modelID string) (Status, error) {
	s.checkCalls++
	s.lastModelID = modelID
	return s.status, s.err
}

func (s *stubCommandGuard) RecordUsage(string, int64, float64) {}

func (s *stubCommandGuard) Record429(string) {}

func (s *stubCommandGuard) Snapshot() []Status {
	if s.status.Bucket == "" {
		return nil
	}
	return []Status{s.status}
}

func TestCompositeGuardPerBucketCommandModeAndCooldownPrecedence(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	fc := config.NewFakeClock(t0)

	probeLog := filepath.Join(base, "probe-hits.log")
	probeScript := filepath.Join(base, "probe-cmd.sh")
	script := "#!/bin/sh\necho hit >> \"" + probeLog + "\"\nprintf '{\"cmd:explicit\":0.75,\"glob:overlap\":0.02}\\n'\n"
	if err := os.WriteFile(probeScript, []byte(script), 0o700); err != nil {
		t.Fatalf("write probeScript: %v", err)
	}
	probeHits := func() int {
		t.Helper()
		raw, err := os.ReadFile(probeLog)
		if errors.Is(err, os.ErrNotExist) {
			return 0
		}
		if err != nil {
			t.Fatalf("read probeLog: %v", err)
		}
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" {
			return 0
		}
		return len(strings.Split(trimmed, "\n"))
	}

	engines := config.EnginesConfig{
		Engines: map[string]config.EngineSpec{
			"eng-cmd":    {Command: "cli", QuotaBucket: "cmd:explicit"},
			"eng-budget": {Command: "cli", QuotaBucket: "b:unconfigured"},
		},
	}
	qcfg := config.QuotaConfig{
		Mode:               "budget_rate",
		DailyCostUSDLimit:  100.0,
		MinRemainingRatio:  0.05,
		WarnRemainingRatio: 0.30,
		CircuitBreaker429S: 120,
		ProbeCommand:       []string{probeScript},
		ProbeCacheTTLS:     300,
		BucketModelGlobs: map[string][]string{
			"glob:overlap": {"*claude*"},
		},
		Buckets: map[string]config.QuotaBucketConfig{
			"cmd:explicit": {
				Mode: "command",
			},
		},
	}

	// 1. Top-level mode="budget_rate" with per-bucket mode="command" constructs a dedicated
	// command guard, invokes probe_command, and resolves explicit EngineSpec.QuotaBucket
	// rather than overlapping BucketModelGlobs.
	cg := NewCompositeGuard(qcfg, engines, nil, WithCompositeClock(fc))
	st, err := cg.CheckBeforeTurn(ctx, "eng-cmd", "model-claude-sonnet")
	if err != nil || !st.Allowed || st.Bucket != "cmd:explicit" || st.RemainingRatio != 0.75 {
		t.Fatalf("command bucket check = (%+v, %v), want Allowed=true bucket=cmd:explicit ratio=0.75", st, err)
	}
	if hits := probeHits(); hits != 1 {
		t.Fatalf("probeHits after first check = %d, want 1", hits)
	}

	// Telemetry snapshot reflects the command guard's probed ratio.
	findBT := func(bucket string) *BucketTelemetry {
		t.Helper()
		for _, bt := range cg.BucketTelemetrySnapshot(ctx) {
			if bt.Bucket == bucket {
				cp := bt
				return &cp
			}
		}
		return nil
	}
	btCmd := findBT("cmd:explicit")
	if btCmd == nil || btCmd.Mode != "command" || !btCmd.Allowed || btCmd.RemainingRatio != 0.75 {
		t.Fatalf("cmd:explicit telemetry = %+v, want command Allowed=true ratio=0.75", btCmd)
	}

	// InvalidateCache reaches the dedicated command guard even when top-level mode is budget_rate.
	cg.InvalidateCache()
	st2, err2 := cg.CheckBeforeTurn(ctx, "eng-cmd", "model-claude-sonnet")
	if err2 != nil || !st2.Allowed || probeHits() != 2 {
		t.Fatalf("post-InvalidateCache = (%+v, %v, hits=%d), want Allowed with 2 hits", st2, err2, probeHits())
	}

	// 2. Record429WithTTL keyed on explicit EngineSpec.QuotaBucket blocks BEFORE delegating
	// to command guard even when BucketModelGlobs overlaps, with 0 extra probe calls.
	cg.Record429WithTTL("cmd:explicit", 40*time.Second)
	cg.InvalidateCache()
	wantReset := t0.Add(40 * time.Second)
	st429, err429 := cg.CheckBeforeTurn(ctx, "eng-cmd", "model-claude-sonnet")
	if !errors.Is(err429, ErrQuotaExhausted) || !errors.Is(err429, ErrRateLimitCooldown) || st429.Allowed ||
		st429.Bucket != "cmd:explicit" || st429.ResetAt == nil || !st429.ResetAt.Equal(wantReset) {
		t.Fatalf("command bucket 429 check = (%+v, %v), want ErrRateLimitCooldown ResetAt=%v", st429, err429, wantReset)
	}
	if hits := probeHits(); hits != 2 {
		t.Fatalf("probeHits during 429 cooldown = %d, want 2 (0 probes during cooldown)", hits)
	}
	btCooling := findBT("cmd:explicit")
	if btCooling == nil || btCooling.Allowed || !btCooling.QuotaWarning || btCooling.ResetAt == nil || !btCooling.ResetAt.Equal(wantReset) {
		t.Fatalf("cmd:explicit telemetry during 429 = %+v, want Allowed=false ResetAt=%v", btCooling, wantReset)
	}

	// After 40s cooldown expires, probe runs again and succeeds.
	fc.Advance(40 * time.Second)
	stAfter, errAfter := cg.CheckBeforeTurn(ctx, "eng-cmd", "model-claude-sonnet")
	if errAfter != nil || !stAfter.Allowed || stAfter.Bucket != "cmd:explicit" || stAfter.RemainingRatio != 0.75 || probeHits() != 3 {
		t.Fatalf("post-cooldown check = (%+v, %v, hits=%d), want Allowed 0.75 with 3 hits", stAfter, errAfter, probeHits())
	}

	// Unconfigured bucket still uses top-level budget_rate defaultGuard and is unaffected by
	// RecordUsage on the command-mode bucket.
	cg.RecordUsage("cmd:explicit", 500, 999.0)
	stBud, errBud := cg.CheckBeforeTurn(ctx, "eng-budget", "model-other")
	if errBud != nil || !stBud.Allowed || stBud.Bucket != "b:unconfigured" {
		t.Fatalf("unconfigured budget_rate engine = (%+v, %v), want Allowed on b:unconfigured", stBud, errBud)
	}

	// 3. WithDefaultGuard(custom) preserves custom delegation for command-mode buckets while
	// still honoring CompositeGuard's 429 cooldown before delegating.
	stub := &stubCommandGuard{
		status: Status{Allowed: true, Bucket: "cmd:explicit", RemainingRatio: 0.60},
	}
	cgInjected := NewCompositeGuard(qcfg, engines, nil, WithCompositeClock(fc), WithDefaultGuard(stub))
	stInj, errInj := cgInjected.CheckBeforeTurn(ctx, "eng-cmd", "model-claude-sonnet")
	if errInj != nil || !stInj.Allowed || stInj.RemainingRatio != 0.60 || stub.checkCalls != 1 || stub.lastModelID != "model-claude-sonnet" {
		t.Fatalf("injected defaultGuard check = (%+v, %v, calls=%d, model=%q)", stInj, errInj, stub.checkCalls, stub.lastModelID)
	}
	cgInjected.Record429WithTTL("cmd:explicit", 30*time.Second)
	stInj429, errInj429 := cgInjected.CheckBeforeTurn(ctx, "eng-cmd", "model-claude-sonnet")
	if !errors.Is(errInj429, ErrRateLimitCooldown) || stInj429.Allowed || stub.checkCalls != 1 {
		t.Fatalf("injected defaultGuard 429 = (%+v, %v, calls=%d), want ErrRateLimitCooldown with 1 call", stInj429, errInj429, stub.checkCalls)
	}
}
