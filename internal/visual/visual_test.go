package visual

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
)

type countingVLM struct {
	calls     atomic.Int32
	lastReq   VLMRequest
	responses []VLMResponse
}

func (c *countingVLM) Inspect(_ context.Context, req VLMRequest) (VLMResponse, error) {
	idx := int(c.calls.Add(1)) - 1
	c.lastReq = req
	if idx < len(c.responses) {
		return c.responses[idx], nil
	}
	return VLMResponse{Verdict: VerdictPass}, nil
}

func makeSolidPNG(t *testing.T, w, h int, base color.NRGBA, diffPixels int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, base)
		}
	}
	changed := 0
	for y := 0; y < h && changed < diffPixels; y++ {
		for x := 0; x < w && changed < diffPixels; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 250, G: 250, B: 250, A: 255})
			changed++
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func makeSolidJPEG(t *testing.T, w, h int, col color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, col)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func openVisualEnv(t *testing.T) (*blobs.Store, *db.Store, *config.FakeClock) {
	t.Helper()
	base := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR"} {
		d := filepath.Join(base, k)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
		t.Setenv(k, d)
	}
	clock := config.NewFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	bs, err := blobs.NewStore(filepath.Join(base, "blobs"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	store, err := db.Open(context.Background(), filepath.Join(base, "db", "core.db"), bs, db.WithClock(clock))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	return bs, store, clock
}

func TestVisualEvidenceTriggerGlobsSkipAndStageB1PNGDiff(t *testing.T) {
	ctx := context.Background()
	bs, store, clock := openVisualEnv(t)
	eval := NewEvaluator(bs, store, clock)
	vlm := &countingVLM{}

	baseSpec := config.VisualCheckSpec{
		Name:              "ui-shell",
		CaptureKind:       "playwright",
		TriggerGlobs:      []string{"web/**"},
		PresentationMode:  "before_after",
		BaselinePolicy:    "base_sha_or_last_green",
		MaxPixelDiffRatio: 0.02,
		OnInfraError:      "block_no_strike",
		VLMSelfInspect:    true,
	}

	// Backend-only diff skips capture & VLM completely.
	skipRes, err := eval.RunChecks(ctx, "base1", "head1", "unit pass", []CheckInput{
		{Spec: baseSpec, ChangedFiles: []string{"internal/db/store.go"}, ReviewerVision: true, Inspector: vlm},
	})
	if err != nil {
		t.Fatalf("skip RunChecks: %v", err)
	}
	if skipRes.Manifest.Checks[0].Status != StatusSkipped ||
		skipRes.Manifest.Checks[0].SkipReason != "not_applicable" ||
		skipRes.Manifest.Checks[0].PresentationMode != "gate_summary_only" {
		t.Fatalf("unexpected skip check: %+v", skipRes.Manifest.Checks[0])
	}
	if vlm.calls.Load() != 0 {
		t.Fatalf("expected 0 VLM calls on trigger_globs skip, got %d", vlm.calls.Load())
	}

	baseColor := color.NRGBA{R: 20, G: 30, B: 40, A: 255}
	beforePNG := makeSolidPNG(t, 100, 100, baseColor, 0)
	afterSame := makeSolidPNG(t, 100, 100, baseColor, 0)
	after1Pct := makeSolidPNG(t, 100, 100, baseColor, 100) // 100 / 10000 = 0.01
	after5Pct := makeSolidPNG(t, 100, 100, baseColor, 500) // 0.05
	after12 := makeSolidPNG(t, 100, 100, baseColor, 120)   // 0.012
	beforeJPG := makeSolidJPEG(t, 100, 100, baseColor)
	afterJPG := makeSolidJPEG(t, 100, 100, color.NRGBA{R: 200, G: 30, B: 40, A: 255})

	// (1) 0% diff across ALL matched viewports -> fails Stage B1 (0 VLM calls).
	zeroRes, err := eval.RunChecks(ctx, "b", "h", "", []CheckInput{{
		Spec:           baseSpec,
		ChangedFiles:   []string{"web/app.css"},
		Captures:       []CaptureInput{{Viewport: "1280x800", BeforeBytes: beforePNG, AfterBytes: afterSame}},
		ReviewerVision: true,
		Inspector:      vlm,
	}})
	if err != nil {
		t.Fatalf("zero diff RunChecks: %v", err)
	}
	if zeroRes.OverallStatus != StatusFailed || vlm.calls.Load() != 0 {
		t.Fatalf("expected fail & 0 VLM calls on all-zero diff, got status=%s vlm=%d", zeroRes.OverallStatus, vlm.calls.Load())
	}

	// (1b) 2-viewport responsive edit: 1280x800 is 0.0, 412x915 is 0.012 <= 0.02 -> PASSES.
	multiRes, err := eval.RunChecks(ctx, "b", "h", "", []CheckInput{{
		Spec:         baseSpec,
		ChangedFiles: []string{"web/app.css"},
		Captures: []CaptureInput{
			{Viewport: "1280x800", BeforeBytes: beforePNG, AfterBytes: afterSame},
			{Viewport: "412x915", BeforeBytes: beforePNG, AfterBytes: after12},
		},
		ReviewerVision: false,
	}})
	if err != nil {
		t.Fatalf("multi-viewport RunChecks: %v", err)
	}
	if multiRes.OverallStatus != StatusPassed {
		t.Fatalf("expected multi-viewport responsive edit to PASS, got %s", multiRes.OverallStatus)
	}

	// (2) 0.01 <= 0.02 passes, diff_blob stored in CAS (bare 64-hex in EvidenceBlobHashes, sha256: prefix in manifest).
	passRes, err := eval.RunChecks(ctx, "b", "h", "", []CheckInput{{
		Spec:         baseSpec,
		ChangedFiles: []string{"web/app.js"},
		Captures:     []CaptureInput{{Viewport: "1280x800", BeforeBytes: beforePNG, AfterBytes: after1Pct}},
	}})
	if err != nil {
		t.Fatalf("1pct diff RunChecks: %v", err)
	}
	if passRes.OverallStatus != StatusPassed || passRes.Manifest.Checks[0].Captures[0].PixelDiffRatio != 0.01 {
		t.Fatalf("expected pass with ratio 0.01, got status=%s ratio=%v", passRes.OverallStatus, passRes.Manifest.Checks[0].Captures[0].PixelDiffRatio)
	}
	diffURI := passRes.Manifest.Checks[0].Captures[0].DiffBlob
	if len(diffURI) != 71 || diffURI[:7] != "sha256:" {
		t.Fatalf("expected manifest diff_blob sha256:<64hex>, got %q", diffURI)
	}
	if !blobs.IsBareSHA256Hex(passRes.ManifestSHA256) {
		t.Fatalf("expected bare 64-hex ManifestSHA256, got %q", passRes.ManifestSHA256)
	}
	for _, h := range passRes.EvidenceBlobHashes {
		if !blobs.IsBareSHA256Hex(h) {
			t.Fatalf("expected bare 64-hex in EvidenceBlobHashes, got %q", h)
		}
	}

	// (3) 0.05 > 0.02 fails (also test JPEG decode path).
	failRes, err := eval.RunChecks(ctx, "b", "h", "", []CheckInput{{
		Spec:           baseSpec,
		ChangedFiles:   []string{"web/app.js"},
		Captures:       []CaptureInput{{Viewport: "1280x800", BeforeBytes: beforePNG, AfterBytes: after5Pct}},
		ReviewerVision: true,
		Inspector:      vlm,
	}})
	if err != nil {
		t.Fatalf("5pct diff RunChecks: %v", err)
	}
	if failRes.OverallStatus != StatusFailed || vlm.calls.Load() != 0 {
		t.Fatalf("expected fail & 0 VLM calls on 0.05 > 0.02, got %s vlm=%d", failRes.OverallStatus, vlm.calls.Load())
	}

	jpgRes, err := eval.RunChecks(ctx, "b", "h", "", []CheckInput{{
		Spec:         baseSpec,
		ChangedFiles: []string{"web/app.js"},
		Captures:     []CaptureInput{{Viewport: "1280x800", BeforeBytes: beforeJPG, AfterBytes: afterJPG}},
	}})
	if err != nil {
		t.Fatalf("jpeg diff RunChecks: %v", err)
	}
	if jpgRes.Manifest.Checks[0].Captures[0].PixelDiffRatio <= 0.9 {
		t.Fatalf("expected large JPEG diff ratio, got %v", jpgRes.Manifest.Checks[0].Captures[0].PixelDiffRatio)
	}

	// (4) Missing before_blob sets baseline_status == "new_surface" and passes.
	newRes, err := eval.RunChecks(ctx, "b", "h", "", []CheckInput{{
		Spec:         baseSpec,
		ChangedFiles: []string{"web/new.html"},
		Captures:     []CaptureInput{{Viewport: "1280x800", AfterBytes: after1Pct}},
	}})
	if err != nil {
		t.Fatalf("new_surface RunChecks: %v", err)
	}
	if newRes.OverallStatus != StatusPassed || newRes.Manifest.Checks[0].BaselineStatus != BaselineNewSurface {
		t.Fatalf("expected new_surface pass, got status=%s baseline=%s", newRes.OverallStatus, newRes.Manifest.Checks[0].BaselineStatus)
	}
}

func TestVisualStageB1B2ShortCircuitsAnomalyPriorityOrderDownscaleAndNoVision(t *testing.T) {
	ctx := context.Background()
	bs, store, clock := openVisualEnv(t)
	eval := NewEvaluator(bs, store, clock)
	vlm := &countingVLM{}

	spec := config.VisualCheckSpec{
		Name:              "b2-suite",
		CaptureKind:       "playwright",
		TriggerGlobs:      []string{"web/**"},
		PresentationMode:  "before_after",
		BaselinePolicy:    "base_sha_or_last_green",
		MaxPixelDiffRatio: 0.02,
		OnInfraError:      "block_no_strike",
		DOMInvariants: config.DOMInvariantsSpec{
			NoHorizontalOverflow: true,
			MinTouchTargetPx:     40,
			MinInlineControlPx:   30,
			CheckClippedZeroSize: true,
			OSKNoOcclusion:       true,
			MinWCAGContrast:      4.5,
		},
		VLMSelfInspect:    true,
		MaxVLMImages:      6,
		VLMMaxDimensionPx: 1280,
	}

	baseColor := color.NRGBA{R: 10, G: 20, B: 30, A: 255}
	beforePNG := makeSolidPNG(t, 100, 100, baseColor, 0)
	afterPass := makeSolidPNG(t, 100, 100, baseColor, 100) // 0.01
	afterB1Fail := makeSolidPNG(t, 100, 100, baseColor, 900)
	gap4 := 4.0
	gap8 := 8.0

	b2Cases := []struct {
		name     string
		metrics  DOMMetrics
		wantCode string
	}{
		{
			name:     "horizontal overflow",
			metrics:  DOMMetrics{ViewportW: 412, ViewportH: 915, ScrollW: 440},
			wantCode: "horizontal_overflow",
		},
		{
			name: "primary control < 40px",
			metrics: DOMMetrics{
				ViewportW: 412, ViewportH: 915, ScrollW: 412,
				Elements: []DOMElement{{Selector: "#btn", Kind: "primary_control", Rect: DOMRect{W: 38, H: 44}}},
			},
			wantCode: "touch_target_too_small",
		},
		{
			name: "inline control < 24px",
			metrics: DOMMetrics{
				ViewportW: 412, ViewportH: 915, ScrollW: 412,
				Elements: []DOMElement{{Selector: ".chip", Kind: "inline_control", Rect: DOMRect{W: 40, H: 22}, NeighborGapPx: &gap8}},
			},
			wantCode: "inline_control_too_small",
		},
		{
			name: "inline control 30px neighbor_gap 4 < 6",
			metrics: DOMMetrics{
				ViewportW: 412, ViewportH: 915, ScrollW: 412,
				Elements: []DOMElement{{Selector: ".chip", Kind: "inline_control", Rect: DOMRect{W: 30, H: 30}, NeighborGapPx: &gap4}},
			},
			wantCode: "inline_control_neighbor_gap",
		},
		{
			name: "zero size",
			metrics: DOMMetrics{
				ViewportW: 412, ViewportH: 915, ScrollW: 412,
				Elements: []DOMElement{{Selector: ".ghost", Kind: "text", Rect: DOMRect{W: 0, H: 20}}},
			},
			wantCode: "zero_size",
		},
		{
			name: "clipped",
			metrics: DOMMetrics{
				ViewportW: 412, ViewportH: 915, ScrollW: 412,
				Elements: []DOMElement{{Selector: ".cut", Kind: "text", Rect: DOMRect{W: 50, H: 20}, Clipped: true}},
			},
			wantCode: "clipped",
		},
		{
			name: "osk occlusion",
			metrics: DOMMetrics{
				ViewportW: 412, ViewportH: 915, ScrollW: 412,
				OSKRect:  &DOMRect{X: 0, Y: 500, W: 412, H: 415},
				Elements: []DOMElement{{Selector: "#composer", Kind: "focused_input", Rect: DOMRect{X: 10, Y: 480, W: 300, H: 48}}},
			},
			wantCode: "osk_occlusion",
		},
		{
			name: "text contrast < 4.5",
			metrics: DOMMetrics{
				ViewportW: 412, ViewportH: 915, ScrollW: 412,
				Elements: []DOMElement{{Selector: ".dim", Kind: "text", Rect: DOMRect{W: 100, H: 20}, FGHEX: "#666666", BGHEX: "#222222"}},
			},
			wantCode: "wcag_contrast",
		},
		{
			name: "border contrast < 3.0",
			metrics: DOMMetrics{
				ViewportW: 412, ViewportH: 915, ScrollW: 412,
				Elements: []DOMElement{{Selector: ".box", Kind: "border", Rect: DOMRect{W: 100, H: 40}, FGHEX: "#4a5350", BGHEX: "#1e2427"}},
			},
			wantCode: "wcag_contrast_border",
		},
	}

	for _, tc := range b2Cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := eval.RunChecks(ctx, "b", "h", "", []CheckInput{{
				Spec:           spec,
				ChangedFiles:   []string{"web/app.css"},
				Captures:       []CaptureInput{{Viewport: "412x915", BeforeBytes: beforePNG, AfterBytes: afterPass, DOMMetrics: &tc.metrics}},
				ReviewerVision: true,
				Inspector:      vlm,
			}})
			if err != nil {
				t.Fatalf("RunChecks: %v", err)
			}
			if res.OverallStatus != StatusFailed {
				t.Fatalf("expected failed status, got %s", res.OverallStatus)
			}
			found := false
			for _, v := range res.Manifest.Checks[0].DOMInvariantViolations {
				if v.Code == tc.wantCode {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected violation %q, got %+v", tc.wantCode, res.Manifest.Checks[0].DOMInvariantViolations)
			}
			if vlm.calls.Load() != 0 {
				t.Fatalf("Stage B2 failure must short-circuit VLM (0 calls), got %d", vlm.calls.Load())
			}
		})
	}

	// Verify border contrast 3.18 (#75857d on #232a2d) PASSES without false positive.
	borderOK := CheckDOMInvariants("1280x800", DOMMetrics{
		ViewportW: 1280, ViewportH: 800, ScrollW: 1280,
		Elements: []DOMElement{{Selector: ".ctrl", Kind: "border", Rect: DOMRect{W: 100, H: 40}, FGHEX: "#75857d", BGHEX: "#232a2d"}},
	}, spec.DOMInvariants)
	if len(borderOK) != 0 {
		t.Fatalf("expected border contrast >= 3.0 to pass, got %+v", borderOK)
	}

	// Failing B1 (0.09 > 0.02) + passing B2 -> vlmCalls == 0.
	b1FailRes, err := eval.RunChecks(ctx, "b", "h", "", []CheckInput{{
		Spec:           spec,
		ChangedFiles:   []string{"web/app.css"},
		Captures:       []CaptureInput{{Viewport: "1280x800", BeforeBytes: beforePNG, AfterBytes: afterB1Fail}},
		ReviewerVision: true,
		Inspector:      vlm,
	}})
	if err != nil {
		t.Fatalf("b1 fail RunChecks: %v", err)
	}
	if b1FailRes.OverallStatus != StatusFailed || vlm.calls.Load() != 0 {
		t.Fatalf("expected B1 fail with 0 VLM calls, got %s calls=%d", b1FailRes.OverallStatus, vlm.calls.Load())
	}

	// Passing B1 + B2 with reviewer.vision == false -> vlm_skipped_no_vision, 0 VLM calls.
	noVisRes, err := eval.RunChecks(ctx, "b", "h", "", []CheckInput{{
		Spec:           spec,
		ChangedFiles:   []string{"web/app.css"},
		Captures:       []CaptureInput{{Viewport: "1280x800", BeforeBytes: beforePNG, AfterBytes: afterPass}},
		ReviewerVision: false,
		Inspector:      vlm,
	}})
	if err != nil {
		t.Fatalf("no vision RunChecks: %v", err)
	}
	if noVisRes.Manifest.Checks[0].VLMSelfInspection == nil ||
		noVisRes.Manifest.Checks[0].VLMSelfInspection.Verdict != VerdictSkippedNoVision ||
		vlm.calls.Load() != 0 {
		t.Fatalf("expected vlm_skipped_no_vision & 0 calls, got %+v calls=%d", noVisRes.Manifest.Checks[0].VLMSelfInspection, vlm.calls.Load())
	}

	// Anomaly-priority selection (max_vlm_images=6) over 10 captures + exact downscale (2400x1600 -> 1280x853, 640x480 unchanged).
	scores := []float64{0.001, 0.002, 0.003, 0.004, 0.019, 0.018, 0.017, 0.016, 0.015, 0.014}
	bigAfter := makeSolidPNG(t, 2400, 1600, baseColor, 0)
	smallAfter := makeSolidPNG(t, 640, 480, baseColor, 0)
	caps := make([]CaptureInput, 10)
	for i := 0; i < 10; i++ {
		imgBytes := smallAfter
		vp := "640x480"
		if i%2 == 0 {
			imgBytes = bigAfter
			vp = "2400x1600"
		}
		caps[i] = CaptureInput{
			Viewport:     vp,
			AfterBytes:   imgBytes,
			AnomalyScore: scores[i],
		}
	}
	specNew := spec
	specNew.BaselinePolicy = "none"
	priRes, err := eval.RunChecks(ctx, "b", "h", "", []CheckInput{{
		Spec:           specNew,
		ChangedFiles:   []string{"web/gallery.html"},
		Captures:       caps,
		ReviewerVision: true,
		Inspector:      vlm,
	}})
	if err != nil {
		t.Fatalf("priority RunChecks: %v", err)
	}
	if vlm.calls.Load() != 1 || priRes.OverallStatus != StatusPassed {
		t.Fatalf("expected 1 VLM call & pass, got calls=%d status=%s", vlm.calls.Load(), priRes.OverallStatus)
	}
	gotIndices := make([]int, len(vlm.lastReq.Images))
	for i, im := range vlm.lastReq.Images {
		gotIndices[i] = im.Index
		if im.Viewport == "2400x1600" {
			if im.Width != 1280 || (im.Height < 852 || im.Height > 854) {
				t.Fatalf("expected 2400x1600 downscaled to 1280x853 (±1), got %dx%d", im.Width, im.Height)
			}
		} else {
			if im.Width != 640 || im.Height != 480 {
				t.Fatalf("expected 640x480 unscaled (no upscale), got %dx%d", im.Width, im.Height)
			}
		}
	}
	wantIndices := []int{4, 5, 6, 7, 8, 9}
	if !slices.Equal(gotIndices, wantIndices) {
		t.Fatalf("selected indices = %v, want %v", gotIndices, wantIndices)
	}
}

