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

  function tr(key, fallback) {
    if (typeof AceLab.t === 'function') {
      const val = AceLab.t(key);
      if (val && val !== key) return val;
    }
    return fallback !== undefined ? String(fallback) : String(key);
  }

  let creatingProject = false;
  const deletingProjects = new Set();
  const savingProjectLinks = new Set();

  if (state.editingProjectLinksId === undefined) {
    state.editingProjectLinksId = null;
  }

  function getCheckedModalValues(name) {
    const scope = el('modal-box') || document;
    const sel = `input[name="${name}"]:checked`;
    let checkedNodes = scope && typeof scope.querySelectorAll === 'function'
      ? Array.from(scope.querySelectorAll(sel))
      : [];
    if (checkedNodes.length === 0 && scope !== document && typeof document.querySelectorAll === 'function') {
      checkedNodes = Array.from(document.querySelectorAll(sel));
    }
    return checkedNodes
      .map((cb) => String((cb && cb.value) || '').trim())
      .filter(Boolean);
  }

  function captureProjectsModalDraft() {
    const nameEl = el('proj-add-name');
    const pathEl = el('proj-add-path');
    const idEl = el('proj-add-id');
    const monoEl = el('proj-add-mono');
    const accentEl = el('proj-add-accent');
    const catEl = el('proj-add-category');
    const errEl = el('proj-add-error');
    const activeEl = document.activeElement;
    const activeId = activeEl && activeEl.id ? String(activeEl.id) : '';
    const selStart = activeEl && typeof activeEl.selectionStart === 'number' ? activeEl.selectionStart : null;
    const selEnd = activeEl && typeof activeEl.selectionEnd === 'number' ? activeEl.selectionEnd : null;
    const modalBox = el('modal-box');
    const editPanel = modalBox && typeof modalBox.querySelector === 'function'
      ? modalBox.querySelector('[data-edit-links-for]')
      : null;
    const editLinksProjectId = editPanel && editPanel.dataset ? String(editPanel.dataset.editLinksFor || '') : '';
    return {
      name: nameEl ? String(nameEl.value || '') : '',
      path: pathEl ? String(pathEl.value || '') : '',
      id: idEl ? String(idEl.value || '') : '',
      mono: monoEl ? String(monoEl.value || '') : '',
      accent: accentEl ? String(accentEl.value || '') : '',
      category: catEl ? String(catEl.value || '') : '',
      error: errEl ? String(errEl.textContent || '') : '',
      defaultLinks: getCheckedModalValues('proj-add-default-link'),
      editLinksProjectId,
      editLinks: editLinksProjectId ? getCheckedModalValues('proj-edit-link') : null,
      activeId,
      selStart,
      selEnd
    };
  }

  function restoreProjectsModalDraft(box, draft) {
    if (!draft || typeof draft !== 'object') return;
    const nameEl = el('proj-add-name');
    const pathEl = el('proj-add-path');
    const idEl = el('proj-add-id');
    const monoEl = el('proj-add-mono');
    const accentEl = el('proj-add-accent');
    const catEl = el('proj-add-category');
    const errEl = el('proj-add-error');
    if (nameEl) nameEl.value = draft.name;
    if (pathEl) pathEl.value = draft.path;
    if (idEl) idEl.value = draft.id;
    if (monoEl) monoEl.value = draft.mono;
    if (accentEl && draft.accent) accentEl.value = draft.accent;
    if (catEl && draft.category) catEl.value = draft.category;
    if (errEl) errEl.textContent = draft.error;

    const linkSet = new Set(Array.isArray(draft.defaultLinks) ? draft.defaultLinks : []);
    const scope = box || el('modal-box') || document;
    let cbs = scope && typeof scope.querySelectorAll === 'function'
      ? Array.from(scope.querySelectorAll('input[name="proj-add-default-link"]'))
      : [];
    if (cbs.length === 0 && scope !== document && typeof document.querySelectorAll === 'function') {
      cbs = Array.from(document.querySelectorAll('input[name="proj-add-default-link"]'));
    }
    for (const cb of cbs) {
      if (cb) cb.checked = linkSet.has(String(cb.value || '').trim());
    }
  }

  async function refreshProjectsModalPreserveDraft() {
    if (state.modalKind !== 'projects') return;
    const draft = captureProjectsModalDraft();
    await openModal('projects', { preserveDraft: draft });
  }

  function modalCloseBtnHTML() {
    return `<button type="button" class="close-btn" data-action="close-modal" aria-label="Close modal">${ico('close', 18)}</button>`;
  }

  function closeModal() {
    if (state.authRequired && state.modalKind === 'auth') return;
    state.modalLoadSeq++;
    state.modalKind = null;
    state.modalExtra = null;
    state.editingProjectLinksId = null;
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
      : `<div class="sb-empty">${esc(tr('palette.no_matching_sessions', 'No matching sessions.'))}</div>`;
  }

  function filterPaletteCommands(query) {
    const q = String(query || '').trim().toLowerCase();
    const scope = el('modal-box') || document;
    let btns = scope && typeof scope.querySelectorAll === 'function'
      ? Array.from(scope.querySelectorAll('[data-action="palette-cmd"]'))
      : [];
    if (btns.length === 0 && scope !== document && typeof document.querySelectorAll === 'function') {
      btns = Array.from(document.querySelectorAll('[data-action="palette-cmd"]'));
    }
    let visibleCount = 0;
    for (const btn of btns) {
      if (!btn) continue;
      if (!q) {
        btn.hidden = false;
        visibleCount++;
      } else {
        const hay = `${btn.textContent || ''} ${(btn.dataset && btn.dataset.cmd) || ''}`.toLowerCase();
        const match = hay.includes(q);
        btn.hidden = !match;
        if (match) visibleCount++;
      }
    }
    const label = el('palette-commands-label') ||
      (scope && typeof scope.querySelector === 'function' ? scope.querySelector('#palette-commands-label') : null);
    if (label) {
      label.hidden = Boolean(q) && visibleCount === 0;
    }
  }

  async function refreshPaletteSessions() {
    if (state.modalKind !== 'palette') return;
    const inp = el('palette-search');
    const q = inp ? inp.value.trim() : '';
    filterPaletteCommands(q);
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

  /* Centered Modals: lightbox, palette, rewind, flow-create, file-preview, projects, auth */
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
      const draftsHTML = buildPaletteDraftsHTML('');
      const sessions = visibleSessionsFlat().slice(0, 8);
      const sessHTML = sessions.map((s) => `<button type="button" class="menu-item" data-action="palette-select-session" data-sid="${esc(s.id)}">
        <span class="menu-item-left">${monogramHTML(s.monogram, s.accent_token)}<span>${esc(s.title)}</span></span>
      </button>`).join('');
      return `<div class="modal-title" id="modal-title-heading"><span>${esc(tr('palette.title', 'Quick Palette (Ctrl+K)'))}</span>${modalCloseBtnHTML()}</div>
        <div class="search-field">
          ${ico('search', 14)}
          <input type="search" class="search-in" id="palette-search" placeholder="${esc(tr('palette.search_placeholder', 'Filter sessions or commands…'))}" aria-label="${esc(tr('palette.search_aria', 'Filter quick palette'))}" autocomplete="off" />
        </div>
        <label class="modal-check-row"><input type="checkbox" id="palette-archive-cb"${state.includeArchive ? ' checked' : ''} /><span>${esc(tr('palette.include_archive', 'Include archive in searches'))}</span></label>
        <label class="modal-check-row"><input type="checkbox" id="palette-hide-flow-cb"${state.hideFlowSessions ? ' checked' : ''} /><span>${esc(tr('palette.hide_flow_sessions', 'Hide flow worker sessions'))}</span></label>
        <div class="menu-section-label" id="palette-commands-label">${esc(tr('palette.commands', 'COMMANDS'))}</div>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="new"><span class="menu-item-left">${ico('plus', 15)}<span>${esc(tr('palette.new_session', 'New Session'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="projects"><span class="menu-item-left">${ico('folder', 15)}<span>${esc(tr('palette.manage_projects', 'Manage Projects'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="files"><span class="menu-item-left">${ico('folder', 15)}<span>${esc(tr('palette.browse_files', 'Browse Workspace Files'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="new-flow"><span class="menu-item-left">${ico('flow', 15)}<span>${esc(tr('palette.create_flow', 'Create & Run Flow DAG'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="flow"><span class="menu-item-left">${ico('flow', 15)}<span>${esc(tr('palette.open_flow', 'Open Flow DAG'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="tasks"><span class="menu-item-left">${ico('clock', 15)}<span>${esc(tr('palette.open_tasks', 'Open Scheduled Tasks'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="knowledge"><span class="menu-item-left">${ico('book', 15)}<span>${esc(tr('palette.open_knowledge', 'Open Knowledge'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="profiles"><span class="menu-item-left">${ico('layers', 15)}<span>${esc(tr('palette.open_profiles', 'Open Model Profiles'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="settings"><span class="menu-item-left">${ico('settings', 15)}<span>${esc(tr('palette.open_settings', 'Open Settings'))}</span></span><span class="menu-item-meta">Ctrl+,</span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="settings-models"><span class="menu-item-left">${ico('cpu', 15)}<span>${esc(tr('palette.settings_models', 'Settings: Models & Features'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="settings-appearance"><span class="menu-item-left">${ico('palette', 15)}<span>${esc(tr('palette.settings_appearance', 'Settings: Appearance'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="settings-behavior"><span class="menu-item-left">${ico('sliders', 15)}<span>${esc(tr('palette.settings_behavior', 'Settings: Chat & Behavior'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="models"><span class="menu-item-left">${ico('sparkles', 15)}<span>${esc(tr('palette.switch_model', 'Switch Model Profile'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="workers"><span class="menu-item-left">${ico('stop', 13)}<span>${esc(tr('palette.manage_workers', 'Manage Active Workers'))}</span></span></button>
        <div class="menu-sep"></div>
        <div class="menu-section-label">${esc(tr('palette.drafts_sessions', 'DRAFTS & SESSIONS'))}</div>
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

  AceLab.registerModal('projects', {
    wide: true,
    render: (extra) => {
      const projects = orderedProjects();
      if (state.editingProjectLinksId && !projects.some((p) => p && p.id === state.editingProjectLinksId)) {
        state.editingProjectLinksId = null;
      }
      const preserveLinks = new Set(
        extra && extra.preserveDraft && Array.isArray(extra.preserveDraft.defaultLinks)
          ? extra.preserveDraft.defaultLinks
          : []
      );
      const cancelLabel = tr('modal.cancel', tr('common.cancel', 'Cancel'));
      const rowsHTML = projects.length
        ? projects.map((p) => {
          const defaultLinks = Array.isArray(p.default_linked_project_ids)
            ? p.default_linked_project_ids.filter(Boolean)
            : [];
          const linksHTML = defaultLinks.length > 0
            ? `<div class="row-sub">links: ${esc(defaultLinks.join(', '))}</div>`
            : '';
          const isEditingLinks = state.editingProjectLinksId === p.id;
          let editLinksPanel = '';
          if (isEditingLinks) {
            const preserveEditLinks = (
              extra && extra.preserveDraft &&
              extra.preserveDraft.editLinksProjectId === p.id &&
              Array.isArray(extra.preserveDraft.editLinks)
            ) ? new Set(extra.preserveDraft.editLinks) : null;
            const linkedSet = preserveEditLinks || new Set(defaultLinks);
            const otherProjects = projects.filter((other) => other && other.id !== p.id);
            const checksHTML = otherProjects.length > 0
              ? otherProjects.map((other) => `<label class="modal-check-row"><input type="checkbox" name="proj-edit-link" value="${esc(other.id)}"${linkedSet.has(other.id) ? ' checked' : ''} />${monogramHTML(other.monogram, other.accent_token)}<span>${esc(other.display_name)}</span></label>`).join('')
              : `<div class="row-sub">${esc(tr('projects.no_other_projects', 'No other projects available to link.'))}</div>`;
            editLinksPanel = `<div class="popover-checks-wrap" data-edit-links-for="${esc(p.id)}">
              <div class="menu-section-label">${esc(tr('projects.default_links_label', 'Default linked projects'))}</div>
              ${checksHTML}
              <div class="btn-row">
                <button type="button" class="btn primary sm" data-action="save-project-links" data-project-id="${esc(p.id)}">${esc(tr('projects.save_links_btn', 'Save links'))}</button>
                <button type="button" class="btn ghost sm" data-action="toggle-project-links" data-project-id="${esc(p.id)}">${esc(cancelLabel)}</button>
              </div>
            </div>`;
          }
          return `<div class="proj-mgr-row">
            <div class="proj-mgr-meta">
              <div class="proj-mgr-head">${monogramHTML(p.monogram, p.accent_token)}<strong>${esc(p.display_name)}</strong><span class="row-sub">(${esc(p.id)})</span></div>
              <div class="proj-mgr-path">${esc(p.root_path)}</div>
              ${linksHTML}
            </div>
            <div class="btn-row">
              <button type="button" class="btn ghost sm" data-action="toggle-project-links" data-project-id="${esc(p.id)}" aria-expanded="${isEditingLinks ? 'true' : 'false'}">${ico('link', 13)}<span>${esc(tr('projects.links_btn', 'Links'))}</span></button>
              <button type="button" class="btn soft-red sm" data-action="delete-project" data-project-id="${esc(p.id)}" data-armed="0">${ico('trash', 13)}<span>${esc(tr('projects.delete_btn', 'Delete'))}</span></button>
            </div>
          </div>${editLinksPanel}`;
        }).join('')
        : `<div class="sb-empty">${esc(tr('projects.empty', 'No projects registered yet.'))}</div>`;

      const defaultLinksSection = projects.length > 0
        ? `<div class="menu-section-label">${esc(tr('projects.default_links_label', 'Default linked projects (optional)'))}</div>
          <div class="popover-checks-wrap">${projects.map((p) => `<label class="modal-check-row"><input type="checkbox" name="proj-add-default-link" value="${esc(p.id)}"${preserveLinks.has(p.id) ? ' checked' : ''} />${monogramHTML(p.monogram, p.accent_token)}<span>${esc(p.display_name)}</span></label>`).join('')}</div>`
        : '';

      return `<div class="modal-title" id="modal-title-heading"><span>${esc(tr('projects.manage_title', 'Manage Projects'))}</span>${modalCloseBtnHTML()}</div>
        <div class="proj-mgr-list">${rowsHTML}</div>
        <div class="proj-mgr-form">
          <div class="menu-section-label">${esc(tr('projects.add_title', 'Add Project'))}</div>
          <label class="row-sub" for="proj-add-name">${esc(tr('projects.name_label', 'Display name'))}</label>
          <input type="text" class="modal-input" id="proj-add-name" placeholder="${esc(tr('projects.name_placeholder', 'e.g. My App'))}" autocomplete="off" required />
          <label class="row-sub" for="proj-add-path">${esc(tr('projects.path_label', 'Root path'))}</label>
          <input type="text" class="modal-input" id="proj-add-path" placeholder="${esc(tr('projects.path_placeholder', '/path/to/workspace/repo'))}" autocomplete="off" required />
          <div class="proj-mgr-grid">
            <div>
              <label class="row-sub" for="proj-add-id">${esc(tr('projects.id_label', 'Project ID (optional)'))}</label>
              <input type="text" class="modal-input" id="proj-add-id" placeholder="${esc(tr('projects.id_placeholder', 'auto-derived'))}" autocomplete="off" />
            </div>
            <div>
              <label class="row-sub" for="proj-add-mono">${esc(tr('projects.monogram_label', 'Monogram (2–3 letters)'))}</label>
              <input type="text" class="modal-input" id="proj-add-mono" placeholder="${esc(tr('projects.mono_placeholder', 'auto-derived'))}" maxlength="3" autocomplete="off" />
            </div>
            <div>
              <label class="row-sub" for="proj-add-accent">${esc(tr('projects.accent_label', 'Accent color'))}</label>
              <select class="proj-select" id="proj-add-accent">
                <option value="aqua">aqua</option>
                <option value="green">green</option>
                <option value="blue">blue</option>
                <option value="yellow">yellow</option>
                <option value="orange">orange</option>
                <option value="purple">purple</option>
                <option value="red">red</option>
                <option value="neutral">neutral</option>
              </select>
            </div>
            <div>
              <label class="row-sub" for="proj-add-category">${esc(tr('projects.category_label', 'Category'))}</label>
              <select class="proj-select" id="proj-add-category">
                <option value="app">app</option>
                <option value="os">os</option>
                <option value="hw">hw</option>
                <option value="game">game</option>
                <option value="personal">personal</option>
              </select>
            </div>
          </div>
          ${defaultLinksSection}
          <div class="row-sub modal-error" id="proj-add-error" role="alert"></div>
          <div class="btn-row modal-foot">
            <button type="button" class="btn ghost" data-action="close-modal">${esc(cancelLabel)}</button>
            <button type="button" class="btn primary" id="proj-add-submit" data-action="submit-create-project">${ico('plus', 14)}<span>${esc(tr('projects.add_btn', 'Add project'))}</span></button>
          </div>
        </div>`;
    },
    onOpen: (box, extra) => {
      if (extra && extra.preserveDraft) {
        restoreProjectsModalDraft(box, extra.preserveDraft);
        const activeId = extra.preserveDraft.activeId;
        if (activeId) {
          const activeEl = el(activeId);
          if (activeEl && typeof activeEl.focus === 'function') {
            try {
              activeEl.focus();
              if (
                typeof activeEl.setSelectionRange === 'function' &&
                typeof extra.preserveDraft.selStart === 'number' &&
                typeof extra.preserveDraft.selEnd === 'number'
              ) {
                activeEl.setSelectionRange(extra.preserveDraft.selStart, extra.preserveDraft.selEnd);
              }
            } catch (err) { /* ignore detached focus */ }
          }
        }
        return;
      }
      const target = typeof box.querySelector === 'function' ? box.querySelector('#proj-add-name, input, button') : null;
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
    if (kind !== 'projects') {
      state.editingProjectLinksId = null;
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
      spec.onOpen(box, extra || {});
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
        if (state.view === 'tasks' && typeof AceLab.loadTasks === 'function') {
          AceLab.loadTasks().catch(() => {});
        } else if (state.view === 'knowledge' && typeof AceLab.loadKnowledge === 'function') {
          AceLab.loadKnowledge().catch(() => {});
        } else if (state.view === 'profiles' && typeof AceLab.loadProfiles === 'function') {
          AceLab.loadProfiles().catch(() => {});
        }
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
    'open-projects-modal': () => {
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      openModal('projects').catch((err) => showToast(err.message, true));
    },
    'submit-create-project': () => {
      if (creatingProject) return;
      const errNode = el('proj-add-error');
      if (errNode) errNode.textContent = '';
      const nameEl = el('proj-add-name');
      const pathEl = el('proj-add-path');
      const idEl = el('proj-add-id');
      const monoEl = el('proj-add-mono');
      const accentEl = el('proj-add-accent');
      const catEl = el('proj-add-category');
      const submitBtn = el('proj-add-submit');

      const displayName = nameEl ? nameEl.value.trim() : '';
      const rootPath = pathEl ? pathEl.value.trim() : '';
      if (!displayName || !rootPath) {
        if (errNode) errNode.textContent = tr('projects.required_error', 'Display name and root path are required.');
        return;
      }

      const payload = {
        display_name: displayName,
        root_path: rootPath
      };
      const projectID = idEl ? idEl.value.trim() : '';
      if (projectID) payload.id = projectID;
      const monogram = monoEl ? monoEl.value.trim().toUpperCase() : '';
      if (monogram) payload.monogram = monogram;
      const accent = accentEl ? accentEl.value.trim() : '';
      if (accent) payload.accent_token = accent;
      const category = catEl ? catEl.value.trim() : '';
      if (category) payload.category_glyph = category;

      const defaultLinks = getCheckedModalValues('proj-add-default-link');
      if (defaultLinks.length > 0) {
        payload.default_linked_project_ids = defaultLinks;
      }

      creatingProject = true;
      if (submitBtn) submitBtn.disabled = true;
      apiFetch('/api/v1/projects', { method: 'POST', json: payload }).then((res) => {
        if (res && Array.isArray(res.projects)) {
          state.projects = res.projects;
        } else if (res && res.project && res.project.id) {
          state.projects = (Array.isArray(state.projects) ? state.projects : [])
            .filter((p) => p && p.id !== res.project.id)
            .concat([res.project]);
        }
        if (state.settingsPayload && state.settingsPayload.system_info) {
          state.settingsPayload.system_info.projects_count = Array.isArray(state.projects) ? state.projects.length : 0;
        }
        if (nameEl) nameEl.value = '';
        if (pathEl) pathEl.value = '';
        if (idEl) idEl.value = '';
        if (monoEl) monoEl.value = '';
        if (typeof AceLab.renderSidebar === 'function') AceLab.renderSidebar();
        if (typeof AceLab.renderHeader === 'function') AceLab.renderHeader();
        if (state.view === 'settings' && typeof AceLab.renderSettingsView === 'function') {
          AceLab.renderSettingsView();
        }
        showToast(tr('projects.added_toast', 'Project added'));
        openModal('projects').catch((err) => showToast(err.message, true));
      }).catch((err) => {
        const msg = (err && err.message) || tr('projects.add_error', 'Failed to add project');
        if (errNode) errNode.textContent = msg;
        showToast(msg, true);
      }).finally(() => {
        creatingProject = false;
        if (submitBtn) submitBtn.disabled = false;
      });
    },
    'toggle-project-links': (target) => {
      const projectID = target && target.dataset ? String(target.dataset.projectId || '').trim() : '';
      if (!projectID) return;
      state.editingProjectLinksId = state.editingProjectLinksId === projectID ? null : projectID;
      if (state.modalKind === 'projects') {
        refreshProjectsModalPreserveDraft().catch((err) => showToast(err.message, true));
      } else {
        openModal('projects').catch((err) => showToast(err.message, true));
      }
    },
    'save-project-links': (target) => {
      const projectID = target && target.dataset ? String(target.dataset.projectId || '').trim() : '';
      if (!projectID || savingProjectLinks.has(projectID)) return;
      const errNode = el('proj-add-error');
      if (errNode) errNode.textContent = '';

      const checked = Array.from(new Set(
        getCheckedModalValues('proj-edit-link').filter((id) => id && id !== projectID)
      ));

      savingProjectLinks.add(projectID);
      if (target) target.disabled = true;
      apiFetch(`/api/v1/projects/${encodeURIComponent(projectID)}`, {
        method: 'PATCH',
        json: { default_linked_project_ids: checked }
      }).then((res) => {
        if (res && Array.isArray(res.projects)) {
          state.projects = res.projects;
        } else if (res && res.project && res.project.id) {
          state.projects = (Array.isArray(state.projects) ? state.projects : [])
            .map((p) => (p && p.id === res.project.id ? res.project : p));
        } else {
          state.projects = (Array.isArray(state.projects) ? state.projects : [])
            .map((p) => (p && p.id === projectID ? Object.assign({}, p, { default_linked_project_ids: checked }) : p));
        }
        state.editingProjectLinksId = null;
        if (state.settingsPayload && state.settingsPayload.system_info) {
          state.settingsPayload.system_info.projects_count = Array.isArray(state.projects) ? state.projects.length : 0;
        }
        if (typeof AceLab.renderSidebar === 'function') AceLab.renderSidebar();
        if (typeof AceLab.renderHeader === 'function') AceLab.renderHeader();
        if (state.view === 'settings' && typeof AceLab.renderSettingsView === 'function') {
          AceLab.renderSettingsView();
        }
        showToast(tr('projects.links_updated_toast', 'Default links updated'));
        if (state.modalKind === 'projects') {
          refreshProjectsModalPreserveDraft().catch((err) => showToast(err.message, true));
        }
      }).catch((err) => {
        const msg = (err && err.message) || tr('projects.links_error', 'Failed to update default links');
        if (errNode) errNode.textContent = msg;
        showToast(msg, true);
      }).finally(() => {
        savingProjectLinks.delete(projectID);
        if (target) target.disabled = false;
      });
    },
    'delete-project': (target) => {
      const projectID = target && target.dataset ? String(target.dataset.projectId || '').trim() : '';
      if (!projectID) return;
      if (target.dataset.armed !== '1') {
        target.dataset.armed = '1';
        target.innerHTML = `${ico('trash', 13)}<span>${esc(tr('projects.delete_confirm', 'Confirm?'))}</span>`;
        return;
      }
      if (deletingProjects.has(projectID)) return;
      const errNode = el('proj-add-error');
      if (errNode) errNode.textContent = '';
      const prevProj = projectByID(projectID);
      deletingProjects.add(projectID);
      target.disabled = true;
      apiFetch(`/api/v1/projects/${encodeURIComponent(projectID)}`, { method: 'DELETE' }).then((res) => {
        if (res && Array.isArray(res.projects)) {
          state.projects = res.projects;
        } else {
          state.projects = (Array.isArray(state.projects) ? state.projects : []).filter((p) => p && p.id !== projectID);
        }
        if (state.editingProjectLinksId === projectID) {
          state.editingProjectLinksId = null;
        }
        let filterReset = false;
        if (
          state.projectFilter !== 'ALL' &&
          state.projectFilter !== 'GENERAL' &&
          (state.projectFilter === projectID ||
            (prevProj && state.projectFilter === prevProj.monogram) ||
            !state.projects.some((p) => p && (p.monogram === state.projectFilter || p.id === state.projectFilter)))
        ) {
          state.projectFilter = 'ALL';
          filterReset = true;
        }
        if (state.settingsPayload && state.settingsPayload.system_info) {
          state.settingsPayload.system_info.projects_count = Array.isArray(state.projects) ? state.projects.length : 0;
        }
        if (typeof AceLab.renderSidebar === 'function') AceLab.renderSidebar();
        if (typeof AceLab.renderHeader === 'function') AceLab.renderHeader();
        if (state.view === 'settings' && typeof AceLab.renderSettingsView === 'function') {
          AceLab.renderSettingsView();
        }
        if (
          filterReset &&
          ((state.searchQuery && state.searchQuery.trim() !== '') || state.includeArchive) &&
          typeof AceLab.runSessionSearch === 'function'
        ) {
          Promise.resolve(AceLab.runSessionSearch()).catch(() => {});
        }
        showToast(tr('projects.deleted_toast', 'Project deleted'));
        if (state.modalKind === 'projects') {
          refreshProjectsModalPreserveDraft().catch((err) => showToast(err.message, true));
        }
      }).catch((err) => {
        target.dataset.armed = '0';
        target.innerHTML = `${ico('trash', 13)}<span>${esc(tr('projects.delete_btn', 'Delete'))}</span>`;
        const msg = (err && err.message) || tr('projects.delete_error', 'Failed to delete project');
        if (errNode) errNode.textContent = msg;
        showToast(msg, true);
      }).finally(() => {
        deletingProjects.delete(projectID);
        target.disabled = false;
      });
    },
    'palette-cmd': (target) => {
      const cmd = target.dataset.cmd;
      if (cmd === 'new') {
        closeModal();
        AceLab.openNewDropdown(el('new-session-btn'));
      } else if (cmd === 'projects') {
        openModal('projects').catch((err) => showToast(err.message, true));
      } else if (cmd === 'files') {
        closeModal();
        AceLab.switchView('chat');
        if (typeof AceLab.browseSessionDir === 'function') AceLab.browseSessionDir('', state.fileRootId);
      } else if (cmd === 'new-flow') {
        openModal('flow-create').catch((err) => showToast(err.message, true));
      } else if (cmd === 'flow') {
        closeModal();
        AceLab.switchView('flow');
      } else if (cmd === 'tasks') {
        closeModal();
        AceLab.switchView('tasks');
      } else if (cmd === 'knowledge') {
        closeModal();
        AceLab.switchView('knowledge');
      } else if (cmd === 'profiles') {
        closeModal();
        AceLab.switchView('profiles');
      } else if (cmd === 'ops') {
        closeModal();
        AceLab.switchView('tasks');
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
    filterPaletteCommands,
    renderPaletteSessionsList,
    refreshPaletteSessions,
    refreshProjectsModalPreserveDraft,
    openModal
  });
})();
