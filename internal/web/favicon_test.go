package web

import (
	"encoding/json"
	"encoding/xml"
	"strconv"
	"strings"
	"testing"
)

// faviconElement is a generic XML element used to inspect FaviconSVG verbatim.
type faviconElement struct {
	XMLName  xml.Name
	Attrs    []xml.Attr       `xml:",any,attr"`
	Children []faviconElement `xml:",any"`
}

func faviconAttr(t *testing.T, el faviconElement, name string) string {
	t.Helper()
	for _, a := range el.Attrs {
		if a.Name.Local == name && a.Name.Space == "" {
			return a.Value
		}
	}
	t.Fatalf("element <%s> missing required attribute %q", el.XMLName.Local, name)
	return ""
}

func faviconFloatAttr(t *testing.T, el faviconElement, name string) float64 {
	t.Helper()
	raw := strings.TrimSpace(faviconAttr(t, el, name))
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		t.Fatalf("element <%s> attribute %q = %q is not numeric: %v", el.XMLName.Local, name, raw, err)
	}
	return v
}

func TestFaviconSVGFullBleedGeometry(t *testing.T) {
	const svgNS = "http://www.w3.org/2000/svg"

	var root faviconElement
	if err := xml.Unmarshal([]byte(FaviconSVG), &root); err != nil {
		t.Fatalf("FaviconSVG must unmarshal as XML: %v", err)
	}
	if root.XMLName.Local != "svg" {
		t.Fatalf("FaviconSVG root element = %q, want %q", root.XMLName.Local, "svg")
	}
	if root.XMLName.Space != svgNS {
		t.Fatalf("FaviconSVG root namespace = %q, want %q", root.XMLName.Space, svgNS)
	}
	for _, want := range []struct {
		name  string
		value string
	}{
		{"viewBox", "0 0 64 64"},
		{"width", "64"},
		{"height", "64"},
	} {
		if got := faviconAttr(t, root, want.name); got != want.value {
			t.Errorf("FaviconSVG root %s = %q, want %q", want.name, got, want.value)
		}
	}

	if got, want := len(root.Children), 5; got != want {
		t.Fatalf("FaviconSVG child count = %d, want exactly %d", got, want)
	}
	for i, want := range []string{"rect", "rect", "path", "path", "path"} {
		child := root.Children[i]
		if child.XMLName.Local != want {
			t.Fatalf("FaviconSVG child[%d] = <%s>, want <%s> (exact z-order [rect rect path path path])", i, child.XMLName.Local, want)
		}
		if child.XMLName.Space != svgNS {
			t.Fatalf("FaviconSVG child[%d] namespace = %q, want %q", i, child.XMLName.Space, svgNS)
		}
	}

	outer := root.Children[0]
	outerStrokeW := faviconFloatAttr(t, outer, "stroke-width")
	if outerStrokeW != 4 {
		t.Fatalf("outer rect stroke-width = %v, want 4", outerStrokeW)
	}
	halfStroke := outerStrokeW / 2
	outerX := faviconFloatAttr(t, outer, "x")
	outerY := faviconFloatAttr(t, outer, "y")
	outerW := faviconFloatAttr(t, outer, "width")
	outerH := faviconFloatAttr(t, outer, "height")
	if got := outerX - halfStroke; got != 0 {
		t.Errorf("outer rect x - stroke-width/2 = %v, want 0 (full-bleed left edge)", got)
	}
	if got := outerY - halfStroke; got != 0 {
		t.Errorf("outer rect y - stroke-width/2 = %v, want 0 (full-bleed top edge)", got)
	}
	if got := outerX + outerW + halfStroke; got != 64 {
		t.Errorf("outer rect x + width + stroke-width/2 = %v, want 64 (full-bleed right edge)", got)
	}
	if got := outerY + outerH + halfStroke; got != 64 {
		t.Errorf("outer rect y + height + stroke-width/2 = %v, want 64 (full-bleed bottom edge)", got)
	}

	inner := root.Children[1]
	innerX := faviconFloatAttr(t, inner, "x")
	innerY := faviconFloatAttr(t, inner, "y")
	innerW := faviconFloatAttr(t, inner, "width")
	innerH := faviconFloatAttr(t, inner, "height")
	if innerW <= 0 {
		t.Errorf("inner rect width = %v, want > 0", innerW)
	}
	if innerH <= 0 {
		t.Errorf("inner rect height = %v, want > 0", innerH)
	}
	if innerX < outerX+halfStroke {
		t.Errorf("inner rect x = %v, want >= %v (inside outer stroke)", innerX, outerX+halfStroke)
	}
	if innerY < outerY+halfStroke {
		t.Errorf("inner rect y = %v, want >= %v (inside outer stroke)", innerY, outerY+halfStroke)
	}
	if innerX+innerW > outerX+outerW-halfStroke {
		t.Errorf("inner rect x + width = %v, want <= %v (inside outer stroke)", innerX+innerW, outerX+outerW-halfStroke)
	}
	if innerY+innerH > outerY+outerH-halfStroke {
		t.Errorf("inner rect y + height = %v, want <= %v (inside outer stroke)", innerY+innerH, outerY+outerH-halfStroke)
	}

	spadePaths := 0
	cornerAPaths := 0
	for i := 2; i < 5; i++ {
		path := root.Children[i]
		if d := strings.TrimSpace(faviconAttr(t, path, "d")); d == "" {
			t.Fatalf("path child[%d] has an empty d attribute", i)
		}
		switch fill := faviconAttr(t, path, "fill"); fill {
		case "#92d6a4":
			spadePaths++
		case "none":
			if stroke := faviconAttr(t, path, "stroke"); stroke != "#f0e6ce" {
				t.Fatalf("path child[%d] stroke = %q, want %q", i, stroke, "#f0e6ce")
			}
			cornerAPaths++
		default:
			t.Fatalf("path child[%d] fill = %q, want %q or %q", i, fill, "#92d6a4", "none")
		}
	}
	if spadePaths != 1 {
		t.Errorf("spade path count = %d, want exactly 1 with fill %q", spadePaths, "#92d6a4")
	}
	if cornerAPaths != 2 {
		t.Errorf("corner \"A\" path count = %d, want exactly 2 with fill %q and stroke %q", cornerAPaths, "none", "#f0e6ce")
	}

	var manifest struct {
		Icons []struct {
			Src     string `json:"src"`
			Purpose string `json:"purpose"`
		} `json:"icons"`
	}
	if err := json.Unmarshal([]byte(WebManifestJSON), &manifest); err != nil {
		t.Fatalf("WebManifestJSON must unmarshal as JSON: %v", err)
	}
	faviconIcons := 0
	for i, icon := range manifest.Icons {
		if icon.Src != "/favicon.svg" {
			continue
		}
		faviconIcons++
		if icon.Purpose != "any" {
			t.Fatalf("WebManifestJSON icons[%d] purpose = %q, want %q (full-bleed corner pips break the 80%% circular maskable safe zone)", i, icon.Purpose, "any")
		}
	}
	if faviconIcons != 1 {
		t.Fatalf("WebManifestJSON favicon icon count = %d, want exactly 1 with src %q", faviconIcons, "/favicon.svg")
	}
	if strings.Contains(WebManifestJSON, "maskable") {
		t.Fatal("WebManifestJSON must never claim maskable purpose for the full-bleed favicon")
	}
}
