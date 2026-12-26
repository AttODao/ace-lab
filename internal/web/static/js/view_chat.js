'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});
  const {
    state, el, esc, monogramHTML, normalizeSHA256, shortHash, showToast, apiFetch,
    activeSessionObj, isSessionBusy, activeMode, activeUnattended, activeModelID,
    activeEngineID, activeHeaderProject, engineSupportsSteer, availableModelChoices,
    isPhoneViewport, formatElapsed
  } = AceLab;

  function renderHeader() {
    const proj = activeHeaderProject();
    const hdrBtn = el('hdr-proj-btn');
    if (hdrBtn) {
      const extra = proj.linkedCount > 0 ? `+${proj.linkedCount} ▾` : '▾';
      hdrBtn.innerHTML = `${monogramHTML(proj.monogram, proj.accent_token)}<strong class="hdr-proj-name">${esc(proj.display_name)}</strong><span class="hdr-proj-meta" aria-hidden="true">${esc(extra)}</span>`;
    }
    const hdrTitle = el('hdr-title');
    if (hdrTitle) {
      if (state.draft) {
        hdrTitle.textContent = state.draft.title || 'New draft';
      } else if (state.currentSession) {
        hdrTitle.textContent = state.currentSession.title;
      } else {
        hdrTitle.textContent = 'Select or create a session';
      }
    }
  }

  function renderLockAndUnattended() {
    const lockBanner = el('lock-banner');
    const sess = activeSessionObj();
    if (lockBanner) {
      const locked = Boolean(sess && (sess.consecutive_gate_failures >= 3 || sess.attention_state === 'blocked'));
      lockBanner.hidden = !locked;
      if (locked) {
        const desc = el('lock-banner-desc');
        if (desc) {
          const strikes = sess.consecutive_gate_failures || 0;
          desc.textContent = sess.attention_summary
            ? `${sess.attention_summary} (strikes: ${strikes}). Provide guidance to unlock.`
            : `Editing is locked (strikes: ${strikes}). Provide guidance to unlock.`;
        }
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
        const rowsHTML = decisions.length
          ? decisions.slice(-5).map((d) => `<div>• <strong>${esc(d.topic || 'Decision')}:</strong> ${esc(d.decision || '')}${d.rationale ? ` (${esc(d.rationale)})` : ''}</div>`).join('')
          : `<div>Reversible decisions will be logged here automatically.</div>`;
        const rewindBtn = sess && state.checkpoints.length
          ? `<button type="button" class="btn" data-action="open-rewind">↺ Rewind</button>`
          : '';
        unattCard.innerHTML = `<div class="unattended-head"><span class="unattended-title">🌙 UNATTENDED DECISIONS (${decisions.length})</span>${rewindBtn}</div>${rowsHTML}`;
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
      card.innerHTML = '';
      return;
    }
    const nodes = Array.isArray(run.nodes) ? run.nodes : [];
    const failedNode = nodes.find((n) => AceLab.isFlowNodeFailed(n) && n.resolution_state === 'unresolved');
    const doneCount = nodes.filter((n) => n.status === 'done').length;
    card.hidden = false;
    card.classList.toggle('has-fail', Boolean(failedNode));

    const stepsHTML = nodes.map((n) => {
      if (n.status === 'done') return `<span class="step-done">✓ ${esc(n.title)}</span>`;
      if (n.status === 'running') return `<span class="step-running">● ${esc(n.title)}</span>`;
      if (AceLab.isFlowNodeFailed(n)) return `<span class="step-failed">✕ ${esc(n.title)}</span>`;
      return `<span>○ ${esc(n.title)}</span>`;
    }).join(' → ');

    const failActions = failedNode
      ? `<button type="button" class="btn soft-warn" data-action="flow-inline-retry" data-run-id="${esc(run.id)}" data-node-id="${esc(failedNode.id)}">↻ Retry</button>
         <button type="button" class="btn soft-ok" data-action="flow-inline-ack" data-run-id="${esc(run.id)}" data-node-id="${esc(failedNode.id)}">✓ Ack</button>`
      : '';
    const cancelAction = run.status === 'running' || run.status === 'queued'
      ? `<button type="button" class="btn soft-red" data-action="flow-inline-cancel" data-run-id="${esc(run.id)}">■ Cancel</button>`
      : '';

    const failLabel = failedNode && failedNode.status === 'infra_error' ? 'INFRA ERROR' : 'FAILED';
    const titleText = failedNode
      ? `⎇ FLOW WAVE ${run.current_wave}/${run.total_waves} · ${failLabel}`
      : `⎇ FLOW WAVE ${run.current_wave}/${run.total_waves} · ${doneCount}/${nodes.length}`;

    card.innerHTML = `<div class="inline-flow-head">
      <span class="inline-flow-title">${esc(titleText)}</span>
      <div class="btn-row">${failActions}${cancelAction}<button type="button" class="btn" data-action="open-flow" data-run-id="${esc(run.id)}">Canvas ↗</button></div>
    </div><div class="flow-steps">${stepsHTML}</div>`;
  }

  function renderTimeline() {
    const host = el('timeline-host');
    if (!host) return;
    if (state.draft) {
      const proj = activeHeaderProject();
      const note = proj.primary_project_id
        ? `Draft scoped to ${proj.display_name}. Sending the first message creates the session and allocates its workspace.`
        : 'Draft projectless [GN] General chat. Sending the first message creates an isolated scratch workspace; promote it to any project later.';
      host.innerHTML = `<div class="draft-empty">
        <div class="draft-empty-title">${monogramHTML(proj.monogram, proj.accent_token)}<span>${esc(proj.display_name)} (Lazy draft)</span></div>
        <div class="draft-empty-sub">${esc(note)}</div>
      </div>`;
      return;
    }
    if (!state.currentSession) {
      host.innerHTML = `<div class="draft-empty">
        <div class="draft-empty-title">No session selected</div>
        <div class="draft-empty-sub">Pick a session from the sidebar or click + New to start a General or project-scoped chat.</div>
      </div>`;
      return;
    }

    const parts = [];
    for (const ev of state.events) {
      if (ev.kind === 'handoff_card' && state.handoffCard) {
        continue;
      }
      if (ev.kind === 'user_message' || ev.kind === 'user_steer') {
        const prefix = ev.kind === 'user_steer' ? '[Steer] ' : '';
        parts.push(`<div class="turn-user">${esc(prefix + ev.summary_text)}</div>`);
      } else if (ev.kind === 'assistant_message') {
        const meta = `${state.currentSession.role_id || 'agent'} · ${state.currentSession.model_id || ''}`;
        const rendered = typeof AceLab.renderMarkdown === 'function'
          ? AceLab.renderMarkdown(ev.summary_text)
          : esc(ev.summary_text);
        parts.push(`<div class="turn-ai">
          <div class="meta-line"><span><i class="sdot aqua"></i> ${esc(meta)}</span><span>turn ${ev.turn_seq || 0}</span></div>
          <div class="prose md-body">${rendered}</div>
        </div>`);
      } else if (ev.kind === 'error') {
        parts.push(`<div class="event-error">${esc(ev.summary_text)}</div>`);
      } else if (ev.kind === 'probe_result') {
        const ok = String(ev.summary_text || '').toLowerCase().includes('passed');
        parts.push(`<div class="${ok ? 'event-probe-ok' : 'event-error'}">${esc(ev.summary_text)}</div>`);
      } else if (ev.kind === 'handoff_reply') {
        parts.push(`<div class="turn-user">${esc(ev.summary_text)}</div>`);
      } else {
        parts.push(`<div class="event-delta">${esc(ev.summary_text)}</div>`);
      }
    }

    if (state.promptQueue && state.promptQueue.length > 0) {
      for (const pq of state.promptQueue) {
        parts.push(`<div class="turn-user">[Queued] ${esc(pq.content)}</div>`);
      }
    }

    host.innerHTML = parts.join('');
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
      banner.innerHTML = `<i class="sdot orange"></i><span><strong>exec</strong> running (${elapsed} elapsed · 0 ACP held)</span>`;
    };
    banner.hidden = false;
    draw();
    if (!state.waitingTimer) {
      state.waitingTimer = setInterval(draw, 1000);
    }
  }

  function renderAttachmentStrip() {
    const strip = el('attachment-strip');
    if (!strip) return;
    if (!state.attachments.length) {
      strip.hidden = true;
      strip.innerHTML = '';
      return;
    }
    strip.hidden = false;
    strip.innerHTML = state.attachments.map((att, idx) =>
      `<span class="att-chip"><span>${esc(att.label || shortHash(att.sha256))}</span><button type="button" class="att-chip-rm" data-action="rm-att" data-idx="${idx}" aria-label="Remove attachment">×</button></span>`
    ).join('');
  }

  function renderComposerActions() {
    const inp = el('chat-in');
    const hasText = Boolean(inp && inp.value.trim().length > 0);
    const deskBtns = el('state-action-btns');
    const phoneBtns = el('phone-state-btns');
    const strip = el('phone-meta-strip');
    const pmChip = el('phone-meta-chip');
    const unattPill = el('unatt-pill');
    const modelBtn = el('model-btn');
    const askBtn = el('mode-ask');
    const actBtn = el('mode-act');

    const mode = activeMode();
    const unatt = activeUnattended();
    const modelLabel = activeModelID();
    const defaultModel = state.defaultRoleModel ? state.defaultRoleModel.model_id : modelLabel;
    const isNonDefault = mode !== 'act' || modelLabel !== defaultModel || unatt;
    const sess = activeSessionObj();
    const proj = activeHeaderProject();
    const running = isSessionBusy(sess);
    const canSteer = engineSupportsSteer(activeEngineID());

    if (askBtn) askBtn.className = 'mode-btn' + (mode === 'ask_plan' ? ' active-ask' : '');
    if (actBtn) actBtn.className = 'mode-btn' + (mode === 'act' ? ' active-act' : '');
    if (modelBtn) modelBtn.textContent = `${modelLabel} ▾`;
    if (unattPill) unattPill.hidden = !unatt;

    if (strip && pmChip) {
      strip.classList.toggle('show', isNonDefault);
      const dotTone = mode === 'ask_plan' ? 'blue' : (unatt ? 'purple' : 'aqua');
      const modeText = mode === 'ask_plan' ? 'Ask' : 'Act';
      const unattText = unatt ? ' · 🌙 Auto' : '';
      pmChip.innerHTML = `<i class="sdot ${dotTone}"></i><span>${esc(modeText + unattText + ' · ' + modelLabel + ' ▾')}</span>`;
    }

    if (!deskBtns || !phoneBtns) return;

    if (!running) {
      deskBtns.innerHTML = `<button type="button" class="btn primary" data-action="send-msg" data-delivery="send">Send</button>`;
      phoneBtns.innerHTML = `<button type="button" class="phone-icon-btn primary" data-action="send-msg" data-delivery="send" aria-label="Send">↑</button>`;
      return;
    }

    const stopLabel = `■ Stop ${proj.monogram}`;
    if (!hasText) {
      deskBtns.innerHTML = `<button type="button" class="btn soft-red" data-action="stop-session">${esc(stopLabel)}</button>`;
      phoneBtns.innerHTML = `<button type="button" class="phone-icon-btn soft-red" data-action="stop-session" aria-label="Stop ${esc(proj.monogram)}">■</button>`;
      return;
    }

    if (canSteer) {
      deskBtns.innerHTML = `
        <div class="split-wrap">
          <button type="button" class="btn soft-aqua" data-action="send-msg" data-delivery="steer">⚡ Steer</button>
          <button type="button" class="btn soft-aqua" data-action="toggle-split" aria-label="More send options">▾</button>
          <div class="split-pop" id="split-pop">
            <button type="button" class="btn ghost" data-action="send-msg" data-delivery="queue">+ Queue (Next)</button>
          </div>
        </div>
        <button type="button" class="btn soft-red" data-action="stop-session">${esc(stopLabel)}</button>`;
      phoneBtns.innerHTML = `
        <button type="button" class="phone-icon-btn soft-aqua" data-action="send-msg" data-delivery="steer" aria-label="Steer">⚡</button>
        <button type="button" class="phone-icon-btn soft-red" data-action="stop-session" aria-label="Stop ${esc(proj.monogram)}">■</button>`;
    } else {
      deskBtns.innerHTML = `
        <button type="button" class="btn soft-aqua" data-action="send-msg" data-delivery="queue">+ Queue (Next)</button>
        <button type="button" class="btn soft-red" data-action="stop-session">${esc(stopLabel)}</button>`;
      phoneBtns.innerHTML = `
        <button type="button" class="phone-icon-btn soft-aqua" data-action="send-msg" data-delivery="queue" aria-label="Queue Next">+</button>
        <button type="button" class="phone-icon-btn soft-red" data-action="stop-session" aria-label="Stop ${esc(proj.monogram)}">■</button>`;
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
    renderAttachmentStrip();
    renderComposerActions();
  }

  async function sendComposerMessage(delivery) {
    const inp = el('chat-in');
    if (!inp) return;
    const text = inp.value.trim();
    if (!text) return;

    const attHashes = state.attachments.map((a) => a.sha256).filter(Boolean);
    inp.value = '';
    resizeTextarea();
    renderComposerActions();

    try {
      if (state.draft) {
        const draft = state.draft;
        const basePayload = {
          primary_project_id: draft.primary_project_id,
          linked_project_ids: draft.linked_project_ids || [],
          title: text.slice(0, 60),
          mode: state.draftMode,
          unattended_mode: state.draftUnattended,
          role_id: draft.role_id || 'implementer'
        };
        if (attHashes.length === 0) {
          basePayload.initial_message = text;
          const created = await apiFetch('/api/v1/sessions', { method: 'POST', json: basePayload });
          state.draft = null;
          state.currentSessionId = created.id;
          state.currentSession = created;
          await AceLab.loadBootstrap(true);
          await AceLab.selectSession(created.id);
        } else {
          const created = await apiFetch('/api/v1/sessions', { method: 'POST', json: basePayload });
          state.draft = null;
          state.currentSessionId = created.id;
          state.currentSession = created;
          await apiFetch(`/api/v1/sessions/${encodeURIComponent(created.id)}/messages`, {
            method: 'POST',
            json: {
              content: text,
              delivery: 'send',
              mode: state.draftMode,
              unattended_mode: state.draftUnattended,
              attachment_hashes: attHashes
            }
          });
          state.attachments = [];
          await AceLab.loadBootstrap(true);
          await AceLab.selectSession(created.id);
        }
        return;
      }

      if (!state.currentSessionId) return;
      const res = await apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}/messages`, {
        method: 'POST',
        json: {
          content: text,
          delivery: delivery || 'send',
          attachment_hashes: attHashes
        }
      });
      state.attachments = [];
      renderAttachmentStrip();
      if (res && res.downgraded_from === 'steer') {
        showToast('Engine queued prompt for next turn');
      } else if (res && res.delivery === 'queue') {
        showToast('Prompt queued for next turn');
      }
      await AceLab.loadBootstrap(true);
      await AceLab.selectSession(state.currentSessionId);
    } catch (err) {
      inp.value = text;
      resizeTextarea();
      renderComposerActions();
      showToast(err.message, true);
    }
  }

  async function uploadAttachments(fileList) {
    if (!fileList || !fileList.length) return;
    for (const file of fileList) {
      try {
        const mime = file.type || 'application/octet-stream';
        const resp = await fetch('/api/v1/blobs', {
          method: 'POST',
          headers: { 'Content-Type': mime },
          body: file
        });
        const data = await resp.json();
        if (!resp.ok) {
          throw new Error(data && data.error ? data.error.message : `Upload failed (${resp.status})`);
        }
        const sha = normalizeSHA256(data.sha256);
        if (sha) {
          state.attachments.push({ sha256: sha, label: file.name || shortHash(sha) });
        }
      } catch (err) {
        showToast(err.message, true);
      }
    }
    renderAttachmentStrip();
  }

  async function setMode(nextMode) {
    if (state.draft) {
      state.draftMode = nextMode;
      renderComposerActions();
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
      showToast(nextMode === 'ask_plan' ? 'Ask mode (read-only · KV preserved)' : 'Act mode (KV preserved)');
    } catch (err) {
      showToast(err.message, true);
    }
  }

  async function toggleUnattended() {
    const next = !activeUnattended();
    if (state.draft) {
      state.draftUnattended = next;
      renderLockAndUnattended();
      renderComposerActions();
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
      showToast(next ? 'Unattended mode ON' : 'Unattended mode OFF');
    } catch (err) {
      showToast(err.message, true);
    }
  }

  function resizeTextarea() {
    const inp = el('chat-in');
    if (!inp) return;
    inp.style.height = 'auto';
    inp.style.height = `${Math.min(inp.scrollHeight, 160)}px`;
  }

  function updateOSKState() {
    if (!window.visualViewport) return;
    const open = isPhoneViewport() && window.visualViewport.height < window.innerHeight * 0.75;
    document.body.classList.toggle('osk-open', open);
    if (open && document.activeElement && document.activeElement.tagName === 'TEXTAREA') {
      document.activeElement.scrollIntoView({ block: 'nearest' });
    }
  }

  AceLab.registerView('chat', { render: renderChatView });

  AceLab.registerActions({
    'send-msg': (target) => {
      const pop = el('split-pop');
      if (pop) pop.classList.remove('open');
      sendComposerMessage(target.dataset.delivery || 'send');
    },
    'toggle-split': () => {
      const pop = el('split-pop');
      if (pop) pop.classList.toggle('open');
    },
    'set-mode': (target) => {
      setMode(target.dataset.mode || 'act').then(() => {
        if (state.modalKind === 'compose-menu') AceLab.closeModal();
      });
    },
    'toggle-unattended': () => {
      toggleUnattended().then(() => {
        if (state.modalKind === 'session-menu' || state.modalKind === 'compose-menu') AceLab.closeModal();
      });
    },
    'open-models': () => {
      AceLab.openModal('models').catch((err) => showToast(err.message, true));
    },
    'apply-model': (target) => {
      const choices = availableModelChoices();
      const chosen = choices[Number(target.dataset.idx)];
      if (!chosen) return;
      if (state.draft) {
        state.draft.role_id = chosen.role || 'implementer';
        state.draft.model_id = chosen.model_id || '';
        state.draft.engine_id = chosen.engine_id || '';
        renderComposerActions();
        AceLab.closeModal();
        showToast(`Draft model set to ${chosen.model_id}`);
      } else if (state.currentSessionId) {
        apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}/model`, {
          method: 'PATCH',
          json: {
            model_id: chosen.model_id,
            engine_id: chosen.engine_id,
            behavior_profile_id: chosen.behavior_profile_id
          }
        }).then((res) => {
          AceLab.closeModal();
          showToast(res.kv_preserved ? 'Model unchanged (KV preserved)' : `Switched to ${res.model_id} (prefix rebuilt)`);
          return AceLab.selectSession(state.currentSessionId);
        }).catch((err) => showToast(err.message, true));
      }
    },
    'trigger-attach': () => {
      AceLab.closeModal();
      const fileIn = el('blob-file-input');
      if (fileIn) fileIn.click();
    },
    'compose-queue': () => {
      AceLab.closeModal();
      sendComposerMessage('queue');
    },
    'rm-att': (target) => {
      const idx = Number(target.dataset.idx);
      state.attachments.splice(idx, 1);
      renderAttachmentStrip();
    }
  });

  Object.assign(AceLab, {
    renderHeader,
    renderLockAndUnattended,
    renderInlineFlowCard,
    renderTimeline,
    stopWaitingTimer,
    renderWaitingBanner,
    renderAttachmentStrip,
    renderComposerActions,
    renderChatView,
    sendComposerMessage,
    uploadAttachments,
    setMode,
    toggleUnattended,
    resizeTextarea,
    updateOSKState
  });
})();
