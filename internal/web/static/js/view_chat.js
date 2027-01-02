'use strict';

(() => {
  /** @type {AceLabTypes.AceLabNamespace} */
  const AceLab = (window.AceLab = window.AceLab || /** @type {any} */ ({}));
  const {
    state, el, setHTMLIfChanged, esc, monogramHTML, normalizeSHA256, shortHash, nextClientID, showToast, apiFetch,
    activeSessionObj, isSessionBusy, activeMode, activeUnattended, activeModelID,
    activeEngineID, activeEffort, formatEffortLabel, resolveEffortForModel, findModelChoice,
    activeHeaderProject, engineSupportsSteer, availableModelChoices, hasDraftContent, findNewDraft,
    isPhoneViewport, formatElapsed, formatDurationSec, isFlowCreatedSession
  } = AceLab;

  const ALWAYS_EXPANDED_RECENT_TURNS = 20;

  // Resting phone-viewport metrics used by updateOSKState() to tell an on-screen
  // keyboard from a browser-chrome collapse. Reset when leaving phone viewports.
  let oskBaseHeight = 0;
  let oskBaseWidth = 0;
  // Last values written to the DOM so updateOSKState() skips redundant style
  // writes / class toggles that would thrash layout on every viewport event.
  let lastAppH = "";
  let lastOskOpen = null;

  // True for elements that summon the on-screen keyboard when focused.
  function isEditableElement(node) {
    if (!node) return false;
    const tag = node.tagName;
    if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') return true;
    return node.isContentEditable === true;
  }

  // Programmatic auto-scroll helper: marks the timestamp so the capture-phase
  // document scroll listener (app.js) can distinguish streaming auto-scroll from
  // user-initiated scrolling and avoid closing open popovers.
  function scrollChatToBottom(sc) {
    if (!sc) return;
    state.lastAutoChatScrollAt = Date.now();
    if (sc.scrollTop !== sc.scrollHeight) {
      sc.scrollTop = sc.scrollHeight;
    }
  }

  function ico(name, size, extra) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size, extra) : '';
  }

  function tr(key, en, ja, vars) {
    if (ja && typeof ja === 'object') {
      vars = ja;
      ja = '';
    }
    const val = typeof AceLab.t === 'function' ? AceLab.t(key, vars) : key;
    if (val && val !== key) return val;
    const loc = typeof AceLab.resolveEffectiveLocale === 'function'
      ? AceLab.resolveEffectiveLocale(state.settings && state.settings.ui_language)
      : 'en';
    const base = loc === 'ja' && ja ? String(ja) : String(en !== undefined ? en : key);
    if (vars && typeof vars === 'object') {
      return base.replace(/\{([a-zA-Z0-9_.-]+)\}/g, (match, name) => (
        Object.prototype.hasOwnProperty.call(vars, name) && vars[name] !== undefined && vars[name] !== null
          ? String(vars[name])
          : match
      ));
    }
    return base;
  }

  function currentThinkingDisplay() {
    if (typeof AceLab.currentThinkingDisplay === 'function') {
      return AceLab.currentThinkingDisplay();
    }
    const mode = state.settings && state.settings.thinking_display;
    if (mode === 'always_expanded' || mode === 'always_collapsed') return mode;
    return 'collapse_on_reply';
  }

  function getCollapsedTracesSet() {
    if (!(state.collapsedTraces instanceof Set)) {
      state.collapsedTraces = new Set();
    }
    return state.collapsedTraces;
  }

  function getCollapsedThinkingSet() {
    if (!(state.collapsedThinking instanceof Set)) {
      state.collapsedThinking = new Set();
    }
    return state.collapsedThinking;
  }

  function getCollapsedOutputsSet() {
    if (!(state.collapsedOutputs instanceof Set)) {
      state.collapsedOutputs = new Set();
    }
    return state.collapsedOutputs;
  }

  function lastNonEmptyLine(text) {
    const lines = String(text || '').split(/\r?\n/);
    for (let i = lines.length - 1; i >= 0; i--) {
      const cand = lines[i].trim();
      if (cand !== '') return cand;
    }
    return '';
  }

  function extractPreviewLine(text, maxLen = 96) {
    const raw = String(text || '');
    const lines = raw.split(/\r?\n/);
    let line = '';
    for (const ln of lines) {
      const cand = ln.trim();
      if (cand !== '') {
        line = cand;
        break;
      }
    }
    if (!line) return '';
    line = line.replace(/^[#*>`\-\s]+/, '');
    line = line.replace(/\s+/g, ' ').trim();
    if (!line) return '';
    const limit = Number.isFinite(Number(maxLen)) && Number(maxLen) > 0 ? Math.floor(Number(maxLen)) : 96;
    if (line.length > limit) {
      return `${line.slice(0, Math.max(1, limit - 1)).trimEnd()}…`;
    }
    return line;
  }

  function isLiveTraceCollapsed(live, traceKey) {
    const key = String(traceKey || '');
    const pinnedByKey = Boolean(
      live &&
      live.traceUserPinnedByKey &&
      typeof live.traceUserPinnedByKey === 'object' &&
      Object.prototype.hasOwnProperty.call(live.traceUserPinnedByKey, key) &&
      live.traceUserPinnedByKey[key]
    );
    if (pinnedByKey) {
      const collapsedByKey = (
        live.traceCollapsedByKey &&
        typeof live.traceCollapsedByKey === 'object' &&
        Object.prototype.hasOwnProperty.call(live.traceCollapsedByKey, key)
      ) ? live.traceCollapsedByKey[key] : undefined;
      return Boolean(collapsedByKey);
    }
    if (live && key === live.id && live.traceUserPinned) {
      return Boolean(live.traceCollapsed);
    }
    return currentThinkingDisplay() === 'always_collapsed';
  }

  function isSeqInRecentAssistantTurns(seq) {
    if (!Number.isFinite(seq)) return false;
    const assistantEvs = (state.events || []).filter((e) => e && e.kind === 'assistant_message');
    const startIdx = Math.max(0, assistantEvs.length - ALWAYS_EXPANDED_RECENT_TURNS);
    for (let i = startIdx; i < assistantEvs.length; i++) {
      if (assistantEvs[i].seq === seq) return true;
    }
    return false;
  }

  function isCompletedTraceAutoExpanded(traceKey) {
    if (currentThinkingDisplay() !== 'always_expanded') return false;
    const m = /^ev-(\d+)(?:-seg-\d+)?(?:-blk-\d+)?(?:-tail)?$/.exec(String(traceKey || ''));
    if (!m) return false;
    return isSeqInRecentAssistantTurns(Number(m[1]));
  }

  function isCompletedThinkingAutoExpanded(thinkKey) {
    if (currentThinkingDisplay() !== 'always_expanded') return false;
    const m = /^ev-(\d+)(?:-seg-\d+)?(?:-blk-\d+)?-.+$/.exec(String(thinkKey || ''));
    if (!m) return false;
    return isSeqInRecentAssistantTurns(Number(m[1]));
  }

  function renderHeader() {
    const proj = activeHeaderProject();
    const hdrBtn = el('hdr-proj-btn');
    if (hdrBtn) {
      const extra = proj.linkedCount > 0 ? `+${proj.linkedCount}` : '';
      setHTMLIfChanged(hdrBtn, `${monogramHTML(proj.monogram, proj.accent_token)}<strong class="hdr-proj-name">${esc(proj.display_name)}</strong><span class="hdr-proj-meta" aria-hidden="true">${esc(extra)}${ico('chevron-down', 14)}</span>`);
    }
    const hdrTitle = el('hdr-title');
    if (hdrTitle) {
      if (state.draft) {
        hdrTitle.textContent = state.draft.title || (typeof AceLab.t === 'function' ? AceLab.t('chat.new_draft') : 'New draft');
      } else if (state.currentSession) {
        hdrTitle.textContent = state.currentSession.title;
      } else {
        hdrTitle.textContent = typeof AceLab.t === 'function' ? AceLab.t('chat.select_session') : 'Select or create a session';
      }
    }
    const roundsBtn = el('session-rounds-btn');
    if (roundsBtn) {
      const sess = activeSessionObj();
      const hasDraft = Boolean(state.draft);
      const noTarget = !sess && !hasDraft;
      const side = Boolean(sess && typeof AceLab.isSideSessionObj === 'function' && AceLab.isSideSessionObj(sess));
      roundsBtn.hidden = noTarget || side;
      if (!noTarget && !side) {
        const pid = sess ? (sess.primary_project_id || null) : (state.draft ? state.draft.primary_project_id : null);
        const project = pid && typeof AceLab.projectByID === 'function' ? AceLab.projectByID(pid) : null;
        const overrideTarget = sess || {
          plan_swarm_review_rounds: state.draftPlanSwarmReviewRounds,
          impl_swarm_review_rounds: state.draftImplSwarmReviewRounds
        };
        const pol = typeof AceLab.resolveSwarmReviewPolicy === 'function'
          ? AceLab.resolveSwarmReviewPolicy(state.settings, project, overrideTarget)
          : null;
        const shortFn = typeof AceLab.formatSwarmReviewRoundsShort === 'function'
          ? AceLab.formatSwarmReviewRoundsShort
          : (v) => String(v);
        const badge = el('session-rounds-badge');
        if (badge && pol) {
          badge.textContent = `${shortFn(pol.plan_rounds)}·${shortFn(pol.impl_rounds)}`;
        }
        const label = typeof AceLab.t === 'function'
          ? AceLab.t('session.rounds_btn_aria')
          : 'Swarm review rounds';
        if (typeof roundsBtn.setAttribute === 'function') {
          roundsBtn.setAttribute('aria-label', label);
          roundsBtn.setAttribute('title', label);
        }
      }
    }
  }

  function isChatPinnedToBottom() {
    return state.pinnedToBottom !== false;
  }

  function renderLockAndUnattended() {
    const lockBanner = el('lock-banner');
    const sess = activeSessionObj();
    if (lockBanner) {
      const strikes = Number(sess && sess.consecutive_gate_failures) || 0;
      const isThreeStrike = strikes >= 3;
      // Mirrors sidebar_sessions.js and backend handleUnlockSession: archived, flow
      // worker, and running/waiting_exec sessions can never be unlocked, so no lock card.
      const locked = Boolean(
        sess &&
        !sess.archived &&
        sess.attention_state !== 'archived' &&
        !isFlowCreatedSession(sess) &&
        sess.attention_state !== 'running' &&
        sess.attention_state !== 'waiting_exec' &&
        (isThreeStrike || sess.attention_state === 'blocked')
      );
      const wasHidden = Boolean(lockBanner.hidden);
      lockBanner.hidden = !locked;
      if (locked) {
        const title = el('lock-banner-title');
        if (title) {
          title.textContent = isThreeStrike
            ? tr('chat.lock.three_strike_title', '3-STRIKE EDIT HARD LOCK')
            : tr('chat.lock.blocked_title', 'SESSION LOCKED');
        }
        const desc = el('lock-banner-desc');
        if (desc) {
          const summary = sess && sess.attention_summary ? String(sess.attention_summary).trim() : '';
          if (isThreeStrike) {
            desc.textContent = summary
              ? tr('chat.lock.desc_with_summary', '{summary} (strikes: {strikes}). Provide guidance to unlock.', { summary, strikes })
              : tr('chat.lock.desc_default', 'Editing is locked after consecutive gate failures (strikes: {strikes}). Provide guidance to unlock.', { strikes });
          } else {
            desc.textContent = summary
              ? tr('chat.lock.desc_blocked_with_summary', '{summary} Provide guidance to unlock.', { summary })
              : tr('chat.lock.desc_blocked_default', 'Session is locked. Provide guidance to unlock.');
          }
        }
      }
      const userScrolledUp = !isChatPinnedToBottom();
      if (locked && wasHidden && !userScrolledUp) {
        scrollChatToBottom(el('chat-scroll'));
      }
    }

    const unattCard = el('unattended-card');
    if (unattCard) {
      const decisions = [];
      for (const cp of state.checkpoints || []) {
        if (!cp.autonomous_decisions_json || cp.autonomous_decisions_json === '[]') continue;
        try {
          const arr = JSON.parse(cp.autonomous_decisions_json);
          if (Array.isArray(arr)) {
            arr.forEach((d) => decisions.push(d));
          }
        } catch (err) {
          // Ignore malformed checkpoint JSON.
        }
      }
      const show = activeUnattended() || decisions.length > 0;
      unattCard.hidden = !show;
      if (show) {
        const sumEl = el('unattended-summary-text');
        const listEl = el('unattended-list');
        if (sumEl) {
          sumEl.innerHTML = `<span class="unattended-summary-inner">${ico('moon', 14)}<span>${esc(tr('chat.unattended_summary', 'Unattended · {count} autonomous decisions logged', '無人実行 · 自律判断 {count} 件', { count: decisions.length }))}</span></span>`;
        }
        if (listEl) {
          const rowsHTML = decisions.length
            ? decisions.slice(-6).map((d, idx) => `<div><strong>${idx + 1}. ${esc(d.topic || 'Decision')}:</strong> ${esc(d.decision || '')}${d.rationale ? ` (${esc(d.rationale)})` : ''}</div>`).join('')
            : `<div>${esc(tr('chat.unattended_empty', 'Reversible autonomous decisions will be logged here automatically.', '可逆な自律判断はここに自動で記録されます。'))}</div>`;
          // Rewind is only offered for writable sessions; read-only side sessions get an explicit note.
          const rewindReadOnly = Boolean(sess && (
            String(sess.source || '') === 'side_session' ||
            String(sess.task_kind || '') === 'side_session'
          ));
          let rewindBtn = '';
          if (sess && state.checkpoints.length) {
            rewindBtn = rewindReadOnly
              ? `<div class="row-sub rewind-readonly-note">${esc(tr('rewind.side_session_disabled', 'Rewind is disabled for read-only side sessions.'))}</div>`
              : `<div class="btn-row"><button type="button" class="btn ghost sm" data-action="open-rewind" data-turn-seq="${esc(state.checkpoints[0].turn_seq)}">${ico('rewind', 16)}<span>${esc(tr('chat.rewind_checkpoint', 'Rewind checkpoint'))}</span></button></div>`;
          }
          listEl.innerHTML = `${rowsHTML}${rewindBtn}`;
        }
      }
    }
  }

  function renderInlineFlowCard() {
    const card = el('inline-flow-card');
    if (!card) return;
    const sess = activeSessionObj();
    const runID = sess && sess.active_flow_run_id ? sess.active_flow_run_id : null;
    const run = runID ? (state.flowsByID[runID] || (state.currentFlow && state.currentFlow.id === runID ? state.currentFlow : null)) : null;
    if (!run) {
      card.hidden = true;
      setHTMLIfChanged(card, '');
      return;
    }
    const nodes = Array.isArray(run.nodes) ? run.nodes : [];
    const status = String(run.status || '').toLowerCase();
    const isCanceled = status === 'cancelled' || status === 'canceled';
    const isCompleted = status === 'completed' || status === 'done';
    const isActive = status === 'running' || status === 'queued';
    const flowCheck = Object.assign({}, run, sess && sess.attention_state
      ? { origin_session_id: run.origin_session_id || sess.id || '', origin_session_attention_state: sess.attention_state }
      : {});
    const isBlockingFail = !isActive && typeof AceLab.isFlowBlockingFailure === 'function'
      ? AceLab.isFlowBlockingFailure(flowCheck)
      : false;
    const failedNode = isBlockingFail
      ? nodes.find((n) => AceLab.isFlowNodeFailed(n) && n.resolution_state === 'unresolved')
      : null;
    if (isCanceled || isCompleted || (!isActive && !failedNode)) {
      card.hidden = true;
      setHTMLIfChanged(card, '');
      return;
    }
    const doneCount = nodes.filter((n) => n.status === 'done').length;
    card.hidden = false;
    card.classList.toggle('has-fail', Boolean(failedNode));

    const stepsHTML = nodes.map((n) => {
      if (n.status === 'done') return `<span class="step-done">${ico('check', 16)} ${esc(n.title)}</span>`;
      if (n.status === 'running') return `<span class="step-running">● ${esc(n.title)}</span>`;
      if (AceLab.isFlowNodeFailed(n)) return `<span class="step-failed">${ico('close-sm', 16)} ${esc(n.title)}</span>`;
      return `<span>○ ${esc(n.title)}</span>`;
    }).join(' → ');

    const failActions = failedNode
      ? `<button type="button" class="btn soft-warn sm" data-action="flow-inline-retry" data-run-id="${esc(run.id)}" data-node-id="${esc(failedNode.id)}">${ico('retry', 16)}<span>${esc(tr('chat.flow_retry', 'Retry', '再試行'))}</span></button>
         <button type="button" class="btn soft-ok sm" data-action="flow-inline-ack" data-run-id="${esc(run.id)}" data-node-id="${esc(failedNode.id)}">${ico('check', 16)}<span>${esc(tr('chat.flow_ack', 'Ack', '確認'))}</span></button>`
      : '';
    const cancelAction = run.status === 'running' || run.status === 'queued'
      ? `<button type="button" class="btn soft-red sm" data-action="flow-inline-cancel" data-run-id="${esc(run.id)}">${ico('stop', 16)}<span>${esc(tr('chat.inline_cancel', 'Cancel', 'キャンセル'))}</span></button>`
      : '';

    const failLabel = failedNode && failedNode.status === 'infra_error'
      ? tr('chat.flow_infra_error', 'INFRA ERROR', 'インフラエラー')
      : tr('chat.flow_failed', 'FAILED', '失敗');
    const titleText = failedNode
      ? tr('chat.flow_wave', 'FLOW WAVE {wave}/{total} · {status}', 'フロー第{wave}波/{total} · {status}', { wave: run.current_wave, total: run.total_waves, status: failLabel })
      : tr('chat.flow_wave', 'FLOW WAVE {wave}/{total} · {status}', 'フロー第{wave}波/{total} · {status}', { wave: run.current_wave, total: run.total_waves, status: `${doneCount}/${nodes.length}` });

    setHTMLIfChanged(card, `<div class="inline-flow-head">
      <span class="inline-flow-title">${ico('flow', 14)}<span>${esc(titleText)}</span></span>
      <div class="btn-row">${failActions}${cancelAction}<button type="button" class="btn ghost sm" data-action="open-flow" data-run-id="${esc(run.id)}">${ico('external', 16)}<span>${esc(tr('chat.flow_canvas', 'Canvas', 'キャンバス'))}</span></button></div>
    </div><div class="flow-steps">${stepsHTML}</div>`);
  }

  const SUPPRESSED_TIMELINE_KINDS = new Set([
    'tool_failure',
    'tool_recovery',
    'flow_repair',
    'tool_group',
    'tool_result',
    'tool_output'
  ]);

  const SUPPRESSED_STATE_DELTA_KINDS = new Set([
    'context_compaction',
    'handoff_summary'
  ]);

  const FOLDABLE_MID_TURN_KINDS = new Set([
    'flow_progress',
    'state_delta',
    'probe_result',
    'visual_evidence',
    'handoff_card'
  ]);

  // Fail-open payload parser: accepts a non-empty JSON string or an already-parsed plain
  // object (not an array). Malformed JSON, arrays, primitives and empty values return null so
  // callers never suppress on ambiguous payloads.
  function parseEventPayloadObject(raw) {
    if (raw === undefined || raw === null) return null;
    if (typeof raw === 'string') {
      const trimmed = raw.trim();
      if (!trimmed) return null;
      try {
        const parsed = JSON.parse(trimmed);
        if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null;
        return parsed;
      } catch (err) {
        return null;
      }
    }
    if (typeof raw === 'object') {
      if (Array.isArray(raw)) return null;
      return raw;
    }
    return null;
  }

  function isEmptyEventPayload(raw) {
    return raw === undefined || raw === null || (typeof raw === 'string' && raw.trim() === '');
  }

  // Internal context_compaction / handoff_summary state_delta cards are redundant with the
  // context-usage meter and handoff timeline, so hide them from the chat timeline. Fail-open:
  // only structured payloads or explicit legacy handoff Turn 0 rows are suppressed.
  function isSuppressedStateDeltaEvent(ev) {
    if (!ev || typeof ev !== 'object') return false;
    if (String(ev.kind || '') !== 'state_delta') return false;
    const payloadJSON = ev.payload_json;
    const raw = isEmptyEventPayload(payloadJSON) ? ev.payload : payloadJSON;
    const parsed = parseEventPayloadObject(raw);
    if (parsed && typeof parsed.kind === 'string' && SUPPRESSED_STATE_DELTA_KINDS.has(parsed.kind)) {
      return true;
    }
    // Legacy compatibility: already-persisted /handoff Turn 0 rows without payload_json store
    // the raw handoff summary text. Suppress only multiline/heading/[Turn ...] bodies, never
    // single-line operational notices such as "Mode switched to ...".
    if (isEmptyEventPayload(payloadJSON) && isEmptyEventPayload(ev.payload)
      && Number(ev.turn_seq) === 0
      && state.currentSession && state.currentSession.source === 'handoff') {
      const text = String(ev.summary_text || '');
      const trimmed = text.trim();
      // Match the newline check against the trimmed text so a stray trailing newline on a
      // single-line Turn 0 operational notice cannot falsely trigger multiline suppression.
      if (/[\r\n]/.test(trimmed) || /^#{1,6}\s/.test(trimmed) || trimmed.startsWith('[Turn ')) {
        return true;
      }
    }
    return false;
  }

  // Layer-2 CAS blob spill telemetry (tool_group / tool_result / tool_output) plus generic
  // failure/recovery notices are fully redundant with TurnTrace.ToolCalls and must never render.
  function isSuppressedTimelineEvent(ev) {
    if (!ev || typeof ev !== 'object') return false;
    const kind = String(ev.kind || '');
    if (SUPPRESSED_TIMELINE_KINDS.has(kind)) return true;
    if (kind === 'state_delta' && isSuppressedStateDeltaEvent(ev)) return true;
    if (kind === 'handoff_card' && state.handoffCard) return true;
    return false;
  }

  // A flow_progress entry reporting a failure while the session is unable to continue
  // AND the flow is still in a blocking-failure state must stay visible at top level.
  // Shared by chip styling and folding eligibility so the two can never diverge.
  function isFlowProgressBlockingFailEvent(ev) {
    if (!ev || ev.kind !== 'flow_progress') return false;
    const lowerSum = String(ev.summary_text || '').toLowerCase();
    if (!(lowerSum.includes('failed') || lowerSum.includes('error'))) return false;
    const sess = activeSessionObj();
    const sessionStuck = !sess || (typeof AceLab.isSessionUnableToContinue === 'function' && AceLab.isSessionUnableToContinue(sess));
    const runID = typeof AceLab.extractFlowRunID === 'function'
      ? AceLab.extractFlowRunID(ev.payload_json)
      : String(ev.payload_json || '').trim();
    const run = runID
      ? (state.flowsByID[runID] || (state.currentFlow && state.currentFlow.id === runID ? state.currentFlow : null))
      : null;
    const flowStillBlocking = !run || (typeof AceLab.isFlowBlockingFailure === 'function'
      ? AceLab.isFlowBlockingFailure(Object.assign({}, run, sess && sess.attention_state
        ? { origin_session_id: run.origin_session_id || sess.id || '', origin_session_attention_state: sess.attention_state }
        : {}))
      : false);
    return Boolean(sessionStuck && flowStillBlocking);
  }

  // Mid-turn progress events that belong chronologically inside their owning turn's trace.
  // user_message / user_steer / handoff_reply / assistant_message / error are never folded.
  function isFoldableMidTurnEvent(ev) {
    if (!ev || typeof ev !== 'object') return false;
    if (isSuppressedTimelineEvent(ev)) return false;
    const kind = String(ev.kind || '');
    // Blocking-failed flow_progress keeps its top-level .event-flow-chip.is-fail even when an
    // assistant_message exists for the same turn_seq; it folds only after the flow resolves
    // or the session recovers to idle.
    if (kind === 'flow_progress' && isFlowProgressBlockingFailEvent(ev)) return false;
    return FOLDABLE_MID_TURN_KINDS.has(kind);
  }

  function collectTurnEventAssignments(events, live) {
    const list = Array.isArray(events) ? events.slice() : [];
    list.sort((a, b) => Number((a && a.seq) || 0) - Number((b && b.seq) || 0));

    const byAssistantSeq = new Map();
    const liveEvents = [];
    const foldedSeqs = new Set();

    const assistantSeqsByTurn = new Map();
    for (const ev of list) {
      if (!ev || ev.kind !== 'assistant_message') continue;
      const tSeq = Number(ev.turn_seq || 0);
      if (!(tSeq > 0)) continue;
      if (!assistantSeqsByTurn.has(tSeq)) assistantSeqsByTurn.set(tSeq, []);
      assistantSeqsByTurn.get(tSeq).push(Number(ev.seq) || 0);
    }

    const liveTurnSeq = live ? Number(live.turnSeq || 0) : 0;

    for (const ev of list) {
      if (!isFoldableMidTurnEvent(ev)) continue;
      const tSeq = Number(ev.turn_seq || 0);
      if (!(tSeq > 0)) continue;
      const evSeq = Number(ev.seq) || 0;
      if (!(evSeq > 0)) continue;
      const turnAssistants = assistantSeqsByTurn.get(tSeq) || [];

      let ownerSeq = 0;
      for (const aSeq of turnAssistants) {
        if (aSeq > evSeq) {
          ownerSeq = aSeq;
          break;
        }
      }
      if (ownerSeq > 0) {
        if (!byAssistantSeq.has(ownerSeq)) byAssistantSeq.set(ownerSeq, []);
        byAssistantSeq.get(ownerSeq).push(ev);
        foldedSeqs.add(evSeq);
        continue;
      }
      if (liveTurnSeq > 0 && liveTurnSeq === tSeq && turnAssistants.length === 0) {
        liveEvents.push(ev);
        foldedSeqs.add(evSeq);
      }
    }

    return { byAssistantSeq, liveEvents, foldedSeqs };
  }

  function parseTurnTrace(payloadJSON) {
    if (!payloadJSON || typeof payloadJSON !== 'string') return null;
    try {
      const parsed = JSON.parse(payloadJSON);
      if (!parsed || typeof parsed !== 'object') return null;
      const src = (parsed.trace && typeof parsed.trace === 'object') ? parsed.trace : parsed;
      const thoughtText = String(src.thinking || src.reasoning || src.thought || '');
      const thinkSec = typeof src.thinking_duration_sec === 'number'
        ? src.thinking_duration_sec
        : (typeof src.thinking_ms === 'number' ? src.thinking_ms / 1000 : 0);
      const durSec = typeof src.duration_sec === 'number'
        ? src.duration_sec
        : (typeof src.duration_ms === 'number' ? src.duration_ms / 1000 : 0);
      const rawTools = Array.isArray(src.tool_calls) ? src.tool_calls : (Array.isArray(src.tools) ? src.tools : []);
      const tools = rawTools.map((t, i) => AceLab.normalizeToolCall(t, i)).filter(Boolean);

      const steps = [];
      if (Array.isArray(src.steps) && src.steps.length > 0) {
        let thIdx = 0;
        let stIdx = 0;
        let txIdx = 0;
        for (const rawSt of src.steps) {
          if (!rawSt || typeof rawSt !== 'object') continue;
          if (rawSt.kind === 'thinking') {
            thIdx++;
            const stSec = typeof rawSt.duration_sec === 'number'
              ? rawSt.duration_sec
              : (typeof rawSt.thinking_ms === 'number' ? rawSt.thinking_ms / 1000 : 0);
            steps.push({
              kind: 'thinking',
              id: String(rawSt.id || `th-${thIdx}`),
              text: String(rawSt.text || ''),
              durationSec: stSec,
              startedAtMs: Number(rawSt.started_at_ms || rawSt.ts_ms || 0)
            });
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
          steps.push({ kind: 'thinking', id: 'th-1', text: thoughtText, durationSec: thinkSec });
        }
        for (const t of tools) {
          steps.push({ kind: 'tool', id: t.id });
        }
      }

      if (!thoughtText && tools.length === 0 && steps.length === 0 && !durSec) return null;
      return {
        thinking: thoughtText ? { text: thoughtText, durationSec: thinkSec } : null,
        tools,
        steps,
        durationSec: durSec,
        startedAtMs: Number(src.started_at_ms || 0),
        durationMs: Number(src.duration_ms || 0)
      };
    } catch (err) {
      return null;
    }
  }

  function clampUTF16Offset(str, minOff, rawOff) {
    const s = String(str || '');
    const lo = Math.max(0, Math.min(s.length, Number.isFinite(minOff) ? Math.floor(minOff) : 0));
    const raw = Number.isFinite(rawOff) ? Math.floor(rawOff) : lo;
    let off = Math.max(lo, Math.min(s.length, raw));
    if (off > lo && off < s.length) {
      const code = s.charCodeAt(off - 1);
      if (code >= 0xD800 && code <= 0xDBFF && off + 1 <= s.length) {
        off += 1;
      }
    }
    return off;
  }

  function splitTurnBySteers(steps, fullText) {
    if (!Array.isArray(steps) || !steps.some((st) => st && st.kind === 'steer')) {
      return null;
    }
    const textStr = String(fullText || '');
    const segments = [];
    const steers = [];
    let curSteps = [];
    let prevOff = 0;
    for (const st of steps) {
      if (!st || typeof st !== 'object') continue;
      if (st.kind === 'steer') {
        const off = clampUTF16Offset(textStr, prevOff, Number(st.text_offset || 0));
        segments.push({
          steps: curSteps,
          text: textStr.slice(prevOff, off),
          baseOffset: prevOff
        });
        steers.push({
          id: String(st.id || `st-${steers.length + 1}`),
          text: String(st.text || '')
        });
        curSteps = [];
        prevOff = off;
      } else {
        curSteps.push(st);
      }
    }
    segments.push({
      steps: curSteps,
      text: textStr.slice(prevOff),
      baseOffset: prevOff
    });
    return { segments, steers };
  }

  function splitTurnEventsBySteers(turnEvents, segCount, turnSteerEvs) {
    const evs = Array.isArray(turnEvents) ? turnEvents.slice() : [];
    const count = Number(segCount || 0);
    if (count <= 1 || evs.length === 0) return [evs];
    const steers = Array.isArray(turnSteerEvs)
      ? turnSteerEvs.filter((s) => s && Number(s.seq || 0) > 0)
      : [];
    const out = [];
    for (let i = 0; i < count; i++) out.push([]);
    if (steers.length === 0) {
      out[count - 1] = evs;
      return out;
    }
    for (const ev of evs) {
      const evSeq = Number((ev && ev.seq) || 0);
      let seg = 0;
      for (let i = 0; i < steers.length && i < count - 1; i++) {
        if (evSeq >= Number(steers[i].seq)) seg = i + 1;
      }
      out[seg].push(ev);
    }
    return out;
  }

  function mergeTurnEventsIntoSteps(steps, tools, turnEvents, traceStartedAtMs, opts) {
    const baseSteps = Array.isArray(steps) ? steps.filter((st) => st && typeof st === 'object') : [];
    const evs = Array.isArray(turnEvents)
      ? turnEvents
          .filter((ev) => ev && typeof ev === 'object')
          .slice()
          .sort((a, b) => Number(a.seq || 0) - Number(b.seq || 0))
      : [];
    if (evs.length === 0) return baseSteps;

    const toolById = new Map();
    for (const t of (Array.isArray(tools) ? tools : [])) {
      if (t && t.id) toolById.set(t.id, t);
    }

    const startBase = Number(traceStartedAtMs || 0) > 0 ? Number(traceStartedAtMs) : 0;
    let cursorMs = startBase;
    const stepStartMs = [];
    for (const st of baseSteps) {
      let ts = 0;
      if (st.kind === 'tool') {
        const t = toolById.get(st.id);
        const toolStartMs = (t && Number(t.startedAtMs || 0) > 0)
          ? Number(t.startedAtMs)
          : Number(st.startedAtMs || 0);
        if (toolStartMs > 0) {
          ts = Math.max(cursorMs, toolStartMs);
          cursorMs = Math.max(cursorMs, ts + Math.max(0, Number((t && t.durationMs) || 0)));
        } else {
          ts = cursorMs;
        }
      } else {
        const stMs = Number(st.startedAtMs || 0);
        const stDurMs = (st.kind === 'thinking' && Number(st.durationSec || 0) > 0)
          ? Math.round(Number(st.durationSec) * 1000)
          : 0;
        if (stMs > 0) {
          ts = Math.max(cursorMs, stMs);
          cursorMs = Math.max(cursorMs, ts + stDurMs);
        } else {
          ts = cursorMs;
          if (stDurMs > 0 && cursorMs > 0) cursorMs += stDurMs;
        }
      }
      stepStartMs.push(ts);
    }
    const hasTimestamps = stepStartMs.some((ts) => ts > 0);

    const clampBeforeFinalText = Boolean(opts && opts.clampBeforeFinalText);
    let lastTextIdx = -1;
    for (let k = 0; k < baseSteps.length; k++) {
      if (baseSteps[k].kind === 'text') lastTextIdx = k;
    }
    let hasPostSteps = false;
    let firstPostTs = 0;
    if (lastTextIdx >= 0) {
      for (let j = lastTextIdx + 1; j < baseSteps.length; j++) {
        if (baseSteps[j].kind !== 'text') {
          hasPostSteps = true;
          break;
        }
      }
      for (let j = lastTextIdx + 1; j < baseSteps.length; j++) {
        if (stepStartMs[j] > 0) {
          firstPostTs = stepStartMs[j];
          break;
        }
      }
    }

    const slots = [];
    for (let k = 0; k <= baseSteps.length; k++) slots.push([]);

    for (const ev of evs) {
      const evCreated = Number(ev.created_at || 0);
      const evEndWindowMs = evCreated > 0 ? (evCreated * 1000 + 999) : 0;
      let maxIdx;
      if (clampBeforeFinalText && lastTextIdx >= 0 && (!hasPostSteps || (firstPostTs > 0 && evEndWindowMs > 0 && evEndWindowMs < firstPostTs))) {
        maxIdx = lastTextIdx;
      } else {
        maxIdx = baseSteps.length;
      }
      let pos = 0;
      if (!hasTimestamps || evEndWindowMs <= 0) {
        pos = maxIdx;
      } else {
        pos = 0;
        while (pos < maxIdx && (stepStartMs[pos] === 0 || stepStartMs[pos] <= evEndWindowMs)) pos++;
      }
      slots[pos].push({
        kind: 'event',
        id: `ev-${ev.seq}`,
        ev,
        startedAtMs: evCreated > 0 ? evCreated * 1000 : 0
      });
    }

    const merged = [];
    for (let k = 0; k <= baseSteps.length; k++) {
      for (const s of slots[k]) merged.push(s);
      if (k < baseSteps.length) merged.push(baseSteps[k]);
    }
    return merged;
  }

  function resolveInterleavedBlocks(steps, fullText, baseOffset) {
    const textStr = String(fullText || '');
    const base = Number.isFinite(Number(baseOffset)) ? Math.max(0, Math.floor(Number(baseOffset))) : 0;
    const stepList = Array.isArray(steps) ? steps.filter((st) => st && typeof st === 'object') : [];
    const hasTextStep = stepList.some((st) => st.kind === 'text');
    if (!hasTextStep) {
      const legacyBlocks = [];
      if (stepList.length > 0) {
        legacyBlocks.push({ kind: 'trace', steps: stepList });
      }
      if (textStr) {
        legacyBlocks.push({
          kind: 'prose',
          id: 'tx-tail',
          text: textStr,
          startOffset: base,
          endOffset: base + textStr.length
        });
      }
      return legacyBlocks;
    }

    const blocks = [];
    let curTraceSteps = [];
    let cursor = 0;
    let proseIdx = 1;

    const flushTrace = () => {
      if (curTraceSteps.length > 0) {
        blocks.push({ kind: 'trace', steps: curTraceSteps });
        curTraceSteps = [];
      }
    };

    for (const st of stepList) {
      if (st.kind === 'thinking' || st.kind === 'tool' || st.kind === 'event') {
        curTraceSteps.push(st);
      } else if (st.kind === 'text') {
        const rawOff = Number.isFinite(Number(st.text_offset)) ? Math.floor(Number(st.text_offset)) : (base + cursor);
        const rawLen = Number.isFinite(Number(st.text_len)) ? Math.max(0, Math.floor(Number(st.text_len))) : 0;
        const relStart = clampUTF16Offset(textStr, cursor, rawOff - base);
        const relEnd = clampUTF16Offset(textStr, relStart, (rawOff + rawLen) - base);
        const hasPrecedingProse = curTraceSteps.length === 0 && blocks.length > 0 && blocks[blocks.length - 1].kind === 'prose';
        const gapNonEmpty = relStart > cursor && textStr.slice(cursor, relStart).trim() !== '';
        const sliceStart = (relStart > cursor && (gapNonEmpty || hasPrecedingProse)) ? cursor : relStart;
        const slice = textStr.slice(sliceStart, relEnd);
        if (slice.trim() !== '') {
          cursor = Math.max(cursor, relEnd);
          if (hasPrecedingProse) {
            const prev = blocks[blocks.length - 1];
            prev.text += slice;
            prev.endOffset = base + cursor;
          } else {
            flushTrace();
            blocks.push({
              kind: 'prose',
              id: String(st.id || `tx-${proseIdx++}`),
              text: slice,
              startOffset: base + sliceStart,
              endOffset: base + cursor
            });
          }
        }
      }
    }

    if (cursor < textStr.length) {
      const tail = textStr.slice(cursor);
      if (tail.trim() !== '') {
        if (curTraceSteps.length === 0 && blocks.length > 0 && blocks[blocks.length - 1].kind === 'prose') {
          const prev = blocks[blocks.length - 1];
          prev.text += tail;
          prev.endOffset = base + textStr.length;
        } else {
          flushTrace();
          blocks.push({
            kind: 'prose',
            id: 'tx-tail',
            text: tail,
            startOffset: base + cursor,
            endOffset: base + textStr.length
          });
        }
      }
    }

    flushTrace();
    return blocks;
  }

  function toolsForSegment(segSteps, allTools, assignedToolIds, includeUnassigned) {
    const list = Array.isArray(allTools) ? allTools : [];
    const byId = new Map();
    for (const t of list) {
      if (t && t.id) byId.set(t.id, t);
    }
    const out = [];
    const localSeen = new Set();
    for (const st of (Array.isArray(segSteps) ? segSteps : [])) {
      if (st && st.kind === 'tool' && st.id && byId.has(st.id) && !localSeen.has(st.id)) {
        localSeen.add(st.id);
        if (assignedToolIds) assignedToolIds.add(st.id);
        out.push(byId.get(st.id));
      }
    }
    if (includeUnassigned) {
      for (const t of list) {
        if (t && t.id && !localSeen.has(t.id) && (!assignedToolIds || !assignedToolIds.has(t.id))) {
          localSeen.add(t.id);
          if (assignedToolIds) assignedToolIds.add(t.id);
          out.push(t);
        }
      }
    }
    return out;
  }

  function renderThinkingBlockHTML(th, key, isActive, isLive, stepId, autoExpand) {
    if (!th || (!th.text && !isActive)) return '';
    const liveMode = Boolean(isLive || isActive);
    const autoOpen = !liveMode && Boolean(autoExpand && currentThinkingDisplay() === 'always_expanded');
    const expanded = liveMode
      ? Boolean(th.expanded)
      : (state.expandedThinking.has(key) || (autoOpen && !getCollapsedThinkingSet().has(key)));
    let lastLine = tr('chat.analyzing_workspace', 'Analyzing workspace…', 'ワークスペースを解析中…');
    if (isActive && !expanded && th.text) {
      const trimmed = String(th.text).trim();
      if (trimmed) {
        const nlIdx = trimmed.lastIndexOf('\n');
        lastLine = (nlIdx >= 0 ? trimmed.slice(nlIdx + 1).trim() : trimmed) || lastLine;
      }
    }
    const durStr = formatDurationSec(th.durationSec || 0);
    const label = isActive
      ? `Thinking… <span class="tabular">${esc(durStr)}</span>`
      : `Thought for <span class="tabular">${esc(durStr)}</span>`;
    const preview = (isActive && !expanded) ? `<span class="thinking-preview">${esc(lastLine)}</span>` : '';
    const body = expanded
      ? `<div class="thinking-body">${AceLab.renderMarkdown(th.text || tr('chat.starting_reasoning', 'Starting reasoning trace…', '推論トレースを開始中…'), { isStreaming: isActive, streamKey: `think:${key}` })}</div>`
      : '';
    return `<div class="thinking-block think-row" data-step-id="${esc(stepId || '')}">
      <button type="button" class="thinking-toggle${isActive ? ' is-active' : ''}" data-action="toggle-thinking" data-think-key="${esc(key)}" data-step-id="${esc(stepId || '')}" data-live="${liveMode ? '1' : '0'}" aria-expanded="${expanded ? 'true' : 'false'}" data-auto-open="${autoOpen ? '1' : '0'}">
        <span class="thinking-ico">${ico('sparkles', 14)}</span>
        <span>${label}</span>
        ${preview}
        ${ico(expanded ? 'chevron-down' : 'chevron-right', 14)}
      </button>${body}
    </div>`;
  }

  function renderToolTimelineHTML(tools, turnKey, groupKeyPrefix) {
    if (!Array.isArray(tools) || tools.length === 0) return '';
    const isLiveTurn = String(turnKey || '').startsWith('live-');
    const grpPrefix = groupKeyPrefix || turnKey;
    const segments = [];
    let i = 0;
    const isReadLike = (t) => (t.kind === 'read' || t.kind === 'search') && t.status !== 'failed';
    while (i < tools.length) {
      if (isReadLike(tools[i])) {
        const grp = [tools[i]];
        let j = i + 1;
        while (j < tools.length && isReadLike(tools[j])) {
          grp.push(tools[j]);
          j++;
        }
        if (grp.length >= 2) {
          segments.push({ type: 'group', id: `${grpPrefix}-grp-${i}`, items: grp });
          i = j;
          continue;
        }
      }
      segments.push({ type: 'single', item: tools[i] });
      i++;
    }

    return `<div class="tool-timeline">${segments.map((seg) => {
      if (seg.type === 'group') {
        const open = state.expandedGroups.has(seg.id);
        const running = seg.items.some((x) => x.status === 'in_progress');
        const reads = seg.items.filter((x) => x.kind === 'read').length;
        const searches = seg.items.filter((x) => x.kind === 'search').length;
        const labelParts = [];
        if (reads) labelParts.push(`${reads} file${reads === 1 ? '' : 's'}`);
        if (searches) labelParts.push(`${searches} search${searches === 1 ? '' : 'es'}`);
        const previewItems = seg.items.slice(0, 2).map((x) => {
          const base = String(x.target || x.name || '').split('/').pop();
          return base || x.name;
        });
        const preview = previewItems.join(', ') + (seg.items.length > 2 ? `, +${seg.items.length - 2}` : '');
        const stHTML = running
          ? `<span class="tool-st-run">${ico('spinner', 14, 'ico-spin')}<span>${esc(tr('chat.tool_status_running', 'running', '実行中'))}</span></span>`
          : `<span class="tool-st-ok tabular">${ico('check', 16)}<span>${esc(tr('chat.tool_status_done', 'done', '完了'))}</span></span>`;
        const drawer = open ? `<div class="tool-drawer"><div class="tool-sub-list">${seg.items.map((x) => `
          <div class="tool-sub-item">
            <span class="tool-head-left"><span class="tool-kind-ico read">${ico(x.kind === 'search' ? 'file-search' : 'file-text', 16)}</span><span>${esc(x.name)}</span><span class="tool-target">${esc(x.target)}</span></span>
            <span class="tool-st-ok tabular">${x.status === 'in_progress' ? ico('spinner', 14, 'ico-spin') : ico('check', 16)} ${esc(x.duration || '')}</span>
          </div>`).join('')}</div></div>` : '';
        return `<div class="tool-row">
          <button type="button" class="tool-head" data-action="toggle-tool-group" data-gid="${esc(seg.id)}" data-live="${isLiveTurn ? '1' : '0'}" aria-expanded="${open ? 'true' : 'false'}">
            <span class="tool-head-left">
              <span class="tool-kind-ico read">${ico('file-search', 14)}</span>
              <span class="tool-label">${esc(tr('chat.tool_explored', 'Explored {targets}', '{targets} を探索', { targets: labelParts.join(' & ') }))}</span>
              <span class="tool-target">(${esc(preview)})</span>
            </span>
            <span class="tool-head-right">${stHTML}${ico(open ? 'chevron-down' : 'chevron-right', 14)}</span>
          </button>${drawer}
        </div>`;
      }

      const t = seg.item;
      const toolKey = `${turnKey}-${t.id}`;
      const isFailed = t.status === 'failed';
      const open = (isFailed && isLiveTurn)
        ? !state.collapsedFailedTools.has(toolKey)
        : state.expandedTools.has(toolKey);
      const icoName = t.kind === 'edit' ? 'edit'
        : (t.kind === 'exec' ? 'terminal'
          : (t.kind === 'search' ? 'file-search'
            : (t.kind === 'mcp' ? 'sparkles'
              : (t.kind === 'read' ? 'file-text' : 'target'))));
      const cls = t.kind === 'edit' ? 'edit'
        : (t.kind === 'exec' ? 'exec'
          : (t.kind === 'mcp' ? 'mcp'
            : ((t.kind === 'read' || t.kind === 'search') ? 'read' : 'other')));
      const diffStat = (t.added || t.removed)
        ? `<span class="tool-diff-stat tabular"><span class="diff-add">+${esc(t.added || 0)}</span><span class="diff-del">-${esc(t.removed || 0)}</span></span>`
        : '';
      const stHTML = t.status === 'in_progress'
        ? `<span class="tool-st-run">${ico('spinner', 14, 'ico-spin')}<span>${esc(tr('chat.tool_status_running', 'running', '実行中'))}</span></span>`
        : (t.status === 'failed'
          ? `<span class="tool-st-err">${ico('close-sm', 16)}<span>${esc(tr('chat.tool_status_failed', 'failed', '失敗'))}</span></span>`
          : `<span class="tool-st-ok tabular">${ico('check', 16)}<span>${esc(t.duration || tr('chat.tool_status_done', 'done', '完了'))}</span></span>`);

      let drawer = '';
      if (open) {
        const inner = [];
        if (t.diff) inner.push(`<div><div class="tool-io-label">${esc(tr('chat.tool_io_diff', 'Unified Diff', '差分'))}</div><div class="tool-io-pre">${AceLab.renderCodeLines('diff', t.diff)}</div></div>`);
        if (t.input) inner.push(`<div><div class="tool-io-label">${esc(tr('chat.tool_io_input', 'Command / Input', 'コマンド・入力'))}</div><div class="tool-io-pre">${esc(t.input)}</div></div>`);
        if (t.output) inner.push(`<div><div class="tool-io-label">${esc(tr('chat.tool_io_output', 'Output', '出力'))}</div><div class="tool-io-pre">${esc(t.output)}</div></div>`);
        drawer = `<div class="tool-drawer">${inner.join('') || `<div>${esc(tr('chat.tool_no_payload', 'No payload captured.', '取得できた内容はありません。'))}</div>`}</div>`;
      }

      return `<div class="tool-row">
        <button type="button" class="tool-head" data-action="toggle-tool" data-tid="${esc(toolKey)}" data-failed="${isFailed ? '1' : '0'}" data-live="${isLiveTurn ? '1' : '0'}" aria-expanded="${open ? 'true' : 'false'}">
          <span class="tool-head-left">
            <span class="tool-kind-ico ${cls}">${ico(icoName, 14)}</span>
            <span class="tool-label">${esc(t.name)}</span>
            <span class="tool-target">${esc(t.target)}</span>
            ${diffStat}
          </span>
          <span class="tool-head-right">${stHTML}${ico(open ? 'chevron-down' : 'chevron-right', 14)}</span>
        </button>${drawer}
      </div>`;
    }).join('')}</div>`;
  }

  function renderFlowProgressChipHTML(ev, opts) {
    const options = opts || {};
    const runID = typeof AceLab.extractFlowRunID === 'function'
      ? AceLab.extractFlowRunID(ev.payload_json)
      : String(ev.payload_json || '').trim();
    const lowerSum = String(ev.summary_text || '').toLowerCase();
    let chipMod = '';
    let chipIco = ico('flow', 16);
    if (lowerSum.includes('failed') || lowerSum.includes('error')) {
      if (isFlowProgressBlockingFailEvent(ev)) {
        chipMod = ' is-fail';
        chipIco = ico('alert', 16);
      }
    } else if (lowerSum.includes('completed') || lowerSum.includes('done') || lowerSum.includes('passed')) {
      chipMod = ' is-done';
      chipIco = ico('check', 16);
    } else if (lowerSum.includes('cancelled') || lowerSum.includes('canceled')) {
      chipMod = ' is-cancel';
      chipIco = ico('close-sm', 16);
    }
    const openBtn = runID
      ? `<button type="button" class="btn ghost sm" data-action="open-flow" data-run-id="${esc(runID)}">${ico('external', 16)}<span>${esc(tr('chat.flow_canvas', 'Canvas', 'キャンバス'))}</span></button>`
      : '';
    const inTrace = Boolean(options.inTrace);
    const traceAttrs = inTrace
      ? ` data-trace-event-seq="${esc(ev.seq)}" data-trace-event-kind="flow_progress"`
      : '';
    return `<div class="event-flow-chip${chipMod}${inTrace ? ' is-in-trace' : ''}"${traceAttrs}>
      <span class="event-flow-chip-main"><span class="event-flow-chip-ico">${chipIco}</span><span class="event-flow-chip-text">${esc(ev.summary_text || tr('chat.flow_progress_updated', 'Flow progress updated', 'フローの進捗を更新しました'))}</span></span>
      ${openBtn}
    </div>`;
  }

  function renderTraceEventHTML(ev) {
    if (!ev || typeof ev !== 'object') return '';
    if (ev.kind === 'flow_progress') {
      return renderFlowProgressChipHTML(ev, { inTrace: true });
    }
    if (ev.kind === 'probe_result') {
      const ok = String(ev.summary_text || '').toLowerCase().includes('passed');
      return `<div class="trace-event-row ${ok ? 'is-probe-ok' : 'is-probe-fail'}" data-trace-event-seq="${esc(ev.seq)}" data-trace-event-kind="probe_result"><span class="trace-event-ico">${ico(ok ? 'check' : 'alert', 16)}</span><span class="trace-event-text">${esc(ev.summary_text || '')}</span></div>`;
    }
    return `<div class="trace-event-row is-delta" data-trace-event-seq="${esc(ev.seq)}" data-trace-event-kind="${esc(ev.kind || 'event')}"><span class="trace-event-ico">${ico('zap', 16)}</span><span class="trace-event-text">${esc(ev.summary_text || '')}</span></div>`;
  }

  function renderInterleavedTraceHTML(steps, tools, turnKey, opts) {
    const options = opts || {};
    const isLive = Boolean(options.isLive);
    const activeThinkingStepId = String(options.activeThinkingStepId || '');
    const grpBase = String(options.groupPrefix || turnKey || '');
    const toolList = Array.isArray(tools) ? tools : [];
    const stepList = Array.isArray(steps) ? steps : [];

    const toolById = new Map();
    for (const t of toolList) {
      if (t && t.id) toolById.set(t.id, t);
    }

    const usedToolIds = new Set();
    const blocks = [];
    let batchTools = [];
    let runIdx = 0;

    const flushBatch = () => {
      if (batchTools.length > 0) {
        blocks.push(renderToolTimelineHTML(batchTools, turnKey, `${grpBase}-run-${runIdx++}`));
        batchTools = [];
      }
    };

    for (const st of stepList) {
      if (!st || typeof st !== 'object') continue;
      if (st.kind === 'tool') {
        const tool = toolById.get(st.id);
        if (tool && !usedToolIds.has(tool.id)) {
          usedToolIds.add(tool.id);
          batchTools.push(tool);
        }
      } else if (st.kind === 'thinking') {
        const isStepActive = Boolean(isLive && activeThinkingStepId && st.id === activeThinkingStepId);
        if (!st.text && !isStepActive) continue;
        flushBatch();
        const stepKey = `${turnKey}-${st.id || 'th'}`;
        blocks.push(renderThinkingBlockHTML(st, stepKey, isStepActive, isLive, st.id || '', Boolean(options.autoExpandThinking)));
      } else if (st.kind === 'event' && st.ev) {
        flushBatch();
        const evHTML = renderTraceEventHTML(st.ev);
        if (evHTML) blocks.push(evHTML);
      }
    }
    flushBatch();

    const remaining = toolList.filter((t) => t && t.id && !usedToolIds.has(t.id));
    if (remaining.length > 0) {
      blocks.push(renderToolTimelineHTML(remaining, turnKey, `${grpBase}-run-${runIdx++}`));
    }

    return blocks.length ? `<div class="trace-steps-stack">${blocks.join('')}</div>` : '';
  }

  function renderTraceOutputBlockHTML(proseText, outputKey, opts) {
    const options = opts || {};
    const isLive = Boolean(options.isLive);
    const key = String(outputKey || '');
    const open = !getCollapsedOutputsSet().has(key);
    const label = tr('chat.trace_output_label', 'Intermediate output');
    const preview = !open ? extractPreviewLine(proseText, 88) : '';
    let bodyHTML = '';
    if (open) {
      const rendered = options.renderedHTML !== undefined
        ? options.renderedHTML
        : AceLab.renderMarkdown(proseText, { isStreaming: false });
      bodyHTML = `<div class="trace-output-body"><div class="prose md-body trace-interleaved-prose">${rendered}</div></div>`;
    }
    return `<div class="trace-output-block${open ? ' is-open' : ''}" data-output-key="${esc(key)}">
      <button type="button" class="trace-output-toggle" data-action="toggle-trace-output" data-output-key="${esc(key)}" data-live="${isLive ? '1' : '0'}" aria-expanded="${open ? 'true' : 'false'}">
        <span class="trace-output-left"><span class="trace-output-ico">${ico('chat', 16)}</span><span class="trace-output-label">${esc(label)}</span>${preview ? `<span class="trace-output-preview">${esc(preview)}</span>` : ''}</span>
        <span class="trace-output-right">${ico(open ? 'chevron-down' : 'chevron-right', 14)}</span>
      </button>${bodyHTML}
    </div>`;
  }

  function buildTraceSummary(blocks, tools, opts) {
    const options = opts || {};
    const blockList = Array.isArray(blocks) ? blocks : [];
    const toolList = Array.isArray(tools) ? tools : [];
    const thinkingOpt = options.thinking || null;

    let thinkCount = 0;
    let stepsThinkSec = 0;
    let outputCount = 0;
    let eventCount = 0;
    let latestThinkingText = '';
    let latestProseText = '';
    let latestEventText = '';

    for (const blk of blockList) {
      if (!blk) continue;
      if (blk.kind === 'trace') {
        const stepList = Array.isArray(blk.steps) ? blk.steps : [];
        for (const st of stepList) {
          if (st && st.kind === 'thinking' && String(st.text || '').trim() !== '') {
            thinkCount++;
            if (typeof st.durationSec === 'number' && st.durationSec > 0) stepsThinkSec += st.durationSec;
            latestThinkingText = String(st.text || '');
          } else if (st && st.kind === 'event' && st.ev) {
            eventCount++;
            latestEventText = String(st.ev.summary_text || '');
          }
        }
      } else if (blk.kind === 'prose') {
        const txt = String(blk.text || '');
        if (txt.trim() !== '') {
          outputCount++;
          latestProseText = txt;
        }
      }
    }

    const toolCount = toolList.length;
    let failCount = 0;
    let runningTool = null;
    for (const t of toolList) {
      if (!t) continue;
      if (t.status === 'failed') failCount++;
      if (t.status === 'in_progress') runningTool = t;
    }
    const totalThinkSec = (thinkCount > 0 && thinkingOpt && typeof thinkingOpt.durationSec === 'number' && thinkingOpt.durationSec > 0)
      ? thinkingOpt.durationSec
      : stepsThinkSec;
    const durText = totalThinkSec > 0 ? formatDurationSec(totalThinkSec) : '';
    const toolPart = `${toolCount} tool call${toolCount === 1 ? '' : 's'}`;
    const outputPart = `${outputCount} output${outputCount === 1 ? '' : 's'}`;
    const eventPart = `${eventCount} event${eventCount === 1 ? '' : 's'}`;

    let labelHTML = '';
    if (options.isLive && options.isThinking) {
      labelHTML = `Thinking…${totalThinkSec > 0 ? ` <span class="tabular">${esc(durText)}</span>` : ''}`;
      if (toolCount > 0) labelHTML += ` · ${esc(toolPart)}`;
      if (outputCount > 0) labelHTML += ` · ${esc(outputPart)}`;
      if (eventCount > 0) labelHTML += ` · ${esc(eventPart)}`;
    } else if (options.isLive && runningTool) {
      labelHTML = `Running ${esc(runningTool.name || '')}`;
      if (toolCount > 1) labelHTML += ` · ${esc(toolPart)}`;
      if (outputCount > 0) labelHTML += ` · ${esc(outputPart)}`;
      if (eventCount > 0) labelHTML += ` · ${esc(eventPart)}`;
    } else {
      if (thinkCount > 0 && toolCount > 0) {
        labelHTML = totalThinkSec > 0
          ? `Thought <span class="tabular">${esc(durText)}</span> · ${esc(toolPart)}`
          : `${thinkCount} thought${thinkCount === 1 ? '' : 's'} · ${esc(toolPart)}`;
      } else if (thinkCount > 0) {
        labelHTML = totalThinkSec > 0
          ? `Thought for <span class="tabular">${esc(durText)}</span>`
          : 'Thought';
      } else if (toolCount > 0) {
        labelHTML = esc(toolPart);
      } else if (outputCount > 0) {
        labelHTML = esc(outputPart);
      } else if (eventCount > 0) {
        labelHTML = esc(eventPart);
      }
      if (outputCount > 0 && (thinkCount > 0 || toolCount > 0)) {
        labelHTML += ` · ${esc(outputPart)}`;
      }
      if (eventCount > 0 && (thinkCount > 0 || toolCount > 0 || outputCount > 0)) {
        labelHTML += ` · ${esc(eventPart)}`;
      }
      if (!labelHTML && options.isLive) {
        labelHTML = esc(tr('chat.trace_working', 'Working…'));
      }
    }
    if (failCount > 0) {
      labelHTML += ` <span class="trace-summary-fail">· ${failCount} failed</span>`;
    }

    let preview = '';
    if (options.isLive) {
      if (options.isThinking) {
        const thinkSrc = (thinkingOpt && String(thinkingOpt.text || '').trim() !== '')
          ? String(thinkingOpt.text)
          : latestThinkingText;
        const thinkLine = lastNonEmptyLine(thinkSrc);
        if (thinkLine) preview = extractPreviewLine(thinkLine, 96);
      }
      if (!preview && runningTool) {
        const rt = String(runningTool.target || runningTool.name || '').trim();
        if (rt) preview = extractPreviewLine(rt, 96);
      }
      if (!preview && latestProseText) {
        preview = extractPreviewLine(latestProseText, 96);
      }
      if (!preview && latestEventText) {
        preview = extractPreviewLine(latestEventText, 96);
      }
      if (!preview && toolList.length > 0) {
        const lastTool = toolList[toolList.length - 1];
        const lt = lastTool ? String(lastTool.target || lastTool.name || '').trim() : '';
        if (lt) preview = extractPreviewLine(lt, 96);
      }
    }

    return {
      labelHTML,
      preview,
      thinkCount,
      toolCount,
      failCount,
      outputCount,
      eventCount,
      totalThinkSec,
      runningTool
    };
  }

  function renderCollapsedCompletedTraceHTML(trace, turnKey, opts) {
    if (!trace) return '';
    const options = opts || {};
    const steps = Array.isArray(trace.steps) ? trace.steps : [];
    const tools = Array.isArray(trace.tools) ? trace.tools : [];
    const effectiveSteps = (steps.length === 0 && trace.thinking && trace.thinking.text)
      ? [{ kind: 'thinking', id: 'th-1', text: trace.thinking.text, durationSec: trace.thinking.durationSec || 0 }]
      : steps;
    let blocks;
    if (Array.isArray(trace.blocks)) {
      blocks = (trace.blocks.length > 0 || effectiveSteps.length === 0)
        ? trace.blocks
        : [{ kind: 'trace', steps: effectiveSteps }];
    } else {
      blocks = effectiveSteps.length > 0 ? [{ kind: 'trace', steps: effectiveSteps }] : [];
    }
    const summary = buildTraceSummary(blocks, tools, {
      isLive: false,
      thinking: trace.thinking || null
    });
    if (summary.thinkCount === 0 && summary.toolCount === 0 && summary.outputCount === 0 && summary.eventCount === 0) return '';
    const renderProse = typeof options.renderProse === 'function'
      ? options.renderProse
      : (typeof trace.renderProse === 'function' ? trace.renderProse : null);

    const autoExpandThinking = Boolean(options.autoExpandThinking && currentThinkingDisplay() === 'always_expanded' && summary.thinkCount > 0);
    const open = state.expandedTraces.has(turnKey) || (autoExpandThinking && !getCollapsedTracesSet().has(turnKey));
    let bodyHTML = '';
    if (open) {
      const assignedToolIds = new Set();
      let lastTraceIdx = -1;
      for (let b = 0; b < blocks.length; b++) {
        if (blocks[b] && blocks[b].kind === 'trace') lastTraceIdx = b;
      }
      const bodyParts = [];
      let seenTraceBlocks = 0;
      for (let b = 0; b < blocks.length; b++) {
        const blk = blocks[b];
        if (!blk) continue;
        if (blk.kind === 'trace') {
          const includeUnassigned = b === lastTraceIdx;
          const blkTools = toolsForSegment(blk.steps, tools, assignedToolIds, includeUnassigned);
          const blkPrefix = seenTraceBlocks === 0 ? turnKey : `${turnKey}-blk-${b}`;
          seenTraceBlocks++;
          const blkHTML = renderInterleavedTraceHTML(blk.steps, blkTools, turnKey, {
            isLive: false,
            autoExpandThinking,
            groupPrefix: blkPrefix
          });
          if (blkHTML) bodyParts.push(blkHTML);
        } else if (blk.kind === 'prose' && String(blk.text || '').trim() !== '') {
          const outputKey = `${turnKey}-out-${blk.id || b}`;
          const renderedHTML = renderProse ? renderProse(blk, b) : undefined;
          bodyParts.push(renderTraceOutputBlockHTML(blk.text, outputKey, { isLive: false, renderedHTML }));
        }
      }
      if (lastTraceIdx < 0) {
        const leftoverTools = toolsForSegment([], tools, assignedToolIds, true);
        if (leftoverTools.length > 0) {
          const leftoverHTML = renderInterleavedTraceHTML([], leftoverTools, turnKey, {
            isLive: false,
            autoExpandThinking,
            groupPrefix: `${turnKey}-unassigned`
          });
          if (leftoverHTML) bodyParts.unshift(leftoverHTML);
        }
      }
      bodyHTML = bodyParts.length ? `<div class="trace-steps-stack">${bodyParts.join('')}</div>` : '';
    }
    return `<div class="trace-summary-block${open ? ' is-open' : ''}">
      <button type="button" class="trace-summary-btn" data-action="toggle-trace" data-trace-key="${esc(turnKey)}" aria-expanded="${open ? 'true' : 'false'}" data-auto-open="${autoExpandThinking ? '1' : '0'}">
        <span class="trace-summary-left">${ico('sparkles', 16)}<span class="trace-summary-label">${summary.labelHTML}</span></span>
        <span class="trace-summary-right"><span class="trace-toggle-hint">${esc(open ? tr('chat.trace_hide', 'Collapse') : tr('chat.trace_show', 'Expand'))}</span>${ico(open ? 'chevron-down' : 'chevron-right', 14)}</span>
      </button>
      ${open ? `<div class="trace-summary-body">${bodyHTML}</div>` : ''}
    </div>`;
  }

  function renderCompletedAssistantHTML(ctx) {
    const ev = ctx.ev;
    const trace = ctx.trace || null;
    const rawSummary = String(ctx.rawSummary || '');
    const meta = ctx.meta;
    const durStr = ctx.durStr;
    const hoverActions = ctx.hoverActions;
    const autoExpandThinking = Boolean(ctx.autoExpandThinking);
    const renderCachedProseBlock = ctx.renderCachedProseBlock;
    const split = ctx.split || null;
    const allTools = (trace && Array.isArray(trace.tools)) ? trace.tools : [];
    const turnEvents = Array.isArray(ctx.turnEvents) ? ctx.turnEvents : [];

    const segments = split
      ? split.segments
      : [{
          steps: (trace && Array.isArray(trace.steps)) ? trace.steps : [],
          text: rawSummary,
          baseOffset: 0
        }];
    const steers = split ? split.steers : [];
    const lastIdx = segments.length - 1;
    const evTurnSeq = Number(ev.turn_seq || 0);
    const turnSteerEvs = evTurnSeq > 0
      ? (state.events || []).filter((e) => e && e.kind === 'user_steer' && Number(e.turn_seq) === evTurnSeq)
      : [];
    const segTurnEvents = splitTurnEventsBySteers(turnEvents, segments.length, turnSteerEvs);
    const headHTML = `<div class="meta-line">
        <span class="meta-left"><i class="sdot aqua"></i><span>${esc(meta)}</span></span>
        <span class="meta-right tabular"><span>turn ${ev.turn_seq || 0}${esc(durStr)}</span>${hoverActions}</span>
      </div>`;

    const assignedToolIds = new Set();
    const outParts = [];
    for (let i = 0; i < segments.length; i++) {
      const seg = segments[i];
      const segEvents = segTurnEvents[i] || [];
      const mergedSteps = mergeTurnEventsIntoSteps(
        seg.steps,
        allTools,
        segEvents,
        trace ? trace.startedAtMs : 0,
        { clampBeforeFinalText: true }
      );
      const segBlocks = resolveInterleavedBlocks(mergedSteps, seg.text, seg.baseOffset);
      const segBaseKey = i === 0 ? `ev-${ev.seq}` : `ev-${ev.seq}-seg-${i}`;

      let lastProseIdx = -1;
      for (let b = 0; b < segBlocks.length; b++) {
        const blk = segBlocks[b];
        if (blk && blk.kind === 'prose' && String(blk.text || '').trim() !== '') lastProseIdx = b;
      }
      const preBlocks = lastProseIdx >= 0 ? segBlocks.slice(0, lastProseIdx) : segBlocks;
      const finalProse = lastProseIdx >= 0 ? segBlocks[lastProseIdx] : null;
      const postBlocks = lastProseIdx >= 0 ? segBlocks.slice(lastProseIdx + 1) : [];

      let preLastTraceIdx = -1;
      for (let b = 0; b < preBlocks.length; b++) {
        if (preBlocks[b] && preBlocks[b].kind === 'trace') preLastTraceIdx = b;
      }
      let postLastTraceIdx = -1;
      for (let b = 0; b < postBlocks.length; b++) {
        if (postBlocks[b] && postBlocks[b].kind === 'trace') postLastTraceIdx = b;
      }
      const includeUnassignedPre = (i === lastIdx) && postLastTraceIdx < 0;

      const preTools = [];
      for (let b = 0; b < preBlocks.length; b++) {
        const blk = preBlocks[b];
        if (!blk || blk.kind !== 'trace') continue;
        const include = includeUnassignedPre && b === preLastTraceIdx;
        for (const t of toolsForSegment(blk.steps, allTools, assignedToolIds, include)) preTools.push(t);
      }
      if (preLastTraceIdx < 0 && includeUnassignedPre) {
        for (const t of toolsForSegment([], allTools, assignedToolIds, true)) preTools.push(t);
      }

      const postTools = [];
      for (let b = 0; b < postBlocks.length; b++) {
        const blk = postBlocks[b];
        if (!blk || blk.kind !== 'trace') continue;
        const include = (i === lastIdx) && b === postLastTraceIdx;
        for (const t of toolsForSegment(blk.steps, allTools, assignedToolIds, include)) postTools.push(t);
      }
      if (postLastTraceIdx < 0 && i === lastIdx) {
        for (const t of toolsForSegment([], allTools, assignedToolIds, true)) postTools.push(t);
      }

      const segParts = [];
      const preThinking = (
        !split &&
        postBlocks.length === 0 &&
        i === 0 &&
        trace &&
        trace.thinking &&
        String(trace.thinking.text || '').trim() !== ''
      ) ? trace.thinking : null;
      if (preBlocks.length > 0 || preTools.length > 0 || preThinking) {
        const preHTML = renderCollapsedCompletedTraceHTML({
          blocks: preBlocks,
          thinking: preThinking,
          steps: [],
          tools: preTools,
          durationSec: 0,
          renderProse: (blk, b) => renderCachedProseBlock(`seg:${i}:pre:${b}:${blk.id || ''}`, blk.text)
        }, segBaseKey, { autoExpandThinking });
        if (preHTML) segParts.push(preHTML);
      }
      if (finalProse) {
        const renderedFinal = renderCachedProseBlock(`seg:${i}:final:${finalProse.id || ''}`, finalProse.text);
        segParts.push(`<div class="prose md-body">${renderedFinal}</div>`);
      }
      if (postBlocks.length > 0 || postTools.length > 0) {
        const postHTML = renderCollapsedCompletedTraceHTML({
          blocks: postBlocks,
          thinking: null,
          steps: [],
          tools: postTools,
          durationSec: 0,
          renderProse: (blk, b) => renderCachedProseBlock(`seg:${i}:post:${b}:${blk.id || ''}`, blk.text)
        }, `${segBaseKey}-tail`, { autoExpandThinking });
        if (postHTML) segParts.push(postHTML);
      }

      const segBodyHTML = segParts.join('');
      if (i === 0) {
        outParts.push(`<div class="turn-ai" data-ctx="turn" data-ev-seq="${ev.seq}" data-turn-seq="${ev.turn_seq || 0}">
          ${headHTML}
          ${segBodyHTML}
        </div>`);
      } else if (segBodyHTML) {
        outParts.push(`<div class="turn-ai" data-ctx="turn" data-ev-seq="${ev.seq}" data-turn-seq="${ev.turn_seq || 0}">
          ${segBodyHTML}
        </div>`);
      }
      if (i < steers.length) {
        const st = steers[i];
        const steerEv = turnSteerEvs[i] || null;
        const evSeqAttr = steerEv && steerEv.seq ? ` data-ev-seq="${steerEv.seq}"` : '';
        outParts.push(`<div class="turn-user-wrap"><div class="turn-user" data-ctx="turn"${evSeqAttr} data-turn-seq="${evTurnSeq}">[Steer] ${esc(st.text)}</div></div>`);
      }
    }
    return outParts.join('');
  }

  function renderOptimisticMessageHTML(opt) {
    const cls = `turn-user${opt.status === 'sending' ? ' is-sending' : ''}${opt.status === 'failed' ? ' is-failed' : ''}`;
    let statusRow = '';
    if (opt.status === 'sending') {
      statusRow = `<div class="turn-status-row">${ico('spinner', 14, 'ico-spin')}<span>${esc(tr('chat.sending', 'Sending…', '送信中…'))}</span></div>`;
    } else if (opt.status === 'failed') {
      statusRow = `<div class="turn-status-row err"><span>${esc(tr('chat.send_failed', 'Failed: {detail}', '送信に失敗: {detail}', { detail: opt.error || tr('chat.request_error', 'Request error', 'リクエストエラー') }))}</span>
        <button type="button" class="btn soft-aqua sm" data-action="retry-opt" data-client-id="${esc(opt.clientId)}">${ico('retry', 16)}<span>${esc(tr('chat.retry', 'Retry', '再試行'))}</span></button>
        <button type="button" class="close-btn sm" data-action="dismiss-opt" data-client-id="${esc(opt.clientId)}" aria-label="${esc(tr('chat.dismiss_failed_aria', 'Dismiss failed message', '失敗したメッセージを閉じる'))}">${ico('close-sm', 16)}</button>
      </div>`;
    }
    const prefix = opt.delivery === 'steer' ? '[Steer] ' : (opt.delivery === 'queue' ? '[Queued] ' : '');
    return `<div class="turn-user-wrap">
      <div class="${cls}" data-ctx="turn" data-ev-seq="${esc(opt.clientId)}" data-turn-seq="0">${esc(prefix + opt.text)}</div>
      ${statusRow}
    </div>`;
  }

  function activeLiveTurn() {
    if (state.draft) return null;
    const sid = state.currentSessionId;
    return sid ? (state.liveTurns[sid] || null) : null;
  }

  function isActiveLiveSteerEvent(ev, live) {
    return Boolean(
      live &&
      live.turnSeq > 0 &&
      ev &&
      ev.kind === 'user_steer' &&
      Number(ev.turn_seq) === Number(live.turnSeq)
    );
  }

  function isPostLiveOptimistic(opt, live) {
    return Boolean(live && opt && (opt.delivery === 'steer' || opt.delivery === 'queue'));
  }

  function renderUserEventHTML(ev) {
    const prefix = ev.kind === 'user_steer' ? '[Steer] ' : '';
    return `<div class="turn-user-wrap"><div class="turn-user" data-ctx="turn" data-ev-seq="${ev.seq}" data-turn-seq="${ev.turn_seq || 0}">${esc(prefix + ev.summary_text)}</div></div>`;
  }

  function renderQueuedPromptHTML(pq) {
    return `<div class="turn-user-wrap"><div class="turn-user">[Queued] ${esc(pq.content)}</div></div>`;
  }

  function renderPostLiveItemsHTML(live) {
    if (!live || state.draft) return '';
    const sid = state.currentSessionId;
    let remainingEmbedded = Array.isArray(live.steps)
      ? live.steps.filter((st) => st && st.kind === 'steer').length
      : 0;
    const parts = [];
    for (const ev of state.events || []) {
      if (isActiveLiveSteerEvent(ev, live)) {
        if (remainingEmbedded > 0) {
          remainingEmbedded--;
          continue;
        }
        parts.push(renderUserEventHTML(ev));
      }
    }
    if (state.promptQueue && state.promptQueue.length > 0) {
      for (const pq of state.promptQueue) {
        parts.push(renderQueuedPromptHTML(pq));
      }
    }
    const postOpt = (state.optimisticMessages || []).filter((m) =>
      m.sessionId === sid && isPostLiveOptimistic(m, live)
    );
    for (const opt of postOpt) {
      if (opt.delivery === 'steer' && opt.status !== 'failed' && remainingEmbedded > 0) {
        remainingEmbedded--;
        continue;
      }
      parts.push(renderOptimisticMessageHTML(opt));
    }
    return parts.join('');
  }

  function patchLiveTurnNode() {
    const node = el('live-turn-node');
    if (!node) return;
    const live = activeLiveTurn();
    if (!live) {
      node.hidden = true;
      setHTMLIfChanged(node, '');
      if (node.dataset) delete node.dataset.liveId;
      updateJumpLiveButton();
      return;
    }

    const sess = state.currentSession || {};
    const meta = `${sess.role_id || 'agent'} · ${sess.model_id || activeModelID()}`;
    const isThinking = live.phase === 'thinking';
    const isStreaming = live.phase === 'streaming';
    const hasSteps = Array.isArray(live.steps) && live.steps.length > 0;
    const toolsLen = Array.isArray(live.tools) ? live.tools.length : 0;
    const stepsLen = hasSteps ? live.steps.length : 0;
    const textLen = live.text ? live.text.length : 0;
    const isStarting = live.phase === 'starting' && !hasSteps && !live.thinking.text && !toolsLen && !live.text;
    const rawElapsedSec = Math.max(0.1, (Date.now() - (live.startedAtMs || Date.now())) / 1000);
    const elapsedSec = rawElapsedSec < 1 ? 0.1 : Math.floor(rawElapsedSec);

    let effectiveSteps = hasSteps ? live.steps : [];
    if (!hasSteps && (live.thinking.text || toolsLen > 0)) {
      effectiveSteps = [];
      if (live.thinking.text) {
        effectiveSteps.push(Object.assign({ kind: 'thinking', id: 'th-1' }, live.thinking));
      }
      for (const t of live.tools) {
        effectiveSteps.push({ kind: 'tool', id: t.id });
      }
    }
    const split = splitTurnBySteers(effectiveSteps, live.text || '');
    const segments = split
      ? split.segments
      : [{ steps: effectiveSteps, text: live.text || '', baseOffset: 0 }];
    const lastIdx = segments.length - 1;
    const liveTurnEvents = collectTurnEventAssignments(state.events || [], live).liveEvents;
    const liveTurnEventsSig = `${JSON.stringify(liveTurnEvents.map((e) => [
      Number(e.seq) || 0,
      e.kind || '',
      e.summary_text || '',
      e.payload_json || '',
      Number(e.created_at || 0),
      e.kind === 'flow_progress' ? (isFlowProgressBlockingFailEvent(e) ? 1 : 0) : 0
    ]))}|${sess.attention_state || ''}`;
    const liveTurnSeqForEvents = Number(live.turnSeq || (sess.turn_count || 0));
    const liveSteerEvsForEvents = (split && liveTurnSeqForEvents > 0)
      ? (state.events || []).filter((e) => e && e.kind === 'user_steer' && Number(e.turn_seq) === liveTurnSeqForEvents)
      : [];
    const segLiveTurnEvents = splitTurnEventsBySteers(liveTurnEvents, segments.length, liveSteerEvsForEvents);
    const segBlocksList = segments.map((seg, segIdx) => {
      const segEvents = segLiveTurnEvents[segIdx] || [];
      const mergedSteps = mergeTurnEventsIntoSteps(
        seg.steps,
        live.tools,
        segEvents,
        live.startedAtMs || 0,
        { clampBeforeFinalText: segIdx === lastIdx }
      );
      return resolveInterleavedBlocks(mergedSteps, seg.text, seg.baseOffset);
    });
    const lastSegBlocks = segBlocksList[lastIdx];
    let trailingProseBlock = null;
    if (lastSegBlocks.length > 0 && lastSegBlocks[lastSegBlocks.length - 1].kind === 'prose') {
      trailingProseBlock = lastSegBlocks.pop();
    }

    let nonTrailingStepCount = effectiveSteps.length;
    while (nonTrailingStepCount > 0 && effectiveSteps[nonTrailingStepCount - 1] && effectiveSteps[nonTrailingStepCount - 1].kind === 'text') {
      nonTrailingStepCount--;
    }

    let preTrailingTextLen = segments[lastIdx].baseOffset || 0;
    for (const segBlks of segBlocksList) {
      for (const blk of segBlks) {
        if (blk && blk.kind === 'prose' && typeof blk.endOffset === 'number' && blk.endOffset > preTrailingTextLen) {
          preTrailingTextLen = blk.endOffset;
        }
      }
    }
    const trailingProseText = trailingProseBlock ? trailingProseBlock.text : '';
    const trailingProseKey = trailingProseBlock
      ? `${lastIdx}:${trailingProseBlock.id}:${trailingProseBlock.startOffset}`
      : '';

    const liveSegTraceKeys = [];
    for (let i = 0; i <= lastIdx; i++) {
      liveSegTraceKeys.push((split && i > 0) ? `${live.id}-seg-${i}` : live.id);
    }
    const liveCollapsedKeys = [];
    for (const ok of getCollapsedOutputsSet()) {
      const s = String(ok);
      if (s.startsWith(`${live.id}-`)) liveCollapsedKeys.push(s);
    }
    liveCollapsedKeys.sort();
    const liveCollapsedSig = `${liveSegTraceKeys.map((k) => `${k}:${isLiveTraceCollapsed(live, k) ? '1' : '0'}`).join(';')}|${liveCollapsedKeys.join(',')}`;

    const prevSlots = live._renderedSlots || null;
    const canReuseTrace = Boolean(
      prevSlots &&
      typeof live.traceVer === 'number' &&
      live._renderedTraceVer === live.traceVer &&
      live._renderedThinkingActive === isThinking &&
      live._renderedToolsLen === toolsLen &&
      live._renderedNonTrailingStepCount === nonTrailingStepCount &&
      live._renderedPreTrailingTextLen === preTrailingTextLen &&
      live._renderedLiveCollapsedSig === liveCollapsedSig &&
      live._renderedTurnEventsSig === liveTurnEventsSig
    );
    const canReuseProse = Boolean(
      prevSlots &&
      typeof live.proseVer === 'number' &&
      live._renderedProseVer === live.proseVer &&
      live._renderedStreaming === isStreaming &&
      live._renderedTextLen === textLen &&
      live._renderedTrailingProseKey === trailingProseKey &&
      live._renderedTrailingProseLen === trailingProseText.length
    );

    let activeThinkingStepId = '';
    if (isThinking) {
      for (let i = effectiveSteps.length - 1; i >= 0; i--) {
        if (effectiveSteps[i] && effectiveSteps[i].kind === 'steer') {
          break;
        }
        if (effectiveSteps[i] && effectiveSteps[i].kind === 'thinking') {
          activeThinkingStepId = effectiveSteps[i].id || '';
          break;
        }
      }
    }

    const metaHTML = `<span class="meta-left"><i class="sdot purple pulse"></i><span>${esc(meta)}</span></span>
      <span class="meta-right tabular"><span>turn ${live.turnSeq || (sess.turn_count || 1)} · ${esc(formatDurationSec(elapsedSec))}</span></span>`;
    const startingHTML = isStarting
      ? `<div class="live-starting-row">${ico('spinner', 14, 'ico-spin')}<span>${esc(tr('chat.starting_turn', 'Starting turn…', 'ターンを開始中…'))}</span></div>`
      : '';

    let traceHTML = '';
    if (canReuseTrace) {
      traceHTML = prevSlots.trace;
    } else {
      const assignedToolIds = new Set();
      const traceParts = [];
      const liveTurnSeq = Number(live.turnSeq || (sess.turn_count || 0));
      const liveSteerEvs = (split && liveTurnSeq > 0)
        ? (state.events || []).filter((e) => e && e.kind === 'user_steer' && Number(e.turn_seq) === liveTurnSeq)
        : [];
      for (let i = 0; i <= lastIdx; i++) {
        const segBlks = segBlocksList[i];
        const segTraceKey = (split && i > 0) ? `${live.id}-seg-${i}` : live.id;
        const segGroupBase = segTraceKey;
        let segLastTraceIdx = -1;
        for (let k = 0; k < segBlks.length; k++) {
          if (segBlks[k] && segBlks[k].kind === 'trace') segLastTraceIdx = k;
        }
        const segBlockTools = new Map();
        const segTools = [];
        for (let b = 0; b < segBlks.length; b++) {
          const blk = segBlks[b];
          if (!blk || blk.kind !== 'trace') continue;
          const includeUnassigned = (i === lastIdx && b === segLastTraceIdx);
          const blkTools = toolsForSegment(blk.steps, live.tools, assignedToolIds, includeUnassigned);
          segBlockTools.set(b, blkTools);
          for (const t of blkTools) segTools.push(t);
        }
        if (i === lastIdx && segLastTraceIdx < 0) {
          const unassignedTools = toolsForSegment([], live.tools, assignedToolIds, true);
          if (unassignedTools.length > 0) {
            segBlockTools.set(-1, unassignedTools);
            for (const t of unassignedTools) segTools.push(t);
          }
        }
        const hasSegContent = segBlks.some((blk) => {
          if (!blk) return false;
          if (blk.kind === 'trace') return Array.isArray(blk.steps) && blk.steps.length > 0;
          return blk.kind === 'prose' && String(blk.text || '').trim() !== '';
        });
        if (hasSegContent || segTools.length > 0) {
          const open = !isLiveTraceCollapsed(live, segTraceKey);
          const isSegActive = (i === lastIdx) && (isThinking || segTools.some((t) => t && t.status === 'in_progress'));
          const summary = buildTraceSummary(segBlks, segTools, {
            isLive: true,
            isThinking: (i === lastIdx && isThinking),
            thinking: (!split && i === 0) ? live.thinking : null
          });
          let innerHTML = '';
          if (open) {
            const innerParts = [];
            for (let b = 0; b < segBlks.length; b++) {
              const blk = segBlks[b];
              if (!blk) continue;
              if (blk.kind === 'trace') {
                const blkTools = segBlockTools.get(b) || [];
                const blkGroupPrefix = b === 0 ? segGroupBase : `${segGroupBase}-blk-${b}`;
                const blkHTML = renderInterleavedTraceHTML(blk.steps, blkTools, live.id, {
                  isLive: true,
                  activeThinkingStepId,
                  groupPrefix: blkGroupPrefix
                });
                if (blkHTML) innerParts.push(blkHTML);
              } else if (blk.kind === 'prose' && String(blk.text || '').trim() !== '') {
                const outputKey = `${segTraceKey}-out-${blk.id || b}`;
                innerParts.push(renderTraceOutputBlockHTML(blk.text, outputKey, { isLive: true }));
              }
            }
            if (i === lastIdx && segLastTraceIdx < 0) {
              const unassignedTools = segBlockTools.get(-1) || [];
              if (unassignedTools.length > 0) {
                const leftoverHTML = renderInterleavedTraceHTML([], unassignedTools, live.id, {
                  isLive: true,
                  activeThinkingStepId,
                  groupPrefix: `${segGroupBase}-unassigned`
                });
                if (leftoverHTML) innerParts.push(leftoverHTML);
              }
            }
            innerHTML = innerParts.length ? `<div class="trace-steps-stack">${innerParts.join('')}</div>` : '';
          }
          traceParts.push(`<div class="trace-summary-block is-live${open ? ' is-open' : ''}${isSegActive ? ' is-active' : ''}" data-live-trace-key="${esc(segTraceKey)}">
            <button type="button" class="trace-summary-btn is-live${isSegActive ? ' is-active' : ''}" data-action="toggle-live-trace" data-live-trace-key="${esc(segTraceKey)}" aria-expanded="${open ? 'true' : 'false'}">
              <span class="trace-summary-left">${isSegActive ? '<i class="sdot purple pulse" aria-hidden="true"></i>' : ico('sparkles', 16)}<span class="trace-summary-label">${summary.labelHTML}</span>${!open && summary.preview ? `<span class="trace-live-preview">${esc(summary.preview)}</span>` : ''}</span>
              <span class="trace-summary-right"><span class="trace-toggle-hint">${esc(open ? tr('chat.trace_hide', 'Collapse') : tr('chat.trace_show', 'Expand'))}</span>${ico(open ? 'chevron-down' : 'chevron-right', 14)}</span>
            </button>${open ? `<div class="trace-summary-body">${innerHTML}</div>` : ''}
          </div>`);
        }
        if (split && i < split.steers.length) {
          const st = split.steers[i];
          const steerEv = liveSteerEvs[i] || null;
          const evSeqAttr = steerEv && steerEv.seq ? ` data-ev-seq="${steerEv.seq}"` : '';
          traceParts.push(`<div class="turn-user-wrap"><div class="turn-user" data-ctx="turn"${evSeqAttr} data-turn-seq="${liveTurnSeq}">[Steer] ${esc(st.text)}</div></div>`);
        }
      }
      traceHTML = traceParts.join('');
    }

    const proseStreamKey = trailingProseBlock
      ? (split
          ? `prose:${live.id}:seg-${lastIdx}:${trailingProseBlock.id}`
          : (trailingProseBlock.startOffset > 0 ? `prose:${live.id}:${trailingProseBlock.id}` : `prose:${live.id}`))
      : `prose:${live.id}`;
    const proseHTML = canReuseProse
      ? prevSlots.prose
      : (trailingProseBlock
          ? `<div class="prose md-body">${AceLab.renderMarkdown(trailingProseBlock.text, { isStreaming, streamKey: proseStreamKey })}</div>`
          : '');
    const postLiveHTML = renderPostLiveItemsHTML(live);

    node.hidden = false;
    const hasQuery = typeof node.querySelector === 'function';
    const metaSlot = hasQuery ? node.querySelector('[data-live-slot="meta"]') : null;
    const startSlot = hasQuery ? node.querySelector('[data-live-slot="starting"]') : null;
    const traceSlot = hasQuery ? node.querySelector('[data-live-slot="trace"]') : null;
    const proseSlot = hasQuery ? node.querySelector('[data-live-slot="prose"]') : null;
    const postSlot = hasQuery ? node.querySelector('[data-live-slot="post"]') : null;

    let contentMutated = false;
    if (!metaSlot || !traceSlot || !proseSlot || (node.dataset && node.dataset.liveId !== live.id)) {
      const mountHTML = `<div class="turn-ai is-live">
        <div class="meta-line" data-live-slot="meta">${metaHTML}</div>
        <div class="live-slot" data-live-slot="starting">${startingHTML}</div>
        <div class="live-slot" data-live-slot="trace">${traceHTML}</div>
        <div class="live-slot" data-live-slot="prose">${proseHTML}</div>
      </div><div class="live-slot live-post-slot" data-live-slot="post">${postLiveHTML}</div>`;
      contentMutated = !prevSlots ||
        prevSlots.starting !== startingHTML ||
        prevSlots.trace !== traceHTML ||
        prevSlots.prose !== proseHTML ||
        prevSlots.post !== postLiveHTML;
      setHTMLIfChanged(node, mountHTML);
      if (node.dataset) node.dataset.liveId = live.id;
      live._renderedSlots = {
        meta: metaHTML,
        starting: startingHTML,
        trace: traceHTML,
        prose: proseHTML,
        post: postLiveHTML
      };
    } else {
      const prev = prevSlots || {};
      const patchSlot = (slotEl, key, html) => {
        if (!slotEl) return false;
        if (prev[key] !== html) {
          slotEl.innerHTML = html;
          prev[key] = html;
          return true;
        }
        return false;
      };
      patchSlot(metaSlot, 'meta', metaHTML);
      if (patchSlot(startSlot, 'starting', startingHTML)) contentMutated = true;
      if (patchSlot(traceSlot, 'trace', traceHTML)) contentMutated = true;
      if (patchSlot(proseSlot, 'prose', proseHTML)) contentMutated = true;
      if (patchSlot(postSlot, 'post', postLiveHTML)) contentMutated = true;
      live._renderedSlots = prev;
    }

    live._renderedTraceVer = live.traceVer;
    live._renderedThinkingActive = isThinking;
    live._renderedToolsLen = toolsLen;
    live._renderedNonTrailingStepCount = nonTrailingStepCount;
    live._renderedPreTrailingTextLen = preTrailingTextLen;
    live._renderedLiveCollapsedSig = liveCollapsedSig;
    live._renderedTurnEventsSig = liveTurnEventsSig;
    live._renderedProseVer = live.proseVer;
    live._renderedStreaming = isStreaming;
    live._renderedTextLen = textLen;
    live._renderedTrailingProseKey = trailingProseKey;
    live._renderedTrailingProseLen = trailingProseText.length;

    if (contentMutated && state.pinnedToBottom) {
      const sc = el('chat-scroll');
      scrollChatToBottom(sc);
    }
    updateJumpLiveButton();
  }

  function updateJumpLiveButton() {
    const btn = el('jump-live-btn');
    if (!btn) return;
    const sid = state.currentSessionId;
    const hasLive = Boolean(sid && state.liveTurns[sid]) || isSessionBusy(activeSessionObj());
    btn.hidden = state.pinnedToBottom || !hasLive;
  }

  function updateScrollPinState() {
    const sc = el('chat-scroll');
    if (!sc) return;
    const clientH = sc.clientHeight || 0;
    const nearBottom = clientH === 0 || (sc.scrollHeight - sc.scrollTop - clientH < 48);
    state.pinnedToBottom = nearBottom;
    updateJumpLiveButton();
  }

  function buildDraftComposerBarHTML() {
    if (!state.draft) return '';
    const proj = activeHeaderProject();
    const isSaved = Boolean(findNewDraft(state.draft.id));
    const statusText = isSaved
      ? tr('chat.draft_saved', 'Auto-saved to Drafts', '下書きに自動保存しました')
      : tr('chat.new_draft', 'New draft', '新しい下書き');
    const showDiscard = isSaved || (typeof AceLab.hasDraftPersistableContent === 'function' ? AceLab.hasDraftPersistableContent(state.draft) : hasDraftContent(state.draft));
    return `<span class="draft-composer-status" id="draft-composer-status">${esc(statusText)}</span>
      <div class="btn-row">
        <button type="button" class="btn ghost sm" data-action="save-draft">${esc(tr('chat.save_draft', 'Save Draft', '下書きを保存'))}</button>
        <button type="button" class="btn ghost sm" data-action="start-draft" data-project-id="${esc(proj.primary_project_id || '')}">+ New Blank</button>
        ${showDiscard ? `<button type="button" class="btn soft-red sm" data-action="discard-draft" data-draft-id="${esc(state.draft.id)}">${esc(tr('chat.discard', 'Discard', '破棄'))}</button>` : ''}
      </div>`;
  }

  function updateDraftStatusUI() {
    if (!state.draft || state.currentSessionId) return;
    renderHeader();
    const bar = el('draft-composer-bar');
    if (bar) {
      setHTMLIfChanged(bar, buildDraftComposerBarHTML());
    }
  }

  function renderTimeline() {
    const host = el('timeline-host');
    if (!host) return;
    const activeOpt = (state.optimisticMessages || []).filter((m) =>
      state.draft
        ? (m.sessionId === '__draft__' && (!m.draftId || m.draftId === state.draft.id))
        : m.sessionId === state.currentSessionId
    );

    if (state.draft && activeOpt.length === 0) {
      const proj = activeHeaderProject();
      const note = proj.primary_project_id
        ? tr('chat.draft_scoped_project', 'Draft scoped to {project}. Sending the first message creates the session and allocates its workspace.', '{project} の下書き。最初のメッセージを送るとセッションとワークスペースが作成されます。', { project: proj.display_name })
        : tr('chat.draft_projectless', 'Draft projectless [GN] General chat. Sending the first message creates an isolated scratch workspace; promote it to any project later.', 'プロジェクト未割当 [GN] の下書き。最初のメッセージを送ると独立したスクラッチワークスペースが作成され、後から任意のプロジェクトへ昇格できます。');
      setHTMLIfChanged(host, `<div class="draft-empty">
        <div class="draft-empty-title">${monogramHTML(proj.monogram, proj.accent_token)}<span>${esc(tr('chat.draft_lazy_badge', '{project} (Lazy draft)', '{project}（遅延下書き）', { project: proj.display_name }))}</span></div>
        <div class="draft-empty-sub">${esc(note)}</div>
        <div class="draft-composer-bar" id="draft-composer-bar">${buildDraftComposerBarHTML()}</div>
      </div>`);
      patchLiveTurnNode();
      return;
    }
    if (!state.currentSession && activeOpt.length === 0) {
      setHTMLIfChanged(host, `<div class="draft-empty">
        <div class="draft-empty-title">${esc(tr('chat.no_session_title', 'No session selected', 'セッションが未選択です'))}</div>
        <div class="draft-empty-sub">${esc(tr('chat.no_session_sub', 'Pick a session from the sidebar or click + New to start a General or project-scoped chat.', 'サイドバーからセッションを選ぶか、+ New で一般またはプロジェクトのチャットを開始します。'))}</div>
      </div>`);
      patchLiveTurnNode();
      return;
    }

    const live = activeLiveTurn();
    const parts = [];
    if (state.eventsHasMore && !state.draft) {
      const olderLabel = state.loadingOlderEvents
        ? `${ico('spinner', 16, 'ico-spin')}<span>${esc(tr('chat.loading_earlier', 'Loading earlier messages…', '以前のメッセージを読み込み中…'))}</span>`
        : `<span>${esc(tr('chat.load_earlier', 'Load earlier messages', '以前のメッセージを読み込む'))}</span>`;
      parts.push(`<div class="load-older-wrap"><button type="button" class="btn ghost sm" data-action="load-older-events"${state.loadingOlderEvents ? ' disabled' : ''}>${olderLabel}</button></div>`);
    }
    const parsedTraceBySeq = new Map();
    const embeddedSteerBudgetByTurn = new Map();
    const recentAssistantSeqs = new Set();
    const assistantEvsForThinking = currentThinkingDisplay() === 'always_expanded'
      ? (state.events || []).filter((e) => e && e.kind === 'assistant_message')
      : [];
    if (assistantEvsForThinking.length > 0) {
      const startIdx = Math.max(0, assistantEvsForThinking.length - ALWAYS_EXPANDED_RECENT_TURNS);
      for (let i = startIdx; i < assistantEvsForThinking.length; i++) {
        recentAssistantSeqs.add(assistantEvsForThinking[i].seq);
      }
    }
    for (const ev of state.events) {
      if (ev && ev.kind === 'assistant_message') {
        const rawPayload = ev.payload_json || '';
        if (ev._tracePayload !== rawPayload) {
          ev._tracePayload = rawPayload;
          ev._trace = parseTurnTrace(rawPayload);
        }
        const trace = ev._trace;
        parsedTraceBySeq.set(ev.seq, trace);
        if (trace && Array.isArray(trace.steps)) {
          const steerCount = trace.steps.filter((st) => st && st.kind === 'steer').length;
          const tSeq = Number(ev.turn_seq || 0);
          if (steerCount > 0 && tSeq > 0) {
            embeddedSteerBudgetByTurn.set(tSeq, (embeddedSteerBudgetByTurn.get(tSeq) || 0) + steerCount);
          }
        }
      }
    }

    const eventAssignments = collectTurnEventAssignments(state.events || [], live);
    const turnEventsByAssistantSeq = eventAssignments.byAssistantSeq;
    const foldedEventSeqs = eventAssignments.foldedSeqs;

    for (const ev of state.events) {
      if (isSuppressedTimelineEvent(ev)) {
        continue;
      }
      if (foldedEventSeqs.has(Number(ev.seq) || 0)) {
        continue;
      }
      if (isActiveLiveSteerEvent(ev, live)) {
        continue;
      }
      if (ev.kind === 'user_steer') {
        const tSeq = Number(ev.turn_seq || 0);
        const budget = tSeq > 0 ? (embeddedSteerBudgetByTurn.get(tSeq) || 0) : 0;
        if (budget > 0) {
          embeddedSteerBudgetByTurn.set(tSeq, budget - 1);
          continue;
        }
        parts.push(renderUserEventHTML(ev));
      } else if (ev.kind === 'user_message') {
        parts.push(renderUserEventHTML(ev));
      } else if (ev.kind === 'assistant_message') {
        const sess = state.currentSession || {};
        const meta = `${sess.role_id || 'agent'} · ${sess.model_id || ''}`;
        const rawPayload = ev.payload_json || '';
        if (ev._tracePayload !== rawPayload) {
          ev._tracePayload = rawPayload;
          ev._trace = parsedTraceBySeq.has(ev.seq) ? parsedTraceBySeq.get(ev.seq) : parseTurnTrace(rawPayload);
        }
        const trace = ev._trace;
        const autoExpandThinking = recentAssistantSeqs.has(ev.seq);
        const durStr = trace && trace.durationSec > 0 ? ` · ${formatDurationSec(trace.durationSec)}` : '';
        const hoverActions = `<span class="turn-hover-actions">
          <button type="button" class="icon-btn" data-action="copy-turn-md" data-ev-seq="${ev.seq}" title="${esc(tr('chat.copy_markdown', 'Copy Markdown', 'Markdown をコピー'))}" aria-label="${esc(tr('chat.copy_markdown', 'Copy Markdown', 'Markdown をコピー'))}">${ico('copy', 18)}</button>
          <button type="button" class="icon-btn" data-action="open-turn-menu" data-ev-seq="${ev.seq}" data-turn-seq="${ev.turn_seq || 0}" title="${esc(tr('chat.more_turn_actions', 'More turn actions', 'その他の操作'))}" aria-label="${esc(tr('chat.more_turn_actions', 'More turn actions', 'その他の操作'))}">${ico('more', 18)}</button>
        </span>`;
        const rawSummary = ev.summary_text || '';
        if (
          ev._proseCacheSummary !== rawSummary ||
          ev._proseCachePayload !== rawPayload ||
          !(ev._proseBlockCache instanceof Map)
        ) {
          ev._proseCacheSummary = rawSummary;
          ev._proseCachePayload = rawPayload;
          ev._proseBlockCache = new Map();
        }
        const renderCachedProseBlock = (cacheKey, text) => {
          if (ev._proseBlockCache.has(cacheKey)) {
            return ev._proseBlockCache.get(cacheKey);
          }
          const html = typeof AceLab.renderMarkdown === 'function'
            ? AceLab.renderMarkdown(text)
            : esc(text);
          ev._proseBlockCache.set(cacheKey, html);
          return html;
        };
        const split = trace ? splitTurnBySteers(trace.steps, rawSummary) : null;
        parts.push(renderCompletedAssistantHTML({
          ev,
          trace,
          rawSummary,
          meta,
          durStr,
          hoverActions,
          autoExpandThinking,
          renderCachedProseBlock,
          split,
          turnEvents: turnEventsByAssistantSeq.get(Number(ev.seq) || 0) || []
        }));
      } else if (ev.kind === 'flow_progress') {
        parts.push(renderFlowProgressChipHTML(ev));
      } else if (ev.kind === 'error') {
        parts.push(`<div class="event-error">${esc(ev.summary_text)}</div>`);
      } else if (ev.kind === 'probe_result') {
        const ok = String(ev.summary_text || '').toLowerCase().includes('passed');
        parts.push(`<div class="${ok ? 'event-probe-ok' : 'event-error'}">${esc(ev.summary_text)}</div>`);
      } else if (ev.kind === 'handoff_reply') {
        parts.push(`<div class="turn-user-wrap"><div class="turn-user">${esc(ev.summary_text)}</div></div>`);
      } else {
        parts.push(`<div class="event-delta">${esc(ev.summary_text)}</div>`);
      }
    }

    if (!live && state.promptQueue && state.promptQueue.length > 0) {
      for (const pq of state.promptQueue) {
        parts.push(renderQueuedPromptHTML(pq));
      }
    }


    for (const opt of activeOpt) {
      if (isPostLiveOptimistic(opt, live)) continue;
      parts.push(renderOptimisticMessageHTML(opt));
    }

    setHTMLIfChanged(host, parts.join(''));
    renderQueuedStrip();
    patchLiveTurnNode();
  }

  function stopWaitingTimer() {
    if (state.waitingTimer) {
      clearInterval(state.waitingTimer);
      state.waitingTimer = null;
    }
  }

  function renderWaitingBanner() {
    const banner = el('waiting-banner');
    if (!banner) return;
    const sess = activeSessionObj();
    if (!sess || sess.attention_state !== 'waiting_exec') {
      banner.hidden = true;
      banner.innerHTML = '';
      stopWaitingTimer();
      return;
    }
    if (!state.waitingSinceMs) {
      state.waitingSinceMs = (sess.updated_at ? sess.updated_at * 1000 : Date.now());
    }
    const draw = () => {
      const elapsed = formatElapsed(Date.now() - state.waitingSinceMs);
      banner.innerHTML = `<i class="sdot orange pulse"></i><span><strong>exec</strong> running (${elapsed} elapsed · 0 ACP held)</span>`;
    };
    banner.hidden = false;
    draw();
    if (!state.waitingTimer) {
      state.waitingTimer = setInterval(draw, 1000);
    }
  }

  function renderQueuedStrip() {
    const strip = el('queued-strip');
    if (!strip) return;
    const items = (!state.draft && Array.isArray(state.promptQueue)) ? state.promptQueue : [];
    if (!items.length) {
      strip.hidden = true;
      setHTMLIfChanged(strip, '');
      return;
    }
    strip.hidden = false;
    setHTMLIfChanged(strip, items.map((pq, idx) =>
      `<div class="queued-item" data-qid="${esc(pq.id || '')}">
        <span class="queued-badge">${esc(tr('chat.queued_badge', 'QUEUED', '待機中'))}</span>
        <span class="queued-text" title="${esc(pq.content)}">${esc(pq.content)}</span>
        <button type="button" class="close-btn sm" data-action="cancel-queued" data-sid="${esc(state.currentSessionId || '')}" data-qid="${esc(pq.id || '')}" data-idx="${idx}" aria-label="${esc(tr('chat.cancel_queued', 'Cancel queued prompt', '待機中のプロンプトを取り消す'))}" title="${esc(tr('chat.cancel_queued', 'Cancel queued prompt', '待機中のプロンプトを取り消す'))}">${ico('close-sm', 16)}</button>
      </div>`
    ).join(''));
  }

  /**
   * Render the compact Review Pin Tray directly above the composer whenever >= 1 pin is queued.
   * All untrusted fields (paths, snippets, selectors, issues, comments, errors) are HTML-escaped via esc().
   * @returns {void}
   */
  function renderReviewPinTray() {
    const tray = el('review-pin-tray');
    if (!tray) return;
    const pins = Array.isArray(state.reviewPins) ? state.reviewPins : [];
    if (pins.length === 0) {
      tray.hidden = true;
      setHTMLIfChanged(tray, '');
      return;
    }
    tray.hidden = false;
    const sending = Boolean(state.reviewPinSending);
    const disAttr = sending ? ' disabled' : '';
    const titleText = tr('review_pins.tray_title', 'Review Pins ({count})', 'レビューピン ({count})', { count: pins.length });
    const sendText = sending
      ? tr('review_pins.sending', 'Sending…', '送信中…')
      : tr('review_pins.send_batch_steer', 'Send Batch Steer', 'まとめて介入送信');
    const clearText = tr('review_pins.clear_all', 'Clear all', 'すべて削除');
    const removeAria = tr('review_pins.remove_pin', 'Remove pin', 'ピンを削除');
    const errHTML = state.reviewPinError
      ? `<div class="review-pin-tray-error" role="alert">${esc(state.reviewPinError)}</div>`
      : '';
    const itemsHTML = pins.map((pin) => {
      if (!pin) return '';
      if (pin.kind === 'diff_line') {
        const range = pin.lineStart === pin.lineEnd
          ? `L${pin.lineStart}`
          : `L${pin.lineStart}-L${pin.lineEnd}`;
        const targetText = `${pin.path || ''}:${range}`;
        const firstLine = String(pin.lineText || '').replace(/\r\n/g, '\n').split('\n')[0] || '';
        const snippetPreview = firstLine.trim().slice(0, 120);
        return `<div class="review-pin-item" data-pin-id="${esc(pin.id)}">
          <div class="review-pin-main">
            <div class="review-pin-meta">
              <span class="review-pin-kind diff">${esc(tr('review_pins.kind_diff', 'Diff', '差分'))}</span>
              <code class="review-pin-target">${esc(targetText)}</code>
            </div>
            ${snippetPreview ? `<div class="review-pin-snippet">${esc(snippetPreview)}</div>` : ''}
            <div class="review-pin-comment">${esc(pin.comment)}</div>
          </div>
          <button type="button" class="close-btn sm" data-action="review-pin-remove" data-pin-id="${esc(pin.id)}" aria-label="${esc(removeAria)}"${disAttr}>${ico('close-sm', 14)}</button>
        </div>`;
      }
      const metaParts = [pin.viewport, pin.selector, pin.violationRule, pin.artifactId].filter(Boolean);
      const targetText = metaParts.join(' · ') || 'visual';
      const issuePreview = String(pin.issue || '').trim().slice(0, 140);
      return `<div class="review-pin-item" data-pin-id="${esc(pin.id)}">
        <div class="review-pin-main">
          <div class="review-pin-meta">
            <span class="review-pin-kind visual">${esc(tr('review_pins.kind_visual', 'Visual', '視覚'))}</span>
            <code class="review-pin-target">${esc(targetText)}</code>
          </div>
          ${issuePreview ? `<div class="review-pin-snippet">${esc(issuePreview)}</div>` : ''}
          <div class="review-pin-comment">${esc(pin.comment)}</div>
        </div>
        <button type="button" class="close-btn sm" data-action="review-pin-remove" data-pin-id="${esc(pin.id)}" aria-label="${esc(removeAria)}"${disAttr}>${ico('close-sm', 14)}</button>
      </div>`;
    }).join('');

    setHTMLIfChanged(tray, `<div class="review-pin-tray-head">
      <span class="review-pin-tray-title">${ico('pin-filled', 14)}<span>${esc(titleText)}</span></span>
      <div class="btn-row">
        <button type="button" class="btn ghost sm" data-action="review-pins-clear"${disAttr}>${esc(clearText)}</button>
        <button type="button" class="btn soft-aqua sm" data-action="review-pins-send"${disAttr}>${ico('zap', 14)}<span>${esc(sendText)}</span></button>
      </div>
    </div>
    ${errHTML}
    <div class="review-pin-list">${itemsHTML}</div>`);
  }

  /**
   * Render attachment chips inside the composer strip.
   * @returns {void}
   */
  function renderAttachmentStrip() {
    const strip = el('attachment-strip');
    if (!strip) return;
    if (!state.attachments.length) {
      strip.hidden = true;
      setHTMLIfChanged(strip, '');
      return;
    }
    strip.hidden = false;
    setHTMLIfChanged(strip, state.attachments.map((att, idx) =>
      `<span class="att-chip"><span>${esc(att.label || shortHash(att.sha256))}</span><button type="button" class="close-btn sm" data-action="rm-att" data-idx="${idx}" aria-label="${esc(tr('chat.remove_attachment', 'Remove attachment', '添付を削除'))}">${ico('close-sm', 14)}</button></span>`
    ).join(''));
  }

  function renderComposerActions() {
    const inp = el('chat-in');
    if (inp) {
      const sendKey = state.settings && state.settings.send_key;
      const phKey = sendKey === 'ctrl_enter' ? 'chat.input_placeholder_ctrl' : 'chat.input_placeholder';
      const nextPh = typeof AceLab.t === 'function'
        ? AceLab.t(phKey)
        : (sendKey === 'ctrl_enter' ? 'Type a message (Ctrl+Enter to send)…' : 'Type a message or paste an image…');
      if (inp.placeholder !== nextPh) {
        inp.placeholder = nextPh;
        if (typeof inp.setAttribute === 'function') {
          inp.setAttribute('placeholder', nextPh);
        }
      }
    }
    const hasText = Boolean(inp && inp.value.trim().length > 0);
    const deskBtns = el('state-action-btns');
    const phoneBtns = el('phone-state-btns');
    const strip = el('phone-meta-strip');
    const pmChip = el('phone-meta-chip');
    const unattPill = el('unatt-pill');
    const modelBtn = el('model-btn');
    const modelBtnLabel = el('model-btn-label');
    const effortBtn = el('effort-btn');
    const effortBtnLabel = el('effort-btn-label');
    const modeToggle = el('mode-toggle');
    const askBtn = el('mode-ask');
    const actBtn = el('mode-act');

    const mode = activeMode();
    const unatt = activeUnattended();
    const modelId = activeModelID();
    const engineId = activeEngineID();
    const modelChoice = findModelChoice(modelId, engineId);
    const modelLabel = (modelChoice && modelChoice.display_name) || modelId;
    const efforts = (modelChoice && Array.isArray(modelChoice.efforts)) ? modelChoice.efforts : [];
    const curEffort = activeEffort();

    const defaultModel = state.defaultRoleModel ? state.defaultRoleModel.model_id : modelId;
    const defaultChoice = findModelChoice(defaultModel, state.defaultRoleModel ? state.defaultRoleModel.engine_id : engineId);
    const defaultEffort = resolveEffortForModel(defaultChoice, state.defaultRoleModel ? state.defaultRoleModel.effort : '');
    const isEffortNonDefault = Boolean(efforts.length > 0 && curEffort && defaultEffort && curEffort !== defaultEffort);
    const isNonDefault = mode !== 'act' || modelId !== defaultModel || unatt || isEffortNonDefault;
    const sess = activeSessionObj();
    const proj = activeHeaderProject();
    const draftCreating = typeof AceLab.isDraftCreating === 'function'
      ? AceLab.isDraftCreating(state.draft)
      : Boolean(state.draft && state.draft.id && state.draftCreatePromises && state.draftCreatePromises[state.draft.id]);
    const running = isSessionBusy(sess) || draftCreating;
    const canSteer = engineSupportsSteer(engineId);

    if (askBtn) askBtn.className = 'mode-btn' + (mode === 'ask_plan' ? ' active-ask' : '');
    if (actBtn) actBtn.className = 'mode-btn' + (mode === 'act' ? ' active-act' : '');
    if (modeToggle && typeof modeToggle.setAttribute === 'function') {
      modeToggle.setAttribute('aria-checked', mode === 'act' ? 'true' : 'false');
      modeToggle.setAttribute('aria-label', tr('chat.mode_toggle_aria', 'Toggle execution mode (Ask or Act)'));
    }
    if (modelBtn) {
      setHTMLIfChanged(modelBtn, `<span id="model-btn-label">${esc(modelLabel)}</span>${ico('chevron-down', 14)}`);
    }
    if (modelBtnLabel && modelBtnLabel.textContent !== modelLabel) {
      modelBtnLabel.textContent = modelLabel;
    }
    if (effortBtn) {
      if (efforts.length > 0) {
        const effLabel = formatEffortLabel(curEffort || efforts[0]);
        effortBtn.hidden = false;
        effortBtn.disabled = running;
        if (effortBtnLabel && effortBtnLabel.textContent !== effLabel) {
          effortBtnLabel.textContent = effLabel;
        }
      } else {
        effortBtn.hidden = true;
      }
    }
    if (unattPill) {
      unattPill.hidden = !unatt;
      setHTMLIfChanged(unattPill, `${ico('moon', 16)}<span>${esc(tr('chat.unattended_pill', 'Auto', '自動'))}</span><span class="close-btn sm" aria-hidden="true">${ico('close-sm', 14)}</span>`);
    }

    if (strip && pmChip) {
      strip.classList.toggle('show', isNonDefault);
      const dotTone = mode === 'ask_plan' ? 'blue' : (unatt ? 'purple' : 'aqua');
      const modeText = mode === 'ask_plan' ? tr('chat.mode_ask', 'Ask', '相談') : tr('chat.mode_act', 'Act', '実行');
      const unattText = unatt ? tr('chat.unattended_suffix', ' · Auto', ' · 自動') : '';
      const effortText = (efforts.length > 0 && curEffort && (isEffortNonDefault || isNonDefault))
        ? ` · ${formatEffortLabel(curEffort)}`
        : '';
      setHTMLIfChanged(pmChip, `<i class="sdot ${dotTone}"></i><span>${esc(modeText + unattText + ' · ' + modelLabel + effortText)}</span>${ico('chevron-down', 14)}`);
    }

    if (!running && state.popover && state.popover.kind === 'split-send' && typeof AceLab.closePopover === 'function') {
      AceLab.closePopover(false);
    }

    if (!deskBtns || !phoneBtns) return;

    if (!running) {
      const sendLabel = tr('chat.send', 'Send');
      setHTMLIfChanged(deskBtns, `<button type="button" class="btn primary sm" data-action="send-msg" data-delivery="send">${ico('send', 14)}<span>${esc(sendLabel)}</span></button>`);
      setHTMLIfChanged(phoneBtns, `<button type="button" class="phone-icon-btn primary" data-action="send-msg" data-delivery="send" aria-label="${esc(sendLabel)}">${ico('send', 16)}</button>`);
      return;
    }

    const stopping = Boolean(
      (sess && state.stoppingSessions && state.stoppingSessions.has(sess.id)) ||
      (state.draft && state.draft.id && state.cancelledDraftIds && state.cancelledDraftIds.has(state.draft.id))
    );
    const stopLabel = stopping ? tr('chat.stopping', 'Stopping…', '停止中…') : tr('chat.stop', 'Stop', '停止');
    const stopDis = stopping ? ' disabled' : '';
    const stopIcoDesk = stopping ? ico('spinner', 14, 'ico-spin') : ico('stop', 16);
    const stopIcoPhone = stopping ? ico('spinner', 14, 'ico-spin') : ico('stop', 14);
    const stopAria = stopping ? tr('chat.stopping', 'Stopping…', '停止中…') : tr('chat.stop', 'Stop', '停止');
    if (!hasText) {
      setHTMLIfChanged(deskBtns, `<button type="button" class="btn soft-red sm" data-action="stop-session"${stopDis}>${stopIcoDesk}<span>${esc(stopLabel)}</span></button>`);
      setHTMLIfChanged(phoneBtns, `<button type="button" class="phone-icon-btn soft-red" data-action="stop-session"${stopDis} aria-label="${esc(stopAria)}">${stopIcoPhone}</button>`);
      return;
    }

    if (canSteer) {
      setHTMLIfChanged(deskBtns, `
        <div class="split-wrap">
          <button type="button" class="btn soft-aqua sm" data-action="send-msg" data-delivery="steer">${ico('zap', 16)}<span>${esc(tr('chat.steer', 'Steer', '介入'))}</span></button>
          <button type="button" class="btn soft-aqua sm" id="split-more-btn" data-action="open-split-menu" aria-label="${esc(tr('chat.more_send_options', 'More send options', '送信オプション'))}" aria-haspopup="menu" aria-expanded="false">${ico('chevron-down', 16)}</button>
        </div>
        <button type="button" class="btn soft-red sm" data-action="stop-session"${stopDis}>${stopIcoDesk}<span>${esc(stopLabel)}</span></button>`);
      setHTMLIfChanged(phoneBtns, `
        <button type="button" class="phone-icon-btn soft-aqua" data-action="send-msg" data-delivery="steer" aria-label="${esc(tr('chat.steer', 'Steer', '介入'))}">${ico('zap', 18)}</button>
        <button type="button" class="phone-icon-btn soft-red" data-action="stop-session"${stopDis} aria-label="${esc(stopAria)}">${stopIcoPhone}</button>`);
    } else {
      setHTMLIfChanged(deskBtns, `
        <button type="button" class="btn soft-aqua sm" data-action="send-msg" data-delivery="queue">${ico('plus', 16)}<span>${esc(tr('chat.queue_next', 'Queue next', '次を予約'))}</span></button>
        <button type="button" class="btn soft-red sm" data-action="stop-session"${stopDis}>${stopIcoDesk}<span>${esc(stopLabel)}</span></button>`);
      setHTMLIfChanged(phoneBtns, `
        <button type="button" class="phone-icon-btn soft-aqua" data-action="send-msg" data-delivery="queue" aria-label="${esc(tr('chat.queue_next_aria', 'Queue Next', '次を予約'))}">${ico('plus', 15)}</button>
        <button type="button" class="phone-icon-btn soft-red" data-action="stop-session"${stopDis} aria-label="${esc(stopAria)}">${stopIcoPhone}</button>`);
    }
  }

  function renderChatView() {
    renderHeader();
    renderLockAndUnattended();
    renderInlineFlowCard();
    renderTimeline();
    AceLab.renderEvidenceCard();
    AceLab.renderHandoffCard();
    renderWaitingBanner();
    renderReviewPinTray();
    renderQueuedStrip();
    renderAttachmentStrip();
    renderComposerActions();
  }

  async function postSessionMessage(targetSid, text, effDelivery, attHashes, clientId, optEntry) {
    if (!state.sendStopGen || typeof state.sendStopGen !== 'object') {
      state.sendStopGen = {};
    }
    const stopGenAtStart = Number(state.sendStopGen[targetSid] || 0);
    const preFlightTurnSeq = Number((state.liveTurns && state.liveTurns[targetSid] && state.liveTurns[targetSid].turnSeq) || 0);
    const controller = typeof AbortController === 'function' ? new AbortController() : null;
    if (controller) {
      if (!state.inFlightSendControllers || typeof state.inFlightSendControllers !== 'object') {
        state.inFlightSendControllers = {};
      }
      if (!(state.inFlightSendControllers[targetSid] instanceof Set)) {
        state.inFlightSendControllers[targetSid] = new Set();
      }
      state.inFlightSendControllers[targetSid].add(controller);
    }

    const fetchOpts = {
      method: 'POST',
      json: {
        content: text,
        delivery: effDelivery,
        attachment_hashes: attHashes,
        client_id: clientId
      }
    };
    if (controller && controller.signal) {
      fetchOpts.signal = controller.signal;
    }

    let res;
    try {
      res = await apiFetch(`/api/v1/sessions/${encodeURIComponent(targetSid)}/messages`, fetchOpts);
    } catch (err) {
      if (
        (controller && controller.signal && controller.signal.aborted) ||
        (err && err.name === 'AbortError' && Number((state.sendStopGen && state.sendStopGen[targetSid]) || 0) > stopGenAtStart)
      ) {
        if (err && typeof err === 'object') {
          err._abortedByStop = true;
        }
      }
      throw err;
    } finally {
      if (controller && state.inFlightSendControllers && state.inFlightSendControllers[targetSid] instanceof Set) {
        state.inFlightSendControllers[targetSid].delete(controller);
        if (state.inFlightSendControllers[targetSid].size === 0) {
          delete state.inFlightSendControllers[targetSid];
        }
      }
    }

    const stopGenNow = Number((state.sendStopGen && state.sendStopGen[targetSid]) || 0);
    const stoppedDuringFlight = stopGenNow > stopGenAtStart;
    if (stoppedDuringFlight && res && res.delivery === 'send') {
      const serverTurn = Number((res && res.turn_seq) || 0);
      const curTurn = Number((state.currentSession && state.currentSession.id === targetSid && state.currentSession.turn_count) || 0);
      const prevStopped = Number((state.stoppedTurnSeqs && state.stoppedTurnSeqs[targetSid]) || 0);
      const stoppedTurn = serverTurn > 0
        ? serverTurn
        : Math.max(preFlightTurnSeq, prevStopped > 0 ? prevStopped + 1 : 0, curTurn > 0 ? curTurn + 1 : 1);
      if (state.liveTurns) {
        delete state.liveTurns[targetSid];
      }
      state.optimisticMessages = (state.optimisticMessages || []).filter((m) => m.clientId !== clientId);
      const addedStopping = Boolean(state.stoppingSessions && !state.stoppingSessions.has(targetSid));
      if (addedStopping) {
        state.stoppingSessions.add(targetSid);
      }
      try {
        await apiFetch(`/api/v1/sessions/${encodeURIComponent(targetSid)}/stop`, { method: 'POST', json: {} });
        if (stoppedTurn > 0) {
          if (!state.stoppedTurnSeqs || typeof state.stoppedTurnSeqs !== 'object') {
            state.stoppedTurnSeqs = {};
          }
          state.stoppedTurnSeqs[targetSid] = Math.max(Number(state.stoppedTurnSeqs[targetSid] || 0), stoppedTurn);
          state.stopEpoch = Number(state.stopEpoch || 0) + 1;
          if (!state.stoppedTurnEpoch || typeof state.stoppedTurnEpoch !== 'object') {
            state.stoppedTurnEpoch = {};
          }
          state.stoppedTurnEpoch[targetSid] = state.stopEpoch;
        }
      } catch (stopErr) {
        showToast(stopErr.message, true);
      } finally {
        if (addedStopping && state.stoppingSessions) {
          state.stoppingSessions.delete(targetSid);
        }
      }
      if (state.liveTurns) {
        delete state.liveTurns[targetSid];
      }
      if (
        state.currentSession &&
        state.currentSession.id === targetSid &&
        (state.currentSession.attention_state === 'running' || state.currentSession.attention_state === 'waiting_exec')
      ) {
        state.currentSession.attention_state = 'idle';
      }
      if (typeof AceLab.clearSessionRunningState === 'function') {
        AceLab.clearSessionRunningState(targetSid);
      }
      if (typeof AceLab.reconcileStoppedSessionBuckets === 'function') {
        AceLab.reconcileStoppedSessionBuckets(targetSid);
      }
      renderTimeline();
      patchLiveTurnNode();
      renderComposerActions();
      if (typeof AceLab.renderSidebar === 'function') {
        AceLab.renderSidebar();
      }
      if (typeof AceLab.renderTopStatus === 'function') {
        AceLab.renderTopStatus();
      }
      AceLab.loadBootstrap(true).catch(() => {});
      return;
    }

    const curLive = state.liveTurns ? state.liveTurns[targetSid] : null;
    if (res && res.delivery === 'queue') {
      if (curLive && curLive._optimisticClientId === clientId && Number(curLive.lastUpdateSeq || 0) === 0) {
        delete state.liveTurns[targetSid];
        if (state.currentSessionId === targetSid && !state.draft) {
          patchLiveTurnNode();
          renderComposerActions();
        }
      } else if (curLive && curLive._optimisticClientId === clientId) {
        delete curLive._optimisticClientId;
      }

      const qid = String(res.queue_id || '').trim();
      const isCurrentTarget = !state.draft && state.currentSessionId === targetSid;
      const alreadyDequeued = Boolean(qid && state.dequeuedQueueIds && state.dequeuedQueueIds.has(qid));
      if (isCurrentTarget && !alreadyDequeued) {
        state.promptQueue = Array.isArray(state.promptQueue) ? state.promptQueue : [];
        const exists = qid
          ? state.promptQueue.some((pq) => pq && pq.id === qid)
          : state.promptQueue.some((pq) => pq && !pq.id && pq.content === text);
        if (!exists) {
          state.promptQueue.push({
            id: qid,
            content: text,
            attachment_hashes: attHashes
          });
        }
      }
    } else if (curLive && curLive._optimisticClientId === clientId) {
      delete curLive._optimisticClientId;
    }

    if (res && res.downgraded_from === 'steer') {
      showToast(tr('chat.queued_engine_toast', 'Engine queued prompt for next turn', 'エンジンが次のターン向けにプロンプトを予約しました'));
    } else if (res && res.delivery === 'queue') {
      showToast(tr('chat.queued_toast', 'Prompt queued for next turn', '次のターン向けにプロンプトを予約しました'));
    }

    const eventAlreadyInTimeline = Boolean(
      res &&
      res.event_seq &&
      !state.draft &&
      state.currentSessionId === targetSid &&
      (state.events || []).some((e) => e && e.seq === res.event_seq)
    );
    if (res && (res.delivery === 'queue' || eventAlreadyInTimeline)) {
      state.optimisticMessages = (state.optimisticMessages || []).filter((m) => m.clientId !== clientId);
    } else {
      optEntry.status = 'sent';
    }
    renderTimeline();
    renderComposerActions();
    if (res && res.delivery === 'send') {
      if (curLive) {
        curLive._confirmedSend = true;
        if (Number(res.turn_seq || 0) > 0) {
          curLive.turnSeq = Number(res.turn_seq);
        }
      }
      if (typeof AceLab.reconcileRunningSessionBuckets === 'function') {
        const reconciled = AceLab.reconcileRunningSessionBuckets(targetSid, {
          attention_state: 'running',
          turn_count: Number((res && res.turn_seq) || (curLive && curLive.turnSeq) || 0)
        });
        if (reconciled) {
          if (typeof AceLab.renderSidebar === 'function') AceLab.renderSidebar();
          if (typeof AceLab.renderTopStatus === 'function') AceLab.renderTopStatus();
        }
      }
    }
    AceLab.loadBootstrap(true).catch(() => {});
  }

  async function sendComposerMessage(delivery, explicitText, explicitAttachments, explicitClientId) {
    const inp = el('chat-in');
    const text = explicitText !== undefined ? String(explicitText).trim() : (inp ? inp.value.trim() : '');
    if (!text) return;

    const sendingDraft = state.draft ? Object.assign({}, state.draft) : null;
    const sendingDraftId = sendingDraft ? sendingDraft.id : null;
    const sendingSid = !sendingDraft ? state.currentSessionId : null;
    if (!sendingDraftId && !sendingSid) return;

    const existingDraftPromise = Boolean(
      sendingDraftId &&
      state.draftCreatePromises &&
      state.draftCreatePromises[sendingDraftId]
    ) ? state.draftCreatePromises[sendingDraftId] : null;

    let effDelivery = delivery || 'send';
    if (sendingDraftId && existingDraftPromise && effDelivery === 'send') {
      effDelivery = engineSupportsSteer(activeEngineID()) ? 'steer' : 'queue';
    }

    const attachmentsToSend = Array.isArray(explicitAttachments)
      ? explicitAttachments.slice()
      : state.attachments.slice();
    const attHashes = attachmentsToSend.map((a) => a.sha256).filter(Boolean);
    const targetKey = sendingSid || '';
    const draftModeSnap = state.draftMode;
    const draftUnattSnap = state.draftUnattended;
    const draftPlanRoundsSnap = state.draftPlanSwarmReviewRounds;
    const draftImplRoundsSnap = state.draftImplSwarmReviewRounds;

    // Clear composer text, attachments, and persisted prompt buffer synchronously at T+0ms.
    if (explicitText === undefined) {
      if (inp) {
        inp.value = '';
        resizeTextarea();
      }
      state.attachments = [];
      renderAttachmentStrip();
      if (targetKey) {
        AceLab.clearSessionComposerInput(targetKey, { forceRemote: true });
      } else if (state.draft && state.draft.id === sendingDraftId) {
        state.draft.text = '';
        state.draft.attachments = [];
      }
    }

    // Remove any previous failed optimistic entry with identical text to avoid duplicates on retry.
    const curSidKey = sendingDraftId ? '__draft__' : sendingSid;
    state.optimisticMessages = (state.optimisticMessages || []).filter((m) =>
      !(m.status === 'failed' && m.sessionId === curSidKey && (!sendingDraftId || !m.draftId || m.draftId === sendingDraftId) && m.text === text)
    );

    const clientId = (explicitClientId && String(explicitClientId).trim()) || nextClientID();
    const optEntry = {
      clientId,
      sessionId: curSidKey,
      draftId: sendingDraftId || null,
      text,
      delivery: effDelivery,
      attachments: attachmentsToSend,
      status: 'sending',
      error: '',
      createdAtMs: Date.now()
    };
    state.optimisticMessages.push(optEntry);
    state.pinnedToBottom = true;

    let effectiveSid = sendingSid;

    try {
      if (sendingDraftId) {
        if (existingDraftPromise) {
          renderTimeline();
          renderComposerActions();
          const sc = el('chat-scroll');
          scrollChatToBottom(sc);

          const created = await existingDraftPromise;
          if (!created || !created.id || (state.cancelledDraftIds && state.cancelledDraftIds.has(sendingDraftId))) {
            state.optimisticMessages = (state.optimisticMessages || []).filter((m) => m.clientId !== clientId);
            renderTimeline();
            renderComposerActions();
            return;
          }
          effectiveSid = created.id;
          optEntry.sessionId = created.id;
          await postSessionMessage(created.id, text, effDelivery, attHashes, clientId, optEntry);
          return;
        }

        const basePayload = {
          primary_project_id: sendingDraft.primary_project_id,
          linked_project_ids: sendingDraft.linked_project_ids || [],
          title: text.slice(0, 60),
          mode: draftModeSnap,
          unattended_mode: draftUnattSnap,
          role_id: sendingDraft.role_id || 'implementer',
          effort: sendingDraft.effort || '',
          initial_message: text,
          client_id: clientId,
          draft_id: sendingDraftId,
          source_client_id: String(state.clientTabId || '')
        };
        if (sendingDraft.model_id) basePayload.model_id = sendingDraft.model_id;
        if (sendingDraft.engine_id) basePayload.engine_id = sendingDraft.engine_id;
        if (sendingDraft.behavior_profile_id) basePayload.behavior_profile_id = sendingDraft.behavior_profile_id;
        if (draftPlanRoundsSnap !== null && draftPlanRoundsSnap !== undefined) basePayload.plan_swarm_review_rounds = draftPlanRoundsSnap;
        if (draftImplRoundsSnap !== null && draftImplRoundsSnap !== undefined) basePayload.impl_swarm_review_rounds = draftImplRoundsSnap;
        if (attHashes.length > 0) basePayload.attachment_hashes = attHashes;

        if (typeof AceLab.cancelPendingPromptDraftSync === 'function') {
          AceLab.cancelPendingPromptDraftSync(sendingDraftId);
        }
        const createPromise = apiFetch('/api/v1/sessions', { method: 'POST', json: basePayload });
        if (!state.draftCreatePromises || typeof state.draftCreatePromises !== 'object') {
          state.draftCreatePromises = {};
        }
        state.draftCreatePromises[sendingDraftId] = createPromise;

        renderTimeline();
        renderComposerActions();
        const sc = el('chat-scroll');
        scrollChatToBottom(sc);

        let created;
        try {
          created = await createPromise;
        } finally {
          if (state.draftCreatePromises && state.draftCreatePromises[sendingDraftId] === createPromise) {
            delete state.draftCreatePromises[sendingDraftId];
          }
        }

        AceLab.deleteNewDraft(sendingDraftId, { skipRemote: true, consumed: true });
        optEntry.sessionId = created.id;
        optEntry.status = 'sent';

        const wasCancelled = Boolean(state.cancelledDraftIds && state.cancelledDraftIds.has(sendingDraftId));
        if (wasCancelled) {
          try {
            await apiFetch(`/api/v1/sessions/${encodeURIComponent(created.id)}/stop`, { method: 'POST', json: {} });
          } catch (stopErr) {
            showToast(stopErr.message, true);
          } finally {
            if (state.cancelledDraftIds) state.cancelledDraftIds.delete(sendingDraftId);
          }
          renderTimeline();
          renderComposerActions();
          await AceLab.loadBootstrap(true);
          return;
        }

        const stillOnDraft = Boolean(state.draft && state.draft.id === sendingDraftId);
        if (!stillOnDraft) {
          renderComposerActions();
          await AceLab.loadBootstrap(true);
          return;
        }

        state.draft = null;
        state.currentSessionId = created.id;
        state.currentSession = created;
        AceLab.renderSidebar();
        await AceLab.loadBootstrap(true);
        if (!state.draft && state.currentSessionId === created.id) {
          await AceLab.selectSession(created.id);
        }
        return;
      }

      if (effDelivery === 'send' && state.stoppedTurnSeqs && Object.prototype.hasOwnProperty.call(state.stoppedTurnSeqs, sendingSid)) {
        delete state.stoppedTurnSeqs[sendingSid];
        if (state.stoppedTurnEpoch) delete state.stoppedTurnEpoch[sendingSid];
      }

      if (effDelivery === 'send' && !state.liveTurns[sendingSid] && !isSessionBusy(state.currentSession)) {
        const maxEventTurnSeq = (state.events || []).reduce((mx, e) => {
          const ts = Number((e && e.turn_seq) || 0);
          return ts > mx ? ts : mx;
        }, 0);
        const sessTurnCount = Number((state.currentSession && state.currentSession.turn_count) || 0);
        const nextTurnSeq = Math.max(sessTurnCount, maxEventTurnSeq) + 1;
        const optLive = typeof AceLab.createLiveTurnState === 'function'
          ? AceLab.createLiveTurnState(sendingSid, nextTurnSeq, Date.now(), 0, { hydratedBase: false })
          : {
              id: `live-${sendingSid}-${nextTurnSeq}`,
              sessionID: sendingSid,
              turnSeq: nextTurnSeq,
              phase: 'starting',
              startedAtMs: Date.now(),
              lastUpdateSeq: 0,
              hydratedBase: false,
              pendingDeltas: [],
              thinking: { text: '', startedAtMs: 0, durationSec: 0, expanded: false, userPinned: false },
              steps: [],
              tools: [],
              text: '',
              usage: null,
              traceVer: 1,
              proseVer: 1,
              traceCollapsed: false,
              traceUserPinned: false,
              traceCollapsedByKey: {},
              traceUserPinnedByKey: {}
            };
        optLive._optimisticClientId = clientId;
        state.liveTurns[sendingSid] = optLive;
      }

      renderTimeline();
      renderComposerActions();
      const sc = el('chat-scroll');
      scrollChatToBottom(sc);

      await postSessionMessage(sendingSid, text, effDelivery, attHashes, clientId, optEntry);
    } catch (err) {
      if (sendingDraftId && state.cancelledDraftIds && state.cancelledDraftIds.has(sendingDraftId)) {
        state.cancelledDraftIds.delete(sendingDraftId);
      }
      if (err && err._abortedByStop) {
        state.optimisticMessages = (state.optimisticMessages || []).filter((m) => m.clientId !== clientId);
        const liveSid = effectiveSid;
        const live = liveSid && state.liveTurns ? state.liveTurns[liveSid] : null;
        if (live && live._optimisticClientId === clientId) {
          delete state.liveTurns[liveSid];
        }
        renderTimeline();
        patchLiveTurnNode();
        renderComposerActions();
        return;
      }
      optEntry.status = 'failed';
      optEntry.error = err.message || tr('chat.send_failed_err', 'Send failed', '送信に失敗しました');
      const liveSid = effectiveSid;
      const live = liveSid ? state.liveTurns[liveSid] : null;
      if (live && live._optimisticClientId === clientId) {
        if (Number(live.lastUpdateSeq || 0) === 0 && live.phase === 'starting' && !live.thinking.text && !live.tools.length && !live.text) {
          delete state.liveTurns[liveSid];
        } else {
          delete live._optimisticClientId;
        }
      }
      // Restore text/attachments ONLY if still on the exact same target AND composer is still empty.
      const sameTarget = sendingDraftId && !effectiveSid
        ? Boolean(state.draft && state.draft.id === sendingDraftId)
        : Boolean(!state.draft && effectiveSid && state.currentSessionId === effectiveSid);
      if (sameTarget) {
        const composerEmpty = !inp || inp.value.trim() === '';
        const attachmentsEmpty = state.attachments.length === 0;
        if (composerEmpty && attachmentsEmpty) {
          if (inp) {
            inp.value = text;
            resizeTextarea();
          }
          if (attachmentsToSend.length > 0) {
            state.attachments = attachmentsToSend.slice();
            renderAttachmentStrip();
          }
          AceLab.syncActiveComposerToState();
        }
      }
      renderTimeline();
      renderComposerActions();
      if (err && err.status === 409 && err.code === 'session_locked') {
        if (typeof AceLab.renderLockAndUnattended === 'function') {
          AceLab.renderLockAndUnattended();
        }
        const lockBanner = el('lock-banner');
        if (lockBanner) {
          lockBanner.hidden = false;
          if (typeof lockBanner.scrollIntoView === 'function') {
            lockBanner.scrollIntoView({ block: 'nearest' });
          }
        }
        scrollChatToBottom(el('chat-scroll'));
        const unlockIn = el('unlock-in');
        if (unlockIn && typeof unlockIn.focus === 'function') {
          unlockIn.focus();
        }
        // Refresh sidebar + session snapshot so the banner copy and lock badge are not stale.
        if (typeof AceLab.loadBootstrap === 'function') {
          Promise.resolve(AceLab.loadBootstrap(true)).catch(() => {});
        }
      }
      showToast(err.message, true);
    }
  }

  async function uploadAttachments(fileList) {
    if (!fileList || !fileList.length) return;
    const sendingDraftId = state.draft ? state.draft.id : null;
    const sendingSid = !state.draft ? state.currentSessionId : null;
    const isSameTarget = () => (
      sendingDraftId
        ? Boolean(state.draft && state.draft.id === sendingDraftId && !state.currentSessionId)
        : Boolean(!state.draft && state.currentSessionId === sendingSid)
    );
    for (const file of fileList) {
      if (!isSameTarget()) return;
      try {
        const mime = file.type || 'application/octet-stream';
        const resp = await fetch('/api/v1/blobs', {
          method: 'POST',
          headers: { 'Content-Type': mime },
          body: file
        });
        if (resp.status === 401) {
          state.authRequired = true;
          if (typeof AceLab.openModal === 'function') {
            AceLab.openModal('auth').catch((merr) => showToast(merr.message, true));
          }
          return;
        }
        let data = null;
        try {
          data = await resp.json();
        } catch (parseErr) {
          data = null;
        }
        if (!isSameTarget()) return;
        if (!resp.ok) {
          throw new Error(data && data.error ? data.error.message : `Upload failed (${resp.status})`);
        }
        const sha = normalizeSHA256(data && data.sha256);
        if (sha) {
          state.attachments.push({ sha256: sha, label: file.name || shortHash(sha) });
          renderAttachmentStrip();
          AceLab.syncActiveComposerToState();
        }
      } catch (err) {
        if (!isSameTarget()) return;
        showToast(err.message, true);
      }
    }
  }

  async function setMode(nextMode) {
    if (state.draft) {
      state.draftMode = nextMode;
      state.draft.mode = nextMode;
      state.draft.user_overridden_controls = true;
      AceLab.syncActiveComposerToState({ immediate: true });
      renderComposerActions();
      showToast(nextMode === 'ask_plan' ? tr('chat.mode_ask_toast', 'Ask mode (read-only · KV preserved)', '相談モード（読み取り専用・KV 維持）') : tr('chat.mode_act_toast', 'Act mode (KV preserved)', '実行モード（KV 維持）'));
      return;
    }
    if (!state.currentSessionId) return;
    try {
      const updated = await apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}`, {
        method: 'PATCH',
        json: { mode: nextMode }
      });
      state.currentSession = updated;
      renderComposerActions();
      showToast(nextMode === 'ask_plan' ? tr('chat.mode_ask_toast', 'Ask mode (read-only · KV preserved)', '相談モード（読み取り専用・KV 維持）') : tr('chat.mode_act_toast', 'Act mode (KV preserved)', '実行モード（KV 維持）'));
    } catch (err) {
      showToast(err.message, true);
    }
  }

  function toggleMode() {
    const next = activeMode() === 'act' ? 'ask_plan' : 'act';
    return setMode(next);
  }

  async function toggleUnattended() {
    const next = !activeUnattended();
    if (state.draft) {
      state.draftUnattended = next;
      state.draft.unattended_mode = next;
      state.draft.user_overridden_controls = true;
      AceLab.syncActiveComposerToState({ immediate: true });
      renderLockAndUnattended();
      renderComposerActions();
      showToast(next ? tr('chat.unattended_on_toast', 'Unattended Auto ON', '無人自動実行をオン') : tr('chat.unattended_off_toast', 'Unattended Auto OFF', '無人自動実行をオフ'));
      return;
    }
    if (!state.currentSessionId) return;
    try {
      const updated = await apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}`, {
        method: 'PATCH',
        json: { unattended_mode: next }
      });
      state.currentSession = updated;
      renderLockAndUnattended();
      renderComposerActions();
      showToast(next ? tr('chat.unattended_on_toast', 'Unattended Auto ON', '無人自動実行をオン') : tr('chat.unattended_off_toast', 'Unattended Auto OFF', '無人自動実行をオフ'));
    } catch (err) {
      showToast(err.message, true);
    }
  }

  function resizeTextarea() {
    const inp = el('chat-in');
    if (!inp) return;
    if (!inp.value) {
      inp.style.height = '';
      return;
    }
    inp.style.height = 'auto';
    inp.style.height = `${Math.min(inp.scrollHeight, 160)}px`;
  }

  function updateOSKState() {
    const rootStyle = document.documentElement && document.documentElement.style;
    const canSet = rootStyle && typeof rootStyle.setProperty === 'function';
    const canRemove = rootStyle && typeof rootStyle.removeProperty === 'function';
    if (!isPhoneViewport()) {
      if (canRemove && lastAppH !== '') rootStyle.removeProperty('--app-h');
      lastAppH = '';
      oskBaseHeight = 0;
      oskBaseWidth = 0;
      if (lastOskOpen !== false) {
        if (document.body && document.body.classList) document.body.classList.toggle('osk-open', false);
        lastOskOpen = false;
      }
      return;
    }
    if (!window.visualViewport) return;
    // Pinch-zoom (WCAG 1.4.4): never shrink --app-h or fake an OSK while the user
    // is zoomed in, otherwise zooming would collapse the layout under their fingers.
    const scale = Number(window.visualViewport.scale || 1);
    if (Number.isFinite(scale) && scale > 1.05) {
      if (canRemove && lastAppH !== '') rootStyle.removeProperty('--app-h');
      lastAppH = '';
      if (lastOskOpen !== false) {
        if (document.body && document.body.classList) document.body.classList.toggle('osk-open', false);
        lastOskOpen = false;
      }
      return;
    }
    const vvH = Math.round(window.visualViewport.height || 0);
    const vvW = Math.round(window.visualViewport.width || window.innerWidth || 0);
    const winH = Math.round(window.innerHeight || vvH);
    if (vvH > 0 && canSet) {
      const nextAppH = `${vvH}px`;
      if (nextAppH !== lastAppH) {
        rootStyle.setProperty('--app-h', nextAppH);
        lastAppH = nextAppH;
      }
    }
    const editableFocused = isEditableElement(typeof document !== 'undefined' ? document.activeElement : null);
    if (!oskBaseHeight || Math.abs(vvW - oskBaseWidth) > 40) {
      oskBaseWidth = vvW;
      oskBaseHeight = Math.max(winH, vvH);
    } else if (vvH > oskBaseHeight || winH > oskBaseHeight) {
      oskBaseHeight = Math.max(oskBaseHeight, winH, vvH);
    } else if (!editableFocused && Math.abs(winH - vvH) <= 20) {
      // Non-OSK vertical window resize or post-rotation settle: re-sync the baseline
      // downward so oskBaseHeight never sticks permanently high and causes a forever
      // "osk-open" state.
      oskBaseHeight = Math.max(winH, vvH);
    }
    const open = (vvH > 0) && (
      (winH - vvH > 120) ||
      (vvH < winH * 0.75) ||
      (editableFocused && (oskBaseHeight - vvH > 140))
    );
    if (open !== lastOskOpen) {
      if (document.body && document.body.classList) document.body.classList.toggle('osk-open', open);
      lastOskOpen = open;
    }
    if (open && document.activeElement && document.activeElement.tagName === 'TEXTAREA') {
      if (typeof document.activeElement.scrollIntoView === 'function') {
        document.activeElement.scrollIntoView({ block: 'nearest' });
      }
    }
  }

  AceLab.registerView('chat', { render: renderChatView });

  AceLab.registerActions({
    'send-msg': (target) => {
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      sendComposerMessage(target.dataset.delivery || 'send');
    },
    'review-pin-remove': (target) => {
      const pid = target && target.dataset ? target.dataset.pinId : '';
      if (pid && typeof AceLab.removeReviewPin === 'function') {
        AceLab.removeReviewPin(pid);
      }
    },
    'review-pins-clear': () => {
      if (typeof AceLab.clearReviewPins === 'function') {
        AceLab.clearReviewPins();
      }
    },
    'review-pins-send': () => {
      if (typeof AceLab.sendBatchSteerPins === 'function') {
        AceLab.sendBatchSteerPins();
      }
    },
    'retry-opt': (target) => {
      const cid = target.dataset.clientId;
      const idx = (state.optimisticMessages || []).findIndex((m) => m.clientId === cid);
      if (idx < 0) return;
      const item = state.optimisticMessages[idx];
      state.optimisticMessages.splice(idx, 1);
      const inp = el('chat-in');
      if (inp && inp.value.trim() === item.text) {
        inp.value = '';
        resizeTextarea();
      }
      sendComposerMessage(item.delivery || 'send', item.text, item.attachments, item.clientId);
    },
    'dismiss-opt': (target) => {
      const cid = target.dataset.clientId;
      state.optimisticMessages = (state.optimisticMessages || []).filter((m) => m.clientId !== cid);
      renderTimeline();
      patchLiveTurnNode();
    },
    'toggle-trace': (target) => {
      const key = target.dataset.traceKey;
      if (!key) return;
      const collapsed = getCollapsedTracesSet();
      const autoOpen = (target.dataset && target.dataset.autoOpen !== undefined)
        ? target.dataset.autoOpen === '1'
        : isCompletedTraceAutoExpanded(key);
      const currentlyOpen = state.expandedTraces.has(key) || (autoOpen && !collapsed.has(key));
      if (currentlyOpen) {
        state.expandedTraces.delete(key);
        if (autoOpen) collapsed.add(key);
      } else {
        collapsed.delete(key);
        state.expandedTraces.add(key);
      }
      renderTimeline();
    },
    'toggle-live-trace': (target) => {
      const key = (target && target.dataset && target.dataset.liveTraceKey) ? String(target.dataset.liveTraceKey) : '';
      if (!key) return;
      const live = activeLiveTurn();
      if (!live) return;
      if (!live.traceCollapsedByKey || typeof live.traceCollapsedByKey !== 'object') live.traceCollapsedByKey = {};
      if (!live.traceUserPinnedByKey || typeof live.traceUserPinnedByKey !== 'object') live.traceUserPinnedByKey = {};
      const nextCollapsed = !isLiveTraceCollapsed(live, key);
      live.traceCollapsedByKey[key] = nextCollapsed;
      live.traceUserPinnedByKey[key] = true;
      if (key === live.id) {
        live.traceCollapsed = nextCollapsed;
        live.traceUserPinned = true;
      }
      live.traceVer = (live.traceVer || 0) + 1;
      patchLiveTurnNode();
    },
    'toggle-trace-output': (target) => {
      const key = (target && target.dataset && target.dataset.outputKey) ? String(target.dataset.outputKey) : '';
      if (!key) return;
      const collapsed = getCollapsedOutputsSet();
      if (collapsed.has(key)) collapsed.delete(key);
      else collapsed.add(key);
      if (target.dataset.live === '1' || key.startsWith('live-')) {
        const live = activeLiveTurn();
        if (live) live.traceVer = (live.traceVer || 0) + 1;
        patchLiveTurnNode();
      } else {
        renderTimeline();
      }
    },
    'toggle-thinking': (target) => {
      const key = target.dataset.thinkKey;
      if (!key) return;
      const sid = state.currentSessionId;
      const live = sid ? state.liveTurns[sid] : null;
      if (live && (target.dataset.live === '1' || key === live.id || key.startsWith(`${live.id}-`))) {
        const stepId = target.dataset.stepId || (key.startsWith(`${live.id}-`) ? key.slice(live.id.length + 1) : '');
        const step = Array.isArray(live.steps)
          ? live.steps.find((st) => st && st.kind === 'thinking' && (st.id === stepId || `${live.id}-${st.id}` === key))
          : null;
        if (step) {
          step.expanded = !step.expanded;
          step.userPinned = true;
          live.traceVer = (live.traceVer || 0) + 1;
          patchLiveTurnNode();
          return;
        }
        if (live.thinking) {
          live.thinking.expanded = !live.thinking.expanded;
          live.thinking.userPinned = true;
          live.traceVer = (live.traceVer || 0) + 1;
          patchLiveTurnNode();
          return;
        }
      }
      const collapsed = getCollapsedThinkingSet();
      const autoOpen = (target.dataset && target.dataset.autoOpen !== undefined)
        ? target.dataset.autoOpen === '1'
        : isCompletedThinkingAutoExpanded(key);
      const currentlyOpen = state.expandedThinking.has(key) || (autoOpen && !collapsed.has(key));
      if (currentlyOpen) {
        state.expandedThinking.delete(key);
        if (autoOpen) collapsed.add(key);
      } else {
        collapsed.delete(key);
        state.expandedThinking.add(key);
      }
      renderTimeline();
    },
    'toggle-tool': (target) => {
      const tid = target.dataset.tid;
      if (!tid) return;
      const isLive = target.dataset.live === '1' || tid.startsWith('live-');
      const isFailed = target.dataset.failed === '1';
      if (isFailed && isLive) {
        if (state.collapsedFailedTools.has(tid)) state.collapsedFailedTools.delete(tid);
        else state.collapsedFailedTools.add(tid);
      } else {
        if (state.expandedTools.has(tid)) state.expandedTools.delete(tid);
        else state.expandedTools.add(tid);
      }
      if (isLive) {
        const live = activeLiveTurn();
        if (live) live.traceVer = (live.traceVer || 0) + 1;
        patchLiveTurnNode();
      } else {
        renderTimeline();
      }
    },
    'toggle-tool-group': (target) => {
      const gid = target.dataset.gid;
      if (!gid) return;
      if (state.expandedGroups.has(gid)) state.expandedGroups.delete(gid);
      else state.expandedGroups.add(gid);
      if (target.dataset.live === '1' || gid.startsWith('live-')) {
        const live = activeLiveTurn();
        if (live) live.traceVer = (live.traceVer || 0) + 1;
        patchLiveTurnNode();
      } else {
        renderTimeline();
      }
    },
    'cancel-queued': (target) => {
      const qid = (target && target.dataset && target.dataset.qid) ? String(target.dataset.qid) : '';
      const idx = Number(target && target.dataset ? target.dataset.idx : -1);
      const sid = state.currentSessionId;
      if (target && target.dataset && target.dataset.sid && target.dataset.sid !== sid) return;
      const queue = Array.isArray(state.promptQueue) ? state.promptQueue : [];
      let removedIdx = -1;
      let removedItem = null;
      if (qid) {
        removedIdx = queue.findIndex((pq) => pq && pq.id === qid);
      } else if (Number.isInteger(idx) && idx >= 0 && idx < queue.length) {
        removedIdx = idx;
      }
      if (removedIdx >= 0) {
        removedItem = queue[removedIdx];
        state.promptQueue = queue.filter((_, i) => i !== removedIdx);
      }
      const syncQueueViews = () => {
        renderQueuedStrip();
        if (activeLiveTurn()) patchLiveTurnNode();
        else renderTimeline();
      };
      syncQueueViews();
      if (sid && qid) {
        apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}/queue/${encodeURIComponent(qid)}`, {
          method: 'DELETE'
        }).then(() => {
          if (state.currentSessionId !== sid || state.draft) return;
          showToast(tr('chat.queued_cancelled_toast', 'Queued prompt cancelled', '予約したプロンプトを取り消しました'));
        }).catch((err) => {
          if (state.currentSessionId !== sid || state.draft) return;
          if (err && err.status === 404) {
            if (typeof AceLab.markDequeuedQueueId === 'function') {
              AceLab.markDequeuedQueueId(qid);
            }
            if (typeof AceLab.syncCurrentSessionState === 'function') {
              AceLab.syncCurrentSessionState(sid, 'queue_updated').catch(() => {});
            }
            showToast(tr('chat.queued_dequeued_toast', 'Queued prompt already dequeued', '予約したプロンプトは既に実行開始されています'));
            return;
          }
          if (removedItem) {
            const cur = Array.isArray(state.promptQueue) ? state.promptQueue : [];
            const alreadyDequeued = Boolean(qid && state.dequeuedQueueIds && state.dequeuedQueueIds.has(qid));
            const alreadyPresent = qid
              ? cur.some((pq) => pq && pq.id === qid)
              : cur.includes(removedItem);
            if (!alreadyDequeued && !alreadyPresent) {
              const next = cur.slice();
              const insertAt = Math.max(0, Math.min(removedIdx, next.length));
              next.splice(insertAt, 0, removedItem);
              state.promptQueue = next;
              syncQueueViews();
            }
          }
          showToast(err && err.message ? err.message : tr('chat.queued_cancel_failed_toast', 'Failed to cancel queued prompt', '予約したプロンプトの取り消しに失敗しました'), true);
        });
      } else {
        showToast(tr('chat.queued_removed_toast', 'Queued prompt removed', '予約したプロンプトを削除しました'));
      }
    },
    'toggle-mode': () => {
      toggleMode().then(() => {
        if (state.popover && state.popover.kind === 'phone-compose') {
          AceLab.openPhoneComposePopover(state.popover.anchorEl);
        }
      });
    },
    'set-mode': (target) => {
      setMode(target.dataset.mode || 'act').then(() => {
        if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
      });
    },
    'toggle-unattended': () => {
      toggleUnattended().then(() => {
        if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
      });
    },
    'open-models': (target) => {
      const anchor = (target && typeof target.getBoundingClientRect === 'function') ? target : el('model-btn');
      AceLab.openModelDropdown(anchor).catch((err) => showToast(err.message, true));
    },
    'open-effort-menu': (target) => {
      const anchor = (target && typeof target.getBoundingClientRect === 'function') ? target : el('effort-btn');
      AceLab.openEffortDropdown(anchor);
    },
    'select-effort': (target) => {
      const eff = String((target && target.dataset && target.dataset.effort) || '').trim().toLowerCase();
      if (!eff) return;
      if (state.draft) {
        state.draft.effort = eff;
        state.draft.user_overridden_controls = true;
        AceLab.syncActiveComposerToState({ immediate: true });
        renderComposerActions();
        if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
        showToast(tr('chat.effort_set_toast', 'Effort set to {effort}', '推論強度を {effort} に設定しました', { effort: formatEffortLabel(eff) }));
        return;
      }
      const s = state.currentSession;
      if (!state.currentSessionId || !s || isSessionBusy(s)) return;
      apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}/model`, {
        method: 'PATCH',
        json: {
          model_id: s.model_id,
          engine_id: s.engine_id,
          behavior_profile_id: s.behavior_profile_id,
          effort: eff
        }
      }).then((res) => {
        if (state.currentSession && state.currentSession.id === s.id) {
          state.currentSession.effort = (res && res.effort !== undefined) ? res.effort : eff;
        }
        renderComposerActions();
        if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
        showToast(tr('chat.effort_set_toast', 'Effort set to {effort}', '推論強度を {effort} に設定しました', { effort: formatEffortLabel(eff) }));
      }).catch((err) => showToast(err.message, true));
    },
    'apply-model': (target) => {
      const choices = availableModelChoices();
      let chosen = null;
      if (target && target.dataset && target.dataset.idx !== undefined && target.dataset.idx !== '') {
        chosen = choices[Number(target.dataset.idx)] || null;
      }
      if (!chosen && target && target.dataset && target.dataset.modelId) {
        chosen = findModelChoice(target.dataset.modelId, target.dataset.engineId || '');
      }
      if (!chosen) return;
      const curEffort = state.draft ? state.draft.effort : (state.currentSession ? state.currentSession.effort : '');
      const nextEffort = resolveEffortForModel(chosen, curEffort);
      if (state.draft) {
        state.draft.role_id = chosen.role || state.draft.role_id || 'implementer';
        state.draft.model_id = chosen.model_id || null;
        state.draft.engine_id = chosen.engine_id || null;
        state.draft.behavior_profile_id = chosen.behavior_profile_id || null;
        state.draft.effort = nextEffort;
        state.draft.user_overridden_controls = true;
        AceLab.syncActiveComposerToState({ immediate: true });
        renderComposerActions();
        if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
        showToast(tr('chat.draft_model_set_toast', 'Draft model set to {model}', '下書きのモデルを {model} に設定しました', { model: chosen.display_name || chosen.model_id }));
      } else if (state.currentSessionId) {
        apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}/model`, {
          method: 'PATCH',
          json: {
            model_id: chosen.model_id,
            engine_id: chosen.engine_id,
            behavior_profile_id: chosen.behavior_profile_id,
            effort: nextEffort
          }
        }).then((res) => {
          if (state.currentSession && res) {
            if (res.model_id) state.currentSession.model_id = res.model_id;
            if (res.engine_id) state.currentSession.engine_id = res.engine_id;
            if (res.behavior_profile_id) state.currentSession.behavior_profile_id = res.behavior_profile_id;
            if (res.effort !== undefined) state.currentSession.effort = res.effort;
          }
          if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
          showToast(res.kv_preserved
            ? tr('chat.model_unchanged_toast', 'Model unchanged (KV preserved)', 'モデルは変更しませんでした（KV 維持）')
            : tr('chat.model_switched_toast', 'Switched to {model} (prefix rebuilt)', '{model} に切り替えました（プレフィックス再構築）', { model: chosen.display_name || res.model_id }));
          return AceLab.selectSession(state.currentSessionId);
        }).catch((err) => showToast(err.message, true));
      }
    },
    'select-model': (target) => {
      AceLab.actions['apply-model'](target);
    },
    'trigger-attach': () => {
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      const fileIn = el('blob-file-input');
      if (fileIn) fileIn.click();
    },
    'compose-queue': () => {
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      sendComposerMessage('queue');
    },
    'rm-att': (target) => {
      const idx = Number(target.dataset.idx);
      state.attachments.splice(idx, 1);
      renderAttachmentStrip();
      AceLab.syncActiveComposerToState();
    }
  });

  Object.assign(AceLab, {
    renderHeader,
    renderLockAndUnattended,
    renderInlineFlowCard,
    parseTurnTrace,
    clampUTF16Offset,
    splitTurnBySteers,
    resolveInterleavedBlocks,
    renderThinkingBlockHTML,
    renderToolTimelineHTML,
    renderInterleavedTraceHTML,
    renderCollapsedCompletedTraceHTML,
    patchLiveTurnNode,
    updateJumpLiveButton,
    updateScrollPinState,
    updateDraftStatusUI,
    renderTimeline,
    stopWaitingTimer,
    renderWaitingBanner,
    renderQueuedStrip,
    renderReviewPinTray,
    renderAttachmentStrip,
    renderComposerActions,
    renderChatView,
    sendComposerMessage,
    uploadAttachments,
    setMode,
    toggleMode,
    toggleUnattended,
    resizeTextarea,
    updateOSKState
  });
})();
