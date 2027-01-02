'use strict';

(() => {
  /** @type {AceLabTypes.AceLabNamespace} */
  const AceLab = (window.AceLab = window.AceLab || /** @type {any} */ ({}));
  const {
    state, el, esc, showToast, apiFetch, orderedProjects, activeSessionObj,
    isSessionBusy, activeEngineID, engineSupportsSteer, isPhoneViewport
  } = AceLab;

  const VALID_SETTINGS_SECTIONS = new Set(['models', 'providers', 'plugins', 'behavior', 'appearance', 'runtime']);
  const VALID_KNOWLEDGE_SUBTABS = new Set(['proposals', 'facts', 'macros', 'rules']);
  const VALID_NAV_VIEWS = new Set(['sessions', 'chat', 'flow', 'swarm', 'tasks', 'knowledge', 'profiles', 'settings', 'ops']);
  let lastSettingsOp = null;

  /**
   * Normalize a settings section slug (mapping legacy "system" -> "runtime").
   * @param {string | null | undefined} raw
   * @returns {string}
   */
  function normalizeSettingsSection(raw) {
    if (typeof AceLab.normalizeSettingsSection === 'function') {
      return AceLab.normalizeSettingsSection(raw);
    }
    const s = String(raw || '').trim().toLowerCase();
    if (s === 'system') return 'runtime';
    return VALID_SETTINGS_SECTIONS.has(s) ? s : '';
  }

  /**
   * @param {string} name
   * @param {number} [size]
   * @returns {string}
   */
  function ico(name, size) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size) : '';
  }

  /**
   * @param {string} key
   * @param {string} [en]
   * @param {string} [ja]
   * @param {Record<string, any>} [vars]
   * @returns {string}
   */
  function tr(key, en, ja, vars) {
    if (typeof AceLab.tr === 'function') return AceLab.tr(key, en, ja, vars);
    if (typeof AceLab.t === 'function') {
      const val = AceLab.t(key, vars);
      if (val && val !== key) return val;
    }
    return en !== undefined ? en : key;
  }

  /* ------------------------------------------------------------------ *
   * SPA Route & History controller                                      *
   *   #sessions (mobile only; desktop normalizes to #chat)              *
   *   #chat | #chat/<sessionId>                                         *
   *   #flow | #flow/<runId> | #flow/<runId>/<nodeId>[?filter=..]        *
   *   #swarm | #swarm/<runId>                                           *
   *   #tasks | #tasks/<subtab>            (legacy #ops -> #tasks)       *
   *   #knowledge | #knowledge/<subtab>                                  *
   *   #profiles | #profiles/<profileId>[?tab=profiles|plugins]          *
   *   #settings | #settings/<section>     (legacy system -> runtime)    *
   *   Overlay params: ?file=<path>, ?side=1, ?modal=<safe kind>         *
   * ------------------------------------------------------------------ */
  const VALID_TASKS_SUBTABS = new Set(['all', 'enabled', 'disabled', 'cron', 'webhook', 'incidents']);
  const VALID_FLOW_FILTERS = new Set(['all', 'active', 'failed']);
  const SAFE_MODAL_ROUTE_KINDS = new Set(['projects', 'shortcuts', 'search', 'rewind', 'flow-create', 'new-session']);
  const MODAL_ROUTE_TO_KIND = {
    search: 'palette', projects: 'projects', shortcuts: 'shortcuts',
    rewind: 'rewind', 'flow-create': 'flow-create', 'new-session': 'new-session'
  };
  const MODAL_KIND_TO_ROUTE = {
    palette: 'search', projects: 'projects', shortcuts: 'shortcuts',
    rewind: 'rewind', 'flow-create': 'flow-create', 'new-session': 'new-session'
  };

  let isApplyingHistoryNav = false;
  let lastAppliedHash = '';
  let routeApplySeq = 0;
  let missingSwarmFallbackSeq = 0;
  let historyEntrySeq = 0;
  let currentHistoryEntry = null;
  let pendingOverlayPop = null;
  let replaceNextRoutePush = false;
  let deferNavSeq = 0;
  let overlayPopSeq = 0;
  // Grace window for history.back() to emit popstate before we reconcile manually.
  const OVERLAY_POP_FALLBACK_MS = 120;
  const PERSISTED_MODAL_ROUTE_KINDS = new Set([
    'palette', 'search', 'projects', 'shortcuts', 'rewind', 'flow-create', 'new-session'
  ]);
  const VALID_OVERLAY_ROUTE_KINDS = new Set(['modal', 'file', 'side', 'inspector', 'popover']);
  // Explicit allowlist of data-action controls that genuinely change route or open
  // another tracked overlay; any other action (copy/stop/send/toggle) is non-navigating.
  const NAVIGATING_CLICK_ACTIONS = new Set([
    'more-nav-select', 'open-flow', 'open-swarm-view', 'flow-open-session',
    'palette-select-session', 'ctx-open-session', 'open-projects-modal',
    'open-flow-create', 'open-rewind', 'toggle-files', 'toggle-side-session',
    'open-lightbox', 'swarm-select-run', 'open-session-file', 'inspect-flow-node'
  ]);

  function isPersistedModalRoute(kind) {
    const k = String(kind || '').trim().toLowerCase();
    if (!k) return false;
    return PERSISTED_MODAL_ROUTE_KINDS.has(k);
  }

  function buildHistoryEntry(hash, opts) {
    const o = opts && typeof opts === 'object' ? opts : {};
    return {
      aceRoute: true,
      id: ++historyEntrySeq,
      hash: String(hash || ''),
      overlayKind: o.overlayKind || null,
      modalKind: o.modalKind || null,
      ephemeral: Boolean(o.ephemeral),
      baseHash: typeof o.baseHash === 'string' ? o.baseHash : null
    };
  }

  function entryFromEventState(evState, raw) {
    if (evState && typeof evState === 'object' && evState.aceRoute === true) {
      const idNum = Number(evState.id);
      return {
        aceRoute: true,
        id: Number.isFinite(idNum) && idNum > 0 ? idNum : ++historyEntrySeq,
        hash: typeof evState.hash === 'string' ? evState.hash : String(raw || ''),
        overlayKind: evState.overlayKind || null,
        modalKind: evState.modalKind || null,
        ephemeral: Boolean(evState.ephemeral),
        baseHash: typeof evState.baseHash === 'string' ? evState.baseHash : null
      };
    }
    return {
      aceRoute: true,
      id: ++historyEntrySeq,
      hash: String(raw || ''),
      overlayKind: null,
      modalKind: null,
      ephemeral: false,
      baseHash: null
    };
  }

  function readEventState(evt) {
    try {
      const fromEvent = evt && typeof evt === 'object' && evt.state && typeof evt.state === 'object' ? evt.state : null;
      if (fromEvent) return fromEvent;
      if (typeof window !== 'undefined' && window && window.history && window.history.state && typeof window.history.state === 'object') {
        return window.history.state;
      }
    } catch (err) {
      return null;
    }
    return null;
  }

  function currentRawHash() {
    try {
      if (typeof window !== 'undefined' && window && window.location && typeof window.location.hash === 'string') {
        return window.location.hash.trim();
      }
    } catch (err) {
      return '';
    }
    return '';
  }

  function emptyRoute() {
    return {
      view: 'chat', sessionId: null, runId: null, nodeId: null, subtab: null, section: null,
      profileId: null, filter: null, tab: null, file: null, side: false, modal: null, explicit: false
    };
  }

  function decodeRouteSegment(raw) {
    const s = String(raw === undefined || raw === null ? '' : raw).trim();
    if (!s) return '';
    try {
      return decodeURIComponent(s);
    } catch (err) {
      return s;
    }
  }

  function encodeRouteSegment(raw) {
    return encodeURIComponent(String(raw === undefined || raw === null ? '' : raw).trim());
  }

  function parseRouteQuery(queryStr) {
    const out = { filter: null, tab: null, file: null, side: false, modal: null };
    const parts = String(queryStr || '').split('&');
    for (let i = 0; i < parts.length; i++) {
      const part = parts[i];
      if (!part) continue;
      const eq = part.indexOf('=');
      const rawKey = eq < 0 ? part : part.slice(0, eq);
      const rawVal = eq < 0 ? '' : part.slice(eq + 1);
      const key = decodeRouteSegment(rawKey).toLowerCase();
      const val = decodeRouteSegment(rawVal);
      if (key === 'filter') {
        const f = val.toLowerCase();
        if (VALID_FLOW_FILTERS.has(f)) out.filter = f;
      } else if (key === 'tab') {
        const t = val.toLowerCase();
        if (t === 'plugins' || t === 'engines') out.tab = 'plugins';
        else if (t === 'profiles') out.tab = 'profiles';
      } else if (key === 'file') {
        if (val) out.file = val;
      } else if (key === 'side') {
        out.side = val === '1' || val === 'true';
      } else if (key === 'modal') {
        const m = val.toLowerCase();
        if (SAFE_MODAL_ROUTE_KINDS.has(m)) out.modal = m;
      }
    }
    return out;
  }

  function parseRouteFromHash(rawHash) {
    const route = emptyRoute();
    const raw = String(rawHash === undefined || rawHash === null ? currentRawHash() : rawHash).trim();
    if (!raw) return route;
    let body = raw.charAt(0) === '#' ? raw.slice(1) : raw;
    let queryStr = '';
    const qi = body.indexOf('?');
    if (qi >= 0) {
      queryStr = body.slice(qi + 1);
      body = body.slice(0, qi);
    }
    body = body.replace(/\/+$/, '');
    if (!body) return route;
    const segs = body.split('/').filter(Boolean).map(decodeRouteSegment);
    const head = String(segs[0] || '').toLowerCase();
    const view = head === 'ops' ? 'tasks' : head;
    if (!VALID_NAV_VIEWS.has(view)) return route;
    route.explicit = true;
    const arg1 = segs[1] || null;
    const arg2 = segs[2] || null;
    if (view === 'sessions') {
      route.view = isPhoneViewport() ? 'sessions' : 'chat';
    } else if (view === 'chat') {
      route.view = 'chat';
      if (arg1) route.sessionId = arg1;
    } else if (view === 'flow') {
      route.view = 'flow';
      if (arg1) route.runId = arg1;
      if (arg2) route.nodeId = arg2;
    } else if (view === 'swarm') {
      route.view = 'swarm';
      if (arg1) route.runId = arg1;
    } else if (view === 'tasks') {
      route.view = 'tasks';
      const st = String(arg1 || '').toLowerCase();
      if (VALID_TASKS_SUBTABS.has(st) && st !== 'all') route.subtab = st;
    } else if (view === 'knowledge') {
      route.view = 'knowledge';
      const st = String(arg1 || '').toLowerCase();
      // Unknown knowledge subtabs are invalid deep links: fall back to the default chat route.
      if (arg1 && !VALID_KNOWLEDGE_SUBTABS.has(st)) return emptyRoute();
      route.subtab = VALID_KNOWLEDGE_SUBTABS.has(st) ? st : 'proposals';
    } else if (view === 'profiles') {
      route.view = 'profiles';
      if (arg1) route.profileId = arg1;
    } else if (view === 'settings') {
      route.view = 'settings';
      route.section = arg1 ? normalizeSettingsSection(arg1) : null;
    } else {
      route.view = view;
    }
    const q = parseRouteQuery(queryStr);
    if (q.filter) route.filter = q.filter;
    if (q.tab) route.tab = q.tab;
    if (q.file) route.file = q.file;
    route.side = Boolean(q.side);
    route.modal = q.modal || null;
    return route;
  }

  function buildRouteHash(route) {
    const r = route && typeof route === 'object' ? route : {};
    let view = String(r.view || 'chat').toLowerCase();
    if (view === 'ops') view = 'tasks';
    if (!VALID_NAV_VIEWS.has(view)) view = 'chat';
    if (view === 'sessions' && !isPhoneViewport()) view = 'chat';
    let head = `#${view}`;
    if (view === 'chat') {
      if (r.sessionId) head = `#chat/${encodeRouteSegment(r.sessionId)}`;
    } else if (view === 'flow') {
      if (r.runId) {
        head = r.nodeId
          ? `#flow/${encodeRouteSegment(r.runId)}/${encodeRouteSegment(r.nodeId)}`
          : `#flow/${encodeRouteSegment(r.runId)}`;
      }
    } else if (view === 'swarm') {
      if (r.runId) head = `#swarm/${encodeRouteSegment(r.runId)}`;
    } else if (view === 'tasks') {
      const st = String(r.subtab || '').toLowerCase();
      if (VALID_TASKS_SUBTABS.has(st) && st !== 'all') head = `#tasks/${encodeRouteSegment(st)}`;
    } else if (view === 'knowledge') {
      const st = String(r.subtab || '').toLowerCase();
      head = `#knowledge/${encodeRouteSegment(VALID_KNOWLEDGE_SUBTABS.has(st) ? st : 'proposals')}`;
    } else if (view === 'profiles') {
      if (r.profileId) head = `#profiles/${encodeRouteSegment(r.profileId)}`;
    } else if (view === 'settings') {
      const sec = normalizeSettingsSection(r.section);
      if (sec && VALID_SETTINGS_SECTIONS.has(sec)) head = `#settings/${encodeRouteSegment(sec)}`;
    }
    const params = [];
    if (view === 'flow') {
      const f = String(r.filter || '').toLowerCase();
      if (f === 'active' || f === 'failed') params.push(`filter=${f}`);
    }
    if (view === 'profiles' && String(r.tab || '').toLowerCase() === 'plugins') params.push('tab=plugins');
    if (r.file) params.push(`file=${encodeRouteSegment(r.file)}`);
    if (r.side) params.push('side=1');
    const modalParam = String(r.modal || '').toLowerCase();
    if (modalParam && SAFE_MODAL_ROUTE_KINDS.has(modalParam)) params.push(`modal=${modalParam}`);
    return params.length > 0 ? `${head}?${params.join('&')}` : head;
  }

  function routeFromState() {
    const r = emptyRoute();
    const view = state.view === 'ops' ? 'tasks' : (VALID_NAV_VIEWS.has(String(state.view || '')) ? String(state.view) : 'chat');
    r.view = view;
    r.explicit = true;
    if (view === 'chat') {
      r.sessionId = state.routeSessionId || null;
    } else if (view === 'flow') {
      r.runId = state.focusedRunId || state.selectedRunId || null;
      if (r.runId && state.selectedNodeId) r.nodeId = state.selectedNodeId;
      const f = String(state.flowStatusFilter || 'all').toLowerCase();
      if (f === 'active' || f === 'failed') r.filter = f;
    } else if (view === 'swarm') {
      r.runId = state.currentSwarmId || (state.currentSwarm && state.currentSwarm.id) || null;
    } else if (view === 'tasks') {
      const st = String(state.tasksFilter || 'all').toLowerCase();
      if (VALID_TASKS_SUBTABS.has(st) && st !== 'all') r.subtab = st;
    } else if (view === 'knowledge') {
      const st = String(state.knowledgeSubtab || '').toLowerCase();
      r.subtab = VALID_KNOWLEDGE_SUBTABS.has(st) ? st : 'proposals';
    } else if (view === 'profiles') {
      r.profileId = state.selectedProfileId || null;
      if (state.profilesSubtab === 'engines') r.tab = 'plugins';
    } else if (view === 'settings') {
      r.section = state.routeSettingsSection || null;
    }
    if (state.filePanelOpen && state.fileCurrent && state.fileCurrent.path) {
      r.file = String(state.fileCurrent.path);
    }
    if (state.sideSessionOpen) r.side = true;
    const modalParam = MODAL_KIND_TO_ROUTE[state.modalKind] || null;
    if (modalParam) r.modal = modalParam;
    return r;
  }

  function cancelPendingOverlayPop() {
    if (!pendingOverlayPop) return;
    const timer = pendingOverlayPop.timer;
    pendingOverlayPop = null;
    if (timer && typeof clearTimeout === 'function') {
      try { clearTimeout(timer); } catch (err) { /* ignore timer restrictions */ }
    }
  }

  // If a deferred overlay close never receives its follow-up navigation, reconcile
  // the address bar so neither replaceNextRoutePush nor ?modal= can ever stick.
  // An unconsumed ephemeral entry (e.g. a mobile popover closed by an outside tap on
  // a non-navigating control) is restored and popped via history.back() instead of
  // being replaceState'd into a ghost base entry.
  function scheduleDeferredOverlayReconcile(overlayKind, seq, deferredEntry) {
    Promise.resolve().then(() => {
      if (deferNavSeq !== seq) return;
      if (!replaceNextRoutePush) return;
      replaceNextRoutePush = false;
      if (isApplyingHistoryNav || pendingOverlayPop) return;
      if (
        deferredEntry &&
        deferredEntry.ephemeral === true &&
        typeof deferredEntry.baseHash === 'string' &&
        deferredEntry.baseHash === buildRouteHash(routeFromState())
      ) {
        currentHistoryEntry = deferredEntry;
        closeOverlayRoute(overlayKind, { replaceOnly: false });
        return;
      }
      closeOverlayRoute(overlayKind, { replaceOnly: true });
    });
  }

  function syncRoute(opts) {
    const options = opts && typeof opts === 'object' ? opts : {};
    if (options.skipHash || isApplyingHistoryNav) return currentRawHash();
    const routeState = routeFromState();
    if (options.view && VALID_NAV_VIEWS.has(String(options.view))) routeState.view = String(options.view);
    const hasOpt = (key) => Object.prototype.hasOwnProperty.call(options, key);
    if (hasOpt('sessionId')) routeState.sessionId = options.sessionId ? String(options.sessionId) : null;
    if (hasOpt('runId')) routeState.runId = options.runId ? String(options.runId) : null;
    if (hasOpt('nodeId')) routeState.nodeId = options.nodeId ? String(options.nodeId) : null;
    if (hasOpt('subtab')) routeState.subtab = options.subtab ? String(options.subtab) : null;
    if (hasOpt('section')) routeState.section = options.section ? String(options.section) : null;
    if (hasOpt('profileId')) routeState.profileId = options.profileId ? String(options.profileId) : null;
    if (hasOpt('filter')) routeState.filter = options.filter ? String(options.filter).toLowerCase() : null;
    if (hasOpt('tab')) routeState.tab = options.tab ? String(options.tab).toLowerCase() : null;
    if (hasOpt('file')) routeState.file = options.file ? String(options.file) : null;
    if (hasOpt('side')) routeState.side = Boolean(options.side);
    if (hasOpt('modal')) {
      const rawModal = options.modal === null || options.modal === undefined ? '' : String(options.modal).trim().toLowerCase();
      const mapped = rawModal ? String(MODAL_KIND_TO_ROUTE[rawModal] || rawModal).toLowerCase() : '';
      routeState.modal = mapped && SAFE_MODAL_ROUTE_KINDS.has(mapped) ? mapped : null;
    }
    const nextHash = buildRouteHash(routeState);
    const curHash = currentRawHash();
    // Skip only when the address bar and the recorded route already agree;
    // during boot/hash normalization lastAppliedHash is still empty so the
    // browser history entry is written even though location.hash matches.
    if (nextHash === curHash && lastAppliedHash === nextHash) {
      if (replaceNextRoutePush && options.push === true && options.replace !== true) replaceNextRoutePush = false;
      return nextHash;
    }
    syncDocumentTitle();
    try {
      if (typeof window === 'undefined' || !window || !window.history) return nextHash;
      const hist = window.history;
      let wantPush = options.push === true && options.replace !== true;
      if (wantPush && replaceNextRoutePush) {
        // A just-closed overlay asked the next navigation to replace its entry in place.
        wantPush = false;
        replaceNextRoutePush = false;
      }
      const entry = buildHistoryEntry(nextHash, {
        overlayKind: hasOpt('overlayKind') ? options.overlayKind : null,
        modalKind: hasOpt('modalKind') ? options.modalKind : null,
        baseHash: hasOpt('baseHash') ? options.baseHash : null
      });
      // Any fresh history write supersedes a pending overlay pop: a stale popstate
      // must never swallow this newer navigation.
      cancelPendingOverlayPop();
      if (wantPush && typeof hist.pushState === 'function') {
        hist.pushState(entry, '', nextHash);
      } else if (typeof hist.replaceState === 'function') {
        hist.replaceState(entry, '', nextHash);
      } else if (typeof hist.pushState === 'function') {
        hist.pushState(entry, '', nextHash);
      } else {
        return nextHash;
      }
      currentHistoryEntry = entry;
      lastAppliedHash = nextHash;
    } catch (err) {
      // Ignore history restrictions in headless or restricted environments.
    }
    return nextHash;
  }

  function pushOverlayRoute(kind, opts) {
    const overlayKind = String(kind || '');
    if (!VALID_OVERLAY_ROUTE_KINDS.has(overlayKind)) return;
    const options = opts && typeof opts === 'object' ? opts : {};
    if (isApplyingHistoryNav || options.fromPopState === true || options.skipHistory === true) return;
    const curHash = currentRawHash();
    const modalKind = options.modalKind ? String(options.modalKind) : null;
    const ephemeral = options.ephemeral === true || overlayKind === 'popover';
    if (ephemeral) {
      const prev = currentHistoryEntry;
      if (
        prev &&
        prev.aceRoute &&
        prev.ephemeral &&
        prev.overlayKind === overlayKind &&
        (prev.modalKind || null) === modalKind &&
        prev.hash === curHash
      ) {
        return;
      }
      try {
        if (typeof window === 'undefined' || !window || !window.history) return;
        const hist = window.history;
        const consumingDefer = replaceNextRoutePush && !isApplyingHistoryNav;
        const replacingEntry = Boolean(
          consumingDefer ||
          (prev && prev.aceRoute && prev.ephemeral && prev.overlayKind === overlayKind && prev.hash === curHash)
        );
        if (replacingEntry && typeof hist.replaceState !== 'function' && typeof hist.pushState !== 'function') return;
        if (!replacingEntry && typeof hist.pushState !== 'function') return;
        let entryHash = curHash;
        let baseHash = (prev && prev.aceRoute && prev.ephemeral && prev.baseHash) ? prev.baseHash : curHash;
        if (consumingDefer) {
          // A deferred overlay close left its params in the URL: rewrite the entry we
          // are replacing to the clean canonical route so ?modal= never lingers.
          replaceNextRoutePush = false;
          const clean = buildRouteHash(routeFromState());
          entryHash = clean;
          baseHash = clean;
        }
        cancelPendingOverlayPop();
        const entry = buildHistoryEntry(entryHash, {
          overlayKind,
          modalKind,
          ephemeral: true,
          baseHash
        });
        // Ephemeral overlays keep the URL hash unchanged so reload never restores
        // a broken lightbox/popover, yet Browser Back still closes them cleanly.
        if (replacingEntry && typeof hist.replaceState === 'function') {
          hist.replaceState(entry, '', entryHash);
        } else {
          hist.pushState(entry, '', entryHash);
        }
        currentHistoryEntry = entry;
      } catch (err) {
        // Ignore history restrictions in headless or restricted environments.
      }
      return;
    }
    const patch = {};
    if (overlayKind === 'modal' && modalKind) patch.modal = modalKind;
    if (overlayKind === 'file') {
      patch.file = options.file !== undefined
        ? options.file
        : (state.fileCurrent && state.fileCurrent.path ? String(state.fileCurrent.path) : null);
    }
    if (overlayKind === 'side') {
      patch.side = options.side !== undefined ? Boolean(options.side) : true;
    }
    if (overlayKind === 'inspector') {
      if (options.runId !== undefined) patch.runId = options.runId;
      if (options.nodeId !== undefined) patch.nodeId = options.nodeId;
    }
    if (options.patch && typeof options.patch === 'object') Object.assign(patch, options.patch);
    // Switching between overlays of the same kind (palette -> projects, file A -> file B,
    // node-1 -> node-2) must replace the existing overlay entry in place while preserving
    // the original non-overlay baseHash, so closing lands on the clean base URL.
    const prevEntry = currentHistoryEntry;
    const replacingSameKind = Boolean(
      prevEntry && prevEntry.aceRoute && prevEntry.overlayKind === overlayKind && prevEntry.hash === curHash
    );
    const baseHash = replacingSameKind && typeof prevEntry.baseHash === 'string' && prevEntry.baseHash
      ? prevEntry.baseHash
      : curHash;
    syncRoute(Object.assign({
      push: !replacingSameKind,
      replace: replacingSameKind,
      overlayKind,
      modalKind,
      baseHash
    }, patch));
  }

  function closeOverlayRoute(kind, opts) {
    const overlayKind = String(kind || '');
    const options = opts && typeof opts === 'object' ? opts : {};
    if (isApplyingHistoryNav || options.fromPopState === true || options.skipHistory === true) return;
    if (options.deferNav === true) {
      // The caller is immediately navigating to another route: mark the next push so it
      // replaces this overlay entry in place instead of stacking a ghost entry.
      const seq = ++deferNavSeq;
      replaceNextRoutePush = true;
      const curDeferred = currentHistoryEntry;
      const deferredEntry = (curDeferred && curDeferred.aceRoute && curDeferred.overlayKind === overlayKind)
        ? Object.assign({}, curDeferred)
        : null;
      if (curDeferred && curDeferred.aceRoute) {
        curDeferred.overlayKind = null;
        curDeferred.modalKind = null;
        curDeferred.ephemeral = false;
        curDeferred.baseHash = null;
      }
      scheduleDeferredOverlayReconcile(overlayKind, seq, deferredEntry);
      return;
    }
    const cur = currentHistoryEntry;
    // Only pop when history.back() is guaranteed to land on the exact post-close
    // clean URL; otherwise replace in place so URL and state can never diverge.
    const cleanHash = buildRouteHash(routeFromState());
    const hist = (typeof window !== 'undefined' && window && window.history) ? window.history : null;
    const histLen = hist && typeof hist.length === 'number' ? hist.length : null;
    const canBack = Boolean(
      cur && cur.aceRoute && options.replaceOnly !== true &&
      cur.overlayKind === overlayKind &&
      typeof cur.baseHash === 'string' && cur.baseHash === cleanHash &&
      hist && typeof hist.back === 'function' &&
      histLen !== 1
    );
    if (canBack) {
      const targetHash = cur.baseHash;
      const popSeq = ++overlayPopSeq;
      cancelPendingOverlayPop();
      pendingOverlayPop = {
        popSeq,
        targetHash,
        overlayKind,
        modalKind: cur.modalKind || null,
        timer: null
      };
      if (typeof setTimeout === 'function') {
        try {
          pendingOverlayPop.timer = setTimeout(() => {
            if (!pendingOverlayPop || pendingOverlayPop.popSeq !== popSeq) return;
            cancelPendingOverlayPop();
            if (isApplyingHistoryNav) return;
            syncRoute({ replace: true, ...(overlayKind === 'modal' ? { modal: null } : {}) });
          }, OVERLAY_POP_FALLBACK_MS);
        } catch (err) {
          // Ignore timer restrictions; history.back() still runs below.
        }
      }
      currentHistoryEntry = {
        aceRoute: true,
        id: cur.id - 1,
        hash: targetHash,
        overlayKind: null,
        modalKind: null,
        ephemeral: false,
        baseHash: null
      };
      try {
        window.history.back();
      } catch (err) {
        cancelPendingOverlayPop();
        syncRoute({ replace: true, ...(overlayKind === 'modal' ? { modal: null } : {}) });
      }
      return;
    }
    cancelPendingOverlayPop();
    syncRoute({ replace: true, ...(overlayKind === 'modal' ? { modal: null } : {}) });
  }

  function syncDocumentTitle() {
    try {
      if (typeof document === 'undefined' || !document) return;
      const base = 'Ace Lab';
      const view = String(state.view || 'chat');
      let label = '';
      if (view === 'sessions') {
        label = tr('nav.sessions', 'Sessions', 'セッション');
      } else if (view === 'chat') {
        const sess = typeof activeSessionObj === 'function' ? activeSessionObj() : (state.currentSession || null);
        const sessTitle = sess && sess.title ? String(sess.title).trim() : '';
        if (sessTitle) label = sessTitle;
        else if (state.draft) label = tr('chat.new_draft', 'New draft', '新しい下書き');
        else label = tr('nav.chat', 'Chat', 'チャット');
      } else if (view === 'flow') {
        const runId = state.focusedRunId || state.selectedRunId || state.currentFlowId || '';
        const run = (runId && state.flowsByID && state.flowsByID[runId]) ||
          (state.currentFlow && state.currentFlow.title ? state.currentFlow : null);
        const runTitle = run && run.title ? String(run.title).trim() : '';
        const flowLabel = tr('nav.flow_dag', 'Flow DAG', 'Flow DAG');
        label = runTitle ? `${runTitle} · ${flowLabel}` : flowLabel;
      } else if (view === 'swarm') {
        const swarmTitle = state.currentSwarm && state.currentSwarm.title ? String(state.currentSwarm.title).trim() : '';
        const swarmLabel = tr('nav.swarm', 'Swarm', 'スウォーム');
        label = swarmTitle ? `${swarmTitle} · ${swarmLabel}` : swarmLabel;
      } else if (view === 'tasks') {
        label = tr('nav.scheduled_tasks', 'Scheduled Tasks', '定期タスク');
      } else if (view === 'knowledge') {
        label = tr('nav.knowledge', 'Knowledge', 'ナレッジ');
      } else if (view === 'profiles') {
        const profileLabel = tr('nav.profiles', 'Profiles', 'プロファイル');
        const pd = state.profilesData;
        const list = pd && Array.isArray(pd.profiles) ? pd.profiles : [];
        const sel = state.selectedProfileId ? list.find((p) => p && p.profile_id === state.selectedProfileId) : null;
        const profName = sel ? String(sel.name || sel.display_name || sel.profile_id || '').trim() : '';
        label = profName ? `${profName} · ${profileLabel}` : profileLabel;
      } else if (view === 'settings') {
        label = tr('nav.settings', 'Settings', '設定');
      } else {
        label = tr('nav.chat', 'Chat', 'チャット');
      }
      document.title = label ? `${label} · ${base}` : base;
    } catch (err) {
      // Ignore document environments without title support.
    }
  }

  function applyRouteOverlays(route) {
    // Fail closed while the 401 auth gate is active: login replays pendingBootRoute.
    if (state.authRequired) return;
    const wantModal = route.modal ? (MODAL_ROUTE_TO_KIND[route.modal] || null) : null;
    const resolvedKind = (wantModal && AceLab.modals && AceLab.modals[wantModal]) ? wantModal : null;
    if (resolvedKind) {
      if (state.modalKind !== resolvedKind && typeof AceLab.openModal === 'function') {
        Promise.resolve(AceLab.openModal(resolvedKind, { fromPopState: true })).catch(() => {});
      }
    } else if (state.modalKind && !(state.authRequired && state.modalKind === 'auth')) {
      if (typeof AceLab.closeModal === 'function') AceLab.closeModal({ fromPopState: true });
    }
    if (route.file) {
      const curPath = state.fileCurrent && state.fileCurrent.path ? String(state.fileCurrent.path) : '';
      if ((!state.filePanelOpen || curPath !== String(route.file)) && typeof AceLab.openSessionFile === 'function') {
        Promise.resolve(AceLab.openSessionFile(route.file, 0, 0, { fromPopState: true })).catch(() => {});
      }
    } else if (state.filePanelOpen) {
      if (typeof AceLab.closeFileDrawer === 'function') {
        AceLab.closeFileDrawer({ fromPopState: true });
      } else {
        state.filePanelOpen = false;
        if (typeof AceLab.renderFileDrawer === 'function') AceLab.renderFileDrawer();
      }
    }
    if (route.side) {
      if (!state.sideSessionOpen && typeof AceLab.openSideSession === 'function') {
        AceLab.openSideSession({ fromPopState: true });
      }
    } else if (state.sideSessionOpen && typeof AceLab.closeSideSession === 'function') {
      AceLab.closeSideSession({ fromPopState: true });
    }
  }

  function applyRoute(route, opts) {
    const options = opts && typeof opts === 'object' ? opts : {};
    if (!route) return;
    const routeSeq = ++routeApplySeq;
    if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
    const view = VALID_NAV_VIEWS.has(route.view) ? route.view : 'chat';
    if (view === 'flow') {
      const f = String(route.filter || 'all').toLowerCase();
      state.flowStatusFilter = (f === 'active' || f === 'failed') ? f : 'all';
      if (route.runId) {
        state.pendingOpenFlowRunId = route.runId;
        state.focusedRunId = route.runId;
        state.currentFlowId = route.runId;
      } else {
        state.pendingOpenFlowRunId = null;
        state.focusedRunId = null;
      }
      state.selectedNodeId = route.nodeId || null;
      state.selectedRunId = route.nodeId ? (route.runId || null) : null;
      state.flowInspectorDetail = null;
      state.flowInspectorLoading = false;
    }
    if (view === 'settings') state.routeSettingsSection = route.section || null;
    else if (view === 'chat') {
      const knownSession = route.sessionId && typeof AceLab.findSessionByID === 'function' ? AceLab.findSessionByID(route.sessionId) : null;
      const hasLoadedSessions = typeof AceLab.allSessionsFlat === 'function' && AceLab.allSessionsFlat().length > 0;
      const missingDeepLink = Boolean(
        route.sessionId && hasLoadedSessions && !knownSession &&
        String(route.sessionId) !== String(state.currentSessionId || '')
      );
      const chatSessionId = (route.sessionId && hasLoadedSessions && !knownSession)
        ? (state.currentSessionId || null)
        : (route.sessionId || null);
      state.routeSessionId = chatSessionId;
      if (missingDeepLink) {
        const all = typeof AceLab.allSessionsFlat === 'function' ? AceLab.allSessionsFlat() : [];
        const curSid = state.currentSessionId ? String(state.currentSessionId) : '';
        const fallback = curSid
          ? { id: curSid }
          : (all.find((s) => s && s.id && String(s.id) !== String(route.sessionId)) || null);
        state.routeSessionId = fallback ? String(fallback.id) : state.routeSessionId;
        showToast(tr(
          'route.session_missing_toast',
          'That session is no longer available — opened the most recent one instead.',
          'そのセッションは見つかりません。最新のセッションを開きました。'
        ), true);
        if (state.routeSessionId && state.routeSessionId !== state.currentSessionId && typeof AceLab.selectSession === 'function') {
          Promise.resolve(AceLab.selectSession(state.routeSessionId, { fromPopState: true, skipHistory: true })).catch(() => {});
        }
      }
    }
    else if (view === 'profiles') state.profilesSubtab = route.tab === 'plugins' ? 'engines' : 'profiles';
    let swarmRouteId = view === 'swarm' ? (route.runId || null) : null;
    if (view === 'swarm' && swarmRouteId) {
      const swarms = Array.isArray(state.swarms) ? state.swarms : [];
      const knownSwarm = swarms.some((r) => r && r.id === swarmRouteId) || Boolean(state.swarmsByID && state.swarmsByID[swarmRouteId]);
      if (swarms.length > 0 && !knownSwarm) {
        const fallback = swarms.find((r) => r && r.id) || null;
        swarmRouteId = fallback ? fallback.id : null;
        state.currentSwarmId = swarmRouteId;
        state.currentSwarm = fallback ? (state.swarmsByID[fallback.id] || fallback) : null;
        showToast(tr(
          'route.swarm_missing_toast',
          'That swarm run is no longer available — opened the most recent one instead.',
          'そのスウォーム実行は見つかりません。最新の実行を開きました。'
        ), true);
      }
    }
    switchView(view, {
      fromPopState: Boolean(options.fromPopState),
      skipHash: true,
      section: view === 'settings' ? (route.section || null) : null,
      subtab: view === 'knowledge' ? (route.subtab || null) : null,
      profileId: view === 'profiles' ? (route.profileId || null) : null,
      swarmId: view === 'swarm' ? swarmRouteId : null,
      tasksFilter: view === 'tasks' ? (route.subtab || 'all') : null
    });
    if (view === 'swarm' && swarmRouteId && typeof AceLab.loadSwarmDetail === 'function') {
      const showMissingSwarmToast = () => showToast(tr(
        'route.swarm_missing_toast',
        'That swarm run is no longer available — opened the most recent one instead.',
        'そのスウォーム実行は見つかりません。最新の実行を開きました。'
      ), true);
      const onSwarmRoute = () => routeSeq === routeApplySeq && state.view === 'swarm';
      const fallbackMissingSwarm = () => {
        if (!onSwarmRoute() || state.currentSwarmId !== swarmRouteId) return;
        showMissingSwarmToast();
        applyMissingSwarmFallback(swarmRouteId);
      };
      Promise.resolve(AceLab.loadSwarmDetail(swarmRouteId)).catch((err) => {
        // Stale or navigated-away settle: never toast, mutate state, or rewrite the URL.
        if (!onSwarmRoute() || state.currentSwarmId !== swarmRouteId) return;
        const status = Number(err && err.status);
        const message = String((err && err.message) || '');
        if (status === 404 || /not\s*found/i.test(message)) {
          fallbackMissingSwarm();
          return;
        }
        // Transient 5xx/network failure: only fall back when a refreshed list truly lacks the run.
        if (typeof AceLab.loadSwarms !== 'function') return;
        Promise.resolve(AceLab.loadSwarms()).then(() => {
          if (!onSwarmRoute()) return;
          const runs = Array.isArray(state.swarms) ? state.swarms : [];
          if (runs.some((r) => r && r.id === swarmRouteId)) return;
          if (state.currentSwarmId === swarmRouteId) {
            fallbackMissingSwarm();
            return;
          }
          // loadSwarms already selected the same fallback for a genuinely missing run: toast only.
          const fallback = pickSwarmFallback(swarmRouteId);
          const curId = state.currentSwarmId ? String(state.currentSwarmId) : '';
          if (fallback && curId === String(fallback.id)) showMissingSwarmToast();
        }).catch(() => {});
      });
    }
    if (view === 'flow' && route.runId && typeof AceLab.loadFlow === 'function') {
      const onFlowRoute = () => routeSeq === routeApplySeq && state.view === 'flow';
      Promise.resolve(AceLab.loadFlow(route.runId)).then(() => {
        if (!onFlowRoute()) return;
        if (route.nodeId && typeof AceLab.hydrateSelectedFlowNode === 'function') AceLab.hydrateSelectedFlowNode();
        if (typeof AceLab.panToFlowRun === 'function') AceLab.panToFlowRun(route.runId);
      }).catch((err) => {
        if (!onFlowRoute()) return;
        const status = Number(err && err.status);
        const message = String((err && err.message) || '');
        if (status !== 404 && !/not\s*found/i.test(message)) return;
        state.pendingOpenFlowRunId = null;
        state.focusedRunId = null;
        state.currentFlowId = null;
        state.selectedRunId = null;
        state.selectedNodeId = null;
        showToast(tr(
          'route.flow_missing_toast',
          'That flow run is no longer available.',
          'そのフロー実行は見つかりません。'
        ), true);
        if (typeof AceLab.renderFlowView === 'function') AceLab.renderFlowView();
        syncRoute({ view: 'flow', runId: null, nodeId: null, replace: true });
      });
    }
    const chatRouteSid = view === 'chat' ? (state.routeSessionId || null) : null;
    if (view === 'chat' && chatRouteSid && chatRouteSid !== state.currentSessionId && typeof AceLab.selectSession === 'function') {
      const onChatRoute = () => routeSeq === routeApplySeq && state.view === 'chat';
      Promise.resolve(AceLab.selectSession(chatRouteSid, { fromPopState: true, skipHistory: true })).catch(() => {
        if (!onChatRoute()) return;
        showToast(tr(
          'route.session_missing_toast',
          'That session is no longer available — opened the most recent one instead.',
          'そのセッションは見つかりません。最新のセッションを開きました。'
        ), true);
        const all = typeof AceLab.allSessionsFlat === 'function' ? AceLab.allSessionsFlat() : [];
        const fallback = all.find((s) => s && s.id && String(s.id) !== String(chatRouteSid)) || null;
        state.routeSessionId = fallback ? String(fallback.id) : null;
        if (state.routeSessionId) {
          Promise.resolve(AceLab.selectSession(state.routeSessionId, { fromPopState: true, skipHistory: true }))
            .catch(() => {})
            .then(() => {
              if (!onChatRoute()) return;
              state.routeSessionId = state.currentSessionId || state.routeSessionId;
              syncRoute({ view: 'chat', sessionId: state.routeSessionId, replace: true });
            });
        } else {
          syncRoute({ view: 'chat', sessionId: null, replace: true });
        }
      });
    } else if (view === 'chat' && route.sessionId && state.routeSessionId !== route.sessionId && state.routeSessionId) {
      // Missing deep-link session already recovered to a live fallback: replace the URL.
      const onChatRoute = () => routeSeq === routeApplySeq && state.view === 'chat';
      Promise.resolve().then(() => {
        if (!onChatRoute()) return;
        syncRoute({ view: 'chat', sessionId: state.routeSessionId, replace: true });
      });
    }
    applyRouteOverlays(route);
  }

  function pickSwarmFallback(missingId) {
    const runs = (Array.isArray(state.swarms) ? state.swarms : [])
      .filter((r) => r && r.id && String(r.id) !== String(missingId || ''));
    return runs.length > 0 ? runs[0] : null;
  }

  function applyMissingSwarmFallback(missingId) {
    const seq = ++missingSwarmFallbackSeq;
    const finish = (fb) => {
      const nextId = fb && fb.id ? String(fb.id) : null;
      state.currentSwarmId = nextId;
      state.currentSwarm = fb || null;
      if (nextId && typeof AceLab.loadSwarmDetail === 'function') {
        Promise.resolve(AceLab.loadSwarmDetail(nextId)).catch(() => {});
      }
      if (typeof AceLab.renderSwarmView === 'function') AceLab.renderSwarmView();
      syncRoute({ view: 'swarm', runId: nextId, replace: true });
    };
    const fbNow = pickSwarmFallback(missingId);
    if (fbNow) { finish(fbNow); return; }
    if (typeof AceLab.loadSwarms === 'function') {
      const stale = () => seq !== missingSwarmFallbackSeq || state.view !== 'swarm';
      Promise.resolve(AceLab.loadSwarms()).then(() => {
        if (stale()) return;
        finish(pickSwarmFallback(missingId));
      }).catch(() => {
        if (stale()) return;
        finish(null);
      });
      return;
    }
    finish(null);
  }

  // Legacy deep-link matcher kept as a thin wrapper over parseRouteFromHash;
  // older docs/tests still reference the boot-view helper name and sub-route pattern.
  const LEGACY_BOOT_HASH_RE = /^#?(chat|flow|swarm|tasks|knowledge(?:\/(proposals|facts|macros|rules))?|profiles|settings|ops)(?:\/|\?|$)/;

  function parseBootViewFromHash(rawHash) {
    const raw = String(rawHash === undefined || rawHash === null ? currentRawHash() : rawHash).trim();
    const route = parseRouteFromHash(raw);
    if (LEGACY_BOOT_HASH_RE.test(raw)) route.explicit = true;
    return route;
  }

  function handlePopState(evt) {
    if (isApplyingHistoryNav) return;
    const raw = currentRawHash();
    const evState = readEventState(evt);
    const route = parseRouteFromHash(raw);
    // Fail closed behind the 401 auth gate: remember the navigated route so login
    // replays it instead of clobbering the auth modal or navigating views.
    if (state.authRequired) {
      state.pendingBootRoute = route;
      return;
    }
    // Overlay close via history.back(): the base entry is already restored, so never
    // re-run applyRoute (no wasted refetch or scroll jump).
    if (pendingOverlayPop) {
      const target = String(pendingOverlayPop.targetHash || '');
      const matchesBase = raw === target || (raw === '' && target === '#chat') || (raw === '#chat' && target === '');
      cancelPendingOverlayPop();
      if (matchesBase) {
        lastAppliedHash = raw;
        if (evState && evState.aceRoute) {
          currentHistoryEntry = entryFromEventState(evState, raw);
        } else if (!currentHistoryEntry || currentHistoryEntry.overlayKind) {
          currentHistoryEntry = {
            aceRoute: true,
            id: currentHistoryEntry && Number.isFinite(Number(currentHistoryEntry.id)) ? Number(currentHistoryEntry.id) : ++historyEntrySeq,
            hash: raw,
            overlayKind: null,
            modalKind: null,
            ephemeral: false,
            baseHash: null
          };
        }
        syncDocumentTitle();
        return;
      }
    }
    const ephemeralModalOpen = Boolean(
      state.modalKind && state.modalKind !== 'auth' && !isPersistedModalRoute(state.modalKind)
    );
    const ephemeralPopoverOpen = Boolean(
      state.popover && currentHistoryEntry && currentHistoryEntry.overlayKind === 'popover'
    );
    const hasOpenEphemeralOverlay = ephemeralModalOpen || ephemeralPopoverOpen;
    const poppedEphemeral = Boolean(evState && evState.aceRoute && evState.ephemeral);
    if (hasOpenEphemeralOverlay && !poppedEphemeral) {
      isApplyingHistoryNav = true;
      try {
        if (ephemeralModalOpen && typeof AceLab.closeModal === 'function') {
          AceLab.closeModal({ fromPopState: true });
        }
        if (ephemeralPopoverOpen && typeof AceLab.closePopover === 'function') {
          AceLab.closePopover(false);
        }
      } finally {
        isApplyingHistoryNav = false;
      }
      lastAppliedHash = raw;
      currentHistoryEntry = entryFromEventState(evState, raw);
      syncDocumentTitle();
      return;
    }
    if (hasOpenEphemeralOverlay && poppedEphemeral) {
      // Back/Forward between ephemeral overlay entries: keep the overlay as-is.
      lastAppliedHash = raw;
      currentHistoryEntry = entryFromEventState(evState, raw);
      return;
    }
    if (raw === lastAppliedHash && !hasOpenEphemeralOverlay) {
      if (!evState || !currentHistoryEntry || !evState.id || String(evState.id) === String(currentHistoryEntry.id)) {
        return;
      }
    }
    isApplyingHistoryNav = true;
    try {
      lastAppliedHash = raw;
      currentHistoryEntry = entryFromEventState(evState, raw);
      applyRoute(route, { fromPopState: true });
    } finally {
      isApplyingHistoryNav = false;
    }
    // Normalize the URL only when the canonical hash differs from the address bar
    // so we never clobber the popped history entry state unnecessarily.
    const canonical = buildRouteHash(routeFromState());
    if (canonical !== raw) {
      syncRoute({ replace: true });
    }
    syncDocumentTitle();
  }

  function applyPendingBootRoute() {
    const route = state.pendingBootRoute;
    if (!route) return false;
    state.pendingBootRoute = null;
    isApplyingHistoryNav = true;
    try {
      applyRoute(route, { boot: true });
    } finally {
      isApplyingHistoryNav = false;
    }
    syncRoute({ replace: true });
    return true;
  }

  // Overlay modules call AceLab.pushOverlayRoute / AceLab.closeOverlayRoute directly;
  // installOverlayRouteHooks only owns the bootstrap replay and popstate listeners.
  function installOverlayRouteHooks() {
    const origBootstrap = AceLab.loadBootstrap;
    if (typeof origBootstrap === 'function' && origBootstrap.__aceRouteBoot !== true) {
      const wrappedBootstrap = function wrappedBootstrapLoad(...args) {
        return Promise.resolve(origBootstrap.apply(this, args)).then((res) => {
          if (state.pendingBootRoute && !isApplyingHistoryNav) applyPendingBootRoute();
          return res;
        });
      };
      wrappedBootstrap.__aceRouteBoot = true;
      AceLab.loadBootstrap = wrappedBootstrap;
    }
    if (typeof window !== 'undefined' && typeof window.addEventListener === 'function' && !window.__aceRouteListeners) {
      window.__aceRouteListeners = true;
      window.addEventListener('popstate', handlePopState);
      window.addEventListener('hashchange', handlePopState);
    }
  }

  function syncViewHash(v, optsOrSection) {
    const o = (typeof optsOrSection === 'string')
      ? { section: optsOrSection }
      : (optsOrSection && typeof optsOrSection === 'object' ? optsOrSection : {});
    if (o.skipHash) return currentRawHash();
    const view = (v === 'ops' && AceLab.views && AceLab.views.tasks) ? 'tasks' : String(v || state.view || 'chat');
    if (view === 'settings') {
      const sec = normalizeSettingsSection(o.section);
      if (sec && VALID_SETTINGS_SECTIONS.has(sec)) state.routeSettingsSection = sec;
    }
    return syncRoute({ push: o.mode !== 'replace', replace: o.mode === 'replace' });
  }

  function dispatchSettingsPatch(partialPatch) {
    lastSettingsOp = { kind: 'patch', patch: partialPatch };
    state.lastSettingsOp = lastSettingsOp;
    if (typeof AceLab.patchSettings === 'function') {
      return AceLab.patchSettings(partialPatch);
    }
    return Promise.resolve(null);
  }

  function viewScrollEl(v) {
    if (v === 'chat') return el('chat-scroll');
    if (v === 'flow') return el('dag-canvas');
    if (v === 'sessions') return el('view-sessions');
    return el(`view-${v}`);
  }

  function switchView(v, opts) {
    if (v === 'ops' && AceLab.views && AceLab.views.tasks) v = 'tasks';
    const options = opts && typeof opts === 'object' ? opts : {};
    if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
    const prevView = state.view;
    if (prevView && prevView !== v && typeof AceLab.saveViewScrollState === 'function') {
      AceLab.saveViewScrollState(prevView, viewScrollEl(prevView));
    }
    if (prevView === 'settings' && v !== 'settings') {
      if (typeof AceLab.disarmSettingsReset === 'function') AceLab.disarmSettingsReset();
    }
    if (prevView === 'flow' && v !== 'flow') {
      state.flowNeedsInitialNowScroll = true;
      state.flowUserScrolledVisit = false;
    }
    if (v === 'flow') {
      if (prevView !== 'flow') state.flowUserScrolledVisit = false;
      if (state.pendingOpenFlowRunId) {
        // Consume the pending deep-link run id on every entry into flow so a stale
        // runId can never linger for a later revisit.
        state.focusedRunId = state.pendingOpenFlowRunId;
        state.pendingOpenFlowRunId = null;
        state.flowNeedsInitialNowScroll = false;
      } else if (prevView !== 'flow') {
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
    document.querySelectorAll('.rail-btn, .bnav-btn').forEach((rawBtn) => {
      /** @type {HTMLElement} */
      const btn = /** @type {any} */ (rawBtn);
      btn.classList.toggle('active', btn.dataset.view === v);
    });
    const moreBtn = el('bnav-more-btn');
    if (moreBtn) {
      moreBtn.classList.toggle('active', v === 'swarm' || v === 'knowledge' || v === 'profiles' || v === 'settings');
    }
    syncDocumentTitle();
    if (v === 'settings' && options.section) {
      const routeSec = normalizeSettingsSection(options.section);
      if (routeSec && VALID_SETTINGS_SECTIONS.has(routeSec)) state.routeSettingsSection = routeSec;
    }
    if (v === 'tasks' && typeof options.tasksFilter === 'string') {
      const tf = String(options.tasksFilter).toLowerCase();
      state.tasksFilter = VALID_TASKS_SUBTABS.has(tf) ? tf : 'all';
    }
    if (v === 'profiles' && options.profilesSubtab) {
      state.profilesSubtab = options.profilesSubtab === 'engines' ? 'engines' : 'profiles';
    }
    if (
      v === 'chat' && state.deferredSessionHydrateId &&
      state.currentSessionId === state.deferredSessionHydrateId &&
      !state.draft && typeof AceLab.selectSession === 'function'
    ) {
      // Lazily hydrate the session seeded at non-chat boot (events were never fetched).
      const hydrateId = state.deferredSessionHydrateId;
      state.deferredSessionHydrateId = null;
      try {
        Promise.resolve(AceLab.selectSession(hydrateId, { fromBoot: true, skipHistory: true })).catch(() => {});
      } catch (err) {
        // Ignore hydration errors here; chat view still renders an empty state.
      }
    }
    if (
      v === 'chat' && !state.currentSessionId && !state.draft &&
      !options.fromPopState && !options.boot && !options.skipHash
    ) {
      // Lazily restore the previous chat target when entering chat from a non-chat boot.
      const visible = typeof AceLab.visibleSessionsFlat === 'function' ? AceLab.visibleSessionsFlat() : [];
      if (visible.length > 0 && visible[0] && visible[0].id && typeof AceLab.selectSession === 'function') {
        const lastTarget = typeof AceLab.loadLastChatTarget === 'function' ? AceLab.loadLastChatTarget() : null;
        let pickId = String(visible[0].id);
        if (lastTarget && lastTarget.kind === 'session' && visible.some((s) => s && s.id === lastTarget.id)) {
          pickId = String(lastTarget.id);
        }
        state.routeSessionId = pickId;
        try {
          Promise.resolve(AceLab.selectSession(pickId)).catch(() => {});
        } catch (err) {
          // Ignore selection errors here; chat view still renders an empty state.
        }
      }
    }
    if (!options.skipHash) {
      if (options.fromPopState) {
        // Route already applied by the history controller.
      } else if (options.boot === true) {
        syncRoute({ replace: true });
      } else {
        syncRoute({ push: true });
      }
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
    } else if (prevView !== v && v !== 'chat' && v !== 'flow' && typeof AceLab.restoreViewScrollState === 'function') {
      AceLab.restoreViewScrollState(v, viewScrollEl(v));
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
    closeOverlayRoute('inspector');
  }

  let chatScrollSaveTimer = null;

  function saveCurrentChatScroll() {
    if (typeof AceLab.saveChatScrollState !== 'function') return;
    const sc = el('chat-scroll');
    if (!sc) return;
    if (state.currentSessionId) {
      AceLab.saveChatScrollState(state.currentSessionId, sc);
    } else if (state.draft && state.draft.id) {
      AceLab.saveChatScrollState(state.draft.id, sc);
    }
  }

  function scheduleChatScrollSave() {
    if (chatScrollSaveTimer) return;
    chatScrollSaveTimer = setTimeout(() => {
      chatScrollSaveTimer = null;
      saveCurrentChatScroll();
    }, 250);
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
      /** @type {HTMLElement | null} */
      const target = /** @type {any} */ (evt && evt.target);
      const closest = target && typeof target.closest === 'function' ? (sel) => /** @type {any} */ (target.closest(sel)) : () => null;

      let dismissedPopover = false;
      const popHost = el('popover-host');
      if (state.popover && popHost && !popHost.hidden && !closest('#popover-host') && !targetInsideAnchor(target, state.popover.anchorEl)) {
        // Tapping a navigation target outside the popover must not race an async
        // history.back() against the synchronous switchView/selectSession below.
        // Only clicks that genuinely change route or open another tracked overlay
        // defer the pop; non-navigating controls (copy/stop/send, same-view nav)
        // close normally and pop the ephemeral entry via history.back().
        let willClickNavigate = false;
        const popNavBtn = closest('.rail-btn, .bnav-btn');
        if (popNavBtn && popNavBtn.dataset && popNavBtn.dataset.view) {
          willClickNavigate = String(popNavBtn.dataset.view) !== String(state.view || '');
        }
        if (!willClickNavigate) {
          const popSessRow = closest('.sess-row');
          if (popSessRow && popSessRow.dataset && popSessRow.dataset.sid && !closest('#inline-rename-in')) {
            willClickNavigate = (
              state.view !== 'chat' ||
              String(popSessRow.dataset.sid) !== String(state.currentSessionId || '') ||
              Boolean(state.draft)
            );
          }
        }
        if (!willClickNavigate) {
          const popActEl = closest('[data-action]');
          const popAct = popActEl && popActEl.dataset ? String(popActEl.dataset.action || '') : '';
          willClickNavigate = Boolean(popAct && NAVIGATING_CLICK_ACTIONS.has(popAct));
        }
        if (willClickNavigate) AceLab.closePopover(false, { deferNav: true });
        else AceLab.closePopover(false);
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
      /** @type {any} */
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
      /** @type {HTMLElement | null} */
      const evtTarget = /** @type {any} */ (evt && evt.target);
      if (evtTarget && evtTarget.id === 'inline-rename-in') {
        if (evt.isComposing || evt.keyCode === 229) return;
        if (evt.key === 'Enter') {
          evt.preventDefault();
          AceLab.commitInlineRename(evtTarget);
        } else if (evt.key === 'Escape') {
          evt.preventDefault();
          state.renamingSid = null;
          AceLab.renderSidebar();
        }
        return;
      }

      if (evtTarget && evtTarget.id === 'ho-free-in') {
        if (evt.isComposing || evt.keyCode === 229) return;
        if (evt.key === 'Enter') {
          evt.preventDefault();
          if (typeof AceLab.actions['ho-send-free'] === 'function') {
            AceLab.actions['ho-send-free']();
          }
          return;
        }
      }

      if (evtTarget && evtTarget.id === 'node-steer-in') {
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

      if (evtTarget && evtTarget.id === 'swarm-steer-in') {
        if (evt.isComposing || evt.keyCode === 229) return;
        if (evt.key === 'Enter') {
          if (typeof evt.preventDefault === 'function') evt.preventDefault();
          if (typeof AceLab.actions['swarm-steer-run'] === 'function') {
            AceLab.actions['swarm-steer-run'](evtTarget, evt);
          }
          return;
        }
      }

      if (evtTarget && evtTarget.id === 'fv-pin-comment-in') {
        if (evt.isComposing || evt.keyCode === 229) return;
        if (evt.key === 'Enter') {
          if (typeof evt.preventDefault === 'function') evt.preventDefault();
          if (typeof AceLab.actions['fv-pin-submit'] === 'function') {
            AceLab.actions['fv-pin-submit'](evtTarget, evt);
          }
          return;
        }
      }

      if (evtTarget && evtTarget.id === 'ev-pin-comment-in') {
        if (evt.isComposing || evt.keyCode === 229) return;
        if (evt.key === 'Enter') {
          if (typeof evt.preventDefault === 'function') evt.preventDefault();
          if (typeof AceLab.actions['ev-pin-submit'] === 'function') {
            AceLab.actions['ev-pin-submit'](evtTarget, evt);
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
          if (state.view === 'settings') {
            // Same-view jump: closeModal() pops ?modal= asynchronously, so the
            // re-activation must never synchronously pushState on top of it.
            AceLab.closeModal();
            switchView('settings', { skipHash: true });
            return;
          }
          AceLab.closeModal({ deferNav: true });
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
          if (typeof AceLab.closeFileDrawer === 'function') {
            AceLab.closeFileDrawer();
          } else {
            state.filePanelOpen = false;
            if (typeof AceLab.renderFileDrawer === 'function') AceLab.renderFileDrawer();
            if (typeof AceLab.syncRoute === 'function') AceLab.syncRoute({ replace: true });
          }
          return;
        }
        if (state.sideSessionOpen) {
          if (typeof AceLab.closeSideSession === 'function') {
            AceLab.closeSideSession();
          } else {
            state.sideSessionOpen = false;
            if (typeof AceLab.syncRoute === 'function') AceLab.syncRoute({ replace: true });
          }
          return;
        }
        return;
      }

      if (state.modalKind === 'lightbox' && (evt.key === 'ArrowLeft' || evt.key === 'ArrowRight')) {
        if (!evtTarget || evtTarget.id !== 'lb-range') {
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
          if (typeof AceLab.saveProjectFilterToStorage === 'function') AceLab.saveProjectFilterToStorage(code);
          AceLab.runSessionSearch().catch((err) => showToast(err.message, true));
          showToast(tr(
            'shortcut.project_toast',
            'Alt+{key} → Project {code}',
            'Alt+{key} → プロジェクト {code}',
            { key: evt.key, code }
          ));
        }
        return;
      }

      if (evt.key === 'Enter' && evtTarget && evtTarget.id === 'auth-token-in') {
        evt.preventDefault();
        if (typeof AceLab.actions['submit-auth-token'] === 'function') {
          AceLab.actions['submit-auth-token']();
        }
        return;
      }

      if (evt.key === 'Enter' || evt.key === ' ') {
        const active = evtTarget;
        if (active && active.dataset && (active.dataset.action === 'open-lightbox' || active.classList.contains('modal-clickable'))) {
          evt.preventDefault();
          active.click();
        }
      }
    });

    document.addEventListener('focusout', (evt) => {
      /** @type {HTMLElement | null} */
      const target = /** @type {any} */ (evt && evt.target);
      if (target && target.id === 'inline-rename-in' && state.renamingSid) {
        AceLab.commitInlineRename(target);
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
      /** @type {HTMLInputElement} */
      const target = /** @type {any} */ (evt && evt.target);
      if (!target) return;
      if (target.id === 'lb-range') {
        state.evSliderPct = Number(target.value);
        const stage = el('lb-slider-stage');
        if (stage) stage.style.setProperty('--split-pct', `${state.evSliderPct}%`);
        const lbl = el('lb-slider-val');
        if (lbl) lbl.textContent = `${state.evSliderPct}% After / ${100 - state.evSliderPct}% Before`;
        return;
      }
      if (target.id === 'palette-search') {
        AceLab.refreshPaletteSessions().catch((err) => showToast(err.message, true));
        return;
      }
      if (target.id === 'fv-filter-in') {
        state.fileFilterQuery = target.value;
        if (typeof AceLab.renderFileFilterList === 'function') {
          AceLab.renderFileFilterList();
        }
        return;
      }
      if (target.id === 'session-search' || (target.dataset && target.dataset.phoneSearch === '1')) {
        state.searchQuery = target.value;
        const deskSearch = el('session-search');
        if (deskSearch && target !== deskSearch) deskSearch.value = state.searchQuery;
        const clr = el('search-clear-btn');
        if (clr) clr.hidden = !state.searchQuery.trim();
        if (state.searchTimer) clearTimeout(state.searchTimer);
        state.searchTimer = setTimeout(() => {
          AceLab.runSessionSearch().catch((err) => showToast(err.message, true));
        }, 180);
      }
    });

    document.addEventListener('change', (evt) => {
      /** @type {HTMLInputElement} */
      const target = /** @type {any} */ (evt && evt.target);
      if (!target) return;
      if (target.id === 'palette-archive-cb') {
        state.includeArchive = Boolean(target.checked);
        AceLab.runSessionSearch().catch((err) => showToast(err.message, true));
        AceLab.refreshPaletteSessions().catch((err) => showToast(err.message, true));
        return;
      }
      if (target.id === 'palette-hide-flow-cb') {
        const next = Boolean(target.checked);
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
      if (target.id === 'rewind-turn-select') {
        AceLab.openModal('rewind', { turnSeq: Number(target.value || 0) }).catch((err) => showToast(err.message, true));
        return;
      }
      if (target.id === 'project-filter' || (target.dataset && target.dataset.phoneFilter === '1')) {
        state.projectFilter = target.value || 'ALL';
        if (typeof AceLab.saveProjectFilterToStorage === 'function') AceLab.saveProjectFilterToStorage(state.projectFilter);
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
      scheduleChatScrollSave();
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
    wireStatic('chat-in', 'compositionend', () => {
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
      if (state.view === 'sessions' && !isPhoneViewport()) {
        switchView('chat', { boot: true });
      }
    });
    window.addEventListener('beforeunload', () => {
      saveCurrentChatScroll();
      if (typeof AceLab.syncActiveComposerToState === 'function') {
        AceLab.syncActiveComposerToState({ immediate: true, keepalive: true });
      }
      if (typeof AceLab.flushPendingDraftSync === 'function') {
        AceLab.flushPendingDraftSync(true);
      }
    });
    window.addEventListener('pagehide', () => {
      saveCurrentChatScroll();
      if (typeof AceLab.flushPendingDraftSync === 'function') {
        AceLab.flushPendingDraftSync(true);
      }
    });
    if (typeof document !== 'undefined' && document && typeof document.addEventListener === 'function') {
      document.addEventListener('visibilitychange', () => {
        if (document.visibilityState === 'hidden' && typeof AceLab.flushPendingDraftSync === 'function') {
          AceLab.flushPendingDraftSync(true);
        }
      });
    }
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
      const canNav = VALID_NAV_VIEWS.has(nextView);
      const sameView = canNav && nextView === state.view;
      if (typeof AceLab.closePopover === 'function') {
        // Navigating to a different view replaces the ephemeral popover entry in
        // place (deferNav) instead of racing an async history.back() against
        // switchView; selecting the current view just pops the popover cleanly.
        if (canNav && !sameView) AceLab.closePopover(false, { deferNav: true });
        else AceLab.closePopover(false);
      }
      if (canNav && !sameView) {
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
    try {
      if (typeof window !== 'undefined' && window && window.history) {
        window.history.scrollRestoration = 'manual';
      }
    } catch (err) {
      // Ignore history restrictions in headless or restricted environments.
    }
    if (AceLab.views && AceLab.views.swarm && !AceLab.views.swarm.el) {
      AceLab.views.swarm.el = el('view-swarm');
    }
    if (typeof AceLab.loadUIPrefsFromStorage === 'function') {
      AceLab.loadUIPrefsFromStorage();
    }
    // Parse the deep-link BEFORE the bootstrap fetch and keep it pending across the
    // 401 auth gate so a reload restores the exact route after signing in.
    const bootRoute = parseBootViewFromHash(currentRawHash());
    const rawBootHash = currentRawHash();
    const hasRawBootHash = rawBootHash !== '' && rawBootHash !== '#';
    state.bootRoute = bootRoute.explicit ? bootRoute : null;
    state.pendingBootRoute = (bootRoute.explicit || hasRawBootHash) ? bootRoute : null;
    // Paint the boot view chrome before the bootstrap fetch resolves so reloading a
    // deep link never flashes the chat view first.
    {
      const bootView = VALID_NAV_VIEWS.has(String(bootRoute.view || '')) ? String(bootRoute.view) : 'chat';
      state.view = bootView;
      try {
        document.querySelectorAll('.view').forEach((node) => {
          node.classList.toggle('active', node.id === `view-${bootView}`);
        });
        document.querySelectorAll('.rail-btn, .bnav-btn').forEach((rawBtn) => {
          /** @type {HTMLElement} */
          const btn = /** @type {any} */ (rawBtn);
          btn.classList.toggle('active', btn.dataset.view === bootView);
        });
        const bootMoreBtn = el('bnav-more-btn');
        if (bootMoreBtn) {
          bootMoreBtn.classList.toggle('active', bootView === 'swarm' || bootView === 'knowledge' || bootView === 'profiles' || bootView === 'settings');
        }
      } catch (err) {
        // Ignore partial DOM environments.
      }
      syncDocumentTitle();
    }
    if (bootRoute.section) {
      state.routeSettingsSection = bootRoute.section;
      state.settingsSection = bootRoute.section;
    }
    if (bootRoute.subtab && VALID_KNOWLEDGE_SUBTABS.has(bootRoute.subtab)) {
      state.knowledgeSubtab = bootRoute.subtab;
    }
    if (bootRoute.view === 'tasks' && bootRoute.subtab && VALID_TASKS_SUBTABS.has(bootRoute.subtab)) {
      state.tasksFilter = bootRoute.subtab;
    }
    if (bootRoute.profileId) {
      state.selectedProfileId = bootRoute.profileId;
    }
    if (bootRoute.view === 'profiles' && bootRoute.tab) {
      state.profilesSubtab = bootRoute.tab === 'plugins' ? 'engines' : 'profiles';
    }
    if (bootRoute.view === 'swarm' && bootRoute.runId) {
      state.currentSwarmId = bootRoute.runId;
    }
    if (bootRoute.view === 'chat' && bootRoute.sessionId) {
      state.routeSessionId = bootRoute.sessionId;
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
    installOverlayRouteHooks();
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
      showToast(`${tr('route.hydrate_failed', 'Failed to hydrate', 'ハイドレーションに失敗しました')}: ${err.message}`, true);
    }
    if (state.pendingBootRoute) applyPendingBootRoute();
    AceLab.loadOps().catch(() => {});
    AceLab.connectWS();
  }

  Object.assign(AceLab, {
    parseRouteFromHash,
    parseBootViewFromHash,
    buildRouteHash,
    syncRoute,
    pushOverlayRoute,
    closeOverlayRoute,
    isPersistedModalRoute,
    syncDocumentTitle,
    handlePopState,
    applyPendingBootRoute,
    switchView,
    syncViewHash,
    dispatchSettingsPatch,
    handleActionClick,
    wireEvents,
    installOverlayRouteHooks,
    init
  });

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', init);
  } else {
    init();
  }
})();
