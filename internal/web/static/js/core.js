'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});

  const VALID_TONES = new Set([
    'aqua', 'yellow', 'blue', 'orange', 'green', 'purple', 'red', 'neutral'
  ]);
  const MRU_STORAGE_KEY = 'ace_lab_project_mru_v1';
  const HIDE_FLOW_SESSIONS_KEY = 'ace_lab_hide_flow_sessions_v1';
  const SESSION_INPUTS_KEY = 'ace_lab_session_inputs_v1';
  const NEW_DRAFTS_KEY = 'ace_lab_new_drafts_v1';
  const MAX_SESSION_INPUTS = 100;
  const MAX_NEW_DRAFTS = 50;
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
    expandedTraces: new Set(),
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
    availableModels: [],
    sessionInputs: {},
    newDrafts: [],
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

  function setSessionComposerInput(sid, payload) {
    if (!sid) return;
    if (!state.sessionInputs || typeof state.sessionInputs !== 'object') {
      state.sessionInputs = {};
    }
    const text = String((payload && payload.text) || '');
    const attachments = cloneAttachments(payload && payload.attachments);
    if (!text.trim() && attachments.length === 0) {
      delete state.sessionInputs[sid];
    } else {
      state.sessionInputs[sid] = {
        text,
        attachments,
        updated_at: Date.now()
      };
    }
    persistSessionInputsToStorage();
  }

  function clearSessionComposerInput(sid) {
    if (!sid || !state.sessionInputs) return;
    if (Object.prototype.hasOwnProperty.call(state.sessionInputs, sid)) {
      delete state.sessionInputs[sid];
      persistSessionInputsToStorage();
    }
  }

  function hasDraftContent(draft) {
    if (!draft) return false;
    return String(draft.text || '').trim().length > 0 || (Array.isArray(draft.attachments) && draft.attachments.length > 0);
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
      role_id: String(raw.role_id || 'implementer'),
      model_id: raw.model_id ? String(raw.model_id) : null,
      engine_id: raw.engine_id ? String(raw.engine_id) : null,
      behavior_profile_id: raw.behavior_profile_id ? String(raw.behavior_profile_id) : null,
      effort: String(raw.effort || '').trim().toLowerCase(),
      explicitly_saved: Boolean(raw.explicitly_saved),
      created_at: Number(raw.created_at || nowMs),
      updated_at: Number(raw.updated_at || nowMs)
    };
    if (!rec.title) rec.title = deriveDraftTitle(rec);
    return rec;
  }

  function loadNewDraftsFromStorage() {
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
      list.sort((a, b) => Number(b.updated_at || 0) - Number(a.updated_at || 0));
      state.newDrafts = list.slice(0, MAX_NEW_DRAFTS);
    } catch (err) {
      state.newDrafts = [];
    }
    return state.newDrafts;
  }

  function persistNewDraftsToStorage() {
    const list = Array.isArray(state.newDrafts) ? state.newDrafts.slice() : [];
    list.sort((a, b) => Number(b.updated_at || 0) - Number(a.updated_at || 0));
    state.newDrafts = list.slice(0, MAX_NEW_DRAFTS);
    try {
      localStorage.setItem(NEW_DRAFTS_KEY, JSON.stringify(state.newDrafts));
    } catch (err) {
      // Ignore storage quota or private browsing errors.
    }
  }

  function findNewDraft(draftId) {
    if (!draftId || !Array.isArray(state.newDrafts)) return null;
    return state.newDrafts.find((d) => d && d.id === draftId) || null;
  }

  function upsertNewDraft(draft) {
    const norm = normalizeDraftRecord(draft);
    if (!norm) return null;
    norm.title = deriveDraftTitle(norm);
    norm.updated_at = Date.now();
    if (!Array.isArray(state.newDrafts)) state.newDrafts = [];
    const idx = state.newDrafts.findIndex((d) => d && d.id === norm.id);
    if (idx >= 0) {
      norm.created_at = state.newDrafts[idx].created_at || norm.created_at;
      state.newDrafts[idx] = norm;
    } else {
      state.newDrafts.unshift(norm);
    }
    persistNewDraftsToStorage();
    return norm;
  }

  function deleteNewDraft(draftId) {
    if (!draftId || !Array.isArray(state.newDrafts)) return false;
    const before = state.newDrafts.length;
    state.newDrafts = state.newDrafts.filter((d) => d && d.id !== draftId);
    if (state.newDrafts.length !== before) {
      persistNewDraftsToStorage();
      return true;
    }
    return false;
  }

  function syncActiveComposerToState() {
    const inp = el('chat-in');
    const text = inp ? String(inp.value || '') : '';
    const atts = cloneAttachments(state.attachments);

    if (state.currentSessionId && !state.draft) {
      setSessionComposerInput(state.currentSessionId, { text, attachments: atts });
      return;
    }

    if (!state.currentSessionId && state.draft) {
      const wasSaved = Boolean(findNewDraft(state.draft.id));
      const wasTopSaved = Boolean(wasSaved && state.newDrafts[0] && state.newDrafts[0].id === state.draft.id);
      const prevTitle = String(state.draft.title || '');
      const prevPreview = String(state.draft.text || '').trim().replace(/\s+/g, ' ').slice(0, 56);
      const prevAttLen = Array.isArray(state.draft.attachments) ? state.draft.attachments.length : 0;
      const prevHasContent = hasDraftContent(state.draft);

      state.draft.text = text;
      state.draft.attachments = atts;
      state.draft.mode = state.draftMode || state.draft.mode || 'act';
      state.draft.unattended_mode = Boolean(state.draftUnattended);
      state.draft.updated_at = Date.now();
      if (hasDraftContent(state.draft) || state.draft.explicitly_saved) {
        state.draft.title = deriveDraftTitle(state.draft);
        upsertNewDraft(state.draft);
      } else {
        state.draft.title = state.draft.primary_project_id
          ? (projectByID(state.draft.primary_project_id)?.display_name || 'New session')
          : 'General';
        deleteNewDraft(state.draft.id);
      }

      const nowSaved = Boolean(findNewDraft(state.draft.id));
      const nowTopSaved = Boolean(nowSaved && state.newDrafts[0] && state.newDrafts[0].id === state.draft.id);
      const nextTitle = String(state.draft.title || '');
      const nextPreview = String(state.draft.text || '').trim().replace(/\s+/g, ' ').slice(0, 56);
      const nextAttLen = Array.isArray(state.draft.attachments) ? state.draft.attachments.length : 0;
      const nextHasContent = hasDraftContent(state.draft);
      const hasActiveSearch = Boolean(state.searchQuery && state.searchQuery.trim());

      if (
        typeof AceLab.renderSessionLists === 'function' &&
        (hasActiveSearch || wasSaved !== nowSaved || wasTopSaved !== nowTopSaved || prevTitle !== nextTitle || prevPreview !== nextPreview || prevAttLen !== nextAttLen)
      ) {
        AceLab.renderSessionLists();
      }
      if (
        typeof AceLab.updateDraftStatusUI === 'function' &&
        (wasSaved !== nowSaved || prevTitle !== nextTitle || prevHasContent !== nextHasContent || prevAttLen !== nextAttLen)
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
    SESSION_INPUTS_KEY,
    NEW_DRAFTS_KEY,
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
    setHTMLIfChanged,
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
    getSessionComposerInput,
    setSessionComposerInput,
    clearSessionComposerInput,
    hasDraftContent,
    deriveDraftTitle,
    loadNewDraftsFromStorage,
    persistNewDraftsToStorage,
    findNewDraft,
    upsertNewDraft,
    deleteNewDraft,
    syncActiveComposerToState,
    restoreComposerFromActiveTarget,
    lowestQuota,
    isPhoneViewport,
    formatElapsed,
    formatDurationSec,
    formatTime
  });
})();
