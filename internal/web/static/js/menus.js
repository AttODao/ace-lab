'use strict';

(() => {
  /** @type {AceLabTypes.AceLabNamespace} */
  const AceLab = (window.AceLab = window.AceLab || /** @type {any} */ ({}));
  const {
    state, el, setHTMLIfChanged, esc, safeTone, monogramHTML, showToast, apiFetch, copyTextToClipboard,
    orderedProjects, projectByID, findSessionByID, activeSessionObj, isSessionBusy,
    activeMode, activeUnattended, activeModelID, activeEngineID, activeEffort,
    formatEffortLabel, findModelChoice, availableModelChoices, deriveDraftTitle,
    lowestQuota, isPhoneViewport, visibleProjectSessionCount, findFlowNode,
    isSessionPinned
  } = AceLab;

  const SIDEBAR_W_KEY = 'ace_lab_sidebar_w_v1';
  const FILE_DRAWER_W_KEY = 'ace_lab_file_drawer_w_v1';
  const INSPECTOR_W_KEY = 'ace_lab_inspector_w_v1';
  const INSPECTOR_H_KEY = 'ace_lab_inspector_h_v1';

  const DEFAULT_SIDEBAR_W = 276;
  const DEFAULT_FILE_DRAWER_W = 440;
  const DEFAULT_INSPECTOR_W = 390;
  const DEFAULT_INSPECTOR_H = 280;

  function ico(name, size, extra) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size, extra) : '';
  }

  function tr(key, enFallback, jaOrVars, maybeVars) {
    const hasJa = typeof jaOrVars === 'string';
    const jaFallback = hasJa ? jaOrVars : undefined;
    const vars = hasJa ? maybeVars : jaOrVars;
    const loc = typeof AceLab.resolveEffectiveLocale === 'function'
      ? AceLab.resolveEffectiveLocale(state.settings && state.settings.ui_language)
      : 'en';
    const dict = AceLab.I18N && (AceLab.I18N[loc] || AceLab.I18N.en);
    if (dict && Object.prototype.hasOwnProperty.call(dict, key) && typeof AceLab.t === 'function') {
      return AceLab.t(key, vars);
    }
    if (typeof AceLab.t === 'function') {
      const val = AceLab.t(key, vars);
      if (val && val !== key) return val;
    }
    const base = (loc === 'ja' && jaFallback !== undefined)
      ? String(jaFallback)
      : (enFallback !== undefined ? String(enFallback) : String(key));
    if (vars && typeof vars === 'object') {
      return base.replace(/\{([a-zA-Z0-9_.-]+)\}/g, (match, name) => (
        Object.prototype.hasOwnProperty.call(vars, name) && vars[name] !== undefined && vars[name] !== null
          ? String(vars[name])
          : match
      ));
    }
    return base;
  }

  function safeSetAttr(node, name, val) {
    if (node && typeof node.setAttribute === 'function') {
      node.setAttribute(name, val);
    }
  }

  function safeHasAttr(node, name) {
    return Boolean(node && typeof node.hasAttribute === 'function' && node.hasAttribute(name));
  }

  function readStoredWidth(key, fallback, minW, maxW) {
    try {
      const raw = localStorage.getItem(key);
      if (!raw) return fallback;
      const n = Number(raw);
      if (!Number.isFinite(n)) return fallback;
      return Math.max(minW, Math.min(maxW, Math.round(n)));
    } catch (err) {
      return fallback;
    }
  }

  function writeStoredWidth(key, val) {
    try {
      localStorage.setItem(key, String(Math.round(val)));
    } catch (err) {
      // Ignore storage failures in private browsing.
    }
  }

  function popoverNavItems(host) {
    if (!host || typeof host.querySelectorAll !== 'function') return [];
    let found = host.querySelectorAll(
      '[role="menuitemradio"], [role="option"], .menu-item, button:not(:disabled)'
    );
    if (!found || found.length === 0) {
      found = host.querySelectorAll('button.menu-item:not(:disabled)');
    }
    if (!found || found.length === 0) {
      found = host.querySelectorAll('button');
    }
    const out = [];
    const seen = new Set();
    for (let i = 0; i < found.length; i++) {
      const node = found[i];
      if (!node || seen.has(node)) continue;
      seen.add(node);
      if (node.disabled || node.hidden) continue;
      if (typeof node.getAttribute === 'function' && node.getAttribute('aria-disabled') === 'true') continue;
      if (typeof node.getAttribute === 'function' && node.getAttribute('aria-hidden') === 'true') continue;
      out.push(node);
    }
    return out;
  }

  // Keyboard navigation for anchor popovers (role=menu / listbox / menuitemradio / option).
  // Bubble-phase listener on #popover-host runs before the document-level shortcuts in app.js.
  function initPopoverKeyboardNav() {
    const host = el('popover-host');
    if (!host || typeof host.addEventListener !== 'function' || host._acePopoverKeyNav) return;
    host._acePopoverKeyNav = true;
    host.addEventListener('keydown', (evt) => {
      if (!evt || !state.popover) return;
      if (evt.isComposing || evt.keyCode === 229) return;
      const key = evt.key;
      if (key !== 'ArrowDown' && key !== 'ArrowUp' && key !== 'Home' && key !== 'End' && key !== 'Escape') return;
      if (key === 'Escape') {
        if (typeof evt.preventDefault === 'function') evt.preventDefault();
        if (typeof evt.stopPropagation === 'function') evt.stopPropagation();
        closePopover(true);
        return;
      }
      const tgt = evt.target;
      const tag = tgt && tgt.tagName ? String(tgt.tagName).toUpperCase() : '';
      if (tag === 'INPUT' || tag === 'TEXTAREA' || (tgt && tgt.isContentEditable)) return;
      const items = popoverNavItems(host);
      if (items.length === 0) return;
      if (typeof evt.preventDefault === 'function') evt.preventDefault();
      if (typeof evt.stopPropagation === 'function') evt.stopPropagation();
      const active = typeof document !== 'undefined' && document ? document.activeElement : null;
      const cur = items.indexOf(active);
      let nextIdx = 0;
      if (key === 'Home') {
        nextIdx = 0;
      } else if (key === 'End') {
        nextIdx = items.length - 1;
      } else if (key === 'ArrowDown') {
        nextIdx = cur < 0 ? 0 : (cur + 1) % items.length;
      } else {
        nextIdx = cur < 0 ? items.length - 1 : (cur - 1 + items.length) % items.length;
      }
      const next = items[nextIdx];
      if (next && typeof next.focus === 'function') next.focus();
    });
  }

  let ephemeralPopoverRouteActive = false;

  function isEphemeralPopoverKind(kind) {
    const k = String(kind || '');
    return k === 'mobile-more' || k === 'more-nav' || k === 'phone-compose';
  }

  function closePopover(restoreFocus, opts) {
    const prevKind = state.popover && state.popover.kind ? String(state.popover.kind) : '';
    const host = el('popover-host');
    const prevAnchor = state.popover && state.popover.anchorEl;
    if (prevAnchor && safeHasAttr(prevAnchor, 'aria-expanded')) {
      safeSetAttr(prevAnchor, 'aria-expanded', 'false');
    }
    state.popover = null;
    state.stopAllToken = null;
    state.stopAllArmedLabel = null;
    if (host) {
      host.hidden = true;
      host.innerHTML = '';
      host._renderedHTML = '';
      if (host.style) host.style.zIndex = '';
    }
    if (restoreFocus && prevAnchor && typeof prevAnchor.focus === 'function') {
      prevAnchor.focus();
    }
    if (
      isEphemeralPopoverKind(prevKind) &&
      (ephemeralPopoverRouteActive || isPhoneViewport()) &&
      typeof AceLab.closeOverlayRoute === 'function'
    ) {
      ephemeralPopoverRouteActive = false;
      const closeOpts = (opts && typeof opts === 'object')
        ? Object.assign({}, opts, { modalKind: prevKind })
        : { modalKind: prevKind };
      try {
        AceLab.closeOverlayRoute('popover', closeOpts);
      } catch (err) {
        // Ignore history restrictions in headless environments.
      }
    }
  }

  function positionPopover(host, opts) {
    const vv = window.visualViewport;
    // Only trust the visual viewport when it is non-degenerate and not pinch-zoomed:
    // a zoomed vv.offsetLeft/offsetTop pairing would drag popovers off-screen.
    const useVV = Boolean(vv && vv.width > 0 && vv.height > 0 && !(Number(vv.scale || 1) > 1.05));
    const pad = 8;
    const minX = useVV ? Math.round(Number(vv.offsetLeft || 0)) + pad : pad;
    const minY = useVV ? Math.round(Number(vv.offsetTop || 0)) + pad : pad;
    const vw = useVV ? vv.width : (window.innerWidth || 1280);
    const vh = useVV ? vv.height : (window.innerHeight || 800);
    const maxRight = (useVV ? Math.round(Number(vv.offsetLeft || 0) + vw) : vw) - pad;
    const maxBottom = (useVV ? Math.round(Number(vv.offsetTop || 0) + vh) : vh) - pad;
    host.hidden = false;
    host.style.left = '0px';
    host.style.top = '0px';
    const hr = typeof host.getBoundingClientRect === 'function'
      ? host.getBoundingClientRect()
      : { width: opts.width || 240, height: 220 };
    const hW = hr.width || opts.width || 240;
    const hH = hr.height || 220;
    let x = minX;
    let y = minY;

    if (opts.point) {
      x = opts.point.x;
      y = opts.point.y;
    } else if (opts.anchorEl && typeof opts.anchorEl.getBoundingClientRect === 'function') {
      const ar = opts.anchorEl.getBoundingClientRect();
      const placement = opts.placement || 'bottom-start';
      const alignEnd = placement.endsWith('end');
      const preferTop = placement.startsWith('top');
      x = alignEnd ? (ar.right - hW) : ar.left;
      y = preferTop ? (ar.top - hH - 6) : (ar.bottom + 6);
      if (!preferTop && y + hH > maxBottom) {
        y = ar.top - hH - 6;
      } else if (preferTop && y < minY) {
        y = ar.bottom + 6;
      }
    }

    x = Math.max(minX, Math.min(x, Math.max(minX, maxRight - hW)));
    y = Math.max(minY, Math.min(y, Math.max(minY, maxBottom - hH)));
    host.style.left = `${Math.round(x)}px`;
    host.style.top = `${Math.round(y)}px`;
  }

  function openPopover(kind, html, opts) {
    const options = opts || {};
    if (state.popover && state.popover.kind === kind && !options.point && state.popover.anchorEl === options.anchorEl && options.anchorEl) {
      closePopover(true);
      return;
    }
    // Replacing an open ephemeral popover with another ephemeral popover on a phone
    // replaces its history entry in place (the subsequent pushOverlayRoute rewrites
    // the popover entry with the new modalKind); skipping its close keeps baseHash
    // intact and avoids a ghost base entry. Switching from an ephemeral popover to a
    // non-ephemeral one (workers/session/model menus) must pop normally so the
    // ephemeral entry is never orphaned in history.
    const prevKind = state.popover && state.popover.kind ? String(state.popover.kind) : '';
    if (isPhoneViewport() && isEphemeralPopoverKind(prevKind) && isEphemeralPopoverKind(kind)) {
      closePopover(false, { skipHistory: true });
    } else {
      closePopover(false);
    }
    const host = el('popover-host');
    if (!host) return;
    initPopoverKeyboardNav();
    host.style.width = options.width ? `${options.width}px` : '';
    safeSetAttr(host, 'role', options.role || 'menu');
    if (host.classList && typeof host.classList.toggle === 'function') {
      host.classList.toggle('swarm-history-menu', kind === 'swarm-history');
    }
    const nextHTML = String(html ?? '');
    host.innerHTML = nextHTML;
    host._renderedHTML = nextHTML;
    state.popover = {
      kind,
      anchorEl: options.anchorEl || null,
      payload: options.payload || null,
      opts: Object.assign({}, options)
    };
    // Phone compose/more sheets push an ephemeral history entry so the mobile
    // Back gesture closes them cleanly without surviving Reload.
    if (isEphemeralPopoverKind(kind) && isPhoneViewport() && typeof AceLab.pushOverlayRoute === 'function') {
      try {
        AceLab.pushOverlayRoute('popover', { ephemeral: true, modalKind: kind });
        ephemeralPopoverRouteActive = true;
      } catch (err) {
        // Ignore history restrictions in headless environments.
      }
    }
    if (options.anchorEl && safeHasAttr(options.anchorEl, 'aria-expanded')) {
      safeSetAttr(options.anchorEl, 'aria-expanded', 'true');
    }
    positionPopover(host, options);
    if (options.focusFirst !== false && typeof host.querySelector === 'function') {
      const first = host.querySelector('button:not(:disabled), input');
      if (first && typeof first.focus === 'function') first.focus();
    }
  }

  function openNewDropdown(anchorEl) {
    const projects = orderedProjects();
    const projRows = projects.map((p) => `<button type="button" class="menu-item" data-action="start-draft" data-project-id="${esc(p.id)}">
      <span class="menu-item-left">${monogramHTML(p.monogram, p.accent_token)}<span>${esc(p.display_name)}</span></span>
      <span class="menu-item-meta tabular">${visibleProjectSessionCount(p.id)}</span>
    </button>`).join('');
    const drafts = Array.isArray(state.newDrafts) ? state.newDrafts : [];
    const draftRows = drafts.slice(0, 6).map((d) => {
      const p = d.primary_project_id ? projectByID(d.primary_project_id) : null;
      const mono = p ? p.monogram : 'GN';
      const tone = p ? safeTone(p.accent_token) : 'neutral';
      const title = d.title || deriveDraftTitle(d);
      return `<button type="button" class="menu-item" data-action="resume-draft" data-draft-id="${esc(d.id)}">
        <span class="menu-item-left">${monogramHTML(mono, tone)}<span>${esc(title)}</span></span>
        <span class="menu-item-meta">${esc(tr('new_session.draft_meta', 'draft', '下書き'))}</span>
      </button>`;
    }).join('');
    const draftsLabel = tr('new_session.saved_drafts', 'SAVED DRAFTS', '保存された下書き');
    const html = `
      <div class="menu-section-label">${esc(tr('new_session.quick_start', 'QUICK START (LAZY DRAFT)', 'クイック開始（遅延下書き）'))}</div>
      <button type="button" class="menu-item" data-action="start-draft" data-project-id="">
        <span class="menu-item-left">${monogramHTML('GN', 'neutral')}<span>${esc(tr('new_session.general_scratch', 'General · Scratch', 'General · スクラッチ'))}</span></span>
        <span class="menu-item-meta">${esc(tr('new_session.one_click', '1-click', '1クリック'))}</span>
      </button>
      ${projects.length ? `<div class="menu-sep"></div><div class="menu-section-label">${esc(tr('new_session.recent_projects', 'RECENT PROJECTS (MRU)', '最近のプロジェクト'))}</div>${projRows}` : ''}
      ${drafts.length ? `<div class="menu-sep"></div><div class="menu-section-label">${esc(draftsLabel)} (${drafts.length})</div>${draftRows}` : ''}`;
    openPopover('new-session', html, { anchorEl: anchorEl || el('new-session-btn'), placement: 'bottom-end', width: 272 });
  }

  function openProjectFilterDropdown(anchorEl) {
    const projects = orderedProjects();
    const item = (val, leftHTML, meta, selected) => `
      <button type="button" class="menu-item" role="option" aria-selected="${selected ? 'true' : 'false'}" data-action="set-project-filter" data-filter="${esc(val)}">
        <span class="menu-item-left">${leftHTML}</span>
        <span class="menu-item-meta tabular">${selected ? ico('check', 16) : esc(meta)}</span>
      </button>`;
    const parts = [
      item('ALL', `<span>${esc(tr('sidebar.all_projects', 'All projects', 'すべてのプロジェクト'))}</span>`, 'Alt+1', state.projectFilter === 'ALL'),
      item('GENERAL', `${monogramHTML('GN', 'neutral')}<span>${esc(tr('sidebar.general', 'General', 'General'))} (${visibleProjectSessionCount(null)})</span>`, 'Alt+2', state.projectFilter === 'GENERAL')
    ];
    if (projects.length) {
      parts.push('<div class="menu-sep"></div>');
      projects.forEach((p, idx) => {
        const cnt = visibleProjectSessionCount(p.id);
        const hint = idx + 3 <= 9 ? `Alt+${idx + 3}` : String(cnt);
        parts.push(item(p.monogram, `${monogramHTML(p.monogram, p.accent_token)}<span>${esc(p.display_name)} (${cnt})</span>`, hint, state.projectFilter === p.monogram));
      });
    }
    parts.push('<div class="menu-sep"></div>');
    parts.push(`<button type="button" class="menu-item" data-action="open-projects-modal"><span class="menu-item-left">${ico('folder', 15)}<span>${esc(tr('projects.manage', 'Manage projects…'))}</span></span></button>`);
    openPopover('project-filter', parts.join(''), {
      anchorEl: anchorEl || el('project-filter-btn'),
      placement: 'bottom-start',
      width: 264,
      role: 'listbox'
    });
  }

  function openHeaderProjectPopover(anchorEl, targetSid) {
    const sess = targetSid ? findSessionByID(targetSid) : activeSessionObj();
    const anchor = anchorEl || el('hdr-proj-btn');
    const manageRow = `<div class="menu-sep"></div>
      <button type="button" class="menu-item" data-action="open-projects-modal"><span class="menu-item-left">${ico('folder', 15)}<span>${esc(tr('projects.manage', 'Manage projects…'))}</span></span></button>`;
    if (!sess) {
      const html = `<div class="popover-card-pad">
        <div class="sb-empty">${esc(tr('menu.project_link_empty', 'Send the first message to materialize this draft session before linking or promoting repos.', 'リポジトリをリンク・昇格する前に、最初のメッセージを送って下書きセッションを作成してください。'))}</div>
      </div>${manageRow}`;
      openPopover('project-link', html, { anchorEl: anchor, placement: 'bottom-start', width: 292, role: 'dialog', focusFirst: false });
      return;
    }
    const isGeneral = !sess.primary_project_id;
    const projects = orderedProjects();
    const linkedSet = new Set(Array.isArray(sess.linked_project_ids) ? sess.linked_project_ids : []);
    const promoteHTML = isGeneral && projects.length
      ? `<div class="menu-section-label">${esc(tr('menu.promote_general_label', 'PROMOTE GENERAL TO PROJECT', 'General をプロジェクトへ昇格'))}</div>
        ${projects.map((p) => `<button type="button" class="menu-item" data-action="promote-project" data-sid="${esc(sess.id)}" data-project-id="${esc(p.id)}">
          <span class="menu-item-left">${monogramHTML(p.monogram, p.accent_token)}<span>${esc(tr('menu.promote_to', 'Promote to {project}', '{project} へ昇格', { project: p.display_name }))}</span></span>
        </button>`).join('')}
        <div class="menu-sep"></div>`
      : '';
    const linkChecks = projects
      .filter((p) => p.id !== sess.primary_project_id)
      .map((p) => `<label class="popover-check-row">
        <input type="checkbox" name="linked-proj" value="${esc(p.id)}"${linkedSet.has(p.id) ? ' checked' : ''} />
        ${monogramHTML(p.monogram, p.accent_token)}
        <span>${esc(p.display_name)}</span>
      </label>`).join('');
    const html = `<div class="popover-card-pad">
      <div class="popover-stat-bar">
        <span>${monogramHTML(sess.monogram, sess.accent_token)} <strong>${esc(sess.display_name)}</strong></span>
        <span>${esc(sess.git_branch || 'scratch')}</span>
      </div>
      ${sess.worktree_path ? `<div class="row-sub">${esc(sess.worktree_path)}</div>` : ''}
    </div>
    ${promoteHTML}
    <div class="menu-section-label">LINKED REPOS (READ-ONLY)</div>
    <div class="popover-checks-wrap">${linkChecks || '<div class="sb-empty">' + esc(tr('menu.no_other_projects', 'No other projects configured.', '他のプロジェクトは未設定です。')) + '</div>'}</div>
    <div class="popover-card-pad">
      <button type="button" class="btn primary sm" data-action="save-project-link" data-sid="${esc(sess.id)}">${esc(tr('menu.apply_links', 'Apply links', 'リンクを適用'))}</button>
    </div>${manageRow}`;
    openPopover('project-link', html, { anchorEl: anchor, placement: 'bottom-start', width: 320, role: 'dialog', focusFirst: false });
  }

  function isSideSessionObj(sess) {
    return Boolean(sess && (
      String(sess.source || '') === 'side_session' ||
      String(sess.task_kind || '') === 'side_session'
    ));
  }

  function roundsSourceLabel(source) {
    const key = source === 'project'
      ? 'swarm_rounds.source_project'
      : (source === 'session' ? 'swarm_rounds.source_session' : 'swarm_rounds.source_global');
    const fallback = source === 'project' ? 'Project' : (source === 'session' ? 'Session' : 'Global');
    const jaFallback = source === 'project' ? 'プロジェクト' : (source === 'session' ? 'セッション' : 'グローバル');
    return tr(key, fallback, jaFallback);
  }

  function sessionRoundsTarget(sess, draftMode) {
    if (draftMode) {
      return {
        isDraft: true,
        id: '',
        plan: state.draftPlanSwarmReviewRounds,
        impl: state.draftImplSwarmReviewRounds
      };
    }
    const s = sess || {};
    return {
      isDraft: false,
      id: String(s.id || ''),
      plan: (s.plan_swarm_review_rounds === undefined ? null : s.plan_swarm_review_rounds),
      impl: (s.impl_swarm_review_rounds === undefined ? null : s.impl_swarm_review_rounds)
    };
  }

  function buildSessionRoundsPopoverHTML(targetSid) {
    const activeSess = activeSessionObj();
    let sess = null;
    let draftMode = false;
    if (targetSid) {
      sess = findSessionByID(targetSid);
    } else if (state.draft && !activeSess) {
      draftMode = true;
    } else {
      sess = activeSess;
    }
    if (!sess && !draftMode) {
      return `<div class="popover-card-pad"><div class="sb-empty">${esc(tr('chat.select_session', 'Select or create a session', 'セッションを選択または作成してください'))}</div></div>`;
    }
    const side = isSideSessionObj(sess);
    const pid = sess ? (sess.primary_project_id || null) : (state.draft ? state.draft.primary_project_id : null);
    const project = pid && typeof projectByID === 'function' ? projectByID(pid) : null;
    const target = sessionRoundsTarget(sess, draftMode);
    const sessionOverride = draftMode
      ? { plan_swarm_review_rounds: target.plan, impl_swarm_review_rounds: target.impl }
      : sess;
    const resolved = typeof AceLab.resolveSwarmReviewPolicy === 'function'
      ? AceLab.resolveSwarmReviewPolicy(state.settings, project, sessionOverride)
      : { plan_rounds: 1, impl_rounds: 2, plan_source: 'global', impl_source: 'global', planRounds: 1, implRounds: 2 };
    const parentResolved = typeof AceLab.resolveSwarmReviewPolicy === 'function'
      ? AceLab.resolveSwarmReviewPolicy(state.settings, project, null)
      : resolved;
    const planVal = typeof AceLab.isValidSwarmReviewRounds === 'function' && AceLab.isValidSwarmReviewRounds(target.plan) ? target.plan : null;
    const implVal = typeof AceLab.isValidSwarmReviewRounds === 'function' && AceLab.isValidSwarmReviewRounds(target.impl) ? target.impl : null;
    const shortFn = typeof AceLab.formatSwarmReviewRoundsShort === 'function'
      ? AceLab.formatSwarmReviewRoundsShort
      : (v) => String(v);
    const summary = tr(
      'swarm_rounds.effective_summary',
      'Plan: {plan} · Impl: {impl}',
      '計画: {plan} · 実装: {impl}',
      { plan: shortFn(resolved.plan_rounds), impl: shortFn(resolved.impl_rounds) }
    );
    const sourceSummary = tr(
      'swarm_rounds.source_summary',
      'Source: Plan {plan} · Impl {impl}',
      '適用元: 計画 {plan} · 実装 {impl}',
      { plan: roundsSourceLabel(resolved.plan_source), impl: roundsSourceLabel(resolved.impl_source) }
    );
    const sidAttr = sess && sess.id ? ` data-session-id="${esc(sess.id)}"` : ' data-draft-rounds="1"';
    const disabled = side ? ' disabled' : '';
    const planInherited = `${roundsSourceLabel(parentResolved.plan_source || 'global')}: ${typeof AceLab.formatSwarmReviewRounds === 'function' ? AceLab.formatSwarmReviewRounds(parentResolved.plan_rounds) : String(parentResolved.plan_rounds)}`;
    const implInherited = `${roundsSourceLabel(parentResolved.impl_source || 'global')}: ${typeof AceLab.formatSwarmReviewRounds === 'function' ? AceLab.formatSwarmReviewRounds(parentResolved.impl_rounds) : String(parentResolved.impl_rounds)}`;
    const renderControl = (kind, field, value, inheritedLabel) => {
      if (typeof AceLab.renderSwarmReviewRoundsControlHTML !== 'function') return '';
      const labelKey = kind === 'plan' ? 'session.rounds_plan_label' : 'session.rounds_impl_label';
      const labelFallback = kind === 'plan' ? 'Plan Swarm' : 'Implementation Swarm';
      const jaFallback = kind === 'plan' ? '計画スウォーム' : '実装スウォーム';
      const aria = tr(labelKey, labelFallback, jaFallback);
      const attrs = { 'data-session-rounds-field': field };
      if (sess && sess.id) attrs['data-session-id'] = sess.id;
      else attrs['data-draft-rounds'] = '1';
      const customAttrs = { 'data-session-rounds-custom': field };
      if (sess && sess.id) customAttrs['data-session-id'] = sess.id;
      else customAttrs['data-draft-rounds'] = '1';
      return AceLab.renderSwarmReviewRoundsControlHTML({
        id: `session-rounds-${kind}`,
        ariaLabel: aria,
        value,
        allowInherit: true,
        inheritedValue: kind === 'plan' ? parentResolved.plan_rounds : parentResolved.impl_rounds,
        inheritedLabel,
        scope: 'session',
        kind,
        action: 'session-rounds-seg',
        attrs,
        customInputId: `session-rounds-${kind}-custom`,
        customAttrs,
        disabled: side
      });
    };
    const planLabel = tr('session.rounds_plan_label', 'Plan Swarm', '計画スウォーム');
    const implLabel = tr('session.rounds_impl_label', 'Implementation Swarm', '実装スウォーム');
    const sideNote = side
      ? `<div class="row-sub swarm-rounds-readonly-note">${esc(tr('swarm_rounds.readonly_side', 'Side sessions are read-only; review rounds cannot be edited.', 'サイドセッションは参照専用のためレビュー回数を編集できません。'))}</div>`
      : '';
    const title = tr('session.rounds_title', 'SWARM REVIEW ROUNDS', 'スウォームレビュー回数');
    const body = `<div class="popover-card-pad swarm-rounds-pop">
      <div class="menu-section-label">${esc(title)}</div>
      <div class="swarm-rounds-pop-summary tabular">${esc(summary)}</div>
      <div class="row-sub swarm-rounds-pop-source"${sidAttr}>${esc(sourceSummary)}</div>
      ${sideNote}
      <div class="row-sub">${esc(planLabel)}</div>
      ${renderControl('plan', 'plan_swarm_review_rounds', planVal, planInherited)}
      <div class="row-sub">${esc(implLabel)}</div>
      ${renderControl('impl', 'impl_swarm_review_rounds', implVal, implInherited)}
    </div>`;
    return body;
  }

  function openSessionRoundsPopover(anchorEl, targetSid) {
    const anchor = anchorEl || el('session-rounds-btn');
    const html = buildSessionRoundsPopoverHTML(targetSid || (state.currentSessionId || ''));
    openPopover('session-rounds', html, {
      anchorEl: anchor,
      placement: 'bottom-end',
      width: 316,
      role: 'dialog',
      focusFirst: false
    });
  }

  function openSessionMenuDropdown(anchorEl) {
    const sess = activeSessionObj();
    const unatt = activeUnattended();
    const isArch = Boolean(sess && (sess.archived || sess.attention_state === 'archived'));
    const latestTurn = (state.checkpoints && state.checkpoints.length)
      ? state.checkpoints[0].turn_seq
      : (sess ? (sess.turn_count || 0) : 0);

    const renameRow = sess
      ? `<button type="button" class="menu-item" data-action="ctx-rename" data-sid="${esc(sess.id)}">
          <span class="menu-item-left">${ico('edit', 16)}<span>${esc(tr('session.rename', 'Rename session…', 'セッション名を変更…'))}</span></span>
        </button>`
      : '';
    const copyIdRow = sess
      ? `<button type="button" class="menu-item" data-action="ctx-copy-session-id" data-sid="${esc(sess.id)}">
          <span class="menu-item-left">${ico('copy', 16)}<span>${esc(tr('session.copy_id', 'Copy session ID', 'セッションIDをコピー'))}</span></span>
        </button>`
      : '';
    const pinnedNow = sess ? isSessionPinned(sess) : false;
    const pinRow = sess && !isArch
      ? `<button type="button" class="menu-item" data-action="toggle-pin-session" data-sid="${esc(sess.id)}">
          <span class="menu-item-left">${ico(pinnedNow ? 'pin-filled' : 'pin', 16)}<span>${esc(pinnedNow ? tr('sidebar.unpin_session', 'Unpin session', 'ピン留めを解除') : tr('sidebar.pin_session', 'Pin session', 'セッションをピン留め'))}</span></span>
        </button>`
      : '';
    let roundsRow = '';
    if (sess && !isSideSessionObj(sess)) {
      const projForRounds = sess.primary_project_id && typeof projectByID === 'function' ? projectByID(sess.primary_project_id) : null;
      const pol = typeof AceLab.resolveSwarmReviewPolicy === 'function'
        ? AceLab.resolveSwarmReviewPolicy(state.settings, projForRounds, sess)
        : null;
      const shortFn = typeof AceLab.formatSwarmReviewRoundsShort === 'function'
        ? AceLab.formatSwarmReviewRoundsShort
        : (v) => String(v);
      const meta = pol ? `${shortFn(pol.plan_rounds)}·${shortFn(pol.impl_rounds)}` : '';
      roundsRow = `<button type="button" class="menu-item" data-action="open-session-rounds" data-sid="${esc(sess.id)}">
          <span class="menu-item-left">${ico('sliders', 15)}<span>${esc(tr('session.rounds_btn', 'Swarm rounds', 'スウォーム回数'))}</span></span>
          <span class="menu-item-meta tabular">${esc(meta)}</span>
        </button>`;
    }
    const rewindRow = sess && state.checkpoints && state.checkpoints.length > 0
      ? `<button type="button" class="menu-item" data-action="open-rewind" data-turn-seq="${latestTurn}">
          <span class="menu-item-left">${ico('rewind', 16)}<span>${esc(tr('session.rewind', 'Rewind checkpoint…', 'チェックポイントへ戻る…'))}</span></span>
          <span class="menu-item-meta tabular">${esc(tr('menu.turn_meta', 'Turn #{turn}', 'ターン #{turn}', { turn: latestTurn }))}</span>
        </button>`
      : '';
    const handoffRow = sess
      ? `<button type="button" class="menu-item" data-action="run-compact" data-sid="${esc(sess.id)}">
          <span class="menu-item-left">${ico('layers', 16)}<span>${esc(tr('session.compact', 'Compact context', 'コンテキストを圧縮'))}</span></span>
          <span class="menu-item-meta">/compact</span>
        </button>
        <button type="button" class="menu-item" data-action="run-handoff" data-sid="${esc(sess.id)}">
          <span class="menu-item-left">${ico('sparkles', 16)}<span>${esc(tr('session.compact_handoff', 'Compact & handoff', '圧縮して引き継ぎ'))}</span></span>
          <span class="menu-item-meta">/handoff</span>
        </button>`
      : '';
    const exportRow = sess
      ? `<button type="button" class="menu-item" data-action="export-md">
          <span class="menu-item-left">${ico('export', 16)}<span>${esc(tr('session.export_md', 'Export Markdown', 'Markdownで書き出す'))}</span></span>
        </button>`
      : '';
    const archiveLabel = isArch
      ? tr('session.unarchive', 'Unarchive session', 'アーカイブを解除')
      : tr('session.archive', 'Archive session', 'セッションをアーカイブ');
    const archiveDelete = sess
      ? `<div class="menu-sep"></div>
        <button type="button" class="menu-item" data-action="ctx-archive" data-sid="${esc(sess.id)}">
          <span class="menu-item-left">${ico('archive', 16)}<span>${esc(archiveLabel)}</span></span>
        </button>
        <button type="button" class="menu-item danger" data-action="ctx-delete" data-sid="${esc(sess.id)}" data-armed="0">
          <span class="menu-item-left">${ico('trash', 16)}<span>${esc(tr('session.delete', 'Delete session', 'セッションを削除'))}</span></span>
        </button>`
      : '';

    const html = `
      ${renameRow}
      ${copyIdRow}
      ${pinRow}
      ${roundsRow}
      <button type="button" class="menu-item" data-action="toggle-unattended">
        <span class="menu-item-left">${ico('moon', 16)}<span>${esc(tr('session.unattended_auto', 'Unattended Auto', '無人自動実行'))}</span></span>
        <span class="${unatt ? 'menu-badge-purple' : 'menu-item-meta'}">${unatt ? 'ON' : 'OFF'}</span>
      </button>
      ${rewindRow}
      ${handoffRow}
      ${exportRow}
      ${archiveDelete}`;
    openPopover('session-menu', html, { anchorEl: anchorEl || el('session-menu-btn'), placement: 'bottom-end', width: 256 });
  }

  async function openModelDropdown(anchorEl) {
    if (availableModelChoices().length === 0 && !state.opsData && typeof AceLab.loadOps === 'function') {
      try {
        await AceLab.loadOps();
      } catch (err) {
        showToast(err.message, true);
      }
    }
    const choices = availableModelChoices();
    const curModel = activeModelID();
    const curEng = activeEngineID();
    const rows = choices.length
      ? choices.map((m, idx) => {
        const same = m.model_id === curModel && (!curEng || !m.engine_id || m.engine_id === curEng);
        const primaryLabel = m.display_name || m.model_id;
        const metaParts = [];
        if (m.display_name && m.display_name !== m.model_id) metaParts.push(m.model_id);
        if (m.engine_id) metaParts.push(m.engine_id);
        if (m.steer) metaParts.push('steer');
        const subHTML = metaParts.length
          ? `<span class="menu-item-sub">${esc(metaParts.join(' · '))}</span>`
          : '';
        return `<button type="button" class="menu-item" data-action="apply-model" data-idx="${idx}" data-model-id="${esc(m.model_id)}" data-engine-id="${esc(m.engine_id || '')}">
          <span class="menu-item-col">
            <span><strong>${esc(primaryLabel)}</strong></span>
            ${subHTML}
          </span>
          ${same ? `<span class="menu-badge-ok">${ico('check', 16)}</span>` : ''}
        </button>`;
      }).join('')
      : `<div class="sb-empty">${esc(tr('menu.no_models', 'No models configured.', 'モデルは未設定です。'))}</div>`;
    const html = `<div class="menu-section-label">${esc(tr('menu.model_section', 'MODEL', 'モデル'))}</div>${rows}`;
    openPopover('models', html, { anchorEl: anchorEl || el('model-btn'), placement: 'top-start', width: 320 });
  }

  function openEffortDropdown(anchorEl) {
    const choice = findModelChoice(activeModelID(), activeEngineID());
    if (!choice || !Array.isArray(choice.efforts) || choice.efforts.length === 0) return;
    const curEffort = activeEffort();
    const rows = choice.efforts.map((eff) => {
      const same = eff === curEffort;
      return `<button type="button" class="menu-item" data-action="select-effort" data-effort="${esc(eff)}">
        <span class="menu-item-left"><span>${esc(formatEffortLabel(eff))}</span></span>
        ${same ? `<span class="menu-badge-ok">${ico('check', 16)}</span>` : ''}
      </button>`;
    }).join('');
    const html = `<div class="menu-section-label">${esc(tr('menu.reasoning_effort_section', 'REASONING EFFORT', '推論強度'))}</div>${rows}`;
    openPopover('effort', html, { anchorEl: anchorEl || el('effort-btn'), placement: 'top-start', width: 204 });
  }

  function isReadOnlyModelChoice(choice) {
    if (!choice || typeof choice !== 'object') return true;
    if (choice.read_only === true || choice.edit_strategy_mode === 'read_only') return true;
    if (choice.role === 'reviewer') return true;
    const profId = String(choice.behavior_profile_id || choice.behavior_profile || '').trim();
    if (profId && state.opsData && state.opsData.engine_inspector && state.opsData.engine_inspector.profiles) {
      const prof = state.opsData.engine_inspector.profiles[profId];
      if (prof && prof.edit_strategy && prof.edit_strategy.mode === 'read_only') {
        return true;
      }
    }
    return false;
  }

  function isSwarmRunActive(run) {
    if (!run || typeof run !== 'object') return false;
    const st = String(run.status || '').toLowerCase();
    return st === 'queued' || st === 'running' || st === 'adjudicating' || st === 'synthesizing';
  }

  function activeSwarmCount() {
    const ws = state.workersSummary || null;
    const summaryCount = (ws && typeof ws.active_swarms === 'number' && Number.isFinite(ws.active_swarms) && ws.active_swarms > 0)
      ? Math.trunc(ws.active_swarms)
      : 0;
    const runs = Array.isArray(state.swarms)
      ? state.swarms
      : (Array.isArray(state.activeSwarms) ? state.activeSwarms : []);
    let listCount = 0;
    for (let i = 0; i < runs.length; i++) {
      if (isSwarmRunActive(runs[i])) listCount++;
    }
    return Math.max(summaryCount, listCount);
  }

  function formatQuotaUsd(val) {
    const n = Number(val);
    if (!Number.isFinite(n) || n < 0) return '$0.00';
    return `$${n.toFixed(2)}`;
  }

  function formatBucketSpend(b) {
    const parts = [];
    const dailyLim = Number(b.daily_limit_usd || 0);
    const dailyUsed = Number(b.daily_used_usd || 0);
    const rollLim = Number(b.rolling_24h_limit_usd || 0);
    const rollUsed = Number(b.rolling_24h_used_usd || 0);
    const monthLim = Number(b.monthly_limit_usd || 0);
    const monthUsed = Number(b.monthly_used_usd || 0);

    if (dailyLim > 0) {
      parts.push(`${formatQuotaUsd(dailyUsed)}/${formatQuotaUsd(dailyLim)}/d`);
    } else if (rollLim > 0) {
      parts.push(`${formatQuotaUsd(rollUsed)}/${formatQuotaUsd(rollLim)}/24h`);
    } else if (monthLim > 0) {
      parts.push(`${formatQuotaUsd(monthUsed)}/${formatQuotaUsd(monthLim)}/mo`);
    } else if (dailyUsed > 0) {
      parts.push(`${formatQuotaUsd(dailyUsed)}/d`);
    } else if (rollUsed > 0) {
      parts.push(`${formatQuotaUsd(rollUsed)}/24h`);
    } else if (monthUsed > 0) {
      parts.push(`${formatQuotaUsd(monthUsed)}/mo`);
    } else if (typeof b.remaining_ratio === 'number' && Number.isFinite(b.remaining_ratio)) {
      parts.push(`${Math.round(Math.max(0, Math.min(1, b.remaining_ratio)) * 100)}%`);
    } else {
      parts.push(String(b.mode || 'tracked'));
    }

    if (dailyLim > 0 && monthLim > 0) {
      parts.push(`${formatQuotaUsd(monthUsed)}/${formatQuotaUsd(monthLim)}/mo`);
    }
    return parts.join(' · ');
  }

  function buildQuotaBucketsHTML() {
    if (!Array.isArray(state.quotaBuckets) || state.quotaBuckets.length === 0) return '';
    const rows = state.quotaBuckets.map((b) => {
      if (!b || typeof b !== 'object') return '';
      const name = String(b.bucket || b.name || 'default');
      const blocked = b.allowed === false;
      const warn = Boolean(b.quota_warning);
      const dotCls = blocked ? 'red' : (warn ? 'yellow' : 'green');
      const spend = formatBucketSpend(b);
      const rawCache = Number(b.cache_hit_ratio_24h);
      const cachePct = Number.isFinite(rawCache) ? Math.round(Math.max(0, Math.min(1, rawCache)) * 100) : 0;
      const cacheLabel = tr('workers.quota_cache', '24h cache {pct}%', { pct: cachePct });
      const fbParts = [];
      if (b.fallback_engine) fbParts.push(String(b.fallback_engine));
      if (b.fallback_model) fbParts.push(String(b.fallback_model));
      const fbTarget = fbParts.join('/');
      const fbEffort = b.fallback_effort ? ` (${String(b.fallback_effort)})` : '';
      let badgeHTML = '';
      if (blocked || warn) {
        if (fbTarget) {
          badgeHTML = `<span class="menu-badge-warn">${esc(tr('workers.quota_fallback', 'fallback → {target}', { target: fbTarget + fbEffort }))}</span>`;
        } else if (blocked) {
          badgeHTML = `<span class="menu-badge-warn">${esc(tr('workers.quota_limit', 'limit reached'))}</span>`;
        } else {
          badgeHTML = `<span class="menu-badge-warn">${esc(tr('workers.quota_warn', 'quota warn'))}</span>`;
        }
      }
      const titleAttr = b.reason ? ` title="${esc(b.reason)}"` : '';
      return `<div class="list-row popover-worker-row popover-quota-row"${titleAttr}>
        <div class="row-main">
          <div class="row-title"><i class="sdot ${dotCls}"></i><span>${esc(name)}</span></div>
          <div class="row-sub tabular">${esc(spend)} · ${esc(cacheLabel)}</div>
        </div>
        ${badgeHTML}
      </div>`;
    }).filter(Boolean).join('');
    if (!rows) return '';
    return `<div class="menu-sep"></div>
      <div class="menu-section-label">${esc(tr('workers.quota_buckets', 'QUOTA BUCKETS'))}</div>
      <div class="popover-quota-list">${rows}</div>`;
  }

  function buildWorkersPopoverHTML() {
    const ws = state.workersSummary || { warm: 0, max_warm: 0, running: 0 };
    const worstQ = lowestQuota();
    const qPct = worstQ ? Math.round(Math.max(0, Math.min(1, worstQ.remaining_ratio)) * 100) : 100;
    const qFillCls = worstQ && worstQ.remaining_ratio <= 0.05 ? 'low' : (worstQ && worstQ.remaining_ratio <= 0.30 ? 'warn' : '');
    const running = state.sessionsBuckets.active_now || [];
    const activeSwarms = activeSwarmCount();
    const swarmStatHTML = activeSwarms > 0
      ? `<span>${esc(tr('workers.swarms', 'Swarms'))}: <strong>${activeSwarms}</strong></span>`
      : '';
    const rows = running.length
      ? running.map((s) => {
        const isStopping = Boolean(state.stoppingSessions && state.stoppingSessions.has(s.id));
        const btnIco = isStopping ? ico('spinner', 14, 'ico-spin') : ico('stop', 16);
        const btnLabel = isStopping ? tr('menu.stopping', 'Stopping…', '停止中…') : tr('menu.stop', 'Stop', '停止');
        return `<div class="list-row popover-worker-row">
        <div class="row-main">
          <div class="row-title">${monogramHTML(s.monogram, s.accent_token)}<span>${esc(s.title)}</span></div>
          <div class="row-sub">${esc(s.engine_id || '')} · ${esc(s.model_id || '')} · ${esc(s.attention_state)}</div>
        </div>
        <button type="button" class="btn soft-red sm" data-action="stop-specific" data-sid="${esc(s.id)}"${isStopping ? ' disabled' : ''}>${btnIco}<span>${esc(btnLabel)}</span></button>
      </div>`;
      }).join('')
      : `<div class="sb-empty">${esc(tr('menu.zero_workers', '0 active workers running.', '稼働中のワーカーはありません。'))}</div>`;
    const activeCount = Math.max(running.length, ws.warm || 0) + activeSwarms;
    let stopAllLabel = tr('workers.stop_all', 'Stop All ({count})', { count: activeCount });
    if (activeCount === 0) {
      state.stopAllToken = null;
      state.stopAllArmedLabel = null;
    } else if (state.stopAllToken) {
      stopAllLabel = tr('workers.confirm_stop_all', 'Confirm Stop All ({count})', { count: activeCount });
      state.stopAllArmedLabel = stopAllLabel;
    }
    const stopAllDisabled = Boolean(state.stopAllInFlight) ? ' disabled' : '';
    const stopAllBtn = activeCount > 0
      ? `<div class="btn-row modal-foot"><button type="button" class="btn soft-red sm" id="stop-all-btn" data-action="stop-all"${stopAllDisabled}>${esc(stopAllLabel)}</button></div>`
      : '';
    const quotaBucketsHTML = buildQuotaBucketsHTML();
    return `<div class="popover-card-pad">
      <div class="popover-stat-bar tabular">
        <span>${esc(tr('menu.stat_warm', 'Warm', 'ウォーム'))} <strong>${ws.warm || 0}/${ws.max_warm || 0}</strong></span>
        <span>${esc(tr('menu.stat_quota', 'Quota', 'クォータ'))} ${qPct}% <span class="quota-mini"><span class="quota-fill ${qFillCls}" style="width:${qPct}%"></span><span class="quota-5pct"></span></span></span>
        <span>${esc(tr('menu.stat_leases', 'Leases: {count}', 'リース: {count}', { count: (state.offloadLeases || []).length }))}</span>
        ${swarmStatHTML}
      </div>
      ${rows}
      ${quotaBucketsHTML}
      ${stopAllBtn}
    </div>`;
  }

  function openWorkersPopover(anchorEl) {
    openPopover('workers', buildWorkersPopoverHTML(), {
      anchorEl: anchorEl || el('top-workers-btn'),
      placement: isPhoneViewport() ? 'bottom-end' : 'bottom-start',
      width: 344,
      role: 'dialog',
      focusFirst: false
    });
  }

  /**
   * Capture the currently focused element inside a popover host so it can be restored after re-render.
   * @param {HTMLElement | null} host
   * @returns {{ selector?: string, id?: string } | null}
   */
  function capturePopoverFocusTarget(host) {
    if (!host || typeof document === 'undefined' || !document) return null;
    /** @type {HTMLElement | null} */
    const active = /** @type {any} */ (document.activeElement);
    if (!active || active === host) return null;
    const isInside = typeof host.contains === 'function' ? host.contains(active) : false;
    if (!isInside) return null;
    if (active.id === 'stop-all-btn') {
      return { selector: '#stop-all-btn', id: 'stop-all-btn' };
    }
    const action = (active.dataset && active.dataset.action)
      || (typeof active.getAttribute === 'function' ? active.getAttribute('data-action') : '');
    const sid = (active.dataset && active.dataset.sid)
      || (typeof active.getAttribute === 'function' ? active.getAttribute('data-sid') : '');
    if (action === 'stop-specific' && sid) {
      const escapedSid = String(sid).replace(/\\/g, '\\\\').replace(/"/g, '\\"');
      return { selector: `[data-action="stop-specific"][data-sid="${escapedSid}"]` };
    }
    if (active.id) {
      return { id: String(active.id) };
    }
    return null;
  }

  function restorePopoverFocusTarget(host, focusTarget) {
    if (!host || !focusTarget) return;
    let next = null;
    if (focusTarget.selector && typeof host.querySelector === 'function') {
      try {
        next = host.querySelector(focusTarget.selector);
      } catch (err) {
        next = null;
      }
    }
    if (!next && focusTarget.id) {
      const byId = el(focusTarget.id);
      if (byId && (typeof host.contains !== 'function' || host.contains(byId))) {
        next = byId;
      }
    }
    if (next && !next.disabled && typeof next.focus === 'function') {
      next.focus();
    }
  }

  function refreshWorkersPopover() {
    if (!state.popover || state.popover.kind !== 'workers') return;
    const host = el('popover-host');
    if (!host || host.hidden) return;
    const html = buildWorkersPopoverHTML();
    const focusTarget = capturePopoverFocusTarget(host);
    const changed = typeof setHTMLIfChanged === 'function'
      ? setHTMLIfChanged(host, html)
      : (host.innerHTML !== html ? ((host.innerHTML = html), (host._renderedHTML = html), true) : false);
    if (!changed) return;
    restorePopoverFocusTarget(host, focusTarget);
    const anchor = state.popover.anchorEl || state.popover.anchor || (state.popover.opts && state.popover.opts.anchorEl) || null;
    if (anchor && anchor.isConnected !== false) {
      const posOpts = Object.assign({}, state.popover.opts || {}, { anchorEl: anchor });
      positionPopover(host, posOpts);
    }
  }

  function openFlowQuickProjectDropdown(anchorEl) {
    const projects = orderedProjects();
    const currentProj = String(state.flowQuickProject || '');
    const item = (pid, leftHTML, selected) => `
      <button type="button" class="menu-item" role="option" aria-selected="${selected ? 'true' : 'false'}" data-action="flow-quick-set-project" data-project-id="${esc(pid)}">
        <span class="menu-item-left">${leftHTML}</span>
        <span class="menu-item-meta">${selected ? ico('check', 16) : ''}</span>
      </button>`;
    const parts = [
      item('', `${monogramHTML('GN', 'neutral')}<span>${esc(tr('sidebar.general', 'General'))}</span>`, currentProj === '')
    ];
    if (projects.length > 0) {
      parts.push('<div class="menu-sep"></div>');
      for (const p of projects) {
        parts.push(item(p.id, `${monogramHTML(p.monogram, p.accent_token)}<span>${esc(p.display_name)}</span>`, currentProj === p.id));
      }
    }
    openPopover('flow-quick-project', parts.join(''), {
      anchorEl: anchorEl || el('flow-quick-proj-btn'),
      placement: 'top-start',
      width: 248,
      role: 'listbox'
    });
  }

  function openPhoneComposePopover(anchorEl) {
    const mode = activeMode();
    const unatt = activeUnattended();
    const sess = activeSessionObj();
    const busy = isSessionBusy(sess) || Boolean(AceLab.isDraftCreating && AceLab.isDraftCreating(state.draft));
    const modelChoice = findModelChoice(activeModelID(), activeEngineID());
    const modelDisplay = (modelChoice && modelChoice.display_name) || activeModelID();
    const efforts = (modelChoice && Array.isArray(modelChoice.efforts)) ? modelChoice.efforts : [];
    const curEffort = activeEffort();
    const effortSection = efforts.length > 0
      ? `<div class="menu-section-label">${esc(tr('menu.effort_section', 'EFFORT', '推論強度'))}</div>
        <div class="phone-effort-row">${efforts.map((eff) =>
          `<button type="button" class="phone-effort-btn${eff === curEffort ? ' active' : ''}" data-action="select-effort" data-effort="${esc(eff)}"${busy ? ' disabled' : ''}>${esc(formatEffortLabel(eff))}</button>`
        ).join('')}</div>`
      : '';
    const queueRow = busy
      ? `<button type="button" class="menu-item" data-action="compose-queue"><span class="menu-item-left">${ico('plus', 15)}<span>${esc(tr('menu.queue_next_turn', 'Queue for next turn', '次のターン向けに予約'))}</span></span></button>`
      : '';
    const html = `
      <button type="button" class="menu-item" data-action="trigger-attach">
        <span class="menu-item-left">${ico('paperclip', 15)}<span>${esc(tr('menu.attach_file', 'Attach file / screenshot', 'ファイル・スクリーンショットを添付'))}</span></span>
      </button>
      <div class="popover-card-pad popover-mode-pad">
        <button type="button" class="mode-seg mode-seg-full" role="switch" aria-checked="${mode === 'act' ? 'true' : 'false'}" aria-label="${esc(tr('menu.mode_toggle_aria', 'Toggle Ask or Act mode', '相談・実行モードを切り替え'))}" data-action="toggle-mode">
          <span class="mode-btn${mode === 'ask_plan' ? ' active-ask' : ''}">Ask</span>
          <span class="mode-btn${mode === 'act' ? ' active-act' : ''}">Act</span>
        </button>
      </div>
      ${effortSection}
      <button type="button" class="menu-item" data-action="open-models-from-phone">
        <span class="menu-item-left">${ico('sparkles', 15)}<span>${esc(tr('menu.model', 'Model', 'モデル'))}</span></span>
        <span class="menu-item-meta">${esc(modelDisplay)}</span>
      </button>
      <button type="button" class="menu-item" data-action="toggle-unattended">
        <span class="menu-item-left">${ico('moon', 15)}<span>${esc(tr('session.unattended_auto', 'Unattended Auto', '無人自動実行'))}</span></span>
        <span class="${unatt ? 'menu-badge-purple' : 'menu-item-meta'}">${unatt ? esc(tr('menu.on', 'ON', 'オン')) : esc(tr('menu.off', 'OFF', 'オフ'))}</span>
      </button>
      ${queueRow}`;
    openPopover('phone-compose', html, {
      anchorEl: anchorEl || el('phone-compose-menu-btn'),
      placement: 'top-start',
      width: 276
    });
  }

  function openSplitSendPopover(anchorEl) {
    const html = `<button type="button" class="menu-item" data-action="send-msg" data-delivery="queue">
      <span class="menu-item-left">${ico('plus', 15)}<span>${esc(tr('menu.queue_next_turn', 'Queue for next turn', '次のターン向けに予約'))}</span></span>
    </button>`;
    openPopover('split-send', html, {
      anchorEl: anchorEl || el('split-more-btn'),
      placement: 'top-end',
      width: 210
    });
  }

  function openMobileMorePopover(anchorEl) {
    const proposals = (state.knowledgeData && Array.isArray(state.knowledgeData.proposals))
      ? state.knowledgeData.proposals
      : ((state.opsData && Array.isArray(state.opsData.knowledge_proposals)) ? state.opsData.knowledge_proposals : []);
    let pendingCount = 0;
    for (let i = 0; i < proposals.length; i++) {
      const p = proposals[i];
      if (p && p.status === 'pending') pendingCount++;
    }

    const activeSwarms = activeSwarmCount();
    const isSwarm = state.view === 'swarm';
    const isKnowledge = state.view === 'knowledge';
    const isProfiles = state.view === 'profiles';
    const isSettings = state.view === 'settings';

    const swarmRight = isSwarm
      ? `<span class="menu-badge-ok">${ico('check', 16)}</span>`
      : (activeSwarms > 0 ? `<span class="menu-item-meta tabular">${activeSwarms}</span>` : '');

    const knowledgeRight = isKnowledge
      ? `<span class="menu-badge-ok">${ico('check', 16)}</span>`
      : (pendingCount > 0 ? `<span class="menu-item-meta tabular">${pendingCount}</span>` : '');

    const html = `
      <div class="menu-section-label">${esc(tr('nav.more_menu', 'More navigation'))}</div>
      <button type="button" class="menu-item" data-action="more-nav-select" data-view="swarm"${isSwarm ? ' aria-current="page"' : ''}>
        <span class="menu-item-left">${ico('target', 16)}<span>${esc(tr('nav.swarm', 'Swarm'))}</span></span>
        ${swarmRight}
      </button>
      <button type="button" class="menu-item" data-action="more-nav-select" data-view="knowledge"${isKnowledge ? ' aria-current="page"' : ''}>
        <span class="menu-item-left">${ico('book', 16)}<span>${esc(tr('nav.knowledge', 'Knowledge'))}</span></span>
        ${knowledgeRight}
      </button>
      <button type="button" class="menu-item" data-action="more-nav-select" data-view="profiles"${isProfiles ? ' aria-current="page"' : ''}>
        <span class="menu-item-left">${ico('layers', 16)}<span>${esc(tr('nav.profiles', 'Profiles'))}</span></span>
        ${isProfiles ? `<span class="menu-badge-ok">${ico('check', 16)}</span>` : ''}
      </button>
      <button type="button" class="menu-item" data-action="more-nav-select" data-view="settings"${isSettings ? ' aria-current="page"' : ''}>
        <span class="menu-item-left">${ico('settings', 16)}<span>${esc(tr('nav.settings', 'Settings'))}</span></span>
        ${isSettings ? `<span class="menu-badge-ok">${ico('check', 16)}</span>` : ''}
      </button>`;
    openPopover('more-nav', html, {
      anchorEl: anchorEl || el('bnav-more-btn'),
      placement: 'top-end',
      width: 228
    });
  }

  /* ===== Right-Click Context Menus (contextmenu + Shift+F10) ===== */
  function openSessionContextMenu(sid, pt) {
    const s = findSessionByID(sid);
    if (!s) return;
    const isArch = Boolean(s.archived || s.attention_state === 'archived');
    const busy = isSessionBusy(s);
    const pinnedCtx = isSessionPinned(s);
    const pinCtxItem = isArch
      ? ''
      : `<button type="button" class="menu-item" data-action="toggle-pin-session" data-sid="${esc(sid)}">
        <span class="menu-item-left">${ico(pinnedCtx ? 'pin-filled' : 'pin', 15)}<span>${esc(pinnedCtx ? tr('sidebar.unpin_session', 'Unpin session', 'ピン留めを解除') : tr('sidebar.pin_session', 'Pin session', 'セッションをピン留め'))}</span></span>
      </button>`;
    const roundsCtxItem = isSideSessionObj(s)
      ? ''
      : `<button type="button" class="menu-item" data-action="ctx-session-rounds" data-sid="${esc(sid)}">
        <span class="menu-item-left">${ico('sliders', 15)}<span>${esc(tr('session.rounds_btn', 'Swarm rounds', 'スウォーム回数'))}</span></span>
      </button>`;
    const html = `
      <button type="button" class="menu-item" data-action="ctx-open-session" data-sid="${esc(sid)}">
        <span class="menu-item-left">${ico('chat', 15)}<span>${esc(tr('menu.open_session', 'Open session', 'セッションを開く'))}</span></span>
      </button>
      <button type="button" class="menu-item" data-action="ctx-rename" data-sid="${esc(sid)}">
        <span class="menu-item-left">${ico('edit', 15)}<span>${esc(tr('menu.rename_session', 'Rename session…', 'セッション名を変更…'))}</span></span>
      </button>
      <button type="button" class="menu-item" data-action="ctx-copy-session-id" data-sid="${esc(sid)}">
        <span class="menu-item-left">${ico('copy', 15)}<span>${esc(tr('session.copy_id', 'Copy session ID', 'セッションIDをコピー'))}</span></span>
      </button>
      ${pinCtxItem}
      ${roundsCtxItem}
      <button type="button" class="menu-item" data-action="ctx-toggle-unatt" data-sid="${esc(sid)}">
        <span class="menu-item-left">${ico('moon', 15)}<span>${esc(tr('menu.toggle_unattended', 'Toggle Unattended', '無人実行を切り替え'))}</span></span>
        <span class="${s.unattended_mode ? 'menu-badge-purple' : 'menu-item-meta'}">${s.unattended_mode ? esc(tr('menu.on', 'ON', 'オン')) : esc(tr('menu.off', 'OFF', 'オフ'))}</span>
      </button>
      <button type="button" class="menu-item" data-action="ctx-project-link" data-sid="${esc(sid)}">
        <span class="menu-item-left">${ico('link', 15)}<span>${s.primary_project_id ? esc(tr('menu.linked_repos', 'Linked repos…', 'リンク済みリポジトリ…')) : esc(tr('menu.promote_project', 'Promote to project…', 'プロジェクトへ昇格…'))}</span></span>
      </button>
      <button type="button" class="menu-item" data-action="run-compact" data-sid="${esc(sid)}">
        <span class="menu-item-left">${ico('layers', 15)}<span>${esc(tr('session.compact', 'Compact context', 'コンテキストを圧縮'))}</span></span>
        <span class="menu-item-meta">/compact</span>
      </button>
      <button type="button" class="menu-item" data-action="run-handoff" data-sid="${esc(sid)}">
        <span class="menu-item-left">${ico('sparkles', 15)}<span>${esc(tr('session.compact_handoff', 'Compact &amp; handoff', '圧縮して引き継ぎ'))}</span></span>
        <span class="menu-item-meta">/handoff</span>
      </button>
      ${busy ? `<button type="button" class="menu-item" data-action="stop-specific" data-sid="${esc(sid)}"><span class="menu-item-left">${ico('stop', 16)}<span>${esc(tr('menu.stop_worker', 'Stop worker', 'ワーカーを停止'))}</span></span></button>` : ''}
      <div class="menu-sep"></div>
      <button type="button" class="menu-item" data-action="ctx-archive" data-sid="${esc(sid)}">
        <span class="menu-item-left">${ico('archive', 15)}<span>${isArch ? esc(tr('session.unarchive', 'Unarchive session', 'アーカイブを解除')) : esc(tr('session.archive', 'Archive session', 'セッションをアーカイブ'))}</span></span>
      </button>
      <button type="button" class="menu-item danger" data-action="ctx-delete" data-sid="${esc(sid)}" data-armed="0">
        <span class="menu-item-left">${ico('trash', 15)}<span>${esc(tr('session.delete', 'Delete session', 'セッションを削除'))}</span></span>
      </button>`;
    openPopover('ctx-session', html, { point: pt, width: 242 });
  }

  function openTurnContextMenu(evSeq, turnSeq, codeEl, pt) {
    const copyCode = codeEl
      ? `<button type="button" class="menu-item" data-action="ctx-copy-code">
          <span class="menu-item-left">${ico('copy', 15)}<span>${esc(tr('menu.copy_code_block', 'Copy code block', 'コードブロックをコピー'))}</span></span>
        </button>`
      : '';
    const hasRewind = Number(turnSeq) > 0 && state.currentSessionId && Array.isArray(state.checkpoints) && state.checkpoints.length > 0;
    const rewindRow = hasRewind
      ? `<button type="button" class="menu-item" data-action="open-rewind" data-turn-seq="${Number(turnSeq)}">
          <span class="menu-item-left">${ico('rewind', 15)}<span>${esc(tr('menu.rewind_to_turn', 'Rewind to Turn #{turn}…', 'ターン #{turn} へ戻る…', { turn: Number(turnSeq) }))}</span></span>
        </button>`
      : '';
    const html = `
      ${copyCode}
      <button type="button" class="menu-item" data-action="copy-turn-md" data-ev-seq="${esc(evSeq)}">
        <span class="menu-item-left">${ico('copy', 15)}<span>${esc(tr('menu.copy_markdown', 'Copy Markdown', 'Markdown をコピー'))}</span></span>
      </button>
      <button type="button" class="menu-item" data-action="copy-turn-plain" data-ev-seq="${esc(evSeq)}">
        <span class="menu-item-left">${ico('file-text', 15)}<span>${esc(tr('menu.copy_plain', 'Copy plain text', 'プレーンテキストをコピー'))}</span></span>
      </button>
      <button type="button" class="menu-item" data-action="quote-turn" data-ev-seq="${esc(evSeq)}">
        <span class="menu-item-left">${ico('quote', 15)}<span>${esc(tr('menu.quote_composer', 'Quote to composer', 'コンポーザへ引用'))}</span></span>
      </button>
      ${rewindRow}
      <div class="menu-sep"></div>
      <button type="button" class="menu-item" data-action="export-md">
        <span class="menu-item-left">${ico('export', 15)}<span>${esc(tr('menu.export_thread_md', 'Export thread as Markdown', 'スレッドを Markdown で書き出す'))}</span></span>
      </button>`;
    openPopover('ctx-turn', html, { point: pt, width: 248, payload: { codeEl, evSeq: String(evSeq || '') } });
  }

  function openFlowNodeContextMenu(nodeId, pt, runId) {
    const found = findFlowNode(runId, nodeId);
    if (!found) return;
    const { run, node: n } = found;
    const isFailed = typeof AceLab.isFlowNodeFailed === 'function' ? AceLab.isFlowNodeFailed(n) : (n.status === 'failed' || n.status === 'infra_error');
    const canSkip = n.status !== 'done' && n.status !== 'skipped' && n.status !== 'canceled';
    const canAck = (isFailed || n.status === 'skipped') && n.resolution_state === 'unresolved';
    const hasChat = n.kind === 'agent' && Boolean(n.worker_session_id);
    const html = `
      <button type="button" class="menu-item" data-action="inspect-node" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">
        <span class="menu-item-left">${ico('file-text', 15)}<span>${esc(tr('menu.inspect_node_logs', 'Inspect node logs', 'ノードログを確認'))}</span></span>
      </button>
      ${hasChat ? `<button type="button" class="menu-item" data-action="flow-open-session" data-sid="${esc(n.worker_session_id)}"><span class="menu-item-left">${ico('chat', 15)}<span>${esc(tr('menu.open_agent_chat', 'Open agent chat', 'エージェントチャットを開く'))}</span></span></button>` : ''}
      ${n.status === 'running' && n.kind !== 'exec' ? `<button type="button" class="menu-item" data-action="ctx-flow-steer" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}"><span class="menu-item-left">${ico('zap', 15)}<span>${esc(tr('menu.steer_running_node', 'Steer running node…', '実行中ノードへ指示…'))}</span></span></button>` : ''}
      ${isFailed ? `<button type="button" class="menu-item" data-action="flow-node-op" data-op="retry" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}"><span class="menu-item-left">${ico('retry', 15)}<span>${esc(tr('menu.retry_node', 'Retry node', 'ノードを再試行'))}</span></span></button>` : ''}
      ${canAck ? `<button type="button" class="menu-item" data-action="flow-node-ack" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}"><span class="menu-item-left">${ico('check', 15)}<span>${esc(tr('menu.acknowledge', 'Acknowledge', '確認済みにする'))}</span></span></button>` : ''}
      ${canSkip ? `<div class="menu-sep"></div><button type="button" class="menu-item danger" data-action="flow-node-op" data-op="${n.status === 'running' && n.kind === 'exec' ? 'cancel' : 'skip'}" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}"><span class="menu-item-left">${ico('stop', 16)}<span>${n.status === 'running' && n.kind === 'exec' ? esc(tr('menu.cancel_node', 'Cancel node', 'ノードをキャンセル')) : esc(tr('menu.skip_cancel', 'Skip / Cancel', 'スキップ / キャンセル'))}</span></span></button>` : ''}`;
    openPopover('ctx-node', html, { point: pt, width: 228 });
  }

  function triggerContextMenuForElement(target, pt) {
    if (!target || typeof target.closest !== 'function') return false;
    const ctxEl = target.closest('[data-ctx]');
    if (!ctxEl || !ctxEl.dataset) return false;
    const kind = ctxEl.dataset.ctx;
    const point = pt || (() => {
      const r = typeof ctxEl.getBoundingClientRect === 'function'
        ? ctxEl.getBoundingClientRect()
        : { left: 40, top: 40, width: 80, height: 24 };
      return { x: r.left + Math.min(r.width / 2, 120), y: r.top + Math.min(r.height, 28) };
    })();

    if (kind === 'session') {
      openSessionContextMenu(ctxEl.dataset.sid, point);
      return true;
    }
    if (kind === 'code') {
      const turnEl = ctxEl.closest('[data-ev-seq]');
      openTurnContextMenu(
        turnEl ? turnEl.dataset.evSeq : '',
        turnEl ? Number(turnEl.dataset.turnSeq || 0) : 0,
        ctxEl,
        point
      );
      return true;
    }
    if (kind === 'turn') {
      openTurnContextMenu(ctxEl.dataset.evSeq, Number(ctxEl.dataset.turnSeq || 0), null, point);
      return true;
    }
    if (kind === 'flow-node') {
      openFlowNodeContextMenu(ctxEl.dataset.nodeId, point, ctxEl.dataset.runId);
      return true;
    }
    return false;
  }

  /* ===== Draggable Resizable Splitters (Left Sidebar, Right File Drawer, Flow Inspector) ===== */
  function attachHorizontalResizer(handleID, panelID, opts) {
    const handle = el(handleID);
    const panel = el(panelID);
    if (!handle || !panel) return;

    const getMax = () => (typeof opts.maxW === 'function' ? opts.maxW() : opts.maxW);
    const applyW = (w, persist) => {
      const clamped = Math.max(opts.minW, Math.min(getMax(), Math.round(w)));
      panel.style.width = `${clamped}px`;
      if (persist) writeStoredWidth(opts.storageKey, clamped);
    };

    const initialW = readStoredWidth(opts.storageKey, opts.defaultW, opts.minW, getMax());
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
      const curW = parseFloat(panel.style.width) || opts.defaultW;
      writeStoredWidth(opts.storageKey, curW);
    };

    handle.addEventListener('pointerdown', (evt) => {
      if (isPhoneViewport()) return;
      if (evt.button !== undefined && evt.button !== 0) return;
      if (typeof evt.preventDefault === 'function') evt.preventDefault();
      dragging = true;
      startX = evt.clientX || 0;
      const rect = typeof panel.getBoundingClientRect === 'function' ? panel.getBoundingClientRect() : { width: opts.defaultW };
      startW = rect.width || parseFloat(panel.style.width) || opts.defaultW;
      handle.classList.add('dragging');
      if (document.body && document.body.classList) {
        document.body.classList.add('is-resizing');
      }
      if (typeof handle.setPointerCapture === 'function' && evt.pointerId !== undefined) {
        try { handle.setPointerCapture(evt.pointerId); } catch (err) { /* ignore */ }
      }
    });

    handle.addEventListener('pointermove', (evt) => {
      if (!dragging) return;
      const dx = (evt.clientX || 0) - startX;
      const nextW = opts.edge === 'right' ? (startW + dx) : (startW - dx);
      applyW(nextW, false);
    });

    handle.addEventListener('pointerup', endDrag);
    handle.addEventListener('pointercancel', endDrag);

    handle.addEventListener('dblclick', () => {
      applyW(opts.defaultW, true);
      showToast(tr('menu.reset_width_toast', 'Reset {label} width to {px}px', '{label} の幅を {px}px に戻しました', { label: opts.label, px: opts.defaultW }));
    });
  }

  function getInspectorRightBounds(flowBody) {
    const body = flowBody || el('flow-body');
    const baseW = (body && body.clientWidth > 0)
      ? body.clientWidth
      : (typeof window !== 'undefined' && window.innerWidth > 0 ? window.innerWidth : 1280);
    const maxRightW = Math.min(640, Math.max(260, Math.floor(baseW * 0.55)));
    const minRightW = Math.min(300, maxRightW);
    return { minRightW, maxRightW };
  }

  function syncInspectorDockLayout() {
    const flowBody = el('flow-body');
    const resizer = el('inspector-resizer');
    const panel = el('node-inspector');
    const dock = state.flowInspectorDock === 'bottom' ? 'bottom' : 'right';
    const isBottom = dock === 'bottom';
    const phone = isPhoneViewport();

    if (flowBody && flowBody.classList) {
      flowBody.classList.toggle('dock-bottom', isBottom);
    }
    if (resizer) {
      safeSetAttr(resizer, 'aria-orientation', isBottom ? 'horizontal' : 'vertical');
    }
    if (panel && panel.style) {
      if (phone) {
        panel.style.width = '';
        panel.style.height = '';
      } else if (isBottom) {
        const h = readStoredWidth(INSPECTOR_H_KEY, DEFAULT_INSPECTOR_H, 180, 520);
        panel.style.width = '';
        panel.style.height = `${h}px`;
      } else {
        const { minRightW, maxRightW } = getInspectorRightBounds(flowBody);
        const fallbackW = Math.max(minRightW, Math.min(maxRightW, DEFAULT_INSPECTOR_W));
        const w = Math.max(minRightW, Math.min(maxRightW, readStoredWidth(INSPECTOR_W_KEY, fallbackW, minRightW, maxRightW)));
        panel.style.height = '';
        panel.style.width = `${w}px`;
      }
    }
  }

  function attachInspectorResizer() {
    const handle = el('inspector-resizer');
    const panel = el('node-inspector');
    if (!handle || !panel) return;

    const applyWidth = (w, persist) => {
      const { minRightW, maxRightW } = getInspectorRightBounds();
      const clamped = Math.max(minRightW, Math.min(maxRightW, Math.round(w)));
      panel.style.height = '';
      panel.style.width = `${clamped}px`;
      if (persist) writeStoredWidth(INSPECTOR_W_KEY, clamped);
      return clamped;
    };

    const applyHeight = (h, persist) => {
      const clamped = Math.max(180, Math.min(520, Math.round(h)));
      panel.style.width = '';
      panel.style.height = `${clamped}px`;
      if (persist) writeStoredWidth(INSPECTOR_H_KEY, clamped);
    };

    syncInspectorDockLayout();

    let dragging = false;
    let dragDock = 'right';
    let startPos = 0;
    let startSize = DEFAULT_INSPECTOR_W;

    const endDrag = () => {
      if (!dragging) return;
      dragging = false;
      handle.classList.remove('dragging');
      if (document.body && document.body.classList) {
        document.body.classList.remove('is-resizing', 'is-resizing-row');
      }
      if (dragDock === 'bottom') {
        const curH = parseFloat(panel.style.height) || DEFAULT_INSPECTOR_H;
        writeStoredWidth(INSPECTOR_H_KEY, curH);
      } else {
        const { minRightW, maxRightW } = getInspectorRightBounds();
        const rawW = parseFloat(panel.style.width) || DEFAULT_INSPECTOR_W;
        const curW = Math.max(minRightW, Math.min(maxRightW, Math.round(rawW)));
        writeStoredWidth(INSPECTOR_W_KEY, curW);
      }
    };

    handle.addEventListener('pointerdown', (evt) => {
      if (isPhoneViewport()) return;
      if (evt.button !== undefined && evt.button !== 0) return;
      if (typeof evt.preventDefault === 'function') evt.preventDefault();
      dragging = true;
      dragDock = state.flowInspectorDock === 'bottom' ? 'bottom' : 'right';
      const rect = typeof panel.getBoundingClientRect === 'function'
        ? panel.getBoundingClientRect()
        : { width: DEFAULT_INSPECTOR_W, height: DEFAULT_INSPECTOR_H };
      if (dragDock === 'bottom') {
        startPos = evt.clientY || 0;
        startSize = parseFloat(panel.style.height) || rect.height || DEFAULT_INSPECTOR_H;
      } else {
        startPos = evt.clientX || 0;
        startSize = parseFloat(panel.style.width) || rect.width || DEFAULT_INSPECTOR_W;
      }
      handle.classList.add('dragging');
      if (document.body && document.body.classList) {
        document.body.classList.add('is-resizing');
        if (dragDock === 'bottom') {
          document.body.classList.add('is-resizing-row');
        }
      }
      if (typeof handle.setPointerCapture === 'function' && evt.pointerId !== undefined) {
        try { handle.setPointerCapture(evt.pointerId); } catch (err) { /* ignore */ }
      }
    });

    handle.addEventListener('pointermove', (evt) => {
      if (!dragging) return;
      if (dragDock === 'bottom') {
        const dy = (evt.clientY || 0) - startPos;
        applyHeight(startSize - dy, false);
      } else {
        const dx = (evt.clientX || 0) - startPos;
        applyWidth(startSize - dx, false);
      }
    });

    handle.addEventListener('pointerup', endDrag);
    handle.addEventListener('pointercancel', endDrag);

    handle.addEventListener('dblclick', () => {
      if (isPhoneViewport()) return;
      if (state.flowInspectorDock === 'bottom') {
        applyHeight(DEFAULT_INSPECTOR_H, true);
        showToast(tr('menu.reset_inspector_height_toast', 'Reset inspector height to {px}px', 'インスペクタの高さを {px}px に戻しました', { px: DEFAULT_INSPECTOR_H }));
      } else {
        const appliedW = applyWidth(DEFAULT_INSPECTOR_W, true);
        showToast(tr('menu.reset_inspector_width_toast', 'Reset inspector width to {px}px', 'インスペクタの幅を {px}px に戻しました', { px: appliedW }));
      }
    });
  }

  function initResizableSidebars() {
    attachHorizontalResizer('sidebar-resizer', 'desktop-sidebar', {
      edge: 'right',
      minW: 200,
      maxW: 440,
      defaultW: DEFAULT_SIDEBAR_W,
      storageKey: SIDEBAR_W_KEY,
      label: 'sidebar'
    });
    attachHorizontalResizer('file-drawer-resizer', 'file-drawer', {
      edge: 'left',
      minW: 280,
      maxW: () => Math.max(320, Math.floor((window.innerWidth || 1280) * 0.70)),
      defaultW: DEFAULT_FILE_DRAWER_W,
      storageKey: FILE_DRAWER_W_KEY,
      label: 'file drawer'
    });
    attachInspectorResizer();
  }

  function findEventTextBySeq(evSeq) {
    const seqNum = Number(evSeq);
    if (Number.isFinite(seqNum) && seqNum > 0) {
      const ev = (state.events || []).find((e) => e.seq === seqNum);
      if (ev) return ev.summary_text || '';
    }
    const opt = (state.optimisticMessages || []).find((m) => m.clientId === String(evSeq));
    return opt ? (opt.text || '') : '';
  }

  function stripMarkdownToPlain(md) {
    return String(md || '')
      .replace(/```[a-zA-Z0-9_+#.-]*\n?/g, '')
      .replace(/`([^`]+)`/g, '$1')
      .replace(/\[([^\]]+)\]\([^)]+\)/g, '$1')
      .replace(/\*\*([^*]+)\*\*/g, '$1')
      .replace(/\*([^*]+)\*/g, '$1')
      .replace(/^#{1,6}\s+/gm, '')
      .replace(/^>\s?/gm, '')
      .trim();
  }

  function updateSessionRoundsLocal(sid, field, value) {
    const apply = (obj) => {
      if (obj && typeof obj === 'object' && obj.id === sid) obj[field] = value;
    };
    apply(state.currentSession);
    const buckets = state.sessionsBuckets || {};
    for (const key of ['needs_attention', 'active_now', 'recent']) {
      const arr = buckets[key];
      if (Array.isArray(arr)) arr.forEach(apply);
    }
    if (Array.isArray(state.searchResults)) state.searchResults.forEach(apply);
    if (typeof AceLab.renderHeader === 'function') AceLab.renderHeader();
    if (typeof AceLab.renderSidebar === 'function') AceLab.renderSidebar();
  }

  function refreshSessionRoundsPopover(sid) {
    if (!state.popover || state.popover.kind !== 'session-rounds') return;
    const anchor = typeof el === 'function' ? el('session-rounds-btn') : null;
    closePopover(false);
    openSessionRoundsPopover(anchor, sid || '');
  }

  function applySessionRoundsValue(target, field, value) {
    const ds = (target && target.dataset) || {};
    const draftMode = Boolean(ds.draftRounds) || (!ds.sessionId && Boolean(state.draft));
    const sid = String(ds.sessionId || '');
    if (!draftMode && !sid) return;
    if (!draftMode) {
      const existing = findSessionByID(sid);
      if (existing && isSideSessionObj(existing)) return;
    }
    if (draftMode) {
      if (!state.draft) {
        closePopover(false);
        return;
      }
      if (field === 'plan_swarm_review_rounds') {
        state.draftPlanSwarmReviewRounds = value;
        if (state.draft) {
          state.draft.plan_swarm_review_rounds = value;
          state.draft.user_overridden_controls = true;
        }
      } else {
        state.draftImplSwarmReviewRounds = value;
        if (state.draft) {
          state.draft.impl_swarm_review_rounds = value;
          state.draft.user_overridden_controls = true;
        }
      }
      if (typeof AceLab.syncActiveComposerToState === 'function') {
        AceLab.syncActiveComposerToState({ immediate: true });
      }
      if (typeof AceLab.renderHeader === 'function') AceLab.renderHeader();
      refreshSessionRoundsPopover('');
      return;
    }
    apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}`, {
      method: 'PATCH',
      json: { [field]: value }
    }).then((updated) => {
      if (state.currentSession && state.currentSession.id === sid) {
        if (updated && typeof updated === 'object' && updated.id === sid) {
          Object.assign(state.currentSession, updated);
        }
        state.currentSession[field] = value;
      }
      updateSessionRoundsLocal(sid, field, value);
      showToast(tr('swarm_rounds.updated_toast', 'Session Swarm review rounds updated', 'セッションのスウォームレビュー回数を更新しました'));
      refreshSessionRoundsPopover(sid);
    }).catch((err) => {
      showToast((err && err.message) || tr('swarm_rounds.save_error_toast', 'Failed to update Swarm review rounds', 'スウォームレビュー回数の更新に失敗しました'), true);
      refreshSessionRoundsPopover(sid);
    });
  }

  function commitSessionRoundsCustomInput(target) {
    if (!target || !target.dataset) return;
    const ds = target.dataset;
    const field = String(ds.sessionRoundsCustom || '').trim();
    if (field !== 'plan_swarm_review_rounds' && field !== 'impl_swarm_review_rounds') return;
    const validate = typeof AceLab.isValidSwarmReviewRounds === 'function'
      ? AceLab.isValidSwarmReviewRounds
      : (v) => v === -1 || (Number.isInteger(v) && v >= 0 && v <= 50);
    const invalidToast = () => showToast(tr('swarm_rounds.invalid_toast', 'Enter -1 (unlimited) or a whole number between 0 and 50.', '-1（無制限）または 0〜50 の整数を入力してください。'), true);
    const raw = String(target.value !== undefined ? target.value : '').trim();
    const parsed = /^-?\d+$/.test(raw) ? Number(raw) : Number.NaN;
    if (!validate(parsed)) {
      invalidToast();
      refreshSessionRoundsPopover(String(ds.sessionId || ''));
      return;
    }
    target.value = String(parsed);
    applySessionRoundsValue(target, field, parsed);
  }

  function handleSessionRoundsChange(evt) {
    const target = evt && evt.target;
    if (!target || !target.dataset) return;
    if (!target.dataset.sessionRoundsCustom) return;
    if (String(target.tagName || '').toUpperCase() === 'BUTTON') return;
    commitSessionRoundsCustomInput(target);
  }

  let sessionRoundsEventsWired = false;
  function wireSessionRoundsEventsOnce() {
    if (sessionRoundsEventsWired) return;
    if (typeof document === 'undefined' || !document || typeof document.addEventListener !== 'function') return;
    sessionRoundsEventsWired = true;
    document.addEventListener('change', handleSessionRoundsChange);
    document.addEventListener('keydown', (evt) => {
      /** @type {HTMLInputElement | null} */
      const target = /** @type {any} */ (evt && evt.target);
      if (!target || !target.dataset || !target.dataset.sessionRoundsCustom) return;
      if (!evt.key || evt.key !== 'Enter') return;
      if (typeof evt.preventDefault === 'function') evt.preventDefault();
      commitSessionRoundsCustomInput(target);
    });
  }
  wireSessionRoundsEventsOnce();

  AceLab.registerActions({
    'open-session-rounds': (target) => {
      const sid = (target && target.dataset && target.dataset.sid) || state.currentSessionId || '';
      openSessionRoundsPopover(el('session-rounds-btn'), sid);
    },
    'session-rounds-seg': (target) => {
      const ds = (target && target.dataset) || {};
      if (target && target.disabled) return;
      const field = String(ds.sessionRoundsField || '').trim();
      if (field !== 'plan_swarm_review_rounds' && field !== 'impl_swarm_review_rounds') return;
      const raw = String(ds.val !== undefined ? ds.val : '').trim();
      const validate = typeof AceLab.isValidSwarmReviewRounds === 'function'
        ? AceLab.isValidSwarmReviewRounds
        : (v) => v === -1 || (Number.isInteger(v) && v >= 0 && v <= 50);
      const invalidToast = () => showToast(tr('swarm_rounds.invalid_toast', 'Enter -1 (unlimited) or a whole number between 0 and 50.', '-1（無制限）または 0〜50 の整数を入力してください。'), true);
      if (raw === 'custom') {
        if (typeof AceLab.applySwarmReviewRoundsSegSelection === 'function') {
          AceLab.applySwarmReviewRoundsSegSelection(target);
        }
        return;
      }
      let value = null;
      if (raw !== '') {
        const parsed = /^-?\d+$/.test(raw) ? Number(raw) : Number.NaN;
        if (!validate(parsed)) {
          invalidToast();
          return;
        }
        value = parsed;
      }
      applySessionRoundsValue(target, field, value);
    },
    'ctx-session-rounds': (target) => {
      const sid = (target && target.dataset && target.dataset.sid) || state.currentSessionId || '';
      closePopover(false);
      openSessionRoundsPopover(el('session-rounds-btn'), sid);
    },
    'open-new-menu': (target) => {
      openNewDropdown(target);
    },
    'open-filter-menu': (target) => {
      openProjectFilterDropdown(target);
    },
    'set-project-filter': (target) => {
      state.projectFilter = target.dataset.filter || 'ALL';
      if (typeof AceLab.saveProjectFilterToStorage === 'function') {
        AceLab.saveProjectFilterToStorage(state.projectFilter);
      }
      closePopover(true);
      AceLab.runSessionSearch().catch((err) => showToast(err.message, true));
    },
    'open-flow-quick-project': (target) => {
      openFlowQuickProjectDropdown(target);
    },
    'open-models-from-phone': () => {
      openModelDropdown(el('phone-compose-menu-btn')).catch((err) => showToast(err.message, true));
    },
    'open-split-menu': (target) => {
      openSplitSendPopover(target);
    },
    'promote-project': (target) => {
      const sid = target.dataset.sid || state.currentSessionId;
      const pid = target.dataset.projectId || '';
      if (!sid || !pid) return;
      const sess = findSessionByID(sid);
      const linked = sess && Array.isArray(sess.linked_project_ids) ? sess.linked_project_ids.filter((x) => x !== pid) : [];
      apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}/project`, {
        method: 'PATCH',
        json: { primary_project_id: pid, linked_project_ids: linked }
      }).then(async (res) => {
        closePopover(true);
        AceLab.touchMRU(pid);
        const imported = Array.isArray(res.imported_files) ? res.imported_files.length : 0;
        const skipped = Array.isArray(res.skipped_symlinks) ? res.skipped_symlinks.length : 0;
        showToast(tr('menu.promoted_toast', 'Promoted to {project} ({imported} imported, {skipped} symlinks skipped)', '{project} へ昇格（{imported} 件取り込み、{skipped} 件のシンボリックリンクをスキップ）', { project: pid, imported, skipped }));
        await AceLab.loadBootstrap(true);
        if (state.currentSessionId === sid) await AceLab.selectSession(sid);
      }).catch((err) => showToast(err.message, true));
    },
    'ctx-open-session': (target) => {
      const sid = String((target && target.dataset && target.dataset.sid) || '');
      const alreadyOnTarget = state.view === 'chat' && Boolean(sid) && state.currentSessionId === sid && !state.draft;
      closePopover(false, alreadyOnTarget ? undefined : { deferNav: true });
      if (state.modalKind) {
        if (typeof AceLab.closeModal === 'function') {
          if (alreadyOnTarget) AceLab.closeModal();
          else AceLab.closeModal({ deferNav: true });
        }
      }
      // Single history push: switch view without hashing, then selectSession pushes.
      // On the already-active session the plain closeModal() pop is in flight, so
      // skipHistory prevents a synchronous pushState racing its history.back().
      AceLab.switchView('chat', { skipHash: true });
      AceLab.selectSession(sid, alreadyOnTarget ? { skipHistory: true } : undefined).catch((err) => showToast(err.message, true));
    },
    'ctx-rename': (target) => {
      const sid = target.dataset.sid || state.currentSessionId;
      if (!sid) return;
      closePopover(false);
      state.renamingSid = sid;
      AceLab.renderSidebar();
    },
    'ctx-copy-session-id': (target) => {
      const sid = (target && target.dataset && target.dataset.sid) || state.currentSessionId;
      if (!sid) return;
      closePopover(false);
      copyTextToClipboard(sid, tr('session.copied_id', 'Copied session ID', 'セッションIDをコピーしました'));
    },
    'toggle-pin-session': (target) => {
      const sid = (target && target.dataset && target.dataset.sid) || state.currentSessionId;
      if (!sid) return;
      if (state.popover) closePopover(false);
      if (typeof AceLab.togglePinSession === 'function') {
        Promise.resolve(AceLab.togglePinSession(sid)).catch((err) => showToast((err && err.message) || tr('menu.pin_update_failed', 'Pin update failed', 'ピン留めの更新に失敗しました'), true));
      }
    },
    'ctx-toggle-unatt': (target) => {
      const sid = target.dataset.sid;
      const s = findSessionByID(sid);
      if (!s) return;
      closePopover(false);
      const next = !Boolean(s.unattended_mode);
      apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}`, {
        method: 'PATCH',
        json: { unattended_mode: next }
      }).then(async (updated) => {
        if (state.currentSessionId === sid) state.currentSession = updated;
        showToast(next ? tr('chat.unattended_on_toast', 'Unattended Auto ON', '無人自動実行をオン') : tr('chat.unattended_off_toast', 'Unattended Auto OFF', '無人自動実行をオフ'));
        await AceLab.loadBootstrap(true);
        if (state.currentSessionId === sid) AceLab.renderChatView();
      }).catch((err) => showToast(err.message, true));
    },
    'ctx-project-link': (target) => {
      const sid = target.dataset.sid || state.currentSessionId;
      openHeaderProjectPopover(el('hdr-proj-btn'), sid);
    },
    'ctx-archive': (target) => {
      const sid = target.dataset.sid || state.currentSessionId;
      const s = findSessionByID(sid);
      if (!sid || !s) return;
      const isArch = Boolean(s.archived || s.attention_state === 'archived');
      const nextState = isArch ? 'idle' : 'archived';
      closePopover(false);
      apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}`, {
        method: 'PATCH',
        json: { attention_state: nextState }
      }).then(async () => {
        showToast(nextState === 'archived' ? tr('menu.session_archived_toast', 'Session archived', 'セッションをアーカイブしました') : tr('menu.session_restored_toast', 'Session restored', 'セッションを復元しました'));
        await AceLab.loadBootstrap(true);
        if (state.currentSessionId === sid) {
          await AceLab.selectSession(sid).catch(() => {});
        }
      }).catch((err) => showToast(err.message, true));
    },
    'ctx-delete': (target) => {
      const sid = target.dataset.sid || state.currentSessionId;
      if (!sid) return;
      if (target.dataset.armed !== '1') {
        target.dataset.armed = '1';
        target.innerHTML = `<span class="menu-item-left">${ico('trash', 15)}<span><strong>${esc(tr('menu.confirm_delete', 'Confirm delete', '削除を確定'))}</strong></span></span>`;
        return;
      }
      closePopover(false);
      AceLab.deleteSessionByID(sid);
    },
    'stop-specific': (target) => {
      const sid = target && target.dataset ? target.dataset.sid : '';
      const openedFrom = state.popover ? state.popover.kind : null;
      if (openedFrom === 'ctx-session') {
        closePopover(false);
      }
      if (typeof AceLab.stopSession !== 'function') return;
      Promise.resolve(AceLab.stopSession(sid)).then(() => {
        if (openedFrom === 'workers' && state.popover && state.popover.kind === 'workers') {
          closePopover(false);
        }
      });
    },
    'ctx-copy-code': () => {
      const codeEl = state.popover && state.popover.payload ? state.popover.payload.codeEl : null;
      const codeNode = codeEl && typeof codeEl.querySelector === 'function' ? codeEl.querySelector('code') : null;
      const text = codeNode ? codeNode.textContent : '';
      closePopover(false);
      copyTextToClipboard(text, tr('menu.copied_code_block', 'Copied code block', 'コードブロックをコピーしました'));
    },
    'copy-turn-md': (target) => {
      const text = findEventTextBySeq(target.dataset.evSeq);
      closePopover(false);
      copyTextToClipboard(text, tr('menu.copied_markdown', 'Copied Markdown', 'Markdown をコピーしました'));
    },
    'copy-turn-plain': (target) => {
      const text = stripMarkdownToPlain(findEventTextBySeq(target.dataset.evSeq));
      closePopover(false);
      copyTextToClipboard(text, tr('menu.copied_plain', 'Copied plain text', 'プレーンテキストをコピーしました'));
    },
    'quote-turn': (target) => {
      const text = findEventTextBySeq(target.dataset.evSeq);
      closePopover(false);
      const inp = el('chat-in');
      if (inp && text) {
        const firstLine = text.split('\n')[0].slice(0, 120);
        inp.value = `> ${firstLine}\n\n${inp.value}`;
        AceLab.resizeTextarea();
        AceLab.syncActiveComposerToState();
        AceLab.renderComposerActions();
        if (typeof inp.focus === 'function') inp.focus();
      }
    },
    'open-turn-menu': (target) => {
      const rect = typeof target.getBoundingClientRect === 'function'
        ? target.getBoundingClientRect()
        : { right: 200, bottom: 100 };
      const turnEl = typeof target.closest === 'function' ? target.closest('[data-ev-seq]') : null;
      openTurnContextMenu(
        target.dataset.evSeq || (turnEl ? turnEl.dataset.evSeq : ''),
        Number(target.dataset.turnSeq || (turnEl ? turnEl.dataset.turnSeq : 0)),
        null,
        { x: rect.right, y: rect.bottom + 4 }
      );
    },
    'export-md': () => {
      closePopover(false);
      const sess = activeSessionObj();
      const header = sess ? `# ${sess.title}\n\n` : '';
      const md = header + (state.events || [])
        .filter((e) => e.kind === 'user_message' || e.kind === 'user_steer' || e.kind === 'assistant_message')
        .map((e) => `## ${e.kind === 'assistant_message' ? 'Assistant' : 'User'} (Turn ${e.turn_seq || 0})\n\n${e.summary_text || ''}`)
        .join('\n\n');
      copyTextToClipboard(md, tr('menu.exported_thread_toast', 'Exported thread Markdown to clipboard', 'スレッドを Markdown としてクリップボードに書き出しました'));
    },
    'ctx-flow-steer': (target) => {
      const nid = target && target.dataset ? target.dataset.nodeId : '';
      const rid = (target && target.dataset && target.dataset.runId) || state.selectedRunId || state.currentFlowId || null;
      closePopover(false);
      if (nid) {
        const prevRunId = state.selectedRunId;
        const prevNodeId = state.selectedNodeId;
        state.selectedRunId = rid;
        state.selectedNodeId = nid;
        if (rid) state.focusedRunId = rid;
        if (prevRunId !== rid || prevNodeId !== nid) {
          state.flowInspectorDetail = null;
          state.flowInspectorLoading = false;
        }
        AceLab.renderFlowView();
        if (typeof AceLab.hydrateSelectedFlowNode === 'function') AceLab.hydrateSelectedFlowNode();
        const inp = el('node-steer-in');
        if (inp && typeof inp.focus === 'function') inp.focus();
      }
    }
  });

  initPopoverKeyboardNav();
  if (typeof document !== 'undefined' && document && typeof document.addEventListener === 'function') {
    document.addEventListener('DOMContentLoaded', () => {
      initPopoverKeyboardNav();
    });
  }

  Object.assign(AceLab, {
    closePopover,
    initPopoverKeyboardNav,
    openPopover,
    openNewDropdown,
    openNewSessionMenu: openNewDropdown,
    openProjectFilterDropdown,
    openHeaderProjectPopover,
    openSessionRoundsPopover,
    refreshSessionRoundsPopover,
    buildSessionRoundsPopoverHTML,
    isSideSessionObj,
    openSessionMenuDropdown,
    openModelDropdown,
    openEffortDropdown,
    isReadOnlyModelChoice,
    buildWorkersPopoverHTML,
    openWorkersPopover,
    refreshWorkersPopover,
    openFlowQuickProjectDropdown,
    openPhoneComposePopover,
    openSplitSendPopover,
    openMobileMorePopover,
    openSessionContextMenu,
    openTurnContextMenu,
    openFlowNodeContextMenu,
    triggerContextMenuForElement,
    syncInspectorDockLayout,
    initResizableSidebars
  });
})();
