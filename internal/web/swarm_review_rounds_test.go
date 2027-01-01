package web

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSwarmReviewRoundsWebUI(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()
	tmpDir := t.TempDir()

	// 1. Syntax-check every embedded JS module plus app.js.
	jsFiles := append([]string{}, ScriptLoadOrder...)
	if _, serr := fs.Stat(staticFS, "app.js"); serr == nil {
		jsFiles = append(jsFiles, "app.js")
	}
	for _, rel := range jsFiles {
		raw, rerr := fs.ReadFile(staticFS, rel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", rel, rerr)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(rel))
		if merr := os.MkdirAll(filepath.Dir(dst), 0o700); merr != nil {
			t.Fatalf("mkdir for %s: %v", rel, merr)
		}
		if werr := os.WriteFile(dst, raw, 0o600); werr != nil {
			t.Fatalf("write %s: %v", rel, werr)
		}
		cmd := exec.Command(nodePath, "--check", dst)
		if out, cerr := cmd.CombinedOutput(); cerr != nil {
			t.Fatalf("node --check failed for %s: %v\n%s", rel, cerr, string(out))
		}
	}

	// 2. Helper/i18n suite against the embedded core.js.
	coreBytes, rerr := fs.ReadFile(staticFS, "js/core.js")
	if rerr != nil {
		t.Fatalf("read embedded js/core.js: %v", rerr)
	}
	corePath := filepath.Join(tmpDir, "core.js")
	if werr := os.WriteFile(corePath, coreBytes, 0o600); werr != nil {
		t.Fatalf("write core.js: %v", werr)
	}
	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const corePath = process.argv[2];
const ctx = {
  window: {},
  document: { getElementById: () => null, querySelectorAll: () => [], addEventListener: () => {} },
  navigator: { language: 'en-US', languages: ['en-US'] },
  localStorage: { getItem: () => null, setItem: () => {} }
};
vm.createContext(ctx);
vm.runInContext(fs.readFileSync(corePath, 'utf8'), ctx, { filename: corePath });
const AceLab = ctx.window.AceLab;
assert(AceLab, 'AceLab missing');

// 2a. en/ja i18n parity and required new keys.
const en = AceLab.I18N.en;
const ja = AceLab.I18N.ja;
for (const k of Object.keys(en)) {
  assert(Object.prototype.hasOwnProperty.call(ja, k), 'I18N.ja missing: ' + k);
  assert(typeof en[k] === 'string' && en[k].trim().length > 0, 'empty en i18n: ' + k);
  assert.notStrictEqual(en[k], k, 'raw key en: ' + k);
}
for (const k of Object.keys(ja)) {
  assert(Object.prototype.hasOwnProperty.call(en, k), 'I18N.en missing: ' + k);
  assert(typeof ja[k] === 'string' && ja[k].trim().length > 0, 'empty ja i18n: ' + k);
  assert.notStrictEqual(ja[k], k, 'raw key ja: ' + k);
}
const requiredKeys = [
  'settings.swarm_rounds.plan.label', 'settings.swarm_rounds.plan.desc',
  'settings.swarm_rounds.impl.label', 'settings.swarm_rounds.impl.desc',
  'settings.swarm_rounds.invalid', 'settings.swarm_rounds.saved_toast',
  'settings.swarm_rounds.save_error',
  'swarm_rounds.inherit', 'swarm_rounds.custom', 'swarm_rounds.source_global',
  'swarm_rounds.source_project', 'swarm_rounds.source_session',
  'swarm_rounds.effective_summary', 'swarm_rounds.source_summary',
  'swarm_rounds.readonly_side', 'swarm_rounds.updated_toast',
  'swarm_rounds.invalid_toast', 'swarm_rounds.save_error_toast',
  'projects.rounds.plan_label', 'projects.rounds.impl_label', 'projects.rounds.hint',
  'projects.rounds.save_btn', 'projects.rounds.saved_toast', 'projects.rounds.error_toast',
  'projects.rounds.badge_aria', 'projects.rounds.plan_badge', 'projects.rounds.impl_badge',
  'session.rounds_btn', 'session.rounds_btn_aria', 'session.rounds_title',
  'session.rounds_plan_label', 'session.rounds_impl_label'
];
for (const k of requiredKeys) {
  assert(Object.prototype.hasOwnProperty.call(en, k), 'missing en key ' + k);
  assert(Object.prototype.hasOwnProperty.call(ja, k), 'missing ja key ' + k);
  assert(typeof en[k] === 'string' && en[k].trim().length > 0, 'empty en translation: ' + k);
  assert(typeof ja[k] === 'string' && ja[k].trim().length > 0, 'empty ja translation: ' + k);
  assert.notStrictEqual(en[k], k, 'raw en key: ' + k);
  assert.notStrictEqual(ja[k], k, 'raw ja key: ' + k);
  assert.notStrictEqual(ja[k], en[k], 'ja translation must differ from en: ' + k);
}

// 2b. Defaults and clone/normalize preservation of explicit 0 and -1.
assert.strictEqual(AceLab.DEFAULT_USER_SETTINGS.plan_swarm_review_rounds, 1);
assert.strictEqual(AceLab.DEFAULT_USER_SETTINGS.impl_swarm_review_rounds, 2);
const cloned = AceLab.cloneSettings({ plan_swarm_review_rounds: 0, impl_swarm_review_rounds: -1 });
assert.strictEqual(cloned.plan_swarm_review_rounds, 0, 'cloneSettings preserves 0');
assert.strictEqual(cloned.impl_swarm_review_rounds, -1, 'cloneSettings preserves -1');
const norm = AceLab.normalizeUserSettings({ plan_swarm_review_rounds: 0, impl_swarm_review_rounds: -1 });
assert.strictEqual(norm.plan_swarm_review_rounds, 0, 'normalizeUserSettings preserves 0');
assert.strictEqual(norm.impl_swarm_review_rounds, -1, 'normalizeUserSettings preserves -1');
const normDefault = AceLab.normalizeUserSettings({});
assert.strictEqual(normDefault.plan_swarm_review_rounds, 1);
assert.strictEqual(normDefault.impl_swarm_review_rounds, 2);
assert.strictEqual(AceLab.normalizeUserSettings({ plan_swarm_review_rounds: 99, impl_swarm_review_rounds: -7 }).plan_swarm_review_rounds, 1);

// 2c. Validation + formatting (en/ja) + short badge.
assert.strictEqual(AceLab.isValidSwarmReviewRounds(-1), true);
assert.strictEqual(AceLab.isValidSwarmReviewRounds(0), true);
assert.strictEqual(AceLab.isValidSwarmReviewRounds(50), true);
assert.strictEqual(AceLab.isValidSwarmReviewRounds(51), false);
assert.strictEqual(AceLab.isValidSwarmReviewRounds(-2), false);
assert.strictEqual(AceLab.isValidSwarmReviewRounds(1.5), false);
assert.strictEqual(AceLab.isValidSwarmReviewRounds('2'), false);
AceLab.state.settings.ui_language = 'en';
assert.strictEqual(AceLab.formatSwarmReviewRounds(0), '0 (Skip)');
assert.strictEqual(AceLab.formatSwarmReviewRounds(-1), 'Unlimited (until 0 findings)');
assert.strictEqual(AceLab.formatSwarmReviewRounds(1), '1 round');
assert.strictEqual(AceLab.formatSwarmReviewRounds(4), '4 rounds');
AceLab.state.settings.ui_language = 'ja';
assert.strictEqual(AceLab.formatSwarmReviewRounds(0), '0回 (スキップ)');
assert.strictEqual(AceLab.formatSwarmReviewRounds(-1), '無制限 (指摘0まで)');
assert.strictEqual(AceLab.formatSwarmReviewRounds(3), '3回');
assert.strictEqual(AceLab.formatSwarmReviewRoundsShort(0), '0');
assert.strictEqual(AceLab.formatSwarmReviewRoundsShort(-1), '∞');
assert.strictEqual(AceLab.formatSwarmReviewRoundsShort(7), '7');

// 2d. Policy resolution precedence and review_swarm_enabled === false -> impl 0.
let pol = AceLab.resolveSwarmReviewPolicy({ plan_swarm_review_rounds: 1, impl_swarm_review_rounds: 2, review_swarm_enabled: false }, null, null);
assert.strictEqual(pol.plan_rounds, 1);
assert.strictEqual(pol.impl_rounds, 0, 'disabled review swarm forces impl 0');
assert.strictEqual(pol.planRounds, 1);
assert.strictEqual(pol.implRounds, 0);
pol = AceLab.resolveSwarmReviewPolicy(
  { plan_swarm_review_rounds: 1, impl_swarm_review_rounds: 2 },
  { plan_swarm_review_rounds: 4, impl_swarm_review_rounds: 3 },
  { plan_swarm_review_rounds: 0, impl_swarm_review_rounds: -1 }
);
assert.strictEqual(pol.plan_rounds, 0, 'session override wins for plan');
assert.strictEqual(pol.impl_rounds, -1, 'session override wins for impl');
assert.strictEqual(pol.plan_source, 'session');
assert.strictEqual(pol.impl_source, 'session');
pol = AceLab.resolveSwarmReviewPolicy(
  { plan_swarm_review_rounds: 1, impl_swarm_review_rounds: 2 },
  { plan_swarm_review_rounds: null, impl_swarm_review_rounds: 3 },
  { plan_swarm_review_rounds: null, impl_swarm_review_rounds: null }
);
assert.strictEqual(pol.plan_rounds, 1, 'null project override inherits global');
assert.strictEqual(pol.impl_rounds, 3, 'project override applies');
assert.strictEqual(pol.plan_source, 'global');
assert.strictEqual(pol.impl_source, 'project');

// 2e. renderSwarmReviewRoundsControlHTML: segmented radios, zero native <select>, custom input visibility.
AceLab.state.settings.ui_language = 'en';
const ctrlHTML = AceLab.renderSwarmReviewRoundsControlHTML({
  id: 'x-plan', allowInherit: true, inheritedValue: 2, value: 7, kind: 'plan',
  action: 'swarm-rounds-test-action',
  attrs: { 'data-settings-swarm-field': 'plan_swarm_review_rounds' },
  customInputId: 'x-plan-custom'
});
assert(!ctrlHTML.toLowerCase().includes('<select'), 'helper must never render a native <select>');
assert(!ctrlHTML.toLowerCase().includes('<option'), 'helper must never render native <option>');
assert(ctrlHTML.includes('role="radiogroup"'), 'helper must render a radiogroup container');
assert(ctrlHTML.includes('class="seg-group swarm-rounds-seg"'), 'helper must use the segmented group style');
assert(ctrlHTML.includes('data-swarm-rounds-control="1"'));
assert(ctrlHTML.includes('role="radio"'), 'helper must render radio buttons');
assert(ctrlHTML.includes('aria-checked="true"') && ctrlHTML.includes('aria-checked="false"'));
assert(ctrlHTML.includes('data-action="swarm-rounds-test-action"'), 'buttons must carry data-action');
assert(ctrlHTML.includes('data-settings-swarm-field="plan_swarm_review_rounds"'));
assert(ctrlHTML.includes('data-val=""') && ctrlHTML.includes('aria-label="Inherit (2 rounds)"'), 'inherit button label');
assert(ctrlHTML.includes('data-val="0"') && ctrlHTML.includes('aria-label="0 (Skip)"'));
assert(ctrlHTML.includes('data-val="-1"') && ctrlHTML.includes('aria-label="Unlimited (until 0 findings)"'));
assert(/class="seg-btn active" type="button" role="radio" aria-checked="true" data-action="swarm-rounds-test-action" data-val="custom"/.test(ctrlHTML), 'custom radio active for 7');
assert(ctrlHTML.includes('class="field-input swarm-rounds-custom"'));
assert(ctrlHTML.includes('min="0"') && ctrlHTML.includes('max="50"'));
assert(ctrlHTML.includes('value="7"'), 'custom input carries 4..50 value');
assert(!ctrlHTML.slice(ctrlHTML.indexOf('<input')).includes('hidden'), 'custom input shown for 4..50');
const presetHTML = AceLab.renderSwarmReviewRoundsControlHTML({ id: 'x-impl', value: 0, kind: 'impl', action: 'swarm-rounds-test-action' });
assert(/class="seg-btn active" type="button" role="radio" aria-checked="true" data-action="swarm-rounds-test-action" data-val="0"/.test(presetHTML), 'preset 0 active');
assert(!presetHTML.toLowerCase().includes('<select'), 'preset helper renders zero <select>');
const inheritedHTML = AceLab.renderSwarmReviewRoundsControlHTML({ id: 'x-impl', allowInherit: true, inheritedLabel: 'Global: 2 rounds', value: null, kind: 'impl', action: 'swarm-rounds-test-action' });
assert(inheritedHTML.includes('aria-label="Inherit (Global: 2 rounds)"'), 'inherit button carries inherited effective label');
assert(/class="seg-btn active" type="button" role="radio" aria-checked="true"[^>]*data-val=""/.test(inheritedHTML), 'inherit active when value null');
assert(inheritedHTML.slice(inheritedHTML.indexOf('<input')).includes('hidden'), 'custom input hidden unless custom active');
const jaHTML = (() => { AceLab.state.settings.ui_language = 'ja'; const h = AceLab.renderSwarmReviewRoundsControlHTML({ id: 'x-ja', allowInherit: true, inheritedValue: 1, value: 1, kind: 'plan', action: 'a' }); AceLab.state.settings.ui_language = 'en'; return h; })();
assert(jaHTML.includes('>継承</button>') && jaHTML.includes('>カスタム</button>'), 'ja labels rendered');
assert(jaHTML.includes('aria-label="無制限 (指摘0まで)"'), 'ja unlimited label');
assert(!jaHTML.toLowerCase().includes('<select'), 'ja helper renders zero <select>');

// 2f. Selecting Custom on an empty input must never pre-fill a value: a pre-filled value would
// swallow the matching keystroke and no 'change' event would fire to save the selection.
assert(ctrlHTML.includes('placeholder="4-50"'), 'custom input carries a range placeholder');
const segRadios = [
  { dataset: { val: '4' }, classList: { toggle() {} }, setAttribute() {} },
  { dataset: { val: 'custom' } }
];
const segGroup = { id: 'seg-custom-test', querySelectorAll: () => segRadios };
const fakeCustom = { value: '', hidden: true, focused: false, focus() { this.focused = true; }, removeAttribute() {}, setAttribute() {} };
segRadios[1].closest = () => segGroup;
segRadios[0].closest = () => segGroup;
const prevGetElementById = ctx.document.getElementById;
ctx.document.getElementById = (id) => (id === 'seg-custom-test-custom' ? fakeCustom : null);
AceLab.applySwarmReviewRoundsSegSelection(segRadios[1]);
assert.strictEqual(fakeCustom.value, '', 'selecting custom must leave an empty input value');
assert.strictEqual(fakeCustom.hidden, false, 'selecting custom reveals the custom input');
assert.strictEqual(fakeCustom.focused, true, 'selecting custom focuses the custom input');
AceLab.applySwarmReviewRoundsSegSelection(segRadios[0]);
assert.strictEqual(fakeCustom.hidden, true, 'selecting a preset hides the custom input');
ctx.document.getElementById = prevGetElementById;
console.log('swarm review rounds helper/i18n checks passed');
`
	harnessPath := filepath.Join(tmpDir, "swarm_review_rounds_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write harness: %v", err)
	}
	cmd := exec.Command(nodePath, harnessPath, corePath)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("swarm review rounds helper harness failed: %v\n%s", cerr, string(out))
	}

	// 3. Rendered UI hooks across views and assets.
	mustContain := func(rel string, needles ...string) {
		raw, rerr := fs.ReadFile(staticFS, rel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", rel, rerr)
		}
		content := string(raw)
		for _, n := range needles {
			if !strings.Contains(content, n) {
				t.Fatalf("%s missing expected UI hook %q", rel, n)
			}
		}
	}
	mustContain("js/view_settings.js",
		"renderGlobalSwarmRoundsRow(",
		"'plan_swarm_review_rounds'",
		"'impl_swarm_review_rounds'",
		"data-settings-swarm-field",
		"data-swarm-review-row",
		"settings.swarm_rounds.saved_toast",
		"Stops early when 0 actionable findings remain",
	)
	mustContain("js/modals.js",
		"data-project-add-rounds",
		"data-project-add-rounds-custom",
		"data-project-edit-rounds",
		"data-project-edit-rounds-custom",
		"data-action=\"save-project-rounds\"",
		"payload.plan_swarm_review_rounds",
		"payload.impl_swarm_review_rounds",
		"plan_swarm_review_rounds: planRes.value",
		"impl_swarm_review_rounds: implRes.value",
		"proj-rounds-pill",
		"projects.rounds.plan_badge",
		"projects.rounds.impl_badge",
		"default_linked_project_ids",
	)
	mustContain("js/menus.js",
		"data-session-rounds-field",
		"data-session-rounds-custom",
		"data-action=\"open-session-rounds\"",
		"data-action=\"ctx-session-rounds\"",
		"openSessionRoundsPopover",
		"buildSessionRoundsPopoverHTML",
		"resolveSwarmReviewPolicy",
		"isSideSessionObj",
		"/api/v1/sessions/",
		"swarm_rounds.updated_toast",
	)
	mustContain("js/view_chat.js",
		"session-rounds-btn",
		"session-rounds-badge",
		"draftPlanSwarmReviewRounds",
		"draftImplSwarmReviewRounds",
		"basePayload.plan_swarm_review_rounds",
		"basePayload.impl_swarm_review_rounds",
	)
	mustContain("index.html",
		"id=\"session-rounds-btn\"",
		"data-action=\"open-session-rounds\"",
		"data-i18n-aria=\"session.rounds_btn_aria\"",
	)
	mustContain("app.css",
		".swarm-rounds-seg",
		".swarm-rounds-custom",
		".proj-rounds-pill",
		".swarm-rounds-pop",
		"var(--ef-bg1)",
	)
}
