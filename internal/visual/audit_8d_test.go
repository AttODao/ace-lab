package visual_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"path/filepath"
	"testing"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/visual"
)

type roundCaptureBackend struct {
	kind   string
	rounds []int
	png    []byte
}

func (b *roundCaptureBackend) Kind() string { return b.kind }
func (b *roundCaptureBackend) Capture(_ context.Context, req visual.CaptureRequest) ([]visual.CaptureInput, error) {
	b.rounds = append(b.rounds, req.Round)
	return []visual.CaptureInput{{
		Viewport:   "1280x720",
		AfterBytes: b.png,
		AfterMIME:  "image/png",
	}}, nil
}

type roundVLMInspector struct {
	calls int
}

func (v *roundVLMInspector) Inspect(_ context.Context, req visual.VLMRequest) (visual.VLMResponse, error) {
	v.calls++
	if req.Round == 0 {
		return visual.VLMResponse{Verdict: visual.VerdictFail, Findings: []string{"clip"}}, nil
	}
	return visual.VLMResponse{Verdict: visual.VerdictPass}, nil
}

func TestStageB3CaptureBackendRecapture(t *testing.T) {
	ctx := context.Background()
	img := image.NewNRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 40, G: 80, B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}

	bs, err := blobs.NewStore(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("blobs.Open: %v", err)
	}
	ev := visual.NewEvaluator(bs, nil, nil)
	backend := &roundCaptureBackend{kind: "web_playwright", png: buf.Bytes()}
	ev.RegisterBackend(backend)

	insp := &roundVLMInspector{}
	res, err := ev.RunChecks(ctx, "base", "head", "gates ok", []visual.CheckInput{{
		Spec: config.VisualCheckSpec{
			Name:           "home",
			CaptureKind:    "web_playwright",
			VLMSelfInspect: true,
		},
		ReviewerVision: true,
		Inspector:      insp,
		AutoReturnFn: func(_ context.Context, _ int, _ []string) ([]visual.CaptureInput, error) {
			// Return empty slice to trigger CaptureBackend re-capture for Round 1.
			return nil, nil
		},
	}})
	if err != nil {
		t.Fatalf("RunChecks: %v", err)
	}
	if res.OverallStatus != visual.StatusPassed {
		t.Fatalf("OverallStatus = %q, want passed", res.OverallStatus)
	}
	if len(backend.rounds) != 2 || backend.rounds[0] != 0 || backend.rounds[1] != 1 {
		t.Fatalf("CaptureBackend rounds = %v, want [0 1]", backend.rounds)
	}
}
