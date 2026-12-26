'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});

  const VALID_TONES = new Set([
    'aqua', 'yellow', 'blue', 'orange', 'green', 'purple', 'red', 'neutral'
  ]);
  const MRU_STORAGE_KEY = 'ace_lab_project_mru_v1';
  const HIDE_FLOW_SESSIONS_KEY = 'ace_lab_hide_flow_sessions_v1';
  const PROBE_COUNTDOWN_MS = 2500;
  const MAX_WS_BACKOFF_MS = 10000;

  function readHideFlowSessions() {
    try {
      const raw = localStorage.getItem(HIDE_FLOW_SESSIONS_KEY);
      if (raw === null || raw === undefined) return true;
      return raw !== '0' && raw !== 'false';
    } catch (err) {
      return true;
    }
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
    renamingSid: null,
    activeFlows: [],
    allFlows: [],
    flowsByID: {},
    focusedRunId: null,
    currentFlowId: null,
    currentFlow: null,
    selectedRunId: null,
    selectedNodeId: null,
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
    liveRafId: null,
    pinnedToBottom: true,
    expandedThinking: new Set(),
    expandedTools: new Set(),
    collapsedFailedTools: new Set(),
    expandedGroups: new Set(),
    checkpoints: [],
    promptQueue: [],
    handoffCard: null,
    handoffConsumedOverride: null,
    handoffSubmitting: false,
    handoffError: null,
    evidence: null,
    evCheckIdx: 0,
    evViewportIdx: 0,
    evCompare: 'side',
    evSliderPct: 60,
    opsData: null,
    lastSeq: 0,
    wsSnapshotFloorSeq: 0,
    seenSeqs: new Set(),
    hydrated: false,
    renderedHandoffCardId: null,
    attachments: [],
    draftMode: 'act',
    draftUnattended: false,
    defaultRoleModel: null,
    stopAllToken: null,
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
    nowObserver: null,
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
    clientMsgSeq: 0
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

  function el(id) {
    return document.getElementById(id);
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

  function monogramHTML(mono, tone) {
    return `<span class="monogram" data-tone="${safeTone(tone)}">${esc(mono || 'GN')}</span>`;
  }

  function nextClientID() {
    state.clientMsgSeq = (state.clientMsgSeq || 0) + 1;
    return `cli-${Date.now()}-${state.clientMsgSeq}`;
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
        .catch(() => showToast('Copy unavailable', true));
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

  function isSessionBusy(sess) {
    if (!sess) return false;
    return sess.attention_state === 'running' || sess.attention_state === 'waiting_exec';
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
    return state.defaultRoleModel ? state.defaultRoleModel.model_id : 'default';
  }

  function activeEngineID() {
    const s = activeSessionObj();
    if (s && s.engine_id) return s.engine_id;
    if (state.draft && state.draft.engine_id) return state.draft.engine_id;
    return state.defaultRoleModel ? state.defaultRoleModel.engine_id : '';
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
    if (state.draft && state.draft.primary_project_id) {
      const proj = projectByID(state.draft.primary_project_id);
      if (proj) {
        return {
          primary_project_id: proj.id,
          monogram: proj.monogram,
          display_name: proj.display_name,
          accent_token: safeTone(proj.accent_token),
          linkedCount: 0
        };
      }
    }
    return {
      primary_project_id: null,
      monogram: 'GN',
      display_name: 'General',
      accent_token: 'neutral',
      linkedCount: 0
    };
  }

  function normalizeBinding(b) {
    if (!b) return null;
    return {
      engine: b.Engine || b.engine || '',
      model: b.Model || b.model || '',
      behavior_profile: b.BehaviorProfile || b.behavior_profile || ''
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
      audits: raw.audits || {}
    };
  }

  function engineSupportsSteer(engineID) {
    if (!engineID || !state.opsData || !state.opsData.engine_inspector) return false;
    const spec = (state.opsData.engine_inspector.engines || {})[engineID];
    return Boolean(spec && spec.supports_mid_turn_steer);
  }

  function availableModelChoices() {
    const out = [];
    const inspector = state.opsData && state.opsData.engine_inspector;
    if (!inspector) return out;
    const routing = inspector.routing || {};
    const engines = inspector.engines || {};
    const profiles = inspector.profiles || {};
    const roles = routing.roles || {};
    const optProfiles = routing.optional_profiles || {};

    function pushBinding(groupLabel, roleKey, b) {
      if (!b || !b.model) return;
      const eng = engines[b.engine] || {};
      const prof = profiles[b.behavior_profile] || {};
      const ctxPol = prof.context_policy || {};
      const editPol = prof.edit_strategy || {};
      out.push({
        label: b.model,
        role: roleKey,
        group: groupLabel,
        engine_id: b.engine,
        model_id: b.model,
        behavior_profile_id: b.behavior_profile,
        steer: Boolean(eng.supports_mid_turn_steer),
        handoffPct: ctxPol.handoff_threshold_pct || 0,
        pruneTurns: ctxPol.prune_after_turns || 0,
        editMode: editPol.mode || ''
      });
    }

    Object.keys(roles).sort().forEach((k) => pushBinding('role', k, roles[k]));
    Object.keys(optProfiles).sort().forEach((k) => pushBinding('optional', k, optProfiles[k]));
    return out;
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

  registerActions({
    'dismiss-toast': () => {
      dismissToast();
    }
  });

  Object.assign(AceLab, {
    VALID_TONES,
    MRU_STORAGE_KEY,
    HIDE_FLOW_SESSIONS_KEY,
    PROBE_COUNTDOWN_MS,
    MAX_WS_BACKOFF_MS,
    state,
    views,
    modals,
    actions,
    registerView,
    registerModal,
    registerActions,
    el,
    esc,
    safeTone,
    normalizeSHA256,
    blobURL,
    shortHash,
    monogramHTML,
    nextClientID,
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
    isSessionBusy,
    activeMode,
    activeUnattended,
    activeModelID,
    activeEngineID,
    activeHeaderProject,
    normalizeInspector,
    engineSupportsSteer,
    availableModelChoices,
    lowestQuota,
    isPhoneViewport,
    formatElapsed,
    formatDurationSec,
    formatTime
  });
})();
