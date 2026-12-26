package visual

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"sort"
	"strings"
)

func appendUniqueVLMFindings(dst []string, seen map[string]bool, items []string) []string {
	for _, raw := range items {
		s := strings.TrimSpace(raw)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		dst = append(dst, s)
	}
	return dst
}

func filterResolvedVLMFindings(allDiscovered, unresolved []string) []string {
	if len(allDiscovered) == 0 {
		return nil
	}
	if len(unresolved) == 0 {
		return append([]string(nil), allDiscovered...)
	}
	unresSet := make(map[string]bool, len(unresolved))
	for _, raw := range unresolved {
		if s := strings.TrimSpace(raw); s != "" {
			unresSet[s] = true
		}
	}
	var resolved []string
	for _, f := range allDiscovered {
		if !unresSet[f] {
			resolved = append(resolved, f)
		}
	}
	return resolved
}

func (e *Evaluator) runStageB3Loop(
	ctx context.Context,
	baseSHA, headSHA string,
	inp CheckInput,
	backend CaptureBackend,
	presMode string,
	ev CheckEvidence,
	hashes []string,
	decodedAfter []image.Image,
	makeInfraErr func(string) CheckEvidence,
) (CheckEvidence, []string, int, bool, error) {
	// Stage B3: anomaly-priority bounded VLM selection & aspect-preserving downscale,
	// with up to 2 silent auto-return rounds (0 Tier 1 notifications -> blocked).
	maxImages := inp.Spec.MaxVLMImages
	if maxImages <= 0 {
		maxImages = DefaultMaxVLMImages
	}
	maxDim := inp.Spec.VLMMaxDimensionPx
	if maxDim <= 0 {
		maxDim = DefaultVLMMaxDimensionPx
	}

	curCaptures := ev.Captures
	curImages := decodedAfter
	autoReturnRounds := 0
	var allDiscovered []string
	discoveredSeen := make(map[string]bool)
	for round := 0; ; round++ {
		selected, selIdx, serr := SelectAndDownscaleVLMImages(curCaptures, curImages, maxImages, maxDim)
		if serr != nil {
			return CheckEvidence{}, nil, autoReturnRounds, false, serr
		}
		vlmResp, verr := inp.Inspector.Inspect(ctx, VLMRequest{
			CheckName: inp.Spec.Name,
			Round:     round,
			Images:    selected,
		})
		if verr != nil {
			return makeInfraErr("vlm inspection failed: " + verr.Error()), hashes, autoReturnRounds, false, nil
		}
		findings := vlmResp.Findings
		if findings == nil {
			findings = []string{}
		}
		res := &VLMInspectionResult{
			Verdict:         vlmResp.Verdict,
			InspectedByRole: "reviewer",
			ImagesSent:      len(selected),
			SelectedIndices: selIdx,
			Rounds:          autoReturnRounds,
			Findings:        findings,
		}
		if vlmResp.Verdict == VerdictPass {
			res.Findings = nil
			if len(allDiscovered) > 0 {
				res.ResolvedFindings = append([]string(nil), allDiscovered...)
			}
			ev.VLMSelfInspection = res
			ev.Status = StatusPassed
			return ev, hashes, autoReturnRounds, false, nil
		}

		res.ResolvedFindings = filterResolvedVLMFindings(allDiscovered, findings)
		allDiscovered = appendUniqueVLMFindings(allDiscovered, discoveredSeen, findings)
		ev.VLMSelfInspection = res

		// VLM failed: auto-return up to 2 rounds before blocking.
		if round >= 2 || inp.AutoReturnFn == nil {
			ev.Status = StatusFailed
			ev.ShouldStrike = true
			return ev, hashes, autoReturnRounds, round >= 2, nil
		}
		autoReturnRounds++
		nextCaptures, rerr := inp.AutoReturnFn(ctx, autoReturnRounds, findings)
		if rerr != nil {
			return makeInfraErr("vlm auto-return failed: " + rerr.Error()), hashes, autoReturnRounds, false, nil
		}
		if len(nextCaptures) == 0 && backend != nil {
			recaptured, cerr := backend.Capture(ctx, CaptureRequest{
				WorktreePath: inp.WorktreePath,
				BaseSHA:      baseSHA,
				HeadSHA:      headSHA,
				Round:        autoReturnRounds,
				Spec:         inp.Spec,
			})
			if cerr != nil {
				return makeInfraErr("vlm auto-return recapture failed: " + cerr.Error()), hashes, autoReturnRounds, false, nil
			}
			if len(recaptured) == 0 {
				return makeInfraErr("vlm auto-return recapture returned no captures"), hashes, autoReturnRounds, false, nil
			}
			nextCaptures = recaptured
		}
		if len(nextCaptures) > 0 {
			nextEV, nextHashes, nextOK, nextDecoded, nextInfra, nerr := e.runStageB1AndB2(ctx, inp.Spec, presMode, nextCaptures)
			if nerr != nil {
				return CheckEvidence{}, nil, autoReturnRounds, false, nerr
			}
			hashes = append(hashes, nextHashes...)
			if nextInfra != "" {
				return makeInfraErr(nextInfra), hashes, autoReturnRounds, false, nil
			}
			if !nextOK {
				nextEV.Status = StatusFailed
				nextEV.ShouldStrike = true
				nextEV.VLMSelfInspection = &VLMInspectionResult{
					Verdict:          VerdictFail,
					InspectedByRole:  "reviewer",
					Rounds:           autoReturnRounds,
					Findings:         findings,
					ResolvedFindings: filterResolvedVLMFindings(allDiscovered, findings),
				}
				return nextEV, hashes, autoReturnRounds, false, nil
			}
			ev = nextEV
			curCaptures = nextEV.Captures
			curImages = nextDecoded
		}
	}
}

