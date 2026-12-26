'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});
  const {
    state, el, showToast, apiFetch, orderedProjects, activeSessionObj,
    isSessionBusy, activeEngineID, engineSupportsSteer, isPhoneViewport
  } = AceLab;

  function switchView(v) {
    if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
    const prevView = state.view;
    if (prevView === 'flow' && v !== 'flow') {
      state.flowNeedsInitialNowScroll = true;
      state.flowUserScrolledVisit = false;
    } else if (prevView !== 'flow' && v === 'flow') {
      state.flowUserScrolledVisit = false;
      if (state.pendingOpenFlowRunId) {
        state.focusedRunId = state.pendingOpenFlowRunId;
        state.pendingOpenFlowRunId = null;
        state.flowNeedsInitialNowScroll = false;
      } else {
        state.flowNeedsInitialNowScroll = true;
      }
    }
    state.view = v;
    document.querySelectorAll('.view').forEach((node) => {
      node.classList.toggle('active', node.id === `view-${v}`);
    });
    document.querySelectorAll('.rail-btn, .bnav-btn').forEach((btn) => {
      btn.classList.toggle('active', btn.dataset.view === v);
    });
    if (v !== 'flow' && typeof AceLab.updateNowButtonState === 'function') {
      AceLab.updateNowButtonState();
    }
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

  function targetInsideAnchor(target, anchorEl) {
    if (!target || !anchorEl) return false;
    if (target === anchorEl) return true;
    return typeof anchorEl.contains === 'function' && anchorEl.contains(target);
  }

  function wireEvents() {
    document.addEventListener('contextmenu', (evt) => {
      if (!evt || !evt.target) return;
      if (typeof AceLab.triggerContextMenuForElement === 'function') {
        const handled = AceLab.triggerContextMenuForElement(evt.target, { x: evt.clientX || 0, y: evt.clientY || 0 });
        if (handled && typeof evt.preventDefault === 'function') {
          evt.preventDefault();
        }
      }
    });

    document.addEventListener('click', (evt) => {
      const target = evt && evt.target;
      const closest = target && typeof target.closest === 'function' ? (sel) => target.closest(sel) : () => null;

      const popHost = el('popover-host');
      if (state.popover && popHost && !popHost.hidden && !closest('#popover-host') && !targetInsideAnchor(target, state.popover.anchorEl)) {
        AceLab.closePopover(false);
      }

      const backdrop = el('modal-backdrop');
      if (target === backdrop) {
        if (state.authRequired && state.modalKind === 'auth') return;
        AceLab.closeModal();
        return;
      }

      const viewBtn = closest('[data-view]');
      if (viewBtn && (viewBtn.classList.contains('rail-btn') || viewBtn.classList.contains('bnav-btn'))) {
        switchView(viewBtn.dataset.view);
        return;
      }

      const actionTarget = closest('[data-action]');
      if (actionTarget) {
        handleActionClick(actionTarget, evt);
        return;
      }

      const sessRow = closest('.sess-row');
      if (sessRow && sessRow.dataset && sessRow.dataset.sid && !closest('#inline-rename-in')) {
        AceLab.selectSession(sessRow.dataset.sid).catch((err) => showToast(err.message, true));
      }
    });

    document.addEventListener('keydown', (evt) => {
      if (evt.target && evt.target.id === 'inline-rename-in') {
        if (evt.isComposing || evt.keyCode === 229) return;
        if (evt.key === 'Enter') {
          evt.preventDefault();
          AceLab.commitInlineRename(evt.target);
        } else if (evt.key === 'Escape') {
          evt.preventDefault();
          state.renamingSid = null;
          AceLab.renderSidebar();
        }
        return;
      }

      if (evt.target && evt.target.id === 'ho-free-in') {
        if (evt.isComposing || evt.keyCode === 229) return;
        if (evt.key === 'Enter') {
          evt.preventDefault();
          if (typeof AceLab.actions['ho-send-free'] === 'function') {
            AceLab.actions['ho-send-free']();
          }
          return;
        }
      }

      if (evt.shiftKey && evt.key === 'F10') {
        if (typeof AceLab.triggerContextMenuForElement === 'function' && document.activeElement) {
          if (AceLab.triggerContextMenuForElement(document.activeElement, null)) {
            evt.preventDefault();
            return;
          }
        }
      }

      if ((evt.ctrlKey || evt.metaKey) && evt.key && evt.key.toLowerCase() === 'k') {
        evt.preventDefault();
        if (state.authRequired && state.modalKind === 'auth') return;
        AceLab.openModal('palette').catch((err) => showToast(err.message, true));
        return;
      }

      if (evt.key === 'Escape') {
        if (state.popover) {
          AceLab.closePopover(true);
          return;
        }
        if (state.authRequired && state.modalKind === 'auth') return;
        if (state.modalKind) {
          AceLab.closeModal();
          return;
        }
        if (state.selectedNodeId) {
          state.selectedNodeId = null;
          state.selectedRunId = null;
          AceLab.renderFlowView();
          return;
        }
        if (state.filePanelOpen) {
          state.filePanelOpen = false;
          if (typeof AceLab.renderFileDrawer === 'function') {
            AceLab.renderFileDrawer();
          }
        }
        return;
      }

      if (state.modalKind === 'lightbox' && (evt.key === 'ArrowLeft' || evt.key === 'ArrowRight')) {
        if (!evt.target || evt.target.id !== 'lb-range') {
          evt.preventDefault();
          if (typeof AceLab.stepLightboxCapture === 'function') {
            AceLab.stepLightboxCapture(evt.key === 'ArrowRight' ? 1 : -1);
          }
          return;
        }
      }

      if (state.popover && (evt.key === 'ArrowDown' || evt.key === 'ArrowUp')) {
        const popHost = el('popover-host');
        if (popHost && typeof popHost.querySelectorAll === 'function') {
          const items = Array.from(popHost.querySelectorAll('button.menu-item:not(:disabled)'));
          if (items.length > 0) {
            evt.preventDefault();
            const cur = items.indexOf(document.activeElement);
            const next = evt.key === 'ArrowDown'
              ? (cur + 1) % items.length
              : (cur - 1 + items.length) % items.length;
            if (typeof items[next].focus === 'function') items[next].focus();
            return;
          }
        }
      }

      if (evt.altKey && evt.key >= '1' && evt.key <= '9') {
        const idx = parseInt(evt.key, 10) - 1;
        const projects = orderedProjects();
        let code = null;
        if (idx === 0) code = 'ALL';
        else if (idx === 1) code = 'GENERAL';
        else if (projects[idx - 2]) code = projects[idx - 2].monogram;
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
        if (active && active.dataset && (active.dataset.action === 'open-lightbox' || active.classList.contains('modal-clickable'))) {
          evt.preventDefault();
          active.click();
        }
      }
    });

    document.addEventListener('focusout', (evt) => {
      if (evt.target && evt.target.id === 'inline-rename-in' && state.renamingSid) {
        AceLab.commitInlineRename(evt.target);
      }
      AceLab.hideHandoffReplyPreview(evt);
    });

    document.addEventListener('mouseover', AceLab.showHandoffReplyPreview);
    document.addEventListener('mouseout', AceLab.hideHandoffReplyPreview);
    document.addEventListener('focusin', AceLab.showHandoffReplyPreview);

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
        if (typeof AceLab.renderFileFilterList === 'function') {
          AceLab.renderFileFilterList();
        }
        return;
      }
      if (evt.target.id === 'session-search' || (evt.target.dataset && evt.target.dataset.phoneSearch === '1')) {
        state.searchQuery = evt.target.value;
        const deskSearch = el('session-search');
        if (deskSearch && evt.target !== deskSearch) deskSearch.value = state.searchQuery;
        const clr = el('search-clear-btn');
        if (clr) clr.hidden = !state.searchQuery.trim();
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
      if (evt.target.id === 'palette-hide-flow-cb') {
        AceLab.setHideFlowSessions(Boolean(evt.target.checked));
        if (state.searchQuery.trim() !== '' || state.includeArchive) {
          AceLab.runSessionSearch().catch((err) => showToast(err.message, true));
        } else {
          AceLab.renderSidebar();
        }
        AceLab.refreshPaletteSessions().catch((err) => showToast(err.message, true));
        return;
      }
      if (evt.target.id === 'rewind-turn-select') {
        AceLab.openModal('rewind', { turnSeq: Number(evt.target.value || 0) }).catch((err) => showToast(err.message, true));
        return;
      }
      if (evt.target.id === 'project-filter' || (evt.target.dataset && evt.target.dataset.phoneFilter === '1')) {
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

    wireStatic('top-workers-btn', 'click', (evt) => AceLab.openWorkersPopover(evt.currentTarget || el('top-workers-btn')));
    wireStatic('phone-workers-btn', 'click', (evt) => AceLab.openWorkersPopover(evt.currentTarget || el('phone-workers-btn')));
    wireStatic('new-session-btn', 'click', (evt) => AceLab.openNewDropdown(evt.currentTarget || el('new-session-btn')));
    wireStatic('project-filter-btn', 'click', (evt) => AceLab.openProjectFilterDropdown(evt.currentTarget || el('project-filter-btn')));
    wireStatic('search-clear-btn', 'click', () => {
      state.searchQuery = '';
      const inp = el('session-search');
      if (inp) inp.value = '';
      AceLab.runSessionSearch().catch((err) => showToast(err.message, true));
      if (inp && typeof inp.focus === 'function') inp.focus();
    });
    wireStatic('hdr-proj-btn', 'click', (evt) => {
      const sess = activeSessionObj();
      if (isPhoneViewport() && sess && sess.primary_project_id) {
        switchView('sessions');
      } else {
        AceLab.openHeaderProjectPopover(evt.currentTarget || el('hdr-proj-btn'));
      }
    });
    wireStatic('session-menu-btn', 'click', (evt) => AceLab.openSessionMenuDropdown(evt.currentTarget || el('session-menu-btn')));
    wireStatic('phone-compose-menu-btn', 'click', (evt) => AceLab.openPhoneComposePopover(evt.currentTarget || el('phone-compose-menu-btn')));
    wireStatic('phone-meta-chip', 'click', (evt) => AceLab.openPhoneComposePopover(evt.currentTarget || el('phone-compose-menu-btn')));
    wireStatic('mode-toggle', 'click', () => AceLab.toggleMode());
    wireStatic('model-btn', 'click', (evt) => AceLab.openModelDropdown(evt.currentTarget || el('model-btn')).catch((err) => showToast(err.message, true)));
    wireStatic('unatt-pill', 'click', () => AceLab.toggleUnattended());
    wireStatic('flow-run-btn', 'click', (evt) => AceLab.openFlowRunDropdown(evt.currentTarget || el('flow-run-btn')));
    wireStatic('attach-btn', 'click', () => {
      const fi = el('blob-file-input');
      if (fi) fi.click();
    });
    wireStatic('blob-file-input', 'change', (evt) => {
      AceLab.uploadAttachments(evt.target.files);
      evt.target.value = '';
    });
    wireStatic('chat-scroll', 'scroll', () => {
      AceLab.updateScrollPinState();
    });
    wireStatic('jump-live-btn', 'click', () => {
      state.pinnedToBottom = true;
      const sc = el('chat-scroll');
      if (sc) sc.scrollTop = sc.scrollHeight;
      AceLab.updateJumpLiveButton();
    });
    wireStatic('chat-in', 'input', () => {
      AceLab.resizeTextarea();
      AceLab.syncActiveComposerToState();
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
      if (evt.isComposing || evt.keyCode === 229) return;
      if (evt.key === 'Enter' && !evt.shiftKey) {
        if (isPhoneViewport()) return;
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
    wireStatic('nowBtn', 'click', (evt) => {
      if (evt && typeof evt.stopPropagation === 'function') evt.stopPropagation();
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      if (typeof AceLab.scrollToNow === 'function') AceLab.scrollToNow(true);
    });
    wireStatic('dag-canvas', 'scroll', () => {
      if (!state.flowProgrammaticScroll && state.view === 'flow') {
        const isExpected = typeof AceLab.isExpectedFlowScroll === 'function' && AceLab.isExpectedFlowScroll();
        if (!isExpected) {
          state.flowUserScrolledVisit = true;
          state.flowNeedsInitialNowScroll = false;
        }
      }
      if (typeof AceLab.updateNowButtonState === 'function') {
        AceLab.updateNowButtonState();
      }
    });

    if (window.visualViewport) {
      window.visualViewport.addEventListener('resize', AceLab.updateOSKState);
      window.visualViewport.addEventListener('scroll', AceLab.updateOSKState);
    }
    window.addEventListener('resize', () => {
      AceLab.updateOSKState();
      if (typeof AceLab.handleFlowViewportResize === 'function') {
        AceLab.handleFlowViewportResize();
      }
    });
    window.addEventListener('beforeunload', () => {
      if (typeof AceLab.syncActiveComposerToState === 'function') {
        AceLab.syncActiveComposerToState();
      }
    });
  }

  async function init() {
    if (typeof AceLab.loadSessionInputsFromStorage === 'function') {
      AceLab.loadSessionInputsFromStorage();
    }
    if (typeof AceLab.loadNewDraftsFromStorage === 'function') {
      AceLab.loadNewDraftsFromStorage();
    }
    if (typeof AceLab.hydrateStaticIcons === 'function') {
      AceLab.hydrateStaticIcons();
    }
    if (typeof AceLab.initResizableSidebars === 'function') {
      AceLab.initResizableSidebars();
    }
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
