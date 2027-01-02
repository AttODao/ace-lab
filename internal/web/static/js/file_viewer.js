'use strict';

(() => {
  /** @type {AceLabTypes.AceLabNamespace} */
  const AceLab = (window.AceLab = window.AceLab || /** @type {any} */ ({}));
  const {
    state, el, esc, monogramHTML, showToast, apiFetch, activeSessionObj
  } = AceLab;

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

  // Push a history entry for drawer open/close so Back closes the drawer and
  // Reload restores ?file=<path>. Skipped when a popstate restore drives the change.
  function pushViewerRoute(opts, mode) {
    const options = opts && typeof opts === 'object' ? opts : {};
    if (options.fromPopState) return;
    const closing = mode === 'close' || mode === 'replace';
    try {
      if (closing && typeof AceLab.closeOverlayRoute === 'function') {
        AceLab.closeOverlayRoute('file', options);
        return;
      }
      if (!closing && typeof AceLab.pushOverlayRoute === 'function') {
        AceLab.pushOverlayRoute('file', options);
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

  function closeBtnHTML() {
    return `<button type="button" class="close-btn" data-action="close-files" aria-label="${esc(tr('files.close_aria', 'Close workspace files', 'ワークスペースファイルを閉じる'))}">${ico('close', 18)}</button>`;
  }

  function formatBytes(n) {
    const v = Number(n || 0);
    if (v < 1024) return `${v} B`;
    if (v < 1024 * 1024) return `${(v / 1024).toFixed(1)} KB`;
    return `${(v / (1024 * 1024)).toFixed(1)} MB`;
  }

  function fileKindBadge(entry) {
    if (entry.is_dir) return '<span class="fv-kind dir">DIR</span>';
    switch (entry.kind) {
      case 'markdown': return '<span class="fv-kind md">MD</span>';
      case 'html': return '<span class="fv-kind html">HTML</span>';
      case 'image': return '<span class="fv-kind img">IMG</span>';
      case 'pdf': return '<span class="fv-kind pdf">PDF</span>';
      default: return '<span class="fv-kind code">FILE</span>';
    }
  }

  /**
   * Slice lines `[lineStart..lineEnd]` (1-based inclusive) from file content.
   * @param {string} content
   * @param {number} lineStart
   * @param {number} lineEnd
   * @returns {string}
   */
  function extractLineRangeText(content, lineStart, lineEnd) {
    const lines = String(content || '').replace(/\r\n/g, '\n').split('\n');
    const s = Math.max(1, Math.min(lines.length, Math.floor(Number(lineStart || 1))));
    const e = Math.max(s, Math.min(lines.length, Math.floor(Number(lineEnd || s))));
    return lines.slice(s - 1, e).join('\n');
  }

  /**
   * Render code or diff lines with multi-line selection and review-pin buttons.
   * @param {string} content
   * @param {number} [lineStart]
   * @param {number} [lineEnd]
   * @param {string} [filePath]
   * @returns {string}
   */
  function renderCodeWithLines(content, lineStart, lineEnd, filePath) {
    const lines = String(content || '').replace(/\r\n/g, '\n').split('\n');
    const hiStart = Number(lineStart || 0);
    const hiEnd = Number(lineEnd || hiStart);
    const pinStart = Number(state.reviewPinSelectionStart || 0);
    const pinEnd = Number(state.reviewPinSelectionEnd || pinStart);
    const displayPath = String(filePath || (state.fileCurrent && (state.fileCurrent.rel_path || state.fileCurrent.path)) || '');
    let composerHTML = '';
    if (pinStart > 0 && displayPath) {
      const lo = Math.min(pinStart, pinEnd > 0 ? pinEnd : pinStart);
      const hi = Math.max(pinStart, pinEnd > 0 ? pinEnd : pinStart);
      const label = lo === hi
        ? tr('review_pins.pin_single_label', 'Pinning {path} L{start}', '{path} L{start} をピン留め', { path: displayPath, start: lo })
        : tr('review_pins.pin_range_label', 'Pinning {path} L{start}–L{end}', '{path} L{start}–L{end} をピン留め', { path: displayPath, start: lo, end: hi });
      composerHTML = `<div class="fv-pin-composer" id="fv-pin-composer">
        <div class="fv-pin-composer-label">${ico('pin', 14)}<span>${esc(label)}</span></div>
        <div class="fv-pin-composer-row">
          <input type="text" class="fv-pin-input" id="fv-pin-comment-in" placeholder="${esc(tr('review_pins.comment_placeholder', 'Add review comment for this pin…', 'このピンのレビューコメントを入力…'))}" aria-label="${esc(tr('review_pins.comment_aria', 'Review pin comment', 'レビューピンのコメント'))}" />
          <button type="button" class="btn soft-aqua sm" data-action="fv-pin-submit">${ico('pin', 14)}<span>${esc(tr('review_pins.add_pin', 'Add pin', 'ピン追加'))}</span></button>
          <button type="button" class="btn ghost sm" data-action="fv-pin-cancel">${esc(tr('review_pins.cancel', 'Cancel', 'キャンセル'))}</button>
        </div>
      </div>`;
    }
    const rows = lines.map((ln, idx) => {
      const num = idx + 1;
      const hi = hiStart > 0 && num >= hiStart && num <= hiEnd;
      const selLo = Math.min(pinStart, pinEnd > 0 ? pinEnd : pinStart);
      const selHi = Math.max(pinStart, pinEnd > 0 ? pinEnd : pinStart);
      const pinSel = pinStart > 0 && num >= selLo && num <= selHi;
      const pinAria = tr('review_pins.pin_line_aria', 'Pin line {line} for review comment', '行 {line} にレビューコメントをピン留め', { line: num });
      return `<div class="fv-code-line${hi ? ' hi' : ''}${pinSel ? ' pin-selected' : ''}" data-line="${num}"><button type="button" class="fv-line-pin-btn" data-action="fv-select-line" data-line="${num}" aria-label="${esc(pinAria)}" title="${esc(pinAria)}">${ico('pin', 14)}</button><span class="fv-lno">${num}</span><span class="fv-ltxt">${esc(ln)}</span></div>`;
    });
    return `${composerHTML}<div class="fv-code-view">${rows.join('')}</div>`;
  }

  /**
   * Select a 1-based inclusive line range in the active file viewer for review pinning.
   * @param {number} lineStart
   * @param {number} [lineEnd]
   * @returns {void}
   */
  function selectFileViewerLineRange(lineStart, lineEnd) {
    const s = Math.max(1, Math.floor(Number(lineStart || 0)));
    const e = Math.max(1, Math.floor(Number(lineEnd || s)));
    state.reviewPinSelectionStart = Math.min(s, e);
    state.reviewPinSelectionEnd = Math.max(s, e);
    renderFileDrawer();
    const inp = el('fv-pin-comment-in');
    if (inp && typeof inp.focus === 'function') inp.focus();
  }

  function renderFileContentHTML(file, tab, lineStart, lineEnd) {
    if (!file) return '<div class="sb-empty">No file selected.</div>';
    if (file.kind === 'markdown') {
      if (tab === 'source') {
        return renderCodeWithLines(file.content || '', lineStart, lineEnd);
      }
      const dirPart = file.rel_path && file.rel_path.includes('/')
        ? file.rel_path.slice(0, file.rel_path.lastIndexOf('/'))
        : '';
      return `<div class="fv-md-wrap"><div class="prose md-body">${AceLab.renderMarkdown(file.content || '', { baseDir: dirPart })}</div></div>`;
    }
    if (file.kind === 'html') {
      if (tab === 'source') {
        return renderCodeWithLines(file.content || '', lineStart, lineEnd);
      }
      return `<div class="fv-preview-wrap">
        <div class="fv-preview-note">Sandboxed interactive preview (isolated origin)</div>
        <iframe class="fv-iframe" sandbox="allow-scripts" src="${esc(file.preview_url)}" title="${esc(file.name)}"></iframe>
      </div>`;
    }
    if (file.kind === 'image') {
      return `<div class="fv-media-wrap"><img class="fv-img" src="${esc(file.preview_url)}" alt="${esc(file.name)}" /></div>`;
    }
    if (file.kind === 'pdf') {
      return `<div class="fv-preview-wrap"><iframe class="fv-iframe" src="${esc(file.preview_url)}" title="${esc(file.name)}"></iframe></div>`;
    }
    if (file.kind === 'code') {
      return renderCodeWithLines(file.content || '', lineStart, lineEnd);
    }
    return `<div class="fv-binary-box">
      <div class="row-title">${esc(file.name)}</div>
      <div class="row-sub">Binary file (${esc(formatBytes(file.size))} · ${esc(file.mime_type || 'application/octet-stream')})</div>
      <a class="btn primary sm" href="${esc(file.raw_url)}" target="_blank" rel="noopener noreferrer">Download</a>
    </div>`;
  }

  function buildFileListRowsHTML() {
    const q = (state.fileFilterQuery || '').trim().toLowerCase();
    const entries = (state.fileDirEntries || []).filter((e) => !q || e.name.toLowerCase().includes(q));
    const upRow = state.fileDirRel
      ? `<button type="button" class="fv-entry" data-action="fv-browse" data-rel="${esc(state.fileParentRel || '')}"><span class="fv-entry-left"><span class="fv-kind dir">..</span><span>Parent directory</span></span></button>`
      : '';
    const rowsHTML = entries.map((entry) => {
      const act = entry.is_dir ? 'fv-browse' : 'open-file';
      const attr = entry.is_dir
        ? `data-rel="${esc(entry.rel_path)}"`
        : `data-file-path="${esc(entry.path)}"`;
      const sizeStr = entry.is_dir ? '' : `<span class="fv-entry-size tabular">${esc(formatBytes(entry.size))}</span>`;
      return `<button type="button" class="fv-entry" data-action="${act}" ${attr}>
        <span class="fv-entry-left">${fileKindBadge(entry)}<span class="fv-entry-name">${esc(entry.name)}</span></span>
        ${sizeStr}
      </button>`;
    }).join('');
    return `${upRow}${rowsHTML || '<div class="sb-empty">Empty directory.</div>'}`;
  }

  function renderFileFilterList() {
    const listBody = el('fv-list-body');
    if (listBody) {
      listBody.innerHTML = buildFileListRowsHTML();
      return;
    }
    renderFileDrawer();
  }

  function renderFileDrawer() {
    const drawer = el('file-drawer');
    const resizer = el('file-drawer-resizer');
    const toggleBtn = el('files-toggle-btn');
    if (toggleBtn) {
      toggleBtn.classList.toggle('active', Boolean(state.filePanelOpen));
      if (typeof toggleBtn.setAttribute === 'function') {
        toggleBtn.setAttribute('aria-expanded', state.filePanelOpen ? 'true' : 'false');
      }
    }
    if (resizer) {
      resizer.hidden = !state.filePanelOpen;
    }
    if (!drawer) return;
    drawer.hidden = !state.filePanelOpen;
    if (!state.filePanelOpen) return;

    const sess = activeSessionObj();
    if (!sess) {
      drawer.innerHTML = `<div class="fv-head">
        <span class="fv-head-title">WORKSPACE FILES</span>
        ${closeBtnHTML()}
      </div>
      <div class="fv-body"><div class="sb-empty">Select or start a session to browse its workspace files.</div></div>`;
      return;
    }

    if (state.fileLoading) {
      drawer.innerHTML = `<div class="fv-head">
        <span class="fv-head-title">WORKSPACE FILES</span>
        ${closeBtnHTML()}
      </div>
      <div class="fv-body"><div class="sb-empty">Loading…</div></div>`;
      return;
    }

    if (state.fileError) {
      drawer.innerHTML = `<div class="fv-head">
        <span class="fv-head-title">WORKSPACE FILES</span>
        <div class="btn-row">
          <button type="button" class="btn ghost sm" data-action="fv-browse" data-rel="">Root</button>
          ${closeBtnHTML()}
        </div>
      </div>
      <div class="fv-body"><div class="event-error">${esc(state.fileError)}</div></div>`;
      return;
    }

    if (state.fileViewMode === 'file' && state.fileCurrent) {
      const f = state.fileCurrent;
      let tabsHTML = '';
      if (f.kind === 'markdown') {
        tabsHTML = `<div class="ev-tabs">
          <button type="button" class="ev-tab${state.fileTab !== 'source' ? ' active' : ''}" data-action="fv-tab" data-tab="rendered">Rendered</button>
          <button type="button" class="ev-tab${state.fileTab === 'source' ? ' active' : ''}" data-action="fv-tab" data-tab="source">Source</button>
        </div>`;
      } else if (f.kind === 'html') {
        tabsHTML = `<div class="ev-tabs">
          <button type="button" class="ev-tab${state.fileTab !== 'source' ? ' active' : ''}" data-action="fv-tab" data-tab="preview">Preview</button>
          <button type="button" class="ev-tab${state.fileTab === 'source' ? ' active' : ''}" data-action="fv-tab" data-tab="source">Source</button>
        </div>`;
      }

      const openTabURL = f.preview_url || f.raw_url;
      const openTabLink = openTabURL
        ? `<a class="btn ghost sm" href="${esc(openTabURL)}" target="_blank" rel="noopener noreferrer" title="Open in new tab">${ico('external', 16)}<span>Tab</span></a>`
        : '';
      const truncNote = f.truncated
        ? `<div class="fv-trunc-note">Showing first 2 MiB of ${esc(formatBytes(f.size))}.</div>`
        : '';

      drawer.innerHTML = `<div class="fv-head">
        <div class="fv-head-left">
          <button type="button" class="btn ghost sm" data-action="fv-back" aria-label="Back to file list">${ico('chevron-left', 14)}<span>Files</span></button>
          <span class="fv-file-name" title="${esc(f.rel_path || f.path)}">${esc(f.name)}</span>
        </div>
        <div class="btn-row">
          <button type="button" class="btn ghost sm" data-action="fv-expand" aria-label="Expand file preview">${ico('expand', 16)}<span>Wide</span></button>
          ${openTabLink}
          ${closeBtnHTML()}
        </div>
      </div>
      <div class="fv-subbar">
        <span class="fv-path-label" title="${esc(f.path)}">${esc(f.rel_path || f.path)}</span>
        <div class="btn-row">${tabsHTML}<button type="button" class="btn ghost sm" data-action="fv-copy-path">${ico('copy', 16)}<span>Copy path</span></button></div>
      </div>
      ${truncNote}
      <div class="fv-body">${renderFileContentHTML(f, state.fileTab, state.fileLineStart, state.fileLineEnd)}</div>`;

      if (state.fileLineStart > 0 && typeof drawer.querySelector === 'function') {
        const hiEl = drawer.querySelector(`.fv-code-line[data-line="${state.fileLineStart}"]`);
        if (hiEl && typeof hiEl.scrollIntoView === 'function') {
          hiEl.scrollIntoView({ block: 'center' });
        }
      }
      return;
    }

    // Directory browser view
    const roots = Array.isArray(state.fileRoots) ? state.fileRoots : [];
    const rootTabs = roots.length > 1
      ? `<div class="fv-roots">${roots.map((rt) => `<button type="button" class="ev-tab${rt.id === state.fileRootId ? ' active' : ''}" data-action="fv-root" data-root="${esc(rt.id)}">${monogramHTML(rt.monogram, rt.accent_token)} ${esc(rt.label)}</button>`).join('')}</div>`
      : '';

    const segs = state.fileDirRel ? state.fileDirRel.split('/').filter(Boolean) : [];
    const crumbs = [`<button type="button" class="fv-crumb" data-action="fv-browse" data-rel="">/</button>`];
    let acc = '';
    segs.forEach((seg) => {
      acc = acc ? `${acc}/${seg}` : seg;
      crumbs.push(`<span class="fv-crumb-sep">/</span><button type="button" class="fv-crumb" data-action="fv-browse" data-rel="${esc(acc)}">${esc(seg)}</button>`);
    });

    drawer.innerHTML = `<div class="fv-head">
      <span class="fv-head-title">WORKSPACE FILES</span>
      <div class="btn-row">
        <button type="button" class="icon-btn" data-action="fv-refresh" aria-label="Refresh files" title="Refresh">${ico('retry', 15)}</button>
        ${closeBtnHTML()}
      </div>
    </div>
    ${rootTabs}
    <div class="fv-subbar">
      <div class="fv-crumbs">${crumbs.join('')}</div>
    </div>
    <div class="fv-filter-wrap">
      <div class="search-field">
        ${ico('search', 14)}
        <input type="search" class="search-in" id="fv-filter-in" value="${esc(state.fileFilterQuery)}" placeholder="${esc(tr('files.filter_placeholder', 'Filter current directory…', '現在のディレクトリを絞り込み…'))}" aria-label="${esc(tr('files.filter_aria', 'Filter files', 'ファイルを絞り込み'))}" autocomplete="off" />
      </div>
    </div>
    <div class="fv-body fv-list" id="fv-list-body">${buildFileListRowsHTML()}</div>`;
  }

  function closeSideSessionIfOpen() {
    if (state.sideSessionOpen) {
      state.sideSessionOpen = false;
      if (typeof AceLab.renderSideSessionDrawer === 'function') {
        AceLab.renderSideSessionDrawer();
      }
    }
  }

  async function browseSessionDir(relPath, rootID) {
    const sess = activeSessionObj();
    if (!sess) {
      renderFileDrawer();
      return;
    }
    const seq = ++state.fileLoadSeq;
    closeSideSessionIfOpen();
    state.filePanelOpen = true;
    state.fileViewMode = 'tree';
    state.fileError = '';
    state.fileLoading = true;
    if (rootID !== undefined) state.fileRootId = rootID || 'worktree';
    renderFileDrawer();

    try {
      const params = new URLSearchParams();
      if (state.fileRootId) params.set('root', state.fileRootId);
      if (relPath) params.set('path', relPath);
      const data = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sess.id)}/files?${params.toString()}`);
      if (seq !== state.fileLoadSeq) return;
      state.fileLoading = false;
      state.fileRoots = Array.isArray(data.roots) ? data.roots : [];
      state.fileRootId = data.root && data.root.id ? data.root.id : state.fileRootId;
      state.fileDirRel = data.rel_path || '';
      state.fileParentRel = data.parent_rel || '';
      state.fileDirEntries = Array.isArray(data.entries) ? data.entries : [];
      renderFileDrawer();
    } catch (err) {
      if (seq !== state.fileLoadSeq) return;
      state.fileLoading = false;
      state.fileError = err.message || tr('files.list_failed', 'Failed to list files', 'ファイル一覧の取得に失敗しました');
      renderFileDrawer();
    }
  }

  async function openSessionFile(filePath, lineStart, lineEnd, opts) {
    const sess = activeSessionObj();
    if (!sess) {
      showToast(tr('files.select_session_toast', 'Select a session first to view workspace files', 'ワークスペースファイルを表示するには、先にセッションを選択してください'), true);
      return;
    }
    const seq = ++state.fileLoadSeq;
    closeSideSessionIfOpen();
    state.filePanelOpen = true;
    state.fileViewMode = 'file';
    state.fileError = '';
    state.fileLoading = true;
    state.fileLineStart = Number(lineStart || 0);
    state.fileLineEnd = Number(lineEnd || lineStart || 0);
    state.reviewPinSelectionStart = 0;
    state.reviewPinSelectionEnd = 0;
    renderFileDrawer();
    try {
      const params = new URLSearchParams();
      if (state.fileRootId) params.set('root', state.fileRootId);
      params.set('path', filePath);
      const data = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sess.id)}/file?${params.toString()}`);
      if (seq !== state.fileLoadSeq) return;
      state.fileLoading = false;
      state.fileCurrent = data;
      if (data.kind === 'markdown') {
        state.fileTab = state.fileLineStart > 0 ? 'source' : 'rendered';
      } else if (data.kind === 'html') {
        state.fileTab = state.fileLineStart > 0 ? 'source' : 'preview';
      } else {
        state.fileTab = 'source';
      }
      renderFileDrawer();
      if (data && data.path) pushViewerRoute(opts);
    } catch (err) {
      if (seq !== state.fileLoadSeq) return;
      state.fileLoading = false;
      if (opts && (opts.fromPopState || opts.fromBoot)) {
        // Deep-linked file is gone or unreadable: close the drawer, toast, and
        // strip ?file=<missing> with replaceState (never push history).
        state.filePanelOpen = false;
        state.fileCurrent = null;
        state.fileError = '';
        renderFileDrawer();
        showToast(tr('route.file_missing_toast', 'That workspace file could not be opened.', 'そのワークスペースファイルを開けませんでした。'), true);
        if (typeof AceLab.syncRoute === 'function') {
          try { AceLab.syncRoute({ replace: true }); } catch (routeErr) { /* ignore history restrictions */ }
        }
        return;
      }
      state.fileError = err.message || tr('files.open_failed', 'Failed to open file', 'ファイルを開けませんでした');
      renderFileDrawer();
    }
  }

  function toggleFileDrawer(opts) {
    state.filePanelOpen = !state.filePanelOpen;
    if (state.filePanelOpen) {
      closeSideSessionIfOpen();
      if (state.fileViewMode === 'file' && state.fileCurrent) {
        renderFileDrawer();
      } else {
        browseSessionDir(state.fileDirRel || '', state.fileRootId || 'worktree');
      }
    } else {
      renderFileDrawer();
    }
    // Opening pushes a history entry; closing pops it so Back
    // never re-opens a drawer the user closed (symmetric with closeModal).
    pushViewerRoute(opts, state.filePanelOpen ? 'open' : 'close');
  }

  function closeFileDrawer(opts) {
    if (!state.filePanelOpen) return;
    state.filePanelOpen = false;
    renderFileDrawer();
    pushViewerRoute(opts, 'close');
  }

  function resetFileViewerForSession() {
    state.fileCurrent = null;
    state.reviewPinSelectionStart = 0;
    state.reviewPinSelectionEnd = 0;
    state.fileDirRel = '';
    state.fileParentRel = '';
    state.fileDirEntries = [];
    state.fileRoots = [];
    state.fileRootId = 'worktree';
    state.fileError = '';
    state.fileFilterQuery = '';
    state.fileViewMode = 'tree';
    if (state.filePanelOpen) {
      browseSessionDir('', 'worktree');
    } else {
      renderFileDrawer();
    }
    if (typeof AceLab.syncSideSessionOnParentChange === 'function') {
      AceLab.syncSideSessionOnParentChange(state.draft ? null : state.currentSessionId);
    }
  }

  AceLab.registerModal('file-preview', {
    wide: true,
    render: () => {
      const f = state.fileCurrent;
      const modalClose = `<button type="button" class="close-btn" data-action="close-modal" aria-label="Close modal">${ico('close', 18)}</button>`;
      if (!f) {
        return `<div class="modal-title" id="modal-title-heading"><span>File Preview</span>${modalClose}</div><div class="sb-empty">No file selected.</div>`;
      }
      let tabsHTML = '';
      if (f.kind === 'markdown') {
        tabsHTML = `<div class="ev-tabs">
          <button type="button" class="ev-tab${state.fileTab !== 'source' ? ' active' : ''}" data-action="fv-modal-tab" data-tab="rendered">Rendered</button>
          <button type="button" class="ev-tab${state.fileTab === 'source' ? ' active' : ''}" data-action="fv-modal-tab" data-tab="source">Source</button>
        </div>`;
      } else if (f.kind === 'html') {
        tabsHTML = `<div class="ev-tabs">
          <button type="button" class="ev-tab${state.fileTab !== 'source' ? ' active' : ''}" data-action="fv-modal-tab" data-tab="preview">Preview</button>
          <button type="button" class="ev-tab${state.fileTab === 'source' ? ' active' : ''}" data-action="fv-modal-tab" data-tab="source">Source</button>
        </div>`;
      }
      const openTabURL = f.preview_url || f.raw_url;
      const openTabLink = openTabURL
        ? `<a class="btn soft-aqua sm" href="${esc(openTabURL)}" target="_blank" rel="noopener noreferrer">${ico('external', 16)}<span>Open in New Tab</span></a>`
        : '';
      return `<div class="modal-title" id="modal-title-heading">
        <span>${esc(f.rel_path || f.name)}</span>
        <div class="btn-row">${tabsHTML}${openTabLink}${modalClose}</div>
      </div>
      <div class="fv-modal-body">${renderFileContentHTML(f, state.fileTab, state.fileLineStart, state.fileLineEnd)}</div>`;
    }
  });

  AceLab.registerActions({
    'toggle-files': () => {
      toggleFileDrawer();
    },
    'close-files': () => {
      closeFileDrawer();
    },
    'fv-browse': (target) => {
      browseSessionDir(target.dataset.rel || '', state.fileRootId);
    },
    'fv-root': (target) => {
      browseSessionDir('', target.dataset.root || 'worktree');
    },
    'fv-refresh': () => {
      browseSessionDir(state.fileDirRel || '', state.fileRootId);
    },
    'fv-back': () => {
      const parent = state.fileCurrent && state.fileCurrent.rel_path && state.fileCurrent.rel_path.includes('/')
        ? state.fileCurrent.rel_path.slice(0, state.fileCurrent.rel_path.lastIndexOf('/'))
        : (state.fileDirRel || '');
      browseSessionDir(parent, state.fileRootId);
    },
    'open-file': (target) => {
      const fp = target.dataset.filePath;
      if (!fp) return;
      openSessionFile(fp, Number(target.dataset.lineStart || 0), Number(target.dataset.lineEnd || 0));
    },
    'fv-tab': (target) => {
      state.fileTab = target.dataset.tab || 'rendered';
      renderFileDrawer();
    },
    'fv-modal-tab': (target) => {
      state.fileTab = target.dataset.tab || 'rendered';
      AceLab.openModal('file-preview').catch((err) => showToast(err.message, true));
    },
    'fv-expand': () => {
      AceLab.openModal('file-preview').catch((err) => showToast(err.message, true));
    },
    'fv-copy-path': () => {
      const p = state.fileCurrent ? state.fileCurrent.path : '';
      if (p) AceLab.copyTextToClipboard(p, 'Copied file path');
    },
    'fv-select-line': (target, evt) => {
      const lineNum = Math.max(1, Math.floor(Number((target && target.dataset && target.dataset.line) || 0)));
      if (!lineNum) return;
      const explicitEnd = Number((target && target.dataset && target.dataset.lineEnd) || 0);
      if (explicitEnd > 0) {
        selectFileViewerLineRange(lineNum, explicitEnd);
        return;
      }
      if (evt && evt.shiftKey && state.reviewPinSelectionStart > 0) {
        selectFileViewerLineRange(state.reviewPinSelectionStart, lineNum);
        return;
      }
      selectFileViewerLineRange(lineNum, lineNum);
    },
    'fv-pin-submit': () => {
      const f = state.fileCurrent;
      const inp = el('fv-pin-comment-in');
      const comment = inp ? String(inp.value || '').trim() : '';
      if (!f || !(state.reviewPinSelectionStart > 0)) return;
      const start = Math.min(state.reviewPinSelectionStart, state.reviewPinSelectionEnd || state.reviewPinSelectionStart);
      const end = Math.max(state.reviewPinSelectionStart, state.reviewPinSelectionEnd || state.reviewPinSelectionStart);
      const filePath = String(f.rel_path || f.path || f.name || '');
      const lineText = extractLineRangeText(f.content || '', start, end);
      const res = typeof AceLab.addReviewPin === 'function'
        ? AceLab.addReviewPin({
          kind: 'diff_line',
          path: filePath,
          lineStart: start,
          lineEnd: end,
          lineText,
          comment
        })
        : { ok: false, error: 'Review pins unavailable.' };
      if (!res.ok) {
        showToast(res.error || 'Failed to add pin', true);
        return;
      }
      state.reviewPinSelectionStart = 0;
      state.reviewPinSelectionEnd = 0;
      showToast(tr('review_pins.added_toast', 'Pinned review comment ({count})', 'レビューコメントをピン留めしました ({count})', { count: (state.reviewPins || []).length }));
      renderFileDrawer();
    },
    'fv-pin-cancel': () => {
      state.reviewPinSelectionStart = 0;
      state.reviewPinSelectionEnd = 0;
      renderFileDrawer();
    }
  });

  Object.assign(AceLab, {
    renderFileFilterList,
    renderFileDrawer,
    browseSessionDir,
    openSessionFile,
    toggleFileDrawer,
    closeFileDrawer,
    resetFileViewerForSession,
    selectFileViewerLineRange
  });
})();
