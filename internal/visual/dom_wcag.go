package visual

import (
	"fmt"
	"image/color"
	"math"
	"strconv"
	"strings"

	"github.com/AttODao/ace-lab/internal/config"
)

// CheckDOMInvariants evaluates Stage B2 typed dom-metrics.json invariants.
func CheckDOMInvariants(viewport string, m DOMMetrics, spec config.DOMInvariantsSpec) []DOMViolation {
	var viols []DOMViolation
	if spec.NoHorizontalOverflow && m.ScrollW > m.ViewportW {
		viols = append(viols, DOMViolation{
			Code:      "horizontal_overflow",
			Viewport:  viewport,
			Message:   fmt.Sprintf("scroll_w (%d) exceeds viewport_w (%d)", m.ScrollW, m.ViewportW),
			Value:     float64(m.ScrollW),
			Threshold: float64(m.ViewportW),
		})
	}

	for _, el := range m.Elements {
		viols = append(viols, checkElementGeometryAndSizing(viewport, el, m.OSKRect, spec)...)
		viols = append(viols, checkElementWCAGContrast(viewport, el, spec)...)
	}
	return viols
}

func checkElementGeometryAndSizing(viewport string, el DOMElement, oskRect *DOMRect, spec config.DOMInvariantsSpec) []DOMViolation {
	var viols []DOMViolation
	if spec.CheckClippedZeroSize {
		if el.Rect.W <= 0 || el.Rect.H <= 0 {
			viols = append(viols, DOMViolation{
				Code:     "zero_size",
				Viewport: viewport,
				Selector: el.Selector,
				Kind:     el.Kind,
				Message:  fmt.Sprintf("element %q has zero or negative size (%.1fx%.1f)", el.Selector, el.Rect.W, el.Rect.H),
			})
		}
		if el.Clipped {
			viols = append(viols, DOMViolation{
				Code:     "clipped",
				Viewport: viewport,
				Selector: el.Selector,
				Kind:     el.Kind,
				Message:  fmt.Sprintf("element %q is clipped", el.Selector),
			})
		}
	}

	switch el.Kind {
	case "primary_control":
		if spec.MinTouchTargetPx > 0 {
			minDim := math.Min(el.Rect.W, el.Rect.H)
			if minDim < float64(spec.MinTouchTargetPx) {
				viols = append(viols, DOMViolation{
					Code:      "touch_target_too_small",
					Viewport:  viewport,
					Selector:  el.Selector,
					Kind:      el.Kind,
					Message:   fmt.Sprintf("primary_control %q size %.1fx%.1f below %dpx", el.Selector, el.Rect.W, el.Rect.H, spec.MinTouchTargetPx),
					Value:     minDim,
					Threshold: float64(spec.MinTouchTargetPx),
				})
			}
		}
	case "inline_control":
		minDim := math.Min(el.Rect.W, el.Rect.H)
		if minDim < DefaultMinInlineControlAA {
			viols = append(viols, DOMViolation{
				Code:      "inline_control_too_small",
				Viewport:  viewport,
				Selector:  el.Selector,
				Kind:      el.Kind,
				Message:   fmt.Sprintf("inline_control %q size %.1fx%.1f below WCAG 2.2 AA 24px", el.Selector, el.Rect.W, el.Rect.H),
				Value:     minDim,
				Threshold: DefaultMinInlineControlAA,
			})
		} else if spec.MinInlineControlPx > 0 && minDim < float64(spec.MinInlineControlPx) {
			viols = append(viols, DOMViolation{
				Code:      "inline_control_too_small",
				Viewport:  viewport,
				Selector:  el.Selector,
				Kind:      el.Kind,
				Message:   fmt.Sprintf("inline_control %q size %.1fx%.1f below configured %dpx", el.Selector, el.Rect.W, el.Rect.H, spec.MinInlineControlPx),
				Value:     minDim,
				Threshold: float64(spec.MinInlineControlPx),
			})
		}
		if el.NeighborGapPx != nil && *el.NeighborGapPx < DefaultMinInlineGapPx {
			viols = append(viols, DOMViolation{
				Code:      "inline_control_neighbor_gap",
				Viewport:  viewport,
				Selector:  el.Selector,
				Kind:      el.Kind,
				Message:   fmt.Sprintf("inline_control %q neighbor_gap_px %.1f below %.1fpx", el.Selector, *el.NeighborGapPx, DefaultMinInlineGapPx),
				Value:     *el.NeighborGapPx,
				Threshold: DefaultMinInlineGapPx,
			})
		}
	case "focused_input":
		if spec.OSKNoOcclusion && oskRect != nil && rectsIntersect(el.Rect, *oskRect) {
			viols = append(viols, DOMViolation{
				Code:     "osk_occlusion",
				Viewport: viewport,
				Selector: el.Selector,
				Kind:     el.Kind,
				Message:  fmt.Sprintf("focused_input %q intersects osk_rect", el.Selector),
			})
		}
	}
	return viols
}