func TestVisualCorruptedPNGDimensionMismatchMultiCheckAndVLM2RoundAutoReturn(t *testing.T) {
	ctx := context.Background()
	bs, store, clock := openVisualEnv(t)
	eval := NewEvaluator(bs, store, clock)
	now := clock.Now().Unix()

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(id, title, source, worktree_path, engine_id, model_id, behavior_profile_id, attention_state, updated_at)
		VALUES ('vs1', 'vis', 'web', '/tmp/w', 'e', 'm', 'p', 'running', ?);`, now); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO checkpoints(session_id, turn_seq, user_prompt_raw, created_at)
		VALUES ('vs1', 1, 'check ui', ?);`, now); err != nil {
		t.Fatalf("seed checkpoint: %v", err)
	}

	vlm := &countingVLM{}
	specBlock := config.VisualCheckSpec{
		Name:              "corrupt-block",
		CaptureKind:       "playwright",
		TriggerGlobs:      []string{"web/**"},
		PresentationMode:  "before_after",
		BaselinePolicy:    "base_sha_or_last_green",
		MaxPixelDiffRatio: 0.02,
		OnInfraError:      "block_no_strike",
		VLMSelfInspect:    true,
	}

	// 0-byte & truncated PNG under block_no_strike -> infra_error, 0 strikes, 0 VLM calls.
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"zero-byte", nil},
		{"truncated", []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01}},
	} {
		if tc.data == nil {
			res, err := eval.RunChecks(ctx, "b", "h", "", []CheckInput{{
				Spec:           specBlock,
				ChangedFiles:   []string{"web/x.css"},
				Captures:       []CaptureInput{{Viewport: "1280x800", AfterBytes: []byte{}}},
				ReviewerVision: true,
				Inspector:      vlm,
			}})
			if err != nil {
				t.Fatalf("%s error: %v", tc.name, err)
			}
			if res.OverallStatus != StatusInfraError || res.StrikeIncrement != 0 || vlm.calls.Load() != 0 {
				t.Fatalf("%s expected infra_error/0 strikes/0 VLM, got %+v vlm=%d", tc.name, res, vlm.calls.Load())
			}
			continue
		}
		res, err := eval.RunChecks(ctx, "b", "h", "", []CheckInput{{
			Spec:           specBlock,
			ChangedFiles:   []string{"web/x.css"},
			Captures:       []CaptureInput{{Viewport: "1280x800", AfterBytes: tc.data}},
			ReviewerVision: true,
			Inspector:      vlm,
		}})
		if err != nil {
			t.Fatalf("%s error: %v", tc.name, err)
		}
		if res.OverallStatus != StatusInfraError || res.StrikeIncrement != 0 || vlm.calls.Load() != 0 {
			t.Fatalf("%s expected infra_error/0 strikes/0 VLM, got %+v vlm=%d", tc.name, res, vlm.calls.Load())
		}
	}

	// fail_with_strike increments StrikeIncrement == 1.
	specStrike := specBlock
	specStrike.OnInfraError = "fail_with_strike"
	strikeRes, err := eval.RunChecks(ctx, "b", "h", "", []CheckInput{{
		Spec:           specStrike,
		ChangedFiles:   []string{"web/x.css"},
		Captures:       []CaptureInput{{Viewport: "1280x800", AfterBytes: []byte("not-a-png")}},
		ReviewerVision: true,
		Inspector:      vlm,
	}})
	if err != nil {
		t.Fatalf("fail_with_strike error: %v", err)
	}
	if strikeRes.OverallStatus != StatusInfraError || strikeRes.StrikeIncrement != 1 || vlm.calls.Load() != 0 {
		t.Fatalf("expected infra_error with StrikeIncrement=1, got %+v", strikeRes)
	}

	// Dimension mismatch: 1280x800 vs 1280x900 -> pixel_diff_ratio == 1.0, Stage B1 fails, 0 VLM calls.
	baseColor := color.NRGBA{R: 30, G: 40, B: 50, A: 255}
	before1280 := makeSolidPNG(t, 1280, 800, baseColor, 0)
	after900 := makeSolidPNG(t, 1280, 900, baseColor, 0)
	dimRes, err := eval.RunChecks(ctx, "b", "h", "", []CheckInput{{
		Spec:           specBlock,
		ChangedFiles:   []string{"web/x.css"},
		Captures:       []CaptureInput{{Viewport: "1280x800", BeforeBytes: before1280, AfterBytes: after900}},
		ReviewerVision: true,
		Inspector:      vlm,
	}})
	if err != nil {
		t.Fatalf("dim mismatch error: %v", err)
	}
	if dimRes.OverallStatus != StatusFailed || dimRes.Manifest.Checks[0].Captures[0].PixelDiffRatio != 1.0 || vlm.calls.Load() != 0 {
		t.Fatalf("expected dim mismatch ratio=1.0 fail & 0 VLM, got %+v vlm=%d", dimRes.Manifest.Checks[0].Captures[0], vlm.calls.Load())
	}

	// Multi-check unified EvidenceManifestV2 (playwright pass + android_avd B2 fail).
	smallBefore := makeSolidPNG(t, 100, 100, baseColor, 0)
	smallAfter := makeSolidPNG(t, 100, 100, baseColor, 100)
	avdSpec := config.VisualCheckSpec{
		Name:              "android-check",
		CaptureKind:       "android_avd",
		TriggerGlobs:      []string{"app/**"},
		PresentationMode:  "before_after",
		BaselinePolicy:    "base_sha_or_last_green",
		MaxPixelDiffRatio: 0.02,
		DOMInvariants:     config.DOMInvariantsSpec{NoHorizontalOverflow: true},
	}
	pwSpec := config.VisualCheckSpec{
		Name:              "pw-check",
		CaptureKind:       "playwright",
		TriggerGlobs:      []string{"web/**"},
		PresentationMode:  "before_after",
		BaselinePolicy:    "base_sha_or_last_green",
		MaxPixelDiffRatio: 0.02,
	}
	mcRes, err := eval.RunChecks(ctx, "base-sha", "head-sha", "unit ok", []CheckInput{
		{Spec: pwSpec, ChangedFiles: []string{"web/a.css", "app/ui.xml"}, Captures: []CaptureInput{{Viewport: "1280x800", BeforeBytes: smallBefore, AfterBytes: smallAfter}}},
		{Spec: avdSpec, ChangedFiles: []string{"web/a.css", "app/ui.xml"}, Captures: []CaptureInput{{Viewport: "412x915", BeforeBytes: smallBefore, AfterBytes: smallAfter, DOMMetrics: &DOMMetrics{ViewportW: 412, ViewportH: 915, ScrollW: 500}}}},
	})
	if err != nil {
		t.Fatalf("multi-check error: %v", err)
	}
	if mcRes.Manifest.SchemaVersion != 2 || len(mcRes.Manifest.Checks) != 2 {
		t.Fatalf("expected schema v2 with 2 checks, got v=%d len=%d", mcRes.Manifest.SchemaVersion, len(mcRes.Manifest.Checks))
	}
	if err := eval.PersistCheckpointEvidence(ctx, "vs1", 1, mcRes); err != nil {
		t.Fatalf("PersistCheckpointEvidence: %v", err)
	}
	var gotManifest, gotHashes string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT visual_manifest_sha256, evidence_blob_hashes_json FROM checkpoints WHERE session_id = 'vs1' AND turn_seq = 1;`,
	).Scan(&gotManifest, &gotHashes); err != nil {
		t.Fatalf("query persisted manifest: %v", err)
	}
	if !blobs.IsBareSHA256Hex(gotManifest) || gotManifest != mcRes.ManifestSHA256 {
		t.Fatalf("visual_manifest_sha256 = %q, want bare %q", gotManifest, mcRes.ManifestSHA256)
	}
	var persistedList []string
	if err := json.Unmarshal([]byte(gotHashes), &persistedList); err != nil {
		t.Fatalf("decode evidence_blob_hashes_json: %v", err)
	}
	for _, h := range persistedList {
		if !blobs.IsBareSHA256Hex(h) {
			t.Fatalf("expected bare 64-hex in DB evidence_blob_hashes_json, got %q", h)
		}
	}

	// Stage B3 VLM fail 2-round auto-return: 0 Tier 1 rows in outbox_notifications -> blocked.
	failVLM := &countingVLM{responses: []VLMResponse{
		{Verdict: VerdictFail, Findings: []string{"overlap round 0"}},
		{Verdict: VerdictFail, Findings: []string{"overlap round 1"}},
		{Verdict: VerdictFail, Findings: []string{"overlap round 2"}},
	}}
	var returnRounds []int
	loopRes, err := eval.RunChecks(ctx, "b", "h", "", []CheckInput{{
		Spec:           specBlock,
		ChangedFiles:   []string{"web/x.css"},
		Captures:       []CaptureInput{{Viewport: "1280x800", BeforeBytes: smallBefore, AfterBytes: smallAfter}},
		ReviewerVision: true,
		Inspector:      failVLM,
		AutoReturnFn: func(_ context.Context, round int, _ []string) ([]CaptureInput, error) {
			returnRounds = append(returnRounds, round)
			return nil, nil
		},
	}})
	if err != nil {
		t.Fatalf("VLM retry loop error: %v", err)
	}
	if !slices.Equal(returnRounds, []int{1, 2}) || !loopRes.Blocked || loopRes.AutoReturnRounds != 2 || failVLM.calls.Load() != 3 {
		t.Fatalf("unexpected 2-round auto-return: rounds=%v blocked=%v autoRounds=%d calls=%d", returnRounds, loopRes.Blocked, loopRes.AutoReturnRounds, failVLM.calls.Load())
	}
	var tier1Count int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM outbox_notifications WHERE tier = 1;`).Scan(&tier1Count); err != nil {
		t.Fatalf("query outbox_notifications: %v", err)
	}
	if tier1Count != 0 {
		t.Fatalf("expected 0 Tier 1 notifications during VLM auto-return, got %d", tier1Count)
	}
}

