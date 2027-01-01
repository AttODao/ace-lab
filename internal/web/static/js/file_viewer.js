'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});
  const {
    state, el, esc, monogramHTML, showToast, apiFetch, activeSessionObj
  } = AceLab;

  function ico(name, size) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size) : '';
  }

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

  function renderCodeWithLines(content, lineStart, lineEnd) {
    const lines = String(content || '').replace(/\r\n/g, '\n').split('\n');
    const hiStart = Number(lineStart || 0);
    const hiEnd = Number(lineEnd || hiStart);
    const rows = lines.map((ln, idx) => {
      const num = idx + 1;
      const hi = hiStart > 0 && num >= hiStart && num <= hiEnd;
      return `<div class="fv-code-line${hi ? ' hi' : ''}" data-line="${num}"><span class="fv-lno">${num}</span><span class="fv-ltxt">${esc(ln)}</span></div>`;
    });
    return `<div class="fv-code-view">${rows.join('')}</div>`;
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
    }
  });

  Object.assign(AceLab, {
    renderFileFilterList,
    renderFileDrawer,
    browseSessionDir,
    openSessionFile,
    toggleFileDrawer,
    closeFileDrawer,
    resetFileViewerForSession
  });
})();
