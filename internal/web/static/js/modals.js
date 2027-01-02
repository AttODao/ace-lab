'use strict';

(() => {
  /** @type {AceLabTypes.AceLabNamespace} */
  const AceLab = (window.AceLab = window.AceLab || /** @type {any} */ ({}));
  const {
    state, el, esc, safeTone, monogramHTML, showToast, apiFetch, orderedProjects, projectByID,
    visibleSessionsFlat, isSessionVisibleInList, activeSessionObj, deriveDraftTitle
  } = AceLab;

  function ico(name, size) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size) : '';
  }

  function tr(key, fallback, vars) {
    if (typeof AceLab.t === 'function') {
      const val = AceLab.t(key, vars);
      if (val && val !== key) return val;
    }
    let out = fallback !== undefined ? String(fallback) : String(key);
    if (vars && typeof vars === 'object') {
      out = out.replace(/\{([a-zA-Z0-9_.-]+)\}/g, (match, name) => (
        Object.prototype.hasOwnProperty.call(vars, name) && vars[name] !== undefined && vars[name] !== null
          ? String(vars[name])
          : match
      ));
    }
    return out;
  }

  let creatingProject = false;
  let submittingFlowCreate = false;
  const deletingProjects = new Set();
  const savingProjectLinks = new Set();
  const savingProjectRounds = new Set();
  const savingProjectEdits = new Set();
  const savingProjectConfigs = new Set();
  let projectConfigLoadSeq = 0;

  /**
   * @param {'plan' | 'impl'} kind
   * @returns {string}
   */
  function inheritedRoundsLabel(kind) {
    /** @type {Partial<AceLabTypes.UserSettings>} */
    const s = state.settings || {};
    const field = kind === 'plan' ? 'plan_swarm_review_rounds' : 'impl_swarm_review_rounds';
    const fallback = kind === 'plan' ? 1 : 2;
    const val = typeof s[field] === 'number' ? s[field] : fallback;
    const loc = typeof AceLab.resolveEffectiveLocale === 'function'
      ? AceLab.resolveEffectiveLocale(s.ui_language)
      : 'en';
    const sourceLabel = loc === 'ja' ? 'グローバル' : 'Global';
    const fmt = typeof AceLab.formatSwarmReviewRounds === 'function'
      ? AceLab.formatSwarmReviewRounds(val)
      : String(val);
    return `${sourceLabel}: ${fmt}`;
  }

  /**
   * @param {'plan' | 'impl'} kind
   * @param {number | null | undefined} value
   * @param {Record<string, any>} [opts]
   * @returns {string}
   */
  function renderProjectRoundsControl(kind, value, opts) {
    if (typeof AceLab.renderSwarmReviewRoundsControlHTML !== 'function') return '';
    const o = opts || {};
    const labelKey = kind === 'plan' ? 'projects.rounds.plan_label' : 'projects.rounds.impl_label';
    const labelFallback = kind === 'plan' ? 'Plan Swarm review rounds' : 'Implementation Swarm review rounds';
    const label = tr(labelKey, labelFallback);
    const attrs = {};
    attrs[o.attrKey || 'data-project-add-rounds'] = kind;
    if (o.projectId) attrs['data-project-id'] = o.projectId;
    const customAttrs = {};
    customAttrs[o.customAttrKey || 'data-project-add-rounds-custom'] = kind;
    if (o.projectId) customAttrs['data-project-id'] = o.projectId;
    /** @type {Partial<AceLabTypes.UserSettings>} */
    const s = state.settings || {};
    const inheritedVal = kind === 'plan'
      ? (typeof s.plan_swarm_review_rounds === 'number' ? s.plan_swarm_review_rounds : 1)
      : (typeof s.impl_swarm_review_rounds === 'number' ? s.impl_swarm_review_rounds : 2);
    return AceLab.renderSwarmReviewRoundsControlHTML({
      id: o.controlId,
      ariaLabel: label,
      value: (value === null || value === undefined) ? null : value,
      allowInherit: true,
      inheritedValue: inheritedVal,
      inheritedLabel: inheritedRoundsLabel(kind),
      scope: o.projectId ? 'project' : 'project-add',
      kind,
      action: 'project-rounds-seg',
      attrs,
      customInputId: o.customInputId,
      customAttrs
    });
  }

  function readRoundsValueFromControls(controlId, customInputId) {
    const group = el(controlId);
    if (!group) return { ok: true, value: null };
    const active = typeof group.querySelector === 'function'
      ? group.querySelector('[role="radio"][aria-checked="true"]')
      : null;
    const raw = String(active && active.dataset ? active.dataset.val : '').trim();
    if (raw === '') return { ok: true, value: null };
    let parsed = Number.NaN;
    if (raw === 'custom') {
      const inp = el(customInputId);
      const rawC = String(inp && inp.value !== undefined ? inp.value : '').trim();
      parsed = /^-?\d+$/.test(rawC) ? Number(rawC) : Number.NaN;
    } else {
      parsed = /^-?\d+$/.test(raw) ? Number(raw) : Number.NaN;
    }
    const valid = typeof AceLab.isValidSwarmReviewRounds === 'function'
      ? AceLab.isValidSwarmReviewRounds(parsed)
      : (parsed === -1 || (Number.isInteger(parsed) && parsed >= 0 && parsed <= 50));
    if (!valid) return { ok: false, value: null };
    return { ok: true, value: parsed };
  }

  function readRoundsControlSnapshot(controlId, customInputId) {
    const group = el(controlId);
    if (!group) return null;
    const active = typeof group.querySelector === 'function'
      ? group.querySelector('[role="radio"][aria-checked="true"]')
      : null;
    const val = active && active.dataset && active.dataset.val !== undefined
      ? String(active.dataset.val)
      : '';
    const customInput = el(customInputId);
    return {
      val,
      custom: customInput ? String(customInput.value || '') : ''
    };
  }

  function restoreRoundsControlSnapshot(controlId, customInputId, snap) {
    if (!snap || typeof snap !== 'object') return;
    const group = el(controlId);
    if (!group || typeof group.querySelectorAll !== 'function') return;
    const targetVal = String(snap.val === undefined || snap.val === null ? '' : snap.val);
    const radios = Array.from(group.querySelectorAll('[role="radio"]'));
    for (const radio of radios) {
      const val = radio && radio.dataset && radio.dataset.val !== undefined ? String(radio.dataset.val) : '';
      const isMatch = val === targetVal;
      if (radio && radio.classList && typeof radio.classList.toggle === 'function') radio.classList.toggle('active', isMatch);
      if (radio && typeof radio.setAttribute === 'function') radio.setAttribute('aria-checked', isMatch ? 'true' : 'false');
    }
    const customInput = el(customInputId);
    if (customInput) {
      if (typeof snap.custom === 'string') customInput.value = snap.custom;
      if (targetVal === 'custom') {
        customInput.hidden = false;
        if (typeof customInput.removeAttribute === 'function') customInput.removeAttribute('hidden');
      } else {
        customInput.hidden = true;
        if (typeof customInput.setAttribute === 'function') customInput.setAttribute('hidden', '');
      }
    }
  }

  function buildProjectRoundsBadgeHTML(planVal, implVal) {
    const parts = [];
    if (planVal !== null && planVal !== undefined) {
      const short = typeof AceLab.formatSwarmReviewRoundsShort === 'function'
        ? AceLab.formatSwarmReviewRoundsShort(planVal)
        : String(planVal);
      parts.push(tr('projects.rounds.plan_badge', 'Plan: {val}', { val: short }));
    }
    if (implVal !== null && implVal !== undefined) {
      const short = typeof AceLab.formatSwarmReviewRoundsShort === 'function'
        ? AceLab.formatSwarmReviewRoundsShort(implVal)
        : String(implVal);
      parts.push(tr('projects.rounds.impl_badge', 'Impl: {val}', { val: short }));
    }
    if (parts.length === 0) return '';
    const aria = tr('projects.rounds.badge_aria', 'Project Swarm review round overrides');
    return `<span class="proj-rounds-pill tabular" aria-label="${esc(aria)}">${esc(parts.join(' · '))}</span>`;
  }

  if (state.editingProjectLinksId === undefined) {
    state.editingProjectLinksId = null;
  }
  if (state.editingProjectId === undefined) {
    state.editingProjectId = null;
  }
  if (state.editingProjectConfig === undefined) {
    state.editingProjectConfig = null;
  }

  function getCheckedModalValues(name) {
    const scope = el('modal-box') || document;
    const sel = `input[name="${name}"]:checked`;
    let checkedNodes = scope && typeof scope.querySelectorAll === 'function'
      ? Array.from(scope.querySelectorAll(sel))
      : [];
    if (checkedNodes.length === 0 && scope !== document && typeof document.querySelectorAll === 'function') {
      checkedNodes = Array.from(document.querySelectorAll(sel));
    }
    return checkedNodes
      .map((cb) => String((cb && cb.value) || '').trim())
      .filter(Boolean);
  }

  function captureProjectsModalDraft() {
    const nameEl = el('proj-add-name');
    const pathEl = el('proj-add-path');
    const idEl = el('proj-add-id');
    const monoEl = el('proj-add-mono');
    const accentEl = el('proj-add-accent');
    const catEl = el('proj-add-category');
    const errEl = el('proj-add-error');
    /** @type {HTMLInputElement | null} */
    const activeEl = /** @type {any} */ (document.activeElement);
    const activeId = activeEl && activeEl.id ? String(activeEl.id) : '';
    const selStart = activeEl && typeof activeEl.selectionStart === 'number' ? activeEl.selectionStart : null;
    const selEnd = activeEl && typeof activeEl.selectionEnd === 'number' ? activeEl.selectionEnd : null;
    const modalBox = el('modal-box');
    const editPanel = modalBox && typeof modalBox.querySelector === 'function'
      ? modalBox.querySelector('[data-edit-links-for]')
      : null;
    const editLinksProjectId = editPanel && editPanel.dataset ? String(editPanel.dataset.editLinksFor || '') : '';
    const editProjectPanel = modalBox && typeof modalBox.querySelector === 'function'
      ? modalBox.querySelector('[data-edit-project-for]')
      : null;
    const editPanelProjectId = editProjectPanel && editProjectPanel.dataset
      ? String(editProjectPanel.dataset.editProjectFor || '')
      : '';
    const editStateID = state.editingProjectId ? String(state.editingProjectId) : '';
    const modalHTML = modalBox && typeof modalBox.innerHTML === 'string' ? modalBox.innerHTML : '';
    const hasEditorInDOM = Boolean(editStateID) && (
      editPanelProjectId === editStateID ||
      modalHTML.includes(`data-edit-project-for="${editStateID}"`)
    );
    const editProjectId = hasEditorInDOM ? editStateID : '';
    let editProject = null;
    if (editProjectId) {
      const editNameEl = el('proj-edit-name');
      const editPathEl = el('proj-edit-path');
      const editMonoEl = el('proj-edit-mono');
      const editAccentEl = el('proj-edit-accent');
      const editCatEl = el('proj-edit-category');
      const editTagsEl = el('proj-edit-tags');
      const editPinnedEl = el('proj-edit-pinned');
      const editErrEl = el('proj-edit-error');
      const editConfigTomlEl = el('proj-edit-config-toml');
      const editConfigErrEl = el('proj-edit-config-error');
      editProject = {
        projectId: editProjectId,
        name: editNameEl ? String(editNameEl.value || '') : '',
        path: editPathEl ? String(editPathEl.value || '') : '',
        mono: editMonoEl ? String(editMonoEl.value || '') : '',
        accent: editAccentEl ? String(editAccentEl.value || '') : '',
        category: editCatEl ? String(editCatEl.value || '') : '',
        tags: editTagsEl ? String(editTagsEl.value || '') : '',
        pinned: editPinnedEl ? String(editPinnedEl.value || '') : '',
        error: editErrEl ? String(editErrEl.textContent || '') : '',
        links: getCheckedModalValues('proj-edit-link'),
        planRounds: readRoundsControlSnapshot('proj-edit-plan-rounds', 'proj-edit-plan-rounds-custom'),
        implRounds: readRoundsControlSnapshot('proj-edit-impl-rounds', 'proj-edit-impl-rounds-custom'),
        configToml: editConfigTomlEl ? String(editConfigTomlEl.value || '') : null,
        configError: editConfigErrEl ? String(editConfigErrEl.textContent || '') : ''
      };
    }
    return {
      name: nameEl ? String(nameEl.value || '') : '',
      path: pathEl ? String(pathEl.value || '') : '',
      id: idEl ? String(idEl.value || '') : '',
      mono: monoEl ? String(monoEl.value || '') : '',
      accent: accentEl ? String(accentEl.value || '') : '',
      category: catEl ? String(catEl.value || '') : '',
      error: errEl ? String(errEl.textContent || '') : '',
      defaultLinks: getCheckedModalValues('proj-add-default-link'),
      editLinksProjectId,
      editLinks: editLinksProjectId ? getCheckedModalValues('proj-edit-link') : null,
      editProjectId,
      editProject,
      activeId,
      selStart,
      selEnd
    };
  }

  function restoreProjectsModalDraft(box, draft) {
    if (!draft || typeof draft !== 'object') return;
    const nameEl = el('proj-add-name');
    const pathEl = el('proj-add-path');
    const idEl = el('proj-add-id');
    const monoEl = el('proj-add-mono');
    const accentEl = el('proj-add-accent');
    const catEl = el('proj-add-category');
    const errEl = el('proj-add-error');
    if (nameEl) nameEl.value = draft.name;
    if (pathEl) pathEl.value = draft.path;
    if (idEl) idEl.value = draft.id;
    if (monoEl) monoEl.value = draft.mono;
    if (accentEl && draft.accent) accentEl.value = draft.accent;
    if (catEl && draft.category) catEl.value = draft.category;
    if (draft.accent) syncModalSegGroup('proj-add-accent', draft.accent);
    if (draft.category) syncModalSegGroup('proj-add-category', draft.category);
    if (errEl) errEl.textContent = draft.error;

    const linkSet = new Set(Array.isArray(draft.defaultLinks) ? draft.defaultLinks : []);
    const scope = box || el('modal-box') || document;
    let cbs = scope && typeof scope.querySelectorAll === 'function'
      ? Array.from(scope.querySelectorAll('input[name="proj-add-default-link"]'))
      : [];
    if (cbs.length === 0 && scope !== document && typeof document.querySelectorAll === 'function') {
      cbs = Array.from(document.querySelectorAll('input[name="proj-add-default-link"]'));
    }
    for (const cb of cbs) {
      if (cb) cb.checked = linkSet.has(String(cb.value || '').trim());
    }

    const editDraft = (
      draft.editProject &&
      typeof draft.editProject === 'object' &&
      draft.editProjectId &&
      state.editingProjectId &&
      String(draft.editProjectId) === String(state.editingProjectId)
    ) ? draft.editProject : null;
    if (editDraft) {
      const editNameEl = el('proj-edit-name');
      const editPathEl = el('proj-edit-path');
      const editMonoEl = el('proj-edit-mono');
      const editAccentEl = el('proj-edit-accent');
      const editCatEl = el('proj-edit-category');
      const editTagsEl = el('proj-edit-tags');
      const editPinnedEl = el('proj-edit-pinned');
      const editErrEl = el('proj-edit-error');
      if (editNameEl && typeof editDraft.name === 'string') editNameEl.value = editDraft.name;
      if (editPathEl && typeof editDraft.path === 'string') editPathEl.value = editDraft.path;
      if (editMonoEl && typeof editDraft.mono === 'string') editMonoEl.value = editDraft.mono;
      if (editTagsEl && typeof editDraft.tags === 'string') editTagsEl.value = editDraft.tags;
      if (editPinnedEl && typeof editDraft.pinned === 'string') editPinnedEl.value = editDraft.pinned;
      if (editAccentEl && editDraft.accent) editAccentEl.value = editDraft.accent;
      if (editCatEl && editDraft.category) editCatEl.value = editDraft.category;
      if (editDraft.accent) syncModalSegGroup('proj-edit-accent', editDraft.accent);
      if (editDraft.category) syncModalSegGroup('proj-edit-category', editDraft.category);
      if (editErrEl && typeof editDraft.error === 'string') editErrEl.textContent = editDraft.error;

      const editLinkSet = new Set(Array.isArray(editDraft.links) ? editDraft.links : []);
      let editCbs = scope && typeof scope.querySelectorAll === 'function'
        ? Array.from(scope.querySelectorAll('input[name="proj-edit-link"]'))
        : [];
      if (editCbs.length === 0 && scope !== document && typeof document.querySelectorAll === 'function') {
        editCbs = Array.from(document.querySelectorAll('input[name="proj-edit-link"]'));
      }
      for (const cb of editCbs) {
        if (cb) cb.checked = editLinkSet.has(String(cb.value || '').trim());
      }

      restoreRoundsControlSnapshot('proj-edit-plan-rounds', 'proj-edit-plan-rounds-custom', editDraft.planRounds);
      restoreRoundsControlSnapshot('proj-edit-impl-rounds', 'proj-edit-impl-rounds-custom', editDraft.implRounds);

      if (typeof editDraft.configToml === 'string') {
        const editConfigTomlEl = el('proj-edit-config-toml');
        if (editConfigTomlEl) editConfigTomlEl.value = editDraft.configToml;
      }
      if (typeof editDraft.configError === 'string') {
        const editConfigErrEl = el('proj-edit-config-error');
        if (editConfigErrEl) editConfigErrEl.textContent = editDraft.configError;
      }
    }
  }

  async function refreshProjectsModalPreserveDraft(opts) {
    if (state.modalKind !== 'projects') return;
    const draft = captureProjectsModalDraft();
    if (opts && opts.dropEditDraft) {
      draft.editProjectId = '';
      draft.editProject = null;
    }
    await AceLab.openModal('projects', { preserveDraft: draft });
  }

  const VALID_FLOW_NODE_KINDS = new Set(['agent', 'exec', 'select']);
  const FLOW_PRESETS = [
    { id: 'single', labelKey: 'flow.preset_single', label: 'Single Agent' },
    { id: 'parallel', labelKey: 'flow.preset_parallel', label: 'Parallel Tasks (×2)' },
    { id: 'impl-verify', labelKey: 'flow.preset_impl_verify', label: 'Implement + Verify' },
    { id: 'exec', labelKey: 'flow.preset_exec_only', label: 'Exec Only' }
  ];
  const FLOW_KIND_OPTIONS = [
    { value: 'agent', label: 'kind: agent', meta: 'ACP' },
    { value: 'exec', label: 'kind: exec (0-ACP)', meta: 'shell' },
    { value: 'select', label: 'kind: select', meta: '≥2 deps' }
  ];
  const FLOW_LOCK_OPTIONS = [
    { value: 'light', label: 'lock: light', meta: 'concurrent' },
    { value: 'heavy', label: 'lock: heavy', meta: 'exclusive' }
  ];
  const FLOW_BACKEND_OPTIONS = [
    { value: 'default', label: 'backend: default', meta: 'auto' },
    { value: 'local', label: 'backend: local', meta: 'this host' },
    { value: 'offload', label: 'backend: offload', meta: 'remote' }
  ];

  let flowBuilder = null;
  let flowBuilderActivePreset = 'single';
  let flowBuilderLastAutoJSON = '';
  let flowBuilderHasSubmitted = false;
  let flowBuilderDetailsOpen = false;
  let flowBuilderEventsWired = false;
  let flowBuilderSyncedDOM = new Map();
  let flowBuilderLastValidIds = new WeakMap();

  function nextUniqueNodeId(prefix, avoidSet) {
    const taken = avoidSet || new Set();
    for (let attempt = 0; attempt < 8; attempt++) {
      let cand = '';
      if (typeof AceLab.generateUniqueNodeId === 'function') {
        cand = AceLab.generateUniqueNodeId(prefix);
      } else {
        const slug = String(prefix || 'node').toLowerCase().replace(/[^a-z0-9-]+/g, '-').replace(/^-+|-+$/g, '') || 'node';
        cand = `${slug}-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 6)}`;
      }
      if (!taken.has(cand)) {
        taken.add(cand);
        return cand;
      }
    }
    const fallback = `${String(prefix || 'node').replace(/[^a-z0-9-]+/gi, '-').toLowerCase() || 'node'}-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`;
    taken.add(fallback);
    return fallback;
  }

  function findFlowRunById(runId) {
    const rid = String(runId || '').trim();
    if (!rid) return null;
    if (state.flowsByID && state.flowsByID[rid]) return state.flowsByID[rid];
    if (state.currentFlow && state.currentFlow.id === rid) return state.currentFlow;
    if (Array.isArray(state.allFlows)) {
      const hit = state.allFlows.find((f) => f && f.id === rid);
      if (hit) return hit;
    }
    if (Array.isArray(state.activeFlows)) {
      const hit = state.activeFlows.find((f) => f && f.id === rid);
      if (hit) return hit;
    }
    return null;
  }

  function isFlowRunCancelled(run) {
    if (!run) return false;
    const st = String(run.status || '').toLowerCase();
    return st === 'cancelled' || st === 'canceled';
  }

  function getFlowBuilderExistingGraph() {
    if (!flowBuilder || flowBuilder.mode !== 'add-nodes' || !flowBuilder.runId) {
      return { run: null, existingNodes: [], existingEdges: [] };
    }
    const run = findFlowRunById(flowBuilder.runId);
    const existingNodes = run && Array.isArray(run.nodes) ? run.nodes : [];
    const existingEdges = run && Array.isArray(run.edges) ? run.edges : [];
    return { run, existingNodes, existingEdges };
  }

  function collectTakenNodeIds() {
    const taken = new Set();
    const { existingNodes } = getFlowBuilderExistingGraph();
    for (const en of existingNodes) {
      if (en && en.id) taken.add(String(en.id).trim());
    }
    if (flowBuilder && Array.isArray(flowBuilder.nodes)) {
      for (const n of flowBuilder.nodes) {
        if (n && n.id) taken.add(String(n.id).trim());
      }
    }
    return taken;
  }

  function createFlowBuilderNode(opts, takenSet) {
    const o = opts && typeof opts === 'object' ? opts : {};
    const kind = VALID_FLOW_NODE_KINDS.has(o.kind) ? o.kind : 'agent';
    const prefix = o.prefix || (kind === 'exec' ? 'exec' : (kind === 'select' ? 'select' : 'task'));
    const id = o.id ? String(o.id).trim() : nextUniqueNodeId(prefix, takenSet);
    const deps = Array.isArray(o.depends_on)
      ? Array.from(new Set(o.depends_on.map((d) => String(d || '').trim()).filter(Boolean)))
      : [];
    const node = {
      id,
      title: o.title !== undefined ? String(o.title) : (kind === 'exec' ? 'Run Command' : (kind === 'select' ? 'Select Best' : 'Agent Task')),
      kind,
      project_id: o.project_id !== undefined && o.project_id !== null ? String(o.project_id).trim() : '',
      prompt_spec: o.prompt_spec !== undefined && o.prompt_spec !== null ? String(o.prompt_spec) : '',
      lock_class: o.lock_class === 'heavy' ? 'heavy' : 'light',
      backend: (o.backend === 'local' || o.backend === 'offload') ? o.backend : 'default',
      depends_on: deps
    };
    if (id) {
      flowBuilderLastValidIds.set(node, id);
    }
    return node;
  }

  function buildPresetNodes(preset, projectId, initialPrompt) {
    const taken = new Set();
    const pid = String(projectId || '').trim();
    const seedPrompt = String(initialPrompt || '');
    if (preset === 'parallel') {
      return [
        createFlowBuilderNode({ prefix: 'task-a', title: tr('flow.preset_node_task_a', 'Task A'), kind: 'agent', project_id: pid, prompt_spec: '' }, taken),
        createFlowBuilderNode({ prefix: 'task-b', title: tr('flow.preset_node_task_b', 'Task B'), kind: 'agent', project_id: pid, prompt_spec: '' }, taken)
      ];
    }
    if (preset === 'impl-verify') {
      const impl = createFlowBuilderNode({ prefix: 'impl', title: tr('flow.preset_node_impl', 'Implement'), kind: 'agent', project_id: pid, prompt_spec: seedPrompt }, taken);
      const verify = createFlowBuilderNode({
        prefix: 'verify',
        title: tr('flow.preset_node_verify', 'Verify'),
        kind: 'exec',
        project_id: pid,
        prompt_spec: '',
        lock_class: 'light',
        backend: 'default',
        depends_on: [impl.id]
      }, taken);
      return [impl, verify];
    }
    if (preset === 'exec') {
      return [
        createFlowBuilderNode({
          prefix: 'exec',
          title: tr('flow.preset_node_exec', 'Run Command'),
          kind: 'exec',
          project_id: pid,
          prompt_spec: '',
          lock_class: 'light',
          backend: 'default'
        }, taken)
      ];
    }
    return [
      createFlowBuilderNode({ prefix: 'task', title: tr('flow.preset_node_agent', 'Agent Task'), kind: 'agent', project_id: pid, prompt_spec: seedPrompt }, taken)
    ];
  }

  function isSafeFlowNodeId(raw) {
    if (raw === null || raw === undefined) return false;
    const s = String(raw);
    if (!s || s.trim() !== s) return false;
    if (s === '.' || s === '..' || s.includes('..')) return false;
    if (/[/\\\s]/.test(s)) return false;
    for (let i = 0; i < s.length; i++) {
      const code = s.charCodeAt(i);
      if (code < 0x20 || code === 0x7f) return false;
    }
    return true;
  }

  function validateFlowBuilderDAGInternal(nodes, existingNodes, existingEdges, extraEdges) {
    const errors = [];
    const structuralErrors = [];
    const pushErr = (msg, isStructural) => {
      errors.push(msg);
      if (isStructural) structuralErrors.push(msg);
    };

    const batch = Array.isArray(nodes) ? nodes : [];
    const existing = Array.isArray(existingNodes) ? existingNodes : [];
    const extEdges = Array.isArray(existingEdges) ? existingEdges : [];
    const addlEdges = Array.isArray(extraEdges) ? extraEdges : [];

    if (batch.length === 0) {
      pushErr('At least one node is required.', true);
      return { ok: false, valid: false, errors, structuralErrors, waves: {}, order: [], totalWaves: 0 };
    }

    const existingIdSet = new Set();
    const allIdSet = new Set();
    for (const en of existing) {
      const eid = en && en.id !== undefined && en.id !== null ? String(en.id).trim() : '';
      if (eid) {
        existingIdSet.add(eid);
        allIdSet.add(eid);
      }
    }

    const batchIdSet = new Set();
    const normalizedBatch = [];

    for (let i = 0; i < batch.length; i++) {
      const n = batch[i] || {};
      const rawId = n.id !== undefined && n.id !== null ? String(n.id) : '';
      const id = rawId.trim();
      const label = id || `Node #${i + 1}`;
      let idValid = true;

      if (!id) {
        pushErr(`Node #${i + 1} requires a non-empty ID.`, true);
        idValid = false;
      } else if (!isSafeFlowNodeId(rawId)) {
        pushErr(`Node ID "${id}" contains invalid characters or whitespace.`, true);
        idValid = false;
      } else if (existingIdSet.has(id)) {
        pushErr(`Node ID "${id}" already exists in this flow run.`, true);
        idValid = false;
      } else if (batchIdSet.has(id)) {
        pushErr(`Duplicate node ID "${id}".`, true);
        idValid = false;
      } else {
        batchIdSet.add(id);
        allIdSet.add(id);
      }

      const kind = n.kind === undefined || n.kind === null || String(n.kind).trim() === ''
        ? 'agent'
        : String(n.kind).trim();
      if (!VALID_FLOW_NODE_KINDS.has(kind)) {
        pushErr(`Invalid node kind "${kind}" on node "${label}".`, true);
      }

      const title = n.title !== undefined && n.title !== null ? String(n.title).trim() : '';
      if (!title) {
        pushErr(`Node "${label}" requires a title.`, false);
      }

      const promptSpec = n.prompt_spec !== undefined && n.prompt_spec !== null ? String(n.prompt_spec).trim() : '';
      const hasExecArgv = kind === 'exec' && Array.isArray(n.argv) && n.argv.length > 0 &&
        n.argv.some((arg) => arg !== null && arg !== undefined && String(arg).trim() !== '');
      const promptOptional = kind === 'select' && Boolean(title);
      if (!promptSpec && !hasExecArgv && !promptOptional) {
        pushErr(`Node "${label}" requires a ${kind === 'exec' ? 'command' : 'prompt'}.`, false);
      }

      const depsRaw = Array.isArray(n.depends_on) ? n.depends_on : [];
      const deps = [];
      const seenDep = new Set();
      for (const d of depsRaw) {
        const depId = d !== undefined && d !== null ? String(d).trim() : '';
        if (!depId || seenDep.has(depId)) continue;
        seenDep.add(depId);
        deps.push(depId);
      }

      normalizedBatch.push({ id, idValid, label, kind, deps });
    }

    const adj = new Map();
    const inDeg = new Map();
    const incomingByNode = new Map();
    for (const id of allIdSet) {
      adj.set(id, []);
      inDeg.set(id, 0);
      incomingByNode.set(id, new Set());
    }

    const edgeSeen = new Set();
    const selfLoopIds = new Set();

    const recordSelfLoop = (nodeId) => {
      if (!selfLoopIds.has(nodeId)) {
        selfLoopIds.add(nodeId);
        pushErr(`Cycle detected: node "${nodeId}" cannot depend on itself.`, true);
      }
    };

    const addEdge = (from, to, sourceIsBatch) => {
      if (!from || !to) return;
      if (from === to) {
        recordSelfLoop(from);
        return;
      }
      if (!allIdSet.has(from) || !allIdSet.has(to)) {
        if (sourceIsBatch) {
          pushErr(`Edge "${from}" -> "${to}" references an unknown node.`, true);
        }
        return;
      }
      const key = `${from}\0${to}`;
      if (edgeSeen.has(key)) return;
      edgeSeen.add(key);
      adj.get(from).push(to);
      inDeg.set(to, (inDeg.get(to) || 0) + 1);
      incomingByNode.get(to).add(from);
    };

    for (const en of existing) {
      const eid = en && en.id !== undefined && en.id !== null ? String(en.id).trim() : '';
      if (!eid || !Array.isArray(en.depends_on)) continue;
      for (const d of en.depends_on) {
        const depId = d !== undefined && d !== null ? String(d).trim() : '';
        if (depId) addEdge(depId, eid, false);
      }
    }
    for (const e of extEdges) {
      if (!e || typeof e !== 'object') continue;
      const from = String(e.from || e.from_node_id || '').trim();
      const to = String(e.to || e.to_node_id || '').trim();
      addEdge(from, to, false);
    }

    for (const nb of normalizedBatch) {
      for (const depId of nb.deps) {
        if (nb.idValid && depId === nb.id) {
          recordSelfLoop(nb.id);
          continue;
        }
        if (!allIdSet.has(depId)) {
          pushErr(`Node "${nb.label}" depends on unknown node "${depId}".`, true);
          continue;
        }
        if (nb.idValid) {
          addEdge(depId, nb.id, true);
        }
      }
    }

    for (const e of addlEdges) {
      if (!e || typeof e !== 'object') continue;
      const from = String(e.from || e.from_node_id || '').trim();
      const to = String(e.to || e.to_node_id || '').trim();
      addEdge(from, to, true);
    }

    for (const nb of normalizedBatch) {
      if (nb.kind !== 'select') continue;
      const incomingCount = nb.idValid && incomingByNode.has(nb.id)
        ? incomingByNode.get(nb.id).size
        : nb.deps.length;
      if (incomingCount < 2) {
        pushErr(`Select node "${nb.label}" requires at least 2 upstream dependencies (got ${incomingCount}).`, true);
      }
    }

    const queue = [];
    const waves = {};
    for (const id of allIdSet) {
      adj.get(id).sort();
      if ((inDeg.get(id) || 0) === 0) {
        queue.push(id);
        waves[id] = 1;
      }
    }
    queue.sort();

    const order = [];
    let totalWaves = 0;
    while (queue.length > 0) {
      const u = queue.shift();
      order.push(u);
      if (waves[u] > totalWaves) totalWaves = waves[u];
      const nexts = adj.get(u) || [];
      for (let i = 0; i < nexts.length; i++) {
        const v = nexts[i];
        const nextWave = (waves[u] || 1) + 1;
        if (nextWave > (waves[v] || 0)) {
          waves[v] = nextWave;
        }
        const rem = (inDeg.get(v) || 0) - 1;
        inDeg.set(v, rem);
        if (rem === 0) {
          queue.push(v);
          queue.sort();
        }
      }
    }

    if (order.length !== allIdSet.size) {
      const unresolved = Array.from(allIdSet).filter((id) => (inDeg.get(id) || 0) > 0).sort();
      pushErr(`Cycle detected in DAG dependencies (${unresolved.join(', ')}).`, true);
    }

    const ok = errors.length === 0;
    return {
      ok,
      valid: ok,
      errors,
      structuralErrors,
      waves,
      order,
      totalWaves
    };
  }

  function validateFlowBuilderDAG(nodes, existingNodes, existingEdges) {
    const res = validateFlowBuilderDAGInternal(nodes, existingNodes, existingEdges, null);
    return {
      ok: res.ok,
      valid: res.valid,
      errors: res.errors,
      waves: res.waves,
      order: res.order,
      totalWaves: res.totalWaves
    };
  }

  function serializeBuilderNode(n, fallbackProjectId) {
    const kind = VALID_FLOW_NODE_KINDS.has(n.kind) ? n.kind : 'agent';
    const pid = n.project_id !== undefined && n.project_id !== null
      ? String(n.project_id).trim()
      : String(fallbackProjectId || '').trim();
    const out = {
      id: String(n.id || '').trim(),
      kind,
      project_id: pid,
      title: String(n.title || '').trim(),
      prompt_spec: String(n.prompt_spec || '').trim()
    };
    if (kind === 'exec') {
      out.lock_class = n.lock_class === 'heavy' ? 'heavy' : 'light';
      out.backend = (n.backend === 'local' || n.backend === 'offload') ? n.backend : 'default';
    }
    const deps = Array.isArray(n.depends_on)
      ? Array.from(new Set(n.depends_on.map((d) => String(d || '').trim()).filter(Boolean)))
      : [];
    if (deps.length > 0) {
      out.depends_on = deps;
    }
    return out;
  }

  function buildFlowBuilderPayload(fb) {
    if (!fb) return { nodes: [] };
    if (fb.mode === 'add-nodes') {
      return {
        nodes: fb.nodes.map((n) => serializeBuilderNode(n, ''))
      };
    }
    const allowChatLink = fb.mode === 'create' && fb.sourceView === 'chat';
    const sess = allowChatLink ? activeSessionObj() : null;
    const primaryPid = String(fb.primaryProjectId || '').trim();
    return {
      title: String(fb.title || '').trim(),
      primary_project_id: primaryPid || null,
      origin_session_id: (allowChatLink && sess && sess.id) ? sess.id : null,
      nodes: fb.nodes.map((n) => serializeBuilderNode(n, primaryPid)),
      start: true
    };
  }

  function syncVisualToJSON(opts) {
    if (!flowBuilder) return '';
    const force = Boolean(opts && opts.force);
    const serialized = JSON.stringify(buildFlowBuilderPayload(flowBuilder), null, 2);
    flowBuilderLastAutoJSON = serialized;
    if (!flowBuilder.jsonOverride || force) {
      flowBuilder.rawJSON = serialized;
      const jsonEl = el('flow-create-json');
      if (jsonEl) jsonEl.value = serialized;
      flowBuilderSyncedDOM.set('flow-create-json', serialized);
    }
    return serialized;
  }

  function renderJSONOverrideBarHTML(isOverride) {
    if (!isOverride) return '';
    return `<div class="btn-row flow-json-override-bar">
      <span class="flow-json-override-badge">JSON Override Active</span>
      <button type="button" class="btn ghost sm" id="flow-builder-reset-json-btn" data-action="flow-builder-reset-json">${ico('rewind', 16)}<span>Reset to Visual</span></button>
    </div>`;
  }

  function computeFlowBuilderErrorText() {
    if (!flowBuilder) return '';
    const { run, existingNodes, existingEdges } = getFlowBuilderExistingGraph();
    if (flowBuilder.mode === 'add-nodes' && isFlowRunCancelled(run)) {
      return tr('modal.flow_cancelled', 'Cannot add nodes to a cancelled flow run', 'キャンセル済みのフロー実行にはノードを追加できません');
    }
    if (flowBuilder.jsonOverride) {
      const raw = String(flowBuilder.rawJSON || '').trim();
      if (!raw) return tr('modal.advanced_json_empty', 'Advanced JSON payload cannot be empty.', '詳細 JSON ペイロードが空です。');
      let parsed = null;
      try {
        parsed = JSON.parse(raw);
      } catch (err) {
        return `Invalid JSON: ${err.message}`;
      }
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
        return 'Advanced JSON payload must be a JSON object.';
      }
      const check = validateFlowBuilderDAGInternal(parsed.nodes, existingNodes, existingEdges, parsed.edges);
      if (flowBuilderHasSubmitted) {
        if (flowBuilder.mode !== 'add-nodes' && !String(parsed.title || '').trim()) {
          return 'Flow title is required.';
        }
        return check.errors.length > 0 ? check.errors[0] : '';
      }
      if (check.structuralErrors.length > 0) return check.structuralErrors[0];
      return '';
    }
    const check = validateFlowBuilderDAGInternal(flowBuilder.nodes, existingNodes, existingEdges, null);
    if (flowBuilderHasSubmitted) {
      if (flowBuilder.mode === 'create' && !String(flowBuilder.title || '').trim()) {
        return 'Flow title is required.';
      }
      return check.errors.length > 0 ? check.errors[0] : '';
    }
    return check.structuralErrors.length > 0 ? check.structuralErrors[0] : '';
  }

  function updateFlowBuilderValidationUI() {
    const errNode = el('flow-create-error');
    if (errNode) {
      errNode.textContent = computeFlowBuilderErrorText();
    }
  }

  function syncFlowBuilderModelToDOM() {
    if (!flowBuilder) return;
    flowBuilderSyncedDOM = new Map();
    const setSynced = (id, val) => {
      const s = String(val === undefined || val === null ? '' : val);
      const node = el(id);
      if (node) node.value = s;
      flowBuilderSyncedDOM.set(id, s);
    };
    const setSyncedPicker = (id, val) => {
      const s = String(val === undefined || val === null ? '' : val);
      const node = el(id);
      if (node) {
        node.value = s;
        if (node.dataset) node.dataset.value = s;
        if (typeof node.setAttribute === 'function') node.setAttribute('data-value', s);
      }
      flowBuilderSyncedDOM.set(id, s);
    };
    if (flowBuilder.mode === 'create') {
      setSynced('flow-create-title', flowBuilder.title || '');
      setSyncedPicker('flow-create-project', flowBuilder.primaryProjectId || '');
    }
    for (let i = 0; i < flowBuilder.nodes.length; i++) {
      const n = flowBuilder.nodes[i];
      setSynced(`flow-builder-title-${i}`, n.title || '');
      setSynced(`flow-builder-id-${i}`, n.id || '');
      setSyncedPicker(`flow-builder-kind-${i}`, n.kind || 'agent');
      setSyncedPicker(`flow-builder-project-${i}`, n.project_id || '');
      setSynced(i === 0 ? 'flow-create-prompt' : `flow-builder-prompt-${i}`, n.prompt_spec || '');
      if (n.kind === 'exec') {
        setSyncedPicker(`flow-builder-lock-${i}`, n.lock_class || 'light');
        setSyncedPicker(`flow-builder-backend-${i}`, n.backend || 'default');
      }
    }
    setSynced('flow-create-json', flowBuilder.rawJSON || '');
    updateFlowBuilderValidationUI();
  }

  function readChangedDOMValue(id) {
    const node = el(id);
    if (!node) return { changed: false, value: '' };
    const cur = String(node.value === undefined || node.value === null ? '' : node.value);
    if (!flowBuilderSyncedDOM.has(id)) {
      return { changed: cur !== '', value: cur };
    }
    return { changed: cur !== flowBuilderSyncedDOM.get(id), value: cur };
  }

  function syncFlowBuilderDOMToModel(opts) {
    if (!flowBuilder) return;
    const prevPrimary = flowBuilder.primaryProjectId || '';
    let nextPrimary = prevPrimary;
    if (flowBuilder.mode === 'create') {
      const tVal = readChangedDOMValue('flow-create-title');
      if (tVal.changed) {
        flowBuilder.title = tVal.value;
        flowBuilderSyncedDOM.set('flow-create-title', tVal.value);
      }
      const pVal = readChangedDOMValue('flow-create-project');
      if (pVal.changed) {
        nextPrimary = pVal.value.trim();
        flowBuilderSyncedDOM.set('flow-create-project', pVal.value);
      }
    }

    const oldIds = flowBuilder.nodes.map((n) => n.id);
    const idCountBefore = new Map();
    for (const oid of oldIds) {
      idCountBefore.set(oid, (idCountBefore.get(oid) || 0) + 1);
    }
    const renames = [];

    for (let i = 0; i < flowBuilder.nodes.length; i++) {
      const n = flowBuilder.nodes[i];
      const tRes = readChangedDOMValue(`flow-builder-title-${i}`);
      if (tRes.changed) {
        n.title = tRes.value;
        flowBuilderSyncedDOM.set(`flow-builder-title-${i}`, tRes.value);
      }
      const idRes = readChangedDOMValue(`flow-builder-id-${i}`);
      if (idRes.changed) {
        const newId = idRes.value.trim();
        flowBuilderSyncedDOM.set(`flow-builder-id-${i}`, idRes.value);
        if (newId !== n.id) {
          renames.push({ idx: i, oldId: n.id, newId });
          n.id = newId;
        }
      }
      const kRes = readChangedDOMValue(`flow-builder-kind-${i}`);
      if (kRes.changed && VALID_FLOW_NODE_KINDS.has(kRes.value.trim())) {
        n.kind = kRes.value.trim();
        if (i === 0 && n.kind !== 'agent') {
          flowBuilder.consumedChatPrompt = false;
        }
        flowBuilderSyncedDOM.set(`flow-builder-kind-${i}`, kRes.value);
      }
      const projRes = readChangedDOMValue(`flow-builder-project-${i}`);
      if (projRes.changed) {
        n.project_id = projRes.value.trim();
        flowBuilderSyncedDOM.set(`flow-builder-project-${i}`, projRes.value);
      }
      const prKey = i === 0 ? 'flow-create-prompt' : `flow-builder-prompt-${i}`;
      const prRes = readChangedDOMValue(prKey);
      if (prRes.changed) {
        n.prompt_spec = prRes.value;
        flowBuilderSyncedDOM.set(prKey, prRes.value);
      }
      if (n.kind === 'exec') {
        const lRes = readChangedDOMValue(`flow-builder-lock-${i}`);
        if (lRes.changed && (lRes.value === 'light' || lRes.value === 'heavy')) {
          n.lock_class = lRes.value;
          flowBuilderSyncedDOM.set(`flow-builder-lock-${i}`, lRes.value);
        }
        const bRes = readChangedDOMValue(`flow-builder-backend-${i}`);
        if (bRes.changed && (bRes.value === 'default' || bRes.value === 'local' || bRes.value === 'offload')) {
          n.backend = bRes.value;
          flowBuilderSyncedDOM.set(`flow-builder-backend-${i}`, bRes.value);
        }
      }
    }

    if (flowBuilder.mode === 'create' && nextPrimary !== prevPrimary) {
      flowBuilder.primaryProjectId = nextPrimary;
      for (const n of flowBuilder.nodes) {
        if (n.project_id === prevPrimary) {
          n.project_id = nextPrimary;
        }
      }
    }

    for (const r of renames) {
      if (!r.oldId || !r.newId || r.oldId === r.newId) continue;
      if ((idCountBefore.get(r.oldId) || 0) !== 1) continue;
      const collision = flowBuilder.nodes.some((other, j) => j !== r.idx && other.id === r.newId);
      if (collision) continue;
      for (let j = 0; j < flowBuilder.nodes.length; j++) {
        if (j === r.idx) continue;
        const deps = flowBuilder.nodes[j].depends_on;
        if (!Array.isArray(deps) || !deps.includes(r.oldId)) continue;
        flowBuilder.nodes[j].depends_on = Array.from(new Set(deps.map((d) => (d === r.oldId ? r.newId : d))));
      }
    }

    if (!(opts && opts.skipJSONCheck)) {
      const jsonEl = el('flow-create-json');
      if (jsonEl && flowBuilder.jsonOverride) {
        flowBuilder.rawJSON = String(jsonEl.value || '');
      }
    }
  }

  function resetFlowPickerPopoverZIndex() {
    const popHost = el('popover-host');
    if (popHost && popHost.style) {
      popHost.style.zIndex = '';
    }
  }

  function closeFlowPickerPopover(restoreFocus) {
    if (typeof AceLab.closePopover === 'function') {
      AceLab.closePopover(Boolean(restoreFocus));
    }
    resetFlowPickerPopoverZIndex();
  }

  function formatProjectPickerLeftHTML(projectId) {
    const pid = String(projectId || '').trim();
    if (!pid) {
      return `${monogramHTML('GN', 'neutral')}<span>None (scratch / multi-repo)</span>`;
    }
    const proj = typeof projectByID === 'function' ? projectByID(pid) : null;
    if (proj) {
      return `${monogramHTML(proj.monogram, proj.accent_token)}<span>${esc(proj.display_name)}</span>`;
    }
    return `<span>${esc(pid)}</span>`;
  }

  function formatFlowPickerButtonInnerHTML(pickerKind, value) {
    const val = String(value === undefined || value === null ? '' : value).trim();
    if (pickerKind === 'primary-project' || pickerKind === 'primary_project' || pickerKind === 'project' || pickerKind === 'node-project') {
      return `<span class="filter-dropdown-left">${formatProjectPickerLeftHTML(val)}</span>${ico('chevron-down', 14)}`;
    }
    let list = FLOW_KIND_OPTIONS;
    let fallback = 'kind: agent';
    if (pickerKind === 'lock' || pickerKind === 'lock_class') {
      list = FLOW_LOCK_OPTIONS;
      fallback = 'lock: light';
    } else if (pickerKind === 'backend') {
      list = FLOW_BACKEND_OPTIONS;
      fallback = 'backend: default';
    }
    const hit = list.find((o) => o.value === val);
    const label = hit ? hit.label : fallback;
    return `<span class="filter-dropdown-left"><span>${esc(label)}</span></span>${ico('chevron-down', 14)}`;
  }

  function renderFlowPickerButtonHTML(opts) {
    const id = String(opts.id || '');
    const pickerKind = String(opts.pickerKind || '');
    const nodeIdx = opts.nodeIdx !== undefined && opts.nodeIdx !== null ? String(opts.nodeIdx) : '';
    const value = String(opts.value === undefined || opts.value === null ? '' : opts.value).trim();
    const ariaLabel = String(opts.ariaLabel || '');
    const extraAttrs = opts.extraAttrs ? ` ${opts.extraAttrs}` : '';
    return `<button type="button" class="filter-dropdown-btn flow-builder-picker-btn" id="${esc(id)}" value="${esc(value)}" data-action="flow-builder-open-picker" data-picker-kind="${esc(pickerKind)}" data-node-idx="${esc(nodeIdx)}" data-value="${esc(value)}"${extraAttrs} aria-haspopup="listbox" aria-expanded="false"${ariaLabel ? ` aria-label="${esc(ariaLabel)}"` : ''}>${formatFlowPickerButtonInnerHTML(pickerKind, value)}</button>`;
  }

  function resolveFlowPickerButtonId(pickerKind, nodeIdx) {
    if (pickerKind === 'primary-project' || pickerKind === 'primary_project') return 'flow-create-project';
    if (!Number.isInteger(nodeIdx) || nodeIdx < 0) return '';
    if (pickerKind === 'kind') return `flow-builder-kind-${nodeIdx}`;
    if (pickerKind === 'project' || pickerKind === 'node-project') return `flow-builder-project-${nodeIdx}`;
    if (pickerKind === 'lock' || pickerKind === 'lock_class') return `flow-builder-lock-${nodeIdx}`;
    if (pickerKind === 'backend') return `flow-builder-backend-${nodeIdx}`;
    return '';
  }

  function updateFlowPickerButtonDOM(id, pickerKind, value) {
    const s = String(value === undefined || value === null ? '' : value).trim();
    const btn = el(id);
    if (btn) {
      btn.value = s;
      if (btn.dataset) btn.dataset.value = s;
      if (typeof btn.setAttribute === 'function') btn.setAttribute('data-value', s);
      btn.innerHTML = formatFlowPickerButtonInnerHTML(pickerKind, s);
    }
    flowBuilderSyncedDOM.set(id, s);
  }

  function openFlowBuilderPicker(target) {
    if (!flowBuilder || typeof AceLab.openPopover !== 'function') return;
    const ds = (target && target.dataset) || {};
    const pickerKind = String(ds.pickerKind || '').trim();
    if (!pickerKind) return;
    const rawIdx = ds.nodeIdx !== undefined && ds.nodeIdx !== '' ? Number(ds.nodeIdx) : -1;
    const nodeIdx = Number.isInteger(rawIdx) && rawIdx >= 0 ? rawIdx : -1;
    const isPrimaryProj = pickerKind === 'primary-project' || pickerKind === 'primary_project';
    if (isPrimaryProj && flowBuilder.mode !== 'create') return;
    const node = !isPrimaryProj && nodeIdx >= 0 ? flowBuilder.nodes[nodeIdx] : null;
    if (!isPrimaryProj && !node) return;

    const btnId = resolveFlowPickerButtonId(pickerKind, nodeIdx);
    const anchorEl = (target && typeof target.getBoundingClientRect === 'function') ? target : el(btnId);
    const nodeIdxStr = isPrimaryProj ? '' : String(nodeIdx);

    const parts = [];
    const renderOption = (val, leftHTML, meta, selected) => `
      <button type="button" class="menu-item" role="option" aria-selected="${selected ? 'true' : 'false'}" data-action="flow-builder-pick-option" data-picker-kind="${esc(pickerKind)}" data-node-idx="${esc(nodeIdxStr)}" data-value="${esc(val)}">
        <span class="menu-item-left">${leftHTML}</span>
        <span class="menu-item-meta">${selected ? ico('check', 16) : esc(meta || '')}</span>
      </button>`;

    if (isPrimaryProj || pickerKind === 'project' || pickerKind === 'node-project') {
      const currentVal = isPrimaryProj ? String(flowBuilder.primaryProjectId || '').trim() : String(node.project_id || '').trim();
      const projects = orderedProjects();
      parts.push(renderOption('', `${monogramHTML('GN', 'neutral')}<span>None (scratch / multi-repo)</span>`, '', currentVal === ''));
      if (projects.length > 0) {
        parts.push('<div class="menu-sep"></div>');
        for (const p of projects) {
          parts.push(renderOption(p.id, `${monogramHTML(p.monogram, p.accent_token)}<span>${esc(p.display_name)}</span>`, '', currentVal === p.id));
        }
      }
    } else if (pickerKind === 'kind') {
      const currentVal = VALID_FLOW_NODE_KINDS.has(node.kind) ? node.kind : 'agent';
      for (const opt of FLOW_KIND_OPTIONS) {
        parts.push(renderOption(opt.value, `<span>${esc(opt.label)}</span>`, opt.meta, currentVal === opt.value));
      }
    } else if (pickerKind === 'lock' || pickerKind === 'lock_class') {
      const currentVal = node.lock_class === 'heavy' ? 'heavy' : 'light';
      for (const opt of FLOW_LOCK_OPTIONS) {
        parts.push(renderOption(opt.value, `<span>${esc(opt.label)}</span>`, opt.meta, currentVal === opt.value));
      }
    } else if (pickerKind === 'backend') {
      const currentVal = (node.backend === 'local' || node.backend === 'offload') ? node.backend : 'default';
      for (const opt of FLOW_BACKEND_OPTIONS) {
        parts.push(renderOption(opt.value, `<span>${esc(opt.label)}</span>`, opt.meta, currentVal === opt.value));
      }
    } else {
      return;
    }

    let popWidth = 248;
    if (anchorEl && typeof anchorEl.getBoundingClientRect === 'function') {
      const rect = anchorEl.getBoundingClientRect();
      if (rect && rect.width > 0) {
        popWidth = Math.max(224, Math.min(360, Math.round(rect.width)));
      }
    }
    AceLab.openPopover('flow-builder-picker', parts.join(''), {
      anchorEl,
      placement: 'bottom-start',
      width: popWidth,
      role: 'listbox',
      payload: { pickerKind, nodeIdx }
    });
    const popHost = el('popover-host');
    if (popHost && popHost.style) {
      popHost.style.zIndex = (state.popover && state.popover.kind === 'flow-builder-picker') ? '75' : '';
    }
  }

  function applyFlowBuilderPickerOption(target) {
    if (!flowBuilder) {
      closeFlowPickerPopover(false);
      return;
    }
    const ds = (target && target.dataset) || {};
    const popPayload = (state.popover && state.popover.payload) || {};
    const pickerKind = String(ds.pickerKind || popPayload.pickerKind || '').trim();
    const rawIdx = ds.nodeIdx !== undefined && ds.nodeIdx !== ''
      ? Number(ds.nodeIdx)
      : (popPayload.nodeIdx !== undefined ? Number(popPayload.nodeIdx) : -1);
    const nodeIdx = Number.isInteger(rawIdx) && rawIdx >= 0 ? rawIdx : -1;
    const nextVal = String(ds.value !== undefined ? ds.value : '').trim();
    const btnId = resolveFlowPickerButtonId(pickerKind, nodeIdx);

    if (pickerKind === 'primary-project' || pickerKind === 'primary_project') {
      if (flowBuilder.mode !== 'create') {
        closeFlowPickerPopover(false);
        return;
      }
      const prevProj = flowBuilder.primaryProjectId || '';
      flowBuilder.primaryProjectId = nextVal;
      updateFlowPickerButtonDOM('flow-create-project', 'primary-project', nextVal);
      for (let i = 0; i < flowBuilder.nodes.length; i++) {
        if (flowBuilder.nodes[i].project_id === prevProj) {
          flowBuilder.nodes[i].project_id = nextVal;
          updateFlowPickerButtonDOM(`flow-builder-project-${i}`, 'project', nextVal);
        }
      }
      closeFlowPickerPopover(false);
      syncVisualToJSON();
      updateFlowBuilderValidationUI();
      const focusBtn = el('flow-create-project');
      if (focusBtn && typeof focusBtn.focus === 'function') {
        try { focusBtn.focus(); } catch (err) { /* ignore detached focus */ }
      }
      return;
    }

    const node = nodeIdx >= 0 ? flowBuilder.nodes[nodeIdx] : null;
    if (!node) {
      closeFlowPickerPopover(false);
      return;
    }

    if (pickerKind === 'kind') {
      const nextKind = VALID_FLOW_NODE_KINDS.has(nextVal) ? nextVal : 'agent';
      closeFlowPickerPopover(false);
      if (node.kind === nextKind) {
        const focusBtn = el(btnId);
        if (focusBtn && typeof focusBtn.focus === 'function') {
          try { focusBtn.focus(); } catch (err) { /* ignore detached focus */ }
        }
        return;
      }
      syncFlowBuilderDOMToModel();
      node.kind = nextKind;
      if (nodeIdx === 0 && nextKind !== 'agent') {
        flowBuilder.consumedChatPrompt = false;
      }
      flowBuilderSyncedDOM.set(btnId, nextKind);
      if (flowBuilder.mode === 'create') flowBuilderActivePreset = 'custom';
      syncVisualToJSON();
      rerenderFlowBuilderModal({ focusId: btnId });
      return;
    }

    if (pickerKind === 'project' || pickerKind === 'node-project') {
      node.project_id = nextVal;
      updateFlowPickerButtonDOM(btnId, 'project', nextVal);
      closeFlowPickerPopover(false);
      syncVisualToJSON();
      updateFlowBuilderValidationUI();
    } else if (pickerKind === 'lock' || pickerKind === 'lock_class') {
      node.lock_class = nextVal === 'heavy' ? 'heavy' : 'light';
      updateFlowPickerButtonDOM(btnId, 'lock', node.lock_class);
      closeFlowPickerPopover(false);
      syncVisualToJSON();
    } else if (pickerKind === 'backend') {
      node.backend = (nextVal === 'local' || nextVal === 'offload') ? nextVal : 'default';
      updateFlowPickerButtonDOM(btnId, 'backend', node.backend);
      closeFlowPickerPopover(false);
      syncVisualToJSON();
    } else {
      closeFlowPickerPopover(false);
      return;
    }

    const focusBtn = el(btnId);
    if (focusBtn && typeof focusBtn.focus === 'function') {
      try { focusBtn.focus(); } catch (err) { /* ignore detached focus */ }
    }
  }

  function updateFlowBuilderNodeIdInPlace(nodeIdx, oldId, newId, prevRefId, canUpdateDepChip) {
    if (!flowBuilder) return;
    const node = flowBuilder.nodes[nodeIdx];
    if (!node) return;
    const box = el('modal-box');
    const { existingNodes, existingEdges } = getFlowBuilderExistingGraph();
    const check = validateFlowBuilderDAGInternal(flowBuilder.nodes, existingNodes, existingEdges, null);

    if (box && typeof box.querySelectorAll === 'function') {
      const cards = box.querySelectorAll('.flow-builder-card');
      const nextChipLabel = newId
        ? `${node.title || newId} (${newId})`
        : (node.title || `Node #${nodeIdx + 1}`);
      for (let i = 0; i < cards.length; i++) {
        const card = cards[i];
        if (!card) continue;
        const rawCardIdx = card.dataset && card.dataset.nodeIndex !== undefined
          ? Number(card.dataset.nodeIndex)
          : i;
        const cardIdx = Number.isInteger(rawCardIdx) ? rawCardIdx : i;
        const cardNode = flowBuilder.nodes[cardIdx];

        if (cardIdx === nodeIdx) {
          if (card.dataset) card.dataset.nodeId = newId;
          if (typeof card.setAttribute === 'function') card.setAttribute('data-node-id', newId);
          if (typeof card.querySelectorAll === 'function') {
            const ownIdTargets = card.querySelectorAll('[data-node-id]');
            for (let k = 0; k < ownIdTargets.length; k++) {
              const t = ownIdTargets[k];
              if (!t) continue;
              if (t.dataset) t.dataset.nodeId = newId;
              if (typeof t.setAttribute === 'function') t.setAttribute('data-node-id', newId);
            }
          }
        } else if (canUpdateDepChip && typeof card.querySelectorAll === 'function') {
          const depBtns = card.querySelectorAll('.flow-dep-toggle');
          for (let k = 0; k < depBtns.length; k++) {
            const btn = depBtns[k];
            if (!btn || (btn.classList && btn.classList.contains('is-existing'))) continue;
            const bds = btn.dataset || {};
            const matchesByIndex = bds.depNodeIndex !== undefined && bds.depNodeIndex !== '' && Number(bds.depNodeIndex) === nodeIdx;
            const matchesByOldId = !matchesByIndex && ((oldId && bds.depId === oldId) || (prevRefId && bds.depId === prevRefId));
            if (!matchesByIndex && !matchesByOldId) continue;
            if (btn.dataset) btn.dataset.depId = newId;
            if (typeof btn.setAttribute === 'function') btn.setAttribute('data-dep-id', newId);
            const labelSpan = typeof btn.querySelector === 'function' ? btn.querySelector('[data-dep-label]') : null;
            if (labelSpan) {
              if (labelSpan.dataset) labelSpan.dataset.depLabel = newId;
              if (typeof labelSpan.setAttribute === 'function') labelSpan.setAttribute('data-dep-label', newId);
              labelSpan.textContent = nextChipLabel;
            }
          }
        }

        const waveBadge = typeof card.querySelector === 'function' ? card.querySelector('.flow-builder-wave-badge') : null;
        if (waveBadge) {
          const waveNum = (cardNode && cardNode.id && check.waves && check.waves[cardNode.id])
            ? check.waves[cardNode.id]
            : (cardIdx + 1);
          waveBadge.textContent = `Wave ${waveNum}`;
        }
      }
    }
  }

  function renderFlowCreateModalHTML() {
    if (!flowBuilder) return '';
    const isAddNodes = flowBuilder.mode === 'add-nodes';
    const allowChatLink = !isAddNodes && flowBuilder.sourceView === 'chat';
    const sess = allowChatLink ? activeSessionObj() : null;
    const { run, existingNodes, existingEdges } = getFlowBuilderExistingGraph();
    const check = validateFlowBuilderDAGInternal(flowBuilder.nodes, existingNodes, existingEdges, null);

    let contextNote = '';
    if (isAddNodes) {
      const runLabel = run && run.title ? run.title : flowBuilder.runId;
      contextNote = `<div class="row-sub">Appending nodes to <strong>${esc(runLabel)}</strong> (<code>${esc(flowBuilder.runId)}</code>) — existing nodes remain intact.</div>`;
    } else if (allowChatLink && sess) {
      contextNote = `<div class="row-sub">Linked to current chat session (<code>${esc(sess.id)}</code>) — progress appears inline in Chat.</div>`;
    } else {
      contextNote = `<div class="row-sub">Standalone Flow run (viewable in the Flow DAG tab).</div>`;
    }

    const cancelledWarn = (isAddNodes && isFlowRunCancelled(run))
      ? `<div class="modal-warn-box">This flow run is cancelled; nodes cannot be appended to a cancelled run.</div>`
      : '';

    let topFieldsHTML = '';
    if (!isAddNodes) {
      const titleLabel = tr('flow.modal_title_label', 'Flow Title');
      const projectLabel = tr('flow.modal_project_label', 'Target Project');
      const presetsLabel = tr('flow.modal_presets_label', 'Quick Presets');
      const primaryProjBtnHTML = renderFlowPickerButtonHTML({
        id: 'flow-create-project',
        pickerKind: 'primary-project',
        nodeIdx: '',
        value: flowBuilder.primaryProjectId || '',
        ariaLabel: projectLabel,
        extraAttrs: 'data-fb-field="primaryProjectId"'
      });
      const presetBtns = FLOW_PRESETS.map((p) => {
        const active = flowBuilderActivePreset === p.id;
        const label = tr(p.labelKey, p.label);
        return `<button type="button" class="btn sm ${active ? 'soft-aqua active' : 'ghost'}" data-action="flow-builder-preset" data-preset="${esc(p.id)}" aria-pressed="${active ? 'true' : 'false'}">${esc(label)}</button>`;
      }).join('');
      topFieldsHTML = `
        <label class="row-sub" for="flow-create-title">${esc(titleLabel)}</label>
        <input type="text" class="modal-input" id="flow-create-title" data-fb-field="title" value="${esc(flowBuilder.title)}" placeholder="Short flow title…" />
        <label class="row-sub" for="flow-create-project">${esc(projectLabel)}</label>
        ${primaryProjBtnHTML}
        <div class="flow-builder-presets-wrap">
          <div class="row-sub">${esc(presetsLabel)}</div>
          <div class="btn-row flow-builder-presets" role="group" aria-label="${esc(presetsLabel)}">${presetBtns}</div>
        </div>`;
    }

    const canRemove = flowBuilder.nodes.length > 1;
    const cardsHTML = flowBuilder.nodes.map((n, idx) => {
      const safeKind = VALID_FLOW_NODE_KINDS.has(n.kind) ? n.kind : 'agent';
      const waveNum = (n.id && check.waves && check.waves[n.id]) ? check.waves[n.id] : (idx + 1);
      const promptInputId = idx === 0 ? 'flow-create-prompt' : `flow-builder-prompt-${idx}`;
      const promptLabel = safeKind === 'exec'
        ? 'Shell Command (0-ACP exec)'
        : (safeKind === 'select' ? 'Selection Criteria / Rubric' : 'Agent Task Prompt');
      const promptPlaceholder = safeKind === 'exec'
        ? 'e.g. go test -race ./...'
        : (safeKind === 'select'
          ? 'Describe how the selector should choose among upstream candidates…'
          : 'Describe task for the isolated worktree agent node…');

      const kindBtnHTML = renderFlowPickerButtonHTML({
        id: `flow-builder-kind-${idx}`,
        pickerKind: 'kind',
        nodeIdx: idx,
        value: safeKind,
        ariaLabel: `Node ${idx + 1} kind`,
        extraAttrs: `data-fb-node="${idx}" data-fb-prop="kind"`
      });
      const nodeProjBtnHTML = renderFlowPickerButtonHTML({
        id: `flow-builder-project-${idx}`,
        pickerKind: 'project',
        nodeIdx: idx,
        value: n.project_id || '',
        ariaLabel: `Node ${idx + 1} project`,
        extraAttrs: `data-fb-node="${idx}" data-fb-prop="project_id"`
      });
      const execRowHTML = safeKind === 'exec'
        ? `${renderFlowPickerButtonHTML({
          id: `flow-builder-lock-${idx}`,
          pickerKind: 'lock',
          nodeIdx: idx,
          value: n.lock_class === 'heavy' ? 'heavy' : 'light',
          ariaLabel: `Node ${idx + 1} exec lock class`,
          extraAttrs: `data-fb-node="${idx}" data-fb-prop="lock_class"`
        })}${renderFlowPickerButtonHTML({
          id: `flow-builder-backend-${idx}`,
          pickerKind: 'backend',
          nodeIdx: idx,
          value: (n.backend === 'local' || n.backend === 'offload') ? n.backend : 'default',
          ariaLabel: `Node ${idx + 1} exec backend`,
          extraAttrs: `data-fb-node="${idx}" data-fb-prop="backend"`
        })}`
        : '';

      const depSet = new Set(Array.isArray(n.depends_on) ? n.depends_on : []);
      const depCandidates = [];
      const seenCand = new Set();
      if (isAddNodes) {
        for (const en of existingNodes) {
          if (!en || !en.id || seenCand.has(en.id)) continue;
          seenCand.add(en.id);
          const statusTag = en.status ? ` [${en.status}]` : '';
          depCandidates.push({
            id: en.id,
            label: `${en.title || en.id} (${en.id})${statusTag}`,
            existing: true
          });
        }
      }
      for (let j = 0; j < flowBuilder.nodes.length; j++) {
        if (j === idx) continue;
        const other = flowBuilder.nodes[j];
        if (!other || !other.id || other.id === n.id || seenCand.has(other.id)) continue;
        seenCand.add(other.id);
        depCandidates.push({
          id: other.id,
          nodeIndex: j,
          label: `${other.title || other.id} (${other.id})`,
          existing: false
        });
      }
      for (const d of depSet) {
        if (!d || d === n.id || seenCand.has(d)) continue;
        seenCand.add(d);
        depCandidates.push({ id: d, label: d, existing: isAddNodes });
      }

      const depChipsHTML = depCandidates.length > 0
        ? depCandidates.map((cand) => {
          const sel = depSet.has(cand.id);
          const depNodeIdxAttr = cand.nodeIndex !== undefined ? ` data-dep-node-index="${cand.nodeIndex}"` : '';
          return `<button type="button" class="btn sm flow-dep-toggle${sel ? ' soft-aqua active' : ' ghost'}${cand.existing ? ' is-existing' : ''}" data-action="flow-builder-toggle-dep" data-node-index="${idx}" data-node-id="${esc(n.id)}" data-dep-id="${esc(cand.id)}"${depNodeIdxAttr} aria-pressed="${sel ? 'true' : 'false'}">${sel ? ico('check', 16) : ico('link', 16)}<span data-dep-label="${esc(cand.id)}">${esc(cand.label)}</span></button>`;
        }).join('')
        : `<span class="row-sub">No upstream nodes yet — add another node to wire dependencies.</span>`;

      const selectHintHTML = (safeKind === 'select' && depSet.size < 2)
        ? `<div class="row-sub modal-error">Select node requires at least 2 upstream dependencies (${depSet.size}/2 selected).</div>`
        : '';

      return `<div class="flow-builder-card kind-${esc(safeKind)}" data-node-index="${idx}" data-node-id="${esc(n.id)}">
        <div class="flow-builder-card-head">
          <span class="flow-builder-wave-badge mono">Wave ${waveNum}</span>
          <input type="text" class="modal-input flow-builder-title-in" id="flow-builder-title-${idx}" data-fb-node="${idx}" data-fb-prop="title" value="${esc(n.title)}" placeholder="Node title…" aria-label="Node ${idx + 1} title" />
          <input type="text" class="modal-input mono flow-builder-id-in" id="flow-builder-id-${idx}" data-fb-node="${idx}" data-fb-prop="id" value="${esc(n.id)}" placeholder="node-id" aria-label="Node ${idx + 1} ID" />
          ${canRemove ? `<button type="button" class="btn soft-red sm" data-action="flow-builder-remove-node" data-node-index="${idx}" data-node-id="${esc(n.id)}" aria-label="Remove node ${idx + 1}">${ico('trash', 16)}<span>${esc(tr('flow.modal_remove', 'Remove'))}</span></button>` : ''}
        </div>
        <div class="flow-builder-row flow-builder-card-meta">
          ${kindBtnHTML}
          ${nodeProjBtnHTML}
          ${execRowHTML}
        </div>
        <label class="row-sub" for="${promptInputId}">${esc(promptLabel)}</label>
        <textarea class="modal-input modal-textarea" id="${promptInputId}" data-fb-node="${idx}" data-fb-prop="prompt_spec" rows="3" placeholder="${esc(promptPlaceholder)}">${esc(n.prompt_spec)}</textarea>
        <div class="flow-builder-deps">
          <div class="row-sub">${esc(tr('flow.modal_depends_on', 'Depends on'))}</div>
          <div class="btn-row flow-builder-dep-chips">${depChipsHTML}</div>
          ${selectHintHTML}
        </div>
      </div>`;
    }).join('');

    const detailsOpen = Boolean(flowBuilderDetailsOpen || flowBuilder.jsonOverride);
    const errText = computeFlowBuilderErrorText();
    const jsonPlaceholder = isAddNodes
      ? '{"nodes":[{"id":"node-1","kind":"agent","title":"Follow-up","prompt_spec":"...","depends_on":["..."]}]}'
      : '{"title":"...","nodes":[{"id":"impl","kind":"agent","title":"Implement","prompt_spec":"..."}],"start":true}';
    const modalTitle = isAddNodes
      ? tr('flow.modal_add_title', 'Add Nodes to Flow')
      : tr('flow.modal_create_title', 'Create & Run Flow DAG');
    const submitLabel = isAddNodes
      ? tr('flow.modal_add_btn', 'Add Nodes')
      : tr('flow.modal_run_btn', 'Run Flow');

    return `<div class="modal-title" id="modal-title-heading"><span>${esc(modalTitle)}</span>${modalCloseBtnHTML()}</div>
      ${contextNote}
      ${cancelledWarn}
      ${topFieldsHTML}
      <div class="flow-builder-list" id="flow-builder-nodes">${cardsHTML}</div>
      <div class="btn-row flow-builder-add-row">
        <button type="button" class="btn ghost sm" id="flow-builder-add-node-btn" data-action="flow-builder-add-node">${ico('plus', 14)}<span>${esc(tr('flow.add_node', 'Add Node'))}</span></button>
      </div>
      <details class="modal-details" id="flow-create-json-details"${detailsOpen ? ' open' : ''}>
        <summary class="row-sub">${esc(tr('flow.modal_advanced_json', 'Advanced: Custom Multi-Wave DAG JSON'))}</summary>
        <div id="flow-json-override-row">${renderJSONOverrideBarHTML(flowBuilder.jsonOverride)}</div>
        <textarea class="modal-input modal-textarea" id="flow-create-json" rows="6" placeholder='${esc(jsonPlaceholder)}'>${esc(flowBuilder.rawJSON)}</textarea>
      </details>
      <div class="row-sub modal-error" id="flow-create-error" role="alert">${esc(errText)}</div>
      <div class="btn-row modal-foot">
        <button type="button" class="btn ghost" data-action="close-modal">${esc(tr('common.cancel', 'Cancel'))}</button>
        <button type="button" class="btn primary" id="flow-create-submit" data-action="submit-flow-create">${ico('flow', 14)}<span>${esc(submitLabel)}</span></button>
      </div>`;
  }

  function rerenderFlowBuilderModal(opts) {
    if (state.modalKind !== 'flow-create' || !flowBuilder) return;
    const box = el('modal-box');
    if (!box) return;
    if (state.popover && state.popover.kind === 'flow-builder-picker') {
      closeFlowPickerPopover(false);
    }
    const det = el('flow-create-json-details');
    if (det && typeof det.open === 'boolean') {
      flowBuilderDetailsOpen = det.open;
    }
    const focusId = opts && opts.focusId ? opts.focusId : null;
    box.innerHTML = renderFlowCreateModalHTML();
    syncFlowBuilderModelToDOM();
    if (focusId) {
      const target = el(focusId);
      if (target && typeof target.focus === 'function') {
        try { target.focus(); } catch (err) { /* ignore detached focus */ }
      }
    }
  }

  function resolveFlowBuilderNodeTarget(target) {
    if (!target) return null;
    const ds = target.dataset || {};
    if (ds.fbNode !== undefined && ds.fbProp) {
      const idx = Number(ds.fbNode);
      if (Number.isInteger(idx) && idx >= 0) return { idx, prop: String(ds.fbProp) };
    }
    const id = String(target.id || '');
    if (id === 'flow-create-prompt') {
      return { idx: 0, prop: 'prompt_spec' };
    }
    const m = /^flow-builder-(title|id|kind|project|prompt|lock|backend)-(\d+)$/.exec(id);
    if (m) {
      const propMap = {
        title: 'title',
        id: 'id',
        kind: 'kind',
        project: 'project_id',
        prompt: 'prompt_spec',
        lock: 'lock_class',
        backend: 'backend'
      };
      return { idx: Number(m[2]), prop: propMap[m[1]] };
    }
    return null;
  }

  function handleFlowBuilderFieldEvent(evt, eventType) {
    if (state.modalKind !== 'flow-create' || !flowBuilder) return;
    const target = evt && evt.target;
    if (!target) return;
    const tid = String(target.id || '');
    const ds = target.dataset || {};

    if (tid === 'flow-create-json') {
      const wasOverride = Boolean(flowBuilder.jsonOverride);
      flowBuilder.jsonOverride = true;
      flowBuilder.rawJSON = String(target.value || '');
      flowBuilderSyncedDOM.set('flow-create-json', flowBuilder.rawJSON);
      if (!wasOverride) {
        const box = el('modal-box');
        const row = box && typeof box.querySelector === 'function' ? box.querySelector('#flow-json-override-row') : null;
        if (row) {
          row.innerHTML = renderJSONOverrideBarHTML(true);
        } else {
          flowBuilderDetailsOpen = true;
          rerenderFlowBuilderModal();
          return;
        }
      }
      updateFlowBuilderValidationUI();
      return;
    }

    if (tid === 'flow-create-title' || ds.fbField === 'title') {
      if (flowBuilder.mode !== 'create') return;
      flowBuilder.title = String(target.value || '');
      flowBuilderSyncedDOM.set('flow-create-title', flowBuilder.title);
      syncVisualToJSON();
      updateFlowBuilderValidationUI();
      return;
    }

    if (tid === 'flow-create-project' || ds.fbField === 'primaryProjectId') {
      if (flowBuilder.mode !== 'create') return;
      const prevProj = flowBuilder.primaryProjectId || '';
      const nextProj = String(target.value || '').trim();
      flowBuilder.primaryProjectId = nextProj;
      updateFlowPickerButtonDOM('flow-create-project', 'primary-project', nextProj);
      for (let i = 0; i < flowBuilder.nodes.length; i++) {
        if (flowBuilder.nodes[i].project_id === prevProj) {
          flowBuilder.nodes[i].project_id = nextProj;
          updateFlowPickerButtonDOM(`flow-builder-project-${i}`, 'project', nextProj);
        }
      }
      syncVisualToJSON();
      updateFlowBuilderValidationUI();
      return;
    }

    const nodeTarget = resolveFlowBuilderNodeTarget(target);
    if (!nodeTarget) return;
    const node = flowBuilder.nodes[nodeTarget.idx];
    if (!node) return;
    const prop = nodeTarget.prop;
    const val = String(target.value || '');

    if (prop === 'kind') {
      const nextKind = VALID_FLOW_NODE_KINDS.has(val.trim()) ? val.trim() : 'agent';
      if (node.kind === nextKind) return;
      node.kind = nextKind;
      if (nodeTarget.idx === 0 && nextKind !== 'agent') {
        flowBuilder.consumedChatPrompt = false;
      }
      flowBuilderSyncedDOM.set(`flow-builder-kind-${nodeTarget.idx}`, nextKind);
      if (flowBuilder.mode === 'create') flowBuilderActivePreset = 'custom';
      syncVisualToJSON();
      rerenderFlowBuilderModal({ focusId: `flow-builder-kind-${nodeTarget.idx}` });
      return;
    }

    if (prop === 'id') {
      const oldId = node.id;
      const newId = val.trim();
      const { existingNodes } = getFlowBuilderExistingGraph();
      const existingIdSet = new Set(
        existingNodes.map((en) => (en && en.id !== undefined && en.id !== null ? String(en.id).trim() : '')).filter(Boolean)
      );
      const oldIdCount = oldId ? flowBuilder.nodes.filter((other) => other && other.id === oldId).length : 0;
      const prevRefId = (oldId && oldIdCount === 1 && !existingIdSet.has(oldId))
        ? oldId
        : (flowBuilderLastValidIds.get(node) || '');
      if (oldId && oldIdCount === 1 && !existingIdSet.has(oldId)) {
        flowBuilderLastValidIds.set(node, oldId);
      }

      node.id = newId;
      flowBuilderSyncedDOM.set(`flow-builder-id-${nodeTarget.idx}`, val);

      let canUpdateDepChip = false;
      const collision = Boolean(
        newId && (
          flowBuilder.nodes.some((other, j) => j !== nodeTarget.idx && other && other.id === newId) ||
          existingIdSet.has(newId)
        )
      );
      const prevStillUsed = Boolean(
        prevRefId && (
          flowBuilder.nodes.some((other, j) => j !== nodeTarget.idx && other && other.id === prevRefId) ||
          existingIdSet.has(prevRefId)
        )
      );
      if (newId && !collision) {
        if (prevRefId && prevRefId !== newId && !prevStillUsed) {
          for (let j = 0; j < flowBuilder.nodes.length; j++) {
            if (j === nodeTarget.idx) continue;
            if (Array.isArray(flowBuilder.nodes[j].depends_on) && flowBuilder.nodes[j].depends_on.includes(prevRefId)) {
              flowBuilder.nodes[j].depends_on = Array.from(new Set(
                flowBuilder.nodes[j].depends_on.map((d) => (d === prevRefId ? newId : d))
              ));
            }
          }
        }
        flowBuilderLastValidIds.set(node, newId);
        canUpdateDepChip = true;
      }

      updateFlowBuilderNodeIdInPlace(nodeTarget.idx, oldId, newId, prevRefId, canUpdateDepChip);
      syncVisualToJSON();
      updateFlowBuilderValidationUI();
      return;
    }

    if (prop === 'title') {
      node.title = val;
      flowBuilderSyncedDOM.set(`flow-builder-title-${nodeTarget.idx}`, val);
      const box = el('modal-box');
      if (box && typeof box.querySelectorAll === 'function') {
        const nextLabel = node.id ? `${val || node.id} (${node.id})` : (val || `Node #${nodeTarget.idx + 1}`);
        const depBtns = box.querySelectorAll('.flow-dep-toggle');
        for (let i = 0; i < depBtns.length; i++) {
          const btn = depBtns[i];
          if (!btn || (btn.classList && btn.classList.contains('is-existing'))) continue;
          const bds = btn.dataset || {};
          const byIndex = bds.depNodeIndex !== undefined && bds.depNodeIndex !== '' && Number(bds.depNodeIndex) === nodeTarget.idx;
          const byId = !byIndex && node.id && bds.depId === node.id;
          if (!byIndex && !byId) continue;
          const span = typeof btn.querySelector === 'function' ? btn.querySelector('[data-dep-label]') : null;
          if (span) span.textContent = nextLabel;
        }
      }
      syncVisualToJSON();
      updateFlowBuilderValidationUI();
      return;
    }

    if (prop === 'prompt_spec') {
      node.prompt_spec = val;
      flowBuilderSyncedDOM.set(nodeTarget.idx === 0 ? 'flow-create-prompt' : `flow-builder-prompt-${nodeTarget.idx}`, val);
      syncVisualToJSON();
      updateFlowBuilderValidationUI();
      return;
    }

    if (prop === 'project_id') {
      node.project_id = val.trim();
      updateFlowPickerButtonDOM(`flow-builder-project-${nodeTarget.idx}`, 'project', node.project_id);
      syncVisualToJSON();
      updateFlowBuilderValidationUI();
      return;
    }

    if (prop === 'lock_class') {
      node.lock_class = val === 'heavy' ? 'heavy' : 'light';
      updateFlowPickerButtonDOM(`flow-builder-lock-${nodeTarget.idx}`, 'lock', node.lock_class);
      syncVisualToJSON();
      return;
    }

    if (prop === 'backend') {
      node.backend = (val === 'local' || val === 'offload') ? val : 'default';
      updateFlowPickerButtonDOM(`flow-builder-backend-${nodeTarget.idx}`, 'backend', node.backend);
      syncVisualToJSON();
    }
  }

  function wireFlowBuilderEventsOnce() {
    if (flowBuilderEventsWired) return;
    if (typeof document === 'undefined' || !document || typeof document.addEventListener !== 'function') return;
    flowBuilderEventsWired = true;
    document.addEventListener('input', (evt) => handleFlowBuilderFieldEvent(evt, 'input'));
    document.addEventListener('change', (evt) => handleFlowBuilderFieldEvent(evt, 'change'));
  }

  wireFlowBuilderEventsOnce();

  function modalCloseBtnHTML() {
    return `<button type="button" class="close-btn" data-action="close-modal" aria-label="${esc(tr('modal.close_aria', 'Close modal', 'モーダルを閉じる'))}">${ico('close', 18)}</button>`;
  }

  function closeModal(opts) {
    if (state.authRequired && state.modalKind === 'auth') return;
    const closeOpts = (opts && typeof opts === 'object') ? opts : {};
    const closedKind = state.modalKind || null;
    closeFlowPickerPopover(false);
    state.modalLoadSeq++;
    state.modalKind = null;
    state.modalExtra = null;
    state.editingProjectLinksId = null;
    state.editingProjectId = null;
    state.editingProjectConfig = null;
    state.stopAllToken = null;
    state.paletteLoadSeq++;
    flowBuilder = null;
    state.flowBuilder = null;
    flowBuilderLastAutoJSON = '';
    flowBuilderHasSubmitted = false;
    flowBuilderDetailsOpen = false;
    flowBuilderSyncedDOM = new Map();
    flowBuilderLastValidIds = new WeakMap();
    const backdrop = el('modal-backdrop');
    if (backdrop) backdrop.classList.remove('open', 'top-aligned');
    const prev = state.modalPrevFocus;
    state.modalPrevFocus = null;
    if (prev && typeof prev.focus === 'function') {
      try { prev.focus(); } catch (err) { /* ignore detached focus */ }
    }
    if (!closeOpts.fromPopState && closedKind && closedKind !== 'auth') {
      // Auth gate closes never touch history: login replays pendingBootRoute.
      if (typeof AceLab.closeOverlayRoute === 'function') {
        AceLab.closeOverlayRoute('modal', closeOpts);
      } else if (typeof AceLab.syncRoute === 'function') {
        AceLab.syncRoute({ push: false, replace: true, modal: null });
      } else if (typeof AceLab.onOverlayClosed === 'function') {
        AceLab.onOverlayClosed('modal');
      }
    }
  }

  function buildPaletteDraftsHTML(query) {
    const q = String(query || '').trim().toLowerCase();
    const drafts = (Array.isArray(state.newDrafts) ? state.newDrafts : []).filter((d) => {
      if (!d || !d.id) return false;
      if (!q) return true;
      return `${d.title || ''} ${d.text || ''}`.toLowerCase().includes(q);
    }).slice(0, 5);
    return drafts.map((d) => {
      const p = d.primary_project_id ? projectByID(d.primary_project_id) : null;
      const mono = p ? p.monogram : 'GN';
      const tone = p ? safeTone(p.accent_token) : 'neutral';
      const title = d.title || deriveDraftTitle(d);
      return `<button type="button" class="menu-item" data-action="resume-draft" data-draft-id="${esc(d.id)}">
        <span class="menu-item-left">${monogramHTML(mono, tone)}<span>Draft: ${esc(title)}</span></span>
        <span class="menu-item-meta">draft</span>
      </button>`;
    }).join('');
  }

  function renderPaletteSessionsList(sessions, query) {
    const host = el('palette-sessions');
    if (!host) return;
    const draftHTML = buildPaletteDraftsHTML(query);
    const list = Array.isArray(sessions) ? sessions.slice(0, 8) : [];
    const sessHTML = list.map((s) => `<button type="button" class="menu-item" data-action="palette-select-session" data-sid="${esc(s.id)}">
        <span class="menu-item-left">${monogramHTML(s.monogram, s.accent_token)}<span>${esc(s.title)}</span></span>
        ${s.archived ? '<span class="menu-item-meta">archived</span>' : ''}
      </button>`).join('');
    host.innerHTML = (draftHTML || sessHTML)
      ? `${draftHTML}${sessHTML}`
      : `<div class="sb-empty">${esc(tr('palette.no_matching_sessions', 'No matching sessions.'))}</div>`;
  }

  function filterPaletteCommands(query) {
    const q = String(query || '').trim().toLowerCase();
    const scope = el('modal-box') || document;
    let btns = scope && typeof scope.querySelectorAll === 'function'
      ? Array.from(scope.querySelectorAll('[data-action="palette-cmd"]'))
      : [];
    if (btns.length === 0 && scope !== document && typeof document.querySelectorAll === 'function') {
      btns = Array.from(document.querySelectorAll('[data-action="palette-cmd"]'));
    }
    let visibleCount = 0;
    for (const btn of btns) {
      if (!btn) continue;
      if (!q) {
        btn.hidden = false;
        visibleCount++;
      } else {
        const hay = `${btn.textContent || ''} ${(btn.dataset && btn.dataset.cmd) || ''}`.toLowerCase();
        const match = hay.includes(q);
        btn.hidden = !match;
        if (match) visibleCount++;
      }
    }
    const label = el('palette-commands-label') ||
      (scope && typeof scope.querySelector === 'function' ? scope.querySelector('#palette-commands-label') : null);
    if (label) {
      label.hidden = Boolean(q) && visibleCount === 0;
    }
  }

  async function refreshPaletteSessions() {
    if (state.modalKind !== 'palette') return;
    const inp = el('palette-search');
    const q = inp ? inp.value.trim() : '';
    filterPaletteCommands(q);
    const seq = ++state.paletteLoadSeq;
    if (!q && !state.includeArchive) {
      renderPaletteSessionsList(visibleSessionsFlat(), '');
      return;
    }
    const params = new URLSearchParams();
    params.set('project', 'ALL');
    if (q) params.set('q', q);
    if (state.includeArchive) params.set('include_archive', 'true');
    if (state.hideFlowSessions) params.set('exclude_flow', 'true');
    const data = await apiFetch(`/api/v1/sessions?${params.toString()}`);
    if (seq !== state.paletteLoadSeq || state.modalKind !== 'palette') return;
    const raw = data && Array.isArray(data.sessions) ? data.sessions : [];
    renderPaletteSessionsList(raw.filter(isSessionVisibleInList), q);
  }

  /* Rewind modal helpers: custom borderless pickers only, 4-mode parity, escaped preview lists. */
  const REWIND_MODES = [
    {
      mode: 'code_only',
      cls: 'rewind-mode-code',
      titleKey: 'rewind.mode_code_only',
      title: 'Restore Code Only',
      descKey: 'rewind.mode_code_only_desc',
      desc: 'Restores worktree files to this checkpoint while keeping chat context and prompt queue.'
    },
    {
      mode: 'both',
      cls: 'rewind-mode-both',
      titleKey: 'rewind.mode_both',
      title: 'Restore Code & Context',
      descKey: 'rewind.mode_both_desc',
      desc: 'Stops the active ACP worker and rewinds both worktree files and conversation history.'
    },
    {
      mode: 'context_only',
      cls: 'rewind-mode-context',
      titleKey: 'rewind.mode_context_only',
      title: 'Rewind Context Only',
      descKey: 'rewind.mode_context_only_desc',
      desc: 'Rewinds conversation context and queue without modifying worktree files.'
    }
  ];

  const PROJECT_ACCENT_OPTIONS = ['aqua', 'green', 'blue', 'yellow', 'orange', 'purple', 'red', 'neutral'];
  const PROJECT_CATEGORY_OPTIONS = ['app', 'os', 'hw', 'game', 'personal'];

  function isRewindReadOnlySession(opts) {
    const sess = activeSessionObj();
    if (opts && opts.isSideSession) return true;
    if (sess && (String(sess.source || '') === 'side_session' || String(sess.task_kind || '') === 'side_session')) {
      return true;
    }
    if (
      state.sideSessionOpen &&
      state.sideSessionId &&
      String(state.sideSessionId) === String(state.currentSessionId || '')
    ) {
      return true;
    }
    return false;
  }

  function rewindPathList(items) {
    if (!Array.isArray(items)) return [];
    return items
      .map((v) => String(v === undefined || v === null ? '' : v).trim())
      .filter(Boolean);
  }

  function rewindListHTML(items) {
    const list = rewindPathList(items);
    if (list.length === 0) {
      return `<div class="rewind-list-empty">${esc(tr('rewind.none', 'none'))}</div>`;
    }
    return `<ul class="rewind-list">${list.map((v) => `<li>${esc(v)}</li>`).join('')}</ul>`;
  }

  function rewindPreviewSectionHTML(label, items) {
    return `<section class="rewind-section">
      <div class="rewind-section-label">${esc(label)}</div>
      ${rewindListHTML(items)}
    </section>`;
  }

  function rewindTurnButtonsHTML(cps, turnSeq) {
    const ordered = cps.slice().sort((a, b) => Number(a && a.turn_seq ? a.turn_seq : 0) - Number(b && b.turn_seq ? b.turn_seq : 0));
    return ordered.map((c) => {
      const ts = Number(c && c.turn_seq ? c.turn_seq : 0);
      const active = ts === Number(turnSeq);
      const title = tr('rewind.turn_option_title', 'Preview rewind to turn #{turn}', { turn: ts });
      return `<button type="button" class="seg-btn${active ? ' active' : ''}" role="radio" aria-checked="${active ? 'true' : 'false'}" data-action="rewind-select-turn" data-turn="${esc(ts)}" title="${esc(title)}">${esc(tr('rewind.turn_option', 'Turn #{turn}', { turn: ts }))}</button>`;
    }).join('');
  }

  function projectSegButtonsHTML(targetId, values, current) {
    const cur = String(current || '');
    return values.map((v) => {
      const active = String(v) === cur;
      return `<button type="button" class="seg-btn${active ? ' active' : ''}" role="radio" aria-checked="${active ? 'true' : 'false'}" data-action="modal-seg-select" data-target-id="${esc(targetId)}" data-val="${esc(v)}">${esc(v)}</button>`;
    }).join('');
  }

  function syncModalSegGroup(targetId, value) {
    if (!targetId) return;
    const box = el('modal-box');
    const groups = box && typeof box.querySelectorAll === 'function'
      ? Array.from(box.querySelectorAll(`[data-seg-for="${targetId}"]`))
      : [];
    for (const group of groups) {
      if (!group || typeof group.querySelectorAll !== 'function') continue;
      for (const btn of Array.from(group.querySelectorAll('.seg-btn'))) {
        if (!btn) continue;
        const isMatch = Boolean(btn.dataset && String(btn.dataset.val) === String(value));
        if (btn.classList) btn.classList.toggle('active', isMatch);
        if (typeof btn.setAttribute === 'function') btn.setAttribute('aria-checked', isMatch ? 'true' : 'false');
      }
    }
  }

  /* Centered Modals: lightbox, palette, rewind, flow-create, file-preview, projects, auth */
  AceLab.registerModal('rewind', {
    render: async (extra) => {
      const opts = extra && typeof extra === 'object' ? extra : {};
      const plainHeading = `<div class="modal-title" id="modal-title-heading"><span>${esc(tr('rewind.title', 'Rewind Checkpoint'))}</span>${modalCloseBtnHTML()}</div>`;
      if (isRewindReadOnlySession(opts)) {
        return `${plainHeading}
          <div class="modal-warn-box rewind-readonly-note" role="status">${esc(tr('rewind.side_session_disabled', 'Rewind is disabled for read-only side sessions.'))}</div>
          <div class="btn-row modal-foot"><button type="button" class="btn ghost" data-action="close-modal">${esc(tr('rewind.close', 'Close'))}</button></div>`;
      }
      const sess = activeSessionObj();
      const cps = Array.isArray(state.checkpoints) ? state.checkpoints : [];
      if (!sess || !cps.length) {
        return `${plainHeading}<div class="sb-empty">${esc(tr('rewind.no_checkpoints', 'No checkpoints recorded for this session.'))}</div>`;
      }
      const reqTurn = Number(opts.turnSeq) > 0 ? Number(opts.turnSeq) : 0;
      const targetCP = (reqTurn > 0 ? cps.find((c) => Number(c.turn_seq) === reqTurn) : null) || cps[0];
      const turnSeq = reqTurn > 0 ? reqTurn : Number(targetCP.turn_seq) || 0;

      let affected = rewindPathList(String(targetCP.changed_files_text || '').replace(/\r\n/g, '\n').split('\n'));
      let untracked = rewindPathList(targetCP.agent_created_untracked);
      let skipped = rewindPathList(targetCP.skipped_paths);
      try {
        const prev = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sess.id)}/rewind`, {
          method: 'POST',
          json: { turn_seq: turnSeq, mode: 'preview' }
        });
        if (prev && typeof prev === 'object') {
          if (Array.isArray(prev.skipped_paths)) skipped = rewindPathList(prev.skipped_paths);
          if (Array.isArray(prev.agent_created_untracked)) untracked = rewindPathList(prev.agent_created_untracked);
          if (Array.isArray(prev.affected_files)) affected = rewindPathList(prev.affected_files);
          else if (Array.isArray(prev.deleted_files)) affected = rewindPathList(prev.deleted_files);
        }
      } catch (err) {
        showToast(err.message, true);
      }

      const heading = `<div class="modal-title" id="modal-title-heading"><span>${esc(tr('rewind.title_turn', 'Rewind Checkpoint (Turn #{turn})', { turn: turnSeq }))}</span>${modalCloseBtnHTML()}</div>`;
      const turnPickerHTML = cps.length > 1
        ? `<div class="rewind-turn-picker">
            <div class="row-sub" id="rewind-turn-picker-label">${esc(tr('rewind.target_turn', 'Target checkpoint turn'))}</div>
            <div class="seg-group rewind-turn-group" role="radiogroup" aria-labelledby="rewind-turn-picker-label">${rewindTurnButtonsHTML(cps, turnSeq)}</div>
          </div>`
        : '';
      const modeButtonsHTML = REWIND_MODES.map((m) => `<button type="button" class="btn rewind-mode-btn ${m.cls}" data-action="do-rewind" data-mode="${esc(m.mode)}" data-turn="${esc(turnSeq)}" title="${esc(tr(m.descKey, m.desc))}">
            <span class="rewind-mode-title">${esc(tr(m.titleKey, m.title))}</span>
            <span class="rewind-mode-desc">${esc(tr(m.descKey, m.desc))}</span>
          </button>`).join('');

      return `${heading}
        ${turnPickerHTML}
        <div class="row-sub">${esc(tr('rewind.both_hint', 'Restore Code & Context stops the active ACP worker and replays pruned turns into a fresh session.'))}</div>
        <div class="rewind-preview">
          ${rewindPreviewSectionHTML(tr('rewind.affected_files', 'Affected files'), affected)}
          ${rewindPreviewSectionHTML(tr('rewind.agent_untracked', 'Agent-created untracked files to remove'), untracked)}
          <div class="rewind-note">${esc(tr('rewind.preserved_untracked', 'Pre-existing untracked files (e.g. .env) are preserved untouched.'))}</div>
          ${rewindPreviewSectionHTML(tr('rewind.skipped_paths', 'Skipped paths (not restored: >2 MiB, build outputs, result symlinks, submodules)'), skipped)}
        </div>
        <div class="rewind-mode-list" role="group" aria-label="${esc(tr('rewind.modes_aria', 'Rewind mode'))}">${modeButtonsHTML}</div>`;
    }
  });

  AceLab.registerModal('lightbox', {
    wide: true,
    render: () => AceLab.renderLightboxModalHTML()
  });

  AceLab.registerModal('auth', {
    render: () => {
      const webAuthnOK = typeof AceLab.isWebAuthnSupported === 'function' && AceLab.isWebAuthnSupported();
      const showPasskey = Boolean(state.passkeyAvailable && webAuthnOK);
      const passkeyBlock = showPasskey
        ? `<div class="auth-passkey-block">
            <button type="button" class="btn primary auth-passkey-btn" id="auth-passkey-btn" data-action="signin-passkey">
              ${ico('key', 15)}<span>${esc(tr('auth.passkey_signin', 'Sign in with Passkey'))}</span>
            </button>
            <div class="auth-divider"><span>${esc(tr('auth.or_token', 'or use access token'))}</span></div>
          </div>`
        : '';
      return `<div class="modal-title" id="modal-title-heading"><span class="auth-brand-row"><span class="brand-logo">${ico('ace-logo', 20)}</span><span>${esc(tr('auth.title', 'Sign In Required'))}</span></span></div>
      <div class="row-sub">${esc(tr('auth.desc', 'Sign in to Ace Lab with a registered passkey or access token.'))}</div>
      ${passkeyBlock}
      <input type="password" class="modal-input" id="auth-token-in" placeholder="${esc(tr('auth.token_placeholder', 'Access token…'))}" aria-label="${esc(tr('modal.access_token_aria', 'Access token', 'アクセストークン'))}" autocomplete="current-password" />
      <div class="row-sub modal-error" id="auth-error" role="alert"></div>
      <div class="btn-row modal-foot"><button type="button" class="btn ${showPasskey ? 'ghost' : 'primary'}" id="auth-submit-btn" data-action="submit-auth-token">${esc(tr('auth.signin', 'Sign in'))}</button></div>`;
    },
    onOpen: (box) => {
      const pkBtn = typeof box.querySelector === 'function' ? box.querySelector('#auth-passkey-btn') : null;
      const inp = typeof box.querySelector === 'function' ? box.querySelector('#auth-token-in') : null;
      if (pkBtn && typeof pkBtn.focus === 'function') {
        pkBtn.focus();
      } else if (inp && typeof inp.focus === 'function') {
        inp.focus();
      }
    }
  });

  AceLab.registerModal('palette', {
    topAligned: true,
    render: () => {
      const draftsHTML = buildPaletteDraftsHTML('');
      const sessions = visibleSessionsFlat().slice(0, 8);
      const sessHTML = sessions.map((s) => `<button type="button" class="menu-item" data-action="palette-select-session" data-sid="${esc(s.id)}">
        <span class="menu-item-left">${monogramHTML(s.monogram, s.accent_token)}<span>${esc(s.title)}</span></span>
      </button>`).join('');
      return `<div class="modal-title" id="modal-title-heading"><span>${esc(tr('palette.title', 'Quick Palette (Ctrl+K)'))}</span>${modalCloseBtnHTML()}</div>
        <div class="search-field">
          ${ico('search', 14)}
          <input type="search" class="search-in" id="palette-search" placeholder="${esc(tr('palette.search_placeholder', 'Filter sessions or commands…'))}" aria-label="${esc(tr('palette.search_aria', 'Filter quick palette'))}" autocomplete="off" />
        </div>
        <label class="modal-check-row"><input type="checkbox" id="palette-archive-cb"${state.includeArchive ? ' checked' : ''} /><span>${esc(tr('palette.include_archive', 'Include archive in searches'))}</span></label>
        <label class="modal-check-row"><input type="checkbox" id="palette-hide-flow-cb"${state.hideFlowSessions ? ' checked' : ''} /><span>${esc(tr('palette.hide_flow_sessions', 'Hide flow worker sessions'))}</span></label>
        <div class="menu-section-label" id="palette-commands-label">${esc(tr('palette.commands', 'COMMANDS'))}</div>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="new"><span class="menu-item-left">${ico('plus', 15)}<span>${esc(tr('palette.new_session', 'New Session'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="projects"><span class="menu-item-left">${ico('folder', 15)}<span>${esc(tr('palette.manage_projects', 'Manage Projects'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="files"><span class="menu-item-left">${ico('folder', 15)}<span>${esc(tr('palette.browse_files', 'Browse Workspace Files'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="new-flow"><span class="menu-item-left">${ico('flow', 15)}<span>${esc(tr('palette.create_flow', 'Create & Run Flow DAG'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="flow"><span class="menu-item-left">${ico('flow', 15)}<span>${esc(tr('palette.open_flow', 'Open Flow DAG'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="tasks"><span class="menu-item-left">${ico('clock', 15)}<span>${esc(tr('palette.open_tasks', 'Open Scheduled Tasks'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="knowledge"><span class="menu-item-left">${ico('book', 15)}<span>${esc(tr('palette.open_knowledge', 'Open Knowledge'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="profiles"><span class="menu-item-left">${ico('layers', 15)}<span>${esc(tr('palette.open_profiles', 'Open Model Profiles'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="settings"><span class="menu-item-left">${ico('settings', 15)}<span>${esc(tr('palette.open_settings', 'Open Settings'))}</span></span><span class="menu-item-meta">Ctrl+,</span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="settings-models"><span class="menu-item-left">${ico('cpu', 15)}<span>${esc(tr('palette.settings_models', 'Settings: Models & Features'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="settings-providers"><span class="menu-item-left">${ico('shield', 15)}<span>${esc(tr('palette.settings_providers', 'Settings: Providers'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="settings-plugins"><span class="menu-item-left">${ico('layers', 15)}<span>${esc(tr('palette.settings_plugins', 'Settings: Plugins'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="settings-appearance"><span class="menu-item-left">${ico('palette', 15)}<span>${esc(tr('palette.settings_appearance', 'Settings: Appearance'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="settings-behavior"><span class="menu-item-left">${ico('sliders', 15)}<span>${esc(tr('palette.settings_behavior', 'Settings: Chat & Behavior'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="settings-runtime"><span class="menu-item-left">${ico('settings', 15)}<span>${esc(tr('palette.settings_runtime', 'Settings: Runtime'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="models"><span class="menu-item-left">${ico('sparkles', 15)}<span>${esc(tr('palette.switch_model', 'Switch Model Profile'))}</span></span></button>
        <button type="button" class="menu-item" data-action="palette-cmd" data-cmd="workers"><span class="menu-item-left">${ico('stop', 16)}<span>${esc(tr('palette.manage_workers', 'Manage Active Workers'))}</span></span></button>
        <div class="menu-sep"></div>
        <div class="menu-section-label">${esc(tr('palette.drafts_sessions', 'DRAFTS & SESSIONS'))}</div>
        <div id="palette-sessions">${draftsHTML}${sessHTML}</div>`;
    },
    onOpen: (box) => {
      if (state.includeArchive) {
        refreshPaletteSessions().catch((err) => showToast(err.message, true));
      }
      const firstFocus = typeof box.querySelector === 'function' ? box.querySelector('#palette-search, input, select, button') : null;
      if (firstFocus && typeof firstFocus.focus === 'function') {
        firstFocus.focus();
      }
    }
  });

  AceLab.registerModal('flow-create', {
    wide: true,
    render: async (extra) => {
      const opts = extra && typeof extra === 'object' ? extra : {};
      const mode = opts.mode === 'add-nodes' ? 'add-nodes' : 'create';
      const sourceView = String(opts.sourceView || state.view || 'chat');
      const allowChatLink = mode === 'create' && sourceView === 'chat';

      if (mode === 'add-nodes') {
        const runId = String(opts.runId || state.focusedRunId || state.selectedRunId || state.currentFlowId || '').trim();
        let run = findFlowRunById(runId);
        if (runId && (!run || !Array.isArray(run.nodes))) {
          try {
            const fetched = await apiFetch(`/api/v1/flows/${encodeURIComponent(runId)}`);
            if (fetched && fetched.id) {
              state.flowsByID[fetched.id] = fetched;
              run = fetched;
            }
          } catch (err) {
            // Proceed with whatever run data is cached; submit validates run state.
          }
        }
        const parentNodeId = String(opts.parentNodeId || '').trim();
        const existingNodes = run && Array.isArray(run.nodes) ? run.nodes : [];
        const parentNode = parentNodeId ? existingNodes.find((n) => n && n.id === parentNodeId) : null;
        const seedProj = (opts.projectId !== undefined && opts.projectId !== null && String(opts.projectId).trim())
          || (parentNode && parentNode.project_id)
          || (run && run.primary_project_id)
          || '';
        const taken = new Set(existingNodes.map((n) => (n && n.id ? String(n.id).trim() : '')).filter(Boolean));
        const seedNode = createFlowBuilderNode({
          prefix: 'task',
          title: tr('flow.preset_followup_title', 'Follow-up Task'),
          kind: 'agent',
          project_id: seedProj,
          prompt_spec: '',
          depends_on: parentNodeId ? [parentNodeId] : []
        }, taken);

        flowBuilder = {
          mode: 'add-nodes',
          sourceView,
          runId,
          title: '',
          primaryProjectId: String(seedProj || '').trim(),
          nodes: [seedNode],
          jsonOverride: false,
          rawJSON: '',
          consumedChatPrompt: false
        };
        state.flowBuilder = flowBuilder;
        flowBuilderActivePreset = 'single';
        flowBuilderHasSubmitted = false;
        flowBuilderDetailsOpen = false;
        flowBuilderLastAutoJSON = '';
        syncVisualToJSON({ force: true });
        return renderFlowCreateModalHTML();
      }

      const sess = allowChatLink ? activeSessionObj() : null;
      const chatInp = allowChatLink ? el('chat-in') : null;
      const draftPrompt = allowChatLink && chatInp ? String(chatInp.value || '').trim() : '';
      const explicitProj = opts.projectId !== undefined && opts.projectId !== null ? String(opts.projectId).trim() : '';
      const primaryProjectId = allowChatLink
        ? (explicitProj || (sess && sess.primary_project_id) || (state.draft && state.draft.primary_project_id) || '')
        : (explicitProj || state.flowQuickProject || '');
      const defaultTitle = opts.title
        ? String(opts.title)
        : (allowChatLink
          ? (draftPrompt ? draftPrompt.slice(0, 60) : (sess && sess.title ? `Flow: ${sess.title}` : tr('flow.preset_default_flow_title', 'Implementation Flow')))
          : tr('flow.preset_default_flow_title', 'Implementation Flow'));
      const preset = opts.preset && FLOW_PRESETS.some((p) => p.id === opts.preset) ? opts.preset : 'single';
      const presetConsumesPrompt = preset === 'single' || preset === 'impl-verify';
      const nodes = buildPresetNodes(preset, primaryProjectId, draftPrompt);

      flowBuilder = {
        mode: 'create',
        sourceView,
        runId: '',
        title: defaultTitle,
        primaryProjectId: String(primaryProjectId || '').trim(),
        nodes,
        jsonOverride: false,
        rawJSON: '',
        consumedChatPrompt: Boolean(allowChatLink && sess && sess.id && draftPrompt && presetConsumesPrompt)
      };
      state.flowBuilder = flowBuilder;
      flowBuilderActivePreset = preset;
      flowBuilderHasSubmitted = false;
      flowBuilderDetailsOpen = false;
      flowBuilderLastAutoJSON = '';
      syncVisualToJSON({ force: true });
      return renderFlowCreateModalHTML();
    },
    onOpen: (box) => {
      syncFlowBuilderModelToDOM();
      const target = typeof box.querySelector === 'function' ? box.querySelector('#flow-create-prompt, #flow-create-title') : null;
      if (target && typeof target.focus === 'function') {
        target.focus();
      }
    }
  });

  function buildProjectEditorHTML(p, projects, extra) {
    const pid = String(p.id || '');
    const preserveDraft = extra && extra.preserveDraft && typeof extra.preserveDraft === 'object'
      ? extra.preserveDraft
      : null;
    const draftEdit = (
      preserveDraft &&
      preserveDraft.editProject &&
      typeof preserveDraft.editProject === 'object' &&
      preserveDraft.editProjectId &&
      String(preserveDraft.editProjectId) === pid
    ) ? preserveDraft.editProject : null;

    const displayName = draftEdit && typeof draftEdit.name === 'string'
      ? draftEdit.name
      : String(p.display_name || '');
    const rootPath = draftEdit && typeof draftEdit.path === 'string'
      ? draftEdit.path
      : String(p.root_path || '');
    const mono = draftEdit && typeof draftEdit.mono === 'string'
      ? draftEdit.mono
      : String(p.monogram || '');
    const tagsValue = draftEdit && typeof draftEdit.tags === 'string'
      ? draftEdit.tags
      : (Array.isArray(p.capability_tags) ? p.capability_tags.join(', ') : '');
    const pinnedValue = draftEdit && typeof draftEdit.pinned === 'string'
      ? draftEdit.pinned
      : (p.pinned_rank === null || p.pinned_rank === undefined ? '' : String(p.pinned_rank));
    const accent = draftEdit && draftEdit.accent
      ? String(draftEdit.accent)
      : String(p.accent_token || 'aqua');
    const category = draftEdit && draftEdit.category
      ? String(draftEdit.category)
      : String(p.category_glyph || 'app');

    const defaultLinks = Array.isArray(p.default_linked_project_ids)
      ? p.default_linked_project_ids.filter(Boolean)
      : [];
    const linkedSet = draftEdit && Array.isArray(draftEdit.links)
      ? new Set(draftEdit.links)
      : new Set(defaultLinks);
    const otherProjects = projects.filter((other) => other && other.id !== pid);
    const checksHTML = otherProjects.length > 0
      ? otherProjects.map((other) => `<label class="modal-check-row"><input type="checkbox" name="proj-edit-link" value="${esc(other.id)}"${linkedSet.has(other.id) ? ' checked' : ''} />${monogramHTML(other.monogram, other.accent_token)}<span>${esc(other.display_name)}</span></label>`).join('')
      : `<div class="row-sub">${esc(tr('projects.no_other_projects', 'No other projects available to link.'))}</div>`;

    const planOverride = (p.plan_swarm_review_rounds === null || p.plan_swarm_review_rounds === undefined)
      ? null
      : p.plan_swarm_review_rounds;
    const implOverride = (p.impl_swarm_review_rounds === null || p.impl_swarm_review_rounds === undefined)
      ? null
      : p.impl_swarm_review_rounds;

    const cfg = state.editingProjectConfig && state.editingProjectConfig.projectId === pid
      ? state.editingProjectConfig
      : null;
    let configMetaText = tr('projects.config_not_loaded', 'Load to inspect or edit .ace/project.toml.');
    if (cfg && cfg.loading) {
      configMetaText = tr('projects.config_loading', 'Loading config…');
    } else if (cfg && cfg.loaded) {
      const cfgHint = cfg.exists
        ? tr('projects.config_exists_hint', 'Existing .ace/project.toml loaded.')
        : tr('projects.config_missing_hint', 'No .ace/project.toml yet. Saving will create it.');
      const cfgPath = String(cfg.path || '');
      configMetaText = cfgPath ? `${cfgPath} — ${cfgHint}` : cfgHint;
    }
    let configBodyHTML = '';
    if (cfg && cfg.loaded) {
      const rawToml = draftEdit && typeof draftEdit.configToml === 'string'
        ? draftEdit.configToml
        : String(cfg.rawToml || '');
      configBodyHTML = `<textarea class="modal-input modal-textarea proj-edit-config-toml" id="proj-edit-config-toml" spellcheck="false" placeholder="${esc(tr('projects.config_placeholder', '# .ace/project.toml'))}">${esc(rawToml)}</textarea>
        <div class="btn-row">
          <button type="button" class="btn primary sm" id="proj-edit-config-save" data-action="save-project-config" data-project-id="${esc(pid)}">${ico('save', 14)}<span>${esc(tr('projects.config_save_btn', 'Save config'))}</span></button>
        </div>`;
    }
    const configErrorText = cfg && cfg.error ? String(cfg.error) : '';
    const configSectionHTML = `<div class="proj-mgr-config">
      <div class="menu-section-label">${esc(tr('projects.config_section', 'Repository config (.ace/project.toml)'))}</div>
      <div class="btn-row">
        <button type="button" class="btn ghost sm" data-action="load-project-config" data-project-id="${esc(pid)}" aria-expanded="${cfg && cfg.loaded ? 'true' : 'false'}">${ico(cfg && cfg.loaded ? 'refresh' : 'folder', 16)}<span>${esc(cfg && cfg.loaded ? tr('projects.config_reload_btn', 'Reload config') : tr('projects.config_load_btn', 'Load config'))}</span></button>
      </div>
      <div class="proj-edit-config-meta"><span class="row-sub">${esc(configMetaText)}</span></div>
      ${configBodyHTML}
      <div class="row-sub modal-error" id="proj-edit-config-error" role="alert">${esc(configErrorText)}</div>
    </div>`;

    const cancelLabel = tr('modal.cancel', tr('common.cancel', 'Cancel'));
    return `<div class="proj-mgr-editor" data-edit-project-for="${esc(pid)}">
      <div class="proj-mgr-editor-body" style="display:flex;flex-direction:column;gap:8px;padding-top:10px;border-top:1px solid var(--hairline);">
        <div class="proj-mgr-head"><strong>${esc(tr('projects.edit_title', 'Edit Project'))}</strong><span class="row-sub">(${esc(pid)})</span></div>
        <label class="row-sub" for="proj-edit-name">${esc(tr('projects.name_label', 'Display name'))}</label>
        <input type="text" class="modal-input" id="proj-edit-name" value="${esc(displayName)}" placeholder="${esc(tr('projects.name_placeholder', 'e.g. My App'))}" autocomplete="off" required />
        <label class="row-sub" for="proj-edit-path">${esc(tr('projects.path_label', 'Root path'))}</label>
        <input type="text" class="modal-input" id="proj-edit-path" value="${esc(rootPath)}" placeholder="${esc(tr('projects.path_placeholder', '/path/to/workspace/repo'))}" autocomplete="off" required />
        <div class="proj-mgr-grid">
          <div>
            <label class="row-sub" for="proj-edit-mono">${esc(tr('projects.monogram_label', 'Monogram (2–3 letters)'))}</label>
            <input type="text" class="modal-input" id="proj-edit-mono" value="${esc(mono)}" placeholder="${esc(tr('projects.mono_placeholder', 'auto-derived'))}" maxlength="3" autocomplete="off" />
          </div>
          <div>
            <label class="row-sub" for="proj-edit-pinned">${esc(tr('projects.pinned_label', 'Pinned rank (optional)'))}</label>
            <input type="number" class="modal-input" id="proj-edit-pinned" value="${esc(pinnedValue)}" placeholder="${esc(tr('projects.pinned_placeholder', 'e.g. 1'))}" step="1" inputmode="numeric" autocomplete="off" />
          </div>
          <div>
            <div class="row-sub" id="proj-edit-accent-label">${esc(tr('projects.accent_label', 'Accent color'))}</div>
            <input type="hidden" id="proj-edit-accent" value="${esc(accent)}" />
            <div class="seg-group proj-add-seg-group" role="radiogroup" aria-labelledby="proj-edit-accent-label" data-seg-for="proj-edit-accent">${projectSegButtonsHTML('proj-edit-accent', PROJECT_ACCENT_OPTIONS, accent)}</div>
          </div>
          <div>
            <div class="row-sub" id="proj-edit-category-label">${esc(tr('projects.category_label', 'Category'))}</div>
            <input type="hidden" id="proj-edit-category" value="${esc(category)}" />
            <div class="seg-group proj-add-seg-group" role="radiogroup" aria-labelledby="proj-edit-category-label" data-seg-for="proj-edit-category">${projectSegButtonsHTML('proj-edit-category', PROJECT_CATEGORY_OPTIONS, category)}</div>
          </div>
        </div>
        <label class="row-sub" for="proj-edit-tags">${esc(tr('projects.tags_label', 'Capability tags (comma-separated)'))}</label>
        <input type="text" class="modal-input" id="proj-edit-tags" value="${esc(tagsValue)}" placeholder="${esc(tr('projects.tags_placeholder', 'e.g. go, web, cli'))}" autocomplete="off" />
        <div class="menu-section-label">${esc(tr('projects.default_links_label', 'Default linked projects'))}</div>
        <div class="popover-checks-wrap">${checksHTML}</div>
        <div class="proj-add-rounds">
          <div class="menu-section-label">${esc(tr('projects.rounds.hint', 'Optional. Inherit follows global or session settings. 0 skips, -1 repeats until 0 findings.'))}</div>
          <div class="row-sub">${esc(tr('projects.rounds.plan_label', 'Plan Swarm review rounds'))}</div>
          ${renderProjectRoundsControl('plan', planOverride, {
            controlId: 'proj-edit-plan-rounds',
            customInputId: 'proj-edit-plan-rounds-custom',
            attrKey: 'data-project-edit-rounds',
            customAttrKey: 'data-project-edit-rounds-custom',
            projectId: pid
          })}
          <div class="row-sub">${esc(tr('projects.rounds.impl_label', 'Implementation Swarm review rounds'))}</div>
          ${renderProjectRoundsControl('impl', implOverride, {
            controlId: 'proj-edit-impl-rounds',
            customInputId: 'proj-edit-impl-rounds-custom',
            attrKey: 'data-project-edit-rounds',
            customAttrKey: 'data-project-edit-rounds-custom',
            projectId: pid
          })}
        </div>
        ${configSectionHTML}
        <div class="row-sub modal-error" id="proj-edit-error" role="alert"></div>
        <div class="btn-row modal-foot">
          <button type="button" class="btn ghost" data-action="toggle-project-edit" data-project-id="${esc(pid)}">${esc(cancelLabel)}</button>
          <button type="button" class="btn primary" id="proj-edit-save" data-action="save-project-edit" data-project-id="${esc(pid)}">${ico('check', 14)}<span>${esc(tr('projects.save_edit_btn', 'Save changes'))}</span></button>
        </div>
      </div>
    </div>`;
  }

  AceLab.registerModal('projects', {
    wide: true,
    render: (extra) => {
      const projects = orderedProjects();
      if (state.editingProjectLinksId && !projects.some((p) => p && p.id === state.editingProjectLinksId)) {
        state.editingProjectLinksId = null;
      }
      if (state.editingProjectId && !projects.some((p) => p && p.id === state.editingProjectId)) {
        state.editingProjectId = null;
        state.editingProjectConfig = null;
      }
      if (state.editingProjectConfig && state.editingProjectConfig.projectId !== state.editingProjectId) {
        state.editingProjectConfig = null;
      }
      const preserveLinks = new Set(
        extra && extra.preserveDraft && Array.isArray(extra.preserveDraft.defaultLinks)
          ? extra.preserveDraft.defaultLinks
          : []
      );
      const cancelLabel = tr('modal.cancel', tr('common.cancel', 'Cancel'));
      const rowsHTML = projects.length
        ? projects.map((p) => {
          const defaultLinks = Array.isArray(p.default_linked_project_ids)
            ? p.default_linked_project_ids.filter(Boolean)
            : [];
          const linksHTML = defaultLinks.length > 0
            ? `<div class="row-sub">links: ${esc(defaultLinks.join(', '))}</div>`
            : '';
          const planOverride = (p.plan_swarm_review_rounds === null || p.plan_swarm_review_rounds === undefined)
            ? null
            : p.plan_swarm_review_rounds;
          const implOverride = (p.impl_swarm_review_rounds === null || p.impl_swarm_review_rounds === undefined)
            ? null
            : p.impl_swarm_review_rounds;
          const roundsBadgeHTML = buildProjectRoundsBadgeHTML(planOverride, implOverride);
          const isEditingLinks = state.editingProjectLinksId === p.id;
          const isEditing = state.editingProjectId === p.id;
          let editLinksPanel = '';
          if (isEditingLinks) {
            const preserveEditLinks = (
              extra && extra.preserveDraft &&
              extra.preserveDraft.editLinksProjectId === p.id &&
              Array.isArray(extra.preserveDraft.editLinks)
            ) ? new Set(extra.preserveDraft.editLinks) : null;
            const linkedSet = preserveEditLinks || new Set(defaultLinks);
            const otherProjects = projects.filter((other) => other && other.id !== p.id);
            const checksHTML = otherProjects.length > 0
              ? otherProjects.map((other) => `<label class="modal-check-row"><input type="checkbox" name="proj-edit-link" value="${esc(other.id)}"${linkedSet.has(other.id) ? ' checked' : ''} />${monogramHTML(other.monogram, other.accent_token)}<span>${esc(other.display_name)}</span></label>`).join('')
              : `<div class="row-sub">${esc(tr('projects.no_other_projects', 'No other projects available to link.'))}</div>`;
            const planLabel = tr('projects.rounds.plan_label', 'Plan Swarm review rounds');
            const implLabel = tr('projects.rounds.impl_label', 'Implementation Swarm review rounds');
            editLinksPanel = `<div class="popover-checks-wrap" data-edit-links-for="${esc(p.id)}">
              <div class="menu-section-label">${esc(tr('projects.default_links_label', 'Default linked projects'))}</div>
              ${checksHTML}
              <div class="proj-rounds-edit" data-project-rounds-edit="${esc(p.id)}">
                <div class="menu-section-label">${esc(tr('projects.rounds.hint', 'Optional. Inherit follows global or session settings. 0 skips, -1 repeats until 0 findings.'))}</div>
                <div class="row-sub">${esc(planLabel)}</div>
                ${renderProjectRoundsControl('plan', planOverride, {
                  controlId: `proj-edit-plan-rounds-${p.id}`,
                  customInputId: `proj-edit-plan-rounds-${p.id}-custom`,
                  attrKey: 'data-project-edit-rounds',
                  customAttrKey: 'data-project-edit-rounds-custom',
                  projectId: p.id
                })}
                <div class="row-sub">${esc(implLabel)}</div>
                ${renderProjectRoundsControl('impl', implOverride, {
                  controlId: `proj-edit-impl-rounds-${p.id}`,
                  customInputId: `proj-edit-impl-rounds-${p.id}-custom`,
                  attrKey: 'data-project-edit-rounds',
                  customAttrKey: 'data-project-edit-rounds-custom',
                  projectId: p.id
                })}
                <div class="btn-row">
                  <button type="button" class="btn primary sm" data-action="save-project-rounds" data-project-id="${esc(p.id)}">${esc(tr('projects.rounds.save_btn', 'Save rounds'))}</button>
                </div>
              </div>
              <div class="btn-row">
                <button type="button" class="btn primary sm" data-action="save-project-links" data-project-id="${esc(p.id)}">${esc(tr('projects.save_links_btn', 'Save links'))}</button>
                <button type="button" class="btn ghost sm" data-action="toggle-project-links" data-project-id="${esc(p.id)}">${esc(cancelLabel)}</button>
              </div>
            </div>`;
          }
          return `<div class="proj-mgr-row">
            <div class="proj-mgr-meta">
              <div class="proj-mgr-head">${monogramHTML(p.monogram, p.accent_token)}<strong>${esc(p.display_name)}</strong><span class="row-sub">(${esc(p.id)})</span>${roundsBadgeHTML}</div>
              <div class="proj-mgr-path">${esc(p.root_path)}</div>
              ${linksHTML}
            </div>
            <div class="btn-row">
              <button type="button" class="btn ghost sm" data-action="toggle-project-edit" data-project-id="${esc(p.id)}" aria-expanded="${isEditing ? 'true' : 'false'}">${ico('sliders', 16)}<span>${esc(tr('projects.edit_btn', 'Edit'))}</span></button>
              <button type="button" class="btn ghost sm" data-action="toggle-project-links" data-project-id="${esc(p.id)}" aria-expanded="${isEditingLinks ? 'true' : 'false'}">${ico('link', 16)}<span>${esc(tr('projects.links_btn', 'Links'))}</span></button>
              <button type="button" class="btn soft-red sm" data-action="delete-project" data-project-id="${esc(p.id)}" data-armed="0">${ico('trash', 16)}<span>${esc(tr('projects.delete_btn', 'Delete'))}</span></button>
            </div>
          </div>${editLinksPanel}`;
        }).join('')
        : `<div class="sb-empty">${esc(tr('projects.empty', 'No projects registered yet.'))}</div>`;

      const defaultLinksSection = projects.length > 0
        ? `<div class="menu-section-label">${esc(tr('projects.default_links_label', 'Default linked projects (optional)'))}</div>
          <div class="popover-checks-wrap">${projects.map((p) => `<label class="modal-check-row"><input type="checkbox" name="proj-add-default-link" value="${esc(p.id)}"${preserveLinks.has(p.id) ? ' checked' : ''} />${monogramHTML(p.monogram, p.accent_token)}<span>${esc(p.display_name)}</span></label>`).join('')}</div>`
        : '';

      const editingProject = state.editingProjectId
        ? projects.find((p) => p && p.id === state.editingProjectId)
        : null;
      const editorHTML = editingProject ? buildProjectEditorHTML(editingProject, projects, extra) : '';

      return `<div class="modal-title" id="modal-title-heading"><span>${esc(tr('projects.manage_title', 'Manage Projects'))}</span>${modalCloseBtnHTML()}</div>
        <div class="proj-mgr-list">${rowsHTML}</div>
        ${editorHTML}
        <div class="proj-mgr-form">
          <div class="menu-section-label">${esc(tr('projects.add_title', 'Add Project'))}</div>
          <label class="row-sub" for="proj-add-name">${esc(tr('projects.name_label', 'Display name'))}</label>
          <input type="text" class="modal-input" id="proj-add-name" placeholder="${esc(tr('projects.name_placeholder', 'e.g. My App'))}" autocomplete="off" required />
          <label class="row-sub" for="proj-add-path">${esc(tr('projects.path_label', 'Root path'))}</label>
          <input type="text" class="modal-input" id="proj-add-path" placeholder="${esc(tr('projects.path_placeholder', '/path/to/workspace/repo'))}" autocomplete="off" required />
          <div class="proj-mgr-grid">
            <div>
              <label class="row-sub" for="proj-add-id">${esc(tr('projects.id_label', 'Project ID (optional)'))}</label>
              <input type="text" class="modal-input" id="proj-add-id" placeholder="${esc(tr('projects.id_placeholder', 'auto-derived'))}" autocomplete="off" />
            </div>
            <div>
              <label class="row-sub" for="proj-add-mono">${esc(tr('projects.monogram_label', 'Monogram (2–3 letters)'))}</label>
              <input type="text" class="modal-input" id="proj-add-mono" placeholder="${esc(tr('projects.mono_placeholder', 'auto-derived'))}" maxlength="3" autocomplete="off" />
            </div>
            <div>
              <div class="row-sub" id="proj-add-accent-label">${esc(tr('projects.accent_label', 'Accent color'))}</div>
              <input type="hidden" id="proj-add-accent" value="aqua" />
              <div class="seg-group proj-add-seg-group" role="radiogroup" aria-labelledby="proj-add-accent-label" data-seg-for="proj-add-accent">${projectSegButtonsHTML('proj-add-accent', PROJECT_ACCENT_OPTIONS, 'aqua')}</div>
            </div>
            <div>
              <div class="row-sub" id="proj-add-category-label">${esc(tr('projects.category_label', 'Category'))}</div>
              <input type="hidden" id="proj-add-category" value="app" />
              <div class="seg-group proj-add-seg-group" role="radiogroup" aria-labelledby="proj-add-category-label" data-seg-for="proj-add-category">${projectSegButtonsHTML('proj-add-category', PROJECT_CATEGORY_OPTIONS, 'app')}</div>
            </div>
          </div>
          ${defaultLinksSection}
          <div class="proj-add-rounds">
            <div class="menu-section-label">${esc(tr('projects.rounds.hint', 'Optional. Inherit follows global or session settings. 0 skips, -1 repeats until 0 findings.'))}</div>
            <div class="row-sub">${esc(tr('projects.rounds.plan_label', 'Plan Swarm review rounds'))}</div>
            ${renderProjectRoundsControl('plan', null, {
              controlId: 'proj-add-plan-rounds',
              customInputId: 'proj-add-plan-rounds-custom',
              attrKey: 'data-project-add-rounds',
              customAttrKey: 'data-project-add-rounds-custom'
            })}
            <div class="row-sub">${esc(tr('projects.rounds.impl_label', 'Implementation Swarm review rounds'))}</div>
            ${renderProjectRoundsControl('impl', null, {
              controlId: 'proj-add-impl-rounds',
              customInputId: 'proj-add-impl-rounds-custom',
              attrKey: 'data-project-add-rounds',
              customAttrKey: 'data-project-add-rounds-custom'
            })}
          </div>
          <div class="row-sub modal-error" id="proj-add-error" role="alert"></div>
          <div class="btn-row modal-foot">
            <button type="button" class="btn ghost" data-action="close-modal">${esc(cancelLabel)}</button>
            <button type="button" class="btn primary" id="proj-add-submit" data-action="submit-create-project">${ico('plus', 14)}<span>${esc(tr('projects.add_btn', 'Add project'))}</span></button>
          </div>
        </div>`;
    },
    onOpen: (box, extra) => {
      if (extra && extra.preserveDraft) {
        restoreProjectsModalDraft(box, extra.preserveDraft);
        const activeId = extra.preserveDraft.activeId;
        if (activeId) {
          const activeEl = el(activeId);
          if (activeEl && typeof activeEl.focus === 'function') {
            try {
              activeEl.focus();
              if (
                typeof activeEl.setSelectionRange === 'function' &&
                typeof extra.preserveDraft.selStart === 'number' &&
                typeof extra.preserveDraft.selEnd === 'number'
              ) {
                activeEl.setSelectionRange(extra.preserveDraft.selStart, extra.preserveDraft.selEnd);
              }
            } catch (err) { /* ignore detached focus */ }
          }
        }
        return;
      }
      const target = typeof box.querySelector === 'function' ? box.querySelector('#proj-add-name, input, button') : null;
      if (target && typeof target.focus === 'function') {
        target.focus();
      }
    }
  });

  async function openModal(kind, extra) {
    closeFlowPickerPopover(false);
    const openOpts = (extra && typeof extra === 'object') ? extra : {};
    const prevModalKind = state.modalKind;
    const shouldPushRoute = !openOpts.fromPopState && kind !== 'auth' && prevModalKind !== kind;
    // Ephemeral modals (lightbox, file-preview) push a throwaway history entry so
    // Back closes them while Reload never resurrects them.
    const ephemeral = typeof AceLab.isPersistedModalRoute === 'function'
      ? !AceLab.isPersistedModalRoute(kind)
      : (kind === 'lightbox' || kind === 'file-preview');
    if (!prevModalKind && document.activeElement) {
      state.modalPrevFocus = document.activeElement;
    }
    if (kind !== 'projects') {
      state.editingProjectLinksId = null;
      state.editingProjectId = null;
      state.editingProjectConfig = null;
    } else if (openOpts.editProjectId) {
      const editID = String(openOpts.editProjectId || '').trim();
      if (editID !== state.editingProjectId) {
        state.editingProjectConfig = null;
      }
      state.editingProjectId = editID || null;
      if (state.editingProjectId) state.editingProjectLinksId = null;
    } else if (!openOpts.preserveDraft) {
      state.editingProjectId = null;
      state.editingProjectConfig = null;
    }
    state.modalKind = kind;
    state.modalExtra = extra || null;
    state.stopAllToken = null;
    if (shouldPushRoute) {
      // modalKind is already assigned so route builders agree with ?modal=.
      if (typeof AceLab.pushOverlayRoute === 'function') {
        AceLab.pushOverlayRoute('modal', { modalKind: kind, ephemeral });
      } else if (typeof AceLab.syncRoute === 'function') {
        AceLab.syncRoute({ push: true, modal: kind });
      }
    }
    const seq = ++state.modalLoadSeq;
    const box = el('modal-box');
    const backdrop = el('modal-backdrop');
    if (!box || !backdrop) return;
    const spec = AceLab.modals[kind] || AceLab.modals.palette;
    if (!spec) return;
    const html = await spec.render(extra || {});
    if (seq !== state.modalLoadSeq || state.modalKind !== kind) return;
    box.classList.toggle('wide', Boolean(spec.wide));
    backdrop.classList.toggle('top-aligned', Boolean(spec.topAligned));
    box.innerHTML = html;
    backdrop.classList.add('open');
    if (typeof spec.onOpen === 'function') {
      spec.onOpen(box, extra || {});
    }
  }

  AceLab.registerActions({
    'close-modal': () => {
      closeModal();
    },
    'signin-passkey': async () => {
      const errNode = el('auth-error');
      const btn = el('auth-passkey-btn');
      if (typeof AceLab.isWebAuthnSupported !== 'function' || !AceLab.isWebAuthnSupported()) {
        const msg = tr('settings.passkeys.unavailable', 'Passkeys require HTTPS or localhost in a WebAuthn-capable browser.');
        if (errNode) errNode.textContent = msg;
        return;
      }
      if (errNode) errNode.textContent = '';
      if (btn) btn.disabled = true;
      try {
        const optsResp = await apiFetch('/api/v1/auth/passkeys/login/options', { method: 'POST', json: {} });
        const pk = optsResp && optsResp.publicKey ? optsResp.publicKey : null;
        if (!pk || !pk.challenge) {
          throw new Error('Invalid passkey login options');
        }
        const allowCredentials = Array.isArray(pk.allowCredentials)
          ? pk.allowCredentials.map((c) => Object.assign({}, c, { id: AceLab.base64URLToBytes(c.id) }))
          : undefined;
        const cred = await navigator.credentials.get({
          publicKey: {
            challenge: AceLab.base64URLToBytes(pk.challenge),
            rpId: pk.rpId,
            timeout: pk.timeout || 60000,
            userVerification: pk.userVerification || 'preferred',
            allowCredentials
          }
        });
        /** @type {any} */
        const credObj = cred;
        if (!credObj || !credObj.response) {
          throw new Error('Passkey sign-in cancelled');
        }
        const resp = credObj.response;
        await apiFetch('/api/v1/auth/passkeys/login/finish', {
          method: 'POST',
          json: {
            challenge_id: optsResp.challenge_id,
            id: credObj.id,
            rawId: AceLab.bytesToBase64URL(credObj.rawId),
            type: credObj.type || 'public-key',
            response: {
              clientDataJSON: AceLab.bytesToBase64URL(resp.clientDataJSON),
              authenticatorData: AceLab.bytesToBase64URL(resp.authenticatorData),
              signature: AceLab.bytesToBase64URL(resp.signature),
              userHandle: resp.userHandle ? AceLab.bytesToBase64URL(resp.userHandle) : ''
            }
          }
        });
        state.authRequired = false;
        closeModal({ skipHistory: true });
        await AceLab.loadBootstrap(false);
        AceLab.loadOps().catch(() => {});
        if (state.view === 'tasks' && typeof AceLab.loadTasks === 'function') {
          AceLab.loadTasks().catch(() => {});
        } else if (state.view === 'knowledge' && typeof AceLab.loadKnowledge === 'function') {
          AceLab.loadKnowledge().catch(() => {});
        } else if (state.view === 'profiles' && typeof AceLab.loadProfiles === 'function') {
          AceLab.loadProfiles().catch(() => {});
        }
        AceLab.connectWS();
      } catch (err) {
        const msg = (err && err.message) || 'Passkey sign-in failed';
        if (errNode) errNode.textContent = msg;
        showToast(msg, true);
      } finally {
        if (btn) btn.disabled = false;
      }
    },
    'submit-auth-token': () => {
      const inp = el('auth-token-in');
      const errNode = el('auth-error');
      const token = inp ? inp.value.trim() : '';
      if (!token) {
        if (errNode) errNode.textContent = tr('modal.auth_token_required', 'Access token is required.', 'アクセストークンが必要です。');
        return;
      }
      if (errNode) errNode.textContent = '';
      apiFetch('/api/v1/auth/session', {
        method: 'POST',
        json: { token }
      }).then(async () => {
        state.authRequired = false;
        closeModal({ skipHistory: true });
        await AceLab.loadBootstrap(false);
        AceLab.loadOps().catch(() => {});
        if (state.view === 'tasks' && typeof AceLab.loadTasks === 'function') {
          AceLab.loadTasks().catch(() => {});
        } else if (state.view === 'knowledge' && typeof AceLab.loadKnowledge === 'function') {
          AceLab.loadKnowledge().catch(() => {});
        } else if (state.view === 'profiles' && typeof AceLab.loadProfiles === 'function') {
          AceLab.loadProfiles().catch(() => {});
        }
        AceLab.connectWS();
      }).catch((err) => {
        const authFailMsg = err.message || tr('modal.auth_failed', 'Authentication failed', '認証に失敗しました');
        if (errNode) errNode.textContent = authFailMsg;
        showToast(authFailMsg, true);
      });
    },
    'open-flow-create': (target) => {
      const ds = (target && target.dataset) || {};
      const extra = {
        mode: 'create',
        sourceView: String(ds.sourceView || state.view || 'chat')
      };
      if (ds.projectId) extra.projectId = ds.projectId;
      if (ds.preset) extra.preset = ds.preset;
      AceLab.openModal('flow-create', extra).catch((err) => showToast(err.message, true));
    },
    'open-flow-add-node': (target) => {
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      const ds = (target && target.dataset) || {};
      const runId = String(ds.runId || state.focusedRunId || state.selectedRunId || state.currentFlowId || '').trim();
      if (!runId) {
        showToast(tr('modal.select_flow_run_first', 'Select a flow run first', '先にフロー実行を選択してください'), true);
        return;
      }
      const existingRun = findFlowRunById(runId);
      if (isFlowRunCancelled(existingRun)) {
        showToast(tr('modal.flow_cancelled', 'Cannot add nodes to a cancelled flow run', 'キャンセル済みのフロー実行にはノードを追加できません'), true);
        return;
      }
      const parentNodeId = String(ds.parentNodeId || ds.nodeId || '').trim();
      AceLab.openModal('flow-create', {
        mode: 'add-nodes',
        runId,
        parentNodeId: parentNodeId || null,
        sourceView: String(ds.sourceView || state.view || 'flow')
      }).catch((err) => showToast(err.message, true));
    },
    'flow-builder-preset': (target) => {
      if (!flowBuilder || flowBuilder.mode !== 'create') return;
      const preset = String((target && target.dataset && target.dataset.preset) || '').trim();
      if (!FLOW_PRESETS.some((p) => p.id === preset)) return;
      syncFlowBuilderDOMToModel({ skipJSONCheck: true });
      const prevFirst = flowBuilder.nodes[0];
      const presetCarriesPrompt = preset === 'single' || preset === 'impl-verify';
      const carryPrompt = (
        prevFirst &&
        prevFirst.kind === 'agent' &&
        presetCarriesPrompt
      ) ? String(prevFirst.prompt_spec || '') : '';
      if (!presetCarriesPrompt || !carryPrompt.trim()) {
        flowBuilder.consumedChatPrompt = false;
      }
      flowBuilder.nodes = buildPresetNodes(preset, flowBuilder.primaryProjectId, carryPrompt);
      flowBuilder.jsonOverride = false;
      flowBuilderActivePreset = preset;
      flowBuilderHasSubmitted = false;
      syncVisualToJSON({ force: true });
      rerenderFlowBuilderModal();
    },
    'flow-builder-open-picker': (target) => {
      openFlowBuilderPicker(target);
    },
    'flow-builder-pick-option': (target) => {
      applyFlowBuilderPickerOption(target);
    },
    'flow-builder-add-node': (target) => {
      if (!flowBuilder) return;
      syncFlowBuilderDOMToModel();
      const ds = (target && target.dataset) || {};
      const kind = VALID_FLOW_NODE_KINDS.has(String(ds.kind || '').trim()) ? String(ds.kind).trim() : 'agent';
      const nNum = flowBuilder.nodes.length + 1;
      const defaultTitle = kind === 'exec'
        ? tr('flow.preset_node_verify_n', 'Verify {n}', { n: nNum })
        : (kind === 'select'
          ? tr('flow.preset_node_select_n', 'Select {n}', { n: nNum })
          : tr('flow.preset_node_task_n', 'Task {n}', { n: nNum }));
      const lastNode = flowBuilder.nodes[flowBuilder.nodes.length - 1];
      const projId = flowBuilder.primaryProjectId || (lastNode && lastNode.project_id) || '';
      const newNode = createFlowBuilderNode({
        prefix: kind === 'exec' ? 'exec' : (kind === 'select' ? 'select' : 'node'),
        title: defaultTitle,
        kind,
        project_id: projId,
        prompt_spec: '',
        depends_on: []
      }, collectTakenNodeIds());
      flowBuilder.nodes.push(newNode);
      if (flowBuilder.mode === 'create') flowBuilderActivePreset = 'custom';
      syncVisualToJSON();
      rerenderFlowBuilderModal({ focusId: `flow-builder-title-${flowBuilder.nodes.length - 1}` });
    },
    'flow-builder-remove-node': (target) => {
      if (!flowBuilder || flowBuilder.nodes.length <= 1) return;
      syncFlowBuilderDOMToModel();
      const ds = (target && target.dataset) || {};
      let idx = -1;
      if (ds.nodeIndex !== undefined && ds.nodeIndex !== '') {
        const parsed = Number(ds.nodeIndex);
        if (Number.isInteger(parsed) && parsed >= 0 && parsed < flowBuilder.nodes.length) {
          idx = parsed;
        }
      }
      if (idx < 0 && ds.nodeId) {
        idx = flowBuilder.nodes.findIndex((n) => n && n.id === ds.nodeId);
      }
      if (idx < 0) return;
      if (idx === 0) {
        flowBuilder.consumedChatPrompt = false;
      }
      const removed = flowBuilder.nodes.splice(idx, 1)[0];
      if (removed && removed.id) {
        for (const n of flowBuilder.nodes) {
          if (Array.isArray(n.depends_on)) {
            n.depends_on = n.depends_on.filter((d) => d !== removed.id);
          }
        }
      }
      if (flowBuilder.mode === 'create') flowBuilderActivePreset = 'custom';
      syncVisualToJSON();
      rerenderFlowBuilderModal();
    },
    'flow-builder-toggle-dep': (target) => {
      if (!flowBuilder) return;
      syncFlowBuilderDOMToModel();
      const ds = (target && target.dataset) || {};
      const depId = String(ds.depId || '').trim();
      if (!depId) return;
      let idx = -1;
      if (ds.nodeIndex !== undefined && ds.nodeIndex !== '') {
        const parsed = Number(ds.nodeIndex);
        if (Number.isInteger(parsed) && parsed >= 0 && parsed < flowBuilder.nodes.length) {
          idx = parsed;
        }
      }
      if (idx < 0 && ds.nodeId) {
        idx = flowBuilder.nodes.findIndex((n) => n && n.id === ds.nodeId);
      }
      if (idx < 0) return;
      const node = flowBuilder.nodes[idx];
      if (!node || depId === node.id) return;
      const deps = Array.isArray(node.depends_on) ? node.depends_on.slice() : [];
      const pos = deps.indexOf(depId);
      if (pos >= 0) {
        deps.splice(pos, 1);
      } else {
        deps.push(depId);
      }
      node.depends_on = deps;
      if (flowBuilder.mode === 'create') flowBuilderActivePreset = 'custom';
      syncVisualToJSON();
      rerenderFlowBuilderModal();
    },
    'flow-builder-reset-json': () => {
      if (!flowBuilder) return;
      syncFlowBuilderDOMToModel({ skipJSONCheck: true });
      flowBuilder.jsonOverride = false;
      syncVisualToJSON({ force: true });
      rerenderFlowBuilderModal();
    },
    'submit-flow-create': () => {
      if (submittingFlowCreate) return;
      const errNode = el('flow-create-error');
      if (errNode) errNode.textContent = '';

      if (!flowBuilder) {
        const fallbackView = state.view || 'chat';
        flowBuilder = {
          mode: 'create',
          sourceView: fallbackView,
          runId: '',
          title: '',
          primaryProjectId: '',
          nodes: buildPresetNodes('single', '', ''),
          jsonOverride: false,
          rawJSON: '',
          consumedChatPrompt: false
        };
        state.flowBuilder = flowBuilder;
      }

      flowBuilderHasSubmitted = true;
      const isAddNodes = flowBuilder.mode === 'add-nodes';
      const allowChatLink = !isAddNodes && flowBuilder.sourceView === 'chat';
      const sess = allowChatLink ? activeSessionObj() : null;
      const { run, existingNodes, existingEdges } = getFlowBuilderExistingGraph();

      if (isAddNodes) {
        if (!flowBuilder.runId) {
          if (errNode) errNode.textContent = 'Target flow run ID is required.';
          return;
        }
        if (isFlowRunCancelled(run)) {
          if (errNode) errNode.textContent = 'Cannot add nodes to a cancelled flow run.';
          return;
        }
      }

      const rawJSONEl = el('flow-create-json');
      const domJSON = rawJSONEl ? String(rawJSONEl.value || '').trim() : '';
      const autoJSON = String(flowBuilderLastAutoJSON || '').trim();
      const useJSONOverride = Boolean(flowBuilder.jsonOverride) || (domJSON !== '' && domJSON !== autoJSON);

      let payload = null;
      if (useJSONOverride) {
        const rawText = domJSON || String(flowBuilder.rawJSON || '').trim();
        if (!rawText) {
          if (errNode) errNode.textContent = 'Advanced JSON payload cannot be empty.';
          return;
        }
        try {
          payload = JSON.parse(rawText);
        } catch (err) {
          if (errNode) errNode.textContent = `Invalid JSON: ${err.message}`;
          return;
        }
        if (!payload || typeof payload !== 'object' || Array.isArray(payload)) {
          if (errNode) errNode.textContent = 'Advanced JSON payload must be a JSON object.';
          return;
        }
        if (!isAddNodes && !String(payload.title || '').trim()) {
          if (errNode) errNode.textContent = 'Flow title is required.';
          return;
        }
        const jsonCheck = validateFlowBuilderDAGInternal(payload.nodes, existingNodes, existingEdges, payload.edges);
        if (jsonCheck.errors.length > 0) {
          if (errNode) errNode.textContent = jsonCheck.errors[0];
          return;
        }
        if (!isAddNodes) {
          if (payload.start === undefined) payload.start = true;
          if (payload.origin_session_id === undefined) {
            payload.origin_session_id = (allowChatLink && sess && sess.id) ? sess.id : null;
          }
        }
      } else {
        syncFlowBuilderDOMToModel({ skipJSONCheck: true });
        if (!isAddNodes && !String(flowBuilder.title || '').trim()) {
          if (errNode) errNode.textContent = 'Flow title is required.';
          return;
        }
        const check = validateFlowBuilderDAGInternal(flowBuilder.nodes, existingNodes, existingEdges, null);
        if (!check.ok) {
          if (errNode) errNode.textContent = check.errors[0] || 'Invalid Flow DAG configuration.';
          return;
        }
        payload = buildFlowBuilderPayload(flowBuilder);
      }

      const endpoint = isAddNodes
        ? `/api/v1/flows/${encodeURIComponent(flowBuilder.runId)}/nodes`
        : '/api/v1/flows';
      const snapMode = flowBuilder.mode;
      const snapRunId = flowBuilder.runId;
      const snapConsumedChatPrompt = Boolean(flowBuilder.consumedChatPrompt);
      const snapUsedJSON = useJSONOverride;
      const snapSessId = (allowChatLink && sess && sess.id) ? sess.id : null;
      const submitBtn = el('flow-create-submit');

      submittingFlowCreate = true;
      if (submitBtn) submitBtn.disabled = true;

      apiFetch(endpoint, { method: 'POST', json: payload }).then(async (res) => {
        submittingFlowCreate = false;
        const doneBtn = el('flow-create-submit');
        if (doneBtn) doneBtn.disabled = false;
        // Only defer the overlay pop when this submit actually navigates to another
        // route; otherwise close normally so ?modal= never lingers and the next
        // navigation still pushes.
        const willNavAfterCreate = snapMode !== 'add-nodes' && (
          state.view !== 'flow' || Boolean(snapSessId && String(state.view) === 'chat')
        );
        if (willNavAfterCreate) closeModal({ deferNav: true });
        else closeModal();
        if (snapConsumedChatPrompt && !snapUsedJSON) {
          const chatInp = el('chat-in');
          if (chatInp && chatInp.value.trim()) {
            chatInp.value = '';
            if (typeof AceLab.syncActiveComposerToState === 'function') {
              AceLab.syncActiveComposerToState();
            }
          }
        }
        if (res && res.id) {
          state.flowsByID[res.id] = res;
          state.currentFlowId = res.id;
          state.currentFlow = res;
          state.focusedRunId = res.id;
        }
        if (snapMode === 'add-nodes') {
          showToast('Nodes added to flow');
          if (typeof AceLab.refreshFlowList === 'function') {
            await AceLab.refreshFlowList();
          } else if (typeof AceLab.loadFlow === 'function' && snapRunId) {
            await AceLab.loadFlow(snapRunId);
          }
          if (state.view === 'flow' && typeof AceLab.renderFlowView === 'function') {
            AceLab.renderFlowView();
          }
          return;
        }
        showToast('Flow DAG started');
        if (typeof AceLab.loadBootstrap === 'function') {
          await AceLab.loadBootstrap(true);
        }
        if (snapSessId && state.view === 'chat') {
          if (typeof AceLab.selectSession === 'function') {
            await AceLab.selectSession(snapSessId);
          }
        } else if (res && res.id) {
          if (state.view !== 'flow' && typeof AceLab.switchView === 'function') {
            AceLab.switchView('flow');
          }
          if (typeof AceLab.refreshFlowList === 'function') {
            await AceLab.refreshFlowList();
          }
        }
      }).catch((err) => {
        submittingFlowCreate = false;
        const curBtn = el('flow-create-submit');
        if (curBtn) curBtn.disabled = false;
        const msg = (err && err.message) || (snapMode === 'add-nodes' ? 'Failed to add nodes' : 'Failed to start flow');
        const curErr = el('flow-create-error');
        if (curErr) curErr.textContent = msg;
        showToast(msg, true);
      });
    },
    'open-projects-modal': () => {
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      AceLab.openModal('projects').catch((err) => showToast(err.message, true));
    },
    'modal-seg-select': (target) => {
      const targetId = String((target && target.dataset && target.dataset.targetId) || '').trim();
      const val = String((target && target.dataset && target.dataset.val) || '').trim();
      if (!targetId || !val || (target && target.disabled)) return;
      const hiddenEl = el(targetId);
      if (hiddenEl) hiddenEl.value = val;
      syncModalSegGroup(targetId, val);
    },
    'project-rounds-seg': (target) => {
      if (!target || target.disabled) return;
      if (typeof AceLab.applySwarmReviewRoundsSegSelection === 'function') {
        AceLab.applySwarmReviewRoundsSegSelection(target);
      }
    },
    'rewind-select-turn': (target) => {
      const turn = Number((target && target.dataset && target.dataset.turn) || 0);
      if (!(turn > 0)) return;
      AceLab.openModal('rewind', { turnSeq: turn }).catch((err) => showToast(err.message, true));
    },
    'submit-create-project': () => {
      if (creatingProject) return;
      const errNode = el('proj-add-error');
      if (errNode) errNode.textContent = '';
      const nameEl = el('proj-add-name');
      const pathEl = el('proj-add-path');
      const idEl = el('proj-add-id');
      const monoEl = el('proj-add-mono');
      const accentEl = el('proj-add-accent');
      const catEl = el('proj-add-category');
      const submitBtn = el('proj-add-submit');

      const displayName = nameEl ? nameEl.value.trim() : '';
      const rootPath = pathEl ? pathEl.value.trim() : '';
      if (!displayName || !rootPath) {
        if (errNode) errNode.textContent = tr('projects.required_error', 'Display name and root path are required.');
        return;
      }

      const payload = {
        display_name: displayName,
        root_path: rootPath
      };
      const projectID = idEl ? idEl.value.trim() : '';
      if (projectID) payload.id = projectID;
      const monogram = monoEl ? monoEl.value.trim().toUpperCase() : '';
      if (monogram) payload.monogram = monogram;
      const accent = accentEl ? accentEl.value.trim() : '';
      if (accent) payload.accent_token = accent;
      const category = catEl ? catEl.value.trim() : '';
      if (category) payload.category_glyph = category;

      const defaultLinks = getCheckedModalValues('proj-add-default-link');
      if (defaultLinks.length > 0) {
        payload.default_linked_project_ids = defaultLinks;
      }

      const addPlan = readRoundsValueFromControls('proj-add-plan-rounds', 'proj-add-plan-rounds-custom');
      if (!addPlan.ok) {
        const msg = tr('settings.swarm_rounds.invalid', 'Enter -1 (unlimited) or a whole number between 0 and 50.');
        if (errNode) errNode.textContent = msg;
        showToast(msg, true);
        return;
      }
      const addImpl = readRoundsValueFromControls('proj-add-impl-rounds', 'proj-add-impl-rounds-custom');
      if (!addImpl.ok) {
        const msg = tr('settings.swarm_rounds.invalid', 'Enter -1 (unlimited) or a whole number between 0 and 50.');
        if (errNode) errNode.textContent = msg;
        showToast(msg, true);
        return;
      }
      if (addPlan.value !== null) payload.plan_swarm_review_rounds = addPlan.value;
      if (addImpl.value !== null) payload.impl_swarm_review_rounds = addImpl.value;

      creatingProject = true;
      if (submitBtn) submitBtn.disabled = true;
      apiFetch('/api/v1/projects', { method: 'POST', json: payload }).then((res) => {
        if (res && Array.isArray(res.projects)) {
          state.projects = res.projects;
        } else if (res && res.project && res.project.id) {
          state.projects = (Array.isArray(state.projects) ? state.projects : [])
            .filter((p) => p && p.id !== res.project.id)
            .concat([res.project]);
        }
        if (state.settingsPayload && state.settingsPayload.system_info) {
          state.settingsPayload.system_info.projects_count = Array.isArray(state.projects) ? state.projects.length : 0;
        }
        if (nameEl) nameEl.value = '';
        if (pathEl) pathEl.value = '';
        if (idEl) idEl.value = '';
        if (monoEl) monoEl.value = '';
        if (typeof AceLab.renderSidebar === 'function') AceLab.renderSidebar();
        if (typeof AceLab.renderHeader === 'function') AceLab.renderHeader();
        if (state.view === 'settings' && typeof AceLab.renderSettingsView === 'function') {
          AceLab.renderSettingsView();
        }
        showToast(tr('projects.added_toast', 'Project added'));
        AceLab.openModal('projects').catch((err) => showToast(err.message, true));
      }).catch((err) => {
        const msg = (err && err.message) || tr('projects.add_error', 'Failed to add project');
        if (errNode) errNode.textContent = msg;
        showToast(msg, true);
      }).finally(() => {
        creatingProject = false;
        if (submitBtn) submitBtn.disabled = false;
      });
    },
    'toggle-project-edit': (target) => {
      const projectID = target && target.dataset ? String(target.dataset.projectId || '').trim() : '';
      if (!projectID) return;
      const switching = Boolean(state.editingProjectId && state.editingProjectId !== projectID);
      const next = state.editingProjectId === projectID ? null : projectID;
      state.editingProjectId = next;
      state.editingProjectConfig = null;
      if (next) state.editingProjectLinksId = null;
      if (state.modalKind === 'projects') {
        refreshProjectsModalPreserveDraft(switching ? { dropEditDraft: true } : undefined)
          .catch((err) => showToast(err.message, true));
      } else {
        AceLab.openModal('projects').catch((err) => showToast(err.message, true));
      }
    },
    'save-project-edit': (target) => {
      const projectID = target && target.dataset ? String(target.dataset.projectId || '').trim() : '';
      if (!projectID || savingProjectEdits.has(projectID)) return;
      const errNode = el('proj-edit-error');
      if (errNode) errNode.textContent = '';
      const existing = projectByID(projectID);
      if (!existing) {
        const msg = tr('projects.edit_error', 'Failed to update project');
        if (errNode) errNode.textContent = msg;
        showToast(msg, true);
        return;
      }
      const readVal = (node, fallback) => (
        node ? String(node.value === undefined || node.value === null ? '' : node.value) : fallback
      );
      const nameEl = el('proj-edit-name');
      const pathEl = el('proj-edit-path');
      const monoEl = el('proj-edit-mono');
      const accentEl = el('proj-edit-accent');
      const catEl = el('proj-edit-category');
      const tagsEl = el('proj-edit-tags');
      const pinnedEl = el('proj-edit-pinned');

      const displayName = readVal(nameEl, existing.display_name || '').trim();
      const rootPath = readVal(pathEl, existing.root_path || '').trim();
      if (!displayName || !rootPath) {
        const msg = tr('projects.err_name_path_required', 'Display name and root path are required.');
        if (errNode) errNode.textContent = msg;
        showToast(msg, true);
        return;
      }
      const monogram = readVal(monoEl, existing.monogram || '').trim().toUpperCase();
      if (!monogram || !/^[A-Z]{2,3}$/.test(monogram) || monogram === 'GN') {
        const msg = tr('projects.err_invalid_monogram', 'Monogram must be 2–3 uppercase letters (excluding GN).');
        if (errNode) errNode.textContent = msg;
        showToast(msg, true);
        return;
      }
      const pinnedRaw = readVal(
        pinnedEl,
        existing.pinned_rank !== null && existing.pinned_rank !== undefined ? String(existing.pinned_rank) : ''
      ).trim();
      let pinnedVal = null;
      if (pinnedRaw !== '') {
        const parsedRank = /^-?\d+$/.test(pinnedRaw) ? Number(pinnedRaw) : NaN;
        if (!Number.isSafeInteger(parsedRank) || parsedRank < -2147483648 || parsedRank > 2147483647) {
          const msg = tr('projects.err_invalid_pinned', 'Pinned rank must be a whole number (e.g. 1).');
          if (errNode) errNode.textContent = msg;
          showToast(msg, true);
          return;
        }
        pinnedVal = parsedRank;
      }
      const planRes = readRoundsValueFromControls('proj-edit-plan-rounds', 'proj-edit-plan-rounds-custom');
      const implRes = readRoundsValueFromControls('proj-edit-impl-rounds', 'proj-edit-impl-rounds-custom');
      if (!planRes.ok || !implRes.ok) {
        const msg = tr('settings.swarm_rounds.invalid', 'Enter -1 (unlimited) or a whole number between 0 and 50.');
        if (errNode) errNode.textContent = msg;
        showToast(msg, true);
        return;
      }

      const accent = readVal(accentEl, existing.accent_token || 'aqua').trim() || existing.accent_token || 'aqua';
      const category = readVal(catEl, existing.category_glyph || 'app').trim() || existing.category_glyph || 'app';
      const tagsRaw = readVal(
        tagsEl,
        Array.isArray(existing.capability_tags) ? existing.capability_tags.join(', ') : ''
      );
      const capabilityTags = tagsRaw
        .split(',')
        .map((t) => t.trim())
        .filter(Boolean);
      const linked = Array.from(new Set(
        getCheckedModalValues('proj-edit-link').filter((id) => id && id !== projectID)
      ));

      const payload = {
        display_name: displayName,
        accent_token: accent,
        category_glyph: category,
        capability_tags: capabilityTags,
        pinned_rank: pinnedVal,
        default_linked_project_ids: linked,
        plan_swarm_review_rounds: planRes.value,
        impl_swarm_review_rounds: implRes.value
      };
      if (monogram) payload.monogram = monogram;
      if (rootPath !== String(existing.root_path || '').trim()) {
        payload.root_path = rootPath;
      }
      savingProjectEdits.add(projectID);
      if (target) target.disabled = true;
      apiFetch(`/api/v1/projects/${encodeURIComponent(projectID)}`, {
        method: 'PATCH',
        json: payload
      }).then((res) => {
        if (res && Array.isArray(res.projects)) {
          state.projects = res.projects;
        } else if (res && res.project && res.project.id) {
          state.projects = (Array.isArray(state.projects) ? state.projects : [])
            .map((p) => (p && p.id === res.project.id ? res.project : p));
        } else {
          state.projects = (Array.isArray(state.projects) ? state.projects : [])
            .map((p) => (p && p.id === projectID
              ? Object.assign({}, p, {
                display_name: displayName,
                monogram: monogram || p.monogram,
                root_path: rootPath,
                accent_token: accent,
                category_glyph: category,
                capability_tags: capabilityTags,
                pinned_rank: pinnedVal,
                default_linked_project_ids: linked,
                plan_swarm_review_rounds: planRes.value,
                impl_swarm_review_rounds: implRes.value
              })
              : p));
        }
        if (typeof AceLab.renderSidebar === 'function') AceLab.renderSidebar();
        if (typeof AceLab.renderHeader === 'function') AceLab.renderHeader();
        if (state.view === 'settings' && typeof AceLab.renderSettingsView === 'function') {
          AceLab.renderSettingsView();
        }
        showToast(tr('projects.saved_toast', 'Project updated'));
        if (state.editingProjectId === projectID) {
          state.editingProjectId = null;
          state.editingProjectConfig = null;
        }
        if (state.modalKind === 'projects') {
          refreshProjectsModalPreserveDraft().catch((err) => showToast(err.message, true));
        }
      }).catch((err) => {
        const code = err && err.code ? String(err.code) : '';
        let msg = '';
        if (code === 'project_busy') {
          msg = tr('projects.err_busy_root_path', 'Cannot change the root path while this project is busy (active sessions or managed worktrees).');
        } else if (code === 'monogram_conflict') {
          msg = tr('projects.err_monogram_conflict', 'That monogram is already used by another project.');
        } else {
          msg = (err && err.message) || tr('projects.edit_error', 'Failed to update project');
        }
        if (state.editingProjectId === projectID) {
          const liveErr = el('proj-edit-error');
          if (liveErr) liveErr.textContent = msg;
        }
        showToast(msg, true);
      }).finally(() => {
        savingProjectEdits.delete(projectID);
        const liveSaveBtn = el('proj-edit-save');
        const liveSaveBtnPid = liveSaveBtn && liveSaveBtn.dataset
          ? String(liveSaveBtn.dataset.projectId || '').trim()
          : '';
        if (liveSaveBtn && liveSaveBtnPid === projectID) liveSaveBtn.disabled = false;
      });
    },
    'load-project-config': (target) => {
      const projectID = target && target.dataset ? String(target.dataset.projectId || '').trim() : '';
      if (!projectID) return;
      if (state.editingProjectId !== projectID) return;
      const prev = state.editingProjectConfig && state.editingProjectConfig.projectId === projectID
        ? state.editingProjectConfig
        : null;
      if (prev && prev.loading) return;
      const reloading = Boolean(prev && prev.loaded);
      let prevToml = '';
      if (reloading) {
        const liveTomlEl = el('proj-edit-config-toml');
        prevToml = liveTomlEl
          ? String(liveTomlEl.value === undefined || liveTomlEl.value === null ? '' : liveTomlEl.value)
          : String(prev.rawToml || '');
      }
      const seq = ++projectConfigLoadSeq;
      state.editingProjectConfig = {
        projectId: projectID,
        loaded: reloading,
        loading: true,
        exists: reloading ? Boolean(prev.exists) : false,
        path: reloading ? String(prev.path || '') : '',
        rawToml: reloading ? prevToml : '',
        error: '',
        seq
      };
      if (state.modalKind === 'projects') {
        refreshProjectsModalPreserveDraft().catch(() => {});
      }
      apiFetch(`/api/v1/projects/${encodeURIComponent(projectID)}/config`, { method: 'GET' }).then((res) => {
        const cur = state.editingProjectConfig;
        if (!cur || cur.seq !== seq || cur.projectId !== projectID || state.editingProjectId !== projectID) return;
        state.editingProjectConfig = {
          projectId: projectID,
          loaded: true,
          loading: false,
          exists: Boolean(res && res.exists),
          path: String((res && res.path) || ''),
          rawToml: String((res && res.raw_toml) || ''),
          error: '',
          seq
        };
        if (state.modalKind === 'projects') {
          refreshProjectsModalPreserveDraft().catch((err) => showToast(err.message, true));
        }
      }).catch((err) => {
        const cur = state.editingProjectConfig;
        if (!cur || cur.seq !== seq || cur.projectId !== projectID || state.editingProjectId !== projectID) return;
        const msg = (err && err.message) || tr('projects.config_load_error', 'Failed to load repository config');
        state.editingProjectConfig = {
          projectId: projectID,
          loaded: reloading,
          loading: false,
          exists: reloading ? Boolean(prev.exists) : false,
          path: reloading ? String(prev.path || '') : '',
          rawToml: reloading ? prevToml : '',
          error: msg,
          seq
        };
        if (state.modalKind === 'projects') {
          refreshProjectsModalPreserveDraft().catch(() => {});
        }
        showToast(msg, true);
      });
    },
    'save-project-config': (target) => {
      const projectID = target && target.dataset ? String(target.dataset.projectId || '').trim() : '';
      if (!projectID || savingProjectConfigs.has(projectID)) return;
      const errNode = el('proj-edit-config-error');
      if (errNode) errNode.textContent = '';
      const tomlEl = el('proj-edit-config-toml');
      const rawToml = tomlEl ? String(tomlEl.value || '') : '';
      savingProjectConfigs.add(projectID);
      if (target) target.disabled = true;
      apiFetch(`/api/v1/projects/${encodeURIComponent(projectID)}/config`, {
        method: 'PUT',
        json: { raw_toml: rawToml }
      }).then((res) => {
        if (state.editingProjectConfig && state.editingProjectConfig.projectId === projectID) {
          const savedSeq = ++projectConfigLoadSeq;
          state.editingProjectConfig = {
            projectId: projectID,
            loaded: true,
            loading: false,
            exists: res && res.exists !== undefined ? Boolean(res.exists) : true,
            path: String((res && res.path) || state.editingProjectConfig.path || ''),
            rawToml: String((res && res.raw_toml !== undefined ? res.raw_toml : rawToml) || ''),
            error: '',
            seq: savedSeq
          };
        }
        showToast(tr('projects.config_saved_toast', 'Repository config saved'));
        if (state.modalKind === 'projects') {
          refreshProjectsModalPreserveDraft().catch((err) => showToast(err.message, true));
        }
      }).catch((err) => {
        const msg = (err && err.message) || tr('projects.config_error', 'Failed to update repository config');
        if (state.editingProjectConfig && state.editingProjectConfig.projectId === projectID) {
          state.editingProjectConfig.error = msg;
        }
        if (state.editingProjectId === projectID) {
          const liveErr = el('proj-edit-config-error');
          if (liveErr) liveErr.textContent = msg;
        }
        showToast(msg, true);
      }).finally(() => {
        savingProjectConfigs.delete(projectID);
        const liveSaveBtn = el('proj-edit-config-save');
        const liveSaveBtnPid = liveSaveBtn && liveSaveBtn.dataset
          ? String(liveSaveBtn.dataset.projectId || '').trim()
          : '';
        if (liveSaveBtn && liveSaveBtnPid === projectID) liveSaveBtn.disabled = false;
      });
    },
    'toggle-project-links': (target) => {
      const projectID = target && target.dataset ? String(target.dataset.projectId || '').trim() : '';
      if (!projectID) return;
      state.editingProjectLinksId = state.editingProjectLinksId === projectID ? null : projectID;
      if (state.editingProjectLinksId) {
        state.editingProjectId = null;
        state.editingProjectConfig = null;
      }
      if (state.modalKind === 'projects') {
        refreshProjectsModalPreserveDraft().catch((err) => showToast(err.message, true));
      } else {
        AceLab.openModal('projects').catch((err) => showToast(err.message, true));
      }
    },
    'save-project-links': (target) => {
      const projectID = target && target.dataset ? String(target.dataset.projectId || '').trim() : '';
      if (!projectID || savingProjectLinks.has(projectID)) return;
      const errNode = el('proj-add-error');
      if (errNode) errNode.textContent = '';

      const checked = Array.from(new Set(
        getCheckedModalValues('proj-edit-link').filter((id) => id && id !== projectID)
      ));

      savingProjectLinks.add(projectID);
      if (target) target.disabled = true;
      apiFetch(`/api/v1/projects/${encodeURIComponent(projectID)}`, {
        method: 'PATCH',
        json: { default_linked_project_ids: checked }
      }).then((res) => {
        if (res && Array.isArray(res.projects)) {
          state.projects = res.projects;
        } else if (res && res.project && res.project.id) {
          state.projects = (Array.isArray(state.projects) ? state.projects : [])
            .map((p) => (p && p.id === res.project.id ? res.project : p));
        } else {
          state.projects = (Array.isArray(state.projects) ? state.projects : [])
            .map((p) => (p && p.id === projectID ? Object.assign({}, p, { default_linked_project_ids: checked }) : p));
        }
        state.editingProjectLinksId = null;
        if (state.settingsPayload && state.settingsPayload.system_info) {
          state.settingsPayload.system_info.projects_count = Array.isArray(state.projects) ? state.projects.length : 0;
        }
        if (typeof AceLab.renderSidebar === 'function') AceLab.renderSidebar();
        if (typeof AceLab.renderHeader === 'function') AceLab.renderHeader();
        if (state.view === 'settings' && typeof AceLab.renderSettingsView === 'function') {
          AceLab.renderSettingsView();
        }
        showToast(tr('projects.links_updated_toast', 'Default links updated'));
        if (state.modalKind === 'projects') {
          refreshProjectsModalPreserveDraft().catch((err) => showToast(err.message, true));
        }
      }).catch((err) => {
        const msg = (err && err.message) || tr('projects.links_error', 'Failed to update default links');
        if (errNode) errNode.textContent = msg;
        showToast(msg, true);
      }).finally(() => {
        savingProjectLinks.delete(projectID);
        if (target) target.disabled = false;
      });
    },
    'save-project-rounds': (target) => {
      const projectID = target && target.dataset ? String(target.dataset.projectId || '').trim() : '';
      if (!projectID || savingProjectRounds.has(projectID)) return;
      const errNode = el('proj-add-error');
      if (errNode) errNode.textContent = '';
      const planSelId = `proj-edit-plan-rounds-${projectID}`;
      const implSelId = `proj-edit-impl-rounds-${projectID}`;
      const planRes = readRoundsValueFromControls(planSelId, `${planSelId}-custom`);
      const implRes = readRoundsValueFromControls(implSelId, `${implSelId}-custom`);
      if (!planRes.ok || !implRes.ok) {
        const msg = tr('settings.swarm_rounds.invalid', 'Enter -1 (unlimited) or a whole number between 0 and 50.');
        if (errNode) errNode.textContent = msg;
        showToast(msg, true);
        return;
      }
      const payload = {
        plan_swarm_review_rounds: planRes.value,
        impl_swarm_review_rounds: implRes.value
      };
      savingProjectRounds.add(projectID);
      if (target) target.disabled = true;
      apiFetch(`/api/v1/projects/${encodeURIComponent(projectID)}`, {
        method: 'PATCH',
        json: payload
      }).then((res) => {
        if (res && Array.isArray(res.projects)) {
          state.projects = res.projects;
        } else if (res && res.project && res.project.id) {
          state.projects = (Array.isArray(state.projects) ? state.projects : [])
            .map((p) => (p && p.id === res.project.id ? res.project : p));
        } else {
          state.projects = (Array.isArray(state.projects) ? state.projects : [])
            .map((p) => (p && p.id === projectID
              ? Object.assign({}, p, {
                plan_swarm_review_rounds: payload.plan_swarm_review_rounds,
                impl_swarm_review_rounds: payload.impl_swarm_review_rounds
              })
              : p));
        }
        if (typeof AceLab.renderSidebar === 'function') AceLab.renderSidebar();
        if (typeof AceLab.renderHeader === 'function') AceLab.renderHeader();
        showToast(tr('projects.rounds.saved_toast', 'Project Swarm review rounds updated'));
        if (state.modalKind === 'projects') {
          refreshProjectsModalPreserveDraft().catch((err) => showToast(err.message, true));
        }
      }).catch((err) => {
        const msg = (err && err.message) || tr('projects.rounds.error_toast', 'Failed to update project Swarm review rounds');
        if (errNode) errNode.textContent = msg;
        showToast(msg, true);
      }).finally(() => {
        savingProjectRounds.delete(projectID);
        if (target) target.disabled = false;
      });
    },
    'delete-project': (target) => {
      const projectID = target && target.dataset ? String(target.dataset.projectId || '').trim() : '';
      if (!projectID) return;
      if (target.dataset.armed !== '1') {
        target.dataset.armed = '1';
        target.innerHTML = `${ico('trash', 16)}<span>${esc(tr('projects.delete_confirm', 'Confirm?'))}</span>`;
        return;
      }
      if (deletingProjects.has(projectID)) return;
      const errNode = el('proj-add-error');
      if (errNode) errNode.textContent = '';
      const prevProj = projectByID(projectID);
      deletingProjects.add(projectID);
      target.disabled = true;
      apiFetch(`/api/v1/projects/${encodeURIComponent(projectID)}`, { method: 'DELETE' }).then((res) => {
        if (res && Array.isArray(res.projects)) {
          state.projects = res.projects;
        } else {
          state.projects = (Array.isArray(state.projects) ? state.projects : []).filter((p) => p && p.id !== projectID);
        }
        if (state.editingProjectLinksId === projectID) {
          state.editingProjectLinksId = null;
        }
        if (state.editingProjectId === projectID) {
          state.editingProjectId = null;
          state.editingProjectConfig = null;
        }
        let filterReset = false;
        if (
          state.projectFilter !== 'ALL' &&
          state.projectFilter !== 'GENERAL' &&
          (state.projectFilter === projectID ||
            (prevProj && state.projectFilter === prevProj.monogram) ||
            !state.projects.some((p) => p && (p.monogram === state.projectFilter || p.id === state.projectFilter)))
        ) {
          state.projectFilter = 'ALL';
          filterReset = true;
        }
        if (state.settingsPayload && state.settingsPayload.system_info) {
          state.settingsPayload.system_info.projects_count = Array.isArray(state.projects) ? state.projects.length : 0;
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
        showToast(tr('projects.deleted_toast', 'Project deleted'));
        if (state.modalKind === 'projects') {
          refreshProjectsModalPreserveDraft().catch((err) => showToast(err.message, true));
        }
      }).catch((err) => {
        target.dataset.armed = '0';
        target.innerHTML = `${ico('trash', 16)}<span>${esc(tr('projects.delete_btn', 'Delete'))}</span>`;
        const msg = (err && err.message) || tr('projects.delete_error', 'Failed to delete project');
        if (errNode) errNode.textContent = msg;
        showToast(msg, true);
      }).finally(() => {
        deletingProjects.delete(projectID);
        target.disabled = false;
      });
    },
    'palette-cmd': (target) => {
      const cmd = target.dataset.cmd;
      const sameView = (v) => String(state.view || '') === v;
      const closeForNav = (navRequired) => {
        if (navRequired) closeModal({ deferNav: true });
        else closeModal();
      };
      // Same-view jumps close with a plain closeModal() (async history.back()), so
      // the switchView re-activation must pass skipHash to never pushState on top.
      const navOpts = (navRequired, opts) => (
        navRequired ? opts : Object.assign({}, opts, { skipHash: true })
      );
      if (cmd === 'new') {
        closeModal();
        AceLab.openNewDropdown(el('new-session-btn'));
      } else if (cmd === 'projects') {
        AceLab.openModal('projects').catch((err) => showToast(err.message, true));
      } else if (cmd === 'files') {
        const nav = !sameView('chat');
        closeForNav(nav);
        AceLab.switchView('chat', navOpts(nav));
        if (typeof AceLab.browseSessionDir === 'function') AceLab.browseSessionDir('', state.fileRootId);
      } else if (cmd === 'new-flow') {
        AceLab.openModal('flow-create', { mode: 'create', sourceView: state.view || 'chat' }).catch((err) => showToast(err.message, true));
      } else if (cmd === 'flow') {
        const nav = !sameView('flow');
        closeForNav(nav);
        AceLab.switchView('flow', navOpts(nav));
      } else if (cmd === 'tasks') {
        const nav = !sameView('tasks');
        closeForNav(nav);
        AceLab.switchView('tasks', navOpts(nav));
      } else if (cmd === 'knowledge') {
        const nav = !sameView('knowledge');
        closeForNav(nav);
        AceLab.switchView('knowledge', navOpts(nav));
      } else if (cmd === 'profiles') {
        const nav = !sameView('profiles');
        closeForNav(nav);
        AceLab.switchView('profiles', navOpts(nav));
      } else if (cmd === 'ops') {
        const nav = !sameView('tasks');
        closeForNav(nav);
        AceLab.switchView('tasks', navOpts(nav));
      } else if (cmd === 'settings') {
        const nav = !sameView('settings');
        closeForNav(nav);
        AceLab.switchView('settings', navOpts(nav));
      } else if (cmd === 'settings-models' || cmd === 'settings-providers' || cmd === 'settings-plugins' || cmd === 'settings-behavior' || cmd === 'settings-appearance' || cmd === 'settings-runtime' || cmd === 'settings-system') {
        let sec = cmd.slice('settings-'.length);
        if (sec === 'system') sec = 'runtime';
        const curSec = String(state.routeSettingsSection || '').toLowerCase();
        const nav = !(sameView('settings') && curSec === sec);
        closeForNav(nav);
        state.settingsSection = sec;
        AceLab.switchView('settings', navOpts(nav, { section: sec }));
      } else if (cmd === 'models') {
        closeModal();
        AceLab.openModelDropdown(el('model-btn')).catch((err) => showToast(err.message, true));
      } else if (cmd === 'workers') {
        closeModal();
        AceLab.openWorkersPopover(el('top-workers-btn'));
      }
    }
  });

  Object.assign(AceLab, {
    closeModal,
    filterPaletteCommands,
    renderPaletteSessionsList,
    refreshPaletteSessions,
    refreshProjectsModalPreserveDraft,
    openModal,
    validateFlowBuilderDAG
  });
})();