func TestVisualVLMResolvedFindingsPreservedAcrossAutoReturnRounds(t *testing.T) {
	ctx := context.Background()
	bs, store, clock := openVisualEnv(t)
	eval := NewEvaluator(bs, store, clock)

	spec := config.VisualCheckSpec{
		Name:              "ui-vlm-resolved",
		CaptureKind:       "playwright",
		TriggerGlobs:      []string{"web/**"},
		PresentationMode:  "before_after",
		BaselinePolicy:    "base_sha_or_last_green",
		MaxPixelDiffRatio: 0.02,
		OnInfraError:      "block_no_strike",
		VLMSelfInspect:    true,
	}

	baseColor := color.NRGBA{R: 30, G: 40, B: 50, A: 255}
	beforePNG := makeSolidPNG(t, 100, 100, baseColor, 0)
	afterPNG := makeSolidPNG(t, 100, 100, baseColor, 100) // 0.01 <= 0.02

	readManifestFromCAS := func(t *testing.T, manifestSHA string) (EvidenceManifestV2, []byte) {
		t.Helper()
		if !blobs.IsBareSHA256Hex(manifestSHA) {
			t.Fatalf("expected bare 64-hex ManifestSHA256, got %q", manifestSHA)
		}
		var relPath, compression string
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT storage_rel_path, compression FROM attachments WHERE sha256 = ?;`, manifestSHA,
		).Scan(&relPath, &compression); err != nil {
			t.Fatalf("query manifest attachment %s: %v", manifestSHA, err)
		}
		raw, err := bs.Get(relPath, compression)
		if err != nil {
			t.Fatalf("bs.Get manifest %s: %v", manifestSHA, err)
		}
		var decoded EvidenceManifestV2
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal persisted EvidenceManifestV2: %v", err)
		}
		return decoded, raw
	}

	// Case 1: Round 0 fails with finding, Round 1 passes -> VerdictPass, len(Findings)==0, ResolvedFindings preserved in CAS.
	passVLM := &countingVLM{responses: []VLMResponse{
		{Verdict: VerdictFail, Findings: []string{"clipped header button on 412x915"}},
		{Verdict: VerdictPass},
	}}
	var passReturnRounds []int
	passRes, err := eval.RunChecks(ctx, "base-pass", "head-pass", "unit ok", []CheckInput{{
		Spec:           spec,
		ChangedFiles:   []string{"web/header.css"},
		Captures:       []CaptureInput{{Viewport: "412x915", BeforeBytes: beforePNG, AfterBytes: afterPNG}},
		ReviewerVision: true,
		Inspector:      passVLM,
		AutoReturnFn: func(_ context.Context, round int, _ []string) ([]CaptureInput, error) {
			passReturnRounds = append(passReturnRounds, round)
			return nil, nil
		},
	}})
	if err != nil {
		t.Fatalf("pass-after-fix RunChecks: %v", err)
	}
	if passRes.OverallStatus != StatusPassed || passRes.AutoReturnRounds != 1 || passVLM.calls.Load() != 2 || !slices.Equal(passReturnRounds, []int{1}) {
		t.Fatalf("unexpected pass-after-fix result: status=%s autoRounds=%d calls=%d returnRounds=%v",
			passRes.OverallStatus, passRes.AutoReturnRounds, passVLM.calls.Load(), passReturnRounds)
	}

	persistedPass, _ := readManifestFromCAS(t, passRes.ManifestSHA256)
	if len(persistedPass.Checks) != 1 || persistedPass.Checks[0].VLMSelfInspection == nil {
		t.Fatalf("expected 1 check with VLMSelfInspection in persisted CAS manifest, got %+v", persistedPass.Checks)
	}
	gotPassVLM := persistedPass.Checks[0].VLMSelfInspection
	wantPassResolved := []string{"clipped header button on 412x915"}
	if gotPassVLM.Verdict != VerdictPass {
		t.Fatalf("persisted Verdict = %q, want %q", gotPassVLM.Verdict, VerdictPass)
	}
	if len(gotPassVLM.Findings) != 0 {
		t.Fatalf("persisted Findings = %v, want len 0", gotPassVLM.Findings)
	}
	if !slices.Equal(gotPassVLM.ResolvedFindings, wantPassResolved) {
		t.Fatalf("persisted ResolvedFindings = %v, want %v", gotPassVLM.ResolvedFindings, wantPassResolved)
	}

	// Case 2: Final round fails -> ResolvedFindings retains only earlier-round findings absent from final Findings (deduped, non-empty).
	failVLM := &countingVLM{responses: []VLMResponse{
		{Verdict: VerdictFail, Findings: []string{"clipped header button on 412x915", "", "  ", "low contrast footer badge", "clipped header button on 412x915"}},
		{Verdict: VerdictFail, Findings: []string{"low contrast footer badge", "misaligned modal action row"}},
		{Verdict: VerdictFail, Findings: []string{"misaligned modal action row"}},
	}}
	failRes, err := eval.RunChecks(ctx, "base-fail", "head-fail", "unit ok", []CheckInput{{
		Spec:           spec,
		ChangedFiles:   []string{"web/header.css"},
		Captures:       []CaptureInput{{Viewport: "412x915", BeforeBytes: beforePNG, AfterBytes: afterPNG}},
		ReviewerVision: true,
		Inspector:      failVLM,
		AutoReturnFn: func(_ context.Context, _ int, _ []string) ([]CaptureInput, error) {
			return nil, nil
		},
	}})
	if err != nil {
		t.Fatalf("fail-with-partial-resolution RunChecks: %v", err)
	}
	if failRes.OverallStatus != StatusFailed || !failRes.Blocked || failRes.AutoReturnRounds != 2 || failVLM.calls.Load() != 3 {
		t.Fatalf("unexpected fail result: status=%s blocked=%v autoRounds=%d calls=%d",
			failRes.OverallStatus, failRes.Blocked, failRes.AutoReturnRounds, failVLM.calls.Load())
	}
	persistedFail, _ := readManifestFromCAS(t, failRes.ManifestSHA256)
	gotFailVLM := persistedFail.Checks[0].VLMSelfInspection
	wantFailFindings := []string{"misaligned modal action row"}
	wantFailResolved := []string{"clipped header button on 412x915", "low contrast footer badge"}
	if gotFailVLM.Verdict != VerdictFail {
		t.Fatalf("persisted fail Verdict = %q, want %q", gotFailVLM.Verdict, VerdictFail)
	}
	if !slices.Equal(gotFailVLM.Findings, wantFailFindings) {
		t.Fatalf("persisted fail Findings = %v, want %v", gotFailVLM.Findings, wantFailFindings)
	}
	if !slices.Equal(gotFailVLM.ResolvedFindings, wantFailResolved) {
		t.Fatalf("persisted fail ResolvedFindings = %v, want %v", gotFailVLM.ResolvedFindings, wantFailResolved)
	}

	// Case 3: Immediate Round 0 pass -> Findings empty, ResolvedFindings omitted from JSON.
	cleanVLM := &countingVLM{responses: []VLMResponse{{Verdict: VerdictPass}}}
	cleanRes, err := eval.RunChecks(ctx, "base-clean", "head-clean", "unit ok", []CheckInput{{
		Spec:           spec,
		ChangedFiles:   []string{"web/header.css"},
		Captures:       []CaptureInput{{Viewport: "412x915", BeforeBytes: beforePNG, AfterBytes: afterPNG}},
		ReviewerVision: true,
		Inspector:      cleanVLM,
	}})
	if err != nil {
		t.Fatalf("clean-pass RunChecks: %v", err)
	}
	persistedClean, rawClean := readManifestFromCAS(t, cleanRes.ManifestSHA256)
	gotCleanVLM := persistedClean.Checks[0].VLMSelfInspection
	if gotCleanVLM.Verdict != VerdictPass || len(gotCleanVLM.Findings) != 0 || len(gotCleanVLM.ResolvedFindings) != 0 {
		t.Fatalf("unexpected clean pass VLM result: %+v", gotCleanVLM)
	}
	if bytes.Contains(rawClean, []byte(`"resolved_findings"`)) {
		t.Fatalf("expected resolved_findings omitted on clean round-0 pass, got JSON:\n%s", string(rawClean))
	}
}

func TestVisualZeroDiffPolicyAllowIfB2PassesExcludeGlobsAndLegacyRequireDiff(t *testing.T) {
	ctx := context.Background()
	bs, store, clock := openVisualEnv(t)
	eval := NewEvaluator(bs, store, clock)
	vlm := &countingVLM{}

	baseColor := color.NRGBA{R: 24, G: 34, B: 44, A: 255}
	beforePNG := makeSolidPNG(t, 100, 100, baseColor, 0)
	afterIdentical := makeSolidPNG(t, 100, 100, baseColor, 0)
	after1Pct := makeSolidPNG(t, 100, 100, baseColor, 100) // 100 / 10000 = 0.01 <= 0.02
	gap8 := 8.0

	// Clean Stage B2 surface: high-contrast text, 44px primary control, 30px inline control with 8px gap.
	cleanMetrics := DOMMetrics{
		ViewportW: 1280, ViewportH: 800, ScrollW: 1280,
		Elements: []DOMElement{
			{Selector: ".title", Kind: "text", Rect: DOMRect{W: 200, H: 24}, FGHEX: "#f5f5f5", BGHEX: "#111111"},
			{Selector: "#send", Kind: "primary_control", Rect: DOMRect{W: 44, H: 44}},
			{Selector: ".chip", Kind: "inline_control", Rect: DOMRect{W: 30, H: 30}, NeighborGapPx: &gap8},
		},
	}
	wcagRegressedMetrics := DOMMetrics{
		ViewportW: 1280, ViewportH: 800, ScrollW: 1280,
		Elements: []DOMElement{{Selector: ".dim", Kind: "text", Rect: DOMRect{W: 100, H: 20}, FGHEX: "#666666", BGHEX: "#222222"}},
	}
	touchRegressedMetrics := DOMMetrics{
		ViewportW: 1280, ViewportH: 800, ScrollW: 1280,
		Elements: []DOMElement{{Selector: "#btn", Kind: "primary_control", Rect: DOMRect{W: 38, H: 44}}},
	}

	makeSpec := func(zeroDiffPolicy string, excludeGlobs []string) config.VisualCheckSpec {
		return config.VisualCheckSpec{
			Name:              "ui-shell",
			CaptureKind:       "playwright",
			TriggerGlobs:      []string{"web/**"},
			ExcludeGlobs:      excludeGlobs,
			PresentationMode:  "before_after",
			BaselinePolicy:    "base_sha_or_last_green",
			MaxPixelDiffRatio: 0.02,
			ZeroDiffPolicy:    zeroDiffPolicy,
			OnInfraError:      "block_no_strike",
			DOMInvariants: config.DOMInvariantsSpec{
				NoHorizontalOverflow: true,
				MinTouchTargetPx:     40,
				MinInlineControlPx:   30,
				CheckClippedZeroSize: true,
				OSKNoOcclusion:       true,
				MinWCAGContrast:      4.5,
			},
			VLMSelfInspect:    true,
			MaxVLMImages:      6,
			VLMMaxDimensionPx: 1280,
		}
	}

	// (1) allow_if_b2_passes + identical before/after PNGs + clean DOM/WCAG: baseline_status
	// becomes unchanged_verified, the check PASSES with 0 strikes, and Stage B3 is short-circuited
	// (0 VLM calls) even though vlm_self_inspect is enabled.
	allowSpec := makeSpec(config.ZeroDiffPolicyAllowIfB2Passes, nil)
	cleanRes, err := eval.RunChecks(ctx, "b-clean", "h-clean", "unit ok", []CheckInput{{
		Spec:           allowSpec,
		ChangedFiles:   []string{"web/app.css"},
		Captures:       []CaptureInput{{Viewport: "1280x800", BeforeBytes: beforePNG, AfterBytes: afterIdentical, DOMMetrics: &cleanMetrics}},
		ReviewerVision: true,
		Inspector:      vlm,
	}})
	if err != nil {
		t.Fatalf("allow_if_b2_passes clean RunChecks: %v", err)
	}
	cleanCheck := cleanRes.Manifest.Checks[0]
	if cleanRes.OverallStatus != StatusPassed || cleanCheck.Status != StatusPassed || cleanRes.StrikeIncrement != 0 {
		t.Fatalf("expected pass with 0 strikes, got overall=%s check=%s strikes=%d", cleanRes.OverallStatus, cleanCheck.Status, cleanRes.StrikeIncrement)
	}
	if cleanCheck.BaselineStatus != BaselineUnchangedVerified {
		t.Fatalf("BaselineStatus = %q, want %q", cleanCheck.BaselineStatus, BaselineUnchangedVerified)
	}
	if cleanCheck.Captures[0].PixelDiffRatio != 0.0 {
		t.Fatalf("PixelDiffRatio = %v, want 0.0", cleanCheck.Captures[0].PixelDiffRatio)
	}
	if len(cleanCheck.DOMInvariantViolations) != 0 {
		t.Fatalf("expected 0 DOM violations, got %+v", cleanCheck.DOMInvariantViolations)
	}
	if vlm.calls.Load() != 0 {
		t.Fatalf("expected Stage B3 short-circuit (0 VLM calls), got %d", vlm.calls.Load())
	}

	// (2) allow_if_b2_passes + identical PNGs + Stage B2 WCAG contrast regression: still FAILS.
	wcagRes, err := eval.RunChecks(ctx, "b-wcag", "h-wcag", "", []CheckInput{{
		Spec:           allowSpec,
		ChangedFiles:   []string{"web/app.css"},
		Captures:       []CaptureInput{{Viewport: "1280x800", BeforeBytes: beforePNG, AfterBytes: afterIdentical, DOMMetrics: &wcagRegressedMetrics}},
		ReviewerVision: true,
		Inspector:      vlm,
	}})
	if err != nil {
		t.Fatalf("allow_if_b2_passes WCAG regression RunChecks: %v", err)
	}
	wcagCheck := wcagRes.Manifest.Checks[0]
	if wcagRes.OverallStatus != StatusFailed || wcagCheck.Status != StatusFailed || wcagRes.StrikeIncrement != 1 {
		t.Fatalf("expected WCAG failure with 1 strike, got overall=%s check=%s strikes=%d", wcagRes.OverallStatus, wcagCheck.Status, wcagRes.StrikeIncrement)
	}
	if wcagCheck.BaselineStatus == BaselineUnchangedVerified {
		t.Fatalf("BaselineStatus = %q, want it NOT verified while Stage B2 fails", wcagCheck.BaselineStatus)
	}
	wcagFound := false
	for _, v := range wcagCheck.DOMInvariantViolations {
		if v.Code == "wcag_contrast" {
			wcagFound = true
			break
		}
	}
	if !wcagFound {
		t.Fatalf("expected wcag_contrast violation, got %+v", wcagCheck.DOMInvariantViolations)
	}

	// (3) allow_if_b2_passes + identical PNGs + 40px touch-target regression: still FAILS.
	touchRes, err := eval.RunChecks(ctx, "b-touch", "h-touch", "", []CheckInput{{
		Spec:           allowSpec,
		ChangedFiles:   []string{"web/app.css"},
		Captures:       []CaptureInput{{Viewport: "1280x800", BeforeBytes: beforePNG, AfterBytes: afterIdentical, DOMMetrics: &touchRegressedMetrics}},
		ReviewerVision: true,
		Inspector:      vlm,
	}})
	if err != nil {
		t.Fatalf("allow_if_b2_passes touch regression RunChecks: %v", err)
	}
	touchCheck := touchRes.Manifest.Checks[0]
	if touchRes.OverallStatus != StatusFailed || touchRes.StrikeIncrement != 1 {
		t.Fatalf("expected touch-target failure with 1 strike, got overall=%s strikes=%d", touchRes.OverallStatus, touchRes.StrikeIncrement)
	}
	touchFound := false
	for _, v := range touchCheck.DOMInvariantViolations {
		if v.Code == "touch_target_too_small" {
			touchFound = true
			break
		}
	}
	if !touchFound {
		t.Fatalf("expected touch_target_too_small violation, got %+v", touchCheck.DOMInvariantViolations)
	}

	// (4) Backward compatibility: "require_diff" and the empty default keep the
	// zero_visual_change Stage B1 strike even with a clean Stage B2 surface.
	for _, policy := range []string{"", config.ZeroDiffPolicyRequireDiff} {
		legacyRes, lerr := eval.RunChecks(ctx, "b-legacy", "h-legacy", "", []CheckInput{{
			Spec:           makeSpec(policy, nil),
			ChangedFiles:   []string{"web/app.css"},
			Captures:       []CaptureInput{{Viewport: "1280x800", BeforeBytes: beforePNG, AfterBytes: afterIdentical, DOMMetrics: &cleanMetrics}},
			ReviewerVision: true,
			Inspector:      vlm,
		}})
		if lerr != nil {
			t.Fatalf("zero_diff_policy=%q RunChecks: %v", policy, lerr)
		}
		legacyCheck := legacyRes.Manifest.Checks[0]
		if legacyRes.OverallStatus != StatusFailed || legacyRes.StrikeIncrement != 1 {
			t.Fatalf("zero_diff_policy=%q: expected fail with 1 strike, got overall=%s strikes=%d", policy, legacyRes.OverallStatus, legacyRes.StrikeIncrement)
		}
		if legacyCheck.BaselineStatus != BaselineMatched {
			t.Fatalf("zero_diff_policy=%q: BaselineStatus = %q, want %q", policy, legacyCheck.BaselineStatus, BaselineMatched)
		}
		if legacyCheck.Captures[0].PixelDiffRatio != 0.0 {
			t.Fatalf("zero_diff_policy=%q: PixelDiffRatio = %v, want 0.0", policy, legacyCheck.Captures[0].PixelDiffRatio)
		}
	}

	// (5) exclude_globs: non-visual changes never trigger; an unexcluded UI change still does.
	excludeSpec := makeSpec("", []string{"web/**/*.test.js", "web/internal/**"})
	if matched, merr := MatchesTriggerGlobs(excludeSpec, []string{"web/app.test.js", "web/internal/deep/util.js"}); merr != nil || matched {
		t.Fatalf("MatchesTriggerGlobs(all excluded) = (%v, %v), want (false, nil)", matched, merr)
	}
	if matched, merr := MatchesTriggerGlobs(excludeSpec, []string{"web/internal/deep/util.js"}); merr != nil || matched {
		t.Fatalf("MatchesTriggerGlobs(excluded only) = (%v, %v), want (false, nil)", matched, merr)
	}
	if matched, merr := MatchesTriggerGlobs(excludeSpec, []string{"web/internal/deep/util.js", "web/app.css"}); merr != nil || !matched {
		t.Fatalf("MatchesTriggerGlobs(excluded + ui) = (%v, %v), want (true, nil)", matched, merr)
	}
	if matched, merr := MatchesTriggerGlobs(excludeSpec, []string{"web/app.test.js", "web/app.css"}); merr != nil || !matched {
		t.Fatalf("MatchesTriggerGlobs(test + ui) = (%v, %v), want (true, nil)", matched, merr)
	}

	excludeSkipRes, err := eval.RunChecks(ctx, "b-skip", "h-skip", "", []CheckInput{{
		Spec:           excludeSpec,
		ChangedFiles:   []string{"web/app.test.js", "web/internal/deep/util.js"},
		Captures:       []CaptureInput{{Viewport: "1280x800", BeforeBytes: beforePNG, AfterBytes: afterIdentical}},
		ReviewerVision: true,
		Inspector:      vlm,
	}})
	if err != nil {
		t.Fatalf("exclude_globs skip RunChecks: %v", err)
	}
	if excludeSkipRes.Manifest.Checks[0].Status != StatusSkipped || excludeSkipRes.Manifest.Checks[0].SkipReason != "not_applicable" {
		t.Fatalf("expected not_applicable skip when all changed paths are excluded, got %+v", excludeSkipRes.Manifest.Checks[0])
	}

	excludeRunRes, err := eval.RunChecks(ctx, "b-run", "h-run", "", []CheckInput{{
		Spec:           excludeSpec,
		ChangedFiles:   []string{"web/internal/deep/util.js", "web/app.css"},
		Captures:       []CaptureInput{{Viewport: "1280x800", BeforeBytes: beforePNG, AfterBytes: after1Pct}},
		ReviewerVision: false,
		Inspector:      vlm,
	}})
	if err != nil {
		t.Fatalf("exclude_globs mixed RunChecks: %v", err)
	}
	if excludeRunRes.OverallStatus != StatusPassed || excludeRunRes.Manifest.Checks[0].Status != StatusPassed {
		t.Fatalf("expected pass for unexcluded UI change, got overall=%s check=%s", excludeRunRes.OverallStatus, excludeRunRes.Manifest.Checks[0].Status)
	}
	if excludeRunRes.Manifest.Checks[0].Captures[0].PixelDiffRatio != 0.01 {
		t.Fatalf("PixelDiffRatio = %v, want 0.01", excludeRunRes.Manifest.Checks[0].Captures[0].PixelDiffRatio)
	}

	// Every Stage B1/B2/zero-diff path above must short-circuit Stage B3 (0 VLM calls total).
	if vlm.calls.Load() != 0 {
		t.Fatalf("expected 0 VLM calls across all zero-diff and exclude_globs paths, got %d", vlm.calls.Load())
	}
}
