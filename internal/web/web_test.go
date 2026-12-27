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
	if strings.Contains(indexHTML, `<select`) && (strings.Contains(indexHTML, `id="project-filter"`) || strings.Contains(indexHTML, `id="flow-run-select"`)) {
		t.Fatal("index.html must replace native project-filter and flow-run-select with custom borderless dropdowns")
	}
	for _, reqID := range []string{
		`id="popover-host"`,
		`id="project-filter-btn"`,
		`id="toggle-flow-sessions-btn"`,
		`id="flow-run-btn"`,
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
	} {
		re := regexp.MustCompile(`(?ms)^` + regexp.QuoteMeta(btnSel) + `\s*\{([^}]*)\}`)
		m := re.FindStringSubmatch(cleanCSS)
		if len(m) < 2 || !regexp.MustCompile(`border\s*:\s*none\s*;`).MatchString(m[1]) {
			t.Fatalf("app.css borderless rule %s must explicitly set border: none", btnSel)
		}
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

  // Verify unified 2D Flow DAG renders all 3 flows simultaneously with SVG arrows and inter-flow tags.
  const initialDagHTML = getEl('dag-canvas').innerHTML;
  assert(initialDagHTML.includes('id="flow-cluster-f-1"') && initialDagHTML.includes('id="flow-cluster-f-2"') && initialDagHTML.includes('id="flow-cluster-f-3"'), 'all 3 flows rendered simultaneously on #dag-canvas');
  assert(initialDagHTML.includes('<marker') && initialDagHTML.includes('flow-edge-intra') && initialDagHTML.includes('flow-edge-inter'), 'SVG markers, intra-flow edges, and inter-flow edges rendered');
  assert(initialDagHTML.includes('#1 → #2') && initialDagHTML.includes('#2 → #3'), 'inter-flow sequence pill labels #1 -> #2 and #2 -> #3 rendered');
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

  // Focus f-2 via select-flow-run -> focuses f-2 WITHOUT hiding sibling flows f-1 and f-3.
  clickAction({ action: 'select-flow-run', fid: 'f-2' });
  await flush(10);
  const dagHTML = getEl('dag-canvas').innerHTML;
  assert(dagHTML.includes('flow-cluster focused" id="flow-cluster-f-2"'), 'select-flow-run focuses f-2 cluster');
  assert(dagHTML.includes('id="flow-cluster-f-1"') && dagHTML.includes('id="flow-cluster-f-3"'), 'focusing f-2 keeps sibling flows f-1 and f-3 visible');
  assert(dagHTML.includes('dag-node failed') && dagHTML.includes('INFRA ERROR'), 'infra_error node styled as failed with INFRA ERROR label');
  assert(dagHTML.includes('dag-node resolved') && dagHTML.includes('CANCELED'), 'canceled node styled as resolved with CANCELED label');
  assert(getEl('rail-flow-dot').className.includes('red') && !getEl('rail-flow-dot').hidden, 'unresolved infra_error highlights rail-flow-dot red');

  // Direct geometric oracle on AceLab.computeUnifiedFlowLayout(...) — Desktop (strict L -> R)
  const geoLayout = ctx.window.AceLab.computeUnifiedFlowLayout([flowF1, flowF2, flowF3], { compact: false, viewportWidth: 1280 });
  assert.strictEqual(geoLayout.clusters.length, 3, '3 flow clusters laid out');
  const f1Cluster = geoLayout.clusters.find(c => c.id === 'f-1');
  const f1Xs = new Set(f1Cluster.nodes.map(n => Math.round(n.x)));
  const f1Ys = new Set(f1Cluster.nodes.map(n => Math.round(n.y)));
  assert(f1Xs.size >= 4 && f1Ys.size >= 2, 'desktop 4-node linear chain must be 2D non-collinear (distinct x >= 4 && distinct y >= 2)');
  const clusterXs = new Set(geoLayout.clusters.map(c => Math.round(c.x)));
  const clusterYs = new Set(geoLayout.clusters.map(c => Math.round(c.y)));
  assert(clusterXs.size >= 3 && clusterYs.size >= 2, 'desktop 3 flows must be laid out strictly L->R with 2D stagger (distinct cluster x >= 3 && distinct cluster y >= 2)');

  const boxesOverlap = (a, b) => a.x < b.right && a.right > b.x && a.y < b.bottom && a.bottom > b.y;
  for (let i = 0; i < geoLayout.clusters.length; i++) {
    for (let j = i + 1; j < geoLayout.clusters.length; j++) {
      assert(!boxesOverlap(geoLayout.clusters[i], geoLayout.clusters[j]), 'zero overlapping desktop cluster boxes');
    }
  }
  for (let i = 0; i < geoLayout.nodes.length; i++) {
    for (let j = i + 1; j < geoLayout.nodes.length; j++) {
      assert(!boxesOverlap(geoLayout.nodes[i], geoLayout.nodes[j]), 'zero overlapping desktop node boxes');
    }
  }
  // Desktop: EVERY intra-flow edge is strictly Left -> Right (src.x < dst.x & src.right < dst.x)
  for (const e of geoLayout.intraEdges) {
    const src = geoLayout.nodesByKey[e.runId + ':' + e.from];
    const dst = geoLayout.nodesByKey[e.runId + ':' + e.to];
    assert(src.x < dst.x && src.right < dst.x, 'desktop intra-flow edge ' + e.from + '->' + e.to + ' must move strictly L->R');
  }
  // Desktop: EVERY inter-flow arrow is strictly Left -> Right (cA.right < cB.x)
  assert.strictEqual(geoLayout.interEdges.length, 2, 'desktop renders 2 inter-flow arrows for 3 flows');
  for (let i = 0; i < geoLayout.clusters.length - 1; i++) {
    assert(geoLayout.clusters[i].right < geoLayout.clusters[i + 1].x, 'desktop inter-flow clusters progress strictly L->R');
  }
  // Desktop full-span vertical NOW divider with zero node box intersection
  assert(geoLayout.nowAnchor && geoLayout.nowAnchor.orientation === 'vertical', 'desktop nowAnchor must be vertical');
  assert.strictEqual(geoLayout.nowAnchor.y, 0, 'desktop nowAnchor spans from y=0');
  assert.strictEqual(geoLayout.nowAnchor.h, geoLayout.boardH, 'desktop nowAnchor spans full boardH');
  for (const pn of geoLayout.nodes) {
    assert(geoLayout.nowAnchor.x < pn.x || geoLayout.nowAnchor.x > pn.right, 'desktop vertical nowAnchor must not intersect node ' + pn.id);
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
  assert.strictEqual(mobLayout.clusters.length, 3, 'mobile 3 flow clusters laid out');
  const mobF1 = mobLayout.clusters.find(c => c.id === 'f-1');
  const mobF1Xs = new Set(mobF1.nodes.map(n => Math.round(n.x)));
  const mobF1Ys = new Set(mobF1.nodes.map(n => Math.round(n.y)));
  assert(mobF1Ys.size >= 4 && mobF1Xs.size >= 2, 'mobile 4-node linear chain must be 2D non-collinear (distinct y >= 4 && distinct x >= 2)');
  const mobClusterYs = new Set(mobLayout.clusters.map(c => Math.round(c.y)));
  assert(mobClusterYs.size >= 3, 'mobile 3 flows must stack strictly T->B (distinct cluster y >= 3)');
  for (let i = 0; i < mobLayout.clusters.length; i++) {
    for (let j = i + 1; j < mobLayout.clusters.length; j++) {
      assert(!boxesOverlap(mobLayout.clusters[i], mobLayout.clusters[j]), 'zero overlapping mobile cluster boxes');
    }
  }
  for (let i = 0; i < mobLayout.nodes.length; i++) {
    for (let j = i + 1; j < mobLayout.nodes.length; j++) {
      assert(!boxesOverlap(mobLayout.nodes[i], mobLayout.nodes[j]), 'zero overlapping mobile node boxes');
    }
  }
  // Mobile: EVERY intra-flow edge is strictly Top -> Bottom (src.y < dst.y & src.bottom < dst.y)
  for (const e of mobLayout.intraEdges) {
    const src = mobLayout.nodesByKey[e.runId + ':' + e.from];
    const dst = mobLayout.nodesByKey[e.runId + ':' + e.to];
    assert(src.y < dst.y && src.bottom < dst.y, 'mobile intra-flow edge ' + e.from + '->' + e.to + ' must move strictly T->B');
  }
  // Mobile: EVERY inter-flow arrow is strictly Top -> Bottom (cA.bottom < cB.y)
  assert.strictEqual(mobLayout.interEdges.length, 2, 'mobile renders 2 inter-flow arrows for 3 flows');
  for (let i = 0; i < mobLayout.clusters.length - 1; i++) {
    assert(mobLayout.clusters[i].bottom < mobLayout.clusters[i + 1].y, 'mobile inter-flow clusters progress strictly T->B');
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
  // Mobile full-span horizontal NOW divider with zero node box intersection
  assert(mobLayout.nowAnchor && mobLayout.nowAnchor.orientation === 'horizontal', 'mobile nowAnchor must be horizontal');
  assert.strictEqual(mobLayout.nowAnchor.x, 0, 'mobile nowAnchor spans from x=0');
  assert.strictEqual(mobLayout.nowAnchor.w, mobLayout.boardW, 'mobile nowAnchor spans full boardW');
  for (const pn of mobLayout.nodes) {
    assert(mobLayout.nowAnchor.y < pn.y || mobLayout.nowAnchor.y > pn.bottom, 'mobile horizontal nowAnchor must not intersect node ' + pn.id);
  }

  // Verify placeAfter (all-done) and col-0/row-0 NOW anchors also have zero node box intersection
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
        assert(doneLayout.nowAnchor.x > pn.right, 'desktop all-done nowAnchor placed after all nodes');
      } else {
        assert(doneLayout.nowAnchor.y > pn.bottom, 'mobile all-done nowAnchor placed after all nodes');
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
  const deskAnchor = ctx.window.AceLab.state.flowNowAnchor;
  assert(deskAnchor && deskAnchor.orientation === 'vertical', 'desktop flow view sets vertical flowNowAnchor');
  const expectedDeskScroll = Math.max(0, Math.min(Math.max(0, geoLayout.boardW - 800), Math.round(deskAnchor.focusX - 400)));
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

  // Scroll past NOW to the right -> #nowBtnLabel updates to '← NOW' (using real geoLayout without mutating nowAnchor)
  dagCanvas.scrollLeft = Math.max(0, geoLayout.boardW - 800);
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
  dagCanvas.clientHeight = 420;
  ctx.window.AceLab.handleFlowViewportResize();
  assert(getEl('dag-canvas').innerHTML.includes('class="now-divider horizontal" id="now-divider"'), 'crossing <= 640px switches #now-divider to .horizontal');
  const mobAnchor = ctx.window.AceLab.state.flowNowAnchor;
  assert(mobAnchor && mobAnchor.orientation === 'horizontal', 'mobile resize updates flowNowAnchor to horizontal');
  const expectedMobScrollTop = Math.max(0, Math.min(Math.max(0, mobLayout.boardH - 420), Math.round(mobAnchor.focusY - 210)));
  assert.strictEqual(dagCanvas.scrollTop, expectedMobScrollTop, 'mobile Flow view centers #dag-canvas.scrollTop on horizontal NOW');
  // Mobile scroll away -> shows '↓ NOW' when scrolled to top, '↑ NOW' when scrolled past NOW
  dagCanvas.scrollTop = 0;
  dagCanvas.dispatch('scroll', {});
  assert(getEl('nowBtn').classList.contains('show') && getEl('nowBtnLabel').textContent === '↓ NOW', 'mobile #nowBtnLabel shows ↓ NOW when scrolled above NOW');
  ctx.window.AceLab.state.flowNowAnchor = { ...mobAnchor, y: 120, focusY: 120 };
  dagCanvas.scrollTop = 600;
  dagCanvas.dispatch('scroll', {});
  assert(getEl('nowBtn').classList.contains('show') && getEl('nowBtnLabel').textContent === '↑ NOW', 'mobile #nowBtnLabel shows ↑ NOW when scrolled below NOW');
  ctx.window.AceLab.state.flowNowAnchor = mobAnchor;
  // Cross back to desktop (> 640px) and back to 412 for remaining smoke assertions
  ctx.window.innerWidth = 1280;
  ctx.window.AceLab.handleFlowViewportResize();
  assert(getEl('dag-canvas').innerHTML.includes('class="now-divider" id="now-divider"'), 'crossing > 640px switches #now-divider back to vertical');
  ctx.window.innerWidth = 412;
  ctx.window.AceLab.handleFlowViewportResize();

  // Verify 2-node linear chain diagonal step, 2-flow stagger, >3-node wave split, and same-column skip-edge side-gutter.
  const twoFlowLayout = ctx.window.AceLab.computeUnifiedFlowLayout([
    { id: 'lin2', title: 'Two Step', nodes: [{ id: 'a', wave_index: 1, title: 'A', status: 'done' }, { id: 'b', wave_index: 2, title: 'B', status: 'pending' }], edges: [{ from: 'a', to: 'b' }] },
    { id: 'colskip', title: 'Wave Split & Col Skip', nodes: [
      { id: 'w1', wave_index: 1, title: 'W1', status: 'done' },
      { id: 'w2', wave_index: 1, title: 'W2', status: 'done' },
      { id: 'w3', wave_index: 1, title: 'W3', status: 'running' },
      { id: 'w4', wave_index: 1, title: 'W4', status: 'pending' }
    ], edges: [{ from: 'w1', to: 'w3' }] }
  ], { compact: false, viewportWidth: 1280 });
  assert.strictEqual(new Set(twoFlowLayout.clusters.map(c => Math.round(c.x))).size, 2, '2 flows have distinct cluster X');
  assert.strictEqual(new Set(twoFlowLayout.clusters.map(c => Math.round(c.y))).size, 2, '2 flows have distinct cluster Y via row-0 stagger');
  const lin2Cluster = twoFlowLayout.clusters.find(c => c.id === 'lin2');
  assert.strictEqual(new Set(lin2Cluster.nodes.map(n => Math.round(n.x))).size, 2, '2-node linear chain has 2 distinct X');
  assert.strictEqual(new Set(lin2Cluster.nodes.map(n => Math.round(n.y))).size, 2, '2-node linear chain has 2 distinct Y via diagonal step');
  const colSkipCluster = twoFlowLayout.clusters.find(c => c.id === 'colskip');
  assert.strictEqual(new Set(colSkipCluster.nodes.map(n => Math.round(n.x))).size, 2, 'wave with 4 nodes splits into 2 sub-columns (MAX_NODES_PER_COL=3)');
  const colSkipEdge = twoFlowLayout.intraEdges.find(e => e.runId === 'colskip' && e.from === 'w1' && e.to === 'w3');
  const w2Box = twoFlowLayout.nodesByKey['colskip:w2'];
  assert(colSkipEdge && colSkipEdge.kind === 'ortho-side', 'same-column skip-edge uses side-gutter routing');
  for (let i = 0; i < colSkipEdge.points.length - 1; i++) {
    const a = colSkipEdge.points[i], b = colSkipEdge.points[i + 1];
    assert(!segIntersectsBox(a.x, a.y, b.x, b.y, w2Box), 'same-column skip-edge w1->w3 must route outside middle node w2');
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
      if (parsed.arm) return makeResp(200, { confirm_token: 'tok-stop-all-1', active_workers: 2 });
      return makeResp(200, { stopped_workers: 2 });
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
  return null;
};
settingsHost.contains = (node) => (
  node === settingsHost ||
  node === settingsShellNode ||
  node === settingsNavNode ||
  node === settingsPaneNode ||
  node === settingsContentNode ||
  node === codeWrapToggleStub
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
  feature_models: {}
};
let settingsRevision = 3;
let staleSettingsRespOverride = null;

const defaultWarmWorkers = 3;
const defaultLightConc = 4;
const defaultHeavyConc = 1;

function buildSettingsResp() {
  const effWarm = fixtureSettings.max_warm_workers > 0 ? fixtureSettings.max_warm_workers : defaultWarmWorkers;
  const effLight = fixtureSettings.light_concurrency > 0 ? fixtureSettings.light_concurrency : defaultLightConc;
  const effHeavy = fixtureSettings.heavy_concurrency > 0 ? fixtureSettings.heavy_concurrency : defaultHeavyConc;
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
      effective_heavy_concurrency: effHeavy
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
  const getEl = (id) => {
    if (!elements.has(id)) {
      const node = makeEl(id);
      elements.set(id, node);
      if (id === 'tasks-host' || id === 'knowledge-host' || id === 'modal-box') {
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
    WebSocket: class FakeWS { constructor(url) { this.url = url; this.readyState = 1; } addEventListener() {} close() {} },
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
  return { ctx, AceLab: ctx.window.AceLab, getEl, listeners, calls, hashHistory, backend };
}

async function flush(ticks = 14) { for (let i = 0; i < ticks; i++) await new Promise(r => setImmediate(r)); }

(async () => {
  // === Part 0: Deep-link hash boot parsing ===
  for (const tc of [
    { hash: '#ops', wantView: 'tasks', wantSubtab: 'proposals', wantProfile: null },
    { hash: '#knowledge/facts', wantView: 'knowledge', wantSubtab: 'facts', wantProfile: null },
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
  clickAction({ action: 'tasks-set-filter', filter: 'all' });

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
