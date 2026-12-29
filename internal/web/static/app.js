'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});
  const {
    state, el, esc, showToast, apiFetch, orderedProjects, activeSessionObj,
    isSessionBusy, activeEngineID, engineSupportsSteer, isPhoneViewport
  } = AceLab;

  const VALID_SETTINGS_SECTIONS = new Set(['models', 'appearance', 'behavior', 'system']);
  const VALID_KNOWLEDGE_SUBTABS = new Set(['proposals', 'facts', 'macros', 'rules']);
  const VALID_NAV_VIEWS = new Set(['sessions', 'chat', 'flow', 'swarm', 'tasks', 'knowledge', 'profiles', 'settings', 'ops']);
  const VALID_FEATURE_SLOTS = new Set(['chat', 'flow_agent', 'architect']);
  const SETTINGS_ENUM_FIELDS = new Set([
    'font_scale', 'ui_language', 'agent_language', 'default_mode', 'send_key', 'thinking_display'
  ]);
  const SETTINGS_BOOL_FIELDS = new Set([
    'code_wrap', 'default_unattended', 'hide_flow_sessions', 'notify_sound'
  ]);
  const SETTINGS_CONCURRENCY_FIELDS = new Set([
    'max_warm_workers', 'light_concurrency', 'heavy_concurrency'
  ]);
  const SETTINGS_RETENTION_META = {
    flow_session_retention_hours: { min: 1, max: 2160, allowZero: false, defaultKey: 'default_flow_session_retention_hours', defaultFallback: 72 },
    flow_node_retention_hours: { min: 1, max: 2160, allowZero: false, defaultKey: 'default_flow_node_retention_hours', defaultFallback: 168 },
    flow_node_auto_dismiss_hours: { min: 1, max: 720, allowZero: false, defaultKey: 'default_flow_node_auto_dismiss_hours', defaultFallback: 24 },
    session_auto_archive_hours: { min: 0, max: 8760, allowZero: true, defaultKey: 'default_session_auto_archive_hours', defaultFallback: 0 }
  };
  let settingsResetTimer = null;
  let lastSettingsOp = null;

  function defaultRetentionValue(field) {
    const meta = SETTINGS_RETENTION_META[field];
    if (!meta) return 0;
    const sys = (state.settingsPayload && state.settingsPayload.system_info) || null;
    if (sys && typeof sys[meta.defaultKey] === 'number' && Number.isFinite(sys[meta.defaultKey])) {
      const defNum = Math.trunc(sys[meta.defaultKey]);
      if (meta.allowZero ? defNum >= 0 : defNum > 0) return defNum;
    }
    return meta.defaultFallback;
  }

  function currentRetentionEffective(field) {
    const meta = SETTINGS_RETENTION_META[field];
    if (!meta) return 0;
    const s = state.settings || {};
    const raw = Number(s[field] || 0);
    if (Number.isInteger(raw) && raw > 0) return raw;
    return defaultRetentionValue(field);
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
    const m = /^#(sessions|chat|flow|swarm(?:\/([A-Za-z0-9._-]+))?|ops|tasks|knowledge(?:\/(proposals|facts|macros|rules))?|profiles(?:\/([A-Za-z0-9._-]+))?|settings(?:\/(models|appearance|behavior|system))?)$/.exec(rawHash);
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
    const section = m[5] || null;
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
      if (view === 'settings' && section && VALID_SETTINGS_SECTIONS.has(section)) {
        nextHash = `#settings/${section}`;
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

  function disarmSettingsReset() {
    if (settingsResetTimer) {
      clearTimeout(settingsResetTimer);
      settingsResetTimer = null;
    }
    if (state.settingsResetArmedUntil > 0) {
      state.settingsResetArmedUntil = 0;
      if (state.view === 'settings' && typeof AceLab.renderSettingsView === 'function') {
        AceLab.renderSettingsView();
      }
    }
  }

  function dispatchSettingsPatch(partialPatch) {
    lastSettingsOp = { kind: 'patch', patch: partialPatch };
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
      disarmSettingsReset();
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
    if (v === 'settings' && options.section && VALID_SETTINGS_SECTIONS.has(options.section)) {
      state.settingsSection = options.section;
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
    if (v === 'settings' && options.section && VALID_SETTINGS_SECTIONS.has(options.section)) {
      if (typeof AceLab.scrollToSettingsSection === 'function') {
        AceLab.scrollToSettingsSection(options.section);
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
      if (state.popover && popHost && !popHost.hidden && target !== popHost && !(target && typeof popHost.contains === 'function' && popHost.contains(target))) {
        AceLab.closePopover(false);
      }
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
          disarmSettingsReset();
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
      if (evt.target && evt.target.id === 'settings-reset-all-btn' && state.settingsResetArmedUntil > 0) {
        disarmSettingsReset();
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
      if (evt.target && evt.target.dataset && evt.target.dataset.settingsRetentionField) {
        const field = String(evt.target.dataset.settingsRetentionField || '').trim();
        const meta = SETTINGS_RETENTION_META[field];
        if (!meta) return;
        const curEff = currentRetentionEffective(field);
        const rawText = String(evt.target.value !== undefined ? evt.target.value : '').trim();
        const validInt = /^\d+$/.test(rawText);
        const parsed = validInt ? Number(rawText) : Number.NaN;
        const inRange = validInt && Number.isInteger(parsed) && (
          (meta.allowZero && parsed === 0) || (parsed >= meta.min && parsed <= meta.max)
        );
        if (!inRange) {
          evt.target.value = String(curEff);
          const errMsg = typeof AceLab.t === 'function'
            ? AceLab.t('settings.retention.invalid_range', { min: meta.min, max: meta.max })
            : `Enter a whole number between ${meta.min} and ${meta.max} hours.`;
          showToast(errMsg, true);
          if (typeof AceLab.renderSettingsView === 'function') {
            AceLab.renderSettingsView();
          }
          return;
        }
        evt.target.value = String(parsed);
        if (parsed !== curEff && typeof AceLab.patchSettings === 'function') {
          const patchVal = (!meta.allowZero && parsed === defaultRetentionValue(field)) ? 0 : parsed;
          Promise.resolve(dispatchSettingsPatch({ [field]: patchVal })).catch((err) => showToast((err && err.message) || String(err), true));
        }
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
        AceLab.syncActiveComposerToState();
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