// SelectAndDownscaleVLMImages selects up to maxImages sorted by descending anomaly/diff priority
// (defeating naive captures[:maxImages] slicing) and downscales each image's longest edge to
// <= maxDimPx preserving aspect ratio without ever upscaling smaller images.
func SelectAndDownscaleVLMImages(
	captures []CaptureEvidence,
	imgs []image.Image,
	maxImages, maxDimPx int,
) ([]VLMImage, []int, error) {
	if maxImages <= 0 {
		maxImages = DefaultMaxVLMImages
	}
	if maxDimPx <= 0 {
		maxDimPx = DefaultVLMMaxDimensionPx
	}

	type scoredItem struct {
		idx   int
		score float64
	}
	items := make([]scoredItem, 0, len(captures))
	for i, c := range captures {
		if i >= len(imgs) || imgs[i] == nil {
			continue
		}
		score := c.AnomalyScore
		if score == 0 {
			score = c.PixelDiffRatio
		}
		items = append(items, scoredItem{idx: i, score: score})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].score != items[j].score {
			return items[i].score > items[j].score
		}
		return items[i].idx < items[j].idx
	})
	if len(items) > maxImages {
		items = items[:maxImages]
	}

	selected := make([]VLMImage, 0, len(items))
	indices := make([]int, 0, len(items))
	for _, it := range items {
		if it.idx < 0 || it.idx >= len(imgs) || imgs[it.idx] == nil {
			continue
		}
		scaled := DownscaleLongestEdge(imgs[it.idx], maxDimPx)
		var buf bytes.Buffer
		if err := png.Encode(&buf, scaled); err != nil {
			return nil, nil, fmt.Errorf("visual: encode vlm image %d: %w", it.idx, err)
		}
		selected = append(selected, VLMImage{
			Index:    it.idx,
			Viewport: captures[it.idx].Viewport,
			MIMEType: "image/png",
			Data:     buf.Bytes(),
			Width:    scaled.Bounds().Dx(),
			Height:   scaled.Bounds().Dy(),
			Score:    it.score,
		})
		indices = append(indices, it.idx)
	}
	return selected, indices, nil
}

// DownscaleLongestEdge shrinks src with bilinear interpolation so max(w, h) <= maxDimPx,
// preserving aspect ratio. Images already within maxDimPx are never upscaled.
func DownscaleLongestEdge(src image.Image, maxDimPx int) image.Image {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if maxDimPx <= 0 || (sw <= maxDimPx && sh <= maxDimPx) {
		return src
	}
	var dw, dh int
	if sw >= sh {
		dw = maxDimPx
		dh = int(math.Round(float64(sh) * float64(maxDimPx) / float64(sw)))
	} else {
		dh = maxDimPx
		dw = int(math.Round(float64(sw) * float64(maxDimPx) / float64(sh)))
	}
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}

	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	scaleX := float64(sw) / float64(dw)
	scaleY := float64(sh) / float64(dh)
	for y := 0; y < dh; y++ {
		sy := (float64(y)+0.5)*scaleY - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(math.Floor(sy))
		y1 := y0 + 1
		if y1 >= sh {
			y1 = sh - 1
		}
		fy := sy - float64(y0)
		for x := 0; x < dw; x++ {
			sx := (float64(x)+0.5)*scaleX - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(math.Floor(sx))
			x1 := x0 + 1
			if x1 >= sw {
				x1 = sw - 1
			}
			fx := sx - float64(x0)

			c00 := color.NRGBAModel.Convert(src.At(sb.Min.X+x0, sb.Min.Y+y0)).(color.NRGBA)
			c10 := color.NRGBAModel.Convert(src.At(sb.Min.X+x1, sb.Min.Y+y0)).(color.NRGBA)
			c01 := color.NRGBAModel.Convert(src.At(sb.Min.X+x0, sb.Min.Y+y1)).(color.NRGBA)
			c11 := color.NRGBAModel.Convert(src.At(sb.Min.X+x1, sb.Min.Y+y1)).(color.NRGBA)

			bilerp := func(a, b, c, d uint8) uint8 {
				top := float64(a)*(1-fx) + float64(b)*fx
				bot := float64(c)*(1-fx) + float64(d)*fx
				v := math.Round(top*(1-fy) + bot*fy)
				if v < 0 {
					return 0
				}
				if v > 255 {
					return 255
				}
				return uint8(v)
			}
			dst.SetNRGBA(x, y, color.NRGBA{
				R: bilerp(c00.R, c10.R, c01.R, c11.R),
				G: bilerp(c00.G, c10.G, c01.G, c11.G),
				B: bilerp(c00.B, c10.B, c01.B, c11.B),
				A: bilerp(c00.A, c10.A, c01.A, c11.A),
			})
		}
	}
	return dst
}
