'use strict';

(() => {
  /** @type {AceLabTypes.AceLabNamespace} */
  const AceLab = (window.AceLab = window.AceLab || /** @type {any} */ ({}));
  const {
    state, el, esc, normalizeSHA256, blobURL, shortHash, showToast, apiFetch,
    PROBE_COUNTDOWN_MS
  } = AceLab;

  // True while a pointer is pressed (between pointerdown/mousedown and
  // pointerup/pointercancel/mouseup). Used so pointer-induced focusin and hover
  // events never mutate #ho-reply-preview before the click fires, which used to
  // shift the button row mid-tap and require a second click.
  let handoffPointerDown = false;

  /**
   * @param {string} name
   * @param {number} [size]
   * @param {string} [extraClass]
   * @returns {string}
   */
  function ico(name, size, extraClass) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size, extraClass) : '';
  }

  // tr(key, en, ja, vars) — AceLab.t first, then locale-aware inline EN/JA fallback.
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

  function currentVisualCheck() {
    const manifest = state.evidence && state.evidence.manifest;
    if (!manifest || !Array.isArray(manifest.checks) || manifest.checks.length === 0) return null;
    const idx = Math.min(Math.max(0, state.evCheckIdx), manifest.checks.length - 1);
    return manifest.checks[idx];
  }

  function currentVisualCapture(check) {
    if (!check || !Array.isArray(check.captures) || check.captures.length === 0) return null;
    const idx = Math.min(Math.max(0, state.evViewportIdx), check.captures.length - 1);
    return check.captures[idx];
  }

  function renderEvidenceCard() {
    const card = el('ev-card');
    if (!card) return;
    if (state.draft || !state.evidence || !state.evidence.manifest) {
      card.hidden = true;
      card.innerHTML = '';
      return;
    }
    const manifest = state.evidence.manifest;
    const check = currentVisualCheck();
    if (!check) {
      card.hidden = true;
      card.innerHTML = '';
      return;
    }
    card.hidden = false;
    const mode = check.presentation_mode || 'gate_summary_only';
    const hasFail = check.status === 'failed' || check.status === 'infra_error' ||
      (Array.isArray(check.dom_invariant_violations) && check.dom_invariant_violations.length > 0);
    card.classList.toggle('has-fail', hasFail);

    if (mode === 'gate_summary_only') {
      const summary = manifest.gate_summary_line || `${check.check_name}: ${check.status}`;
      card.innerHTML = `<div class="ev-head"><span>${hasFail ? ico('close-sm', 16) : ico('check', 16)} ${esc(tr('handoff.gate_evidence_no_ui', 'GATE EVIDENCE (NO-UI)', 'ゲート証跡（UIなし）'))}</span></div>
        <div class="ev-gate-bar">${esc(summary)}</div>`;
      return;
    }

    const captures = Array.isArray(check.captures) ? check.captures : [];
    const cap = currentVisualCapture(check);
    const vpTabs = captures.length > 1
      ? `<div class="ev-tabs">${captures.map((c, i) => `<button type="button" class="ev-tab${i === state.evViewportIdx ? ' active' : ''}" data-action="ev-vp" data-idx="${i}">${esc(c.viewport)}</button>`).join('')}</div>`
      : '';

    let bodyHTML = '';
    if (mode === 'before_after' && cap) {
      const beforeSrc = blobURL(cap.before_blob);
      const afterSrc = blobURL(cap.after_blob);
      const diffPct = typeof cap.pixel_diff_ratio === 'number' ? `${(cap.pixel_diff_ratio * 100).toFixed(2)}%` : 'n/a';
      const beforePane = beforeSrc
        ? `<img class="ev-img" src="${esc(beforeSrc)}" alt="${esc(tr('handoff.alt_before_capture', 'Before capture {viewport}', '変更前のキャプチャ {viewport}', { viewport: cap.viewport }))}" />`
        : `<span class="row-sub">${esc(cap.baseline_status || 'new_surface')}</span>`;
      const afterPane = afterSrc
        ? `<img class="ev-img" src="${esc(afterSrc)}" alt="${esc(tr('handoff.alt_after_capture', 'After capture {viewport}', '変更後のキャプチャ {viewport}', { viewport: cap.viewport }))}" />`
        : `<span class="row-sub">${esc(tr('handoff.no_image_blob', 'No image blob', '画像データなし'))}</span>`;
      bodyHTML = `<div class="ev-stage" tabindex="0" role="button" data-action="open-lightbox" aria-label="${esc(tr('handoff.open_lightbox_full', 'Open full-screen comparison lightbox', '全画面の比較ビューを開く'))}">
        <div class="ev-pane"><span class="ev-pane-label-before">${esc(tr('handoff.before_label', 'BEFORE · {viewport}', '変更前 · {viewport}', { viewport: cap.viewport }))}</span>${beforePane}</div>
        <div class="ev-pane"><span class="ev-pane-label-after">${esc(tr('handoff.after_label_diff', 'AFTER · {viewport} ({diff} diff)', '変更後 · {viewport}（差分 {diff}）', { viewport: cap.viewport, diff: diffPct }))}</span>${afterPane}</div>
      </div>`;
    } else if (mode === 'gallery_pages') {
      const panes = captures.map((c, i) => {
        const src = blobURL(c.after_blob || c.before_blob);
        const media = src ? `<img class="ev-img" src="${esc(src)}" alt="${esc(tr('handoff.page_alt', 'Page {n}', 'ページ {n}', { n: i + 1 }))}" />` : '';
        return `<div class="ev-pane"><span class="ev-pane-label-page">${esc(tr('handoff.page_of', 'Page {n} / {total}', 'ページ {n} / {total}', { n: i + 1, total: captures.length }))}</span>${media}<span class="row-sub">${esc(c.viewport || '')}</span></div>`;
      }).join('');
      bodyHTML = `<div class="ev-gallery" tabindex="0" role="button" data-action="open-lightbox" aria-label="${esc(tr('handoff.open_gallery_lightbox', 'Open gallery lightbox', 'ギャラリービューを開く'))}">${panes}</div>`;
    } else {
      const sorted = captures.slice().sort((a, b) => (b.anomaly_score || b.pixel_diff_ratio || 0) - (a.anomaly_score || a.pixel_diff_ratio || 0));
      const top = sorted.slice(0, 2);
      const rest = sorted.slice(2);
      const topHTML = top.map((c) => `<div>• ${esc(c.viewport)}: diff ${(Number(c.pixel_diff_ratio || 0) * 100).toFixed(2)}% (anomaly ${Number(c.anomaly_score || 0).toFixed(2)})</div>`).join('');
      const restHTML = rest.length
        ? `<details class="code-diff-drawer"><summary><span>${esc(tr('handoff.show_remaining_captures', 'Show remaining {count} capture(s)', '残り {count} 件のキャプチャを表示', { count: rest.length }))}</span><span class="code-diff-accent">${esc(tr('handoff.expand', 'Expand', '展開'))}</span></summary><div class="diff-body">${rest.map((c) => `<div>• ${esc(c.viewport)}: ${(Number(c.pixel_diff_ratio || 0) * 100).toFixed(2)}%</div>`).join('')}</div></details>`
        : '';
      bodyHTML = `<div class="ev-pane" tabindex="0" role="button" data-action="open-lightbox" aria-label="${esc(tr('handoff.open_sweep_lightbox', 'Open sweep lightbox', 'スイープビューを開く'))}">
        <span class="ev-sweep-highlight">${esc(tr('handoff.top_anomaly_highlights', 'Top anomaly highlights: {shown} / {total}', '上位の異常ハイライト: {shown} / {total}', { shown: top.length, total: captures.length }))}</span>
        <div class="ev-sweep-list">${topHTML}</div>
      </div>${restHTML}`;
    }

    const violations = Array.isArray(check.dom_invariant_violations) ? check.dom_invariant_violations : [];
    const vlm = check.vlm_self_inspection;
    const invParts = [];
    if (violations.length === 0) {
      invParts.push(`<span class="ev-inv-ok">${ico('check', 16)} ${esc(tr('handoff.dom_invariants_pass', 'DOM invariants PASS', 'DOM 不変条件 合格'))}</span>`);
    } else {
      invParts.push(`<span class="ev-inv-fail">${ico('close-sm', 16)} ${esc(tr('handoff.dom_violations', '{count} DOM violation(s)', 'DOM 違反 {count} 件', { count: violations.length }))}</span>`);
    }
    if (vlm) {
      const cls = vlm.verdict === 'pass' ? 'ev-inv-ok' : (vlm.verdict === 'vlm_skipped_no_vision' ? 'ev-inv-warn' : 'ev-inv-fail');
      invParts.push(`<span class="${cls}">${esc(tr('handoff.vlm_prefix', 'VLM: {verdict}', 'VLM: {verdict}', { verdict: vlm.verdict }))}</span>`);
    }

    const latestCP = (state.checkpoints || []).find((cp) => cp.turn_seq === state.evidence.turn_seq);
    const changedText = latestCP && latestCP.changed_files_text ? latestCP.changed_files_text : '';
    const diffDrawer = changedText
      ? `<details class="code-diff-drawer"><summary><span>${ico('chevron-right', 14)} ${esc(tr('handoff.inspect_changed_files', 'Inspect Changed Files', '変更ファイルを確認'))}</span><span class="code-diff-accent">${esc(tr('handoff.expand', 'Expand', '展開'))}</span></summary><div class="diff-body">${esc(changedText)}</div></details>`
      : '';

    const quoteHash = cap ? normalizeSHA256(cap.after_blob || cap.diff_blob || cap.before_blob) : '';
    const quoteBtn = quoteHash
      ? `<button type="button" class="btn soft-aqua sm" data-action="ev-quote" data-hash="${esc(quoteHash)}" data-vp="${esc(cap ? cap.viewport : '')}">${ico('camera', 14)}<span>${esc(tr('handoff.quote_to_composer', 'Quote to Composer', 'コンポーザへ引用'))}</span></button>`
      : '';
    const pinCaptureBtn = cap
      ? `<button type="button" class="btn soft-aqua sm ev-pin-btn" data-action="ev-pin-capture" data-check-idx="${state.evCheckIdx}" data-vp-idx="${state.evViewportIdx}" data-vp="${esc(cap.viewport || '')}" data-hash="${esc(quoteHash)}" data-artifact-id="${esc(check.check_name || '')}">${ico('pin', 14)}<span>${esc(tr('review_pins.pin_capture', 'Pin Comment', 'コメントをピン留め'))}</span></button>`
      : '';

    const violationsHTML = violations.length > 0
      ? `<div class="ev-violations-list">${violations.map((v, vi) => {
        const vCode = String((v && v.code) || 'violation');
        const vSel = String((v && v.selector) || '');
        const vVp = String((v && v.viewport) || (cap && cap.viewport) || '');
        const vMsg = String((v && v.message) || '');
        return `<div class="ev-violation-row">
          <div class="ev-violation-body">
            <span class="ev-violation-code">${esc(vCode)}</span>${vVp ? `<span class="ev-violation-vp">${esc(vVp)}</span>` : ''}${vSel ? `<code class="ev-violation-sel">${esc(vSel)}</code>` : ''}
            <span class="ev-violation-msg">${esc(vMsg)}</span>
          </div>
          <button type="button" class="btn soft-aqua sm ev-viol-pin-btn" data-action="ev-pin-violation" data-check-idx="${state.evCheckIdx}" data-viol-idx="${vi}">${ico('pin', 14)}<span>${esc(tr('review_pins.pin_violation', 'Pin', 'ピン留め'))}</span></button>
        </div>`;
      }).join('')}</div>`
      : '';

    let pinComposerHTML = '';
    if (state.reviewPinDraftOpen && state.reviewPinDraftTarget && state.reviewPinDraftTarget.kind === 'visual_evidence') {
      const t = state.reviewPinDraftTarget;
      const summaryParts = [t.viewport, t.selector, t.violationRule, t.artifactId].filter(Boolean);
      const targetLabel = summaryParts.join(' · ') || 'evidence';
      pinComposerHTML = `<div class="ev-pin-composer" id="ev-pin-composer">
        <div class="ev-pin-composer-label">${ico('pin', 14)}<span>${esc(tr('review_pins.pin_visual_label', 'Pinning visual evidence ({target})', '視覚証跡をピン留め ({target})', { target: targetLabel }))}</span></div>
        <div class="fv-pin-composer-row">
          <input type="text" class="fv-pin-input" id="ev-pin-comment-in" placeholder="${esc(tr('review_pins.comment_placeholder', 'Add review comment for this pin…', 'このピンのレビューコメントを入力…'))}" aria-label="${esc(tr('review_pins.comment_aria', 'Review pin comment', 'レビューピンのコメント'))}" />
          <button type="button" class="btn soft-aqua sm" data-action="ev-pin-submit">${ico('pin', 14)}<span>${esc(tr('review_pins.add_pin', 'Add pin', 'ピン追加'))}</span></button>
          <button type="button" class="btn ghost sm" data-action="ev-pin-cancel">${esc(tr('review_pins.cancel', 'Cancel', 'キャンセル'))}</button>
        </div>
      </div>`;
    }

    const statusBadge = hasFail
      ? tr('handoff.evidence_action_needed', 'VISUAL EVIDENCE · ACTION NEEDED', '視覚証跡 · 要対応')
      : tr('handoff.evidence_check', 'VISUAL EVIDENCE · {check}', '視覚証跡 · {check}', { check: check.check_name });
    const checks = Array.isArray(manifest.checks) ? manifest.checks : [];
    const checkTabs = checks.length > 1
      ? `<div class="ev-tabs">${checks.map((ck, i) => `<button type="button" class="ev-tab${i === state.evCheckIdx ? ' active' : ''}" data-action="ev-check" data-idx="${i}">${esc(ck.check_name)}</button>`).join('')}</div>`
      : '';
    const actionRowHTML = (quoteBtn || pinCaptureBtn) ? `<div class="btn-row">${quoteBtn}${pinCaptureBtn}</div>` : '';
    card.innerHTML = `<div class="ev-head"><span>${hasFail ? ico('close-sm', 16) : ico('check', 16)} ${esc(statusBadge)}</span><div class="btn-row">${checkTabs}${vpTabs}</div></div>
      ${bodyHTML}
      <div class="ev-invariants">${invParts.join('')}</div>
      ${violationsHTML}
      ${pinComposerHTML}
      ${diffDrawer}
      ${actionRowHTML}`;
  }

  function clearProbeTimer() {
    if (state.probeTimer) {
      clearTimeout(state.probeTimer);
      state.probeTimer = null;
    }
    state.probeTarget = null;
  }

  function renderHandoffCard() {
    const cardEl = el('handoff-card');
    if (!cardEl) return;
    if (state.draft || !state.handoffCard || !state.handoffCard.card) {
      cardEl.hidden = true;
      cardEl.innerHTML = '';
      state.renderedHandoffCardId = null;
      state.renderedHandoffCardKey = null;
      clearProbeTimer();
      return;
    }
    const hc = state.handoffCard;
    const payload = hc.card;
    const consumed = hc.status !== 'pending' || state.handoffConsumedOverride === hc.id;
    const submitting = Boolean(state.handoffSubmitting && !consumed);
    const controlsDisabled = consumed || submitting;
    const prevRow = el('ho-free-row');
    const prevIn = el('ho-free-in');
    const sameCard = state.renderedHandoffCardId === hc.id;
    const preserveFreeOpen = Boolean(sameCard && !consumed && prevRow && prevRow.classList.contains('open'));
    const preserveFreeValue = (sameCard && !consumed && prevIn) ? prevIn.value : '';
    // Deterministic fingerprint of the card's non-input state. When nothing but
    // the live free-text input changed we must not touch innerHTML at all,
    // otherwise focus, caret position and IME composition are destroyed on every
    // renderChatView()/WebSocket sync tick.
    const renderKey = JSON.stringify({
      id: hc.id,
      status: hc.status,
      consumed,
      submitting,
      err: state.handoffError || '',
      probe: state.probeTarget ? state.probeTarget.replyText : '',
      card: payload
    });
    cardEl.hidden = false;
    cardEl.classList.toggle('consumed', consumed);

    if (sameCard && state.renderedHandoffCardKey === renderKey && prevIn && (!cardEl.contains || cardEl.contains(prevIn))) {
      return;
    }

    const commands = Array.isArray(payload.commands) ? payload.commands : [];
    const hasPriv = commands.some((c) => c.risk_badge === 'privileged_or_destructive');
    const warnBadge = hasPriv
      ? tr('handoff.badge_privileged', 'Privileged / destructive', '特権・破壊的')
      : (commands.length ? tr('handoff.badge_standard', 'Standard command', '通常コマンド') : '');

    const cmdHTML = commands.map((c) => {
      const hint = c.host_hint ? `<span class="row-sub">[${esc(c.host_hint)}]</span> ` : '';
      const risk = c.risk_badge === 'privileged_or_destructive' ? `<span class="handoff-risk-badge">${ico('alert', 16)}</span> ` : '';
      const copyBtn = c.copyable !== false
        ? `<button type="button" class="btn soft-warn sm" data-action="ho-copy" data-cmd="${esc(c.cmd)}"${controlsDisabled ? ' disabled' : ''}>${ico('copy', 16)}<span>${esc(tr('handoff.copy', 'Copy', 'コピー'))}</span></button>`
        : '';
      return `<div class="cmd-box"><code>${risk}${hint}${esc(c.cmd)}</code>${copyBtn}</div>`;
    }).join('');

    const probeHTML = payload.verify_probe && payload.verify_probe.cmd
      ? `<details class="probe-details"><summary><span>${ico('zap', 16)} ${esc(tr('handoff.probe_details', 'Probe Details (Read-Only)', 'プローブ詳細（読み取り専用）'))}</span><span class="probe-details-accent">${esc(tr('handoff.inspect', 'Inspect', '確認'))}</span></summary><div class="probe-details-body"><code>${esc(payload.verify_probe.cmd)}</code></div></details>`
      : '';

    const replies = Array.isArray(payload.quick_replies) ? payload.quick_replies : [];
    const btnHTML = replies.map((qr) => {
      const cls = qr.intent === 'confirm'
        ? 'primary'
        : (qr.intent === 'error' ? 'soft-red' : (qr.intent === 'branch' ? 'soft-aqua' : ''));
      const probeTag = qr.run_verify_probe && qr.intent === 'confirm' && qr.action_mode === 'send' ? tr('handoff.probe_tag', ' · Probe', ' · プローブ') : '';
      return `<button type="button" class="btn ${cls} sm" data-action="ho-reply" data-reply-id="${esc(qr.id)}"${controlsDisabled ? ' disabled' : ''}>${esc(qr.label)}${probeTag}</button>`;
    }).join('');

    const statusLine = consumed
      ? `<div class="handoff-countdown show"><span class="handoff-consumed-msg">${ico('check', 16)} ${esc(tr('handoff.answered_consumed', 'Answered (single-use CAS consumed)', '回答済み（単回 CAS 消費済み）'))}</span></div>`
      : (submitting
        ? `<div class="handoff-countdown show"><span>${ico('spinner', 14, 'ico-spin')} ${esc(tr('handoff.submitting', 'Submitting reply / running probe…', '返信を送信中 / プローブ実行中…'))}</span></div>`
        : (state.probeTarget
          ? `<div class="handoff-countdown show"><span>${esc(tr('handoff.probe_countdown', 'Sending & running verify_probe in 2.5s: "{text}"', '2.5秒後に送信して verify_probe を実行: "{text}"', { text: state.probeTarget.replyText }))}</span><button type="button" class="btn soft-red sm" data-action="ho-cancel-probe">${esc(tr('handoff.cancel', 'Cancel', 'キャンセル'))}</button></div>`
          : `<div class="handoff-countdown" id="ho-countdown"></div>`));

    const errLine = state.handoffError
      ? `<div class="handoff-error-msg">${esc(state.handoffError)}</div>`
      : '';

    // Capture focus + caret/selection so a needed re-render (error text or probe
    // countdown changing on the same card) does not steal focus from the user.
    let wasFreeFocused = false;
    let selStart = null;
    let selEnd = null;
    let selDir = 'none';
    if (sameCard && !controlsDisabled && prevIn && typeof document !== 'undefined' && document.activeElement === prevIn) {
      wasFreeFocused = true;
      if (typeof prevIn.selectionStart === 'number') selStart = prevIn.selectionStart;
      if (typeof prevIn.selectionEnd === 'number') selEnd = prevIn.selectionEnd;
      if (prevIn.selectionDirection === 'forward' || prevIn.selectionDirection === 'backward') selDir = prevIn.selectionDirection;
    }

    cardEl.innerHTML = `
      <div class="handoff-top">
        <span class="handoff-top-title">${ico('zap', 14)}<span>${esc(payload.title)}</span></span>
        <span class="handoff-risk-badge">${esc(warnBadge)}</span>
      </div>
      <div class="handoff-reason">${esc(payload.reason)}</div>
      ${cmdHTML}
      ${probeHTML}
      <div class="btn-row">
        ${btnHTML}
        <button type="button" class="btn ghost sm" data-action="ho-open-free"${controlsDisabled ? ' disabled' : ''}>${esc(tr('handoff.other_reply', 'Other reply', 'その他の返信'))}</button>
      </div>
      <div id="ho-reply-preview" class="reply-hover-preview" aria-live="polite"></div>
      ${statusLine}
      ${errLine}
      <div class="handoff-free${preserveFreeOpen ? ' open' : ''}" id="ho-free-row">
        <input type="text" id="ho-free-in" value="${esc(preserveFreeValue)}" placeholder="${esc(tr('handoff.free_input_placeholder', 'Describe status or paste error log (card: {card})', '状況を記入するかエラーログを貼り付け (card: {card})', { card: hc.id }))}" aria-label="${esc(tr('handoff.free_input_aria', 'Handoff free-text reply', 'ハンドオフの自由記述返信'))}"${controlsDisabled ? ' disabled' : ''} />
        <button type="button" class="btn soft-ok sm" data-action="ho-send-free"${controlsDisabled ? ' disabled' : ''}>${esc(tr('handoff.send', 'Send', '送信'))}</button>
      </div>`;
    state.renderedHandoffCardId = hc.id;
    state.renderedHandoffCardKey = renderKey;
    const nextRow = el('ho-free-row');
    const nextIn = el('ho-free-in');
    if (nextRow) nextRow.classList.toggle('open', preserveFreeOpen);
    if (nextIn && (!sameCard || consumed)) {
      nextIn.value = '';
    } else if (nextIn && preserveFreeValue) {
      nextIn.value = preserveFreeValue;
    }
    if (wasFreeFocused && nextIn && !nextIn.disabled) {
      try {
        nextIn.focus({ preventScroll: true });
      } catch (_) {
        nextIn.focus();
      }
      if (selStart !== null && selEnd !== null && typeof nextIn.setSelectionRange === 'function') {
        try {
          nextIn.setSelectionRange(selStart, selEnd, selDir);
        } catch (_) {
          // Ignore selection restore failures on inputs that do not support it.
        }
      }
    }
  }

  function renderLightboxModalHTML() {
    const check = currentVisualCheck();
    const captures = (check && Array.isArray(check.captures)) ? check.captures : [];
    const curIdx = captures.length ? Math.min(Math.max(0, state.evViewportIdx), captures.length - 1) : 0;
    const cap = currentVisualCapture(check);
    const vp = cap ? cap.viewport : '';
    const beforeSrc = cap ? blobURL(cap.before_blob) : '';
    const afterSrc = cap ? blobURL(cap.after_blob) : '';
    const diffSrc = cap ? blobURL(cap.diff_blob) : '';
    const diffPct = cap && typeof cap.pixel_diff_ratio === 'number' ? `${(cap.pixel_diff_ratio * 100).toFixed(2)}%` : 'n/a';

    let stageHTML = '';
    if (state.evCompare === 'side') {
      stageHTML = `<div class="ev-stage">
        <div class="ev-pane"><span class="ev-pane-label-before">BEFORE · ${esc(vp)}</span>${beforeSrc ? `<img class="ev-img" src="${esc(beforeSrc)}" alt="${esc(tr('handoff.alt_before', 'Before', '変更前'))}" />` : `<span class="row-sub">${esc(tr('handoff.new_surface', 'new_surface', '新規サーフェス'))}</span>`}</div>
        <div class="ev-pane"><span class="ev-pane-label-after">AFTER · ${esc(vp)}</span>${afterSrc ? `<img class="ev-img" src="${esc(afterSrc)}" alt="${esc(tr('handoff.alt_after', 'After', '変更後'))}" />` : `<span class="row-sub">${esc(tr('handoff.no_image', 'No image', '画像なし'))}</span>`}</div>
      </div>`;
    } else if (state.evCompare === 'slider') {
      const imgs = (beforeSrc || afterSrc)
        ? `<div class="lightbox-slider-stage" id="lb-slider-stage" style="--split-pct:${state.evSliderPct}%">
            ${beforeSrc ? `<img src="${esc(beforeSrc)}" alt="${esc(tr('handoff.alt_before_layer', 'Before layer', '変更前レイヤー'))}" />` : ''}
            ${afterSrc ? `<img class="lightbox-slider-after" src="${esc(afterSrc)}" alt="${esc(tr('handoff.alt_after_layer', 'After layer', '変更後レイヤー'))}" />` : ''}
          </div>`
        : `<div class="lightbox-diff-note">${esc(tr('handoff.no_raster_images', 'No raster images available for slider comparison.', 'スライダー比較に使える画像がありません。'))}</div>`;
      stageHTML = `<div class="ev-pane">${imgs}
        <input type="range" class="lightbox-range" id="lb-range" min="0" max="100" value="${state.evSliderPct}" aria-label="${esc(tr('handoff.slider_aria', 'Before After comparison slider', '変更前後の比較スライダー'))}" />
        <span id="lb-slider-val" class="row-sub tabular">${esc(tr('handoff.slider_readout', '{after}% After / {before}% Before', '{after}% 変更後 / {before}% 変更前', { after: state.evSliderPct, before: 100 - state.evSliderPct }))}</span>
      </div>`;
    } else {
      stageHTML = `<div class="ev-pane">
        <div class="lightbox-diff-note">${esc(tr('handoff.diff_highlight_summary', 'Diff highlight · {viewport} · {pct} changed pixels', '差分ハイライト · {viewport} · {pct} の画素が変化', { viewport: vp, pct: diffPct }))}</div>
        ${diffSrc ? `<img class="ev-img" src="${esc(diffSrc)}" alt="${esc(tr('handoff.alt_diff_highlight', 'Diff highlight', '差分ハイライト'))}" />` : `<span class="row-sub">${esc(tr('handoff.no_diff_heatmap', 'No diff heatmap blob persisted.', '差分ヒートマップは保存されていません。'))}</span>`}
      </div>`;
    }

    const filmstripHTML = captures.length > 1
      ? `<div class="lb-filmstrip" role="tablist" aria-label="${esc(tr('handoff.filmstrip_aria', 'Evidence captures', '証跡キャプチャ'))}">${captures.map((c, i) => {
          const thumbSrc = blobURL(c.after_blob || c.before_blob || c.diff_blob);
          const thumbImg = thumbSrc ? `<img class="lb-thumb-img" src="${esc(thumbSrc)}" alt="${esc(c.viewport || tr('handoff.capture_n', 'Capture {n}', 'キャプチャ {n}', { n: i + 1 }))}" />` : '';
          const diffStr = typeof c.pixel_diff_ratio === 'number' ? `${(c.pixel_diff_ratio * 100).toFixed(1)}%` : '';
          return `<button type="button" class="lb-thumb${i === curIdx ? ' active' : ''}" role="tab" aria-selected="${i === curIdx ? 'true' : 'false'}" data-action="lb-vp" data-idx="${i}">
            ${thumbImg}
            <span class="lb-thumb-label">${esc(c.viewport || `#${i + 1}`)}${diffStr ? ` · ${esc(diffStr)}` : ''}</span>
          </button>`;
        }).join('')}</div>`
      : '';

    const titleCount = captures.length > 1 ? ` · ${curIdx + 1}/${captures.length}` : '';
    return `<div class="modal-title" id="modal-title-heading"><span>${esc(tr('handoff.lightbox_title', 'Visual Evidence ({viewport}{count})', '視覚証跡（{viewport}{count}）', { viewport: vp, count: titleCount }))}</span><button type="button" class="close-btn" data-action="close-modal" aria-label="${esc(tr('handoff.close_modal', 'Close modal', 'モーダルを閉じる'))}">${ico('close', 18)}</button></div>
      <div class="ev-tabs">
        <button type="button" class="ev-tab${state.evCompare === 'side' ? ' active' : ''}" data-action="lb-mode" data-mode="side">${esc(tr('handoff.mode_side_by_side', 'Side-by-Side', '並べて比較'))}</button>
        <button type="button" class="ev-tab${state.evCompare === 'slider' ? ' active' : ''}" data-action="lb-mode" data-mode="slider">${esc(tr('handoff.mode_slider', 'Slider', 'スライダー'))}</button>
        <button type="button" class="ev-tab${state.evCompare === 'diff' ? ' active' : ''}" data-action="lb-mode" data-mode="diff">${esc(tr('handoff.mode_diff', 'Diff Highlight', '差分ハイライト'))}</button>
      </div>
      ${stageHTML}
      ${filmstripHTML}`;
  }

  function selectLightboxCapture(idx) {
    const check = currentVisualCheck();
    const captures = (check && Array.isArray(check.captures)) ? check.captures : [];
    if (captures.length === 0) return;
    const wrapped = ((Number(idx || 0) % captures.length) + captures.length) % captures.length;
    state.evViewportIdx = wrapped;
    renderEvidenceCard();
    if (state.modalKind === 'lightbox') {
      const box = el('modal-box');
      if (box) box.innerHTML = renderLightboxModalHTML();
    }
  }

  function stepLightboxCapture(delta) {
    selectLightboxCapture((state.evViewportIdx || 0) + Number(delta || 0));
  }

  let activeHandoffSubmitKey = null;

  function clearStaleWaitingExecLiveTurn(sid, forceWaitingExec) {
    if (!sid || !state.liveTurns || !state.liveTurns[sid]) return false;
    const sess = state.currentSession && state.currentSession.id === sid
      ? state.currentSession
      : (typeof AceLab.findSessionByID === 'function' ? AceLab.findSessionByID(sid) : null);
    if (!forceWaitingExec && (!sess || sess.attention_state !== 'waiting_exec')) return false;
    delete state.liveTurns[sid];
    if (!state.draft && state.currentSessionId === sid && typeof AceLab.patchLiveTurnNode === 'function') {
      AceLab.patchLiveTurnNode();
    }
    return true;
  }

  async function submitHandoffReply(bodyObj) {
    if (state.draft || !state.currentSessionId || !state.handoffCard || state.handoffSubmitting) return;
    const sid = state.currentSessionId;
    const cardID = state.handoffCard.id;
    const submitKey = `${sid}:${cardID}`;
    clearProbeTimer();
    state.handoffError = null;
    state.handoffSubmitting = true;
    activeHandoffSubmitKey = submitKey;
    renderHandoffCard();
    let postSucceeded = false;
    try {
      const res = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}/handoff-reply`, {
        method: 'POST',
        json: bodyObj
      });
      postSucceeded = true;
      if (activeHandoffSubmitKey === submitKey) {
        state.handoffSubmitting = false;
        activeHandoffSubmitKey = null;
      }
      const onSameSession = !state.draft && state.currentSessionId === sid;
      const onSameCard = Boolean(onSameSession && state.handoffCard && state.handoffCard.id === cardID);
      if (onSameCard) {
        state.handoffConsumedOverride = cardID;
      }
      if (res && res.probe_ran) {
        const status = res.verification_status || 'done';
        showToast(tr('handoff.probe_result_toast', 'Probe {status} (exit {code})', 'プローブ {status}（終了コード {code}）', { status, code: res.probe_exit_code }), status !== 'passed');
      } else if (res && res.dispatch_error) {
        showToast(tr('handoff.dispatch_failed_toast', 'Handoff reply saved; dispatch failed: {error}', '返信は保存されましたが配送に失敗: {error}', { error: res.dispatch_error }), true);
      } else {
        showToast(tr('handoff.reply_sent_toast', 'Handoff reply sent (CAS consumed)', '返信を送信しました（CAS 消費済み）'));
      }
      if (onSameSession && res && res.dispatched && res.delivery === 'send') {
        const nextTurnSeq = Number(res.turn_seq || 0) || (((state.currentSession && state.currentSession.turn_count) || 0) + 1);
        if (state.stoppedTurnSeqs && state.stoppedTurnSeqs[sid] && nextTurnSeq >= Number(state.stoppedTurnSeqs[sid] || 0)) {
          delete state.stoppedTurnSeqs[sid];
          if (state.stoppedTurnEpoch) delete state.stoppedTurnEpoch[sid];
        }
        const existingLive = state.liveTurns ? state.liveTurns[sid] : null;
        const shouldSeedLive = !existingLive || (nextTurnSeq > 0 && Number(existingLive.turnSeq || 0) < nextTurnSeq);
        if (shouldSeedLive) {
          state.liveTurns[sid] = typeof AceLab.createLiveTurnState === 'function'
            ? AceLab.createLiveTurnState(sid, nextTurnSeq, Date.now(), 0, { hydratedBase: false })
            : {
                id: `live-${sid}-${nextTurnSeq}`,
                sessionID: sid,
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
                proseVer: 1
              };
        }
        if (state.liveTurns && state.liveTurns[sid]) {
          state.liveTurns[sid]._confirmedSend = true;
        }
        if (state.currentSession && state.currentSession.id === sid) {
          state.currentSession.attention_state = 'running';
          if (nextTurnSeq > Number(state.currentSession.turn_count || 0)) {
            state.currentSession.turn_count = nextTurnSeq;
          }
        }
        if (typeof AceLab.reconcileRunningSessionBuckets === 'function') {
          AceLab.reconcileRunningSessionBuckets(sid, { attention_state: 'running', turn_count: nextTurnSeq });
        }
        if (typeof AceLab.renderSidebar === 'function') {
          AceLab.renderSidebar();
        }
        if (typeof AceLab.renderTopStatus === 'function') {
          AceLab.renderTopStatus();
        }
        state.pinnedToBottom = true;
        if (typeof AceLab.patchLiveTurnNode === 'function') {
          AceLab.patchLiveTurnNode();
        }
        if (typeof AceLab.renderComposerActions === 'function') {
          AceLab.renderComposerActions();
        }
        const sc = el('chat-scroll');
        if (sc) {
          state.lastAutoChatScrollAt = Date.now();
          if (sc.scrollTop !== sc.scrollHeight) sc.scrollTop = sc.scrollHeight;
        }
      } else if (onSameSession && res && res.dispatched && res.delivery === 'queue') {
        clearStaleWaitingExecLiveTurn(sid, false);
        const qid = String(res.queue_id || '').trim();
        const content = res.reply_text || '';
        const alreadyDequeued = Boolean(qid && state.dequeuedQueueIds && state.dequeuedQueueIds.has(qid));
        if (!alreadyDequeued) {
          if (!Array.isArray(state.promptQueue)) state.promptQueue = [];
          if (!qid || !state.promptQueue.some((pq) => pq && pq.id === qid)) {
            state.promptQueue.push({ id: qid, content });
          }
        }
        if (typeof AceLab.renderQueuedStrip === 'function') AceLab.renderQueuedStrip();
        if (typeof AceLab.renderTimeline === 'function') AceLab.renderTimeline();
        if (typeof AceLab.renderComposerActions === 'function') AceLab.renderComposerActions();
      } else if (onSameSession) {
        clearStaleWaitingExecLiveTurn(sid, false);
        if (typeof AceLab.renderComposerActions === 'function') {
          AceLab.renderComposerActions();
        }
      }
      if (onSameSession) {
        renderHandoffCard();
      }
      await AceLab.loadBootstrap(true);
      if (!state.draft && state.currentSessionId === sid) {
        await AceLab.selectSession(sid);
      }
    } catch (err) {
      if (activeHandoffSubmitKey === submitKey) {
        state.handoffSubmitting = false;
        activeHandoffSubmitKey = null;
      }
      const onSameSession = !state.draft && state.currentSessionId === sid;
      const onSameCard = Boolean(onSameSession && state.handoffCard && state.handoffCard.id === cardID);
      if (postSucceeded) {
        showToast((err && err.message) ? err.message : tr('handoff.refresh_failed_toast', 'Failed to refresh session state', 'セッション状態の更新に失敗しました'), true);
      } else if (err && err.status === 409) {
        if (err.code === 'session_busy') {
          const msg = err.message || tr('handoff.session_busy', 'Session is busy', 'セッションが実行中です');
          if (onSameCard) {
            state.handoffError = msg;
          }
          if (onSameSession) {
            clearStaleWaitingExecLiveTurn(sid, String(msg).includes('waiting_exec'));
          }
          showToast(msg, true);
        } else {
          if (onSameCard) {
            state.handoffConsumedOverride = cardID;
          }
          showToast(tr('handoff.already_consumed', 'Already consumed (409 CAS conflict)', '回答済みです（409 CAS 競合）'), true);
        }
      } else {
        const msg = (err && err.message) ? err.message : tr('handoff.reply_failed', 'Handoff reply failed', '返信の送信に失敗しました');
        if (onSameCard) {
          state.handoffError = msg;
        }
        showToast(msg, true);
      }
      if (onSameSession) {
        renderHandoffCard();
        if (typeof AceLab.renderComposerActions === 'function') {
          AceLab.renderComposerActions();
        }
      }
    } finally {
      if (activeHandoffSubmitKey === submitKey) {
        state.handoffSubmitting = false;
        activeHandoffSubmitKey = null;
      }
    }
  }

  function handleHandoffButton(replyID) {
    handoffPointerDown = false;
    const preview = el('ho-reply-preview');
    if (preview) preview.classList.remove('show');
    if (state.draft || !state.currentSessionId || !state.handoffCard || !state.handoffCard.card || state.handoffSubmitting) return;
    if (state.handoffCard.status !== 'pending' || state.handoffConsumedOverride === state.handoffCard.id) return;
    const qr = (state.handoffCard.card.quick_replies || []).find((x) => x.id === replyID);
    if (!qr) return;

    if (qr.action_mode === 'prefill_input') {
      const row = el('ho-free-row');
      const inp = el('ho-free-in');
      if (row && inp) {
        row.classList.add('open');
        inp.value = qr.reply_text || '';
        if (typeof inp.focus === 'function') inp.focus();
      }
      return;
    }

    if (qr.run_verify_probe && qr.intent === 'confirm' && qr.action_mode === 'send') {
      clearProbeTimer();
      const sid = state.currentSessionId;
      const cardID = state.handoffCard.id;
      state.probeTarget = { cardID, replyID: qr.id, replyText: qr.reply_text };
      renderHandoffCard();
      state.probeTimer = setTimeout(() => {
        if (state.draft || state.currentSessionId !== sid || !state.probeTarget || state.probeTarget.cardID !== cardID) return;
        submitHandoffReply({ card_id: cardID, reply_id: qr.id }).catch((err) => showToast(err.message, true));
      }, PROBE_COUNTDOWN_MS);
      return;
    }

    submitHandoffReply({ card_id: state.handoffCard.id, reply_id: qr.id }).catch((err) => showToast(err.message, true));
  }

  function showHandoffReplyPreview(evt) {
    const btn = evt && evt.target && evt.target.closest ? evt.target.closest('[data-action="ho-reply"]') : null;
    if (!btn || btn.disabled || !state.handoffCard || !state.handoffCard.card) return;
    // Touch/pen pointerover must never mutate the DOM: on mobile/Safari a hover
    // preview appearing under the finger turns the first tap into a hover and
    // forces a double tap.
    if (evt.pointerType && evt.pointerType !== 'mouse') return;
    // Touch devices synthesize mouseover without a real hover; ignore it.
    if (evt.type === 'mouseover' && typeof window !== 'undefined' &&
      typeof window.matchMedia === 'function' && window.matchMedia('(hover: none)').matches) return;
    // A pointer press must not flash the preview before the click fires.
    if (handoffPointerDown) return;
    if (evt.type === 'focusin') {
      // Mouse/touch focus is not keyboard navigation; only :focus-visible shows
      // the preview so keyboard Tab users still get it.
      if (typeof btn.matches === 'function') {
        try {
          if (!btn.matches(':focus-visible')) return;
        } catch (_) { /* :focus-visible unsupported */ }
      }
    }
    const qr = (state.handoffCard.card.quick_replies || []).find((x) => x.id === btn.dataset.replyId);
    const preview = el('ho-reply-preview');
    if (qr && preview) {
      const prefix = qr.action_mode === 'prefill_input' ? 'Draft: "' : 'Send: "';
      preview.textContent = prefix + String(qr.reply_text || '').replace(/\n/g, ' ') + '"';
      preview.classList.add('show');
    }
  }

  function hideHandoffReplyPreview(evt) {
    const btn = evt && evt.target && evt.target.closest ? evt.target.closest('[data-action="ho-reply"]') : null;
    if (!btn) return;
    const preview = el('ho-reply-preview');
    if (preview) preview.classList.remove('show');
  }

  function markHandoffPointerDown(evt) {
    // Only a press that begins inside the Handoff card gates the reply preview.
    // Presses elsewhere on the page (and event-less direct calls from tests)
    // keep the previous behaviour.
    const insideCard = evt && evt.target && evt.target.closest
      ? Boolean(evt.target.closest('#handoff-card, .handoff-card'))
      : true;
    if (insideCard) handoffPointerDown = true;
  }

  function clearHandoffPointerDown() {
    handoffPointerDown = false;
  }

  AceLab.registerActions({
    'ev-check': (target) => {
      state.evCheckIdx = Number(target.dataset.idx || 0);
      state.evViewportIdx = 0;
      renderEvidenceCard();
    },
    'ev-vp': (target) => {
      state.evViewportIdx = Number(target.dataset.idx || 0);
      renderEvidenceCard();
    },
    'ev-quote': (target) => {
      const sha = normalizeSHA256(target.dataset.hash);
      const vp = target.dataset.vp || '';
      if (sha) {
        state.attachments.push({ sha256: sha, label: vp ? `${vp} ${shortHash(sha)}` : shortHash(sha) });
        AceLab.renderAttachmentStrip();
        AceLab.syncActiveComposerToState();
        showToast(tr('handoff.quoted_toast', 'Quoted {hash} into composer', '{hash} をコンポーザへ引用しました', { hash: shortHash(sha) }));
      }
    },
    'ev-pin-capture': (target) => {
      const check = currentVisualCheck();
      const cap = currentVisualCapture(check);
      const ds = (target && target.dataset) || {};
      const vp = String(ds.vp || (cap && cap.viewport) || '').trim();
      const hash = normalizeSHA256(ds.hash || (cap && (cap.after_blob || cap.diff_blob || cap.before_blob)) || '');
      const artifactId = String(ds.artifactId || (check && check.check_name) || '').trim();
      state.reviewPinDraftOpen = true;
      state.reviewPinDraftTarget = {
        kind: 'visual_evidence',
        artifactId,
        viewport: vp,
        selector: '',
        violationRule: '',
        issue: check && check.status ? `${check.check_name}: ${check.status}` : '',
        screenshotHash: hash
      };
      renderEvidenceCard();
      const inp = el('ev-pin-comment-in');
      if (inp && typeof inp.focus === 'function') inp.focus();
    },
    'ev-pin-violation': (target) => {
      const check = currentVisualCheck();
      const cap = currentVisualCapture(check);
      const ds = (target && target.dataset) || {};
      const violIdx = Number(ds.violIdx || 0);
      const violations = check && Array.isArray(check.dom_invariant_violations) ? check.dom_invariant_violations : [];
      const v = violations[violIdx];
      if (!v) return;
      const hash = cap ? normalizeSHA256(cap.after_blob || cap.diff_blob || cap.before_blob) : '';
      state.reviewPinDraftOpen = true;
      state.reviewPinDraftTarget = {
        kind: 'visual_evidence',
        artifactId: String((check && check.check_name) || '').trim(),
        viewport: String(v.viewport || (cap && cap.viewport) || '').trim(),
        selector: String(v.selector || '').trim(),
        violationRule: String(v.code || '').trim(),
        issue: String(v.message || '').trim(),
        screenshotHash: hash
      };
      renderEvidenceCard();
      const inp = el('ev-pin-comment-in');
      if (inp && typeof inp.focus === 'function') inp.focus();
    },
    'ev-pin-submit': () => {
      const draftTarget = state.reviewPinDraftTarget;
      const inp = el('ev-pin-comment-in');
      const comment = inp ? String(inp.value || '').trim() : '';
      if (!draftTarget || draftTarget.kind !== 'visual_evidence') return;
      const res = typeof AceLab.addReviewPin === 'function'
        ? AceLab.addReviewPin({
          kind: 'visual_evidence',
          artifactId: draftTarget.artifactId || '',
          viewport: draftTarget.viewport || '',
          selector: draftTarget.selector || '',
          violationRule: draftTarget.violationRule || '',
          issue: draftTarget.issue || '',
          screenshotHash: draftTarget.screenshotHash || '',
          comment
        })
        : { ok: false, error: 'Review pins unavailable.' };
      if (!res.ok) {
        showToast(res.error || 'Failed to add pin', true);
        return;
      }
      state.reviewPinDraftOpen = false;
      state.reviewPinDraftTarget = null;
      showToast(tr('review_pins.added_toast', 'Pinned review comment ({count})', 'レビューコメントをピン留めしました ({count})', { count: (state.reviewPins || []).length }));
      renderEvidenceCard();
    },
    'ev-pin-cancel': () => {
      state.reviewPinDraftOpen = false;
      state.reviewPinDraftTarget = null;
      renderEvidenceCard();
    },
    'open-lightbox': () => {
      AceLab.openModal('lightbox').catch((err) => showToast(err.message, true));
    },
    'lb-mode': (target) => {
      state.evCompare = target.dataset.mode || 'side';
      const box = el('modal-box');
      if (box) box.innerHTML = renderLightboxModalHTML();
    },
    'lb-vp': (target) => {
      selectLightboxCapture(Number(target.dataset.idx || 0));
    },
    'ho-copy': (target) => {
      AceLab.copyTextToClipboard(target.dataset.cmd || '', tr('handoff.copied_command', 'Copied command', 'コマンドをコピーしました'));
    },
    'ho-reply': (target) => {
      handleHandoffButton(target.dataset.replyId);
    },
    'ho-cancel-probe': () => {
      clearProbeTimer();
      renderHandoffCard();
      showToast(tr('handoff.probe_canceled_toast', 'verify_probe canceled', 'verify_probe をキャンセルしました'));
    },
    'ho-open-free': () => {
      const row = el('ho-free-row');
      const inp = el('ho-free-in');
      if (row && inp) {
        row.classList.add('open');
        if (typeof inp.focus === 'function') inp.focus();
      }
    },
    'ho-send-free': () => {
      const inp = el('ho-free-in');
      const text = inp ? inp.value.trim() : '';
      if (!text || !state.handoffCard || state.handoffSubmitting) return;
      submitHandoffReply({ card_id: state.handoffCard.id, free_text: text });
    }
  });

  Object.assign(AceLab, {
    currentVisualCheck,
    currentVisualCapture,
    renderEvidenceCard,
    clearProbeTimer,
    renderHandoffCard,
    renderLightboxModalHTML,
    selectLightboxCapture,
    stepLightboxCapture,
    submitHandoffReply,
    handleHandoffButton,
    showHandoffReplyPreview,
    hideHandoffReplyPreview,
    markHandoffPointerDown,
    clearHandoffPointerDown
  });
})();