func checkElementWCAGContrast(viewport string, el DOMElement, spec config.DOMInvariantsSpec) []DOMViolation {
	if spec.MinWCAGContrast <= 0 || el.FGHEX == "" || el.BGHEX == "" {
		return nil
	}
	ratio, err := WCAGContrastRatioHex(el.FGHEX, el.BGHEX)
	if err != nil {
		return []DOMViolation{{
			Code:     "invalid_color",
			Viewport: viewport,
			Selector: el.Selector,
			Kind:     el.Kind,
			Message:  err.Error(),
		}}
	}
	if el.Kind == "border" {
		if ratio < DefaultBorderContrastRatio {
			return []DOMViolation{{
				Code:      "wcag_contrast_border",
				Viewport:  viewport,
				Selector:  el.Selector,
				Kind:      el.Kind,
				Message:   fmt.Sprintf("border %q contrast %.2f below %.1f:1", el.Selector, ratio, DefaultBorderContrastRatio),
				Value:     ratio,
				Threshold: DefaultBorderContrastRatio,
			}}
		}
		return nil
	}
	if ratio < spec.MinWCAGContrast {
		return []DOMViolation{{
			Code:      "wcag_contrast",
			Viewport:  viewport,
			Selector:  el.Selector,
			Kind:      el.Kind,
			Message:   fmt.Sprintf("%s %q contrast %.2f below %.1f:1", el.Kind, el.Selector, ratio, spec.MinWCAGContrast),
			Value:     ratio,
			Threshold: spec.MinWCAGContrast,
		}}
	}
	return nil
}

func rectsIntersect(a, b DOMRect) bool {
	if a.W <= 0 || a.H <= 0 || b.W <= 0 || b.H <= 0 {
		return false
	}
	return a.X < b.X+b.W && a.X+a.W > b.X && a.Y < b.Y+b.H && a.Y+a.H > b.Y
}

// WCAGContrastRatioHex computes the W3C WCAG 2.1 contrast ratio between two #rgb or #rrggbb hex colors.
func WCAGContrastRatioHex(fgHex, bgHex string) (float64, error) {
	fg, err := parseHexColor(fgHex)
	if err != nil {
		return 0, fmt.Errorf("fg_hex: %w", err)
	}
	bg, err := parseHexColor(bgHex)
	if err != nil {
		return 0, fmt.Errorf("bg_hex: %w", err)
	}
	l1 := relativeLuminance(fg)
	l2 := relativeLuminance(bg)
	if l1 < l2 {
		l1, l2 = l2, l1
	}
	return (l1 + 0.05) / (l2 + 0.05), nil
}

func parseHexColor(s string) (color.NRGBA, error) {
	h := strings.TrimPrefix(strings.TrimSpace(s), "#")
	if len(h) == 3 {
		h = string([]byte{h[0], h[0], h[1], h[1], h[2], h[2]})
	}
	if len(h) != 6 {
		return color.NRGBA{}, fmt.Errorf("invalid hex color %q", s)
	}
	r, err := strconv.ParseUint(h[0:2], 16, 8)
	if err != nil {
		return color.NRGBA{}, fmt.Errorf("invalid hex color %q", s)
	}
	g, err := strconv.ParseUint(h[2:4], 16, 8)
	if err != nil {
		return color.NRGBA{}, fmt.Errorf("invalid hex color %q", s)
	}
	b, err := strconv.ParseUint(h[4:6], 16, 8)
	if err != nil {
		return color.NRGBA{}, fmt.Errorf("invalid hex color %q", s)
	}
	return color.NRGBA{R: uint8(r), G: uint8(g), B: uint8(b), A: 255}, nil
}

func relativeLuminance(c color.NRGBA) float64 {
	lin := func(v uint8) float64 {
		s := float64(v) / 255.0
		if s <= 0.04045 {
			return s / 12.92
		}
		return math.Pow((s+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(c.R) + 0.7152*lin(c.G) + 0.0722*lin(c.B)
}
