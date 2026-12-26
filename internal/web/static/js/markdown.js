'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});
  const { esc, showToast } = AceLab;

  function ico(name, size) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size) : '';
  }

  function parseFileLinkTarget(rawURL, baseDir) {
    const trimmed = String(rawURL || '').replace(/[\u0000-\u001F\u007F]/g, '').trim();
    if (!trimmed) return null;

    let pathPart = trimmed;
    let hashPart = '';
    const hashIdx = trimmed.indexOf('#');
    if (hashIdx >= 0) {
      pathPart = trimmed.slice(0, hashIdx);
      hashPart = trimmed.slice(hashIdx + 1);
    }

    let lineStart = 0;
    let lineEnd = 0;
    if (hashPart) {
      const lm = hashPart.match(/^L(\d+)(?:-L?(\d+))?$/i);
      if (lm) {
        lineStart = Number(lm[1]) || 0;
        lineEnd = Number(lm[2]) || lineStart;
      }
    }

    if (/^file:\/\//i.test(pathPart)) {
      let fsPath = pathPart.replace(/^file:\/\//i, '');
      try {
        fsPath = decodeURIComponent(fsPath);
      } catch (err) {
        // Keep raw path when percent-decoding fails.
      }
      if (fsPath.startsWith('localhost/')) {
        fsPath = fsPath.slice('localhost'.length);
      }
      if (!fsPath.startsWith('/')) return null;
      return { path: fsPath, lineStart, lineEnd };
    }

    // Disallow external schemes or protocol-relative URLs or pure hash anchors.
    if (/^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(pathPart) || pathPart.startsWith('//') || !pathPart) {
      return null;
    }

    // Relative workspace file reference (e.g. docs/mock/ace-lab-v8.html or ./plan.md).
    let rel = pathPart.replace(/^\.\//, '');
    if (baseDir && !rel.startsWith('/')) {
      const cleanBase = String(baseDir).replace(/\/+$/, '');
      if (cleanBase && !rel.startsWith(cleanBase + '/')) {
        rel = `${cleanBase}/${rel}`;
      }
    }
    return { path: rel, lineStart, lineEnd };
  }

  function sanitizeExternalHref(rawURL) {
    const cleaned = String(rawURL || '').replace(/[\u0000-\u001F\u007F]/g, '').trim();
    if (/^(https?:\/\/|mailto:|#)/i.test(cleaned)) {
      return cleaned;
    }
    if (/^\/api\/v1\/blobs\/[0-9a-f]{64}$/i.test(cleaned)) {
      return cleaned;
    }
    return '';
  }

  function renderCodeLines(lang, codeText) {
    if (lang === 'diff' || lang === 'patch') {
      return String(codeText || '').split('\n').map((ln) => {
        if (ln.startsWith('+') && !ln.startsWith('+++')) {
          return `<span class="md-diff-line add">${esc(ln)}</span>`;
        }
        if (ln.startsWith('-') && !ln.startsWith('---')) {
          return `<span class="md-diff-line del">${esc(ln)}</span>`;
        }
        if (ln.startsWith('@@')) {
          return `<span class="md-diff-line hunk">${esc(ln)}</span>`;
        }
        return `<span class="md-diff-line">${esc(ln)}</span>`;
      }).join('\n');
    }
    return esc(codeText);
  }

  function applyInlineEmphasis(str) {
    let out = String(str || '');
    out = out.replace(/\*\*\*([^*]+)\*\*\*/g, '<strong><em>$1</em></strong>');
    out = out.replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>');
    out = out.replace(/\*([^*\n]+)\*/g, '<em>$1</em>');
    out = out.replace(/~~([^~\n]+)~~/g, '<del>$1</del>');
    return out;
  }

  const MAX_STREAM_MD_CACHE = 8;
  const streamMarkdownCache = new Map();

  function setStreamMarkdownCache(key, entry) {
    if (streamMarkdownCache.has(key)) {
      streamMarkdownCache.delete(key);
    } else if (streamMarkdownCache.size >= MAX_STREAM_MD_CACHE) {
      const oldestKey = streamMarkdownCache.keys().next().value;
      if (oldestKey !== undefined) {
        streamMarkdownCache.delete(oldestKey);
      }
    }
    streamMarkdownCache.set(key, entry);
  }

  // Single-pass O(L) Markdown link scanner over HTML-escaped inline text.
  // Supports single-level nested brackets in labels (e.g. [[GN] General](...)),
  // single-level balanced parentheses in URLs (e.g. Foo_(bar)), and optional
  // escaped quoted titles (&quot;...&quot; or &#39;...&#39;), with zero backtracking.
  function replaceMarkdownLinks(str, renderLink) {
    const len = str.length;
    if (len < 5) return str;
    const lastCloseBracket = str.lastIndexOf(']');
    const lastCloseParen = str.lastIndexOf(')');
    if (lastCloseBracket < 1 || lastCloseParen < lastCloseBracket + 2) return str;

    let out = '';
    let lastEmit = 0;
    let outerOpen = -1;
    let innerOpen = -1;
    let noQuot = false;
    let noApos = false;
    let nextNl = -2;
    let i = 0;

    while (i < len) {
      if (i > lastCloseParen) break;
      const ch = str.charCodeAt(i);
      if (ch === 10 /* \n */) {
        outerOpen = -1;
        innerOpen = -1;
        i++;
        continue;
      }
      if (ch === 91 /* [ */) {
        if (outerOpen === -1) {
          outerOpen = i;
        } else if (innerOpen === -1) {
          innerOpen = i;
        } else {
          outerOpen = innerOpen;
          innerOpen = i;
        }
        i++;
        continue;
      }
      if (ch === 93 /* ] */) {
        if (i + 1 < len && str.charCodeAt(i + 1) === 40 /* ( */ && i <= lastCloseBracket) {
          const labelOpen = innerOpen !== -1 ? innerOpen : outerOpen;
          if (labelOpen !== -1 && i > labelOpen + 1) {
            let p = i + 2;
            let hrefEnd = -1;
            let closeParen = -1;
            let parenOpen = false;
            let validHref = true;
            while (p < len) {
              const c = str.charCodeAt(p);
              if (c === 10 || c === 13) {
                validHref = false;
                break;
              }
              if (c === 32 || c === 9) {
                if (parenOpen) {
                  validHref = false;
                } else if (p > i + 2) {
                  hrefEnd = p;
                } else {
                  validHref = false;
                }
                break;
              }
              if (c === 40 /* ( */) {
                if (parenOpen) {
                  validHref = false;
                  break;
                }
                parenOpen = true;
                p++;
                continue;
              }
              if (c === 41 /* ) */) {
                if (parenOpen) {
                  parenOpen = false;
                  p++;
                  continue;
                }
                if (p > i + 2) {
                  hrefEnd = p;
                  closeParen = p;
                } else {
                  validHref = false;
                }
                break;
              }
              p++;
            }

            if (validHref && hrefEnd > i + 2 && closeParen === -1) {
              while (p < len && (str.charCodeAt(p) === 32 || str.charCodeAt(p) === 9)) p++;
              let quoteTok = '';
              if (!noQuot && str.startsWith('&quot;', p)) quoteTok = '&quot;';
              else if (!noApos && str.startsWith('&#39;', p)) quoteTok = '&#39;';
              if (quoteTok) {
                const qStart = p + quoteTok.length;
                const qClose = str.indexOf(quoteTok, qStart);
                if (qClose === -1) {
                  if (quoteTok === '&quot;') noQuot = true;
                  else noApos = true;
                } else {
                  if (nextNl !== -1 && nextNl < qStart) {
                    nextNl = str.indexOf('\n', qStart);
                  }
                  if (nextNl === -1 || nextNl > qClose) {
                    const afterTitle = qClose + quoteTok.length;
                    if (afterTitle < len && str.charCodeAt(afterTitle) === 41 /* ) */) {
                      closeParen = afterTitle;
                    }
                  }
                }
              }
            }

            if (validHref && hrefEnd > i + 2 && closeParen !== -1) {
              const label = str.slice(labelOpen + 1, i);
              const rawHref = str.slice(i + 2, hrefEnd);
              out += str.slice(lastEmit, labelOpen) + renderLink(label, rawHref);
              lastEmit = closeParen + 1;
              outerOpen = -1;
              innerOpen = -1;
              i = closeParen + 1;
              continue;
            }
          }
        }
        if (innerOpen !== -1) {
          innerOpen = -1;
        } else {
          outerOpen = -1;
        }
        i++;
        continue;
      }
      i++;
    }

    if (lastEmit === 0) return str;
    return out + str.slice(lastEmit);
  }

  function renderInlineMarkdown(raw, opts) {
    const baseDir = opts && opts.baseDir ? opts.baseDir : '';
    const codeTokens = [];
    const linkTokens = [];
    let s = String(raw || '').replace(/`([^`\n]+)`/g, (_, code) => {
      const idx = codeTokens.length;
      codeTokens.push(`<code class="inline-code">${esc(code)}</code>`);
      return `\u0000CODE${idx}\u0000`;
    });

    s = esc(s);

    // Markdown links: [label](target) scanned in strict linear O(L) time.
    s = replaceMarkdownLinks(s, (label, rawHref) => {
      const unescapedHref = rawHref.replace(/&amp;/g, '&');
      const renderedLabel = applyInlineEmphasis(label);
      const fileRef = parseFileLinkTarget(unescapedHref, baseDir);
      if (fileRef) {
        const lineAttrs = fileRef.lineStart > 0
          ? ` data-line-start="${fileRef.lineStart}" data-line-end="${fileRef.lineEnd || fileRef.lineStart}"`
          : '';
        const idx = linkTokens.length;
        linkTokens.push(`<button type="button" class="md-file-link" data-action="open-file" data-file-path="${esc(fileRef.path)}"${lineAttrs} title="Open ${esc(fileRef.path)}">${renderedLabel}</button>`);
        return `\u0000LINK${idx}\u0000`;
      }
      const safeExt = sanitizeExternalHref(unescapedHref);
      if (safeExt) {
        const idx = linkTokens.length;
        linkTokens.push(`<a href="${esc(safeExt)}" target="_blank" rel="noopener noreferrer">${renderedLabel}</a>`);
        return `\u0000LINK${idx}\u0000`;
      }
      return renderedLabel;
    });

    // Bare https:// autolinks (protected before emphasis regexes so * or ~ in URLs stay intact).
    s = s.replace(/(^|[\s(])(https?:\/\/(?:[^\s<()"']|\([^\s<()"']*\))+)/g, (match, pre, url) => {
      const safe = sanitizeExternalHref(url.replace(/&amp;/g, '&'));
      if (!safe) return match;
      const idx = linkTokens.length;
      linkTokens.push(`<a href="${esc(safe)}" target="_blank" rel="noopener noreferrer">${url}</a>`);
      return `${pre}\u0000LINK${idx}\u0000`;
    });

    s = applyInlineEmphasis(s);
    s = s.replace(/\u0000LINK(\d+)\u0000/g, (_, idx) => linkTokens[Number(idx)] || '');
    return s.replace(/\u0000CODE(\d+)\u0000/g, (_, idx) => codeTokens[Number(idx)] || '');
  }

  function isTableSepLine(line) {
    return /^\s*\|?\s*:?-{3,}:?\s*(\|\s*:?-{3,}:?\s*)+\|?\s*$/.test(line);
  }

  function splitTableRow(line) {
    return line.trim().replace(/^\|/, '').replace(/\|$/, '').split('|').map((c) => c.trim());
  }

  function renderMarkdown(src, options) {
    const opts = options || {};
    const isStreaming = Boolean(opts.isStreaming);
    const baseDir = opts.baseDir ? String(opts.baseDir) : '';
    const norm = String(src || '').replace(/\r\n/g, '\n');

    let basePrefixSrc = '';
    let out = [];
    let lines;
    const streamKey = isStreaming ? String(opts.streamKey || '__default__') : '';

    if (isStreaming) {
      const cached = streamMarkdownCache.get(streamKey);
      if (
        cached &&
        cached.baseDir === baseDir &&
        cached.prefixSrc.length > 0 &&
        norm.startsWith(cached.prefixSrc) &&
        norm.slice(cached.prefixSrc.length).trim() !== ''
      ) {
        basePrefixSrc = cached.prefixSrc;
        out = cached.prefixOut.slice();
        lines = norm.slice(cached.prefixSrc.length).split('\n');
        setStreamMarkdownCache(streamKey, cached);
      } else {
        lines = norm.split('\n');
      }
    } else {
      lines = norm.split('\n');
    }

    let lastNonBlankIdx = -1;
    if (isStreaming) {
      for (let k = lines.length - 1; k >= 0; k--) {
        if (lines[k].trim() !== '') {
          lastNonBlankIdx = k;
          break;
        }
      }
    }

    let i = 0;
    let lastWasOpenFence = false;
    let safeLineIdx = 0;
    let safeOutLen = out.length;

    while (i < lines.length) {
      const line = lines[i];
      if (!line.trim()) {
        if (isStreaming && i > 0 && i < lastNonBlankIdx) {
          safeLineIdx = i + 1;
          safeOutLen = out.length;
        }
        i++;
        continue;
      }

      // Fenced code blocks (auto-closed when streaming or truncated)
      const fence = line.match(/^(\s*)(`{3,}|~{3,})([a-zA-Z0-9_+#.-]{0,24})\s*$/);
      if (fence) {
        const delim = fence[2][0];
        const minLen = fence[2].length;
        const lang = (fence[3] || 'text').toLowerCase();
        i++;
        const buf = [];
        let closed = false;
        const closeRe = new RegExp(`^\\s*${delim}{${minLen},}\\s*$`);
        while (i < lines.length) {
          if (closeRe.test(lines[i])) {
            closed = true;
            i++;
            break;
          }
          buf.push(lines[i]);
          i++;
        }
        const rawCode = buf.join('\n');
        const isOpenStream = !closed && Boolean(opts.isStreaming);
        lastWasOpenFence = isOpenStream;
        const streamTag = isOpenStream ? `<span class="md-code-stream-tag">streaming…</span>` : '';
        out.push(`<div class="md-code" data-ctx="code"><div class="md-code-head"><span class="md-code-lang"><span>${esc(lang)}</span>${streamTag}</span><button type="button" class="md-code-copy" data-action="copy-code">${ico('copy', 13)}<span>Copy</span></button></div><pre><code>${renderCodeLines(lang, rawCode)}</code></pre></div>`);
        continue;
      }

      lastWasOpenFence = false;

      // Headings
      const heading = line.match(/^(#{1,6})\s+(.+)$/);
      if (heading) {
        const level = heading[1].length;
        out.push(`<h${level} class="md-h${level}">${renderInlineMarkdown(heading[2], opts)}</h${level}>`);
        i++;
        continue;
      }

      // Horizontal rule
      if (/^\s*([-*_])\s*\1\s*\1[\s\-*_]*$/.test(line)) {
        out.push('<hr class="md-hr" />');
        i++;
        continue;
      }

      // Blockquote
      if (/^\s*>\s?/.test(line)) {
        const qLines = [];
        while (i < lines.length && /^\s*>\s?/.test(lines[i])) {
          qLines.push(lines[i].replace(/^\s*>\s?/, ''));
          i++;
        }
        out.push(`<blockquote class="md-quote">${renderInlineMarkdown(qLines.join(' '), opts)}</blockquote>`);
        continue;
      }

      // GFM Pipe Table
      if (line.includes('|') && i + 1 < lines.length && isTableSepLine(lines[i + 1])) {
        const headers = splitTableRow(line);
        i += 2;
        const rows = [];
        while (i < lines.length && lines[i].includes('|') && lines[i].trim() !== '') {
          rows.push(splitTableRow(lines[i]));
          i++;
        }
        const thHTML = headers.map((h) => `<th>${renderInlineMarkdown(h, opts)}</th>`).join('');
        const trHTML = rows.map((r) => `<tr>${headers.map((_, ci) => `<td>${renderInlineMarkdown(r[ci] || '', opts)}</td>`).join('')}</tr>`).join('');
        out.push(`<div class="md-table-wrap"><table class="md-table"><thead><tr>${thHTML}</tr></thead><tbody>${trHTML}</tbody></table></div>`);
        continue;
      }

      // Unordered / GFM Task list
      if (/^\s*[-*+]\s+/.test(line)) {
        const items = [];
        let hasTask = false;
        while (i < lines.length && /^\s*[-*+]\s+/.test(lines[i])) {
          const body = lines[i].replace(/^\s*[-*+]\s+/, '');
          const tm = body.match(/^\[( |x|X)\]\s+(.*)$/);
          if (tm) {
            hasTask = true;
            const checked = tm[1].toLowerCase() === 'x';
            items.push(`<li class="md-task-item"><span class="md-task-box${checked ? ' checked' : ''}" aria-hidden="true">${checked ? (ico('check', 11) || '✓') : ''}</span><span>${renderInlineMarkdown(tm[2], opts)}</span></li>`);
          } else {
            items.push(`<li>${renderInlineMarkdown(body, opts)}</li>`);
          }
          i++;
        }
        out.push(`<ul class="md-list${hasTask ? ' md-task-list' : ''}">${items.join('')}</ul>`);
        continue;
      }

      // Ordered list
      if (/^\s*\d+\.\s+/.test(line)) {
        const items = [];
        while (i < lines.length && /^\s*\d+\.\s+/.test(lines[i])) {
          items.push(`<li>${renderInlineMarkdown(lines[i].replace(/^\s*\d+\.\s+/, ''), opts)}</li>`);
          i++;
        }
        out.push(`<ol class="md-list">${items.join('')}</ol>`);
        continue;
      }

      // Paragraph
      const pLines = [];
      while (
        i < lines.length &&
        lines[i].trim() !== '' &&
        !/^(\s*)(`{3,}|~{3,})/.test(lines[i]) &&
        !/^#{1,6}\s/.test(lines[i]) &&
        !/^\s*[-*+]\s+/.test(lines[i]) &&
        !/^\s*\d+\.\s+/.test(lines[i]) &&
        !/^\s*>\s?/.test(lines[i]) &&
        !/^\s*([-*_])\s*\1\s*\1[\s\-*_]*$/.test(lines[i]) &&
        !(lines[i].includes('|') && i + 1 < lines.length && isTableSepLine(lines[i + 1]))
      ) {
        pLines.push(lines[i]);
        i++;
      }
      if (pLines.length === 0) {
        out.push(`<p>${renderInlineMarkdown(lines[i], opts)}</p>`);
        i++;
      } else {
        out.push(`<p>${renderInlineMarkdown(pLines.join(' '), opts)}</p>`);
      }
    }

    if (isStreaming && safeLineIdx > 0) {
      setStreamMarkdownCache(streamKey, {
        baseDir,
        prefixSrc: basePrefixSrc + lines.slice(0, safeLineIdx).join('\n') + '\n',
        prefixOut: out.slice(0, safeOutLen)
      });
    }

    if (isStreaming) {
      if (out.length === 0) {
        out.push('<p><span class="stream-cursor"></span></p>');
      } else if (!lastWasOpenFence) {
        out[out.length - 1] = out[out.length - 1].replace(/(<\/(?:p|li|blockquote|h\d)>)$/, '<span class="stream-cursor"></span>$1');
      }
    }

    return out.join('');
  }

  AceLab.registerActions({
    'copy-code': (target) => {
      const box = target && typeof target.closest === 'function' ? target.closest('.md-code') : null;
      const codeNode = box && typeof box.querySelector === 'function' ? box.querySelector('code') : null;
      const text = codeNode ? codeNode.textContent : '';
      if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
        navigator.clipboard.writeText(text)
          .then(() => {
            target.innerHTML = `${ico('check', 13)}<span>Copied</span>`;
            target.classList.add('copied');
            setTimeout(() => {
              target.innerHTML = `${ico('copy', 13)}<span>Copy</span>`;
              target.classList.remove('copied');
            }, 1400);
          })
          .catch(() => showToast('Copy unavailable', true));
      } else {
        showToast('Clipboard unavailable', true);
      }
    }
  });

  Object.assign(AceLab, {
    parseFileLinkTarget,
    sanitizeExternalHref,
    replaceMarkdownLinks,
    renderCodeLines,
    renderInlineMarkdown,
    renderMarkdown
  });
})();
