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
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/procutil"
)

// Sentinel errors returned by quota validation, parsing, and guards.
var (
	ErrInvalidQuotaRatio = errors.New("quota: invalid remaining ratio")
	ErrQuotaExhausted    = errors.New("quota: exhausted")
	ErrQuotaProbeFailed  = errors.New("quota: probe failed")
	ErrRateLimitCooldown = errors.New("quota: upstream 429 cooldown active")
)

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
					ResetTime         string   `json:"reset_time"`
				} `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
	Buckets    map[string]*float64 `json:"buckets"`
	ResetTimes map[string]string   `json:"reset_times"`
}

// BucketSnapshot holds the normalized remaining ratio and optional UTC reset timestamp
// for a single quota bucket.
type BucketSnapshot struct {
	RemainingRatio float64
	ResetAt        *time.Time
}

func parseResetTime(raw string) *time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		u := t.UTC()
		return &u
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		u := t.UTC()
		return &u
	}
	return nil
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func laterTimePtr(a, b *time.Time) *time.Time {
	if a == nil {
		return cloneTimePtr(b)
	}
	if b == nil {
		return cloneTimePtr(a)
	}
	if b.After(*a) {
		return cloneTimePtr(b)
	}
	return cloneTimePtr(a)
}

func earlierTimePtr(a, b *time.Time) *time.Time {
	if a == nil {
		return cloneTimePtr(b)
	}
	if b == nil {
		return cloneTimePtr(a)
	}
	if b.Before(*a) {
		return cloneTimePtr(b)
	}
	return cloneTimePtr(a)
}

func mergeBucketSnapshot(cur, next BucketSnapshot, minRatio float64) BucketSnapshot {
	curExhausted := cur.RemainingRatio <= minRatio
	nextExhausted := next.RemainingRatio <= minRatio
	if curExhausted || nextExhausted {
		rem := cur.RemainingRatio
		if next.RemainingRatio < rem {
			rem = next.RemainingRatio
		}
		var resetAt *time.Time
		switch {
		case curExhausted && nextExhausted:
			resetAt = laterTimePtr(cur.ResetAt, next.ResetAt)
		case curExhausted:
			resetAt = cloneTimePtr(cur.ResetAt)
		default:
			resetAt = cloneTimePtr(next.ResetAt)
		}
		return BucketSnapshot{RemainingRatio: rem, ResetAt: resetAt}
	}
	if next.RemainingRatio < cur.RemainingRatio {
		return BucketSnapshot{RemainingRatio: next.RemainingRatio, ResetAt: cloneTimePtr(next.ResetAt)}
	}
	if cur.RemainingRatio < next.RemainingRatio {
		return BucketSnapshot{RemainingRatio: cur.RemainingRatio, ResetAt: cloneTimePtr(cur.ResetAt)}
	}
	return BucketSnapshot{
		RemainingRatio: cur.RemainingRatio,
		ResetAt:        earlierTimePtr(cur.ResetAt, next.ResetAt),
	}
}

// ParseQuotaProbeDetails parses nested usage JSON (command.data.groups[].buckets[]),
// pre-normalized {"buckets":{...},"reset_times":{...}}, or flat {"<bucket>": <ratio>} JSON,
// returning normalized [0.0, 1.0] remaining ratios and optional UTC reset timestamps.
// Every ratio is checked for NaN/±Inf/<0 and clamped >1.0 -> 1.0. Empty or malformed reset_time
// values are ignored without failing valid ratio parsing.
func ParseQuotaProbeDetails(data []byte, groupMap map[string]string, minRatio float64) (map[string]BucketSnapshot, error) {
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
		out := make(map[string]BucketSnapshot, len(env.Command.Data.Groups))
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
			var groupSnap BucketSnapshot
			for i, b := range g.Buckets {
				if b.RemainingFraction == nil {
					return nil, fmt.Errorf("%w: group %q bucket[%d] (%q) missing remaining_fraction", ErrInvalidQuotaRatio, g.Name, i, b.Window)
				}
				norm, err := normalizeRatioNoThreshold(*b.RemainingFraction)
				if err != nil {
					return nil, fmt.Errorf("group %q window %q: %w", g.Name, b.Window, err)
				}
				winSnap := BucketSnapshot{
					RemainingRatio: norm,
					ResetAt:        parseResetTime(b.ResetTime),
				}
				if i == 0 {
					groupSnap = winSnap
				} else {
					groupSnap = mergeBucketSnapshot(groupSnap, winSnap, minRatio)
				}
			}
			if existing, exists := out[bucketName]; exists {
				out[bucketName] = mergeBucketSnapshot(existing, groupSnap, minRatio)
			} else {
				out[bucketName] = groupSnap
			}
		}
		return out, nil
	}

	// Schema 2: pre-normalized {"buckets": {"bucket": ratio}, "reset_times": {"bucket": rfc3339}}.
	if env.Buckets != nil {
		if len(env.Buckets) == 0 {
			return nil, fmt.Errorf("%w: empty buckets map in probe JSON", ErrInvalidQuotaRatio)
		}
		out := make(map[string]BucketSnapshot, len(env.Buckets))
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
			var resetAt *time.Time
			if rawRT, ok := env.ResetTimes[k]; ok {
				resetAt = parseResetTime(rawRT)
			}
			out[k] = BucketSnapshot{
				RemainingRatio: norm,
				ResetAt:        resetAt,
			}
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
	out := make(map[string]BucketSnapshot, len(flat))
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
		out[k] = BucketSnapshot{RemainingRatio: norm}
	}
	return out, nil
}

// ParseQuotaProbeJSON parses nested usage JSON (command.data.groups[].buckets[].remaining_fraction,
// computing min across all window buckets per group), pre-normalized {"buckets":{...}}, or flat
// {"<bucket>": <ratio>} JSON. Every value is checked for NaN/±Inf/<0 and clamped >1.0 -> 1.0.
// Threshold checks (<= minRatio) are performed per-bucket by CheckBeforeTurn so one exhausted
// bucket never masks healthy isolated buckets.
func ParseQuotaProbeJSON(data []byte, groupMap map[string]string, minRatio float64) (map[string]float64, error) {
	details, err := ParseQuotaProbeDetails(data, groupMap, minRatio)
	if err != nil {
		return nil, err
	}
	out := make(map[string]float64, len(details))
	for k, snap := range details {
		out[k] = snap.RemainingRatio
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

// ProbeAdapter returns normalized [0.0, 1.0] remaining ratios keyed by canonical bucket ID.
type ProbeAdapter interface {
	FetchBuckets(ctx context.Context) (map[string]float64, error)
}

// DetailedProbeAdapter extends ProbeAdapter with optional per-bucket reset timestamps.
type DetailedProbeAdapter interface {
	FetchBucketDetails(ctx context.Context) (map[string]BucketSnapshot, error)
}

// CommandProbeAdapter implements ProbeAdapter and DetailedProbeAdapter by executing a
// probe command via ProbeRunner and parsing its output with ParseQuotaProbeDetails.
type CommandProbeAdapter struct {
	cfg    config.QuotaConfig
	runner ProbeRunner
}

// NewCommandProbeAdapter constructs a CommandProbeAdapter.
func NewCommandProbeAdapter(cfg config.QuotaConfig, runner ProbeRunner) *CommandProbeAdapter {
	a := &CommandProbeAdapter{cfg: cfg}
	if runner != nil {
		a.runner = runner
	} else {
		a.runner = a.defaultRunProbe
	}
	return a
}

// FetchBucketDetails runs the configured probe command and parses bucket ratios and reset timestamps.
func (a *CommandProbeAdapter) FetchBucketDetails(ctx context.Context) (map[string]BucketSnapshot, error) {
	if len(a.cfg.ProbeCommand) == 0 || strings.TrimSpace(a.cfg.ProbeCommand[0]) == "" {
		return nil, fmt.Errorf("%w: missing probe_command", ErrQuotaProbeFailed)
	}
	raw, err := a.runner(ctx, a.cfg.ProbeCommand)
	if err != nil {
		if errors.Is(err, ErrQuotaProbeFailed) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", ErrQuotaProbeFailed, err)
	}
	return ParseQuotaProbeDetails(raw, a.cfg.GroupMap, a.cfg.MinRemainingRatio)
}

// FetchBuckets runs the configured probe command and parses bucket ratios.
func (a *CommandProbeAdapter) FetchBuckets(ctx context.Context) (map[string]float64, error) {
	details, err := a.FetchBucketDetails(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]float64, len(details))
	for k, snap := range details {
		out[k] = snap.RemainingRatio
	}
	return out, nil
}

func (a *CommandProbeAdapter) defaultRunProbe(ctx context.Context, argv []string) ([]byte, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return nil, fmt.Errorf("%w: empty probe command", ErrQuotaProbeFailed)
	}
	timeout := time.Duration(a.cfg.ProbeTimeoutS) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	procutil.ConfigureCmdPGID(cmd, 500*time.Millisecond)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%w: %v: %s", ErrQuotaProbeFailed, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}
