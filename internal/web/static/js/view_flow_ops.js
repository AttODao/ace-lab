'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});
  const {
    state, el, esc, safeTone, monogramHTML, showToast, apiFetch,
    projectByID, formatTime
  } = AceLab;

  function ico(name, size) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size) : '';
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
    return `<button type="button" class="dag-node ${flowNodeClass(n)}${sel}" data-action="inspect-node" data-node-id="${esc(n.id)}" data-ctx="flow-node">
      <div class="node-top">${monogramHTML(mono, tone)}<span class="${st.cls}">${esc(st.text)}</span></div>
      <div class="node-title">${esc(n.title)}</div>
      <div class="node-sub">${esc(sub)}</div>
    </button>`;
  }

  function renderNodeInspector() {
    const panel = el('node-inspector');
    const resizer = el('inspector-resizer');
    if (!panel) return;
    const run = state.currentFlow;
    const n = (run && Array.isArray(run.nodes) && state.selectedNodeId)
      ? run.nodes.find((x) => x.id === state.selectedNodeId)
      : null;

    if (!n) {
      panel.hidden = true;
      panel.innerHTML = '';
      if (resizer) resizer.hidden = true;
      return;
    }

    panel.hidden = false;
    if (resizer) resizer.hidden = false;

    const logLines = [];
    logLines.push(`kind: ${n.kind} · wave: ${n.wave_index || 1} · lock: ${n.lock_class || 'light'}`);
    if (n.resolution_state && (isFlowNodeFailed(n) || n.status === 'skipped')) logLines.push(`resolution: ${n.resolution_state}`);
    if (n.error_summary) logLines.push(`[error] ${n.error_summary}`);
    else if (n.prompt_spec) logLines.push(n.prompt_spec);

    let controls = '';
    const hasChat = n.kind === 'agent' && Boolean(n.worker_session_id);
    const chatBtn = hasChat
      ? `<button type="button" class="btn primary sm" data-action="flow-open-session" data-sid="${esc(n.worker_session_id)}">${ico('chat', 13)}<span>Open Chat</span></button>`
      : '';

    if (n.status === 'done') {
      controls = chatBtn ? `<div class="btn-row">${chatBtn}</div>` : '';
    } else if (n.status === 'running' && n.kind === 'exec') {
      controls = `<div class="btn-row"><button type="button" class="btn soft-red sm" data-action="flow-node-op" data-op="cancel" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${ico('stop', 12)}<span>Cancel</span></button></div>`;
    } else if (n.status === 'running') {
      controls = `<input type="text" class="modal-input" id="node-steer-in" placeholder="Steer running node…" aria-label="Steer running node" />
        <div class="btn-row">
          <button type="button" class="btn soft-aqua sm" data-action="flow-node-op" data-op="steer" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${ico('zap', 13)}<span>Steer</span></button>
          ${chatBtn}
        </div>`;
    } else if (isFlowNodeFailed(n)) {
      const ackBtn = n.resolution_state === 'unresolved'
        ? `<button type="button" class="btn soft-ok sm" data-action="flow-node-ack" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${ico('check', 13)}<span>Ack</span></button>`
        : '';
      controls = `<div class="btn-row">
        <button type="button" class="btn soft-warn sm" data-action="flow-node-op" data-op="retry" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${ico('retry', 13)}<span>Retry</span></button>
        ${ackBtn}
        <button type="button" class="btn ghost sm" data-action="flow-node-op" data-op="skip" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">Skip</button>
      </div>${chatBtn ? `<div class="btn-row">${chatBtn}</div>` : ''}`;
    } else if (n.status === 'skipped' || n.status === 'canceled') {
      const ackBtn = n.status === 'skipped' && n.resolution_state === 'unresolved'
        ? `<button type="button" class="btn soft-ok sm" data-action="flow-node-ack" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${ico('check', 13)}<span>Ack</span></button>`
        : '';
      controls = (ackBtn || chatBtn) ? `<div class="btn-row">${ackBtn}${chatBtn}</div>` : '';
    } else {
      controls = `<div class="btn-row">
        <button type="button" class="btn ghost sm" data-action="flow-node-op" data-op="skip" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">Skip / Cancel</button>
      </div>`;
    }

    panel.innerHTML = `<div class="drawer-head">
        <div class="drawer-head-left"><span>NODE INSPECTOR</span><span class="inspector-st">${esc(String(n.status || '').toUpperCase())}</span></div>
        <button type="button" class="close-btn" data-action="close-inspector" aria-label="Close node inspector">${ico('close', 18)}</button>
      </div>
      <div class="inspector-title">${esc(n.title)}</div>
      <pre class="inspector-log">${esc(logLines.join('\n'))}</pre>
      ${controls}`;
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

  function renderFlowView() {
    const runLabel = el('flow-run-label');
    const meta = el('flow-run-meta');
    const doneRow = el('dag-done-row');
    const activeWaves = el('dag-active-waves');

    const run = state.currentFlow;
    if (runLabel) {
      if (!run) {
        runLabel.innerHTML = `<span>No flow runs</span>`;
      } else {
        const dotCls = run.status === 'running' ? 'purple pulse' : (run.status === 'failed' ? 'red' : (run.status === 'done' || run.status === 'completed' ? 'green' : 'muted'));
        runLabel.innerHTML = `<i class="sdot ${dotCls}"></i><span>${esc(run.title)}</span>`;
      }
    }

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
      host.innerHTML = `<div class="sb-empty">Loading ops status…</div>`;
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
          ? `<button type="button" class="btn ghost sm" data-action="flow-open-session" data-sid="${esc(iv.rolling_session_id)}">Open</button>`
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
        <button type="button" class="btn soft-warn sm" data-action="undo-fact" data-sha="${esc(f.sha)}" data-project-id="${esc(f.project_id)}">${ico('rewind', 13)}<span>Undo</span></button>
      </div>`).join('')
      : `<div class="sb-empty">No reversible .ace/facts.md commits in the 7-day window.</div>`;

    const engineRows = Object.keys(engines).sort().map((id) => {
      const e = engines[id] || {};
      const steer = e.supports_mid_turn_steer ? 'ON' : 'Queue';
      const fork = e.supports_session_fork ? 'ON' : 'OFF';
      const load = e.supports_session_load ? 'ON' : 'OFF';
      const hook = e.supports_pre_tool_use_hook ? 'ON' : 'OFF';
      return `<div class="list-row"><div class="row-main">
        <div class="row-title">${esc(id)} · ${esc(e.command || '')}</div>
        <div class="row-sub">steer:${steer} · fork:${fork} · load:${load} · PreToolUse:${hook}</div>
      </div></div>`;
    }).join('');

    const profRows = Object.keys(profiles).sort().map((id) => {
      const p = profiles[id] || {};
      const es = p.edit_strategy || {};
      const tp = p.tool_preset || {};
      const cp = p.context_policy || {};
      const ep = p.engine_passthrough || {};
      const wp = p.workflow_policy || {};
      return `<div class="list-row"><div class="row-main">
        <div class="row-title">${esc(id)}</div>
        <div class="row-sub">edit:${esc(es.mode || 'default')} (${es.max_single_edit_lines ?? 0}L) · tools:${esc(tp.preset || 'standard')} · handoff:${cp.handoff_threshold_pct ?? 0}% · prune:${cp.prune_after_turns ?? 0}T · trace:${esc(ep.reasoning_trace_mode || '')} · review:${esc(wp.review_strictness || '')}</div>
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
        <div class="sb-head"><span>INCIDENTS &amp; SCHEDULED JOBS</span><span class="tabular">${incidents.length} tracked</span></div>
        <div class="ops-group">${incHTML}</div>
      </div>
      <div>
        <div class="sb-head"><span>KNOWLEDGE HYGIENE · .ace/facts.md (7d Undo)</span><span class="tabular">${facts.length} reversible</span></div>
        <div class="ops-group">${factsHTML}</div>
      </div>
      <div>
        <div class="sb-head"><span>ACTIVE ENGINES &amp; MODEL PROFILES (Layer A / B)</span></div>
        <div class="ops-group">${engineRows || '<div class="sb-empty">No engines configured.</div>'}${profRows}${auditRows}</div>
      </div>
      <div>
        <div class="sb-head"><span>KNOWLEDGE FLAGS</span></div>
        <div class="ops-group"><div class="list-row"><div class="row-main">
          <div class="row-title">Stale terms &amp; grandfathered skills</div>
          <div class="row-sub">stale: ${esc(staleTerms || 'none')} · grandfathered: ${esc(grandfathered || 'none')}</div>
        </div></div></div>
      </div>`;
  }

  function dispatchFlowNodeOp(runID, nodeID, op) {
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
    if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
    apiFetch(`/api/v1/flows/${encodeURIComponent(runID)}/nodes/${encodeURIComponent(nodeID)}/steer`, {
      method: 'POST',
      json: payload
    }).then(() => {
      showToast(op === 'retry' ? 'Retry & downstream resume started' : `Node ${op} dispatched`);
      return AceLab.loadFlow(runID);
    }).catch((err) => showToast(err.message, true));
  }

  function dispatchFlowNodeAck(runID, nodeID) {
    if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
    apiFetch(`/api/v1/flows/${encodeURIComponent(runID)}/nodes/${encodeURIComponent(nodeID)}/ack`, {
      method: 'POST',
      json: {}
    }).then(() => {
      showToast('Node acknowledged');
      return AceLab.loadFlow(runID);
    }).catch((err) => showToast(err.message, true));
  }

  AceLab.registerView('flow', {
    render: renderFlowView,
    onActivate: () => {
      AceLab.refreshFlowList().catch((err) => showToast(err.message, true));
    }
  });

  AceLab.registerView('ops', {
    render: renderOpsView,
    onActivate: () => {
      AceLab.loadOps().catch((err) => showToast(err.message, true));
    }
  });

  AceLab.registerActions({
    'open-flow': (target) => {
      const rid = target.dataset.runId;
      if (rid) state.currentFlowId = rid;
      AceLab.switchView('flow');
      if (rid) AceLab.loadFlow(rid).catch((err) => showToast(err.message, true));
    },
    'flow-inline-retry': (target) => {
      dispatchFlowNodeOp(target.dataset.runId, target.dataset.nodeId, 'retry');
    },
    'flow-node-op': (target) => {
      dispatchFlowNodeOp(target.dataset.runId, target.dataset.nodeId, target.dataset.op);
    },
    'flow-inline-ack': (target) => {
      dispatchFlowNodeAck(target.dataset.runId, target.dataset.nodeId);
    },
    'flow-inline-cancel': (target) => {
      const rid = target.dataset.runId;
      if (!rid) return;
      apiFetch(`/api/v1/flows/${encodeURIComponent(rid)}/cancel`, {
        method: 'POST',
        json: {}
      }).then(() => {
        showToast('Flow cancelled');
        return AceLab.loadFlow(rid).then(() => AceLab.refreshFlowList());
      }).catch((err) => showToast(err.message, true));
    },
    'flow-node-ack': (target) => {
      dispatchFlowNodeAck(target.dataset.runId, target.dataset.nodeId);
    },
    'inspect-node': (target) => {
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      state.selectedNodeId = target.dataset.nodeId;
      renderFlowView();
    },
    'close-inspector': () => {
      state.selectedNodeId = null;
      renderFlowView();
    },
    'undo-fact': (target) => {
      const sha = target.dataset.sha;
      const projectID = target.dataset.projectId;
      apiFetch(`/api/v1/facts/${encodeURIComponent(sha)}/undo`, {
        method: 'POST',
        json: { project_id: projectID }
      }).then(() => {
        showToast('Reverted .ace/facts.md commit');
        return AceLab.loadOps();
      }).catch((err) => showToast(err.message, true));
    }
  });

  Object.assign(AceLab, {
    isFlowNodeFailed,
    flowNodeClass,
    flowNodeStatusLabel,
    buildFlowNodeHTML,
    renderNodeInspector,
    setupNowObserver,
    updateNowVisibilityFallback,
    renderFlowView,
    renderOpsView
  });
})();
