'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});
  const {
    state, el, esc, monogramHTML, showToast, apiFetch, orderedProjects, allSessionsFlat,
    activeSessionObj, isSessionBusy, activeMode, activeUnattended, activeModelID,
    activeEngineID, activeHeaderProject, availableModelChoices, lowestQuota
  } = AceLab;

  function closeModal() {
    if (state.authRequired && state.modalKind === 'auth') return;
    state.modalLoadSeq++;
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

  AceLab.registerModal('models', {
    render: async () => {
      if (!state.opsData) {
        try {
          await AceLab.loadOps();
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
      return `<div class="modal-title" id="modal-title-heading"><span>Model &amp; Profile Switcher</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>${body}`;
    }
  });

  AceLab.registerModal('workers', {
    render: () => {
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
      return `<div class="modal-title" id="modal-title-heading"><span>Active Workers &amp; Quota</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
        <div class="probe-preview">
          <span>Workers <strong>${ws.warm || 0}/${ws.max_warm || 0}</strong></span>
          <span>Quota ${qPct}% <span class="quota-mini"><span class="quota-fill ${qFillCls}" style="width:${qPct}%"></span><span class="quota-5pct"></span></span></span>
          <span>Leases: ${(state.offloadLeases || []).length}</span>
        </div>
        ${rows}
        ${stopAllBtn}`;
    }
  });

  AceLab.registerModal('session-menu', {
    render: () => {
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
      const flowAction = `<div class="list-row"><div class="row-main"><div class="row-title">⎇ Launch Flow DAG</div><div class="row-sub">Run implementation &amp; verification waves linked to this session</div></div><button type="button" class="btn soft-aqua" data-action="open-flow-create">Create</button></div>`;
      const deleteAction = sess
        ? `<div class="list-row"><div class="row-main"><div class="row-title">Delete session</div><div class="row-sub">Stops workers and deletes session history</div></div><button type="button" class="btn soft-red" data-action="delete-session">Delete</button></div>`
        : '';
      return `<div class="modal-title" id="modal-title-heading"><span>Session Menu (${esc(proj.monogram)} ${esc(proj.display_name)})</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
        <div class="list-row"><div class="row-main"><div class="row-title">🌙 Unattended mode</div><div class="row-sub">${unatt ? 'ON (logging reversible decisions)' : 'OFF (standard interactive mode)'}</div></div><button type="button" class="btn ${unatt ? 'soft-purple' : ''}" data-action="toggle-unattended">${unatt ? 'Turn OFF' : 'Turn ON'}</button></div>
        ${flowAction}${projAction}${rewindAction}${handoffAction}${deleteAction}`;
    }
  });

  AceLab.registerModal('project-link', {
    render: () => {
      const sess = activeSessionObj();
      if (!sess) {
        return `<div class="modal-title" id="modal-title-heading"><span>Project Settings</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div><div class="sb-empty">Send a message first to materialize this draft session.</div>`;
      }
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
      return `<div class="modal-title" id="modal-title-heading"><span>${isGeneral ? 'Promote [GN] General / Link Projects' : 'Project &amp; Linked Repos'}</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
        ${primarySelect}
        <div class="row-sub">Worktree: <code>${esc(sess.worktree_path || '')}</code></div>
        <div class="sb-head"><span>LINKED PROJECTS (Read-Only cross-repo)</span></div>
        <div>${linkChecks || '<div class="sb-empty">No other projects configured.</div>'}</div>
        <div class="btn-row modal-foot"><button type="button" class="btn primary" data-action="save-project-link">${isGeneral ? 'Apply / Promote' : 'Save links'}</button></div>`;
    }
  });

  AceLab.registerModal('rewind', {
    render: async () => {
      const sess = activeSessionObj();
      const latestCP = (state.checkpoints || [])[0];
      if (!sess || !latestCP) {
        return `<div class="modal-title" id="modal-title-heading"><span>↺ Rewind</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div><div class="sb-empty">No checkpoints recorded for this session.</div>`;
      }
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
      return `<div class="modal-title" id="modal-title-heading"><span>↺ Rewind Checkpoint (Turn #${latestCP.turn_seq})</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
        <div class="row-sub">Restore Both stops the active worker and replays pruned turns into a fresh session.</div>
        <div class="modal-warn-box">Skipped paths (not restored): ${esc(skippedText)}</div>
        <div class="btn-row">
          <button type="button" class="btn soft-ok" data-action="do-rewind" data-mode="code_only" data-turn="${latestCP.turn_seq}">Code Only</button>
          <button type="button" class="btn soft-aqua" data-action="do-rewind" data-mode="both" data-turn="${latestCP.turn_seq}">Restore Both</button>
          <button type="button" class="btn" data-action="do-rewind" data-mode="context_only" data-turn="${latestCP.turn_seq}">Context Only</button>
        </div>`;
    }
  });

  AceLab.registerModal('compose-menu', {
    render: () => {
      const mode = activeMode();
      const unatt = activeUnattended();
      const sess = activeSessionObj();
      const queueRow = isSessionBusy(sess)
        ? `<div class="list-row"><div class="row-main"><div class="row-title">+ Queue (Next turn)</div><div class="row-sub">Append current input without interrupting</div></div><button type="button" class="btn soft-aqua" data-action="compose-queue">+ Queue</button></div>`
        : '';
      return `<div class="modal-title" id="modal-title-heading"><span>Composer Options</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
        <div class="list-row"><div class="row-main"><div class="row-title">📎 Attach file / screenshot</div><div class="row-sub">Uploads to content-addressed blob storage</div></div><button type="button" class="btn" data-action="trigger-attach">Attach</button></div>
        <div class="list-row"><div class="row-main"><div class="row-title">Mode (KV preserved)</div><div class="row-sub">Current: ${mode === 'ask_plan' ? 'Ask (read-only)' : 'Act (editable)'}</div></div><div class="btn-row"><button type="button" class="btn ${mode === 'ask_plan' ? 'soft-aqua' : ''}" data-action="set-mode" data-mode="ask_plan">Ask</button><button type="button" class="btn ${mode === 'act' ? 'soft-ok' : ''}" data-action="set-mode" data-mode="act">Act</button></div></div>
        <div class="list-row"><div class="row-main"><div class="row-title">◈ Model profile</div><div class="row-sub">${esc(activeModelID())}</div></div><button type="button" class="btn" data-action="open-models">Switch ▾</button></div>
        <div class="list-row"><div class="row-main"><div class="row-title">⎇ Launch Flow DAG</div><div class="row-sub">Orchestrate implementation (agent) + verification (exec) waves</div></div><button type="button" class="btn soft-aqua" data-action="open-flow-create">Create</button></div>
        <div class="list-row"><div class="row-main"><div class="row-title">🌙 Unattended mode</div><div class="row-sub">${unatt ? 'ON' : 'OFF'}</div></div><button type="button" class="btn ${unatt ? 'soft-purple' : ''}" data-action="toggle-unattended">${unatt ? 'Turn OFF' : 'Turn ON'}</button></div>
        ${queueRow}`;
    }
  });

  AceLab.registerModal('new-session', {
    render: () => {
      const projects = orderedProjects();
      const projRows = projects.map((p) => `<div class="list-row">
        <div class="row-main"><div class="row-title">${monogramHTML(p.monogram, p.accent_token)}<span>${esc(p.display_name)}</span></div><div class="row-sub">Lazy project-scoped draft (worktree allocated on first message)</div></div>
        <button type="button" class="btn soft-aqua" data-action="start-draft" data-project-id="${esc(p.id)}">Start</button>
      </div>`).join('');
      return `<div class="modal-title" id="modal-title-heading"><span>+ New Session (Lazy)</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
        <div class="list-row">
          <div class="row-main"><div class="row-title">${monogramHTML('GN', 'neutral')}<span>General (Projectless)</span></div><div class="row-sub">Isolated scratch workspace; promote to any project later</div></div>
          <button type="button" class="btn primary" data-action="start-draft" data-project-id="">Start</button>
        </div>
        ${projRows}`;
    }
  });

  AceLab.registerModal('lightbox', {
    wide: true,
    render: () => AceLab.renderLightboxModalHTML()
  });

  AceLab.registerModal('auth', {
    render: () => `<div class="modal-title" id="modal-title-heading"><span>Sign In Required</span></div>
      <div class="row-sub">Enter the ace-lab access token to start an authenticated browser session.</div>
      <input type="password" class="search-in" id="auth-token-in" placeholder="Access token..." aria-label="Access token" autocomplete="current-password" />
      <div class="row-sub" id="auth-error" role="alert"></div>
      <div class="btn-row modal-foot"><button type="button" class="btn primary" id="auth-submit-btn" data-action="submit-auth-token">Sign in</button></div>`,
    onOpen: (box) => {
      const inp = box.querySelector('#auth-token-in');
      if (inp && typeof inp.focus === 'function') {
        inp.focus();
      }
    }
  });

  AceLab.registerModal('palette', {
    render: () => {
      const sessions = allSessionsFlat().slice(0, 8);
      const sessHTML = sessions.map((s) => `<div class="list-row modal-clickable" tabindex="0" role="button" data-action="palette-select-session" data-sid="${esc(s.id)}">
        <div class="row-title">${monogramHTML(s.monogram, s.accent_token)}<span>${esc(s.title)}</span></div>
      </div>`).join('');
      return `<div class="modal-title" id="modal-title-heading"><span>Quick Palette (Ctrl+K)</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
        <input type="search" class="search-in" id="palette-search" placeholder="Filter sessions or commands..." aria-label="Filter quick palette" autocomplete="off" />
        <label class="modal-check-row"><input type="checkbox" id="palette-archive-cb"${state.includeArchive ? ' checked' : ''} /><span>Include archive in searches</span></label>
        <div class="list-row modal-clickable" tabindex="0" role="button" data-action="palette-cmd" data-cmd="new"><div class="row-title">+ New Session</div></div>
        <div class="list-row modal-clickable" tabindex="0" role="button" data-action="palette-cmd" data-cmd="files"><div class="row-title">Browse Workspace Files</div></div>
        <div class="list-row modal-clickable" tabindex="0" role="button" data-action="palette-cmd" data-cmd="new-flow"><div class="row-title">⎇ Create &amp; Run Flow DAG</div></div>
        <div class="list-row modal-clickable" tabindex="0" role="button" data-action="palette-cmd" data-cmd="flow"><div class="row-title">⎇ Open Flow DAG</div></div>
        <div class="list-row modal-clickable" tabindex="0" role="button" data-action="palette-cmd" data-cmd="ops"><div class="row-title">⏱ Open Ops &amp; Models</div></div>
        <div class="list-row modal-clickable" tabindex="0" role="button" data-action="palette-cmd" data-cmd="models"><div class="row-title">◈ Switch Model Profile</div></div>
        <div class="list-row modal-clickable" tabindex="0" role="button" data-action="palette-cmd" data-cmd="workers"><div class="row-title">■ Manage Active Workers</div></div>
        <div id="palette-sessions">${sessHTML}</div>`;
    },
    onOpen: (box) => {
      if (state.includeArchive) {
        refreshPaletteSessions().catch((err) => showToast(err.message, true));
      }
      const firstFocus = box.querySelector('#palette-search, input, select, button');
      if (firstFocus && typeof firstFocus.focus === 'function') {
        firstFocus.focus();
      }
    }
  });

  AceLab.registerModal('flow-create', {
    wide: true,
    render: () => {
      const sess = activeSessionObj();
      const projects = orderedProjects();
      const curProjID = (sess && sess.primary_project_id) || (state.draft && state.draft.primary_project_id) || '';
      const chatInp = el('chat-in');
      const draftPrompt = chatInp ? chatInp.value.trim() : '';
      const defaultTitle = draftPrompt ? draftPrompt.slice(0, 60) : (sess ? `Flow: ${sess.title}` : 'Implementation Flow');
      const projOptions = `<option value="">None (scratch / multi-repo)</option>` + projects.map((p) =>
        `<option value="${esc(p.id)}"${p.id === curProjID ? ' selected' : ''}>[${esc(p.monogram)}] ${esc(p.display_name)}</option>`
      ).join('');
      const originNote = sess
        ? `<div class="row-sub">Linked to current chat session (<code>${esc(sess.id)}</code>) — progress appears inline in Chat.</div>`
        : `<div class="row-sub">Standalone Flow run (viewable in the Flow DAG tab).</div>`;
      return `<div class="modal-title" id="modal-title-heading"><span>⎇ Create &amp; Run Flow DAG</span><button type="button" class="btn" data-action="close-modal" aria-label="Close modal">✕</button></div>
        ${originNote}
        <label class="row-sub" for="flow-create-title">Flow Title</label>
        <input type="text" class="search-in" id="flow-create-title" value="${esc(defaultTitle)}" placeholder="Short flow title..." />
        <label class="row-sub" for="flow-create-project">Target Project</label>
        <select class="proj-select" id="flow-create-project">${projOptions}</select>
        <label class="row-sub" for="flow-create-prompt">Wave 1 · Implementation Node (agent)</label>
        <textarea class="search-in modal-textarea" id="flow-create-prompt" rows="4" placeholder="Describe implementation task for the isolated worktree agent node...">${esc(draftPrompt)}</textarea>
        <label class="row-sub" for="flow-create-verify">Wave 2 · Verification Gate Command (0-ACP exec, optional)</label>
        <input type="text" class="search-in" id="flow-create-verify" placeholder="e.g. go test -race ./..." />
        <div class="btn-row">
          <select class="proj-select" id="flow-create-lock" aria-label="Exec lock class">
            <option value="light" selected>lock: light</option>
            <option value="heavy">lock: heavy</option>
          </select>
          <select class="proj-select" id="flow-create-backend" aria-label="Exec backend">
            <option value="default" selected>backend: default</option>
            <option value="local">backend: local</option>
            <option value="offload">backend: offload</option>
          </select>
        </div>
        <details class="modal-details">
          <summary class="row-sub">Advanced: Custom Multi-Wave DAG JSON (overrides fields above when non-empty)</summary>
          <textarea class="search-in modal-textarea" id="flow-create-json" rows="5" placeholder='{"title":"...","nodes":[{"id":"impl","kind":"agent","title":"Implement","prompt_spec":"..."}],"start":true}'></textarea>
        </details>
        <div class="row-sub" id="flow-create-error" role="alert"></div>
        <div class="btn-row modal-foot">
          <button type="button" class="btn" data-action="close-modal">Cancel</button>
          <button type="button" class="btn primary" id="flow-create-submit" data-action="submit-flow-create">⎇ Run Flow</button>
        </div>`;
    },
    onOpen: (box) => {
      const target = box.querySelector('#flow-create-prompt, #flow-create-title');
      if (target && typeof target.focus === 'function') {
        target.focus();
      }
    }
  });

  async function openModal(kind) {
    const seq = ++state.modalLoadSeq;
    state.modalKind = kind;
    state.stopAllToken = null;
    const box = el('modal-box');
    const backdrop = el('modal-backdrop');
    if (!box || !backdrop) return;
    const spec = AceLab.modals[kind] || AceLab.modals.palette;
    if (!spec) return;
    const html = await spec.render();
    if (seq !== state.modalLoadSeq || state.modalKind !== kind) return;
    box.classList.toggle('wide', Boolean(spec.wide));
    box.innerHTML = html;
    backdrop.classList.add('open');
    if (typeof spec.onOpen === 'function') {
      spec.onOpen(box);
    }
  }

  AceLab.registerActions({
    'close-modal': () => {
      closeModal();
    },
    'submit-auth-token': () => {
      const inp = el('auth-token-in');
      const errNode = el('auth-error');
      const token = inp ? inp.value.trim() : '';
      if (!token) {
        if (errNode) errNode.textContent = 'Access token is required.';
        return;
      }
      if (errNode) errNode.textContent = '';
      apiFetch('/api/v1/auth/session', {
        method: 'POST',
        json: { token }
      }).then(async () => {
        state.authRequired = false;
        closeModal();
        await AceLab.loadBootstrap(false);
        AceLab.loadOps().catch(() => {});
        AceLab.connectWS();
      }).catch((err) => {
        if (errNode) errNode.textContent = err.message || 'Authentication failed';
        showToast(err.message || 'Authentication failed', true);
      });
    },
    'open-flow-create': () => {
      openModal('flow-create').catch((err) => showToast(err.message, true));
    },
    'submit-flow-create': () => {
      const errNode = el('flow-create-error');
      if (errNode) errNode.textContent = '';
      const rawJSONEl = el('flow-create-json');
      const rawJSON = rawJSONEl ? rawJSONEl.value.trim() : '';
      const sess = activeSessionObj();
      let payload = null;
      if (rawJSON) {
        try {
          payload = JSON.parse(rawJSON);
        } catch (err) {
          if (errNode) errNode.textContent = `Invalid JSON: ${err.message}`;
          return;
        }
        if (payload && typeof payload === 'object') {
          if (payload.start === undefined) payload.start = true;
          if (!payload.origin_session_id && sess && sess.id) payload.origin_session_id = sess.id;
        }
      } else {
        const titleEl = el('flow-create-title');
        const projEl = el('flow-create-project');
        const promptEl = el('flow-create-prompt');
        const verifyEl = el('flow-create-verify');
        const lockEl = el('flow-create-lock');
        const backendEl = el('flow-create-backend');
        const title = titleEl ? titleEl.value.trim() : '';
        const projectID = projEl ? projEl.value.trim() : '';
        const promptSpec = promptEl ? promptEl.value.trim() : '';
        const verifyCmd = verifyEl ? verifyEl.value.trim() : '';
        if (!title || !promptSpec) {
          if (errNode) errNode.textContent = 'Title and implementation prompt are required.';
          return;
        }
        const nodes = [{
          id: 'impl',
          kind: 'agent',
          project_id: projectID,
          title: 'Implement',
          prompt_spec: promptSpec
        }];
        if (verifyCmd) {
          nodes.push({
            id: 'verify',
            kind: 'exec',
            project_id: projectID,
            lock_class: (lockEl && lockEl.value) || 'light',
            backend: (backendEl && backendEl.value) || 'default',
            title: 'Verify',
            prompt_spec: verifyCmd,
            depends_on: ['impl']
          });
        }
        payload = {
          title,
          primary_project_id: projectID || null,
          origin_session_id: sess && sess.id ? sess.id : null,
          nodes,
          start: true
        };
      }
      apiFetch('/api/v1/flows', { method: 'POST', json: payload }).then(async (created) => {
        closeModal();
        const chatInp = el('chat-in');
        if (chatInp && !rawJSON && chatInp.value.trim()) {
          chatInp.value = '';
        }
        if (created && created.id) {
          state.flowsByID[created.id] = created;
          state.currentFlowId = created.id;
        }
        showToast('Flow DAG started');
        await AceLab.loadBootstrap(true);
        if (sess && sess.id && state.view === 'chat') {
          await AceLab.selectSession(sess.id);
        } else if (created && created.id) {
          AceLab.switchView('flow');
          await AceLab.loadFlow(created.id);
        }
      }).catch((err) => {
        if (errNode) errNode.textContent = err.message || 'Failed to start flow';
        showToast(err.message || 'Failed to start flow', true);
      });
    },
    'palette-cmd': (target) => {
      const cmd = target.dataset.cmd;
      if (cmd === 'new') openModal('new-session').catch((err) => showToast(err.message, true));
      else if (cmd === 'files') { closeModal(); AceLab.switchView('chat'); if (typeof AceLab.browseSessionDir === 'function') AceLab.browseSessionDir('', state.fileRootId); }
      else if (cmd === 'new-flow') openModal('flow-create').catch((err) => showToast(err.message, true));
      else if (cmd === 'flow') { closeModal(); AceLab.switchView('flow'); }
      else if (cmd === 'ops') { closeModal(); AceLab.switchView('ops'); }
      else if (cmd === 'models') openModal('models').catch((err) => showToast(err.message, true));
      else if (cmd === 'workers') openModal('workers').catch((err) => showToast(err.message, true));
    }
  });

  Object.assign(AceLab, {
    closeModal,
    renderPaletteSessionsList,
    refreshPaletteSessions,
    openModal
  });
})();
