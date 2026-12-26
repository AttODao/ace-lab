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
		if os.Getenv("ACE_REQUIRE_NODE") == "1" {
			t.Fatalf("node binary required (ACE_REQUIRE_NODE=1) but missing from PATH: %v", err)
		}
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

	for _, tone := range []string{"aqua", "yellow", "blue", "orange", "green", "purple", "red", "neutral"} {
		sel := fmt.Sprintf(`.monogram[data-tone="%s"]`, tone)
		if !strings.Contains(cleanCSS, sel) {
			t.Fatalf("app.css missing required monogram selector %s", sel)
		}
	}
	if !strings.Contains(indexHTML, `data-tone="neutral"`) {
		t.Fatal("index.html missing [GN] General neutral monogram data-tone=\"neutral\"")
	}
	if !strings.Contains(cleanCSS, "@media (max-width: 640px)") {
		t.Fatal("app.css missing Phone @media (max-width: 640px) block")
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
  return {
    id, tagName: tag.toUpperCase(), value: '', innerHTML: '', textContent: '', hidden: false,
    disabled: false, style: { setProperty() {} }, dataset: {}, scrollTop: 0, scrollHeight: 0,
    classList: makeClassList(), className: '',
    addEventListener() {}, removeEventListener() {}, focus() {}, click() {},
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 0, right: 100, top: 0, bottom: 100, width: 100, height: 100 }; },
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

const fixtureBootstrap = {
  projects: [
    { id: 'proj-a', monogram: 'ALP', display_name: 'alpha', accent_token: 'aqua', pinned_rank: 1, session_count: 1, needs_attention_count: 1 },
    { id: 'proj-b', monogram: 'BET', display_name: 'beta', accent_token: 'blue', pinned_rank: 2, session_count: 0, needs_attention_count: 0 }
  ],
  general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 1, needs_attention_count: 0 },
  workers_summary: { warm: 1, max_warm: 3, running: 1 },
  quota: [{ allowed: true, bucket: 'default', remaining_ratio: 0.9, quota_warning: false }],
  offload_leases: [],
  sessions: {
    needs_attention: [{
      id: 's-ho', primary_project_id: 'proj-a', linked_project_ids: [], monogram: 'ALP', display_name: 'alpha',
      accent_token: 'aqua', title: '<script>alert(1)</script>', mode: 'act', unattended_mode: false,
      role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', attention_state: 'handoff', turn_count: 1, updated_at: 1000
    }],
    active_now: [],
    recent: [{
      id: 's-gn', primary_project_id: null, linked_project_ids: [], monogram: 'GN', display_name: 'General',
      accent_token: 'neutral', title: 'Scratch notes', mode: 'act', unattended_mode: false,
      role_id: 'implementer', engine_id: 'eng-1', model_id: 'model-a', attention_state: 'idle', turn_count: 1, updated_at: 900
    }]
  },
  active_flows: [{ id: 'f-1', title: 'Pipeline', current_wave: 2, total_waves: 3, status: 'running' }],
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
  id: 'f-1', title: 'Pipeline', current_wave: 2, total_waves: 3, status: 'running',
  nodes: [
    { id: 'n1', kind: 'agent', wave_index: 1, title: 'Plan', status: 'done', resolution_state: 'unresolved', completed_order: 1 },
    { id: 'n2', kind: 'exec', wave_index: 2, title: 'Build', status: 'pending', resolution_state: 'unresolved' }
  ],
  edges: [{ from: 'n1', to: 'n2' }]
};

const flowF2 = {
  id: 'f-2', title: 'Cancelled Run', current_wave: 2, total_waves: 2, status: 'cancelled',
  nodes: [
    { id: 'n-infra', kind: 'exec', wave_index: 1, title: 'InfraStep', status: 'infra_error', resolution_state: 'unresolved' },
    { id: 'n-cancel', kind: 'agent', wave_index: 2, title: 'CancelStep', status: 'canceled', resolution_state: 'unresolved' },
    { id: 'n-skip', kind: 'agent', wave_index: 2, title: 'SkipStep', status: 'skipped', resolution_state: 'unresolved' }
  ],
  edges: []
};

