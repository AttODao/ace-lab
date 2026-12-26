'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});
  const {
    state, el, showToast, apiFetch, orderedProjects, activeSessionObj,
    isSessionBusy, activeEngineID, engineSupportsSteer, isPhoneViewport
  } = AceLab;

  function switchView(v) {
    state.view = v;
    document.querySelectorAll('.view').forEach((node) => {
      node.classList.toggle('active', node.id === `view-${v}`);
    });
    document.querySelectorAll('.rail-btn, .bnav-btn').forEach((btn) => {
      btn.classList.toggle('active', btn.dataset.view === v);
    });
    const spec = AceLab.views[v];
    if (spec) {
      if (typeof spec.render === 'function' && v !== 'chat') {
        spec.render();
      }
      if (typeof spec.onActivate === 'function') {
        spec.onActivate();
      }
    }
  }

  function handleActionClick(target, evt) {
    const action = target.dataset.action;
    if (!action) return;
    const handler = AceLab.actions[action];
    if (typeof handler === 'function') {
      handler(target, evt);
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
        if (state.authRequired && state.modalKind === 'auth') return;
        AceLab.closeModal();
        return;
      }

      const viewBtn = evt.target.closest('[data-view]');
      if (viewBtn && (viewBtn.classList.contains('rail-btn') || viewBtn.classList.contains('bnav-btn'))) {
        switchView(viewBtn.dataset.view);
        return;
      }

      const sessRow = evt.target.closest('.sess-row');
      if (sessRow && sessRow.dataset.sid) {
        AceLab.selectSession(sessRow.dataset.sid).catch((err) => showToast(err.message, true));
        return;
      }

      const actionTarget = evt.target.closest('[data-action]');
      if (actionTarget) {
        handleActionClick(actionTarget, evt);
      }
    });

    document.addEventListener('keydown', (evt) => {
      if ((evt.ctrlKey || evt.metaKey) && evt.key.toLowerCase() === 'k') {
        evt.preventDefault();
        if (state.authRequired && state.modalKind === 'auth') return;
        AceLab.openModal('palette').catch((err) => showToast(err.message, true));
        return;
      }
      if (evt.key === 'Escape') {
        const pop = el('split-pop');
        if (pop) pop.classList.remove('open');
        if (state.authRequired && state.modalKind === 'auth') return;
        AceLab.closeModal();
        return;
      }
      if (evt.altKey && evt.key >= '1' && evt.key <= '9') {
        const idx = parseInt(evt.key, 10) - 1;
        const projects = orderedProjects();
        const code = idx === 0 ? 'ALL' : (projects[idx - 1] ? projects[idx - 1].monogram : null);
        if (code) {
          evt.preventDefault();
          state.projectFilter = code;
          AceLab.runSessionSearch().catch((err) => showToast(err.message, true));
          showToast(`Alt+${evt.key} → Project ${code}`);
        }
        return;
      }
      if (evt.key === 'Enter' && evt.target && evt.target.id === 'auth-token-in') {
        evt.preventDefault();
        if (typeof AceLab.actions['submit-auth-token'] === 'function') {
          AceLab.actions['submit-auth-token']();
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

    document.addEventListener('mouseover', AceLab.showHandoffReplyPreview);
    document.addEventListener('mouseout', AceLab.hideHandoffReplyPreview);
    document.addEventListener('focusin', AceLab.showHandoffReplyPreview);
    document.addEventListener('focusout', AceLab.hideHandoffReplyPreview);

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
        AceLab.refreshPaletteSessions().catch((err) => showToast(err.message, true));
        return;
      }
      if (evt.target.id === 'fv-filter-in') {
        state.fileFilterQuery = evt.target.value;
        if (typeof AceLab.renderFileDrawer === 'function') {
          AceLab.renderFileDrawer();
          const re = el('fv-filter-in');
          if (re && typeof re.focus === 'function') {
            re.focus();
            if (typeof re.setSelectionRange === 'function') {
              const len = re.value.length;
              re.setSelectionRange(len, len);
            }
          }
        }
        return;
      }
      if (evt.target.id === 'session-search' || evt.target.dataset.phoneSearch === '1') {
        state.searchQuery = evt.target.value;
        if (state.searchTimer) clearTimeout(state.searchTimer);
        state.searchTimer = setTimeout(() => {
          AceLab.runSessionSearch().catch((err) => showToast(err.message, true));
        }, 180);
      }
    });

    document.addEventListener('change', (evt) => {
      if (evt.target.id === 'palette-archive-cb') {
        state.includeArchive = Boolean(evt.target.checked);
        AceLab.runSessionSearch().catch((err) => showToast(err.message, true));
        AceLab.refreshPaletteSessions().catch((err) => showToast(err.message, true));
        return;
      }
      if (evt.target.id === 'project-filter' || evt.target.dataset.phoneFilter === '1') {
        state.projectFilter = evt.target.value || 'ALL';
        AceLab.runSessionSearch().catch((err) => showToast(err.message, true));
        return;
      }
      if (evt.target.id === 'flow-run-select') {
        AceLab.loadFlow(evt.target.value).catch((err) => showToast(err.message, true));
      }
    });

    const wireStatic = (id, event, fn) => {
      const node = el(id);
      if (node) node.addEventListener(event, fn);
    };

    wireStatic('top-workers-btn', 'click', () => AceLab.openModal('workers').catch((err) => showToast(err.message, true)));
    wireStatic('phone-workers-btn', 'click', () => AceLab.openModal('workers').catch((err) => showToast(err.message, true)));
    wireStatic('new-session-btn', 'click', () => AceLab.openModal('new-session').catch((err) => showToast(err.message, true)));
    wireStatic('hdr-proj-btn', 'click', () => {
      const sess = activeSessionObj();
      if (isPhoneViewport() && sess && sess.primary_project_id) {
        switchView('sessions');
      } else {
        AceLab.openModal('project-link').catch((err) => showToast(err.message, true));
      }
    });
    wireStatic('session-menu-btn', 'click', () => AceLab.openModal('session-menu').catch((err) => showToast(err.message, true)));
    wireStatic('phone-compose-menu-btn', 'click', () => AceLab.openModal('compose-menu').catch((err) => showToast(err.message, true)));
    wireStatic('phone-meta-chip', 'click', () => AceLab.openModal('compose-menu').catch((err) => showToast(err.message, true)));
    wireStatic('mode-ask', 'click', () => AceLab.setMode('ask_plan'));
    wireStatic('mode-act', 'click', () => AceLab.setMode('act'));
    wireStatic('model-btn', 'click', () => AceLab.openModal('models').catch((err) => showToast(err.message, true)));
    wireStatic('unatt-pill', 'click', () => AceLab.toggleUnattended());
    wireStatic('attach-btn', 'click', () => {
      const fi = el('blob-file-input');
      if (fi) fi.click();
    });
    wireStatic('blob-file-input', 'change', (evt) => {
      AceLab.uploadAttachments(evt.target.files);
      evt.target.value = '';
    });
    wireStatic('chat-in', 'input', () => {
      AceLab.resizeTextarea();
      AceLab.renderComposerActions();
    });
    wireStatic('chat-in', 'paste', (evt) => {
      const files = evt.clipboardData && evt.clipboardData.files;
      if (files && files.length > 0) {
        evt.preventDefault();
        AceLab.uploadAttachments(files);
      }
    });
    wireStatic('chat-in', 'keydown', (evt) => {
      if (evt.key === 'Enter' && !evt.shiftKey) {
        evt.preventDefault();
        const sess = activeSessionObj();
        if (!isSessionBusy(sess)) {
          AceLab.sendComposerMessage('send');
        } else if (engineSupportsSteer(activeEngineID())) {
          AceLab.sendComposerMessage('steer');
        } else {
          AceLab.sendComposerMessage('queue');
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
        return AceLab.loadBootstrap(true).then(() => AceLab.selectSession(state.currentSessionId));
      }).catch((err) => showToast(err.message, true));
    });
    wireStatic('nowBtn', 'click', () => {
      const divider = el('now-divider');
      if (divider && typeof divider.scrollIntoView === 'function') {
        divider.scrollIntoView({ behavior: 'smooth', inline: 'center', block: 'center' });
      }
    });
    wireStatic('dag-canvas', 'scroll', () => {
      if (!state.nowObserver) AceLab.updateNowVisibilityFallback();
    });

    if (window.visualViewport) {
      window.visualViewport.addEventListener('resize', AceLab.updateOSKState);
      window.visualViewport.addEventListener('scroll', AceLab.updateOSKState);
    }
    window.addEventListener('resize', AceLab.updateOSKState);
  }

  async function init() {
    wireEvents();
    AceLab.renderComposerActions();
    try {
      await AceLab.loadBootstrap(false);
    } catch (err) {
      if (err && err.status === 401) {
        state.authRequired = true;
        AceLab.openModal('auth').catch((merr) => showToast(merr.message, true));
        return;
      }
      showToast(`Failed to hydrate: ${err.message}`, true);
    }
    AceLab.loadOps().catch(() => {});
    AceLab.connectWS();
  }

  Object.assign(AceLab, {
    switchView,
    handleActionClick,
    wireEvents,
    init
  });

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', init);
  } else {
    init();
  }
})();
