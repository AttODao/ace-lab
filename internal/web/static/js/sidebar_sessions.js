'use strict';

(() => {
  /** @type {AceLabTypes.AceLabNamespace} */
  const AceLab = (window.AceLab = window.AceLab || /** @type {any} */ ({}));
  const {
    state, el, setHTMLIfChanged, esc, safeTone, monogramHTML, showToast, apiFetch,
    touchMRU, orderedProjects, projectByID, findSessionByID, activeSessionObj,
    lowestQuota, isPhoneViewport, isFlowCreatedSession, isSessionVisibleInList,
    flowCreatedSessionCount, hasSessionDraftReply, sessionDraftUpdatedAt, isSessionPinned, t
  } = AceLab;

  function ico(name, size) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size) : '';
  }

  function tr(key, fallback, vars) {
    const fn = typeof AceLab.t === 'function' ? AceLab.t : t;
    const val = typeof fn === 'function' ? fn(key, vars) : key;
    if (val && val !== key) return val;
    const base = fallback !== undefined ? String(fallback) : String(key);
    if (vars && typeof vars === 'object') {
      return base.replace(/\{([a-zA-Z0-9_.-]+)\}/g, (match, name) => (
        Object.prototype.hasOwnProperty.call(vars, name) && vars[name] !== undefined && vars[name] !== null
          ? String(vars[name])
          : match
      ));
    }
    return base;
  }

  function sessionSubText(s) {
    const isFlow = isFlowCreatedSession(s);
    const strikes = Number(s && s.consecutive_gate_failures) || 0;
    const threeStrike = !isFlow && strikes >= 3;
    let base;
    if (s.archived || s.attention_state === 'archived') {
      base = 'archived';
    } else {
      switch (s.attention_state) {
        case 'handoff': base = isFlow ? 'paused' : 'handoff waiting'; break;
        case 'blocked':
          base = isFlow
            ? 'paused'
            : (threeStrike
              ? tr('sidebar.status.three_strike_locked', '3-strike locked')
              : tr('sidebar.status.locked', 'locked'));
          break;
        case 'errored':
          base = isFlow
            ? 'error'
            : (threeStrike ? tr('sidebar.status.three_strike_locked', '3-strike locked') : 'error · action needed');
          break;
        case 'running': base = 'running'; break;
        case 'waiting_exec': base = 'exec waiting · 0 ACP'; break;
        default:
          base = threeStrike
            ? tr('sidebar.status.three_strike_locked', '3-strike locked')
            : `${s.turn_count || 0} turn${s.turn_count === 1 ? '' : 's'}`;
          break;
      }
    }
    return isFlow ? `flow · ${base}` : base;
  }

  function flowToggleLabel() {
    const cnt = flowCreatedSessionCount();
    if (state.hideFlowSessions) {
      return cnt > 0
        ? tr('sidebar.flow_toggle_hidden_count', 'Flow +{count}', { count: cnt, n: cnt })
        : tr('sidebar.flow_toggle_off', 'Flow off');
    }
    return cnt > 0
      ? tr('sidebar.flow_toggle_shown_count', 'Flow ({count})', { count: cnt, n: cnt })
      : tr('sidebar.flow_toggle_on', 'Flow on');
  }

  function sessionStatusDotHTML(s) {
    const isFlow = isFlowCreatedSession(s);
    const archived = Boolean(s && (s.archived || s.attention_state === 'archived'));
    const strikes = Number(s && s.consecutive_gate_failures) || 0;
    const threeStrike = !isFlow && !archived && strikes >= 3;
    switch (s.attention_state) {
      case 'running': return '<i class="sdot purple pulse"></i>';
      case 'waiting_exec': return '<i class="sdot orange pulse"></i>';
      case 'handoff': return isFlow ? '' : '<i class="sdot yellow"></i>';
      case 'blocked':
      case 'errored': return isFlow ? '' : '<i class="sdot red"></i>';
      default: return threeStrike ? '<i class="sdot red"></i>' : '';
    }
  }

  // Shared predicate for the attention section, its badge, and row highlighting:
  // non-flow, non-archived, non-busy sessions awaiting a human (handoff/blocked/errored)
  // plus sessions sitting on a >= 3 strike hard lock, matching sessionSubText + status dots.
  function isAttentionNeeded(s) {
    if (!s) return false;
    if (isFlowCreatedSession(s)) return false;
    if (s.archived || s.attention_state === 'archived') return false;
    if (s.attention_state === 'running' || s.attention_state === 'waiting_exec') return false;
    if (s.attention_state === 'handoff' || s.attention_state === 'blocked' || s.attention_state === 'errored') return true;
    return (Number(s.consecutive_gate_failures) || 0) >= 3;
  }

  function projectFilterLabelHTML() {
    if (state.projectFilter === 'ALL') {
      return `<span>${esc(t('sidebar.all_projects'))}</span>`;
    }
    if (state.projectFilter === 'GENERAL') {
      return `${monogramHTML('GN', 'neutral')}<span>${esc(t('sidebar.general'))}</span>`;
    }
    const proj = orderedProjects().find((p) => p.monogram === state.projectFilter);
    if (proj) {
      return `${monogramHTML(proj.monogram, proj.accent_token)}<span>${esc(proj.display_name)}</span>`;
    }
    // Only reset an unknown monogram once projects are actually loaded; early
    // pre-bootstrap renders must not clobber the persisted filter.
    if (Array.isArray(state.projects) && state.projects.length > 0) {
      state.projectFilter = 'ALL';
    }
    return `<span>${esc(t('sidebar.all_projects'))}</span>`;
  }

  function renderProjectFilterOptions() {
    const lbl = el('project-filter-label');
    if (lbl) {
      setHTMLIfChanged(lbl, projectFilterLabelHTML());
    }
    const flowBtn = el('toggle-flow-sessions-btn');
    if (flowBtn) {
      const label = flowToggleLabel();
      setHTMLIfChanged(flowBtn, `${ico('flow', 16)}<span>${esc(label)}</span>`);
      flowBtn.classList.toggle('is-hiding', Boolean(state.hideFlowSessions));
      if (typeof flowBtn.setAttribute === 'function') {
        flowBtn.setAttribute('aria-pressed', state.hideFlowSessions ? 'true' : 'false');
      }
    }
    const mgrBtn = el('manage-projects-btn');
    if (mgrBtn && typeof mgrBtn.setAttribute === 'function') {
      const mgrLabel = tr('projects.manage', 'Manage projects');
      mgrBtn.setAttribute('aria-label', mgrLabel);
      mgrBtn.setAttribute('title', mgrLabel);
    }
    const clr = el('search-clear-btn');
    if (clr) {
      clr.hidden = !state.searchQuery.trim();
    }
  }

  function buildSessionRowHTML(s, isAttnSection) {
    const active = !state.draft && s.id === state.currentSessionId;
    const tone = safeTone(s.accent_token);
    const isArch = Boolean(s.archived || s.attention_state === 'archived');
    const pinned = isSessionPinned(s);
    const hasDraft = !isArch && hasSessionDraftReply(s.id);
    const linkedCount = Array.isArray(s.linked_project_ids) ? s.linked_project_ids.length : 0;
    const extra = linkedCount > 0 ? ` +${linkedCount}` : '';
    const dot = sessionStatusDotHTML(s);
    const unattIco = s.unattended_mode ? `<span class="sess-unatt-ico" title="${esc(tr('sidebar.unattended_title', 'Unattended Auto'))}">${ico('moon', 16)}</span>` : '';
    const draftBadge = hasDraft ? `<span class="sess-draft-badge">${esc(t('sidebar.draft_reply_badge'))}</span>` : '';
    const renaming = state.renamingSid === s.id;
    const titlePart = renaming
      ? `<input type="text" class="sess-rename-in" id="inline-rename-in" value="${esc(s.title)}" aria-label="${esc(tr('sidebar.rename_aria', 'Rename session'))}" />`
      : `<span class="sess-title">${esc(s.title)}</span>`;
    const line1 = `<div class="sess-line1">${monogramHTML(s.monogram, tone)}${titlePart}${draftBadge}${unattIco}${dot}</div>`;
    const line2 = `<div class="sess-line2"><span>${esc(s.display_name)}${esc(extra)}</span><span>·</span><span>${esc(sessionSubText(s))}</span></div>`;
    const mainHTML = renaming
      ? `<div class="sess-row-main">${line1}${line2}</div>`
      : `<button type="button" class="sess-row-main">${line1}${line2}</button>`;
    const pinLabel = pinned ? t('sidebar.unpin_session') : t('sidebar.pin_session');
    const pinHTML = isArch
      ? ''
      : `<button type="button" class="sess-pin-btn${pinned ? ' is-pinned' : ''}" data-action="toggle-pin-session" data-sid="${esc(s.id)}" aria-pressed="${pinned ? 'true' : 'false'}" aria-label="${esc(pinLabel)}" title="${esc(pinLabel)}">${ico(pinned ? 'pin-filled' : 'pin', 16)}</button>`;

    return `<div class="sess-row${isAttnSection ? ' attn' : ''}${active ? ' active' : ''}${isArch ? ' archived' : ''}${pinned ? ' pinned' : ''}${hasDraft ? ' has-draft' : ''}" data-sid="${esc(s.id)}" data-accent="${tone}" data-ctx="session">${mainHTML}${pinHTML}</div>`;
  }

  function compareSessionsForSidebar(a, b, opts) {
    if (!a && !b) return 0;
    if (!a) return 1;
    if (!b) return -1;
    const o = opts && typeof opts === 'object' ? opts : {};
    const archA = Boolean(a.archived || a.attention_state === 'archived');
    const archB = Boolean(b.archived || b.attention_state === 'archived');
    if (archA !== archB) return archA ? 1 : -1;
    const pinA = isSessionPinned(a);
    const pinB = isSessionPinned(b);
    // Both pin tiebreaks are gated on prioritizePinned so the comparator stays a strict weak
    // ordering: without the gate a pinned pair would compare by pinned_at while a pinned/unpinned
    // pair compares by recency, which yields a cycle (B < A < C < B) in mixed lists.
    const prioritizePinned = Boolean(o.prioritizePinned);
    if (prioritizePinned && pinA !== pinB) return pinA ? -1 : 1;
    const draftA = !archA && hasSessionDraftReply(a && a.id);
    const draftB = !archB && hasSessionDraftReply(b && b.id);
    if (draftA !== draftB) return draftA ? -1 : 1;
    if (draftA && draftB) {
      const draftDelta = sessionDraftUpdatedAt(b.id) - sessionDraftUpdatedAt(a.id);
      if (draftDelta !== 0) return draftDelta;
    }
    if (prioritizePinned && pinA && pinB) {
      const pinDelta = Number(b.pinned_at || 0) - Number(a.pinned_at || 0);
      if (pinDelta !== 0) return pinDelta;
    }
    const updatedDelta = Number(b.updated_at || 0) - Number(a.updated_at || 0);
    if (updatedDelta !== 0) return updatedDelta;
    // Binary codepoint tiebreak matching SQLite's `id ASC` (localeCompare is locale-dependent and
    // would disagree with the server order).
    const idA = String((a && a.id) || '');
    const idB = String((b && b.id) || '');
    return idA < idB ? -1 : idA > idB ? 1 : 0;
  }

  function filteredNewDrafts() {
    const q = state.searchQuery.trim().toLowerCase();
    return (Array.isArray(state.newDrafts) ? state.newDrafts : []).filter((d) => {
      if (!d || !d.id) return false;
      if (state.projectFilter !== 'ALL') {
        if (state.projectFilter === 'GENERAL') {
          if (d.primary_project_id) return false;
        } else {
          const p = d.primary_project_id ? projectByID(d.primary_project_id) : null;
          if (!p || p.monogram !== state.projectFilter) return false;
        }
      }
      if (q) {
        const hay = `${d.title || ''} ${d.text || ''}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }
      return true;
    });
  }

  function formatDraftSettingsSummary(d) {
    if (!d || typeof d !== 'object') return '';
    const parts = [];
    const def = typeof AceLab.getDefaultDraftSettings === 'function'
      ? AceLab.getDefaultDraftSettings()
      : { mode: 'act', unattended_mode: false, model_id: null, engine_id: null, behavior_profile_id: null, effort: '' };
    const mode = d.mode === 'ask_plan' ? 'ask_plan' : 'act';
    if (mode !== def.mode) {
      parts.push(mode === 'ask_plan' ? tr('chat.ask', 'Ask') : tr('chat.act', 'Act'));
    }
    const unatt = Boolean(d.unattended_mode);
    if (unatt !== Boolean(def.unattended_mode)) {
      parts.push(unatt ? tr('chat.unattended_pill', 'Auto') : tr('sidebar.draft_auto_off', 'Manual'));
    }
    const coerce = typeof AceLab.coerceSwarmReviewRounds === 'function'
      ? AceLab.coerceSwarmReviewRounds
      : ((v) => (typeof v === 'number' ? v : null));
    const shortFn = typeof AceLab.formatSwarmReviewRoundsShort === 'function'
      ? AceLab.formatSwarmReviewRoundsShort
      : ((v) => String(v));
    const planR = coerce(d.plan_swarm_review_rounds);
    const implR = coerce(d.impl_swarm_review_rounds);
    if (planR !== null) {
      parts.push(tr('sidebar.draft_plan_short', 'Plan {rounds}', { rounds: shortFn(planR) }));
    }
    if (implR !== null) {
      parts.push(tr('sidebar.draft_impl_short', 'Impl {rounds}', { rounds: shortFn(implR) }));
    }
    const m = String(d.model_id || '').trim();
    const e = String(d.engine_id || '').trim();
    const b = String(d.behavior_profile_id || '').trim();
    const defM = String(def.model_id || '').trim();
    const defE = String(def.engine_id || '').trim();
    const defB = String(def.behavior_profile_id || '').trim();
    const hasDefModel = Boolean(defM || defE);
    const modelChanged = Boolean((m || e || b) && (hasDefModel ? (m !== defM || e !== defE || b !== defB) : Boolean(d.user_overridden_controls)));
    if (modelChanged && m) {
      const choice = typeof AceLab.findModelChoice === 'function' ? AceLab.findModelChoice(m, e) : null;
      parts.push((choice && choice.display_name) ? choice.display_name : m);
    }
    const eff = String(d.effort || '').trim().toLowerCase();
    const defEff = String(def.effort || '').trim().toLowerCase();
    const effortChanged = Boolean(eff && (hasDefModel ? eff !== defEff : Boolean(d.user_overridden_controls)));
    if (effortChanged) {
      const effLabel = typeof AceLab.formatEffortLabel === 'function' ? AceLab.formatEffortLabel(eff) : eff;
      parts.push(effLabel || eff);
    }
    if (Array.isArray(d.linked_project_ids) && d.linked_project_ids.length > 0) {
      parts.push(tr('sidebar.draft_linked_projects', '+{count} linked', { count: d.linked_project_ids.length }));
    }
    return parts.join(' · ');
  }

  function buildDraftRowHTML(d) {
    const proj = d.primary_project_id ? projectByID(d.primary_project_id) : null;
    const mono = proj ? proj.monogram : 'GN';
    const tone = proj ? safeTone(proj.accent_token) : 'neutral';
    const projName = proj ? proj.display_name : t('sidebar.general');
    const active = Boolean(!state.currentSessionId && state.draft && state.draft.id === d.id);
    const title = d.title || AceLab.deriveDraftTitle(d);
    const preview = String(d.text || '').trim().replace(/\s+/g, ' ').slice(0, 56);
    const hasAtts = Array.isArray(d.attachments) && d.attachments.length > 0;
    const settingsSummary = (!preview && !hasAtts && typeof AceLab.hasDraftSessionSettings === 'function' && AceLab.hasDraftSessionSettings(d))
      ? formatDraftSettingsSummary(d)
      : '';
    const sub = preview || (hasAtts ? `${d.attachments.length} attachment(s)` : (settingsSummary || t('sidebar.saved_draft')));
    return `<div class="draft-session-item${active ? ' active' : ''}" data-accent="${tone}" data-draft-id="${esc(d.id)}">
      <button type="button" class="draft-row-main" data-action="resume-draft" data-draft-id="${esc(d.id)}">
        <div class="sess-line1">${monogramHTML(mono, tone)}<span class="sess-title">${esc(title)}</span><span class="draft-badge">${esc(t('sidebar.draft_badge'))}</span></div>
        <div class="sess-line2"><span>${esc(projName)}</span><span>·</span><span>${esc(sub)}</span></div>
      </button>
      <button type="button" class="close-btn sm draft-discard-btn" data-action="discard-draft" data-draft-id="${esc(d.id)}" aria-label="${esc(t('sidebar.discard_draft'))}" title="${esc(t('sidebar.discard_draft'))}">${ico('close-sm', 16)}</button>
    </div>`;
  }

  function renderSidebarSectionsHTML() {
    const drafts = filteredNewDrafts();
    const draftsSecHTML = drafts.length
      ? `<div class="sb-sec"><div class="sb-head"><span>${esc(t('sidebar.drafts'))}</span><span class="tabular">${drafts.length}</span></div>${drafts.map(buildDraftRowHTML).join('')}</div>`
      : '';

    if (state.searchResults !== null) {
      const rows = state.searchResults.filter(isSessionVisibleInList)
        .slice()
        .sort((a, b) => compareSessionsForSidebar(a, b, { prioritizePinned: true }));
      const body = rows.length
        ? rows.map((s) => buildSessionRowHTML(s, isAttentionNeeded(s))).join('')
        : `<div class="sb-empty">${esc(t('sidebar.no_matches'))}</div>`;
      return `${draftsSecHTML}<div class="sb-sec"><div class="sb-head"><span>${esc(t('sidebar.results'))}</span><span class="tabular">${rows.length}</span></div>${body}</div>`;
    }

    const filterFn = (s) => {
      if (!isSessionVisibleInList(s)) return false;
      if (state.projectFilter === 'ALL') return true;
      if (state.projectFilter === 'GENERAL') return !s.primary_project_id;
      if (s.monogram === state.projectFilter) return true;
      const linked = Array.isArray(s.linked_project_ids) ? s.linked_project_ids : [];
      return linked.some((lid) => {
        const p = projectByID(lid);
        return p && p.monogram === state.projectFilter;
      });
    };

    const rawAttn = (state.sessionsBuckets.needs_attention || []).filter(filterFn);
    const attnRaw = rawAttn.filter((s) => !isFlowCreatedSession(s));
    const demotedFlowAttn = rawAttn.filter(isFlowCreatedSession);
    const rawActive = (state.sessionsBuckets.active_now || []).filter(filterFn);
    const rawRecent = (state.sessionsBuckets.recent || []).filter(filterFn);
    // Promote attention-needed sessions (e.g. idle >= 3 strike hard locks) out of the
    // busy/recent buckets so the attention section matches sessionSubText + status dots.
    const attnIDs = new Set(attnRaw.map((s) => s && s.id));
    for (const s of rawActive.concat(rawRecent)) {
      if (!s || attnIDs.has(s.id)) continue;
      if (!isAttentionNeeded(s)) continue;
      attnIDs.add(s.id);
      attnRaw.push(s);
    }
    const activeRaw = rawActive.filter((s) => !(s && attnIDs.has(s.id)));
    const baseRecent = rawRecent.filter((s) => !(s && attnIDs.has(s.id)));
    const seenRecentIDs = new Set(baseRecent.map((s) => s && s.id));
    const recentRaw = baseRecent.concat(demotedFlowAttn.filter((s) => !seenRecentIDs.has(s && s.id)));

    // Pinned sessions are lifted out of their original buckets into a dedicated PINNED section.
    const pinnedIds = new Set();
    const pinnedList = [];
    const splitPinned = (list) => {
      const out = [];
      for (const s of list) {
        if (!s) continue;
        if (isSessionPinned(s)) {
          if (!pinnedIds.has(s.id)) {
            pinnedIds.add(s.id);
            pinnedList.push(s);
          }
          continue;
        }
        out.push(s);
      }
      return out;
    };
    const attn = splitPinned(attnRaw);
    const active = splitPinned(activeRaw);
    const recent = splitPinned(recentRaw);

    pinnedList.sort((a, b) => compareSessionsForSidebar(a, b, { prioritizePinned: true }));
    attn.sort((a, b) => compareSessionsForSidebar(a, b));
    active.sort((a, b) => compareSessionsForSidebar(a, b));
    recent.sort((a, b) => compareSessionsForSidebar(a, b));

    const parts = [];
    if (draftsSecHTML) {
      parts.push(draftsSecHTML);
    }
    if (pinnedList.length > 0) {
      const pinnedRows = pinnedList
        .map((s) => buildSessionRowHTML(s, isAttentionNeeded(s)))
        .join('');
      parts.push(`<div class="sb-sec"><div class="sb-head"><span>${esc(t('sidebar.pinned'))}</span><span class="tabular">${pinnedList.length}</span></div>${pinnedRows}</div>`);
    }
    if (attn.length) {
      parts.push(`<div class="sb-sec"><div class="sb-head"><span>${esc(t('sidebar.needs_attention'))}</span><span class="sb-head-attn tabular">${attn.length}</span></div>${attn.map((s) => buildSessionRowHTML(s, true)).join('')}</div>`);
    }
    if (active.length) {
      parts.push(`<div class="sb-sec"><div class="sb-head"><span>${esc(t('sidebar.active_now'))}</span><span class="tabular">${active.length}</span></div>${active.map((s) => buildSessionRowHTML(s, false)).join('')}</div>`);
    }
    parts.push(`<div class="sb-sec"><div class="sb-head"><span>${esc(t('sidebar.recent'))}</span><span class="tabular">${recent.length}</span></div>${recent.length ? recent.map((s) => buildSessionRowHTML(s, false)).join('') : `<div class="sb-empty">${esc(t('sidebar.no_recent'))}</div>`}</div>`);
    return parts.join('');
  }

  function renderSidebar() {
    renderProjectFilterOptions();
    const sectionsHTML = renderSidebarSectionsHTML();
    const desk = el('sidebar-sections');
    if (desk) {
      if (state.renamingSid) {
        desk.innerHTML = sectionsHTML;
        desk._renderedHTML = sectionsHTML;
      } else {
        setHTMLIfChanged(desk, sectionsHTML);
      }
    }

    const phoneHost = el('phone-sessions-host');
    if (phoneHost) {
      const clearBtn = state.searchQuery.trim()
        ? `<button type="button" class="close-btn sm" data-action="clear-search" aria-label="${esc(t('sidebar.clear_search'))}">${ico('close-sm', 14)}</button>`
        : '';
      const phoneHTML = `
        <div class="sb-top-row phone-sb-top">
          <div class="search-field">
            ${ico('search', 14)}
            <input type="search" class="search-in" data-phone-search="1" placeholder="${esc(t('sidebar.search_sessions_placeholder'))}" aria-label="${esc(tr('sidebar.search_aria', 'Search sessions'))}" value="${esc(state.searchQuery)}" autocomplete="off" />
            ${clearBtn}
          </div>
          <button type="button" class="btn primary sm" data-action="open-new-menu" aria-label="${esc(t('sidebar.new_session'))}">${ico('plus', 14)}<span>${esc(t('sidebar.new'))}</span>${ico('chevron-down', 14)}</button>
        </div>
        <div class="sb-filter-row phone-sb-filter">
          <button type="button" class="filter-dropdown-btn" data-action="open-filter-menu" aria-label="${esc(t('sidebar.filter_project'))}" aria-haspopup="listbox" aria-expanded="false">
            <span class="filter-dropdown-left">${projectFilterLabelHTML()}</span>
            ${ico('chevron-down', 14)}
          </button>
          <button type="button" class="proj-mgr-btn" data-action="open-projects-modal" aria-label="${esc(tr('projects.manage', 'Manage projects'))}" title="${esc(tr('projects.manage', 'Manage projects'))}">${ico('folder', 14)}</button>
          <button type="button" class="btn ghost sm flow-sess-toggle${state.hideFlowSessions ? ' is-hiding' : ''}" data-action="toggle-flow-sessions" aria-pressed="${state.hideFlowSessions ? 'true' : 'false'}" aria-label="${esc(t('sidebar.toggle_flow_sessions'))}" title="${esc(t('sidebar.toggle_flow_sessions_title'))}">${ico('flow', 16)}<span>${esc(flowToggleLabel())}</span></button>
        </div>
        <div class="sb-sections">${sectionsHTML}</div>`;
      setHTMLIfChanged(phoneHost, phoneHTML);
    }

    const attnCount = (() => {
      const ids = new Set();
      const buckets = [
        state.sessionsBuckets.needs_attention || [],
        state.sessionsBuckets.active_now || [],
        state.sessionsBuckets.recent || []
      ];
      for (const list of buckets) {
        for (const s of list) {
          if (!s || ids.has(s.id) || !isSessionVisibleInList(s)) continue;
          if (isAttentionNeeded(s)) ids.add(s.id);
        }
      }
      for (const s of state.sessionsBuckets.needs_attention || []) {
        if (s && !ids.has(s.id) && isSessionVisibleInList(s) && !isFlowCreatedSession(s)) ids.add(s.id);
      }
      return ids.size;
    })();
    const bnavLabel = el('bnav-sessions-label');
    if (bnavLabel) bnavLabel.textContent = t('nav.sessions');
    const bnavBadge = el('bnav-sessions-badge');
    if (bnavBadge) {
      bnavBadge.hidden = attnCount === 0;
      bnavBadge.textContent = attnCount > 99 ? '99+' : String(attnCount);
    }
    const chatDot = el('rail-chat-dot');
    if (chatDot) chatDot.hidden = attnCount === 0;

    if (state.renamingSid) {
      const inp = el('inline-rename-in');
      if (inp && typeof inp.focus === 'function') {
        inp.focus();
        if (typeof inp.select === 'function') inp.select();
      }
    }
  }

  function renderTopStatus() {
    const ws = state.workersSummary || { warm: 0, max_warm: 0, running: 0 };
    const ratioLabel = `${ws.warm || 0}/${ws.max_warm || 0}`;
    const topLabel = el('top-workers-label');
    if (topLabel) topLabel.textContent = ratioLabel;
    const topDot = el('top-workers-dot');
    if (topDot) topDot.className = 'sdot ' + ((ws.running || 0) > 0 ? 'aqua pulse' : 'green');

    const offloadBadge = el('top-offload-badge');
    if (offloadBadge) {
      const leaseCount = Array.isArray(state.offloadLeases) ? state.offloadLeases.length : 0;
      if (leaseCount > 0) {
        offloadBadge.hidden = false;
        offloadBadge.innerHTML = `<i class="sdot orange"></i><span>${leaseCount} lease${leaseCount === 1 ? '' : 's'}</span>`;
      } else {
        offloadBadge.hidden = true;
        offloadBadge.innerHTML = '';
      }
    }

    const warnGroup = el('top-warn-group');
    const worstQ = lowestQuota();
    const showQuotaWarn = worstQ && (worstQ.quota_warning || worstQ.remaining_ratio <= 0.30);
    const curSess = activeSessionObj();
    const showHighCtx = Boolean(curSess && typeof curSess.context_usage_pct === 'number' && curSess.context_usage_pct >= 65);

    const warnParts = [];
    if (showQuotaWarn) {
      const pct = Math.round(Math.max(0, Math.min(1, worstQ.remaining_ratio)) * 100);
      const fillCls = worstQ.remaining_ratio <= 0.05 ? 'low' : 'warn';
      warnParts.push(`<span class="quota-warn-text tabular">Quota ${pct}% <span class="quota-mini"><span class="quota-fill ${fillCls}" style="width:${pct}%"></span><span class="quota-5pct"></span></span></span>`);
    }
    if (showHighCtx) {
      warnParts.push(`<span class="tabular">Ctx ${curSess.context_usage_pct}%</span>`);
    }
    if (warnGroup) warnGroup.innerHTML = warnParts.join('');

    const phoneBtn = el('phone-workers-btn');
    const phoneDot = el('phone-workers-dot');
    const phoneLabel = el('phone-workers-label');
    if (phoneBtn && phoneDot && phoneLabel) {
      const showPhonePill = (ws.running || 0) > 0 || showQuotaWarn;
      phoneBtn.style.visibility = showPhonePill ? 'visible' : 'hidden';
      if (showQuotaWarn) {
        const pct = Math.round(Math.max(0, Math.min(1, worstQ.remaining_ratio)) * 100);
        phoneDot.className = 'sdot ' + (worstQ.remaining_ratio <= 0.05 ? 'red' : 'yellow');
        phoneLabel.textContent = `${pct}%`;
      } else {
        phoneDot.className = 'sdot aqua';
        phoneLabel.textContent = ratioLabel;
      }
    }

    const flowDot = el('rail-flow-dot');
    if (flowDot) {
      const activeById = new Map();
      if (Array.isArray(state.activeFlows)) {
        for (const f of state.activeFlows) {
          if (f && f.id) activeById.set(String(f.id), f);
        }
      }
      const graphById = new Map();
      if (Array.isArray(state.allFlows)) {
        for (const f of state.allFlows) {
          if (f && f.id) graphById.set(String(f.id), f);
        }
      }
      if (state.currentFlow && state.currentFlow.id) {
        graphById.set(String(state.currentFlow.id), state.currentFlow);
      }
      const cachedByID = (state.flowsByID && typeof state.flowsByID === 'object') ? state.flowsByID : null;
      const mergedFlows = [];
      for (const [id, summary] of activeById.entries()) {
        const graph = graphById.get(id) || (cachedByID ? cachedByID[id] : null) || null;
        const summaryStatus = String((summary && summary.status) || '').toLowerCase();
        const graphStatus = graph ? String(graph.status || '').toLowerCase() : '';
        if (graph && graphStatus === summaryStatus && Array.isArray(graph.nodes)) {
          // Fresher summary fields (status, origin_session_attention_state,
          // has_unresolved_failed) always win over the cached graph.
          const merged = Object.assign({}, graph, summary);
          if (typeof summary.has_unresolved_failed === 'boolean') {
            // Do not let stale graph.nodes re-trigger (or hide) a red dot.
            merged.nodes = undefined;
          }
          mergedFlows.push(merged);
        } else {
          // Status changed or no graph loaded yet: trust the fresh summary.
          mergedFlows.push(summary);
        }
      }
      for (const [id, graph] of graphById.entries()) {
        if (activeById.has(id)) continue;
        mergedFlows.push(graph);
      }
      const hasFailed = mergedFlows.some((f) => typeof AceLab.isFlowBlockingFailure === 'function'
        ? AceLab.isFlowBlockingFailure(f)
        : Boolean(f && f.status === 'failed' && f.has_unresolved_failed));
      const hasActive = mergedFlows.some((f) => f && (f.status === 'queued' || f.status === 'running'));
      flowDot.hidden = !hasFailed && !hasActive;
      flowDot.className = 'rail-dot ' + (hasFailed ? 'red' : 'purple');
    }

    if (state.popover && state.popover.kind === 'workers' && typeof AceLab.refreshWorkersPopover === 'function') {
      AceLab.refreshWorkersPopover();
    }
  }

  function startLazyDraft(projectID, opts) {
    const silent = typeof opts === 'object' && opts !== null ? Boolean(opts.silent) : Boolean(opts);
    AceLab.syncActiveComposerToState();
    AceLab.clearProbeTimer();
    AceLab.stopWaitingTimer();
    state.sessionLoadSeq++;

    const choices = AceLab.availableModelChoices();
    const defRef = state.defaultRoleModel || (choices.length > 0 ? choices[0] : null);
    const defChoice = defRef ? AceLab.findModelChoice(defRef.model_id, defRef.engine_id) : null;
    const defEffort = AceLab.resolveEffortForModel(defChoice, defRef ? defRef.effort : '');
    const defMode = (state.settings && state.settings.default_mode === 'ask_plan') ? 'ask_plan' : 'act';
    const defUnattended = Boolean(state.settings && state.settings.default_unattended);
    const nowMs = Date.now();

    state.draft = {
      id: `draft-${nowMs}-${Math.random().toString(36).slice(2, 7)}`,
      primary_project_id: projectID || null,
      linked_project_ids: [],
      title: projectID ? (projectByID(projectID)?.display_name || t('sidebar.new_session')) : t('sidebar.general'),
      text: '',
      attachments: [],
      mode: defMode,
      unattended_mode: defUnattended,
      user_overridden_controls: false,
      role_id: 'implementer',
      model_id: defRef ? (defRef.model_id || null) : null,
      engine_id: defRef ? (defRef.engine_id || null) : null,
      behavior_profile_id: defRef ? (defRef.behavior_profile_id || null) : null,
      effort: defEffort || '',
      plan_swarm_review_rounds: null,
      impl_swarm_review_rounds: null,
      explicitly_saved: false,
      created_at: nowMs,
      updated_at: nowMs
    };
    state.draftMode = defMode;
    state.draftUnattended = defUnattended;
    state.draftPlanSwarmReviewRounds = null;
    state.draftImplSwarmReviewRounds = null;
    state.currentSessionId = null;
    state.currentSession = null;
    state.liveTurns = {};
    state.events = [];
    state.eventsHasMore = false;
    state.eventsOldestSeq = 0;
    state.loadingOlderEvents = false;
    state.checkpoints = [];
    state.promptQueue = [];
    state.handoffCard = null;
    state.handoffConsumedOverride = null;
    state.handoffSubmitting = false;
    state.handoffError = null;
    state.evidence = null;
    state.attachments = [];
    state.waitingSinceMs = null;
    state.pinnedToBottom = true;

    AceLab.restoreComposerFromActiveTarget();
    renderSidebar();
    AceLab.renderChatView();
    if (typeof AceLab.resetFileViewerForSession === 'function') {
      AceLab.resetFileViewerForSession();
    }
    if (state.draft && state.draft.id && typeof AceLab.saveLastChatTarget === 'function') {
      AceLab.saveLastChatTarget('draft', state.draft.id);
    }
    if (typeof AceLab.syncDocumentTitle === 'function') AceLab.syncDocumentTitle();
    if (!silent) {
      if (isPhoneViewport()) AceLab.switchView('chat');
      const inp = el('chat-in');
      if (inp && typeof inp.focus === 'function') inp.focus();
      showToast(projectID ? tr('sidebar.draft_scoped_toast', 'Draft scoped to project (lazy)') : tr('sidebar.draft_general_toast', 'Draft [GN] General created (lazy)'));
    }
  }

  function resumeNewDraft(draftId, opts) {
    const options = (opts && typeof opts === 'object') ? opts : {};
    const saved = AceLab.findNewDraft(draftId);
    if (!saved) return;
    if (!state.currentSessionId && state.draft && state.draft.id === saved.id) {
      AceLab.switchView('chat', options.skipHistory ? { skipHash: true } : undefined);
      if (typeof AceLab.saveLastChatTarget === 'function') AceLab.saveLastChatTarget('draft', saved.id);
      if (typeof AceLab.syncDocumentTitle === 'function') AceLab.syncDocumentTitle();
      const inp = el('chat-in');
      if (inp && typeof inp.focus === 'function') inp.focus();
      return;
    }
    AceLab.syncActiveComposerToState();
    AceLab.clearProbeTimer();
    AceLab.stopWaitingTimer();
    state.sessionLoadSeq++;

    state.draft = Object.assign({}, saved, {
      linked_project_ids: Array.isArray(saved.linked_project_ids) ? saved.linked_project_ids.slice() : [],
      attachments: AceLab.cloneAttachments(saved.attachments)
    });
    state.draftMode = state.draft.mode || 'act';
    state.draftUnattended = Boolean(state.draft.unattended_mode);
    state.draftPlanSwarmReviewRounds = typeof AceLab.coerceSwarmReviewRounds === 'function'
      ? AceLab.coerceSwarmReviewRounds(saved.plan_swarm_review_rounds)
      : ((typeof saved.plan_swarm_review_rounds === 'number') ? saved.plan_swarm_review_rounds : null);
    state.draftImplSwarmReviewRounds = typeof AceLab.coerceSwarmReviewRounds === 'function'
      ? AceLab.coerceSwarmReviewRounds(saved.impl_swarm_review_rounds)
      : ((typeof saved.impl_swarm_review_rounds === 'number') ? saved.impl_swarm_review_rounds : null);
    state.currentSessionId = null;
    state.currentSession = null;
    state.liveTurns = {};
    state.events = [];
    state.eventsHasMore = false;
    state.eventsOldestSeq = 0;
    state.loadingOlderEvents = false;
    state.checkpoints = [];
    state.promptQueue = [];
    state.handoffCard = null;
    state.handoffConsumedOverride = null;
    state.handoffSubmitting = false;
    state.handoffError = null;
    state.evidence = null;
    state.waitingSinceMs = null;
    state.pinnedToBottom = true;

    AceLab.restoreComposerFromActiveTarget();
    renderSidebar();
    AceLab.renderChatView();
    if (typeof AceLab.resetFileViewerForSession === 'function') {
      AceLab.resetFileViewerForSession();
    }
    AceLab.switchView('chat', {
      skipHash: Boolean(options.skipHistory),
      boot: Boolean(options.fromBoot)
    });
    if (typeof AceLab.saveLastChatTarget === 'function') AceLab.saveLastChatTarget('draft', saved.id);
    if (typeof AceLab.syncDocumentTitle === 'function') AceLab.syncDocumentTitle();
    const inp = el('chat-in');
    if (inp && typeof inp.focus === 'function') inp.focus();
  }

  function discardNewDraft(draftId) {
    if (!draftId) return;
    const wasActive = Boolean(!state.currentSessionId && state.draft && state.draft.id === draftId);
    AceLab.deleteNewDraft(draftId);
    if (wasActive) {
      state.draft = null;
      const inp = el('chat-in');
      if (inp) inp.value = '';
      state.attachments = [];
      startLazyDraft(null, true);
    } else {
      renderSidebar();
      if (typeof AceLab.updateDraftStatusUI === 'function') {
        AceLab.updateDraftStatusUI();
      }
    }
    showToast(tr('sidebar.draft_discarded_toast', 'Draft discarded'));
  }

  function saveCurrentDraftExplicitly() {
    if (!state.draft) return;
    state.draft.explicitly_saved = true;
    AceLab.syncActiveComposerToState({ immediate: true });
    AceLab.renderTimeline();
    showToast(tr('sidebar.saved_drafts_toast', 'Saved to Drafts'));
  }

  async function selectSession(sid, opts) {
    if (!sid) return;
    const options = (opts && typeof opts === 'object') ? opts : {};
    state.deferredSessionHydrateId = null;
    const prevSid = state.currentSessionId;
    const switching = prevSid !== sid || Boolean(state.draft) || Boolean(state.currentSession && state.currentSession.id !== sid);
    if (prevSid && typeof AceLab.saveChatScrollState === 'function') {
      AceLab.saveChatScrollState(prevSid, el('chat-scroll'));
    }
    AceLab.syncActiveComposerToState();
    AceLab.clearProbeTimer();
    AceLab.stopWaitingTimer();
    if (prevSid !== sid) {
      state.handoffSubmitting = false;
    }
    state.draft = null;
    state.currentSessionId = sid;
    if (isPhoneViewport() && state.view === 'sessions' && typeof AceLab.switchView === 'function') {
      // Switch to chat immediately so the phone transition feels instant and the
      // route push below produces exactly one history entry (#sessions -> #chat/<sid>).
      AceLab.switchView('chat', { skipHash: true });
    }
    if (
      !options.fromPopState &&
      !options.skipHistory &&
      !options.autoFallback &&
      !options.fromBoot &&
      typeof AceLab.syncRoute === 'function'
    ) {
      state.routeSessionId = sid;
      AceLab.syncRoute({ view: 'chat', sessionId: sid, push: true });
    }
    for (const k of Object.keys(state.liveTurns)) {
      if (k !== sid) delete state.liveTurns[k];
    }
    if (switching) {
      state.currentSession = findSessionByID(sid);
      state.events = [];
      state.checkpoints = [];
      state.promptQueue = [];
      state.handoffCard = null;
      state.evidence = null;
      if (Array.isArray(state.optimisticMessages)) {
        state.optimisticMessages = state.optimisticMessages.filter((m) => m && (m.sessionId === sid || m.status === 'sending'));
      }
      if (state.seenSeqs && typeof state.seenSeqs.clear === 'function') {
        state.seenSeqs.clear();
      }
    }
    AceLab.restoreComposerFromActiveTarget();
    state.handoffConsumedOverride = null;
    state.handoffError = null;
    state.evCheckIdx = 0;
    state.evViewportIdx = 0;
    state.waitingSinceMs = null;
    state.pinnedToBottom = true;
    state.eventsHasMore = false;
    state.eventsOldestSeq = 0;
    state.loadingOlderEvents = false;

    const seq = ++state.sessionLoadSeq;
    if (switching) {
      renderSidebar();
      AceLab.renderChatView();
    }
    const data = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}?after_seq=0`);
    if (seq !== state.sessionLoadSeq || state.draft || state.currentSessionId !== sid) return;

    state.currentSession = data.session || null;
    // Persist the last chat target only after the session load succeeded, so a
    // missing/404 deep link never overwrites a valid prior target.
    if (state.currentSession && typeof AceLab.saveLastChatTarget === 'function') {
      AceLab.saveLastChatTarget('session', sid);
    }
    if (typeof AceLab.syncDocumentTitle === 'function') AceLab.syncDocumentTitle();
    if (state.currentSession && (state.currentSession.attention_state === 'running' || state.currentSession.attention_state === 'waiting_exec')) {
      const isStopping = Boolean(state.stoppingSessions && state.stoppingSessions.has(sid));
      const stoppedSeq = Number((state.stoppedTurnSeqs && state.stoppedTurnSeqs[sid]) || 0);
      const turnCount = Number(state.currentSession.turn_count || 0);
      if (isStopping || (stoppedSeq > 0 && turnCount <= stoppedSeq)) {
        state.currentSession.attention_state = 'idle';
      } else if (stoppedSeq > 0 && turnCount > stoppedSeq) {
        delete state.stoppedTurnSeqs[sid];
        if (state.stoppedTurnEpoch) delete state.stoppedTurnEpoch[sid];
      }
    }
    if (
      state.currentSession &&
      (state.currentSession.attention_state === 'running' || state.currentSession.attention_state === 'waiting_exec') &&
      typeof AceLab.reconcileRunningSessionBuckets === 'function'
    ) {
      AceLab.reconcileRunningSessionBuckets(
        sid,
        Object.assign({}, state.currentSession, {
          forceRunning: state.currentSession.attention_state === 'running',
        })
      );
    }
    const fetchedEvents = Array.isArray(data.events) ? data.events.slice() : [];
    const fetchedSeqs = new Set(fetchedEvents.map((e) => e && e.seq));
    const maxFetchedSeq = fetchedEvents.reduce(
      (mx, e) => (e && typeof e.seq === 'number' && e.seq > mx ? e.seq : mx),
      0
    );
    const midFlightEvents = (state.events || []).filter((e) =>
      e && e.session_id === sid && typeof e.seq === 'number' && e.seq > maxFetchedSeq && !fetchedSeqs.has(e.seq)
    );
    state.events = midFlightEvents.length > 0
      ? fetchedEvents.concat(midFlightEvents).sort((a, b) => a.seq - b.seq)
      : fetchedEvents;
    state.eventsHasMore = Boolean(data.has_more);
    state.eventsOldestSeq = typeof data.oldest_seq === 'number'
      ? data.oldest_seq
      : (state.events.length > 0 ? state.events[0].seq : 0);
    state.loadingOlderEvents = false;
    state.checkpoints = Array.isArray(data.checkpoints) ? data.checkpoints : [];
    state.promptQueue = Array.isArray(data.prompt_queue) ? data.prompt_queue : [];
    state.handoffCard = data.handoff_card || null;
    state.evidence = null;

    // Populate seenSeqs / lastSeq and reconcile optimistic messages against persisted session events.
    for (const ev of state.events) {
      if (!ev) continue;
      if (typeof ev.seq === 'number' && ev.seq > 0) {
        if (state.seenSeqs && typeof state.seenSeqs.add === 'function') {
          state.seenSeqs.add(ev.seq);
        }
        state.lastSeq = Math.max(state.lastSeq || 0, ev.seq);
      }
      if (ev.kind === 'user_message' || ev.kind === 'user_steer') {
        AceLab.reconcileOptimisticUserEvent(sid, ev.summary_text, ev.payload_json);
      }
    }

    // Hydrate mid-turn active_turn snapshot on reload (deduping update_seq <= snap.update_seq).
    if (typeof AceLab.hydrateActiveTurn === 'function') {
      AceLab.hydrateActiveTurn(sid, data.active_turn || null);
    }

    if (state.currentSession && state.currentSession.primary_project_id) {
      touchMRU(state.currentSession.primary_project_id);
    }

    renderSidebar();
    AceLab.renderChatView();
    if (typeof AceLab.syncDocumentTitle === 'function') AceLab.syncDocumentTitle();
    if (typeof AceLab.resetFileViewerForSession === 'function') {
      AceLab.resetFileViewerForSession();
    }
    if (isPhoneViewport() && state.view === 'sessions') {
      AceLab.switchView('chat');
    }

    if (state.currentSession && state.currentSession.active_flow_run_id) {
      const fid = state.currentSession.active_flow_run_id;
      apiFetch(`/api/v1/flows/${encodeURIComponent(fid)}`).then((fdata) => {
        state.flowsByID[fdata.id] = fdata;
        if (seq === state.sessionLoadSeq && !state.draft && state.currentSessionId === sid) {
          AceLab.renderInlineFlowCard();
          renderTopStatus();
          if (typeof AceLab.renderTimeline === 'function' && Array.isArray(state.events) && state.events.some((e) => e && e.kind === 'flow_progress')) {
            AceLab.renderTimeline();
          }
        }
      }).catch(() => {});
    }

    try {
      const ev = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}/evidence`);
      if (seq === state.sessionLoadSeq && !state.draft && state.currentSessionId === sid) {
        state.evidence = ev;
        AceLab.renderEvidenceCard();
      }
    } catch (err) {
      if (err.status !== 404 && seq === state.sessionLoadSeq && !state.draft && state.currentSessionId === sid) {
        showToast(err.message, true);
      }
    }

    if (seq !== state.sessionLoadSeq || state.draft || state.currentSessionId !== sid) return;
    const scrollEl = el('chat-scroll');
    if (scrollEl) {
      const savedScroll = (options.fromPopState || options.fromBoot) && typeof AceLab.getSavedChatScrollState === 'function'
        ? AceLab.getSavedChatScrollState(sid)
        : null;
      if (savedScroll && !savedScroll.atBottom && savedScroll.top > 0) {
        state.pinnedToBottom = false;
        scrollEl.scrollTop = savedScroll.top;
        if (typeof AceLab.updateJumpLiveButton === 'function') AceLab.updateJumpLiveButton();
      } else {
        scrollEl.scrollTop = scrollEl.scrollHeight;
      }
    }
  }

  let syncSessionInFlight = null;
  let syncSessionInFlightSid = '';
  let syncSessionPending = false;
  let syncSessionNeedEvidence = false;
  let syncSessionNeedFlow = false;

  function recordSyncKindFlags(kind) {
    if (kind === 'visual_evidence' || kind === 'state_delta') {
      syncSessionNeedEvidence = true;
    }
    if (kind === 'state_delta' || kind === 'flow_progress' || kind === 'flow_node_done') {
      syncSessionNeedFlow = true;
    }
  }

  async function runSyncCurrentSessionOnce(sid, needEvidence, needFlow) {
    if (!sid || state.draft || state.currentSessionId !== sid) return;
    const loadSeq = state.sessionLoadSeq;
    const latestLocalSeq = (state.events || []).reduce(
      (mx, e) => (e && typeof e.seq === 'number' && e.seq > mx ? e.seq : mx),
      0
    );
    const data = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}?after_seq=${encodeURIComponent(String(latestLocalSeq))}`);
    if (!data || loadSeq !== state.sessionLoadSeq || state.currentSessionId !== sid || state.draft) return;

    let preserveNewerLiveTurn = false;
    if (data.session) {
      const stoppedSeq = Number((state.stoppedTurnSeqs && state.stoppedTurnSeqs[sid]) || 0);
      if (
        (state.stoppingSessions && state.stoppingSessions.has(sid)) ||
        ((data.session.attention_state === 'running' || data.session.attention_state === 'waiting_exec') && stoppedSeq > 0 && Number(data.session.turn_count || 0) <= stoppedSeq)
      ) {
        data.session.attention_state = 'idle';
      }
      state.currentSession = data.session;
      if (
        (state.currentSession.attention_state === 'running' || state.currentSession.attention_state === 'waiting_exec') &&
        typeof AceLab.reconcileRunningSessionBuckets === 'function'
      ) {
        AceLab.reconcileRunningSessionBuckets(
          sid,
          Object.assign({}, state.currentSession, {
            forceRunning: state.currentSession.attention_state === 'running',
          })
        );
      } else if (
        state.currentSession.attention_state !== 'running' &&
        state.currentSession.attention_state !== 'waiting_exec' &&
        !(state.stoppingSessions && state.stoppingSessions.has(sid))
      ) {
        const activeEntry = state.sessionsBuckets && Array.isArray(state.sessionsBuckets.active_now)
          ? state.sessionsBuckets.active_now.find((s) => s && s.id === sid)
          : null;
        if (activeEntry) {
          const syncedTurnCount = Number(state.currentSession.turn_count || 0);
          const activeTurnCount = Number(activeEntry.turn_count || 0);
          const syncedUpdatedAt = Number(state.currentSession.updated_at || 0);
          const activeUpdatedAt = Number(activeEntry.updated_at || 0);
          const hasFresherTimestamp = Number.isFinite(syncedUpdatedAt) && activeUpdatedAt > 0 && syncedUpdatedAt > activeUpdatedAt;
          const live = state.liveTurns ? state.liveTurns[sid] : null;
          const liveTurnSeq = Number((live && live.turnSeq) || 0);
          const liveTurnFloor = hasFresherTimestamp ? Math.max(syncedTurnCount, activeTurnCount) : syncedTurnCount;
          const hasNewerLiveTurn = Boolean(live && (isInFlightOptimisticLiveTurn(live) || liveTurnSeq > liveTurnFloor));
          if ((syncedTurnCount >= activeTurnCount || hasFresherTimestamp) && !hasNewerLiveTurn) {
            const nextState = state.currentSession.attention_state;
            if (nextState === 'idle') {
              activeEntry.turn_count = hasFresherTimestamp
                ? syncedTurnCount
                : Math.max(activeTurnCount, syncedTurnCount);
              if (Number.isFinite(syncedUpdatedAt) && syncedUpdatedAt > 0) {
                activeEntry.updated_at = Math.max(activeUpdatedAt, syncedUpdatedAt);
              }
              if (typeof AceLab.reconcileStoppedSessionBuckets === 'function') {
                AceLab.reconcileStoppedSessionBuckets(sid);
              }
              if (live && liveTurnSeq <= liveTurnFloor) {
                if (typeof AceLab.pruneLiveCollapsedOutputs === 'function') {
                  AceLab.pruneLiveCollapsedOutputs(live.id);
                }
                delete state.liveTurns[sid];
              }
              if (typeof AceLab.renderSidebar === 'function') AceLab.renderSidebar();
              if (typeof AceLab.renderTopStatus === 'function') AceLab.renderTopStatus();
            } else if (
              nextState === 'errored' ||
              nextState === 'handoff' ||
              nextState === 'blocked' ||
              nextState === 'archived'
            ) {
              if (live && liveTurnSeq <= liveTurnFloor) {
                if (typeof AceLab.pruneLiveCollapsedOutputs === 'function') {
                  AceLab.pruneLiveCollapsedOutputs(live.id);
                }
                delete state.liveTurns[sid];
              }
              if (typeof AceLab.loadBootstrap === 'function') {
                Promise.resolve(AceLab.loadBootstrap(true)).catch(() => {});
              }
            }
          } else if (hasNewerLiveTurn) {
            preserveNewerLiveTurn = true;
          }
        }
      }
    }
    if (Array.isArray(data.checkpoints)) state.checkpoints = data.checkpoints;
    if (Array.isArray(data.prompt_queue)) state.promptQueue = data.prompt_queue;
    if (data.handoff_card !== undefined) state.handoffCard = data.handoff_card || null;

    let addedEvents = false;
    if (latestLocalSeq === 0 && (!state.events || state.events.length === 0)) {
      state.events = Array.isArray(data.events) ? data.events.slice() : [];
      state.eventsHasMore = Boolean(data.has_more);
      state.eventsOldestSeq = typeof data.oldest_seq === 'number'
        ? data.oldest_seq
        : (state.events.length > 0 ? state.events[0].seq : 0);
      for (const ev of state.events) {
        if (!ev) continue;
        addedEvents = true;
        if (typeof ev.seq === 'number') {
          state.seenSeqs.add(ev.seq);
          state.lastSeq = Math.max(state.lastSeq, ev.seq);
        }
        if (ev.kind === 'user_message' || ev.kind === 'user_steer') {
          AceLab.reconcileOptimisticUserEvent(sid, ev.summary_text, ev.payload_json);
        }
      }
    } else if (Array.isArray(data.events) && data.events.length > 0) {
      const existingSeqs = new Set((state.events || []).map((e) => e.seq));
      for (const ev of data.events) {
        if (!ev || existingSeqs.has(ev.seq)) continue;
        existingSeqs.add(ev.seq);
        state.events.push(ev);
        addedEvents = true;
        if (typeof ev.seq === 'number') {
          state.seenSeqs.add(ev.seq);
          state.lastSeq = Math.max(state.lastSeq, ev.seq);
        }
        if (ev.kind === 'user_message' || ev.kind === 'user_steer') {
          AceLab.reconcileOptimisticUserEvent(sid, ev.summary_text, ev.payload_json);
        }
      }
      if (addedEvents) {
        state.events.sort((a, b) => a.seq - b.seq);
      }
    }

    if (typeof AceLab.hydrateActiveTurn === 'function' && (data.active_turn || !preserveNewerLiveTurn)) {
      AceLab.hydrateActiveTurn(sid, data.active_turn || null);
    }

    renderSidebar();
    AceLab.renderChatView();

    if (
      state.currentSession &&
      state.currentSession.active_flow_run_id &&
      (needFlow || !state.flowsByID[state.currentSession.active_flow_run_id])
    ) {
      const fid = state.currentSession.active_flow_run_id;
      apiFetch(`/api/v1/flows/${encodeURIComponent(fid)}`).then((fdata) => {
        if (fdata && fdata.id) state.flowsByID[fdata.id] = fdata;
        if (loadSeq === state.sessionLoadSeq && state.currentSessionId === sid && !state.draft) {
          AceLab.renderInlineFlowCard();
          renderTopStatus();
          if (typeof AceLab.renderTimeline === 'function' && Array.isArray(state.events) && state.events.some((e) => e && e.kind === 'flow_progress')) {
            AceLab.renderTimeline();
          }
        }
      }).catch(() => {});
    }

    if (needEvidence) {
      try {
        const ev = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}/evidence`);
        if (loadSeq === state.sessionLoadSeq && state.currentSessionId === sid && !state.draft) {
          state.evidence = ev;
          AceLab.renderEvidenceCard();
        }
      } catch (err) {
        if (err.status !== 404 && loadSeq === state.sessionLoadSeq && state.currentSessionId === sid) {
          showToast(err.message, true);
        }
      }
    }

    if (addedEvents && state.pinnedToBottom) {
      const nextScrollEl = el('chat-scroll');
      if (nextScrollEl) nextScrollEl.scrollTop = nextScrollEl.scrollHeight;
    }
  }

  async function syncCurrentSessionState(sid, kind) {
    if (!sid || state.draft || state.currentSessionId !== sid) return;
    if (syncSessionInFlight && syncSessionInFlightSid === sid) {
      recordSyncKindFlags(kind);
      syncSessionPending = true;
      return syncSessionInFlight;
    }

    syncSessionInFlightSid = sid;
    syncSessionPending = false;
    syncSessionNeedEvidence = false;
    syncSessionNeedFlow = false;
    recordSyncKindFlags(kind);

    const runPromise = (async () => {
      while (true) {
        const needEv = syncSessionNeedEvidence;
        const needFl = syncSessionNeedFlow;
        syncSessionPending = false;
        syncSessionNeedEvidence = false;
        syncSessionNeedFlow = false;
        await runSyncCurrentSessionOnce(sid, needEv, needFl);
        if (!syncSessionPending || state.currentSessionId !== sid || state.draft) break;
      }
    })();

    syncSessionInFlight = runPromise;
    try {
      return await runPromise;
    } finally {
      if (syncSessionInFlight === runPromise) {
        syncSessionInFlight = null;
        syncSessionInFlightSid = '';
        syncSessionPending = false;
        syncSessionNeedEvidence = false;
        syncSessionNeedFlow = false;
      }
    }
  }

  async function loadOlderSessionEvents() {
    const sid = state.currentSessionId;
    if (!sid || state.draft || state.loadingOlderEvents || !state.eventsHasMore || !state.eventsOldestSeq) {
      return;
    }
    const seq = state.sessionLoadSeq;
    const sc = el('chat-scroll');
    const prevScrollHeight = sc ? sc.scrollHeight : 0;
    const prevScrollTop = sc ? sc.scrollTop : 0;
    state.pinnedToBottom = false;
    state.loadingOlderEvents = true;
    AceLab.renderTimeline();

    try {
      const data = await apiFetch(
        `/api/v1/sessions/${encodeURIComponent(sid)}?before_seq=${encodeURIComponent(String(state.eventsOldestSeq))}&limit=200`
      );
      if (seq !== state.sessionLoadSeq || state.currentSessionId !== sid) return;
      const older = Array.isArray(data.events) ? data.events : [];
      const existingSeqs = new Set((state.events || []).map((e) => e.seq));
      const toPrepend = older.filter((e) => !existingSeqs.has(e.seq));
      state.events = toPrepend.concat(state.events || []);
      state.events.sort((a, b) => a.seq - b.seq);
      state.eventsHasMore = Boolean(data.has_more);
      if (typeof data.oldest_seq === 'number' && data.oldest_seq > 0) {
        state.eventsOldestSeq = data.oldest_seq;
      } else if (state.events.length > 0) {
        state.eventsOldestSeq = state.events[0].seq;
      }
      state.loadingOlderEvents = false;
      state.pinnedToBottom = false;
      AceLab.renderTimeline();
      if (sc) {
        const nextScrollHeight = sc.scrollHeight;
        sc.scrollTop = prevScrollTop + Math.max(0, nextScrollHeight - prevScrollHeight);
      }
    } catch (err) {
      if (seq !== state.sessionLoadSeq) return;
      state.loadingOlderEvents = false;
      AceLab.renderTimeline();
      showToast(err.message, true);
    }
  }

  async function commitInlineRename(inp) {
    const sid = state.renamingSid;
    if (!sid) return;
    const nextTitle = inp ? inp.value.trim() : '';
    state.renamingSid = null;
    const existing = findSessionByID(sid);
    if (!nextTitle || (existing && existing.title === nextTitle)) {
      renderSidebar();
      return;
    }
    try {
      const updated = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}`, {
        method: 'PATCH',
        json: { title: nextTitle }
      });
      if (state.currentSessionId === sid && updated) {
        state.currentSession = updated;
      }
      showToast(tr('sidebar.renamed_toast', 'Renamed to "{title}"', { title: nextTitle }));
      await AceLab.loadBootstrap(true);
      AceLab.renderHeader();
    } catch (err) {
      renderSidebar();
      showToast(err.message, true);
    }
  }

  async function runSessionSearch() {
    const seq = ++state.searchLoadSeq;
    if (typeof AceLab.saveProjectFilterToStorage === 'function') {
      AceLab.saveProjectFilterToStorage(state.projectFilter || 'ALL');
    }
    const q = state.searchQuery.trim();
    if (!q && !state.includeArchive) {
      state.searchResults = null;
      renderSidebar();
      return;
    }
    const params = new URLSearchParams();
    params.set('project', state.projectFilter || 'ALL');
    if (q) params.set('q', q);
    if (state.includeArchive) params.set('include_archive', 'true');
    if (state.hideFlowSessions) params.set('exclude_flow', 'true');
    const data = await apiFetch(`/api/v1/sessions?${params.toString()}`);
    if (seq !== state.searchLoadSeq) return;
    state.searchResults = Array.isArray(data.sessions) ? data.sessions : [];
    renderSidebar();
  }

  async function saveProjectLink(targetSid) {
    const sid = targetSid || state.currentSessionId;
    const sess = sid ? findSessionByID(sid) : activeSessionObj();
    if (!sess) return;
    const nextPrimary = sess.primary_project_id || null;
    const scope = el('popover-host') || document;
    const checkedNodes = typeof scope.querySelectorAll === 'function'
      ? scope.querySelectorAll('input[name="linked-proj"]:checked')
      : [];
    const linked = Array.from(checkedNodes).map((cb) => cb.value);
    try {
      await apiFetch(`/api/v1/sessions/${encodeURIComponent(sess.id)}/project`, {
        method: 'PATCH',
        json: { primary_project_id: nextPrimary, linked_project_ids: linked }
      });
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
      showToast(tr('sidebar.links_updated_toast', 'Project links updated'));
      await AceLab.loadBootstrap(true);
      if (state.currentSessionId === sess.id) await selectSession(sess.id);
    } catch (err) {
      showToast(err.message, true);
    }
  }

  // Per-session pin request generation + the pre-flight server snapshot. Rapid clicks increment
  // the generation so only the newest request may mutate/render, and the original server state is
  // preserved until the newest request settles so a rollback never reverts to a stale optimistic value.
  const pinReqGen = new Map();
  const pinReqBase = new Map();

  // Both the desktop sidebar and the phone host render the same rows, so two pin buttons share
  // one data-sid. Remember which host owned the focused button and restore inside that host first
  // so desktop keyboard focus never lands on the hidden phone-host duplicate.
  const PIN_BTN_HOST_IDS = ['sidebar-sections', 'phone-sessions-host'];

  function pinBtnHostOf(node) {
    for (const hostId of PIN_BTN_HOST_IDS) {
      const host = typeof el === 'function' ? el(hostId) : null;
      if (host && node && host !== node && typeof host.contains === 'function' && host.contains(node)) {
        return hostId;
      }
    }
    return null;
  }

  // Returns { host } (host is null when the owning container is unknown, e.g. a mock DOM) when the
  // focused element is this session's pin button, otherwise null.
  /**
   * @param {string} sid
   * @returns {{ host: string | null } | null}
   */
  function pinBtnFocusedFor(sid) {
    const doc = typeof document !== 'undefined' ? document : null;
    /** @type {HTMLElement | null} */
    const active = doc && doc.activeElement ? /** @type {any} */ (doc.activeElement) : null;
    if (!active) return null;
    const cls = active.classList && typeof active.classList.contains === 'function';
    if (!cls || !active.classList.contains('sess-pin-btn')) return null;
    const ds = active.dataset || {};
    if (String(ds.sid || '') !== String(sid || '')) return null;
    return { host: pinBtnHostOf(active) };
  }

  /**
   * @param {string} sid
   * @param {string | null} [hostId]
   * @returns {void}
   */
  function restorePinBtnFocus(sid, hostId) {
    const doc = typeof document !== 'undefined' ? document : null;
    if (!doc || typeof doc.querySelector !== 'function') return;
    const sel = `.sess-pin-btn[data-sid="${String(sid || '').replace(/\\/g, '\\\\').replace(/"/g, '\\"')}"]`;
    const scopes = [];
    if (hostId) scopes.push(hostId);
    const fallbackHost = isPhoneViewport() ? 'phone-sessions-host' : 'sidebar-sections';
    if (fallbackHost && scopes.indexOf(fallbackHost) === -1) scopes.push(fallbackHost);
    for (const scopeId of scopes) {
      const host = typeof el === 'function' ? el(scopeId) : null;
      const scoped = host && typeof host.querySelector === 'function' ? host.querySelector(sel) : null;
      if (scoped && typeof scoped.focus === 'function') {
        scoped.focus();
        return;
      }
    }
    /** @type {HTMLElement | null} */
    const target = /** @type {any} */ (doc.querySelector(sel));
    if (target && typeof target.focus === 'function') target.focus();
  }

  async function togglePinSession(sid) {
    const targetSid = sid ? String(sid) : '';
    if (!targetSid) return;
    const sess = findSessionByID(targetSid);
    if (!sess) return;
    if (sess.archived || sess.attention_state === 'archived') return;
    const nextPinned = !isSessionPinned(sess);
    const gen = (pinReqGen.get(targetSid) || 0) + 1;
    pinReqGen.set(targetSid, gen);
    if (!pinReqBase.has(targetSid)) {
      pinReqBase.set(targetSid, { pinned: Boolean(sess.pinned), pinned_at: Number(sess.pinned_at || 0) });
    }
    const isLatest = () => pinReqGen.get(targetSid) === gen;
    const optimisticAt = nextPinned ? Math.floor(Date.now() / 1000) : 0;

    const applyPinned = (value, at) => {
      const patched = new Set();
      const patch = (s) => {
        if (!s || s.id !== targetSid || patched.has(s)) return;
        patched.add(s);
        s.pinned = value;
        s.pinned_at = at;
      };
      patch(state.currentSession);
      patch(sess);
      const buckets = state.sessionsBuckets || {};
      for (const key of Object.keys(buckets)) {
        const list = buckets[key];
        if (Array.isArray(list)) list.forEach(patch);
      }
      if (Array.isArray(state.searchResults)) state.searchResults.forEach(patch);
    };

    const rerender = () => {
      const wasFocused = pinBtnFocusedFor(targetSid);
      renderSidebar();
      if (wasFocused) restorePinBtnFocus(targetSid, wasFocused.host);
    };

    applyPinned(nextPinned, optimisticAt);
    rerender();

    let updated = null;
    try {
      const res = await apiFetch(`/api/v1/sessions/${encodeURIComponent(targetSid)}`, {
        method: 'PATCH',
        json: { pinned: nextPinned }
      });
      updated = res && res.session ? res.session : res;
    } catch (err) {
      // Only the PATCH rejection may roll back, and only while this request still owns the state.
      if (!isLatest()) return;
      const base = pinReqBase.get(targetSid);
      pinReqBase.delete(targetSid);
      if (base) applyPinned(Boolean(base.pinned), Number(base.pinned_at || 0));
      rerender();
      showToast((err && err.message) || 'Pin update failed', true);
      // Best-effort self-heal: the rollback target is a pre-flight snapshot, so re-sync against the
      // committed server state in case another client moved the pin in the meantime.
      try {
        AceLab.loadBootstrap(true).catch(() => {});
      } catch (_err) {
        // Self-heal is best-effort; the optimistic rollback already ran.
      }
      return;
    }

    const hasUpdated = Boolean(updated && typeof updated === 'object');
    const mergedPinned = hasUpdated && typeof updated.pinned === 'boolean' ? updated.pinned : nextPinned;
    const returnedAt = hasUpdated ? Number(updated.pinned_at || 0) : 0;
    const mergedPinnedAt = returnedAt > 0 ? returnedAt : (mergedPinned ? optimisticAt : 0);

    if (!isLatest()) {
      // A newer request owns the rendered state, but the server has committed THIS response: record
      // it as the rollback base so a later failure of the newer request reverts to the true committed
      // state instead of the stale pre-flight snapshot. Only while a newer request is still in flight
      // (it is the sole holder of pinReqBase), so no stale base leaks after it settles.
      if (pinReqBase.has(targetSid)) {
        pinReqBase.set(targetSid, { pinned: mergedPinned, pinned_at: mergedPinnedAt });
      }
      return;
    }
    pinReqBase.delete(targetSid);
    if (hasUpdated) {
      applyPinned(mergedPinned, mergedPinnedAt);
      rerender();
      showToast(t(mergedPinned ? 'session.pinned_toast' : 'session.unpinned_toast'));
    } else {
      showToast(t(nextPinned ? 'session.pinned_toast' : 'session.unpinned_toast'));
    }

    try {
      await AceLab.loadBootstrap(true);
    } catch (_err) {
      // The pin is already committed server-side: a failed refresh must never roll it back.
    }
  }

  function isInFlightOptimisticLiveTurn(live) {
    if (!live || !live._optimisticClientId) return false;
    const opt = (state.optimisticMessages || []).find((m) => m && m.clientId === live._optimisticClientId);
    if (opt && opt.status && opt.status !== 'sending') return false;
    return true;
  }

  function isUnconfirmedOptimisticLiveTurn(live) {
    return Boolean(live && live._optimisticClientId && Number(live.lastUpdateSeq || 0) === 0);
  }

  function clearSessionRunningState(sid) {
    const clearOne = (s) => {
      if (s && s.id === sid && (s.attention_state === 'running' || s.attention_state === 'waiting_exec')) {
        s.attention_state = 'idle';
      }
    };
    clearOne(state.currentSession);
    for (const s of AceLab.allSessionsFlat()) {
      clearOne(s);
    }
    if (Array.isArray(state.searchResults)) {
      for (const s of state.searchResults) {
        clearOne(s);
      }
    }
    if (typeof AceLab.reconcileStoppedSessionBuckets === 'function') {
      AceLab.reconcileStoppedSessionBuckets(sid);
    }
    renderTopStatus();
  }

  async function stopSession(sid) {
    const draftIdToCancel = !sid
      ? (state.draft && state.draft.id && state.draftCreatePromises && state.draftCreatePromises[state.draft.id] ? state.draft.id : '')
      : (state.draftCreatePromises && state.draftCreatePromises[sid] ? sid : '');
    if (draftIdToCancel) {
      if (!(state.cancelledDraftIds instanceof Set)) {
        state.cancelledDraftIds = new Set();
      }
      if (!state.cancelledDraftIds.has(draftIdToCancel)) {
        state.cancelledDraftIds.add(draftIdToCancel);
        if (typeof AceLab.renderComposerActions === 'function') {
          AceLab.renderComposerActions();
        }
        showToast(tr('sidebar.cancelling_draft_toast', 'Cancelling draft session…'));
      }
      return;
    }

    if (!sid || state.stoppingSessions.has(sid)) return;
    state.stoppingSessions.add(sid);
    if (!state.sendStopGen || typeof state.sendStopGen !== 'object') {
      state.sendStopGen = {};
    }
    state.sendStopGen[sid] = Number(state.sendStopGen[sid] || 0) + 1;
    if (state.inFlightSendControllers && state.inFlightSendControllers[sid] instanceof Set) {
      const controllers = Array.from(state.inFlightSendControllers[sid]);
      state.inFlightSendControllers[sid].clear();
      for (const ctrl of controllers) {
        try {
          if (ctrl && typeof ctrl.abort === 'function') ctrl.abort();
        } catch (abortErr) {
          // Ignore controller abort errors.
        }
      }
    }
    const liveBefore = state.liveTurns ? state.liveTurns[sid] : null;
    const sessBefore = findSessionByID(sid);
    const maxEvTurn = (state.currentSessionId === sid && Array.isArray(state.events))
      ? state.events.reduce((mx, e) => {
          const ts = Number((e && e.turn_seq) || 0);
          return ts > mx ? ts : mx;
        }, 0)
      : 0;
    const liveBeforeTurnSeq = (liveBefore && !isUnconfirmedOptimisticLiveTurn(liveBefore))
      ? Number(liveBefore.turnSeq || 0)
      : 0;
    const curTurnSeq = Math.max(
      liveBeforeTurnSeq,
      Number((sessBefore && sessBefore.turn_count) || 0),
      maxEvTurn
    );
    if (typeof AceLab.renderComposerActions === 'function') {
      AceLab.renderComposerActions();
    }
    if (typeof AceLab.refreshWorkersPopover === 'function') {
      AceLab.refreshWorkersPopover();
    }
    try {
      await apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}/stop`, { method: 'POST', json: {} });
      const liveAfter = state.liveTurns ? state.liveTurns[sid] : null;
      const liveAfterTurnSeq = (liveAfter && !isUnconfirmedOptimisticLiveTurn(liveAfter))
        ? Number(liveAfter.turnSeq || 0)
        : 0;
      const stoppedSeq = Math.max(curTurnSeq, liveAfterTurnSeq);
      if (stoppedSeq > 0) {
        if (!state.stoppedTurnSeqs || typeof state.stoppedTurnSeqs !== 'object') {
          state.stoppedTurnSeqs = {};
        }
        state.stoppedTurnSeqs[sid] = Math.max(Number(state.stoppedTurnSeqs[sid] || 0), stoppedSeq);
        state.stopEpoch = Number(state.stopEpoch || 0) + 1;
        if (!state.stoppedTurnEpoch || typeof state.stoppedTurnEpoch !== 'object') {
          state.stoppedTurnEpoch = {};
        }
        state.stoppedTurnEpoch[sid] = state.stopEpoch;
      }
      delete state.liveTurns[sid];
      clearSessionRunningState(sid);
      state.stoppingSessions.delete(sid);
      if (state.currentSessionId === sid && !state.draft) {
        if (typeof AceLab.patchLiveTurnNode === 'function') AceLab.patchLiveTurnNode();
        if (typeof AceLab.renderComposerActions === 'function') AceLab.renderComposerActions();
      }
      renderSidebar();
      if (typeof AceLab.refreshWorkersPopover === 'function') {
        AceLab.refreshWorkersPopover();
      }
      showToast(tr('sidebar.session_stopped_toast', 'Session stopped'));
      await AceLab.loadBootstrap(true);
      if (state.currentSessionId === sid && !state.draft && typeof AceLab.syncCurrentSessionState === 'function') {
        await AceLab.syncCurrentSessionState(sid, 'state_delta');
      }
    } catch (err) {
      showToast(err.message, true);
    } finally {
      state.stoppingSessions.delete(sid);
      if (typeof AceLab.renderComposerActions === 'function') {
        AceLab.renderComposerActions();
      }
      if (typeof AceLab.refreshWorkersPopover === 'function') {
        AceLab.refreshWorkersPopover();
      }
    }
  }

  async function handleStopAll() {
    if (state.stopAllInFlight) return;
    state.stopAllInFlight = true;
    if (typeof AceLab.refreshWorkersPopover === 'function') {
      AceLab.refreshWorkersPopover();
    }
    const addedStoppingSids = [];
    try {
      if (!state.stopAllToken) {
        const armPopover = state.popover;
        const armed = await apiFetch('/api/v1/workers/stop-all', { method: 'POST', json: { arm: true } });
        if (!state.popover || state.popover.kind !== 'workers' || state.popover !== armPopover) return;
        state.stopAllToken = armed.confirm_token;
        state.stopAllArmedLabel = tr('workers.confirm_stop_all', 'Confirm Stop All ({count})', { count: armed.active_workers });
        return;
      }
      const stoppingTargets = [];
      const stoppingSeen = new Set();
      const collectStopping = (s) => {
        if (!s || !s.id || stoppingSeen.has(s.id)) return;
        if (s.attention_state === 'running' || s.attention_state === 'waiting_exec') {
          stoppingSeen.add(s.id);
          stoppingTargets.push(s);
        }
      };
      for (const s of AceLab.allSessionsFlat()) {
        collectStopping(s);
      }
      collectStopping(state.currentSession);
      if (!(state.stoppingSessions instanceof Set)) {
        state.stoppingSessions = new Set();
      }
      for (const s of stoppingTargets) {
        if (!state.stoppingSessions.has(s.id)) {
          state.stoppingSessions.add(s.id);
          addedStoppingSids.push(s.id);
        }
      }
      if (addedStoppingSids.length > 0) {
        if (typeof AceLab.renderComposerActions === 'function') {
          AceLab.renderComposerActions();
        }
        if (typeof AceLab.refreshWorkersPopover === 'function') {
          AceLab.refreshWorkersPopover();
        }
      }
      let res;
      try {
        res = await apiFetch('/api/v1/workers/stop-all', { method: 'POST', json: { confirm_token: state.stopAllToken } });
      } finally {
        for (const sid of addedStoppingSids) {
          state.stoppingSessions.delete(sid);
        }
      }
      state.stopAllToken = null;
      state.stopAllArmedLabel = null;
      state.stopEpoch = Number(state.stopEpoch || 0) + 1;
      if (!state.stoppedTurnEpoch || typeof state.stoppedTurnEpoch !== 'object') {
        state.stoppedTurnEpoch = {};
      }
      const inFlightSids = new Set();
      if (state.liveTurns && typeof state.liveTurns === 'object') {
        for (const k of Object.keys(state.liveTurns)) {
          const live = state.liveTurns[k];
          if (isInFlightOptimisticLiveTurn(live)) {
            inFlightSids.add(k);
            continue;
          }
          const tSeq = !isUnconfirmedOptimisticLiveTurn(live) ? Number((live && live.turnSeq) || 0) : 0;
          if (tSeq > 0) {
            if (!state.stoppedTurnSeqs || typeof state.stoppedTurnSeqs !== 'object') {
              state.stoppedTurnSeqs = {};
            }
            state.stoppedTurnSeqs[k] = Math.max(Number(state.stoppedTurnSeqs[k] || 0), tSeq);
            state.stoppedTurnEpoch[k] = state.stopEpoch;
          }
          delete state.liveTurns[k];
        }
      }
      for (const s of stoppingTargets) {
        if (!s || !s.id || inFlightSids.has(s.id)) continue;
        const tSeq = Number(s.turn_count || 0);
        if (tSeq > 0) {
          if (!state.stoppedTurnSeqs || typeof state.stoppedTurnSeqs !== 'object') {
            state.stoppedTurnSeqs = {};
          }
          state.stoppedTurnSeqs[s.id] = Math.max(Number(state.stoppedTurnSeqs[s.id] || 0), tSeq);
          state.stoppedTurnEpoch[s.id] = state.stopEpoch;
        }
      }
      for (const s of AceLab.allSessionsFlat()) {
        if (s && s.id && !inFlightSids.has(s.id)) {
          clearSessionRunningState(s.id);
        }
      }
      if (state.currentSession && state.currentSession.id && !inFlightSids.has(state.currentSession.id)) {
        clearSessionRunningState(state.currentSession.id);
      }
      if (state.popover && state.popover.kind === 'workers' && typeof AceLab.closePopover === 'function') {
        AceLab.closePopover(false);
      }
      if (typeof AceLab.patchLiveTurnNode === 'function') AceLab.patchLiveTurnNode();
      if (typeof AceLab.renderComposerActions === 'function') AceLab.renderComposerActions();
      renderSidebar();
      showToast(tr('sidebar.stopped_workers_toast', 'Stopped {count} worker(s)', { count: res.stopped_workers }));
      await AceLab.loadBootstrap(true);
      if (state.currentSessionId && !state.draft && typeof AceLab.syncCurrentSessionState === 'function') {
        await AceLab.syncCurrentSessionState(state.currentSessionId, 'state_delta');
      }
    } catch (err) {
      state.stopAllToken = null;
      state.stopAllArmedLabel = null;
      if (addedStoppingSids.length > 0 && typeof AceLab.renderComposerActions === 'function') {
        AceLab.renderComposerActions();
      }
      showToast(err.message, true);
    } finally {
      state.stopAllInFlight = false;
      if (typeof AceLab.refreshWorkersPopover === 'function') {
        AceLab.refreshWorkersPopover();
      }
    }
  }

  function deleteSessionByID(sid) {
    if (!sid) return Promise.resolve();
    return apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}`, { method: 'DELETE' })
      .then(() => {
        if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
        AceLab.closeModal();
        showToast(tr('sidebar.session_deleted_toast', 'Session deleted'));
        delete state.liveTurns[sid];
        AceLab.clearSessionComposerInput(sid);
        if (state.currentSessionId === sid) {
          state.currentSessionId = null;
          state.currentSession = null;
        }
        return AceLab.loadBootstrap(state.currentSessionId !== null);
      })
      .catch((err) => showToast(err.message, true));
  }

  AceLab.registerView('sessions', { render: renderSidebar });

  AceLab.registerActions({
    'clear-search': () => {
      state.searchQuery = '';
      const inp = el('session-search');
      if (inp) inp.value = '';
      runSessionSearch().catch((err) => showToast(err.message, true));
      if (inp && typeof inp.focus === 'function') inp.focus();
    },
    'new-session': (target) => {
      AceLab.openNewDropdown(target || el('new-session-btn'));
    },
    'start-draft': (target) => {
      startLazyDraft(target.dataset.projectId || null, false);
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      AceLab.closeModal();
    },
    'resume-draft': (target) => {
      const did = target && target.dataset ? target.dataset.draftId : '';
      if (!did) return;
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      AceLab.closeModal();
      resumeNewDraft(did);
    },
    'discard-draft': (target) => {
      const did = target && target.dataset ? target.dataset.draftId : '';
      if (!did) return;
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      discardNewDraft(did);
    },
    'save-draft': () => {
      saveCurrentDraftExplicitly();
    },
    'stop-session': () => {
      stopSession(state.currentSessionId);
    },
    'stop-all': () => {
      handleStopAll();
    },
    'open-project-link': (target) => {
      AceLab.openHeaderProjectPopover(el('hdr-proj-btn'), target && target.dataset ? target.dataset.sid : null);
    },
    'save-project-link': (target) => {
      saveProjectLink(target && target.dataset ? target.dataset.sid : null);
    },
    'open-rewind': (target) => {
      const ts = target && target.dataset && target.dataset.turnSeq ? Number(target.dataset.turnSeq) : 0;
      AceLab.openModal('rewind', { turnSeq: ts }).catch((err) => showToast(err.message, true));
    },
    'do-rewind': (target) => {
      const turn = Number(target.dataset.turn || 0);
      const mode = target.dataset.mode || 'code_only';
      if (!state.currentSessionId) return;
      apiFetch(`/api/v1/sessions/${encodeURIComponent(state.currentSessionId)}/rewind`, {
        method: 'POST',
        json: { turn_seq: turn, mode }
      }).then((res) => {
        AceLab.closeModal();
        showToast(tr('sidebar.rewind_completed_toast', 'Rewind ({mode}) completed', { mode }));
        const nextID = res && res.successor_session_id ? res.successor_session_id : state.currentSessionId;
        if (mode === 'both' && state.stoppedTurnSeqs && Object.prototype.hasOwnProperty.call(state.stoppedTurnSeqs, nextID)) {
          const clamped = Math.min(Number(state.stoppedTurnSeqs[nextID] || 0), Math.max(0, turn - 1));
          if (clamped <= 0) {
            delete state.stoppedTurnSeqs[nextID];
            if (state.stoppedTurnEpoch) delete state.stoppedTurnEpoch[nextID];
          } else {
            state.stoppedTurnSeqs[nextID] = clamped;
          }
        }
        if (res && res.user_prompt_raw && mode === 'both') {
          AceLab.setSessionComposerInput(nextID, { text: res.user_prompt_raw, attachments: [] });
          if (nextID === state.currentSessionId) {
            const inp = el('chat-in');
            if (inp) {
              inp.value = res.user_prompt_raw;
              AceLab.resizeTextarea();
              AceLab.renderComposerActions();
            }
          }
        }
        return AceLab.loadBootstrap(true).then(() => selectSession(nextID));
      }).catch((err) => showToast(err.message, true));
    },
    'run-compact': (target) => {
      const sid = (target && target.dataset && target.dataset.sid) || state.currentSessionId;
      if (!sid) return;
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}/compact`, { method: 'POST', json: {} })
        .then((res) => {
          const already = Boolean(res && res.already_compacted === true);
          showToast(already
            ? tr('toast.compact_already', 'Context already compacted', 'コンテキストは既に圧縮されています')
            : tr('toast.compact_done', 'Context compacted', 'コンテキストを圧縮しました'));
          return AceLab.loadBootstrap(true).then(() => selectSession(sid));
        })
        .catch((err) => showToast(err.message, true));
    },
    'run-handoff': (target) => {
      const sid = (target && target.dataset && target.dataset.sid) || state.currentSessionId;
      if (!sid) return;
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      apiFetch(`/api/v1/sessions/${encodeURIComponent(sid)}/handoff`, { method: 'POST', json: {} })
        .then((res) => {
          const succ = (res && res.successor_session_id) ? String(res.successor_session_id) : '';
          // Never deferNav across the awaited bootstrap fetch: the microtask guard
          // would expire before selectSession pushes (or duplicate an in-flight pop),
          // so always close normally and pop the modal entry.
          if (typeof AceLab.closeModal === 'function') AceLab.closeModal();
          showToast(tr('sidebar.handoff_completed_toast', 'Context handoff completed', 'コンテキストの引き継ぎが完了しました'));
          return AceLab.loadBootstrap(true).then(() => (succ ? selectSession(succ) : null));
        })
        .catch((err) => showToast(err.message, true));
    },
    'delete-session': () => {
      deleteSessionByID(state.currentSessionId);
    },
    'flow-open-session': (target) => {
      const sid = String((target && target.dataset && target.dataset.sid) || '');
      const alreadyOnTarget = state.view === 'chat' && Boolean(sid) && state.currentSessionId === sid && !state.draft;
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      if (state.modalKind && typeof AceLab.closeModal === 'function') {
        if (alreadyOnTarget) AceLab.closeModal();
        else AceLab.closeModal({ deferNav: true });
      }
      AceLab.switchView('chat', { skipHash: true });
      // On the already-active session the plain closeModal() pop is in flight, so
      // skipHistory keeps selectSession from synchronously pushing over history.back().
      selectSession(sid, alreadyOnTarget ? { skipHistory: true } : undefined).catch((err) => showToast(err.message, true));
    },
    'palette-select-session': (target) => {
      const sid = String((target && target.dataset && target.dataset.sid) || '');
      const alreadyOnTarget = state.view === 'chat' && Boolean(sid) && state.currentSessionId === sid && !state.draft;
      if (state.modalKind && typeof AceLab.closeModal === 'function') {
        if (alreadyOnTarget) AceLab.closeModal();
        else AceLab.closeModal({ deferNav: true });
      }
      AceLab.switchView('chat', { skipHash: true });
      selectSession(sid, alreadyOnTarget ? { skipHistory: true } : undefined).catch((err) => showToast(err.message, true));
    },
    'load-older-events': () => {
      loadOlderSessionEvents();
    }
  });

  Object.assign(AceLab, {
    sessionSubText,
    isAttentionNeeded,
    projectFilterLabelHTML,
    renderProjectFilterOptions,
    filteredNewDrafts,
    buildDraftRowHTML,
    buildSessionRowHTML,
    compareSessionsForSidebar,
    renderSidebarSectionsHTML,
    renderSidebar,
    togglePinSession,
    renderSessionLists: renderSidebar,
    renderTopStatus,
    startLazyDraft,
    resumeNewDraft,
    discardNewDraft,
    saveCurrentDraftExplicitly,
    selectSession,
    syncCurrentSessionState,
    loadOlderSessionEvents,
    commitInlineRename,
    runSessionSearch,
    saveProjectLink,
    stopSession,
    handleStopAll,
    deleteSessionByID
  });
})();
