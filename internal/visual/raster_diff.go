package visual

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"

	"github.com/AttODao/ace-lab/internal/config"
)

type viewportEvalResult struct {
	capture  CaptureEvidence
	afterImg image.Image
	hashes   []string
	viols    []DOMViolation
	matched  bool
	zeroDiff bool
	newSurf  bool
	b1Failed bool
	infraMsg string
}

func (e *Evaluator) evaluateViewportCapture(ctx context.Context, spec config.VisualCheckSpec, capIn CaptureInput) (viewportEvalResult, error) {
	var res viewportEvalResult
	ce := CaptureEvidence{
		Viewport:     capIn.Viewport,
		AnomalyScore: capIn.AnomalyScore,
	}
	afterImg, afterFmt, derr := decodeRasterStrict(capIn.AfterBytes)
	if derr != nil {
		res.infraMsg = fmt.Sprintf("viewport %s after image invalid: %v", capIn.Viewport, derr)
		return res, nil
	}
	res.afterImg = afterImg
	afterMIME := capIn.AfterMIME
	if afterMIME == "" {
		afterMIME = "image/" + afterFmt
	}
	afterSHA, serr := e.storeBlob(ctx, capIn.AfterBytes, afterMIME)
	if serr != nil {
		return res, serr
	}
	if afterSHA != "" {
		ce.AfterBlob = "sha256:" + afterSHA
		res.hashes = append(res.hashes, afterSHA)
	}

	if spec.BaselinePolicy == "none" || len(capIn.BeforeBytes) == 0 {
		ce.BaselineStatus = BaselineNewSurface
		res.newSurf = true
	} else {
		beforeImg, beforeFmt, berr := decodeRasterStrict(capIn.BeforeBytes)
		if berr != nil {
			res.infraMsg = fmt.Sprintf("viewport %s before image invalid: %v", capIn.Viewport, berr)
			return res, nil
		}
		beforeMIME := capIn.BeforeMIME
		if beforeMIME == "" {
			beforeMIME = "image/" + beforeFmt
		}
		beforeSHA, bserr := e.storeBlob(ctx, capIn.BeforeBytes, beforeMIME)
		if bserr != nil {
			return res, bserr
		}
		if beforeSHA != "" {
			ce.BeforeBlob = "sha256:" + beforeSHA
			res.hashes = append(res.hashes, beforeSHA)
		}

		ce.BaselineStatus = BaselineMatched
		res.matched = true

		ratio, diffPNG, mismatch, perr := ComputePixelDiff(beforeImg, afterImg, PixelChannelThreshold)
		if perr != nil {
			return res, perr
		}
		ce.PixelDiffRatio = ratio
		ce.DimensionMismatch = mismatch
		if mismatch {
			res.b1Failed = true
		} else {
			if ratio == 0.0 {
				res.zeroDiff = true
			}
			if ratio > spec.MaxPixelDiffRatio {
				res.b1Failed = true
			}
		}
		if len(diffPNG) > 0 {
			diffSHA, dserr := e.storeBlob(ctx, diffPNG, "image/png")
			if dserr != nil {
				return res, dserr
			}
			if diffSHA != "" {
				ce.DiffBlob = "sha256:" + diffSHA
				res.hashes = append(res.hashes, diffSHA)
			}
		}
	}

	var metrics *DOMMetrics
	if capIn.DOMMetrics != nil {
		metrics = capIn.DOMMetrics
	} else if len(capIn.MetricsBytes) > 0 {
		var parsed DOMMetrics
		if jerr := json.Unmarshal(capIn.MetricsBytes, &parsed); jerr != nil {
			res.infraMsg = fmt.Sprintf("viewport %s invalid dom-metrics.json: %v", capIn.Viewport, jerr)
			return res, nil
		}
		metrics = &parsed
		mSHA, mserr := e.storeBlob(ctx, capIn.MetricsBytes, "application/json")
		if mserr != nil {
			return res, mserr
		}
		if mSHA != "" {
			ce.MetricsBlob = "sha256:" + mSHA
			res.hashes = append(res.hashes, mSHA)
		}
	}
	if metrics != nil {
		res.viols = CheckDOMInvariants(capIn.Viewport, *metrics, spec.DOMInvariants)
	}
	res.capture = ce
	return res, nil
}

