// Swarm view and inline chat card module.
(function () {
  'use strict';

  const AceLab = (window.AceLab = window.AceLab || {});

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

  function getState() {
    if (!AceLab.state || typeof AceLab.state !== 'object') {
      AceLab.state = {};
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

  function syncSwarmViewHash() {
    const s = getState();
    if (s.view === 'swarm' && typeof AceLab.syncViewHash === 'function') {
      AceLab.syncViewHash('swarm', { swarmId: s.currentSwarmId || null });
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
      member.tool_calls = delta.tool_calls;
    }
    if (typeof delta.input_tokens === 'number' && Number.isFinite(delta.input_tokens)) {
      member.input_tokens = delta.input_tokens;
    }
    if (typeof delta.cached_input_tokens === 'number' && Number.isFinite(delta.cached_input_tokens)) {
      member.cached_input_tokens = delta.cached_input_tokens;
    }
    if (typeof delta.output_tokens === 'number' && Number.isFinite(delta.output_tokens)) {
      member.output_tokens = delta.output_tokens;
    }
    if (typeof delta.est_cost_usd === 'number' && Number.isFinite(delta.est_cost_usd)) {
      member.est_cost_usd = delta.est_cost_usd;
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
      if (action === 'cancel') toast('Swarm run canceled');
      else if (action === 'cancel_member') toast('Swarm member canceled');
      else if (action === 'steer') toast('Steer sent to swarm');
      else toast('Swarm updated');
      renderSwarmView();
      notifyIndicatorsAndInline();
      loadSwarms().catch(() => {});
      return run || res;
    } catch (err) {
      toast((err && err.message) || 'Swarm control failed', true);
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
      toast('Swarm run deleted');
      renderSwarmView();
      notifyIndicatorsAndInline();
      loadSwarms().catch(() => {});
      return true;
    } catch (err) {
      toast((err && err.message) || 'Failed to delete swarm run', true);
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

  function renderMemberCard(run, member, runActive) {
    const s = getState();
    const runDeltas = s.swarmMemberDeltas[run.id] || {};
    const liveDelta = runDeltas[member.member_id] || null;
    const isAnchor = String(member.role_kind || '').toLowerCase() === 'anchor';
    const roleLabel = isAnchor ? 'ANCHOR' : 'LENS';
    const roleCls = isAnchor ? 'ops-badge-purple' : 'ops-badge-aqua';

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
    const previewText = liveText || (isActiveMemberStatus(effStatus) && liveReason ? `[thinking] ${liveReason}` : summaryText);
    const previewHTML = previewText
      ? `<pre class="task-log-pre swarm-member-preview">${esc(previewText)}</pre>`
      : '';
    const errHTML = member.error_summary
      ? `<div class="lint-callout err">${esc(member.error_summary)}</div>`
      : '';
    const phaseBadge = (effPhase && effPhase.toLowerCase() !== effStatus.toLowerCase())
      ? `<span class="ops-badge ops-badge-neutral">${esc(effPhase)}</span>`
      : '';
    const cancelBtn = (runActive && isActiveMemberStatus(effStatus))
      ? `<div class="btn-row"><button type="button" class="btn soft-red sm" data-action="swarm-cancel-member" data-run-id="${esc(run.id)}" data-member-id="${esc(member.member_id)}">${ico('stop', 12)}<span>Cancel Member</span></button></div>`
      : '';

    const tokenParts = [
      `${toolCalls} tools`,
      `in ${formatCompactTokens(inTok)} · out ${formatCompactTokens(outTok)}`
    ];
    if (cachePct !== null) {
      tokenParts.push(`cache ${cachePct}%`);
    }
    tokenParts.push(formatCostUSD(estCost));

    return `<div class="swarm-member-card inline-form-card" data-member-id="${esc(member.member_id)}" data-role-kind="${esc(member.role_kind || 'lens')}">
      <div class="surface-row-top">
        <div class="surface-row-title">
          <span class="ops-badge ${roleCls}">${esc(roleLabel)}</span>
          <span>${esc(member.title || member.member_id)}</span>
        </div>
        <div class="ops-proposal-badges">
          <span class="status-pill ${statusPillTone(effStatus)}">${esc(effStatus)}</span>
          ${phaseBadge}
        </div>
      </div>
      <div class="meta-mono">${esc(modelLine)}</div>
      <div class="meta-line tabular mono">${esc(tokenParts.join(' · '))}</div>
      ${previewHTML}
      ${errHTML}
      ${cancelBtn}
    </div>`;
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
      ? `<span class="ops-badge ops-badge-purple">${esc(finding.anchor_verdict)}</span>`
      : '';
    const catBadge = finding.category
      ? `<span class="ops-badge ops-badge-neutral">${esc(finding.category)}</span>`
      : '';
    const membersLine = Array.isArray(finding.member_ids) && finding.member_ids.length > 0
      ? `<div class="meta-line mono">Members: ${esc(finding.member_ids.join(', '))}</div>`
      : '';
    const fixHTML = finding.suggested_fix
      ? `<div class="swarm-finding-fix"><div class="field-label">Suggested fix</div><pre class="task-log-pre">${esc(finding.suggested_fix)}</pre></div>`
      : '';
    return `<div class="surface-row swarm-finding-row" data-severity="${esc(sev)}">
      <div class="surface-row-top">
        <div class="ops-proposal-badges">
          <span class="ops-badge ${severityBadgeClass(sev)}">${esc(sev)}</span>
          <span class="ops-badge ${verificationBadgeClass(ver)}">${esc(ver)}</span>
          <span class="ops-badge ops-badge-neutral tabular">${esc(`${agree}x`)}</span>
          ${anchorBadge}
          ${catBadge}
        </div>
        ${locParts.length ? `<span class="meta-mono">${esc(locParts.join(' · '))}</span>` : ''}
      </div>
      <div class="surface-row-title">${esc(finding.title || '(untitled finding)')}</div>
      ${finding.detail ? `<div class="surface-row-desc">${esc(finding.detail)}</div>` : ''}
      ${fixHTML}
      ${membersLine}
    </div>`;
  }

  function renderConsensusFindingsSection(digest, runActive) {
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
      : `<div class="surface-list"><div class="surface-empty">${esc(runActive ? 'Consensus findings will appear here once synthesized.' : 'No consensus findings reported.')}</div></div>`;

    return `<div class="section-block">
      <div class="section-head">
        <span class="section-head-left"><span>Consensus Findings</span></span>
        <span class="section-meta tabular">${raw.length}</span>
      </div>
      ${bodyHTML}
    </div>`;
  }

  function renderCollapsibleDetailsSections(run, digest, openSet) {
    const rejected = (digest && Array.isArray(digest.rejected_findings)) ? digest.rejected_findings : [];
    const entries = Array.isArray(run.entries) ? run.entries : [];
    const notes = (digest && Array.isArray(digest.notes)) ? digest.notes : [];
    const openQuestions = (digest && Array.isArray(digest.open_questions)) ? digest.open_questions : [];

    const rejectedBody = rejected.length > 0
      ? `<div class="surface-list">${rejected.map((f) => renderFindingRow(f, f.severity || 'info')).join('')}</div>`
      : `<div class="surface-empty">No rejected findings.</div>`;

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
          ? `<span class="ops-badge ${verificationBadgeClass(e.verification_status)}">${esc(e.verification_status)}</span>`
          : '';
        const fixBlock = e.suggested_fix
          ? `<pre class="task-log-pre">${esc(e.suggested_fix)}</pre>`
          : '';
        return `<div class="surface-row swarm-entry-row" data-entry-seq="${esc(String(e.seq || 0))}">
          <div class="surface-row-top">
            <div class="ops-proposal-badges">
              <span class="meta-mono tabular">#${esc(String(e.seq || 0))}</span>
              <span class="ops-badge ops-badge-neutral">${esc(e.member_id || 'member')}</span>
              <span class="ops-badge ops-badge-blue">${esc(e.entry_kind || 'note')}</span>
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
      : `<div class="surface-empty">No board entries recorded.</div>`;

    const notesParts = [];
    if (notes.length > 0) {
      notesParts.push(`<div class="section-block">
        <div class="field-label">Notes</div>
        <div class="surface-list">${notes.map((n) => `<div class="surface-row"><div class="surface-row-desc">${esc(n)}</div></div>`).join('')}</div>
      </div>`);
    }
    if (openQuestions.length > 0) {
      notesParts.push(`<div class="section-block">
        <div class="field-label">Open Questions</div>
        <div class="surface-list">${openQuestions.map((q) => `<div class="surface-row"><div class="surface-row-desc">${esc(q)}</div></div>`).join('')}</div>
      </div>`);
    }
    const notesBody = notesParts.length > 0
      ? notesParts.join('')
      : `<div class="surface-empty">No notes or open questions.</div>`;

    return `<div class="section-block swarm-details-group">
      <details class="swarm-details inline-form-card" data-swarm-details="rejected"${openSet.has('rejected') ? ' open' : ''}>
        <summary class="section-head"><span>Rejected Findings</span><span class="section-meta tabular">${rejected.length}</span></summary>
        ${rejectedBody}
      </details>
      <details class="swarm-details inline-form-card" data-swarm-details="entries"${openSet.has('entries') ? ' open' : ''}>
        <summary class="section-head"><span>Board Entries</span><span class="section-meta tabular">${entries.length}</span></summary>
        ${entriesBody}
      </details>
      <details class="swarm-details inline-form-card" data-swarm-details="notes"${openSet.has('notes') ? ' open' : ''}>
        <summary class="section-head"><span>Notes &amp; Open Questions</span><span class="section-meta tabular">${notes.length + openQuestions.length}</span></summary>
        ${notesBody}
      </details>
    </div>`;
  }

  function renderSwarmView() {
    const host = el('swarm-host');
    if (!host) return;
    const s = getState();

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

    const headerBarHTML = `<div class="page-head">
      <div class="page-head-main">
        <div class="page-title">Swarm</div>
        <div class="page-subtitle">Parallel read-only lens execution, live progress, and verified consensus findings.</div>
      </div>
      <div class="page-head-actions">
        <button type="button" class="btn ghost sm" data-action="swarm-refresh">${ico('refresh', 14)}<span>Refresh</span></button>
      </div>
    </div>`;

    const runs = Array.isArray(s.swarms) ? s.swarms : [];
    const selectedId = s.currentSwarmId || (runs[0] && runs[0].id) || null;
    const selectedRun = (selectedId && s.currentSwarm && s.currentSwarm.id === selectedId)
      ? s.currentSwarm
      : ((selectedId && s.swarmsByID[selectedId])
        ? s.swarmsByID[selectedId]
        : (runs.find((r) => r && r.id === selectedId) || null));

    if (!selectedRun) {
      host.innerHTML = `${headerBarHTML}
        <div class="surface-list"><div class="surface-empty">No swarm runs yet. Start a read-only swarm from Chat to inspect parallel lenses and consensus findings.</div></div>`;
      return;
    }

    const selectorPillsHTML = runs.length > 0
      ? `<div class="filter-pills swarm-run-pills" role="list" aria-label="Swarm runs">${runs.map((r) => {
        if (!r || !r.id) return '';
        const isSel = r.id === selectedRun.id;
        const active = isActiveSwarmStatus(r.status);
        const total = Number(r.member_count || 0);
        const done = Number(r.done_count || 0);
        const progress = total > 0 ? `${done}/${total}` : String(r.status || 'queued');
        return `<button type="button" class="filter-pill swarm-run-pill${isSel ? ' active' : ''}" data-action="swarm-select-run" data-run-id="${esc(r.id)}" aria-pressed="${isSel ? 'true' : 'false'}">
          <i class="sdot ${statusDotTone(r.status)}${active ? ' pulse' : ''}"></i>
          <span>${esc(r.title || r.id)}</span>
          <span class="meta-mono tabular">${esc(progress)}</span>
        </button>`;
      }).filter(Boolean).join('')}</div>`
      : '';

    const digest = parseSwarmDigest(selectedRun);
    const runActive = isActiveSwarmStatus(selectedRun.status);
    const rawMembers = Array.isArray(selectedRun.members) ? selectedRun.members.slice() : [];
    rawMembers.sort((a, b) => {
      const aAnc = String((a && a.role_kind) || '').toLowerCase() === 'anchor' ? 1 : 0;
      const bAnc = String((b && b.role_kind) || '').toLowerCase() === 'anchor' ? 1 : 0;
      if (aAnc !== bAnc) return aAnc - bAnc;
      return String((a && a.member_id) || '').localeCompare(String((b && b.member_id) || ''));
    });

    const memberCount = rawMembers.length > 0 ? rawMembers.length : Number((digest && digest.member_count) || selectedRun.member_count || 0);
    const doneCount = rawMembers.length > 0
      ? rawMembers.filter((m) => m && m.status === 'done').length
      : Number((digest && digest.done_count) || selectedRun.done_count || 0);
    const quorum = Number((digest && digest.quorum) || selectedRun.quorum || 0);
    const estCost = Number((digest && digest.est_cost_usd > 0) ? digest.est_cost_usd : (selectedRun.est_cost_usd || 0));
    const maxCost = Number(selectedRun.max_cost_usd || 0);

    let cacheHitText = '—';
    if (digest && typeof digest.cache_hit_ratio === 'number' && Number.isFinite(digest.cache_hit_ratio) && digest.cache_hit_ratio > 0) {
      cacheHitText = `${Math.round(Math.max(0, Math.min(1, digest.cache_hit_ratio)) * 100)}%`;
    } else if (rawMembers.length > 0) {
      const runDeltas = s.swarmMemberDeltas[selectedRun.id] || {};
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

    const presetStr = String(selectedRun.preset || '').trim();
    const kindStr = String(selectedRun.kind || 'custom').trim();
    const presetKind = (presetStr && presetStr !== kindStr) ? `${presetStr} · ${kindStr}` : (presetStr || kindStr);
    const isoMode = String(selectedRun.isolation_mode || 'blind').trim();
    const isoCls = isoMode === 'shared_board' ? 'ops-badge-blue' : 'ops-badge-purple';
    const anchorAdj = Boolean(selectedRun.anchor_adjudicated || (digest && digest.anchor_adjudicated));

    const originBtn = selectedRun.origin_session_id
      ? `<button type="button" class="btn ghost sm" data-action="swarm-open-session" data-sid="${esc(selectedRun.origin_session_id)}">${ico('chat', 13)}<span>Origin Chat</span></button>`
      : '';
    const cancelBtn = runActive
      ? `<button type="button" class="btn soft-red sm" data-action="swarm-cancel-run" data-run-id="${esc(selectedRun.id)}">${ico('stop', 12)}<span>Cancel</span></button>`
      : '';
    const deleteBtn = `<button type="button" class="btn ghost sm" data-action="swarm-delete-run" data-run-id="${esc(selectedRun.id)}">${ico('trash', 13)}<span>Delete</span></button>`;

    const steerBarHTML = runActive
      ? `<div class="swarm-steer-bar">
          <input type="text" class="field-input" id="swarm-steer-in" data-run-id="${esc(selectedRun.id)}" placeholder="Steer active swarm members…" aria-label="Steer active swarm members" />
          <button type="button" class="btn soft-aqua sm" data-action="swarm-steer-run" data-run-id="${esc(selectedRun.id)}">${ico('zap', 13)}<span>Steer</span></button>
        </div>`
      : '';

    const driftBannerHTML = (digest && digest.workspace_drifted)
      ? `<div class="swarm-drift-banner lint-callout" role="alert">${ico('alert', 14)}<span>${esc(digest.drift_warning || 'Workspace drifted during swarm run.')}</span></div>`
      : '';

    const runErrHTML = selectedRun.error_summary
      ? `<div class="lint-callout err" role="alert">${esc(selectedRun.error_summary)}</div>`
      : '';

    const membersGridHTML = rawMembers.length > 0
      ? `<div class="swarm-members-grid">${rawMembers.map((m) => renderMemberCard(selectedRun, m, runActive)).join('')}</div>`
      : `<div class="surface-list"><div class="surface-empty">Loading member details…</div></div>`;

    const quorumVal = quorum > 0 ? `${doneCount}/${memberCount} (quorum ${quorum})` : `${doneCount}/${memberCount}`;
    const costVal = maxCost > 0 ? `${formatCostUSD(estCost)} / ${formatCostUSD(maxCost)}` : formatCostUSD(estCost);

    host.innerHTML = `${headerBarHTML}
      ${selectorPillsHTML}
      <div class="swarm-run-header inline-form-card" data-run-id="${esc(selectedRun.id)}">
        <div class="surface-row-top">
          <div class="surface-row-title">
            <span class="swarm-run-title">${esc(selectedRun.title || selectedRun.id)}</span>
            <span class="ops-badge ops-badge-neutral">${esc(presetKind)}</span>
            <span class="ops-badge ${isoCls}">${esc(isoMode)}</span>
            <span class="status-pill ${statusPillTone(selectedRun.status)}">${esc(selectedRun.status || 'queued')}</span>
            ${anchorAdj ? '<span class="ops-badge ops-badge-green">anchor adjudicated</span>' : ''}
          </div>
          <div class="btn-row">${originBtn}${cancelBtn}${deleteBtn}</div>
        </div>
        ${selectedRun.goal ? `<div class="surface-row-desc">${esc(selectedRun.goal)}</div>` : ''}
        <div class="metric-strip swarm-metrics">
          <div class="metric-item"><span class="metric-label">Members / Quorum</span><span class="metric-val tabular">${esc(quorumVal)}</span></div>
          <div class="metric-item"><span class="metric-label">Est. Cost</span><span class="metric-val tabular">${esc(costVal)}</span></div>
          <div class="metric-item"><span class="metric-label">Cache Hit</span><span class="metric-val tabular">${esc(cacheHitText)}</span></div>
        </div>
        ${runErrHTML}
        ${steerBarHTML}
      </div>
      ${driftBannerHTML}
      <div class="section-block">
        <div class="section-head">
          <span class="section-head-left"><span>Members</span></span>
          <span class="section-meta tabular">${rawMembers.length}</span>
        </div>
        ${membersGridHTML}
      </div>
      ${renderConsensusFindingsSection(digest, runActive)}
      ${renderCollapsibleDetailsSections(selectedRun, digest, openDetails)}`;

    if (steerSnap && steerSnap.runId === selectedRun.id) {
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
    const statusCls = isNonBlockingTerminal ? 'muted' : statusPillTone(status);
    card.hidden = false;
    if (card.classList && typeof card.classList.toggle === 'function') {
      card.classList.toggle('has-fail', isBlockingFailed);
    }

    const metaParts = [`${doneMembers}/${totalMembers} members`];
    if (digest) {
      let verText = `${verifiedCount} verified`;
      if (findings.length > 0) {
        verText = `${verifiedCount}/${findings.length} verified`;
        if (p0Count > 0 || p1Count > 0) {
          verText += ` (P0:${p0Count} P1:${p1Count})`;
        }
      }
      metaParts.push(verText);
    } else if (typeof run.verified_findings_count === 'number' && Number.isFinite(run.verified_findings_count)) {
      metaParts.push(`${run.verified_findings_count} verified`);
    }

    setHTML(card, `<div class="inline-flow-head">
      <span class="inline-flow-title">
        ${ico('grid', 14)}
        <span>${esc(run.title || run.id)}</span>
        <span class="status-pill ${statusCls}">${esc(status)}</span>
      </span>
      <div class="btn-row">
        <span class="meta-mono tabular">${esc(metaParts.join(' · '))}</span>
        <button type="button" class="btn ghost sm" data-action="open-swarm-view" data-swarm-id="${esc(run.id)}">${ico('external', 13)}<span>Open Swarm</span></button>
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
      toast('Enter steer guidance first', true);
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
        loadSwarms().catch((err) => toast((err && err.message) || 'Failed to load swarms', true));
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
          syncSwarmViewHash();
          renderSwarmView();
        }
        if (runId) {
          loadSwarmDetail(runId).catch((err) => toast((err && err.message) || 'Failed to load swarm detail', true));
        }
      },
      'swarm-refresh': () => {
        loadSwarms().catch((err) => toast((err && err.message) || 'Failed to refresh swarms', true));
      },
      'swarm-select-run': (target) => {
        const ds = (target && target.dataset) || {};
        const runId = String(ds.runId || ds.swarmId || '').trim();
        if (!runId) return;
        const s = getState();
        s.currentSwarmId = runId;
        s.currentSwarm = s.swarmsByID[runId] || null;
        syncSwarmViewHash();
        renderSwarmView();
        loadSwarmDetail(runId).catch((err) => toast((err && err.message) || 'Failed to load swarm detail', true));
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
          AceLab.selectSession(sid).catch((err) => toast((err && err.message) || 'Failed to open session', true));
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
    installInlineSwarmHooks
  });
})();
