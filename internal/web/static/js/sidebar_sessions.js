'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});
  const {
    state, el, esc, safeTone, monogramHTML, showToast, apiFetch,
    touchMRU, orderedProjects, projectByID, activeSessionObj, lowestQuota, isPhoneViewport
  } = AceLab;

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
        state.currentFlow.nodes.some((n) => AceLab.isFlowNodeFailed(n) && n.resolution_state === 'unresolved')
      );
      const hasActive = (state.activeFlows || []).some((f) => f.status === 'queued' || f.status === 'running' || f.status === 'failed');
      flowDot.hidden = !hasFailed && !hasActive;
      flowDot.className = 'rail-dot ' + (hasFailed ? 'red' : 'purple');
    }
  }

  function startLazyDraft(projectID, silent) {
    AceLab.clearProbeTimer();
    AceLab.stopWaitingTimer();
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
    AceLab.renderChatView();
    if (typeof AceLab.resetFileViewerForSession === 'function') {
      AceLab.resetFileViewerForSession();
    }
    if (!silent) {
      if (isPhoneViewport()) AceLab.switchView('chat');
      const inp = el('chat-in');
      if (inp) inp.focus();
      showToast(projectID ? 'Draft scoped to project (lazy)' : 'Draft [GN] General created (lazy)');
    }
  }

  async function selectSession(sid) {
    if (!sid) return;
    AceLab.clearProbeTimer();
    AceLab.stopWaitingTimer();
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
    AceLab.renderChatView();
    if (typeof AceLab.resetFileViewerForSession === 'function') {
      AceLab.resetFileViewerForSession();
    }
    if (isPhoneViewport() && state.view === 'sessions') {
      AceLab.switchView('chat');
    }

    if (state.currentSession && state.currentSession.active_flow_run_id) {
      const fid = state.currentSession.active_flow_run_id;
      apiFetch(`/api/v1/flows/${encodeURIComponent(fid)}`).then((fdata) => {
        state.flowsByID[fdata.id] = fdata;
        if (seq === state.sessionLoadSeq) {
          AceLab.renderInlineFlowCard();
          renderTopStatus();
        }
      }).catch(() => {});
    }

    try {
      const ev = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}/evidence`);
      if (seq === state.sessionLoadSeq) {
        state.evidence = ev;
        AceLab.renderEvidenceCard();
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
      AceLab.closeModal();
      const imported = Array.isArray(res.imported_files) ? res.imported_files.length : 0;
      const skipped = Array.isArray(res.skipped_symlinks) ? res.skipped_symlinks.length : 0;
      if (isGeneral && nextPrimary) {
        touchMRU(nextPrimary);
        showToast(`Promoted to ${nextPrimary} (${imported} imported, ${skipped} symlinks skipped)`);
      } else {
        showToast('Project links updated');
      }
      await AceLab.loadBootstrap(true);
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
      await AceLab.loadBootstrap(true);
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
      AceLab.closeModal();
      showToast(`Stopped ${res.stopped_workers} worker(s)`);
      await AceLab.loadBootstrap(true);
    } catch (err) {
      state.stopAllToken = null;
      showToast(err.message, true);
    }
  }

  AceLab.registerView('sessions', { render: renderSidebar });

  AceLab.registerActions({
    'new-session': () => {
      AceLab.openModal('new-session').catch((err) => showToast(err.message, true));
    },
    'start-draft': (target) => {
      startLazyDraft(target.dataset.projectId || null, false);
      AceLab.closeModal();
    },
    'stop-session': () => {
      stopSession(state.currentSessionId);
    },
    'stop-specific': (target) => {
      stopSession(target.dataset.sid).then(() => AceLab.closeModal());
    },
    'stop-all': () => {
      handleStopAll();
    },
    'open-project-link': () => {
      AceLab.openModal('project-link').catch((err) => showToast(err.message, true));
    },
    'save-project-link': () => {
      saveProjectLink();
    },
    'open-rewind': () => {
      AceLab.openModal('rewind').catch((err) => showToast(err.message, true));
    },
    'do-rewind': (target) => {
      const turn = Number(target.dataset.turn || 0);
      const mode = target.dataset.mode || 'code_only';
      if (!state.currentSessionId) return;
      apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}/rewind`, {
        method: 'POST',
        json: { turn_seq: turn, mode }
      }).then((res) => {
        AceLab.closeModal();
        showToast(`Rewind (${mode}) completed`);
        if (res && res.user_prompt_raw && mode === 'both') {
          const inp = el('chat-in');
          if (inp) {
            inp.value = res.user_prompt_raw;
            AceLab.resizeTextarea();
            AceLab.renderComposerActions();
          }
        }
        const nextID = res && res.successor_session_id ? res.successor_session_id : state.currentSessionId;
        return AceLab.loadBootstrap(true).then(() => selectSession(nextID));
      }).catch((err) => showToast(err.message, true));
    },
    'run-handoff': () => {
      if (!state.currentSessionId) return;
      apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}/handoff`, { method: 'POST', json: {} })
        .then((res) => {
          AceLab.closeModal();
          showToast('Context handoff completed');
          return AceLab.loadBootstrap(true).then(() => selectSession(res.successor_session_id));
        })
        .catch((err) => showToast(err.message, true));
    },
    'delete-session': () => {
      if (!state.currentSessionId) return;
      apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}`, { method: 'DELETE' })
        .then(() => {
          AceLab.closeModal();
          showToast('Session deleted');
          state.currentSessionId = null;
          state.currentSession = null;
          return AceLab.loadBootstrap(false);
        })
        .catch((err) => showToast(err.message, true));
    },
    'flow-open-session': (target) => {
      AceLab.closeModal();
      AceLab.switchView('chat');
      selectSession(target.dataset.sid).catch((err) => showToast(err.message, true));
    },
    'palette-select-session': (target) => {
      AceLab.closeModal();
      AceLab.switchView('chat');
      selectSession(target.dataset.sid).catch((err) => showToast(err.message, true));
    }
  });

  Object.assign(AceLab, {
    sessionSubText,
    sessionSubDot,
    renderProjectFilterOptions,
    buildSessionRowHTML,
    renderSidebarSectionsHTML,
    renderSidebar,
    renderTopStatus,
    startLazyDraft,
    selectSession,
    runSessionSearch,
    saveProjectLink,
    stopSession,
    handleStopAll
  });
})();
