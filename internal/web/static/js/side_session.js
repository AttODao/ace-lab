'use strict';

(() => {
  /** @type {AceLabTypes.AceLabNamespace} */
  const AceLab = (window.AceLab = window.AceLab || /** @type {any} */ ({}));
  const {
    state, el, esc, showToast, apiFetch, isPhoneViewport
  } = AceLab;

  const SIDE_SESSION_W_KEY = 'ace_lab_side_session_w_v1';
  const DEFAULT_SIDE_SESSION_W = 440;
  const TERMINAL_PHASES = new Set(['done', 'completed', 'error', 'errored', 'stopped', 'cancelled', 'canceled']);
  const sideSessionResetInFlight = new Set();

  function ensureSideState() {
    if (typeof state.sideSessionOpen !== 'boolean') state.sideSessionOpen = false;
    if (state.sideSessionParentId === undefined) state.sideSessionParentId = null;
    if (state.sideSessionId === undefined) state.sideSessionId = null;
    if (state.sideSession === undefined) state.sideSession = null;
    if (!Array.isArray(state.sideSessionEvents)) state.sideSessionEvents = [];
    if (state.sideSessionConfiguredSlot === undefined) state.sideSessionConfiguredSlot = null;
    if (typeof state.sideSessionLoading !== 'boolean') state.sideSessionLoading = false;
    if (typeof state.sideSessionError !== 'string') state.sideSessionError = '';
    if (typeof state.sideSessionLoadSeq !== 'number') state.sideSessionLoadSeq = 0;
    if (typeof state.sideSessionSending !== 'boolean') state.sideSessionSending = false;
    if (typeof state.sideSessionSendSeq !== 'number') state.sideSessionSendSeq = 0;
    if (typeof state.sideSessionResetting !== 'boolean') state.sideSessionResetting = false;
    if (!state.sideSessionDrafts || typeof state.sideSessionDrafts !== 'object') state.sideSessionDrafts = {};
    if (!state.sideSessionOptimistic || typeof state.sideSessionOptimistic !== 'object') state.sideSessionOptimistic = {};
  }

  ensureSideState();

  function isSideResetting(parentId) {
    const pid = parentId !== undefined ? parentId : activeParentSessionId();
    return Boolean(pid && sideSessionResetInFlight.has(String(pid)));
  }

  function ico(name, size, extra) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size, extra) : '';
  }

  // tr(key, en, ja?) — AceLab.t first, then locale-aware inline EN/JA fallback.
  function tr(key, en, ja) {
    if (typeof AceLab.t === 'function') {
      const val = AceLab.t(key);
      if (val && val !== key) return val;
    }
    const loc = typeof AceLab.resolveEffectiveLocale === 'function'
      ? AceLab.resolveEffectiveLocale(state.settings && state.settings.ui_language)
      : 'en';
    if (loc === 'ja' && typeof ja === 'string' && ja) return ja;
    return en !== undefined ? en : key;
  }

  function activeParentSessionId() {
    if (state.draft || !state.currentSessionId) return null;
    return String(state.currentSessionId);
  }

  function activeSideLiveTurn() {
    ensureSideState();
    const sid = state.sideSessionId;
    if (!sid || !state.liveTurns) return null;
    const live = state.liveTurns[sid] || null;
    if (!live) return null;
    const phase = String(live.phase || '').toLowerCase();
    return TERMINAL_PHASES.has(phase) ? null : live;
  }

  function isSideBusy() {
    ensureSideState();
    if (state.sideSessionSending) return true;
    const s = state.sideSession;
    if (s && (s.attention_state === 'running' || s.attention_state === 'waiting_exec')) {
      return true;
    }
    return Boolean(activeSideLiveTurn());
  }

  function effectiveSideModelLabel() {
    ensureSideState();
    const slot = state.sideSessionConfiguredSlot;
    if (slot && slot.effective) {
      const eff = slot.effective;
      const label = String(eff.display_name || eff.model_id || '').trim();
      if (label) return label;
    }
    const sess = state.sideSession;
    if (sess && sess.model_id) {
      if (typeof AceLab.findModelChoice === 'function') {
        const choice = AceLab.findModelChoice(sess.model_id, sess.engine_id || '');
        if (choice && (choice.display_name || choice.label)) {
          return String(choice.display_name || choice.label);
        }
      }
      return String(sess.model_id);
    }
    if (slot && slot.baseline) {
      const base = slot.baseline;
      const label = String(base.display_name || base.model_id || '').trim();
      if (label) return label;
    }
    return 'default';
  }

  function sideDraftKey(parentId) {
    return parentId ? String(parentId) : '';
  }

  function getSideDraft(parentId) {
    ensureSideState();
    const k = sideDraftKey(parentId);
    return k && typeof state.sideSessionDrafts[k] === 'string' ? state.sideSessionDrafts[k] : '';
  }

  function setSideDraft(parentId, val) {
    ensureSideState();
    const k = sideDraftKey(parentId);
    if (!k) return;
    if (!val) {
      delete state.sideSessionDrafts[k];
    } else {
      state.sideSessionDrafts[k] = String(val);
    }
  }

  function scrollSideBodyToBottom(force) {
    const body = el('ss-messages-body');
    if (!body) return;
    if (force) {
      body.scrollTop = body.scrollHeight;
      return;
    }
    const dist = body.scrollHeight - (body.scrollTop + body.clientHeight);
    if (dist < 120) {
      body.scrollTop = body.scrollHeight;
    }
  }

  function buildHeaderHTML() {
    const modelLabel = effectiveSideModelLabel();
    const showReset = Boolean(state.sideSessionId && !isSideBusy() && !isSideResetting());
    const resetBtn = showReset
      ? `<button type="button" class="btn ghost sm" data-action="side-session-reset" aria-label="${esc(tr('chat.side_session_reset', 'Reset', 'リセット'))}" title="${esc(tr('side.reset_title', 'Reset side session conversation', 'サイドセッションの会話をリセット'))}">${ico('retry', 16)}<span>${esc(tr('chat.side_session_reset', 'Reset', 'リセット'))}</span></button>`
      : '';
    return `<div class="fv-head-left ss-head-left">
      <span class="fv-head-title">${esc(tr('chat.side_session_title', 'SIDE SESSION', 'サイドセッション'))}</span>
      <span class="ss-badge-ro">${esc(tr('chat.side_session_readonly', 'READ-ONLY', '読み取り専用'))}</span>
      <button type="button" class="ss-model-chip" data-action="side-session-open-settings" title="${esc(tr('side.model_settings_title', 'Configure Side Session model in Settings', 'サイドセッションのモデルを設定で変更'))}">${ico('cpu', 14)}<span>${esc(modelLabel)}</span></button>
    </div>
    <div class="btn-row">
      ${resetBtn}
      <button type="button" class="close-btn" data-action="close-side-session" aria-label="${esc(tr('chat.side_session_close', 'Close side session', 'サイドセッションを閉じる'))}">${ico('close', 18)}</button>
    </div>`;
  }

  function buildComposerActionsHTML() {
    const busy = isSideBusy();
    const resetting = isSideResetting();
    const parentId = activeParentSessionId();
    const inp = el('side-chat-in');
    const hasText = Boolean((inp ? inp.value : getSideDraft(parentId)).trim());
    if (busy) {
      return `<button type="button" class="btn soft-red sm" data-action="side-session-stop" aria-label="${esc(tr('side.stop_aria', 'Stop side session', 'サイドセッションを停止'))}">${ico('stop', 16)}<span>${esc(tr('side.stop', 'Stop', '停止'))}</span></button>`;
    }
    return `<button type="button" class="btn primary sm" data-action="side-session-send"${(hasText && !resetting) ? '' : ' disabled'} aria-label="${esc(tr('side.send_aria', 'Send to side session', 'サイドセッションへ送信'))}">${ico('send', 16)}<span>${esc(tr('chat.send', 'Send', '送信'))}</span></button>`;
  }

  function renderAssistantBodyHTML(ev) {
    const summary = String(ev.summary_text || '');
    const trace = typeof AceLab.parseTurnTrace === 'function' ? AceLab.parseTurnTrace(ev.payload_json) : null;
    if (typeof AceLab.renderCompletedAssistantHTML === 'function') {
      try {
        return AceLab.renderCompletedAssistantHTML({
          ev,
          trace,
          rawSummary: summary,
          meta: effectiveSideModelLabel(),
          durStr: '',
          hoverActions: '',
          autoExpandThinking: false,
          renderCachedProseBlock: (_k, txt) => AceLab.renderMarkdown(txt || ''),
          split: null
        });
      } catch (_err) {
        // Fall back to markdown rendering below.
      }
    }
    let traceHTML = '';
    if (trace && typeof AceLab.renderCollapsedCompletedTraceHTML === 'function') {
      traceHTML = AceLab.renderCollapsedCompletedTraceHTML(trace, `ss-ev-${ev.seq}`, {
        autoExpandThinking: false
      });
    }
    const proseHTML = summary
      ? `<div class="prose md-body">${AceLab.renderMarkdown(summary)}</div>`
      : '';
    return `${traceHTML}${proseHTML}`;
  }

  function buildMessagesHTML() {
    const parentId = activeParentSessionId();
    if (!parentId) {
      return `<div class="ss-empty"><div class="sb-empty">${esc(tr('chat.side_session_no_session', 'Select or start a session to open its read-only side session.'))}</div></div>`;
    }
    if (state.sideSessionLoading) {
      return `<div class="ss-empty"><div class="sb-empty">${esc(tr('side.loading', 'Loading…'))}</div></div>`;
    }
    if (state.sideSessionError) {
      return `<div class="ss-empty">
        <div class="event-error">${esc(state.sideSessionError)}</div>
        <div class="btn-row"><button type="button" class="btn soft-aqua sm" data-action="side-session-retry">${ico('retry', 16)}<span>${esc(tr('side.retry', 'Retry', '再試行'))}</span></button></div>
      </div>`;
    }

    const parts = [];
    const events = Array.isArray(state.sideSessionEvents) ? state.sideSessionEvents : [];
    for (let i = 0; i < events.length; i++) {
      const ev = events[i];
      if (!ev) continue;
      if (ev.kind === 'user_message' || ev.kind === 'user_steer') {
        parts.push(`<div class="ss-msg ss-msg-user" data-ev-seq="${esc(ev.seq)}"><div class="ss-msg-bubble">${esc(ev.summary_text || '')}</div></div>`);
      } else if (ev.kind === 'assistant_message') {
        const bodyHTML = renderAssistantBodyHTML(ev);
        parts.push(`<div class="ss-msg ss-msg-assistant" data-ev-seq="${esc(ev.seq)}">
          ${bodyHTML}
          <div class="ss-msg-actions">
            <button type="button" class="btn ghost sm ss-quote-btn" data-action="side-session-quote-main" data-ev-seq="${esc(ev.seq)}" title="${esc(tr('chat.side_session_quote_main', 'Copy to main composer', 'メイン入力欄へコピー'))}">${ico('quote', 14)}<span>${esc(tr('chat.side_session_quote_main', 'Copy to main composer', 'メイン入力欄へコピー'))}</span></button>
          </div>
        </div>`);
      } else if (ev.kind === 'error') {
        parts.push(`<div class="ss-msg ss-msg-error" data-ev-seq="${esc(ev.seq)}"><div class="event-error">${esc(ev.summary_text || 'Side session error')}</div></div>`);
      }
    }

    const opt = state.sideSessionOptimistic[parentId];
    if (opt && opt.text) {
      parts.push(`<div class="ss-msg ss-msg-user is-sending"><div class="ss-msg-bubble">${esc(opt.text)}</div></div>`);
    }

    if (parts.length === 0 && !activeSideLiveTurn()) {
      parts.push(`<div class="ss-empty"><div class="sb-empty">${esc(tr('chat.side_session_empty', 'Ask about this session, its projects, flows, or swarms. Read-only — cannot edit files or run work.'))}</div></div>`);
    }

    return parts.join('');
  }
  function buildLiveTurnHTML(live) {
    if (!live) return '';
    const tools = Array.isArray(live.tools) ? live.tools : [];
    const thoughtText = live.thinking && live.thinking.text ? String(live.thinking.text) : '';
    const text = String(live.text || '');
    const isThinking = live.phase === 'thinking';
    const isStreaming = live.phase === 'streaming';
    const isStarting = !thoughtText && tools.length === 0 && !text;
    const elapsedSec = Math.max(0.1, (Date.now() - (live.startedAtMs || Date.now())) / 1000);
    const durLabel = typeof AceLab.formatDurationSec === 'function'
      ? AceLab.formatDurationSec(elapsedSec < 1 ? 0.1 : Math.floor(elapsedSec))
      : `${Math.max(1, Math.floor(elapsedSec))}s`;

    const headStateLabel = esc(isThinking
      ? tr('side.state_thinking', 'Thinking…', '思考中…')
      : (isStreaming
        ? tr('side.state_streaming', 'Streaming…', '出力中…')
        : tr('side.state_working', 'Working…', '作業中…')));
    const headHTML = `<div class="ss-live-head">
      <span class="ss-live-head-left"><i class="sdot purple pulse"></i><span>${esc(effectiveSideModelLabel())}</span></span>
      <span class="tabular">${headStateLabel} · ${esc(durLabel)}</span>
    </div>`;

    const startingHTML = isStarting
      ? `<div class="live-starting-row">${ico('spinner', 14, 'ico-spin')}<span>${esc(tr('side.starting_turn', 'Starting turn…', 'ターンを開始中…'))}</span></div>`
      : '';

    let thinkingHTML = '';
    if (thoughtText) {
      const thinkBody = typeof AceLab.renderMarkdown === 'function'
        ? AceLab.renderMarkdown(thoughtText, { isStreaming: isThinking, streamKey: `ss-think:${live.id}` })
        : esc(thoughtText);
      thinkingHTML = `<details class="ss-live-details"${isThinking && !text ? ' open' : ''}>
        <summary class="ss-live-summary">${ico('sparkles', 14)}<span>${esc(isThinking ? tr('side.state_thinking', 'Thinking…', '思考中…') : tr('side.thought', 'Thought', '思考'))}</span></summary>
        <div class="ss-live-thinking prose md-body">${thinkBody}</div>
      </details>`;
    }

    let toolsHTML = '';
    if (tools.length > 0) {
      if (typeof AceLab.renderToolTimelineHTML === 'function') {
        toolsHTML = AceLab.renderToolTimelineHTML(tools, `ss-${live.id}`, `ss-${live.id}`);
      } else {
        toolsHTML = `<div class="ss-live-thinking">${tools.map((t) => `${esc(t.name)} ${esc(t.target || '')}`).join('\n')}</div>`;
      }
    }

    const proseHTML = text
      ? `<div class="prose md-body">${AceLab.renderMarkdown(text, { isStreaming, streamKey: `ss:${live.id}` })}</div>`
      : '';

    return `${headHTML}${startingHTML}${thinkingHTML}${toolsHTML}${proseHTML}`;
  }

  function renderSideSessionHeaderAndComposerActions() {
    const head = el('ss-head');
    if (head) head.innerHTML = buildHeaderHTML();
    const actionsHost = el('ss-composer-actions');
    if (actionsHost) actionsHost.innerHTML = buildComposerActionsHTML();
  }

  function renderSideSessionLiveTurn() {
    ensureSideState();
    const host = el('ss-live-turn');
    if (!host) return;
    const live = activeSideLiveTurn();
    if (!live) {
      host.hidden = true;
      host.innerHTML = '';
      renderSideSessionHeaderAndComposerActions();
      return;
    }
    host.hidden = false;
    host.innerHTML = buildLiveTurnHTML(live);
    renderSideSessionHeaderAndComposerActions();
    scrollSideBodyToBottom(false);
  }

  function renderSideSessionMessagesOnly() {
    ensureSideState();
    const listHost = el('ss-messages-list');
    if (!listHost) {
      renderSideSessionDrawer();
      return;
    }
    listHost.innerHTML = buildMessagesHTML();
    renderSideSessionLiveTurn();
    scrollSideBodyToBottom(false);
  }

  function renderSideSessionDrawer() {
    ensureSideState();
    const drawer = el('side-session-drawer');
    const resizer = el('side-session-resizer');
    const toggleBtn = el('side-session-toggle-btn');

    if (toggleBtn) {
      toggleBtn.classList.toggle('active', Boolean(state.sideSessionOpen));
      if (typeof toggleBtn.setAttribute === 'function') {
        toggleBtn.setAttribute('aria-expanded', state.sideSessionOpen ? 'true' : 'false');
      }
    }
    if (resizer) {
      resizer.hidden = !state.sideSessionOpen;
    }
    if (!drawer) return;
    drawer.hidden = !state.sideSessionOpen;
    if (!state.sideSessionOpen) return;

    const parentId = activeParentSessionId();
    const existingInput = el('side-chat-in');
    const mountedParent = drawer.dataset ? (drawer.dataset.parentId || '') : '';
    const wantComposer = Boolean(parentId);
    const hasComposer = Boolean(existingInput);

    // Preserve #side-chat-in focus and unsent text when re-rendering for the same parent.
    if (el('ss-messages-list') && el('ss-live-turn') && mountedParent === (parentId || '') && hasComposer === wantComposer) {
      renderSideSessionHeaderAndComposerActions();
      renderSideSessionMessagesOnly();
      return;
    }

    if (drawer.dataset) {
      drawer.dataset.parentId = parentId || '';
    }

    const sendKey = (state.settings && state.settings.send_key) || 'enter';
    const placeholder = sendKey === 'ctrl_enter'
      ? tr('side.input_placeholder_ctrl', 'Ask a read-only question (Ctrl+Enter to send)…')
      : tr('chat.side_session_placeholder', 'Ask about this session…');
    const hintText = sendKey === 'ctrl_enter'
      ? tr('side.hint_ctrl', 'Ctrl+Enter to send · Read-only')
      : tr('side.hint_enter', 'Enter to send · Shift+Enter newline · Read-only');
    const savedDraft = getSideDraft(parentId);

    const composerHTML = wantComposer
      ? `<div class="ss-composer">
          <textarea id="side-chat-in" class="ss-input" rows="2" placeholder="${esc(placeholder)}" aria-label="${esc(tr('side.input_aria', 'Side session message input'))}">${esc(savedDraft)}</textarea>
          <div class="ss-composer-actions">
            <span class="ss-composer-hint">${esc(hintText)}</span>
            <div class="btn-row" id="ss-composer-actions">${buildComposerActionsHTML()}</div>
          </div>
        </div>`
      : '';

    drawer.innerHTML = `<div class="fv-head ss-head" id="ss-head">${buildHeaderHTML()}</div>
      <div class="ss-body" id="ss-messages-body">
        <div class="ss-messages-list" id="ss-messages-list">${buildMessagesHTML()}</div>
        <div id="ss-live-turn" class="ss-live-turn" hidden></div>
      </div>
      ${composerHTML}`;

    renderSideSessionLiveTurn();
    scrollSideBodyToBottom(true);
  }

  function applySideSessionPayload(parentId, data) {
    ensureSideState();
    state.sideSessionParentId = parentId;
    state.sideSessionConfiguredSlot = (data && data.configured_slot) || state.sideSessionConfiguredSlot || null;
    if (data && data.exists && data.session) {
      const side = data.session;
      state.sideSession = side;
      state.sideSessionId = side.id;
      const incoming = Array.isArray(data.events) ? data.events.slice() : [];
      state.sideSessionEvents = incoming;
      const opt = state.sideSessionOptimistic[parentId];
      if (opt && incoming.some((e) => e && e.kind === 'user_message' && String(e.summary_text || '').trim() === String(opt.text || '').trim())) {
        delete state.sideSessionOptimistic[parentId];
      }
      if (data.active_turn) {
        if (typeof AceLab.hydrateActiveTurn === 'function') {
          AceLab.hydrateActiveTurn(side.id, data.active_turn);
        }
      } else if (side.attention_state !== 'running' && state.liveTurns && state.liveTurns[side.id] && !state.sideSessionSending) {
        delete state.liveTurns[side.id];
      }
    } else {
      const oldId = state.sideSessionId;
      if (oldId && state.liveTurns) delete state.liveTurns[oldId];
      state.sideSession = null;
      state.sideSessionId = null;
      state.sideSessionEvents = [];
    }
  }

  async function loadSideSessionForParent(parentId, opts) {
    ensureSideState();
    const pid = parentId ? String(parentId) : null;
    if (!pid) {
      syncSideSessionOnParentChange(null);
      return null;
    }
    const silent = Boolean(opts && opts.silent);
    const seq = ++state.sideSessionLoadSeq;
    state.sideSessionParentId = pid;
    state.sideSessionError = '';
    if (!silent) {
      state.sideSessionLoading = true;
      renderSideSessionDrawer();
    }
    try {
      const data = await apiFetch(`/api/v1/sessions/${encodeURIComponent(pid)}/side-session`);
      if (seq !== state.sideSessionLoadSeq || activeParentSessionId() !== pid) return null;
      state.sideSessionLoading = false;
      state.sideSessionError = '';
      applySideSessionPayload(pid, data);
      renderSideSessionDrawer();
      return data;
    } catch (err) {
      if (seq !== state.sideSessionLoadSeq || activeParentSessionId() !== pid) return null;
      state.sideSessionLoading = false;
      state.sideSessionError = (err && err.message) || 'Failed to load side session';
      renderSideSessionDrawer();
      return null;
    }
  }
  function refreshSideSession() {
    ensureSideState();
    const pid = activeParentSessionId();
    if (!state.sideSessionOpen || !pid) return Promise.resolve(null);
    return loadSideSessionForParent(pid, { silent: true });
  }

  async function ensureSideSessionAndSend(rawText) {
    ensureSideState();
    const parentId = activeParentSessionId();
    const text = String(rawText || '').trim();
    if (!parentId || !text) return;
    if (isSideBusy() || isSideResetting(parentId)) return;

    const sendSeq = Number(state.sideSessionSendSeq || 0) + 1;
    state.sideSessionSendSeq = sendSeq;
    state.sideSessionLoadSeq = Number(state.sideSessionLoadSeq || 0) + 1;
    let sideId = state.sideSessionId || null;

    const inp = el('side-chat-in');
    if (inp) inp.value = '';
    setSideDraft(parentId, '');

    state.sideSessionLoading = false;
    state.sideSessionError = '';
    state.sideSessionSending = true;
    state.sideSessionOptimistic[parentId] = { text, createdAt: Date.now(), sendSeq };
    renderSideSessionMessagesOnly();
    scrollSideBodyToBottom(true);

    const isStillCurrentSend = () => (
      activeParentSessionId() === parentId &&
      state.sideSessionSendSeq === sendSeq
    );
    const cleanupOptimisticIfOwned = () => {
      const opt = state.sideSessionOptimistic[parentId];
      if (opt && opt.sendSeq === sendSeq) {
        delete state.sideSessionOptimistic[parentId];
      }
    };

    try {
      if (!sideId) {
        const created = await apiFetch(`/api/v1/sessions/${encodeURIComponent(parentId)}/side-session`, {
          method: 'POST',
          json: {}
        });
        if (!isStillCurrentSend()) {
          cleanupOptimisticIfOwned();
          return;
        }
        state.sideSessionLoadSeq = Number(state.sideSessionLoadSeq || 0) + 1;
        applySideSessionPayload(parentId, created);
        sideId = state.sideSessionId || null;
      }
      if (!sideId) {
        throw new Error('Failed to initialize side session');
      }

      if (state.sideSession && state.sideSession.id === sideId) {
        state.sideSession.attention_state = 'running';
      }
      if (state.liveTurns && !state.liveTurns[sideId]) {
        const nextTurn = Number((state.sideSession && state.sideSession.turn_count) || 0) + 1;
        const liveTurn = typeof AceLab.createLiveTurnState === 'function'
          ? AceLab.createLiveTurnState(sideId, nextTurn, Date.now(), 0, { hydratedBase: false })
          : {
              id: `live-${sideId}-${nextTurn}`,
              sessionID: sideId,
              turnSeq: nextTurn,
              phase: 'starting',
              startedAtMs: Date.now(),
              lastUpdateSeq: 0,
              thinking: { text: '', durationSec: 0, expanded: false },
              steps: [],
              tools: [],
              text: ''
            };
        liveTurn._sideSendSeq = sendSeq;
        state.liveTurns[sideId] = liveTurn;
      }
      renderSideSessionMessagesOnly();
      scrollSideBodyToBottom(true);

      await apiFetch(`/api/v1/sessions/${encodeURIComponent(sideId)}/messages`, {
        method: 'POST',
        json: {
          content: text,
          delivery: 'send',
          mode: 'ask_plan'
        }
      });
      if (isStillCurrentSend()) {
        state.sideSessionSending = false;
        renderSideSessionHeaderAndComposerActions();
        loadSideSessionForParent(parentId, { silent: true }).catch(() => {});
      } else {
        cleanupOptimisticIfOwned();
      }
    } catch (err) {
      cleanupOptimisticIfOwned();
      if (sideId && state.liveTurns && state.liveTurns[sideId]) {
        const live = state.liveTurns[sideId];
        if (isStillCurrentSend() || state.sideSessionId !== sideId || live._sideSendSeq === sendSeq) {
          delete state.liveTurns[sideId];
        }
      }
      if (isStillCurrentSend()) {
        state.sideSessionSending = false;
        if (state.sideSession && state.sideSession.id === sideId) {
          state.sideSession.attention_state = 'idle';
        }
        const curInp = el('side-chat-in');
        if (curInp && !curInp.value.trim()) {
          curInp.value = text;
          setSideDraft(parentId, text);
        }
        showToast((err && err.message) || 'Failed to send side session message', true);
        renderSideSessionMessagesOnly();
      }
    } finally {
      if (isStillCurrentSend() && state.sideSessionSending) {
        state.sideSessionSending = false;
        renderSideSessionHeaderAndComposerActions();
      }
    }
  }

  async function resetSideSession() {
    ensureSideState();
    const parentId = activeParentSessionId();
    if (!parentId || isSideBusy() || isSideResetting(parentId)) return;
    const oldSideId = state.sideSessionId;
    sideSessionResetInFlight.add(parentId);
    state.sideSessionResetting = true;
    state.sideSessionLoadSeq = Number(state.sideSessionLoadSeq || 0) + 1;
    state.sideSessionLoading = false;
    renderSideSessionHeaderAndComposerActions();
    try {
      const data = await apiFetch(`/api/v1/sessions/${encodeURIComponent(parentId)}/side-session`, {
        method: 'POST',
        json: { reset: true }
      });
      if (oldSideId && state.liveTurns) {
        delete state.liveTurns[oldSideId];
      }
      delete state.sideSessionOptimistic[parentId];
      if (activeParentSessionId() !== parentId) return;
      state.sideSessionLoadSeq = Number(state.sideSessionLoadSeq || 0) + 1;
      applySideSessionPayload(parentId, data);
      state.sideSessionLoading = false;
      state.sideSessionError = '';
      renderSideSessionDrawer();
      showToast(tr('side.reset_toast', 'Side session reset'));
    } catch (err) {
      if (activeParentSessionId() === parentId) {
        showToast((err && err.message) || 'Failed to reset side session', true);
      }
    } finally {
      sideSessionResetInFlight.delete(parentId);
      state.sideSessionResetting = isSideResetting();
      if (activeParentSessionId() === parentId) {
        renderSideSessionHeaderAndComposerActions();
      }
    }
  }

  async function stopSideSession() {
    ensureSideState();
    const parentId = activeParentSessionId();
    const sideId = state.sideSessionId;
    if (!sideId) return;
    try {
      await apiFetch(`/api/v1/sessions/${encodeURIComponent(sideId)}/stop`, {
        method: 'POST',
        json: {}
      });
      if (state.liveTurns) {
        delete state.liveTurns[sideId];
      }
      if (activeParentSessionId() === parentId && state.sideSessionId === sideId) {
        state.sideSessionSending = false;
        if (state.sideSession && state.sideSession.id === sideId) {
          state.sideSession.attention_state = 'idle';
        }
        renderSideSessionMessagesOnly();
      }
      showToast(tr('side.stopped_toast', 'Side session stopped'));
    } catch (err) {
      showToast((err && err.message) || 'Failed to stop side session', true);
    }
  }

  function pushSideRoute(opts, mode) {
    const options = opts && typeof opts === 'object' ? opts : {};
    if (options.fromPopState) return;
    const closing = mode === 'close' || mode === 'replace';
    try {
      if (closing && typeof AceLab.closeOverlayRoute === 'function') {
        AceLab.closeOverlayRoute('side', options);
        return;
      }
      if (!closing && typeof AceLab.pushOverlayRoute === 'function') {
        AceLab.pushOverlayRoute('side', options);
        return;
      }
      if (typeof AceLab.syncRoute === 'function') {
        if (closing) AceLab.syncRoute({ replace: true });
        else AceLab.syncRoute({ push: true });
      }
    } catch (err) {
      // Ignore history restrictions in headless environments.
    }
  }

  function openSideSession(opts) {
    ensureSideState();
    state.sideSessionOpen = true;
    if (state.filePanelOpen) {
      state.filePanelOpen = false;
      if (typeof AceLab.renderFileDrawer === 'function') {
        AceLab.renderFileDrawer();
      }
    }
    renderSideSessionDrawer();
    const parentId = activeParentSessionId();
    if (parentId) {
      const silent = Boolean(state.sideSessionParentId === parentId && (state.sideSessionId || state.sideSessionConfiguredSlot));
      loadSideSessionForParent(parentId, { silent }).catch(() => {});
    }
    pushSideRoute(opts);
  }

  function closeSideSession(opts) {
    ensureSideState();
    const wasOpen = Boolean(state.sideSessionOpen);
    state.sideSessionOpen = false;
    renderSideSessionDrawer();
    if (wasOpen) pushSideRoute(opts, 'close');
  }

  function toggleSideSession(opts) {
    ensureSideState();
    if (state.sideSessionOpen) {
      closeSideSession(opts);
    } else {
      openSideSession(opts);
    }
  }
  function syncSideSessionOnParentChange(newParentId) {
    ensureSideState();
    const pid = newParentId ? String(newParentId) : null;
    if (pid === state.sideSessionParentId) {
      if (state.sideSessionOpen && pid) {
        loadSideSessionForParent(pid, { silent: true }).catch(() => {});
      } else {
        renderSideSessionDrawer();
      }
      return;
    }

    const oldSideId = state.sideSessionId;
    if (oldSideId && state.liveTurns) {
      delete state.liveTurns[oldSideId];
    }
    state.sideSessionLoadSeq = Number(state.sideSessionLoadSeq || 0) + 1;
    state.sideSessionSendSeq = Number(state.sideSessionSendSeq || 0) + 1;
    state.sideSessionParentId = pid;
    state.sideSessionId = null;
    state.sideSession = null;
    state.sideSessionEvents = [];
    state.sideSessionError = '';
    state.sideSessionLoading = false;
    state.sideSessionSending = false;
    state.sideSessionResetting = isSideResetting(pid);

    if (state.sideSessionOpen && pid) {
      loadSideSessionForParent(pid).catch(() => {});
    } else {
      renderSideSessionDrawer();
    }
  }

  function handleSideSessionEvent(raw) {
    ensureSideState();
    if (!raw || !state.sideSessionId || raw.session_id !== state.sideSessionId) return;
    const kind = raw.kind || '';
    const summary = raw.summary !== undefined ? raw.summary : (raw.summary_text || '');
    const payload = raw.payload !== undefined ? raw.payload : (raw.payload_json || '');
    const parentId = activeParentSessionId();

    if (kind === 'user_message' && parentId && state.sideSessionOptimistic[parentId]) {
      const opt = state.sideSessionOptimistic[parentId];
      if (!opt.text || String(opt.text).trim() === String(summary || '').trim()) {
        delete state.sideSessionOptimistic[parentId];
      }
    }

    if (kind === 'assistant_message' || kind === 'error') {
      if (state.liveTurns && state.liveTurns[state.sideSessionId]) {
        delete state.liveTurns[state.sideSessionId];
      }
      state.sideSessionSending = false;
      if (state.sideSession && state.sideSession.id === state.sideSessionId) {
        state.sideSession.attention_state = kind === 'error' ? 'errored' : 'idle';
      }
    } else if (kind === 'state_delta') {
      let parsed = null;
      if (payload && typeof payload === 'object') {
        parsed = payload;
      } else if (typeof payload === 'string' && payload.trim().startsWith('{')) {
        try { parsed = JSON.parse(payload); } catch (_err) { parsed = null; }
      }
      const attn = parsed && parsed.attention_state ? String(parsed.attention_state) : '';
      if (parsed && (parsed.stopped === true || attn === 'idle' || attn === 'errored')) {
        if (state.liveTurns && state.liveTurns[state.sideSessionId]) {
          delete state.liveTurns[state.sideSessionId];
        }
        state.sideSessionSending = false;
        if (state.sideSession && state.sideSession.id === state.sideSessionId) {
          state.sideSession.attention_state = attn || 'idle';
        }
      }
    }

    if (typeof raw.seq === 'number' && raw.seq > 0) {
      if (!state.sideSessionEvents.some((e) => e && e.seq === raw.seq)) {
        state.sideSessionEvents.push({
          seq: raw.seq,
          session_id: raw.session_id,
          turn_seq: raw.turn_seq || 0,
          layer: raw.layer || 1,
          kind,
          summary_text: summary,
          payload_json: payload,
          created_at: raw.created_at || 0
        });
        state.sideSessionEvents.sort((a, b) => (a.seq || 0) - (b.seq || 0));
      }
    }

    if (state.sideSessionOpen) {
      renderSideSessionMessagesOnly();
    }
  }

  function quoteSideMessageToMain(evSeq) {
    ensureSideState();
    const seqNum = Number(evSeq);
    const ev = (state.sideSessionEvents || []).find((e) => e && Number(e.seq) === seqNum);
    const text = ev ? String(ev.summary_text || '').trim() : '';
    if (!text) return;
    const mainIn = el('chat-in');
    if (!mainIn) {
      if (typeof AceLab.copyTextToClipboard === 'function') {
        AceLab.copyTextToClipboard(text, 'Copied side session message');
      }
      return;
    }
    const existing = String(mainIn.value || '');
    mainIn.value = existing.trim() ? `${existing.trimEnd()}\n\n${text}` : text;
    if (typeof AceLab.resizeTextarea === 'function') AceLab.resizeTextarea();
    if (typeof AceLab.syncActiveComposerToState === 'function') AceLab.syncActiveComposerToState();
    if (typeof AceLab.renderComposerActions === 'function') AceLab.renderComposerActions();
    if (typeof mainIn.focus === 'function') mainIn.focus();
    showToast(tr('chat.side_session_quoted_toast', 'Copied to main composer'));
  }
  function initSideSessionResizer() {
    const handle = el('side-session-resizer');
    const panel = el('side-session-drawer');
    if (!handle || !panel) return;

    const minW = 280;
    const getMax = () => Math.max(320, Math.floor((window.innerWidth || 1280) * 0.70));
    const readStored = () => {
      try {
        const raw = localStorage.getItem(SIDE_SESSION_W_KEY);
        const v = Number(raw);
        if (Number.isFinite(v) && v >= minW) return Math.min(getMax(), Math.round(v));
      } catch (_err) { /* ignore */ }
      return DEFAULT_SIDE_SESSION_W;
    };
    const writeStored = (w) => {
      try { localStorage.setItem(SIDE_SESSION_W_KEY, String(Math.round(w))); } catch (_err) { /* ignore */ }
    };
    const applyW = (w, persist) => {
      const clamped = Math.max(minW, Math.min(getMax(), Math.round(w)));
      panel.style.width = `${clamped}px`;
      if (persist) writeStored(clamped);
    };

    const initialW = readStored();
    panel.style.width = `${initialW}px`;

    let dragging = false;
    let startX = 0;
    let startW = initialW;

    const endDrag = () => {
      if (!dragging) return;
      dragging = false;
      handle.classList.remove('dragging');
      if (document.body && document.body.classList) {
        document.body.classList.remove('is-resizing');
      }
      writeStored(parseFloat(panel.style.width) || DEFAULT_SIDE_SESSION_W);
    };

    handle.addEventListener('pointerdown', (evt) => {
      if (typeof isPhoneViewport === 'function' && isPhoneViewport()) return;
      if (evt.button !== undefined && evt.button !== 0) return;
      if (typeof evt.preventDefault === 'function') evt.preventDefault();
      dragging = true;
      startX = evt.clientX || 0;
      const rect = typeof panel.getBoundingClientRect === 'function' ? panel.getBoundingClientRect() : { width: DEFAULT_SIDE_SESSION_W };
      startW = rect.width || parseFloat(panel.style.width) || DEFAULT_SIDE_SESSION_W;
      handle.classList.add('dragging');
      if (document.body && document.body.classList) {
        document.body.classList.add('is-resizing');
      }
      if (typeof handle.setPointerCapture === 'function' && evt.pointerId !== undefined) {
        try { handle.setPointerCapture(evt.pointerId); } catch (_err) { /* ignore */ }
      }
    });
    handle.addEventListener('pointermove', (evt) => {
      if (!dragging) return;
      const dx = (evt.clientX || 0) - startX;
      applyW(startW - dx, false);
    });
    handle.addEventListener('pointerup', endDrag);
    handle.addEventListener('pointercancel', endDrag);
    handle.addEventListener('dblclick', () => {
      applyW(DEFAULT_SIDE_SESSION_W, true);
      showToast(`Reset side session width to ${DEFAULT_SIDE_SESSION_W}px`);
    });
  }

  document.addEventListener('click', (evt) => {
    /** @type {HTMLElement | null} */
    const target = /** @type {any} */ (evt && evt.target);
    if (!state.sideSessionOpen || !target || typeof target.closest !== 'function') return;
    if (!target.closest('#side-session-drawer')) return;
    /** @type {HTMLElement | null} */
    const actEl = /** @type {any} */ (target.closest('[data-action]'));
    const act = actEl && actEl.dataset ? actEl.dataset.action : '';
    if (
      act === 'toggle-trace' ||
      act === 'toggle-tool' ||
      act === 'toggle-tool-group' ||
      act === 'toggle-thinking' ||
      act === 'toggle-trace-output'
    ) {
      Promise.resolve().then(() => {
        if (state.sideSessionOpen) renderSideSessionMessagesOnly();
      });
    }
  });

  document.addEventListener('input', (evt) => {
    /** @type {HTMLTextAreaElement | null} */
    const target = /** @type {any} */ (evt && evt.target);
    if (!target || target.id !== 'side-chat-in') return;
    const parentId = activeParentSessionId();
    if (parentId) {
      setSideDraft(parentId, target.value);
    }
    const actionsHost = el('ss-composer-actions');
    if (actionsHost) {
      actionsHost.innerHTML = buildComposerActionsHTML();
    }
  });

  document.addEventListener('keydown', (evt) => {
    /** @type {HTMLTextAreaElement | null} */
    const target = /** @type {any} */ (evt && evt.target);
    if (!target || target.id !== 'side-chat-in') return;
    if (evt.isComposing || evt.keyCode === 229) return;
    if (evt.key !== 'Enter') return;
    if (typeof isPhoneViewport === 'function' && isPhoneViewport()) return;
    const sendKey = (state.settings && state.settings.send_key) || 'enter';
    const shouldSend = sendKey === 'ctrl_enter'
      ? Boolean((evt.ctrlKey || evt.metaKey) && !evt.altKey)
      : Boolean(!evt.shiftKey && !evt.altKey);
    if (!shouldSend) return;
    if (typeof evt.preventDefault === 'function') evt.preventDefault();
    if (!isSideBusy() && !isSideResetting(activeParentSessionId())) {
      ensureSideSessionAndSend(target.value);
    }
  });

  AceLab.registerActions({
    'toggle-side-session': () => {
      toggleSideSession();
    },
    'close-side-session': () => {
      closeSideSession();
    },
    'side-session-send': () => {
      const inp = el('side-chat-in');
      if (inp) ensureSideSessionAndSend(inp.value);
    },
    'side-session-stop': () => {
      stopSideSession();
    },
    'side-session-reset': () => {
      resetSideSession();
    },
    'side-session-retry': () => {
      const parentId = activeParentSessionId();
      if (parentId) loadSideSessionForParent(parentId);
    },
    'side-session-open-settings': () => {
      if (typeof AceLab.switchView === 'function') {
        AceLab.switchView('settings', { section: 'models' });
      }
    },
    'side-session-quote-main': (target) => {
      const seq = target && target.dataset ? target.dataset.evSeq : '';
      if (seq) quoteSideMessageToMain(seq);
    }
  });

  Object.assign(AceLab, {
    renderSideSessionDrawer,
    renderSideSessionMessagesOnly,
    renderSideSessionLiveTurn,
    loadSideSessionForParent,
    refreshSideSession,
    ensureSideSessionAndSend,
    resetSideSession,
    stopSideSession,
    openSideSession,
    closeSideSession,
    toggleSideSession,
    syncSideSessionOnParentChange,
    handleSideSessionEvent,
    initSideSessionResizer
  });
})();
