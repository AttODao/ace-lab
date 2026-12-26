'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});
  const {
    state, el, esc, safeTone, monogramHTML, showToast, apiFetch, orderedProjects, projectByID,
    visibleSessionsFlat, isSessionVisibleInList, activeSessionObj, deriveDraftTitle
  } = AceLab;

  function ico(name, size) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size) : '';
  }

  function modalCloseBtnHTML() {
    return `<button type="button" class="close-btn" data-action="close-modal" aria-label="Close modal">${ico('close', 18)}</button>`;
  }

  function closeModal() {
    if (state.authRequired && state.modalKind === 'auth') return;
    state.modalLoadSeq++;
    state.modalKind = null;
    state.modalExtra = null;
    state.stopAllToken = null;
    state.paletteLoadSeq++;
    const backdrop = el('modal-backdrop');
    if (backdrop) backdrop.classList.remove('open', 'top-aligned');
    const prev = state.modalPrevFocus;
    state.modalPrevFocus = null;
    if (prev && typeof prev.focus === 'function') {
      try { prev.focus(); } catch (err) { /* ignore detached focus */ }
    }
  }

  function buildPaletteDraftsHTML(query) {
    const q = String(query || '').trim().toLowerCase();
    const drafts = (Array.isArray(state.newDrafts) ? state.newDrafts : []).filter((d) => {
      if (!d || !d.id) return false;
      if (!q) return true;
      return `${d.title || ''} ${d.text || ''}`.toLowerCase().includes(q);
    }).slice(0, 5);
    return drafts.map((d) => {
      const p = d.primary_project_id ? projectByID(d.primary_project_id) : null;
      const mono = p ? p.monogram : 'GN';
      const tone = p ? safeTone(p.accent_token) : 'neutral';
      const title = d.title || deriveDraftTitle(d);
      return `<button type="button" class="menu-item" data-action="resume-draft" data-draft-id="${esc(d.id)}">
        <span class="menu-item-left">${monogramHTML(mono, tone)}<span>Draft: ${esc(title)}</span></span>
        <span class="menu-item-meta">draft</span>
      </button>`;
    }).join('');
  }

  function renderPaletteSessionsList(sessions, query) {
    const host = el('palette-sessions');
    if (!host) return;
    const draftHTML = buildPaletteDraftsHTML(query);
    const list = Array.isArray(sessions) ? sessions.slice(0, 8) : [];
    const sessHTML = list.map((s) => `<button type="button" class="menu-item" data-action="palette-select-session" data-sid="${esc(s.id)}">
        <span class="menu-item-left">${monogramHTML(s.monogram, s.accent_token)}<span>${esc(s.title)}</span></span>
        ${s.archived ? '<span class="menu-item-meta">archived</span>' : ''}
      </button>`).join('');
    host.innerHTML = (draftHTML || sessHTML)
      ? `${draftHTML}${sessHTML}`
      : `<div class="sb-empty">No matching sessions.</div>`;
  }

  async function refreshPaletteSessions() {
    if (state.modalKind !== 'palette') return;
    const inp = el('palette-search');
    const q = inp ? inp.value.trim() : '';
    const seq = ++state.paletteLoadSeq;
    if (!q && !state.includeArchive) {
      renderPaletteSessionsList(visibleSessionsFlat(), '');
      return;
    }
    const params = new URLSearchParams();
    params.set('project', 'ALL');
    if (q) params.set('q', q);
    if (state.includeArchive) params.set('include_archive', 'true');
    if (state.hideFlowSessions) params.set('exclude_flow', 'true');
    const data = await apiFetch(`/api/v1/sessions?${params.toString()}`);
    if (seq !== state.paletteLoadSeq || state.modalKind !== 'palette') return;
    const raw = data && Array.isArray(data.sessions) ? data.sessions : [];
    renderPaletteSessionsList(raw.filter(isSessionVisibleInList), q);
  }

  /* Strictly 6 Centered Modals: lightbox, palette, rewind, flow-create, file-preview, auth */
  AceLab.registerModal('rewind', {
    render: async (extra) => {
      const sess = activeSessionObj();
      const cps = Array.isArray(state.checkpoints) ? state.checkpoints : [];
      if (!sess || !cps.length) {
        return `<div class="modal-title" id="modal-title-heading"><span>Rewind Checkpoint</span>${modalCloseBtnHTML()}</div><div class="sb-empty">No checkpoints recorded for this session.</div>`;
      }
      const reqTurn = extra && Number(extra.turnSeq) > 0 ? Number(extra.turnSeq) : 0;
      const targetCP = (reqTurn > 0 ? cps.find((c) => c.turn_seq === reqTurn) : null) || cps[0];
      const turnSeq = reqTurn > 0 ? reqTurn : targetCP.turn_seq;

      let skipped = targetCP && Array.isArray(targetCP.skipped_paths) ? targetCP.skipped_paths : [];
      try {
        const prev = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sess.id)}/rewind`, {
          method: 'POST',
          json: { turn_seq: turnSeq, mode: 'preview' }
        });
        if (prev && Array.isArray(prev.skipped_paths)) skipped = prev.skipped_paths;
      } catch (err) {
        showToast(err.message, true);
      }
      const skippedText = skipped.length ? skipped.join(', ') : 'none';
      const turnOpts = cps.length > 1
        ? `<label class="row-sub" for="rewind-turn-select">Target checkpoint turn</label>
           <select class="proj-select" id="rewind-turn-select">${cps.map((c) => `<option value="${c.turn_seq}"${c.turn_seq === turnSeq ? ' selected' : ''}>Turn #${c.turn_seq}</option>`).join('')}</select>`
        : '';
      return `<div class="modal-title" id="modal-title-heading"><span>Rewind Checkpoint (Turn #${turnSeq})</span>${modalCloseBtnHTML()}</div>
        ${turnOpts}
        <div class="row-sub">Restore Both stops the active worker and replays pruned turns into a fresh session.</div>
        <div class="modal-warn-box">Skipped paths (not restored): ${esc(skippedText)}</div>
        <div class="btn-row">
          <button type="button" class="btn soft-ok" data-action="do-rewind" data-mode="code_only" data-turn="${turnSeq}">Code Only</button>
          <button type="button" class="btn soft-aqua" data-action="do-rewind" data-mode="both" data-turn="${turnSeq}">Restore Both</button>
          <button type="button" class="btn" data-action="do-rewind" data-mode="context_only" data-turn="${turnSeq}">Context Only</button>
        </div>`;
    }
  });

  AceLab.registerModal('lightbox', {
    wide: true,
    render: () => AceLab.renderLightboxModalHTML()
  });

  AceLab.registerModal('auth', {
    render: () => `<div class="modal-title" id="modal-title-heading"><span>Sign In Required</span></div>
      <div class="row-sub">Enter the ace-lab access token to start an authenticated browser session.</div>
      <input type="password" class="modal-input" id="auth-token-in" placeholder="Access token…" aria-label="Access token" autocomplete="current-password" />
      <div class="row-sub modal-error" id="auth-error" role="alert"></div>
      <div class="btn-row modal-foot"><button type="button" class="btn primary" id="auth-submit-btn" data-action="submit-auth-token">Sign in</button></div>`,
    onOpen: (box) => {
      const inp = typeof box.querySelector === 'function' ? box.querySelector('#auth-token-in') : null;
      if (inp && typeof inp.focus === 'function') {
        inp.focus();
      }
    }
  });

  AceLab.registerModal('palette', {
    topAligned: true,
    render: () => {
      const tr = (k) => (typeof AceLab.t === 'function' ? AceLab.t(k) : k);
      const draftsHTML = buildPaletteDraftsHTML('');
      const sessions = visibleSessionsFlat().slice(0, 8);
      const sessHTML = sessions.map((s) => `<button type="button" class="menu-item" data-action="palette-select-session" data-sid="${esc(s.id)}">
        <span class="menu-item-left">${monogramHTML(s.monogram, s.accent_token)}<span>${esc(s.title)}</span></span>
      </button>`).join('');
      return `<div class="modal-title" id="modal-title-heading"><span>Quick Palette (Ctrl+K)</span>${modalCloseBtnHTML()}</div>
        <div class="search-field">
          ${ico('search', 14)}
          <input type="search" class="search-in" id="palette-search" placeholder="Filter sessions or commands…" aria-label="Filter quick palette" autocomplete="off" />
        </div>
        <label class="modal-check-row"><input type="checkbox" id="palette-archive-cb"${state.includeArchive ? ' checked' : ''} /><span>Include archive in searches</span></label>
        <label class="modal-check-row"><input type="checkbox" id="palette-hide-flow-cb"${state.hideFlowSessions ? ' checked' : ''} /><span>Hide flow worker sessions</span></label>
        <div class="menu-section-label">COMMANDS</div>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="new"><span class="menu-item-left">${ico('plus', 15)}<span>New Session</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="files"><span class="menu-item-left">${ico('folder', 15)}<span>Browse Workspace Files</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="new-flow"><span class="menu-item-left">${ico('flow', 15)}<span>Create &amp; Run Flow DAG</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="flow"><span class="menu-item-left">${ico('flow', 15)}<span>Open Flow DAG</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="ops"><span class="menu-item-left">${ico('ops', 15)}<span>${esc(tr('palette.open_ops'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="settings"><span class="menu-item-left">${ico('settings', 15)}<span>${esc(tr('palette.open_settings'))}</span></span><span class="menu-item-meta">Ctrl+,</span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="settings-models"><span class="menu-item-left">${ico('cpu', 15)}<span>${esc(tr('palette.settings_models'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="settings-appearance"><span class="menu-item-left">${ico('palette', 15)}<span>${esc(tr('palette.settings_appearance'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="settings-behavior"><span class="menu-item-left">${ico('sliders', 15)}<span>${esc(tr('palette.settings_behavior'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="models"><span class="menu-item-left">${ico('sparkles', 15)}<span>Switch Model Profile</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="workers"><span class="menu-item-left">${ico('stop', 13)}<span>Manage Active Workers</span></span></button>
        <div class="menu-sep"></div>
        <div class="menu-section-label">DRAFTS &amp; SESSIONS</div>
        <div id="palette-sessions">${draftsHTML}${sessHTML}</div>`;
    },
    onOpen: (box) => {
      if (state.includeArchive) {
        refreshPaletteSessions().catch((err) => showToast(err.message, true));
      }
      const firstFocus = typeof box.querySelector === 'function' ? box.querySelector('#palette-search, input, select, button') : null;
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
      return `<div class="modal-title" id="modal-title-heading"><span>Create &amp; Run Flow DAG</span>${modalCloseBtnHTML()}</div>
        ${originNote}
        <label class="row-sub" for="flow-create-title">Flow Title</label>
        <input type="text" class="modal-input" id="flow-create-title" value="${esc(defaultTitle)}" placeholder="Short flow title…" />
        <label class="row-sub" for="flow-create-project">Target Project</label>
        <select class="proj-select" id="flow-create-project">${projOptions}</select>
        <label class="row-sub" for="flow-create-prompt">Wave 1 · Implementation Node (agent)</label>
        <textarea class="modal-input modal-textarea" id="flow-create-prompt" rows="4" placeholder="Describe implementation task for the isolated worktree agent node…">${esc(draftPrompt)}</textarea>
        <label class="row-sub" for="flow-create-verify">Wave 2 · Verification Gate Command (0-ACP exec, optional)</label>
        <input type="text" class="modal-input" id="flow-create-verify" placeholder="e.g. go test -race ./..." />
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
          <textarea class="modal-input modal-textarea" id="flow-create-json" rows="5" placeholder='{"title":"...","nodes":[{"id":"impl","kind":"agent","title":"Implement","prompt_spec":"..."}],"start":true}'></textarea>
        </details>
        <div class="row-sub modal-error" id="flow-create-error" role="alert"></div>
        <div class="btn-row modal-foot">
          <button type="button" class="btn ghost" data-action="close-modal">Cancel</button>
          <button type="button" class="btn primary" id="flow-create-submit" data-action="submit-flow-create">${ico('flow', 14)}<span>Run Flow</span></button>
        </div>`;
    },
    onOpen: (box) => {
      const target = typeof box.querySelector === 'function' ? box.querySelector('#flow-create-prompt, #flow-create-title') : null;
      if (target && typeof target.focus === 'function') {
        target.focus();
      }
    }
  });

  async function openModal(kind, extra) {
    if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
    const seq = ++state.modalLoadSeq;
    if (!state.modalKind && document.activeElement) {
      state.modalPrevFocus = document.activeElement;
    }
    state.modalKind = kind;
    state.modalExtra = extra || null;
    state.stopAllToken = null;
    const box = el('modal-box');
    const backdrop = el('modal-backdrop');
    if (!box || !backdrop) return;
    const spec = AceLab.modals[kind] || AceLab.modals.palette;
    if (!spec) return;
    const html = await spec.render(extra || {});
    if (seq !== state.modalLoadSeq || state.modalKind !== kind) return;
    box.classList.toggle('wide', Boolean(spec.wide));
    backdrop.classList.toggle('top-aligned', Boolean(spec.topAligned));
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
        const suffix = `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 6)}`;
        const implID = `impl-${suffix}`;
        const verifyID = `verify-${suffix}`;
        const nodes = [{
          id: implID,
          kind: 'agent',
          project_id: projectID,
          title: 'Implement',
          prompt_spec: promptSpec
        }];
        if (verifyCmd) {
          nodes.push({
            id: verifyID,
            kind: 'exec',
            project_id: projectID,
            lock_class: (lockEl && lockEl.value) || 'light',
            backend: (backendEl && backendEl.value) || 'default',
            title: 'Verify',
            prompt_spec: verifyCmd,
            depends_on: [implID]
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
          AceLab.syncActiveComposerToState();
        }
        if (created && created.id) {
          state.flowsByID[created.id] = created;
          state.currentFlowId = created.id;
          state.focusedRunId = created.id;
        }
        showToast('Flow DAG started');
        await AceLab.loadBootstrap(true);
        if (sess && sess.id && state.view === 'chat') {
          await AceLab.selectSession(sess.id);
        } else if (created && created.id) {
          AceLab.switchView('flow');
          await AceLab.refreshFlowList();
        }
      }).catch((err) => {
        if (errNode) errNode.textContent = err.message || 'Failed to start flow';
        showToast(err.message || 'Failed to start flow', true);
      });
    },
    'palette-cmd': (target) => {
      const cmd = target.dataset.cmd;
      if (cmd === 'new') {
        closeModal();
        AceLab.openNewDropdown(el('new-session-btn'));
      } else if (cmd === 'files') {
        closeModal();
        AceLab.switchView('chat');
        if (typeof AceLab.browseSessionDir === 'function') AceLab.browseSessionDir('', state.fileRootId);
      } else if (cmd === 'new-flow') {
        openModal('flow-create').catch((err) => showToast(err.message, true));
      } else if (cmd === 'flow') {
        closeModal();
        AceLab.switchView('flow');
      } else if (cmd === 'ops') {
          closeModal();
          AceLab.switchView('ops');
        } else if (cmd === 'settings') {
          closeModal();
          AceLab.switchView('settings');
        } else if (cmd === 'settings-models' || cmd === 'settings-appearance' || cmd === 'settings-behavior' || cmd === 'settings-system') {
          const sec = cmd.slice('settings-'.length);
          closeModal();
          state.settingsSection = sec;
          AceLab.switchView('settings', { section: sec });
        } else if (cmd === 'models') {
        closeModal();
        AceLab.openModelDropdown(el('model-btn')).catch((err) => showToast(err.message, true));
      } else if (cmd === 'workers') {
        closeModal();
        AceLab.openWorkersPopover(el('top-workers-btn'));
      }
    }
  });

  Object.assign(AceLab, {
    closeModal,
    renderPaletteSessionsList,
    refreshPaletteSessions,
    openModal
  });
})();
