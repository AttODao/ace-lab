'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});
  const { state, el, apiFetch, showToast, allSessionsFlat, normalizeInspector, MAX_WS_BACKOFF_MS } = AceLab;

  function ingestEvent(raw, triggerSideEffects) {
    if (!raw || typeof raw.seq !== 'number') return false;
    if (raw.seq <= state.wsSnapshotFloorSeq || state.seenSeqs.has(raw.seq)) return false;
    state.seenSeqs.add(raw.seq);
    state.lastSeq = Math.max(state.lastSeq, raw.seq);
    const sessionID = raw.session_id || '';
    const kind = raw.kind || '';
    const summary = raw.summary !== undefined ? raw.summary : (raw.summary_text || '');
    const payload = raw.payload !== undefined ? raw.payload : (raw.payload_json || '');
    if (state.currentSessionId && sessionID === state.currentSessionId) {
      if (!state.events.some((e) => e.seq === raw.seq)) {
        state.events.push({
          seq: raw.seq,
          session_id: sessionID,
          turn_seq: raw.turn_seq || 0,
          layer: raw.layer || 1,
          kind,
          summary_text: summary,
          payload_json: payload,
          created_at: raw.created_at || 0
        });
        if (state.events.length > 1 && state.events[state.events.length - 1].seq < state.events[state.events.length - 2].seq) {
          state.events.sort((a, b) => a.seq - b.seq);
        }
        AceLab.renderTimeline();
        const sc = el('chat-scroll');
        if (sc) sc.scrollTop = sc.scrollHeight;
      }
      if (triggerSideEffects && (kind === 'handoff_card' || kind === 'visual_evidence' || kind === 'probe_result' || kind === 'state_delta' || kind === 'error')) {
        AceLab.selectSession(state.currentSessionId).catch(() => {});
      }
    }
    if (triggerSideEffects && (kind === 'flow_progress' || kind === 'flow_node_done')) {
      refreshFlowList().catch(() => {});
      if (kind === 'flow_progress' && payload) {
        loadFlow(payload).catch(() => {});
      }
      if (state.currentSessionId && sessionID === state.currentSessionId) {
        AceLab.selectSession(state.currentSessionId).catch(() => {});
      }
    }
    return true;
  }

  async function loadBootstrap(preserveSelection) {
    const isInitial = !state.hydrated;
    const afterSeq = isInitial ? 0 : state.lastSeq;
    const data = await apiFetch(`/api/v1/bootstrap?after_seq=${encodeURIComponent(String(afterSeq))}`);
    state.projects = Array.isArray(data.projects) ? data.projects : [];
    state.generalBucket = data.general_bucket || state.generalBucket;
    state.workersSummary = data.workers_summary || state.workersSummary;
    state.quota = Array.isArray(data.quota) ? data.quota : [];
    state.offloadLeases = Array.isArray(data.offload_leases) ? data.offload_leases : [];
    state.sessionsBuckets = data.sessions || { needs_attention: [], active_now: [], recent: [] };
    state.activeFlows = Array.isArray(data.active_flows) ? data.active_flows : [];

    if (isInitial) {
      const latest = typeof data.latest_seq === 'number' ? data.latest_seq : 0;
      state.wsSnapshotFloorSeq = latest;
      state.lastSeq = Math.max(state.lastSeq, latest);
      state.seenSeqs.clear();
      state.hydrated = true;
    } else if (Array.isArray(data.events_delta)) {
      for (const ev of data.events_delta) {
        ingestEvent(ev, true);
      }
    }

    AceLab.renderSidebar();
    AceLab.renderTopStatus();

    const all = allSessionsFlat();
    if (!preserveSelection || (!state.draft && !all.some((s) => s.id === state.currentSessionId))) {
      if (all.length > 0 && !state.draft) {
        await AceLab.selectSession(all[0].id);
      } else if (!state.draft) {
        AceLab.startLazyDraft(null, true);
      }
    } else if (state.currentSessionId && !state.draft) {
      const updated = all.find((s) => s.id === state.currentSessionId);
      if (updated) {
        state.currentSession = updated;
        AceLab.renderChatView();
      }
    }

    if (state.searchQuery.trim() !== '' || state.includeArchive) {
      try {
        await AceLab.runSessionSearch();
      } catch (err) {
        showToast(err.message, true);
      }
    }

    if (state.activeFlows.length > 0 && !state.currentFlowId) {
      await loadFlow(state.activeFlows[0].id);
    }
  }

  async function loadOps() {
    const data = await apiFetch('/api/v1/ops');
    const normalized = Object.assign({}, data || {});
    normalized.engine_inspector = normalizeInspector(normalized.engine_inspector);
    state.opsData = normalized;

    const roles = normalized.engine_inspector.routing.roles || {};
    const impl = roles.implementer || roles[Object.keys(roles)[0]];
    if (impl) {
      state.defaultRoleModel = {
        engine_id: impl.engine || '',
        model_id: impl.model || '',
        behavior_profile_id: impl.behavior_profile || ''
      };
    }
    if (state.view === 'ops') AceLab.renderOpsView();
    AceLab.renderComposerActions();
  }

  async function loadFlow(runID) {
    if (!runID) {
      state.currentFlow = null;
      state.currentFlowId = null;
      AceLab.renderFlowView();
      AceLab.renderInlineFlowCard();
      AceLab.renderTopStatus();
      return;
    }
    const seq = ++state.flowLoadSeq;
    const data = await apiFetch(`/api/v1/flows/${encodeURIComponent(runID)}`);
    state.flowsByID[data.id] = data;
    if (seq !== state.flowLoadSeq) return;
    state.currentFlowId = data.id;
    state.currentFlow = data;
    AceLab.renderFlowView();
    AceLab.renderInlineFlowCard();
    AceLab.renderTopStatus();
  }

  async function refreshFlowList() {
    const data = await apiFetch('/api/v1/flows');
    state.activeFlows = data && Array.isArray(data.flows) ? data.flows : [];
    AceLab.renderTopStatus();
    if (state.currentFlowId && state.activeFlows.some((f) => f.id === state.currentFlowId)) {
      await loadFlow(state.currentFlowId);
    } else if (state.activeFlows.length > 0) {
      await loadFlow(state.activeFlows[0].id);
    } else {
      await loadFlow(null);
    }
  }

  function scheduleWSReconnect(delayMs) {
    if (state.wsReconnectTimer) return;
    const bounded = Math.min(Math.max(500, delayMs), MAX_WS_BACKOFF_MS);
    state.wsRetryMs = Math.min(bounded * 2, MAX_WS_BACKOFF_MS);
    state.wsReconnectTimer = setTimeout(() => {
      state.wsReconnectTimer = null;
      connectWS();
    }, bounded);
  }

  async function connectWS() {
    if (state.wsReconnectTimer) {
      clearTimeout(state.wsReconnectTimer);
      state.wsReconnectTimer = null;
    }
    if (state.ws) {
      const prev = state.ws;
      state.ws = null;
      try {
        prev.close();
      } catch (err) {
        // Ignore close errors on stale sockets.
      }
    }
    const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
    const url = `${proto}//${window.location.host}/api/v1/stream?after_seq=${encodeURIComponent(String(state.lastSeq))}`;
    let ws;
    try {
      ws = new WebSocket(url);
    } catch (err) {
      scheduleWSReconnect(state.wsRetryMs);
      return;
    }
    state.ws = ws;
    ws.addEventListener('open', () => {
      state.wsRetryMs = 1500;
    });
    ws.addEventListener('message', (evt) => {
      let frame;
      try {
        frame = JSON.parse(evt.data);
      } catch (err) {
        return;
      }
      if (!frame) return;
      if (frame.type === 'reconnect_hint') {
        const delay = Number(frame.retry_ms) || 1500;
        scheduleWSReconnect(delay);
        return;
      }
      if (frame.type === 'event' && typeof frame.seq === 'number') {
        if (ingestEvent(frame, true)) {
          loadBootstrap(true).catch(() => {});
        }
      }
    });
    ws.addEventListener('close', () => {
      if (state.ws === ws) {
        state.ws = null;
        scheduleWSReconnect(state.wsRetryMs);
      }
    });
    ws.addEventListener('error', () => {
      if (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING) {
        ws.close();
      }
    });
  }

  Object.assign(AceLab, {
    ingestEvent,
    loadBootstrap,
    loadOps,
    loadFlow,
    refreshFlowList,
    connectWS,
    scheduleWSReconnect
  });
})();
