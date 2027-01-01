'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});
  const {
    state, el, esc, showToast, apiFetch, orderedProjects, activeSessionObj,
    isSessionBusy, activeEngineID, engineSupportsSteer, isPhoneViewport
  } = AceLab;

  const VALID_SETTINGS_SECTIONS = new Set(['models', 'providers', 'plugins', 'behavior', 'appearance', 'runtime']);
  const VALID_KNOWLEDGE_SUBTABS = new Set(['proposals', 'facts', 'macros', 'rules']);
  const VALID_NAV_VIEWS = new Set(['sessions', 'chat', 'flow', 'swarm', 'tasks', 'knowledge', 'profiles', 'settings', 'ops']);
  let lastSettingsOp = null;

  function normalizeSettingsSection(raw) {
    if (typeof AceLab.normalizeSettingsSection === 'function') {
      return AceLab.normalizeSettingsSection(raw);
    }
    const s = String(raw || '').trim().toLowerCase();
    if (s === 'system') return 'runtime';
    return VALID_SETTINGS_SECTIONS.has(s) ? s : '';
  }

  function ico(name, size) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size) : '';
  }

  function tr(key, fallback) {
    if (typeof AceLab.t === 'function') {
      const val = AceLab.t(key);
      if (val && val !== key) return val;
    }
    return fallback !== undefined ? fallback : key;
  }

  function parseBootViewFromHash() {
    let rawHash = '';
    try {
      if (typeof window !== 'undefined' && window && window.location && typeof window.location.hash === 'string') {
        rawHash = window.location.hash.trim();
      }
    } catch (err) {
      rawHash = '';
    }
    const m = /^#(sessions|chat|flow|swarm(?:\/([A-Za-z0-9._-]+))?|ops|tasks|knowledge(?:\/(proposals|facts|macros|rules))?|profiles(?:\/([A-Za-z0-9._-]+))?|settings(?:\/(models|providers|plugins|behavior|appearance|runtime|system))?)$/.exec(rawHash);
    if (!m) {
      return { view: 'chat', section: null, subtab: null, profileId: null, swarmId: null, explicit: false };
    }
    const head = m[1];
    let view = head;
    if (head === 'ops') {
      view = (AceLab.views && AceLab.views.tasks) ? 'tasks' : 'ops';
    } else if (head.startsWith('swarm')) {
      view = 'swarm';
    } else if (head.startsWith('knowledge')) {
      view = 'knowledge';
    } else if (head.startsWith('profiles')) {
      view = 'profiles';
    } else if (head.startsWith('settings')) {
      view = 'settings';
    }
    const swarmId = m[2] || null;
    const subtab = m[3] || null;
    const profileId = m[4] || null;
    const section = m[5] ? normalizeSettingsSection(m[5]) : null;
    if (view === 'sessions' && !isPhoneViewport()) {
      view = 'chat';
    }
    return { view, section, subtab, profileId, swarmId, explicit: true };
  }

  function syncViewHash(v, optsOrSection) {
    try {
      if (typeof window === 'undefined' || !window || !window.history || typeof window.history.replaceState !== 'function') {
        return;
      }
      const view = (v === 'ops' && AceLab.views && AceLab.views.tasks) ? 'tasks' : v;
      let section = null;
      let subtab = null;
      let profileId = null;
      let swarmId = null;
      if (typeof optsOrSection === 'string') {
        section = optsOrSection;
      } else if (optsOrSection && typeof optsOrSection === 'object') {
        section = optsOrSection.section || null;
        subtab = optsOrSection.subtab || null;
        profileId = optsOrSection.profileId || null;
        swarmId = optsOrSection.swarmId || null;
      }
      let nextHash = `#${view}`;
      const normSec = view === 'settings' ? normalizeSettingsSection(section) : '';
      if (view === 'settings' && normSec && VALID_SETTINGS_SECTIONS.has(normSec)) {
        nextHash = `#settings/${normSec}`;
      } else if (view === 'knowledge' && subtab && VALID_KNOWLEDGE_SUBTABS.has(subtab)) {
        nextHash = `#knowledge/${subtab}`;
      } else if (view === 'profiles' && typeof profileId === 'string' && profileId.trim() !== '') {
        const trimmedId = profileId.trim();
        if (/^[A-Za-z0-9._-]+$/.test(trimmedId)) {
          nextHash = `#profiles/${trimmedId}`;
        }
      } else if (view === 'swarm' && typeof swarmId === 'string' && swarmId.trim() !== '') {
        const trimmedId = swarmId.trim();
        if (/^[A-Za-z0-9._-]+$/.test(trimmedId)) {
          nextHash = `#swarm/${trimmedId}`;
        }
      }
      window.history.replaceState(null, '', nextHash);
    } catch (err) {
      // Ignore history.replaceState restrictions in headless environments.
    }
  }

  function dispatchSettingsPatch(partialPatch) {
    lastSettingsOp = { kind: 'patch', patch: partialPatch };
    state.lastSettingsOp = lastSettingsOp;
    if (typeof AceLab.patchSettings === 'function') {
      return AceLab.patchSettings(partialPatch);
    }
    return Promise.resolve(null);
  }

  function switchView(v, opts) {
    if (v === 'ops' && AceLab.views && AceLab.views.tasks) v = 'tasks';
    const options = opts && typeof opts === 'object' ? opts : {};
    if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
    const prevView = state.view;
    if (prevView === 'settings' && v !== 'settings') {
      if (typeof AceLab.disarmSettingsReset === 'function') AceLab.disarmSettingsReset();
    }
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
    if (v === 'settings' && options.section) {
      const normSec = normalizeSettingsSection(options.section);
      if (normSec && VALID_SETTINGS_SECTIONS.has(normSec)) {
        state.settingsSection = normSec;
      }
    }
    const validSubtab = options.subtab && VALID_KNOWLEDGE_SUBTABS.has(options.subtab) ? options.subtab : null;
    if (v === 'knowledge' && validSubtab) {
      state.knowledgeSubtab = validSubtab;
    }
    const validProfileId = typeof options.profileId === 'string' && options.profileId.trim() !== '' ? options.profileId.trim() : null;
    if (v === 'profiles' && validProfileId) {
      state.selectedProfileId = validProfileId;
    }
    const validSwarmId = typeof options.swarmId === 'string' && options.swarmId.trim() !== '' ? options.swarmId.trim() : null;
    if (v === 'swarm' && validSwarmId) {
      state.currentSwarmId = validSwarmId;
    }
    state.view = v;
    document.querySelectorAll('.view').forEach((node) => {
      node.classList.toggle('active', node.id === `view-${v}`);
    });
    document.querySelectorAll('.rail-btn, .bnav-btn').forEach((btn) => {
      btn.classList.toggle('active', btn.dataset.view === v);
    });
    const moreBtn = el('bnav-more-btn');
    if (moreBtn) {
      moreBtn.classList.toggle('active', v === 'swarm' || v === 'knowledge' || v === 'profiles' || v === 'settings');
    }
    if (!options.skipHash) {
      syncViewHash(v, {
        section: v === 'settings' ? (options.section || null) : null,
        subtab: v === 'knowledge' ? (validSubtab || state.knowledgeSubtab || null) : null,
        profileId: v === 'profiles' ? (validProfileId || state.selectedProfileId || null) : null,
        swarmId: v === 'swarm' ? (validSwarmId || state.currentSwarmId || null) : null
      });
    }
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
    if (v === 'swarm') {
      if ((!spec || typeof spec.render !== 'function') && typeof AceLab.renderSwarmView === 'function') {
        AceLab.renderSwarmView();
      }
      if ((!spec || typeof spec.onActivate !== 'function') && typeof AceLab.loadSwarms === 'function') {
        Promise.resolve(AceLab.loadSwarms()).catch((err) => showToast((err && err.message) || String(err), true));
      }
    }
    if (v === 'settings' && options.section) {
      const normScrollSec = normalizeSettingsSection(options.section);
      if (normScrollSec && VALID_SETTINGS_SECTIONS.has(normScrollSec)) {
        if (typeof AceLab.scrollToSettingsSection === 'function') {
          AceLab.scrollToSettingsSection(normScrollSec);
        }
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

  function closeFlowInspector() {
    if (AceLab.actions && typeof AceLab.actions['close-inspector'] === 'function') {
      AceLab.actions['close-inspector']();
      return;
    }
    state.selectedNodeId = null;
    state.selectedRunId = null;
    state.flowInspectorDetail = null;
    state.flowInspectorLoading = false;
    state.flowInspectorReqSeq = (state.flowInspectorReqSeq || 0) + 1;
    if (typeof AceLab.renderFlowView === 'function') {
      AceLab.renderFlowView();
    }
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

      let dismissedPopover = false;
      const popHost = el('popover-host');
      if (state.popover && popHost && !popHost.hidden && !closest('#popover-host') && !targetInsideAnchor(target, state.popover.anchorEl)) {
        AceLab.closePopover(false);
        dismissedPopover = true;
      }

      const backdrop = el('modal-backdrop');
      if (target === backdrop) {
        if (dismissedPopover) return;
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
        return;
      }

      if (
        state.selectedNodeId &&
        (target === el('dag-canvas') || closest('#dag-canvas')) &&
        !closest('.dag-node') &&
        !closest('#nowBtn') &&
        !closest('button, a, input') &&
        !(target && (target.tagName === 'BUTTON' || target.tagName === 'A' || target.tagName === 'INPUT'))
      ) {
        closeFlowInspector();
      }
    });

    document.addEventListener('scroll', (evt) => {
      const target = evt && evt.target;
      const popHost = el('popover-host');
      if (!state.popover || !popHost || popHost.hidden) return;
      if (target === popHost || (target && typeof popHost.contains === 'function' && popHost.contains(target))) return;
      // Programmatic chat streaming auto-scroll must never dismiss a popover.
      const chatScroll = el('chat-scroll');
      if (chatScroll && target === chatScroll && state.lastAutoChatScrollAt && (Date.now() - state.lastAutoChatScrollAt) < 250) return;
      const anchorEl = state.popover.anchorEl;
      if (anchorEl) {
        const isRootScroll = target === document || target === document.documentElement || target === document.body || target === window;
        const targetContainsAnchor = Boolean(target && typeof target.contains === 'function' && target.contains(anchorEl));
        if (!isRootScroll && !targetContainsAnchor) return;
        AceLab.closePopover(false);
        return;
      }
      // Point-based popovers (context menus) close on user-driven scroll.
      AceLab.closePopover(false);
    }, true);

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

      if (evt.target && evt.target.id === 'node-steer-in') {
        if (evt.isComposing || evt.keyCode === 229) return;
        if (evt.key === 'Enter') {
          if (typeof evt.preventDefault === 'function') evt.preventDefault();
          const rid = state.selectedRunId || state.currentFlowId || '';
          const nid = state.selectedNodeId || '';
          if (rid && nid && typeof AceLab.actions['flow-node-op'] === 'function') {
            AceLab.actions['flow-node-op']({ dataset: { op: 'steer', runId: rid, nodeId: nid } }, evt);
          }
          return;
        }
      }

      if (evt.target && evt.target.id === 'swarm-steer-in') {
        if (evt.isComposing || evt.keyCode === 229) return;
        if (evt.key === 'Enter') {
          if (typeof evt.preventDefault === 'function') evt.preventDefault();
          if (typeof AceLab.actions['swarm-steer-run'] === 'function') {
            AceLab.actions['swarm-steer-run'](evt.target, evt);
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

      if ((evt.ctrlKey || evt.metaKey) && !evt.altKey && evt.key === ',') {
        if (state.authRequired && state.modalKind === 'auth') return;
        if (typeof evt.preventDefault === 'function') evt.preventDefault();
        if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
        if (state.modalKind && typeof AceLab.closeModal === 'function') {
          AceLab.closeModal();
        }
        switchView('settings');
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
        if (state.settingsResetArmedUntil > 0) {
          if (typeof AceLab.disarmSettingsReset === 'function') AceLab.disarmSettingsReset();
          return;
        }
        if (state.view === 'flow' && state.selectedNodeId) {
          closeFlowInspector();
          return;
        }
        if (state.filePanelOpen) {
          state.filePanelOpen = false;
          if (typeof AceLab.renderFileDrawer === 'function') {
            AceLab.renderFileDrawer();
          }
          return;
        }
        if (state.sideSessionOpen) {
          if (typeof AceLab.closeSideSession === 'function') {
            AceLab.closeSideSession();
          } else {
            state.sideSessionOpen = false;
          }
          return;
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

    // Pointer-aware Handoff reply preview: hover previews must never mutate the
    // card during a tap/press, otherwise the button row shifts and the first
    // click is swallowed (double-click / double-tap bug).
    if (typeof window !== 'undefined' && 'PointerEvent' in window) {
      document.addEventListener('pointerover', AceLab.showHandoffReplyPreview);
      document.addEventListener('pointerout', AceLab.hideHandoffReplyPreview);
      document.addEventListener('pointerdown', AceLab.markHandoffPointerDown);
      document.addEventListener('pointerup', AceLab.clearHandoffPointerDown);
      document.addEventListener('pointercancel', AceLab.clearHandoffPointerDown);
    } else {
      document.addEventListener('mouseover', AceLab.showHandoffReplyPreview);
      document.addEventListener('mouseout', AceLab.hideHandoffReplyPreview);
      document.addEventListener('mousedown', AceLab.markHandoffPointerDown);
      document.addEventListener('mouseup', AceLab.clearHandoffPointerDown);
    }
    document.addEventListener('focusin', AceLab.showHandoffReplyPreview);

    // Releasing the pointer outside the browser window never fires pointerup on
    // document, so clear the pressed flag on blur to avoid a stuck gate.
    if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
      window.addEventListener('blur', AceLab.clearHandoffPointerDown);
    }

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
        const next = Boolean(evt.target.checked);
        AceLab.setHideFlowSessions(next);
        dispatchSettingsPatch({ hide_flow_sessions: next });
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
      if (evt.key !== 'Enter') return;
      if (isPhoneViewport()) return;
      const sendKey = (state.settings && state.settings.send_key) || 'enter';
      const shouldSend = sendKey === 'ctrl_enter'
        ? Boolean((evt.ctrlKey || evt.metaKey) && !evt.altKey)
        : Boolean(!evt.shiftKey && !evt.altKey);
      if (!shouldSend) return;
      evt.preventDefault();
      const sess = activeSessionObj();
      const draftInFlight = Boolean(
        state.draft &&
        state.draft.id &&
        state.draftCreatePromises &&
        state.draftCreatePromises[state.draft.id]
      );
      const busyFn = typeof AceLab.isSessionBusy === 'function' ? AceLab.isSessionBusy : isSessionBusy;
      const busy = draftInFlight || busyFn(sess);
      if (!busy) {
        AceLab.sendComposerMessage('send');
      } else if (engineSupportsSteer(activeEngineID())) {
        AceLab.sendComposerMessage('steer');
      } else {
        AceLab.sendComposerMessage('queue');
      }
    });
    let unlockInFlight = false;
    const unlockErrorMessage = (err) => {
      const code = err && err.code;
      if (code === 'session_busy') return tr('chat.lock.err_busy', 'Cannot unlock while session is running.');
      if (code === 'session_archived') return tr('chat.lock.err_archived', 'Cannot unlock an archived session.');
      if (code === 'session_not_blocked') return tr('chat.lock.err_not_blocked', 'Session is no longer locked.');
      return err && err.message ? err.message : String(err);
    };
    const submitUnlock = () => {
      if (unlockInFlight) return;
      const inp = el('unlock-in');
      const btn = el('unlock-btn');
      const guidance = inp ? inp.value.trim() : '';
      if (!guidance || !state.currentSessionId) {
        showToast(tr('chat.lock.enter_guidance_toast', 'Enter guidance to unlock'), true);
        if (inp && typeof inp.focus === 'function') inp.focus();
        return;
      }
      unlockInFlight = true;
      if (btn) {
        btn.disabled = true;
        btn.textContent = tr('chat.lock.unlocking_btn', 'Unlocking…');
      }
      if (inp) inp.disabled = true;
      const targetSessionId = state.currentSessionId;
      const activeSess = typeof activeSessionObj === 'function' ? activeSessionObj() : null;
      const wasThreeStrike = Boolean(activeSess && (Number(activeSess.consecutive_gate_failures) || 0) >= 3);
      apiFetch(`/api/v1/sessions/${encodeURIComponent(targetSessionId)}/unlock`, {
        method: 'POST',
        json: { guidance }
      }).then(() => {
        if (state.currentSessionId === targetSessionId && inp) inp.value = '';
        showToast(wasThreeStrike
          ? tr('chat.lock.cleared_three_strike_toast', '3-Strike lock cleared')
          : tr('chat.lock.cleared_toast', 'Session lock cleared'));
        const refresh = typeof AceLab.loadBootstrap === 'function' ? AceLab.loadBootstrap(true) : Promise.resolve();
        return Promise.resolve(refresh).then(() => {
          if (state.currentSessionId === targetSessionId && typeof AceLab.selectSession === 'function') {
            return AceLab.selectSession(targetSessionId);
          }
          return undefined;
        });
      }).catch((err) => {
        showToast(unlockErrorMessage(err), true);
        if (err && err.code === 'session_not_blocked' && typeof AceLab.loadBootstrap === 'function') {
          Promise.resolve(AceLab.loadBootstrap(true)).catch(() => {});
        }
      }).finally(() => {
        unlockInFlight = false;
        if (btn) {
          btn.disabled = false;
          btn.textContent = tr('chat.lock.unlock_btn', 'Unlock');
        }
        if (inp) inp.disabled = false;
      });
    };
    wireStatic('unlock-btn', 'click', () => submitUnlock());
    wireStatic('unlock-in', 'keydown', (evt) => {
      if (!evt || evt.isComposing || evt.keyCode === 229) return;
      if (evt.key !== 'Enter') return;
      if (evt.shiftKey) return;
      if (typeof evt.preventDefault === 'function') evt.preventDefault();
      submitUnlock();
    });
    wireStatic('nowBtn', 'click', (evt) => {
      if (evt && typeof evt.stopPropagation === 'function') evt.stopPropagation();
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      if (typeof AceLab.scrollToNow === 'function') AceLab.scrollToNow(true);
    });
    wireStatic('flow-quick-input', 'keydown', (evt) => {
      if (evt.isComposing || evt.keyCode === 229) return;
      if (evt.key === 'Enter') {
        if (typeof evt.preventDefault === 'function') evt.preventDefault();
        if (typeof AceLab.actions['flow-quick-run'] === 'function') {
          AceLab.actions['flow-quick-run'](evt.currentTarget || el('flow-quick-input'), evt);
        }
      }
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
      if (typeof AceLab.syncInspectorDockLayout === 'function') {
        AceLab.syncInspectorDockLayout();
      }
      if (typeof AceLab.handleFlowViewportResize === 'function') {
        AceLab.handleFlowViewportResize();
      }
    });
    window.addEventListener('beforeunload', () => {
      if (typeof AceLab.syncActiveComposerToState === 'function') {
        AceLab.syncActiveComposerToState({ immediate: true });
      }
      if (typeof AceLab.flushPendingDraftSync === 'function') {
        AceLab.flushPendingDraftSync(true);
      }
    });
  }

  AceLab.registerActions({
    'toggle-flow-sessions': () => {
      const next = !Boolean(state.hideFlowSessions);
      AceLab.setHideFlowSessions(next);
      dispatchSettingsPatch({ hide_flow_sessions: next });
      const cb = el('palette-hide-flow-cb');
      if (cb) cb.checked = next;
      if (state.searchQuery.trim() !== '' || state.includeArchive) {
        AceLab.runSessionSearch().catch((err) => showToast(err.message, true));
      } else {
        AceLab.renderSidebar();
      }
      if (state.modalKind === 'palette' && typeof AceLab.refreshPaletteSessions === 'function') {
        AceLab.refreshPaletteSessions().catch((err) => showToast(err.message, true));
      }
    },
    'open-more-nav': (target) => {
      if (typeof AceLab.openMobileMorePopover === 'function') {
        AceLab.openMobileMorePopover(target || el('bnav-more-btn'));
      }
    },
    'more-nav-select': (target) => {
      const nextView = String((target && target.dataset && target.dataset.view) || '').trim();
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      if (VALID_NAV_VIEWS.has(nextView)) {
        switchView(nextView);
      }
    }
  });

  if (typeof AceLab.registerView === 'function' && !(AceLab.views && AceLab.views.swarm)) {
    AceLab.registerView('swarm', {
      el: el('view-swarm'),
      render: () => {
        if (typeof AceLab.renderSwarmView === 'function') {
          AceLab.renderSwarmView();
        }
      },
      onActivate: () => {
        if (typeof AceLab.loadSwarms === 'function') {
          Promise.resolve(AceLab.loadSwarms()).catch((err) => showToast((err && err.message) || String(err), true));
        }
      }
    });
  }

  const defaultSwarmActions = {
    'open-swarm-view': (target) => {
      const ds = (target && target.dataset) || {};
      const runId = String(ds.swarmId || ds.runId || ds.id || '').trim();
      switchView('swarm', runId ? { swarmId: runId } : undefined);
    },
    'swarm-select-run': (target) => {
      const ds = (target && target.dataset) || {};
      const runId = String(ds.runId || ds.swarmId || ds.id || '').trim();
      if (!runId) return;
      state.currentSwarmId = runId;
      state.currentSwarm = (state.swarmsByID && state.swarmsByID[runId]) || null;
      if (state.view === 'swarm') {
        syncViewHash('swarm', { swarmId: runId });
      }
      if (typeof AceLab.renderSwarmView === 'function') {
        AceLab.renderSwarmView();
      }
      if (typeof AceLab.loadSwarmDetail === 'function') {
        Promise.resolve(AceLab.loadSwarmDetail(runId)).catch((err) => showToast((err && err.message) || String(err), true));
      }
    },
    'swarm-cancel-run': (target) => {
      const ds = (target && target.dataset) || {};
      const runId = String(ds.runId || ds.swarmId || ds.id || state.currentSwarmId || '').trim();
      if (!runId || typeof AceLab.controlSwarmRun !== 'function') return;
      Promise.resolve(AceLab.controlSwarmRun(runId, { action: 'cancel' })).catch((err) => showToast((err && err.message) || String(err), true));
    },
    'swarm-cancel-member': (target) => {
      const ds = (target && target.dataset) || {};
      const runId = String(ds.runId || ds.swarmId || state.currentSwarmId || '').trim();
      const memberId = String(ds.memberId || ds.mid || '').trim();
      if (!runId || !memberId || typeof AceLab.controlSwarmRun !== 'function') return;
      Promise.resolve(AceLab.controlSwarmRun(runId, { action: 'cancel_member', member_id: memberId })).catch((err) => showToast((err && err.message) || String(err), true));
    },
    'swarm-steer-run': (target) => {
      const inp = el('swarm-steer-in');
      const ds = (target && target.dataset) || {};
      const runId = String(ds.runId || ds.swarmId || (inp && inp.dataset && inp.dataset.runId) || state.currentSwarmId || '').trim();
      const text = inp ? String(inp.value || '').trim() : '';
      if (!runId || typeof AceLab.controlSwarmRun !== 'function') return;
      if (!text) {
        showToast('Enter steer guidance first', true);
        return;
      }
      Promise.resolve(AceLab.controlSwarmRun(runId, { action: 'steer', text })).then((res) => {
        if (res) {
          const liveIn = el('swarm-steer-in');
          if (liveIn) liveIn.value = '';
        }
      }).catch((err) => showToast((err && err.message) || String(err), true));
    },
    'swarm-delete-run': (target) => {
      const ds = (target && target.dataset) || {};
      const runId = String(ds.runId || ds.swarmId || ds.id || state.currentSwarmId || '').trim();
      if (!runId || typeof AceLab.deleteSwarmRun !== 'function') return;
      Promise.resolve(AceLab.deleteSwarmRun(runId)).catch((err) => showToast((err && err.message) || String(err), true));
    },
    'swarm-refresh': () => {
      if (typeof AceLab.loadSwarms === 'function') {
        Promise.resolve(AceLab.loadSwarms()).catch((err) => showToast((err && err.message) || String(err), true));
      }
    }
  };
  const missingSwarmActions = {};
  for (const key of Object.keys(defaultSwarmActions)) {
    if (!AceLab.actions || typeof AceLab.actions[key] !== 'function') {
      missingSwarmActions[key] = defaultSwarmActions[key];
    }
  }
  AceLab.registerActions(missingSwarmActions);

  async function init() {
    if (AceLab.views && AceLab.views.swarm && !AceLab.views.swarm.el) {
      AceLab.views.swarm.el = el('view-swarm');
    }
    if (typeof AceLab.loadUIPrefsFromStorage === 'function') {
      AceLab.loadUIPrefsFromStorage();
    }
    const bootTarget = parseBootViewFromHash();
    if (bootTarget.section) {
      state.settingsSection = bootTarget.section;
    }
    if (bootTarget.subtab && VALID_KNOWLEDGE_SUBTABS.has(bootTarget.subtab)) {
      state.knowledgeSubtab = bootTarget.subtab;
    }
    if (bootTarget.profileId) {
      state.selectedProfileId = bootTarget.profileId;
    }
    if (bootTarget.swarmId) {
      state.currentSwarmId = bootTarget.swarmId;
    }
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
    if (typeof AceLab.initSideSessionResizer === 'function') {
      AceLab.initSideSessionResizer();
    }
    wireEvents();
    AceLab.renderComposerActions();
    try {
      await AceLab.loadBootstrap(false);
    } catch (err) {
      if (err && err.status === 401) {
        state.authRequired = true;
        try {
          const authSt = await apiFetch('/api/v1/auth/status');
          state.passkeyAvailable = Boolean(authSt && authSt.passkey_available);
        } catch (_aerr) {
          state.passkeyAvailable = false;
        }
        AceLab.openModal('auth').catch((merr) => showToast(merr.message, true));
        return;
      }
      showToast(`Failed to hydrate: ${err.message}`, true);
    }
    if (bootTarget.explicit) {
      switchView(bootTarget.view, {
        section: bootTarget.section,
        subtab: bootTarget.subtab,
        profileId: bootTarget.profileId,
        swarmId: bootTarget.swarmId
      });
    }
    AceLab.loadOps().catch(() => {});
    AceLab.connectWS();
  }

  Object.assign(AceLab, {
    switchView,
    syncViewHash,
    dispatchSettingsPatch,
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
