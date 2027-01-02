'use strict';

(() => {
  /** @type {AceLabTypes.AceLabNamespace} */
  const AceLab = (window.AceLab = window.AceLab || /** @type {any} */ ({}));
  const {
    state, el, esc, showToast, apiFetch
  } = AceLab;

  const VALID_SETTINGS_SECTIONS = new Set(['models', 'providers', 'plugins', 'behavior', 'appearance', 'runtime']);
  const VALID_FEATURE_SLOTS = new Set([
    'chat', 'flow_agent', 'architect',
    'review', 'swarm_lens', 'swarm_anchor', 'visual_inspect', 'flow_selector',
    'handoff', 'adjudicator', 'reflect', 'side_session', 'auto_title'
  ]);
  const READONLY_ALLOWED_SLOTS = new Set([
    'review', 'swarm_lens', 'swarm_anchor', 'visual_inspect', 'flow_selector',
    'handoff', 'adjudicator', 'reflect', 'side_session', 'auto_title'
  ]);
  const VISION_REQUIRED_SLOTS = new Set(['visual_inspect']);
  const MAX_FEATURE_FALLBACKS = 2;
  const DEFAULT_AUTO_TITLE_INTERVAL = typeof AceLab.DEFAULT_AUTO_TITLE_INTERVAL === 'number'
    ? AceLab.DEFAULT_AUTO_TITLE_INTERVAL
    : 2;
  const MAX_AUTO_TITLE_INTERVAL = typeof AceLab.MAX_USER_AUTO_TITLE_INTERVAL === 'number'
    ? AceLab.MAX_USER_AUTO_TITLE_INTERVAL
    : 50;
  const SETTINGS_ENUM_FIELDS = new Set([
    'font_scale', 'ui_language', 'agent_language', 'default_mode', 'send_key', 'thinking_display',
    'notify_level', 'notify_detail'
  ]);
  const SETTINGS_BOOL_FIELDS = new Set([
    'code_wrap', 'default_unattended', 'hide_flow_sessions', 'notify_sound', 'review_swarm_enabled'
  ]);
  const SETTINGS_CONCURRENCY_FIELDS = new Set([
    'max_warm_workers', 'light_concurrency', 'heavy_concurrency'
  ]);
  const SETTINGS_RETENTION_META = {
    flow_session_retention_hours: { min: 1, max: 2160, allowZero: false, defaultKey: 'default_flow_session_retention_hours', defaultFallback: 72 },
    flow_node_retention_hours: { min: 1, max: 2160, allowZero: false, defaultKey: 'default_flow_node_retention_hours', defaultFallback: 168 },
    flow_node_auto_dismiss_hours: { min: 1, max: 720, allowZero: false, defaultKey: 'default_flow_node_auto_dismiss_hours', defaultFallback: 24 },
    session_auto_archive_hours: { min: 0, max: 8760, allowZero: true, defaultKey: 'default_session_auto_archive_hours', defaultFallback: 0 },
    archived_session_retention_hours: { min: 0, max: 8760, allowZero: true, defaultKey: 'default_archived_session_retention_hours', defaultFallback: 0 },
    swarm_retention_hours: { min: 1, max: 2160, allowZero: false, defaultKey: 'default_swarm_retention_hours', defaultFallback: 168 },
    swarm_max_retained_runs: { min: 1, max: 500, allowZero: false, defaultKey: 'default_swarm_max_retained_runs', defaultFallback: 10, unitKey: 'settings.retention.unit_runs', unitFallback: 'runs' },
    blob_gc_grace_hours: { min: 1, max: 2160, allowZero: false, defaultKey: 'default_blob_gc_grace_hours', defaultFallback: 336 },
    checkpoint_retention_hours: { min: 1, max: 2160, allowZero: false, defaultKey: 'default_checkpoint_retention_hours', defaultFallback: 168 },
    cache_retention_hours: { min: 1, max: 2160, allowZero: false, defaultKey: 'default_cache_retention_hours', defaultFallback: 168 }
  };

  const FEATURE_SLOT_ORDER = [
    'chat', 'flow_agent', 'architect',
    'review', 'swarm_lens', 'swarm_anchor', 'visual_inspect', 'flow_selector',
    'handoff', 'adjudicator', 'reflect', 'side_session', 'auto_title'
  ];
  const SETTINGS_SECTIONS = [
    { id: 'models', icon: 'cpu', labelKey: 'settings.section.models' },
    { id: 'providers', icon: 'shield', labelKey: 'settings.section.providers' },
    { id: 'plugins', icon: 'layers', labelKey: 'settings.section.plugins' },
    { id: 'behavior', icon: 'sliders', labelKey: 'settings.section.behavior' },
    { id: 'appearance', icon: 'palette', labelKey: 'settings.section.appearance' },
    { id: 'runtime', icon: 'settings', labelKey: 'settings.section.runtime' }
  ];
  const THEME_SWATCHES = [
    { id: 'everforest-dark', colors: ['#232a2e', '#2d363b', '#f0e6ce', '#92d6a4', '#b8d68d'] },
    { id: 'everforest-light', colors: ['#fffbef', '#f2ebd9', '#232a2e', '#186b4b', '#3b6918'] },
    { id: 'catppuccin-mocha', colors: ['#1e1e2e', '#2a2b3d', '#cdd6f4', '#94e2d5', '#d2b0f8'] },
    { id: 'tokyo-night', colors: ['#1a1b26', '#24283b', '#dce4ff', '#73daca', '#7dcfff'] },
    { id: 'gruvbox-dark', colors: ['#1d2021', '#282828', '#fbf1c7', '#9bc88b', '#fabd2f'] },
    { id: 'system', colors: ['#232a2e', '#fffbef', '#92d6a4', '#186b4b', '#f0d592'] }
  ];

  let settingsLoadSeq = 0;
  let pendingSettingsScroll = null;
  let settingsResetTimer = null;
  let settingsIMEComposing = false;
  let settingsPendingFlushTimer = null;
  let settingsGCRunning = false;
  // Deep-link (#settings/<section>) hydration: re-scroll after async settings loads
  // unless the user manually scrolled the pane since the last programmatic scroll.
  let settingsUserScrolled = false;
  let routeSectionScrollApplied = '';

  function formatStorageBytes(rawBytes) {
    const n = Number(rawBytes);
    if (!Number.isFinite(n) || n < 0) return '—';
    if (n === 0) return '0 B';
    const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
    let val = n;
    let idx = 0;
    while (val >= 1024 && idx < units.length - 1) {
      val /= 1024;
      idx++;
    }
    if (idx === 0) return `${Math.round(val)} B`;
    return `${val >= 10 ? val.toFixed(1) : val.toFixed(2)} ${units[idx]}`;
  }

  function normalizeSettingsSection(raw) {
    const s = String(raw || '').trim().toLowerCase();
    if (s === 'system') return 'runtime';
    return VALID_SETTINGS_SECTIONS.has(s) ? s : '';
  }

  function tr(key, enFallback, jaFallback, vars) {
    const loc = typeof AceLab.resolveEffectiveLocale === 'function'
      ? AceLab.resolveEffectiveLocale(state.settings && state.settings.ui_language)
      : 'en';
    const dict = AceLab.I18N && (AceLab.I18N[loc] || AceLab.I18N.en);
    if (dict && Object.prototype.hasOwnProperty.call(dict, key) && typeof AceLab.t === 'function') {
      return AceLab.t(key, vars);
    }
    if (typeof AceLab.t === 'function') {
      const translated = AceLab.t(key, vars);
      if (translated && translated !== key) return translated;
    }
    const base = (loc === 'ja' && jaFallback) ? jaFallback : (enFallback || (typeof AceLab.t === 'function' ? AceLab.t(key, vars) : key));
    if (vars && typeof vars === 'object') {
      return String(base).replace(/\{([a-zA-Z0-9_.-]+)\}/g, (match, name) =>
        (Object.prototype.hasOwnProperty.call(vars, name) && vars[name] !== undefined && vars[name] !== null)
          ? String(vars[name])
          : match
      );
    }
    return String(base);
  }

  function prefersReducedMotion() {
    if (typeof window === 'undefined' || !window || typeof window.matchMedia !== 'function') {
      return false;
    }
    const mql = window.matchMedia('(prefers-reduced-motion: reduce)');
    return Boolean(mql && mql.matches);
  }

  function ico(name, size) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size) : '';
  }

  function renderGlobalSwarmRoundsControl(field, label) {
    if (typeof AceLab.renderSwarmReviewRoundsControlHTML !== 'function') return '';
    const s = state.settings || {};
    const fallback = field === 'plan_swarm_review_rounds' ? 1 : 2;
    const val = typeof s[field] === 'number' ? s[field] : fallback;
    return AceLab.renderSwarmReviewRoundsControlHTML({
      id: `settings-${field}`,
      ariaLabel: label,
      value: val,
      scope: 'global',
      kind: field === 'plan_swarm_review_rounds' ? 'plan' : 'impl',
      field,
      action: 'settings-set-swarm-rounds',
      attrs: { 'data-settings-swarm-field': field },
      customInputId: `settings-${field}-custom`,
      customAttrs: { 'data-settings-swarm-custom': field }
    });
  }

  function renderGlobalSwarmRoundsRow(field, labelKey, enLabel, jaLabel, descKey, enDesc, jaDesc) {
    const label = tr(labelKey, enLabel, jaLabel);
    const desc = tr(descKey, enDesc, jaDesc);
    return `<div class="setting-row" data-swarm-review-row="${field}">
      <div class="setting-meta">
        <div class="setting-title">${esc(label)}</div>
        <div class="setting-desc">${esc(desc)}</div>
      </div>
      <div class="setting-ctrl">${renderGlobalSwarmRoundsControl(field, label)}</div>
    </div>`;
  }

  function dispatchSettingsPatch(partialPatch) {
    state.lastSettingsOp = { kind: 'patch', patch: partialPatch };
    const fn = typeof AceLab.dispatchSettingsPatch === 'function'
      ? AceLab.dispatchSettingsPatch
      : (typeof AceLab.patchSettings === 'function' ? AceLab.patchSettings : null);
    if (fn) return fn(partialPatch);
    return Promise.resolve(null);
  }

  function syncViewHash(v, sec) {
    if (typeof AceLab.syncViewHash === 'function') AceLab.syncViewHash(v, sec);
  }

  function switchView(v, opts) {
    if (typeof AceLab.switchView === 'function') AceLab.switchView(v, opts);
  }

  function selectSettingsSection(rawSection, opts) {
    const sec = normalizeSettingsSection(rawSection);
    if (!VALID_SETTINGS_SECTIONS.has(sec)) return false;
    const o = (opts && typeof opts === 'object') ? opts : {};
    state.settingsSection = sec;
    state.routeSettingsSection = sec;
    settingsUserScrolled = false;
    routeSectionScrollApplied = '';
    if (typeof AceLab.renderSettingsView === 'function') AceLab.renderSettingsView();
    if (typeof AceLab.syncRoute === 'function') {
      const replace = Boolean(o.fromPopState);
      AceLab.syncRoute({ view: 'settings', section: sec, push: !replace, replace: replace });
    } else if (!o.fromPopState) {
      syncViewHash('settings', sec);
    }
    if (typeof AceLab.scrollToSettingsSection === 'function') AceLab.scrollToSettingsSection(sec);
    return true;
  }

  function defaultRetentionValue(field) {
    const meta = SETTINGS_RETENTION_META[field];
    if (!meta) return 0;
    const sys = (state.settingsPayload && state.settingsPayload.system_info) || null;
    if (sys && typeof sys[meta.defaultKey] === 'number' && Number.isFinite(sys[meta.defaultKey])) {
      const defNum = Math.trunc(sys[meta.defaultKey]);
      if (meta.allowZero ? defNum >= 0 : defNum > 0) return defNum;
    }
    return meta.defaultFallback;
  }

  function currentRetentionEffective(field) {
    const meta = SETTINGS_RETENTION_META[field];
    if (!meta) return 0;
    const s = state.settings || {};
    const raw = Number(s[field] || 0);
    if (Number.isInteger(raw) && raw > 0) return raw;
    return defaultRetentionValue(field);
  }

  function disarmSettingsReset() {
    if (settingsResetTimer) {
      clearTimeout(settingsResetTimer);
      settingsResetTimer = null;
    }
    if (state.settingsResetArmedUntil > 0) {
      state.settingsResetArmedUntil = 0;
      if (state.view === 'settings') {
        renderSettingsView();
      }
    }
  }

  function isNodeInSettingsHost(node) {
    if (!node) return false;
    const host = el('settings-host');
    if (host && typeof host.contains === 'function' && host.contains(node)) return true;
    if (typeof node.closest === 'function' && node.closest('#settings-host')) return true;
    return false;
  }

  function resolveAutoTitleIntervalValue(raw) {
    if (typeof AceLab.normalizeAutoTitleInterval === 'function') {
      return AceLab.normalizeAutoTitleInterval(raw);
    }
    if (typeof raw !== 'number' || !Number.isInteger(raw) || raw < 0 || raw > MAX_AUTO_TITLE_INTERVAL) {
      return DEFAULT_AUTO_TITLE_INTERVAL;
    }
    return raw;
  }

  /**
   * Return whether an editable settings control currently holds user focus.
   * @returns {boolean}
   */
  function hasActiveSettingsEditor() {
    if (typeof document === 'undefined' || !document || !document.activeElement) return false;
    /** @type {HTMLInputElement} */
    const active = /** @type {any} */ (document.activeElement);
    const tag = String(active.tagName || '').toUpperCase();
    if (tag !== 'INPUT' && tag !== 'TEXTAREA') return false;
    if (!isNodeInSettingsHost(active)) return false;
    if (settingsIMEComposing) return true;
    if (readSettingsFocusAttr(active, 'data-settings-cred-input', 'settingsCredInput')) return true;
    const retentionField = readSettingsFocusAttr(active, 'data-settings-retention-field', 'settingsRetentionField');
    const learningField = readSettingsFocusAttr(active, 'data-settings-learning-field', 'settingsLearningField');
    const behaviorField = readSettingsFocusAttr(active, 'data-settings-behavior-field', 'settingsBehaviorField');
    if (retentionField || learningField || behaviorField) {
      const committedVal = readSettingsFocusAttr(active, 'data-committed-value', 'committedValue');
      return committedVal === '' || String(active.value ?? '') !== committedVal;
    }
    return true;
  }

  function flushPendingSettingsRender() {
    if (!state.settingsPendingRender || state.view !== 'settings') return false;
    if (hasActiveSettingsEditor()) return false;
    state.settingsPendingRender = false;
    if (typeof AceLab.loadSettings === 'function') {
      Promise.resolve(AceLab.loadSettings()).catch(() => {
        if (state.view === 'settings') renderSettingsView();
      });
    } else {
      renderSettingsView();
    }
    return true;
  }

  function schedulePendingSettingsFlush(leavingTarget) {
    if (!state.settingsPendingRender && !settingsIMEComposing) return;
    if (settingsPendingFlushTimer !== null) {
      clearTimeout(settingsPendingFlushTimer);
      settingsPendingFlushTimer = null;
    }
    settingsPendingFlushTimer = setTimeout(() => {
      settingsPendingFlushTimer = null;
      if (
        settingsIMEComposing &&
        (typeof document === 'undefined' || !document || !document.activeElement || (leavingTarget && document.activeElement !== leavingTarget))
      ) {
        settingsIMEComposing = false;
      }
      flushPendingSettingsRender();
    }, 0);
  }

  /* ===== Borderless Operate Settings View (#view-settings) ===== */
  function browserNotificationPermission() {
    try {
      const NotifCtor = (typeof Notification !== 'undefined' && Notification) ||
        (typeof window !== 'undefined' && window && window.Notification);
      if (typeof NotifCtor !== 'function') return 'unavailable';
      const perm = String(NotifCtor.permission || 'default');
      if (perm === 'granted' || perm === 'denied' || perm === 'default') return perm;
      return 'default';
    } catch (err) {
      return 'unavailable';
    }
  }

  function settingsAvailableModels() {
    const isReadOnly = (m) => typeof AceLab.isReadOnlyModelChoice === 'function' && AceLab.isReadOnlyModelChoice(m);
    const rawList = state.settingsPayload && Array.isArray(state.settingsPayload.available_models) && state.settingsPayload.available_models.length > 0
      ? state.settingsPayload.available_models
      : (Array.isArray(state.availableModels) && state.availableModels.length > 0 ? state.availableModels : null);
    if (rawList && typeof AceLab.normalizeAvailableModel === 'function') {
      const seen = new Set();
      const out = [];
      for (const item of rawList) {
        if (isReadOnly(item)) continue;
        const norm = AceLab.normalizeAvailableModel(item);
        if (!norm || seen.has(norm.key) || isReadOnly(norm)) continue;
        seen.add(norm.key);
        out.push(norm);
      }
      return out;
    }
    const fallback = typeof AceLab.availableModelChoices === 'function' ? AceLab.availableModelChoices() : [];
    return fallback.filter((m) => !isReadOnly(m));
  }

  function normalizeReadOnlyChoice(item) {
    if (!item || typeof item !== 'object') return null;
    if (typeof AceLab.normalizeAvailableModel !== 'function') return null;
    const norm = AceLab.normalizeAvailableModel(item);
    if (!norm) return null;
    return Object.assign({}, norm, { read_only: Boolean(item.read_only) });
  }

  function reviewCatalogChoices() {
    const raw = state.settingsPayload && Array.isArray(state.settingsPayload.review_available_models)
      ? state.settingsPayload.review_available_models
      : null;
    if (!raw || raw.length === 0) return [];
    const seen = new Set();
    const out = [];
    for (const item of raw) {
      const norm = normalizeReadOnlyChoice(item);
      if (!norm || seen.has(norm.key)) continue;
      seen.add(norm.key);
      out.push(norm);
    }
    return out;
  }

  function settingsAvailableModelsForSlot(slotName) {
    const slot = String(slotName || '').trim();
    let list;
    if (READONLY_ALLOWED_SLOTS.has(slot)) {
      const reviewChoices = reviewCatalogChoices();
      list = reviewChoices.length > 0 ? reviewChoices : settingsAvailableModels();
    } else {
      list = settingsAvailableModels();
    }
    if (VISION_REQUIRED_SLOTS.has(slot)) {
      return list.filter((m) => Boolean(m && m.vision));
    }
    return list;
  }

  function pickModelChoice(choices, mId, eId) {
    if (!Array.isArray(choices) || choices.length === 0) return null;
    if (eId) {
      const exact = choices.find((c) => c && c.model_id === mId && c.engine_id === eId);
      if (exact) return exact;
    }
    return choices.find((c) => c && c.model_id === mId) || null;
  }

  function findSettingsModelChoice(modelId, engineId, slotName) {
    const mId = String(modelId || '').trim();
    const eId = String(engineId || '').trim();
    if (!mId) return null;
    const slotHit = pickModelChoice(settingsAvailableModelsForSlot(slotName), mId, eId);
    if (slotHit) return slotHit;
    const defaultHit = pickModelChoice(settingsAvailableModels(), mId, eId);
    if (defaultHit) return defaultHit;
    return pickModelChoice(reviewCatalogChoices(), mId, eId);
  }

  async function loadSettings() {
    const seq = ++settingsLoadSeq;
    const data = await apiFetch('/api/v1/settings');
    if (seq !== settingsLoadSeq) return data;
    const incomingRev = (data && typeof data.revision === 'number' && Number.isFinite(data.revision))
      ? data.revision
      : null;
    const isStale = incomingRev !== null &&
      typeof state.settingsRevision === 'number' &&
      incomingRev < state.settingsRevision;
    if (!isStale && data && typeof data === 'object') {
      state.settingsPayload = data;
      if (Array.isArray(data.quota_buckets)) {
        state.quotaBuckets = data.quota_buckets;
      }
      if (Array.isArray(data.available_models) && data.available_models.length > 0) {
        state.availableModels = data.available_models;
      }
      if (data.settings && typeof AceLab.applyResolvedSettings === 'function') {
        AceLab.applyResolvedSettings(
          data.settings,
          Number(data.revision || 0),
          data.default_chat_model || null,
          { fromServer: true }
        );
      }
      if (
        data.system_info &&
        typeof data.system_info.effective_max_warm_workers === 'number' &&
        data.system_info.effective_max_warm_workers > 0
      ) {
        const effWarm = data.system_info.effective_max_warm_workers;
        const prevMax = state.workersSummary ? Number(state.workersSummary.max_warm || 0) : 0;
        if (effWarm !== prevMax) {
          state.workersSummary = Object.assign(
            {},
            state.workersSummary || { warm: 0, max_warm: 0, running: 0 },
            { max_warm: effWarm }
          );
          if (typeof AceLab.renderTopStatus === 'function') {
            AceLab.renderTopStatus();
          }
        }
      }
    }
    if (hasActiveSettingsEditor()) {
      state.settingsPendingRender = true;
    } else {
      renderSettingsView();
      maybeScrollToRouteSettingsSection();
    }
    loadPasskeys().catch(() => {});
    return data;
  }

  function maybeScrollToRouteSettingsSection() {
    if (state.view !== 'settings' || settingsUserScrolled) return false;
    const sec = normalizeSettingsSection(state.routeSettingsSection);
    if (!sec || !VALID_SETTINGS_SECTIONS.has(sec)) return false;
    if (routeSectionScrollApplied === sec) return false;
    if (typeof AceLab.scrollToSettingsSection !== 'function') return false;
    if (!computeSettingsSectionTarget(sec)) return false;
    AceLab.scrollToSettingsSection(sec);
    return true;
  }

  async function loadPasskeys() {
    const resp = await apiFetch('/api/v1/auth/passkeys');
    if (resp && Array.isArray(resp.passkeys)) {
      state.passkeys = resp.passkeys;
      state.passkeyAvailable = resp.passkeys.length > 0;
      if (state.view === 'settings' && !hasActiveSettingsEditor()) {
        renderSettingsView();
      }
    }
    return state.passkeys || [];
  }

  function computeSettingsSectionTarget(sec) {
    const normSec = normalizeSettingsSection(sec) || String(sec || '').trim();
    const host = el('settings-host');
    const pane = host && typeof host.querySelector === 'function' ? host.querySelector('.settings-pane') : null;
    const target = el(`settings-sec-${normSec}`) ||
      (pane && typeof pane.querySelector === 'function' ? pane.querySelector(`#settings-sec-${normSec}`) : null);
    if (!pane || !target) return null;
    const head = typeof pane.querySelector === 'function' ? pane.querySelector('.settings-head') : null;
    const headH = head ? (head.offsetHeight || 0) : 0;
    const paneOffset = target.offsetParent !== pane ? (pane.offsetTop || 0) : 0;
    const nextTop = Math.max(0, (target.offsetTop || 0) - paneOffset - headH - 12);
    return { pane, target, nextTop };
  }

  function attachSettingsScrollGuard(pane) {
    if (!pane || pane._aceScrollGuard || typeof pane.addEventListener !== 'function') return;
    pane._aceScrollGuard = true;
    const clearPending = () => {
      pendingSettingsScroll = null;
      settingsUserScrolled = true;
      routeSectionScrollApplied = '';
    };
    pane.addEventListener('wheel', clearPending, { passive: true });
    pane.addEventListener('pointerdown', clearPending, { passive: true });
    pane.addEventListener('touchstart', clearPending, { passive: true });
  }

  function scrollToSettingsSection(sec) {
    const normSec = normalizeSettingsSection(sec) || String(sec || '').trim();
    const info = computeSettingsSectionTarget(normSec);
    if (!info) return;
    const { pane, nextTop } = info;
    attachSettingsScrollGuard(pane);
    pendingSettingsScroll = { section: normSec, until: Date.now() + 700 };
    settingsUserScrolled = false;
    routeSectionScrollApplied = normSec;
    const reduceMotion = prefersReducedMotion();
    if (typeof pane.scrollTo === 'function') {
      pane.scrollTo({ top: nextTop, behavior: reduceMotion ? 'auto' : 'smooth' });
    } else {
      pane.scrollTop = nextTop;
    }
  }

  function readSettingsFocusAttr(node, attr, dsKey) {
    if (!node) return '';
    if (typeof node.getAttribute === 'function') {
      const val = node.getAttribute(attr);
      if (val !== null && val !== undefined && val !== '') return String(val);
    }
    if (dsKey && node.dataset && node.dataset[dsKey] !== undefined && node.dataset[dsKey] !== '') {
      return String(node.dataset[dsKey]);
    }
    return '';
  }

  function cssAttrEscape(val) {
    return String(val || '').replace(/\\/g, '\\\\').replace(/"/g, '\\"');
  }

  /**
   * Capture focused settings control metadata so focus/selection survives re-render.
   * @param {HTMLElement | null} host
   * @returns {Record<string, any> | null}
   */
  function captureSettingsFocus(host) {
    if (!host || typeof document === 'undefined' || !document || !document.activeElement) return null;
    /** @type {HTMLInputElement} */
    const active = /** @type {any} */ (document.activeElement);
    if (active === host) return null;
    if (typeof host.contains !== 'function' || !host.contains(active)) return null;
    const retentionField = readSettingsFocusAttr(active, 'data-settings-retention-field', 'settingsRetentionField');
    const learningField = readSettingsFocusAttr(active, 'data-settings-learning-field', 'settingsLearningField');
    const behaviorField = readSettingsFocusAttr(active, 'data-settings-behavior-field', 'settingsBehaviorField');
    const credEngine = readSettingsFocusAttr(active, 'data-settings-cred-input', 'settingsCredInput');
    const spec = {
      id: active.id ? String(active.id) : '',
      action: readSettingsFocusAttr(active, 'data-action', 'action'),
      field: readSettingsFocusAttr(active, 'data-field', 'field'),
      val: readSettingsFocusAttr(active, 'data-val', 'val'),
      slot: readSettingsFocusAttr(active, 'data-slot', 'slot'),
      fallbackIndex: readSettingsFocusAttr(active, 'data-fallback-index', 'fallbackIndex'),
      theme: readSettingsFocusAttr(active, 'data-theme', 'theme'),
      section: readSettingsFocusAttr(active, 'data-section', 'section'),
      dir: readSettingsFocusAttr(active, 'data-dir', 'dir')
    };
    if (retentionField || learningField || behaviorField) {
      if (retentionField) spec.retentionField = retentionField;
      if (learningField) spec.learningField = learningField;
      if (behaviorField) spec.behaviorField = behaviorField;
      const curVal = String(active.value ?? '');
      const committedVal = readSettingsFocusAttr(active, 'data-committed-value', 'committedValue');
      if (committedVal !== '' && curVal !== committedVal) {
        spec.retentionValue = curVal;
        if (typeof active.selectionStart === 'number' && Number.isFinite(active.selectionStart)) {
          spec.selectionStart = active.selectionStart;
        }
        if (typeof active.selectionEnd === 'number' && Number.isFinite(active.selectionEnd)) {
          spec.selectionEnd = active.selectionEnd;
        }
      }
    }
    if (credEngine) {
      spec.credEngine = credEngine;
      const draftVal = state.credentialDrafts && state.credentialDrafts[credEngine];
      spec.credValue = typeof draftVal === 'string' ? draftVal : String(active.value ?? '');
      if (typeof active.selectionStart === 'number' && Number.isFinite(active.selectionStart)) {
        spec.selectionStart = active.selectionStart;
      }
      if (typeof active.selectionEnd === 'number' && Number.isFinite(active.selectionEnd)) {
        spec.selectionEnd = active.selectionEnd;
      }
    }
    if (!spec.id && !spec.action && !spec.retentionField && !spec.learningField && !spec.behaviorField && !spec.credEngine) return null;
    return spec;
  }

  function restoreSettingsFocus(host, spec) {
    if (!host || !spec || typeof host.querySelector !== 'function') return;
    let nextFocus = null;
    if (spec.id) {
      nextFocus = host.querySelector(`[id="${cssAttrEscape(spec.id)}"]`);
      if (!nextFocus) {
        const byId = el(spec.id);
        if (byId && (typeof host.contains !== 'function' || host.contains(byId))) {
          nextFocus = byId;
        }
      }
    }
    if (!nextFocus && spec.retentionField) {
      nextFocus = host.querySelector(`[data-settings-retention-field="${cssAttrEscape(spec.retentionField)}"]`);
    }
    if (!nextFocus && spec.learningField) {
      nextFocus = host.querySelector(`[data-settings-learning-field="${cssAttrEscape(spec.learningField)}"]`);
    }
    if (!nextFocus && spec.behaviorField) {
      nextFocus = host.querySelector(`[data-settings-behavior-field="${cssAttrEscape(spec.behaviorField)}"]`);
    }
    if (!nextFocus && spec.credEngine) {
      nextFocus = host.querySelector(`[data-settings-cred-input="${cssAttrEscape(spec.credEngine)}"]`);
    }
    if (!nextFocus && spec.action) {
      let sel = `[data-action="${cssAttrEscape(spec.action)}"]`;
      for (const k of ['field', 'val', 'slot', 'theme', 'section', 'dir']) {
        if (spec[k]) {
          sel += `[data-${k}="${cssAttrEscape(spec[k])}"]`;
        }
      }
      if (spec.fallbackIndex) {
        sel += `[data-fallback-index="${cssAttrEscape(spec.fallbackIndex)}"]`;
      }
      nextFocus = host.querySelector(sel);
    }
    if (nextFocus) {
      const nextRetentionField = readSettingsFocusAttr(nextFocus, 'data-settings-retention-field', 'settingsRetentionField');
      const nextLearningField = readSettingsFocusAttr(nextFocus, 'data-settings-learning-field', 'settingsLearningField');
      const nextBehaviorField = readSettingsFocusAttr(nextFocus, 'data-settings-behavior-field', 'settingsBehaviorField');
      const nextCredEngine = readSettingsFocusAttr(nextFocus, 'data-settings-cred-input', 'settingsCredInput');
      const matchesNumericField = Boolean(
        (nextRetentionField && (!spec.retentionField || nextRetentionField === spec.retentionField)) ||
        (nextLearningField && (!spec.learningField || nextLearningField === spec.learningField)) ||
        (nextBehaviorField && (!spec.behaviorField || nextBehaviorField === spec.behaviorField))
      );
      if (
        spec.retentionValue !== undefined &&
        String(nextFocus.tagName || '').toUpperCase() === 'INPUT' &&
        matchesNumericField
      ) {
        nextFocus.value = spec.retentionValue;
      }
      if (
        nextCredEngine &&
        (!spec.credEngine || nextCredEngine === spec.credEngine) &&
        String(nextFocus.tagName || '').toUpperCase() === 'INPUT'
      ) {
        const draftVal = state.credentialDrafts && state.credentialDrafts[nextCredEngine];
        const desired = typeof draftVal === 'string' ? draftVal : (spec.credValue !== undefined ? spec.credValue : null);
        if (desired !== null && String(nextFocus.value ?? '') !== desired) {
          nextFocus.value = desired;
        }
      }
      if (typeof nextFocus.focus === 'function') {
        try {
          nextFocus.focus({ preventScroll: true });
        } catch (_) {
          nextFocus.focus();
        }
      }
      if (
        (spec.retentionValue !== undefined || spec.credEngine !== undefined) &&
        typeof nextFocus.setSelectionRange === 'function' &&
        typeof spec.selectionStart === 'number' &&
        typeof spec.selectionEnd === 'number'
      ) {
        try {
          nextFocus.setSelectionRange(spec.selectionStart, spec.selectionEnd);
        } catch (_) {
          // Ignore InvalidStateError on input[type="number"] in browsers that reject setSelectionRange.
        }
      }
    }
  }

  function syncCredentialInputValues(host) {
    if (!host) return;
    const ids = new Set();
    const creds = state.settingsPayload && Array.isArray(state.settingsPayload.engine_credentials)
      ? state.settingsPayload.engine_credentials
      : [];
    for (const c of creds) {
      const eid = c && typeof c === 'object' ? String(c.engine_id || '').trim() : '';
      if (eid) ids.add(eid);
    }
    const drafts = state.credentialDrafts && typeof state.credentialDrafts === 'object'
      ? state.credentialDrafts
      : null;
    if (drafts) {
      for (const rawId of Object.keys(drafts)) {
        const eid = String(rawId || '').trim();
        if (eid) ids.add(eid);
      }
    }
    for (const eid of ids) {
      let inp = null;
      if (typeof host.querySelector === 'function') {
        inp = host.querySelector(`[data-settings-cred-input="${cssAttrEscape(eid)}"]`);
      }
      if (!inp) {
        const byId = el(`settings-cred-input-${eid}`);
        if (byId && (typeof host.contains !== 'function' || host.contains(byId))) {
          inp = byId;
        }
      }
      if (inp && (!inp.tagName || String(inp.tagName).toUpperCase() === 'INPUT')) {
        inp.value = (drafts && typeof drafts[eid] === 'string') ? drafts[eid] : '';
      }
    }
  }

  function renderConcurrencyRow(field, title, desc, rawOverride, defaultVal, minVal, maxVal) {
    const rawNum = Number(rawOverride);
    const rawVal = Number.isFinite(rawNum) && rawNum > 0 ? Math.trunc(rawNum) : 0;
    const defNum = Number(defaultVal);
    const defVal = Number.isFinite(defNum) && defNum > 0 ? Math.trunc(defNum) : minVal;
    const eff = rawVal > 0 ? rawVal : defVal;
    const overridden = rawVal > 0;
    const defaultHint = tr('settings.concurrency.default_hint', 'Default: {val}', '既定: {val}', { val: defVal });
    const provenanceText = overridden
      ? `${tr('settings.concurrency.overridden', 'Overridden', '上書き中')} · ${defaultHint}`
      : defaultHint;
    const decLabel = `${tr('settings.concurrency.decrease', 'Decrease', '減らす')} ${title}`;
    const incLabel = `${tr('settings.concurrency.increase', 'Increase', '増やす')} ${title}`;
    const resetBtnHTML = overridden
      ? `<button type="button" class="btn ghost sm" data-action="settings-reset-concurrency" data-field="${esc(field)}" title="${esc(tr('settings.slot.reset_slot', 'Reset to default', '既定に戻す'))}">${esc(tr('settings.slot.reset_short', 'Reset', 'リセット'))}</button>`
      : '';
    return `<div class="setting-row" data-concurrency-row="${esc(field)}">
      <div class="setting-meta">
        <div class="setting-title">${esc(title)}</div>
        <div class="setting-desc">${esc(desc)}</div>
        <div class="setting-provenance">${esc(provenanceText)}</div>
      </div>
      <div class="setting-ctrl">
        <div class="num-stepper" role="group" aria-label="${esc(title)}">
          <button type="button" class="num-stepper-btn" data-action="settings-step-concurrency" data-field="${esc(field)}" data-dir="-1" data-min="${minVal}" data-max="${maxVal}" data-eff="${eff}" aria-label="${esc(decLabel)}"${eff <= minVal ? ' disabled' : ''}>−</button>
          <span class="num-stepper-val tabular">${eff}</span>
          <button type="button" class="num-stepper-btn" data-action="settings-step-concurrency" data-field="${esc(field)}" data-dir="1" data-min="${minVal}" data-max="${maxVal}" data-eff="${eff}" aria-label="${esc(incLabel)}"${eff >= maxVal ? ' disabled' : ''}>+</button>
        </div>
        ${resetBtnHTML}
      </div>
    </div>`;
  }

  function formatRetentionDuration(hours) {
    const h = Math.trunc(Number(hours) || 0);
    if (h <= 0) {
      return tr('settings.retention.off', 'Off', 'オフ');
    }
    if (h < 24) {
      return tr('settings.retention.duration_hours', '{h}h', '{h}時間', { h });
    }
    const d = Math.floor(h / 24);
    const rem = h % 24;
    if (rem === 0) {
      return tr('settings.retention.duration_days', '{h}h ({d}d)', '{h}時間 ({d}日)', { h, d });
    }
    return tr('settings.retention.duration_days_hours', '{h}h ({d}d {rem}h)', '{h}時間 ({d}日{rem}時間)', { h, d, rem });
  }

  function retentionUnitLabel(field, unitOverride) {
    if (typeof unitOverride === 'string' && unitOverride.trim() !== '') {
      return unitOverride.trim();
    }
    const meta = SETTINGS_RETENTION_META[field];
    if (meta && meta.unitKey) {
      const jaFallback = meta.unitJaFallback || (meta.unitKey === 'settings.retention.unit_runs' ? '件' : meta.unitFallback);
      return tr(meta.unitKey, meta.unitFallback || '', jaFallback);
    }
    return tr('settings.retention.unit_hours', 'h', '時間');
  }

  function formatRetentionValue(field, val, unitOverride) {
    const meta = SETTINGS_RETENTION_META[field];
    const hasCustomUnit = (typeof unitOverride === 'string' && unitOverride.trim() !== '') || Boolean(meta && meta.unitKey);
    if (hasCustomUnit) {
      const n = Math.trunc(Number(val) || 0);
      if (n <= 0) {
        return tr('settings.retention.off', 'Off', 'オフ');
      }
      const unit = retentionUnitLabel(field, unitOverride);
      return tr('settings.retention.count_value', '{n} {unit}', '{n}{unit}', { n, unit });
    }
    return formatRetentionDuration(val);
  }

  function renderRetentionRow(field, title, desc, rawOverride, defaultVal, minVal, maxVal, allowZero, unitOverride) {
    const rawNum = Number(rawOverride);
    const rawVal = Number.isFinite(rawNum) && rawNum > 0 ? Math.trunc(rawNum) : 0;
    const defNum = Number(defaultVal);
    const defVal = Number.isFinite(defNum) && (allowZero ? defNum >= 0 : defNum > 0)
      ? Math.trunc(defNum)
      : (allowZero ? 0 : minVal);
    const eff = rawVal > 0 ? rawVal : defVal;
    const overridden = rawVal > 0;
    const defaultHint = tr('settings.retention.default_hint', 'Default: {val}', '既定: {val}', {
      val: formatRetentionValue(field, defVal, unitOverride)
    });
    const provenanceText = overridden
      ? `${tr('settings.retention.overridden', 'Overridden', '上書き中')}: ${formatRetentionValue(field, eff, unitOverride)} · ${defaultHint}`
      : defaultHint;
    const unitLabel = retentionUnitLabel(field, unitOverride);
    const resetBtnHTML = overridden
      ? `<button type="button" class="btn ghost sm" data-action="settings-reset-retention" data-field="${esc(field)}" title="${esc(tr('settings.slot.reset_slot', 'Reset to default', '既定に戻す'))}">${esc(tr('settings.slot.reset_short', 'Reset', 'リセット'))}</button>`
      : '';
    return `<div class="setting-row" data-retention-row="${esc(field)}">
      <div class="setting-meta">
        <div class="setting-title">${esc(title)}</div>
        <div class="setting-desc">${esc(desc)}</div>
        <div class="setting-provenance">${esc(provenanceText)}</div>
      </div>
      <div class="setting-ctrl settings-retention-ctrl">
        <input type="number" id="settings-retention-${esc(field)}" class="field-input tabular settings-hours-input" min="${minVal}" max="${maxVal}" step="1" inputmode="numeric" data-settings-retention-field="${esc(field)}" data-min="${minVal}" data-max="${maxVal}" data-allow-zero="${allowZero ? '1' : '0'}" data-committed-value="${eff}" value="${eff}" aria-label="${esc(title)}" />
        <span class="settings-unit">${esc(unitLabel)}</span>
        ${resetBtnHTML}
      </div>
    </div>`;
  }

  function renderSettingsLearningGroup(s) {
    const autoAdj = typeof s.auto_adjudicate === 'boolean' ? s.auto_adjudicate : true;
    const fullAutoConsolidate = Boolean(s.full_auto_consolidate);
    const fullAutoOn = autoAdj && fullAutoConsolidate;
    const autoMacro = typeof s.auto_macro_synthesis === 'boolean' ? s.auto_macro_synthesis : true;
    const rawPrune = Number(s.prune_idle_epochs || 0);
    const pruneVal = Number.isInteger(rawPrune) && (rawPrune === 0 || (rawPrune >= 10 && rawPrune <= 1000)) ? rawPrune : 0;
    const pruneOverridden = pruneVal > 0;
    const pruneTitle = tr('settings.learning.prune_idle_epochs.label', 'Idle epoch prune threshold', 'アイドル知識の整理しきい値 (エポック)');
    const pruneDesc = tr('settings.learning.prune_idle_epochs.desc', 'Archive unused unpinned knowledge after this many idle epochs (0 inherits daemon default; 10–1000).', '未使用かつ未固定のナレッジを自動アーカイブするまでのアイドルエポック数（0 でデーモン既定値を継承、10〜1000）。');
    const pruneProvenance = pruneOverridden
      ? tr('settings.learning.prune_idle_epochs.overridden', 'Overridden: {val} epochs · 0 = inherit daemon default', '上書き中: {val} エポック · 0 = デーモン既定値を継承', { val: pruneVal })
      : tr('settings.learning.prune_idle_epochs.inherit', 'Daemon default (inherit)', 'デーモン既定値を継承');
    const decLabel = `${tr('settings.concurrency.decrease', 'Decrease', '減らす')} ${pruneTitle}`;
    const incLabel = `${tr('settings.concurrency.increase', 'Increase', '増やす')} ${pruneTitle}`;
    const unitLabel = tr('settings.learning.prune_idle_epochs.unit', 'epochs', 'エポック');
    const resetPruneBtnHTML = pruneOverridden
      ? `<button type="button" class="btn ghost sm" data-action="settings-reset-prune-epochs" title="${esc(tr('settings.slot.reset_slot', 'Reset to default', '既定に戻す'))}">${esc(tr('settings.slot.reset_short', 'Reset', 'リセット'))}</button>`
      : '';

    return `<div class="setting-desc">${esc(tr('settings.learning.group_title', 'Knowledge & Autonomous Learning', 'ナレッジと自律学習'))}</div>
      <div class="settings-group" id="settings-learning-group" data-settings-group="learning">
        <div class="setting-row" data-learning-row="auto_adjudicate">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.learning.auto_adjudicate.label', 'Auto-adjudicate proposals', '提案の自動審査・適用'))}</div>
            <div class="setting-desc">${esc(tr('settings.learning.auto_adjudicate.desc', 'Let the reviewer critic automatically approve or reject pending knowledge proposals during consolidation.', '統合処理中にレビュー批評モデルが未審査のナレッジ提案を自動で承認・却下できるようにします。'))}</div>
          </div>
          <div class="setting-ctrl">
            <button type="button" class="switch-btn${autoAdj ? ' is-on' : ''}" role="switch" aria-checked="${autoAdj ? 'true' : 'false'}" aria-label="${esc(tr('settings.learning.auto_adjudicate.label', 'Auto-adjudicate proposals', '提案の自動審査・適用'))}" data-action="settings-toggle-learning" data-field="auto_adjudicate"><span class="switch-thumb"></span></button>
          </div>
        </div>
        <div class="setting-row" data-learning-row="full_auto_consolidate">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.learning.full_auto_consolidate.label', 'Full autonomous consolidation (no manual review)', '完全自律統合（手動確認なし）'))}</div>
            <div class="setting-desc">${esc(tr('settings.learning.full_auto_consolidate.desc', 'Let the agent adjudicate and apply or reject all knowledge proposals without deferring to manual confirmation (hard safety lints still enforced).', 'ナレッジ提案を人の手動確認に回さず、エージェント側で承認・統合または却下まで完結します（シークレット検査などの安全ガードは維持）。'))}</div>
          </div>
          <div class="setting-ctrl">
            <button type="button" class="switch-btn${fullAutoOn ? ' is-on' : ''}" role="switch" aria-checked="${fullAutoOn ? 'true' : 'false'}" aria-label="${esc(tr('settings.learning.full_auto_consolidate.label', 'Full autonomous consolidation (no manual review)', '完全自律統合（手動確認なし）'))}" data-action="settings-toggle-learning" data-field="full_auto_consolidate"><span class="switch-thumb"></span></button>
          </div>
        </div>
        <div class="setting-row" data-learning-row="auto_macro_synthesis">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.learning.auto_macro_synthesis.label', 'Auto-synthesize tool macros', 'ツールマクロの自動合成'))}</div>
            <div class="setting-desc">${esc(tr('settings.learning.auto_macro_synthesis.desc', 'Automatically mine recurring command sequences into reusable auto-* tool macros during consolidation.', '統合処理中に繰り返し実行されるコマンド列を抽出し、再利用可能な auto-* マクロを自動合成します。'))}</div>
          </div>
          <div class="setting-ctrl">
            <button type="button" class="switch-btn${autoMacro ? ' is-on' : ''}" role="switch" aria-checked="${autoMacro ? 'true' : 'false'}" aria-label="${esc(tr('settings.learning.auto_macro_synthesis.label', 'Auto-synthesize tool macros', 'ツールマクロの自動合成'))}" data-action="settings-toggle-learning" data-field="auto_macro_synthesis"><span class="switch-thumb"></span></button>
          </div>
        </div>
        <div class="setting-row" data-learning-row="prune_idle_epochs">
          <div class="setting-meta">
            <div class="setting-title">${esc(pruneTitle)}</div>
            <div class="setting-desc">${esc(pruneDesc)}</div>
            <div class="setting-provenance">${esc(pruneProvenance)}</div>
          </div>
          <div class="setting-ctrl settings-retention-ctrl">
            <div class="num-stepper" role="group" aria-label="${esc(pruneTitle)}">
              <button type="button" class="num-stepper-btn" data-action="settings-step-prune-epochs" data-dir="-1" data-cur="${pruneVal}" aria-label="${esc(decLabel)}"${pruneVal <= 0 ? ' disabled' : ''}>−</button>
              <input type="number" id="settings-learning-prune-idle-epochs" class="field-input tabular settings-hours-input" min="0" max="1000" step="1" inputmode="numeric" data-settings-learning-field="prune_idle_epochs" data-committed-value="${pruneVal}" value="${pruneVal}" aria-label="${esc(pruneTitle)}" />
              <button type="button" class="num-stepper-btn" data-action="settings-step-prune-epochs" data-dir="1" data-cur="${pruneVal}" aria-label="${esc(incLabel)}"${pruneVal >= 1000 ? ' disabled' : ''}>+</button>
            </div>
            <span class="settings-unit">${esc(unitLabel)}</span>
            ${resetPruneBtnHTML}
          </div>
        </div>
      </div>`;
  }

  function formatQuotaBucketUSD(val) {
    const n = Number(val || 0);
    if (!Number.isFinite(n) || n <= 0) return '$0.00';
    return n < 0.01 ? `$${n.toFixed(4)}` : `$${n.toFixed(2)}`;
  }

  function renderSettingsQuotaBucketsGroup() {
    const buckets = (Array.isArray(state.quotaBuckets) && state.quotaBuckets.length > 0)
      ? state.quotaBuckets
      : ((state.settingsPayload && Array.isArray(state.settingsPayload.quota_buckets)) ? state.settingsPayload.quota_buckets : []);
    const groupTitle = tr('settings.quota_buckets.group_title', 'Quota Buckets', 'クォータバケット');
    if (buckets.length === 0) {
      return `<div class="setting-desc">${esc(groupTitle)}</div>
        <div class="settings-group" id="settings-quota-buckets-group" data-settings-group="quota-buckets">
          <div class="setting-row">
            <div class="setting-meta">
              <div class="setting-desc">${esc(tr('settings.quota_buckets.empty', 'No quota bucket telemetry available.', 'クォータバケットの計測データはまだありません。'))}</div>
            </div>
          </div>
        </div>`;
    }

    const rowsHTML = buckets.map((b) => {
      if (!b || typeof b !== 'object') return '';
      const bucketName = String(b.bucket || 'default');
      const mode = String(b.mode || 'budget_rate');
      const allowed = b.allowed !== false;
      const warn = Boolean(b.quota_warning);
      const statusCls = !allowed ? 'ops-badge-red' : (warn ? 'ops-badge-yellow' : 'ops-badge-green');
      const statusLabel = !allowed
        ? tr('settings.quota_buckets.blocked', 'Exhausted', '上限到達')
        : (warn ? tr('settings.quota_buckets.warning', 'Warning', '警告') : tr('settings.quota_buckets.ok', 'Healthy', '正常'));
      const softTag = b.soft_daily_limit
        ? `<span class="ops-badge ops-badge-blue">${esc(tr('settings.quota_buckets.soft_fallback', 'soft-fallback', 'ソフトフォールバック'))}</span>`
        : '';

      const dailyUsed = Number(b.daily_used_usd || 0);
      const dailyLimit = Number(b.daily_limit_usd || 0);
      const dailyText = dailyLimit > 0
        ? `${formatQuotaBucketUSD(dailyUsed)} / ${formatQuotaBucketUSD(dailyLimit)}`
        : `${formatQuotaBucketUSD(dailyUsed)} / ∞`;

      const rollUsed = Number(b.rolling_24h_used_usd || 0);
      const rollLimit = Number(b.rolling_24h_limit_usd || 0);
      const rollText = rollLimit > 0
        ? `${formatQuotaBucketUSD(rollUsed)} / ${formatQuotaBucketUSD(rollLimit)}`
        : `${formatQuotaBucketUSD(rollUsed)} / ∞`;

      const monthUsed = Number(b.monthly_used_usd || 0);
      const monthLimit = Number(b.monthly_limit_usd || 0);
      const monthText = monthLimit > 0
        ? `${formatQuotaBucketUSD(monthUsed)} / ${formatQuotaBucketUSD(monthLimit)}`
        : `${formatQuotaBucketUSD(monthUsed)} / ∞`;

      const rawCache = Number(b.cache_hit_ratio_24h || 0);
      const cachePct = (Number.isFinite(rawCache) && rawCache > 0)
        ? `${Math.round(Math.max(0, Math.min(1, rawCache)) * 100)}%`
        : '0%';

      const spendRatios = [];
      if (dailyLimit > 0) spendRatios.push(dailyUsed / dailyLimit);
      if (rollLimit > 0) spendRatios.push(rollUsed / rollLimit);
      if (monthLimit > 0) spendRatios.push(monthUsed / monthLimit);
      let spendBarHTML = '';
      if (spendRatios.length > 0) {
        const maxRatio = Math.max.apply(null, spendRatios.concat([0]));
        const spendPct = Math.max(0, Math.min(100, Math.round(maxRatio * 100)));
        const barCls = (!allowed || spendPct >= 95) ? ' is-err' : (spendPct >= 75 ? ' is-warn' : '');
        spendBarHTML = `<div class="settings-quota-bar" role="presentation"><div class="settings-quota-bar-fill${barCls}" style="width:${spendPct}%;"></div></div>`;
      }

      const fbEngine = String(b.fallback_engine || '').trim();
      const fbModel = String(b.fallback_model || '').trim();
      const fbEffort = String(b.fallback_effort || '').trim();
      let fbLabel = '';
      if (fbEngine && fbModel) {
        fbLabel = `${fbEngine}/${fbModel}${fbEffort ? ' · ' + fbEffort : ''}`;
      } else if (fbModel || fbEngine) {
        fbLabel = `${fbModel || fbEngine}${fbEffort ? ' · ' + fbEffort : ''}`;
      }
      const fbHTML = fbLabel
        ? `<div class="setting-provenance mono">${esc(tr('settings.quota_buckets.fallback', 'Fallback', 'フォールバック'))}: ${esc(fbLabel)}</div>`
        : '';
      const reasonHTML = b.reason
        ? `<div class="setting-desc">${esc(String(b.reason))}</div>`
        : '';

      return `<div class="setting-row is-stacked quota-bucket-row" data-quota-bucket="${esc(bucketName)}">
        <div class="surface-row-top">
          <div class="setting-title">
            <span class="mono">${esc(bucketName)}</span>
            <span class="ops-badge ops-badge-neutral">${esc(mode)}</span>
            <span class="ops-badge ${statusCls}">${esc(statusLabel)}</span>
            ${softTag}
          </div>
          <span class="ops-badge ops-badge-aqua tabular">${esc(tr('settings.quota_buckets.cache_24h', '24h Cache', '24hキャッシュ'))}: ${esc(cachePct)}</span>
        </div>
        <div class="settings-sys-grid quota-bucket-metrics">
          <div class="settings-sys-item">
            <span class="settings-sys-label">${esc(tr('settings.quota_buckets.daily', 'Daily spend', '日次コスト'))}${b.soft_daily_limit ? ' · soft-fallback' : ''}</span>
            <span class="settings-sys-val tabular">${esc(dailyText)}</span>
          </div>
          <div class="settings-sys-item">
            <span class="settings-sys-label">${esc(tr('settings.quota_buckets.rolling_24h', 'Rolling 24h', '24時間移動枠'))}</span>
            <span class="settings-sys-val tabular">${esc(rollText)}</span>
          </div>
          <div class="settings-sys-item">
            <span class="settings-sys-label">${esc(tr('settings.quota_buckets.monthly', 'Monthly cycle', '月次サイクル'))}</span>
            <span class="settings-sys-val tabular">${esc(monthText)}</span>
          </div>
          <div class="settings-sys-item">
            <span class="settings-sys-label">${esc(tr('settings.quota_buckets.cache_hit', '24h cache hit', '24hキャッシュ率'))}</span>
            <span class="settings-sys-val tabular">${esc(cachePct)}</span>
          </div>
        </div>
        ${spendBarHTML}
        ${fbHTML}
        ${reasonHTML}
      </div>`;
    }).filter(Boolean).join('');

    return `<div class="setting-desc">${esc(groupTitle)}</div>
      <div class="settings-group" id="settings-quota-buckets-group" data-settings-group="quota-buckets">
        ${rowsHTML}
      </div>`;
  }

  function renderSegmentedGroup(field, currentVal, options, ariaLabel) {
    const buttons = options.map((opt) => {
      const active = currentVal === opt.value;
      return `<button type="button" class="seg-btn${active ? ' active' : ''}" role="radio" aria-checked="${active ? 'true' : 'false'}" data-action="settings-set-field" data-field="${esc(field)}" data-val="${esc(opt.value)}">${esc(opt.label)}</button>`;
    }).join('');
    return `<div class="seg-group" role="radiogroup" aria-label="${esc(ariaLabel)}">${buttons}</div>`;
  }

  function normalizeFallbackEntry(fb) {
    if (!fb || typeof fb !== 'object') return null;
    const model = String(fb.model_id || fb.model || '').trim();
    if (!model) return null;
    return {
      engine_id: String(fb.engine_id || fb.engine || '').trim(),
      model_id: model,
      display_name: String(fb.display_name || '').trim(),
      behavior_profile_id: String(fb.behavior_profile_id || fb.behavior_profile || '').trim(),
      effort: String(fb.effort || '').trim().toLowerCase(),
      stale_reason: String(fb.stale_reason || '').trim()
    };
  }

  function currentSlotFallbackState(slotName, slotObj) {
    /** @type {Partial<AceLabTypes.UserSettings>} */
    const s = state.settings || {};
    const localOv = (s.feature_models && s.feature_models[slotName]) || null;
    if (localOv && typeof localOv === 'object') {
      const noFallback = Boolean(localOv.no_fallback);
      const list = [];
      if (!noFallback && Array.isArray(localOv.fallbacks)) {
        for (const raw of localOv.fallbacks) {
          const norm = normalizeFallbackEntry(raw);
          if (norm) list.push(norm);
          if (list.length >= MAX_FEATURE_FALLBACKS) break;
        }
      }
      if (slotObj && Array.isArray(slotObj.fallbacks)) {
        for (let i = 0; i < list.length && i < slotObj.fallbacks.length; i++) {
          const sv = slotObj.fallbacks[i];
          if (sv && sv.model_id === list[i].model_id) {
            if (!list[i].display_name && sv.display_name) list[i].display_name = sv.display_name;
            if (sv.stale_reason) list[i].stale_reason = sv.stale_reason;
          }
        }
      }
      return { no_fallback: noFallback, fallbacks: list };
    }
    if (slotObj && typeof slotObj === 'object') {
      const noFallback = Boolean(slotObj.no_fallback);
      const list = [];
      if (!noFallback && Array.isArray(slotObj.fallbacks)) {
        for (const raw of slotObj.fallbacks) {
          const norm = normalizeFallbackEntry(raw);
          if (norm) list.push(norm);
          if (list.length >= MAX_FEATURE_FALLBACKS) break;
        }
      }
      return { no_fallback: noFallback, fallbacks: list };
    }
    return { no_fallback: false, fallbacks: [] };
  }

  function renderSettingsModelRow(slotName, slotObj) {
    const titleKey = `settings.slot.${slotName}.title`;
    const labelKey = `settings.slot.${slotName}.label`;
    const descKey = `settings.slot.${slotName}.desc`;
    const slotTitleText = (() => {
      const byTitle = tr(titleKey, '', '');
      if (byTitle && byTitle !== titleKey) return byTitle;
      const byLabel = tr(labelKey, '', '');
      if (byLabel && byLabel !== labelKey) return byLabel;
      return slotName;
    })();
    /** @type {Partial<AceLabTypes.UserSettings>} */
    const s = state.settings || {};
    const localOv = (s.feature_models && s.feature_models[slotName]) || null;

    let base = {};
    let eff = {};
    let overridden = false;
    let staleReason = '';

    if (slotObj && typeof slotObj === 'object') {
      base = slotObj.baseline || {};
      eff = slotObj.effective || base;
      overridden = Boolean(slotObj.overridden);
      staleReason = String(slotObj.stale_reason || '').trim();
    } else if (localOv && localOv.model) {
      eff = {
        engine_id: localOv.engine || '',
        model_id: localOv.model || '',
        display_name: localOv.model || '',
        effort: localOv.effort || ''
      };
      overridden = true;
    } else {
      eff = {
        engine_id: '',
        model_id: '',
        display_name: tr('settings.loading', 'Loading…', '読み込み中…'),
        effort: ''
      };
    }

    const fbState = currentSlotFallbackState(slotName, slotObj);
    if (!overridden && (fbState.no_fallback || fbState.fallbacks.length > 0)) {
      overridden = true;
    }

    const choice = findSettingsModelChoice(eff.model_id, eff.engine_id, slotName);
    const effDisplay = eff.display_name || (choice && choice.display_name) || eff.model_id || tr('settings.slot.use_config_default', 'Config default', '設定ファイルの既定値');
    const efforts = (choice && Array.isArray(choice.efforts)) ? choice.efforts : [];
    const effEffort = efforts.length > 0
      ? (typeof AceLab.resolveEffortForModel === 'function' ? AceLab.resolveEffortForModel(choice, eff.effort || '') : (eff.effort || efforts[0]))
      : '';
    const effEffortLabel = effEffort
      ? (typeof AceLab.formatEffortLabel === 'function' ? (AceLab.formatEffortLabel(effEffort) || effEffort) : effEffort)
      : '';

    const baseName = base.display_name || base.model_id || '—';
    const baseEffortRaw = base.effort ? String(base.effort).trim() : '';
    const baseEffortFmt = baseEffortRaw
      ? (typeof AceLab.formatEffortLabel === 'function' ? (AceLab.formatEffortLabel(baseEffortRaw) || baseEffortRaw) : baseEffortRaw)
      : '';
    const baseSummary = baseEffortFmt ? `${baseName} · ${baseEffortFmt}` : baseName;
    const provenanceText = overridden
      ? `${tr('settings.slot.override_badge', 'Overridden', '上書き中')} · ${tr('settings.slot.default_prefix', 'Default: {val}', '既定: {val}', { val: baseSummary })}`
      : tr('settings.slot.default_prefix', 'Default: {val}', '既定: {val}', { val: baseSummary });
    const stalePillHTML = staleReason
      ? `<span class="settings-stale-pill" title="${esc(staleReason)}">${esc(tr('settings.slot.stale_badge', 'Stale override', '無効な上書き'))}: ${esc(staleReason)}</span>`
      : '';
    const readOnlyBadgeHTML = ((choice && choice.read_only) || eff.read_only)
      ? `<span class="ops-badge ops-badge-blue">${esc(tr('settings.slot.readonly_badge', 'Read-only', '読み取り専用'))}</span>`
      : '';
    const visionBadgeHTML = VISION_REQUIRED_SLOTS.has(slotName)
      ? `<span class="ops-badge ops-badge-aqua">${esc(tr('settings.slot.vision_badge', 'Vision', 'ビジョン'))}</span>`
      : '';
    const noFallbackBadgeHTML = fbState.no_fallback
      ? `<span class="ops-badge ops-badge-neutral">${esc(tr('settings.slot.no_fallback_badge', 'No fallback', 'フォールバックなし'))}</span>`
      : '';

    const effortBtnHTML = efforts.length > 0
      ? `<button type="button" class="status-pill-btn effort-pill-btn" data-action="settings-open-effort" data-slot="${esc(slotName)}" aria-haspopup="menu" aria-expanded="false" aria-label="${esc(tr('settings.slot.effort_label', 'Reasoning effort', '推論強度'))}"><span>${esc(effEffortLabel)}</span>${ico('chevron-down', 14)}</button>`
      : '';
    const resetBtnHTML = overridden
      ? `<button type="button" class="btn ghost sm" data-action="settings-reset-slot" data-slot="${esc(slotName)}" title="${esc(tr('settings.slot.reset_slot', 'Reset to default', '既定に戻す'))}">${esc(tr('settings.slot.reset_short', 'Reset', 'リセット'))}</button>`
      : '';

    const noFallbackLabel = tr('settings.slot.no_fallback', 'Do not fallback', 'フォールバックしない');
    const renderFallbackTier = (fbIdx) => {
      const fb = fbState.fallbacks[fbIdx] || null;
      const tierLabel = fbIdx === 0
        ? tr('settings.slot.fallback_1_label', 'Fallback 1', 'フォールバック 1')
        : tr('settings.slot.fallback_2_label', 'Fallback 2', 'フォールバック 2');
      if (!fb) {
        return `<div class="settings-model-tier" data-fallback-tier="${fbIdx}">
          <span class="settings-model-tier-label">${esc(tierLabel)}</span>
          <div class="settings-model-tier-ctrl">
            <button type="button" class="settings-picker-btn is-muted" data-action="settings-open-fallback" data-slot="${esc(slotName)}" data-fallback-index="${fbIdx}" aria-haspopup="menu" aria-expanded="false" aria-label="${esc(tierLabel)}">
              <span class="settings-picker-btn-label">${esc(noFallbackLabel)}</span>
              ${ico('chevron-down', 14)}
            </button>
          </div>
        </div>`;
      }
      const fbChoice = findSettingsModelChoice(fb.model_id, fb.engine_id, slotName);
      const fbDisplay = fb.display_name || (fbChoice && fbChoice.display_name) || fb.model_id;
      const fbEfforts = (fbChoice && Array.isArray(fbChoice.efforts)) ? fbChoice.efforts : [];
      const fbEff = fbEfforts.length > 0
        ? (typeof AceLab.resolveEffortForModel === 'function' ? AceLab.resolveEffortForModel(fbChoice, fb.effort || '') : (fb.effort || fbEfforts[0]))
        : '';
      const fbEffLabel = fbEff
        ? (typeof AceLab.formatEffortLabel === 'function' ? (AceLab.formatEffortLabel(fbEff) || fbEff) : fbEff)
        : '';
      const fbEffortBtnHTML = fbEfforts.length > 0
        ? `<button type="button" class="status-pill-btn effort-pill-btn" data-action="settings-open-fallback-effort" data-slot="${esc(slotName)}" data-fallback-index="${fbIdx}" aria-haspopup="menu" aria-expanded="false" aria-label="${esc(tierLabel)} · ${esc(tr('settings.slot.effort_label', 'Reasoning effort', '推論強度'))}"><span>${esc(fbEffLabel)}</span>${ico('chevron-down', 14)}</button>`
        : '';
      const fbStaleHTML = fb.stale_reason
        ? `<span class="settings-stale-pill" title="${esc(fb.stale_reason)}">${esc(fb.stale_reason)}</span>`
        : '';
      return `<div class="settings-model-tier" data-fallback-tier="${fbIdx}">
        <span class="settings-model-tier-label">${esc(tierLabel)}</span>
        <div class="settings-model-tier-ctrl">
          <button type="button" class="settings-picker-btn" data-action="settings-open-fallback" data-slot="${esc(slotName)}" data-fallback-index="${fbIdx}" aria-haspopup="menu" aria-expanded="false" aria-label="${esc(tierLabel)}">
            <span class="settings-picker-btn-label">${esc(fbDisplay)}</span>
            ${ico('chevron-down', 14)}
          </button>
          ${fbEffortBtnHTML}
          ${fbStaleHTML}
        </div>
      </div>`;
    };

    const fb1HTML = renderFallbackTier(0);
    const fb2HTML = fbState.fallbacks.length >= 1 ? renderFallbackTier(1) : '';

    return `<div class="setting-row is-stacked settings-model-row" data-slot-row="${esc(slotName)}">
      <div class="settings-model-head">
        <div class="setting-meta">
          <div class="setting-title"><span>${esc(slotTitleText)}</span>${stalePillHTML}${readOnlyBadgeHTML}${visionBadgeHTML}${noFallbackBadgeHTML}</div>
          <div class="setting-desc">${esc(tr(descKey, '', ''))}</div>
          <div class="setting-provenance">${esc(provenanceText)}</div>
        </div>
        ${resetBtnHTML ? `<div class="setting-ctrl">${resetBtnHTML}</div>` : ''}
      </div>
      <div class="settings-model-chain">
        <div class="settings-model-tier is-primary">
          <span class="settings-model-tier-label">${esc(tr('settings.slot.primary_label', 'Primary', 'プライマリ'))}</span>
          <div class="settings-model-tier-ctrl">
            <button type="button" class="settings-picker-btn" data-action="settings-open-model" data-slot="${esc(slotName)}" aria-haspopup="menu" aria-expanded="false" aria-label="${esc(tr('settings.slot.model_label', 'Model', 'モデル'))}">
              <span class="settings-picker-btn-label">${esc(effDisplay)}</span>
              ${ico('chevron-down', 14)}
            </button>
            ${effortBtnHTML}
          </div>
        </div>
        ${fb1HTML}
        ${fb2HTML}
      </div>
    </div>`;
  }

  function renderSettingsBehaviorSection(s) {
    const defaultModeCtrl = renderSegmentedGroup('default_mode', s.default_mode || 'act', [
      { value: 'ask_plan', label: tr('settings.default_mode.ask_plan', 'Ask', 'Ask') },
      { value: 'act', label: tr('settings.default_mode.act', 'Act', 'Act') }
    ], tr('settings.default_mode.label', 'Default session mode', '新規セッションの既定モード'));

    const sendKeyCtrl = renderSegmentedGroup('send_key', s.send_key || 'enter', [
      { value: 'enter', label: tr('settings.send_key.enter_short', 'Enter', 'Enter') },
      { value: 'ctrl_enter', label: tr('settings.send_key.ctrl_enter_short', 'Ctrl+Enter', 'Ctrl+Enter') }
    ], tr('settings.send_key.label', 'Send shortcut', '送信ショートカット'));

    const thinkingCtrl = renderSegmentedGroup('thinking_display', s.thinking_display || 'collapse_on_reply', [
      { value: 'collapse_on_reply', label: tr('settings.thinking_display.collapse_on_reply', 'Collapse on reply', '応答完了で折りたたむ') },
      { value: 'always_expanded', label: tr('settings.thinking_display.always_expanded', 'Always expanded', '常に展開') },
      { value: 'always_collapsed', label: tr('settings.thinking_display.always_collapsed', 'Always collapsed', '常に折りたたむ') }
    ], tr('settings.thinking_display.label', 'Reasoning trace display', '思考トレースの表示'));

    const notifLevelCtrl = renderSegmentedGroup('notify_level', s.notify_level || 'all', [
      { value: 'all', label: tr('settings.notify_level.all', 'All events', 'すべて') },
      { value: 'attention', label: tr('settings.notify_level.attention', 'Action & errors', '要対応・エラー') },
      { value: 'critical', label: tr('settings.notify_level.critical', 'Critical only', '重要のみ') }
    ], tr('settings.notify_level.label', 'Notification events', '通知するイベント範囲'));

    const notifDetailCtrl = renderSegmentedGroup('notify_detail', s.notify_detail || 'full', [
      { value: 'full', label: tr('settings.notify_detail.full', 'Full preview', '詳細') },
      { value: 'summary', label: tr('settings.notify_detail.summary', 'Title only', '件名のみ') },
      { value: 'minimal', label: tr('settings.notify_detail.minimal', 'Minimal', '最小限') }
    ], tr('settings.notify_detail.label', 'Notification content', '通知に表示する内容'));

    const notifPerm = browserNotificationPermission();
    const notifPermTone = notifPerm === 'granted'
      ? 'green'
      : (notifPerm === 'denied' ? 'red' : (notifPerm === 'unavailable' ? 'yellow' : 'neutral'));
    const notifBrowserOn = Boolean(s.notify_browser) && notifPerm === 'granted';

    const autoTitleInterval = resolveAutoTitleIntervalValue(s.auto_title_interval);
    const autoTitleOverridden = autoTitleInterval !== DEFAULT_AUTO_TITLE_INTERVAL;
    const autoTitleLabel = tr('settings.behavior.auto_title_interval.label', 'Auto-title update interval', '自動タイトル更新間隔');
    const autoTitleDesc = tr('settings.behavior.auto_title_interval.desc', 'Update session title on the 1st chat send and every N sends thereafter (0 disables auto-titling).', '初回と以降N回ごとのチャット送信時にタイトルを自動更新します（0で無効）。');
    const autoTitleUnit = tr('settings.behavior.auto_title_interval.unit', 'sends', '回');
    const autoTitleOff = tr('settings.behavior.auto_title_interval.off', 'Off', 'オフ');
    const autoTitleStatus = autoTitleInterval === 0
      ? autoTitleOff
      : tr('settings.behavior.auto_title_interval.summary', '1st + every {val} sends', '初回 + {val}回ごと', { val: autoTitleInterval });
    const autoTitleDefaultHint = tr('settings.behavior.auto_title_interval.default_hint', 'Default: {val}', '既定: {val}', { val: DEFAULT_AUTO_TITLE_INTERVAL });
    const autoTitleProvenance = `${autoTitleStatus} · ${autoTitleDefaultHint}`;
    const autoTitleDecLabel = `${tr('settings.concurrency.decrease', 'Decrease', '減らす')} ${autoTitleLabel}`;
    const autoTitleIncLabel = `${tr('settings.concurrency.increase', 'Increase', '増やす')} ${autoTitleLabel}`;
    const autoTitleResetBtnHTML = autoTitleOverridden
      ? `<button type="button" class="btn ghost sm" data-action="settings-reset-auto-title-interval" title="${esc(tr('settings.slot.reset_slot', 'Reset to default', '既定に戻す'))}">${esc(tr('settings.slot.reset_short', 'Reset', 'リセット'))}</button>`
      : '';

    return `<section class="settings-section" id="settings-sec-behavior" aria-labelledby="settings-sec-behavior-heading">
      <div class="settings-section-head">
        <span class="settings-section-head-left">${ico('sliders', 14)}<span id="settings-sec-behavior-heading">${esc(tr('settings.section.behavior_title', 'Behavior & Notifications', 'チャットと動作'))}</span></span>
      </div>
      <div class="settings-group">
        <div class="setting-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.default_mode.label', 'Default execution mode', '新規セッションの既定モード'))}</div>
            <div class="setting-desc">${esc(tr('settings.default_mode.desc', 'Initial Ask or Act mode for newly created drafts.', '新しい下書き作成時の Ask / Act モード既定値。'))}</div>
          </div>
          <div class="setting-ctrl">${defaultModeCtrl}</div>
        </div>
        <div class="setting-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.default_unattended.label', 'Default Unattended mode', '既定で Unattended Auto を有効化'))}</div>
            <div class="setting-desc">${esc(tr('settings.default_unattended.desc', 'Enable autonomous reversible decisions on new sessions automatically.', '新規セッション作成時に可逆な自律判断を自動で有効にします。'))}</div>
          </div>
          <div class="setting-ctrl">
            <button type="button" class="switch-btn${s.default_unattended ? ' is-on' : ''}" role="switch" aria-checked="${s.default_unattended ? 'true' : 'false'}" aria-label="${esc(tr('settings.default_unattended.label', 'Default Unattended mode', '既定で Unattended Auto を有効化'))}" data-action="settings-toggle-field" data-field="default_unattended"><span class="switch-thumb"></span></button>
          </div>
        </div>
        <div class="setting-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.send_key.label', 'Send message shortcut', '送信ショートカット'))}</div>
            <div class="setting-desc">${esc(tr('settings.send_key.desc', 'Keyboard shortcut to submit messages in the desktop composer.', 'デスクトップ入力欄でメッセージを送信するキー操作。'))}</div>
          </div>
          <div class="setting-ctrl">${sendKeyCtrl}</div>
        </div>
        <div class="setting-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.thinking_display.label', 'Thinking trace display', '思考トレースの表示'))}</div>
            <div class="setting-desc">${esc(tr('settings.thinking_display.desc', 'Control how model thinking blocks expand or collapse.', 'モデルの思考ブロックの開閉動作を設定します。'))}</div>
          </div>
          <div class="setting-ctrl">${thinkingCtrl}</div>
        </div>
        <div class="setting-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.hide_flow_sessions.label', 'Hide flow worker sessions', 'フローワーカーセッションを非表示'))}</div>
            <div class="setting-desc">${esc(tr('settings.hide_flow_sessions.desc', 'Keep Flow-spawned worker sessions out of the main sidebar list.', 'フローから起動されたワーカーセッションをサイドバー一覧から隠します。'))}</div>
          </div>
          <div class="setting-ctrl">
            <button type="button" class="switch-btn${s.hide_flow_sessions ? ' is-on' : ''}" role="switch" aria-checked="${s.hide_flow_sessions ? 'true' : 'false'}" aria-label="${esc(tr('settings.hide_flow_sessions.label', 'Hide flow worker sessions', 'フローワーカーセッションを非表示'))}" data-action="settings-toggle-field" data-field="hide_flow_sessions"><span class="switch-thumb"></span></button>
          </div>
        </div>
        <div class="setting-row" data-auto-title-interval-row="1">
          <div class="setting-meta">
            <div class="setting-title">${esc(autoTitleLabel)}</div>
            <div class="setting-desc">${esc(autoTitleDesc)}</div>
            <div class="setting-provenance">${esc(autoTitleProvenance)}</div>
          </div>
          <div class="setting-ctrl settings-retention-ctrl">
            <div class="num-stepper" role="group" aria-label="${esc(autoTitleLabel)}">
              <button type="button" class="num-stepper-btn" data-action="settings-step-auto-title-interval" data-dir="-1" data-cur="${autoTitleInterval}" aria-label="${esc(autoTitleDecLabel)}"${autoTitleInterval <= 0 ? ' disabled' : ''}>−</button>
              <input type="number" id="settings-behavior-auto-title-interval" class="field-input tabular settings-hours-input" min="0" max="${MAX_AUTO_TITLE_INTERVAL}" step="1" inputmode="numeric" data-settings-behavior-field="auto_title_interval" data-committed-value="${autoTitleInterval}" value="${autoTitleInterval}" aria-label="${esc(autoTitleLabel)}" />
              <button type="button" class="num-stepper-btn" data-action="settings-step-auto-title-interval" data-dir="1" data-cur="${autoTitleInterval}" aria-label="${esc(autoTitleIncLabel)}"${autoTitleInterval >= MAX_AUTO_TITLE_INTERVAL ? ' disabled' : ''}>+</button>
            </div>
            <span class="settings-unit">${esc(autoTitleInterval === 0 ? autoTitleOff : autoTitleUnit)}</span>
            ${autoTitleResetBtnHTML}
          </div>
        </div>
        <div class="setting-row">
          <div class="setting-meta">
            <div class="setting-title">
              <span>${esc(tr('settings.notify_browser.label', 'Browser notifications', 'ブラウザ通知'))}</span>
              <span class="ops-badge ops-badge-${notifPermTone}">${esc(tr(`settings.perm.${notifPerm}`, notifPerm, notifPerm))}</span>
            </div>
            <div class="setting-desc">${esc(tr('settings.notify_browser.desc', 'Show desktop notifications for handoff cards and completed turns.', 'ハンドオフやターン完了時にデスクトップ通知を表示します。'))}</div>
          </div>
          <div class="setting-ctrl">
            <button type="button" class="btn ghost sm" data-action="settings-test-notify">${esc(tr('settings.notify_test_short', 'Test', 'テスト'))}</button>
            <button type="button" class="switch-btn${notifBrowserOn ? ' is-on' : ''}" role="switch" aria-checked="${notifBrowserOn ? 'true' : 'false'}" aria-label="${esc(tr('settings.notify_browser.label', 'Browser notifications', 'ブラウザ通知'))}" data-action="settings-toggle-notify-browser"><span class="switch-thumb"></span></button>
          </div>
        </div>
        <div class="setting-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.notify_sound.label', 'Notification sound', '通知チャイム'))}</div>
            <div class="setting-desc">${esc(tr('settings.notify_sound.desc', 'Play a subtle chime when attention is needed.', '要対応イベント時に控えめなチャイム音を鳴らします。'))}</div>
          </div>
          <div class="setting-ctrl">
            <button type="button" class="btn ghost sm" data-action="settings-test-sound">${esc(tr('settings.notify_test_short', 'Test', 'テスト'))}</button>
            <button type="button" class="switch-btn${s.notify_sound ? ' is-on' : ''}" role="switch" aria-checked="${s.notify_sound ? 'true' : 'false'}" aria-label="${esc(tr('settings.notify_sound.label', 'Notification sound', '通知チャイム'))}" data-action="settings-toggle-field" data-field="notify_sound"><span class="switch-thumb"></span></button>
          </div>
        </div>
        <div class="setting-row" data-notify-level-row="1">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.notify_level.label', 'Notification events', '通知するイベント範囲'))}</div>
            <div class="setting-desc">${esc(tr('settings.notify_level.desc', 'Choose which events trigger browser notifications and chimes.', 'ブラウザ通知やチャイムを鳴らすイベントを段階別に絞ります。'))}</div>
          </div>
          <div class="setting-ctrl">${notifLevelCtrl}</div>
        </div>
        <div class="setting-row" data-notify-detail-row="1">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.notify_detail.label', 'Notification content', '通知に表示する内容'))}</div>
            <div class="setting-desc">${esc(tr('settings.notify_detail.desc', 'Control how much detail is shown inside each notification.', '通知本文に含める情報量を段階別に調整します。'))}</div>
          </div>
          <div class="setting-ctrl">${notifDetailCtrl}</div>
        </div>
      </div>
    </section>`;
  }

  function formatPasskeyAlg(alg) {
    if (alg === -7) return 'ES256';
    if (alg === -8) return 'Ed25519';
    if (alg === -257) return 'RS256';
    return `ALG ${alg}`;
  }

  function renderSettingsPasskeysGroup() {
    const passkeys = Array.isArray(state.passkeys) ? state.passkeys : [];
    const webAuthnOK = typeof AceLab.isWebAuthnSupported === 'function' && AceLab.isWebAuthnSupported();
    const busy = Boolean(state.passkeysBusy);

    const listHTML = passkeys.length === 0
      ? `<div class="setting-desc">${esc(tr('settings.passkeys.empty', 'No passkeys registered yet.', '登録済みのパスキーはまだありません。'))}</div>`
      : `<div class="settings-passkey-list">${passkeys.map((pk) => {
        if (!pk || !pk.id) return '';
        const lastUsed = pk.last_used_at
          ? tr('settings.passkeys.last_used', 'Last used {time}', '最終利用: {time}', { time: AceLab.formatTime(pk.last_used_at) })
          : tr('settings.passkeys.never_used', 'Never used', '未使用');
        const created = pk.created_at ? AceLab.formatTime(pk.created_at) : '';
        return `<div class="settings-passkey-item" data-passkey-id="${esc(pk.id)}">
          <div class="settings-passkey-meta">
            <div class="settings-passkey-name">
              ${ico('key', 14)}
              <span>${esc(pk.name || 'Passkey')}</span>
              <span class="ops-badge ops-badge-neutral mono">${esc(formatPasskeyAlg(pk.alg))}</span>
            </div>
            <div class="settings-passkey-sub tabular">${esc(created ? `${created} · ${lastUsed}` : lastUsed)}</div>
          </div>
          <button type="button" class="btn ghost sm" data-action="settings-passkey-delete" data-passkey-id="${esc(pk.id)}"${busy ? ' disabled' : ''}>${ico('trash', 16)}<span>${esc(tr('settings.passkeys.remove', 'Remove', '削除'))}</span></button>
        </div>`;
      }).join('')}</div>`;

    const unavailableHTML = !webAuthnOK
      ? `<div class="setting-provenance">${esc(tr('settings.passkeys.unavailable', 'Passkeys require HTTPS or localhost in a WebAuthn-capable browser.', 'パスキーは HTTPS または localhost 上の WebAuthn 対応ブラウザで利用できます。'))}</div>`
      : '';

    return `<div class="setting-desc">${esc(tr('settings.passkeys.title', 'Passkeys', 'パスキー'))}</div>
      <div class="settings-group" data-settings-group="passkeys">
        <div class="setting-row is-stacked">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.passkeys.title', 'Passkeys', 'パスキー'))}</div>
            <div class="setting-desc">${esc(tr('settings.passkeys.desc', 'Sign in to Ace Lab without pasting an access token using a device passkey or security key.', 'アクセストークンを入力せずに端末のパスキーやセキュリティキーで Ace Lab にログインできます。'))}</div>
            ${unavailableHTML}
          </div>
          <div class="settings-passkey-add">
            <input type="text" id="settings-passkey-name-in" class="settings-passkey-input" maxlength="80" autocomplete="off" placeholder="${esc(tr('settings.passkeys.name_placeholder', 'Passkey name (e.g. Laptop Touch ID)…', 'パスキー名（例: MacBook Touch ID）…'))}" aria-label="${esc(tr('settings.passkeys.title', 'Passkeys', 'パスキー'))}"${(!webAuthnOK || busy) ? ' disabled' : ''} />
            <button type="button" class="btn soft-aqua sm" id="settings-passkey-add-btn" data-action="settings-passkey-register"${(!webAuthnOK || busy) ? ' disabled' : ''}>${ico('key', 16)}<span>${esc(busy ? tr('settings.passkeys.adding', 'Registering…', '登録中…') : tr('settings.passkeys.add', 'Add Passkey', 'パスキーを登録'))}</span></button>
          </div>
          ${listHTML}
        </div>
      </div>`;
  }

  function renderSettingsWorkbenchStrip(s) {
    const payload = state.settingsPayload || null;
    const creds = (payload && Array.isArray(payload.engine_credentials)) ? payload.engine_credentials : [];
    const configuredCreds = creds.filter((c) => c && c.configured).length;
    const plugins = (payload && Array.isArray(payload.plugins)) ? payload.plugins : [];
    const enabledPlugins = plugins.filter((p) => p && (typeof p.saved_enabled === 'boolean' ? p.saved_enabled : Boolean(p.enabled))).length;
    const payloadSlots = (payload && Array.isArray(payload.feature_slots)) ? payload.feature_slots : [];
    let overriddenSlots = 0;
    if (payloadSlots.length > 0) {
      overriddenSlots = payloadSlots.filter((slot) => slot && slot.overridden).length;
    } else if (s && s.feature_models && typeof s.feature_models === 'object') {
      overriddenSlots = Object.keys(s.feature_models).filter((k) => {
        const ov = s.feature_models[k];
        return ov && (ov.model || ov.effort || ov.no_fallback || (Array.isArray(ov.fallbacks) && ov.fallbacks.length > 0));
      }).length;
    }
    const rev = (payload && typeof payload.revision === 'number' && Number.isFinite(payload.revision))
      ? payload.revision
      : Number(state.settingsRevision || 0);

    const providersText = tr('settings.workbench.providers', '{count} providers', 'プロバイダー {count} 件', {
      count: `${configuredCreds}/${creds.length}`
    });
    const pluginsText = tr('settings.workbench.plugins', '{count} plugins', 'プラグイン {count} 件', {
      count: `${enabledPlugins}/${plugins.length}`
    });
    const overridesText = tr('settings.workbench.overrides', '{count} overrides', '上書き {count} 件', {
      count: overriddenSlots
    });
    const revisionText = tr('settings.workbench.revision', 'Revision {revision}', 'リビジョン {revision}', {
      revision: rev
    });

    return `<div class="settings-workbench-strip" data-settings-workbench="1">
      <span class="settings-stat-pill" data-workbench-stat="providers">
        <span class="settings-stat-pill-label">${esc(tr('settings.section.providers', 'Providers', 'プロバイダー'))}</span>
        <span class="settings-stat-pill-value tabular">${esc(providersText)}</span>
      </span>
      <span class="settings-stat-pill" data-workbench-stat="plugins">
        <span class="settings-stat-pill-label">${esc(tr('settings.section.plugins', 'Plugins', 'プラグイン'))}</span>
        <span class="settings-stat-pill-value tabular">${esc(pluginsText)}</span>
      </span>
      <span class="settings-stat-pill" data-workbench-stat="overrides">
        <span class="settings-stat-pill-label">${esc(tr('settings.section.models', 'Models', 'モデル'))}</span>
        <span class="settings-stat-pill-value tabular">${esc(overridesText)}</span>
      </span>
      <span class="settings-stat-pill" data-workbench-stat="revision">
        <span class="settings-stat-pill-label">${esc(tr('settings.system.revision', 'Settings revision', '設定リビジョン'))}</span>
        <span class="settings-stat-pill-value tabular">${esc(revisionText)}</span>
      </span>
    </div>`;
  }

  function renderSettingsProvidersSection() {
    const creds = (state.settingsPayload && Array.isArray(state.settingsPayload.engine_credentials))
      ? state.settingsPayload.engine_credentials
      : [];

    const cardsHTML = creds.length === 0
      ? `<div class="setting-row">
          <div class="setting-meta">
            <div class="setting-desc">${esc(tr('settings.providers.empty', 'No providers are registered yet.', '登録されているプロバイダーはまだありません。'))}</div>
          </div>
        </div>`
      : creds.map((c) => {
        if (!c || typeof c !== 'object') return '';
        const eid = String(c.engine_id || '').trim();
        if (!eid) return '';
        const name = String(c.display_name || eid);
        const host = String(c.endpoint_host || '').trim();
        const source = String(c.source || 'none').trim();
        const maskedHint = String(c.masked_hint || '').trim();
        const pluginId = String(c.plugin_id || '').trim();
        const externalConfigured = Boolean(c.external_configured);

        let sourceCls = 'ops-badge-neutral';
        let sourceLabel = tr('settings.providers.source.none', 'Not configured', '未設定');
        if (source === 'settings_ui') {
          sourceCls = 'ops-badge-green';
          sourceLabel = tr('settings.providers.source.managed', 'Managed here', 'ここで管理');
        } else if (source === 'external_file') {
          sourceCls = 'ops-badge-blue';
          sourceLabel = tr('settings.providers.source.external', 'External environment', '外部環境');
        }

        const revealed = Boolean(state.credentialRevealed && state.credentialRevealed[eid]);
        const busy = state.credentialBusy && state.credentialBusy[eid];
        const isBusy = Boolean(busy);
        const testState = (state.credentialTestState && state.credentialTestState[eid]) || null;

        const metaBits = [];
        if (eid !== name) metaBits.push(eid);
        if (host) metaBits.push(host);
        const metaLineHTML = metaBits.length > 0
          ? `<div class="setting-desc mono">${esc(metaBits.join(' · '))}</div>`
          : '';
        const showExternalFallback = source === 'external_file' || (source === 'settings_ui' && externalConfigured);
        const fallbackHTML = showExternalFallback
          ? `<div class="setting-provenance">${esc(tr('settings.providers.external_fallback', 'This provider is configured from the external environment; saving a key here overrides it.', 'このプロバイダーは外部環境から設定されています。ここでキーを保存すると上書きされます。'))}</div>`
          : '';

        const clearBtnHTML = source === 'settings_ui'
          ? `<button type="button" class="btn ghost sm" data-action="settings-cred-clear" data-engine-id="${esc(eid)}"${isBusy ? ' disabled' : ''}>${ico('trash', 16)}<span>${esc(tr('settings.providers.clear', 'Clear key', 'キーを削除'))}</span></button>`
          : '';

        let feedbackHTML = '';
        if (testState && typeof testState === 'object') {
          const ok = Boolean(testState.ok);
          const parts = [];
          if (testState.message) parts.push(String(testState.message));
          if (typeof testState.latency_ms === 'number' && Number.isFinite(testState.latency_ms) && testState.latency_ms >= 0 && testState.status_code) {
            parts.push(`${testState.latency_ms}ms`);
          }
          const msg = parts.join(' · ') || (ok
            ? tr('settings.providers.test_ok', 'Credential check passed for {provider}.', '{provider} の認証情報チェックに成功しました。', { provider: name })
            : tr('settings.providers.test_fail', 'Credential check failed for {provider}: {reason}', '{provider} の認証情報チェックに失敗しました: {reason}', { provider: name, reason: 'error' }));
          feedbackHTML = `<div class="settings-cred-feedback ${ok ? 'is-ok' : 'is-err'}" role="status">${ico(ok ? 'check' : 'alert', 16)} <span>${esc(msg)}</span></div>`;
        }

        return `<div class="setting-row is-stacked settings-cred-card" data-cred-engine="${esc(eid)}">
          <div class="setting-meta">
            <div class="setting-title">
              <span>${esc(name)}</span>
              <span class="ops-badge ${sourceCls}">${esc(sourceLabel)}</span>
              ${maskedHint ? `<span class="ops-badge ops-badge-neutral mono">${esc(maskedHint)}</span>` : ''}
              ${pluginId ? `<span class="ops-badge ops-badge-neutral mono">${esc(pluginId)}</span>` : ''}
            </div>
            ${metaLineHTML}
            ${fallbackHTML}
          </div>
          <div class="settings-cred-input-row">
            <div class="settings-cred-input-wrap">
              <input type="${revealed ? 'text' : 'password'}" id="settings-cred-input-${esc(eid)}" class="settings-cred-input mono" autocomplete="off" spellcheck="false" data-settings-cred-input="${esc(eid)}" placeholder="${esc(tr('settings.providers.key_placeholder', 'Paste API key…', 'API キーを貼り付け…'))}" aria-label="${esc(tr('settings.providers.key_aria', 'API key for {provider}', '{provider} の API キー', { provider: name }))}" value=""${isBusy ? ' disabled' : ''} />
              <button type="button" class="btn ghost sm" data-action="settings-cred-toggle-reveal" data-engine-id="${esc(eid)}" aria-pressed="${revealed ? 'true' : 'false'}">${esc(revealed ? tr('settings.providers.hide_key', 'Hide key', 'キーを隠す') : tr('settings.providers.show_key', 'Show key', 'キーを表示'))}</button>
            </div>
            <button type="button" class="btn soft-aqua sm" data-action="settings-cred-save" data-engine-id="${esc(eid)}"${isBusy ? ' disabled' : ''}>${ico('save', 16)}<span>${esc(busy === 'save' ? tr('settings.providers.saving', 'Saving…', '保存中…') : tr('settings.providers.save', 'Save key', 'キーを保存'))}</span></button>
            <button type="button" class="btn ghost sm" data-action="settings-cred-test" data-engine-id="${esc(eid)}"${isBusy ? ' disabled' : ''}>${ico('zap', 16)}<span>${esc(busy === 'test' ? tr('settings.providers.testing', 'Testing…', 'テスト中…') : tr('settings.providers.test', 'Test key', 'キーをテスト'))}</span></button>
            ${clearBtnHTML}
          </div>
          ${feedbackHTML}
        </div>`;
      }).filter(Boolean).join('');

    return `<section class="settings-section" id="settings-sec-providers" aria-labelledby="settings-sec-providers-heading">
      <div class="settings-section-head">
        <span class="settings-section-head-left">${ico('shield', 14)}<span id="settings-sec-providers-heading">${esc(tr('settings.section.providers_title', 'Providers & Credentials', 'プロバイダーと認証情報'))}</span></span>
      </div>
      <div class="setting-desc">${esc(tr('settings.section.providers_desc', 'Manage provider API keys stored on the server and review quota status for each provider.', 'サーバーに保存されたプロバイダーの API キーを管理し、各プロバイダーのクォータ状況を確認します。'))}</div>
      <div class="settings-group-kicker">${esc(tr('settings.providers.credentials_kicker', 'Credentials', '認証情報'))}</div>
      <div class="settings-group" data-settings-group="providers">${cardsHTML}</div>
      <div class="settings-group-kicker">${esc(tr('settings.providers.quota_kicker', 'Quota', 'クォータ'))}</div>
      ${renderSettingsQuotaBucketsGroup()}
    </section>`;
  }

  function renderSettingsPluginsSection() {
    const payload = state.settingsPayload || null;
    const plugins = (payload && Array.isArray(payload.plugins)) ? payload.plugins : [];
    const fallbackErr = (payload && payload.plugin_boot_fallback_error) ? String(payload.plugin_boot_fallback_error) : '';
    const hasPendingRestart = plugins.some((p) => p && p.pending_restart);

    const fallbackBannerHTML = fallbackErr
      ? `<div class="settings-warn-banner" role="alert" data-plugin-fallback-banner="1">${ico('alert', 14)}<span>${esc(tr('settings.plugins.fallback_banner', 'Plugin state could not be loaded from the server; showing the built-in catalog.', 'サーバーからプラグイン状態を取得できませんでした。組み込みのカタログを表示しています。'))} (${esc(fallbackErr)})</span></div>`
      : '';
    const pendingBannerHTML = hasPendingRestart
      ? `<div class="settings-info-banner" role="status" data-plugin-pending-banner="1">${ico('clock', 14)}<span>${esc(tr('settings.plugins.pending_banner', 'Some plugin changes take effect after the next daemon restart.', '一部のプラグイン変更は次回のデーモン再起動後に反映されます。'))}</span></div>`
      : '';

    const catOrder = ['provider', 'acp_adapter', 'models', 'workflow', 'environment', 'ops', 'extension', 'other'];
    const catFallbacks = {
      provider: ['Provider', 'プロバイダー'],
      acp_adapter: ['ACP adapter', 'ACP アダプター'],
      models: ['Models', 'モデル'],
      workflow: ['Workflow', 'ワークフロー'],
      environment: ['Environment', '環境・ワークスペース'],
      ops: ['Operations', '運用・連携'],
      extension: ['Extensions', '拡張機能'],
      other: ['Other', 'その他']
    };
    const catSet = new Set(catOrder);
    let bodyHTML = '';
    if (plugins.length === 0) {
      bodyHTML = `<div class="settings-group" data-settings-group="plugins">
        <div class="setting-row">
          <div class="setting-meta">
            <div class="setting-desc">${esc(tr('settings.plugins.empty', 'No plugins are installed.', 'インストールされているプラグインはありません。'))}</div>
          </div>
        </div>
      </div>`;
    } else {
      const grouped = Object.create(null);
      for (const cat of catOrder) grouped[cat] = [];
      for (const p of plugins) {
        if (!p || typeof p !== 'object') continue;
        const rawCat = String(p.category || '').trim().toLowerCase();
        const cat = catSet.has(rawCat) ? rawCat : 'other';
        grouped[cat].push(p);
      }

      bodyHTML = catOrder.map((cat) => {
        const items = grouped[cat];
        if (!items || items.length === 0) return '';
        const rowsHTML = items.map((p) => {
          const pid = String(p.id || '').trim();
          if (!pid) return '';
          const ver = String(p.version || '').trim();
          const desc = String(p.description || '').trim();
          const isSavedOn = typeof p.saved_enabled === 'boolean' ? p.saved_enabled : Boolean(p.enabled);
          const isBusy = Boolean(state.pluginToggleBusy && state.pluginToggleBusy[pid]);
          const pendingBadgeHTML = p.pending_restart
            ? `<span class="ops-badge ops-badge-yellow">${esc(tr('settings.plugins.pending_restart', 'Restart required', '再起動が必要'))}</span>`
            : '';

          const caps = [];
          if (Array.isArray(p.provided_engines) && p.provided_engines.length > 0) {
            caps.push(`${tr('settings.plugins.cap.engines', 'Engines', 'エンジン')}: ${p.provided_engines.join(', ')}`);
          }
          if (Number(p.provided_models_count || 0) > 0) {
            caps.push(`${tr('settings.plugins.cap.models', 'Models', 'モデル')}: ${Number(p.provided_models_count)}`);
          }
          if (Number(p.provided_buckets_count || 0) > 0) {
            caps.push(`${tr('settings.providers.quota_kicker', 'Quota', 'クォータ')}: ${Number(p.provided_buckets_count)}`);
          }
          if (Number(p.provided_presets_count || 0) > 0) {
            caps.push(`${tr('settings.plugins.cap.presets', 'Presets', 'プリセット')}: ${Number(p.provided_presets_count)}`);
          }
          if (Number(p.provided_jobs_count || 0) > 0) {
            caps.push(`${tr('settings.plugins.cap.jobs', 'Jobs', 'ジョブ')}: ${Number(p.provided_jobs_count)}`);
          }
          if (p.has_credentials) {
            caps.push(tr('settings.providers.credentials_kicker', 'Credentials', '認証情報'));
          }
          const capsHTML = caps.length > 0
            ? `<div class="settings-plugin-caps">${caps.map((cap) => `<span class="settings-cap-chip">${esc(cap)}</span>`).join('')}</div>`
            : '';

          return `<div class="setting-row settings-plugin-card" data-plugin-row="${esc(pid)}">
            <div class="setting-meta">
              <div class="setting-title">
                <span class="mono">${esc(pid)}</span>
                ${ver ? `<span class="ops-badge ops-badge-neutral mono">${esc(ver)}</span>` : ''}
                ${pendingBadgeHTML}
              </div>
              ${desc ? `<div class="setting-desc">${esc(desc)}</div>` : ''}
              ${capsHTML}
            </div>
            <div class="setting-ctrl">
              <button type="button" class="switch-btn${isSavedOn ? ' is-on' : ''}" role="switch" aria-checked="${isSavedOn ? 'true' : 'false'}" aria-label="${esc(tr('settings.plugins.toggle_aria', 'Enable {plugin}', '{plugin} を有効化', { plugin: pid }))}" data-action="settings-plugin-toggle" data-plugin-id="${esc(pid)}" data-saved-enabled="${isSavedOn ? '1' : '0'}"${isBusy ? ' disabled' : ''}><span class="switch-thumb"></span></button>
            </div>
          </div>`;
        }).filter(Boolean).join('');

        const catFallback = catFallbacks[cat] || [cat, cat];
        return `<div class="settings-group-kicker">${esc(tr(`settings.plugins.cat.${cat}`, catFallback[0], catFallback[1]))}</div>
          <div class="settings-group" data-settings-group="plugins-${esc(cat)}">${rowsHTML}</div>`;
      }).filter(Boolean).join('');
    }

    return `<section class="settings-section" id="settings-sec-plugins" aria-labelledby="settings-sec-plugins-heading">
      <div class="settings-section-head">
        <span class="settings-section-head-left">${ico('layers', 14)}<span id="settings-sec-plugins-heading">${esc(tr('settings.section.plugins_title', 'Plugins & Capabilities', 'プラグインと機能'))}</span></span>
      </div>
      <div class="setting-desc">${esc(tr('settings.section.plugins_desc', 'Enable or disable installed plugins and review the engines, models, roles, presets, tools, and knowledge each one contributes.', 'インストール済みプラグインの有効・無効を切り替え、各プラグインが提供するエンジン・モデル・ロール・プリセット・ツール・ナレッジを確認します。'))}</div>
      ${fallbackBannerHTML}
      ${pendingBannerHTML}
      ${bodyHTML}
    </section>`;
  }

  function renderSettingsView() {
    const host = el('settings-host');
    if (!host) return;
    const existingShell = typeof host.querySelector === 'function' ? host.querySelector('.settings-shell') : null;
    const existingNav = typeof host.querySelector === 'function' ? host.querySelector('.settings-nav') : null;
    const existingPane = typeof host.querySelector === 'function' ? host.querySelector('.settings-pane') : null;
    const existingContent = typeof host.querySelector === 'function' ? host.querySelector('.settings-content') : null;
    const prevPaneScrollTop = existingPane ? Number(existingPane.scrollTop || 0) : 0;
    const prevNavScrollTop = existingNav ? Number(existingNav.scrollTop || 0) : 0;
    const prevNavScrollLeft = existingNav ? Number(existingNav.scrollLeft || 0) : 0;
    const focusSpec = captureSettingsFocus(host);

    const s = state.settings || AceLab.DEFAULT_USER_SETTINGS || {};
    const activeSec = normalizeSettingsSection(state.settingsSection) || 'models';

    let saveCls = '';
    let saveText = '';
    if (state.settingsSaveState === 'saving') {
      saveCls = 'is-saving';
      saveText = tr('settings.status.saving', 'Saving…', '保存中…');
    } else if (state.settingsSaveState === 'saved') {
      saveCls = 'is-saved';
      saveText = tr('settings.status.saved', 'Saved', '保存済み');
    } else if (state.settingsSaveState === 'error') {
      saveCls = 'is-error';
      saveText = tr('settings.status.error', 'Save failed', '保存に失敗しました');
    }

    const errorBannerHTML = state.settingsSaveState === 'error'
      ? `<div class="settings-error-banner" role="alert">
          <span>${esc(state.settingsError || tr('settings.status.error', 'Save failed', '保存に失敗しました'))}</span>
          <button type="button" class="btn soft-red sm" data-action="settings-retry-save">${esc(tr('settings.status.retry', 'Retry', '再試行'))}</button>
        </div>`
      : '';

    const navHTML = SETTINGS_SECTIONS.map((sec) => {
      const isActive = activeSec === sec.id;
      return `<button type="button" class="settings-nav-btn${isActive ? ' active' : ''}" data-action="settings-nav" data-section="${esc(sec.id)}" aria-current="${isActive ? 'true' : 'false'}">
        ${ico(sec.icon, 16)}
        <span>${esc(tr(sec.labelKey, sec.id, sec.id))}</span>
      </button>`;
    }).join('');

    const payloadSlots = state.settingsPayload && Array.isArray(state.settingsPayload.feature_slots)
      ? state.settingsPayload.feature_slots
      : [];
    const slotMap = Object.create(null);
    for (const item of payloadSlots) {
      if (item && item.slot) slotMap[item.slot] = item;
    }
    const execModelRowsHTML = ['chat', 'flow_agent', 'architect'].map((slotName) =>
      renderSettingsModelRow(slotName, slotMap[slotName] || null)
    ).join('');
    const reviewModelRowsHTML = ['review', 'swarm_lens', 'swarm_anchor', 'visual_inspect', 'flow_selector'].map((slotName) =>
      renderSettingsModelRow(slotName, slotMap[slotName] || null)
    ).join('');
    const maintenanceModelRowsHTML = ['handoff', 'adjudicator', 'reflect', 'side_session', 'auto_title'].map((slotName) =>
      renderSettingsModelRow(slotName, slotMap[slotName] || null)
    ).join('');
    const reviewSwarmOn = s.review_swarm_enabled !== false;

    const themeSwatchesHTML = THEME_SWATCHES.map((theme) => {
      const checked = s.theme === theme.id;
      const dotsHTML = theme.colors.map((hex) =>
        `<span class="theme-swatch-chip" style="background:${hex};"></span>`
      ).join('');
      return `<button type="button" class="theme-swatch${checked ? ' active' : ''}" role="radio" aria-checked="${checked ? 'true' : 'false'}" data-action="settings-set-theme" data-theme="${esc(theme.id)}">
        <span class="theme-swatch-chips" aria-hidden="true">${dotsHTML}</span>
        <span class="theme-swatch-label">${esc(tr(`settings.theme.${theme.id}`, theme.id, theme.id))}</span>
      </button>`;
    }).join('');

    const fontScaleCtrl = renderSegmentedGroup('font_scale', s.font_scale || 'default', [
      { value: 'compact', label: tr('settings.font_scale.compact', 'Compact', 'コンパクト') },
      { value: 'default', label: tr('settings.font_scale.default', 'Default', '標準') },
      { value: 'comfortable', label: tr('settings.font_scale.comfortable', 'Comfortable', 'ゆったり') }
    ], tr('settings.font_scale.label', 'Font scale', '文字サイズ'));

    const uiLangCtrl = renderSegmentedGroup('ui_language', s.ui_language || 'auto', [
      { value: 'auto', label: tr('settings.ui_language.auto', 'Auto (Browser)', '自動 (ブラウザ設定)') },
      { value: 'en', label: tr('settings.ui_language.en', 'English', 'English') },
      { value: 'ja', label: tr('settings.ui_language.ja', '日本語', '日本語') }
    ], tr('settings.ui_language.label', 'Interface language', '表示言語'));

    const agentLangCtrl = renderSegmentedGroup('agent_language', s.agent_language || 'default', [
      { value: 'default', label: tr('settings.agent_language.default', 'Default (Model / Prompt)', '既定 (モデル・プロンプト任せ)') },
      { value: 'en', label: tr('settings.agent_language.en', 'English', '英語') },
      { value: 'ja', label: tr('settings.agent_language.ja', 'Japanese', '日本語') }
    ], tr('settings.agent_language.label', 'Agent response language', 'エージェントの応答言語'));

    const sys = (state.settingsPayload && state.settingsPayload.system_info) || null;
    const defWarm = (sys && typeof sys.default_max_warm_workers === 'number' && sys.default_max_warm_workers > 0)
      ? sys.default_max_warm_workers
      : 3;
    const defLight = (sys && typeof sys.default_light_concurrency === 'number' && sys.default_light_concurrency > 0)
      ? sys.default_light_concurrency
      : 4;
    const defHeavy = (sys && typeof sys.default_heavy_concurrency === 'number' && sys.default_heavy_concurrency > 0)
      ? sys.default_heavy_concurrency
      : 1;
    const concurrencyRowsHTML = [
      renderConcurrencyRow(
        'max_warm_workers',
        tr('settings.concurrency.max_warm.label', 'Max warm workers', '最大ウォームワーカー数'),
        tr('settings.concurrency.max_warm.desc', 'Maximum number of ACP agent workers kept warm in parallel (1–16).', '並列に常駐させる ACP ワーカーの最大数 (1〜16)。'),
        Number(s.max_warm_workers || 0),
        defWarm,
        1,
        16
      ),
      renderConcurrencyRow(
        'light_concurrency',
        tr('settings.concurrency.light.label', 'Light exec concurrency', '軽量実行の同時実行数'),
        tr('settings.concurrency.light.desc', 'Maximum parallel light-class verification and shell commands (1–16).', 'light クラスの検証・コマンドを同時に実行できる最大数 (1〜16)。'),
        Number(s.light_concurrency || 0),
        defLight,
        1,
        16
      ),
      renderConcurrencyRow(
        'heavy_concurrency',
        tr('settings.concurrency.heavy.label', 'Heavy exec concurrency', '重量実行の同時実行数'),
        tr('settings.concurrency.heavy.desc', 'Maximum parallel heavy builds and test suites (1–4).', 'heavy クラスのビルド・テストを同時に実行できる最大数 (1〜4)。'),
        Number(s.heavy_concurrency || 0),
        defHeavy,
        1,
        4
      )
    ].join('');

    const defFlowSessionRet = (sys && typeof sys.default_flow_session_retention_hours === 'number' && sys.default_flow_session_retention_hours > 0)
      ? Math.trunc(sys.default_flow_session_retention_hours)
      : 72;
    const defFlowNodeRet = (sys && typeof sys.default_flow_node_retention_hours === 'number' && sys.default_flow_node_retention_hours > 0)
      ? Math.trunc(sys.default_flow_node_retention_hours)
      : 168;
    const defFlowAutoDismiss = (sys && typeof sys.default_flow_node_auto_dismiss_hours === 'number' && sys.default_flow_node_auto_dismiss_hours > 0)
      ? Math.trunc(sys.default_flow_node_auto_dismiss_hours)
      : 24;
    const defSessionAutoArchive = (sys && typeof sys.default_session_auto_archive_hours === 'number' && sys.default_session_auto_archive_hours >= 0)
      ? Math.trunc(sys.default_session_auto_archive_hours)
      : 0;
    const defArchivedSessionRet = (sys && typeof sys.default_archived_session_retention_hours === 'number' && sys.default_archived_session_retention_hours >= 0)
      ? Math.trunc(sys.default_archived_session_retention_hours)
      : 0;
    const defSwarmRet = (sys && typeof sys.default_swarm_retention_hours === 'number' && sys.default_swarm_retention_hours > 0)
      ? Math.trunc(sys.default_swarm_retention_hours)
      : 168;
    const defSwarmMaxRuns = (sys && typeof sys.default_swarm_max_retained_runs === 'number' && sys.default_swarm_max_retained_runs > 0)
      ? Math.trunc(sys.default_swarm_max_retained_runs)
      : 10;
    const defBlobGCGrace = (sys && typeof sys.default_blob_gc_grace_hours === 'number' && sys.default_blob_gc_grace_hours > 0)
      ? Math.trunc(sys.default_blob_gc_grace_hours)
      : 336;
    const defCheckpointRet = (sys && typeof sys.default_checkpoint_retention_hours === 'number' && sys.default_checkpoint_retention_hours > 0)
      ? Math.trunc(sys.default_checkpoint_retention_hours)
      : 168;
    const defCacheRet = (sys && typeof sys.default_cache_retention_hours === 'number' && sys.default_cache_retention_hours > 0)
      ? Math.trunc(sys.default_cache_retention_hours)
      : 168;
    const retentionRowsHTML = [
      renderRetentionRow(
        'session_auto_archive_hours',
        tr('settings.retention.session_auto_archive.label', 'Auto-archive idle chat sessions', 'アイドル状態のチャットセッションの自動アーカイブ'),
        tr('settings.retention.session_auto_archive.desc', 'Archive idle interactive chat sessions after this duration (0 disables, 1–8760h).', '操作のない対話チャットセッションをこの時間経過後に自動アーカイブします (0で無効、1〜8760時間)。'),
        Number(s.session_auto_archive_hours || 0),
        defSessionAutoArchive,
        0,
        8760,
        true
      ),
      renderRetentionRow(
        'archived_session_retention_hours',
        tr('settings.retention.archived_session.label', 'Auto-delete archived sessions', 'アーカイブ済みセッションの自動削除'),
        tr('settings.retention.archived_session.desc', 'Permanently delete archived sessions and their worktrees, scratch dirs, and checkpoint refs after this duration (0 disables, 1–8760h).', 'アーカイブ済みセッションとワークツリー・スクラッチ・チェックポイント参照をこの時間経過後に自動削除します (0で無効、1〜8760時間)。'),
        Number(s.archived_session_retention_hours || 0),
        defArchivedSessionRet,
        0,
        8760,
        true
      ),
      renderRetentionRow(
        'flow_session_retention_hours',
        tr('settings.retention.flow_session.label', 'Auto-delete flow worker sessions', 'フローワーカーセッションの自動削除'),
        tr('settings.retention.flow_session.desc', 'Delete finished flow worker sessions older than this duration (1–2160h).', '完了したフローワーカーセッションをこの時間経過後に自動削除します (1〜2160時間)。'),
        Number(s.flow_session_retention_hours || 0),
        defFlowSessionRet,
        1,
        2160,
        false
      ),
      renderRetentionRow(
        'flow_node_retention_hours',
        tr('settings.retention.flow_node.label', 'Auto-delete inactive flow nodes', '非アクティブなフローノードの自動削除'),
        tr('settings.retention.flow_node.desc', 'Prune inactive completed or failed flow nodes older than this duration (1–2160h).', '非アクティブな完了・失敗フローノードをこの時間経過後に自動削除します (1〜2160時間)。'),
        Number(s.flow_node_retention_hours || 0),
        defFlowNodeRet,
        1,
        2160,
        false
      ),
      renderRetentionRow(
        'flow_node_auto_dismiss_hours',
        tr('settings.retention.flow_auto_dismiss.label', 'Auto-dismiss failed/skipped flow nodes', '失敗・スキップ済みフローノードの自動確認'),
        tr('settings.retention.flow_auto_dismiss.desc', 'Automatically dismiss unresolved failed or skipped flow nodes after this duration (1–720h).', '未解決の失敗・スキップ済みフローノードをこの時間経過後に自動で確認済みにします (1〜720時間)。'),
        Number(s.flow_node_auto_dismiss_hours || 0),
        defFlowAutoDismiss,
        1,
        720,
        false
      ),
      renderRetentionRow(
        'swarm_retention_hours',
        tr('settings.retention.swarm.label', 'Auto-delete finished swarms', '完了済みスウォームの自動削除'),
        tr('settings.retention.swarm.desc', 'Delete terminal swarm runs and board entries older than this duration (1–2160h).', '終了したスウォーム実行とボード履歴をこの時間経過後に自動削除します (1〜2160時間)。'),
        Number(s.swarm_retention_hours || 0),
        defSwarmRet,
        1,
        2160,
        false
      ),
      renderRetentionRow(
        'swarm_max_retained_runs',
        tr('settings.retention.swarm_max_runs.label', 'Max retained finished swarms', '完了済みスウォームの最大保持件数'),
        tr('settings.retention.swarm_max_runs.desc', 'Keep at most this many finished swarm runs; older terminal runs are pruned automatically (1–500 runs).', '完了したスウォーム実行の最大保持件数。上限を超えた古い終了済み実行は自動で削除されます (1〜500件)。'),
        Number(s.swarm_max_retained_runs || 0),
        defSwarmMaxRuns,
        1,
        500,
        false
      ),
      renderRetentionRow(
        'blob_gc_grace_hours',
        tr('settings.retention.blob_gc.label', 'CAS blob garbage collection grace period', 'CAS ブロブの削除猶予期間'),
        tr('settings.retention.blob_gc.desc', 'Delete unreferenced blobs and orphaned blob files older than this duration (1–2160h).', '未参照の CAS ブロブや孤立ブロブファイルをこの時間経過後に自動削除します (1〜2160時間)。'),
        Number(s.blob_gc_grace_hours || 0),
        defBlobGCGrace,
        1,
        2160,
        false
      ),
      renderRetentionRow(
        'checkpoint_retention_hours',
        tr('settings.retention.checkpoint.label', 'Git checkpoint ref retention', 'Git チェックポイント参照の保持期間'),
        tr('settings.retention.checkpoint.desc', 'Prune shadow-index git checkpoint refs older than this duration (1–2160h).', 'シャドウインデックスの Git チェックポイント参照をこの時間経過後に整理します (1〜2160時間)。'),
        Number(s.checkpoint_retention_hours || 0),
        defCheckpointRet,
        1,
        2160,
        false
      ),
      renderRetentionRow(
        'cache_retention_hours',
        tr('settings.retention.cache.label', 'Build & runtime cache retention', 'ビルド・ランタイムキャッシュの保持期間'),
        tr('settings.retention.cache.desc', 'Prune Go build cache, configured cache directories, and orphaned scratch/runtime dirs older than this duration (1–2160h).', 'Go ビルドキャッシュ、設定済みキャッシュディレクトリ、孤立したスクラッチ/ランタイムをこの時間経過後に削除します (1〜2160時間)。'),
        Number(s.cache_retention_hours || 0),
        defCacheRet,
        1,
        2160,
        false
      ),
      `<div class="setting-row" data-retention-action="run-gc">
        <div class="setting-meta">
          <div class="setting-title">${esc(tr('settings.retention.run_gc.label', 'Storage cleanup', 'ストレージのクリーンアップ'))}</div>
          <div class="setting-desc">${esc(tr('settings.retention.run_gc.desc', 'Run CAS blob GC, checkpoint GC, build/runtime cache pruning, and SQLite WAL checkpoint immediately.', 'CAS ブロブ GC、チェックポイント整理、キャッシュ削除、SQLite WAL チェックポイントを今すぐ実行します。'))}</div>
        </div>
        <div class="setting-ctrl">
          <button type="button" class="btn ghost sm" id="settings-run-gc-btn" data-action="settings-run-gc"${settingsGCRunning ? ' disabled' : ''}>${esc(settingsGCRunning ? tr('settings.retention.run_gc.running', 'Cleaning…', 'クリーンアップ中…') : tr('settings.retention.run_gc.btn', 'Run cleanup now', '今すぐクリーンアップ'))}</button>
        </div>
      </div>`
    ].join('');

    const yesLabel = tr('settings.system.enabled', 'Enabled', '有効');
    const noLabel = tr('settings.system.disabled', 'Disabled', '無効');
    const attachedLabel = tr('settings.system.attached', 'Attached', '接続済み');
    const detachedLabel = tr('settings.system.not_attached', 'Not attached', '未接続');

    const sysItems = [
      {
        label: tr('settings.system.engines', 'Configured engines', '設定済みエンジン'),
        value: sys && typeof sys.engines_count === 'number' ? String(sys.engines_count) : '—'
      },
      {
        label: tr('settings.system.projects', 'Registered projects', '登録プロジェクト数'),
        value: sys && typeof sys.projects_count === 'number' ? String(sys.projects_count) : '—'
      },
      {
        label: tr('settings.system.quota_mode', 'Quota mode', 'クォータモード'),
        value: sys && sys.quota_mode ? String(sys.quota_mode) : '—'
      },
      {
        label: tr('settings.system.auth_enabled', 'Access token auth', 'トークン認証'),
        value: sys && typeof sys.auth_enabled === 'boolean' ? (sys.auth_enabled ? yesLabel : noLabel) : '—'
      },
      {
        label: tr('settings.system.archive_attached', 'Archive database', 'アーカイブ DB'),
        value: sys && typeof sys.archive_attached === 'boolean' ? (sys.archive_attached ? attachedLabel : detachedLabel) : '—'
      },
      {
        label: tr('settings.system.disallow_models', 'Disallowed model rules', '禁止モデルルール'),
        value: sys && typeof sys.disallow_models_count === 'number' ? String(sys.disallow_models_count) : '—'
      },
      {
        label: tr('settings.system.disk_free', 'Available disk space', 'ディスク空き容量'),
        value: state.settingsPayload && state.settingsPayload.storage && typeof state.settingsPayload.storage.disk_free_bytes === 'number' && state.settingsPayload.storage.disk_free_bytes > 0
          ? formatStorageBytes(state.settingsPayload.storage.disk_free_bytes)
          : '—'
      }
    ];
    const sysGridHTML = sysItems.map((item) => `<div class="settings-sys-item">
      <span class="settings-sys-label">${esc(item.label)}</span>
      <span class="settings-sys-val tabular">${esc(item.value)}</span>
    </div>`).join('');

    const resetArmed = Boolean(state.settingsResetArmedUntil && Date.now() < state.settingsResetArmedUntil);
    const resetAnnounce = resetArmed
      ? tr('settings.reset.armed_announce', 'Reset armed. Click Confirm reset within 3 seconds to reset all settings, or press Escape to cancel.', 'リセット確認待ちです。3秒以内に「リセットを確定」を押すと初期化されます。Escape でキャンセルできます。')
      : '';

    const navAriaLabel = tr('settings.nav_aria', 'Settings sections', '設定セクション');
    const contentInnerHTML = `
          <div class="settings-head">
            <div class="settings-title">${esc(tr('settings.title', 'Settings', '設定'))}</div>
            <span class="settings-save-status ${saveCls}" role="status" aria-live="polite">${esc(saveText)}</span>
          </div>
          ${errorBannerHTML}
          ${renderSettingsWorkbenchStrip(s)}

          <section class="settings-section" id="settings-sec-models" aria-labelledby="settings-sec-models-heading">
            <div class="settings-section-head">
              <span class="settings-section-head-left">${ico('cpu', 14)}<span id="settings-sec-models-heading">${esc(tr('settings.section.models_title', 'Models & Features', 'モデルと機能'))}</span></span>
            </div>
            <div class="setting-desc">${esc(tr('settings.models_scope', 'Applies to new sessions, unsent drafts, and upcoming runs. Active sessions keep their current model.', '新しいセッション、未送信の下書き、次回以降の実行に適用されます。進行中のセッションは現在のモデルを維持します。'))}</div>
            <div class="settings-group-kicker">${esc(tr('settings.models.group_execution', 'Execution slots', '実行スロット'))}</div>
            <div class="settings-group">${execModelRowsHTML}</div>
            <div class="settings-group-kicker">${esc(tr('settings.models.group_review', 'Review & analysis slots', 'レビュー・分析スロット'))}</div>
            <div class="settings-group">
              ${reviewModelRowsHTML}
              <div class="setting-row" data-review-swarm-row="1">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.review_swarm_enabled.label', 'Enable review swarm', 'レビュースウォームを有効化'))}</div>
                  <div class="setting-desc">${esc(tr('settings.review_swarm_enabled.desc', 'Allow multi-lens review swarms to run for review gates.', 'レビューゲートでマルチレンズのレビュースウォームを実行できるようにします。'))}</div>
                </div>
                <div class="setting-ctrl">
                  <button type="button" class="switch-btn${reviewSwarmOn ? ' is-on' : ''}" role="switch" aria-checked="${reviewSwarmOn ? 'true' : 'false'}" aria-label="${esc(tr('settings.review_swarm_enabled.label', 'Enable review swarm', 'レビュースウォームを有効化'))}" data-action="settings-toggle-field" data-field="review_swarm_enabled"><span class="switch-thumb"></span></button>
                </div>
              </div>
              ${renderGlobalSwarmRoundsRow(
                'plan_swarm_review_rounds',
                'settings.swarm_rounds.plan.label',
                'Plan Swarm review rounds',
                '計画スウォームのレビュー回数',
                'settings.swarm_rounds.plan.desc',
                'Review rounds for planning Swarms. Stops early when 0 actionable findings remain. 0 skips review, -1 repeats until 0 findings.',
                '計画スウォームのレビュー回数。指摘が0件になった時点で早期終了します。0でスキップ、-1で指摘0まで無制限。'
              )}
              ${renderGlobalSwarmRoundsRow(
                'impl_swarm_review_rounds',
                'settings.swarm_rounds.impl.label',
                'Implementation Swarm review rounds',
                '実装スウォームのレビュー回数',
                'settings.swarm_rounds.impl.desc',
                'Review rounds for implementation Swarms. Stops early when 0 actionable findings remain. 0 skips review, -1 repeats until 0 findings.',
                '実装スウォームのレビュー回数。指摘が0件になった時点で早期終了します。0でスキップ、-1で指摘0まで無制限。'
              )}
            </div>
            <div class="settings-group-kicker">${esc(tr('settings.models.group_maintenance', 'Maintenance & learning slots', 'メンテナンス・学習スロット'))}</div>
            <div class="settings-group">${maintenanceModelRowsHTML}</div>
          </section>

          ${renderSettingsProvidersSection()}

          ${renderSettingsPluginsSection()}

          ${renderSettingsBehaviorSection(s)}

          <section class="settings-section" id="settings-sec-appearance" aria-labelledby="settings-sec-appearance-heading">
            <div class="settings-section-head">
              <span class="settings-section-head-left">${ico('palette', 14)}<span id="settings-sec-appearance-heading">${esc(tr('settings.section.appearance_title', 'Appearance & Language', '外観と言語'))}</span></span>
            </div>
            <div class="settings-group">
              <div class="setting-row is-stacked">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.theme.label', 'Color theme', 'テーマ'))}</div>
                  <div class="setting-desc">${esc(tr('settings.theme.desc', 'Color palette applied across the entire workspace.', 'ワークスペース全体に適用されるカラーパレット。'))}</div>
                </div>
                <div class="theme-grid" role="radiogroup" aria-label="${esc(tr('settings.theme.label', 'Color theme', 'テーマ'))}">${themeSwatchesHTML}</div>
              </div>
              <div class="setting-row">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.font_scale.label', 'Font scale', '文字サイズ'))}</div>
                  <div class="setting-desc">${esc(tr('settings.font_scale.desc', 'Adjust interface text density.', 'UI の文字サイズと情報密度を調整します。'))}</div>
                </div>
                <div class="setting-ctrl">${fontScaleCtrl}</div>
              </div>
              <div class="setting-row">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.code_wrap.label', 'Wrap long code lines', '長いコード行を折り返す'))}</div>
                  <div class="setting-desc">${esc(tr('settings.code_wrap.desc', 'Soft-wrap long lines in code blocks and diffs instead of horizontal scrolling.', 'コードブロックや差分で横スクロールせずに長い行を折り返します。'))}</div>
                </div>
                <div class="setting-ctrl">
                  <button type="button" class="switch-btn${s.code_wrap ? ' is-on' : ''}" role="switch" aria-checked="${s.code_wrap ? 'true' : 'false'}" aria-label="${esc(tr('settings.code_wrap.label', 'Wrap long code lines', '長いコード行を折り返す'))}" data-action="settings-toggle-field" data-field="code_wrap"><span class="switch-thumb"></span></button>
                </div>
              </div>
              <div class="setting-row">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.ui_language.label', 'UI Language', '表示言語'))}</div>
                  <div class="setting-desc">${esc(tr('settings.ui_language.desc', 'Language used for menus, buttons, and labels.', 'メニューやボタン、ラベルの表示言語。'))}</div>
                </div>
                <div class="setting-ctrl">${uiLangCtrl}</div>
              </div>
              <div class="setting-row">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.agent_language.label', 'Agent response language', 'エージェントの応答言語'))}</div>
                  <div class="setting-desc">${esc(tr('settings.agent_language.scope_desc', 'Applies to interactive chat prose; code, commits, and autonomous Flow workers stay unaffected.', '対話チャットの応答本文に適用されます。コード・コミット・自律フローワーカーには影響しません。'))}</div>
                </div>
                <div class="setting-ctrl">${agentLangCtrl}</div>
              </div>
            </div>
          </section>

          <section class="settings-section" id="settings-sec-runtime" aria-labelledby="settings-sec-runtime-heading">
            <div class="settings-section-head">
              <span class="settings-section-head-left">${ico('settings', 14)}<span id="settings-sec-runtime-heading">${esc(tr('settings.section.runtime_title', 'Runtime & System', 'ランタイムとシステム'))}</span></span>
            </div>
            <div class="setting-desc">${esc(tr('settings.concurrency.group_title', 'Worker & Execution Concurrency', 'ワーカーと実行の同時実行数'))}</div>
            <div class="settings-group">${concurrencyRowsHTML}</div>
            <div class="setting-desc">${esc(tr('settings.retention.group_title', 'Retention & Auto-Cleanup', '保持期間と自動クリーンアップ'))}</div>
            <div class="settings-group">${retentionRowsHTML}</div>
            ${renderSettingsLearningGroup(s)}
            ${renderSettingsPasskeysGroup()}
            <div class="settings-group">
              <div class="settings-sys-grid">${sysGridHTML}</div>
              <div class="setting-row">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.system.ops_title', 'Operations & Inspector', '運用・インスペクタ'))}</div>
                  <div class="setting-desc">${esc(tr('settings.section.runtime_desc', 'Inspect daemon runtime details and catalog size, and reset all saved preferences.', 'デーモンのランタイム情報やカタログ件数を確認し、保存済み設定を初期化します。'))}</div>
                </div>
                <div class="setting-ctrl">
                  <button type="button" class="btn ghost sm" data-action="settings-open-profiles">${esc(tr('settings.system.open_profiles', 'Open Model Profiles', 'モデルプロファイルを開く'))}</button>
                  <button type="button" class="btn ghost sm" data-action="settings-open-tasks">${esc(tr('settings.system.open_tasks', 'Open Scheduled Tasks', '定期タスクを開く'))}</button>
                </div>
              </div>
              <div class="setting-row">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.reset.title', 'Reset settings', '設定のリセット'))}</div>
                  <div class="setting-desc">${esc(tr('settings.reset.desc', 'Restore all UI preferences and model overrides to factory defaults.', 'すべてのUI設定とモデル上書きを初期値に戻します。'))}</div>
                  <div class="setting-provenance">${esc(tr('settings.reset.creds_preserved', 'Provider API keys stored on the server are kept.', 'サーバーに保存されたプロバイダーの API キーは保持されます。'))}</div>
                </div>
                <div class="setting-ctrl">
                  <button type="button" class="btn ${resetArmed ? 'soft-red' : 'ghost'} sm" id="settings-reset-all-btn" data-action="settings-reset-all" data-armed="${resetArmed ? '1' : '0'}">${esc(resetArmed ? tr('settings.reset.confirm', 'Confirm reset', 'リセットを確定') : tr('settings.reset.arm', 'Reset all settings', 'すべての設定をリセット'))}</button>
                  <span class="sr-only" id="settings-reset-live" aria-live="assertive">${esc(resetAnnounce)}</span>
                </div>
              </div>
            </div>
          </section>`;

    if (existingShell && existingNav && existingPane && existingContent) {
      if (typeof existingNav.setAttribute === 'function') {
        existingNav.setAttribute('aria-label', navAriaLabel);
      }
      existingNav.innerHTML = navHTML;
      existingContent.innerHTML = contentInnerHTML;
    } else {
      host.innerHTML = `<div class="settings-shell">
      <nav class="settings-nav" aria-label="${esc(navAriaLabel)}">
        ${navHTML}
      </nav>
      <div class="settings-pane">
        <div class="settings-content">${contentInnerHTML}
        </div>
      </div>
    </div>`;
    }

    syncCredentialInputValues(host);

    const nextPane = existingPane || (typeof host.querySelector === 'function' ? host.querySelector('.settings-pane') : null);
    const nextNav = existingNav || (typeof host.querySelector === 'function' ? host.querySelector('.settings-nav') : null);
    let resumeSection = '';
    if (pendingSettingsScroll && Date.now() < pendingSettingsScroll.until && pendingSettingsScroll.section) {
      const targetInfo = computeSettingsSectionTarget(pendingSettingsScroll.section);
      if (targetInfo && targetInfo.pane === nextPane) {
        const maxScroll = (nextPane && nextPane.scrollHeight > 0 && nextPane.clientHeight > 0)
          ? Math.max(0, nextPane.scrollHeight - nextPane.clientHeight)
          : null;
        const effectiveTop = maxScroll !== null ? Math.min(targetInfo.nextTop, maxScroll) : targetInfo.nextTop;
        if (Math.abs(prevPaneScrollTop - effectiveTop) > 1) {
          resumeSection = pendingSettingsScroll.section;
        } else {
          pendingSettingsScroll = null;
        }
      } else {
        pendingSettingsScroll = null;
      }
    } else if (pendingSettingsScroll) {
      pendingSettingsScroll = null;
    }

    if (!resumeSection && nextPane) nextPane.scrollTop = prevPaneScrollTop;
    if (nextNav) {
      nextNav.scrollTop = prevNavScrollTop;
      nextNav.scrollLeft = prevNavScrollLeft;
    }
    if (focusSpec) {
      restoreSettingsFocus(host, focusSpec);
      if (!resumeSection && nextPane) nextPane.scrollTop = prevPaneScrollTop;
      if (nextNav) {
        nextNav.scrollTop = prevNavScrollTop;
        nextNav.scrollLeft = prevNavScrollLeft;
      }
    }
    if (resumeSection) {
      scrollToSettingsSection(resumeSection);
    }
    if (settingsPendingFlushTimer !== null) {
      clearTimeout(settingsPendingFlushTimer);
      settingsPendingFlushTimer = null;
    }
    state.settingsPendingRender = false;
  }



  function findSettingsSlotView(slotName) {
    const slots = state.settingsPayload && Array.isArray(state.settingsPayload.feature_slots)
      ? state.settingsPayload.feature_slots
      : [];
    return slots.find((s) => s && s.slot === slotName) || null;
  }

  function currentSlotBinding(slotName) {
    const slotView = findSettingsSlotView(slotName);
    const localOv = state.settings && state.settings.feature_models && state.settings.feature_models[slotName];
    if (localOv && localOv.model) {
      return {
        engine_id: localOv.engine || (slotView && slotView.effective && slotView.effective.engine_id) || '',
        model_id: localOv.model,
        behavior_profile_id: localOv.behavior_profile || (slotView && slotView.effective && slotView.effective.behavior_profile_id) || '',
        effort: localOv.effort || ''
      };
    }
    if (slotView && slotView.effective && slotView.effective.model_id) {
      return {
        engine_id: slotView.effective.engine_id || '',
        model_id: slotView.effective.model_id || '',
        behavior_profile_id: slotView.effective.behavior_profile_id || '',
        effort: slotView.effective.effort || ''
      };
    }
    if (slotView && slotView.baseline && slotView.baseline.model_id) {
      return {
        engine_id: slotView.baseline.engine_id || '',
        model_id: slotView.baseline.model_id || '',
        behavior_profile_id: slotView.baseline.behavior_profile_id || '',
        effort: slotView.baseline.effort || ''
      };
    }
    return { engine_id: '', model_id: '', behavior_profile_id: '', effort: '' };
  }

  function buildSlotOverridePayload(slotName, updates) {
    const slotView = findSettingsSlotView(slotName);
    const localOv = (state.settings && state.settings.feature_models && state.settings.feature_models[slotName]) || null;
    const fbState = currentSlotFallbackState(slotName, slotView);

    let engine = (localOv && localOv.model) ? (localOv.engine || '') : '';
    let model = (localOv && localOv.model) ? localOv.model : '';
    let behaviorProfile = (localOv && localOv.model) ? (localOv.behavior_profile || '') : '';
    let effort = localOv ? (localOv.effort || '') : '';
    let noFallback = Boolean(fbState.no_fallback);
    let fallbacks = fbState.fallbacks.map((fb) => ({
      engine: fb.engine_id || '',
      model: fb.model_id || '',
      behavior_profile: fb.behavior_profile_id || '',
      effort: fb.effort || ''
    }));

    if (updates) {
      if (Object.prototype.hasOwnProperty.call(updates, 'engine')) engine = updates.engine || '';
      if (Object.prototype.hasOwnProperty.call(updates, 'model')) model = updates.model || '';
      if (Object.prototype.hasOwnProperty.call(updates, 'behavior_profile')) behaviorProfile = updates.behavior_profile || '';
      if (Object.prototype.hasOwnProperty.call(updates, 'effort')) effort = updates.effort || '';
      if (Object.prototype.hasOwnProperty.call(updates, 'no_fallback')) noFallback = Boolean(updates.no_fallback);
      if (Object.prototype.hasOwnProperty.call(updates, 'fallbacks')) fallbacks = Array.isArray(updates.fallbacks) ? updates.fallbacks : [];
    }

    if (noFallback) {
      fallbacks = [];
    } else {
      const effPrimary = model
        ? { engine, model, effort }
        : {
          engine: (slotView && slotView.baseline && slotView.baseline.engine_id) || '',
          model: (slotView && slotView.baseline && slotView.baseline.model_id) || '',
          effort: effort || (slotView && slotView.baseline && slotView.baseline.effort) || ''
        };
      const deduped = [];
      const seen = new Set();
      if (effPrimary.model) {
        seen.add(`${effPrimary.engine}\0${effPrimary.model}\0${effPrimary.effort}`);
      }
      for (const fb of fallbacks) {
        if (!fb || !String(fb.model || '').trim()) continue;
        const k = `${fb.engine || ''}\0${fb.model}\0${fb.effort || ''}`;
        if (seen.has(k)) continue;
        seen.add(k);
        deduped.push({
          engine: fb.engine || '',
          model: fb.model,
          behavior_profile: fb.behavior_profile || '',
          effort: fb.effort || ''
        });
        if (deduped.length >= MAX_FEATURE_FALLBACKS) break;
      }
      fallbacks = deduped;
    }

    if (!model && !effort && !noFallback && fallbacks.length === 0) {
      return null;
    }
    const payload = {
      engine: model ? engine : '',
      model,
      behavior_profile: model ? behaviorProfile : '',
      effort
    };
    if (noFallback) payload.no_fallback = true;
    if (fallbacks.length > 0) payload.fallbacks = fallbacks;
    return payload;
  }

  function renderModelMenuRows(choices, opts) {
    const {
      action, slotName, extraAttrs, isSelectedFn, emptyKey, emptyEn, emptyJa
    } = opts;
    if (!choices || choices.length === 0) {
      return `<div class="sb-empty">${esc(tr(emptyKey, emptyEn, emptyJa))}</div>`;
    }
    return choices.map((m) => {
      const same = typeof isSelectedFn === 'function' && isSelectedFn(m);
      const primaryLabel = m.display_name || m.model_id;
      const metaParts = [];
      if (m.display_name && m.display_name !== m.model_id) metaParts.push(m.model_id);
      if (m.engine_id) metaParts.push(m.engine_id);
      const capParts = [];
      if (m.vision) capParts.push(`<span class="menu-item-meta">${esc('Vision')}</span>`);
      if (m.steer) capParts.push(`<span class="menu-item-meta">${esc('Steer')}</span>`);
      if (m.read_only) capParts.push(`<span class="ops-badge ops-badge-blue">${esc(tr('settings.slot.readonly_badge', 'Read-only', '読み取り専用'))}</span>`);
      const subChunks = [];
      if (metaParts.length) subChunks.push(`<span>${esc(metaParts.join(' · '))}</span>`);
      if (capParts.length) subChunks.push(capParts.join(' · '));
      const subHTML = subChunks.length ? `<span class="menu-item-sub">${subChunks.join(' · ')}</span>` : '';
      return `<button type="button" class="menu-item" data-action="${esc(action)}" data-slot="${esc(slotName)}"${extraAttrs || ''} data-model-id="${esc(m.model_id)}" data-engine-id="${esc(m.engine_id || '')}" data-profile-id="${esc(m.behavior_profile_id || '')}" data-default-effort="${esc(m.default_effort || '')}">
        <span class="menu-item-col">
          <span><strong>${esc(primaryLabel)}</strong></span>
          ${subHTML}
        </span>
        ${same ? `<span class="menu-badge-ok">${ico('check', 16)}</span>` : ''}
      </button>`;
    }).join('');
  }

  function openSettingsModelPopover(slotName, anchorEl) {
    if (!VALID_FEATURE_SLOTS.has(slotName) || typeof AceLab.openPopover !== 'function') return;
    const slotView = findSettingsSlotView(slotName);
    const localOv = (state.settings && state.settings.feature_models && state.settings.feature_models[slotName]) || null;
    const isPrimaryOverridden = Boolean(
      (slotView && typeof slotView.primary_overridden === 'boolean' ? slotView.primary_overridden : (slotView && slotView.overridden && !slotView.no_fallback && !(Array.isArray(slotView.fallbacks) && slotView.fallbacks.length > 0))) ||
      (localOv && localOv.model)
    );
    const cur = currentSlotBinding(slotName);
    const base = (slotView && slotView.baseline) || {};
    const baseLabel = base.display_name || base.model_id || '';
    const choices = settingsAvailableModelsForSlot(slotName);

    const defaultRow = `<button type="button" class="menu-item" data-action="settings-select-primary-default" data-slot="${esc(slotName)}">
      <span class="menu-item-col">
        <span><strong>${esc(tr('settings.slot.use_config_default', 'Config default', '設定ファイルの既定値'))}</strong></span>
        ${baseLabel ? `<span class="menu-item-sub">${esc(baseLabel)}</span>` : ''}
      </span>
      ${!isPrimaryOverridden ? `<span class="menu-badge-ok">${ico('check', 16)}</span>` : ''}
    </button>`;

    const modelRows = renderModelMenuRows(choices, {
      action: 'settings-select-model',
      slotName,
      isSelectedFn: (m) => isPrimaryOverridden && m.model_id === cur.model_id && (!cur.engine_id || !m.engine_id || m.engine_id === cur.engine_id),
      emptyKey: VISION_REQUIRED_SLOTS.has(slotName) ? 'settings.slot.no_vision_models' : 'settings.slot.no_models',
      emptyEn: VISION_REQUIRED_SLOTS.has(slotName) ? 'No vision-capable models available in catalog.' : 'No models available in catalog.',
      emptyJa: VISION_REQUIRED_SLOTS.has(slotName) ? 'ビジョン対応モデルがカタログにありません。' : '利用可能なモデルがカタログにありません。'
    });

    const html = `<div class="menu-section-label">${esc(tr('settings.slot.model_label', 'Model', 'モデル'))}</div>${defaultRow}<div class="menu-sep"></div>${modelRows}`;
    AceLab.openPopover(`settings-model-${slotName}`, html, { anchorEl, placement: 'bottom-end', width: 320 });
  }

  function openSettingsEffortPopover(slotName, anchorEl) {
    if (!VALID_FEATURE_SLOTS.has(slotName) || typeof AceLab.openPopover !== 'function') return;
    const cur = currentSlotBinding(slotName);
    const choice = typeof AceLab.findSettingsModelChoice === 'function'
      ? AceLab.findSettingsModelChoice(cur.model_id, cur.engine_id, slotName)
      : (typeof AceLab.findModelChoice === 'function' ? AceLab.findModelChoice(cur.model_id, cur.engine_id) : null);
    if (!choice || !Array.isArray(choice.efforts) || choice.efforts.length === 0) return;
    const curEffort = typeof AceLab.resolveEffortForModel === 'function'
      ? AceLab.resolveEffortForModel(choice, cur.effort || '')
      : (cur.effort || '');
    const fmt = typeof AceLab.formatEffortLabel === 'function' ? AceLab.formatEffortLabel : (e) => e;
    const rows = choice.efforts.map((eff) => {
      const same = eff === curEffort;
      return `<button type="button" class="menu-item" data-action="settings-select-effort" data-slot="${esc(slotName)}" data-effort="${esc(eff)}">
        <span class="menu-item-left"><span>${esc(fmt(eff) || eff)}</span></span>
        ${same ? `<span class="menu-badge-ok">${ico('check', 16)}</span>` : ''}
      </button>`;
    }).join('');
    const html = `<div class="menu-section-label">${esc(tr('settings.slot.effort_label', 'Reasoning effort', '推論強度'))}</div>${rows}`;
    AceLab.openPopover(`settings-effort-${slotName}`, html, { anchorEl, placement: 'bottom-end', width: 204 });
  }

  function openSettingsFallbackPopover(slotName, fbIdx, anchorEl) {
    if (!VALID_FEATURE_SLOTS.has(slotName) || typeof AceLab.openPopover !== 'function') return;
    const idx = Number(fbIdx);
    if (!Number.isInteger(idx) || idx < 0 || idx >= MAX_FEATURE_FALLBACKS) return;
    const slotView = findSettingsSlotView(slotName);
    const curPrimary = currentSlotBinding(slotName);
    const fbState = currentSlotFallbackState(slotName, slotView);
    const curFB = fbState.fallbacks[idx] || null;
    const otherFB = fbState.fallbacks[idx === 0 ? 1 : 0] || null;
    const isNoFallbackSelected = !curFB;

    const noFBRow = `<button type="button" class="menu-item" data-action="settings-select-no-fallback" data-slot="${esc(slotName)}" data-fallback-index="${idx}">
      <span class="menu-item-col">
        <span><strong>${esc(tr('settings.slot.no_fallback', 'Do not fallback', 'フォールバックしない'))}</strong></span>
        ${idx === 0 ? `<span class="menu-item-sub">${esc(tr('settings.slot.no_fallback_desc', 'Stay on primary model without falling back to another model.', '別モデルへフォールバックせずプライマリのみを使用します。'))}</span>` : ''}
      </span>
      ${isNoFallbackSelected ? `<span class="menu-badge-ok">${ico('check', 16)}</span>` : ''}
    </button>`;

    const allChoices = settingsAvailableModelsForSlot(slotName);
    const eligible = allChoices.filter((m) => {
      if (curFB && m.model_id === curFB.model_id && (!curFB.engine_id || !m.engine_id || m.engine_id === curFB.engine_id)) {
        return true;
      }
      const sameAsPrimary = curPrimary && m.model_id === curPrimary.model_id && (!curPrimary.engine_id || !m.engine_id || m.engine_id === curPrimary.engine_id);
      if (sameAsPrimary) return false;
      const sameAsOther = otherFB && m.model_id === otherFB.model_id && (!otherFB.engine_id || !m.engine_id || m.engine_id === otherFB.engine_id);
      if (sameAsOther) return false;
      return true;
    });

    const modelRows = renderModelMenuRows(eligible, {
      action: 'settings-select-fallback',
      slotName,
      extraAttrs: ` data-fallback-index="${idx}"`,
      isSelectedFn: (m) => Boolean(curFB && m.model_id === curFB.model_id && (!curFB.engine_id || !m.engine_id || m.engine_id === curFB.engine_id)),
      emptyKey: VISION_REQUIRED_SLOTS.has(slotName) ? 'settings.slot.no_vision_models' : 'settings.slot.no_models',
      emptyEn: VISION_REQUIRED_SLOTS.has(slotName) ? 'No vision-capable models available in catalog.' : 'No models available in catalog.',
      emptyJa: VISION_REQUIRED_SLOTS.has(slotName) ? 'ビジョン対応モデルがカタログにありません。' : '利用可能なモデルがカタログにありません。'
    });

    const title = idx === 0
      ? tr('settings.slot.fallback_1_label', 'Fallback 1', 'フォールバック 1')
      : tr('settings.slot.fallback_2_label', 'Fallback 2', 'フォールバック 2');
    const html = `<div class="menu-section-label">${esc(title)}</div>${noFBRow}<div class="menu-sep"></div>${modelRows}`;
    AceLab.openPopover(`settings-fallback-${slotName}-${idx}`, html, { anchorEl, placement: 'bottom-end', width: 320 });
  }

  function openSettingsFallbackEffortPopover(slotName, fbIdx, anchorEl) {
    if (!VALID_FEATURE_SLOTS.has(slotName) || typeof AceLab.openPopover !== 'function') return;
    const idx = Number(fbIdx);
    if (!Number.isInteger(idx) || idx < 0 || idx >= MAX_FEATURE_FALLBACKS) return;
    const slotView = findSettingsSlotView(slotName);
    const fbState = currentSlotFallbackState(slotName, slotView);
    const curFB = fbState.fallbacks[idx] || null;
    if (!curFB || !curFB.model_id) return;
    const choice = findSettingsModelChoice(curFB.model_id, curFB.engine_id, slotName);
    if (!choice || !Array.isArray(choice.efforts) || choice.efforts.length === 0) return;
    const curEffort = typeof AceLab.resolveEffortForModel === 'function'
      ? AceLab.resolveEffortForModel(choice, curFB.effort || '')
      : (curFB.effort || '');
    const fmt = typeof AceLab.formatEffortLabel === 'function' ? AceLab.formatEffortLabel : (e) => e;
    const rows = choice.efforts.map((eff) => {
      const same = eff === curEffort;
      return `<button type="button" class="menu-item" data-action="settings-select-fallback-effort" data-slot="${esc(slotName)}" data-fallback-index="${idx}" data-effort="${esc(eff)}">
        <span class="menu-item-left"><span>${esc(fmt(eff) || eff)}</span></span>
        ${same ? `<span class="menu-badge-ok">${ico('check', 16)}</span>` : ''}
      </button>`;
    }).join('');
    const html = `<div class="menu-section-label">${esc(tr('settings.slot.effort_label', 'Reasoning effort', '推論強度'))}</div>${rows}`;
    AceLab.openPopover(`settings-fallback-effort-${slotName}-${idx}`, html, { anchorEl, placement: 'bottom-end', width: 204 });
  }



  function findCredentialEntry(eid) {
    const list = state.settingsPayload && Array.isArray(state.settingsPayload.engine_credentials)
      ? state.settingsPayload.engine_credentials
      : [];
    return list.find((c) => c && c.engine_id === eid) || null;
  }

  function providerDisplayName(eid) {
    const entry = findCredentialEntry(eid);
    return (entry && entry.display_name) ? String(entry.display_name) : String(eid || '');
  }

  function upsertCredentialEntry(eid, updated) {
    if (!updated || typeof updated !== 'object') return;
    const targetId = String(updated.engine_id || eid || '').trim();
    if (!targetId) return;
    if (!state.settingsPayload || typeof state.settingsPayload !== 'object') return;
    if (!Array.isArray(state.settingsPayload.engine_credentials)) {
      state.settingsPayload.engine_credentials = [updated];
      return;
    }
    const idx = state.settingsPayload.engine_credentials.findIndex((c) => c && c.engine_id === targetId);
    if (idx >= 0) {
      state.settingsPayload.engine_credentials[idx] = updated;
    } else {
      state.settingsPayload.engine_credentials.push(updated);
    }
  }

  function readCredentialDraft(eid) {
    const fromState = (state.credentialDrafts && typeof state.credentialDrafts[eid] === 'string')
      ? state.credentialDrafts[eid]
      : '';
    if (fromState !== '') return fromState;
    const node = el(`settings-cred-input-${eid}`);
    if (node && typeof node.value === 'string') return node.value;
    return '';
  }

  AceLab.registerView('settings', {
    render: renderSettingsView,
    onActivate: () => {
      renderSettingsView();
      loadSettings().catch((err) => showToast(err.message, true));
    }
  });

  AceLab.registerActions({
    'settings-nav': (target) => {
      const sec = normalizeSettingsSection((target && target.dataset && target.dataset.section) || '');
      selectSettingsSection(sec);
    },
    'settings-set-theme': (target) => {
      const theme = String((target && target.dataset && target.dataset.theme) || '').trim();
      if (!theme) return;
      dispatchSettingsPatch({ theme });
    },
    'settings-set-field': (target) => {
      const field = String((target && target.dataset && target.dataset.field) || '').trim();
      const val = String((target && target.dataset && target.dataset.val) || '').trim();
      if (!SETTINGS_ENUM_FIELDS.has(field) || !val) return;
      dispatchSettingsPatch({ [field]: val });
    },
    'settings-set-swarm-rounds': (target) => {
      const ds = (target && target.dataset) || {};
      if (target && target.disabled) return;
      const field = String(ds.field || ds.settingsSwarmField || '').trim();
      if (field !== 'plan_swarm_review_rounds' && field !== 'impl_swarm_review_rounds') return;
      const raw = String(ds.val !== undefined ? ds.val : '').trim();
      if (raw === 'custom') {
        if (typeof AceLab.applySwarmReviewRoundsSegSelection === 'function') {
          AceLab.applySwarmReviewRoundsSegSelection(target);
        }
        return;
      }
      const cur = (state.settings && typeof state.settings[field] === 'number')
        ? state.settings[field]
        : (field === 'plan_swarm_review_rounds' ? 1 : 2);
      const validate = typeof AceLab.isValidSwarmReviewRounds === 'function'
        ? AceLab.isValidSwarmReviewRounds
        : (v) => v === -1 || (Number.isInteger(v) && v >= 0 && v <= 50);
      const parsed = /^-?\d+$/.test(raw) ? Number(raw) : Number.NaN;
      if (!validate(parsed)) {
        showToast(tr('settings.swarm_rounds.invalid', 'Enter -1 (unlimited) or a whole number between 0 and 50.', '-1（無制限）または 0〜50 の整数を入力してください。'), true);
        renderSettingsView();
        return;
      }
      if (parsed !== cur) {
        Promise.resolve(dispatchSettingsPatch({ [field]: parsed }))
          .then(() => showToast(tr('settings.swarm_rounds.saved_toast', 'Swarm review rounds updated', 'スウォームのレビュー回数を更新しました')))
          .catch((err) => {
            showToast((err && err.message) || tr('settings.swarm_rounds.save_error', 'Failed to update Swarm review rounds', 'スウォームのレビュー回数の更新に失敗しました'), true);
            renderSettingsView();
          });
      } else {
        renderSettingsView();
      }
    },
    'settings-toggle-field': (target) => {
      const field = String((target && target.dataset && target.dataset.field) || '').trim();
      if (!SETTINGS_BOOL_FIELDS.has(field)) return;
      const cur = field === 'review_swarm_enabled'
        ? !(state.settings && state.settings.review_swarm_enabled === false)
        : Boolean(state.settings && state.settings[field]);
      const next = !cur;
      if (field === 'hide_flow_sessions') {
        AceLab.setHideFlowSessions(next);
        const cb = el('palette-hide-flow-cb');
        if (cb) cb.checked = next;
        if (state.searchQuery.trim() !== '' || state.includeArchive) {
          AceLab.runSessionSearch().catch((err) => showToast(err.message, true));
        } else {
          AceLab.renderSidebar();
        }
      }
      dispatchSettingsPatch({ [field]: next });
    },
    'settings-step-concurrency': (target) => {
      const ds = (target && target.dataset) || {};
      const field = String(ds.field || '').trim();
      if (!SETTINGS_CONCURRENCY_FIELDS.has(field)) return;
      const dir = Number(ds.dir || 0);
      const min = Number(ds.min || 1);
      const max = Number(ds.max || 16);
      const eff = Number(ds.eff || min);
      if (!Number.isFinite(dir) || !Number.isFinite(min) || !Number.isFinite(max) || !Number.isFinite(eff)) return;
      const next = Math.max(min, Math.min(max, eff + dir));
      if (next !== eff && typeof AceLab.patchSettings === 'function') {
        Promise.resolve(dispatchSettingsPatch({ [field]: next })).catch((err) => showToast((err && err.message) || String(err), true));
      }
    },
    'settings-reset-concurrency': (target) => {
      const ds = (target && target.dataset) || {};
      const field = String(ds.field || '').trim();
      if (!SETTINGS_CONCURRENCY_FIELDS.has(field)) return;
      if (typeof AceLab.patchSettings === 'function') {
        Promise.resolve(dispatchSettingsPatch({ [field]: 0 })).catch((err) => showToast((err && err.message) || String(err), true));
      }
    },
    'settings-reset-retention': (target) => {
      const ds = (target && target.dataset) || {};
      const field = String(ds.field || '').trim();
      if (!Object.prototype.hasOwnProperty.call(SETTINGS_RETENTION_META, field)) return;
      if (typeof AceLab.patchSettings === 'function') {
        Promise.resolve(dispatchSettingsPatch({ [field]: 0 })).catch((err) => showToast((err && err.message) || String(err), true));
      }
    },
    'settings-run-gc': (target) => {
      if (settingsGCRunning || (target && target.disabled)) return;
      settingsGCRunning = true;
      renderSettingsView();
      apiFetch('/api/v1/ops/gc', {
        method: 'POST',
        json: {}
      }).then((res) => {
        settingsGCRunning = false;
        const blobs = Number((res && res.blobs_deleted) || 0) + Number((res && res.orphan_blobs_deleted) || 0);
        const checkpoints = Number((res && res.checkpoints_pruned) || 0);
        const reclaimedBytes = Number((res && res.gocache_pruned_bytes) || 0) + Number((res && res.cache_pruned_bytes) || 0) + Number((res && res.orphan_dirs_bytes) || 0) + Number((res && res.orphan_blobs_bytes) || 0);
        showToast(tr(
          'settings.retention.run_gc.done',
          'Cleanup complete: {blobs} blobs, {checkpoints} checkpoints, {cache} reclaimed',
          'クリーンアップ完了: ブロブ {blobs} 件、チェックポイント {checkpoints} 件、キャッシュ {cache} を解放',
          { blobs, checkpoints, cache: formatStorageBytes(reclaimedBytes) }
        ));
        loadSettings().catch(() => {
          renderSettingsView();
        });
      }).catch((err) => {
        settingsGCRunning = false;
        showToast((err && err.message) || String(err), true);
        renderSettingsView();
      });
    },
    'settings-toggle-notify-browser': () => {
      const cur = Boolean(state.settings && state.settings.notify_browser);
      if (cur) {
        dispatchSettingsPatch({ notify_browser: false });
        return;
      }
      let NotifCtor = null;
      try {
        NotifCtor = (typeof Notification !== 'undefined' && Notification) ||
          (typeof window !== 'undefined' && window && window.Notification) ||
          null;
      } catch (err) {
        NotifCtor = null;
      }
      if (typeof NotifCtor !== 'function') {
        showToast(tr('settings.toast.notify_unavailable', 'Browser notifications are unavailable in this browser.'), true);
        if (typeof AceLab.renderSettingsView === 'function') AceLab.renderSettingsView();
        return;
      }
      if (NotifCtor.permission === 'granted') {
        dispatchSettingsPatch({ notify_browser: true });
        showToast(tr('settings.toast.notify_enabled', 'Browser notifications enabled'));
        return;
      }
      if (NotifCtor.permission === 'denied') {
        showToast(tr('settings.toast.notify_denied', 'Browser notifications are blocked in browser permissions.'), true);
        if (typeof AceLab.renderSettingsView === 'function') AceLab.renderSettingsView();
        return;
      }
      if (typeof NotifCtor.requestPermission !== 'function') {
        showToast(tr('settings.toast.notify_unavailable', 'Browser notifications are unavailable in this browser.'), true);
        if (typeof AceLab.renderSettingsView === 'function') AceLab.renderSettingsView();
        return;
      }
      let permResult;
      try {
        permResult = NotifCtor.requestPermission();
      } catch (err) {
        showToast(tr('settings.toast.notify_not_granted', 'Browser notification permission was not granted.'), true);
        if (typeof AceLab.renderSettingsView === 'function') AceLab.renderSettingsView();
        return;
      }
      Promise.resolve(permResult).then((perm) => {
        if (perm === 'granted') {
          dispatchSettingsPatch({ notify_browser: true });
          showToast(tr('settings.toast.notify_enabled', 'Browser notifications enabled'));
        } else {
          showToast(tr('settings.toast.notify_not_granted', 'Browser notification permission was not granted.'), true);
          if (typeof AceLab.renderSettingsView === 'function') AceLab.renderSettingsView();
        }
      }).catch(() => {
        showToast(tr('settings.toast.notify_not_granted', 'Browser notification permission was not granted.'), true);
        if (typeof AceLab.renderSettingsView === 'function') AceLab.renderSettingsView();
      });
    },
    'settings-test-notify': () => {
      let NotifCtor = null;
      try {
        NotifCtor = (typeof Notification !== 'undefined' && Notification) ||
          (typeof window !== 'undefined' && window && window.Notification) ||
          null;
      } catch (err) {
        NotifCtor = null;
      }
      if (typeof NotifCtor !== 'function' || NotifCtor.permission !== 'granted') {
        showToast(tr('settings.toast.notify_need_permission', 'Grant browser notification permission first.'), true);
        return;
      }
      const detail = String((state.settings && state.settings.notify_detail) || 'full').trim();
      let title = tr('settings.toast.notify_test_title', tr('settings.notify_test.title', 'Ace Lab notification test'));
      let body = tr('settings.toast.notify_test_body', tr('settings.notify_test.body', 'Browser notifications are working.'));
      if (detail === 'summary') {
        body = '';
      } else if (detail === 'minimal') {
        title = 'Ace Lab';
        body = '';
      }
      if (typeof AceLab.triggerBrowserNotification === 'function') {
        AceLab.triggerBrowserNotification(title, body, { forceBrowser: true });
      }
      showToast(tr('settings.toast.notify_test_sent', 'Test notification sent'));
    },
    'settings-passkey-register': async () => {
      if (state.passkeysBusy) return;
      if (typeof AceLab.isWebAuthnSupported !== 'function' || !AceLab.isWebAuthnSupported()) {
        showToast(tr('settings.passkeys.unavailable', 'Passkeys require HTTPS or localhost in a WebAuthn-capable browser.', 'パスキーは HTTPS または localhost 上の WebAuthn 対応ブラウザで利用できます。'), true);
        return;
      }
      const nameIn = el('settings-passkey-name-in');
      const name = nameIn ? String(nameIn.value || '').trim() : '';
      state.passkeysBusy = true;
      renderSettingsView();
      try {
        const optsResp = await apiFetch('/api/v1/auth/passkeys/register/options', {
          method: 'POST',
          json: { name }
        });
        const pk = optsResp && optsResp.publicKey ? optsResp.publicKey : null;
        if (!pk || !pk.challenge || !pk.user || !pk.user.id) {
          throw new Error('Invalid passkey registration options');
        }
        const excludeCredentials = Array.isArray(pk.excludeCredentials)
          ? pk.excludeCredentials.map((c) => Object.assign({}, c, { id: AceLab.base64URLToBytes(c.id) }))
          : [];
        const cred = await navigator.credentials.create({
          publicKey: {
            challenge: AceLab.base64URLToBytes(pk.challenge),
            rp: pk.rp,
            user: {
              id: AceLab.base64URLToBytes(pk.user.id),
              name: pk.user.name,
              displayName: pk.user.displayName
            },
            pubKeyCredParams: pk.pubKeyCredParams,
            timeout: pk.timeout || 60000,
            attestation: pk.attestation || 'none',
            excludeCredentials,
            authenticatorSelection: pk.authenticatorSelection
          }
        });
        /** @type {any} */
        const credObj = cred;
        if (!credObj || !credObj.response) {
          throw new Error('Passkey registration cancelled');
        }
        const resp = credObj.response;
        const transports = typeof resp.getTransports === 'function' ? resp.getTransports() : [];
        const finished = await apiFetch('/api/v1/auth/passkeys/register/finish', {
          method: 'POST',
          json: {
            challenge_id: optsResp.challenge_id,
            name: name || 'Passkey',
            id: credObj.id,
            rawId: AceLab.bytesToBase64URL(credObj.rawId),
            type: credObj.type || 'public-key',
            response: {
              clientDataJSON: AceLab.bytesToBase64URL(resp.clientDataJSON),
              attestationObject: AceLab.bytesToBase64URL(resp.attestationObject),
              transports
            }
          }
        });
        if (nameIn) nameIn.value = '';
        await loadPasskeys();
        const savedName = (finished && finished.passkey && finished.passkey.name) || name || 'Passkey';
        showToast(tr('settings.passkeys.added_toast', 'Passkey "{name}" registered.', 'パスキー「{name}」を登録しました。', { name: savedName }));
      } catch (err) {
        showToast((err && err.message) || 'Failed to register passkey', true);
      } finally {
        state.passkeysBusy = false;
        renderSettingsView();
      }
    },
    'settings-passkey-delete': async (target) => {
      const id = String((target && target.dataset && target.dataset.passkeyId) || '').trim();
      if (!id || state.passkeysBusy) return;
      state.passkeysBusy = true;
      renderSettingsView();
      try {
        await apiFetch(`/api/v1/auth/passkeys/${encodeURIComponent(id)}`, { method: 'DELETE' });
        await loadPasskeys();
        showToast(tr('settings.passkeys.removed_toast', 'Passkey removed.', 'パスキーを削除しました。'));
      } catch (err) {
        showToast((err && err.message) || 'Failed to remove passkey', true);
      } finally {
        state.passkeysBusy = false;
        renderSettingsView();
      }
    },
    'settings-test-sound': () => {
      const played = typeof AceLab.playNotificationChime === 'function' && AceLab.playNotificationChime();
      if (played) {
        showToast(tr('settings.toast.sound_played', 'Notification chime played'));
      } else {
        showToast(tr('settings.toast.sound_unavailable', 'Audio playback unavailable in this browser.'), true);
      }
    },
    'settings-open-model': (target) => {
      const slot = String((target && target.dataset && target.dataset.slot) || '').trim();
      openSettingsModelPopover(slot, target);
    },
    'settings-open-effort': (target) => {
      const slot = String((target && target.dataset && target.dataset.slot) || '').trim();
      openSettingsEffortPopover(slot, target);
    },
    'settings-open-fallback': (target) => {
      const slot = String((target && target.dataset && target.dataset.slot) || '').trim();
      const idx = Number((target && target.dataset && target.dataset.fallbackIndex) || 0);
      openSettingsFallbackPopover(slot, idx, target);
    },
    'settings-open-fallback-effort': (target) => {
      const slot = String((target && target.dataset && target.dataset.slot) || '').trim();
      const idx = Number((target && target.dataset && target.dataset.fallbackIndex) || 0);
      openSettingsFallbackEffortPopover(slot, idx, target);
    },
    'settings-select-primary-default': (target) => {
      const slot = String((target && target.dataset && target.dataset.slot) || '').trim();
      if (!VALID_FEATURE_SLOTS.has(slot)) return;
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
      const nextPayload = buildSlotOverridePayload(slot, {
        engine: '',
        model: '',
        behavior_profile: '',
        effort: ''
      });
      dispatchSettingsPatch({ feature_models: { [slot]: nextPayload } });
    },
    'settings-select-model': (target) => {
      const slot = String((target && target.dataset && target.dataset.slot) || '').trim();
      const modelId = String((target && target.dataset && target.dataset.modelId) || '').trim();
      const engineId = String((target && target.dataset && target.dataset.engineId) || '').trim();
      const profileId = String((target && target.dataset && target.dataset.profileId) || '').trim();
      if (!VALID_FEATURE_SLOTS.has(slot) || !modelId) return;
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
      const choice = typeof AceLab.findSettingsModelChoice === 'function'
        ? AceLab.findSettingsModelChoice(modelId, engineId, slot)
        : (typeof AceLab.findModelChoice === 'function' ? AceLab.findModelChoice(modelId, engineId) : null);
      const cur = currentSlotBinding(slot);
      const sameModel = Boolean(cur && cur.model_id === modelId && (!engineId || cur.engine_id === engineId));
      const preferredEffort = sameModel
        ? (cur.effort || '')
        : ((target.dataset && target.dataset.defaultEffort) || (choice && choice.default_effort) || '');
      const resolvedEffort = choice && typeof AceLab.resolveEffortForModel === 'function'
        ? AceLab.resolveEffortForModel(choice, preferredEffort)
        : '';
      const nextPayload = buildSlotOverridePayload(slot, {
        engine: engineId || (choice && choice.engine_id) || '',
        model: modelId,
        behavior_profile: profileId || (choice && choice.behavior_profile_id) || '',
        effort: resolvedEffort || ''
      });
      dispatchSettingsPatch({
        feature_models: {
          [slot]: nextPayload
        }
      });
    },
    'settings-select-effort': (target) => {
      const slot = String((target && target.dataset && target.dataset.slot) || '').trim();
      const effort = String((target && target.dataset && target.dataset.effort) || '').trim().toLowerCase();
      if (!VALID_FEATURE_SLOTS.has(slot) || !effort) return;
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
      const cur = currentSlotBinding(slot);
      if (!cur.model_id) return;
      const nextPayload = buildSlotOverridePayload(slot, {
        engine: cur.engine_id || '',
        model: cur.model_id,
        behavior_profile: cur.behavior_profile_id || '',
        effort
      });
      dispatchSettingsPatch({
        feature_models: {
          [slot]: nextPayload
        }
      });
    },
    'settings-select-fallback': (target) => {
      const slot = String((target && target.dataset && target.dataset.slot) || '').trim();
      const idx = Number((target && target.dataset && target.dataset.fallbackIndex) || 0);
      const modelId = String((target && target.dataset && target.dataset.modelId) || '').trim();
      const engineId = String((target && target.dataset && target.dataset.engineId) || '').trim();
      const profileId = String((target && target.dataset && target.dataset.profileId) || '').trim();
      if (!VALID_FEATURE_SLOTS.has(slot) || !modelId || !Number.isInteger(idx) || idx < 0 || idx >= MAX_FEATURE_FALLBACKS) return;
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
      const slotView = findSettingsSlotView(slot);
      const fbState = currentSlotFallbackState(slot, slotView);
      const choice = findSettingsModelChoice(modelId, engineId, slot);
      const prev = fbState.fallbacks[idx] || null;
      const sameModel = Boolean(prev && prev.model_id === modelId && (!engineId || prev.engine_id === engineId));
      const preferredEffort = sameModel
        ? (prev.effort || '')
        : ((target.dataset && target.dataset.defaultEffort) || (choice && choice.default_effort) || '');
      const resolvedEffort = choice && typeof AceLab.resolveEffortForModel === 'function'
        ? AceLab.resolveEffortForModel(choice, preferredEffort)
        : '';
      const nextList = fbState.fallbacks.map((fb) => ({
        engine: fb.engine_id || '',
        model: fb.model_id || '',
        behavior_profile: fb.behavior_profile_id || '',
        effort: fb.effort || ''
      }));
      const nextEntry = {
        engine: engineId || (choice && choice.engine_id) || '',
        model: modelId,
        behavior_profile: profileId || (choice && choice.behavior_profile_id) || '',
        effort: resolvedEffort || ''
      };
      if (idx < nextList.length) {
        nextList[idx] = nextEntry;
      } else {
        nextList.push(nextEntry);
      }
      const nextPayload = buildSlotOverridePayload(slot, {
        no_fallback: false,
        fallbacks: nextList
      });
      dispatchSettingsPatch({
        feature_models: {
          [slot]: nextPayload
        }
      });
    },
    'settings-select-fallback-effort': (target) => {
      const slot = String((target && target.dataset && target.dataset.slot) || '').trim();
      const idx = Number((target && target.dataset && target.dataset.fallbackIndex) || 0);
      const effort = String((target && target.dataset && target.dataset.effort) || '').trim().toLowerCase();
      if (!VALID_FEATURE_SLOTS.has(slot) || !effort || !Number.isInteger(idx) || idx < 0 || idx >= MAX_FEATURE_FALLBACKS) return;
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
      const slotView = findSettingsSlotView(slot);
      const fbState = currentSlotFallbackState(slot, slotView);
      if (idx >= fbState.fallbacks.length) return;
      const nextList = fbState.fallbacks.map((fb, i) => ({
        engine: fb.engine_id || '',
        model: fb.model_id || '',
        behavior_profile: fb.behavior_profile_id || '',
        effort: i === idx ? effort : (fb.effort || '')
      }));
      const nextPayload = buildSlotOverridePayload(slot, {
        no_fallback: false,
        fallbacks: nextList
      });
      dispatchSettingsPatch({
        feature_models: {
          [slot]: nextPayload
        }
      });
    },
    'settings-select-no-fallback': (target) => {
      const slot = String((target && target.dataset && target.dataset.slot) || '').trim();
      const idx = Number((target && target.dataset && target.dataset.fallbackIndex) || 0);
      if (!VALID_FEATURE_SLOTS.has(slot) || !Number.isInteger(idx) || idx < 0 || idx >= MAX_FEATURE_FALLBACKS) return;
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
      const slotView = findSettingsSlotView(slot);
      const fbState = currentSlotFallbackState(slot, slotView);
      let nextPayload;
      if (idx === 0) {
        nextPayload = buildSlotOverridePayload(slot, {
          no_fallback: true,
          fallbacks: []
        });
      } else {
        const kept = fbState.fallbacks.slice(0, 1).map((fb) => ({
          engine: fb.engine_id || '',
          model: fb.model_id || '',
          behavior_profile: fb.behavior_profile_id || '',
          effort: fb.effort || ''
        }));
        nextPayload = buildSlotOverridePayload(slot, {
          no_fallback: false,
          fallbacks: kept
        });
      }
      dispatchSettingsPatch({
        feature_models: {
          [slot]: nextPayload
        }
      });
    },
    'settings-reset-slot': (target) => {
      const slot = String((target && target.dataset && target.dataset.slot) || '').trim();
      if (!VALID_FEATURE_SLOTS.has(slot)) return;
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      dispatchSettingsPatch({ feature_models: { [slot]: null } });
    },
    'settings-reset-all': (target) => {
      const now = Date.now();
      const isArmed = Boolean(target && target.dataset && target.dataset.armed === '1' && state.settingsResetArmedUntil > now);
      if (!isArmed) {
        if (settingsResetTimer) {
          clearTimeout(settingsResetTimer);
          settingsResetTimer = null;
        }
        state.settingsResetArmedUntil = now + 3000;
        settingsResetTimer = setTimeout(() => {
          settingsResetTimer = null;
          disarmSettingsReset();
        }, 3000);
        if (typeof AceLab.renderSettingsView === 'function') AceLab.renderSettingsView();
        const btn = el('settings-reset-all-btn');
        if (btn && typeof btn.focus === 'function') btn.focus();
        return;
      }
      if (settingsResetTimer) {
        clearTimeout(settingsResetTimer);
        settingsResetTimer = null;
      }
      state.settingsResetArmedUntil = 0;
      state.lastSettingsOp = { kind: 'reset' };
      if (typeof AceLab.resetAllSettings === 'function') {
        AceLab.resetAllSettings().then((resp) => {
          if (resp) {
            const doneMsg = typeof AceLab.t === 'function' ? AceLab.t('settings.reset.done') : 'All settings reset to defaults';
            showToast(doneMsg);
          }
        });
      }
    },
    'settings-retry-save': () => {
      if (state.lastSettingsOp && state.lastSettingsOp.kind === 'reset' && typeof AceLab.resetAllSettings === 'function') {
        AceLab.resetAllSettings();
        return;
      }
      if (state.lastSettingsOp && state.lastSettingsOp.kind === 'patch' && state.lastSettingsOp.patch) {
        dispatchSettingsPatch(state.lastSettingsOp.patch);
        return;
      }
      if (typeof AceLab.loadSettings === 'function') {
        AceLab.loadSettings().catch((err) => showToast(err.message, true));
      }
    },
    'settings-open-profiles': () => {
      switchView('profiles');
    },
    'settings-open-tasks': () => {
      switchView('tasks');
    },
    'settings-open-ops': () => {
      switchView('tasks');
    },
    'settings-toggle-learning': (target) => {
      const field = String((target && target.dataset && target.dataset.field) || '').trim();
      if (field !== 'auto_adjudicate' && field !== 'full_auto_consolidate' && field !== 'auto_macro_synthesis') return;
      const cur = (state.settings && typeof state.settings === 'object') ? state.settings : {};
      const curAdj = typeof cur.auto_adjudicate === 'boolean' ? cur.auto_adjudicate : true;
      const curFull = Boolean(cur.full_auto_consolidate);
      let patch;
      if (field === 'full_auto_consolidate') {
        // The switch renders as (auto_adjudicate && full_auto_consolidate), so flip that effective state.
        const nextVal = !(curAdj && curFull);
        // Turning full auto-consolidation on requires auto-adjudication to be on as well.
        patch = nextVal === true && !curAdj
          ? { auto_adjudicate: true, full_auto_consolidate: true }
          : { full_auto_consolidate: nextVal };
      } else if (field === 'auto_adjudicate') {
        const nextVal = !curAdj;
        // Disabling auto-adjudication implies disabling full autonomous consolidation.
        patch = nextVal === false && curFull
          ? { auto_adjudicate: false, full_auto_consolidate: false }
          : { auto_adjudicate: nextVal };
      } else {
        const curVal = typeof cur[field] === 'boolean' ? cur[field] : true;
        patch = { [field]: !curVal };
      }
      Promise.resolve(dispatchSettingsPatch(patch)).catch((err) => showToast((err && err.message) || String(err), true));
    },
    'settings-step-prune-epochs': (target) => {
      const ds = (target && target.dataset) || {};
      const dir = Number(ds.dir || 0);
      if (!Number.isFinite(dir) || dir === 0) return;
      const curRaw = Number((state.settings && state.settings.prune_idle_epochs) ?? ds.cur ?? 0);
      const cur = Number.isInteger(curRaw) && (curRaw === 0 || (curRaw >= 10 && curRaw <= 1000)) ? curRaw : 0;
      const next = dir > 0 ? (cur === 0 ? 10 : Math.min(1000, cur + 10)) : (cur <= 10 ? 0 : Math.max(10, cur - 10));
      if (next !== cur) {
        Promise.resolve(dispatchSettingsPatch({ prune_idle_epochs: next })).catch((err) => showToast((err && err.message) || String(err), true));
      }
    },
    'settings-reset-prune-epochs': () => {
      Promise.resolve(dispatchSettingsPatch({ prune_idle_epochs: 0 })).catch((err) => showToast((err && err.message) || String(err), true));
    },
    'settings-step-auto-title-interval': (target) => {
      const ds = (target && target.dataset) || {};
      const dir = Number(ds.dir || 0);
      if (!Number.isFinite(dir) || dir === 0) return;
      const curSource = (state.settings && typeof state.settings.auto_title_interval === 'number')
        ? state.settings.auto_title_interval
        : (ds.cur !== undefined && ds.cur !== '' ? Number(ds.cur) : DEFAULT_AUTO_TITLE_INTERVAL);
      const cur = resolveAutoTitleIntervalValue(curSource);
      const step = dir > 0 ? 1 : -1;
      const next = Math.max(0, Math.min(MAX_AUTO_TITLE_INTERVAL, cur + step));
      if (next !== cur) {
        Promise.resolve(dispatchSettingsPatch({ auto_title_interval: next })).catch((err) => showToast((err && err.message) || String(err), true));
      }
    },
    'settings-reset-auto-title-interval': () => {
      Promise.resolve(dispatchSettingsPatch({ auto_title_interval: DEFAULT_AUTO_TITLE_INTERVAL })).catch((err) => showToast((err && err.message) || String(err), true));
    },
    'settings-cred-toggle-reveal': (target) => {
      const eid = String((target && target.dataset && target.dataset.engineId) || '').trim();
      if (!eid) return;
      if (!state.credentialRevealed || typeof state.credentialRevealed !== 'object') {
        state.credentialRevealed = {};
      }
      state.credentialRevealed[eid] = !state.credentialRevealed[eid];
      renderSettingsView();
    },
    'settings-cred-save': async (target) => {
      const eid = String((target && target.dataset && target.dataset.engineId) || '').trim();
      if (!eid) return;
      if (state.credentialBusy && state.credentialBusy[eid]) return;
      const draft = readCredentialDraft(eid).trim();
      if (!draft) {
        showToast(tr('settings.providers.key_required', 'Enter an API key before saving.', '保存する前に API キーを入力してください。'), true);
        return;
      }
      if (!state.credentialBusy || typeof state.credentialBusy !== 'object') state.credentialBusy = {};
      state.credentialBusy[eid] = 'save';
      renderSettingsView();
      try {
        const resp = await apiFetch(`/api/v1/settings/credentials/${encodeURIComponent(eid)}`, {
          method: 'PUT',
          json: { api_key: draft }
        });
        if (state.credentialDrafts) delete state.credentialDrafts[eid];
        if (state.credentialRevealed) delete state.credentialRevealed[eid];
        if (state.credentialTestState) delete state.credentialTestState[eid];
        upsertCredentialEntry(eid, resp);
        showToast(tr('settings.providers.saved_toast', 'Saved key for {provider}.', '{provider} のキーを保存しました。', {
          provider: providerDisplayName(eid)
        }));
        loadSettings().catch(() => {});
      } catch (err) {
        showToast((err && err.message) || String(err), true);
      } finally {
        if (state.credentialBusy) delete state.credentialBusy[eid];
        renderSettingsView();
      }
    },
    'settings-cred-test': async (target) => {
      const eid = String((target && target.dataset && target.dataset.engineId) || '').trim();
      if (!eid) return;
      if (state.credentialBusy && state.credentialBusy[eid]) return;
      const draft = readCredentialDraft(eid).trim();
      if (!state.credentialBusy || typeof state.credentialBusy !== 'object') state.credentialBusy = {};
      if (!state.credentialTestState || typeof state.credentialTestState !== 'object') state.credentialTestState = {};
      state.credentialBusy[eid] = 'test';
      renderSettingsView();
      const name = providerDisplayName(eid);
      try {
        const resp = await apiFetch(`/api/v1/settings/credentials/${encodeURIComponent(eid)}/test`, {
          method: 'POST',
          json: draft ? { api_key: draft } : {}
        });
        const ok = Boolean(resp && resp.ok);
        const message = (resp && resp.message) ? String(resp.message) : '';
        state.credentialTestState[eid] = {
          ok,
          status_code: (resp && typeof resp.status_code === 'number') ? resp.status_code : 0,
          latency_ms: (resp && typeof resp.latency_ms === 'number') ? resp.latency_ms : 0,
          message
        };
        if (ok) {
          showToast(tr('settings.providers.test_ok', 'Credential check passed for {provider}.', '{provider} の認証情報チェックに成功しました。', { provider: name }));
        } else {
          showToast(tr('settings.providers.test_fail', 'Credential check failed for {provider}: {reason}', '{provider} の認証情報チェックに失敗しました: {reason}', {
            provider: name,
            reason: message || 'failed'
          }), true);
        }
      } catch (err) {
        const reason = (err && err.message) || String(err);
        state.credentialTestState[eid] = {
          ok: false,
          status_code: (err && typeof err.status === 'number') ? err.status : 0,
          latency_ms: 0,
          message: reason
        };
        showToast(tr('settings.providers.test_fail', 'Credential check failed for {provider}: {reason}', '{provider} の認証情報チェックに失敗しました: {reason}', {
          provider: name,
          reason
        }), true);
      } finally {
        if (state.credentialBusy) delete state.credentialBusy[eid];
        renderSettingsView();
      }
    },
    'settings-cred-clear': async (target) => {
      const eid = String((target && target.dataset && target.dataset.engineId) || '').trim();
      if (!eid) return;
      if (state.credentialBusy && state.credentialBusy[eid]) return;
      if (!state.credentialBusy || typeof state.credentialBusy !== 'object') state.credentialBusy = {};
      state.credentialBusy[eid] = 'clear';
      renderSettingsView();
      try {
        const resp = await apiFetch(`/api/v1/settings/credentials/${encodeURIComponent(eid)}`, {
          method: 'DELETE'
        });
        if (state.credentialDrafts) delete state.credentialDrafts[eid];
        if (state.credentialRevealed) delete state.credentialRevealed[eid];
        if (state.credentialTestState) delete state.credentialTestState[eid];
        upsertCredentialEntry(eid, resp);
        showToast(tr('settings.providers.cleared_toast', 'Cleared stored key for {provider}.', '{provider} の保存済みキーを削除しました。', {
          provider: providerDisplayName(eid)
        }));
        loadSettings().catch(() => {});
      } catch (err) {
        showToast((err && err.message) || String(err), true);
      } finally {
        if (state.credentialBusy) delete state.credentialBusy[eid];
        renderSettingsView();
      }
    },
    'settings-plugin-toggle': async (target) => {
      const ds = (target && target.dataset) || {};
      const pid = String(ds.pluginId || '').trim();
      if (!pid) return;
      if (state.pluginToggleBusy && state.pluginToggleBusy[pid]) return;
      let curVal = ds.savedEnabled === '1';
      if (ds.savedEnabled !== '1' && ds.savedEnabled !== '0') {
        const plugins = (state.settingsPayload && Array.isArray(state.settingsPayload.plugins)) ? state.settingsPayload.plugins : [];
        const found = plugins.find((p) => p && p.id === pid);
        curVal = found ? (typeof found.saved_enabled === 'boolean' ? found.saved_enabled : Boolean(found.enabled)) : false;
      }
      const nextVal = !curVal;
      if (!state.pluginToggleBusy || typeof state.pluginToggleBusy !== 'object') state.pluginToggleBusy = {};
      state.pluginToggleBusy[pid] = true;
      renderSettingsView();
      try {
        await Promise.resolve(dispatchSettingsPatch({ plugin_enabled: { [pid]: nextVal } }));
      } catch (err) {
        showToast((err && err.message) || String(err), true);
      } finally {
        if (state.pluginToggleBusy) delete state.pluginToggleBusy[pid];
        renderSettingsView();
      }
    }
  });

  function commitSettingsSwarmCustomInput(target) {
    if (!target || !target.dataset) return;
    const field = String(target.dataset.settingsSwarmCustom || '').trim();
    if (field !== 'plan_swarm_review_rounds' && field !== 'impl_swarm_review_rounds') return;
    const cur = (state.settings && typeof state.settings[field] === 'number')
      ? state.settings[field]
      : (field === 'plan_swarm_review_rounds' ? 1 : 2);
    const validate = typeof AceLab.isValidSwarmReviewRounds === 'function'
      ? AceLab.isValidSwarmReviewRounds
      : (v) => v === -1 || (Number.isInteger(v) && v >= 0 && v <= 50);
    const raw = String(target.value !== undefined ? target.value : '').trim();
    const parsed = /^-?\d+$/.test(raw) ? Number(raw) : Number.NaN;
    if (!validate(parsed)) {
      target.value = String(cur);
      showToast(tr('settings.swarm_rounds.invalid', 'Enter -1 (unlimited) or a whole number between 0 and 50.', '-1（無制限）または 0〜50 の整数を入力してください。'), true);
      renderSettingsView();
      return;
    }
    target.value = String(parsed);
    if (parsed !== cur) {
      Promise.resolve(dispatchSettingsPatch({ [field]: parsed }))
        .then(() => showToast(tr('settings.swarm_rounds.saved_toast', 'Swarm review rounds updated', 'スウォームのレビュー回数を更新しました')))
        .catch((err) => {
          showToast((err && err.message) || tr('settings.swarm_rounds.save_error', 'Failed to update Swarm review rounds', 'スウォームのレビュー回数の更新に失敗しました'), true);
          renderSettingsView();
        });
    } else {
      renderSettingsView();
    }
  }

  if (typeof document !== 'undefined' && document && typeof document.addEventListener === 'function') {
    document.addEventListener('keydown', (evt) => {
      /** @type {HTMLInputElement | null} */
      const target = /** @type {any} */ (evt && evt.target);
      if (!target || !target.dataset || !target.dataset.settingsSwarmCustom) return;
      if (!evt.key || evt.key !== 'Enter') return;
      if (typeof evt.preventDefault === 'function') evt.preventDefault();
      commitSettingsSwarmCustomInput(target);
    });
    document.addEventListener('change', (evt) => {
      /** @type {HTMLInputElement | null} */
      const target = /** @type {any} */ (evt && evt.target);
      if (!target || !target.dataset) return;
      if (target.dataset.settingsSwarmCustom) {
        commitSettingsSwarmCustomInput(target);
        return;
      }
      if (target.dataset.settingsBehaviorField === 'auto_title_interval') {
        const curVal = resolveAutoTitleIntervalValue(state.settings && state.settings.auto_title_interval);
        const rawText = String(target.value !== undefined ? target.value : '').trim();
        const validInt = /^\d+$/.test(rawText);
        const parsed = validInt ? Number(rawText) : Number.NaN;
        const inRange = validInt && Number.isInteger(parsed) && parsed >= 0 && parsed <= MAX_AUTO_TITLE_INTERVAL;
        if (!inRange) {
          target.value = String(curVal);
          showToast(tr('settings.behavior.auto_title_interval.invalid', 'Enter a whole number between 0 and 50 sends (0 disables auto-titling).', '0〜50 の整数を入力してください（0で無効）。'), true);
          renderSettingsView();
          return;
        }
        target.value = String(parsed);
        if (parsed !== curVal) {
          Promise.resolve(dispatchSettingsPatch({ auto_title_interval: parsed })).catch((err) => showToast((err && err.message) || String(err), true));
        }
        return;
      }
      if (target.dataset.settingsLearningField === 'prune_idle_epochs') {
        const curRaw = Number((state.settings && state.settings.prune_idle_epochs) || 0);
        const curVal = Number.isInteger(curRaw) && (curRaw === 0 || (curRaw >= 10 && curRaw <= 1000)) ? curRaw : 0;
        const rawText = String(target.value !== undefined ? target.value : '').trim();
        const validInt = /^\d+$/.test(rawText);
        const parsed = validInt ? Number(rawText) : Number.NaN;
        const inRange = validInt && Number.isInteger(parsed) && (parsed === 0 || (parsed >= 10 && parsed <= 1000));
        if (!inRange) {
          target.value = String(curVal);
          showToast(tr('settings.learning.prune_idle_epochs.invalid', 'Enter 0 (inherit daemon default) or an integer between 10 and 1000 epochs.', '0（デーモン既定値を継承）または 10〜1000 の整数を入力してください。'), true);
          renderSettingsView();
          return;
        }
        target.value = String(parsed);
        if (parsed !== curVal) {
          Promise.resolve(dispatchSettingsPatch({ prune_idle_epochs: parsed })).catch((err) => showToast((err && err.message) || String(err), true));
        }
        return;
      }
      if (target.dataset.settingsRetentionField) {
        const field = String(target.dataset.settingsRetentionField || '').trim();
        const meta = SETTINGS_RETENTION_META[field];
        if (!meta) return;
        const curEff = currentRetentionEffective(field);
        const rawText = String(target.value !== undefined ? target.value : '').trim();
        const validInt = /^\d+$/.test(rawText);
        const parsed = validInt ? Number(rawText) : Number.NaN;
        const inRange = validInt && Number.isInteger(parsed) && ((meta.allowZero && parsed === 0) || (parsed >= meta.min && parsed <= meta.max));
        if (!inRange) {
          target.value = String(curEff);
          const invalidMsg = meta.unitKey
            ? tr('settings.retention.invalid_range_unit', 'Enter a whole number between {min} and {max} {unit}.', '{min}〜{max} {unit}の範囲で整数を入力してください。', {
              min: meta.min,
              max: meta.max,
              unit: retentionUnitLabel(field)
            })
            : tr('settings.retention.invalid_range', 'Enter a whole number between {min} and {max} hours.', '{min}〜{max} 時間の整数を入力してください。', { min: meta.min, max: meta.max });
          showToast(invalidMsg, true);
          renderSettingsView();
          return;
        }
        target.value = String(parsed);
        if (parsed !== curEff) {
          const patchVal = (!meta.allowZero && parsed === defaultRetentionValue(field)) ? 0 : parsed;
          Promise.resolve(dispatchSettingsPatch({ [field]: patchVal })).catch((err) => showToast((err && err.message) || String(err), true));
        }
      }
    });
    document.addEventListener('input', (evt) => {
      /** @type {HTMLInputElement | null} */
      const target = /** @type {any} */ (evt && evt.target);
      if (!target || !target.dataset) return;
      const eid = String(target.dataset.settingsCredInput || '').trim();
      if (!eid) return;
      if (!state.credentialDrafts || typeof state.credentialDrafts !== 'object') {
        state.credentialDrafts = {};
      }
      state.credentialDrafts[eid] = String(target.value || '');
    });
    document.addEventListener('compositionstart', (evt) => {
      const target = evt && evt.target;
      if (isNodeInSettingsHost(target)) {
        settingsIMEComposing = true;
      }
    });
    document.addEventListener('compositionend', (evt) => {
      const target = evt && evt.target;
      if (!settingsIMEComposing) return;
      if (!target || isNodeInSettingsHost(target)) {
        settingsIMEComposing = false;
        if (state.settingsPendingRender) {
          schedulePendingSettingsFlush(null);
        }
      }
    });
    document.addEventListener('focusout', (evt) => {
      /** @type {HTMLElement | null} */
      const target = /** @type {any} */ (evt && evt.target);
      if (target && target.id === 'settings-reset-all-btn' && state.settingsResetArmedUntil > 0) {
        disarmSettingsReset();
      }
      const tag = String((target && target.tagName) || '').toUpperCase();
      if ((tag === 'INPUT' || tag === 'TEXTAREA') && isNodeInSettingsHost(target)) {
        schedulePendingSettingsFlush(target);
      }
    });
  }

  Object.assign(AceLab, {
    normalizeSettingsSection,
    selectSettingsSection,
    VALID_SETTINGS_SECTIONS,
    SETTINGS_SECTIONS,
    loadSettings,
    renderSettingsView,
    scrollToSettingsSection,
    settingsAvailableModels,
    settingsAvailableModelsForSlot,
    findSettingsModelChoice,
    disarmSettingsReset,
    openSettingsModelPopover,
    openSettingsEffortPopover,
    openSettingsFallbackPopover,
    openSettingsFallbackEffortPopover,
    hasActiveSettingsEditor,
    flushPendingSettingsRender
  });
})();
