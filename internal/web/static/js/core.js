'use strict';

(() => {
  /** @type {AceLabTypes.AceLabNamespace} */
  const AceLab = (window.AceLab = window.AceLab || /** @type {any} */ ({}));

  const VALID_TONES = new Set([
    'aqua', 'yellow', 'blue', 'orange', 'green', 'purple', 'red', 'neutral'
  ]);
  const MRU_STORAGE_KEY = 'ace_lab_project_mru_v1';
  const HIDE_FLOW_SESSIONS_KEY = 'ace_lab_hide_flow_sessions_v1';
  const INSPECTOR_DOCK_KEY = 'ace_lab_inspector_dock_v1';
  const UI_PREFS_STORAGE_KEY = 'ace_lab_ui_prefs_v1';
  const PROJECT_FILTER_STORAGE_KEY = 'ace_lab_project_filter_v1';
  const LAST_CHAT_TARGET_KEY = 'ace_lab_last_chat_target_v1';
  const SCROLL_STATE_KEY = 'ace_lab_scroll_state_v1';
  const MAX_SCROLL_ENTRIES = 32;
  const SESSION_INPUTS_KEY = 'ace_lab_session_inputs_v1';
  const SESSION_INPUT_TOMBSTONES_KEY = 'ace_lab_session_input_tombstones_v1';
  const NEW_DRAFTS_KEY = 'ace_lab_new_drafts_v1';
  const PROMPT_DRAFT_TOMBSTONES_KEY = 'ace_lab_prompt_draft_tombstones_v1';
  const MAX_SESSION_INPUTS = 100;
  const MAX_NEW_DRAFTS = 50;
  const MAX_DEQUEUED_QUEUE_IDS = 200;
  const MAX_REVIEW_PINS = 50;
  const MAX_BATCH_STEER_BYTES = 256 * 1024;
  const PROBE_COUNTDOWN_MS = 2500;
  const MAX_WS_BACKOFF_MS = 10000;
  const TERMINAL_LIVE_PHASES = new Set(['done', 'completed', 'error', 'errored', 'stopped', 'cancelled', 'canceled']);

  const VALID_THEMES = new Set([
    'everforest-dark', 'everforest-light', 'catppuccin-mocha', 'tokyo-night', 'gruvbox-dark', 'system'
  ]);
  const THEME_COLOR_META = {
    'everforest-dark': '#232a2e',
    'everforest-light': '#fdf6e3',
    'catppuccin-mocha': '#1e1e2e',
    'tokyo-night': '#1a1b26',
    'gruvbox-dark': '#282828'
  };
  const VALID_UI_LANGUAGES = new Set(['auto', 'en', 'ja']);
  const VALID_AGENT_LANGUAGES = new Set(['default', 'en', 'ja']);
  const VALID_DEFAULT_MODES = new Set(['act', 'ask_plan']);
  const VALID_SEND_KEYS = new Set(['enter', 'ctrl_enter']);
  const VALID_THINKING_DISPLAYS = new Set(['collapse_on_reply', 'always_expanded', 'always_collapsed']);
  const VALID_FONT_SCALES = new Set(['compact', 'default', 'comfortable']);
  const VALID_NOTIFY_LEVELS = new Set(['all', 'attention', 'critical']);
  const VALID_NOTIFY_DETAILS = new Set(['full', 'summary', 'minimal']);
  const VALID_FEATURE_SLOTS = new Set([
    'chat', 'flow_agent', 'architect',
    'review', 'swarm_lens', 'swarm_anchor', 'visual_inspect', 'flow_selector',
    'handoff', 'adjudicator', 'reflect', 'side_session', 'auto_title'
  ]);
  const MAX_FEATURE_FALLBACKS = 2;
  const MAX_USER_WARM_WORKERS = 16;
  const MAX_USER_LIGHT_CONCURRENCY = 16;
  const MAX_USER_HEAVY_CONCURRENCY = 4;
  const MAX_USER_FLOW_SESSION_RETENTION_HOURS = 2160;
  const MAX_USER_FLOW_NODE_RETENTION_HOURS = 2160;
  const MAX_USER_FLOW_NODE_AUTO_DISMISS_HOURS = 720;
  const MAX_USER_SESSION_AUTO_ARCHIVE_HOURS = 8760;
  const MAX_USER_ARCHIVED_SESSION_RETENTION_HOURS = 8760;
  const MAX_USER_SWARM_RETENTION_HOURS = 2160;
  const MAX_USER_SWARM_MAX_RETAINED_RUNS = 500;
  const MAX_USER_BLOB_GC_GRACE_HOURS = 2160;
  const MAX_USER_CHECKPOINT_RETENTION_HOURS = 2160;
  const MAX_USER_CACHE_RETENTION_HOURS = 2160;
  const MIN_USER_PRUNE_IDLE_EPOCHS = 10;
  const MAX_USER_PRUNE_IDLE_EPOCHS = 1000;
  const DEFAULT_AUTO_TITLE_INTERVAL = 2;
  const MAX_USER_AUTO_TITLE_INTERVAL = 50;
  const SWARM_REVIEW_ROUNDS_UNLIMITED = -1;
  const DEFAULT_PLAN_SWARM_REVIEW_ROUNDS = 1;
  const DEFAULT_IMPL_SWARM_REVIEW_ROUNDS = 2;
  const MAX_SWARM_REVIEW_ROUNDS = 50;
  const SWARM_REVIEW_ROUND_CUSTOM_MIN = 4;
  const SWARM_REVIEW_ROUND_PRESETS = [0, 1, 2, 3, SWARM_REVIEW_ROUNDS_UNLIMITED];

  function normalizeConcurrencyInt(val, maxVal) {
    if (typeof val !== 'number' || !Number.isInteger(val)) return 0;
    if (val < 0 || val > maxVal) return 0;
    return val;
  }

  function normalizePruneIdleEpochs(val) {
    if (typeof val !== 'number' || !Number.isInteger(val)) return 0;
    if (val === 0) return 0;
    if (val < MIN_USER_PRUNE_IDLE_EPOCHS || val > MAX_USER_PRUNE_IDLE_EPOCHS) return 0;
    return val;
  }

  function normalizeAutoTitleInterval(val) {
    if (typeof val !== 'number' || !Number.isInteger(val)) return DEFAULT_AUTO_TITLE_INTERVAL;
    if (val < 0 || val > MAX_USER_AUTO_TITLE_INTERVAL) return DEFAULT_AUTO_TITLE_INTERVAL;
    return val;
  }

  function isValidSwarmReviewRounds(v) {
    if (typeof v !== 'number' || !Number.isInteger(v)) return false;
    return v === SWARM_REVIEW_ROUNDS_UNLIMITED || (v >= 0 && v <= MAX_SWARM_REVIEW_ROUNDS);
  }

  function coerceSwarmReviewRounds(v) {
    if (typeof v === 'string' && v.trim() !== '') {
      const n = Number(v);
      if (isValidSwarmReviewRounds(n)) return n;
      return null;
    }
    return isValidSwarmReviewRounds(v) ? v : null;
  }

  function normalizeSwarmReviewRounds(val, fallback) {
    const n = coerceSwarmReviewRounds(val);
    return n === null ? fallback : n;
  }

  function formatSwarmReviewRounds(v) {
    const n = coerceSwarmReviewRounds(v);
    if (n === null) return String(v === undefined || v === null ? '' : v);
    const loc = resolveEffectiveLocale(state.settings && state.settings.ui_language);
    if (n === 0) return loc === 'ja' ? '0回 (スキップ)' : '0 (Skip)';
    if (n === SWARM_REVIEW_ROUNDS_UNLIMITED) {
      return loc === 'ja' ? '無制限 (指摘0まで)' : 'Unlimited (until 0 findings)';
    }
    if (loc === 'ja') return `${n}回`;
    return `${n} ${n === 1 ? 'round' : 'rounds'}`;
  }

  function formatSwarmReviewRoundsShort(v) {
    const n = coerceSwarmReviewRounds(v);
    if (n === null) return '—';
    if (n === 0) return '0';
    if (n === SWARM_REVIEW_ROUNDS_UNLIMITED) return '∞';
    return String(n);
  }

  function resolveSwarmReviewPolicy(settings, project, session) {
    const g = settings && typeof settings === 'object' ? settings : {};
    let plan = isValidSwarmReviewRounds(g.plan_swarm_review_rounds)
      ? g.plan_swarm_review_rounds
      : DEFAULT_PLAN_SWARM_REVIEW_ROUNDS;
    let impl = isValidSwarmReviewRounds(g.impl_swarm_review_rounds)
      ? g.impl_swarm_review_rounds
      : DEFAULT_IMPL_SWARM_REVIEW_ROUNDS;
    if (g.review_swarm_enabled === false) impl = 0;
    let planSource = 'global';
    let implSource = 'global';
    const proj = project && typeof project === 'object' ? project : null;
    if (proj) {
      const pp = coerceSwarmReviewRounds(proj.plan_swarm_review_rounds);
      if (pp !== null) { plan = pp; planSource = 'project'; }
      const pi = coerceSwarmReviewRounds(proj.impl_swarm_review_rounds);
      if (pi !== null) { impl = pi; implSource = 'project'; }
    }
    const sess = session && typeof session === 'object' ? session : null;
    if (sess) {
      const sp = coerceSwarmReviewRounds(sess.plan_swarm_review_rounds);
      if (sp !== null) { plan = sp; planSource = 'session'; }
      const si = coerceSwarmReviewRounds(sess.impl_swarm_review_rounds);
      if (si !== null) { impl = si; implSource = 'session'; }
    }
    return {
      plan_rounds: plan,
      impl_rounds: impl,
      planRounds: plan,
      implRounds: impl,
      plan_source: planSource,
      impl_source: implSource,
      planSource,
      implSource
    };
  }

  function renderSwarmReviewRoundsControlHTML(opts) {
    const o = opts && typeof opts === 'object' ? opts : {};
    const loc = resolveEffectiveLocale(state.settings && state.settings.ui_language);
    const allowInherit = Boolean(o.allowInherit || o.inherit || o.allow_inherit);
    const current = coerceSwarmReviewRounds(o.value);
    const customActive = current !== null && current >= SWARM_REVIEW_ROUND_CUSTOM_MIN && current <= MAX_SWARM_REVIEW_ROUNDS;
    const inheritedRaw = o.inheritedValue !== undefined ? o.inheritedValue : o.inheritValue;
    const inheritedNum = coerceSwarmReviewRounds(inheritedRaw);
    let inheritedLabel = o.inheritedLabel !== undefined ? o.inheritedLabel : o.inheritLabel;
    if ((inheritedLabel === undefined || inheritedLabel === null || inheritedLabel === '') && inheritedNum !== null) {
      inheritedLabel = formatSwarmReviewRounds(inheritedNum);
    }
    const inheritWord = loc === 'ja' ? '継承' : 'Inherit';
    const customWord = loc === 'ja' ? 'カスタム' : 'Custom';
    const controlId = o.id ? String(o.id) : '';
    const action = String(o.action || 'swarm-rounds-set');
    const extraAttrs = Object.assign({}, o.attrs && typeof o.attrs === 'object' ? o.attrs : {}, o.dataAttrs && typeof o.dataAttrs === 'object' ? o.dataAttrs : {});
    const extraAttrPairs = [];
    for (const key of Object.keys(extraAttrs)) {
      const val = extraAttrs[key];
      if (val === undefined || val === null || val === false) continue;
      extraAttrPairs.push(`${esc(key)}="${esc(val === true ? '1' : val)}"`);
    }

    const groupClass = ['seg-group', 'swarm-rounds-seg'];
    if (o.className) groupClass.push(String(o.className));
    const groupAttrs = [];
    groupAttrs.push(`class="${esc(groupClass.join(' '))}"`);
    groupAttrs.push('role="radiogroup"');
    if (controlId) groupAttrs.push(`id="${esc(controlId)}"`);
    if (o.ariaLabel) groupAttrs.push(`aria-label="${esc(o.ariaLabel)}"`);
    groupAttrs.push('data-swarm-rounds-control="1"');
    if (o.scope) groupAttrs.push(`data-scope="${esc(o.scope)}"`);
    if (o.kind) groupAttrs.push(`data-round-kind="${esc(o.kind)}"`);
    if (o.field) groupAttrs.push(`data-field="${esc(o.field)}"`);
    for (const pair of extraAttrPairs) groupAttrs.push(pair);

    const renderButton = (val, label, ariaLabel, active) => {
      const btnAttrs = [];
      btnAttrs.push(`class="seg-btn${active ? ' active' : ''}"`);
      btnAttrs.push('type="button"');
      btnAttrs.push('role="radio"');
      btnAttrs.push(`aria-checked="${active ? 'true' : 'false'}"`);
      btnAttrs.push(`data-action="${esc(action)}"`);
      btnAttrs.push(`data-val="${esc(val)}"`);
      if (ariaLabel) {
        btnAttrs.push(`aria-label="${esc(ariaLabel)}"`);
        btnAttrs.push(`title="${esc(ariaLabel)}"`);
      }
      if (controlId) btnAttrs.push(`data-rounds-control="${esc(controlId)}"`);
      if (o.disabled) btnAttrs.push('disabled');
      for (const pair of extraAttrPairs) btnAttrs.push(pair);
      return `<button ${btnAttrs.join(' ')}>${esc(label)}</button>`;
    };

    const buttons = [];
    if (allowInherit) {
      const inheritTitle = inheritedLabel ? `${inheritWord} (${inheritedLabel})` : inheritWord;
      buttons.push(renderButton('', inheritWord, inheritTitle, current === null));
    }
    for (const preset of SWARM_REVIEW_ROUND_PRESETS) {
      buttons.push(renderButton(String(preset), formatSwarmReviewRoundsShort(preset), formatSwarmReviewRounds(preset), current === preset));
    }
    buttons.push(renderButton('custom', customWord, customWord, customActive));

    const groupHTML = `<div ${groupAttrs.join(' ')}>${buttons.join('')}</div>`;
    const customVal = customActive ? String(current) : '';
    const inputClass = ['field-input', 'swarm-rounds-custom'];
    if (o.customInputClass) inputClass.push(String(o.customInputClass));
    const inputAttrs = [];
    inputAttrs.push('type="number"');
    inputAttrs.push(`class="${esc(inputClass.join(' '))}"`);
    if (o.customInputId) inputAttrs.push(`id="${esc(o.customInputId)}"`);
    if (controlId) inputAttrs.push(`data-rounds-custom-for="${esc(controlId)}"`);
    inputAttrs.push('min="0"');
    inputAttrs.push(`max="${MAX_SWARM_REVIEW_ROUNDS}"`);
    inputAttrs.push(`placeholder="${SWARM_REVIEW_ROUND_CUSTOM_MIN}-${MAX_SWARM_REVIEW_ROUNDS}"`);
    inputAttrs.push('step="1"');
    inputAttrs.push('inputmode="numeric"');
    inputAttrs.push(`value="${esc(customVal)}"`);
    if (o.ariaLabel) inputAttrs.push(`aria-label="${esc(o.ariaLabel)}"`);
    if (o.disabled) inputAttrs.push('disabled');
    if (o.customAttrs && typeof o.customAttrs === 'object') {
      for (const key of Object.keys(o.customAttrs)) {
        const val = o.customAttrs[key];
        if (val === undefined || val === null || val === false) continue;
        inputAttrs.push(`${esc(key)}="${esc(val === true ? '1' : val)}"`);
      }
    }
    if (!customActive) inputAttrs.push('hidden');
    return `${groupHTML}<input ${inputAttrs.join(' ')} />`;
  }

  function applySwarmReviewRoundsSegSelection(btn) {
    if (!btn || typeof btn.closest !== 'function') return null;
    const group = btn.closest('[data-swarm-rounds-control]');
    if (!group) return null;
    const radios = typeof group.querySelectorAll === 'function'
      ? Array.from(group.querySelectorAll('[role="radio"]'))
      : [];
    for (const radio of radios) {
      const active = radio === btn;
      if (radio.classList && typeof radio.classList.toggle === 'function') radio.classList.toggle('active', active);
      if (typeof radio.setAttribute === 'function') radio.setAttribute('aria-checked', active ? 'true' : 'false');
    }
    const controlId = String(group.id || '');
    const customInput = controlId && typeof document !== 'undefined' && document && typeof document.getElementById === 'function'
      ? document.getElementById(`${controlId}-custom`)
      : null;
    const isCustom = String(btn.dataset && btn.dataset.val !== undefined ? btn.dataset.val : '') === 'custom';
    if (customInput) {
      if (isCustom) {
        customInput.hidden = false;
        if (typeof customInput.removeAttribute === 'function') customInput.removeAttribute('hidden');
        // Never pre-fill the custom input: a pre-filled value would make typing that same value
        // a no-op, so no `change` event would fire and the selection would never save. Leave the
        // value empty (placeholder hints the range) and focus it so the user types and commits.
        if (typeof customInput.focus === 'function') customInput.focus();
      } else {
        customInput.hidden = true;
        if (typeof customInput.setAttribute === 'function') customInput.setAttribute('hidden', '');
      }
    }
    return group;
  }

  const DEFAULT_USER_SETTINGS = {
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
    notify_level: 'all',
    notify_detail: 'full',
    max_warm_workers: 0,
    light_concurrency: 0,
    heavy_concurrency: 0,
    flow_session_retention_hours: 0,
    flow_node_retention_hours: 0,
    flow_node_auto_dismiss_hours: 0,
    session_auto_archive_hours: 0,
    archived_session_retention_hours: 0,
    swarm_retention_hours: 0,
    swarm_max_retained_runs: 0,
    blob_gc_grace_hours: 0,
    checkpoint_retention_hours: 0,
    cache_retention_hours: 0,
    auto_adjudicate: true,
    full_auto_consolidate: false,
    auto_macro_synthesis: true,
    prune_idle_epochs: 0,
    review_swarm_enabled: true,
    plan_swarm_review_rounds: DEFAULT_PLAN_SWARM_REVIEW_ROUNDS,
    impl_swarm_review_rounds: DEFAULT_IMPL_SWARM_REVIEW_ROUNDS,
    auto_title_interval: DEFAULT_AUTO_TITLE_INTERVAL,
    feature_models: {},
    plugin_enabled: {}
  };

  function cloneSettings(raw) {
    const src = raw && typeof raw === 'object' ? raw : DEFAULT_USER_SETTINGS;
    const out = {
      theme: src.theme !== undefined ? src.theme : DEFAULT_USER_SETTINGS.theme,
      ui_language: src.ui_language !== undefined ? src.ui_language : DEFAULT_USER_SETTINGS.ui_language,
      agent_language: src.agent_language !== undefined ? src.agent_language : DEFAULT_USER_SETTINGS.agent_language,
      default_mode: src.default_mode !== undefined ? src.default_mode : DEFAULT_USER_SETTINGS.default_mode,
      default_unattended: typeof src.default_unattended === 'boolean' ? src.default_unattended : DEFAULT_USER_SETTINGS.default_unattended,
      send_key: src.send_key !== undefined ? src.send_key : DEFAULT_USER_SETTINGS.send_key,
      thinking_display: src.thinking_display !== undefined ? src.thinking_display : DEFAULT_USER_SETTINGS.thinking_display,
      font_scale: src.font_scale !== undefined ? src.font_scale : DEFAULT_USER_SETTINGS.font_scale,
      code_wrap: typeof src.code_wrap === 'boolean' ? src.code_wrap : DEFAULT_USER_SETTINGS.code_wrap,
      hide_flow_sessions: typeof src.hide_flow_sessions === 'boolean' ? src.hide_flow_sessions : DEFAULT_USER_SETTINGS.hide_flow_sessions,
      notify_browser: typeof src.notify_browser === 'boolean' ? src.notify_browser : DEFAULT_USER_SETTINGS.notify_browser,
      notify_sound: typeof src.notify_sound === 'boolean' ? src.notify_sound : DEFAULT_USER_SETTINGS.notify_sound,
      notify_level: src.notify_level !== undefined ? src.notify_level : DEFAULT_USER_SETTINGS.notify_level,
      notify_detail: src.notify_detail !== undefined ? src.notify_detail : DEFAULT_USER_SETTINGS.notify_detail,
      max_warm_workers: typeof src.max_warm_workers === 'number' && Number.isInteger(src.max_warm_workers)
        ? src.max_warm_workers
        : DEFAULT_USER_SETTINGS.max_warm_workers,
      light_concurrency: typeof src.light_concurrency === 'number' && Number.isInteger(src.light_concurrency)
        ? src.light_concurrency
        : DEFAULT_USER_SETTINGS.light_concurrency,
      heavy_concurrency: typeof src.heavy_concurrency === 'number' && Number.isInteger(src.heavy_concurrency)
        ? src.heavy_concurrency
        : DEFAULT_USER_SETTINGS.heavy_concurrency,
      flow_session_retention_hours: typeof src.flow_session_retention_hours === 'number' && Number.isInteger(src.flow_session_retention_hours)
        ? src.flow_session_retention_hours
        : DEFAULT_USER_SETTINGS.flow_session_retention_hours,
      flow_node_retention_hours: typeof src.flow_node_retention_hours === 'number' && Number.isInteger(src.flow_node_retention_hours)
        ? src.flow_node_retention_hours
        : DEFAULT_USER_SETTINGS.flow_node_retention_hours,
      flow_node_auto_dismiss_hours: typeof src.flow_node_auto_dismiss_hours === 'number' && Number.isInteger(src.flow_node_auto_dismiss_hours)
        ? src.flow_node_auto_dismiss_hours
        : DEFAULT_USER_SETTINGS.flow_node_auto_dismiss_hours,
      session_auto_archive_hours: typeof src.session_auto_archive_hours === 'number' && Number.isInteger(src.session_auto_archive_hours)
        ? src.session_auto_archive_hours
        : DEFAULT_USER_SETTINGS.session_auto_archive_hours,
      archived_session_retention_hours: typeof src.archived_session_retention_hours === 'number' && Number.isInteger(src.archived_session_retention_hours)
        ? src.archived_session_retention_hours
        : DEFAULT_USER_SETTINGS.archived_session_retention_hours,
      swarm_retention_hours: typeof src.swarm_retention_hours === 'number' && Number.isInteger(src.swarm_retention_hours)
        ? src.swarm_retention_hours
        : DEFAULT_USER_SETTINGS.swarm_retention_hours,
      swarm_max_retained_runs: typeof src.swarm_max_retained_runs === 'number' && Number.isInteger(src.swarm_max_retained_runs)
        ? src.swarm_max_retained_runs
        : DEFAULT_USER_SETTINGS.swarm_max_retained_runs,
      blob_gc_grace_hours: typeof src.blob_gc_grace_hours === 'number' && Number.isInteger(src.blob_gc_grace_hours)
        ? src.blob_gc_grace_hours
        : DEFAULT_USER_SETTINGS.blob_gc_grace_hours,
      checkpoint_retention_hours: typeof src.checkpoint_retention_hours === 'number' && Number.isInteger(src.checkpoint_retention_hours)
        ? src.checkpoint_retention_hours
        : DEFAULT_USER_SETTINGS.checkpoint_retention_hours,
      cache_retention_hours: typeof src.cache_retention_hours === 'number' && Number.isInteger(src.cache_retention_hours)
        ? src.cache_retention_hours
        : DEFAULT_USER_SETTINGS.cache_retention_hours,
      auto_adjudicate: typeof src.auto_adjudicate === 'boolean' ? src.auto_adjudicate : DEFAULT_USER_SETTINGS.auto_adjudicate,
      full_auto_consolidate: typeof src.full_auto_consolidate === 'boolean' ? src.full_auto_consolidate : DEFAULT_USER_SETTINGS.full_auto_consolidate,
      auto_macro_synthesis: typeof src.auto_macro_synthesis === 'boolean' ? src.auto_macro_synthesis : DEFAULT_USER_SETTINGS.auto_macro_synthesis,
      prune_idle_epochs: typeof src.prune_idle_epochs === 'number' && Number.isInteger(src.prune_idle_epochs)
        ? src.prune_idle_epochs
        : DEFAULT_USER_SETTINGS.prune_idle_epochs,
      review_swarm_enabled: typeof src.review_swarm_enabled === 'boolean'
        ? src.review_swarm_enabled
        : DEFAULT_USER_SETTINGS.review_swarm_enabled,
      plan_swarm_review_rounds: normalizeSwarmReviewRounds(src.plan_swarm_review_rounds, DEFAULT_USER_SETTINGS.plan_swarm_review_rounds),
      impl_swarm_review_rounds: normalizeSwarmReviewRounds(src.impl_swarm_review_rounds, DEFAULT_USER_SETTINGS.impl_swarm_review_rounds),
      auto_title_interval: typeof src.auto_title_interval === 'number' && Number.isInteger(src.auto_title_interval)
        ? src.auto_title_interval
        : DEFAULT_USER_SETTINGS.auto_title_interval,
      feature_models: {},
      plugin_enabled: {}
    };
    if (src.feature_models && typeof src.feature_models === 'object' && !Array.isArray(src.feature_models)) {
      for (const slot of Object.keys(src.feature_models)) {
        const ov = src.feature_models[slot];
        if (!ov || typeof ov !== 'object') continue;
        const noFallback = Boolean(ov.no_fallback);
        const fbs = [];
        if (!noFallback && Array.isArray(ov.fallbacks)) {
          for (const fb of ov.fallbacks) {
            if (!fb || typeof fb !== 'object') continue;
            const fbModel = String(fb.model || '');
            if (!fbModel.trim()) continue;
            fbs.push({
              engine: String(fb.engine || ''),
              model: fbModel,
              behavior_profile: String(fb.behavior_profile || ''),
              effort: String(fb.effort || '')
            });
            if (fbs.length >= MAX_FEATURE_FALLBACKS) break;
          }
        }
        const entry = {
          engine: String(ov.engine || ''),
          model: String(ov.model || ''),
          behavior_profile: String(ov.behavior_profile || ''),
          effort: String(ov.effort || '')
        };
        if (noFallback) entry.no_fallback = true;
        if (fbs.length > 0) entry.fallbacks = fbs;
        out.feature_models[slot] = entry;
      }
    }
    if (src.plugin_enabled && typeof src.plugin_enabled === 'object' && !Array.isArray(src.plugin_enabled)) {
      for (const rawId of Object.keys(src.plugin_enabled)) {
        const id = String(rawId).trim();
        if (!id) continue;
        out.plugin_enabled[id] = Boolean(src.plugin_enabled[rawId]);
      }
    }
    return out;
  }

  function normalizeUserSettings(raw) {
    const src = raw && typeof raw === 'object' ? raw : {};
    const theme = String(src.theme || '').trim();
    const uiLang = String(src.ui_language || '').trim();
    const agentLang = String(src.agent_language || '').trim();
    const defMode = String(src.default_mode || '').trim();
    const sendKey = String(src.send_key || '').trim();
    const thinkDisp = String(src.thinking_display || '').trim();
    const fontScale = String(src.font_scale || '').trim();
    const notifyLevel = String(src.notify_level || '').trim();
    const notifyDetail = String(src.notify_detail || '').trim();

    const out = {
      theme: VALID_THEMES.has(theme) ? theme : DEFAULT_USER_SETTINGS.theme,
      ui_language: VALID_UI_LANGUAGES.has(uiLang) ? uiLang : DEFAULT_USER_SETTINGS.ui_language,
      agent_language: VALID_AGENT_LANGUAGES.has(agentLang) ? agentLang : DEFAULT_USER_SETTINGS.agent_language,
      default_mode: VALID_DEFAULT_MODES.has(defMode) ? defMode : DEFAULT_USER_SETTINGS.default_mode,
      default_unattended: typeof src.default_unattended === 'boolean' ? src.default_unattended : DEFAULT_USER_SETTINGS.default_unattended,
      send_key: VALID_SEND_KEYS.has(sendKey) ? sendKey : DEFAULT_USER_SETTINGS.send_key,
      thinking_display: VALID_THINKING_DISPLAYS.has(thinkDisp) ? thinkDisp : DEFAULT_USER_SETTINGS.thinking_display,
      font_scale: VALID_FONT_SCALES.has(fontScale) ? fontScale : DEFAULT_USER_SETTINGS.font_scale,
      code_wrap: typeof src.code_wrap === 'boolean' ? src.code_wrap : DEFAULT_USER_SETTINGS.code_wrap,
      hide_flow_sessions: typeof src.hide_flow_sessions === 'boolean' ? src.hide_flow_sessions : DEFAULT_USER_SETTINGS.hide_flow_sessions,
      notify_browser: typeof src.notify_browser === 'boolean' ? src.notify_browser : DEFAULT_USER_SETTINGS.notify_browser,
      notify_sound: typeof src.notify_sound === 'boolean' ? src.notify_sound : DEFAULT_USER_SETTINGS.notify_sound,
      notify_level: VALID_NOTIFY_LEVELS.has(notifyLevel) ? notifyLevel : DEFAULT_USER_SETTINGS.notify_level,
      notify_detail: VALID_NOTIFY_DETAILS.has(notifyDetail) ? notifyDetail : DEFAULT_USER_SETTINGS.notify_detail,
      max_warm_workers: normalizeConcurrencyInt(src.max_warm_workers, MAX_USER_WARM_WORKERS),
      light_concurrency: normalizeConcurrencyInt(src.light_concurrency, MAX_USER_LIGHT_CONCURRENCY),
      heavy_concurrency: normalizeConcurrencyInt(src.heavy_concurrency, MAX_USER_HEAVY_CONCURRENCY),
      flow_session_retention_hours: normalizeConcurrencyInt(src.flow_session_retention_hours, MAX_USER_FLOW_SESSION_RETENTION_HOURS),
      flow_node_retention_hours: normalizeConcurrencyInt(src.flow_node_retention_hours, MAX_USER_FLOW_NODE_RETENTION_HOURS),
      flow_node_auto_dismiss_hours: normalizeConcurrencyInt(src.flow_node_auto_dismiss_hours, MAX_USER_FLOW_NODE_AUTO_DISMISS_HOURS),
      session_auto_archive_hours: normalizeConcurrencyInt(src.session_auto_archive_hours, MAX_USER_SESSION_AUTO_ARCHIVE_HOURS),
      archived_session_retention_hours: normalizeConcurrencyInt(src.archived_session_retention_hours, MAX_USER_ARCHIVED_SESSION_RETENTION_HOURS),
      swarm_retention_hours: normalizeConcurrencyInt(src.swarm_retention_hours, MAX_USER_SWARM_RETENTION_HOURS),
      swarm_max_retained_runs: normalizeConcurrencyInt(src.swarm_max_retained_runs, MAX_USER_SWARM_MAX_RETAINED_RUNS),
      blob_gc_grace_hours: normalizeConcurrencyInt(src.blob_gc_grace_hours, MAX_USER_BLOB_GC_GRACE_HOURS),
      checkpoint_retention_hours: normalizeConcurrencyInt(src.checkpoint_retention_hours, MAX_USER_CHECKPOINT_RETENTION_HOURS),
      cache_retention_hours: normalizeConcurrencyInt(src.cache_retention_hours, MAX_USER_CACHE_RETENTION_HOURS),
      auto_adjudicate: typeof src.auto_adjudicate === 'boolean' ? src.auto_adjudicate : DEFAULT_USER_SETTINGS.auto_adjudicate,
      full_auto_consolidate: typeof src.full_auto_consolidate === 'boolean' ? src.full_auto_consolidate : DEFAULT_USER_SETTINGS.full_auto_consolidate,
      auto_macro_synthesis: typeof src.auto_macro_synthesis === 'boolean' ? src.auto_macro_synthesis : DEFAULT_USER_SETTINGS.auto_macro_synthesis,
      prune_idle_epochs: normalizePruneIdleEpochs(src.prune_idle_epochs),
      review_swarm_enabled: typeof src.review_swarm_enabled === 'boolean'
        ? src.review_swarm_enabled
        : DEFAULT_USER_SETTINGS.review_swarm_enabled,
      plan_swarm_review_rounds: normalizeSwarmReviewRounds(src.plan_swarm_review_rounds, DEFAULT_USER_SETTINGS.plan_swarm_review_rounds),
      impl_swarm_review_rounds: normalizeSwarmReviewRounds(src.impl_swarm_review_rounds, DEFAULT_USER_SETTINGS.impl_swarm_review_rounds),
      auto_title_interval: normalizeAutoTitleInterval(src.auto_title_interval),
      feature_models: {},
      plugin_enabled: {}
    };

    if (src.feature_models && typeof src.feature_models === 'object' && !Array.isArray(src.feature_models)) {
      for (const slot of Object.keys(src.feature_models)) {
        if (!VALID_FEATURE_SLOTS.has(slot)) continue;
        const ov = src.feature_models[slot];
        if (!ov || typeof ov !== 'object') continue;
        const model = String(ov.model || '').trim();
        const effort = String(ov.effort || '').trim().toLowerCase();
        const noFallback = Boolean(ov.no_fallback);
        const fallbacks = [];
        if (!noFallback && Array.isArray(ov.fallbacks)) {
          for (const fb of ov.fallbacks) {
            if (!fb || typeof fb !== 'object') continue;
            const fbModel = String(fb.model || '').trim();
            if (!fbModel) continue;
            fallbacks.push({
              engine: String(fb.engine || '').trim(),
              model: fbModel,
              behavior_profile: String(fb.behavior_profile || '').trim(),
              effort: String(fb.effort || '').trim().toLowerCase()
            });
            if (fallbacks.length >= MAX_FEATURE_FALLBACKS) break;
          }
        }
        if (!model && !effort && !noFallback && fallbacks.length === 0) continue;
        const entry = {
          engine: model ? String(ov.engine || '').trim() : '',
          model,
          behavior_profile: model ? String(ov.behavior_profile || '').trim() : '',
          effort
        };
        if (noFallback) entry.no_fallback = true;
        if (fallbacks.length > 0) entry.fallbacks = fallbacks;
        out.feature_models[slot] = entry;
      }
    }
    if (src.plugin_enabled && typeof src.plugin_enabled === 'object' && !Array.isArray(src.plugin_enabled)) {
      for (const rawId of Object.keys(src.plugin_enabled)) {
        const id = String(rawId).trim();
        if (!id) continue;
        out.plugin_enabled[id] = Boolean(src.plugin_enabled[rawId]);
      }
    }
    return out;
  }

  const I18N = {
    en: {
      'nav.chat': 'Chat',
      'nav.flow': 'Flow',
      'nav.flow_dag': 'Flow DAG',
      'nav.swarm': 'Swarm',
      'nav.ops': 'Ops',
      'nav.operations': 'Operations',
      'nav.ops_models': 'Ops and Models',
      'nav.settings': 'Settings',
      'nav.settings_shortcut': 'Settings (Ctrl+,)',
      'nav.sessions': 'Sessions',
      'sidebar.new': 'New',
      'sidebar.new_session': 'New session',
      'sidebar.all_projects': 'All projects',
      'sidebar.general': 'General',
      'sidebar.search_placeholder': 'Search (Ctrl+K)…',
      'sidebar.search_aria': 'Search sessions',
      'sidebar.search_sessions_placeholder': 'Search sessions…',
      'sidebar.clear_search': 'Clear search',
      'sidebar.filter_project': 'Filter by project',
      'sidebar.toggle_flow_sessions': 'Toggle flow worker sessions',
      'sidebar.toggle_flow_sessions_title': 'Show or hide flow-created worker sessions',
      'sidebar.flow_toggle_hidden_count': 'Flow +{count}',
      'sidebar.flow_toggle_off': 'Flow off',
      'sidebar.flow_toggle_shown_count': 'Flow ({count})',
      'sidebar.flow_toggle_on': 'Flow on',
      'sidebar.needs_attention': 'NEEDS ATTENTION',
      'sidebar.active_now': 'ACTIVE NOW',
      'sidebar.recent': 'RECENT',
      'sidebar.drafts': 'DRAFTS',
      'sidebar.results': 'RESULTS',
      'sidebar.draft_badge': 'DRAFT',
      'sidebar.saved_draft': 'saved draft',
      'sidebar.draft_plan_short': 'Plan {rounds}',
      'sidebar.draft_impl_short': 'Impl {rounds}',
      'sidebar.draft_auto_off': 'Manual',
      'sidebar.draft_linked_projects': '+{count} linked',
      'sidebar.discard_draft': 'Discard draft',
      'sidebar.right_click_hint': 'Right-click items for menu',
      'sidebar.no_recent': 'No recent sessions.',
      'sidebar.no_matches': 'No matching sessions.',
      'sidebar.pinned': 'PINNED',
      'sidebar.pin_session': 'Pin session',
      'sidebar.unpin_session': 'Unpin session',
      'sidebar.draft_reply_badge': 'Draft',
      'sidebar.status.three_strike_locked': '3-strike locked',
      'sidebar.status.locked': 'locked',
      'session.pinned_toast': 'Session pinned',
      'session.unpinned_toast': 'Session unpinned',
      'session.rounds_btn': 'Swarm rounds',
      'session.rounds_btn_aria': 'Swarm review rounds',
      'session.rounds_title': 'SWARM REVIEW ROUNDS',
      'session.rounds_plan_label': 'Plan Swarm',
      'session.rounds_impl_label': 'Implementation Swarm',
      'chat.files': 'Files',
      'chat.workspace_files': 'Workspace files',
      'chat.ask': 'Ask',
      'chat.act': 'Act',
      'chat.send': 'Send',
      'chat.mode_toggle_aria': 'Toggle execution mode (Ask or Act)',
      'chat.input_placeholder': 'Type a message or paste an image…',
      'chat.input_placeholder_ctrl': 'Type a message (Ctrl+Enter to send)…',
      'chat.lock.three_strike_title': '3-STRIKE EDIT HARD LOCK',
      'chat.lock.blocked_title': 'SESSION LOCKED',
      'chat.lock.desc_with_summary': '{summary} (strikes: {strikes}). Provide guidance to unlock.',
      'chat.lock.desc_blocked_with_summary': '{summary} Provide guidance to unlock.',
      'chat.lock.desc_default': 'Editing is locked after consecutive gate failures (strikes: {strikes}). Provide guidance to unlock.',
      'chat.lock.desc_blocked_default': 'Session is locked. Provide guidance to unlock.',
      'chat.lock.input_placeholder': 'Guidance to unlock…',
      'chat.lock.input_aria': 'Unlock guidance',
      'chat.lock.unlock_btn': 'Unlock',
      'chat.lock.unlocking_btn': 'Unlocking…',
      'chat.lock.enter_guidance_toast': 'Enter guidance to unlock',
      'chat.lock.cleared_three_strike_toast': '3-Strike lock cleared',
      'chat.lock.cleared_toast': 'Session lock cleared',
      'chat.lock.err_busy': 'Cannot unlock while session is running.',
      'chat.lock.err_archived': 'Cannot unlock an archived session.',
      'chat.lock.err_not_blocked': 'Session is no longer locked.',
      'chat.jump_live': 'Jump to live output',
      'chat.trace_output_label': 'Intermediate output',
      'chat.trace_working': 'Working…',
      'chat.trace_hide': 'Collapse',
      'chat.trace_show': 'Expand',
      'chat.new_draft': 'New draft',
      'chat.select_session': 'Select or create a session',
      'chat.side_session': 'Side',
      'chat.side_session_aria': 'Side session',
      'chat.side_session_title': 'SIDE SESSION',
      'chat.side_session_readonly': 'READ-ONLY',
      'chat.side_session_empty': 'Ask about this session, its projects, flows, or swarms. Read-only — cannot edit files or run work.',
      'chat.side_session_no_session': 'Select or start a session to open its read-only side session.',
      'chat.side_session_placeholder': 'Ask about this session…',
      'chat.side_session_reset': 'Reset',
      'chat.side_session_quote_main': 'Copy to main composer',
      'chat.side_session_quoted_toast': 'Copied to main composer',
      'chat.side_session_close': 'Close side session',
      'session.copy_id': 'Copy session ID',
      'session.copied_id': 'Copied session ID',
      'session.compact': 'Compact context',
      'toast.compact_done': 'Context compacted',
      'toast.compact_already': 'Context already compacted',
      'composer.aria': 'Message input',
      'composer.attach': 'Attach file',
      'flow.new_flow': 'New Flow',
      'flow.create_flow': 'Create new Flow DAG',
      'flow.jump_now': 'Jump to NOW',
      'flow.no_runs': 'No flow runs',
      'flow.select_run': 'Select flow run',
      'flow.filter_aria': 'Filter flow tracks',
      'flow.filter_all': 'All',
      'flow.filter_active': 'Active',
      'flow.filter_failed': 'Failed',
      'flow.cancel_run': 'Cancel Run',
      'flow.quick_bar_aria': 'Quick launch flow',
      'flow.quick_project_aria': 'Select project for quick launch',
      'flow.quick_kind_aria': 'Node execution kind',
      'flow.quick_kind_agent': 'Agent',
      'flow.quick_kind_exec': 'Exec',
      'flow.quick_placeholder_agent': 'Launch a concurrent agent task…',
      'flow.quick_placeholder_exec': 'Run a standalone shell command in project…',
      'flow.quick_input_aria': 'Quick launch task or command',
      'flow.quick_run': 'Run',
      'flow.quick_run_aria': 'Launch quick flow',
      'flow.dock_right': 'Dock inspector right',
      'flow.dock_bottom': 'Dock inspector bottom',
      'flow.add_node': 'Add Node',
      'flow.follow_up_node': 'Follow-up Node',
      'flow.copied': 'Copied to clipboard',
      'flow.quick_empty': 'Enter a task or command first',
      'flow.quick_started': 'Flow started',
      'flow.inspector_title': 'NODE INSPECTOR',
      'flow.started': 'Started',
      'flow.duration': 'Duration',
      'flow.exit_code': 'Exit Code',
      'flow.strikes': 'Gate Strikes',
      'flow.order': 'Completed Order',
      'flow.branch': 'Branch',
      'flow.worktree': 'Worktree',
      'flow.upstream': 'Upstream',
      'flow.downstream': 'Downstream',
      'flow.prompt_command': 'Prompt / Command',
      'flow.error': 'Error',
      'flow.output_excerpt': 'Output Excerpt',
      'flow.review_verdict': 'Select Review Verdict',
      'flow.changed_files': 'Changed Files',
      'flow.recent_events': 'Recent Worker Events',
      'flow.loading_details': 'Loading node details…',
      'flow.origin_chat': 'Origin Chat',
      'flow.modal_create_title': 'Create & Run Flow DAG',
      'flow.modal_add_title': 'Add Nodes to Flow',
      'flow.modal_title_label': 'Flow Title',
      'flow.modal_project_label': 'Target Project',
      'flow.modal_presets_label': 'Quick Presets',
      'flow.modal_depends_on': 'Depends on',
      'flow.modal_remove': 'Remove',
      'flow.modal_advanced_json': 'Advanced: Custom Multi-Wave DAG JSON',
      'flow.modal_run_btn': 'Run Flow',
      'flow.modal_add_btn': 'Add Nodes',
      'flow.preset_single': 'Single Agent',
      'flow.preset_parallel': 'Parallel Tasks (×2)',
      'flow.preset_impl_verify': 'Implement + Verify',
      'flow.preset_exec_only': 'Exec Only',
      'flow.empty_filtered': 'No {filter} workflows to display.',
      'flow.empty_runs': 'No flow runs yet. Click New Flow to launch a multi-wave DAG.',
      'flow.empty_nodes': 'Flow runs have no nodes yet.',
      'flow.meta_summary': '{workflows} workflow{ws} · {done}/{total} done',
      'flow.meta_filtered': '{visible}/{total} workflows · {done}/{nodes} done',
      'flow.track_runs_badge': '{count} runs',
      'flow.track_progress': '{done}/{total} done',
      'flow.default_workflow_title': 'Workflow',
      'flow.preset_default_flow_title': 'Implementation Flow',
      'flow.preset_followup_title': 'Follow-up Task',
      'flow.preset_node_agent': 'Agent Task',
      'flow.preset_node_task_a': 'Task A',
      'flow.preset_node_task_b': 'Task B',
      'flow.preset_node_impl': 'Implement',
      'flow.preset_node_verify': 'Verify',
      'flow.preset_node_exec': 'Run Command',
      'flow.preset_node_task_n': 'Task {n}',
      'flow.preset_node_verify_n': 'Verify {n}',
      'flow.preset_node_select_n': 'Select {n}',
      'ops.title': 'Ops & System',
      'palette.open_settings': 'Open Settings',
      'palette.open_ops': 'Open Ops',
      'palette.settings_models': 'Settings: Models & Features',
      'palette.settings_appearance': 'Settings: Appearance',
      'palette.settings_behavior': 'Settings: Chat & Behavior',
      'palette.settings_providers': 'Settings: Providers & Credentials',
      'palette.settings_plugins': 'Settings: Plugins',
      'palette.settings_runtime': 'Settings: Runtime',
      'palette.manage_projects': 'Manage Projects',
      'settings.title': 'Settings',
      'settings.subtitle': 'Customize models, appearance, chat behavior, and notifications.',
      'settings.workbench.providers': '{count} providers',
      'settings.workbench.plugins': '{count} plugins',
      'settings.workbench.overrides': '{count} overrides',
      'settings.workbench.revision': 'Revision {revision}',
      'settings.section.models': 'Models',
      'settings.section.models_title': 'Models & Features',
      'settings.section.models_desc': 'Choose which model handles each workflow slot. Unset slots inherit your routing config.',
      'settings.section.appearance': 'Appearance',
      'settings.section.appearance_title': 'Appearance & Language',
      'settings.section.appearance_desc': 'Adjust color theme, typography scale, code wrapping, and display language.',
      'settings.section.behavior': 'Behavior',
      'settings.section.behavior_title': 'Chat & Behavior',
      'settings.section.behavior_desc': 'Configure new session defaults, send shortcut, reasoning display, and sidebar filtering.',
      'settings.section.notifications': 'Notifications',
      'settings.section.notifications_title': 'Notifications & Sound',
      'settings.section.notifications_desc': 'Get alerted when a session needs attention, finishes a turn, or raises a handoff card.',
      'settings.section.system': 'System',
      'settings.section.system_title': 'System & Reset',
      'settings.section.system_desc': 'Inspect workspace runtime details and reset all saved preferences.',
      'settings.section.providers': 'Providers',
      'settings.section.providers_title': 'Providers & Credentials',
      'settings.section.providers_desc': 'Manage provider API keys stored on the server and review quota status for each provider.',
      'settings.section.plugins': 'Plugins',
      'settings.section.plugins_title': 'Plugins & Capabilities',
      'settings.section.plugins_desc': 'Enable or disable installed plugins and review the engines, models, roles, presets, tools, and knowledge each one contributes.',
      'settings.section.runtime': 'Runtime',
      'settings.section.runtime_title': 'Runtime & System',
      'settings.section.runtime_desc': 'Inspect daemon runtime details and catalog size, and reset all saved preferences.',
      'settings.slot.chat.title': 'Chat',
      'settings.slot.chat.desc': 'Default model for new interactive chat sessions and drafts.',
      'settings.slot.flow_agent.title': 'Flow Agent',
      'settings.slot.flow_agent.desc': 'Model used by agent nodes spawned inside Flow DAG runs.',
      'settings.slot.architect.title': 'Architect',
      'settings.slot.architect.desc': 'Model used for planning, architecture design, and spec synthesis.',
      'settings.slot.model_label': 'Model',
      'settings.slot.effort_label': 'Reasoning effort',
      'settings.slot.use_config_default': 'Config default',
      'settings.slot.default_badge': 'Default',
      'settings.slot.override_badge': 'Override',
      'settings.slot.stale_badge': 'Stale override',
      'settings.slot.reset_slot': 'Reset to default',
      'settings.slot.baseline_hint': 'Baseline: {model}',
      'settings.slot.no_models': 'No models available in catalog.',
      'settings.models.group_execution': 'Execution slots',
      'settings.models.group_review': 'Review & analysis slots',
      'settings.models.group_maintenance': 'Maintenance & learning slots',
      'settings.slot.review.title': 'Review',
      'settings.slot.review.desc': 'Model used by adversarial review gates and review swarm anchors.',
      'settings.slot.swarm_lens.title': 'Swarm Lens',
      'settings.slot.swarm_lens.desc': 'Model used by read-only swarm lens workers.',
      'settings.slot.swarm_anchor.title': 'Swarm Anchor',
      'settings.slot.swarm_anchor.desc': 'Model used by explore and non-review swarm anchors.',
      'settings.slot.visual_inspect.title': 'Visual Inspection (VLM)',
      'settings.slot.visual_inspect.desc': 'Vision-capable model used for screenshot visual inspection gates.',
      'settings.slot.flow_selector.title': 'Candidate Selector',
      'settings.slot.flow_selector.desc': 'Model used by anonymous Flow candidate selection passes.',
      'settings.slot.handoff.title': 'Session Handoff',
      'settings.slot.handoff.desc': 'Model used to summarize context during /handoff transitions.',
      'settings.slot.adjudicator.title': 'Knowledge Adjudicator',
      'settings.slot.adjudicator.desc': 'Critic model used to adjudicate pending autonomous knowledge proposals.',
      'settings.slot.reflect.title': 'History Reflection',
      'settings.slot.reflect.desc': 'Critic model used to mine improvement proposals from past sessions.',
      'settings.slot.side_session.title': 'Side Session',
      'settings.slot.side_session.label': 'Side Session',
      'settings.slot.side_session.desc': 'Read-only companion chat attached to a session to inspect its work, projects, flows, and swarms.',
      'settings.slot.auto_title.title': 'Auto Session Title',
      'settings.slot.auto_title.label': 'Auto Session Title',
      'settings.slot.auto_title.desc': 'Lightweight model used to automatically generate and refresh session titles.',
      'settings.behavior.auto_title_interval.label': 'Auto-title update interval',
      'settings.behavior.auto_title_interval.desc': 'Update session title on the 1st chat send and every N sends thereafter (0 disables auto-titling).',
      'settings.behavior.auto_title_interval.unit': 'sends',
      'settings.behavior.auto_title_interval.off': 'Off',
      'settings.behavior.auto_title_interval.summary': '1st + every {val} sends',
      'settings.behavior.auto_title_interval.default_hint': 'Default: {val}',
      'settings.behavior.auto_title_interval.invalid': 'Enter a whole number between 0 and 50 sends (0 disables auto-titling).',
      'settings.slot.primary_label': 'Primary',
      'settings.slot.fallback_1_label': 'Fallback 1',
      'settings.slot.fallback_2_label': 'Fallback 2',
      'settings.slot.no_fallback': 'Do not fallback',
      'settings.slot.no_fallback_desc': 'Stay on primary model without falling back to another model.',
      'settings.slot.no_fallback_badge': 'No fallback',
      'settings.slot.vision_badge': 'Vision',
      'settings.slot.no_vision_models': 'No vision-capable models available in catalog.',
      'settings.slot.readonly_badge': 'Read-only',
      'settings.review_swarm_enabled.label': 'Enable review swarm',
      'settings.review_swarm_enabled.desc': 'Allow multi-lens review swarms to run for review gates.',
      'settings.swarm_rounds.plan.label': 'Plan Swarm review rounds',
      'settings.swarm_rounds.plan.desc': 'Review rounds for planning Swarms. Stops early when 0 actionable findings remain. 0 skips review, -1 repeats until 0 findings.',
      'settings.swarm_rounds.impl.label': 'Implementation Swarm review rounds',
      'settings.swarm_rounds.impl.desc': 'Review rounds for implementation Swarms. Stops early when 0 actionable findings remain. 0 skips review, -1 repeats until 0 findings.',
      'settings.swarm_rounds.invalid': 'Enter -1 (unlimited) or a whole number between 0 and 50.',
      'settings.swarm_rounds.saved_toast': 'Swarm review rounds updated',
      'settings.swarm_rounds.save_error': 'Failed to update Swarm review rounds',
      'swarm_rounds.inherit': 'Inherit',
      'swarm_rounds.custom': 'Custom…',
      'swarm_rounds.source_global': 'Global',
      'swarm_rounds.source_project': 'Project',
      'swarm_rounds.source_session': 'Session',
      'swarm_rounds.effective_summary': 'Plan: {plan} · Impl: {impl}',
      'swarm_rounds.source_summary': 'Source: Plan {plan} · Impl {impl}',
      'swarm_rounds.readonly_side': 'Side sessions are read-only; review rounds cannot be edited.',
      'swarm_rounds.updated_toast': 'Session Swarm review rounds updated',
      'swarm_rounds.invalid_toast': 'Enter -1 (unlimited) or a whole number between 0 and 50.',
      'swarm_rounds.save_error_toast': 'Failed to update Swarm review rounds',
      'settings.theme.label': 'Theme',
      'settings.theme.desc': 'Color palette applied across the entire workspace.',
      'settings.theme.everforest-dark': 'Everforest Dark',
      'settings.theme.everforest-light': 'Everforest Light',
      'settings.theme.catppuccin-mocha': 'Catppuccin Mocha',
      'settings.theme.tokyo-night': 'Tokyo Night',
      'settings.theme.gruvbox-dark': 'Gruvbox Dark',
      'settings.theme.system': 'System',
      'settings.font_scale.label': 'Font scale',
      'settings.font_scale.desc': 'Adjust interface text density.',
      'settings.font_scale.compact': 'Compact',
      'settings.font_scale.default': 'Default',
      'settings.font_scale.comfortable': 'Comfortable',
      'settings.code_wrap.label': 'Wrap long code lines',
      'settings.code_wrap.desc': 'Soft-wrap long lines in code blocks and diffs instead of horizontal scrolling.',
      'settings.ui_language.label': 'Interface language',
      'settings.ui_language.desc': 'Language used for menus, buttons, and labels.',
      'settings.ui_language.auto': 'Auto (Browser)',
      'settings.ui_language.en': 'English',
      'settings.ui_language.ja': '日本語',
      'settings.agent_language.label': 'Agent response language',
      'settings.agent_language.desc': 'Preferred language directive appended to agent turns.',
      'settings.agent_language.default': 'Default (Model / Prompt)',
      'settings.agent_language.en': 'English',
      'settings.agent_language.ja': 'Japanese',
      'settings.default_mode.label': 'Default session mode',
      'settings.default_mode.desc': 'Initial Ask or Act mode for newly created drafts.',
      'settings.default_mode.act': 'Act',
      'settings.default_mode.ask_plan': 'Ask',
      'settings.default_unattended.label': 'Unattended Auto by default',
      'settings.default_unattended.desc': 'Enable autonomous reversible decisions on new sessions automatically.',
      'settings.send_key.label': 'Send shortcut',
      'settings.send_key.desc': 'Keyboard shortcut to submit messages in the desktop composer.',
      'settings.send_key.enter': 'Enter to send',
      'settings.send_key.ctrl_enter': 'Ctrl+Enter to send',
      'settings.thinking_display.label': 'Reasoning trace display',
      'settings.thinking_display.desc': 'Control how reasoning traces, tool calls, and intermediate outputs expand or collapse.',
      'settings.thinking_display.collapse_on_reply': 'Collapse on reply',
      'settings.thinking_display.always_expanded': 'Always expanded',
      'settings.thinking_display.always_collapsed': 'Always collapsed',
      'settings.hide_flow_sessions.label': 'Hide flow worker sessions',
      'settings.hide_flow_sessions.desc': 'Keep Flow-spawned worker sessions out of the main sidebar list.',
      'settings.notify_browser.label': 'Browser notifications',
      'settings.notify_browser.desc': 'Show desktop notifications for handoff cards and completed turns.',
      'settings.notify_sound.label': 'Notification chime',
      'settings.notify_sound.desc': 'Play a subtle chime when attention is needed.',
      'settings.notify_level.label': 'Notification events',
      'settings.notify_level.desc': 'Choose which events trigger browser notifications and chimes.',
      'settings.notify_level.all': 'All events',
      'settings.notify_level.attention': 'Action & errors',
      'settings.notify_level.critical': 'Critical only',
      'settings.notify_detail.label': 'Notification content',
      'settings.notify_detail.desc': 'Control how much detail is shown inside each notification.',
      'settings.notify_detail.full': 'Full preview',
      'settings.notify_detail.summary': 'Title only',
      'settings.notify_detail.minimal': 'Minimal',
      'settings.notify_permission.label': 'Notification permission',
      'settings.notify_permission.request': 'Request permission',
      'settings.notify_permission.test': 'Test notification',
      'settings.notify_sound.test': 'Test chime',
      'settings.notify_test.title': 'Ace Lab notification test',
      'settings.notify_test.body': 'Browser notifications are working.',
      'settings.passkeys.title': 'Passkeys',
      'settings.passkeys.desc': 'Sign in to Ace Lab without pasting an access token using a device passkey or security key.',
      'settings.passkeys.name_placeholder': 'Passkey name (e.g. Laptop Touch ID)…',
      'settings.passkeys.add': 'Add Passkey',
      'settings.passkeys.adding': 'Registering…',
      'settings.passkeys.empty': 'No passkeys registered yet.',
      'settings.passkeys.remove': 'Remove',
      'settings.passkeys.unavailable': 'Passkeys require HTTPS or localhost in a WebAuthn-capable browser.',
      'settings.passkeys.added_toast': 'Passkey "{name}" registered.',
      'settings.passkeys.removed_toast': 'Passkey removed.',
      'settings.passkeys.last_used': 'Last used {time}',
      'settings.passkeys.never_used': 'Never used',
      'auth.title': 'Sign In Required',
      'auth.desc': 'Sign in to Ace Lab with a registered passkey or access token.',
      'auth.passkey_signin': 'Sign in with Passkey',
      'auth.passkey_signing_in': 'Waiting for passkey…',
      'auth.or_token': 'or use access token',
      'auth.token_placeholder': 'Access token…',
      'auth.signin': 'Sign in',
      'settings.perm.granted': 'Granted',
      'settings.perm.default': 'Not requested',
      'settings.perm.denied': 'Blocked',
      'settings.perm.unavailable': 'Unavailable',
      'settings.status.saved': 'Saved',
      'settings.status.saving': 'Saving…',
      'settings.status.error': 'Save failed',
      'settings.status.retry': 'Retry',
      'settings.system.version': 'Version',
      'settings.system.revision': 'Settings revision',
      'settings.system.config_dir': 'Config directory',
      'settings.system.state_dir': 'State directory',
      'settings.system.engines': 'Configured engines',
      'settings.system.models': 'Catalog models',
      'settings.system.projects': 'Registered projects',
      'settings.system.open_ops': 'Open Ops & Inspector',
      'settings.reset.title': 'Reset settings',
      'settings.reset.desc': 'Restore all UI preferences and model overrides to factory defaults.',
      'settings.reset.arm': 'Reset all settings',
      'settings.reset.confirm': 'Confirm reset',
      'settings.reset.done': 'All settings reset to defaults',
      'settings.reset.creds_preserved': 'Provider API keys stored on the server are kept.',
      'settings.providers.credentials_kicker': 'Credentials',
      'settings.providers.quota_kicker': 'Quota',
      'settings.providers.empty': 'No providers are registered yet.',
      'settings.providers.source.managed': 'Managed here',
      'settings.providers.source.external': 'External environment',
      'settings.providers.source.none': 'Not configured',
      'settings.providers.external_fallback': 'This provider is configured from the external environment; saving a key here overrides it.',
      'settings.providers.key_placeholder': 'Paste API key…',
      'settings.providers.key_aria': 'API key for {provider}',
      'settings.providers.show_key': 'Show key',
      'settings.providers.hide_key': 'Hide key',
      'settings.providers.save': 'Save key',
      'settings.providers.saving': 'Saving…',
      'settings.providers.test': 'Test key',
      'settings.providers.testing': 'Testing…',
      'settings.providers.clear': 'Clear key',
      'settings.providers.saved_toast': 'Saved key for {provider}.',
      'settings.providers.cleared_toast': 'Cleared stored key for {provider}.',
      'settings.providers.key_required': 'Enter an API key before saving.',
      'settings.providers.test_ok': 'Credential check passed for {provider}.',
      'settings.providers.test_fail': 'Credential check failed for {provider}: {reason}',
      'settings.plugins.empty': 'No plugins are installed.',
      'settings.plugins.pending_restart': 'Restart required',
      'settings.plugins.pending_banner': 'Some plugin changes take effect after the next daemon restart.',
      'settings.plugins.fallback_banner': 'Plugin state could not be loaded from the server; showing the built-in catalog.',
      'settings.plugins.cat.provider': 'Provider',
      'settings.plugins.cat.acp_adapter': 'ACP adapter',
      'settings.plugins.cat.models': 'Models',
      'settings.plugins.cat.workflow': 'Workflow',
      'settings.plugins.cat.environment': 'Environment',
      'settings.plugins.cat.ops': 'Operations',
      'settings.plugins.cat.extension': 'Extensions',
      'settings.plugins.cat.workspace': 'Workspace',
      'settings.plugins.cat.integration': 'Integration',
      'settings.plugins.cat.other': 'Other',
      'settings.plugins.cap.engines': 'Engines',
      'settings.plugins.cap.models': 'Models',
      'settings.plugins.cap.roles': 'Roles',
      'settings.plugins.cap.presets': 'Presets',
      'settings.plugins.cap.tools': 'Tools',
      'settings.plugins.cap.knowledge': 'Knowledge',
      'settings.plugins.toggle_aria': 'Enable {plugin}',
      'settings.plugins.enabled': 'Enabled',
      'settings.plugins.disabled': 'Disabled',
      'settings.toast.notify_unavailable': 'Browser notifications are not available in this context.',
      'settings.toast.notify_denied': 'Browser notifications are blocked. Allow them in browser site settings.',
      'settings.toast.notify_not_granted': 'Notification permission was not granted.',
      'settings.toast.notify_enabled': 'Browser notifications enabled.',
      'settings.toast.notify_test_title': 'Ace Lab test notification',
      'settings.toast.notify_test_body': 'Browser notifications are working.',
      'settings.toast.notify_test_sent': 'Test notification sent.',
      'settings.toast.notify_need_permission': 'Grant browser notification permission first.',
      'settings.toast.sound_played': 'Played notification chime.',
      'settings.toast.sound_unavailable': 'Audio playback is unavailable in this browser.',
      'settings.concurrency.group_title': 'Worker & Execution Concurrency',
      'settings.concurrency.max_warm.label': 'Max warm workers',
      'settings.concurrency.max_warm.desc': 'Maximum number of ACP agent workers kept warm in parallel (1–16).',
      'settings.concurrency.light.label': 'Light exec concurrency',
      'settings.concurrency.light.desc': 'Maximum parallel light-class verification and shell commands (1–16).',
      'settings.concurrency.heavy.label': 'Heavy exec concurrency',
      'settings.concurrency.heavy.desc': 'Maximum parallel heavy builds and test suites (1–4).',
      'settings.concurrency.default_hint': 'Default: {val}',
      'settings.concurrency.decrease': 'Decrease',
      'settings.concurrency.increase': 'Increase',
      'settings.retention.group_title': 'Retention & Auto-Cleanup',
      'settings.retention.flow_session.label': 'Auto-delete flow worker sessions',
      'settings.retention.flow_session.desc': 'Delete finished flow worker sessions older than this duration (1–2160h).',
      'settings.retention.flow_node.label': 'Auto-delete inactive flow nodes',
      'settings.retention.flow_node.desc': 'Prune inactive completed or failed flow nodes older than this duration (1–2160h).',
      'settings.retention.flow_auto_dismiss.label': 'Auto-dismiss failed/skipped flow nodes',
      'settings.retention.flow_auto_dismiss.desc': 'Automatically dismiss unresolved failed or skipped flow nodes after this duration (1–720h).',
      'settings.retention.session_auto_archive.label': 'Auto-archive idle chat sessions',
      'settings.retention.session_auto_archive.desc': 'Archive idle interactive chat sessions after this duration (0 disables, 1–8760h).',
      'settings.retention.archived_session.label': 'Auto-delete archived sessions',
      'settings.retention.archived_session.desc': 'Permanently delete archived sessions and their worktrees, scratch dirs, and checkpoint refs after this duration (0 disables, 1–8760h).',
      'settings.retention.swarm.label': 'Auto-delete finished swarms',
      'settings.retention.swarm.desc': 'Delete terminal swarm runs and board entries older than this duration (1–2160h).',
      'settings.retention.swarm_max_runs.label': 'Max retained swarm runs',
      'settings.retention.swarm_max_runs.desc': 'Keep only the latest N swarm runs and delete older finished runs automatically (1–500).',
      'settings.retention.blob_gc.label': 'CAS blob garbage collection grace period',
      'settings.retention.blob_gc.desc': 'Delete unreferenced blobs and orphaned blob files older than this duration (1–2160h).',
      'settings.retention.checkpoint.label': 'Git checkpoint ref retention',
      'settings.retention.checkpoint.desc': 'Prune shadow-index git checkpoint refs older than this duration (1–2160h).',
      'settings.retention.cache.label': 'Build & runtime cache retention',
      'settings.retention.cache.desc': 'Prune Go build cache, configured cache directories, and orphaned scratch/runtime dirs older than this duration (1–2160h).',
      'settings.retention.run_gc.label': 'Storage cleanup',
      'settings.retention.run_gc.desc': 'Run CAS blob GC, checkpoint GC, build/runtime cache pruning, and SQLite WAL checkpoint immediately.',
      'settings.retention.run_gc.btn': 'Run cleanup now',
      'settings.retention.run_gc.running': 'Cleaning…',
      'settings.retention.run_gc.done': 'Cleanup complete: {blobs} blobs, {checkpoints} checkpoints, {cache} reclaimed',
      'settings.system.disk_free': 'Available disk space',
      'settings.retention.off': 'Off',
      'settings.retention.unit_hours': 'h',
      'settings.retention.unit_runs': 'runs',
      'settings.retention.default_hint': 'Default: {val}',
      'settings.retention.overridden': 'Overridden',
      'settings.retention.invalid_range': 'Enter a whole number between {min} and {max} hours.',
      'settings.retention.duration_hours': '{h}h',
      'settings.retention.duration_days': '{h}h ({d}d)',
      'settings.retention.duration_days_hours': '{h}h ({d}d {rem}h)',
      'common.cancel': 'Cancel',
      'common.request_failed': 'Request failed',
      'projects.manage': 'Manage projects',
      'projects.manage_title': 'Manage Projects',
      'projects.add_title': 'Add Project',
      'projects.empty': 'No projects registered yet.',
      'projects.name_label': 'Display name',
      'projects.name_placeholder': 'My App',
      'projects.path_label': 'Root directory path',
      'projects.path_placeholder': '/path/to/workspace/repo',
      'projects.id_label': 'Project ID',
      'projects.id_placeholder': 'auto-generated',
      'projects.mono_label': 'Monogram',
      'projects.monogram_label': 'Monogram',
      'projects.mono_placeholder': 'AUTO',
      'projects.accent_label': 'Accent color',
      'projects.category_label': 'Category glyph',
      'projects.default_links_label': 'Default linked projects',
      'projects.add_btn': 'Add project',
      'projects.delete_btn': 'Delete',
      'projects.delete_confirm': 'Confirm delete',
      'projects.links_btn': 'Links',
      'projects.save_links_btn': 'Save links',
      'projects.required_error': 'Display name and root path are required.',
      'projects.added_toast': 'Project added',
      'projects.add_error': 'Failed to add project',
      'projects.deleted_toast': 'Project deleted',
      'projects.delete_error': 'Failed to delete project',
      'projects.updated_toast': 'Project links updated',
      'projects.links_updated_toast': 'Default links updated',
      'projects.links_error': 'Failed to update default links',
      'projects.no_other_projects': 'No other projects available to link.',
      'projects.rounds.plan_label': 'Plan Swarm review rounds',
      'projects.rounds.impl_label': 'Implementation Swarm review rounds',
      'projects.rounds.hint': 'Optional. Inherit follows global or session settings. 0 skips, -1 repeats until 0 findings.',
      'projects.rounds.save_btn': 'Save rounds',
      'projects.rounds.saved_toast': 'Project Swarm review rounds updated',
      'projects.rounds.error_toast': 'Failed to update project Swarm review rounds',
      'projects.rounds.badge_aria': 'Project Swarm review round overrides',
      'projects.rounds.plan_badge': 'Plan: {val}',
      'projects.rounds.impl_badge': 'Impl: {val}',
      'projects.edit_btn': 'Edit',
      'projects.edit_title': 'Edit Project',
      'projects.save_edit_btn': 'Save changes',
      'projects.saved_toast': 'Project updated',
      'projects.edit_error': 'Failed to update project',
      'projects.tags_label': 'Capability tags (comma-separated)',
      'projects.tags_placeholder': 'e.g. go, web, cli',
      'projects.pinned_label': 'Pinned rank (optional)',
      'projects.pinned_placeholder': 'e.g. 1',
      'projects.err_busy_root_path': 'Cannot change the root path while this project is busy (active sessions or managed worktrees).',
      'projects.err_monogram_conflict': 'That monogram is already used by another project.',
      'projects.err_invalid_pinned': 'Pinned rank must be a whole number (e.g. 1).',
      'projects.err_name_path_required': 'Display name and root path are required.',
      'projects.err_invalid_monogram': 'Monogram must be 2–3 uppercase letters (excluding GN).',
      'projects.config_section': 'Repository config (.ace/project.toml)',
      'projects.config_load_btn': 'Load config',
      'projects.config_reload_btn': 'Reload config',
      'projects.config_loading': 'Loading config…',
      'projects.config_not_loaded': 'Load to inspect or edit .ace/project.toml.',
      'projects.config_missing_hint': 'No .ace/project.toml yet. Saving will create it.',
      'projects.config_exists_hint': 'Existing .ace/project.toml loaded.',
      'projects.config_placeholder': '# .ace/project.toml',
      'projects.config_save_btn': 'Save config',
      'projects.config_saved_toast': 'Repository config saved',
      'projects.config_error': 'Failed to update repository config',
      'projects.config_load_error': 'Failed to load repository config',
      'nav.tasks': 'Tasks',
      'nav.scheduled_tasks': 'Scheduled Tasks',
      'nav.knowledge': 'Knowledge',
      'nav.profiles': 'Profiles',
      'nav.more': 'More',
      'nav.more_menu': 'More navigation',
      'palette.open_tasks': 'Open Scheduled Tasks',
      'palette.open_knowledge': 'Open Knowledge',
      'palette.open_profiles': 'Open Model Profiles',
      'palette.commands': 'COMMANDS',
      'palette.drafts_sessions': 'DRAFTS & SESSIONS',
      'palette.new_session': 'New Session',
      'palette.browse_files': 'Browse Workspace Files',
      'palette.create_flow': 'Create & Run Flow DAG',
      'palette.open_flow': 'Open Flow DAG',
      'palette.switch_model': 'Switch Model Profile',
      'palette.manage_workers': 'Manage Active Workers',
      'palette.title': 'Quick Palette (Ctrl+K)',
      'palette.search_placeholder': 'Filter sessions or commands…',
      'palette.search_aria': 'Filter quick palette',
      'palette.include_archive': 'Include archive in searches',
      'palette.hide_flow_sessions': 'Hide flow worker sessions',
      'palette.no_matching_sessions': 'No matching sessions.',
      'settings.system.open_profiles': 'Open Model Profiles',
      'settings.system.open_tasks': 'Open Scheduled Tasks',
      'tasks.title': 'Scheduled Tasks',
      'tasks.subtitle': 'Monitor recurring jobs, run maintenance tasks on demand, and resolve active incidents.',
      'tasks.loading': 'Loading scheduled tasks…',
      'tasks.refresh': 'Refresh',
      'tasks.metric.total': 'Total tasks',
      'tasks.metric.enabled': 'Enabled',
      'tasks.metric.disabled': 'Disabled',
      'tasks.metric.incidents': 'Active incidents',
      'tasks.metric.customized': 'Customized',
      'tasks.filter.all': 'All',
      'tasks.filter.enabled': 'Enabled',
      'tasks.filter.disabled': 'Disabled',
      'tasks.filter.incidents': 'Incidents',
      'tasks.filter.cron': 'Scheduled',
      'tasks.filter.webhook': 'Webhook',
      'tasks.search_placeholder': 'Filter tasks by ID, command, or description…',
      'tasks.search_aria': 'Filter scheduled tasks',
      'tasks.kind.cron': 'Scheduled',
      'tasks.kind.webhook': 'Webhook',
      'tasks.kind.manual': 'On demand',
      'tasks.status.enabled': 'Enabled',
      'tasks.status.disabled': 'Disabled',
      'tasks.status.customized': 'Customized',
      'tasks.status.running': 'Running',
      'tasks.status.ok': 'Succeeded',
      'tasks.status.failed': 'Failed',
      'tasks.status.timeout': 'Timed out',
      'tasks.status.never_run': 'Not run yet',
      'tasks.cron_hint': 'Standard 5-field cron (min hour day month weekday), e.g. 0 * * * *',
      'tasks.cron_hourly': 'Every hour',
      'tasks.cron_daily': 'Every day',
      'tasks.cron_weekly': 'Every week',
      'tasks.cron_monthly': 'Monthly',
      'tasks.cron_yearly': 'Yearly',
      'tasks.cron_every_minutes': 'Every {n} min',
      'tasks.cron_every_hours': 'Every {n} hr',
      'tasks.webhook_note': 'Triggered externally via webhook; cron schedule does not apply.',
      'tasks.not_runnable': 'No command configured for manual runs.',
      'tasks.run_now': 'Run now',
      'tasks.running': 'Running…',
      'tasks.configure': 'Configure',
      'tasks.close_config': 'Close',
      'tasks.enable': 'Enable',
      'tasks.disable': 'Disable',
      'tasks.enabled_label': 'Task enabled',
      'tasks.schedule': 'Schedule',
      'tasks.schedule_placeholder': 'e.g. 0 * * * * or */15 9-17 * * 1-5',
      'tasks.baseline_schedule': 'Config default: {val}',
      'tasks.description': 'Description',
      'tasks.description_placeholder': 'What this task checks or maintains…',
      'tasks.command': 'Command',
      'tasks.trigger': 'Trigger',
      'tasks.role': 'Role',
      'tasks.save': 'Save changes',
      'tasks.saving': 'Saving…',
      'tasks.saved_toast': 'Task settings saved',
      'tasks.reset': 'Reset to default',
      'tasks.reset_toast': 'Task reset to config defaults',
      'tasks.run_ok_toast': 'Task finished successfully',
      'tasks.run_failed_toast': 'Task finished with errors',
      'tasks.run_gc': 'Run Maintenance GC',
      'tasks.running_gc': 'Running GC…',
      'tasks.gc_desc': 'Prune unreferenced blobs, clean stale checkpoint refs, and rebuild search index.',
      'tasks.gc_done_toast': 'Maintenance complete: {blobs} blobs removed, {checkpoints} checkpoints pruned',
      'tasks.last_run': 'Last run',
      'tasks.duration': 'Duration',
      'tasks.exit_code': 'Exit {code}',
      'tasks.output': 'Output',
      'tasks.no_output': 'No output captured.',
      'tasks.show_output': 'Show output',
      'tasks.hide_output': 'Hide output',
      'tasks.incidents_title': 'Active Incidents',
      'tasks.incidents_all_title': 'Tracked Incidents',
      'tasks.incident_severity': 'Severity {level}',
      'tasks.incident_cooldown': 'Cooldown {sec}s',
      'tasks.incident_fingerprint': 'Fingerprint',
      'tasks.incident_last_alert': 'Last alerted',
      'tasks.resolve': 'Resolve',
      'tasks.resolved_badge': 'Resolved',
      'tasks.resolved_toast': 'Incident marked resolved',
      'tasks.open_session': 'Open session',
      'tasks.empty': 'No scheduled tasks are configured.',
      'tasks.empty_filtered': 'No tasks match the current filter.',
      'tasks.incidents_empty': 'No active incidents — all monitored jobs look healthy.',
      'knowledge.title': 'Knowledge',
      'knowledge.subtitle': 'Review learned proposals, manage verified facts, and maintain rules, owner profile, and skill hygiene.',
      'knowledge.loading': 'Loading knowledge base…',
      'knowledge.refresh': 'Refresh',
      'knowledge.tab.proposals': 'Proposals',
      'knowledge.tab.facts': 'Facts',
      'knowledge.tab.rules': 'Rules & Hygiene',
      'knowledge.metric.pending_proposals': 'Pending proposals',
      'knowledge.metric.total_facts': 'Stored facts',
      'knowledge.metric.reversible_facts': 'Undoable (7d)',
      'knowledge.metric.rules_skills': 'Rules & skills',
      'knowledge.metric.lint_issues': 'Hygiene warnings',
      'knowledge.reflect': 'Reflect',
      'knowledge.reflecting': 'Reflecting…',
      'knowledge.reflect_scope': 'Scope',
      'knowledge.reflect_scope_all': 'All projects',
      'knowledge.filter.all': 'All',
      'knowledge.filter.pending': 'Pending',
      'knowledge.filter.approved': 'Approved',
      'knowledge.filter.applied': 'Applied',
      'knowledge.filter.rejected': 'Rejected',
      'knowledge.filter.source_all': 'All sources',
      'knowledge.approve': 'Approve',
      'knowledge.edit': 'Edit',
      'knowledge.save_and_lint': 'Save & Lint',
      'knowledge.reject': 'Reject',
      'knowledge.proposal.title_label': 'Title',
      'knowledge.proposal.cue_label': 'Trigger cue / path glob',
      'knowledge.proposal.lesson_label': 'Lesson',
      'knowledge.proposal.confidence_label': 'Confidence',
      'knowledge.proposal.confidence.high': 'High',
      'knowledge.proposal.confidence.medium': 'Medium',
      'knowledge.proposal.confidence.low': 'Low',
      'knowledge.proposal.lint_passed': 'Lint passed',
      'knowledge.proposal.lint_failed': 'Lint failed',
      'knowledge.proposal.lint_pending': 'Lint pending',
      'knowledge.proposal.lint_blocked_hint': 'Fix lint errors before approving.',
      'knowledge.proposal.critic_label': 'Critic',
      'knowledge.proposal.approved_toast': 'Proposal approved',
      'knowledge.proposal.rejected_toast': 'Proposal rejected',
      'knowledge.proposal.saved_toast': 'Proposal updated and re-linted',
      'knowledge.proposals_empty': 'No proposals in this view. Run Reflect to extract lessons from recent reviews and gate recoveries.',
      'knowledge.source.review_finding': 'Code review',
      'knowledge.source.gate_recovery': 'Gate recovery',
      'knowledge.source.three_strike': '3-strike lock',
      'knowledge.source.manual_reflect': 'Manual reflect',
      'knowledge.source.tool_failure': 'Tool failure',
      'knowledge.source.human_unlock': 'Unlock guidance',
      'knowledge.source.visual_failure': 'Visual check',
      'knowledge.source.handoff_error': 'Handoff error',
      'knowledge.source.post_apply_rollback': 'Rollback',
      'knowledge.source.flow_repair': 'Flow repair',
      'knowledge.add_fact': 'Add Fact',
      'knowledge.fact.scope_label': 'Scope',
      'knowledge.fact.scope_global': 'Global',
      'knowledge.fact.scope_project': 'Project',
      'knowledge.fact.project_label': 'Project',
      'knowledge.fact.entry_label': 'Fact statement',
      'knowledge.fact.entry_placeholder': 'Concise, verified rule or invariant agents should remember…',
      'knowledge.fact.cue_label': 'Cue (optional)',
      'knowledge.fact.cue_placeholder': 'e.g. internal/web/** or migrations',
      'knowledge.fact.kind_label': 'Kind',
      'knowledge.fact.kind.invariant': 'Invariant',
      'knowledge.fact.kind.review_lesson': 'Review lesson',
      'knowledge.fact.kind.hypothesis': 'Observation',
      'knowledge.fact.save': 'Save fact',
      'knowledge.fact.added_toast': 'Fact added',
      'knowledge.fact.deleted_toast': 'Fact removed',
      'knowledge.fact.undone_toast': 'Fact reverted',
      'knowledge.global_facts': 'Global Facts',
      'knowledge.project_facts': 'Project Facts',
      'knowledge.reversible_facts': 'Recent Reversible Facts (7-day undo)',
      'knowledge.undo': 'Undo',
      'knowledge.delete': 'Delete',
      'knowledge.delete_confirm': 'Confirm delete',
      'knowledge.global_facts_empty': 'No global facts recorded yet.',
      'knowledge.project_facts_empty': 'No project facts found.',
      'knowledge.reversible_facts_empty': 'No reversible facts in the 7-day undo window.',
      'knowledge.owner_profile': 'Owner Profile',
      'knowledge.owner_profile_desc': 'High-priority standing preferences and workspace context shared with every session.',
      'knowledge.owner_profile_saved': 'Owner profile saved',
      'knowledge.owner_profile_empty': 'Owner profile is not set yet.',
      'knowledge.token_budget': 'Token budget',
      'knowledge.budget_usage': '{used} / {limit} lines',
      'knowledge.rules': 'Standing Rules',
      'knowledge.rules_desc': 'Focused markdown rule files injected into agent prompts when matching scope.',
      'knowledge.new_rule': 'New Rule',
      'knowledge.rule_name': 'Rule name',
      'knowledge.rule_name_placeholder': 'e.g. testing-discipline',
      'knowledge.rule_content': 'Rule content (Markdown)',
      'knowledge.rule_content_placeholder': 'Write clear, actionable guidelines…',
      'knowledge.rule_save': 'Save rule',
      'knowledge.rule_saved_toast': 'Rule saved',
      'knowledge.rule_deleted_toast': 'Rule deleted',
      'knowledge.rule_reverted_toast': 'Rule reverted to config default',
      'knowledge.rule_config_managed': 'Config-managed',
      'knowledge.rules_empty': 'No standing rules found.',
      'knowledge.skills': 'Skills',
      'knowledge.skills_desc': 'Installed skill definitions checked for clear trigger descriptions and read-only safety.',
      'knowledge.trigger_ok': 'Trigger OK',
      'knowledge.trigger_missing': 'Trigger missing',
      'knowledge.grandfathered': 'Grandfathered',
      'knowledge.skills_empty': 'No skills discovered.',
      'knowledge.hygiene_lint': 'Hygiene Lint',
      'knowledge.hygiene_clean': 'All knowledge files passed hygiene checks.',
      'knowledge.stale_terms': 'Stale terms',
      'knowledge.stale_terms_none': 'None configured',
      'knowledge.grandfathered_skills': 'Grandfathered skills',
      'knowledge.grandfathered_none': 'None',
      'knowledge.rule_required_error': 'Enter both a rule name and rule content.',
      'knowledge.fact.entry_required_error': 'Enter a fact statement before saving.',
      'knowledge.fact.project_required_error': 'Select a project for project-scoped facts.',
      'knowledge.source_custom': 'Custom',
      'knowledge.source_bundled': 'Bundled',
      'knowledge.rule_unconditional': 'Always active',
      'knowledge.reflect_keep_base': 'Reflect complete: KEEP_BASE (0 new proposals{skipped})',
      'knowledge.reflect_created': 'Reflect complete: {count} proposal{plural} created',
      'knowledge.reflect_skipped_suffix': ' · {n} skipped',
      'knowledge.target.fact': 'Fact',
      'knowledge.target.rule': 'Rule',
      'knowledge.target.skill': 'Skill',
      'knowledge.target.gate': 'Gate',
      'knowledge.target.model_profile': 'Profile',
      'knowledge.critic.approved': 'Approved',
      'knowledge.critic.pass': 'Passed',
      'knowledge.critic.passed': 'Passed',
      'knowledge.critic.rejected': 'Rejected',
      'knowledge.critic.fail': 'Failed',
      'knowledge.critic.failed': 'Failed',
      'knowledge.critic.pending': 'Pending',
      'knowledge.critic.skipped': 'Skipped',
      'knowledge.critic.needs_revision': 'Needs revision',
      'profiles.title': 'Model Profiles',
      'profiles.subtitle': 'Tune how each model edits files, manages context, runs tools, and enforces reviews.',
      'profiles.loading': 'Loading model profiles…',
      'profiles.tab.profiles': 'Behavior Profiles',
      'profiles.tab.engines': 'Engines & Role Audits',
      'profiles.active_models': 'Active Models',
      'profiles.base_templates': 'Base Templates',
      'profiles.customized': 'Customized',
      'profiles.default_badge': 'Default',
      'profiles.inherits': 'Inherits from {parent}',
      'profiles.bound_models': 'Bound models',
      'profiles.assigned_roles': 'Assigned roles',
      'profiles.unsaved_changes': 'Unsaved changes',
      'profiles.save': 'Save changes',
      'profiles.reset': 'Reset to default',
      'profiles.discard': 'Discard',
      'profiles.saving': 'Saving…',
      'profiles.saved': 'Saved',
      'profiles.saved_toast': 'Profile changes saved',
      'profiles.reset_toast': 'Profile reset to config defaults',
      'profiles.save_failed': 'Save failed',
      'profiles.kv_prefix_note': 'Changes apply to new turns and fresh workers; keep static prefixes stable to preserve KV prompt cache hits.',
      'profiles.empty': 'No behavior profiles configured.',
      'profiles.select_prompt': 'Select a profile from the list to inspect or customize its behavior.',
      'profiles.sec.edit.title': 'Editing & File Safety',
      'profiles.sec.edit.desc': 'Control how the model modifies files and guard against oversized or unreviewed shell edits.',
      'profiles.field.edit_mode.title': 'Edit method',
      'profiles.field.edit_mode.desc': 'Strategy used when applying code changes to workspace files.',
      'profiles.field.max_edit_lines.title': 'Max lines per edit',
      'profiles.field.max_edit_lines.desc': 'Maximum lines changed in a single edit call (0 disables the cap).',
      'profiles.field.block_shell_mutation.title': 'Block file edits via shell',
      'profiles.field.block_shell_mutation.desc': 'Prevent shell commands from rewriting files directly so edits stay auditable.',
      'profiles.edit_mode.acp_native': 'Engine native',
      'profiles.edit_mode.fuzzy_4stage': 'Flexible match (4-stage)',
      'profiles.edit_mode.hashline': 'Line-hash anchored',
      'profiles.edit_mode.v4a_apply_patch': 'Unified patch (v4a)',
      'profiles.edit_mode.read_only': 'Read-only (no edits)',
      'profiles.sec.context.title': 'Context & Memory',
      'profiles.sec.context.desc': 'Keep long sessions sharp by pruning stale tool outputs and handing off before the context window fills.',
      'profiles.field.handoff_pct.title': 'Context handoff threshold (%)',
      'profiles.field.handoff_pct.desc': 'Prompt a clean session handoff once context usage reaches this percentage (1–99).',
      'profiles.field.context_window_tokens.title': 'Context window budget (tokens)',
      'profiles.field.context_window_tokens.hint': '0 = engine default',
      'profiles.field.prune_turns.title': 'Prune tool output after turns',
      'profiles.field.prune_turns.desc': 'Compact older tool outputs after this many turns (0 disables pruning).',
      'profiles.field.max_skills.title': 'Max active skills',
      'profiles.field.max_skills.desc': 'Maximum number of skill guides loaded simultaneously in a session.',
      'profiles.field.prefix_sharing.title': 'Share prompt prefix with subtasks',
      'profiles.field.prefix_sharing.desc': 'Reuse the parent session static prompt prefix in spawned subtasks to speed up KV caching.',
      'profiles.sec.tools.title': 'Tools & Output',
      'profiles.sec.tools.desc': 'Limit the exposed tool surface and keep noisy command output within readable bounds.',
      'profiles.field.tool_preset.title': 'Tool set',
      'profiles.field.tool_preset.desc': 'Choose between the full standard toolkit or a minimal low-distraction tool surface.',
      'profiles.field.tool_output_lines.title': 'Max tool output lines',
      'profiles.field.tool_output_lines.desc': 'Truncate individual tool outputs beyond this many lines (0 for unlimited).',
      'profiles.field.native_shell_fatal.title': 'Treat blocked native shell as fatal',
      'profiles.field.native_shell_fatal.desc': 'Immediately stop a turn if the model attempts a disallowed native shell call.',
      'profiles.tool_preset.standard': 'Standard',
      'profiles.tool_preset.minimal': 'Minimal',
      'profiles.sec.workflow.title': 'Workflow & Review',
      'profiles.sec.workflow.desc': 'Require upfront planning on larger edits, break error loops early, and set code review rigor.',
      'profiles.field.plan_above_files.title': 'Require plan above files',
      'profiles.field.plan_above_files.desc': 'Ask the model to outline a plan before touching more than this many files (0 disables).',
      'profiles.field.replan_errors.title': 'Replan after repeated errors',
      'profiles.field.replan_errors.desc': 'Trigger a fresh approach after hitting the same error this many times (0 disables).',
      'profiles.field.review_strictness.title': 'Review strictness',
      'profiles.field.review_strictness.desc': 'How strictly cross-model verification gates inspect changes before completion.',
      'profiles.field.middleware.title': 'Active middleware',
      'profiles.field.middleware.desc': 'Optional processing hooks enabled for turns using this profile.',
      'profiles.review.standard': 'Standard',
      'profiles.review.strict': 'Strict',
      'profiles.review.mandatory': 'Mandatory',
      'profiles.sec.advanced.title': 'Engine Passthrough & Prompt Overlay',
      'profiles.sec.advanced.desc': 'Low-level reasoning trace, caching hints, and custom static or dynamic prompt instructions.',
      'profiles.field.reasoning_mode.title': 'Reasoning trace retention',
      'profiles.field.reasoning_mode.desc': 'How prior model thinking blocks are passed back on subsequent turns.',
      'profiles.field.cache_hint.title': 'Prompt cache strategy',
      'profiles.field.cache_hint.desc': 'Hint style sent to the engine for KV cache reuse.',
      'profiles.field.force_tool_auto.title': 'Force automatic tool choice',
      'profiles.field.force_tool_auto.desc': 'Always send tool_choice=auto to avoid engine-specific forced tool loops.',
      'profiles.field.disable_native_tools.title': 'Disable engine built-in tools',
      'profiles.field.disable_native_tools.desc': 'Route all file and command work exclusively through Ace Lab MCP tools.',
      'profiles.field.static_prefix.title': 'Static prefix addendum',
      'profiles.field.static_prefix.desc': 'Appended to the cacheable system prefix at session start.',
      'profiles.field.dynamic_tail.title': 'Dynamic tail re-anchor',
      'profiles.field.dynamic_tail.desc': 'Injected near the latest user turn. Allowed placeholders: {project_monograms}, {worktree_path}, {target_paths}, {gate_names}, {remaining_strikes}.',
      'profiles.reasoning.preserve_all': 'Keep all traces',
      'profiles.reasoning.purge_on_user_turn': 'Clear on new user turn',
      'profiles.reasoning.none': 'Disabled',
      'profiles.cache.implicit_prefix': 'Automatic prefix cache',
      'profiles.cache.explicit_breakpoints': 'Explicit cache breakpoints',
      'profiles.engines.title': 'Configured Engines',
      'profiles.engines.empty': 'No engines configured.',
      'profiles.engines.command': 'Command',
      'profiles.engines.steer': 'Mid-turn steer',
      'profiles.engines.queue_only': 'Queue only',
      'profiles.engines.fork': 'Session fork',
      'profiles.engines.load': 'Session reload',
      'profiles.engines.hook': 'Pre-tool hook',
      'profiles.engines.supported': 'Supported',
      'profiles.engines.unsupported': 'Not supported',
      'profiles.audits.title': 'Role Compatibility Audits',
      'profiles.audits.empty': 'No role audits available.',
      'profiles.audits.passed': 'Passed',
      'profiles.audits.warning': 'Warning',
      'profiles.audits.no_warnings': 'Engine capabilities match profile requirements.',
      'profiles.overrides.title': 'Active Feature Slot Overrides',
      'profiles.overrides.none': 'All feature slots are using config defaults.',
      'knowledge.epoch.pill': 'Epoch #{n}',
      'knowledge.consolidate_now': 'Consolidate Now',
      'knowledge.consolidating': 'Consolidating…',
      'knowledge.consolidate_started': 'Consolidation started in background',
      'knowledge.consolidate_already_running': 'Consolidation is already running in background',
      'knowledge.consolidating_batch': 'Consolidating ({batch}/{total})…',
      'knowledge.consolidate_done_toast': 'Consolidation complete (Epoch #{epoch}): {approved} applied, {rejected} rejected, {deferred} deferred, {macros} macros, {archived} archived',
      'knowledge.consolidate_failed': 'Consolidation failed',
      'knowledge.adjudication.auto_applied': 'Auto-Applied',
      'knowledge.adjudication.critic_pass': 'Critic Pass',
      'knowledge.adjudication.deferred_dirty': 'Deferred (Dirty Repo)',
      'knowledge.adjudication.deferred_human': 'Deferred (Human Review)',
      'knowledge.adjudication.auto_rejected': 'Auto-Rejected',
      'knowledge.adjudication.score': 'Score {score}',
      'knowledge.adjudication.rationale_label': 'Adjudication rationale',
      'knowledge.adjudication.guard_label': 'Guard',
      'knowledge.adjudication.retry_after': 'Retry after {time}',
      'knowledge.adjudication.actor.auto_critic': 'Auto Critic',
      'knowledge.adjudication.actor.human': 'Human',
      'knowledge.items.active_title': 'Active Knowledge Items',
      'knowledge.items.active_empty': 'No tracked active knowledge items in this scope yet.',
      'knowledge.items.archived_title': 'Archived Knowledge',
      'knowledge.items.archived_empty': 'No archived knowledge items in this scope.',
      'knowledge.items.show_archived': 'Show Archived ({count})',
      'knowledge.items.hide_archived': 'Hide Archived ({count})',
      'knowledge.items.pinned_badge': 'Pinned',
      'knowledge.items.pin': 'Pin',
      'knowledge.items.unpin': 'Unpin',
      'knowledge.items.archive': 'Archive',
      'knowledge.items.restore': 'Restore',
      'knowledge.items.pinned_toast': 'Knowledge item pinned',
      'knowledge.items.unpinned_toast': 'Knowledge item unpinned',
      'knowledge.items.archived_toast': 'Knowledge item archived',
      'knowledge.items.restored_toast': 'Knowledge item restored',
      'knowledge.items.stats_hits': 'Hits {hits}/{opps}',
      'knowledge.items.stats_injects': 'Injects {n}',
      'knowledge.items.stats_helpful': 'Helpful {n}',
      'knowledge.items.stats_harmful': 'Harmful {n}',
      'knowledge.items.created_epoch': 'Created Epoch #{n}',
      'knowledge.items.last_hit_epoch': 'Last hit Epoch #{n}',
      'knowledge.items.archive_reason_label': 'Archive reason',
      'knowledge.items.kind.always_on_fact': 'Always-on fact',
      'knowledge.items.kind.path_gated_fact': 'Path-gated fact',
      'knowledge.items.kind.always_on_rule': 'Always-on rule',
      'knowledge.items.kind.path_gated_rule': 'Path-gated rule',
      'knowledge.items.kind.skill': 'Skill',
      'knowledge.items.kind.tool_macro': 'Tool macro',
      'knowledge.items.origin.manual': 'Manual',
      'knowledge.items.origin.config': 'Config',
      'knowledge.items.origin.human_approved': 'Human approved',
      'knowledge.items.origin.auto_adjudicated': 'Auto-adjudicated',
      'knowledge.items.origin.auto_macro': 'Auto-mined',
      'knowledge.items.reason.human_archived': 'Archived by user',
      'knowledge.items.reason.idle_pruned': 'Idle epoch pruned',
      'knowledge.items.reason.dead_path': 'Target path removed',
      'knowledge.items.reason.superseded': 'Superseded by newer item',
      'knowledge.items.reason.harmful_feedback': 'Harmful feedback',
      'knowledge.tab.macros': 'Macros',
      'knowledge.metric.active_macros': 'Active macros',
      'knowledge.macros.active_title': 'Active Macros',
      'knowledge.macros.active_empty': 'No active macros in this scope. Project gate:* macros and mined auto-* macros appear here.',
      'knowledge.macros.archived_title': 'Archived Macros',
      'knowledge.macros.archived_empty': 'No archived macros in this scope.',
      'knowledge.macros.show_archived': 'Show Archived Macros ({count})',
      'knowledge.macros.hide_archived': 'Hide Archived Macros ({count})',
      'knowledge.macros.badge_gate': 'Gate',
      'knowledge.macros.badge_auto': 'Auto-Mined',
      'knowledge.macros.badge_custom': 'Custom',
      'knowledge.macros.badge_readonly': 'Read-only',
      'knowledge.macros.runner': 'Runner: {runner}',
      'knowledge.macros.runs': 'Runs: {runs}',
      'knowledge.macros.run_stats': 'Runs {runs} ({ok} ok / {fail} fail)',
      'knowledge.macros.last_used_epoch': 'Last used Epoch #{n}',
      'knowledge.macros.pinned_toast': 'Macro pinned',
      'knowledge.macros.unpinned_toast': 'Macro unpinned',
      'knowledge.macros.archived_toast': 'Macro archived',
      'knowledge.macros.restored_toast': 'Macro restored',
      'settings.learning.group_title': 'Knowledge & Autonomous Learning',
      'settings.learning.auto_adjudicate.label': 'Auto-adjudicate proposals',
      'settings.learning.auto_adjudicate.desc': 'Let the reviewer critic automatically approve or reject pending knowledge proposals during consolidation.',
      'settings.learning.full_auto_consolidate.label': 'Full autonomous consolidation (no manual review)',
      'settings.learning.full_auto_consolidate.desc': 'Let the agent adjudicate and apply or reject all knowledge proposals without deferring to manual confirmation (hard safety lints still enforced).',
      'settings.learning.auto_macro_synthesis.label': 'Auto-synthesize tool macros',
      'settings.learning.auto_macro_synthesis.desc': 'Automatically mine recurring command sequences into reusable auto-* tool macros during consolidation.',
      'settings.learning.prune_idle_epochs.label': 'Idle epoch prune threshold',
      'settings.learning.prune_idle_epochs.desc': 'Archive unused unpinned knowledge after this many idle epochs (0 inherits daemon default; 10–1000).',
      'settings.learning.prune_idle_epochs.inherit': 'Daemon default (inherit)',
      'settings.learning.prune_idle_epochs.overridden': 'Overridden: {val} epochs · 0 = inherit daemon default',
      'settings.learning.prune_idle_epochs.unit': 'epochs',
      'settings.learning.prune_idle_epochs.invalid': 'Enter 0 (inherit daemon default) or an integer between 10 and 1000 epochs.',
      'swarm.title': 'Swarm',
      'swarm.subtitle': 'Parallel read-only lens execution, live progress, and verified consensus findings.',
      'swarm.refresh': 'Refresh',
      'swarm.empty': 'No swarm runs yet. Start a read-only swarm from Chat to inspect parallel lenses and consensus findings.',
      'swarm.runs_list_title': 'Swarm Runs',
      'swarm.runs_aria': 'Swarm runs',
      'swarm.origin_chat': 'Origin Chat',
      'swarm.cancel': 'Cancel',
      'swarm.delete': 'Delete',
      'swarm.steer': 'Steer',
      'swarm.steer_placeholder': 'Steer active swarm members…',
      'swarm.steer_aria': 'Steer active swarm members',
      'swarm.metric_members_quorum': 'Members / Quorum',
      'swarm.metric_est_cost': 'Est. Cost',
      'swarm.metric_cache_hit': 'Cache Hit',
      'swarm.quorum_fmt': '{done}/{total} (quorum {quorum})',
      'swarm.members_heading': 'Members',
      'swarm.members_loading': 'Loading member details…',
      'swarm.cancel_member': 'Cancel Member',
      'swarm.role_anchor': 'ANCHOR',
      'swarm.role_lens': 'LENS',
      'swarm.iso_blind': 'blind',
      'swarm.iso_shared_board': 'shared_board',
      'swarm.anchor_adjudicated': 'anchor adjudicated',
      'swarm.drift_default': 'Workspace drifted during swarm run.',
      'swarm.findings_heading': 'Consensus Findings',
      'swarm.findings_pending': 'Consensus findings will appear here once synthesized.',
      'swarm.findings_empty': 'No consensus findings reported.',
      'swarm.finding_untitled': '(untitled finding)',
      'swarm.finding_members': 'Members: {list}',
      'swarm.finding_suggested_fix': 'Suggested fix',
      'swarm.rejected_heading': 'Rejected Findings',
      'swarm.rejected_empty': 'No rejected findings.',
      'swarm.entries_heading': 'Board Entries',
      'swarm.entries_empty': 'No board entries recorded.',
      'swarm.notes_heading': 'Notes & Open Questions',
      'swarm.notes_sub': 'Notes',
      'swarm.open_questions_sub': 'Open Questions',
      'swarm.notes_empty': 'No notes or open questions.',
      'swarm.member_tools': '{n} tools',
      'swarm.member_tokens': 'in {in} · out {out}',
      'swarm.member_cache': 'cache {pct}%',
      'swarm.thinking_prefix': '[thinking]',
      'swarm.inline_members': '{done}/{total} members',
      'swarm.inline_verified': '{n} verified',
      'swarm.inline_verified_ratio': '{verified}/{total} verified',
      'swarm.open_swarm': 'Open Swarm',
      'swarm.status.queued': 'queued',
      'swarm.status.running': 'running',
      'swarm.status.adjudicating': 'adjudicating',
      'swarm.status.synthesizing': 'synthesizing',
      'swarm.status.done': 'done',
      'swarm.status.partial_done': 'partial_done',
      'swarm.status.failed': 'failed',
      'swarm.status.timed_out': 'timed_out',
      'swarm.status.canceled': 'canceled',
      'swarm.verify.confirmed': 'confirmed',
      'swarm.verify.verified': 'verified',
      'swarm.verify.unverified': 'unverified',
      'swarm.verify.refuted': 'refuted',
      'swarm.verify.snippet_mismatch': 'snippet_mismatch',
      'swarm.verify.file_missing': 'file_missing',
      'swarm.entry_kind.finding': 'finding',
      'swarm.entry_kind.note': 'note',
      'swarm.entry_kind.question': 'question',
      'swarm.entry_kind.answer': 'answer',
      'swarm.entry_kind.claim': 'claim',
      'swarm.entry_kind.adjudication': 'adjudication',
      'swarm.kind.explore': 'explore',
      'swarm.kind.plan': 'plan',
      'swarm.kind.review': 'review',
      'swarm.kind.custom': 'custom',
      'swarm.preset.explore': 'explore',
      'swarm.preset.plan': 'plan',
      'swarm.preset.review': 'review',
      'swarm.preset.final_review': 'final_review',
      'swarm.toast.canceled': 'Swarm run canceled',
      'swarm.toast.member_canceled': 'Swarm member canceled',
      'swarm.toast.steered': 'Steer sent to swarm',
      'swarm.toast.updated': 'Swarm updated',
      'swarm.toast.control_failed': 'Swarm control failed',
      'swarm.toast.deleted': 'Swarm run deleted',
      'swarm.toast.delete_failed': 'Failed to delete swarm run',
      'swarm.toast.enter_steer': 'Enter steer guidance first',
      'swarm.toast.load_failed': 'Failed to load swarms',
      'swarm.toast.refresh_failed': 'Failed to refresh swarms',
      'swarm.toast.detail_failed': 'Failed to load swarm detail',
      'swarm.toast.open_session_failed': 'Failed to open session',
      'rewind.title': 'Rewind',
      'rewind.title_turn': 'Rewind to Turn #{turn}',
      'rewind.no_checkpoints': 'No checkpoints recorded for this session.',
      'rewind.side_session_disabled': 'Rewind is unavailable for side sessions.',
      'rewind.turn_label': 'Checkpoint turn',
      'rewind.turn_item': 'Turn #{turn}',
      'rewind.preview_heading': 'Preview (dry run)',
      'rewind.preview_loading': 'Running preview…',
      'rewind.preview_error': 'Preview failed: {message}',
      'rewind.affected_files': 'Affected files',
      'rewind.agent_untracked': 'Agent-created untracked files',
      'rewind.preserved_untracked': 'Preserved untracked files',
      'rewind.skipped_paths': 'Skipped paths (not restored)',
      'rewind.none': 'None',
      'rewind.mode_heading': 'Rewind mode',
      'rewind.mode_code_only': 'Code Only',
      'rewind.mode_code_only_desc': 'Restore workspace files from the checkpoint only; conversation context is untouched.',
      'rewind.mode_both': 'Restore Both',
      'rewind.mode_both_desc': 'Stop the active worker, restore files, and replay pruned turns into a fresh session.',
      'rewind.mode_context_only': 'Context Only',
      'rewind.mode_context_only_desc': 'Rewind conversation context only; workspace files are untouched.',
      'rewind.run_btn': 'Run Rewind',
      'rewind.close': 'Close',
      'rewind.target_turn': 'Target checkpoint turn',
      'rewind.turn_option': 'Turn #{turn}',
      'rewind.turn_option_title': 'Preview rewind to turn #{turn}',
      'rewind.modes_aria': 'Rewind mode',
      'rewind.both_hint': 'Restore Code and Context stops the active ACP worker and replays pruned turns into a fresh session.',
      'route.session_missing_toast': 'That session is no longer available — opened the most recent one instead.',
      'route.swarm_missing_toast': 'That swarm run is no longer available — opened the most recent one instead.',
      'route.flow_missing_toast': 'That flow run is no longer available.',
      'route.profile_missing_toast': 'That profile is no longer available — opened the default profile instead.',
      'route.file_missing_toast': 'That workspace file could not be opened.',
      'route.hydrate_failed': 'Failed to hydrate',
      'shortcut.project_toast': 'Alt+{key} → Project {code}',
      'common.copy_unavailable': 'Copy unavailable',
      'modal.close_aria': 'Close modal',
      'modal.access_token_aria': 'Access token',
      'modal.auth_token_required': 'Access token is required.',
      'modal.auth_failed': 'Authentication failed',
      'modal.select_flow_run_first': 'Select a flow run first',
      'modal.flow_cancelled': 'Cannot add nodes to a cancelled flow run',
      'modal.advanced_json_empty': 'Advanced JSON payload cannot be empty.',
      'modal.target_flow_run_required': 'Target flow run ID is required.',
      'modal.invalid_json': 'Invalid JSON: {detail}',
      'modal.advanced_json_not_object': 'Advanced JSON payload must be a JSON object.',
      'modal.flow_title_required': 'Flow title is required.',
      'modal.invalid_flow_dag': 'Invalid Flow DAG configuration.',
      'modal.nodes_added_toast': 'Nodes added to flow',
      'modal.flow_started_toast': 'Flow DAG started',
      'modal.flow_title_placeholder': 'Short flow title…',
      'modal.node_title_placeholder': 'Node title…',
      'modal.node_title_aria': 'Node {index} title',
      'modal.node_id_aria': 'Node {index} ID',
      'modal.remove_node_aria': 'Remove node {index}',
      'files.close_aria': 'Close workspace files',
      'files.filter_placeholder': 'Filter current directory…',
      'files.filter_aria': 'Filter files',
      'files.select_session_toast': 'Select a session first to view workspace files',
      'files.list_failed': 'Failed to list files',
      'files.open_failed': 'Failed to open file',
      'menu.model_section': 'MODEL',
      'menu.reasoning_effort_section': 'REASONING EFFORT',
      'menu.copied_code_block': 'Copied code block',
      'menu.copied_markdown': 'Copied Markdown',
      'menu.copied_plain': 'Copied plain text',
      'menu.exported_thread_toast': 'Exported thread Markdown to clipboard',
      'markdown.file_link_title': 'Open {path}',
      'markdown.copy': 'Copy',
      'markdown.copied': 'Copied',
      'markdown.copy_failed': 'Copy unavailable',
      'markdown.clipboard_unavailable': 'Clipboard unavailable',
      'new_session.draft_meta': 'draft',
      'new_session.saved_drafts': 'SAVED DRAFTS',
      'new_session.quick_start': 'QUICK START (LAZY DRAFT)',
      'new_session.general_scratch': 'General · Scratch',
      'new_session.one_click': '1-click',
      'new_session.recent_projects': 'RECENT PROJECTS (MRU)',
      'session.rename': 'Rename session…',
      'session.rewind': 'Rewind checkpoint…',
      'session.compact_handoff': 'Compact & handoff',
      'session.export_md': 'Export Markdown',
      'session.unarchive': 'Unarchive session',
      'session.archive': 'Archive session',
      'session.delete': 'Delete session',
      'session.unattended_auto': 'Unattended Auto',
      'workers.quota_cache': '24h cache {pct}%',
      'workers.quota_fallback': 'fallback → {target}',
      'workers.quota_limit': 'limit reached',
      'workers.quota_warn': 'quota warn',
      'workers.quota_buckets': 'QUOTA BUCKETS',
      'workers.swarms': 'Swarms',
      'workers.stop_all': 'Stop All ({count})',
      'workers.confirm_stop_all': 'Confirm Stop All ({count})',
      'modal.cancel': 'Cancel',
      'side.reset_title': 'Reset side session conversation',
      'side.model_settings_title': 'Configure Side Session model in Settings',
      'side.stop_aria': 'Stop side session',
      'side.stop': 'Stop',
      'side.send_aria': 'Send to side session',
      'side.loading': 'Loading…',
      'side.retry': 'Retry',
      'side.state_thinking': 'Thinking…',
      'side.state_streaming': 'Streaming…',
      'side.state_working': 'Working…',
      'side.starting_turn': 'Starting turn…',
      'side.thought': 'Thought',
      'side.input_placeholder_ctrl': 'Ask a read-only question (Ctrl+Enter to send)…',
      'side.hint_ctrl': 'Ctrl+Enter to send · Read-only',
      'side.hint_enter': 'Enter to send · Shift+Enter newline · Read-only',
      'side.input_aria': 'Side session message input',
      'side.reset_toast': 'Side session reset',
      'side.stopped_toast': 'Side session stopped',
      'chat.unattended_summary': 'Unattended · {count} autonomous decisions logged',
      'chat.rewind_checkpoint': 'Rewind checkpoint',
      'chat.tool_explored': 'Explored {targets}',
      'chat.tool_io_diff': 'Unified Diff',
      'chat.tool_io_input': 'Command / Input',
      'chat.tool_io_output': 'Output',
      'chat.tool_no_payload': 'No payload captured.',
      'chat.sending': 'Sending…',
      'chat.send_failed': 'Failed: {detail}',
      'chat.request_error': 'Request error',
      'chat.retry': 'Retry',
      'chat.dismiss_failed_aria': 'Dismiss failed message',
      'chat.draft_saved': 'Auto-saved to Drafts',
      'chat.save_draft': 'Save Draft',
      'chat.discard': 'Discard',
      'chat.no_session_title': 'No session selected',
      'chat.no_session_sub': 'Pick a session from the sidebar or click + New to start a General or project-scoped chat.',
      'chat.loading_earlier': 'Loading earlier messages…',
      'chat.load_earlier': 'Load earlier messages',
      'chat.copy_markdown': 'Copy Markdown',
      'chat.more_turn_actions': 'More turn actions',
      'chat.queued_badge': 'QUEUED',
      'chat.cancel_queued': 'Cancel queued prompt',
      'chat.mode_ask': 'Ask',
      'chat.mode_act': 'Act',
      'chat.stopping': 'Stopping…',
      'chat.stop': 'Stop',
      'chat.steer': 'Steer',
      'chat.more_send_options': 'More send options',
      'chat.queue_next': 'Queue next',
      'flow.copy_branch': 'Copy git branch',
      'flow.copy_worktree': 'Copy worktree path',
      'flow.command': 'Command',
      'flow.selection_rubric': 'Selection Rubric',
      'flow.copy': 'Copy',
      'flow.open_chat': 'Open Chat',
      'flow.cancel': 'Cancel',
      'flow.steer_placeholder': 'Steer running node…',
      'flow.steer': 'Steer',
      'flow.ack': 'Ack',
      'flow.retry': 'Retry',
      'flow.skip': 'Skip',
      'flow.skip_cancel': 'Skip / Cancel',
      'flow.close_inspector': 'Close node inspector',
      'knowledge.reflect_keep_base_short': 'Reflect complete: KEEP_BASE',
      'profiles.field.handoff_pct.invalid': 'Context handoff threshold must be an integer between 1 and 99.',
      'profiles.field.context_window_tokens.invalid': 'Context window budget must be 0 or a positive integer number of tokens.',
      'settings.concurrency.overridden': 'Overridden',
      'settings.slot.reset_short': 'Reset',
      'settings.retention.count_value': '{n} {unit}',
      'settings.quota_buckets.group_title': 'Quota Buckets',
      'settings.quota_buckets.empty': 'No quota bucket telemetry available.',
      'settings.quota_buckets.blocked': 'Exhausted',
      'settings.quota_buckets.warning': 'Warning',
      'settings.quota_buckets.ok': 'Healthy',
      'settings.quota_buckets.soft_fallback': 'soft-fallback',
      'settings.quota_buckets.fallback': 'Fallback',
      'settings.quota_buckets.cache_24h': '24h Cache',
      'settings.quota_buckets.daily': 'Daily spend',
      'settings.quota_buckets.rolling_24h': 'Rolling 24h',
      'settings.quota_buckets.monthly': 'Monthly cycle',
      'settings.quota_buckets.cache_hit': '24h cache hit',
      'settings.loading': 'Loading…',
      'settings.slot.default_prefix': 'Default: {val}',
      'settings.send_key.enter_short': 'Enter',
      'settings.send_key.ctrl_enter_short': 'Ctrl+Enter',
      'settings.notify_test_short': 'Test',
      'settings.plugins.cap.jobs': 'Jobs',
      'settings.system.enabled': 'Enabled',
      'settings.system.disabled': 'Disabled',
      'settings.system.attached': 'Attached',
      'settings.system.not_attached': 'Not attached',
      'settings.system.quota_mode': 'Quota mode',
      'settings.system.auth_enabled': 'Access token auth',
      'settings.system.archive_attached': 'Archive database',
      'settings.system.disallow_models': 'Disallowed model rules',
      'settings.reset.armed_announce': 'Reset armed. Click Confirm reset within 3 seconds to reset all settings, or press Escape to cancel.',
      'settings.nav_aria': 'Settings sections',
      'settings.models_scope': 'Applies to new sessions, unsent drafts, and upcoming runs. Active sessions keep their current model.',
      'settings.agent_language.scope_desc': 'Applies to interactive chat prose; code, commits, and autonomous Flow workers stay unaffected.',
      'settings.system.ops_title': 'Operations & Inspector',
      'settings.retention.invalid_range_unit': 'Enter a whole number between {min} and {max} {unit}.',
      'swarm.history_label': 'Swarm runs',
      'a11y.workspace_status': 'Workspace Status',
      'a11y.primary_nav': 'Primary Navigation',
      'a11y.mobile_nav': 'Mobile Navigation',
      'top.workers_status': 'Active Workers and System Status',
      'top.workers_quota': 'Workers and Quota',
      'nav.sessions_projects': 'Sessions and Projects',
      'nav.chat_workspace': 'Chat Workspace',
      'sidebar.resize': 'Resize sidebar',
      'resizer.drag_reset': 'Drag to resize · Double-click to reset',
      'chat.switch_project_session': 'Switch Project or Session',
      'chat.session_menu': 'Session menu',
      'composer.phone_menu': 'Attach, Mode, Model, Unattended',
      'composer.phone_meta': 'Non-default mode or model',
      'composer.mode_toggle': 'Toggle execution mode (Ask or Act)',
      'composer.mode_toggle_title': 'Click anywhere to switch between Ask and Act',
      'composer.model_switch': 'Switch model profile',
      'composer.effort_select': 'Select reasoning effort',
      'composer.unattended_off': 'Turn off Unattended mode',
      'files.resize': 'Resize workspace file viewer',
      'files.panel_aria': 'Workspace Files',
      'side_session.resize': 'Resize side session',
      'side_session.panel_aria': 'Side Session',
      'flow.inspector_resize': 'Resize node inspector',
      'flow.inspector_aria': 'Node Inspector',
      'handoff.gate_evidence_no_ui': 'GATE EVIDENCE (NO-UI)',
      'handoff.alt_before_capture': 'Before capture {viewport}',
      'handoff.alt_after_capture': 'After capture {viewport}',
      'handoff.no_image_blob': 'No image blob',
      'handoff.open_lightbox_full': 'Open full-screen comparison lightbox',
      'handoff.before_label': 'BEFORE · {viewport}',
      'handoff.after_label_diff': 'AFTER · {viewport} ({diff} diff)',
      'handoff.page_alt': 'Page {n}',
      'handoff.page_of': 'Page {n} / {total}',
      'handoff.open_gallery_lightbox': 'Open gallery lightbox',
      'handoff.show_remaining_captures': 'Show remaining {count} capture(s)',
      'handoff.expand': 'Expand',
      'handoff.open_sweep_lightbox': 'Open sweep lightbox',
      'handoff.top_anomaly_highlights': 'Top anomaly highlights: {shown} / {total}',
      'handoff.dom_invariants_pass': 'DOM invariants PASS',
      'handoff.dom_violations': '{count} DOM violation(s)',
      'handoff.vlm_prefix': 'VLM: {verdict}',
      'handoff.inspect_changed_files': 'Inspect Changed Files',
      'handoff.quote_to_composer': 'Quote to Composer',
      'handoff.evidence_action_needed': 'VISUAL EVIDENCE · ACTION NEEDED',
      'handoff.evidence_check': 'VISUAL EVIDENCE · {check}',
      'handoff.badge_privileged': 'Privileged / destructive',
      'handoff.badge_standard': 'Standard command',
      'handoff.copy': 'Copy',
      'handoff.probe_details': 'Probe Details (Read-Only)',
      'handoff.inspect': 'Inspect',
      'handoff.probe_tag': ' · Probe',
      'handoff.answered_consumed': 'Answered (single-use CAS consumed)',
      'handoff.submitting': 'Submitting reply / running probe…',
      'handoff.probe_countdown': 'Sending & running verify_probe in 2.5s: "{text}"',
      'handoff.cancel': 'Cancel',
      'handoff.other_reply': 'Other reply',
      'handoff.free_input_placeholder': 'Describe status or paste error log (card: {card})',
      'handoff.free_input_aria': 'Handoff free-text reply',
      'handoff.send': 'Send',
      'handoff.alt_before': 'Before',
      'handoff.alt_after': 'After',
      'handoff.alt_before_layer': 'Before layer',
      'handoff.alt_after_layer': 'After layer',
      'handoff.alt_diff_highlight': 'Diff highlight',
      'handoff.no_image': 'No image',
      'handoff.new_surface': 'new_surface',
      'handoff.no_raster_images': 'No raster images available for slider comparison.',
      'handoff.slider_aria': 'Before After comparison slider',
      'handoff.slider_readout': '{after}% After / {before}% Before',
      'handoff.diff_highlight_summary': 'Diff highlight · {viewport} · {pct} changed pixels',
      'handoff.no_diff_heatmap': 'No diff heatmap blob persisted.',
      'handoff.filmstrip_aria': 'Evidence captures',
      'handoff.capture_n': 'Capture {n}',
      'handoff.lightbox_title': 'Visual Evidence ({viewport}{count})',
      'handoff.close_modal': 'Close modal',
      'handoff.mode_side_by_side': 'Side-by-Side',
      'handoff.mode_slider': 'Slider',
      'handoff.mode_diff': 'Diff Highlight',
      'handoff.quoted_toast': 'Quoted {hash} into composer',
      'review_pins.tray_title': 'Review Pins ({count})',
      'review_pins.send_batch_steer': 'Send Batch Steer',
      'review_pins.sending': 'Sending…',
      'review_pins.clear_all': 'Clear all',
      'review_pins.remove_pin': 'Remove pin',
      'review_pins.kind_diff': 'Diff',
      'review_pins.kind_visual': 'Visual',
      'review_pins.add_pin': 'Add pin',
      'review_pins.cancel': 'Cancel',
      'review_pins.comment_placeholder': 'Add review comment for this pin…',
      'review_pins.comment_aria': 'Review pin comment',
      'review_pins.pin_line_aria': 'Pin line {line} for review comment',
      'review_pins.pin_range_label': 'Pinning {path} L{start}–L{end}',
      'review_pins.pin_single_label': 'Pinning {path} L{start}',
      'review_pins.pin_capture': 'Pin Comment',
      'review_pins.pin_violation': 'Pin',
      'review_pins.pin_visual_label': 'Pinning visual evidence ({target})',
      'review_pins.added_toast': 'Pinned review comment ({count})',
      'review_pins.sent_toast': 'Sent {count} review pin(s) as Steer',
      'review_pins.err_empty_comment': 'Enter a review comment before adding a pin.',
      'review_pins.err_max_pins': 'Maximum of {max} review pins reached.',
      'review_pins.err_max_bytes': 'Batch steer payload exceeds the {max_kib} KiB limit.',
      'review_pins.err_no_session': 'Select an active session before sending review pins.',
      'review_pins.err_no_pins': 'No review pins queued.',
      'review_pins.err_send_failed': 'Batch steer failed ({error}); pins retained.',
      'handoff.copied_command': 'Copied command',
      'handoff.probe_canceled_toast': 'verify_probe canceled',
      'handoff.probe_result_toast': 'Probe {status} (exit {code})',
      'handoff.dispatch_failed_toast': 'Handoff reply saved; dispatch failed: {error}',
      'handoff.reply_sent_toast': 'Handoff reply sent (CAS consumed)',
      'handoff.refresh_failed_toast': 'Failed to refresh session state',
      'handoff.session_busy': 'Session is busy',
      'handoff.already_consumed': 'Already consumed (409 CAS conflict)',
      'handoff.reply_failed': 'Handoff reply failed',
      'chat.flow_retry': 'Retry',
      'chat.flow_ack': 'Ack',
      'chat.inline_cancel': 'Cancel',
      'chat.flow_canvas': 'Canvas',
      'chat.flow_infra_error': 'INFRA ERROR',
      'chat.flow_failed': 'FAILED',
      'chat.flow_wave': 'FLOW WAVE {wave}/{total} · {status}',
      'chat.tool_status_running': 'running',
      'chat.tool_status_done': 'done',
      'chat.tool_status_failed': 'failed',
      'chat.analyzing_workspace': 'Analyzing workspace…',
      'chat.starting_reasoning': 'Starting reasoning trace…',
      'chat.starting_turn': 'Starting turn…',
      'chat.flow_progress_updated': 'Flow progress updated',
      'chat.unattended_empty': 'Reversible autonomous decisions will be logged here automatically.',
      'chat.unattended_pill': 'Auto',
      'chat.unattended_suffix': ' · Auto',
      'chat.remove_attachment': 'Remove attachment',
      'chat.queue_next_aria': 'Queue Next',
      'chat.draft_lazy_badge': '{project} (Lazy draft)',
      'chat.draft_scoped_project': 'Draft scoped to {project}. Sending the first message creates the session and allocates its workspace.',
      'chat.draft_projectless': 'Draft projectless [GN] General chat. Sending the first message creates an isolated scratch workspace; promote it to any project later.',
      'chat.queued_engine_toast': 'Engine queued prompt for next turn',
      'chat.queued_toast': 'Prompt queued for next turn',
      'chat.send_failed_err': 'Send failed',
      'chat.mode_ask_toast': 'Ask mode (read-only · KV preserved)',
      'chat.mode_act_toast': 'Act mode (KV preserved)',
      'chat.unattended_on_toast': 'Unattended Auto ON',
      'chat.unattended_off_toast': 'Unattended Auto OFF',
      'chat.queued_cancelled_toast': 'Queued prompt cancelled',
      'chat.queued_dequeued_toast': 'Queued prompt already dequeued',
      'chat.queued_cancel_failed_toast': 'Failed to cancel queued prompt',
      'chat.queued_removed_toast': 'Queued prompt removed',
      'chat.effort_set_toast': 'Effort set to {effort}',
      'chat.draft_model_set_toast': 'Draft model set to {model}',
      'chat.model_unchanged_toast': 'Model unchanged (KV preserved)',
      'chat.model_switched_toast': 'Switched to {model} (prefix rebuilt)',
      'menu.queue_next_turn': 'Queue for next turn',
      'menu.attach_file': 'Attach file / screenshot',
      'menu.mode_toggle_aria': 'Toggle Ask or Act mode',
      'menu.model': 'Model',
      'menu.on': 'ON',
      'menu.off': 'OFF',
      'menu.effort_section': 'EFFORT',
      'menu.project_link_empty': 'Send the first message to materialize this draft session before linking or promoting repos.',
      'menu.promote_to': 'Promote to {project}',
      'menu.no_other_projects': 'No other projects configured.',
      'menu.apply_links': 'Apply links',
      'menu.turn_meta': 'Turn #{turn}',
      'menu.no_models': 'No models configured.',
      'menu.promote_general_label': 'PROMOTE GENERAL TO PROJECT',
      'menu.open_session': 'Open session',
      'menu.rename_session': 'Rename session…',
      'menu.toggle_unattended': 'Toggle Unattended',
      'menu.linked_repos': 'Linked repos…',
      'menu.promote_project': 'Promote to project…',
      'menu.stop_worker': 'Stop worker',
      'menu.copy_code_block': 'Copy code block',
      'menu.rewind_to_turn': 'Rewind to Turn #{turn}…',
      'menu.copy_markdown': 'Copy Markdown',
      'menu.copy_plain': 'Copy plain text',
      'menu.quote_composer': 'Quote to composer',
      'menu.export_thread_md': 'Export thread as Markdown',
      'menu.inspect_node_logs': 'Inspect node logs',
      'menu.open_agent_chat': 'Open agent chat',
      'menu.steer_running_node': 'Steer running node…',
      'menu.retry_node': 'Retry node',
      'menu.acknowledge': 'Acknowledge',
      'menu.cancel_node': 'Cancel node',
      'menu.skip_cancel': 'Skip / Cancel',
      'menu.confirm_delete': 'Confirm delete',
      'menu.zero_workers': '0 active workers running.',
      'menu.stat_warm': 'Warm',
      'menu.stat_quota': 'Quota',
      'menu.stat_leases': 'Leases: {count}',
      'menu.stopping': 'Stopping…',
      'menu.stop': 'Stop',
      'menu.session_archived_toast': 'Session archived',
      'menu.session_restored_toast': 'Session restored',
      'menu.reset_width_toast': 'Reset {label} width to {px}px',
      'menu.reset_inspector_height_toast': 'Reset inspector height to {px}px',
      'menu.reset_inspector_width_toast': 'Reset inspector width to {px}px',
      'menu.promoted_toast': 'Promoted to {project} ({imported} imported, {skipped} symlinks skipped)',
      'menu.pin_update_failed': 'Pin update failed',
      'sidebar.unattended_title': 'Unattended Auto',
      'sidebar.rename_aria': 'Rename session',
      'sidebar.draft_discarded_toast': 'Draft discarded',
      'sidebar.saved_drafts_toast': 'Saved to Drafts',
      'sidebar.renamed_toast': 'Renamed to "{title}"',
      'sidebar.links_updated_toast': 'Project links updated',
      'sidebar.cancelling_draft_toast': 'Cancelling draft session…',
      'sidebar.session_stopped_toast': 'Session stopped',
      'sidebar.stopped_workers_toast': 'Stopped {count} worker(s)',
      'sidebar.session_deleted_toast': 'Session deleted',
      'sidebar.rewind_completed_toast': 'Rewind ({mode}) completed',
      'sidebar.draft_scoped_toast': 'Draft scoped to project (lazy)',
      'sidebar.draft_general_toast': 'Draft [GN] General created (lazy)',
      'sidebar.handoff_completed_toast': 'Context handoff completed',
    },
    ja: {
      'nav.chat': 'チャット',
      'nav.flow': 'フロー',
      'nav.flow_dag': 'フロー DAG',
      'nav.swarm': 'スウォーム',
      'nav.ops': '運用',
      'nav.operations': '運用',
      'nav.ops_models': '運用・モデル',
      'nav.settings': '設定',
      'nav.settings_shortcut': '設定 (Ctrl+,)',
      'nav.sessions': 'セッション',
      'sidebar.new': '新規',
      'sidebar.new_session': '新規セッション',
      'sidebar.all_projects': 'すべてのプロジェクト',
      'sidebar.general': '全般',
      'sidebar.search_placeholder': '検索 (Ctrl+K)…',
      'sidebar.search_aria': 'セッションを検索',
      'sidebar.search_sessions_placeholder': 'セッションを検索…',
      'sidebar.clear_search': '検索をクリア',
      'sidebar.filter_project': 'プロジェクトで絞り込む',
      'sidebar.toggle_flow_sessions': 'フローワーカーセッションを表示切替',
      'sidebar.toggle_flow_sessions_title': 'フローが作成したワーカーセッションの表示・非表示を切り替え',
      'sidebar.flow_toggle_hidden_count': 'Flow +{count}',
      'sidebar.flow_toggle_off': 'Flow 非表示',
      'sidebar.flow_toggle_shown_count': 'Flow ({count})',
      'sidebar.flow_toggle_on': 'Flow 表示',
      'sidebar.needs_attention': '要対応',
      'sidebar.active_now': '実行中',
      'sidebar.recent': '最近',
      'sidebar.drafts': '下書き',
      'sidebar.results': '検索結果',
      'sidebar.draft_badge': '下書き',
      'sidebar.saved_draft': '保存済みの下書き',
      'sidebar.draft_plan_short': '計画 {rounds}',
      'sidebar.draft_impl_short': '実装 {rounds}',
      'sidebar.draft_auto_off': '手動',
      'sidebar.draft_linked_projects': '+{count} 連携',
      'sidebar.discard_draft': '下書きを削除',
      'sidebar.right_click_hint': '右クリックでメニュー表示',
      'sidebar.no_recent': '最近のセッションはありません。',
      'sidebar.no_matches': '一致するセッションがありません。',
      'sidebar.pinned': 'ピン留め',
      'sidebar.pin_session': 'セッションをピン留め',
      'sidebar.unpin_session': 'ピン留めを解除',
      'sidebar.draft_reply_badge': '書きかけ',
      'sidebar.status.three_strike_locked': '3ストライクでロック',
      'sidebar.status.locked': 'ロック中',
      'session.pinned_toast': 'セッションをピン留めしました',
      'session.unpinned_toast': 'ピン留めを解除しました',
      'session.rounds_btn': 'スウォーム回数',
      'session.rounds_btn_aria': 'スウォームのレビュー回数',
      'session.rounds_title': 'スウォームレビュー回数',
      'session.rounds_plan_label': '計画スウォーム',
      'session.rounds_impl_label': '実装スウォーム',
      'chat.files': 'ファイル',
      'chat.workspace_files': 'ワークスペースファイル',
      'chat.ask': 'Ask',
      'chat.act': 'Act',
      'chat.send': '送信',
      'chat.mode_toggle_aria': '実行モードを切替 (質問 / 実行)',
      'chat.input_placeholder': 'メッセージを入力、または画像を貼り付け…',
      'chat.input_placeholder_ctrl': 'メッセージを入力 (Ctrl+Enter で送信)…',
      'chat.lock.three_strike_title': '3ストライク編集ハードロック',
      'chat.lock.blocked_title': 'セッションロック中',
      'chat.lock.desc_with_summary': '{summary} (ストライク: {strikes})。ロック解除のガイダンスを入力してください。',
      'chat.lock.desc_blocked_with_summary': '{summary} ロック解除のガイダンスを入力してください。',
      'chat.lock.desc_default': '連続したゲート失敗により編集はロックされています (ストライク: {strikes})。ロック解除のガイダンスを入力してください。',
      'chat.lock.desc_blocked_default': 'セッションはロックされています。ロック解除のガイダンスを入力してください。',
      'chat.lock.input_placeholder': 'ロック解除のガイダンス…',
      'chat.lock.input_aria': 'ロック解除のガイダンス',
      'chat.lock.unlock_btn': 'ロック解除',
      'chat.lock.unlocking_btn': '解除中…',
      'chat.lock.enter_guidance_toast': 'ロック解除のガイダンスを入力してください',
      'chat.lock.cleared_three_strike_toast': '3ストライクロックを解除しました',
      'chat.lock.cleared_toast': 'セッションロックを解除しました',
      'chat.lock.err_busy': '実行中のセッションはロック解除できません。',
      'chat.lock.err_archived': 'アーカイブ済みのセッションはロック解除できません。',
      'chat.lock.err_not_blocked': 'このセッションはロックされていません。',
      'chat.jump_live': '最新の出力へ移動',
      'chat.trace_output_label': '途中出力',
      'chat.trace_working': '処理中…',
      'chat.trace_hide': '折りたたむ',
      'chat.trace_show': '展開',
      'chat.new_draft': '新しい下書き',
      'chat.select_session': 'セッションを選択または作成',
      'chat.side_session': 'サイド',
      'chat.side_session_aria': 'サイドセッション',
      'chat.side_session_title': 'サイドセッション',
      'chat.side_session_readonly': '参照専用',
      'chat.side_session_empty': 'このセッションやプロジェクト・Flow・Swarmの内容について質問できます。参照専用のため編集や作業は行いません。',
      'chat.side_session_no_session': 'セッションを選択または開始すると参照専用のサイドセッションを開けます。',
      'chat.side_session_placeholder': 'このセッションについて質問…',
      'chat.side_session_reset': 'リセット',
      'chat.side_session_quote_main': 'メイン入力欄へ転記',
      'chat.side_session_quoted_toast': 'メイン入力欄に転記しました',
      'chat.side_session_close': 'サイドセッションを閉じる',
      'session.copy_id': 'セッションIDをコピー',
      'session.copied_id': 'セッションIDをコピーしました',
      'session.compact': 'コンテキストを圧縮',
      'toast.compact_done': 'コンテキストを圧縮しました',
      'toast.compact_already': 'コンテキストは既に圧縮されています',
      'composer.aria': 'メッセージ入力',
      'composer.attach': 'ファイルを添付',
      'flow.new_flow': '新規フロー',
      'flow.create_flow': '新規 Flow DAG を作成',
      'flow.jump_now': '現在位置へ移動',
      'flow.no_runs': 'フロー実行なし',
      'flow.select_run': 'フロー実行を選択',
      'flow.filter_aria': 'フロートラックを絞り込む',
      'flow.filter_all': 'すべて',
      'flow.filter_active': '実行中',
      'flow.filter_failed': '失敗',
      'flow.cancel_run': '実行をキャンセル',
      'flow.quick_bar_aria': 'クイックフロー起動',
      'flow.quick_project_aria': 'クイック起動の対象プロジェクトを選択',
      'flow.quick_kind_aria': 'ノード実行種別',
      'flow.quick_kind_agent': 'Agent',
      'flow.quick_kind_exec': 'Exec',
      'flow.quick_placeholder_agent': '並列エージェントタスクを起動…',
      'flow.quick_placeholder_exec': 'プロジェクトでシェルコマンドを実行…',
      'flow.quick_input_aria': 'クイック起動のタスクまたはコマンド',
      'flow.quick_run': '実行',
      'flow.quick_run_aria': 'クイックフローを起動',
      'flow.dock_right': '右側にドック',
      'flow.dock_bottom': '下部にドック',
      'flow.add_node': 'ノード追加',
      'flow.follow_up_node': '後続ノード',
      'flow.copied': 'クリップボードにコピーしました',
      'flow.quick_empty': 'タスクまたはコマンドを入力してください',
      'flow.quick_started': 'フローを開始しました',
      'flow.inspector_title': 'ノード詳細',
      'flow.started': '開始時刻',
      'flow.duration': '所要時間',
      'flow.exit_code': '終了コード',
      'flow.strikes': 'ゲート失敗数',
      'flow.order': '完了順',
      'flow.branch': 'ブランチ',
      'flow.worktree': 'ワークツリー',
      'flow.upstream': '依存元',
      'flow.downstream': '依存先',
      'flow.prompt_command': 'プロンプト / コマンド',
      'flow.error': 'エラー',
      'flow.output_excerpt': '出力抜粋',
      'flow.review_verdict': 'レビュー判定',
      'flow.changed_files': '変更ファイル',
      'flow.recent_events': '最近のワーカーイベント',
      'flow.loading_details': 'ノード詳細を読み込み中…',
      'flow.origin_chat': '起動元チャット',
      'flow.modal_create_title': 'Flow DAG を作成して実行',
      'flow.modal_add_title': 'フローにノードを追加',
      'flow.modal_title_label': 'フロータイトル',
      'flow.modal_project_label': '対象プロジェクト',
      'flow.modal_presets_label': 'クイックプリセット',
      'flow.modal_depends_on': '依存元',
      'flow.modal_remove': '削除',
      'flow.modal_advanced_json': '詳細: カスタム マルチウェーブ DAG JSON',
      'flow.modal_run_btn': 'フローを実行',
      'flow.modal_add_btn': 'ノードを追加',
      'flow.preset_single': '単一エージェント',
      'flow.preset_parallel': '並列タスク (×2)',
      'flow.preset_impl_verify': '実装 + 検証',
      'flow.preset_exec_only': 'Exec のみ',
      'flow.empty_filtered': '{filter} のワークフローはありません。',
      'flow.empty_runs': 'フロー実行はまだありません。「新規フロー」からマルチウェーブ DAG を起動できます。',
      'flow.empty_nodes': 'フロー実行にノードがまだありません。',
      'flow.meta_summary': '{workflows} ワークフロー · {done}/{total} 完了',
      'flow.meta_filtered': '{visible}/{total} ワークフロー · {done}/{nodes} 完了',
      'flow.track_runs_badge': '{count} フロー',
      'flow.track_progress': '{done}/{total} 完了',
      'flow.default_workflow_title': 'ワークフロー',
      'flow.preset_default_flow_title': '実装フロー',
      'flow.preset_followup_title': '後続タスク',
      'flow.preset_node_agent': 'エージェント作業',
      'flow.preset_node_task_a': 'タスク A',
      'flow.preset_node_task_b': 'タスク B',
      'flow.preset_node_impl': '実装',
      'flow.preset_node_verify': '検証',
      'flow.preset_node_exec': 'コマンド実行',
      'flow.preset_node_task_n': 'タスク {n}',
      'flow.preset_node_verify_n': '検証 {n}',
      'flow.preset_node_select_n': '選択 {n}',
      'ops.title': '運用・システム',
      'palette.open_settings': '設定を開く',
      'palette.open_ops': '運用を開く',
      'palette.settings_models': '設定: モデルと機能',
      'palette.settings_appearance': '設定: 外観',
      'palette.settings_behavior': '設定: チャットと動作',
      'palette.settings_providers': '設定: プロバイダーと認証情報',
      'palette.settings_plugins': '設定: プラグイン',
      'palette.settings_runtime': '設定: ランタイム',
      'palette.manage_projects': 'プロジェクトを管理',
      'settings.title': '設定',
      'settings.subtitle': 'モデル、外観、チャット動作、通知を設定します。',
      'settings.workbench.providers': 'プロバイダー {count} 件',
      'settings.workbench.plugins': 'プラグイン {count} 件',
      'settings.workbench.overrides': '上書き {count} 件',
      'settings.workbench.revision': 'リビジョン {revision}',
      'settings.section.models': 'モデル',
      'settings.section.models_title': 'モデルと機能',
      'settings.section.models_desc': '各機能スロットで使用するモデルを選択します。未設定の場合はルーティング設定を引き継ぎます。',
      'settings.section.appearance': '外観',
      'settings.section.appearance_title': '外観と言語',
      'settings.section.appearance_desc': 'カラーテーマ、文字サイズ、コード折り返し、表示言語を調整します。',
      'settings.section.behavior': '動作',
      'settings.section.behavior_title': 'チャットと動作',
      'settings.section.behavior_desc': '新規セッションの既定値、送信ショートカット、思考表示、サイドバー表示を設定します。',
      'settings.section.notifications': '通知',
      'settings.section.notifications_title': '通知とサウンド',
      'settings.section.notifications_desc': 'セッションが要対応・完了・ハンドオフ待ちになった際に通知します。',
      'settings.section.system': 'システム',
      'settings.section.system_title': 'システムとリセット',
      'settings.section.system_desc': 'ランタイム情報を確認し、保存済み設定を初期化します。',
      'settings.section.providers': 'プロバイダー',
      'settings.section.providers_title': 'プロバイダーと認証情報',
      'settings.section.providers_desc': 'サーバーに保存されたプロバイダーの API キーを管理し、各プロバイダーのクォータ状況を確認します。',
      'settings.section.plugins': 'プラグイン',
      'settings.section.plugins_title': 'プラグインと機能',
      'settings.section.plugins_desc': 'インストール済みプラグインの有効・無効を切り替え、各プラグインが提供するエンジン・モデル・ロール・プリセット・ツール・ナレッジを確認します。',
      'settings.section.runtime': 'ランタイム',
      'settings.section.runtime_title': 'ランタイムとシステム',
      'settings.section.runtime_desc': 'デーモンのランタイム情報やカタログ件数を確認し、保存済み設定を初期化します。',
      'settings.slot.chat.title': 'チャット',
      'settings.slot.chat.desc': '新規チャットセッションおよび下書きの既定モデル。',
      'settings.slot.flow_agent.title': 'フローエージェント',
      'settings.slot.flow_agent.desc': 'フロー DAG 内のエージェントノードが使用するモデル。',
      'settings.slot.architect.title': 'アーキテクト',
      'settings.slot.architect.desc': '設計・計画・仕様整理に使用するモデル。',
      'settings.slot.model_label': 'モデル',
      'settings.slot.effort_label': '推論強度',
      'settings.slot.use_config_default': '設定ファイルの既定値',
      'settings.slot.default_badge': '既定',
      'settings.slot.override_badge': '上書き中',
      'settings.slot.stale_badge': '無効な上書き',
      'settings.slot.reset_slot': '既定に戻す',
      'settings.slot.baseline_hint': 'ベースライン: {model}',
      'settings.slot.no_models': '利用可能なモデルがカタログにありません。',
      'settings.models.group_execution': '実行スロット',
      'settings.models.group_review': 'レビュー・分析スロット',
      'settings.models.group_maintenance': 'メンテナンス・学習スロット',
      'settings.slot.review.title': 'レビュー',
      'settings.slot.review.desc': '敵対的レビューゲートやレビュースウォームのアンカーで使用するモデル。',
      'settings.slot.swarm_lens.title': 'スウォームレンズ',
      'settings.slot.swarm_lens.desc': '読み取り専用スウォームレンズワーカーが使用するモデル。',
      'settings.slot.swarm_anchor.title': 'スウォームアンカー',
      'settings.slot.swarm_anchor.desc': '探索・非レビュースウォームのアンカー統合で使用するモデル。',
      'settings.slot.visual_inspect.title': 'ビジュアル検査 (VLM)',
      'settings.slot.visual_inspect.desc': 'スクリーンショットの視覚検査ゲートで使用するビジョン対応モデル。',
      'settings.slot.flow_selector.title': '候補セレクター',
      'settings.slot.flow_selector.desc': 'フローの匿名候補選択パスで使用するモデル。',
      'settings.slot.handoff.title': 'ハンドオフ要約',
      'settings.slot.handoff.desc': '/handoff 実行時のコンテキスト要約に使用するモデル。',
      'settings.slot.adjudicator.title': 'ナレッジ審査',
      'settings.slot.adjudicator.desc': '自律学習で未審査のナレッジ提案を判定する批評モデル。',
      'settings.slot.reflect.title': '履歴リフレクション',
      'settings.slot.reflect.desc': '過去セッションから改善提案を抽出する批評モデル。',
      'settings.slot.side_session.title': 'サイドセッション',
      'settings.slot.side_session.label': 'サイドセッション',
      'settings.slot.side_session.desc': 'セッションに紐づく参照専用のサイドセッションで使用するモデル。',
      'settings.slot.auto_title.title': '自動タイトル生成',
      'settings.slot.auto_title.label': '自動タイトル生成',
      'settings.slot.auto_title.desc': 'セッションタイトルを自動生成・更新する軽量モデル。',
      'settings.behavior.auto_title_interval.label': '自動タイトル更新間隔',
      'settings.behavior.auto_title_interval.desc': '初回と以降N回ごとのチャット送信時にタイトルを自動更新します（0で無効）。',
      'settings.behavior.auto_title_interval.unit': '回',
      'settings.behavior.auto_title_interval.off': 'オフ',
      'settings.behavior.auto_title_interval.summary': '初回 + {val}回ごと',
      'settings.behavior.auto_title_interval.default_hint': '既定: {val}',
      'settings.behavior.auto_title_interval.invalid': '0〜50 の整数を入力してください（0で無効）。',
      'settings.slot.primary_label': 'プライマリ',
      'settings.slot.fallback_1_label': 'フォールバック 1',
      'settings.slot.fallback_2_label': 'フォールバック 2',
      'settings.slot.no_fallback': 'フォールバックしない',
      'settings.slot.no_fallback_desc': '別モデルへフォールバックせずプライマリのみを使用します。',
      'settings.slot.no_fallback_badge': 'フォールバックなし',
      'settings.slot.vision_badge': 'ビジョン',
      'settings.slot.no_vision_models': 'ビジョン対応モデルがカタログにありません。',
      'settings.slot.readonly_badge': '読み取り専用',
      'settings.review_swarm_enabled.label': 'レビュースウォームを有効化',
      'settings.review_swarm_enabled.desc': 'レビューゲートでマルチレンズのレビュースウォームを実行できるようにします。',
      'settings.swarm_rounds.plan.label': '計画スウォームのレビュー回数',
      'settings.swarm_rounds.plan.desc': '計画スウォームのレビュー回数。指摘が0件になった時点で早期終了します。0でスキップ、-1で指摘0まで無制限。',
      'settings.swarm_rounds.impl.label': '実装スウォームのレビュー回数',
      'settings.swarm_rounds.impl.desc': '実装スウォームのレビュー回数。指摘が0件になった時点で早期終了します。0でスキップ、-1で指摘0まで無制限。',
      'settings.swarm_rounds.invalid': '-1（無制限）または 0〜50 の整数を入力してください。',
      'settings.swarm_rounds.saved_toast': 'スウォームのレビュー回数を更新しました',
      'settings.swarm_rounds.save_error': 'スウォームのレビュー回数の更新に失敗しました',
      'swarm_rounds.inherit': '継承',
      'swarm_rounds.custom': 'カスタム…',
      'swarm_rounds.source_global': 'グローバル',
      'swarm_rounds.source_project': 'プロジェクト',
      'swarm_rounds.source_session': 'セッション',
      'swarm_rounds.effective_summary': '計画: {plan} · 実装: {impl}',
      'swarm_rounds.source_summary': '適用元: 計画 {plan} · 実装 {impl}',
      'swarm_rounds.readonly_side': 'サイドセッションは参照専用のためレビュー回数を編集できません。',
      'swarm_rounds.updated_toast': 'セッションのスウォームレビュー回数を更新しました',
      'swarm_rounds.invalid_toast': '-1（無制限）または 0〜50 の整数を入力してください。',
      'swarm_rounds.save_error_toast': 'スウォームレビュー回数の更新に失敗しました',
      'settings.theme.label': 'テーマ',
      'settings.theme.desc': 'ワークスペース全体に適用されるカラーパレット。',
      'settings.theme.everforest-dark': 'Everforest Dark',
      'settings.theme.everforest-light': 'Everforest Light',
      'settings.theme.catppuccin-mocha': 'Catppuccin Mocha',
      'settings.theme.tokyo-night': 'Tokyo Night',
      'settings.theme.gruvbox-dark': 'Gruvbox Dark',
      'settings.theme.system': 'システム連動',
      'settings.font_scale.label': '文字サイズ',
      'settings.font_scale.desc': 'UI の文字サイズと情報密度を調整します。',
      'settings.font_scale.compact': 'コンパクト',
      'settings.font_scale.default': '標準',
      'settings.font_scale.comfortable': 'ゆったり',
      'settings.code_wrap.label': '長いコード行を折り返す',
      'settings.code_wrap.desc': 'コードブロックや差分で横スクロールせずに長い行を折り返します。',
      'settings.ui_language.label': '表示言語',
      'settings.ui_language.desc': 'メニューやボタン、ラベルの表示言語。',
      'settings.ui_language.auto': '自動 (ブラウザ設定)',
      'settings.ui_language.en': 'English',
      'settings.ui_language.ja': '日本語',
      'settings.agent_language.label': 'エージェントの応答言語',
      'settings.agent_language.desc': 'エージェントの応答時に指示する言語設定。',
      'settings.agent_language.default': '既定 (モデル・プロンプト任せ)',
      'settings.agent_language.en': '英語',
      'settings.agent_language.ja': '日本語',
      'settings.default_mode.label': '新規セッションの既定モード',
      'settings.default_mode.desc': '新しい下書き作成時の Ask / Act モード既定値。',
      'settings.default_mode.act': 'Act',
      'settings.default_mode.ask_plan': 'Ask',
      'settings.default_unattended.label': '既定で Unattended Auto を有効化',
      'settings.default_unattended.desc': '新規セッション作成時に可逆な自律判断を自動で有効にします。',
      'settings.send_key.label': '送信ショートカット',
      'settings.send_key.desc': 'デスクトップ入力欄でメッセージを送信するキー操作。',
      'settings.send_key.enter': 'Enter で送信',
      'settings.send_key.ctrl_enter': 'Ctrl+Enter で送信',
      'settings.thinking_display.label': '思考トレースの表示',
      'settings.thinking_display.desc': '思考・ツール実行・途中出力トレースの開閉動作を設定します。',
      'settings.thinking_display.collapse_on_reply': '応答完了で折りたたむ',
      'settings.thinking_display.always_expanded': '常に展開',
      'settings.thinking_display.always_collapsed': '常に折りたたむ',
      'settings.hide_flow_sessions.label': 'フローワーカーセッションを非表示',
      'settings.hide_flow_sessions.desc': 'フローから起動されたワーカーセッションをサイドバー一覧から隠します。',
      'settings.notify_browser.label': 'ブラウザ通知',
      'settings.notify_browser.desc': 'ハンドオフやターン完了時にデスクトップ通知を表示します。',
      'settings.notify_sound.label': '通知チャイム',
      'settings.notify_sound.desc': '要対応イベント時に控えめなチャイム音を鳴らします。',
      'settings.notify_level.label': '通知するイベント範囲',
      'settings.notify_level.desc': 'ブラウザ通知やチャイムを鳴らすイベントを段階別に絞ります。',
      'settings.notify_level.all': 'すべて',
      'settings.notify_level.attention': '要対応・エラー',
      'settings.notify_level.critical': '重要のみ',
      'settings.notify_detail.label': '通知に表示する内容',
      'settings.notify_detail.desc': '通知本文に含める情報量を段階別に調整します。',
      'settings.notify_detail.full': '詳細',
      'settings.notify_detail.summary': '件名のみ',
      'settings.notify_detail.minimal': '最小限',
      'settings.notify_permission.label': '通知の許可状態',
      'settings.notify_permission.request': '許可をリクエスト',
      'settings.notify_permission.test': '通知をテスト',
      'settings.notify_sound.test': 'チャイムをテスト',
      'settings.notify_test.title': 'Ace Lab 通知テスト',
      'settings.notify_test.body': 'ブラウザ通知は正常に動作しています。',
      'settings.passkeys.title': 'パスキー',
      'settings.passkeys.desc': 'アクセストークンを入力せずに端末のパスキーやセキュリティキーで Ace Lab にログインできます。',
      'settings.passkeys.name_placeholder': 'パスキー名（例: MacBook Touch ID）…',
      'settings.passkeys.add': 'パスキーを登録',
      'settings.passkeys.adding': '登録中…',
      'settings.passkeys.empty': '登録済みのパスキーはまだありません。',
      'settings.passkeys.remove': '削除',
      'settings.passkeys.unavailable': 'パスキーは HTTPS または localhost 上の WebAuthn 対応ブラウザで利用できます。',
      'settings.passkeys.added_toast': 'パスキー「{name}」を登録しました。',
      'settings.passkeys.removed_toast': 'パスキーを削除しました。',
      'settings.passkeys.last_used': '最終利用: {time}',
      'settings.passkeys.never_used': '未使用',
      'auth.title': 'サインインが必要です',
      'auth.desc': '登録済みのパスキーまたはアクセストークンで Ace Lab にサインインしてください。',
      'auth.passkey_signin': 'パスキーでサインイン',
      'auth.passkey_signing_in': 'パスキーを待機中…',
      'auth.or_token': 'またはアクセストークンを使用',
      'auth.token_placeholder': 'アクセストークン…',
      'auth.signin': 'サインイン',
      'settings.perm.granted': '許可済み',
      'settings.perm.default': '未要求',
      'settings.perm.denied': 'ブロック中',
      'settings.perm.unavailable': '利用不可',
      'settings.status.saved': '保存済み',
      'settings.status.saving': '保存中…',
      'settings.status.error': '保存に失敗しました',
      'settings.status.retry': '再試行',
      'settings.system.version': 'バージョン',
      'settings.system.revision': '設定リビジョン',
      'settings.system.config_dir': '設定ディレクトリ',
      'settings.system.state_dir': '状態ディレクトリ',
      'settings.system.engines': '設定済みエンジン',
      'settings.system.models': 'カタログモデル数',
      'settings.system.projects': '登録プロジェクト数',
      'settings.system.open_ops': '運用・インスペクタを開く',
      'settings.reset.title': '設定のリセット',
      'settings.reset.desc': 'すべてのUI設定とモデル上書きを初期値に戻します。',
      'settings.reset.arm': 'すべての設定をリセット',
      'settings.reset.confirm': 'リセットを確定',
      'settings.reset.done': 'すべての設定を初期値に戻しました',
      'settings.reset.creds_preserved': 'サーバーに保存されたプロバイダーの API キーは保持されます。',
      'settings.providers.credentials_kicker': '認証情報',
      'settings.providers.quota_kicker': 'クォータ',
      'settings.providers.empty': '登録されているプロバイダーはまだありません。',
      'settings.providers.source.managed': 'ここで管理',
      'settings.providers.source.external': '外部環境',
      'settings.providers.source.none': '未設定',
      'settings.providers.external_fallback': 'このプロバイダーは外部環境から設定されています。ここでキーを保存すると上書きされます。',
      'settings.providers.key_placeholder': 'API キーを貼り付け…',
      'settings.providers.key_aria': '{provider} の API キー',
      'settings.providers.show_key': 'キーを表示',
      'settings.providers.hide_key': 'キーを隠す',
      'settings.providers.save': 'キーを保存',
      'settings.providers.saving': '保存中…',
      'settings.providers.test': 'キーをテスト',
      'settings.providers.testing': 'テスト中…',
      'settings.providers.clear': 'キーを削除',
      'settings.providers.saved_toast': '{provider} のキーを保存しました。',
      'settings.providers.cleared_toast': '{provider} の保存済みキーを削除しました。',
      'settings.providers.key_required': '保存する前に API キーを入力してください。',
      'settings.providers.test_ok': '{provider} の認証情報チェックに成功しました。',
      'settings.providers.test_fail': '{provider} の認証情報チェックに失敗しました: {reason}',
      'settings.plugins.empty': 'インストールされているプラグインはありません。',
      'settings.plugins.pending_restart': '再起動が必要',
      'settings.plugins.pending_banner': '一部のプラグイン変更は次回のデーモン再起動後に反映されます。',
      'settings.plugins.fallback_banner': 'サーバーからプラグイン状態を取得できませんでした。組み込みのカタログを表示しています。',
      'settings.plugins.cat.provider': 'プロバイダー',
      'settings.plugins.cat.acp_adapter': 'ACP アダプター',
      'settings.plugins.cat.models': 'モデル',
      'settings.plugins.cat.workflow': 'ワークフロー',
      'settings.plugins.cat.environment': '環境・ワークスペース',
      'settings.plugins.cat.ops': '運用・連携',
      'settings.plugins.cat.extension': '拡張機能',
      'settings.plugins.cat.workspace': 'ワークスペース',
      'settings.plugins.cat.integration': '連携',
      'settings.plugins.cat.other': 'その他',
      'settings.plugins.cap.engines': 'エンジン',
      'settings.plugins.cap.models': 'モデル',
      'settings.plugins.cap.roles': 'ロール',
      'settings.plugins.cap.presets': 'プリセット',
      'settings.plugins.cap.tools': 'ツール',
      'settings.plugins.cap.knowledge': 'ナレッジ',
      'settings.plugins.toggle_aria': '{plugin} を有効化',
      'settings.plugins.enabled': '有効',
      'settings.plugins.disabled': '無効',
      'settings.toast.notify_unavailable': 'この環境ではブラウザ通知を利用できません。',
      'settings.toast.notify_denied': 'ブラウザ通知がブロックされています。ブラウザのサイト設定から許可してください。',
      'settings.toast.notify_not_granted': '通知の許可が得られませんでした。',
      'settings.toast.notify_enabled': 'ブラウザ通知を有効にしました。',
      'settings.toast.notify_test_title': 'Ace Lab テスト通知',
      'settings.toast.notify_test_body': 'ブラウザ通知は正常に動作しています。',
      'settings.toast.notify_test_sent': 'テスト通知を送信しました。',
      'settings.toast.notify_need_permission': '先にブラウザ通知を許可してください。',
      'settings.toast.sound_played': '通知音を再生しました。',
      'settings.toast.sound_unavailable': 'このブラウザでは音声再生を利用できません。',
      'settings.concurrency.group_title': 'ワーカーと実行の同時実行数',
      'settings.concurrency.max_warm.label': '最大ウォームワーカー数',
      'settings.concurrency.max_warm.desc': '並列に常駐させる ACP ワーカーの最大数 (1〜16)。',
      'settings.concurrency.light.label': '軽量実行の同時実行数',
      'settings.concurrency.light.desc': 'light クラスの検証・コマンドを同時に実行できる最大数 (1〜16)。',
      'settings.concurrency.heavy.label': '重量実行の同時実行数',
      'settings.concurrency.heavy.desc': 'heavy クラスのビルド・テストを同時に実行できる最大数 (1〜4)。',
      'settings.concurrency.default_hint': '既定: {val}',
      'settings.concurrency.decrease': '減らす',
      'settings.concurrency.increase': '増やす',
      'settings.retention.group_title': '保持期間と自動クリーンアップ',
      'settings.retention.flow_session.label': 'フローワーカーセッションの自動削除',
      'settings.retention.flow_session.desc': '完了したフローワーカーセッションをこの時間経過後に自動削除します (1〜2160時間)。',
      'settings.retention.flow_node.label': '非アクティブなフローノードの自動削除',
      'settings.retention.flow_node.desc': '非アクティブな完了・失敗フローノードをこの時間経過後に自動削除します (1〜2160時間)。',
      'settings.retention.flow_auto_dismiss.label': '失敗・スキップ済みフローノードの自動確認',
      'settings.retention.flow_auto_dismiss.desc': '未解決の失敗・スキップ済みフローノードをこの時間経過後に自動で確認済みにします (1〜720時間)。',
      'settings.retention.session_auto_archive.label': 'アイドル状態のチャットセッションの自動アーカイブ',
      'settings.retention.session_auto_archive.desc': '操作のない対話チャットセッションをこの時間経過後に自動アーカイブします (0で無効、1〜8760時間)。',
      'settings.retention.archived_session.label': 'アーカイブ済みセッションの自動削除',
      'settings.retention.archived_session.desc': 'アーカイブ済みセッションとワークツリー・スクラッチ・チェックポイント参照をこの時間経過後に自動削除します (0で無効、1〜8760時間)。',
      'settings.retention.swarm.label': '完了済みスウォームの自動削除',
      'settings.retention.swarm.desc': '終了したスウォーム実行とボード履歴をこの時間経過後に自動削除します (1〜2160時間)。',
      'settings.retention.swarm_max_runs.label': '保持するスウォーム履歴の最大件数',
      'settings.retention.swarm_max_runs.desc': '最新 N 件のスウォームのみを保持し、それより古い終了済みスウォームを自動削除します (1〜500件)。',
      'settings.retention.blob_gc.label': 'CAS ブロブの削除猶予期間',
      'settings.retention.blob_gc.desc': '未参照の CAS ブロブや孤立ブロブファイルをこの時間経過後に自動削除します (1〜2160時間)。',
      'settings.retention.checkpoint.label': 'Git チェックポイント参照の保持期間',
      'settings.retention.checkpoint.desc': 'シャドウインデックスの Git チェックポイント参照をこの時間経過後に整理します (1〜2160時間)。',
      'settings.retention.cache.label': 'ビルド・ランタイムキャッシュの保持期間',
      'settings.retention.cache.desc': 'Go ビルドキャッシュ、設定済みキャッシュディレクトリ、孤立したスクラッチ/ランタイムをこの時間経過後に削除します (1〜2160時間)。',
      'settings.retention.run_gc.label': 'ストレージのクリーンアップ',
      'settings.retention.run_gc.desc': 'CAS ブロブ GC、チェックポイント整理、キャッシュ削除、SQLite WAL チェックポイントを今すぐ実行します。',
      'settings.retention.run_gc.btn': '今すぐクリーンアップ',
      'settings.retention.run_gc.running': 'クリーンアップ中…',
      'settings.retention.run_gc.done': 'クリーンアップ完了: ブロブ {blobs} 件、チェックポイント {checkpoints} 件、キャッシュ {cache} を解放',
      'settings.system.disk_free': 'ディスク空き容量',
      'settings.retention.off': 'オフ',
      'settings.retention.unit_hours': '時間',
      'settings.retention.unit_runs': '件',
      'settings.retention.default_hint': '既定: {val}',
      'settings.retention.overridden': '上書き中',
      'settings.retention.invalid_range': '{min}〜{max}時間の範囲で整数を入力してください。',
      'settings.retention.duration_hours': '{h}時間',
      'settings.retention.duration_days': '{h}時間 ({d}日)',
      'settings.retention.duration_days_hours': '{h}時間 ({d}日{rem}時間)',
      'common.cancel': 'キャンセル',
      'common.request_failed': 'リクエストに失敗しました',
      'projects.manage': 'プロジェクトを管理',
      'projects.manage_title': 'プロジェクト管理',
      'projects.add_title': 'プロジェクトを追加',
      'projects.empty': '登録されたプロジェクトはまだありません。',
      'projects.name_label': '表示名',
      'projects.name_placeholder': 'アプリ名',
      'projects.path_label': 'ルートディレクトリパス',
      'projects.path_placeholder': '/path/to/workspace/repo',
      'projects.id_label': 'プロジェクト ID',
      'projects.id_placeholder': '自動生成',
      'projects.mono_label': 'モノグラム',
      'projects.monogram_label': 'モノグラム',
      'projects.mono_placeholder': '自動',
      'projects.accent_label': 'アクセントカラー',
      'projects.category_label': 'カテゴリ記号',
      'projects.default_links_label': '既定の連携プロジェクト',
      'projects.add_btn': 'プロジェクトを追加',
      'projects.delete_btn': '削除',
      'projects.delete_confirm': '削除を確定',
      'projects.links_btn': '連携',
      'projects.save_links_btn': '連携を保存',
      'projects.required_error': '表示名とルートパスは必須です。',
      'projects.added_toast': 'プロジェクトを追加しました',
      'projects.add_error': 'プロジェクトの追加に失敗しました',
      'projects.deleted_toast': 'プロジェクトを削除しました',
      'projects.delete_error': 'プロジェクトの削除に失敗しました',
      'projects.updated_toast': 'プロジェクト連携を更新しました',
      'projects.links_updated_toast': '既定リンクを更新しました',
      'projects.links_error': '既定リンクの更新に失敗しました',
      'projects.no_other_projects': 'リンク可能な他のプロジェクトがありません。',
      'projects.rounds.plan_label': '計画スウォームのレビュー回数',
      'projects.rounds.impl_label': '実装スウォームのレビュー回数',
      'projects.rounds.hint': '任意。継承はグローバルまたはセッション設定に従います。0でスキップ、-1で指摘0まで無制限。',
      'projects.rounds.save_btn': '回数を保存',
      'projects.rounds.saved_toast': 'プロジェクトのスウォームレビュー回数を更新しました',
      'projects.rounds.error_toast': 'プロジェクトのスウォームレビュー回数の更新に失敗しました',
      'projects.rounds.badge_aria': 'プロジェクトのスウォームレビュー回数上書き',
      'projects.rounds.plan_badge': '計画: {val}',
      'projects.rounds.impl_badge': '実装: {val}',
      'projects.edit_btn': '編集',
      'projects.edit_title': 'プロジェクトを編集',
      'projects.save_edit_btn': '変更を保存',
      'projects.saved_toast': 'プロジェクトを更新しました',
      'projects.edit_error': 'プロジェクトの更新に失敗しました',
      'projects.tags_label': '機能タグ（カンマ区切り）',
      'projects.tags_placeholder': '例: go, web, cli',
      'projects.pinned_label': 'ピン留め順位（任意）',
      'projects.pinned_placeholder': '例: 1',
      'projects.err_busy_root_path': 'このプロジェクトは使用中（実行中セッションまたは管理ワークツリー）のため、ルートパスを変更できません。',
      'projects.err_monogram_conflict': 'そのモノグラムは別のプロジェクトで使用されています。',
      'projects.err_invalid_pinned': 'ピン留め順位は整数で入力してください（例: 1）。',
      'projects.err_name_path_required': '表示名とルートパスは必須です。',
      'projects.err_invalid_monogram': 'モノグラムは GN を除く英大文字 2〜3 文字で入力してください。',
      'projects.config_section': 'リポジトリ設定 (.ace/project.toml)',
      'projects.config_load_btn': '設定を読み込む',
      'projects.config_reload_btn': '設定を再読み込み',
      'projects.config_loading': '設定を読み込み中…',
      'projects.config_not_loaded': '読み込みを押すと .ace/project.toml の確認・編集ができます。',
      'projects.config_missing_hint': '.ace/project.toml はまだありません。保存すると新規作成されます。',
      'projects.config_exists_hint': '既存の .ace/project.toml を読み込みました。',
      'projects.config_placeholder': '# .ace/project.toml',
      'projects.config_save_btn': '設定を保存',
      'projects.config_saved_toast': 'リポジトリ設定を保存しました',
      'projects.config_error': 'リポジトリ設定の更新に失敗しました',
      'projects.config_load_error': 'リポジトリ設定の読み込みに失敗しました',
      'nav.tasks': 'タスク',
      'nav.scheduled_tasks': '定期タスク',
      'nav.knowledge': 'ナレッジ',
      'nav.profiles': 'プロファイル',
      'nav.more': 'その他',
      'nav.more_menu': 'その他のメニュー',
      'palette.open_tasks': '定期タスクを開く',
      'palette.open_knowledge': 'ナレッジを開く',
      'palette.open_profiles': 'モデルプロファイルを開く',
      'palette.commands': 'コマンド',
      'palette.drafts_sessions': '下書きとセッション',
      'palette.new_session': '新規セッション',
      'palette.browse_files': 'ワークスペースファイルを開く',
      'palette.create_flow': 'Flow DAG を作成して実行',
      'palette.open_flow': 'Flow DAG を開く',
      'palette.switch_model': 'モデルプロファイルを切替',
      'palette.manage_workers': '稼働中ワーカーを管理',
      'palette.title': 'クイックパレット (Ctrl+K)',
      'palette.search_placeholder': 'セッションやコマンドを検索…',
      'palette.search_aria': 'クイックパレットを検索',
      'palette.include_archive': 'アーカイブ済みも検索に含める',
      'palette.hide_flow_sessions': 'フローワーカーセッションを非表示',
      'palette.no_matching_sessions': '一致するセッションがありません。',
      'settings.system.open_profiles': 'モデルプロファイルを開く',
      'settings.system.open_tasks': '定期タスクを開く',
      'tasks.title': '定期タスク',
      'tasks.subtitle': '定期ジョブの監視、手動でのメンテナンス実行、発生中のインシデント対応を行います。',
      'tasks.loading': '定期タスクを読み込み中…',
      'tasks.refresh': '更新',
      'tasks.metric.total': 'タスク総数',
      'tasks.metric.enabled': '有効',
      'tasks.metric.disabled': '無効',
      'tasks.metric.incidents': '未解決インシデント',
      'tasks.metric.customized': '上書き中',
      'tasks.filter.all': 'すべて',
      'tasks.filter.enabled': '有効',
      'tasks.filter.disabled': '無効',
      'tasks.filter.incidents': 'インシデント',
      'tasks.filter.cron': '定期実行',
      'tasks.filter.webhook': 'Webhook',
      'tasks.search_placeholder': 'ID・コマンド・説明でタスクを絞り込む…',
      'tasks.search_aria': '定期タスクを絞り込む',
      'tasks.kind.cron': '定期実行',
      'tasks.kind.webhook': 'Webhook',
      'tasks.kind.manual': '手動実行',
      'tasks.status.enabled': '有効',
      'tasks.status.disabled': '無効',
      'tasks.status.customized': 'カスタム',
      'tasks.status.running': '実行中',
      'tasks.status.ok': '成功',
      'tasks.status.failed': '失敗',
      'tasks.status.timeout': 'タイムアウト',
      'tasks.status.never_run': '未実行',
      'tasks.cron_hint': '標準の5フィールド cron (分 時 日 月 曜日)。例: 0 * * * *',
      'tasks.cron_hourly': '毎時',
      'tasks.cron_daily': '毎日',
      'tasks.cron_weekly': '毎週',
      'tasks.cron_monthly': '毎月',
      'tasks.cron_yearly': '毎年',
      'tasks.cron_every_minutes': '{n}分ごと',
      'tasks.cron_every_hours': '{n}時間ごと',
      'tasks.webhook_note': '外部の Webhook から起動されるため、cron スケジュールは設定できません。',
      'tasks.not_runnable': '手動実行用のコマンドが設定されていません。',
      'tasks.run_now': '今すぐ実行',
      'tasks.running': '実行中…',
      'tasks.configure': '設定',
      'tasks.close_config': '閉じる',
      'tasks.enable': '有効にする',
      'tasks.disable': '無効にする',
      'tasks.enabled_label': 'タスクを有効化',
      'tasks.schedule': 'スケジュール',
      'tasks.schedule_placeholder': '例: 0 * * * * または */15 9-17 * * 1-5',
      'tasks.baseline_schedule': '設定の既定値: {val}',
      'tasks.description': '説明',
      'tasks.description_placeholder': 'このタスクが行う確認やメンテナンス内容…',
      'tasks.command': 'コマンド',
      'tasks.trigger': 'トリガー',
      'tasks.role': 'ロール',
      'tasks.save': '変更を保存',
      'tasks.saving': '保存中…',
      'tasks.saved_toast': 'タスク設定を保存しました',
      'tasks.reset': '既定に戻す',
      'tasks.reset_toast': 'タスクを既定設定に戻しました',
      'tasks.run_ok_toast': 'タスクが正常に完了しました',
      'tasks.run_failed_toast': 'タスクがエラーで終了しました',
      'tasks.run_gc': 'メンテナンス GC を実行',
      'tasks.running_gc': 'GC 実行中…',
      'tasks.gc_desc': '未参照ブロブの削除、古いチェックポイント参照の整理、検索インデックスの再構築を行います。',
      'tasks.gc_done_toast': 'メンテナンス完了: ブロブ {blobs} 件削除、チェックポイント {checkpoints} 件整理',
      'tasks.last_run': '最終実行',
      'tasks.duration': '所要時間',
      'tasks.exit_code': '終了コード {code}',
      'tasks.output': '出力',
      'tasks.no_output': '出力はありません。',
      'tasks.show_output': '出力を表示',
      'tasks.hide_output': '出力を隠す',
      'tasks.incidents_title': 'アクティブなインシデント',
      'tasks.incidents_all_title': '追跡中のインシデント',
      'tasks.incident_severity': '重大度 {level}',
      'tasks.incident_cooldown': 'クールダウン {sec}秒',
      'tasks.incident_fingerprint': 'フィンガープリント',
      'tasks.incident_last_alert': '最終通知',
      'tasks.resolve': '解決済みにする',
      'tasks.resolved_badge': '解決済み',
      'tasks.resolved_toast': 'インシデントを解決済みにしました',
      'tasks.open_session': 'セッションを開く',
      'tasks.empty': '定期タスクはまだ設定されていません。',
      'tasks.empty_filtered': '現在の絞り込み条件に一致するタスクはありません。',
      'tasks.incidents_empty': '発生中のインシデントはありません。すべての監視対象ジョブは正常です。',
      'knowledge.title': 'ナレッジ',
      'knowledge.subtitle': '学習された提案のレビュー、確定済みファクトの管理、ルール・オーナープロファイル・スキルの衛生管理を行います。',
      'knowledge.loading': 'ナレッジベースを読み込み中…',
      'knowledge.refresh': '更新',
      'knowledge.tab.proposals': '提案',
      'knowledge.tab.facts': 'ファクト',
      'knowledge.tab.rules': 'ルールと衛生',
      'knowledge.metric.pending_proposals': '未審査の提案',
      'knowledge.metric.total_facts': '登録ファクト数',
      'knowledge.metric.reversible_facts': '取消可能 (7日以内)',
      'knowledge.metric.rules_skills': 'ルール・スキル',
      'knowledge.metric.lint_issues': '衛生チェック警告',
      'knowledge.reflect': '振り返り抽出',
      'knowledge.reflecting': '抽出中…',
      'knowledge.reflect_scope': '対象範囲',
      'knowledge.reflect_scope_all': 'すべてのプロジェクト',
      'knowledge.filter.all': 'すべて',
      'knowledge.filter.pending': '未審査',
      'knowledge.filter.approved': '承認済み',
      'knowledge.filter.applied': '適用済み',
      'knowledge.filter.rejected': '却下済み',
      'knowledge.filter.source_all': 'すべての発生源',
      'knowledge.approve': '承認',
      'knowledge.edit': '編集',
      'knowledge.save_and_lint': '保存して検査',
      'knowledge.reject': '却下',
      'knowledge.proposal.title_label': 'タイトル',
      'knowledge.proposal.cue_label': '適用条件・パスパターン',
      'knowledge.proposal.lesson_label': '教訓・内容',
      'knowledge.proposal.confidence_label': '確信度',
      'knowledge.proposal.confidence.high': '高',
      'knowledge.proposal.confidence.medium': '中',
      'knowledge.proposal.confidence.low': '低',
      'knowledge.proposal.lint_passed': '検査合格',
      'knowledge.proposal.lint_failed': '検査エラー',
      'knowledge.proposal.lint_pending': '検査待ち',
      'knowledge.proposal.lint_blocked_hint': '承認前に検査エラーを解消してください。',
      'knowledge.proposal.critic_label': '検証判定',
      'knowledge.proposal.approved_toast': '提案を承認しました',
      'knowledge.proposal.rejected_toast': '提案を却下しました',
      'knowledge.proposal.saved_toast': '提案を更新して再検査しました',
      'knowledge.proposals_empty': '表示する提案はありません。「振り返り抽出」を実行すると、最近のレビュー指摘やゲート復旧から教訓を抽出します。',
      'knowledge.source.review_finding': 'コードレビュー',
      'knowledge.source.gate_recovery': 'ゲート復旧',
      'knowledge.source.three_strike': '3ストライク停止',
      'knowledge.source.manual_reflect': '手動振り返り',
      'knowledge.source.tool_failure': 'ツール失敗',
      'knowledge.source.human_unlock': 'ロック解除指示',
      'knowledge.source.visual_failure': '画面検証',
      'knowledge.source.handoff_error': 'ハンドオフ失敗',
      'knowledge.source.post_apply_rollback': 'ロールバック',
      'knowledge.source.flow_repair': 'フロー修復',
      'knowledge.add_fact': 'ファクトを追加',
      'knowledge.fact.scope_label': 'スコープ',
      'knowledge.fact.scope_global': 'グローバル',
      'knowledge.fact.scope_project': 'プロジェクト',
      'knowledge.fact.project_label': 'プロジェクト',
      'knowledge.fact.entry_label': 'ファクトの内容',
      'knowledge.fact.entry_placeholder': 'エージェントが記憶すべき簡潔で検証済みの事実や不変条件…',
      'knowledge.fact.cue_label': '適用条件（任意）',
      'knowledge.fact.cue_placeholder': '例: internal/web/** や migrations',
      'knowledge.fact.kind_label': '種別',
      'knowledge.fact.kind.invariant': '不変条件',
      'knowledge.fact.kind.review_lesson': 'レビュー教訓',
      'knowledge.fact.kind.hypothesis': '知見・メモ',
      'knowledge.fact.save': 'ファクトを保存',
      'knowledge.fact.added_toast': 'ファクトを追加しました',
      'knowledge.fact.deleted_toast': 'ファクトを削除しました',
      'knowledge.fact.undone_toast': 'ファクトを取り消しました',
      'knowledge.global_facts': 'グローバルファクト',
      'knowledge.project_facts': 'プロジェクト別ファクト',
      'knowledge.reversible_facts': '直近の取消可能なファクト（7日間）',
      'knowledge.undo': '取り消す',
      'knowledge.delete': '削除',
      'knowledge.delete_confirm': '削除を確定',
      'knowledge.global_facts_empty': 'グローバルファクトはまだ登録されていません。',
      'knowledge.project_facts_empty': 'プロジェクトファクトはありません。',
      'knowledge.reversible_facts_empty': '7日間の取消ウィンドウ内にファクトはありません。',
      'knowledge.owner_profile': 'オーナープロファイル',
      'knowledge.owner_profile_desc': 'すべてのセッションに共有される優先的な方針や作業環境の前提です。',
      'knowledge.owner_profile_saved': 'オーナープロファイルを保存しました',
      'knowledge.owner_profile_empty': 'オーナープロファイルはまだ設定されていません。',
      'knowledge.token_budget': 'トークン予算',
      'knowledge.budget_usage': '{used} / {limit} 行',
      'knowledge.rules': '常駐ルール',
      'knowledge.rules_desc': '条件に一致した際にエージェントへ適用される簡潔なルール文書です。',
      'knowledge.new_rule': '新規ルール',
      'knowledge.rule_name': 'ルール名',
      'knowledge.rule_name_placeholder': '例: testing-discipline',
      'knowledge.rule_content': 'ルール内容 (Markdown)',
      'knowledge.rule_content_placeholder': '明確で実践的なガイドラインを記述してください…',
      'knowledge.rule_save': 'ルールを保存',
      'knowledge.rule_saved_toast': 'ルールを保存しました',
      'knowledge.rule_deleted_toast': 'ルールを削除しました',
      'knowledge.rule_reverted_toast': 'ルールを設定の既定値に戻しました',
      'knowledge.rule_config_managed': '設定ファイル管理',
      'knowledge.rules_empty': '常駐ルールはまだありません。',
      'knowledge.skills': 'スキル',
      'knowledge.skills_desc': '導入済みスキルの起動条件（トリガー）と安全性を確認します。',
      'knowledge.trigger_ok': 'トリガー正常',
      'knowledge.trigger_missing': 'トリガー未設定',
      'knowledge.grandfathered': '例外許可',
      'knowledge.skills_empty': 'スキルは検出されませんでした。',
      'knowledge.hygiene_lint': '衛生チェック',
      'knowledge.hygiene_clean': 'すべてのナレッジファイルが衛生チェックに合格しました。',
      'knowledge.stale_terms': '廃止語リスト',
      'knowledge.stale_terms_none': '未設定',
      'knowledge.grandfathered_skills': '例外許可スキル',
      'knowledge.grandfathered_none': 'なし',
      'knowledge.rule_required_error': 'ルール名とルール内容の両方を入力してください。',
      'knowledge.fact.entry_required_error': '保存する前にファクト内容を入力してください。',
      'knowledge.fact.project_required_error': 'プロジェクト単位のファクトにはプロジェクトを選択してください。',
      'knowledge.source_custom': 'カスタム',
      'knowledge.source_bundled': '同梱',
      'knowledge.rule_unconditional': '常に適用',
      'knowledge.reflect_keep_base': '振り返り完了: 変更なし (新規提案 0 件{skipped})',
      'knowledge.reflect_created': '振り返り完了: {count} 件の提案を作成しました',
      'knowledge.reflect_skipped_suffix': '・{n} 件スキップ',
      'knowledge.target.fact': 'ファクト',
      'knowledge.target.rule': 'ルール',
      'knowledge.target.skill': 'スキル',
      'knowledge.target.gate': 'ゲート',
      'knowledge.target.model_profile': 'プロファイル',
      'knowledge.critic.approved': '承認',
      'knowledge.critic.pass': '合格',
      'knowledge.critic.passed': '合格',
      'knowledge.critic.rejected': '却下',
      'knowledge.critic.fail': '不合格',
      'knowledge.critic.failed': '不合格',
      'knowledge.critic.pending': '未検証',
      'knowledge.critic.skipped': 'スキップ',
      'knowledge.critic.needs_revision': '要修正',
      'profiles.title': 'モデルプロファイル',
      'profiles.subtitle': 'モデルごとのファイル編集方式、コンテキスト管理、ツール制限、レビュー基準を調整します。',
      'profiles.loading': 'モデルプロファイルを読み込み中…',
      'profiles.tab.profiles': '動作プロファイル',
      'profiles.tab.engines': 'エンジンとロール監査',
      'profiles.active_models': '使用中のモデル',
      'profiles.base_templates': 'ベーステンプレート',
      'profiles.customized': 'カスタム済み',
      'profiles.default_badge': '既定',
      'profiles.inherits': '継承元: {parent}',
      'profiles.bound_models': '紐づくモデル',
      'profiles.assigned_roles': '割り当てロール',
      'profiles.unsaved_changes': '未保存の変更があります',
      'profiles.save': '変更を保存',
      'profiles.reset': '既定に戻す',
      'profiles.discard': '破棄',
      'profiles.saving': '保存中…',
      'profiles.saved': '保存済み',
      'profiles.saved_toast': 'プロファイルの変更を保存しました',
      'profiles.reset_toast': 'プロファイルを既定値に戻しました',
      'profiles.save_failed': '保存に失敗しました',
      'profiles.kv_prefix_note': '変更は新しいターンとワーカーから適用されます。プロンプトキャッシュ効率を保つため、静的プレフィックスは安定した内容にしてください。',
      'profiles.empty': '動作プロファイルが設定されていません。',
      'profiles.select_prompt': '左の一覧からプロファイルを選択して設定を確認・編集します。',
      'profiles.sec.edit.title': 'ファイル編集と安全性',
      'profiles.sec.edit.desc': 'モデルのファイル変更手段や1回あたりの編集上限、シェル経由の書き換え制限を設定します。',
      'profiles.field.edit_mode.title': '編集方式',
      'profiles.field.edit_mode.desc': 'ワークスペースのファイルへ変更を適用する方式。',
      'profiles.field.max_edit_lines.title': '1回あたりの最大編集行数',
      'profiles.field.max_edit_lines.desc': '1回の編集呼び出しで変更できる最大行数（0 で上限なし）。',
      'profiles.field.block_shell_mutation.title': 'シェル経由のファイル変更を禁止',
      'profiles.field.block_shell_mutation.desc': '編集履歴を追跡できるよう、シェルコマンドによる直接のファイル書き換えを阻止します。',
      'profiles.edit_mode.acp_native': 'エンジン標準',
      'profiles.edit_mode.fuzzy_4stage': '柔軟一致（4段階）',
      'profiles.edit_mode.hashline': '行ハッシュ指定',
      'profiles.edit_mode.v4a_apply_patch': 'パッチ適用 (v4a)',
      'profiles.edit_mode.read_only': '読み取り専用（編集不可）',
      'profiles.sec.context.title': 'コンテキストと記憶',
      'profiles.sec.context.desc': '古いツール出力の整理やコンテキスト上限前の引き継ぎによって、長いセッションでも精度を維持します。',
      'profiles.field.handoff_pct.title': '引き継ぎ開始しきい値 (%)',
      'profiles.field.handoff_pct.desc': 'コンテキスト使用率がこの割合に達したら新しいセッションへの引き継ぎを促します（1〜99）。',
      'profiles.field.context_window_tokens.title': 'コンテキスト上限 (トークン)',
      'profiles.field.context_window_tokens.hint': '0 = エンジン既定値',
      'profiles.field.prune_turns.title': 'ツール出力を圧縮するターン数',
      'profiles.field.prune_turns.desc': '指定ターン数を過ぎた古いツール出力を圧縮します（0 で無効）。',
      'profiles.field.max_skills.title': '同時有効スキルの上限',
      'profiles.field.max_skills.desc': '1つのセッションで同時に読み込むスキルガイドの最大数。',
      'profiles.field.prefix_sharing.title': 'サブタスクとプレフィックスを共有',
      'profiles.field.prefix_sharing.desc': '子タスクで親セッションと同じ静的プレフィックスを再利用し、キャッシュヒット率を高めます。',
      'profiles.sec.tools.title': 'ツールと出力',
      'profiles.sec.tools.desc': 'モデルに公開するツール構成と、コマンド出力の最大行数を管理します。',
      'profiles.field.tool_preset.title': 'ツールセット',
      'profiles.field.tool_preset.desc': '標準のフルツール群か、最小限のツールセットかを選択します。',
      'profiles.field.tool_output_lines.title': 'ツール出力の最大行数',
      'profiles.field.tool_output_lines.desc': '1回のツール出力がこの行数を超えた場合に切り詰めます（0 で無制限）。',
      'profiles.field.native_shell_fatal.title': '禁止された標準シェル呼び出しを即座に遮断',
      'profiles.field.native_shell_fatal.desc': 'モデルが禁止されたネイティブシェルを実行しようとした際、ターンを即座に停止します。',
      'profiles.tool_preset.standard': '標準',
      'profiles.tool_preset.minimal': '最小限',
      'profiles.sec.workflow.title': 'ワークフローとレビュー',
      'profiles.sec.workflow.desc': '大規模変更時の事前計画、エラーの繰り返し検知、コードレビューの厳格さを設定します。',
      'profiles.field.plan_above_files.title': '計画を必須とするファイル数',
      'profiles.field.plan_above_files.desc': 'この数より多くのファイルを変更する前に事前計画を求めます（0 で無効）。',
      'profiles.field.replan_errors.title': '同一エラーで再計画する回数',
      'profiles.field.replan_errors.desc': '同じエラーがこの回数連続したらアプローチの見直しを促します（0 で無効）。',
      'profiles.field.review_strictness.title': 'レビュー厳格度',
      'profiles.field.review_strictness.desc': '完了前にクロスモデル検証ゲートが変更をチェックする厳しさ。',
      'profiles.field.middleware.title': '有効なミドルウェア',
      'profiles.field.middleware.desc': 'このプロファイルを使用するターンで有効化する処理フック。',
      'profiles.review.standard': '標準',
      'profiles.review.strict': '厳格',
      'profiles.review.mandatory': '必須',
      'profiles.sec.advanced.title': 'エンジン連携とプロンプト追加',
      'profiles.sec.advanced.desc': '思考トレースの扱い、キャッシュヒント、静的・動的な追加プロンプトを設定します。',
      'profiles.field.reasoning_mode.title': '思考トレースの保持',
      'profiles.field.reasoning_mode.desc': '後続ターンで過去の思考ブロックをどのように引き継ぐかを指定します。',
      'profiles.field.cache_hint.title': 'プロンプトキャッシュ方式',
      'profiles.field.cache_hint.desc': 'エンジンに伝える KV キャッシュ再利用ヒントの方式。',
      'profiles.field.force_tool_auto.title': 'ツール選択を自動に固定',
      'profiles.field.force_tool_auto.desc': 'エンジン固有のツール呼び出しループを防ぐため、常に tool_choice=auto を指定します。',
      'profiles.field.disable_native_tools.title': 'エンジン内蔵ツールを無効化',
      'profiles.field.disable_native_tools.desc': 'すべてのファイル操作やコマンド実行を Ace Lab MCP ツール経由のみに統一します。',
      'profiles.field.static_prefix.title': '静的プレフィックス追記',
      'profiles.field.static_prefix.desc': 'セッション開始時のキャッシュ可能なシステムプロンプト末尾に追記されます。',
      'profiles.field.dynamic_tail.title': '動的テール再固定テキスト',
      'profiles.field.dynamic_tail.desc': '最新ターン付近に挿入されます。使用可能な変数: {project_monograms}, {worktree_path}, {target_paths}, {gate_names}, {remaining_strikes}。',
      'profiles.reasoning.preserve_all': 'すべて保持',
      'profiles.reasoning.purge_on_user_turn': '新規ユーザー発言で消去',
      'profiles.reasoning.none': '使用しない',
      'profiles.cache.implicit_prefix': '自動プレフィックスキャッシュ',
      'profiles.cache.explicit_breakpoints': '明示的キャッシュ区切り',
      'profiles.engines.title': '設定済みエンジン',
      'profiles.engines.empty': 'エンジンが設定されていません。',
      'profiles.engines.command': 'コマンド',
      'profiles.engines.steer': 'ターン中ステア',
      'profiles.engines.queue_only': 'キュー待機のみ',
      'profiles.engines.fork': 'セッション分岐',
      'profiles.engines.load': 'セッション再読込',
      'profiles.engines.hook': 'ツール実行前フック',
      'profiles.engines.supported': '対応',
      'profiles.engines.unsupported': '非対応',
      'profiles.audits.title': 'ロール互換性監査',
      'profiles.audits.empty': 'ロール監査データがありません。',
      'profiles.audits.passed': '合格',
      'profiles.audits.warning': '警告',
      'profiles.audits.no_warnings': 'エンジンの機能とプロファイル要件が一致しています。',
      'profiles.overrides.title': '有効な機能スロット上書き',
      'profiles.overrides.none': 'すべての機能スロットが設定ファイルの既定値を使用しています。',
      'knowledge.epoch.pill': 'エポック #{n}',
      'knowledge.consolidate_now': '今すぐ統合',
      'knowledge.consolidating': '統合中…',
      'knowledge.consolidate_started': 'バックグラウンドで統合を開始しました',
      'knowledge.consolidate_already_running': '統合処理はすでにバックグラウンドで実行中です',
      'knowledge.consolidating_batch': '統合中 ({batch}/{total})…',
      'knowledge.consolidate_done_toast': '統合完了 (エポック #{epoch}): 適用 {approved}・却下 {rejected}・保留 {deferred}・マクロ {macros}・アーカイブ {archived}',
      'knowledge.consolidate_failed': '統合処理に失敗しました',
      'knowledge.adjudication.auto_applied': '自動適用',
      'knowledge.adjudication.critic_pass': '検証通過',
      'knowledge.adjudication.deferred_dirty': '保留 (未コミット変更あり)',
      'knowledge.adjudication.deferred_human': '保留 (手動確認)',
      'knowledge.adjudication.auto_rejected': '自動却下',
      'knowledge.adjudication.score': 'スコア {score}',
      'knowledge.adjudication.rationale_label': '判定理由',
      'knowledge.adjudication.guard_label': 'ガード',
      'knowledge.adjudication.retry_after': '再試行予定: {time}',
      'knowledge.adjudication.actor.auto_critic': '自動批評',
      'knowledge.adjudication.actor.human': '手動',
      'knowledge.items.active_title': '有効なナレッジ項目',
      'knowledge.items.active_empty': 'このスコープに追跡中の有効なナレッジ項目はまだありません。',
      'knowledge.items.archived_title': 'アーカイブ済みナレッジ',
      'knowledge.items.archived_empty': 'このスコープにアーカイブ済みのナレッジ項目はありません。',
      'knowledge.items.show_archived': 'アーカイブを表示 ({count})',
      'knowledge.items.hide_archived': 'アーカイブを隠す ({count})',
      'knowledge.items.pinned_badge': '固定中',
      'knowledge.items.pin': '固定',
      'knowledge.items.unpin': '固定解除',
      'knowledge.items.archive': 'アーカイブ',
      'knowledge.items.restore': '復元',
      'knowledge.items.pinned_toast': 'ナレッジ項目を固定しました',
      'knowledge.items.unpinned_toast': 'ナレッジ項目の固定を解除しました',
      'knowledge.items.archived_toast': 'ナレッジ項目をアーカイブしました',
      'knowledge.items.restored_toast': 'ナレッジ項目を復元しました',
      'knowledge.items.stats_hits': '一致 {hits}/{opps}',
      'knowledge.items.stats_injects': '注入 {n}',
      'knowledge.items.stats_helpful': '有効 {n}',
      'knowledge.items.stats_harmful': '有害 {n}',
      'knowledge.items.created_epoch': '作成 エポック #{n}',
      'knowledge.items.last_hit_epoch': '最終一致 エポック #{n}',
      'knowledge.items.archive_reason_label': 'アーカイブ理由',
      'knowledge.items.kind.always_on_fact': '常駐ファクト',
      'knowledge.items.kind.path_gated_fact': 'パス条件ファクト',
      'knowledge.items.kind.always_on_rule': '常駐ルール',
      'knowledge.items.kind.path_gated_rule': 'パス条件ルール',
      'knowledge.items.kind.skill': 'スキル',
      'knowledge.items.kind.tool_macro': 'ツールマクロ',
      'knowledge.items.origin.manual': '手動',
      'knowledge.items.origin.config': '設定',
      'knowledge.items.origin.human_approved': '手動承認',
      'knowledge.items.origin.auto_adjudicated': '自動審査',
      'knowledge.items.origin.auto_macro': '自動抽出',
      'knowledge.items.reason.human_archived': '手動アーカイブ',
      'knowledge.items.reason.idle_pruned': 'アイドル期間超過で自動整理',
      'knowledge.items.reason.dead_path': '対象パス削除',
      'knowledge.items.reason.superseded': '新しい項目で置換',
      'knowledge.items.reason.harmful_feedback': '有害フィードバック',
      'knowledge.tab.macros': 'マクロ',
      'knowledge.metric.active_macros': '有効マクロ',
      'knowledge.macros.active_title': '有効なマクロ',
      'knowledge.macros.active_empty': 'このスコープに有効なマクロはありません。プロジェクトの gate:* マクロや自動抽出された auto-* マクロがここに表示されます。',
      'knowledge.macros.archived_title': 'アーカイブ済みマクロ',
      'knowledge.macros.archived_empty': 'このスコープにアーカイブ済みのマクロはありません。',
      'knowledge.macros.show_archived': 'アーカイブ済みマクロを表示 ({count})',
      'knowledge.macros.hide_archived': 'アーカイブ済みマクロを隠す ({count})',
      'knowledge.macros.badge_gate': 'ゲート',
      'knowledge.macros.badge_auto': '自動抽出',
      'knowledge.macros.badge_custom': 'カスタム',
      'knowledge.macros.badge_readonly': '読取専用',
      'knowledge.macros.runner': '実行方式: {runner}',
      'knowledge.macros.runs': '実行数: {runs}',
      'knowledge.macros.run_stats': '実行 {runs}回 (成功 {ok} / 失敗 {fail})',
      'knowledge.macros.last_used_epoch': '最終使用 エポック #{n}',
      'knowledge.macros.pinned_toast': 'マクロを固定しました',
      'knowledge.macros.unpinned_toast': 'マクロの固定を解除しました',
      'knowledge.macros.archived_toast': 'マクロをアーカイブしました',
      'knowledge.macros.restored_toast': 'マクロを復元しました',
      'settings.learning.group_title': 'ナレッジと自律学習',
      'settings.learning.auto_adjudicate.label': '提案の自動審査・適用',
      'settings.learning.auto_adjudicate.desc': '統合処理中にレビュー批評モデルが未審査のナレッジ提案を自動で承認・却下できるようにします。',
      'settings.learning.full_auto_consolidate.label': '完全自律統合（手動確認なし）',
      'settings.learning.full_auto_consolidate.desc': 'ナレッジ提案を人の手動確認に回さず、エージェント側で承認・統合または却下まで完結します（シークレット検査などの安全ガードは維持）。',
      'settings.learning.auto_macro_synthesis.label': 'ツールマクロの自動合成',
      'settings.learning.auto_macro_synthesis.desc': '統合処理中に繰り返し実行されるコマンド列を抽出し、再利用可能な auto-* マクロを自動合成します。',
      'settings.learning.prune_idle_epochs.label': 'アイドル知識の整理しきい値 (エポック)',
      'settings.learning.prune_idle_epochs.desc': '未使用かつ未固定のナレッジを自動アーカイブするまでのアイドルエポック数（0 でデーモン既定値を継承、10〜1000）。',
      'settings.learning.prune_idle_epochs.inherit': 'デーモン既定値を継承',
      'settings.learning.prune_idle_epochs.overridden': '上書き中: {val} エポック · 0 = デーモン既定値を継承',
      'settings.learning.prune_idle_epochs.unit': 'エポック',
      'settings.learning.prune_idle_epochs.invalid': '0（デーモン既定値を継承）または 10〜1000 の整数を入力してください。',
      'swarm.title': 'スウォーム',
      'swarm.subtitle': '読み取り専用レンズの並列実行、リアルタイム進捗、検証済み合意指摘を確認します。',
      'swarm.refresh': '更新',
      'swarm.empty': 'スウォーム実行はまだありません。チャットから読み取り専用スウォームを開始すると、並列レンズと合意指摘を確認できます。',
      'swarm.runs_list_title': 'スウォーム履歴',
      'swarm.runs_aria': 'スウォーム履歴一覧',
      'swarm.origin_chat': '起動元チャット',
      'swarm.cancel': 'キャンセル',
      'swarm.delete': '削除',
      'swarm.steer': '指示を送信',
      'swarm.steer_placeholder': '実行中のスウォームメンバーへ指示を送信…',
      'swarm.steer_aria': '実行中のスウォームメンバーへ指示を送信',
      'swarm.metric_members_quorum': 'メンバー / 定足数',
      'swarm.metric_est_cost': '推定コスト',
      'swarm.metric_cache_hit': 'キャッシュ率',
      'swarm.quorum_fmt': '{done}/{total} (定足数 {quorum})',
      'swarm.members_heading': 'メンバー',
      'swarm.members_loading': 'メンバー詳細を読み込み中…',
      'swarm.cancel_member': 'メンバーを中止',
      'swarm.role_anchor': 'アンカー',
      'swarm.role_lens': 'レンズ',
      'swarm.iso_blind': '独立評価',
      'swarm.iso_shared_board': '共有ボード',
      'swarm.anchor_adjudicated': 'アンカー裁定済み',
      'swarm.drift_default': 'スウォーム実行中にワークスペースが変更されました。',
      'swarm.findings_heading': '合意指摘',
      'swarm.findings_pending': '統合が完了すると、合意指摘がここに表示されます。',
      'swarm.findings_empty': '報告された合意指摘はありません。',
      'swarm.finding_untitled': '（無題の指摘）',
      'swarm.finding_members': 'メンバー: {list}',
      'swarm.finding_suggested_fix': '修正案',
      'swarm.rejected_heading': '却下された指摘',
      'swarm.rejected_empty': '却下された指摘はありません。',
      'swarm.entries_heading': 'ボード記録',
      'swarm.entries_empty': 'ボード記録はありません。',
      'swarm.notes_heading': 'メモと未解決の疑問',
      'swarm.notes_sub': 'メモ',
      'swarm.open_questions_sub': '未解決の疑問',
      'swarm.notes_empty': 'メモや未解決の疑問はありません。',
      'swarm.member_tools': 'ツール {n}回',
      'swarm.member_tokens': '入力 {in} · 出力 {out}',
      'swarm.member_cache': 'キャッシュ {pct}%',
      'swarm.thinking_prefix': '[思考中]',
      'swarm.inline_members': 'メンバー {done}/{total}',
      'swarm.inline_verified': '検証済 {n}件',
      'swarm.inline_verified_ratio': '検証済 {verified}/{total}件',
      'swarm.open_swarm': 'Swarmを開く',
      'swarm.status.queued': '待機中',
      'swarm.status.running': '実行中',
      'swarm.status.adjudicating': '裁定中',
      'swarm.status.synthesizing': '統合中',
      'swarm.status.done': '完了',
      'swarm.status.partial_done': '一部完了',
      'swarm.status.failed': '失敗',
      'swarm.status.timed_out': 'タイムアウト',
      'swarm.status.canceled': 'キャンセル済',
      'swarm.verify.confirmed': '確定',
      'swarm.verify.verified': '検証済',
      'swarm.verify.unverified': '未検証',
      'swarm.verify.refuted': '棄却',
      'swarm.verify.snippet_mismatch': 'スニペット不一致',
      'swarm.verify.file_missing': 'ファイル不在',
      'swarm.entry_kind.finding': '指摘',
      'swarm.entry_kind.note': 'メモ',
      'swarm.entry_kind.question': '質問',
      'swarm.entry_kind.answer': '回答',
      'swarm.entry_kind.claim': '主張',
      'swarm.entry_kind.adjudication': '裁定',
      'swarm.kind.explore': '探索',
      'swarm.kind.plan': '計画',
      'swarm.kind.review': 'レビュー',
      'swarm.kind.custom': 'カスタム',
      'swarm.preset.explore': '探索',
      'swarm.preset.plan': '計画',
      'swarm.preset.review': 'レビュー',
      'swarm.preset.final_review': '最終レビュー',
      'swarm.toast.canceled': 'スウォーム実行をキャンセルしました',
      'swarm.toast.member_canceled': 'スウォームメンバーを中止しました',
      'swarm.toast.steered': 'スウォームへ指示を送信しました',
      'swarm.toast.updated': 'スウォームを更新しました',
      'swarm.toast.control_failed': 'スウォーム操作に失敗しました',
      'swarm.toast.deleted': 'スウォーム実行を削除しました',
      'swarm.toast.delete_failed': 'スウォーム実行の削除に失敗しました',
      'swarm.toast.enter_steer': '先に指示内容を入力してください',
      'swarm.toast.load_failed': 'スウォーム一覧の読み込みに失敗しました',
      'swarm.toast.refresh_failed': 'スウォーム一覧の更新に失敗しました',
      'swarm.toast.detail_failed': 'スウォーム詳細の読み込みに失敗しました',
      'swarm.toast.open_session_failed': 'セッションを開けませんでした',
      'rewind.title': '巻き戻し',
      'rewind.title_turn': 'ターン #{turn} へ巻き戻し',
      'rewind.no_checkpoints': 'このセッションにはチェックポイントが記録されていません。',
      'rewind.side_session_disabled': 'サイドセッションでは巻き戻しを利用できません。',
      'rewind.turn_label': 'チェックポイントのターン',
      'rewind.turn_item': 'ターン #{turn}',
      'rewind.preview_heading': 'プレビュー（ドライラン）',
      'rewind.preview_loading': 'プレビューを実行中…',
      'rewind.preview_error': 'プレビューに失敗しました: {message}',
      'rewind.affected_files': '影響を受けるファイル',
      'rewind.agent_untracked': 'エージェントが作成した未追跡ファイル',
      'rewind.preserved_untracked': '保持される未追跡ファイル',
      'rewind.skipped_paths': 'スキップされたパス（復元されません）',
      'rewind.none': 'なし',
      'rewind.mode_heading': '巻き戻しモード',
      'rewind.mode_code_only': 'コードのみ',
      'rewind.mode_code_only_desc': 'チェックポイントのワークスペースファイルだけを復元し、会話コンテキストは変更しません。',
      'rewind.mode_both': 'コードとコンテキストを復元',
      'rewind.mode_both_desc': '実行中のワーカーを停止し、ファイルを復元して、切り詰めたターンを新しいセッションへ再生します。',
      'rewind.mode_context_only': 'コンテキストのみ',
      'rewind.mode_context_only_desc': '会話コンテキストだけを巻き戻し、ワークスペースのファイルは変更しません。',
      'rewind.run_btn': '巻き戻しを実行',
      'rewind.close': '閉じる',
      'rewind.target_turn': '対象のチェックポイントターン',
      'rewind.turn_option': 'ターン #{turn}',
      'rewind.turn_option_title': 'ターン #{turn} への巻き戻しをプレビュー',
      'rewind.modes_aria': '巻き戻しモード',
      'rewind.both_hint': 'コードとコンテキストを復元すると、実行中の ACP ワーカーを停止し、切り詰めたターンを新しいセッションへ再生します。',
      'route.session_missing_toast': 'そのセッションは見つかりません。最新のセッションを開きました。',
      'route.swarm_missing_toast': 'そのスウォーム実行は見つかりません。最新の実行を開きました。',
      'route.flow_missing_toast': 'そのフロー実行は見つかりません。',
      'route.profile_missing_toast': 'そのプロファイルは見つかりません。既定のプロファイルを開きました。',
      'route.file_missing_toast': 'そのワークスペースファイルを開けませんでした。',
      'route.hydrate_failed': 'ハイドレーションに失敗しました',
      'shortcut.project_toast': 'Alt+{key} → プロジェクト {code}',
      'common.copy_unavailable': 'コピーできません',
      'modal.close_aria': 'モーダルを閉じる',
      'modal.access_token_aria': 'アクセストークン',
      'modal.auth_token_required': 'アクセストークンが必要です。',
      'modal.auth_failed': '認証に失敗しました',
      'modal.select_flow_run_first': '先にフロー実行を選択してください',
      'modal.flow_cancelled': 'キャンセル済みのフロー実行にはノードを追加できません',
      'modal.advanced_json_empty': '詳細 JSON ペイロードが空です。',
      'modal.target_flow_run_required': '対象のフロー実行 ID が必要です。',
      'modal.invalid_json': 'JSON が無効です: {detail}',
      'modal.advanced_json_not_object': '詳細 JSON ペイロードは JSON オブジェクトである必要があります。',
      'modal.flow_title_required': 'フロータイトルが必要です。',
      'modal.invalid_flow_dag': 'フロー DAG の設定が無効です。',
      'modal.nodes_added_toast': 'フローにノードを追加しました',
      'modal.flow_started_toast': 'フロー DAG を開始しました',
      'modal.flow_title_placeholder': '短いフロータイトル…',
      'modal.node_title_placeholder': 'ノードタイトル…',
      'modal.node_title_aria': 'ノード {index} のタイトル',
      'modal.node_id_aria': 'ノード {index} の ID',
      'modal.remove_node_aria': 'ノード {index} を削除',
      'files.close_aria': 'ワークスペースファイルを閉じる',
      'files.filter_placeholder': '現在のディレクトリを絞り込み…',
      'files.filter_aria': 'ファイルを絞り込み',
      'files.select_session_toast': 'ワークスペースファイルを表示するには、先にセッションを選択してください',
      'files.list_failed': 'ファイル一覧の取得に失敗しました',
      'files.open_failed': 'ファイルを開けませんでした',
      'menu.model_section': 'モデル',
      'menu.reasoning_effort_section': '推論強度',
      'menu.copied_code_block': 'コードブロックをコピーしました',
      'menu.copied_markdown': 'Markdown をコピーしました',
      'menu.copied_plain': 'プレーンテキストをコピーしました',
      'menu.exported_thread_toast': 'スレッドを Markdown としてクリップボードに書き出しました',
      'markdown.file_link_title': '{path} を開く',
      'markdown.copy': 'コピー',
      'markdown.copied': 'コピー済み',
      'markdown.copy_failed': 'コピーできません',
      'markdown.clipboard_unavailable': 'クリップボードを使えません',
      'new_session.draft_meta': '下書き',
      'new_session.saved_drafts': '保存された下書き',
      'new_session.quick_start': 'クイック開始（遅延下書き）',
      'new_session.general_scratch': 'General · スクラッチ',
      'new_session.one_click': '1クリック',
      'new_session.recent_projects': '最近のプロジェクト',
      'session.rename': 'セッション名を変更…',
      'session.rewind': 'チェックポイントへ戻る…',
      'session.compact_handoff': '圧縮して引き継ぎ',
      'session.export_md': 'Markdownで書き出す',
      'session.unarchive': 'アーカイブを解除',
      'session.archive': 'セッションをアーカイブ',
      'session.delete': 'セッションを削除',
      'session.unattended_auto': '無人自動実行',
      'workers.quota_cache': '24hキャッシュ {pct}%',
      'workers.quota_fallback': 'フォールバック → {target}',
      'workers.quota_limit': '上限到達',
      'workers.quota_warn': 'クォータ警告',
      'workers.quota_buckets': 'クォータバケット',
      'workers.swarms': 'スウォーム',
      'workers.stop_all': 'すべて停止 ({count})',
      'workers.confirm_stop_all': 'すべて停止を確定 ({count})',
      'modal.cancel': 'キャンセル',
      'side.reset_title': 'サイドセッションの会話をリセット',
      'side.model_settings_title': 'サイドセッションのモデルを設定で変更',
      'side.stop_aria': 'サイドセッションを停止',
      'side.stop': '停止',
      'side.send_aria': 'サイドセッションへ送信',
      'side.loading': '読み込み中…',
      'side.retry': '再試行',
      'side.state_thinking': '思考中…',
      'side.state_streaming': '出力中…',
      'side.state_working': '作業中…',
      'side.starting_turn': 'ターンを開始中…',
      'side.thought': '思考',
      'side.input_placeholder_ctrl': '読み取り専用の質問を入力（Ctrl+Enter で送信）…',
      'side.hint_ctrl': 'Ctrl+Enter で送信 · 読み取り専用',
      'side.hint_enter': 'Enter で送信 · Shift+Enter で改行 · 読み取り専用',
      'side.input_aria': 'サイドセッションのメッセージ入力',
      'side.reset_toast': 'サイドセッションをリセットしました',
      'side.stopped_toast': 'サイドセッションを停止しました',
      'chat.unattended_summary': '無人実行 · 自律判断 {count} 件',
      'chat.rewind_checkpoint': 'チェックポイントへ戻る',
      'chat.tool_explored': '{targets} を探索',
      'chat.tool_io_diff': '差分',
      'chat.tool_io_input': 'コマンド・入力',
      'chat.tool_io_output': '出力',
      'chat.tool_no_payload': '取得できた内容はありません。',
      'chat.sending': '送信中…',
      'chat.send_failed': '送信に失敗: {detail}',
      'chat.request_error': 'リクエストエラー',
      'chat.retry': '再試行',
      'chat.dismiss_failed_aria': '失敗したメッセージを閉じる',
      'chat.draft_saved': '下書きに自動保存しました',
      'chat.save_draft': '下書きを保存',
      'chat.discard': '破棄',
      'chat.no_session_title': 'セッションが未選択です',
      'chat.no_session_sub': 'サイドバーからセッションを選ぶか、+ New で一般またはプロジェクトのチャットを開始します。',
      'chat.loading_earlier': '以前のメッセージを読み込み中…',
      'chat.load_earlier': '以前のメッセージを読み込む',
      'chat.copy_markdown': 'Markdown をコピー',
      'chat.more_turn_actions': 'その他の操作',
      'chat.queued_badge': '待機中',
      'chat.cancel_queued': '待機中のプロンプトを取り消す',
      'chat.mode_ask': '相談',
      'chat.mode_act': '実行',
      'chat.stopping': '停止中…',
      'chat.stop': '停止',
      'chat.steer': '介入',
      'chat.more_send_options': '送信オプション',
      'chat.queue_next': '次を予約',
      'flow.copy_branch': 'ブランチ名をコピー',
      'flow.copy_worktree': 'ワークツリーパスをコピー',
      'flow.command': 'コマンド',
      'flow.selection_rubric': '選択基準',
      'flow.copy': 'コピー',
      'flow.open_chat': 'チャットを開く',
      'flow.cancel': 'キャンセル',
      'flow.steer_placeholder': '実行中ノードへ指示…',
      'flow.steer': '指示',
      'flow.ack': '確認済み',
      'flow.retry': '再試行',
      'flow.skip': 'スキップ',
      'flow.skip_cancel': 'スキップ / キャンセル',
      'flow.close_inspector': 'ノードインスペクタを閉じる',
      'knowledge.reflect_keep_base_short': '振り返り抽出完了: KEEP_BASE',
      'profiles.field.handoff_pct.invalid': '引き継ぎ開始しきい値は 1〜99 の整数で指定してください。',
      'profiles.field.context_window_tokens.invalid': 'コンテキスト上限は 0 以上の整数（トークン数）で指定してください。',
      'settings.concurrency.overridden': '上書き中',
      'settings.slot.reset_short': 'リセット',
      'settings.retention.count_value': '{n}{unit}',
      'settings.quota_buckets.group_title': 'クォータバケット',
      'settings.quota_buckets.empty': 'クォータバケットの計測データはまだありません。',
      'settings.quota_buckets.blocked': '上限到達',
      'settings.quota_buckets.warning': '警告',
      'settings.quota_buckets.ok': '正常',
      'settings.quota_buckets.soft_fallback': 'ソフトフォールバック',
      'settings.quota_buckets.fallback': 'フォールバック',
      'settings.quota_buckets.cache_24h': '24hキャッシュ',
      'settings.quota_buckets.daily': '日次コスト',
      'settings.quota_buckets.rolling_24h': '24時間移動枠',
      'settings.quota_buckets.monthly': '月次サイクル',
      'settings.quota_buckets.cache_hit': '24hキャッシュ率',
      'settings.loading': '読み込み中…',
      'settings.slot.default_prefix': '既定: {val}',
      'settings.send_key.enter_short': 'Enter',
      'settings.send_key.ctrl_enter_short': 'Ctrl+Enter',
      'settings.notify_test_short': 'テスト',
      'settings.plugins.cap.jobs': 'ジョブ',
      'settings.system.enabled': '有効',
      'settings.system.disabled': '無効',
      'settings.system.attached': '接続済み',
      'settings.system.not_attached': '未接続',
      'settings.system.quota_mode': 'クォータモード',
      'settings.system.auth_enabled': 'トークン認証',
      'settings.system.archive_attached': 'アーカイブ DB',
      'settings.system.disallow_models': '禁止モデルルール',
      'settings.reset.armed_announce': 'リセット確認待ちです。3秒以内に「リセットを確定」を押すと初期化されます。Escape でキャンセルできます。',
      'settings.nav_aria': '設定セクション',
      'settings.models_scope': '新しいセッション、未送信の下書き、次回以降の実行に適用されます。進行中のセッションは現在のモデルを維持します。',
      'settings.agent_language.scope_desc': '対話チャットの応答本文に適用されます。コード・コミット・自律フローワーカーには影響しません。',
      'settings.system.ops_title': '運用・インスペクタ',
      'settings.retention.invalid_range_unit': '{min}〜{max} {unit}の範囲で整数を入力してください。',
      'swarm.history_label': 'スウォーム実行',
      'a11y.workspace_status': 'ワークスペースの状態',
      'a11y.primary_nav': 'メインナビゲーション',
      'a11y.mobile_nav': 'モバイルナビゲーション',
      'top.workers_status': '稼働ワーカーとシステム状態',
      'top.workers_quota': 'ワーカーとクォータ',
      'nav.sessions_projects': 'セッションとプロジェクト',
      'nav.chat_workspace': 'チャットワークスペース',
      'sidebar.resize': 'サイドバーの幅を調整',
      'resizer.drag_reset': 'ドラッグでサイズ変更 · ダブルクリックでリセット',
      'chat.switch_project_session': 'プロジェクトまたはセッションを切り替え',
      'chat.session_menu': 'セッションメニュー',
      'composer.phone_menu': '添付・モード・モデル・無人実行',
      'composer.phone_meta': '既定以外のモードまたはモデル',
      'composer.mode_toggle': '実行モードを切り替え（相談・実行）',
      'composer.mode_toggle_title': 'クリックで相談と実行を切り替え',
      'composer.model_switch': 'モデルプロファイルを切り替え',
      'composer.effort_select': '推論強度を選択',
      'composer.unattended_off': '無人実行モードを解除',
      'files.resize': 'ファイルビューアの幅を調整',
      'files.panel_aria': 'ワークスペースのファイル',
      'side_session.resize': 'サイドセッションの幅を調整',
      'side_session.panel_aria': 'サイドセッション',
      'flow.inspector_resize': 'ノードインスペクタの幅を調整',
      'flow.inspector_aria': 'ノードインスペクタ',
      'handoff.gate_evidence_no_ui': 'ゲート証跡（UIなし）',
      'handoff.alt_before_capture': '変更前のキャプチャ {viewport}',
      'handoff.alt_after_capture': '変更後のキャプチャ {viewport}',
      'handoff.no_image_blob': '画像データなし',
      'handoff.open_lightbox_full': '全画面の比較ビューを開く',
      'handoff.before_label': '変更前 · {viewport}',
      'handoff.after_label_diff': '変更後 · {viewport}（差分 {diff}）',
      'handoff.page_alt': 'ページ {n}',
      'handoff.page_of': 'ページ {n} / {total}',
      'handoff.open_gallery_lightbox': 'ギャラリービューを開く',
      'handoff.show_remaining_captures': '残り {count} 件のキャプチャを表示',
      'handoff.expand': '展開',
      'handoff.open_sweep_lightbox': 'スイープビューを開く',
      'handoff.top_anomaly_highlights': '上位の異常ハイライト: {shown} / {total}',
      'handoff.dom_invariants_pass': 'DOM 不変条件 合格',
      'handoff.dom_violations': 'DOM 違反 {count} 件',
      'handoff.vlm_prefix': 'VLM: {verdict}',
      'handoff.inspect_changed_files': '変更ファイルを確認',
      'handoff.quote_to_composer': 'コンポーザへ引用',
      'handoff.evidence_action_needed': '視覚証跡 · 要対応',
      'handoff.evidence_check': '視覚証跡 · {check}',
      'handoff.badge_privileged': '特権・破壊的',
      'handoff.badge_standard': '通常コマンド',
      'handoff.copy': 'コピー',
      'handoff.probe_details': 'プローブ詳細（読み取り専用）',
      'handoff.inspect': '確認',
      'handoff.probe_tag': ' · プローブ',
      'handoff.answered_consumed': '回答済み（単回 CAS 消費済み）',
      'handoff.submitting': '返信を送信中 / プローブ実行中…',
      'handoff.probe_countdown': '2.5秒後に送信して verify_probe を実行: "{text}"',
      'handoff.cancel': 'キャンセル',
      'handoff.other_reply': 'その他の返信',
      'handoff.free_input_placeholder': '状況を記入するかエラーログを貼り付け (card: {card})',
      'handoff.free_input_aria': 'ハンドオフの自由記述返信',
      'handoff.send': '送信',
      'handoff.alt_before': '変更前',
      'handoff.alt_after': '変更後',
      'handoff.alt_before_layer': '変更前レイヤー',
      'handoff.alt_after_layer': '変更後レイヤー',
      'handoff.alt_diff_highlight': '差分ハイライト',
      'handoff.no_image': '画像なし',
      'handoff.new_surface': '新規サーフェス',
      'handoff.no_raster_images': 'スライダー比較に使える画像がありません。',
      'handoff.slider_aria': '変更前後の比較スライダー',
      'handoff.slider_readout': '{after}% 変更後 / {before}% 変更前',
      'handoff.diff_highlight_summary': '差分ハイライト · {viewport} · {pct} の画素が変化',
      'handoff.no_diff_heatmap': '差分ヒートマップは保存されていません。',
      'handoff.filmstrip_aria': '証跡キャプチャ',
      'handoff.capture_n': 'キャプチャ {n}',
      'handoff.lightbox_title': '視覚証跡（{viewport}{count}）',
      'handoff.close_modal': 'モーダルを閉じる',
      'handoff.mode_side_by_side': '並べて比較',
      'handoff.mode_slider': 'スライダー',
      'handoff.mode_diff': '差分ハイライト',
      'handoff.quoted_toast': '{hash} をコンポーザへ引用しました',
      'review_pins.tray_title': 'レビューピン ({count})',
      'review_pins.send_batch_steer': 'まとめて介入送信',
      'review_pins.sending': '送信中…',
      'review_pins.clear_all': 'すべて削除',
      'review_pins.remove_pin': 'ピンを削除',
      'review_pins.kind_diff': '差分',
      'review_pins.kind_visual': '視覚',
      'review_pins.add_pin': 'ピン追加',
      'review_pins.cancel': 'キャンセル',
      'review_pins.comment_placeholder': 'このピンのレビューコメントを入力…',
      'review_pins.comment_aria': 'レビューピンのコメント',
      'review_pins.pin_line_aria': '行 {line} にレビューコメントをピン留め',
      'review_pins.pin_range_label': '{path} L{start}–L{end} をピン留め',
      'review_pins.pin_single_label': '{path} L{start} をピン留め',
      'review_pins.pin_capture': 'コメントをピン留め',
      'review_pins.pin_violation': 'ピン留め',
      'review_pins.pin_visual_label': '視覚証跡をピン留め ({target})',
      'review_pins.added_toast': 'レビューコメントをピン留めしました ({count})',
      'review_pins.sent_toast': '{count} 件のレビューピンを介入送信しました',
      'review_pins.err_empty_comment': 'ピンを追加する前にコメントを入力してください。',
      'review_pins.err_max_pins': 'レビューピンの上限（{max} 件）に達しました。',
      'review_pins.err_max_bytes': 'バッチ介入ペイロードが上限（{max_kib} KiB）を超えています。',
      'review_pins.err_no_session': 'レビューピンを送信する前にアクティブなセッションを選択してください。',
      'review_pins.err_no_pins': '待機中のレビューピンがありません。',
      'review_pins.err_send_failed': 'バッチ介入送信に失敗しました（{error}）。ピンは保持されています。',
      'handoff.copied_command': 'コマンドをコピーしました',
      'handoff.probe_canceled_toast': 'verify_probe をキャンセルしました',
      'handoff.probe_result_toast': 'プローブ {status}（終了コード {code}）',
      'handoff.dispatch_failed_toast': '返信は保存されましたが配送に失敗: {error}',
      'handoff.reply_sent_toast': '返信を送信しました（CAS 消費済み）',
      'handoff.refresh_failed_toast': 'セッション状態の更新に失敗しました',
      'handoff.session_busy': 'セッションが実行中です',
      'handoff.already_consumed': '回答済みです（409 CAS 競合）',
      'handoff.reply_failed': '返信の送信に失敗しました',
      'chat.flow_retry': '再試行',
      'chat.flow_ack': '確認',
      'chat.inline_cancel': 'キャンセル',
      'chat.flow_canvas': 'キャンバス',
      'chat.flow_infra_error': 'インフラエラー',
      'chat.flow_failed': '失敗',
      'chat.flow_wave': 'フロー第{wave}波/{total} · {status}',
      'chat.tool_status_running': '実行中',
      'chat.tool_status_done': '完了',
      'chat.tool_status_failed': '失敗',
      'chat.analyzing_workspace': 'ワークスペースを解析中…',
      'chat.starting_reasoning': '推論トレースを開始中…',
      'chat.starting_turn': 'ターンを開始中…',
      'chat.flow_progress_updated': 'フローの進捗を更新しました',
      'chat.unattended_empty': '可逆な自律判断はここに自動で記録されます。',
      'chat.unattended_pill': '自動',
      'chat.unattended_suffix': ' · 自動',
      'chat.remove_attachment': '添付を削除',
      'chat.queue_next_aria': '次を予約',
      'chat.draft_lazy_badge': '{project}（遅延下書き）',
      'chat.draft_scoped_project': '{project} の下書き。最初のメッセージを送るとセッションとワークスペースが作成されます。',
      'chat.draft_projectless': 'プロジェクト未割当 [GN] の下書き。最初のメッセージを送ると独立したスクラッチワークスペースが作成され、後から任意のプロジェクトへ昇格できます。',
      'chat.queued_engine_toast': 'エンジンが次のターン向けにプロンプトを予約しました',
      'chat.queued_toast': '次のターン向けにプロンプトを予約しました',
      'chat.send_failed_err': '送信に失敗しました',
      'chat.mode_ask_toast': '相談モード（読み取り専用・KV 維持）',
      'chat.mode_act_toast': '実行モード（KV 維持）',
      'chat.unattended_on_toast': '無人自動実行をオン',
      'chat.unattended_off_toast': '無人自動実行をオフ',
      'chat.queued_cancelled_toast': '予約したプロンプトを取り消しました',
      'chat.queued_dequeued_toast': '予約したプロンプトは既に実行開始されています',
      'chat.queued_cancel_failed_toast': '予約したプロンプトの取り消しに失敗しました',
      'chat.queued_removed_toast': '予約したプロンプトを削除しました',
      'chat.effort_set_toast': '推論強度を {effort} に設定しました',
      'chat.draft_model_set_toast': '下書きのモデルを {model} に設定しました',
      'chat.model_unchanged_toast': 'モデルは変更しませんでした（KV 維持）',
      'chat.model_switched_toast': '{model} に切り替えました（プレフィックス再構築）',
      'menu.queue_next_turn': '次のターン向けに予約',
      'menu.attach_file': 'ファイル・スクリーンショットを添付',
      'menu.mode_toggle_aria': '相談・実行モードを切り替え',
      'menu.model': 'モデル',
      'menu.on': 'オン',
      'menu.off': 'オフ',
      'menu.effort_section': '推論強度',
      'menu.project_link_empty': 'リポジトリをリンク・昇格する前に、最初のメッセージを送って下書きセッションを作成してください。',
      'menu.promote_to': '{project} へ昇格',
      'menu.no_other_projects': '他のプロジェクトは未設定です。',
      'menu.apply_links': 'リンクを適用',
      'menu.turn_meta': 'ターン #{turn}',
      'menu.no_models': 'モデルは未設定です。',
      'menu.promote_general_label': 'General をプロジェクトへ昇格',
      'menu.open_session': 'セッションを開く',
      'menu.rename_session': 'セッション名を変更…',
      'menu.toggle_unattended': '無人実行を切り替え',
      'menu.linked_repos': 'リンク済みリポジトリ…',
      'menu.promote_project': 'プロジェクトへ昇格…',
      'menu.stop_worker': 'ワーカーを停止',
      'menu.copy_code_block': 'コードブロックをコピー',
      'menu.rewind_to_turn': 'ターン #{turn} へ戻る…',
      'menu.copy_markdown': 'Markdown をコピー',
      'menu.copy_plain': 'プレーンテキストをコピー',
      'menu.quote_composer': 'コンポーザへ引用',
      'menu.export_thread_md': 'スレッドを Markdown で書き出す',
      'menu.inspect_node_logs': 'ノードログを確認',
      'menu.open_agent_chat': 'エージェントチャットを開く',
      'menu.steer_running_node': '実行中ノードへ指示…',
      'menu.retry_node': 'ノードを再試行',
      'menu.acknowledge': '確認済みにする',
      'menu.cancel_node': 'ノードをキャンセル',
      'menu.skip_cancel': 'スキップ / キャンセル',
      'menu.confirm_delete': '削除を確定',
      'menu.zero_workers': '稼働中のワーカーはありません。',
      'menu.stat_warm': 'ウォーム',
      'menu.stat_quota': 'クォータ',
      'menu.stat_leases': 'リース: {count}',
      'menu.stopping': '停止中…',
      'menu.stop': '停止',
      'menu.session_archived_toast': 'セッションをアーカイブしました',
      'menu.session_restored_toast': 'セッションを復元しました',
      'menu.reset_width_toast': '{label} の幅を {px}px に戻しました',
      'menu.reset_inspector_height_toast': 'インスペクタの高さを {px}px に戻しました',
      'menu.reset_inspector_width_toast': 'インスペクタの幅を {px}px に戻しました',
      'menu.promoted_toast': '{project} へ昇格（{imported} 件取り込み、{skipped} 件のシンボリックリンクをスキップ）',
      'menu.pin_update_failed': 'ピン留めの更新に失敗しました',
      'sidebar.unattended_title': '無人自動実行',
      'sidebar.rename_aria': 'セッション名を変更',
      'sidebar.draft_discarded_toast': '下書きを破棄しました',
      'sidebar.saved_drafts_toast': '下書きに保存しました',
      'sidebar.renamed_toast': '「{title}」に名前を変更しました',
      'sidebar.links_updated_toast': 'プロジェクトリンクを更新しました',
      'sidebar.cancelling_draft_toast': '下書きセッションを中断中…',
      'sidebar.session_stopped_toast': 'セッションを停止しました',
      'sidebar.stopped_workers_toast': '{count} 件のワーカーを停止しました',
      'sidebar.session_deleted_toast': 'セッションを削除しました',
      'sidebar.rewind_completed_toast': '巻き戻し（{mode}）が完了しました',
      'sidebar.draft_scoped_toast': 'プロジェクト配下の下書きを作成（遅延）',
      'sidebar.draft_general_toast': 'General [GN] の下書きを作成（遅延）',
      'sidebar.handoff_completed_toast': 'コンテキストの引き継ぎが完了しました',
    }
  };

  function readHideFlowSessions() {
    try {
      const raw = localStorage.getItem(HIDE_FLOW_SESSIONS_KEY);
      if (raw === null || raw === undefined) return true;
      return raw !== '0' && raw !== 'false';
    } catch (err) {
      return true;
    }
  }

  function readInspectorDock() {
    try {
      const raw = localStorage.getItem(INSPECTOR_DOCK_KEY);
      return raw === 'bottom' ? 'bottom' : 'right';
    } catch (err) {
      return 'right';
    }
  }

  function loadProjectFilterFromStorage() {
    try {
      if (typeof localStorage !== 'undefined' && localStorage && typeof localStorage.getItem === 'function') {
        const raw = localStorage.getItem(PROJECT_FILTER_STORAGE_KEY);
        const val = String(raw || '').trim();
        if (val) state.projectFilter = val;
      }
    } catch (err) {
      // Ignore storage restrictions.
    }
    return state.projectFilter || 'ALL';
  }

  function saveProjectFilterToStorage(code) {
    const val = String(code === undefined || code === null ? (state.projectFilter || 'ALL') : code).trim() || 'ALL';
    try {
      if (typeof localStorage !== 'undefined' && localStorage && typeof localStorage.setItem === 'function') {
        localStorage.setItem(PROJECT_FILTER_STORAGE_KEY, val);
      }
    } catch (err) {
      // Ignore storage quota or private browsing errors.
    }
    return val;
  }

  function saveLastChatTarget(kind, id) {
    const k = kind === 'draft' ? 'draft' : (kind === 'session' ? 'session' : '');
    const targetId = String(id || '').trim();
    if (!k || !targetId) return null;
    const target = { kind: k, id: targetId };
    state.lastChatTarget = target;
    try {
      if (typeof sessionStorage !== 'undefined' && sessionStorage && typeof sessionStorage.setItem === 'function') {
        sessionStorage.setItem(LAST_CHAT_TARGET_KEY, JSON.stringify(target));
      }
    } catch (err) {
      // Ignore storage quota or private browsing errors.
    }
    return target;
  }

  function loadLastChatTarget() {
    try {
      if (typeof sessionStorage !== 'undefined' && sessionStorage && typeof sessionStorage.getItem === 'function') {
        const raw = sessionStorage.getItem(LAST_CHAT_TARGET_KEY);
        if (raw) {
          const parsed = JSON.parse(raw);
          if (parsed && typeof parsed === 'object') {
            const k = parsed.kind === 'draft' ? 'draft' : (parsed.kind === 'session' ? 'session' : '');
            const targetId = String(parsed.id || '').trim();
            if (k && targetId) return { kind: k, id: targetId };
          }
        }
      }
    } catch (err) {
      // Ignore malformed last-chat-target payloads.
    }
    if (state.lastChatTarget && state.lastChatTarget.kind && state.lastChatTarget.id) {
      return { kind: state.lastChatTarget.kind, id: state.lastChatTarget.id };
    }
    return null;
  }

  let scrollStoreHydrated = false;

  function ensureScrollStore() {
    if (!state.scrollPositions || typeof state.scrollPositions !== 'object') state.scrollPositions = {};
    if (scrollStoreHydrated) return state.scrollPositions;
    scrollStoreHydrated = true;
    try {
      if (typeof sessionStorage !== 'undefined' && sessionStorage && typeof sessionStorage.getItem === 'function') {
        const raw = sessionStorage.getItem(SCROLL_STATE_KEY);
        if (raw) {
          const parsed = JSON.parse(raw);
          if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
            for (const k of Object.keys(parsed)) {
              const v = parsed[k];
              if (!v || typeof v !== 'object') continue;
              if (!state.scrollPositions[k]) {
                state.scrollPositions[k] = { top: Number(v.top) || 0, atBottom: Boolean(v.atBottom) };
              }
            }
          }
        }
      }
    } catch (err) {
      // Ignore malformed scroll persistence payloads.
    }
    return state.scrollPositions;
  }

  function persistScrollStore() {
    const store = state.scrollPositions || {};
    const keys = Object.keys(store);
    if (keys.length > MAX_SCROLL_ENTRIES) {
      for (const staleKey of keys.slice(0, keys.length - MAX_SCROLL_ENTRIES)) delete store[staleKey];
    }
    try {
      if (typeof sessionStorage !== 'undefined' && sessionStorage && typeof sessionStorage.setItem === 'function') {
        sessionStorage.setItem(SCROLL_STATE_KEY, JSON.stringify(store));
      }
    } catch (err) {
      // Ignore storage quota or private browsing errors.
    }
  }

  function setScrollStateEntry(key, entry) {
    const store = ensureScrollStore();
    delete store[key];
    store[key] = entry;
    persistScrollStore();
  }

  function getScrollStateEntry(key) {
    const store = ensureScrollStore();
    const v = store[key];
    if (!v || typeof v !== 'object') return null;
    return { top: Number(v.top) || 0, atBottom: Boolean(v.atBottom) };
  }

  function saveChatScrollState(sid, scrollEl) {
    const key = `chat:${sid ? String(sid) : 'draft'}`;
    const sc = scrollEl;
    if (!sc) return;
    const clientH = Number(sc.clientHeight || 0);
    const top = Number(sc.scrollTop || 0);
    const scrollH = Number(sc.scrollHeight || 0);
    const atBottom = clientH > 0 ? (scrollH - top - clientH < 48) : Boolean(state.pinnedToBottom);
    setScrollStateEntry(key, { top, atBottom });
  }

  function getSavedChatScrollState(sid) {
    const key = `chat:${sid ? String(sid) : 'draft'}`;
    return getScrollStateEntry(key);
  }

  function saveViewScrollState(viewKey, scrollEl) {
    const key = `view:${String(viewKey || '')}`;
    if (!scrollEl) return;
    setScrollStateEntry(key, { top: Number(scrollEl.scrollTop || 0), atBottom: false });
  }

  function restoreViewScrollState(viewKey, scrollEl) {
    const key = `view:${String(viewKey || '')}`;
    if (!scrollEl) return;
    const saved = getScrollStateEntry(key);
    if (!saved) return;
    scrollEl.scrollTop = Number(saved.top) || 0;
  }

  const state = {
    view: 'chat',
    projects: [],
    generalBucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
    workersSummary: { warm: 0, max_warm: 0, running: 0 },
    quota: [],
    offloadLeases: [],
    sessionsBuckets: { needs_attention: [], active_now: [], recent: [] },
    searchResults: null,
    includeArchive: false,
    hideFlowSessions: readHideFlowSessions(),
    projectFilter: 'ALL',
    searchQuery: '',
    scrollPositions: {},
    lastChatTarget: null,
    renamingSid: null,
    activeFlows: [],
    activeFlowsSig: '',
    flowCanvasHydrated: false,
    flowCanvasDirty: false,
    allFlows: [],
    flowsByID: {},
    focusedRunId: null,
    currentFlowId: null,
    currentFlow: null,
    selectedRunId: null,
    selectedNodeId: null,
    flowStatusFilter: 'all',
    flowInspectorDock: readInspectorDock(),
    flowInspectorDetail: null,
    flowInspectorLoading: false,
    flowInspectorReqSeq: 0,
    flowQuickProject: '',
    flowQuickKind: 'agent',
    currentSessionId: null,
    currentSession: null,
    draft: null,
    events: [],
    eventsHasMore: false,
    eventsOldestSeq: 0,
    loadingOlderEvents: false,
    optimisticMessages: [],
    liveTurns: {},
    stoppingSessions: new Set(),
    stoppedTurnSeqs: {},
    dequeuedQueueIds: new Set(),
    draftCreatePromises: {},
    cancelledDraftIds: new Set(),
    consumedDraftIds: new Set(),
    liveRafId: null,
    pinnedToBottom: true,
    expandedTraces: new Set(),
    expandedThinking: new Set(),
    expandedTools: new Set(),
    collapsedFailedTools: new Set(),
    collapsedOutputs: new Set(),
    expandedGroups: new Set(),
    checkpoints: [],
    promptQueue: [],
    handoffCard: null,
    renderedHandoffCardKey: null,
    lastAutoChatScrollAt: 0,
    handoffConsumedOverride: null,
    handoffSubmitting: false,
    handoffError: null,
    evidence: null,
    evCheckIdx: 0,
    evViewportIdx: 0,
    evCompare: 'side',
    evSliderPct: 60,
    reviewPins: [],
    reviewPinSending: false,
    reviewPinError: '',
    reviewPinSelectionStart: 0,
    reviewPinSelectionEnd: 0,
    reviewPinDraftOpen: false,
    reviewPinDraftTarget: null,
    opsData: null,
    tasksData: null,
    tasksFilter: 'all',
    tasksSearch: '',
    selectedTaskId: null,
    editingTaskId: null,
    runningTasks: new Set(),
    knowledgeData: null,
    knowledgeSubtab: 'proposals',
    proposalStatusFilter: 'pending',
    proposalSourceFilter: 'all',
    editingProposalId: null,
    knowledgeFactScope: 'all',
    addingFactOpen: false,
    editingOwnerProfile: false,
    editingRuleName: null,
    addingRuleOpen: false,
    knowledgeEpoch: 0,
    knowledgeGlobalEpoch: 0,
    knowledgeScopeProjectId: '',
    knowledgeItemsActive: [],
    knowledgeItemsArchived: [],
    knowledgeArchivedOpen: false,
    knowledgeMacrosActive: [],
    knowledgeMacrosArchived: [],
    knowledgeArchivedMacrosOpen: false,
    knowledgeLearningLoaded: false,
    consolidationStatus: null,
    lastToastedConsolidationJobId: '',
    profilesData: null,
    profilesSubtab: 'profiles',
    selectedProfileId: null,
    profileDraft: null,
    profileDirty: false,
    profileSaveState: 'idle',
    profileSaveError: '',
    availableModels: [],
    sessionInputs: {},
    sessionInputTombstones: {},
    newDrafts: [],
    promptDraftTombstones: {},
    lastSeq: 0,
    wsSnapshotFloorSeq: 0,
    seenSeqs: new Set(),
    hydrated: false,
    renderedHandoffCardId: null,
    attachments: [],
    draftMode: 'act',
    draftUnattended: false,
    draftPlanSwarmReviewRounds: null,
    draftImplSwarmReviewRounds: null,
    defaultRoleModel: null,
    stopAllToken: null,
    stopAllArmedLabel: null,
    stopAllInFlight: false,
    probeTimer: null,
    probeTarget: null,
    waitingSinceMs: null,
    waitingTimer: null,
    toastTimer: null,
    searchTimer: null,
    ws: null,
    wsHasConnectedOnce: false,
    wsRetryMs: 1500,
    wsReconnectTimer: null,
    popover: null,
    modalKind: null,
    modalExtra: null,
    modalPrevFocus: null,
    modalLoadSeq: 0,
    authRequired: false,
    passkeyAvailable: false,
    passkeys: [],
    passkeysBusy: false,
    clientTabId: `tab-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`,
    nowObserver: null,
    flowNowAnchor: null,
    flowCompactMode: null,
    flowNeedsInitialNowScroll: true,
    flowUserScrolledVisit: false,
    flowProgrammaticScroll: false,
    pendingOpenFlowRunId: null,
    sessionLoadSeq: 0,
    flowLoadSeq: 0,
    searchLoadSeq: 0,
    paletteLoadSeq: 0,
    filePanelOpen: false,
    fileViewMode: 'tree',
    fileRootId: 'worktree',
    fileRoots: [],
    fileDirRel: '',
    fileParentRel: '',
    fileDirEntries: [],
    fileFilterQuery: '',
    fileCurrent: null,
    fileTab: 'rendered',
    fileLineStart: 0,
    fileLineEnd: 0,
    fileError: '',
    fileLoading: false,
    fileLoadSeq: 0,
    sideSessionOpen: false,
    sideSessionParentId: null,
    sideSessionId: null,
    sideSession: null,
    sideSessionEvents: [],
    sideSessionLoading: false,
    sideSessionError: '',
    sideSessionConfiguredSlot: null,
    sideSessionDrafts: {},
    sideSessionSending: false,
    clientMsgSeq: 0,
    settings: cloneSettings(DEFAULT_USER_SETTINGS),
    settingsRevision: 0,
    settingsPayload: null,
    settingsSaveState: 'idle',
    settingsError: '',
    settingsSection: 'models',
    routeSessionId: null,
    routeSettingsSection: null,
    bootRoute: null,
    pendingBootRoute: null,
    settingsResetArmedUntil: 0,
    settingsPendingRender: false,
    credentialDrafts: {},
    credentialRevealed: {},
    credentialBusy: {},
    credentialTestState: {},
    pluginToggleBusy: {},
    notifiedEventSeqs: new Set()
  };

  const views = Object.create(null);
  const modals = Object.create(null);
  const actions = Object.create(null);

  function registerView(name, spec) {
    if (!name || !spec) return;
    views[name] = spec;
  }

  function registerModal(kind, spec) {
    if (!kind || !spec) return;
    modals[kind] = spec;
  }

  function registerActions(map) {
    if (!map) return;
    for (const key of Object.keys(map)) {
      if (typeof map[key] === 'function') {
        actions[key] = map[key];
      }
    }
  }

  /**
   * @param {string} id
   * @returns {any}
   */
  function el(id) {
    return document.getElementById(id);
  }

  /**
   * @param {any} node
   * @param {string} html
   * @returns {boolean}
   */
  function setHTMLIfChanged(node, html) {
    if (!node) return false;
    const next = String(html ?? '');
    if (node._renderedHTML === next) {
      if ('firstChild' in node) {
        if (next === '' ? !node.firstChild : Boolean(node.firstChild)) {
          return false;
        }
      } else if (node.innerHTML === next) {
        return false;
      }
    }
    node.innerHTML = next;
    node._renderedHTML = next;
    return true;
  }

  function esc(value) {
    if (value === null || value === undefined) return '';
    return String(value)
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;')
      .replace(/'/g, '&#39;');
  }

  /* ===== Safe URL sanitization, safe DOM builder, and safe event delegation ===== */

  // ASCII control characters plus invisible Unicode spacing/format characters that
  // browsers strip or ignore when parsing a URL scheme ("java\tscript:", "java\u200Bscript:").
  const HREF_STRIP_RE = /[\u0000-\u001F\u007F-\u00A0\u1680\u2000-\u200F\u2028-\u202F\u205F\u3000\uFEFF]+/g;
  // Non-global copies used for stateless rejection probes.
  const HREF_UNSAFE_CHAR_RE = /[\u0000-\u001F\u007F-\u00A0\u1680\u2000-\u200F\u2028-\u202F\u205F\u3000\uFEFF]/;
  const HREF_CONTROL_CHAR_RE = /[\u0000-\u001F\u007F]/;
  // Final allowlist re-validation applied to the normalized, entity-decoded value.
  const SAFE_HREF_FINAL_RE = /^(?:https?:\/\/|mailto:|#|\/api\/v1\/blobs\/[0-9a-f]{64}$)/i;

  const HREF_NAMED_ENTITIES = {
    colon: ':', tab: '\t', newline: '\n', amp: '&', lt: '<', gt: '>',
    quot: '"', apos: "'", sol: '/', bsol: '\\', period: '.', percnt: '%',
    num: '#', quest: '?', equals: '=', semi: ';', nbsp: ' '
  };

  function decodeHrefEntitiesOnce(str) {
    return String(str).replace(/&(#[0-9]{1,7}|#[xX][0-9a-fA-F]{1,6}|[a-zA-Z]{2,10});?/g, (match, body) => {
      if (body.charCodeAt(0) === 35 /* # */) {
        const isHex = body.charCodeAt(1) === 120 || body.charCodeAt(1) === 88;
        const code = Number.parseInt(isHex ? body.slice(2) : body.slice(1), isHex ? 16 : 10);
        if (!Number.isFinite(code) || code < 0 || code > 0x10FFFF) return match;
        try {
          return String.fromCodePoint(code);
        } catch (err) {
          return match;
        }
      }
      const named = HREF_NAMED_ENTITIES[body.toLowerCase()];
      return named === undefined ? match : named;
    });
  }

  // Decode HTML entities (twice, so double-encoded payloads are caught) and strip
  // control / invisible characters before any scheme inspection.
  function normalizeHrefCandidate(rawURL) {
    let s = String(rawURL === null || rawURL === undefined ? '' : rawURL);
    s = decodeHrefEntitiesOnce(decodeHrefEntitiesOnce(s));
    return s.replace(HREF_STRIP_RE, '').trim();
  }

  // Allows only https://, http://, mailto:, in-page "#" anchors, and internal
  // /api/v1/blobs/<64 hex> URLs. Every other scheme (javascript:, vbscript:, data:,
  // file:, blob:, protocol-relative //host, relative paths) returns ''.
  // Pass { allowDataImage: true } to additionally allow inline PNG data URLs (img src).
  function sanitizeHref(rawURL, opts) {
    const options = opts && typeof opts === 'object' ? opts : {};
    const rawStr = String(rawURL === null || rawURL === undefined ? '' : rawURL);
    // Entity decoding happens BEFORE stripping so entity-smuggled control characters
    // ("https&#x09;://host", "java&#x09;script:alert(1)") are rejected outright instead
    // of being silently normalized into an accepted URL.
    const decoded = decodeHrefEntitiesOnce(decodeHrefEntitiesOnce(rawStr));
    if (HREF_CONTROL_CHAR_RE.test(rawStr) || HREF_UNSAFE_CHAR_RE.test(decoded)) return '';
    const cleaned = normalizeHrefCandidate(rawStr);
    if (!cleaned) return '';
    if (HREF_UNSAFE_CHAR_RE.test(cleaned)) return '';

    // Percent-decoded probe: catches "%6Aavascript:" style obfuscation.
    let probe = cleaned;
    try {
      probe = decodeURIComponent(cleaned);
    } catch (err) {
      // Keep the raw probe when percent-decoding fails.
    }
    probe = probe.replace(HREF_STRIP_RE, '').trim();
    if (!probe) return '';

    const scheme = /^([a-zA-Z][a-zA-Z0-9+.-]*):/.exec(probe);
    if (scheme) {
      const proto = scheme[1].toLowerCase();
      if (proto === 'data') {
        if (options.allowDataImage && /^data:image\/png;base64,[a-zA-Z0-9+/=]+$/i.test(probe)) {
          return probe;
        }
        return '';
      }
      if (proto !== 'https' && proto !== 'http' && proto !== 'mailto') return '';
    }

    // Final re-validation on the normalized, entity-decoded value: only the allowlisted
    // shapes (http(s)://, mailto:, "#" anchor, internal /api/v1/blobs/<sha256> URL) may
    // leave this function.
    if (!SAFE_HREF_FINAL_RE.test(cleaned)) return '';
    return cleaned;
  }

  const HTML_TAG_NAMES = new Set([
    'a', 'abbr', 'address', 'area', 'article', 'aside', 'audio', 'b', 'base', 'bdi', 'bdo',
    'blockquote', 'body', 'br', 'button', 'canvas', 'caption', 'cite', 'code', 'col', 'colgroup',
    'data', 'datalist', 'dd', 'del', 'details', 'dfn', 'dialog', 'div', 'dl', 'dt', 'em',
    'embed', 'fieldset', 'figcaption', 'figure', 'footer', 'form', 'h1', 'h2', 'h3', 'h4',
    'h5', 'h6', 'head', 'header', 'hgroup', 'hr', 'html', 'i', 'iframe', 'img', 'input',
    'ins', 'kbd', 'label', 'legend', 'li', 'link', 'main', 'map', 'mark', 'menu', 'meta',
    'meter', 'nav', 'noscript', 'object', 'ol', 'optgroup', 'option', 'output', 'p', 'param',
    'picture', 'pre', 'progress', 'q', 'rp', 'rt', 'ruby', 's', 'samp', 'script', 'section',
    'select', 'slot', 'small', 'source', 'span', 'strong', 'style', 'sub', 'summary', 'sup',
    'table', 'tbody', 'td', 'template', 'textarea', 'tfoot', 'th', 'thead', 'time', 'title',
    'tr', 'track', 'u', 'ul', 'var', 'video', 'wbr'
  ]);

  const URL_ATTR_NAMES = new Set(['href', 'src', 'action', 'formaction', 'poster', 'xlink:href', 'data']);

  function camelToKebab(name) {
    return String(name).replace(/[A-Z]/g, (ch) => `-${ch.toLowerCase()}`);
  }

  function createShimNode(tag) {
    const upper = String(tag || 'div').toUpperCase();
    return {
      tagName: upper,
      nodeName: upper,
      nodeType: 1,
      className: '',
      id: '',
      textContent: '',
      children: [],
      attributes: Object.create(null),
      dataset: {},
      style: {},
      listeners: Object.create(null),
      setAttribute(k, v) { this.attributes[String(k)] = String(v); },
      getAttribute(k) {
        const key = String(k);
        return Object.prototype.hasOwnProperty.call(this.attributes, key) ? this.attributes[key] : null;
      },
      removeAttribute(k) { delete this.attributes[String(k)]; },
      appendChild(child) { this.children.push(child); return child; },
      addEventListener(type, fn) {
        const arr = this.listeners[type] || (this.listeners[type] = []);
        arr.push(fn);
      },
      removeEventListener(type, fn) {
        const arr = this.listeners[type];
        if (!arr) return;
        const idx = arr.indexOf(fn);
        if (idx >= 0) arr.splice(idx, 1);
      },
      classList: {
        add() {},
        remove() {},
        toggle() {},
        contains() { return false; }
      }
    };
  }

  // Writes an attribute, blocking inline event handlers and unsafe URL values.
  function setSafeAttr(node, name, value) {
    if (!node || typeof node.setAttribute !== 'function') return;
    const raw = String(name);
    const lname = raw.toLowerCase();
    if (lname.startsWith('on')) return;
    // Raw-markup sinks are never written as attributes either.
    if (lname === 'srcdoc') return;
    let out = value;
    if (URL_ATTR_NAMES.has(lname)) {
      const safe = sanitizeHref(value, lname === 'src' ? { allowDataImage: true } : undefined);
      if (!safe) {
        if (typeof node.removeAttribute === 'function') node.removeAttribute(raw);
        return;
      }
      out = safe;
    } else if (lname === 'style') {
      const styleStr = String(value);
      if (/javascript:|expression\s*\(/i.test(styleStr)) return;
      out = styleStr;
    }
    node.setAttribute(raw, String(out));
  }

  function appendSafeChild(node, child, doc) {
    if (child === null || child === undefined || child === false || child === true) return;
    if (Array.isArray(child)) {
      for (const item of child) appendSafeChild(node, item, doc);
      return;
    }
    if (typeof child === 'string' || typeof child === 'number') {
      const text = String(child);
      if (doc && typeof doc.createTextNode === 'function' && typeof node.appendChild === 'function') {
        node.appendChild(doc.createTextNode(text));
      } else if (typeof node.appendChild === 'function') {
        node.appendChild(text);
        node.textContent = String(node.textContent || '') + text;
      }
      return;
    }
    if (typeof node.appendChild === 'function') node.appendChild(child);
  }

  // Property names that can inject raw markup or execute strings. AceLab.el never
  // assigns these, so the builder is XSS-safe by construction: children become text
  // nodes and event listeners must be functions bound through addEventListener.
  const BLOCKED_EL_PROPS = new Set([
    'innerhtml', 'outerhtml', 'srcdoc', 'insertadjacenthtml', 'insertadjacentelement', 'insertadjacenttext'
  ]);

  function applyElProps(node, props, doc) {
    for (const key of Object.keys(props)) {
      const value = props[key];
      if (value === null || value === undefined || value === false) continue;
      if (BLOCKED_EL_PROPS.has(String(key).toLowerCase())) continue;
      if (key === 'className' || key === 'class') {
        if (typeof value === 'string') node.className = value;
        continue;
      }
      if (key === 'text' || key === 'textContent') {
        node.textContent = String(value);
        continue;
      }
      if (key === 'dataset' && typeof value === 'object') {
        for (const dk of Object.keys(value)) {
          const dv = value[dk];
          if (dv === null || dv === undefined) continue;
          if (node.dataset) node.dataset[dk] = String(dv);
          setSafeAttr(node, `data-${camelToKebab(dk)}`, dv);
        }
        continue;
      }
      if (key === 'attrs' && typeof value === 'object') {
        for (const ak of Object.keys(value)) {
          const av = value[ak];
          if (av === null || av === undefined || av === false) continue;
          setSafeAttr(node, ak, av);
        }
        continue;
      }
      if (key === 'style' && typeof value === 'object') {
        for (const sk of Object.keys(value)) {
          const sv = value[sk];
          if (sv === null || sv === undefined) continue;
          if (node.style && typeof node.style.setProperty === 'function') {
            node.style.setProperty(sk, String(sv));
          } else if (node.style) {
            node.style[sk] = String(sv);
          }
        }
        continue;
      }
      if (/^on[A-Za-z]/.test(key)) {
        // Listeners attach programmatically; inline handler strings are dropped.
        if (typeof value === 'function' && typeof node.addEventListener === 'function') {
          node.addEventListener(key.slice(2).toLowerCase(), value);
        }
        continue;
      }
      if (URL_ATTR_NAMES.has(String(key).toLowerCase())) {
        setSafeAttr(node, key, value);
        continue;
      }
      if (key in node && typeof node[key] !== 'function') {
        try {
          node[key] = value;
        } catch (err) {
          setSafeAttr(node, key, value);
        }
        continue;
      }
      setSafeAttr(node, key, value);
    }
  }

  // Zero-build safe DOM builder. String and number children always become text nodes
  // (auto-escaped, never parsed as HTML). Event handlers must be functions passed as
  // on* props; inline handler strings are ignored. innerHTML/outerHTML/srcdoc/
  // insertAdjacentHTML props are rejected outright. href/src values pass through
  // sanitizeHref and are dropped when unsafe.
  //
  // Legacy compatibility: a single non-tag string argument resolves an element by id
  // (el('modal-box')), the historical AceLab.el(id) contract used across the SPA
  // modules. Passing props or children always selects the builder form.
  function buildEl(tag, props, ...children) {
    const tagName = typeof tag === 'string' ? tag.trim() : '';
    if (!tagName) return null;
    const isKnownTag = HTML_TAG_NAMES.has(tagName.toLowerCase());
    if (!isKnownTag && props === undefined && children.length === 0) {
      return (typeof document !== 'undefined' && document && typeof document.getElementById === 'function')
        ? document.getElementById(tagName)
        : null;
    }
    const doc = (typeof document !== 'undefined' && document) ? document : null;
    const node = (doc && typeof doc.createElement === 'function')
      ? doc.createElement(tagName)
      : createShimNode(tagName);
    if (props && typeof props === 'object') applyElProps(node, props, doc);
    for (const child of children) appendSafeChild(node, child, doc);
    return node;
  }

  // Safe event delegation: resolves ev.target.closest(selector), verifies the match
  // lives inside root, then invokes handler(ev, matchedElement). Returns an unsubscribe fn.
  function delegateEvent(root, eventType, selector, handler) {
    const noop = () => {};
    if (!root || typeof root.addEventListener !== 'function' || typeof handler !== 'function') return noop;
    const listener = (ev) => {
      const target = ev && ev.target ? ev.target : null;
      if (!target || typeof target.closest !== 'function') return;
      const matched = target.closest(selector);
      if (!matched) return;
      if (matched !== root && typeof root.contains === 'function' && !root.contains(matched)) return;
      handler(ev, matched);
    };
    root.addEventListener(eventType, listener);
    return () => {
      if (typeof root.removeEventListener === 'function') root.removeEventListener(eventType, listener);
    };
  }

  function safeTone(tone) {
    const t = String(tone || '').toLowerCase();
    return VALID_TONES.has(t) ? t : 'neutral';
  }

  function normalizeSHA256(raw) {
    if (!raw) return '';
    let s = String(raw).trim().toLowerCase();
    if (s.startsWith('cas:')) s = s.slice(4);
    if (s.startsWith('sha256:')) s = s.slice(7);
    return /^[0-9a-f]{64}$/.test(s) ? s : '';
  }

  function blobURL(raw) {
    const hex = normalizeSHA256(raw);
    return hex ? `/api/v1/blobs/${hex}` : '';
  }

  function shortHash(raw) {
    const hex = normalizeSHA256(raw);
    return hex ? `${hex.slice(0, 6)}…${hex.slice(-4)}` : '';
  }

  function monogramHTML(mono) {
    return `<span class="monogram" data-tone="neutral">${esc(mono || 'GN')}</span>`;
  }

  function nextClientID() {
    state.clientMsgSeq = (state.clientMsgSeq || 0) + 1;
    return `cli-${Date.now()}-${state.clientMsgSeq}`;
  }

  let uniqueNodeIdSeq = 0;

  function generateUniqueNodeId(prefix) {
    const rawSlug = String(prefix || 'node')
      .toLowerCase()
      .replace(/[^a-z0-9-]+/g, '-')
      .replace(/^-+|-+$/g, '')
      .slice(0, 24);
    const slug = rawSlug || 'node';
    const ts36 = Date.now().toString(36);
    uniqueNodeIdSeq = (uniqueNodeIdSeq + 1) % 1296;
    const rand2 = Math.floor(Math.random() * 1296).toString(36).padStart(2, '0').slice(-2);
    const seq2 = uniqueNodeIdSeq.toString(36).padStart(2, '0').slice(-2);
    return `${slug}-${ts36}-${rand2}${seq2}`;
  }

  function showToast(msg, isError) {
    const node = el('toast');
    if (!node) return;
    const isErr = Boolean(isError);
    const closeIco = typeof AceLab.icon === 'function' ? AceLab.icon('close-sm', 14) : '×';
    node.innerHTML = `<span>${esc(String(msg || ''))}</span>${isErr ? `<button type="button" class="close-btn sm" data-action="dismiss-toast" aria-label="Dismiss error">${closeIco}</button>` : ''}`;
    node.classList.toggle('err', isErr);
    node.classList.add('show');
    if (state.toastTimer) {
      clearTimeout(state.toastTimer);
      state.toastTimer = null;
    }
    if (!isErr) {
      state.toastTimer = setTimeout(() => {
        node.classList.remove('show');
      }, 2800);
    }
  }

  function dismissToast() {
    const node = el('toast');
    if (node) node.classList.remove('show');
    if (state.toastTimer) {
      clearTimeout(state.toastTimer);
      state.toastTimer = null;
    }
  }

  function copyTextToClipboard(text, toastMsg) {
    if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
      return navigator.clipboard.writeText(String(text || ''))
        .then(() => { if (toastMsg) showToast(toastMsg); })
        .catch(() => showToast(tr('common.copy_unavailable', 'Copy unavailable', 'コピーできません'), true));
    }
    showToast('Clipboard unavailable', true);
    return Promise.resolve();
  }

  async function apiFetch(path, options) {
    const opts = Object.assign({ method: 'GET', headers: {} }, options || {});
    if (opts.json !== undefined) {
      opts.headers['Content-Type'] = 'application/json';
      opts.body = JSON.stringify(opts.json);
      delete opts.json;
    }
    const resp = await fetch(path, opts);
    const ct = (resp.headers.get('Content-Type') || '').toLowerCase();
    let body = null;
    if (ct.includes('application/json')) {
      try {
        body = await resp.json();
      } catch (parseErr) {
        body = null;
      }
    } else {
      body = await resp.text();
    }
    if (!resp.ok) {
      const errObj = body && body.error ? body.error : null;
      /** @type {Error & { status?: number, code?: string }} */
      const err = new Error(errObj && errObj.message ? errObj.message : `HTTP ${resp.status}`);
      err.status = resp.status;
      err.code = errObj && errObj.code ? errObj.code : 'http_error';
      throw err;
    }
    return body;
  }

  function readMRU() {
    try {
      const raw = localStorage.getItem(MRU_STORAGE_KEY);
      if (!raw) return [];
      const parsed = JSON.parse(raw);
      return Array.isArray(parsed) ? parsed.filter((x) => typeof x === 'string') : [];
    } catch (err) {
      return [];
    }
  }

  function touchMRU(projectID) {
    if (!projectID) return;
    const prev = readMRU().filter((id) => id !== projectID);
    prev.unshift(projectID);
    try {
      localStorage.setItem(MRU_STORAGE_KEY, JSON.stringify(prev.slice(0, 16)));
    } catch (err) {
      // Ignore storage quota or private browsing errors.
    }
  }

  function orderedProjects() {
    const mru = readMRU();
    const mruRank = new Map();
    mru.forEach((id, idx) => mruRank.set(id, idx));
    return state.projects.slice().sort((a, b) => {
      const ra = mruRank.has(a.id) ? mruRank.get(a.id) : 1000;
      const rb = mruRank.has(b.id) ? mruRank.get(b.id) : 1000;
      if (ra !== rb) return ra - rb;
      const pa = a.pinned_rank === null || a.pinned_rank === undefined ? 1000 : a.pinned_rank;
      const pb = b.pinned_rank === null || b.pinned_rank === undefined ? 1000 : b.pinned_rank;
      if (pa !== pb) return pa - pb;
      return String(a.monogram || '').localeCompare(String(b.monogram || ''));
    });
  }

  function projectByID(id) {
    if (!id) return null;
    return state.projects.find((p) => p.id === id) || null;
  }

  function allSessionsFlat() {
    const seen = new Set();
    const out = [];
    const groups = [
      state.sessionsBuckets.needs_attention || [],
      state.sessionsBuckets.active_now || [],
      state.sessionsBuckets.recent || []
    ];
    for (const g of groups) {
      for (const s of g) {
        if (!seen.has(s.id)) {
          seen.add(s.id);
          out.push(s);
        }
      }
    }
    return out;
  }

  function isFlowCreatedSession(s) {
    return Boolean(s && (s.source === 'flow' || (s.flow_node_id && String(s.flow_node_id).trim() !== '')));
  }

  function isSessionVisibleInList(s) {
    return Boolean(s) && !(state.hideFlowSessions && isFlowCreatedSession(s));
  }

  function visibleSessionsFlat() {
    return allSessionsFlat().filter(isSessionVisibleInList);
  }

  function flowCreatedSessionCount() {
    return allSessionsFlat().filter(isFlowCreatedSession).length;
  }

  function visibleProjectSessionCount(projectID) {
    if (state.hydrated) {
      const list = visibleSessionsFlat();
      if (!projectID) {
        return list.filter((s) => !s.primary_project_id).length;
      }
      return list.filter((s) => {
        if (s.primary_project_id === projectID) return true;
        return Array.isArray(s.linked_project_ids) && s.linked_project_ids.includes(projectID);
      }).length;
    }
    if (!projectID) {
      return (state.generalBucket && state.generalBucket.session_count) || 0;
    }
    const proj = projectByID(projectID);
    return (proj && proj.session_count) || 0;
  }

  function setHideFlowSessions(hidden) {
    const next = Boolean(hidden);
    state.hideFlowSessions = next;
    if (state.settings && typeof state.settings === 'object') {
      state.settings.hide_flow_sessions = next;
      saveUIPrefsToStorage(state.settings);
    }
    try {
      localStorage.setItem(HIDE_FLOW_SESSIONS_KEY, next ? '1' : '0');
    } catch (err) {
      // Ignore storage quota or private browsing errors.
    }
    return next;
  }

  function findFlowNode(runId, nodeId) {
    if (!nodeId) return null;
    const checkRun = (run) => {
      if (!run || !Array.isArray(run.nodes)) return null;
      const node = run.nodes.find((n) => n && n.id === nodeId);
      return node ? { run, node } : null;
    };
    if (runId) {
      const explicit = state.flowsByID[runId] || (state.allFlows || []).find((f) => f && f.id === runId);
      const found = checkRun(explicit);
      if (found) return found;
    }
    if (state.selectedRunId) {
      const selRun = state.flowsByID[state.selectedRunId] || (state.allFlows || []).find((f) => f && f.id === state.selectedRunId);
      const found = checkRun(selRun);
      if (found) return found;
    }
    const curFound = checkRun(state.currentFlow);
    if (curFound) return curFound;
    for (const f of (state.allFlows || [])) {
      const found = checkRun(f);
      if (found) return found;
    }
    return null;
  }

  function findSessionByID(sid) {
    if (!sid) return null;
    if (state.currentSession && state.currentSession.id === sid) return state.currentSession;
    const fromFlat = allSessionsFlat().find((s) => s.id === sid);
    if (fromFlat) return fromFlat;
    if (Array.isArray(state.searchResults)) {
      return state.searchResults.find((s) => s.id === sid) || null;
    }
    return null;
  }

  function activeSessionObj() {
    if (state.draft) return null;
    return state.currentSession;
  }

  function markDequeuedQueueId(qid) {
    const id = String(qid || '').trim();
    if (!id) return;
    if (!(state.dequeuedQueueIds instanceof Set)) {
      state.dequeuedQueueIds = new Set();
    }
    if (state.dequeuedQueueIds.has(id)) {
      state.dequeuedQueueIds.delete(id);
    }
    state.dequeuedQueueIds.add(id);
    while (state.dequeuedQueueIds.size > MAX_DEQUEUED_QUEUE_IDS) {
      const oldest = state.dequeuedQueueIds.values().next().value;
      if (oldest === undefined) break;
      state.dequeuedQueueIds.delete(oldest);
    }
  }

  const MAX_CONSUMED_DRAFT_IDS = 128;

  function markDraftConsumed(draftId) {
    const id = String(draftId || '').trim();
    if (!id) return;
    if (!(state.consumedDraftIds instanceof Set)) {
      state.consumedDraftIds = new Set();
    }
    if (state.consumedDraftIds.has(id)) {
      state.consumedDraftIds.delete(id);
    }
    state.consumedDraftIds.add(id);
    while (state.consumedDraftIds.size > MAX_CONSUMED_DRAFT_IDS) {
      const oldest = state.consumedDraftIds.values().next().value;
      if (oldest === undefined) break;
      state.consumedDraftIds.delete(oldest);
    }
  }

  function isDraftConsumed(draftId) {
    const id = String(draftId || '').trim();
    return Boolean(id && state.consumedDraftIds instanceof Set && state.consumedDraftIds.has(id));
  }

  function isDraftCreating(draft) {
    const d = draft !== undefined ? draft : state.draft;
    return Boolean(d && d.id && state.draftCreatePromises && state.draftCreatePromises[d.id]);
  }

  function isSessionBusy(sess) {
    if (!sess) return false;
    if (sess.attention_state === 'running' || sess.attention_state === 'waiting_exec') {
      return true;
    }
    const sid = sess.id;
    if (!sid) return false;
    if (state.stoppingSessions && state.stoppingSessions.has(sid)) {
      return false;
    }
    const live = state.liveTurns && state.liveTurns[sid];
    if (!live) return false;
    const phase = String(live.phase || '').toLowerCase();
    return !TERMINAL_LIVE_PHASES.has(phase);
  }

  function isSessionUnableToContinue(sessOrState) {
    const raw = typeof sessOrState === 'string'
      ? sessOrState
      : (sessOrState && sessOrState.attention_state);
    const st = String(raw || '').trim().toLowerCase();
    return st === 'blocked' || st === 'errored';
  }

  function isFlowBlockingFailure(flow) {
    if (!flow) return false;
    if (String(flow.status || '').toLowerCase() !== 'failed') return false;
    const originSID = flow.origin_session_id ? String(flow.origin_session_id).trim() : '';
    if (originSID) {
      // Resolve live session state FIRST so stale flow.origin_session_attention_state
      // snapshots can never keep (or clear) a blocking failure incorrectly.
      let attn = '';
      const sess = findSessionByID(originSID);
      if (sess && sess.attention_state) {
        attn = String(sess.attention_state).trim().toLowerCase();
      }
      if (!attn && flow.origin_session_attention_state) {
        attn = String(flow.origin_session_attention_state).trim().toLowerCase();
      }
      if (attn && !isSessionUnableToContinue(attn)) return false;
    }
    if (Array.isArray(flow.nodes)) {
      return flow.nodes.some((n) => n && (typeof AceLab.isFlowNodeFailed === 'function'
        ? AceLab.isFlowNodeFailed(n)
        : (n.status === 'failed' || n.status === 'infra_error')) && n.resolution_state === 'unresolved');
    }
    return Boolean(flow.has_unresolved_failed);
  }

  function activeMode() {
    const s = activeSessionObj();
    return s ? s.mode : state.draftMode;
  }

  function activeUnattended() {
    const s = activeSessionObj();
    return s ? Boolean(s.unattended_mode) : state.draftUnattended;
  }

  function activeModelID() {
    const s = activeSessionObj();
    if (s && s.model_id) return s.model_id;
    if (state.draft && state.draft.model_id) return state.draft.model_id;
    if (state.defaultRoleModel && state.defaultRoleModel.model_id) return state.defaultRoleModel.model_id;
    const choices = availableModelChoices();
    return choices.length > 0 ? choices[0].model_id : 'default';
  }

  function activeEngineID() {
    const s = activeSessionObj();
    if (s && s.engine_id) return s.engine_id;
    if (state.draft && state.draft.engine_id) return state.draft.engine_id;
    if (state.defaultRoleModel && state.defaultRoleModel.engine_id) return state.defaultRoleModel.engine_id;
    const choices = availableModelChoices();
    return choices.length > 0 ? choices[0].engine_id : '';
  }

  function formatEffortLabel(effort) {
    const e = String(effort || '').trim().toLowerCase();
    if (!e) return '';
    if (e === 'low') return 'Low';
    if (e === 'medium') return 'Medium';
    if (e === 'high') return 'High';
    if (e === 'xhigh') return 'XHigh';
    return e.charAt(0).toUpperCase() + e.slice(1);
  }

  function resolveEffortForModel(modelChoice, preferredEffort) {
    if (!modelChoice || !Array.isArray(modelChoice.efforts) || modelChoice.efforts.length === 0) {
      return '';
    }
    const pref = String(preferredEffort || '').trim().toLowerCase();
    if (pref && modelChoice.efforts.includes(pref)) {
      return pref;
    }
    const def = String(modelChoice.default_effort || '').trim().toLowerCase();
    if (def && modelChoice.efforts.includes(def)) {
      return def;
    }
    return modelChoice.efforts[0] || '';
  }

  function findModelChoice(modelId, engineId) {
    const mId = String(modelId || '').trim();
    const eId = String(engineId || '').trim();
    if (!mId) return null;
    const choices = availableModelChoices();
    if (eId) {
      const exact = choices.find((c) => c.model_id === mId && c.engine_id === eId);
      if (exact) return exact;
    }
    return choices.find((c) => c.model_id === mId) || null;
  }

  function activeEffort() {
    const s = activeSessionObj();
    const choice = findModelChoice(activeModelID(), activeEngineID());
    if (s) {
      return resolveEffortForModel(choice, s.effort || '');
    }
    if (state.draft) {
      return resolveEffortForModel(choice, state.draft.effort || '');
    }
    return resolveEffortForModel(choice, state.defaultRoleModel ? state.defaultRoleModel.effort : '');
  }

  function activeHeaderProject() {
    const s = activeSessionObj();
    if (s) {
      const linkedCount = Array.isArray(s.linked_project_ids) ? s.linked_project_ids.length : 0;
      return {
        primary_project_id: s.primary_project_id || null,
        monogram: s.monogram || 'GN',
        display_name: s.display_name || 'General',
        accent_token: safeTone(s.accent_token),
        linkedCount
      };
    }
    const linkedCount = (state.draft && Array.isArray(state.draft.linked_project_ids))
      ? state.draft.linked_project_ids.length
      : 0;
    if (state.draft && state.draft.primary_project_id) {
      const proj = projectByID(state.draft.primary_project_id);
      if (proj) {
        return {
          primary_project_id: proj.id,
          monogram: proj.monogram,
          display_name: proj.display_name,
          accent_token: safeTone(proj.accent_token),
          linkedCount
        };
      }
    }
    return {
      primary_project_id: null,
      monogram: 'GN',
      display_name: 'General',
      accent_token: 'neutral',
      linkedCount
    };
  }

  function normalizeBinding(b) {
    if (!b) return null;
    return {
      engine: b.Engine || b.engine || '',
      model: b.Model || b.model || '',
      behavior_profile: b.BehaviorProfile || b.behavior_profile || '',
      default_effort: String(b.DefaultEffort || b.default_effort || '').trim().toLowerCase(),
      vision: Boolean(typeof b.Vision === 'boolean' ? b.Vision : b.vision)
    };
  }

  function normalizeInspector(raw) {
    if (!raw || typeof raw !== 'object') {
      return { engines: {}, routing: { roles: {}, optional_profiles: {} }, profiles: {}, audits: {} };
    }
    const engines = {};
    const rawEngines = raw.engines || {};
    for (const id of Object.keys(rawEngines)) {
      const e = rawEngines[id] || {};
      engines[id] = {
        command: e.Command || e.command || '',
        supports_mid_turn_steer: Boolean(
          typeof e.SupportsMidTurnSteer === 'boolean' ? e.SupportsMidTurnSteer : e.supports_mid_turn_steer
        ),
        supports_session_fork: Boolean(
          typeof e.SupportsSessionFork === 'boolean' ? e.SupportsSessionFork : e.supports_session_fork
        ),
        supports_session_load: Boolean(
          typeof e.SupportsSessionLoad === 'boolean' ? e.SupportsSessionLoad : e.supports_session_load
        ),
        supports_pre_tool_use_hook: Boolean(
          typeof e.SupportsPreToolUseHook === 'boolean' ? e.SupportsPreToolUseHook : e.supports_pre_tool_use_hook
        )
      };
    }

    const rawRouting = raw.routing || {};
    const rawRoles = rawRouting.Roles || rawRouting.roles || {};
    const roles = {};
    for (const k of Object.keys(rawRoles)) {
      const norm = normalizeBinding(rawRoles[k]);
      if (norm) roles[k] = norm;
    }
    const rawOpt = rawRouting.OptionalProfiles || rawRouting.optional_profiles || {};
    const optionalProfiles = {};
    for (const k of Object.keys(rawOpt)) {
      const norm = normalizeBinding(rawOpt[k]);
      if (norm) optionalProfiles[k] = norm;
    }

    const profiles = {};
    const rawProfiles = raw.profiles || {};
    for (const id of Object.keys(rawProfiles)) {
      const p = rawProfiles[id] || {};
      const es = p.EditStrategy || p.edit_strategy || {};
      const tp = p.ToolPreset || p.tool_preset || {};
      const cp = p.ContextPolicy || p.context_policy || {};
      const ep = p.EnginePassthrough || p.engine_passthrough || {};
      const wp = p.WorkflowPolicy || p.workflow_policy || {};
      profiles[id] = {
        edit_strategy: {
          mode: es.Mode || es.mode || '',
          max_single_edit_lines: es.MaxSingleEditLines ?? es.max_single_edit_lines ?? 0
        },
        tool_preset: {
          preset: tp.Preset || tp.preset || 'standard'
        },
        context_policy: {
          handoff_threshold_pct: cp.HandoffThresholdPct ?? cp.handoff_threshold_pct ?? 0,
          context_window_tokens: cp.ContextWindowTokens ?? cp.context_window_tokens ?? 0,
          prune_after_turns: cp.PruneAfterTurns ?? cp.prune_after_turns ?? 0
        },
        engine_passthrough: {
          reasoning_trace_mode: ep.ReasoningTraceMode || ep.reasoning_trace_mode || ''
        },
        workflow_policy: {
          review_strictness: wp.ReviewStrictness || wp.review_strictness || ''
        }
      };
    }

    return {
      engines,
      routing: { roles, optional_profiles: optionalProfiles },
      profiles,
      audits: raw.audits || {},
      available_models: Array.isArray(raw.available_models) ? raw.available_models : []
    };
  }

  function engineSupportsSteer(engineID) {
    if (!engineID) return false;
    if (state.opsData && state.opsData.engine_inspector) {
      const spec = (state.opsData.engine_inspector.engines || {})[engineID];
      if (spec && typeof spec.supports_mid_turn_steer === 'boolean') {
        return spec.supports_mid_turn_steer;
      }
    }
    if (Array.isArray(state.availableModels)) {
      const cat = state.availableModels.find((m) => m && (m.engine_id === engineID || m.engine === engineID));
      if (cat && typeof cat.supports_mid_turn_steer === 'boolean') {
        return cat.supports_mid_turn_steer;
      }
    }
    return false;
  }

  function normalizeAvailableModel(raw) {
    if (!raw || typeof raw !== 'object') return null;
    const modelID = String(raw.model_id || raw.model || '').trim();
    if (!modelID) return null;
    const engineID = String(raw.engine_id || raw.engine || '').trim();
    const displayName = String(raw.display_name || modelID).trim() || modelID;
    const behaviorProfileID = String(raw.behavior_profile_id || raw.behavior_profile || '').trim();
    const efforts = Array.isArray(raw.efforts)
      ? raw.efforts.map((e) => String(e || '').trim().toLowerCase()).filter(Boolean)
      : [];
    const defaultEffort = String(raw.default_effort || '').trim().toLowerCase();
    const steer = Boolean(
      typeof raw.supports_mid_turn_steer === 'boolean'
        ? raw.supports_mid_turn_steer
        : (typeof raw.steer === 'boolean' ? raw.steer : engineSupportsSteer(engineID))
    );
    const vision = Boolean(raw.vision);
    return {
      key: `${engineID}::${modelID}`,
      model_id: modelID,
      display_name: displayName,
      label: displayName,
      engine_id: engineID,
      behavior_profile_id: behaviorProfileID,
      efforts,
      default_effort: defaultEffort,
      steer,
      vision
    };
  }

  function availableModelChoices() {
    if (Array.isArray(state.availableModels) && state.availableModels.length > 0) {
      const seen = new Set();
      const out = [];
      for (const raw of state.availableModels) {
        const norm = normalizeAvailableModel(raw);
        if (!norm || seen.has(norm.key)) continue;
        seen.add(norm.key);
        out.push(norm);
      }
      return out;
    }

    const out = [];
    const inspector = state.opsData && state.opsData.engine_inspector;
    if (!inspector) return out;
    const routing = inspector.routing || {};
    const engines = inspector.engines || {};
    const roles = routing.roles || {};
    const optProfiles = routing.optional_profiles || {};
    const seen = new Set();

    function pushBinding(roleKey, b) {
      if (!b || !b.model) return;
      const key = `${b.engine || ''}::${b.model}`;
      if (seen.has(key)) return;
      seen.add(key);
      const eng = engines[b.engine] || {};
      out.push({
        key,
        model_id: b.model,
        display_name: b.model,
        label: b.model,
        role: roleKey,
        engine_id: b.engine || '',
        behavior_profile_id: b.behavior_profile || '',
        efforts: [],
        default_effort: b.default_effort || '',
        steer: Boolean(eng.supports_mid_turn_steer),
        vision: Boolean(b.vision)
      });
    }

    const roleKeys = Object.keys(roles).sort();
    const hasNonReviewer = roleKeys.some((k) => k !== 'reviewer');
    const canonicalOrder = ['implementer', 'architect', 'fast'];
    const orderedRoles = [];
    for (const rk of canonicalOrder) {
      if (roles[rk]) orderedRoles.push(rk);
    }
    for (const rk of roleKeys) {
      if (orderedRoles.includes(rk)) continue;
      if (rk === 'reviewer' && hasNonReviewer) continue;
      orderedRoles.push(rk);
    }
    orderedRoles.forEach((k) => pushBinding(k, roles[k]));
    Object.keys(optProfiles).sort().forEach((k) => pushBinding(k, optProfiles[k]));
    return out;
  }

  /* ===== Per-Session Prompt Buffer & Multi-Draft Persistence ===== */
  const DRAFT_SYNC_DEBOUNCE_MS = 350;
  const pendingPromptSync = new Map();
  const pendingSessionSync = new Map();
  // Local dirty/idempotency state so server snapshots and stale localStorage entries can never
  // resurrect a draft reply or new-session draft that the user cleared/discarded.
  const dirtySessionInputs = new Set();
  const dirtyPromptDrafts = new Set();
  const inFlightSessionSync = new Map();
  const inFlightPromptSync = new Map();
  let draftSyncSeqCounter = 0;
  let lastComposerTimestamp = 0;

  function nextComposerTimestamp(minTs) {
    lastComposerTimestamp = Math.max(Date.now(), lastComposerTimestamp + 1, Number(minTs || 0));
    return lastComposerTimestamp;
  }

  function nextSessionInputTimestamp(sid, minTs) {
    const entry = (state.sessionInputs && state.sessionInputs[sid]) || null;
    const entryTs = Number((entry && entry.updated_at) || 0);
    const tombTs = Number((state.sessionInputTombstones && state.sessionInputTombstones[sid]) || 0);
    const pending = pendingSessionSync.get(sid) || null;
    const pendingTs = Number((pending && pending.updated_at) || 0);
    const inFlight = inFlightSessionSync.get(sid) || null;
    const inFlightTs = Number((inFlight && inFlight.updated_at) || 0);
    return nextComposerTimestamp(Math.max(
      entryTs + 1,
      tombTs + 1,
      pendingTs + 1,
      inFlightTs + 1,
      Number(minTs || 0)
    ));
  }

  function nextPromptDraftTimestamp(draftId, minTs) {
    const existing = findNewDraft(draftId);
    const entryTs = Number((existing && existing.updated_at) || 0);
    const tombTs = Number((state.promptDraftTombstones && state.promptDraftTombstones[draftId]) || 0);
    const pending = pendingPromptSync.get(draftId) || null;
    const pendingTs = Number((pending && pending.updated_at) || 0);
    const inFlight = inFlightPromptSync.get(draftId) || null;
    const inFlightTs = Number((inFlight && inFlight.updated_at) || 0);
    return nextComposerTimestamp(Math.max(
      entryTs + 1,
      tombTs + 1,
      pendingTs + 1,
      inFlightTs + 1,
      Number(minTs || 0)
    ));
  }

  function pruneTombstonesMap(mapObj, maxEntries) {
    if (!mapObj || typeof mapObj !== 'object') return {};
    const keys = Object.keys(mapObj);
    if (keys.length <= maxEntries) return mapObj;
    keys.sort((a, b) => Number(mapObj[b] || 0) - Number(mapObj[a] || 0));
    const trimmed = {};
    for (const k of keys.slice(0, maxEntries)) {
      trimmed[k] = Number(mapObj[k] || 0);
    }
    return trimmed;
  }

  function loadTombstonesFromStorage(key, maxEntries) {
    try {
      const raw = localStorage.getItem(key);
      if (!raw) return {};
      const parsed = JSON.parse(raw);
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return {};
      const out = {};
      for (const k of Object.keys(parsed)) {
        const ts = Number(parsed[k] || 0);
        if (!k || !(ts > 0)) continue;
        out[k] = ts;
      }
      return pruneTombstonesMap(out, maxEntries);
    } catch (err) {
      return {};
    }
  }

  function persistTombstonesToStorage(key, mapObj, maxEntries) {
    const pruned = pruneTombstonesMap(mapObj || {}, maxEntries);
    try {
      localStorage.setItem(key, JSON.stringify(pruned));
    } catch (err) {
      // Ignore storage quota or private browsing errors.
    }
    return pruned;
  }

  function loadSessionInputTombstonesFromStorage() {
    state.sessionInputTombstones = loadTombstonesFromStorage(SESSION_INPUT_TOMBSTONES_KEY, MAX_SESSION_INPUTS);
    return state.sessionInputTombstones;
  }

  function persistSessionInputTombstonesToStorage() {
    state.sessionInputTombstones = persistTombstonesToStorage(
      SESSION_INPUT_TOMBSTONES_KEY,
      state.sessionInputTombstones,
      MAX_SESSION_INPUTS
    );
  }

  function loadPromptDraftTombstonesFromStorage() {
    state.promptDraftTombstones = loadTombstonesFromStorage(PROMPT_DRAFT_TOMBSTONES_KEY, MAX_NEW_DRAFTS);
    return state.promptDraftTombstones;
  }

  function persistPromptDraftTombstonesToStorage() {
    state.promptDraftTombstones = persistTombstonesToStorage(
      PROMPT_DRAFT_TOMBSTONES_KEY,
      state.promptDraftTombstones,
      MAX_NEW_DRAFTS
    );
  }

  function cloneAttachments(atts) {
    if (!Array.isArray(atts)) return [];
    return atts
      .filter((a) => a && typeof a === 'object' && a.sha256)
      .map((a) => ({ sha256: String(a.sha256), label: String(a.label || '') }));
  }

  function pruneSessionInputsMap(mapObj) {
    const keys = Object.keys(mapObj || {});
    if (keys.length <= MAX_SESSION_INPUTS) return mapObj;
    keys.sort((a, b) => Number((mapObj[b] && mapObj[b].updated_at) || 0) - Number((mapObj[a] && mapObj[a].updated_at) || 0));
    const trimmed = {};
    for (const k of keys.slice(0, MAX_SESSION_INPUTS)) {
      trimmed[k] = mapObj[k];
    }
    return trimmed;
  }

  function loadSessionInputsFromStorage() {
    loadSessionInputTombstonesFromStorage();
    try {
      const raw = localStorage.getItem(SESSION_INPUTS_KEY);
      if (!raw) {
        state.sessionInputs = {};
        return state.sessionInputs;
      }
      const parsed = JSON.parse(raw);
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
        state.sessionInputs = {};
        return state.sessionInputs;
      }
      const next = {};
      for (const sid of Object.keys(parsed)) {
        const entry = parsed[sid];
        if (!entry || typeof entry !== 'object') continue;
        const text = String(entry.text || '');
        const attachments = cloneAttachments(entry.attachments);
        if (!text.trim() && attachments.length === 0) continue;
        next[sid] = {
          text,
          attachments,
          updated_at: Number(entry.updated_at || 0)
        };
      }
      state.sessionInputs = pruneSessionInputsMap(next);
    } catch (err) {
      state.sessionInputs = {};
    }
    return state.sessionInputs;
  }

  function persistSessionInputsToStorage() {
    state.sessionInputs = pruneSessionInputsMap(state.sessionInputs || {});
    try {
      localStorage.setItem(SESSION_INPUTS_KEY, JSON.stringify(state.sessionInputs));
    } catch (err) {
      // Ignore storage quota or private browsing errors.
    }
    persistSessionInputTombstonesToStorage();
  }

  function getSessionComposerInput(sid) {
    if (!sid || !state.sessionInputs || !state.sessionInputs[sid]) {
      return { text: '', attachments: [], updated_at: 0 };
    }
    const entry = state.sessionInputs[sid];
    return {
      text: String(entry.text || ''),
      attachments: cloneAttachments(entry.attachments),
      updated_at: Number(entry.updated_at || 0)
    };
  }

  function setSessionComposerInput(sid, payload, opts) {
    if (!sid) return;
    if (!state.sessionInputs || typeof state.sessionInputs !== 'object') {
      state.sessionInputs = {};
    }
    if (!state.sessionInputTombstones || typeof state.sessionInputTombstones !== 'object') {
      state.sessionInputTombstones = {};
    }
    const o = opts && typeof opts === 'object' ? opts : {};
    const text = String((payload && payload.text) || '');
    const attachments = cloneAttachments(payload && payload.attachments);
    const prev = state.sessionInputs[sid] || null;
    const hadPrev = Boolean(prev && (String(prev.text || '').trim().length > 0 || (Array.isArray(prev.attachments) && prev.attachments.length > 0)));
    const payloadTs = Number(payload && payload.updated_at) || 0;
    if (!text.trim() && attachments.length === 0) {
      const pending = pendingSessionSync.get(sid) || null;
      const inFlight = inFlightSessionSync.get(sid) || null;
      if (!prev && !pending && !inFlight && !o.forceDelete) return;
      const deleteTs = o.skipRemote && payloadTs > 0 ? payloadTs : nextSessionInputTimestamp(sid, payloadTs);
      delete state.sessionInputs[sid];
      dirtySessionInputs.delete(sid);
      state.sessionInputTombstones[sid] = Math.max(Number(state.sessionInputTombstones[sid] || 0), deleteTs);
      persistSessionInputsToStorage();
      if (!o.skipRemote) {
        scheduleSessionInputSync(sid, null, true, Boolean(o.keepalive), deleteTs);
      }
      if (typeof AceLab.renderSidebar === 'function') AceLab.renderSidebar();
      return;
    }
    if (prev && sessionInputEquals(prev, { text, attachments })) {
      return;
    }
    const updatedAt = o.skipRemote && payloadTs > 0 ? payloadTs : nextSessionInputTimestamp(sid, payloadTs);
    if (!o.skipRemote || updatedAt > Number(state.sessionInputTombstones[sid] || 0)) {
      delete state.sessionInputTombstones[sid];
    }
    state.sessionInputs[sid] = {
      text,
      attachments,
      updated_at: updatedAt
    };
    if (!o.skipRemote) {
      dirtySessionInputs.add(sid);
    } else {
      dirtySessionInputs.delete(sid);
    }
    persistSessionInputsToStorage();
    if (!o.skipRemote) {
      scheduleSessionInputSync(sid, state.sessionInputs[sid], Boolean(o.immediate), Boolean(o.keepalive));
    }
    if (!hadPrev && typeof AceLab.renderSidebar === 'function') {
      AceLab.renderSidebar();
    }
  }

  function clearSessionComposerInput(sid, opts) {
    if (!sid) return;
    if (!state.sessionInputs || typeof state.sessionInputs !== 'object') {
      state.sessionInputs = {};
    }
    if (!state.sessionInputTombstones || typeof state.sessionInputTombstones !== 'object') {
      state.sessionInputTombstones = {};
    }
    const o = opts && typeof opts === 'object' ? opts : {};
    const prevPending = pendingSessionSync.get(sid) || null;
    const prevInFlight = inFlightSessionSync.get(sid) || null;
    const hadPrev = Object.prototype.hasOwnProperty.call(state.sessionInputs, sid);
    const wasDraftReply = hasSessionDraftReply(sid);
    const hadPending = Boolean(prevPending);
    const hadInFlight = Boolean(prevInFlight);
    const optTs = Number(o.updatedAt || 0);
    // Compute the monotonic delete timestamp BEFORE clearing pending state or the local entry so
    // entryTs, pendingTs, and inFlightTs all raise the floor and the DELETE cannot lose to stale echoes.
    const deleteTs = o.skipRemote && optTs > 0 ? optTs : nextSessionInputTimestamp(sid, o.skipRemote ? optTs : 0);
    if (prevPending && prevPending.timer) clearTimeout(prevPending.timer);
    if (!o.skipRemote) {
      pendingSessionSync.delete(sid);
    }
    delete state.sessionInputs[sid];
    dirtySessionInputs.delete(sid);
    state.sessionInputTombstones[sid] = Math.max(Number(state.sessionInputTombstones[sid] || 0), deleteTs);
    persistSessionInputsToStorage();
    if (!o.skipRemote && (hadPrev || hadPending || hadInFlight || o.forceRemote)) {
      scheduleSessionInputSync(sid, null, true, Boolean(o.keepalive), deleteTs);
    }
    if ((hadPrev || wasDraftReply) && typeof AceLab.renderSidebar === 'function') {
      AceLab.renderSidebar();
    }
  }

  function hasSessionDraftReply(sid) {
    if (!sid || !state.sessionInputs) return false;
    const entry = state.sessionInputs[sid];
    if (!entry || typeof entry !== 'object') return false;
    if (String(entry.text || '').trim().length > 0) return true;
    return Array.isArray(entry.attachments) && entry.attachments.length > 0;
  }

  function sessionDraftUpdatedAt(sid) {
    if (!hasSessionDraftReply(sid)) return 0;
    const entry = state.sessionInputs[sid];
    return Number((entry && entry.updated_at) || 0);
  }

  function isSessionPinned(s) {
    return Boolean(
      s && !s.archived && s.attention_state !== 'archived'
        && (s.pinned === true || Number(s.pinned_at || 0) > 0)
    );
  }

  function hasDraftContent(draft) {
    if (!draft) return false;
    return String(draft.text || '').trim().length > 0 || (Array.isArray(draft.attachments) && draft.attachments.length > 0);
  }

  function getDefaultDraftSettings() {
    const choices = availableModelChoices();
    const defRef = state.defaultRoleModel || (choices.length > 0 ? choices[0] : null);
    const defChoice = defRef ? findModelChoice(defRef.model_id, defRef.engine_id) : null;
    const defEffort = resolveEffortForModel(defChoice, defRef ? defRef.effort : '');
    const defMode = (state.settings && state.settings.default_mode === 'ask_plan') ? 'ask_plan' : 'act';
    const defUnattended = Boolean(state.settings && state.settings.default_unattended);
    return {
      mode: defMode,
      unattended_mode: defUnattended,
      model_id: defRef ? (defRef.model_id || null) : null,
      engine_id: defRef ? (defRef.engine_id || null) : null,
      behavior_profile_id: defRef ? (defRef.behavior_profile_id || null) : null,
      effort: defEffort || ''
    };
  }

  function hasDraftSessionSettings(draft) {
    if (!draft || typeof draft !== 'object') return false;
    if (coerceSwarmReviewRounds(draft.plan_swarm_review_rounds) !== null) return true;
    if (coerceSwarmReviewRounds(draft.impl_swarm_review_rounds) !== null) return true;
    if (Array.isArray(draft.linked_project_ids) && draft.linked_project_ids.length > 0) return true;
    const def = getDefaultDraftSettings();
    const mode = draft.mode === 'ask_plan' ? 'ask_plan' : 'act';
    if (mode !== def.mode || Boolean(draft.unattended_mode) !== Boolean(def.unattended_mode)) return true;
    const defM = String(def.model_id || '').trim();
    const defE = String(def.engine_id || '').trim();
    const defB = String(def.behavior_profile_id || '').trim();
    const hasDefModel = Boolean(defM || defE);
    const m = String(draft.model_id || '').trim();
    const e = String(draft.engine_id || '').trim();
    const b = String(draft.behavior_profile_id || '').trim();
    if (m || e || b) {
      if (hasDefModel) {
        if (m !== defM || e !== defE || b !== defB) return true;
      } else if (Boolean(draft.user_overridden_controls)) {
        return true;
      }
    }
    const eff = String(draft.effort || '').trim().toLowerCase();
    if (eff !== '') {
      if (hasDefModel) {
        if (eff !== String(def.effort || '').trim().toLowerCase()) return true;
      } else if (Boolean(draft.user_overridden_controls)) {
        return true;
      }
    }
    return false;
  }

  function hasDraftPersistableContent(draft) {
    return hasDraftContent(draft) || hasDraftSessionSettings(draft);
  }

  function draftSettingsSignature(draft) {
    if (!draft || typeof draft !== 'object') return '';
    const linked = Array.isArray(draft.linked_project_ids) ? draft.linked_project_ids.join(',') : '';
    const pr = coerceSwarmReviewRounds(draft.plan_swarm_review_rounds);
    const ir = coerceSwarmReviewRounds(draft.impl_swarm_review_rounds);
    return [
      draft.mode === 'ask_plan' ? 'ask_plan' : 'act',
      Boolean(draft.unattended_mode) ? '1' : '0',
      String(draft.model_id || '').trim(),
      String(draft.engine_id || '').trim(),
      String(draft.behavior_profile_id || '').trim(),
      String(draft.effort || '').trim().toLowerCase(),
      pr === null ? '' : String(pr),
      ir === null ? '' : String(ir),
      linked
    ].join('|');
  }

  function deriveDraftTitle(draft) {
    if (!draft) return 'New draft';
    const rawText = String(draft.text || '').trim();
    if (rawText) {
      const firstLine = rawText.split('\n').map((l) => l.trim()).find(Boolean) || rawText;
      const compact = firstLine.replace(/\s+/g, ' ').trim();
      return compact.length > 48 ? `${compact.slice(0, 47)}…` : compact;
    }
    if (Array.isArray(draft.attachments) && draft.attachments.length > 0) {
      return `${draft.attachments.length} attachment${draft.attachments.length === 1 ? '' : 's'}`;
    }
    if (draft.primary_project_id) {
      const p = projectByID(draft.primary_project_id);
      return p ? `${p.display_name} draft` : 'New draft';
    }
    return 'General draft';
  }

  function normalizeDraftRecord(raw) {
    if (!raw || typeof raw !== 'object' || !raw.id) return null;
    const nowMs = Date.now();
    const rec = {
      id: String(raw.id),
      primary_project_id: raw.primary_project_id || null,
      linked_project_ids: Array.isArray(raw.linked_project_ids) ? raw.linked_project_ids.slice() : [],
      title: String(raw.title || ''),
      text: String(raw.text || ''),
      attachments: cloneAttachments(raw.attachments),
      mode: raw.mode === 'ask_plan' ? 'ask_plan' : 'act',
      unattended_mode: Boolean(raw.unattended_mode),
      user_overridden_controls: Boolean(raw.user_overridden_controls),
      role_id: String(raw.role_id || 'implementer'),
      model_id: raw.model_id ? String(raw.model_id) : null,
      engine_id: raw.engine_id ? String(raw.engine_id) : null,
      behavior_profile_id: raw.behavior_profile_id ? String(raw.behavior_profile_id) : null,
      effort: String(raw.effort || '').trim().toLowerCase(),
      plan_swarm_review_rounds: coerceSwarmReviewRounds(raw.plan_swarm_review_rounds),
      impl_swarm_review_rounds: coerceSwarmReviewRounds(raw.impl_swarm_review_rounds),
      explicitly_saved: Boolean(raw.explicitly_saved),
      created_at: Number(raw.created_at || nowMs),
      updated_at: Number(raw.updated_at || nowMs)
    };
    if (!rec.title) rec.title = deriveDraftTitle(rec);
    return rec;
  }

  function attachmentsEqual(a, b) {
    const la = Array.isArray(a) ? a : [];
    const lb = Array.isArray(b) ? b : [];
    if (la.length !== lb.length) return false;
    for (let i = 0; i < la.length; i++) {
      if (!la[i] || !lb[i]) return false;
      if (
        String(la[i].sha256 || '') !== String(lb[i].sha256 || '') ||
        String(la[i].name || '') !== String(lb[i].name || '') ||
        String(la[i].mime_type || '') !== String(lb[i].mime_type || '')
      ) {
        return false;
      }
    }
    return true;
  }

  function sessionInputEquals(a, b) {
    if (!a || !b) return false;
    return String(a.text || '') === String(b.text || '') && attachmentsEqual(a.attachments, b.attachments);
  }

  function stringArraysEqual(a, b) {
    const la = Array.isArray(a) ? a : [];
    const lb = Array.isArray(b) ? b : [];
    if (la.length !== lb.length) return false;
    for (let i = 0; i < la.length; i++) {
      if (String(la[i] || '') !== String(lb[i] || '')) return false;
    }
    return true;
  }

  function draftContentEquals(a, b) {
    if (!a || !b) return false;
    return (
      String(a.primary_project_id || '') === String(b.primary_project_id || '') &&
      stringArraysEqual(a.linked_project_ids, b.linked_project_ids) &&
      String(a.text || '') === String(b.text || '') &&
      attachmentsEqual(a.attachments, b.attachments) &&
      (a.mode === 'ask_plan' ? 'ask_plan' : 'act') === (b.mode === 'ask_plan' ? 'ask_plan' : 'act') &&
      Boolean(a.unattended_mode) === Boolean(b.unattended_mode) &&
      Boolean(a.user_overridden_controls) === Boolean(b.user_overridden_controls) &&
      String(a.role_id || 'implementer') === String(b.role_id || 'implementer') &&
      String(a.model_id || '') === String(b.model_id || '') &&
      String(a.engine_id || '') === String(b.engine_id || '') &&
      String(a.behavior_profile_id || '') === String(b.behavior_profile_id || '') &&
      String(a.effort || '').trim().toLowerCase() === String(b.effort || '').trim().toLowerCase() &&
      coerceSwarmReviewRounds(a.plan_swarm_review_rounds) === coerceSwarmReviewRounds(b.plan_swarm_review_rounds) &&
      coerceSwarmReviewRounds(a.impl_swarm_review_rounds) === coerceSwarmReviewRounds(b.impl_swarm_review_rounds) &&
      Boolean(a.explicitly_saved) === Boolean(b.explicitly_saved)
    );
  }

  function sortNewDraftsList(list) {
    return list.sort((a, b) => {
      const diff = Number((b && b.created_at) || 0) - Number((a && a.created_at) || 0);
      if (diff !== 0) return diff;
      return String((a && a.id) || '').localeCompare(String((b && b.id) || ''));
    });
  }

  function loadNewDraftsFromStorage() {
    loadPromptDraftTombstonesFromStorage();
    try {
      const raw = localStorage.getItem(NEW_DRAFTS_KEY);
      if (!raw) {
        state.newDrafts = [];
        return state.newDrafts;
      }
      const parsed = JSON.parse(raw);
      if (!Array.isArray(parsed)) {
        state.newDrafts = [];
        return state.newDrafts;
      }
      const seen = new Set();
      const list = [];
      for (const item of parsed) {
        const norm = normalizeDraftRecord(item);
        if (!norm || seen.has(norm.id)) continue;
        seen.add(norm.id);
        list.push(norm);
      }
      sortNewDraftsList(list);
      state.newDrafts = list.slice(0, MAX_NEW_DRAFTS);
    } catch (err) {
      state.newDrafts = [];
    }
    return state.newDrafts;
  }

  function persistNewDraftsToStorage() {
    const list = Array.isArray(state.newDrafts) ? state.newDrafts.slice() : [];
    sortNewDraftsList(list);
    state.newDrafts = list.slice(0, MAX_NEW_DRAFTS);
    try {
      localStorage.setItem(NEW_DRAFTS_KEY, JSON.stringify(state.newDrafts));
    } catch (err) {
      // Ignore storage quota or private browsing errors.
    }
    persistPromptDraftTombstonesToStorage();
  }

  function findNewDraft(draftId) {
    if (!draftId || !Array.isArray(state.newDrafts)) return null;
    return state.newDrafts.find((d) => d && d.id === draftId) || null;
  }

  function upsertNewDraft(draft, opts) {
    const o = opts && typeof opts === 'object' ? opts : {};
    const norm = normalizeDraftRecord(draft);
    if (!norm) return null;
    if (!state.promptDraftTombstones || typeof state.promptDraftTombstones !== 'object') {
      state.promptDraftTombstones = {};
    }
    norm.title = deriveDraftTitle(norm);
    if (!Array.isArray(state.newDrafts)) state.newDrafts = [];
    const idx = state.newDrafts.findIndex((d) => d && d.id === norm.id);
    if (idx >= 0) {
      const existing = state.newDrafts[idx];
      norm.created_at = existing.created_at || norm.created_at;
      if (!o.preserveUpdatedAt) {
        norm.updated_at = nextPromptDraftTimestamp(norm.id, Number(norm.updated_at || 0) || Date.now());
      }
      state.newDrafts[idx] = norm;
    } else {
      if (!o.preserveUpdatedAt) {
        norm.updated_at = nextPromptDraftTimestamp(norm.id, Number(norm.updated_at || 0) || Date.now());
      }
      state.newDrafts.unshift(norm);
    }
    const normTs = Number(norm.updated_at || 0);
    if (!o.skipRemote) {
      delete state.promptDraftTombstones[norm.id];
      dirtyPromptDrafts.add(norm.id);
    } else {
      dirtyPromptDrafts.delete(norm.id);
      const tombTs = Number(state.promptDraftTombstones[norm.id] || 0);
      if (normTs > 0 && normTs > tombTs) {
        delete state.promptDraftTombstones[norm.id];
      }
    }
    persistNewDraftsToStorage();
    if (!o.skipRemote) {
      schedulePromptDraftSync(norm.id, norm, Boolean(o.immediate), Boolean(o.keepalive));
    }
    return norm;
  }

  function deleteNewDraft(draftId, opts) {
    if (!draftId) return false;
    const o = opts && typeof opts === 'object' ? opts : {};
    if (!state.promptDraftTombstones || typeof state.promptDraftTombstones !== 'object') {
      state.promptDraftTombstones = {};
    }
    const prevPending = pendingPromptSync.get(draftId) || null;
    const hadPending = Boolean(prevPending);
    const hadInFlight = inFlightPromptSync.has(draftId);
    // Compute the monotonic delete timestamp BEFORE cancelling the pending entry or removing the
    // local draft so pendingTs and entryTs raise the floor and the DELETE cannot lose to stale echoes.
    let deleteTs = 0;
    if (!o.consumed) {
      const optTs = Number(o.updatedAt || 0);
      deleteTs = o.skipRemote && optTs > 0 ? optTs : nextPromptDraftTimestamp(draftId, o.skipRemote ? optTs : 0);
    }
    cancelPendingPromptDraftSync(draftId);
    if (o.consumed) {
      markDraftConsumed(draftId);
    }
    let removed = false;
    if (Array.isArray(state.newDrafts)) {
      const before = state.newDrafts.length;
      state.newDrafts = state.newDrafts.filter((d) => d && d.id !== draftId);
      removed = state.newDrafts.length !== before;
    }
    dirtyPromptDrafts.delete(draftId);
    if (!o.consumed) {
      state.promptDraftTombstones[draftId] = Math.max(Number(state.promptDraftTombstones[draftId] || 0), deleteTs);
    }
    if (removed || !o.consumed) {
      persistNewDraftsToStorage();
    }
    if (!o.skipRemote && (removed || hadPending || hadInFlight || o.forceRemote)) {
      schedulePromptDraftSync(draftId, null, true, Boolean(o.keepalive), deleteTs || undefined);
    }
    return removed;
  }

  function syncActiveComposerToState(opts) {
    const o = opts && typeof opts === 'object' ? opts : {};
    const inp = el('chat-in');
    const text = inp ? String(inp.value || '') : '';
    const atts = cloneAttachments(state.attachments);

    if (state.currentSessionId && !state.draft) {
      setSessionComposerInput(state.currentSessionId, { text, attachments: atts }, {
        immediate: Boolean(o.immediate),
        keepalive: Boolean(o.keepalive)
      });
      return;
    }

    if (!state.currentSessionId && state.draft) {
      const existingSaved = findNewDraft(state.draft.id);
      const wasSaved = Boolean(existingSaved);
      const prevTitle = String(state.draft.title || '');
      const prevPreview = String(state.draft.text || '').trim().replace(/\s+/g, ' ').slice(0, 56);
      const prevAttLen = Array.isArray(state.draft.attachments) ? state.draft.attachments.length : 0;
      const prevHasContent = hasDraftContent(state.draft);
      const prevHasPersistable = hasDraftPersistableContent(state.draft);
      const prevSettingsSig = draftSettingsSignature(state.draft);
      const prevSavedSettingsSig = existingSaved ? draftSettingsSignature(existingSaved) : prevSettingsSig;

      state.draft.text = text;
      state.draft.attachments = atts;
      state.draft.mode = state.draftMode || state.draft.mode || 'act';
      state.draft.unattended_mode = Boolean(state.draftUnattended);
      state.draft.plan_swarm_review_rounds = coerceSwarmReviewRounds(state.draftPlanSwarmReviewRounds);
      state.draft.impl_swarm_review_rounds = coerceSwarmReviewRounds(state.draftImplSwarmReviewRounds);

      if (hasDraftPersistableContent(state.draft) || state.draft.explicitly_saved) {
        state.draft.title = deriveDraftTitle(state.draft);
        if (!existingSaved || !draftContentEquals(existingSaved, state.draft)) {
          state.draft.updated_at = Date.now();
          const saved = upsertNewDraft(state.draft, {
            immediate: Boolean(o.immediate),
            keepalive: Boolean(o.keepalive)
          });
          if (saved) state.draft.updated_at = saved.updated_at;
        }
      } else {
        state.draft.user_overridden_controls = false;
        state.draft.title = state.draft.primary_project_id
          ? (projectByID(state.draft.primary_project_id)?.display_name || 'New session')
          : 'General';
        if (wasSaved) {
          deleteNewDraft(state.draft.id, { keepalive: Boolean(o.keepalive) });
        }
      }

      const nowSaved = Boolean(findNewDraft(state.draft.id));
      const nextTitle = String(state.draft.title || '');
      const nextPreview = String(state.draft.text || '').trim().replace(/\s+/g, ' ').slice(0, 56);
      const nextAttLen = Array.isArray(state.draft.attachments) ? state.draft.attachments.length : 0;
      const nextHasContent = hasDraftContent(state.draft);
      const nextHasPersistable = hasDraftPersistableContent(state.draft);
      const nextSettingsSig = draftSettingsSignature(state.draft);
      const settingsChanged = prevSettingsSig !== nextSettingsSig || prevSavedSettingsSig !== nextSettingsSig;
      const hasActiveSearch = Boolean(state.searchQuery && state.searchQuery.trim());

      if (
        typeof AceLab.renderSessionLists === 'function' &&
        (hasActiveSearch || wasSaved !== nowSaved || prevTitle !== nextTitle || prevPreview !== nextPreview || prevAttLen !== nextAttLen || prevHasPersistable !== nextHasPersistable || settingsChanged)
      ) {
        AceLab.renderSessionLists();
      }
      if (
        typeof AceLab.updateDraftStatusUI === 'function' &&
        (wasSaved !== nowSaved || prevTitle !== nextTitle || prevHasContent !== nextHasContent || prevHasPersistable !== nextHasPersistable || settingsChanged || prevAttLen !== nextAttLen)
      ) {
        AceLab.updateDraftStatusUI();
      }
    }
  }

  function restoreComposerFromActiveTarget() {
    const inp = el('chat-in');
    if (state.currentSessionId && !state.draft) {
      const saved = getSessionComposerInput(state.currentSessionId);
      if (inp) inp.value = saved.text || '';
      state.attachments = cloneAttachments(saved.attachments);
    } else if (!state.currentSessionId && state.draft) {
      if (inp) inp.value = String(state.draft.text || '');
      state.attachments = cloneAttachments(state.draft.attachments);
      state.draftMode = state.draft.mode || 'act';
      state.draftUnattended = Boolean(state.draft.unattended_mode);
      state.draftPlanSwarmReviewRounds = coerceSwarmReviewRounds(state.draft.plan_swarm_review_rounds);
      state.draftImplSwarmReviewRounds = coerceSwarmReviewRounds(state.draft.impl_swarm_review_rounds);
    } else {
      if (inp) inp.value = '';
      state.attachments = [];
    }
    if (typeof AceLab.resizeTextarea === 'function') {
      AceLab.resizeTextarea();
    }
    if (typeof AceLab.renderAttachmentStrip === 'function') {
      AceLab.renderAttachmentStrip();
    }
    if (typeof AceLab.renderComposerActions === 'function') {
      AceLab.renderComposerActions();
    }
    if (!state.currentSessionId && state.draft && typeof AceLab.renderLockAndUnattended === 'function') {
      AceLab.renderLockAndUnattended();
    }
  }

  function cancelPendingPromptDraftSync(draftId) {
    if (!draftId) return;
    const prev = pendingPromptSync.get(draftId);
    if (prev && prev.timer) clearTimeout(prev.timer);
    pendingPromptSync.delete(draftId);
  }

  function cancelPendingSessionInputSync(sid) {
    if (!sid) return;
    const prev = pendingSessionSync.get(sid);
    if (prev && prev.timer) clearTimeout(prev.timer);
    pendingSessionSync.delete(sid);
  }

  function handleConsumedPromptDraft(draftId, createdSessionId) {
    if (!draftId) return;
    deleteNewDraft(draftId, { skipRemote: true, consumed: true });
    if (!state.currentSessionId && state.draft && state.draft.id === draftId && !isDraftCreating(state.draft)) {
      state.draft = null;
      if (state.popover && state.popover.kind === 'session-rounds' && typeof AceLab.closePopover === 'function') {
        AceLab.closePopover(false);
      }
      const inp = el('chat-in');
      if (inp) inp.value = '';
      state.attachments = [];
      if (typeof AceLab.resizeTextarea === 'function') AceLab.resizeTextarea();
      if (typeof AceLab.renderAttachmentStrip === 'function') AceLab.renderAttachmentStrip();
      if (typeof AceLab.renderComposerActions === 'function') AceLab.renderComposerActions();
      if (createdSessionId) {
        state.currentSessionId = createdSessionId;
        state.currentSession = null;
        state.events = [];
        state.checkpoints = [];
        state.promptQueue = [];
        state.handoffCard = null;
        state.evidence = null;
        if (typeof AceLab.loadBootstrap === 'function') {
          AceLab.loadBootstrap(true).then(() => {
            if (!state.draft && state.currentSessionId === createdSessionId && typeof AceLab.selectSession === 'function') {
              return AceLab.selectSession(createdSessionId);
            }
          }).catch(() => {});
        } else if (typeof AceLab.selectSession === 'function') {
          Promise.resolve(AceLab.selectSession(createdSessionId)).catch(() => {});
        }
        showToast('Draft started in another tab — opened session');
      } else if (typeof AceLab.startLazyDraft === 'function') {
        AceLab.startLazyDraft(null, true);
      }
    }
    if (typeof AceLab.renderSidebar === 'function') {
      AceLab.renderSidebar();
    }
  }

  /**
   * @param {string} url
   * @param {string} method
   * @param {any} [bodyObj]
   * @param {boolean} [useKeepalive]
   * @returns {Promise<any>}
   */
  function sendDraftRequest(url, method, bodyObj, useKeepalive) {
    if (typeof fetch !== 'function') return Promise.resolve();
    /** @type {RequestInit} */
    const opts = {
      method,
      credentials: 'same-origin',
      headers: {}
    };
    if (useKeepalive) opts.keepalive = true;
    if (bodyObj !== undefined) {
      /** @type {Record<string, string>} */ (opts.headers)['Content-Type'] = 'application/json';
      opts.body = JSON.stringify(bodyObj);
    }
    try {
      return Promise.resolve(fetch(url, opts)).catch(() => {});
    } catch (err) {
      return Promise.resolve();
    }
  }

  function pushPromptDraftToServer(draftId, draftObj, useKeepalive, deleteTs) {
    if (!draftId || state.authRequired || (!state.hydrated && !useKeepalive)) return null;
    const op = draftObj ? 'upsert' : 'delete';
    let updatedAt = op === 'delete'
      ? Number(deleteTs || 0)
      : Number(draftObj && draftObj.updated_at || 0);
    if (!(updatedAt > 0)) {
      updatedAt = op === 'delete'
        ? Number((state.promptDraftTombstones && state.promptDraftTombstones[draftId]) || 0)
        : Date.now();
    }
    if (!(updatedAt > 0)) updatedAt = Date.now();

    const seq = ++draftSyncSeqCounter;
    const prev = inFlightPromptSync.get(draftId) || null;
    const prevPromise = prev && prev.promise ? prev.promise : null;
    const entry = { seq, op, updated_at: updatedAt, promise: null };

    const execute = () => {
      let reqPromise;
      if (op === 'delete') {
        const url = `/api/v1/drafts/prompts/${encodeURIComponent(draftId)}?source_client_id=${encodeURIComponent(state.clientTabId || '')}&updated_at=${encodeURIComponent(String(updatedAt))}`;
        reqPromise = sendDraftRequest(url, 'DELETE', undefined, useKeepalive);
      } else {
        const payload = {
          primary_project_id: draftObj.primary_project_id || null,
          linked_project_ids: Array.isArray(draftObj.linked_project_ids) ? draftObj.linked_project_ids.slice() : [],
          title: String(draftObj.title || ''),
          text: String(draftObj.text || ''),
          attachments: cloneAttachments(draftObj.attachments),
          mode: draftObj.mode === 'ask_plan' ? 'ask_plan' : 'act',
          unattended_mode: Boolean(draftObj.unattended_mode),
          user_overridden_controls: Boolean(draftObj.user_overridden_controls),
          role_id: String(draftObj.role_id || 'implementer'),
          model_id: draftObj.model_id || null,
          engine_id: draftObj.engine_id || null,
          behavior_profile_id: draftObj.behavior_profile_id || null,
          effort: String(draftObj.effort || '').trim().toLowerCase(),
          plan_swarm_review_rounds: coerceSwarmReviewRounds(draftObj.plan_swarm_review_rounds),
          impl_swarm_review_rounds: coerceSwarmReviewRounds(draftObj.impl_swarm_review_rounds),
          explicitly_saved: Boolean(draftObj.explicitly_saved),
          created_at: Number(draftObj.created_at || Date.now()),
          updated_at: updatedAt,
          source_client_id: String(state.clientTabId || '')
        };
        reqPromise = sendDraftRequest(`/api/v1/drafts/prompts/${encodeURIComponent(draftId)}`, 'PUT', payload, useKeepalive);
      }
      const settled = Promise.resolve(reqPromise).then((resp) => {
        if (!resp || !resp.ok) return { ok: false, data: null };
        if (typeof resp.json !== 'function') return { ok: true, data: null };
        return Promise.resolve(resp.json()).catch(() => null).then((data) => ({ ok: true, data }));
      }).then((res) => {
        const ok = Boolean(res && res.ok === true);
        const data = res && res.data ? res.data : null;
        const cur = inFlightPromptSync.get(draftId);
        if (cur && cur.seq === entry.seq) {
          inFlightPromptSync.delete(draftId);
          if (op === 'upsert' && ok) {
            const latestPending = pendingPromptSync.get(draftId) || null;
            const localDraft = findNewDraft(draftId);
            if (
              (!latestPending || Number(latestPending.updated_at || 0) <= updatedAt) &&
              (!localDraft || Number(localDraft.updated_at || 0) <= updatedAt)
            ) {
              dirtyPromptDrafts.delete(draftId);
            }
          }
        }
        if (op === 'upsert' && data && data.consumed === true) {
          handleConsumedPromptDraft(draftId, data.session_id ? String(data.session_id) : '');
        }
        return data;
      }).catch(() => {
        const cur = inFlightPromptSync.get(draftId);
        if (cur && cur.seq === entry.seq) inFlightPromptSync.delete(draftId);
        return null;
      });
      const curBefore = inFlightPromptSync.get(draftId);
      if (!curBefore || curBefore.seq <= entry.seq) {
        entry.promise = settled;
        inFlightPromptSync.set(draftId, entry);
      }
      return settled;
    };

    if (!useKeepalive && prevPromise) {
      const chained = Promise.resolve(prevPromise).then(() => execute(), () => execute());
      entry.promise = chained;
      inFlightPromptSync.set(draftId, entry);
      return chained;
    }
    return execute();
  }

  function pushSessionInputToServer(sid, inputObj, useKeepalive, deleteTs) {
    if (!sid || state.authRequired || (!state.hydrated && !useKeepalive)) return null;
    const isDelete = !inputObj || (!String(inputObj.text || '').trim() && (!Array.isArray(inputObj.attachments) || inputObj.attachments.length === 0));
    const op = isDelete ? 'delete' : 'upsert';
    let updatedAt = isDelete ? Number(deleteTs || 0) : Number(inputObj.updated_at || 0);
    if (!(updatedAt > 0)) {
      updatedAt = isDelete
        ? Number((state.sessionInputTombstones && state.sessionInputTombstones[sid]) || 0)
        : Number(inputObj.updated_at || 0);
    }
    if (!(updatedAt > 0)) updatedAt = Date.now();

    const seq = ++draftSyncSeqCounter;
    const prev = inFlightSessionSync.get(sid) || null;
    const prevPromise = prev && prev.promise ? prev.promise : null;
    const entry = { seq, op, updated_at: updatedAt, promise: null };

    const execute = () => {
      let reqPromise;
      if (isDelete) {
        const url = `/api/v1/drafts/sessions/${encodeURIComponent(sid)}?source_client_id=${encodeURIComponent(state.clientTabId || '')}&updated_at=${encodeURIComponent(String(updatedAt))}`;
        reqPromise = sendDraftRequest(url, 'DELETE', undefined, useKeepalive);
      } else {
        const payload = {
          text: String(inputObj.text || ''),
          attachments: cloneAttachments(inputObj.attachments),
          updated_at: updatedAt,
          source_client_id: String(state.clientTabId || '')
        };
        reqPromise = sendDraftRequest(`/api/v1/drafts/sessions/${encodeURIComponent(sid)}`, 'PUT', payload, useKeepalive);
      }
      const settled = Promise.resolve(reqPromise).then((resp) => {
        if (!resp || !resp.ok) return { ok: false, data: null };
        if (typeof resp.json !== 'function') return { ok: true, data: null };
        return Promise.resolve(resp.json()).catch(() => null).then((data) => ({ ok: true, data }));
      }).then((res) => {
        const ok = Boolean(res && res.ok === true);
        const data = res && res.data ? res.data : null;
        const cur = inFlightSessionSync.get(sid);
        if (cur && cur.seq === entry.seq) {
          inFlightSessionSync.delete(sid);
          if (op === 'upsert' && ok && (!data || data.stale !== true)) {
            const latestPending = pendingSessionSync.get(sid) || null;
            const local = state.sessionInputs && state.sessionInputs[sid];
            if (
              (!latestPending || Number(latestPending.updated_at || 0) <= updatedAt) &&
              (!local || Number(local.updated_at || 0) <= updatedAt)
            ) {
              dirtySessionInputs.delete(sid);
            }
          }
        }
        return data;
      }).catch(() => {
        const cur = inFlightSessionSync.get(sid);
        if (cur && cur.seq === entry.seq) inFlightSessionSync.delete(sid);
        return null;
      });
      const curBefore = inFlightSessionSync.get(sid);
      if (!curBefore || curBefore.seq <= entry.seq) {
        entry.promise = settled;
        inFlightSessionSync.set(sid, entry);
      }
      return settled;
    };

    if (!useKeepalive && prevPromise) {
      const chained = Promise.resolve(prevPromise).then(() => execute(), () => execute());
      entry.promise = chained;
      inFlightSessionSync.set(sid, entry);
      return chained;
    }
    return execute();
  }

  function schedulePromptDraftSync(draftId, draftObj, immediate, useKeepalive, deleteTs) {
    if (!draftId) return;
    const prev = pendingPromptSync.get(draftId);
    if (prev && prev.timer) clearTimeout(prev.timer);
    const op = draftObj ? 'upsert' : 'delete';
    let updatedAt;
    if (op === 'delete') {
      updatedAt = Number(deleteTs || 0);
      if (!(updatedAt > 0)) updatedAt = Number((state.promptDraftTombstones && state.promptDraftTombstones[draftId]) || 0);
      if (!(updatedAt > 0)) updatedAt = Date.now();
    } else {
      const norm = normalizeDraftRecord(draftObj);
      updatedAt = Number((norm && norm.updated_at) || 0) || Date.now();
      draftObj = norm || draftObj;
    }
    const entry = {
      op,
      draft: op === 'delete' ? null : draftObj,
      updated_at: updatedAt,
      timer: null
    };
    const sendNow = op === 'delete' || immediate || useKeepalive;
    if (!state.hydrated || state.authRequired) {
      // Never drop a pending sync before hydration: keep an untimed entry so
      // mergeServerDrafts flushes it as soon as the session state is hydrated.
      pendingPromptSync.set(draftId, entry);
      return;
    }
    if (sendNow) {
      pendingPromptSync.delete(draftId);
      pushPromptDraftToServer(draftId, op === 'delete' ? null : entry.draft, Boolean(useKeepalive), op === 'delete' ? updatedAt : 0);
      return;
    }
    entry.timer = setTimeout(() => {
      const cur = pendingPromptSync.get(draftId);
      if (cur === entry) pendingPromptSync.delete(draftId);
      pushPromptDraftToServer(draftId, entry.draft, false, 0);
    }, DRAFT_SYNC_DEBOUNCE_MS);
    pendingPromptSync.set(draftId, entry);
  }

  function scheduleSessionInputSync(sid, inputObj, immediate, useKeepalive, deleteTs) {
    if (!sid) return;
    const prev = pendingSessionSync.get(sid);
    if (prev && prev.timer) clearTimeout(prev.timer);
    const isDelete = !inputObj || (!String(inputObj.text || '').trim() && (!Array.isArray(inputObj.attachments) || inputObj.attachments.length === 0));
    const op = isDelete ? 'delete' : 'upsert';
    let updatedAt;
    if (isDelete) {
      updatedAt = Number(deleteTs || 0);
      if (!(updatedAt > 0)) updatedAt = Number((state.sessionInputTombstones && state.sessionInputTombstones[sid]) || 0);
      if (!(updatedAt > 0)) updatedAt = Date.now();
    } else {
      updatedAt = Number(inputObj.updated_at || 0) || Date.now();
    }
    const entry = {
      op,
      input: isDelete ? null : {
        text: String(inputObj.text || ''),
        attachments: cloneAttachments(inputObj.attachments),
        updated_at: updatedAt
      },
      updated_at: updatedAt,
      timer: null
    };
    const sendNow = isDelete || Boolean(immediate) || Boolean(useKeepalive);
    if (!state.hydrated || state.authRequired) {
      // Never drop a pending sync before hydration: keep an untimed entry so
      // mergeServerDrafts flushes it as soon as the session state is hydrated.
      pendingSessionSync.set(sid, entry);
      return;
    }
    if (sendNow) {
      pendingSessionSync.delete(sid);
      pushSessionInputToServer(sid, entry.input, Boolean(useKeepalive), isDelete ? updatedAt : 0);
      return;
    }
    entry.timer = setTimeout(() => {
      const cur = pendingSessionSync.get(sid);
      if (cur === entry) pendingSessionSync.delete(sid);
      pushSessionInputToServer(sid, entry.input, false, 0);
    }, DRAFT_SYNC_DEBOUNCE_MS);
    pendingSessionSync.set(sid, entry);
  }

  function flushPendingDraftSync(useKeepalive) {
    const keepalive = Boolean(useKeepalive);
    if (state.authRequired) return;
    // Never drop queued syncs before hydration: a plain flush leaves them queued for the
    // post-hydration merge, while keepalive (beforeunload/pagehide/hidden) fires the request now.
    if (!state.hydrated && !keepalive) return;
    for (const [draftId, entry] of Array.from(pendingPromptSync.entries())) {
      if (entry && entry.timer) clearTimeout(entry.timer);
      pendingPromptSync.delete(draftId);
      if (!entry) {
        pushPromptDraftToServer(draftId, null, keepalive, 0);
        continue;
      }
      if (entry.op === 'delete' || !entry.draft) {
        pushPromptDraftToServer(draftId, null, keepalive, entry.updated_at);
      } else {
        pushPromptDraftToServer(draftId, entry.draft, keepalive, 0);
      }
    }
    for (const [sid, entry] of Array.from(pendingSessionSync.entries())) {
      if (entry && entry.timer) clearTimeout(entry.timer);
      pendingSessionSync.delete(sid);
      if (!entry) {
        pushSessionInputToServer(sid, null, keepalive, 0);
        continue;
      }
      if (entry.op === 'delete' || !entry.input) {
        pushSessionInputToServer(sid, null, keepalive, entry.updated_at);
      } else {
        pushSessionInputToServer(sid, entry.input, keepalive, 0);
      }
    }
  }

  function mergeServerDrafts(serverPrompts, serverInputs) {
    let sidebarChanged = false;
    if (!state.sessionInputTombstones || typeof state.sessionInputTombstones !== 'object') {
      state.sessionInputTombstones = {};
    }
    if (!state.promptDraftTombstones || typeof state.promptDraftTombstones !== 'object') {
      state.promptDraftTombstones = {};
    }
    if (Array.isArray(serverPrompts)) {
      const mergedMap = new Map();
      const serverIds = new Set();
      const prevDrafts = new Map();
      for (const local of (Array.isArray(state.newDrafts) ? state.newDrafts : [])) {
        if (local && local.id) prevDrafts.set(local.id, local);
      }
      for (const raw of serverPrompts) {
        const norm = normalizeDraftRecord(raw);
        if (!norm) continue;
        serverIds.add(norm.id);
        const updatedAt = Number(norm.updated_at || 0);
        const tombTs = Number(state.promptDraftTombstones[norm.id] || 0);
        const pending = pendingPromptSync.get(norm.id) || null;
        const inFlight = inFlightPromptSync.get(norm.id) || null;
        const pendingDeleteTs = (pending && pending.op === 'delete') ? Number(pending.updated_at || 0) : 0;
        const effectiveTombTs = Math.max(tombTs, pendingDeleteTs);
        const pendingUntimedDelete = Boolean(pending && pending.op === 'delete' && pendingDeleteTs === 0);
        if (
          (inFlight && inFlight.op === 'delete') ||
          (effectiveTombTs > 0 && effectiveTombTs >= updatedAt) ||
          pendingUntimedDelete
        ) {
          // A local discard/delete in flight or a tombstone newer than the server copy wins.
          if (
            !(inFlight && inFlight.op === 'delete') &&
            !(pending && pending.op === 'delete' && pending.timer) &&
            (effectiveTombTs >= updatedAt || pendingUntimedDelete)
          ) {
            const flushTs = effectiveTombTs > 0 ? effectiveTombTs : tombTs;
            if (pending && pending.op === 'delete' && !pending.timer) pendingPromptSync.delete(norm.id);
            if (flushTs > 0) pushPromptDraftToServer(norm.id, null, false, flushTs);
          }
          continue;
        }
        if (pending && pending.op === 'delete' && updatedAt > pendingDeleteTs) {
          // Server has a strictly newer edit than our stale pre-hydration delete: drop the delete
          // instead of letting it linger and destroy the newer server draft.
          if (pending.timer) clearTimeout(pending.timer);
          pendingPromptSync.delete(norm.id);
          if (tombTs > 0 && tombTs <= pendingDeleteTs) delete state.promptDraftTombstones[norm.id];
        }
        mergedMap.set(norm.id, norm);
      }
      for (const local of prevDrafts.values()) {
        const srv = mergedMap.get(local.id);
        const pending = pendingPromptSync.get(local.id) || null;
        const inFlight = inFlightPromptSync.get(local.id) || null;
        const localTs = Number(local.updated_at || 0);
        if (!srv) {
          if (isDraftConsumed(local.id) || isDraftCreating(local)) continue;
          if (dirtyPromptDrafts.has(local.id) || (pending && pending.op === 'upsert') || (inFlight && inFlight.op === 'upsert')) {
            if (hasDraftPersistableContent(local) || local.explicitly_saved) {
              mergedMap.set(local.id, local);
              if (pending && pending.op === 'upsert' && !pending.timer) {
                pendingPromptSync.delete(local.id);
                pushPromptDraftToServer(local.id, local, false);
              } else if (!pending && !inFlight) {
                pushPromptDraftToServer(local.id, local, false);
              }
            } else {
              cancelPendingPromptDraftSync(local.id);
              dirtyPromptDrafts.delete(local.id);
            }
            continue;
          }
          // Server deleted it (or the entry is stale) and it is not locally dirty: drop it
          // without resurrecting it on the server.
          if (serverIds.has(local.id)) sidebarChanged = true;
          continue;
        }
        const srvTs = Number(srv.updated_at || 0);
        if ((pending && pending.op === 'upsert') || (inFlight && inFlight.op === 'upsert') || dirtyPromptDrafts.has(local.id)) {
          if (localTs >= srvTs) {
            mergedMap.set(local.id, local);
            if (pending && pending.op === 'upsert' && !pending.timer) {
              pendingPromptSync.delete(local.id);
              pushPromptDraftToServer(local.id, local, false);
            } else if (!pending && !inFlight) {
              pushPromptDraftToServer(local.id, local, false);
            }
            continue;
          }
        }
        if (localTs > srvTs) {
          mergedMap.set(local.id, local);
          if (!pending && !inFlight) {
            pushPromptDraftToServer(local.id, local, false);
          }
          continue;
        }
        if (srvTs >= localTs) {
          if (pending && pending.op === 'upsert' && Number(pending.updated_at || 0) < srvTs) {
            cancelPendingPromptDraftSync(local.id);
          }
          dirtyPromptDrafts.delete(local.id);
        }
      }
      // Flush pre-hydration pending DELETEs for drafts absent from the server snapshot.
      for (const [draftId, entry] of Array.from(pendingPromptSync.entries())) {
        if (!entry || entry.timer || entry.op !== 'delete') continue;
        if (serverIds.has(draftId)) continue;
        pendingPromptSync.delete(draftId);
        pushPromptDraftToServer(draftId, null, false, entry.updated_at);
      }
      const nextList = Array.from(mergedMap.values());
      sortNewDraftsList(nextList);
      state.newDrafts = nextList.slice(0, MAX_NEW_DRAFTS);
      persistNewDraftsToStorage();
      sidebarChanged = true;
      if (!state.currentSessionId && state.draft && !isDraftCreating(state.draft)) {
        if (serverIds.has(state.draft.id)) {
          const synced = mergedMap.get(state.draft.id);
          if (synced && Number(synced.updated_at || 0) > Number(state.draft.updated_at || 0)) {
            state.draft = Object.assign({}, synced, {
              linked_project_ids: synced.linked_project_ids.slice(),
              attachments: cloneAttachments(synced.attachments)
            });
            restoreComposerFromActiveTarget();
            if (typeof AceLab.renderHeader === 'function') AceLab.renderHeader();
            if (typeof AceLab.renderLockAndUnattended === 'function') AceLab.renderLockAndUnattended();
            if (typeof AceLab.updateDraftStatusUI === 'function') AceLab.updateDraftStatusUI();
            if (state.popover && state.popover.kind === 'session-rounds' && typeof AceLab.refreshSessionRoundsPopover === 'function') {
              AceLab.refreshSessionRoundsPopover('');
            }
          }
        } else if (prevDrafts.has(state.draft.id) && !mergedMap.has(state.draft.id)) {
          const prevPrimaryProjectId = state.draft.primary_project_id || null;
          state.draft = null;
          const inp = el('chat-in');
          if (inp) inp.value = '';
          state.attachments = [];
          if (typeof AceLab.resizeTextarea === 'function') AceLab.resizeTextarea();
          if (typeof AceLab.renderAttachmentStrip === 'function') AceLab.renderAttachmentStrip();
          if (typeof AceLab.renderComposerActions === 'function') AceLab.renderComposerActions();
          if (typeof AceLab.startLazyDraft === 'function') AceLab.startLazyDraft(prevPrimaryProjectId, true);
          if (state.popover && state.popover.kind === 'session-rounds' && typeof AceLab.refreshSessionRoundsPopover === 'function') {
            AceLab.refreshSessionRoundsPopover('');
          }
        }
      }
    }

    if (serverInputs && typeof serverInputs === 'object' && !Array.isArray(serverInputs)) {
      const prevInputs = Object.assign({}, state.sessionInputs || {});
      const nextInputs = {};
      const composer = el('chat-in');
      const applyComposerInput = (text, attachments) => {
        if (composer && composer.value !== text) {
          composer.value = text;
        }
        state.attachments = cloneAttachments(attachments);
        if (typeof AceLab.resizeTextarea === 'function') AceLab.resizeTextarea();
        if (typeof AceLab.renderAttachmentStrip === 'function') AceLab.renderAttachmentStrip();
        if (typeof AceLab.renderComposerActions === 'function') AceLab.renderComposerActions();
      };
      for (const sid of Object.keys(serverInputs)) {
        const srv = serverInputs[sid];
        if (!srv || typeof srv !== 'object') continue;
        const text = String(srv.text || '');
        const attachments = cloneAttachments(srv.attachments);
        const updatedAt = Number(srv.updated_at || 0);
        if (!text.trim() && attachments.length === 0) continue;
        const tombTs = Number(state.sessionInputTombstones[sid] || 0);
        const pending = pendingSessionSync.get(sid) || null;
        const inFlight = inFlightSessionSync.get(sid) || null;
        const local = prevInputs[sid] || null;
        const pendingDeleteTs = (pending && pending.op === 'delete') ? Number(pending.updated_at || 0) : 0;
        const effectiveTombTs = Math.max(tombTs, pendingDeleteTs);
        const pendingUntimedDelete = Boolean(pending && pending.op === 'delete' && pendingDeleteTs === 0);
        if (
          (inFlight && inFlight.op === 'delete') ||
          (effectiveTombTs > 0 && effectiveTombTs >= updatedAt) ||
          pendingUntimedDelete
        ) {
          // Locally cleared tombstone or in-flight DELETE wins: never restore the stale server value.
          if (
            !(inFlight && inFlight.op === 'delete') &&
            !(pending && pending.op === 'delete' && pending.timer) &&
            (effectiveTombTs >= updatedAt || pendingUntimedDelete)
          ) {
            const flushTs = effectiveTombTs > 0 ? effectiveTombTs : tombTs;
            if (pending && pending.op === 'delete' && !pending.timer) pendingSessionSync.delete(sid);
            if (flushTs > 0) pushSessionInputToServer(sid, null, false, flushTs);
          }
          continue;
        }
        if (pending && pending.op === 'delete' && updatedAt > pendingDeleteTs) {
          // Server has a strictly newer edit than our stale pre-hydration delete: drop the delete
          // instead of letting it linger and destroy the newer server draft.
          if (pending.timer) clearTimeout(pending.timer);
          pendingSessionSync.delete(sid);
          if (tombTs > 0 && tombTs <= pendingDeleteTs) delete state.sessionInputTombstones[sid];
        }
        if ((pending && pending.op === 'upsert') || (inFlight && inFlight.op === 'upsert') || dirtySessionInputs.has(sid)) {
          if (local && Number(local.updated_at || 0) >= updatedAt) {
            nextInputs[sid] = local;
            if (pending && pending.op === 'upsert' && !pending.timer) {
              pendingSessionSync.delete(sid);
              pushSessionInputToServer(sid, local, false, 0);
            }
            continue;
          }
        }
        if (!local || updatedAt > Number(local.updated_at || 0)) {
          nextInputs[sid] = { text, attachments, updated_at: updatedAt };
          delete state.sessionInputTombstones[sid];
          dirtySessionInputs.delete(sid);
          if (!local || !sessionInputEquals(local, nextInputs[sid])) {
            sidebarChanged = true;
            if (state.currentSessionId === sid && !state.draft) {
              applyComposerInput(text, attachments);
            }
          }
        } else if (Number(local.updated_at || 0) === updatedAt) {
          nextInputs[sid] = local;
          dirtySessionInputs.delete(sid);
        } else {
          nextInputs[sid] = local;
          if (!pending && !inFlight) {
            pushSessionInputToServer(sid, local, false, 0);
          }
        }
      }
      for (const sid of Object.keys(prevInputs)) {
        if (Object.prototype.hasOwnProperty.call(serverInputs, sid)) continue;
        const local = prevInputs[sid];
        if (!local) continue;
        const pending = pendingSessionSync.get(sid) || null;
        const inFlight = inFlightSessionSync.get(sid) || null;
        if (dirtySessionInputs.has(sid) || (pending && pending.op === 'upsert') || (inFlight && inFlight.op === 'upsert')) {
          nextInputs[sid] = local;
          if (pending && pending.op === 'upsert' && !pending.timer) {
            pendingSessionSync.delete(sid);
            pushSessionInputToServer(sid, local, false, 0);
          } else if (!pending && !inFlight) {
            pushSessionInputToServer(sid, local, false, 0);
          }
        } else {
          // Server deleted it and nothing local is dirty: drop stale local copy, never re-PUT it.
          sidebarChanged = true;
          if (state.currentSessionId === sid && !state.draft) {
            applyComposerInput('', []);
          }
        }
      }
      // Flush pre-hydration pending DELETEs for sessions absent from the server snapshot.
      for (const [sid, entry] of Array.from(pendingSessionSync.entries())) {
        if (!entry || entry.timer || entry.op !== 'delete') continue;
        if (Object.prototype.hasOwnProperty.call(serverInputs, sid)) continue;
        pendingSessionSync.delete(sid);
        pushSessionInputToServer(sid, null, false, entry.updated_at);
      }
      state.sessionInputs = pruneSessionInputsMap(nextInputs);
      persistSessionInputsToStorage();
    }

    if (sidebarChanged && typeof AceLab.renderSidebar === 'function') {
      AceLab.renderSidebar();
    }
  }

  function applyRemoteDraftEvent(rawPayload) {
    let payload = rawPayload;
    if (typeof rawPayload === 'string') {
      try {
        payload = JSON.parse(rawPayload);
      } catch (err) {
        return false;
      }
    }
    if (!payload || typeof payload !== 'object') return false;
    if (payload.source_client_id && payload.source_client_id === state.clientTabId) {
      return false;
    }
    if (payload.scope === 'prompt') {
      if (payload.op === 'delete' && payload.id) {
        const deletedId = String(payload.id);
        const incomingTs = Number(payload.updated_at || 0);
        const existingDraft = findNewDraft(deletedId);
        if (existingDraft && incomingTs > 0 && Number(existingDraft.updated_at || 0) > incomingTs) {
          return false;
        }
        cancelPendingPromptDraftSync(deletedId);
        if (payload.created_session_id) {
          handleConsumedPromptDraft(deletedId, String(payload.created_session_id));
          return true;
        }
        const removed = deleteNewDraft(deletedId, { skipRemote: true, updatedAt: incomingTs || undefined });
        if (!state.currentSessionId && state.draft && state.draft.id === deletedId && !isDraftCreating(state.draft)) {
          const prevPrimaryProjectId = state.draft.primary_project_id || null;
          state.draft = null;
          const inp = el('chat-in');
          if (inp) inp.value = '';
          state.attachments = [];
          if (typeof AceLab.resizeTextarea === 'function') AceLab.resizeTextarea();
          if (typeof AceLab.renderAttachmentStrip === 'function') AceLab.renderAttachmentStrip();
          if (typeof AceLab.renderComposerActions === 'function') AceLab.renderComposerActions();
          if (typeof AceLab.startLazyDraft === 'function') AceLab.startLazyDraft(prevPrimaryProjectId, true);
          if (state.popover && state.popover.kind === 'session-rounds' && typeof AceLab.refreshSessionRoundsPopover === 'function') {
            AceLab.refreshSessionRoundsPopover('');
          }
        }
        if (typeof AceLab.renderSidebar === 'function') {
          AceLab.renderSidebar();
        }
        return removed || true;
      }
      if (payload.op === 'upsert' && payload.draft && payload.draft.id) {
        const incoming = normalizeDraftRecord(payload.draft);
        if (!incoming) return false;
        if (isDraftConsumed(incoming.id)) return false;
        const incomingTs = Number(incoming.updated_at || 0);
        const tombTs = Number((state.promptDraftTombstones && state.promptDraftTombstones[incoming.id]) || 0);
        if (tombTs > 0 && incomingTs > 0 && incomingTs <= tombTs) {
          return false;
        }
        const pendingPrompt = pendingPromptSync.get(incoming.id) || null;
        if (pendingPrompt && pendingPrompt.op === 'delete' && (incomingTs <= 0 || incomingTs <= Number(pendingPrompt.updated_at || 0))) {
          return false;
        }
        if (pendingPrompt && pendingPrompt.op === 'upsert' && Number(pendingPrompt.updated_at || 0) > incomingTs) {
          return false;
        }
        const inFlightPrompt = inFlightPromptSync.get(incoming.id) || null;
        if (inFlightPrompt && inFlightPrompt.op === 'delete' && (incomingTs <= 0 || incomingTs <= Number(inFlightPrompt.updated_at || 0))) {
          return false;
        }
        if (inFlightPrompt && inFlightPrompt.op === 'upsert' && Number(inFlightPrompt.updated_at || 0) > incomingTs) {
          return false;
        }
        const existing = findNewDraft(incoming.id);
        if (existing && Number(existing.updated_at || 0) > incomingTs) {
          return false;
        }
        cancelPendingPromptDraftSync(incoming.id);
        upsertNewDraft(incoming, { skipRemote: true, preserveUpdatedAt: true });
        if (!state.currentSessionId && state.draft && state.draft.id === incoming.id && !isDraftCreating(state.draft)) {
          state.draft = Object.assign({}, incoming, {
            linked_project_ids: incoming.linked_project_ids.slice(),
            attachments: cloneAttachments(incoming.attachments)
          });
          restoreComposerFromActiveTarget();
          if (typeof AceLab.renderHeader === 'function') AceLab.renderHeader();
          if (typeof AceLab.renderLockAndUnattended === 'function') AceLab.renderLockAndUnattended();
          if (typeof AceLab.updateDraftStatusUI === 'function') AceLab.updateDraftStatusUI();
          if (state.popover && state.popover.kind === 'session-rounds' && typeof AceLab.refreshSessionRoundsPopover === 'function') {
            AceLab.refreshSessionRoundsPopover('');
          }
        }
        if (typeof AceLab.renderSidebar === 'function') {
          AceLab.renderSidebar();
        }
        return true;
      }
    } else if (payload.scope === 'session_input' && payload.session_id) {
      const sid = String(payload.session_id);
      if (payload.op === 'delete') {
        const incomingTs = Number(payload.updated_at || 0);
        const existing = state.sessionInputs && state.sessionInputs[sid];
        if (existing && incomingTs > 0 && Number(existing.updated_at || 0) > incomingTs) {
          return false;
        }
        const pending = pendingSessionSync.get(sid) || null;
        const inFlight = inFlightSessionSync.get(sid) || null;
        const newerLocalUpsert = incomingTs > 0 && Boolean(
          (pending && pending.op === 'upsert' && Number(pending.updated_at || 0) > incomingTs) ||
          (inFlight && inFlight.op === 'upsert' && Number(inFlight.updated_at || 0) > incomingTs)
        );
        if (newerLocalUpsert) {
          return false;
        }
        cancelPendingSessionInputSync(sid);
        clearSessionComposerInput(sid, { skipRemote: true, updatedAt: incomingTs > 0 ? incomingTs : undefined });
        if (state.currentSessionId === sid && !state.draft) {
          const inp = el('chat-in');
          if (inp) inp.value = '';
          state.attachments = [];
          if (typeof AceLab.resizeTextarea === 'function') AceLab.resizeTextarea();
          if (typeof AceLab.renderAttachmentStrip === 'function') AceLab.renderAttachmentStrip();
          if (typeof AceLab.renderComposerActions === 'function') AceLab.renderComposerActions();
        }
        if (typeof AceLab.renderSidebar === 'function') {
          AceLab.renderSidebar();
        }
        return true;
      }
      if (payload.op === 'upsert' && payload.input && typeof payload.input === 'object') {
        const existing = state.sessionInputs && state.sessionInputs[sid];
        const incomingTs = Number(payload.input.updated_at || 0);
        if (existing && incomingTs > 0 && Number(existing.updated_at || 0) > incomingTs) {
          return false;
        }
        const tombTs = Number((state.sessionInputTombstones && state.sessionInputTombstones[sid]) || 0);
        if (tombTs > 0 && incomingTs > 0 && incomingTs <= tombTs) {
          return false;
        }
        const pendingInput = pendingSessionSync.get(sid) || null;
        if (pendingInput && pendingInput.op === 'delete' && (incomingTs <= 0 || incomingTs <= Number(pendingInput.updated_at || 0))) {
          return false;
        }
        const inFlightInput = inFlightSessionSync.get(sid) || null;
        if (inFlightInput && inFlightInput.op === 'delete' && (incomingTs <= 0 || incomingTs <= Number(inFlightInput.updated_at || 0))) {
          return false;
        }
        setSessionComposerInput(sid, payload.input, { skipRemote: true });
        if (state.currentSessionId === sid && !state.draft) {
          const inp = el('chat-in');
          const nextText = String(payload.input.text || '');
          if (inp && inp.value !== nextText) inp.value = nextText;
          state.attachments = cloneAttachments(payload.input.attachments);
          if (typeof AceLab.resizeTextarea === 'function') AceLab.resizeTextarea();
          if (typeof AceLab.renderAttachmentStrip === 'function') AceLab.renderAttachmentStrip();
          if (typeof AceLab.renderComposerActions === 'function') AceLab.renderComposerActions();
        }
        if (typeof AceLab.renderSidebar === 'function') {
          AceLab.renderSidebar();
        }
        return true;
      }
    }
    return false;
  }

  function base64URLToBytes(b64url) {
    const raw = String(b64url || '').replace(/-/g, '+').replace(/_/g, '/');
    const pad = raw.length % 4 === 0 ? '' : '='.repeat(4 - (raw.length % 4));
    const bin = atob(raw + pad);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) {
      out[i] = bin.charCodeAt(i);
    }
    return out;
  }

  function bytesToBase64URL(buf) {
    const bytes = buf instanceof Uint8Array ? buf : new Uint8Array(buf || 0);
    let bin = '';
    for (let i = 0; i < bytes.length; i++) {
      bin += String.fromCharCode(bytes[i]);
    }
    return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '');
  }

  function isWebAuthnSupported() {
    try {
      return Boolean(
        typeof window !== 'undefined' &&
        window &&
        typeof window.PublicKeyCredential === 'function' &&
        typeof navigator !== 'undefined' &&
        navigator &&
        navigator.credentials &&
        typeof navigator.credentials.create === 'function' &&
        typeof navigator.credentials.get === 'function'
      );
    } catch (err) {
      return false;
    }
  }

  function lowestQuota() {
    if (!Array.isArray(state.quota) || state.quota.length === 0) return null;
    let worst = null;
    for (const q of state.quota) {
      if (typeof q.remaining_ratio !== 'number') continue;
      if (!worst || q.remaining_ratio < worst.remaining_ratio) {
        worst = q;
      }
    }
    return worst;
  }

  function isPhoneViewport() {
    return window.innerWidth <= 640;
  }

  function formatElapsed(ms) {
    const totalSec = Math.max(0, Math.floor(ms / 1000));
    const m = String(Math.floor(totalSec / 60)).padStart(2, '0');
    const s = String(totalSec % 60).padStart(2, '0');
    return `${m}:${s}`;
  }

  function formatDurationSec(sec) {
    const v = Number(sec || 0);
    if (!Number.isFinite(v) || v <= 0) return '0.0s';
    if (v < 60) return `${v.toFixed(1)}s`;
    const m = Math.floor(v / 60);
    const rem = Math.round(v % 60);
    return `${m}m ${rem}s`;
  }

  function formatTime(unixSec) {
    if (!unixSec) return '';
    const d = new Date(unixSec * 1000);
    return d.toISOString().slice(0, 16).replace('T', ' ');
  }

  /* ===== i18n, User Settings, Sync & Notifications ===== */
  function currentThinkingDisplay() {
    const mode = state.settings && state.settings.thinking_display;
    if (mode === 'always_expanded' || mode === 'always_collapsed') return mode;
    return DEFAULT_USER_SETTINGS.thinking_display;
  }

  function resolveEffectiveLocale(pref) {
    const raw = String(pref || (state.settings && state.settings.ui_language) || 'auto').trim().toLowerCase();
    if (raw === 'ja') return 'ja';
    if (raw === 'en') return 'en';
    try {
      if (typeof navigator !== 'undefined' && navigator) {
        const langs = Array.isArray(navigator.languages) && navigator.languages.length > 0
          ? navigator.languages
          : (navigator.language ? [navigator.language] : []);
        for (const item of langs) {
          const code = String(item || '').trim().toLowerCase();
          if (code === 'ja' || code.startsWith('ja-')) return 'ja';
          if (code === 'en' || code.startsWith('en-')) return 'en';
        }
      }
    } catch (err) {
      // Ignore restricted navigator environments.
    }
    return 'en';
  }

  function translateForLocale(loc, key, vars) {
    const k = String(key || '');
    const dict = I18N[loc] || I18N.en;
    let str = Object.prototype.hasOwnProperty.call(dict, k)
      ? dict[k]
      : (Object.prototype.hasOwnProperty.call(I18N.en, k) ? I18N.en[k] : k);
    if (vars && typeof vars === 'object') {
      str = String(str).replace(/\{([a-zA-Z0-9_.-]+)\}/g, (match, name) => {
        if (Object.prototype.hasOwnProperty.call(vars, name) && vars[name] !== undefined && vars[name] !== null) {
          return String(vars[name]);
        }
        return match;
      });
    }
    return String(str);
  }

  function t(key, vars) {
    return translateForLocale(resolveEffectiveLocale(state.settings && state.settings.ui_language), key, vars);
  }

  // Runtime string helper: resolves I18N[locale][key] first, then falls back to the
  // call-site en/ja pair so Japanese never silently degrades to English.
  function tr(key, en, ja, vars) {
    const k = String(key || '');
    const loc = resolveEffectiveLocale(state.settings && state.settings.ui_language);
    const dict = I18N[loc] || I18N.en;
    if (Object.prototype.hasOwnProperty.call(dict, k)) {
      return translateForLocale(loc, k, vars);
    }
    const base = loc === 'ja' ? (ja || en || k) : (en || k);
    let str = String(base);
    if (vars && typeof vars === 'object') {
      str = str.replace(/\{([a-zA-Z0-9_.-]+)\}/g, (match, name) => {
        if (Object.prototype.hasOwnProperty.call(vars, name) && vars[name] !== undefined && vars[name] !== null) {
          return String(vars[name]);
        }
        return match;
      });
    }
    return str;
  }
  AceLab.tr = tr;

  function updateComposerPlaceholder(settings, forcedLocale) {
    const s = settings || state.settings || DEFAULT_USER_SETTINGS;
    const inp = el('chat-in');
    if (!inp) return;
    const loc = forcedLocale || resolveEffectiveLocale(s.ui_language);
    const key = s.send_key === 'ctrl_enter' ? 'chat.input_placeholder_ctrl' : 'chat.input_placeholder';
    const nextPh = translateForLocale(loc, key);
    inp.placeholder = nextPh;
    if (typeof inp.setAttribute === 'function') {
      inp.setAttribute('placeholder', nextPh);
    }
  }

  let lastAppliedLocale = null;

  function applyLanguageToDOM(pref) {
    const loc = resolveEffectiveLocale(pref);
    try {
      const root = (typeof document !== 'undefined' && document && document.documentElement) ? document.documentElement : null;
      if (root) {
        root.lang = loc;
        if (typeof root.setAttribute === 'function') {
          root.setAttribute('lang', loc);
        }
      }
      if (typeof document !== 'undefined' && document && typeof document.querySelectorAll === 'function') {
        const readAttr = (node, dataKey, attrName) => {
          if (!node) return '';
          if (node.dataset && node.dataset[dataKey]) return node.dataset[dataKey];
          if (typeof node.getAttribute === 'function') return node.getAttribute(attrName) || '';
          return '';
        };
        const textNodes = document.querySelectorAll('[data-i18n]');
        if (textNodes && typeof textNodes.forEach === 'function') {
          textNodes.forEach((node) => {
            const key = readAttr(node, 'i18n', 'data-i18n');
            if (key) node.textContent = translateForLocale(loc, key);
          });
        }
        const phNodes = document.querySelectorAll('[data-i18n-placeholder]');
        if (phNodes && typeof phNodes.forEach === 'function') {
          phNodes.forEach((rawNode) => {
            /** @type {HTMLInputElement} */
            const node = /** @type {any} */ (rawNode);
            const key = readAttr(node, 'i18nPlaceholder', 'data-i18n-placeholder');
            if (key) {
              const effectiveKey = (node.id === 'chat-in' && state.settings && state.settings.send_key === 'ctrl_enter')
                ? 'chat.input_placeholder_ctrl'
                : ((node.id === 'flow-quick-input' && state.flowQuickKind === 'exec') ? 'flow.quick_placeholder_exec' : key);
              const val = translateForLocale(loc, effectiveKey);
              node.placeholder = val;
              if (typeof node.setAttribute === 'function') node.setAttribute('placeholder', val);
            }
          });
        }
        const ariaNodes = document.querySelectorAll('[data-i18n-aria]');
        if (ariaNodes && typeof ariaNodes.forEach === 'function') {
          ariaNodes.forEach((node) => {
            const key = readAttr(node, 'i18nAria', 'data-i18n-aria');
            if (key && typeof node.setAttribute === 'function') {
              node.setAttribute('aria-label', translateForLocale(loc, key));
            }
          });
        }
        const titleNodes = document.querySelectorAll('[data-i18n-title]');
        if (titleNodes && typeof titleNodes.forEach === 'function') {
          titleNodes.forEach((rawNode) => {
            /** @type {HTMLElement} */
            const node = /** @type {any} */ (rawNode);
            const key = readAttr(node, 'i18nTitle', 'data-i18n-title');
            if (key) {
              const val = translateForLocale(loc, key);
              node.title = val;
              if (typeof node.setAttribute === 'function') node.setAttribute('title', val);
            }
          });
        }
      }
    } catch (err) {
      // Ignore DOM environments without full element APIs.
    }
    // The lock banner copy (3-strike vs plain blocked) and sidebar status labels are
    // dynamic rather than attribute-driven, so re-render them after a locale change.
    try {
      if (typeof AceLab.renderLockAndUnattended === 'function') {
        AceLab.renderLockAndUnattended();
      }
    } catch (err) {
      // Ignore lock banner re-render errors in partial DOM environments.
    }
    try {
      if (typeof AceLab.renderSidebar === 'function') {
        AceLab.renderSidebar();
      }
      if (typeof AceLab.renderReviewPinTray === 'function') {
        AceLab.renderReviewPinTray();
      }
    } catch (err) {
      // Ignore sidebar re-render errors in partial DOM environments.
    }
    updateComposerPlaceholder(state.settings, loc);
    // A live locale change must re-render every dynamic surface (chat timeline, flow,
    // swarm, tasks, knowledge, profiles, settings, open drawers and popovers).
    if (loc !== lastAppliedLocale) {
      lastAppliedLocale = loc;
      try {
        refreshLocalizedViews();
      } catch (err) {
        // Ignore partial DOM environments.
      }
    }
    try {
      if (typeof AceLab.syncDocumentTitle === 'function') AceLab.syncDocumentTitle();
    } catch (err) {
      // Ignore document title sync errors in partial DOM environments.
    }
    return loc;
  }

  function resolveEffectiveTheme(themePref) {
    const raw = String(themePref || (state.settings && state.settings.theme) || DEFAULT_USER_SETTINGS.theme).trim();
    const theme = VALID_THEMES.has(raw) ? raw : DEFAULT_USER_SETTINGS.theme;
    if (theme === 'system') {
      try {
        if (typeof window !== 'undefined' && window && typeof window.matchMedia === 'function') {
          const mq = window.matchMedia('(prefers-color-scheme: light)');
          if (mq && mq.matches) return 'everforest-light';
        }
      } catch (err) {
        // Ignore matchMedia errors in headless environments.
      }
      return 'everforest-dark';
    }
    return theme;
  }

  function saveUIPrefsToStorage(settings) {
    const s = normalizeUserSettings(settings || state.settings);
    const payload = {
      theme: s.theme,
      ui_language: s.ui_language,
      font_scale: s.font_scale,
      code_wrap: Boolean(s.code_wrap),
      hide_flow_sessions: Boolean(s.hide_flow_sessions)
    };
    try {
      if (typeof localStorage !== 'undefined' && localStorage && typeof localStorage.setItem === 'function') {
        localStorage.setItem(UI_PREFS_STORAGE_KEY, JSON.stringify(payload));
      }
    } catch (err) {
      // Ignore storage quota or private browsing errors.
    }
    return payload;
  }

  function applySettingsToDOM(settings) {
    const s = normalizeUserSettings(settings || state.settings);
    const effectiveTheme = resolveEffectiveTheme(s.theme);
    try {
      const root = (typeof document !== 'undefined' && document && document.documentElement) ? document.documentElement : null;
      if (root && typeof root.setAttribute === 'function') {
        root.setAttribute('data-theme', effectiveTheme);
        root.setAttribute('data-font-scale', s.font_scale);
        root.setAttribute('data-code-wrap', s.code_wrap ? 'true' : 'false');
      }
    } catch (err) {
      // Ignore DOM environments without documentElement.
    }
    try {
      let meta = null;
      if (typeof document !== 'undefined' && document) {
        const metas = typeof document.getElementsByTagName === 'function'
          ? document.getElementsByTagName('meta')
          : null;
        if (metas && metas.length) {
          for (let i = 0; i < metas.length; i++) {
            const m = metas[i];
            if (!m) continue;
            const nameAttr = typeof m.getAttribute === 'function' ? m.getAttribute('name') : null;
            if (nameAttr === 'theme-color' || m.name === 'theme-color') {
              meta = m;
              break;
            }
          }
        }
        if (!meta && document.head && typeof document.head.querySelector === 'function') {
          meta = document.head.querySelector('meta[name="theme-color"]');
        }
      }
      if (meta) {
        const color = THEME_COLOR_META[effectiveTheme] || THEME_COLOR_META['everforest-dark'];
        if (typeof meta.setAttribute === 'function') meta.setAttribute('content', color);
        else meta.content = color;
      }
    } catch (err) {
      // Ignore DOM environments without a queryable document.
    }
    applyLanguageToDOM(s.ui_language);
    updateComposerPlaceholder(s);
    return s;
  }

  function loadUIPrefsFromStorage() {
    const merged = cloneSettings(state.settings || DEFAULT_USER_SETTINGS);
    let hasStoredHideFlow = false;
    try {
      if (typeof localStorage !== 'undefined' && localStorage && typeof localStorage.getItem === 'function') {
        const raw = localStorage.getItem(UI_PREFS_STORAGE_KEY);
        if (raw) {
          const parsed = JSON.parse(raw);
          if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
            if (typeof parsed.theme === 'string') merged.theme = parsed.theme;
            if (typeof parsed.ui_language === 'string') merged.ui_language = parsed.ui_language;
            if (typeof parsed.font_scale === 'string') merged.font_scale = parsed.font_scale;
            if (typeof parsed.code_wrap === 'boolean') merged.code_wrap = parsed.code_wrap;
            if (typeof parsed.hide_flow_sessions === 'boolean') {
              merged.hide_flow_sessions = parsed.hide_flow_sessions;
              hasStoredHideFlow = true;
            }
          }
        }
      }
    } catch (err) {
      // Ignore malformed stored UI prefs.
    }
    if (!hasStoredHideFlow) {
      merged.hide_flow_sessions = readHideFlowSessions();
    }
    const normalized = normalizeUserSettings(merged);
    state.settings = normalized;
    state.hideFlowSessions = Boolean(normalized.hide_flow_sessions);
    loadProjectFilterFromStorage();
    applySettingsToDOM(normalized);
    return normalized;
  }

  let settingsPatchChain = Promise.resolve();
  let pendingSettingsPatches = 0;
  let lastConfirmedSettings = null;

  function renderSettingsIfOpen() {
    if (state.view !== 'settings') return;
    if (typeof AceLab.renderSettingsView === 'function') {
      AceLab.renderSettingsView();
    } else if (views.settings && typeof views.settings.render === 'function') {
      views.settings.render();
    }
  }

  function refreshLocalizedViews() {
    if (typeof AceLab.closePopover === 'function') {
      const openPop = state.popover || null;
      if (!(openPop && openPop.kind === 'swarm-history')) {
        try { AceLab.closePopover(false); } catch (err) { /* ignore */ }
      }
    }
    if (typeof AceLab.updateComposerPlaceholder === 'function') {
      try { AceLab.updateComposerPlaceholder(state.settings); } catch (err) { /* ignore */ }
    }
    if (typeof AceLab.renderSidebar === 'function') AceLab.renderSidebar();
    if (typeof AceLab.renderHeader === 'function') AceLab.renderHeader();
    if (typeof AceLab.renderComposerActions === 'function') AceLab.renderComposerActions();
    if (typeof AceLab.renderChatView === 'function') AceLab.renderChatView();
    if (typeof AceLab.renderLockAndUnattended === 'function') AceLab.renderLockAndUnattended();
    if (state.flowCanvasHydrated && typeof AceLab.renderFlowView === 'function') AceLab.renderFlowView();
    if (state.selectedNodeId && typeof AceLab.renderNodeInspector === 'function') AceLab.renderNodeInspector();
    if (typeof AceLab.renderInlineSwarmCard === 'function') AceLab.renderInlineSwarmCard();
    if (state.filePanelOpen && typeof AceLab.renderFileDrawer === 'function') AceLab.renderFileDrawer();
    if (state.sideSessionOpen && typeof AceLab.renderSideSessionDrawer === 'function') AceLab.renderSideSessionDrawer();
    const editorBusy = state.view === 'settings' && typeof AceLab.hasActiveSettingsEditor === 'function'
      ? Boolean(AceLab.hasActiveSettingsEditor())
      : (typeof AceLab.hasActiveInlineEditor === 'function' && AceLab.hasActiveInlineEditor(state.view));
    if (state.view === 'swarm') {
      if (typeof AceLab.renderSwarmView === 'function') AceLab.renderSwarmView();
    } else if (state.view === 'flow') {
      if (typeof AceLab.renderFlowView === 'function') AceLab.renderFlowView();
    } else if (state.view === 'tasks') {
      if (!editorBusy && typeof AceLab.renderTasksView === 'function') AceLab.renderTasksView();
    } else if (state.view === 'knowledge') {
      if (!editorBusy && typeof AceLab.renderKnowledgeView === 'function') AceLab.renderKnowledgeView();
    } else if (state.view === 'profiles') {
      if (!editorBusy && typeof AceLab.renderProfilesView === 'function') AceLab.renderProfilesView();
    } else if (state.view === 'settings') {
      if (!editorBusy) renderSettingsIfOpen();
      else state.settingsPendingRender = true;
    }
  }

  function extractDefaultChatModel(resp) {
    if (!resp || typeof resp !== 'object') return null;
    if (resp.default_chat_model && typeof resp.default_chat_model === 'object' && resp.default_chat_model.model_id) {
      return resp.default_chat_model;
    }
    if (Array.isArray(resp.feature_slots)) {
      const chatSlot = resp.feature_slots.find((s) => s && s.slot === 'chat');
      const eff = chatSlot && chatSlot.effective;
      if (eff && (eff.model || eff.model_id)) {
        return {
          engine_id: eff.engine || eff.engine_id || '',
          model_id: eff.model || eff.model_id || '',
          behavior_profile_id: eff.behavior_profile || eff.behavior_profile_id || '',
          effort: eff.effort || eff.default_effort || ''
        };
      }
    }
    return null;
  }

  function mergePartialSettings(base, patch) {
    const merged = cloneSettings(base || DEFAULT_USER_SETTINGS);
    if (!patch || typeof patch !== 'object') return normalizeUserSettings(merged);
    for (const key of Object.keys(patch)) {
      if (key === 'feature_models') {
        const fm = patch.feature_models;
        if (fm === null) {
          merged.feature_models = {};
        } else if (fm && typeof fm === 'object' && !Array.isArray(fm)) {
          for (const slot of Object.keys(fm)) {
            if (!VALID_FEATURE_SLOTS.has(slot)) continue;
            const ov = fm[slot];
            if (!ov || typeof ov !== 'object') {
              delete merged.feature_models[slot];
            } else {
              const hasPrimary = Boolean(String(ov.model || '').trim() || String(ov.effort || '').trim());
              const hasNoFB = Boolean(ov.no_fallback);
              const hasFBs = !hasNoFB && Array.isArray(ov.fallbacks) && ov.fallbacks.some((fb) => fb && String(fb.model || '').trim());
              if (!hasPrimary && !hasNoFB && !hasFBs) {
                delete merged.feature_models[slot];
              } else {
                merged.feature_models[slot] = Object.assign({}, ov, {
                  fallbacks: (!hasNoFB && Array.isArray(ov.fallbacks))
                    ? ov.fallbacks.map((fb) => Object.assign({}, fb))
                    : undefined
                });
              }
            }
          }
        }
      } else if (key === 'plugin_enabled') {
        const pe = patch.plugin_enabled;
        if (pe === null) {
          merged.plugin_enabled = {};
        } else if (pe && typeof pe === 'object' && !Array.isArray(pe)) {
          for (const rawId of Object.keys(pe)) {
            const id = String(rawId).trim();
            if (!id) continue;
            const val = pe[rawId];
            if (val === null || val === undefined) {
              delete merged.plugin_enabled[id];
            } else {
              merged.plugin_enabled[id] = val === true;
            }
          }
        }
      } else {
        merged[key] = patch[key];
      }
    }
    return normalizeUserSettings(merged);
  }

  function applyResolvedSettings(rawSettings, revision, defaultChatModel, opts) {
    const force = Boolean(opts && opts.force);
    const hasRev = typeof revision === 'number' && Number.isFinite(revision) && revision > 0;
    if (hasRev && revision < state.settingsRevision && !force) {
      return false;
    }
    const prevDraftHasCustomSettings = Boolean(state.draft && hasDraftSessionSettings(state.draft));
    const prevHideFlow = Boolean(state.hideFlowSessions);
    const prevLang = state.settings ? state.settings.ui_language : DEFAULT_USER_SETTINGS.ui_language;
    const prevLocale = resolveEffectiveLocale(prevLang);
    const next = normalizeUserSettings(rawSettings);
    state.settings = next;
    if (hasRev) {
      state.settingsRevision = revision;
    } else if (force && typeof revision === 'number' && Number.isFinite(revision) && revision >= 0) {
      state.settingsRevision = revision;
    }
    state.hideFlowSessions = Boolean(next.hide_flow_sessions);
    if (!(opts && opts.skipStorage)) {
      saveUIPrefsToStorage(next);
    }
    applySettingsToDOM(next);
    if (pendingSettingsPatches === 0) {
      lastConfirmedSettings = cloneSettings(next);
    }

    if (defaultChatModel && typeof defaultChatModel === 'object' && defaultChatModel.model_id) {
      const mId = String(defaultChatModel.model_id || '').trim();
      const eId = String(defaultChatModel.engine_id || '').trim();
      const matched = findModelChoice(mId, eId);
      state.defaultRoleModel = {
        engine_id: eId,
        model_id: mId,
        behavior_profile_id: String(defaultChatModel.behavior_profile_id || '').trim(),
        effort: resolveEffortForModel(matched, defaultChatModel.effort || '')
      };
    }

    if (
      state.draft &&
      !hasDraftContent(state.draft) &&
      !prevDraftHasCustomSettings &&
      !state.draft.explicitly_saved &&
      !state.draft.user_overridden_controls
    ) {
      const nextMode = next.default_mode === 'ask_plan' ? 'ask_plan' : 'act';
      const nextUnatt = Boolean(next.default_unattended);
      state.draft.mode = nextMode;
      state.draft.unattended_mode = nextUnatt;
      state.draftMode = nextMode;
      state.draftUnattended = nextUnatt;

      const choices = availableModelChoices();
      const defRef = state.defaultRoleModel || (choices.length > 0 ? choices[0] : null);
      if (defRef) {
        const defChoice = findModelChoice(defRef.model_id, defRef.engine_id);
        state.draft.model_id = defRef.model_id || null;
        state.draft.engine_id = defRef.engine_id || null;
        state.draft.behavior_profile_id = defRef.behavior_profile_id || null;
        state.draft.effort = resolveEffortForModel(defChoice, defRef.effort || '') || '';
      }
      if (typeof AceLab.renderComposerActions === 'function') {
        AceLab.renderComposerActions();
      }
      if (typeof AceLab.renderLockAndUnattended === 'function') {
        AceLab.renderLockAndUnattended();
      }
    }

    const sysInfo = state.settingsPayload && state.settingsPayload.system_info;
    if (sysInfo && typeof sysInfo === 'object') {
      const resolveEffectiveRetention = (rawVal, defaultKey, fallback, allowZero) => {
        const rawNum = Number(rawVal || 0);
        if (Number.isInteger(rawNum) && rawNum > 0) return rawNum;
        const defRaw = sysInfo[defaultKey];
        if (typeof defRaw === 'number' && Number.isFinite(defRaw)) {
          const defNum = Math.trunc(defRaw);
          if (allowZero ? defNum >= 0 : defNum > 0) return defNum;
        }
        return fallback;
      };
      sysInfo.effective_flow_session_retention_hours = resolveEffectiveRetention(
        next.flow_session_retention_hours,
        'default_flow_session_retention_hours',
        72,
        false
      );
      sysInfo.effective_flow_node_retention_hours = resolveEffectiveRetention(
        next.flow_node_retention_hours,
        'default_flow_node_retention_hours',
        168,
        false
      );
      sysInfo.effective_flow_node_auto_dismiss_hours = resolveEffectiveRetention(
        next.flow_node_auto_dismiss_hours,
        'default_flow_node_auto_dismiss_hours',
        24,
        false
      );
      sysInfo.effective_session_auto_archive_hours = resolveEffectiveRetention(
        next.session_auto_archive_hours,
        'default_session_auto_archive_hours',
        0,
        true
      );
    }
    if (
      !(opts && opts.preserveWorkersSummary) &&
      sysInfo &&
      typeof sysInfo.effective_max_warm_workers === 'number' &&
      sysInfo.effective_max_warm_workers > 0
    ) {
      const cur = state.workersSummary || { warm: 0, max_warm: 0, running: 0 };
      const nextMaxWarm = sysInfo.effective_max_warm_workers;
      const prevMaxWarm = Number(cur.max_warm || 0);
      const prevWarm = Number(cur.warm || 0);
      const nextWarm = nextMaxWarm < prevWarm
        ? Math.min(prevWarm, Math.max(Number(cur.running || 0), nextMaxWarm))
        : prevWarm;
      if (nextMaxWarm !== prevMaxWarm || nextWarm !== prevWarm) {
        state.workersSummary = Object.assign(
          {},
          cur,
          { max_warm: nextMaxWarm, warm: nextWarm }
        );
        if (typeof AceLab.renderTopStatus === 'function') {
          AceLab.renderTopStatus();
        }
      }
    }

    if (state.hydrated) {
      const nextLocale = resolveEffectiveLocale(next.ui_language);
      if (prevLocale !== nextLocale) {
        refreshLocalizedViews();
      } else if (prevHideFlow !== state.hideFlowSessions) {
        if (typeof AceLab.renderSidebar === 'function') {
          AceLab.renderSidebar();
        }
      }
    }
    return true;
  }

  function removeStorageKeySafe(key) {
    try {
      if (typeof localStorage !== 'undefined' && localStorage && typeof localStorage.removeItem === 'function') {
        localStorage.removeItem(key);
      }
    } catch (err) {
      // Ignore storage errors in restricted environments.
    }
  }

  function patchSettings(partialPatch) {
    if (!partialPatch || typeof partialPatch !== 'object') {
      return Promise.resolve(state.settings);
    }
    if (pendingSettingsPatches === 0) {
      lastConfirmedSettings = cloneSettings(state.settings);
    }
    pendingSettingsPatches++;

    const prevLocale = resolveEffectiveLocale(state.settings && state.settings.ui_language);
    const prevHideFlow = Boolean(state.hideFlowSessions);
    const optimistic = mergePartialSettings(state.settings, partialPatch);
    state.settings = optimistic;
    state.hideFlowSessions = Boolean(optimistic.hide_flow_sessions);
    saveUIPrefsToStorage(optimistic);
    applySettingsToDOM(optimistic);
    state.settingsSaveState = 'saving';
    state.settingsError = '';
    const optimisticLocaleChanged = resolveEffectiveLocale(optimistic.ui_language) !== prevLocale;
    if (state.hydrated && optimisticLocaleChanged) {
      refreshLocalizedViews();
    } else {
      renderSettingsIfOpen();
      if (state.hydrated && prevHideFlow !== state.hideFlowSessions && typeof AceLab.renderSidebar === 'function') {
        AceLab.renderSidebar();
      }
    }

    const task = async () => {
      const rollbackSnapshot = cloneSettings(lastConfirmedSettings || DEFAULT_USER_SETTINGS);
      try {
        const resp = await apiFetch('/api/v1/settings', {
          method: 'PATCH',
          json: partialPatch
        });
        if (resp && typeof resp === 'object') {
          if (resp.feature_slots || resp.system || resp.system_info || resp.available_models) {
            state.settingsPayload = resp;
          }
          if (typeof resp.settings === 'object' && resp.settings !== null) {
            const rev = typeof resp.revision === 'number' ? resp.revision : state.settingsRevision;
            const defChat = extractDefaultChatModel(resp);
            applyResolvedSettings(resp.settings, rev, defChat);
            lastConfirmedSettings = cloneSettings(state.settings);
          }
        }
        pendingSettingsPatches = Math.max(0, pendingSettingsPatches - 1);
        if (pendingSettingsPatches === 0) {
          state.settingsSaveState = 'saved';
          state.settingsError = '';
        }
        renderSettingsIfOpen();
        return resp;
      } catch (err) {
        pendingSettingsPatches = Math.max(0, pendingSettingsPatches - 1);
        const beforeRollbackLocale = resolveEffectiveLocale(state.settings && state.settings.ui_language);
        state.settings = cloneSettings(rollbackSnapshot);
        state.hideFlowSessions = Boolean(state.settings.hide_flow_sessions);
        saveUIPrefsToStorage(state.settings);
        applySettingsToDOM(state.settings);
        state.settingsSaveState = 'error';
        state.settingsError = (err && err.message) ? String(err.message) : 'Failed to save settings';
        const rollbackLocaleChanged = resolveEffectiveLocale(state.settings && state.settings.ui_language) !== beforeRollbackLocale;
        if (state.hydrated && rollbackLocaleChanged) {
          refreshLocalizedViews();
        } else {
          renderSettingsIfOpen();
          if (state.hydrated && typeof AceLab.renderSidebar === 'function') {
            AceLab.renderSidebar();
          }
        }
        return null;
      }
    };

    settingsPatchChain = settingsPatchChain.then(task, task);
    return settingsPatchChain;
  }

  function resetAllSettings() {
    state.settingsSaveState = 'saving';
    state.settingsError = '';
    state.settingsResetArmedUntil = 0;
    renderSettingsIfOpen();

    const task = async () => {
      try {
        const resp = await apiFetch('/api/v1/settings', { method: 'DELETE' });
        removeStorageKeySafe(UI_PREFS_STORAGE_KEY);
        removeStorageKeySafe(HIDE_FLOW_SESSIONS_KEY);
        if (resp && typeof resp === 'object' && (resp.feature_slots || resp.system || resp.system_info || resp.available_models)) {
          state.settingsPayload = resp;
        }
        const nextSettings = (resp && typeof resp.settings === 'object' && resp.settings !== null)
          ? resp.settings
          : DEFAULT_USER_SETTINGS;
        const nextRev = (resp && typeof resp.revision === 'number') ? resp.revision : state.settingsRevision;
        const defChat = extractDefaultChatModel(resp);
        applyResolvedSettings(nextSettings, nextRev, defChat, { force: true, skipStorage: true });
        lastConfirmedSettings = cloneSettings(state.settings);
        state.settingsSaveState = 'saved';
        state.settingsError = '';
        renderSettingsIfOpen();
        if (state.hydrated && typeof AceLab.renderSidebar === 'function') {
          AceLab.renderSidebar();
        }
        return resp;
      } catch (err) {
        state.settingsSaveState = 'error';
        state.settingsError = (err && err.message) ? String(err.message) : 'Failed to reset settings';
        renderSettingsIfOpen();
        return null;
      }
    };

    settingsPatchChain = settingsPatchChain.then(task, task);
    return settingsPatchChain;
  }

  function playNotificationChime() {
    try {
      const AudioCtx = (typeof AudioContext !== 'undefined' && AudioContext) ||
        (typeof window !== 'undefined' && window && (window.AudioContext || window.webkitAudioContext)) ||
        (typeof webkitAudioContext !== 'undefined' && webkitAudioContext);
      if (typeof AudioCtx !== 'function') return false;
      const ctx = new AudioCtx();
      if (ctx.state === 'suspended' && typeof ctx.resume === 'function') {
        ctx.resume().catch(() => {});
      }
      const now = typeof ctx.currentTime === 'number' ? ctx.currentTime : 0;
      const notes = [
        { freq: 587.33, start: now, dur: 0.14 },
        { freq: 880.0, start: now + 0.12, dur: 0.22 }
      ];
      for (const n of notes) {
        const osc = ctx.createOscillator();
        const gain = ctx.createGain();
        osc.type = 'sine';
        osc.frequency.setValueAtTime(n.freq, n.start);
        gain.gain.setValueAtTime(0.0001, n.start);
        gain.gain.exponentialRampToValueAtTime(0.08, n.start + 0.02);
        gain.gain.exponentialRampToValueAtTime(0.0001, n.start + n.dur);
        osc.connect(gain);
        gain.connect(ctx.destination);
        osc.start(n.start);
        osc.stop(n.start + n.dur + 0.02);
      }
      if (typeof ctx.close === 'function') {
        setTimeout(() => {
          try { ctx.close(); } catch (e) {}
        }, 500);
      }
      return true;
    } catch (err) {
      return false;
    }
  }

  function triggerBrowserNotification(title, body, opts) {
    const o = opts && typeof opts === 'object' ? opts : {};
    const settings = state.settings || DEFAULT_USER_SETTINGS;
    const wantBrowser = Boolean(o.forceBrowser || settings.notify_browser);
    const wantSound = Boolean(o.forceSound || settings.notify_sound);
    if (!wantBrowser && !wantSound) return false;

    if (o.seq !== undefined && o.seq !== null && o.seq !== '') {
      const seqKey = String(o.seq);
      if (!(state.notifiedEventSeqs instanceof Set)) {
        state.notifiedEventSeqs = new Set();
      }
      if (state.notifiedEventSeqs.has(seqKey)) {
        return false;
      }
      state.notifiedEventSeqs.add(seqKey);
      if (state.notifiedEventSeqs.size > 500) {
        const first = state.notifiedEventSeqs.values().next().value;
        if (first !== undefined) state.notifiedEventSeqs.delete(first);
      }
    }

    let triggered = false;
    if (wantSound && playNotificationChime()) {
      triggered = true;
    }
    if (wantBrowser) {
      try {
        const NotifCtor = (typeof Notification !== 'undefined' && Notification) ||
          (typeof window !== 'undefined' && window && window.Notification);
        if (typeof NotifCtor === 'function' && NotifCtor.permission === 'granted') {
          const nOpts = { body: String(body || '') };
          if (o.tag) nOpts.tag = String(o.tag);
          const notif = new NotifCtor(String(title || 'Ace Lab'), nOpts);
          if (typeof o.onClick === 'function') {
            notif.onclick = o.onClick;
          }
          triggered = true;
        }
      } catch (err) {
        // Ignore Notification errors in restricted environments.
      }
    }
    return triggered;
  }

  // Listen for OS color-scheme changes when theme is set to 'system'.
  try {
    if (typeof window !== 'undefined' && window && typeof window.matchMedia === 'function') {
      const colorSchemeMQ = window.matchMedia('(prefers-color-scheme: light)');
      if (colorSchemeMQ && typeof colorSchemeMQ.addEventListener === 'function') {
        colorSchemeMQ.addEventListener('change', () => {
          if (state.settings && state.settings.theme === 'system') {
            applySettingsToDOM(state.settings);
          }
        });
      }
    }
  } catch (err) {
    // Ignore matchMedia listener errors.
  }

  loadUIPrefsFromStorage();

  registerActions({
    'dismiss-toast': () => {
      dismissToast();
    }
  });

  /**
   * Compute the exact UTF-8 byte length of a string.
   * @param {string} str
   * @returns {number}
   */
  function utf8ByteLength(str) {
    const s = String(str || '');
    if (typeof TextEncoder === 'function') {
      return new TextEncoder().encode(s).length;
    }
    let bytes = 0;
    for (let i = 0; i < s.length; i++) {
      const code = s.charCodeAt(i);
      if (code < 0x80) bytes += 1;
      else if (code < 0x800) bytes += 2;
      else if (code >= 0xd800 && code <= 0xdbff && i + 1 < s.length) {
        const next = s.charCodeAt(i + 1);
        if (next >= 0xdc00 && next <= 0xdfff) {
          bytes += 4;
          i++;
          continue;
        }
        bytes += 3;
      } else {
        bytes += 3;
      }
    }
    return bytes;
  }

  /**
   * Truncate a string to at most `maxBytes` UTF-8 bytes without splitting surrogate pairs.
   * @param {string} str
   * @param {number} maxBytes
   * @returns {string}
   */
  function truncateToUtf8Bytes(str, maxBytes) {
    const s = String(str || '');
    if (maxBytes <= 0) return '';
    if (utf8ByteLength(s) <= maxBytes) return s;
    let bytes = 0;
    let endIdx = 0;
    for (let i = 0; i < s.length; i++) {
      const code = s.charCodeAt(i);
      let step = 1;
      let charLen = 1;
      if (code < 0x80) step = 1;
      else if (code < 0x800) step = 2;
      else if (code >= 0xd800 && code <= 0xdbff && i + 1 < s.length) {
        const next = s.charCodeAt(i + 1);
        if (next >= 0xdc00 && next <= 0xdfff) {
          step = 4;
          charLen = 2;
        } else {
          step = 3;
        }
      } else {
        step = 3;
      }
      if (bytes + step > maxBytes) break;
      bytes += step;
      endIdx = i + charLen;
      if (charLen === 2) i++;
    }
    return s.slice(0, endIdx);
  }

  /**
   * Collect unique valid 64-hex SHA-256 attachment hashes from review pins.
   * @param {AceLabTypes.ReviewPin[]} pins
   * @returns {string[]}
   */
  function collectReviewPinAttachmentHashes(pins) {
    /** @type {string[]} */
    const out = [];
    const seen = new Set();
    for (const pin of pins) {
      if (!pin || pin.kind !== 'visual_evidence' || !pin.screenshotHash) continue;
      const norm = normalizeSHA256(pin.screenshotHash);
      if (norm && !seen.has(norm)) {
        seen.add(norm);
        out.push(norm);
      }
    }
    return out;
  }

  /**
   * Render the raw structured batch steer text for a list of review pins.
   * @param {AceLabTypes.ReviewPin[]} pins
   * @param {string} [extraNote]
   * @returns {string}
   */
  function buildBatchSteerText(pins, extraNote) {
    if (!Array.isArray(pins) || pins.length === 0) return '';
    const lines = [`[Batch Review Steer — ${pins.length} pinned item(s)]`, ''];
    for (let i = 0; i < pins.length; i++) {
      const p = pins[i];
      if (!p) continue;
      if (p.kind === 'diff_line') {
        const start = Math.max(1, Number(p.lineStart || 1));
        const end = Math.max(start, Number(p.lineEnd || start));
        const range = start === end ? `L${start}` : `L${start}-L${end}`;
        lines.push(`${i + 1}. [Diff] ${String(p.path || '')}:${range}`);
        const snippet = String(p.lineText || '').replace(/\r\n/g, '\n');
        if (snippet.trim().length > 0) {
          for (const sl of snippet.split('\n')) {
            lines.push(`   > ${sl}`);
          }
        }
        lines.push(`   Comment: ${String(p.comment || '').trim()}`);
      } else {
        const parts = [];
        if (p.artifactId) parts.push(`artifact=${String(p.artifactId)}`);
        if (p.viewport) parts.push(`viewport=${String(p.viewport)}`);
        if (p.selector) parts.push(`selector=${String(p.selector)}`);
        if (p.violationRule) parts.push(`rule=${String(p.violationRule)}`);
        if (p.screenshotHash) parts.push(`screenshot=${String(p.screenshotHash)}`);
        lines.push(`${i + 1}. [Visual Evidence] ${parts.join(' ').trim()}`);
        if (p.issue) lines.push(`   Issue: ${String(p.issue).trim()}`);
        lines.push(`   Comment: ${String(p.comment || '').trim()}`);
      }
      if (i < pins.length - 1) lines.push('');
    }
    const note = String(extraNote || '').trim();
    if (note) {
      lines.push('', `Note: ${note}`);
    }
    return lines.join('\n');
  }

  /**
   * Format queued review pins into one structured batch steer message capped at MAX_BATCH_STEER_BYTES.
   * @param {AceLabTypes.ReviewPin[]} [pins]
   * @param {string} [extraNote]
   * @returns {{ text: string, bytes: number, truncated: boolean }}
   */
  function formatBatchSteerMessage(pins, extraNote) {
    const list = Array.isArray(pins) ? pins : (Array.isArray(state.reviewPins) ? state.reviewPins : []);
    if (list.length === 0) {
      return { text: '', bytes: 0, truncated: false };
    }
    const raw = buildBatchSteerText(list, extraNote);
    const rawBytes = utf8ByteLength(raw);
    if (rawBytes <= MAX_BATCH_STEER_BYTES) {
      return { text: raw, bytes: rawBytes, truncated: false };
    }
    const suffix = '\n...[truncated]';
    const budget = Math.max(0, MAX_BATCH_STEER_BYTES - utf8ByteLength(suffix));
    const trimmed = truncateToUtf8Bytes(raw, budget) + suffix;
    return { text: trimmed, bytes: utf8ByteLength(trimmed), truncated: true };
  }

  /**
   * Validate and append a new diff_line or visual_evidence pin to the ReviewPins queue.
   * Enforces MAX_REVIEW_PINS (50) and MAX_BATCH_STEER_BYTES (256 KiB).
   * @param {AceLabTypes.ReviewPinInput} pinInput
   * @returns {{ ok: boolean, pin?: AceLabTypes.ReviewPin, error?: string }}
   */
  function addReviewPin(pinInput) {
    if (!Array.isArray(state.reviewPins)) state.reviewPins = [];
    if (!pinInput || typeof pinInput !== 'object') {
      return { ok: false, error: 'Invalid pin payload.' };
    }
    if (state.reviewPins.length >= MAX_REVIEW_PINS) {
      const msg = tr('review_pins.err_max_pins', 'Maximum of {max} review pins reached.', 'レビューピンの上限（{max} 件）に達しました。', { max: MAX_REVIEW_PINS });
      state.reviewPinError = msg;
      if (typeof AceLab.renderReviewPinTray === 'function') AceLab.renderReviewPinTray();
      return { ok: false, error: msg };
    }
    const comment = String(pinInput.comment || '').trim();
    if (!comment) {
      const msg = tr('review_pins.err_empty_comment', 'Enter a review comment before adding a pin.', 'ピンを追加する前にコメントを入力してください。');
      state.reviewPinError = msg;
      if (typeof AceLab.renderReviewPinTray === 'function') AceLab.renderReviewPinTray();
      return { ok: false, error: msg };
    }
    /** @type {AceLabTypes.ReviewPin} */
    let pin;
    if (pinInput.kind === 'diff_line') {
      const path = String(pinInput.path || '').trim();
      if (!path) {
        return { ok: false, error: 'Missing diff file path.' };
      }
      const rawStart = Math.max(1, Math.floor(Number(pinInput.lineStart || 1)));
      const rawEnd = Math.max(1, Math.floor(Number(pinInput.lineEnd || rawStart)));
      const lineStart = Math.min(rawStart, rawEnd);
      const lineEnd = Math.max(rawStart, rawEnd);
      pin = {
        id: `pin-${nextClientID()}`,
        kind: 'diff_line',
        path,
        lineStart,
        lineEnd,
        lineText: String(pinInput.lineText || ''),
        comment,
        createdAt: Date.now()
      };
    } else if (pinInput.kind === 'visual_evidence') {
      const artifactId = String(pinInput.artifactId || '').trim();
      const viewport = String(pinInput.viewport || '').trim();
      const selector = String(pinInput.selector || '').trim();
      const violationRule = String(pinInput.violationRule || '').trim();
      const issue = String(pinInput.issue || '').trim();
      const rawHash = String(pinInput.screenshotHash || '').trim();
      const normHash = normalizeSHA256(rawHash);
      const screenshotHash = normHash || rawHash;
      if (!artifactId && !viewport && !selector && !violationRule && !issue && !screenshotHash) {
        return { ok: false, error: 'Missing visual evidence target.' };
      }
      pin = {
        id: `pin-${nextClientID()}`,
        kind: 'visual_evidence',
        artifactId,
        viewport,
        selector,
        violationRule,
        issue,
        screenshotHash,
        comment,
        createdAt: Date.now()
      };
    } else {
      return { ok: false, error: 'Unsupported review pin kind.' };
    }

    const candidateList = state.reviewPins.concat([pin]);
    const candidateText = buildBatchSteerText(candidateList);
    const candidateBytes = utf8ByteLength(candidateText);
    const candidateEnvelopeBytes = utf8ByteLength(JSON.stringify({
      content: candidateText,
      delivery: 'steer',
      attachment_hashes: collectReviewPinAttachmentHashes(candidateList),
      client_id: 'pin-steer-0000000000000'
    }));
    if (candidateBytes > MAX_BATCH_STEER_BYTES || candidateEnvelopeBytes > MAX_BATCH_STEER_BYTES) {
      const msg = tr(
        'review_pins.err_max_bytes',
        'Batch steer payload exceeds the {max_kib} KiB limit.',
        'バッチ介入ペイロードが上限（{max_kib} KiB）を超えています。',
        { max_kib: Math.floor(MAX_BATCH_STEER_BYTES / 1024) }
      );
      state.reviewPinError = msg;
      if (typeof AceLab.renderReviewPinTray === 'function') AceLab.renderReviewPinTray();
      return { ok: false, error: msg };
    }

    state.reviewPins.push(pin);
    state.reviewPinError = '';
    if (typeof AceLab.renderReviewPinTray === 'function') AceLab.renderReviewPinTray();
    return { ok: true, pin };
  }

  /**
   * Remove a queued review pin by id.
   * @param {string} pinId
   * @returns {boolean}
   */
  function removeReviewPin(pinId) {
    if (!Array.isArray(state.reviewPins)) return false;
    const before = state.reviewPins.length;
    state.reviewPins = state.reviewPins.filter((p) => p && p.id !== pinId);
    const removed = state.reviewPins.length !== before;
    if (removed) {
      state.reviewPinError = '';
      if (typeof AceLab.renderReviewPinTray === 'function') AceLab.renderReviewPinTray();
    }
    return removed;
  }

  /**
   * Clear all queued review pins.
   * @returns {void}
   */
  function clearReviewPins() {
    state.reviewPins = [];
    state.reviewPinError = '';
    if (typeof AceLab.renderReviewPinTray === 'function') AceLab.renderReviewPinTray();
  }

  /**
   * Submit all queued review pins as ONE structured batch Steer message via
   * POST /api/v1/sessions/{id}/messages with delivery="steer".
   * Retains all queued pins on any non-2xx or network error; clears only after 2xx success.
   * @param {{ sessionId?: string, extraNote?: string }} [opts]
   * @returns {Promise<{ ok: boolean, count?: number, error?: string, response?: any }>}
   */
  async function sendBatchSteerPins(opts) {
    const o = opts && typeof opts === 'object' ? opts : {};
    if (state.reviewPinSending) {
      return { ok: false, error: 'Batch steer already in progress.' };
    }
    const pins = Array.isArray(state.reviewPins) ? state.reviewPins.slice() : [];
    if (pins.length === 0) {
      const msg = tr('review_pins.err_no_pins', 'No review pins queued.', '待機中のレビューピンがありません。');
      return { ok: false, error: msg };
    }
    const targetSid = String(o.sessionId || (!state.draft && state.currentSessionId) || '').trim();
    if (!targetSid) {
      const msg = tr('review_pins.err_no_session', 'Select an active session before sending review pins.', 'レビューピンを送信する前にアクティブなセッションを選択してください。');
      state.reviewPinError = msg;
      showToast(msg, true);
      if (typeof AceLab.renderReviewPinTray === 'function') AceLab.renderReviewPinTray();
      return { ok: false, error: msg };
    }

    const rawText = buildBatchSteerText(pins, o.extraNote);
    const attHashes = collectReviewPinAttachmentHashes(pins);
    /** @type {AceLabTypes.BatchSteerPayload} */
    const payload = {
      content: rawText,
      delivery: 'steer',
      attachment_hashes: attHashes,
      client_id: `pin-steer-${nextClientID()}`
    };
    const rawBytes = utf8ByteLength(rawText);
    const bodyBytes = utf8ByteLength(JSON.stringify(payload));
    if (rawBytes > MAX_BATCH_STEER_BYTES || bodyBytes > MAX_BATCH_STEER_BYTES) {
      const msg = tr(
        'review_pins.err_max_bytes',
        'Batch steer payload exceeds the {max_kib} KiB limit.',
        'バッチ介入ペイロードが上限（{max_kib} KiB）を超えています。',
        { max_kib: Math.floor(MAX_BATCH_STEER_BYTES / 1024) }
      );
      state.reviewPinError = msg;
      showToast(msg, true);
      if (typeof AceLab.renderReviewPinTray === 'function') AceLab.renderReviewPinTray();
      return { ok: false, error: msg };
    }

    state.reviewPinSending = true;
    state.reviewPinError = '';
    if (typeof AceLab.renderReviewPinTray === 'function') AceLab.renderReviewPinTray();

    try {
      const res = await apiFetch(`/api/v1/sessions/${encodeURIComponent(targetSid)}/messages`, {
        method: 'POST',
        json: payload
      });
      const sentIds = new Set(pins.map((p) => p.id));
      state.reviewPins = (Array.isArray(state.reviewPins) ? state.reviewPins : []).filter((p) => !sentIds.has(p.id));
      state.reviewPinError = '';
      showToast(tr('review_pins.sent_toast', 'Sent {count} review pin(s) as Steer', '{count} 件のレビューピンを介入送信しました', { count: pins.length }));
      return { ok: true, count: pins.length, response: res };
    } catch (err) {
      const errMsg = (err && err.message) ? String(err.message) : String(err || 'Network error');
      state.reviewPinError = tr('review_pins.err_send_failed', 'Batch steer failed ({error}); pins retained.', 'バッチ介入送信に失敗しました（{error}）。ピンは保持されています。', { error: errMsg });
      showToast(state.reviewPinError, true);
      return { ok: false, error: errMsg };
    } finally {
      state.reviewPinSending = false;
      if (typeof AceLab.renderReviewPinTray === 'function') AceLab.renderReviewPinTray();
    }
  }

  Object.assign(AceLab, {
    MAX_REVIEW_PINS,
    MAX_BATCH_STEER_BYTES,
    addReviewPin,
    removeReviewPin,
    clearReviewPins,
    formatBatchSteerMessage,
    sendBatchSteerPins,
    VALID_TONES,
    MRU_STORAGE_KEY,
    HIDE_FLOW_SESSIONS_KEY,
    INSPECTOR_DOCK_KEY,
    UI_PREFS_STORAGE_KEY,
    PROJECT_FILTER_STORAGE_KEY,
    LAST_CHAT_TARGET_KEY,
    SCROLL_STATE_KEY,
    DEFAULT_AUTO_TITLE_INTERVAL,
    MAX_USER_AUTO_TITLE_INTERVAL,
    SWARM_REVIEW_ROUNDS_UNLIMITED,
    DEFAULT_PLAN_SWARM_REVIEW_ROUNDS,
    DEFAULT_IMPL_SWARM_REVIEW_ROUNDS,
    MAX_SWARM_REVIEW_ROUNDS,
    SWARM_REVIEW_ROUND_PRESETS,
    isValidSwarmReviewRounds,
    coerceSwarmReviewRounds,
    normalizeSwarmReviewRounds,
    formatSwarmReviewRounds,
    formatSwarmReviewRoundsShort,
    resolveSwarmReviewPolicy,
    renderSwarmReviewRoundsControlHTML,
    applySwarmReviewRoundsSegSelection,
    VALID_FEATURE_SLOTS,
    DEFAULT_USER_SETTINGS,
    I18N,
    SESSION_INPUTS_KEY,
    SESSION_INPUT_TOMBSTONES_KEY,
    NEW_DRAFTS_KEY,
    PROMPT_DRAFT_TOMBSTONES_KEY,
    PROBE_COUNTDOWN_MS,
    MAX_WS_BACKOFF_MS,
    state,
    views,
    modals,
    actions,
    registerView,
    registerModal,
    registerActions,
    el: buildEl,
    setHTMLIfChanged,
    esc,
    sanitizeHref,
    delegateEvent,
    safeTone,
    normalizeSHA256,
    blobURL,
    shortHash,
    monogramHTML,
    nextClientID,
    generateUniqueNodeId,
    showToast,
    dismissToast,
    copyTextToClipboard,
    apiFetch,
    readMRU,
    touchMRU,
    orderedProjects,
    projectByID,
    allSessionsFlat,
    isFlowCreatedSession,
    isSessionVisibleInList,
    visibleSessionsFlat,
    flowCreatedSessionCount,
    visibleProjectSessionCount,
    setHideFlowSessions,
    findFlowNode,
    findSessionByID,
    activeSessionObj,
    markDequeuedQueueId,
    isDraftCreating,
    isSessionBusy,
    isSessionUnableToContinue,
    isFlowBlockingFailure,
    activeMode,
    activeUnattended,
    activeModelID,
    activeEngineID,
    activeEffort,
    formatEffortLabel,
    resolveEffortForModel,
    findModelChoice,
    activeHeaderProject,
    normalizeInspector,
    engineSupportsSteer,
    normalizeAvailableModel,
    availableModelChoices,
    cloneAttachments,
    loadSessionInputsFromStorage,
    persistSessionInputsToStorage,
    loadSessionInputTombstonesFromStorage,
    persistSessionInputTombstonesToStorage,
    loadPromptDraftTombstonesFromStorage,
    persistPromptDraftTombstonesToStorage,
    nextSessionInputTimestamp,
    nextPromptDraftTimestamp,
    getSessionComposerInput,
    setSessionComposerInput,
    clearSessionComposerInput,
    hasSessionDraftReply,
    sessionDraftUpdatedAt,
    isSessionPinned,
    hasDraftContent,
    getDefaultDraftSettings,
    hasDraftSessionSettings,
    hasDraftPersistableContent,
    deriveDraftTitle,
    loadNewDraftsFromStorage,
    persistNewDraftsToStorage,
    findNewDraft,
    upsertNewDraft,
    deleteNewDraft,
    cancelPendingPromptDraftSync,
    markDraftConsumed,
    syncActiveComposerToState,
    restoreComposerFromActiveTarget,
    flushPendingDraftSync,
    mergeServerDrafts,
    applyRemoteDraftEvent,
    base64URLToBytes,
    bytesToBase64URL,
    isWebAuthnSupported,
    lowestQuota,
    isPhoneViewport,
    formatElapsed,
    formatDurationSec,
    formatTime,
    cloneSettings,
    normalizeUserSettings,
    normalizeAutoTitleInterval,
    currentThinkingDisplay,
    resolveEffectiveLocale,
    resolveEffectiveTheme,
    t,
    updateComposerPlaceholder,
    applyLanguageToDOM,
    refreshLocalizedViews,
    loadUIPrefsFromStorage,
    saveUIPrefsToStorage,
    applySettingsToDOM,
    loadProjectFilterFromStorage,
    saveProjectFilterToStorage,
    saveLastChatTarget,
    loadLastChatTarget,
    saveChatScrollState,
    getSavedChatScrollState,
    saveViewScrollState,
    restoreViewScrollState,
    applyResolvedSettings,
    patchSettings,
    resetAllSettings,
    playNotificationChime,
    triggerBrowserNotification
  });
})();
