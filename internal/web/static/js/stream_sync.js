'use strict';

(() => {
  /** @type {AceLabTypes.AceLabNamespace} */
  const AceLab = (window.AceLab = window.AceLab || /** @type {any} */ ({}));
  const {
    state, el, apiFetch, showToast, allSessionsFlat, visibleSessionsFlat,
    normalizeInspector, MAX_WS_BACKOFF_MS
  } = AceLab;

  /**
   * Coalesce live turn DOM patches onto a single animation frame.
   * @returns {void}
   */
  function scheduleLivePatch() {
    if (state.liveRafId) return;
    const run = () => {
      state.liveRafId = null;
      if (typeof AceLab.patchLiveTurnNode === 'function') {
        AceLab.patchLiveTurnNode();
      }
    };
    if (typeof window.requestAnimationFrame === 'function') {
      state.liveRafId = window.requestAnimationFrame(run);
    } else {
      state.liveRafId = setTimeout(run, 16);
    }
  }

  /**
   * Drop per-live-turn collapsed-output keys (`${liveId}-*`) once a live turn
   * resets or goes away so stale live keys do not accumulate forever.
   * @param {string} liveId
   * @returns {void}
   */
  function pruneLiveCollapsedOutputs(liveId) {
    const id = String(liveId || '');
    if (!id) return;
    if (!(state.collapsedOutputs instanceof Set)) return;
    const prefix = `${id}-`;
    for (const key of Array.from(state.collapsedOutputs)) {
      if (typeof key === 'string' && key.startsWith(prefix)) {
        state.collapsedOutputs.delete(key);
      }
    }
  }

  /**
   * Normalize a tool event kind/name into a display category.
   * @param {string} rawKind
   * @param {string} rawName
   * @returns {string}
   */
  function normalizeToolKind(rawKind, rawName) {
    const k = String(rawKind || '').toLowerCase();
    const n = String(rawName || '').toLowerCase();
    if (k === 'read' || k === 'view') return 'read';
    if (k === 'search' || k === 'grep' || k === 'find' || k === 'list') return 'search';
    if (k === 'edit' || k === 'write' || k === 'delete' || k === 'move') return 'edit';
    if (k === 'execute' || k === 'exec' || k === 'bash' || k === 'shell' || k === 'command' || k === 'terminal') return 'exec';
    if (k === 'mcp' || k === 'handoff') return 'mcp';
    if (k === 'other') return 'other';
    if (n.includes('read') || n.includes('view') || n.includes('list_dir')) return 'read';
    if (n.includes('grep') || n.includes('search') || n.includes('find') || n.includes('glob')) return 'search';
    if (n.includes('edit') || n.includes('write') || n.includes('patch') || n.includes('replace')) return 'edit';
    if (n.includes('run_command') || n.includes('exec') || n.includes('shell') || n.includes('command') || n.includes('bash')) return 'exec';
    if (n.startsWith('ace_') || n.includes('mcp') || n.includes('handoff')) return 'mcp';
    return 'other';
  }

  function formatToolPayload(val) {
    if (val === null || val === undefined) return '';
    if (typeof val === 'string') return val;
    try {
      return JSON.stringify(val, null, 2);
    } catch (err) {
      return String(val);
    }
  }

  function normalizeToolCall(raw, fallbackIdx) {
    if (!raw || typeof raw !== 'object') return null;
    const id = String(raw.id || raw.tool_call_id || raw.toolCallId || `tc-${fallbackIdx || 0}`);
    const name = String(raw.name || raw.tool_name || raw.title || raw.tool_title || 'tool');
    const title = String(raw.title || raw.tool_title || '');
    const kind = normalizeToolKind(raw.kind || raw.tool_kind, name);

    let target = String(raw.target || '');
    if (!target && raw.diff_path) {
      target = String(raw.diff_path);
    }
    if (!target && title && title !== name) {
      target = title;
    }
    if (!target && Array.isArray(raw.locations) && raw.locations.length > 0) {
      const loc = raw.locations[0];
      if (typeof loc === 'string') {
        target = loc;
      } else if (loc && (loc.path || loc.uri)) {
        const p = String(loc.path || loc.uri);
        target = loc.line ? `${p}:${loc.line}` : p;
      }
    }
    if (!target && raw.raw_input && typeof raw.raw_input === 'object') {
      target = String(raw.raw_input.path || raw.raw_input.file || raw.raw_input.command || raw.raw_input.query || raw.raw_input.pattern || '');
    }
    if (!target && raw.input && typeof raw.input === 'object') {
      target = String(raw.input.path || raw.input.file || raw.input.command || raw.input.query || '');
    }

    let status = String(raw.status || 'completed').toLowerCase();
    if (status === 'pending' || status === 'running' || status === 'in_progress') status = 'in_progress';
    else if (status === 'error' || status === 'failed') status = 'failed';
    else status = 'completed';

    let diff = String(raw.diff_patch || raw.diff || '');
    const rawOut = raw.output_preview !== undefined
      ? raw.output_preview
      : (raw.output !== undefined ? raw.output : raw.raw_output);
    const rawIn = raw.input_preview !== undefined
      ? raw.input_preview
      : (raw.input !== undefined ? raw.input : raw.raw_input);
    let output = formatToolPayload(rawOut);
    const input = formatToolPayload(rawIn);

    const blocks = Array.isArray(raw.blocks) ? raw.blocks : (Array.isArray(raw.content) ? raw.content : []);
    for (const blk of blocks) {
      if (!blk || typeof blk !== 'object') continue;
      if (blk.type === 'diff' && !diff) {
        if (blk.diff) {
          diff = String(blk.diff);
        } else if (blk.old_text !== undefined || blk.new_text !== undefined || blk.oldText !== undefined || blk.newText !== undefined) {
          const oldT = String(blk.old_text ?? blk.oldText ?? '');
          const newT = String(blk.new_text ?? blk.newText ?? '');
          const delLines = oldT ? oldT.split('\n').map((l) => `-${l}`).join('\n') : '';
          const addLines = newT ? newT.split('\n').map((l) => `+${l}`).join('\n') : '';
          diff = [delLines, addLines].filter(Boolean).join('\n');
        }
        if (!target && blk.path) target = String(blk.path);
      } else if (blk.text && !output) {
        output = String(blk.text);
      }
    }

    let added = Number(raw.diff_added || raw.added || 0);
    let removed = Number(raw.diff_removed || raw.removed || 0);
    if (diff && !added && !removed) {
      for (const ln of diff.split('\n')) {
        if (ln.startsWith('+') && !ln.startsWith('+++')) added++;
        else if (ln.startsWith('-') && !ln.startsWith('---')) removed++;
      }
    }

    let duration = String(raw.duration || '');
    if (!duration && typeof raw.duration_ms === 'number' && raw.duration_ms > 0) {
      duration = `${(raw.duration_ms / 1000).toFixed(1)}s`;
    } else if (!duration && typeof raw.started_at_ms === 'number' && typeof raw.ended_at_ms === 'number' && raw.ended_at_ms >= raw.started_at_ms) {
      duration = `${((raw.ended_at_ms - raw.started_at_ms) / 1000).toFixed(1)}s`;
    }

    return {
      id,
      kind,
      name,
      target,
      status,
      duration,
      added,
      removed,
      diff,
      input,
      output,
      startedAtMs: Number(raw.started_at_ms || raw.startedAtMs || 0),
      durationMs: Number(raw.duration_ms || raw.durationMs || 0)
    };
  }

  const MAX_PENDING_DELTAS = 1000;

  function createLiveTurnState(sessionID, turnSeq, startedAtMs, updateSeq, opts) {
    const hydratedBase = (opts && typeof opts.hydratedBase === 'boolean') ? opts.hydratedBase : true;
    const defaultCollapsed = currentThinkingDisplay() === 'always_collapsed';
    return {
      id: `live-${sessionID}-${turnSeq || Date.now()}`,
      sessionID,
      turnSeq: turnSeq || 0,
      phase: 'starting',
      startedAtMs: startedAtMs || Date.now(),
      lastUpdateSeq: updateSeq || 0,
      hydratedBase,
      pendingDeltas: [],
      pendingDeltasOverflowed: false,
      thinking: {
        text: '',
        startedAtMs: 0,
        durationSec: 0,
        expanded: false,
        userPinned: false
      },
      steps: [],
      tools: [],
      text: '',
      usage: null,
      traceVer: 1,
      traceCollapsed: defaultCollapsed,
      traceUserPinned: false,
      traceCollapsedByKey: {},
      traceUserPinnedByKey: {},
      proseVer: 1
    };
  }

  function hasInFlightOptimisticLiveTurn(live) {
    if (!live || !live._optimisticClientId) return false;
    const opt = (state.optimisticMessages || []).find((m) => m && m.clientId === live._optimisticClientId);
    if (opt && opt.status && opt.status !== 'sending') return false;
    return true;
  }

  function findSessionForSync(sid) {
    if (!sid) return null;
    if (state.currentSession && state.currentSession.id === sid) return state.currentSession;
    return typeof AceLab.findSessionByID === 'function' ? AceLab.findSessionByID(sid) : null;
  }

  function refreshCurrentSessionCardsAndStatus() {
    if (typeof AceLab.renderTopStatus === 'function') AceLab.renderTopStatus();
    if (typeof AceLab.renderInlineFlowCard === 'function') AceLab.renderInlineFlowCard();
    if (typeof AceLab.renderInlineSwarmCard === 'function') AceLab.renderInlineSwarmCard();
    if (typeof AceLab.renderTimeline === 'function' && Array.isArray(state.events) && state.events.some((e) => e && e.kind === 'flow_progress')) {
      AceLab.renderTimeline();
    }
  }

  function syncCurrentSessionStateAndRefresh(sid, kind) {
    if (!sid) return Promise.resolve();
    if (typeof AceLab.syncCurrentSessionState === 'function') {
      return Promise.resolve(AceLab.syncCurrentSessionState(sid, kind))
        .then(() => {
          if (state.currentSessionId !== sid || state.draft) return;
          refreshCurrentSessionCardsAndStatus();
        })
        .catch(() => {});
    }
    if (typeof AceLab.selectSession === 'function') {
      return Promise.resolve(AceLab.selectSession(sid)).catch(() => {});
    }
    return Promise.resolve();
  }

  function parseEventPayloadObj(payload) {
    if (!payload) return null;
    if (typeof payload === 'object') return payload;
    if (typeof payload === 'string') {
      const trimmed = payload.trim();
      if (!trimmed || trimmed[0] !== '{') return null;
      try {
        const parsed = JSON.parse(trimmed);
        return (parsed && typeof parsed === 'object') ? parsed : null;
      } catch (err) {
        return null;
      }
    }
    return null;
  }

  function isStopStateDelta(summary, payload) {
    const obj = parseEventPayloadObj(payload);
    if (obj) {
      if (obj.stopped === true) return true;
      if (obj.attention_state === 'idle') return true;
    }
    const lower = String(summary || '').toLowerCase();
    if (lower.includes('stopped') && (lower.includes('prompt_queue preserved') || lower.includes('stop all'))) {
      return true;
    }
    return false;
  }

  function parseStreamDeltaFrame(frame) {
    let delta = {};
    if (frame && typeof frame.payload === 'string' && frame.payload.trim() !== '') {
      try {
        delta = JSON.parse(frame.payload);
      } catch (err) {
        delta = { kind: frame.kind || 'text_delta', text: frame.payload };
      }
    } else if (frame && frame.payload && typeof frame.payload === 'object') {
      delta = frame.payload;
    }
    const kind = String(delta.delta_kind || delta.kind || delta.type || (frame && frame.kind) || '');
    const turnSeq = Number((frame && frame.turn_seq) || delta.turn_seq || 0);
    const updateSeq = Number(delta.update_seq || 0);
    return { delta, kind, turnSeq, updateSeq };
  }

  function applyStreamDeltaToLive(live, sid, kind, delta, frame, updateSeq) {
    if (!live) return false;
    if (!Array.isArray(live.steps)) live.steps = [];
    if (updateSeq > 0 && live.lastUpdateSeq > 0 && updateSeq <= live.lastUpdateSeq) {
      return false;
    }
    if (updateSeq > live.lastUpdateSeq) {
      live.lastUpdateSeq = updateSeq;
    }
    const deltaTsMs = Number(delta.ts_ms);
    const stepTsMs = (Number.isFinite(deltaTsMs) && deltaTsMs > 0) ? deltaTsMs : Date.now();

    if (kind === 'turn_reset') {
      pruneLiveCollapsedOutputs(live.id);
      live.phase = 'starting';
      live.startedAtMs = stepTsMs;
      live.thinking = { text: '', startedAtMs: 0, durationSec: 0, expanded: false, userPinned: false };
      live.steps = [];
      live.tools = [];
      live.text = '';
      live.usage = null;
      live.traceCollapsed = currentThinkingDisplay() === 'always_collapsed';
      live.traceUserPinned = false;
      live.traceCollapsedByKey = {};
      live.traceUserPinnedByKey = {};
      live.traceVer = (live.traceVer || 0) + 1;
      live.proseVer = (live.proseVer || 0) + 1;
    } else if (kind === 'thought_delta' || kind === 'thinking_delta' || kind === 'reasoning_delta') {
      const chunk = String(delta.text ?? delta.delta ?? delta.reasoning ?? '');
      if (!live.thinking.startedAtMs) live.thinking.startedAtMs = Date.now();
      live.thinking.text += chunk;
      live.phase = 'thinking';
      if (typeof delta.duration_sec === 'number') {
        live.thinking.durationSec = delta.duration_sec;
      } else if (typeof delta.thinking_ms === 'number') {
        live.thinking.durationSec = delta.thinking_ms / 1000;
      } else {
        live.thinking.durationSec = Math.max(0.1, (Date.now() - live.thinking.startedAtMs) / 1000);
      }

      const reqStepID = String(delta.step_id || '').trim();
      const thinkDisp = currentThinkingDisplay();
      const defaultExpanded = thinkDisp !== 'always_collapsed';
      let step = null;
      if (reqStepID) {
        step = live.steps.find((st) => st && st.kind === 'thinking' && st.id === reqStepID) || null;
      } else if (live.steps.length > 0 && live.steps[live.steps.length - 1].kind === 'thinking') {
        step = live.steps[live.steps.length - 1];
      }
      if (!step) {
        collapseUnpinnedThinkingSteps(live);
        const thCount = live.steps.filter((st) => st && st.kind === 'thinking').length;
        step = {
          kind: 'thinking',
          id: reqStepID || `th-${thCount + 1}`,
          text: '',
          startedAtMs: stepTsMs,
          durationSec: 0,
          expanded: defaultExpanded,
          userPinned: false
        };
        live.steps.push(step);
      }
      step.text += chunk;
      if (!step.startedAtMs) step.startedAtMs = Date.now();
      if (typeof delta.step_thinking_ms === 'number' && delta.step_thinking_ms > 0) {
        step.durationSec = delta.step_thinking_ms / 1000;
      } else if (typeof delta.duration_sec === 'number' && delta.duration_sec > 0) {
        step.durationSec = delta.duration_sec;
      } else if (typeof delta.thinking_ms === 'number' && delta.thinking_ms > 0 && live.steps.filter((st) => st && st.kind === 'thinking').length === 1) {
        step.durationSec = delta.thinking_ms / 1000;
      } else {
        step.durationSec = Math.max(0.1, (Date.now() - step.startedAtMs) / 1000);
      }
      if (!step.userPinned) {
        step.expanded = defaultExpanded;
      }
      live.traceVer = (live.traceVer || 0) + 1;
    } else if (kind === 'text_delta' || kind === 'message_delta' || kind === 'delta') {
      const chunk = String(delta.text ?? delta.delta ?? (frame && frame.summary) ?? '');
      collapseUnpinnedThinkingSteps(live);
      if (live.phase === 'thinking') {
        if (live.thinking.startedAtMs && !live.thinking.durationSec) {
          live.thinking.durationSec = (Date.now() - live.thinking.startedAtMs) / 1000;
        }
        live.traceVer = (live.traceVer || 0) + 1;
      }
      live.phase = 'streaming';
      const startOff = live.text.length;
      live.text += chunk;
      if (chunk.length > 0) {
        const reqStepID = String(delta.step_id || '').trim();
        if (reqStepID) {
          const existingTextStep = live.steps.find((st) => st && st.kind === 'text' && st.id === reqStepID) || null;
          if (existingTextStep) {
            const endOff = live.text.length;
            const prevOff = Number(existingTextStep.text_offset || 0);
            existingTextStep.text_len = Math.max(
              Number(existingTextStep.text_len || 0) + chunk.length,
              Math.max(0, endOff - prevOff)
            );
          } else {
            const hasExplicitOff = delta.text_offset !== undefined && delta.text_offset !== null && delta.text_offset !== '';
            const parsedOff = hasExplicitOff ? Number(delta.text_offset) : NaN;
            const stepOff = Number.isFinite(parsedOff) && parsedOff >= 0 ? Math.floor(parsedOff) : startOff;
            live.steps.push({
              kind: 'text',
              id: reqStepID,
              text_offset: stepOff,
              text_len: chunk.length,
              startedAtMs: stepTsMs
            });
          }
        } else if (live.steps.length > 0 && live.steps[live.steps.length - 1] && live.steps[live.steps.length - 1].kind === 'text') {
          live.steps[live.steps.length - 1].text_len = Number(live.steps[live.steps.length - 1].text_len || 0) + chunk.length;
        } else {
          const txCount = live.steps.filter((st) => st && st.kind === 'text').length;
          live.steps.push({
            kind: 'text',
            id: `tx-${txCount + 1}`,
            text_offset: startOff,
            text_len: chunk.length,
            startedAtMs: stepTsMs
          });
        }
      }
      live.proseVer = (live.proseVer || 0) + 1;
    } else if (kind === 'tool_upsert' || kind === 'tool_call' || kind === 'tool_call_update') {
      collapseUnpinnedThinkingSteps(live);
      if (live.phase !== 'streaming') live.phase = 'tool';
      const toolObj = (delta.tool && typeof delta.tool === 'object') ? delta.tool : delta;
      const norm = upsertLiveTool(live, toolObj);
      if (norm && !live.steps.some((st) => st && st.kind === 'tool' && st.id === norm.id)) {
        live.steps.push({ kind: 'tool', id: norm.id });
      }
      live.traceVer = (live.traceVer || 0) + 1;
    } else if (kind === 'steer_inject') {
      collapseUnpinnedThinkingSteps(live);
      const stepId = String(delta.step_id || '').trim() || `st-${live.steps.filter((s) => s && s.kind === 'steer').length + 1}`;
      if (!live.steps.some((st) => st && st.kind === 'steer' && st.id === stepId)) {
        live.steps.push({
          kind: 'steer',
          id: stepId,
          text: String(delta.text || ''),
          text_offset: Number(delta.text_offset || 0),
          startedAtMs: stepTsMs
        });
      }
      live.traceVer = (live.traceVer || 0) + 1;
      live.proseVer = (live.proseVer || 0) + 1;
    } else if (kind === 'usage' || kind === 'usage_update') {
      live.usage = delta.usage || delta;
      const pct = Number(
        delta.context_pct ??
        (live.usage && (live.usage.context_pct ?? live.usage.context_usage_pct ?? live.usage.usage_pct ?? live.usage.percent)) ??
        NaN
      );
      if (Number.isFinite(pct) && state.currentSession && state.currentSession.id === sid) {
        state.currentSession.context_usage_pct = Math.round(pct);
        if (typeof AceLab.renderTopStatus === 'function') AceLab.renderTopStatus();
      }
    } else {
      return false;
    }
    return true;
  }

  function ensureLiveTurn(sessionID, turnSeq) {
    let live = state.liveTurns[sessionID];
    if (!live || (turnSeq > 0 && live.turnSeq > 0 && live.turnSeq !== turnSeq)) {
      live = createLiveTurnState(sessionID, turnSeq, Date.now(), 0);
      state.liveTurns[sessionID] = live;
    }
    if (!Array.isArray(live.steps)) live.steps = [];
    if (turnSeq > 0 && !live.turnSeq) live.turnSeq = turnSeq;
    return live;
  }

  function currentThinkingDisplay() {
    if (typeof AceLab.currentThinkingDisplay === 'function' && AceLab.currentThinkingDisplay !== currentThinkingDisplay) {
      return AceLab.currentThinkingDisplay();
    }
    const mode = state.settings && state.settings.thinking_display;
    if (mode === 'always_expanded' || mode === 'always_collapsed') return mode;
    return 'collapse_on_reply';
  }

  function collapseUnpinnedThinkingSteps(live) {
    if (!live) return false;
    if (currentThinkingDisplay() === 'always_expanded') return false;
    let changed = false;
    if (live.thinking && !live.thinking.userPinned && live.thinking.expanded) {
      live.thinking.expanded = false;
      changed = true;
    }
    if (Array.isArray(live.steps)) {
      for (const st of live.steps) {
        if (st && st.kind === 'thinking' && !st.userPinned && st.expanded) {
          st.expanded = false;
          changed = true;
        }
      }
    }
    if (changed) {
      live.traceVer = (live.traceVer || 0) + 1;
    }
    return changed;
  }

  function upsertLiveTool(live, rawTool) {
    const norm = normalizeToolCall(rawTool, live.tools.length);
    if (!norm) return null;
    const idx = live.tools.findIndex((t) => t.id === norm.id);
    if (idx < 0) {
      live.tools.push(norm);
    } else {
      const prev = live.tools[idx];
      live.tools[idx] = {
        id: prev.id,
        kind: (rawTool.kind || rawTool.tool_kind || rawTool.name || rawTool.tool_name || rawTool.title) ? norm.kind : prev.kind,
        name: (rawTool.name || rawTool.tool_name || rawTool.title) ? norm.name : prev.name,
        target: norm.target || prev.target,
        status: rawTool.status ? norm.status : prev.status,
        duration: norm.duration || prev.duration,
        added: norm.added || prev.added,
        removed: norm.removed || prev.removed,
        diff: norm.diff || prev.diff,
        input: norm.input || prev.input,
        output: norm.output || prev.output,
        startedAtMs: norm.startedAtMs || prev.startedAtMs || 0,
        durationMs: norm.durationMs || prev.durationMs || 0
      };
    }
    return norm;
  }

  function ingestStreamDelta(frame) {
    if (!frame || !frame.session_id) return false;
    const sid = frame.session_id;
    const isMain = !state.draft && sid === state.currentSessionId;
    const isSide = Boolean(state.sideSessionId && sid === state.sideSessionId);
    if (!isMain && !isSide) return false;
    if (state.stoppingSessions && state.stoppingSessions.has(sid)) return false;

    const { delta, kind, turnSeq, updateSeq } = parseStreamDeltaFrame(frame);

    const stoppedSeq = Number((state.stoppedTurnSeqs && state.stoppedTurnSeqs[sid]) || 0);
    if (stoppedSeq > 0) {
      if (turnSeq > 0 && turnSeq <= stoppedSeq) {
        return false;
      }
      if (kind === 'turn_start' || turnSeq > stoppedSeq) {
        delete state.stoppedTurnSeqs[sid];
        if (state.stoppedTurnEpoch) delete state.stoppedTurnEpoch[sid];
      }
    }

    const sess = isSide ? state.sideSession : findSessionForSync(sid);
    if (!state.liveTurns[sid] && kind !== 'turn_start' && sess && sess.attention_state !== 'running') {
      return false;
    }

    const prevLive = state.liveTurns[sid] || null;
    const prevTurnSeq = prevLive ? prevLive.turnSeq : -1;

    const syncTimelineIfMoved = (liveObj) => {
      if (!isMain) return;
      if (prevLive && prevTurnSeq === liveObj.turnSeq) return;
      const hasPost = (state.promptQueue && state.promptQueue.length > 0) ||
        (state.optimisticMessages || []).some((m) => m.sessionId === sid && (m.delivery === 'steer' || m.delivery === 'queue')) ||
        (liveObj.turnSeq > 0 && (state.events || []).some((e) => e.kind === 'user_steer' && Number(e.turn_seq) === Number(liveObj.turnSeq)));
      if (hasPost && typeof AceLab.renderTimeline === 'function') {
        AceLab.renderTimeline();
        if (typeof AceLab.renderInlineSwarmCard === 'function') {
          AceLab.renderInlineSwarmCard();
        }
      }
    };

    if (kind === 'turn_start') {
      const live = createLiveTurnState(
        sid,
        turnSeq,
        Number(delta.started_at_ms || delta.ts_ms) || Date.now(),
        updateSeq,
        { hydratedBase: true }
      );
      state.liveTurns[sid] = live;
      if (prevLive && prevLive.id !== live.id) pruneLiveCollapsedOutputs(prevLive.id);
      syncTimelineIfMoved(live);
      if (isMain) scheduleLivePatch();
      if (isSide && typeof AceLab.renderSideSessionLiveTurn === 'function') {
        AceLab.renderSideSessionLiveTurn();
      }
      if (!isSide) {
        const reconciled = reconcileRunningSessionBuckets(sid, {
          attention_state: 'running',
          turn_count: turnSeq
        });
        if (reconciled) {
          if (typeof AceLab.renderSidebar === 'function') AceLab.renderSidebar();
          if (typeof AceLab.renderTopStatus === 'function') AceLab.renderTopStatus();
        }
      }
      return true;
    }

    let live = state.liveTurns[sid];
    let createdMidStreamShell = false;
    if (!live || (turnSeq > 0 && live.turnSeq > 0 && live.turnSeq !== turnSeq)) {
      live = createLiveTurnState(sid, turnSeq, Date.now(), 0, { hydratedBase: false });
      state.liveTurns[sid] = live;
      createdMidStreamShell = true;
    } else {
      if (!Array.isArray(live.steps)) live.steps = [];
      if (turnSeq > 0 && !live.turnSeq) live.turnSeq = turnSeq;
    }

    syncTimelineIfMoved(live);
    if (updateSeq > 0 && live.lastUpdateSeq > 0 && updateSeq <= live.lastUpdateSeq) {
      return false;
    }

    const applied = applyStreamDeltaToLive(live, sid, kind, delta, frame, updateSeq);
    if (!applied) {
      if (createdMidStreamShell) {
        if (prevLive) state.liveTurns[sid] = prevLive;
        else delete state.liveTurns[sid];
      }
      return false;
    }

    if (!live.hydratedBase) {
      if (!Array.isArray(live.pendingDeltas)) live.pendingDeltas = [];
      if (live.pendingDeltas.length < MAX_PENDING_DELTAS) {
        live.pendingDeltas.push(frame);
        if (live.pendingDeltas.length >= MAX_PENDING_DELTAS) {
          live.pendingDeltasOverflowed = true;
        }
      } else {
        live.pendingDeltasOverflowed = true;
      }
    }

    if (isMain) {
      scheduleLivePatch();
    }
    if (isSide && typeof AceLab.renderSideSessionLiveTurn === 'function') {
      AceLab.renderSideSessionLiveTurn();
    }
    return true;
  }

  function hydrateActiveTurn(sessionID, snap) {
    if (!sessionID) return;
    if (!snap || typeof snap !== 'object') {
      const sess = findSessionForSync(sessionID);
      const attn = sess ? String(sess.attention_state || '') : '';
      const existing = state.liveTurns[sessionID];
      const shouldDelete = attn === 'waiting_exec' || (attn !== 'running' && !hasInFlightOptimisticLiveTurn(existing));
      if (shouldDelete) {
        pruneLiveCollapsedOutputs(existing && existing.id);
        delete state.liveTurns[sessionID];
        if (sessionID === state.currentSessionId) {
          if (typeof AceLab.patchLiveTurnNode === 'function') AceLab.patchLiveTurnNode();
          if (typeof AceLab.renderComposerActions === 'function') AceLab.renderComposerActions();
        }
        if (state.sideSessionId && sessionID === state.sideSessionId && typeof AceLab.renderSideSessionLiveTurn === 'function') {
          AceLab.renderSideSessionLiveTurn();
        }
      }
      return;
    }
    const existing = state.liveTurns[sessionID] || null;
    const snapTurnSeq = Number(snap.turn_seq || 0);
    const snapSeq = Number(snap.update_seq || 0);
    const isStopping = Boolean(state.stoppingSessions && state.stoppingSessions.has(sessionID));
    const stoppedSeq = Number((state.stoppedTurnSeqs && state.stoppedTurnSeqs[sessionID]) || 0);
    if (isStopping || (stoppedSeq > 0 && snapTurnSeq > 0 && snapTurnSeq <= stoppedSeq)) {
      if (existing && stoppedSeq > 0 && Number(existing.turnSeq || 0) <= stoppedSeq) {
        pruneLiveCollapsedOutputs(existing.id);
        delete state.liveTurns[sessionID];
        if (sessionID === state.currentSessionId) {
          if (typeof AceLab.patchLiveTurnNode === 'function') AceLab.patchLiveTurnNode();
          if (typeof AceLab.renderComposerActions === 'function') AceLab.renderComposerActions();
        }
      }
      return;
    }
    if (stoppedSeq > 0 && snapTurnSeq > stoppedSeq && state.stoppedTurnSeqs) {
      delete state.stoppedTurnSeqs[sessionID];
      if (state.stoppedTurnEpoch) delete state.stoppedTurnEpoch[sessionID];
    }
    const sameTurn = Boolean(existing && existing.turnSeq === snapTurnSeq);
    if (sameTurn && existing.hydratedBase && existing.lastUpdateSeq >= snapSeq) {
      return;
    }

    const prevThinkStepsById = new Map();
    if (sameTurn && Array.isArray(existing.steps)) {
      for (const prevSt of existing.steps) {
        if (prevSt && prevSt.kind === 'thinking' && prevSt.id) {
          prevThinkStepsById.set(prevSt.id, prevSt);
        }
      }
    }

    const toolsRaw = Array.isArray(snap.tool_calls) ? snap.tool_calls : (Array.isArray(snap.tools) ? snap.tools : []);
    const tools = toolsRaw.map((t, i) => normalizeToolCall(t, i)).filter(Boolean);
    const thoughtText = String(snap.thinking || snap.reasoning || snap.thought || '');
    const text = String(snap.text || snap.assistant_text || '');
    const startedAtMs = Number(snap.started_at_ms || Date.now());
    const thinkMs = Number(snap.thinking_ms || 0);
    const thinkSec = typeof snap.thinking_duration_sec === 'number'
      ? snap.thinking_duration_sec
      : (thinkMs > 0 ? thinkMs / 1000 : (thoughtText ? Math.max(0.1, (Date.now() - startedAtMs) / 1000) : 0));

    let phase = String(snap.phase || '');
    if (!phase) {
      if (text) phase = 'streaming';
      else if (tools.length) phase = 'tool';
      else if (thoughtText) phase = 'thinking';
      else phase = 'starting';
    }

    const thinkDisp = currentThinkingDisplay();
    const hydratedExpanded = thinkDisp === 'always_expanded';

    const buildThinkingStep = (id, stepText, durationSec, stepStartMs) => {
      const prevSt = prevThinkStepsById.get(id);
      const userPinned = Boolean(prevSt && prevSt.userPinned);
      const expanded = prevSt ? Boolean(prevSt.expanded) : hydratedExpanded;
      return {
        kind: 'thinking',
        id,
        text: stepText,
        startedAtMs: Number(stepStartMs || 0) || (id === 'th-1' ? startedAtMs : 0),
        durationSec,
        expanded: userPinned ? expanded : hydratedExpanded,
        userPinned
      };
    };

    const steps = [];
    if (Array.isArray(snap.steps) && snap.steps.length > 0) {
      let thIdx = 0;
      let stIdx = 0;
      let txIdx = 0;
      for (const rawSt of snap.steps) {
        if (!rawSt || typeof rawSt !== 'object') continue;
        if (rawSt.kind === 'thinking') {
          thIdx++;
          const stMs = Number(rawSt.thinking_ms || 0);
          const stSec = typeof rawSt.duration_sec === 'number'
            ? rawSt.duration_sec
            : (stMs > 0 ? stMs / 1000 : 0);
          steps.push(buildThinkingStep(
            String(rawSt.id || `th-${thIdx}`),
            String(rawSt.text || ''),
            stSec,
            Number(rawSt.started_at_ms || rawSt.ts_ms || 0)
          ));
        } else if (rawSt.kind === 'tool' && rawSt.id) {
          steps.push({
            kind: 'tool',
            id: String(rawSt.id),
            startedAtMs: Number(rawSt.started_at_ms || rawSt.ts_ms || 0)
          });
        } else if (rawSt.kind === 'steer') {
          stIdx++;
          steps.push({
            kind: 'steer',
            id: String(rawSt.id || `st-${stIdx}`),
            text: String(rawSt.text || ''),
            text_offset: Number(rawSt.text_offset || 0),
            startedAtMs: Number(rawSt.started_at_ms || rawSt.ts_ms || 0)
          });
        } else if (rawSt.kind === 'text') {
          txIdx++;
          steps.push({
            kind: 'text',
            id: String(rawSt.id || `tx-${txIdx}`),
            text_offset: Number(rawSt.text_offset || 0),
            text_len: Number(rawSt.text_len || 0),
            startedAtMs: Number(rawSt.started_at_ms || rawSt.ts_ms || 0)
          });
        }
      }
    } else {
      if (thoughtText) {
        steps.push(buildThinkingStep('th-1', thoughtText, thinkSec));
      }
      for (const t of tools) {
        steps.push({ kind: 'tool', id: t.id });
      }
    }
    if (thinkDisp === 'collapse_on_reply' && phase === 'thinking' && steps.length > 0 && steps[steps.length - 1].kind === 'thinking') {
      if (!steps[steps.length - 1].userPinned) {
        steps[steps.length - 1].expanded = true;
      }
    }

    const prevThinking = sameTurn && existing.thinking ? existing.thinking : null;
    const thinkingPinned = Boolean(prevThinking && prevThinking.userPinned);
    const thinkingExpanded = thinkingPinned ? Boolean(prevThinking.expanded) : hydratedExpanded;

    const hydratedTraceCollapsed = (sameTurn && existing && typeof existing.traceCollapsed === 'boolean')
      ? existing.traceCollapsed
      : (thinkDisp === 'always_collapsed');
    const hydratedTracePinned = (sameTurn && existing) ? Boolean(existing.traceUserPinned) : false;
    const hydratedTraceCollapsedByKey = (sameTurn && existing && existing.traceCollapsedByKey && typeof existing.traceCollapsedByKey === 'object')
      ? Object.assign({}, existing.traceCollapsedByKey)
      : {};
    const hydratedTracePinnedByKey = (sameTurn && existing && existing.traceUserPinnedByKey && typeof existing.traceUserPinnedByKey === 'object')
      ? Object.assign({}, existing.traceUserPinnedByKey)
      : {};

    const live = {
      id: `live-${sessionID}-${snapTurnSeq}`,
      sessionID,
      turnSeq: snapTurnSeq,
      phase,
      startedAtMs,
      lastUpdateSeq: snapSeq,
      hydratedBase: true,
      pendingDeltas: [],
      pendingDeltasOverflowed: false,
      thinking: {
        text: thoughtText,
        startedAtMs: thoughtText ? startedAtMs : 0,
        durationSec: thinkSec,
        expanded: thinkingExpanded,
        userPinned: thinkingPinned
      },
      steps,
      tools,
      text,
      usage: snap.usage || null,
      traceVer: 1,
      traceCollapsed: hydratedTraceCollapsed,
      traceUserPinned: hydratedTracePinned,
      traceCollapsedByKey: hydratedTraceCollapsedByKey,
      traceUserPinnedByKey: hydratedTracePinnedByKey,
      proseVer: 1
    };
    state.liveTurns[sessionID] = live;

    if (sameTurn && Array.isArray(existing.pendingDeltas) && existing.pendingDeltas.length > 0) {
      for (const bFrame of existing.pendingDeltas) {
        const parsed = parseStreamDeltaFrame(bFrame);
        if (parsed.turnSeq > 0 && snapTurnSeq > 0 && parsed.turnSeq !== snapTurnSeq) continue;
        if (parsed.updateSeq <= snapSeq) continue;
        applyStreamDeltaToLive(live, sessionID, parsed.kind, parsed.delta, bFrame, parsed.updateSeq);
      }
    }
    if (sameTurn && existing && existing.pendingDeltasOverflowed) {
      if (sessionID === state.currentSessionId && !state.draft) {
        syncCurrentSessionStateAndRefresh(sessionID, 'state_delta');
      }
    }
  }

  function reconcileOptimisticUserEvent(sessionID, summary, payloadStr) {
    if (!Array.isArray(state.optimisticMessages) || state.optimisticMessages.length === 0) return;
    let clientID = '';
    const parsed = parseEventPayloadObj(payloadStr);
    if (parsed && parsed.client_id) {
      clientID = String(parsed.client_id).trim();
    }
    if (clientID) {
      const idx = state.optimisticMessages.findIndex((m) => m && m.clientId === clientID);
      if (idx >= 0) {
        state.optimisticMessages.splice(idx, 1);
      }
      return;
    }
    if (!sessionID) return;
    const trimmed = String(summary || '').trim();
    const isQueuedEvent = Boolean(parsed && parsed.queue_id);
    let idx = -1;
    if (isQueuedEvent) {
      idx = state.optimisticMessages.findIndex((m) =>
        m &&
        m.sessionId === sessionID &&
        m.delivery === 'queue' &&
        m.status !== 'failed' &&
        String(m.text || '').trim() === trimmed
      );
    }
    if (idx < 0) {
      idx = state.optimisticMessages.findIndex((m) =>
        m &&
        m.sessionId === sessionID &&
        m.status !== 'failed' &&
        String(m.text || '').trim() === trimmed
      );
    }
    if (idx >= 0) {
      state.optimisticMessages.splice(idx, 1);
    }
  }

  function extractFlowRunID(payload) {
    if (!payload) return '';
    if (typeof payload === 'object') {
      return String(payload.run_id || payload.flow_run_id || payload.id || '').trim();
    }
    const trimmed = String(payload).trim();
    if (!trimmed) return '';
    if (trimmed.startsWith('{')) {
      try {
        const parsed = JSON.parse(trimmed);
        if (parsed && typeof parsed === 'object') {
          return String(parsed.run_id || parsed.flow_run_id || parsed.id || '').trim();
        }
      } catch (err) {
        // Fall back to trimmed payload string.
      }
    }
    return trimmed;
  }

  const FLOW_REFRESH_COALESCE_MS = 80;
  let flowRefreshTimer = null;
  let flowRefreshTrailing = false;

  function scheduleCoalescedFlowRefresh() {
    if (!flowRefreshTimer) {
      flowRefreshTrailing = false;
      refreshFlowList().catch(() => {});
      loadBootstrap(true).catch(() => {});
      flowRefreshTimer = setTimeout(() => {
        flowRefreshTimer = null;
        if (flowRefreshTrailing) {
          flowRefreshTrailing = false;
          refreshFlowList().catch(() => {});
          loadBootstrap(true).catch(() => {});
        }
      }, FLOW_REFRESH_COALESCE_MS);
      return;
    }
    flowRefreshTrailing = true;
  }

  function triggerFlowProgressSideEffects(kind, sessionID, payload) {
    scheduleCoalescedFlowRefresh();
    const runID = extractFlowRunID(payload);
    if (kind === 'flow_progress' && runID) {
      loadFlow(runID).catch(() => {});
    }
    if (
      state.selectedRunId &&
      state.selectedNodeId &&
      (!runID || runID === state.selectedRunId) &&
      typeof AceLab.hydrateSelectedFlowNode === 'function'
    ) {
      Promise.resolve(AceLab.hydrateSelectedFlowNode({ silent: true })).catch(() => {});
    }
    if (state.currentSessionId && sessionID === state.currentSessionId) {
      syncCurrentSessionStateAndRefresh(state.currentSessionId, kind);
    }
  }

  function isFlowFailureEvent(summary, payload) {
    const sumLower = String(summary || '').toLowerCase();
    if (sumLower.includes('fail') || sumLower.includes('error') || sumLower.includes('infra_error')) {
      return true;
    }
    if (payload && typeof payload === 'object') {
      const st = String(payload.status || payload.state || '').toLowerCase();
      return st === 'failed' || st === 'infra_error' || st === 'error' || Boolean(payload.failed) || Boolean(payload.error);
    }
    const rawStr = String(payload || '').trim();
    if (!rawStr) return false;
    if (rawStr.startsWith('{')) {
      try {
        const parsed = JSON.parse(rawStr);
        if (parsed && typeof parsed === 'object') {
          const st = String(parsed.status || parsed.state || '').toLowerCase();
          if (st === 'failed' || st === 'infra_error' || st === 'error' || Boolean(parsed.failed) || Boolean(parsed.error)) {
            return true;
          }
        }
      } catch (err) {
        // Fall back to substring check.
      }
    }
    const payLower = rawStr.toLowerCase();
    return payLower.includes('fail') || payLower.includes('infra_error') || payLower.includes('"error"');
  }

  function maybeNotifyLiveEvent(raw, kind, sessionID, summary, payload) {
    if (typeof AceLab.triggerBrowserNotification !== 'function') return;
    const isFlowWorkerTarget = Boolean(
      sessionID && (
        String(sessionID).trim().startsWith('flow:') ||
        (typeof AceLab.findSessionByID === 'function' && typeof AceLab.isFlowCreatedSession === 'function' && AceLab.isFlowCreatedSession(AceLab.findSessionByID(sessionID)))
      )
    );
    if (isFlowWorkerTarget && kind !== 'flow_node_done') return;
    const sumText = String(summary || '').trim();
    const sumLower = sumText.toLowerCase();
    let title = '';
    let body = sumText;
    let severity = 'all';

    if (kind === 'handoff_card') {
      severity = 'critical';
      title = 'Ace Lab · Handoff required';
      body = sumText || 'A session raised a handoff card and needs your decision.';
    } else if (kind === 'error') {
      severity = 'attention';
      title = 'Ace Lab · Error';
      body = sumText || 'A session encountered an error.';
    } else if (kind === 'state_delta') {
      if (sumLower.includes('cleared') || sumLower.includes('unlocked')) return;
      if (!sumLower.includes('3-strike') && !sumLower.includes('locked')) return;
      severity = 'critical';
      title = 'Ace Lab · Session locked';
      body = sumText || 'Editing is locked after consecutive gate failures.';
    } else if (kind === 'flow_node_done') {
      if (!isFlowFailureEvent(summary, payload)) return;
      // Resolve the flow run and skip when the run is still continuing or already finished.
      let runID = '';
      const runMatch = /\bflow\s+(\S+)\s+node\b/i.exec(sumText);
      if (runMatch) runID = String(runMatch[1] || '').trim();
      if (!runID && payload && (typeof payload === 'object' || String(payload).trim().startsWith('{'))) {
        runID = extractFlowRunID(payload);
      }
      const run = runID && state.flowsByID ? state.flowsByID[runID] : null;
      if (run) {
        const runStatus = String(run.status || '').trim().toLowerCase();
        if (runStatus && runStatus !== 'failed') return;
      }
      const sid = String(
        sessionID || (run && run.origin_session_id ? run.origin_session_id : '') || ''
      ).trim();
      if (sid) {
        let attn = '';
        const sess = typeof AceLab.findSessionByID === 'function' ? AceLab.findSessionByID(sid) : null;
        if (sess && sess.attention_state) {
          attn = String(sess.attention_state).trim().toLowerCase();
        }
        if (!attn && run && run.origin_session_attention_state) {
          attn = String(run.origin_session_attention_state).trim().toLowerCase();
        }
        if (attn) {
          const unable = typeof AceLab.isSessionUnableToContinue === 'function'
            ? Boolean(AceLab.isSessionUnableToContinue(attn))
            : (attn === 'blocked' || attn === 'errored');
          if (!unable) return;
        }
      }
      severity = 'attention';
      title = 'Ace Lab · Flow node failed';
      body = sumText || 'A flow node failed.';
    } else if (kind === 'assistant_message') {
      if (typeof document === 'undefined' || !document || document.hidden !== true) return;
      severity = 'all';
      const sess = typeof AceLab.findSessionByID === 'function' ? AceLab.findSessionByID(sessionID) : null;
      title = sess && sess.title ? `Ace Lab · ${sess.title}` : 'Ace Lab · Reply ready';
      body = sumText ? sumText.slice(0, 140) : 'Assistant finished responding.';
    } else {
      return;
    }

    const notifyLevel = String((state.settings && state.settings.notify_level) || 'all').trim();
    if (notifyLevel === 'critical' && severity !== 'critical') {
      return;
    }
    if (notifyLevel === 'attention' && severity === 'all') {
      return;
    }

    const notifyDetail = String((state.settings && state.settings.notify_detail) || 'full').trim();
    if (notifyDetail === 'summary') {
      body = '';
    } else if (notifyDetail === 'minimal') {
      title = 'Ace Lab';
      body = '';
    }

    AceLab.triggerBrowserNotification(title, body, {
      seq: raw.seq,
      tag: sessionID ? `ace-lab-${sessionID}` : `ace-lab-${kind}`,
      onClick: () => {
        try {
          if (typeof window !== 'undefined' && window && typeof window.focus === 'function') {
            window.focus();
          }
          if (sessionID && typeof AceLab.switchView === 'function' && typeof AceLab.selectSession === 'function') {
            AceLab.switchView('chat');
            AceLab.selectSession(sessionID).catch(() => {});
          }
        } catch (err) {
          // Ignore focus/navigation errors.
        }
      }
    });
  }

  function parseJSONPayload(rawPayload) {
    if (!rawPayload) return null;
    if (typeof rawPayload === 'object') return rawPayload;
    if (typeof rawPayload === 'string') {
      const trimmed = rawPayload.trim();
      if (!trimmed) return null;
      try {
        const parsed = JSON.parse(trimmed);
        return (parsed && typeof parsed === 'object') ? parsed : null;
      } catch (err) {
        return null;
      }
    }
    return null;
  }

  function handleProjectsUpdated(rawPayload) {
    const payload = parseJSONPayload(rawPayload);
    if (!payload || !Array.isArray(payload.projects)) return false;
    state.projects = payload.projects;
    let filterReset = false;
    if (
      state.projectFilter &&
      state.projectFilter !== 'ALL' &&
      state.projectFilter !== 'GENERAL' &&
      !state.projects.some((p) => p && (p.monogram === state.projectFilter || p.id === state.projectFilter))
    ) {
      state.projectFilter = 'ALL';
      filterReset = true;
    }
    if (state.settingsPayload && state.settingsPayload.system_info) {
      state.settingsPayload.system_info.projects_count = payload.projects.length;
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
    if (state.modalKind === 'projects') {
      if (typeof AceLab.refreshProjectsModalPreserveDraft === 'function') {
        Promise.resolve(AceLab.refreshProjectsModalPreserveDraft()).catch(() => {});
      } else if (typeof AceLab.openModal === 'function') {
        Promise.resolve(AceLab.openModal('projects')).catch(() => {});
      }
    }
    return true;
  }

  function reconcileStoppedSessionBuckets(sid) {
    if (!sid || !state.sessionsBuckets || typeof state.sessionsBuckets !== 'object') return false;
    const activeList = Array.isArray(state.sessionsBuckets.active_now) ? state.sessionsBuckets.active_now : [];
    const recentList = Array.isArray(state.sessionsBuckets.recent) ? state.sessionsBuckets.recent : [];
    let moved = null;
    const nextActive = [];
    for (const s of activeList) {
      if (s && s.id === sid) {
        s.attention_state = 'idle';
        if (!moved) moved = s;
      } else if (s) {
        nextActive.push(s);
      }
    }
    let changed = nextActive.length !== activeList.length;
    if (changed) {
      state.sessionsBuckets.active_now = nextActive;
    }
    if (moved) {
      const nextRecent = recentList.slice();
      const existingIdx = nextRecent.findIndex((s) => s && s.id === sid);
      if (existingIdx >= 0) {
        nextRecent[existingIdx] = Object.assign({}, nextRecent[existingIdx], moved, { attention_state: 'idle' });
      } else {
        nextRecent.push(moved);
      }
      nextRecent.sort((a, b) => Number((b && b.updated_at) || 0) - Number((a && a.updated_at) || 0));
      state.sessionsBuckets.recent = nextRecent;
    } else {
      for (const s of recentList) {
        if (s && s.id === sid && (s.attention_state === 'running' || s.attention_state === 'waiting_exec')) {
          s.attention_state = 'idle';
          changed = true;
        }
      }
    }
    const activeLen = Array.isArray(state.sessionsBuckets.active_now) ? state.sessionsBuckets.active_now.length : 0;
    if (state.workersSummary && typeof state.workersSummary === 'object') {
      if (state.workersSummary.running !== activeLen) {
        state.workersSummary = Object.assign({}, state.workersSummary, { running: activeLen });
        changed = true;
      }
    } else {
      state.workersSummary = { warm: 0, max_warm: 0, running: activeLen };
      changed = true;
    }
    return changed;
  }

  function reconcileRunningSessionBuckets(sid, patch) {
    if (!sid || !state.sessionsBuckets || typeof state.sessionsBuckets !== 'object') return false;
    if (state.stoppingSessions && state.stoppingSessions.has(sid)) return false;
    const buckets = state.sessionsBuckets;
    const activeList = Array.isArray(buckets.active_now) ? buckets.active_now : [];
    const recentList = Array.isArray(buckets.recent) ? buckets.recent : [];
    const attnList = Array.isArray(buckets.needs_attention) ? buckets.needs_attention : [];
    let existing = null;
    for (const list of [activeList, recentList, attnList]) {
      for (const s of list) {
        if (s && s.id === sid) {
          existing = s;
          break;
        }
      }
      if (existing) break;
    }
    if (!existing && state.currentSession && state.currentSession.id === sid) {
      existing = state.currentSession;
    }
    if (!existing) return false;
    if (existing.source === 'side_session') return false;

    const patchObj = patch && typeof patch === 'object' ? patch : null;
    const patchTurnCount = Number((patchObj && patchObj.turn_count) || 0);
    const existingTurnCount = Number(existing.turn_count || 0);
    let targetState = 'running';
    if (patchObj && (patchObj.attention_state === 'running' || patchObj.attention_state === 'waiting_exec')) {
      targetState = patchObj.attention_state;
    } else if (existing.attention_state === 'waiting_exec') {
      targetState = 'waiting_exec';
    }
    // A session waiting on a detached exec job must never be downgraded back to 'running'
    // by a same-turn turn_start or a stale bootstrap patch. Only a strictly newer turn or
    // an explicitly forced server-synced state (forceRunning) clears waiting_exec.
    if (
      existing.attention_state === 'waiting_exec' &&
      targetState === 'running' &&
      !(patchObj && patchObj.forceRunning === true) &&
      !(patchTurnCount > existingTurnCount)
    ) {
      targetState = 'waiting_exec';
    }

    const sigOf = (list) => (Array.isArray(list) ? list : [])
      .map((s) => (s ? `${s.id || ''}:${s.attention_state || ''}:${Number(s.turn_count || 0)}:${Number(s.updated_at || 0)}` : ''))
      .join(',');
    const signature = () => [
      sigOf(buckets.active_now),
      sigOf(buckets.recent),
      sigOf(buckets.needs_attention),
      String(Number((state.workersSummary && state.workersSummary.running) || 0)),
      state.currentSession && state.currentSession.id === sid
        ? `${state.currentSession.attention_state || ''}:${Number(state.currentSession.turn_count || 0)}`
        : ''
    ].join('|');
    const sigBefore = signature();

    const merged = Object.assign({}, existing, patchObj || {});
    // forceRunning is a reconcile directive only; never persist it on the session object.
    if (merged.forceRunning !== undefined) delete merged.forceRunning;
    merged.turn_count = Math.max(
      Number(existing.turn_count || 0),
      Number((patchObj && patchObj.turn_count) || 0)
    );
    merged.updated_at = Math.max(
      Number(existing.updated_at || 0),
      Number((patchObj && patchObj.updated_at) || 0)
    );
    merged.attention_state = targetState;

    // A running session must never stay duplicated in needs_attention / recent.
    if (attnList.some((s) => s && s.id === sid)) {
      buckets.needs_attention = attnList.filter((s) => !(s && s.id === sid));
    }
    if (recentList.some((s) => s && s.id === sid)) {
      buckets.recent = recentList.filter((s) => !(s && s.id === sid));
    }

    const nextActive = [];
    let placed = false;
    for (const s of activeList) {
      if (!s) continue;
      if (s.id === sid) {
        if (placed) continue;
        placed = true;
        nextActive.push(merged);
      } else {
        nextActive.push(s);
      }
    }
    if (!placed) nextActive.push(merged);
    nextActive.sort((a, b) => Number((b && b.updated_at) || 0) - Number((a && a.updated_at) || 0));
    buckets.active_now = nextActive;

    const activeLen = Array.isArray(buckets.active_now) ? buckets.active_now.length : 0;
    if (state.workersSummary && typeof state.workersSummary === 'object') {
      if (state.workersSummary.running !== activeLen) {
        state.workersSummary = Object.assign({}, state.workersSummary, { running: activeLen });
      }
    } else {
      state.workersSummary = { warm: 0, max_warm: 0, running: activeLen };
    }

    if (state.currentSession && state.currentSession.id === sid) {
      state.currentSession.attention_state = targetState;
      state.currentSession.turn_count = Math.max(
        Number(state.currentSession.turn_count || 0),
        Number(merged.turn_count || 0)
      );
    }
    return signature() !== sigBefore;
  }

  function parseNonNegNumber(val) {
    if (typeof val === 'number') return Number.isFinite(val) ? val : NaN;
    if (typeof val === 'string' && val.trim() !== '') {
      const n = Number(val);
      return Number.isFinite(n) ? n : NaN;
    }
    return NaN;
  }

  function clampStoppedTurnSeqForRewind(sessionID, payload) {
    if (!sessionID || !state.stoppedTurnSeqs || !state.stoppedTurnSeqs[sessionID]) return;
    const parsed = parseJSONPayload(payload);
    if (!parsed || parsed.reason !== 'rewind_both') return;
    let newTurns = NaN;
    if (Object.prototype.hasOwnProperty.call(parsed, 'new_turn_count')) {
      newTurns = parseNonNegNumber(parsed.new_turn_count);
    } else if (Object.prototype.hasOwnProperty.call(parsed, 'upto')) {
      newTurns = parseNonNegNumber(parsed.upto);
    } else if (Object.prototype.hasOwnProperty.call(parsed, 'turn_seq')) {
      const ts = parseNonNegNumber(parsed.turn_seq);
      if (Number.isFinite(ts) && ts >= 1) {
        newTurns = ts - 1;
      }
    }
    if (!Number.isFinite(newTurns) || newTurns < 0) return;
    const clampedTurns = Math.floor(newTurns);
    if (clampedTurns <= 0) {
      delete state.stoppedTurnSeqs[sessionID];
      if (state.stoppedTurnEpoch) delete state.stoppedTurnEpoch[sessionID];
    } else if (Number(state.stoppedTurnSeqs[sessionID]) > clampedTurns) {
      state.stoppedTurnSeqs[sessionID] = clampedTurns;
    }
  }

  function handleSessionOrQueueUpdated(kind, sessionID) {
    if (kind === 'session_updated') {
      loadBootstrap(true).catch(() => {});
    }
    if (state.currentSessionId && !state.draft && (!sessionID || sessionID === state.currentSessionId)) {
      syncCurrentSessionStateAndRefresh(state.currentSessionId, kind);
    }
    if (state.sideSessionId && sessionID && sessionID === state.sideSessionId) {
      if (typeof AceLab.refreshSideSession === 'function') {
        AceLab.refreshSideSession();
      }
    }
  }

  function ingestEvent(raw, triggerSideEffects, opts) {
    if (!raw || typeof raw.seq !== 'number') return false;
    const fromBootstrapDelta = Boolean(opts && opts.fromBootstrapDelta);
    const sessionID = raw.session_id || '';
    const kind = raw.kind || '';
    const summary = raw.summary !== undefined ? raw.summary : (raw.summary_text || '');
    const payload = raw.payload !== undefined ? raw.payload : (raw.payload_json || '');
    if (raw.seq === 0 && (kind === 'flow_progress' || kind === 'flow_node_done')) {
      if (triggerSideEffects === true) {
        triggerFlowProgressSideEffects(kind, sessionID, payload);
        maybeNotifyLiveEvent(raw, kind, sessionID, summary, payload);
      }
      return false;
    }
    if (raw.seq === 0 && (kind === 'queue_updated' || kind === 'session_updated')) {
      if (kind === 'session_updated') {
        clampStoppedTurnSeqForRewind(sessionID, payload);
      }
      if (triggerSideEffects) {
        handleSessionOrQueueUpdated(kind, sessionID);
      }
      return false;
    }
    if (raw.seq === 0 && kind === 'projects_updated') {
      if (triggerSideEffects !== false) {
        handleProjectsUpdated(payload);
      }
      return false;
    }
    if (raw.seq === 0 && kind === 'drafts_updated') {
      if (triggerSideEffects !== false && typeof AceLab.applyRemoteDraftEvent === 'function') {
        AceLab.applyRemoteDraftEvent(payload);
      }
      return false;
    }
    if (raw.seq === 0 && (kind === 'swarm_updated' || kind === 'swarm_entry')) {
      if (kind === 'swarm_updated') {
        if (typeof AceLab.handleSwarmUpdated === 'function') {
          AceLab.handleSwarmUpdated(raw);
        }
      } else if (typeof AceLab.handleSwarmEntry === 'function') {
        AceLab.handleSwarmEntry(raw);
      }
      return true;
    }
    if (raw.seq <= state.wsSnapshotFloorSeq || state.seenSeqs.has(raw.seq)) return false;
    state.seenSeqs.add(raw.seq);
    state.lastSeq = Math.max(state.lastSeq, raw.seq);
    if (state.seenSeqs.size > 4096) {
      const nextFloor = state.lastSeq - 2048;
      if (nextFloor > state.wsSnapshotFloorSeq) {
        state.wsSnapshotFloorSeq = nextFloor;
      }
      for (const seen of state.seenSeqs) {
        if (seen <= state.wsSnapshotFloorSeq) {
          state.seenSeqs.delete(seen);
        }
      }
    }

    if (kind === 'user_message' || kind === 'user_steer') {
      reconcileOptimisticUserEvent(sessionID, summary, payload);
      if (kind === 'user_message') {
        let queueID = '';
        const parsedPayload = parseEventPayloadObj(payload);
        if (parsedPayload && parsedPayload.queue_id) {
          queueID = String(parsedPayload.queue_id).trim();
        }
        if (queueID && typeof AceLab.markDequeuedQueueId === 'function') {
          AceLab.markDequeuedQueueId(queueID);
        }
        if (state.currentSessionId && sessionID === state.currentSessionId && Array.isArray(state.promptQueue) && state.promptQueue.length > 0) {
          const trimmed = String(summary || '').trim();
          const qIdx = queueID
            ? state.promptQueue.findIndex((pq) => pq && pq.id === queueID)
            : state.promptQueue.findIndex((pq) => pq && String(pq.content || '').trim() === trimmed);
          if (qIdx >= 0) {
            state.promptQueue.splice(qIdx, 1);
            if (typeof AceLab.renderQueuedStrip === 'function') AceLab.renderQueuedStrip();
          }
        }
      }
    }

    const evTurnSeq = Number(raw.turn_seq || 0);
    const live = state.liveTurns[sessionID];
    const isStaleTurnEvent = Boolean(live && live.turnSeq > 0 && evTurnSeq > 0 && evTurnSeq < live.turnSeq);
    if (kind === 'assistant_message' || kind === 'error') {
      if (live && !isStaleTurnEvent) {
        pruneLiveCollapsedOutputs(live.id);
        delete state.liveTurns[sessionID];
        if (sessionID === state.currentSessionId && typeof AceLab.renderComposerActions === 'function') {
          AceLab.renderComposerActions();
        }
      }
      if (
        kind === 'assistant_message' &&
        sessionID === state.currentSessionId &&
        !isStaleTurnEvent &&
        !state.draft
      ) {
        refreshCurrentSessionCardsAndStatus();
      }
      // A final assistant_message while the session is still flagged 'running' means the
      // ACP turn already finished and no further stop state_delta is coming: move the
      // session to 'idle' without recording stoppedTurnSeqs (a new turn may start at once).
      // Sessions in 'waiting_exec' are left alone because a detached exec job can outlive
      // the turn, and queued prompts keep the session running.
      // state.promptQueue is only known for the currently selected session, so the eager
      // running -> idle reconciliation is restricted to it: a background session with
      // queued follow-up turns must never be evicted from active_now here, it relies on
      // the server's authoritative session_updated(reason:"turn_idle"), which only fires
      // when prompt_queue is empty.
      // The knownTurnCount guard mirrors the state_delta path: a late or replayed
      // assistant_message carrying an older (or missing) turn_seq must not demote a
      // session whose turn_count has already advanced.
      if (
        kind === 'assistant_message' &&
        sessionID &&
        sessionID === state.currentSessionId &&
        !isStaleTurnEvent &&
        !fromBootstrapDelta
      ) {
        const knownSess = findSessionForSync(sessionID);
        const knownTurnCount = Number((knownSess && knownSess.turn_count) || 0);
        const isStaleAssistantTurn = knownTurnCount > 0 && (evTurnSeq === 0 || evTurnSeq < knownTurnCount);
        const queuedForSession = Array.isArray(state.promptQueue) && state.promptQueue.length > 0;
        if (!queuedForSession && !isStaleAssistantTurn) {
          const copies = [];
          const buckets = state.sessionsBuckets && typeof state.sessionsBuckets === 'object' ? state.sessionsBuckets : null;
          if (buckets) {
            for (const bucketKey of ['active_now', 'recent', 'needs_attention']) {
              const list = Array.isArray(buckets[bucketKey]) ? buckets[bucketKey] : [];
              for (const s of list) {
                if (s && s.id === sessionID) copies.push(s);
              }
            }
          }
          if (state.currentSession && state.currentSession.id === sessionID) {
            copies.push(state.currentSession);
          }
          const hasWaitingExec = copies.some((s) => s && s.attention_state === 'waiting_exec');
          const hasRunning = copies.some((s) => s && s.attention_state === 'running');
          if (!hasWaitingExec && hasRunning) {
            for (const s of copies) {
              if (s && s.attention_state === 'running') s.attention_state = 'idle';
            }
            if (state.currentSession && state.currentSession.id === sessionID) {
              state.currentSession.attention_state = 'idle';
            }
            for (const s of allSessionsFlat()) {
              if (s && s.id === sessionID && s.attention_state === 'running') {
                s.attention_state = 'idle';
              }
            }
            reconcileStoppedSessionBuckets(sessionID);
            if (typeof AceLab.renderSidebar === 'function') AceLab.renderSidebar();
            if (typeof AceLab.renderTopStatus === 'function') AceLab.renderTopStatus();
          }
        }
      }
    } else if (kind === 'state_delta' && isStopStateDelta(summary, payload)) {
      const knownSess = findSessionForSync(sessionID);
      const knownTurnCount = Number((knownSess && knownSess.turn_count) || 0);
      const knownRunning = Boolean(
        knownSess && (knownSess.attention_state === 'running' || knownSess.attention_state === 'waiting_exec')
      );
      const isStaleStopDelta = isStaleTurnEvent
        || (knownRunning && knownTurnCount > 0 && (evTurnSeq === 0 || evTurnSeq < knownTurnCount))
        || (fromBootstrapDelta && knownRunning);
      if (!isStaleStopDelta) {
        if (live) {
          pruneLiveCollapsedOutputs(live.id);
          delete state.liveTurns[sessionID];
        }
        if (sessionID && evTurnSeq > 0) {
          if (!state.stoppedTurnSeqs || typeof state.stoppedTurnSeqs !== 'object') {
            state.stoppedTurnSeqs = {};
          }
          const prevStoppedSeq = Number(state.stoppedTurnSeqs[sessionID] || 0);
          state.stoppedTurnSeqs[sessionID] = Math.max(prevStoppedSeq, evTurnSeq);
          if (evTurnSeq > prevStoppedSeq || !(state.stoppedTurnEpoch && state.stoppedTurnEpoch[sessionID])) {
            state.stopEpoch = Number(state.stopEpoch || 0) + 1;
            if (!state.stoppedTurnEpoch || typeof state.stoppedTurnEpoch !== 'object') {
              state.stoppedTurnEpoch = {};
            }
            state.stoppedTurnEpoch[sessionID] = state.stopEpoch;
          }
        }
        if (state.currentSession && state.currentSession.id === sessionID) {
          state.currentSession.attention_state = 'idle';
        }
        for (const s of allSessionsFlat()) {
          if (s && s.id === sessionID) {
            s.attention_state = 'idle';
          }
        }
        reconcileStoppedSessionBuckets(sessionID);
        if (typeof AceLab.renderSidebar === 'function') AceLab.renderSidebar();
        if (typeof AceLab.renderTopStatus === 'function') AceLab.renderTopStatus();
        if (sessionID === state.currentSessionId) {
          if (typeof AceLab.patchLiveTurnNode === 'function') AceLab.patchLiveTurnNode();
          if (typeof AceLab.renderComposerActions === 'function') AceLab.renderComposerActions();
        }
      }
    } else if (kind === 'session_updated') {
      clampStoppedTurnSeqForRewind(sessionID, payload);
    }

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
        if (typeof AceLab.renderInlineSwarmCard === 'function') {
          AceLab.renderInlineSwarmCard();
        }
        if (typeof AceLab.patchLiveTurnNode === 'function') {
          AceLab.patchLiveTurnNode();
        }
        if (state.pinnedToBottom) {
          const sc = el('chat-scroll');
          if (sc) sc.scrollTop = sc.scrollHeight;
        }
      }
      if (triggerSideEffects && (kind === 'handoff_card' || kind === 'visual_evidence' || kind === 'probe_result' || kind === 'state_delta' || kind === 'error' || kind === 'queue_updated' || kind === 'session_updated')) {
        syncCurrentSessionStateAndRefresh(state.currentSessionId, kind);
      }
    }
    if (state.sideSessionId && sessionID === state.sideSessionId) {
      if (typeof AceLab.handleSideSessionEvent === 'function') {
        AceLab.handleSideSessionEvent(raw);
      }
    }
    if (triggerSideEffects && (kind === 'flow_progress' || kind === 'flow_node_done')) {
      triggerFlowProgressSideEffects(kind, sessionID, payload);
    }
    if (triggerSideEffects === true) {
      maybeNotifyLiveEvent(raw, kind, sessionID, summary, payload);
    }
    return true;
  }

  let bootstrapInFlight = null;
  let bootstrapPending = false;
  let bootstrapPendingPreserve = true;

  function computeActiveFlowsSig(flows) {
    if (!Array.isArray(flows) || flows.length === 0) return '';
    return flows
      .map((f) => (f ? `${f.id || ''}:${f.status || ''}:${f.current_wave || 0}:${f.total_waves || 0}:${f.finished_at || 0}:${f.has_unresolved_failed ? 1 : 0}` : ''))
      .join('|');
  }

  async function runLoadBootstrapOnce(preserveSelection) {
    const isInitial = !state.hydrated;
    const afterSeq = isInitial ? 0 : state.lastSeq;
    const stopEpochAtStart = Number(state.stopEpoch || 0);
    const prevFlowsSig = state.activeFlowsSig || '';
    const data = await apiFetch(`/api/v1/bootstrap?after_seq=${encodeURIComponent(String(afterSeq))}`);
    state.projects = Array.isArray(data.projects) ? data.projects : [];
    if (state.projectFilter && state.projectFilter !== 'ALL' && state.projectFilter !== 'GENERAL') {
      const knownFilter = state.projects.some((p) => p && (p.monogram === state.projectFilter || p.id === state.projectFilter));
      if (!knownFilter) {
        state.projectFilter = 'ALL';
        if (typeof AceLab.saveProjectFilterToStorage === 'function') AceLab.saveProjectFilterToStorage('ALL');
      }
    }
    state.generalBucket = data.general_bucket || state.generalBucket;
    state.workersSummary = data.workers_summary || state.workersSummary;
    if (
      state.settingsPayload &&
      state.settingsPayload.system_info &&
      state.workersSummary &&
      typeof state.workersSummary.max_warm === 'number' &&
      state.workersSummary.max_warm > 0
    ) {
      state.settingsPayload.system_info.effective_max_warm_workers = state.workersSummary.max_warm;
    }
    state.quota = Array.isArray(data.quota) ? data.quota : [];
    state.quotaBuckets = Array.isArray(data.quota_buckets) ? data.quota_buckets : (state.quotaBuckets || []);
    const staleSwarmDetailIds = [];
    if (Array.isArray(data.swarms)) {
      state.swarms = data.swarms;
      for (let i = 0; i < data.swarms.length; i++) {
        const r = data.swarms[i];
        if (!r || !r.id) continue;
        const cached = (state.swarmsByID && typeof state.swarmsByID === 'object') ? state.swarmsByID[r.id] : null;
        const curMatch = (state.currentSwarm && state.currentSwarm.id === r.id) ? state.currentSwarm : null;
        if (!cached && !curMatch) continue;
        const prevStatus = cached ? cached.status : curMatch.status;
        const statusChanged = r.status !== undefined && String(prevStatus || '') !== String(r.status || '');
        const overlayTargets = [];
        if (cached) overlayTargets.push(cached);
        if (curMatch && curMatch !== cached) overlayTargets.push(curMatch);
        for (let ti = 0; ti < overlayTargets.length; ti++) {
          const target = overlayTargets[ti];
          if (r.status !== undefined) target.status = r.status;
          if (r.member_count !== undefined) target.member_count = r.member_count;
          if (r.done_count !== undefined) target.done_count = r.done_count;
          if (r.est_cost_usd !== undefined) target.est_cost_usd = r.est_cost_usd;
          if (r.anchor_adjudicated !== undefined) target.anchor_adjudicated = r.anchor_adjudicated;
          if (r.finished_at !== undefined) target.finished_at = r.finished_at;
        }
        if (statusChanged) {
          staleSwarmDetailIds.push(r.id);
        }
      }
    } else {
      state.swarms = state.swarms || [];
    }
    state.offloadLeases = Array.isArray(data.offload_leases) ? data.offload_leases : [];
    state.sessionsBuckets = data.sessions || { needs_attention: [], active_now: [], recent: [] };
    state.activeFlows = Array.isArray(data.active_flows) ? data.active_flows : [];
    const nextFlowsSig = computeActiveFlowsSig(state.activeFlows);
    state.activeFlowsSig = nextFlowsSig;
    if (Array.isArray(data.available_models)) {
      state.availableModels = data.available_models;
    }
    if (data && data.settings && typeof data.settings === 'object' && typeof AceLab.applyResolvedSettings === 'function') {
      AceLab.applyResolvedSettings(
        data.settings,
        Number(data.settings_revision || 0),
        data.default_chat_model || null,
        { fromServer: true, preserveWorkersSummary: true }
      );
    } else if (data && data.default_chat_model && data.default_chat_model.model_id) {
      state.defaultRoleModel = data.default_chat_model;
    }
    if (Array.isArray(data.available_models) && !state.defaultRoleModel && state.availableModels.length > 0 && typeof AceLab.availableModelChoices === 'function') {
      const firstChoice = AceLab.availableModelChoices()[0];
      if (firstChoice) {
        state.defaultRoleModel = {
          engine_id: firstChoice.engine_id || '',
          model_id: firstChoice.model_id || '',
          behavior_profile_id: firstChoice.behavior_profile_id || '',
          effort: AceLab.resolveEffortForModel(firstChoice, firstChoice.default_effort || '')
        };
      }
    }

    let needSessionSync = false;
    let needSessionSyncKind = '';
    let needFlowListRefresh = false;

    if (isInitial) {
      const latest = typeof data.latest_seq === 'number' ? data.latest_seq : 0;
      state.wsSnapshotFloorSeq = latest;
      state.lastSeq = Math.max(state.lastSeq, latest);
      state.seenSeqs.clear();
      state.hydrated = true;
    } else if (Array.isArray(data.events_delta)) {
      for (const ev of data.events_delta) {
        if (ingestEvent(ev, false, { fromBootstrapDelta: true })) {
          const evKind = ev.kind || '';
          const evSid = ev.session_id || '';
          if (
            state.currentSessionId &&
            evSid === state.currentSessionId &&
            (evKind === 'handoff_card' || evKind === 'visual_evidence' || evKind === 'probe_result' || evKind === 'state_delta' || evKind === 'error' || evKind === 'flow_progress' || evKind === 'flow_node_done' || evKind === 'queue_updated' || evKind === 'session_updated')
          ) {
            needSessionSync = true;
            if (evKind === 'visual_evidence' || evKind === 'state_delta') {
              needSessionSyncKind = evKind;
            } else if (!needSessionSyncKind) {
              needSessionSyncKind = evKind;
            }
          }
          if (evKind === 'flow_progress' || evKind === 'flow_node_done') {
            needFlowListRefresh = true;
          }
        }
      }
    }

    if (
      typeof AceLab.mergeServerDrafts === 'function' &&
      (Array.isArray(data.prompt_drafts) || (data.session_inputs && typeof data.session_inputs === 'object'))
    ) {
      AceLab.mergeServerDrafts(data.prompt_drafts, data.session_inputs);
    }

    let all = allSessionsFlat();
    let clearedCurrentLive = false;
    for (const s of all) {
      if (!s || !s.id) continue;
      const stoppedSeq = Number((state.stoppedTurnSeqs && state.stoppedTurnSeqs[s.id]) || 0);
      const isStopping = Boolean(state.stoppingSessions && state.stoppingSessions.has(s.id));
      if (!isStopping && stoppedSeq > 0) {
        const recEpoch = Number((state.stoppedTurnEpoch && state.stoppedTurnEpoch[s.id]) || 0);
        if (s.attention_state === 'running' || s.attention_state === 'waiting_exec') {
          if (Number(s.turn_count || 0) > stoppedSeq || (recEpoch > 0 && stopEpochAtStart >= recEpoch)) {
            delete state.stoppedTurnSeqs[s.id];
            if (state.stoppedTurnEpoch) delete state.stoppedTurnEpoch[s.id];
          } else {
            s.attention_state = 'idle';
            reconcileStoppedSessionBuckets(s.id);
          }
        } else if (typeof s.turn_count === 'number' && Number.isFinite(s.turn_count) && s.turn_count < stoppedSeq && (recEpoch === 0 || stopEpochAtStart >= recEpoch)) {
          if (s.turn_count <= 0) {
            delete state.stoppedTurnSeqs[s.id];
            if (state.stoppedTurnEpoch) delete state.stoppedTurnEpoch[s.id];
          } else {
            state.stoppedTurnSeqs[s.id] = s.turn_count;
          }
        }
      }
      if (s.attention_state !== 'running') {
        const live = state.liveTurns[s.id];
        if (!live) continue;
        if (hasInFlightOptimisticLiveTurn(live) && s.attention_state !== 'waiting_exec') {
          continue;
        }
        const hasConfirmedProgress = Number(live.lastUpdateSeq || 0) > 0
          || Boolean(live._confirmedSend)
          || Boolean(!live._optimisticClientId && live.hydratedBase)
          || (
            !live._optimisticClientId &&
            state.currentSession &&
            state.currentSession.id === s.id &&
            state.currentSession.attention_state === 'running' &&
            Number(state.currentSession.turn_count || 0) >= live.turnSeq
          );
        if (
          s.attention_state !== 'running' &&
          s.attention_state !== 'waiting_exec' &&
          (!live._optimisticClientId || Boolean(live._confirmedSend)) &&
          hasConfirmedProgress &&
          live.turnSeq > 0 &&
          typeof s.turn_count === 'number' &&
          live.turnSeq > s.turn_count
        ) {
          // A stale bootstrap payload must never demote a confirmed running session out of active_now.
          reconcileRunningSessionBuckets(s.id, {
            attention_state: 'running',
            turn_count: Math.max(Number(s.turn_count || 0), Number(live.turnSeq || 0))
          });
          continue;
        }
        if (
          s.attention_state !== 'waiting_exec' &&
          hasConfirmedProgress &&
          live.turnSeq > 0 &&
          typeof s.turn_count === 'number' &&
          live.turnSeq > s.turn_count
        ) {
          continue;
        }
        pruneLiveCollapsedOutputs(live.id);
        delete state.liveTurns[s.id];
        if (s.id === state.currentSessionId) {
          clearedCurrentLive = true;
        }
      }
    }

    if (typeof AceLab.installInlineSwarmHooks === 'function') {
      AceLab.installInlineSwarmHooks();
    }
    // Buckets may have been rewritten by the reconciliation loop above (for example
    // reconcileRunningSessionBuckets), so refresh the flat list before selection.
    all = allSessionsFlat();
    AceLab.renderSidebar();
    AceLab.renderTopStatus();
    updateNavIndicators();

    const visible = visibleSessionsFlat();
    const existingSelected = state.currentSessionId
      ? all.find((s) => s.id === state.currentSessionId)
      : null;

    if (!preserveSelection || (!state.draft && !existingSelected)) {
      let bootSelected = false;
      const bootRoute = state.pendingBootRoute || null;
      const bootSid = (bootRoute && bootRoute.view === 'chat' && bootRoute.sessionId) ? bootRoute.sessionId : null;
      const deferNonChatBootSelection = Boolean(
        bootRoute && bootRoute.view && bootRoute.view !== 'chat' && !bootRoute.file && !bootRoute.side
      );
      if (deferNonChatBootSelection) {
        // Booting directly onto a non-chat route: skip the eager session fetch
        // (zero wasted /api/v1/sessions/<id> call), but seed the in-memory
        // selection so inline cards render, and defer hydration until chat opens.
        const lastTarget = typeof AceLab.loadLastChatTarget === 'function' ? AceLab.loadLastChatTarget() : null;
        let seed = null;
        if (lastTarget && lastTarget.kind === 'session' && visible.some((s) => s && s.id === lastTarget.id)) {
          seed = visible.find((s) => s && s.id === lastTarget.id) || null;
        }
        if (!seed && visible.length > 0) seed = visible[0] || null;
        if (seed && seed.id && !state.draft) {
          state.currentSessionId = seed.id;
          state.currentSession = seed;
          state.deferredSessionHydrateId = seed.id;
        }
      } else {
        if (bootSid && !state.draft && typeof AceLab.selectSession === 'function') {
          try {
            await AceLab.selectSession(bootSid, { fromBoot: true, skipHistory: true });
            bootSelected = state.currentSessionId === bootSid;
          } catch (err) {
            bootSelected = false;
            const missingMsg = typeof AceLab.tr === 'function'
              ? AceLab.tr(
                'route.session_missing_toast',
                'That session is no longer available — opened the most recent one instead.',
                'そのセッションは見つかりません。最新のセッションを開きました。'
              )
              : 'That session is no longer available — opened the most recent one instead.';
            showToast(missingMsg, true);
          }
        }
        if (!bootSelected && !state.draft) {
          const lastTarget = typeof AceLab.loadLastChatTarget === 'function' ? AceLab.loadLastChatTarget() : null;
          if (lastTarget && lastTarget.kind === 'draft') {
            const hasDraft = (Array.isArray(state.newDrafts) ? state.newDrafts : []).some((d) => d && d.id === lastTarget.id);
            if (hasDraft && typeof AceLab.resumeNewDraft === 'function') {
              AceLab.resumeNewDraft(lastTarget.id, { fromBoot: true, skipHistory: true });
              bootSelected = Boolean(state.draft && state.draft.id === lastTarget.id);
            }
          } else if (lastTarget && lastTarget.kind === 'session' && visible.some((s) => s && s.id === lastTarget.id)) {
            try {
              await AceLab.selectSession(lastTarget.id, { fromBoot: true, skipHistory: true });
              bootSelected = state.currentSessionId === lastTarget.id;
            } catch (err) {
              bootSelected = false;
            }
          }
        }
        if (!bootSelected) {
          if (visible.length > 0 && !state.draft) {
            await AceLab.selectSession(visible[0].id, { autoFallback: true });
          } else if (!state.draft) {
            AceLab.startLazyDraft(null, true);
          }
        }
      }
    } else if (existingSelected && !state.draft) {
      state.currentSession = existingSelected;
      AceLab.renderChatView();
      if (typeof AceLab.renderTopStatus === 'function') AceLab.renderTopStatus();
      if (needSessionSync) {
        syncCurrentSessionStateAndRefresh(state.currentSessionId, needSessionSyncKind);
      }
    }

    if (typeof AceLab.renderInlineSwarmCard === 'function') {
      AceLab.renderInlineSwarmCard();
    }
    if (state.view === 'swarm') {
      if (typeof AceLab.renderSwarmView === 'function') {
        AceLab.renderSwarmView();
      }
      if (typeof AceLab.loadSwarms === 'function') {
        AceLab.loadSwarms().catch(() => {});
      }
    }
    if (staleSwarmDetailIds.length > 0 && typeof AceLab.loadSwarmDetail === 'function') {
      for (let i = 0; i < staleSwarmDetailIds.length; i++) {
        const sid = staleSwarmDetailIds[i];
        Promise.resolve(AceLab.loadSwarmDetail(sid, { preserveSelection: true })).catch(() => {});
      }
    }

    if (clearedCurrentLive && !state.draft) {
      if (typeof AceLab.patchLiveTurnNode === 'function') AceLab.patchLiveTurnNode();
      if (typeof AceLab.renderComposerActions === 'function') AceLab.renderComposerActions();
    }

    if (state.searchQuery.trim() !== '' || state.includeArchive) {
      try {
        await AceLab.runSessionSearch();
      } catch (err) {
        showToast(err.message, true);
      }
    }

    const missingSessionFlow = Boolean(
      state.currentSession &&
      state.currentSession.active_flow_run_id &&
      !state.flowsByID[state.currentSession.active_flow_run_id]
    );
    if (
      state.view === 'flow' ||
      ((isInitial || !state.flowCanvasHydrated) && state.activeFlows.length > 0) ||
      (!isInitial && (nextFlowsSig !== prevFlowsSig || needFlowListRefresh)) ||
      missingSessionFlow
    ) {
      await refreshFlowList();
    }
  }

  async function loadBootstrap(preserveSelection) {
    if (bootstrapInFlight) {
      if (!bootstrapPending) {
        bootstrapPending = true;
        bootstrapPendingPreserve = Boolean(preserveSelection);
      } else {
        bootstrapPendingPreserve = bootstrapPendingPreserve && Boolean(preserveSelection);
      }
      return bootstrapInFlight;
    }

    bootstrapInFlight = (async () => {
      let nextPreserve = Boolean(preserveSelection);
      while (true) {
        await runLoadBootstrapOnce(nextPreserve);
        if (!bootstrapPending) break;
        nextPreserve = bootstrapPendingPreserve;
        bootstrapPending = false;
        bootstrapPendingPreserve = true;
      }
    })();

    try {
      return await bootstrapInFlight;
    } finally {
      bootstrapInFlight = null;
      bootstrapPending = false;
      bootstrapPendingPreserve = true;
    }
  }

  function updateNavIndicators() {
    const incidents = (state.tasksData && Array.isArray(state.tasksData.incidents))
      ? state.tasksData.incidents
      : ((state.opsData && Array.isArray(state.opsData.incidents)) ? state.opsData.incidents : []);
    let incCount = 0;
    for (let i = 0; i < incidents.length; i++) {
      const iv = incidents[i];
      if (iv && iv.resolved !== true && Number(iv.last_severity || 0) > 0) incCount++;
    }

    const proposals = (state.knowledgeData && Array.isArray(state.knowledgeData.proposals))
      ? state.knowledgeData.proposals
      : ((state.opsData && Array.isArray(state.opsData.knowledge_proposals)) ? state.opsData.knowledge_proposals : []);
    let pendingCount = 0;
    for (let i = 0; i < proposals.length; i++) {
      const p = proposals[i];
      if (p && p.status === 'pending') pendingCount++;
    }

    let activeSwarms = 0;
    if (typeof AceLab.activeSwarmCount === 'function') {
      activeSwarms = Number(AceLab.activeSwarmCount()) || 0;
    } else if (Array.isArray(state.swarms)) {
      for (let i = 0; i < state.swarms.length; i++) {
        const sw = state.swarms[i];
        const st = sw && String(sw.status || '').trim().toLowerCase();
        if (st === 'queued' || st === 'running' || st === 'adjudicating' || st === 'synthesizing') {
          activeSwarms++;
        }
      }
    }

    const tasksDot = el('rail-tasks-dot');
    if (tasksDot) tasksDot.hidden = incCount === 0;
    const tasksBadge = el('bnav-tasks-badge');
    if (tasksBadge) {
      tasksBadge.hidden = incCount === 0;
      tasksBadge.textContent = incCount > 9 ? '9+' : String(incCount);
    }

    const swarmDot = el('rail-swarm-dot');
    if (swarmDot) swarmDot.hidden = activeSwarms === 0;

    const knowledgeDot = el('rail-knowledge-dot');
    if (knowledgeDot) knowledgeDot.hidden = pendingCount === 0;
    const moreCount = pendingCount + activeSwarms;
    const moreBadge = el('bnav-more-badge');
    if (moreBadge) {
      moreBadge.hidden = moreCount === 0;
      moreBadge.textContent = moreCount > 9 ? '9+' : String(moreCount);
    }
  }

  async function loadTasks() {
    const [data, consStatus] = await Promise.all([
      apiFetch('/api/v1/tasks'),
      apiFetch('/api/v1/ops/consolidate/status').catch(() => null)
    ]);
    state.tasksData = data || {};
    if (consStatus && typeof AceLab.applyConsolidationStatus === 'function') {
      AceLab.applyConsolidationStatus(consStatus, { fromWS: false, skipRender: true });
    }
    updateNavIndicators();
    if ((state.view === 'tasks' || state.view === 'ops') && typeof AceLab.renderTasksView === 'function') {
      AceLab.renderTasksView();
    }
    return data;
  }

  async function loadKnowledge() {
    const data = await apiFetch('/api/v1/knowledge');
    state.knowledgeData = data || {};
    updateNavIndicators();
    if (state.view === 'knowledge' && typeof AceLab.renderKnowledgeView === 'function') {
      AceLab.renderKnowledgeView();
    }
    return data;
  }

  async function loadProfiles() {
    const data = await apiFetch('/api/v1/profiles');
    state.profilesData = data || {};
    if (data && Array.isArray(data.available_models) && data.available_models.length > 0) {
      state.availableModels = data.available_models;
      if (typeof AceLab.renderComposerActions === 'function') {
        AceLab.renderComposerActions();
      }
    }
    if (state.view === 'profiles' && typeof AceLab.renderProfilesView === 'function') {
      const editorBusy = typeof AceLab.hasActiveInlineEditor === 'function' && AceLab.hasActiveInlineEditor('profiles');
      if (!editorBusy) AceLab.renderProfilesView();
    }
    return data;
  }

  async function loadOps() {
    const data = await apiFetch('/api/v1/ops');
    const normalized = Object.assign({}, data || {});
    normalized.engine_inspector = normalizeInspector(normalized.engine_inspector);
    state.opsData = normalized;
    if (Array.isArray(normalized.engine_inspector.available_models) && normalized.engine_inspector.available_models.length > 0) {
      state.availableModels = normalized.engine_inspector.available_models;
    }

    if (!state.defaultRoleModel && typeof AceLab.availableModelChoices === 'function') {
      const firstChoice = AceLab.availableModelChoices()[0];
      if (firstChoice) {
        state.defaultRoleModel = {
          engine_id: firstChoice.engine_id || '',
          model_id: firstChoice.model_id || '',
          behavior_profile_id: firstChoice.behavior_profile_id || '',
          effort: AceLab.resolveEffortForModel(firstChoice, firstChoice.default_effort || '')
        };
      }
    }
    updateNavIndicators();
    const editorBusy = typeof AceLab.hasActiveInlineEditor === 'function' && AceLab.hasActiveInlineEditor(state.view);
    if (state.view === 'tasks' && typeof AceLab.renderTasksView === 'function') {
      if (!editorBusy) AceLab.renderTasksView();
    } else if (state.view === 'knowledge' && typeof AceLab.renderKnowledgeView === 'function') {
      if (!editorBusy) AceLab.renderKnowledgeView();
    } else if (state.view === 'profiles' && typeof AceLab.renderProfilesView === 'function') {
      if (!editorBusy) AceLab.renderProfilesView();
    } else if (state.view === 'ops' && typeof AceLab.renderOpsView === 'function') {
      AceLab.renderOpsView();
    }
    AceLab.renderComposerActions();
  }

  function sortFlowsChronological(list) {
    const rev = (Array.isArray(list) ? list : []).filter((f) => f && f.id).slice().reverse();
    const withIdx = rev.map((flow, idx) => ({ flow, idx }));
    withIdx.sort((a, b) => {
      const ca = Number(a.flow.created_at || 0);
      const cb = Number(b.flow.created_at || 0);
      if (ca !== cb) return ca - cb;
      return a.idx - b.idx;
    });
    return withIdx.map((x) => x.flow);
  }

  function upsertFlowRun(data) {
    if (!data || !data.id) return;
    state.flowsByID[data.id] = data;
    const all = Array.isArray(state.allFlows) ? state.allFlows.slice() : [];
    const idxAll = all.findIndex((f) => f && f.id === data.id);
    if (idxAll >= 0) {
      all[idxAll] = data;
    } else {
      all.push(data);
    }
    if (all.some((f) => Number(f.created_at || 0) > 0)) {
      const indexed = all.map((flow, idx) => ({ flow, idx }));
      indexed.sort((a, b) => {
        const ca = Number(a.flow.created_at || 0);
        const cb = Number(b.flow.created_at || 0);
        if (ca !== cb) return ca - cb;
        return a.idx - b.idx;
      });
      state.allFlows = indexed.map((x) => x.flow);
    } else {
      state.allFlows = all;
    }

    const act = Array.isArray(state.activeFlows) ? state.activeFlows.slice() : [];
    const idxAct = act.findIndex((f) => f && f.id === data.id);
    if (idxAct >= 0) {
      act[idxAct] = data;
    } else {
      act.unshift(data);
    }
    state.activeFlows = act;
  }

  async function loadFlow(runID) {
    if (!runID) {
      state.currentFlow = null;
      state.currentFlowId = null;
      if (state.view === 'flow' || !state.flowCanvasHydrated) {
        AceLab.renderFlowView();
      } else {
        state.flowCanvasDirty = true;
      }
      AceLab.renderInlineFlowCard();
      AceLab.renderTopStatus();
      return;
    }
    const seq = ++state.flowLoadSeq;
    const data = await apiFetch(`/api/v1/flows/${encodeURIComponent(runID)}`);
    upsertFlowRun(data);
    if (seq !== state.flowLoadSeq) return;
    if (data && data.id) {
      state.currentFlowId = data.id;
      state.currentFlow = data;
    }
    if (state.view === 'flow' || !state.flowCanvasHydrated) {
      AceLab.renderFlowView();
    } else {
      state.flowCanvasDirty = true;
    }
    AceLab.renderInlineFlowCard();
    AceLab.renderTopStatus();
  }

  let flowListInFlight = null;
  let flowListPending = false;

  async function runRefreshFlowListOnce() {
    const data = await apiFetch('/api/v1/flows?include_graph=true');
    const rawFlows = data && Array.isArray(data.flows) ? data.flows : [];
    const hydratedByID = new Map();
    const missing = [];
    for (const f of rawFlows) {
      if (!f || !f.id) continue;
      if (Array.isArray(f.nodes)) {
        hydratedByID.set(f.id, f);
      } else {
        missing.push(f);
      }
    }
    if (missing.length > 0) {
      const fetched = await Promise.all(
        missing.map((f) => apiFetch(`/api/v1/flows/${encodeURIComponent(f.id)}`).catch(() => f))
      );
      for (const full of fetched) {
        if (full && full.id) hydratedByID.set(full.id, full);
      }
    }
    const mergedRaw = rawFlows
      .filter((f) => f && f.id)
      .map((f) => hydratedByID.get(f.id) || f);

    state.activeFlows = mergedRaw;
    for (const f of mergedRaw) {
      state.flowsByID[f.id] = f;
    }
    state.allFlows = sortFlowsChronological(mergedRaw);

    if (state.focusedRunId && !state.allFlows.some((f) => f.id === state.focusedRunId)) {
      state.focusedRunId = null;
    }
    if (state.currentFlowId && state.flowsByID[state.currentFlowId]) {
      state.currentFlow = state.flowsByID[state.currentFlowId];
    } else if (state.allFlows.length > 0) {
      const latest = state.allFlows[state.allFlows.length - 1];
      state.currentFlowId = latest.id;
      state.currentFlow = latest;
    } else {
      state.currentFlowId = null;
      state.currentFlow = null;
    }

    if (state.view === 'flow' || !state.flowCanvasHydrated) {
      AceLab.renderFlowView();
    } else {
      state.flowCanvasDirty = true;
    }
    AceLab.renderInlineFlowCard();
    AceLab.renderTopStatus();
  }

  async function refreshFlowList() {
    if (flowListInFlight) {
      flowListPending = true;
      return flowListInFlight;
    }
    flowListInFlight = (async () => {
      while (true) {
        flowListPending = false;
        await runRefreshFlowListOnce();
        if (!flowListPending) break;
      }
    })();
    try {
      return await flowListInFlight;
    } finally {
      flowListInFlight = null;
      flowListPending = false;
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
      if (state.ws !== ws) return;
      state.wsRetryMs = 1500;
      const isReconnect = Boolean(state.wsHasConnectedOnce);
      state.wsHasConnectedOnce = true;
      if (isReconnect) {
        loadBootstrap(true).catch(() => {});
        const sid = state.currentSessionId;
        if (sid && !state.draft) {
          syncCurrentSessionStateAndRefresh(sid, 'state_delta');
        }
        if (state.sideSessionOpen && typeof AceLab.refreshSideSession === 'function') {
          AceLab.refreshSideSession();
        }
        if (
          (state.consolidationStatus && state.consolidationStatus.status === 'running') ||
          state.view === 'knowledge' ||
          state.view === 'tasks' ||
          state.view === 'ops'
        ) {
          apiFetch('/api/v1/ops/consolidate/status').then((st) => {
            if (st && typeof AceLab.applyConsolidationStatus === 'function') {
              const wasRunning = Boolean(state.consolidationStatus && state.consolidationStatus.status === 'running');
              AceLab.applyConsolidationStatus(st, {
                fromWS: wasRunning && (st.status === 'completed' || st.status === 'failed')
              });
            }
          }).catch(() => {});
        }
      }
    });
    ws.addEventListener('message', (evt) => {
      if (state.ws !== ws) return;
      const rawData = evt && evt.data;
      if (
        typeof rawData === 'string' &&
        rawData.includes('"type":"stream_delta"')
      ) {
        const matchesMain = !state.draft && state.currentSessionId && rawData.includes(state.currentSessionId);
        const matchesSide = Boolean(state.sideSessionId && rawData.includes(state.sideSessionId));
        if (!matchesMain && !matchesSide) {
          return;
        }
      }
      let frame;
      try {
        frame = JSON.parse(rawData);
      } catch (err) {
        return;
      }
      if (!frame) return;
      if (frame.type === 'reconnect_hint') {
        const delay = Number(frame.retry_ms) || 1500;
        scheduleWSReconnect(delay);
        return;
      }
      if (frame.type === 'warning') {
        const warningSessionId = String(frame.session_id || '').trim();
        const activeSessionId = String(state.currentSessionId || '').trim();
        // Scope session-level warnings: never interrupt the user with a global error toast
        // for a background/other session's warning. Global warnings (no session_id) and
        // warnings belonging to the active session are still surfaced, but session-scoped
        // warnings are suppressed while no session is open or while the user is in draft view.
        if (warningSessionId && (state.draft || !activeSessionId || warningSessionId !== activeSessionId)) {
          return;
        }
        const warningText = String(frame.summary || frame.message || '');
        if (warningText) {
          showToast(warningText, true);
        }
        return;
      }
      if (frame.type === 'stream_delta') {
        ingestStreamDelta(frame);
        return;
      }
      if (frame.type === 'swarm_member_delta') {
        if (typeof AceLab.ingestSwarmMemberDelta === 'function') {
          AceLab.ingestSwarmMemberDelta(frame);
        }
        return;
      }
      if (frame.type === 'queue_updated' || frame.type === 'session_updated') {
        if (frame.type === 'session_updated') {
          clampStoppedTurnSeqForRewind(frame.session_id || '', frame.payload !== undefined ? frame.payload : frame.payload_json);
        }
        handleSessionOrQueueUpdated(frame.type, frame.session_id || '');
        return;
      }
      if (frame.type === 'event' && (frame.kind === 'queue_updated' || frame.kind === 'session_updated') && typeof frame.seq !== 'number') {
        if (frame.kind === 'session_updated') {
          clampStoppedTurnSeqForRewind(frame.session_id || '', frame.payload !== undefined ? frame.payload : frame.payload_json);
        }
        handleSessionOrQueueUpdated(frame.kind, frame.session_id || '');
        return;
      }
      if (frame.type === 'event' && typeof frame.seq === 'number') {
        if (frame.seq === 0 && (frame.kind === 'swarm_updated' || frame.kind === 'swarm_entry')) {
          ingestEvent(frame, true);
          return;
        }
        if (frame.seq === 0 && frame.kind === 'workers_updated') {
          const rawPayload = frame.payload !== undefined ? frame.payload : frame.payload_json;
          const parsed = parseJSONPayload(rawPayload);
          if (parsed) {
            const cur = state.workersSummary || { warm: 0, max_warm: 0, running: 0 };
            const next = Object.assign({}, cur);
            if (typeof parsed.warm === 'number' && Number.isFinite(parsed.warm) && Number.isInteger(parsed.warm) && parsed.warm >= 0) {
              next.warm = parsed.warm;
            }
            if (typeof parsed.max_warm === 'number' && Number.isFinite(parsed.max_warm) && Number.isInteger(parsed.max_warm) && parsed.max_warm > 0) {
              next.max_warm = parsed.max_warm;
              if (state.settingsPayload && state.settingsPayload.system_info) {
                state.settingsPayload.system_info.effective_max_warm_workers = parsed.max_warm;
              }
            }
            state.workersSummary = next;
            if (typeof AceLab.renderTopStatus === 'function') AceLab.renderTopStatus();
          }
          return;
        }
        if (frame.seq === 0 && frame.kind === 'settings_updated') {
          const rawPayload = frame.payload !== undefined ? frame.payload : frame.payload_json;
          const parsed = parseJSONPayload(rawPayload);
          const revNum = parsed && typeof parsed.revision === 'number' ? parsed.revision : 0;
          if (revNum > 0 && revNum < state.settingsRevision) {
            return;
          }
          const prevThinking = currentThinkingDisplay();
          const hasMaxWarm = Boolean(parsed && typeof parsed.max_warm_workers === 'number' && Number.isFinite(parsed.max_warm_workers) && Number.isInteger(parsed.max_warm_workers) && parsed.max_warm_workers > 0);
          const hasWarmWorkers = Boolean(parsed && typeof parsed.warm_workers === 'number' && Number.isFinite(parsed.warm_workers) && Number.isInteger(parsed.warm_workers) && parsed.warm_workers >= 0);
          let applied = true;
          if (parsed && parsed.settings && typeof parsed.settings === 'object' && typeof AceLab.applyResolvedSettings === 'function') {
            applied = AceLab.applyResolvedSettings(
              parsed.settings,
              revNum,
              parsed.default_chat_model || null,
              { fromServer: true, preserveWorkersSummary: hasMaxWarm || hasWarmWorkers }
            ) !== false;
          }
          if (applied && (hasMaxWarm || hasWarmWorkers)) {
            const patch = {};
            if (hasMaxWarm) patch.max_warm = parsed.max_warm_workers;
            if (hasWarmWorkers) patch.warm = parsed.warm_workers;
            state.workersSummary = Object.assign(
              {},
              state.workersSummary || { warm: 0, max_warm: 0, running: 0 },
              patch
            );
            if (hasMaxWarm && state.settingsPayload && state.settingsPayload.system_info) {
              state.settingsPayload.system_info.effective_max_warm_workers = parsed.max_warm_workers;
            }
            if (typeof AceLab.renderTopStatus === 'function') AceLab.renderTopStatus();
          }
          if (state.sideSessionOpen && typeof AceLab.refreshSideSession === 'function') {
            AceLab.refreshSideSession();
          }
          const editorBusy = state.view === 'settings' && typeof AceLab.hasActiveSettingsEditor === 'function'
            ? Boolean(AceLab.hasActiveSettingsEditor())
            : (typeof AceLab.hasActiveInlineEditor === 'function' && AceLab.hasActiveInlineEditor(state.view));
          if (state.view === 'settings') {
            if (editorBusy) {
              state.settingsPendingRender = true;
            } else if (typeof AceLab.loadSettings === 'function') {
              Promise.resolve(AceLab.loadSettings()).catch(() => {});
            } else if (typeof AceLab.renderSettingsView === 'function') {
              AceLab.renderSettingsView();
            }
          } else if (state.view === 'chat' && currentThinkingDisplay() !== prevThinking) {
            const nextCollapsed = currentThinkingDisplay() === 'always_collapsed';
            const liveTurnsMap = state.liveTurns || {};
            for (const liveSid of Object.keys(liveTurnsMap)) {
              const liveTurn = liveTurnsMap[liveSid];
              if (!liveTurn) continue;
              if (!liveTurn.traceUserPinned) liveTurn.traceCollapsed = nextCollapsed;
              liveTurn.traceVer = (liveTurn.traceVer || 0) + 1;
            }
            if (typeof AceLab.patchLiveTurnNode === 'function') {
              AceLab.patchLiveTurnNode();
            }
            if (typeof AceLab.renderTimeline === 'function') {
              AceLab.renderTimeline();
            }
          } else if (state.view === 'tasks' && typeof AceLab.renderTasksView === 'function') {
            if (!editorBusy) AceLab.renderTasksView();
          } else if (state.view === 'knowledge' && typeof AceLab.renderKnowledgeView === 'function') {
            if (!editorBusy) AceLab.renderKnowledgeView();
          } else if (state.view === 'profiles') {
            if (!editorBusy) {
              if (typeof AceLab.renderProfilesView === 'function') {
                AceLab.renderProfilesView();
              }
              if (typeof AceLab.loadProfiles === 'function') {
                Promise.resolve(AceLab.loadProfiles()).catch(() => {});
              }
            }
          }
          return;
        }
        if (frame.seq === 0 && frame.kind === 'consolidation_updated') {
          const rawPayload = frame.payload !== undefined ? frame.payload : frame.payload_json;
          const parsed = parseJSONPayload(rawPayload);
          if (parsed && typeof AceLab.applyConsolidationStatus === 'function') {
            AceLab.applyConsolidationStatus(parsed, { fromWS: true });
          }
          return;
        }
        if (frame.seq === 0 && (frame.kind === 'flow_progress' || frame.kind === 'flow_node_done' || frame.kind === 'queue_updated' || frame.kind === 'session_updated' || frame.kind === 'projects_updated')) {
          ingestEvent(frame, true);
          return;
        }
        if (ingestEvent(frame, true)) {
          loadBootstrap(true).catch(() => {});
        }
      }
    });
    ws.addEventListener('close', () => {
      if (state.ws !== ws) return;
      state.ws = null;
      scheduleWSReconnect(state.wsRetryMs);
    });
    ws.addEventListener('error', () => {
      if (state.ws !== ws) return;
      if (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING) {
        ws.close();
      }
    });
  }

  Object.assign(AceLab, {
    normalizeToolKind,
    normalizeToolCall,
    pruneLiveCollapsedOutputs,
    createLiveTurnState,
    ensureLiveTurn,
    ingestStreamDelta,
    handleStreamDelta: ingestStreamDelta,
    hydrateActiveTurn,
    hydrateLiveTurnFromSnapshot: hydrateActiveTurn,
    reconcileOptimisticUserEvent,
    reconcileStoppedSessionBuckets,
    reconcileRunningSessionBuckets,
    extractFlowRunID,
    ingestEvent,
    loadBootstrap,
    loadOps,
    loadTasks,
    loadKnowledge,
    loadProfiles,
    updateNavIndicators,
    loadFlow,
    refreshFlowList,
    connectWS,
    scheduleWSReconnect
  });
})();