const ctx = {
  console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
  localStorage: { getItem: () => null, setItem: () => {} },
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
        audits: {}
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
    if (url === '/api/v1/sessions/s-ho/evidence') return makeResp(404, { error: { code: 'not_found', message: 'none' } });
    if (url === '/api/v1/sessions/s-gn/evidence') return makeResp(404, { error: { code: 'not_found', message: 'none' } });
    if (url === '/api/v1/sessions/s-gn' && method === 'DELETE') {
      deletedSessionIds.add('s-gn');
      return makeResp(200, { deleted: true });
    }
    if (url.startsWith('/api/v1/sessions?')) {
      if (sessionsListOverride) return makeResp(200, sessionsListOverride(url));
      const allLive = [
        ...fixtureBootstrap.sessions.needs_attention,
        ...fixtureBootstrap.sessions.recent
      ].filter(s => !deletedSessionIds.has(s.id));
      return makeResp(200, { sessions: allLive });
    }
    if (url === '/api/v1/sessions' && method === 'POST') {
      const parsed = JSON.parse(body || '{}');
      const id = 's-created-' + (++createSessionCounter);
      const created = {
        id, primary_project_id: parsed.primary_project_id || null, linked_project_ids: parsed.linked_project_ids || [],
        monogram: parsed.primary_project_id ? 'ALP' : 'GN', display_name: parsed.primary_project_id ? 'alpha' : 'General',
        accent_token: parsed.primary_project_id ? 'aqua' : 'neutral', title: parsed.title || 'Created',
        mode: parsed.mode || 'act', unattended_mode: Boolean(parsed.unattended_mode),
        role_id: parsed.role_id || 'implementer', engine_id: parsed.role_id === 'reviewer' ? 'eng-2' : 'eng-1',
        model_id: parsed.role_id === 'reviewer' ? 'model-b' : 'model-a', attention_state: 'idle', turn_count: 1, updated_at: 2000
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
    if (url === '/api/v1/flows') return makeResp(200, {
      flows: [
        { id: 'f-1', title: 'Pipeline', current_wave: 2, total_waves: 3, status: 'running' },
        { id: 'f-2', title: 'Cancelled Run', current_wave: 2, total_waves: 2, status: 'cancelled' }
      ]
    });
    if (url === '/api/v1/flows/f-1') return makeResp(200, flowF1);
    if (url === '/api/v1/flows/f-2') return makeResp(200, flowF2);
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

  // Verify 2-zone Flow DAG separates done (left) and queued (right).
  assert(getEl('dag-done-row').innerHTML.includes('Plan'), 'done node in left zone');
  assert(!getEl('dag-done-row').innerHTML.includes('Build'), 'pending node excluded from left zone');
  assert(getEl('dag-active-waves').innerHTML.includes('Build'), 'pending node in right zone');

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
  changeHandlers.forEach(fn => fn({ target: { id: 'project-filter', value: 'ALP', dataset: {} } }));
  await flush(6);
  const sbFiltered = getEl('sidebar-sections').innerHTML;
  assert(calls.filter(c => c.kind === 'fetch' && c.url.startsWith('/api/v1/sessions?')).length === searchFetchesBeforeFilter, 'project filter without search/archive keeps local buckets');
  assert(sbFiltered.includes('NEEDS ATTENTION'), 'NEEDS ATTENTION bucket preserved under project filter');
  assert(sbFiltered.includes('RECENT'), 'RECENT bucket preserved under project filter');
  assert(!sbFiltered.includes('<span>RESULTS</span>'), 'RESULTS flat mode not used under plain project filter');
  assert(!sbFiltered.includes('Scratch notes'), 'GN session filtered out under ALP project filter');

  // Reset filter to ALL, open Ctrl+K Quick Palette, check archive checkbox & type query.
  changeHandlers.forEach(fn => fn({ target: { id: 'project-filter', value: 'ALL', dataset: {} } }));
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
  assert(calls.some(c => c.kind === 'fetch' && c.url.includes('/api/v1/sessions?') && c.url.includes('include_archive=true') && c.url.includes('q=Memo')), 'palette queries /api/v1/sessions with include_archive=true and q=Memo');
  assert(getEl('palette-sessions').innerHTML.includes('Archived Memo'), 'palette populated with archived session');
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

  // Choose reviewer binding (idx=1 since sorted keys: implementer, reviewer).
  clickAction({ action: 'open-models' });
  await flush(6);
  clickAction({ action: 'apply-model', idx: '1' });
  await flush(4);
  assert(getEl('phone-meta-strip').classList.contains('show'), 'non-default draft model reveals phone-meta-strip');
  assert(getEl('phone-meta-chip').innerHTML.includes('model-b'), 'phone-meta-chip displays chosen model-b');

  // Materialize draft with non-default model and verify POST sends role_id: reviewer.
  getEl('chat-in').value = 'Hello reviewer';
  clickAction({ action: 'send-msg', delivery: 'send' });
  await flush(12);
  const firstCreate = calls.find(c => c.kind === 'fetch' && c.method === 'POST' && c.url === '/api/v1/sessions');
  assert(firstCreate, 'draft materialized on first send');
  assert(JSON.parse(firstCreate.body).role_id === 'reviewer', 'POST /api/v1/sessions sends chosen role_id');

  // Starting a fresh draft falls back to immutable defaultRoleModel (model-a), hiding phone-meta-strip.
  clickAction({ action: 'start-draft', projectId: '' });
  assert(!getEl('phone-meta-strip').classList.contains('show'), 'fresh draft resets to immutable defaultRoleModel and hides phone-meta-strip');

  // [P2-2] Materializing draft with attachments sets currentSessionId immediately so retry does not duplicate session.
  const createsBeforeAtt = calls.filter(c => c.kind === 'fetch' && c.method === 'POST' && c.url === '/api/v1/sessions').length;
  clickAction({ action: 'ev-quote', hash: 'a'.repeat(64), vp: 'desktop' });
  failNextMessagesPost = true;
  getEl('chat-in').value = 'Attach retry test';
  clickAction({ action: 'send-msg', delivery: 'send' });
  await flush(10);
  assert(calls.filter(c => c.kind === 'fetch' && c.method === 'POST' && c.url === '/api/v1/sessions').length === createsBeforeAtt + 1, 'session created once with attachment');
  clickAction({ action: 'send-msg', delivery: 'send' });
  await flush(12);
  assert(calls.filter(c => c.kind === 'fetch' && c.method === 'POST' && c.url === '/api/v1/sessions').length === createsBeforeAtt + 1, 'retry after failed message POST reuses created session without duplicate POST');

  // [P1-4] switchView('flow') calls /api/v1/flows, reaching cancelled/completed runs + infra_error/canceled/skipped states.
  clickView('flow');
  await flush(10);
  assert(calls.some(c => c.kind === 'fetch' && c.url === '/api/v1/flows'), 'switchView(flow) refreshes full flow list');
  assert(getEl('flow-run-select').innerHTML.includes('Cancelled Run'), 'cancelled flow run reachable in select dropdown');

  changeHandlers.forEach(fn => fn({ target: { id: 'flow-run-select', value: 'f-2', dataset: {} } }));
  await flush(10);
  const wavesHTML = getEl('dag-active-waves').innerHTML;
  assert(wavesHTML.includes('dag-node failed') && wavesHTML.includes('INFRA ERROR'), 'infra_error node styled as failed with INFRA ERROR label');
  assert(wavesHTML.includes('dag-node resolved') && wavesHTML.includes('CANCELED'), 'canceled node styled as resolved with CANCELED label');
  assert(getEl('rail-flow-dot').className.includes('red') && !getEl('rail-flow-dot').hidden, 'unresolved infra_error highlights rail-flow-dot red');

  // Inspect infra_error node -> Retry, Ack, Skip present.
  clickAction({ action: 'inspect-node', nodeId: 'n-infra' });
  const infraInsp = getEl('node-inspector').innerHTML;
  assert(infraInsp.includes('Retry') && infraInsp.includes('Ack') && infraInsp.includes('Skip'), 'infra_error inspector offers Retry/Ack/Skip');

  // Inspect canceled node -> Skip / Cancel omitted.
  clickAction({ action: 'inspect-node', nodeId: 'n-cancel' });
  assert(!getEl('node-inspector').innerHTML.includes('Skip / Cancel'), 'canceled node omits Skip / Cancel');

  // Inspect skipped (unresolved) node -> Skip / Cancel omitted, Ack offered.
  clickAction({ action: 'inspect-node', nodeId: 'n-skip' });
  const skipInsp = getEl('node-inspector').innerHTML;
  assert(!skipInsp.includes('Skip / Cancel') && skipInsp.includes('Ack'), 'unresolved skipped node omits Skip / Cancel and offers Ack');

  // Verify GFM Markdown rendering, XSS escaping, javascript: blocking, and file:// link conversion.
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

  // Verify Workspace File Browser & File Viewer (Markdown rendered + HTML sandboxed preview).
  clickView('chat');
  clickHandlers.forEach(fn => fn({ target: { closest: (sel) => sel === '.sess-row' ? { dataset: { sid: 's-ho' } } : null } }));
  await flush(10);
  clickAction({ action: 'toggle-files' });
  await flush(10);
  assert(!getEl('file-drawer').hidden, 'file drawer opened');
  assert(getEl('file-drawer').innerHTML.includes('README.md') && getEl('file-drawer').innerHTML.includes('mock.html'), 'file drawer lists directory entries');

  clickAction({ action: 'open-file', filePath: '/tmp/alpha/README.md' });
  await flush(10);
  assert(getEl('file-drawer').innerHTML.includes('<h1 class="md-h1">Doc Title</h1>'), 'markdown file rendered inside file viewer');
  assert(!getEl('file-drawer').innerHTML.includes('javascript:alert'), 'markdown file viewer blocks javascript links');

  clickAction({ action: 'open-file', filePath: '/tmp/alpha/mock.html' });
  await flush(10);
  assert(getEl('file-drawer').innerHTML.includes('sandbox="allow-scripts"') && getEl('file-drawer').innerHTML.includes('mode=preview'), 'HTML file renders inside sandboxed iframe preview');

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
