// Swarm view and inline chat card module.
(function () {
  'use strict';

  /** @type {AceLabTypes.AceLabNamespace} */
  const AceLab = (window.AceLab = window.AceLab || /** @type {any} */ ({}));

  const ACTIVE_SWARM_STATUSES = new Set(['queued', 'running', 'adjudicating', 'synthesizing']);
  const ACTIVE_MEMBER_STATUSES = new Set(['queued', 'running', 'adjudicating']);
  const SEVERITY_ORDER = ['P0', 'P1', 'P2', 'info'];
  const SWARM_RENDER_THROTTLE_MS = 80;
  const SWARM_REFRESH_COALESCE_MS = 100;

  let swarmListSeq = 0;
  let swarmDetailSeq = 0;
  let swarmRenderTimer = null;
  let swarmRenderPending = false;
  let swarmRefreshTimer = null;
  let swarmRefreshPendingRunId = '';
  let swarmRefreshTrailing = false;

  /**
   * Return the shared AceLab state object, initializing swarm fields if absent.
   * @returns {AceLabTypes.AceLabState}
   */
  function getState() {
    if (!AceLab.state || typeof AceLab.state !== 'object') {
      AceLab.state = /** @type {any} */ ({});
    }
    const s = AceLab.state;
    if (!Array.isArray(s.swarms)) s.swarms = [];
    if (!s.swarmsByID || typeof s.swarmsByID !== 'object') s.swarmsByID = {};
    if (!s.swarmMemberDeltas || typeof s.swarmMemberDeltas !== 'object') s.swarmMemberDeltas = {};
    if (s.currentSwarmId === undefined) s.currentSwarmId = null;
    if (s.currentSwarm === undefined) s.currentSwarm = null;
    return s;
  }

  function el(id) {
    if (typeof AceLab.el === 'function') return AceLab.el(id);
    return (typeof document !== 'undefined' && document && typeof document.getElementById === 'function')
      ? document.getElementById(id)
      : null;
  }

  function esc(val) {
    if (typeof AceLab.esc === 'function') return AceLab.esc(val);
    return String(val === null || val === undefined ? '' : val)
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;')
      .replace(/'/g, '&#39;');
  }

  function setHTML(node, html) {
    if (!node) return;
    if (typeof AceLab.setHTMLIfChanged === 'function') {
      AceLab.setHTMLIfChanged(node, html);
    } else if (node.innerHTML !== html) {
      node.innerHTML = html;
    }
  }

  function setTextIfChanged(node, text) {
    if (!node) return false;
    const next = String(text === null || text === undefined ? '' : text);
    if (node.textContent !== next) {
      node.textContent = next;
      return true;
    }
    return false;
  }

  function setClassIfChanged(node, cls) {
    if (!node) return false;
    const next = String(cls || '');
    if (node.className !== next) {
      node.className = next;
      return true;
    }
    return false;
  }

  function setHiddenIfChanged(node, hidden) {
    if (!node) return false;
    const next = Boolean(hidden);
    if (Boolean(node.hidden) !== next) {
      node.hidden = next;
      return true;
    }
    return false;
  }

  function setAttrIfChanged(node, name, val) {
    if (!node || typeof node.getAttribute !== 'function' || typeof node.setAttribute !== 'function') return false;
    const next = String(val === null || val === undefined ? '' : val);
    if (node.getAttribute(name) !== next) {
      node.setAttribute(name, next);
      return true;
    }
    return false;
  }

  function setDataIfChanged(node, key, val) {
    if (!node || !node.dataset) return false;
    const next = String(val === null || val === undefined ? '' : val);
    if (node.dataset[key] !== next) {
      node.dataset[key] = next;
      return true;
    }
    return false;
  }

  function toast(msg, isErr) {
    if (typeof AceLab.showToast === 'function') {
      AceLab.showToast(msg, Boolean(isErr));
    }
  }

  function apiFetch(url, opts) {
    if (typeof AceLab.apiFetch === 'function') {
      return AceLab.apiFetch(url, opts);
    }
    return Promise.reject(new Error('apiFetch unavailable'));
  }

  function ico(name, size) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size) : '';
  }

  function currentUILang() {
    if (typeof AceLab.resolveEffectiveLocale === 'function') {
      const s = getState();
      return AceLab.resolveEffectiveLocale(s.settings && s.settings.ui_language);
    }
    return 'en';
  }

  function applyVars(template, vars) {
    const base = String(template === null || template === undefined ? '' : template);
    if (!vars || typeof vars !== 'object') return base;
    return base.replace(/\{([a-zA-Z0-9_.-]+)\}/g, (match, name) => (
      Object.prototype.hasOwnProperty.call(vars, name) && vars[name] !== undefined && vars[name] !== null
        ? String(vars[name])
        : match
    ));
  }

  // tr(key, en, ja|vars, vars?) — AceLab.t first, then locale-aware inline fallback.
  function tr(key, en, jaOrVars, maybeVars) {
    const hasJa = typeof jaOrVars === 'string';
    const ja = hasJa ? jaOrVars : undefined;
    const vars = hasJa ? maybeVars : jaOrVars;
    const fn = typeof AceLab.t === 'function' ? AceLab.t : null;
    const val = fn ? fn(key, vars) : key;
    if (val && val !== key) return val;
    const loc = currentUILang();
    const base = (loc === 'ja' && ja) ? ja : (en !== undefined ? String(en) : String(key));
    return applyVars(base, vars);
  }

  function localizedStatus(st) {
    const raw = String(st || 'queued').trim();
    const norm = raw.toLowerCase();
    return tr(`swarm.status.${norm}`, raw || 'queued');
  }

  function localizedVerify(v) {
    const raw = String(v || 'unverified').trim();
    const norm = raw.toLowerCase();
    return tr(`swarm.verify.${norm}`, raw || 'unverified');
  }

  function localizedEntryKind(k) {
    const raw = String(k || 'note').trim();
    const norm = raw.toLowerCase();
    return tr(`swarm.entry_kind.${norm}`, raw || 'note');
  }

  function localizedRole(isAnchor) {
    return isAnchor
      ? tr('swarm.role_anchor', 'ANCHOR')
      : tr('swarm.role_lens', 'LENS');
  }

  function localizedIsolation(mode) {
    const raw = String(mode || 'blind').trim();
    const norm = raw.toLowerCase();
    if (norm === 'shared_board') return tr('swarm.iso_shared_board', 'shared_board');
    if (norm === 'blind') return tr('swarm.iso_blind', 'blind');
    return raw;
  }

  function localizedPresetKind(preset, kind) {
    const presetRaw = String(preset || '').trim();
    const kindInput = String(kind || '').trim();
    const kindRaw = kindInput || (presetRaw ? '' : 'custom');
    const presetNorm = presetRaw.toLowerCase();
    const kindNorm = kindRaw.toLowerCase();
    const presetDisp = presetRaw ? tr(`swarm.preset.${presetNorm}`, presetRaw) : '';
    const kindDisp = kindRaw ? tr(`swarm.kind.${kindNorm}`, kindRaw) : '';
    if (!kindRaw) return presetDisp;
    if (!presetRaw) return kindDisp;
    const redundantKind = presetNorm === kindNorm
      || presetNorm.endsWith('_' + kindNorm)
      || presetNorm.startsWith(kindNorm + '_')
      || Boolean(presetDisp && kindDisp && presetDisp.toLowerCase().includes(kindDisp.toLowerCase()));
    if (redundantKind) return presetDisp || kindDisp;
    return `${presetDisp} · ${kindDisp}`;
  }

  function parseJSONObj(raw) {
    if (!raw) return null;
    if (typeof raw === 'object' && !Array.isArray(raw)) return raw;
    if (typeof raw === 'string') {
      const trimmed = raw.trim();
      if (!trimmed || trimmed[0] !== '{') return null;
      try {
        const parsed = JSON.parse(trimmed);
        return (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) ? parsed : null;
      } catch (err) {
        return null;
      }
    }
    return null;
  }

  function parseSwarmDigest(run) {
    if (!run || typeof run !== 'object') return null;
    return parseJSONObj(run.digest) || parseJSONObj(run.digest_json) || null;
  }

  function isActiveSwarmStatus(status) {
    return ACTIVE_SWARM_STATUSES.has(String(status || '').trim().toLowerCase());
  }

  function isActiveMemberStatus(status) {
    return ACTIVE_MEMBER_STATUSES.has(String(status || '').trim().toLowerCase());
  }

  function activeSwarmCount() {
    const s = getState();
    let count = 0;
    for (let i = 0; i < s.swarms.length; i++) {
      const r = s.swarms[i];
      if (r && isActiveSwarmStatus(r.status)) count++;
    }
    return count;
  }

  function formatCostUSD(val) {
    const n = Number(val || 0);
    if (!Number.isFinite(n) || n <= 0) return '$0.00';
    return n < 0.01 ? `$${n.toFixed(4)}` : `$${n.toFixed(2)}`;
  }

  function formatCompactTokens(val) {
    const n = Number(val || 0);
    if (!Number.isFinite(n) || n <= 0) return '0';
    if (n >= 1000000) return `${(n / 1000000).toFixed(1)}M`;
    if (n >= 1000) return `${(n / 1000).toFixed(1)}k`;
    return String(Math.round(n));
  }

  function computeCachePct(cached, input) {
    const inNum = Number(input || 0);
    const cachedNum = Number(cached || 0);
    if (!Number.isFinite(inNum) || inNum <= 0) return null;
    if (!Number.isFinite(cachedNum) || cachedNum <= 0) return 0;
    return Math.round(Math.max(0, Math.min(1, cachedNum / inNum)) * 100);
  }

  function statusPillTone(status) {
    const st = String(status || '').trim().toLowerCase();
    if (st === 'done' || st === 'confirmed') return 'ok';
    if (st === 'running' || st === 'adjudicating' || st === 'synthesizing' || st === 'verified') return 'aqua';
    if (st === 'partial_done' || st === 'timed_out' || st === 'unverified') return 'warn';
    if (st === 'failed' || st === 'refuted' || st === 'snippet_mismatch' || st === 'file_missing') return 'err';
    return 'muted';
  }

  function statusDotTone(status) {
    const st = String(status || '').trim().toLowerCase();
    if (st === 'done') return 'green';
    if (st === 'running' || st === 'adjudicating' || st === 'synthesizing') return 'aqua';
    if (st === 'partial_done' || st === 'timed_out') return 'yellow';
    if (st === 'failed') return 'red';
    return 'muted';
  }

  function severityBadgeClass(sev) {
    const k = String(sev || '').trim().toUpperCase();
    if (k === 'P0') return 'ops-badge-red';
    if (k === 'P1') return 'ops-badge-orange';
    if (k === 'P2') return 'ops-badge-yellow';
    if (k === 'INFO') return 'ops-badge-blue';
    return 'ops-badge-neutral';
  }

  function verificationBadgeClass(ver) {
    const v = String(ver || '').trim().toLowerCase();
    if (v === 'confirmed') return 'ops-badge-green';
    if (v === 'verified') return 'ops-badge-aqua';
    if (v === 'unverified') return 'ops-badge-yellow';
    if (v === 'refuted' || v === 'snippet_mismatch' || v === 'file_missing') return 'ops-badge-red';
    return 'ops-badge-neutral';
  }

  function notifyIndicatorsAndInline() {
    if (typeof AceLab.updateNavIndicators === 'function') {
      AceLab.updateNavIndicators();
    }
    renderInlineSwarmCard();
  }

  function syncSwarmViewHash(mode) {
    const s = getState();
    if (s.view !== 'swarm') return;
    // Background auto-selection replaces the current entry; explicit user
    // selection passes 'push' so Back still walks the selected runs.
    const replace = mode !== 'push';
    if (typeof AceLab.syncRoute === 'function') {
      try {
        AceLab.syncRoute({ view: 'swarm', runId: s.currentSwarmId || null, replace: replace, push: !replace });
      } catch (err) {
        // Ignore history restrictions in headless environments.
      }
      return;
    }
    if (typeof AceLab.syncViewHash === 'function') {
      AceLab.syncViewHash('swarm', { swarmId: s.currentSwarmId || null, mode: replace ? 'replace' : 'push' });
    }
  }

  function upsertSwarmSummary(run) {
    if (!run || !run.id) return;
    const s = getState();
    const members = Array.isArray(run.members) ? run.members : null;
    const memberCount = members ? members.length : Number(run.member_count || 0);
    const doneCount = members
      ? members.filter((m) => m && m.status === 'done').length
      : Number(run.done_count || 0);
    const idx = s.swarms.findIndex((item) => item && item.id === run.id);
    const prev = idx >= 0 ? s.swarms[idx] : {};
    const merged = Object.assign({}, prev, {
      id: run.id,
      origin_session_id: run.origin_session_id !== undefined ? run.origin_session_id : prev.origin_session_id,
      primary_project_id: run.primary_project_id !== undefined ? run.primary_project_id : prev.primary_project_id,
      kind: run.kind || prev.kind || 'custom',
      preset: run.preset !== undefined ? run.preset : prev.preset,
      isolation_mode: run.isolation_mode || prev.isolation_mode || 'blind',
      title: run.title || prev.title || run.id,
      status: run.status || prev.status || 'queued',
      member_count: memberCount || prev.member_count || 0,
      done_count: members ? doneCount : (run.done_count !== undefined ? Number(run.done_count) : Number(prev.done_count || 0)),
      est_cost_usd: run.est_cost_usd !== undefined ? Number(run.est_cost_usd) : Number(prev.est_cost_usd || 0),
      anchor_adjudicated: run.anchor_adjudicated !== undefined ? Boolean(run.anchor_adjudicated) : Boolean(prev.anchor_adjudicated),
      created_at: run.created_at || prev.created_at || 0,
      finished_at: run.finished_at !== undefined ? run.finished_at : prev.finished_at
    });
    if (idx >= 0) {
      s.swarms[idx] = merged;
    } else {
      s.swarms.unshift(merged);
    }
  }

  function scheduleSwarmRender() {
    if (!swarmRenderTimer) {
      swarmRenderPending = false;
      renderSwarmView();
      renderInlineSwarmCard();
      swarmRenderTimer = setTimeout(() => {
        swarmRenderTimer = null;
        if (swarmRenderPending) {
          swarmRenderPending = false;
          renderSwarmView();
          renderInlineSwarmCard();
        }
      }, SWARM_RENDER_THROTTLE_MS);
      return;
    }
    swarmRenderPending = true;
  }

  function scheduleCoalescedSwarmRefresh(runID) {
    if (runID) swarmRefreshPendingRunId = String(runID);
    const runRefresh = () => {
      const targetRunId = swarmRefreshPendingRunId;
      swarmRefreshPendingRunId = '';
      loadSwarms().then(() => {
        const s = getState();
        if (targetRunId && targetRunId !== s.currentSwarmId && (s.swarmsByID[targetRunId] || s.currentSessionId)) {
          const match = s.swarms.find((r) => r && r.id === targetRunId);
          if (match && (!s.currentSessionId || match.origin_session_id === s.currentSessionId)) {
            return loadSwarmDetail(targetRunId, { preserveSelection: true }).catch(() => null);
          }
        }
        return null;
      }).catch(() => {});
    };
    if (!swarmRefreshTimer) {
      swarmRefreshTrailing = false;
      runRefresh();
      swarmRefreshTimer = setTimeout(() => {
        swarmRefreshTimer = null;
        if (swarmRefreshTrailing) {
          swarmRefreshTrailing = false;
          runRefresh();
        }
      }, SWARM_REFRESH_COALESCE_MS);
      return;
    }
    swarmRefreshTrailing = true;
  }

  async function loadSwarmDetail(runID, opts) {
    const s = getState();
    const preserveSelection = Boolean(opts && opts.preserveSelection);
    if (!runID) {
      if (!preserveSelection) {
        s.currentSwarmId = null;
        s.currentSwarm = null;
        syncSwarmViewHash();
      }
      renderSwarmView();
      notifyIndicatorsAndInline();
      return null;
    }
    const id = String(runID).trim();
    const seq = ++swarmDetailSeq;
    const data = await apiFetch(`/api/v1/swarms/${encodeURIComponent(id)}?include_entries=true`);
    const run = (data && data.id) ? data : ((data && (data.swarm || data.run)) || null);
    if (!run || !run.id) {
      return null;
    }
    run.members = Array.isArray(run.members) ? run.members : [];
    run.entries = Array.isArray(run.entries) ? run.entries : [];
    const parsedDigest = parseSwarmDigest(run);
    if (parsedDigest) {
      run.digest = parsedDigest;
    }
    s.swarmsByID[run.id] = run;
    upsertSwarmSummary(run);
    if (!preserveSelection && (seq === swarmDetailSeq || !s.currentSwarmId || s.currentSwarmId === run.id)) {
      s.currentSwarmId = run.id;
      s.currentSwarm = run;
      syncSwarmViewHash();
    } else if (s.currentSwarmId === run.id) {
      s.currentSwarm = run;
    }
    renderSwarmView();
    notifyIndicatorsAndInline();
    if (typeof AceLab.syncDocumentTitle === 'function') AceLab.syncDocumentTitle();
    return run;
  }

  async function loadSwarms() {
    const s = getState();
    const seq = ++swarmListSeq;
    const data = await apiFetch('/api/v1/swarms');
    if (seq !== swarmListSeq) return s.swarms;
    if (data && Array.isArray(data.swarms)) {
      s.swarms = data.swarms.filter((item) => item && item.id);
    } else if (Array.isArray(data)) {
      s.swarms = data.filter((item) => item && item.id);
    }

    const hasSelected = Boolean(s.currentSwarmId && s.swarms.some((r) => r && r.id === s.currentSwarmId));
    if (!hasSelected) {
      const activeFirst = s.swarms.find((r) => r && isActiveSwarmStatus(r.status));
      const fallback = activeFirst || s.swarms[0] || null;
      s.currentSwarmId = fallback ? fallback.id : null;
      s.currentSwarm = (s.currentSwarmId && s.swarmsByID[s.currentSwarmId]) ? s.swarmsByID[s.currentSwarmId] : null;
      syncSwarmViewHash();
    }

    if (s.currentSwarmId) {
      try {
        await loadSwarmDetail(s.currentSwarmId);
      } catch (err) {
        renderSwarmView();
        notifyIndicatorsAndInline();
      }
    } else {
      s.currentSwarm = null;
      renderSwarmView();
      notifyIndicatorsAndInline();
    }
    return s.swarms;
  }

  function applyDeltaToMemberSnapshot(member, delta) {
    if (!member || !delta) return;
    if (delta.phase !== undefined && delta.phase !== null && String(delta.phase) !== '') {
      member.phase = String(delta.phase);
    }
    if (delta.status !== undefined && delta.status !== null && String(delta.status) !== '') {
      const nextSt = String(delta.status);
      if (!member.status || isActiveMemberStatus(member.status) || !isActiveMemberStatus(nextSt)) {
        member.status = nextSt;
      }
    }
    if (typeof delta.tool_calls === 'number' && Number.isFinite(delta.tool_calls)) {
      member.tool_calls = Math.max(Number(member.tool_calls || 0), delta.tool_calls);
    }
    if (typeof delta.input_tokens === 'number' && Number.isFinite(delta.input_tokens)) {
      member.input_tokens = Math.max(Number(member.input_tokens || 0), delta.input_tokens);
    }
    if (typeof delta.cached_input_tokens === 'number' && Number.isFinite(delta.cached_input_tokens)) {
      member.cached_input_tokens = Math.max(Number(member.cached_input_tokens || 0), delta.cached_input_tokens);
    }
    if (typeof delta.output_tokens === 'number' && Number.isFinite(delta.output_tokens)) {
      member.output_tokens = Math.max(Number(member.output_tokens || 0), delta.output_tokens);
    }
    if (typeof delta.est_cost_usd === 'number' && Number.isFinite(delta.est_cost_usd)) {
      member.est_cost_usd = Math.max(Number(member.est_cost_usd || 0), delta.est_cost_usd);
    }
  }

  function ingestSwarmMemberDelta(frame) {
    const raw = frame && (frame.payload !== undefined ? frame.payload : (frame.payload_json !== undefined ? frame.payload_json : frame));
    const delta = parseJSONObj(raw);
    if (!delta) return false;
    const runId = String(delta.run_id || '').trim();
    const memberId = String(delta.member_id || '').trim();
    if (!runId || !memberId) return false;

    const s = getState();
    if (!s.swarmMemberDeltas[runId] || typeof s.swarmMemberDeltas[runId] !== 'object') {
      s.swarmMemberDeltas[runId] = {};
    }
    const prev = s.swarmMemberDeltas[runId][memberId];
    const nextTS = Number(delta.ts_ms || 0);
    const prevTS = Number((prev && prev.ts_ms) || 0);
    if (prevTS > 0 && nextTS > 0 && nextTS < prevTS) {
      return false;
    }
    const mergedDelta = Object.assign({}, prev || {}, {
      run_id: runId,
      member_id: memberId,
      phase: delta.phase !== undefined ? String(delta.phase || '') : ((prev && prev.phase) || ''),
      status: delta.status !== undefined ? String(delta.status || '') : ((prev && prev.status) || ''),
      tool_calls: typeof delta.tool_calls === 'number' ? delta.tool_calls : Number((prev && prev.tool_calls) || 0),
      text_preview: delta.text_preview !== undefined ? String(delta.text_preview || '') : ((prev && prev.text_preview) || ''),
      reasoning_preview: delta.reasoning_preview !== undefined ? String(delta.reasoning_preview || '') : ((prev && prev.reasoning_preview) || ''),
      input_tokens: typeof delta.input_tokens === 'number' ? delta.input_tokens : Number((prev && prev.input_tokens) || 0),
      cached_input_tokens: typeof delta.cached_input_tokens === 'number' ? delta.cached_input_tokens : Number((prev && prev.cached_input_tokens) || 0),
      output_tokens: typeof delta.output_tokens === 'number' ? delta.output_tokens : Number((prev && prev.output_tokens) || 0),
      est_cost_usd: typeof delta.est_cost_usd === 'number' ? delta.est_cost_usd : Number((prev && prev.est_cost_usd) || 0),
      ts_ms: nextTS || prevTS || Date.now()
    });
    s.swarmMemberDeltas[runId][memberId] = mergedDelta;

    const targets = [];
    if (s.swarmsByID[runId]) targets.push(s.swarmsByID[runId]);
    if (s.currentSwarm && s.currentSwarm.id === runId && s.currentSwarm !== s.swarmsByID[runId]) {
      targets.push(s.currentSwarm);
    }
    for (let ti = 0; ti < targets.length; ti++) {
      const run = targets[ti];
      if (!run || !Array.isArray(run.members)) continue;
      const member = run.members.find((m) => m && m.member_id === memberId);
      if (member) {
        applyDeltaToMemberSnapshot(member, mergedDelta);
      }
      let sumCost = 0;
      for (let mi = 0; mi < run.members.length; mi++) {
        const m = run.members[mi];
        if (m && typeof m.est_cost_usd === 'number' && Number.isFinite(m.est_cost_usd)) {
          sumCost += m.est_cost_usd;
        }
      }
      if (sumCost > 0) run.est_cost_usd = sumCost;
      upsertSwarmSummary(run);
    }

    scheduleSwarmRender();
    return true;
  }

  function handleSwarmUpdated(frame) {
    const raw = frame && (frame.payload !== undefined ? frame.payload : (frame.payload_json !== undefined ? frame.payload_json : frame));
    const payload = parseJSONObj(raw) || {};
    const runId = String(payload.run_id || payload.id || '').trim();
    const s = getState();
    if (runId) {
      const patch = {
        id: runId,
        origin_session_id: payload.origin_session_id || (frame && frame.session_id) || undefined,
        kind: payload.kind || undefined,
        preset: payload.preset !== undefined ? payload.preset : undefined,
        title: payload.title || undefined,
        status: payload.status || undefined,
        anchor_adjudicated: payload.anchor_adjudicated !== undefined ? Boolean(payload.anchor_adjudicated) : undefined,
        est_cost_usd: payload.est_cost_usd !== undefined ? Number(payload.est_cost_usd) : undefined
      };
      upsertSwarmSummary(patch);
      if (s.swarmsByID[runId]) {
        if (patch.status) s.swarmsByID[runId].status = patch.status;
        if (patch.title) s.swarmsByID[runId].title = patch.title;
        if (patch.anchor_adjudicated !== undefined) s.swarmsByID[runId].anchor_adjudicated = patch.anchor_adjudicated;
        if (patch.est_cost_usd !== undefined) s.swarmsByID[runId].est_cost_usd = patch.est_cost_usd;
      }
      if (s.currentSwarm && s.currentSwarm.id === runId && s.currentSwarm !== s.swarmsByID[runId]) {
        if (patch.status) s.currentSwarm.status = patch.status;
        if (patch.title) s.currentSwarm.title = patch.title;
        if (patch.anchor_adjudicated !== undefined) s.currentSwarm.anchor_adjudicated = patch.anchor_adjudicated;
        if (patch.est_cost_usd !== undefined) s.currentSwarm.est_cost_usd = patch.est_cost_usd;
      }
      if (!s.currentSwarmId) {
        s.currentSwarmId = runId;
        syncSwarmViewHash();
      }
    }
    notifyIndicatorsAndInline();
    if (s.view === 'swarm') {
      renderSwarmView();
    }
    scheduleCoalescedSwarmRefresh(runId);
    return true;
  }

  function handleSwarmEntry(frame) {
    const raw = frame && (frame.payload !== undefined ? frame.payload : (frame.payload_json !== undefined ? frame.payload_json : frame));
    const entry = parseJSONObj(raw);
    const runId = String((entry && entry.run_id) || '').trim();
    const s = getState();
    if (entry && runId) {
      const targets = [];
      if (s.swarmsByID[runId]) targets.push(s.swarmsByID[runId]);
      if (s.currentSwarm && s.currentSwarm.id === runId && s.currentSwarm !== s.swarmsByID[runId]) {
        targets.push(s.currentSwarm);
      }
      for (let ti = 0; ti < targets.length; ti++) {
        const run = targets[ti];
        if (!Array.isArray(run.entries)) run.entries = [];
        const seqNum = Number(entry.seq || 0);
        const existingIdx = seqNum > 0 ? run.entries.findIndex((e) => e && Number(e.seq) === seqNum) : -1;
        if (existingIdx >= 0) {
          run.entries[existingIdx] = Object.assign({}, run.entries[existingIdx], entry);
        } else {
          run.entries.push(entry);
          if (run.entries.length > 1) {
            run.entries.sort((a, b) => Number((a && a.seq) || 0) - Number((b && b.seq) || 0));
          }
        }
      }
    }
    scheduleSwarmRender();
    if (typeof AceLab.updateNavIndicators === 'function') {
      AceLab.updateNavIndicators();
    }
    if (runId && (s.view === 'swarm' || s.currentSwarmId === runId)) {
      if (s.swarmsByID[runId]) {
        loadSwarmDetail(runId, { preserveSelection: s.currentSwarmId !== runId }).catch(() => {});
      } else {
        scheduleCoalescedSwarmRefresh(runId);
      }
    }
    return true;
  }

  async function controlSwarmRun(runID, body) {
    const id = String(runID || '').trim();
    if (!id || !body || typeof body !== 'object') return null;
    try {
      const res = await apiFetch(`/api/v1/swarms/${encodeURIComponent(id)}/control`, {
        method: 'POST',
        json: body
      });
      const run = (res && res.id) ? res : ((res && (res.swarm || res.run)) || null);
      const s = getState();
      if (run && run.id) {
        run.members = Array.isArray(run.members) ? run.members : (s.swarmsByID[run.id] ? s.swarmsByID[run.id].members : []);
        run.entries = Array.isArray(run.entries) ? run.entries : (s.swarmsByID[run.id] ? s.swarmsByID[run.id].entries : []);
        const parsedDigest = parseSwarmDigest(run);
        if (parsedDigest) run.digest = parsedDigest;
        s.swarmsByID[run.id] = run;
        if (s.currentSwarmId === run.id) s.currentSwarm = run;
        upsertSwarmSummary(run);
      }
      const action = String(body.action || '').trim().toLowerCase();
      if (action === 'cancel') toast(tr('swarm.toast.canceled', 'Swarm run canceled'));
      else if (action === 'cancel_member') toast(tr('swarm.toast.member_canceled', 'Swarm member canceled'));
      else if (action === 'steer') toast(tr('swarm.toast.steered', 'Steer sent to swarm'));
      else toast(tr('swarm.toast.updated', 'Swarm updated'));
      renderSwarmView();
      notifyIndicatorsAndInline();
      loadSwarms().catch(() => {});
      return run || res;
    } catch (err) {
      toast((err && err.message) || tr('swarm.toast.control_failed', 'Swarm control failed'), true);
      return null;
    }
  }

  async function deleteSwarmRun(runID) {
    const id = String(runID || '').trim();
    if (!id) return false;
    try {
      await apiFetch(`/api/v1/swarms/${encodeURIComponent(id)}`, { method: 'DELETE' });
      const s = getState();
      s.swarms = s.swarms.filter((r) => r && r.id !== id);
      delete s.swarmsByID[id];
      delete s.swarmMemberDeltas[id];
      if (s.currentSwarmId === id) {
        const nextRun = s.swarms.find((r) => r && isActiveSwarmStatus(r.status)) || s.swarms[0] || null;
        s.currentSwarmId = nextRun ? nextRun.id : null;
        s.currentSwarm = (s.currentSwarmId && s.swarmsByID[s.currentSwarmId]) ? s.swarmsByID[s.currentSwarmId] : null;
        syncSwarmViewHash();
      }
      toast(tr('swarm.toast.deleted', 'Swarm run deleted'));
      renderSwarmView();
      notifyIndicatorsAndInline();
      loadSwarms().catch(() => {});
      return true;
    } catch (err) {
      toast((err && err.message) || tr('swarm.toast.delete_failed', 'Failed to delete swarm run'), true);
      return false;
    }
  }

  function formatLocationLabel(item) {
    if (!item || typeof item !== 'object') return '';
    const fp = String(item.file_path || '').trim();
    const ls = Number(item.line_start || 0);
    const le = Number(item.line_end || 0);
    if (!fp) return '';
    if (ls > 0) {
      return le > ls ? `${fp}:${ls}-${le}` : `${fp}:${ls}`;
    }
    return fp;
  }

  function buildMemberViewModel(run, member, runActive) {
    const s = getState();
    const runDeltas = s.swarmMemberDeltas[run.id] || {};
    const liveDelta = runDeltas[member.member_id] || null;
    const isAnchor = String(member.role_kind || '').toLowerCase() === 'anchor';
    const roleLabel = localizedRole(isAnchor);
    const roleCls = isAnchor ? 'ops-badge ops-badge-purple' : 'ops-badge ops-badge-aqua';

    const effStatus = String((liveDelta && liveDelta.status && (!member.status || isActiveMemberStatus(member.status))) ? liveDelta.status : (member.status || 'queued'));
    const effPhase = String((liveDelta && liveDelta.phase && isActiveMemberStatus(effStatus)) ? liveDelta.phase : (member.phase || ''));
    const toolCalls = Number((liveDelta && typeof liveDelta.tool_calls === 'number' && liveDelta.tool_calls > Number(member.tool_calls || 0))
      ? liveDelta.tool_calls
      : (member.tool_calls || 0));
    const inTok = Number((liveDelta && typeof liveDelta.input_tokens === 'number' && liveDelta.input_tokens > Number(member.input_tokens || 0))
      ? liveDelta.input_tokens
      : (member.input_tokens || 0));
    const cachedTok = Number((liveDelta && typeof liveDelta.cached_input_tokens === 'number' && liveDelta.cached_input_tokens > Number(member.cached_input_tokens || 0))
      ? liveDelta.cached_input_tokens
      : (member.cached_input_tokens || 0));
    const outTok = Number((liveDelta && typeof liveDelta.output_tokens === 'number' && liveDelta.output_tokens > Number(member.output_tokens || 0))
      ? liveDelta.output_tokens
      : (member.output_tokens || 0));
    const estCost = Number((liveDelta && typeof liveDelta.est_cost_usd === 'number' && liveDelta.est_cost_usd > Number(member.est_cost_usd || 0))
      ? liveDelta.est_cost_usd
      : (member.est_cost_usd || 0));
    const cachePct = computeCachePct(cachedTok, inTok);

    const eng = String(member.engine_id || '').trim();
    const mod = String(member.model_id || '').trim();
    const eff = String(member.effort || '').trim();
    let modelLine = '';
    if (eng && mod) modelLine = `${eng} / ${mod}`;
    else modelLine = mod || eng || 'default';
    if (eff) modelLine += ` · ${eff}`;

    const liveText = liveDelta && liveDelta.text_preview ? String(liveDelta.text_preview) : '';
    const liveReason = liveDelta && liveDelta.reasoning_preview ? String(liveDelta.reasoning_preview) : '';
    const summaryText = member.summary_text ? String(member.summary_text) : '';
    const thinkingPrefix = tr('swarm.thinking_prefix', '[thinking]');
    const previewText = liveText || (isActiveMemberStatus(effStatus) && liveReason ? `${thinkingPrefix} ${liveReason}` : summaryText);
    const errorText = member.error_summary ? String(member.error_summary) : '';
    const showPhase = Boolean(effPhase && effPhase.toLowerCase() !== effStatus.toLowerCase());
    const showCancel = Boolean(runActive && isActiveMemberStatus(effStatus));

    const tokenParts = [
      tr('swarm.member_tools', '{n} tools', { n: toolCalls }),
      tr('swarm.member_tokens', 'in {in} · out {out}', { in: formatCompactTokens(inTok), out: formatCompactTokens(outTok) })
    ];
    if (cachePct !== null) {
      tokenParts.push(tr('swarm.member_cache', 'cache {pct}%', { pct: cachePct }));
    }
    tokenParts.push(formatCostUSD(estCost));

    const memberId = String(member.member_id || '');
    const runId = String(run.id || '');
    return {
      memberKey: `${runId}::${memberId}`,
      runId,
      memberId,
      roleKind: String(member.role_kind || 'lens'),
      roleLabel,
      roleCls,
      title: String(member.title || memberId),
      effStatus,
      statusLabel: localizedStatus(effStatus),
      statusCls: `status-pill ${statusPillTone(effStatus)}`,
      effPhase,
      phaseLabel: showPhase ? localizedStatus(effPhase) : '',
      showPhase,
      modelLine,
      metricsLine: tokenParts.join(' · '),
      previewText,
      errorText,
      showCancel,
      cancelLabel: tr('swarm.cancel_member', 'Cancel Member')
    };
  }

  function renderMemberCard(run, member, runActive) {
    const vm = buildMemberViewModel(run, member, runActive);
    return `<div class="swarm-member-card inline-form-card" data-member-key="${esc(vm.memberKey)}" data-member-id="${esc(vm.memberId)}" data-role-kind="${esc(vm.roleKind)}">
      <div class="surface-row-top">
        <div class="surface-row-title">
          <span class="${esc(vm.roleCls)}" data-member-slot="role">${esc(vm.roleLabel)}</span>
          <span data-member-slot="title">${esc(vm.title)}</span>
        </div>
        <div class="ops-proposal-badges">
          <span class="${esc(vm.statusCls)}" data-member-slot="status">${esc(vm.statusLabel)}</span>
          <span class="ops-badge ops-badge-neutral" data-member-slot="phase"${vm.showPhase ? '' : ' hidden'}>${vm.showPhase ? esc(vm.phaseLabel) : ''}</span>
        </div>
      </div>
      <div class="meta-mono" data-member-slot="model">${esc(vm.modelLine)}</div>
      <div class="meta-line tabular mono" data-member-slot="metrics">${esc(vm.metricsLine)}</div>
      <pre class="task-log-pre swarm-member-preview" data-member-slot="preview"${vm.previewText ? '' : ' hidden'}>${vm.previewText ? esc(vm.previewText) : ''}</pre>
      <div class="lint-callout err" data-member-slot="error"${vm.errorText ? '' : ' hidden'}>${vm.errorText ? esc(vm.errorText) : ''}</div>
      <div class="btn-row" data-member-slot="actions"${vm.showCancel ? '' : ' hidden'}>
        <button type="button" class="btn soft-red sm" data-action="swarm-cancel-member" data-member-slot="cancel-btn" data-run-id="${esc(vm.runId)}" data-member-id="${esc(vm.memberId)}">${ico('stop', 16)}<span data-member-slot="cancel-label">${esc(vm.cancelLabel)}</span></button>
      </div>
    </div>`;
  }

  function createMemberCardElement(vm) {
    const card = document.createElement('div');
    card.className = 'swarm-member-card inline-form-card';
    card.dataset.memberKey = vm.memberKey;
    card.dataset.memberId = vm.memberId;
    card.dataset.roleKind = vm.roleKind;

    const top = document.createElement('div');
    top.className = 'surface-row-top';

    const titleWrap = document.createElement('div');
    titleWrap.className = 'surface-row-title';
    const roleSpan = document.createElement('span');
    roleSpan.className = vm.roleCls;
    roleSpan.dataset.memberSlot = 'role';
    roleSpan.textContent = vm.roleLabel;
    const titleSpan = document.createElement('span');
    titleSpan.dataset.memberSlot = 'title';
    titleSpan.textContent = vm.title;
    titleWrap.appendChild(roleSpan);
    titleWrap.appendChild(titleSpan);

    const badgesWrap = document.createElement('div');
    badgesWrap.className = 'ops-proposal-badges';
    const statusSpan = document.createElement('span');
    statusSpan.className = vm.statusCls;
    statusSpan.dataset.memberSlot = 'status';
    statusSpan.textContent = vm.statusLabel;
    const phaseSpan = document.createElement('span');
    phaseSpan.className = 'ops-badge ops-badge-neutral';
    phaseSpan.dataset.memberSlot = 'phase';
    phaseSpan.hidden = !vm.showPhase;
    phaseSpan.textContent = vm.showPhase ? vm.phaseLabel : '';
    badgesWrap.appendChild(statusSpan);
    badgesWrap.appendChild(phaseSpan);

    top.appendChild(titleWrap);
    top.appendChild(badgesWrap);

    const modelDiv = document.createElement('div');
    modelDiv.className = 'meta-mono';
    modelDiv.dataset.memberSlot = 'model';
    modelDiv.textContent = vm.modelLine;

    const metricsDiv = document.createElement('div');
    metricsDiv.className = 'meta-line tabular mono';
    metricsDiv.dataset.memberSlot = 'metrics';
    metricsDiv.textContent = vm.metricsLine;

    const previewPre = document.createElement('pre');
    previewPre.className = 'task-log-pre swarm-member-preview';
    previewPre.dataset.memberSlot = 'preview';
    previewPre.hidden = !vm.previewText;
    previewPre.textContent = vm.previewText || '';

    const errDiv = document.createElement('div');
    errDiv.className = 'lint-callout err';
    errDiv.dataset.memberSlot = 'error';
    errDiv.hidden = !vm.errorText;
    errDiv.textContent = vm.errorText || '';

    const actionsDiv = document.createElement('div');
    actionsDiv.className = 'btn-row';
    actionsDiv.dataset.memberSlot = 'actions';
    actionsDiv.hidden = !vm.showCancel;
    const cancelBtn = document.createElement('button');
    cancelBtn.type = 'button';
    cancelBtn.className = 'btn soft-red sm';
    cancelBtn.dataset.action = 'swarm-cancel-member';
    cancelBtn.dataset.memberSlot = 'cancel-btn';
    cancelBtn.dataset.runId = vm.runId;
    cancelBtn.dataset.memberId = vm.memberId;
    cancelBtn.innerHTML = `${ico('stop', 16)}<span data-member-slot="cancel-label">${esc(vm.cancelLabel)}</span>`;
    actionsDiv.appendChild(cancelBtn);

    card.appendChild(top);
    card.appendChild(modelDiv);
    card.appendChild(metricsDiv);
    card.appendChild(previewPre);
    card.appendChild(errDiv);
    card.appendChild(actionsDiv);
    return card;
  }

  function patchMemberCardElement(card, vm) {
    if (!card) return;
    setDataIfChanged(card, 'memberKey', vm.memberKey);
    setDataIfChanged(card, 'memberId', vm.memberId);
    setDataIfChanged(card, 'roleKind', vm.roleKind);
    const roleEl = card.querySelector('[data-member-slot="role"]');
    setClassIfChanged(roleEl, vm.roleCls);
    setTextIfChanged(roleEl, vm.roleLabel);
    setTextIfChanged(card.querySelector('[data-member-slot="title"]'), vm.title);
    const statusEl = card.querySelector('[data-member-slot="status"]');
    setClassIfChanged(statusEl, vm.statusCls);
    setTextIfChanged(statusEl, vm.statusLabel);
    const phaseEl = card.querySelector('[data-member-slot="phase"]');
    setHiddenIfChanged(phaseEl, !vm.showPhase);
    setTextIfChanged(phaseEl, vm.showPhase ? vm.phaseLabel : '');
    setTextIfChanged(card.querySelector('[data-member-slot="model"]'), vm.modelLine);
    setTextIfChanged(card.querySelector('[data-member-slot="metrics"]'), vm.metricsLine);

    const previewEl = card.querySelector('[data-member-slot="preview"]');
    if (previewEl) {
      const wasHidden = Boolean(previewEl.hidden);
      const nextHidden = !vm.previewText;
      setHiddenIfChanged(previewEl, nextHidden);
      if (!nextHidden && previewEl.textContent !== vm.previewText) {
        const clientH = Number(previewEl.clientHeight || 0);
        const scrollH = Number(previewEl.scrollHeight || 0);
        const prevTop = Number(previewEl.scrollTop || 0);
        const wasAtBottom = wasHidden || clientH === 0 || (scrollH - prevTop - clientH) <= 16;
        previewEl.textContent = vm.previewText;
        if (wasAtBottom && Number(previewEl.scrollHeight || 0) > Number(previewEl.clientHeight || 0)) {
          previewEl.scrollTop = previewEl.scrollHeight;
        } else {
          previewEl.scrollTop = prevTop;
        }
      } else if (nextHidden && previewEl.textContent !== '') {
        previewEl.textContent = '';
        previewEl.scrollTop = 0;
      }
    }

    const errEl = card.querySelector('[data-member-slot="error"]');
    setHiddenIfChanged(errEl, !vm.errorText);
    setTextIfChanged(errEl, vm.errorText);

    const actionsEl = card.querySelector('[data-member-slot="actions"]');
    setHiddenIfChanged(actionsEl, !vm.showCancel);
    const cancelBtn = card.querySelector('[data-member-slot="cancel-btn"]');
    if (cancelBtn) {
      setDataIfChanged(cancelBtn, 'runId', vm.runId);
      setDataIfChanged(cancelBtn, 'memberId', vm.memberId);
      setTextIfChanged(cancelBtn.querySelector('[data-member-slot="cancel-label"]'), vm.cancelLabel);
    }
  }

  function reconcileMemberCards(gridEl, run, rawMembers, runActive) {
    if (!gridEl) return;
    const existingByKey = new Map();
    const existingChildren = Array.from(gridEl.children || []);
    for (let i = 0; i < existingChildren.length; i++) {
      const child = existingChildren[i];
      if (!child || !child.dataset) continue;
      const key = String(child.dataset.memberKey || (child.dataset.memberId ? `${run.id}::${child.dataset.memberId}` : ''));
      if (key) existingByKey.set(key, child);
    }

    const vms = rawMembers.map((m) => buildMemberViewModel(run, m, runActive));
    const keepKeys = new Set(vms.map((vm) => vm.memberKey));
    for (let i = 0; i < existingChildren.length; i++) {
      const child = existingChildren[i];
      if (!child || !child.dataset) continue;
      const key = String(child.dataset.memberKey || (child.dataset.memberId ? `${run.id}::${child.dataset.memberId}` : ''));
      if (!keepKeys.has(key) && typeof gridEl.removeChild === 'function') {
        gridEl.removeChild(child);
      }
    }

    for (let i = 0; i < vms.length; i++) {
      const vm = vms[i];
      let card = existingByKey.get(vm.memberKey) || null;
      if (card) {
        patchMemberCardElement(card, vm);
      } else {
        card = createMemberCardElement(vm);
      }
      const curAtIdx = gridEl.children && gridEl.children[i] ? gridEl.children[i] : null;
      if (curAtIdx !== card && typeof gridEl.insertBefore === 'function') {
        gridEl.insertBefore(card, curAtIdx);
      }
    }
  }

  function buildSwarmHistoryItemViewModel(r, selectedId) {
    const isSel = String(r.id || '') === String(selectedId || '');
    const active = isActiveSwarmStatus(r.status);
    const total = Number(r.member_count || 0);
    const done = Number(r.done_count || 0);
    return {
      runId: String(r.id || ''),
      isSel,
      dotCls: `sdot ${statusDotTone(r.status)}${active ? ' pulse' : ''}`,
      title: String(r.title || r.id || ''),
      kindLabel: localizedPresetKind(r.preset, r.kind),
      progress: total > 0 ? `${done}/${total}` : localizedStatus(r.status)
    };
  }

  function renderSwarmHistoryItemHTML(r, selectedId) {
    const vm = buildSwarmHistoryItemViewModel(r, selectedId);
    const kindHTML = vm.kindLabel
      ? `<span class="ops-badge ops-badge-neutral" data-history-slot="kind">${esc(vm.kindLabel)}</span>`
      : '';
    return `<button type="button" class="menu-item swarm-history-item" role="menuitemradio" aria-checked="${vm.isSel ? 'true' : 'false'}" data-action="swarm-select-run" data-run-id="${esc(vm.runId)}">
      <span class="menu-item-left">
        <i class="${esc(vm.dotCls)}" data-history-slot="dot"></i>
        <span class="swarm-history-item-title" data-history-slot="title">${esc(vm.title)}</span>
        ${kindHTML}
      </span>
      <span class="menu-item-meta tabular" data-history-slot="progress">${esc(vm.progress)}</span>
      ${vm.isSel ? `<span class="menu-badge-ok" data-history-slot="check">${ico('check', 16)}</span>` : ''}
    </button>`;
  }

  function buildSwarmHistoryMenuHTML(s) {
    const runs = (Array.isArray(s.swarms) ? s.swarms : []).filter((r) => r && r.id);
    const selectedId = s.currentSwarmId || (runs[0] && runs[0].id) || null;
    const label = tr('swarm.history_label', 'Swarm runs', 'スウォーム実行');
    const headHTML = `<div class="menu-section-label"><span data-history-slot="label">${esc(label)}</span> · <span class="tabular" data-history-slot="count">${runs.length}</span></div>`;
    if (runs.length === 0) {
      return `${headHTML}<div class="sb-empty">${esc(tr(
        'swarm.empty',
        'No swarm runs yet. Start a read-only swarm from Chat to inspect parallel lenses and consensus findings.',
        'スウォーム実行はまだありません。チャットから読み取り専用スウォームを開始すると、並列レンズと合意所見を確認できます。'
      ))}</div>`;
    }
    return headHTML + runs.map((r) => renderSwarmHistoryItemHTML(r, selectedId)).join('');
  }

  function openSwarmHistoryMenu(anchorEl) {
    const anchor = anchorEl || el('swarm-history-btn');
    if (typeof AceLab.openPopover !== 'function') return;
    const s = getState();
    AceLab.openPopover('swarm-history', buildSwarmHistoryMenuHTML(s), {
      anchorEl: anchor,
      placement: 'bottom-start',
      width: 420,
      role: 'menu'
    });
  }

  function swarmHistoryRuns(s) {
    return (Array.isArray(s.swarms) ? s.swarms : []).filter((r) => r && r.id);
  }

  function swarmHistorySelectedId(s, runs) {
    return s.currentSwarmId || (runs[0] && runs[0].id) || null;
  }

  function findSwarmHistoryItem(host, runId) {
    if (!host || typeof host.querySelector !== 'function') return null;
    const escapedId = String(runId || '').replace(/\\/g, '\\\\').replace(/"/g, '\\"');
    try {
      return host.querySelector(`.swarm-history-item[data-run-id="${escapedId}"]`);
    } catch (err) {
      return null;
    }
  }

  // Patch a single history menu row in place: status dot, title, kind badge,
  // progress/meta, aria-checked and the active check icon. Returns false when the
  // row shape changed enough to require a rebuild.
  function patchSwarmHistoryItemInPlace(item, r, selectedId) {
    if (!item || typeof item.querySelector !== 'function') return false;
    const vm = buildSwarmHistoryItemViewModel(r, selectedId);
    const dotEl = item.querySelector('[data-history-slot="dot"]');
    const titleEl = item.querySelector('[data-history-slot="title"]');
    const progressEl = item.querySelector('[data-history-slot="progress"]');
    const kindEl = item.querySelector('[data-history-slot="kind"]');
    const checkEl = item.querySelector('[data-history-slot="check"]');
    if (!dotEl || !titleEl || !progressEl) return false;
    if (vm.kindLabel && !kindEl) return false;
    if (vm.isSel && !checkEl) return false;
    const nextChecked = vm.isSel ? 'true' : 'false';
    if (item.getAttribute('aria-checked') !== nextChecked) item.setAttribute('aria-checked', nextChecked);
    if (dotEl.className !== vm.dotCls) dotEl.className = vm.dotCls;
    setTextIfChanged(titleEl, vm.title);
    setTextIfChanged(progressEl, vm.progress);
    if (kindEl) {
      if (vm.kindLabel) setTextIfChanged(kindEl, vm.kindLabel);
      else if (kindEl.parentNode && typeof kindEl.parentNode.removeChild === 'function') kindEl.parentNode.removeChild(kindEl);
    }
    if (checkEl) {
      if (!vm.isSel && checkEl.parentNode && typeof checkEl.parentNode.removeChild === 'function') {
        checkEl.parentNode.removeChild(checkEl);
      } else if (vm.isSel) {
        setHTML(checkEl, ico('check', 16));
      }
    }
    return true;
  }

  // Live no-flicker patch: refresh an open history menu in place (no close, no focus steal).
  function refreshSwarmHistoryMenuIfOpen() {
    const s = getState();
    if (!s.popover || s.popover.kind !== 'swarm-history') return;
    const host = el('popover-host');
    if (!host || host.hidden) return;
    const runs = swarmHistoryRuns(s);
    const selectedId = swarmHistorySelectedId(s, runs);
    /** @type {HTMLElement | null} */
    const activeEl = (typeof document !== 'undefined' && document) ? /** @type {any} */ (document.activeElement) : null;
    const focusedInside = Boolean(activeEl && host.contains && host.contains(activeEl));
    const focusRunId = focusedInside && activeEl.dataset ? String(activeEl.dataset.runId || '') : '';
    const prevScrollTop = Number(host.scrollTop || 0);
    const existingItems = typeof host.querySelectorAll === 'function'
      ? Array.from(host.querySelectorAll('.swarm-history-item'))
      : [];
    const existingIds = existingItems.map((n) => String((n.dataset && n.dataset.runId) || ''));
    const nextIds = runs.map((r) => String(r.id || ''));
    const sameOrder = existingIds.length === nextIds.length && existingIds.every((id, i) => id === nextIds[i]);
    const labelEl = typeof host.querySelector === 'function' ? host.querySelector('[data-history-slot="label"]') : null;
    const localeLabelChanged = Boolean(
      labelEl && labelEl.textContent !== tr('swarm.history_label', 'Swarm runs', 'スウォーム実行')
    );
    if (sameOrder && nextIds.length > 0 && !localeLabelChanged) {
      let patchedAll = true;
      for (let i = 0; i < runs.length; i++) {
        if (!patchSwarmHistoryItemInPlace(existingItems[i], runs[i], selectedId)) {
          patchedAll = false;
          break;
        }
      }
      if (patchedAll) {
        const countEl = typeof host.querySelector === 'function' ? host.querySelector('[data-history-slot="count"]') : null;
        if (countEl) setTextIfChanged(countEl, String(runs.length));
        return;
      }
    }
    // Run IDs changed (or the empty state): rebuild and restore scroll + focus.
    setHTML(host, buildSwarmHistoryMenuHTML(s));
    if (typeof host.scrollTop === 'number' && prevScrollTop > 0) host.scrollTop = prevScrollTop;
    if (focusRunId) {
      const next = findSwarmHistoryItem(host, focusRunId);
      if (next && !next.disabled && typeof next.focus === 'function') next.focus();
    }
  }

  function renderFindingRow(finding, fallbackSev) {
    const sev = String(finding.severity || fallbackSev || 'info');
    const ver = String(finding.verification_status || 'unverified');
    const agree = Number(finding.agreement_count || 1);
    const loc = formatLocationLabel(finding);
    const sym = String(finding.symbol || '').trim();
    const locParts = [];
    if (loc) locParts.push(loc);
    if (sym) locParts.push(sym);
    const anchorBadge = finding.anchor_verdict
      ? `<span class="ops-badge ops-badge-purple">${esc(localizedVerify(finding.anchor_verdict))}</span>`
      : '';
    const catBadge = finding.category
      ? `<span class="ops-badge ops-badge-neutral">${esc(finding.category)}</span>`
      : '';
    const membersLine = Array.isArray(finding.member_ids) && finding.member_ids.length > 0
      ? `<div class="meta-line mono">${esc(tr('swarm.finding_members', 'Members: {list}', { list: finding.member_ids.join(', ') }))}</div>`
      : '';
    const fixHTML = finding.suggested_fix
      ? `<div class="swarm-finding-fix"><div class="field-label">${esc(tr('swarm.finding_suggested_fix', 'Suggested fix'))}</div><pre class="task-log-pre">${esc(finding.suggested_fix)}</pre></div>`
      : '';
    return `<div class="surface-row swarm-finding-row" data-severity="${esc(sev)}">
      <div class="surface-row-top">
        <div class="ops-proposal-badges">
          <span class="ops-badge ${severityBadgeClass(sev)}">${esc(sev)}</span>
          <span class="ops-badge ${verificationBadgeClass(ver)}">${esc(localizedVerify(ver))}</span>
          <span class="ops-badge ops-badge-neutral tabular">${esc(`${agree}x`)}</span>
          ${anchorBadge}
          ${catBadge}
        </div>
        ${locParts.length ? `<span class="meta-mono">${esc(locParts.join(' · '))}</span>` : ''}
      </div>
      <div class="surface-row-title">${esc(finding.title || tr('swarm.finding_untitled', '(untitled finding)'))}</div>
      ${finding.detail ? `<div class="surface-row-desc">${esc(finding.detail)}</div>` : ''}
      ${fixHTML}
      ${membersLine}
    </div>`;
  }

  function buildConsensusFindingsData(digest, runActive) {
    const raw = (digest && Array.isArray(digest.consensus_findings)) ? digest.consensus_findings : [];
    const groups = new Map();
    for (let i = 0; i < SEVERITY_ORDER.length; i++) {
      groups.set(SEVERITY_ORDER[i], []);
    }
    const otherGroup = [];
    for (let i = 0; i < raw.length; i++) {
      const f = raw[i];
      if (!f || typeof f !== 'object') continue;
      const sevRaw = String(f.severity || 'info').trim();
      const sevKey = SEVERITY_ORDER.find((s) => s.toLowerCase() === sevRaw.toLowerCase()) || null;
      if (sevKey) {
        groups.get(sevKey).push(f);
      } else {
        otherGroup.push(f);
      }
    }
    const sortGroup = (arr) => arr.slice().sort((a, b) => {
      const ag = Number(b.agreement_count || 0) - Number(a.agreement_count || 0);
      if (ag !== 0) return ag;
      const fc = String(a.file_path || '').localeCompare(String(b.file_path || ''));
      if (fc !== 0) return fc;
      return Number(a.line_start || 0) - Number(b.line_start || 0);
    });

    const blocks = [];
    for (let i = 0; i < SEVERITY_ORDER.length; i++) {
      const sev = SEVERITY_ORDER[i];
      const items = sortGroup(groups.get(sev));
      if (items.length === 0) continue;
      blocks.push(`<div class="swarm-sev-group" data-severity-group="${esc(sev)}">
        <div class="swarm-sev-group-head">
          <span class="ops-badge ${severityBadgeClass(sev)}">${esc(sev)}</span>
          <span class="section-meta tabular">${items.length}</span>
        </div>
        <div class="surface-list">${items.map((f) => renderFindingRow(f, sev)).join('')}</div>
      </div>`);
    }
    if (otherGroup.length > 0) {
      const items = sortGroup(otherGroup);
      blocks.push(`<div class="swarm-sev-group" data-severity-group="other">
        <div class="swarm-sev-group-head">
          <span class="ops-badge ops-badge-neutral">other</span>
          <span class="section-meta tabular">${items.length}</span>
        </div>
        <div class="surface-list">${items.map((f) => renderFindingRow(f, f.severity || 'info')).join('')}</div>
      </div>`);
    }

    const bodyHTML = blocks.length > 0
      ? blocks.join('')
      : `<div class="surface-list"><div class="surface-empty">${esc(runActive ? tr('swarm.findings_pending', 'Consensus findings will appear here once synthesized.') : tr('swarm.findings_empty', 'No consensus findings reported.'))}</div></div>`;

    return { count: raw.length, bodyHTML };
  }

  function buildCollapsibleDetailsData(run, digest) {
    const rejected = (digest && Array.isArray(digest.rejected_findings)) ? digest.rejected_findings : [];
    const entries = (run && Array.isArray(run.entries)) ? run.entries : [];
    const notes = (digest && Array.isArray(digest.notes)) ? digest.notes : [];
    const openQuestions = (digest && Array.isArray(digest.open_questions)) ? digest.open_questions : [];

    const rejectedBody = rejected.length > 0
      ? `<div class="surface-list">${rejected.map((f) => renderFindingRow(f, f.severity || 'info')).join('')}</div>`
      : `<div class="surface-empty">${esc(tr('swarm.rejected_empty', 'No rejected findings.'))}</div>`;

    const entriesBody = entries.length > 0
      ? `<div class="surface-list">${entries.map((e) => {
        if (!e || typeof e !== 'object') return '';
        const loc = formatLocationLabel(e);
        const sym = String(e.symbol || '').trim();
        const locStr = [loc, sym].filter(Boolean).join(' · ');
        const sevBadge = e.severity
          ? `<span class="ops-badge ${severityBadgeClass(e.severity)}">${esc(e.severity)}</span>`
          : '';
        const verBadge = e.verification_status
          ? `<span class="ops-badge ${verificationBadgeClass(e.verification_status)}">${esc(localizedVerify(e.verification_status))}</span>`
          : '';
        const fixBlock = e.suggested_fix
          ? `<pre class="task-log-pre">${esc(e.suggested_fix)}</pre>`
          : '';
        return `<div class="surface-row swarm-entry-row" data-entry-seq="${esc(String(e.seq || 0))}">
          <div class="surface-row-top">
            <div class="ops-proposal-badges">
              <span class="meta-mono tabular">#${esc(String(e.seq || 0))}</span>
              <span class="ops-badge ops-badge-neutral">${esc(e.member_id || 'member')}</span>
              <span class="ops-badge ops-badge-blue">${esc(localizedEntryKind(e.entry_kind || 'note'))}</span>
              ${sevBadge}
              ${verBadge}
            </div>
            ${locStr ? `<span class="meta-mono">${esc(locStr)}</span>` : ''}
          </div>
          ${e.title ? `<div class="surface-row-title">${esc(e.title)}</div>` : ''}
          ${e.detail ? `<div class="surface-row-desc">${esc(e.detail)}</div>` : ''}
          ${fixBlock}
        </div>`;
      }).filter(Boolean).join('')}</div>`
      : `<div class="surface-empty">${esc(tr('swarm.entries_empty', 'No board entries recorded.'))}</div>`;

    const notesParts = [];
    if (notes.length > 0) {
      notesParts.push(`<div class="section-block">
        <div class="field-label">${esc(tr('swarm.notes_sub', 'Notes'))}</div>
        <div class="surface-list">${notes.map((n) => `<div class="surface-row"><div class="surface-row-desc">${esc(n)}</div></div>`).join('')}</div>
      </div>`);
    }
    if (openQuestions.length > 0) {
      notesParts.push(`<div class="section-block">
        <div class="field-label">${esc(tr('swarm.open_questions_sub', 'Open Questions'))}</div>
        <div class="surface-list">${openQuestions.map((q) => `<div class="surface-row"><div class="surface-row-desc">${esc(q)}</div></div>`).join('')}</div>
      </div>`);
    }
    const notesBody = notesParts.length > 0
      ? notesParts.join('')
      : `<div class="surface-empty">${esc(tr('swarm.notes_empty', 'No notes or open questions.'))}</div>`;

    return {
      rejectedCount: rejected.length,
      rejectedBody,
      entriesCount: entries.length,
      entriesBody,
      notesCount: notes.length + openQuestions.length,
      notesBody
    };
  }

  function buildSwarmViewModel(s) {
    const runs = Array.isArray(s.swarms) ? s.swarms : [];
    const selectedId = s.currentSwarmId || (runs[0] && runs[0].id) || null;
    const selectedRun = (selectedId && s.currentSwarm && s.currentSwarm.id === selectedId)
      ? s.currentSwarm
      : ((selectedId && s.swarmsByID[selectedId])
        ? s.swarmsByID[selectedId]
        : (runs.find((r) => r && r.id === selectedId) || null));

    if (!selectedRun) {
      return { runs, selectedRun: null };
    }

    const digest = parseSwarmDigest(selectedRun);
    const runActive = isActiveSwarmStatus(selectedRun.status);
    const rawMembers = Array.isArray(selectedRun.members) ? selectedRun.members.slice() : [];
    rawMembers.sort((a, b) => {
      const aAnc = String((a && a.role_kind) || '').toLowerCase() === 'anchor' ? 1 : 0;
      const bAnc = String((b && b.role_kind) || '').toLowerCase() === 'anchor' ? 1 : 0;
      if (aAnc !== bAnc) return aAnc - bAnc;
      return String((a && a.member_id) || '').localeCompare(String((b && b.member_id) || ''));
    });

    const runDeltas = s.swarmMemberDeltas[selectedRun.id] || {};
    const memberCount = rawMembers.length > 0 ? rawMembers.length : Number((digest && digest.member_count) || selectedRun.member_count || 0);
    const doneCount = rawMembers.length > 0
      ? rawMembers.filter((m) => m && m.status === 'done').length
      : Number((digest && digest.done_count) || selectedRun.done_count || 0);
    const quorum = Number((digest && digest.quorum) || selectedRun.quorum || 0);
    let liveMemberCostSum = 0;
    for (let i = 0; i < rawMembers.length; i++) {
      const m = rawMembers[i];
      const ld = m ? runDeltas[m.member_id] : null;
      liveMemberCostSum += Math.max(
        Number((m && m.est_cost_usd) || 0),
        Number((ld && ld.est_cost_usd) || 0)
      );
    }
    const baseEstCost = Number((digest && digest.est_cost_usd > 0) ? digest.est_cost_usd : (selectedRun.est_cost_usd || 0));
    const estCost = Math.max(baseEstCost, liveMemberCostSum);
    const maxCost = Number(selectedRun.max_cost_usd || 0);

    let cacheHitText = '—';
    if (digest && typeof digest.cache_hit_ratio === 'number' && Number.isFinite(digest.cache_hit_ratio) && digest.cache_hit_ratio > 0) {
      cacheHitText = `${Math.round(Math.max(0, Math.min(1, digest.cache_hit_ratio)) * 100)}%`;
    } else if (rawMembers.length > 0) {
      let sumIn = 0;
      let sumCached = 0;
      for (let i = 0; i < rawMembers.length; i++) {
        const m = rawMembers[i];
        const ld = m ? runDeltas[m.member_id] : null;
        sumIn += Math.max(Number((m && m.input_tokens) || 0), Number((ld && ld.input_tokens) || 0));
        sumCached += Math.max(Number((m && m.cached_input_tokens) || 0), Number((ld && ld.cached_input_tokens) || 0));
      }
      const pct = computeCachePct(sumCached, sumIn);
      if (pct !== null) cacheHitText = `${pct}%`;
    }

    const presetKind = localizedPresetKind(selectedRun.preset, selectedRun.kind);
    const isoMode = String(selectedRun.isolation_mode || 'blind').trim();
    const isoCls = isoMode === 'shared_board' ? 'ops-badge-blue' : 'ops-badge-purple';
    const anchorAdj = Boolean(selectedRun.anchor_adjudicated || (digest && digest.anchor_adjudicated));

    const titleRowHTML = `<span class="swarm-run-title">${esc(selectedRun.title || selectedRun.id)}</span>
      <span class="ops-badge ops-badge-neutral">${esc(presetKind)}</span>
      <span class="ops-badge ${isoCls}">${esc(localizedIsolation(isoMode))}</span>
      <span class="status-pill ${statusPillTone(selectedRun.status)}">${esc(localizedStatus(selectedRun.status))}</span>
      ${anchorAdj ? `<span class="ops-badge ops-badge-green">${esc(tr('swarm.anchor_adjudicated', 'anchor adjudicated'))}</span>` : ''}`;

    const driftVisible = Boolean(digest && digest.workspace_drifted);
    const driftText = driftVisible ? String(digest.drift_warning || tr('swarm.drift_default', 'Workspace drifted during swarm run.')) : '';
    const driftInnerHTML = driftVisible ? `${ico('alert', 14)}<span>${esc(driftText)}</span>` : '';

    const selDotCls = `sdot ${statusDotTone(selectedRun.status)}${runActive ? ' pulse' : ''}`;
    const selTitle = String(selectedRun.title || selectedRun.id || '');
    const selProgress = memberCount > 0 ? `${doneCount}/${memberCount}` : localizedStatus(selectedRun.status);

    return {
      runs,
      selectedRun,
      digest,
      runActive,
      rawMembers,
      selDotCls,
      selTitle,
      selProgress,
      quorumVal: quorum > 0
        ? tr('swarm.quorum_fmt', '{done}/{total} (quorum {quorum})', { done: doneCount, total: memberCount, quorum })
        : `${doneCount}/${memberCount}`,
      costVal: maxCost > 0 ? `${formatCostUSD(estCost)} / ${formatCostUSD(maxCost)}` : formatCostUSD(estCost),
      cacheHitText,
      titleRowHTML,
      originSessionId: String(selectedRun.origin_session_id || ''),
      goalText: String(selectedRun.goal || ''),
      errorText: String(selectedRun.error_summary || ''),
      driftVisible,
      driftInnerHTML,
      findingsData: buildConsensusFindingsData(digest, runActive),
      detailsData: buildCollapsibleDetailsData(selectedRun, digest)
    };
  }

  function renderSwarmSkeletonHTML(vm, openDetails) {
    const selectedRun = vm.selectedRun;
    const runId = selectedRun ? String(selectedRun.id || '') : '';
    const validRuns = (vm.runs || []).filter((r) => r && r.id);
    const hasRuns = validRuns.length > 0;
    const hasMembers = Boolean(selectedRun && vm.rawMembers.length > 0);
    const membersCardsHTML = hasMembers
      ? vm.rawMembers.map((m) => renderMemberCard(selectedRun, m, vm.runActive)).join('')
      : '';
    const findingsCount = selectedRun ? vm.findingsData.count : 0;
    const findingsBodyHTML = selectedRun ? vm.findingsData.bodyHTML : '';
    const detailsData = selectedRun
      ? vm.detailsData
      : { rejectedCount: 0, rejectedBody: '', entriesCount: 0, entriesBody: '', notesCount: 0, notesBody: '' };

    return `<div class="page-head" data-swarm-slot="header">
        <div class="page-head-main">
          <div class="page-title">${esc(tr('swarm.title', 'Swarm'))}</div>
          <div class="page-subtitle">${esc(tr('swarm.subtitle', 'Parallel read-only lens execution, live progress, and verified consensus findings.'))}</div>
        </div>
        <div class="page-head-actions">
          <button type="button" id="swarm-history-btn" class="filter-dropdown-btn swarm-history-trigger" data-action="open-swarm-history-menu" aria-haspopup="menu" aria-expanded="false" data-swarm-slot="history-btn" aria-label="${esc(tr('swarm.history_label', 'Swarm runs', 'スウォーム実行'))}"${hasRuns ? '' : ' hidden'}>
            <i class="${esc(selectedRun ? vm.selDotCls : 'sdot muted')}" data-swarm-slot="runs-selected-dot"></i>
            <span class="swarm-history-title" data-swarm-slot="runs-selected-title">${esc(selectedRun ? vm.selTitle : '')}</span>
            <span class="meta-mono tabular" data-swarm-slot="runs-selected-progress">${esc(selectedRun ? vm.selProgress : '')}</span>
            <span class="swarm-history-count tabular" data-swarm-slot="runs-count">${validRuns.length}</span>
            <span class="swarm-history-chevron" aria-hidden="true">${ico('chevron-down', 16)}</span>
          </button>
          <button type="button" class="btn ghost sm" data-action="swarm-refresh">${ico('refresh', 16)}<span>${esc(tr('swarm.refresh', 'Refresh', '再読み込み'))}</span></button>
        </div>
      </div>
      <div class="surface-list" data-swarm-slot="empty"${selectedRun ? ' hidden' : ''}><div class="surface-empty">${esc(tr('swarm.empty', 'No swarm runs yet. Start a read-only swarm from Chat to inspect parallel lenses and consensus findings.', 'スウォーム実行はまだありません。チャットから読み取り専用スウォームを開始すると、並列レンズと合意所見を確認できます。'))}</div></div>
      <div class="swarm-view-body" data-swarm-slot="body"${selectedRun ? '' : ' hidden'}>
        <div class="swarm-run-header inline-form-card" data-swarm-slot="run-header" data-run-id="${esc(runId)}">
          <div class="surface-row-top">
            <div class="surface-row-title" data-swarm-slot="run-title-row">${selectedRun ? vm.titleRowHTML : ''}</div>
            <div class="btn-row" data-swarm-slot="run-actions">
              <button type="button" class="btn ghost sm" data-action="swarm-open-session" data-swarm-btn="origin" data-sid="${esc(selectedRun ? vm.originSessionId : '')}"${selectedRun && vm.originSessionId ? '' : ' hidden'}>${ico('chat', 16)}<span>${esc(tr('swarm.origin_chat', 'Origin Chat', '元のチャット'))}</span></button>
              <button type="button" class="btn soft-red sm" data-action="swarm-cancel-run" data-swarm-btn="cancel" data-run-id="${esc(runId)}"${selectedRun && vm.runActive ? '' : ' hidden'}>${ico('stop', 16)}<span>${esc(tr('swarm.cancel', 'Cancel', '中止'))}</span></button>
              <button type="button" class="btn ghost sm" data-action="swarm-delete-run" data-swarm-btn="delete" data-run-id="${esc(runId)}">${ico('trash', 16)}<span>${esc(tr('swarm.delete', 'Delete', '削除'))}</span></button>
            </div>
          </div>
          <div class="surface-row-desc" data-swarm-slot="run-goal"${selectedRun && vm.goalText ? '' : ' hidden'}>${selectedRun && vm.goalText ? esc(vm.goalText) : ''}</div>
          <div class="metric-strip swarm-metrics">
            <div class="metric-item"><span class="metric-label">${esc(tr('swarm.metric_members_quorum', 'Members / Quorum'))}</span><span class="metric-val tabular" data-swarm-slot="metric-quorum">${selectedRun ? esc(vm.quorumVal) : ''}</span></div>
            <div class="metric-item"><span class="metric-label">${esc(tr('swarm.metric_est_cost', 'Est. Cost'))}</span><span class="metric-val tabular" data-swarm-slot="metric-cost">${selectedRun ? esc(vm.costVal) : ''}</span></div>
            <div class="metric-item"><span class="metric-label">${esc(tr('swarm.metric_cache_hit', 'Cache Hit'))}</span><span class="metric-val tabular" data-swarm-slot="metric-cache">${selectedRun ? esc(vm.cacheHitText) : '—'}</span></div>
          </div>
          <div class="lint-callout err" role="alert" data-swarm-slot="run-error"${selectedRun && vm.errorText ? '' : ' hidden'}>${selectedRun && vm.errorText ? esc(vm.errorText) : ''}</div>
          <div class="swarm-steer-bar" data-swarm-slot="steer-bar"${selectedRun && vm.runActive ? '' : ' hidden'}>
            <input type="text" class="field-input" id="swarm-steer-in" data-run-id="${esc(runId)}" placeholder="${esc(tr('swarm.steer_placeholder', 'Steer active swarm members…'))}" aria-label="${esc(tr('swarm.steer_aria', 'Steer active swarm members'))}" />
            <button type="button" class="btn soft-aqua sm" data-action="swarm-steer-run" data-swarm-btn="steer" data-run-id="${esc(runId)}">${ico('zap', 16)}<span>${esc(tr('swarm.steer', 'Steer', '指示を送る'))}</span></button>
          </div>
        </div>
        <div class="swarm-drift-banner lint-callout" role="alert" data-swarm-slot="drift-banner"${selectedRun && vm.driftVisible ? '' : ' hidden'}>${selectedRun ? vm.driftInnerHTML : ''}</div>
        <div class="section-block" data-swarm-slot="members-section">
          <div class="section-head">
            <span class="section-head-left"><span>${esc(tr('swarm.members_heading', 'Members'))}</span></span>
            <span class="section-meta tabular" data-swarm-slot="members-count">${selectedRun ? vm.rawMembers.length : 0}</span>
          </div>
          <div class="surface-list" data-swarm-slot="members-loading"${hasMembers ? ' hidden' : ''}><div class="surface-empty">${esc(tr('swarm.members_loading', 'Loading member details…'))}</div></div>
          <div class="swarm-members-grid" data-swarm-slot="members-grid"${hasMembers ? '' : ' hidden'}>${membersCardsHTML}</div>
        </div>
        <div class="section-block" data-swarm-slot="findings-section">
          <div class="section-head">
            <span class="section-head-left"><span>${esc(tr('swarm.findings_heading', 'Consensus Findings'))}</span></span>
            <span class="section-meta tabular" data-swarm-slot="findings-count">${findingsCount}</span>
          </div>
          <div data-swarm-slot="findings-body">${findingsBodyHTML}</div>
        </div>
        <div class="section-block swarm-details-group" data-swarm-slot="details-group">
          <details class="swarm-details inline-form-card" data-swarm-details="rejected"${openDetails && openDetails.has('rejected') ? ' open' : ''}>
            <summary class="section-head"><span>${esc(tr('swarm.rejected_heading', 'Rejected Findings'))}</span><span class="section-meta tabular" data-swarm-slot="rejected-count">${detailsData.rejectedCount}</span></summary>
            <div class="swarm-details-body" data-swarm-slot="rejected-body">${detailsData.rejectedBody}</div>
          </details>
          <details class="swarm-details inline-form-card" data-swarm-details="entries"${openDetails && openDetails.has('entries') ? ' open' : ''}>
            <summary class="section-head"><span>${esc(tr('swarm.entries_heading', 'Board Entries'))}</span><span class="section-meta tabular" data-swarm-slot="entries-count">${detailsData.entriesCount}</span></summary>
            <div class="swarm-details-body" data-swarm-slot="entries-body">${detailsData.entriesBody}</div>
          </details>
          <details class="swarm-details inline-form-card" data-swarm-details="notes"${openDetails && openDetails.has('notes') ? ' open' : ''}>
            <summary class="section-head"><span>${esc(tr('swarm.notes_heading', 'Notes & Open Questions'))}</span><span class="section-meta tabular" data-swarm-slot="notes-count">${detailsData.notesCount}</span></summary>
            <div class="swarm-details-body" data-swarm-slot="notes-body">${detailsData.notesBody}</div>
          </details>
        </div>
      </div>`;
  }

  function patchSwarmDOM(host, vm) {
    const emptyEl = host.querySelector('[data-swarm-slot="empty"]');
    const bodyEl = host.querySelector('[data-swarm-slot="body"]');
    if (!vm.selectedRun) {
      setHiddenIfChanged(emptyEl, false);
      setHiddenIfChanged(bodyEl, true);
      setHiddenIfChanged(host.querySelector('[data-swarm-slot="history-btn"]'), true);
      setTextIfChanged(host.querySelector('[data-swarm-slot="runs-count"]'), '0');
      refreshSwarmHistoryMenuIfOpen();
      return;
    }
    setHiddenIfChanged(emptyEl, true);
    setHiddenIfChanged(bodyEl, false);

    const run = vm.selectedRun;
    const validRunsCount = (vm.runs || []).filter((r) => r && r.id).length;
    setHiddenIfChanged(host.querySelector('[data-swarm-slot="history-btn"]'), validRunsCount === 0);
    setClassIfChanged(host.querySelector('[data-swarm-slot="runs-selected-dot"]'), vm.selDotCls);
    setTextIfChanged(host.querySelector('[data-swarm-slot="runs-selected-title"]'), vm.selTitle);
    setTextIfChanged(host.querySelector('[data-swarm-slot="runs-selected-progress"]'), vm.selProgress);
    setTextIfChanged(host.querySelector('[data-swarm-slot="runs-count"]'), String(validRunsCount));
    refreshSwarmHistoryMenuIfOpen();

    const headerEl = host.querySelector('[data-swarm-slot="run-header"]');
    setDataIfChanged(headerEl, 'runId', run.id);
    setHTML(host.querySelector('[data-swarm-slot="run-title-row"]'), vm.titleRowHTML);

    const originBtn = host.querySelector('[data-swarm-btn="origin"]');
    setHiddenIfChanged(originBtn, !vm.originSessionId);
    setDataIfChanged(originBtn, 'sid', vm.originSessionId);

    const cancelBtn = host.querySelector('[data-swarm-btn="cancel"]');
    setHiddenIfChanged(cancelBtn, !vm.runActive);
    setDataIfChanged(cancelBtn, 'runId', run.id);

    const deleteBtn = host.querySelector('[data-swarm-btn="delete"]');
    setDataIfChanged(deleteBtn, 'runId', run.id);

    const goalEl = host.querySelector('[data-swarm-slot="run-goal"]');
    setHiddenIfChanged(goalEl, !vm.goalText);
    setTextIfChanged(goalEl, vm.goalText);

    setTextIfChanged(host.querySelector('[data-swarm-slot="metric-quorum"]'), vm.quorumVal);
    setTextIfChanged(host.querySelector('[data-swarm-slot="metric-cost"]'), vm.costVal);
    setTextIfChanged(host.querySelector('[data-swarm-slot="metric-cache"]'), vm.cacheHitText);

    const errEl = host.querySelector('[data-swarm-slot="run-error"]');
    setHiddenIfChanged(errEl, !vm.errorText);
    setTextIfChanged(errEl, vm.errorText);

    const steerBar = host.querySelector('[data-swarm-slot="steer-bar"]');
    setHiddenIfChanged(steerBar, !vm.runActive);
    const steerIn = host.querySelector('#swarm-steer-in') || el('swarm-steer-in');
    if (steerIn && steerIn.dataset) {
      if (steerIn.dataset.runId && steerIn.dataset.runId !== run.id) {
        steerIn.value = '';
      }
      setDataIfChanged(steerIn, 'runId', run.id);
    }
    const steerBtn = host.querySelector('[data-swarm-btn="steer"]');
    setDataIfChanged(steerBtn, 'runId', run.id);

    const driftEl = host.querySelector('[data-swarm-slot="drift-banner"]');
    setHiddenIfChanged(driftEl, !vm.driftVisible);
    setHTML(driftEl, vm.driftInnerHTML);

    const hasMembers = vm.rawMembers.length > 0;
    setTextIfChanged(host.querySelector('[data-swarm-slot="members-count"]'), String(vm.rawMembers.length));
    setHiddenIfChanged(host.querySelector('[data-swarm-slot="members-loading"]'), hasMembers);
    const gridEl = host.querySelector('[data-swarm-slot="members-grid"]');
    setHiddenIfChanged(gridEl, !hasMembers);
    reconcileMemberCards(gridEl, run, vm.rawMembers, vm.runActive);

    setTextIfChanged(host.querySelector('[data-swarm-slot="findings-count"]'), String(vm.findingsData.count));
    setHTML(host.querySelector('[data-swarm-slot="findings-body"]'), vm.findingsData.bodyHTML);

    setTextIfChanged(host.querySelector('[data-swarm-slot="rejected-count"]'), String(vm.detailsData.rejectedCount));
    setHTML(host.querySelector('[data-swarm-slot="rejected-body"]'), vm.detailsData.rejectedBody);

    setTextIfChanged(host.querySelector('[data-swarm-slot="entries-count"]'), String(vm.detailsData.entriesCount));
    setHTML(host.querySelector('[data-swarm-slot="entries-body"]'), vm.detailsData.entriesBody);

    setTextIfChanged(host.querySelector('[data-swarm-slot="notes-count"]'), String(vm.detailsData.notesCount));
    setHTML(host.querySelector('[data-swarm-slot="notes-body"]'), vm.detailsData.notesBody);
  }

  function renderSwarmView() {
    const host = el('swarm-host');
    if (!host) return;
    const s = getState();
    const vm = buildSwarmViewModel(s);
    const currentLang = currentUILang();

    const hasDOMPatching = Boolean(
      typeof document !== 'undefined' &&
      document &&
      typeof document.createElement === 'function' &&
      typeof host.querySelector === 'function' &&
      host.querySelector('[data-swarm-slot="body"]') &&
      (!host.dataset || host.dataset.swarmLang === currentLang)
    );

    if (hasDOMPatching) {
      patchSwarmDOM(host, vm);
      return;
    }

    const openDetails = new Set();
    if (typeof host.querySelectorAll === 'function') {
      const nodes = host.querySelectorAll('details[data-swarm-details]');
      for (let i = 0; i < nodes.length; i++) {
        const d = nodes[i];
        if (d && d.open && d.dataset && d.dataset.swarmDetails) {
          openDetails.add(d.dataset.swarmDetails);
        }
      }
    }

    const prevSteerEl = el('swarm-steer-in');
    let steerSnap = null;
    if (prevSteerEl) {
      const focused = Boolean(typeof document !== 'undefined' && document && document.activeElement === prevSteerEl);
      steerSnap = {
        runId: String((prevSteerEl.dataset && prevSteerEl.dataset.runId) || ''),
        value: String(prevSteerEl.value || ''),
        selStart: typeof prevSteerEl.selectionStart === 'number' ? prevSteerEl.selectionStart : null,
        selEnd: typeof prevSteerEl.selectionEnd === 'number' ? prevSteerEl.selectionEnd : null,
        focused
      };
    }

    setHTML(host, renderSwarmSkeletonHTML(vm, openDetails));
    if (host.dataset) {
      host.dataset.swarmLang = currentLang;
    }
    if (s.popover && s.popover.kind === 'swarm-history') {
      const liveTrigger = typeof host.querySelector === 'function' ? host.querySelector('#swarm-history-btn') : null;
      if (liveTrigger) {
        if (typeof liveTrigger.setAttribute === 'function') liveTrigger.setAttribute('aria-expanded', 'true');
        s.popover.anchorEl = liveTrigger;
      }
      refreshSwarmHistoryMenuIfOpen();
    }

    if (vm.selectedRun && typeof host.querySelector === 'function') {
      const primeSlotHTML = (sel, html) => {
        const node = host.querySelector(sel);
        if (node) node._renderedHTML = String(html ?? '');
      };
      primeSlotHTML('[data-swarm-slot="run-title-row"]', vm.titleRowHTML);
      primeSlotHTML('[data-swarm-slot="drift-banner"]', vm.driftInnerHTML);
      primeSlotHTML('[data-swarm-slot="findings-body"]', vm.findingsData.bodyHTML);
      primeSlotHTML('[data-swarm-slot="rejected-body"]', vm.detailsData.rejectedBody);
      primeSlotHTML('[data-swarm-slot="entries-body"]', vm.detailsData.entriesBody);
      primeSlotHTML('[data-swarm-slot="notes-body"]', vm.detailsData.notesBody);
    }

    if (vm.selectedRun && steerSnap && steerSnap.runId === vm.selectedRun.id) {
      const nextIn = el('swarm-steer-in');
      if (nextIn) {
        nextIn.value = steerSnap.value;
        if (steerSnap.focused && typeof nextIn.focus === 'function') nextIn.focus();
        if (steerSnap.selStart !== null && steerSnap.selEnd !== null && typeof nextIn.setSelectionRange === 'function') {
          try {
            nextIn.setSelectionRange(steerSnap.selStart, steerSnap.selEnd);
          } catch (err) {
            // Ignore selection range errors on unsupported inputs.
          }
        }
      }
    }
  }

  function selectSessionSwarmCandidate(sessionID) {
    if (!sessionID) return null;
    const s = getState();
    const byId = new Map();
    for (let i = 0; i < s.swarms.length; i++) {
      const r = s.swarms[i];
      if (!r || !r.id || r.origin_session_id !== sessionID) continue;
      byId.set(r.id, r);
    }
    const cachedKeys = Object.keys(s.swarmsByID);
    for (let i = 0; i < cachedKeys.length; i++) {
      const r = s.swarmsByID[cachedKeys[i]];
      if (!r || !r.id || r.origin_session_id !== sessionID) continue;
      const prev = byId.get(r.id);
      byId.set(r.id, prev ? Object.assign({}, r, prev) : r);
    }
    const candidates = Array.from(byId.values());
    if (candidates.length === 0) return null;
    candidates.sort((a, b) => {
      const aAct = isActiveSwarmStatus(a.status) ? 1 : 0;
      const bAct = isActiveSwarmStatus(b.status) ? 1 : 0;
      if (aAct !== bAct) return bAct - aAct;
      const ca = Number(a.created_at || 0);
      const cb = Number(b.created_at || 0);
      if (ca !== cb) return cb - ca;
      return String(b.id || '').localeCompare(String(a.id || ''));
    });
    const best = candidates[0];
    const cached = s.swarmsByID[best.id];
    return cached ? Object.assign({}, cached, best) : best;
  }

  function renderInlineSwarmCard() {
    const card = el('inline-swarm-card');
    if (!card) return;
    const s = getState();
    if (s.draft || !s.currentSessionId) {
      card.hidden = true;
      setHTML(card, '');
      return;
    }
    const run = selectSessionSwarmCandidate(s.currentSessionId);
    if (!run) {
      card.hidden = true;
      setHTML(card, '');
      return;
    }

    const digest = parseSwarmDigest(run);
    const members = Array.isArray(run.members) ? run.members : [];
    const totalMembers = Math.max(
      members.length,
      Number(run.member_count || 0),
      Number((digest && digest.member_count) || 0)
    );
    const doneMembers = Math.max(
      members.filter((m) => m && m.status === 'done').length,
      Number(run.done_count || 0),
      Number((digest && digest.done_count) || 0)
    );
    const findings = (digest && Array.isArray(digest.consensus_findings)) ? digest.consensus_findings : [];
    const verifiedCount = findings.filter((f) => {
      const v = String((f && f.verification_status) || '').toLowerCase();
      return v === 'verified' || v === 'confirmed';
    }).length;
    const p0Count = findings.filter((f) => f && String(f.severity || '').toUpperCase() === 'P0').length;
    const p1Count = findings.filter((f) => f && String(f.severity || '').toUpperCase() === 'P1').length;

    const status = String(run.status || 'queued');
    const lowerStatus = status.toLowerCase();
    const sess = typeof AceLab.activeSessionObj === 'function'
      ? AceLab.activeSessionObj()
      : (s.currentSession || null);
    const sessionStuck = Boolean(sess && typeof AceLab.isSessionUnableToContinue === 'function'
      ? AceLab.isSessionUnableToContinue(sess)
      : (sess && (
        String(sess.attention_state || '').toLowerCase() === 'blocked' ||
        String(sess.attention_state || '').toLowerCase() === 'errored'
      )));
    const isBlockingFailed = lowerStatus === 'failed' && sessionStuck;
    const isNonBlockingTerminal = !sessionStuck &&
      (lowerStatus === 'failed' || lowerStatus === 'partial_done' || lowerStatus === 'timed_out');
    const statusTone = isNonBlockingTerminal ? 'muted' : statusPillTone(status);
    card.hidden = false;
    if (card.classList && typeof card.classList.toggle === 'function') {
      card.classList.toggle('has-fail', isBlockingFailed);
    }

    const metaParts = [tr('swarm.inline_members', '{done}/{total} members', { done: doneMembers, total: totalMembers })];
    if (digest) {
      let verText = tr('swarm.inline_verified', '{n} verified', { n: verifiedCount });
      if (findings.length > 0) {
        verText = tr('swarm.inline_verified_ratio', '{verified}/{total} verified', { verified: verifiedCount, total: findings.length });
        if (p0Count > 0 || p1Count > 0) {
          verText += ` (P0:${p0Count} P1:${p1Count})`;
        }
      }
      metaParts.push(verText);
    } else if (typeof run.verified_findings_count === 'number' && Number.isFinite(run.verified_findings_count)) {
      metaParts.push(tr('swarm.inline_verified', '{n} verified', { n: run.verified_findings_count }));
    }

    const titleText = String(run.title || run.id);
    const statusCls = `status-pill ${statusTone}`;
    const statusLabel = localizedStatus(status);
    const openLabel = tr('swarm.open_swarm', 'Open Swarm');
    const metaText = metaParts.join(' · ');

    if (typeof card.querySelector === 'function') {
      const titleEl = card.querySelector('[data-inline-swarm-slot="title"]');
      const statusEl = card.querySelector('[data-inline-swarm-slot="status"]');
      const metaEl = card.querySelector('[data-inline-swarm-slot="meta"]');
      const openBtn = card.querySelector('[data-inline-swarm-slot="open-btn"]');
      if (titleEl && statusEl && metaEl && openBtn) {
        setTextIfChanged(titleEl, titleText);
        setClassIfChanged(statusEl, statusCls);
        setTextIfChanged(statusEl, statusLabel);
        setTextIfChanged(metaEl, metaText);
        setDataIfChanged(openBtn, 'swarmId', run.id);
        setTextIfChanged(openBtn.querySelector('[data-inline-swarm-slot="open-label"]'), openLabel);
        return;
      }
    }

    setHTML(card, `<div class="inline-flow-head">
      <span class="inline-flow-title">
        ${ico('grid', 14)}
        <span data-inline-swarm-slot="title">${esc(titleText)}</span>
        <span class="${esc(statusCls)}" data-inline-swarm-slot="status">${esc(statusLabel)}</span>
      </span>
      <div class="btn-row">
        <span class="meta-mono tabular" data-inline-swarm-slot="meta">${esc(metaText)}</span>
        <button type="button" class="btn ghost sm" data-action="open-swarm-view" data-inline-swarm-slot="open-btn" data-swarm-id="${esc(run.id)}">${ico('external', 16)}<span data-inline-swarm-slot="open-label">${esc(openLabel)}</span></button>
      </div>
    </div>`);
  }

  function installInlineSwarmHooks() {
    if (typeof AceLab.renderChatView === 'function' && !AceLab.renderChatView._swarmHooked) {
      const origRenderChat = AceLab.renderChatView;
      const wrappedRenderChat = function () {
        const res = origRenderChat.apply(this, arguments);
        renderInlineSwarmCard();
        return res;
      };
      wrappedRenderChat._swarmHooked = true;
      AceLab.renderChatView = wrappedRenderChat;
      if (AceLab.views && AceLab.views.chat && AceLab.views.chat.render === origRenderChat) {
        AceLab.views.chat.render = wrappedRenderChat;
      }
    }
    if (typeof AceLab.renderTimeline === 'function' && !AceLab.renderTimeline._swarmHooked) {
      const origRenderTimeline = AceLab.renderTimeline;
      const wrappedRenderTimeline = function () {
        const res = origRenderTimeline.apply(this, arguments);
        renderInlineSwarmCard();
        return res;
      };
      wrappedRenderTimeline._swarmHooked = true;
      AceLab.renderTimeline = wrappedRenderTimeline;
    }
  }

  function submitSteerFromInput(runID) {
    const inp = el('swarm-steer-in');
    const id = String(runID || (inp && inp.dataset && inp.dataset.runId) || getState().currentSwarmId || '').trim();
    const text = inp ? String(inp.value || '').trim() : '';
    if (!id) return;
    if (!text) {
      toast(tr('swarm.toast.enter_steer', 'Enter steer guidance first'), true);
      return;
    }
    controlSwarmRun(id, { action: 'steer', text }).then((res) => {
      if (res) {
        const liveIn = el('swarm-steer-in');
        if (liveIn) liveIn.value = '';
      }
    });
  }

  if (typeof AceLab.registerView === 'function') {
    AceLab.registerView('swarm', {
      render: renderSwarmView,
      onActivate: () => {
        renderSwarmView();
        loadSwarms().catch((err) => toast((err && err.message) || tr('swarm.toast.load_failed', 'Failed to load swarms'), true));
      }
    });
  }

  if (typeof AceLab.registerActions === 'function') {
    AceLab.registerActions({
      'open-swarm-view': (target) => {
        const ds = (target && target.dataset) || {};
        const runId = String(ds.swarmId || ds.runId || '').trim();
        const s = getState();
        if (runId) {
          s.currentSwarmId = runId;
          if (s.swarmsByID[runId]) {
            s.currentSwarm = s.swarmsByID[runId];
          }
        }
        if (typeof AceLab.switchView === 'function') {
          AceLab.switchView('swarm', runId ? { swarmId: runId } : undefined);
        } else {
          s.view = 'swarm';
          syncSwarmViewHash('push');
          renderSwarmView();
        }
        if (runId) {
          loadSwarmDetail(runId).catch((err) => toast((err && err.message) || tr('swarm.toast.detail_failed', 'Failed to load swarm detail'), true));
        }
      },
      'swarm-refresh': () => {
        loadSwarms().catch((err) => toast((err && err.message) || tr('swarm.toast.refresh_failed', 'Failed to refresh swarms'), true));
      },
      'open-swarm-history-menu': (target) => {
        const anchor = (target && target.dataset && target.hasAttribute && target.hasAttribute('aria-haspopup')) ? target : el('swarm-history-btn');
        openSwarmHistoryMenu(anchor);
      },
      'swarm-select-run': (target) => {
        const ds = (target && target.dataset) || {};
        const runId = String(ds.runId || ds.swarmId || '').trim();
        if (!runId) return;
        if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
        const s = getState();
        s.currentSwarmId = runId;
        s.currentSwarm = s.swarmsByID[runId] || null;
        if (typeof AceLab.syncRoute === 'function') {
          AceLab.syncRoute({ view: 'swarm', runId: runId, push: true });
        } else {
          syncSwarmViewHash('push');
        }
        renderSwarmView();
        if (typeof AceLab.syncDocumentTitle === 'function') AceLab.syncDocumentTitle();
        loadSwarmDetail(runId).catch((err) => toast((err && err.message) || tr('swarm.toast.detail_failed', 'Failed to load swarm detail', 'スウォーム詳細の読み込みに失敗しました'), true));
      },
      'swarm-cancel-run': (target) => {
        const runId = String((target && target.dataset && target.dataset.runId) || getState().currentSwarmId || '').trim();
        if (runId) controlSwarmRun(runId, { action: 'cancel' });
      },
      'swarm-delete-run': (target) => {
        const runId = String((target && target.dataset && target.dataset.runId) || getState().currentSwarmId || '').trim();
        if (runId) deleteSwarmRun(runId);
      },
      'swarm-steer-run': (target) => {
        const runId = String((target && target.dataset && target.dataset.runId) || getState().currentSwarmId || '').trim();
        submitSteerFromInput(runId);
      },
      'swarm-cancel-member': (target) => {
        const ds = (target && target.dataset) || {};
        const runId = String(ds.runId || getState().currentSwarmId || '').trim();
        const memberId = String(ds.memberId || '').trim();
        if (runId && memberId) {
          controlSwarmRun(runId, { action: 'cancel_member', member_id: memberId });
        }
      },
      'swarm-open-session': (target) => {
        const sid = String((target && target.dataset && target.dataset.sid) || '').trim();
        if (!sid) return;
        if (typeof AceLab.switchView === 'function') AceLab.switchView('chat');
        if (typeof AceLab.selectSession === 'function') {
          AceLab.selectSession(sid).catch((err) => toast((err && err.message) || tr('swarm.toast.open_session_failed', 'Failed to open session'), true));
        }
      }
    });
  }

  installInlineSwarmHooks();

  Object.assign(AceLab, {
    isActiveSwarmStatus,
    activeSwarmCount,
    loadSwarms,
    loadSwarmDetail,
    ingestSwarmMemberDelta,
    handleSwarmUpdated,
    handleSwarmEntry,
    controlSwarmRun,
    deleteSwarmRun,
    renderSwarmView,
    renderInlineSwarmCard,
    openSwarmHistoryMenu,
    installInlineSwarmHooks
  });
})();
