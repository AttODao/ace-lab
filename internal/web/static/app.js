'use strict';

(() => {
  const VALID_TONES = new Set([
    'aqua', 'yellow', 'blue', 'orange', 'green', 'purple', 'red', 'neutral'
  ]);
  const MRU_STORAGE_KEY = 'ace_lab_project_mru_v1';
  const PROBE_COUNTDOWN_MS = 2500;
  const MAX_WS_BACKOFF_MS = 10000;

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
    projectFilter: 'ALL',
    searchQuery: '',
    activeFlows: [],
    flowsByID: {},
    currentFlowId: null,
    currentFlow: null,
    selectedNodeId: null,
    currentSessionId: null,
    currentSession: null,
    draft: null,
    events: [],
    checkpoints: [],
    promptQueue: [],
    handoffCard: null,
    handoffConsumedOverride: null,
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
    wsRetryMs: 1500,
    wsReconnectTimer: null,
    modalKind: null,
    nowObserver: null,
    sessionLoadSeq: 0,
    flowLoadSeq: 0,
    searchLoadSeq: 0,
    paletteLoadSeq: 0
  };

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

  function showToast(msg, isError) {
    const node = el('toast');
    if (!node) return;
    node.textContent = String(msg || '');
    node.classList.toggle('err', Boolean(isError));
    node.classList.add('show');
    if (state.toastTimer) clearTimeout(state.toastTimer);
    state.toastTimer = setTimeout(() => {
      node.classList.remove('show');
    }, 2800);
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

  function engineSupportsSteer(engineID) {
    if (!engineID || !state.opsData || !state.opsData.engine_inspector) return false;
    const engines = state.opsData.engine_inspector.engines || {};
    const spec = engines[engineID];
    if (!spec) return false;
    if (typeof spec.SupportsMidTurnSteer === 'boolean') return spec.SupportsMidTurnSteer;
    if (typeof spec.supports_mid_turn_steer === 'boolean') return spec.supports_mid_turn_steer;
    return false;
  }

  function availableModelChoices() {
    const out = [];
    const inspector = state.opsData && state.opsData.engine_inspector;
    if (!inspector) return out;
    const routing = inspector.routing || {};
    const engines = inspector.engines || {};
    const profiles = inspector.profiles || {};
    const roles = routing.Roles || routing.roles || {};
    const optProfiles = routing.OptionalProfiles || routing.optional_profiles || {};

    function pushBinding(groupLabel, roleKey, b) {
      if (!b) return;
      const engineID = b.Engine || b.engine || '';
      const modelID = b.Model || b.model || '';
      const profileID = b.BehaviorProfile || b.behavior_profile || '';
      if (!modelID) return;
      const eng = engines[engineID] || {};
      const prof = profiles[profileID] || {};
      const ctxPol = prof.ContextPolicy || prof.context_policy || {};
      const editPol = prof.EditStrategy || prof.edit_strategy || {};
      const steer = typeof eng.SupportsMidTurnSteer === 'boolean'
        ? eng.SupportsMidTurnSteer
        : Boolean(eng.supports_mid_turn_steer);
      out.push({
        label: modelID,
        role: roleKey,
        group: groupLabel,
        engine_id: engineID,
        model_id: modelID,
        behavior_profile_id: profileID,
        steer,
        handoffPct: ctxPol.HandoffThresholdPct || ctxPol.handoff_threshold_pct || 0,
        pruneTurns: ctxPol.PruneAfterTurns || ctxPol.prune_after_turns || 0,
        editMode: editPol.Mode || editPol.mode || ''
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

  function formatTime(unixSec) {
    if (!unixSec) return '';
    const d = new Date(unixSec * 1000);
    return d.toISOString().slice(0, 16).replace('T', ' ');
  }

  function sessionSubText(s) {
    if (s.archived) return 'archived';
    switch (s.attention_state) {
      case 'handoff': return 'handoff waiting';
      case 'blocked': return '3-strike locked';
      case 'errored': return 'error · action needed';
      case 'running': return `running · ${s.model_id || 'agent'}`;
      case 'waiting_exec': return 'exec waiting · 0 ACP';
      default: return `${s.turn_count || 0} turn${s.turn_count === 1 ? '' : 's'} · ${s.model_id || 'idle'}`;
    }
  }

  function sessionSubDot(s) {
    switch (s.attention_state) {
      case 'handoff': return 'yellow';
      case 'blocked':
      case 'errored': return 'red';
      case 'running': return 'purple';
      case 'waiting_exec': return 'orange';
      default: return 'muted';
    }
  }

  function renderProjectFilterOptions() {
    const sel = el('project-filter');
    if (!sel) return;
    const list = orderedProjects();
    const opts = [
      `<option value="ALL">Project: ALL (MRU · Alt+1..9)</option>`,
      `<option value="GENERAL">[GN] General (${state.generalBucket.session_count || 0})</option>`
    ];
    for (const p of list) {
      opts.push(`<option value="${esc(p.monogram)}">[${esc(p.monogram)}] ${esc(p.display_name)} (${p.session_count || 0})</option>`);
    }
    sel.innerHTML = opts.join('');
    sel.value = state.projectFilter;
    if (sel.value !== state.projectFilter) {
      state.projectFilter = 'ALL';
      sel.value = 'ALL';
    }
  }

  function buildSessionRowHTML(s, isAttnSection) {
    const active = !state.draft && s.id === state.currentSessionId;
    const tone = safeTone(s.accent_token);
    const linkedCount = Array.isArray(s.linked_project_ids) ? s.linked_project_ids.length : 0;
    const extra = linkedCount > 0 ? `<span class="sess-proj-extra">+${linkedCount}</span>` : '';
    const dot = isAttnSection ? '' : `<i class="sdot ${sessionSubDot(s)}"></i>`;
    return `<div class="sess-row${isAttnSection ? ' attn' : ''}${active ? ' active' : ''}" tabindex="0" role="button" data-sid="${esc(s.id)}" data-accent="${tone}">
      <div class="sess-proj-line">${monogramHTML(s.monogram, tone)}<strong>${esc(s.display_name)}</strong>${extra}</div>
      <div class="sess-title">${esc(s.title)}</div>
      <div class="sess-sub">${dot}<span>${esc(sessionSubText(s))}</span></div>
    </div>`;
  }

  function renderSidebarSectionsHTML() {
    if (state.searchResults !== null) {
      const rows = state.searchResults;
      const body = rows.length
        ? rows.map((s) => buildSessionRowHTML(s, s.attention_state === 'handoff' || s.attention_state === 'blocked' || s.attention_state === 'errored')).join('')
        : `<div class="sb-empty">No matching sessions.</div>`;
      return `<div class="sb-sec"><div class="sb-head"><span>RESULTS</span><span>${rows.length}</span></div>${body}</div>`;
    }

    const filterFn = (s) => {
      if (state.projectFilter === 'ALL') return true;
      if (state.projectFilter === 'GENERAL') return !s.primary_project_id;
      if (s.monogram === state.projectFilter) return true;
      const linked = Array.isArray(s.linked_project_ids) ? s.linked_project_ids : [];
      return linked.some((lid) => {
        const p = projectByID(lid);
        return p && p.monogram === state.projectFilter;
      });
    };

    const attn = (state.sessionsBuckets.needs_attention || []).filter(filterFn);
    const active = (state.sessionsBuckets.active_now || []).filter(filterFn);
    const recent = (state.sessionsBuckets.recent || []).filter(filterFn);

    const parts = [];
    if (attn.length) {
      parts.push(`<div class="sb-sec"><div class="sb-head"><span>NEEDS ATTENTION</span><span class="sb-head-attn">${attn.length}</span></div>${attn.map((s) => buildSessionRowHTML(s, true)).join('')}</div>`);
    }
    if (active.length) {
      parts.push(`<div class="sb-sec"><div class="sb-head"><span>ACTIVE NOW</span><span>${active.length}</span></div>${active.map((s) => buildSessionRowHTML(s, false)).join('')}</div>`);
    }
    parts.push(`<div class="sb-sec"><div class="sb-head"><span>RECENT</span><span>${recent.length}</span></div>${recent.length ? recent.map((s) => buildSessionRowHTML(s, false)).join('') : '<div class="sb-empty">No recent sessions.</div>'}</div>`);
    return parts.join('');
  }

  function renderSidebar() {
    renderProjectFilterOptions();
    const sectionsHTML = renderSidebarSectionsHTML();
    const desk = el('sidebar-sections');
    if (desk) desk.innerHTML = sectionsHTML;

    const phoneHost = el('phone-sessions-host');
    if (phoneHost) {
      const filterSel = el('project-filter');
      const filterHTML = filterSel ? filterSel.innerHTML : '';
      phoneHost.innerHTML = `
        <div class="sb-top-row">
          <input type="search" class="search-in" data-phone-search="1" placeholder="Search sessions..." aria-label="Search sessions" value="${esc(state.searchQuery)}" autocomplete="off" />
          <button type="button" class="btn primary" data-action="new-session" aria-label="New session">+ New</button>
        </div>
        <select class="proj-select" data-phone-filter="1" aria-label="Filter by project">${filterHTML}</select>
        <div class="sb-sections">${sectionsHTML}</div>`;
      const pSel = phoneHost.querySelector('[data-phone-filter="1"]');
      if (pSel) pSel.value = state.projectFilter;
    }

    const attnCount = (state.sessionsBuckets.needs_attention || []).length;
    const bnavLabel = el('bnav-sessions-label');
    if (bnavLabel) bnavLabel.textContent = attnCount > 0 ? `Sessions (${attnCount})` : 'Sessions';
    const chatDot = el('rail-chat-dot');
    if (chatDot) chatDot.hidden = attnCount === 0;
  }

  function renderTopStatus() {
    const ws = state.workersSummary || { warm: 0, max_warm: 0, running: 0 };
    const ratioLabel = `${ws.warm || 0}/${ws.max_warm || 0}`;
    const topLabel = el('top-workers-label');
    if (topLabel) topLabel.textContent = ratioLabel;
    const topDot = el('top-workers-dot');
    if (topDot) topDot.className = 'sdot ' + ((ws.running || 0) > 0 ? 'aqua' : 'green');

    const offloadBadge = el('top-offload-badge');
    if (offloadBadge) {
      const leaseCount = Array.isArray(state.offloadLeases) ? state.offloadLeases.length : 0;
      if (leaseCount > 0) {
        offloadBadge.hidden = false;
        offloadBadge.innerHTML = `<i class="sdot orange"></i><span>${leaseCount} lease${leaseCount === 1 ? '' : 's'}</span>`;
      } else {
        offloadBadge.hidden = true;
        offloadBadge.innerHTML = '';
      }
    }

    const warnGroup = el('top-warn-group');
    const worstQ = lowestQuota();
    const showQuotaWarn = worstQ && (worstQ.quota_warning || worstQ.remaining_ratio <= 0.30);
    const curSess = activeSessionObj();
    const showHighCtx = Boolean(curSess && typeof curSess.context_usage_pct === 'number' && curSess.context_usage_pct >= 65);

    const warnParts = [];
    if (showQuotaWarn) {
      const pct = Math.round(Math.max(0, Math.min(1, worstQ.remaining_ratio)) * 100);
      const fillCls = worstQ.remaining_ratio <= 0.05 ? 'low' : 'warn';
      warnParts.push(`<span class="quota-warn-text">Quota ${pct}% <span class="quota-mini"><span class="quota-fill ${fillCls}" style="width:${pct}%"></span><span class="quota-5pct"></span></span></span>`);
    }
    if (showHighCtx) {
      warnParts.push(`<span>Ctx ${curSess.context_usage_pct}%</span>`);
    }
    if (warnGroup) warnGroup.innerHTML = warnParts.join('');

    const phoneBtn = el('phone-workers-btn');
    const phoneDot = el('phone-workers-dot');
    const phoneLabel = el('phone-workers-label');
    if (phoneBtn && phoneDot && phoneLabel) {
      const showPhonePill = (ws.running || 0) > 0 || showQuotaWarn;
      phoneBtn.style.visibility = showPhonePill ? 'visible' : 'hidden';
      if (showQuotaWarn) {
        const pct = Math.round(Math.max(0, Math.min(1, worstQ.remaining_ratio)) * 100);
        phoneDot.className = 'sdot ' + (worstQ.remaining_ratio <= 0.05 ? 'red' : 'yellow');
        phoneLabel.textContent = `${pct}%`;
      } else {
        phoneDot.className = 'sdot aqua';
        phoneLabel.textContent = ratioLabel;
      }
    }

    const flowDot = el('rail-flow-dot');
    if (flowDot) {
      const hasFailed = Boolean(
        state.currentFlow &&
        Array.isArray(state.currentFlow.nodes) &&
        state.currentFlow.nodes.some((n) => isFlowNodeFailed(n) && n.resolution_state === 'unresolved')
      );
      const hasActive = (state.activeFlows || []).some((f) => f.status === 'queued' || f.status === 'running' || f.status === 'failed');
      flowDot.hidden = !hasFailed && !hasActive;
      flowDot.className = 'rail-dot ' + (hasFailed ? 'red' : 'purple');
    }
  }

  function renderHeader() {
    const proj = activeHeaderProject();
    const hdrBtn = el('hdr-proj-btn');
    if (hdrBtn) {
      const extra = proj.linkedCount > 0 ? `+${proj.linkedCount} ▾` : '▾';
      hdrBtn.innerHTML = `${monogramHTML(proj.monogram, proj.accent_token)}<strong class="hdr-proj-name">${esc(proj.display_name)}</strong><span class="hdr-proj-meta" aria-hidden="true">${esc(extra)}</span>`;
    }
    const hdrTitle = el('hdr-title');
    if (hdrTitle) {
      if (state.draft) {
        hdrTitle.textContent = state.draft.title || 'New draft';
      } else if (state.currentSession) {
        hdrTitle.textContent = state.currentSession.title;
      } else {
        hdrTitle.textContent = 'Select or create a session';
      }
    }
  }

  function renderLockAndUnattended() {
    const lockBanner = el('lock-banner');
    const sess = activeSessionObj();
    if (lockBanner) {
      const locked = Boolean(sess && (sess.consecutive_gate_failures >= 3 || sess.attention_state === 'blocked'));
      lockBanner.hidden = !locked;
      if (locked) {
        const desc = el('lock-banner-desc');
        if (desc) {
          const strikes = sess.consecutive_gate_failures || 0;
          desc.textContent = sess.attention_summary
            ? `${sess.attention_summary} (strikes: ${strikes}). Provide guidance to unlock.`
            : `Editing is locked (strikes: ${strikes}). Provide guidance to unlock.`;
        }
      }
    }

    const unattCard = el('unattended-card');
    if (unattCard) {
      const decisions = [];
      for (const cp of state.checkpoints || []) {
        if (!cp.autonomous_decisions_json || cp.autonomous_decisions_json === '[]') continue;
        try {
          const arr = JSON.parse(cp.autonomous_decisions_json);
          if (Array.isArray(arr)) {
            arr.forEach((d) => decisions.push(d));
          }
        } catch (err) {
          // Ignore malformed checkpoint JSON.
        }
      }
      const show = activeUnattended() || decisions.length > 0;
      unattCard.hidden = !show;
      if (show) {
        const rowsHTML = decisions.length
          ? decisions.slice(-5).map((d) => `<div>• <strong>${esc(d.topic || 'Decision')}:</strong> ${esc(d.decision || '')}${d.rationale ? ` (${esc(d.rationale)})` : ''}</div>`).join('')
          : `<div>Reversible decisions will be logged here automatically.</div>`;
        const rewindBtn = sess && state.checkpoints.length
          ? `<button type="button" class="btn" data-action="open-rewind">↺ Rewind</button>`
          : '';
        unattCard.innerHTML = `<div class="unattended-head"><span class="unattended-title">🌙 UNATTENDED DECISIONS (${decisions.length})</span>${rewindBtn}</div>${rowsHTML}`;
      }
    }
  }

  function renderInlineFlowCard() {
    const card = el('inline-flow-card');
    if (!card) return;
    const sess = activeSessionObj();
    const runID = sess && sess.active_flow_run_id ? sess.active_flow_run_id : null;
    const run = runID ? (state.flowsByID[runID] || (state.currentFlow && state.currentFlow.id === runID ? state.currentFlow : null)) : null;
    if (!run) {
      card.hidden = true;
      card.innerHTML = '';
      return;
    }
    const nodes = Array.isArray(run.nodes) ? run.nodes : [];
    const failedNode = nodes.find((n) => isFlowNodeFailed(n) && n.resolution_state === 'unresolved');
    const doneCount = nodes.filter((n) => n.status === 'done').length;
    card.hidden = false;
    card.classList.toggle('has-fail', Boolean(failedNode));

    const stepsHTML = nodes.map((n) => {
      if (n.status === 'done') return `<span class="step-done">✓ ${esc(n.title)}</span>`;
      if (n.status === 'running') return `<span class="step-running">● ${esc(n.title)}</span>`;
      if (isFlowNodeFailed(n)) return `<span class="step-failed">✕ ${esc(n.title)}</span>`;
      return `<span>○ ${esc(n.title)}</span>`;
    }).join(' → ');

    const failActions = failedNode
      ? `<button type="button" class="btn soft-warn" data-action="flow-inline-retry" data-run-id="${esc(run.id)}" data-node-id="${esc(failedNode.id)}">↻ Retry</button>
         <button type="button" class="btn soft-ok" data-action="flow-inline-ack" data-run-id="${esc(run.id)}" data-node-id="${esc(failedNode.id)}">✓ Ack</button>`
      : '';

    const failLabel = failedNode && failedNode.status === 'infra_error' ? 'INFRA ERROR' : 'FAILED';
    const titleText = failedNode
      ? `⎇ FLOW WAVE ${run.current_wave}/${run.total_waves} · ${failLabel}`
      : `⎇ FLOW WAVE ${run.current_wave}/${run.total_waves} · ${doneCount}/${nodes.length}`;

    card.innerHTML = `<div class="inline-flow-head">
      <span class="inline-flow-title">${esc(titleText)}</span>
      <div class="btn-row">${failActions}<button type="button" class="btn" data-action="open-flow" data-run-id="${esc(run.id)}">Canvas ↗</button></div>
    </div><div class="flow-steps">${stepsHTML}</div>`;
  }

  function renderTimeline() {
    const host = el('timeline-host');
    if (!host) return;
    if (state.draft) {
      const proj = activeHeaderProject();
      const note = proj.primary_project_id
        ? `Draft scoped to ${proj.display_name}. Sending the first message creates the session and allocates its workspace.`
        : 'Draft projectless [GN] General chat. Sending the first message creates an isolated scratch workspace; promote it to any project later.';
      host.innerHTML = `<div class="draft-empty">
        <div class="draft-empty-title">${monogramHTML(proj.monogram, proj.accent_token)}<span>${esc(proj.display_name)} (Lazy draft)</span></div>
        <div class="draft-empty-sub">${esc(note)}</div>
      </div>`;
      return;
    }
    if (!state.currentSession) {
      host.innerHTML = `<div class="draft-empty">
        <div class="draft-empty-title">No session selected</div>
        <div class="draft-empty-sub">Pick a session from the sidebar or click + New to start a General or project-scoped chat.</div>
      </div>`;
      return;
    }

    const parts = [];
    for (const ev of state.events) {
      if (ev.kind === 'handoff_card' && state.handoffCard) {
        continue;
      }
      if (ev.kind === 'user_message' || ev.kind === 'user_steer') {
        const prefix = ev.kind === 'user_steer' ? '[Steer] ' : '';
        parts.push(`<div class="turn-user">${esc(prefix + ev.summary_text)}</div>`);
      } else if (ev.kind === 'assistant_message') {
        const meta = `${state.currentSession.role_id || 'agent'} · ${state.currentSession.model_id || ''}`;
        parts.push(`<div class="turn-ai">
          <div class="meta-line"><span><i class="sdot aqua"></i> ${esc(meta)}</span><span>turn ${ev.turn_seq || 0}</span></div>
          <div class="prose">${esc(ev.summary_text)}</div>
        </div>`);
      } else if (ev.kind === 'error') {
        parts.push(`<div class="event-error">${esc(ev.summary_text)}</div>`);
      } else if (ev.kind === 'probe_result') {
        const ok = String(ev.summary_text || '').toLowerCase().includes('passed');
        parts.push(`<div class="${ok ? 'event-probe-ok' : 'event-error'}">${esc(ev.summary_text)}</div>`);
      } else if (ev.kind === 'handoff_reply') {
        parts.push(`<div class="turn-user">${esc(ev.summary_text)}</div>`);
      } else if (ev.kind === 'visual_evidence') {
        parts.push(`<div class="event-delta">${esc(ev.summary_text)}</div>`);
      } else {
        parts.push(`<div class="event-delta">${esc(ev.summary_text)}</div>`);
      }
    }

    if (state.promptQueue && state.promptQueue.length > 0) {
      for (const pq of state.promptQueue) {
        parts.push(`<div class="turn-user">[Queued] ${esc(pq.content)}</div>`);
      }
    }

    host.innerHTML = parts.join('');
  }

  function currentVisualCheck() {
    const manifest = state.evidence && state.evidence.manifest;
    if (!manifest || !Array.isArray(manifest.checks) || manifest.checks.length === 0) return null;
    const idx = Math.min(Math.max(0, state.evCheckIdx), manifest.checks.length - 1);
    return manifest.checks[idx];
  }

  function currentVisualCapture(check) {
    if (!check || !Array.isArray(check.captures) || check.captures.length === 0) return null;
    const idx = Math.min(Math.max(0, state.evViewportIdx), check.captures.length - 1);
    return check.captures[idx];
  }

  function renderEvidenceCard() {
    const card = el('ev-card');
    if (!card) return;
    if (state.draft || !state.evidence || !state.evidence.manifest) {
      card.hidden = true;
      card.innerHTML = '';
      return;
    }
    const manifest = state.evidence.manifest;
    const check = currentVisualCheck();
    if (!check) {
      card.hidden = true;
      card.innerHTML = '';
      return;
    }
    card.hidden = false;
    const mode = check.presentation_mode || 'gate_summary_only';
    const hasFail = check.status === 'failed' || check.status === 'infra_error' ||
      (Array.isArray(check.dom_invariant_violations) && check.dom_invariant_violations.length > 0);
    card.classList.toggle('has-fail', hasFail);

    if (mode === 'gate_summary_only') {
      const summary = manifest.gate_summary_line || `${check.check_name}: ${check.status}`;
      card.innerHTML = `<div class="ev-head"><span>${hasFail ? '✕' : '✓'} GATE EVIDENCE (NO-UI)</span></div>
        <div class="ev-gate-bar">${esc(summary)}</div>`;
      return;
    }

    const captures = Array.isArray(check.captures) ? check.captures : [];
    const cap = currentVisualCapture(check);
    const vpTabs = captures.length > 1
      ? `<div class="ev-tabs">${captures.map((c, i) => `<button type="button" class="ev-tab${i === state.evViewportIdx ? ' active' : ''}" data-action="ev-vp" data-idx="${i}">${esc(c.viewport)}</button>`).join('')}</div>`
      : '';

    let bodyHTML = '';
    if (mode === 'before_after' && cap) {
      const beforeSrc = blobURL(cap.before_blob);
      const afterSrc = blobURL(cap.after_blob);
      const diffPct = typeof cap.pixel_diff_ratio === 'number' ? `${(cap.pixel_diff_ratio * 100).toFixed(2)}%` : 'n/a';
      const beforePane = beforeSrc
        ? `<img class="ev-img" src="${esc(beforeSrc)}" alt="Before capture ${esc(cap.viewport)}" />`
        : `<span class="row-sub">${esc(cap.baseline_status || 'new_surface')}</span>`;
      const afterPane = afterSrc
        ? `<img class="ev-img" src="${esc(afterSrc)}" alt="After capture ${esc(cap.viewport)}" />`
        : `<span class="row-sub">No image blob</span>`;
      bodyHTML = `<div class="ev-stage" tabindex="0" role="button" data-action="open-lightbox" aria-label="Open full-screen comparison lightbox">
        <div class="ev-pane"><span class="ev-pane-label-before">BEFORE · ${esc(cap.viewport)}</span>${beforePane}</div>
        <div class="ev-pane"><span class="ev-pane-label-after">AFTER · ${esc(cap.viewport)} (${esc(diffPct)} diff)</span>${afterPane}</div>
      </div>`;
    } else if (mode === 'gallery_pages') {
      const panes = captures.map((c, i) => {
        const src = blobURL(c.after_blob || c.before_blob);
        const media = src ? `<img class="ev-img" src="${esc(src)}" alt="Page ${i + 1}" />` : '';
        return `<div class="ev-pane"><span class="ev-pane-label-page">Page ${i + 1} / ${captures.length}</span>${media}<span class="row-sub">${esc(c.viewport || '')}</span></div>`;
      }).join('');
      bodyHTML = `<div class="ev-gallery" tabindex="0" role="button" data-action="open-lightbox" aria-label="Open gallery lightbox">${panes}</div>`;
    } else {
      const sorted = captures.slice().sort((a, b) => (b.anomaly_score || b.pixel_diff_ratio || 0) - (a.anomaly_score || a.pixel_diff_ratio || 0));
      const top = sorted.slice(0, 2);
      const rest = sorted.slice(2);
      const topHTML = top.map((c) => `<div>• ${esc(c.viewport)}: diff ${(Number(c.pixel_diff_ratio || 0) * 100).toFixed(2)}% (anomaly ${Number(c.anomaly_score || 0).toFixed(2)})</div>`).join('');
      const restHTML = rest.length
        ? `<details class="code-diff-drawer"><summary><span>Show remaining ${rest.length} capture(s)</span><span class="code-diff-accent">Expand</span></summary><div class="diff-body">${rest.map((c) => `<div>• ${esc(c.viewport)}: ${(Number(c.pixel_diff_ratio || 0) * 100).toFixed(2)}%</div>`).join('')}</div></details>`
        : '';
      bodyHTML = `<div class="ev-pane" tabindex="0" role="button" data-action="open-lightbox" aria-label="Open sweep lightbox">
        <span class="ev-sweep-highlight">Top anomaly highlights: ${top.length} / ${captures.length}</span>
        <div class="ev-sweep-list">${topHTML}</div>
      </div>${restHTML}`;
    }

    const violations = Array.isArray(check.dom_invariant_violations) ? check.dom_invariant_violations : [];
    const vlm = check.vlm_self_inspection;
    const invParts = [];
    if (violations.length === 0) {
      invParts.push(`<span class="ev-inv-ok">✓ DOM invariants PASS</span>`);
    } else {
      invParts.push(`<span class="ev-inv-fail">✕ ${violations.length} DOM violation(s)</span>`);
    }
    if (vlm) {
      const cls = vlm.verdict === 'pass' ? 'ev-inv-ok' : (vlm.verdict === 'vlm_skipped_no_vision' ? 'ev-inv-warn' : 'ev-inv-fail');
      invParts.push(`<span class="${cls}">VLM: ${esc(vlm.verdict)}</span>`);
    }

    const latestCP = (state.checkpoints || []).find((cp) => cp.turn_seq === state.evidence.turn_seq);
    const changedText = latestCP && latestCP.changed_files_text ? latestCP.changed_files_text : '';
    const diffDrawer = changedText
      ? `<details class="code-diff-drawer"><summary><span>▸ Inspect Changed Files</span><span class="code-diff-accent">Expand</span></summary><div class="diff-body">${esc(changedText)}</div></details>`
      : '';

    const quoteHash = cap ? normalizeSHA256(cap.after_blob || cap.diff_blob || cap.before_blob) : '';
    const quoteBtn = quoteHash
      ? `<button type="button" class="btn soft-aqua" data-action="ev-quote" data-hash="${esc(quoteHash)}" data-vp="${esc(cap ? cap.viewport : '')}">📷 Quote to Composer</button>`
      : '';

    const statusBadge = hasFail ? '✕ VISUAL EVIDENCE · ACTION NEEDED' : '✓ VISUAL EVIDENCE · ' + check.check_name;
    const checks = Array.isArray(manifest.checks) ? manifest.checks : [];
    const checkTabs = checks.length > 1
      ? `<div class="ev-tabs">${checks.map((ck, i) => `<button type="button" class="ev-tab${i === state.evCheckIdx ? ' active' : ''}" data-action="ev-check" data-idx="${i}">${esc(ck.check_name)}</button>`).join('')}</div>`
      : '';
    card.innerHTML = `<div class="ev-head"><span>${esc(statusBadge)}</span><div class="btn-row">${checkTabs}${vpTabs}</div></div>
      ${bodyHTML}
      <div class="ev-invariants">${invParts.join('')}</div>
      ${diffDrawer}
      ${quoteBtn ? `<div class="btn-row">${quoteBtn}</div>` : ''}`;
  }

  function clearProbeTimer() {
    if (state.probeTimer) {
      clearTimeout(state.probeTimer);
      state.probeTimer = null;
    }
    state.probeTarget = null;
  }

  function renderHandoffCard() {
    const cardEl = el('handoff-card');
    if (!cardEl) return;
    if (state.draft || !state.handoffCard || !state.handoffCard.card) {
      cardEl.hidden = true;
      cardEl.innerHTML = '';
      state.renderedHandoffCardId = null;
      clearProbeTimer();
      return;
    }
    const hc = state.handoffCard;
    const payload = hc.card;
    const consumed = hc.status !== 'pending' || state.handoffConsumedOverride === hc.id;
    const prevRow = el('ho-free-row');
    const prevIn = el('ho-free-in');
    const sameCard = state.renderedHandoffCardId === hc.id;
    const preserveFreeOpen = Boolean(sameCard && !consumed && prevRow && prevRow.classList.contains('open'));
    const preserveFreeValue = (sameCard && !consumed && prevIn) ? prevIn.value : '';
    cardEl.hidden = false;
    cardEl.classList.toggle('consumed', consumed);

    const commands = Array.isArray(payload.commands) ? payload.commands : [];
    const hasPriv = commands.some((c) => c.risk_badge === 'privileged_or_destructive');
    const warnBadge = hasPriv ? '⚠ Privileged / destructive' : (commands.length ? 'Standard command' : '');

    const cmdHTML = commands.map((c) => {
      const hint = c.host_hint ? `<span class="row-sub">[${esc(c.host_hint)}]</span> ` : '';
      const risk = c.risk_badge === 'privileged_or_destructive' ? `<span class="handoff-risk-badge">⚠</span> ` : '';
      const copyBtn = c.copyable !== false
        ? `<button type="button" class="btn soft-warn" data-action="ho-copy" data-cmd="${esc(c.cmd)}"${consumed ? ' disabled' : ''}>Copy</button>`
        : '';
      return `<div class="cmd-box"><code>${risk}${hint}${esc(c.cmd)}</code>${copyBtn}</div>`;
    }).join('');

    const probeHTML = payload.verify_probe && payload.verify_probe.cmd
      ? `<details class="probe-details"><summary><span>▸ ⚡ Probe Details (Read-Only)</span><span class="probe-details-accent">Inspect</span></summary><div class="probe-details-body"><code>${esc(payload.verify_probe.cmd)}</code></div></details>`
      : '';

    const replies = Array.isArray(payload.quick_replies) ? payload.quick_replies : [];
    const btnHTML = replies.map((qr) => {
      const cls = qr.intent === 'confirm'
        ? 'primary'
        : (qr.intent === 'error' ? 'soft-red' : (qr.intent === 'branch' ? 'soft-aqua' : ''));
      const probeTag = qr.run_verify_probe && qr.intent === 'confirm' && qr.action_mode === 'send' ? ' ⚡Probe' : '';
      return `<button type="button" class="btn ${cls}" data-action="ho-reply" data-reply-id="${esc(qr.id)}"${consumed ? ' disabled' : ''}>${esc(qr.label)}${probeTag}</button>`;
    }).join('');

    const statusLine = consumed
      ? `<div class="handoff-countdown show"><span class="handoff-consumed-msg">✓ Answered (single-use CAS consumed)</span></div>`
      : (state.probeTarget
        ? `<div class="handoff-countdown show"><span>⚡ Sending &amp; running verify_probe in 2.5s: "${esc(state.probeTarget.replyText)}"</span><button type="button" class="btn soft-red" data-action="ho-cancel-probe">Cancel</button></div>`
        : `<div class="handoff-countdown" id="ho-countdown"></div>`);

    const errLine = state.handoffError
      ? `<div class="handoff-error-msg">${esc(state.handoffError)}</div>`
      : '';

    cardEl.innerHTML = `
      <div class="handoff-top">
        <span>⚡ ${esc(payload.title)}</span>
        <span class="handoff-risk-badge">${esc(warnBadge)}</span>
      </div>
      <div class="handoff-reason">${esc(payload.reason)}</div>
      ${cmdHTML}
      ${probeHTML}
      <div id="ho-reply-preview" class="reply-hover-preview"></div>
      <div class="btn-row">
        ${btnHTML}
        <button type="button" class="btn ghost" data-action="ho-open-free"${consumed ? ' disabled' : ''}>Other reply</button>
      </div>
      ${statusLine}
      ${errLine}
      <div class="handoff-free${preserveFreeOpen ? ' open' : ''}" id="ho-free-row">
        <input type="text" id="ho-free-in" value="${esc(preserveFreeValue)}" placeholder="Describe status or paste error log (card: ${esc(hc.id)})" aria-label="Handoff free-text reply"${consumed ? ' disabled' : ''} />
        <button type="button" class="btn soft-ok" data-action="ho-send-free"${consumed ? ' disabled' : ''}>Send</button>
      </div>`;
    state.renderedHandoffCardId = hc.id;
    const nextRow = el('ho-free-row');
    const nextIn = el('ho-free-in');
    if (nextRow) nextRow.classList.toggle('open', preserveFreeOpen);
    if (nextIn && (!sameCard || consumed)) {
      nextIn.value = '';
    } else if (nextIn && preserveFreeValue) {
      nextIn.value = preserveFreeValue;
    }
  }

  function stopWaitingTimer() {
    if (state.waitingTimer) {
      clearInterval(state.waitingTimer);
      state.waitingTimer = null;
    }
  }

  function renderWaitingBanner() {
    const banner = el('waiting-banner');
    if (!banner) return;
    const sess = activeSessionObj();
    if (!sess || sess.attention_state !== 'waiting_exec') {
      banner.hidden = true;
      banner.innerHTML = '';
      stopWaitingTimer();
      return;
    }
    if (!state.waitingSinceMs) {
      state.waitingSinceMs = (sess.updated_at ? sess.updated_at * 1000 : Date.now());
    }
    const draw = () => {
      const elapsed = formatElapsed(Date.now() - state.waitingSinceMs);
      banner.innerHTML = `<i class="sdot orange"></i><span><strong>exec</strong> running (${elapsed} elapsed · 0 ACP held)</span>`;
    };
    banner.hidden = false;
    draw();
    if (!state.waitingTimer) {
      state.waitingTimer = setInterval(draw, 1000);
    }
  }

  function renderAttachmentStrip() {
    const strip = el('attachment-strip');
    if (!strip) return;
    if (!state.attachments.length) {
      strip.hidden = true;
      strip.innerHTML = '';
      return;
    }
    strip.hidden = false;
    strip.innerHTML = state.attachments.map((att, idx) =>
      `<span class="att-chip"><span>${esc(att.label || shortHash(att.sha256))}</span><button type="button" class="att-chip-rm" data-action="rm-att" data-idx="${idx}" aria-label="Remove attachment">×</button></span>`
    ).join('');
  }

  function renderComposerActions() {
    const inp = el('chat-in');
    const hasText = Boolean(inp && inp.value.trim().length > 0);
    const deskBtns = el('state-action-btns');
    const phoneBtns = el('phone-state-btns');
    const strip = el('phone-meta-strip');
    const pmChip = el('phone-meta-chip');
    const unattPill = el('unatt-pill');
    const modelBtn = el('model-btn');
    const askBtn = el('mode-ask');
    const actBtn = el('mode-act');

    const mode = activeMode();
    const unatt = activeUnattended();
    const modelLabel = activeModelID();
    const defaultModel = state.defaultRoleModel ? state.defaultRoleModel.model_id : modelLabel;
    const isNonDefault = mode !== 'act' || modelLabel !== defaultModel || unatt;
    const sess = activeSessionObj();
    const proj = activeHeaderProject();
    const running = isSessionBusy(sess);
    const canSteer = engineSupportsSteer(activeEngineID());

    if (askBtn) askBtn.className = 'mode-btn' + (mode === 'ask_plan' ? ' active-ask' : '');
    if (actBtn) actBtn.className = 'mode-btn' + (mode === 'act' ? ' active-act' : '');
    if (modelBtn) modelBtn.textContent = `${modelLabel} ▾`;
    if (unattPill) unattPill.hidden = !unatt;

    if (strip && pmChip) {
      strip.classList.toggle('show', isNonDefault);
      const dotTone = mode === 'ask_plan' ? 'blue' : (unatt ? 'purple' : 'aqua');
      const modeText = mode === 'ask_plan' ? 'Ask' : 'Act';
      const unattText = unatt ? ' · 🌙 Auto' : '';
      pmChip.innerHTML = `<i class="sdot ${dotTone}"></i><span>${esc(modeText + unattText + ' · ' + modelLabel + ' ▾')}</span>`;
    }

    if (!deskBtns || !phoneBtns) return;

    if (!running) {
      deskBtns.innerHTML = `<button type="button" class="btn primary" data-action="send-msg" data-delivery="send">Send</button>`;
      phoneBtns.innerHTML = `<button type="button" class="phone-icon-btn primary" data-action="send-msg" data-delivery="send" aria-label="Send">↑</button>`;
      return;
    }

    const stopLabel = `■ Stop ${proj.monogram}`;
    if (!hasText) {
      deskBtns.innerHTML = `<button type="button" class="btn soft-red" data-action="stop-session">${esc(stopLabel)}</button>`;
      phoneBtns.innerHTML = `<button type="button" class="phone-icon-btn soft-red" data-action="stop-session" aria-label="Stop ${esc(proj.monogram)}">■</button>`;
      return;
    }

    if (canSteer) {
      deskBtns.innerHTML = `
        <div class="split-wrap">
          <button type="button" class="btn soft-aqua" data-action="send-msg" data-delivery="steer">⚡ Steer</button>
          <button type="button" class="btn soft-aqua" data-action="toggle-split" aria-label="More send options">▾</button>
          <div class="split-pop" id="split-pop">
            <button type="button" class="btn ghost" data-action="send-msg" data-delivery="queue">+ Queue (Next)</button>
          </div>
        </div>
        <button type="button" class="btn soft-red" data-action="stop-session">${esc(stopLabel)}</button>`;
      phoneBtns.innerHTML = `
        <button type="button" class="phone-icon-btn soft-aqua" data-action="send-msg" data-delivery="steer" aria-label="Steer">⚡</button>
        <button type="button" class="phone-icon-btn soft-red" data-action="stop-session" aria-label="Stop ${esc(proj.monogram)}">■</button>`;
    } else {
      deskBtns.innerHTML = `
        <button type="button" class="btn soft-aqua" data-action="send-msg" data-delivery="queue">+ Queue (Next)</button>
        <button type="button" class="btn soft-red" data-action="stop-session">${esc(stopLabel)}</button>`;
      phoneBtns.innerHTML = `
        <button type="button" class="phone-icon-btn soft-aqua" data-action="send-msg" data-delivery="queue" aria-label="Queue Next">+</button>
        <button type="button" class="phone-icon-btn soft-red" data-action="stop-session" aria-label="Stop ${esc(proj.monogram)}">■</button>`;
    }
  }

  function renderChatView() {
    renderHeader();
    renderLockAndUnattended();
    renderInlineFlowCard();
    renderTimeline();
    renderEvidenceCard();
    renderHandoffCard();
    renderWaitingBanner();
    renderAttachmentStrip();
    renderComposerActions();
  }

  function isFlowNodeFailed(n) {
    return Boolean(n && (n.status === 'failed' || n.status === 'infra_error'));
  }

  function flowNodeClass(n) {
    if (n.status === 'done') return 'done';
    if (isFlowNodeFailed(n)) return n.resolution_state === 'unresolved' ? 'failed' : 'resolved';
    if (n.status === 'canceled') return 'resolved';
    if (n.status === 'running') return n.kind === 'exec' ? 'exec' : 'review';
    return 'queued';
  }

  function flowNodeStatusLabel(n) {
    if (n.status === 'done') return { text: 'DONE', cls: 'node-st-done' };
    if (isFlowNodeFailed(n)) {
      const fallback = n.status === 'infra_error' ? 'INFRA ERROR' : 'FAILED';
      const text = n.resolution_state && n.resolution_state !== 'unresolved'
        ? n.resolution_state.toUpperCase()
        : fallback;
      return { text, cls: n.resolution_state === 'unresolved' ? 'node-st-failed' : '' };
    }
    if (n.status === 'running') return n.kind === 'exec'
      ? { text: 'EXEC', cls: 'node-st-exec' }
      : { text: 'RUNNING', cls: 'node-st-review' };
    if (n.status === 'skipped') return { text: 'SKIPPED', cls: '' };
    if (n.status === 'canceled') return { text: 'CANCELED', cls: '' };
    return { text: 'QUEUED', cls: '' };
  }

  function buildFlowNodeHTML(n) {
    const proj = n.project_id ? projectByID(n.project_id) : null;
    const mono = proj ? proj.monogram : 'GN';
    const tone = proj ? safeTone(proj.accent_token) : 'neutral';
    const st = flowNodeStatusLabel(n);
    const sel = n.id === state.selectedNodeId ? ' selected' : '';
    const sub = n.kind === 'exec'
      ? `0 ACP · lock:${n.lock_class || 'light'}`
      : `agent · wave ${n.wave_index || 1}`;
    return `<div class="dag-node ${flowNodeClass(n)}${sel}" tabindex="0" role="button" data-action="inspect-node" data-node-id="${esc(n.id)}">
      <div class="node-top">${monogramHTML(mono, tone)}<span class="${st.cls}">${esc(st.text)}</span></div>
      <div class="node-title">${esc(n.title)}</div>
      <div class="node-sub">${esc(sub)}</div>
    </div>`;
  }

  function renderNodeInspector() {
    const panel = el('node-inspector');
    if (!panel) return;
    const run = state.currentFlow;
    if (!run || !Array.isArray(run.nodes) || !run.nodes.length) {
      panel.innerHTML = `<div class="sb-head"><span>NODE INSPECTOR</span><span class="inspector-st">—</span></div><div class="row-sub">No flow run loaded.</div>`;
      return;
    }
    const n = run.nodes.find((x) => x.id === state.selectedNodeId) || run.nodes[0];
    state.selectedNodeId = n.id;

    const logLines = [];
    logLines.push(`kind: ${n.kind} · wave: ${n.wave_index || 1} · lock: ${n.lock_class || 'light'}`);
    if (n.resolution_state && (isFlowNodeFailed(n) || n.status === 'skipped')) logLines.push(`resolution: ${n.resolution_state}`);
    if (n.error_summary) logLines.push(`[error] ${n.error_summary}`);
    else if (n.prompt_spec) logLines.push(n.prompt_spec);

    let controls = '';
    const hasChat = n.kind === 'agent' && Boolean(n.worker_session_id);
    const chatBtn = hasChat
      ? `<button type="button" class="btn primary" data-action="flow-open-session" data-sid="${esc(n.worker_session_id)}">💬 Back to Chat</button>`
      : '';

    if (n.status === 'done') {
      controls = chatBtn ? `<div class="btn-row">${chatBtn}</div>` : '';
    } else if (n.status === 'running' && n.kind === 'exec') {
      controls = `<div class="btn-row"><button type="button" class="btn soft-red" data-action="flow-node-op" data-op="cancel" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">■ Cancel</button></div>`;
    } else if (n.status === 'running') {
      controls = `<input type="text" class="search-in" id="node-steer-in" placeholder="Steer running node..." aria-label="Steer running node" />
        <div class="btn-row">
          <button type="button" class="btn soft-aqua" data-action="flow-node-op" data-op="steer" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">⚡ Steer</button>
          ${chatBtn}
        </div>`;
    } else if (isFlowNodeFailed(n)) {
      const ackBtn = n.resolution_state === 'unresolved'
        ? `<button type="button" class="btn soft-ok" data-action="flow-node-ack" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">✓ Ack</button>`
        : '';
      controls = `<div class="btn-row">
        <button type="button" class="btn soft-warn" data-action="flow-node-op" data-op="retry" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">↻ Retry</button>
        ${ackBtn}
        <button type="button" class="btn ghost" data-action="flow-node-op" data-op="skip" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">Skip</button>
      </div>${chatBtn ? `<div class="btn-row">${chatBtn}</div>` : ''}`;
    } else if (n.status === 'skipped' || n.status === 'canceled') {
      const ackBtn = n.status === 'skipped' && n.resolution_state === 'unresolved'
        ? `<button type="button" class="btn soft-ok" data-action="flow-node-ack" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">✓ Ack</button>`
        : '';
      controls = (ackBtn || chatBtn) ? `<div class="btn-row">${ackBtn}${chatBtn}</div>` : '';
    } else {
      controls = `<div class="btn-row">
        <button type="button" class="btn ghost" data-action="flow-node-op" data-op="skip" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">Skip / Cancel</button>
      </div>`;
    }

    panel.innerHTML = `<div class="sb-head"><span>NODE INSPECTOR</span><span class="inspector-st">${esc(String(n.status || '').toUpperCase())}</span></div>
      <div class="inspector-title">${esc(n.title)}</div>
      <pre class="inspector-log">${esc(logLines.join('\n'))}</pre>
      ${controls}`;
  }

  function setupNowObserver() {
    const canvas = el('dag-canvas');
    const divider = el('now-divider');
    const btn = el('nowBtn');
    if (!canvas || !divider || !btn) return;
    if (state.nowObserver) {
      state.nowObserver.disconnect();
      state.nowObserver = null;
    }
    if (typeof IntersectionObserver === 'function') {
      state.nowObserver = new IntersectionObserver((entries) => {
        const entry = entries[0];
        if (!entry) return;
        const visibleView = el('view-flow') && el('view-flow').classList.contains('active');
        btn.classList.toggle('show', visibleView && !entry.isIntersecting);
      }, { root: canvas, threshold: 0.01 });
      state.nowObserver.observe(divider);
    } else {
      updateNowVisibilityFallback();
    }
  }

  function updateNowVisibilityFallback() {
    const canvas = el('dag-canvas');
    const divider = el('now-divider');
    const btn = el('nowBtn');
    if (!canvas || !divider || !btn) return;
    const cr = canvas.getBoundingClientRect();
    const dr = divider.getBoundingClientRect();
    const out = dr.right < cr.left || dr.left > cr.right || dr.bottom < cr.top || dr.top > cr.bottom;
    btn.classList.toggle('show', out && cr.width > 0);
  }

  function renderFlowView() {
    const runSel = el('flow-run-select');
    const meta = el('flow-run-meta');
    const doneRow = el('dag-done-row');
    const activeWaves = el('dag-active-waves');

    if (runSel) {
      const flows = state.activeFlows || [];
      if (!flows.length) {
        runSel.innerHTML = `<option value="">No flow runs</option>`;
      } else {
        runSel.innerHTML = flows.map((f) => `<option value="${esc(f.id)}">${esc(f.title)} (${esc(f.status)})</option>`).join('');
        if (state.currentFlowId) runSel.value = state.currentFlowId;
      }
    }

    const run = state.currentFlow;
    if (!run || !Array.isArray(run.nodes)) {
      if (meta) meta.textContent = '';
      if (doneRow) doneRow.innerHTML = `<div class="sb-empty">No completed nodes.</div>`;
      if (activeWaves) activeWaves.innerHTML = `<div class="sb-empty">No active flow nodes.</div>`;
      renderNodeInspector();
      return;
    }

    if (meta) {
      meta.textContent = `wave ${run.current_wave}/${run.total_waves} · ${run.status}`;
    }

    const doneNodes = run.nodes
      .filter((n) => n.status === 'done')
      .sort((a, b) => (a.completed_order || 0) - (b.completed_order || 0));
    const rightNodes = run.nodes.filter((n) => n.status !== 'done');

    if (doneRow) {
      doneRow.innerHTML = doneNodes.length
        ? doneNodes.map((n) => buildFlowNodeHTML(n)).join('')
        : `<div class="sb-empty">No completed nodes yet.</div>`;
    }

    if (activeWaves) {
      if (!rightNodes.length) {
        activeWaves.innerHTML = `<div class="sb-empty">All nodes completed.</div>`;
      } else {
        const byWave = new Map();
        for (const n of rightNodes) {
          const w = n.wave_index || 1;
          if (!byWave.has(w)) byWave.set(w, []);
          byWave.get(w).push(n);
        }
        const keys = Array.from(byWave.keys()).sort((a, b) => a - b);
        activeWaves.innerHTML = keys.map((w) => `<div class="dag-row">${byWave.get(w).map((n) => buildFlowNodeHTML(n)).join('')}</div>`).join('');
      }
    }

    renderNodeInspector();
    setupNowObserver();
  }

  function renderOpsView() {
    const host = el('ops-host');
    if (!host) return;
    if (!state.opsData) {
      host.innerHTML = `<div class="sb-empty">Loading ops status...</div>`;
      return;
    }
    const incidents = Array.isArray(state.opsData.incidents) ? state.opsData.incidents : [];
    const facts = Array.isArray(state.opsData.reversible_facts) ? state.opsData.reversible_facts : [];
    const inspector = state.opsData.engine_inspector || {};
    const engines = inspector.engines || {};
    const profiles = inspector.profiles || {};
    const audits = inspector.audits || {};
    const kFlags = state.opsData.knowledge_flags || {};

    const incHTML = incidents.length
      ? incidents.map((iv) => {
        const jumpBtn = iv.rolling_session_id
          ? `<button type="button" class="btn" data-action="flow-open-session" data-sid="${esc(iv.rolling_session_id)}">Open</button>`
          : '';
        return `<div class="list-row">
          <div class="row-main">
            <div class="row-title">${esc(iv.job_id)}</div>
            <div class="row-sub">severity: ${iv.last_severity} · cooldown: ${iv.cooldown_sec}s${iv.last_fingerprint ? ` · fp: ${esc(iv.last_fingerprint)}` : ''}</div>
          </div>
          ${jumpBtn}
        </div>`;
      }).join('')
      : `<div class="sb-empty">0 unresolved incidents.</div>`;

    const factsHTML = facts.length
      ? facts.map((f) => `<div class="list-row">
        <div class="row-main">
          <div class="row-title">${esc(f.subject)}</div>
          <div class="row-sub">${esc(f.project_id)} · ${esc(f.sha.slice(0, 8))} · ${esc(formatTime(f.timestamp))}</div>
        </div>
        <button type="button" class="btn soft-warn" data-action="undo-fact" data-sha="${esc(f.sha)}" data-project-id="${esc(f.project_id)}">↺ Undo</button>
      </div>`).join('')
      : `<div class="sb-empty">No reversible .ace/facts.md commits in the 7-day window.</div>`;

    const engineRows = Object.keys(engines).sort().map((id) => {
      const e = engines[id] || {};
      const steer = (e.SupportsMidTurnSteer ?? e.supports_mid_turn_steer) ? 'ON' : 'Queue';
      const fork = (e.SupportsSessionFork ?? e.supports_session_fork) ? 'ON' : 'OFF';
      const load = (e.SupportsSessionLoad ?? e.supports_session_load) ? 'ON' : 'OFF';
      const hook = (e.SupportsPreToolUseHook ?? e.supports_pre_tool_use_hook) ? 'ON' : 'OFF';
      const cmd = e.Command || e.command || '';
      return `<div class="list-row"><div class="row-main">
        <div class="row-title">${esc(id)} · ${esc(cmd)}</div>
        <div class="row-sub">steer:${steer} · fork:${fork} · load:${load} · PreToolUse:${hook}</div>
      </div></div>`;
    }).join('');

    const profRows = Object.keys(profiles).sort().map((id) => {
      const p = profiles[id] || {};
      const es = p.EditStrategy || p.edit_strategy || {};
      const tp = p.ToolPreset || p.tool_preset || {};
      const cp = p.ContextPolicy || p.context_policy || {};
      const ep = p.EnginePassthrough || p.engine_passthrough || {};
      const wp = p.WorkflowPolicy || p.workflow_policy || {};
      return `<div class="list-row"><div class="row-main">
        <div class="row-title">${esc(id)}</div>
        <div class="row-sub">edit:${esc(es.Mode || es.mode || 'default')} (${es.MaxSingleEditLines ?? es.max_single_edit_lines ?? 0}L) · tools:${esc(tp.Preset || tp.preset || 'standard')} · handoff:${cp.HandoffThresholdPct ?? cp.handoff_threshold_pct ?? 0}% · prune:${cp.PruneAfterTurns ?? cp.prune_after_turns ?? 0}T · trace:${esc(ep.ReasoningTraceMode || ep.reasoning_trace_mode || '')} · review:${esc(wp.ReviewStrictness || wp.review_strictness || '')}</div>
      </div></div>`;
    }).join('');

    const auditRows = Object.keys(audits).sort().map((role) => {
      const a = audits[role] || {};
      const warns = Array.isArray(a.warnings) && a.warnings.length ? a.warnings.join('; ') : 'no warnings';
      return `<div class="list-row"><div class="row-main">
        <div class="row-title">role:${esc(role)} · ${a.passed ? 'PASS' : 'WARN'}</div>
        <div class="row-sub">cache:${esc(a.cache_hint_mode || '')} · ${esc(warns)}</div>
      </div></div>`;
    }).join('');

    const staleTerms = Array.isArray(kFlags.stale_terms) ? kFlags.stale_terms.join(', ') : '';
    const grandfathered = Array.isArray(kFlags.grandfathered_skills) ? kFlags.grandfathered_skills.join(', ') : '';

    host.innerHTML = `
      <div>
        <div class="sb-head"><span>INCIDENTS &amp; SCHEDULED JOBS</span><span>${incidents.length} tracked</span></div>
        ${incHTML}
      </div>
      <div>
        <div class="sb-head"><span>KNOWLEDGE HYGIENE · .ace/facts.md (7d Undo)</span><span>${facts.length} reversible</span></div>
        ${factsHTML}
      </div>
      <div>
        <div class="sb-head"><span>ACTIVE ENGINES &amp; MODEL PROFILES (Layer A / B)</span></div>
        ${engineRows || '<div class="sb-empty">No engines configured.</div>'}
        ${profRows}
        ${auditRows}
      </div>
      <div>
        <div class="sb-head"><span>KNOWLEDGE FLAGS</span></div>
        <div class="list-row"><div class="row-main">
          <div class="row-title">Stale terms &amp; grandfathered skills</div>
          <div class="row-sub">stale: ${esc(staleTerms || 'none')} · grandfathered: ${esc(grandfathered || 'none')}</div>
        </div></div>
      </div>`;
  }

  function switchView(v) {
    state.view = v;
    document.querySelectorAll('.view').forEach((node) => {
      node.classList.toggle('active', node.id === `view-${v}`);
    });
    document.querySelectorAll('.rail-btn, .bnav-btn').forEach((btn) => {
      btn.classList.toggle('active', btn.dataset.view === v);
    });
    if (v === 'sessions') renderSidebar();
    if (v === 'flow') {
      renderFlowView();
      refreshFlowList().catch((err) => showToast(err.message, true));
    }
    if (v === 'ops') {
      loadOps().catch((err) => showToast(err.message, true));
    }
  }

  function closeModal() {
    state.modalKind = null;
    state.stopAllToken = null;
    state.paletteLoadSeq++;
    const backdrop = el('modal-backdrop');
    if (backdrop) backdrop.classList.remove('open');
  }

  function renderPaletteSessionsList(sessions) {
    const host = el('palette-sessions');
    if (!host) return;
    const list = Array.isArray(sessions) ? sessions.slice(0, 8) : [];
    host.innerHTML = list.length
      ? list.map((s) => `<div class="list-row modal-clickable" tabindex="0" role="button" data-action="palette-select-session" data-sid="${esc(s.id)}"><div class="row-title">${monogramHTML(s.monogram, s.accent_token)}<span>${esc(s.title)}</span>${s.archived ? '<span class="row-sub">(archived)</span>' : ''}</div></div>`).join('')
      : `<div class="sb-empty">No matching sessions.</div>`;
  }

  async function refreshPaletteSessions() {
    if (state.modalKind !== 'palette') return;
    const inp = el('palette-search');
    const q = inp ? inp.value.trim() : '';
    const seq = ++state.paletteLoadSeq;
    if (!q && !state.includeArchive) {
      renderPaletteSessionsList(allSessionsFlat());
      return;
    }
    const params = new URLSearchParams();
    params.set('project', 'ALL');
    if (q) params.set('q', q);
    if (state.includeArchive) params.set('include_archive', 'true');
    const data = await apiFetch(`/api/v1/sessions?${params.toString()}`);
    if (seq !== state.paletteLoadSeq || state.modalKind !== 'palette') return;
    renderPaletteSessionsList(data && Array.isArray(data.sessions) ? data.sessions : []);
  }

  function renderLightboxModalHTML() {
    const check = currentVisualCheck();
    const cap = currentVisualCapture(check);
    const vp = cap ? cap.viewport : '';
    const beforeSrc = cap ? blobURL(cap.before_blob) : '';
    const afterSrc = cap ? blobURL(cap.after_blob) : '';
    const diffSrc = cap ? blobURL(cap.diff_blob) : '';
    const diffPct = cap && typeof cap.pixel_diff_ratio === 'number' ? `${(cap.pixel_diff_ratio * 100).toFixed(2)}%` : 'n/a';

    let stageHTML = '';
    if (state.evCompare === 'side') {
      stageHTML = `<div class="ev-stage">
        <div class="ev-pane"><span class="ev-pane-label-before">BEFORE · ${esc(vp)}</span>${beforeSrc ? `<img class="ev-img" src="${esc(beforeSrc)}" alt="Before" />` : '<span class="row-sub">new_surface</span>'}</div>
        <div class="ev-pane"><span class="ev-pane-label-after">AFTER · ${esc(vp)}</span>${afterSrc ? `<img class="ev-img" src="${esc(afterSrc)}" alt="After" />` : '<span class="row-sub">No image</span>'}</div>
      </div>`;
    } else if (state.evCompare === 'slider') {
      const imgs = (beforeSrc || afterSrc)
        ? `<div class="lightbox-slider-stage" id="lb-slider-stage" style="--split-pct:${state.evSliderPct}%">
            ${beforeSrc ? `<img src="${esc(beforeSrc)}" alt="Before layer" />` : ''}
            ${afterSrc ? `<img class="lightbox-slider-after" src="${esc(afterSrc)}" alt="After layer" />` : ''}
          </div>`
        : `<div class="lightbox-diff-note">No raster images available for slider comparison.</div>`;
      stageHTML = `<div class="ev-pane">${imgs}
        <input type="range" class="lightbox-range" id="lb-range" min="0" max="100" value="${state.evSliderPct}" aria-label="Before After comparison slider" />
        <span id="lb-slider-val" class="row-sub">${state.evSliderPct}% After / ${100 - state.evSliderPct}% Before</span>
      </div>`;
    } else {
      stageHTML = `<div class="ev-pane">
        <div class="lightbox-diff-note">Diff highlight · ${esc(vp)} · ${esc(diffPct)} changed pixels</div>
        ${diffSrc ? `<img class="ev-img" src="${esc(diffSrc)}" alt="Diff highlight" />` : '<span class="row-sub">No diff heatmap blob persisted.</span>'}
      </div>`;
    }

    return `<div class="modal-title" id="modal-title-heading"><span>Visual Evidence (${esc(vp)})</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
      <div class="ev-tabs">
        <button type="button" class="ev-tab${state.evCompare === 'side' ? ' active' : ''}" data-action="lb-mode" data-mode="side">Side-by-Side</button>
        <button type="button" class="ev-tab${state.evCompare === 'slider' ? ' active' : ''}" data-action="lb-mode" data-mode="slider">⇄ Slider</button>
        <button type="button" class="ev-tab${state.evCompare === 'diff' ? ' active' : ''}" data-action="lb-mode" data-mode="diff">Diff Highlight</button>
      </div>
      ${stageHTML}`;
  }

  async function openModal(kind) {
    state.modalKind = kind;
    state.stopAllToken = null;
    const box = el('modal-box');
    const backdrop = el('modal-backdrop');
    if (!box || !backdrop) return;
    box.classList.toggle('wide', kind === 'lightbox');

    if (kind === 'models') {
      if (!state.opsData) {
        try {
          await loadOps();
        } catch (err) {
          showToast(err.message, true);
        }
      }
      const choices = availableModelChoices();
      const curModel = activeModelID();
      const curEng = activeEngineID();
      const body = choices.length
        ? choices.map((m, idx) => {
          const same = m.model_id === curModel && (!curEng || m.engine_id === curEng);
          return `<div class="list-row modal-list-card">
            <div class="row-main">
              <div class="row-title">${esc(m.label)} (${esc(m.role)})</div>
              <div class="row-sub">${esc(m.engine_id)} · edit:${esc(m.editMode || 'default')} · handoff:${m.handoffPct}% · prune:${m.pruneTurns}T · steer:${m.steer ? 'ON' : 'Queue'}</div>
            </div>
            ${same ? `<span class="static-badge">Current (KV preserved)</span>` : `<button type="button" class="btn soft-warn" data-action="apply-model" data-idx="${idx}">⚠ Rebuild prefix</button>`}
          </div>`;
        }).join('')
        : `<div class="sb-empty">No model bindings returned by /api/v1/ops.</div>`;
      box.innerHTML = `<div class="modal-title" id="modal-title-heading"><span>Model &amp; Profile Switcher</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>${body}`;
    } else if (kind === 'workers') {
      const ws = state.workersSummary || { warm: 0, max_warm: 0, running: 0 };
      const worstQ = lowestQuota();
      const qPct = worstQ ? Math.round(Math.max(0, Math.min(1, worstQ.remaining_ratio)) * 100) : 100;
      const qFillCls = worstQ && worstQ.remaining_ratio <= 0.05 ? 'low' : (worstQ && worstQ.remaining_ratio <= 0.30 ? 'warn' : '');
      const running = state.sessionsBuckets.active_now || [];
      const rows = running.length
        ? running.map((s) => `<div class="list-row">
          <div class="row-main"><div class="row-title">${monogramHTML(s.monogram, s.accent_token)}<span>${esc(s.title)}</span></div><div class="row-sub">${esc(s.engine_id)} · ${esc(s.model_id)} · ${esc(s.attention_state)}</div></div>
          <button type="button" class="btn soft-red" data-action="stop-specific" data-sid="${esc(s.id)}">■ Stop ${esc(s.monogram)}</button>
        </div>`).join('')
        : `<div class="sb-empty">0 active workers running.</div>`;
      const stopAllBtn = running.length > 0 || (ws.warm || 0) > 0
        ? `<div class="btn-row modal-foot"><button type="button" class="btn soft-red" id="stop-all-btn" data-action="stop-all">⚠ Stop All (${running.length || ws.warm})</button></div>`
        : '';
      box.innerHTML = `<div class="modal-title" id="modal-title-heading"><span>Active Workers &amp; Quota</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
        <div class="probe-preview">
          <span>Workers <strong>${ws.warm || 0}/${ws.max_warm || 0}</strong></span>
          <span>Quota ${qPct}% <span class="quota-mini"><span class="quota-fill ${qFillCls}" style="width:${qPct}%"></span><span class="quota-5pct"></span></span></span>
          <span>Leases: ${(state.offloadLeases || []).length}</span>
        </div>
        ${rows}
        ${stopAllBtn}`;
    } else if (kind === 'session-menu') {
      const sess = activeSessionObj();
      const proj = activeHeaderProject();
      const unatt = activeUnattended();
      const projAction = sess
        ? `<div class="list-row"><div class="row-main"><div class="row-title">${sess.primary_project_id ? 'Linked projects' : 'Promote to project'}</div><div class="row-sub">${sess.primary_project_id ? 'Update linked_project_ids' : 'Bind [GN] General session to a git project'}</div></div><button type="button" class="btn" data-action="open-project-link">Open</button></div>`
        : '';
      const rewindAction = sess && state.checkpoints.length > 0
        ? `<div class="list-row"><div class="row-main"><div class="row-title">↺ Rewind checkpoint</div><div class="row-sub">Restore code, both, or compress context</div></div><button type="button" class="btn" data-action="open-rewind">Open</button></div>`
        : '';
      const handoffAction = sess
        ? `<div class="list-row"><div class="row-main"><div class="row-title">Context handoff (/handoff)</div><div class="row-sub">Prune and summarize into a successor session</div></div><button type="button" class="btn" data-action="run-handoff">Run</button></div>`
        : '';
      const deleteAction = sess
        ? `<div class="list-row"><div class="row-main"><div class="row-title">Delete session</div><div class="row-sub">Stops workers and deletes session history</div></div><button type="button" class="btn soft-red" data-action="delete-session">Delete</button></div>`
        : '';
      box.innerHTML = `<div class="modal-title" id="modal-title-heading"><span>Session Menu (${esc(proj.monogram)} ${esc(proj.display_name)})</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
        <div class="list-row"><div class="row-main"><div class="row-title">🌙 Unattended mode</div><div class="row-sub">${unatt ? 'ON (logging reversible decisions)' : 'OFF (standard interactive mode)'}</div></div><button type="button" class="btn ${unatt ? 'soft-purple' : ''}" data-action="toggle-unattended">${unatt ? 'Turn OFF' : 'Turn ON'}</button></div>
        ${projAction}${rewindAction}${handoffAction}${deleteAction}`;
    } else if (kind === 'project-link') {
      const sess = activeSessionObj();
      if (!sess) {
        box.innerHTML = `<div class="modal-title" id="modal-title-heading"><span>Project Settings</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div><div class="sb-empty">Send a message first to materialize this draft session.</div>`;
      } else {
        const isGeneral = !sess.primary_project_id;
        const projects = orderedProjects();
        const linkedSet = new Set(Array.isArray(sess.linked_project_ids) ? sess.linked_project_ids : []);
        const primarySelect = isGeneral
          ? `<label class="row-sub" for="promote-primary-sel">Promote [GN] General to primary project:</label>
             <select class="proj-select" id="promote-primary-sel">
               <option value="">Keep [GN] General</option>
               ${projects.map((p) => `<option value="${esc(p.id)}">[${esc(p.monogram)}] ${esc(p.display_name)}</option>`).join('')}
             </select>`
          : `<div class="row-sub">Primary: ${monogramHTML(sess.monogram, sess.accent_token)} <strong>${esc(sess.display_name)}</strong> · Branch: <code>${esc(sess.git_branch || 'none')}</code></div>`;
        const linkChecks = projects
          .filter((p) => p.id !== sess.primary_project_id)
          .map((p) => `<label class="modal-check-row"><input type="checkbox" name="linked-proj" value="${esc(p.id)}"${linkedSet.has(p.id) ? ' checked' : ''} />${monogramHTML(p.monogram, p.accent_token)}<span>${esc(p.display_name)}</span></label>`)
          .join('');
        box.innerHTML = `<div class="modal-title" id="modal-title-heading"><span>${isGeneral ? 'Promote [GN] General / Link Projects' : 'Project &amp; Linked Repos'}</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
          ${primarySelect}
          <div class="row-sub">Worktree: <code>${esc(sess.worktree_path || '')}</code></div>
          <div class="sb-head"><span>LINKED PROJECTS (Read-Only cross-repo)</span></div>
          <div>${linkChecks || '<div class="sb-empty">No other projects configured.</div>'}</div>
          <div class="btn-row modal-foot"><button type="button" class="btn primary" data-action="save-project-link">${isGeneral ? 'Apply / Promote' : 'Save links'}</button></div>`;
      }
    } else if (kind === 'rewind') {
      const sess = activeSessionObj();
      const latestCP = (state.checkpoints || [])[0];
      if (!sess || !latestCP) {
        box.innerHTML = `<div class="modal-title" id="modal-title-heading"><span>↺ Rewind</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div><div class="sb-empty">No checkpoints recorded for this session.</div>`;
      } else {
        let skipped = latestCP.skipped_paths || [];
        try {
          const prev = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sess.id)}/rewind`, {
            method: 'POST',
            json: { turn_seq: latestCP.turn_seq, mode: 'preview' }
          });
          if (prev && Array.isArray(prev.skipped_paths)) skipped = prev.skipped_paths;
        } catch (err) {
          showToast(err.message, true);
        }
        const skippedText = skipped.length ? skipped.join(', ') : 'none';
        box.innerHTML = `<div class="modal-title" id="modal-title-heading"><span>↺ Rewind Checkpoint (Turn #${latestCP.turn_seq})</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
          <div class="row-sub">Restore Both stops the active worker and replays pruned turns into a fresh session.</div>
          <div class="modal-warn-box">Skipped paths (not restored): ${esc(skippedText)}</div>
          <div class="btn-row">
            <button type="button" class="btn soft-ok" data-action="do-rewind" data-mode="code_only" data-turn="${latestCP.turn_seq}">Code Only</button>
            <button type="button" class="btn soft-aqua" data-action="do-rewind" data-mode="both" data-turn="${latestCP.turn_seq}">Restore Both</button>
            <button type="button" class="btn" data-action="do-rewind" data-mode="context_only" data-turn="${latestCP.turn_seq}">Context Only</button>
          </div>`;
      }
    } else if (kind === 'compose-menu') {
      const mode = activeMode();
      const unatt = activeUnattended();
      const sess = activeSessionObj();
      const queueRow = isSessionBusy(sess)
        ? `<div class="list-row"><div class="row-main"><div class="row-title">+ Queue (Next turn)</div><div class="row-sub">Append current input without interrupting</div></div><button type="button" class="btn soft-aqua" data-action="compose-queue">+ Queue</button></div>`
        : '';
      box.innerHTML = `<div class="modal-title" id="modal-title-heading"><span>Composer Options</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
        <div class="list-row"><div class="row-main"><div class="row-title">📎 Attach file / screenshot</div><div class="row-sub">Uploads to content-addressed blob storage</div></div><button type="button" class="btn" data-action="trigger-attach">Attach</button></div>
        <div class="list-row"><div class="row-main"><div class="row-title">Mode (KV preserved)</div><div class="row-sub">Current: ${mode === 'ask_plan' ? 'Ask (read-only)' : 'Act (editable)'}</div></div><div class="btn-row"><button type="button" class="btn ${mode === 'ask_plan' ? 'soft-aqua' : ''}" data-action="set-mode" data-mode="ask_plan">Ask</button><button type="button" class="btn ${mode === 'act' ? 'soft-ok' : ''}" data-action="set-mode" data-mode="act">Act</button></div></div>
        <div class="list-row"><div class="row-main"><div class="row-title">◈ Model profile</div><div class="row-sub">${esc(activeModelID())}</div></div><button type="button" class="btn" data-action="open-models">Switch ▾</button></div>
        <div class="list-row"><div class="row-main"><div class="row-title">🌙 Unattended mode</div><div class="row-sub">${unatt ? 'ON' : 'OFF'}</div></div><button type="button" class="btn ${unatt ? 'soft-purple' : ''}" data-action="toggle-unattended">${unatt ? 'Turn OFF' : 'Turn ON'}</button></div>
        ${queueRow}`;
    } else if (kind === 'new-session') {
      const projects = orderedProjects();
      const projRows = projects.map((p) => `<div class="list-row">
        <div class="row-main"><div class="row-title">${monogramHTML(p.monogram, p.accent_token)}<span>${esc(p.display_name)}</span></div><div class="row-sub">Lazy project-scoped draft (worktree allocated on first message)</div></div>
        <button type="button" class="btn soft-aqua" data-action="start-draft" data-project-id="${esc(p.id)}">Start</button>
      </div>`).join('');
      box.innerHTML = `<div class="modal-title" id="modal-title-heading"><span>+ New Session (Lazy)</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
        <div class="list-row">
          <div class="row-main"><div class="row-title">${monogramHTML('GN', 'neutral')}<span>General (Projectless)</span></div><div class="row-sub">Isolated scratch workspace; promote to any project later</div></div>
          <button type="button" class="btn primary" data-action="start-draft" data-project-id="">Start</button>
        </div>
        ${projRows}`;
    } else if (kind === 'lightbox') {
      box.innerHTML = renderLightboxModalHTML();
    } else {
      const sessions = allSessionsFlat().slice(0, 8);
      const sessHTML = sessions.map((s) => `<div class="list-row modal-clickable" tabindex="0" role="button" data-action="palette-select-session" data-sid="${esc(s.id)}">
        <div class="row-title">${monogramHTML(s.monogram, s.accent_token)}<span>${esc(s.title)}</span></div>
      </div>`).join('');
      box.innerHTML = `<div class="modal-title" id="modal-title-heading"><span>Quick Palette (Ctrl+K)</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
        <input type="search" class="search-in" id="palette-search" placeholder="Filter sessions or commands..." aria-label="Filter quick palette" autocomplete="off" />
        <label class="modal-check-row"><input type="checkbox" id="palette-archive-cb"${state.includeArchive ? ' checked' : ''} /><span>Include archive in searches</span></label>
        <div class="list-row modal-clickable" tabindex="0" role="button" data-action="palette-cmd" data-cmd="new"><div class="row-title">+ New Session</div></div>
        <div class="list-row modal-clickable" tabindex="0" role="button" data-action="palette-cmd" data-cmd="flow"><div class="row-title">⎇ Open Flow DAG</div></div>
        <div class="list-row modal-clickable" tabindex="0" role="button" data-action="palette-cmd" data-cmd="ops"><div class="row-title">⏱ Open Ops &amp; Models</div></div>
        <div class="list-row modal-clickable" tabindex="0" role="button" data-action="palette-cmd" data-cmd="models"><div class="row-title">◈ Switch Model Profile</div></div>
        <div class="list-row modal-clickable" tabindex="0" role="button" data-action="palette-cmd" data-cmd="workers"><div class="row-title">■ Manage Active Workers</div></div>
        <div id="palette-sessions">${sessHTML}</div>`;
    }

    backdrop.classList.add('open');
    if (kind === 'palette' && state.includeArchive) {
      refreshPaletteSessions().catch((err) => showToast(err.message, true));
    }
    const firstFocus = box.querySelector('#palette-search, input, select, button');
    if (firstFocus && typeof firstFocus.focus === 'function' && kind === 'palette') {
      firstFocus.focus();
    }
  }

  function ingestEvent(raw, triggerSideEffects) {
    if (!raw || typeof raw.seq !== 'number') return false;
    if (raw.seq <= state.wsSnapshotFloorSeq || state.seenSeqs.has(raw.seq)) return false;
    state.seenSeqs.add(raw.seq);
    state.lastSeq = Math.max(state.lastSeq, raw.seq);
    const sessionID = raw.session_id || '';
    const kind = raw.kind || '';
    const summary = raw.summary !== undefined ? raw.summary : (raw.summary_text || '');
    const payload = raw.payload !== undefined ? raw.payload : (raw.payload_json || '');
    if (state.currentSessionId && sessionID === state.currentSessionId) {
      if (!state.events.some((e) => e.seq === raw.seq)) {
        state.events.push({
          seq: raw.seq,
          session_id: sessionID,
          turn_seq: raw.turn_seq || 0,
          layer: raw.layer || 1,
          kind,
          summary_text: summary,
          payload_json: payload,
          created_at: raw.created_at || 0
        });
        if (state.events.length > 1 && state.events[state.events.length - 1].seq < state.events[state.events.length - 2].seq) {
          state.events.sort((a, b) => a.seq - b.seq);
        }
        renderTimeline();
        const sc = el('chat-scroll');
        if (sc) sc.scrollTop = sc.scrollHeight;
      }
      if (triggerSideEffects && (kind === 'handoff_card' || kind === 'visual_evidence' || kind === 'probe_result' || kind === 'state_delta' || kind === 'error')) {
        selectSession(state.currentSessionId).catch(() => {});
      }
    }
    if (triggerSideEffects && kind === 'flow_progress') {
      refreshFlowList().catch(() => {});
    }
    return true;
  }

  async function loadBootstrap(preserveSelection) {
    const isInitial = !state.hydrated;
    const afterSeq = isInitial ? 0 : state.lastSeq;
    const data = await apiFetch(`/api/v1/bootstrap?after_seq=${encodeURIComponent(String(afterSeq))}`);
    state.projects = Array.isArray(data.projects) ? data.projects : [];
    state.generalBucket = data.general_bucket || state.generalBucket;
    state.workersSummary = data.workers_summary || state.workersSummary;
    state.quota = Array.isArray(data.quota) ? data.quota : [];
    state.offloadLeases = Array.isArray(data.offload_leases) ? data.offload_leases : [];
    state.sessionsBuckets = data.sessions || { needs_attention: [], active_now: [], recent: [] };
    state.activeFlows = Array.isArray(data.active_flows) ? data.active_flows : [];

    if (isInitial) {
      const latest = typeof data.latest_seq === 'number' ? data.latest_seq : 0;
      state.wsSnapshotFloorSeq = latest;
      state.lastSeq = Math.max(state.lastSeq, latest);
      state.seenSeqs.clear();
      state.hydrated = true;
    } else if (Array.isArray(data.events_delta)) {
      for (const ev of data.events_delta) {
        ingestEvent(ev, true);
      }
    }

    renderSidebar();
    renderTopStatus();

    const all = allSessionsFlat();
    if (!preserveSelection || (!state.draft && !all.some((s) => s.id === state.currentSessionId))) {
      if (all.length > 0 && !state.draft) {
        await selectSession(all[0].id);
      } else if (!state.draft) {
        startLazyDraft(null, true);
      }
    } else if (state.currentSessionId && !state.draft) {
      const updated = all.find((s) => s.id === state.currentSessionId);
      if (updated) {
        state.currentSession = updated;
        renderChatView();
      }
    }

    if (state.searchQuery.trim() !== '' || state.includeArchive) {
      try {
        await runSessionSearch();
      } catch (err) {
        showToast(err.message, true);
      }
    }

    if (state.activeFlows.length > 0 && !state.currentFlowId) {
      await loadFlow(state.activeFlows[0].id);
    }
  }

  async function loadOps() {
    const data = await apiFetch('/api/v1/ops');
    state.opsData = data;
    const inspector = data && data.engine_inspector;
    const routing = inspector && inspector.routing;
    const roles = routing && (routing.Roles || routing.roles);
    if (roles) {
      const impl = roles.implementer || roles[Object.keys(roles)[0]];
      if (impl) {
        state.defaultRoleModel = {
          engine_id: impl.Engine || impl.engine || '',
          model_id: impl.Model || impl.model || '',
          behavior_profile_id: impl.BehaviorProfile || impl.behavior_profile || ''
        };
      }
    }
    if (state.view === 'ops') renderOpsView();
    renderComposerActions();
  }

  async function loadFlow(runID) {
    if (!runID) {
      state.currentFlow = null;
      state.currentFlowId = null;
      renderFlowView();
      renderInlineFlowCard();
      renderTopStatus();
      return;
    }
    const seq = ++state.flowLoadSeq;
    const data = await apiFetch(`/api/v1/flows/${encodeURIComponent(runID)}`);
    state.flowsByID[data.id] = data;
    if (seq !== state.flowLoadSeq) return;
    state.currentFlowId = data.id;
    state.currentFlow = data;
    renderFlowView();
    renderInlineFlowCard();
    renderTopStatus();
  }

  async function refreshFlowList() {
    const data = await apiFetch('/api/v1/flows');
    state.activeFlows = data && Array.isArray(data.flows) ? data.flows : [];
    renderTopStatus();
    if (state.currentFlowId && state.activeFlows.some((f) => f.id === state.currentFlowId)) {
      await loadFlow(state.currentFlowId);
    } else if (state.activeFlows.length > 0) {
      await loadFlow(state.activeFlows[0].id);
    } else {
      await loadFlow(null);
    }
  }

  function startLazyDraft(projectID, silent) {
    clearProbeTimer();
    stopWaitingTimer();
    state.draft = {
      primary_project_id: projectID || null,
      linked_project_ids: [],
      title: projectID ? (projectByID(projectID)?.display_name || 'New session') : 'General',
      mode: 'act',
      unattended_mode: false,
      role_id: 'implementer',
      model_id: null,
      engine_id: null
    };
    state.draftMode = 'act';
    state.draftUnattended = false;
    state.currentSessionId = null;
    state.currentSession = null;
    state.events = [];
    state.checkpoints = [];
    state.promptQueue = [];
    state.handoffCard = null;
    state.handoffConsumedOverride = null;
    state.handoffError = null;
    state.evidence = null;
    state.attachments = [];
    state.waitingSinceMs = null;

    renderSidebar();
    renderChatView();
    if (!silent) {
      if (isPhoneViewport()) switchView('chat');
      const inp = el('chat-in');
      if (inp) inp.focus();
      showToast(projectID ? 'Draft scoped to project (lazy)' : 'Draft [GN] General created (lazy)');
    }
  }

  async function selectSession(sid) {
    if (!sid) return;
    clearProbeTimer();
    stopWaitingTimer();
    state.draft = null;
    state.currentSessionId = sid;
    state.handoffConsumedOverride = null;
    state.handoffError = null;
    state.evCheckIdx = 0;
    state.evViewportIdx = 0;
    state.waitingSinceMs = null;

    const seq = ++state.sessionLoadSeq;
    const data = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}?after_seq=0`);
    if (seq !== state.sessionLoadSeq) return;

    state.currentSession = data.session || null;
    state.events = Array.isArray(data.events) ? data.events : [];
    state.checkpoints = Array.isArray(data.checkpoints) ? data.checkpoints : [];
    state.promptQueue = Array.isArray(data.prompt_queue) ? data.prompt_queue : [];
    state.handoffCard = data.handoff_card || null;
    state.evidence = null;
    if (state.currentSession && state.currentSession.primary_project_id) {
      touchMRU(state.currentSession.primary_project_id);
    }

    renderSidebar();
    renderChatView();
    if (isPhoneViewport() && state.view === 'sessions') {
      switchView('chat');
    }

    // Load associated flow run if linked to this session.
    if (state.currentSession && state.currentSession.active_flow_run_id) {
      const fid = state.currentSession.active_flow_run_id;
      apiFetch(`/api/v1/flows/${encodeURIComponent(fid)}`).then((fdata) => {
        state.flowsByID[fdata.id] = fdata;
        if (seq === state.sessionLoadSeq) {
          renderInlineFlowCard();
          renderTopStatus();
        }
      }).catch(() => {});
    }

    // Fetch visual evidence silently (404 simply means no manifest for this session).
    try {
      const ev = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}/evidence`);
      if (seq === state.sessionLoadSeq) {
        state.evidence = ev;
        renderEvidenceCard();
      }
    } catch (err) {
      if (err.status !== 404 && seq === state.sessionLoadSeq) {
        showToast(err.message, true);
      }
    }

    const scrollEl = el('chat-scroll');
    if (scrollEl) scrollEl.scrollTop = scrollEl.scrollHeight;
  }

  async function runSessionSearch() {
    const seq = ++state.searchLoadSeq;
    const q = state.searchQuery.trim();
    if (!q && !state.includeArchive) {
      state.searchResults = null;
      renderSidebar();
      return;
    }
    const params = new URLSearchParams();
    params.set('project', state.projectFilter || 'ALL');
    if (q) params.set('q', q);
    if (state.includeArchive) params.set('include_archive', 'true');
    const data = await apiFetch(`/api/v1/sessions?${params.toString()}`);
    if (seq !== state.searchLoadSeq) return;
    state.searchResults = Array.isArray(data.sessions) ? data.sessions : [];
    renderSidebar();
  }

  async function sendComposerMessage(delivery) {
    const inp = el('chat-in');
    if (!inp) return;
    const text = inp.value.trim();
    if (!text) return;

    const attHashes = state.attachments.map((a) => a.sha256).filter(Boolean);
    inp.value = '';
    resizeTextarea();
    renderComposerActions();

    try {
      if (state.draft) {
        const draft = state.draft;
        if (attHashes.length === 0) {
          const created = await apiFetch('/api/v1/sessions', {
            method: 'POST',
            json: {
              primary_project_id: draft.primary_project_id,
              linked_project_ids: draft.linked_project_ids || [],
              title: text.slice(0, 60),
              mode: state.draftMode,
              unattended_mode: state.draftUnattended,
              role_id: draft.role_id || 'implementer',
              initial_message: text
            }
          });
          state.draft = null;
          state.currentSessionId = created.id;
          state.currentSession = created;
          await loadBootstrap(true);
          await selectSession(created.id);
        } else {
          const created = await apiFetch('/api/v1/sessions', {
            method: 'POST',
            json: {
              primary_project_id: draft.primary_project_id,
              linked_project_ids: draft.linked_project_ids || [],
              title: text.slice(0, 60),
              mode: state.draftMode,
              unattended_mode: state.draftUnattended,
              role_id: draft.role_id || 'implementer'
            }
          });
          state.draft = null;
          state.currentSessionId = created.id;
          state.currentSession = created;
          await apiFetch(`/api/v1/sessions/${encodeURIComponent(created.id)}/messages`, {
            method: 'POST',
            json: {
              content: text,
              delivery: 'send',
              mode: state.draftMode,
              unattended_mode: state.draftUnattended,
              attachment_hashes: attHashes
            }
          });
          state.attachments = [];
          await loadBootstrap(true);
          await selectSession(created.id);
        }
        return;
      }

      if (!state.currentSessionId) return;
      const res = await apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}/messages`, {
        method: 'POST',
        json: {
          content: text,
          delivery: delivery || 'send',
          attachment_hashes: attHashes
        }
      });
      state.attachments = [];
      renderAttachmentStrip();
      if (res && res.downgraded_from === 'steer') {
        showToast('Engine queued prompt for next turn');
      } else if (res && res.delivery === 'queue') {
        showToast('Prompt queued for next turn');
      }
      await loadBootstrap(true);
      await selectSession(state.currentSessionId);
    } catch (err) {
      inp.value = text;
      resizeTextarea();
      renderComposerActions();
      showToast(err.message, true);
    }
  }

  async function uploadAttachments(fileList) {
    if (!fileList || !fileList.length) return;
    for (const file of fileList) {
      try {
        const mime = file.type || 'application/octet-stream';
        const resp = await fetch('/api/v1/blobs', {
          method: 'POST',
          headers: { 'Content-Type': mime },
          body: file
        });
        const data = await resp.json();
        if (!resp.ok) {
          throw new Error(data && data.error ? data.error.message : `Upload failed (${resp.status})`);
        }
        const sha = normalizeSHA256(data.sha256);
        if (sha) {
          state.attachments.push({ sha256: sha, label: file.name || shortHash(sha) });
        }
      } catch (err) {
        showToast(err.message, true);
      }
    }
    renderAttachmentStrip();
  }

  async function setMode(nextMode) {
    if (state.draft) {
      state.draftMode = nextMode;
      renderComposerActions();
      return;
    }
    if (!state.currentSessionId) return;
    try {
      const updated = await apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}`, {
        method: 'PATCH',
        json: { mode: nextMode }
      });
      state.currentSession = updated;
      renderComposerActions();
      showToast(nextMode === 'ask_plan' ? 'Ask mode (read-only · KV preserved)' : 'Act mode (KV preserved)');
    } catch (err) {
      showToast(err.message, true);
    }
  }

  async function toggleUnattended() {
    const next = !activeUnattended();
    if (state.draft) {
      state.draftUnattended = next;
      renderLockAndUnattended();
      renderComposerActions();
      return;
    }
    if (!state.currentSessionId) return;
    try {
      const updated = await apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}`, {
        method: 'PATCH',
        json: { unattended_mode: next }
      });
      state.currentSession = updated;
      renderLockAndUnattended();
      renderComposerActions();
      showToast(next ? 'Unattended mode ON' : 'Unattended mode OFF');
    } catch (err) {
      showToast(err.message, true);
    }
  }

  async function submitHandoffReply(bodyObj) {
    if (!state.currentSessionId || !state.handoffCard) return;
    clearProbeTimer();
    state.handoffError = null;
    try {
      const res = await apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}/handoff-reply`, {
        method: 'POST',
        json: bodyObj
      });
      state.handoffConsumedOverride = state.handoffCard.id;
      if (res && res.probe_ran) {
        const status = res.verification_status || 'done';
        showToast(`Probe ${status} (exit ${res.probe_exit_code})`, status !== 'passed');
      } else {
        showToast('Handoff reply sent (CAS consumed)');
      }
      renderHandoffCard();
      await loadBootstrap(true);
      await selectSession(state.currentSessionId);
    } catch (err) {
      if (err.status === 409) {
        state.handoffConsumedOverride = state.handoffCard.id;
        showToast('Already consumed (409 CAS conflict)', true);
      } else {
        state.handoffError = err.message;
        showToast(err.message, true);
      }
      renderHandoffCard();
    }
  }

  function handleHandoffButton(replyID) {
    if (!state.handoffCard || !state.handoffCard.card) return;
    if (state.handoffCard.status !== 'pending' || state.handoffConsumedOverride === state.handoffCard.id) return;
    const qr = (state.handoffCard.card.quick_replies || []).find((x) => x.id === replyID);
    if (!qr) return;

    if (qr.action_mode === 'prefill_input') {
      const row = el('ho-free-row');
      const inp = el('ho-free-in');
      if (row && inp) {
        row.classList.add('open');
        inp.value = qr.reply_text || '';
        inp.focus();
      }
      return;
    }

    if (qr.run_verify_probe && qr.intent === 'confirm' && qr.action_mode === 'send') {
      clearProbeTimer();
      const cardID = state.handoffCard.id;
      state.probeTarget = { cardID, replyID: qr.id, replyText: qr.reply_text };
      renderHandoffCard();
      state.probeTimer = setTimeout(() => {
        if (!state.probeTarget || state.probeTarget.cardID !== cardID) return;
        submitHandoffReply({ card_id: cardID, reply_id: qr.id }).catch((err) => showToast(err.message, true));
      }, PROBE_COUNTDOWN_MS);
      return;
    }

    submitHandoffReply({ card_id: state.handoffCard.id, reply_id: qr.id }).catch((err) => showToast(err.message, true));
  }

  async function saveProjectLink() {
    const sess = activeSessionObj();
    if (!sess) return;
    const isGeneral = !sess.primary_project_id;
    let nextPrimary = sess.primary_project_id || null;
    if (isGeneral) {
      const sel = el('promote-primary-sel');
      nextPrimary = sel && sel.value ? sel.value : null;
    }
    const linked = Array.from(document.querySelectorAll('input[name="linked-proj"]:checked')).map((cb) => cb.value);
    try {
      const res = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sess.id)}/project`, {
        method: 'PATCH',
        json: { primary_project_id: nextPrimary, linked_project_ids: linked }
      });
      closeModal();
      const imported = Array.isArray(res.imported_files) ? res.imported_files.length : 0;
      const skipped = Array.isArray(res.skipped_symlinks) ? res.skipped_symlinks.length : 0;
      if (isGeneral && nextPrimary) {
        touchMRU(nextPrimary);
        showToast(`Promoted to ${nextPrimary} (${imported} imported, ${skipped} symlinks skipped)`);
      } else {
        showToast('Project links updated');
      }
      await loadBootstrap(true);
      await selectSession(sess.id);
    } catch (err) {
      showToast(err.message, true);
    }
  }

  async function stopSession(sid) {
    if (!sid) return;
    try {
      await apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}/stop`, { method: 'POST', json: {} });
      showToast('Session stopped');
      await loadBootstrap(true);
      if (state.currentSessionId === sid) await selectSession(sid);
    } catch (err) {
      showToast(err.message, true);
    }
  }

  async function handleStopAll() {
    const btn = el('stop-all-btn');
    try {
      if (!state.stopAllToken) {
        const armed = await apiFetch('/api/v1/workers/stop-all', { method: 'POST', json: { arm: true } });
        state.stopAllToken = armed.confirm_token;
        if (btn) btn.textContent = `⚠ Confirm Stop All (${armed.active_workers})`;
        return;
      }
      const res = await apiFetch('/api/v1/workers/stop-all', { method: 'POST', json: { confirm_token: state.stopAllToken } });
      state.stopAllToken = null;
      closeModal();
      showToast(`Stopped ${res.stopped_workers} worker(s)`);
      await loadBootstrap(true);
    } catch (err) {
      state.stopAllToken = null;
      showToast(err.message, true);
    }
  }

  async function connectWS() {
    if (state.wsReconnectTimer) {
      clearTimeout(state.wsReconnectTimer);
      state.wsReconnectTimer = null;
    }
    if (state.ws) {
      const prev = state.ws;
      state.ws = null;
      try {
        prev.close();
      } catch (err) {
        // Ignore close errors on stale sockets.
      }
    }
    const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
    const url = `${proto}//${window.location.host}/api/v1/stream?after_seq=${encodeURIComponent(String(state.lastSeq))}`;
    let ws;
    try {
      ws = new WebSocket(url);
    } catch (err) {
      scheduleWSReconnect(state.wsRetryMs);
      return;
    }
    state.ws = ws;
    ws.addEventListener('open', () => {
      state.wsRetryMs = 1500;
    });
    ws.addEventListener('message', (evt) => {
      let frame;
      try {
        frame = JSON.parse(evt.data);
      } catch (err) {
        return;
      }
      if (!frame) return;
      if (frame.type === 'reconnect_hint') {
        const delay = Number(frame.retry_ms) || 1500;
        scheduleWSReconnect(delay);
        return;
      }
      if (frame.type === 'event' && typeof frame.seq === 'number') {
        if (ingestEvent(frame, true)) {
          loadBootstrap(true).catch(() => {});
        }
      }
    });
    ws.addEventListener('close', () => {
      if (state.ws === ws) {
        state.ws = null;
        scheduleWSReconnect(state.wsRetryMs);
      }
    });
    ws.addEventListener('error', () => {
      if (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING) {
        ws.close();
      }
    });
  }

  function scheduleWSReconnect(delayMs) {
    if (state.wsReconnectTimer) return;
    const bounded = Math.min(Math.max(500, delayMs), MAX_WS_BACKOFF_MS);
    state.wsRetryMs = Math.min(bounded * 2, MAX_WS_BACKOFF_MS);
    state.wsReconnectTimer = setTimeout(() => {
      state.wsReconnectTimer = null;
      connectWS();
    }, bounded);
  }

  function resizeTextarea() {
    const inp = el('chat-in');
    if (!inp) return;
    inp.style.height = 'auto';
    inp.style.height = `${Math.min(inp.scrollHeight, 160)}px`;
  }

  function updateOSKState() {
    if (!window.visualViewport) return;
    const open = isPhoneViewport() && window.visualViewport.height < window.innerHeight * 0.75;
    document.body.classList.toggle('osk-open', open);
    if (open && document.activeElement && document.activeElement.tagName === 'TEXTAREA') {
      document.activeElement.scrollIntoView({ block: 'nearest' });
    }
  }

  function handleActionClick(target) {
    const action = target.dataset.action;
    if (!action) return;

    if (action === 'close-modal') {
      closeModal();
    } else if (action === 'new-session') {
      openModal('new-session').catch((err) => showToast(err.message, true));
    } else if (action === 'start-draft') {
      startLazyDraft(target.dataset.projectId || null, false);
      closeModal();
    } else if (action === 'send-msg') {
      const pop = el('split-pop');
      if (pop) pop.classList.remove('open');
      sendComposerMessage(target.dataset.delivery || 'send');
    } else if (action === 'toggle-split') {
      const pop = el('split-pop');
      if (pop) pop.classList.toggle('open');
    } else if (action === 'stop-session') {
      stopSession(state.currentSessionId);
    } else if (action === 'stop-specific') {
      stopSession(target.dataset.sid).then(() => closeModal());
    } else if (action === 'stop-all') {
      handleStopAll();
    } else if (action === 'set-mode') {
      setMode(target.dataset.mode || 'act').then(() => {
        if (state.modalKind === 'compose-menu') closeModal();
      });
    } else if (action === 'toggle-unattended') {
      toggleUnattended().then(() => {
        if (state.modalKind === 'session-menu' || state.modalKind === 'compose-menu') closeModal();
      });
    } else if (action === 'open-models') {
      openModal('models').catch((err) => showToast(err.message, true));
    } else if (action === 'apply-model') {
      const choices = availableModelChoices();
      const chosen = choices[Number(target.dataset.idx)];
      if (!chosen) return;
      if (state.draft) {
        state.draft.role_id = chosen.role || 'implementer';
        state.draft.model_id = chosen.model_id || '';
        state.draft.engine_id = chosen.engine_id || '';
        renderComposerActions();
        closeModal();
        showToast(`Draft model set to ${chosen.model_id}`);
      } else if (state.currentSessionId) {
        apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}/model`, {
          method: 'PATCH',
          json: {
            model_id: chosen.model_id,
            engine_id: chosen.engine_id,
            behavior_profile_id: chosen.behavior_profile_id
          }
        }).then((res) => {
          closeModal();
          showToast(res.kv_preserved ? 'Model unchanged (KV preserved)' : `Switched to ${res.model_id} (prefix rebuilt)`);
          return selectSession(state.currentSessionId);
        }).catch((err) => showToast(err.message, true));
      }
    } else if (action === 'open-project-link') {
      openModal('project-link').catch((err) => showToast(err.message, true));
    } else if (action === 'save-project-link') {
      saveProjectLink();
    } else if (action === 'open-rewind') {
      openModal('rewind').catch((err) => showToast(err.message, true));
    } else if (action === 'do-rewind') {
      const turn = Number(target.dataset.turn || 0);
      const mode = target.dataset.mode || 'code_only';
      if (!state.currentSessionId) return;
      apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}/rewind`, {
        method: 'POST',
        json: { turn_seq: turn, mode }
      }).then((res) => {
        closeModal();
        showToast(`Rewind (${mode}) completed`);
        if (res && res.user_prompt_raw && mode === 'both') {
          const inp = el('chat-in');
          if (inp) {
            inp.value = res.user_prompt_raw;
            resizeTextarea();
            renderComposerActions();
          }
        }
        const nextID = res && res.successor_session_id ? res.successor_session_id : state.currentSessionId;
        return loadBootstrap(true).then(() => selectSession(nextID));
      }).catch((err) => showToast(err.message, true));
    } else if (action === 'run-handoff') {
      if (!state.currentSessionId) return;
      apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}/handoff`, { method: 'POST', json: {} })
        .then((res) => {
          closeModal();
          showToast('Context handoff completed');
          return loadBootstrap(true).then(() => selectSession(res.successor_session_id));
        })
        .catch((err) => showToast(err.message, true));
    } else if (action === 'delete-session') {
      if (!state.currentSessionId) return;
      apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}`, { method: 'DELETE' })
        .then(() => {
          closeModal();
          showToast('Session deleted');
          state.currentSessionId = null;
          state.currentSession = null;
          return loadBootstrap(false);
        })
        .catch((err) => showToast(err.message, true));
    } else if (action === 'trigger-attach') {
      closeModal();
      const fileIn = el('blob-file-input');
      if (fileIn) fileIn.click();
    } else if (action === 'compose-queue') {
      closeModal();
      sendComposerMessage('queue');
    } else if (action === 'rm-att') {
      const idx = Number(target.dataset.idx);
      state.attachments.splice(idx, 1);
      renderAttachmentStrip();
    } else if (action === 'ev-check') {
      state.evCheckIdx = Number(target.dataset.idx || 0);
      state.evViewportIdx = 0;
      renderEvidenceCard();
    } else if (action === 'ev-vp') {
      state.evViewportIdx = Number(target.dataset.idx || 0);
      renderEvidenceCard();
    } else if (action === 'ev-quote') {
      const sha = normalizeSHA256(target.dataset.hash);
      const vp = target.dataset.vp || '';
      if (sha) {
        state.attachments.push({ sha256: sha, label: vp ? `${vp} ${shortHash(sha)}` : shortHash(sha) });
        renderAttachmentStrip();
        showToast(`Quoted ${shortHash(sha)} into composer`);
      }
    } else if (action === 'open-lightbox') {
      openModal('lightbox').catch((err) => showToast(err.message, true));
    } else if (action === 'lb-mode') {
      state.evCompare = target.dataset.mode || 'side';
      const box = el('modal-box');
      if (box) box.innerHTML = renderLightboxModalHTML();
    } else if (action === 'ho-copy') {
      const cmd = target.dataset.cmd || '';
      if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
        navigator.clipboard.writeText(cmd).then(() => showToast('Copied command')).catch(() => showToast('Copy unavailable', true));
      } else {
        showToast('Clipboard unavailable', true);
      }
    } else if (action === 'ho-reply') {
      handleHandoffButton(target.dataset.replyId);
    } else if (action === 'ho-cancel-probe') {
      clearProbeTimer();
      renderHandoffCard();
      showToast('verify_probe canceled');
    } else if (action === 'ho-open-free') {
      const row = el('ho-free-row');
      const inp = el('ho-free-in');
      if (row && inp) {
        row.classList.add('open');
        inp.focus();
      }
    } else if (action === 'ho-send-free') {
      const inp = el('ho-free-in');
      const text = inp ? inp.value.trim() : '';
      if (!text || !state.handoffCard) return;
      submitHandoffReply({ card_id: state.handoffCard.id, free_text: text });
    } else if (action === 'open-flow') {
      const rid = target.dataset.runId;
      if (rid) state.currentFlowId = rid;
      switchView('flow');
      if (rid) loadFlow(rid).catch((err) => showToast(err.message, true));
    } else if (action === 'flow-inline-retry' || action === 'flow-node-op') {
      const runID = target.dataset.runId;
      const nodeID = target.dataset.nodeId;
      const op = action === 'flow-inline-retry' ? 'retry' : target.dataset.op;
      const payload = { action: op };
      if (op === 'steer') {
        const inp = el('node-steer-in');
        const txt = inp ? inp.value.trim() : '';
        if (!txt) {
          showToast('Enter steer text first', true);
          return;
        }
        payload.text = txt;
      }
      apiFetch(`/api/v1/flows/${encodeURIComponent(runID)}/nodes/${encodeURIComponent(nodeID)}/steer`, {
        method: 'POST',
        json: payload
      }).then(() => {
        showToast(`Node ${op} dispatched`);
        return loadFlow(runID);
      }).catch((err) => showToast(err.message, true));
    } else if (action === 'flow-inline-ack' || action === 'flow-node-ack') {
      const runID = target.dataset.runId;
      const nodeID = target.dataset.nodeId;
      apiFetch(`/api/v1/flows/${encodeURIComponent(runID)}/nodes/${encodeURIComponent(nodeID)}/ack`, {
        method: 'POST',
        json: {}
      }).then(() => {
        showToast('Node acknowledged');
        return loadFlow(runID);
      }).catch((err) => showToast(err.message, true));
    } else if (action === 'inspect-node') {
      state.selectedNodeId = target.dataset.nodeId;
      renderFlowView();
    } else if (action === 'flow-open-session' || action === 'palette-select-session') {
      closeModal();
      switchView('chat');
      selectSession(target.dataset.sid).catch((err) => showToast(err.message, true));
    } else if (action === 'undo-fact') {
      const sha = target.dataset.sha;
      const projectID = target.dataset.projectId;
      apiFetch(`/api/v1/facts/${encodeURIComponent(sha)}/undo`, {
        method: 'POST',
        json: { project_id: projectID }
      }).then(() => {
        showToast('Reverted .ace/facts.md commit');
        return loadOps();
      }).catch((err) => showToast(err.message, true));
    } else if (action === 'palette-cmd') {
      const cmd = target.dataset.cmd;
      if (cmd === 'new') openModal('new-session').catch((err) => showToast(err.message, true));
      else if (cmd === 'flow') { closeModal(); switchView('flow'); }
      else if (cmd === 'ops') { closeModal(); switchView('ops'); }
      else if (cmd === 'models') openModal('models').catch((err) => showToast(err.message, true));
      else if (cmd === 'workers') openModal('workers').catch((err) => showToast(err.message, true));
    }
  }

  function wireEvents() {
    document.addEventListener('click', (evt) => {
      const pop = el('split-pop');
      if (pop && !evt.target.closest('.split-wrap')) {
        pop.classList.remove('open');
      }

      const backdrop = el('modal-backdrop');
      if (evt.target === backdrop) {
        closeModal();
        return;
      }

      const viewBtn = evt.target.closest('[data-view]');
      if (viewBtn && (viewBtn.classList.contains('rail-btn') || viewBtn.classList.contains('bnav-btn'))) {
        switchView(viewBtn.dataset.view);
        return;
      }

      const sessRow = evt.target.closest('.sess-row');
      if (sessRow && sessRow.dataset.sid) {
        selectSession(sessRow.dataset.sid).catch((err) => showToast(err.message, true));
        return;
      }

      const actionTarget = evt.target.closest('[data-action]');
      if (actionTarget) {
        handleActionClick(actionTarget);
      }
    });

    document.addEventListener('keydown', (evt) => {
      if ((evt.ctrlKey || evt.metaKey) && evt.key.toLowerCase() === 'k') {
        evt.preventDefault();
        openModal('palette').catch((err) => showToast(err.message, true));
        return;
      }
      if (evt.key === 'Escape') {
        const pop = el('split-pop');
        if (pop) pop.classList.remove('open');
        closeModal();
        return;
      }
      if (evt.altKey && evt.key >= '1' && evt.key <= '9') {
        const idx = parseInt(evt.key, 10) - 1;
        const projects = orderedProjects();
        const code = idx === 0 ? 'ALL' : (projects[idx - 1] ? projects[idx - 1].monogram : null);
        if (code) {
          evt.preventDefault();
          state.projectFilter = code;
          runSessionSearch().catch((err) => showToast(err.message, true));
          showToast(`Alt+${evt.key} → Project ${code}`);
        }
        return;
      }
      if (evt.key === 'Enter' || evt.key === ' ') {
        const active = evt.target;
        if (active && (active.classList.contains('sess-row') || active.dataset.action === 'inspect-node' || active.dataset.action === 'open-lightbox' || active.classList.contains('modal-clickable'))) {
          evt.preventDefault();
          active.click();
        }
      }
    });

    document.addEventListener('mouseover', (evt) => {
      const btn = evt.target.closest('[data-action="ho-reply"]');
      if (!btn || !state.handoffCard || !state.handoffCard.card) return;
      const qr = (state.handoffCard.card.quick_replies || []).find((x) => x.id === btn.dataset.replyId);
      const preview = el('ho-reply-preview');
      if (qr && preview) {
        const prefix = qr.action_mode === 'prefill_input' ? '✎ Draft: "' : '↪ Send: "';
        preview.textContent = prefix + String(qr.reply_text || '').replace(/\n/g, ' ') + '"';
        preview.classList.add('show');
      }
    });

    document.addEventListener('mouseout', (evt) => {
      const btn = evt.target.closest('[data-action="ho-reply"]');
      if (!btn) return;
      const preview = el('ho-reply-preview');
      if (preview) preview.classList.remove('show');
    });

    document.addEventListener('focusin', (evt) => {
      const btn = evt.target.closest('[data-action="ho-reply"]');
      if (!btn || !state.handoffCard || !state.handoffCard.card) return;
      const qr = (state.handoffCard.card.quick_replies || []).find((x) => x.id === btn.dataset.replyId);
      const preview = el('ho-reply-preview');
      if (qr && preview) {
        const prefix = qr.action_mode === 'prefill_input' ? '✎ Draft: "' : '↪ Send: "';
        preview.textContent = prefix + String(qr.reply_text || '').replace(/\n/g, ' ') + '"';
        preview.classList.add('show');
      }
    });

    document.addEventListener('focusout', (evt) => {
      const btn = evt.target.closest('[data-action="ho-reply"]');
      if (!btn) return;
      const preview = el('ho-reply-preview');
      if (preview) preview.classList.remove('show');
    });

    document.addEventListener('input', (evt) => {
      if (evt.target.id === 'lb-range') {
        state.evSliderPct = Number(evt.target.value);
        const stage = el('lb-slider-stage');
        if (stage) stage.style.setProperty('--split-pct', `${state.evSliderPct}%`);
        const lbl = el('lb-slider-val');
        if (lbl) lbl.textContent = `${state.evSliderPct}% After / ${100 - state.evSliderPct}% Before`;
        return;
      }
      if (evt.target.id === 'palette-search') {
        refreshPaletteSessions().catch((err) => showToast(err.message, true));
        return;
      }
      if (evt.target.id === 'session-search' || evt.target.dataset.phoneSearch === '1') {
        state.searchQuery = evt.target.value;
        if (state.searchTimer) clearTimeout(state.searchTimer);
        state.searchTimer = setTimeout(() => {
          runSessionSearch().catch((err) => showToast(err.message, true));
        }, 180);
      }
    });

    document.addEventListener('change', (evt) => {
      if (evt.target.id === 'palette-archive-cb') {
        state.includeArchive = Boolean(evt.target.checked);
        runSessionSearch().catch((err) => showToast(err.message, true));
        refreshPaletteSessions().catch((err) => showToast(err.message, true));
        return;
      }
      if (evt.target.id === 'project-filter' || evt.target.dataset.phoneFilter === '1') {
        state.projectFilter = evt.target.value || 'ALL';
        runSessionSearch().catch((err) => showToast(err.message, true));
        return;
      }
      if (evt.target.id === 'flow-run-select') {
        loadFlow(evt.target.value).catch((err) => showToast(err.message, true));
      }
    });

    const wireStatic = (id, event, fn) => {
      const node = el(id);
      if (node) node.addEventListener(event, fn);
    };

    wireStatic('top-workers-btn', 'click', () => openModal('workers').catch((err) => showToast(err.message, true)));
    wireStatic('phone-workers-btn', 'click', () => openModal('workers').catch((err) => showToast(err.message, true)));
    wireStatic('new-session-btn', 'click', () => openModal('new-session').catch((err) => showToast(err.message, true)));
    wireStatic('hdr-proj-btn', 'click', () => {
      const sess = activeSessionObj();
      if (isPhoneViewport() && sess && sess.primary_project_id) {
        switchView('sessions');
      } else {
        openModal('project-link').catch((err) => showToast(err.message, true));
      }
    });
    wireStatic('session-menu-btn', 'click', () => openModal('session-menu').catch((err) => showToast(err.message, true)));
    wireStatic('phone-compose-menu-btn', 'click', () => openModal('compose-menu').catch((err) => showToast(err.message, true)));
    wireStatic('phone-meta-chip', 'click', () => openModal('compose-menu').catch((err) => showToast(err.message, true)));
    wireStatic('mode-ask', 'click', () => setMode('ask_plan'));
    wireStatic('mode-act', 'click', () => setMode('act'));
    wireStatic('model-btn', 'click', () => openModal('models').catch((err) => showToast(err.message, true)));
    wireStatic('unatt-pill', 'click', () => toggleUnattended());
    wireStatic('attach-btn', 'click', () => {
      const fi = el('blob-file-input');
      if (fi) fi.click();
    });
    wireStatic('blob-file-input', 'change', (evt) => {
      uploadAttachments(evt.target.files);
      evt.target.value = '';
    });
    wireStatic('chat-in', 'input', () => {
      resizeTextarea();
      renderComposerActions();
    });
    wireStatic('chat-in', 'paste', (evt) => {
      const files = evt.clipboardData && evt.clipboardData.files;
      if (files && files.length > 0) {
        evt.preventDefault();
        uploadAttachments(files);
      }
    });
    wireStatic('chat-in', 'keydown', (evt) => {
      if (evt.key === 'Enter' && !evt.shiftKey) {
        evt.preventDefault();
        const sess = activeSessionObj();
        if (!isSessionBusy(sess)) {
          sendComposerMessage('send');
        } else if (engineSupportsSteer(activeEngineID())) {
          sendComposerMessage('steer');
        } else {
          sendComposerMessage('queue');
        }
      }
    });
    wireStatic('unlock-btn', 'click', () => {
      const inp = el('unlock-in');
      const guidance = inp ? inp.value.trim() : '';
      if (!guidance || !state.currentSessionId) {
        showToast('Enter guidance to unlock', true);
        return;
      }
      apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}/unlock`, {
        method: 'POST',
        json: { guidance }
      }).then(() => {
        if (inp) inp.value = '';
        showToast('3-Strike lock cleared');
        return loadBootstrap(true).then(() => selectSession(state.currentSessionId));
      }).catch((err) => showToast(err.message, true));
    });
    wireStatic('nowBtn', 'click', () => {
      const divider = el('now-divider');
      if (divider && typeof divider.scrollIntoView === 'function') {
        divider.scrollIntoView({ behavior: 'smooth', inline: 'center', block: 'center' });
      }
    });
    wireStatic('dag-canvas', 'scroll', () => {
      if (!state.nowObserver) updateNowVisibilityFallback();
    });

    if (window.visualViewport) {
      window.visualViewport.addEventListener('resize', updateOSKState);
      window.visualViewport.addEventListener('scroll', updateOSKState);
    }
    window.addEventListener('resize', updateOSKState);
  }

  async function init() {
    wireEvents();
    renderComposerActions();
    try {
      await loadBootstrap(false);
    } catch (err) {
      showToast(`Failed to hydrate: ${err.message}`, true);
    }
    loadOps().catch(() => {});
    connectWS();
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', init);
  } else {
    init();
  }
})();