func (e *Evaluator) runStageB1AndB2(
	ctx context.Context,
	spec config.VisualCheckSpec,
	presMode string,
	captures []CaptureInput,
) (ev CheckEvidence, hashes []string, ok bool, afterImgs []image.Image, infraMsg string, err error) {
	ev = CheckEvidence{
		CheckName:              spec.Name,
		CaptureKind:            spec.CaptureKind,
		PresentationMode:       presMode,
		Captures:               make([]CaptureEvidence, 0, len(captures)),
		DOMInvariantViolations: []DOMViolation{},
	}
	afterImgs = make([]image.Image, len(captures))

	matchedCount := 0
	zeroDiffCount := 0
	newSurfaceCount := 0
	b1Failed := false

	for i, capIn := range captures {
		vres, verr := e.evaluateViewportCapture(ctx, spec, capIn)
		if verr != nil {
			return ev, hashes, false, nil, "", verr
		}
		hashes = append(hashes, vres.hashes...)
		if vres.infraMsg != "" {
			return ev, hashes, false, nil, vres.infraMsg, nil
		}
		afterImgs[i] = vres.afterImg
		if vres.matched {
			matchedCount++
		}
		if vres.zeroDiff {
			zeroDiffCount++
		}
		if vres.newSurf {
			newSurfaceCount++
		}
		if vres.b1Failed {
			b1Failed = true
		}
		ev.DOMInvariantViolations = append(ev.DOMInvariantViolations, vres.viols...)
		ev.Captures = append(ev.Captures, vres.capture)
	}

	zeroDiffAll := matchedCount > 0 && zeroDiffCount == matchedCount
	b2Failed := len(ev.DOMInvariantViolations) > 0
	if matchedCount > 0 {
		ev.BaselineStatus = BaselineMatched
		// Multi-viewport zero_visual_change triggers ONLY when ALL matched viewports are 0.0.
		if zeroDiffAll {
			if spec.EffectiveZeroDiffPolicy() == config.ZeroDiffPolicyAllowIfB2Passes {
				// Zero diff is not a Stage B1 strike when Stage B2 proves the surface is intact:
				// the unchanged baseline becomes verified evidence instead of a false strike.
				if !b2Failed {
					ev.BaselineStatus = BaselineUnchangedVerified
				}
			} else {
				// Empty default and explicit "require_diff" keep the legacy zero_visual_change strike.
				b1Failed = true
			}
		}
	} else if newSurfaceCount > 0 {
		ev.BaselineStatus = BaselineNewSurface
	}

	return ev, hashes, !b1Failed && !b2Failed, afterImgs, "", nil
}

func decodeRasterStrict(data []byte) (image.Image, string, error) {
	if len(data) == 0 {
		return nil, "", errors.New("empty image (0 bytes)")
	}
	img, format, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("corrupted image: %w", err)
	}
	if format != "png" && format != "jpeg" {
		return nil, "", fmt.Errorf("unsupported raster format %q (only png/jpeg allowed)", format)
	}
	if img.Bounds().Dx() <= 0 || img.Bounds().Dy() <= 0 {
		return nil, "", errors.New("non-positive image dimensions")
	}
	return img, format, nil
}

// ComputePixelDiff compares before and after images pixel-by-pixel using strict |Δc| > threshold
// across R, G, B, and A channels, returning (diffRatio, highlightDiffPNG, dimensionMismatch, err).
// Dimension mismatch returns (1.0, nil, true, nil).
func ComputePixelDiff(before, after image.Image, threshold int) (float64, []byte, bool, error) {
	bb := before.Bounds()
	ab := after.Bounds()
	if bb.Dx() != ab.Dx() || bb.Dy() != ab.Dy() {
		return 1.0, nil, true, nil
	}
	w, h := ab.Dx(), ab.Dy()
	total := w * h
	if total == 0 {
		return 0.0, nil, false, nil
	}

	diffImg := image.NewNRGBA(image.Rect(0, 0, w, h))
	diffPixels := 0
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			bc := color.NRGBAModel.Convert(before.At(bb.Min.X+x, bb.Min.Y+y)).(color.NRGBA)
			ac := color.NRGBAModel.Convert(after.At(ab.Min.X+x, ab.Min.Y+y)).(color.NRGBA)
			if absDiffU8(bc.R, ac.R) > threshold ||
				absDiffU8(bc.G, ac.G) > threshold ||
				absDiffU8(bc.B, ac.B) > threshold ||
				absDiffU8(bc.A, ac.A) > threshold {
				diffPixels++
				diffImg.SetNRGBA(x, y, color.NRGBA{R: 230, G: 126, B: 128, A: 255})
			} else {
				// Dim matching pixels for crisp visual diff highlight.
				diffImg.SetNRGBA(x, y, color.NRGBA{R: ac.R / 3, G: ac.G / 3, B: ac.B / 3, A: 255})
			}
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, diffImg); err != nil {
		return 0, nil, false, fmt.Errorf("visual: encode diff png: %w", err)
	}
	return float64(diffPixels) / float64(total), buf.Bytes(), false, nil
}

func absDiffU8(a, b uint8) int {
	d := int(a) - int(b)
	if d < 0 {
		return -d
	}
	return d
}
