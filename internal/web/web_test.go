package web

import (
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var expectedEverforestTokens = map[string]string{
	"--ef-outer":        "#111517",
	"--ef-bg-dim":       "#171c1f",
	"--ef-bg-sub":       "#1d2327",
	"--ef-bg0":          "#232a2e",
	"--ef-bg1":          "#2d363b",
	"--ef-bg2":          "#374248",
	"--ef-bg3":          "#435057",
	"--ef-fg":           "#f0e6ce",
	"--ef-fg-dim":       "#c8d4c4",
	"--ef-fg-mute":      "#a8b6a8",
	"--ef-fg-on-accent": "#171c1f",
	"--ef-green":        "#b8d68d",
	"--ef-aqua":         "#92d6a4",
	"--ef-blue":         "#8bd1c9",
	"--ef-yellow":       "#f0d592",
	"--ef-orange":       "#f5aa84",
	"--ef-red":          "#fa9b9d",
	"--ef-purple":       "#e8acc9",
	"--ef-tint-green":   "#293b30",
	"--ef-tint-aqua":    "#243a35",
	"--ef-tint-blue":    "#24383d",
	"--ef-tint-yellow":  "#3b3523",
	"--ef-tint-orange":  "#3f2e25",
	"--ef-tint-red":     "#42282d",
	"--ef-tint-purple":  "#3a2b38",
	"--ef-tint-neutral": "#333d42",
	"--hairline":        "rgba(200, 212, 196, 0.16)",
	"--border-ctrl":     "#75857d",
}

var bannedPartIITokens = []string{
	"attos",
	"attopad",
	"attodesk",
	"attofort",
	"attodao",
	"attobox",
	"attolap",
	"attotube",
	"erumaru",
	"headscale",
	"strata",
	"plamo",
	"forgejo-ops",
	"pale-flint",
	"hypermonitor",
	"/var/lib/hermes",
	"hermes",
	"1600x1068",
	"1600×1068",
	"gemini-4-",
	"gemini-helium-",
	"claude-opus-",
	"10.250.0.",
	"10.88.0.",
}

func parseHexColor(t *testing.T, hexStr string) (r, g, b float64) {
	t.Helper()
	h := strings.TrimPrefix(strings.TrimSpace(hexStr), "#")
	if len(h) != 6 {
		t.Fatalf("expected 6-digit hex color, got %q", hexStr)
	}
	rv, err := strconv.ParseUint(h[0:2], 16, 8)
	if err != nil {
		t.Fatalf("parse red %q: %v", hexStr, err)
	}
	gv, err := strconv.ParseUint(h[2:4], 16, 8)
	if err != nil {
		t.Fatalf("parse green %q: %v", hexStr, err)
	}
	bv, err := strconv.ParseUint(h[4:6], 16, 8)
	if err != nil {
		t.Fatalf("parse blue %q: %v", hexStr, err)
	}
	return float64(rv) / 255.0, float64(gv) / 255.0, float64(bv) / 255.0
}

func srgbLinear(c float64) float64 {
	if c <= 0.04045 {
		return c / 12.92
	}
	return math.Pow((c+0.055)/1.055, 2.4)
}

func relativeLuminance(t *testing.T, hexStr string) float64 {
	t.Helper()
	r, g, b := parseHexColor(t, hexStr)
	return 0.2126*srgbLinear(r) + 0.7152*srgbLinear(g) + 0.0722*srgbLinear(b)
}

func wcagContrast(t *testing.T, fgHex, bgHex string) float64 {
	t.Helper()
	l1 := relativeLuminance(t, fgHex)
	l2 := relativeLuminance(t, bgHex)
	if l1 < l2 {
		l1, l2 = l2, l1
	}
	return (l1 + 0.05) / (l2 + 0.05)
}

func stripCSSComments(src string) string {
	re := regexp.MustCompile(`(?s)/\*.*?\*/`)
	return re.ReplaceAllString(src, "")
}

func parseRootTokens(t *testing.T, css string) map[string]string {
	t.Helper()
	clean := stripCSSComments(css)
	rootRe := regexp.MustCompile(`(?s):root\s*\{([^}]*)\}`)
	m := rootRe.FindStringSubmatch(clean)
	if len(m) < 2 {
		t.Fatal(":root block not found in app.css")
	}
	declRe := regexp.MustCompile(`(--[a-z0-9-]+)\s*:\s*([^;]+);`)
	tokens := make(map[string]string)
	for _, dm := range declRe.FindAllStringSubmatch(m[1], -1) {
		tokens[strings.TrimSpace(dm[1])] = strings.Join(strings.Fields(dm[2]), " ")
	}
	return tokens
}

func fontSizeToPx(rawVal string) (float64, error) {
	v := strings.TrimSpace(strings.ToLower(rawVal))
	v = strings.TrimSpace(strings.TrimSuffix(v, "!important"))
	re := regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?|\.[0-9]+)(px|rem|em|pt|%)$`)
	m := re.FindStringSubmatch(v)
	if len(m) != 3 {
		return 0, fmt.Errorf("unsupported or non-numeric font-size %q", rawVal)
	}
	num, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, fmt.Errorf("parse font-size number %q: %w", rawVal, err)
	}
	switch m[2] {
	case "px":
		return num, nil
	case "rem", "em":
		return num * 16.0, nil
	case "pt":
		return num * (96.0 / 72.0), nil
	case "%":
		return num * 0.16, nil
	default:
		return 0, fmt.Errorf("unsupported unit %q", m[2])
	}
}

func auditFontSizes(label, content string) []string {
	re := regexp.MustCompile(`(?i)font-size\s*:\s*([^;}"'\n]+)`)
	var findings []string
	for _, m := range re.FindAllStringSubmatch(content, -1) {
		raw := strings.TrimSpace(m[1])
		px, err := fontSizeToPx(raw)
		if err != nil {
			findings = append(findings, fmt.Sprintf("%s: %v", label, err))
			continue
		}
		if px < 11.5-1e-9 {
			findings = append(findings, fmt.Sprintf("%s: font-size %q (%.2fpx) < 11.5px", label, raw, px))
		}
	}
	return findings
}

func TestFontSizeAuditUnitConversions(t *testing.T) {
	bad := []string{
		"a { font-size: 10px; }",
		"a { font-size: 11.4px; }",
		"a { font-size: 0.65rem; }",
		"a { font-size: 0.7em; }",
		"a { font-size: 8pt; }",
		"a { font-size: 65%; }",
	}
	for _, src := range bad {
		if hits := auditFontSizes("bad.css", src); len(hits) == 0 {
			t.Fatalf("expected font-size audit to reject %q", src)
		}
	}
	good := []string{
		"a { font-size: 11.5px; }",
		"a { font-size: 0.75rem; }",
		"a { font-size: 0.75em; }",
		"a { font-size: 9pt; }",
		"a { font-size: 75%; }",
		"a { font-size: 14px; }",
	}
	for _, src := range good {
		if hits := auditFontSizes("good.css", src); len(hits) != 0 {
			t.Fatalf("unexpected font-size audit rejection for %q: %v", src, hits)
		}
	}
}

func TestEmbeddedSPAStaticIntegrityWCAGAndZeroHostLeakage(t *testing.T) {
	staticFS := StaticFS()

	readAsset := func(name string) string {
		t.Helper()
		b, err := fs.ReadFile(staticFS, name)
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		if len(b) == 0 {
			t.Fatalf("embedded %s is empty", name)
		}
		return string(b)
	}

	indexHTML := readAsset("index.html")
	appCSS := readAsset("app.css")
	cleanCSS := stripCSSComments(appCSS)
	jsAssets := make(map[string]string, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsAssets[scriptRel] = readAsset(scriptRel)
	}

	// Verify 1:1 parity between all embedded .js files in StaticFS() and ScriptLoadOrder.
	embeddedJS := make(map[string]bool)
	if werr := fs.WalkDir(staticFS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(p, ".js") {
			embeddedJS[p] = true
		}
		return nil
	}); werr != nil {
		t.Fatalf("walk StaticFS: %v", werr)
	}
	if len(embeddedJS) != len(ScriptLoadOrder) {
		t.Fatalf("StaticFS has %d .js files (%v), want %d matching ScriptLoadOrder (%v)", len(embeddedJS), embeddedJS, len(ScriptLoadOrder), ScriptLoadOrder)
	}
	for _, scriptRel := range ScriptLoadOrder {
		if !embeddedJS[scriptRel] {
			t.Fatalf("ScriptLoadOrder entry %q missing from StaticFS walk", scriptRel)
		}
	}

	// Verify index.html <script src="/..."> tags match ScriptLoadOrder verbatim.
	scriptTagRe := regexp.MustCompile(`<script\s+src="([^"]+)"\s*></script>`)
	scriptMatches := scriptTagRe.FindAllStringSubmatch(indexHTML, -1)
	if len(scriptMatches) != len(ScriptLoadOrder) {
		t.Fatalf("index.html has %d <script src> tags, want %d matching ScriptLoadOrder", len(scriptMatches), len(ScriptLoadOrder))
	}
	for i, wantRel := range ScriptLoadOrder {
		wantSrc := "/" + wantRel
		if gotSrc := scriptMatches[i][1]; gotSrc != wantSrc {
			t.Fatalf("index.html <script> #%d src = %q, want %q", i, gotSrc, wantSrc)
		}
	}

	// 1. Non-skipping node --check on every embedded JS module in ScriptLoadOrder.
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH (needed for non-skipping JS syntax check): %v", err)
	}
	checkDir := t.TempDir()
	for _, scriptRel := range ScriptLoadOrder {
		tmpJS := filepath.Join(checkDir, filepath.FromSlash(scriptRel))
		if mkErr := os.MkdirAll(filepath.Dir(tmpJS), 0o700); mkErr != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, mkErr)
		}
		if werr := os.WriteFile(tmpJS, []byte(jsAssets[scriptRel]), 0o600); werr != nil {
			t.Fatalf("write temp %s: %v", scriptRel, werr)
		}
		checkCmd := exec.Command(nodePath, "--check", tmpJS)
		if out, cerr := checkCmd.CombinedOutput(); cerr != nil {
			t.Fatalf("node --check failed for %s: %v\n%s", scriptRel, cerr, string(out))
		}
	}

	// 1b. Static i18n key parity: every data-i18n* key in index.html must resolve in both I18N.en and I18N.ja.
	i18nAttrRe := regexp.MustCompile(`data-i18n(?:-(?:placeholder|aria|title))?="([^"]*)"`)
	i18nAttrMatches := i18nAttrRe.FindAllStringSubmatch(indexHTML, -1)
	if len(i18nAttrMatches) == 0 {
		t.Fatal("index.html contains zero data-i18n* attributes")
	}
	seenI18nKeys := make(map[string]bool, len(i18nAttrMatches))
	i18nKeys := make([]string, 0, len(i18nAttrMatches))
	for _, m := range i18nAttrMatches {
		k := strings.TrimSpace(m[1])
		if k == "" {
			t.Fatalf("index.html contains empty data-i18n* attribute %q", m[0])
		}
		if !seenI18nKeys[k] {
			seenI18nKeys[k] = true
			i18nKeys = append(i18nKeys, k)
		}
	}
	i18nParityScript := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const corePath = process.argv[2];
const htmlKeys = process.argv.slice(3);
assert(htmlKeys.length > 0, 'expected non-empty index.html data-i18n* keys');
const ctx = {
  window: {},
  document: { getElementById: () => null, querySelectorAll: () => [] },
  navigator: { language: 'en-US', languages: ['en-US'] },
  localStorage: { getItem: () => null, setItem: () => {} }
};
vm.createContext(ctx);
vm.runInContext(fs.readFileSync(corePath, 'utf8'), ctx, { filename: corePath });
const AceLab = ctx.window.AceLab;
assert(AceLab && AceLab.I18N && AceLab.I18N.en && AceLab.I18N.ja, 'AceLab.I18N.en and AceLab.I18N.ja must exist');
const en = AceLab.I18N.en;
const ja = AceLab.I18N.ja;
for (const k of Object.keys(en)) {
  assert(Object.prototype.hasOwnProperty.call(ja, k), 'I18N.ja missing key present in I18N.en: ' + k);
  assert.strictEqual(typeof en[k], 'string', 'I18N.en[' + k + '] must be string');
  assert(en[k].trim().length > 0, 'I18N.en[' + k + '] must be non-empty');
  assert.notStrictEqual(en[k], k, 'I18N.en[' + k + '] must not equal raw key');
}
for (const k of Object.keys(ja)) {
  assert(Object.prototype.hasOwnProperty.call(en, k), 'I18N.en missing key present in I18N.ja: ' + k);
  assert.strictEqual(typeof ja[k], 'string', 'I18N.ja[' + k + '] must be string');
  assert(ja[k].trim().length > 0, 'I18N.ja[' + k + '] must be non-empty');
  assert.notStrictEqual(ja[k], k, 'I18N.ja[' + k + '] must not equal raw key');
}
for (const k of htmlKeys) {
  assert(Object.prototype.hasOwnProperty.call(en, k), 'index.html data-i18n* key missing in AceLab.I18N.en: ' + k);
  assert(Object.prototype.hasOwnProperty.call(ja, k), 'index.html data-i18n* key missing in AceLab.I18N.ja: ' + k);
  assert.strictEqual(typeof en[k], 'string', 'I18N.en[' + k + '] must be string');
  assert.strictEqual(typeof ja[k], 'string', 'I18N.ja[' + k + '] must be string');
  assert(en[k].trim().length > 0, 'I18N.en[' + k + '] must be non-empty');
  assert(ja[k].trim().length > 0, 'I18N.ja[' + k + '] must be non-empty');
  assert.notStrictEqual(en[k], k, 'I18N.en[' + k + '] must not fall back to raw dotted key');
  assert.notStrictEqual(ja[k], k, 'I18N.ja[' + k + '] must not fall back to raw dotted key');
}
AceLab.state.settings.ui_language = 'en';
for (const k of htmlKeys) {
  const tr = AceLab.t(k);
  assert.strictEqual(tr, en[k], 'AceLab.t(' + k + ') in en must match I18N.en');
  assert.notStrictEqual(tr, k, 'AceLab.t(' + k + ') in en must not return raw dotted key');
}
AceLab.state.settings.ui_language = 'ja';
for (const k of htmlKeys) {
  const tr = AceLab.t(k);
  assert.strictEqual(tr, ja[k], 'AceLab.t(' + k + ') in ja must match I18N.ja');
  assert.notStrictEqual(tr, k, 'AceLab.t(' + k + ') in ja must not return raw dotted key');
}
`
	i18nCheckPath := filepath.Join(checkDir, "i18n_parity_check.js")
	if werr := os.WriteFile(i18nCheckPath, []byte(i18nParityScript), 0o600); werr != nil {
		t.Fatalf("write i18n_parity_check.js: %v", werr)
	}
	coreJSPath := filepath.Join(checkDir, filepath.FromSlash("js/core.js"))
	i18nCmd := exec.Command(nodePath, append([]string{i18nCheckPath, coreJSPath}, i18nKeys...)...)
	if out, cerr := i18nCmd.CombinedOutput(); cerr != nil {
		t.Fatalf("static i18n key parity check failed: %v\n%s", cerr, string(out))
	}

	allAssets := map[string]string{
		"index.html": indexHTML,
		"app.css":    appCSS,
	}
	for scriptRel, content := range jsAssets {
		allAssets[scriptRel] = content
	}

	// 2. Production index.html & selector hygiene.
	for name, content := range allAssets {
		if strings.Contains(content, "mock-controls") {
			t.Fatalf("%s must not contain .mock-controls in production assets", name)
		}
		if strings.Contains(content, "m-gn") {
			t.Fatalf("%s must not contain legacy .m-gn class", name)
		}
	}

	// v8 structural checks: composer flow button removed, custom dropdowns & resizers present.
	if strings.Contains(indexHTML, `id="run-flow-btn"`) {
		t.Fatal("index.html must not contain #run-flow-btn in chat composer")
	}
	if !strings.Contains(indexHTML, `id="new-flow-btn"`) {
		t.Fatal("index.html missing #new-flow-btn in Flow DAG toolbar")
	}
	if regexp.MustCompile(`(?i)<select\b`).MatchString(indexHTML) {
		t.Fatal("index.html must contain zero native <select> elements")
	}
	for _, reqID := range []string{
		`id="popover-host"`,
		`id="project-filter-btn"`,
		`id="toggle-flow-sessions-btn"`,
		`id="flow-run-btn"`,
		`id="flow-filter-group"`,
		`id="flow-toolbar-run-actions"`,
		`id="flow-body"`,
		`id="flow-quick-bar"`,
		`id="flow-quick-proj-btn"`,
		`id="flow-quick-proj-label"`,
		`id="flow-quick-kind-agent"`,
		`id="flow-quick-kind-exec"`,
		`id="flow-quick-input"`,
		`id="flow-quick-run-btn"`,
		`id="mode-toggle"`,
		`id="queued-strip"`,
		`id="live-turn-node"`,
		`id="jump-live-btn"`,
		`id="sidebar-resizer"`,
		`id="file-drawer-resizer"`,
		`id="inspector-resizer"`,
		`id="dag-canvas"`,
		`id="now-divider"`,
		`id="nowBtn"`,
		`id="nowBtnLabel"`,
		`class="dag-canvas-stage"`,
		`data-action="scroll-to-now"`,
		`id="node-inspector"`,
		`id="view-settings"`,
		`id="settings-host"`,
		`id="bnav-sessions-badge"`,
		`data-view="settings"`,
	} {
		if !strings.Contains(indexHTML, reqID) {
			t.Fatalf("index.html missing required v8 element %s", reqID)
		}
	}
	liveIdx := strings.Index(indexHTML, `id="live-turn-node"`)
	inlineFlowIdx := strings.Index(indexHTML, `id="inline-flow-card"`)
	evCardIdx := strings.Index(indexHTML, `id="ev-card"`)
	if liveIdx < 0 || inlineFlowIdx < 0 || evCardIdx < 0 || liveIdx >= inlineFlowIdx || inlineFlowIdx >= evCardIdx {
		t.Fatalf("index.html must place #inline-flow-card after #live-turn-node and before #ev-card (live=%d inline=%d ev=%d)", liveIdx, inlineFlowIdx, evCardIdx)
	}
	flowChipRe := regexp.MustCompile(`(?ms)^\.event-flow-chip\s*\{([^}]*)\}`)
	fcm := flowChipRe.FindStringSubmatch(cleanCSS)
	if len(fcm) < 2 || !regexp.MustCompile(`border\s*:\s*none\s*;`).MatchString(fcm[1]) {
		t.Fatal("app.css .event-flow-chip must explicitly set border: none")
	}
	for _, btnSel := range []string{
		".btn", ".icon-btn", ".close-btn", ".status-pill-btn",
		".proj-switch-btn", ".phone-icon-btn", ".filter-dropdown-btn",
		".menu-item", ".mode-btn", ".ev-tab", ".trace-summary-btn", ".now-btn",
		".settings-nav-btn", ".theme-swatch", ".seg-btn", ".switch-btn", ".settings-picker-btn",
		".flow-builder-picker-btn", ".flow-dep-toggle",
	} {
		re := regexp.MustCompile(`(?ms)^` + regexp.QuoteMeta(btnSel) + `\s*\{([^}]*)\}`)
		m := re.FindStringSubmatch(cleanCSS)
		if len(m) < 2 || !regexp.MustCompile(`border\s*:\s*none\s*;`).MatchString(m[1]) {
			t.Fatalf("app.css borderless rule %s must explicitly set border: none", btnSel)
		}
	}
	for _, fbSel := range []string{
		".flow-builder-list",
		".flow-builder-card.kind-exec",
		".flow-builder-card.kind-select",
		".flow-builder-row",
		".settings-retention-ctrl",
		".settings-hours-input",
		".settings-unit",
	} {
		if !strings.Contains(cleanCSS, fbSel) {
			t.Fatalf("app.css missing required selector %s", fbSel)
		}
	}
	if len(extractMediaBlocks(cleanCSS, "(max-width: 720px)")) == 0 {
		t.Fatal("app.css missing responsive @media (max-width: 720px) block for retention controls")
	}
	if !strings.Contains(cleanCSS, "body.is-resizing iframe") || !strings.Contains(cleanCSS, "pointer-events: none") {
		t.Fatal("app.css must disable iframe pointer-events while resizing splitters")
	}
	if m := regexp.MustCompile(`(?i)\btransition(?:-property)?\s*:[^;{}]*\ball\b`).FindString(cleanCSS); m != "" {
		t.Fatalf("app.css must contain zero 'transition: all' declarations, found %q", m)
	}
	if len(extractMediaBlocks(cleanCSS, "(prefers-reduced-motion: reduce)")) == 0 {
		t.Fatal("app.css missing @media (prefers-reduced-motion: reduce) block")
	}

	for _, tone := range []string{"aqua", "yellow", "blue", "orange", "green", "purple", "red", "neutral"} {
		sel := fmt.Sprintf(`.monogram[data-tone="%s"]`, tone)
		if !strings.Contains(cleanCSS, sel) {
			t.Fatalf("app.css missing required monogram selector %s", sel)
		}
	}
	if !strings.Contains(indexHTML, `data-tone="neutral"`) {
		t.Fatal("index.html missing [GN] General neutral monogram data-tone=\"neutral\"")
	}
	phoneMediaBlocks := extractMediaBlocks(cleanCSS, "(max-width: 640px)")
	if len(phoneMediaBlocks) == 0 {
		t.Fatal("app.css missing Phone @media (max-width: 640px) block")
	}
	phoneMediaCSS := strings.Join(phoneMediaBlocks, "\n")
	bottomNavRe := regexp.MustCompile(`(?m)^\s*\.bottom-nav\s*\{([^}]*)\}`)
	bnm := bottomNavRe.FindStringSubmatch(phoneMediaCSS)
	if len(bnm) < 2 || !regexp.MustCompile(`grid-template-columns\s*:\s*repeat\(\s*5\s*,\s*minmax\(\s*0\s*,\s*1fr\s*\)\s*\)\s*;`).MatchString(bnm[1]) {
		t.Fatal("app.css Phone @media (max-width: 640px) .bottom-nav must use grid-template-columns: repeat(5, minmax(0, 1fr))")
	}
	bnavBtnRe := regexp.MustCompile(`(?m)^\s*\.bnav-btn\s*\{([^}]*)\}`)
	bbm := bnavBtnRe.FindStringSubmatch(phoneMediaCSS)
	if len(bbm) < 2 || !regexp.MustCompile(`min-height\s*:\s*44px\s*;`).MatchString(bbm[1]) {
		t.Fatal("app.css Phone @media (max-width: 640px) .bnav-btn must set min-height: 44px")
	}
	// P2-1: Phone @media (max-width: 640px) 44px button touch target selector must include #view-settings.
	touchBtnRe := regexp.MustCompile(`(?m)^\s*:is\(([^)]*)\)\s*:is\(\s*\.btn\s*,\s*\.filter-pill\s*\)\s*\{([^}]*)\}`)
	tbm := touchBtnRe.FindStringSubmatch(phoneMediaCSS)
	if len(tbm) < 3 ||
		!strings.Contains(tbm[1], "#view-settings") ||
		!regexp.MustCompile(`min-height\s*:\s*44px\s*;`).MatchString(tbm[2]) {
		t.Fatal("app.css Phone @media (max-width: 640px) 44px button touch target selector must include #view-settings with min-height: 44px")
	}
	if !strings.Contains(cleanCSS, "@media (pointer: coarse) and (min-width: 641px)") {
		t.Fatal("app.css missing Tablet Touch @media (pointer: coarse) and (min-width: 641px) block")
	}

	queuedRe := regexp.MustCompile(`(?s)\.dag-node\.queued\s*\{([^}]*)\}`)
	qm := queuedRe.FindStringSubmatch(cleanCSS)
	if len(qm) < 2 {
		t.Fatal("app.css missing .dag-node.queued rule")
	}
	if !regexp.MustCompile(`opacity\s*:\s*1(?:\.0+)?\s*;`).MatchString(qm[1]) {
		t.Fatalf(".dag-node.queued must explicitly set opacity: 1, got %q", qm[1])
	}
	if !regexp.MustCompile(`border-style\s*:\s*dashed\s*;`).MatchString(qm[1]) {
		t.Fatalf(".dag-node.queued must set border-style: dashed, got %q", qm[1])
	}

	// 3. Unit-aware font-size >= 11.5px audit across CSS and inline styles in HTML/JS.
	var fsViolations []string
	fsViolations = append(fsViolations, auditFontSizes("app.css", cleanCSS)...)
	inlineStyleRe := regexp.MustCompile(`(?i)style\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	inlineAuditTargets := map[string]string{"index.html": indexHTML}
	for scriptRel, content := range jsAssets {
		inlineAuditTargets[scriptRel] = content
	}
	for name, content := range inlineAuditTargets {
		for _, m := range inlineStyleRe.FindAllStringSubmatch(content, -1) {
			styleStr := m[1]
			if styleStr == "" {
				styleStr = m[2]
			}
			if strings.Contains(strings.ToLower(styleStr), "font-size") {
				fsViolations = append(fsViolations, auditFontSizes(name, styleStr)...)
			}
		}
	}
	if len(fsViolations) > 0 {
		t.Fatalf("font-size < 11.5px violations:\n%s", strings.Join(fsViolations, "\n"))
	}

	// 4. Exact 28-token :root parity.
	tokens := parseRootTokens(t, appCSS)
	for name, wantVal := range expectedEverforestTokens {
		gotVal, ok := tokens[name]
		if !ok {
			t.Fatalf("app.css :root missing token %s", name)
		}
		if !strings.EqualFold(gotVal, wantVal) {
			t.Fatalf("app.css token %s = %q, want %q", name, gotVal, wantVal)
		}
	}
	for name := range tokens {
		if name == "--font-ui" || name == "--font-mono" {
			continue
		}
		if _, ok := expectedEverforestTokens[name]; !ok {
			t.Fatalf("unexpected custom property in app.css :root: %s", name)
		}
	}

	// 5. Complete W3C WCAG 2.1 contrast matrix (all 8 normative groups from test-plan.md §2.6).
	type contrastCheck struct {
		fg, bg string
		min    float64
	}
	checks := []contrastCheck{
		// Group 1: --ef-fg on bg0..bg3
		{"--ef-fg", "--ef-bg0", 11.7},
		{"--ef-fg", "--ef-bg1", 9.9},
		{"--ef-fg", "--ef-bg2", 8.3},
		{"--ef-fg", "--ef-bg3", 6.65},
		// Group 2: --ef-fg-dim on bg0..bg3
		{"--ef-fg-dim", "--ef-bg0", 9.4},
		{"--ef-fg-dim", "--ef-bg1", 8.0},
		{"--ef-fg-dim", "--ef-bg2", 6.7},
		{"--ef-fg-dim", "--ef-bg3", 5.4},
		// Group 3: --ef-fg-mute on bg0..bg2
		{"--ef-fg-mute", "--ef-bg0", 6.85},
		{"--ef-fg-mute", "--ef-bg1", 5.8},
		{"--ef-fg-mute", "--ef-bg2", 4.85},
		// Group 4: --ef-fg-on-accent on --ef-green
		{"--ef-fg-on-accent", "--ef-green", 10.6},
		// Group 5: 7 semantic accents on bg0..bg2
		{"--ef-green", "--ef-bg0", 7.05}, {"--ef-green", "--ef-bg1", 6.0}, {"--ef-green", "--ef-bg2", 5.0},
		{"--ef-aqua", "--ef-bg0", 7.05}, {"--ef-aqua", "--ef-bg1", 6.0}, {"--ef-aqua", "--ef-bg2", 5.0},
		{"--ef-blue", "--ef-bg0", 7.05}, {"--ef-blue", "--ef-bg1", 6.0}, {"--ef-blue", "--ef-bg2", 5.0},
		{"--ef-yellow", "--ef-bg0", 7.05}, {"--ef-yellow", "--ef-bg1", 6.0}, {"--ef-yellow", "--ef-bg2", 5.0},
		{"--ef-orange", "--ef-bg0", 7.05}, {"--ef-orange", "--ef-bg1", 6.0}, {"--ef-orange", "--ef-bg2", 5.0},
		{"--ef-red", "--ef-bg0", 7.05}, {"--ef-red", "--ef-bg1", 6.0}, {"--ef-red", "--ef-bg2", 5.0},
		{"--ef-purple", "--ef-bg0", 7.05}, {"--ef-purple", "--ef-bg1", 6.0}, {"--ef-purple", "--ef-bg2", 5.0},
		// Group 6: all 8 opaque --ef-tint-* pairs
		{"--ef-green", "--ef-tint-green", 7.35},
		{"--ef-aqua", "--ef-tint-aqua", 7.1},
		{"--ef-blue", "--ef-tint-blue", 7.0},
		{"--ef-yellow", "--ef-tint-yellow", 8.45},
		{"--ef-fg", "--ef-tint-yellow", 9.8},
		{"--ef-fg-dim", "--ef-tint-yellow", 7.9},
		{"--ef-orange", "--ef-tint-orange", 6.7},
		{"--ef-red", "--ef-tint-red", 6.45},
		{"--ef-purple", "--ef-tint-purple", 7.0},
		{"--ef-fg", "--ef-tint-neutral", 8.9},
		// Group 7: --border-ctrl on bg0, bg1
		{"--border-ctrl", "--ef-bg0", 3.7},
		{"--border-ctrl", "--ef-bg1", 3.15},
	}
	for _, c := range checks {
		ratio := wcagContrast(t, tokens[c.fg], tokens[c.bg])
		if ratio < c.min {
			t.Errorf("WCAG contrast %s (%s) on %s (%s) = %.2f:1, want >= %.2f:1",
				c.fg, tokens[c.fg], c.bg, tokens[c.bg], ratio, c.min)
		}
	}

	// Verify --ef-fg-mute is never paired as text color on --ef-bg3.
	ruleRe := regexp.MustCompile(`(?s)([^{}]+)\{([^{}]+)\}`)
	for _, rm := range ruleRe.FindAllStringSubmatch(cleanCSS, -1) {
		body := strings.ToLower(rm[2])
		if strings.Contains(body, "var(--ef-bg3)") && regexp.MustCompile(`(^|[;\s])color\s*:\s*var\(--ef-fg-mute\)`).MatchString(body) {
			t.Fatalf("forbidden --ef-fg-mute text on --ef-bg3 in rule %q", strings.TrimSpace(rm[1]))
		}
	}

	// Group 8: :focus-visible uses 1.5px solid var(--ef-aqua), zero pure-white focus outlines.
	focusFound := false
	for _, rm := range ruleRe.FindAllStringSubmatch(cleanCSS, -1) {
		sel := strings.TrimSpace(rm[1])
		body := strings.ToLower(rm[2])
		if !strings.Contains(sel, ":focus-visible") {
			continue
		}
		if strings.Contains(body, "#fff") || strings.Contains(body, "#ffffff") {
			t.Fatalf("pure-white focus outline forbidden in rule %q", sel)
		}
		if regexp.MustCompile(`outline\s*:\s*1\.5px\s+solid\s+var\(--ef-aqua\)`).MatchString(body) {
			focusFound = true
		}
	}
	if !focusFound {
		t.Fatal("app.css missing :focus-visible rule with 'outline: 1.5px solid var(--ef-aqua)'")
	}

	// 6. Zero Part II leakage across embedded assets (plus self-tests for plamo & forgejo-ops).
	for _, probe := range []string{"plamo", "forgejo-ops"} {
		matched := false
		for _, tok := range bannedPartIITokens {
			if strings.Contains(probe, tok) {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("bannedPartIITokens self-test failed to flag %q", probe)
		}
	}
	for name, content := range allAssets {
		lower := strings.ToLower(content)
		for _, tok := range bannedPartIITokens {
			if strings.Contains(lower, tok) {
				t.Fatalf("embedded %s contains forbidden Part II token %q", name, tok)
			}
		}
	}
}

func TestEmbeddedSPAJSBehaviorSmoke(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()
	tmpDir := t.TempDir()
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, err := fs.ReadFile(staticFS, scriptRel)
		if err != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, err)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, err)
		}
		if err := os.WriteFile(dst, jsBytes, 0o600); err != nil {
			t.Fatalf("write %s: %v", scriptRel, err)
		}
		scriptPaths = append(scriptPaths, dst)
	}
	// Run all classic SPA scripts in ScriptLoadOrder inside a lightweight Node vm harness checking
	// init hydration, 1-row Phone meta strip, lazy draft 0-POST guarantee, handoff 2.5s cancel,
	// 409 disable, and XSS escaping.
	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');

const scriptFiles = process.argv.slice(2);

function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}

function makeEl(id, tag = 'div') {
  const attrs = new Map();
  const elListeners = {};
  return {
    id, tagName: tag.toUpperCase(), value: '', innerHTML: '', textContent: '', hidden: false,
    disabled: false, style: { setProperty() {} }, dataset: {}, scrollTop: 0, scrollLeft: 0, scrollHeight: 0, scrollWidth: 0, clientHeight: 400, clientWidth: 800,
    classList: makeClassList(), className: '',
    scrollTo(opts) {
      if (opts && typeof opts === 'object') {
        if (typeof opts.left === 'number') this.scrollLeft = opts.left;
        if (typeof opts.top === 'number') this.scrollTop = opts.top;
      }
    },
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    hasAttribute(k) { return attrs.has(k); },
    addEventListener(ev, fn) { elListeners[ev] = elListeners[ev] || []; elListeners[ev].push(fn); },
    removeEventListener() {},
    dispatch(ev, payload) { (elListeners[ev] || []).forEach(fn => fn(payload || {})); },
    focus() {}, select() {}, click() { (elListeners.click || []).forEach(fn => fn({ currentTarget: this, target: this })); },
    contains(other) { return other === this; },
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 0, right: 276, top: 0, bottom: 100, width: 276, height: 100 }; },
    scrollIntoView() {}
  };
}

const elements = new Map();
const getEl = (id) => {
  if (!elements.has(id)) elements.set(id, makeEl(id));
  return elements.get(id);
};

const listeners = {};
const calls = [];
const wsInstances = [];
let pendingTimers = [];
let nextTimer = 1;
let bootstrapOverride = null;
let sessionsListOverride = null;
let deletedSessionIds = new Set();
let createSessionCounter = 0;
let failNextMessagesPost = false;

const sessionOrigin = {
  id: 's-origin', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
  accent_token: 'aqua', title: 'Flow Origin Chat', mode: 'act', unattended_mode: false,
  source: 'web', active_flow_run_id: 'f-1', flow_node_id: null,
  role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', effort: 'high', attention_state: 'idle', turn_count: 2, updated_at: 950
};

const sessionFlowWorker = {
  id: 's-flow-worker', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
  accent_token: 'aqua', title: 'Flow Worker Node n1', mode: 'act', unattended_mode: false,
  source: 'flow', active_flow_run_id: 'f-1', flow_node_id: 'n1',
  role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', effort: 'high', attention_state: 'running', turn_count: 1, updated_at: 980
};

const fixtureAvailableModels = [
  {
    model_id: 'model-a', display_name: 'Model A', engine_id: 'eng-1', behavior_profile_id: 'prof-a',
    efforts: ['low', 'medium', 'high', 'xhigh'], default_effort: 'high', supports_mid_turn_steer: true, vision: true
  },
  {
    model_id: 'model-b', display_name: 'Model B', engine_id: 'eng-2', behavior_profile_id: 'prof-a',
    efforts: [], default_effort: '', supports_mid_turn_steer: false, vision: false
  }
];

const fixtureBootstrap = {
  projects: [
    { id: 'proj-a', monogram: 'ALP', display_name: 'alpha', accent_token: 'aqua', pinned_rank: 1, session_count: 3, needs_attention_count: 1 },
    { id: 'proj-b', monogram: 'BET', display_name: 'beta', accent_token: 'blue', pinned_rank: 2, session_count: 0, needs_attention_count: 0 }
  ],
  general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 1, needs_attention_count: 0 },
  workers_summary: { warm: 1, max_warm: 3, running: 1 },
  quota: [{ allowed: true, bucket: 'default', remaining_ratio: 0.9, quota_warning: false }],
  offload_leases: [],
  available_models: fixtureAvailableModels,
  sessions: {
    needs_attention: [{
      id: 's-ho', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
      accent_token: 'aqua', title: '<script>alert(1)</script>', mode: 'act', unattended_mode: false,
      source: 'web', active_flow_run_id: null, flow_node_id: null,
      role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', effort: 'high', attention_state: 'handoff', turn_count: 1, updated_at: 1000
    }],
    active_now: [sessionFlowWorker],
    recent: [
      {
        id: 's-gn', primary_project_id: null, linked_project_ids: [], monogram: 'GN', display_name: 'General',
        accent_token: 'neutral', title: 'Scratch notes', mode: 'act', unattended_mode: false,
        source: 'web', active_flow_run_id: null, flow_node_id: null,
        role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', effort: 'high', attention_state: 'idle', turn_count: 1, updated_at: 900
      },
      sessionOrigin
    ]
  },
  active_flows: [{ id: 'f-1', title: 'Linear Pipeline', current_wave: 2, total_waves: 4, status: 'running', created_at: 100 }],
  events_delta: [],
  latest_seq: 5
};

function currentBootstrapPayload() {
  const filterLive = (arr) => arr.filter(s => !deletedSessionIds.has(s.id));
  const base = {
    ...fixtureBootstrap,
    sessions: {
      needs_attention: filterLive(fixtureBootstrap.sessions.needs_attention),
      active_now: filterLive(fixtureBootstrap.sessions.active_now),
      recent: filterLive(fixtureBootstrap.sessions.recent)
    }
  };
  return bootstrapOverride ? bootstrapOverride(base) : base;
}

const flowF1 = {
  id: 'f-1', title: 'Linear Pipeline', primary_project_id: 'proj-a', origin_session_id: 's-origin',
  current_wave: 2, total_waves: 4, status: 'running', created_at: 100,
  nodes: [
    { id: 'n1', kind: 'agent', project_id: 'proj-a', wave_index: 1, title: 'Plan', status: 'done', resolution_state: 'unresolved', completed_order: 1, worker_session_id: 's-flow-worker' },
    { id: 'n2', kind: 'exec', project_id: 'proj-a', wave_index: 2, title: 'Build', status: 'running', resolution_state: 'unresolved' },
    { id: 'n3', kind: 'agent', project_id: 'proj-a', wave_index: 3, title: 'Test', status: 'pending', resolution_state: 'unresolved' },
    { id: 'n4', kind: 'exec', project_id: 'proj-a', wave_index: 4, title: 'Deploy', status: 'pending', resolution_state: 'unresolved' }
  ],
  edges: [
    { from: 'n1', to: 'n2' },
    { from: 'n2', to: 'n3' },
    { from: 'n3', to: 'n4' }
  ]
};

const flowF2 = {
  id: 'f-2', title: 'Cancelled Run', primary_project_id: 'proj-a', origin_session_id: null,
  current_wave: 2, total_waves: 2, status: 'cancelled', created_at: 200,
  nodes: [
    { id: 'n-infra', kind: 'exec', project_id: 'proj-a', wave_index: 1, title: 'InfraStep', status: 'infra_error', resolution_state: 'unresolved' },
    { id: 'n-cancel', kind: 'agent', project_id: 'proj-a', wave_index: 2, title: 'CancelStep', status: 'canceled', resolution_state: 'unresolved' },
    { id: 'n-skip', kind: 'agent', project_id: 'proj-a', wave_index: 2, title: 'SkipStep', status: 'skipped', resolution_state: 'unresolved' }
  ],
  edges: [
    { from: 'n-infra', to: 'n-cancel' },
    { from: 'n-infra', to: 'n-skip' }
  ]
};

const flowF3 = {
  id: 'f-3', title: 'Branching DAG', primary_project_id: 'proj-b', origin_session_id: null,
  current_wave: 2, total_waves: 3, status: 'running', created_at: 300,
  nodes: [
    { id: 'b1', kind: 'agent', project_id: 'proj-b', wave_index: 1, title: 'Split', status: 'done', resolution_state: 'unresolved', completed_order: 1 },
    { id: 'b2a', kind: 'agent', project_id: 'proj-b', wave_index: 2, title: 'Branch A', status: 'done', resolution_state: 'unresolved', completed_order: 2 },
    { id: 'b2b', kind: 'exec', project_id: 'proj-b', wave_index: 2, title: 'Branch B', status: 'running', resolution_state: 'unresolved' },
    { id: 'b3', kind: 'exec', project_id: 'proj-b', wave_index: 3, title: 'Merge', status: 'pending', resolution_state: 'unresolved' }
  ],
  edges: [
    { from: 'b1', to: 'b2a' },
    { from: 'b1', to: 'b2b' },
    { from: 'b2a', to: 'b3' },
    { from: 'b2b', to: 'b3' },
    { from: 'b1', to: 'b3' }
  ]
};

const storageMap = new Map();
const ctx = {
  console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
  localStorage: { getItem: (k) => (storageMap.has(k) ? storageMap.get(k) : null), setItem: (k, v) => { storageMap.set(k, String(v)); } },
  navigator: { clipboard: { writeText: async () => {} } },
  WebSocket: class FakeWS {
    constructor(url) {
      calls.push({ kind: 'ws', url });
      this.url = url;
      this.readyState = 1;
      this.closed = 0;
      this.handlers = {};
      wsInstances.push(this);
    }
    addEventListener(ev, fn) {
      this.handlers[ev] = this.handlers[ev] || [];
      this.handlers[ev].push(fn);
    }
    emit(ev, payload) {
      (this.handlers[ev] || []).forEach(fn => fn(payload));
    }
    close() {
      this.closed++;
      this.readyState = 3;
      this.emit('close', {});
    }
  },
  IntersectionObserver: class FakeIO {
    observe() {}
    disconnect() {}
  },
  setTimeout: (fn, ms) => { const id = nextTimer++; pendingTimers.push({ id, fn, ms }); return id; },
  clearTimeout: (id) => { pendingTimers = pendingTimers.filter(t => t.id !== id); },
  setInterval: () => 1,
  clearInterval: () => {},
  fetch: async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    const body = opts && opts.body;
    calls.push({ kind: 'fetch', method, url, body });
    const makeResp = (status, obj) => ({
      ok: status >= 200 && status < 300,
      status,
      headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
      json: async () => obj,
      text: async () => JSON.stringify(obj)
    });
    if (url.startsWith('/api/v1/bootstrap')) return makeResp(200, currentBootstrapPayload());
    if (url === '/api/v1/ops') return makeResp(200, {
      incidents: [], reversible_facts: [], knowledge_flags: { stale_terms: [], grandfathered_skills: [] },
      engine_inspector: {
        engines: {
          'eng-1': { Command: 'fake-acp', SupportsMidTurnSteer: true },
          'eng-2': { Command: 'fake-acp-2', SupportsMidTurnSteer: false }
        },
        routing: {
          Roles: {
            implementer: { Engine: 'eng-1', Model: 'model-a', BehaviorProfile: 'prof-a' },
            reviewer: { Engine: 'eng-2', Model: 'model-b', BehaviorProfile: 'prof-a' }
          }
        },
        profiles: { 'prof-a': { EditStrategy: { Mode: 'fuzzy_4stage', MaxSingleEditLines: 80 }, ContextPolicy: { HandoffThresholdPct: 70, PruneAfterTurns: 5 } } },
        audits: {},
        available_models: fixtureAvailableModels
      }
    });
    if (url.startsWith('/api/v1/sessions/s-ho?')) return makeResp(200, {
      session: fixtureBootstrap.sessions.needs_attention[0],
      events: [{ seq: 1, session_id: 's-ho', turn_seq: 1, layer: 1, kind: 'assistant_message', summary_text: '<b>hi</b>', created_at: 1000 }],
      checkpoints: [], prompt_queue: [],
      handoff_card: {
        id: 'card-1', session_id: 's-ho', status: 'pending', created_at: 1000,
        card: {
          card_id: 'card-1', title: 'Approve probe', reason: 'Need check',
          commands: [{ cmd: 'stat .', copyable: true, risk_badge: 'standard' }],
          verify_probe: { cmd: 'stat .' },
          quick_replies: [
            { id: 'ok', label: 'Confirm', reply_text: 'Go', intent: 'confirm', action_mode: 'send', run_verify_probe: true },
            { id: 'err', label: 'Log err', reply_text: 'Err: ', intent: 'error', action_mode: 'prefill_input', run_verify_probe: false }
          ]
        }
      }
    });
    if (url.startsWith('/api/v1/sessions/s-gn?')) return makeResp(200, {
      session: fixtureBootstrap.sessions.recent[0],
      events: [], checkpoints: [], prompt_queue: [], handoff_card: null
    });
    if (url.startsWith('/api/v1/sessions/s-origin?')) return makeResp(200, {
      session: sessionOrigin,
      events: [], checkpoints: [], prompt_queue: [], handoff_card: null
    });
    if (url.startsWith('/api/v1/sessions/s-flow-worker?')) return makeResp(200, {
      session: sessionFlowWorker,
      events: [], checkpoints: [], prompt_queue: [], handoff_card: null
    });
    if (url === '/api/v1/sessions/s-ho/evidence') return makeResp(404, { error: { code: 'not_found', message: 'none' } });
    if (url === '/api/v1/sessions/s-gn/evidence') return makeResp(404, { error: { code: 'not_found', message: 'none' } });
    if (url === '/api/v1/sessions/s-origin/evidence') return makeResp(404, { error: { code: 'not_found', message: 'none' } });
    if (url === '/api/v1/sessions/s-flow-worker/evidence') return makeResp(404, { error: { code: 'not_found', message: 'none' } });
    if (url === '/api/v1/sessions/s-gn' && method === 'DELETE') {
      deletedSessionIds.add('s-gn');
      return makeResp(200, { deleted: true });
    }
    if (url.startsWith('/api/v1/sessions/') && url.endsWith('/model') && method === 'PATCH') {
      const sid = url.split('/')[4];
      const parsed = JSON.parse(body || '{}');
      const allS = [...fixtureBootstrap.sessions.needs_attention, ...fixtureBootstrap.sessions.active_now, ...fixtureBootstrap.sessions.recent];
      const sess = allS.find(s => s.id === sid) || fixtureBootstrap.sessions.needs_attention[0];
      const kvPreserved = (!parsed.model_id || parsed.model_id === sess.model_id) && (!parsed.engine_id || parsed.engine_id === sess.engine_id);
      if (parsed.model_id) sess.model_id = parsed.model_id;
      if (parsed.engine_id) sess.engine_id = parsed.engine_id;
      if (parsed.behavior_profile_id) sess.behavior_profile_id = parsed.behavior_profile_id;
      if (parsed.effort !== undefined) sess.effort = parsed.effort;
      return makeResp(200, {
        session_id: sess.id,
        model_id: sess.model_id,
        engine_id: sess.engine_id,
        behavior_profile_id: sess.behavior_profile_id || 'prof-a',
        effort: sess.effort || '',
        kv_preserved: kvPreserved
      });
    }
    if (url.startsWith('/api/v1/sessions/') && method === 'PATCH' && !url.includes('/model') && !url.includes('/project')) {
      const sid = url.split('/').pop();
      const parsed = JSON.parse(body || '{}');
      const allS = [...fixtureBootstrap.sessions.needs_attention, ...fixtureBootstrap.sessions.recent];
      const sess = allS.find(s => s.id === sid) || fixtureBootstrap.sessions.needs_attention[0];
      if (parsed.title) sess.title = parsed.title;
      if (parsed.mode) sess.mode = parsed.mode;
      if (parsed.unattended_mode !== undefined) sess.unattended_mode = Boolean(parsed.unattended_mode);
      if (parsed.attention_state) {
        sess.attention_state = parsed.attention_state;
        sess.archived = parsed.attention_state === 'archived';
      }
      return makeResp(200, sess);
    }
    if (url === '/api/v1/sessions/s-origin/messages' && method === 'POST') {
      return makeResp(202, { delivery: 'send', status: 'accepted', event_seq: 111 });
    }
    if (url === '/api/v1/sessions/s-ho/messages' && method === 'POST') {
      if (failNextMessagesPost) {
        failNextMessagesPost = false;
        return makeResp(500, { error: { code: 'temp_fail', message: 'transient send failure' } });
      }
      return makeResp(202, { delivery: 'send', status: 'accepted', event_seq: 99 });
    }
    if (url.startsWith('/api/v1/sessions?')) {
      if (sessionsListOverride) return makeResp(200, sessionsListOverride(url));
      const allLive = [
        ...fixtureBootstrap.sessions.needs_attention,
        ...fixtureBootstrap.sessions.active_now,
        ...fixtureBootstrap.sessions.recent
      ].filter(s => !deletedSessionIds.has(s.id));
      const filtered = url.includes('exclude_flow=true')
        ? allLive.filter(s => s.source !== 'flow' && !s.flow_node_id)
        : allLive;
      return makeResp(200, { sessions: filtered });
    }
    if (url === '/api/v1/sessions' && method === 'POST') {
      const parsed = JSON.parse(body || '{}');
      const id = 's-created-' + (++createSessionCounter);
      const created = {
        id, primary_project_id: parsed.primary_project_id || null, linked_project_ids: parsed.linked_project_ids || [],
        monogram: parsed.primary_project_id ? 'ALP' : 'GN', display_name: parsed.primary_project_id ? 'alpha' : 'General',
        accent_token: parsed.primary_project_id ? 'aqua' : 'neutral', title: parsed.title || 'Created',
        mode: parsed.mode || 'act', unattended_mode: Boolean(parsed.unattended_mode),
        role_id: parsed.role_id || 'implementer',
        engine_id: parsed.engine_id || (parsed.role_id === 'reviewer' ? 'eng-2' : 'eng-1'),
        model_id: parsed.model_id || (parsed.role_id === 'reviewer' ? 'model-b' : 'model-a'),
        behavior_profile_id: parsed.behavior_profile_id || 'prof-a',
        effort: parsed.effort || '',
        attention_state: 'idle', turn_count: 1, updated_at: 2000
      };
      fixtureBootstrap.sessions.recent.push(created);
      return makeResp(201, created);
    }
    if (url.startsWith('/api/v1/sessions/s-created-') && url.endsWith('/messages') && method === 'POST') {
      if (failNextMessagesPost) {
        failNextMessagesPost = false;
        return makeResp(500, { error: { code: 'temp_fail', message: 'transient send failure' } });
      }
      return makeResp(200, { delivery: 'send' });
    }
    if (url.startsWith('/api/v1/sessions/s-created-') && url.includes('?after_seq=')) {
      const sid = url.split('?')[0].split('/').pop();
      const sess = fixtureBootstrap.sessions.recent.find(s => s.id === sid) || fixtureBootstrap.sessions.recent[0];
      return makeResp(200, { session: sess, events: [], checkpoints: [], prompt_queue: [], handoff_card: null });
    }
    if (url.startsWith('/api/v1/sessions/s-created-') && url.endsWith('/evidence')) {
      return makeResp(404, { error: { code: 'not_found', message: 'none' } });
    }
    if (url.startsWith('/api/v1/sessions/') && url.includes('/files?')) {
      return makeResp(200, {
        session_id: 's-ho',
        root: { id: 'worktree', label: 'alpha', monogram: 'ALP', accent_token: 'aqua', path: '/tmp/alpha', read_only: false },
        roots: [{ id: 'worktree', label: 'alpha', monogram: 'ALP', accent_token: 'aqua', path: '/tmp/alpha', read_only: false }],
        path: '/tmp/alpha',
        rel_path: '',
        parent_rel: '',
        entries: [
          { name: 'docs', path: '/tmp/alpha/docs', rel_path: 'docs', is_dir: true, size: 0, kind: 'dir' },
          { name: 'README.md', path: '/tmp/alpha/README.md', rel_path: 'README.md', is_dir: false, size: 42, kind: 'markdown' },
          { name: 'mock.html', path: '/tmp/alpha/mock.html', rel_path: 'mock.html', is_dir: false, size: 120, kind: 'html' }
        ]
      });
    }
    if (url.startsWith('/api/v1/sessions/') && url.includes('/file?')) {
      if (url.includes('mock.html')) {
        return makeResp(200, {
          session_id: 's-ho',
          path: '/tmp/alpha/mock.html',
          rel_path: 'mock.html',
          name: 'mock.html',
          size: 120,
          kind: 'html',
          mime_type: 'text/html; charset=utf-8',
          content: '<html><body>ok</body></html>',
          raw_url: '/api/v1/sessions/s-ho/file/raw?path=%2Ftmp%2Falpha%2Fmock.html&mode=download',
          preview_url: '/api/v1/sessions/s-ho/file/raw?path=%2Ftmp%2Falpha%2Fmock.html&mode=preview'
        });
      }
      return makeResp(200, {
        session_id: 's-ho',
        path: '/tmp/alpha/README.md',
        rel_path: 'README.md',
        name: 'README.md',
        size: 42,
        kind: 'markdown',
        mime_type: 'text/markdown; charset=utf-8',
        content: '# Doc Title\n\nSee [mock](mock.html) and [bad](javascript:alert(1)).\n',
        raw_url: '/api/v1/sessions/s-ho/file/raw?path=%2Ftmp%2Falpha%2FREADME.md&mode=download',
        preview_url: ''
      });
    }
    if (url === '/api/v1/flows?include_graph=true') return makeResp(200, {
      flows: [flowF3, flowF2, flowF1]
    });
    if (url === '/api/v1/flows') return makeResp(200, {
      flows: [
        { id: 'f-3', title: 'Branching DAG', current_wave: 2, total_waves: 3, status: 'running', created_at: 300 },
        { id: 'f-2', title: 'Cancelled Run', current_wave: 2, total_waves: 2, status: 'cancelled', created_at: 200 },
        { id: 'f-1', title: 'Linear Pipeline', current_wave: 2, total_waves: 4, status: 'running', created_at: 100 }
      ]
    });
    if (url === '/api/v1/flows/f-1') return makeResp(200, flowF1);
    if (url === '/api/v1/flows/f-2') return makeResp(200, flowF2);
    if (url === '/api/v1/flows/f-3') return makeResp(200, flowF3);
    return makeResp(200, {});
  },
  document: {
    readyState: 'complete',
    body: { classList: makeClassList() },
    getElementById: getEl,
    querySelectorAll: () => [],
    addEventListener: (ev, fn) => { listeners[ev] = listeners[ev] || []; listeners[ev].push(fn); }
  },
  window: {
    innerWidth: 412, innerHeight: 915,
    location: { protocol: 'http:', host: '127.0.0.1:8790' },
    visualViewport: { height: 915, addEventListener() {} },
    addEventListener() {}
  }
};

vm.createContext(ctx);
for (const scriptPath of scriptFiles) {
  vm.runInContext(fs.readFileSync(scriptPath, 'utf8'), ctx, { filename: scriptPath });
}

async function flush(ticks = 12) {
  for (let i = 0; i < ticks; i++) {
    await new Promise(r => setImmediate(r));
  }
}

(async () => {
  await flush(12);

  // Verify dynamic bootstrap + WS after_seq=5 + XSS escaping.
  assert(calls.some(c => c.kind === 'fetch' && c.url === '/api/v1/bootstrap?after_seq=0'), 'bootstrap fetched');
  assert(calls.some(c => c.kind === 'ws' && c.url === 'ws://127.0.0.1:8790/api/v1/stream?after_seq=5'), 'ws opened with after_seq=5');
  assert(!getEl('sidebar-sections').innerHTML.includes('<script>alert(1)</script>'), 'XSS script escaped in sidebar');
  assert(getEl('sidebar-sections').innerHTML.includes('&lt;script&gt;alert(1)&lt;/script&gt;'), 'escaped text preserved');

  // Verify default Phone meta strip is hidden (true 1-row composer).
  assert(!getEl('phone-meta-strip').classList.contains('show'), 'phone-meta-strip must be hidden in default state');

  // Verify default flow-session hiding: s-flow-worker hidden in desktop & phone sidebars while s-origin stays visible.
  assert.strictEqual(ctx.window.AceLab.state.hideFlowSessions, true, 'hideFlowSessions defaults to true');
  assert(!getEl('sidebar-sections').innerHTML.includes('Flow Worker Node n1'), 's-flow-worker hidden from desktop sidebar by default');
  assert(getEl('sidebar-sections').innerHTML.includes('Flow Origin Chat'), 's-origin (source=web with active_flow_run_id) stays visible in desktop sidebar');
  assert(!getEl('phone-sessions-host').innerHTML.includes('Flow Worker Node n1'), 's-flow-worker hidden from phone sidebar by default');
  assert(getEl('phone-sessions-host').innerHTML.includes('Flow Origin Chat'), 's-origin stays visible in phone sidebar');
  assert(getEl('toggle-flow-sessions-btn').innerHTML.includes('Flow +1'), 'desktop flow toggle shows hidden flow worker count');

  // Verify redesigned ungrouped flat 2D Flow DAG renders all 3 flows simultaneously with zero cluster boxes or inter-flow arrows.
  const initialDagHTML = getEl('dag-canvas').innerHTML;
  assert(!initialDagHTML.includes('flow-cluster'), 'ungrouped flat DAG renders zero .flow-cluster boxes');
  assert(!initialDagHTML.includes('flow-edge-inter'), 'ungrouped flat DAG renders zero inter-flow edges');
  assert(!initialDagHTML.includes('#1 → #2') && !initialDagHTML.includes('#2 → #3'), 'inter-flow sequence pill labels removed in flat DAG');
  assert(initialDagHTML.includes('data-run-id="f-1"') && initialDagHTML.includes('data-run-id="f-2"') && initialDagHTML.includes('data-run-id="f-3"'), 'all 3 flows rendered simultaneously as independent tracks on #dag-canvas');
  assert(initialDagHTML.includes('<marker') && initialDagHTML.includes('flow-edge-intra'), 'SVG markers and intra-flow edges rendered');
  assert(initialDagHTML.includes('Plan') && initialDagHTML.includes('Build') && initialDagHTML.includes('Deploy'), 'linear chain nodes rendered');
  assert(initialDagHTML.includes('Split') && initialDagHTML.includes('Branch A') && initialDagHTML.includes('Merge'), 'branching DAG nodes rendered');

  const clickHandlers = listeners.click || [];
  const inputHandlers = listeners.input || [];
  const changeHandlers = listeners.change || [];
  const keydownHandlers = listeners.keydown || [];
  const clickAction = (dataset) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-action]' ? { dataset } : null }
  }));
  const clickView = (view) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-view]' ? { dataset: { view }, classList: { contains: (c) => c === 'rail-btn' } } : null }
  }));

  // [P2-1] Preserve #ho-free-row.open and #ho-free-in.value across renderHandoffCard re-renders for same card.
  clickAction({ action: 'ho-open-free' });
  getEl('ho-free-row').classList.add('open');
  getEl('ho-free-in').value = 'typed handoff note';

  // [P1-1] Live WS out-of-order [13, 12], floor seq=5 ignore, loadBootstrap(true) cursor & events_delta ingestion, WS close on reconnect.
  assert(wsInstances.length === 1, 'initial WS instance tracked');
  const ws1 = wsInstances[0];
  bootstrapOverride = (b) => ({ ...b, latest_seq: 20, events_delta: [] });
  ws1.emit('message', { data: JSON.stringify({ type: 'event', seq: 13, session_id: 's-ho', turn_seq: 2, layer: 1, kind: 'assistant_message', summary: 'msg-13', created_at: 1100 }) });
  await flush(10);
  assert(calls.some(c => c.kind === 'fetch' && c.url === '/api/v1/bootstrap?after_seq=13'), 'loadBootstrap(true) uses after_seq=13, not 0');
  assert(getEl('timeline-host').innerHTML.includes('msg-13'), 'seq=13 appended to timeline');
  assert(getEl('handoff-card').innerHTML.includes('handoff-free open'), 'P2-1 ho-free-row stayed open across re-render');
  assert(getEl('handoff-card').innerHTML.includes('value="typed handoff note"'), 'P2-1 ho-free-in value preserved across re-render');

  // Out-of-order seq=12 must NOT be dropped even though lastSeq is 13 and bootstrap reported latest_seq=20.
  bootstrapOverride = (b) => ({
    ...b, latest_seq: 20,
    events_delta: [{ seq: 14, session_id: 's-ho', turn_seq: 2, layer: 1, kind: 'assistant_message', summary_text: 'msg-14', created_at: 1110 }]
  });
  ws1.emit('message', { data: JSON.stringify({ type: 'event', seq: 12, session_id: 's-ho', turn_seq: 2, layer: 1, kind: 'assistant_message', summary: 'msg-12', created_at: 1090 }) });
  ws1.emit('message', { data: JSON.stringify({ type: 'event', seq: 5, session_id: 's-ho', turn_seq: 1, layer: 1, kind: 'assistant_message', summary: 'stale-5', created_at: 1000 }) });
  await flush(10);
  const tl = getEl('timeline-host').innerHTML;
  assert(tl.includes('msg-12'), 'out-of-order seq=12 must not be dropped');
  assert(tl.includes('msg-14'), 'events_delta seq=14 ingested through same handler');
  assert(!tl.includes('stale-5'), 'snapshot floor seq=5 ignored');
  assert(tl.indexOf('msg-12') < tl.indexOf('msg-13') && tl.indexOf('msg-13') < tl.indexOf('msg-14'), 'timeline events ordered by seq');

  // Duplicate seq=14 replayed over WS must be deduplicated cleanly.
  const fetchesBeforeDup = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length;
  ws1.emit('message', { data: JSON.stringify({ type: 'event', seq: 14, session_id: 's-ho', turn_seq: 2, layer: 1, kind: 'assistant_message', summary: 'msg-14-dup', created_at: 1110 }) });
  await flush(6);
  assert(!getEl('timeline-host').innerHTML.includes('msg-14-dup'), 'duplicate seq=14 deduplicated');
  assert(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length === fetchesBeforeDup, 'duplicate WS frame skipped bootstrap refetch');

  // Reconnect closes previous WS instance and opens replacement with after_seq=14.
  bootstrapOverride = null;
  ws1.emit('message', { data: JSON.stringify({ type: 'reconnect_hint', retry_ms: 500 }) });
  const reconnectTimer = pendingTimers.find(t => t.ms === 500);
  assert(reconnectTimer, 'reconnect timer armed');
  pendingTimers = pendingTimers.filter(t => t.id !== reconnectTimer.id);
  reconnectTimer.fn();
  await flush(6);
  assert(ws1.closed === 1, 'previous WS closed before opening replacement');
  assert(wsInstances.length === 2, 'replacement WS opened');
  assert(wsInstances[1].url === 'ws://127.0.0.1:8790/api/v1/stream?after_seq=14', 'replacement WS uses after_seq=14 cursor');

  // Verify HandoffCard 2.5s cancellable probe countdown makes zero POST when canceled.
  clickAction({ action: 'ho-reply', replyId: 'ok' });
  assert(pendingTimers.some(t => t.ms === 2500), '2.5s probe timer armed');
  clickAction({ action: 'ho-cancel-probe' });
  assert(!pendingTimers.some(t => t.ms === 2500), 'probe timer canceled');
  assert(!calls.some(c => c.url && c.url.includes('/handoff-reply')), 'zero handoff-reply POST after cancel');

  // Verify 409 Conflict on handoff-reply disables card controls cleanly.
  const origFetch = ctx.fetch;
  ctx.fetch = async (url, opts) => {
    if (url.includes('/handoff-reply')) {
      calls.push({ kind: 'fetch', method: (opts && opts.method) || 'GET', url, body: opts && opts.body });
      return {
        ok: false, status: 409,
        headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
        json: async () => ({ error: { code: 'already_consumed', message: 'handoff card already answered' } }),
        text: async () => '{}'
      };
    }
    return origFetch(url, opts);
  };
  clickAction({ action: 'ho-reply', replyId: 'ok' });
  const probeTimer = pendingTimers.find(t => t.ms === 2500);
  assert(probeTimer, 'second 2.5s probe timer armed');
  pendingTimers = pendingTimers.filter(t => t.id !== probeTimer.id);
  probeTimer.fn();
  await flush(8);
  assert(calls.some(c => c.url && c.url.includes('/handoff-reply')), 'handoff-reply POST fired after timer');
  assert(getEl('handoff-card').classList.contains('consumed'), '409 marks handoff card consumed');
  assert(getEl('handoff-card').innerHTML.includes('disabled'), '409 disables handoff card controls');

  // [P1-2] Project filter preserves 3 sidebar buckets without querying /api/v1/sessions.
  const searchFetchesBeforeFilter = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/sessions?')).length;
  clickAction({ action: 'open-filter-menu' });
  assert(!getEl('popover-host').hidden && getEl('popover-host').innerHTML.includes('alpha'), 'project filter popover lists projects');
  clickAction({ action: 'set-project-filter', filter: 'ALP' });
  await flush(6);
  const sbFiltered = getEl('sidebar-sections').innerHTML;
  assert(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/sessions?')).length === searchFetchesBeforeFilter, 'project filter without search/archive keeps local buckets');
  assert(sbFiltered.includes('NEEDS ATTENTION'), 'NEEDS ATTENTION bucket preserved under project filter');
  assert(sbFiltered.includes('RECENT'), 'RECENT bucket preserved under project filter');
  assert(!sbFiltered.includes('<span>RESULTS</span>'), 'RESULTS flat mode not used under plain project filter');
  assert(!sbFiltered.includes('Scratch notes'), 'GN session filtered out under ALP project filter');

  // Reset filter to ALL, open Ctrl+K Quick Palette, check archive checkbox & type query.
  clickAction({ action: 'set-project-filter', filter: 'ALL' });
  await flush(6);
  sessionsListOverride = (url) => {
    if (url.includes('include_archive=true')) {
      const base = [
        ...fixtureBootstrap.sessions.needs_attention,
        ...fixtureBootstrap.sessions.recent,
        {
          id: 's-arch', primary_project_id: null, linked_project_ids: [], monogram: 'GN', display_name: 'General',
          accent_token: 'neutral', title: 'Archived Memo', mode: 'act', unattended_mode: false,
          role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', attention_state: 'archived', archived: true, turn_count: 1, updated_at: 500
        }
      ].filter(s => !deletedSessionIds.has(s.id));
      return { sessions: base };
    }
    return { sessions: [...fixtureBootstrap.sessions.needs_attention, ...fixtureBootstrap.sessions.recent].filter(s => !deletedSessionIds.has(s.id)) };
  };
  keydownHandlers.forEach(fn => fn({ ctrlKey: true, key: 'k', preventDefault() {} }));
  await flush(6);
  changeHandlers.forEach(fn => fn({ target: { id: 'palette-archive-cb', checked: true, dataset: {} } }));
  getEl('palette-search').value = 'Memo';
  inputHandlers.forEach(fn => fn({ target: { id: 'palette-search', value: 'Memo', dataset: {} } }));
  await flush(10);
  assert(calls.some(c => c.kind === 'fetch' && c.url.includes('/api/v1/sessions?') && c.url.includes('include_archive=true') && c.url.includes('exclude_flow=true') && c.url.includes('q=Memo')), 'palette queries /api/v1/sessions with include_archive=true, exclude_flow=true, and q=Memo');
  assert(getEl('palette-sessions').innerHTML.includes('Archived Memo'), 'palette populated with archived session');
  assert(!getEl('palette-sessions').innerHTML.includes('Flow Worker Node n1'), 's-flow-worker hidden in Ctrl+K palette while hideFlowSessions=true');
  clickAction({ action: 'close-modal' });

  // Delete s-gn while includeArchive=true and verify loadBootstrap refreshes searchResults.
  clickHandlers.forEach(fn => fn({ target: { closest: (sel) => sel === '.sess-row' ? { dataset: { sid: 's-gn' } } : null } }));
  await flush(10);
  clickAction({ action: 'delete-session' });
  await flush(12);
  assert(calls.some(c => c.kind === 'fetch' && c.method === 'DELETE' && c.url === '/api/v1/sessions/s-gn'), 'DELETE /api/v1/sessions/s-gn dispatched');
  assert(!getEl('sidebar-sections').innerHTML.includes('Scratch notes'), 'deleted session removed from refreshed search/archive sidebar');
  // Turn archive back off cleanly.
  changeHandlers.forEach(fn => fn({ target: { id: 'palette-archive-cb', checked: false, dataset: {} } }));
  await flush(6);

  // [P1-3] Verify lazy [+ New] draft triggers zero POST /api/v1/sessions and preserves non-default role_id + Phone meta strip.
  clickAction({ action: 'start-draft', projectId: '' });
  assert(!calls.some(c => c.method === 'POST' && c.url === '/api/v1/sessions'), 'lazy draft performs zero POSTs');
  assert(getEl('hdr-proj-btn').innerHTML.includes('data-tone="neutral"'), 'General draft uses neutral monogram');
  assert(!getEl('phone-meta-strip').classList.contains('show'), 'default draft hides phone-meta-strip');

  // Choose second catalog model (Model B / model-b, idx=1) and verify clean model dropdown (zero role suffixes).
  clickAction({ action: 'open-models' });
  await flush(6);
  const modelMenuHTML = getEl('popover-host').innerHTML;
  assert(modelMenuHTML.includes('Model A') && modelMenuHTML.includes('Model B'), 'model dropdown lists clean display names');
  assert(!modelMenuHTML.includes('(implementer)') && !modelMenuHTML.includes('(reviewer)') && !modelMenuHTML.includes('(architect)') && !modelMenuHTML.includes('(fast)'), 'model dropdown must not contain role suffixes');
  clickAction({ action: 'apply-model', idx: '1' });
  await flush(4);
  assert(getEl('phone-meta-strip').classList.contains('show'), 'non-default draft model reveals phone-meta-strip');
  assert(getEl('phone-meta-chip').innerHTML.includes('Model B'), 'phone-meta-chip displays chosen Model B');
  assert.strictEqual(getEl('effort-btn').hidden, true, 'effort-btn hidden when effortless model-b is selected');

  // Materialize draft with non-default model and verify POST sends model_id, engine_id, behavior_profile_id, effort.
  getEl('chat-in').value = 'Hello model b';
  clickAction({ action: 'send-msg', delivery: 'send' });
  await flush(12);
  const firstCreate = calls.find(c => c.kind === 'fetch' && c.method === 'POST' && c.url === '/api/v1/sessions');
  assert(firstCreate, 'draft materialized on first send');
  const firstCreateBody = JSON.parse(firstCreate.body);
  assert.strictEqual(firstCreateBody.model_id, 'model-b', 'POST /api/v1/sessions sends chosen model_id');
  assert.strictEqual(firstCreateBody.engine_id, 'eng-2', 'POST /api/v1/sessions sends chosen engine_id');
  assert.strictEqual(firstCreateBody.behavior_profile_id, 'prof-a', 'POST /api/v1/sessions sends chosen behavior_profile_id');
  assert.strictEqual(firstCreateBody.effort, '', 'POST /api/v1/sessions sends empty effort for effortless model');

  // Starting a fresh draft falls back to immutable defaultRoleModel (model-a), hiding phone-meta-strip.
  clickAction({ action: 'start-draft', projectId: '' });
  assert(!getEl('phone-meta-strip').classList.contains('show'), 'fresh draft resets to immutable defaultRoleModel and hides phone-meta-strip');

  // [P2-2] Materializing draft with attachments sends attachment_hashes + initial_message + client_id in one atomic POST /api/v1/sessions.
  const createsBeforeAtt = calls.filter(c => c.kind === 'fetch' && c.method === 'POST' && c.url === '/api/v1/sessions').length;
  const msgsBeforeAtt = calls.filter(c => c.kind === 'fetch' && c.method === 'POST' && c.url.endsWith('/messages')).length;
  clickAction({ action: 'ev-quote', hash: 'a'.repeat(64), vp: 'desktop' });
  getEl('chat-in').value = 'Attach atomic test';
  clickAction({ action: 'send-msg', delivery: 'send' });
  await flush(12);
  const createsAfterAtt = calls.filter(c => c.kind === 'fetch' && c.method === 'POST' && c.url === '/api/v1/sessions');
  assert.strictEqual(createsAfterAtt.length, createsBeforeAtt + 1, 'session created once with attachment');
  assert.strictEqual(calls.filter(c => c.kind === 'fetch' && c.method === 'POST' && c.url.endsWith('/messages')).length, msgsBeforeAtt, 'zero separate POST /messages for draft with attachments');
  const attCreateBody = JSON.parse(createsAfterAtt[createsAfterAtt.length - 1].body);
  assert.strictEqual(attCreateBody.initial_message, 'Attach atomic test', 'atomic draft POST includes initial_message');
  assert(attCreateBody.client_id, 'atomic draft POST includes client_id');
  assert.deepStrictEqual(attCreateBody.attachment_hashes, ['a'.repeat(64)], 'atomic draft POST includes attachment_hashes');
  assert.strictEqual(ctx.window.AceLab.state.attachments.length, 0, 'attachments cleared after atomic draft create');

  // [P1-4] switchView('flow') calls /api/v1/flows?include_graph=true, showing all flows simultaneously + 2D geometric oracle.
  clickView('flow');
  await flush(10);
  assert(calls.some(c => c.kind === 'fetch' && c.url === '/api/v1/flows?include_graph=true'), 'switchView(flow) refreshes full flow list with include_graph=true');
  assert(getEl('node-inspector').hidden === true, 'node inspector collapsed by default');
  clickAction({ action: 'open-flow-run-menu' });
  assert(!getEl('popover-host').hidden && getEl('popover-host').innerHTML.includes('All flows (3)') && getEl('popover-host').innerHTML.includes('Cancelled Run'), 'flow run dropdown lists All flows (3) and Cancelled Run');

  // Focus f-2 via select-flow-run -> adds .focused-run to f-2 nodes WITHOUT hiding sibling flows f-1 and f-3.
  clickAction({ action: 'select-flow-run', fid: 'f-2' });
  await flush(10);
  const dagHTML = getEl('dag-canvas').innerHTML;
  assert(!dagHTML.includes('flow-cluster'), 'focusing a run still renders zero .flow-cluster elements');
  assert(!dagHTML.includes('flow-edge-inter'), 'focusing a run still renders zero inter-flow edges');
  assert(/class="dag-node [^"]*focused-run[^"]*"[^>]*data-run-id="f-2"/.test(dagHTML), 'select-flow-run adds .focused-run to f-2 nodes');
  assert(!/class="dag-node [^"]*focused-run[^"]*"[^>]*data-run-id="f-1"/.test(dagHTML) && !/class="dag-node [^"]*focused-run[^"]*"[^>]*data-run-id="f-3"/.test(dagHTML), 'sibling flows do not receive .focused-run');
  assert(dagHTML.includes('data-run-id="f-1"') && dagHTML.includes('data-run-id="f-2"') && dagHTML.includes('data-run-id="f-3"'), 'focusing f-2 keeps sibling flows f-1 and f-3 visible');
  assert(dagHTML.includes('dag-node failed') && dagHTML.includes('INFRA ERROR'), 'infra_error node styled as failed with INFRA ERROR label');
  assert(dagHTML.includes('dag-node resolved') && dagHTML.includes('CANCELED'), 'canceled node styled as resolved with CANCELED label');
  assert(getEl('rail-flow-dot').className.includes('red') && !getEl('rail-flow-dot').hidden, 'unresolved infra_error highlights rail-flow-dot red');

  // Direct geometric oracle on AceLab.computeUnifiedFlowLayout(...) — Desktop (flat 2-zone tracks, strict L -> R)
  const geoLayout = ctx.window.AceLab.computeUnifiedFlowLayout([flowF1, flowF2, flowF3], { compact: false, viewportWidth: 1280 });
  assert.strictEqual(geoLayout.clusters.length, 0, 'redesigned desktop flat DAG produces 0 clusters');
  assert.strictEqual(geoLayout.interEdges.length, 0, 'redesigned desktop flat DAG produces 0 interEdges');
  assert.strictEqual(geoLayout.tracks.length, 3, '3 independent flow tracks laid out');
  assert.strictEqual(geoLayout.nodes.length, 11, 'all 11 nodes across 3 runs placed');
  const f1Track = geoLayout.tracks.find(t => t.runId === 'f-1');
  assert(f1Track && new Set(f1Track.nodes.map(n => Math.round(n.x))).size === 4, 'desktop 4-node linear track occupies 4 distinct columns');
  assert.strictEqual(new Set(geoLayout.tracks.map(t => Math.round(t.y))).size, 3, 'desktop 3 tracks occupy 3 distinct vertical track lanes');

  const boxesOverlap = (a, b) => a.x < b.right && a.right > b.x && a.y < b.bottom && a.bottom > b.y;
  for (let i = 0; i < geoLayout.tracks.length; i++) {
    for (let j = i + 1; j < geoLayout.tracks.length; j++) {
      assert(!boxesOverlap(geoLayout.tracks[i], geoLayout.tracks[j]), 'zero overlapping desktop track bounds');
    }
  }
  for (let i = 0; i < geoLayout.nodes.length; i++) {
    for (let j = i + 1; j < geoLayout.nodes.length; j++) {
      assert(!boxesOverlap(geoLayout.nodes[i], geoLayout.nodes[j]), 'zero overlapping desktop node boxes');
    }
  }
  // Desktop: EVERY intra-flow edge is strictly Left -> Right and never crosses right-to-left across NOW
  for (const e of geoLayout.intraEdges) {
    const src = geoLayout.nodesByKey[e.runId + ':' + e.from];
    const dst = geoLayout.nodesByKey[e.runId + ':' + e.to];
    assert(src.x < dst.x && src.right < dst.x, 'desktop intra-flow edge ' + e.from + '->' + e.to + ' must move strictly L->R');
    assert(src.zone <= dst.zone, 'desktop edge ' + e.from + '->' + e.to + ' must never cross Zone 1 -> Zone 0');
  }
  // Desktop full-span vertical NOW divider with two-sided >= 40px clearance from every node & board edge
  assert(geoLayout.nowAnchor && geoLayout.nowAnchor.orientation === 'vertical', 'desktop nowAnchor must be vertical');
  assert.strictEqual(geoLayout.nowAnchor.y, 0, 'desktop nowAnchor spans from y=0');
  assert.strictEqual(geoLayout.nowAnchor.h, geoLayout.boardH, 'desktop nowAnchor spans full boardH');
  assert(geoLayout.nowAnchor.x >= 40 && (geoLayout.boardW - geoLayout.nowAnchor.x) >= 40, 'desktop nowAnchor has >= 40px board edge clearance');
  for (const pn of geoLayout.nodes) {
    if (pn.zone === 0) {
      assert(geoLayout.nowAnchor.x - pn.right >= 40, 'desktop Zone 0 node ' + pn.id + ' sits strictly left of NOW with >= 40px clearance');
    } else {
      assert(pn.x - geoLayout.nowAnchor.x >= 40, 'desktop Zone 1 node ' + pn.id + ' sits strictly right of NOW with >= 40px clearance');
    }
  }

  // Verify skip-edge b1 -> b3 in flowF3 routes strictly rightward & outside intermediate node boxes b2a and b2b.
  const skipEdge = geoLayout.intraEdges.find(e => e.runId === 'f-3' && e.from === 'b1' && e.to === 'b3');
  assert(skipEdge && skipEdge.kind === 'ortho-gutter' && Array.isArray(skipEdge.points) && skipEdge.points.length >= 4, 'desktop skip-edge b1->b3 routed via forward orthogonal gutter');
  const b2aBox = geoLayout.nodesByKey['f-3:b2a'];
  const b2bBox = geoLayout.nodesByKey['f-3:b2b'];
  const segIntersectsBox = (ax, ay, bx, by, box) => {
    let t0 = 0, t1 = 1;
    const dx = bx - ax, dy = by - ay;
    const checks = [[-dx, ax - box.x], [dx, box.right - ax], [-dy, ay - box.y], [dy, box.bottom - ay]];
    for (const [p, q] of checks) {
      if (p === 0) { if (q < 0) return false; }
      else {
        const r = q / p;
        if (p < 0) { if (r > t1) return false; if (r > t0) t0 = r; }
        else { if (r < t0) return false; if (r < t1) t1 = r; }
      }
    }
    return t0 <= t1;
  };
  for (let i = 0; i < skipEdge.points.length - 1; i++) {
    const a = skipEdge.points[i], b = skipEdge.points[i + 1];
    assert(b.x >= a.x, 'desktop skip-edge b1->b3 segments must never reverse leftward');
    assert(!segIntersectsBox(a.x, a.y, b.x, b.y, b2aBox), 'desktop skip-edge b1->b3 must route outside intermediate node b2a');
    assert(!segIntersectsBox(a.x, a.y, b.x, b.y, b2bBox), 'desktop skip-edge b1->b3 must route outside intermediate node b2b');
  }

  // Direct geometric oracle on AceLab.computeUnifiedFlowLayout(...) — Mobile (compact: true, strict T -> B)
  const mobLayout = ctx.window.AceLab.computeUnifiedFlowLayout([flowF1, flowF2, flowF3], { compact: true, viewportWidth: 412 });
  assert.strictEqual(mobLayout.clusters.length, 0, 'redesigned mobile flat DAG produces 0 clusters');
  assert.strictEqual(mobLayout.interEdges.length, 0, 'redesigned mobile flat DAG produces 0 interEdges');
  assert.strictEqual(mobLayout.tracks.length, 3, 'mobile 3 independent tracks laid out');
  assert.strictEqual(mobLayout.nodes.length, 11, 'mobile places all 11 nodes across 3 runs');
  const mobF1 = mobLayout.tracks.find(t => t.runId === 'f-1');
  assert(mobF1 && new Set(mobF1.nodes.map(n => Math.round(n.y))).size === 4, 'mobile 4-node linear track occupies 4 distinct rows');
  assert.strictEqual(new Set(mobLayout.tracks.map(t => Math.round(t.x))).size, 3, 'mobile 3 tracks occupy 3 distinct horizontal track lanes');
  for (let i = 0; i < mobLayout.tracks.length; i++) {
    for (let j = i + 1; j < mobLayout.tracks.length; j++) {
      assert(!boxesOverlap(mobLayout.tracks[i], mobLayout.tracks[j]), 'zero overlapping mobile track bounds');
    }
  }
  for (let i = 0; i < mobLayout.nodes.length; i++) {
    for (let j = i + 1; j < mobLayout.nodes.length; j++) {
      assert(!boxesOverlap(mobLayout.nodes[i], mobLayout.nodes[j]), 'zero overlapping mobile node boxes');
    }
  }
  // Mobile: EVERY intra-flow edge is strictly Top -> Bottom and never crosses Zone 1 -> Zone 0
  for (const e of mobLayout.intraEdges) {
    const src = mobLayout.nodesByKey[e.runId + ':' + e.from];
    const dst = mobLayout.nodesByKey[e.runId + ':' + e.to];
    assert(src.y < dst.y && src.bottom < dst.y, 'mobile intra-flow edge ' + e.from + '->' + e.to + ' must move strictly T->B');
    assert(src.zone <= dst.zone, 'mobile edge ' + e.from + '->' + e.to + ' must never cross Zone 1 -> Zone 0');
  }
  // Mobile skip-edge b1 -> b3 routes strictly downward outside b2a and b2b
  const mobSkipEdge = mobLayout.intraEdges.find(e => e.runId === 'f-3' && e.from === 'b1' && e.to === 'b3');
  assert(mobSkipEdge && mobSkipEdge.kind === 'ortho-gutter-v' && mobSkipEdge.points.length >= 4, 'mobile skip-edge b1->b3 routed via downward vertical gutter');
  const mobB2a = mobLayout.nodesByKey['f-3:b2a'];
  const mobB2b = mobLayout.nodesByKey['f-3:b2b'];
  for (let i = 0; i < mobSkipEdge.points.length - 1; i++) {
    const a = mobSkipEdge.points[i], b = mobSkipEdge.points[i + 1];
    assert(b.y >= a.y, 'mobile skip-edge b1->b3 segments must never reverse upward');
    assert(!segIntersectsBox(a.x, a.y, b.x, b.y, mobB2a), 'mobile skip-edge b1->b3 must route outside b2a');
    assert(!segIntersectsBox(a.x, a.y, b.x, b.y, mobB2b), 'mobile skip-edge b1->b3 must route outside b2b');
  }
  // Mobile full-span horizontal NOW divider with two-sided >= 28px clearance
  assert(mobLayout.nowAnchor && mobLayout.nowAnchor.orientation === 'horizontal', 'mobile nowAnchor must be horizontal');
  assert.strictEqual(mobLayout.nowAnchor.x, 0, 'mobile nowAnchor spans from x=0');
  assert.strictEqual(mobLayout.nowAnchor.w, mobLayout.boardW, 'mobile nowAnchor spans full boardW');
  assert(mobLayout.nowAnchor.y >= 28 && (mobLayout.boardH - mobLayout.nowAnchor.y) >= 28, 'mobile nowAnchor has >= 28px board edge clearance');
  for (const pn of mobLayout.nodes) {
    if (pn.zone === 0) {
      assert(mobLayout.nowAnchor.y - pn.bottom >= 28, 'mobile Zone 0 node ' + pn.id + ' sits strictly above NOW with >= 28px clearance');
    } else {
      assert(pn.y - mobLayout.nowAnchor.y >= 28, 'mobile Zone 1 node ' + pn.id + ' sits strictly below NOW with >= 28px clearance');
    }
  }

  // Verify idle (all-done) NOW anchor sits strictly after all nodes with two-sided clearance
  const allDoneFlow = {
    id: 'f-done', title: 'All Done', status: 'done',
    nodes: [
      { id: 'd1', wave_index: 1, title: 'D1', status: 'done' },
      { id: 'd2', wave_index: 2, title: 'D2', status: 'done' }
    ],
    edges: [{ from: 'd1', to: 'd2' }]
  };
  for (const isCompact of [false, true]) {
    const doneLayout = ctx.window.AceLab.computeUnifiedFlowLayout([allDoneFlow], { compact: isCompact });
    assert(doneLayout.nowAnchor, 'all-done flow still produces nowAnchor');
    for (const pn of doneLayout.nodes) {
      if (!isCompact) {
        assert(doneLayout.nowAnchor.x - pn.right >= 40, 'desktop all-done nowAnchor placed after all nodes with >= 40px clearance');
        assert(doneLayout.boardW - doneLayout.nowAnchor.x >= 40, 'desktop all-done nowAnchor keeps >= 40px right board clearance');
      } else {
        assert(doneLayout.nowAnchor.y - pn.bottom >= 28, 'mobile all-done nowAnchor placed after all nodes with >= 28px clearance');
        assert(doneLayout.boardH - doneLayout.nowAnchor.y >= 28, 'mobile all-done nowAnchor keeps >= 28px bottom board clearance');
      }
    }
  }

  // Verify Default Scroll-to-NOW, Scroll Preservation, Directional Floating #nowBtn, and 640px Breakpoint Resize
  const dagCanvas = getEl('dag-canvas');
  dagCanvas.clientWidth = 800;
  dagCanvas.clientHeight = 500;
  // Switch away to chat, switch viewport to Desktop (1280px), then open Flow -> auto-scrolls scrollLeft to NOW!
  clickView('chat');
  ctx.window.innerWidth = 1280;
  clickView('flow');
  await flush(8);
  const deskLayoutForCanvas = ctx.window.AceLab.computeUnifiedFlowLayout([flowF1, flowF2, flowF3], { compact: false, viewportWidth: 800, viewportHeight: 500 });
  const deskAnchor = ctx.window.AceLab.state.flowNowAnchor;
  assert(deskAnchor && deskAnchor.orientation === 'vertical', 'desktop flow view sets vertical flowNowAnchor');
  const expectedDeskScroll = Math.max(0, Math.min(Math.max(0, deskLayoutForCanvas.boardW - 800), Math.round(deskAnchor.focusX - 400)));
  assert.strictEqual(dagCanvas.scrollLeft, expectedDeskScroll, 'opening desktop Flow view auto-scrolls #dag-canvas.scrollLeft to NOW');
  assert(!getEl('nowBtn').classList.contains('show'), '#nowBtn hidden while centered on NOW');

  // User scrolls away to the left (scrollLeft = 0) -> background renderFlowView preserves scrollLeft === 0 and shows #nowBtn with 'NOW →'
  dagCanvas.scrollLeft = 0;
  dagCanvas.dispatch('scroll', {});
  assert(getEl('nowBtn').classList.contains('show'), '#nowBtn visible after scrolling left away from NOW');
  assert.strictEqual(getEl('nowBtnLabel').textContent, 'NOW →', '#nowBtnLabel shows NOW → when NOW is to the right');
  ctx.window.AceLab.renderFlowView();
  assert.strictEqual(dagCanvas.scrollLeft, 0, 'background renderFlowView preserves user scrollLeft === 0');
  assert(getEl('nowBtn').classList.contains('show') && getEl('nowBtnLabel').textContent === 'NOW →', 'background renderFlowView keeps #nowBtn directional label');

  // Scroll past NOW to the right -> #nowBtnLabel updates to '← NOW' (using real board width without mutating nowAnchor)
  dagCanvas.scrollLeft = Math.max(0, deskLayoutForCanvas.boardW - 800);
  dagCanvas.dispatch('scroll', {});
  assert(getEl('nowBtn').classList.contains('show'), '#nowBtn visible after scrolling past NOW to the right');
  assert.strictEqual(getEl('nowBtnLabel').textContent, '← NOW', '#nowBtnLabel shows ← NOW when NOW is to the left');

  // Clicking #nowBtn jumps #dag-canvas.scrollLeft back to NOW!
  dagCanvas.scrollLeft = 0;
  dagCanvas.dispatch('scroll', {});
  getEl('nowBtn').click();
  assert.strictEqual(dagCanvas.scrollLeft, expectedDeskScroll, 'clicking #nowBtn jumps #dag-canvas.scrollLeft back to NOW');
  assert(!getEl('nowBtn').classList.contains('show'), '#nowBtn hides after jumping back to NOW');

  // Crossing 640px breakpoint via handleFlowViewportResize() switches #now-divider between vertical and .horizontal cleanly!
  assert(getEl('dag-canvas').innerHTML.includes('class="now-divider" id="now-divider"'), 'desktop renders vertical .now-divider');
  ctx.window.innerWidth = 412;
  dagCanvas.clientWidth = 390;
  dagCanvas.clientHeight = 280;
  ctx.window.AceLab.handleFlowViewportResize();
  assert(getEl('dag-canvas').innerHTML.includes('class="now-divider horizontal" id="now-divider"'), 'crossing <= 640px switches #now-divider to .horizontal');
  const mobLayoutForCanvas = ctx.window.AceLab.computeUnifiedFlowLayout([flowF1, flowF2, flowF3], { compact: true, viewportWidth: 390, viewportHeight: 280 });
  const mobAnchor = ctx.window.AceLab.state.flowNowAnchor;
  assert(mobAnchor && mobAnchor.orientation === 'horizontal', 'mobile resize updates flowNowAnchor to horizontal');
  const expectedMobScrollTop = Math.max(0, Math.min(Math.max(0, mobLayoutForCanvas.boardH - 280), Math.round(mobAnchor.focusY - 140)));
  assert.strictEqual(dagCanvas.scrollTop, expectedMobScrollTop, 'mobile Flow view centers #dag-canvas.scrollTop on horizontal NOW');
  // Mobile scroll away -> shows '↓ NOW' when scrolled to top, '↑ NOW' when scrolled past NOW
  dagCanvas.scrollTop = 0;
  dagCanvas.dispatch('scroll', {});
  assert(getEl('nowBtn').classList.contains('show') && getEl('nowBtnLabel').textContent === '↓ NOW', 'mobile #nowBtnLabel shows ↓ NOW when scrolled above NOW');
  dagCanvas.scrollTop = Math.max(0, mobLayoutForCanvas.boardH - 280);
  dagCanvas.dispatch('scroll', {});
  assert(getEl('nowBtn').classList.contains('show') && getEl('nowBtnLabel').textContent === '↑ NOW', 'mobile #nowBtnLabel shows ↑ NOW when scrolled below NOW');
  // Cross back to desktop (> 640px) and back to 412 for remaining smoke assertions
  ctx.window.innerWidth = 1280;
  ctx.window.AceLab.handleFlowViewportResize();
  assert(getEl('dag-canvas').innerHTML.includes('class="now-divider" id="now-divider"'), 'crossing > 640px switches #now-divider back to vertical');
  ctx.window.innerWidth = 412;
  ctx.window.AceLab.handleFlowViewportResize();

  // Verify disconnected components within a run split into independent flat tracks with zero cluster boxes.
  const twoFlowLayout = ctx.window.AceLab.computeUnifiedFlowLayout([
    { id: 'lin2', title: 'Two Step', nodes: [{ id: 'a', wave_index: 1, title: 'A', status: 'done' }, { id: 'b', wave_index: 2, title: 'B', status: 'pending' }], edges: [{ from: 'a', to: 'b' }] },
    { id: 'colskip', title: 'Multi Component', nodes: [
      { id: 'w1', wave_index: 1, title: 'W1', status: 'done' },
      { id: 'w2', wave_index: 1, title: 'W2', status: 'done' },
      { id: 'w3', wave_index: 1, title: 'W3', status: 'running' },
      { id: 'w4', wave_index: 1, title: 'W4', status: 'pending' }
    ], edges: [{ from: 'w1', to: 'w3' }] }
  ], { compact: false, viewportWidth: 1280 });
  assert.strictEqual(twoFlowLayout.clusters.length, 0, 'twoFlowLayout has 0 clusters');
  assert.strictEqual(twoFlowLayout.interEdges.length, 0, 'twoFlowLayout has 0 interEdges');
  assert.strictEqual(twoFlowLayout.tracks.filter(t => t.runId === 'colskip').length, 3, 'disconnected components in colskip split into 3 independent tracks');
  assert.strictEqual(twoFlowLayout.tracks.length, 4, 'total 4 independent tracks across 2 runs');
  assert(twoFlowLayout.nodesByKey['lin2:a'].right + 40 <= twoFlowLayout.nowAnchor.x, 'lin2:a sits left of NOW');
  assert(twoFlowLayout.nodesByKey['lin2:b'].x - 40 >= twoFlowLayout.nowAnchor.x, 'lin2:b sits right of NOW');
  assert(twoFlowLayout.nodesByKey['colskip:w1'].right + 40 <= twoFlowLayout.nowAnchor.x, 'colskip:w1 sits left of NOW');
  assert(twoFlowLayout.nodesByKey['colskip:w3'].x - 40 >= twoFlowLayout.nowAnchor.x, 'colskip:w3 sits right of NOW');
  for (let i = 0; i < twoFlowLayout.nodes.length; i++) {
    for (let j = i + 1; j < twoFlowLayout.nodes.length; j++) {
      assert(!boxesOverlap(twoFlowLayout.nodes[i], twoFlowLayout.nodes[j]), 'zero overlapping nodes in multi-component layout');
    }
  }

  // Inspect nodes across DIFFERENT flows (f-2 and f-1) and right-click context menus across flows.
  clickAction({ action: 'inspect-node', runId: 'f-2', nodeId: 'n-infra' });
  assert(!getEl('node-inspector').hidden, 'inspect-node reveals collapsible node inspector');
  const infraInsp = getEl('node-inspector').innerHTML;
  assert(infraInsp.includes('FLOW #2 · Cancelled Run'), 'inspector shows flow sequence subtitle for f-2');
  assert(infraInsp.includes('class="close-btn"') && infraInsp.includes('Retry') && infraInsp.includes('Ack') && infraInsp.includes('Skip'), 'infra_error inspector offers close-btn and Retry/Ack/Skip');

  // Inspect canceled node in f-2 -> Skip / Cancel omitted.
  clickAction({ action: 'inspect-node', runId: 'f-2', nodeId: 'n-cancel' });
  assert(!getEl('node-inspector').innerHTML.includes('Skip / Cancel'), 'canceled node omits Skip / Cancel');

  // Inspect skipped (unresolved) node in f-2 -> Skip / Cancel omitted, Ack offered.
  clickAction({ action: 'inspect-node', runId: 'f-2', nodeId: 'n-skip' });
  const skipInsp = getEl('node-inspector').innerHTML;
  assert(!skipInsp.includes('Skip / Cancel') && skipInsp.includes('Ack'), 'unresolved skipped node omits Skip / Cancel and offers Ack');

  // Right-click a node in a DIFFERENT flow (f-1:n1) -> resolves cleanly via runId and offers Open agent chat.
  const flowCtxHandlers = listeners.contextmenu || [];
  flowCtxHandlers.forEach(fn => fn({
    clientX: 160, clientY: 180, preventDefault() {},
    target: { closest: (sel) => sel === '[data-ctx]' ? { dataset: { ctx: 'flow-node', runId: 'f-1', nodeId: 'n1' } } : null }
  }));
  assert(!getEl('popover-host').hidden && getEl('popover-host').innerHTML.includes('Open agent chat') && getEl('popover-host').innerHTML.includes('s-flow-worker'), 'right-click on f-1:n1 opens node context menu with Open agent chat');

  // Inspect f-1:n1 and open hidden flow worker session via Inspector flow-open-session; verify it survives loadBootstrap(true).
  clickAction({ action: 'inspect-node', runId: 'f-1', nodeId: 'n1' });
  assert(getEl('node-inspector').innerHTML.includes('FLOW #1 · Linear Pipeline') && getEl('node-inspector').innerHTML.includes('s-flow-worker'), 'inspecting f-1:n1 shows FLOW #1 subtitle and Open Chat button');
  clickAction({ action: 'flow-open-session', sid: 's-flow-worker' });
  await flush(10);
  assert.strictEqual(ctx.window.AceLab.state.currentSessionId, 's-flow-worker', 'Inspector Open Chat opens hidden flow worker session');
  await ctx.window.AceLab.loadBootstrap(true);
  await flush(8);
  assert.strictEqual(ctx.window.AceLab.state.currentSessionId, 's-flow-worker', 'explicitly opened flow worker session survives loadBootstrap(true)');

  // Verify auto-selection NEVER picks a hidden flow worker session when needs_attention is empty and active_now starts with s-flow-worker.
  bootstrapOverride = (b) => ({
    ...b,
    sessions: { needs_attention: [], active_now: [sessionFlowWorker], recent: [sessionOrigin] }
  });
  await ctx.window.AceLab.loadBootstrap(false);
  await flush(10);
  assert.strictEqual(ctx.window.AceLab.state.currentSessionId, 's-origin', 'auto-select skips hidden flow worker session and picks visible s-origin');
  bootstrapOverride = null;
  await ctx.window.AceLab.loadBootstrap(false);
  await flush(10);

  // Verify sidebar flow-session toggle persists to localStorage, reveals s-flow-worker with "flow · " subtext, and hides it again.
  clickAction({ action: 'toggle-flow-sessions' });
  await flush(6);
  assert.strictEqual(ctx.window.AceLab.state.hideFlowSessions, false, 'toggle-flow-sessions sets hideFlowSessions=false');
  assert.strictEqual(storageMap.get('ace_lab_hide_flow_sessions_v1'), '0', 'toggle persists 0 to localStorage');
  assert(getEl('sidebar-sections').innerHTML.includes('Flow Worker Node n1') && getEl('sidebar-sections').innerHTML.includes('flow · running'), 'revealed flow worker shows in sidebar with "flow · " subtext');
  assert(getEl('phone-sessions-host').innerHTML.includes('Flow Worker Node n1'), 'revealed flow worker shows in phone sidebar');
  clickAction({ action: 'toggle-flow-sessions' });
  await flush(6);
  assert.strictEqual(ctx.window.AceLab.state.hideFlowSessions, true, 'toggling back sets hideFlowSessions=true');
  assert.strictEqual(storageMap.get('ace_lab_hide_flow_sessions_v1'), '1', 'toggling back persists 1 to localStorage');
  assert(!getEl('sidebar-sections').innerHTML.includes('Flow Worker Node n1'), 'flow worker hidden again after toggling back');

  // Verify select-flow-run ALL clears focusedRunId and close-inspector hides inspector.
  clickView('flow');
  await flush(8);
  clickAction({ action: 'select-flow-run', fid: 'ALL' });
  assert.strictEqual(ctx.window.AceLab.state.focusedRunId, null, 'select-flow-run ALL clears focusedRunId');
  clickAction({ action: 'close-inspector' });
  assert(getEl('node-inspector').hidden === true, 'close-inspector hides node inspector');
  assert.strictEqual(ctx.window.AceLab.state.selectedRunId, null, 'close-inspector clears selectedRunId');

  // Verify GFM Markdown rendering (including streaming unclosed fence), XSS escaping, javascript: blocking, and file:// link conversion.
  const bt = String.fromCharCode(96);
  const mdInput = '# Heading\n\n**bold** ' + bt + 'code' + bt + ' <script>alert(1)</script> [evil](javascript:alert(1)) [Mock](file:///tmp/alpha/mock.html#L10-L20)\n\n' + bt + bt + bt + 'go\nfmt.Println("hi")\n' + bt + bt + bt;
  const mdRendered = ctx.window.AceLab.renderMarkdown(mdInput);
  assert(mdRendered.includes('<h1 class="md-h1">Heading</h1>'), 'markdown heading rendered');
  assert(mdRendered.includes('<strong>bold</strong>'), 'markdown bold rendered');
  assert(mdRendered.includes('<code class="inline-code">code</code>'), 'markdown inline code rendered');
  assert(!mdRendered.includes('<script>alert(1)</script>'), 'markdown escapes raw script tags');
  assert(!mdRendered.includes('javascript:alert'), 'markdown blocks javascript: links');
  assert(mdRendered.includes('data-action="open-file"') && mdRendered.includes('data-file-path="/tmp/alpha/mock.html"') && mdRendered.includes('data-line-start="10"'), 'file:// links open built-in file viewer with line range');
  assert(mdRendered.includes('class="md-code-copy"'), 'fenced code block includes copy button');

  const mdStreamingFence = ctx.window.AceLab.renderMarkdown(bt + bt + bt + 'js\nconst x = 1;', { isStreaming: true });
  assert(mdStreamingFence.includes('md-code-stream-tag') && mdStreamingFence.includes('const x = 1;'), 'streaming markdown auto-closes unclosed fence with streaming tag');
  const mdStreamingPara = ctx.window.AceLab.renderMarkdown('Streaming paragraph', { isStreaming: true });
  assert(mdStreamingPara.includes('stream-cursor'), 'streaming markdown appends pulsing stream-cursor');

  // Verify Workspace File Browser & File Viewer (Markdown rendered + HTML sandboxed preview + .close-btn).
  clickView('chat');
  clickHandlers.forEach(fn => fn({ target: { closest: (sel) => sel === '.sess-row' ? { dataset: { sid: 's-ho' } } : null } }));
  await flush(10);
  clickAction({ action: 'toggle-files' });
  await flush(10);
  assert(!getEl('file-drawer').hidden, 'file drawer opened');
  assert(!getEl('file-drawer-resizer').hidden, 'file drawer resizer shown when drawer opens');
  assert(getEl('file-drawer').innerHTML.includes('class="close-btn"'), 'file drawer header uses dedicated .close-btn');
  assert(getEl('file-drawer').innerHTML.includes('README.md') && getEl('file-drawer').innerHTML.includes('mock.html'), 'file drawer lists directory entries');

  clickAction({ action: 'open-file', filePath: '/tmp/alpha/README.md' });
  await flush(10);
  assert(getEl('file-drawer').innerHTML.includes('<h1 class="md-h1">Doc Title</h1>'), 'markdown file rendered inside file viewer');
  assert(!getEl('file-drawer').innerHTML.includes('javascript:alert'), 'markdown file viewer blocks javascript links');

  clickAction({ action: 'open-file', filePath: '/tmp/alpha/mock.html' });
  await flush(10);
  assert(getEl('file-drawer').innerHTML.includes('sandbox="allow-scripts"') && getEl('file-drawer').innerHTML.includes('mode=preview'), 'HTML file renders inside sandboxed iframe preview');

  // Verify Whole-Click Ask/Act Toggle switching.
  assert.strictEqual(ctx.window.AceLab.activeMode(), 'act', 'initial session mode is act');
  getEl('mode-toggle').click();
  await flush(8);
  assert.strictEqual(ctx.window.AceLab.activeMode(), 'ask_plan', 'clicking #mode-toggle switches act -> ask_plan');
  assert.strictEqual(getEl('mode-toggle').getAttribute('aria-checked'), 'false', 'aria-checked reflects ask_plan');
  getEl('mode-toggle').click();
  await flush(8);
  assert.strictEqual(ctx.window.AceLab.activeMode(), 'act', 'clicking #mode-toggle again switches ask_plan -> act');
  assert.strictEqual(getEl('mode-toggle').getAttribute('aria-checked'), 'true', 'aria-checked reflects act');

  // Verify Resizable Sidebar drag persistence & double-click reset (desktop width).
  ctx.window.innerWidth = 1280;
  const sbResizer = getEl('sidebar-resizer');
  sbResizer.dispatch('pointerdown', { button: 0, clientX: 276, preventDefault() {} });
  assert(ctx.document.body.classList.contains('is-resizing'), 'dragging resizer adds body.is-resizing');
  sbResizer.dispatch('pointermove', { clientX: 340 });
  sbResizer.dispatch('pointerup', {});
  assert(!ctx.document.body.classList.contains('is-resizing'), 'pointerup clears body.is-resizing');
  assert.strictEqual(getEl('desktop-sidebar').style.width, '340px', 'sidebar resized to 340px');
  assert.strictEqual(storageMap.get('ace_lab_sidebar_w_v1'), '340', 'sidebar width persisted to localStorage');
  sbResizer.dispatch('dblclick', {});
  assert.strictEqual(getEl('desktop-sidebar').style.width, '276px', 'double-click resets sidebar width to 276px');

  // Verify Right-Click Context Menus (session, turn/code, flow-node) & inline rename + archive PATCH.
  const ctxHandlers = listeners.contextmenu || [];
  ctxHandlers.forEach(fn => fn({
    clientX: 120, clientY: 140, preventDefault() {},
    target: { closest: (sel) => sel === '[data-ctx]' ? { dataset: { ctx: 'session', sid: 's-ho' } } : null }
  }));
  assert(!getEl('popover-host').hidden && getEl('popover-host').innerHTML.includes('Rename session'), 'session contextmenu opens rename/archive/delete menu');
  clickAction({ action: 'ctx-rename', sid: 's-ho' });
  assert(getEl('sidebar-sections').innerHTML.includes('id="inline-rename-in"'), 'inline rename input rendered');
  keydownHandlers.forEach(fn => fn({ target: { id: 'inline-rename-in', value: 'Renamed Alpha' }, key: 'Enter', preventDefault() {} }));
  await flush(10);
  assert(calls.some(c => c.kind === 'fetch' && c.method === 'PATCH' && c.url === '/api/v1/sessions/s-ho' && c.body && c.body.includes('Renamed Alpha')), 'inline rename PATCHes session title');

  ctxHandlers.forEach(fn => fn({
    clientX: 300, clientY: 220, preventDefault() {},
    target: { closest: (sel) => sel === '[data-ctx]' ? { dataset: { ctx: 'code' }, closest: (s2) => s2 === '[data-ev-seq]' ? { dataset: { evSeq: '1', turnSeq: '1' } } : null } : null }
  }));
  assert(getEl('popover-host').innerHTML.includes('Copy code block') && getEl('popover-host').innerHTML.includes('Copy plain text'), 'code block context menu includes copy code & plain text');

  // Verify T+0ms Optimistic Send + client_id + WS reconciliation (zero duplicates!) + non-clobbering error rollback.
  getEl('chat-in').value = 'Immediate optimistic hello';
  clickAction({ action: 'send-msg', delivery: 'send' });
  assert.strictEqual(getEl('chat-in').value, '', 'composer cleared synchronously at T+0ms');
  assert(getEl('timeline-host').innerHTML.includes('turn-user is-sending') && getEl('timeline-host').innerHTML.includes('Immediate optimistic hello'), 'optimistic user bubble rendered immediately');
  await flush(8);
  const msgPost = calls.find(c => c.kind === 'fetch' && c.method === 'POST' && c.url === '/api/v1/sessions/s-ho/messages');
  assert(msgPost && JSON.parse(msgPost.body).client_id, 'POST /messages includes client_id');
  const sentClientId = JSON.parse(msgPost.body).client_id;
  // Emit WS user_message matching client_id -> optimistic bubble reconciled with zero duplicates.
  const wsLive = wsInstances[wsInstances.length - 1];
  wsLive.emit('message', { data: JSON.stringify({ type: 'event', seq: 99, session_id: 's-ho', turn_seq: 3, layer: 1, kind: 'user_message', summary: 'Immediate optimistic hello', payload: JSON.stringify({ client_id: sentClientId }), created_at: 2000 }) });
  await flush(8);
  const matchesAfterReconcile = (getEl('timeline-host').innerHTML.match(/Immediate optimistic hello/g) || []).length;
  assert.strictEqual(matchesAfterReconcile, 1, 'reconciled optimistic message rendered exactly once (zero duplicates)');

  // Verify live WS stream_delta matching exact Go StreamDeltaPayload & TurnToolTrace wire contract (zero bootstrap fetches).
  const bootBeforeStream = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length;
  wsLive.emit('message', { data: JSON.stringify({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 3, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'turn_start', phase: 'starting', update_seq: 1, ts_ms: 2001000 }) }) });
  wsLive.emit('message', { data: JSON.stringify({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 3, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'thought_delta', phase: 'thinking', update_seq: 2, text: 'Checking stream path...', thinking_ms: 600, ts_ms: 2001600 }) }) });
  wsLive.emit('message', { data: JSON.stringify({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 3, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'tool_upsert', phase: 'tool', update_seq: 3, tool: { id: 't1', kind: 'read', name: 'ace_read', locations: [{ path: 'a.go', line: 10 }], status: 'completed', duration_ms: 120 } }) }) });
  wsLive.emit('message', { data: JSON.stringify({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 3, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'tool_upsert', phase: 'tool', update_seq: 4, tool: { id: 't2', kind: 'search', name: 'grep', title: 'b.go', status: 'completed', duration_ms: 80 } }) }) });
  wsLive.emit('message', { data: JSON.stringify({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 3, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'tool_upsert', phase: 'tool', update_seq: 5, tool: { id: 't3', kind: 'edit', name: 'ace_edit', diff_path: 'c.go', status: 'completed', diff_added: 1, diff_removed: 1, diff_patch: '--- a/c.go\n+++ b/c.go\n@@ -1,1 +1,1 @@\n-old line\n+added line\n', output_preview: 'edited c.go' } }) }) });
  wsLive.emit('message', { data: JSON.stringify({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 3, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'usage', phase: 'tool', update_seq: 6, context_pct: 42, ts_ms: 2002000 }) }) });
  wsLive.emit('message', { data: JSON.stringify({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 3, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'text_delta', phase: 'streaming', update_seq: 7, text: 'Live answer:\n\n' + bt + bt + bt + 'go\nfmt.Println(1)', ts_ms: 2002200 }) }) });
  // Run scheduled RAF fallback timer (16ms).
  const rafTimer = pendingTimers.find(t => t.ms === 16);
  assert(rafTimer, 'stream_delta scheduled RAF patch');
  pendingTimers = pendingTimers.filter(t => t.id !== rafTimer.id);
  rafTimer.fn();
  assert.strictEqual(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length, bootBeforeStream, 'ZERO loadBootstrap calls during token streaming');
  assert.strictEqual(ctx.window.AceLab.state.currentSession.context_usage_pct, 42, 'usage delta updates session context_usage_pct from context_pct');
  const liveHTML = getEl('live-turn-node').innerHTML;
  assert(!getEl('live-turn-node').hidden, 'live-turn-node visible during stream');
  assert(liveHTML.includes('Explored 1 file &amp; 1 search'), 'consecutive read/search tools grouped in live stream');
  assert(liveHTML.includes('ace_edit') && liveHTML.includes('c.go') && liveHTML.includes('+1') && liveHTML.includes('-1'), 'edit tool diff stats and diff_path displayed live');
  assert(liveHTML.includes('md-code-stream-tag'), 'unclosed code fence rendered cleanly mid-stream');

  // Emit finalized assistant_message with exact Go TurnTrace payload_json -> clears live-turn-node & renders persisted trace.
  wsLive.emit('message', { data: JSON.stringify({
    type: 'event', seq: 100, session_id: 's-ho', turn_seq: 3, layer: 1, kind: 'assistant_message',
    summary: 'Final streamed answer.',
    payload: JSON.stringify({ v: 1, turn_seq: 3, update_seq: 7, phase: 'done', reasoning: 'Persisted reasoning', thinking_ms: 1400, duration_ms: 2500, tool_calls: [{ id: 't1', kind: 'execute', name: 'ace_exec', title: 'go test', status: 'completed', duration_ms: 350, input_preview: 'go test ./...', output_preview: 'PASS' }] }),
    created_at: 2010
  }) });
  await flush(8);
  assert(getEl('live-turn-node').hidden === true, 'finalized assistant_message clears #live-turn-node');
  assert(getEl('timeline-host').innerHTML.includes('data-trace-key="ev-100" aria-expanded="false"'), 'persisted TurnTrace collapses into .trace-summary-btn by default');
  assert(getEl('timeline-host').innerHTML.includes('Thought') && getEl('timeline-host').innerHTML.includes('1.4s') && getEl('timeline-host').innerHTML.includes('1 tool call'), 'collapsed TurnTrace summary renders Thought duration and tool count');
  assert(!getEl('timeline-host').innerHTML.includes('go test'), 'collapsed TurnTrace hides tool calls until expanded');
  clickAction({ action: 'toggle-trace', traceKey: 'ev-100' });
  assert(getEl('timeline-host').innerHTML.includes('Thought for') && getEl('timeline-host').innerHTML.includes('1.4s'), 'expanded TurnTrace renders Thought duration');
  assert(getEl('timeline-host').innerHTML.includes('go test'), 'expanded TurnTrace renders tool calls');
  clickAction({ action: 'toggle-trace', traceKey: 'ev-100' });

  // Verify mid-turn reload hydration dedupes update_seq <= snap.update_seq.
  ctx.window.AceLab.hydrateActiveTurn('s-ho', { v: 1, turn_seq: 4, update_seq: 10, phase: 'streaming', text: 'Snap text' });
  ctx.window.AceLab.ingestStreamDelta({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 4, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 9, text: 'STALE' }) });
  ctx.window.AceLab.ingestStreamDelta({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 4, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 11, text: ' + fresh' }) });
  assert.strictEqual(ctx.window.AceLab.state.liveTurns['s-ho'].text, 'Snap text + fresh', 'active_turn snapshot dedupes stale update_seq and appends newer delta');

  // Verify failed optimistic send does NOT clobber new typing in #chat-in.
  failNextMessagesPost = true;
  getEl('chat-in').value = 'Will fail msg';
  clickAction({ action: 'send-msg', delivery: 'send' });
  getEl('chat-in').value = 'User already typing next message';
  await flush(10);
  assert.strictEqual(getEl('chat-in').value, 'User already typing next message', 'failed send never clobbers new composer typing');
  assert(getEl('timeline-host').innerHTML.includes('is-failed') && getEl('timeline-host').innerHTML.includes('data-action="retry-opt"'), 'failed optimistic bubble offers inline Retry/Dismiss');

  // Verify Bug 1: normalizeToolKind never falls back to 'read' and unknown/plan/subagent tools are not collapsed into Explored N files.
  assert.strictEqual(ctx.window.AceLab.normalizeToolKind('other', 'update_steps'), 'other', 'kind=other maps to other');
  assert.strictEqual(ctx.window.AceLab.normalizeToolKind('', 'invoke_subagent'), 'other', 'unknown tool defaults to other, never read');
  assert.strictEqual(ctx.window.AceLab.normalizeToolKind('other', 'manage_subagents'), 'other', 'manage_subagents maps to other');
  assert.strictEqual(ctx.window.AceLab.normalizeToolKind('', 'send_message'), 'other', 'send_message defaults to other');
  assert.strictEqual(ctx.window.AceLab.normalizeToolKind('list', 'dir'), 'search', 'kind=list maps to search');
  assert.strictEqual(ctx.window.AceLab.normalizeToolKind('terminal', 'sh'), 'exec', 'kind=terminal maps to exec');
  assert.strictEqual(ctx.window.AceLab.normalizeToolKind('command', 'task'), 'exec', 'kind=command maps to exec');
  assert.strictEqual(ctx.window.AceLab.normalizeToolKind('', 'run_command'), 'exec', 'run_command maps to exec');
  const nonReadTools = [
    ctx.window.AceLab.normalizeToolCall({ id: 'o1', kind: 'other', name: 'update_steps', status: 'completed' }, 0),
    ctx.window.AceLab.normalizeToolCall({ id: 'o2', kind: '', name: 'invoke_subagent', status: 'completed' }, 1)
  ];
  const nonReadHTML = ctx.window.AceLab.renderToolTimelineHTML(nonReadTools, 'turn-other');
  assert(!nonReadHTML.includes('Explored'), 'consecutive update_steps / invoke_subagent must NOT collapse into Explored N files');
  assert(nonReadHTML.includes('update_steps') && nonReadHTML.includes('invoke_subagent'), 'individual other tools rendered');
  assert(nonReadHTML.includes('tool-kind-ico other') && !nonReadHTML.includes('tool-kind-ico read'), 'other tools use .tool-kind-ico.other class');

  // Verify Bug 2: rapid duplicate Stop clicks while /stop fetch is in-flight send only ONE POST and disable Stop button.
  const prevAttnState = fixtureBootstrap.sessions.needs_attention[0].attention_state;
  fixtureBootstrap.sessions.needs_attention[0].attention_state = 'running';
  ctx.window.AceLab.state.currentSession.attention_state = 'running';
  getEl('chat-in').value = '';
  ctx.window.AceLab.renderComposerActions();
  let resolveStopFetch = null;
  let stopPostCount = 0;
  const fetchBeforeStop = ctx.fetch;
  ctx.fetch = async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    if (url === '/api/v1/sessions/s-ho/stop' && method === 'POST') {
      stopPostCount++;
      calls.push({ kind: 'fetch', method, url, body: opts && opts.body });
      return new Promise((resolve) => {
        resolveStopFetch = () => resolve({
          ok: true, status: 200,
          headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
          json: async () => ({ stopped: true }),
          text: async () => '{"stopped":true}'
        });
      });
    }
    return fetchBeforeStop(url, opts);
  };
  clickAction({ action: 'stop-session' });
  clickAction({ action: 'stop-session' });
  await flush(4);
  assert.strictEqual(stopPostCount, 1, 'rapid duplicate Stop clicks send only ONE POST /stop request');
  assert(getEl('state-action-btns').innerHTML.includes('disabled') && getEl('state-action-btns').innerHTML.includes('Stopping'), 'Stop button shows disabled Stopping state while in-flight');
  assert(getEl('phone-state-btns').innerHTML.includes('disabled'), 'Phone Stop button disabled while in-flight');
  fixtureBootstrap.sessions.needs_attention[0].attention_state = prevAttnState;
  resolveStopFetch();
  await flush(12);
  ctx.fetch = fetchBeforeStop;
  assert(!ctx.window.AceLab.state.stoppingSessions.has('s-ho'), 'stoppingSessions cleared after stop resolves');

  // Verify Bug 3: mid-turn user_steer, promptQueue, and optimistic steer/queue render inside #live-turn-node AFTER .turn-ai.is-live,
  // and persisted user_steer moves back to #timeline-host in chronological seq order once assistant_message arrives.
  wsLive.emit('message', { data: JSON.stringify({ type: 'event', seq: 104, session_id: 's-ho', turn_seq: 5, layer: 1, kind: 'user_message', summary: 'Turn 5 prompt', created_at: 2100 }) });
  await flush(6);
  wsLive.emit('message', { data: JSON.stringify({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 5, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'turn_start', phase: 'starting', update_seq: 1, ts_ms: 2101000 }) }) });
  wsLive.emit('message', { data: JSON.stringify({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 5, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'text_delta', phase: 'streaming', update_seq: 2, text: 'Streaming turn 5 body', ts_ms: 2101200 }) }) });
  const rafTimer2 = pendingTimers.find(t => t.ms === 16);
  if (rafTimer2) {
    pendingTimers = pendingTimers.filter(t => t.id !== rafTimer2.id);
    rafTimer2.fn();
  }
  ctx.window.AceLab.state.promptQueue = [{ id: 'pq-1', content: 'Queued follow-up' }];
  ctx.window.AceLab.state.optimisticMessages.push({
    clientId: 'opt-steer-5', sessionId: 's-ho', text: 'Pending optimistic steer', delivery: 'steer', attachments: [], status: 'sending', error: '', createdAtMs: 2101500
  });
  wsLive.emit('message', { data: JSON.stringify({ type: 'event', seq: 105, session_id: 's-ho', turn_seq: 5, layer: 1, kind: 'user_steer', summary: 'Mid-turn steer note', created_at: 2102 }) });
  await flush(8);
  const tlWhileLive = getEl('timeline-host').innerHTML;
  const liveWhileSteer = getEl('live-turn-node').innerHTML;
  assert(tlWhileLive.includes('Turn 5 prompt'), 'normal user_message stays in #timeline-host above live turn');
  assert(!tlWhileLive.includes('Mid-turn steer note'), 'active turn user_steer excluded from #timeline-host while live');
  assert(!tlWhileLive.includes('Queued follow-up'), 'promptQueue excluded from #timeline-host while live');
  assert(!tlWhileLive.includes('Pending optimistic steer'), 'optimistic steer excluded from #timeline-host while live');
  assert(liveWhileSteer.includes('turn-ai is-live') && liveWhileSteer.includes('Streaming turn 5 body'), '#live-turn-node renders live AI turn');
  const liveBodyPos = liveWhileSteer.indexOf('Streaming turn 5 body');
  const steerPos = liveWhileSteer.indexOf('[Steer] Mid-turn steer note');
  const queuePos = liveWhileSteer.indexOf('[Queued] Queued follow-up');
  const optSteerPos = liveWhileSteer.indexOf('[Steer] Pending optimistic steer');
  assert(liveBodyPos >= 0 && steerPos > liveBodyPos, 'mid-turn user_steer renders inside #live-turn-node AFTER .turn-ai.is-live');
  assert(queuePos > liveBodyPos, 'promptQueue renders inside #live-turn-node AFTER .turn-ai.is-live');
  assert(optSteerPos > liveBodyPos, 'optimistic steer renders inside #live-turn-node AFTER .turn-ai.is-live');

  // Complete turn 5 via assistant_message -> live-turn-node clears and user_steer renders in #timeline-host in seq order.
  ctx.window.AceLab.state.promptQueue = [];
  ctx.window.AceLab.state.optimisticMessages = ctx.window.AceLab.state.optimisticMessages.filter(m => m.clientId !== 'opt-steer-5');
  wsLive.emit('message', { data: JSON.stringify({ type: 'event', seq: 106, session_id: 's-ho', turn_seq: 5, layer: 1, kind: 'assistant_message', summary: 'Turn 5 final answer', created_at: 2105 }) });
  await flush(8);
  assert(getEl('live-turn-node').hidden === true && getEl('live-turn-node').innerHTML === '', '#live-turn-node cleared when turn 5 completes');
  const tlAfterDone = getEl('timeline-host').innerHTML;
  const pPrompt = tlAfterDone.indexOf('Turn 5 prompt');
  const pSteer = tlAfterDone.indexOf('[Steer] Mid-turn steer note');
  const pAnswer = tlAfterDone.indexOf('Turn 5 final answer');
  assert(pPrompt >= 0 && pSteer > pPrompt && pAnswer > pSteer, 'after assistant_message, user_steer renders in #timeline-host in chronological seq order');

  // ===== Wave 3 Feature 1 & 2: Clean Model Picker + Chat Effort Selector =====
  assert.strictEqual(getEl('effort-btn').hidden, false, 'effort-btn visible for effort-capable model-a on s-ho');
  assert.strictEqual(getEl('effort-btn-label').textContent, 'High', 'effort-btn-label displays formatted High effort');
  clickAction({ action: 'open-effort-menu' });
  const effortPopHTML = getEl('popover-host').innerHTML;
  assert(!getEl('popover-host').hidden, 'effort popover opened');
  assert(effortPopHTML.includes('Low') && effortPopHTML.includes('Medium') && effortPopHTML.includes('High') && effortPopHTML.includes('XHigh'), 'effort popover lists all supported efforts');
  clickAction({ action: 'select-effort', effort: 'xhigh' });
  await flush(10);
  const effortPatch = calls.find(c => c.kind === 'fetch' && c.method === 'PATCH' && c.url === '/api/v1/sessions/s-ho/model' && c.body && JSON.parse(c.body).effort === 'xhigh');
  assert(effortPatch, 'select-effort sends PATCH /api/v1/sessions/s-ho/model with effort=xhigh');
  assert.strictEqual(ctx.window.AceLab.state.currentSession.effort, 'xhigh', 'session effort updated to xhigh');
  assert.strictEqual(getEl('effort-btn-label').textContent, 'XHigh', 'effort-btn-label updated to XHigh');

  // Phone compose popover includes Effort section when active model supports efforts.
  ctx.window.AceLab.openPhoneComposePopover(getEl('phone-compose-menu-btn'));
  assert(getEl('popover-host').innerHTML.includes('EFFORT') && getEl('popover-host').innerHTML.includes('data-effort="xhigh"'), 'phone compose popover renders 1-tap Effort buttons');
  ctx.window.AceLab.closePopover(false);

  // Switching s-ho to effortless model-b hides effort-btn; switching back to model-a restores it.
  clickAction({ action: 'select-model', idx: '1' });
  await flush(10);
  assert.strictEqual(getEl('effort-btn').hidden, true, 'effort-btn hidden after switching s-ho to effortless model-b');
  clickAction({ action: 'select-model', idx: '0' });
  await flush(10);
  assert.strictEqual(getEl('effort-btn').hidden, false, 'effort-btn visible again after switching s-ho back to model-a');

  // Verify legacy fallback availableModelChoices deduplicates by (engine, model) and skips reviewer when other roles exist.
  const savedAvail = ctx.window.AceLab.state.availableModels;
  ctx.window.AceLab.state.availableModels = [];
  const fallbackChoices = ctx.window.AceLab.availableModelChoices();
  assert.strictEqual(fallbackChoices.length, 1, 'fallback skips reviewer when implementer exists');
  assert.strictEqual(fallbackChoices[0].model_id, 'model-a', 'fallback keeps implementer model-a');
  ctx.window.AceLab.state.availableModels = savedAvail;

  // ===== Wave 3 Feature 3: Interleaved Thinking & Tool Trace (Live + Persisted + Legacy) =====
  wsLive.emit('message', { data: JSON.stringify({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 6, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'turn_start', phase: 'starting', update_seq: 1, ts_ms: 2200000 }) }) });
  wsLive.emit('message', { data: JSON.stringify({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 6, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'thought_delta', phase: 'thinking', update_seq: 2, step_id: 'th-1', text: 'plan step', step_thinking_ms: 400, ts_ms: 2200400 }) }) });
  wsLive.emit('message', { data: JSON.stringify({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 6, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'tool_upsert', phase: 'tool', update_seq: 3, tool: { id: 'tool-1', kind: 'read', name: 'ace_read', locations: [{ path: 'alpha.go', line: 1 }], status: 'completed', duration_ms: 100 } }) }) });
  wsLive.emit('message', { data: JSON.stringify({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 6, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'thought_delta', phase: 'thinking', update_seq: 4, step_id: 'th-2', text: 'analyze step', step_thinking_ms: 600, ts_ms: 2201000 }) }) });
  wsLive.emit('message', { data: JSON.stringify({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 6, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'tool_upsert', phase: 'tool', update_seq: 5, tool: { id: 'tool-2', kind: 'edit', name: 'ace_edit', diff_path: 'beta.go', status: 'completed', duration_ms: 120 } }) }) });
  const liveTurn6 = ctx.window.AceLab.state.liveTurns['s-ho'];
  assert.strictEqual(liveTurn6.steps.length, 4, 'live turn tracks 4 interleaved steps');
  assert.strictEqual(liveTurn6.steps[0].expanded, false, 'preceding unpinned th-1 auto-collapsed after tool-1');
  assert.strictEqual(liveTurn6.steps[2].expanded, false, 'preceding unpinned th-2 auto-collapsed after tool-2');
  ctx.window.AceLab.patchLiveTurnNode();
  const liveInterleavedHTML = getEl('live-turn-node').innerHTML;
  assert(liveInterleavedHTML.includes('trace-steps-stack'), 'live interleaved trace wrapped in .trace-steps-stack');
  assert(liveInterleavedHTML.includes('think-row') && liveInterleavedHTML.includes('tool-row'), 'live DOM renders .think-row and .tool-row directly while streaming');
  assert(!liveInterleavedHTML.includes('trace-summary-btn'), 'live DOM does not collapse into .trace-summary-btn');
  const lTh1Pos = liveInterleavedHTML.indexOf('data-step-id="th-1"');
  const lTool1Pos = liveInterleavedHTML.indexOf('alpha.go');
  const lTh2Pos = liveInterleavedHTML.indexOf('data-step-id="th-2"');
  const lTool2Pos = liveInterleavedHTML.indexOf('beta.go');
  assert(lTh1Pos >= 0 && lTool1Pos > lTh1Pos && lTh2Pos > lTool1Pos && lTool2Pos > lTh2Pos, 'live DOM renders th-1 < tool-1 < th-2 < tool-2 in exact interleaved order');
  assert.strictEqual((liveInterleavedHTML.match(/think-row/g) || []).length, 2, 'live DOM renders two separate .think-row blocks');

  // Pin th-1 open via toggle-thinking and verify subsequent text_delta preserves user-pinned disclosure!
  clickAction({ action: 'toggle-thinking', thinkKey: liveTurn6.id + '-th-1', stepId: 'th-1', live: '1' });
  assert.strictEqual(liveTurn6.steps[0].expanded, true, 'user toggle opens th-1');
  wsLive.emit('message', { data: JSON.stringify({ type: 'stream_delta', seq: 0, session_id: 's-ho', turn_seq: 6, kind: 'stream_delta', payload: JSON.stringify({ delta_kind: 'text_delta', phase: 'streaming', update_seq: 6, text: 'Interleaved live text', ts_ms: 2201500 }) }) });
  ctx.window.AceLab.patchLiveTurnNode();
  assert(getEl('live-turn-node').innerHTML.includes('plan step'), 'user-pinned th-1 stays open across streaming text_delta');

  // Persisted assistant_message with interleaved steps matches live DOM order 1:1.
  wsLive.emit('message', { data: JSON.stringify({
    type: 'event', seq: 107, session_id: 's-ho', turn_seq: 6, layer: 1, kind: 'assistant_message',
    summary: 'Interleaved persisted answer',
    payload: JSON.stringify({
      v: 1, turn_seq: 6, update_seq: 6, phase: 'done',
      reasoning: 'plan step\n\nanalyze step', thinking_ms: 1000, duration_ms: 1800,
      tool_calls: [
        { id: 'tool-1', kind: 'read', name: 'ace_read', locations: [{ path: 'alpha.go', line: 1 }], status: 'completed', duration_ms: 100 },
        { id: 'tool-2', kind: 'edit', name: 'ace_edit', diff_path: 'beta.go', status: 'completed', duration_ms: 120 }
      ],
      steps: [
        { kind: 'thinking', id: 'th-1', text: 'plan step', thinking_ms: 400 },
        { kind: 'tool', id: 'tool-1' },
        { kind: 'thinking', id: 'th-2', text: 'analyze step', thinking_ms: 600 },
        { kind: 'tool', id: 'tool-2' }
      ]
    }),
    created_at: 2210
  }) });
  await flush(8);
  const tlCollapsed = getEl('timeline-host').innerHTML;
  assert(tlCollapsed.includes('class="trace-summary-btn"') && tlCollapsed.includes('data-trace-key="ev-107"') && tlCollapsed.includes('aria-expanded="false"'), 'completed assistant_message collapses thinking & tools behind .trace-summary-btn with aria-expanded=false');
  assert(tlCollapsed.includes('2 tool calls'), 'collapsed summary displays tool call count');
  assert(!tlCollapsed.includes('think-row') && !tlCollapsed.includes('tool-row'), 'completed turn hides .think-row and .tool-row until trace summary is clicked');

  // Clicking .trace-summary-btn (toggle-trace) reveals interleaved th-1 -> tool-1 -> th-2 -> tool-2 in exact order.
  clickAction({ action: 'toggle-trace', traceKey: 'ev-107' });
  const tlInterleaved = getEl('timeline-host').innerHTML;
  assert(tlInterleaved.includes('data-trace-key="ev-107" aria-expanded="true"'), 'toggle-trace sets aria-expanded=true');
  assert(tlInterleaved.includes('think-row') && tlInterleaved.includes('tool-row'), 'expanding trace summary reveals .think-row and .tool-row blocks');
  const pTh1Pos = tlInterleaved.indexOf('data-think-key="ev-107-th-1"');
  const pTool1Pos = tlInterleaved.indexOf('alpha.go', pTh1Pos);
  const pTh2Pos = tlInterleaved.indexOf('data-think-key="ev-107-th-2"');
  const pTool2Pos = tlInterleaved.indexOf('beta.go', pTh2Pos);
  assert(pTh1Pos >= 0 && pTool1Pos > pTh1Pos && pTh2Pos > pTool1Pos && pTool2Pos > pTh2Pos, 'persisted DOM renders th-1 < tool-1 < th-2 < tool-2 in exact interleaved order');
  clickAction({ action: 'toggle-thinking', thinkKey: 'ev-107-th-1', stepId: 'th-1', live: '0' });
  assert(getEl('timeline-host').innerHTML.includes('plan step'), 'toggling persisted ev-107-th-1 reveals plan step');
  assert(!getEl('timeline-host').innerHTML.includes('analyze step'), 'ev-107-th-2 remains collapsed until toggled');

  // Re-clicking toggle-trace collapses the completed trace again.
  clickAction({ action: 'toggle-trace', traceKey: 'ev-107' });
  const tlReCollapsed = getEl('timeline-host').innerHTML;
  assert(tlReCollapsed.includes('data-trace-key="ev-107" aria-expanded="false"'), 'second toggle-trace sets aria-expanded=false');
  assert(!tlReCollapsed.includes('think-row') && !tlReCollapsed.includes('tool-row'), 're-collapsing hides .think-row and .tool-row again');

  // Summary label variants on renderCollapsedCompletedTraceHTML.
  assert.strictEqual(ctx.window.AceLab.renderCollapsedCompletedTraceHTML({ steps: [], tools: [], thinking: null }, 'empty-1'), '', 'empty trace renders empty string');
  const thoughtsOnlyHTML = ctx.window.AceLab.renderCollapsedCompletedTraceHTML({
    thinking: { text: 'just thinking', durationSec: 2.5 },
    steps: [{ kind: 'thinking', id: 'th-1', text: 'just thinking', durationSec: 2.5 }],
    tools: []
  }, 'th-only-1');
  assert(thoughtsOnlyHTML.includes('Thought for') && !thoughtsOnlyHTML.includes('tool call'), 'thoughts-only trace renders Thought for <dur>');
  const noDurBothHTML = ctx.window.AceLab.renderCollapsedCompletedTraceHTML({
    thinking: null,
    steps: [
      { kind: 'thinking', id: 'th-1', text: 'first', durationSec: 0 },
      { kind: 'thinking', id: 'th-2', text: 'second', durationSec: 0 },
      { kind: 'tool', id: 't1' }
    ],
    tools: [{ id: 't1', kind: 'exec', name: 'ace_exec', target: 'go test', status: 'failed' }]
  }, 'nodur-1');
  assert(noDurBothHTML.includes('2 thoughts · 1 tool call') && noDurBothHTML.includes('trace-summary-fail') && noDurBothHTML.includes('1 failed'), 'zero-duration trace with failed tool renders count and failed badge');

  // Legacy TurnTrace without steps still renders cleanly via fallback synthesis.
  const legacyParsed = ctx.window.AceLab.parseTurnTrace(JSON.stringify({
    v: 1, reasoning: 'legacy thought', thinking_ms: 500,
    tool_calls: [{ id: 'lt-1', kind: 'execute', name: 'ace_exec', title: 'legacy cmd', status: 'completed' }]
  }));
  assert(legacyParsed && legacyParsed.steps.length === 2 && legacyParsed.steps[0].kind === 'thinking' && legacyParsed.steps[1].kind === 'tool', 'legacy TurnTrace synthesizes fallback steps');

  // ===== Wave 3 Feature 4: Per-Session In-Progress Prompt Buffer =====
  getEl('chat-in').value = 'unsent A';
  getEl('chat-in').dispatch('input', {});
  await ctx.window.AceLab.selectSession('s-origin');
  await flush(8);
  assert.strictEqual(getEl('chat-in').value, '', 'switching to s-origin clears composer for empty buffer');
  getEl('chat-in').value = 'unsent B';
  getEl('chat-in').dispatch('input', {});
  await ctx.window.AceLab.selectSession('s-ho');
  await flush(8);
  assert.strictEqual(getEl('chat-in').value, 'unsent A', 'switching back to s-ho restores unsent A');
  const storedSessionInputs = JSON.parse(storageMap.get('ace_lab_session_inputs_v1') || '{}');
  assert.strictEqual(storedSessionInputs['s-ho'].text, 'unsent A', 'localStorage persists s-ho unsent prompt');
  assert.strictEqual(storedSessionInputs['s-origin'].text, 'unsent B', 'localStorage persists s-origin unsent prompt');

  // Sending on s-origin clears s-origin buffer from state & localStorage while keeping s-ho intact.
  await ctx.window.AceLab.selectSession('s-origin');
  await flush(8);
  assert.strictEqual(getEl('chat-in').value, 'unsent B', 'switching back to s-origin restores unsent B');
  clickAction({ action: 'send-msg', delivery: 'send' });
  await flush(10);
  const storedInputsAfterSend = JSON.parse(storageMap.get('ace_lab_session_inputs_v1') || '{}');
  assert(!storedInputsAfterSend['s-origin'], 'sending clears s-origin prompt buffer');
  assert.strictEqual(storedInputsAfterSend['s-ho'].text, 'unsent A', 'sending on s-origin preserves s-ho prompt buffer');

  // ===== Wave 3 Feature 5: Multi-Draft New-Session Initial Prompt Feature =====
  const postsBeforeNewDraft = calls.filter(c => c.kind === 'fetch' && c.method === 'POST' && c.url === '/api/v1/sessions').length;
  clickAction({ action: 'start-draft', projectId: 'proj-a' });
  assert.strictEqual(calls.filter(c => c.kind === 'fetch' && c.method === 'POST' && c.url === '/api/v1/sessions').length, postsBeforeNewDraft, '+ New draft triggers 0 HTTP POSTs');
  assert(getEl('timeline-host').innerHTML.includes('draft-composer-bar'), 'draft view renders .draft-composer-bar');
  clickAction({ action: 'select-effort', effort: 'xhigh' });
  assert.strictEqual(ctx.window.AceLab.state.draft.effort, 'xhigh', 'draft effort updated to xhigh');
  getEl('chat-in').value = 'initial draft prompt';
  getEl('chat-in').dispatch('input', {});
  const savedDraftId = ctx.window.AceLab.state.draft.id;

  // Switch back to s-ho: draft auto-saved in DRAFTS section & localStorage; s-ho buffer restored!
  await ctx.window.AceLab.selectSession('s-ho');
  await flush(8);
  assert.strictEqual(getEl('chat-in').value, 'unsent A', 's-ho unsent prompt restored after leaving draft');
  const sbWithDraft = getEl('sidebar-sections').innerHTML;
  assert(sbWithDraft.includes('<span>DRAFTS</span>') && sbWithDraft.includes('draft-session-item') && sbWithDraft.includes('initial draft prompt'), 'sidebar renders DRAFTS section with saved draft');
  const storedDrafts = JSON.parse(storageMap.get('ace_lab_new_drafts_v1') || '[]');
  assert(storedDrafts.some(d => d.id === savedDraftId && d.text === 'initial draft prompt' && d.effort === 'xhigh'), 'localStorage persists saved new-session draft with text and effort');

  // Verify + New menu and Ctrl+K palette list the saved draft.
  ctx.window.AceLab.openNewDropdown(getEl('new-session-btn'));
  assert(getEl('popover-host').innerHTML.includes('SAVED DRAFTS (1)') && getEl('popover-host').innerHTML.includes('initial draft prompt'), '+ New menu lists saved draft');
  ctx.window.AceLab.closePopover(false);
  keydownHandlers.forEach(fn => fn({ ctrlKey: true, key: 'k', preventDefault() {} }));
  await flush(6);
  assert(getEl('modal-box').innerHTML.includes('Draft: initial draft prompt'), 'Ctrl+K palette lists saved draft');
  clickAction({ action: 'close-modal' });

  // Resume saved draft -> restores prompt, model, and effort!
  clickAction({ action: 'resume-draft', draftId: savedDraftId });
  await flush(4);
  assert.strictEqual(ctx.window.AceLab.state.currentSessionId, null, 'resuming draft clears currentSessionId');
  assert.strictEqual(getEl('chat-in').value, 'initial draft prompt', 'resuming draft restores prompt text');
  assert.strictEqual(ctx.window.AceLab.state.draft.effort, 'xhigh', 'resuming draft restores effort');
  assert.strictEqual(getEl('effort-btn-label').textContent, 'XHigh', 'resuming draft restores effort-btn-label');

  // Send resumed draft -> POST /api/v1/sessions sends effort=xhigh and removes draft from DRAFTS!
  clickAction({ action: 'send-msg', delivery: 'send' });
  await flush(12);
  const allCreates = calls.filter(c => c.kind === 'fetch' && c.method === 'POST' && c.url === '/api/v1/sessions');
  const draftCreateBody = JSON.parse(allCreates[allCreates.length - 1].body);
  assert.strictEqual(draftCreateBody.initial_message, 'initial draft prompt', 'sending resumed draft posts initial_message');
  assert.strictEqual(draftCreateBody.effort, 'xhigh', 'sending resumed draft posts effort=xhigh');
  assert.strictEqual(ctx.window.AceLab.state.newDrafts.length, 0, 'sent draft removed from state.newDrafts');
  assert(!getEl('sidebar-sections').innerHTML.includes('<span>DRAFTS</span>'), 'DRAFTS section removed after sending last draft');

  // Explicit Save Draft + Discard Draft flow.
  clickAction({ action: 'start-draft', projectId: '' });
  const blankDraftId = ctx.window.AceLab.state.draft.id;
  clickAction({ action: 'save-draft' });
  assert.strictEqual(ctx.window.AceLab.state.newDrafts.length, 1, 'save-draft explicitly persists blank draft');
  clickAction({ action: 'discard-draft', draftId: blankDraftId });
  assert.strictEqual(ctx.window.AceLab.state.newDrafts.length, 0, 'discard-draft removes saved draft');

  process.exit(0);
})().catch(err => { console.error(err); process.exit(1); });
`
	harnessPath := filepath.Join(tmpDir, "harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write harness.js: %v", err)
	}
	cmdArgs := append([]string{harnessPath}, scriptPaths...)
	cmd := exec.Command(nodePath, cmdArgs...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA behavior smoke failed: %v\n%s", cerr, string(out))
	}
}

func TestEmbeddedSPAFrontendUXFixes(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()
	tmpDir := t.TempDir()
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, rerr := fs.ReadFile(staticFS, scriptRel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, rerr)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if merr := os.MkdirAll(filepath.Dir(dst), 0o700); merr != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, merr)
		}
		if werr := os.WriteFile(dst, jsBytes, 0o600); werr != nil {
			t.Fatalf("write %s: %v", scriptRel, werr)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');

const scriptFiles = process.argv.slice(2);

function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}

function makeEl(id, tag = 'div') {
  const attrs = new Map();
  const elListeners = {};
  let htmlVal = '';
  let htmlWrites = 0;
  return {
    id, tagName: tag.toUpperCase(), value: '', textContent: '', hidden: false,
    disabled: false, style: { setProperty() {} }, dataset: {}, scrollTop: 0, scrollHeight: 400, clientHeight: 400,
    classList: makeClassList(), className: '',
    get innerHTML() { return htmlVal; },
    set innerHTML(v) { htmlVal = String(v); htmlWrites++; },
    get _htmlWrites() { return htmlWrites; },
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    hasAttribute(k) { return attrs.has(k); },
    addEventListener(ev, fn) { elListeners[ev] = elListeners[ev] || []; elListeners[ev].push(fn); },
    removeEventListener() {},
    dispatch(ev, payload) { (elListeners[ev] || []).forEach(fn => fn(payload || {})); },
    focus() {}, select() {}, click() { (elListeners.click || []).forEach(fn => fn({ currentTarget: this, target: this })); },
    contains(other) { return other === this; },
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 0, right: 276, top: 0, bottom: 100, width: 276, height: 100 }; },
    scrollIntoView() {}
  };
}

const elements = new Map();
const getEl = (id) => {
  if (!elements.has(id)) elements.set(id, makeEl(id));
  return elements.get(id);
};

// Give #live-turn-node real slot querySelector support so we can verify independent slot patching!
const liveSlots = {
  meta: makeEl('slot-meta'),
  starting: makeEl('slot-starting'),
  trace: makeEl('slot-trace'),
  prose: makeEl('slot-prose'),
  post: makeEl('slot-post')
};
const liveNode = getEl('live-turn-node');
let liveSlotsMounted = false;
const origLiveDesc = Object.getOwnPropertyDescriptor(liveNode, 'innerHTML');
Object.defineProperty(liveNode, 'innerHTML', {
  get() { return origLiveDesc.get.call(liveNode); },
  set(v) {
    origLiveDesc.set.call(liveNode, v);
    liveSlotsMounted = String(v).includes('data-live-slot="trace"');
  }
});
liveNode.querySelector = (sel) => {
  if (!liveSlotsMounted) return null;
  const m = sel.match(/\[data-live-slot="([^"]+)"\]/);
  return m ? (liveSlots[m[1]] || null) : null;
};

const listeners = {};
const calls = [];
const wsInstances = [];
let pendingTimers = [];
let nextTimer = 1;

const sessionMain = {
  id: 's-1', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
  accent_token: 'aqua', title: 'Main Session', mode: 'act', unattended_mode: false,
  role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', attention_state: 'idle', turn_count: 2, updated_at: 1000
};

let reconnectSessionResp = null;

const ctx = {
  console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
  localStorage: { getItem: () => null, setItem: () => {} },
  navigator: { clipboard: { writeText: async () => {} } },
  WebSocket: class FakeWS {
    constructor(url) {
      calls.push({ kind: 'ws', url });
      this.url = url;
      this.readyState = 1;
      this.handlers = {};
      wsInstances.push(this);
    }
    addEventListener(ev, fn) { this.handlers[ev] = this.handlers[ev] || []; this.handlers[ev].push(fn); }
    emit(ev, payload) { (this.handlers[ev] || []).forEach(fn => fn(payload)); }
    close() { this.readyState = 3; this.emit('close', {}); }
  },
  IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
  setTimeout: (fn, ms) => { const id = nextTimer++; pendingTimers.push({ id, fn, ms }); return id; },
  clearTimeout: (id) => { pendingTimers = pendingTimers.filter(t => t.id !== id); },
  setInterval: () => 1,
  clearInterval: () => {},
  fetch: async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    const body = opts && opts.body;
    calls.push({ kind: 'fetch', method, url, body });
    const makeResp = (status, obj) => ({
      ok: status >= 200 && status < 300,
      status,
      headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
      json: async () => obj,
      text: async () => JSON.stringify(obj)
    });
    if (url.startsWith('/api/v1/bootstrap')) {
      return makeResp(200, {
        projects: [{ id: 'proj-a', monogram: 'ALP', display_name: 'alpha', accent_token: 'aqua', pinned_rank: 1, session_count: 1, needs_attention_count: 0 }],
        general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
        workers_summary: { warm: 1, max_warm: 2, running: 0 },
        quota: [{ allowed: true, bucket: 'default', remaining_ratio: 0.9, quota_warning: false }],
        offload_leases: [],
        sessions: { needs_attention: [], active_now: [], recent: [sessionMain] },
        active_flows: [{ id: 'f-1', title: 'Build Flow', current_wave: 1, total_waves: 2, status: 'running' }],
        events_delta: [],
        latest_seq: 20
      });
    }
    if (url === '/api/v1/ops') {
      return makeResp(200, {
        incidents: [], reversible_facts: [], knowledge_flags: {},
        engine_inspector: {
          engines: {
            'eng-1': { Command: 'fake-1', SupportsMidTurnSteer: true },
            'eng-2': { Command: 'fake-2', SupportsMidTurnSteer: false }
          },
          routing: {
            Roles: {
              implementer: { Engine: 'eng-1', Model: 'model-a', BehaviorProfile: 'prof-a' },
              reviewer: { Engine: 'eng-2', Model: 'model-b', BehaviorProfile: 'prof-b' }
            }
          },
          profiles: { 'prof-a': {}, 'prof-b': {} },
          audits: {}
        }
      });
    }
    if (url === '/api/v1/sessions/s-1?after_seq=0') {
      return makeResp(200, {
        session: sessionMain,
        events: [
          {
            seq: 11, session_id: 's-1', turn_seq: 2, layer: 1, kind: 'assistant_message',
            summary_text: 'Latest persisted answer',
            payload_json: JSON.stringify({
              v: 1, turn_seq: 2, duration_ms: 1200,
              tool_calls: [{ id: 'fail1', kind: 'execute', name: 'ace_exec', title: 'go test', status: 'failed', output_preview: 'FAIL output' }]
            }),
            created_at: 1010
          }
        ],
        has_more: true,
        oldest_seq: 11,
        checkpoints: [],
        prompt_queue: [],
        handoff_card: null
      });
    }
    if (url === '/api/v1/sessions/s-1?before_seq=11&limit=200') {
      return makeResp(200, {
        session: sessionMain,
        events: [
          { seq: 5, session_id: 's-1', turn_seq: 1, layer: 1, kind: 'user_message', summary_text: 'Earlier user message', created_at: 900 },
          { seq: 6, session_id: 's-1', turn_seq: 1, layer: 1, kind: 'assistant_message', summary_text: 'Earlier assistant reply', created_at: 910 }
        ],
        has_more: false,
        oldest_seq: 5,
        checkpoints: [],
        prompt_queue: []
      });
    }
    if (url.startsWith('/api/v1/sessions/s-1?after_seq=') && reconnectSessionResp) {
      return makeResp(200, reconnectSessionResp);
    }
    if (url === '/api/v1/sessions/s-1/evidence') {
      return makeResp(200, {
        turn_seq: 2,
        manifest: {
          checks: [{
            check_name: 'ui-diff',
            status: 'passed',
            presentation_mode: 'before_after',
            dom_invariant_violations: [],
            captures: [
              { viewport: 'desktop', before_blob: '1'.repeat(64), after_blob: '2'.repeat(64), diff_blob: '3'.repeat(64), pixel_diff_ratio: 0.01 },
              { viewport: 'tablet', before_blob: '4'.repeat(64), after_blob: '5'.repeat(64), diff_blob: '6'.repeat(64), pixel_diff_ratio: 0.02 },
              { viewport: 'phone', before_blob: '7'.repeat(64), after_blob: '8'.repeat(64), diff_blob: '9'.repeat(64), pixel_diff_ratio: 0.03 }
            ]
          }]
        }
      });
    }
    if (url === '/api/v1/sessions/s-1/messages' && method === 'POST') {
      const parsed = JSON.parse(body || '{}');
      if (parsed.delivery === 'queue') {
        return makeResp(202, { delivery: 'queue', queue_id: 'q-42' });
      }
      return makeResp(202, { delivery: 'send', event_seq: 21 });
    }
    if (url === '/api/v1/sessions/s-1/queue/q-42' && method === 'DELETE') {
      return makeResp(200, { cancelled: true });
    }
    if (url.startsWith('/api/v1/sessions/s-1/files?')) {
      return makeResp(200, {
        session_id: 's-1',
        root: { id: 'worktree', label: 'alpha', monogram: 'ALP', accent_token: 'aqua', path: '/tmp/alpha', read_only: false },
        roots: [{ id: 'worktree', label: 'alpha', monogram: 'ALP', accent_token: 'aqua', path: '/tmp/alpha', read_only: false }],
        path: '/tmp/alpha', rel_path: '', parent_rel: '',
        entries: [
          { name: 'README.md', path: '/tmp/alpha/README.md', rel_path: 'README.md', is_dir: false, size: 42, kind: 'markdown' },
          { name: 'main.go', path: '/tmp/alpha/main.go', rel_path: 'main.go', is_dir: false, size: 120, kind: 'code' }
        ]
      });
    }
    if (url === '/api/v1/flows/f-1/cancel' && method === 'POST') {
      return makeResp(200, { id: 'f-1', status: 'cancelled' });
    }
    if (url === '/api/v1/flows/f-1/nodes/n1/steer' && method === 'POST') {
      return makeResp(202, { status: 'retrying' });
    }
    if (url === '/api/v1/flows/f-1') {
      return makeResp(200, { id: 'f-1', title: 'Build Flow', current_wave: 1, total_waves: 2, status: 'cancelled', nodes: [] });
    }
    if (url === '/api/v1/flows?include_graph=true') {
      return makeResp(200, { flows: [{ id: 'f-1', title: 'Build Flow', current_wave: 1, total_waves: 2, status: 'cancelled', nodes: [], edges: [] }] });
    }
    if (url === '/api/v1/flows') {
      return makeResp(200, { flows: [{ id: 'f-1', title: 'Build Flow', current_wave: 1, total_waves: 2, status: 'cancelled' }] });
    }
    return makeResp(200, {});
  },
  document: {
    readyState: 'complete',
    body: { classList: makeClassList() },
    getElementById: getEl,
    querySelectorAll: () => [],
    addEventListener: (ev, fn) => { listeners[ev] = listeners[ev] || []; listeners[ev].push(fn); }
  },
  window: {
    innerWidth: 1280, innerHeight: 800,
    location: { protocol: 'http:', host: '127.0.0.1:8790' },
    visualViewport: { height: 800, addEventListener() {} },
    addEventListener() {}
  }
};

vm.createContext(ctx);
for (const scriptPath of scriptFiles) {
  vm.runInContext(fs.readFileSync(scriptPath, 'utf8'), ctx, { filename: scriptPath });
}

async function flush(ticks = 12) {
  for (let i = 0; i < ticks; i++) {
    await new Promise(r => setImmediate(r));
  }
}

(async () => {
  await flush(12);
  const AceLab = ctx.window.AceLab;
  const keydownHandlers = listeners.keydown || [];
  const inputHandlers = listeners.input || [];
  const clickHandlers = listeners.click || [];
  const clickAction = (dataset) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-action]' ? { dataset } : null }
  }));

  // 1. IME isComposing / keyCode=229 guard on chat-in & inline-rename-in, plus Phone Enter newline behavior.
  const postsBeforeIME = calls.filter(c => c.method === 'POST' && c.url.endsWith('/messages')).length;
  getEl('chat-in').value = '日本語変換中';
  let prevented = false;
  getEl('chat-in').dispatch('keydown', { key: 'Enter', isComposing: true, preventDefault() { prevented = true; } });
  getEl('chat-in').dispatch('keydown', { key: 'Enter', keyCode: 229, preventDefault() { prevented = true; } });
  await flush(6);
  assert.strictEqual(prevented, false, 'IME composition Enter must not call preventDefault on chat-in');
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.endsWith('/messages')).length, postsBeforeIME, 'IME Enter must not send message');

  // Phone viewport plain Enter does NOT send (allows newline).
  ctx.window.innerWidth = 412;
  getEl('chat-in').dispatch('keydown', { key: 'Enter', shiftKey: false, isComposing: false, keyCode: 13, preventDefault() { prevented = true; } });
  await flush(6);
  assert.strictEqual(prevented, false, 'Phone viewport plain Enter must allow newline');
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.endsWith('/messages')).length, postsBeforeIME, 'Phone Enter must not send message');

  // Desktop viewport plain Enter DOES send.
  ctx.window.innerWidth = 1280;
  getEl('chat-in').dispatch('keydown', { key: 'Enter', shiftKey: false, isComposing: false, keyCode: 13, preventDefault() { prevented = true; } });
  await flush(8);
  assert.strictEqual(prevented, true, 'Desktop Enter calls preventDefault and sends');
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.endsWith('/messages')).length, postsBeforeIME + 1, 'Desktop Enter sends message');

  // inline-rename-in IME guard: isComposing and keyCode===229 must not commit rename.
  AceLab.state.renamingSid = 's-1';
  const patchesBeforeIME = calls.filter(c => c.method === 'PATCH').length;
  keydownHandlers.forEach(fn => fn({ target: { id: 'inline-rename-in', value: '変換中' }, key: 'Enter', isComposing: true, preventDefault() {} }));
  keydownHandlers.forEach(fn => fn({ target: { id: 'inline-rename-in', value: '変換中' }, key: 'Enter', keyCode: 229, preventDefault() {} }));
  await flush(6);
  assert.strictEqual(AceLab.state.renamingSid, 's-1', 'inline-rename-in IME Enter keeps renaming active');
  assert.strictEqual(calls.filter(c => c.method === 'PATCH').length, patchesBeforeIME, 'inline-rename-in IME Enter triggers zero PATCHes');
  AceLab.state.renamingSid = null;

  // 2. #fv-filter-in updates #fv-list-body ONLY without replacing #file-drawer.innerHTML, and Escape closes file drawer.
  clickAction({ action: 'toggle-files' });
  await flush(10);
  assert(!getEl('file-drawer').hidden, 'file drawer opened');
  assert(getEl('file-drawer').innerHTML.includes('id="fv-list-body"'), 'file drawer splits list into #fv-list-body');
  const drawerWritesBeforeFilter = getEl('file-drawer')._htmlWrites;
  inputHandlers.forEach(fn => fn({ target: { id: 'fv-filter-in', value: 'main' } }));
  assert.strictEqual(getEl('file-drawer')._htmlWrites, drawerWritesBeforeFilter, 'fv-filter-in must NEVER overwrite #file-drawer.innerHTML');
  assert(getEl('fv-list-body').innerHTML.includes('main.go') && !getEl('fv-list-body').innerHTML.includes('README.md'), 'fv-list-body filtered to matching entry');

  // Escape closes file drawer when no popover/modal/selectedNode is open.
  keydownHandlers.forEach(fn => fn({ key: 'Escape', preventDefault() {} }));
  assert.strictEqual(AceLab.state.filePanelOpen, false, 'Escape closes file drawer');
  assert.strictEqual(getEl('file-drawer').hidden, true, 'file drawer hidden after Escape');

  // 3. Non-destructive flow-inline-cancel uses POST .../cancel (zero DELETE) & flow-inline-retry shows clear toast.
  clickAction({ action: 'flow-inline-cancel', runId: 'f-1' });
  await flush(10);
  assert(calls.some(c => c.method === 'POST' && c.url === '/api/v1/flows/f-1/cancel'), 'flow-inline-cancel uses POST /api/v1/flows/{id}/cancel');
  assert(!calls.some(c => c.method === 'DELETE' && c.url === '/api/v1/flows/f-1'), 'flow-inline-cancel must NOT send DELETE');
  assert(calls.some(c => c.method === 'GET' && c.url === '/api/v1/flows?include_graph=true'), 'flow-inline-cancel refreshes flow list with include_graph=true');

  clickAction({ action: 'flow-inline-retry', runId: 'f-1', nodeId: 'n1' });
  await flush(10);
  assert(getEl('toast').innerHTML.includes('Retry &amp; downstream resume started'), 'flow-inline-retry shows async resume feedback');

  // 4. Queued prompt immediate display in #queued-strip & cancel action (DELETE /queue/{qid}).
  getEl('chat-in').value = 'Follow-up queued task';
  clickAction({ action: 'send-msg', delivery: 'queue' });
  await flush(10);
  assert.strictEqual(AceLab.state.promptQueue.length, 1, 'queued prompt pushed into state.promptQueue immediately');
  assert.strictEqual(AceLab.state.promptQueue[0].id, 'q-42', 'queue_id captured');
  assert(!getEl('queued-strip').hidden && getEl('queued-strip').innerHTML.includes('Follow-up queued task') && getEl('queued-strip').innerHTML.includes('data-action="cancel-queued"'), 'queued prompt rendered immediately with cancel button');

  clickAction({ action: 'cancel-queued', qid: 'q-42', idx: '0' });
  assert.strictEqual(AceLab.state.promptQueue.length, 0, 'cancel-queued updates state.promptQueue immediately');
  assert.strictEqual(getEl('queued-strip').hidden, true, 'queued-strip hidden immediately after cancel');
  await flush(8);
  assert(calls.some(c => c.method === 'DELETE' && c.url === '/api/v1/sessions/s-1/queue/q-42'), 'cancel-queued calls DELETE /api/v1/sessions/{sid}/queue/{qid}');

  // 5. Session history pagination ("Load earlier messages") prepends older events and preserves scroll offset.
  assert(getEl('timeline-host').innerHTML.includes('data-action="load-older-events"'), 'Load earlier messages button rendered when has_more is true');
  const chatScroll = getEl('chat-scroll');
  chatScroll.scrollTop = 20;
  chatScroll.scrollHeight = 500;
  // Simulate scrollHeight growing when older messages are prepended.
  const origTimelineDesc = Object.getOwnPropertyDescriptor(getEl('timeline-host'), 'innerHTML');
  let simulateGrowth = true;
  Object.defineProperty(getEl('timeline-host'), 'innerHTML', {
    get() { return origTimelineDesc.get.call(getEl('timeline-host')); },
    set(v) {
      origTimelineDesc.set.call(getEl('timeline-host'), v);
      if (simulateGrowth && String(v).includes('Earlier user message')) {
        chatScroll.scrollHeight = 820;
        simulateGrowth = false;
      }
    }
  });
  clickAction({ action: 'load-older-events' });
  await flush(10);
  assert(calls.some(c => c.method === 'GET' && c.url === '/api/v1/sessions/s-1?before_seq=11&limit=200'), 'load-older-events fetches before_seq=11&limit=200');
  assert.strictEqual(AceLab.state.eventsHasMore, false, 'eventsHasMore updated to false');
  assert.strictEqual(AceLab.state.eventsOldestSeq, 5, 'eventsOldestSeq updated to 5');
  assert.strictEqual(chatScroll.scrollTop, 340, 'scrollTop preserved (20 + (820 - 500) = 340)');
  const tlPaginated = getEl('timeline-host').innerHTML;
  assert(tlPaginated.indexOf('Earlier user message') < tlPaginated.indexOf('Latest persisted answer'), 'older messages prepended before newer messages');
  assert(!tlPaginated.includes('data-action="load-older-events"'), 'Load earlier messages button hidden once has_more is false');

  // 6. Completed turn trace & failed tool default collapsed; expanding trace reveals tool row, clicking tool expands/collapses output.
  assert(getEl('timeline-host').innerHTML.includes('data-trace-key="ev-11" aria-expanded="false"'), 'completed turn ev-11 trace defaults collapsed');
  assert(getEl('timeline-host').innerHTML.includes('1 tool call') && getEl('timeline-host').innerHTML.includes('1 failed'), 'completed turn ev-11 summary shows tool and failed count');
  assert(!getEl('timeline-host').innerHTML.includes('FAIL output'), 'completed turn ev-11 hides failed tool output by default');
  clickAction({ action: 'toggle-trace', traceKey: 'ev-11' });
  assert(getEl('timeline-host').innerHTML.includes('data-trace-key="ev-11" aria-expanded="true"'), 'toggle-trace expands ev-11 summary');
  assert(getEl('timeline-host').innerHTML.includes('data-tid="ev-11-fail1"'), 'expanding ev-11 trace reveals failed tool row');
  assert(!getEl('timeline-host').innerHTML.includes('FAIL output'), 'completed turn failed tool drawer stays collapsed until explicitly clicked');
  clickAction({ action: 'toggle-tool', tid: 'ev-11-fail1', failed: '1', live: '0' });
  assert(AceLab.state.expandedTools.has('ev-11-fail1'), 'completed failed tool key added to expandedTools');
  assert(getEl('timeline-host').innerHTML.includes('FAIL output'), 'completed failed tool expanded cleanly');
  clickAction({ action: 'toggle-tool', tid: 'ev-11-fail1', failed: '1', live: '0' });
  assert(!AceLab.state.expandedTools.has('ev-11-fail1'), 'completed failed tool key removed on second click');
  assert(!getEl('timeline-host').innerHTML.includes('FAIL output'), 'completed failed tool collapsed cleanly');

  // 7. Streaming stability: patchLiveTurnNode updates prose slot independently without replacing trace slot DOM.
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 3, payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 3, payload: JSON.stringify({ delta_kind: 'tool_upsert', update_seq: 2, tool: { id: 'lt1', kind: 'execute', name: 'ace_exec', title: 'go test', status: 'failed', output_preview: 'live fail' } }) });
  AceLab.patchLiveTurnNode();
  const traceWritesAfterTool = liveSlots.trace._htmlWrites;
  const proseWritesBeforeText = liveSlots.prose._htmlWrites;
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 3, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 3, text: 'Hello ' }) });
  AceLab.patchLiveTurnNode();
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 3, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 4, text: 'world' }) });
  AceLab.patchLiveTurnNode();
  assert.strictEqual(liveSlots.trace._htmlWrites, traceWritesAfterTool, 'streaming text_delta must NEVER overwrite trace slot DOM');
  assert(liveSlots.prose._htmlWrites > proseWritesBeforeText, 'streaming text_delta updates prose slot independently');
  assert(liveSlots.prose.innerHTML.includes('Hello world'), 'prose slot contains streamed markdown');

  // Toggling a live tool patches only live turn node, not full timeline-host.
  const timelineWritesBeforeLiveToggle = getEl('timeline-host')._htmlWrites;
  clickAction({ action: 'toggle-tool', tid: 'live-s-1-3-lt1', failed: '1', live: '1' });
  assert.strictEqual(getEl('timeline-host')._htmlWrites, timelineWritesBeforeLiveToggle, 'toggling live tool does not re-render timeline-host');
  assert(!liveSlots.trace.innerHTML.includes('live fail'), 'live failed tool collapsed in trace slot');

  // 8. WS reconnect active-turn hydration (first open does not refetch; reconnect open refetches bootstrap & session after_seq).
  const ws0 = wsInstances[0];
  const fetchesBeforeFirstOpen = calls.length;
  ws0.emit('open', {});
  await flush(6);
  assert.strictEqual(calls.length, fetchesBeforeFirstOpen, 'initial WS open does not redundantly refetch');

  reconnectSessionResp = {
    session: { ...sessionMain, attention_state: 'running' },
    events: [{ seq: 15, session_id: 's-1', turn_seq: 4, layer: 1, kind: 'user_message', summary_text: 'Missed during disconnect', created_at: 1100 }],
    active_turn: { v: 1, turn_seq: 4, update_seq: 20, phase: 'streaming', text: 'Hydrated live output' },
    checkpoints: [], prompt_queue: [], handoff_card: null
  };
  await AceLab.connectWS();
  const ws1 = wsInstances[wsInstances.length - 1];
  ws1.emit('open', {});
  await flush(12);
  assert(calls.some(c => c.method === 'GET' && c.url === '/api/v1/sessions/s-1?after_seq=11'), 'WS reconnect fetches session catch-up with after_seq=11');
  assert(getEl('timeline-host').innerHTML.includes('Missed during disconnect'), 'WS reconnect appends missed events');
  assert.strictEqual(AceLab.state.liveTurns['s-1'].text, 'Hydrated live output', 'WS reconnect hydrates active_turn');

  // 9. markdown.js link protection (* and ~ in URLs/paths) + balanced single-level parentheses in URLs.
  const mdStarURL = AceLab.renderMarkdown('[Star](https://example.com/a*b*c~d~e) and [Glob](internal/web/*_test.go) and [Wiki](https://en.wikipedia.org/wiki/Foo_(bar)) and bare https://en.wikipedia.org/wiki/Baz_(qux)*x*');
  assert(mdStarURL.includes('href="https://example.com/a*b*c~d~e"'), 'markdown protects * and ~ inside link href');
  assert(!mdStarURL.includes('href="https://example.com/a<em>'), 'emphasis must not corrupt href attribute');
  assert(mdStarURL.includes('data-file-path="internal/web/*_test.go"'), 'markdown protects * inside file path link');
  assert(mdStarURL.includes('href="https://en.wikipedia.org/wiki/Foo_(bar)"'), 'markdown link supports balanced single-level parentheses');
  assert(mdStarURL.includes('href="https://en.wikipedia.org/wiki/Baz_(qux)*x*"'), 'bare autolink supports balanced parentheses and protects *');

  // 10. Visual Evidence Lightbox filmstrip + ArrowLeft/ArrowRight keyboard navigation.
  clickAction({ action: 'open-lightbox' });
  await flush(8);
  assert.strictEqual(AceLab.state.modalKind, 'lightbox', 'lightbox modal opened');
  assert(getEl('modal-box').innerHTML.includes('class="lb-filmstrip"'), 'lightbox renders filmstrip when captures.length > 1');
  assert(getEl('modal-box').innerHTML.includes('Visual Evidence (desktop · 1/3)'), 'lightbox shows initial viewport and count');
  keydownHandlers.forEach(fn => fn({ key: 'ArrowRight', target: { id: 'modal-box' }, preventDefault() {} }));
  assert.strictEqual(AceLab.state.evViewportIdx, 1, 'ArrowRight advances capture index to 1');
  assert(getEl('modal-box').innerHTML.includes('Visual Evidence (tablet · 2/3)'), 'lightbox re-rendered for tablet capture');
  keydownHandlers.forEach(fn => fn({ key: 'ArrowLeft', target: { id: 'lb-range' }, preventDefault() {} }));
  assert.strictEqual(AceLab.state.evViewportIdx, 1, 'ArrowLeft on #lb-range does not hijack slider');
  keydownHandlers.forEach(fn => fn({ key: 'ArrowLeft', target: { id: 'modal-box' }, preventDefault() {} }));
  assert.strictEqual(AceLab.state.evViewportIdx, 0, 'ArrowLeft steps back to desktop capture');
  keydownHandlers.forEach(fn => fn({ key: 'ArrowLeft', target: { id: 'modal-box' }, preventDefault() {} }));
  assert.strictEqual(AceLab.state.evViewportIdx, 2, 'ArrowLeft wraps around to last capture (phone)');
  clickAction({ action: 'close-modal' });

  // 11. HandoffCard polish: #ho-free-in Enter + IME guard, handoffSubmitting in-flight disabled state,
  //     dispatched delivery='send' seeding state.liveTurns[sid], and delivery='queue' pushing into state.promptQueue.
  delete AceLab.state.liveTurns['s-1'];
  AceLab.state.handoffConsumedOverride = null;
  AceLab.state.handoffSubmitting = false;
  AceLab.state.handoffCard = {
    id: 'card-ux-1', session_id: 's-1', status: 'pending', created_at: 1200,
    card: {
      card_id: 'card-ux-1', title: 'Confirm rollout', reason: 'Apply host config',
      commands: [{ cmd: 'systemctl status demo', copyable: true, risk_badge: 'standard' }],
      quick_replies: [
        { id: 'done', label: 'Done', reply_text: 'Applied manually', intent: 'confirm', action_mode: 'send', run_verify_probe: false },
        { id: 'later', label: 'Later', reply_text: 'Deferred', intent: 'defer', action_mode: 'send', run_verify_probe: false }
      ]
    }
  };
  AceLab.renderHandoffCard();
  clickAction({ action: 'ho-open-free' });
  getEl('ho-free-in').value = 'Free text handoff reply';

  // IME Enter on #ho-free-in must NOT call preventDefault or trigger POST /handoff-reply.
  const hoPostsBefore = calls.filter(c => c.url && c.url.includes('/handoff-reply')).length;
  let hoPrevented = false;
  keydownHandlers.forEach(fn => fn({ target: { id: 'ho-free-in' }, key: 'Enter', isComposing: true, preventDefault() { hoPrevented = true; } }));
  keydownHandlers.forEach(fn => fn({ target: { id: 'ho-free-in' }, key: 'Enter', keyCode: 229, preventDefault() { hoPrevented = true; } }));
  await flush(4);
  assert.strictEqual(hoPrevented, false, 'IME Enter on #ho-free-in must not call preventDefault');
  assert.strictEqual(calls.filter(c => c.url && c.url.includes('/handoff-reply')).length, hoPostsBefore, 'IME Enter on #ho-free-in sends zero POSTs');

  // Intercept /handoff-reply with controllable deferred promise to verify in-flight handoffSubmitting UI & duplicate-submit guard.
  let resolveHandoffPost = null;
  let handoffPostCount = 0;
  let nextHandoffResp = { card_id: 'card-ux-1', status: 'answered', reply_text: 'Free text handoff reply', probe_ran: false, dispatched: true, delivery: 'send', turn_seq: 3 };
  const fetchBeforeHandoff = ctx.fetch;
  ctx.fetch = async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    if (url === '/api/v1/sessions/s-1/handoff-reply' && method === 'POST') {
      handoffPostCount++;
      calls.push({ kind: 'fetch', method, url, body: opts && opts.body });
      return new Promise((resolve) => {
        resolveHandoffPost = () => resolve({
          ok: true, status: 200,
          headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
          json: async () => nextHandoffResp,
          text: async () => JSON.stringify(nextHandoffResp)
        });
      });
    }
    if (url === '/api/v1/sessions/s-1?after_seq=0' && nextHandoffResp.delivery === 'send') {
      return {
        ok: true, status: 200,
        headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
        json: async () => ({
          session: { ...sessionMain, attention_state: 'running', turn_count: 3 },
          events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null, active_turn: null
        }),
        text: async () => '{}'
      };
    }
    return fetchBeforeHandoff(url, opts);
  };

  // Normal Enter on #ho-free-in triggers ho-send-free.
  keydownHandlers.forEach(fn => fn({ target: { id: 'ho-free-in' }, key: 'Enter', isComposing: false, keyCode: 13, preventDefault() { hoPrevented = true; } }));
  await flush(4);
  assert.strictEqual(hoPrevented, true, 'Enter on #ho-free-in calls preventDefault');
  assert.strictEqual(handoffPostCount, 1, 'Enter on #ho-free-in fires POST /handoff-reply');
  assert.strictEqual(AceLab.state.handoffSubmitting, true, 'handoffSubmitting is true while POST is in flight');
  const hoInFlightHTML = getEl('handoff-card').innerHTML;
  assert(hoInFlightHTML.includes('Submitting reply / running probe…'), 'in-flight HandoffCard shows submitting indicator');
  assert(hoInFlightHTML.includes('data-reply-id="done" disabled'), 'in-flight HandoffCard disables quick reply buttons');
  assert(hoInFlightHTML.includes('data-action="ho-send-free" disabled'), 'in-flight HandoffCard disables free-text send button');

  // Duplicate clicks while submitting must send zero extra POSTs.
  clickAction({ action: 'ho-reply', replyId: 'done' });
  clickAction({ action: 'ho-send-free' });
  assert.strictEqual(handoffPostCount, 1, 'duplicate HandoffCard clicks ignored while handoffSubmitting is true');

  // Resolve POST with dispatched=true, delivery='send', turn_seq=3 -> seeds state.liveTurns['s-1'] immediately.
  chatScroll.scrollTop = 0;
  chatScroll.scrollHeight = 999;
  resolveHandoffPost();
  await flush(12);
  assert.strictEqual(AceLab.state.handoffSubmitting, false, 'handoffSubmitting reset to false after POST resolves');
  assert(AceLab.state.liveTurns['s-1'], 'dispatched delivery=send seeds state.liveTurns[sid]');
  assert.strictEqual(AceLab.state.liveTurns['s-1'].phase, 'starting', 'seeded liveTurn phase is starting');
  assert.strictEqual(AceLab.state.liveTurns['s-1'].turnSeq, 3, 'seeded liveTurn turnSeq matches res.turn_seq');
  assert.strictEqual(chatScroll.scrollTop, 999, 'chat-scroll scrolled to bottom on dispatched handoff reply');

  // Verify dispatched delivery='queue' pushes immediately into state.promptQueue.
  AceLab.state.handoffConsumedOverride = null;
  AceLab.state.promptQueue = [];
  AceLab.state.handoffCard = {
    id: 'card-ux-2', session_id: 's-1', status: 'pending', created_at: 1205,
    card: {
      card_id: 'card-ux-2', title: 'Queued reply card', reason: 'Session busy',
      quick_replies: [
        { id: 'done', label: 'Done', reply_text: 'Queued handoff reply', intent: 'confirm', action_mode: 'send', run_verify_probe: false },
        { id: 'later', label: 'Later', reply_text: 'Deferred', intent: 'defer', action_mode: 'send', run_verify_probe: false }
      ]
    }
  };
  nextHandoffResp = { card_id: 'card-ux-2', status: 'answered', reply_text: 'Queued handoff reply', probe_ran: false, dispatched: true, delivery: 'queue', queue_id: 'q-ho-9' };
  ctx.fetch = async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    if (url === '/api/v1/sessions/s-1/handoff-reply' && method === 'POST') {
      return {
        ok: true, status: 200,
        headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
        json: async () => nextHandoffResp,
        text: async () => JSON.stringify(nextHandoffResp)
      };
    }
    if (url === '/api/v1/sessions/s-1?after_seq=0') {
      return {
        ok: true, status: 200,
        headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
        json: async () => ({
          session: { ...sessionMain, attention_state: 'running' },
          events: [], has_more: false, oldest_seq: 0, checkpoints: [],
          prompt_queue: [{ id: 'q-ho-9', content: 'Queued handoff reply' }],
          handoff_card: null, active_turn: null
        }),
        text: async () => '{}'
      };
    }
    return fetchBeforeHandoff(url, opts);
  };
  AceLab.renderHandoffCard();
  clickAction({ action: 'ho-reply', replyId: 'done' });
  await flush(12);
  assert.strictEqual(AceLab.state.promptQueue.length, 1, 'dispatched delivery=queue populates state.promptQueue');
  assert.strictEqual(AceLab.state.promptQueue[0].id, 'q-ho-9', 'queued handoff reply id captured');
  assert.strictEqual(AceLab.state.promptQueue[0].content, 'Queued handoff reply', 'queued handoff reply content captured');
  assert(getEl('queued-strip').innerHTML.includes('Queued handoff reply'), 'queued handoff reply rendered in #queued-strip');
  ctx.fetch = fetchBeforeHandoff;

  // 12. Wave 2b: Surrogate-pair-safe offset clamping & segmented live steer_inject (5-slot invariant + zero duplicate [Steer]).
  assert.strictEqual(AceLab.clampUTF16Offset('Hi 🚀 ok', 0, 4), 5, 'clampUTF16Offset never splits UTF-16 high surrogate');
  assert.strictEqual(AceLab.clampUTF16Offset('Hi 🚀 ok', 0, 3), 3, 'clampUTF16Offset preserves clean boundary before surrogate pair');
  assert.strictEqual(AceLab.clampUTF16Offset('Hi 🚀 ok', 5, 2), 5, 'clampUTF16Offset enforces monotonic lower bound');
  assert.strictEqual(AceLab.clampUTF16Offset('Hi 🚀 ok', 0, 999), 8, 'clampUTF16Offset clamps upper bound to string length');

  // Clear queue/optimistic before testing segmented steer live & completed turns.
  AceLab.state.promptQueue = [];
  AceLab.state.optimisticMessages = [];
  delete AceLab.state.liveTurns['s-1'];

  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 9, payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 9, payload: JSON.stringify({ delta_kind: 'thought_delta', update_seq: 2, step_id: 'th-1', text: 'Initial thought', step_thinking_ms: 300 }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 9, payload: JSON.stringify({ delta_kind: 'tool_upsert', update_seq: 3, tool: { id: 'lt-pre', kind: 'read', name: 'ace_read', locations: [{ path: 'pre.go', line: 1 }], status: 'completed', duration_ms: 50 } }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 9, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 4, text: 'Pre-steer prose.' }) });
  AceLab.patchLiveTurnNode();
  const traceWritesPreSteer = liveSlots.trace._htmlWrites;
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 9, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 5, text: ' More pre.' }) });
  AceLab.patchLiveTurnNode();
  assert.strictEqual(liveSlots.trace._htmlWrites, traceWritesPreSteer, 'non-steer 5-slot fast path keeps zero writes to trace slot on text_delta');

  // Persisted user_steer arrives alongside steer_inject at exact UTF-16 offset 26 ("Pre-steer prose. More pre.".length === 26).
  ws1.emit('message', { data: JSON.stringify({ type: 'event', seq: 30, session_id: 's-1', turn_seq: 9, layer: 1, kind: 'user_steer', summary: 'Redirect now', created_at: 1300 }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 9, payload: JSON.stringify({ delta_kind: 'steer_inject', update_seq: 6, step_id: 'st-1', text: 'Redirect now', text_offset: 26 }) });
  // Duplicate steer_inject with same step_id is deduplicated.
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 9, payload: JSON.stringify({ delta_kind: 'steer_inject', update_seq: 7, step_id: 'st-1', text: 'Redirect now', text_offset: 26 }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 9, payload: JSON.stringify({ delta_kind: 'tool_upsert', update_seq: 8, tool: { id: 'lt-post', kind: 'edit', name: 'ace_edit', diff_path: 'post.go', status: 'completed', duration_ms: 90 } }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 9, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 9, text: 'Post-steer output' }) });
  AceLab.patchLiveTurnNode();

  const liveTraceWithSteer = liveSlots.trace.innerHTML;
  const liveProseWithSteer = liveSlots.prose.innerHTML;
  const livePostWithSteer = liveSlots.post.innerHTML;
  assert.strictEqual((liveTraceWithSteer.match(/pre\.go/g) || []).length, 1, 'pre-steer tool rendered once without cross-segment duplication');
  assert.strictEqual((liveTraceWithSteer.match(/post\.go/g) || []).length, 1, 'post-steer tool rendered once in trailing segment trace');
  const ltPreProsePos = liveTraceWithSteer.indexOf('Pre-steer prose. More pre.');
  const ltSteerPos = liveTraceWithSteer.indexOf('[Steer] Redirect now');
  const ltPostToolPos = liveTraceWithSteer.indexOf('post.go');
  assert(ltPreProsePos >= 0 && ltSteerPos > ltPreProsePos && ltPostToolPos > ltSteerPos, 'live trace slot orders pre-steer prose -> [Steer] -> post-steer tool');
  assert(liveProseWithSteer.includes('Post-steer output') && !liveProseWithSteer.includes('Pre-steer prose.'), 'live prose slot streams ONLY trailing post-steer text');
  assert(!livePostWithSteer.includes('[Steer] Redirect now'), 'embedded steer suppressed from .live-post-slot (zero duplicates)');

  // Subsequent post-steer text_delta STILL performs zero writes to trace slot!
  const traceWritesPostSteer = liveSlots.trace._htmlWrites;
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 9, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 10, text: ' continued' }) });
  AceLab.patchLiveTurnNode();
  assert.strictEqual(liveSlots.trace._htmlWrites, traceWritesPostSteer, 'post-steer text_delta keeps zero writes to trace slot');
  assert(liveSlots.prose.innerHTML.includes('Post-steer output continued'), 'post-steer text_delta updates prose slot');

  // Regression (P1.2): steer_inject with text_offset beyond current live.text invalidates canReuseTrace
  // when subsequent text_delta crosses steer.text_offset, then keeps canReuseTrace === true post-steer.
  delete AceLab.state.liveTurns['s-1'];
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 }) });
  AceLab.patchLiveTurnNode();
  liveSlots.trace.innerHTML = '';
  liveSlots.prose.innerHTML = '';
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 2, text: 'Hello' }) });
  AceLab.patchLiveTurnNode();
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'steer_inject', update_seq: 3, step_id: 'st-ahead', text: 'Ahead steer', text_offset: 10 }) });
  AceLab.patchLiveTurnNode();
  assert(liveSlots.trace.innerHTML.includes('Hello') && liveSlots.trace.innerHTML.includes('[Steer] Ahead steer'), 'initial trace shows clamped Hello + [Steer]');
  assert(!liveSlots.prose.innerHTML.includes('Hello'), 'initial prose does not duplicate clamped Hello');

  const traceWritesBeforeCross = liveSlots.trace._htmlWrites;
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 4, text: 'WorldAfter' }) });
  AceLab.patchLiveTurnNode();
  assert.strictEqual(liveSlots.trace._htmlWrites, traceWritesBeforeCross + 1, 'crossing steer.text_offset (preSteerTextLen 5 -> 10) invalidates trace cache once');
  assert(liveSlots.trace.innerHTML.includes('HelloWorld') && liveSlots.trace.innerHTML.includes('[Steer] Ahead steer'), 'trace slot renders full pre-steer HelloWorld + [Steer] with zero swallowed chars');
  assert(liveSlots.prose.innerHTML.includes('After') && !liveSlots.prose.innerHTML.includes('HelloWorld'), 'prose slot renders only post-steer After');

  const traceWritesAfterCross = liveSlots.trace._htmlWrites;
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 5, text: 'More' }) });
  AceLab.patchLiveTurnNode();
  assert.strictEqual(liveSlots.trace._htmlWrites, traceWritesAfterCross, 'post-steer text_delta More leaves trace slot untouched (canReuseTrace === true)');
  assert(liveSlots.prose.innerHTML.includes('AfterMore'), 'post-steer text_delta More updates prose slot');

  // Restore turn 9 live state for subsequent optimistic steer / completed turn assertions.
  delete AceLab.state.liveTurns['s-1'];
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 9, payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 }) });
  AceLab.patchLiveTurnNode();
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 9, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 2, text: 'Pre-steer prose. More pre.' }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 9, payload: JSON.stringify({ delta_kind: 'steer_inject', update_seq: 3, step_id: 'st-1', text: 'Redirect now', text_offset: 26 }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 9, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 4, text: 'Post-steer output continued' }) });
  AceLab.patchLiveTurnNode();

  // Un-drained optimistic steer STILL renders in .live-post-slot while first steer is embedded.
  AceLab.state.optimisticMessages.push({
    clientId: 'opt-steer-undrained', sessionId: 's-1', text: 'Second un-drained steer', delivery: 'steer', attachments: [], status: 'sending', error: '', createdAtMs: 1305
  });
  AceLab.patchLiveTurnNode();
  assert(liveSlots.post.innerHTML.includes('[Steer] Second un-drained steer') && !liveSlots.post.innerHTML.includes('[Steer] Redirect now'), 'un-drained second steer renders in .live-post-slot while embedded first steer stays suppressed');
  AceLab.state.optimisticMessages = [];

  // hydrateActiveTurn preserves steer steps across mid-turn reload.
  AceLab.hydrateActiveTurn('s-1', {
    v: 1, turn_seq: 9, update_seq: 15, phase: 'streaming',
    text: 'Pre-steer prose. More pre.Post-steer output continued',
    steps: [
      { kind: 'thinking', id: 'th-1', text: 'Initial thought', thinking_ms: 300 },
      { kind: 'steer', id: 'st-1', text: 'Redirect now', text_offset: 26 }
    ]
  });
  assert(AceLab.state.liveTurns['s-1'].steps.some(s => s.kind === 'steer' && s.id === 'st-1' && s.text_offset === 26), 'hydrateActiveTurn preserves steer step');

  // 13. Wave 2b: Completed assistant_message with embedded steer renders exact chronological order and suppresses standalone user_steer 1-for-1.
  ws1.emit('message', { data: JSON.stringify({
    type: 'event', seq: 31, session_id: 's-1', turn_seq: 9, layer: 1, kind: 'assistant_message',
    summary: 'Pre-steer prose. More pre.Post-steer output continued',
    payload: JSON.stringify({
      v: 1, turn_seq: 9, update_seq: 15, phase: 'done', duration_ms: 1900,
      tool_calls: [
        { id: 'lt-pre', kind: 'read', name: 'ace_read', locations: [{ path: 'pre.go', line: 1 }], status: 'completed', duration_ms: 50 },
        { id: 'lt-post', kind: 'edit', name: 'ace_edit', diff_path: 'post.go', status: 'completed', duration_ms: 90 }
      ],
      steps: [
        { kind: 'thinking', id: 'th-1', text: 'Initial thought', thinking_ms: 300 },
        { kind: 'tool', id: 'lt-pre' },
        { kind: 'steer', id: 'st-1', text: 'Redirect now', text_offset: 26 },
        { kind: 'tool', id: 'lt-post' }
      ]
    }),
    created_at: 1310
  }) });
  await flush(8);
  const tlCompletedSteer = getEl('timeline-host').innerHTML;
  assert.strictEqual((tlCompletedSteer.match(/\[Steer\] Redirect now/g) || []).length, 1, 'completed turn suppresses duplicate standalone user_steer 1-for-1');
  const cPrePos = tlCompletedSteer.indexOf('Pre-steer prose. More pre.');
  const cSteerPos = tlCompletedSteer.indexOf('[Steer] Redirect now');
  const cPostPos = tlCompletedSteer.indexOf('Post-steer output continued');
  assert(cPrePos >= 0 && cSteerPos > cPrePos && cPostPos > cSteerPos, 'completed turn renders pre-steer -> [Steer] -> post-steer in exact DOM order');
  assert(tlCompletedSteer.includes('data-action="copy-turn-md" data-ev-seq="31"') && tlCompletedSteer.includes('data-action="open-turn-menu" data-ev-seq="31"'), 'completed segmented turn preserves hover copy/menu actions');

  // Legacy/unmatched user_steer (e.g., 2nd user_steer on same turn without matching embedded steer) NEVER vanishes!
  ws1.emit('message', { data: JSON.stringify({ type: 'event', seq: 32, session_id: 's-1', turn_seq: 9, layer: 1, kind: 'user_steer', summary: 'Extra unembedded steer', created_at: 1311 }) });
  await flush(8);
  assert(getEl('timeline-host').innerHTML.includes('[Steer] Extra unembedded steer'), '1-for-1 budget preserves extra unmatched user_steer');

  // 14. Wave 2b: #inline-flow-card auto-hides on completed/cancelled (even with earlier failed node) and shows on running/queued/unresolved-failed.
  AceLab.state.currentSession.active_flow_run_id = 'f-card';
  const cardEl = getEl('inline-flow-card');
  const failedUnresolvedNode = { id: 'fn1', title: 'StepFail', status: 'failed', resolution_state: 'unresolved' };
  const doneNode = { id: 'fn2', title: 'StepDone', status: 'done', resolution_state: 'unresolved' };

  AceLab.state.flowsByID['f-card'] = { id: 'f-card', status: 'running', current_wave: 1, total_waves: 2, nodes: [doneNode] };
  AceLab.renderInlineFlowCard();
  assert.strictEqual(cardEl.hidden, false, '#inline-flow-card visible when run.status=running');

  AceLab.state.flowsByID['f-card'] = { id: 'f-card', status: 'queued', current_wave: 1, total_waves: 2, nodes: [doneNode] };
  AceLab.renderInlineFlowCard();
  assert.strictEqual(cardEl.hidden, false, '#inline-flow-card visible when run.status=queued');

  AceLab.state.flowsByID['f-card'] = { id: 'f-card', status: 'failed', current_wave: 1, total_waves: 2, nodes: [failedUnresolvedNode] };
  AceLab.renderInlineFlowCard();
  assert.strictEqual(cardEl.hidden, false, '#inline-flow-card visible when run has unresolved failed node');
  assert(cardEl.classList.contains('has-fail'), '#inline-flow-card marks has-fail on unresolved failed node');

  AceLab.state.flowsByID['f-card'] = { id: 'f-card', status: 'completed', current_wave: 2, total_waves: 2, nodes: [failedUnresolvedNode, doneNode] };
  AceLab.renderInlineFlowCard();
  assert.strictEqual(cardEl.hidden, true, '#inline-flow-card auto-hides when run.status=completed even with earlier failed node');
  assert.strictEqual(cardEl.innerHTML, '', '#inline-flow-card clears innerHTML on completed');

  AceLab.state.flowsByID['f-card'] = { id: 'f-card', status: 'cancelled', current_wave: 1, total_waves: 2, nodes: [failedUnresolvedNode] };
  AceLab.renderInlineFlowCard();
  assert.strictEqual(cardEl.hidden, true, '#inline-flow-card auto-hides when run.status=cancelled even with earlier failed node');
  assert.strictEqual(cardEl.innerHTML, '', '#inline-flow-card clears innerHTML on cancelled');

  AceLab.state.flowsByID['f-card'] = { id: 'f-card', status: 'canceled', current_wave: 1, total_waves: 2, nodes: [failedUnresolvedNode] };
  AceLab.renderInlineFlowCard();
  assert.strictEqual(cardEl.hidden, true, '#inline-flow-card auto-hides when run.status=canceled');
  assert.strictEqual(cardEl._renderedHTML, '', '#inline-flow-card updates _renderedHTML via setHTMLIfChanged on hide');

  // Re-rendering the exact same failed flow card after hide must restore innerHTML (no stale _renderedHTML skip).
  AceLab.state.flowsByID['f-card'] = { id: 'f-card', status: 'failed', current_wave: 1, total_waves: 2, nodes: [failedUnresolvedNode] };
  AceLab.renderInlineFlowCard();
  assert.strictEqual(cardEl.hidden, false, '#inline-flow-card re-shows after hide');
  assert(cardEl.innerHTML.includes('StepFail'), '#inline-flow-card restores HTML when re-shown after hide');

  // 15. Wave 2b: Ephemeral seq=0 flow_progress WS frame triggers live refresh without mutating seq state; persisted flow_progress renders .event-flow-chip.
  const flowsFetchBefore = calls.filter(c => c.url === '/api/v1/flows?include_graph=true').length;
  const flowDetailBefore = calls.filter(c => c.url === '/api/v1/flows/f-1').length;
  const sessFetchBefore = calls.filter(c => c.url.startsWith('/api/v1/sessions/s-1?after_seq=')).length;
  const lastSeqBefore = AceLab.state.lastSeq;
  const eventsLenBefore = AceLab.state.events.length;
  assert(AceLab.state.wsSnapshotFloorSeq > 0, 'wsSnapshotFloorSeq > 0 before ephemeral seq=0 check');
  ws1.emit('message', { data: JSON.stringify({ type: 'event', seq: 0, session_id: 's-1', kind: 'flow_progress', summary: 'Wave 2 running', payload: 'f-1' }) });
  assert.strictEqual(AceLab.state.events.length, eventsLenBefore, 'ephemeral seq=0 flow_progress does NOT synchronously append to state.events');
  assert.strictEqual(AceLab.state.lastSeq, lastSeqBefore, 'ephemeral seq=0 flow_progress does NOT mutate state.lastSeq');
  assert.strictEqual(AceLab.state.seenSeqs.has(0), false, 'ephemeral seq=0 flow_progress does NOT add 0 to state.seenSeqs');
  await flush(10);
  assert(calls.filter(c => c.url === '/api/v1/flows?include_graph=true').length > flowsFetchBefore, 'ephemeral seq=0 flow_progress triggers refreshFlowList despite wsSnapshotFloorSeq');
  assert(calls.filter(c => c.url === '/api/v1/flows/f-1').length > flowDetailBefore, 'ephemeral seq=0 flow_progress triggers loadFlow(f-1)');
  assert(calls.filter(c => c.url.startsWith('/api/v1/sessions/s-1?after_seq=')).length > sessFetchBefore, 'ephemeral seq=0 flow_progress triggers session sync for matching currentSessionId');
  assert.strictEqual(AceLab.state.lastSeq, lastSeqBefore, 'ephemeral seq=0 flow_progress keeps state.lastSeq unchanged after async refresh');
  assert.strictEqual(AceLab.state.seenSeqs.has(0), false, 'ephemeral seq=0 flow_progress never adds 0 to state.seenSeqs');
  assert(!AceLab.state.events.some(e => e.seq === 0), 'ephemeral seq=0 flow_progress never persists seq=0 in state.events');

  // Persisted flow_progress renders inline borderless .event-flow-chip with Canvas button (both plain runID and JSON payload).
  ws1.emit('message', { data: JSON.stringify({ type: 'event', seq: 40, session_id: 's-1', turn_seq: 9, layer: 1, kind: 'flow_progress', summary: 'Flow Wave 2 completed', payload: 'f-1', created_at: 1400 }) });
  ws1.emit('message', { data: JSON.stringify({ type: 'event', seq: 41, session_id: 's-1', turn_seq: 9, layer: 1, kind: 'flow_progress', summary: 'Flow Wave 3 failed', payload: JSON.stringify({ run_id: 'f-json-3' }), created_at: 1401 }) });
  const tlWithFlowChips = getEl('timeline-host').innerHTML;
  assert(tlWithFlowChips.includes('class="event-flow-chip is-done"') && tlWithFlowChips.includes('Flow Wave 2 completed') && tlWithFlowChips.includes('data-action="open-flow" data-run-id="f-1"') && tlWithFlowChips.includes('<span>Canvas</span>'), 'persisted flow_progress renders .event-flow-chip with Canvas button');
  assert(tlWithFlowChips.includes('class="event-flow-chip is-fail"') && tlWithFlowChips.includes('data-action="open-flow" data-run-id="f-json-3"'), 'JSON flow_progress payload extracts run_id for Canvas button');
  await flush(8);

  // 16. Wave 2b / 3c: Knowledge facts sub-tab renders global:01MAS... cleanly with Global badge (never global:0) & 7-day undo window copy.
  AceLab.state.view = 'knowledge';
  AceLab.state.knowledgeSubtab = 'facts';
  AceLab.state.knowledgeData = null;
  AceLab.state.opsData = {
    incidents: [],
    reversible_facts: [],
    knowledge_flags: { stale_terms: [], grandfathered_skills: [] },
    engine_inspector: { engines: {}, profiles: {}, audits: {}, routing: { roles: {} } }
  };
  AceLab.renderKnowledgeView();
  const knowledgeEmptyHTML = getEl('knowledge-host').innerHTML;
  assert(knowledgeEmptyHTML.includes('7-day undo window') && !knowledgeEmptyHTML.includes('7-day git revert window'), 'Knowledge empty facts state uses 7-day undo window copy');

  AceLab.state.opsData.reversible_facts = [
    { project_id: 'global', sha: 'global:01MAS8QGX7DF1F5J9Z8J5E9M12', subject: 'Shared workspace rule', timestamp: 1700000000 },
    { project_id: '', sha: 'global:01MBS8QGX7DF1F5J9Z8J5E9M99', subject: 'Empty project global rule', timestamp: 1700000001 },
    { project_id: 'proj-a', sha: 'abcdef1234567890', subject: 'Project fact commit', timestamp: 1700000002 }
  ];
  AceLab.renderKnowledgeView();
  const knowledgeFactsHTML = getEl('knowledge-host').innerHTML;
  assert(knowledgeFactsHTML.includes('global:01MAS8QG'), 'global fact displays global: + first 8 chars of ULID');
  assert(knowledgeFactsHTML.includes('global:01MBS8QG'), 'empty project_id global fact displays global: + first 8 chars of ULID');
  assert(!knowledgeFactsHTML.includes('global:0 '), 'global fact NEVER truncates to global:0');
  assert(!knowledgeFactsHTML.includes('global:0·'), 'global fact NEVER truncates to global:0·');
  assert(!knowledgeFactsHTML.includes('global:0<'), 'global fact NEVER truncates to global:0<');
  assert.strictEqual((knowledgeFactsHTML.match(/class="status-pill aqua">Global<\/span>/g) || []).length, 2, 'Global badge rendered for both project_id=global and empty project_id');
  assert(knowledgeFactsHTML.includes('proj-a') && knowledgeFactsHTML.includes('abcdef12'), 'project fact displays project_id and 8-char SHA');

  clickAction({ action: 'undo-fact', sha: 'global:01MAS8QGX7DF1F5J9Z8J5E9M12', projectId: 'global' });
  await flush(8);
  assert(calls.some(c => c.method === 'POST' && c.url === '/api/v1/facts/global%3A01MAS8QGX7DF1F5J9Z8J5E9M12/undo'), 'undo-fact posts to encoded global fact ref');
  assert(getEl('toast').innerHTML.includes('Fact reverted'), 'undo-fact shows fact reverted toast');

  process.exit(0);
})().catch(err => { console.error(err); process.exit(1); });
`
	harnessPath := filepath.Join(tmpDir, "ux_fixes_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write ux_fixes_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA UX fixes test failed: %v\n%s", cerr, string(out))
	}
}

func TestEmbeddedSPAPerformanceAndReDoSRegressions(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()
	tmpDir := t.TempDir()
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, rerr := fs.ReadFile(staticFS, scriptRel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, rerr)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if merr := os.MkdirAll(filepath.Dir(dst), 0o700); merr != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, merr)
		}
		if werr := os.WriteFile(dst, jsBytes, 0o600); werr != nil {
			t.Fatalf("write %s: %v", scriptRel, werr)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');

const scriptFiles = process.argv.slice(2);

function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}

function makeEl(id, tag = 'div') {
  const attrs = new Map();
  const elListeners = {};
  let htmlVal = '';
  let htmlWrites = 0;
  return {
    id, tagName: tag.toUpperCase(), value: '', textContent: '', hidden: false,
    disabled: false, style: { height: '', setProperty() {} }, dataset: {}, scrollTop: 0, scrollHeight: 400, clientHeight: 400,
    classList: makeClassList(), className: '',
    get innerHTML() { return htmlVal; },
    set innerHTML(v) { htmlVal = String(v); htmlWrites++; },
    get _htmlWrites() { return htmlWrites; },
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    hasAttribute(k) { return attrs.has(k); },
    addEventListener(ev, fn) { elListeners[ev] = elListeners[ev] || []; elListeners[ev].push(fn); },
    removeEventListener() {},
    dispatch(ev, payload) { (elListeners[ev] || []).forEach(fn => fn(payload || {})); },
    focus() {}, select() {}, click() { (elListeners.click || []).forEach(fn => fn({ currentTarget: this, target: this })); },
    contains(other) { return other === this; },
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 0, right: 276, top: 0, bottom: 100, width: 276, height: 100 }; },
    scrollIntoView() {}
  };
}

const elements = new Map();
const getEl = (id) => {
  if (!elements.has(id)) elements.set(id, makeEl(id));
  return elements.get(id);
};

const liveSlots = {
  meta: makeEl('slot-meta'),
  starting: makeEl('slot-starting'),
  trace: makeEl('slot-trace'),
  prose: makeEl('slot-prose'),
  post: makeEl('slot-post')
};
const liveNode = getEl('live-turn-node');
let liveSlotsMounted = false;
const origLiveDesc = Object.getOwnPropertyDescriptor(liveNode, 'innerHTML');
Object.defineProperty(liveNode, 'innerHTML', {
  get() { return origLiveDesc.get.call(liveNode); },
  set(v) {
    origLiveDesc.set.call(liveNode, v);
    liveSlotsMounted = String(v).includes('data-live-slot="trace"');
  }
});
liveNode.querySelector = (sel) => {
  if (!liveSlotsMounted) return null;
  const m = sel.match(/\[data-live-slot="([^"]+)"\]/);
  return m ? (liveSlots[m[1]] || null) : null;
};

const listeners = {};
const calls = [];
const wsInstances = [];
let simNowMs = 5000000;

class FakeDate extends Date {
  constructor(...args) {
    if (args.length === 0) super(simNowMs);
    else super(...args);
  }
  static now() { return simNowMs; }
}

const sessionMain = {
  id: 's-1', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
  accent_token: 'aqua', title: 'Main Session', mode: 'act', unattended_mode: false,
  role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', attention_state: 'idle', turn_count: 2, updated_at: 1000
};

let bootstrapGateQueue = null;
let activeFlowsResp = [{ id: 'f-1', title: 'Failed Flow', current_wave: 1, total_waves: 2, status: 'failed', finished_at: 1500 }];

const makeResp = (status, obj) => ({
  ok: status >= 200 && status < 300,
  status,
  headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
  json: async () => obj,
  text: async () => JSON.stringify(obj)
});

const ctx = {
  console, URLSearchParams, Map, Set, Date: FakeDate, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
  localStorage: { getItem: () => null, setItem: () => {} },
  navigator: { clipboard: { writeText: async () => {} } },
  WebSocket: class FakeWS {
    constructor(url) {
      calls.push({ kind: 'ws', url });
      this.url = url;
      this.readyState = 1;
      this.handlers = {};
      wsInstances.push(this);
    }
    addEventListener(ev, fn) { this.handlers[ev] = this.handlers[ev] || []; this.handlers[ev].push(fn); }
    emit(ev, payload) { (this.handlers[ev] || []).forEach(fn => fn(payload)); }
    close() { this.readyState = 3; this.emit('close', {}); }
  },
  IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
  setTimeout: () => 1,
  clearTimeout: () => {},
  setInterval: () => 1,
  clearInterval: () => {},
  fetch: async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    calls.push({ kind: 'fetch', method, url });
    if (url.startsWith('/api/v1/bootstrap')) {
      const payload = {
        projects: [{ id: 'proj-a', monogram: 'ALP', display_name: 'alpha', accent_token: 'aqua', pinned_rank: 1, session_count: 1, needs_attention_count: 0 }],
        general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
        workers_summary: { warm: 1, max_warm: 2, running: 0 },
        quota: [{ allowed: true, bucket: 'default', remaining_ratio: 0.9, quota_warning: false }],
        offload_leases: [],
        sessions: { needs_attention: [], active_now: [], recent: [sessionMain] },
        active_flows: activeFlowsResp,
        events_delta: [],
        latest_seq: 20
      };
      if (Array.isArray(bootstrapGateQueue)) {
        return new Promise((resolve) => {
          bootstrapGateQueue.push(() => resolve(makeResp(200, payload)));
        });
      }
      return makeResp(200, payload);
    }
    if (url === '/api/v1/ops') {
      return makeResp(200, {
        incidents: [], reversible_facts: [], knowledge_flags: {},
        engine_inspector: {
          engines: { 'eng-1': { Command: 'fake-1', SupportsMidTurnSteer: true } },
          routing: { Roles: { implementer: { Engine: 'eng-1', Model: 'model-a', BehaviorProfile: 'prof-a' } } },
          profiles: { 'prof-a': {} },
          audits: {}
        }
      });
    }
    if (url === '/api/v1/sessions/s-1?after_seq=0') {
      return makeResp(200, {
        session: sessionMain,
        events: [
          {
            seq: 11, session_id: 's-1', turn_seq: 2, layer: 1, kind: 'assistant_message',
            summary_text: 'Persisted markdown answer with [spec](docs/spec.md)',
            payload_json: JSON.stringify({
              v: 1, turn_seq: 2, duration_ms: 900,
              tool_calls: [{ id: 't1', kind: 'read', name: 'ace_read', title: 'docs/spec.md', status: 'completed' }]
            }),
            created_at: 1010
          }
        ],
        has_more: true,
        oldest_seq: 11,
        checkpoints: [],
        prompt_queue: [],
        handoff_card: null
      });
    }
    if (url.startsWith('/api/v1/sessions/s-1?after_seq=')) {
      return makeResp(200, {
        session: sessionMain,
        events: [],
        has_more: false,
        oldest_seq: 0,
        checkpoints: [],
        prompt_queue: [],
        handoff_card: null,
        active_turn: null
      });
    }
    if (url === '/api/v1/sessions/s-1/evidence') {
      return makeResp(404, { error: { code: 'not_found', message: 'none' } });
    }
    if (url === '/api/v1/flows?include_graph=true') {
      return makeResp(200, {
        flows: [{
          id: 'f-1', title: 'Failed Flow', current_wave: 1, total_waves: 2, status: 'failed', finished_at: 1500,
          nodes: [{ id: 'n1', wave: 1, kind: 'agent', title: 'Step 1', status: 'failed', resolution_state: 'unresolved' }],
          edges: []
        }]
      });
    }
    return makeResp(200, {});
  },
  document: {
    readyState: 'complete',
    body: { classList: makeClassList() },
    getElementById: getEl,
    querySelectorAll: () => [],
    addEventListener: (ev, fn) => { listeners[ev] = listeners[ev] || []; listeners[ev].push(fn); }
  },
  window: {
    innerWidth: 1280, innerHeight: 800,
    location: { protocol: 'http:', host: '127.0.0.1:8790' },
    visualViewport: { height: 800, addEventListener() {} },
    addEventListener() {}
  }
};

vm.createContext(ctx);
for (const scriptPath of scriptFiles) {
  vm.runInContext(fs.readFileSync(scriptPath, 'utf8'), ctx, { filename: scriptPath });
}

async function flush(ticks = 14) {
  for (let i = 0; i < ticks; i++) {
    await new Promise(r => setImmediate(r));
  }
}

(async () => {
  await flush(16);
  const AceLab = ctx.window.AceLab;
  const bt = String.fromCharCode(96);
  const fence = bt + bt + bt;

  // 1. ReDoS linear-time budget (< 100ms across 50KB torture inputs) + titled & nested-bracket functional checks.
  const tortureInputs = [
    '[stream_sync.js](file:///var/lib/ace-lab/workspace/' + 'a/b_c-d.js'.repeat(5000),
    '[Docs](https://example.com/' + 'segment/'.repeat(6250) + ' "Long Docs Title")',
    '[Ref](https://en.wikipedia.org/wiki/' + 'Foo_(bar)_'.repeat(5000),
    '[a '.repeat(15000) + '[tail](docs/spec.md)'
  ];
  const t0 = process.hrtime.bigint();
  const tortureOutputs = tortureInputs.map((inp) => AceLab.renderMarkdown(inp, { isStreaming: true, streamKey: 'redos-bench' }));
  const elapsedMs = Number(process.hrtime.bigint() - t0) / 1e6;
  assert(elapsedMs < 100, 'ReDoS torture suite must finish in < 100ms, took ' + elapsedMs.toFixed(2) + 'ms');
  assert(tortureOutputs[1].includes('href="https://example.com/'), '50KB GFM titled link parsed cleanly');
  assert(tortureOutputs[3].includes('data-file-path="docs/spec.md"'), '15,000 unclosed brackets followed by valid file link parsed cleanly');

  const titledHTML = AceLab.renderMarkdown('[Docs](https://example.com/path?a=1&b=2 "Docs Title") and [Single](https://example.com/two \'Single Title\')');
  assert(titledHTML.includes('<a href="https://example.com/path?a=1&amp;b=2" target="_blank" rel="noopener noreferrer">Docs</a>'), 'double-quoted GFM link title supported');
  assert(titledHTML.includes('<a href="https://example.com/two" target="_blank" rel="noopener noreferrer">Single</a>'), 'single-quoted GFM link title supported');

  const nestedBracketHTML = AceLab.renderMarkdown('Inspect [[GN] General](docs/spec.md#L10-L20) and [**Bold** [Tag]](file:///workspace/README.md)');
  assert(nestedBracketHTML.includes('data-action="open-file" data-file-path="docs/spec.md" data-line-start="10" data-line-end="20"'), 'nested-bracket relative file link parsed with line range');
  assert(nestedBracketHTML.includes('>[GN] General</button>'), 'nested-bracket label preserved intact');
  assert(nestedBracketHTML.includes('data-file-path="/workspace/README.md"') && nestedBracketHTML.includes('><strong>Bold</strong> [Tag]</button>'), 'inline emphasis inside nested-bracket link label rendered');

  // 2. 120-chunk deterministic streaming Markdown equivalence fuzz oracle (F_stream_md).
  const fullStreamDoc = [
    '# Streaming Architecture Report\r\n',
    '\r\n',
    'Inspect [design.md](file:///workspace/docs/design.md#L12-L34) and [[GN] Spec](docs/spec.md) plus [RFC](https://example.com/rfc_(v2) "RFC Title").\n',
    '\n',
    fence + 'go\n',
    'package main\n',
    '\n',
    'func main() {\n',
    '    // Internal blank line inside fenced block must never corrupt prefix cache\n',
    '\n',
    '    println("ok")\n',
    '}\n',
    fence + '\n',
    '\n',
    '| Layer | Status | Notes |\n',
    '| :--- | :---: | ---: |\n',
    '| L0 | **PASS** | ' + bt + 'inline|pipe' + bt + ' |\n',
    '| L7 | *READY* | https://en.wikipedia.org/wiki/DAG_(graph) |\n',
    '\n',
    '- [x] Completed linear scanner\n',
    '  - [ ] Nested task check\n',
    '- [ ] Verify 120-chunk fuzz oracle\n',
    '\n',
    '1. First ordered item\n',
    '   - Nested bullet A\n',
    '   - Nested bullet B\n',
    '\n',
    '2. Second ordered item with ~~old~~ new text\n',
    '   - Nested bullet C\n',
    '3. Third ordered item\n',
    '\n',
    '> Blockquote line one\r\n',
    '> Blockquote line two\r\n',
    '\r\n',
    '---\n',
    '\n',
    fence + 'diff\n',
    '--- a/app.js\n',
    '+++ b/app.js\n',
    '@@ -1,2 +1,2 @@\n',
    '-old\n',
    '+new\n',
    fence + '\n',
    '\n',
    'Final paragraph trailing token.'
  ].join('');

  // Split fullStreamDoc into exactly 120 deterministic PRNG chunks.
  let seed = 0xACE1AB01 >>> 0;
  const nextRand = () => {
    seed ^= (seed << 13) >>> 0;
    seed ^= (seed >>> 17) >>> 0;
    seed ^= (seed << 5) >>> 0;
    return (seed >>> 0) / 0x100000000;
  };
  const weights = [];
  let weightSum = 0;
  for (let i = 0; i < 120; i++) {
    const w = 0.2 + nextRand();
    weights.push(w);
    weightSum += w;
  }
  const chunks = [];
  let cursor = 0;
  for (let i = 0; i < 120; i++) {
    if (i === 119) {
      chunks.push(fullStreamDoc.slice(cursor));
      break;
    }
    const remainingChars = fullStreamDoc.length - cursor;
    const remainingChunks = 120 - i;
    const maxTake = Math.max(1, remainingChars - (remainingChunks - 1));
    const target = Math.max(1, Math.min(maxTake, Math.round((weights[i] / weightSum) * fullStreamDoc.length)));
    chunks.push(fullStreamDoc.slice(cursor, cursor + target));
    cursor += target;
  }
  assert.strictEqual(chunks.length, 120, 'split into exact 120 chunks');
  assert.strictEqual(chunks.join(''), fullStreamDoc, 'chunks reconstruct exact source');

  let acc = '';
  for (let step = 0; step < chunks.length; step++) {
    acc += chunks[step];
    const cachedHTML = AceLab.renderMarkdown(acc, {
      isStreaming: true,
      streamKey: 'fuzz:live-stream',
      baseDir: '/workspace'
    });
    const uncachedOracleHTML = AceLab.renderMarkdown(acc, {
      isStreaming: true,
      streamKey: 'oracle:cold-' + step,
      baseDir: '/workspace'
    });
    assert.strictEqual(cachedHTML, uncachedOracleHTML, 'F_stream_md mismatch at chunk ' + step);
  }

  // 3. Background stream_delta zero-allocation / zero-liveTurns leak + 60fps slot isolation + seenSeqs cap.
  const ws0 = wsInstances[0];
  assert.strictEqual(AceLab.state.currentSessionId, 's-1', 's-1 is active session');
  const liveNodeWritesBeforeBg = liveNode._htmlWrites;
  for (let i = 1; i <= 200; i++) {
    ws0.emit('message', {
      data: JSON.stringify({
        type: 'stream_delta',
        seq: 0,
        session_id: 's-flow-worker',
        turn_seq: 1,
        payload: JSON.stringify({
          delta_kind: i === 1 ? 'turn_start' : (i % 3 === 0 ? 'thought_delta' : 'text_delta'),
          update_seq: i,
          text: 'background worker chunk ' + i
        })
      })
    });
  }
  assert.strictEqual(AceLab.state.liveTurns['s-flow-worker'], undefined, 'background stream_delta must allocate 0 liveTurns entries');
  assert.strictEqual(liveNode._htmlWrites, liveNodeWritesBeforeBg, 'background stream_delta must trigger 0 liveNode writes');

  // 60fps active turn slot isolation: 50 text_delta frames -> 0 trace slot writes & quantized meta slot writes.
  simNowMs = 5000000;
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1, started_at_ms: simNowMs }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'thought_delta', update_seq: 2, step_id: 'th-1', text: 'Planning fix', thinking_ms: 200 }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'tool_upsert', update_seq: 3, tool: { id: 'tool-a', kind: 'read', name: 'ace_read', title: 'core.js', status: 'completed' } }) });
  AceLab.patchLiveTurnNode();

  // First text_delta transitions phase thinking -> streaming once; subsequent 50 text_deltas must touch ONLY prose slot.
  simNowMs = 5000050;
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 4, text: 'Start: ' }) });
  AceLab.patchLiveTurnNode();
  const traceWritesAtStreamStart = liveSlots.trace._htmlWrites;
  const metaWritesAtStreamStart = liveSlots.meta._htmlWrites;
  const proseWritesAtStreamStart = liveSlots.prose._htmlWrites;

  for (let f = 0; f < 50; f++) {
    simNowMs = 5000100 + f * 15; // 5000100..5000835 (< 1.0s elapsed)
    AceLab.ingestStreamDelta({
      type: 'stream_delta',
      session_id: 's-1',
      turn_seq: 10,
      payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 5 + f, text: 'token-' + f + ' ' })
    });
    AceLab.patchLiveTurnNode();
  }
  assert.strictEqual(liveSlots.trace._htmlWrites, traceWritesAtStreamStart, '50 text_delta frames must cause 0 trace slot DOM writes');
  assert.strictEqual(liveSlots.meta._htmlWrites, metaWritesAtStreamStart, '50 sub-second frames must cause 0 quantized meta slot DOM writes');
  assert.strictEqual(liveSlots.prose._htmlWrites, proseWritesAtStreamStart + 50, 'prose slot updated once per frame');

  // Crossing 1.0s updates meta slot once (at 1.2s) and does NOT rewrite at 1.9s, nor yank scroll when content is unchanged.
  const chatScroll = getEl('chat-scroll');
  AceLab.state.pinnedToBottom = true;
  chatScroll.scrollTop = 77;
  chatScroll.scrollHeight = 950;
  simNowMs = 5001200;
  AceLab.patchLiveTurnNode();
  assert.strictEqual(liveSlots.meta._htmlWrites, metaWritesAtStreamStart + 1, 'crossing 1.0s updates meta slot once');
  assert.strictEqual(chatScroll.scrollTop, 77, 'meta-only elapsed tick must not force scrollTop = scrollHeight reflow');
  simNowMs = 5001900;
  AceLab.patchLiveTurnNode();
  assert.strictEqual(liveSlots.meta._htmlWrites, metaWritesAtStreamStart + 1, '1.9s stays quantized at 1.0s with 0 extra meta writes');

  // Unpinned scroll is never yanked on content delta.
  AceLab.state.pinnedToBottom = false;
  chatScroll.scrollTop = 123;
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 99, text: 'more' }) });
  AceLab.patchLiveTurnNode();
  assert.strictEqual(chatScroll.scrollTop, 123, 'unpinned chat-scroll must not jump on text_delta');
  AceLab.state.pinnedToBottom = true;
  delete AceLab.state.liveTurns['s-1'];
  AceLab.patchLiveTurnNode();

  // seenSeqs stays bounded <= 4096 under sustained background event load.
  for (let s = 100; s < 4400; s++) {
    AceLab.ingestEvent({ seq: s, session_id: 's-bg', turn_seq: 1, layer: 2, kind: 'state_delta', summary: 'bg' }, false);
  }
  assert(AceLab.state.seenSeqs.size <= 4096, 'state.seenSeqs must be bounded <= 4096, got ' + AceLab.state.seenSeqs.size);

  // 4. Single-flight loadBootstrap(true) coalescing, unchanged timeline/sidebar/flow-graph 0-write gates,
  //    non-destructive syncCurrentSessionState, and lazy-draft keystroke 0 redundant DOM writes.
  const bootFetchesBeforeBurst = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length;
  bootstrapGateQueue = [];
  for (let b = 1; b <= 10; b++) {
    ws0.emit('message', {
      data: JSON.stringify({
        type: 'event',
        seq: 5000 + b,
        session_id: 's-other',
        turn_seq: 1,
        layer: 1,
        kind: 'assistant_message',
        summary: 'burst-' + b
      })
    });
  }
  await flush(4);
  assert.strictEqual(bootstrapGateQueue.length, 1, '10 concurrent WS events must have at most 1 in-flight /api/v1/bootstrap request');
  while (bootstrapGateQueue.length > 0) {
    const release = bootstrapGateQueue.shift();
    release();
    await flush(10);
  }
  bootstrapGateQueue = null;
  const bootFetchesDelta = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length - bootFetchesBeforeBurst;
  assert(bootFetchesDelta <= 2, '10-event WS burst must coalesce to <= 2 bootstrap fetches, got ' + bootFetchesDelta);

  // Unchanged bootstrap in Chat view with persistent failed flow: 0 /api/v1/flows fetches, 0 #dag-canvas writes, 0 #timeline-host writes, 0 #sidebar-sections writes.
  const flowFetchesBeforeIdleBoot = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/flows')).length;
  const dagWritesBeforeIdleBoot = getEl('dag-canvas')._htmlWrites;
  const timelineWritesBeforeIdleBoot = getEl('timeline-host')._htmlWrites;
  const sidebarWritesBeforeIdleBoot = getEl('sidebar-sections')._htmlWrites;
  await AceLab.loadBootstrap(true);
  assert.strictEqual(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/flows')).length, flowFetchesBeforeIdleBoot, 'unchanged activeFlowsSig in Chat view must issue 0 /api/v1/flows requests');
  assert.strictEqual(getEl('dag-canvas')._htmlWrites, dagWritesBeforeIdleBoot, 'hidden #dag-canvas must incur 0 innerHTML writes');
  assert.strictEqual(getEl('timeline-host')._htmlWrites, timelineWritesBeforeIdleBoot, 'unchanged timeline must incur 0 #timeline-host innerHTML writes');
  assert.strictEqual(getEl('sidebar-sections')._htmlWrites, sidebarWritesBeforeIdleBoot, 'unchanged sidebar must incur 0 #sidebar-sections innerHTML writes');

  // Round 2 regression: when a still-running flow in active_flows flips has_unresolved_failed
  // (false -> true) across reconnect loadBootstrap(true) with identical id/status/current_wave/total_waves/finished_at,
  // activeFlowsSig changes and refreshFlowList() IS triggered even outside Flow view.
  assert.strictEqual(AceLab.state.view, 'chat', 'has_unresolved_failed reconnect precondition: view is chat');
  assert.strictEqual(AceLab.state.hydrated, true, 'has_unresolved_failed reconnect precondition: hydrated is true');
  assert.strictEqual(AceLab.state.flowCanvasHydrated, true, 'has_unresolved_failed reconnect precondition: flowCanvasHydrated is true');
  activeFlowsResp = [{
    id: 'f-run', title: 'Running Flow', current_wave: 1, total_waves: 3, status: 'running', finished_at: 0,
    has_unresolved_failed: false
  }];
  await AceLab.loadBootstrap(true);
  assert.strictEqual(AceLab.state.activeFlowsSig, 'f-run:running:1:3:0:0', 'running flow signature encodes has_unresolved_failed=0');
  const flowFetchesBeforeSteadyRun = calls.filter(c => c.kind === 'fetch' && c.url === '/api/v1/flows?include_graph=true').length;
  await AceLab.loadBootstrap(true);
  assert.strictEqual(
    calls.filter(c => c.kind === 'fetch' && c.url === '/api/v1/flows?include_graph=true').length,
    flowFetchesBeforeSteadyRun,
    'steady running flow with unchanged has_unresolved_failed=false issues 0 refreshFlowList() calls'
  );
  activeFlowsResp = [{
    id: 'f-run', title: 'Running Flow', current_wave: 1, total_waves: 3, status: 'running', finished_at: 0,
    has_unresolved_failed: true
  }];
  const flowFetchesBeforeUnresolvedFlip = calls.filter(c => c.kind === 'fetch' && c.url === '/api/v1/flows?include_graph=true').length;
  await AceLab.loadBootstrap(true);
  assert.strictEqual(AceLab.state.activeFlowsSig, 'f-run:running:1:3:0:1', 'running flow signature updates to has_unresolved_failed=1');
  assert.strictEqual(
    calls.filter(c => c.kind === 'fetch' && c.url === '/api/v1/flows?include_graph=true').length,
    flowFetchesBeforeUnresolvedFlip + 1,
    'flipping has_unresolved_failed false -> true on running flow across loadBootstrap(true) triggers refreshFlowList()'
  );
  activeFlowsResp = [{
    id: 'f-run', title: 'Running Flow', current_wave: 1, total_waves: 3, status: 'running', finished_at: 0,
    has_unresolved_failed: false
  }];
  const flowFetchesBeforeResolvedFlip = calls.filter(c => c.kind === 'fetch' && c.url === '/api/v1/flows?include_graph=true').length;
  await AceLab.loadBootstrap(true);
  assert.strictEqual(AceLab.state.activeFlowsSig, 'f-run:running:1:3:0:0', 'running flow signature reverts to has_unresolved_failed=0');
  assert.strictEqual(
    calls.filter(c => c.kind === 'fetch' && c.url === '/api/v1/flows?include_graph=true').length,
    flowFetchesBeforeResolvedFlip + 1,
    'flipping has_unresolved_failed true -> false on running flow across loadBootstrap(true) triggers refreshFlowList()'
  );

  // Non-destructive syncCurrentSessionState on probe_result preserves File Viewer, pagination cursor, and unpinned scroll.
  AceLab.state.filePanelOpen = true;
  AceLab.state.eventsHasMore = true;
  AceLab.state.eventsOldestSeq = 5;
  AceLab.state.pinnedToBottom = false;
  chatScroll.scrollTop = 140;
  const callsBeforeProbe = calls.length;
  ws0.emit('message', {
    data: JSON.stringify({
      type: 'event',
      seq: 6001,
      session_id: 's-1',
      turn_seq: 2,
      layer: 1,
      kind: 'probe_result',
      summary: 'Verify probe passed'
    })
  });
  await flush(14);
  const probeCalls = calls.slice(callsBeforeProbe);
  assert.strictEqual(AceLab.state.filePanelOpen, true, 'probe_result sync must NOT close open File Viewer');
  assert.strictEqual(AceLab.state.eventsOldestSeq, 5, 'probe_result sync must NOT wipe older paginated eventsOldestSeq');
  assert.strictEqual(AceLab.state.eventsHasMore, true, 'probe_result sync must preserve eventsHasMore');
  assert.strictEqual(chatScroll.scrollTop, 140, 'unpinned scroll offset preserved on probe_result');
  assert(probeCalls.some(c => c.url === '/api/v1/sessions/s-1?after_seq=6001'), 'syncCurrentSessionState uses incremental after_seq=6001');
  assert(!probeCalls.some(c => c.url === '/api/v1/sessions/s-1?after_seq=0'), 'syncCurrentSessionState must NOT destructively reload after_seq=0');
  assert(!probeCalls.some(c => c.url === '/api/v1/sessions/s-1/evidence'), 'probe_result must NOT trigger redundant /evidence fetch');

  // Lazy-draft keystroke path: typing 20 characters on line 2 causes 0 redundant #sidebar-sections or #state-action-btns DOM writes.
  AceLab.startLazyDraft(null, true);
  const chatIn = getEl('chat-in');
  chatIn.value = 'Implement strict linear-time Markdown link scanner for streaming UI\nSecond line: ';
  chatIn.dispatch('input', {});
  const sbWritesAfterSeed = getEl('sidebar-sections')._htmlWrites;
  const phoneSbWritesAfterSeed = getEl('phone-sessions-host')._htmlWrites;
  const actionBtnWritesAfterSeed = getEl('state-action-btns')._htmlWrites;
  for (let k = 0; k < 20; k++) {
    chatIn.value += 'x';
    chatIn.dispatch('input', {});
  }
  assert.strictEqual(getEl('sidebar-sections')._htmlWrites, sbWritesAfterSeed, 'typing on line 2 of lazy draft must cause 0 #sidebar-sections DOM writes');
  assert.strictEqual(getEl('phone-sessions-host')._htmlWrites, phoneSbWritesAfterSeed, 'typing on line 2 of lazy draft must cause 0 #phone-sessions-host DOM writes');
  assert.strictEqual(getEl('state-action-btns')._htmlWrites, actionBtnWritesAfterSeed, 'typing in lazy draft must cause 0 #state-action-btns DOM writes');

  process.exit(0);
})().catch(err => { console.error(err); process.exit(1); });
`
	harnessPath := filepath.Join(tmpDir, "perf_redos_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write perf_redos_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA performance & ReDoS regression test failed: %v\n%s", cerr, string(out))
	}
}

func TestEmbeddedSPAMarkdownNestedLists(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()

	// Verify nested-list and mobile-overflow CSS selectors in embedded app.css.
	appCSSBytes, err := fs.ReadFile(staticFS, "app.css")
	if err != nil {
		t.Fatalf("read embedded app.css: %v", err)
	}
	cleanCSS := stripCSSComments(string(appCSSBytes))
	for _, wantSel := range []string{
		".md-list .md-list",
		"ol.md-list > li::marker",
		"ol.md-list ol.md-list",
		".md-task-body",
		"overflow-wrap: anywhere",
	} {
		if !strings.Contains(cleanCSS, wantSel) {
			t.Fatalf("app.css missing required nested list CSS rule %q", wantSel)
		}
	}

	tmpDir := t.TempDir()
	loadScripts := []string{"js/core.js", "js/icons.js", "js/markdown.js"}
	scriptPaths := make([]string, 0, len(loadScripts))
	for _, scriptRel := range loadScripts {
		jsBytes, rerr := fs.ReadFile(staticFS, scriptRel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, rerr)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if merr := os.MkdirAll(filepath.Dir(dst), 0o700); merr != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, merr)
		}
		if werr := os.WriteFile(dst, jsBytes, 0o600); werr != nil {
			t.Fatalf("write %s: %v", scriptRel, werr)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');

const scriptFiles = process.argv.slice(2);
const ctx = {
  console, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
  navigator: { clipboard: { writeText: async () => {} } },
  setTimeout: () => 1,
  clearTimeout: () => {},
  document: {
    getElementById: () => null,
    querySelectorAll: () => [],
    addEventListener: () => {}
  },
  window: {
    location: { protocol: 'http:', host: '127.0.0.1:8790' },
    addEventListener: () => {}
  }
};
vm.createContext(ctx);
for (const scriptPath of scriptFiles) {
  vm.runInContext(fs.readFileSync(scriptPath, 'utf8'), ctx, { filename: scriptPath });
}

const AceLab = ctx.window.AceLab;
const bt = String.fromCharCode(96);
const fence = bt + bt + bt;

function countMatches(str, re) {
  const m = str.match(re);
  return m ? m.length : 0;
}

// 1. Ordered list with nested bullet items: single <ol>, NOT three <ol>s starting at 1.
const nestedOrdered = [
  '1. Item one',
  '   - sub a',
  '   - sub b',
  '2. Item two',
  '   - sub c',
  '3. Item three'
].join('\n');
const nestedOrderedHTML = AceLab.renderMarkdown(nestedOrdered);
assert.strictEqual(countMatches(nestedOrderedHTML, /<ol\b/g), 1, 'ordered list with nested bullets must render inside exactly 1 <ol>');
assert.strictEqual(countMatches(nestedOrderedHTML, /<\/ol>/g), 1, 'ordered list with nested bullets must close exactly 1 </ol>');
assert.strictEqual(countMatches(nestedOrderedHTML, /<ul\b/g), 2, 'ordered list must contain 2 nested <ul> sublists');
assert.strictEqual(
  nestedOrderedHTML,
  '<ol class="md-list"><li>Item one<ul class="md-list"><li>sub a</li><li>sub b</li></ul></li><li>Item two<ul class="md-list"><li>sub c</li></ul></li><li>Item three</li></ol>',
  'exact DOM structure for ordered list with nested bullet items'
);

// 2-space indented bullets under ordered items must also nest inside the single <ol>.
const twoSpaceNested = '1. First\n  - child a\n  - child b\n2. Second';
assert.strictEqual(
  AceLab.renderMarkdown(twoSpaceNested),
  '<ol class="md-list"><li>First<ul class="md-list"><li>child a</li><li>child b</li></ul></li><li>Second</li></ol>',
  '2-space nested bullets stay inside parent <li> of single <ol>'
);

// 2. Explicit start="3" ordered list after interrupting paragraph, heading, and fenced code block.
const interruptedByPara = [
  '1. First',
  '2. Second',
  '',
  'Interrupting paragraph.',
  '',
  '3. Third',
  '4. Fourth'
].join('\n');
assert.strictEqual(
  AceLab.renderMarkdown(interruptedByPara),
  '<ol class="md-list"><li>First</li><li>Second</li></ol><p>Interrupting paragraph.</p><ol class="md-list" start="3"><li>Third</li><li>Fourth</li></ol>',
  'ordered list after interrupting paragraph preserves start="3"'
);

const interruptedByCode = [
  '## Next Steps',
  '',
  fence + 'sh',
  'echo ok',
  fence,
  '',
  '3. Third after code',
  '4. Fourth after code'
].join('\n');
const interruptedByCodeHTML = AceLab.renderMarkdown(interruptedByCode);
assert(
  interruptedByCodeHTML.includes('<ol class="md-list" start="3"><li>Third after code</li><li>Fourth after code</li></ol>'),
  'ordered list after heading + code block emits start="3"'
);

// 3. Loose list with blank lines keeps single <ol> and nests sublists cleanly.
const looseList = [
  '1. one',
  '',
  '   - sub',
  '',
  '2. two'
].join('\n');
assert.strictEqual(
  AceLab.renderMarkdown(looseList),
  '<ol class="md-list"><li>one<ul class="md-list"><li>sub</li></ul></li><li>two</li></ol>',
  'loose list with blank lines remains a single <ol> without resetting numbering'
);

// 4. Nested ordered list inside ordered list and inside unordered list.
const olInOl = [
  '1. Outer one',
  '   1. Inner one',
  '   2. Inner two',
  '2. Outer two'
].join('\n');
assert.strictEqual(
  AceLab.renderMarkdown(olInOl),
  '<ol class="md-list"><li>Outer one<ol class="md-list"><li>Inner one</li><li>Inner two</li></ol></li><li>Outer two</li></ol>',
  'nested ordered list inside ordered list'
);

const olInUl = [
  '- Group A',
  '  1. Step one',
  '  2. Step two',
  '- Group B'
].join('\n');
assert.strictEqual(
  AceLab.renderMarkdown(olInUl),
  '<ul class="md-list"><li>Group A<ol class="md-list"><li>Step one</li><li>Step two</li></ol></li><li>Group B</li></ul>',
  'nested ordered list inside unordered list'
);

// 5. Indented continuation lines (tight and loose).
const contTight = '1. First line\n   continued on line two\n2. Second item';
assert.strictEqual(
  AceLab.renderMarkdown(contTight),
  '<ol class="md-list"><li>First line continued on line two</li><li>Second item</li></ol>',
  'tight indented continuation line attaches to parent item'
);

const contLoose = '1. First item\n\n   extra detail paragraph\n\n2. Second item';
assert.strictEqual(
  AceLab.renderMarkdown(contLoose),
  '<ol class="md-list"><li>First item<div class="md-list-cont">extra detail paragraph</div></li><li>Second item</li></ol>',
  'loose indented continuation paragraph attaches inside parent item without splitting <ol>'
);

// 6. GFM task list items top-level, nested inside tasks, and nested inside ordered lists.
const nestedTasks = [
  '- [x] Parent done',
  '  - [ ] Child todo',
  '  - [x] Child done',
  '- [ ] Sibling todo'
].join('\n');
const nestedTasksHTML = AceLab.renderMarkdown(nestedTasks);
assert.strictEqual(countMatches(nestedTasksHTML, /<ul class="md-list md-task-list">/g), 2, 'top-level and nested task lists both carry md-task-list');
assert.strictEqual(countMatches(nestedTasksHTML, /class="md-task-box checked"/g), 2, 'checked class on exact 2 checked tasks');
assert.strictEqual(countMatches(nestedTasksHTML, /class="md-task-box"/g), 2, 'unchecked class on exact 2 unchecked tasks');
assert(
  nestedTasksHTML.includes('<div class="md-task-body">Parent done<ul class="md-list md-task-list">'),
  'nested task list renders inside parent .md-task-body for vertical stacking'
);

const tasksInOrdered = [
  '1. Release prep',
  '   - [x] Run tests',
  '   - [ ] Tag release',
  '2. Publish notes'
].join('\n');
const tasksInOrderedHTML = AceLab.renderMarkdown(tasksInOrdered);
assert.strictEqual(countMatches(tasksInOrderedHTML, /<ol class="md-list">/g), 1, 'ordered list with nested tasks renders single <ol>');
assert(tasksInOrderedHTML.includes('<ul class="md-list md-task-list">'), 'nested task list inside ordered item keeps md-task-list');
assert(tasksInOrderedHTML.includes('</ul></li><li>Publish notes</li></ol>'), 'item 2 remains inside the same <ol> after nested task list');

// 7. Streaming markdown render of ordered list with nested bullets & loose blank lines:
//    never flushes prefix cache mid-list and matches uncached oracle at EVERY character.
const streamListDoc = [
  '# Checklist',
  '',
  '1. Item one',
  '   - sub a',
  '   - sub b',
  '',
  '2. Item two',
  '   - sub c',
  '',
  '3. Item three',
  '',
  'Closing summary paragraph.',
  '',
  '4. Follow-up after summary'
].join('\n');

let acc = '';
for (let k = 0; k < streamListDoc.length; k++) {
  acc += streamListDoc[k];
  const streamed = AceLab.renderMarkdown(acc, { isStreaming: true, streamKey: 'stream-list-char' });
  const oracle = AceLab.renderMarkdown(acc, { isStreaming: true, streamKey: 'stream-list-oracle-' + k });
  assert.strictEqual(streamed, oracle, 'streaming cache mismatch at char index ' + k + ' (' + JSON.stringify(acc.slice(-12)) + ')');
}
const finalStreamed = AceLab.renderMarkdown(streamListDoc, { isStreaming: true, streamKey: 'stream-list-char' });
assert.strictEqual(countMatches(finalStreamed, /<ol class="md-list">/g), 1, 'final streamed doc has exactly 1 start=1 <ol> for items 1..3');
assert.strictEqual(countMatches(finalStreamed, /<ol class="md-list" start="4">/g), 1, 'final streamed doc has start="4" <ol> after interrupting paragraph');
assert(
  finalStreamed.includes('<ol class="md-list"><li>Item one<ul class="md-list"><li>sub a</li><li>sub b</li></ul></li><li>Item two<ul class="md-list"><li>sub c</li></ul></li><li>Item three</li></ol>'),
  'streamed ordered list with nested bullets never splits or resets to 1.'
);

// 8. Linear-time performance & deep nesting stack-safety budget (< 100ms).
const wideLines = [];
for (let n = 1; n <= 500; n++) {
  wideLines.push(n + '. Top item ' + n);
  wideLines.push('   - Nested bullet ' + n + 'a');
  wideLines.push('   - Nested bullet ' + n + 'b');
}
const deepLines = [];
for (let d = 0; d < 120; d++) {
  deepLines.push('  '.repeat(d) + '- Deep level ' + d);
}
const t0 = process.hrtime.bigint();
const wideHTML = AceLab.renderMarkdown(wideLines.join('\n'));
const deepHTML = AceLab.renderMarkdown(deepLines.join('\n'));
const elapsedMs = Number(process.hrtime.bigint() - t0) / 1e6;
assert(elapsedMs < 100, 'nested list stress suite must finish in < 100ms, took ' + elapsedMs.toFixed(2) + 'ms');
assert.strictEqual(countMatches(wideHTML, /<ol\b/g), 1, '500-item ordered list with 1000 nested bullets renders in 1 <ol>');
assert(deepHTML.includes('Deep level 119'), '120-level pathological nesting renders without stack overflow');

process.exit(0);
`
	harnessPath := filepath.Join(tmpDir, "markdown_lists_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write markdown_lists_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA markdown nested lists test failed: %v\n%s", cerr, string(out))
	}
}

func TestEmbeddedSPAOpsKnowledgeProposalsAndReflect(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()

	// Verify Everforest styling rules for Knowledge Proposals in embedded app.css.
	appCSSBytes, err := fs.ReadFile(staticFS, "app.css")
	if err != nil {
		t.Fatalf("read embedded app.css: %v", err)
	}
	cleanCSS := stripCSSComments(string(appCSSBytes))
	for _, wantSel := range []string{
		".ops-proposal-item",
		".ops-proposal-head",
		".ops-proposal-badges",
		".ops-proposal-actions",
		".ops-proposal-actions .btn",
		"min-height: 30px",
		"--ef-tint-green",
		"--ef-tint-red",
	} {
		if !strings.Contains(cleanCSS, wantSel) {
			t.Fatalf("app.css missing required Knowledge Proposals CSS rule %q", wantSel)
		}
	}

	tmpDir := t.TempDir()
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, rerr := fs.ReadFile(staticFS, scriptRel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, rerr)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if merr := os.MkdirAll(filepath.Dir(dst), 0o700); merr != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, merr)
		}
		if werr := os.WriteFile(dst, jsBytes, 0o600); werr != nil {
			t.Fatalf("write %s: %v", scriptRel, werr)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');

const scriptFiles = process.argv.slice(2);

function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}

function makeEl(id, tag = 'div') {
  const attrs = new Map();
  const elListeners = {};
  return {
    id, tagName: tag.toUpperCase(), value: '', innerHTML: '', textContent: '', hidden: false,
    disabled: false, style: { setProperty() {} }, dataset: {}, scrollTop: 0, scrollLeft: 0,
    scrollHeight: 0, scrollWidth: 0, clientHeight: 400, clientWidth: 412,
    classList: makeClassList(), className: '',
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    hasAttribute(k) { return attrs.has(k); },
    addEventListener(ev, fn) { elListeners[ev] = elListeners[ev] || []; elListeners[ev].push(fn); },
    removeEventListener() {},
    focus() {}, select() {}, click() {},
    contains(other) { return other === this; },
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 0, right: 412, top: 0, bottom: 100, width: 412, height: 100 }; },
    scrollIntoView() {}
  };
}

const elements = new Map();
const getEl = (id) => {
  if (!elements.has(id)) elements.set(id, makeEl(id));
  return elements.get(id);
};

const listeners = {};
const calls = [];

let currentProposals = [];
let nextReflectResp = { status: 200, body: { decision: 'KEEP_BASE', created: 0 } };
let approveOverride = null;
let rejectOverride = null;

const ctx = {
  console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
  localStorage: { getItem: () => null, setItem: () => {} },
  navigator: { clipboard: { writeText: async () => {} } },
  WebSocket: class FakeWS {
    constructor(url) { this.url = url; this.readyState = 1; }
    addEventListener() {}
    close() {}
  },
  IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
  setTimeout: () => 1,
  clearTimeout: () => {},
  setInterval: () => 1,
  clearInterval: () => {},
  fetch: async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    const body = opts && opts.body;
    calls.push({ kind: 'fetch', method, url, body });
    const makeResp = (status, obj) => ({
      ok: status >= 200 && status < 300,
      status,
      headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
      json: async () => obj,
      text: async () => JSON.stringify(obj)
    });
    if (url.startsWith('/api/v1/bootstrap')) {
      return makeResp(200, {
        projects: [],
        general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
        workers_summary: { warm: 0, max_warm: 2, running: 0 },
        quota: [], offload_leases: [], available_models: [],
        sessions: { needs_attention: [], active_now: [], recent: [] },
        active_flows: [], events_delta: [], latest_seq: 1
      });
    }
    if (url === '/api/v1/knowledge' && method === 'GET') {
      return makeResp(200, {
        proposals: currentProposals.map((p) => Object.assign({}, p)),
        global_facts: [],
        project_facts: [],
        reversible_facts: [],
        owner_profile: { exists: false, content: '', estimated_tokens: 0, max_tokens: 800, source: '', editable: true },
        rules: [],
        skills: [],
        lint: { errors: [], warnings: [] },
        flags: { stale_terms: [], grandfathered_skills: [] }
      });
    }
    if (url === '/api/v1/ops' && method === 'GET') {
      return makeResp(200, {
        incidents: [], reversible_facts: [], scheduled_jobs: [],
        knowledge_proposals: currentProposals.map((p) => Object.assign({}, p)),
        knowledge_flags: { stale_terms: [], grandfathered_skills: [] },
        engine_inspector: { engines: {}, routing: { roles: {} }, profiles: {}, audits: {} }
      });
    }
    if (url === '/api/v1/ops/reflect' && method === 'POST') {
      return makeResp(nextReflectResp.status, nextReflectResp.body);
    }
    if (url.startsWith('/api/v1/proposals/') && url.endsWith('/approve') && method === 'POST') {
      if (approveOverride) return makeResp(approveOverride.status, approveOverride.body);
      const id = decodeURIComponent(url.slice('/api/v1/proposals/'.length, -'/approve'.length));
      const found = currentProposals.find((p) => p.id === id);
      if (found) found.status = 'approved';
      return makeResp(200, { id, status: 'approved', applied_ref: 'commit-abc123' });
    }
    if (url.startsWith('/api/v1/proposals/') && url.endsWith('/reject') && method === 'POST') {
      if (rejectOverride) return makeResp(rejectOverride.status, rejectOverride.body);
      const id = decodeURIComponent(url.slice('/api/v1/proposals/'.length, -'/reject'.length));
      const found = currentProposals.find((p) => p.id === id);
      if (found) found.status = 'rejected';
      return makeResp(200, { id, status: 'rejected' });
    }
    return makeResp(200, {});
  },
  document: {
    readyState: 'complete',
    body: { classList: makeClassList() },
    getElementById: getEl,
    querySelectorAll: () => [],
    addEventListener: (ev, fn) => { listeners[ev] = listeners[ev] || []; listeners[ev].push(fn); }
  },
  window: {
    innerWidth: 412, innerHeight: 915,
    location: { protocol: 'http:', host: '127.0.0.1:8790' },
    visualViewport: { height: 915, addEventListener() {} },
    addEventListener() {}
  }
};

vm.createContext(ctx);
for (const scriptPath of scriptFiles) {
  vm.runInContext(fs.readFileSync(scriptPath, 'utf8'), ctx, { filename: scriptPath });
}

async function flush(ticks = 14) {
  for (let i = 0; i < ticks; i++) {
    await new Promise(r => setImmediate(r));
  }
}

(async () => {
  await flush(14);
  const clickHandlers = listeners.click || [];
  const clickAction = (dataset, extraTarget) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-action]' ? Object.assign({ dataset }, extraTarget || {}) : null }
  }));
  const clickView = (view) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-view]' ? { dataset: { view }, classList: { contains: (c) => c === 'rail-btn' } } : null }
  }));

  // 1. Empty state in [Knowledge] view renders Knowledge header, Proposals subtab, Reflect button, and exact empty hint.
  clickView('knowledge');
  await flush(12);
  const emptyKnowledgeHTML = getEl('knowledge-host').innerHTML;
  assert(emptyKnowledgeHTML.includes('Knowledge') && emptyKnowledgeHTML.includes('Proposals'), 'Knowledge view renders Knowledge header and Proposals tab');
  assert(emptyKnowledgeHTML.includes('data-action="ops-reflect"'), 'Knowledge view renders Reflect button');
  assert(emptyKnowledgeHTML.includes('No proposals in this view. Run Reflect to extract lessons from recent reviews and gate recoveries.'), 'Knowledge view renders exact empty hint');

  // 2. Clicking [↻ Reflect] calls POST /api/v1/ops/reflect, shows KEEP_BASE toast, and re-fetches GET /api/v1/knowledge and GET /api/v1/ops.
  const knowledgeGetsBeforeKeep = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length;
  const opsGetsBeforeKeep = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length;
  clickAction({ action: 'ops-reflect' });
  await flush(14);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url === '/api/v1/ops/reflect').length, 1, 'Reflect button calls POST /api/v1/ops/reflect');
  assert(getEl('toast').innerHTML.includes('KEEP_BASE'), 'Reflect KEEP_BASE toast displayed');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, knowledgeGetsBeforeKeep + 1, 'Reflect re-fetches GET /api/v1/knowledge');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length, opsGetsBeforeKeep + 1, 'Reflect re-fetches GET /api/v1/ops');

  // 3. Reflect returning new proposals populates [Knowledge] with review_finding (lint passed), gate_recovery (lint failed), and already-approved items.
  currentProposals = [
    {
      id: 'prop-review-1',
      dimension: 'INV',
      source_kind: 'review_finding',
      target_kind: 'rule',
      lint_status: 'passed',
      critic_verdict: 'approved',
      status: 'pending',
      title: 'Always check rows.Err <script>alert(1)</script>',
      cue: 'When scanning SQLite rows <img onerror=alert(1)>',
      lesson: 'Always close rows and inspect rows.Err() <b>strictly</b>.'
    },
    {
      id: 'prop-lint-fail',
      dimension: 'DOM',
      source_kind: 'gate_recovery',
      target_kind: 'skill',
      lint_status: 'failed',
      lint_report: 'stale term detected <script>x</script>',
      critic_verdict: 'pending',
      status: 'pending',
      title: 'Lint failing proposal',
      cue: '',
      lesson: 'Do not approve when lint fails.'
    },
    {
      id: 'prop-done-1',
      dimension: 'DOM',
      source_kind: 'manual_reflect',
      target_kind: 'fact',
      lint_status: 'passed',
      critic_verdict: 'approved',
      status: 'approved',
      title: 'Previously approved proposal',
      cue: '',
      lesson: 'Already applied cleanly.'
    }
  ];
  nextReflectResp = { status: 200, body: { decision: 'CREATED', created: 2 } };
  clickAction({ action: 'ops-reflect' });
  await flush(14);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url === '/api/v1/ops/reflect').length, 2, 'second Reflect click calls POST /api/v1/ops/reflect');
  assert(getEl('toast').innerHTML.includes('2 proposals created'), 'Reflect toast reports created proposals count');

  const knowledgeHTML = getEl('knowledge-host').innerHTML;
  assert(knowledgeHTML.includes('ops-proposal-item') && knowledgeHTML.includes('ops-proposal-title') && knowledgeHTML.includes('ops-proposal-cue') && knowledgeHTML.includes('ops-proposal-lesson') && knowledgeHTML.includes('ops-proposal-lint-err') && knowledgeHTML.includes('ops-proposal-actions'), 'proposal cards use required CSS classes');
  assert(knowledgeHTML.includes('Code review') && knowledgeHTML.includes('Gate recovery'), 'source_kind labels rendered');
  assert(knowledgeHTML.includes('>INV<') && knowledgeHTML.includes('>DOM<'), 'dimension badges rendered');
  assert(knowledgeHTML.includes('Lint passed') && knowledgeHTML.includes('Lint failed'), 'lint_status labels rendered');
  assert(knowledgeHTML.includes('Critic: Approved') && knowledgeHTML.includes('Critic: Pending') && !knowledgeHTML.includes('Critic: approved') && !knowledgeHTML.includes('Critic: pending'), 'critic_verdict labels rendered');
  assert(!knowledgeHTML.includes('<script>alert(1)</script>') && knowledgeHTML.includes('&lt;script&gt;alert(1)&lt;/script&gt;'), 'proposal title XSS escaped');
  assert(!knowledgeHTML.includes('<img onerror=alert(1)>') && knowledgeHTML.includes('&lt;img onerror=alert(1)&gt;'), 'proposal cue XSS escaped');
  assert(!knowledgeHTML.includes('<b>strictly</b>') && knowledgeHTML.includes('&lt;b&gt;strictly&lt;/b&gt;'), 'proposal lesson XSS escaped');
  assert(!knowledgeHTML.includes('<script>x</script>') && knowledgeHTML.includes('&lt;script&gt;x&lt;/script&gt;'), 'proposal lint_report XSS escaped');

  // Verify Approve button is enabled on lint_status: "passed" and disabled on lint_status: "failed".
  const approvePassedMatch = knowledgeHTML.match(/<button[^>]*data-action="approve-proposal"[^>]*data-id="prop-review-1"[^>]*>/);
  assert(approvePassedMatch, 'Approve button rendered for pending lint-passed proposal');
  assert(!/\bdisabled\b/.test(approvePassedMatch[0]), 'Approve button must be enabled when lint_status is passed');

  const approveFailedMatch = knowledgeHTML.match(/<button[^>]*data-action="approve-proposal"[^>]*data-id="prop-lint-fail"[^>]*>/);
  assert(approveFailedMatch, 'Approve button rendered for pending lint-failed proposal');
  assert(/\bdisabled\b/.test(approveFailedMatch[0]), 'Approve button must be disabled when lint_status is failed');

  const rejectFailedMatch = knowledgeHTML.match(/<button[^>]*data-action="reject-proposal"[^>]*data-id="prop-lint-fail"[^>]*>/);
  assert(rejectFailedMatch, 'Reject button rendered for pending lint-failed proposal');
  assert(!/\bdisabled\b/.test(rejectFailedMatch[0]), 'Reject button remains enabled when lint_status is failed');

  // Verify non-pending proposal renders no Approve/Reject buttons even when viewing All status filter.
  clickAction({ action: 'filter-proposal-status', status: 'all' });
  const allStatusHTML = getEl('knowledge-host').innerHTML;
  assert(allStatusHTML.includes('Previously approved proposal'), 'approved proposal visible under All status filter');
  assert(!allStatusHTML.includes('data-action="approve-proposal" data-id="prop-done-1"'), 'non-pending proposal must not render Approve button');
  assert(!allStatusHTML.includes('data-action="reject-proposal" data-id="prop-done-1"'), 'non-pending proposal must not render Reject button');
  clickAction({ action: 'filter-proposal-status', status: 'pending' });

  // Clicking a disabled Approve button must perform 0 POSTs.
  const approvePostsBeforeDisabled = calls.filter(c => c.method === 'POST' && c.url.includes('/approve')).length;
  clickAction({ action: 'approve-proposal', id: 'prop-lint-fail' }, { disabled: true });
  await flush(6);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.includes('/approve')).length, approvePostsBeforeDisabled, 'disabled Approve button sends 0 POST requests');

  // 4. Clicking [✓ Approve] calls POST /api/v1/proposals/prop-review-1/approve and updates UI.
  clickAction({ action: 'approve-proposal', id: 'prop-review-1' });
  await flush(14);
  assert(calls.some(c => c.method === 'POST' && c.url === '/api/v1/proposals/prop-review-1/approve'), 'Approve calls POST /api/v1/proposals/prop-review-1/approve');
  assert(!getEl('toast').classList.contains('err') && getEl('toast').innerHTML.includes('Proposal approved'), 'Approve shows success toast');
  assert(!getEl('knowledge-host').innerHTML.includes('data-action="approve-proposal" data-id="prop-review-1"'), 'Approved proposal no longer shows Approve button after reload');

  // 5. Clicking [✕ Reject] calls POST /api/v1/proposals/prop-lint-fail/reject and updates UI.
  clickAction({ action: 'reject-proposal', id: 'prop-lint-fail' });
  await flush(14);
  assert(calls.some(c => c.method === 'POST' && c.url === '/api/v1/proposals/prop-lint-fail/reject'), 'Reject calls POST /api/v1/proposals/prop-lint-fail/reject');
  assert(!getEl('toast').classList.contains('err') && getEl('toast').innerHTML.includes('Proposal rejected'), 'Reject shows success toast');
  assert(!getEl('knowledge-host').innerHTML.includes('data-action="reject-proposal" data-id="prop-lint-fail"'), 'Rejected proposal no longer shows Reject button after reload');

  // 6. Clean 409 / 422 error handling with error toast + Knowledge & Ops resync.
  const knowledgeGetsBefore409 = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length;
  const opsGetsBefore409 = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length;
  approveOverride = { status: 409, body: { error: { code: 'conflict', message: 'already resolved' } } };
  clickAction({ action: 'approve-proposal', id: 'prop-conflict' });
  await flush(14);
  assert(getEl('toast').classList.contains('err') && getEl('toast').innerHTML.includes('409') && getEl('toast').innerHTML.includes('already resolved'), '409 conflict displays error toast');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, knowledgeGetsBefore409 + 1, '409 conflict triggers GET /api/v1/knowledge resync');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length, opsGetsBefore409 + 1, '409 conflict triggers GET /api/v1/ops resync');

  const knowledgeGetsBefore422 = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length;
  const opsGetsBefore422 = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length;
  approveOverride = { status: 422, body: { error: { code: 'lint_failed', message: 'proposal failed linter' } } };
  clickAction({ action: 'approve-proposal', id: 'prop-unprocessable' });
  await flush(14);
  assert(getEl('toast').classList.contains('err') && getEl('toast').innerHTML.includes('422') && getEl('toast').innerHTML.includes('proposal failed linter'), '422 lint error displays error toast');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, knowledgeGetsBefore422 + 1, '422 error triggers GET /api/v1/knowledge resync');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length, opsGetsBefore422 + 1, '422 error triggers GET /api/v1/ops resync');
  approveOverride = null;
  process.exit(0);
})().catch(err => { console.error(err); process.exit(1); });
`
	harnessPath := filepath.Join(tmpDir, "ops_proposals_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write ops_proposals_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA Ops Knowledge Proposals test failed: %v\n%s", cerr, string(out))
	}
}

func TestEmbeddedSPAOpsProposalSourceBadgesAndFilters(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()
	tmpDir := t.TempDir()
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, rerr := fs.ReadFile(staticFS, scriptRel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, rerr)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if merr := os.MkdirAll(filepath.Dir(dst), 0o700); merr != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, merr)
		}
		if werr := os.WriteFile(dst, jsBytes, 0o600); werr != nil {
			t.Fatalf("write %s: %v", scriptRel, werr)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const scriptFiles = process.argv.slice(2);
function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}
function makeEl(id, tag = 'div') {
  const attrs = new Map();
  const elListeners = {};
  return {
    id, tagName: tag.toUpperCase(), value: '', innerHTML: '', textContent: '', hidden: false,
    disabled: false, style: { setProperty() {} }, dataset: {}, scrollTop: 0, scrollLeft: 0,
    scrollHeight: 0, scrollWidth: 0, clientHeight: 400, clientWidth: 1200,
    classList: makeClassList(), className: '',
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    hasAttribute(k) { return attrs.has(k); },
    addEventListener(ev, fn) { elListeners[ev] = elListeners[ev] || []; elListeners[ev].push(fn); },
    removeEventListener() {}, focus() {}, select() {}, click() {},
    contains(other) { return other === this; },
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 0, right: 1200, top: 0, bottom: 100, width: 1200, height: 100 }; },
    scrollIntoView() {}
  };
}
const elements = new Map();
const getEl = (id) => { if (!elements.has(id)) elements.set(id, makeEl(id)); return elements.get(id); };
const listeners = {};
const calls = [];
let currentProposals = [];
const ctx = {
  console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
  localStorage: { getItem: () => null, setItem: () => {} },
  navigator: { clipboard: { writeText: async () => {} } },
  WebSocket: class FakeWS { constructor(url) { this.url = url; this.readyState = 1; } addEventListener() {} close() {} },
  IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
  setTimeout: () => 1, clearTimeout: () => {}, setInterval: () => 1, clearInterval: () => {},
  fetch: async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    calls.push({ method, url });
    const makeResp = (status, obj) => ({
      ok: status >= 200 && status < 300, status,
      headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
      json: async () => obj, text: async () => JSON.stringify(obj)
    });
    if (url.startsWith('/api/v1/bootstrap')) {
      return makeResp(200, {
        projects: [],
        general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
        workers_summary: { warm: 0, max_warm: 2, running: 0 },
        quota: [], offload_leases: [], available_models: [],
        sessions: { needs_attention: [], active_now: [], recent: [] },
        active_flows: [], events_delta: [], latest_seq: 1
      });
    }
    if (url === '/api/v1/knowledge' && method === 'GET') {
      return makeResp(200, {
        proposals: currentProposals.map((p) => Object.assign({}, p)),
        global_facts: [],
        project_facts: [],
        reversible_facts: [],
        owner_profile: { exists: false, content: '', estimated_tokens: 0, max_tokens: 800, source: '', editable: true },
        rules: [],
        skills: [],
        lint: { errors: [], warnings: [] },
        flags: { stale_terms: [], grandfathered_skills: [] }
      });
    }
    if (url === '/api/v1/ops' && method === 'GET') {
      return makeResp(200, {
        incidents: [], reversible_facts: [], scheduled_jobs: [],
        knowledge_proposals: currentProposals.map((p) => Object.assign({}, p)),
        knowledge_flags: { stale_terms: [], grandfathered_skills: [] },
        engine_inspector: { engines: {}, routing: { roles: {} }, profiles: {}, audits: {} }
      });
    }
    return makeResp(200, {});
  },
  document: {
    readyState: 'complete',
    body: { classList: makeClassList() },
    getElementById: getEl,
    querySelectorAll: () => [],
    addEventListener: (ev, fn) => { listeners[ev] = listeners[ev] || []; listeners[ev].push(fn); }
  },
  window: {
    innerWidth: 1280, innerHeight: 900,
    location: { protocol: 'http:', host: '127.0.0.1:8790' },
    visualViewport: { height: 900, addEventListener() {} },
    addEventListener() {}
  }
};
vm.createContext(ctx);
for (const scriptPath of scriptFiles) {
  vm.runInContext(fs.readFileSync(scriptPath, 'utf8'), ctx, { filename: scriptPath });
}
async function flush(ticks = 14) { for (let i = 0; i < ticks; i++) await new Promise(r => setImmediate(r)); }
(async () => {
  await flush(14);
  const AceLab = ctx.window.AceLab;
  const clickHandlers = listeners.click || [];
  const clickAction = (dataset) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-action]' ? { dataset } : null }
  }));
  const clickView = (view) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-view]' ? { dataset: { view }, classList: { contains: (c) => c === 'rail-btn' } } : null }
  }));

  const countProposalItems = (html) => (html.match(/class="[^"]*\bops-proposal-item\b[^"]*"/g) || []).length;

  // 1. Empty proposals list renders zero filter-proposals chrome.
  clickView('knowledge');
  await flush(12);
  const emptyHTML = getEl('knowledge-host').innerHTML;
  assert(!emptyHTML.includes('data-action="filter-proposals"'), 'empty proposals must not render filter pills chrome');

  // 2. Populated proposals with all 6 new source_kinds + review_finding (8 total, 2x tool_failure).
  const expectedTones = {
    review_finding: 'purple',
    tool_failure: 'yellow',
    human_unlock: 'green',
    visual_failure: 'blue',
    handoff_error: 'orange',
    post_apply_rollback: 'red',
    flow_repair: 'aqua'
  };
  const expectedLabels = {
    review_finding: 'Code review',
    tool_failure: 'Tool failure',
    human_unlock: 'Unlock guidance',
    visual_failure: 'Visual check',
    handoff_error: 'Handoff error',
    post_apply_rollback: 'Rollback',
    flow_repair: 'Flow repair'
  };
  currentProposals = [
    { id: 'prop-rf-1', dimension: 'INV', source_kind: 'review_finding', target_kind: 'fact', lint_status: 'passed', critic_verdict: 'approved', status: 'pending', title: 'Review finding item', lesson: 'Check rows.Err.' },
    { id: 'prop-tf-1', dimension: 'INV', source_kind: 'tool_failure', target_kind: 'fact', lint_status: 'passed', critic_verdict: 'pending', status: 'pending', title: 'Tool failure item 1', lesson: 'Avoid nonzero exit.' },
    { id: 'prop-tf-2', dimension: 'INV', source_kind: 'tool_failure', target_kind: 'rule', lint_status: 'passed', critic_verdict: 'pending', status: 'pending', title: 'Tool failure item 2', lesson: 'Avoid policy denial.' },
    { id: 'prop-hu-1', dimension: 'INV', source_kind: 'human_unlock', target_kind: 'fact', lint_status: 'passed', critic_verdict: 'pending', status: 'pending', title: 'Human unlock item', lesson: 'Always run gofmt.' },
    { id: 'prop-vf-1', dimension: 'INV', source_kind: 'visual_failure', target_kind: 'fact', lint_status: 'passed', critic_verdict: 'pending', status: 'pending', title: 'Visual failure item', lesson: 'Preserve WCAG contrast.' },
    { id: 'prop-he-1', dimension: 'DOM', source_kind: 'handoff_error', target_kind: 'fact', lint_status: 'passed', critic_verdict: 'pending', status: 'pending', title: 'Handoff error item', lesson: 'Release bound port before restart.' },
    { id: 'prop-rb-1', dimension: 'INV', source_kind: 'post_apply_rollback', target_kind: 'gate', lint_status: 'passed', critic_verdict: 'pending', status: 'pending', title: 'Rollback item', lesson: 'Verify service probe before deploy.' },
    { id: 'prop-fr-1', dimension: 'INV', source_kind: 'flow_repair', target_kind: 'fact', lint_status: 'passed', critic_verdict: 'pending', status: 'pending', title: 'Flow repair item', lesson: 'Check missing import before gate.' }
  ];

  await AceLab.loadKnowledge();
  await AceLab.loadOps();
  await flush(10);
  const allHTML = getEl('knowledge-host').innerHTML;

  // Verify every source_kind tone, tooltip title, and rendered source span with matching tooltip.
  for (const [kind, tone] of Object.entries(expectedTones)) {
    assert.strictEqual(AceLab.proposalSourceTone(kind), tone, 'proposalSourceTone(' + kind + ') must be ' + tone);
    const tip = AceLab.proposalSourceTitle(kind);
    assert(typeof tip === 'string' && tip.length >= 10, 'proposalSourceTitle(' + kind + ') must be descriptive');
    const label = expectedLabels[kind];
    const spanSnippet = '<span title="' + tip + '">' + label + '</span>';
    assert(allHTML.includes(spanSnippet), 'Knowledge view missing source_kind label & tooltip for ' + kind + ': ' + spanSnippet);
  }

  // Verify filter pills with counts rendered above proposals list.
  assert(allHTML.includes('data-action="filter-proposals" data-source="all" aria-pressed="true">All sources (8)</button>'), 'All sources (8) filter pill active by default');
  assert(allHTML.includes('data-action="filter-proposals" data-source="review_finding"') && allHTML.includes('>Code review (1)</button>'), 'review_finding (1) filter pill rendered');
  assert(allHTML.includes('data-action="filter-proposals" data-source="tool_failure"') && allHTML.includes('>Tool failure (2)</button>'), 'tool_failure (2) filter pill rendered');
  assert(allHTML.includes('data-action="filter-proposals" data-source="human_unlock"') && allHTML.includes('>Unlock guidance (1)</button>'), 'human_unlock (1) filter pill rendered');
  assert(allHTML.includes('data-action="filter-proposals" data-source="visual_failure"') && allHTML.includes('>Visual check (1)</button>'), 'visual_failure (1) filter pill rendered');
  assert(allHTML.includes('data-action="filter-proposals" data-source="handoff_error"') && allHTML.includes('>Handoff error (1)</button>'), 'handoff_error (1) filter pill rendered');
  assert(allHTML.includes('data-action="filter-proposals" data-source="post_apply_rollback"') && allHTML.includes('>Rollback (1)</button>'), 'post_apply_rollback (1) filter pill rendered');
  assert(allHTML.includes('data-action="filter-proposals" data-source="flow_repair"') && allHTML.includes('>Flow repair (1)</button>'), 'flow_repair (1) filter pill rendered');
  assert.strictEqual(countProposalItems(allHTML), 8, 'all 8 proposal items rendered initially');

  // 3. Clicking a source_kind filter pill filters items purely client-side (0 fetches).
  const fetchCountBeforeFilter = calls.length;
  clickAction({ action: 'filter-proposals', source: 'tool_failure' });
  const tfHTML = getEl('knowledge-host').innerHTML;
  assert.strictEqual(calls.length, fetchCountBeforeFilter, 'client-side filter must fire 0 network requests');
  assert.strictEqual(countProposalItems(tfHTML), 2, 'tool_failure filter renders only 2 items');
  assert(tfHTML.includes('data-proposal-id="prop-tf-1"') && tfHTML.includes('data-proposal-id="prop-tf-2"'), 'both tool_failure items displayed');
  assert(!tfHTML.includes('data-proposal-id="prop-hu-1"') && !tfHTML.includes('data-proposal-id="prop-vf-1"') && !tfHTML.includes('data-proposal-id="prop-fr-1"'), 'non-matching source_kind items hidden');
  assert(tfHTML.includes('data-action="filter-proposals" data-source="all" aria-pressed="false"'), 'All sources pill marked inactive when filtered');
  assert(tfHTML.includes('data-action="filter-proposals" data-source="tool_failure"') && tfHTML.includes('aria-pressed="true">Tool failure (2)</button>'), 'tool_failure pill marked active');

  clickAction({ action: 'filter-proposals', source: 'human_unlock' });
  const huHTML = getEl('knowledge-host').innerHTML;
  assert.strictEqual(calls.length, fetchCountBeforeFilter, 'human_unlock filter fires 0 network requests');
  assert.strictEqual(countProposalItems(huHTML), 1, 'human_unlock filter renders only 1 item');
  assert(huHTML.includes('data-proposal-id="prop-hu-1"') && !huHTML.includes('data-proposal-id="prop-tf-1"'), 'only human_unlock item displayed');

  // 4. Clicking All restores all 8 proposal items.
  clickAction({ action: 'filter-proposals', source: 'all' });
  const restoredHTML = getEl('knowledge-host').innerHTML;
  assert.strictEqual(calls.length, fetchCountBeforeFilter, 'All filter fires 0 network requests');
  assert.strictEqual(countProposalItems(restoredHTML), 8, 'clicking All restores all 8 proposal items');
  assert(restoredHTML.includes('data-action="filter-proposals" data-source="all" aria-pressed="true">All sources (8)</button>'), 'All sources pill active again');

  // 5. Stale active filter auto-resets to All on reload, and custom source_kind values are XSS-escaped.
  clickAction({ action: 'filter-proposals', source: 'flow_repair' });
  assert.strictEqual(countProposalItems(getEl('knowledge-host').innerHTML), 1, 'flow_repair filter active');
  currentProposals = [
    { id: 'prop-xss-1', dimension: 'DOM', source_kind: '<img src=x onerror=alert(1)>', target_kind: 'fact', lint_status: 'passed', critic_verdict: 'pending', status: 'pending', title: 'Unknown source', lesson: 'Escaped source.' }
  ];
  await AceLab.loadKnowledge();
  await flush(10);
  const resetHTML = getEl('knowledge-host').innerHTML;
  assert.strictEqual(countProposalItems(resetHTML), 1, 'stale filter auto-resets to All so remaining proposal is visible');
  assert(resetHTML.includes('data-action="filter-proposals" data-source="all" aria-pressed="true">All sources (1)</button>'), 'All sources (1) active after stale filter reset');
  assert(!resetHTML.includes('<img src=x onerror=alert(1)>') && resetHTML.includes('&lt;img src=x onerror=alert(1)&gt;'), 'custom source_kind XSS escaped across badge, tooltip, and pill');

  process.exit(0);
})().catch(err => { console.error(err); process.exit(1); });
`
	harnessPath := filepath.Join(tmpDir, "ops_proposal_filters_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write ops_proposal_filters_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA Ops Proposal Badges & Filters test failed: %v\n%s", cerr, string(out))
	}
}

func extractMediaBlocks(cleanCSS, query string) []string {
	re := regexp.MustCompile(`@media\s*` + regexp.QuoteMeta(query) + `\s*\{`)
	locs := re.FindAllStringIndex(cleanCSS, -1)
	var bodies []string
	for _, loc := range locs {
		start := loc[1]
		depth := 1
		i := start
		for i < len(cleanCSS) && depth > 0 {
			switch cleanCSS[i] {
			case '{':
				depth++
			case '}':
				depth--
			}
			i++
		}
		if depth == 0 {
			bodies = append(bodies, cleanCSS[start:i-1])
		}
	}
	return bodies
}

func parseCSSCustomProps(block string) map[string]string {
	declRe := regexp.MustCompile(`(--[a-z0-9-]+)\s*:\s*([^;]+);`)
	tokens := make(map[string]string)
	for _, dm := range declRe.FindAllStringSubmatch(block, -1) {
		tokens[strings.TrimSpace(dm[1])] = strings.Join(strings.Fields(dm[2]), " ")
	}
	return tokens
}

func parseThemeBlockTokens(t *testing.T, cssSection, themeName string) map[string]string {
	t.Helper()
	re := regexp.MustCompile(`(?ms)(?:^|\n)\s*html\[data-theme="` + regexp.QuoteMeta(themeName) + `"\]\s*\{([^}]*)\}`)
	m := re.FindStringSubmatch(cssSection)
	if len(m) < 2 {
		t.Fatalf("html[data-theme=%q] token block not found", themeName)
	}
	return parseCSSCustomProps(m[1])
}

func TestEmbeddedSPAAdditionalThemesWCAG(t *testing.T) {
	staticFS := StaticFS()
	cssBytes, err := fs.ReadFile(staticFS, "app.css")
	if err != nil {
		t.Fatalf("read embedded app.css: %v", err)
	}
	cleanCSS := stripCSSComments(string(cssBytes))

	type contrastCheck struct {
		fg, bg string
		min    float64
	}
	themeChecks := []contrastCheck{
		// --ef-fg on bg0..bg3
		{"--ef-fg", "--ef-bg0", 7.0},
		{"--ef-fg", "--ef-bg1", 4.5},
		{"--ef-fg", "--ef-bg2", 4.5},
		{"--ef-fg", "--ef-bg3", 4.5},
		// --ef-fg-dim on bg0..bg3
		{"--ef-fg-dim", "--ef-bg0", 4.5},
		{"--ef-fg-dim", "--ef-bg1", 4.5},
		{"--ef-fg-dim", "--ef-bg2", 4.5},
		{"--ef-fg-dim", "--ef-bg3", 4.5},
		// --ef-fg-mute on bg0..bg2
		{"--ef-fg-mute", "--ef-bg0", 4.5},
		{"--ef-fg-mute", "--ef-bg1", 4.5},
		{"--ef-fg-mute", "--ef-bg2", 3.5},
		// --ef-fg-on-accent on --ef-green
		{"--ef-fg-on-accent", "--ef-green", 4.5},
		// All 7 semantic accents on bg0..bg2
		{"--ef-green", "--ef-bg0", 4.5}, {"--ef-green", "--ef-bg1", 4.5}, {"--ef-green", "--ef-bg2", 4.5},
		{"--ef-aqua", "--ef-bg0", 4.5}, {"--ef-aqua", "--ef-bg1", 4.5}, {"--ef-aqua", "--ef-bg2", 4.5},
		{"--ef-blue", "--ef-bg0", 4.5}, {"--ef-blue", "--ef-bg1", 4.5}, {"--ef-blue", "--ef-bg2", 4.5},
		{"--ef-yellow", "--ef-bg0", 4.5}, {"--ef-yellow", "--ef-bg1", 4.5}, {"--ef-yellow", "--ef-bg2", 4.5},
		{"--ef-orange", "--ef-bg0", 4.5}, {"--ef-orange", "--ef-bg1", 4.5}, {"--ef-orange", "--ef-bg2", 4.5},
		{"--ef-red", "--ef-bg0", 4.5}, {"--ef-red", "--ef-bg1", 4.5}, {"--ef-red", "--ef-bg2", 4.5},
		{"--ef-purple", "--ef-bg0", 4.5}, {"--ef-purple", "--ef-bg1", 4.5}, {"--ef-purple", "--ef-bg2", 4.5},
		// All 8 opaque --ef-tint-* pairs
		{"--ef-green", "--ef-tint-green", 4.5},
		{"--ef-aqua", "--ef-tint-aqua", 4.5},
		{"--ef-blue", "--ef-tint-blue", 4.5},
		{"--ef-yellow", "--ef-tint-yellow", 4.5},
		{"--ef-fg", "--ef-tint-yellow", 4.5},
		{"--ef-fg-dim", "--ef-tint-yellow", 4.5},
		{"--ef-orange", "--ef-tint-orange", 4.5},
		{"--ef-red", "--ef-tint-red", 4.5},
		{"--ef-purple", "--ef-tint-purple", 4.5},
		{"--ef-fg", "--ef-tint-neutral", 4.5},
		// --border-ctrl on bg0, bg1
		{"--border-ctrl", "--ef-bg0", 3.0},
		{"--border-ctrl", "--ef-bg1", 3.0},
	}

	verifyThemeTokens := func(t *testing.T, label string, tokens map[string]string) {
		t.Helper()
		for tokName := range expectedEverforestTokens {
			val, ok := tokens[tokName]
			if !ok || strings.TrimSpace(val) == "" {
				t.Fatalf("theme %s missing required token %s", label, tokName)
			}
		}
		for tokName := range tokens {
			if _, ok := expectedEverforestTokens[tokName]; !ok {
				t.Fatalf("theme %s defines unexpected custom property %s", label, tokName)
			}
		}
		for _, c := range themeChecks {
			ratio := wcagContrast(t, tokens[c.fg], tokens[c.bg])
			if ratio < c.min {
				t.Errorf("theme %s WCAG contrast %s (%s) on %s (%s) = %.2f:1, want >= %.2f:1",
					label, c.fg, tokens[c.fg], c.bg, tokens[c.bg], ratio, c.min)
			}
		}
	}

	additionalThemes := []string{
		"everforest-light",
		"catppuccin-mocha",
		"tokyo-night",
		"gruvbox-dark",
	}
	for _, themeName := range additionalThemes {
		t.Run(themeName, func(t *testing.T) {
			tokens := parseThemeBlockTokens(t, cleanCSS, themeName)
			verifyThemeTokens(t, themeName, tokens)
		})
	}

	// Verify @media (prefers-color-scheme: light) defines html[data-theme="system"] with full 28-token WCAG compliance.
	lightMediaBlocks := extractMediaBlocks(cleanCSS, "(prefers-color-scheme: light)")
	if len(lightMediaBlocks) == 0 {
		t.Fatal("app.css missing @media (prefers-color-scheme: light) block")
	}
	sysRe := regexp.MustCompile(`(?ms)(?:^|\n)\s*html\[data-theme="system"\]\s*\{([^}]*)\}`)
	var sysTokens map[string]string
	for _, blk := range lightMediaBlocks {
		if m := sysRe.FindStringSubmatch(blk); len(m) >= 2 {
			sysTokens = parseCSSCustomProps(m[1])
			break
		}
	}
	if len(sysTokens) == 0 {
		t.Fatal("app.css @media (prefers-color-scheme: light) must define html[data-theme=\"system\"]")
	}
	t.Run("system-prefers-light", func(t *testing.T) {
		verifyThemeTokens(t, "system(prefers-color-scheme:light)", sysTokens)
	})
}

func TestEmbeddedSPASettingsBehaviorSmoke(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()
	tmpDir := t.TempDir()
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, rerr := fs.ReadFile(staticFS, scriptRel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, rerr)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if merr := os.MkdirAll(filepath.Dir(dst), 0o700); merr != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, merr)
		}
		if werr := os.WriteFile(dst, jsBytes, 0o600); werr != nil {
			t.Fatalf("write %s: %v", scriptRel, werr)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');

const scriptFiles = process.argv.slice(2);

function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}

function makeEl(id, tag = 'div') {
  const attrs = new Map();
  const elListeners = {};
  return {
    id, tagName: tag.toUpperCase(), value: '', placeholder: '', title: '', lang: 'en', innerHTML: '', textContent: '', hidden: false,
    disabled: false, style: { setProperty() {} }, dataset: {}, scrollTop: 0, scrollLeft: 0,
    scrollHeight: 0, scrollWidth: 0, clientHeight: 400, clientWidth: 1280,
    classList: makeClassList(), className: '',
    setAttribute(k, v) {
      const s = String(v);
      attrs.set(k, s);
      if (k === 'lang') this.lang = s;
      if (k === 'placeholder') this.placeholder = s;
      if (k === 'title') this.title = s;
    },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    hasAttribute(k) { return attrs.has(k); },
    addEventListener(ev, fn) { elListeners[ev] = elListeners[ev] || []; elListeners[ev].push(fn); },
    removeEventListener() {},
    dispatch(ev, payload) { (elListeners[ev] || []).forEach(fn => fn(payload || {})); },
    focus() {}, select() {}, click() { (elListeners.click || []).forEach(fn => fn({ currentTarget: this, target: this })); },
    contains(other) { return other === this; },
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 0, right: 276, top: 0, bottom: 100, width: 276, height: 100 }; },
    scrollIntoView() {}
  };
}

const elements = new Map();
const getEl = (id) => {
  if (!elements.has(id)) elements.set(id, makeEl(id));
  return elements.get(id);
};
const docRoot = makeEl('html-root', 'html');

// Populate real stub elements mirroring index.html data-i18n* attributes so applyLanguageToDOM exercises them.
const bindI18nEl = (id, tag, bindings) => {
  const node = getEl(id);
  node.tagName = tag.toUpperCase();
  if (bindings.text) {
    node.dataset.i18n = bindings.text;
    node.setAttribute('data-i18n', bindings.text);
  }
  if (bindings.placeholder) {
    node.dataset.i18nPlaceholder = bindings.placeholder;
    node.setAttribute('data-i18n-placeholder', bindings.placeholder);
  }
  if (bindings.aria) {
    node.dataset.i18nAria = bindings.aria;
    node.setAttribute('data-i18n-aria', bindings.aria);
  }
  if (bindings.title) {
    node.dataset.i18nTitle = bindings.title;
    node.setAttribute('data-i18n-title', bindings.title);
  }
  return node;
};

const i18nTextEls = [
  bindI18nEl('mode-ask', 'span', { text: 'chat.ask' }),
  bindI18nEl('mode-act', 'span', { text: 'chat.act' }),
  bindI18nEl('sb-hint-text', 'span', { text: 'sidebar.right_click_hint' }),
  bindI18nEl('sb-new-label', 'span', { text: 'sidebar.new' }),
  bindI18nEl('flow-run-label', 'span', { text: 'flow.no_runs' }),
  bindI18nEl('new-flow-label', 'span', { text: 'flow.new_flow' })
];
const i18nPlaceholderEls = [
  bindI18nEl('chat-in', 'textarea', { placeholder: 'chat.input_placeholder', aria: 'composer.aria' }),
  bindI18nEl('session-search', 'input', { placeholder: 'sidebar.search_placeholder', aria: 'sidebar.search_aria' })
];
const i18nAriaEls = [
  bindI18nEl('attach-btn', 'button', { aria: 'composer.attach', title: 'composer.attach' }),
  getEl('chat-in'),
  getEl('session-search'),
  bindI18nEl('files-toggle-btn', 'button', { aria: 'chat.workspace_files' }),
  bindI18nEl('new-flow-btn', 'button', { aria: 'flow.create_flow' }),
  bindI18nEl('nowBtn', 'button', { aria: 'flow.jump_now' }),
  bindI18nEl('rail-ops-btn', 'button', { aria: 'nav.operations', title: 'nav.operations' }),
  bindI18nEl('rail-settings-btn', 'button', { aria: 'nav.settings', title: 'nav.settings_shortcut' })
];
const i18nTitleEls = [
  getEl('attach-btn'),
  getEl('rail-ops-btn'),
  getEl('rail-settings-btn')
];

const listeners = {};
const calls = [];
const wsInstances = [];
const historyCalls = [];
let pendingTimers = [];
let nextTimer = 1;
let prefersLight = false;
const storageMap = new Map();

const fixtureAvailableModels = [
  {
    model_id: 'model-a', display_name: 'Model A', engine_id: 'eng-1', behavior_profile_id: 'prof-a',
    efforts: ['low', 'medium', 'high', 'xhigh'], default_effort: 'high', supports_mid_turn_steer: true, vision: true
  },
  {
    model_id: 'model-b', display_name: 'Model B', engine_id: 'eng-2', behavior_profile_id: 'prof-a',
    efforts: [], default_effort: '', supports_mid_turn_steer: false, vision: false
  }
];

const baselineSlots = {
  chat: { engine_id: 'eng-2', model_id: 'model-b', display_name: 'Model B', behavior_profile_id: 'prof-a', effort: '' },
  flow_agent: { engine_id: 'eng-1', model_id: 'model-a', display_name: 'Model A', behavior_profile_id: 'prof-a', effort: 'high' },
  architect: { engine_id: 'eng-1', model_id: 'model-a', display_name: 'Model A', behavior_profile_id: 'prof-a', effort: 'xhigh' }
};

function defaultSettingsObj() {
  return {
    theme: 'everforest-dark',
    ui_language: 'auto',
    agent_language: 'default',
    default_mode: 'act',
    default_unattended: false,
    send_key: 'enter',
    thinking_display: 'collapse_on_reply',
    font_scale: 'default',
    code_wrap: false,
    hide_flow_sessions: true,
    notify_browser: false,
    notify_sound: false,
    feature_models: {}
  };
}

let fixtureSettings = {
  theme: 'catppuccin-mocha',
  ui_language: 'en',
  agent_language: 'default',
  default_mode: 'act',
  default_unattended: false,
  send_key: 'enter',
  thinking_display: 'collapse_on_reply',
  font_scale: 'compact',
  code_wrap: true,
  hide_flow_sessions: true,
  notify_browser: false,
  notify_sound: false,
  feature_models: {}
};
let settingsRevision = 3;

function cloneObj(o) {
  return JSON.parse(JSON.stringify(o));
}

function buildFeatureSlots() {
  return ['chat', 'flow_agent', 'architect'].map((slot) => {
    const base = cloneObj(baselineSlots[slot]);
    const ov = fixtureSettings.feature_models && fixtureSettings.feature_models[slot];
    if (ov && ov.model) {
      const m = fixtureAvailableModels.find(x => x.model_id === ov.model) || null;
      return {
        slot,
        overridden: true,
        baseline: base,
        effective: {
          engine_id: ov.engine || (m && m.engine_id) || base.engine_id,
          model_id: ov.model,
          display_name: (m && m.display_name) || ov.model,
          behavior_profile_id: ov.behavior_profile || (m && m.behavior_profile_id) || base.behavior_profile_id,
          effort: ov.effort || ''
        },
        stale_reason: ''
      };
    }
    return { slot, overridden: false, baseline: base, effective: cloneObj(base), stale_reason: '' };
  });
}

function currentDefaultChatModel() {
  const slots = buildFeatureSlots();
  const chatSlot = slots.find(s => s.slot === 'chat');
  const eff = chatSlot.effective;
  return {
    engine_id: eff.engine_id,
    model_id: eff.model_id,
    behavior_profile_id: eff.behavior_profile_id,
    effort: eff.effort
  };
}

function buildSettingsResp() {
  return {
    settings: cloneObj(fixtureSettings),
    revision: settingsRevision,
    default_chat_model: currentDefaultChatModel(),
    feature_slots: buildFeatureSlots(),
    available_models: cloneObj(fixtureAvailableModels),
    system_info: {
      engines_count: 2,
      projects_count: 1,
      quota_mode: 'local',
      auth_enabled: false,
      archive_attached: false,
      disallow_models_count: 0
    }
  };
}

const sessionIdle = {
  id: 's-1', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
  accent_token: 'aqua', title: 'Settings Smoke Chat', mode: 'act', unattended_mode: false,
  source: 'web', active_flow_run_id: null, flow_node_id: null,
  role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', effort: 'high', attention_state: 'idle', turn_count: 1, updated_at: 1000
};

const ctx = {
  console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
  localStorage: {
    getItem: (k) => (storageMap.has(k) ? storageMap.get(k) : null),
    setItem: (k, v) => { storageMap.set(k, String(v)); },
    removeItem: (k) => { storageMap.delete(k); }
  },
  navigator: {
    language: 'en-US',
    languages: ['en-US'],
    clipboard: { writeText: async () => {} }
  },
  WebSocket: class FakeWS {
    constructor(url) {
      calls.push({ kind: 'ws', url });
      this.url = url;
      this.readyState = 1;
      this.handlers = {};
      wsInstances.push(this);
    }
    addEventListener(ev, fn) {
      this.handlers[ev] = this.handlers[ev] || [];
      this.handlers[ev].push(fn);
    }
    emit(ev, payload) {
      (this.handlers[ev] || []).forEach(fn => fn(payload));
    }
    close() {
      this.readyState = 3;
      this.emit('close', {});
    }
  },
  IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
  setTimeout: (fn, ms) => { const id = nextTimer++; pendingTimers.push({ id, fn, ms }); return id; },
  clearTimeout: (id) => { pendingTimers = pendingTimers.filter(t => t.id !== id); },
  setInterval: () => 1,
  clearInterval: () => {},
  fetch: async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    const body = opts && opts.body;
    calls.push({ kind: 'fetch', method, url, body });
    const makeResp = (status, obj) => ({
      ok: status >= 200 && status < 300,
      status,
      headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
      json: async () => obj,
      text: async () => JSON.stringify(obj)
    });
    if (url.startsWith('/api/v1/bootstrap')) {
      return makeResp(200, {
        projects: [{ id: 'proj-a', monogram: 'ALP', display_name: 'alpha', accent_token: 'aqua', pinned_rank: 1, session_count: 1, needs_attention_count: 0 }],
        general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
        workers_summary: { warm: 1, max_warm: 3, running: 0 },
        quota: [{ allowed: true, bucket: 'default', remaining_ratio: 0.9, quota_warning: false }],
        offload_leases: [],
        available_models: cloneObj(fixtureAvailableModels),
        settings: cloneObj(fixtureSettings),
        settings_revision: settingsRevision,
        default_chat_model: currentDefaultChatModel(),
        sessions: { needs_attention: [], active_now: [], recent: [cloneObj(sessionIdle)] },
        active_flows: [],
        events_delta: [],
        latest_seq: 5
      });
    }
    if (url === '/api/v1/ops' && method === 'GET') {
      return makeResp(200, {
        incidents: [], reversible_facts: [], knowledge_proposals: [],
        knowledge_flags: { stale_terms: [], grandfathered_skills: [] },
        engine_inspector: {
          engines: {
            'eng-1': { Command: 'fake-acp', SupportsMidTurnSteer: true },
            'eng-2': { Command: 'fake-acp-2', SupportsMidTurnSteer: false }
          },
          routing: {
            Roles: {
              implementer: { Engine: 'eng-1', Model: 'model-a', BehaviorProfile: 'prof-a' }
            }
          },
          profiles: { 'prof-a': { EditStrategy: { Mode: 'fuzzy_4stage', MaxSingleEditLines: 80 } } },
          audits: {},
          available_models: cloneObj(fixtureAvailableModels)
        }
      });
    }
    if (url === '/api/v1/settings' && method === 'GET') {
      return makeResp(200, buildSettingsResp());
    }
    if (url === '/api/v1/settings' && method === 'PATCH') {
      const patch = JSON.parse(body || '{}');
      for (const k of Object.keys(patch)) {
        if (k === 'feature_models') {
          const fm = patch.feature_models;
          if (fm === null) {
            fixtureSettings.feature_models = {};
          } else if (fm && typeof fm === 'object') {
            for (const slot of Object.keys(fm)) {
              if (fm[slot] === null) {
                delete fixtureSettings.feature_models[slot];
              } else {
                fixtureSettings.feature_models[slot] = cloneObj(fm[slot]);
              }
            }
          }
        } else {
          fixtureSettings[k] = patch[k];
        }
      }
      settingsRevision++;
      return makeResp(200, buildSettingsResp());
    }
    if (url === '/api/v1/settings' && method === 'DELETE') {
      fixtureSettings = defaultSettingsObj();
      settingsRevision++;
      return makeResp(200, buildSettingsResp());
    }
    if (url.startsWith('/api/v1/sessions/s-1?')) {
      return makeResp(200, { session: cloneObj(sessionIdle), events: [], checkpoints: [], prompt_queue: [], handoff_card: null });
    }
    if (url === '/api/v1/sessions/s-1/evidence') {
      return makeResp(404, { error: { code: 'not_found', message: 'none' } });
    }
    if (url === '/api/v1/sessions/s-1/messages' && method === 'POST') {
      return makeResp(202, { delivery: 'send', status: 'accepted', event_seq: 10 });
    }
    return makeResp(200, {});
  },
  document: {
    readyState: 'complete',
    documentElement: docRoot,
    body: { classList: makeClassList() },
    getElementById: getEl,
    querySelectorAll: (sel) => {
      if (sel === '[data-i18n]') return i18nTextEls;
      if (sel === '[data-i18n-placeholder]') return i18nPlaceholderEls;
      if (sel === '[data-i18n-aria]') return i18nAriaEls;
      if (sel === '[data-i18n-title]') return i18nTitleEls;
      return [];
    },
    addEventListener: (ev, fn) => { listeners[ev] = listeners[ev] || []; listeners[ev].push(fn); }
  },
  window: {
    innerWidth: 1280, innerHeight: 800,
    location: { protocol: 'http:', host: '127.0.0.1:8790', hash: '' },
    history: {
      replaceState: (st, title, url) => { historyCalls.push({ st, title, url }); }
    },
    matchMedia: (query) => ({
      matches: query.includes('light') ? prefersLight : !prefersLight,
      media: query,
      addEventListener() {},
      removeEventListener() {}
    }),
    visualViewport: { height: 800, addEventListener() {} },
    addEventListener() {}
  }
};

vm.createContext(ctx);
for (const scriptPath of scriptFiles) {
  vm.runInContext(fs.readFileSync(scriptPath, 'utf8'), ctx, { filename: scriptPath });
}

async function flush(ticks = 16) {
  for (let i = 0; i < ticks; i++) {
    await new Promise(r => setImmediate(r));
  }
}

(async () => {
  await flush(18);
  const AceLab = ctx.window.AceLab;
  const clickHandlers = listeners.click || [];
  const keydownHandlers = listeners.keydown || [];
  const clickAction = (dataset) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-action]' ? { dataset } : null }
  }));
  const clickView = (view) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-view]' ? { dataset: { view }, classList: { contains: (c) => c === 'rail-btn' } } : null }
  }));

  const rawDottedKeyRe = /^[a-z0-9_]+(?:\.[a-z0-9_]+)+$/;
  const assertNoRawI18nKeys = (phase, expectedLoc) => {
    const dict = AceLab.I18N[expectedLoc];
    assert(dict, phase + ': missing dictionary for locale ' + expectedLoc);
    for (const node of i18nTextEls) {
      const key = node.dataset.i18n;
      assert(node.textContent && node.textContent.trim().length > 0, phase + ': #' + node.id + ' textContent empty for ' + key);
      assert.notStrictEqual(node.textContent, key, phase + ': #' + node.id + ' received raw key ' + key);
      assert(!rawDottedKeyRe.test(node.textContent), phase + ': #' + node.id + ' textContent looks like raw dotted key: ' + node.textContent);
      assert.strictEqual(node.textContent, dict[key], phase + ': #' + node.id + ' textContent mismatch for ' + key);
    }
    for (const node of i18nPlaceholderEls) {
      const key = node.dataset.i18nPlaceholder;
      const effectiveKey = (node.id === 'chat-in' && AceLab.state.settings.send_key === 'ctrl_enter')
        ? 'chat.input_placeholder_ctrl'
        : key;
      const ph = node.getAttribute('placeholder');
      assert(ph && ph.trim().length > 0, phase + ': #' + node.id + ' placeholder empty for ' + effectiveKey);
      assert.notStrictEqual(ph, key, phase + ': #' + node.id + ' placeholder received raw key ' + key);
      assert(!rawDottedKeyRe.test(ph), phase + ': #' + node.id + ' placeholder looks like raw dotted key: ' + ph);
      assert.strictEqual(ph, dict[effectiveKey], phase + ': #' + node.id + ' placeholder mismatch for ' + effectiveKey);
      assert.strictEqual(node.placeholder, dict[effectiveKey], phase + ': #' + node.id + ' .placeholder property mismatch for ' + effectiveKey);
    }
    for (const node of i18nAriaEls) {
      const key = node.dataset.i18nAria;
      const aria = node.getAttribute('aria-label');
      assert(aria && aria.trim().length > 0, phase + ': #' + node.id + ' aria-label empty for ' + key);
      assert.notStrictEqual(aria, key, phase + ': #' + node.id + ' aria-label received raw key ' + key);
      assert(!rawDottedKeyRe.test(aria), phase + ': #' + node.id + ' aria-label looks like raw dotted key: ' + aria);
      assert.strictEqual(aria, dict[key], phase + ': #' + node.id + ' aria-label mismatch for ' + key);
    }
    for (const node of i18nTitleEls) {
      const key = node.dataset.i18nTitle;
      const title = node.getAttribute('title');
      assert(title && title.trim().length > 0, phase + ': #' + node.id + ' title empty for ' + key);
      assert.notStrictEqual(title, key, phase + ': #' + node.id + ' title received raw key ' + key);
      assert(!rawDottedKeyRe.test(title), phase + ': #' + node.id + ' title looks like raw dotted key: ' + title);
      assert.strictEqual(title, dict[key], phase + ': #' + node.id + ' title mismatch for ' + key);
      assert.strictEqual(node.title, dict[key], phase + ': #' + node.id + ' .title property mismatch for ' + key);
    }
  };

  // 1. Boot hydration from bootstrap.settings & bootstrap.default_chat_model,
  //    verifying state.defaultRoleModel is NOT overwritten by loadOps().
  assert(calls.some(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')), 'bootstrap fetched on boot');
  assert(calls.some(c => c.kind === 'fetch' && c.url === '/api/v1/ops'), 'loadOps ran on boot');
  assert.strictEqual(AceLab.state.settings.theme, 'catppuccin-mocha', 'bootstrap hydrated theme');
  assert.strictEqual(AceLab.state.settingsRevision, 3, 'bootstrap hydrated settingsRevision=3');
  assert.strictEqual(docRoot.getAttribute('data-theme'), 'catppuccin-mocha', 'documentElement data-theme hydrated from bootstrap');
  assert.strictEqual(docRoot.getAttribute('data-font-scale'), 'compact', 'documentElement data-font-scale hydrated from bootstrap');
  assert.strictEqual(docRoot.getAttribute('data-code-wrap'), 'true', 'documentElement data-code-wrap hydrated from bootstrap');
  assert(AceLab.state.defaultRoleModel, 'state.defaultRoleModel populated from bootstrap.default_chat_model');
  assert.strictEqual(AceLab.state.defaultRoleModel.model_id, 'model-b', 'bootstrap default_chat_model (model-b) must NOT be overwritten by loadOps()');
  assert.strictEqual(AceLab.state.defaultRoleModel.engine_id, 'eng-2', 'bootstrap default_chat_model engine_id preserved across loadOps()');
  assertNoRawI18nKeys('boot-en', 'en');
  assert.strictEqual(getEl('mode-ask').textContent, 'Ask', 'boot en #mode-ask text');
  assert.strictEqual(getEl('mode-act').textContent, 'Act', 'boot en #mode-act text');
  assert.strictEqual(getEl('attach-btn').getAttribute('aria-label'), 'Attach file', 'boot en #attach-btn aria-label');

  // 2. Open Settings and switch theme (everforest-light, tokyo-night):
  //    updates documentElement data-theme, writes ace_lab_ui_prefs_v1, and calls PATCH /api/v1/settings.
  clickView('settings');
  await flush(16);
  assert.strictEqual(AceLab.state.view, 'settings', 'switched to settings view');
  assert(calls.some(c => c.method === 'GET' && c.url === '/api/v1/settings'), 'entering settings view fetches GET /api/v1/settings');

  const patchCountBeforeThemes = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length;
  clickAction({ action: 'settings-set-theme', theme: 'everforest-light' });
  await flush(16);
  assert.strictEqual(docRoot.getAttribute('data-theme'), 'everforest-light', 'everforest-light updates data-theme');
  assert.strictEqual(JSON.parse(storageMap.get('ace_lab_ui_prefs_v1')).theme, 'everforest-light', 'everforest-light written to ace_lab_ui_prefs_v1');
  let patches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.strictEqual(patches.length, patchCountBeforeThemes + 1, 'everforest-light triggers 1 PATCH /api/v1/settings');
  assert.deepStrictEqual(JSON.parse(patches[patches.length - 1].body), { theme: 'everforest-light' }, 'PATCH payload carries everforest-light');

  clickAction({ action: 'settings-set-theme', theme: 'tokyo-night' });
  await flush(16);
  assert.strictEqual(docRoot.getAttribute('data-theme'), 'tokyo-night', 'tokyo-night updates data-theme');
  assert.strictEqual(JSON.parse(storageMap.get('ace_lab_ui_prefs_v1')).theme, 'tokyo-night', 'tokyo-night written to ace_lab_ui_prefs_v1');
  patches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.strictEqual(patches.length, patchCountBeforeThemes + 2, 'tokyo-night triggers second PATCH /api/v1/settings');
  assert.deepStrictEqual(JSON.parse(patches[patches.length - 1].body), { theme: 'tokyo-night' }, 'PATCH payload carries tokyo-night');

  // 3. Switching ui_language (ja <-> en) updates documentElement.lang and dynamically translates #settings-host and all [data-i18n*] elements.
  clickAction({ action: 'settings-set-field', field: 'ui_language', val: 'ja' });
  await flush(16);
  assert.strictEqual(docRoot.lang, 'ja', 'ui_language=ja updates documentElement.lang to ja');
  assert.strictEqual(docRoot.getAttribute('lang'), 'ja', 'ui_language=ja updates lang attribute to ja');
  assertNoRawI18nKeys('switch-ja', 'ja');
  assert.strictEqual(getEl('mode-ask').textContent, 'Ask', 'ja #mode-ask text');
  assert.strictEqual(getEl('mode-act').textContent, 'Act', 'ja #mode-act text');
  assert.strictEqual(getEl('attach-btn').getAttribute('aria-label'), 'ファイルを添付', 'ja #attach-btn aria-label');
  const jaHTML = getEl('settings-host').innerHTML;
  assert(jaHTML.includes('モデルと機能') && jaHTML.includes('外観と言語') && jaHTML.includes('すべての設定をリセット'), '#settings-host dynamically translated into Japanese');
  assert(!jaHTML.includes('Models &amp; Features'), '#settings-host no longer renders English section header when ui_language=ja');

  clickAction({ action: 'settings-set-field', field: 'ui_language', val: 'en' });
  await flush(16);
  assert.strictEqual(docRoot.lang, 'en', 'ui_language=en restores documentElement.lang to en');
  assert.strictEqual(docRoot.getAttribute('lang'), 'en', 'ui_language=en restores lang attribute to en');
  assertNoRawI18nKeys('switch-en', 'en');
  assert.strictEqual(getEl('mode-ask').textContent, 'Ask', 'en #mode-ask text');
  assert.strictEqual(getEl('mode-act').textContent, 'Act', 'en #mode-act text');
  assert.strictEqual(getEl('attach-btn').getAttribute('aria-label'), 'Attach file', 'en #attach-btn aria-label');
  const enHTML = getEl('settings-host').innerHTML;
  assert(enHTML.includes('Models &amp; Features') && enHTML.includes('Appearance &amp; Language') && enHTML.includes('Reset all settings'), '#settings-host dynamically translated back into English');
  assert(!enHTML.includes('モデルと機能'), '#settings-host no longer renders Japanese section header when ui_language=en');

  // 4. Feature model override (chat slot) + per-row Reset.
  clickAction({
    action: 'settings-select-model',
    slot: 'chat',
    modelId: 'model-a',
    engineId: 'eng-1',
    profileId: 'prof-a',
    defaultEffort: 'high'
  });
  await flush(16);
  patches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  const overridePatch = JSON.parse(patches[patches.length - 1].body);
  assert.deepStrictEqual(overridePatch, {
    feature_models: {
      chat: { engine: 'eng-1', model: 'model-a', behavior_profile: 'prof-a', effort: 'high' }
    }
  }, 'chat slot override PATCH sends exact feature_models.chat payload');
  assert.strictEqual(AceLab.state.defaultRoleModel.model_id, 'model-a', 'chat slot override updates defaultRoleModel to model-a');
  assert(getEl('settings-host').innerHTML.includes('data-action="settings-reset-slot" data-slot="chat"'), 'overridden chat slot renders per-row Reset button');

  clickAction({ action: 'settings-reset-slot', slot: 'chat' });
  await flush(16);
  patches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.deepStrictEqual(JSON.parse(patches[patches.length - 1].body), {
    feature_models: { chat: null }
  }, 'per-row Reset sends { feature_models: { chat: null } }');
  assert.strictEqual(AceLab.state.settings.feature_models.chat, undefined, 'chat slot override cleared from state.settings');
  assert.strictEqual(AceLab.state.defaultRoleModel.model_id, 'model-b', 'chat slot reset restores baseline defaultRoleModel (model-b)');
  assert(!getEl('settings-host').innerHTML.includes('data-action="settings-reset-slot" data-slot="chat"'), 'reset chat slot hides per-row Reset button');

  // 5. Ctrl+, opens Settings view and is strictly blocked while auth modal is active.
  clickView('chat');
  await flush(10);
  assert.strictEqual(AceLab.state.view, 'chat', 'returned to chat view before Ctrl+, checks');

  AceLab.state.authRequired = true;
  AceLab.state.modalKind = 'auth';
  const settingsGetsWhileAuth = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/settings').length;
  let authBlockedPrevented = 0;
  keydownHandlers.forEach(fn => fn({ ctrlKey: true, altKey: false, key: ',', preventDefault() { authBlockedPrevented++; } }));
  await flush(10);
  assert.strictEqual(AceLab.state.view, 'chat', 'Ctrl+, must be strictly blocked when authRequired && modalKind===auth');
  assert.strictEqual(authBlockedPrevented, 0, 'blocked Ctrl+, does not call preventDefault');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/settings').length, settingsGetsWhileAuth, 'blocked Ctrl+, fires 0 GET /api/v1/settings requests');

  AceLab.state.authRequired = false;
  AceLab.state.modalKind = null;
  let ctrlCommaPrevented = 0;
  keydownHandlers.forEach(fn => fn({ ctrlKey: true, altKey: false, key: ',', preventDefault() { ctrlCommaPrevented++; } }));
  await flush(14);
  assert.strictEqual(ctrlCommaPrevented, 1, 'Ctrl+, prevents default when not auth-blocked');
  assert.strictEqual(AceLab.state.view, 'settings', 'Ctrl+, opens Settings view');
  assert(historyCalls.some(h => h.url === '#settings'), 'Ctrl+, syncs #settings hash via history.replaceState');

  // 6. send_key: 'ctrl_enter' blocks plain Enter (0 POSTs) while Ctrl+Enter dispatches send (1 POST).
  clickAction({ action: 'settings-set-field', field: 'send_key', val: 'ctrl_enter' });
  await flush(14);
  assert.strictEqual(AceLab.state.settings.send_key, 'ctrl_enter', 'send_key updated to ctrl_enter');

  clickView('chat');
  await flush(10);
  const chatIn = getEl('chat-in');
  chatIn.value = 'Hello ctrl enter';
  const msgPostsBeforeEnter = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/sessions/s-1/messages').length;
  let plainEnterPrevented = 0;
  chatIn.dispatch('keydown', { key: 'Enter', ctrlKey: false, metaKey: false, shiftKey: false, altKey: false, isComposing: false, preventDefault() { plainEnterPrevented++; } });
  await flush(12);
  assert.strictEqual(plainEnterPrevented, 0, 'plain Enter must not preventDefault under send_key=ctrl_enter');
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url === '/api/v1/sessions/s-1/messages').length, msgPostsBeforeEnter, 'plain Enter dispatches 0 message POSTs under send_key=ctrl_enter');

  let ctrlEnterPrevented = 0;
  chatIn.dispatch('keydown', { key: 'Enter', ctrlKey: true, metaKey: false, shiftKey: false, altKey: false, isComposing: false, preventDefault() { ctrlEnterPrevented++; } });
  await flush(14);
  assert.strictEqual(ctrlEnterPrevented, 1, 'Ctrl+Enter prevents default under send_key=ctrl_enter');
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url === '/api/v1/sessions/s-1/messages').length, msgPostsBeforeEnter + 1, 'Ctrl+Enter dispatches exactly 1 message POST under send_key=ctrl_enter');

  // 7. Incoming WS seq: 0, kind: "settings_updated" updates state, data-theme, and ace_lab_ui_prefs_v1
  //    WITHOUT calling /api/v1/bootstrap, and stale lower revision frames are ignored.
  assert.strictEqual(wsInstances.length, 1, 'active WebSocket instance available');
  const ws0 = wsInstances[0];
  const bootFetchesBeforeWS = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length;
  const highRev = AceLab.state.settingsRevision + 5;
  const wsUpdatedSettings = Object.assign(cloneObj(fixtureSettings), { theme: 'gruvbox-dark', font_scale: 'comfortable' });
  ws0.emit('message', {
    data: JSON.stringify({
      type: 'event',
      seq: 0,
      kind: 'settings_updated',
      payload: JSON.stringify({ revision: highRev, settings: wsUpdatedSettings })
    })
  });
  await flush(12);
  assert.strictEqual(AceLab.state.settingsRevision, highRev, 'WS settings_updated advances settingsRevision');
  assert.strictEqual(AceLab.state.settings.theme, 'gruvbox-dark', 'WS settings_updated updates state.settings.theme');
  assert.strictEqual(docRoot.getAttribute('data-theme'), 'gruvbox-dark', 'WS settings_updated updates documentElement data-theme');
  assert.strictEqual(JSON.parse(storageMap.get('ace_lab_ui_prefs_v1')).theme, 'gruvbox-dark', 'WS settings_updated updates ace_lab_ui_prefs_v1');
  assert.strictEqual(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length, bootFetchesBeforeWS, 'WS settings_updated must trigger 0 /api/v1/bootstrap calls');

  const staleRev = highRev - 2;
  const staleSettings = Object.assign(cloneObj(fixtureSettings), { theme: 'everforest-light' });
  ws0.emit('message', {
    data: JSON.stringify({
      type: 'event',
      seq: 0,
      kind: 'settings_updated',
      payload: JSON.stringify({ revision: staleRev, settings: staleSettings })
    })
  });
  await flush(12);
  assert.strictEqual(AceLab.state.settingsRevision, highRev, 'stale WS settings_updated must not downgrade settingsRevision');
  assert.strictEqual(AceLab.state.settings.theme, 'gruvbox-dark', 'stale WS settings_updated must not overwrite state.settings.theme');
  assert.strictEqual(docRoot.getAttribute('data-theme'), 'gruvbox-dark', 'stale WS settings_updated must not overwrite data-theme');
  assert.strictEqual(JSON.parse(storageMap.get('ace_lab_ui_prefs_v1')).theme, 'gruvbox-dark', 'stale WS settings_updated must not overwrite ace_lab_ui_prefs_v1');
  assert.strictEqual(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length, bootFetchesBeforeWS, 'stale WS settings_updated triggers 0 /api/v1/bootstrap calls');

  // 8. 2-step Reset All: first click fires 0 DELETE calls and arms confirmation;
  //    second click fires 1 DELETE /api/v1/settings call and clears ace_lab_ui_prefs_v1.
  clickView('settings');
  await flush(14);
  assert(storageMap.has('ace_lab_ui_prefs_v1'), 'ace_lab_ui_prefs_v1 present before reset');
  const deletesBeforeArm = calls.filter(c => c.method === 'DELETE' && c.url === '/api/v1/settings').length;
  assert.strictEqual(deletesBeforeArm, 0, '0 DELETE /api/v1/settings calls before Reset All');

  clickAction({ action: 'settings-reset-all', armed: '0' });
  await flush(10);
  assert.strictEqual(calls.filter(c => c.method === 'DELETE' && c.url === '/api/v1/settings').length, 0, 'first Reset All click fires 0 DELETE /api/v1/settings calls');
  assert(AceLab.state.settingsResetArmedUntil > Date.now(), 'first Reset All click arms confirmation window');
  assert(getEl('settings-host').innerHTML.includes('data-action="settings-reset-all" data-armed="1"'), 'armed Reset All button updates data-armed="1"');
  assert(pendingTimers.some(tm => tm.ms === 3000), '3000ms reset disarm timer armed');

  clickAction({ action: 'settings-reset-all', armed: '1' });
  await flush(16);
  assert.strictEqual(calls.filter(c => c.method === 'DELETE' && c.url === '/api/v1/settings').length, 1, 'second Reset All click fires exactly 1 DELETE /api/v1/settings call');
  assert.strictEqual(storageMap.has('ace_lab_ui_prefs_v1'), false, 'Reset All clears ace_lab_ui_prefs_v1 from localStorage');
  assert.strictEqual(AceLab.state.settings.theme, 'everforest-dark', 'Reset All restores default theme everforest-dark');
  assert.strictEqual(docRoot.getAttribute('data-theme'), 'everforest-dark', 'Reset All restores data-theme to everforest-dark');
  assert.strictEqual(AceLab.state.settingsResetArmedUntil, 0, 'Reset All disarms confirmation state after completion');

  process.exit(0);
})().catch(err => { console.error(err); process.exit(1); });
`
	harnessPath := filepath.Join(tmpDir, "settings_behavior_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write settings_behavior_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA Settings behavior smoke test failed: %v\n%s", cerr, string(out))
	}
}

func TestEmbeddedSPAInterruptionBehavior(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()
	tmpDir := t.TempDir()
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, rerr := fs.ReadFile(staticFS, scriptRel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, rerr)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if merr := os.MkdirAll(filepath.Dir(dst), 0o700); merr != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, merr)
		}
		if werr := os.WriteFile(dst, jsBytes, 0o600); werr != nil {
			t.Fatalf("write %s: %v", scriptRel, werr)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');

const scriptFiles = process.argv.slice(2);

function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}

function makeEl(id, tag = 'div') {
  const attrs = new Map();
  const elListeners = {};
  let htmlVal = '';
  let htmlWrites = 0;
  return {
    id, tagName: tag.toUpperCase(), value: '', placeholder: '', title: '', lang: 'en', textContent: '', hidden: false,
    disabled: false, style: { setProperty() {} }, dataset: {}, scrollTop: 0, scrollLeft: 0,
    scrollHeight: 400, scrollWidth: 800, clientHeight: 400, clientWidth: 1280,
    classList: makeClassList(), className: '',
    get innerHTML() { return htmlVal; },
    set innerHTML(v) { htmlVal = String(v); htmlWrites++; },
    get _htmlWrites() { return htmlWrites; },
    setAttribute(k, v) {
      const s = String(v);
      attrs.set(k, s);
      if (k === 'placeholder') this.placeholder = s;
      if (k === 'title') this.title = s;
      if (k === 'lang') this.lang = s;
    },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    hasAttribute(k) { return attrs.has(k); },
    addEventListener(ev, fn) { elListeners[ev] = elListeners[ev] || []; elListeners[ev].push(fn); },
    removeEventListener() {},
    dispatch(ev, payload) { (elListeners[ev] || []).forEach(fn => fn(payload || {})); },
    focus() {}, select() {}, click() { (elListeners.click || []).forEach(fn => fn({ currentTarget: this, target: this })); },
    contains(other) { return other === this; },
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 20, right: 220, top: 20, bottom: 60, width: 200, height: 40 }; },
    scrollIntoView() {}
  };
}

const elements = new Map();
const getEl = (id) => {
  if (!elements.has(id)) elements.set(id, makeEl(id));
  return elements.get(id);
};
const docRoot = makeEl('html-root', 'html');

// Real slot patching support on #live-turn-node to verify patchLiveTurnNode slot updates (e.g. C12 dismiss-opt).
const liveSlots = {
  meta: makeEl('slot-meta'),
  starting: makeEl('slot-starting'),
  trace: makeEl('slot-trace'),
  prose: makeEl('slot-prose'),
  post: makeEl('slot-post')
};
const liveNode = getEl('live-turn-node');
let liveSlotsMounted = false;
const origLiveDesc = Object.getOwnPropertyDescriptor(liveNode, 'innerHTML');
Object.defineProperty(liveNode, 'innerHTML', {
  get() { return origLiveDesc.get.call(liveNode); },
  set(v) {
    origLiveDesc.set.call(liveNode, v);
    liveSlotsMounted = String(v).includes('data-live-slot="post"');
  }
});
liveNode.querySelector = (sel) => {
  if (!liveSlotsMounted) return null;
  const m = sel.match(/\[data-live-slot="([^"]+)"\]/);
  return m ? (liveSlots[m[1]] || null) : null;
};

const listeners = {};
const calls = [];
const wsInstances = [];
let pendingTimers = [];
let nextTimer = 1;
const storageMap = new Map();

function cloneObj(o) { return JSON.parse(JSON.stringify(o)); }
function makeDeferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}
function makeResp(status, obj) {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
    json: async () => obj,
    text: async () => JSON.stringify(obj)
  };
}

const fixtureAvailableModels = [
  {
    model_id: 'model-a', display_name: 'Model A', engine_id: 'eng-1', behavior_profile_id: 'prof-a',
    efforts: ['low', 'medium', 'high'], default_effort: 'high', supports_mid_turn_steer: true, vision: true
  },
  {
    model_id: 'model-b', display_name: 'Model B', engine_id: 'eng-2', behavior_profile_id: 'prof-a',
    efforts: [], default_effort: '', supports_mid_turn_steer: false, vision: false
  }
];

let sessionsById = {
  's-1': {
    id: 's-1', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
    accent_token: 'aqua', title: 'Primary Session', mode: 'act', unattended_mode: false,
    source: 'web', active_flow_run_id: null, flow_node_id: null,
    role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', effort: 'high',
    attention_state: 'idle', turn_count: 2, updated_at: 1000
  },
  's-2': {
    id: 's-2', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
    accent_token: 'aqua', title: 'Secondary Session', mode: 'act', unattended_mode: false,
    source: 'web', active_flow_run_id: null, flow_node_id: null,
    role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', effort: 'high',
    attention_state: 'idle', turn_count: 1, updated_at: 950
  },
  's-mid': {
    id: 's-mid', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
    accent_token: 'aqua', title: 'Mid-Stream Session', mode: 'act', unattended_mode: false,
    source: 'web', active_flow_run_id: null, flow_node_id: null,
    role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', effort: 'high',
    attention_state: 'running', turn_count: 3, updated_at: 990
  }
};

let sessionDetailsById = {
  's-1': { events: [], checkpoints: [], prompt_queue: [], handoff_card: null, active_turn: null },
  's-2': { events: [], checkpoints: [], prompt_queue: [], handoff_card: null, active_turn: null },
  's-mid': { events: [], checkpoints: [], prompt_queue: [], handoff_card: null, active_turn: null }
};

let fetchHook = null;

function buildBootstrapResp() {
  const all = Object.values(sessionsById).map(cloneObj);
  const active_now = all.filter(s => s.attention_state === 'running' || s.attention_state === 'waiting_exec');
  const needs_attention = all.filter(s => s.attention_state === 'handoff' || s.attention_state === 'blocked' || s.attention_state === 'errored');
  const recent = all.filter(s => !active_now.some(x => x.id === s.id) && !needs_attention.some(x => x.id === s.id));
  return {
    projects: [{ id: 'proj-a', monogram: 'ALP', display_name: 'alpha', accent_token: 'aqua', pinned_rank: 1, session_count: all.length, needs_attention_count: needs_attention.length }],
    general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
    workers_summary: { warm: 2, max_warm: 3, running: active_now.length },
    quota: [{ allowed: true, bucket: 'default', remaining_ratio: 0.9, quota_warning: false }],
    offload_leases: [],
    available_models: cloneObj(fixtureAvailableModels),
    sessions: { needs_attention, active_now, recent },
    active_flows: [],
    events_delta: [],
    latest_seq: 10
  };
}

class FakeWS {
  constructor(url) {
    calls.push({ kind: 'ws', url });
    this.url = url;
    this.readyState = 1;
    this.closedCount = 0;
    this.handlers = {};
    wsInstances.push(this);
  }
  addEventListener(ev, fn) {
    this.handlers[ev] = this.handlers[ev] || [];
    this.handlers[ev].push(fn);
  }
  emit(ev, payload) {
    (this.handlers[ev] || []).forEach(fn => fn(payload));
  }
  close() {
    this.closedCount++;
    this.readyState = 3;
    this.emit('close', {});
  }
}
FakeWS.CONNECTING = 0;
FakeWS.OPEN = 1;
FakeWS.CLOSED = 3;

const ctx = {
  console, URLSearchParams, AbortController, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
  localStorage: {
    getItem: (k) => (storageMap.has(k) ? storageMap.get(k) : null),
    setItem: (k, v) => { storageMap.set(k, String(v)); },
    removeItem: (k) => { storageMap.delete(k); }
  },
  navigator: {
    language: 'en-US',
    languages: ['en-US'],
    clipboard: { writeText: async () => {} }
  },
  WebSocket: FakeWS,
  IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
  setTimeout: (fn, ms) => { const id = nextTimer++; pendingTimers.push({ id, fn, ms }); return id; },
  clearTimeout: (id) => { pendingTimers = pendingTimers.filter(t => t.id !== id); },
  setInterval: () => 1,
  clearInterval: () => {},
  fetch: async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    const body = opts && opts.body;
    calls.push({ kind: 'fetch', method, url, body });
    if (fetchHook) {
      const hookRes = fetchHook(url, opts, method, body);
      if (hookRes !== undefined) {
        return hookRes;
      }
    }
    if (url.startsWith('/api/v1/bootstrap')) {
      return makeResp(200, buildBootstrapResp());
    }
    if (url === '/api/v1/ops' && method === 'GET') {
      return makeResp(200, {
        incidents: [], reversible_facts: [], knowledge_proposals: [],
        knowledge_flags: { stale_terms: [], grandfathered_skills: [] },
        engine_inspector: {
          engines: {
            'eng-1': { Command: 'fake-acp', SupportsMidTurnSteer: true },
            'eng-2': { Command: 'fake-acp-2', SupportsMidTurnSteer: false }
          },
          routing: { Roles: { implementer: { Engine: 'eng-1', Model: 'model-a', BehaviorProfile: 'prof-a' } } },
          profiles: { 'prof-a': { EditStrategy: { Mode: 'fuzzy_4stage', MaxSingleEditLines: 80 } } },
          audits: {},
          available_models: cloneObj(fixtureAvailableModels)
        }
      });
    }
    const sessMatch = url.match(/^\/api\/v1\/sessions\/([^/?]+)\?/);
    if (sessMatch && method === 'GET') {
      const sid = decodeURIComponent(sessMatch[1]);
      const sess = sessionsById[sid] || { ...sessionsById['s-1'], id: sid };
      const det = sessionDetailsById[sid] || { events: [], checkpoints: [], prompt_queue: [], handoff_card: null, active_turn: null };
      return makeResp(200, {
        session: cloneObj(sess),
        events: cloneObj(det.events || []),
        has_more: false,
        oldest_seq: (det.events && det.events.length > 0) ? det.events[0].seq : 0,
        checkpoints: cloneObj(det.checkpoints || []),
        prompt_queue: cloneObj(det.prompt_queue || []),
        handoff_card: cloneObj(det.handoff_card || null),
        active_turn: cloneObj(det.active_turn || null)
      });
    }
    if (url.endsWith('/evidence') && method === 'GET') {
      return makeResp(404, { error: { code: 'not_found', message: 'none' } });
    }
    if (url.endsWith('/messages') && method === 'POST') {
      const parsed = JSON.parse(body || '{}');
      return makeResp(202, { delivery: parsed.delivery || 'send', status: 'accepted', event_seq: 50 });
    }
    if (url.endsWith('/stop') && method === 'POST') {
      return makeResp(200, { stopped: true });
    }
    if (url === '/api/v1/workers/stop-all' && method === 'POST') {
      const parsed = JSON.parse(body || '{}');
      if (parsed.arm) return makeResp(202, { confirm_token: 'tok-stop-all-1', expires_in_sec: 30, active_workers: 2 });
      return makeResp(200, { stopped: true, stopped_workers: 2 });
    }
    if (url === '/api/v1/blobs' && method === 'POST') {
      return makeResp(200, { sha256: 'b'.repeat(64) });
    }
    return makeResp(200, {});
  },
  document: {
    readyState: 'complete',
    documentElement: docRoot,
    body: { classList: makeClassList() },
    getElementById: getEl,
    querySelectorAll: () => [],
    addEventListener: (ev, fn) => { listeners[ev] = listeners[ev] || []; listeners[ev].push(fn); }
  },
  window: {
    innerWidth: 1280, innerHeight: 800,
    location: { protocol: 'http:', host: '127.0.0.1:8790', hash: '' },
    history: { replaceState() {} },
    matchMedia: () => ({ matches: false, addEventListener() {}, removeEventListener() {} }),
    visualViewport: { height: 800, addEventListener() {} },
    addEventListener() {}
  }
};

vm.createContext(ctx);
for (const scriptPath of scriptFiles) {
  vm.runInContext(fs.readFileSync(scriptPath, 'utf8'), ctx, { filename: scriptPath });
}

async function flush(ticks = 16) {
  for (let i = 0; i < ticks; i++) {
    await new Promise(r => setImmediate(r));
  }
}

(async () => {
  await flush(18);
  const AceLab = ctx.window.AceLab;
  const clickHandlers = listeners.click || [];
  const clickAction = (dataset) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-action]' ? { dataset } : null }
  }));
  const pressChatEnter = () => {
    let prevented = false;
    getEl('chat-in').dispatch('keydown', {
      key: 'Enter', shiftKey: false, altKey: false, ctrlKey: false, metaKey: false, isComposing: false,
      preventDefault() { prevented = true; }
    });
    return prevented;
  };

  await AceLab.selectSession('s-1');
  await flush(8);
  assert.strictEqual(AceLab.state.currentSessionId, 's-1', 'precondition: s-1 selected');
  assert.strictEqual(AceLab.isSessionBusy(AceLab.state.currentSession), false, 'precondition: s-1 is idle');

  // C1: Idle send sets isSessionBusy===true at T+0ms, renders Stop/Steer,
  //     2nd rapid Enter submits as steer (not send), split-send closes when !running.
  {
    const post1Def = makeDeferred();
    const post2Def = makeDeferred();
    const msgPosts = [];
    fetchHook = (url, opts, method, body) => {
      if (url === '/api/v1/sessions/s-1/messages' && method === 'POST') {
        const parsed = JSON.parse(body || '{}');
        msgPosts.push(parsed);
        return msgPosts.length === 1 ? post1Def.promise : post2Def.promise;
      }
      return undefined;
    };

    const chatIn = getEl('chat-in');
    chatIn.value = 'First turn prompt';
    assert.strictEqual(pressChatEnter(), true, 'C1: 1st Enter calls preventDefault');

    // Synchronously at T+0ms (before POST #1 resolves):
    assert.strictEqual(AceLab.isSessionBusy(AceLab.state.currentSession), true, 'C1: isSessionBusy(sess) === true immediately at T+0ms');
    assert(AceLab.state.liveTurns['s-1'] && AceLab.state.liveTurns['s-1'].phase === 'starting', 'C1: optimistic liveTurn seeded at T+0ms');
    assert(getEl('state-action-btns').innerHTML.includes('data-action="stop-session"'), 'C1: empty input renders Stop action at T+0ms');
    assert.strictEqual(msgPosts.length, 1, 'C1: 1st POST fired immediately');
    assert.strictEqual(msgPosts[0].delivery, 'send', 'C1: 1st POST delivery is send');

    chatIn.value = 'Rapid steer message';
    chatIn.dispatch('input', {});
    const busyDeskHTML = getEl('state-action-btns').innerHTML;
    assert(busyDeskHTML.includes('data-delivery="steer"'), 'C1: non-empty input renders Steer action while busy at T+0ms');
    assert(busyDeskHTML.includes('data-action="open-split-menu"'), 'C1: non-empty input renders split-send menu button');
    assert(busyDeskHTML.includes('data-action="stop-session"'), 'C1: non-empty input renders Stop action');

    assert.strictEqual(pressChatEnter(), true, 'C1: 2nd Enter calls preventDefault');
    assert.strictEqual(msgPosts.length, 2, 'C1: 2nd rapid POST fired');
    assert.strictEqual(msgPosts[1].delivery, 'steer', 'C1: 2nd rapid Enter submits as steer, not send');
    assert.strictEqual(msgPosts[1].content, 'Rapid steer message', 'C1: 2nd rapid POST carries exact text');

    clickAction({ action: 'open-split-menu' });
    assert(AceLab.state.popover && AceLab.state.popover.kind === 'split-send', 'C1: split-send popover opened while running');
    assert.strictEqual(getEl('popover-host').hidden, false, 'C1: popover-host visible for split-send');

    delete AceLab.state.liveTurns['s-1'];
    AceLab.state.currentSession.attention_state = 'idle';
    AceLab.renderComposerActions();
    assert.strictEqual(AceLab.state.popover, null, 'C1: split-send popover closes when !running');
    assert.strictEqual(getEl('popover-host').hidden, true, 'C1: popover-host hidden when !running');
    assert(getEl('state-action-btns').innerHTML.includes('data-delivery="send"'), 'C1: composer reverts to Send when !running');

    post1Def.resolve(makeResp(202, { delivery: 'send', status: 'accepted', event_seq: 11 }));
    post2Def.resolve(makeResp(202, { delivery: 'steer', status: 'accepted', event_seq: 12 }));
    await flush(12);
    fetchHook = null;
    AceLab.state.optimisticMessages = [];
    delete AceLab.state.liveTurns['s-1'];
  }

  // C2: Lazy draft double-submit awaits single POST /api/v1/sessions and sends
  //     2nd message to created.id; switching away mid-flight does NOT hijack
  //     state.currentSessionId; cancelling in-flight draft triggers POST /stop
  //     without hijacking UI.
  {
    AceLab.startLazyDraft('proj-a', true);
    const createDef = makeDeferred();
    let createPosts = 0;
    const followUpPosts = [];
    fetchHook = (url, opts, method, body) => {
      if (url === '/api/v1/sessions' && method === 'POST') {
        createPosts++;
        return createDef.promise;
      }
      if (url === '/api/v1/sessions/s-draft-1/messages' && method === 'POST') {
        followUpPosts.push(JSON.parse(body || '{}'));
        return makeResp(202, { delivery: 'steer', status: 'accepted', event_seq: 21 });
      }
      return undefined;
    };

    const chatIn = getEl('chat-in');
    chatIn.value = 'Draft message one';
    pressChatEnter();
    assert.strictEqual(createPosts, 1, 'C2a: 1st submit fires 1 POST /api/v1/sessions');
    assert.strictEqual(AceLab.isDraftCreating(AceLab.state.draft), true, 'C2a: draft marked creating');

    chatIn.value = 'Draft message two';
    pressChatEnter();
    assert.strictEqual(createPosts, 1, 'C2a: 2nd rapid submit must NOT duplicate POST /api/v1/sessions');
    assert.strictEqual(followUpPosts.length, 0, 'C2a: 2nd submit waits for POST /api/v1/sessions to resolve');

    const created1 = { ...sessionsById['s-1'], id: 's-draft-1', title: 'Draft message one', attention_state: 'running', turn_count: 1 };
    sessionsById['s-draft-1'] = created1;
    sessionDetailsById['s-draft-1'] = { events: [], checkpoints: [], prompt_queue: [], handoff_card: null, active_turn: null };
    createDef.resolve(makeResp(201, created1));
    await flush(16);

    assert.strictEqual(createPosts, 1, 'C2a: total POST /api/v1/sessions remains strictly 1');
    assert.strictEqual(followUpPosts.length, 1, 'C2a: 2nd message sent to created.id after creation resolves');
    assert.strictEqual(followUpPosts[0].content, 'Draft message two', 'C2a: 2nd message text preserved');
    assert.strictEqual(followUpPosts[0].delivery, 'steer', 'C2a: 2nd message sent as steer');

    // C2b: Switching away from draft mid-flight does NOT hijack state.currentSessionId
    AceLab.startLazyDraft('proj-a', true);
    const createDef2 = makeDeferred();
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions' && method === 'POST') return createDef2.promise;
      return undefined;
    };
    chatIn.value = 'Draft switched away';
    pressChatEnter();
    await AceLab.selectSession('s-2');
    await flush(8);
    assert.strictEqual(AceLab.state.currentSessionId, 's-2', 'C2b: switched to s-2 mid-flight');

    const created2 = { ...sessionsById['s-1'], id: 's-draft-2', title: 'Draft switched away', attention_state: 'running', turn_count: 1 };
    sessionsById['s-draft-2'] = created2;
    createDef2.resolve(makeResp(201, created2));
    await flush(16);
    assert.strictEqual(AceLab.state.currentSessionId, 's-2', 'C2b: resolving POST /sessions must NOT hijack state.currentSessionId');
    assert.strictEqual(AceLab.state.currentSession.id, 's-2', 'C2b: currentSession remains s-2');

    // C2c: Cancelling in-flight draft triggers POST /stop without hijacking UI
    AceLab.startLazyDraft('proj-a', true);
    const draft3Id = AceLab.state.draft.id;
    const createDef3 = makeDeferred();
    let draft3Stops = 0;
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions' && method === 'POST') return createDef3.promise;
      if (url === '/api/v1/sessions/s-draft-3/stop' && method === 'POST') {
        draft3Stops++;
        return makeResp(200, { stopped: true });
      }
      return undefined;
    };
    chatIn.value = 'Draft to cancel';
    pressChatEnter();
    clickAction({ action: 'stop-session' });
    assert(AceLab.state.cancelledDraftIds.has(draft3Id), 'C2c: stop-session marks in-flight draftId cancelled');
    assert(getEl('state-action-btns').innerHTML.includes('Stopping'), 'C2c: composer renders Stopping label while cancelling draft');

    const created3 = { ...sessionsById['s-1'], id: 's-draft-3', title: 'Draft to cancel', attention_state: 'running', turn_count: 1 };
    sessionsById['s-draft-3'] = created3;
    createDef3.resolve(makeResp(201, created3));
    await flush(16);
    assert.strictEqual(draft3Stops, 1, 'C2c: cancelling in-flight draft triggers exactly 1 POST /api/v1/sessions/s-draft-3/stop');
    assert.notStrictEqual(AceLab.state.currentSessionId, 's-draft-3', 'C2c: cancelling draft does NOT hijack currentSessionId to created.id');
    assert(AceLab.state.draft && AceLab.state.draft.id === draft3Id, 'C2c: UI stays on draft without hijacking');
    assert.strictEqual(AceLab.state.cancelledDraftIds.has(draft3Id), false, 'C2c: cancelledDraftIds cleaned up after stop');

    delete sessionsById['s-draft-1'];
    delete sessionsById['s-draft-2'];
    delete sessionsById['s-draft-3'];
    fetchHook = null;
  }

  // C3: Clearing attachments & composer input synchronously at T+0ms preserves
  //     newly typed text/uploads made while POST /messages is in-flight.
  {
    await AceLab.selectSession('s-1');
    await flush(8);
    AceLab.state.optimisticMessages = [];
    delete AceLab.state.liveTurns['s-1'];

    const postOkDef = makeDeferred();
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1/messages' && method === 'POST') return postOkDef.promise;
      return undefined;
    };

    const chatIn = getEl('chat-in');
    chatIn.value = 'Message with attachment';
    AceLab.state.attachments = [{ sha256: 'a'.repeat(64), label: 'a.png' }];
    AceLab.syncActiveComposerToState();

    AceLab.sendComposerMessage('send');
    assert.strictEqual(chatIn.value, '', 'C3: composer input cleared synchronously at T+0ms');
    assert.strictEqual(AceLab.state.attachments.length, 0, 'C3: attachments cleared synchronously at T+0ms');
    assert.strictEqual(getEl('attachment-strip').hidden, true, 'C3: attachment strip hidden at T+0ms');
    assert.strictEqual(AceLab.getSessionComposerInput('s-1').text, '', 'C3: persisted composer buffer cleared at T+0ms');

    chatIn.value = 'Newly typed while in flight';
    await AceLab.uploadAttachments([{ name: 'b.png', type: 'image/png' }]);
    assert.strictEqual(AceLab.state.attachments.length, 1, 'C3: new upload attached mid-flight');

    postOkDef.resolve(makeResp(202, { delivery: 'send', status: 'accepted', event_seq: 31 }));
    await flush(12);
    assert.strictEqual(chatIn.value, 'Newly typed while in flight', 'C3: newly typed text preserved after POST succeeds');
    assert.strictEqual(AceLab.state.attachments.length, 1, 'C3: newly uploaded attachment preserved after POST succeeds');
    assert.strictEqual(AceLab.state.attachments[0].sha256, 'b'.repeat(64), 'C3: exact new attachment hash preserved');

    delete AceLab.state.liveTurns['s-1'];
    const postFailDef = makeDeferred();
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1/messages' && method === 'POST') return postFailDef.promise;
      return undefined;
    };
    AceLab.sendComposerMessage('send');
    chatIn.value = 'Draft typed before 500';
    AceLab.state.attachments = [{ sha256: 'c'.repeat(64), label: 'c.png' }];
    postFailDef.resolve(makeResp(500, { error: { code: 'internal', message: 'boom' } }));
    await flush(12);
    assert.strictEqual(chatIn.value, 'Draft typed before 500', 'C3 fail-case: failed POST does NOT overwrite newly typed text');
    assert.strictEqual(AceLab.state.attachments.length, 1, 'C3 fail-case: failed POST does NOT overwrite newly uploaded attachments');
    assert.strictEqual(AceLab.state.attachments[0].sha256, 'c'.repeat(64), 'C3 fail-case: exact new attachment kept');

    chatIn.value = '';
    AceLab.state.attachments = [];
    AceLab.state.optimisticMessages = [];
    delete AceLab.state.liveTurns['s-1'];
    fetchHook = null;
  }

  // C4: send -> queue removes fake T+0ms _optimisticClientId liveTurn
  //     (lastUpdateSeq === 0); hydrateActiveTurn(sid, null) clears liveTurns[sid] on waiting_exec.
  {
    await AceLab.selectSession('s-1');
    await flush(8);
    AceLab.state.promptQueue = [];
    AceLab.state.optimisticMessages = [];
    delete AceLab.state.liveTurns['s-1'];

    const queueDef = makeDeferred();
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1/messages' && method === 'POST') return queueDef.promise;
      return undefined;
    };

    getEl('chat-in').value = 'Server downgraded to queue';
    AceLab.sendComposerMessage('send');
    assert(AceLab.state.liveTurns['s-1'] && AceLab.state.liveTurns['s-1']._optimisticClientId, 'C4a: T+0ms optimistic liveTurn created');
    assert.strictEqual(AceLab.state.liveTurns['s-1'].lastUpdateSeq, 0, 'C4a: T+0ms liveTurn has lastUpdateSeq === 0');

    queueDef.resolve(makeResp(202, { delivery: 'queue', queue_id: 'q-c4-1' }));
    await flush(12);
    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'C4a: send -> queue removes fake T+0ms _optimisticClientId liveTurn');
    assert.strictEqual(getEl('live-turn-node').hidden, true, 'C4a: #live-turn-node hidden after fake liveTurn removal');
    assert.strictEqual(AceLab.state.promptQueue.length, 1, 'C4a: queued item added to promptQueue');
    assert.strictEqual(AceLab.state.promptQueue[0].id, 'q-c4-1', 'C4a: queued item id matches');
    fetchHook = null;

    AceLab.state.currentSession.attention_state = 'waiting_exec';
    AceLab.state.optimisticMessages = [{ clientId: 'cli-we-1', sessionId: 's-1', text: 'x', delivery: 'send', status: 'sending' }];
    const weLive = AceLab.createLiveTurnState('s-1', 3, Date.now(), 0, { hydratedBase: false });
    weLive._optimisticClientId = 'cli-we-1';
    AceLab.state.liveTurns['s-1'] = weLive;
    AceLab.patchLiveTurnNode();
    assert.strictEqual(getEl('live-turn-node').hidden, false, 'C4b: precondition liveTurn visible');

    AceLab.hydrateActiveTurn('s-1', null);
    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'C4b: hydrateActiveTurn(sid, null) clears liveTurns[sid] on waiting_exec');
    assert.strictEqual(getEl('live-turn-node').hidden, true, 'C4b: #live-turn-node hidden on waiting_exec');
    assert.strictEqual(AceLab.isSessionBusy(AceLab.state.currentSession), true, 'C4b: waiting_exec still reports isSessionBusy === true');
    assert(getEl('state-action-btns').innerHTML.includes('data-action="stop-session"'), 'C4b: composer keeps Stop button during waiting_exec');

    AceLab.state.currentSession.attention_state = 'idle';
    AceLab.state.optimisticMessages = [];
    AceLab.state.promptQueue = [];
  }

  // C5: Fast-dequeue race prevents ghost [Queued] item via dequeuedQueueIds on
  //     real server { queue_id } wire payload (without synthetic client_id) and
  //     never consumes an unrelated __draft__ optimistic bubble;
  //     cross-tab reconcileOptimisticUserEvent with non-empty unknown client_id
  //     does NOT fall through to text match and delete another tab's bubble.
  {
    await AceLab.selectSession('s-1');
    await flush(8);
    AceLab.state.promptQueue = [];
    AceLab.state.optimisticMessages = [
      { clientId: 'cli-unrelated-draft', sessionId: '__draft__', draftId: 'draft-other', text: 'Fast dequeue race prompt', delivery: 'send', status: 'sending' }
    ];
    AceLab.state.currentSession.attention_state = 'running';

    const fastDef = makeDeferred();
    let capturedClientId = '';
    fetchHook = (url, opts, method, body) => {
      if (url === '/api/v1/sessions/s-1/messages' && method === 'POST') {
        capturedClientId = JSON.parse(body || '{}').client_id || '';
        return fastDef.promise;
      }
      return undefined;
    };

    getEl('chat-in').value = 'Fast dequeue race prompt';
    AceLab.sendComposerMessage('queue');
    assert(capturedClientId, 'C5a: client_id sent in POST /messages');
    assert.strictEqual(AceLab.state.optimisticMessages.length, 2, 'C5a: both unrelated __draft__ and queued s-1 optimistic entries present');

    // Real server dequeued user_message payload carries only { queue_id } (no synthetic client_id).
    AceLab.ingestEvent({
      seq: 201, session_id: 's-1', turn_seq: 3, kind: 'user_message',
      summary: 'Fast dequeue race prompt',
      payload: JSON.stringify({ queue_id: 'q-fast-201' })
    }, false);
    assert(AceLab.state.dequeuedQueueIds.has('q-fast-201'), 'C5a: user_message records queue_id in dequeuedQueueIds');
    assert.strictEqual(AceLab.state.optimisticMessages.length, 1, 'C5a: real {queue_id} frame reconciles only matching s-1 queued bubble');
    assert.strictEqual(AceLab.state.optimisticMessages[0].clientId, 'cli-unrelated-draft', 'C5a: unrelated __draft__ optimistic bubble is NEVER consumed');
    assert.strictEqual(AceLab.state.optimisticMessages[0].sessionId, '__draft__', 'C5a: preserved bubble remains __draft__');

    fastDef.resolve(makeResp(202, { delivery: 'queue', queue_id: 'q-fast-201' }));
    await flush(12);
    assert.strictEqual(AceLab.state.promptQueue.length, 0, 'C5a: fast-dequeue race must NOT add ghost [Queued] item to promptQueue');
    assert(!getEl('queued-strip').innerHTML.includes('Fast dequeue race prompt'), 'C5a: #queued-strip has no ghost item');
    assert(!getEl('timeline-host').innerHTML.includes('[Queued] Fast dequeue race prompt'), 'C5a: timeline has no ghost [Queued] bubble');
    assert.strictEqual(AceLab.state.optimisticMessages.length, 1, 'C5a: unrelated __draft__ bubble still intact after POST resolves');
    assert.strictEqual(AceLab.state.optimisticMessages[0].clientId, 'cli-unrelated-draft', 'C5a: exact __draft__ bubble preserved');
    AceLab.state.optimisticMessages = [];
    fetchHook = null;

    AceLab.state.optimisticMessages = [
      { clientId: 'cli-tab-A-1', sessionId: 's-1', text: 'Identical prompt', delivery: 'send', status: 'sending' }
    ];
    AceLab.reconcileOptimisticUserEvent('s-1', 'Identical prompt', JSON.stringify({ client_id: 'cli-tab-B-999' }));
    assert.strictEqual(AceLab.state.optimisticMessages.length, 1, 'C5b: unknown non-empty client_id must NOT fall through to text match');
    assert.strictEqual(AceLab.state.optimisticMessages[0].clientId, 'cli-tab-A-1', 'C5b: tab A optimistic bubble preserved');

    AceLab.reconcileOptimisticUserEvent('s-1', 'Identical prompt', JSON.stringify({ client_id: 'cli-tab-A-1' }));
    assert.strictEqual(AceLab.state.optimisticMessages.length, 0, 'C5b: matching client_id reconciles optimistic bubble');
    AceLab.state.currentSession.attention_state = 'idle';
  }

  // C6: Post-stop in-flight WS stream_delta for turnSeq <= stoppedTurnSeqs[sid]
  //     or while stoppingSessions.has(sid) is dropped and NEVER resurrects liveTurns[sid].
  {
    sessionsById['s-1'].attention_state = 'running';
    sessionsById['s-1'].turn_count = 5;
    await AceLab.selectSession('s-1');
    await flush(8);
    AceLab.state.liveTurns['s-1'] = AceLab.createLiveTurnState('s-1', 5, Date.now(), 2, { hydratedBase: true });
    AceLab.state.liveTurns['s-1'].text = 'Streaming before stop';

    const stopDef = makeDeferred();
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1/stop' && method === 'POST') return stopDef.promise;
      return undefined;
    };

    const stopPromise = AceLab.stopSession('s-1');
    assert(AceLab.state.stoppingSessions.has('s-1'), 'C6: stoppingSessions contains s-1 while /stop is in-flight');

    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-1', turn_seq: 5,
      payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 3, text: ' zombie-during-stop' })
    }), false, 'C6: delta dropped while stoppingSessions.has(sid)');
    assert.strictEqual(AceLab.state.liveTurns['s-1'].text, 'Streaming before stop', 'C6: liveTurn unmutated while stopping');

    sessionsById['s-1'].attention_state = 'idle';
    stopDef.resolve(makeResp(200, { stopped: true }));
    await stopPromise;
    await flush(8);

    assert.strictEqual(AceLab.state.stoppingSessions.has('s-1'), false, 'C6: stoppingSessions cleared after /stop resolves');
    assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-1'], 5, 'C6: stoppedTurnSeqs[s-1] recorded as 5');
    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'C6: liveTurns[s-1] deleted on stop');

    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-1', turn_seq: 5,
      payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 4, text: 'late zombie' })
    }), false, 'C6: text_delta for turnSeq === stoppedTurnSeqs dropped');
    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-1', turn_seq: 4,
      payload: JSON.stringify({ delta_kind: 'thought_delta', update_seq: 5, text: 'older zombie' })
    }), false, 'C6: thought_delta for turnSeq < stoppedTurnSeqs dropped');
    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-1', turn_seq: 5,
      payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 6 })
    }), false, 'C6: stale turn_start for turnSeq === stoppedTurnSeqs dropped');
    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'C6: liveTurns[s-1] NEVER resurrected by post-stop deltas');
    assert.strictEqual(getEl('live-turn-node').hidden, true, 'C6: #live-turn-node remains hidden');

    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-1', turn_seq: 6,
      payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 })
    }), true, 'C6: newer turn_seq 6 turn_start accepted');
    assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-1'], undefined, 'C6: stoppedTurnSeqs cleared by newer turn');
    assert(AceLab.state.liveTurns['s-1'] && AceLab.state.liveTurns['s-1'].turnSeq === 6, 'C6: new turn 6 liveTurn created');
    delete AceLab.state.liveTurns['s-1'];
    fetchHook = null;
  }

  // C7: handleStopAll clears liveTurns and triggers sync; runLoadBootstrapOnce
  //     clears orphaned non-in-flight liveTurns when server reports idle;
  //     stop-specific closes ctx-session immediately and does NOT clobber a newly opened popover.
  {
    sessionsById['s-1'].attention_state = 'running';
    sessionsById['s-1'].turn_count = 7;
    sessionsById['s-2'].attention_state = 'running';
    sessionsById['s-2'].turn_count = 2;
    await AceLab.selectSession('s-1');
    await flush(8);

    AceLab.state.liveTurns['s-1'] = AceLab.createLiveTurnState('s-1', 7, Date.now(), 4, { hydratedBase: true });
    AceLab.state.liveTurns['s-2'] = AceLab.createLiveTurnState('s-2', 2, Date.now(), 2, { hydratedBase: true });
    AceLab.patchLiveTurnNode();

    const bootBeforeStopAll = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length;
    const syncBeforeStopAll = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/sessions/s-1?after_seq=')).length;

    AceLab.openWorkersPopover(getEl('top-workers-btn'));
    await AceLab.handleStopAll();
    assert.strictEqual(AceLab.state.stopAllToken, 'tok-stop-all-1', 'C7a: 1st handleStopAll arms token');

    sessionsById['s-1'].attention_state = 'idle';
    sessionsById['s-2'].attention_state = 'idle';
    await AceLab.handleStopAll();
    await flush(10);

    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'C7a: handleStopAll clears liveTurns[s-1]');
    assert.strictEqual(AceLab.state.liveTurns['s-2'], undefined, 'C7a: handleStopAll clears liveTurns[s-2]');
    assert(AceLab.state.stoppedTurnSeqs['s-1'] >= 7, 'C7a: handleStopAll records stoppedTurnSeqs[s-1]');
    assert.strictEqual(getEl('live-turn-node').hidden, true, 'C7a: #live-turn-node hidden after handleStopAll');
    assert(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length > bootBeforeStopAll, 'C7a: handleStopAll triggers loadBootstrap');
    assert(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/sessions/s-1?after_seq=')).length > syncBeforeStopAll, 'C7a: handleStopAll triggers syncCurrentSessionState');

    sessionsById['s-1'].attention_state = 'idle';
    sessionsById['s-1'].turn_count = 7;
    AceLab.state.liveTurns['s-1'] = AceLab.createLiveTurnState('s-1', 7, Date.now(), 9, { hydratedBase: true });
    AceLab.state.optimisticMessages = [{ clientId: 'cli-inflight-s2', sessionId: 's-2', text: 'sending', delivery: 'send', status: 'sending' }];
    const s2OptLive = AceLab.createLiveTurnState('s-2', 2, Date.now(), 0, { hydratedBase: false });
    s2OptLive._optimisticClientId = 'cli-inflight-s2';
    AceLab.state.liveTurns['s-2'] = s2OptLive;

    await AceLab.loadBootstrap(true);
    await flush(8);
    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'C7b: runLoadBootstrapOnce clears orphaned non-in-flight liveTurn on idle');
    assert(AceLab.state.liveTurns['s-2'] && AceLab.state.liveTurns['s-2']._optimisticClientId === 'cli-inflight-s2', 'C7b: in-flight optimistic liveTurn preserved across bootstrap');
    delete AceLab.state.liveTurns['s-2'];
    AceLab.state.optimisticMessages = [];

    const stopSpecDef = makeDeferred();
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-2/stop' && method === 'POST') return stopSpecDef.promise;
      return undefined;
    };
    AceLab.openSessionContextMenu('s-2', { x: 40, y: 40 });
    assert(AceLab.state.popover && AceLab.state.popover.kind === 'ctx-session', 'C7c: ctx-session popover open');
    clickAction({ action: 'stop-specific', sid: 's-2' });
    assert.strictEqual(AceLab.state.popover, null, 'C7c: stop-specific closes ctx-session immediately');

    AceLab.openPopover('model-picker', '<div>models</div>', { anchorEl: getEl('model-btn') });
    stopSpecDef.resolve(makeResp(200, { stopped: true }));
    await flush(12);
    assert(AceLab.state.popover && AceLab.state.popover.kind === 'model-picker', 'C7c: stop-specific completion does NOT clobber newly opened popover');
    AceLab.closePopover(false);

    const stopSpecDef2 = makeDeferred();
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-2/stop' && method === 'POST') return stopSpecDef2.promise;
      return undefined;
    };
    AceLab.openPopover('workers', '<div>workers</div>', { anchorEl: getEl('top-workers-btn') });
    clickAction({ action: 'stop-specific', sid: 's-2' });
    AceLab.openPopover('model-picker', '<div>models</div>', { anchorEl: getEl('model-btn') });
    stopSpecDef2.resolve(makeResp(200, { stopped: true }));
    await flush(12);
    assert(AceLab.state.popover && AceLab.state.popover.kind === 'model-picker', 'C7c: workers stop-specific does NOT clobber replacement popover');
    AceLab.closePopover(false);
    fetchHook = null;
  }

  // C8: cancel-queued on 404 syncs without restoring stale prevQueue, and
  //     guards against cross-session clobber if user switched sessions mid-flight.
  {
    await AceLab.selectSession('s-1');
    await flush(8);
    AceLab.state.promptQueue = [
      { id: 'q-c8-404', content: 'Already dequeued on server' },
      { id: 'q-c8-keep', content: 'Still queued' }
    ];
    sessionDetailsById['s-1'].prompt_queue = [{ id: 'q-c8-keep', content: 'Still queued' }];

    const syncBefore404 = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/sessions/s-1?after_seq=')).length;
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1/queue/q-c8-404' && method === 'DELETE') {
        return makeResp(404, { error: { code: 'not_found', message: 'already dequeued' } });
      }
      return undefined;
    };

    clickAction({ action: 'cancel-queued', qid: 'q-c8-404', idx: '0' });
    await flush(14);
    assert(AceLab.state.dequeuedQueueIds.has('q-c8-404'), 'C8a: 404 records qid in dequeuedQueueIds');
    assert.strictEqual(AceLab.state.promptQueue.length, 1, 'C8a: 404 does NOT restore stale cancelled item');
    assert.strictEqual(AceLab.state.promptQueue[0].id, 'q-c8-keep', 'C8a: remaining queue item intact');
    assert(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/sessions/s-1?after_seq=')).length > syncBefore404, 'C8a: 404 triggers syncCurrentSessionState');

    AceLab.state.promptQueue = [{ id: 'q-c8-s1-err', content: 'S1 item failing' }];
    sessionDetailsById['s-2'].prompt_queue = [{ id: 'q-c8-s2-own', content: 'S2 own item' }];
    const delFailDef = makeDeferred();
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1/queue/q-c8-s1-err' && method === 'DELETE') return delFailDef.promise;
      return undefined;
    };

    clickAction({ action: 'cancel-queued', qid: 'q-c8-s1-err', idx: '0' });
    await AceLab.selectSession('s-2');
    await flush(8);
    assert.strictEqual(AceLab.state.currentSessionId, 's-2', 'C8b: switched to s-2 mid-flight');
    assert.strictEqual(AceLab.state.promptQueue.length, 1, 'C8b: s-2 has its own queue item');

    delFailDef.resolve(makeResp(500, { error: { code: 'internal', message: 'delete failed' } }));
    await flush(12);
    assert.strictEqual(AceLab.state.currentSessionId, 's-2', 'C8b: still on s-2');
    assert.strictEqual(AceLab.state.promptQueue.length, 1, 'C8b: s-1 DELETE failure must NOT restore s-1 item onto s-2');
    assert.strictEqual(AceLab.state.promptQueue[0].id, 'q-c8-s2-own', 'C8b: s-2 queue uncorrupted');

    sessionDetailsById['s-1'].prompt_queue = [];
    sessionDetailsById['s-2'].prompt_queue = [];
    fetchHook = null;
  }

  // C9: Switching/reconnecting to a mid-stream session buffers pendingDeltas
  //     on !hydratedBase shell, hydrates active_turn snapshot (snapSeq=50),
  //     replays buffered deltas (51), and >= check preserves userPinned/expanded.
  {
    const midDef = makeDeferred();
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-mid?after_seq=0' && method === 'GET') return midDef.promise;
      return undefined;
    };

    const selMidPromise = AceLab.selectSession('s-mid');
    assert.strictEqual(AceLab.state.currentSessionId, 's-mid', 'C9: currentSessionId updated synchronously');
    assert.strictEqual(AceLab.state.liveTurns['s-mid'], undefined, 'C9: no liveTurn before mid-stream delta');

    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-mid', turn_seq: 3,
      payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 49, text: 'part-49 ' })
    }), true, 'C9: delta 49 creates !hydratedBase shell');
    assert.strictEqual(AceLab.state.liveTurns['s-mid'].hydratedBase, false, 'C9: mid-stream shell has hydratedBase === false');
    assert.strictEqual(AceLab.state.liveTurns['s-mid'].pendingDeltas.length, 1, 'C9: delta 49 buffered in pendingDeltas');

    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-mid', turn_seq: 3,
      payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 51, text: 'tail-51' })
    }), true, 'C9: delta 51 buffered in pendingDeltas');
    assert.strictEqual(AceLab.state.liveTurns['s-mid'].pendingDeltas.length, 2, 'C9: pendingDeltas holds both buffered frames');

    midDef.resolve(makeResp(200, {
      session: cloneObj(sessionsById['s-mid']),
      events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null,
      active_turn: {
        turn_seq: 3, update_seq: 50, phase: 'streaming', thinking: 'Reasoning base',
        steps: [{ kind: 'thinking', id: 'th-1', text: 'Reasoning base', thinking_ms: 400 }],
        text: 'Snapshot up to 50 '
      }
    }));
    await selMidPromise;
    await flush(8);

    const hydratedLive = AceLab.state.liveTurns['s-mid'];
    assert(hydratedLive, 'C9: liveTurn present after snapshot hydration');
    assert.strictEqual(hydratedLive.hydratedBase, true, 'C9: hydratedBase flipped to true');
    assert.strictEqual(hydratedLive.pendingDeltas.length, 0, 'C9: pendingDeltas drained after replay');
    assert.strictEqual(hydratedLive.lastUpdateSeq, 51, 'C9: replayed delta 51 advances lastUpdateSeq to 51');
    assert.strictEqual(hydratedLive.text, 'Snapshot up to 50 tail-51', 'C9: exact snapshot + delta 51 replay without duplicating delta 49');

    clickAction({ action: 'toggle-thinking', thinkKey: hydratedLive.id + '-th-1', stepId: 'th-1', live: '1' });
    const thStep = hydratedLive.steps.find(st => st && st.kind === 'thinking' && st.id === 'th-1');
    assert(thStep && thStep.userPinned === true && thStep.expanded === true, 'C9: user pinned & expanded thinking step');

    AceLab.hydrateActiveTurn('s-mid', {
      turn_seq: 3, update_seq: 51, phase: 'streaming',
      steps: [{ kind: 'thinking', id: 'th-1', text: 'Reasoning base', thinking_ms: 400 }],
      text: 'Snapshot up to 50 tail-51'
    });
    assert.strictEqual(AceLab.state.liveTurns['s-mid'], hydratedLive, 'C9: >= check (51 >= 51) returns early without replacing liveTurn');
    assert.strictEqual(thStep.userPinned, true, 'C9: userPinned preserved on equal snapSeq');
    assert.strictEqual(thStep.expanded, true, 'C9: expanded preserved on equal snapSeq');

    AceLab.hydrateActiveTurn('s-mid', {
      turn_seq: 3, update_seq: 52, phase: 'streaming',
      steps: [{ kind: 'thinking', id: 'th-1', text: 'Reasoning base', thinking_ms: 400 }],
      text: 'Snapshot up to 52'
    });
    const thStepAfter52 = AceLab.state.liveTurns['s-mid'].steps.find(st => st && st.kind === 'thinking' && st.id === 'th-1');
    assert(thStepAfter52 && thStepAfter52.userPinned === true && thStepAfter52.expanded === true, 'C9: newer snapshot also preserves userPinned & expanded');
    fetchHook = null;
  }

  // C10: selectSession synchronously clears old session state before await,
  //      populates seenSeqs/lastSeq, aborts stale response when startLazyDraft
  //      increments sessionLoadSeq++; ingestEvent does NOT delete a newer liveTurns[sid] on older turn_seq.
  {
    await AceLab.selectSession('s-1');
    await flush(8);
    AceLab.state.events = [{ seq: 15, session_id: 's-1', turn_seq: 1, kind: 'user_message', summary_text: 'old' }];
    AceLab.state.checkpoints = [{ turn_seq: 1 }];
    AceLab.state.promptQueue = [{ id: 'q-old', content: 'old q' }];
    AceLab.state.handoffCard = { id: 'card-old', status: 'pending', card: { title: 'Old', reason: 'Old', quick_replies: [] } };
    AceLab.state.evidence = { turn_seq: 1, manifest: { checks: [] } };
    AceLab.state.seenSeqs.add(15);

    const sel2Def = makeDeferred();
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-2?after_seq=0' && method === 'GET') return sel2Def.promise;
      return undefined;
    };

    const sel2Promise = AceLab.selectSession('s-2');
    assert.strictEqual(AceLab.state.currentSessionId, 's-2', 'C10a: currentSessionId updated synchronously');
    assert.strictEqual(AceLab.state.events.length, 0, 'C10a: old events cleared synchronously');
    assert.strictEqual(AceLab.state.checkpoints.length, 0, 'C10a: old checkpoints cleared synchronously');
    assert.strictEqual(AceLab.state.promptQueue.length, 0, 'C10a: old promptQueue cleared synchronously');
    assert.strictEqual(AceLab.state.handoffCard, null, 'C10a: old handoffCard cleared synchronously');
    assert.strictEqual(AceLab.state.evidence, null, 'C10a: old evidence cleared synchronously');
    assert.strictEqual(AceLab.state.seenSeqs.size, 0, 'C10a: seenSeqs cleared synchronously on session switch');

    sel2Def.resolve(makeResp(200, {
      session: cloneObj(sessionsById['s-2']),
      events: [
        { seq: 310, session_id: 's-2', turn_seq: 1, kind: 'user_message', summary_text: 'hello s2' },
        { seq: 311, session_id: 's-2', turn_seq: 1, kind: 'assistant_message', summary_text: 'reply s2' }
      ],
      has_more: false, oldest_seq: 310, checkpoints: [], prompt_queue: [], handoff_card: null, active_turn: null
    }));
    await sel2Promise;
    await flush(6);
    assert(AceLab.state.seenSeqs.has(310) && AceLab.state.seenSeqs.has(311), 'C10b: selectSession populates seenSeqs');
    assert(AceLab.state.lastSeq >= 311, 'C10b: selectSession advances lastSeq');
    assert.strictEqual(AceLab.ingestEvent({ seq: 311, session_id: 's-2', turn_seq: 1, kind: 'assistant_message', summary: 'dup' }, false), false, 'C10b: duplicate seq rejected via populated seenSeqs');

    const staleSelDef = makeDeferred();
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1?after_seq=0' && method === 'GET') return staleSelDef.promise;
      return undefined;
    };
    const stalePromise = AceLab.selectSession('s-1');
    const loadSeqBeforeDraft = AceLab.state.sessionLoadSeq;
    AceLab.startLazyDraft('proj-a', true);
    assert.strictEqual(AceLab.state.sessionLoadSeq, loadSeqBeforeDraft + 1, 'C10c: startLazyDraft increments sessionLoadSeq++');

    staleSelDef.resolve(makeResp(200, {
      session: cloneObj(sessionsById['s-1']),
      events: [{ seq: 320, session_id: 's-1', turn_seq: 1, kind: 'user_message', summary_text: 'stale' }],
      has_more: false, oldest_seq: 320, checkpoints: [], prompt_queue: [], handoff_card: null, active_turn: null
    }));
    await stalePromise;
    await flush(6);
    assert(AceLab.state.draft !== null, 'C10c: stale selectSession response aborted; draft preserved');
    assert.strictEqual(AceLab.state.currentSessionId, null, 'C10c: stale selectSession does NOT overwrite currentSessionId');
    assert.strictEqual(AceLab.state.events.length, 0, 'C10c: stale events not applied');
    fetchHook = null;

    await AceLab.selectSession('s-1');
    await flush(6);
    AceLab.state.liveTurns['s-1'] = AceLab.createLiveTurnState('s-1', 6, Date.now(), 10, { hydratedBase: true });
    AceLab.ingestEvent({ seq: 401, session_id: 's-1', turn_seq: 5, kind: 'assistant_message', summary: 'old turn 5 done' }, false);
    assert(AceLab.state.liveTurns['s-1'] && AceLab.state.liveTurns['s-1'].turnSeq === 6, 'C10d: older turn_seq assistant_message does NOT delete newer liveTurn');
    AceLab.ingestEvent({ seq: 402, session_id: 's-1', turn_seq: 5, kind: 'error', summary: 'old turn 5 err' }, false);
    assert(AceLab.state.liveTurns['s-1'] && AceLab.state.liveTurns['s-1'].turnSeq === 6, 'C10d: older turn_seq error does NOT delete newer liveTurn');
    AceLab.ingestEvent({ seq: 403, session_id: 's-1', turn_seq: 5, kind: 'state_delta', summary: 'Session stopped (prompt_queue preserved)', payload: JSON.stringify({ stopped: true }) }, false);
    assert(AceLab.state.liveTurns['s-1'] && AceLab.state.liveTurns['s-1'].turnSeq === 6, 'C10d: older turn_seq stop state_delta does NOT delete newer liveTurn');
    delete AceLab.state.liveTurns['s-1'];
  }

  // C11: connectWS ignores open/message on stale sockets (state.ws !== ws);
  //      handles queue_updated / session_updated events cleanly.
  {
    await AceLab.selectSession('s-1');
    await flush(6);
    const staleWS = AceLab.state.ws;
    assert(staleWS, 'C11: existing WS present');
    AceLab.state.wsHasConnectedOnce = true;

    AceLab.connectWS();
    const activeWS = AceLab.state.ws;
    assert(activeWS && activeWS !== staleWS, 'C11: connectWS replaced socket');

    AceLab.state.wsRetryMs = 6000;
    const bootCountBeforeStale = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length;
    const timersBeforeStale = pendingTimers.length;

    staleWS.emit('open', {});
    assert.strictEqual(AceLab.state.wsRetryMs, 6000, 'C11: stale WS open does NOT reset wsRetryMs');
    assert.strictEqual(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length, bootCountBeforeStale, 'C11: stale WS open fires 0 bootstrap calls');

    staleWS.emit('message', {
      data: JSON.stringify({ type: 'event', seq: 501, session_id: 's-1', kind: 'user_message', summary: 'from stale socket' })
    });
    await flush(6);
    assert.strictEqual(AceLab.state.seenSeqs.has(501), false, 'C11: stale WS message ignored (seq not ingested)');
    assert.strictEqual(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length, bootCountBeforeStale, 'C11: stale WS message fires 0 bootstrap calls');

    staleWS.emit('close', {});
    assert.strictEqual(AceLab.state.ws, activeWS, 'C11: stale WS close does NOT clear active state.ws');
    assert.strictEqual(pendingTimers.length, timersBeforeStale, 'C11: stale WS close schedules 0 reconnect timers');

    activeWS.emit('open', {});
    await flush(10);
    assert.strictEqual(AceLab.state.wsRetryMs, 1500, 'C11: active WS open resets wsRetryMs to 1500');

    const bootBeforeQ = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length;
    const syncBeforeQ = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/sessions/s-1?after_seq=')).length;

    activeWS.emit('message', {
      data: JSON.stringify({ type: 'event', seq: 0, kind: 'queue_updated', session_id: 's-1' })
    });
    await flush(10);
    assert.strictEqual(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length, bootBeforeQ, 'C11: queue_updated triggers 0 bootstrap calls');
    assert.strictEqual(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/sessions/s-1?after_seq=')).length, syncBeforeQ + 1, 'C11: queue_updated triggers current session sync');

    activeWS.emit('message', {
      data: JSON.stringify({ type: 'queue_updated', session_id: 's-2' })
    });
    await flush(8);
    assert.strictEqual(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/sessions/s-1?after_seq=')).length, syncBeforeQ + 1, 'C11: other-session queue_updated fires 0 syncs for s-1');

    const bootBeforeS = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length;
    const syncBeforeS = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/sessions/s-1?after_seq=')).length;
    activeWS.emit('message', {
      data: JSON.stringify({ type: 'event', seq: 0, kind: 'session_updated', session_id: 's-1' })
    });
    await flush(12);
    assert.strictEqual(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length, bootBeforeS + 1, 'C11: session_updated triggers loadBootstrap');
    assert.strictEqual(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/sessions/s-1?after_seq=')).length, syncBeforeS + 1, 'C11: session_updated triggers current session sync');
  }

  // C12: Stop state_delta clears liveTurns[sid]; dismiss-opt patches #live-turn-node;
  //      failed optimistic steer renders even when remainingEmbedded > 0;
  //      embedded [Steer] carries data-ctx="turn".
  {
    await AceLab.selectSession('s-1');
    await flush(6);
    AceLab.state.currentSession.attention_state = 'running';
    AceLab.state.liveTurns['s-1'] = AceLab.createLiveTurnState('s-1', 8, Date.now(), 5, { hydratedBase: true });
    AceLab.state.liveTurns['s-1'].text = 'Streaming turn 8';
    AceLab.patchLiveTurnNode();
    AceLab.renderComposerActions();
    assert.strictEqual(getEl('live-turn-node').hidden, false, 'C12a: live turn visible before stop state_delta');

    AceLab.ingestEvent({
      seq: 601, session_id: 's-1', turn_seq: 8, kind: 'state_delta',
      summary: 'Session stopped (prompt_queue preserved)',
      payload: JSON.stringify({ stopped: true, attention_state: 'idle' })
    }, false);
    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'C12a: stop state_delta clears liveTurns[s-1]');
    assert(AceLab.state.stoppedTurnSeqs['s-1'] >= 8, 'C12a: stop state_delta records stoppedTurnSeqs[s-1]');
    assert.strictEqual(AceLab.state.currentSession.attention_state, 'idle', 'C12a: stop state_delta sets currentSession attention_state=idle');
    assert.strictEqual(getEl('live-turn-node').hidden, true, 'C12a: #live-turn-node hidden after stop state_delta');
    assert(getEl('state-action-btns').innerHTML.includes('data-delivery="send"'), 'C12a: composer restored to Send');

    AceLab.state.currentSession.attention_state = 'running';
    const live9 = AceLab.createLiveTurnState('s-1', 9, Date.now(), 10, { hydratedBase: true });
    live9.phase = 'streaming';
    live9.text = 'Before steer. After steer.';
    live9.steps = [{ kind: 'steer', id: 'st-1', text: 'Embedded live steer', text_offset: 13 }];
    AceLab.state.liveTurns['s-1'] = live9;
    AceLab.state.optimisticMessages = [
      { clientId: 'cli-fail-steer-9', sessionId: 's-1', text: 'Failed steer msg', delivery: 'steer', status: 'failed', error: 'HTTP 500' }
    ];
    AceLab.patchLiveTurnNode();

    const liveMountedHTML = getEl('live-turn-node').innerHTML;
    assert(liveMountedHTML.includes('data-ctx="turn"') && liveMountedHTML.includes('[Steer] Embedded live steer'), 'C12d: live embedded [Steer] carries data-ctx="turn"');
    assert(liveMountedHTML.includes('[Steer] Failed steer msg') && liveMountedHTML.includes('data-action="dismiss-opt" data-client-id="cli-fail-steer-9"'), 'C12c: failed optimistic steer renders even when remainingEmbedded > 0');

    liveSlots.post.innerHTML = 'stale-marker';
    clickAction({ action: 'dismiss-opt', clientId: 'cli-fail-steer-9' });
    assert.strictEqual(AceLab.state.optimisticMessages.length, 0, 'C12b: dismiss-opt removes failed optimistic steer');
    assert.strictEqual(liveSlots.post.innerHTML, '', 'C12b: dismiss-opt patches #live-turn-node post slot cleanly');

    delete AceLab.state.liveTurns['s-1'];
    AceLab.state.currentSession.attention_state = 'idle';
    AceLab.state.events = [
      { seq: 610, session_id: 's-1', turn_seq: 9, kind: 'user_steer', summary_text: 'Completed embedded steer' },
      {
        seq: 611, session_id: 's-1', turn_seq: 9, kind: 'assistant_message',
        summary_text: 'Part A. Part B.',
        payload_json: JSON.stringify({ steps: [{ kind: 'steer', id: 'st-1', text: 'Completed embedded steer', text_offset: 7 }] })
      }
    ];
    AceLab.renderTimeline();
    const completedTL = getEl('timeline-host').innerHTML;
    assert(completedTL.includes('class="turn-user" data-ctx="turn" data-ev-seq="610" data-turn-seq="9">[Steer] Completed embedded steer</div>'), 'C12d: completed embedded [Steer] carries data-ctx="turn" and ev/turn seq');
  }

  // Handoff Card Hardening (cards_evidence_handoff.js):
  {
    await AceLab.selectSession('s-1');
    await flush(6);
    const makeCard = (id) => ({
      id, session_id: 's-1', status: 'pending', created_at: 1200,
      card: {
        card_id: id, title: 'Verify host step', reason: 'Apply needed',
        verify_probe: { cmd: 'echo ok', timeout_sec: 10 },
        quick_replies: [
          { id: 'confirm', label: 'Done', reply_text: 'Applied', intent: 'confirm', action_mode: 'send', run_verify_probe: true },
          { id: 'later', label: 'Later', reply_text: 'Hold on', intent: 'defer', action_mode: 'send', run_verify_probe: false }
        ]
      }
    });

    // 1. 409 session_busy while running: card NOT consumed, active liveTurn & local UI preserved, composer stays busy
    AceLab.state.currentSession.attention_state = 'running';
    AceLab.state.liveTurns['s-1'] = AceLab.createLiveTurnState('s-1', 4, Date.now(), 7, { hydratedBase: true });
    AceLab.state.liveTurns['s-1'].text = 'Active streaming text';
    AceLab.state.promptQueue = [{ id: 'q-ho-keep', content: 'Keep queued item' }];
    getEl('chat-in').value = 'Unsent composer draft';
    AceLab.state.handoffCard = makeCard('card-busy-run');
    AceLab.state.handoffConsumedOverride = null;
    AceLab.renderHandoffCard();
    getEl('ho-free-row').classList.add('open');
    getEl('ho-free-in').value = 'My free text note';

    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1/handoff-reply' && method === 'POST') {
        return makeResp(409, { error: { code: 'session_busy', message: 'cannot run verify_probe while session is running' } });
      }
      return undefined;
    };

    await AceLab.submitHandoffReply({ card_id: 'card-busy-run', reply_id: 'confirm' });
    await flush(8);
    assert.strictEqual(AceLab.state.handoffSubmitting, false, 'Handoff 409 session_busy: handoffSubmitting reset');
    assert.notStrictEqual(AceLab.state.handoffConsumedOverride, 'card-busy-run', 'Handoff 409 session_busy: card NOT marked consumed');
    assert.strictEqual(getEl('handoff-card').classList.contains('consumed'), false, 'Handoff 409 session_busy: DOM card not .consumed');
    assert.strictEqual(AceLab.state.handoffError, 'cannot run verify_probe while session is running', 'Handoff 409 session_busy: error recorded on card');
    assert(getEl('toast').classList.contains('err') && getEl('toast').innerHTML.includes('cannot run verify_probe'), 'Handoff 409 session_busy: error toast displayed');
    assert(AceLab.state.liveTurns['s-1'] && AceLab.state.liveTurns['s-1'].text === 'Active streaming text', 'Handoff 409 session_busy: active liveTurn NOT wiped');
    assert.strictEqual(AceLab.state.promptQueue.length, 1, 'Handoff 409 session_busy: promptQueue preserved');
    assert.strictEqual(getEl('chat-in').value, 'Unsent composer draft', 'Handoff 409 session_busy: composer input preserved');
    assert.strictEqual(getEl('ho-free-in').value, 'My free text note', 'Handoff 409 session_busy: #ho-free-in text preserved');
    assert(getEl('state-action-btns').innerHTML.includes('data-action="stop-session"'), 'Handoff 409 session_busy: composer keeps busy Stop/Steer controls');

    // 2. 409 session_busy while waiting_exec: card NOT consumed & stale liveTurn cleared
    AceLab.state.currentSession.attention_state = 'waiting_exec';
    AceLab.state.liveTurns['s-1'] = AceLab.createLiveTurnState('s-1', 4, Date.now(), 0, { hydratedBase: false });
    AceLab.patchLiveTurnNode();
    AceLab.state.handoffCard = makeCard('card-busy-we');
    AceLab.state.handoffConsumedOverride = null;
    AceLab.renderHandoffCard();

    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1/handoff-reply' && method === 'POST') {
        return makeResp(409, { error: { code: 'session_busy', message: 'cannot run verify_probe while session is waiting_exec' } });
      }
      return undefined;
    };

    await AceLab.submitHandoffReply({ card_id: 'card-busy-we', reply_id: 'confirm' });
    await flush(8);
    assert.notStrictEqual(AceLab.state.handoffConsumedOverride, 'card-busy-we', 'Handoff 409 waiting_exec: card NOT marked consumed');
    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'Handoff 409 waiting_exec: stale liveTurn cleared');
    assert.strictEqual(getEl('live-turn-node').hidden, true, 'Handoff 409 waiting_exec: #live-turn-node hidden');
    assert(getEl('state-action-btns').innerHTML.includes('data-action="stop-session"'), 'Handoff 409 waiting_exec: composer stays busy for waiting_exec');

    // 3. 200 delivery=queue during waiting_exec clears stale liveTurn & skips already-dequeued queue_id
    AceLab.state.liveTurns['s-1'] = AceLab.createLiveTurnState('s-1', 4, Date.now(), 0, { hydratedBase: false });
    AceLab.state.promptQueue = [];
    AceLab.markDequeuedQueueId('q-ho-already-dequeued');
    AceLab.state.handoffCard = makeCard('card-q-we');
    AceLab.state.handoffConsumedOverride = null;
    AceLab.renderHandoffCard();
    sessionsById['s-1'].attention_state = 'waiting_exec';
    sessionDetailsById['s-1'].prompt_queue = [];

    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1/handoff-reply' && method === 'POST') {
        return makeResp(200, { card_id: 'card-q-we', status: 'answered', reply_text: 'Hold on', probe_ran: false, dispatched: true, delivery: 'queue', queue_id: 'q-ho-already-dequeued' });
      }
      return undefined;
    };

    await AceLab.submitHandoffReply({ card_id: 'card-q-we', reply_id: 'later' });
    await flush(10);
    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'Handoff queue on waiting_exec: stale liveTurn cleared');
    assert.strictEqual(AceLab.state.promptQueue.length, 0, 'Handoff queue: already-dequeued queue_id not re-added');

    // 4. 200 delivery=send preserves already-streaming liveTurn for same turn_seq & updates composer actions
    sessionsById['s-1'].attention_state = 'running';
    sessionsById['s-1'].turn_count = 5;
    AceLab.state.currentSession.attention_state = 'idle';
    AceLab.state.liveTurns['s-1'] = AceLab.createLiveTurnState('s-1', 5, Date.now(), 3, { hydratedBase: true });
    AceLab.state.liveTurns['s-1'].text = 'Already streaming turn 5';
    AceLab.state.handoffCard = makeCard('card-send-keep');
    AceLab.state.handoffConsumedOverride = null;
    AceLab.renderHandoffCard();

    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1/handoff-reply' && method === 'POST') {
        return makeResp(200, { card_id: 'card-send-keep', status: 'answered', reply_text: 'Hold on', probe_ran: false, dispatched: true, delivery: 'send', turn_seq: 5 });
      }
      return undefined;
    };

    await AceLab.submitHandoffReply({ card_id: 'card-send-keep', reply_id: 'later' });
    await flush(10);
    assert(AceLab.state.liveTurns['s-1'] && AceLab.state.liveTurns['s-1'].text === 'Already streaming turn 5', 'Handoff send: already-streaming liveTurn for turn_seq 5 NOT wiped');
    assert(getEl('state-action-btns').innerHTML.includes('data-action="stop-session"'), 'Handoff send: composer shows Stop/Steer');

    // 5. Cross-session switch mid-flight during submitHandoffReply does NOT clobber new session's handoffCard
    const hoSwitchDef = makeDeferred();
    AceLab.state.handoffCard = makeCard('card-switch-s1');
    AceLab.state.handoffConsumedOverride = null;
    AceLab.renderHandoffCard();
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1/handoff-reply' && method === 'POST') return hoSwitchDef.promise;
      return undefined;
    };

    const s1HoPromise = AceLab.submitHandoffReply({ card_id: 'card-switch-s1', reply_id: 'later' });
    const s2Card = { ...makeCard('card-s2-active'), session_id: 's-2' };
    sessionDetailsById['s-2'].handoff_card = s2Card;
    await AceLab.selectSession('s-2');
    await flush(8);
    assert(AceLab.state.handoffCard && AceLab.state.handoffCard.id === 'card-s2-active', 'Handoff switch: s-2 handoff card loaded');

    hoSwitchDef.resolve(makeResp(409, { error: { code: 'session_busy', message: 'busy on s1' } }));
    await s1HoPromise;
    await flush(8);
    assert.strictEqual(AceLab.state.currentSessionId, 's-2', 'Handoff switch: stays on s-2');
    assert(AceLab.state.handoffCard && AceLab.state.handoffCard.id === 'card-s2-active', 'Handoff switch: s-2 handoff card intact');
    assert.strictEqual(AceLab.state.handoffError, null, 'Handoff switch: s-1 error does NOT leak onto s-2 handoff card');
    assert.strictEqual(AceLab.state.handoffConsumedOverride, null, 'Handoff switch: s-1 override does NOT leak onto s-2');

    sessionDetailsById['s-2'].handoff_card = null;
    fetchHook = null;
  }

  // Carbon Audit P1-1:
  //   (a) T+0ms send on idle session + immediate Stop does NOT poison subsequent Turn N+1 stream_delta frames;
  //       submitHandoffReply clears stoppedTurnSeqs[sid] when nextTurnSeq >= stoppedTurnSeqs[sid].
  //   (b) do-rewind (mode: "both") clamps/clears stoppedTurnSeqs[sid] so rewound turns stream cleanly.
  //   (c) Stop during in-flight POST /messages aborts cleanly via AbortController AND issues follow-up POST /stop
  //       if an accepted POST /messages resolves after Stop incremented sendStopGen[sid].
  {
    // P1-1a: T+0ms send on idle session + immediate Stop must not poison Turn N+1
    sessionsById['s-1'].attention_state = 'idle';
    sessionsById['s-1'].turn_count = 2;
    sessionDetailsById['s-1'] = { events: [], checkpoints: [], prompt_queue: [], handoff_card: null, active_turn: null };
    await AceLab.selectSession('s-1');
    await flush(8);
    delete AceLab.state.stoppedTurnSeqs['s-1'];
    if (AceLab.state.stoppedTurnEpoch) delete AceLab.state.stoppedTurnEpoch['s-1'];
    delete AceLab.state.liveTurns['s-1'];
    AceLab.state.optimisticMessages = [];

    const p11aSendDef = makeDeferred();
    let p11aSignal = null;
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1/messages' && method === 'POST') {
        p11aSignal = opts && opts.signal ? opts.signal : null;
        if (p11aSignal) {
          p11aSignal.addEventListener('abort', () => {
            const abortErr = new Error('The operation was aborted');
            abortErr.name = 'AbortError';
            p11aSendDef.reject(abortErr);
          });
        }
        return p11aSendDef.promise;
      }
      return undefined;
    };

    getEl('chat-in').value = 'Aborted idle turn 3';
    AceLab.sendComposerMessage('send');
    assert(AceLab.state.liveTurns['s-1'] && AceLab.state.liveTurns['s-1'].turnSeq === 3 && AceLab.state.liveTurns['s-1']._optimisticClientId, 'P1-1a: T+0ms optimistic liveTurn seeded for turn 3');
    assert(p11aSignal && p11aSignal.aborted === false, 'P1-1c(abort): AbortSignal passed to POST /messages');

    await AceLab.stopSession('s-1');
    await flush(10);
    assert.strictEqual(p11aSignal.aborted, true, 'P1-1c(abort): stopSession aborts in-flight POST /messages AbortController');
    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'P1-1a: optimistic liveTurn removed after immediate Stop');
    assert.strictEqual(AceLab.state.optimisticMessages.length, 0, 'P1-1c(abort): aborted send leaves zero failed optimistic bubbles');
    assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-1'], 2, 'P1-1a: stoppedTurnSeqs[s-1] stays at confirmed turn 2 (NOT poisoned to 3)');

    // Stale Turn 2 frame is dropped, while legitimate Turn N+1 (turn_seq: 3) streams cleanly
    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-1', turn_seq: 2,
      payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 9 })
    }), false, 'P1-1a: stale turn 2 turn_start still dropped');
    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-1', turn_seq: 3,
      payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 })
    }), true, 'P1-1a: legitimate subsequent Turn N+1 (turn_seq: 3) turn_start is NOT poisoned');
    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-1', turn_seq: 3,
      payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 2, text: 'legit-turn-3' })
    }), true, 'P1-1a: legitimate subsequent Turn N+1 (turn_seq: 3) text_delta streams cleanly');
    assert(AceLab.state.liveTurns['s-1'] && AceLab.state.liveTurns['s-1'].turnSeq === 3 && AceLab.state.liveTurns['s-1'].text === 'legit-turn-3', 'P1-1a: Turn 3 liveTurn active with streamed text');
    delete AceLab.state.liveTurns['s-1'];
    fetchHook = null;

    // P1-1 (cards_evidence_handoff.js): submitHandoffReply clears stoppedTurnSeqs when nextTurnSeq >= stoppedTurnSeqs[sid]
    sessionsById['s-1'].attention_state = 'handoff';
    sessionsById['s-1'].turn_count = 4;
    await AceLab.selectSession('s-1');
    await flush(6);
    AceLab.state.stoppedTurnSeqs['s-1'] = 5;
    if (!AceLab.state.stoppedTurnEpoch) AceLab.state.stoppedTurnEpoch = {};
    AceLab.state.stoppedTurnEpoch['s-1'] = 99;
    AceLab.state.handoffCard = {
      id: 'card-p11-eq', session_id: 's-1', status: 'pending', created_at: 1300,
      card: {
        card_id: 'card-p11-eq', title: 'Resume turn 5', reason: 'Confirm',
        quick_replies: [{ id: 'go', label: 'Go', reply_text: 'Go ahead', intent: 'confirm', action_mode: 'send', run_verify_probe: false }]
      }
    };
    AceLab.state.handoffConsumedOverride = null;
    AceLab.renderHandoffCard();
    sessionsById['s-1'].attention_state = 'running';
    sessionsById['s-1'].turn_count = 5;
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1/handoff-reply' && method === 'POST') {
        return makeResp(200, {
          card_id: 'card-p11-eq', status: 'answered', reply_text: 'Go ahead',
          probe_ran: false, dispatched: true, delivery: 'send', turn_seq: 5
        });
      }
      return undefined;
    };
    await AceLab.submitHandoffReply({ card_id: 'card-p11-eq', reply_id: 'go' });
    await flush(10);
    assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-1'], undefined, 'P1-1 handoff: stoppedTurnSeqs[s-1] cleared when nextTurnSeq (5) >= stoppedTurnSeqs (5)');
    assert.strictEqual(AceLab.state.stoppedTurnEpoch['s-1'], undefined, 'P1-1 handoff: stoppedTurnEpoch[s-1] cleared alongside stoppedTurnSeqs');
    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-1', turn_seq: 5,
      payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 2, text: 'handoff-turn-5-ok' })
    }), true, 'P1-1 handoff: Turn 5 stream_delta accepted after handoff reply');
    delete AceLab.state.liveTurns['s-1'];
    fetchHook = null;

    // P1-1b: do-rewind (mode: "both") clamps/clears stoppedTurnSeqs[sid] so rewound turns stream cleanly
    sessionsById['s-1'].attention_state = 'idle';
    sessionsById['s-1'].turn_count = 5;
    await AceLab.selectSession('s-1');
    await flush(6);
    AceLab.state.stoppedTurnSeqs['s-1'] = 5;
    AceLab.state.stoppedTurnEpoch['s-1'] = 42;
    sessionsById['s-1'].turn_count = 2;
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1/rewind' && method === 'POST') {
        const parsed = JSON.parse(opts.body || '{}');
        return makeResp(200, {
          successor_session_id: 's-1',
          mode: parsed.mode,
          turn_seq: parsed.turn_seq,
          user_prompt_raw: 'Rewound turn ' + parsed.turn_seq + ' prompt'
        });
      }
      return undefined;
    };

    clickAction({ action: 'do-rewind', turn: '3', mode: 'both' });
    await flush(16);
    assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-1'], 2, 'P1-1b: do-rewind(turn=3, mode=both) clamps stoppedTurnSeqs[s-1] to turn - 1 (2)');
    assert.strictEqual(getEl('chat-in').value, 'Rewound turn 3 prompt', 'P1-1b: composer prefilled with rewound user prompt');
    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-1', turn_seq: 2,
      payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 9 })
    }), false, 'P1-1b: clamped turn 2 remains blocked before rewound turn 3 starts');
    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-1', turn_seq: 3,
      payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 })
    }), true, 'P1-1b: rewound turn 3 turn_start accepted cleanly');
    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-1', turn_seq: 3,
      payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 2, text: 'rewound-turn-3-streams' })
    }), true, 'P1-1b: rewound turn 3 text_delta accepted cleanly');
    assert.strictEqual(AceLab.state.liveTurns['s-1'].text, 'rewound-turn-3-streams', 'P1-1b: rewound turn 3 streamed text matches');
    delete AceLab.state.liveTurns['s-1'];

    // Rewind to turn 1 clears stoppedTurnSeqs[s-1] completely
    AceLab.state.stoppedTurnSeqs['s-1'] = 3;
    AceLab.state.stoppedTurnEpoch['s-1'] = 43;
    sessionsById['s-1'].turn_count = 0;
    clickAction({ action: 'do-rewind', turn: '1', mode: 'both' });
    await flush(16);
    assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-1'], undefined, 'P1-1b: do-rewind(turn=1, mode=both) deletes stoppedTurnSeqs[s-1]');
    assert.strictEqual(AceLab.state.stoppedTurnEpoch['s-1'], undefined, 'P1-1b: do-rewind(turn=1, mode=both) deletes stoppedTurnEpoch[s-1]');
    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-1', turn_seq: 1,
      payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 })
    }), true, 'P1-1b: rewound turn 1 turn_start accepted cleanly');
    assert.strictEqual(AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-1', turn_seq: 1,
      payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 2, text: 'rewound-turn-1-streams' })
    }), true, 'P1-1b: rewound turn 1 text_delta accepted cleanly');
    assert.strictEqual(AceLab.state.liveTurns['s-1'].text, 'rewound-turn-1-streams', 'P1-1b: rewound turn 1 streamed text matches');
    delete AceLab.state.liveTurns['s-1'];
    getEl('chat-in').value = '';
    fetchHook = null;

    // P1-1c (follow-up stop path): POST /messages already reached server and resolves 202 after Stop
    sessionsById['s-1'].attention_state = 'idle';
    sessionsById['s-1'].turn_count = 2;
    await AceLab.selectSession('s-1');
    await flush(6);
    delete AceLab.state.stoppedTurnSeqs['s-1'];
    delete AceLab.state.liveTurns['s-1'];
    AceLab.state.optimisticMessages = [];

    const p11cPostDef = makeDeferred();
    let p11cStopCalls = 0;
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-1/messages' && method === 'POST') {
        // Intentionally ignore opts.signal to simulate server having already accepted POST before abort landed.
        return p11cPostDef.promise;
      }
      if (url === '/api/v1/sessions/s-1/stop' && method === 'POST') {
        p11cStopCalls++;
        return makeResp(200, { stopped: true });
      }
      return undefined;
    };

    getEl('chat-in').value = 'Server already accepted before stop';
    AceLab.sendComposerMessage('send');
    await AceLab.stopSession('s-1');
    await flush(8);
    assert.strictEqual(p11cStopCalls, 1, 'P1-1c(follow-up): initial stopSession fires 1st POST /stop');

    sessionsById['s-1'].turn_count = 3;
    p11cPostDef.resolve(makeResp(202, { delivery: 'send', status: 'accepted', turn_seq: 3, event_seq: 701 }));
    await flush(14);
    assert.strictEqual(p11cStopCalls, 2, 'P1-1c(follow-up): late 202 response after Stop issues follow-up POST /stop');
    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'P1-1c(follow-up): liveTurn cleared after follow-up stop');
    assert.strictEqual(AceLab.state.optimisticMessages.length, 0, 'P1-1c(follow-up): optimistic message cleaned up');
    assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-1'], 3, 'P1-1c(follow-up): stoppedTurnSeqs records server-confirmed turn 3');
    assert.strictEqual(AceLab.state.stoppingSessions.has('s-1'), false, 'P1-1c(follow-up): stoppingSessions released after follow-up stop');
    assert.strictEqual(AceLab.state.currentSession.attention_state, 'idle', 'P1-1c(follow-up): session attention_state stays idle');
    delete AceLab.state.stoppedTurnSeqs['s-1'];
    fetchHook = null;
  }

  // Carbon Audit P1-2:
  //   hydrateActiveTurn(sid, snap) and runSyncCurrentSessionOnce ignore stale pre-stop
  //   active_turn / running responses when stoppingSessions.has(sid) or snap.turn_seq <= stoppedTurnSeqs[sid].
  {
    sessionsById['s-1'].attention_state = 'idle';
    sessionsById['s-1'].turn_count = 6;
    await AceLab.selectSession('s-1');
    await flush(6);
    delete AceLab.state.liveTurns['s-1'];
    delete AceLab.state.stoppedTurnSeqs['s-1'];

    // 1. hydrateActiveTurn ignored while stoppingSessions.has(sid)
    AceLab.state.stoppingSessions.add('s-1');
    AceLab.hydrateActiveTurn('s-1', {
      turn_seq: 7, update_seq: 5, phase: 'streaming', text: 'stale while stopping'
    });
    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'P1-2: hydrateActiveTurn ignores snap while stoppingSessions.has(sid)');
    AceLab.state.stoppingSessions.delete('s-1');

    // 2. hydrateActiveTurn ignores snap.turn_seq <= stoppedTurnSeqs[sid] and removes existing stale liveTurn
    AceLab.state.stoppedTurnSeqs['s-1'] = 6;
    AceLab.state.liveTurns['s-1'] = AceLab.createLiveTurnState('s-1', 6, Date.now(), 2, { hydratedBase: true });
    AceLab.patchLiveTurnNode();
    AceLab.hydrateActiveTurn('s-1', {
      turn_seq: 6, update_seq: 12, phase: 'streaming', text: 'stale equal turn_seq'
    });
    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'P1-2: hydrateActiveTurn ignores & clears stale snap.turn_seq === stoppedTurnSeqs[sid]');
    assert.strictEqual(getEl('live-turn-node').hidden, true, 'P1-2: #live-turn-node hidden after stale equal turn_seq');

    AceLab.hydrateActiveTurn('s-1', {
      turn_seq: 5, update_seq: 12, phase: 'streaming', text: 'stale older turn_seq'
    });
    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'P1-2: hydrateActiveTurn ignores snap.turn_seq < stoppedTurnSeqs[sid]');

    // 3. runSyncCurrentSessionOnce ignores stale running + active_turn while stoppingSessions.has(sid)
    AceLab.state.stoppingSessions.add('s-1');
    fetchHook = (url, opts, method) => {
      if (url.startsWith('/api/v1/sessions/s-1?') && method === 'GET') {
        return makeResp(200, {
          session: { ...cloneObj(sessionsById['s-1']), attention_state: 'running', turn_count: 8 },
          events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null,
          active_turn: { turn_seq: 8, update_seq: 10, phase: 'streaming', text: 'stale pre-stop during stopping' }
        });
      }
      return undefined;
    };
    await AceLab.syncCurrentSessionState('s-1', 'state_delta');
    await flush(6);
    assert.strictEqual(AceLab.state.currentSession.attention_state, 'idle', 'P1-2: runSyncCurrentSessionOnce coerces stale running to idle while stoppingSessions.has(sid)');
    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'P1-2: runSyncCurrentSessionOnce does NOT resurrect liveTurn while stoppingSessions.has(sid)');
    AceLab.state.stoppingSessions.delete('s-1');

    // 4. runSyncCurrentSessionOnce ignores stale running + active_turn when turn_count/turn_seq <= stoppedTurnSeqs[sid]
    AceLab.state.stoppedTurnSeqs['s-1'] = 8;
    await AceLab.syncCurrentSessionState('s-1', 'state_delta');
    await flush(6);
    assert.strictEqual(AceLab.state.currentSession.attention_state, 'idle', 'P1-2: runSyncCurrentSessionOnce ignores stale running when turn_count <= stoppedTurnSeqs[sid]');
    assert.strictEqual(AceLab.state.liveTurns['s-1'], undefined, 'P1-2: runSyncCurrentSessionOnce ignores stale active_turn when snap.turn_seq <= stoppedTurnSeqs[sid]');
    assert.strictEqual(getEl('live-turn-node').hidden, true, 'P1-2: #live-turn-node stays hidden on stale pre-stop sync');
    assert(getEl('state-action-btns').innerHTML.includes('data-delivery="send"'), 'P1-2: composer stays idle (Send) on stale pre-stop sync');

    // 5. Legitimate newer turn (turn_seq: 9 > stoppedTurnSeqs: 8) hydrates cleanly and clears stoppedTurnSeqs
    AceLab.hydrateActiveTurn('s-1', {
      turn_seq: 9, update_seq: 1, phase: 'streaming', text: 'fresh turn 9'
    });
    assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-1'], undefined, 'P1-2: newer snap.turn_seq > stoppedTurnSeqs clears stoppedTurnSeqs[sid]');
    assert(AceLab.state.liveTurns['s-1'] && AceLab.state.liveTurns['s-1'].turnSeq === 9 && AceLab.state.liveTurns['s-1'].text === 'fresh turn 9', 'P1-2: newer turn 9 hydrated cleanly');
    delete AceLab.state.liveTurns['s-1'];
    fetchHook = null;
  }

  // Carbon Audit P1-3:
  //   selectSession synchronously clears/re-renders DOM (#queued-strip, #timeline-host) before await apiFetch,
  //   and cancel-queued carries data-sid rejecting mismatched sessions.
  {
    sessionsById['s-1'].attention_state = 'idle';
    sessionDetailsById['s-1'] = {
      events: [{ seq: 801, session_id: 's-1', turn_seq: 1, kind: 'user_message', summary_text: 'Old s-1 timeline message' }],
      checkpoints: [],
      prompt_queue: [{ id: 'q-s1-stale', content: 'Old s-1 queued prompt' }],
      handoff_card: null,
      active_turn: null
    };
    await AceLab.selectSession('s-1');
    await flush(8);
    assert.strictEqual(getEl('queued-strip').hidden, false, 'P1-3 precondition: s-1 #queued-strip visible');
    assert(getEl('queued-strip').innerHTML.includes('Old s-1 queued prompt'), 'P1-3 precondition: s-1 queued item rendered');
    assert(getEl('queued-strip').innerHTML.includes('data-action="cancel-queued" data-sid="s-1" data-qid="q-s1-stale"'), 'P1-3: cancel-queued button carries data-sid="s-1"');
    assert(getEl('timeline-host').innerHTML.includes('Old s-1 timeline message'), 'P1-3 precondition: s-1 timeline rendered');

    const sel2SyncDef = makeDeferred();
    let p13DeleteCalls = [];
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions/s-2?after_seq=0' && method === 'GET') return sel2SyncDef.promise;
      if (url.includes('/queue/') && method === 'DELETE') {
        p13DeleteCalls.push(url);
        return makeResp(200, { deleted: true });
      }
      return undefined;
    };

    const sel2Promise = AceLab.selectSession('s-2');
    // Assert SYNCHRONOUSLY before GET /api/v1/sessions/s-2 resolves:
    assert.strictEqual(AceLab.state.currentSessionId, 's-2', 'P1-3: currentSessionId switched synchronously');
    assert.strictEqual(getEl('queued-strip').hidden, true, 'P1-3: #queued-strip hidden synchronously before await apiFetch');
    assert.strictEqual(getEl('queued-strip').innerHTML, '', 'P1-3: #queued-strip DOM cleared synchronously before await apiFetch');
    assert(!getEl('timeline-host').innerHTML.includes('Old s-1 timeline message'), 'P1-3: #timeline-host DOM cleared synchronously before await apiFetch');

    sel2SyncDef.resolve(makeResp(200, {
      session: cloneObj(sessionsById['s-2']),
      events: [{ seq: 810, session_id: 's-2', turn_seq: 1, kind: 'user_message', summary_text: 'Fresh s-2 timeline message' }],
      has_more: false, oldest_seq: 810, checkpoints: [],
      prompt_queue: [{ id: 'q-s2-real', content: 'S2 real queued prompt' }],
      handoff_card: null, active_turn: null
    }));
    await sel2Promise;
    await flush(8);
    assert(getEl('queued-strip').innerHTML.includes('data-action="cancel-queued" data-sid="s-2" data-qid="q-s2-real"'), 'P1-3: s-2 cancel-queued button carries data-sid="s-2"');

    // Mismatched data-sid="s-1" click while on s-2 MUST be rejected (0 DELETE calls, s-2 queue intact)
    clickAction({ action: 'cancel-queued', sid: 's-1', qid: 'q-s2-real', idx: '0' });
    await flush(6);
    assert.strictEqual(p13DeleteCalls.length, 0, 'P1-3: mismatched data-sid fires 0 DELETE requests');
    assert.strictEqual(AceLab.state.promptQueue.length, 1, 'P1-3: mismatched data-sid leaves s-2 promptQueue untouched');
    assert.strictEqual(AceLab.state.promptQueue[0].id, 'q-s2-real', 'P1-3: s-2 queued item preserved');

    // Matching data-sid="s-2" click succeeds cleanly
    clickAction({ action: 'cancel-queued', sid: 's-2', qid: 'q-s2-real', idx: '0' });
    await flush(8);
    assert.strictEqual(p13DeleteCalls.length, 1, 'P1-3: matching data-sid fires exactly 1 DELETE request');
    assert.strictEqual(p13DeleteCalls[0], '/api/v1/sessions/s-2/queue/q-s2-real', 'P1-3: DELETE targets s-2 queue item');
    assert.strictEqual(AceLab.state.promptQueue.length, 0, 'P1-3: matching data-sid removes s-2 queued item');
    sessionDetailsById['s-1'] = { events: [], checkpoints: [], prompt_queue: [], handoff_card: null, active_turn: null };
    fetchHook = null;
  }

  // Carbon Audit P2-3 (menus.js):
  //   openPhoneComposePopover disables effort pills and shows "Queue for next turn" while a lazy draft is being created.
  {
    AceLab.startLazyDraft('proj-a', true);
    AceLab.closePopover(false);

    // While draft is idle (not creating): effort pills enabled, no Queue row
    AceLab.openPhoneComposePopover(getEl('phone-compose-menu-btn'));
    const idlePopHTML = getEl('popover-host').innerHTML;
    assert(idlePopHTML.includes('data-action="select-effort" data-effort="high">'), 'P2-3: idle draft effort pill enabled');
    assert(!idlePopHTML.includes('data-action="compose-queue"'), 'P2-3: idle draft hides Queue for next turn');
    AceLab.closePopover(false);

    // While POST /api/v1/sessions is in-flight (isDraftCreating === true): effort pills disabled & Queue row visible
    const p23DraftDef = makeDeferred();
    fetchHook = (url, opts, method) => {
      if (url === '/api/v1/sessions' && method === 'POST') return p23DraftDef.promise;
      return undefined;
    };
    getEl('chat-in').value = 'Phone draft in flight';
    pressChatEnter();
    assert.strictEqual(AceLab.isDraftCreating(AceLab.state.draft), true, 'P2-3: draft is creating');

    AceLab.openPhoneComposePopover(getEl('phone-compose-menu-btn'));
    const busyPopHTML = getEl('popover-host').innerHTML;
    assert(busyPopHTML.includes('data-action="select-effort" data-effort="high" disabled>'), 'P2-3: effort pills disabled while lazy draft is being created');
    assert(busyPopHTML.includes('data-action="compose-queue"') && busyPopHTML.includes('Queue for next turn'), 'P2-3: Queue for next turn shown while lazy draft is being created');
    AceLab.closePopover(false);

    const createdP23 = { ...sessionsById['s-1'], id: 's-draft-p23', title: 'Phone draft in flight', attention_state: 'running', turn_count: 1 };
    sessionsById['s-draft-p23'] = createdP23;
    sessionDetailsById['s-draft-p23'] = { events: [], checkpoints: [], prompt_queue: [], handoff_card: null, active_turn: null };
    p23DraftDef.resolve(makeResp(201, createdP23));
    await flush(16);
    delete sessionsById['s-draft-p23'];
    delete sessionDetailsById['s-draft-p23'];
    fetchHook = null;
  }

  process.exit(0);
})().catch(err => { console.error(err); process.exit(1); });
`
	harnessPath := filepath.Join(tmpDir, "interruption_behavior_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write interruption_behavior_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA interruption behavior test failed: %v\n%s", cerr, string(out))
	}
}

func TestEmbeddedSPAChatTimelineTelemetrySuppression(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()
	tmpDir := t.TempDir()
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, rerr := fs.ReadFile(staticFS, scriptRel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, rerr)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if merr := os.MkdirAll(filepath.Dir(dst), 0o700); merr != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, merr)
		}
		if werr := os.WriteFile(dst, jsBytes, 0o600); werr != nil {
			t.Fatalf("write %s: %v", scriptRel, werr)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const scriptFiles = process.argv.slice(2);

function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}

function makeEl(id, tag = 'div') {
  const attrs = new Map();
  const elListeners = {};
  return {
    id, tagName: tag.toUpperCase(), value: '', innerHTML: '', textContent: '', hidden: false,
    disabled: false, style: { setProperty() {} }, dataset: {}, scrollTop: 0, scrollLeft: 0,
    scrollHeight: 0, scrollWidth: 0, clientHeight: 400, clientWidth: 1200,
    classList: makeClassList(), className: '',
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    hasAttribute(k) { return attrs.has(k); },
    addEventListener(ev, fn) { elListeners[ev] = elListeners[ev] || []; elListeners[ev].push(fn); },
    removeEventListener() {}, focus() {}, select() {}, click() {},
    contains(other) { return other === this; },
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 0, right: 1200, top: 0, bottom: 100, width: 1200, height: 100 }; },
    scrollIntoView() {}
  };
}

const elements = new Map();
const getEl = (id) => { if (!elements.has(id)) elements.set(id, makeEl(id)); return elements.get(id); };
const listeners = {};
const sessionFixture = {
  id: 's-tel', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
  accent_token: 'aqua', title: 'Telemetry Suppression Chat', mode: 'act', unattended_mode: false,
  source: 'web', active_flow_run_id: null, flow_node_id: null,
  role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', effort: 'high',
  attention_state: 'idle', turn_count: 1, updated_at: 1000
};

const ctx = {
  console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
  localStorage: { getItem: () => null, setItem: () => {} },
  navigator: { clipboard: { writeText: async () => {} } },
  WebSocket: class FakeWS { constructor(url) { this.url = url; this.readyState = 1; } addEventListener() {} close() {} },
  IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
  setTimeout: () => 1, clearTimeout: () => {}, setInterval: () => 1, clearInterval: () => {},
  fetch: async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    const makeResp = (status, obj) => ({
      ok: status >= 200 && status < 300, status,
      headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
      json: async () => obj, text: async () => JSON.stringify(obj)
    });
    if (url.startsWith('/api/v1/bootstrap')) {
      return makeResp(200, {
        projects: [{ id: 'proj-a', monogram: 'ALP', display_name: 'alpha', accent_token: 'aqua', pinned_rank: 1, session_count: 1, needs_attention_count: 0 }],
        general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
        workers_summary: { warm: 0, max_warm: 2, running: 0 },
        quota: [], offload_leases: [], available_models: [],
        sessions: { needs_attention: [], active_now: [], recent: [sessionFixture] },
        active_flows: [], events_delta: [], latest_seq: 15
      });
    }
    if (url.startsWith('/api/v1/sessions/s-tel') && method === 'GET') {
      return makeResp(200, {
        session: sessionFixture,
        events: [
          { seq: 10, session_id: 's-tel', turn_seq: 1, layer: 1, kind: 'user_message', summary_text: 'Run verification' },
          { seq: 11, session_id: 's-tel', turn_seq: 1, layer: 2, kind: 'tool_failure', summary_text: 'SUPPRESS_TF_HYDRATED' },
          { seq: 12, session_id: 's-tel', turn_seq: 1, layer: 2, kind: 'tool_recovery', summary_text: 'SUPPRESS_TR_HYDRATED' },
          { seq: 13, session_id: 's-tel', turn_seq: 1, layer: 2, kind: 'flow_repair', summary_text: 'SUPPRESS_FR_HYDRATED' },
          { seq: 14, session_id: 's-tel', turn_seq: 1, layer: 1, kind: 'state_delta', summary_text: 'VISIBLE_STATE_DELTA_1' },
          { seq: 15, session_id: 's-tel', turn_seq: 1, layer: 1, kind: 'assistant_message', summary_text: 'Verification complete.' }
        ],
        has_more: false, oldest_seq: 10, checkpoints: [], prompt_queue: [], handoff_card: null, active_turn: null
      });
    }
    return makeResp(200, {});
  },
  document: {
    readyState: 'complete',
    body: { classList: makeClassList() },
    getElementById: getEl,
    querySelectorAll: () => [],
    addEventListener: (ev, fn) => { listeners[ev] = listeners[ev] || []; listeners[ev].push(fn); }
  },
  window: {
    innerWidth: 1280, innerHeight: 900,
    location: { protocol: 'http:', host: '127.0.0.1:8790' },
    visualViewport: { height: 900, addEventListener() {} },
    addEventListener() {}
  }
};

vm.createContext(ctx);
for (const scriptPath of scriptFiles) {
  vm.runInContext(fs.readFileSync(scriptPath, 'utf8'), ctx, { filename: scriptPath });
}
async function flush(ticks = 14) { for (let i = 0; i < ticks; i++) await new Promise(r => setImmediate(r)); }

(async () => {
  await flush(14);
  const AceLab = ctx.window.AceLab;
  const extractDeltas = (html) => html.match(/<div class="event-delta">[\s\S]*?<\/div>/g) || [];

  // 1. Hydrated session events suppress tool_failure, tool_recovery, flow_repair while rendering state_delta.
  await AceLab.selectSession('s-tel');
  await flush(10);
  const hydratedHTML = getEl('timeline-host').innerHTML;
  const hydratedDeltas = extractDeltas(hydratedHTML);
  assert.strictEqual(hydratedDeltas.length, 1, 'hydrated timeline must render exactly 1 .event-delta banner (state_delta only), got: ' + JSON.stringify(hydratedDeltas));
  assert.strictEqual(hydratedDeltas[0], '<div class="event-delta">VISIBLE_STATE_DELTA_1</div>', 'hydrated state_delta banner must render verbatim');
  assert(!hydratedHTML.includes('SUPPRESS_TF_HYDRATED'), 'tool_failure must not render in chat timeline');
  assert(!hydratedHTML.includes('SUPPRESS_TR_HYDRATED'), 'tool_recovery must not render in chat timeline');
  assert(!hydratedHTML.includes('SUPPRESS_FR_HYDRATED'), 'flow_repair must not render in chat timeline');
  assert(hydratedHTML.includes('Run verification') && hydratedHTML.includes('Verification complete.'), 'normal user/assistant messages remain visible');

  // 2. Live ingested telemetry events are also suppressed while live state_delta renders.
  AceLab.ingestEvent({ seq: 16, session_id: 's-tel', turn_seq: 1, layer: 2, kind: 'tool_failure', summary: 'SUPPRESS_TF_LIVE' }, false);
  AceLab.ingestEvent({ seq: 17, session_id: 's-tel', turn_seq: 1, layer: 2, kind: 'tool_recovery', summary: 'SUPPRESS_TR_LIVE' }, false);
  AceLab.ingestEvent({ seq: 18, session_id: 's-tel', turn_seq: 1, layer: 2, kind: 'flow_repair', summary: 'SUPPRESS_FR_LIVE' }, false);
  AceLab.ingestEvent({ seq: 19, session_id: 's-tel', turn_seq: 1, layer: 1, kind: 'state_delta', summary: 'VISIBLE_STATE_DELTA_2' }, false);
  await flush(6);
  const liveHTML = getEl('timeline-host').innerHTML;
  const liveDeltas = extractDeltas(liveHTML);
  assert.strictEqual(liveDeltas.length, 2, 'live timeline must render exactly 2 .event-delta banners (both state_delta only), got: ' + JSON.stringify(liveDeltas));
  assert.strictEqual(liveDeltas[0], '<div class="event-delta">VISIBLE_STATE_DELTA_1</div>');
  assert.strictEqual(liveDeltas[1], '<div class="event-delta">VISIBLE_STATE_DELTA_2</div>');
  assert(!liveHTML.includes('SUPPRESS_TF_LIVE'), 'live tool_failure must not render in chat timeline');
  assert(!liveHTML.includes('SUPPRESS_TR_LIVE'), 'live tool_recovery must not render in chat timeline');
  assert(!liveHTML.includes('SUPPRESS_FR_LIVE'), 'live flow_repair must not render in chat timeline');

  // 3. Session containing only suppressed telemetry kinds renders 0 .event-delta banners.
  AceLab.state.events = [
    { seq: 20, session_id: 's-tel', turn_seq: 2, layer: 2, kind: 'tool_failure', summary_text: 'ONLY_TF' },
    { seq: 21, session_id: 's-tel', turn_seq: 2, layer: 2, kind: 'tool_recovery', summary_text: 'ONLY_TR' },
    { seq: 22, session_id: 's-tel', turn_seq: 2, layer: 2, kind: 'flow_repair', summary_text: 'ONLY_FR' }
  ];
  AceLab.renderTimeline();
  const onlyTelHTML = getEl('timeline-host').innerHTML;
  assert.strictEqual(extractDeltas(onlyTelHTML).length, 0, 'telemetry-only events must render 0 .event-delta banners');
  assert(!onlyTelHTML.includes('ONLY_TF') && !onlyTelHTML.includes('ONLY_TR') && !onlyTelHTML.includes('ONLY_FR'), 'telemetry-only summaries must not appear in timeline DOM');

  process.exit(0);
})().catch(err => { console.error(err); process.exit(1); });
`
	harnessPath := filepath.Join(tmpDir, "chat_timeline_telemetry_suppression_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write chat_timeline_telemetry_suppression_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA chat timeline telemetry suppression test failed: %v\n%s", cerr, string(out))
	}
}

func TestSettingsScrollConcurrencyAndProjectManagerUI(t *testing.T) {
	staticFS := StaticFS()

	readAsset := func(name string) string {
		t.Helper()
		b, err := fs.ReadFile(staticFS, name)
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		if len(b) == 0 {
			t.Fatalf("embedded %s is empty", name)
		}
		return string(b)
	}

	// 1. Static asset audit: outdated Japanese wording '応答開始で折りたたむ' must not appear in ANY embedded static asset.
	walkedAssets := 0
	if err := fs.WalkDir(staticFS, ".", func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			return nil
		}
		walkedAssets++
		data, rerr := fs.ReadFile(staticFS, p)
		if rerr != nil {
			return fmt.Errorf("read %s: %w", p, rerr)
		}
		if strings.Contains(string(data), "応答開始で折りたたむ") {
			return fmt.Errorf("embedded asset %s still contains outdated wording '応答開始で折りたたむ'", p)
		}
		return nil
	}); err != nil {
		t.Fatalf("embedded static wording audit failed: %v", err)
	}
	if walkedAssets < len(ScriptLoadOrder)+2 {
		t.Fatalf("expected at least %d embedded static assets walked, got %d", len(ScriptLoadOrder)+2, walkedAssets)
	}

	// 2. Settings CSS layout audit:
	//    - .settings-nav must NEVER use position: sticky (desktop or responsive rules) and base rule uses position: static + overflow-y: auto.
	//    - #view-settings, .settings-host, .settings-shell must enforce overflow: hidden and height: 100%.
	//    - .settings-pane must enforce height: 100% and overflow-y: auto.
	//    - .proj-mgr-btn must be borderless (border: none).
	appCSS := readAsset("app.css")
	cleanCSS := stripCSSComments(appCSS)
	ruleRe := regexp.MustCompile(`(?s)([^{}]+)\{([^{}]+)\}`)
	stickyRe := regexp.MustCompile(`(?i)\bposition\s*:\s*sticky\b`)
	settingsNavRules := 0
	for _, rm := range ruleRe.FindAllStringSubmatch(cleanCSS, -1) {
		body := rm[2]
		for _, rawSel := range strings.Split(rm[1], ",") {
			sel := strings.TrimSpace(rawSel)
			if sel != ".settings-nav" {
				continue
			}
			settingsNavRules++
			if stickyRe.MatchString(body) {
				t.Fatalf("app.css .settings-nav rule must not contain position: sticky, got: %q", strings.TrimSpace(body))
			}
		}
	}
	if settingsNavRules < 2 {
		t.Fatalf("expected desktop and mobile .settings-nav rules in app.css, found %d", settingsNavRules)
	}
	baseNavMatch := regexp.MustCompile(`(?ms)^\.settings-nav\s*\{([^}]*)\}`).FindStringSubmatch(cleanCSS)
	if len(baseNavMatch) < 2 {
		t.Fatal("app.css missing base .settings-nav rule")
	}
	if !regexp.MustCompile(`(?i)\bposition\s*:\s*static\s*;`).MatchString(baseNavMatch[1]) {
		t.Fatalf("app.css base .settings-nav must explicitly set position: static, got: %q", strings.TrimSpace(baseNavMatch[1]))
	}
	if !regexp.MustCompile(`(?i)\boverflow-y\s*:\s*auto\s*;`).MatchString(baseNavMatch[1]) {
		t.Fatalf("app.css base .settings-nav must set overflow-y: auto, got: %q", strings.TrimSpace(baseNavMatch[1]))
	}

	overflowHiddenRe := regexp.MustCompile(`(?i)\boverflow\s*:\s*hidden\s*;`)
	height100Re := regexp.MustCompile(`(?i)\bheight\s*:\s*100%\s*;`)
	for _, sel := range []string{"#view-settings", ".settings-host", ".settings-shell"} {
		re := regexp.MustCompile(`(?ms)^` + regexp.QuoteMeta(sel) + `\s*\{([^}]*)\}`)
		m := re.FindStringSubmatch(cleanCSS)
		if len(m) < 2 {
			t.Fatalf("app.css missing base rule for %s", sel)
		}
		if !overflowHiddenRe.MatchString(m[1]) {
			t.Fatalf("app.css %s must enforce overflow: hidden, got: %q", sel, strings.TrimSpace(m[1]))
		}
		if !height100Re.MatchString(m[1]) {
			t.Fatalf("app.css %s must enforce height: 100%%, got: %q", sel, strings.TrimSpace(m[1]))
		}
	}
	basePaneMatch := regexp.MustCompile(`(?ms)^\.settings-pane\s*\{([^}]*)\}`).FindStringSubmatch(cleanCSS)
	if len(basePaneMatch) < 2 {
		t.Fatal("app.css missing base .settings-pane rule")
	}
	if !height100Re.MatchString(basePaneMatch[1]) || !regexp.MustCompile(`(?i)\boverflow-y\s*:\s*auto\s*;`).MatchString(basePaneMatch[1]) {
		t.Fatalf("app.css base .settings-pane must enforce height: 100%% and overflow-y: auto, got: %q", strings.TrimSpace(basePaneMatch[1]))
	}
	projMgrBtnMatch := regexp.MustCompile(`(?ms)^\.proj-mgr-btn\s*\{([^}]*)\}`).FindStringSubmatch(cleanCSS)
	if len(projMgrBtnMatch) < 2 || !regexp.MustCompile(`(?i)\bborder\s*:\s*none\s*;`).MatchString(projMgrBtnMatch[1]) {
		t.Fatal("app.css .proj-mgr-btn must exist and explicitly set border: none")
	}

	// 5a. Static HTML check: #manage-projects-btn exists in index.html with class="proj-mgr-btn" and data-action="open-projects-modal".
	indexHTML := readAsset("index.html")
	manageBtnTag := regexp.MustCompile(`<button\b[^>]*\bid="manage-projects-btn"[^>]*>`).FindString(indexHTML)
	if manageBtnTag == "" {
		t.Fatal("index.html missing <button> with id=\"manage-projects-btn\"")
	}
	if !strings.Contains(manageBtnTag, `class="proj-mgr-btn"`) {
		t.Fatalf("index.html #manage-projects-btn missing class=\"proj-mgr-btn\": %s", manageBtnTag)
	}
	if !strings.Contains(manageBtnTag, `data-action="open-projects-modal"`) {
		t.Fatalf("index.html #manage-projects-btn missing data-action=\"open-projects-modal\": %s", manageBtnTag)
	}

	// Behavioral verification in Node vm harness across all embedded scripts in ScriptLoadOrder.
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	tmpDir := t.TempDir()
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, rerr := fs.ReadFile(staticFS, scriptRel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, rerr)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if merr := os.MkdirAll(filepath.Dir(dst), 0o700); merr != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, merr)
		}
		if werr := os.WriteFile(dst, jsBytes, 0o600); werr != nil {
			t.Fatalf("write %s: %v", scriptRel, werr)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');

const scriptFiles = process.argv.slice(2);
let anyScrollIntoViewCalls = 0;

function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}

function makeEl(id, tag = 'div') {
  const attrs = new Map();
  const elListeners = {};
  return {
    id, tagName: tag.toUpperCase(), value: '', placeholder: '', title: '', lang: 'en', innerHTML: '', textContent: '', hidden: false,
    disabled: false, style: { setProperty() {} }, dataset: {}, scrollTop: 0, scrollLeft: 0,
    scrollHeight: 0, scrollWidth: 0, clientHeight: 400, clientWidth: 1280, offsetTop: 0, offsetHeight: 0,
    classList: makeClassList(), className: '',
    setAttribute(k, v) {
      const s = String(v);
      attrs.set(k, s);
      if (k === 'lang') this.lang = s;
      if (k === 'placeholder') this.placeholder = s;
      if (k === 'title') this.title = s;
    },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    hasAttribute(k) { return attrs.has(k); },
    addEventListener(ev, fn) { elListeners[ev] = elListeners[ev] || []; elListeners[ev].push(fn); },
    removeEventListener() {},
    dispatch(ev, payload) { (elListeners[ev] || []).forEach(fn => fn(payload || {})); },
    focus() {}, select() {}, click() { (elListeners.click || []).forEach(fn => fn({ currentTarget: this, target: this })); },
    contains(other) { return other === this; },
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 0, right: 276, top: 0, bottom: 100, width: 276, height: 100 }; },
    scrollIntoView() { anyScrollIntoViewCalls++; }
  };
}

const elements = new Map();
const getEl = (id) => {
  if (!elements.has(id)) elements.set(id, makeEl(id));
  return elements.get(id);
};
const docRoot = makeEl('html-root', 'html');

// Real-browser-faithful #settings-host stub:
// - Writing host.innerHTML rebuilds child nodes (.settings-shell, .settings-nav, .settings-pane, .settings-content)
//   with scrollTop reset to 0 and increments settingsHostInnerHTMLWrites.
// - Updating existingNav.innerHTML and existingContent.innerHTML preserves the .settings-pane instance and scrollTop.
const settingsHost = getEl('settings-host');
let settingsHostInnerHTMLWrites = 0;
let settingsHostRawHTML = '';
let settingsShellNode = null;
let settingsNavNode = null;
let settingsPaneNode = null;
let settingsContentNode = null;
let paneScrollTopValue = 0;
let trackPaneZeroResets = false;
let paneScrollTopZeroResets = 0;
let deferSmoothScrollTo = false;
const paneScrollToCalls = [];
const restoreFocusOpts = [];
const retentionInputNodes = new Map();

const settingsSecSystemNode = {
  id: 'settings-sec-system',
  offsetTop: 920,
  get offsetParent() { return settingsPaneNode; },
  scrollIntoView() { anyScrollIntoViewCalls++; }
};
const settingsHeadNode = {
  offsetHeight: 56,
  scrollIntoView() { anyScrollIntoViewCalls++; }
};
const codeWrapToggleStub = {
  id: '',
  dataset: { action: 'settings-toggle-field', field: 'code_wrap' },
  getAttribute(k) {
    if (k === 'data-action') return 'settings-toggle-field';
    if (k === 'data-field') return 'code_wrap';
    return null;
  },
  focus(opts) {
    restoreFocusOpts.push(opts || null);
    ctx.document.activeElement = codeWrapToggleStub;
  },
  scrollIntoView() { anyScrollIntoViewCalls++; }
};

Object.defineProperty(settingsHost, 'innerHTML', {
  configurable: true,
  enumerable: true,
  get() {
    if (settingsNavNode && settingsContentNode) {
      return settingsNavNode.innerHTML + '\n' + settingsContentNode.innerHTML;
    }
    return settingsHostRawHTML;
  },
  set(val) {
    settingsHostInnerHTMLWrites++;
    settingsHostRawHTML = String(val || '');
    if (
      settingsHostRawHTML.includes('class="settings-shell"') &&
      settingsHostRawHTML.includes('class="settings-nav"') &&
      settingsHostRawHTML.includes('class="settings-pane"') &&
      settingsHostRawHTML.includes('class="settings-content"')
    ) {
      settingsShellNode = makeEl('', 'div');
      settingsNavNode = makeEl('', 'nav');
      settingsContentNode = makeEl('', 'div');
      let settingsContentRawHTML = '';
      const syncRetentionInputsFromHTML = (html) => {
        retentionInputNodes.clear();
        const inpRe = /<input\b[^>]*id="(settings-retention-[^"]+)"[^>]*>/g;
        let m;
        while ((m = inpRe.exec(html)) !== null) {
          const tagStr = m[0];
          const inpId = m[1];
          const inp = makeEl(inpId, 'input');
          const attrVal = (name) => {
            const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
            const am = new RegExp('(?:^|\\s)' + escaped + '="([^"]*)"').exec(tagStr);
            return am ? am[1] : null;
          };
          const retentionField = attrVal('data-settings-retention-field') || '';
          const minAttr = attrVal('data-min') || '';
          const maxAttr = attrVal('data-max') || '';
          const allowZeroAttr = attrVal('data-allow-zero') || '';
          const committedValueAttr = attrVal('data-committed-value');
          inp.value = attrVal('value') || '';
          inp.setAttribute('data-settings-retention-field', retentionField);
          inp.setAttribute('data-min', minAttr);
          inp.setAttribute('data-max', maxAttr);
          inp.setAttribute('data-allow-zero', allowZeroAttr);
          inp.dataset = {
            settingsRetentionField: retentionField,
            min: minAttr,
            max: maxAttr,
            allowZero: allowZeroAttr
          };
          if (committedValueAttr !== null) {
            inp.setAttribute('data-committed-value', committedValueAttr);
            inp.dataset.committedValue = committedValueAttr;
          }
          inp.selectionStart = inp.value.length;
          inp.selectionEnd = inp.value.length;
          inp.setSelectionRange = (s, e) => {
            inp.selectionStart = s;
            inp.selectionEnd = e;
          };
          inp.focus = (opts) => {
            restoreFocusOpts.push(opts || null);
            ctx.document.activeElement = inp;
          };
          elements.set(inpId, inp);
          retentionInputNodes.set(inpId, inp);
        }
      };
      Object.defineProperty(settingsContentNode, 'innerHTML', {
        configurable: true,
        enumerable: true,
        get() { return settingsContentRawHTML; },
        set(v) {
          settingsContentRawHTML = String(v || '');
          syncRetentionInputsFromHTML(settingsContentRawHTML);
        }
      });

      const navStart = settingsHostRawHTML.indexOf('<nav class="settings-nav"');
      const navEnd = settingsHostRawHTML.indexOf('</nav>');
      if (navStart >= 0 && navEnd > navStart) {
        const gt = settingsHostRawHTML.indexOf('>', navStart);
        settingsNavNode.innerHTML = gt >= 0 ? settingsHostRawHTML.slice(gt + 1, navEnd) : '';
      }
      const contentMarker = '<div class="settings-content">';
      const contentStart = settingsHostRawHTML.indexOf(contentMarker);
      settingsContentNode.innerHTML = contentStart >= 0
        ? settingsHostRawHTML.slice(contentStart + contentMarker.length)
        : settingsHostRawHTML;

      if (trackPaneZeroResets && paneScrollTopValue > 0) {
        paneScrollTopZeroResets++;
      }
      paneScrollTopValue = 0;

      const pane = makeEl('', 'div');
      pane.offsetTop = 40;
      Object.defineProperty(pane, 'scrollTop', {
        configurable: true,
        enumerable: true,
        get() { return paneScrollTopValue; },
        set(v) {
          const next = Number(v) || 0;
          if (trackPaneZeroResets && paneScrollTopValue > 0 && next === 0) {
            paneScrollTopZeroResets++;
          }
          paneScrollTopValue = next;
        }
      });
      pane.scrollTo = (opts) => {
        paneScrollToCalls.push(opts);
        if (opts && typeof opts === 'object' && typeof opts.top === 'number') {
          if (!(deferSmoothScrollTo && opts.behavior === 'smooth')) {
            pane.scrollTop = opts.top;
          }
        }
      };
      pane.querySelector = (sel) => {
        if (sel === '.settings-head') {
          return settingsContentNode.innerHTML.includes('class="settings-head"') ? settingsHeadNode : null;
        }
        if (sel === '#settings-sec-system') {
          return settingsContentNode.innerHTML.includes('id="settings-sec-system"') ? settingsSecSystemNode : null;
        }
        if (sel === '.settings-content') {
          return settingsContentNode;
        }
        return null;
      };
      settingsPaneNode = pane;
    } else {
      settingsShellNode = null;
      settingsNavNode = null;
      settingsPaneNode = null;
      settingsContentNode = null;
    }
  }
});

settingsHost.querySelector = (sel) => {
  if (sel === '.settings-shell') return settingsShellNode;
  if (sel === '.settings-nav') return settingsNavNode;
  if (sel === '.settings-pane') return settingsPaneNode;
  if (sel === '.settings-content') return settingsContentNode;
  if (sel === '[data-action="settings-toggle-field"][data-field="code_wrap"]') {
    return (settingsContentNode && settingsContentNode.innerHTML.includes('data-action="settings-toggle-field" data-field="code_wrap"'))
      ? codeWrapToggleStub
      : null;
  }
  const idMatch = /^\[id="([^"]+)"\]$/.exec(sel);
  if (idMatch && retentionInputNodes.has(idMatch[1])) {
    return retentionInputNodes.get(idMatch[1]);
  }
  const retFieldMatch = /^\[data-settings-retention-field="([^"]+)"\]$/.exec(sel);
  if (retFieldMatch) {
    for (const node of retentionInputNodes.values()) {
      if (node.dataset && node.dataset.settingsRetentionField === retFieldMatch[1]) {
        return node;
      }
    }
  }
  return null;
};
settingsHost.contains = (node) => (
  node === settingsHost ||
  node === settingsShellNode ||
  node === settingsNavNode ||
  node === settingsPaneNode ||
  node === settingsContentNode ||
  node === codeWrapToggleStub ||
  Array.from(retentionInputNodes.values()).includes(node)
);

let modalBoxRawHTML = '';
let checkedDefaultLinkValues = [];
let projAddDefaultLinkNodes = [];
let checkedEditLinkValues = [];
const modalFormInputIds = [
  'proj-add-name', 'proj-add-path', 'proj-add-id', 'proj-add-mono',
  'proj-add-accent', 'proj-add-category', 'proj-add-error'
];
const modalBox = getEl('modal-box');
Object.defineProperty(modalBox, 'innerHTML', {
  configurable: true,
  enumerable: true,
  get() { return modalBoxRawHTML; },
  set(val) {
    modalBoxRawHTML = String(val || '');
    for (const mid of modalFormInputIds) {
      if (modalBoxRawHTML.includes('id="' + mid + '"')) {
        const tag = (mid === 'proj-add-accent' || mid === 'proj-add-category')
          ? 'select'
          : (mid === 'proj-add-error' ? 'div' : 'input');
        const fresh = makeEl(mid, tag);
        if (mid === 'proj-add-accent') fresh.value = 'aqua';
        if (mid === 'proj-add-category') fresh.value = 'app';
        elements.set(mid, fresh);
      }
    }
    projAddDefaultLinkNodes = [];
    const addCbRe = /<input[^>]*name="proj-add-default-link"[^>]*value="([^"]*)"([^>]*)>/g;
    let m;
    while ((m = addCbRe.exec(modalBoxRawHTML)) !== null) {
      projAddDefaultLinkNodes.push({ value: m[1], checked: /\bchecked\b/.test(m[2]) });
    }
  }
});
modalBox.querySelectorAll = (sel) => {
  if (sel === 'input[name="proj-add-default-link"]') {
    return projAddDefaultLinkNodes;
  }
  if (sel === 'input[name="proj-add-default-link"]:checked') {
    const fromNodes = projAddDefaultLinkNodes.filter((n) => n.checked);
    if (fromNodes.length > 0) return fromNodes;
    return checkedDefaultLinkValues.map((v) => ({ value: v, checked: true }));
  }
  if (sel === 'input[name="proj-edit-link"]:checked') {
    return checkedEditLinkValues.map((v) => ({ value: v, checked: true }));
  }
  return [];
};

const listeners = {};
const calls = [];
const wsInstances = [];
const storageMap = new Map();
let nextTimer = 1;
let pendingTimers = [];

function cloneObj(o) {
  return JSON.parse(JSON.stringify(o));
}

const fixtureAvailableModels = [
  {
    model_id: 'model-a', display_name: 'Model A', engine_id: 'eng-1', behavior_profile_id: 'prof-a',
    efforts: ['low', 'medium', 'high', 'xhigh'], default_effort: 'high', supports_mid_turn_steer: true, vision: true
  }
];

let fixtureProjects = [
  {
    id: 'proj-a', monogram: 'ALP', display_name: 'alpha', root_path: '/tmp/workspace/alpha',
    accent_token: 'aqua', category_glyph: 'app', pinned_rank: 1, session_count: 1, needs_attention_count: 0,
    default_linked_project_ids: []
  },
  {
    id: 'proj-b', monogram: 'BET', display_name: 'beta', root_path: '/tmp/workspace/beta',
    accent_token: 'blue', category_glyph: 'app', pinned_rank: 2, session_count: 0, needs_attention_count: 0,
    default_linked_project_ids: []
  }
];

let fixtureSettings = {
  theme: 'everforest-dark',
  ui_language: 'en',
  agent_language: 'default',
  default_mode: 'act',
  default_unattended: false,
  send_key: 'enter',
  thinking_display: 'collapse_on_reply',
  font_scale: 'default',
  code_wrap: false,
  hide_flow_sessions: true,
  notify_browser: false,
  notify_sound: false,
  max_warm_workers: 0,
  light_concurrency: 0,
  heavy_concurrency: 0,
  flow_session_retention_hours: 0,
  flow_node_retention_hours: 0,
  flow_node_auto_dismiss_hours: 0,
  session_auto_archive_hours: 0,
  feature_models: {}
};
let settingsRevision = 3;
let staleSettingsRespOverride = null;
let failNextSettingsPatch = false;

const defaultWarmWorkers = 3;
const defaultLightConc = 4;
const defaultHeavyConc = 1;
const defaultFlowSessionRet = 72;
const defaultFlowNodeRet = 168;
const defaultFlowAutoDismiss = 24;
const defaultSessionAutoArchive = 0;

function buildSettingsResp() {
  const effWarm = fixtureSettings.max_warm_workers > 0 ? fixtureSettings.max_warm_workers : defaultWarmWorkers;
  const effLight = fixtureSettings.light_concurrency > 0 ? fixtureSettings.light_concurrency : defaultLightConc;
  const effHeavy = fixtureSettings.heavy_concurrency > 0 ? fixtureSettings.heavy_concurrency : defaultHeavyConc;
  const effFlowSessionRet = fixtureSettings.flow_session_retention_hours > 0 ? fixtureSettings.flow_session_retention_hours : defaultFlowSessionRet;
  const effFlowNodeRet = fixtureSettings.flow_node_retention_hours > 0 ? fixtureSettings.flow_node_retention_hours : defaultFlowNodeRet;
  const effFlowAutoDismiss = fixtureSettings.flow_node_auto_dismiss_hours > 0 ? fixtureSettings.flow_node_auto_dismiss_hours : defaultFlowAutoDismiss;
  const effSessionAutoArchive = fixtureSettings.session_auto_archive_hours > 0 ? fixtureSettings.session_auto_archive_hours : defaultSessionAutoArchive;
  const baseChat = { engine_id: 'eng-1', model_id: 'model-a', display_name: 'Model A', behavior_profile_id: 'prof-a', effort: 'high' };
  return {
    settings: cloneObj(fixtureSettings),
    revision: settingsRevision,
    default_chat_model: { engine_id: 'eng-1', model_id: 'model-a', behavior_profile_id: 'prof-a', effort: 'high' },
    feature_slots: ['chat', 'flow_agent', 'architect'].map((slot) => ({
      slot,
      overridden: false,
      baseline: cloneObj(baseChat),
      effective: cloneObj(baseChat),
      stale_reason: ''
    })),
    available_models: cloneObj(fixtureAvailableModels),
    system_info: {
      engines_count: 1,
      projects_count: fixtureProjects.length,
      quota_mode: 'local',
      auth_enabled: false,
      archive_attached: false,
      disallow_models_count: 0,
      default_max_warm_workers: defaultWarmWorkers,
      default_light_concurrency: defaultLightConc,
      default_heavy_concurrency: defaultHeavyConc,
      effective_max_warm_workers: effWarm,
      effective_light_concurrency: effLight,
      effective_heavy_concurrency: effHeavy,
      default_flow_session_retention_hours: defaultFlowSessionRet,
      default_flow_node_retention_hours: defaultFlowNodeRet,
      default_flow_node_auto_dismiss_hours: defaultFlowAutoDismiss,
      default_session_auto_archive_hours: defaultSessionAutoArchive,
      effective_flow_session_retention_hours: effFlowSessionRet,
      effective_flow_node_retention_hours: effFlowNodeRet,
      effective_flow_node_auto_dismiss_hours: effFlowAutoDismiss,
      effective_session_auto_archive_hours: effSessionAutoArchive
    }
  };
}

const sessionIdle = {
  id: 's-1', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
  accent_token: 'aqua', title: 'Workspace Session', mode: 'act', unattended_mode: false,
  source: 'web', active_flow_run_id: null, flow_node_id: null,
  role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', effort: 'high',
  attention_state: 'idle', turn_count: 1, updated_at: 1000
};

const ctx = {
  console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
  localStorage: {
    getItem: (k) => (storageMap.has(k) ? storageMap.get(k) : null),
    setItem: (k, v) => { storageMap.set(k, String(v)); },
    removeItem: (k) => { storageMap.delete(k); }
  },
  navigator: {
    language: 'en-US',
    languages: ['en-US'],
    clipboard: { writeText: async () => {} }
  },
  WebSocket: class FakeWS {
    constructor(url) {
      calls.push({ kind: 'ws', url });
      this.url = url;
      this.readyState = 1;
      this.handlers = {};
      wsInstances.push(this);
    }
    addEventListener(ev, fn) {
      this.handlers[ev] = this.handlers[ev] || [];
      this.handlers[ev].push(fn);
    }
    emit(ev, payload) {
      (this.handlers[ev] || []).forEach(fn => fn(payload));
    }
    close() {
      this.readyState = 3;
      this.emit('close', {});
    }
  },
  IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
  setTimeout: (fn, ms) => { const id = nextTimer++; pendingTimers.push({ id, fn, ms }); return id; },
  clearTimeout: (id) => { pendingTimers = pendingTimers.filter(t => t.id !== id); },
  setInterval: () => 1,
  clearInterval: () => {},
  fetch: async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    const body = opts && opts.body;
    calls.push({ kind: 'fetch', method, url, body });
    const makeResp = (status, obj) => ({
      ok: status >= 200 && status < 300,
      status,
      headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
      json: async () => obj,
      text: async () => JSON.stringify(obj)
    });
    if (url.startsWith('/api/v1/bootstrap')) {
      const effWarm = fixtureSettings.max_warm_workers > 0 ? fixtureSettings.max_warm_workers : defaultWarmWorkers;
      return makeResp(200, {
        projects: cloneObj(fixtureProjects),
        general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
        workers_summary: { warm: 1, max_warm: effWarm, running: 0 },
        quota: [{ allowed: true, bucket: 'default', remaining_ratio: 0.9, quota_warning: false }],
        offload_leases: [],
        available_models: cloneObj(fixtureAvailableModels),
        settings: cloneObj(fixtureSettings),
        settings_revision: settingsRevision,
        default_chat_model: { engine_id: 'eng-1', model_id: 'model-a', behavior_profile_id: 'prof-a', effort: 'high' },
        sessions: { needs_attention: [], active_now: [], recent: [cloneObj(sessionIdle)] },
        active_flows: [],
        events_delta: [],
        latest_seq: 5
      });
    }
    if (url === '/api/v1/ops' && method === 'GET') {
      return makeResp(200, {
        incidents: [], reversible_facts: [], knowledge_proposals: [],
        knowledge_flags: { stale_terms: [], grandfathered_skills: [] },
        engine_inspector: {
          engines: { 'eng-1': { Command: 'fake-acp', SupportsMidTurnSteer: true } },
          routing: { Roles: { implementer: { Engine: 'eng-1', Model: 'model-a', BehaviorProfile: 'prof-a' } } },
          profiles: { 'prof-a': { EditStrategy: { Mode: 'fuzzy_4stage', MaxSingleEditLines: 80 } } },
          audits: {},
          available_models: cloneObj(fixtureAvailableModels)
        }
      });
    }
    if (url === '/api/v1/settings' && method === 'GET') {
      if (staleSettingsRespOverride) {
        const resp = cloneObj(staleSettingsRespOverride);
        staleSettingsRespOverride = null;
        return makeResp(200, resp);
      }
      return makeResp(200, buildSettingsResp());
    }
    if (url === '/api/v1/settings' && method === 'PATCH') {
      if (failNextSettingsPatch) {
        failNextSettingsPatch = false;
        return makeResp(500, { error: { code: 'internal_error', message: 'simulated settings save failure' } });
      }
      const patch = JSON.parse(body || '{}');
      for (const k of Object.keys(patch)) {
        fixtureSettings[k] = patch[k];
      }
      settingsRevision++;
      return makeResp(200, buildSettingsResp());
    }
    if (url === '/api/v1/projects' && method === 'POST') {
      const req = JSON.parse(body || '{}');
      const created = {
        id: req.id || 'proj-new',
        monogram: req.monogram || 'NEW',
        display_name: req.display_name,
        root_path: req.root_path,
        accent_token: req.accent_token || 'aqua',
        category_glyph: req.category_glyph || 'app',
        default_linked_project_ids: Array.isArray(req.default_linked_project_ids) ? req.default_linked_project_ids : [],
        pinned_rank: fixtureProjects.length + 1,
        session_count: 0,
        needs_attention_count: 0
      };
      fixtureProjects = fixtureProjects.filter((p) => p.id !== created.id).concat([created]);
      return makeResp(201, { project: cloneObj(created), projects: cloneObj(fixtureProjects) });
    }
    if (url.startsWith('/api/v1/projects/') && method === 'PATCH') {
      const targetID = decodeURIComponent(url.slice('/api/v1/projects/'.length));
      const req = JSON.parse(body || '{}');
      let updated = null;
      fixtureProjects = fixtureProjects.map((p) => {
        if (p.id !== targetID) return p;
        updated = Object.assign({}, p, {
          default_linked_project_ids: Array.isArray(req.default_linked_project_ids)
            ? req.default_linked_project_ids
            : p.default_linked_project_ids
        });
        return updated;
      });
      if (!updated) {
        return makeResp(404, { error: { code: 'not_found', message: 'project not found' } });
      }
      return makeResp(200, { project: cloneObj(updated), projects: cloneObj(fixtureProjects) });
    }
    if (url.startsWith('/api/v1/projects/') && method === 'DELETE') {
      const targetID = decodeURIComponent(url.slice('/api/v1/projects/'.length));
      fixtureProjects = fixtureProjects.filter((p) => p.id !== targetID);
      return makeResp(200, { deleted: true, id: targetID, projects: cloneObj(fixtureProjects) });
    }
    if (url.startsWith('/api/v1/sessions?') && method === 'GET') {
      return makeResp(200, { sessions: [cloneObj(sessionIdle)] });
    }
    if (url.startsWith('/api/v1/sessions/s-1?')) {
      return makeResp(200, { session: cloneObj(sessionIdle), events: [], checkpoints: [], prompt_queue: [], handoff_card: null });
    }
    if (url === '/api/v1/sessions/s-1/evidence') {
      return makeResp(404, { error: { code: 'not_found', message: 'none' } });
    }
    return makeResp(200, {});
  },
  document: {
    readyState: 'complete',
    activeElement: null,
    documentElement: docRoot,
    body: { classList: makeClassList() },
    getElementById: (id) => {
      if (id === 'settings-sec-system') {
        return (settingsContentNode && settingsContentNode.innerHTML.includes('id="settings-sec-system"'))
          ? settingsSecSystemNode
          : null;
      }
      return getEl(id);
    },
    querySelectorAll: () => [],
    addEventListener: (ev, fn) => { listeners[ev] = listeners[ev] || []; listeners[ev].push(fn); }
  },
  window: {
    innerWidth: 1280, innerHeight: 800,
    location: { protocol: 'http:', host: '127.0.0.1:8790', hash: '' },
    history: { replaceState() {} },
    matchMedia: () => ({ matches: false, media: '', addEventListener() {}, removeEventListener() {} }),
    visualViewport: { height: 800, addEventListener() {} },
    addEventListener() {}
  }
};

vm.createContext(ctx);
for (const scriptPath of scriptFiles) {
  vm.runInContext(fs.readFileSync(scriptPath, 'utf8'), ctx, { filename: scriptPath });
}

async function flush(ticks = 16) {
  for (let i = 0; i < ticks; i++) {
    await new Promise(r => setImmediate(r));
  }
}

(async () => {
  await flush(18);
  const AceLab = ctx.window.AceLab;
  const clickHandlers = listeners.click || [];
  const clickActionEl = (actionEl) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-action]' ? actionEl : null }
  }));
  const clickAction = (dataset) => clickActionEl({ dataset });
  const clickView = (view) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-view]' ? { dataset: { view }, classList: { contains: (c) => c === 'rail-btn' } } : null }
  }));
  const changeHandlers = listeners.change || [];
  const fireChange = (target) => changeHandlers.forEach(fn => fn({ target }));

  // 1. Thinking trace Japanese wording verification in I18N.ja and rendered Settings view.
  assert.strictEqual(
    AceLab.I18N.ja['settings.thinking_display.collapse_on_reply'],
    '応答完了で折りたたむ',
    'I18N.ja[settings.thinking_display.collapse_on_reply] must equal 応答完了で折りたたむ'
  );
  for (const k of Object.keys(AceLab.I18N.ja)) {
    assert(
      !String(AceLab.I18N.ja[k]).includes('応答開始で折りたたむ'),
      'I18N.ja[' + k + '] must not contain outdated wording 応答開始で折りたたむ'
    );
  }

  // Open Settings view and verify Japanese rendering of thinking trace option.
  clickView('settings');
  await flush(16);
  assert.strictEqual(AceLab.state.view, 'settings', 'switched to settings view');
  assert.strictEqual(settingsHostInnerHTMLWrites, 1, 'initial render builds settings shell once');
  assert(settingsPaneNode !== null && settingsNavNode !== null && settingsContentNode !== null, 'settings shell nodes mounted');

  clickAction({ action: 'settings-set-field', field: 'ui_language', val: 'ja' });
  await flush(16);
  assert.strictEqual(AceLab.t('settings.thinking_display.collapse_on_reply'), '応答完了で折りたたむ', 'AceLab.t returns exact ja thinking wording');
  const jaSettingsHTML = settingsHost.innerHTML;
  assert(jaSettingsHTML.includes('応答完了で折りたたむ'), 'rendered ja settings includes 応答完了で折りたたむ');
  assert(!jaSettingsHTML.includes('応答開始で折りたたむ'), 'rendered ja settings must not include 応答開始で折りたたむ');

  clickAction({ action: 'settings-set-field', field: 'ui_language', val: 'en' });
  await flush(16);

  // 3. Settings scroll preservation:
  //    - Set .settings-pane.scrollTop = 420 (and nav scroll), trigger renderSettingsView(),
  //      and simulate setting toggle + async PATCH save while focused inside settings.
  //    - Assert exact scrollTop === 420 preserved with zero resets to 0 and zero shell teardowns.
  //    - Assert scrollToSettingsSection('system') scrolls .settings-pane directly without calling scrollIntoView.
  const initialPane = settingsHost.querySelector('.settings-pane');
  const initialNav = settingsHost.querySelector('.settings-nav');
  assert(initialPane && initialNav, 'initial .settings-pane and .settings-nav exist');
  initialPane.scrollTop = 420;
  initialNav.scrollTop = 35;
  initialNav.scrollLeft = 12;
  trackPaneZeroResets = true;
  paneScrollTopZeroResets = 0;

  AceLab.renderSettingsView();
  assert.strictEqual(settingsHostInnerHTMLWrites, 1, 're-rendering settings must not rewrite #settings-host outer shell');
  assert.strictEqual(settingsHost.querySelector('.settings-pane'), initialPane, '.settings-pane DOM node preserved across renderSettingsView()');
  assert.strictEqual(initialPane.scrollTop, 420, '.settings-pane.scrollTop stays 420 after direct renderSettingsView()');
  assert.strictEqual(initialNav.scrollTop, 35, '.settings-nav.scrollTop preserved across renderSettingsView()');
  assert.strictEqual(initialNav.scrollLeft, 12, '.settings-nav.scrollLeft preserved across renderSettingsView()');
  assert.strictEqual(paneScrollTopZeroResets, 0, '.settings-pane.scrollTop never reset to 0 during direct renderSettingsView()');

  // Simulate setting toggle + async save with focus on the toggle inside #settings-host.
  ctx.document.activeElement = codeWrapToggleStub;
  restoreFocusOpts.length = 0;
  const patchesBeforeToggle = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length;
  clickAction({ action: 'settings-toggle-field', field: 'code_wrap' });
  // Check synchronously right after optimistic saving render:
  assert.strictEqual(AceLab.state.settingsSaveState, 'saving', 'toggle transitions settingsSaveState to saving');
  assert.strictEqual(settingsHostInnerHTMLWrites, 1, 'optimistic saving render preserves settings shell');
  assert.strictEqual(settingsHost.querySelector('.settings-pane'), initialPane, 'optimistic saving render preserves .settings-pane instance');
  assert.strictEqual(initialPane.scrollTop, 420, '.settings-pane.scrollTop stays 420 during optimistic saving render');
  assert.strictEqual(paneScrollTopZeroResets, 0, '.settings-pane.scrollTop never reset to 0 during optimistic saving render');

  await flush(16);
  const patchesAfterToggle = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.strictEqual(patchesAfterToggle.length, patchesBeforeToggle + 1, 'setting toggle dispatches exactly 1 PATCH /api/v1/settings');
  assert.deepStrictEqual(JSON.parse(patchesAfterToggle[patchesAfterToggle.length - 1].body), { code_wrap: true }, 'toggle PATCH sends { code_wrap: true }');
  assert.strictEqual(AceLab.state.settingsSaveState, 'saved', 'setting toggle finishes in saved state');
  assert.strictEqual(AceLab.state.settings.code_wrap, true, 'code_wrap updated to true');
  assert.strictEqual(settingsHostInnerHTMLWrites, 1, 'confirmed save render preserves settings shell');
  assert.strictEqual(settingsHost.querySelector('.settings-pane'), initialPane, 'confirmed save render preserves .settings-pane instance');
  assert.strictEqual(initialPane.scrollTop, 420, '.settings-pane.scrollTop stays 420 after toggle/save completes');
  assert.strictEqual(paneScrollTopZeroResets, 0, '.settings-pane.scrollTop never reset to 0 across toggle/save cycle');
  assert(restoreFocusOpts.length >= 2, 'focus restored across saving and saved renders');
  for (const fo of restoreFocusOpts) {
    assert(fo && fo.preventScroll === true, 'restoreSettingsFocus must call focus({ preventScroll: true })');
  }
  ctx.document.activeElement = null;

  // Verify scrollToSettingsSection('system') scrolls .settings-pane directly without calling scrollIntoView.
  anyScrollIntoViewCalls = 0;
  paneScrollToCalls.length = 0;
  AceLab.scrollToSettingsSection('system');
  assert.strictEqual(anyScrollIntoViewCalls, 0, 'scrollToSettingsSection(system) must NOT call scrollIntoView');
  assert.strictEqual(paneScrollToCalls.length, 1, 'scrollToSettingsSection(system) calls .settings-pane.scrollTo once');
  assert.strictEqual(paneScrollToCalls[0].top, 852, 'scrollToSettingsSection(system) computes exact offset (920 - 56 - 12 = 852)');
  assert.strictEqual(paneScrollToCalls[0].behavior, 'smooth', 'scrollToSettingsSection(system) uses smooth scrolling when reduced motion is off');
  assert.strictEqual(initialPane.scrollTop, 852, '.settings-pane.scrollTop updated directly to 852');
  assert.strictEqual(paneScrollTopZeroResets, 0, 'scrollToSettingsSection(system) never reset scrollTop to 0');

  // Clicking settings-nav section='system' also scrolls .settings-pane directly with 0 scrollIntoView calls.
  clickAction({ action: 'settings-nav', section: 'system' });
  assert.strictEqual(anyScrollIntoViewCalls, 0, 'settings-nav click must NOT call scrollIntoView');
  assert.strictEqual(paneScrollToCalls.length, 2, 'settings-nav click triggers direct .settings-pane.scrollTo');
  assert.strictEqual(initialPane.scrollTop, 852, '.settings-pane.scrollTop remains at system section offset');

  // P3 #10 regression: smooth scroll interrupted mid-animation by renderSettingsView() resumes scrolling,
  // while an explicit user wheel event cancels pending smooth scroll and preserves manual scrollTop.
  deferSmoothScrollTo = true;
  initialPane.scrollTop = 300;
  paneScrollToCalls.length = 0;
  AceLab.scrollToSettingsSection('system');
  assert.strictEqual(paneScrollToCalls.length, 1, 'smooth scrollToSettingsSection(system) issues initial scrollTo');
  assert.strictEqual(paneScrollToCalls[0].top, 852, 'smooth scroll target offset is 852');
  assert.strictEqual(initialPane.scrollTop, 300, 'scrollTop still mid-animation at 300 before re-render');
  AceLab.renderSettingsView();
  assert.strictEqual(paneScrollToCalls.length, 2, 'mid-animation renderSettingsView() resumes pending smooth scroll');
  assert.strictEqual(paneScrollToCalls[1].top, 852, 'resumed smooth scroll targets 852');
  initialPane.dispatch('wheel', {});
  initialPane.scrollTop = 260;
  AceLab.renderSettingsView();
  assert.strictEqual(paneScrollToCalls.length, 2, 'user wheel cancels pending smooth scroll (0 extra scrollTo calls)');
  assert.strictEqual(initialPane.scrollTop, 260, 'manual scrollTop preserved after user wheel');
  deferSmoothScrollTo = false;

  // 4. Concurrency UI & WS sync:
  //    - Verify steppers render with defaults (max_warm_workers=3, light_concurrency=4, heavy_concurrency=1).
  //    - Verify boundary clamp at min fires 0 PATCHes.
  //    - Verify clicking settings-step-concurrency dispatches PATCH with stepped value.
  //    - Verify clicking settings-reset-concurrency dispatches 0.
  //    - Verify WS settings_updated with max_warm_workers: 6 updates state.workersSummary.max_warm === 6 and #top-workers-label.
  const defaultSettingsHTML = settingsHost.innerHTML;
  assert(defaultSettingsHTML.includes('data-concurrency-row="max_warm_workers"'), 'max_warm_workers concurrency row rendered');
  assert(defaultSettingsHTML.includes('data-concurrency-row="light_concurrency"'), 'light_concurrency concurrency row rendered');
  assert(defaultSettingsHTML.includes('data-concurrency-row="heavy_concurrency"'), 'heavy_concurrency concurrency row rendered');
  assert(
    defaultSettingsHTML.includes('data-action="settings-step-concurrency" data-field="max_warm_workers" data-dir="1" data-min="1" data-max="16" data-eff="3"'),
    'max_warm_workers stepper renders default effective value 3 (range 1..16)'
  );
  assert(
    defaultSettingsHTML.includes('data-action="settings-step-concurrency" data-field="light_concurrency" data-dir="1" data-min="1" data-max="16" data-eff="4"'),
    'light_concurrency stepper renders default effective value 4 (range 1..16)'
  );
  assert(
    defaultSettingsHTML.includes('data-action="settings-step-concurrency" data-field="heavy_concurrency" data-dir="1" data-min="1" data-max="4" data-eff="1"'),
    'heavy_concurrency stepper renders default effective value 1 (range 1..4)'
  );
  assert(
    defaultSettingsHTML.includes('data-action="settings-step-concurrency" data-field="heavy_concurrency" data-dir="-1" data-min="1" data-max="4" data-eff="1" aria-label="Decrease Heavy exec concurrency" disabled'),
    'heavy_concurrency decrement button disabled at min boundary (eff=1)'
  );
  assert(!defaultSettingsHTML.includes('data-action="settings-reset-concurrency"'), 'no concurrency reset buttons shown when all values are at defaults');

  // Boundary negative check: decrementing at min=1 must dispatch 0 PATCH calls.
  const patchesBeforeClamp = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length;
  clickAction({ action: 'settings-step-concurrency', field: 'heavy_concurrency', dir: '-1', min: '1', max: '4', eff: '1' });
  await flush(10);
  assert.strictEqual(
    calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length,
    patchesBeforeClamp,
    'clamped settings-step-concurrency at min boundary dispatches 0 PATCH requests'
  );

  // Step max_warm_workers from 3 -> 4.
  clickAction({ action: 'settings-step-concurrency', field: 'max_warm_workers', dir: '1', min: '1', max: '16', eff: '3' });
  await flush(16);
  let allPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.strictEqual(allPatches.length, patchesBeforeClamp + 1, 'max_warm_workers step dispatches 1 PATCH');
  assert.deepStrictEqual(JSON.parse(allPatches[allPatches.length - 1].body), { max_warm_workers: 4 }, 'max_warm_workers step PATCH sends { max_warm_workers: 4 }');
  assert.strictEqual(AceLab.state.settings.max_warm_workers, 4, 'state.settings.max_warm_workers updated to 4');
  assert.strictEqual(AceLab.state.workersSummary.max_warm, 4, 'state.workersSummary.max_warm updated to 4 from PATCH response');
  assert.strictEqual(getEl('top-workers-label').textContent, '1/4', '#top-workers-label updated to 1/4');
  assert(settingsHost.innerHTML.includes('data-action="settings-reset-concurrency" data-field="max_warm_workers"'), 'overridden max_warm_workers renders reset button');

  // Step light_concurrency from 4 -> 5.
  clickAction({ action: 'settings-step-concurrency', field: 'light_concurrency', dir: '1', min: '1', max: '16', eff: '4' });
  await flush(16);
  allPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.deepStrictEqual(JSON.parse(allPatches[allPatches.length - 1].body), { light_concurrency: 5 }, 'light_concurrency step PATCH sends { light_concurrency: 5 }');
  assert.strictEqual(AceLab.state.settings.light_concurrency, 5, 'state.settings.light_concurrency updated to 5');
  assert(settingsHost.innerHTML.includes('data-action="settings-reset-concurrency" data-field="light_concurrency"'), 'overridden light_concurrency renders reset button');

  // Step heavy_concurrency from 1 -> 2.
  clickAction({ action: 'settings-step-concurrency', field: 'heavy_concurrency', dir: '1', min: '1', max: '4', eff: '1' });
  await flush(16);
  allPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.deepStrictEqual(JSON.parse(allPatches[allPatches.length - 1].body), { heavy_concurrency: 2 }, 'heavy_concurrency step PATCH sends { heavy_concurrency: 2 }');
  assert.strictEqual(AceLab.state.settings.heavy_concurrency, 2, 'state.settings.heavy_concurrency updated to 2');
  assert(settingsHost.innerHTML.includes('data-action="settings-reset-concurrency" data-field="heavy_concurrency"'), 'overridden heavy_concurrency renders reset button');

  // Reset max_warm_workers back to default (0).
  const patchesBeforeReset = allPatches.length;
  clickAction({ action: 'settings-reset-concurrency', field: 'max_warm_workers' });
  await flush(16);
  allPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.strictEqual(allPatches.length, patchesBeforeReset + 1, 'settings-reset-concurrency dispatches 1 PATCH');
  assert.deepStrictEqual(JSON.parse(allPatches[allPatches.length - 1].body), { max_warm_workers: 0 }, 'settings-reset-concurrency PATCH sends { max_warm_workers: 0 }');
  assert.strictEqual(AceLab.state.settings.max_warm_workers, 0, 'state.settings.max_warm_workers reset to 0');
  assert.strictEqual(AceLab.state.workersSummary.max_warm, 3, 'state.workersSummary.max_warm restored to default 3');
  assert.strictEqual(getEl('top-workers-label').textContent, '1/3', '#top-workers-label restored to 1/3');
  assert(!settingsHost.innerHTML.includes('data-action="settings-reset-concurrency" data-field="max_warm_workers"'), 'reset max_warm_workers hides reset button');

  // 4b. Retention & Auto-Cleanup Settings UI:
  //     - Verify all 4 retention rows render in #settings-sec-system with default provenance hints in EN and JA.
  //     - Verify 0 reset buttons when all 4 fields are at defaults (0).
  //     - Verify valid changes dispatch exact PATCH /api/v1/settings payloads, update provenance, and toggle reset button.
  //     - Verify session_auto_archive_hours supports setting 168 and disabling back to 0.
  //     - Verify invalid/out-of-range inputs dispatch 0 PATCH requests, show an error toast, and restore valid input value.
  //     - Verify clicking settings-reset-retention dispatches { [field]: 0 } and hides reset button.
  const extractSystemSection = (html) => {
    const start = html.indexOf('id="settings-sec-system"');
    assert(start >= 0, 'rendered settings HTML must contain #settings-sec-system');
    const end = html.indexOf('</section>', start);
    return end > start ? html.slice(start, end) : html.slice(start);
  };
  const enSystemHTML = extractSystemSection(settingsHost.innerHTML);
  for (const field of [
    'flow_session_retention_hours',
    'flow_node_retention_hours',
    'flow_node_auto_dismiss_hours',
    'session_auto_archive_hours'
  ]) {
    assert(enSystemHTML.includes('data-retention-row="' + field + '"'), '#settings-sec-system renders retention row ' + field);
    assert(enSystemHTML.includes('id="settings-retention-' + field + '"'), '#settings-sec-system renders input for ' + field);
  }
  assert(enSystemHTML.includes('Retention &amp; Auto-Cleanup'), 'EN #settings-sec-system includes Retention & Auto-Cleanup group heading');
  assert(enSystemHTML.includes('Default: 72h (3d)'), 'EN flow_session_retention_hours default provenance shows 72h (3d)');
  assert(enSystemHTML.includes('Default: 168h (7d)'), 'EN flow_node_retention_hours default provenance shows 168h (7d)');
  assert(enSystemHTML.includes('Default: 24h (1d)'), 'EN flow_node_auto_dismiss_hours default provenance shows 24h (1d)');
  assert(enSystemHTML.includes('Default: Off'), 'EN session_auto_archive_hours default provenance shows Off');
  assert(!enSystemHTML.includes('data-action="settings-reset-retention"'), 'no retention reset buttons shown when all 4 fields are at default 0');
  assert.strictEqual(getEl('settings-retention-flow_session_retention_hours').value, '72', 'default input value for flow_session_retention_hours is 72');
  assert.strictEqual(getEl('settings-retention-flow_node_retention_hours').value, '168', 'default input value for flow_node_retention_hours is 168');
  assert.strictEqual(getEl('settings-retention-flow_node_auto_dismiss_hours').value, '24', 'default input value for flow_node_auto_dismiss_hours is 24');
  assert.strictEqual(getEl('settings-retention-session_auto_archive_hours').value, '0', 'default input value for session_auto_archive_hours is 0');

  // Verify Japanese (ui_language: 'ja') rendering of all 4 default retention provenance hints.
  clickAction({ action: 'settings-set-field', field: 'ui_language', val: 'ja' });
  await flush(16);
  const jaSystemHTML = extractSystemSection(settingsHost.innerHTML);
  assert(jaSystemHTML.includes('保持期間と自動クリーンアップ'), 'JA #settings-sec-system includes localized retention group heading');
  assert(jaSystemHTML.includes('既定: 72時間 (3日)'), 'JA flow_session_retention_hours default provenance shows 72時間 (3日)');
  assert(jaSystemHTML.includes('既定: 168時間 (7日)'), 'JA flow_node_retention_hours default provenance shows 168時間 (7日)');
  assert(jaSystemHTML.includes('既定: 24時間 (1日)'), 'JA flow_node_auto_dismiss_hours default provenance shows 24時間 (1日)');
  assert(jaSystemHTML.includes('既定: オフ'), 'JA session_auto_archive_hours default provenance shows オフ');
  assert(!jaSystemHTML.includes('data-action="settings-reset-retention"'), 'JA default retention rows render zero reset buttons');

  // Switch back to EN for subsequent exact assertions.
  clickAction({ action: 'settings-set-field', field: 'ui_language', val: 'en' });
  await flush(16);

  // Change flow_session_retention_hours to '48' -> 1 PATCH { flow_session_retention_hours: 48 }, shows 48h (2d), renders reset button.
  const patchesBeforeRetFlowSess = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length;
  const flowSessInp = getEl('settings-retention-flow_session_retention_hours');
  flowSessInp.value = '48';
  fireChange(flowSessInp);
  await flush(16);
  allPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.strictEqual(allPatches.length, patchesBeforeRetFlowSess + 1, 'flow_session_retention_hours change dispatches 1 PATCH');
  assert.deepStrictEqual(JSON.parse(allPatches[allPatches.length - 1].body), { flow_session_retention_hours: 48 }, 'flow_session_retention_hours PATCH sends { flow_session_retention_hours: 48 }');
  assert.strictEqual(AceLab.state.settings.flow_session_retention_hours, 48, 'state.settings.flow_session_retention_hours updated to 48');
  const afterFlowSessHTML = extractSystemSection(settingsHost.innerHTML);
  assert(afterFlowSessHTML.includes('Overridden: 48h (2d) · Default: 72h (3d)'), 'overridden flow_session_retention_hours displays 48h (2d) provenance');
  assert(afterFlowSessHTML.includes('data-action="settings-reset-retention" data-field="flow_session_retention_hours"'), 'overridden flow_session_retention_hours renders reset button');
  assert.strictEqual(getEl('settings-retention-flow_session_retention_hours').value, '48', 're-rendered flow_session_retention_hours input has value 48');

  // P1-4 regression: while flow_session_retention_hours is overridden to 48, typing the default '72'
  // normalizes the PATCH to { flow_session_retention_hours: 0 }, clears overridden state, and hides the Reset button.
  const patchesBeforeDefaultNorm = allPatches.length;
  const flowSessDefaultInp = getEl('settings-retention-flow_session_retention_hours');
  flowSessDefaultInp.value = '72';
  fireChange(flowSessDefaultInp);
  await flush(16);
  allPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.strictEqual(allPatches.length, patchesBeforeDefaultNorm + 1, 'P1-4: typing default 72 dispatches 1 PATCH');
  assert.deepStrictEqual(
    JSON.parse(allPatches[allPatches.length - 1].body),
    { flow_session_retention_hours: 0 },
    'P1-4: typing default 72 dispatches { flow_session_retention_hours: 0 }'
  );
  assert.strictEqual(AceLab.state.settings.flow_session_retention_hours, 0, 'P1-4: state.settings.flow_session_retention_hours normalized to 0');
  const afterDefaultNormHTML = extractSystemSection(settingsHost.innerHTML);
  assert(
    afterDefaultNormHTML.includes('Default: 72h (3d)') && !afterDefaultNormHTML.includes('Overridden:'),
    'P1-4: typing default 72 clears overridden provenance state'
  );
  assert(
    !afterDefaultNormHTML.includes('data-action="settings-reset-retention" data-field="flow_session_retention_hours"'),
    'P1-4: typing default 72 hides Reset button for flow_session_retention_hours'
  );
  assert.strictEqual(getEl('settings-retention-flow_session_retention_hours').value, '72', 'P1-4: input displays default 72');

  // Re-override flow_session_retention_hours to 48 so the explicit Reset button click test below still runs.
  const flowSessReOverrideInp = getEl('settings-retention-flow_session_retention_hours');
  flowSessReOverrideInp.value = '48';
  fireChange(flowSessReOverrideInp);
  await flush(16);
  allPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.strictEqual(AceLab.state.settings.flow_session_retention_hours, 48, 're-overridden flow_session_retention_hours is 48');

  // P1-3 / Round 2 (a) regression: typing uncommitted dirty digits (input.value !== input.dataset.committedValue)
  // into a focused retention <input> survives asynchronous renderSettingsView() re-renders (e.g. from another
  // setting's PATCH/WS update), while an invalid change on the focused input still reverts cleanly with 0 PATCHes.
  const preFocusNodeRetInp = getEl('settings-retention-flow_node_retention_hours');
  assert.strictEqual(preFocusNodeRetInp.getAttribute('data-committed-value'), '168', 'Round 2(a): data-committed-value attribute synced to 168');
  assert.strictEqual(preFocusNodeRetInp.dataset.committedValue, '168', 'Round 2(a): dataset.committedValue synced to 168');
  assert.strictEqual(preFocusNodeRetInp.value, preFocusNodeRetInp.dataset.committedValue, 'Round 2(a) precondition: input starts clean committed');
  preFocusNodeRetInp.focus();
  preFocusNodeRetInp.value = '12';
  preFocusNodeRetInp.setSelectionRange(2, 2);
  assert.notStrictEqual(preFocusNodeRetInp.value, preFocusNodeRetInp.dataset.committedValue, 'Round 2(a) precondition: focused retention input is dirty');
  assert.strictEqual(ctx.document.activeElement, preFocusNodeRetInp, 'P1-3 precondition: retention input is focused');
  const patchesBeforeUncommitted = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length;
  // Trigger an asynchronous PATCH on an unrelated setting (notify_sound) that re-renders #settings-host twice (saving + saved).
  clickAction({ action: 'settings-toggle-field', field: 'notify_sound' });
  await flush(16);
  const postFocusNodeRetInp = getEl('settings-retention-flow_node_retention_hours');
  assert.notStrictEqual(postFocusNodeRetInp, preFocusNodeRetInp, 'P1-3: async renderSettingsView() genuinely replaced the retention <input> DOM node');
  assert.strictEqual(ctx.document.activeElement, postFocusNodeRetInp, 'P1-3: focus restored to recreated retention <input>');
  assert.strictEqual(postFocusNodeRetInp.dataset.committedValue, '168', 'Round 2(a): recreated retention <input> retains committedValue 168');
  assert.strictEqual(postFocusNodeRetInp.value, '12', 'P1-3: uncommitted typed digits survived async renderSettingsView()');
  assert.strictEqual(postFocusNodeRetInp.selectionStart, 2, 'P1-3: caret selectionStart preserved across renderSettingsView()');
  assert.strictEqual(postFocusNodeRetInp.selectionEnd, 2, 'P1-3: caret selectionEnd preserved across renderSettingsView()');
  assert.strictEqual(AceLab.state.settings.flow_node_retention_hours, 0, 'P1-3: uncommitted typing did not mutate flow_node_retention_hours');
  assert.strictEqual(
    calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length,
    patchesBeforeUncommitted + 1,
    'P1-3: only the unrelated notify_sound PATCH fired (0 retention PATCHes)'
  );
  // Also survive a direct WS-triggered renderSettingsView() call while still focused.
  AceLab.renderSettingsView();
  const postDirectRenderInp = getEl('settings-retention-flow_node_retention_hours');
  assert.notStrictEqual(postDirectRenderInp, postFocusNodeRetInp, 'P1-3: direct renderSettingsView() replaced retention <input>');
  assert.strictEqual(ctx.document.activeElement, postDirectRenderInp, 'P1-3: focus preserved across direct renderSettingsView()');
  assert.strictEqual(postDirectRenderInp.dataset.committedValue, '168', 'Round 2(a): committedValue remains 168 across direct renderSettingsView()');
  assert.strictEqual(postDirectRenderInp.value, '12', 'P1-3: uncommitted digits preserved across direct renderSettingsView()');
  // Firing an invalid change on the STILL-focused retention input must revert cleanly to '168' with 0 PATCHes.
  const patchesBeforeFocusedInvalid = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length;
  const focusedToastEl = getEl('toast');
  focusedToastEl.innerHTML = '';
  focusedToastEl.classList.remove('err', 'show');
  postDirectRenderInp.value = '0';
  fireChange(postDirectRenderInp);
  await flush(10);
  assert.strictEqual(
    calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length,
    patchesBeforeFocusedInvalid,
    'P1-3: invalid change on focused retention input dispatches 0 PATCHes'
  );
  assert.strictEqual(focusedToastEl.classList.contains('err'), true, 'P1-3: invalid change on focused input shows error toast');
  assert.strictEqual(getEl('settings-retention-flow_node_retention_hours').value, '168', 'P1-3: invalid change on focused input reverts cleanly to valid value 168');
  ctx.document.activeElement = null;
  // Restore notify_sound back to false cleanly.
  clickAction({ action: 'settings-toggle-field', field: 'notify_sound' });
  await flush(16);
  allPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');

  // Change session_auto_archive_hours to '168', then back to '0' (disabling it).
  const patchesBeforeArchiveOn = allPatches.length;
  const archiveInp = getEl('settings-retention-session_auto_archive_hours');
  archiveInp.value = '168';
  fireChange(archiveInp);
  await flush(16);
  allPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.strictEqual(allPatches.length, patchesBeforeArchiveOn + 1, 'session_auto_archive_hours=168 dispatches 1 PATCH');
  assert.deepStrictEqual(JSON.parse(allPatches[allPatches.length - 1].body), { session_auto_archive_hours: 168 }, 'session_auto_archive_hours PATCH sends { session_auto_archive_hours: 168 }');
  assert.strictEqual(AceLab.state.settings.session_auto_archive_hours, 168, 'state.settings.session_auto_archive_hours updated to 168');
  assert(extractSystemSection(settingsHost.innerHTML).includes('Overridden: 168h (7d) · Default: Off'), 'overridden session_auto_archive_hours displays 168h (7d)');
  assert(extractSystemSection(settingsHost.innerHTML).includes('data-action="settings-reset-retention" data-field="session_auto_archive_hours"'), 'overridden session_auto_archive_hours renders reset button');

  const patchesBeforeArchiveOff = allPatches.length;
  const archiveInp2 = getEl('settings-retention-session_auto_archive_hours');
  archiveInp2.value = '0';
  fireChange(archiveInp2);
  await flush(16);
  allPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.strictEqual(allPatches.length, patchesBeforeArchiveOff + 1, 'session_auto_archive_hours=0 dispatches 1 PATCH');
  assert.deepStrictEqual(JSON.parse(allPatches[allPatches.length - 1].body), { session_auto_archive_hours: 0 }, 'session_auto_archive_hours=0 PATCH sends { session_auto_archive_hours: 0 }');
  assert.strictEqual(AceLab.state.settings.session_auto_archive_hours, 0, 'state.settings.session_auto_archive_hours disabled back to 0');
  assert(!extractSystemSection(settingsHost.innerHTML).includes('data-action="settings-reset-retention" data-field="session_auto_archive_hours"'), 'disabled session_auto_archive_hours hides reset button');

  // Out-of-range and non-integer inputs on flow_node_retention_hours (min=1, max=2160, current=168):
  // each must dispatch 0 PATCH requests, show an error toast, and restore valid value '168'.
  const toastEl = getEl('toast');
  for (const badVal of ['0', '-5', '99999', 'abc', '']) {
    const patchesBeforeBad = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length;
    toastEl.innerHTML = '';
    toastEl.classList.remove('err', 'show');
    const nodeRetInp = getEl('settings-retention-flow_node_retention_hours');
    nodeRetInp.value = badVal;
    fireChange(nodeRetInp);
    await flush(10);
    assert.strictEqual(
      calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length,
      patchesBeforeBad,
      'invalid flow_node_retention_hours value ' + JSON.stringify(badVal) + ' must dispatch 0 PATCH requests'
    );
    assert.strictEqual(toastEl.classList.contains('err'), true, 'invalid value ' + JSON.stringify(badVal) + ' sets error toast class .err');
    assert.strictEqual(toastEl.classList.contains('show'), true, 'invalid value ' + JSON.stringify(badVal) + ' displays toast .show');
    assert(toastEl.innerHTML.includes('1') && toastEl.innerHTML.includes('2160'), 'error toast reports valid range 1..2160 for ' + JSON.stringify(badVal));
    assert.strictEqual(getEl('settings-retention-flow_node_retention_hours').value, '168', 'invalid value ' + JSON.stringify(badVal) + ' restores valid input value 168');
    assert.strictEqual(AceLab.state.settings.flow_node_retention_hours, 0, 'invalid value ' + JSON.stringify(badVal) + ' leaves state.settings.flow_node_retention_hours unchanged');
  }

  // Round 2 (b)(i): Click settings-reset-retention while a clean committed retention <input>
  // (input.value === input.dataset.committedValue) remains document.activeElement -> dispatches
  // { flow_session_retention_hours: 0 }, hides reset button, updates focused <input>.value to '72', and keeps focus.
  const focusedRetResetInp = getEl('settings-retention-flow_session_retention_hours');
  focusedRetResetInp.focus();
  assert.strictEqual(ctx.document.activeElement, focusedRetResetInp, 'Round 2(b)(i) precondition: retention input is focused');
  assert.strictEqual(focusedRetResetInp.value, '48', 'Round 2(b)(i) precondition: focused retention input has value 48');
  assert.strictEqual(focusedRetResetInp.dataset.committedValue, '48', 'Round 2(b)(i) precondition: committedValue is 48');
  assert.strictEqual(focusedRetResetInp.getAttribute('data-committed-value'), '48', 'Round 2(b)(i) precondition: data-committed-value attribute is 48');
  assert.strictEqual(focusedRetResetInp.value, focusedRetResetInp.dataset.committedValue, 'Round 2(b)(i) precondition: focused retention input is clean committed');
  const patchesBeforeRetReset = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length;
  clickAction({ action: 'settings-reset-retention', field: 'flow_session_retention_hours' });
  await flush(16);
  allPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.strictEqual(allPatches.length, patchesBeforeRetReset + 1, 'settings-reset-retention dispatches 1 PATCH');
  assert.deepStrictEqual(JSON.parse(allPatches[allPatches.length - 1].body), { flow_session_retention_hours: 0 }, 'settings-reset-retention PATCH sends { flow_session_retention_hours: 0 }');
  assert.strictEqual(AceLab.state.settings.flow_session_retention_hours, 0, 'state.settings.flow_session_retention_hours reset to 0');
  const afterRetResetHTML = extractSystemSection(settingsHost.innerHTML);
  assert(!afterRetResetHTML.includes('data-action="settings-reset-retention"'), 'reset flow_session_retention_hours hides reset button');
  assert(afterRetResetHTML.includes('Default: 72h (3d)') && !afterRetResetHTML.includes('Overridden:'), 'reset flow_session_retention_hours restores default provenance');
  const afterRetResetInp = getEl('settings-retention-flow_session_retention_hours');
  assert.notStrictEqual(afterRetResetInp, focusedRetResetInp, 'Round 2(b)(i): settings-reset-retention re-render replaced retention <input>');
  assert.strictEqual(ctx.document.activeElement, afterRetResetInp, 'Round 2(b)(i): settings-reset-retention keeps focus on retention <input>');
  assert.strictEqual(afterRetResetInp.value, '72', 'reset flow_session_retention_hours updates focused input value to default 72');
  assert.strictEqual(afterRetResetInp.dataset.committedValue, '72', 'Round 2(b)(i): reset updates dataset.committedValue to 72');
  assert.strictEqual(afterRetResetInp.getAttribute('data-committed-value'), '72', 'Round 2(b)(i): reset updates data-committed-value attribute to 72');

  // Round 2 (c): Leading-zero no-op ('0072' when curEff === 72) normalizes input.value back to '72' with 0 PATCHes.
  const patchesBeforeLeadingZero = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length;
  afterRetResetInp.value = '0072';
  fireChange(afterRetResetInp);
  await flush(10);
  assert.strictEqual(
    calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length,
    patchesBeforeLeadingZero,
    'Round 2(c): leading-zero no-op 0072 dispatches 0 PATCH requests'
  );
  assert.strictEqual(afterRetResetInp.value, '72', 'Round 2(c): leading-zero no-op 0072 normalizes input.value to 72');
  assert.strictEqual(AceLab.state.settings.flow_session_retention_hours, 0, 'Round 2(c): leading-zero no-op leaves flow_session_retention_hours unchanged');
  assert.strictEqual(ctx.document.activeElement, afterRetResetInp, 'Round 2(c): leading-zero no-op keeps focus on retention <input>');
  assert.strictEqual(afterRetResetInp.value, afterRetResetInp.dataset.committedValue, 'Round 2(c): normalized input returns to clean committed state');

  // Round 2 (b)(ii): Receiving an external WS settings_updated (via applyResolvedSettings) while a clean
  // committed retention <input> remains document.activeElement updates focused <input>.value while keeping focus.
  assert.strictEqual(wsInstances.length, 1, 'Round 2(b)(ii) precondition: active WebSocket instance available');
  const wsRetRev = AceLab.state.settingsRevision + 1;
  fixtureSettings.flow_session_retention_hours = 96;
  settingsRevision = wsRetRev;
  wsInstances[0].emit('message', {
    data: JSON.stringify({
      type: 'event',
      seq: 0,
      kind: 'settings_updated',
      payload: JSON.stringify({
        revision: wsRetRev,
        settings: cloneObj(fixtureSettings)
      })
    })
  });
  assert.strictEqual(AceLab.state.settings.flow_session_retention_hours, 96, 'Round 2(b)(ii): applyResolvedSettings immediately applies WS flow_session_retention_hours=96');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_flow_session_retention_hours, 96, 'Round 2(b)(ii): applyResolvedSettings updates effective_flow_session_retention_hours=96');
  await flush(16);
  const afterWsRetInp = getEl('settings-retention-flow_session_retention_hours');
  assert.notStrictEqual(afterWsRetInp, afterRetResetInp, 'Round 2(b)(ii): WS settings_updated re-render replaced retention <input>');
  assert.strictEqual(ctx.document.activeElement, afterWsRetInp, 'Round 2(b)(ii): WS settings_updated keeps focus on retention <input>');
  assert.strictEqual(afterWsRetInp.value, '96', 'Round 2(b)(ii): WS settings_updated updates focused retention <input>.value to 96');
  assert.strictEqual(afterWsRetInp.dataset.committedValue, '96', 'Round 2(b)(ii): WS settings_updated updates dataset.committedValue to 96');
  assert.strictEqual(afterWsRetInp.getAttribute('data-committed-value'), '96', 'Round 2(b)(ii): WS settings_updated updates data-committed-value attribute to 96');

  // Round 2 (b)(iii): Rolling back a failed PATCH /api/v1/settings while the retention <input> remains
  // document.activeElement restores focused <input>.value to the previous committed value while keeping focus.
  assert.strictEqual(ctx.document.activeElement, afterWsRetInp, 'Round 2(b)(iii) precondition: retention input is focused');
  assert.strictEqual(afterWsRetInp.value, afterWsRetInp.dataset.committedValue, 'Round 2(b)(iii) precondition: focused retention input is clean committed at 96');
  const patchesBeforeFailedRet = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length;
  failNextSettingsPatch = true;
  afterWsRetInp.value = '120';
  fireChange(afterWsRetInp);
  const optimisticFailInp = getEl('settings-retention-flow_session_retention_hours');
  assert.notStrictEqual(optimisticFailInp, afterWsRetInp, 'Round 2(b)(iii): optimistic PATCH render replaced retention <input>');
  assert.strictEqual(ctx.document.activeElement, optimisticFailInp, 'Round 2(b)(iii): optimistic PATCH render keeps focus on retention <input>');
  assert.strictEqual(optimisticFailInp.value, '120', 'Round 2(b)(iii): optimistic PATCH render shows pending value 120');
  assert.strictEqual(optimisticFailInp.dataset.committedValue, '120', 'Round 2(b)(iii): optimistic PATCH render syncs committedValue 120 before rollback');
  await flush(16);
  assert.strictEqual(
    calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length,
    patchesBeforeFailedRet + 1,
    'Round 2(b)(iii): failed retention change dispatched 1 PATCH /api/v1/settings'
  );
  const rolledBackInp = getEl('settings-retention-flow_session_retention_hours');
  assert.notStrictEqual(rolledBackInp, optimisticFailInp, 'Round 2(b)(iii): PATCH rollback re-render replaced retention <input>');
  assert.strictEqual(ctx.document.activeElement, rolledBackInp, 'Round 2(b)(iii): PATCH rollback keeps focus on retention <input>');
  assert.strictEqual(rolledBackInp.value, '96', 'Round 2(b)(iii): PATCH rollback restores focused <input>.value to previous committed value 96');
  assert.strictEqual(rolledBackInp.dataset.committedValue, '96', 'Round 2(b)(iii): PATCH rollback restores dataset.committedValue to 96');
  assert.strictEqual(AceLab.state.settings.flow_session_retention_hours, 96, 'Round 2(b)(iii): PATCH rollback restores state.settings.flow_session_retention_hours to 96');
  assert.strictEqual(AceLab.state.settingsSaveState, 'error', 'Round 2(b)(iii): failed PATCH sets settingsSaveState to error');

  // Restore flow_session_retention_hours cleanly to default 0 and clear focus before subsequent view tests.
  clickAction({ action: 'settings-reset-retention', field: 'flow_session_retention_hours' });
  await flush(16);
  assert.strictEqual(AceLab.state.settings.flow_session_retention_hours, 0, 'post-Round 2 cleanup: flow_session_retention_hours restored to 0');
  assert.strictEqual(AceLab.state.settingsSaveState, 'saved', 'post-Round 2 cleanup: settingsSaveState restored to saved');
  ctx.document.activeElement = null;

  // WS settings_updated with max_warm_workers: 6 updates state.workersSummary.max_warm === 6 and #top-workers-label without calling bootstrap.
  clickView('chat');
  await flush(10);
  assert.strictEqual(wsInstances.length, 1, 'active WebSocket instance available');
  const ws0 = wsInstances[0];
  const bootFetchesBeforeSettingsWS = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length;
  const nextSettingsRev = AceLab.state.settingsRevision + 3;
  fixtureSettings.max_warm_workers = 6;
  settingsRevision = nextSettingsRev;
  ws0.emit('message', {
    data: JSON.stringify({
      type: 'event',
      seq: 0,
      kind: 'settings_updated',
      payload: JSON.stringify({
        revision: nextSettingsRev,
        settings: cloneObj(fixtureSettings),
        max_warm_workers: 6
      })
    })
  });
  await flush(12);
  assert.strictEqual(AceLab.state.workersSummary.max_warm, 6, 'WS settings_updated sets state.workersSummary.max_warm === 6');
  assert.strictEqual(getEl('top-workers-label').textContent, '1/6', 'WS settings_updated updates #top-workers-label to 1/6');
  assert.strictEqual(AceLab.state.settings.max_warm_workers, 6, 'WS settings_updated updates state.settings.max_warm_workers to 6');
  assert.strictEqual(
    calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length,
    bootFetchesBeforeSettingsWS,
    'WS settings_updated triggers 0 /api/v1/bootstrap calls'
  );

  // Stale lower-revision settings_updated must be ignored.
  ws0.emit('message', {
    data: JSON.stringify({
      type: 'event',
      seq: 0,
      kind: 'settings_updated',
      payload: JSON.stringify({
        revision: nextSettingsRev - 1,
        settings: Object.assign(cloneObj(fixtureSettings), { max_warm_workers: 2 }),
        max_warm_workers: 2
      })
    })
  });
  await flush(8);
  assert.strictEqual(AceLab.state.workersSummary.max_warm, 6, 'stale WS settings_updated must not overwrite state.workersSummary.max_warm');
  assert.strictEqual(getEl('top-workers-label').textContent, '1/6', 'stale WS settings_updated must not overwrite #top-workers-label');

  // P2 #8 regression: loadSettings() returning a stale revision (revision < state.settingsRevision)
  // must NOT clobber state.settingsPayload, state.settings, or state.workersSummary.max_warm.
  await AceLab.loadSettings();
  await flush(8);
  const freshSettingsPayload = AceLab.state.settingsPayload;
  const freshSettingsRev = AceLab.state.settingsRevision;
  assert(freshSettingsPayload && freshSettingsPayload.revision === nextSettingsRev, 'fresh loadSettings() populates state.settingsPayload at latest revision');
  assert.strictEqual(freshSettingsRev, nextSettingsRev, 'state.settingsRevision equals latest revision');
  assert.strictEqual(AceLab.state.workersSummary.max_warm, 6, 'workersSummary.max_warm is 6 before stale loadSettings()');
  const staleResp = buildSettingsResp();
  staleResp.revision = freshSettingsRev - 2;
  staleResp.settings.max_warm_workers = 2;
  staleResp.settings.code_wrap = false;
  staleResp.system_info.effective_max_warm_workers = 2;
  staleSettingsRespOverride = staleResp;
  await AceLab.loadSettings();
  await flush(8);
  assert.strictEqual(AceLab.state.settingsRevision, freshSettingsRev, 'stale loadSettings() must not downgrade state.settingsRevision');
  assert.strictEqual(AceLab.state.settingsPayload, freshSettingsPayload, 'stale loadSettings() must not clobber state.settingsPayload');
  assert.strictEqual(AceLab.state.settingsPayload.revision, freshSettingsRev, 'state.settingsPayload.revision remains latest');
  assert.strictEqual(AceLab.state.settings.max_warm_workers, 6, 'stale loadSettings() must not clobber state.settings.max_warm_workers');
  assert.strictEqual(AceLab.state.settings.code_wrap, true, 'stale loadSettings() must not clobber state.settings.code_wrap');
  assert.strictEqual(AceLab.state.workersSummary.max_warm, 6, 'stale loadSettings() must not clobber state.workersSummary.max_warm');
  assert.strictEqual(getEl('top-workers-label').textContent, '1/6', 'stale loadSettings() must not clobber #top-workers-label');

  // P2-2 regression: calling applyResolvedSettings (and WS settings_updated) with updated retention settings
  // while state.view !== 'settings' recomputes cached state.settingsPayload.system_info.effective_*_hours.
  assert.strictEqual(AceLab.state.view, 'chat', 'P2-2 precondition: current view is chat (!== settings)');
  assert(AceLab.state.settingsPayload && AceLab.state.settingsPayload.system_info, 'P2-2 precondition: cached system_info present');
  const p22BaseRev = AceLab.state.settingsRevision;
  const p22Applied = AceLab.applyResolvedSettings(
    Object.assign(cloneObj(AceLab.state.settings), {
      flow_session_retention_hours: 36,
      flow_node_retention_hours: 96,
      flow_node_auto_dismiss_hours: 12,
      session_auto_archive_hours: 336
    }),
    p22BaseRev + 1
  );
  assert.strictEqual(p22Applied, true, 'P2-2: applyResolvedSettings applies newer revision outside settings view');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_flow_session_retention_hours, 36, 'P2-2: effective_flow_session_retention_hours updated to 36');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_flow_node_retention_hours, 96, 'P2-2: effective_flow_node_retention_hours updated to 96');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_flow_node_auto_dismiss_hours, 12, 'P2-2: effective_flow_node_auto_dismiss_hours updated to 12');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_session_auto_archive_hours, 336, 'P2-2: effective_session_auto_archive_hours updated to 336');

  // Resetting to 0 via applyResolvedSettings falls back to configured default_*_hours in system_info.
  AceLab.applyResolvedSettings(
    Object.assign(cloneObj(AceLab.state.settings), {
      flow_session_retention_hours: 0,
      flow_node_retention_hours: 0,
      flow_node_auto_dismiss_hours: 0,
      session_auto_archive_hours: 0
    }),
    p22BaseRev + 2
  );
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_flow_session_retention_hours, 72, 'P2-2: zero flow_session_retention_hours falls back to default 72');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_flow_node_retention_hours, 168, 'P2-2: zero flow_node_retention_hours falls back to default 168');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_flow_node_auto_dismiss_hours, 24, 'P2-2: zero flow_node_auto_dismiss_hours falls back to default 24');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_session_auto_archive_hours, 0, 'P2-2: zero session_auto_archive_hours falls back to default 0');

  // Verify hard fallback defaults (72, 168, 24, 0) when default_*_hours are absent from cached system_info.
  const savedSysInfo = cloneObj(AceLab.state.settingsPayload.system_info);
  delete AceLab.state.settingsPayload.system_info.default_flow_session_retention_hours;
  delete AceLab.state.settingsPayload.system_info.default_flow_node_retention_hours;
  delete AceLab.state.settingsPayload.system_info.default_flow_node_auto_dismiss_hours;
  delete AceLab.state.settingsPayload.system_info.default_session_auto_archive_hours;
  AceLab.state.settingsPayload.system_info.effective_flow_session_retention_hours = 11;
  AceLab.state.settingsPayload.system_info.effective_flow_node_retention_hours = 22;
  AceLab.state.settingsPayload.system_info.effective_flow_node_auto_dismiss_hours = 3;
  AceLab.state.settingsPayload.system_info.effective_session_auto_archive_hours = 44;
  AceLab.applyResolvedSettings(
    Object.assign(cloneObj(AceLab.state.settings), {
      flow_session_retention_hours: 0,
      flow_node_retention_hours: 0,
      flow_node_auto_dismiss_hours: 0,
      session_auto_archive_hours: 0
    }),
    p22BaseRev + 3
  );
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_flow_session_retention_hours, 72, 'P2-2: fallback effective_flow_session_retention_hours is 72');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_flow_node_retention_hours, 168, 'P2-2: fallback effective_flow_node_retention_hours is 168');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_flow_node_auto_dismiss_hours, 24, 'P2-2: fallback effective_flow_node_auto_dismiss_hours is 24');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_session_auto_archive_hours, 0, 'P2-2: fallback effective_session_auto_archive_hours is 0');
  Object.assign(AceLab.state.settingsPayload.system_info, savedSysInfo);

  // Verify WS settings_updated arriving while outside #view-settings updates effective_*_hours without stale cache.
  const p22WsRev = p22BaseRev + 4;
  settingsRevision = p22WsRev;
  fixtureSettings.flow_session_retention_hours = 48;
  fixtureSettings.flow_node_retention_hours = 120;
  fixtureSettings.flow_node_auto_dismiss_hours = 6;
  fixtureSettings.session_auto_archive_hours = 240;
  ws0.emit('message', {
    data: JSON.stringify({
      type: 'event',
      seq: 0,
      kind: 'settings_updated',
      payload: JSON.stringify({
        revision: p22WsRev,
        settings: cloneObj(fixtureSettings)
      })
    })
  });
  await flush(10);
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_flow_session_retention_hours, 48, 'P2-2 WS: effective_flow_session_retention_hours updated to 48');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_flow_node_retention_hours, 120, 'P2-2 WS: effective_flow_node_retention_hours updated to 120');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_flow_node_auto_dismiss_hours, 6, 'P2-2 WS: effective_flow_node_auto_dismiss_hours updated to 6');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_session_auto_archive_hours, 240, 'P2-2 WS: effective_session_auto_archive_hours updated to 240');

  // 5. Sessions screen Manage Projects UI:
  //    - Phone sidebar renders .proj-mgr-btn with data-action="open-projects-modal".
  //    - openProjectFilterDropdown includes data-action="open-projects-modal".
  //    - Opening 'projects' modal renders registered projects + Add Project form.
  //    - Submitting Add Project validates empty fields (0 POSTs), then posts POST /api/v1/projects.
  //    - 2-step delete-project arms on 1st click (0 DELETE calls) and fires DELETE /api/v1/projects/{id} on 2nd click.
  //    - WS projects_updated updates state.projects and open modal live with 0 bootstrap calls.
  AceLab.renderSidebar();
  const phoneSidebarHTML = getEl('phone-sessions-host').innerHTML;
  assert(
    phoneSidebarHTML.includes('class="proj-mgr-btn"') && phoneSidebarHTML.includes('data-action="open-projects-modal"'),
    'phone sidebar renders .proj-mgr-btn with data-action="open-projects-modal"'
  );

  AceLab.openProjectFilterDropdown(getEl('project-filter-btn'));
  const filterPopoverHTML = getEl('popover-host').innerHTML;
  assert(filterPopoverHTML.includes('data-action="open-projects-modal"'), 'openProjectFilterDropdown includes data-action="open-projects-modal"');
  assert(filterPopoverHTML.includes('Manage projects'), 'openProjectFilterDropdown includes Manage projects label');

  clickAction({ action: 'open-projects-modal' });
  await flush(12);
  assert.strictEqual(AceLab.state.modalKind, 'projects', 'open-projects-modal opens projects modal');
  assert.strictEqual(getEl('modal-backdrop').classList.contains('open'), true, 'modal backdrop is open');
  assert.strictEqual(modalBox.classList.contains('wide'), true, 'projects modal uses wide layout');
  const projectsModalHTML = modalBox.innerHTML;
  assert(
    projectsModalHTML.includes('alpha') &&
    projectsModalHTML.includes('(proj-a)') &&
    projectsModalHTML.includes('/tmp/workspace/alpha') &&
    projectsModalHTML.includes('beta') &&
    projectsModalHTML.includes('(proj-b)') &&
    projectsModalHTML.includes('/tmp/workspace/beta'),
    'projects modal lists registered projects with ids and root paths'
  );
  assert(
    projectsModalHTML.includes('class="btn ghost sm" data-action="toggle-project-links" data-project-id="proj-a"') &&
    projectsModalHTML.includes('class="btn ghost sm" data-action="toggle-project-links" data-project-id="proj-b"'),
    'projects modal renders Links buttons alongside Delete buttons for registered projects'
  );
  assert(
    projectsModalHTML.includes('data-action="delete-project" data-project-id="proj-a" data-armed="0"') &&
    projectsModalHTML.includes('data-action="delete-project" data-project-id="proj-b" data-armed="0"'),
    'projects modal renders unarmed delete-project buttons for registered projects'
  );
  for (const formMarker of [
    'id="proj-add-name"',
    'id="proj-add-path"',
    'id="proj-add-id"',
    'id="proj-add-mono"',
    'id="proj-add-accent"',
    'id="proj-add-category"',
    'id="proj-add-submit"',
    'data-action="submit-create-project"'
  ]) {
    assert(projectsModalHTML.includes(formMarker), 'projects modal Add Project form missing ' + formMarker);
  }

  // P2 #9 inline edit-links UI on existing projects:
  // - toggle-project-links renders inline .popover-checks-wrap with checkboxes for other projects only.
  // - Cancel button closes panel with 0 PATCH requests.
  // - save-project-links dispatches PATCH /api/v1/projects/{id} with { default_linked_project_ids: [...] },
  //   clears state.editingProjectLinksId, updates state.projects, re-renders modal, and shows toast.
  // - closeModal() clears state.editingProjectLinksId.
  const projectPatchesBefore = calls.filter(c => c.method === 'PATCH' && c.url.startsWith('/api/v1/projects/')).length;
  clickAction({ action: 'toggle-project-links', projectId: 'proj-a' });
  await flush(10);
  assert.strictEqual(AceLab.state.editingProjectLinksId, 'proj-a', 'toggle-project-links sets state.editingProjectLinksId');
  const editLinksOpenHTML = modalBox.innerHTML;
  assert(editLinksOpenHTML.includes('class="popover-checks-wrap" data-edit-links-for="proj-a"'), 'inline edit-links renders .popover-checks-wrap panel');
  assert(editLinksOpenHTML.includes('name="proj-edit-link" value="proj-b"'), 'inline edit-links lists checkbox for other project proj-b');
  assert(!editLinksOpenHTML.includes('name="proj-edit-link" value="proj-a"'), 'inline edit-links excludes self-link checkbox for proj-a');
  assert(editLinksOpenHTML.includes('class="btn primary sm" data-action="save-project-links" data-project-id="proj-a"'), 'inline edit-links renders Save links button');
  assert(editLinksOpenHTML.includes('class="btn ghost sm" data-action="toggle-project-links" data-project-id="proj-a"'), 'inline edit-links renders Cancel button');

  // Toggle again (Cancel) closes panel with 0 PATCH calls.
  clickAction({ action: 'toggle-project-links', projectId: 'proj-a' });
  await flush(10);
  assert.strictEqual(AceLab.state.editingProjectLinksId, null, 'Cancel toggle-project-links clears state.editingProjectLinksId');
  assert(!modalBox.innerHTML.includes('name="proj-edit-link"'), 'Cancel closes inline edit-links panel');
  assert.strictEqual(
    calls.filter(c => c.method === 'PATCH' && c.url.startsWith('/api/v1/projects/')).length,
    projectPatchesBefore,
    'Cancel inline edit-links dispatches 0 PATCH requests'
  );

  // Open edit-links for proj-a, check proj-b, and save.
  clickAction({ action: 'toggle-project-links', projectId: 'proj-a' });
  await flush(10);
  checkedEditLinkValues = ['proj-b'];
  clickAction({ action: 'save-project-links', projectId: 'proj-a' });
  await flush(16);
  const projectPatchesAfter = calls.filter(c => c.method === 'PATCH' && c.url.startsWith('/api/v1/projects/'));
  assert.strictEqual(projectPatchesAfter.length, projectPatchesBefore + 1, 'save-project-links dispatches exactly 1 PATCH /api/v1/projects/{id}');
  assert.strictEqual(projectPatchesAfter[projectPatchesAfter.length - 1].url, '/api/v1/projects/proj-a', 'save-project-links targets /api/v1/projects/proj-a');
  assert.deepStrictEqual(
    JSON.parse(projectPatchesAfter[projectPatchesAfter.length - 1].body),
    { default_linked_project_ids: ['proj-b'] },
    'save-project-links sends exact { default_linked_project_ids: ["proj-b"] } payload'
  );
  assert.strictEqual(AceLab.state.editingProjectLinksId, null, 'save-project-links clears state.editingProjectLinksId after save');
  assert.deepStrictEqual(
    AceLab.state.projects.find(p => p.id === 'proj-a').default_linked_project_ids,
    ['proj-b'],
    'save-project-links updates state.projects default_linked_project_ids'
  );
  assert(modalBox.innerHTML.includes('links: proj-b'), 'projects modal re-renders updated links for proj-a');
  assert.strictEqual(getEl('toast').innerHTML, '<span>Default links updated</span>', 'save-project-links shows Default links updated toast');
  assert.strictEqual(getEl('toast').classList.contains('err'), false, 'save-project-links toast is non-error');
  checkedEditLinkValues = [];

  // Verify Japanese i18n alignment for projects.monogram_label, Cancel, Links, and Save links,
  // and verify closeModal() clears state.editingProjectLinksId.
  AceLab.state.settings.ui_language = 'ja';
  clickAction({ action: 'toggle-project-links', projectId: 'proj-a' });
  await flush(10);
  assert.strictEqual(AceLab.state.editingProjectLinksId, 'proj-a', 'editingProjectLinksId set before closeModal check');
  const jaProjectsModalHTML = modalBox.innerHTML;
  assert(jaProjectsModalHTML.includes('モノグラム'), 'ja projects modal resolves projects.monogram_label to モノグラム');
  assert(jaProjectsModalHTML.includes('キャンセル'), 'ja projects modal resolves Cancel button to キャンセル');
  assert(jaProjectsModalHTML.includes('連携を保存'), 'ja projects modal resolves Save links button to 連携を保存');
  AceLab.closeModal();
  assert.strictEqual(AceLab.state.editingProjectLinksId, null, 'closeModal() clears state.editingProjectLinksId');
  AceLab.state.settings.ui_language = 'en';
  clickAction({ action: 'open-projects-modal' });
  await flush(10);

  // Negative validation check: empty name/path must fire 0 POST /api/v1/projects requests.
  getEl('proj-add-name').value = '';
  getEl('proj-add-path').value = '';
  const projectPostsBefore = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/projects').length;
  clickAction({ action: 'submit-create-project' });
  await flush(8);
  assert.strictEqual(
    calls.filter(c => c.method === 'POST' && c.url === '/api/v1/projects').length,
    projectPostsBefore,
    'empty Add Project form submission fires 0 POST /api/v1/projects requests'
  );
  assert(getEl('proj-add-error').textContent.trim().length > 0, 'empty Add Project form sets validation error message');

  // Submit valid Add Project form.
  getEl('proj-add-name').value = 'Gamma Service';
  getEl('proj-add-path').value = '/tmp/workspace/gamma';
  getEl('proj-add-id').value = 'proj-gamma';
  getEl('proj-add-mono').value = 'gam';
  getEl('proj-add-accent').value = 'green';
  getEl('proj-add-category').value = 'app';
  checkedDefaultLinkValues = ['proj-a'];
  clickAction({ action: 'submit-create-project' });
  await flush(16);
  checkedDefaultLinkValues = [];
  const projectPostsAfter = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/projects');
  assert.strictEqual(projectPostsAfter.length, projectPostsBefore + 1, 'valid Add Project form calls POST /api/v1/projects once');
  assert.deepStrictEqual(JSON.parse(projectPostsAfter[projectPostsAfter.length - 1].body), {
    display_name: 'Gamma Service',
    root_path: '/tmp/workspace/gamma',
    id: 'proj-gamma',
    monogram: 'GAM',
    accent_token: 'green',
    category_glyph: 'app',
    default_linked_project_ids: ['proj-a']
  }, 'POST /api/v1/projects sends exact form payload');
  assert.strictEqual(AceLab.state.projects.length, 3, 'state.projects includes newly added project');
  assert(AceLab.state.projects.some(p => p.id === 'proj-gamma' && p.monogram === 'GAM'), 'proj-gamma present in state.projects');
  assert.strictEqual(getEl('proj-add-name').value, '', 'proj-add-name cleared after submit');
  assert.strictEqual(getEl('proj-add-path').value, '', 'proj-add-path cleared after submit');
  assert(
    modalBox.innerHTML.includes('Gamma Service') &&
    modalBox.innerHTML.includes('/tmp/workspace/gamma') &&
    modalBox.innerHTML.includes('links: proj-a'),
    'projects modal re-rendered with newly created project and default links'
  );

  // 2-step delete-project + P1 #5 search refresh on delete:
  // 1st click arms (0 DELETE requests, 0 search refreshes),
  // 2nd click dispatches DELETE /api/v1/projects/proj-gamma, resets projectFilter='ALL', and invokes runSessionSearch().
  AceLab.state.projectFilter = 'GAM';
  AceLab.state.searchQuery = 'gamma-term';
  const deleteBtnTarget = makeEl('del-proj-gamma', 'button');
  deleteBtnTarget.dataset = { action: 'delete-project', projectId: 'proj-gamma', armed: '0' };
  const deletesBefore = calls.filter(c => c.method === 'DELETE' && c.url.startsWith('/api/v1/projects/')).length;
  const searchesBeforeDelete = calls.filter(c => c.method === 'GET' && c.url.startsWith('/api/v1/sessions?')).length;

  clickActionEl(deleteBtnTarget);
  await flush(8);
  assert.strictEqual(deleteBtnTarget.dataset.armed, '1', '1st delete-project click arms target (dataset.armed === "1")');
  assert(deleteBtnTarget.innerHTML.includes('Confirm delete'), '1st delete-project click updates button label to Confirm delete');
  assert.strictEqual(
    calls.filter(c => c.method === 'DELETE' && c.url.startsWith('/api/v1/projects/')).length,
    deletesBefore,
    '1st delete-project click fires 0 DELETE /api/v1/projects requests'
  );
  assert.strictEqual(
    calls.filter(c => c.method === 'GET' && c.url.startsWith('/api/v1/sessions?')).length,
    searchesBeforeDelete,
    '1st delete-project click fires 0 session search refreshes'
  );
  assert.strictEqual(AceLab.state.projects.length, 3, '1st delete-project click leaves state.projects unchanged');

  clickActionEl(deleteBtnTarget);
  await flush(16);
  const deletesAfter = calls.filter(c => c.method === 'DELETE' && c.url.startsWith('/api/v1/projects/'));
  assert.strictEqual(deletesAfter.length, deletesBefore + 1, '2nd delete-project click fires exactly 1 DELETE request');
  assert.strictEqual(deletesAfter[deletesAfter.length - 1].url, '/api/v1/projects/proj-gamma', '2nd delete-project click targets /api/v1/projects/proj-gamma');
  assert.strictEqual(AceLab.state.projects.length, 2, 'deleted project removed from state.projects');
  assert(!AceLab.state.projects.some(p => p.id === 'proj-gamma'), 'proj-gamma no longer in state.projects');
  assert.strictEqual(AceLab.state.projectFilter, 'ALL', 'deleting active filtered project resets projectFilter to ALL');
  assert(!modalBox.innerHTML.includes('(proj-gamma)'), 'projects modal re-rendered without deleted project');
  const searchesAfterDelete = calls.filter(c => c.method === 'GET' && c.url.startsWith('/api/v1/sessions?'));
  assert.strictEqual(searchesAfterDelete.length, searchesBeforeDelete + 1, 'P1 #5: delete-project invokes runSessionSearch() when resetting filter with active searchQuery');
  assert(
    searchesAfterDelete[searchesAfterDelete.length - 1].url.includes('project=ALL') &&
    searchesAfterDelete[searchesAfterDelete.length - 1].url.includes('q=gamma-term'),
    'P1 #5: delete-project search refresh queries project=ALL with active searchQuery'
  );
  AceLab.state.searchQuery = '';

  // P2 #9 draft preservation + WS projects_updated:
  // Typing into #proj-add-name, #proj-add-path, #proj-add-id, #proj-add-mono, #proj-add-accent, #proj-add-category,
  // checking a default link, and having #proj-add-error set must ALL survive an incoming WS projects_updated frame
  // via AceLab.refreshProjectsModalPreserveDraft(), even though modalBox.innerHTML recreates the DOM nodes.
  const preWSNameNode = getEl('proj-add-name');
  const preWSPathNode = getEl('proj-add-path');
  preWSNameNode.value = 'Unsaved Draft Service';
  preWSPathNode.value = '/tmp/workspace/unsaved-draft';
  getEl('proj-add-id').value = 'proj-draft';
  getEl('proj-add-mono').value = 'DRF';
  getEl('proj-add-accent').value = 'orange';
  getEl('proj-add-category').value = 'os';
  getEl('proj-add-error').textContent = 'Pending form notice';
  assert(projAddDefaultLinkNodes.some(n => n.value === 'proj-a'), 'proj-add-default-link checkbox for proj-a exists');
  for (const n of projAddDefaultLinkNodes) {
    n.checked = (n.value === 'proj-a');
  }

  const bootFetchesBeforeProjectsWS = calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length;
  const liveProjectsPayload = [
    {
      id: 'proj-a', monogram: 'ALP', display_name: 'alpha', root_path: '/tmp/workspace/alpha',
      accent_token: 'aqua', category_glyph: 'app', pinned_rank: 1, session_count: 1, needs_attention_count: 0,
      default_linked_project_ids: []
    },
    {
      id: 'proj-delta', monogram: 'DLT', display_name: 'Delta Repo', root_path: '/tmp/workspace/delta',
      accent_token: 'purple', category_glyph: 'app', pinned_rank: 2, session_count: 0, needs_attention_count: 0,
      default_linked_project_ids: ['proj-a']
    }
  ];
  ws0.emit('message', {
    data: JSON.stringify({
      type: 'event',
      seq: 0,
      kind: 'projects_updated',
      payload: JSON.stringify({ projects: liveProjectsPayload })
    })
  });
  await flush(14);
  assert.deepStrictEqual(AceLab.state.projects.map(p => p.id), ['proj-a', 'proj-delta'], 'WS projects_updated updates state.projects live');
  assert.strictEqual(AceLab.state.projects[1].display_name, 'Delta Repo', 'WS projects_updated reflects new project display_name');
  assert.strictEqual(AceLab.state.projects[1].monogram, 'DLT', 'WS projects_updated reflects new project monogram');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.projects_count, 2, 'WS projects_updated syncs system_info.projects_count');
  assert(
    modalBox.innerHTML.includes('Delta Repo') &&
    modalBox.innerHTML.includes('/tmp/workspace/delta') &&
    !modalBox.innerHTML.includes('(proj-b)'),
    'WS projects_updated refreshes open projects modal DOM live'
  );
  assert.notStrictEqual(getEl('proj-add-name'), preWSNameNode, 'modalBox.innerHTML genuinely replaced #proj-add-name DOM node');
  assert.notStrictEqual(getEl('proj-add-path'), preWSPathNode, 'modalBox.innerHTML genuinely replaced #proj-add-path DOM node');
  assert.strictEqual(getEl('proj-add-name').value, 'Unsaved Draft Service', 'P2 #9: refreshProjectsModalPreserveDraft() preserves #proj-add-name across WS projects_updated');
  assert.strictEqual(getEl('proj-add-path').value, '/tmp/workspace/unsaved-draft', 'P2 #9: refreshProjectsModalPreserveDraft() preserves #proj-add-path across WS projects_updated');
  assert.strictEqual(getEl('proj-add-id').value, 'proj-draft', 'P2 #9: refreshProjectsModalPreserveDraft() preserves #proj-add-id');
  assert.strictEqual(getEl('proj-add-mono').value, 'DRF', 'P2 #9: refreshProjectsModalPreserveDraft() preserves #proj-add-mono');
  assert.strictEqual(getEl('proj-add-accent').value, 'orange', 'P2 #9: refreshProjectsModalPreserveDraft() preserves #proj-add-accent');
  assert.strictEqual(getEl('proj-add-category').value, 'os', 'P2 #9: refreshProjectsModalPreserveDraft() preserves #proj-add-category');
  assert.strictEqual(getEl('proj-add-error').textContent, 'Pending form notice', 'P2 #9: refreshProjectsModalPreserveDraft() preserves #proj-add-error');
  assert(
    projAddDefaultLinkNodes.some(n => n.value === 'proj-a' && n.checked === true),
    'P2 #9: refreshProjectsModalPreserveDraft() preserves checked proj-add-default-link checkboxes'
  );
  assert.strictEqual(
    calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/bootstrap')).length,
    bootFetchesBeforeProjectsWS,
    'WS projects_updated triggers 0 /api/v1/bootstrap calls'
  );

  // Negative control for draft preservation harness: plain openModal('projects') wipes form inputs,
  // and refreshProjectsModalPreserveDraft() is a no-op when modalKind !== 'projects'.
  await AceLab.openModal('projects');
  assert.strictEqual(getEl('proj-add-name').value, '', 'plain openModal(projects) resets #proj-add-name');
  assert.strictEqual(getEl('proj-add-path').value, '', 'plain openModal(projects) resets #proj-add-path');
  AceLab.closeModal();
  const modalLoadSeqClosed = AceLab.state.modalLoadSeq;
  await AceLab.refreshProjectsModalPreserveDraft();
  assert.strictEqual(AceLab.state.modalKind, null, 'refreshProjectsModalPreserveDraft() does not open modal when closed');
  assert.strictEqual(AceLab.state.modalLoadSeq, modalLoadSeqClosed, 'refreshProjectsModalPreserveDraft() returns immediately when modalKind !== projects');

  // P1 #5 regression: WS projects_updated preserves state.projectFilter = 'AL' (monogram!) when project AL still exists,
  // and resets to 'ALL' + invokes session search when AL is deleted while searchQuery is non-empty.
  const projAL = {
    id: 'proj-al', monogram: 'AL', display_name: 'Atlas', root_path: '/tmp/workspace/atlas',
    accent_token: 'green', category_glyph: 'app', pinned_rank: 1, session_count: 1, needs_attention_count: 0,
    default_linked_project_ids: []
  };
  const projDelta = liveProjectsPayload[1];
  ws0.emit('message', {
    data: JSON.stringify({
      type: 'event',
      seq: 0,
      kind: 'projects_updated',
      payload: JSON.stringify({ projects: [projAL, projDelta] })
    })
  });
  await flush(12);
  AceLab.state.projectFilter = 'AL';
  AceLab.state.searchQuery = 'atlas-needle';
  const searchesBeforeWSKeep = calls.filter(c => c.method === 'GET' && c.url.startsWith('/api/v1/sessions?')).length;

  // Frame 1: project with monogram 'AL' still exists -> filter stays 'AL', 0 search refreshes.
  ws0.emit('message', {
    data: JSON.stringify({
      type: 'event',
      seq: 0,
      kind: 'projects_updated',
      payload: JSON.stringify({
        projects: [
          projAL,
          Object.assign({}, projDelta, { display_name: 'Delta Repo v2' })
        ]
      })
    })
  });
  await flush(12);
  assert.strictEqual(AceLab.state.projectFilter, 'AL', 'P1 #5: WS projects_updated preserves monogram projectFilter "AL" when project AL still exists');
  assert.strictEqual(
    calls.filter(c => c.method === 'GET' && c.url.startsWith('/api/v1/sessions?')).length,
    searchesBeforeWSKeep,
    'P1 #5: preserving projectFilter "AL" triggers 0 session search requests'
  );

  // Frame 2: project with monogram 'AL' is deleted while searchQuery is non-empty -> filter resets to 'ALL' + invokes search.
  ws0.emit('message', {
    data: JSON.stringify({
      type: 'event',
      seq: 0,
      kind: 'projects_updated',
      payload: JSON.stringify({
        projects: [Object.assign({}, projDelta, { display_name: 'Delta Repo v2' })]
      })
    })
  });
  await flush(14);
  assert.strictEqual(AceLab.state.projectFilter, 'ALL', 'P1 #5: WS projects_updated resets projectFilter to ALL when project AL is deleted');
  const searchesAfterWSDelete = calls.filter(c => c.method === 'GET' && c.url.startsWith('/api/v1/sessions?'));
  assert.strictEqual(
    searchesAfterWSDelete.length,
    searchesBeforeWSKeep + 1,
    'P1 #5: WS projects_updated invokes runSessionSearch() when resetting filter while searchQuery is non-empty'
  );
  assert(
    searchesAfterWSDelete[searchesAfterWSDelete.length - 1].url.includes('project=ALL') &&
    searchesAfterWSDelete[searchesAfterWSDelete.length - 1].url.includes('q=atlas-needle'),
    'P1 #5: WS projects_updated search refresh queries project=ALL with q=atlas-needle'
  );

  process.exit(0);
})().catch(err => { console.error(err); process.exit(1); });
`
	harnessPath := filepath.Join(tmpDir, "settings_scroll_concurrency_projects_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write settings_scroll_concurrency_projects_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA settings scroll, concurrency, and project manager test failed: %v\n%s", cerr, string(out))
	}
}

func TestEmbeddedSPAFlowRedesignGeometryAndBehavior(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()
	tmpDir := t.TempDir()
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, err := fs.ReadFile(staticFS, scriptRel)
		if err != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, err)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, err)
		}
		if err := os.WriteFile(dst, jsBytes, 0o600); err != nil {
			t.Fatalf("write %s: %v", scriptRel, err)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');

const scriptFiles = process.argv.slice(2);

function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}

const elements = new Map();
let activeDocumentEl = null;

function makeEl(id, tag = 'div') {
  const attrs = new Map();
  const elListeners = {};
  let rawHTML = '';
  return {
    id, tagName: tag.toUpperCase(), value: '', textContent: '', placeholder: '', hidden: false,
    disabled: false, style: { width: '', height: '', setProperty() {} }, dataset: {},
    scrollTop: 0, scrollLeft: 0, scrollHeight: 0, scrollWidth: 0, clientHeight: 500, clientWidth: 1000,
    selectionStart: 0, selectionEnd: 0, focusCalls: 0, selectionRangeCalls: [],
    classList: makeClassList(), className: '',
    get innerHTML() { return rawHTML; },
    set innerHTML(v) {
      rawHTML = String(v ?? '');
      if (this._onInnerHTML) this._onInnerHTML(rawHTML);
    },
    scrollTo(opts) {
      if (opts && typeof opts === 'object') {
        if (typeof opts.left === 'number') this.scrollLeft = opts.left;
        if (typeof opts.top === 'number') this.scrollTop = opts.top;
      }
    },
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    hasAttribute(k) { return attrs.has(k); },
    addEventListener(ev, fn) { elListeners[ev] = elListeners[ev] || []; elListeners[ev].push(fn); },
    removeEventListener() {},
    dispatch(ev, payload) { (elListeners[ev] || []).forEach(fn => fn(payload || {})); },
    focus() { this.focusCalls++; activeDocumentEl = this; },
    setSelectionRange(start, end) {
      this.selectionStart = start;
      this.selectionEnd = end;
      this.selectionRangeCalls.push([start, end]);
    },
    select() {},
    click() { (elListeners.click || []).forEach(fn => fn({ currentTarget: this, target: this })); },
    contains(other) { return other === this; },
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 0, right: this.clientWidth || 360, top: 0, bottom: this.clientHeight || 280, width: this.clientWidth || 360, height: this.clientHeight || 280 }; },
    scrollIntoView() {}
  };
}

const getEl = (id) => {
  if (!elements.has(id)) elements.set(id, makeEl(id));
  return elements.get(id);
};

// Wire realistic #flow-filter-group buttons for syncFlowFilterButtons().
const filterBtnAll = makeEl('flow-filter-all', 'button');
filterBtnAll.dataset = { action: 'flow-set-filter', filter: 'all' };
filterBtnAll.classList.add('active');
filterBtnAll.setAttribute('aria-checked', 'true');
const filterBtnActive = makeEl('flow-filter-active', 'button');
filterBtnActive.dataset = { action: 'flow-set-filter', filter: 'active' };
filterBtnActive.setAttribute('aria-checked', 'false');
const filterBtnFailed = makeEl('flow-filter-failed', 'button');
filterBtnFailed.dataset = { action: 'flow-set-filter', filter: 'failed' };
filterBtnFailed.setAttribute('aria-checked', 'false');
const filterGroup = getEl('flow-filter-group');
filterGroup.querySelectorAll = (sel) => sel === '[data-action="flow-set-filter"]' ? [filterBtnAll, filterBtnActive, filterBtnFailed] : [];

// Simulate browser DOM destruction/recreation of #node-steer-in when #node-inspector.innerHTML is replaced.
const inspectorEl = getEl('node-inspector');
inspectorEl._onInnerHTML = (html) => {
  const prev = elements.get('node-steer-in');
  if (prev && activeDocumentEl === prev) {
    activeDocumentEl = null;
  }
  if (html.includes('id="node-steer-in"')) {
    elements.set('node-steer-in', makeEl('node-steer-in', 'input'));
  } else {
    elements.delete('node-steer-in');
  }
};

const listeners = {};
const calls = [];
const clipboardWrites = [];
const storageMap = new Map();
let flowsFixture = [];
let bootstrapActiveFlows = [{ id: 'f-boot', status: 'failed', has_unresolved_failed: true }];
let holdBootFlowsFetch = true;
let releaseBootFlowsFetch = null;
let createdFlowSeq = 0;
let nodeDetailHandler = null;

const fixtureProjects = [
  { id: 'proj-a', monogram: 'ALP', display_name: 'alpha', accent_token: 'aqua', pinned_rank: 1, session_count: 1, needs_attention_count: 0 },
  { id: 'proj-b', monogram: 'BET', display_name: 'beta', accent_token: 'blue', pinned_rank: 2, session_count: 0, needs_attention_count: 0 }
];

const ctx = {
  console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error, Promise,
  localStorage: {
    getItem: (k) => (storageMap.has(k) ? storageMap.get(k) : null),
    setItem: (k, v) => { storageMap.set(k, String(v)); }
  },
  navigator: {
    clipboard: {
      writeText: async (txt) => { clipboardWrites.push(String(txt)); }
    }
  },
  WebSocket: class FakeWS {
    constructor(url) { this.url = url; this.readyState = 1; }
    addEventListener() {}
    close() { this.readyState = 3; }
  },
  IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
  setTimeout: () => 1,
  clearTimeout: () => {},
  setInterval: () => 1,
  clearInterval: () => {},
  fetch: async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    const body = opts && opts.body;
    calls.push({ kind: 'fetch', method, url, body });
    const makeResp = (status, obj) => ({
      ok: status >= 200 && status < 300,
      status,
      headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
      json: async () => obj,
      text: async () => JSON.stringify(obj)
    });
    if (url.startsWith('/api/v1/bootstrap')) {
      return makeResp(200, {
        projects: fixtureProjects,
        general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
        workers_summary: { warm: 1, max_warm: 3, running: 1 },
        quota: [], offload_leases: [], available_models: [],
        sessions: { needs_attention: [], active_now: [], recent: [] },
        active_flows: bootstrapActiveFlows !== null ? bootstrapActiveFlows : flowsFixture,
        events_delta: [], latest_seq: 1
      });
    }
    if (url === '/api/v1/ops') {
      return makeResp(200, { incidents: [], reversible_facts: [], knowledge_flags: {}, engine_inspector: { engines: {}, routing: { roles: {} }, profiles: {}, audits: {} } });
    }
    if (url === '/api/v1/flows?include_graph=true') {
      if (holdBootFlowsFetch) {
        holdBootFlowsFetch = false;
        await new Promise((resolve) => { releaseBootFlowsFetch = resolve; });
      }
      return makeResp(200, { flows: flowsFixture });
    }
    if (url === '/api/v1/flows' && method === 'POST') {
      const parsed = JSON.parse(body || '{}');
      const id = 'f-quick-' + (++createdFlowSeq);
      const created = {
        id,
        title: parsed.title || 'Quick Flow',
        primary_project_id: parsed.primary_project_id || null,
        status: 'running',
        current_wave: 1,
        total_waves: 1,
        created_at: 5000 + createdFlowSeq,
        nodes: (parsed.nodes || []).map((n) => ({ ...n, status: 'running', wave_index: 1, resolution_state: 'unresolved' })),
        edges: []
      };
      flowsFixture = flowsFixture.concat([created]);
      return makeResp(201, created);
    }
    const nodeMatch = /^\/api\/v1\/flows\/([^/]+)\/nodes\/([^/]+)$/.exec(url);
    if (nodeMatch && method === 'GET') {
      const runId = decodeURIComponent(nodeMatch[1]);
      const nodeId = decodeURIComponent(nodeMatch[2]);
      if (nodeDetailHandler) {
        const res = await nodeDetailHandler(runId, nodeId);
        return makeResp(200, res);
      }
      const run = flowsFixture.find(f => f.id === runId);
      const nd = run && Array.isArray(run.nodes) ? run.nodes.find(n => n.id === nodeId) : null;
      return makeResp(200, nd ? { node: { ...nd, run_id: runId } } : {});
    }
    if (url.startsWith('/api/v1/flows/') && method === 'GET') {
      const fid = decodeURIComponent(url.slice('/api/v1/flows/'.length));
      const hit = flowsFixture.find(f => f.id === fid);
      return makeResp(hit ? 200 : 404, hit || { error: { code: 'not_found', message: 'not found' } });
    }
    return makeResp(200, {});
  },
  document: {
    readyState: 'complete',
    body: { classList: makeClassList() },
    get activeElement() { return activeDocumentEl; },
    set activeElement(v) { activeDocumentEl = v; },
    getElementById: (id) => {
      if (id === 'node-steer-in') return elements.get('node-steer-in') || null;
      return getEl(id);
    },
    querySelectorAll: () => [],
    addEventListener: (ev, fn) => { listeners[ev] = listeners[ev] || []; listeners[ev].push(fn); }
  },
  window: {
    innerWidth: 1280, innerHeight: 800,
    location: { protocol: 'http:', host: '127.0.0.1:8790', hash: '' },
    visualViewport: { height: 800, addEventListener() {} },
    addEventListener() {}
  }
};

vm.createContext(ctx);
for (const scriptPath of scriptFiles) {
  vm.runInContext(fs.readFileSync(scriptPath, 'utf8'), ctx, { filename: scriptPath });
}

async function flush(ticks = 12) {
  for (let i = 0; i < ticks; i++) {
    await new Promise(r => setImmediate(r));
  }
}

(async () => {
  await flush(12);
  const AceLab = ctx.window.AceLab;
  assert.strictEqual(AceLab.layoutFlowNodes2D, undefined, 'dead layoutFlowNodes2D helper must not be exported');

  // P1-1 regression:
  // (a) Boot hydration with active_flows: [{ id: 'f-boot', status: 'failed', has_unresolved_failed: true }]
  //     before allFlows loads must immediately show a red #rail-flow-dot (never purple).
  assert.strictEqual(typeof releaseBootFlowsFetch, 'function', 'P1-1 boot precondition: /api/v1/flows?include_graph=true still in-flight');
  assert.strictEqual(AceLab.state.allFlows.length, 0, 'P1-1 boot precondition: allFlows has not loaded yet');
  assert.strictEqual(AceLab.state.currentFlow, null, 'P1-1 boot precondition: currentFlow is null');
  const bootFlowDot = getEl('rail-flow-dot');
  assert.strictEqual(bootFlowDot.hidden, false, 'P1-1: boot hydration with unresolved failed active_flow shows #rail-flow-dot');
  assert.strictEqual(bootFlowDot.className.includes('red'), true, 'P1-1: boot hydration highlights #rail-flow-dot red');
  assert.strictEqual(bootFlowDot.className.includes('purple'), false, 'P1-1: boot hydration must not show purple #rail-flow-dot');
  releaseBootFlowsFetch();
  releaseBootFlowsFetch = null;
  await flush(12);

  // (b) Resolved/acked failed run (status: 'failed', all nodes acked/auto_dismissed) must hide #rail-flow-dot
  //     (never show a stale purple dot).
  const resolvedFailedRun = {
    id: 'f-resolved-fail',
    title: 'Resolved Failed Run',
    status: 'failed',
    has_unresolved_failed: false,
    created_at: 15,
    nodes: [
      { id: 'rf-1', kind: 'agent', wave_index: 1, title: 'Acked Fail', status: 'failed', resolution_state: 'acked' },
      { id: 'rf-2', kind: 'exec', wave_index: 2, title: 'Auto Dismissed Fail', status: 'infra_error', resolution_state: 'auto_dismissed' }
    ],
    edges: [{ from: 'rf-1', to: 'rf-2' }]
  };
  AceLab.state.activeFlows = [{ id: 'f-resolved-fail', status: 'failed', has_unresolved_failed: false }];
  AceLab.state.allFlows = [resolvedFailedRun];
  AceLab.state.currentFlow = resolvedFailedRun;
  AceLab.renderTopStatus();
  assert.strictEqual(bootFlowDot.hidden, true, 'P1-1: resolved/acked failed run hides #rail-flow-dot (no stale purple dot)');

  // Also verify via boot hydration when active_flows only has a resolved failed run (has_unresolved_failed: false).
  bootstrapActiveFlows = [{ id: 'f-resolved-fail', status: 'failed', has_unresolved_failed: false }];
  AceLab.state.allFlows = [];
  AceLab.state.currentFlow = null;
  await AceLab.loadBootstrap(false);
  assert.strictEqual(bootFlowDot.hidden, true, 'P1-1: bootstrap with resolved failed run hides #rail-flow-dot');

  // Reset bootstrap override and flow state for geometry tests below.
  bootstrapActiveFlows = null;
  AceLab.state.activeFlows = [];
  AceLab.state.allFlows = [];
  AceLab.state.currentFlow = null;
  const clickHandlers = listeners.click || [];
  const keydownHandlers = listeners.keydown || [];
  const clickAction = (dataset) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-action]' ? { dataset } : null }
  }));
  const boxesOverlap = (a, b) => a.x < b.right && a.right > b.x && a.y < b.bottom && a.bottom > b.y;
  const segIntersectsBox = (ax, ay, bx, by, box) => {
    let t0 = 0, t1 = 1;
    const dx = bx - ax, dy = by - ay;
    const checks = [[-dx, ax - box.x], [dx, box.right - ax], [-dy, ay - box.y], [dy, box.bottom - ay]];
    for (const [p, q] of checks) {
      if (p === 0) { if (q < 0) return false; }
      else {
        const r = q / p;
        if (p < 0) { if (r > t1) return false; if (r > t0) t0 = r; }
        else { if (r < t0) return false; if (r < t1) t1 = r; }
      }
    }
    return t0 <= t1;
  };

  // =========================================================================
  // 1. 2-Zone NOW Line Oracle (Desktop + Mobile): Empty, Idle, All-Active, Mixed + Forward Closure
  // =========================================================================

  // 1a. 0-node empty flow run -> nowAnchor === null and #now-divider has hidden.
  const emptyRun = { id: 'f-empty', title: 'Empty Run', status: 'queued', created_at: 10, nodes: [], edges: [] };
  for (const compact of [false, true]) {
    const l = AceLab.computeUnifiedFlowLayout([emptyRun], { compact, viewportWidth: compact ? 412 : 1280, viewportHeight: 600 });
    assert.strictEqual(l.nowAnchor, null, '0-node run must produce nowAnchor === null (compact=' + compact + ')');
    assert.strictEqual(l.tracks.length, 0, '0-node run has 0 tracks');
    assert.strictEqual(l.clusters.length, 0, '0-node run has 0 clusters');
    assert.strictEqual(l.interEdges.length, 0, '0-node run has 0 interEdges');
  }
  AceLab.state.view = 'flow';
  AceLab.state.allFlows = [emptyRun];
  AceLab.state.flowsByID = { 'f-empty': emptyRun };
  AceLab.renderFlowView();
  assert.strictEqual(AceLab.state.flowNowAnchor, null, 'empty flow view sets flowNowAnchor === null');
  assert(getEl('dag-canvas').innerHTML.includes('id="now-divider" hidden'), 'empty flow run hides #now-divider');
  assert(!getEl('dag-canvas').innerHTML.includes('flow-cluster'), 'empty flow view renders zero .flow-cluster');

  // 1b. Idle (all terminal nodes: done, canceled, skipped, acked failed, acked infra_error).
  const idleRun = {
    id: 'f-idle', title: 'All Terminal', status: 'done', created_at: 20,
    nodes: [
      { id: 't1', kind: 'agent', wave_index: 1, title: 'Done1', status: 'done', resolution_state: 'unresolved' },
      { id: 't2', kind: 'exec', wave_index: 2, title: 'AckFailed', status: 'failed', resolution_state: 'acked' },
      { id: 't3', kind: 'agent', wave_index: 2, title: 'Skipped', status: 'skipped', resolution_state: 'unresolved' },
      { id: 't4', kind: 'agent', wave_index: 3, title: 'Canceled', status: 'canceled', resolution_state: 'unresolved' },
      { id: 't5', kind: 'exec', wave_index: 3, title: 'AckInfra', status: 'infra_error', resolution_state: 'acked' }
    ],
    edges: [
      { from: 't1', to: 't2' },
      { from: 't1', to: 't3' },
      { from: 't2', to: 't4' },
      { from: 't3', to: 't5' }
    ]
  };
  for (const compact of [false, true]) {
    const l = AceLab.computeUnifiedFlowLayout([idleRun], { compact, viewportWidth: compact ? 412 : 1000, viewportHeight: 600 });
    assert.strictEqual(l.clusters.length, 0, 'idle layout has 0 clusters');
    assert.strictEqual(l.interEdges.length, 0, 'idle layout has 0 interEdges');
    assert(l.nowAnchor !== null, 'idle layout produces non-null nowAnchor');
    assert.strictEqual(l.nodes.length, 5, 'idle layout places all 5 terminal nodes');
    for (const pn of l.nodes) {
      assert.strictEqual(pn.zone, 0, 'idle node ' + pn.id + ' must be in Zone 0');
      assert(pn.col <= -1, 'idle node ' + pn.id + ' col must be <= -1');
      if (!compact) {
        assert(l.nowAnchor.x - pn.right >= 40, 'desktop idle node ' + pn.id + ' strictly LEFT of NOW with >= 40px clearance');
      } else {
        assert(l.nowAnchor.y - pn.bottom >= 28, 'mobile idle node ' + pn.id + ' strictly ABOVE NOW with >= 28px clearance');
      }
    }
    if (!compact) {
      assert(l.nowAnchor.x >= 40 && (l.boardW - l.nowAnchor.x) >= 40, 'desktop idle NOW has two-sided >= 40px board clearance');
    } else {
      assert(l.nowAnchor.y >= 28 && (l.boardH - l.nowAnchor.y) >= 28, 'mobile idle NOW has two-sided >= 28px board clearance');
    }
    for (const e of l.intraEdges) {
      const s = l.nodesByKey[e.runId + ':' + e.from];
      const d = l.nodesByKey[e.runId + ':' + e.to];
      if (!compact) assert(s.right < d.x, 'desktop idle edge strictly L->R');
      else assert(s.bottom < d.y, 'mobile idle edge strictly T->B');
    }
  }

  // 1c. All-Active (genuinely active nodes only: running / unblocked queued).
  const allActiveRun = {
    id: 'f-all-active', title: 'All Active', status: 'running', created_at: 30,
    nodes: [
      { id: 'a1', kind: 'agent', wave_index: 1, title: 'RunA', status: 'running', resolution_state: 'unresolved' },
      { id: 'a2', kind: 'exec', wave_index: 1, title: 'RunB', status: 'running', resolution_state: 'unresolved' },
      { id: 'a3', kind: 'exec', wave_index: 2, title: 'QueuedB', status: 'queued', resolution_state: 'unresolved' },
      { id: 'a4', kind: 'agent', wave_index: 2, title: 'QueuedC', status: 'queued', resolution_state: 'unresolved' }
    ],
    edges: [
      { from: 'a1', to: 'a3' },
      { from: 'a2', to: 'a4' }
    ]
  };
  for (const compact of [false, true]) {
    const l = AceLab.computeUnifiedFlowLayout([allActiveRun], { compact, viewportWidth: compact ? 412 : 1000, viewportHeight: 600 });
    assert.strictEqual(l.clusters.length, 0, 'all-active layout has 0 clusters');
    assert.strictEqual(l.interEdges.length, 0, 'all-active layout has 0 interEdges');
    assert(l.nowAnchor !== null, 'all-active layout produces non-null nowAnchor');
    assert.strictEqual(l.nodes.length, 4, 'all-active layout places all 4 active nodes');
    for (const trk of l.tracks) {
      assert.strictEqual(trk.hasZone1, true, 'all-active track ' + trk.id + ' hasZone1 === true');
    }
    for (const pn of l.nodes) {
      assert.strictEqual(pn.zone, 1, 'all-active node ' + pn.id + ' must be in Zone 1');
      assert.strictEqual(pn.isBlocked, false, 'all-active node ' + pn.id + ' is not blocked');
      assert(pn.col >= 0, 'all-active node ' + pn.id + ' col must be >= 0');
      if (!compact) {
        assert(pn.x - l.nowAnchor.x >= 40, 'desktop all-active node ' + pn.id + ' strictly RIGHT of NOW with >= 40px clearance');
      } else {
        assert(pn.y - l.nowAnchor.y >= 28, 'mobile all-active node ' + pn.id + ' strictly BELOW NOW with >= 28px clearance');
      }
    }
    if (!compact) {
      assert(l.nowAnchor.x >= 40 && (l.boardW - l.nowAnchor.x) >= 40, 'desktop all-active NOW has two-sided >= 40px board clearance');
    } else {
      assert(l.nowAnchor.y >= 28 && (l.boardH - l.nowAnchor.y) >= 28, 'mobile all-active NOW has two-sided >= 28px board clearance');
    }
  }

  // 1c-failed. Unresolved failed, unresolved infra_error, and their blocked queued downstream nodes stay in Zone 0.
  const failedBlockedRun = {
    id: 'f-failed-blocked', title: 'Failed & Blocked Zone 0', status: 'failed', created_at: 35,
    nodes: [
      { id: 'fb1', kind: 'exec', wave_index: 1, title: 'FailUnres', status: 'failed', resolution_state: 'unresolved' },
      { id: 'fb2', kind: 'agent', wave_index: 1, title: 'InfraUnres', status: 'infra_error', resolution_state: 'unresolved' },
      { id: 'fb3', kind: 'agent', wave_index: 2, title: 'BlockedAfterFail', status: 'queued', resolution_state: 'unresolved' },
      { id: 'fb4', kind: 'exec', wave_index: 2, title: 'BlockedAfterInfra', status: 'queued', resolution_state: 'unresolved' }
    ],
    edges: [
      { from: 'fb1', to: 'fb3' },
      { from: 'fb2', to: 'fb4' }
    ]
  };
  for (const compact of [false, true]) {
    const l = AceLab.computeUnifiedFlowLayout([failedBlockedRun], { compact, viewportWidth: compact ? 412 : 1000, viewportHeight: 600 });
    assert(l.nowAnchor !== null, 'failed/blocked layout produces non-null nowAnchor');
    assert.strictEqual(l.nodes.length, 4, 'failed/blocked layout places all 4 nodes');
    assert.strictEqual(l.tracks.length, 2, 'failed/blocked layout decomposes into 2 tracks');
    for (const trk of l.tracks) {
      assert.strictEqual(trk.hasZone1, false, 'failed/blocked track ' + trk.id + ' must have hasZone1 === false');
      assert.strictEqual(trk.hasFailed, true, 'failed/blocked track ' + trk.id + ' must have hasFailed === true');
    }
    for (const pn of l.nodes) {
      assert.strictEqual(pn.zone, 0, 'failed/blocked node ' + pn.id + ' must be in Zone 0 (never lingering in Zone 1)');
      assert(pn.col <= -1, 'failed/blocked node ' + pn.id + ' col must be <= -1');
      if (!compact) {
        assert(l.nowAnchor.x - pn.right >= 40, 'desktop failed/blocked node ' + pn.id + ' strictly LEFT of NOW with >= 40px clearance');
      } else {
        assert(l.nowAnchor.y - pn.bottom >= 28, 'mobile failed/blocked node ' + pn.id + ' strictly ABOVE NOW with >= 28px clearance');
      }
    }
    assert.strictEqual(l.nodesByKey['f-failed-blocked:fb3'].isBlocked, true, 'fb3 downstream of failed fb1 is blocked');
    assert.strictEqual(l.nodesByKey['f-failed-blocked:fb4'].isBlocked, true, 'fb4 downstream of infra_error fb2 is blocked');
    for (const e of l.intraEdges) {
      const s = l.nodesByKey[e.runId + ':' + e.from];
      const d = l.nodesByKey[e.runId + ':' + e.to];
      assert(s.zone <= d.zone, 'failed/blocked edge ' + e.from + '->' + e.to + ' satisfies s.zone <= d.zone');
      if (!compact) assert(s.right < d.x, 'desktop failed/blocked edge ' + e.from + '->' + e.to + ' strictly L->R');
      else assert(s.bottom < d.y, 'mobile failed/blocked edge ' + e.from + '->' + e.to + ' strictly T->B');
    }
  }

  // 1d. Mixed (Zone 0 + Zone 1 + forward topological closure: done/skipped descendants of active nodes forced into Zone 1;
  //     failed/canceled/blocked-queued nodes stay in Zone 0; unblocked queued child of done node sits in Zone 1).
  const mixedClosureRun = {
    id: 'f-mixed', title: 'Mixed Forward Closure', status: 'running', created_at: 40,
    nodes: [
      { id: 'm0', kind: 'agent', wave_index: 1, title: 'M0 Done', status: 'done', resolution_state: 'unresolved' },
      { id: 'm1', kind: 'agent', wave_index: 2, title: 'M1 Done', status: 'done', resolution_state: 'unresolved' },
      { id: 'm2', kind: 'agent', wave_index: 3, title: 'M2 Running', status: 'running', resolution_state: 'unresolved' },
      { id: 'm3', kind: 'exec', wave_index: 4, title: 'M3 DoneDesc', status: 'done', resolution_state: 'unresolved' },
      { id: 'm4', kind: 'agent', wave_index: 5, title: 'M4 SkipDesc', status: 'skipped', resolution_state: 'unresolved' },
      { id: 'm5', kind: 'exec', wave_index: 2, title: 'M5 AckFail', status: 'failed', resolution_state: 'acked' },
      { id: 'm6', kind: 'agent', wave_index: 3, title: 'M6 BlockedQueued', status: 'queued', resolution_state: 'unresolved' },
      { id: 'm7', kind: 'exec', wave_index: 3, title: 'M7 UnresFail', status: 'failed', resolution_state: 'unresolved' },
      { id: 'm8', kind: 'agent', wave_index: 4, title: 'M8 CancelDesc', status: 'canceled', resolution_state: 'unresolved' },
      { id: 'm9', kind: 'agent', wave_index: 3, title: 'M9 UnblockedQueued', status: 'queued', resolution_state: 'unresolved' }
    ],
    edges: [
      { from: 'm0', to: 'm1' },
      { from: 'm1', to: 'm2' },
      { from: 'm2', to: 'm3' },
      { from: 'm3', to: 'm4' },
      { from: 'm0', to: 'm5' },
      { from: 'm5', to: 'm6' },
      { from: 'm1', to: 'm7' },
      { from: 'm7', to: 'm8' },
      { from: 'm1', to: 'm9' }
    ]
  };
  const expectedZ0 = new Set(['m0', 'm1', 'm5', 'm6', 'm7', 'm8']);
  const expectedZ1 = new Set(['m2', 'm3', 'm4', 'm9']);
  for (const compact of [false, true]) {
    const l = AceLab.computeUnifiedFlowLayout([mixedClosureRun], { compact, viewportWidth: compact ? 412 : 1280, viewportHeight: 600 });
    assert.strictEqual(l.clusters.length, 0, 'mixed layout has 0 clusters');
    assert.strictEqual(l.interEdges.length, 0, 'mixed layout has 0 interEdges');
    assert(l.nowAnchor !== null, 'mixed layout has non-null nowAnchor');
    assert.strictEqual(l.nodesByKey['f-mixed:m6'].isBlocked, true, 'm6 downstream of acked-failed m5 is blocked into Zone 0');
    assert.strictEqual(l.nodesByKey['f-mixed:m9'].isBlocked, false, 'm9 downstream of done m1 is unblocked in Zone 1');
    for (const pn of l.nodes) {
      if (expectedZ0.has(pn.id)) {
        assert.strictEqual(pn.zone, 0, pn.id + ' must remain in Zone 0');
        if (!compact) assert(l.nowAnchor.x - pn.right >= 40, 'desktop Zone 0 ' + pn.id + ' >= 40px left of NOW');
        else assert(l.nowAnchor.y - pn.bottom >= 28, 'mobile Zone 0 ' + pn.id + ' >= 28px above NOW');
      } else {
        assert(expectedZ1.has(pn.id), 'unexpected node ' + pn.id);
        assert.strictEqual(pn.zone, 1, pn.id + ' (including forward-closure descendants) must be in Zone 1');
        if (!compact) assert(pn.x - l.nowAnchor.x >= 40, 'desktop Zone 1 ' + pn.id + ' >= 40px right of NOW');
        else assert(pn.y - l.nowAnchor.y >= 28, 'mobile Zone 1 ' + pn.id + ' >= 28px below NOW');
      }
    }
    if (!compact) {
      assert(l.nowAnchor.x >= 40 && (l.boardW - l.nowAnchor.x) >= 40, 'desktop mixed NOW has two-sided >= 40px clearance');
    } else {
      assert(l.nowAnchor.y >= 28 && (l.boardH - l.nowAnchor.y) >= 28, 'mobile mixed NOW has two-sided >= 28px clearance');
    }
    for (let i = 0; i < l.nodes.length; i++) {
      for (let j = i + 1; j < l.nodes.length; j++) {
        assert(!boxesOverlap(l.nodes[i], l.nodes[j]), 'zero overlapping nodes in mixed layout');
      }
    }
    for (const e of l.intraEdges) {
      const s = l.nodesByKey[e.runId + ':' + e.from];
      const d = l.nodesByKey[e.runId + ':' + e.to];
      assert(s.zone <= d.zone, 'edge ' + e.from + '->' + e.to + ' must NEVER cross Zone 1 -> Zone 0');
      if (!compact) {
        assert(s.right < d.x, 'desktop mixed edge ' + e.from + '->' + e.to + ' strictly L->R (zero right-to-left across NOW)');
      } else {
        assert(s.bottom < d.y, 'mobile mixed edge ' + e.from + '->' + e.to + ' strictly T->B');
      }
    }
  }

  // 1e. Hybrid select DAG + Retry restoration to Zone 1:
  //     p1 (failed, unresolved) -> sel (select, queued) & d1 (agent, queued)
  //     p2 (running) -> sel (select, queued)
  //     Before retry: p1 & blocked d1 in Zone 0; p2 & unblocked sel in Zone 1; all edges strictly L->R / T->B.
  //     After retrying p1 (status: 'running'): p1 and unblocked downstream d1 move back into Zone 1!
  const hybridSelectRun = {
    id: 'f-hybrid-sel', title: 'Hybrid Select DAG', status: 'running', created_at: 45,
    nodes: [
      { id: 'p1', kind: 'exec', wave_index: 1, title: 'BranchFail', status: 'failed', resolution_state: 'unresolved' },
      { id: 'p2', kind: 'agent', wave_index: 1, title: 'BranchRun', status: 'running', resolution_state: 'unresolved' },
      { id: 'sel', kind: 'select', wave_index: 2, title: 'SelectJoin', status: 'queued', resolution_state: 'unresolved' },
      { id: 'd1', kind: 'agent', wave_index: 2, title: 'DownAfterP1', status: 'queued', resolution_state: 'unresolved' }
    ],
    edges: [
      { from: 'p1', to: 'sel' },
      { from: 'p2', to: 'sel' },
      { from: 'p1', to: 'd1' }
    ]
  };
  for (const compact of [false, true]) {
    const l = AceLab.computeUnifiedFlowLayout([hybridSelectRun], { compact, viewportWidth: compact ? 412 : 1280, viewportHeight: 600 });
    const p1 = l.nodesByKey['f-hybrid-sel:p1'];
    const p2 = l.nodesByKey['f-hybrid-sel:p2'];
    const sel = l.nodesByKey['f-hybrid-sel:sel'];
    const d1 = l.nodesByKey['f-hybrid-sel:d1'];
    assert.strictEqual(p1.zone, 0, 'hybrid select: failed p1 sits in Zone 0');
    assert.strictEqual(d1.zone, 0, 'hybrid select: blocked downstream d1 sits in Zone 0');
    assert.strictEqual(d1.isBlocked, true, 'hybrid select: d1 is marked blocked while p1 is failed');
    assert.strictEqual(p2.zone, 1, 'hybrid select: running p2 sits in Zone 1');
    assert.strictEqual(sel.zone, 1, 'hybrid select: select join sel sits in Zone 1');
    assert.strictEqual(sel.isBlocked, false, 'hybrid select: sel is NOT blocked because p2 is running');
    for (const e of l.intraEdges) {
      const s = l.nodesByKey[e.runId + ':' + e.from];
      const d = l.nodesByKey[e.runId + ':' + e.to];
      assert(s.zone <= d.zone, 'hybrid select edge ' + e.from + '->' + e.to + ' satisfies s.zone <= d.zone');
      if (!compact) assert(s.right < d.x, 'desktop hybrid select edge ' + e.from + '->' + e.to + ' strictly L->R');
      else assert(s.bottom < d.y, 'mobile hybrid select edge ' + e.from + '->' + e.to + ' strictly T->B');
    }
  }
  const retriedHybridRun = {
    id: 'f-hybrid-sel', title: 'Hybrid Select DAG', status: 'running', created_at: 45,
    nodes: hybridSelectRun.nodes.map(n => n.id === 'p1' ? Object.assign({}, n, { status: 'running' }) : Object.assign({}, n)),
    edges: hybridSelectRun.edges.slice()
  };
  for (const compact of [false, true]) {
    const l = AceLab.computeUnifiedFlowLayout([retriedHybridRun], { compact, viewportWidth: compact ? 412 : 1280, viewportHeight: 600 });
    assert.strictEqual(l.nodesByKey['f-hybrid-sel:p1'].zone, 1, 'retried p1 moves back to Zone 1');
    assert.strictEqual(l.nodesByKey['f-hybrid-sel:d1'].zone, 1, 'unblocked downstream d1 moves back to Zone 1 after p1 retry');
    assert.strictEqual(l.nodesByKey['f-hybrid-sel:d1'].isBlocked, false, 'd1 is no longer blocked after p1 retry');
    assert.strictEqual(l.nodesByKey['f-hybrid-sel:p2'].zone, 1, 'p2 remains in Zone 1');
    assert.strictEqual(l.nodesByKey['f-hybrid-sel:sel'].zone, 1, 'sel remains in Zone 1');
    assert.strictEqual(l.nodesByKey['f-hybrid-sel:sel'].isBlocked, false, 'sel remains unblocked');
    for (const e of l.intraEdges) {
      const s = l.nodesByKey[e.runId + ':' + e.from];
      const d = l.nodesByKey[e.runId + ':' + e.to];
      assert(s.zone <= d.zone, 'retried hybrid select edge ' + e.from + '->' + e.to + ' satisfies s.zone <= d.zone');
      if (!compact) assert(s.right < d.x, 'desktop retried hybrid select edge ' + e.from + '->' + e.to + ' strictly L->R');
      else assert(s.bottom < d.y, 'mobile retried hybrid select edge ' + e.from + '->' + e.to + ' strictly T->B');
    }
  }
  // =========================================================================
  // 2. Desktop Full-Height Board & Optical Vertical Centering
  // =========================================================================
  const shortRun = {
    id: 'f-short', title: 'Short Track', status: 'running', created_at: 50,
    nodes: [
      { id: 's1', kind: 'agent', wave_index: 1, title: 'S1', status: 'done' },
      { id: 's2', kind: 'exec', wave_index: 2, title: 'S2', status: 'running' }
    ],
    edges: [{ from: 's1', to: 's2' }]
  };
  const opticalLayout = AceLab.computeUnifiedFlowLayout([shortRun], { compact: false, viewportWidth: 1000, viewportHeight: 800 });
  assert(opticalLayout.boardH >= 800, 'desktop short track boardH >= 800 (got ' + opticalLayout.boardH + ')');
  assert.strictEqual(opticalLayout.boardH, 800, 'desktop short track expands to exact viewportHeight 800');
  assert.strictEqual(opticalLayout.nowAnchor.y, 0, 'desktop NOW divider starts at y=0');
  assert.strictEqual(opticalLayout.nowAnchor.h, 800, 'desktop NOW divider spans full height >= 800');
  const s1Pos = opticalLayout.nodesByKey['f-short:s1'];
  const s2Pos = opticalLayout.nodesByKey['f-short:s2'];
  assert(s1Pos.y > 24 && s2Pos.y > 24, 'short track nodes optically shifted downward (y > 24), got ' + s1Pos.y);
  assert.strictEqual(s1Pos.y, 300, 'exact 0.42 optical shift places 86px node at y=300 in 800px board');
  assert.strictEqual(s2Pos.y, 300, 'sibling node on same track shares optically shifted y=300');
  assert.strictEqual(opticalLayout.intraEdges[0].points[0].y, s1Pos.cy, 'post-shift edge y matches shifted node cy');

  const dagCanvas = getEl('dag-canvas');
  dagCanvas.clientWidth = 1000;
  dagCanvas.clientHeight = 800;
  ctx.window.innerWidth = 1280;
  AceLab.state.allFlows = [shortRun];
  AceLab.state.flowsByID = { 'f-short': shortRun };
  AceLab.renderFlowView();
  const optHTML = dagCanvas.innerHTML;
  assert(optHTML.includes('height:800px;'), 'rendered .flow-board spans full 800px height');
  assert(optHTML.includes('top:0px;bottom:0px;'), 'rendered vertical #now-divider spans full height (top:0px;bottom:0px;)');

  // =========================================================================
  // 3. Track-Level Status Filters (all / active / failed) & Disconnected Components
  // =========================================================================
  const splitRun = {
    id: 'f-split', title: 'Multi-Component Run', status: 'running', created_at: 100,
    nodes: [
      { id: 'act-1', kind: 'agent', wave_index: 1, title: 'ActiveUpstreamDone', status: 'done' },
      { id: 'act-2', kind: 'agent', wave_index: 2, title: 'ActiveRunning', status: 'running' },
      { id: 'idle-1', kind: 'agent', wave_index: 1, title: 'IdleDone1', status: 'done' },
      { id: 'idle-2', kind: 'exec', wave_index: 2, title: 'IdleDone2', status: 'done' }
    ],
    edges: [
      { from: 'act-1', to: 'act-2' },
      { from: 'idle-1', to: 'idle-2' }
    ]
  };
  const failRun = {
    id: 'f-fail', title: 'Failed Track Run', status: 'failed', created_at: 90,
    nodes: [
      { id: 'fl-1', kind: 'agent', wave_index: 1, title: 'FailUpstreamDone', status: 'done' },
      { id: 'fl-2', kind: 'exec', wave_index: 2, title: 'FailStep', status: 'failed', resolution_state: 'unresolved' },
      { id: 'fl-3', kind: 'agent', wave_index: 3, title: 'FailDownstream', status: 'queued' }
    ],
    edges: [
      { from: 'fl-1', to: 'fl-2' },
      { from: 'fl-2', to: 'fl-3' }
    ]
  };

  AceLab.state.allFlows = [failRun, splitRun];
  AceLab.state.flowsByID = { 'f-fail': failRun, 'f-split': splitRun };
  AceLab.state.flowStatusFilter = 'all';
  AceLab.renderFlowView();

  const allFilterLayout = AceLab.computeUnifiedFlowLayout([failRun, splitRun], { compact: false, statusFilter: 'all' });
  assert.strictEqual(allFilterLayout.totalTrackCount, 3, '2 runs with 1 split run produce 3 total independent tracks');
  assert.strictEqual(allFilterLayout.visibleTrackCount, 3, 'filter=all shows all 3 tracks');
  assert.strictEqual(allFilterLayout.tracks.filter(t => t.runId === 'f-split').length, 2, 'disconnected components in f-split split into 2 independent tracks');
  const failTrack = allFilterLayout.tracks.find(t => t.runId === 'f-fail');
  assert(failTrack && failTrack.hasZone1 === false && failTrack.hasFailed === true, 'failRun track (done -> failed -> queued(blocked)) has hasZone1 === false and hasFailed === true');
  assert.strictEqual(allFilterLayout.tracks[0].hasZone1, true, 'active track sorts above non-Zone-1 tracks');
  assert.strictEqual(allFilterLayout.tracks[1].hasZone1, false, 'non-Zone-1 tracks sort after active tracks');
  assert.strictEqual(allFilterLayout.tracks[2].hasZone1, false, 'idle/failed tracks sort after active tracks');

  // Filter -> active: keeps ONLY genuinely active tracks (hasZone1 === true), hiding failed-only and idle tracks.
  clickAction({ action: 'flow-set-filter', filter: 'active' });
  assert.strictEqual(AceLab.state.flowStatusFilter, 'active', 'flow-set-filter updates state to active');
  assert.strictEqual(filterBtnActive.classList.contains('active'), true, 'active filter button has .active');
  assert.strictEqual(filterBtnActive.getAttribute('aria-checked'), 'true', 'active filter button aria-checked=true');
  assert.strictEqual(filterBtnAll.getAttribute('aria-checked'), 'false', 'all filter button aria-checked=false');
  const activeCanvasHTML = dagCanvas.innerHTML;
  assert(activeCanvasHTML.includes('ActiveUpstreamDone') && activeCanvasHTML.includes('ActiveRunning'), 'active filter retains entire active track including done upstream node');
  assert(activeCanvasHTML.includes('data-from="act-1" data-to="act-2"'), 'active filter retains intact edges for active track');
  assert(!activeCanvasHTML.includes('FailUpstreamDone') && !activeCanvasHTML.includes('FailStep') && !activeCanvasHTML.includes('FailDownstream'), 'active filter hides failed/blocked-only track (Zone 0)');
  assert(!activeCanvasHTML.includes('IdleDone1') && !activeCanvasHTML.includes('IdleDone2'), 'active filter hides pure-idle track completely');
  assert(getEl('flow-run-meta').textContent.includes('1/3 tracks'), 'meta label displays 1/3 tracks under active filter');

  // Filter -> failed: keeps ONLY the failed track with its done upstream & edges intact, red .failed styling, FAILED label, and inspector controls.
  clickAction({ action: 'flow-set-filter', filter: 'failed' });
  assert.strictEqual(AceLab.state.flowStatusFilter, 'failed', 'flow-set-filter updates state to failed');
  assert.strictEqual(filterBtnFailed.getAttribute('aria-checked'), 'true', 'failed filter button aria-checked=true');
  const failedCanvasHTML = dagCanvas.innerHTML;
  assert(failedCanvasHTML.includes('FailUpstreamDone') && failedCanvasHTML.includes('FailStep') && failedCanvasHTML.includes('FailDownstream'), 'failed filter keeps full failed track including done upstream');
  assert(failedCanvasHTML.includes('data-from="fl-1" data-to="fl-2"') && failedCanvasHTML.includes('data-from="fl-2" data-to="fl-3"'), 'failed filter preserves edges of matching track');
  assert(!failedCanvasHTML.includes('ActiveRunning') && !failedCanvasHTML.includes('IdleDone1'), 'failed filter hides non-failed tracks');
  assert(getEl('flow-run-meta').textContent.includes('1/3 tracks'), 'meta label displays 1/3 tracks under failed filter');
  assert(/class="dag-node failed[^"]*"[^>]*data-node-id="fl-2"/.test(failedCanvasHTML), 'FailStep still renders with red .failed class in Zone 0');
  assert(failedCanvasHTML.includes('<span class="node-st-failed">FAILED</span>'), 'FailStep still renders FAILED status label in Zone 0');

  clickAction({ action: 'inspect-node', runId: 'f-fail', nodeId: 'fl-2' });
  await flush(8);
  const failInspHTML = getEl('node-inspector').innerHTML;
  assert(failInspHTML.includes('FailStep'), 'inspecting Zone 0 FailStep renders its title');
  assert(failInspHTML.includes('data-action="flow-node-op" data-op="retry" data-run-id="f-fail" data-node-id="fl-2"'), 'FailStep inspector renders retry control');
  assert(failInspHTML.includes('data-action="flow-node-op" data-op="skip" data-run-id="f-fail" data-node-id="fl-2"'), 'FailStep inspector renders skip control');
  assert(failInspHTML.includes('data-action="flow-node-ack" data-run-id="f-fail" data-node-id="fl-2"'), 'FailStep inspector renders ack control');
  clickAction({ action: 'close-inspector' });

  // Filter -> failed when only pure-done tracks exist -> empty state + reset filter button + hidden #now-divider.
  const pureDoneRun = {
    id: 'f-pure-done', title: 'Pure Done', status: 'done', created_at: 85,
    nodes: [{ id: 'pd1', kind: 'agent', wave_index: 1, title: 'PureDone', status: 'done' }],
    edges: []
  };
  AceLab.state.allFlows = [pureDoneRun];
  AceLab.state.flowsByID = { 'f-pure-done': pureDoneRun };
  AceLab.renderFlowView();
  assert(dagCanvas.innerHTML.includes('No failed tracks to display.'), 'empty filtered view shows filter-specific empty message');
  assert(dagCanvas.innerHTML.includes('data-action="flow-set-filter" data-filter="all"'), 'empty filtered view renders reset-to-all button');
  assert(dagCanvas.innerHTML.includes('id="now-divider" hidden'), 'empty filtered view hides #now-divider');
  clickAction({ action: 'flow-set-filter', filter: 'all' });

  // [P1-4] Multi-component run (status='failed') where Component A failed and Component B succeeded (done):
  // selecting Failed filter shows ONLY Component A and hides healthy Component B.
  const multiCompFailRun = {
    id: 'f-multi-fail', title: 'Multi-Component Partial Fail', status: 'failed', created_at: 105,
    nodes: [
      { id: 'comp-a-1', kind: 'agent', wave_index: 1, title: 'CompAUp', status: 'done' },
      { id: 'comp-a-2', kind: 'exec', wave_index: 2, title: 'CompAFail', status: 'failed', resolution_state: 'unresolved' },
      { id: 'comp-a-3', kind: 'agent', wave_index: 3, title: 'CompADown', status: 'queued' },
      { id: 'comp-b-1', kind: 'agent', wave_index: 1, title: 'CompBDone1', status: 'done' },
      { id: 'comp-b-2', kind: 'exec', wave_index: 2, title: 'CompBDone2', status: 'done' }
    ],
    edges: [
      { from: 'comp-a-1', to: 'comp-a-2' },
      { from: 'comp-a-2', to: 'comp-a-3' },
      { from: 'comp-b-1', to: 'comp-b-2' }
    ]
  };
  const multiAllLayout = AceLab.computeUnifiedFlowLayout([multiCompFailRun], { compact: false, statusFilter: 'all' });
  assert.strictEqual(multiAllLayout.totalTrackCount, 2, 'P1-4 multi-component run decomposes into 2 tracks');
  assert.strictEqual(multiAllLayout.visibleTrackCount, 2, 'P1-4 all filter shows both components');
  const compATrack = multiAllLayout.tracks.find(t => t.nodesById['comp-a-2']);
  const compBTrack = multiAllLayout.tracks.find(t => t.nodesById['comp-b-1']);
  assert(compATrack && compATrack.hasFailed === true, 'P1-4 Component A track flagged hasFailed=true');
  assert(compBTrack && compBTrack.hasFailed === false, 'P1-4 healthy Component B track flagged hasFailed=false despite run.status=failed');

  const multiFailedLayout = AceLab.computeUnifiedFlowLayout([multiCompFailRun], { compact: false, statusFilter: 'failed' });
  assert.strictEqual(multiFailedLayout.totalTrackCount, 2, 'P1-4 failed filter preserves totalTrackCount=2');
  assert.strictEqual(multiFailedLayout.visibleTrackCount, 1, 'P1-4 failed filter keeps only 1 matching track');
  assert.deepStrictEqual(Array.from(multiFailedLayout.nodes, n => n.id).sort(), ['comp-a-1', 'comp-a-2', 'comp-a-3'], 'P1-4 failed layout contains ONLY Component A nodes');

  AceLab.state.allFlows = [multiCompFailRun];
  AceLab.state.flowsByID = { 'f-multi-fail': multiCompFailRun };
  clickAction({ action: 'flow-set-filter', filter: 'failed' });
  const multiFailHTML = dagCanvas.innerHTML;
  assert(multiFailHTML.includes('CompAUp') && multiFailHTML.includes('CompAFail') && multiFailHTML.includes('CompADown'), 'P1-4 Failed filter renders Component A');
  assert(multiFailHTML.includes('data-from="comp-a-1" data-to="comp-a-2"') && multiFailHTML.includes('data-from="comp-a-2" data-to="comp-a-3"'), 'P1-4 Failed filter preserves Component A edges');
  assert(!multiFailHTML.includes('CompBDone1') && !multiFailHTML.includes('CompBDone2') && !multiFailHTML.includes('data-node-id="comp-b-1"'), 'P1-4 Failed filter hides healthy Component B');
  assert(getEl('flow-run-meta').textContent.includes('1/2 tracks'), 'P1-4 meta displays 1/2 tracks');
  clickAction({ action: 'flow-set-filter', filter: 'all' });

  // =========================================================================
  // 3b. [P1-6] Track 0 Cross-NOW Multi-Column Skip Edge Avoids .now-tag Box
  // =========================================================================
  const nowTagSkipRun = {
    id: 'f-nowtag', title: 'Track 0 Cross-NOW Skip', status: 'running', created_at: 106,
    nodes: [
      { id: 'z0a', kind: 'agent', wave_index: 1, title: 'Z0A', status: 'done' },
      { id: 'z0b', kind: 'agent', wave_index: 1, title: 'Z0B', status: 'done' },
      { id: 'z0c', kind: 'agent', wave_index: 1, title: 'Z0C', status: 'done' },
      { id: 'z1a', kind: 'agent', wave_index: 2, title: 'Z1A', status: 'running' },
      { id: 'z1b', kind: 'agent', wave_index: 2, title: 'Z1B', status: 'running' },
      { id: 'z1c', kind: 'exec', wave_index: 2, title: 'Z1C', status: 'running' },
      { id: 'z2a', kind: 'exec', wave_index: 3, title: 'Z2A', status: 'queued' },
      { id: 'z2b', kind: 'exec', wave_index: 3, title: 'Z2B', status: 'queued' }
    ],
    edges: [
      { from: 'z0a', to: 'z1a' },
      { from: 'z0b', to: 'z1b' },
      { from: 'z0c', to: 'z1c' },
      { from: 'z1a', to: 'z2a' },
      { from: 'z1a', to: 'z2b' },
      { from: 'z1b', to: 'z2b' },
      { from: 'z1c', to: 'z2b' },
      { from: 'z0a', to: 'z2a' }
    ]
  };
  const nowTagDesktop = AceLab.computeUnifiedFlowLayout([nowTagSkipRun], { compact: false, viewportWidth: 1280, viewportHeight: 200 });
  assert.strictEqual(nowTagDesktop.tracks.length, 1, 'P1-6 desktop layout has Track 0');
  const ntTrack0 = nowTagDesktop.tracks[0];
  const z0aNode = nowTagDesktop.nodesByKey['f-nowtag:z0a'];
  const z2aNode = nowTagDesktop.nodesByKey['f-nowtag:z2a'];
  assert.strictEqual(z0aNode.zone, 0, 'P1-6 z0a sits in Zone 0');
  assert.strictEqual(z2aNode.zone, 1, 'P1-6 z2a sits in Zone 1');
  assert.strictEqual(z2aNode.gridCol - z0aNode.gridCol, 2, 'P1-6 z0a->z2a is a cross-NOW multi-column skip edge');
  assert((z0aNode.cy + z2aNode.cy) / 2 < (ntTrack0.contentTop + ntTrack0.contentBottom) / 2, 'P1-6 z0a->z2a sits above track midpoint so preferTop triggers');
  assert(ntTrack0.contentTop - 11 <= 30, 'P1-6 top gutter would intersect .now-tag without obstacle avoidance (non-vacuous)');
  const crossNowSkip = nowTagDesktop.intraEdges.find(e => e.from === 'z0a' && e.to === 'z2a');
  assert(crossNowSkip && crossNowSkip.kind === 'ortho-gutter' && crossNowSkip.points.length >= 4, 'P1-6 cross-NOW skip edge routed via ortho-gutter');
  const nowTagBoxDesktop = { x: nowTagDesktop.nowAnchor.x - 24, y: 6, right: nowTagDesktop.nowAnchor.x + 24, bottom: 30 };
  for (let i = 0; i < crossNowSkip.points.length - 1; i++) {
    const a = crossNowSkip.points[i], b = crossNowSkip.points[i + 1];
    assert(b.x >= a.x, 'P1-6 desktop skip edge never reverses leftward');
    assert(!segIntersectsBox(a.x, a.y, b.x, b.y, nowTagBoxDesktop), 'P1-6 desktop Track 0 cross-NOW skip edge must have zero intersection with .now-tag [nowX-24, nowX+24] x [6, 30]');
    for (const midId of ['z1a', 'z1b', 'z1c']) {
      assert(!segIntersectsBox(a.x, a.y, b.x, b.y, nowTagDesktop.nodesByKey['f-nowtag:' + midId]), 'P1-6 desktop skip edge must not intersect intermediate node ' + midId);
    }
  }

  // Also verify mobile Track 0 cross-NOW skip edge avoids horizontal .now-tag box [2, 60] x [nowY-15, nowY+15].
  const nowTagMobileRun = {
    id: 'f-nowtag-m', title: 'Mobile Track 0 Cross-NOW Skip', status: 'running', created_at: 107,
    nodes: [
      { id: 'm0a', kind: 'agent', wave_index: 1, title: 'M0A', status: 'done' },
      { id: 'm0b', kind: 'agent', wave_index: 1, title: 'M0B', status: 'done' },
      { id: 'm1a', kind: 'agent', wave_index: 2, title: 'M1A', status: 'running' },
      { id: 'm1b', kind: 'exec', wave_index: 2, title: 'M1B', status: 'running' },
      { id: 'm2a', kind: 'exec', wave_index: 3, title: 'M2A', status: 'queued' },
      { id: 'm2b', kind: 'exec', wave_index: 3, title: 'M2B', status: 'queued' }
    ],
    edges: [
      { from: 'm0a', to: 'm1a' },
      { from: 'm0b', to: 'm1b' },
      { from: 'm1a', to: 'm2a' },
      { from: 'm1a', to: 'm2b' },
      { from: 'm1b', to: 'm2b' },
      { from: 'm0a', to: 'm2a' }
    ]
  };
  const nowTagMobile = AceLab.computeUnifiedFlowLayout([nowTagMobileRun], { compact: true, viewportWidth: 412, viewportHeight: 300 });
  assert.strictEqual(nowTagMobile.tracks.length, 1, 'P1-6 mobile layout has single Track 0');
  const mobTrack0 = nowTagMobile.tracks[0];
  const m0aNode = nowTagMobile.nodesByKey['f-nowtag-m:m0a'];
  const m2aNode = nowTagMobile.nodesByKey['f-nowtag-m:m2a'];
  assert((m0aNode.cx + m2aNode.cx) / 2 < (mobTrack0.contentLeft + mobTrack0.contentRight) / 2, 'P1-6 mobile m0a->m2a sits left of track midpoint so left gutter is preferred');
  assert(mobTrack0.contentLeft - 9 <= 60, 'P1-6 mobile left gutter would intersect horizontal .now-tag without obstacle avoidance');
  const mobCrossSkip = nowTagMobile.intraEdges.find(e => e.from === 'm0a' && e.to === 'm2a');
  assert(mobCrossSkip && mobCrossSkip.kind === 'ortho-gutter-v' && mobCrossSkip.points.length >= 4, 'P1-6 mobile cross-NOW skip edge routed via ortho-gutter-v');
  const nowTagBoxMobile = { x: 2, y: nowTagMobile.nowAnchor.y - 15, right: 60, bottom: nowTagMobile.nowAnchor.y + 15 };
  for (let i = 0; i < mobCrossSkip.points.length - 1; i++) {
    const a = mobCrossSkip.points[i], b = mobCrossSkip.points[i + 1];
    assert(b.y >= a.y, 'P1-6 mobile skip edge never reverses upward');
    assert(!segIntersectsBox(a.x, a.y, b.x, b.y, nowTagBoxMobile), 'P1-6 mobile Track 0 cross-NOW skip edge must avoid horizontal .now-tag box');
  }

  // =========================================================================
  // 3c. [P1-7] Oversized Parallel Wave Sub-Column / Sub-Row Splitting Within Same Zone
  // =========================================================================
  // Desktop: 4 parallel nodes in Zone 0 AND 4 parallel nodes in Zone 1 (> MAX_NODES_PER_COL = 3).
  const wideDesktopRun = {
    id: 'f-wide-desk', title: 'Wide Desktop Wave', status: 'running', created_at: 108,
    nodes: [
      { id: 'd1', kind: 'agent', wave_index: 1, title: 'D1', status: 'done' },
      { id: 'd2', kind: 'agent', wave_index: 1, title: 'D2', status: 'done' },
      { id: 'd3', kind: 'agent', wave_index: 1, title: 'D3', status: 'done' },
      { id: 'd4', kind: 'agent', wave_index: 1, title: 'D4', status: 'done' },
      { id: 'w1', kind: 'agent', wave_index: 2, title: 'W1', status: 'running' },
      { id: 'w2', kind: 'agent', wave_index: 2, title: 'W2', status: 'running' },
      { id: 'w3', kind: 'exec', wave_index: 2, title: 'W3', status: 'running' },
      { id: 'w4', kind: 'exec', wave_index: 2, title: 'W4', status: 'running' },
      { id: 'm1', kind: 'select', wave_index: 3, title: 'Merge', status: 'queued' }
    ],
    edges: [
      { from: 'd1', to: 'w1' },
      { from: 'd2', to: 'w2' },
      { from: 'd3', to: 'w3' },
      { from: 'd4', to: 'w4' },
      { from: 'w1', to: 'm1' },
      { from: 'w2', to: 'm1' },
      { from: 'w3', to: 'm1' },
      { from: 'w4', to: 'm1' }
    ]
  };
  const wideDeskLayout = AceLab.computeUnifiedFlowLayout([wideDesktopRun], { compact: false, viewportWidth: 1280, viewportHeight: 600 });
  const deskColCounts = new Map();
  for (const pn of wideDeskLayout.nodes) {
    deskColCounts.set(pn.col, (deskColCounts.get(pn.col) || 0) + 1);
    if (pn.zone === 0) {
      assert(pn.col < 0, 'P1-7 desktop Zone 0 node ' + pn.id + ' stays in col < 0');
      assert(wideDeskLayout.nowAnchor.x - pn.right >= 40, 'P1-7 desktop Zone 0 node ' + pn.id + ' keeps >= 40px left of NOW');
    } else {
      assert(pn.col >= 0, 'P1-7 desktop Zone 1 node ' + pn.id + ' stays in col >= 0');
      assert(pn.x - wideDeskLayout.nowAnchor.x >= 40, 'P1-7 desktop Zone 1 node ' + pn.id + ' keeps >= 40px right of NOW');
    }
  }
  for (const [col, count] of deskColCounts.entries()) {
    assert(count <= 3, 'P1-7 desktop column ' + col + ' must have <= MAX_NODES_PER_COL (3) nodes, got ' + count);
  }
  const deskZ0Cols = Array.from(new Set(['d1', 'd2', 'd3', 'd4'].map(id => wideDeskLayout.nodesByKey['f-wide-desk:' + id].col))).sort((a, b) => a - b);
  const deskZ1Cols = Array.from(new Set(['w1', 'w2', 'w3', 'w4'].map(id => wideDeskLayout.nodesByKey['f-wide-desk:' + id].col))).sort((a, b) => a - b);
  assert.deepStrictEqual(deskZ0Cols, [-2, -1], 'P1-7 desktop 4-node Zone 0 wave splits into sub-columns [-2, -1]');
  assert.deepStrictEqual(deskZ1Cols, [0, 1], 'P1-7 desktop 4-node Zone 1 wave splits into sub-columns [0, 1]');
  assert.strictEqual(wideDeskLayout.nodesByKey['f-wide-desk:m1'].col, 2, 'P1-7 desktop downstream merge shifts to col 2 after split sub-columns');
  for (let i = 0; i < wideDeskLayout.nodes.length; i++) {
    for (let j = i + 1; j < wideDeskLayout.nodes.length; j++) {
      assert(!boxesOverlap(wideDeskLayout.nodes[i], wideDeskLayout.nodes[j]), 'P1-7 desktop split layout has zero overlapping node boxes');
    }
  }
  for (const e of wideDeskLayout.intraEdges) {
    const s = wideDeskLayout.nodesByKey[e.runId + ':' + e.from];
    const d = wideDeskLayout.nodesByKey[e.runId + ':' + e.to];
    assert(s.right < d.x && s.zone <= d.zone, 'P1-7 desktop split edge ' + e.from + '->' + e.to + ' stays strictly L->R and preserves 2-zone separation');
  }

  // Mobile: 3 parallel nodes in Zone 0 AND 3 parallel nodes in Zone 1 (> MAX_NODES_PER_ROW_COMPACT = 2).
  const wideMobileRun = {
    id: 'f-wide-mob', title: 'Wide Mobile Wave', status: 'running', created_at: 109,
    nodes: [
      { id: 'p1', kind: 'agent', wave_index: 1, title: 'P1', status: 'done' },
      { id: 'p2', kind: 'agent', wave_index: 1, title: 'P2', status: 'done' },
      { id: 'p3', kind: 'agent', wave_index: 1, title: 'P3', status: 'done' },
      { id: 'a1', kind: 'agent', wave_index: 2, title: 'A1', status: 'running' },
      { id: 'a2', kind: 'agent', wave_index: 2, title: 'A2', status: 'running' },
      { id: 'a3', kind: 'exec', wave_index: 2, title: 'A3', status: 'running' },
      { id: 'jm', kind: 'select', wave_index: 3, title: 'JoinM', status: 'queued' }
    ],
    edges: [
      { from: 'p1', to: 'a1' },
      { from: 'p2', to: 'a2' },
      { from: 'p3', to: 'a3' },
      { from: 'a1', to: 'jm' },
      { from: 'a2', to: 'jm' },
      { from: 'a3', to: 'jm' }
    ]
  };
  const wideMobLayout = AceLab.computeUnifiedFlowLayout([wideMobileRun], { compact: true, viewportWidth: 412, viewportHeight: 700 });
  const mobRowCounts = new Map();
  for (const pn of wideMobLayout.nodes) {
    mobRowCounts.set(pn.gridRow, (mobRowCounts.get(pn.gridRow) || 0) + 1);
    if (pn.zone === 0) {
      assert(pn.gridRow < 0, 'P1-7 mobile Zone 0 node ' + pn.id + ' stays in row < 0');
      assert(wideMobLayout.nowAnchor.y - pn.bottom >= 28, 'P1-7 mobile Zone 0 node ' + pn.id + ' keeps >= 28px above NOW');
    } else {
      assert(pn.gridRow >= 0, 'P1-7 mobile Zone 1 node ' + pn.id + ' stays in row >= 0');
      assert(pn.y - wideMobLayout.nowAnchor.y >= 28, 'P1-7 mobile Zone 1 node ' + pn.id + ' keeps >= 28px below NOW');
    }
  }
  for (const [row, count] of mobRowCounts.entries()) {
    assert(count <= 2, 'P1-7 mobile row ' + row + ' must have <= MAX_NODES_PER_ROW_COMPACT (2) nodes, got ' + count);
  }
  const mobZ0Rows = Array.from(new Set(['p1', 'p2', 'p3'].map(id => wideMobLayout.nodesByKey['f-wide-mob:' + id].gridRow))).sort((a, b) => a - b);
  const mobZ1Rows = Array.from(new Set(['a1', 'a2', 'a3'].map(id => wideMobLayout.nodesByKey['f-wide-mob:' + id].gridRow))).sort((a, b) => a - b);
  assert.deepStrictEqual(mobZ0Rows, [-2, -1], 'P1-7 mobile 3-node Zone 0 wave splits into sub-rows [-2, -1]');
  assert.deepStrictEqual(mobZ1Rows, [0, 1], 'P1-7 mobile 3-node Zone 1 wave splits into sub-rows [0, 1]');
  assert.strictEqual(wideMobLayout.nodesByKey['f-wide-mob:jm'].gridRow, 2, 'P1-7 mobile downstream join shifts to row 2 after split sub-rows');
  for (let i = 0; i < wideMobLayout.nodes.length; i++) {
    for (let j = i + 1; j < wideMobLayout.nodes.length; j++) {
      assert(!boxesOverlap(wideMobLayout.nodes[i], wideMobLayout.nodes[j]), 'P1-7 mobile split layout has zero overlapping node boxes');
    }
  }
  for (const e of wideMobLayout.intraEdges) {
    const s = wideMobLayout.nodesByKey[e.runId + ':' + e.from];
    const d = wideMobLayout.nodesByKey[e.runId + ':' + e.to];
    assert(s.bottom < d.y && s.zone <= d.zone, 'P1-7 mobile split edge ' + e.from + '->' + e.to + ' stays strictly T->B and preserves 2-zone separation');
  }

  // =========================================================================
  // 4. Blocked State & Connected-Chain Highlight
  // =========================================================================
  const blockedRun = {
    id: 'f-blocked', title: 'Blocked Matrix', status: 'running', created_at: 110,
    nodes: [
      { id: 'u-fail', kind: 'exec', wave_index: 1, title: 'UpFail', status: 'failed', resolution_state: 'unresolved' },
      { id: 'u-cancel', kind: 'agent', wave_index: 1, title: 'UpCancel', status: 'canceled', resolution_state: 'unresolved' },
      { id: 'u-live', kind: 'agent', wave_index: 1, title: 'UpLive', status: 'running', resolution_state: 'unresolved' },
      { id: 'u-done', kind: 'agent', wave_index: 1, title: 'UpDone', status: 'done', resolution_state: 'unresolved' },
      { id: 'q-after-fail', kind: 'agent', wave_index: 2, title: 'BlockedDirect', status: 'queued' },
      { id: 'q-trans', kind: 'exec', wave_index: 3, title: 'BlockedTransitive', status: 'queued' },
      { id: 'q-after-cancel', kind: 'agent', wave_index: 2, title: 'BlockedByCancel', status: 'queued' },
      { id: 'sel-live', kind: 'select', wave_index: 2, title: 'SelectWithLive', status: 'queued' },
      { id: 'sel-dead', kind: 'select', wave_index: 2, title: 'SelectAllDead', status: 'queued' },
      { id: 'q-normal', kind: 'agent', wave_index: 2, title: 'QueuedNormal', status: 'queued' }
    ],
    edges: [
      { from: 'u-fail', to: 'q-after-fail' },
      { from: 'q-after-fail', to: 'q-trans' },
      { from: 'u-cancel', to: 'q-after-cancel' },
      { from: 'u-fail', to: 'sel-live' },
      { from: 'u-live', to: 'sel-live' },
      { from: 'u-fail', to: 'sel-dead' },
      { from: 'u-cancel', to: 'sel-dead' },
      { from: 'u-done', to: 'q-normal' }
    ]
  };
  const blockedLayout = AceLab.computeUnifiedFlowLayout([blockedRun], { compact: false, viewportWidth: 1280 });
  assert.strictEqual(blockedLayout.nodesByKey['f-blocked:q-after-fail'].isBlocked, true, 'queued node after failed upstream is blocked');
  assert.strictEqual(blockedLayout.nodesByKey['f-blocked:q-trans'].isBlocked, true, 'queued node transitively after failed upstream is blocked');
  assert.strictEqual(blockedLayout.nodesByKey['f-blocked:q-after-cancel'].isBlocked, true, 'queued node after canceled upstream is blocked');
  assert.strictEqual(blockedLayout.nodesByKey['f-blocked:sel-dead'].isBlocked, true, 'select node with all-dead upstreams is blocked');
  assert.strictEqual(blockedLayout.nodesByKey['f-blocked:sel-live'].isBlocked, false, 'select node with a live branch is NOT blocked');
  assert.strictEqual(blockedLayout.nodesByKey['f-blocked:q-normal'].isBlocked, false, 'queued node after done upstream is NOT blocked');

  AceLab.state.allFlows = [blockedRun];
  AceLab.state.flowsByID = { 'f-blocked': blockedRun };
  AceLab.renderFlowView();
  const blockedHTML = dagCanvas.innerHTML;
  for (const bid of ['q-after-fail', 'q-trans', 'q-after-cancel', 'sel-dead']) {
    assert(new RegExp('class="dag-node blocked[^"]*"[^>]*data-node-id="' + bid + '"').test(blockedHTML), bid + ' renders .blocked class');
  }
  assert(blockedHTML.includes('<span class="node-st-blocked">BLOCKED</span>'), 'blocked nodes render BLOCKED status label');
  for (const qid of ['sel-live', 'q-normal']) {
    assert(new RegExp('class="dag-node queued[^"]*"[^>]*data-node-id="' + qid + '"').test(blockedHTML), qid + ' renders .queued (not .blocked)');
  }

  // Connected-Chain Highlight: selecting r1a marks ancestors(r0) + self(r1a) + descendants(r2, r3) .chain-active,
  // and unrelated sibling branches(r1b, r1c) + unrelated track(x1, x2) .chain-dim!
  const chainRun = {
    id: 'f-chain', title: 'Chain Highlight Run', status: 'running', created_at: 120,
    nodes: [
      { id: 'r0', kind: 'agent', wave_index: 1, title: 'R0 Root', status: 'done' },
      { id: 'r1a', kind: 'agent', wave_index: 2, title: 'R1A Selected', status: 'running' },
      { id: 'r1b', kind: 'agent', wave_index: 2, title: 'R1B Sibling', status: 'running' },
      { id: 'r1c', kind: 'exec', wave_index: 2, title: 'R1C Side', status: 'queued' },
      { id: 'r2', kind: 'exec', wave_index: 3, title: 'R2 Join', status: 'queued' },
      { id: 'r3', kind: 'agent', wave_index: 4, title: 'R3 Tail', status: 'queued' }
    ],
    edges: [
      { from: 'r0', to: 'r1a' },
      { from: 'r0', to: 'r1b' },
      { from: 'r0', to: 'r1c' },
      { from: 'r1a', to: 'r2' },
      { from: 'r1b', to: 'r2' },
      { from: 'r2', to: 'r3' }
    ]
  };
  const unrelatedRun = {
    id: 'f-other', title: 'Other Track', status: 'running', created_at: 115,
    nodes: [
      { id: 'x1', kind: 'agent', wave_index: 1, title: 'X1', status: 'done' },
      { id: 'x2', kind: 'agent', wave_index: 2, title: 'X2', status: 'running' }
    ],
    edges: [{ from: 'x1', to: 'x2' }]
  };
  AceLab.state.allFlows = [unrelatedRun, chainRun];
  AceLab.state.flowsByID = { 'f-other': unrelatedRun, 'f-chain': chainRun };
  flowsFixture = [unrelatedRun, chainRun];
  clickAction({ action: 'inspect-node', runId: 'f-chain', nodeId: 'r1a' });
  await flush(6);
  const chainHTML = dagCanvas.innerHTML;
  for (const activeId of ['r0', 'r1a', 'r2', 'r3']) {
    assert(new RegExp('class="dag-node [^"]*chain-active[^"]*"[^>]*data-node-id="' + activeId + '"').test(chainHTML), activeId + ' gets .chain-active');
  }
  for (const dimId of ['r1b', 'r1c', 'x1', 'x2']) {
    assert(new RegExp('class="dag-node [^"]*chain-dim[^"]*"[^>]*data-node-id="' + dimId + '"').test(chainHTML), dimId + ' gets .chain-dim');
  }
  assert(chainHTML.includes('chain-active" d="') && chainHTML.includes('marker-end="url(#arrow-selected)" data-run-id="f-chain" data-from="r0" data-to="r1a"'), 'chain edge r0->r1a highlighted with chain-active & arrow-selected');
  assert(chainHTML.includes('marker-end="url(#arrow-selected)" data-run-id="f-chain" data-from="r1a" data-to="r2"'), 'chain edge r1a->r2 highlighted');
  assert(chainHTML.includes('marker-end="url(#arrow-selected)" data-run-id="f-chain" data-from="r2" data-to="r3"'), 'chain edge r2->r3 highlighted');
  assert(/flow-edge-intra [^"]*chain-dim"[^>]*data-from="r0" data-to="r1b"/.test(chainHTML), 'sibling edge r0->r1b dimmed');
  assert(/flow-edge-intra [^"]*chain-dim"[^>]*data-from="x1" data-to="x2"/.test(chainHTML), 'unrelated track edge x1->x2 dimmed');

  clickAction({ action: 'close-inspector' });
  assert(!dagCanvas.innerHTML.includes('chain-active') && !dagCanvas.innerHTML.includes('chain-dim'), 'closing inspector clears chain-active/chain-dim');
  // =========================================================================
  // 5. Desktop scrollToNow Vertical Preservation & Clamping
  // =========================================================================
  const tallRuns = [];
  for (let i = 1; i <= 8; i++) {
    tallRuns.push({
      id: 'f-tall-' + i, title: 'Tall ' + i, status: 'running', created_at: 200 + i,
      nodes: [
        { id: 't' + i + '-1', kind: 'agent', wave_index: 1, title: 'P1', status: 'done' },
        { id: 't' + i + '-2', kind: 'agent', wave_index: 2, title: 'P2', status: 'done' },
        { id: 't' + i + '-3', kind: 'agent', wave_index: 3, title: 'R1', status: 'running' },
        { id: 't' + i + '-4', kind: 'exec', wave_index: 4, title: 'Q1', status: 'queued' },
        { id: 't' + i + '-5', kind: 'exec', wave_index: 5, title: 'Q2', status: 'queued' }
      ],
      edges: [
        { from: 't' + i + '-1', to: 't' + i + '-2' },
        { from: 't' + i + '-2', to: 't' + i + '-3' },
        { from: 't' + i + '-3', to: 't' + i + '-4' },
        { from: 't' + i + '-4', to: 't' + i + '-5' }
      ]
    });
  }
  ctx.window.innerWidth = 1280;
  dagCanvas.clientWidth = 600;
  dagCanvas.clientHeight = 400;
  AceLab.state.allFlows = tallRuns;
  AceLab.state.flowsByID = Object.fromEntries(tallRuns.map(r => [r.id, r]));
  AceLab.renderFlowView();
  const tallLayout = AceLab.computeUnifiedFlowLayout(tallRuns, { compact: false, viewportWidth: 600, viewportHeight: 400 });
  assert(tallLayout.boardH > 800 && tallLayout.boardW > 1200, 'tall 8-track board exceeds viewport on both axes');
  const expectedFocusLeft = Math.max(0, Math.min(tallLayout.boardW - 600, Math.round(tallLayout.nowAnchor.focusX - 300)));
  assert(expectedFocusLeft > 0, 'desktop scrollToNow target scrollLeft is positive');
  dagCanvas.scrollLeft = 0;
  dagCanvas.scrollTop = 275;
  AceLab.scrollToNow(false);
  assert.strictEqual(dagCanvas.scrollLeft, expectedFocusLeft, 'desktop scrollToNow(false) updates scrollLeft toward nowAnchor.focusX');
  assert.strictEqual(dagCanvas.scrollTop, 275, 'desktop scrollToNow(false) preserves existing scrollTop');

  // Overflowing scrollTop gets clamped to maxTop (boardH - clientHeight).
  dagCanvas.scrollLeft = 0;
  dagCanvas.scrollTop = 99999;
  AceLab.scrollToNow(false);
  assert.strictEqual(dagCanvas.scrollLeft, expectedFocusLeft, 'desktop scrollToNow(false) still centers scrollLeft');
  assert.strictEqual(dagCanvas.scrollTop, tallLayout.boardH - 400, 'desktop scrollToNow(false) clamps overflowing scrollTop to maxTop');

  // Focusing a run via select-flow-run adds .focused-run and pans to that run without hiding sibling tracks.
  dagCanvas.scrollLeft = 0;
  dagCanvas.scrollTop = 0;
  clickAction({ action: 'select-flow-run', fid: 'f-tall-1' });
  const focusedTallHTML = dagCanvas.innerHTML;
  assert(!focusedTallHTML.includes('flow-cluster'), 'focused multi-track view renders zero .flow-cluster boxes');
  assert(/class="dag-node [^"]*focused-run[^"]*"[^>]*data-run-id="f-tall-1"/.test(focusedTallHTML), 'select-flow-run adds .focused-run to f-tall-1');
  assert(focusedTallHTML.includes('data-run-id="f-tall-8"'), 'select-flow-run keeps sibling tracks visible');
  assert(dagCanvas.scrollTop > 0, 'select-flow-run pans #dag-canvas vertically toward bottom-most track f-tall-1');
  clickAction({ action: 'select-flow-run', fid: 'ALL' });
  assert(!dagCanvas.innerHTML.includes('focused-run'), 'select-flow-run ALL clears .focused-run');

  // =========================================================================
  // 6. Quick Launch Bar (#flow-quick-bar)
  // =========================================================================
  flowsFixture = [shortRun];
  AceLab.state.allFlows = flowsFixture;
  AceLab.state.flowsByID = { 'f-short': shortRun };
  AceLab.renderFlowView();

  clickAction({ action: 'open-flow-quick-project' });
  const quickProjPop = getEl('popover-host').innerHTML;
  assert(!getEl('popover-host').hidden && quickProjPop.includes('General') && quickProjPop.includes('alpha') && quickProjPop.includes('beta'), 'quick project selector popover lists General and registered projects');
  clickAction({ action: 'flow-quick-set-project', projectId: 'proj-a' });
  assert.strictEqual(AceLab.state.flowQuickProject, 'proj-a', 'flow-quick-set-project stores proj-a');
  assert(getEl('flow-quick-proj-label').innerHTML.includes('ALP') && getEl('flow-quick-proj-label').innerHTML.includes('alpha'), '#flow-quick-proj-label updated to selected project alpha');

  // Toggle Agent -> Exec -> Agent and check active, aria-checked, and placeholder.
  clickAction({ action: 'flow-quick-kind', kind: 'exec' });
  assert.strictEqual(AceLab.state.flowQuickKind, 'exec', 'quick kind switched to exec');
  assert.strictEqual(getEl('flow-quick-kind-exec').classList.contains('active'), true, 'exec button active');
  assert.strictEqual(getEl('flow-quick-kind-exec').getAttribute('aria-checked'), 'true', 'exec button aria-checked=true');
  assert.strictEqual(getEl('flow-quick-kind-agent').classList.contains('active'), false, 'agent button inactive');
  assert.strictEqual(getEl('flow-quick-kind-agent').getAttribute('aria-checked'), 'false', 'agent button aria-checked=false');
  assert.strictEqual(getEl('flow-quick-input').placeholder, 'Run a standalone shell command in project…', 'exec placeholder applied to #flow-quick-input');

  clickAction({ action: 'flow-quick-kind', kind: 'agent' });
  assert.strictEqual(getEl('flow-quick-kind-agent').classList.contains('active'), true, 'agent button re-activated');
  assert.strictEqual(getEl('flow-quick-kind-agent').getAttribute('aria-checked'), 'true', 'agent button aria-checked=true');
  assert.strictEqual(getEl('flow-quick-kind-exec').getAttribute('aria-checked'), 'false', 'exec button aria-checked=false');
  assert.strictEqual(getEl('flow-quick-input').placeholder, 'Launch a concurrent agent task…', 'agent placeholder restored on #flow-quick-input');

  // Negative check (S3/S9): blank input fires 0 POST /api/v1/flows requests.
  const quickPostsBefore = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows').length;
  getEl('flow-quick-input').value = '   ';
  clickAction({ action: 'flow-quick-run' });
  await flush(8);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows').length, quickPostsBefore, 'whitespace quick launch dispatches 0 POST /api/v1/flows');

  // Positive submit via button click (agent).
  getEl('flow-quick-input').value = 'Audit authentication middleware';
  clickAction({ action: 'flow-quick-run' });
  await flush(12);
  let quickPosts = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows');
  assert.strictEqual(quickPosts.length, quickPostsBefore + 1, 'quick launch dispatches 1 POST /api/v1/flows');
  const qAgentBody = JSON.parse(quickPosts[quickPosts.length - 1].body);
  assert.strictEqual(qAgentBody.start, true, 'quick launch sends start: true');
  assert.strictEqual(qAgentBody.primary_project_id, 'proj-a', 'quick launch sends selected primary_project_id');
  assert.strictEqual(qAgentBody.nodes.length, 1, 'quick launch creates 1 node');
  assert.strictEqual(qAgentBody.nodes[0].kind, 'agent', 'quick launch node kind is agent');
  assert.strictEqual(qAgentBody.nodes[0].project_id, 'proj-a', 'quick launch node project_id matches');
  assert.strictEqual(qAgentBody.nodes[0].prompt_spec, 'Audit authentication middleware', 'quick launch node prompt_spec matches input');
  assert.strictEqual(getEl('flow-quick-input').value, '', 'quick launch clears #flow-quick-input on success');
  assert.strictEqual(AceLab.state.focusedRunId, 'f-quick-1', 'quick launch focuses newly created flow run');

  // Positive submit via Enter keydown (exec).
  clickAction({ action: 'flow-quick-kind', kind: 'exec' });
  getEl('flow-quick-input').value = 'go test -race ./...';
  getEl('flow-quick-input').dispatch('keydown', { key: 'Enter', isComposing: false, preventDefault() {} });
  await flush(12);
  quickPosts = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows');
  assert.strictEqual(quickPosts.length, quickPostsBefore + 2, 'Enter key on #flow-quick-input dispatches POST /api/v1/flows');
  const qExecBody = JSON.parse(quickPosts[quickPosts.length - 1].body);
  assert.strictEqual(qExecBody.start, true, 'exec quick launch sends start: true');
  assert.strictEqual(qExecBody.nodes[0].kind, 'exec', 'exec quick launch sends kind: exec');
  assert.strictEqual(qExecBody.nodes[0].prompt_spec, 'go test -race ./...', 'exec quick launch sends exact command');
  assert.strictEqual(getEl('flow-quick-input').value, '', 'exec quick launch clears #flow-quick-input');

  // =========================================================================
  // 7. Enriched Async-Hydrated Node Inspector + Dock Toggle + Phone Viewport
  // =========================================================================
  const inspRun = {
    id: 'f-insp', title: 'Inspector Run', primary_project_id: 'proj-a', status: 'running', current_wave: 2, total_waves: 4, created_at: 300,
    nodes: [
      { id: 'n-up', kind: 'agent', project_id: 'proj-a', wave_index: 1, title: 'UpstreamPlan', status: 'done', prompt_spec: 'Plan architecture', completed_order: 1 },
      { id: 'n-err', kind: 'exec', project_id: 'proj-a', wave_index: 2, title: 'VerifyGate', status: 'failed', resolution_state: 'unresolved', prompt_spec: 'go test -race ./internal/web/...', error_summary: 'exit status 1: assertion failed', exit_code: 1, consecutive_gate_failures: 2 },
      { id: 'n-run', kind: 'agent', project_id: 'proj-a', wave_index: 3, title: 'FixWorker', status: 'running', resolution_state: 'unresolved', prompt_spec: 'Fix failing test case', worker_session_id: 's-fix-1' },
      { id: 'n-down', kind: 'select', project_id: 'proj-a', wave_index: 4, title: 'FinalSelect', status: 'queued', resolution_state: 'unresolved', prompt_spec: 'Pick green candidate' }
    ],
    edges: [
      { from: 'n-up', to: 'n-err' },
      { from: 'n-err', to: 'n-run' },
      { from: 'n-run', to: 'n-down' }
    ]
  };
  const completedRun = {
    id: 'f-comp', title: 'Completed Run', primary_project_id: 'proj-a', status: 'completed', current_wave: 1, total_waves: 1, created_at: 310,
    nodes: [{ id: 'c1', kind: 'agent', project_id: 'proj-a', wave_index: 1, title: 'DoneNode', status: 'done', prompt_spec: 'Ship feature' }],
    edges: []
  };
  const cancelledRun = {
    id: 'f-canc', title: 'Cancelled Run', primary_project_id: 'proj-a', status: 'cancelled', current_wave: 1, total_waves: 1, created_at: 320,
    nodes: [{ id: 'x1', kind: 'agent', project_id: 'proj-a', wave_index: 1, title: 'CanceledNode', status: 'canceled', prompt_spec: 'Aborted task' }],
    edges: []
  };

  flowsFixture = [inspRun, completedRun, cancelledRun];
  AceLab.state.allFlows = flowsFixture;
  AceLab.state.flowsByID = { 'f-insp': inspRun, 'f-comp': completedRun, 'f-canc': cancelledRun };
  dagCanvas.clientWidth = 500;
  dagCanvas.clientHeight = 500;
  AceLab.renderFlowView();

  // Defer node detail responses so we verify immediate baseline render + out-of-order rejection!
  const deferredDetails = new Map();
  nodeDetailHandler = (runId, nodeId) => new Promise((resolve) => {
    deferredDetails.set(runId + ':' + nodeId, resolve);
  });

  // 7a. Immediate baseline render shows Prompt/Command EVEN WHEN error_summary is non-empty, triggers GET /nodes/{id}.
  clickAction({ action: 'inspect-node', runId: 'f-insp', nodeId: 'n-err' });
  await flush(4);
  assert.strictEqual(inspectorEl.hidden, false, 'inspect-node immediately reveals #node-inspector');
  const baseErrHTML = inspectorEl.innerHTML;
  assert(baseErrHTML.includes('VerifyGate'), 'baseline inspector renders node title');
  assert(baseErrHTML.includes('<span>Command</span>') && baseErrHTML.includes('go test -race ./internal/web/...'), 'baseline inspector ALWAYS renders Command/Prompt even when error_summary is non-empty');
  assert(baseErrHTML.includes('exit status 1: assertion failed'), 'baseline inspector renders error_summary');
  assert(baseErrHTML.includes('Loading node details…'), 'baseline inspector displays loading indicator before hydration resolves');
  assert(baseErrHTML.includes('data-action="open-flow-add-node"') && baseErrHTML.includes('Follow-up Node'), 'active run inspector renders [+ Follow-up Node]');
  assert(calls.some(c => c.method === 'GET' && c.url === '/api/v1/flows/f-insp/nodes/n-err'), 'clicking node triggers GET /api/v1/flows/f-insp/nodes/n-err');

  // Resolve hydrated detail for n-err matching EXACT Go backend flowNodeDetailResponse wire schema
  // (detail.node.env server-redacted, empty detail.node.git_branch & detail.node.worktree_path falling back
  // to top-level detail.git_branch & detail.worker_session.worktree_path, string[] changed_files, recent_events[].summary_text).
  deferredDetails.get('f-insp:n-err')({
    node: {
      ...inspRun.nodes[1],
      run_id: 'f-insp',
      lock_class: 'light',
      git_branch: '',
      worktree_path: '',
      argv: ['go', 'test', '-race', './internal/web/...'],
      env: { API_TOKEN: '[REDACTED]', GOFLAGS: '-race' },
      output_excerpt: 'FAIL TestFoo (0.02s)',
      review_verdict_json: JSON.stringify({ verdict: 'fail', why: '1 assertion failed' }),
      updated_at: 305
    },
    run: {
      id: 'f-insp',
      primary_project_id: 'proj-a',
      title: 'Inspector Run',
      current_wave: 2,
      total_waves: 4,
      status: 'running',
      created_at: 300
    },
    upstream_nodes: [{ id: 'n-up', title: 'UpstreamPlan', kind: 'agent', status: 'done', resolution_state: 'unresolved', wave_index: 1 }],
    downstream_nodes: [{ id: 'n-run', title: 'FixWorker', kind: 'agent', status: 'running', resolution_state: 'unresolved', wave_index: 3 }],
    worker_session: {
      id: 'flow:f-insp:n-err',
      title: 'VerifyGate',
      engine_id: '',
      model_id: '',
      effort: '',
      attention_state: 'idle',
      turn_count: 1,
      context_usage_pct: 12,
      worktree_path: '/tmp/wt/verify-gate',
      updated_at: 305
    },
    changed_files: ['internal/web/web_test.go'],
    recent_events: [{ seq: 101, session_id: 'flow:f-insp:n-err', turn_seq: 1, kind: 'exec_stderr', summary_text: 'assertion failed at line 42', created_at: 305 }],
    git_branch: 'ace/flow-verify-gate'
  });
  await flush(8);
  const hydErrHTML = inspectorEl.innerHTML;
  assert(hydErrHTML.includes('go test -race ./internal/web/...') && hydErrHTML.includes('API_TOKEN=[REDACTED]') && hydErrHTML.includes('GOFLAGS=-race'), 'P1-2/P1-3 hydrated inspector displays Command and server-redacted detail.node.env');
  assert(hydErrHTML.includes('argv: [&quot;go&quot;,&quot;test&quot;,&quot;-race&quot;,&quot;./internal/web/...&quot;]'), 'hydrated inspector displays scrubbed argv');
  assert(hydErrHTML.includes('exit status 1: assertion failed'), 'hydrated inspector keeps Error section alongside Command');
  assert(hydErrHTML.includes('FAIL TestFoo (0.02s)'), 'hydrated inspector displays output_excerpt');
  assert(hydErrHTML.includes('<span>Branch</span>') && hydErrHTML.includes('ace/flow-verify-gate') && hydErrHTML.includes('data-copy="ace/flow-verify-gate"'), 'P1-2/P1-3 hydrated inspector displays Branch from top-level detail.git_branch when detail.node.git_branch is empty');
  assert(hydErrHTML.includes('<span>Worktree</span>') && hydErrHTML.includes('/tmp/wt/verify-gate') && hydErrHTML.includes('data-copy="/tmp/wt/verify-gate"'), 'P1-2/P1-3 hydrated inspector displays Worktree from detail.worker_session.worktree_path when detail.node.worktree_path is empty');
  assert(hydErrHTML.includes('internal/web/web_test.go'), 'hydrated inspector displays string[] changed_files');
  assert(hydErrHTML.includes('assertion failed at line 42'), 'hydrated inspector displays recent_events[].summary_text');
  assert(hydErrHTML.includes('1 assertion failed'), 'hydrated inspector displays parsed verdict');

  // 7b. Out-of-order async responses (stale flowInspectorReqSeq) are discarded cleanly.
  deferredDetails.clear();
  clickAction({ action: 'inspect-node', runId: 'f-insp', nodeId: 'n-up' });
  const seqA = AceLab.state.flowInspectorReqSeq;
  await flush(2);
  clickAction({ action: 'inspect-node', runId: 'f-insp', nodeId: 'n-run' });
  const seqB = AceLab.state.flowInspectorReqSeq;
  assert(seqB > seqA, 'second node selection increments flowInspectorReqSeq');
  await flush(2);
  deferredDetails.get('f-insp:n-run')({
    node: { ...inspRun.nodes[2], run_id: 'f-insp', lock_class: 'light', output_excerpt: 'FRESH_N_RUN_OUTPUT', updated_at: 306 },
    run: { id: 'f-insp', primary_project_id: 'proj-a', title: 'Inspector Run', current_wave: 2, total_waves: 4, status: 'running', created_at: 300 },
    upstream_nodes: [{ id: 'n-err', title: 'VerifyGate', kind: 'exec', status: 'failed', resolution_state: 'unresolved', wave_index: 2 }],
    downstream_nodes: [{ id: 'n-down', title: 'FinalSelect', kind: 'select', status: 'queued', resolution_state: 'unresolved', wave_index: 4 }],
    recent_events: [],
    changed_files: []
  });
  await flush(8);
  assert(inspectorEl.innerHTML.includes('FRESH_N_RUN_OUTPUT'), 'newer response B hydrated into inspector');
  deferredDetails.get('f-insp:n-up')({
    node: { ...inspRun.nodes[0], run_id: 'f-insp', lock_class: 'light', output_excerpt: 'STALE_N_UP_OUTPUT', updated_at: 301 },
    run: { id: 'f-insp', primary_project_id: 'proj-a', title: 'Inspector Run', current_wave: 2, total_waves: 4, status: 'running', created_at: 300 },
    upstream_nodes: [],
    downstream_nodes: [{ id: 'n-err', title: 'VerifyGate', kind: 'exec', status: 'failed', resolution_state: 'unresolved', wave_index: 2 }],
    recent_events: [],
    changed_files: []
  });
  await flush(8);
  assert.strictEqual(AceLab.state.selectedNodeId, 'n-run', 'selectedNodeId stays n-run');
  assert.strictEqual(AceLab.state.flowInspectorDetail.node.id, 'n-run', 'stale response A did NOT overwrite flowInspectorDetail');
  assert(inspectorEl.innerHTML.includes('FRESH_N_RUN_OUTPUT') && !inspectorEl.innerHTML.includes('STALE_N_UP_OUTPUT'), 'stale out-of-order response discarded from inspector DOM');

  // 7c. Re-rendering inspector preserves #node-steer-in value, selectionStart/selectionEnd, and focus!
  const steerBefore = elements.get('node-steer-in');
  assert(steerBefore, 'running agent node renders #node-steer-in');
  steerBefore.value = 'prioritize race test';
  steerBefore.selectionStart = 11;
  steerBefore.selectionEnd = 15;
  activeDocumentEl = steerBefore;
  inspectorEl.scrollTop = 140;
  AceLab.renderNodeInspector();
  const steerAfter = elements.get('node-steer-in');
  assert(steerAfter && steerAfter !== steerBefore, 'inspector re-render replaced DOM input element');
  assert.strictEqual(steerAfter.value, 'prioritize race test', 're-render preserved #node-steer-in.value');
  assert.strictEqual(steerAfter.selectionStart, 11, 're-render preserved #node-steer-in.selectionStart');
  assert.strictEqual(steerAfter.selectionEnd, 15, 're-render preserved #node-steer-in.selectionEnd');
  assert.strictEqual(steerAfter.focusCalls, 1, 're-render restored focus onto #node-steer-in');
  assert.strictEqual(activeDocumentEl, steerAfter, 'document.activeElement points to restored #node-steer-in');
  assert.strictEqual(inspectorEl.scrollTop, 140, 're-render preserved inspector scrollTop');

  // 7d. Upstream/Downstream chips render and clicking one inspects + pans canvas!
  const runInspHTML = inspectorEl.innerHTML;
  assert(runInspHTML.includes('<span>Upstream</span>') && runInspHTML.includes('data-node-id="n-err" data-pan="1"'), 'inspector renders clickable Upstream chip with data-pan="1"');
  assert(runInspHTML.includes('<span>Downstream</span>') && runInspHTML.includes('data-node-id="n-down" data-pan="1"'), 'inspector renders clickable Downstream chip with data-pan="1"');
  dagCanvas.scrollLeft = 0;
  clickAction({ action: 'inspect-node', runId: 'f-insp', nodeId: 'n-down', pan: '1' });
  await flush(4);
  assert.strictEqual(AceLab.state.selectedNodeId, 'n-down', 'clicking downstream chip selects n-down');
  assert(calls.some(c => c.method === 'GET' && c.url === '/api/v1/flows/f-insp/nodes/n-down'), 'clicking downstream chip triggers node hydration GET');
  assert(dagCanvas.scrollLeft > 0, 'clicking downstream chip with data-pan="1" pans #dag-canvas toward n-down');
  if (deferredDetails.has('f-insp:n-down')) {
    deferredDetails.get('f-insp:n-down')({ node: { ...inspRun.nodes[3], run_id: 'f-insp' } });
    await flush(6);
  }

  // 7e. Copy buttons invoke clipboard.
  clipboardWrites.length = 0;
  clickAction({ action: 'copy-inspector-text', copy: 'ace/flow-verify-gate' });
  clickAction({ action: 'copy-inspector-text', copy: '/tmp/wt/verify-gate' });
  clickAction({ action: 'copy-inspector-text', copy: 'go test -race ./internal/web/...' });
  await flush(4);
  assert.deepStrictEqual(clipboardWrites, ['ace/flow-verify-gate', '/tmp/wt/verify-gate', 'go test -race ./internal/web/...'], 'copy-inspector-text buttons invoke navigator.clipboard.writeText with exact payloads');

  // 7f. [+ Follow-up Node] button renders on completed runs and is HIDDEN on cancelled runs.
  nodeDetailHandler = null;
  clickAction({ action: 'inspect-node', runId: 'f-comp', nodeId: 'c1' });
  await flush(8);
  assert(inspectorEl.innerHTML.includes('data-action="open-flow-add-node"') && inspectorEl.innerHTML.includes('Follow-up Node'), 'completed run renders [+ Follow-up Node] button');
  assert(getEl('flow-toolbar-run-actions').innerHTML.includes('data-action="open-flow-add-node"'), 'completed run toolbar renders Add Node button');

  clickAction({ action: 'inspect-node', runId: 'f-canc', nodeId: 'x1' });
  await flush(8);
  assert(!inspectorEl.innerHTML.includes('open-flow-add-node') && !inspectorEl.innerHTML.includes('Follow-up Node'), 'cancelled run HIDES [+ Follow-up Node] in inspector');
  assert(!getEl('flow-toolbar-run-actions').innerHTML.includes('open-flow-add-node'), 'cancelled run HIDES Add Node in toolbar');

  // 7g. Dock toggle switches right <-> bottom (.dock-bottom on #flow-body) and phone viewport clears inline width & height.
  ctx.window.innerWidth = 1280;
  AceLab.state.flowInspectorDock = 'right';
  AceLab.syncInspectorDockLayout();
  assert.strictEqual(getEl('flow-body').classList.contains('dock-bottom'), false, 'right dock removes .dock-bottom on #flow-body');
  assert.strictEqual(getEl('inspector-resizer').getAttribute('aria-orientation'), 'vertical', 'right dock sets vertical resizer orientation');
  assert(inspectorEl.style.width !== '' && inspectorEl.style.height === '', 'desktop right dock sets inline width and clears height');

  clickAction({ action: 'toggle-inspector-dock' });
  assert.strictEqual(AceLab.state.flowInspectorDock, 'bottom', 'toggle-inspector-dock switches to bottom');
  assert.strictEqual(storageMap.get('ace_lab_inspector_dock_v1'), 'bottom', 'bottom dock persisted to localStorage');
  assert.strictEqual(getEl('flow-body').classList.contains('dock-bottom'), true, 'bottom dock adds .dock-bottom on #flow-body');
  assert.strictEqual(getEl('inspector-resizer').getAttribute('aria-orientation'), 'horizontal', 'bottom dock sets horizontal resizer orientation');
  assert(inspectorEl.style.height !== '' && inspectorEl.style.width === '', 'desktop bottom dock sets inline height and clears width');

  // Phone viewport (<= 640px): syncInspectorDockLayout() clears BOTH inline style.width and style.height.
  ctx.window.innerWidth = 412;
  AceLab.syncInspectorDockLayout();
  assert.strictEqual(inspectorEl.style.width, '', 'phone viewport clears #node-inspector.style.width (bottom dock)');
  assert.strictEqual(inspectorEl.style.height, '', 'phone viewport clears #node-inspector.style.height (bottom dock)');

  // Also verify right dock on desktop -> phone boundary (640px) clears inline width & height.
  ctx.window.innerWidth = 1280;
  clickAction({ action: 'toggle-inspector-dock' });
  assert.strictEqual(AceLab.state.flowInspectorDock, 'right', 'toggle-inspector-dock switches back to right');
  assert.strictEqual(getEl('flow-body').classList.contains('dock-bottom'), false, 'toggling back removes .dock-bottom');
  assert(inspectorEl.style.width !== '', 'desktop right dock re-applies inline width');
  ctx.window.innerWidth = 640;
  AceLab.syncInspectorDockLayout();
  assert.strictEqual(inspectorEl.style.width, '', 'phone viewport boundary (640px) clears #node-inspector.style.width');
  assert.strictEqual(inspectorEl.style.height, '', 'phone viewport boundary (640px) clears #node-inspector.style.height');

  // 7h. [P1-9] ctx-flow-steer clears stale detail and invokes hydrateSelectedFlowNode().
  ctx.window.innerWidth = 1280;
  flowsFixture = [inspRun, completedRun, cancelledRun];
  AceLab.state.allFlows = flowsFixture;
  AceLab.state.flowsByID = { 'f-insp': inspRun, 'f-comp': completedRun, 'f-canc': cancelledRun };
  AceLab.state.view = 'flow';
  deferredDetails.clear();
  nodeDetailHandler = (runId, nodeId) => new Promise((resolve) => {
    deferredDetails.set(runId + ':' + nodeId, resolve);
  });

  // First inspect and hydrate n-err so flowInspectorDetail holds stale detail for f-insp:n-err.
  clickAction({ action: 'inspect-node', runId: 'f-insp', nodeId: 'n-err' });
  await flush(4);
  deferredDetails.get('f-insp:n-err')({
    node: { ...inspRun.nodes[1], run_id: 'f-insp', lock_class: 'light', output_excerpt: 'STALE_ERR_DETAIL', updated_at: 305 },
    run: { id: 'f-insp', primary_project_id: 'proj-a', title: 'Inspector Run', current_wave: 2, total_waves: 4, status: 'running', created_at: 300 },
    upstream_nodes: [],
    downstream_nodes: [],
    recent_events: [],
    changed_files: []
  });
  await flush(8);
  assert.strictEqual(AceLab.state.flowInspectorDetail.node.id, 'n-err', 'P1-9 precondition: stale detail belongs to n-err');
  assert(inspectorEl.innerHTML.includes('STALE_ERR_DETAIL'), 'P1-9 precondition: inspector displays n-err detail');

  const steerGetsBefore = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/flows/f-insp/nodes/n-run').length;
  const steerSeqBefore = AceLab.state.flowInspectorReqSeq;
  deferredDetails.clear();
  clickAction({ action: 'ctx-flow-steer', runId: 'f-insp', nodeId: 'n-run' });
  assert.strictEqual(AceLab.state.selectedRunId, 'f-insp', 'P1-9 ctx-flow-steer updates selectedRunId');
  assert.strictEqual(AceLab.state.selectedNodeId, 'n-run', 'P1-9 ctx-flow-steer updates selectedNodeId');
  assert.strictEqual(AceLab.state.flowInspectorDetail, null, 'P1-9 ctx-flow-steer clears stale flowInspectorDetail before hydration');
  assert.strictEqual(AceLab.state.flowInspectorLoading, true, 'P1-9 ctx-flow-steer starts hydration (flowInspectorLoading=true)');
  assert.strictEqual(AceLab.state.flowInspectorReqSeq, steerSeqBefore + 1, 'P1-9 ctx-flow-steer bumps flowInspectorReqSeq via hydrateSelectedFlowNode()');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/flows/f-insp/nodes/n-run').length, steerGetsBefore + 1, 'P1-9 ctx-flow-steer invokes GET /api/v1/flows/f-insp/nodes/n-run');
  assert(!inspectorEl.innerHTML.includes('STALE_ERR_DETAIL'), 'P1-9 ctx-flow-steer removes stale n-err detail from inspector DOM');
  const steeredInp = elements.get('node-steer-in');
  assert(steeredInp && steeredInp.focusCalls >= 1 && activeDocumentEl === steeredInp, 'P1-9 ctx-flow-steer focuses #node-steer-in');

  deferredDetails.get('f-insp:n-run')({
    node: { ...inspRun.nodes[2], run_id: 'f-insp', lock_class: 'light', output_excerpt: 'STEER_HYDRATED_OUTPUT', updated_at: 308 },
    run: { id: 'f-insp', primary_project_id: 'proj-a', title: 'Inspector Run', current_wave: 2, total_waves: 4, status: 'running', created_at: 300 },
    upstream_nodes: [{ id: 'n-err', title: 'VerifyGate', kind: 'exec', status: 'failed', resolution_state: 'unresolved', wave_index: 2 }],
    downstream_nodes: [{ id: 'n-down', title: 'FinalSelect', kind: 'select', status: 'queued', resolution_state: 'unresolved', wave_index: 4 }],
    worker_session: { id: 's-fix-1', title: 'FixWorker', engine_id: 'eng-1', model_id: 'model-a', effort: 'high', attention_state: 'running', turn_count: 1, context_usage_pct: 20, worktree_path: '/tmp/wt/fix-worker', updated_at: 308 },
    recent_events: [{ seq: 201, session_id: 's-fix-1', turn_seq: 1, kind: 'assistant_message', summary_text: 'Applying steer guidance', created_at: 308 }],
    changed_files: ['internal/web/static/js/menus.js'],
    git_branch: 'ace/flow-fix-worker'
  });
  await flush(8);
  assert.strictEqual(AceLab.state.flowInspectorLoading, false, 'P1-9 hydration completes cleanly');
  assert.strictEqual(AceLab.state.flowInspectorDetail.node.id, 'n-run', 'P1-9 hydrated flowInspectorDetail belongs to n-run');
  assert(inspectorEl.innerHTML.includes('STEER_HYDRATED_OUTPUT') && inspectorEl.innerHTML.includes('Applying steer guidance'), 'P1-9 fresh hydrated n-run detail rendered');

  // 7i. [P1-10] Escape in chat view closes #file-drawer instead of hijacking flow selection;
  // Escape and empty canvas click in flow view reset flowInspectorLoading=false and bump flowInspectorReqSeq.
  AceLab.state.popover = null;
  AceLab.state.modalKind = null;
  AceLab.state.settingsResetArmedUntil = 0;
  assert.strictEqual(AceLab.state.selectedNodeId, 'n-run', 'P1-10 precondition: flow node n-run selected');
  AceLab.switchView('chat');
  AceLab.state.filePanelOpen = true;
  AceLab.renderFileDrawer();
  assert.strictEqual(getEl('file-drawer').hidden, false, 'P1-10 precondition: #file-drawer open in chat view');

  keydownHandlers.forEach(fn => fn({ key: 'Escape', preventDefault() {} }));
  assert.strictEqual(AceLab.state.filePanelOpen, false, 'P1-10 Escape in chat view closes filePanelOpen instead of being hijacked by flow selection');
  assert.strictEqual(getEl('file-drawer').hidden, true, 'P1-10 Escape in chat view hides #file-drawer');
  assert.strictEqual(AceLab.state.selectedNodeId, 'n-run', 'P1-10 Escape in chat view leaves flow selectedNodeId untouched');
  assert.strictEqual(AceLab.state.selectedRunId, 'f-insp', 'P1-10 Escape in chat view leaves flow selectedRunId untouched');

  // Switch back to flow view with an in-flight hydration request -> Escape resets flowInspectorLoading=false & bumps flowInspectorReqSeq.
  AceLab.switchView('flow');
  await flush(6);
  deferredDetails.clear();
  clickAction({ action: 'inspect-node', runId: 'f-insp', nodeId: 'n-err' });
  assert.strictEqual(AceLab.state.flowInspectorLoading, true, 'P1-10 precondition: hydration in-flight for n-err');
  const seqBeforeEsc = AceLab.state.flowInspectorReqSeq;
  keydownHandlers.forEach(fn => fn({ key: 'Escape', preventDefault() {} }));
  assert.strictEqual(AceLab.state.selectedNodeId, null, 'P1-10 Escape in flow view clears selectedNodeId');
  assert.strictEqual(AceLab.state.selectedRunId, null, 'P1-10 Escape in flow view clears selectedRunId');
  assert.strictEqual(AceLab.state.flowInspectorDetail, null, 'P1-10 Escape in flow view clears flowInspectorDetail');
  assert.strictEqual(AceLab.state.flowInspectorLoading, false, 'P1-10 Escape in flow view resets flowInspectorLoading=false');
  assert.strictEqual(AceLab.state.flowInspectorReqSeq, seqBeforeEsc + 1, 'P1-10 Escape in flow view bumps flowInspectorReqSeq');
  assert.strictEqual(inspectorEl.hidden, true, 'P1-10 Escape in flow view hides #node-inspector');
  // Late-resolving response for stale seq must be discarded cleanly.
  deferredDetails.get('f-insp:n-err')({
    node: { ...inspRun.nodes[1], run_id: 'f-insp', lock_class: 'light', output_excerpt: 'LATE_AFTER_ESC', updated_at: 309 },
    run: { id: 'f-insp', primary_project_id: 'proj-a', title: 'Inspector Run', current_wave: 2, total_waves: 4, status: 'running', created_at: 300 },
    upstream_nodes: [],
    downstream_nodes: [],
    recent_events: [],
    changed_files: []
  });
  await flush(8);
  assert.strictEqual(AceLab.state.flowInspectorDetail, null, 'P1-10 late response after Escape discarded');
  assert.strictEqual(inspectorEl.hidden, true, 'P1-10 inspector stays hidden after stale Escape response');

  // Empty canvas click in flow view while hydration is in-flight -> resets flowInspectorLoading=false & bumps flowInspectorReqSeq.
  deferredDetails.clear();
  clickAction({ action: 'inspect-node', runId: 'f-insp', nodeId: 'n-run' });
  assert.strictEqual(AceLab.state.flowInspectorLoading, true, 'P1-10 precondition: hydration in-flight for n-run');
  const seqBeforeCanvasClick = AceLab.state.flowInspectorReqSeq;
  clickHandlers.forEach(fn => fn({ target: dagCanvas }));
  assert.strictEqual(AceLab.state.selectedNodeId, null, 'P1-10 empty canvas click clears selectedNodeId');
  assert.strictEqual(AceLab.state.selectedRunId, null, 'P1-10 empty canvas click clears selectedRunId');
  assert.strictEqual(AceLab.state.flowInspectorDetail, null, 'P1-10 empty canvas click clears flowInspectorDetail');
  assert.strictEqual(AceLab.state.flowInspectorLoading, false, 'P1-10 empty canvas click resets flowInspectorLoading=false');
  assert.strictEqual(AceLab.state.flowInspectorReqSeq, seqBeforeCanvasClick + 1, 'P1-10 empty canvas click bumps flowInspectorReqSeq');
  assert.strictEqual(inspectorEl.hidden, true, 'P1-10 empty canvas click hides #node-inspector');
  deferredDetails.get('f-insp:n-run')({
    node: { ...inspRun.nodes[2], run_id: 'f-insp', lock_class: 'light', output_excerpt: 'LATE_AFTER_CANVAS_CLICK', updated_at: 310 },
    run: { id: 'f-insp', primary_project_id: 'proj-a', title: 'Inspector Run', current_wave: 2, total_waves: 4, status: 'running', created_at: 300 },
    upstream_nodes: [],
    downstream_nodes: [],
    recent_events: [],
    changed_files: []
  });
  await flush(8);
  assert.strictEqual(AceLab.state.flowInspectorDetail, null, 'P1-10 late response after empty canvas click discarded');
  assert.strictEqual(inspectorEl.hidden, true, 'P1-10 inspector stays hidden after stale canvas click response');

  process.exit(0);
})().catch(err => { console.error(err); process.exit(1); });
`

	harnessPath := filepath.Join(tmpDir, "flow_redesign_geometry_behavior_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write flow_redesign_geometry_behavior_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA Flow redesign geometry & behavior test failed: %v\n%s", cerr, string(out))
	}
}

func TestEmbeddedSPAFlowComposerModal(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()
	tmpDir := t.TempDir()
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, err := fs.ReadFile(staticFS, scriptRel)
		if err != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, err)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, err)
		}
		if err := os.WriteFile(dst, jsBytes, 0o600); err != nil {
			t.Fatalf("write %s: %v", scriptRel, err)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');

const scriptFiles = process.argv.slice(2);

function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}

const elements = new Map();
function makeEl(id, tag = 'div') {
  const attrs = new Map();
  const elListeners = {};
  let rawHTML = '';
  return {
    id, tagName: tag.toUpperCase(), value: '', textContent: '', hidden: false,
    disabled: false, style: { width: '', height: '', zIndex: '', setProperty() {} }, dataset: {},
    scrollTop: 0, scrollLeft: 0, scrollHeight: 0, scrollWidth: 0, clientHeight: 500, clientWidth: 1000,
    classList: makeClassList(), className: '',
    get innerHTML() { return rawHTML; },
    set innerHTML(v) {
      rawHTML = String(v ?? '');
      if (this._onInnerHTML) this._onInnerHTML(rawHTML);
    },
    scrollTo(opts) {
      if (opts && typeof opts === 'object') {
        if (typeof opts.left === 'number') this.scrollLeft = opts.left;
        if (typeof opts.top === 'number') this.scrollTop = opts.top;
      }
    },
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    hasAttribute(k) { return attrs.has(k); },
    addEventListener(ev, fn) { elListeners[ev] = elListeners[ev] || []; elListeners[ev].push(fn); },
    removeEventListener() {},
    dispatch(ev, payload) { (elListeners[ev] || []).forEach(fn => fn(payload || {})); },
    focus() {}, select() {}, click() {},
    contains(other) { return other === this; },
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 0, right: 300, top: 0, bottom: 200, width: 300, height: 200 }; },
    scrollIntoView() {}
  };
}

const getEl = (id) => {
  if (!elements.has(id)) elements.set(id, makeEl(id));
  return elements.get(id);
};

// Track #modal-box innerHTML replacements and parse live .flow-builder-card / .flow-dep-toggle DOM nodes
// so in-place ID rename tests verify real DOM mutation without box.innerHTML replacement.
let modalBoxInnerHTMLWrites = 0;
let parsedBuilderCards = [];

function parseFlowBuilderCards(html) {
  const cards = [];
  const rawSegs = String(html || '').split('<div class="flow-builder-card ').slice(1);
  for (const rawSeg of rawSegs) {
    const cut = rawSeg.indexOf('<div class="btn-row flow-builder-add-row">');
    const cardHTML = '<div class="flow-builder-card ' + (cut >= 0 ? rawSeg.slice(0, cut) : rawSeg);
    const openMatch = /^<div\b([^>]*)>/.exec(cardHTML);
    const openAttrs = openMatch ? openMatch[1] : '';
    const idxMatch = /data-node-index="(\d+)"/.exec(openAttrs);
    const idMatch = /data-node-id="([^"]*)"/.exec(openAttrs);
    const card = makeEl('', 'div');
    card.dataset = {
      nodeIndex: idxMatch ? idxMatch[1] : String(cards.length),
      nodeId: idMatch ? idMatch[1] : ''
    };
    card.setAttribute('data-node-index', card.dataset.nodeIndex);
    card.setAttribute('data-node-id', card.dataset.nodeId);

    const waveMatch = /class="flow-builder-wave-badge[^"]*">([^<]*)<\/span>/.exec(cardHTML);
    const waveBadge = makeEl('', 'span');
    waveBadge.textContent = waveMatch ? waveMatch[1] : '';

    const ownNodeIdEls = [];
    const removeMatch = /<button\b([^>]*data-action="flow-builder-remove-node"[^>]*)>/.exec(cardHTML);
    if (removeMatch) {
      const rmEl = makeEl('', 'button');
      const rmNid = /data-node-id="([^"]*)"/.exec(removeMatch[1]);
      rmEl.dataset = { nodeId: rmNid ? rmNid[1] : '' };
      rmEl.setAttribute('data-node-id', rmEl.dataset.nodeId);
      ownNodeIdEls.push(rmEl);
    }

    const depBtns = [];
    const depRe = /<button\b([^>]*class="[^"]*flow-dep-toggle[^"]*"[^>]*)>([\s\S]*?)<\/button>/g;
    let dm;
    while ((dm = depRe.exec(cardHTML)) !== null) {
      const bAttrs = dm[1];
      const bInner = dm[2];
      const btn = makeEl('', 'button');
      const clsMatch = /class="([^"]*)"/.exec(bAttrs);
      if (clsMatch && clsMatch[1].includes('is-existing')) {
        btn.classList.add('is-existing');
      }
      const bNodeIdx = /data-node-index="(\d+)"/.exec(bAttrs);
      const bNodeId = /data-node-id="([^"]*)"/.exec(bAttrs);
      const bDepId = /data-dep-id="([^"]*)"/.exec(bAttrs);
      const bDepNodeIdx = /data-dep-node-index="(\d+)"/.exec(bAttrs);
      btn.dataset = {
        nodeIndex: bNodeIdx ? bNodeIdx[1] : '',
        nodeId: bNodeId ? bNodeId[1] : '',
        depId: bDepId ? bDepId[1] : ''
      };
      if (bDepNodeIdx) {
        btn.dataset.depNodeIndex = bDepNodeIdx[1];
        btn.setAttribute('data-dep-node-index', bDepNodeIdx[1]);
      }
      btn.setAttribute('data-node-index', btn.dataset.nodeIndex);
      btn.setAttribute('data-node-id', btn.dataset.nodeId);
      btn.setAttribute('data-dep-id', btn.dataset.depId);

      const lblMatch = /<span\b[^>]*data-dep-label="([^"]*)"[^>]*>([^<]*)<\/span>/.exec(bInner);
      const labelSpan = makeEl('', 'span');
      if (lblMatch) {
        labelSpan.dataset = { depLabel: lblMatch[1] };
        labelSpan.setAttribute('data-dep-label', lblMatch[1]);
        labelSpan.textContent = lblMatch[2];
      }
      btn.querySelector = (sel) => sel === '[data-dep-label]' ? labelSpan : null;
      depBtns.push(btn);
      ownNodeIdEls.push(btn);
    }

    card._depBtns = depBtns;
    card.querySelector = (sel) => sel === '.flow-builder-wave-badge' ? waveBadge : null;
    card.querySelectorAll = (sel) => {
      if (sel === '.flow-dep-toggle') return depBtns;
      if (sel === '[data-node-id]') return ownNodeIdEls;
      return [];
    };
    cards.push(card);
  }
  return cards;
}

const modalBox = getEl('modal-box');
modalBox._onInnerHTML = (html) => {
  modalBoxInnerHTMLWrites++;
  parsedBuilderCards = parseFlowBuilderCards(html);
};
modalBox.querySelectorAll = (sel) => {
  if (sel === '.flow-builder-card') return parsedBuilderCards;
  if (sel === '.flow-dep-toggle') return parsedBuilderCards.flatMap(c => c._depBtns);
  return [];
};

const listeners = {};
const calls = [];
const storageMap = new Map();
let createSeq = 0;

const chatSession = {
  id: 's-chat-1', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
  accent_token: 'aqua', title: 'Active Chat Thread', mode: 'act', unattended_mode: false,
  source: 'web', active_flow_run_id: null, flow_node_id: null,
  role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', effort: 'high', attention_state: 'idle', turn_count: 1, updated_at: 1000
};

let flowsFixture = [
  {
    id: 'f-existing', title: 'Existing Active Run', primary_project_id: 'proj-a', status: 'running',
    current_wave: 1, total_waves: 2, created_at: 100,
    nodes: [
      { id: 'e1', kind: 'agent', project_id: 'proj-a', wave_index: 1, title: 'Existing One', status: 'done', prompt_spec: 'Do one' },
      { id: 'e2', kind: 'exec', project_id: 'proj-a', wave_index: 2, title: 'Existing Two', status: 'running', prompt_spec: 'go test ./...' }
    ],
    edges: [{ from: 'e1', to: 'e2' }]
  },
  {
    id: 'f-canc', title: 'Cancelled Flow', primary_project_id: 'proj-a', status: 'cancelled',
    current_wave: 1, total_waves: 1, created_at: 90,
    nodes: [
      { id: 'c1', kind: 'agent', project_id: 'proj-a', wave_index: 1, title: 'Aborted', status: 'canceled', prompt_spec: 'Stopped' }
    ],
    edges: []
  }
];

const ctx = {
  console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error, Promise,
  localStorage: {
    getItem: (k) => (storageMap.has(k) ? storageMap.get(k) : null),
    setItem: (k, v) => { storageMap.set(k, String(v)); }
  },
  navigator: { clipboard: { writeText: async () => {} } },
  WebSocket: class FakeWS { constructor(url) { this.url = url; this.readyState = 1; } addEventListener() {} close() {} },
  IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
  setTimeout: () => 1, clearTimeout: () => {}, setInterval: () => 1, clearInterval: () => {},
  fetch: async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    const body = opts && opts.body;
    calls.push({ kind: 'fetch', method, url, body });
    const makeResp = (status, obj) => ({
      ok: status >= 200 && status < 300,
      status,
      headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
      json: async () => obj,
      text: async () => JSON.stringify(obj)
    });
    if (url.startsWith('/api/v1/bootstrap')) {
      return makeResp(200, {
        projects: [
          { id: 'proj-a', monogram: 'ALP', display_name: 'alpha', accent_token: 'aqua', pinned_rank: 1, session_count: 1, needs_attention_count: 0 },
          { id: 'proj-b', monogram: 'BET', display_name: 'beta', accent_token: 'blue', pinned_rank: 2, session_count: 0, needs_attention_count: 0 }
        ],
        general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
        workers_summary: { warm: 1, max_warm: 3, running: 0 },
        quota: [], offload_leases: [], available_models: [],
        sessions: { needs_attention: [], active_now: [], recent: [chatSession] },
        active_flows: flowsFixture,
        events_delta: [], latest_seq: 1
      });
    }
    if (url.startsWith('/api/v1/sessions/s-chat-1?')) {
      return makeResp(200, { session: chatSession, events: [], checkpoints: [], prompt_queue: [], handoff_card: null });
    }
    if (url === '/api/v1/sessions/s-chat-1/evidence') {
      return makeResp(404, { error: { code: 'not_found', message: 'none' } });
    }
    if (url === '/api/v1/ops') {
      return makeResp(200, { incidents: [], reversible_facts: [], knowledge_flags: {}, engine_inspector: { engines: {}, routing: { roles: {} }, profiles: {}, audits: {} } });
    }
    if (url === '/api/v1/flows?include_graph=true') {
      return makeResp(200, { flows: flowsFixture });
    }
    if (url === '/api/v1/flows' && method === 'POST') {
      const parsed = JSON.parse(body || '{}');
      const id = 'f-created-' + (++createSeq);
      const created = {
        id, title: parsed.title || 'Created Flow', primary_project_id: parsed.primary_project_id || null,
        origin_session_id: parsed.origin_session_id || null,
        status: 'running', current_wave: 1, total_waves: 2, created_at: 200 + createSeq,
        nodes: (parsed.nodes || []).map((n) => ({ ...n, status: 'queued', wave_index: 1, resolution_state: 'unresolved' })),
        edges: []
      };
      flowsFixture = flowsFixture.concat([created]);
      return makeResp(201, created);
    }
    const addMatch = /^\/api\/v1\/flows\/([^/]+)\/nodes$/.exec(url);
    if (addMatch && method === 'POST') {
      const runId = decodeURIComponent(addMatch[1]);
      const parsed = JSON.parse(body || '{}');
      const target = flowsFixture.find(f => f.id === runId);
      if (!target) return makeResp(404, { error: { code: 'not_found', message: 'not found' } });
      const appended = (parsed.nodes || []).map((n) => ({ ...n, status: 'queued', wave_index: 3, resolution_state: 'unresolved' }));
      target.nodes = target.nodes.concat(appended);
      for (const n of (parsed.nodes || [])) {
        for (const dep of (n.depends_on || [])) {
          target.edges.push({ from: dep, to: n.id });
        }
      }
      return makeResp(200, target);
    }
    if (url.startsWith('/api/v1/flows/') && method === 'GET') {
      const fid = decodeURIComponent(url.slice('/api/v1/flows/'.length));
      const hit = flowsFixture.find(f => f.id === fid);
      return makeResp(hit ? 200 : 404, hit || { error: { code: 'not_found', message: 'not found' } });
    }
    return makeResp(200, {});
  },
  document: {
    readyState: 'complete',
    body: { classList: makeClassList() },
    getElementById: getEl,
    querySelectorAll: () => [],
    addEventListener: (ev, fn) => { listeners[ev] = listeners[ev] || []; listeners[ev].push(fn); }
  },
  window: {
    innerWidth: 1280, innerHeight: 800,
    location: { protocol: 'http:', host: '127.0.0.1:8790', hash: '' },
    visualViewport: { height: 800, addEventListener() {} },
    addEventListener() {}
  }
};

vm.createContext(ctx);
for (const scriptPath of scriptFiles) {
  vm.runInContext(fs.readFileSync(scriptPath, 'utf8'), ctx, { filename: scriptPath });
}

async function flush(ticks = 12) {
  for (let i = 0; i < ticks; i++) {
    await new Promise(r => setImmediate(r));
  }
}

(async () => {
  await flush(12);
  const AceLab = ctx.window.AceLab;
  const clickHandlers = listeners.click || [];
  const inputHandlers = listeners.input || [];
  const changeHandlers = listeners.change || [];
  const clickAction = (dataset) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-action]' ? { dataset } : null }
  }));
  const setField = (id, val, evType = 'input') => {
    const node = getEl(id);
    node.value = val;
    const list = evType === 'change' ? changeHandlers : inputHandlers;
    list.forEach(fn => fn({ target: node }));
  };
  const setChatInput = (val) => {
    const inp = getEl('chat-in');
    inp.value = val;
    inp.dispatch('input');
  };
  const assertNoNativeSelect = (html, label) => {
    assert(!/<select\b/i.test(String(html || '')), label + ': Flow Composer HTML must contain ZERO native <select> elements');
  };
  const pickFlowOption = (pickerKind, nodeIdx, value) => {
    const idxStr = nodeIdx === '' || nodeIdx === null || nodeIdx === undefined ? '' : String(nodeIdx);
    clickAction({ action: 'flow-builder-open-picker', pickerKind, nodeIdx: idxStr });
    const pop = getEl('popover-host');
    assert.strictEqual(pop.hidden, false, 'flow-builder-open-picker (' + pickerKind + ') reveals #popover-host');
    assert.strictEqual(pop.getAttribute('role'), 'listbox', 'flow-builder-open-picker sets role=listbox');
    assert.strictEqual(pop.style.zIndex, '75', 'flow-builder-open-picker raises #popover-host z-index above modal');
    assert(pop.innerHTML.includes('data-action="flow-builder-pick-option"') && pop.innerHTML.includes('data-value="' + value + '"'), 'picker popover lists option data-value="' + value + '" for ' + pickerKind);
    clickAction({ action: 'flow-builder-pick-option', pickerKind, nodeIdx: idxStr, value });
    assert.strictEqual(pop.hidden, true, 'flow-builder-pick-option closes #popover-host');
    assert.strictEqual(pop.style.zIndex, '', 'flow-builder-pick-option resets #popover-host z-index');
  };

  // =========================================================================
  // 1. Opening in create mode from Flow view does NOT clobber #chat-in
  //    + [P0-3] Chat Lazy Draft / parallel / exec presets do NOT wipe #chat-in
  // =========================================================================
  setChatInput('Unsent chat draft text');
  AceLab.switchView('flow');
  await flush(8);
  clickAction({ action: 'open-flow-create' });
  await flush(8);
  assert.strictEqual(AceLab.state.modalKind, 'flow-create', 'open-flow-create opens flow-create modal');
  assert.strictEqual(getEl('modal-backdrop').classList.contains('open'), true, 'modal backdrop opened');
  assert.strictEqual(modalBox.classList.contains('wide'), true, 'flow-create modal uses wide box');
  assertNoNativeSelect(modalBox.innerHTML, 'Flow-view create modal');
  assert(modalBox.innerHTML.includes('class="flow-builder-list"'), 'P0-1 composer emits .flow-builder-list');
  assert(modalBox.innerHTML.includes('class="flow-builder-row flow-builder-card-meta"'), 'P0-1 composer emits .flow-builder-row.flow-builder-card-meta');
  assert(modalBox.innerHTML.includes('class="flow-builder-card kind-agent"'), 'P0-1 composer emits .flow-builder-card.kind-agent');
  assert(modalBox.innerHTML.includes('data-action="flow-builder-open-picker"'), 'composer renders custom borderless popover picker buttons');
  assert.strictEqual(getEl('chat-in').value, 'Unsent chat draft text', 'opening create modal from Flow view does NOT clobber #chat-in');
  assert.strictEqual(getEl('flow-create-prompt').value, '', 'create modal from Flow view does NOT pull #chat-in text');
  assert(modalBox.innerHTML.includes('Standalone Flow run'), 'Flow-view create modal shows standalone context note');
  const initPayload = JSON.parse(getEl('flow-create-json').value);
  assert.strictEqual(initPayload.origin_session_id, null, 'Flow-view create modal sets origin_session_id=null');
  assert.strictEqual(initPayload.start, true, 'Flow-view create modal sets start=true');

  // Submitting standalone flow from Flow view still leaves #chat-in completely untouched!
  setField('flow-create-title', 'Standalone Run');
  setField('flow-create-prompt', 'Run standalone task');
  const postsBeforeStandalone = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows').length;
  clickAction({ action: 'submit-flow-create' });
  await flush(12);
  const standalonePosts = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows');
  assert.strictEqual(standalonePosts.length, postsBeforeStandalone + 1, 'standalone flow submit posts once to /api/v1/flows');
  assert.strictEqual(JSON.parse(standalonePosts[standalonePosts.length - 1].body).origin_session_id, null, 'standalone flow POST has origin_session_id=null');
  assert.strictEqual(getEl('chat-in').value, 'Unsent chat draft text', 'submitting Flow-view create modal does NOT clobber #chat-in');

  // Contrast check: opening from Chat view DOES link origin_session_id and prefill prompt from #chat-in.
  AceLab.switchView('chat');
  await flush(6);
  clickAction({ action: 'open-flow-create' });
  await flush(8);
  assert.strictEqual(getEl('flow-create-prompt').value, 'Unsent chat draft text', 'opening from Chat view seeds prompt from #chat-in');
  assert.strictEqual(JSON.parse(getEl('flow-create-json').value).origin_session_id, 's-chat-1', 'opening from Chat view links origin_session_id');
  clickAction({ action: 'close-modal' });
  assert.strictEqual(getEl('chat-in').value, 'Unsent chat draft text', 'closing modal preserves #chat-in');

  // [P0-3a] Submitting Flow Composer from Chat view with an unsent Lazy Draft (!state.currentSessionId && state.draft)
  // MUST NOT wipe #chat-in!
  AceLab.switchView('chat');
  clickAction({ action: 'start-draft', projectId: 'proj-a' });
  await flush(6);
  assert.strictEqual(AceLab.state.currentSessionId, null, 'P0-3a precondition: Lazy Draft has null currentSessionId');
  assert(Boolean(AceLab.state.draft), 'P0-3a precondition: state.draft is active');
  setChatInput('Unsent lazy draft text');
  clickAction({ action: 'open-flow-create' });
  await flush(8);
  assert.strictEqual(AceLab.state.flowBuilder.consumedChatPrompt, false, 'P0-3a Lazy Draft sets consumedChatPrompt=false');
  assert.strictEqual(JSON.parse(getEl('flow-create-json').value).origin_session_id, null, 'P0-3a Lazy Draft sets origin_session_id=null');
  const postsBeforeLazyDraft = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows').length;
  clickAction({ action: 'submit-flow-create' });
  await flush(12);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows').length, postsBeforeLazyDraft + 1, 'P0-3a Lazy Draft flow submit posts once');
  assert.strictEqual(getEl('chat-in').value, 'Unsent lazy draft text', 'P0-3a submitting Flow Composer from unsent Lazy Draft does NOT wipe #chat-in');

  // [P0-3b] Submitting Flow Composer from materialized Chat view after switching to 'parallel' preset MUST NOT wipe #chat-in!
  await AceLab.selectSession('s-chat-1');
  AceLab.switchView('chat');
  await flush(6);
  setChatInput('Keep me across parallel preset');
  clickAction({ action: 'open-flow-create' });
  await flush(8);
  assert.strictEqual(AceLab.state.flowBuilder.consumedChatPrompt, true, 'P0-3b precondition: single preset starts with consumedChatPrompt=true');
  clickAction({ action: 'flow-builder-preset', preset: 'parallel' });
  assert.strictEqual(AceLab.state.flowBuilder.consumedChatPrompt, false, 'P0-3b switching to parallel preset clears consumedChatPrompt');
  setField('flow-create-prompt', 'Parallel task A');
  setField('flow-builder-prompt-1', 'Parallel task B');
  const postsBeforeChatParallel = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows').length;
  clickAction({ action: 'submit-flow-create' });
  await flush(12);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows').length, postsBeforeChatParallel + 1, 'P0-3b parallel preset flow submit posts once');
  assert.strictEqual(getEl('chat-in').value, 'Keep me across parallel preset', 'P0-3b submitting after switching to parallel preset does NOT wipe #chat-in');

  // [P0-3c] Submitting Flow Composer from materialized Chat view after switching to 'exec' preset MUST NOT wipe #chat-in!
  await AceLab.selectSession('s-chat-1');
  AceLab.switchView('chat');
  await flush(6);
  setChatInput('Keep me across exec-only preset');
  clickAction({ action: 'open-flow-create' });
  await flush(8);
  assert.strictEqual(AceLab.state.flowBuilder.consumedChatPrompt, true, 'P0-3c precondition: single preset starts with consumedChatPrompt=true');
  clickAction({ action: 'flow-builder-preset', preset: 'exec' });
  assert.strictEqual(AceLab.state.flowBuilder.consumedChatPrompt, false, 'P0-3c switching to exec preset clears consumedChatPrompt');
  setField('flow-create-prompt', 'go test -race ./...');
  const postsBeforeChatExec = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows').length;
  clickAction({ action: 'submit-flow-create' });
  await flush(12);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows').length, postsBeforeChatExec + 1, 'P0-3c exec preset flow submit posts once');
  assert.strictEqual(getEl('chat-in').value, 'Keep me across exec-only preset', 'P0-3c submitting after switching to exec preset does NOT wipe #chat-in');

  // Positive contrast for P0-3: submitting single preset from materialized Chat view DOES consume & clear #chat-in.
  await AceLab.selectSession('s-chat-1');
  AceLab.switchView('chat');
  await flush(6);
  setChatInput('Consumed single chat prompt');
  clickAction({ action: 'open-flow-create' });
  await flush(8);
  assert.strictEqual(AceLab.state.flowBuilder.consumedChatPrompt, true, 'P0-3 contrast: single preset on materialized chat marks consumedChatPrompt=true');
  clickAction({ action: 'submit-flow-create' });
  await flush(12);
  assert.strictEqual(getEl('chat-in').value, '', 'P0-3 contrast: consumed single-preset prompt is cleared from #chat-in');

  // =========================================================================
  // 2. Presets: Parallel Tasks (x2), Implement + Verify, Exec Only + [P0-1]
  // =========================================================================
  AceLab.switchView('flow');
  await flush(6);
  clickAction({ action: 'open-flow-create' });
  await flush(8);
  assertNoNativeSelect(modalBox.innerHTML, 'single preset modal');
  assert(modalBox.innerHTML.includes('Parallel Tasks (×2)') && modalBox.innerHTML.includes('Implement + Verify'), 'create modal renders preset buttons');

  // Preset: Parallel Tasks (×2)
  clickAction({ action: 'flow-builder-preset', preset: 'parallel' });
  assertNoNativeSelect(modalBox.innerHTML, 'parallel preset modal');
  assert.strictEqual(AceLab.state.flowBuilder.nodes.length, 2, 'Parallel Tasks preset creates 2 nodes');
  assert.strictEqual(AceLab.state.flowBuilder.nodes[0].kind, 'agent', 'parallel node 0 is agent');
  assert.strictEqual(AceLab.state.flowBuilder.nodes[1].kind, 'agent', 'parallel node 1 is agent');
  assert.strictEqual(AceLab.state.flowBuilder.nodes[0].title, 'Task A', 'parallel node 0 title is Task A');
  assert.strictEqual(AceLab.state.flowBuilder.nodes[1].title, 'Task B', 'parallel node 1 title is Task B');
  assert.deepStrictEqual(Array.from(AceLab.state.flowBuilder.nodes[0].depends_on), [], 'parallel node 0 has 0 deps');
  assert.deepStrictEqual(Array.from(AceLab.state.flowBuilder.nodes[1].depends_on), [], 'parallel node 1 has 0 deps');
  assert(modalBox.innerHTML.includes('data-preset="parallel" aria-pressed="true"'), 'parallel preset button marked aria-pressed=true');
  const parJSON = JSON.parse(getEl('flow-create-json').value);
  assert.strictEqual(parJSON.nodes.length, 2, 'parallel preset synced 2 nodes to JSON');

  // Preset: Implement + Verify
  clickAction({ action: 'flow-builder-preset', preset: 'impl-verify' });
  const ivHTML = modalBox.innerHTML;
  assertNoNativeSelect(ivHTML, 'impl-verify preset modal');
  assert(ivHTML.includes('class="flow-builder-list"'), 'P0-1 impl-verify emits .flow-builder-list');
  assert(ivHTML.includes('class="flow-builder-card kind-exec"'), 'P0-1 impl-verify emits .flow-builder-card.kind-exec');
  assert(ivHTML.includes('class="flow-builder-row flow-builder-card-meta"'), 'P0-1 impl-verify emits .flow-builder-row.flow-builder-card-meta');
  assert.strictEqual(AceLab.state.flowBuilder.nodes.length, 2, 'Implement + Verify preset creates 2 nodes');
  assert.strictEqual(AceLab.state.flowBuilder.nodes[0].kind, 'agent', 'impl-verify node 0 is agent');
  assert.strictEqual(AceLab.state.flowBuilder.nodes[1].kind, 'exec', 'impl-verify node 1 is exec');
  assert.deepStrictEqual(Array.from(AceLab.state.flowBuilder.nodes[1].depends_on), [AceLab.state.flowBuilder.nodes[0].id], 'Verify node depends on Implement node');
  assert(ivHTML.includes('Wave 1') && ivHTML.includes('Wave 2'), 'impl-verify displays Wave 1 and Wave 2 badges');
  assert(ivHTML.includes('id="flow-builder-lock-1"') && ivHTML.includes('id="flow-builder-backend-1"') && ivHTML.includes('data-action="flow-builder-open-picker"'), 'exec node renders custom borderless lock_class and backend picker buttons');
  const ivJSON = JSON.parse(getEl('flow-create-json').value);
  assert.deepStrictEqual(ivJSON.nodes[1].depends_on, [ivJSON.nodes[0].id], 'impl-verify JSON preserves dependency');
  assert.strictEqual(ivJSON.nodes[1].lock_class, 'light', 'impl-verify JSON sets default lock_class=light');
  assert.strictEqual(ivJSON.nodes[1].backend, 'default', 'impl-verify JSON sets default backend=default');

  // =========================================================================
  // 2b. [P0-2] Editing #flow-builder-id-0 (input + change) updates sibling dep
  //     buttons IN-PLACE without replacing #modal-box DOM, so add-node & submit
  //     clicks immediately afterward work without being swallowed!
  // =========================================================================
  setField('flow-create-title', 'InPlace ID Edit Flow');
  setField('flow-create-prompt', 'Implement feature');
  setField('flow-builder-prompt-1', 'go test -race ./...');
  const origImplId = AceLab.state.flowBuilder.nodes[0].id;
  const writesBeforeIdEdit = modalBoxInnerHTMLWrites;
  const cardsBefore = modalBox.querySelectorAll('.flow-builder-card');
  assert.strictEqual(cardsBefore.length, 2, 'P0-2 precondition: 2 rendered builder cards parsed');
  const card0Ref = cardsBefore[0];
  const card1Ref = cardsBefore[1];
  const depBtnRef = card1Ref.querySelectorAll('.flow-dep-toggle')[0];
  const depLabelRef = depBtnRef.querySelector('[data-dep-label]');
  assert.strictEqual(depBtnRef.dataset.depId, origImplId, 'P0-2 precondition: sibling dep button points to original node 0 ID');
  assert.strictEqual(depLabelRef.textContent, 'Implement (' + origImplId + ')', 'P0-2 precondition: sibling dep label matches original ID');

  setField('flow-builder-id-0', '', 'input');
  setField('flow-builder-id-0', 'impl-v2', 'input');
  setField('flow-builder-id-0', 'impl-v2', 'change');

  assert.strictEqual(modalBoxInnerHTMLWrites, writesBeforeIdEdit, 'P0-2 editing #flow-builder-id-0 (input + change) MUST perform ZERO #modal-box.innerHTML replacements');
  assert.strictEqual(modalBox.querySelectorAll('.flow-builder-card')[0], card0Ref, 'P0-2 card 0 DOM identity preserved');
  assert.strictEqual(modalBox.querySelectorAll('.flow-builder-card')[1].querySelectorAll('.flow-dep-toggle')[0], depBtnRef, 'P0-2 sibling dep button DOM identity preserved');
  assert.strictEqual(card0Ref.dataset.nodeId, 'impl-v2', 'P0-2 card 0 dataset.nodeId updated in-place');
  assert.strictEqual(card0Ref.getAttribute('data-node-id'), 'impl-v2', 'P0-2 card 0 data-node-id attribute updated in-place');
  assert.strictEqual(depBtnRef.dataset.depId, 'impl-v2', 'P0-2 sibling dep button dataset.depId updated in-place');
  assert.strictEqual(depBtnRef.getAttribute('data-dep-id'), 'impl-v2', 'P0-2 sibling dep button data-dep-id attribute updated in-place');
  assert.strictEqual(depLabelRef.dataset.depLabel, 'impl-v2', 'P0-2 sibling dep label dataset.depLabel updated in-place');
  assert.strictEqual(depLabelRef.textContent, 'Implement (impl-v2)', 'P0-2 sibling dep label text updated in-place');
  assert.strictEqual(AceLab.state.flowBuilder.nodes[0].id, 'impl-v2', 'P0-2 node 0 model ID updated');
  assert.deepStrictEqual(Array.from(AceLab.state.flowBuilder.nodes[1].depends_on), ['impl-v2'], 'P0-2 sibling depends_on rewritten to impl-v2');
  assert.deepStrictEqual(JSON.parse(getEl('flow-create-json').value).nodes[1].depends_on, ['impl-v2'], 'P0-2 synced JSON reflects rewritten dependency');

  clickAction({ action: 'flow-builder-add-node' });
  assert.strictEqual(AceLab.state.flowBuilder.nodes.length, 3, 'P0-2 click on Add Node after #flow-builder-id-0 edit succeeds');
  clickAction({ action: 'flow-builder-remove-node', nodeIndex: '2' });
  assert.strictEqual(AceLab.state.flowBuilder.nodes.length, 2, 'P0-2 removed extra node cleanly');

  const writesBeforeSubmitEdit = modalBoxInnerHTMLWrites;
  const postsBeforeInPlaceSubmit = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows').length;
  setField('flow-builder-id-0', 'impl-final', 'input');
  setField('flow-builder-id-0', 'impl-final', 'change');
  assert.strictEqual(modalBoxInnerHTMLWrites, writesBeforeSubmitEdit, 'P0-2 second ID edit still performs 0 #modal-box.innerHTML writes');
  clickAction({ action: 'submit-flow-create' });
  await flush(12);
  const inPlacePosts = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows');
  assert.strictEqual(inPlacePosts.length, postsBeforeInPlaceSubmit + 1, 'P0-2 click on Submit immediately after #flow-builder-id-0 edit is NOT swallowed');
  const inPlaceSubmitted = JSON.parse(inPlacePosts[inPlacePosts.length - 1].body);
  assert.strictEqual(inPlaceSubmitted.nodes[0].id, 'impl-final', 'P0-2 submitted renamed node 0 ID');
  assert.deepStrictEqual(inPlaceSubmitted.nodes[1].depends_on, ['impl-final'], 'P0-2 submitted rewritten dependency on impl-final');

  AceLab.switchView('flow');
  await flush(6);
  clickAction({ action: 'open-flow-create' });
  await flush(8);

  // Preset: Exec Only
  clickAction({ action: 'flow-builder-preset', preset: 'exec' });
  assertNoNativeSelect(modalBox.innerHTML, 'exec-only preset modal');
  assert(modalBox.innerHTML.includes('class="flow-builder-card kind-exec"'), 'P0-1 exec-only emits .flow-builder-card.kind-exec');
  assert.strictEqual(AceLab.state.flowBuilder.nodes.length, 1, 'Exec Only preset creates 1 node');
  assert.strictEqual(AceLab.state.flowBuilder.nodes[0].kind, 'exec', 'Exec Only node kind is exec');

  // =========================================================================
  // 3. Custom Borderless Popover Pickers (primary-project, project, lock,
  //    backend, kind) + agent / exec / select nodes + [P0-1]
  // =========================================================================
  clickAction({ action: 'flow-builder-preset', preset: 'parallel' });
  setField('flow-create-title', 'Multi-Kind DAG');
  pickFlowOption('primary-project', '', 'proj-b');
  assert.strictEqual(AceLab.state.flowBuilder.primaryProjectId, 'proj-b', 'primary-project picker sets primaryProjectId=proj-b');
  assert.strictEqual(getEl('flow-create-project').value, 'proj-b', 'primary-project picker updates #flow-create-project.value');
  assert(getEl('flow-create-project').innerHTML.includes('BET') && getEl('flow-create-project').innerHTML.includes('beta'), 'primary-project picker updates button monogram & label');
  assert.strictEqual(AceLab.state.flowBuilder.nodes[0].project_id, 'proj-b', 'primary-project picker propagates to matching node 0');
  assert.strictEqual(AceLab.state.flowBuilder.nodes[1].project_id, 'proj-b', 'primary-project picker propagates to matching node 1');

  pickFlowOption('project', 1, 'proj-a');
  assert.strictEqual(AceLab.state.flowBuilder.primaryProjectId, 'proj-b', 'per-node project picker preserves primaryProjectId');
  assert.strictEqual(AceLab.state.flowBuilder.nodes[0].project_id, 'proj-b', 'per-node project picker preserves sibling node 0 project');
  assert.strictEqual(AceLab.state.flowBuilder.nodes[1].project_id, 'proj-a', 'per-node project picker updates node 1 project_id=proj-a');
  assert(getEl('flow-builder-project-1').innerHTML.includes('ALP') && getEl('flow-builder-project-1').innerHTML.includes('alpha'), 'per-node project picker updates button DOM');

  setField('flow-builder-id-0', 'cand-a', 'change');
  setField('flow-builder-id-1', 'cand-b', 'change');
  setField('flow-create-prompt', 'Build variant A');
  setField('flow-builder-prompt-1', 'Build variant B');

  // Add an exec node and configure heavy + offload via custom borderless popover pickers.
  clickAction({ action: 'flow-builder-add-node', kind: 'exec' });
  assert.strictEqual(AceLab.state.flowBuilder.nodes.length, 3, 'added 3rd node (exec)');
  setField('flow-builder-id-2', 'verify-cmd', 'change');
  pickFlowOption('lock', 2, 'heavy');
  assert.strictEqual(getEl('flow-builder-lock-2').value, 'heavy', 'lock picker updates #flow-builder-lock-2.value');
  assert(getEl('flow-builder-lock-2').innerHTML.includes('lock: heavy'), 'lock picker updates button label');
  pickFlowOption('backend', 2, 'offload');
  assert.strictEqual(getEl('flow-builder-backend-2').value, 'offload', 'backend picker updates #flow-builder-backend-2.value');
  assert(getEl('flow-builder-backend-2').innerHTML.includes('backend: offload'), 'backend picker updates button label');
  setField('flow-builder-prompt-2', 'go test -race ./...');

  // Add a 4th node as agent then switch its kind to select via custom borderless kind picker.
  clickAction({ action: 'flow-builder-add-node' });
  assert.strictEqual(AceLab.state.flowBuilder.nodes.length, 4, 'added 4th node');
  setField('flow-builder-id-3', 'pick-best', 'change');
  pickFlowOption('kind', 3, 'select');
  setField('flow-builder-prompt-3', 'Choose winning candidate');
  assert.strictEqual(AceLab.state.flowBuilder.nodes[3].kind, 'select', 'node 3 kind switched to select via custom popover picker');
  const multiHTML = modalBox.innerHTML;
  assertNoNativeSelect(multiHTML, 'multi-kind composer modal');
  assert(multiHTML.includes('class="flow-builder-list"'), 'P0-1 multi-kind emits .flow-builder-list');
  assert(multiHTML.includes('class="flow-builder-card kind-exec"'), 'P0-1 multi-kind emits .flow-builder-card.kind-exec');
  assert(multiHTML.includes('class="flow-builder-card kind-select"'), 'P0-1 multi-kind emits .flow-builder-card.kind-select');
  assert(multiHTML.includes('class="flow-builder-row flow-builder-card-meta"'), 'P0-1 multi-kind emits .flow-builder-row.flow-builder-card-meta');
  assert(multiHTML.includes('Selection Criteria / Rubric'), 'select node renders Selection Criteria / Rubric label');

  const multiJSON = JSON.parse(getEl('flow-create-json').value);
  assert.strictEqual(multiJSON.primary_project_id, 'proj-b', 'Visual -> JSON reflects primary_project_id=proj-b');
  assert.strictEqual(multiJSON.nodes[1].project_id, 'proj-a', 'Visual -> JSON reflects per-node project_id=proj-a');
  assert.deepStrictEqual(multiJSON.nodes.map(n => [n.id, n.kind]), [
    ['cand-a', 'agent'],
    ['cand-b', 'agent'],
    ['verify-cmd', 'exec'],
    ['pick-best', 'select']
  ], 'Visual -> JSON reflects all agent/exec/select nodes');
  assert.strictEqual(multiJSON.nodes[2].lock_class, 'heavy', 'exec node lock_class=heavy synced to JSON');
  assert.strictEqual(multiJSON.nodes[2].backend, 'offload', 'exec node backend=offload synced to JSON');
  // =========================================================================
  // 4. Validation: select < 2 upstreams & Cycles (with 0-POST negative proofs)
  // =========================================================================
  const postsBeforeValidation = calls.filter(c => c.method === 'POST' && c.url.startsWith('/api/v1/flows')).length;

  // select node with 0 upstreams -> error displayed & 0 POSTs on submit.
  assert(getEl('flow-create-error').textContent.includes('requires at least 2 upstream dependencies (got 0)'), 'select with 0 deps shows exact validation error');
  clickAction({ action: 'submit-flow-create' });
  await flush(6);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.startsWith('/api/v1/flows')).length, postsBeforeValidation, 'select with 0 deps dispatches 0 POSTs');

  // Wire 1 upstream (cand-a) -> still fails with (got 1) & 0 POSTs.
  clickAction({ action: 'flow-builder-toggle-dep', nodeIndex: '3', depId: 'cand-a' });
  assert(getEl('flow-create-error').textContent.includes('requires at least 2 upstream dependencies (got 1)'), 'select with 1 dep shows (got 1) error');
  clickAction({ action: 'submit-flow-create' });
  await flush(6);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.startsWith('/api/v1/flows')).length, postsBeforeValidation, 'select with 1 dep dispatches 0 POSTs');

  // Wire 2nd upstream (cand-b) -> valid! Error cleared!
  clickAction({ action: 'flow-builder-toggle-dep', nodeIndex: '3', depId: 'cand-b' });
  assert.strictEqual(getEl('flow-create-error').textContent, '', 'select with 2 upstreams clears validation error');

  // Introduce 2-node cycle cand-a <-> cand-b -> Cycle detected & 0 POSTs.
  clickAction({ action: 'flow-builder-toggle-dep', nodeIndex: '0', depId: 'cand-b' });
  clickAction({ action: 'flow-builder-toggle-dep', nodeIndex: '1', depId: 'cand-a' });
  assert(getEl('flow-create-error').textContent.includes('Cycle detected in DAG dependencies'), '2-node cycle displays Cycle detected error');
  clickAction({ action: 'submit-flow-create' });
  await flush(6);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.startsWith('/api/v1/flows')).length, postsBeforeValidation, 'cyclic DAG dispatches 0 POSTs');

  // Direct validateFlowBuilderDAG checks: self-loop, 3-node cycle, duplicate ID, select boundary.
  const selfLoopCheck = AceLab.validateFlowBuilderDAG([{ id: 'a', kind: 'agent', title: 'A', prompt_spec: 'p', depends_on: ['a'] }]);
  assert.strictEqual(selfLoopCheck.ok, false, 'self-loop rejected');
  assert(selfLoopCheck.errors.some(e => e.includes('Cycle detected')), 'self-loop reports Cycle detected');
  const triCycleCheck = AceLab.validateFlowBuilderDAG([
    { id: 'a', kind: 'agent', title: 'A', prompt_spec: 'p', depends_on: ['c'] },
    { id: 'b', kind: 'agent', title: 'B', prompt_spec: 'p', depends_on: ['a'] },
    { id: 'c', kind: 'agent', title: 'C', prompt_spec: 'p', depends_on: ['b'] }
  ]);
  assert.strictEqual(triCycleCheck.ok, false, '3-node cycle rejected');
  assert(triCycleCheck.errors.some(e => e.includes('Cycle detected')), '3-node cycle reports Cycle detected');
  const validSelectCheck = AceLab.validateFlowBuilderDAG([
    { id: 'a', kind: 'agent', title: 'A', prompt_spec: 'p' },
    { id: 'b', kind: 'agent', title: 'B', prompt_spec: 'p' },
    { id: 's', kind: 'select', title: 'S', prompt_spec: 'pick', depends_on: ['a', 'b'] }
  ]);
  assert.strictEqual(validSelectCheck.ok, true, 'valid 2-upstream select passes');
  assert.strictEqual(validSelectCheck.waves.s, 2, 'select node wave computed as 2');

  // Break cycle and remove verify-cmd node cleanly.
  clickAction({ action: 'flow-builder-toggle-dep', nodeIndex: '0', depId: 'cand-b' });
  clickAction({ action: 'flow-builder-toggle-dep', nodeIndex: '1', depId: 'cand-a' });
  clickAction({ action: 'flow-builder-remove-node', nodeIndex: '2' });
  assert.strictEqual(AceLab.state.flowBuilder.nodes.length, 3, 'removed verify-cmd leaving 3 valid nodes');
  assert.strictEqual(getEl('flow-create-error').textContent, '', 'acyclic 3-node DAG has empty error');

  // =========================================================================
  // 5. Visual <-> Advanced JSON Sync, Override, Validation, Reset & Custom Submit
  // =========================================================================
  setField('flow-create-title', 'Visual Sync Title');
  const syncedObj = JSON.parse(getEl('flow-create-json').value);
  assert.strictEqual(syncedObj.title, 'Visual Sync Title', 'Visual title edit auto-syncs to #flow-create-json');
  assert.deepStrictEqual(syncedObj.nodes.map(n => n.id), ['cand-a', 'cand-b', 'pick-best'], 'Visual nodes synced to #flow-create-json');
  assert.deepStrictEqual(syncedObj.nodes[2].depends_on, ['cand-a', 'cand-b'], 'Visual deps synced to #flow-create-json');

  // Manual invalid JSON activates JSON Override Active and blocks submit (0 POSTs).
  setField('flow-create-json', '{invalid json');
  assert.strictEqual(AceLab.state.flowBuilder.jsonOverride, true, 'editing #flow-create-json enables jsonOverride');
  assert(getEl('modal-box').innerHTML.includes('JSON Override Active') && getEl('modal-box').innerHTML.includes('flow-builder-reset-json-btn'), 'JSON Override Active banner & Reset to Visual button shown');
  assert(getEl('flow-create-error').textContent.startsWith('Invalid JSON:'), 'invalid JSON shows parse error');
  clickAction({ action: 'submit-flow-create' });
  await flush(6);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.startsWith('/api/v1/flows')).length, postsBeforeValidation, 'invalid JSON override dispatches 0 POSTs');

  // Structural cycle inside JSON override also blocks submit (0 POSTs).
  setField('flow-create-json', JSON.stringify({
    title: 'Bad Cycle JSON',
    nodes: [
      { id: 'x', kind: 'agent', title: 'X', prompt_spec: 'p', depends_on: ['y'] },
      { id: 'y', kind: 'agent', title: 'Y', prompt_spec: 'p', depends_on: ['x'] }
    ]
  }));
  assert(getEl('flow-create-error').textContent.includes('Cycle detected'), 'JSON override validates structural cycles');
  clickAction({ action: 'submit-flow-create' });
  await flush(6);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.startsWith('/api/v1/flows')).length, postsBeforeValidation, 'cyclic JSON override dispatches 0 POSTs');

  // [P1-8] Advanced JSON Override rejects empty title (in create mode) and empty node prompt_spec
  // (unless exec with non-empty argv or select).
  setField('flow-create-json', JSON.stringify({
    title: '   ',
    nodes: [{ id: 'j1', kind: 'agent', title: 'J1', prompt_spec: 'Do work' }]
  }));
  clickAction({ action: 'submit-flow-create' });
  await flush(6);
  assert.strictEqual(getEl('flow-create-error').textContent, 'Flow title is required.', 'P1-8 JSON override rejects empty title in create mode');
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.startsWith('/api/v1/flows')).length, postsBeforeValidation, 'P1-8 empty title JSON override dispatches 0 POSTs');

  setField('flow-create-json', JSON.stringify({
    title: 'Missing Agent Prompt',
    nodes: [{ id: 'j1', kind: 'agent', title: 'J1', prompt_spec: '   ' }]
  }));
  clickAction({ action: 'submit-flow-create' });
  await flush(6);
  assert.strictEqual(getEl('flow-create-error').textContent, 'Node "j1" requires a prompt.', 'P1-8 JSON override rejects empty agent prompt_spec');
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.startsWith('/api/v1/flows')).length, postsBeforeValidation, 'P1-8 empty agent prompt JSON override dispatches 0 POSTs');

  setField('flow-create-json', JSON.stringify({
    title: 'Missing Exec Command',
    nodes: [{ id: 'j-exec-bad', kind: 'exec', title: 'BadExec', prompt_spec: '', argv: ['   '] }]
  }));
  clickAction({ action: 'submit-flow-create' });
  await flush(6);
  assert.strictEqual(getEl('flow-create-error').textContent, 'Node "j-exec-bad" requires a command.', 'P1-8 JSON override rejects exec node with empty prompt_spec and blank argv');
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.startsWith('/api/v1/flows')).length, postsBeforeValidation, 'P1-8 blank exec argv JSON override dispatches 0 POSTs');

  // Reset to Visual clears jsonOverride and restores visual JSON payload.
  clickAction({ action: 'flow-builder-reset-json' });
  assert.strictEqual(AceLab.state.flowBuilder.jsonOverride, false, 'Reset to Visual clears jsonOverride');
  assert.strictEqual(getEl('flow-create-error').textContent, '', 'Reset to Visual clears error');
  assert.strictEqual(JSON.parse(getEl('flow-create-json').value).title, 'Visual Sync Title', 'Reset to Visual restores Visual payload into #flow-create-json');

  // [P1-8] Allowed JSON override exception #1: exec with empty prompt_spec and non-empty argv succeeds!
  const postsBeforeP18Allow = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows').length;
  setField('flow-create-json', JSON.stringify({
    title: 'Exec Argv Override',
    nodes: [{ id: 'j-argv', kind: 'exec', title: 'Run Argv', prompt_spec: '', argv: ['go', 'test', './...'] }]
  }));
  clickAction({ action: 'submit-flow-create' });
  await flush(12);
  let flowCreatePosts = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows');
  assert.strictEqual(flowCreatePosts.length, postsBeforeP18Allow + 1, 'P1-8 exec with non-empty argv and empty prompt_spec submits 1 POST');
  assert.deepStrictEqual(JSON.parse(flowCreatePosts[flowCreatePosts.length - 1].body).nodes[0].argv, ['go', 'test', './...'], 'P1-8 submitted exec argv intact');

  // [P1-8] Allowed JSON override exception #2: select node with empty prompt_spec (non-empty title + >= 2 deps) succeeds!
  AceLab.switchView('flow');
  await flush(4);
  clickAction({ action: 'open-flow-create' });
  await flush(8);
  setField('flow-create-json', JSON.stringify({
    title: 'Select Empty Prompt Override',
    nodes: [
      { id: 'sa', kind: 'agent', title: 'A', prompt_spec: 'Build A' },
      { id: 'sb', kind: 'agent', title: 'B', prompt_spec: 'Build B' },
      { id: 'ss', kind: 'select', title: 'Pick', prompt_spec: '', depends_on: ['sa', 'sb'] }
    ]
  }));
  clickAction({ action: 'submit-flow-create' });
  await flush(12);
  flowCreatePosts = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows');
  assert.strictEqual(flowCreatePosts.length, postsBeforeP18Allow + 2, 'P1-8 select with empty prompt_spec submits 1 POST');
  assert.strictEqual(JSON.parse(flowCreatePosts[flowCreatePosts.length - 1].body).nodes[2].kind, 'select', 'P1-8 submitted select node intact');

  // Valid custom JSON override submits exact payload to POST /api/v1/flows (auto-defaulting start: true).
  AceLab.switchView('flow');
  await flush(4);
  clickAction({ action: 'open-flow-create' });
  await flush(8);
  const customJSONPayload = {
    title: 'Custom JSON Multi-Wave',
    nodes: [
      { id: 'j1', kind: 'agent', title: 'J1', prompt_spec: 'Design' },
      { id: 'j2', kind: 'exec', title: 'J2', prompt_spec: 'go test ./...', depends_on: ['j1'] }
    ]
  };
  setField('flow-create-json', JSON.stringify(customJSONPayload));
  assert.strictEqual(getEl('flow-create-error').textContent, '', 'valid custom JSON has zero errors');
  clickAction({ action: 'submit-flow-create' });
  await flush(12);
  flowCreatePosts = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows');
  assert.strictEqual(flowCreatePosts.length, postsBeforeP18Allow + 3, 'valid JSON override dispatches 1 POST /api/v1/flows');
  const submittedCustom = JSON.parse(flowCreatePosts[flowCreatePosts.length - 1].body);
  assert.strictEqual(submittedCustom.title, 'Custom JSON Multi-Wave', 'custom JSON title submitted');
  assert.strictEqual(submittedCustom.start, true, 'omitted start defaults to true on JSON submit');
  assert.deepStrictEqual(submittedCustom.nodes.map(n => n.id), ['j1', 'j2'], 'custom JSON nodes submitted intact');

  // =========================================================================
  // 6. add-nodes Mode -> POST /api/v1/flows/{run_id}/nodes + Cancelled Guard
  // =========================================================================
  const addPostsBefore = calls.filter(c => c.method === 'POST' && c.url.endsWith('/nodes')).length;

  // Cancelled run guard (S3/S9): open-flow-add-node refuses cancelled run; direct openModal blocks submit with 0 POSTs.
  clickAction({ action: 'open-flow-add-node', runId: 'f-canc', parentNodeId: 'c1' });
  await flush(6);
  assert.strictEqual(AceLab.state.modalKind, null, 'open-flow-add-node refuses to open modal for cancelled run');
  await AceLab.openModal('flow-create', { mode: 'add-nodes', runId: 'f-canc', parentNodeId: 'c1', sourceView: 'flow' });
  assertNoNativeSelect(modalBox.innerHTML, 'cancelled add-nodes modal');
  assert(modalBox.innerHTML.includes('cancelled'), 'direct add-nodes modal on cancelled run displays warning');
  assert(getEl('flow-create-error').textContent.includes('Cannot add nodes to a cancelled flow run'), 'cancelled run sets error message');
  clickAction({ action: 'submit-flow-create' });
  await flush(6);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.endsWith('/nodes')).length, addPostsBefore, 'cancelled run add-nodes submit dispatches 0 POSTs');
  clickAction({ action: 'close-modal' });

  // Open add-nodes mode on active run f-existing with parentNodeId='e2'.
  clickAction({ action: 'open-flow-add-node', runId: 'f-existing', parentNodeId: 'e2' });
  await flush(8);
  assert.strictEqual(AceLab.state.modalKind, 'flow-create', 'open-flow-add-node opens flow-create modal in add-nodes mode');
  assert.strictEqual(AceLab.state.flowBuilder.mode, 'add-nodes', 'flowBuilder.mode is add-nodes');
  assert.strictEqual(AceLab.state.flowBuilder.runId, 'f-existing', 'flowBuilder.runId is f-existing');
  assert.deepStrictEqual(Array.from(AceLab.state.flowBuilder.nodes[0].depends_on), ['e2'], 'seed follow-up node pre-selects parentNodeId e2');
  const addModalHTML = modalBox.innerHTML;
  assertNoNativeSelect(addModalHTML, 'add-nodes modal');
  assert(addModalHTML.includes('class="flow-builder-list"') && addModalHTML.includes('class="flow-builder-row flow-builder-card-meta"'), 'P0-1 add-nodes modal emits .flow-builder-list and .flow-builder-row.flow-builder-card-meta');
  assert(addModalHTML.includes('data-action="flow-builder-open-picker"'), 'add-nodes modal uses custom borderless picker buttons');
  assert(addModalHTML.includes('Add Nodes to Flow') && addModalHTML.includes('<span>Add Nodes</span>'), 'add-nodes modal renders Add Nodes title & button');
  assert(!addModalHTML.includes('Quick Presets') && !addModalHTML.includes('id="flow-create-title"'), 'add-nodes modal omits create-only title & presets');
  assert(addModalHTML.includes('is-existing') && addModalHTML.includes('data-dep-id="e1"') && addModalHTML.includes('data-dep-id="e2"'), 'add-nodes modal renders existing run nodes as dependency chips');

  // [P1-8] add-nodes JSON override still rejects empty agent prompt_spec (even though top-level title is omitted).
  setField('flow-create-json', JSON.stringify({
    nodes: [{ id: 'bad-add', kind: 'agent', title: 'Bad Add', prompt_spec: '', depends_on: ['e2'] }]
  }));
  clickAction({ action: 'submit-flow-create' });
  await flush(6);
  assert.strictEqual(getEl('flow-create-error').textContent, 'Node "bad-add" requires a prompt.', 'P1-8 add-nodes JSON override rejects empty agent prompt_spec');
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.endsWith('/nodes')).length, addPostsBefore, 'P1-8 invalid add-nodes JSON override dispatches 0 POSTs');
  clickAction({ action: 'flow-builder-reset-json' });

  // Negative check: colliding with existing node ID 'e1' blocks submit with 0 POSTs.
  setField('flow-builder-id-0', 'e1', 'change');
  assert(getEl('flow-create-error').textContent.includes('already exists in this flow run'), 'duplicate existing node ID shows collision error');
  clickAction({ action: 'submit-flow-create' });
  await flush(6);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.endsWith('/nodes')).length, addPostsBefore, 'colliding node ID dispatches 0 POST /nodes');

  // Configure valid 2-node follow-up chain: followup-1 (depends on e2) -> followup-verify (exec, depends on followup-1).
  setField('flow-builder-id-0', 'followup-1', 'change');
  setField('flow-builder-title-0', 'Address Review');
  setField('flow-create-prompt', 'Fix review findings');
  clickAction({ action: 'flow-builder-add-node', kind: 'exec' });
  setField('flow-builder-id-1', 'followup-verify', 'change');
  setField('flow-builder-title-1', 'Verify Fix');
  setField('flow-builder-prompt-1', 'go test -race ./...');
  clickAction({ action: 'flow-builder-toggle-dep', nodeIndex: '1', depId: 'followup-1' });
  assert.strictEqual(getEl('flow-create-error').textContent, '', 'valid add-nodes chain clears error');

  const addJSONPreview = JSON.parse(getEl('flow-create-json').value);
  assert.strictEqual(addJSONPreview.title, undefined, 'add-nodes JSON payload omits top-level title');
  assert.strictEqual(addJSONPreview.start, undefined, 'add-nodes JSON payload omits top-level start');
  assert.deepStrictEqual(addJSONPreview.nodes.map(n => n.id), ['followup-1', 'followup-verify'], 'add-nodes JSON preview lists both follow-up nodes');

  const createCountBeforeAdd = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows').length;
  clickAction({ action: 'submit-flow-create' });
  await flush(12);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows').length, createCountBeforeAdd, 'add-nodes mode does NOT call POST /api/v1/flows');
  const addNodePosts = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/flows/f-existing/nodes');
  assert.strictEqual(addNodePosts.length, addPostsBefore + 1, 'add-nodes mode dispatches 1 POST /api/v1/flows/f-existing/nodes');
  const addPayload = JSON.parse(addNodePosts[addNodePosts.length - 1].body);
  assert.strictEqual(addPayload.nodes.length, 2, 'POST /nodes submits 2 follow-up nodes');
  assert.deepStrictEqual(addPayload.nodes[0].depends_on, ['e2'], 'followup-1 depends on existing node e2');
  assert.strictEqual(addPayload.nodes[0].prompt_spec, 'Fix review findings', 'followup-1 prompt submitted');
  assert.strictEqual(addPayload.nodes[1].kind, 'exec', 'followup-verify kind is exec');
  assert.deepStrictEqual(addPayload.nodes[1].depends_on, ['followup-1'], 'followup-verify depends on followup-1');
  assert.strictEqual(AceLab.state.modalKind, null, 'modal closed after successful add-nodes submit');
  assert(AceLab.state.flowsByID['f-existing'].nodes.some(n => n.id === 'followup-verify'), 'f-existing refreshed with appended nodes');

  process.exit(0);
})().catch(err => { console.error(err); process.exit(1); });
`

	harnessPath := filepath.Join(tmpDir, "flow_composer_modal_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write flow_composer_modal_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA Flow composer modal test failed: %v\n%s", cerr, string(out))
	}
}

func TestEmbeddedSPATasksKnowledgeProfilesOverhaul(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()
	tmpDir := t.TempDir()
	indexBytes, ierr := fs.ReadFile(staticFS, "index.html")
	if ierr != nil {
		t.Fatalf("read embedded index.html: %v", ierr)
	}
	indexPath := filepath.Join(tmpDir, "index.html")
	if werr := os.WriteFile(indexPath, indexBytes, 0o600); werr != nil {
		t.Fatalf("write index.html: %v", werr)
	}
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, rerr := fs.ReadFile(staticFS, scriptRel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, rerr)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if merr := os.MkdirAll(filepath.Dir(dst), 0o700); merr != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, merr)
		}
		if werr := os.WriteFile(dst, jsBytes, 0o600); werr != nil {
			t.Fatalf("write %s: %v", scriptRel, werr)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');

const indexHTML = fs.readFileSync(process.argv[2], 'utf8');
const scriptFiles = process.argv.slice(3);
const scriptSources = scriptFiles.map((p) => ({ path: p, code: fs.readFileSync(p, 'utf8') }));

function unescapeHTML(s) {
  return String(s || '')
    .replace(/&quot;/g, '"')
    .replace(/&#39;/g, "'")
    .replace(/&lt;/g, '<')
    .replace(/&gt;/g, '>')
    .replace(/&amp;/g, '&');
}

function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}

function makeEl(id, tag = 'div') {
  const attrs = new Map();
  const elListeners = {};
  return {
    id, tagName: tag.toUpperCase(), value: '', innerHTML: '', textContent: '', hidden: false,
    disabled: false, style: { setProperty() {} }, dataset: {}, scrollTop: 0, scrollLeft: 0,
    scrollHeight: 0, scrollWidth: 0, clientHeight: 600, clientWidth: 1200,
    classList: makeClassList(), className: '',
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    hasAttribute(k) { return attrs.has(k); },
    addEventListener(ev, fn) { elListeners[ev] = elListeners[ev] || []; elListeners[ev].push(fn); },
    removeEventListener() {}, focus() {}, select() {}, click() {},
    contains(other) { return other === this; },
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 10, right: 200, top: 10, bottom: 50, width: 190, height: 40 }; },
    scrollIntoView() {}
  };
}

function attachRenderedDOMSync(node, getEl) {
  let htmlStore = String(node.innerHTML || '');
  node._innerHTMLSetCount = 0;
  node._paletteCmdBtns = [];
  Object.defineProperty(node, 'innerHTML', {
    get() { return htmlStore; },
    set(val) {
      htmlStore = String(val || '');
      node._innerHTMLSetCount++;
      let m;
      const inputRe = /<input\b([^>]*\bid="([^"]+)"[^>]*)>/gi;
      while ((m = inputRe.exec(htmlStore)) !== null) {
        const attrs = m[1];
        const id = m[2];
        const valM = /\bvalue="([^"]*)"/i.exec(attrs);
        getEl(id).value = valM ? unescapeHTML(valM[1]) : '';
      }
      const taRe = /<textarea\b([^>]*\bid="([^"]+)"[^>]*)>([\s\S]*?)<\/textarea>/gi;
      while ((m = taRe.exec(htmlStore)) !== null) {
        getEl(m[2]).value = unescapeHTML(m[3]);
      }
      const selRe = /<select\b([^>]*\bid="([^"]+)"[^>]*)>([\s\S]*?)<\/select>/gi;
      while ((m = selRe.exec(htmlStore)) !== null) {
        const id = m[2];
        const body = m[3];
        const optRe = /<option\b([^>]*)>/gi;
        let om;
        let firstVal = null;
        let selVal = '';
        let hasSel = false;
        while ((om = optRe.exec(body)) !== null) {
          const oAttrs = om[1];
          const ovM = /\bvalue="([^"]*)"/i.exec(oAttrs);
          const ov = ovM ? unescapeHTML(ovM[1]) : '';
          if (firstVal === null) firstVal = ov;
          if (/\bselected\b/i.test(oAttrs)) { selVal = ov; hasSel = true; }
        }
        getEl(id).value = hasSel ? selVal : (firstVal !== null ? firstVal : '');
      }
      const cmdBtns = [];
      const cmdRe = /<button\b([^>]*\bdata-action="palette-cmd"[^>]*)>([\s\S]*?)<\/button>/gi;
      while ((m = cmdRe.exec(htmlStore)) !== null) {
        const attrs = m[1];
        const cmdM = /\bdata-cmd="([^"]*)"/i.exec(attrs);
        const btn = makeEl('', 'button');
        btn.dataset.action = 'palette-cmd';
        btn.dataset.cmd = cmdM ? unescapeHTML(cmdM[1]) : '';
        btn.textContent = unescapeHTML(m[2].replace(/<[^>]*>/g, ' ').replace(/\s+/g, ' ').trim());
        btn.hidden = /\bhidden\b/i.test(attrs);
        cmdBtns.push(btn);
      }
      node._paletteCmdBtns = cmdBtns;
      if (htmlStore.includes('id="palette-commands-label"')) {
        getEl('palette-commands-label').hidden = false;
      }
    }
  });
  node.querySelectorAll = (sel) => sel === '[data-action="palette-cmd"]' ? node._paletteCmdBtns.slice() : [];
  node.querySelector = (sel) => {
    if (sel === '#palette-commands-label' && htmlStore.includes('id="palette-commands-label"')) {
      return getEl('palette-commands-label');
    }
    return null;
  };
}

function createHarnessEnv(initialHash) {
  const elements = new Map();
  let lastWS = null;
  const getEl = (id) => {
    if (!elements.has(id)) {
      const node = makeEl(id);
      elements.set(id, node);
      if (id === 'tasks-host' || id === 'knowledge-host' || id === 'profiles-host' || id === 'modal-box') {
        attachRenderedDOMSync(node, getEl);
      }
    }
    return elements.get(id);
  };
  const i18nNodes = [];
  const i18nRe = /<([a-z0-9-]+)\b([^>]*\bdata-i18n="([^"]+)"[^>]*)>/gi;
  let i18nMatch;
  while ((i18nMatch = i18nRe.exec(indexHTML)) !== null) {
    const attrsStr = i18nMatch[2];
    const key = i18nMatch[3];
    const idMatch = /\bid="([^"]+)"/.exec(attrsStr);
    const node = idMatch ? getEl(idMatch[1]) : makeEl('i18n-' + i18nNodes.length, i18nMatch[1]);
    node.dataset.i18n = key;
    node.setAttribute('data-i18n', key);
    i18nNodes.push(node);
  }
  const viewEls = ['sessions', 'chat', 'flow', 'tasks', 'knowledge', 'profiles', 'settings'].map((v) => {
    const node = getEl('view-' + v);
    if (v === 'chat') node.classList.add('active');
    return node;
  });
  const navBtns = ['chat', 'flow', 'tasks', 'knowledge', 'profiles', 'settings'].map((v) => {
    const btn = makeEl('rail-' + v, 'button');
    btn.dataset.view = v;
    btn.classList.add('rail-btn');
    if (v === 'chat') btn.classList.add('active');
    return btn;
  });
  const moreBtn = getEl('bnav-more-btn');
  moreBtn.setAttribute('aria-expanded', 'false');
  moreBtn.classList.add('bnav-btn');

  const listeners = {};
  const calls = [];
  const hashHistory = [];
  const docRoot = makeEl('html', 'html');
  const cloneObj = (o) => JSON.parse(JSON.stringify(o));

  const baselinePrimaryEff = () => ({
    inherits: 'base-coding',
    match_patterns: ['model-primary*'],
    prompt_overlay: { static_prefix_addendum: 'Keep changes focused.', dynamic_tail_reanchor: 'Projects: {project_monograms}' },
    edit_strategy: { mode: 'fuzzy_4stage', max_single_edit_lines: 200, block_shell_file_mutation: true },
    tool_preset: { preset: 'standard', tool_output_max_lines: 400, native_shell_deny_fatal: true },
    context_policy: { prune_after_turns: 6, handoff_threshold_pct: 75, max_active_skills: 4, subtask_prefix_sharing: true },
    engine_passthrough: { reasoning_trace_mode: 'preserve_all', cache_hint_mode: 'implicit_prefix', force_tool_choice_auto: false, disable_native_tools: false },
    workflow_policy: { require_plan_above_files: 3, max_same_error_before_replan: 2, review_strictness: 'strict', middleware: ['anti-slop'] }
  });

  const backend = {
    settings: {
      theme: 'everforest-dark', ui_language: 'en', agent_language: 'default', default_mode: 'act',
      default_unattended: false, send_key: 'enter', thinking_display: 'collapse_on_reply',
      font_scale: 'default', code_wrap: false, hide_flow_sessions: true, notify_browser: false,
      notify_sound: false, max_warm_workers: 0, light_concurrency: 0, heavy_concurrency: 0, feature_models: {}
    },
    settingsRevision: 1,
    jobs: [
      {
        id: 'nightly-audit', kind: 'cron', schedule: '0 3 * * *', baseline_schedule: '0 2 * * *',
        description: 'Run nightly workspace audit', command: ['ace-audit', '--all'], role: 'architect',
        enabled: true, runnable: true, running: false, overridden: false, incident: true,
        last_run: { status: 'ok', started_at: 1700000000, finished_at: 1700000005, duration_ms: 5000, exit_code: 0, output_excerpt: 'audit passed cleanly' }
      },
      {
        id: 'deploy-hook', kind: 'webhook', trigger: 'POST /hooks/deploy',
        description: 'External deploy notification', command: [], enabled: false, runnable: false, running: false, overridden: false
      }
    ],
    incidents: [
      { job_id: 'nightly-audit', last_severity: 2, cooldown_sec: 300, last_fingerprint: 'fp-err-01', last_alerted_at: 1700000100, rolling_session_id: 'sess-inc-1' },
      { job_id: 'old-resolved-job', last_severity: 0, cooldown_sec: 60, last_fingerprint: 'fp-ok-00', last_alerted_at: 1699990000 }
    ],
    proposals: [
      {
        id: 'prop-1', dimension: 'INV', source_kind: 'review_finding', target_kind: 'rule',
        lint_status: 'failed', lint_report: 'needs tighter scope cue', critic_verdict: 'pending',
        confidence: 'medium', status: 'pending', title: 'Initial pending proposal', cue: 'internal/**', lesson: 'Check error values.'
      }
    ],
    globalFacts: [
      { id: 'gf-existing', entry: 'Existing verified global fact', meta: { cue: 'global', kind: 'invariant', confidence: 'high' }, created_at: 1700000010, deletable: true, reversible: false }
    ],
    projectFacts: [
      { project_id: 'proj-alpha', monogram: 'ALP', display_name: 'Alpha Repo', facts: [{ text: 'Alpha uses pure Go sqlite driver', meta: { kind: 'invariant' } }] }
    ],
    reversibleFacts: [],
    ownerProfile: { exists: true, content: '# Owner Profile\nPrefer concise reports.', estimated_tokens: 12, max_tokens: 800, source: 'knowledge_dir', editable: true },
    rules: [
      { name: 'shared-context', source: 'config_dir', unconditional: true, paths: [], line_count: 10, estimated_tokens: 45, raw_content: 'Always use isolated worktrees.', deletable: false, overridden: false }
    ],
    skills: [
      { name: 'verify-suite', source: 'knowledge_dir', has_trigger_cue: true, grandfathered: false },
      { name: 'legacy-helper', source: 'vendor_skills_dir', has_trigger_cue: false, grandfathered: true }
    ],
    taskPatchOverride: null,
    proposalPatchOverride: null,
    profilePatchDefer: null,
    lint: {
      errors: [{ path: 'rules/bad.md', rule: 'stale_term', message: 'Forbidden term found' }],
      warnings: [{ path: 'skills/legacy-helper.md', rule: 'trigger_cue', message: 'Missing trigger description' }]
    },
    flags: { stale_terms: ['deprecated-tool'], grandfathered_skills: ['legacy-helper'] },
    profiles: [
      {
        profile_id: 'prof-primary', is_base_template: false, overridden: false,
        bound_models: [{ display_name: 'Primary Model', model_id: 'model-primary', engine_id: 'eng-alpha' }],
        assigned_roles: ['implementer', 'architect'], baseline: baselinePrimaryEff(), effective: baselinePrimaryEff()
      },
      {
        profile_id: 'base-coding', is_base_template: true, overridden: false,
        bound_models: [], assigned_roles: [], baseline: baselinePrimaryEff(), effective: baselinePrimaryEff()
      }
    ],
    middlewareIds: ['anti-slop', 'budget-guard'],
    effectiveOverrides: { chat: { engine_id: 'eng-alpha', model_id: 'model-primary', effort: 'high', behavior_profile_id: 'prof-primary' } },
    engines: {
      'eng-alpha': { command: 'eng-alpha-acp', supports_mid_turn_steer: true, supports_session_fork: true, supports_session_load: true, supports_pre_tool_use_hook: true },
      'eng-beta': { command: 'eng-beta-acp', supports_mid_turn_steer: false, supports_session_fork: false, supports_session_load: true, supports_pre_tool_use_hook: false }
    },
    audits: {
      implementer: { passed: true, cache_hint_mode: 'implicit_prefix', warnings: [] },
      reviewer: { passed: false, cache_hint_mode: 'explicit_breakpoints', warnings: ['Engine lacks pre-tool hook'] }
    }
  };
  const makeResp = (status, obj) => ({
    ok: status >= 200 && status < 300,
    status,
    headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
    json: async () => obj,
    text: async () => JSON.stringify(obj)
  });

  const winLocation = { protocol: 'http:', host: '127.0.0.1:8790', hash: initialHash || '' };
  const ctx = {
    console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
    localStorage: { getItem: () => null, setItem: () => {}, removeItem: () => {} },
    navigator: { clipboard: { writeText: async () => {} }, language: 'en-US', languages: ['en-US'] },
    WebSocket: class FakeWS {
      constructor(url) {
        this.url = url;
        this.readyState = 1;
        this._listeners = {};
        lastWS = this;
      }
      addEventListener(ev, fn) {
        this._listeners[ev] = this._listeners[ev] || [];
        this._listeners[ev].push(fn);
      }
      emitMessage(frameObj) {
        const raw = typeof frameObj === 'string' ? frameObj : JSON.stringify(frameObj);
        (this._listeners.message || []).forEach((fn) => fn({ data: raw }));
      }
      close() { this.readyState = 3; }
    },
    IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
    setTimeout: () => 1, clearTimeout: () => {}, setInterval: () => 1, clearInterval: () => {},
    fetch: async (url, opts) => {
      const method = (opts && opts.method) || 'GET';
      const rawBody = opts && opts.body;
      const parsedBody = (typeof rawBody === 'string' && rawBody.trim() !== '') ? JSON.parse(rawBody) : null;
      calls.push({ method, url, body: parsedBody });

      if (url.startsWith('/api/v1/bootstrap')) {
        return makeResp(200, {
          projects: [{ id: 'proj-alpha', monogram: 'ALP', display_name: 'Alpha Repo', accent_token: 'aqua', pinned_rank: 1, session_count: 0, needs_attention_count: 0 }],
          general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
          workers_summary: { warm: 1, max_warm: 3, running: 0 },
          quota: [], offload_leases: [], available_models: [],
          settings: cloneObj(backend.settings), settings_revision: backend.settingsRevision,
          sessions: { needs_attention: [], active_now: [], recent: [] },
          active_flows: [], events_delta: [], latest_seq: 1
        });
      }
      if (url === '/api/v1/ops' && method === 'GET') {
        return makeResp(200, {
          incidents: cloneObj(backend.incidents), reversible_facts: cloneObj(backend.reversibleFacts),
          scheduled_jobs: cloneObj(backend.jobs), knowledge_proposals: cloneObj(backend.proposals),
          knowledge_flags: cloneObj(backend.flags),
          engine_inspector: { engines: cloneObj(backend.engines), routing: { roles: {} }, profiles: {}, audits: cloneObj(backend.audits) }
        });
      }
      if (url === '/api/v1/ops/gc' && method === 'POST') return makeResp(200, { blobs_deleted: 4, checkpoints_pruned: 2 });
      if (url === '/api/v1/tasks' && method === 'GET') {
        return makeResp(200, { scheduled_jobs: cloneObj(backend.jobs), incidents: cloneObj(backend.incidents) });
      }
      if (url.startsWith('/api/v1/incidents/') && url.endsWith('/resolve') && method === 'POST') {
        const jobId = decodeURIComponent(url.slice('/api/v1/incidents/'.length, -'/resolve'.length));
        const inc = backend.incidents.find((iv) => iv.job_id === jobId);
        if (inc) inc.last_severity = 0;
        return makeResp(200, { job_id: jobId, resolved: true });
      }
      if (url.startsWith('/api/v1/tasks/') && url.endsWith('/run') && method === 'POST') {
        const id = decodeURIComponent(url.slice('/api/v1/tasks/'.length, -'/run'.length));
        return makeResp(200, { id, status: 'ok', exit_code: 0, duration_ms: 42 });
      }
      if (url.startsWith('/api/v1/tasks/') && url.endsWith('/override') && method === 'DELETE') {
        const id = decodeURIComponent(url.slice('/api/v1/tasks/'.length, -'/override'.length));
        const job = backend.jobs.find((j) => j.id === id);
        if (job) { job.schedule = job.baseline_schedule || job.schedule; job.description = 'Run nightly workspace audit'; job.enabled = true; job.overridden = false; }
        return makeResp(200, { id, reset: true });
      }
      if (url.startsWith('/api/v1/tasks/') && method === 'PATCH') {
        if (backend.taskPatchOverride) return makeResp(backend.taskPatchOverride.status, backend.taskPatchOverride.body);
        const id = decodeURIComponent(url.slice('/api/v1/tasks/'.length));
        const job = backend.jobs.find((j) => j.id === id);
        if (job && parsedBody) {
          if (typeof parsedBody.enabled === 'boolean') job.enabled = parsedBody.enabled;
          if (typeof parsedBody.schedule === 'string') job.schedule = parsedBody.schedule;
          if (typeof parsedBody.description === 'string') job.description = parsedBody.description;
          job.overridden = true;
        }
        return makeResp(200, cloneObj(job || {}));
      }
      if (url === '/api/v1/knowledge' && method === 'GET') {
        return makeResp(200, {
          proposals: cloneObj(backend.proposals), global_facts: cloneObj(backend.globalFacts),
          project_facts: cloneObj(backend.projectFacts), reversible_facts: cloneObj(backend.reversibleFacts),
          owner_profile: cloneObj(backend.ownerProfile), rules: cloneObj(backend.rules),
          skills: cloneObj(backend.skills), lint: cloneObj(backend.lint), flags: cloneObj(backend.flags)
        });
      }
      if (url.startsWith('/api/v1/proposals/') && method === 'PATCH') {
        if (backend.proposalPatchOverride) return makeResp(backend.proposalPatchOverride.status, backend.proposalPatchOverride.body);
        const id = decodeURIComponent(url.slice('/api/v1/proposals/'.length));
        const p = backend.proposals.find((x) => x.id === id);
        if (p && parsedBody) {
          p.title = parsedBody.title; p.cue = parsedBody.cue; p.lesson = parsedBody.lesson;
          p.confidence = parsedBody.confidence; p.lint_status = 'passed'; p.lint_report = '';
        }
        return makeResp(200, cloneObj(p || {}));
      }
      if (url === '/api/v1/knowledge/facts' && method === 'POST') {
        const created = {
          id: 'gf-new', entry: parsedBody.entry,
          meta: { cue: parsedBody.cue || '', kind: parsedBody.kind || 'invariant', confidence: parsedBody.confidence || 'medium' },
          created_at: 1700000500, deletable: true, reversible: true
        };
        backend.globalFacts.push(created);
        return makeResp(201, cloneObj(created));
      }
      if (url.startsWith('/api/v1/knowledge/global-facts/') && method === 'DELETE') {
        const id = decodeURIComponent(url.slice('/api/v1/knowledge/global-facts/'.length));
        backend.globalFacts = backend.globalFacts.filter((f) => f.id !== id);
        return makeResp(200, { id, deleted: true });
      }
      if (url === '/api/v1/knowledge/owner-profile' && method === 'PUT') {
        backend.ownerProfile.content = parsedBody.content;
        backend.ownerProfile.estimated_tokens = Math.ceil(String(parsedBody.content || '').length / 4);
        return makeResp(200, cloneObj(backend.ownerProfile));
      }
      if (url.startsWith('/api/v1/knowledge/rules/') && method === 'PUT') {
        const name = decodeURIComponent(url.slice('/api/v1/knowledge/rules/'.length));
        const existing = backend.rules.find((r) => r.name === name);
        const content = String((parsedBody && parsedBody.content) || '');
        const lineCount = content ? content.split('\n').length : 0;
        if (existing) {
          existing.raw_content = content; existing.line_count = lineCount; existing.estimated_tokens = Math.ceil(content.length / 4);
        } else {
          backend.rules.push({ name, source: 'knowledge_dir', unconditional: true, paths: [], line_count: lineCount, estimated_tokens: Math.ceil(content.length / 4), raw_content: content, deletable: true, overridden: false });
        }
        return makeResp(200, { name, saved: true });
      }
      if (url.startsWith('/api/v1/knowledge/rules/') && method === 'DELETE') {
        const name = decodeURIComponent(url.slice('/api/v1/knowledge/rules/'.length));
        backend.rules = backend.rules.filter((r) => r.name !== name);
        return makeResp(200, { name, deleted: true, reverted_to_config: false });
      }
      if (url.startsWith('/api/v1/sessions') && method === 'GET') {
        return makeResp(200, { sessions: [] });
      }
      if (url === '/api/v1/profiles' && method === 'GET') {
        return makeResp(200, {
          profiles: cloneObj(backend.profiles), middleware_ids: cloneObj(backend.middlewareIds),
          effective_overrides: cloneObj(backend.effectiveOverrides), engines: cloneObj(backend.engines), audits: cloneObj(backend.audits)
        });
      }
      if (url.startsWith('/api/v1/profiles/') && url.endsWith('/override') && method === 'DELETE') {
        const pid = decodeURIComponent(url.slice('/api/v1/profiles/'.length, -'/override'.length));
        const prof = backend.profiles.find((p) => p.profile_id === pid);
        if (prof) { prof.overridden = false; prof.effective = cloneObj(prof.baseline); }
        return makeResp(200, cloneObj(prof || {}));
      }
      if (url.startsWith('/api/v1/profiles/') && method === 'PATCH') {
        const pid = decodeURIComponent(url.slice('/api/v1/profiles/'.length));
        if (typeof backend.profilePatchDefer === 'function') {
          await backend.profilePatchDefer(pid, parsedBody);
        }
        const prof = backend.profiles.find((p) => p.profile_id === pid);
        if (prof && parsedBody) { prof.overridden = true; prof.effective = Object.assign({ inherits: prof.effective.inherits }, cloneObj(parsedBody)); }
        return makeResp(200, cloneObj(prof || {}));
      }
      if (url === '/api/v1/settings' && method === 'GET') {
        return makeResp(200, { revision: backend.settingsRevision, settings: cloneObj(backend.settings), feature_slots: [], available_models: [], system_info: { engines_count: 2, projects_count: 1 } });
      }
      if (url === '/api/v1/settings' && method === 'PATCH') {
        Object.assign(backend.settings, parsedBody || {});
        backend.settingsRevision++;
        return makeResp(200, { revision: backend.settingsRevision, settings: cloneObj(backend.settings), feature_slots: [], available_models: [], system_info: { engines_count: 2, projects_count: 1 } });
      }
      return makeResp(200, {});
    },
    document: {
      readyState: 'complete',
      activeElement: null,
      documentElement: docRoot,
      body: { classList: makeClassList() },
      getElementById: getEl,
      querySelectorAll: (sel) => {
        if (sel === '.view') return viewEls;
        if (sel === '.rail-btn, .bnav-btn') return navBtns;
        if (sel === '[data-i18n]') return i18nNodes;
        if (sel === '[data-action="palette-cmd"]') return getEl('modal-box').querySelectorAll(sel);
        return [];
      },
      addEventListener: (ev, fn) => { listeners[ev] = listeners[ev] || []; listeners[ev].push(fn); }
    },
    window: {
      innerWidth: 1280, innerHeight: 900,
      location: winLocation,
      history: { replaceState(_st, _title, nextHash) { hashHistory.push(String(nextHash)); winLocation.hash = String(nextHash); } },
      visualViewport: { height: 900, addEventListener() {} },
      addEventListener() {}
    }
  };
  vm.createContext(ctx);
  for (const s of scriptSources) vm.runInContext(s.code, ctx, { filename: s.path });
  return { ctx, AceLab: ctx.window.AceLab, getEl, listeners, calls, hashHistory, backend, getWS: () => lastWS };
}

async function flush(ticks = 14) { for (let i = 0; i < ticks; i++) await new Promise(r => setImmediate(r)); }

(async () => {
  // === Part 0: Deep-link hash boot parsing ===
  for (const tc of [
    { hash: '#ops', wantView: 'tasks', wantSubtab: 'proposals', wantProfile: null },
    { hash: '#knowledge/facts', wantView: 'knowledge', wantSubtab: 'facts', wantProfile: null },
    { hash: '#knowledge/macros', wantView: 'knowledge', wantSubtab: 'macros', wantProfile: null },
    { hash: '#knowledge/rules', wantView: 'knowledge', wantSubtab: 'rules', wantProfile: null },
    { hash: '#profiles/prof-primary', wantView: 'profiles', wantSubtab: 'proposals', wantProfile: 'prof-primary' }
  ]) {
    const boot = createHarnessEnv(tc.hash);
    await flush(16);
    assert.strictEqual(boot.AceLab.state.view, tc.wantView, 'boot hash ' + tc.hash + ' activates view ' + tc.wantView);
    if (tc.wantView === 'knowledge') {
      assert.strictEqual(boot.AceLab.state.knowledgeSubtab, tc.wantSubtab, 'boot hash ' + tc.hash + ' sets knowledgeSubtab=' + tc.wantSubtab);
    }
    if (tc.wantProfile) {
      assert.strictEqual(boot.AceLab.state.selectedProfileId, tc.wantProfile, 'boot hash ' + tc.hash + ' sets selectedProfileId=' + tc.wantProfile);
    }
  }

  // === Main interactive session ===
  const env = createHarnessEnv('');
  const { AceLab, getEl, listeners, calls, hashHistory } = env;
  await flush(16);

  const clickHandlers = listeners.click || [];
  const inputHandlers = listeners.input || [];
  const clickAction = (dataset, extraTarget) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-action]' ? Object.assign({ dataset }, extraTarget || {}) : null }
  }));
  const clickActionEl = (targetEl) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-action]' ? targetEl : null }
  }));
  const clickView = (view) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-view]' ? { dataset: { view }, classList: { contains: (c) => c === 'rail-btn' } } : null }
  }));

  // 1. TASKS VIEW (#tasks-host)
  AceLab.switchView('ops');
  await flush(14);
  assert.strictEqual(AceLab.state.view, 'tasks', 'switchView("ops") normalizes to state.view === "tasks"');
  assert.strictEqual(hashHistory[hashHistory.length - 1], '#tasks', 'switchView("ops") syncs hash to #tasks');
  assert.strictEqual(getEl('view-tasks').classList.contains('active'), true, '#view-tasks active after switchView("ops")');
  assert.strictEqual(getEl('bnav-more-btn').classList.contains('active'), false, '#bnav-more-btn inactive on tasks view');

  const tasksInitHTML = getEl('tasks-host').innerHTML;
  assert(tasksInitHTML.includes('Scheduled Tasks'), 'Tasks view renders Scheduled Tasks heading');
  assert(tasksInitHTML.includes('nightly-audit') && tasksInitHTML.includes('deploy-hook'), 'Tasks view renders both cron and webhook scheduled jobs');
  assert(tasksInitHTML.includes('Active Incidents'), 'Tasks view renders Active Incidents section when last_severity > 0');
  assert(tasksInitHTML.includes('data-incident-job-id="nightly-audit"') && tasksInitHTML.includes('Severity 2'), 'active incident (last_severity=2) displayed with Severity 2 pill');
  assert(tasksInitHTML.includes('data-action="resolve-incident" data-job-id="nightly-audit"'), 'active incident renders Resolve button');
  assert(!tasksInitHTML.includes('data-incident-job-id="old-resolved-job"'), 'resolved incident (last_severity=0) hidden from Active Incidents under All filter');
  assert.strictEqual(getEl('rail-tasks-dot').hidden, false, 'rail-tasks-dot visible while active incident exists');
  assert.strictEqual(getEl('bnav-tasks-badge').hidden, false, 'bnav-tasks-badge visible while active incident exists');
  assert.strictEqual(getEl('bnav-tasks-badge').textContent, '1', 'bnav-tasks-badge counts only active incidents (last_severity > 0)');

  clickAction({ action: 'tasks-set-filter', filter: 'incidents' });
  const tasksIncFilterHTML = getEl('tasks-host').innerHTML;
  assert(tasksIncFilterHTML.includes('Tracked Incidents'), 'Incidents filter shows Tracked Incidents header');
  assert(tasksIncFilterHTML.includes('data-incident-job-id="old-resolved-job"') && tasksIncFilterHTML.includes('<span class="status-pill ok">Resolved</span>'), 'Incidents filter reveals resolved incident with Resolved badge');
  assert(!tasksIncFilterHTML.includes('data-action="resolve-incident" data-job-id="old-resolved-job"'), 'resolved incident has no Resolve button');
  clickAction({ action: 'tasks-set-filter', filter: 'all' });

  clickAction({ action: 'resolve-incident', jobId: 'nightly-audit' });
  await flush(14);
  assert(calls.some(c => c.method === 'POST' && c.url === '/api/v1/incidents/nightly-audit/resolve'), 'resolve-incident calls POST /api/v1/incidents/{job_id}/resolve');
  assert(getEl('toast').innerHTML.includes('Incident marked resolved'), 'resolve-incident displays confirmation toast');
  assert(!getEl('tasks-host').innerHTML.includes('Active Incidents'), 'Active Incidents section hides once all incidents have last_severity=0');
  assert(env.backend.incidents.some(iv => iv.job_id === 'old-resolved-job' && iv.last_severity === 0), 'old-resolved-job (last_severity=0) still exists in incidents payload');
  assert.strictEqual(getEl('rail-tasks-dot').hidden, true, 'rail-tasks-dot hidden after resolving last active incident while resolved incident remains');
  assert.strictEqual(getEl('bnav-tasks-badge').hidden, true, 'bnav-tasks-badge hidden after resolving last active incident while resolved incident remains');

  clickAction({ action: 'tasks-set-filter', filter: 'incidents' });
  const tasksIncAfterResolveHTML = getEl('tasks-host').innerHTML;
  assert(!tasksIncAfterResolveHTML.includes('data-task-id='), 'Incidents task filter shows 0 jobs once all incidents have last_severity=0');
  assert(tasksIncAfterResolveHTML.includes('No tasks match the current filter.'), 'Incidents task filter renders empty state when 0 active incident jobs remain');

  // P2-4: incident with resolved=true and last_severity>0 must be treated as inactive everywhere.
  env.backend.incidents.push({ job_id: 'resolved-sev2-job', last_severity: 2, resolved: true, cooldown_sec: 60, last_fingerprint: 'fp-res-2', last_alerted_at: 1700000200 });
  await AceLab.loadTasks();
  await flush(8);
  assert.strictEqual(AceLab.isIncidentActive(env.backend.incidents[env.backend.incidents.length - 1]), false, 'isIncidentActive returns false when resolved=true even if last_severity>0');
  assert.strictEqual(getEl('rail-tasks-dot').hidden, true, 'rail-tasks-dot stays hidden for resolved=true incident with last_severity>0');
  assert.strictEqual(getEl('bnav-tasks-badge').hidden, true, 'bnav-tasks-badge stays hidden for resolved=true incident with last_severity>0');
  const resolvedSev2HTML = getEl('tasks-host').innerHTML;
  assert(/data-incident-job-id="resolved-sev2-job"[\s\S]*?<span class="status-pill ok">Resolved<\/span>/.test(resolvedSev2HTML), 'resolved=true incident with last_severity>0 renders Resolved pill');
  assert(!resolvedSev2HTML.includes('data-action="resolve-incident" data-job-id="resolved-sev2-job"'), 'resolved=true incident with last_severity>0 omits Resolve button');
  env.backend.incidents.pop();
  clickAction({ action: 'tasks-set-filter', filter: 'all' });
  await AceLab.loadTasks();
  await flush(8);

  clickAction({ action: 'toggle-task-enabled', taskId: 'nightly-audit' });
  await flush(14);
  const toggleCall = calls.find(c => c.method === 'PATCH' && c.url === '/api/v1/tasks/nightly-audit');
  assert(toggleCall && toggleCall.body && toggleCall.body.enabled === false, 'toggle-task-enabled sends PATCH /api/v1/tasks/nightly-audit with enabled=false');
  assert(getEl('tasks-host').innerHTML.includes('aria-checked="false"'), 'nightly-audit switch reflects disabled state');

  const runsBeforeWebhook = calls.filter(c => c.method === 'POST' && c.url.endsWith('/run')).length;
  clickAction({ action: 'run-task-now', taskId: 'deploy-hook' }, { disabled: true });
  await flush(6);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url.endsWith('/run')).length, runsBeforeWebhook, 'disabled Run button on webhook job sends 0 POSTs');

  clickAction({ action: 'run-task-now', taskId: 'nightly-audit' });
  await flush(14);
  assert(calls.some(c => c.method === 'POST' && c.url === '/api/v1/tasks/nightly-audit/run'), 'run-task-now calls POST /api/v1/tasks/nightly-audit/run');
  assert(getEl('toast').innerHTML.includes('Task finished successfully'), 'run-task-now shows success toast');

  clickAction({ action: 'toggle-task-config', taskId: 'nightly-audit' });
  const cronConfigHTML = getEl('tasks-host').innerHTML;
  assert(cronConfigHTML.includes('id="task-edit-schedule"') && cronConfigHTML.includes('id="task-schedule-preview"') && cronConfigHTML.includes('Every day 03:00'), 'cron Configure panel renders schedule input & human-readable cron preview');
  assert(cronConfigHTML.includes('Config default: 0 2 * * *') && cronConfigHTML.includes('audit passed cleanly'), 'cron Configure panel renders baseline schedule & output excerpt');

  // 422 rejection on save-task-config must show error toast and preserve user-typed inputs without re-render wipe.
  getEl('task-edit-schedule').value = 'bad-cron-expr';
  getEl('task-edit-desc').value = 'Unsaved task description draft';
  env.backend.taskPatchOverride = { status: 422, body: { error: { code: 'invalid_schedule', message: 'invalid cron schedule' } } };
  const tasksRendersBefore422 = getEl('tasks-host')._innerHTMLSetCount;
  const saveTask422Target = { dataset: { action: 'save-task-config', taskId: 'nightly-audit' }, disabled: false };
  clickActionEl(saveTask422Target);
  await flush(14);
  env.backend.taskPatchOverride = null;
  assert(getEl('toast').classList.contains('err') && getEl('toast').innerHTML.includes('invalid cron schedule'), '422 save-task-config displays error toast');
  assert.strictEqual(saveTask422Target.disabled, false, '422 save-task-config re-enables Save button');
  assert.strictEqual(getEl('tasks-host')._innerHTMLSetCount, tasksRendersBefore422, '422 save-task-config does not wipe editor via #tasks-host re-render');
  assert.strictEqual(getEl('task-edit-schedule').value, 'bad-cron-expr', '422 save-task-config preserves user-typed schedule input');
  assert.strictEqual(getEl('task-edit-desc').value, 'Unsaved task description draft', '422 save-task-config preserves user-typed description input');
  assert.strictEqual(AceLab.state.editingTaskId, 'nightly-audit', '422 save-task-config keeps task config editor open');

  // P2-3: formatCronSchedule and #task-schedule-preview must reject non-5-field / out-of-range expressions that ValidateCronSchedule rejects with 422.
  assert.notStrictEqual(AceLab.formatCronSchedule('@daily'), 'Every day', 'formatCronSchedule("@daily") does not return "Every day"');
  for (const invalidCron of ['@daily', '@hourly', '@weekly', '@monthly', '@yearly', '@every 15m', '0 3 * * MON', '60 3 * * *', '0 24 * * *', '0 3 * * 8', '*/0 * * * *']) {
    assert.strictEqual(AceLab.formatCronSchedule(invalidCron), invalidCron, 'formatCronSchedule returns raw expression for backend-invalid schedule: ' + invalidCron);
  }
  assert.strictEqual(AceLab.formatCronSchedule('30 9 * * 1'), 'Every week 09:30', 'formatCronSchedule translates valid numeric weekday 5-field cron');
  assert.strictEqual(AceLab.formatCronSchedule('0 * * * *'), 'Every hour', 'formatCronSchedule translates valid hourly 5-field cron');
  getEl('task-edit-schedule').value = '@daily';
  inputHandlers.forEach(fn => fn({ target: { id: 'task-edit-schedule', value: '@daily' } }));
  assert.strictEqual(getEl('task-schedule-preview').textContent, '@daily', '#task-schedule-preview does not preview @daily as Every day');

  getEl('task-edit-schedule').value = '*/15 * * * *';
  inputHandlers.forEach(fn => fn({ target: { id: 'task-edit-schedule', value: '*/15 * * * *' } }));
  assert.strictEqual(getEl('task-schedule-preview').textContent, 'Every 15 min', 'live cron input updates #task-schedule-preview');

  getEl('task-edit-desc').value = 'Updated audit description';
  clickAction({ action: 'save-task-config', taskId: 'nightly-audit' });
  await flush(14);
  const saveTaskCalls = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/tasks/nightly-audit');
  const lastTaskPatch = saveTaskCalls[saveTaskCalls.length - 1];
  assert(lastTaskPatch && lastTaskPatch.body.schedule === '*/15 * * * *' && lastTaskPatch.body.description === 'Updated audit description', 'save-task-config PATCHes schedule and description');
  assert(getEl('tasks-host').innerHTML.includes('Updated audit description') && getEl('tasks-host').innerHTML.includes('Every 15 min') && getEl('tasks-host').innerHTML.includes('data-action="reset-task-config" data-task-id="nightly-audit"'), 'saved task changes and Reset button reflected in Tasks view');

  clickAction({ action: 'reset-task-config', taskId: 'nightly-audit' });
  await flush(14);
  assert(calls.some(c => c.method === 'DELETE' && c.url === '/api/v1/tasks/nightly-audit/override'), 'reset-task-config calls DELETE /api/v1/tasks/nightly-audit/override');
  assert(getEl('toast').innerHTML.includes('Task reset to config defaults'), 'reset-task-config shows reset toast');
  assert(!getEl('tasks-host').innerHTML.includes('data-action="reset-task-config" data-task-id="nightly-audit"'), 'Reset button removed once override cleared');

  clickAction({ action: 'toggle-task-config', taskId: 'deploy-hook' });
  const webhookConfigHTML = getEl('tasks-host').innerHTML;
  assert(webhookConfigHTML.includes('Triggered externally via webhook; cron schedule does not apply.') && !webhookConfigHTML.includes('id="task-edit-schedule"'), 'webhook Configure panel renders webhook note and omits cron schedule input');
  clickAction({ action: 'toggle-task-config', taskId: 'deploy-hook' });

  clickAction({ action: 'tasks-run-gc' });
  await flush(14);
  assert(calls.some(c => c.method === 'POST' && c.url === '/api/v1/ops/gc'), 'tasks-run-gc calls POST /api/v1/ops/gc');
  assert(getEl('toast').innerHTML.includes('Maintenance complete: 4 blobs removed, 2 checkpoints pruned'), 'tasks-run-gc shows pruned counts toast');

  // 2. KNOWLEDGE VIEW (#knowledge-host)
  clickView('knowledge');
  await flush(14);
  assert.strictEqual(AceLab.state.view, 'knowledge', 'clicking knowledge rail switches to knowledge view');
  assert.strictEqual(getEl('bnav-more-btn').classList.contains('active'), true, '#bnav-more-btn gets .active on knowledge view');
  assert(getEl('knowledge-host').innerHTML.includes('Initial pending proposal'), 'Knowledge proposals tab renders pending proposal');

  clickAction({ action: 'edit-proposal', id: 'prop-1' });
  assert(getEl('knowledge-host').innerHTML.includes('id="prop-edit-title"') && getEl('knowledge-host').innerHTML.includes('data-action="save-proposal-edit" data-id="prop-1"'), 'edit-proposal opens inline proposal editor');

  // 422 rejection on save-proposal-edit must show error toast and preserve user-typed inputs without re-render wipe.
  getEl('prop-edit-title').value = 'Unsaved proposal title draft';
  getEl('prop-edit-cue').value = 'invalid-glob/**';
  getEl('prop-edit-lesson').value = 'Unsaved proposal lesson text.';
  getEl('prop-edit-confidence').value = 'low';
  env.backend.proposalPatchOverride = { status: 422, body: { error: { code: 'invalid_proposal', message: 'proposal lint rejected cue' } } };
  const knowledgeRendersBefore422 = getEl('knowledge-host')._innerHTMLSetCount;
  const saveProp422Target = { dataset: { action: 'save-proposal-edit', id: 'prop-1' }, disabled: false };
  clickActionEl(saveProp422Target);
  await flush(14);
  env.backend.proposalPatchOverride = null;
  assert(getEl('toast').classList.contains('err') && getEl('toast').innerHTML.includes('422') && getEl('toast').innerHTML.includes('proposal lint rejected cue'), '422 save-proposal-edit displays error toast');
  assert.strictEqual(saveProp422Target.disabled, false, '422 save-proposal-edit re-enables Save button');
  assert.strictEqual(getEl('knowledge-host')._innerHTMLSetCount, knowledgeRendersBefore422, '422 save-proposal-edit does not wipe editor via #knowledge-host re-render');
  assert.strictEqual(getEl('prop-edit-title').value, 'Unsaved proposal title draft', '422 save-proposal-edit preserves user-typed title');
  assert.strictEqual(getEl('prop-edit-cue').value, 'invalid-glob/**', '422 save-proposal-edit preserves user-typed cue');
  assert.strictEqual(getEl('prop-edit-lesson').value, 'Unsaved proposal lesson text.', '422 save-proposal-edit preserves user-typed lesson');
  assert.strictEqual(getEl('prop-edit-confidence').value, 'low', '422 save-proposal-edit preserves selected confidence');
  assert.strictEqual(AceLab.state.editingProposalId, 'prop-1', '422 save-proposal-edit keeps inline proposal editor open');

  getEl('prop-edit-title').value = 'Refined proposal title';
  getEl('prop-edit-cue').value = 'internal/web/**';
  getEl('prop-edit-lesson').value = 'Assert exact payloads.';
  getEl('prop-edit-confidence').value = 'high';
  clickAction({ action: 'save-proposal-edit', id: 'prop-1' });
  await flush(14);
  const propPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/proposals/prop-1');
  const propPatch = propPatches[propPatches.length - 1];
  assert(propPatch && propPatch.body.title === 'Refined proposal title' && propPatch.body.cue === 'internal/web/**' && propPatch.body.lesson === 'Assert exact payloads.' && propPatch.body.confidence === 'high', 'save-proposal-edit PATCHes /api/v1/proposals/prop-1 with exact fields');
  assert(getEl('toast').innerHTML.includes('Proposal updated and re-linted'), 'save-proposal-edit shows toast');
  assert(getEl('knowledge-host').innerHTML.includes('Refined proposal title') && getEl('knowledge-host').innerHTML.includes('Lint passed'), 'updated proposal rendered with Lint passed');

  clickAction({ action: 'knowledge-subtab', subtab: 'facts' });
  assert.strictEqual(AceLab.state.knowledgeSubtab, 'facts', 'knowledgeSubtab switched to facts');
  assert.strictEqual(hashHistory[hashHistory.length - 1], '#knowledge/facts', 'facts subtab syncs hash to #knowledge/facts');
  assert(getEl('knowledge-host').innerHTML.includes('Existing verified global fact') && getEl('knowledge-host').innerHTML.includes('Alpha uses pure Go sqlite driver'), 'facts tab renders global and project facts');

  clickAction({ action: 'toggle-add-fact' });
  assert(getEl('knowledge-host').innerHTML.includes('id="knowledge-fact-entry"') && getEl('knowledge-host').innerHTML.includes('data-action="submit-add-fact"'), 'toggle-add-fact renders add fact form');
  // Empty submit-add-fact must fire 0 network calls and avoid leaking placeholder text in error toast.
  getEl('knowledge-fact-entry').value = '   ';
  const callsBeforeEmptyFact = calls.length;
  clickAction({ action: 'submit-add-fact' });
  await flush(6);
  assert.strictEqual(calls.length, callsBeforeEmptyFact, 'empty submit-add-fact fires 0 network calls');
  assert(getEl('toast').classList.contains('err') && getEl('toast').innerHTML.includes('Enter a fact statement before saving.'), 'empty submit-add-fact displays validation error toast');
  assert(!getEl('toast').innerHTML.includes('e.g. testing-discipline') && !getEl('toast').innerHTML.includes('Concise, verified rule') && !getEl('toast').innerHTML.includes('e.g.'), 'empty submit-add-fact error toast does not contain placeholder text');

  getEl('knowledge-fact-scope').value = 'global';
  getEl('knowledge-fact-entry').value = 'Never swallow errors in tests';
  getEl('knowledge-fact-cue').value = '*_test.go';
  getEl('knowledge-fact-kind').value = 'invariant';
  getEl('knowledge-fact-confidence').value = 'high';
  clickAction({ action: 'submit-add-fact' });
  await flush(14);
  const addFactCall = calls.find(c => c.method === 'POST' && c.url === '/api/v1/knowledge/facts');
  assert(addFactCall && addFactCall.body.scope === 'global' && addFactCall.body.entry === 'Never swallow errors in tests' && addFactCall.body.cue === '*_test.go' && addFactCall.body.kind === 'invariant' && addFactCall.body.confidence === 'high', 'submit-add-fact POSTs exact payload to /api/v1/knowledge/facts');
  assert(getEl('toast').innerHTML.includes('Fact added') && getEl('knowledge-host').innerHTML.includes('Never swallow errors in tests'), 'newly added global fact rendered with toast');

  const delFactTarget = { dataset: { action: 'delete-global-fact', id: 'gf-new', armed: '0' }, classList: makeClassList(), innerHTML: '' };
  const factDeletesBefore = calls.filter(c => c.method === 'DELETE' && c.url.startsWith('/api/v1/knowledge/global-facts/')).length;
  clickActionEl(delFactTarget);
  await flush(6);
  assert.strictEqual(delFactTarget.dataset.armed, '1', '1st delete-global-fact click arms target');
  assert(delFactTarget.classList.contains('soft-red') && delFactTarget.innerHTML.includes('Confirm delete'), '1st delete-global-fact updates button to Confirm delete');
  assert.strictEqual(calls.filter(c => c.method === 'DELETE' && c.url.startsWith('/api/v1/knowledge/global-facts/')).length, factDeletesBefore, '1st delete-global-fact fires 0 DELETE requests');
  clickActionEl(delFactTarget);
  await flush(14);
  assert(calls.some(c => c.method === 'DELETE' && c.url === '/api/v1/knowledge/global-facts/gf-new'), '2nd delete-global-fact calls DELETE /api/v1/knowledge/global-facts/gf-new');
  assert(getEl('toast').innerHTML.includes('Fact removed') && !getEl('knowledge-host').innerHTML.includes('Never swallow errors in tests'), 'deleted global fact removed from DOM with toast');
  clickAction({ action: 'knowledge-subtab', subtab: 'rules' });
  assert.strictEqual(AceLab.state.knowledgeSubtab, 'rules', 'knowledgeSubtab switched to rules');
  assert.strictEqual(hashHistory[hashHistory.length - 1], '#knowledge/rules', 'rules subtab syncs hash to #knowledge/rules');
  const rulesTabHTML = getEl('knowledge-host').innerHTML;
  assert(rulesTabHTML.includes('<span>Custom</span> · '), 'owner_profile source knowledge_dir renders localized Custom label');
  assert(/data-rule-name="shared-context"[\s\S]*?<span>shared-context<\/span>\s*<span class="status-pill muted">Config-managed<\/span>/.test(rulesTabHTML), 'config_dir rule renders Config-managed pill');
  assert(/<span>verify-suite<\/span>\s*<span class="status-pill ok">Trigger OK<\/span>[\s\S]*?<div class="meta-line">Custom<\/div>/.test(rulesTabHTML), 'knowledge_dir skill displays healthy trigger and Custom source');
  assert(/<span>legacy-helper<\/span>\s*<span class="status-pill warn">Trigger missing<\/span>[\s\S]*?<div class="meta-line">Bundled · Grandfathered<\/div>/.test(rulesTabHTML), 'vendor_skills_dir skill displays missing-trigger Bundled grandfathered skill');
  assert(!rulesTabHTML.includes('config_dir') && !rulesTabHTML.includes('knowledge_dir') && !rulesTabHTML.includes('vendor_skills_dir'), 'Rules & Hygiene UI never leaks raw config_dir, knowledge_dir, or vendor_skills_dir enums');
  assert(rulesTabHTML.includes('class="lint-callout err">rules/bad.md [stale_term] Forbidden term found</div>'), 'hygiene lint renders error callout');
  assert(rulesTabHTML.includes('class="lint-callout">skills/legacy-helper.md [trigger_cue] Missing trigger description</div>'), 'hygiene lint renders warning callout');
  assert(rulesTabHTML.includes('deprecated-tool') && rulesTabHTML.includes('legacy-helper'), 'hygiene flags render stale terms and grandfathered skills');

  clickAction({ action: 'edit-owner-profile' });
  assert(getEl('knowledge-host').innerHTML.includes('id="knowledge-owner-textarea"'), 'edit-owner-profile opens textarea');
  const newOwnerText = '# Updated Owner Profile\nAlways verify exact outputs.';
  getEl('knowledge-owner-textarea').value = newOwnerText;
  inputHandlers.forEach(fn => fn({ target: { id: 'knowledge-owner-textarea', value: newOwnerText } }));
  assert.strictEqual(getEl('owner-token-live').textContent, Math.ceil(newOwnerText.length / 4) + ' / 800', 'live token budget meter updates on owner profile input');
  clickAction({ action: 'save-owner-profile' });
  await flush(14);
  const ownerPut = calls.find(c => c.method === 'PUT' && c.url === '/api/v1/knowledge/owner-profile');
  assert(ownerPut && ownerPut.body && ownerPut.body.content === newOwnerText, 'save-owner-profile PUTs updated content');
  assert(getEl('toast').innerHTML.includes('Owner profile saved') && getEl('knowledge-host').innerHTML.includes('Updated Owner Profile'), 'updated OWNER_PROFILE.md rendered with toast');

  clickAction({ action: 'toggle-add-rule' });
  assert(getEl('knowledge-host').innerHTML.includes('id="knowledge-new-rule-name"') && getEl('knowledge-host').innerHTML.includes('id="knowledge-new-rule-content"'), 'toggle-add-rule opens new rule form');
  // Empty submit-new-rule must fire 0 network calls and never leak placeholder text (e.g. testing-discipline).
  const callsBeforeEmptyRule = calls.length;
  clickAction({ action: 'submit-new-rule' });
  await flush(6);
  assert.strictEqual(calls.length, callsBeforeEmptyRule, 'empty submit-new-rule fires 0 network calls');
  assert(getEl('toast').classList.contains('err') && getEl('toast').innerHTML.includes('Enter both a rule name and rule content.'), 'empty submit-new-rule displays validation error toast');
  assert(!getEl('toast').innerHTML.includes('testing-discipline') && !getEl('toast').innerHTML.includes('e.g.') && !getEl('toast').innerHTML.includes('Write clear, actionable guidelines'), 'empty submit-new-rule error toast does not contain placeholder text');
  getEl('knowledge-new-rule-name').value = 'draft-only-name';
  getEl('knowledge-new-rule-content').value = '   ';
  clickAction({ action: 'submit-new-rule' });
  await flush(6);
  assert.strictEqual(calls.length, callsBeforeEmptyRule, 'whitespace-only rule content fires 0 network calls');
  assert(!getEl('toast').innerHTML.includes('testing-discipline') && !getEl('toast').innerHTML.includes('e.g.'), 'partial-empty submit-new-rule error toast does not contain placeholder text');

  getEl('knowledge-new-rule-name').value = 'verify-exact-outputs';
  getEl('knowledge-new-rule-content').value = 'Always verify exact outputs in tests.';
  clickAction({ action: 'submit-new-rule' });
  await flush(14);
  const createRulePut = calls.find(c => c.method === 'PUT' && c.url === '/api/v1/knowledge/rules/verify-exact-outputs');
  assert(createRulePut && createRulePut.body.content === 'Always verify exact outputs in tests.', 'submit-new-rule PUTs /api/v1/knowledge/rules/verify-exact-outputs');
  const createdRuleHTML = getEl('knowledge-host').innerHTML;
  assert(getEl('toast').innerHTML.includes('Rule saved') && /data-rule-name="verify-exact-outputs"[\s\S]*?<span>verify-exact-outputs<\/span>\s*<span class="status-pill ok">Custom<\/span>/.test(createdRuleHTML), 'created knowledge_dir rule rendered with Custom pill and toast');
  assert(!createdRuleHTML.includes('config_dir') && !createdRuleHTML.includes('knowledge_dir') && !createdRuleHTML.includes('vendor_skills_dir'), 'created rule view never leaks raw backend source enum strings');

  clickAction({ action: 'edit-rule', name: 'verify-exact-outputs' });
  assert(getEl('knowledge-host').innerHTML.includes('id="knowledge-edit-rule-content"'), 'edit-rule opens rule edit textarea');
  getEl('knowledge-edit-rule-content').value = 'Always verify exact outputs in every test suite.';
  clickAction({ action: 'save-rule-edit', name: 'verify-exact-outputs' });
  await flush(14);
  const rulePuts = calls.filter(c => c.method === 'PUT' && c.url === '/api/v1/knowledge/rules/verify-exact-outputs');
  assert.strictEqual(rulePuts.length, 2, 'save-rule-edit sends second PUT for rule update');
  assert.strictEqual(rulePuts[1].body.content, 'Always verify exact outputs in every test suite.', 'save-rule-edit PUTs updated rule content');

  const delRuleTarget = { dataset: { action: 'delete-rule', name: 'verify-exact-outputs', armed: '0' }, classList: makeClassList(), innerHTML: '' };
  const ruleDeletesBefore = calls.filter(c => c.method === 'DELETE' && c.url.startsWith('/api/v1/knowledge/rules/')).length;
  clickActionEl(delRuleTarget);
  await flush(6);
  assert.strictEqual(delRuleTarget.dataset.armed, '1', '1st delete-rule arms confirmation');
  assert.strictEqual(calls.filter(c => c.method === 'DELETE' && c.url.startsWith('/api/v1/knowledge/rules/')).length, ruleDeletesBefore, '1st delete-rule fires 0 DELETEs');
  clickActionEl(delRuleTarget);
  await flush(14);
  assert(calls.some(c => c.method === 'DELETE' && c.url === '/api/v1/knowledge/rules/verify-exact-outputs'), '2nd delete-rule calls DELETE /api/v1/knowledge/rules/verify-exact-outputs');
  assert(getEl('toast').innerHTML.includes('Rule deleted') && !getEl('knowledge-host').innerHTML.includes('data-rule-name="verify-exact-outputs"'), 'deleted rule removed from DOM with toast');

  // 3. PROFILES VIEW (#profiles-host)
  clickView('profiles');
  await flush(14);
  assert.strictEqual(AceLab.state.view, 'profiles', 'clicking profiles rail switches to profiles view');
  assert.strictEqual(getEl('bnav-more-btn').classList.contains('active'), true, '#bnav-more-btn gets .active on profiles view');
  const profInitHTML = getEl('profiles-host').innerHTML;
  assert(profInitHTML.includes('Active Models') && profInitHTML.includes('data-profile-id="prof-primary"') && profInitHTML.includes('Primary Model (eng-alpha)'), 'Profiles view renders 1:1 active model profile');
  assert(profInitHTML.includes('<details class="profiles-rail-group">') && !profInitHTML.includes('<details class="profiles-rail-group" open>'), 'Base Templates group is collapsed by default');
  assert(profInitHTML.includes('Base Templates (1)') && profInitHTML.includes('data-profile-id="base-coding"'), 'Base Templates group lists base-coding template');
  const initSaveMatch = profInitHTML.match(/<button[^>]*data-action="profile-save"[^>]*>/);
  assert(initSaveMatch && /\bdisabled\b/.test(initSaveMatch[0]), 'Save button is disabled when profile has no unsaved edits');
  assert(!profInitHTML.includes('data-action="profile-reset"'), 'Reset button hidden when profile is not overridden');

  const profPatchesBefore = calls.filter(c => c.method === 'PATCH' && c.url.startsWith('/api/v1/profiles/')).length;
  clickAction({ action: 'profile-save' }, { disabled: true });
  await flush(6);
  assert.strictEqual(calls.filter(c => c.method === 'PATCH' && c.url.startsWith('/api/v1/profiles/')).length, profPatchesBefore, 'disabled profile-save sends 0 PATCH requests');

  // Setting handoff_threshold_pct = 0 must not be coerced to 75; profile-save must fire 0 PATCH requests and set state.profileSaveError.
  inputHandlers.forEach(fn => fn({ target: { dataset: { profileField: 'context_policy.handoff_threshold_pct' }, type: 'number', value: '0' } }));
  assert.strictEqual(AceLab.state.profileDirty, true, 'setting handoff_threshold_pct=0 marks profileDirty=true');
  assert.strictEqual(AceLab.state.profileDraft.context_policy.handoff_threshold_pct, 0, 'handoff_threshold_pct=0 preserved in profileDraft without coercion to 75');
  clickAction({ action: 'profile-save' });
  await flush(6);
  assert.strictEqual(calls.filter(c => c.method === 'PATCH' && c.url.startsWith('/api/v1/profiles/')).length, profPatchesBefore, 'profile-save with handoff_threshold_pct=0 fires 0 PATCH requests');
  assert.strictEqual(AceLab.state.profileSaveState, 'error', 'profile-save with handoff_threshold_pct=0 sets profileSaveState=error');
  assert(typeof AceLab.state.profileSaveError === 'string' && AceLab.state.profileSaveError.includes('1 and 99'), 'profile-save with handoff_threshold_pct=0 sets state.profileSaveError');
  assert(getEl('toast').classList.contains('err') && getEl('toast').innerHTML.includes('1 and 99'), 'profile-save with handoff_threshold_pct=0 shows error toast');
  const zeroHandoffHTML = getEl('profiles-host').innerHTML;
  assert(zeroHandoffHTML.includes('class="profile-note err" role="alert"') && zeroHandoffHTML.includes('data-profile-field="context_policy.handoff_threshold_pct" value="0"'), 'rendered profile editor shows validation error and preserves value="0" without coercing to 75');

  inputHandlers.forEach(fn => fn({ target: { dataset: { profileField: 'context_policy.handoff_threshold_pct' }, type: 'number', value: '82' } }));
  assert.strictEqual(AceLab.state.profileDirty, true, 'editing profile numeric field marks profileDirty=true');
  assert.strictEqual(AceLab.state.profileDraft.context_policy.handoff_threshold_pct, 82, 'profileDraft handoff_threshold_pct updated to 82');
  const dirtyBarSaveMatch = getEl('profile-save-bar').innerHTML.match(/<button[^>]*data-action="profile-save"[^>]*>/);
  assert(dirtyBarSaveMatch && !/\bdisabled\b/.test(dirtyBarSaveMatch[0]), 'Save button enables immediately on field mutation');

  clickAction({ action: 'profile-seg', profileField: 'workflow_policy.review_strictness', val: 'mandatory' });
  const dirtyProfHTML = getEl('profiles-host').innerHTML;
  const dirtyProfSaveMatch = dirtyProfHTML.match(/<button[^>]*data-action="profile-save"[^>]*>/);
  assert(dirtyProfSaveMatch && !/\bdisabled\b/.test(dirtyProfSaveMatch[0]) && dirtyProfHTML.includes('Unsaved changes'), 'Save button enabled with Unsaved changes indicator');

  clickAction({ action: 'profile-save' });
  await flush(14);
  const profPatch = calls.find(c => c.method === 'PATCH' && c.url === '/api/v1/profiles/prof-primary');
  assert(profPatch && profPatch.body.context_policy.handoff_threshold_pct === 82 && profPatch.body.workflow_policy.review_strictness === 'mandatory', 'profile-save PATCHes /api/v1/profiles/prof-primary with mutated fields');
  assert(getEl('toast').innerHTML.includes('Profile changes saved'), 'profile-save shows toast');
  const savedProfHTML = getEl('profiles-host').innerHTML;
  assert(savedProfHTML.includes('Customized') && savedProfHTML.includes('data-action="profile-reset"'), 'saved profile displays Customized pill and Reset button');
  const savedBtnMatch = savedProfHTML.match(/<button[^>]*data-action="profile-save"[^>]*>/);
  assert(savedBtnMatch && /\bdisabled\b/.test(savedBtnMatch[0]), 'Save button disables again after save');

  clickAction({ action: 'profile-reset' });
  await flush(14);
  assert(calls.some(c => c.method === 'DELETE' && c.url === '/api/v1/profiles/prof-primary/override'), 'profile-reset calls DELETE /api/v1/profiles/prof-primary/override');
  assert(getEl('toast').innerHTML.includes('Profile reset to config defaults'), 'profile-reset shows toast');
  assert.strictEqual(AceLab.state.profileDraft.context_policy.handoff_threshold_pct, 75, 'profile-reset restores baseline handoff_threshold_pct');
  assert(!getEl('profiles-host').innerHTML.includes('data-action="profile-reset"'), 'Reset button hides after override reset');

  // P2-1: in-flight profile save preserves saving state across mutations and profile switches.
  let releaseProfilePatch = null;
  env.backend.profilePatchDefer = () => new Promise((resolve) => { releaseProfilePatch = resolve; });
  inputHandlers.forEach(fn => fn({ target: { dataset: { profileField: 'context_policy.handoff_threshold_pct' }, type: 'number', value: '84' } }));
  clickAction({ action: 'profile-save' });
  await flush(4);
  assert.strictEqual(AceLab.state.profileSaveState, 'saving', 'in-flight profile-save sets profileSaveState=saving');
  assert(typeof releaseProfilePatch === 'function', 'profile-save PATCH is in flight');

  // Attempting toggle, seg, or field mutations while save is in flight must not clear saving state or mutate draft.
  clickAction({ action: 'profile-toggle', profileField: 'edit_strategy.block_shell_file_mutation' });
  clickAction({ action: 'profile-seg', profileField: 'workflow_policy.review_strictness', val: 'standard' });
  inputHandlers.forEach(fn => fn({ target: { dataset: { profileField: 'context_policy.handoff_threshold_pct' }, type: 'number', value: '91' } }));
  assert.strictEqual(AceLab.state.profileSaveState, 'saving', 'mutations during in-flight save do not reset profileSaveState to idle');
  assert.strictEqual(AceLab.state.profileDraft.context_policy.handoff_threshold_pct, 84, 'field mutation ignored while save is in flight');
  const inFlightBarSaveMatch = getEl('profile-save-bar').innerHTML.match(/<button[^>]*data-action="profile-save"[^>]*>/);
  assert(inFlightBarSaveMatch && /\bdisabled\b/.test(inFlightBarSaveMatch[0]) && getEl('profile-save-bar').innerHTML.includes('Saving…'), 'save bar remains Saving… with disabled Save button during in-flight save');

  // Switching to another profile clears saving state for that profile, and switching back restores saving state.
  clickAction({ action: 'select-profile', profileId: 'base-coding' });
  assert.strictEqual(AceLab.state.selectedProfileId, 'base-coding', 'select-profile switches to base-coding while prof-primary save is in flight');
  assert.strictEqual(AceLab.state.profileSaveState, 'idle', 'select-profile sets profileSaveState=idle for non-saving profile');
  clickAction({ action: 'select-profile', profileId: 'prof-primary' });
  assert.strictEqual(AceLab.state.selectedProfileId, 'prof-primary', 'select-profile switches back to in-flight prof-primary');
  assert.strictEqual(AceLab.state.profileSaveState, 'saving', 'select-profile restores profileSaveState=saving for in-flight profile');
  const returnedSavingHTML = getEl('profiles-host').innerHTML;
  const returnedSaveBtnMatch = returnedSavingHTML.match(/<button[^>]*data-action="profile-save"[^>]*>/);
  assert(returnedSaveBtnMatch && /\bdisabled\b/.test(returnedSaveBtnMatch[0]) && returnedSavingHTML.includes('Saving…'), 'returning to in-flight profile renders disabled Save button and Saving…');

  env.backend.profilePatchDefer = null;
  releaseProfilePatch();
  await flush(14);
  assert.strictEqual(AceLab.state.profileSaveState, 'saved', 'resolving in-flight save transitions profileSaveState to saved');
  assert.strictEqual(AceLab.state.profileDirty, false, 'resolving in-flight save clears profileDirty');
  assert(getEl('profiles-host').innerHTML.includes('Customized'), 'resolving in-flight save renders Customized badge');
  clickAction({ action: 'profile-reset' });
  await flush(14);
  assert.strictEqual(AceLab.state.profileDraft.context_policy.handoff_threshold_pct, 75, 'cleanup reset restores prof-primary baseline');

  // P1-1: unsaved profile edits (state.profileDirty=true) or focused form controls inside #profiles-host
  // must prevent loadOps(), loadProfiles(), and WS settings_updated from overwriting #profiles-host.innerHTML.
  const ws = env.getWS();
  assert(ws && typeof ws.emitMessage === 'function', 'WS client connected for settings_updated regression test');

  inputHandlers.forEach(fn => fn({ target: { dataset: { profileField: 'context_policy.handoff_threshold_pct' }, type: 'number', value: '88' } }));
  assert.strictEqual(AceLab.state.profileDirty, true, 'P1-1 dirty setup sets profileDirty=true');
  const profRendersBeforeDirty = getEl('profiles-host')._innerHTMLSetCount;
  const profHTMLBeforeDirty = getEl('profiles-host').innerHTML;
  await AceLab.loadOps();
  await flush(8);
  assert.strictEqual(getEl('profiles-host')._innerHTMLSetCount, profRendersBeforeDirty, 'loadOps() does not overwrite #profiles-host.innerHTML when profileDirty=true');
  await AceLab.loadProfiles();
  await flush(8);
  assert.strictEqual(getEl('profiles-host')._innerHTMLSetCount, profRendersBeforeDirty, 'loadProfiles() does not overwrite #profiles-host.innerHTML when profileDirty=true');
  env.backend.settingsRevision++;
  ws.emitMessage({
    type: 'event',
    seq: 0,
    kind: 'settings_updated',
    payload: JSON.stringify({ revision: env.backend.settingsRevision, settings: env.backend.settings })
  });
  await flush(14);
  assert.strictEqual(AceLab.state.settingsRevision, env.backend.settingsRevision, 'WS settings_updated frame was processed while profileDirty=true');
  assert.strictEqual(getEl('profiles-host')._innerHTMLSetCount, profRendersBeforeDirty, 'WS settings_updated does not overwrite #profiles-host.innerHTML when profileDirty=true');
  assert.strictEqual(getEl('profiles-host').innerHTML, profHTMLBeforeDirty, '#profiles-host.innerHTML preserved byte-for-byte across loadOps/loadProfiles/WS settings_updated while dirty');
  assert.strictEqual(AceLab.state.profileDraft.context_policy.handoff_threshold_pct, 88, 'unsaved profileDraft value preserved across background refreshes');
  clickAction({ action: 'profile-discard' });
  assert.strictEqual(AceLab.state.profileDirty, false, 'profile-discard clears profileDirty before focused-control check');

  const focusedProfileInput = makeEl('profile-focus-probe', 'input');
  focusedProfileInput.closest = (sel) => sel === '#profiles-host' ? getEl('profiles-host') : null;
  env.ctx.document.activeElement = focusedProfileInput;
  assert.strictEqual(AceLab.hasActiveInlineEditor('profiles'), true, 'focused input inside #profiles-host marks inline editor active');
  const profRendersBeforeFocus = getEl('profiles-host')._innerHTMLSetCount;
  const profHTMLBeforeFocus = getEl('profiles-host').innerHTML;
  await AceLab.loadOps();
  await flush(8);
  assert.strictEqual(getEl('profiles-host')._innerHTMLSetCount, profRendersBeforeFocus, 'loadOps() does not overwrite #profiles-host.innerHTML when a control inside #profiles-host is focused');
  await AceLab.loadProfiles();
  await flush(8);
  assert.strictEqual(getEl('profiles-host')._innerHTMLSetCount, profRendersBeforeFocus, 'loadProfiles() does not overwrite #profiles-host.innerHTML when a control inside #profiles-host is focused');
  env.backend.settingsRevision++;
  ws.emitMessage({
    type: 'event',
    seq: 0,
    kind: 'settings_updated',
    payload: JSON.stringify({ revision: env.backend.settingsRevision, settings: env.backend.settings })
  });
  await flush(14);
  assert.strictEqual(AceLab.state.settingsRevision, env.backend.settingsRevision, 'WS settings_updated frame was processed while #profiles-host control focused');
  assert.strictEqual(getEl('profiles-host')._innerHTMLSetCount, profRendersBeforeFocus, 'WS settings_updated does not overwrite #profiles-host.innerHTML when a control inside #profiles-host is focused');
  assert.strictEqual(getEl('profiles-host').innerHTML, profHTMLBeforeFocus, '#profiles-host.innerHTML preserved byte-for-byte across loadOps/loadProfiles/WS settings_updated while focused');
  env.ctx.document.activeElement = null;
  assert.strictEqual(AceLab.hasActiveInlineEditor('profiles'), false, 'clearing activeElement marks profiles inline editor inactive');
  await AceLab.loadProfiles();
  await flush(8);
  assert.strictEqual(getEl('profiles-host')._innerHTMLSetCount, profRendersBeforeFocus + 1, 'loadProfiles() resumes rendering #profiles-host once editor is neither dirty nor focused');

  clickAction({ action: 'profiles-subtab', subtab: 'engines' });
  const enginesHTML = getEl('profiles-host').innerHTML;
  assert(enginesHTML.includes('Engines &amp; Role Audits') && enginesHTML.includes('Active Feature Slot Overrides') && enginesHTML.includes('model-primary'), 'Engines subtab renders heading and slot overrides');
  assert(enginesHTML.includes('eng-alpha') && enginesHTML.includes('Mid-turn steer') && enginesHTML.includes('Session fork: Supported') && enginesHTML.includes('Pre-tool hook: Supported'), 'Engines subtab displays full capability labels for eng-alpha');
  assert(enginesHTML.includes('eng-beta') && enginesHTML.includes('Queue only') && enginesHTML.includes('Session fork: Not supported') && enginesHTML.includes('Pre-tool hook: Not supported'), 'Engines subtab displays capability labels for eng-beta');
  assert(enginesHTML.includes('Role Compatibility Audits') && enginesHTML.includes('implementer') && enginesHTML.includes('<span class="status-pill ok">Passed</span>'), 'Engines subtab displays passed role audit');
  assert(enginesHTML.includes('reviewer') && enginesHTML.includes('<span class="status-pill warn">Warning</span>') && enginesHTML.includes('Engine lacks pre-tool hook'), 'Engines subtab displays warning role audit');
  clickAction({ action: 'profiles-subtab', subtab: 'profiles' });

  // 4. PHONE MORE MENU, QUICK PALETTE & EN/JA LOCALIZATION
  AceLab.switchView('settings');
  await flush(10);
  assert.strictEqual(getEl('bnav-more-btn').classList.contains('active'), true, '#bnav-more-btn gets .active on settings view');
  AceLab.switchView('chat');
  assert.strictEqual(getEl('bnav-more-btn').classList.contains('active'), false, '#bnav-more-btn removes .active on chat view');

  clickAction({ action: 'open-more-nav' });
  const popHost = getEl('popover-host');
  assert.strictEqual(popHost.hidden, false, 'open-more-nav opens #popover-host');
  assert.strictEqual(AceLab.state.popover.kind, 'more-nav', 'popover kind is more-nav');
  assert(popHost.innerHTML.includes('data-action="more-nav-select" data-view="knowledge"') && popHost.innerHTML.includes('>Knowledge<'), 'More menu includes Knowledge item');
  assert(popHost.innerHTML.includes('data-action="more-nav-select" data-view="profiles"') && popHost.innerHTML.includes('>Profiles<'), 'More menu includes Profiles item');
  assert(popHost.innerHTML.includes('data-action="more-nav-select" data-view="settings"') && popHost.innerHTML.includes('>Settings<'), 'More menu includes Settings item');

  clickAction({ action: 'more-nav-select', view: 'knowledge' });
  await flush(10);
  assert.strictEqual(popHost.hidden, true, 'more-nav-select closes popover');
  assert.strictEqual(AceLab.state.view, 'knowledge', 'more-nav-select switches to selected view');

  await AceLab.openModal('palette');
  const paletteHTML = getEl('modal-box').innerHTML;
  assert(paletteHTML.includes('data-action="palette-cmd" data-cmd="tasks"') && paletteHTML.includes('Open Scheduled Tasks'), 'Quick Palette includes tasks command');
  assert(paletteHTML.includes('data-action="palette-cmd" data-cmd="knowledge"') && paletteHTML.includes('Open Knowledge'), 'Quick Palette includes knowledge command');
  assert(paletteHTML.includes('data-action="palette-cmd" data-cmd="profiles"') && paletteHTML.includes('Open Model Profiles'), 'Quick Palette includes profiles command');

  clickAction({ action: 'palette-cmd', cmd: 'tasks' });
  assert.strictEqual(AceLab.state.view, 'tasks', 'palette tasks command switches to tasks view');
  assert.strictEqual(AceLab.state.modalKind, null, 'palette tasks command closes modal');
  await AceLab.openModal('palette');
  clickAction({ action: 'palette-cmd', cmd: 'knowledge' });
  assert.strictEqual(AceLab.state.view, 'knowledge', 'palette knowledge command switches to knowledge view');
  await AceLab.openModal('palette');
  clickAction({ action: 'palette-cmd', cmd: 'profiles' });
  assert.strictEqual(AceLab.state.view, 'profiles', 'palette profiles command switches to profiles view');

  // Dynamic I18N preservation (P0-1): set active session & project filter, then switch ui_language via patchSettings
  // and verify active views re-render in place without clobbering #hdr-title or #project-filter-label.
  AceLab.state.draft = null;
  AceLab.state.currentSessionId = 'sess-active-1';
  AceLab.state.currentSession = {
    id: 'sess-active-1',
    title: 'Release Triage Session',
    primary_project_id: 'proj-alpha',
    monogram: 'ALP',
    display_name: 'Alpha Repo',
    accent_token: 'aqua',
    attention_state: 'idle'
  };
  AceLab.state.projectFilter = 'ALP';
  AceLab.renderHeader();
  AceLab.renderSidebar();
  assert.strictEqual(getEl('hdr-title').textContent, 'Release Triage Session', 'active session title rendered in #hdr-title');
  assert(getEl('project-filter-label').innerHTML.includes('Alpha Repo') && getEl('project-filter-label').textContent === '', 'active project filter rendered in #project-filter-label');
  assert.strictEqual(getEl('hdr-title').hasAttribute('data-i18n'), false, 'index.html #hdr-title must not carry static data-i18n');
  assert.strictEqual(getEl('project-filter-label').hasAttribute('data-i18n'), false, 'index.html #project-filter-label must not carry static data-i18n');

  // Switch to Tasks in English, then patch ui_language=ja and assert in-place re-render without calling switchView again.
  AceLab.switchView('tasks');
  await flush(10);
  assert(getEl('tasks-host').innerHTML.includes('Scheduled Tasks'), 'Tasks view renders English heading before locale switch');

  await AceLab.patchSettings({ ui_language: 'ja' });
  await flush(10);
  assert.strictEqual(AceLab.resolveEffectiveLocale(AceLab.state.settings.ui_language), 'ja', 'effective locale switches to ja');
  assert.strictEqual(getEl('bnav-sessions-label').textContent, 'セッション', 'static data-i18n chrome updates to Japanese');
  assert.strictEqual(getEl('hdr-title').textContent, 'Release Triage Session', 'patchSettings({ui_language:"ja"}) preserves active session #hdr-title instead of clobbering to New draft');
  assert(getEl('project-filter-label').innerHTML.includes('Alpha Repo') && getEl('project-filter-label').textContent === '' && !getEl('project-filter-label').innerHTML.includes('All projects') && !getEl('project-filter-label').innerHTML.includes('すべてのプロジェクト'), 'patchSettings({ui_language:"ja"}) preserves active #project-filter-label instead of clobbering to All projects');

  const jaTasksHTML = getEl('tasks-host').innerHTML;
  assert(jaTasksHTML.includes('定期タスク') && jaTasksHTML.includes('メンテナンス GC を実行') && jaTasksHTML.includes('タスク総数'), 'Tasks view re-renders in place to Japanese on patchSettings({ui_language:"ja"})');

  // Non-locale settings patch also runs applyLanguageToDOM without refreshLocalizedViews; dynamic chrome must stay intact.
  await AceLab.patchSettings({ code_wrap: true });
  await flush(8);
  assert.strictEqual(getEl('hdr-title').textContent, 'Release Triage Session', 'non-locale patchSettings preserves #hdr-title');
  assert(getEl('project-filter-label').innerHTML.includes('Alpha Repo') && getEl('project-filter-label').textContent === '', 'non-locale patchSettings preserves #project-filter-label');

  AceLab.switchView('knowledge', { subtab: 'proposals' });
  await flush(10);
  const jaKnowledgeProposalsHTML = getEl('knowledge-host').innerHTML;
  assert(jaKnowledgeProposalsHTML.includes('ナレッジ') && jaKnowledgeProposalsHTML.includes('提案') && jaKnowledgeProposalsHTML.includes('ファクト') && jaKnowledgeProposalsHTML.includes('ルールと衛生') && jaKnowledgeProposalsHTML.includes('振り返り抽出'), 'Knowledge proposals view renders Japanese headings when ui_language=ja');

  clickAction({ action: 'knowledge-subtab', subtab: 'facts' });
  assert(getEl('knowledge-host').innerHTML.includes('グローバルファクト'), 'Knowledge facts subtab renders Japanese heading');
  clickAction({ action: 'knowledge-subtab', subtab: 'rules' });
  const jaKnowledgeRulesHTML = getEl('knowledge-host').innerHTML;
  assert(jaKnowledgeRulesHTML.includes('オーナープロファイル') && jaKnowledgeRulesHTML.includes('常駐ルール'), 'Knowledge rules subtab renders Japanese headings');
  assert(!jaKnowledgeRulesHTML.includes('config_dir') && !jaKnowledgeRulesHTML.includes('knowledge_dir') && !jaKnowledgeRulesHTML.includes('vendor_skills_dir'), 'Japanese Knowledge rules view never leaks raw backend source enums');

  // Verify Knowledge view re-renders in place back to English while preserving #hdr-title and #project-filter-label.
  await AceLab.patchSettings({ ui_language: 'en' });
  await flush(10);
  assert(getEl('knowledge-host').innerHTML.includes('Standing Rules') && getEl('knowledge-host').innerHTML.includes('Owner Profile'), 'Knowledge view re-renders in place to English on patchSettings({ui_language:"en"})');
  assert.strictEqual(getEl('hdr-title').textContent, 'Release Triage Session', 'switching back to en preserves #hdr-title');
  assert(getEl('project-filter-label').innerHTML.includes('Alpha Repo') && getEl('project-filter-label').textContent === '', 'switching back to en preserves #project-filter-label');

  // Switch to Profiles in English, then patch ui_language=ja and verify in-place Japanese re-render.
  AceLab.switchView('profiles');
  await flush(10);
  assert(getEl('profiles-host').innerHTML.includes('Active Models'), 'Profiles view renders English before in-place ja switch');
  await AceLab.patchSettings({ ui_language: 'ja' });
  await flush(10);
  const jaProfilesHTML = getEl('profiles-host').innerHTML;
  assert(jaProfilesHTML.includes('動作プロファイル') && jaProfilesHTML.includes('エンジンとロール監査') && jaProfilesHTML.includes('使用中のモデル') && jaProfilesHTML.includes('ベーステンプレート') && jaProfilesHTML.includes('ファイル編集と安全性'), 'Profiles view re-renders in place to Japanese on patchSettings({ui_language:"ja"})');
  assert.strictEqual(getEl('hdr-title').textContent, 'Release Triage Session', 'Profiles in-place ja switch preserves #hdr-title');
  assert(getEl('project-filter-label').innerHTML.includes('Alpha Repo') && getEl('project-filter-label').textContent === '', 'Profiles in-place ja switch preserves #project-filter-label');

  clickAction({ action: 'open-more-nav' });
  assert(getEl('popover-host').innerHTML.includes('ナレッジ') && getEl('popover-host').innerHTML.includes('プロファイル') && getEl('popover-host').innerHTML.includes('設定'), 'Phone More menu renders Japanese labels when ui_language=ja');

  // Quick Palette JA chrome & live command filtering (P1-8).
  await AceLab.openModal('palette');
  const jaPaletteHTML = getEl('modal-box').innerHTML;
  assert(jaPaletteHTML.includes('クイックパレット (Ctrl+K)'), 'Quick Palette renders Japanese title under ja');
  assert(jaPaletteHTML.includes('placeholder="セッションやコマンドを検索…"'), 'Quick Palette renders Japanese search placeholder under ja');
  assert(jaPaletteHTML.includes('アーカイブ済みも検索に含める') && jaPaletteHTML.includes('フローワーカーセッションを非表示'), 'Quick Palette renders Japanese checkbox labels under ja');
  assert(jaPaletteHTML.includes('コマンド') && jaPaletteHTML.includes('モデルプロファイルを開く'), 'Quick Palette renders Japanese commands heading and labels under ja');

  const paletteCmdBtns = getEl('modal-box').querySelectorAll('[data-action="palette-cmd"]');
  assert(paletteCmdBtns.length >= 10, 'Quick Palette renders command buttons for live filtering');
  getEl('palette-search').value = 'profiles';
  inputHandlers.forEach(fn => fn({ target: getEl('palette-search') }));
  await flush(10);
  const profilesCmdBtn = paletteCmdBtns.find(b => b.dataset.cmd === 'profiles');
  assert(profilesCmdBtn && profilesCmdBtn.hidden === false, 'typing "profiles" into #palette-search keeps data-cmd="profiles" visible');
  const unrelatedPaletteBtns = paletteCmdBtns.filter(b => b.dataset.cmd !== 'profiles');
  assert(unrelatedPaletteBtns.length > 0 && unrelatedPaletteBtns.every(b => b.hidden === true), 'typing "profiles" into #palette-search hides all unrelated palette-cmd buttons');
  assert.strictEqual(getEl('palette-commands-label').hidden, false, 'COMMANDS section label stays visible when matching command exists');
  assert(getEl('palette-sessions').innerHTML.includes('一致するセッションがありません。'), 'Quick Palette renders Japanese empty sessions state under ja');

  getEl('palette-search').value = 'no-matching-palette-cmd';
  inputHandlers.forEach(fn => fn({ target: getEl('palette-search') }));
  await flush(10);
  assert(paletteCmdBtns.every(b => b.hidden === true), 'non-matching palette query hides all palette-cmd buttons');
  assert.strictEqual(getEl('palette-commands-label').hidden, true, 'COMMANDS section label hides when 0 commands match');

  getEl('palette-search').value = '';
  inputHandlers.forEach(fn => fn({ target: getEl('palette-search') }));
  await flush(10);
  assert(paletteCmdBtns.every(b => b.hidden === false), 'clearing #palette-search restores visibility of all palette-cmd buttons');
  assert.strictEqual(getEl('palette-commands-label').hidden, false, 'clearing #palette-search restores COMMANDS section label');
  process.exit(0);
})().catch(err => { console.error(err); process.exit(1); });
`
	harnessPath := filepath.Join(tmpDir, "tasks_knowledge_profiles_overhaul_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write tasks_knowledge_profiles_overhaul_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath, indexPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA Tasks/Knowledge/Profiles overhaul test failed: %v\n%s", cerr, string(out))
	}
}

func TestEmbeddedSPAInterleavedProseAndActiveWorkerStatus(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()
	tmpDir := t.TempDir()
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, rerr := fs.ReadFile(staticFS, scriptRel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, rerr)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if merr := os.MkdirAll(filepath.Dir(dst), 0o700); merr != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, merr)
		}
		if werr := os.WriteFile(dst, jsBytes, 0o600); werr != nil {
			t.Fatalf("write %s: %v", scriptRel, werr)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const scriptFiles = process.argv.slice(2);

function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}

function makeEl(id, tag = 'div') {
  const attrs = new Map();
  const elListeners = {};
  let htmlVal = '';
  let htmlWrites = 0;
  return {
    id, tagName: tag.toUpperCase(), value: '', textContent: '', hidden: false,
    disabled: false, isConnected: true, style: { setProperty() {} }, dataset: {}, scrollTop: 0, scrollHeight: 400, clientHeight: 400,
    classList: makeClassList(), className: '',
    get innerHTML() { return htmlVal; },
    set innerHTML(v) { htmlVal = String(v); htmlWrites++; },
    _setMountedHTML(v) { htmlVal = String(v); },
    get _htmlWrites() { return htmlWrites; },
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    hasAttribute(k) { return attrs.has(k); },
    addEventListener(ev, fn) { elListeners[ev] = elListeners[ev] || []; elListeners[ev].push(fn); },
    removeEventListener() {},
    dispatch(ev, payload) { (elListeners[ev] || []).forEach(fn => fn(payload || {})); },
    focus() { if (ctx && ctx.document) ctx.document.activeElement = this; },
    select() {}, click() { (elListeners.click || []).forEach(fn => fn({ currentTarget: this, target: this })); },
    contains(other) { return other === this; },
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 0, right: 276, top: 0, bottom: 100, width: 276, height: 100 }; },
    scrollIntoView() {}
  };
}

function makeDeferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

const elements = new Map();
const getEl = (id) => {
  if (!elements.has(id)) elements.set(id, makeEl(id));
  return elements.get(id);
};

// Track live child button identity and firstChild on #popover-host for P1-1 and P1-4 assertions.
const popoverHost = getEl('popover-host');
popoverHost.firstChild = null;
const popoverChildren = { stopAllBtn: null, stopSpecific: new Map() };
const origPopoverDesc = Object.getOwnPropertyDescriptor(popoverHost, 'innerHTML');
Object.defineProperty(popoverHost, 'innerHTML', {
  get() { return origPopoverDesc.get.call(popoverHost); },
  set(v) {
    const raw = String(v);
    if (popoverChildren.stopAllBtn) popoverChildren.stopAllBtn.isConnected = false;
    for (const prevBtn of popoverChildren.stopSpecific.values()) prevBtn.isConnected = false;
    popoverChildren.stopAllBtn = null;
    popoverChildren.stopSpecific.clear();
    origPopoverDesc.set.call(popoverHost, raw);
    popoverHost.firstChild = raw.length > 0 ? { nodeType: 1 } : null;
    const stopAllMatch = raw.match(/<button([^>]*id="stop-all-btn"[^>]*)>([\s\S]*?)<\/button>/);
    if (stopAllMatch) {
      const btn = makeEl('stop-all-btn', 'button');
      btn.dataset = { action: 'stop-all' };
      btn.setAttribute('data-action', 'stop-all');
      btn.disabled = /\bdisabled\b/.test(stopAllMatch[1]);
      btn.textContent = stopAllMatch[2].replace(/<[^>]+>/g, '');
      popoverChildren.stopAllBtn = btn;
      elements.set('stop-all-btn', btn);
    } else {
      elements.delete('stop-all-btn');
    }
    const specRe = /<button([^>]*data-action="stop-specific"[^>]*)>([\s\S]*?)<\/button>/g;
    let m;
    while ((m = specRe.exec(raw)) !== null) {
      const attrsStr = m[1];
      const sidMatch = attrsStr.match(/data-sid="([^"]+)"/);
      if (!sidMatch) continue;
      const btn = makeEl('stop-specific-' + sidMatch[1], 'button');
      btn.dataset = { action: 'stop-specific', sid: sidMatch[1] };
      btn.setAttribute('data-action', 'stop-specific');
      btn.setAttribute('data-sid', sidMatch[1]);
      btn.disabled = /\bdisabled\b/.test(attrsStr);
      btn.textContent = m[2].replace(/<[^>]+>/g, '');
      popoverChildren.stopSpecific.set(sidMatch[1], btn);
    }
  }
});
popoverHost.contains = (other) => {
  if (!other) return false;
  if (other === popoverHost) return true;
  if (other === popoverChildren.stopAllBtn) return true;
  for (const b of popoverChildren.stopSpecific.values()) {
    if (b === other) return true;
  }
  return false;
};
popoverHost.querySelector = (sel) => {
  if (sel === '#stop-all-btn') return popoverChildren.stopAllBtn;
  const sm = sel.match(/^\[data-action="stop-specific"\]\[data-sid="([^"]+)"\]$/);
  if (sm) return popoverChildren.stopSpecific.get(sm[1]) || null;
  return null;
};

const liveSlots = {
  meta: makeEl('slot-meta'),
  starting: makeEl('slot-starting'),
  trace: makeEl('slot-trace'),
  prose: makeEl('slot-prose'),
  post: makeEl('slot-post')
};
const liveNode = getEl('live-turn-node');
let liveSlotsMounted = false;
const origLiveDesc = Object.getOwnPropertyDescriptor(liveNode, 'innerHTML');
Object.defineProperty(liveNode, 'innerHTML', {
  get() { return origLiveDesc.get.call(liveNode); },
  set(v) {
    const raw = String(v);
    origLiveDesc.set.call(liveNode, raw);
    liveSlotsMounted = raw.includes('data-live-slot="trace"');
    if (liveSlotsMounted) {
      const extractSlot = (name, nextMarker) => {
        const startTag = 'data-live-slot="' + name + '">';
        const s = raw.indexOf(startTag);
        if (s < 0) return '';
        const from = s + startTag.length;
        const e = nextMarker ? raw.indexOf(nextMarker, from) : raw.lastIndexOf('</div>');
        return e < 0 ? '' : raw.slice(from, e).replace(/<\/div>\s*$/, '');
      };
      liveSlots.meta._setMountedHTML(extractSlot('meta', '<div class="live-slot" data-live-slot="starting">'));
      liveSlots.starting._setMountedHTML(extractSlot('starting', '<div class="live-slot" data-live-slot="trace">'));
      liveSlots.trace._setMountedHTML(extractSlot('trace', '<div class="live-slot" data-live-slot="prose">'));
      liveSlots.prose._setMountedHTML(extractSlot('prose', '</div><div class="live-slot live-post-slot" data-live-slot="post">'));
      liveSlots.post._setMountedHTML(extractSlot('post', ''));
    }
  }
});
liveNode.querySelector = (sel) => {
  if (!liveSlotsMounted) return null;
  const m = sel.match(/\[data-live-slot="([^"]+)"\]/);
  return m ? (liveSlots[m[1]] || null) : null;
};

const listeners = {};
const calls = [];
const wsInstances = [];
let pendingTimers = [];
let nextTimer = 1;

const sessionMain = {
  id: 's-1', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
  accent_token: 'aqua', title: 'Main Session', mode: 'act', unattended_mode: false,
  role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', effort: 'high',
  attention_state: 'idle', turn_count: 2, updated_at: 1000
};

let bootstrapHandler = () => ({
  projects: [{ id: 'proj-a', monogram: 'ALP', display_name: 'alpha', accent_token: 'aqua', pinned_rank: 1, session_count: 1, needs_attention_count: 0 }],
  general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
  workers_summary: { warm: 1, max_warm: 2, running: 0 },
  quota: [{ allowed: true, bucket: 'default', remaining_ratio: 0.9, quota_warning: false }],
  offload_leases: [],
  sessions: { needs_attention: [], active_now: [], recent: [Object.assign({}, sessionMain)] },
  active_flows: [{ id: 'f-1', title: 'Build Flow', current_wave: 1, total_waves: 2, status: 'running' }],
  events_delta: [], latest_seq: 20
});

let stopAllActiveWorkers = 2;
let stopAllValidToken = 'tok-stop-all-1';
let stopSessionHandler = null;
let stopAllHandler = null;
let patchSettingsHandler = null;
let sessionDetailHandler = null;
let postMessageHandler = null;
let settingsRevisionCounter = 42;

const ctx = {
  console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
  localStorage: { getItem: () => null, setItem: () => {} },
  navigator: { clipboard: { writeText: async () => {} } },
  WebSocket: class FakeWS {
    constructor(url) { calls.push({ kind: 'ws', url }); this.url = url; this.readyState = 1; this.handlers = {}; wsInstances.push(this); }
    addEventListener(ev, fn) { this.handlers[ev] = this.handlers[ev] || []; this.handlers[ev].push(fn); }
    emit(ev, payload) { (this.handlers[ev] || []).forEach(fn => fn(payload)); }
    close() { this.readyState = 3; this.emit('close', {}); }
  },
  IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
  setTimeout: (fn, ms) => { const id = nextTimer++; pendingTimers.push({ id, fn, ms }); return id; },
  clearTimeout: (id) => { pendingTimers = pendingTimers.filter(t => t.id !== id); },
  setInterval: () => 1, clearInterval: () => {},
  fetch: async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    const body = opts && opts.body;
    calls.push({ kind: 'fetch', method, url, body });
    const makeResp = (status, obj) => ({
      ok: status >= 200 && status < 300, status,
      headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
      json: async () => obj, text: async () => JSON.stringify(obj)
    });
    if (url.startsWith('/api/v1/bootstrap')) {
      const res = await bootstrapHandler(url);
      return res && typeof res.ok === 'boolean' ? res : makeResp(200, res);
    }
    if (url === '/api/v1/ops') {
      return makeResp(200, {
        incidents: [], reversible_facts: [], knowledge_flags: {},
        engine_inspector: {
          engines: { 'eng-1': { Command: 'fake-1', SupportsMidTurnSteer: true } },
          routing: { Roles: { implementer: { Engine: 'eng-1', Model: 'model-a', BehaviorProfile: 'prof-a' } } },
          profiles: { 'prof-a': {} }, audits: {}
        }
      });
    }
    if (url === '/api/v1/settings' && method === 'PATCH') {
      const parsed = JSON.parse(body || '{}');
      if (patchSettingsHandler) return await patchSettingsHandler(parsed, makeResp);
      settingsRevisionCounter++;
      const merged = Object.assign({}, ctx.window.AceLab.state.settings, parsed);
      const effMax = Number(merged.max_warm_workers || 3);
      return makeResp(200, {
        revision: settingsRevisionCounter,
        settings: merged,
        defaults: Object.assign({}, ctx.window.AceLab.state.settings),
        default_chat_model: { engine_id: 'eng-1', model_id: 'model-a', behavior_profile_id: 'prof-a', effort: 'high' },
        feature_slots: [],
        available_models: [],
        system_info: { effective_max_warm_workers: effMax, default_max_warm_workers: 3 }
      });
    }
    if (url.startsWith('/api/v1/sessions/') && url.endsWith('/stop') && method === 'POST') {
      const sid = decodeURIComponent(url.slice('/api/v1/sessions/'.length, -'/stop'.length));
      if (stopSessionHandler) return await stopSessionHandler(sid, makeResp);
      return makeResp(200, { stopped: true, session_id: sid });
    }
    if (url.startsWith('/api/v1/sessions/') && url.endsWith('/messages') && method === 'POST') {
      const sid = decodeURIComponent(url.slice('/api/v1/sessions/'.length, -'/messages'.length));
      const parsed = JSON.parse(body || '{}');
      if (postMessageHandler) return await postMessageHandler(sid, parsed, makeResp);
      return makeResp(200, { delivery: parsed.delivery || 'send', status: 'accepted', event_seq: 120 });
    }
    if (url.startsWith('/api/v1/sessions/') && url.includes('?') && method === 'GET') {
      const sid = decodeURIComponent(url.slice('/api/v1/sessions/'.length, url.indexOf('?')));
      if (sessionDetailHandler) {
        const custom = await sessionDetailHandler(sid, url, makeResp);
        if (custom) return custom;
      }
      return makeResp(200, { session: Object.assign({}, sessionMain, { id: sid }), events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null });
    }
    if (url === '/api/v1/flows?include_graph=true') {
      return makeResp(200, { flows: [{ id: 'f-1', primary_project_id: 'proj-a', origin_session_id: null, title: 'Build Flow', status: 'running', current_wave: 1, total_waves: 2, created_at: 1000, nodes: [], edges: [] }] });
    }
    // Flat flowRunJSON matching server handleGetFlow -> toFlowRunJSON(rv).
    if (url === '/api/v1/flows/f-1') {
      return makeResp(200, { id: 'f-1', primary_project_id: 'proj-a', origin_session_id: null, title: 'Build Flow', status: 'running', current_wave: 1, total_waves: 2, created_at: 1000, nodes: [], edges: [] });
    }
    // Wire contract matching server handleStopAllWorkers: HTTP 202 on arm, { stopped: true, stopped_workers: N } on confirm, HTTP 403 on invalid token.
    if (url === '/api/v1/workers/stop-all' && method === 'POST') {
      const parsed = JSON.parse(body || '{}');
      if (stopAllHandler) return await stopAllHandler(parsed, makeResp);
      if (parsed.arm) {
        return makeResp(202, { confirm_token: stopAllValidToken, expires_in_sec: 30, active_workers: stopAllActiveWorkers });
      }
      if (!parsed.confirm_token || parsed.confirm_token !== stopAllValidToken) {
        return makeResp(403, { error: { code: 'invalid_confirm_token', message: 'confirm_token invalid, expired, or already used' } });
      }
      return makeResp(200, { stopped: true, stopped_workers: stopAllActiveWorkers });
    }
    return makeResp(200, { ok: true });
  },
  location: { protocol: 'http:', host: '127.0.0.1:8080', pathname: '/', hash: '', origin: 'http://127.0.0.1:8080', search: '' },
  history: { replaceState() {}, pushState() {} },
  innerWidth: 1280, innerHeight: 800,
  addEventListener(ev, fn) { listeners[ev] = listeners[ev] || []; listeners[ev].push(fn); },
  matchMedia: () => ({ matches: false, addEventListener() {} }),
  requestAnimationFrame: (fn) => { const id = nextTimer++; pendingTimers.push({ id, fn, ms: 0 }); return id; },
  cancelAnimationFrame: (id) => { pendingTimers = pendingTimers.filter(t => t.id !== id); },
  document: {
    activeElement: null,
    documentElement: { style: { setProperty() {} }, setAttribute() {}, removeAttribute() {} },
    body: { classList: makeClassList(), style: {} },
    getElementById: (id) => getEl(id), querySelector: () => null, querySelectorAll: () => [],
    createElement: (tag) => makeEl('dyn-' + tag, tag),
    addEventListener(ev, fn) { listeners['doc:' + ev] = listeners['doc:' + ev] || []; listeners['doc:' + ev].push(fn); }
  }
};
ctx.window = ctx;
ctx.globalThis = ctx;

vm.createContext(ctx);
for (const filePath of scriptFiles) {
  vm.runInContext(fs.readFileSync(filePath, 'utf8'), ctx, { filename: filePath });
}

async function flush(n = 8) { for (let i = 0; i < n; i++) await Promise.resolve(); }

(async () => {
  const AceLab = ctx.window.AceLab;
  assert(AceLab, 'AceLab namespace loaded');
  (listeners['doc:DOMContentLoaded'] || []).forEach(fn => fn());
  await flush(12);
  await AceLab.selectSession('s-1');
  await flush(10);
  const ws = wsInstances[wsInstances.length - 1];
  assert(ws, 'WebSocket connected');

  function hasLoneSurrogate(str) {
    for (let i = 0; i < str.length; i++) {
      const c = str.charCodeAt(i);
      if (c >= 0xD800 && c <= 0xDBFF) {
        const next = i + 1 < str.length ? str.charCodeAt(i + 1) : 0;
        if (next < 0xDC00 || next > 0xDFFF) return true;
        i++;
      } else if (c >= 0xDC00 && c <= 0xDFFF) {
        return true;
      }
    }
    return false;
  }

  // 1. Live interleaved turn: thought -> tool1 -> text1 -> thought2 -> tool2 -> text2
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'thought_delta', update_seq: 2, step_id: 'th-1', text: 'First thought plan' }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'tool_upsert', update_seq: 3, tool: { id: 'tc-1', kind: 'execute', name: 'ace_exec', title: 'step1_cmd', status: 'completed' } }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 4, step_id: 'tx-1', text: 'Intermediate prose between tools.' }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'thought_delta', update_seq: 5, step_id: 'th-2', text: 'Second thought plan' }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'tool_upsert', update_seq: 6, tool: { id: 'tc-2', kind: 'execute', name: 'ace_exec', title: 'step2_cmd', status: 'completed' } }) });
  AceLab.patchLiveTurnNode();

  const traceBeforeText2 = liveSlots.trace.innerHTML;
  const tool1Pos = traceBeforeText2.indexOf('step1_cmd');
  const text1Pos = traceBeforeText2.indexOf('Intermediate prose between tools.');
  const tool2Pos = traceBeforeText2.indexOf('step2_cmd');
  assert(tool1Pos >= 0 && text1Pos >= 0 && tool2Pos >= 0, 'trace slot contains tool1, text1, and tool2');
  assert(tool1Pos < text1Pos && text1Pos < tool2Pos, 'text1 renders strictly between tool1 and tool2 inside trace slot');
  assert(traceBeforeText2.includes('class="prose md-body trace-interleaved-prose"'), 'intermediate prose in trace slot carries .prose.md-body.trace-interleaved-prose');

  const traceWritesAfterTool2 = liveSlots.trace._htmlWrites;
  const proseWritesBeforeText2 = liveSlots.prose._htmlWrites;

  // Very first chunk of trailing prose text2 after tool2: ZERO writes to trace slot.
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 7, step_id: 'tx-2', text: 'Final answer part 1. ' }) });
  AceLab.patchLiveTurnNode();
  assert.strictEqual(liveSlots.trace._htmlWrites, traceWritesAfterTool2, 'very first text_delta chunk of trailing text2 causes ZERO writes to trace slot');
  assert.strictEqual(liveSlots.prose._htmlWrites, proseWritesBeforeText2 + 1, 'very first text_delta chunk writes prose slot once');

  // Subsequent chunks appended to text2: still ZERO writes to trace slot.
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 8, step_id: 'tx-2', text: 'Final answer part 2.' }) });
  AceLab.patchLiveTurnNode();
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 10, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 9, step_id: 'tx-2', text: ' Done!' }) });
  AceLab.patchLiveTurnNode();
  assert.strictEqual(liveSlots.trace._htmlWrites, traceWritesAfterTool2, 'subsequent text_delta chunks appended to text2 cause ZERO writes to trace slot');
  assert.strictEqual(liveSlots.prose._htmlWrites, proseWritesBeforeText2 + 3, 'each trailing text_delta chunk updates prose slot');
  assert(liveSlots.prose.innerHTML.includes('Final answer part 1. Final answer part 2. Done!'), 'prose slot contains complete text2');
  assert(!liveSlots.trace.innerHTML.includes('Final answer part 1'), 'text2 is NOT duplicated inside trace slot');
  assert(!liveSlots.prose.innerHTML.includes('Intermediate prose between tools.'), 'text1 is NOT duplicated inside prose slot');

  // 2. Live turn with whitespace-only text chunk ("\n\n") between two consecutive read tools
  delete AceLab.state.liveTurns['s-1'];
  AceLab.patchLiveTurnNode();
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 11, payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 11, payload: JSON.stringify({ delta_kind: 'tool_upsert', update_seq: 2, tool: { id: 'rd-1', kind: 'read', name: 'ace_read', title: 'alpha.go', status: 'completed' } }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 11, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 3, text: '\n\n' }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 11, payload: JSON.stringify({ delta_kind: 'tool_upsert', update_seq: 4, tool: { id: 'rd-2', kind: 'read', name: 'ace_read', title: 'beta.go', status: 'completed' } }) });
  AceLab.patchLiveTurnNode();

  const wsReadTrace = liveSlots.trace.innerHTML;
  assert(wsReadTrace.includes('Explored 2 files'), 'whitespace-only chunk between two read tools keeps them grouped into Explored 2 files');
  assert(!wsReadTrace.includes('class="prose') && !wsReadTrace.includes('trace-interleaved-prose'), 'whitespace-only text chunk renders ZERO empty .prose divs in trace slot');
  assert.strictEqual(liveSlots.prose.innerHTML, '', 'whitespace-only text chunk renders empty prose slot');

  const wsTraceWrites = liveSlots.trace._htmlWrites;
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 11, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 5, text: 'Both files checked.' }) });
  AceLab.patchLiveTurnNode();
  assert.strictEqual(liveSlots.trace._htmlWrites, wsTraceWrites, 'trailing text after whitespace-bridged read group causes ZERO writes to trace slot');
  assert(liveSlots.prose.innerHTML.includes('Both files checked.'), 'trailing text renders cleanly in prose slot');

  // 3. Completed assistant_message with interleaved text steps (th-1, tc-1, tx-1, th-2, tc-2, tx-2)
  delete AceLab.state.liveTurns['s-1'];
  AceLab.patchLiveTurnNode();
  const tx1Text = 'Completed mid prose.';
  const tx2Text = 'Completed final prose.';
  AceLab.state.settings.thinking_display = 'collapse_on_reply';
  AceLab.state.expandedTraces.clear();
  if (AceLab.state.collapsedTraces instanceof Set) AceLab.state.collapsedTraces.clear();
  AceLab.state.events = [
    {
      seq: 50, session_id: 's-1', turn_seq: 5, layer: 1, kind: 'assistant_message',
      summary_text: tx1Text + tx2Text,
      payload_json: JSON.stringify({
        v: 1, turn_seq: 5, duration_ms: 1500,
        steps: [
          { kind: 'thinking', id: 'th-1', text: 'Thought block one', duration_sec: 1.0 },
          { kind: 'tool', id: 'tc-1' },
          { kind: 'text', id: 'tx-1', text_offset: 0, text_len: tx1Text.length },
          { kind: 'thinking', id: 'th-2', text: 'Thought block two', duration_sec: 2.0 },
          { kind: 'tool', id: 'tc-2' },
          { kind: 'text', id: 'tx-2', text_offset: tx1Text.length, text_len: tx2Text.length }
        ],
        tool_calls: [
          { id: 'tc-1', kind: 'execute', name: 'ace_exec', title: 'cmd_one', status: 'completed' },
          { id: 'tc-2', kind: 'execute', name: 'ace_exec', title: 'cmd_two', status: 'completed' }
        ]
      }),
      created_at: 1200
    }
  ];
  AceLab.renderTimeline();
  const tlInterleaved = getEl('timeline-host').innerHTML;
  const cTrace1Pos = tlInterleaved.indexOf('data-trace-key="ev-50"');
  const cText1Pos = tlInterleaved.indexOf(tx1Text);
  const cTrace2Pos = tlInterleaved.indexOf('data-trace-key="ev-50-blk-2"');
  const cText2Pos = tlInterleaved.indexOf(tx2Text);
  assert(cTrace1Pos >= 0 && cText1Pos >= 0 && cTrace2Pos >= 0 && cText2Pos >= 0, 'completed turn renders trace1, text1, trace2, text2');
  assert(cTrace1Pos < cText1Pos && cText1Pos < cTrace2Pos && cTrace2Pos < cText2Pos, 'completed turn DOM order inside .turn-ai is trace1 < text1 < trace2 < text2');
  assert(tlInterleaved.includes('data-trace-key="ev-50" aria-expanded="false"'), 'trace1 starts collapsed under collapse_on_reply');
  assert(tlInterleaved.includes('data-trace-key="ev-50-blk-2" aria-expanded="false"'), 'trace2 starts collapsed under collapse_on_reply');

  AceLab.actions['toggle-trace']({ dataset: { traceKey: 'ev-50' } });
  const tlAfterT1 = getEl('timeline-host').innerHTML;
  assert(tlAfterT1.includes('data-trace-key="ev-50" aria-expanded="true"') && tlAfterT1.includes('cmd_one'), 'clicking toggle-trace expands trace1 and reveals tc-1');
  assert(tlAfterT1.includes('data-trace-key="ev-50-blk-2" aria-expanded="false"') && !tlAfterT1.includes('cmd_two'), 'expanding trace1 leaves trace2 collapsed');

  AceLab.actions['toggle-trace']({ dataset: { traceKey: 'ev-50-blk-2' } });
  const tlAfterT2 = getEl('timeline-host').innerHTML;
  assert(tlAfterT2.includes('data-trace-key="ev-50" aria-expanded="true"') && tlAfterT2.includes('data-trace-key="ev-50-blk-2" aria-expanded="true"'), 'both trace1 and trace2 open independently');
  assert(tlAfterT2.includes('cmd_one') && tlAfterT2.includes('cmd_two'), 'both tc-1 and tc-2 visible when both traces expanded');

  AceLab.actions['toggle-trace']({ dataset: { traceKey: 'ev-50' } });
  const tlAfterCloseT1 = getEl('timeline-host').innerHTML;
  assert(tlAfterCloseT1.includes('data-trace-key="ev-50" aria-expanded="false"'), 'second toggle collapses trace1');
  assert(tlAfterCloseT1.includes('data-trace-key="ev-50-blk-2" aria-expanded="true"'), 'collapsing trace1 leaves trace2 open');

  AceLab.state.expandedTraces.clear();
  if (AceLab.state.collapsedTraces instanceof Set) AceLab.state.collapsedTraces.clear();
  if (AceLab.state.collapsedThinking instanceof Set) AceLab.state.collapsedThinking.clear();
  AceLab.state.settings.thinking_display = 'always_expanded';
  AceLab.renderTimeline();
  const tlAutoExp = getEl('timeline-host').innerHTML;
  assert(tlAutoExp.includes('data-trace-key="ev-50" aria-expanded="true" data-auto-open="1"'), 'always_expanded auto-expands trace1 for recent turn');
  assert(tlAutoExp.includes('data-trace-key="ev-50-blk-2" aria-expanded="true" data-auto-open="1"'), 'always_expanded auto-expands trace2 for recent turn');
  assert(tlAutoExp.includes('Thought block one') && tlAutoExp.includes('Thought block two'), 'always_expanded reveals thinking text in both trace1 and trace2');

  AceLab.actions['toggle-trace']({ dataset: { traceKey: 'ev-50', autoOpen: '1' } });
  const tlAutoExpCollapse1 = getEl('timeline-host').innerHTML;
  assert(tlAutoExpCollapse1.includes('data-trace-key="ev-50" aria-expanded="false"'), 'trace1 collapses explicitly under always_expanded');
  assert(tlAutoExpCollapse1.includes('data-trace-key="ev-50-blk-2" aria-expanded="true"'), 'trace2 remains auto-expanded under always_expanded');

  // 3b. P1-2: Collapsed tool-only interleaved trace block (thinkCount === 0) under always_expanded opens on FIRST click
  AceLab.state.expandedTraces.clear();
  if (AceLab.state.collapsedTraces instanceof Set) AceLab.state.collapsedTraces.clear();
  if (AceLab.state.collapsedThinking instanceof Set) AceLab.state.collapsedThinking.clear();
  AceLab.state.settings.thinking_display = 'always_expanded';
  const p12MidText = 'P1-2 mid prose.';
  const p12FinalText = 'P1-2 final prose.';
  AceLab.state.events = [
    {
      seq: 55, session_id: 's-1', turn_seq: 5, layer: 1, kind: 'assistant_message',
      summary_text: p12MidText + p12FinalText,
      payload_json: JSON.stringify({
        v: 1, turn_seq: 5, duration_ms: 1200,
        steps: [
          { kind: 'thinking', id: 'th-1', text: 'P1-2 thought in block 1', duration_sec: 1.0 },
          { kind: 'tool', id: 'p12-tc-1' },
          { kind: 'text', id: 'tx-1', text_offset: 0, text_len: p12MidText.length },
          { kind: 'tool', id: 'p12-tc-2' },
          { kind: 'text', id: 'tx-2', text_offset: p12MidText.length, text_len: p12FinalText.length }
        ],
        tool_calls: [
          { id: 'p12-tc-1', kind: 'execute', name: 'ace_exec', title: 'block1_think_cmd', status: 'completed' },
          { id: 'p12-tc-2', kind: 'execute', name: 'ace_exec', title: 'block2_tool_only_cmd', status: 'completed' }
        ]
      }),
      created_at: 1250
    }
  ];
  AceLab.renderTimeline();
  const tlP12Init = getEl('timeline-host').innerHTML;
  assert(tlP12Init.includes('data-trace-key="ev-55" aria-expanded="true" data-auto-open="1"'), 'P1-2: block 1 (thinkCount=1) auto-expands under always_expanded');
  const p12Blk2BtnMatch = tlP12Init.match(/<button[^>]*data-trace-key="ev-55-blk-2"[^>]*>/);
  assert(p12Blk2BtnMatch, 'P1-2: tool-only block 2 summary button rendered');
  assert(p12Blk2BtnMatch[0].includes('aria-expanded="false"'), 'P1-2: tool-only block 2 starts collapsed under always_expanded');
  const p12AutoOpenAttr = p12Blk2BtnMatch[0].match(/data-auto-open="([^"]*)"/);
  assert(p12AutoOpenAttr && p12AutoOpenAttr[1] === '0', 'P1-2: tool-only block 2 explicitly renders data-auto-open="0"');
  assert(!tlP12Init.includes('block2_tool_only_cmd'), 'P1-2: tool-only block 2 body hidden while collapsed');

  // Parse actual rendered attribute (never hardcode) and click ONCE.
  const p12Dataset = { traceKey: 'ev-55-blk-2' };
  if (p12AutoOpenAttr) p12Dataset.autoOpen = p12AutoOpenAttr[1];
  AceLab.actions['toggle-trace']({ dataset: p12Dataset });
  const tlP12AfterFirstClick = getEl('timeline-host').innerHTML;
  assert(tlP12AfterFirstClick.includes('data-trace-key="ev-55-blk-2" aria-expanded="true" data-auto-open="0"'), 'P1-2: clicking collapsed tool-only trace block under always_expanded opens it on FIRST click');
  assert(tlP12AfterFirstClick.includes('block2_tool_only_cmd'), 'P1-2: tool-only block 2 reveals tool body on FIRST click');
  assert(tlP12AfterFirstClick.includes('data-trace-key="ev-55" aria-expanded="true" data-auto-open="1"'), 'P1-2: opening block 2 preserves block 1 auto-expanded state');

  // Second click collapses it cleanly.
  AceLab.actions['toggle-trace']({ dataset: p12Dataset });
  const tlP12AfterSecondClick = getEl('timeline-host').innerHTML;
  assert(tlP12AfterSecondClick.includes('data-trace-key="ev-55-blk-2" aria-expanded="false" data-auto-open="0"'), 'P1-2: second click collapses tool-only block 2 cleanly');
  assert(!tlP12AfterSecondClick.includes('block2_tool_only_cmd'), 'P1-2: tool-only block 2 body hidden after second click');
  AceLab.state.settings.thinking_display = 'collapse_on_reply';
  // 4. Interleaved text + steer combined in both live and completed turns (with UTF-16 surrogate pair emoji 🚀)
  const preTextA = 'Alpha 🚀 pre-a. ';
  const preTextB = 'Pre-b 🚀';
  const postTextA = 'Post-a 🚀 mid. ';
  const postTextB = 'Final 🚀 tail.';
  const midSurrogateSteerOff = preTextA.length + preTextB.length - 1;
  assert.strictEqual(midSurrogateSteerOff, 23, 'sanity: offset 23 lands inside trailing 🚀 surrogate pair');

  // 4a. Live turn combined text + steer + surrogate pair clamping
  delete AceLab.state.liveTurns['s-1'];
  AceLab.patchLiveTurnNode();
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 12, payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 12, payload: JSON.stringify({ delta_kind: 'tool_upsert', update_seq: 2, tool: { id: 'lt-1', kind: 'execute', name: 'ace_exec', title: 'live_tool_1', status: 'completed' } }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 12, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 3, step_id: 'tx-1', text: preTextA }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 12, payload: JSON.stringify({ delta_kind: 'tool_upsert', update_seq: 4, tool: { id: 'lt-2', kind: 'execute', name: 'ace_exec', title: 'live_tool_2', status: 'completed' } }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 12, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 5, step_id: 'tx-2', text: preTextB }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 12, payload: JSON.stringify({ delta_kind: 'steer_inject', update_seq: 6, step_id: 'st-1', text: 'Steer with 🚀 now', text_offset: midSurrogateSteerOff }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 12, payload: JSON.stringify({ delta_kind: 'tool_upsert', update_seq: 7, tool: { id: 'lt-3', kind: 'execute', name: 'ace_exec', title: 'live_tool_3', status: 'completed' } }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 12, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 8, step_id: 'tx-3', text: postTextA }) });
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 12, payload: JSON.stringify({ delta_kind: 'tool_upsert', update_seq: 9, tool: { id: 'lt-4', kind: 'execute', name: 'ace_exec', title: 'live_tool_4', status: 'completed' } }) });
  AceLab.patchLiveTurnNode();
  const liveSteerTraceWrites = liveSlots.trace._htmlWrites;
  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 12, payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 10, step_id: 'tx-4', text: postTextB }) });
  AceLab.patchLiveTurnNode();

  assert.strictEqual(liveSlots.trace._htmlWrites, liveSteerTraceWrites, 'post-steer trailing text_delta after tool4 causes ZERO writes to trace slot');
  const liveCombTrace = liveSlots.trace.innerHTML;
  const liveCombProse = liveSlots.prose.innerHTML;
  assert.strictEqual(hasLoneSurrogate(liveCombTrace), false, 'live combined trace HTML has zero lone UTF-16 surrogates');
  assert.strictEqual(hasLoneSurrogate(liveCombProse), false, 'live combined prose HTML has zero lone UTF-16 surrogates');
  const liveOrder = [
    liveCombTrace.indexOf('live_tool_1'),
    liveCombTrace.indexOf('Alpha 🚀 pre-a.'),
    liveCombTrace.indexOf('live_tool_2'),
    liveCombTrace.indexOf('Pre-b 🚀'),
    liveCombTrace.indexOf('[Steer] Steer with 🚀 now'),
    liveCombTrace.indexOf('live_tool_3'),
    liveCombTrace.indexOf('Post-a 🚀 mid.'),
    liveCombTrace.indexOf('live_tool_4')
  ];
  for (let i = 0; i < liveOrder.length; i++) {
    assert(liveOrder[i] >= 0, 'live combined trace missing item at index ' + i);
    if (i > 0) assert(liveOrder[i - 1] < liveOrder[i], 'live combined trace out of order between ' + (i - 1) + ' and ' + i);
  }
  assert(liveCombProse.includes('Final 🚀 tail.'), 'live combined trailing prose rendered in prose slot');
  assert(!liveCombTrace.includes('Final 🚀 tail.'), 'live combined trailing prose NOT duplicated in trace slot');

  // 4b. Completed turn combined text + steer + surrogate pair clamping
  delete AceLab.state.liveTurns['s-1'];
  AceLab.patchLiveTurnNode();
  const fullCombText = preTextA + preTextB + postTextA + postTextB;
  const seg2Base = preTextA.length + preTextB.length;
  AceLab.state.events = [
    { seq: 60, session_id: 's-1', turn_seq: 6, layer: 1, kind: 'user_steer', summary_text: 'Steer with 🚀 now', created_at: 1300 },
    {
      seq: 61, session_id: 's-1', turn_seq: 6, layer: 1, kind: 'assistant_message',
      summary_text: fullCombText,
      payload_json: JSON.stringify({
        v: 1, turn_seq: 6, duration_ms: 2100,
        steps: [
          { kind: 'tool', id: 'ct-1' },
          { kind: 'text', id: 'tx-1', text_offset: 0, text_len: preTextA.length },
          { kind: 'tool', id: 'ct-2' },
          { kind: 'text', id: 'tx-2', text_offset: preTextA.length, text_len: preTextB.length - 1 },
          { kind: 'steer', id: 'st-1', text: 'Steer with 🚀 now', text_offset: midSurrogateSteerOff },
          { kind: 'tool', id: 'ct-3' },
          { kind: 'text', id: 'tx-3', text_offset: seg2Base, text_len: postTextA.length },
          { kind: 'tool', id: 'ct-4' },
          { kind: 'text', id: 'tx-4', text_offset: seg2Base + postTextA.length, text_len: postTextB.length }
        ],
        tool_calls: [
          { id: 'ct-1', kind: 'execute', name: 'ace_exec', title: 'comp_tool_1', status: 'completed' },
          { id: 'ct-2', kind: 'execute', name: 'ace_exec', title: 'comp_tool_2', status: 'completed' },
          { id: 'ct-3', kind: 'execute', name: 'ace_exec', title: 'comp_tool_3', status: 'completed' },
          { id: 'ct-4', kind: 'execute', name: 'ace_exec', title: 'comp_tool_4', status: 'completed' }
        ]
      }),
      created_at: 1305
    }
  ];
  AceLab.renderTimeline();
  const compCombHTML = getEl('timeline-host').innerHTML;
  assert.strictEqual(hasLoneSurrogate(compCombHTML), false, 'completed combined text+steer HTML has zero lone UTF-16 surrogates');
  const compOrder = [
    compCombHTML.indexOf('data-trace-key="ev-61"'),
    compCombHTML.indexOf('Alpha 🚀 pre-a.'),
    compCombHTML.indexOf('data-trace-key="ev-61-blk-2"'),
    compCombHTML.indexOf('Pre-b 🚀'),
    compCombHTML.indexOf('[Steer] Steer with 🚀 now'),
    compCombHTML.indexOf('data-trace-key="ev-61-seg-1"'),
    compCombHTML.indexOf('Post-a 🚀 mid.'),
    compCombHTML.indexOf('data-trace-key="ev-61-seg-1-blk-2"'),
    compCombHTML.indexOf('Final 🚀 tail.')
  ];
  for (let i = 0; i < compOrder.length; i++) {
    assert(compOrder[i] >= 0, 'completed combined turn missing item at index ' + i);
    if (i > 0) assert(compOrder[i - 1] < compOrder[i], 'completed combined turn out of order between ' + (i - 1) + ' and ' + i);
  }
  assert.strictEqual(compCombHTML.split('[Steer] Steer with 🚀 now').length - 1, 1, 'embedded steer bubble renders exactly once without duplicate standalone user_steer');

  // 4c. hydrateActiveTurn with mid-turn kind:'text' steps + buffered pendingDeltas replay (zero duplication)
  delete AceLab.state.liveTurns['s-1'];
  AceLab.patchLiveTurnNode();
  AceLab.state.currentSession.attention_state = 'running';
  const hydMidText = 'Hydrated mid prose.';
  const hydTailStart = 'Hydrated tail start. ';

  // Pre-hydration WS deltas arrive before snapshot hydration (mid-stream shell with hydratedBase:false).
  assert.strictEqual(AceLab.ingestStreamDelta({
    type: 'stream_delta', session_id: 's-1', turn_seq: 15,
    payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 3, step_id: 'tx-1', text: 'DUPLICATE_PRE_SNAP_SKIPPED' })
  }), true, 'pre-hydration delta update_seq=3 buffered in mid-stream shell');
  assert.strictEqual(AceLab.ingestStreamDelta({
    type: 'stream_delta', session_id: 's-1', turn_seq: 15,
    payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 5, step_id: 'tx-2', text: 'Buffered tail A.' })
  }), true, 'pre-hydration delta update_seq=5 buffered');
  assert.strictEqual(AceLab.ingestStreamDelta({
    type: 'stream_delta', session_id: 's-1', turn_seq: 15,
    payload: JSON.stringify({ delta_kind: 'tool_upsert', update_seq: 6, tool: { id: 'ht-3', kind: 'execute', name: 'ace_exec', title: 'buffered_tool_3', status: 'completed' } })
  }), true, 'pre-hydration delta update_seq=6 buffered');
  assert.strictEqual(AceLab.ingestStreamDelta({
    type: 'stream_delta', session_id: 's-1', turn_seq: 15,
    payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 7, step_id: 'tx-3', text: 'Buffered final prose.' })
  }), true, 'pre-hydration delta update_seq=7 buffered');
  assert.strictEqual(AceLab.state.liveTurns['s-1'].hydratedBase, false, 'mid-stream shell starts with hydratedBase=false');
  assert.strictEqual(AceLab.state.liveTurns['s-1'].pendingDeltas.length, 4, 'mid-stream shell buffered all 4 pre-hydration deltas');

  AceLab.hydrateActiveTurn('s-1', {
    turn_seq: 15,
    update_seq: 4,
    phase: 'streaming',
    started_at_ms: 1700000000000,
    thinking: 'Hydrated thought block',
    thinking_duration_sec: 1.2,
    text: hydMidText + hydTailStart,
    steps: [
      { kind: 'thinking', id: 'th-1', text: 'Hydrated thought block', duration_sec: 1.2 },
      { kind: 'tool', id: 'ht-1' },
      { kind: 'text', id: 'tx-1', text_offset: 0, text_len: hydMidText.length },
      { kind: 'tool', id: 'ht-2' },
      { kind: 'text', id: 'tx-2', text_offset: hydMidText.length, text_len: hydTailStart.length }
    ],
    tool_calls: [
      { id: 'ht-1', kind: 'execute', name: 'ace_exec', title: 'hydrated_tool_1', status: 'completed' },
      { id: 'ht-2', kind: 'execute', name: 'ace_exec', title: 'hydrated_tool_2', status: 'completed' }
    ]
  });
  AceLab.patchLiveTurnNode();

  const hydLive = AceLab.state.liveTurns['s-1'];
  assert.strictEqual(hydLive.hydratedBase, true, 'hydrateActiveTurn marks hydratedBase=true');
  assert.strictEqual(hydLive.lastUpdateSeq, 7, 'hydrateActiveTurn replays buffered deltas up to update_seq=7');
  assert.strictEqual(hydLive.text, hydMidText + hydTailStart + 'Buffered tail A.Buffered final prose.', 'hydrateActiveTurn replays only update_seq > snap.update_seq without duplicating pre-snap text');
  const hydTraceHTML = liveSlots.trace.innerHTML;
  const hydProseHTML = liveSlots.prose.innerHTML;
  const hydOrder = [
    hydTraceHTML.indexOf('hydrated_tool_1'),
    hydTraceHTML.indexOf('Hydrated mid prose.'),
    hydTraceHTML.indexOf('hydrated_tool_2'),
    hydTraceHTML.indexOf('Hydrated tail start. Buffered tail A.'),
    hydTraceHTML.indexOf('buffered_tool_3')
  ];
  for (let i = 0; i < hydOrder.length; i++) {
    assert(hydOrder[i] >= 0, 'hydrated trace missing item at index ' + i);
    if (i > 0) assert(hydOrder[i - 1] < hydOrder[i], 'hydrated trace out of order between ' + (i - 1) + ' and ' + i);
  }
  assert(hydProseHTML.includes('Buffered final prose.'), 'hydrated trailing prose rendered in prose slot');
  assert(!hydTraceHTML.includes('DUPLICATE_PRE_SNAP_SKIPPED') && !hydProseHTML.includes('DUPLICATE_PRE_SNAP_SKIPPED'), 'stale buffered delta (update_seq <= snap.update_seq) is skipped with zero duplication');
  assert.strictEqual((hydTraceHTML + hydProseHTML).split('Hydrated mid prose.').length - 1, 1, 'Hydrated mid prose rendered exactly once');
  assert.strictEqual((hydTraceHTML + hydProseHTML).split('Hydrated tail start. Buffered tail A.').length - 1, 1, 'replayed tx-2 prose rendered exactly once');
  assert.strictEqual((hydTraceHTML + hydProseHTML).split('Buffered final prose.').length - 1, 1, 'replayed trailing tx-3 prose rendered exactly once');
  assert(!hydTraceHTML.includes('Buffered final prose.'), 'trailing tx-3 prose not duplicated in trace slot');
  assert(!hydProseHTML.includes('Hydrated mid prose.') && !hydProseHTML.includes('Buffered tail A.'), 'mid-turn prose not duplicated in trailing prose slot');
  delete AceLab.state.liveTurns['s-1'];
  AceLab.state.currentSession.attention_state = 'idle';
  AceLab.patchLiveTurnNode();

  // 4d. Adversarial malformed trace text_offset / text_len (< 0, NaN, reversed, out-of-bounds) -> 0 crash, 0 duplication, 0 state corruption
  const malSummary = 'Alpha valid. Beta tail.';
  AceLab.state.events = [
    {
      seq: 65, session_id: 's-1', turn_seq: 7, layer: 1, kind: 'assistant_message',
      summary_text: malSummary,
      payload_json: JSON.stringify({
        v: 1, turn_seq: 7, duration_ms: 900,
        steps: [
          { kind: 'tool', id: 'mt-1' },
          { kind: 'text', id: 'bad-neg', text_offset: -10, text_len: -5 },
          { kind: 'text', id: 'bad-nan', text_offset: 'NaN', text_len: 'not-a-num' },
          { kind: 'text', id: 'valid-1', text_offset: 0, text_len: 12 },
          { kind: 'tool', id: 'mt-2' },
          { kind: 'text', id: 'bad-rev', text_offset: 2, text_len: 5 },
          { kind: 'text', id: 'bad-oob', text_offset: 99999, text_len: 50000 }
        ],
        tool_calls: [
          { id: 'mt-1', kind: 'execute', name: 'ace_exec', title: 'mal_tool_1', status: 'completed' },
          { id: 'mt-2', kind: 'execute', name: 'ace_exec', title: 'mal_tool_2', status: 'completed' }
        ]
      }),
      created_at: 1350
    }
  ];
  const prevSettingsSnapshot = JSON.stringify(AceLab.state.settings);
  const prevWorkersSnapshot = JSON.stringify(AceLab.state.workersSummary);
  AceLab.renderTimeline();
  const malHTML = getEl('timeline-host').innerHTML;
  assert.strictEqual(hasLoneSurrogate(malHTML), false, 'malformed trace offsets produce zero lone surrogates');
  assert(malHTML.includes('Alpha valid.'), 'malformed trace offsets preserve valid first prose segment');
  assert(malHTML.includes('Beta tail.'), 'malformed trace offsets preserve trailing prose segment via tail fallback');
  assert.strictEqual(malHTML.split('Alpha valid.').length - 1, 1, 'reversed text_offset produces zero duplicate prose');
  assert.strictEqual(malHTML.split('Beta tail.').length - 1, 1, 'out-of-bounds text_offset produces zero duplicate tail prose');
  assert.strictEqual(JSON.stringify(AceLab.state.settings), prevSettingsSnapshot, 'malformed trace causes zero settings state mutation');
  assert.strictEqual(JSON.stringify(AceLab.state.workersSummary), prevWorkersSnapshot, 'malformed trace causes zero workersSummary state mutation');

  // 5. WS workers_updated updates #top-workers-label & open popover in-place WITHOUT bootstrap, preserving armed Stop All label
  AceLab.state.workersSummary = { warm: 1, max_warm: 2, running: 0 };
  AceLab.state.sessionsBuckets.active_now = [];
  AceLab.renderTopStatus();
  AceLab.openWorkersPopover(getEl('top-workers-btn'));
  assert(getEl('popover-host').innerHTML.includes('Warm <strong>1/2</strong>'), 'workers popover initially shows Warm 1/2');

  const bootstrapCallsBeforeWorkersWS = calls.filter(c => c.url.startsWith('/api/v1/bootstrap')).length;
  ws.emit('message', {
    data: JSON.stringify({ type: 'event', seq: 0, kind: 'workers_updated', payload: JSON.stringify({ warm: 2, max_warm: 4 }) })
  });
  await flush(6);
  assert.strictEqual(getEl('top-workers-label').textContent, '2/4', 'workers_updated updates #top-workers-label to 2/4');
  assert(getEl('popover-host').innerHTML.includes('Warm <strong>2/4</strong>'), 'workers_updated refreshes open workers popover in-place to Warm 2/4');
  assert(getEl('popover-host').innerHTML.includes('Stop All (2)'), 'workers_updated refreshes Stop All (2) button in-place');
  assert.strictEqual(calls.filter(c => c.url.startsWith('/api/v1/bootstrap')).length, bootstrapCallsBeforeWorkersWS, 'workers_updated does NOT call /api/v1/bootstrap');

  stopAllActiveWorkers = 2;
  stopAllValidToken = 'tok-stop-all-1';
  await AceLab.handleStopAll();
  await flush(4);
  assert.strictEqual(AceLab.state.stopAllToken, 'tok-stop-all-1', 'handleStopAll armed token from HTTP 202 response');
  assert.strictEqual(AceLab.state.stopAllArmedLabel, 'Confirm Stop All (2)', 'handleStopAll stored armed label');
  ws.emit('message', {
    data: JSON.stringify({ type: 'event', seq: 0, kind: 'workers_updated', payload: JSON.stringify({ warm: 3, max_warm: 4 }) })
  });
  await flush(4);
  assert.strictEqual(getEl('top-workers-label').textContent, '3/4', 'second workers_updated updates #top-workers-label to 3/4');
  assert(getEl('popover-host').innerHTML.includes('Warm <strong>3/4</strong>'), 'second workers_updated updates popover Warm to 3/4');
  assert(getEl('popover-host').innerHTML.includes('Confirm Stop All (3)'), 'workers_updated updates armed Confirm Stop All count dynamically to (3) while stopAllToken is set');
  assert.strictEqual(AceLab.state.stopAllArmedLabel, 'Confirm Stop All (3)', 'state.stopAllArmedLabel reflects updated activeCount (3)');
  assert.strictEqual(calls.filter(c => c.url.startsWith('/api/v1/bootstrap')).length, bootstrapCallsBeforeWorkersWS, 'second workers_updated still does NOT call /api/v1/bootstrap');

  // Confirm Stop All consumes aligned { stopped: true, stopped_workers: N } wire schema.
  stopAllActiveWorkers = 3;
  await AceLab.handleStopAll();
  await flush(8);
  assert.strictEqual(AceLab.state.stopAllToken, null, 'confirm handleStopAll clears stopAllToken');
  assert.strictEqual(AceLab.state.stopAllArmedLabel, null, 'confirm handleStopAll clears stopAllArmedLabel');
  assert.strictEqual(AceLab.state.popover, null, 'confirm handleStopAll closes workers popover');
  assert(getEl('toast').innerHTML.includes('Stopped 3 worker(s)'), 'confirm handleStopAll toast renders stopped_workers from server contract');

  // 5b. Adversarial invalid workers_updated ({ warm: -1, max_warm: 0 }, floats, strings, malformed JSON) -> 0 mutations, 0 crash
  AceLab.state.workersSummary = { warm: 2, max_warm: 4, running: 0 };
  AceLab.state.settingsPayload = { system_info: { effective_max_warm_workers: 4 } };
  AceLab.renderTopStatus();
  AceLab.openWorkersPopover(getEl('top-workers-btn'));
  const invalidPopoverWritesBefore = popoverHost._htmlWrites;
  for (const badPayload of [
    JSON.stringify({ warm: -1, max_warm: 0 }),
    JSON.stringify({ warm: 1.5, max_warm: -3 }),
    JSON.stringify({ warm: '2', max_warm: null }),
    '{broken-json'
  ]) {
    ws.emit('message', {
      data: JSON.stringify({ type: 'event', seq: 0, kind: 'workers_updated', payload: badPayload })
    });
  }
  await flush(6);
  assert.strictEqual(AceLab.state.workersSummary.warm, 2, 'invalid workers_updated causes exact 0 warm mutations');
  assert.strictEqual(AceLab.state.workersSummary.max_warm, 4, 'invalid workers_updated causes exact 0 max_warm mutations');
  assert.strictEqual(AceLab.state.workersSummary.running, 0, 'invalid workers_updated causes exact 0 running mutations');
  assert.strictEqual(getEl('top-workers-label').textContent, '2/4', 'invalid workers_updated leaves #top-workers-label unchanged');
  assert.strictEqual(AceLab.state.settingsPayload.system_info.effective_max_warm_workers, 4, 'invalid workers_updated leaves effective_max_warm_workers unchanged');
  assert.strictEqual(popoverHost._htmlWrites, invalidPopoverWritesBefore, 'invalid workers_updated performs 0 popover DOM writes');

  // 5c. P1-1: WS workers_updated arriving while handleStopAll(arm:true) is in flight still arms the live #stop-all-btn,
  //     and activeCount dropping to 0 clears state.stopAllToken and state.stopAllArmedLabel.
  const armDeferred = makeDeferred();
  stopAllHandler = async (parsed, makeResp) => {
    if (parsed.arm) {
      return await armDeferred.promise;
    }
    return makeResp(200, { stopped: true, stopped_workers: 3 });
  };
  const staleStopAllBtn = popoverHost.querySelector('#stop-all-btn');
  assert(staleStopAllBtn && staleStopAllBtn.textContent === 'Stop All (2)', 'P1-1: initial live #stop-all-btn shows Stop All (2)');

  const inFlightArm = AceLab.handleStopAll();
  await flush(2);
  assert.strictEqual(AceLab.state.stopAllToken, null, 'P1-1: stopAllToken still null while arm request is in flight');

  // Mid-flight workers_updated replaces #popover-host DOM and detaches staleStopAllBtn.
  ws.emit('message', {
    data: JSON.stringify({ type: 'event', seq: 0, kind: 'workers_updated', payload: JSON.stringify({ warm: 3, max_warm: 4 }) })
  });
  await flush(4);
  const midFlightStopAllBtn = popoverHost.querySelector('#stop-all-btn');
  assert(midFlightStopAllBtn && midFlightStopAllBtn !== staleStopAllBtn, 'P1-1: mid-flight workers_updated replaced #stop-all-btn DOM node');
  assert.strictEqual(staleStopAllBtn.isConnected, false, 'P1-1: pre-flight #stop-all-btn reference is detached');
  assert.strictEqual(midFlightStopAllBtn.textContent, 'Stop All (3)', 'P1-1: mid-flight live #stop-all-btn shows Stop All (3)');

  // Resolve HTTP 202 arm response AFTER DOM replacement.
  armDeferred.resolve({
    ok: true, status: 202,
    headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
    json: async () => ({ confirm_token: 'tok-p1-1-race', expires_in_sec: 30, active_workers: 2 }),
    text: async () => JSON.stringify({ confirm_token: 'tok-p1-1-race', expires_in_sec: 30, active_workers: 2 })
  });
  await inFlightArm;
  await flush(4);
  stopAllHandler = null;

  const armedLiveBtn = popoverHost.querySelector('#stop-all-btn');
  assert.strictEqual(AceLab.state.stopAllToken, 'tok-p1-1-race', 'P1-1: arm response stored confirm_token');
  assert.strictEqual(AceLab.state.stopAllArmedLabel, 'Confirm Stop All (3)', 'P1-1: armed label reflects live activeCount (3)');
  assert(armedLiveBtn && armedLiveBtn.isConnected === true, 'P1-1: live #stop-all-btn remains connected in #popover-host');
  assert.strictEqual(armedLiveBtn.textContent, 'Confirm Stop All (3)', 'P1-1: live #stop-all-btn is armed with Confirm Stop All (3)');
  assert.strictEqual(staleStopAllBtn.textContent, 'Stop All (2)', 'P1-1: stale detached button was NOT mutated');

  // activeCount dropping to 0 clears stopAllToken and stopAllArmedLabel and removes #stop-all-btn.
  ws.emit('message', {
    data: JSON.stringify({ type: 'event', seq: 0, kind: 'workers_updated', payload: JSON.stringify({ warm: 0, max_warm: 4 }) })
  });
  await flush(4);
  assert.strictEqual(AceLab.state.stopAllToken, null, 'P1-1: activeCount dropping to 0 clears state.stopAllToken');
  assert.strictEqual(AceLab.state.stopAllArmedLabel, null, 'P1-1: activeCount dropping to 0 clears state.stopAllArmedLabel');
  assert.strictEqual(popoverHost.querySelector('#stop-all-btn'), null, 'P1-1: activeCount dropping to 0 hides #stop-all-btn');
  assert(popoverHost.innerHTML.includes('Warm <strong>0/4</strong>'), 'P1-1: popover renders Warm 0/4');
  AceLab.closePopover(false);

  // 6. WS settings_updated with BOTH warm_workers: 1 and max_warm_workers: 1 (down from 3/3) -> 1/1 (never 3/1)
  AceLab.state.workersSummary = { warm: 3, max_warm: 3, running: 0 };
  AceLab.renderTopStatus();
  assert.strictEqual(getEl('top-workers-label').textContent, '3/3', 'initial top-workers-label is 3/3');
  AceLab.openWorkersPopover(getEl('top-workers-btn'));
  ws.emit('message', {
    data: JSON.stringify({
      type: 'event', seq: 0, kind: 'settings_updated',
      payload: JSON.stringify({
        revision: 42, warm_workers: 1, max_warm_workers: 1,
        settings: Object.assign({}, AceLab.state.settings, { max_warm_workers: 1 })
      })
    })
  });
  await flush(6);
  assert.strictEqual(getEl('top-workers-label').textContent, '1/1', 'settings_updated with warm_workers=1 and max_warm_workers=1 updates #top-workers-label to 1/1 (never 3/1)');
  assert.strictEqual(AceLab.state.workersSummary.warm, 1, 'workersSummary.warm updated to 1');
  assert.strictEqual(AceLab.state.workersSummary.max_warm, 1, 'workersSummary.max_warm updated to 1');
  assert.strictEqual(AceLab.state.settingsRevision, 42, 'settingsRevision advanced to 42');
  assert(getEl('popover-host').innerHTML.includes('Warm <strong>1/1</strong>'), 'open workers popover updated to Warm 1/1');

  // 6b. Adversarial stale settings_updated (revision < state.settingsRevision) -> exact 0 state mutations
  const staleSettingsBefore = JSON.stringify(AceLab.state.settings);
  const staleWorkersBefore = JSON.stringify(AceLab.state.workersSummary);
  const staleFetchCountBefore = calls.filter(c => c.kind === 'fetch').length;
  const stalePopoverWritesBefore = popoverHost._htmlWrites;
  ws.emit('message', {
    data: JSON.stringify({
      type: 'event', seq: 0, kind: 'settings_updated',
      payload: JSON.stringify({
        revision: 41, warm_workers: 0, max_warm_workers: 8,
        settings: Object.assign({}, AceLab.state.settings, { ui_language: 'ja', thinking_display: 'always_expanded', max_warm_workers: 8 })
      })
    })
  });
  await flush(6);
  assert.strictEqual(AceLab.state.settingsRevision, 42, 'stale settings_updated (rev 41 < 42) leaves settingsRevision unchanged');
  assert.strictEqual(JSON.stringify(AceLab.state.settings), staleSettingsBefore, 'stale settings_updated causes exact 0 settings mutations');
  assert.strictEqual(JSON.stringify(AceLab.state.workersSummary), staleWorkersBefore, 'stale settings_updated causes exact 0 workersSummary mutations');
  assert.strictEqual(getEl('top-workers-label').textContent, '1/1', 'stale settings_updated leaves #top-workers-label unchanged');
  assert.strictEqual(calls.filter(c => c.kind === 'fetch').length, staleFetchCountBefore, 'stale settings_updated triggers 0 fetch calls');
  assert.strictEqual(popoverHost._htmlWrites, stalePopoverWritesBefore, 'stale settings_updated performs 0 popover DOM writes');
  AceLab.closePopover(false);

  // 6c. P1-4a: patchSettings({ max_warm_workers: 1 }) HTTP-before-WS clamps warm (never renders 3/1)
  AceLab.state.workersSummary = { warm: 3, max_warm: 3, running: 0 };
  AceLab.renderTopStatus();
  assert.strictEqual(getEl('top-workers-label').textContent, '3/3', 'P1-4a: pre-patch top-workers-label is 3/3');
  AceLab.openWorkersPopover(getEl('top-workers-btn'));
  assert(popoverHost.innerHTML.includes('Warm <strong>3/3</strong>'), 'P1-4a: pre-patch popover shows Warm 3/3');
  await AceLab.patchSettings({ max_warm_workers: 1 });
  await flush(6);
  assert.strictEqual(AceLab.state.workersSummary.max_warm, 1, 'P1-4a: HTTP-before-WS patchSettings updates max_warm to 1');
  assert.strictEqual(AceLab.state.workersSummary.warm, 1, 'P1-4a: HTTP-before-WS patchSettings clamps warm down to 1 (never 3)');
  assert.strictEqual(getEl('top-workers-label').textContent, '1/1', 'P1-4a: #top-workers-label renders 1/1 (never 3/1)');
  assert(popoverHost.innerHTML.includes('Warm <strong>1/1</strong>'), 'P1-4a: open popover renders Warm 1/1 (never 3/1)');

  // Boundary: warm=3, running=2, max_warm=3 -> max_warm_workers=1 clamps warm to max(running=2, max_warm=1) = 2 (never 3/1).
  AceLab.state.workersSummary = { warm: 3, max_warm: 3, running: 2 };
  AceLab.renderTopStatus();
  await AceLab.patchSettings({ max_warm_workers: 1 });
  await flush(6);
  assert.strictEqual(AceLab.state.workersSummary.warm, 2, 'P1-4a boundary: warm clamps to running floor (2) when running > nextMaxWarm');
  assert.strictEqual(AceLab.state.workersSummary.max_warm, 1, 'P1-4a boundary: max_warm set to 1');
  assert.strictEqual(getEl('top-workers-label').textContent, '2/1', 'P1-4a boundary: #top-workers-label renders 2/1 (never 3/1)');
  AceLab.closePopover(false);

  // 6d. P1-4b: refreshWorkersPopover with unchanged HTML performs ZERO DOM replacement (preserving button identity across usage_update ticks)
  AceLab.state.currentSession = Object.assign({}, sessionMain, { id: 's-1', attention_state: 'running', context_usage_pct: 20 });
  AceLab.state.currentSessionId = 's-1';
  AceLab.state.sessionsBuckets.active_now = [AceLab.state.currentSession];
  AceLab.state.workersSummary = { warm: 2, max_warm: 4, running: 1 };
  AceLab.renderTopStatus();
  AceLab.openWorkersPopover(getEl('top-workers-btn'));
  const p14BtnBefore = popoverHost.querySelector('#stop-all-btn');
  assert(p14BtnBefore && p14BtnBefore.textContent === 'Stop All (2)', 'P1-4b: initial #stop-all-btn mounted');
  p14BtnBefore.focus();
  assert.strictEqual(ctx.document.activeElement, p14BtnBefore, 'P1-4b: focus placed on #stop-all-btn');
  const p14WritesBefore = popoverHost._htmlWrites;

  AceLab.ingestStreamDelta({ type: 'stream_delta', session_id: 's-1', turn_seq: 20, payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 }) });
  for (let u = 0; u < 3; u++) {
    AceLab.ingestStreamDelta({
      type: 'stream_delta', session_id: 's-1', turn_seq: 20,
      payload: JSON.stringify({ delta_kind: 'usage_update', update_seq: 2 + u, context_pct: 40 + u * 15 })
    });
  }
  await flush(6);
  assert.strictEqual(AceLab.state.currentSession.context_usage_pct, 70, 'P1-4b: usage_update ticks updated context_usage_pct and invoked renderTopStatus');
  assert(getEl('top-warn-group').innerHTML.includes('Ctx 70%'), 'P1-4b: renderTopStatus rendered Ctx 70% warning');
  assert.strictEqual(popoverHost._htmlWrites, p14WritesBefore, 'P1-4b: refreshWorkersPopover with unchanged HTML performs ZERO DOM replacement across usage_update ticks');
  assert.strictEqual(popoverHost.querySelector('#stop-all-btn'), p14BtnBefore, 'P1-4b: #stop-all-btn object identity preserved across usage_update ticks');
  assert.strictEqual(ctx.document.activeElement, p14BtnBefore, 'P1-4b: #stop-all-btn focus preserved across usage_update ticks');

  // Positive control: when HTML actually changes (warm 2 -> 3), popover updates once and restores focus to new #stop-all-btn.
  ws.emit('message', {
    data: JSON.stringify({ type: 'event', seq: 0, kind: 'workers_updated', payload: JSON.stringify({ warm: 3, max_warm: 4 }) })
  });
  await flush(4);
  const p14BtnAfter = popoverHost.querySelector('#stop-all-btn');
  assert.strictEqual(popoverHost._htmlWrites, p14WritesBefore + 1, 'P1-4b positive control: changed HTML updates popover DOM exactly once');
  assert(p14BtnAfter && p14BtnAfter !== p14BtnBefore && p14BtnAfter.textContent === 'Stop All (3)', 'P1-4b positive control: new #stop-all-btn rendered with Stop All (3)');
  assert.strictEqual(ctx.document.activeElement, p14BtnAfter, 'P1-4b positive control: focus restored onto replaced #stop-all-btn');
  delete AceLab.state.liveTurns['s-1'];
  AceLab.state.currentSession.attention_state = 'idle';
  AceLab.state.currentSession.context_usage_pct = 0;
  AceLab.closePopover(false);
  // 7. Stopping a session (stopSession, state_delta stop, and stoppedTurnSeqs bootstrap override)
  // 7a. stopSession()
  const sRunA = {
    id: 's-run-a', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
    accent_token: 'aqua', title: 'Running Session A', mode: 'act', unattended_mode: false,
    role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', attention_state: 'running', turn_count: 3, updated_at: 2000
  };
  const sOld = Object.assign({}, sessionMain, { id: 's-old', title: 'Older Session', updated_at: 1000 });
  AceLab.state.sessionsBuckets = { needs_attention: [], active_now: [sRunA], recent: [sOld] };
  AceLab.state.workersSummary = { warm: 1, max_warm: 2, running: 1 };
  AceLab.renderSidebar();
  AceLab.renderTopStatus();
  assert.strictEqual(getEl('top-workers-dot').className, 'sdot aqua pulse', 'pre-stop #top-workers-dot is aqua pulse');
  assert(getEl('sidebar-sections').innerHTML.includes('ACTIVE NOW'), 'pre-stop sidebar shows ACTIVE NOW');

  let checkedOptimisticStop = false;
  bootstrapHandler = () => {
    // At the exact moment stopSession triggers loadBootstrap(true), optimistic bucket reconciliation must ALREADY have completed!
    assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 0, 'stopSession optimistically removes session from active_now before bootstrap returns');
    assert.strictEqual(AceLab.state.sessionsBuckets.recent.length, 2, 'stopSession optimistically moves session to recent with no duplicates');
    assert.strictEqual(AceLab.state.sessionsBuckets.recent[0].id, 's-run-a', 'optimistically stopped session sorted first in recent by updated_at DESC');
    assert.strictEqual(AceLab.state.sessionsBuckets.recent[0].attention_state, 'idle', 'optimistically stopped session attention_state is idle');
    assert.strictEqual(AceLab.state.workersSummary.running, 0, 'stopSession optimistically updates workersSummary.running to 0');
    assert.strictEqual(getEl('top-workers-dot').className, 'sdot green', 'stopSession optimistically switches #top-workers-dot to green');
    assert(!getEl('sidebar-sections').innerHTML.includes('ACTIVE NOW'), 'stopSession optimistically removes ACTIVE NOW section from sidebar');
    checkedOptimisticStop = true;
    return {
      projects: [{ id: 'proj-a', monogram: 'ALP', display_name: 'alpha', accent_token: 'aqua', pinned_rank: 1, session_count: 2, needs_attention_count: 0 }],
      general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
      workers_summary: { warm: 1, max_warm: 2, running: 0 },
      quota: [{ allowed: true, bucket: 'default', remaining_ratio: 0.9, quota_warning: false }],
      offload_leases: [],
      sessions: { needs_attention: [], active_now: [], recent: [Object.assign({}, sRunA, { attention_state: 'idle' }), Object.assign({}, sOld)] },
      active_flows: [], events_delta: [], latest_seq: 79
    };
  };

  await AceLab.stopSession('s-run-a');
  await flush(8);
  assert.strictEqual(checkedOptimisticStop, true, 'stopSession triggered post-stop bootstrap check');
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 0, 'stopSession keeps active_now empty after bootstrap');
  assert.strictEqual(AceLab.state.sessionsBuckets.recent.length, 2, 'stopSession keeps session in recent with no duplicates');
  assert.strictEqual(AceLab.state.sessionsBuckets.recent[0].id, 's-run-a', 'stopped session sorted first in recent by updated_at DESC');
  assert.strictEqual(AceLab.state.sessionsBuckets.recent[0].attention_state, 'idle', 'stopped session attention_state is idle');
  assert.strictEqual(AceLab.state.workersSummary.running, 0, 'stopSession updates workersSummary.running to 0');
  assert.strictEqual(getEl('top-workers-dot').className, 'sdot green', 'stopSession switches #top-workers-dot to green');
  assert(!getEl('sidebar-sections').innerHTML.includes('ACTIVE NOW'), 'stopSession removes ACTIVE NOW section from sidebar');

  // 7b. state_delta stop (including pre-existing stale duplicate in recent to prove dedupe + updated_at DESC sort)
  const sRunB = {
    id: 's-run-b', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
    accent_token: 'aqua', title: 'Running Session B', mode: 'act', unattended_mode: false,
    role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', attention_state: 'running', turn_count: 4, updated_at: 2500
  };
  const sRunBStale = Object.assign({}, sRunB, { attention_state: 'idle', updated_at: 900 });
  AceLab.state.sessionsBuckets = { needs_attention: [], active_now: [sRunB], recent: [sOld, sRunBStale] };
  AceLab.state.workersSummary = { warm: 1, max_warm: 2, running: 1 };
  AceLab.renderSidebar();
  AceLab.renderTopStatus();
  assert.strictEqual(getEl('top-workers-dot').className, 'sdot aqua pulse', 'pre-state_delta #top-workers-dot is aqua pulse');
  assert(getEl('sidebar-sections').innerHTML.includes('ACTIVE NOW'), 'pre-state_delta sidebar shows ACTIVE NOW');

  AceLab.ingestEvent({
    seq: 80, session_id: 's-run-b', turn_seq: 4, layer: 1, kind: 'state_delta',
    summary_text: 'Turn stopped by user (prompt_queue preserved)',
    payload_json: JSON.stringify({ stopped: true, attention_state: 'idle' }),
    created_at: 2501
  }, false);
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 0, 'state_delta stop removes session from active_now');
  assert.strictEqual(AceLab.state.sessionsBuckets.recent.filter(s => s.id === 's-run-b').length, 1, 'state_delta stop deduplicates session in recent');
  assert.strictEqual(AceLab.state.sessionsBuckets.recent[0].id, 's-run-b', 'state_delta stop sorts recent by updated_at DESC');
  assert.strictEqual(AceLab.state.sessionsBuckets.recent[0].attention_state, 'idle', 'state_delta stop sets attention_state to idle');
  assert.strictEqual(AceLab.state.workersSummary.running, 0, 'state_delta stop updates workersSummary.running to 0');
  assert.strictEqual(getEl('top-workers-dot').className, 'sdot green', 'state_delta stop switches #top-workers-dot to green');
  assert(!getEl('sidebar-sections').innerHTML.includes('ACTIVE NOW'), 'state_delta stop removes ACTIVE NOW section from sidebar');

  // 7c. stoppedTurnSeqs bootstrap override
  const sRunC = {
    id: 's-run-c', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
    accent_token: 'aqua', title: 'Stale Running Session C', mode: 'act', unattended_mode: false,
    role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', attention_state: 'running', turn_count: 5, updated_at: 3000
  };
  bootstrapHandler = () => ({
    projects: [{ id: 'proj-a', monogram: 'ALP', display_name: 'alpha', accent_token: 'aqua', pinned_rank: 1, session_count: 2, needs_attention_count: 0 }],
    general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
    workers_summary: { warm: 1, max_warm: 2, running: 1 },
    quota: [{ allowed: true, bucket: 'default', remaining_ratio: 0.9, quota_warning: false }],
    offload_leases: [],
    sessions: { needs_attention: [], active_now: [Object.assign({}, sRunC)], recent: [Object.assign({}, sOld)] },
    active_flows: [], events_delta: [], latest_seq: 85
  });
  AceLab.state.stoppedTurnSeqs = { 's-run-c': 5 };
  AceLab.state.stoppedTurnEpoch = {};
  await AceLab.loadBootstrap(true);
  await flush(6);
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 0, 'stoppedTurnSeqs bootstrap override moves stale running session out of active_now');
  assert.strictEqual(AceLab.state.sessionsBuckets.recent.filter(s => s.id === 's-run-c').length, 1, 'stoppedTurnSeqs bootstrap override adds session to recent once');
  assert.strictEqual(AceLab.state.sessionsBuckets.recent[0].id, 's-run-c', 'stoppedTurnSeqs bootstrap override sorts recent by updated_at DESC');
  assert.strictEqual(AceLab.state.sessionsBuckets.recent[0].attention_state, 'idle', 'stoppedTurnSeqs bootstrap override sets attention_state to idle');
  assert.strictEqual(AceLab.state.workersSummary.running, 0, 'stoppedTurnSeqs bootstrap override updates workersSummary.running to 0');
  assert.strictEqual(getEl('top-workers-dot').className, 'sdot green', 'stoppedTurnSeqs bootstrap override switches #top-workers-dot to green');
  assert(!getEl('sidebar-sections').innerHTML.includes('ACTIVE NOW'), 'stoppedTurnSeqs bootstrap override removes ACTIVE NOW section from sidebar');

  // 7d. S9 Zero-side-effect rollback on HTTP 500/403 failure for POST /sessions/{id}/stop and POST /workers/stop-all
  const sFailStop = {
    id: 's-fail-stop', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
    accent_token: 'aqua', title: 'Rollback Running Session', mode: 'act', unattended_mode: false,
    role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', attention_state: 'running', turn_count: 6, updated_at: 3500
  };
  AceLab.state.stoppedTurnSeqs = {};
  AceLab.state.stoppedTurnEpoch = {};
  AceLab.state.sessionsBuckets = { needs_attention: [], active_now: [Object.assign({}, sFailStop)], recent: [Object.assign({}, sOld)] };
  AceLab.state.workersSummary = { warm: 1, max_warm: 2, running: 1 };
  AceLab.state.liveTurns['s-fail-stop'] = AceLab.createLiveTurnState('s-fail-stop', 6, Date.now(), 4, { hydratedBase: true });
  AceLab.renderSidebar();
  AceLab.renderTopStatus();
  AceLab.openWorkersPopover(getEl('top-workers-btn'));

  // 7e-i: POST /sessions/{id}/stop -> HTTP 500
  stopSessionHandler = async (sid, makeResp) => makeResp(500, { error: { code: 'db_error', message: 'stop backend failed' } });
  const bsCountBeforeFailStop = calls.filter(c => c.url.startsWith('/api/v1/bootstrap')).length;
  await AceLab.stopSession('s-fail-stop');
  await flush(6);
  stopSessionHandler = null;
  assert.strictEqual(AceLab.state.stoppingSessions.has('s-fail-stop'), false, 'S9 stopSession 500: stoppingSessions lock released');
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-fail-stop'], undefined, 'S9 stopSession 500: 0 stoppedTurnSeqs mutation');
  assert(AceLab.state.liveTurns['s-fail-stop'] && AceLab.state.liveTurns['s-fail-stop'].turnSeq === 6, 'S9 stopSession 500: liveTurn preserved intact');
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 1, 'S9 stopSession 500: session remains in active_now');
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now[0].attention_state, 'running', 'S9 stopSession 500: attention_state stays running');
  assert.strictEqual(AceLab.state.workersSummary.running, 1, 'S9 stopSession 500: workersSummary.running stays 1');
  assert.strictEqual(getEl('top-workers-dot').className, 'sdot aqua pulse', 'S9 stopSession 500: #top-workers-dot stays aqua pulse');
  assert.strictEqual(calls.filter(c => c.url.startsWith('/api/v1/bootstrap')).length, bsCountBeforeFailStop, 'S9 stopSession 500: triggers 0 bootstrap calls');
  assert(getEl('toast').classList.contains('err') && getEl('toast').innerHTML.includes('stop backend failed'), 'S9 stopSession 500: error toast shown');
  const stopSpecAfter500 = popoverHost.querySelector('[data-action="stop-specific"][data-sid="s-fail-stop"]');
  assert(stopSpecAfter500 && stopSpecAfter500.disabled === false && stopSpecAfter500.textContent.includes('Stop ALP'), 'S9 stopSession 500: popover stop button re-enabled cleanly');

  // 7e-ii: POST /workers/stop-all (arm:true) -> HTTP 500
  stopAllHandler = async (parsed, makeResp) => makeResp(500, { error: { code: 'internal_error', message: 'stop-all arm failed' } });
  const bsCountBeforeArm500 = calls.filter(c => c.url.startsWith('/api/v1/bootstrap')).length;
  await AceLab.handleStopAll();
  await flush(6);
  stopAllHandler = null;
  assert.strictEqual(AceLab.state.stopAllToken, null, 'S9 stop-all arm 500: stopAllToken stays null');
  assert.strictEqual(AceLab.state.stopAllArmedLabel, null, 'S9 stop-all arm 500: stopAllArmedLabel stays null');
  assert.strictEqual(AceLab.state.stoppingSessions.size, 0, 'S9 stop-all arm 500: stoppingSessions remains empty');
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 1, 'S9 stop-all arm 500: active_now unchanged');
  assert(AceLab.state.liveTurns['s-fail-stop'] && AceLab.state.liveTurns['s-fail-stop'].turnSeq === 6, 'S9 stop-all arm 500: liveTurn preserved intact');
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-fail-stop'], undefined, 'S9 stop-all arm 500: 0 stoppedTurnSeqs mutation');
  assert.strictEqual(calls.filter(c => c.url.startsWith('/api/v1/bootstrap')).length, bsCountBeforeArm500, 'S9 stop-all arm 500: triggers 0 bootstrap calls');
  assert(popoverHost.querySelector('#stop-all-btn') && popoverHost.querySelector('#stop-all-btn').textContent === 'Stop All (1)', 'S9 stop-all arm 500: popover stays open and disarmed');
  assert(getEl('toast').classList.contains('err') && getEl('toast').innerHTML.includes('stop-all arm failed'), 'S9 stop-all arm 500: error toast shown');

  // 7e-iii: POST /workers/stop-all arm succeeds (202), then confirm fails with HTTP 403 (invalid_confirm_token)
  stopAllHandler = async (parsed, makeResp) => {
    if (parsed.arm) {
      return makeResp(202, { confirm_token: 'tok-expired-403', expires_in_sec: 30, active_workers: 1 });
    }
    return makeResp(403, { error: { code: 'invalid_confirm_token', message: 'confirm_token invalid, expired, or already used' } });
  };
  await AceLab.handleStopAll();
  await flush(4);
  assert.strictEqual(AceLab.state.stopAllToken, 'tok-expired-403', 'S9 stop-all confirm 403: armed with HTTP 202 token');
  assert.strictEqual(popoverHost.querySelector('#stop-all-btn').textContent, 'Confirm Stop All (1)', 'S9 stop-all confirm 403: button armed before confirm');

  const bsCountBeforeConfirm403 = calls.filter(c => c.url.startsWith('/api/v1/bootstrap')).length;
  await AceLab.handleStopAll();
  await flush(6);
  stopAllHandler = null;
  assert.strictEqual(AceLab.state.stopAllToken, null, 'S9 stop-all confirm 403: stopAllToken reset to null');
  assert.strictEqual(AceLab.state.stopAllArmedLabel, null, 'S9 stop-all confirm 403: stopAllArmedLabel reset to null');
  assert.strictEqual(AceLab.state.stoppingSessions.size, 0, 'S9 stop-all confirm 403: stoppingSessions rolled back to empty');
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-fail-stop'], undefined, 'S9 stop-all confirm 403: 0 stoppedTurnSeqs mutation');
  assert(AceLab.state.liveTurns['s-fail-stop'] && AceLab.state.liveTurns['s-fail-stop'].turnSeq === 6, 'S9 stop-all confirm 403: liveTurn preserved intact');
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 1, 'S9 stop-all confirm 403: session remains in active_now');
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now[0].attention_state, 'running', 'S9 stop-all confirm 403: session attention_state remains running');
  assert.strictEqual(AceLab.state.workersSummary.running, 1, 'S9 stop-all confirm 403: workersSummary.running unchanged');
  assert.strictEqual(calls.filter(c => c.url.startsWith('/api/v1/bootstrap')).length, bsCountBeforeConfirm403, 'S9 stop-all confirm 403: triggers 0 bootstrap calls');
  assert(AceLab.state.popover && AceLab.state.popover.kind === 'workers', 'S9 stop-all confirm 403: workers popover stays open for retry');
  assert.strictEqual(popoverHost.querySelector('#stop-all-btn').textContent, 'Stop All (1)', 'S9 stop-all confirm 403: #stop-all-btn disarmed back to Stop All (1)');
  const stopSpecAfter403 = popoverHost.querySelector('[data-action="stop-specific"][data-sid="s-fail-stop"]');
  assert(stopSpecAfter403 && stopSpecAfter403.disabled === false && stopSpecAfter403.textContent.includes('Stop ALP'), 'S9 stop-all confirm 403: per-session stop button re-enabled');
  assert(getEl('toast').classList.contains('err') && getEl('toast').innerHTML.includes('confirm_token invalid, expired, or already used'), 'S9 stop-all confirm 403: 403 error toast shown');
  delete AceLab.state.liveTurns['s-fail-stop'];
  AceLab.closePopover(false);

  // 8. openWorkersPopover Stop All (N) uses Math.max(running.length, ws.warm)
  const runningOne = Object.assign({}, sRunA, { id: 's-act-1', attention_state: 'running' });
  const runningTwo = Object.assign({}, sRunB, { id: 's-act-2', attention_state: 'running' });
  AceLab.state.sessionsBuckets.active_now = [runningOne];
  AceLab.state.workersSummary = { warm: 3, max_warm: 4, running: 1 };
  AceLab.openWorkersPopover(getEl('top-workers-btn'));
  assert(getEl('popover-host').innerHTML.includes('Stop All (3)'), 'running.length=1, ws.warm=3 renders Stop All (3)');
  AceLab.closePopover(false);

  AceLab.state.sessionsBuckets.active_now = [runningOne, runningTwo];
  AceLab.state.workersSummary = { warm: 1, max_warm: 4, running: 2 };
  AceLab.openWorkersPopover(getEl('top-workers-btn'));
  assert(getEl('popover-host').innerHTML.includes('Stop All (2)'), 'running.length=2, ws.warm=1 renders Stop All (2)');
  AceLab.closePopover(false);

  AceLab.state.sessionsBuckets.active_now = [];
  AceLab.state.workersSummary = { warm: 0, max_warm: 4, running: 0 };
  AceLab.openWorkersPopover(getEl('top-workers-btn'));
  assert(!getEl('popover-host').innerHTML.includes('id="stop-all-btn"'), 'running.length=0, ws.warm=0 hides Stop All button');
  AceLab.closePopover(false);

  // 9. WS flow_progress (seq: 0) triggers coalesced loadBootstrap(true) refresh
  const flowWorkerSess = {
    id: 's-flow-w1', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
    accent_token: 'aqua', title: 'Flow Worker 1', mode: 'act', unattended_mode: false,
    role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', attention_state: 'running', turn_count: 1, updated_at: 4000
  };
  let flowBootstrapSeq = 0;
  bootstrapHandler = () => {
    flowBootstrapSeq++;
    const active = flowBootstrapSeq === 1 ? [Object.assign({}, flowWorkerSess)] : [];
    return {
      projects: [{ id: 'proj-a', monogram: 'ALP', display_name: 'alpha', accent_token: 'aqua', pinned_rank: 1, session_count: 2, needs_attention_count: 0 }],
      general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
      workers_summary: { warm: 2, max_warm: 4, running: active.length },
      quota: [{ allowed: true, bucket: 'default', remaining_ratio: 0.9, quota_warning: false }],
      offload_leases: [],
      sessions: { needs_attention: [], active_now: active, recent: [Object.assign({}, sessionMain), Object.assign({}, sOld)] },
      active_flows: [{ id: 'f-1', title: 'Build Flow', current_wave: 1, total_waves: 2, status: 'running' }],
      events_delta: [], latest_seq: 90 + flowBootstrapSeq
    };
  };
  AceLab.state.stoppedTurnSeqs = {};
  pendingTimers = [];
  const bsCountBeforeFlow = calls.filter(c => c.url.startsWith('/api/v1/bootstrap')).length;

  ws.emit('message', {
    data: JSON.stringify({ type: 'event', seq: 0, session_id: 's-flow-w1', kind: 'flow_progress', summary: 'Node started', payload: 'f-1' })
  });
  ws.emit('message', {
    data: JSON.stringify({ type: 'event', seq: 0, session_id: 's-flow-w1', kind: 'flow_progress', summary: 'Node completed', payload: 'f-1' })
  });
  await flush(30);

  assert.strictEqual(calls.filter(c => c.url.startsWith('/api/v1/bootstrap')).length, bsCountBeforeFlow + 1, 'rapid flow_progress frames trigger 1 immediate leading loadBootstrap(true)');
  assert(AceLab.state.flowsByID['f-1'] && AceLab.state.flowsByID['f-1'].id === 'f-1' && AceLab.state.flowsByID['f-1'].title === 'Build Flow', 'flat GET /api/v1/flows/f-1 wire contract hydrates state.flowsByID[f-1]');
  assert(AceLab.state.currentFlow && AceLab.state.currentFlow.id === 'f-1', 'flat GET /api/v1/flows/f-1 hydrates state.currentFlow');
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 1, 'leading bootstrap refresh updates sessionsBuckets.active_now');
  assert.strictEqual(AceLab.state.workersSummary.running, 1, 'leading bootstrap refresh updates workersSummary.running to 1');
  assert.strictEqual(getEl('top-workers-dot').className, 'sdot aqua pulse', 'leading bootstrap refresh lights #top-workers-dot aqua pulse');

  const coalesceTimers = pendingTimers.filter(t => t.ms === 80);
  assert.strictEqual(coalesceTimers.length, 1, 'exactly one 80ms coalesce timer scheduled');
  pendingTimers = pendingTimers.filter(t => t.ms !== 80);
  coalesceTimers[0].fn();
  await flush(30);

  assert.strictEqual(calls.filter(c => c.url.startsWith('/api/v1/bootstrap')).length, bsCountBeforeFlow + 2, 'coalesce timer triggers trailing loadBootstrap(true)');
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 0, 'trailing bootstrap refresh clears sessionsBuckets.active_now on completion');
  assert.strictEqual(AceLab.state.workersSummary.running, 0, 'trailing bootstrap refresh updates workersSummary.running to 0');
  assert.strictEqual(getEl('top-workers-dot').className, 'sdot green', 'trailing bootstrap refresh restores #top-workers-dot to green');

  // 10. R2 P1: Stale waiting_exec bootstrap is overridden while stopped; post-stop idle bootstrap preserves
  //     stoppedTurnSeqs for C6 late-zombie WS delta protection; cross-tab rewind_both WS session_updated AND
  //     reduced-turn_count idle bootstrap clamp (or delete on 0) stoppedTurnSeqs; offline rewind+restart
  //     post-stop running bootstrap clears stoppedTurnSeqs so rewound new turns stream cleanly.
  const makeTestBootstrap = (activeList, recentList, latestSeq, warmCount = 1) => ({
    projects: [{ id: 'proj-a', monogram: 'ALP', display_name: 'alpha', accent_token: 'aqua', pinned_rank: 1, session_count: activeList.length + recentList.length, needs_attention_count: 0 }],
    general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
    workers_summary: { warm: warmCount, max_warm: 2, running: activeList.length },
    quota: [{ allowed: true, bucket: 'default', remaining_ratio: 0.9, quota_warning: false }],
    offload_leases: [],
    sessions: { needs_attention: [], active_now: activeList, recent: recentList },
    active_flows: [], events_delta: [], latest_seq: latestSeq
  });

  // 10a. waiting_exec stop -> stale bootstrap override -> idle bootstrap preserves C6 -> rewind clamping (WS + bootstrap + turn_count=0)
  const sWaitC = {
    id: 's-wait-c', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
    accent_token: 'aqua', title: 'Waiting Exec Session C', mode: 'act', unattended_mode: false,
    role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', attention_state: 'waiting_exec', turn_count: 5, updated_at: 3200
  };
  AceLab.state.draft = null;
  AceLab.state.stoppedTurnSeqs = {};
  AceLab.state.stoppedTurnEpoch = {};
  AceLab.state.sessionsBuckets = { needs_attention: [], active_now: [Object.assign({}, sWaitC)], recent: [Object.assign({}, sOld)] };
  AceLab.state.workersSummary = { warm: 1, max_warm: 2, running: 1 };
  AceLab.state.currentSessionId = 's-wait-c';
  AceLab.state.currentSession = Object.assign({}, sWaitC);

  // Start an in-flight bootstrap BEFORE stop so stopEpochAtStart < stoppedTurnEpoch['s-wait-c'].
  const staleWaitBsDeferred = makeDeferred();
  bootstrapHandler = async () => await staleWaitBsDeferred.promise;
  const staleWaitBsPromise = AceLab.loadBootstrap(true);
  await flush(2);

  // Stop arrives via state_delta while bootstrap is in flight.
  AceLab.ingestEvent({
    seq: 98, session_id: 's-wait-c', turn_seq: 5, layer: 1, kind: 'state_delta',
    summary_text: 'Session stopped by user; prompt_queue preserved.',
    payload_json: JSON.stringify({ stopped: true, attention_state: 'idle' }),
    created_at: 3201
  }, false);
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-wait-c'], 5, 'R2 P1: state_delta stop recorded stoppedTurnSeqs[s-wait-c]=5');
  assert(Number(AceLab.state.stoppedTurnEpoch['s-wait-c']) > 0, 'R2 P1: state_delta stop recorded stoppedTurnEpoch[s-wait-c]');

  // Stale pre-stop bootstrap returns s-wait-c with attention_state: 'waiting_exec' (turn_count: 5).
  staleWaitBsDeferred.resolve(makeTestBootstrap([Object.assign({}, sWaitC)], [Object.assign({}, sOld)], 98));
  await staleWaitBsPromise;
  await flush(6);
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 0, 'R2 P1: stale bootstrap waiting_exec is overridden out of active_now');
  assert.strictEqual(AceLab.state.sessionsBuckets.recent[0].id, 's-wait-c', 'R2 P1: overridden waiting_exec session moved to recent');
  assert.strictEqual(AceLab.state.sessionsBuckets.recent[0].attention_state, 'idle', 'R2 P1: stale waiting_exec overridden to idle');
  assert.strictEqual(AceLab.state.workersSummary.running, 0, 'R2 P1: stale waiting_exec override resets workersSummary.running to 0');
  assert.strictEqual(getEl('top-workers-dot').className, 'sdot green', 'R2 P1: stale waiting_exec override keeps #top-workers-dot green');

  // Post-stop idle bootstrap with same turn_count: 5 MUST keep stoppedTurnSeqs['s-wait-c'] === 5 (C6 late-zombie protection).
  bootstrapHandler = () => makeTestBootstrap([], [Object.assign({}, sWaitC, { attention_state: 'idle', turn_count: 5 }), Object.assign({}, sOld)], 99);
  await AceLab.loadBootstrap(true);
  await flush(6);
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-wait-c'], 5, 'R2 P1 C6: post-stop idle bootstrap with turn_count=5 preserves stoppedTurnSeqs[s-wait-c]=5');
  assert(Number(AceLab.state.stoppedTurnEpoch['s-wait-c']) > 0, 'R2 P1 C6: post-stop idle bootstrap with turn_count=5 preserves stoppedTurnEpoch[s-wait-c]');
  assert.strictEqual(AceLab.ingestStreamDelta({
    type: 'stream_delta', session_id: 's-wait-c', turn_seq: 5,
    payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 })
  }), false, 'R2 P1 C6: late-zombie turn_start for stopped turn_seq=5 is rejected after idle bootstrap');
  assert.strictEqual(AceLab.ingestStreamDelta({
    type: 'stream_delta', session_id: 's-wait-c', turn_seq: 5,
    payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 2, text: 'zombie delta' })
  }), false, 'R2 P1 C6: late-zombie text_delta for stopped turn_seq=5 is rejected after idle bootstrap');
  assert.strictEqual(AceLab.state.liveTurns['s-wait-c'], undefined, 'R2 P1 C6: rejected zombie deltas create zero liveTurns entry');

  // Adversarial control: non-rewind session_updated does NOT clamp or delete stoppedTurnSeqs.
  sessionDetailHandler = (sid, url, makeResp) => {
    if (sid !== 's-wait-c') return null;
    return makeResp(200, {
      session: Object.assign({}, sWaitC, { attention_state: 'idle', turn_count: 5 }),
      events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null
    });
  };
  ws.emit('message', {
    data: JSON.stringify({
      type: 'event', seq: 0, session_id: 's-wait-c', kind: 'session_updated',
      payload: JSON.stringify({ reason: 'title_changed', new_turn_count: 0 })
    })
  });
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-wait-c'], 5, 'R2 P1 adversarial: non-rewind session_updated preserves stoppedTurnSeqs=5');
  await flush(8);
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-wait-c'], 5, 'R2 P1 adversarial: non-rewind session_updated post-refresh preserves stoppedTurnSeqs=5');

  // Cross-tab rewind via WS session_updated (reason:"rewind_both", new_turn_count:2) clamps stoppedTurnSeqs synchronously to 2.
  bootstrapHandler = () => makeTestBootstrap([], [Object.assign({}, sWaitC, { attention_state: 'idle', turn_count: 2 }), Object.assign({}, sOld)], 100);
  sessionDetailHandler = (sid, url, makeResp) => {
    if (sid !== 's-wait-c') return null;
    return makeResp(200, {
      session: Object.assign({}, sWaitC, { attention_state: 'idle', turn_count: 2 }),
      events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null
    });
  };
  ws.emit('message', {
    data: JSON.stringify({
      type: 'event', seq: 0, session_id: 's-wait-c', kind: 'session_updated',
      payload: JSON.stringify({ reason: 'rewind_both', new_turn_count: 2 })
    })
  });
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-wait-c'], 2, 'R2 P1: WS session_updated rewind_both clamps stoppedTurnSeqs[s-wait-c] synchronously to 2');
  await flush(8);
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-wait-c'], 2, 'R2 P1: clamped stoppedTurnSeqs[s-wait-c]=2 remains 2 after rewound idle bootstrap');
  assert.strictEqual(AceLab.ingestStreamDelta({
    type: 'stream_delta', session_id: 's-wait-c', turn_seq: 2,
    payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 })
  }), false, 'R2 P1: clamped stoppedTurnSeqs=2 still blocks turn_seq <= 2');

  // New turn 3 (<= prior stoppedTurnSeq 5, > clamped 2) streams cleanly and appears in ACTIVE NOW.
  const sWaitCRewound = Object.assign({}, sWaitC, { attention_state: 'running', turn_count: 3, updated_at: 3250 });
  sessionDetailHandler = (sid, url, makeResp) => {
    if (sid !== 's-wait-c') return null;
    return makeResp(200, {
      session: Object.assign({}, sWaitCRewound),
      events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null,
      active_turn: { turn_seq: 3, update_seq: 1, phase: 'streaming', text: 'Rewound new turn 3 prose' }
    });
  };
  await AceLab.syncCurrentSessionState('s-wait-c', 'session_updated');
  await flush(6);
  assert.strictEqual(AceLab.state.currentSession.attention_state, 'running', 'R2 P1: rewound new turn 3 is NOT forced to idle by syncCurrentSessionState');
  assert(AceLab.state.liveTurns['s-wait-c'] && AceLab.state.liveTurns['s-wait-c'].turnSeq === 3, 'R2 P1: rewound new turn 3 hydrates active_turn cleanly');
  assert.strictEqual(AceLab.ingestStreamDelta({
    type: 'stream_delta', session_id: 's-wait-c', turn_seq: 3,
    payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 2, text: ' continued' })
  }), true, 'R2 P1: rewound new turn 3 accepts live stream_delta after WS rewind_both clamp');
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-wait-c'], undefined, 'R2 P1: live turn 3 delta clears clamped stoppedTurnSeqs[s-wait-c]');

  bootstrapHandler = () => makeTestBootstrap([Object.assign({}, sWaitCRewound)], [Object.assign({}, sOld)], 101);
  await AceLab.loadBootstrap(true);
  await flush(6);
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 1, 'R2 P1: rewound new turn 3 appears in active_now');
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now[0].attention_state, 'running', 'R2 P1: rewound new turn 3 stays running after bootstrap');
  assert(getEl('sidebar-sections').innerHTML.includes('ACTIVE NOW'), 'R2 P1: rewound new turn 3 renders ACTIVE NOW in sidebar');
  delete AceLab.state.liveTurns['s-wait-c'];

  // Idle bootstrap with reduced turn_count: 2 < 5 clamps stoppedTurnSeqs to 2 (without WS session_updated),
  // allowing new turn 3 to stream cleanly; idle bootstrap with turn_count: 0 deletes stoppedTurnSeqs & stoppedTurnEpoch.
  AceLab.state.stopEpoch = Number(AceLab.state.stopEpoch || 0) + 1;
  AceLab.state.stoppedTurnSeqs['s-wait-c'] = 5;
  AceLab.state.stoppedTurnEpoch['s-wait-c'] = AceLab.state.stopEpoch;
  bootstrapHandler = () => makeTestBootstrap([], [Object.assign({}, sWaitC, { attention_state: 'idle', turn_count: 2 }), Object.assign({}, sOld)], 102);
  await AceLab.loadBootstrap(true);
  await flush(6);
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-wait-c'], 2, 'R2 P1: idle bootstrap with reduced turn_count=2 < 5 clamps stoppedTurnSeqs[s-wait-c] to 2');
  assert.strictEqual(AceLab.ingestStreamDelta({
    type: 'stream_delta', session_id: 's-wait-c', turn_seq: 3,
    payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 })
  }), true, 'R2 P1: after idle bootstrap clamp to 2, new turn 3 turn_start streams cleanly');
  assert.strictEqual(AceLab.ingestStreamDelta({
    type: 'stream_delta', session_id: 's-wait-c', turn_seq: 3,
    payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 2, text: 'bootstrap-clamped turn 3' })
  }), true, 'R2 P1: after idle bootstrap clamp to 2, new turn 3 text_delta streams cleanly');
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-wait-c'], undefined, 'R2 P1: new turn 3 delta clears bootstrap-clamped stoppedTurnSeqs');
  bootstrapHandler = () => makeTestBootstrap([Object.assign({}, sWaitCRewound)], [Object.assign({}, sOld)], 103);
  await AceLab.loadBootstrap(true);
  await flush(6);
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 1, 'R2 P1: bootstrap-clamped new turn 3 appears in active_now');
  assert(getEl('sidebar-sections').innerHTML.includes('ACTIVE NOW'), 'R2 P1: bootstrap-clamped new turn 3 renders ACTIVE NOW in sidebar');
  delete AceLab.state.liveTurns['s-wait-c'];

  AceLab.state.stopEpoch = Number(AceLab.state.stopEpoch || 0) + 1;
  AceLab.state.stoppedTurnSeqs['s-wait-c'] = 5;
  AceLab.state.stoppedTurnEpoch['s-wait-c'] = AceLab.state.stopEpoch;
  bootstrapHandler = () => makeTestBootstrap([], [Object.assign({}, sWaitC, { attention_state: 'idle', turn_count: 0 }), Object.assign({}, sOld)], 104);
  await AceLab.loadBootstrap(true);
  await flush(6);
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-wait-c'], undefined, 'R2 P1: idle bootstrap with turn_count=0 deletes stoppedTurnSeqs[s-wait-c]');
  assert.strictEqual(AceLab.state.stoppedTurnEpoch['s-wait-c'], undefined, 'R2 P1: idle bootstrap with turn_count=0 deletes stoppedTurnEpoch[s-wait-c]');

  // WS session_updated with rewind_both and new_turn_count: 0 also deletes stoppedTurnSeqs & stoppedTurnEpoch.
  AceLab.state.stopEpoch = Number(AceLab.state.stopEpoch || 0) + 1;
  AceLab.state.stoppedTurnSeqs['s-wait-c'] = 5;
  AceLab.state.stoppedTurnEpoch['s-wait-c'] = AceLab.state.stopEpoch;
  sessionDetailHandler = (sid, url, makeResp) => {
    if (sid !== 's-wait-c') return null;
    return makeResp(200, {
      session: Object.assign({}, sWaitC, { attention_state: 'idle', turn_count: 0 }),
      events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null
    });
  };
  ws.emit('message', {
    data: JSON.stringify({
      type: 'session_updated', session_id: 's-wait-c',
      payload: JSON.stringify({ reason: 'rewind_both', new_turn_count: 0 })
    })
  });
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-wait-c'], undefined, 'R2 P1: WS session_updated rewind_both new_turn_count=0 deletes stoppedTurnSeqs');
  assert.strictEqual(AceLab.state.stoppedTurnEpoch['s-wait-c'], undefined, 'R2 P1: WS session_updated rewind_both new_turn_count=0 deletes stoppedTurnEpoch');
  await flush(8);
  sessionDetailHandler = null;

  // 10b. HTTP stopSession('s-run-a') (turn_count: 3) -> idle bootstrap (turn_count: 3) ->
  //      (i) cross-tab rewind_both (new_turn_count: 1) AND
  //      (ii) offline rewind+restart post-stop running bootstrap (turn_count: 2)
  //      both clear/clamp stoppedTurnSeqs['s-run-a'] so turn 2 streams cleanly.
  const sRunAR2 = Object.assign({}, sRunA, { attention_state: 'running', turn_count: 3, updated_at: 3300 });
  AceLab.state.stoppedTurnSeqs = {};
  AceLab.state.stoppedTurnEpoch = {};
  AceLab.state.events = [];
  AceLab.state.sessionsBuckets = { needs_attention: [], active_now: [Object.assign({}, sRunAR2)], recent: [Object.assign({}, sOld)] };
  AceLab.state.workersSummary = { warm: 1, max_warm: 2, running: 1 };
  AceLab.state.currentSessionId = 's-run-a';
  AceLab.state.currentSession = Object.assign({}, sRunAR2);
  bootstrapHandler = () => makeTestBootstrap([], [Object.assign({}, sRunAR2, { attention_state: 'idle', turn_count: 3 }), Object.assign({}, sOld)], 105);
  sessionDetailHandler = (sid, url, makeResp) => {
    if (sid !== 's-run-a') return null;
    return makeResp(200, {
      session: Object.assign({}, sRunAR2, { attention_state: 'idle', turn_count: 3 }),
      events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null
    });
  };
  await AceLab.stopSession('s-run-a');
  await flush(8);
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-run-a'], 3, 'R2 P1 10b(i): HTTP stopSession + idle bootstrap(turn_count=3) preserves stoppedTurnSeqs[s-run-a]=3');
  assert.strictEqual(AceLab.ingestStreamDelta({
    type: 'stream_delta', session_id: 's-run-a', turn_seq: 3,
    payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 })
  }), false, 'R2 P1 10b(i): C6 blocks late-zombie turn_seq=3 after HTTP stopSession');

  bootstrapHandler = () => makeTestBootstrap([], [Object.assign({}, sRunAR2, { attention_state: 'idle', turn_count: 1 }), Object.assign({}, sOld)], 106);
  sessionDetailHandler = (sid, url, makeResp) => {
    if (sid !== 's-run-a') return null;
    return makeResp(200, {
      session: Object.assign({}, sRunAR2, { attention_state: 'idle', turn_count: 1 }),
      events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null
    });
  };
  ws.emit('message', {
    data: JSON.stringify({
      type: 'session_updated', session_id: 's-run-a',
      payload: JSON.stringify({ reason: 'rewind_both', new_turn_count: 1 })
    })
  });
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-run-a'], 1, 'R2 P1 10b(i): cross-tab rewind_both(new_turn_count=1) clamps stoppedTurnSeqs[s-run-a] to 1');
  await flush(8);
  assert.strictEqual(AceLab.ingestStreamDelta({
    type: 'stream_delta', session_id: 's-run-a', turn_seq: 2,
    payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 })
  }), true, 'R2 P1 10b(i): turn 2 turn_start streams cleanly after rewind_both clamp to 1');
  assert.strictEqual(AceLab.ingestStreamDelta({
    type: 'stream_delta', session_id: 's-run-a', turn_seq: 2,
    payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 2, text: 'Rewound turn 2 prose' })
  }), true, 'R2 P1 10b(i): turn 2 text_delta streams cleanly after rewind_both clamp to 1');
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-run-a'], undefined, 'R2 P1 10b(i): turn 2 streaming clears stoppedTurnSeqs[s-run-a]');
  assert.strictEqual(AceLab.state.liveTurns['s-run-a'].text, 'Rewound turn 2 prose', 'R2 P1 10b(i): liveTurns[s-run-a] accumulated turn 2 prose');
  delete AceLab.state.liveTurns['s-run-a'];

  // 10b(ii): Offline rewind+restart (no WS session_updated): HTTP stopSession(turn_count=3) -> idle bootstrap(3) ->
  //          post-stop running bootstrap(turn_count=2) clears stoppedTurnSeqs['s-run-a'] so turn 2 streams cleanly.
  AceLab.state.stoppedTurnSeqs = {};
  AceLab.state.stoppedTurnEpoch = {};
  AceLab.state.sessionsBuckets = { needs_attention: [], active_now: [Object.assign({}, sRunAR2)], recent: [Object.assign({}, sOld)] };
  AceLab.state.workersSummary = { warm: 1, max_warm: 2, running: 1 };
  AceLab.state.currentSessionId = 's-run-a';
  AceLab.state.currentSession = Object.assign({}, sRunAR2);
  bootstrapHandler = () => makeTestBootstrap([], [Object.assign({}, sRunAR2, { attention_state: 'idle', turn_count: 3 }), Object.assign({}, sOld)], 107);
  sessionDetailHandler = (sid, url, makeResp) => {
    if (sid !== 's-run-a') return null;
    return makeResp(200, {
      session: Object.assign({}, sRunAR2, { attention_state: 'idle', turn_count: 3 }),
      events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null
    });
  };
  await AceLab.stopSession('s-run-a');
  await flush(8);
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-run-a'], 3, 'R2 P1 10b(ii): HTTP stopSession + idle bootstrap(turn_count=3) preserves stoppedTurnSeqs[s-run-a]=3');
  assert(Number(AceLab.state.stoppedTurnEpoch['s-run-a']) > 0, 'R2 P1 10b(ii): stoppedTurnEpoch[s-run-a] recorded');

  const sRunARestarted = Object.assign({}, sRunAR2, { attention_state: 'running', turn_count: 2, updated_at: 3350 });
  bootstrapHandler = () => makeTestBootstrap([Object.assign({}, sRunARestarted)], [Object.assign({}, sOld)], 108);
  await AceLab.loadBootstrap(true);
  await flush(6);
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-run-a'], undefined, 'R2 P1 10b(ii): post-stop running bootstrap(turn_count=2) clears stoppedTurnSeqs[s-run-a]');
  assert.strictEqual(AceLab.state.stoppedTurnEpoch['s-run-a'], undefined, 'R2 P1 10b(ii): post-stop running bootstrap(turn_count=2) clears stoppedTurnEpoch[s-run-a]');
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 1, 'R2 P1 10b(ii): restarted turn 2 stays in active_now');
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now[0].attention_state, 'running', 'R2 P1 10b(ii): restarted turn 2 stays running');
  assert.strictEqual(AceLab.state.currentSession.attention_state, 'running', 'R2 P1 10b(ii): currentSession updated to running');
  assert(getEl('sidebar-sections').innerHTML.includes('ACTIVE NOW'), 'R2 P1 10b(ii): sidebar renders ACTIVE NOW for restarted turn 2');
  assert.strictEqual(getEl('top-workers-dot').className, 'sdot aqua pulse', 'R2 P1 10b(ii): #top-workers-dot shows aqua pulse');
  assert.strictEqual(AceLab.ingestStreamDelta({
    type: 'stream_delta', session_id: 's-run-a', turn_seq: 2,
    payload: JSON.stringify({ delta_kind: 'text_delta', update_seq: 1, text: 'Offline restart turn 2' })
  }), true, 'R2 P1 10b(ii): turn 2 streams cleanly via ingestStreamDelta after offline rewind+restart');
  assert(AceLab.state.liveTurns['s-run-a'] && AceLab.state.liveTurns['s-run-a'].turnSeq === 2 && AceLab.state.liveTurns['s-run-a'].text === 'Offline restart turn 2', 'R2 P1 10b(ii): liveTurns[s-run-a] records turn 2 text');
  delete AceLab.state.liveTurns['s-run-a'];
  sessionDetailHandler = null;

  // 11. R2 P2-1: selectSession(sid) stale-busy override clamps stale running/waiting_exec (turn_count <= stoppedTurnSeqs[sid]) to idle,
  //     while newer turn_count > stoppedTurnSeqs[sid] stays running and clears stoppedTurnSeqs.
  const sSelStale = {
    id: 's-sel-stale', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
    accent_token: 'aqua', title: 'SelectSession Stale Busy', mode: 'act', unattended_mode: false,
    role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', attention_state: 'running', turn_count: 5, updated_at: 3400
  };
  AceLab.state.draft = null;
  AceLab.state.stoppedTurnSeqs = { 's-sel-stale': 5 };
  AceLab.state.stoppedTurnEpoch = { 's-sel-stale': Number(AceLab.state.stopEpoch || 1) };
  delete AceLab.state.liveTurns['s-sel-stale'];

  // 11a: stale running with turn_count === stoppedTurnSeqs[sid] (5 <= 5) -> clamped to idle, stale active_turn ignored.
  sessionDetailHandler = (sid, url, makeResp) => {
    if (sid !== 's-sel-stale') return null;
    return makeResp(200, {
      session: Object.assign({}, sSelStale, { attention_state: 'running', turn_count: 5 }),
      events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null,
      active_turn: { turn_seq: 5, update_seq: 2, phase: 'streaming', text: 'stale turn 5 snapshot' }
    });
  };
  await AceLab.selectSession('s-sel-stale');
  await flush(6);
  assert.strictEqual(AceLab.state.currentSession.id, 's-sel-stale', 'R2 P2-1: selectSession loaded s-sel-stale');
  assert.strictEqual(AceLab.state.currentSession.attention_state, 'idle', 'R2 P2-1: selectSession clamps stale running (turn_count=5 <= stopped=5) to idle');
  assert.strictEqual(AceLab.state.liveTurns['s-sel-stale'], undefined, 'R2 P2-1: selectSession ignores stale active_turn for stopped turn 5');
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-sel-stale'], 5, 'R2 P2-1: selectSession preserves stoppedTurnSeqs=5 when turn_count <= 5');

  // 11b: stale waiting_exec with turn_count < stoppedTurnSeqs[sid] (4 <= 5) -> clamped to idle.
  sessionDetailHandler = (sid, url, makeResp) => {
    if (sid !== 's-sel-stale') return null;
    return makeResp(200, {
      session: Object.assign({}, sSelStale, { attention_state: 'waiting_exec', turn_count: 4 }),
      events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null
    });
  };
  await AceLab.selectSession('s-sel-stale');
  await flush(6);
  assert.strictEqual(AceLab.state.currentSession.attention_state, 'idle', 'R2 P2-1: selectSession clamps stale waiting_exec (turn_count=4 <= stopped=5) to idle');
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-sel-stale'], 5, 'R2 P2-1: selectSession preserves stoppedTurnSeqs=5 for waiting_exec turn_count=4');

  // 11c: positive control — newer turn_count=6 > stopped=5 stays running, clears stoppedTurnSeqs/Epoch, hydrates turn 6.
  sessionDetailHandler = (sid, url, makeResp) => {
    if (sid !== 's-sel-stale') return null;
    return makeResp(200, {
      session: Object.assign({}, sSelStale, { attention_state: 'running', turn_count: 6 }),
      events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null,
      active_turn: { turn_seq: 6, update_seq: 1, phase: 'streaming', text: 'fresh turn 6' }
    });
  };
  await AceLab.selectSession('s-sel-stale');
  await flush(6);
  assert.strictEqual(AceLab.state.currentSession.attention_state, 'running', 'R2 P2-1 positive control: selectSession keeps running when turn_count=6 > stopped=5');
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-sel-stale'], undefined, 'R2 P2-1 positive control: selectSession clears stoppedTurnSeqs when turn_count > stopped');
  assert.strictEqual(AceLab.state.stoppedTurnEpoch['s-sel-stale'], undefined, 'R2 P2-1 positive control: selectSession clears stoppedTurnEpoch when turn_count > stopped');
  assert(AceLab.state.liveTurns['s-sel-stale'] && AceLab.state.liveTurns['s-sel-stale'].turnSeq === 6, 'R2 P2-1 positive control: selectSession hydrates active_turn for turn 6');
  delete AceLab.state.liveTurns['s-sel-stale'];

  // 11d: stoppingSessions in-flight guard clamps waiting_exec to idle even without stoppedTurnSeqs.
  AceLab.state.stoppingSessions.add('s-sel-stale');
  sessionDetailHandler = (sid, url, makeResp) => {
    if (sid !== 's-sel-stale') return null;
    return makeResp(200, {
      session: Object.assign({}, sSelStale, { attention_state: 'waiting_exec', turn_count: 7 }),
      events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null
    });
  };
  await AceLab.selectSession('s-sel-stale');
  await flush(6);
  assert.strictEqual(AceLab.state.currentSession.attention_state, 'idle', 'R2 P2-1: selectSession clamps waiting_exec to idle while session is in stoppingSessions');
  AceLab.state.stoppingSessions.delete('s-sel-stale');
  delete AceLab.state.liveTurns['s-sel-stale'];
  sessionDetailHandler = null;

  // 12. R2 P2-2: postSessionMessage preFlightTurnSeq & running-state cleanup when stopSession runs
  //     while POST /messages (returning { delivery:'send', status:'accepted', event_seq } with NO turn_seq)
  //     is in flight and deletes liveTurns[sid].
  // 12a: Same-session in-flight send + stopSession -> stoppedDuringFlight records next turn_seq (5), sends follow-up /stop, clears running state.
  const sSendStop = {
    id: 's-send-stop', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
    accent_token: 'aqua', title: 'In-Flight Send Stop Session', mode: 'act', unattended_mode: false,
    role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', attention_state: 'idle', turn_count: 4, updated_at: 3500
  };
  AceLab.state.draft = null;
  AceLab.state.events = [];
  AceLab.state.optimisticMessages = [];
  AceLab.state.sendStopGen = {};
  AceLab.state.stoppedTurnSeqs = {};
  AceLab.state.stoppedTurnEpoch = {};
  AceLab.state.currentSessionId = 's-send-stop';
  AceLab.state.currentSession = Object.assign({}, sSendStop);
  AceLab.state.sessionsBuckets = { needs_attention: [], active_now: [], recent: [Object.assign({}, sSendStop), Object.assign({}, sOld)] };
  AceLab.state.workersSummary = { warm: 1, max_warm: 2, running: 0 };
  delete AceLab.state.liveTurns['s-send-stop'];

  const msgDeferred1 = makeDeferred();
  postMessageHandler = async (sid, parsed, makeResp) => {
    assert.strictEqual(sid, 's-send-stop', 'R2 P2-2 12a: POST /messages targets s-send-stop');
    return await msgDeferred1.promise;
  };
  const stopCallsBefore12a = calls.filter(c => c.url === '/api/v1/sessions/s-send-stop/stop' && c.method === 'POST').length;
  const sendPromise12a = AceLab.sendComposerMessage('send', 'Launch turn 5 while stopping');
  await flush(4);
  assert(AceLab.state.liveTurns['s-send-stop'] && AceLab.state.liveTurns['s-send-stop'].turnSeq === 5, 'R2 P2-2 12a: sendComposerMessage created optimistic liveTurns with turnSeq=5');

  // stopSession runs while POST /messages is still in flight and deletes liveTurns['s-send-stop'].
  bootstrapHandler = () => makeTestBootstrap([], [Object.assign({}, sSendStop, { attention_state: 'idle', turn_count: 4 }), Object.assign({}, sOld)], 109);
  sessionDetailHandler = (sid, url, makeResp) => {
    if (sid !== 's-send-stop') return null;
    return makeResp(200, {
      session: Object.assign({}, sSendStop, { attention_state: 'idle', turn_count: 4 }),
      events: [], has_more: false, oldest_seq: 0, checkpoints: [], prompt_queue: [], handoff_card: null
    });
  };
  await AceLab.stopSession('s-send-stop');
  await flush(6);
  assert.strictEqual(AceLab.state.liveTurns['s-send-stop'], undefined, 'R2 P2-2 12a: stopSession deleted liveTurns[s-send-stop] while POST /messages was in flight');
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-send-stop'], 4, 'R2 P2-2 12a: stopSession only recorded confirmed turn_count=4 before POST /messages resolved');

  // Simulate session appearing running right before POST /messages resolves so we verify stoppedDuringFlight clears running state cleanly.
  const sSendStopRunning = Object.assign({}, sSendStop, { attention_state: 'running', turn_count: 4, updated_at: 3505 });
  AceLab.state.currentSession = Object.assign({}, sSendStopRunning);
  AceLab.state.sessionsBuckets = { needs_attention: [], active_now: [Object.assign({}, sSendStopRunning)], recent: [Object.assign({}, sOld)] };
  AceLab.state.workersSummary = { warm: 1, max_warm: 2, running: 1 };
  AceLab.renderSidebar();
  AceLab.renderTopStatus();
  assert.strictEqual(getEl('top-workers-dot').className, 'sdot aqua pulse', 'R2 P2-2 12a: pre-resolve running state lights #top-workers-dot aqua pulse');

  let checkedPostMsgCleanup12a = false;
  bootstrapHandler = () => {
    assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-send-stop'], 5, 'R2 P2-2 12a: stoppedDuringFlight recorded preFlightTurnSeq=5 before post-stop bootstrap');
    assert.strictEqual(AceLab.state.liveTurns['s-send-stop'], undefined, 'R2 P2-2 12a: stoppedDuringFlight kept liveTurns[s-send-stop] deleted');
    assert.strictEqual(AceLab.state.currentSession.attention_state, 'idle', 'R2 P2-2 12a: stoppedDuringFlight cleared currentSession.attention_state to idle');
    assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 0, 'R2 P2-2 12a: stoppedDuringFlight removed s-send-stop from active_now');
    assert.strictEqual(AceLab.state.sessionsBuckets.recent[0].id, 's-send-stop', 'R2 P2-2 12a: stoppedDuringFlight moved s-send-stop to recent');
    assert.strictEqual(AceLab.state.sessionsBuckets.recent[0].attention_state, 'idle', 'R2 P2-2 12a: stoppedDuringFlight set recent entry attention_state to idle');
    assert.strictEqual(AceLab.state.workersSummary.running, 0, 'R2 P2-2 12a: stoppedDuringFlight reset workersSummary.running to 0');
    assert.strictEqual(getEl('top-workers-dot').className, 'sdot green', 'R2 P2-2 12a: stoppedDuringFlight switched #top-workers-dot to green');
    assert(!getEl('sidebar-sections').innerHTML.includes('ACTIVE NOW'), 'R2 P2-2 12a: stoppedDuringFlight removed ACTIVE NOW from sidebar');
    checkedPostMsgCleanup12a = true;
    return makeTestBootstrap([], [Object.assign({}, sSendStop, { attention_state: 'idle', turn_count: 5 }), Object.assign({}, sOld)], 110);
  };

  // Resolve POST /messages with NO turn_seq (matches real server wire contract { delivery:'send', status:'accepted', event_seq }).
  msgDeferred1.resolve({
    ok: true, status: 200,
    headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
    json: async () => ({ delivery: 'send', status: 'accepted', event_seq: 120 }),
    text: async () => JSON.stringify({ delivery: 'send', status: 'accepted', event_seq: 120 })
  });
  await sendPromise12a;
  await flush(8);
  assert.strictEqual(checkedPostMsgCleanup12a, true, 'R2 P2-2 12a: stoppedDuringFlight triggered post-stop bootstrap check');
  assert.strictEqual(calls.filter(c => c.url === '/api/v1/sessions/s-send-stop/stop' && c.method === 'POST').length, stopCallsBefore12a + 2, 'R2 P2-2 12a: sent initial stop + follow-up stoppedDuringFlight stop');
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-send-stop'], 5, 'R2 P2-2 12a: stoppedTurnSeqs[s-send-stop]=5 persists after post-stop idle bootstrap');
  assert.strictEqual(AceLab.ingestStreamDelta({
    type: 'stream_delta', session_id: 's-send-stop', turn_seq: 5,
    payload: JSON.stringify({ delta_kind: 'turn_start', update_seq: 1 })
  }), false, 'R2 P2-2 12a: late zombie turn_seq=5 delta is rejected after stoppedDuringFlight');

  // 12b: Explicit preFlightTurnSeq priority proof: preFlightTurnSeq=8 strictly exceeds prevStopped+1 (5) and curTurn fallback (1)
  //      when user switches away before stopping s-send-bg from Workers popover while POST /messages is in flight.
  const sSendBg = {
    id: 's-send-bg', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
    accent_token: 'aqua', title: 'Background Send Stop Session', mode: 'act', unattended_mode: false,
    role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', attention_state: 'idle', turn_count: 4, updated_at: 3600
  };
  AceLab.state.currentSessionId = 's-send-bg';
  AceLab.state.currentSession = Object.assign({}, sSendBg);
  AceLab.state.events = [
    { seq: 110, session_id: 's-send-bg', turn_seq: 7, layer: 1, kind: 'assistant_message', summary_text: 'Turn 7 complete', created_at: 3590 }
  ];
  AceLab.state.sessionsBuckets = { needs_attention: [], active_now: [], recent: [Object.assign({}, sSendBg), Object.assign({}, sessionMain)] };
  AceLab.state.workersSummary = { warm: 1, max_warm: 2, running: 0 };
  AceLab.state.stoppedTurnSeqs = {};
  AceLab.state.stoppedTurnEpoch = {};
  delete AceLab.state.liveTurns['s-send-bg'];

  const msgDeferred2 = makeDeferred();
  postMessageHandler = async (sid, parsed, makeResp) => {
    assert.strictEqual(sid, 's-send-bg', 'R2 P2-2 12b: POST /messages targets s-send-bg');
    return await msgDeferred2.promise;
  };
  const sendPromise12b = AceLab.sendComposerMessage('send', 'Launch turn 8 then switch away and stop');
  await flush(4);
  assert(AceLab.state.liveTurns['s-send-bg'] && AceLab.state.liveTurns['s-send-bg'].turnSeq === 8, 'R2 P2-2 12b: optimistic liveTurns captured next turnSeq=8 (from events turn_seq=7 + 1)');

  // Switch active view to sessionMain before stopping s-send-bg.
  AceLab.state.currentSessionId = 's-1';
  AceLab.state.currentSession = Object.assign({}, sessionMain);
  AceLab.state.events = [];
  bootstrapHandler = () => makeTestBootstrap([], [Object.assign({}, sSendBg, { attention_state: 'idle', turn_count: 4 }), Object.assign({}, sessionMain)], 111);
  await AceLab.stopSession('s-send-bg');
  await flush(6);
  assert.strictEqual(AceLab.state.liveTurns['s-send-bg'], undefined, 'R2 P2-2 12b: stopSession deleted liveTurns[s-send-bg]');
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-send-bg'], 4, 'R2 P2-2 12b: stopSession only saw stale turn_count=4 (prevStopped+1=5 < preFlightTurnSeq=8)');

  // Put s-send-bg in active_now as running before POST /messages resolves (no turn_seq).
  const sSendBgRunning = Object.assign({}, sSendBg, { attention_state: 'running', turn_count: 8, updated_at: 3605 });
  AceLab.state.sessionsBuckets = { needs_attention: [], active_now: [Object.assign({}, sSendBgRunning)], recent: [Object.assign({}, sessionMain)] };
  AceLab.state.workersSummary = { warm: 1, max_warm: 2, running: 1 };
  AceLab.renderSidebar();
  AceLab.renderTopStatus();

  let checkedPostMsgCleanup12b = false;
  bootstrapHandler = () => {
    assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-send-bg'], 8, 'R2 P2-2 12b: stoppedDuringFlight recorded preFlightTurnSeq=8 (> prevStopped+1=5 and curTurn fallback=1)');
    assert.strictEqual(AceLab.state.liveTurns['s-send-bg'], undefined, 'R2 P2-2 12b: liveTurns[s-send-bg] remains deleted');
    assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 0, 'R2 P2-2 12b: stoppedDuringFlight removed background s-send-bg from active_now');
    const bgRecent = AceLab.state.sessionsBuckets.recent.find(s => s && s.id === 's-send-bg');
    assert(bgRecent && bgRecent.attention_state === 'idle', 'R2 P2-2 12b: stoppedDuringFlight set background s-send-bg attention_state to idle in recent');
    assert.strictEqual(AceLab.state.workersSummary.running, 0, 'R2 P2-2 12b: stoppedDuringFlight reset workersSummary.running to 0');
    assert.strictEqual(getEl('top-workers-dot').className, 'sdot green', 'R2 P2-2 12b: stoppedDuringFlight switched #top-workers-dot to green');
    checkedPostMsgCleanup12b = true;
    return makeTestBootstrap([], [Object.assign({}, sSendBg, { attention_state: 'idle', turn_count: 8 }), Object.assign({}, sessionMain)], 112);
  };
  msgDeferred2.resolve({
    ok: true, status: 200,
    headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
    json: async () => ({ delivery: 'send', status: 'accepted', event_seq: 125 }),
    text: async () => JSON.stringify({ delivery: 'send', status: 'accepted', event_seq: 125 })
  });
  await sendPromise12b;
  await flush(8);
  assert.strictEqual(checkedPostMsgCleanup12b, true, 'R2 P2-2 12b: background stoppedDuringFlight triggered cleanup and bootstrap check');
  assert.strictEqual(AceLab.state.stoppedTurnSeqs['s-send-bg'], 8, 'R2 P2-2 12b: stoppedTurnSeqs[s-send-bg]=8 persists after post-stop idle bootstrap');
  postMessageHandler = null;
  sessionDetailHandler = null;

  // 13. R2 P2-3: handleStopAll() double-click guard sends strictly 1 confirm POST while in flight,
  //     disables #stop-all-btn while state.stopAllInFlight is true, and restores state on completion or error.
  const sStopGuard = {
    id: 's-stop-guard', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
    accent_token: 'aqua', title: 'StopAll Guard Session', mode: 'act', unattended_mode: false,
    role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', attention_state: 'running', turn_count: 2, updated_at: 3700
  };
  AceLab.state.stopAllToken = null;
  AceLab.state.stopAllArmedLabel = null;
  AceLab.state.stopAllInFlight = false;
  AceLab.state.stoppedTurnSeqs = {};
  AceLab.state.stoppedTurnEpoch = {};
  AceLab.state.sessionsBuckets = { needs_attention: [], active_now: [Object.assign({}, sStopGuard)], recent: [Object.assign({}, sOld)] };
  AceLab.state.workersSummary = { warm: 2, max_warm: 4, running: 1 };
  AceLab.state.currentSessionId = 's-1';
  AceLab.state.currentSession = Object.assign({}, sessionMain);
  AceLab.renderTopStatus();
  AceLab.openWorkersPopover(getEl('top-workers-btn'));
  assert(popoverHost.querySelector('#stop-all-btn') && popoverHost.querySelector('#stop-all-btn').disabled === false, 'R2 P2-3: #stop-all-btn initially enabled');

  // 13a: Concurrent double-click during arm sends strictly 1 arm POST and disables #stop-all-btn while in flight.
  const armGuardDeferred = makeDeferred();
  let armGuardReqs = 0;
  stopAllHandler = async (parsed, makeResp) => {
    if (parsed.arm) {
      armGuardReqs++;
      return await armGuardDeferred.promise;
    }
    return makeResp(500, { error: { code: 'unexpected', message: 'unexpected confirm during arm phase' } });
  };
  const armPostsBefore = calls.filter(c => c.url === '/api/v1/workers/stop-all' && c.method === 'POST').length;
  const pArm1 = AceLab.handleStopAll();
  const pArm2 = AceLab.handleStopAll();
  await flush(4);
  assert.strictEqual(AceLab.state.stopAllInFlight, true, 'R2 P2-3 arm: state.stopAllInFlight is true while arm is in flight');
  assert(popoverHost.querySelector('#stop-all-btn') && popoverHost.querySelector('#stop-all-btn').disabled === true, 'R2 P2-3 arm: #stop-all-btn is disabled while arm is in flight');
  assert(popoverHost.innerHTML.includes('id="stop-all-btn" data-action="stop-all" disabled'), 'R2 P2-3 arm: rendered #stop-all-btn carries disabled attribute');
  assert.strictEqual(armGuardReqs, 1, 'R2 P2-3 arm: concurrent handleStopAll() sends strictly 1 arm request');
  assert.strictEqual(calls.filter(c => c.url === '/api/v1/workers/stop-all' && c.method === 'POST').length, armPostsBefore + 1, 'R2 P2-3 arm: fetch log records strictly 1 POST /workers/stop-all');

  armGuardDeferred.resolve({
    ok: true, status: 202,
    headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
    json: async () => ({ confirm_token: 'tok-dbl-guard', expires_in_sec: 30, active_workers: 2 }),
    text: async () => JSON.stringify({ confirm_token: 'tok-dbl-guard', expires_in_sec: 30, active_workers: 2 })
  });
  await Promise.all([pArm1, pArm2]);
  await flush(6);
  assert.strictEqual(AceLab.state.stopAllInFlight, false, 'R2 P2-3 arm: state.stopAllInFlight resets to false after arm completes');
  assert.strictEqual(AceLab.state.stopAllToken, 'tok-dbl-guard', 'R2 P2-3 arm: confirm_token armed');
  assert(popoverHost.querySelector('#stop-all-btn') && popoverHost.querySelector('#stop-all-btn').disabled === false, 'R2 P2-3 arm: #stop-all-btn re-enabled after arm completes');
  assert.strictEqual(popoverHost.querySelector('#stop-all-btn').textContent, 'Confirm Stop All (2)', 'R2 P2-3 arm: #stop-all-btn shows Confirm Stop All (2)');

  // 13b: Concurrent double-click during confirm sends strictly 1 confirm POST and disables #stop-all-btn while in flight.
  const confirmGuardDeferred = makeDeferred();
  let confirmGuardReqs = 0;
  stopAllHandler = async (parsed, makeResp) => {
    if (parsed.confirm_token) {
      confirmGuardReqs++;
      assert.strictEqual(parsed.confirm_token, 'tok-dbl-guard', 'R2 P2-3 confirm: sends armed confirm_token');
      return await confirmGuardDeferred.promise;
    }
    return makeResp(500, { error: { code: 'unexpected', message: 'unexpected arm during confirm phase' } });
  };
  bootstrapHandler = () => makeTestBootstrap([], [Object.assign({}, sStopGuard, { attention_state: 'idle' }), Object.assign({}, sOld)], 113, 0);
  const confirmPostsBefore = calls.filter(c => c.url === '/api/v1/workers/stop-all' && c.method === 'POST').length;
  const pConfirm1 = AceLab.handleStopAll();
  const pConfirm2 = AceLab.handleStopAll();
  await flush(4);
  assert.strictEqual(AceLab.state.stopAllInFlight, true, 'R2 P2-3 confirm: state.stopAllInFlight is true while confirm is in flight');
  assert(popoverHost.querySelector('#stop-all-btn') && popoverHost.querySelector('#stop-all-btn').disabled === true, 'R2 P2-3 confirm: #stop-all-btn is disabled while confirm is in flight');
  assert(popoverHost.innerHTML.includes('id="stop-all-btn" data-action="stop-all" disabled'), 'R2 P2-3 confirm: rendered #stop-all-btn carries disabled attribute while in flight');
  assert.strictEqual(confirmGuardReqs, 1, 'R2 P2-3 confirm: concurrent handleStopAll() sends strictly 1 confirm request');
  assert.strictEqual(calls.filter(c => c.url === '/api/v1/workers/stop-all' && c.method === 'POST').length, confirmPostsBefore + 1, 'R2 P2-3 confirm: fetch log records strictly 1 confirm POST');

  // Even a 3rd call while confirm is still pending must be ignored with 0 extra POSTs.
  await AceLab.handleStopAll();
  await flush(2);
  assert.strictEqual(confirmGuardReqs, 1, 'R2 P2-3 confirm: 3rd call during in-flight confirm still sends 0 extra requests');

  confirmGuardDeferred.resolve({
    ok: true, status: 200,
    headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
    json: async () => ({ stopped: true, stopped_workers: 2 }),
    text: async () => JSON.stringify({ stopped: true, stopped_workers: 2 })
  });
  await Promise.all([pConfirm1, pConfirm2]);
  await flush(8);
  assert.strictEqual(AceLab.state.stopAllInFlight, false, 'R2 P2-3 confirm: state.stopAllInFlight resets to false after confirm completes');
  assert.strictEqual(AceLab.state.stopAllToken, null, 'R2 P2-3 confirm: stopAllToken cleared');
  assert.strictEqual(AceLab.state.stopAllArmedLabel, null, 'R2 P2-3 confirm: stopAllArmedLabel cleared');
  assert.strictEqual(AceLab.state.popover, null, 'R2 P2-3 confirm: workers popover closed');
  assert.strictEqual(confirmGuardReqs, 1, 'R2 P2-3 confirm: total confirm requests strictly equals 1');
  assert.strictEqual(calls.filter(c => c.url === '/api/v1/workers/stop-all' && c.method === 'POST').length, confirmPostsBefore + 1, 'R2 P2-3 confirm: total POST /workers/stop-all delta strictly equals 1');
  assert(getEl('toast').innerHTML.includes('Stopped 2 worker(s)'), 'R2 P2-3 confirm: toast confirms Stopped 2 worker(s)');

  // 13c: S9 error-path cleanup resets state.stopAllInFlight and re-enables #stop-all-btn on HTTP 500.
  AceLab.state.sessionsBuckets = { needs_attention: [], active_now: [Object.assign({}, sStopGuard)], recent: [Object.assign({}, sOld)] };
  AceLab.state.workersSummary = { warm: 1, max_warm: 4, running: 1 };
  AceLab.renderTopStatus();
  AceLab.openWorkersPopover(getEl('top-workers-btn'));
  const confirmErrDeferred = makeDeferred();
  let confirmErrReqs = 0;
  stopAllHandler = async (parsed, makeResp) => {
    if (parsed.arm) {
      return makeResp(202, { confirm_token: 'tok-dbl-err', expires_in_sec: 30, active_workers: 1 });
    }
    confirmErrReqs++;
    return await confirmErrDeferred.promise;
  };
  await AceLab.handleStopAll();
  await flush(4);
  assert.strictEqual(AceLab.state.stopAllToken, 'tok-dbl-err', 'R2 P2-3 error: armed token before confirm error');
  const pErr1 = AceLab.handleStopAll();
  const pErr2 = AceLab.handleStopAll();
  await flush(4);
  assert.strictEqual(AceLab.state.stopAllInFlight, true, 'R2 P2-3 error: stopAllInFlight=true while confirm is pending');
  assert(popoverHost.querySelector('#stop-all-btn') && popoverHost.querySelector('#stop-all-btn').disabled === true, 'R2 P2-3 error: #stop-all-btn disabled while confirm is pending');
  assert.strictEqual(confirmErrReqs, 1, 'R2 P2-3 error: strictly 1 confirm request sent before error');
  confirmErrDeferred.resolve({
    ok: false, status: 500,
    headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
    json: async () => ({ error: { code: 'internal_error', message: 'stop-all confirm boom' } }),
    text: async () => JSON.stringify({ error: { code: 'internal_error', message: 'stop-all confirm boom' } })
  });
  await Promise.all([pErr1, pErr2]);
  await flush(6);
  stopAllHandler = null;
  assert.strictEqual(AceLab.state.stopAllInFlight, false, 'R2 P2-3 error: finally resets stopAllInFlight=false on HTTP 500');
  assert.strictEqual(AceLab.state.stopAllToken, null, 'R2 P2-3 error: stopAllToken cleared on HTTP 500');
  assert(popoverHost.querySelector('#stop-all-btn') && popoverHost.querySelector('#stop-all-btn').disabled === false, 'R2 P2-3 error: #stop-all-btn re-enabled after HTTP 500');
  assert.strictEqual(popoverHost.querySelector('#stop-all-btn').textContent, 'Stop All (1)', 'R2 P2-3 error: #stop-all-btn disarmed back to Stop All (1)');
  assert.strictEqual(AceLab.state.sessionsBuckets.active_now.length, 1, 'R2 P2-3 error: active_now preserved intact on HTTP 500');
  AceLab.closePopover(false);
  process.exit(0);
})().catch(err => { console.error(err); process.exit(1); });
`
	harnessPath := filepath.Join(tmpDir, "interleaved_prose_workers_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write interleaved_prose_workers_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA interleaved prose & active worker status test failed: %v\n%s", cerr, string(out))
	}
}

func TestEmbeddedSPALearningLoopEpochsMacrosAndSettings(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()

	coreJSBytes, err := fs.ReadFile(staticFS, "js/core.js")
	if err != nil {
		t.Fatalf("read embedded js/core.js: %v", err)
	}
	viewFlowOpsBytes, err := fs.ReadFile(staticFS, "js/view_flow_ops.js")
	if err != nil {
		t.Fatalf("read embedded js/view_flow_ops.js: %v", err)
	}
	appJSBytes, err := fs.ReadFile(staticFS, "app.js")
	if err != nil {
		t.Fatalf("read embedded app.js: %v", err)
	}
	coreJS := string(coreJSBytes)
	viewFlowOpsJS := string(viewFlowOpsBytes)
	appJS := string(appJSBytes)

	// 1. Static v8 borderless / zero-<select> / REST endpoint / marker invariants on app.js, core.js & view_flow_ops.js.
	if !strings.Contains(appJS, "VALID_KNOWLEDGE_SUBTABS = new Set(['proposals', 'facts', 'macros', 'rules'])") {
		t.Fatal("app.js VALID_KNOWLEDGE_SUBTABS must include 'macros'")
	}
	if !strings.Contains(appJS, `knowledge(?:\/(proposals|facts|macros|rules))?`) {
		t.Fatal("app.js parseBootViewFromHash regex must accept #knowledge/macros")
	}
	if !regexp.MustCompile(`Object\.assign\(AceLab,\s*\{[\s\S]*?\bdispatchSettingsPatch\b[\s\S]*?\}\)`).MatchString(appJS) {
		t.Fatal("app.js must expose dispatchSettingsPatch on AceLab")
	}
	learningMarker := "/* --- Learning Settings Actions --- */"
	learningStart := strings.Index(viewFlowOpsJS, learningMarker)
	if learningStart < 0 {
		t.Fatal("js/view_flow_ops.js missing Learning Settings Actions marker")
	}
	learningEndRel := strings.Index(viewFlowOpsJS[learningStart:], "handleViewFieldMutation(evt);")
	if learningEndRel < 0 {
		t.Fatal("js/view_flow_ops.js missing handleViewFieldMutation after Learning Settings Actions")
	}
	learningSection := viewFlowOpsJS[learningStart : learningStart+learningEndRel]
	if !strings.Contains(learningSection, "AceLab.dispatchSettingsPatch") {
		t.Fatal("js/view_flow_ops.js learning settings handlers must route patches through AceLab.dispatchSettingsPatch")
	}
	if strings.Contains(learningSection, "AceLab.patchSettings({") {
		t.Fatal("js/view_flow_ops.js learning settings handlers must not bypass dispatchSettingsPatch by calling AceLab.patchSettings({...}) directly")
	}
	if regexp.MustCompile(`(?i)<select\b`).MatchString(viewFlowOpsJS) {
		t.Fatal("js/view_flow_ops.js must contain zero native <select> tags")
	}
	if regexp.MustCompile(`(?i)style="[^"]*\bborder\s*:`).MatchString(viewFlowOpsJS) {
		t.Fatal("js/view_flow_ops.js must contain zero inline border styles")
	}
	if regexp.MustCompile(`(?i)\btransition(?:-property)?\s*:[^;{}]*\ball\b`).MatchString(viewFlowOpsJS) {
		t.Fatal("js/view_flow_ops.js must contain zero transition: all declarations")
	}
	for _, wantEndpoint := range []string{
		"/api/v1/ops/consolidate",
		"/api/v1/ops/consolidate/status",
		"/api/v1/ops/knowledge-items",
		"/api/v1/ops/macros",
		"/pin",
		"/archive",
		"/restore",
	} {
		if !strings.Contains(viewFlowOpsJS, wantEndpoint) {
			t.Fatalf("js/view_flow_ops.js missing required REST endpoint reference %q", wantEndpoint)
		}
	}
	for _, wantKey := range []string{
		"knowledge.epoch.pill",
		"knowledge.consolidate_now",
		"knowledge.consolidating",
		"knowledge.consolidate_started",
		"knowledge.consolidate_already_running",
		"knowledge.consolidating_batch",
		"knowledge.consolidate_done_toast",
		"knowledge.consolidate_failed",
		"knowledge.adjudication.auto_applied",
		"knowledge.adjudication.critic_pass",
		"knowledge.adjudication.deferred_dirty",
		"knowledge.adjudication.auto_rejected",
		"knowledge.items.active_title",
		"knowledge.items.archived_title",
		"knowledge.items.pin",
		"knowledge.items.unpin",
		"knowledge.items.archive",
		"knowledge.items.restore",
		"knowledge.tab.macros",
		"knowledge.macros.active_title",
		"knowledge.macros.archived_title",
		"settings.learning.group_title",
		"settings.learning.auto_adjudicate.label",
		"settings.learning.auto_macro_synthesis.label",
		"settings.learning.prune_idle_epochs.label",
	} {
		if !strings.Contains(coreJS, "'"+wantKey+"'") {
			t.Fatalf("js/core.js missing required i18n key %q", wantKey)
		}
	}

	tmpDir := t.TempDir()
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, rerr := fs.ReadFile(staticFS, scriptRel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, rerr)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if merr := os.MkdirAll(filepath.Dir(dst), 0o700); merr != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, merr)
		}
		if werr := os.WriteFile(dst, jsBytes, 0o600); werr != nil {
			t.Fatalf("write %s: %v", scriptRel, werr)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const scriptFiles = process.argv.slice(2);

function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}
function makeEl(id, tag = 'div') {
  const attrs = new Map();
  const elListeners = {};
  return {
    id, tagName: tag.toUpperCase(), value: '', innerHTML: '', textContent: '', hidden: false,
    disabled: false, style: { setProperty() {} }, dataset: {}, scrollTop: 0, scrollLeft: 0,
    scrollHeight: 0, scrollWidth: 0, clientHeight: 600, clientWidth: 1200,
    classList: makeClassList(), className: '',
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    hasAttribute(k) { return attrs.has(k); },
    removeAttribute(k) { attrs.delete(k); },
    addEventListener(ev, fn) { elListeners[ev] = elListeners[ev] || []; elListeners[ev].push(fn); },
    removeEventListener() {}, focus() {}, select() {}, click() {},
    contains(other) { return other === this; },
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 10, right: 200, top: 10, bottom: 50, width: 190, height: 40 }; },
    scrollIntoView() {}
  };
}
const elements = new Map();
const getEl = (id) => { if (!elements.has(id)) elements.set(id, makeEl(id)); return elements.get(id); };
const toastWrites = [];
let toastHTML = '';
Object.defineProperty(getEl('toast'), 'innerHTML', {
  get() { return toastHTML; },
  set(v) { toastHTML = String(v); toastWrites.push(toastHTML); }
});
const listeners = {};
const calls = [];
const wsInstances = [];
let liveConsolidateBtns = [];
let pendingTimers = [];
let nextTimerId = 1;
const hashHistory = [];
const winLocation = { protocol: 'http:', host: '127.0.0.1:8790', hash: '' };
const cloneObj = (o) => JSON.parse(JSON.stringify(o));

const backend = {
  epoch: 12,
  globalEpoch: 12,
  epochByProject: {},
  tasks: [],
  ownerProfileContent: '',
  rules: [],
  profiles: [
    {
      profile_id: 'prof-primary',
      display_name: 'Primary Implementer',
      is_base_template: false,
      overridden: false,
      baseline: {
        match_patterns: ['model-a'],
        prompt_overlay: { static_prefix_addendum: '', dynamic_tail_reanchor: '' },
        edit_strategy: { mode: 'acp_native', max_single_edit_lines: 200, block_shell_file_mutation: false },
        tool_preset: { preset: 'standard', tool_output_max_lines: 200, native_shell_deny_fatal: false },
        context_policy: { prune_after_turns: 0, handoff_threshold_pct: 75, max_active_skills: 0, subtask_prefix_sharing: false },
        engine_passthrough: { reasoning_trace_mode: 'preserve_all', cache_hint_mode: 'implicit_prefix', force_tool_choice_auto: false, disable_native_tools: false },
        workflow_policy: { require_plan_above_files: 0, max_same_error_before_replan: 0, review_strictness: 'standard', middleware: [] }
      },
      effective: {
        match_patterns: ['model-a'],
        prompt_overlay: { static_prefix_addendum: '', dynamic_tail_reanchor: '' },
        edit_strategy: { mode: 'acp_native', max_single_edit_lines: 200, block_shell_file_mutation: false },
        tool_preset: { preset: 'standard', tool_output_max_lines: 200, native_shell_deny_fatal: false },
        context_policy: { prune_after_turns: 0, handoff_threshold_pct: 75, max_active_skills: 0, subtask_prefix_sharing: false },
        engine_passthrough: { reasoning_trace_mode: 'preserve_all', cache_hint_mode: 'implicit_prefix', force_tool_choice_auto: false, disable_native_tools: false },
        workflow_policy: { require_plan_above_files: 0, max_same_error_before_replan: 0, review_strictness: 'standard', middleware: [] }
      }
    }
  ],
  consolidationJobSeq: 0,
  consolidationStatus: { status: 'idle' },
  settingsRevision: 1,
  failNextSettingsPatch: false,
  settings: {
    theme: 'everforest-dark', ui_language: 'en', agent_language: 'default', default_mode: 'act',
    default_unattended: false, send_key: 'enter', thinking_display: 'collapse_on_reply',
    font_scale: 'default', code_wrap: false, hide_flow_sessions: true, notify_browser: false,
    notify_sound: false, max_warm_workers: 0, light_concurrency: 0, heavy_concurrency: 0,
    flow_session_retention_hours: 0, flow_node_retention_hours: 0, flow_node_auto_dismiss_hours: 0,
    session_auto_archive_hours: 0, auto_adjudicate: true, auto_macro_synthesis: true, prune_idle_epochs: 0,
    feature_models: {}
  },
  proposals: [
    {
      id: 'prop-auto-applied', dimension: 'INV', source_kind: 'review_finding', target_kind: 'fact',
      lint_status: 'passed', critic_verdict: 'pass', status: 'applied', confidence: 'high',
      adjudicated_by: 'auto_critic',
      adjudication_json: JSON.stringify({ outcome: 'applied', confidence_score: 94, rationale: 'Verified invariant <script>xss</script>' }),
      title: 'Auto applied SQLite FK rule', cue: 'internal/db/**', lesson: 'Always enable PRAGMA foreign_keys.'
    },
    {
      id: 'prop-dirty', dimension: 'INV', source_kind: 'gate_recovery', target_kind: 'fact',
      lint_status: 'passed', critic_verdict: 'pass', status: 'pending', confidence: 'high',
      adjudicated_by: 'auto_critic',
      adjudication_json: JSON.stringify({ outcome: 'defer_dirty_worktree', guard_reason: 'dirty_worktree', retry_after_unix: 1700000900, rationale: 'Wait for clean git tree' }),
      title: 'Deferred dirty repo fact', cue: 'internal/web/**', lesson: 'Check zero select elements.'
    },
    {
      id: 'prop-auto-rej', dimension: 'DOM', source_kind: 'tool_failure', target_kind: 'rule',
      lint_status: 'passed', critic_verdict: 'fail', status: 'rejected', confidence: 'low',
      adjudicated_by: 'auto_critic',
      adjudication_json: JSON.stringify({ outcome: 'reject', rationale: 'Too broad for standing rule' }),
      title: 'Auto rejected broad rule', cue: '**', lesson: 'Too broad.'
    }
  ],
  items: [
    {
      id: 'fact:abc', scope: 'project:proj-alpha', project_id: 'proj-alpha', item_kind: 'path_gated_fact',
      origin: 'auto_adjudicated', storage_ref: '.ace/facts.md', title: 'Keep SQLite pure Go',
      content: 'Use driver sqlite without cgo.', pinned: false, status: 'active',
      created_epoch: 3, last_hit_epoch: 12, opportunity_count: 10, inject_count: 8, hit_count: 7, helpful_count: 5, harmful_count: 1
    },
    {
      id: 'fact:arch', scope: 'global', project_id: null, item_kind: 'always_on_fact',
      origin: 'human_approved', storage_ref: 'global-facts.md', title: 'Archived idle fact',
      content: 'Legacy note <img onerror=alert(1)>', pinned: false, status: 'archived',
      created_epoch: 1, last_hit_epoch: 2, opportunity_count: 20, inject_count: 4, hit_count: 1, helpful_count: 0, harmful_count: 0,
      archive_reason: 'idle_pruned', archived_at: 1700000500
    }
  ],
  macros: [
    {
      id: 'gate:test', scope: 'project:proj-alpha', project_id: 'proj-alpha', name: 'gate:test',
      description: 'Project verification gate "test" (go test ./...)', runner: 'exec', read_only: false,
      origin: 'config', steps: ['go test ./...'], status: 'active', pinned: true,
      created_epoch: 1, last_used_epoch: 12, run_count: 14, success_count: 13, fail_count: 1
    },
    {
      id: 'mac-1', scope: 'project:proj-alpha', project_id: 'proj-alpha', name: 'auto-lint-check',
      description: 'Mined lint verification sequence', runner: 'shell', read_only: true,
      origin: 'auto_macro', steps: ['gofmt -l .', 'go vet ./...'], status: 'active', pinned: false,
      created_epoch: 4, last_used_epoch: 11, run_count: 9, success_count: 8, fail_count: 1
    }
  ]
};
const makeResp = (status, obj) => ({
  ok: status >= 200 && status < 300,
  status,
  headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
  json: async () => obj,
  text: async () => JSON.stringify(obj)
});

class FakeWS {
  constructor(url) { this.url = url; this.readyState = 1; this.handlers = {}; wsInstances.push(this); }
  addEventListener(ev, fn) { this.handlers[ev] = this.handlers[ev] || []; this.handlers[ev].push(fn); }
  emit(ev, payload) { (this.handlers[ev] || []).forEach(fn => fn(payload)); }
  close() { this.readyState = 3; }
}
FakeWS.CONNECTING = 0;
FakeWS.OPEN = 1;
FakeWS.CLOSED = 3;

const ctx = {
  console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
  localStorage: { getItem: () => null, setItem: () => {}, removeItem: () => {} },
  navigator: { clipboard: { writeText: async () => {} }, language: 'en-US', languages: ['en-US'] },
  WebSocket: FakeWS,
  IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
  setTimeout: (fn, ms) => { const id = nextTimerId++; pendingTimers.push({ id, fn, ms: Number(ms || 0) }); return id; },
  clearTimeout: (id) => { pendingTimers = pendingTimers.filter(t => t.id !== id); },
  setInterval: () => 1, clearInterval: () => {},
  fetch: async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    const rawBody = opts && opts.body;
    const parsedBody = (typeof rawBody === 'string' && rawBody.trim() !== '') ? JSON.parse(rawBody) : null;
    calls.push({ method, url, body: parsedBody });

    if (url.startsWith('/api/v1/bootstrap')) {
      return makeResp(200, {
        projects: [{ id: 'proj-alpha', monogram: 'ALP', display_name: 'Alpha Repo', accent_token: 'aqua', pinned_rank: 1, session_count: 0, needs_attention_count: 0 }],
        general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
        workers_summary: { warm: 1, max_warm: 3, running: 0 },
        quota: [], offload_leases: [], available_models: [],
        settings: cloneObj(backend.settings), settings_revision: backend.settingsRevision,
        sessions: { needs_attention: [], active_now: [], recent: [] },
        active_flows: [], events_delta: [], latest_seq: 1
      });
    }
    if (url === '/api/v1/tasks' && method === 'GET') {
      return makeResp(200, { scheduled_jobs: cloneObj(backend.tasks), incidents: [] });
    }
    if (url === '/api/v1/ops' && method === 'GET') {
      return makeResp(200, {
        incidents: [], reversible_facts: [], scheduled_jobs: [],
        knowledge_proposals: cloneObj(backend.proposals),
        knowledge_flags: { stale_terms: [], grandfathered_skills: [] },
        engine_inspector: { engines: {}, routing: { roles: {} }, profiles: {}, audits: {} }
      });
    }
    if (url === '/api/v1/knowledge' && method === 'GET') {
      return makeResp(200, {
        proposals: cloneObj(backend.proposals),
        global_facts: [], project_facts: [], reversible_facts: [],
        owner_profile: {
          exists: Boolean(backend.ownerProfileContent),
          content: backend.ownerProfileContent,
          estimated_tokens: Math.ceil(backend.ownerProfileContent.length / 4),
          max_tokens: 800,
          source: backend.ownerProfileContent ? 'knowledge_dir' : '',
          editable: true
        },
        rules: cloneObj(backend.rules), skills: [], lint: { errors: [], warnings: [] }, flags: { stale_terms: [], grandfathered_skills: [] }
      });
    }
    if (url === '/api/v1/knowledge/owner-profile' && method === 'PUT') {
      backend.ownerProfileContent = String((parsedBody && parsedBody.content) || '');
      return makeResp(200, { saved: true });
    }
    if (url.startsWith('/api/v1/knowledge/rules/') && method === 'PUT') {
      const name = decodeURIComponent(url.slice('/api/v1/knowledge/rules/'.length));
      const content = String((parsedBody && parsedBody.content) || '');
      const existing = backend.rules.find((r) => r.name === name);
      if (existing) {
        existing.content = content;
      } else {
        backend.rules.push({ name, content, source: 'knowledge_dir', editable: true });
      }
      return makeResp(200, { name, saved: true });
    }
    if (url === '/api/v1/profiles' && method === 'GET') {
      return makeResp(200, {
        profiles: cloneObj(backend.profiles), middleware_ids: [],
        effective_overrides: {}, engines: {}, audits: {}
      });
    }
    if (url.startsWith('/api/v1/profiles/') && url.endsWith('/override') && method === 'DELETE') {
      const pid = decodeURIComponent(url.slice('/api/v1/profiles/'.length, -'/override'.length));
      const prof = backend.profiles.find((p) => p.profile_id === pid);
      if (prof) {
        prof.overridden = false;
        prof.effective = cloneObj(prof.baseline);
      }
      return makeResp(200, cloneObj(prof || {}));
    }
    if (url.startsWith('/api/v1/profiles/') && method === 'PATCH') {
      const pid = decodeURIComponent(url.slice('/api/v1/profiles/'.length));
      const prof = backend.profiles.find((p) => p.profile_id === pid);
      if (prof && parsedBody) {
        prof.overridden = true;
        prof.effective = cloneObj(parsedBody);
      }
      return makeResp(200, cloneObj(prof || {}));
    }
    if (url === '/api/v1/ops/consolidate/status' && method === 'GET') {
      return makeResp(200, cloneObj(backend.consolidationStatus));
    }
    if (url === '/api/v1/ops/consolidate' && method === 'POST') {
      if (parsedBody && parsedBody.async) {
        if (backend.consolidationStatus && backend.consolidationStatus.status === 'running') {
          return makeResp(202, Object.assign({}, cloneObj(backend.consolidationStatus), { already_running: true }));
        }
        backend.consolidationJobSeq++;
        const jobId = 'cons-job-' + backend.consolidationJobSeq;
        const pid = String((parsedBody && parsedBody.project_id) || '');
        const nowTs = 1700001000 + backend.consolidationJobSeq * 100;
        backend.consolidationStatus = {
          job_id: jobId,
          status: 'running',
          project_id: pid,
          scope: pid ? ('project:' + pid) : 'all',
          dry_run: Boolean(parsedBody && parsedBody.dry_run),
          phase: 'orient',
          batch: 0,
          total_batches: 5,
          started_at: nowTs,
          updated_at: nowTs
        };
        return makeResp(202, cloneObj(backend.consolidationStatus));
      }
      backend.epoch++;
      backend.globalEpoch = backend.epoch;
      return makeResp(200, {
        epoch: backend.epoch, global_epoch: backend.globalEpoch,
        proposals_created: 1, approved: 2, rejected: 1, deferred: 1, macros_synthesized: 1, items_archived: 1, revived: 0
      });
    }
    if (url.startsWith('/api/v1/ops/knowledge-items?') && method === 'GET') {
      const qs = new URLSearchParams(url.split('?')[1] || '');
      const st = qs.get('status') || '';
      const pid = qs.get('project_id') || '';
      const filtered = backend.items.filter((it) => {
        if (st && it.status !== st) return false;
        if (pid === 'global') return it.scope === 'global';
        if (pid) return it.project_id === pid || it.scope === 'project:' + pid;
        return true;
      });
      const respEpoch = (pid && pid !== 'global' && Object.prototype.hasOwnProperty.call(backend.epochByProject, pid))
        ? backend.epochByProject[pid]
        : backend.epoch;
      return makeResp(200, { epoch: respEpoch, global_epoch: backend.globalEpoch, items: cloneObj(filtered) });
    }
    if (url.startsWith('/api/v1/ops/knowledge-items/') && url.endsWith('/pin') && method === 'POST') {
      const id = decodeURIComponent(url.slice('/api/v1/ops/knowledge-items/'.length, -'/pin'.length));
      const it = backend.items.find((x) => x.id === id);
      if (it && parsedBody) it.pinned = Boolean(parsedBody.pinned);
      return makeResp(200, cloneObj(it || {}));
    }
    if (url.startsWith('/api/v1/ops/knowledge-items/') && url.endsWith('/archive') && method === 'POST') {
      const id = decodeURIComponent(url.slice('/api/v1/ops/knowledge-items/'.length, -'/archive'.length));
      const it = backend.items.find((x) => x.id === id);
      if (it) { it.status = 'archived'; it.archive_reason = 'human_archived'; it.archived_at = 1700000999; }
      return makeResp(200, cloneObj(it || {}));
    }
    if (url.startsWith('/api/v1/ops/knowledge-items/') && url.endsWith('/restore') && method === 'POST') {
      const id = decodeURIComponent(url.slice('/api/v1/ops/knowledge-items/'.length, -'/restore'.length));
      const it = backend.items.find((x) => x.id === id);
      if (it) { it.status = 'active'; it.archive_reason = ''; it.archived_at = null; }
      return makeResp(200, cloneObj(it || {}));
    }
    if (url.startsWith('/api/v1/ops/macros?') && method === 'GET') {
      const qs = new URLSearchParams(url.split('?')[1] || '');
      const st = qs.get('status') || '';
      const pid = qs.get('project_id') || '';
      const filtered = backend.macros.filter((m) => {
        if (st && m.status !== st) return false;
        if (pid === 'global') return m.scope === 'global';
        if (pid) return m.project_id === pid || m.scope === 'project:' + pid;
        return true;
      });
      const respEpoch = (pid && pid !== 'global' && Object.prototype.hasOwnProperty.call(backend.epochByProject, pid))
        ? backend.epochByProject[pid]
        : backend.epoch;
      return makeResp(200, { epoch: respEpoch, macros: cloneObj(filtered) });
    }
    if (url.startsWith('/api/v1/ops/macros/') && url.endsWith('/pin') && method === 'POST') {
      const id = decodeURIComponent(url.slice('/api/v1/ops/macros/'.length, -'/pin'.length));
      const m = backend.macros.find((x) => x.id === id);
      if (m && parsedBody) m.pinned = Boolean(parsedBody.pinned);
      return makeResp(200, cloneObj(m || {}));
    }
    if (url.startsWith('/api/v1/ops/macros/') && url.endsWith('/archive') && method === 'POST') {
      const id = decodeURIComponent(url.slice('/api/v1/ops/macros/'.length, -'/archive'.length));
      const m = backend.macros.find((x) => x.id === id);
      if (m) m.status = 'archived';
      return makeResp(200, cloneObj(m || {}));
    }
    if (url.startsWith('/api/v1/ops/macros/') && url.endsWith('/restore') && method === 'POST') {
      const id = decodeURIComponent(url.slice('/api/v1/ops/macros/'.length, -'/restore'.length));
      const m = backend.macros.find((x) => x.id === id);
      if (m) m.status = 'active';
      return makeResp(200, cloneObj(m || {}));
    }
    if (url === '/api/v1/settings' && method === 'GET') {
      return makeResp(200, { revision: backend.settingsRevision, settings: cloneObj(backend.settings), feature_slots: [], available_models: [], system_info: { engines_count: 1, projects_count: 1 } });
    }
    if (url === '/api/v1/settings' && method === 'PATCH') {
      if (backend.failNextSettingsPatch) {
        backend.failNextSettingsPatch = false;
        return makeResp(500, { error: { code: 'internal_error', message: 'injected learning settings patch failure' } });
      }
      Object.assign(backend.settings, parsedBody || {});
      backend.settingsRevision++;
      return makeResp(200, { revision: backend.settingsRevision, settings: cloneObj(backend.settings), feature_slots: [], available_models: [], system_info: { engines_count: 1, projects_count: 1 } });
    }
    return makeResp(200, {});
  },
  document: {
    readyState: 'complete',
    activeElement: null,
    documentElement: makeEl('html', 'html'),
    body: { classList: makeClassList() },
    getElementById: getEl,
    querySelectorAll: (sel) => (sel === '.ops-consolidate-btn' ? liveConsolidateBtns : []),
    addEventListener: (ev, fn) => { listeners[ev] = listeners[ev] || []; listeners[ev].push(fn); }
  },
  window: {
    innerWidth: 1280, innerHeight: 900,
    location: winLocation,
    history: { replaceState(_st, _title, nextHash) { hashHistory.push(String(nextHash)); winLocation.hash = String(nextHash); } },
    visualViewport: { height: 900, addEventListener() {} },
    addEventListener() {}
  }
};
vm.createContext(ctx);
for (const sp of scriptFiles) vm.runInContext(fs.readFileSync(sp, 'utf8'), ctx, { filename: sp });
async function flush(ticks = 14) { for (let i = 0; i < ticks; i++) await new Promise(r => setImmediate(r)); }
(async () => {
  await flush(14);
  const AceLab = ctx.window.AceLab;
  const clickHandlers = listeners.click || [];
  const changeHandlers = listeners.change || [];
  const clickAction = (dataset, extraTarget) => clickHandlers.forEach(fn => fn({
    target: { closest: (sel) => sel === '[data-action]' ? Object.assign({ dataset }, extraTarget || {}) : null }
  }));
  const emitConsolidationWS = (statusObj) => {
    const ws = wsInstances[wsInstances.length - 1];
    assert(ws, 'active WebSocket instance exists for consolidation_updated');
    ws.emit('message', {
      data: JSON.stringify({
        type: 'event',
        seq: 0,
        kind: 'consolidation_updated',
        payload: JSON.stringify(statusObj)
      })
    });
  };

  // 1. Activate Knowledge view -> fetches active/archived knowledge-items, macros & consolidate status, displays Epoch #12 pill, Consolidate Now, ZERO <select>.
  AceLab.switchView('knowledge');
  await flush(16);
  assert(calls.some(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active'), 'fetches active knowledge items');
  assert(calls.some(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=archived'), 'fetches archived knowledge items');
  assert(calls.some(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active'), 'fetches active macros');
  assert(calls.some(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=archived'), 'fetches archived macros');
  assert(calls.some(c => c.method === 'GET' && c.url === '/api/v1/ops/consolidate/status'), 'fetches consolidation status on view activation');

  let kh = getEl('knowledge-host').innerHTML;
  assert(kh.includes('id="knowledge-epoch-pill"') && kh.includes('Epoch #12'), 'Knowledge header shows Epoch #12 pill');
  assert(kh.includes('data-action="ops-consolidate"') && !kh.includes('data-action="ops-consolidate" disabled') && kh.includes('Consolidate Now'), 'Knowledge header shows enabled Consolidate Now button');
  assert(!/<select\b/i.test(kh), 'Knowledge Proposals view has zero <select> tags');

  // 2. Proposal adjudication badges & XSS-escaped rationale (view All statuses).
  clickAction({ action: 'filter-proposal-status', status: 'all' });
  kh = getEl('knowledge-host').innerHTML;
  assert(kh.includes('data-adj-badge="auto_applied">Auto-Applied</span>'), 'renders Auto-Applied badge');
  assert(kh.includes('data-adj-badge="critic_pass">Critic Pass</span>'), 'renders Critic Pass badge');
  assert(kh.includes('data-adj-badge="deferred_dirty">Deferred (Dirty Repo)</span>'), 'renders Deferred (Dirty Repo) badge');
  assert(kh.includes('data-adj-badge="auto_rejected">Auto-Rejected</span>'), 'renders Auto-Rejected badge');
  assert(kh.includes('Score 94'), 'renders confidence score badge');
  assert(kh.includes('Adjudication rationale') && kh.includes('Verified invariant &lt;script&gt;xss&lt;/script&gt;') && !kh.includes('<script>xss</script>'), 'renders XSS-escaped adjudication rationale');
  assert(kh.includes('dirty_worktree') && kh.includes('Wait for clean git tree'), 'renders deferred guard reason & rationale');

  // 3. Async Consolidate Now lifecycle: 202 start, WS running batch progress, WS completion + dedup + refresh, stale guard.
  const toastCountBeforeStart = toastWrites.length;
  const opsBeforeConsolidate = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length;
  const knowledgeBeforeConsolidate = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length;
  const activeItemsBeforeConsolidate = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length;
  const activeMacrosBeforeConsolidate = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length;

  // 3a. Clicking Consolidate Now posts {project_id:'', dry_run:false, async:true}, disables button with running label, and shows started toast.
  clickAction({ action: 'ops-consolidate' });
  await flush(16);
  const consCalls = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/ops/consolidate');
  assert.strictEqual(consCalls.length, 1, 'Consolidate Now posts once to /api/v1/ops/consolidate');
  assert.deepStrictEqual(consCalls[0].body, { project_id: '', dry_run: false, async: true }, 'Consolidate Now sends exact {project_id, dry_run, async:true} payload');
  assert.strictEqual(AceLab.isConsolidationRunning(), true, 'isConsolidationRunning() is true after 202 running response');
  kh = getEl('knowledge-host').innerHTML;
  assert(kh.includes('data-action="ops-consolidate" disabled'), 'Consolidate button is disabled while async job is running');
  assert(kh.includes('<span>Consolidating…</span>'), 'Consolidate button displays running label after 202 start');
  assert.strictEqual(toastWrites.length, toastCountBeforeStart + 1, '202 async start writes exactly 1 started toast');
  assert(getEl('toast').innerHTML.includes('Consolidation started in background') && !getEl('toast').classList.contains('err'), '202 async start shows non-error started toast');
  assert(kh.includes('Epoch #12'), 'Epoch remains #12 until consolidation completes');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length, opsBeforeConsolidate, '202 async start does not prematurely refresh Ops');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, knowledgeBeforeConsolidate, '202 async start does not prematurely refresh Knowledge');

  // Negative check: clicking Consolidate Now again while running sends 0 duplicate POST requests.
  clickAction({ action: 'ops-consolidate' });
  await flush(8);
  assert.strictEqual(calls.filter(c => c.method === 'POST' && c.url === '/api/v1/ops/consolidate').length, 1, 'duplicate click while running sends 0 extra POST /api/v1/ops/consolidate requests');

  // 3b. WS consolidation_updated (running, batch 2/5) updates button label to show (2/5) without extra toasts.
  const toastCountBeforeProgress = toastWrites.length;
  const runningBatch2 = {
    job_id: 'cons-job-1', status: 'running', project_id: '', scope: 'all', dry_run: false,
    phase: 'adjudicate', batch: 2, total_batches: 5, inspected: 10, approved: 1, rejected: 1, deferred: 0,
    started_at: 1700001100, updated_at: 1700001105
  };
  backend.consolidationStatus = cloneObj(runningBatch2);
  emitConsolidationWS(runningBatch2);
  await flush(10);
  assert.strictEqual(AceLab.formatConsolidateButtonLabel(), 'Consolidating (2/5)…', 'formatConsolidateButtonLabel() formats batch progress (2/5)');
  kh = getEl('knowledge-host').innerHTML;
  assert(kh.includes('data-action="ops-consolidate" disabled') && kh.includes('<span>Consolidating (2/5)…</span>'), 'WS running batch 2/5 updates rendered button label to Consolidating (2/5)…');
  assert.strictEqual(toastWrites.length, toastCountBeforeProgress, 'WS running progress emits 0 new toasts');

  // Out-of-order older WS batch frame is ignored and does not regress progress label.
  emitConsolidationWS({
    job_id: 'cons-job-1', status: 'running', project_id: '', scope: 'all', dry_run: false,
    phase: 'adjudicate', batch: 1, total_batches: 5, started_at: 1700001100, updated_at: 1700001102
  });
  await flush(6);
  assert.strictEqual(AceLab.formatConsolidateButtonLabel(), 'Consolidating (2/5)…', 'stale older WS running frame does not regress batch (2/5)');

  // In-place DOM button patch path updates mounted .ops-consolidate-btn button directly.
  const liveBtnSpan = makeEl('live-cons-span', 'span');
  const liveBtn = makeEl('live-cons-btn', 'button');
  liveBtn.querySelector = (sel) => (sel === 'span' ? liveBtnSpan : null);
  liveConsolidateBtns = [liveBtn];
  const runningBatch3 = Object.assign({}, runningBatch2, { batch: 3, updated_at: 1700001108 });
  backend.consolidationStatus = cloneObj(runningBatch3);
  emitConsolidationWS(runningBatch3);
  await flush(6);
  assert.strictEqual(liveBtn.disabled, true, 'in-place WS running update keeps button disabled');
  assert.strictEqual(liveBtn.hasAttribute('disabled'), true, 'in-place WS running update sets disabled attribute');
  assert.strictEqual(liveBtnSpan.textContent, 'Consolidating (3/5)…', 'in-place WS running update sets span label to (3/5)');

  // 3c. WS consolidation_updated (completed) updates epoch, re-enables button, shows completion toast, and refreshes knowledge data.
  const toastCountBeforeComplete = toastWrites.length;
  backend.epoch = 13;
  backend.globalEpoch = 13;
  const completedJob1 = {
    job_id: 'cons-job-1', status: 'completed', project_id: '', scope: 'all', dry_run: false,
    phase: 'done', batch: 5, total_batches: 5, inspected: 25, approved: 2, rejected: 1, deferred: 1,
    started_at: 1700001100, updated_at: 1700001120, finished_at: 1700001120,
    result: {
      epoch: 13, global_epoch: 13, proposals_created: 1, approved: 2, rejected: 1, deferred: 1,
      macros_synthesized: 1, items_archived: 1, revived: 0
    }
  };
  backend.consolidationStatus = cloneObj(completedJob1);
  emitConsolidationWS(completedJob1);
  await flush(16);
  assert.strictEqual(AceLab.isConsolidationRunning(), false, 'isConsolidationRunning() is false after WS completed');
  assert.strictEqual(AceLab.state.knowledgeEpoch, 13, 'state.knowledgeEpoch updated to 13 on WS completed');
  assert.strictEqual(getEl('knowledge-epoch-pill').textContent, 'Epoch #13', 'in-place knowledge epoch pill updated to Epoch #13');
  assert.strictEqual(getEl('knowledge-epoch-pill').getAttribute('data-epoch'), '13', 'in-place knowledge epoch pill data-epoch updated to 13');
  assert.strictEqual(liveBtn.disabled, false, 'in-place button re-enabled on WS completed');
  assert.strictEqual(liveBtn.hasAttribute('disabled'), false, 'in-place button disabled attribute removed on WS completed');
  assert.strictEqual(liveBtnSpan.textContent, 'Consolidate Now', 'in-place button label restored to Consolidate Now');
  liveConsolidateBtns = [];
  kh = getEl('knowledge-host').innerHTML;
  assert(kh.includes('Epoch #13'), 'Knowledge view epoch pill updated to Epoch #13 after WS completion');
  assert(kh.includes('data-action="ops-consolidate"') && !kh.includes('data-action="ops-consolidate" disabled') && kh.includes('<span>Consolidate Now</span>'), 'Consolidate button re-enabled in rendered HTML after WS completion');
  assert.strictEqual(toastWrites.length, toastCountBeforeComplete + 1, 'WS completion writes exactly 1 completion toast');
  assert(
    getEl('toast').innerHTML.includes('Epoch #13') &&
    getEl('toast').innerHTML.includes('2 applied') &&
    getEl('toast').innerHTML.includes('1 rejected') &&
    getEl('toast').innerHTML.includes('1 deferred') &&
    getEl('toast').innerHTML.includes('1 macros') &&
    getEl('toast').innerHTML.includes('1 archived') &&
    !getEl('toast').classList.contains('err'),
    'WS completion toast summarizes epoch and exact counts'
  );
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length, opsBeforeConsolidate + 1, 'WS completion refreshes Ops list');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, knowledgeBeforeConsolidate + 1, 'WS completion refreshes Knowledge proposals/facts');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length, activeItemsBeforeConsolidate + 1, 'WS completion refreshes active knowledge items');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length, activeMacrosBeforeConsolidate + 1, 'WS completion refreshes active macros');

  // 3d. Repeated WS completed frame for the same job_id deduplicates completion toast & knowledge refresh; stale running frame is rejected.
  const toastCountAfterFirstComplete = toastWrites.length;
  const opsAfterFirstComplete = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length;
  const knowledgeAfterFirstComplete = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length;
  const itemsAfterFirstComplete = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length;
  const macrosAfterFirstComplete = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length;
  emitConsolidationWS(completedJob1);
  await flush(14);
  assert.strictEqual(toastWrites.length, toastCountAfterFirstComplete, 'duplicate WS completed frame for same job_id emits 0 duplicate toasts');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length, opsAfterFirstComplete, 'duplicate WS completed frame fires 0 redundant Ops fetches');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, knowledgeAfterFirstComplete, 'duplicate WS completed frame fires 0 redundant Knowledge fetches');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length, itemsAfterFirstComplete, 'duplicate WS completed frame fires 0 redundant knowledge-items fetches');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length, macrosAfterFirstComplete, 'duplicate WS completed frame fires 0 redundant macros fetches');

  emitConsolidationWS({
    job_id: 'cons-job-1', status: 'running', project_id: '', scope: 'all', dry_run: false,
    phase: 'adjudicate', batch: 4, total_batches: 5, started_at: 1700001100, updated_at: 1700001125
  });
  await flush(8);
  assert.strictEqual(AceLab.isConsolidationRunning(), false, 'stale running WS frame after completed same job_id does not re-disable button');
  assert.strictEqual(AceLab.state.consolidationStatus.status, 'completed', 'terminal completed status is preserved against late running frame');

  // 4. Facts subtab: Active Knowledge Items stats + Pin/Unpin/Archive + Archived Knowledge restore drawer.
  clickAction({ action: 'knowledge-subtab', subtab: 'facts' });
  kh = getEl('knowledge-host').innerHTML;
  assert(!/<select\b/i.test(kh), 'Knowledge Facts view has zero <select> tags');
  assert(kh.includes('id="knowledge-active-items-section"') && kh.includes('Keep SQLite pure Go'), 'renders Active Knowledge Items section');
  assert(kh.includes('Hits 7/10') && kh.includes('Helpful 5') && kh.includes('Harmful 1'), 'renders item hit/opportunity/helpful/harmful stats');
  assert(kh.includes('id="knowledge-archived-drawer"') && kh.includes('aria-expanded="false"'), 'Archived Knowledge drawer starts collapsed');

  clickAction({ action: 'pin-knowledge-item', id: 'fact:abc', pinned: '1' });
  await flush(14);
  const pinItemCall = calls.find(c => c.method === 'POST' && c.url === '/api/v1/ops/knowledge-items/fact%3Aabc/pin');
  assert(pinItemCall && pinItemCall.body && pinItemCall.body.pinned === true, 'Pin calls POST /api/v1/ops/knowledge-items/{id}/pin with {pinned:true}');
  assert(getEl('knowledge-host').innerHTML.includes('data-item-pinned="1"') && getEl('knowledge-host').innerHTML.includes('>Unpin<'), 'Pinned badge and Unpin button shown');

  clickAction({ action: 'archive-knowledge-item', id: 'fact:abc' });
  await flush(14);
  assert(calls.some(c => c.method === 'POST' && c.url === '/api/v1/ops/knowledge-items/fact%3Aabc/archive'), 'Archive calls POST /api/v1/ops/knowledge-items/{id}/archive');
  assert(!getEl('knowledge-host').innerHTML.includes('data-knowledge-item-id="fact:abc" data-knowledge-item-status="active"'), 'Archived item removed from Active list');

  clickAction({ action: 'toggle-archived-knowledge' });
  await flush(14);
  kh = getEl('knowledge-host').innerHTML;
  assert(kh.includes('aria-expanded="true"') && kh.includes('Archived idle fact') && kh.includes('Idle epoch pruned'), 'Expanded Archived Knowledge drawer shows archived items and reason');
  assert(!kh.includes('<img onerror=alert(1)>') && kh.includes('&lt;img onerror=alert(1)&gt;'), 'Archived item content is XSS-escaped');
  clickAction({ action: 'restore-knowledge-item', id: 'fact:arch' });
  await flush(14);
  assert(calls.some(c => c.method === 'POST' && c.url === '/api/v1/ops/knowledge-items/fact%3Aarch/restore'), 'Restore calls POST /api/v1/ops/knowledge-items/{id}/restore');
  assert(getEl('knowledge-host').innerHTML.includes('data-knowledge-item-id="fact:arch" data-knowledge-item-status="active"'), 'Restored item reappears in Active Knowledge Items');

  // 5. Macros subtab: gate:* and mined auto-* macros, runner, run count, Pin/Archive/Restore controls, and #knowledge/macros hash sync.
  clickAction({ action: 'knowledge-subtab', subtab: 'macros' });
  assert.strictEqual(hashHistory[hashHistory.length - 1], '#knowledge/macros', 'clicking macros subtab syncs hash to #knowledge/macros');
  kh = getEl('knowledge-host').innerHTML;
  assert(!/<select\b/i.test(kh), 'Knowledge Macros view has zero <select> tags');
  assert(kh.includes('id="knowledge-active-macros-section"') && kh.includes('gate:test') && kh.includes('auto-lint-check'), 'renders both gate:* and auto-* active macros');
  assert(kh.includes('data-macro-kind="gate">Gate</span>') && kh.includes('data-macro-kind="auto">Auto-Mined</span>'), 'renders Gate and Auto-Mined badges');
  assert(kh.includes('Runner: exec') && kh.includes('Runner: shell') && kh.includes('Runs 9 (8 ok / 1 fail)'), 'renders macro runner and run counts');
  assert(!kh.includes('data-action="archive-macro" data-id="gate:test"'), 'gate:* config-managed macro omits mutating Archive button');

  clickAction({ action: 'pin-macro', id: 'mac-1', pinned: '1' });
  await flush(14);
  const pinMacroCall = calls.find(c => c.method === 'POST' && c.url === '/api/v1/ops/macros/mac-1/pin');
  assert(pinMacroCall && pinMacroCall.body && pinMacroCall.body.pinned === true, 'Pin macro posts {pinned:true}');
  clickAction({ action: 'archive-macro', id: 'mac-1' });
  await flush(14);
  assert(calls.some(c => c.method === 'POST' && c.url === '/api/v1/ops/macros/mac-1/archive'), 'Archive macro posts to /archive');
  clickAction({ action: 'toggle-archived-macros' });
  await flush(14);
  assert(getEl('knowledge-host').innerHTML.includes('data-action="restore-macro" data-id="mac-1"'), 'Archived Macros drawer renders 1-click Restore button');
  clickAction({ action: 'restore-macro', id: 'mac-1' });
  await flush(14);
  assert(calls.some(c => c.method === 'POST' && c.url === '/api/v1/ops/macros/mac-1/restore'), 'Restore macro posts to /restore');
  assert(getEl('knowledge-host').innerHTML.includes('data-macro-id="mac-1" data-macro-name="auto-lint-check" data-macro-status="active"'), 'Restored macro returns to Active Macros');

  // switchView('knowledge', { subtab: 'macros' }) preserves macros subtab and #knowledge/macros hash.
  AceLab.switchView('knowledge', { subtab: 'proposals' });
  await flush(6);
  AceLab.switchView('knowledge', { subtab: 'macros' });
  await flush(6);
  assert.strictEqual(AceLab.state.knowledgeSubtab, 'macros', 'switchView(knowledge, {subtab:"macros"}) sets state.knowledgeSubtab="macros"');
  assert.strictEqual(hashHistory[hashHistory.length - 1], '#knowledge/macros', 'switchView(knowledge, {subtab:"macros"}) syncs hash to #knowledge/macros');

  // 6. Ops / Tasks view also shows Epoch pill and Consolidate Now with zero <select>.
  AceLab.switchView('tasks');
  await flush(14);
  const th = getEl('tasks-host').innerHTML;
  assert(th.includes('id="ops-epoch-pill"') && th.includes('Epoch #13') && th.includes('data-action="ops-consolidate"'), 'Tasks/Ops view displays Epoch #13 pill and Consolidate Now button');
  assert(!/<select\b/i.test(th), 'Tasks/Ops view has zero <select> tags');

  // 7. Learning Settings controls wired through AceLab.dispatchSettingsPatch -> PATCH /api/v1/settings & lastSettingsOp retry state.
  assert.strictEqual(typeof AceLab.dispatchSettingsPatch, 'function', 'app.js exposes AceLab.dispatchSettingsPatch');
  AceLab.switchView('settings');
  await flush(14);
  let sh = getEl('settings-host').innerHTML;
  assert(!/<select\b/i.test(sh), 'Settings view has zero <select> tags');
  assert(sh.includes('id="settings-learning-group"') && sh.includes('data-field="auto_adjudicate"') && sh.includes('data-field="auto_macro_synthesis"') && sh.includes('id="settings-learning-prune-idle-epochs"'), 'Settings renders all 3 learning controls');

  // 7a. auto_adjudicate toggle: failure populates lastSettingsOp and [Retry] replays exact {auto_adjudicate:false} patch.
  backend.failNextSettingsPatch = true;
  clickAction({ action: 'settings-toggle-learning', field: 'auto_adjudicate' });
  await flush(14);
  let settingsPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.deepStrictEqual(settingsPatches[settingsPatches.length - 1].body, { auto_adjudicate: false }, 'auto_adjudicate toggle PATCHes {auto_adjudicate:false}');
  assert.strictEqual(AceLab.state.settingsSaveState, 'error', 'auto_adjudicate failure enters error state');
  assert.strictEqual(AceLab.state.settings.auto_adjudicate, true, 'auto_adjudicate failure rolls back optimistic value');
  assert(getEl('settings-host').innerHTML.includes('data-action="settings-retry-save"'), 'settings error state renders [Retry] button');
  clickAction({ action: 'settings-retry-save' });
  await flush(14);
  settingsPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.deepStrictEqual(settingsPatches[settingsPatches.length - 1].body, { auto_adjudicate: false }, 'settings-retry-save replays {auto_adjudicate:false}');
  assert.strictEqual(AceLab.state.settingsSaveState, 'saved', 'settings-retry-save saves auto_adjudicate=false');
  assert.strictEqual(AceLab.state.settings.auto_adjudicate, false, 'auto_adjudicate committed false after retry');

  // 7b. auto_macro_synthesis toggle: failure populates lastSettingsOp and [Retry] replays exact {auto_macro_synthesis:false} patch.
  backend.failNextSettingsPatch = true;
  clickAction({ action: 'settings-toggle-learning', field: 'auto_macro_synthesis' });
  await flush(14);
  assert.strictEqual(AceLab.state.settingsSaveState, 'error', 'auto_macro_synthesis failure enters error state');
  assert.strictEqual(AceLab.state.settings.auto_macro_synthesis, true, 'auto_macro_synthesis failure rolls back optimistic value');
  clickAction({ action: 'settings-retry-save' });
  await flush(14);
  settingsPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.deepStrictEqual(settingsPatches[settingsPatches.length - 1].body, { auto_macro_synthesis: false }, 'settings-retry-save replays {auto_macro_synthesis:false}');
  assert.strictEqual(AceLab.state.settingsSaveState, 'saved', 'settings-retry-save saves auto_macro_synthesis=false');
  assert.strictEqual(AceLab.state.settings.auto_macro_synthesis, false, 'auto_macro_synthesis committed false after retry');

  // 7c. prune_idle_epochs stepper: failure populates lastSettingsOp and [Retry] replays exact {prune_idle_epochs:10} patch.
  backend.failNextSettingsPatch = true;
  clickAction({ action: 'settings-step-prune-epochs', dir: '1', cur: '0' });
  await flush(14);
  assert.strictEqual(AceLab.state.settingsSaveState, 'error', 'stepper failure enters error state');
  assert.strictEqual(AceLab.state.settings.prune_idle_epochs, 0, 'stepper failure rolls back prune_idle_epochs to 0');
  clickAction({ action: 'settings-retry-save' });
  await flush(14);
  settingsPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.deepStrictEqual(settingsPatches[settingsPatches.length - 1].body, { prune_idle_epochs: 10 }, 'settings-retry-save replays {prune_idle_epochs:10}');
  assert.strictEqual(AceLab.state.settingsSaveState, 'saved', 'settings-retry-save saves prune_idle_epochs=10');
  assert.strictEqual(AceLab.state.settings.prune_idle_epochs, 10, 'prune_idle_epochs committed 10 after retry');

  // Negative check: invalid prune_idle_epochs=5 fires 0 PATCH requests and shows error toast.
  const patchCountBeforeInvalid = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length;
  const pruneInputTarget = { dataset: { settingsLearningField: 'prune_idle_epochs' }, value: '5' };
  changeHandlers.forEach(fn => fn({ target: pruneInputTarget }));
  await flush(10);
  assert.strictEqual(calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings').length, patchCountBeforeInvalid, 'invalid prune_idle_epochs=5 sends 0 PATCH requests');
  assert(getEl('toast').classList.contains('err'), 'invalid prune_idle_epochs=5 shows error toast');
  assert.strictEqual(pruneInputTarget.value, '10', 'invalid prune_idle_epochs restores committed value 10');

  // 7d. Valid numeric input 75: failure populates lastSettingsOp and [Retry] replays exact {prune_idle_epochs:75} patch.
  backend.failNextSettingsPatch = true;
  pruneInputTarget.value = '75';
  changeHandlers.forEach(fn => fn({ target: pruneInputTarget }));
  await flush(14);
  assert.strictEqual(AceLab.state.settingsSaveState, 'error', 'numeric input failure enters error state');
  assert.strictEqual(AceLab.state.settings.prune_idle_epochs, 10, 'numeric input failure rolls back prune_idle_epochs to 10');
  clickAction({ action: 'settings-retry-save' });
  await flush(14);
  settingsPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.deepStrictEqual(settingsPatches[settingsPatches.length - 1].body, { prune_idle_epochs: 75 }, 'settings-retry-save replays {prune_idle_epochs:75}');
  assert.strictEqual(AceLab.state.settingsSaveState, 'saved', 'settings-retry-save saves prune_idle_epochs=75');
  assert.strictEqual(AceLab.state.settings.prune_idle_epochs, 75, 'prune_idle_epochs committed 75 after retry');

  // 7e. Reset prune_idle_epochs to 0: failure populates lastSettingsOp and [Retry] replays exact {prune_idle_epochs:0} patch.
  backend.failNextSettingsPatch = true;
  clickAction({ action: 'settings-reset-prune-epochs' });
  await flush(14);
  assert.strictEqual(AceLab.state.settingsSaveState, 'error', 'reset prune_idle_epochs failure enters error state');
  assert.strictEqual(AceLab.state.settings.prune_idle_epochs, 75, 'reset prune_idle_epochs failure rolls back to 75');
  clickAction({ action: 'settings-retry-save' });
  await flush(14);
  settingsPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.deepStrictEqual(settingsPatches[settingsPatches.length - 1].body, { prune_idle_epochs: 0 }, 'settings-retry-save replays {prune_idle_epochs:0}');
  assert.strictEqual(AceLab.state.settingsSaveState, 'saved', 'settings-retry-save saves prune_idle_epochs=0');
  assert.strictEqual(AceLab.state.settings.prune_idle_epochs, 0, 'prune_idle_epochs committed 0 after retry');

  // 7f. Graceful fallback to AceLab.patchSettings when AceLab.dispatchSettingsPatch is unavailable.
  const origDispatchSettingsPatch = AceLab.dispatchSettingsPatch;
  delete AceLab.dispatchSettingsPatch;
  clickAction({ action: 'settings-toggle-learning', field: 'auto_adjudicate' });
  await flush(14);
  settingsPatches = calls.filter(c => c.method === 'PATCH' && c.url === '/api/v1/settings');
  assert.deepStrictEqual(settingsPatches[settingsPatches.length - 1].body, { auto_adjudicate: true }, 'fallback calls AceLab.patchSettings({auto_adjudicate:true}) when dispatchSettingsPatch is unavailable');
  assert.strictEqual(AceLab.state.settings.auto_adjudicate, true, 'fallback commits auto_adjudicate=true');
  AceLab.dispatchSettingsPatch = origDispatchSettingsPatch;

  // 8. Live JA localization across Learning Settings, Knowledge Proposals/Facts/Macros.
  await AceLab.patchSettings({ ui_language: 'ja' });
  await flush(14);
  const jaSettings = getEl('settings-host').innerHTML;
  assert(jaSettings.includes('ナレッジと自律学習') && jaSettings.includes('提案の自動審査・適用') && jaSettings.includes('ツールマクロの自動合成') && jaSettings.includes('アイドル知識の整理しきい値 (エポック)'), 'Settings learning group translates cleanly to JA');

  AceLab.switchView('knowledge', { subtab: 'proposals' });
  await flush(14);
  const jaKnowledgeProp = getEl('knowledge-host').innerHTML;
  assert(jaKnowledgeProp.includes('エポック #13') && jaKnowledgeProp.includes('今すぐ統合') && jaKnowledgeProp.includes('自動適用') && jaKnowledgeProp.includes('検証通過') && jaKnowledgeProp.includes('保留 (未コミット変更あり)') && jaKnowledgeProp.includes('自動却下'), 'Knowledge header & adjudication badges translate cleanly to JA');

  // Scope picker popover uses borderless menu-item buttons (0 <select>) and scopes consolidate & list fetches.
  clickAction({ action: 'knowledge-open-scope-picker' });
  const popHTML = getEl('popover-host').innerHTML;
  assert(popHTML.includes('data-action="knowledge-set-scope" data-project-id="proj-alpha"') && !/<select\b/i.test(popHTML), 'Scope picker opens borderless popover with project options');
  clickAction({ action: 'knowledge-set-scope', projectId: 'proj-alpha' });
  await flush(14);
  assert(calls.some(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=proj-alpha&status=active'), 'Scope selection fetches scoped knowledge items');
  assert(calls.some(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=proj-alpha&status=active'), 'Scope selection fetches scoped macros');
  clickAction({ action: 'ops-consolidate' });
  await flush(14);
  const scopedConsCalls = calls.filter(c => c.method === 'POST' && c.url === '/api/v1/ops/consolidate');
  assert.deepStrictEqual(scopedConsCalls[scopedConsCalls.length - 1].body, { project_id: 'proj-alpha', dry_run: false, async: true }, 'Scoped Consolidate Now sends exact {project_id:"proj-alpha", dry_run:false, async:true}');
  assert(getEl('toast').innerHTML.includes('バックグラウンドで統合を開始しました'), 'Scoped JA Consolidate Now shows JA started toast');
  assert(getEl('knowledge-host').innerHTML.includes('data-action="ops-consolidate" disabled') && getEl('knowledge-host').innerHTML.includes('<span>統合中…</span>'), 'Scoped JA Consolidate Now disables button with JA running label');
  emitConsolidationWS({
    job_id: 'cons-job-2', status: 'running', project_id: 'proj-alpha', scope: 'project:proj-alpha', dry_run: false,
    phase: 'adjudicate', batch: 2, total_batches: 5, started_at: 1700001200, updated_at: 1700001205
  });
  await flush(10);
  assert(getEl('knowledge-host').innerHTML.includes('<span>統合中 (2/5)…</span>'), 'Scoped JA WS progress renders JA batch label (2/5)');
  backend.epoch = 14;
  backend.globalEpoch = 14;
  const completedJob2 = {
    job_id: 'cons-job-2', status: 'completed', project_id: 'proj-alpha', scope: 'project:proj-alpha', dry_run: false,
    phase: 'done', batch: 5, total_batches: 5, started_at: 1700001200, updated_at: 1700001215, finished_at: 1700001215,
    result: {
      epoch: 14, global_epoch: 14, proposals_created: 0, approved: 1, rejected: 0, deferred: 0,
      macros_synthesized: 0, items_archived: 0, revived: 0
    }
  };
  backend.consolidationStatus = cloneObj(completedJob2);
  emitConsolidationWS(completedJob2);
  await flush(14);
  assert(getEl('toast').innerHTML.includes('統合完了 (エポック #14)'), 'Scoped JA WS completion shows JA completion toast');
  assert(!getEl('knowledge-host').innerHTML.includes('data-action="ops-consolidate" disabled') && getEl('knowledge-host').innerHTML.includes('<span>今すぐ統合</span>'), 'Scoped JA WS completion re-enables button');
  clickAction({ action: 'knowledge-set-scope', projectId: '' });
  await flush(14);

  clickAction({ action: 'knowledge-subtab', subtab: 'facts' });
  const jaKnowledgeFacts = getEl('knowledge-host').innerHTML;
  assert(jaKnowledgeFacts.includes('有効なナレッジ項目') && jaKnowledgeFacts.includes('アーカイブ済みナレッジ'), 'Active & Archived Knowledge sections translate cleanly to JA');

  clickAction({ action: 'knowledge-subtab', subtab: 'macros' });
  const jaKnowledgeMacros = getEl('knowledge-host').innerHTML;
  assert(jaKnowledgeMacros.includes('有効なマクロ') && jaKnowledgeMacros.includes('ゲート') && jaKnowledgeMacros.includes('自動抽出'), 'Active Macros section translates cleanly to JA');

  // 9. Deep-link boot with #knowledge/macros resolves to knowledge/macros (and invalid #knowledge/bogus falls back to chat).
  async function bootWithHash(initialHash) {
    const bootEls = new Map();
    const bootGetEl = (id) => { if (!bootEls.has(id)) bootEls.set(id, makeEl(id)); return bootEls.get(id); };
    const bootHashes = [];
    const bootLoc = { protocol: 'http:', host: '127.0.0.1:8790', hash: initialHash };
    const bootCtx = {
      console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
      localStorage: { getItem: () => null, setItem: () => {}, removeItem: () => {} },
      navigator: { clipboard: { writeText: async () => {} }, language: 'en-US', languages: ['en-US'] },
      WebSocket: class FakeBootWS { constructor(url) { this.url = url; this.readyState = 1; } addEventListener() {} close() {} },
      IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
      setTimeout: () => 1, clearTimeout: () => {}, setInterval: () => 1, clearInterval: () => {},
      fetch: ctx.fetch,
      document: {
        readyState: 'complete',
        documentElement: makeEl('html', 'html'),
        body: { classList: makeClassList() },
        getElementById: bootGetEl,
        querySelectorAll: () => [],
        addEventListener: () => {}
      },
      window: {
        innerWidth: 1280, innerHeight: 900,
        location: bootLoc,
        history: { replaceState(_st, _title, nextHash) { bootHashes.push(String(nextHash)); bootLoc.hash = String(nextHash); } },
        visualViewport: { height: 900, addEventListener() {} },
        addEventListener() {}
      }
    };
    vm.createContext(bootCtx);
    for (const sp of scriptFiles) vm.runInContext(fs.readFileSync(sp, 'utf8'), bootCtx, { filename: sp });
    await flush(18);
    return { AceLab: bootCtx.window.AceLab, getEl: bootGetEl, hashHistory: bootHashes };
  }

  const macrosBoot = await bootWithHash('#knowledge/macros');
  assert.strictEqual(macrosBoot.AceLab.state.view, 'knowledge', 'boot hash #knowledge/macros activates knowledge view instead of chat');
  assert.strictEqual(macrosBoot.AceLab.state.knowledgeSubtab, 'macros', 'boot hash #knowledge/macros sets state.knowledgeSubtab="macros"');
  assert.strictEqual(macrosBoot.hashHistory[macrosBoot.hashHistory.length - 1], '#knowledge/macros', 'boot hash #knowledge/macros preserves #knowledge/macros hash');
  assert(macrosBoot.getEl('knowledge-host').innerHTML.includes('id="knowledge-active-macros-section"'), 'boot hash #knowledge/macros renders Active Macros section');

  const invalidBoot = await bootWithHash('#knowledge/bogus');
  assert.strictEqual(invalidBoot.AceLab.state.view, 'chat', 'invalid hash #knowledge/bogus falls back cleanly to chat');

  // 10. View reload hydration: GET /api/v1/ops/consolidate/status returning running (1/5) restores disabled running button state on Knowledge and Tasks/Ops reloads.
  backend.settings.ui_language = 'en';
  backend.consolidationStatus = {
    job_id: 'cons-job-reload', status: 'running', project_id: '', scope: 'all', dry_run: false,
    phase: 'adjudicate', batch: 1, total_batches: 5, inspected: 5, approved: 1, rejected: 0, deferred: 0,
    started_at: 1700001500, updated_at: 1700001505
  };
  const statusCallsBeforeKnowledgeReload = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/consolidate/status').length;
  const reloadKnowledgeBoot = await bootWithHash('#knowledge/proposals');
  assert(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/consolidate/status').length > statusCallsBeforeKnowledgeReload, 'Knowledge reload fetches GET /api/v1/ops/consolidate/status');
  assert.strictEqual(reloadKnowledgeBoot.AceLab.isConsolidationRunning(), true, 'Knowledge reload hydrates running consolidation state');
  assert.strictEqual(reloadKnowledgeBoot.AceLab.formatConsolidateButtonLabel(), 'Consolidating (1/5)…', 'Knowledge reload hydrates (1/5) running label');
  const reloadKH = reloadKnowledgeBoot.getEl('knowledge-host').innerHTML;
  assert(reloadKH.includes('data-action="ops-consolidate" disabled') && reloadKH.includes('<span>Consolidating (1/5)…</span>'), 'Knowledge reload renders disabled running button Consolidating (1/5)…');
  assert.strictEqual(reloadKnowledgeBoot.getEl('toast').innerHTML, '', 'Knowledge reload hydration fires 0 spurious toasts');

  const statusCallsBeforeTasksReload = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/consolidate/status').length;
  const reloadTasksBoot = await bootWithHash('#tasks');
  assert(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/consolidate/status').length > statusCallsBeforeTasksReload, 'Tasks/Ops reload fetches GET /api/v1/ops/consolidate/status');
  assert.strictEqual(reloadTasksBoot.AceLab.isConsolidationRunning(), true, 'Tasks/Ops reload hydrates running consolidation state');
  const reloadTH = reloadTasksBoot.getEl('tasks-host').innerHTML;
  assert(reloadTH.includes('data-action="ops-consolidate" disabled') && reloadTH.includes('<span>Consolidating (1/5)…</span>'), 'Tasks/Ops reload renders disabled running button Consolidating (1/5)…');
  assert.strictEqual(reloadTasksBoot.getEl('toast').innerHTML, '', 'Tasks/Ops reload hydration fires 0 spurious toasts');

  // 11. Scope-safe epoch pill updates & deferred consolidation refresh while inline editors are active.
  backend.consolidationStatus = { status: 'idle' };
  await AceLab.patchSettings({ ui_language: 'en' });
  await flush(14);
  AceLab.switchView('knowledge', { subtab: 'proposals' });
  await flush(14);

  // 11a. Cross-scope epoch guard: viewing proj-alpha (Epoch #14) or global scope must NOT overwrite state.knowledgeEpoch or epoch pills with proj-b's epoch (2).
  backend.epochByProject['proj-alpha'] = 14;
  clickAction({ action: 'knowledge-set-scope', projectId: 'proj-alpha' });
  await flush(14);
  assert.strictEqual(AceLab.state.knowledgeEpoch, 14, 'proj-alpha scope starts at Epoch #14');
  getEl('knowledge-epoch-pill').textContent = 'Epoch #14';
  getEl('knowledge-epoch-pill').setAttribute('data-epoch', '14');
  getEl('ops-epoch-pill').textContent = 'Epoch #14';
  getEl('ops-epoch-pill').setAttribute('data-epoch', '14');

  backend.globalEpoch = 15;
  const crossProjJob = {
    job_id: 'cons-job-cross-proj', status: 'completed', project_id: 'proj-b', scope: 'project:proj-b', dry_run: false,
    phase: 'done', batch: 1, total_batches: 1, inspected: 3, approved: 1, rejected: 0, deferred: 0,
    started_at: 1700002000, updated_at: 1700002010, finished_at: 1700002010,
    result: { epoch: 2, global_epoch: 15, approved: 1, rejected: 0, deferred: 0, macros_synthesized: 0, items_archived: 0 }
  };
  backend.consolidationStatus = cloneObj(crossProjJob);
  emitConsolidationWS(crossProjJob);
  assert.strictEqual(AceLab.state.knowledgeGlobalEpoch, 15, 'cross-project WS completed still updates state.knowledgeGlobalEpoch to 15');
  assert.strictEqual(AceLab.state.knowledgeEpoch, 14, 'cross-project WS completed for proj-b does NOT overwrite proj-alpha state.knowledgeEpoch with 2');
  assert.strictEqual(getEl('knowledge-epoch-pill').textContent, 'Epoch #14', 'cross-project WS completed for proj-b does NOT overwrite #knowledge-epoch-pill with Epoch #2');
  assert.strictEqual(getEl('knowledge-epoch-pill').getAttribute('data-epoch'), '14', 'cross-project WS completed for proj-b preserves data-epoch="14"');
  assert.strictEqual(getEl('ops-epoch-pill').textContent, 'Epoch #14', 'cross-project WS completed for proj-b does NOT overwrite #ops-epoch-pill with Epoch #2');
  await flush(16);
  assert.strictEqual(AceLab.state.knowledgeEpoch, 14, 'proj-alpha state.knowledgeEpoch remains 14 after post-WS refresh');
  assert(getEl('knowledge-host').innerHTML.includes('Epoch #14') && !getEl('knowledge-host').innerHTML.includes('Epoch #2'), 'rendered Knowledge header keeps Epoch #14 and never displays proj-b Epoch #2');

  // Matching project scope (proj-alpha) DOES update state.knowledgeEpoch and #knowledge-epoch-pill.
  backend.epochByProject['proj-alpha'] = 15;
  const sameProjJob = {
    job_id: 'cons-job-same-proj', status: 'completed', project_id: 'proj-alpha', scope: 'project:proj-alpha', dry_run: false,
    phase: 'done', batch: 1, total_batches: 1, inspected: 4, approved: 1, rejected: 0, deferred: 0,
    started_at: 1700002100, updated_at: 1700002110, finished_at: 1700002110,
    result: { epoch: 15, global_epoch: 15, approved: 1, rejected: 0, deferred: 0, macros_synthesized: 0, items_archived: 0 }
  };
  backend.consolidationStatus = cloneObj(sameProjJob);
  emitConsolidationWS(sameProjJob);
  assert.strictEqual(AceLab.state.knowledgeEpoch, 15, 'matching-scope WS completed for proj-alpha updates state.knowledgeEpoch to 15');
  assert.strictEqual(getEl('knowledge-epoch-pill').textContent, 'Epoch #15', 'matching-scope WS completed updates #knowledge-epoch-pill to Epoch #15');
  assert.strictEqual(getEl('knowledge-epoch-pill').getAttribute('data-epoch'), '15', 'matching-scope WS completed updates data-epoch to 15');
  await flush(16);

  // Global/all scope prefers res.global_epoch over proj-b's epoch (2), and never overwrites with proj-b's epoch when global_epoch is absent.
  backend.epoch = 15;
  backend.globalEpoch = 15;
  clickAction({ action: 'knowledge-set-scope', projectId: 'global' });
  await flush(14);
  assert.strictEqual(AceLab.state.knowledgeEpoch, 15, 'global scope starts at Epoch #15');
  getEl('knowledge-epoch-pill').textContent = 'Epoch #15';
  getEl('knowledge-epoch-pill').setAttribute('data-epoch', '15');

  backend.epoch = 16;
  backend.globalEpoch = 16;
  const globalCrossWithGlobalEpoch = {
    job_id: 'cons-job-cross-global-1', status: 'completed', project_id: 'proj-b', scope: 'project:proj-b', dry_run: false,
    phase: 'done', batch: 1, total_batches: 1, inspected: 2, approved: 0, rejected: 0, deferred: 0,
    started_at: 1700002200, updated_at: 1700002210, finished_at: 1700002210,
    result: { epoch: 2, global_epoch: 16, approved: 0, rejected: 0, deferred: 0, macros_synthesized: 0, items_archived: 0 }
  };
  backend.consolidationStatus = cloneObj(globalCrossWithGlobalEpoch);
  emitConsolidationWS(globalCrossWithGlobalEpoch);
  assert.strictEqual(AceLab.state.knowledgeEpoch, 16, 'global scope prefers res.global_epoch (16) over proj-b res.epoch (2)');
  assert.strictEqual(getEl('knowledge-epoch-pill').textContent, 'Epoch #16', 'global scope updates #knowledge-epoch-pill to Epoch #16, not Epoch #2');
  await flush(16);

  clickAction({ action: 'knowledge-set-scope', projectId: '' });
  await flush(14);
  const globalCrossNoGlobalEpoch = {
    job_id: 'cons-job-cross-global-2', status: 'completed', project_id: 'proj-b', scope: 'project:proj-b', dry_run: false,
    phase: 'done', batch: 1, total_batches: 1, inspected: 2, approved: 0, rejected: 0, deferred: 0,
    started_at: 1700002300, updated_at: 1700002310, finished_at: 1700002310,
    result: { epoch: 2, approved: 0, rejected: 0, deferred: 0, macros_synthesized: 0, items_archived: 0 }
  };
  backend.consolidationStatus = cloneObj(globalCrossNoGlobalEpoch);
  emitConsolidationWS(globalCrossNoGlobalEpoch);
  assert.strictEqual(AceLab.state.knowledgeEpoch, 16, 'all-projects scope ignores proj-b res.epoch (2) when global_epoch is absent');
  assert.strictEqual(getEl('knowledge-epoch-pill').textContent, 'Epoch #16', 'all-projects scope preserves #knowledge-epoch-pill Epoch #16 when proj-b lacks global_epoch');
  assert.strictEqual(getEl('knowledge-epoch-pill').getAttribute('data-epoch'), '16', 'all-projects scope preserves data-epoch="16"');
  await flush(16);

  // 11b. Inline editor active during WS completed: editor is NOT clobbered, refresh is deferred, and closing/canceling flushes cleanly.
  clickAction({ action: 'filter-proposal-status', status: 'all' });
  clickAction({ action: 'edit-proposal', id: 'prop-dirty' });
  assert.strictEqual(AceLab.hasActiveInlineEditor('knowledge'), true, 'proposal edit opens active inline editor');
  const propEditorHTML = getEl('knowledge-host').innerHTML;
  assert(propEditorHTML.includes('id="prop-edit-title"') && propEditorHTML.includes('data-action="cancel-proposal-edit"'), 'proposal inline editor rendered');

  const kCallsBeforePropDefer = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length;
  const opsCallsBeforePropDefer = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length;
  const itemsCallsBeforePropDefer = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length;
  const macrosCallsBeforePropDefer = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length;

  backend.epoch = 17;
  backend.globalEpoch = 17;
  backend.proposals.push({
    id: 'prop-deferred-fresh', dimension: 'INV', source_kind: 'manual_reflect', target_kind: 'fact',
    lint_status: 'passed', critic_verdict: 'pass', status: 'pending', confidence: 'high',
    title: 'Post-consolidation deferred proposal', cue: 'internal/web/**', lesson: 'Deferred refresh loaded cleanly.'
  });
  const deferredKnowledgeJob = {
    job_id: 'cons-job-deferred-k', status: 'completed', project_id: '', scope: 'all', dry_run: false,
    phase: 'done', batch: 1, total_batches: 1, inspected: 5, approved: 1, rejected: 0, deferred: 0,
    started_at: 1700002400, updated_at: 1700002410, finished_at: 1700002410,
    result: { epoch: 17, global_epoch: 17, approved: 1, rejected: 0, deferred: 0, macros_synthesized: 0, items_archived: 0 }
  };
  backend.consolidationStatus = cloneObj(deferredKnowledgeJob);
  emitConsolidationWS(deferredKnowledgeJob);
  await flush(14);

  assert.strictEqual(AceLab.state.editingProposalId, 'prop-dirty', 'editingProposalId preserved during WS completed');
  assert.strictEqual(getEl('knowledge-host').innerHTML, propEditorHTML, 'proposal inline editor DOM is NOT clobbered during WS completed');
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, true, 'pendingConsolidationRefresh set true while proposal editor is active');
  assert.strictEqual(getEl('knowledge-epoch-pill').textContent, 'Epoch #17', 'epoch pill still updates in-place while editor is open');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, kCallsBeforePropDefer, '0 Knowledge GETs while proposal editor is active');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length, opsCallsBeforePropDefer, '0 Ops GETs while proposal editor is active');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length, itemsCallsBeforePropDefer, '0 knowledge-items GETs while proposal editor is active');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length, macrosCallsBeforePropDefer, '0 macros GETs while proposal editor is active');

  clickAction({ action: 'cancel-proposal-edit' });
  await flush(16);
  assert.strictEqual(AceLab.state.editingProposalId, null, 'editingProposalId cleared on cancel-proposal-edit');
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, false, 'pendingConsolidationRefresh cleared after flush');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, kCallsBeforePropDefer + 1, 'cancel-proposal-edit flushes exactly 1 Knowledge GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length, opsCallsBeforePropDefer + 1, 'cancel-proposal-edit flushes exactly 1 Ops GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length, itemsCallsBeforePropDefer + 1, 'cancel-proposal-edit flushes exactly 1 knowledge-items GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length, macrosCallsBeforePropDefer + 1, 'cancel-proposal-edit flushes exactly 1 macros GET');
  assert(getEl('knowledge-host').innerHTML.includes('Post-consolidation deferred proposal'), 'deferred refresh renders new proposal after editor cancel');
  assert(!getEl('knowledge-host').innerHTML.includes('id="prop-edit-title"'), 'proposal editor closed after cancel');

  // Add Fact inline toggle: opening does NOT flush; closing flushes deferred refresh cleanly.
  clickAction({ action: 'knowledge-subtab', subtab: 'facts' });
  clickAction({ action: 'toggle-add-fact' });
  assert.strictEqual(AceLab.hasActiveInlineEditor('knowledge'), true, 'toggle-add-fact opens inline add-fact editor');
  const addFactHTML = getEl('knowledge-host').innerHTML;
  assert(addFactHTML.includes('id="knowledge-fact-entry"'), 'add-fact inline editor rendered');
  const kCallsBeforeFactDefer = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length;
  backend.epoch = 18;
  backend.globalEpoch = 18;
  const deferredFactJob = {
    job_id: 'cons-job-deferred-fact', status: 'completed', project_id: '', scope: 'all', dry_run: false,
    phase: 'done', batch: 1, total_batches: 1, inspected: 1, approved: 0, rejected: 0, deferred: 0,
    started_at: 1700002500, updated_at: 1700002510, finished_at: 1700002510,
    result: { epoch: 18, global_epoch: 18, approved: 0, rejected: 0, deferred: 0, macros_synthesized: 0, items_archived: 0 }
  };
  backend.consolidationStatus = cloneObj(deferredFactJob);
  emitConsolidationWS(deferredFactJob);
  await flush(14);
  assert.strictEqual(getEl('knowledge-host').innerHTML, addFactHTML, 'add-fact inline editor DOM is NOT clobbered during WS completed');
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, true, 'pendingConsolidationRefresh queued while add-fact form is open');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, kCallsBeforeFactDefer, '0 Knowledge GETs while add-fact form is open');
  clickAction({ action: 'toggle-add-fact' });
  await flush(16);
  assert.strictEqual(AceLab.state.addingFactOpen, false, 'toggle-add-fact closes form');
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, false, 'toggle-add-fact close clears pendingConsolidationRefresh');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, kCallsBeforeFactDefer + 1, 'toggle-add-fact close flushes deferred Knowledge refresh');

  // Tasks view inline config editor: defers refresh while open and flushes both Knowledge/Ops and Tasks on close.
  backend.tasks.push({
    id: 'nightly-check', kind: 'cron', schedule: '0 3 * * *', description: 'Nightly health check',
    enabled: true, runnable: true, command: ['echo', 'ok']
  });
  AceLab.switchView('tasks');
  await flush(14);
  clickAction({ action: 'toggle-task-config', taskId: 'nightly-check' });
  assert.strictEqual(AceLab.hasActiveInlineEditor('tasks'), true, 'toggle-task-config opens task inline editor');
  const taskEditorHTML = getEl('tasks-host').innerHTML;
  assert(taskEditorHTML.includes('id="task-edit-schedule"'), 'task inline editor rendered');

  const tasksCallsBeforeDefer = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/tasks').length;
  const kCallsBeforeTaskDefer = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length;
  const opsCallsBeforeTaskDefer = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length;
  backend.epoch = 19;
  backend.globalEpoch = 19;
  const deferredTaskJob = {
    job_id: 'cons-job-deferred-task', status: 'completed', project_id: '', scope: 'all', dry_run: false,
    phase: 'done', batch: 1, total_batches: 1, inspected: 1, approved: 0, rejected: 0, deferred: 0,
    started_at: 1700002600, updated_at: 1700002610, finished_at: 1700002610,
    result: { epoch: 19, global_epoch: 19, approved: 0, rejected: 0, deferred: 0, macros_synthesized: 0, items_archived: 0 }
  };
  backend.consolidationStatus = cloneObj(deferredTaskJob);
  emitConsolidationWS(deferredTaskJob);
  await flush(14);
  assert.strictEqual(getEl('tasks-host').innerHTML, taskEditorHTML, 'task inline editor DOM is NOT clobbered during WS completed');
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, true, 'pendingConsolidationRefresh queued while task config editor is open');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/tasks').length, tasksCallsBeforeDefer, '0 Tasks GETs while task editor is open');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, kCallsBeforeTaskDefer, '0 Knowledge GETs while task editor is open');

  clickAction({ action: 'toggle-task-config', taskId: 'nightly-check' });
  await flush(16);
  assert.strictEqual(AceLab.state.editingTaskId, null, 'toggle-task-config closes task inline editor');
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, false, 'toggle-task-config close clears pendingConsolidationRefresh');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/tasks').length, tasksCallsBeforeDefer + 1, 'toggle-task-config close flushes exactly 1 Tasks GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, kCallsBeforeTaskDefer + 1, 'toggle-task-config close flushes exactly 1 Knowledge GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length, opsCallsBeforeTaskDefer + 1, 'toggle-task-config close flushes exactly 1 Ops GET');
  assert(getEl('tasks-host').innerHTML.includes('Epoch #19') && !getEl('tasks-host').innerHTML.includes('id="task-edit-schedule"'), 'tasks view renders refreshed Epoch #19 after closing editor');

  // 11c. Owner Profile, New Rule, and Rule Edit saves flush pending consolidation refresh via refreshKnowledgeAndOps().
  AceLab.switchView('knowledge', { subtab: 'rules' });
  await flush(14);

  // Owner Profile save flushes knowledge-items, macros, ops, and clears pendingConsolidationRefresh.
  clickAction({ action: 'edit-owner-profile' });
  assert.strictEqual(AceLab.state.editingOwnerProfile, true, 'edit-owner-profile opens Owner Profile inline editor');
  assert.strictEqual(AceLab.hasActiveInlineEditor('knowledge'), true, 'Owner Profile editor registers active inline editor');
  const ownerEditorHTML = getEl('knowledge-host').innerHTML;
  assert(ownerEditorHTML.includes('id="knowledge-owner-textarea"') && ownerEditorHTML.includes('data-action="save-owner-profile"'), 'Owner Profile inline editor rendered');
  const kCallsBeforeOwner = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length;
  const opsCallsBeforeOwner = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length;
  const itemsCallsBeforeOwner = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length;
  const macrosCallsBeforeOwner = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length;

  backend.epoch = 20;
  backend.globalEpoch = 20;
  const deferredOwnerJob = {
    job_id: 'cons-job-deferred-owner', status: 'completed', project_id: '', scope: 'all', dry_run: false,
    phase: 'done', batch: 1, total_batches: 1, inspected: 2, approved: 1, rejected: 0, deferred: 0,
    started_at: 1700002700, updated_at: 1700002710, finished_at: 1700002710,
    result: { epoch: 20, global_epoch: 20, approved: 1, rejected: 0, deferred: 0, macros_synthesized: 0, items_archived: 0 }
  };
  backend.consolidationStatus = cloneObj(deferredOwnerJob);
  emitConsolidationWS(deferredOwnerJob);
  await flush(14);
  assert.strictEqual(AceLab.state.editingOwnerProfile, true, 'editingOwnerProfile preserved during WS completed');
  assert.strictEqual(getEl('knowledge-host').innerHTML, ownerEditorHTML, 'Owner Profile editor DOM is NOT clobbered during WS completed');
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, true, 'pendingConsolidationRefresh queued while editing Owner Profile');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length, itemsCallsBeforeOwner, '0 knowledge-items GETs while Owner Profile editor is open');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length, macrosCallsBeforeOwner, '0 macros GETs while Owner Profile editor is open');

  getEl('knowledge-owner-textarea').value = 'Updated owner preferences';
  clickAction({ action: 'save-owner-profile' });
  await flush(16);
  const ownerPutCall = calls.find(c => c.method === 'PUT' && c.url === '/api/v1/knowledge/owner-profile');
  assert(ownerPutCall && ownerPutCall.body && ownerPutCall.body.content === 'Updated owner preferences', 'save-owner-profile PUTs updated owner profile');
  assert.strictEqual(AceLab.state.editingOwnerProfile, false, 'save-owner-profile closes Owner Profile editor');
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, false, 'save-owner-profile clears pendingConsolidationRefresh');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, kCallsBeforeOwner + 1, 'save-owner-profile flushes exactly 1 Knowledge GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length, opsCallsBeforeOwner + 1, 'save-owner-profile flushes exactly 1 Ops GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length, itemsCallsBeforeOwner + 1, 'save-owner-profile flushes exactly 1 knowledge-items GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length, macrosCallsBeforeOwner + 1, 'save-owner-profile flushes exactly 1 macros GET');
  assert(getEl('knowledge-host').innerHTML.includes('Epoch #20') && getEl('knowledge-host').innerHTML.includes('Updated owner preferences'), 'save-owner-profile renders refreshed Epoch #20 and updated owner profile');

  // New Rule save flushes knowledge-items, macros, ops, and clears pendingConsolidationRefresh.
  clickAction({ action: 'toggle-add-rule' });
  assert.strictEqual(AceLab.state.addingRuleOpen, true, 'toggle-add-rule opens new rule editor');
  assert.strictEqual(AceLab.hasActiveInlineEditor('knowledge'), true, 'new rule editor registers active inline editor');
  const newRuleEditorHTML = getEl('knowledge-host').innerHTML;
  const kCallsBeforeNewRule = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length;
  const opsCallsBeforeNewRule = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length;
  const itemsCallsBeforeNewRule = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length;
  const macrosCallsBeforeNewRule = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length;

  backend.epoch = 21;
  backend.globalEpoch = 21;
  const deferredNewRuleJob = {
    job_id: 'cons-job-deferred-new-rule', status: 'completed', project_id: '', scope: 'all', dry_run: false,
    phase: 'done', batch: 1, total_batches: 1, inspected: 2, approved: 1, rejected: 0, deferred: 0,
    started_at: 1700002800, updated_at: 1700002810, finished_at: 1700002810,
    result: { epoch: 21, global_epoch: 21, approved: 1, rejected: 0, deferred: 0, macros_synthesized: 0, items_archived: 0 }
  };
  backend.consolidationStatus = cloneObj(deferredNewRuleJob);
  emitConsolidationWS(deferredNewRuleJob);
  await flush(14);
  assert.strictEqual(getEl('knowledge-host').innerHTML, newRuleEditorHTML, 'new rule editor DOM is NOT clobbered during WS completed');
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, true, 'pendingConsolidationRefresh queued while adding new rule');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length, itemsCallsBeforeNewRule, '0 knowledge-items GETs while new rule form is open');

  getEl('knowledge-new-rule-name').value = 'strict-checks';
  getEl('knowledge-new-rule-content').value = 'Always run race tests.';
  clickAction({ action: 'submit-new-rule' });
  await flush(16);
  assert.strictEqual(AceLab.state.addingRuleOpen, false, 'submit-new-rule closes new rule editor');
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, false, 'submit-new-rule clears pendingConsolidationRefresh');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, kCallsBeforeNewRule + 1, 'submit-new-rule flushes exactly 1 Knowledge GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length, opsCallsBeforeNewRule + 1, 'submit-new-rule flushes exactly 1 Ops GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length, itemsCallsBeforeNewRule + 1, 'submit-new-rule flushes exactly 1 knowledge-items GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length, macrosCallsBeforeNewRule + 1, 'submit-new-rule flushes exactly 1 macros GET');

  // Existing Rule edit save flushes knowledge-items, macros, ops, and clears pendingConsolidationRefresh.
  clickAction({ action: 'edit-rule', name: 'strict-checks' });
  assert.strictEqual(AceLab.state.editingRuleName, 'strict-checks', 'edit-rule opens rule inline editor');
  assert.strictEqual(AceLab.hasActiveInlineEditor('knowledge'), true, 'rule edit registers active inline editor');
  const editRuleHTML = getEl('knowledge-host').innerHTML;
  const kCallsBeforeEditRule = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length;
  const opsCallsBeforeEditRule = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length;
  const itemsCallsBeforeEditRule = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length;
  const macrosCallsBeforeEditRule = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length;

  backend.epoch = 22;
  backend.globalEpoch = 22;
  const deferredEditRuleJob = {
    job_id: 'cons-job-deferred-edit-rule', status: 'completed', project_id: '', scope: 'all', dry_run: false,
    phase: 'done', batch: 1, total_batches: 1, inspected: 2, approved: 1, rejected: 0, deferred: 0,
    started_at: 1700002900, updated_at: 1700002910, finished_at: 1700002910,
    result: { epoch: 22, global_epoch: 22, approved: 1, rejected: 0, deferred: 0, macros_synthesized: 0, items_archived: 0 }
  };
  backend.consolidationStatus = cloneObj(deferredEditRuleJob);
  emitConsolidationWS(deferredEditRuleJob);
  await flush(14);
  assert.strictEqual(getEl('knowledge-host').innerHTML, editRuleHTML, 'rule edit DOM is NOT clobbered during WS completed');
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, true, 'pendingConsolidationRefresh queued while editing rule');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length, macrosCallsBeforeEditRule, '0 macros GETs while rule editor is open');

  getEl('knowledge-edit-rule-content').value = 'Always run race and lint checks.';
  clickAction({ action: 'save-rule-edit', name: 'strict-checks' });
  await flush(16);
  assert.strictEqual(AceLab.state.editingRuleName, null, 'save-rule-edit closes rule editor');
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, false, 'save-rule-edit clears pendingConsolidationRefresh');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, kCallsBeforeEditRule + 1, 'save-rule-edit flushes exactly 1 Knowledge GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length, opsCallsBeforeEditRule + 1, 'save-rule-edit flushes exactly 1 Ops GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length, itemsCallsBeforeEditRule + 1, 'save-rule-edit flushes exactly 1 knowledge-items GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length, macrosCallsBeforeEditRule + 1, 'save-rule-edit flushes exactly 1 macros GET');

  // 11d. Profile Save and Profile Reset flush pending consolidation refresh after clearing state.profileDirty.
  AceLab.switchView('profiles');
  await flush(14);
  clickAction({ action: 'profile-toggle', profileField: 'edit_strategy.block_shell_file_mutation' });
  assert.strictEqual(AceLab.state.profileDirty, true, 'profile-toggle marks profileDirty');
  const kCallsBeforeProfSave = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length;
  const opsCallsBeforeProfSave = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length;
  const itemsCallsBeforeProfSave = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length;
  const macrosCallsBeforeProfSave = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length;

  backend.epoch = 23;
  backend.globalEpoch = 23;
  const deferredProfSaveJob = {
    job_id: 'cons-job-deferred-prof-save', status: 'completed', project_id: '', scope: 'all', dry_run: false,
    phase: 'done', batch: 1, total_batches: 1, inspected: 1, approved: 0, rejected: 0, deferred: 0,
    started_at: 1700003000, updated_at: 1700003010, finished_at: 1700003010,
    result: { epoch: 23, global_epoch: 23, approved: 0, rejected: 0, deferred: 0, macros_synthesized: 0, items_archived: 0 }
  };
  backend.consolidationStatus = cloneObj(deferredProfSaveJob);
  emitConsolidationWS(deferredProfSaveJob);
  await flush(14);
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, true, 'pendingConsolidationRefresh queued while profile is dirty');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length, itemsCallsBeforeProfSave, '0 knowledge-items GETs while profile is dirty');

  clickAction({ action: 'profile-save' });
  await flush(16);
  assert.strictEqual(AceLab.state.profileDirty, false, 'profile-save clears profileDirty');
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, false, 'profile-save flushes pendingConsolidationRefresh');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, kCallsBeforeProfSave + 1, 'profile-save flushes exactly 1 Knowledge GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length, opsCallsBeforeProfSave + 1, 'profile-save flushes exactly 1 Ops GET (no duplicate)');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length, itemsCallsBeforeProfSave + 1, 'profile-save flushes exactly 1 knowledge-items GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length, macrosCallsBeforeProfSave + 1, 'profile-save flushes exactly 1 macros GET');

  clickAction({ action: 'profile-toggle', profileField: 'edit_strategy.block_shell_file_mutation' });
  assert.strictEqual(AceLab.state.profileDirty, true, 'profile-toggle marks profileDirty before reset');
  const kCallsBeforeProfReset = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length;
  const opsCallsBeforeProfReset = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length;
  const itemsCallsBeforeProfReset = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length;
  const macrosCallsBeforeProfReset = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length;

  backend.epoch = 24;
  backend.globalEpoch = 24;
  const deferredProfResetJob = {
    job_id: 'cons-job-deferred-prof-reset', status: 'completed', project_id: '', scope: 'all', dry_run: false,
    phase: 'done', batch: 1, total_batches: 1, inspected: 1, approved: 0, rejected: 0, deferred: 0,
    started_at: 1700003100, updated_at: 1700003110, finished_at: 1700003110,
    result: { epoch: 24, global_epoch: 24, approved: 0, rejected: 0, deferred: 0, macros_synthesized: 0, items_archived: 0 }
  };
  backend.consolidationStatus = cloneObj(deferredProfResetJob);
  emitConsolidationWS(deferredProfResetJob);
  await flush(14);
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, true, 'pendingConsolidationRefresh queued while profile is dirty before reset');

  clickAction({ action: 'profile-reset' });
  await flush(16);
  assert.strictEqual(AceLab.state.profileDirty, false, 'profile-reset clears profileDirty');
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, false, 'profile-reset flushes pendingConsolidationRefresh');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, kCallsBeforeProfReset + 1, 'profile-reset flushes exactly 1 Knowledge GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length, opsCallsBeforeProfReset + 1, 'profile-reset flushes exactly 1 Ops GET (no duplicate)');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length, itemsCallsBeforeProfReset + 1, 'profile-reset flushes exactly 1 knowledge-items GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length, macrosCallsBeforeProfReset + 1, 'profile-reset flushes exactly 1 macros GET');

  // 11e. Focused #tasks-search-in defers consolidation refresh; blurring (focusout) schedules setTimeout(..., 0) and flushes cleanly.
  AceLab.switchView('tasks');
  await flush(14);
  const tasksSearchInput = makeEl('tasks-search-in', 'input');
  tasksSearchInput.closest = (sel) => (sel === '#tasks-host' ? getEl('tasks-host') : null);
  elements.set('tasks-search-in', tasksSearchInput);
  const origTasksHostContains = getEl('tasks-host').contains;
  getEl('tasks-host').contains = (other) => other === tasksSearchInput || origTasksHostContains.call(getEl('tasks-host'), other);
  ctx.document.activeElement = tasksSearchInput;
  assert.strictEqual(AceLab.state.editingTaskId, null, 'no task config editor open during search focus test');
  assert.strictEqual(AceLab.hasActiveInlineEditor('tasks'), true, 'focused #tasks-search-in counts as active inline editor');

  const tasksSearchHTML = getEl('tasks-host').innerHTML;
  const tasksCallsBeforeSearchDefer = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/tasks').length;
  const kCallsBeforeSearchDefer = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length;
  const opsCallsBeforeSearchDefer = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length;
  const itemsCallsBeforeSearchDefer = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length;
  const macrosCallsBeforeSearchDefer = calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length;

  backend.epoch = 25;
  backend.globalEpoch = 25;
  const deferredSearchJob = {
    job_id: 'cons-job-deferred-search-blur', status: 'completed', project_id: '', scope: 'all', dry_run: false,
    phase: 'done', batch: 1, total_batches: 1, inspected: 1, approved: 0, rejected: 0, deferred: 0,
    started_at: 1700003200, updated_at: 1700003210, finished_at: 1700003210,
    result: { epoch: 25, global_epoch: 25, approved: 0, rejected: 0, deferred: 0, macros_synthesized: 0, items_archived: 0 }
  };
  backend.consolidationStatus = cloneObj(deferredSearchJob);
  emitConsolidationWS(deferredSearchJob);
  await flush(14);
  assert.strictEqual(getEl('tasks-host').innerHTML, tasksSearchHTML, 'focused #tasks-search-in DOM is NOT clobbered during WS completed');
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, true, 'pendingConsolidationRefresh queued while #tasks-search-in is focused');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/tasks').length, tasksCallsBeforeSearchDefer, '0 Tasks GETs while #tasks-search-in is focused');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length, itemsCallsBeforeSearchDefer, '0 knowledge-items GETs while #tasks-search-in is focused');

  const focusoutHandlers = listeners.focusout || [];
  assert(focusoutHandlers.length > 0, 'document registers focusout listener');
  const runZeroTimers = () => {
    const zeroTimers = pendingTimers.filter(t => t.ms === 0);
    pendingTimers = pendingTimers.filter(t => t.ms !== 0);
    zeroTimers.forEach(t => t.fn());
    return zeroTimers.length;
  };
  pendingTimers = pendingTimers.filter(t => t.ms !== 0);

  // Non-form control focusout must not schedule a flush timer.
  focusoutHandlers.forEach(fn => fn({ target: makeEl('non-form-btn', 'button') }));
  assert.strictEqual(pendingTimers.filter(t => t.ms === 0).length, 0, 'focusout on non-form button schedules 0 flush timers');

  // If focus remains on a form control inside #tasks-host when the macrotask fires, refresh stays deferred.
  focusoutHandlers.forEach(fn => fn({ target: tasksSearchInput }));
  assert.strictEqual(runZeroTimers(), 1, 'focusout on #tasks-search-in schedules 1 zero-delay flush timer');
  await flush(10);
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, true, 'refresh stays deferred if focus remains inside #tasks-host');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/tasks').length, tasksCallsBeforeSearchDefer, '0 Tasks GETs while activeElement stays on #tasks-search-in');

  // Blurring #tasks-search-in to document.body flushes the deferred refresh cleanly on the next tick.
  ctx.document.activeElement = ctx.document.body;
  focusoutHandlers.forEach(fn => fn({ target: tasksSearchInput }));
  assert.strictEqual(runZeroTimers(), 1, 'blurring #tasks-search-in schedules 1 zero-delay flush timer');
  await flush(16);
  assert.strictEqual(AceLab.state.pendingConsolidationRefresh, false, 'focusout blur clears pendingConsolidationRefresh');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/tasks').length, tasksCallsBeforeSearchDefer + 1, 'focusout blur flushes exactly 1 Tasks GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/knowledge').length, kCallsBeforeSearchDefer + 1, 'focusout blur flushes exactly 1 Knowledge GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops').length, opsCallsBeforeSearchDefer + 1, 'focusout blur flushes exactly 1 Ops GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/knowledge-items?project_id=&status=active').length, itemsCallsBeforeSearchDefer + 1, 'focusout blur flushes exactly 1 knowledge-items GET');
  assert.strictEqual(calls.filter(c => c.method === 'GET' && c.url === '/api/v1/ops/macros?project_id=&status=active').length, macrosCallsBeforeSearchDefer + 1, 'focusout blur flushes exactly 1 macros GET');
  assert(getEl('tasks-host').innerHTML.includes('Epoch #25'), 'tasks view renders refreshed Epoch #25 after #tasks-search-in blur');

  process.exit(0);
})().catch(err => { console.error(err); process.exit(1); });
`
	harnessPath := filepath.Join(tmpDir, "learning_loop_ui_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write learning_loop_ui_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA learning loop UI test failed: %v\n%s", cerr, string(out))
	}
}

func TestWebSPASwarmViewRoutingAndDeltaSync(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()

	indexBytes, err := fs.ReadFile(staticFS, "index.html")
	if err != nil {
		t.Fatalf("read embedded index.html: %v", err)
	}
	indexHTML := string(indexBytes)

	for _, reqID := range []string{
		`id="view-swarm"`,
		`id="inline-swarm-card"`,
		`id="rail-swarm-dot"`,
	} {
		if !strings.Contains(indexHTML, reqID) {
			t.Fatalf("index.html missing required Swarm element %s", reqID)
		}
	}
	bottomNavRe := regexp.MustCompile(`(?s)<nav\s+class="bottom-nav"[^>]*>(.*?)</nav>`)
	bnMatch := bottomNavRe.FindStringSubmatch(indexHTML)
	if len(bnMatch) < 2 {
		t.Fatal("index.html missing <nav class=\"bottom-nav\"> block")
	}
	buttonRe := regexp.MustCompile(`<button\b`)
	if got := len(buttonRe.FindAllString(bnMatch[1], -1)); got != 5 {
		t.Fatalf(".bottom-nav has %d buttons, want strictly 5", got)
	}

	cssBytes, err := fs.ReadFile(staticFS, "app.css")
	if err != nil {
		t.Fatalf("read embedded app.css: %v", err)
	}
	cleanCSS := stripCSSComments(string(cssBytes))
	for _, wantSel := range []string{
		".inline-swarm-card",
		".swarm-run-pills",
		".swarm-run-header",
		".swarm-run-title",
		".swarm-metrics",
		".swarm-drift-banner",
		".swarm-steer-bar",
		".swarm-members-grid",
		".swarm-member-card",
		".swarm-member-preview",
		".swarm-sev-group",
		".swarm-sev-group-head",
		".swarm-finding-row",
		".swarm-finding-fix",
		".swarm-details-group",
		".swarm-details",
		".popover-quota-row",
		".quota-bucket-row",
		".node-model-badge",
	} {
		if !strings.Contains(cleanCSS, wantSel) {
			t.Fatalf("app.css missing required Swarm/Quota/Flow selector %s", wantSel)
		}
	}
	if len(extractMediaBlocks(cleanCSS, "(max-width: 760px)")) == 0 {
		t.Fatal("app.css missing responsive @media (max-width: 760px) block for Swarm layout")
	}
	if hits := auditFontSizes("app.css", cleanCSS); len(hits) != 0 {
		t.Fatalf("app.css font-size < 11.5px violations:\n%s", strings.Join(hits, "\n"))
	}
	if m := regexp.MustCompile(`(?i)\btransition(?:-property)?\s*:[^;{}]*\ball\b`).FindString(cleanCSS); m != "" {
		t.Fatalf("app.css must contain zero 'transition: all' declarations, found %q", m)
	}

	tmpDir := t.TempDir()
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, rerr := fs.ReadFile(staticFS, scriptRel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, rerr)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if merr := os.MkdirAll(filepath.Dir(dst), 0o700); merr != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, merr)
		}
		if werr := os.WriteFile(dst, jsBytes, 0o600); werr != nil {
			t.Fatalf("write %s: %v", scriptRel, werr)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const scriptFiles = process.argv.slice(2);

function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}
function makeEl(id, tag = 'div') {
  const attrs = new Map();
  return {
    id, tagName: tag.toUpperCase(), value: '', innerHTML: '', textContent: '', hidden: false,
    disabled: false, style: { setProperty() {} }, dataset: {}, scrollTop: 0, scrollLeft: 0,
    scrollHeight: 0, scrollWidth: 0, clientHeight: 600, clientWidth: 1200,
    classList: makeClassList(), className: '',
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    hasAttribute(k) { return attrs.has(k); },
    removeAttribute(k) { attrs.delete(k); },
    addEventListener() {}, removeEventListener() {}, focus() {}, select() {}, click() {},
    contains(other) { return other === this; },
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 10, right: 200, top: 10, bottom: 50, width: 190, height: 40 }; },
    scrollIntoView() {}
  };
}
const elements = new Map();
const getEl = (id) => { if (!elements.has(id)) elements.set(id, makeEl(id)); return elements.get(id); };
const viewChat = getEl('view-chat'); viewChat.classList.add('active');
const viewSwarm = getEl('view-swarm');
const railChatBtn = makeEl('rail-chat-btn', 'button'); railChatBtn.dataset.view = 'chat'; railChatBtn.classList.add('rail-btn', 'active');
const railSwarmBtn = makeEl('rail-swarm-btn', 'button'); railSwarmBtn.dataset.view = 'swarm'; railSwarmBtn.classList.add('rail-btn');
const bnavMoreBtn = getEl('bnav-more-btn'); bnavMoreBtn.classList.add('bnav-btn');

const wsInstances = [];
let pendingTimers = [];
let nextTimerId = 1;
const hashHistory = [];
const winLocation = { protocol: 'http:', host: '127.0.0.1:8790', hash: '#swarm/run-123' };

class FakeWS {
  constructor(url) { this.url = url; this.readyState = 1; this.handlers = {}; wsInstances.push(this); }
  addEventListener(ev, fn) { this.handlers[ev] = this.handlers[ev] || []; this.handlers[ev].push(fn); }
  emit(ev, payload) { (this.handlers[ev] || []).forEach(fn => fn(payload)); }
  close() { this.readyState = 3; }
}
FakeWS.CONNECTING = 0; FakeWS.OPEN = 1; FakeWS.CLOSED = 3;

const makeResp = (status, obj) => ({
  ok: status >= 200 && status < 300, status,
  headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
  json: async () => obj, text: async () => JSON.stringify(obj)
});
const swarmsFixture = [
  {
    id: 'run-other', origin_session_id: 'sess-other', kind: 'custom', title: 'Archived Audit',
    status: 'done', member_count: 2, done_count: 2, est_cost_usd: 0.04, created_at: 1700000050
  },
  {
    id: 'run-123', origin_session_id: 'sess-1', kind: 'review', preset: 'multi-lens',
    isolation_mode: 'blind', title: 'Security & Concurrency Swarm', status: 'running',
    member_count: 2, done_count: 0, est_cost_usd: 0.02, created_at: 1700000100
  }
];
const swarmDetail123 = {
  id: 'run-123', origin_session_id: 'sess-1', kind: 'review', preset: 'multi-lens',
  isolation_mode: 'blind', title: 'Security & Concurrency Swarm', goal: 'Audit locking and auth paths',
  status: 'running', quorum: 2, max_cost_usd: 1.5, est_cost_usd: 0.02, created_at: 1700000100,
  members: [
    {
      member_id: 'lens-sec', role_kind: 'lens', title: 'Security Lens', status: 'running', phase: 'reading',
      engine_id: 'engine-a', model_id: 'model-lens-1', effort: 'high',
      tool_calls: 2, input_tokens: 4000, cached_input_tokens: 2000, output_tokens: 180, est_cost_usd: 0.01
    },
    {
      member_id: 'anchor-1', role_kind: 'anchor', title: 'Anchor Judge', status: 'queued', phase: 'waiting',
      engine_id: 'engine-b', model_id: 'model-anchor-1', effort: 'high',
      tool_calls: 0, input_tokens: 0, cached_input_tokens: 0, output_tokens: 0, est_cost_usd: 0
    }
  ],
  entries: []
};
const quotaBucketsFixture = [
  {
    bucket: 'tier-primary', mode: 'budget_rate', allowed: true, quota_warning: true,
    daily_used_usd: 4.25, daily_limit_usd: 5.0, rolling_24h_used_usd: 4.25, rolling_24h_limit_usd: 6.0,
    monthly_used_usd: 18.5, monthly_limit_usd: 50.0, cache_hit_ratio_24h: 0.72,
    fallback_engine: 'engine-b', fallback_model: 'model-fallback', fallback_effort: 'medium',
    reason: 'Approaching daily soft budget'
  }
];
const sessObj = {
  id: 'sess-1', title: 'Primary Session', monogram: 'GN', accent_token: 'neutral',
  attention_state: 'idle', updated_at: 1700000100
};

const ctx = {
  console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
  localStorage: { getItem: () => null, setItem: () => {}, removeItem: () => {} },
  navigator: { clipboard: { writeText: async () => {} }, language: 'en-US', languages: ['en-US'] },
  WebSocket: FakeWS,
  IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
  setTimeout: (fn, ms) => { const id = nextTimerId++; pendingTimers.push({ id, fn, ms: Number(ms || 0) }); return id; },
  clearTimeout: (id) => { pendingTimers = pendingTimers.filter(t => t.id !== id); },
  setInterval: () => 1, clearInterval: () => {},
  fetch: async (url) => {
    if (url.startsWith('/api/v1/bootstrap')) {
      return makeResp(200, {
        projects: [],
        general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 1, needs_attention_count: 0 },
        workers_summary: { warm: 1, max_warm: 4, running: 1, active_swarms: 1 },
        quota: [{ provider: 'tier-primary', remaining_ratio: 0.15 }],
        quota_buckets: JSON.parse(JSON.stringify(quotaBucketsFixture)),
        swarms: JSON.parse(JSON.stringify(swarmsFixture)),
        offload_leases: [], available_models: [],
        sessions: { needs_attention: [], active_now: [], recent: [sessObj] },
        active_flows: [], events_delta: [], latest_seq: 120
      });
    }
    if (url === '/api/v1/swarms') return makeResp(200, { swarms: JSON.parse(JSON.stringify(swarmsFixture)) });
    if (url.startsWith('/api/v1/swarms/run-123')) return makeResp(200, JSON.parse(JSON.stringify(swarmDetail123)));
    if (url.startsWith('/api/v1/sessions/sess-1/evidence')) return makeResp(200, { captures: [] });
    if (url.startsWith('/api/v1/sessions/sess-1')) return makeResp(200, { session: sessObj, events: [], checkpoints: [], prompt_queue: [] });
    if (url === '/api/v1/ops') {
      return makeResp(200, {
        incidents: [], reversible_facts: [], scheduled_jobs: [], knowledge_proposals: [],
        knowledge_flags: { stale_terms: [], grandfathered_skills: [] },
        engine_inspector: { engines: {}, routing: { roles: {} }, profiles: {}, audits: {} }
      });
    }
    return makeResp(404, { error: 'unhandled route: ' + url });
  },
  document: {
    readyState: 'complete',
    documentElement: makeEl('html', 'html'),
    body: { classList: makeClassList() },
    getElementById: getEl,
    querySelectorAll: (sel) => {
      if (sel === '.view') return [viewChat, viewSwarm];
      if (sel === '.rail-btn, .bnav-btn') return [railChatBtn, railSwarmBtn, bnavMoreBtn];
      return [];
    },
    addEventListener: () => {}
  },
  window: {
    innerWidth: 1280, innerHeight: 900, location: winLocation,
    history: { replaceState(_st, _title, nextHash) { hashHistory.push(String(nextHash)); winLocation.hash = String(nextHash); } },
    visualViewport: { height: 900, addEventListener() {} },
    addEventListener() {}
  }
};
vm.createContext(ctx);
for (const sp of scriptFiles) vm.runInContext(fs.readFileSync(sp, 'utf8'), ctx, { filename: sp });
const AceLab = ctx.window.AceLab;
const flush = async (n = 64) => { for (let i = 0; i < n; i++) await Promise.resolve(); };

(async () => {
  await flush(64);

  // 1. Booting #swarm/run-123 selects view 'swarm' and preserves currentSwarmId === 'run-123'.
  assert.strictEqual(AceLab.state.view, 'swarm', 'boot hash #swarm/run-123 selects view "swarm"');
  assert.strictEqual(AceLab.state.currentSwarmId, 'run-123', 'boot hash #swarm/run-123 sets state.currentSwarmId="run-123"');
  assert.strictEqual(viewSwarm.classList.contains('active'), true, '#view-swarm marked active');
  assert.strictEqual(viewChat.classList.contains('active'), false, '#view-chat inactive');
  assert.strictEqual(bnavMoreBtn.classList.contains('active'), true, '#bnav-more-btn active for swarm view');
  assert.strictEqual(hashHistory[hashHistory.length - 1], '#swarm/run-123', 'URL hash preserved as #swarm/run-123');
  assert(getEl('swarm-host').innerHTML.includes('Security &amp; Concurrency Swarm'), 'swarm view renders run-123 title');

  // 2. Bootstrap hydration populates state.swarms, state.quotaBuckets, indicators, inline card, and workers popover telemetry.
  assert.strictEqual(AceLab.state.swarms.length, 2, 'bootstrap hydrated state.swarms');
  assert.strictEqual(AceLab.state.quotaBuckets.length, 1, 'bootstrap hydrated state.quotaBuckets');
  assert.strictEqual(AceLab.state.quotaBuckets[0].bucket, 'tier-primary', 'quotaBuckets retains bucket name');
  assert.strictEqual(getEl('rail-swarm-dot').hidden, false, '#rail-swarm-dot shown for active swarm');
  assert.strictEqual(getEl('bnav-more-badge').hidden, false, '#bnav-more-badge shown for active swarm');
  assert.strictEqual(getEl('bnav-more-badge').textContent, '1', '#bnav-more-badge shows 1 active swarm');

  const inlineCard = getEl('inline-swarm-card');
  assert.strictEqual(inlineCard.hidden, false, '#inline-swarm-card visible for session-bound swarm');
  assert(inlineCard.innerHTML.includes('Security &amp; Concurrency Swarm') && inlineCard.innerHTML.includes('0/2 members') && inlineCard.innerHTML.includes('data-swarm-id="run-123"'), '#inline-swarm-card renders title, progress, and open-swarm-view action');

  AceLab.openWorkersPopover(getEl('top-workers-btn'));
  const popHost = getEl('popover-host');
  assert.strictEqual(popHost.hidden, false, 'workers popover opens');
  assert(popHost.innerHTML.includes('popover-quota-list') && popHost.innerHTML.includes('popover-quota-row'), 'workers popover renders quota bucket list');
  assert(popHost.innerHTML.includes('tier-primary') && popHost.innerHTML.includes('$4.25/$5.00/d') && popHost.innerHTML.includes('24h cache 72%'), 'workers popover renders bucket spend & cache ratio');
  assert(popHost.innerHTML.includes('fallback → engine-b/model-fallback (medium)'), 'workers popover renders quota fallback badge');
  AceLab.closePopover(false);

  // 3. WS swarm_member_delta updates member progress & live preview without dropping behind wsSnapshotFloorSeq.
  assert.strictEqual(AceLab.state.wsSnapshotFloorSeq, 120, 'wsSnapshotFloorSeq initialized from bootstrap latest_seq=120');
  assert(wsInstances.length > 0, 'WebSocket connected after bootstrap');
  const ws = wsInstances[wsInstances.length - 1];

  ws.emit('message', {
    data: JSON.stringify({
      type: 'swarm_member_delta', seq: 0, session_id: 'sess-1',
      payload: JSON.stringify({
        run_id: 'run-123', member_id: 'lens-sec', phase: 'analyzing', status: 'running',
        tool_calls: 7, text_preview: 'Checking mutex lock ordering in handler.go',
        input_tokens: 12000, cached_input_tokens: 9000, output_tokens: 640, est_cost_usd: 0.035,
        ts_ms: 1700000200000
      })
    })
  });
  const liveSnap1 = AceLab.state.swarmMemberDeltas['run-123']['lens-sec'];
  assert(liveSnap1 && liveSnap1.tool_calls === 7 && liveSnap1.phase === 'analyzing', 'seq=0 swarm_member_delta accepted despite wsSnapshotFloorSeq=120');
  assert.strictEqual(AceLab.state.wsSnapshotFloorSeq, 120, 'swarm_member_delta preserves wsSnapshotFloorSeq');
  assert.strictEqual(AceLab.state.lastSeq, 120, 'swarm_member_delta preserves lastSeq');
  assert(AceLab.state.currentSwarm && Array.isArray(AceLab.state.currentSwarm.members) && AceLab.state.currentSwarm.members.length === 2, 'currentSwarm detail hydrated with 2 members, got: ' + JSON.stringify(AceLab.state.currentSwarm));
  const swarmHTML1 = getEl('swarm-host').innerHTML;
  assert(swarmHTML1.includes('7 tools') && swarmHTML1.includes('in 12.0k · out 640') && swarmHTML1.includes('cache 75%'), 'swarm card reflects live delta token/tool metrics; got: ' + swarmHTML1);
  assert(swarmHTML1.includes('analyzing') && swarmHTML1.includes('Checking mutex lock ordering in handler.go'), 'swarm card reflects live phase & preview');

  // Second delta with seq=42 (still <= wsSnapshotFloorSeq=120) flushes on throttle timer; stale ts_ms is ignored.
  ws.emit('message', {
    data: JSON.stringify({
      type: 'swarm_member_delta', seq: 42, session_id: 'sess-1',
      payload: JSON.stringify({
        run_id: 'run-123', member_id: 'lens-sec', phase: 'verifying', status: 'running',
        tool_calls: 9, text_preview: 'Found lock inversion candidate',
        input_tokens: 14000, cached_input_tokens: 10500, output_tokens: 800, est_cost_usd: 0.042,
        ts_ms: 1700000205000
      })
    })
  });
  ws.emit('message', {
    data: JSON.stringify({
      type: 'swarm_member_delta', seq: 0, session_id: 'sess-1',
      payload: JSON.stringify({
        run_id: 'run-123', member_id: 'lens-sec', phase: 'stale', status: 'running',
        tool_calls: 1, text_preview: 'Stale preview must be ignored', ts_ms: 1700000100000
      })
    })
  });
  const renderTimers = pendingTimers.filter(t => t.ms === 80);
  pendingTimers = pendingTimers.filter(t => t.ms !== 80);
  renderTimers.forEach(t => t.fn());
  const swarmHTML2 = getEl('swarm-host').innerHTML;
  assert(swarmHTML2.includes('9 tools') && swarmHTML2.includes('Found lock inversion candidate') && !swarmHTML2.includes('Stale preview must be ignored'), 'throttled delta renders latest progress and drops stale ts_ms');

  process.exit(0);
})().catch(err => { console.error(err); process.exit(1); });
`
	harnessPath := filepath.Join(tmpDir, "swarm_view_routing_delta_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write swarm_view_routing_delta_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("Node SPA swarm view routing & delta test failed: %v\n%s", cerr, string(out))
	}
}
