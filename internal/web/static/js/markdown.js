'use strict';

(() => {
  /** @type {AceLabTypes.AceLabNamespace} */
  const AceLab = (window.AceLab = window.AceLab || /** @type {any} */ ({}));
  const { esc, showToast } = AceLab;

  function ico(name, size) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size) : '';
  }

  function currentLocale() {
    if (typeof AceLab.resolveEffectiveLocale === 'function') {
      const s = AceLab.state && AceLab.state.settings;
      return AceLab.resolveEffectiveLocale(s && s.ui_language);
    }
    return 'en';
  }

  function tr(key, en, ja) {
    if (typeof AceLab.tr === 'function') {
      const direct = AceLab.tr(key, en, ja);
      if (typeof direct === 'string' && direct && direct !== key) return direct;
    }
    if (typeof AceLab.t === 'function') {
      const val = AceLab.t(key);
      if (typeof val === 'string' && val && val !== key) return val;
    }
    return currentLocale() === 'ja' ? String(ja || en || key) : String(en || key);
  }

  /* ===== URL hardening: decode entities / strip control chars before scheme checks ===== */

  // ASCII control chars plus invisible Unicode spacing/format chars that browsers
  // ignore while parsing a URL scheme ("java\tscript:", "java\u200Bscript:").
  const HREF_STRIP_RE = /[\u0000-\u001F\u007F-\u00A0\u1680\u2000-\u200F\u2028-\u202F\u205F\u3000\uFEFF]+/g;
  // Non-global copy used for stateless rejection probes.
  const HREF_UNSAFE_CHAR_RE = /[\u0000-\u001F\u007F-\u00A0\u1680\u2000-\u200F\u2028-\u202F\u205F\u3000\uFEFF]/;
  // Final allowlist re-validation applied to the normalized, entity-decoded value.
  const SAFE_EXT_HREF_FINAL_RE = /^(?:https?:\/\/|mailto:|#|\/api\/v1\/blobs\/[0-9a-f]{64}$)/i;

  const HREF_NAMED_ENTITIES = {
    colon: ':', tab: '\t', newline: '\n', amp: '&', lt: '<', gt: '>',
    quot: '"', apos: "'", sol: '/', bsol: '\\', period: '.', percnt: '%',
    num: '#', quest: '?', equals: '=', semi: ';', nbsp: ' '
  };

  function decodeHrefEntitiesOnce(str) {
    return String(str).replace(/&(#[0-9]{1,7}|#[xX][0-9a-fA-F]{1,6}|[a-zA-Z]{2,10});?/g, (match, body) => {
      if (body.charCodeAt(0) === 35 /* # */) {
        const isHex = body.charCodeAt(1) === 120 || body.charCodeAt(1) === 88;
        const code = Number.parseInt(isHex ? body.slice(2) : body.slice(1), isHex ? 16 : 10);
        if (!Number.isFinite(code) || code < 0 || code > 0x10FFFF) return match;
        try {
          return String.fromCodePoint(code);
        } catch (err) {
          return match;
        }
      }
      const named = HREF_NAMED_ENTITIES[body.toLowerCase()];
      return named === undefined ? match : named;
    });
  }

  // Two decode passes so double-encoded payloads ("&amp;#106;avascript:") are caught.
  function decodeHrefEntities(str) {
    return decodeHrefEntitiesOnce(decodeHrefEntitiesOnce(String(str === null || str === undefined ? '' : str)));
  }

  function parseFileLinkTarget(rawURL, baseDir) {
    const trimmed = decodeHrefEntities(rawURL).replace(HREF_STRIP_RE, '').trim();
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
    // Percent-decoding the probe catches "%6Aavascript:" style obfuscation.
    let schemeProbe = pathPart;
    try {
      schemeProbe = decodeURIComponent(pathPart);
    } catch (err) {
      // Keep the raw probe when percent-decoding fails.
    }
    schemeProbe = schemeProbe.replace(HREF_STRIP_RE, '');
    if (
      /^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(pathPart) ||
      /^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(schemeProbe) ||
      pathPart.startsWith('//') ||
      !pathPart
    ) {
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

  // Strict external-link allowlist. Entities are decoded and control/invisible
  // characters are stripped BEFORE the scheme check so obfuscated payloads such as
  // "java&#x09;script:alert(1)", "&#106;avascript:alert(1)", "vbscript:..." and
  // "data:text/html,..." always return ''.
  function sanitizeExternalHref(rawURL) {
    const rawStr = String(rawURL === null || rawURL === undefined ? '' : rawURL);
    // Entity decoding happens BEFORE stripping so entity-smuggled control characters
    // ("https&#x09;://host", "java&#x09;script:alert(1)") are rejected outright instead
    // of being silently normalized into an accepted URL.
    const decoded = decodeHrefEntities(rawStr);
    if (HREF_UNSAFE_CHAR_RE.test(decoded)) return '';
    const cleaned = decoded.replace(HREF_STRIP_RE, '').trim();
    if (!cleaned) return '';
    if (HREF_UNSAFE_CHAR_RE.test(cleaned)) return '';

    // Percent-decoded probe: catches "%6Aavascript:" style obfuscation.
    let probe = cleaned;
    try {
      probe = decodeURIComponent(cleaned);
    } catch (err) {
      // Keep the raw probe when percent-decoding fails.
    }
    probe = probe.replace(HREF_STRIP_RE, '').trim();
    if (!probe) return '';

    // Any explicit scheme outside the allowlist (javascript:, vbscript:, data:, file:,
    // blob:, ...) is rejected outright.
    const scheme = /^([a-zA-Z][a-zA-Z0-9+.-]*):/.exec(probe);
    if (scheme) {
      const proto = scheme[1].toLowerCase();
      if (proto !== 'http' && proto !== 'https' && proto !== 'mailto') return '';
    }

    // Final re-validation on the normalized, entity-decoded value: only the allowlisted
    // shapes (http(s)://, mailto:, "#" anchor, internal /api/v1/blobs/<sha256> URL) may
    // leave this function.
    if (!SAFE_EXT_HREF_FINAL_RE.test(cleaned)) return '';
    return cleaned;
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
        const openTitle = tr('markdown.file_link_title', 'Open {path}', '{path} を開く').replace('{path}', fileRef.path);
        linkTokens.push(`<button type="button" class="md-file-link" data-action="open-file" data-file-path="${esc(fileRef.path)}"${lineAttrs} title="${esc(openTitle)}">${renderedLabel}</button>`);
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

  const MAX_LIST_DEPTH = 16;

  function measureIndent(line) {
    let indent = 0;
    let pos = 0;
    const len = line.length;
    while (pos < len) {
      const ch = line.charCodeAt(pos);
      if (ch === 32 /* space */) {
        indent += 1;
        pos += 1;
      } else if (ch === 9 /* tab */) {
        indent += 4 - (indent % 4);
        pos += 1;
      } else {
        break;
      }
    }
    return { indent, pos };
  }

  function isHorizontalRule(line) {
    const { pos } = measureIndent(line);
    const len = line.length;
    if (pos >= len) return false;
    const marker = line.charCodeAt(pos);
    if (marker !== 45 /* - */ && marker !== 42 /* * */ && marker !== 95 /* _ */) {
      return false;
    }
    let count = 0;
    for (let i = pos; i < len; i++) {
      const ch = line.charCodeAt(i);
      if (ch === marker) {
        count++;
      } else if (ch !== 32 && ch !== 9) {
        return false;
      }
    }
    return count >= 3;
  }

  function parseFenceLine(line) {
    const { pos } = measureIndent(line);
    const len = line.length;
    if (pos >= len) return null;
    const ch = line.charCodeAt(pos);
    if (ch !== 96 /* ` */ && ch !== 126 /* ~ */) return null;
    let end = pos;
    while (end < len && line.charCodeAt(end) === ch) end++;
    const minLen = end - pos;
    if (minLen < 3) return null;
    let langEnd = end;
    while (langEnd < len) {
      const c = line.charCodeAt(langEnd);
      const ok = (c >= 97 && c <= 122) || (c >= 65 && c <= 90) || (c >= 48 && c <= 57) ||
        c === 95 /* _ */ || c === 43 /* + */ || c === 35 /* # */ || c === 46 /* . */ || c === 45 /* - */;
      if (!ok) break;
      langEnd++;
    }
    if (langEnd - end > 24) return null;
    for (let k = langEnd; k < len; k++) {
      const c = line.charCodeAt(k);
      if (c !== 32 && c !== 9) return null;
    }
    const rawLang = line.slice(end, langEnd);
    return {
      delimCode: ch,
      minLen,
      lang: (rawLang || 'text').toLowerCase()
    };
  }

  function isFenceCloseLine(line, delimCode, minLen) {
    const { pos } = measureIndent(line);
    const len = line.length;
    if (pos >= len || line.charCodeAt(pos) !== delimCode) return false;
    let end = pos;
    while (end < len && line.charCodeAt(end) === delimCode) end++;
    if (end - pos < minLen) return false;
    for (let k = end; k < len; k++) {
      const c = line.charCodeAt(k);
      if (c !== 32 && c !== 9) return false;
    }
    return true;
  }

  function parseListMarker(line) {
    if (isHorizontalRule(line)) return null;
    const { indent, pos } = measureIndent(line);
    const len = line.length;
    if (pos >= len) return null;

    const first = line.charCodeAt(pos);

    // Unordered list marker: -, *, + followed by space or tab.
    if (first === 45 /* - */ || first === 42 /* * */ || first === 43 /* + */) {
      if (pos + 1 >= len) return null;
      const after = line.charCodeAt(pos + 1);
      if (after !== 32 && after !== 9) return null;

      let j = pos + 1;
      let contentIndent = indent + 1;
      while (j < len) {
        const ch = line.charCodeAt(j);
        if (ch === 32) {
          contentIndent += 1;
          j += 1;
        } else if (ch === 9) {
          contentIndent += 4 - (contentIndent % 4);
          j += 1;
        } else {
          break;
        }
      }
      const body = line.slice(j);
      if (
        body.length >= 4 &&
        body.charCodeAt(0) === 91 /* [ */ &&
        (body.charCodeAt(1) === 32 || body.charCodeAt(1) === 120 || body.charCodeAt(1) === 88) &&
        body.charCodeAt(2) === 93 /* ] */ &&
        (body.charCodeAt(3) === 32 || body.charCodeAt(3) === 9)
      ) {
        let t = 3;
        while (t < body.length && (body.charCodeAt(t) === 32 || body.charCodeAt(t) === 9)) t++;
        return {
          kind: 'ul',
          indent,
          contentIndent,
          start: 1,
          task: true,
          checked: body.charCodeAt(1) !== 32,
          text: body.slice(t)
        };
      }
      return {
        kind: 'ul',
        indent,
        contentIndent,
        start: 1,
        task: false,
        checked: false,
        text: body
      };
    }

    // Ordered list marker: 1..9 digits + '.' followed by space or tab.
    if (first >= 48 && first <= 57) {
      let d = pos;
      while (d < len && d - pos < 9) {
        const c = line.charCodeAt(d);
        if (c < 48 || c > 57) break;
        d++;
      }
      if (d < len && line.charCodeAt(d) === 46 /* . */ && d + 1 < len) {
        const after = line.charCodeAt(d + 1);
        if (after === 32 || after === 9) {
          let j = d + 1;
          let contentIndent = indent + (d - pos) + 1;
          while (j < len) {
            const ch = line.charCodeAt(j);
            if (ch === 32) {
              contentIndent += 1;
              j += 1;
            } else if (ch === 9) {
              contentIndent += 4 - (contentIndent % 4);
              j += 1;
            } else {
              break;
            }
          }
          const start = Number(line.slice(pos, d));
          return {
            kind: 'ol',
            indent,
            contentIndent,
            start: Number.isFinite(start) ? start : 1,
            task: false,
            checked: false,
            text: line.slice(j)
          };
        }
      }
    }

    return null;
  }

  function isBlockInterruptLine(lines, idx) {
    const line = lines[idx];
    if (parseFenceLine(line)) return true;
    if (/^#{1,6}\s+/.test(line)) return true;
    if (isHorizontalRule(line)) return true;
    if (/^\s*>\s?/.test(line)) return true;
    if (line.includes('|') && idx + 1 < lines.length && isTableSepLine(lines[idx + 1])) return true;
    return false;
  }

  /**
   * @typedef {{ type: 'text', lines: string[] } | { type: 'list', list: MarkdownListNode }} MarkdownListPart
   * @typedef {{ task: boolean, checked: boolean, indent: number, contentIndent: number, parts: MarkdownListPart[] }} MarkdownListItem
   * @typedef {{ kind: string, indent: number, start: number, hasTask: boolean, items: MarkdownListItem[] }} MarkdownListNode
   */

  /**
   * @param {{ task: boolean, checked: boolean, indent: number, contentIndent: number, text: string }} marker
   * @returns {MarkdownListItem}
   */
  function makeListItem(marker) {
    return {
      task: marker.task,
      checked: marker.checked,
      indent: marker.indent,
      contentIndent: marker.contentIndent,
      parts: [{ type: 'text', lines: [marker.text] }]
    };
  }

  function parseListBlock(lines, startIdx) {
    const first = parseListMarker(lines[startIdx]);
    if (!first) return null;

    const rootList = {
      kind: first.kind,
      indent: first.indent,
      start: first.kind === 'ol' ? first.start : 1,
      hasTask: first.task,
      items: [makeListItem(first)]
    };
    const stack = [rootList];
    let i = startIdx + 1;

    while (i < lines.length) {
      let sawBlank = false;
      let j = i;
      while (j < lines.length && lines[j].trim() === '') {
        sawBlank = true;
        j++;
      }
      if (j >= lines.length) {
        break;
      }

      const line = lines[j];
      const marker = parseListMarker(line);
      if (marker) {
        if (marker.indent < rootList.indent) {
          break;
        }
        if (marker.indent === rootList.indent && marker.kind !== rootList.kind) {
          break;
        }

        i = j;

        while (stack.length > 1 && stack[stack.length - 1].indent > marker.indent) {
          stack.pop();
        }

        const top = stack[stack.length - 1];
        if (marker.indent > top.indent) {
          if (stack.length >= MAX_LIST_DEPTH) {
            if (marker.task && top.kind === 'ul') top.hasTask = true;
            top.items.push(makeListItem(marker));
          } else {
            const parentItem = top.items[top.items.length - 1];
            const childList = {
              kind: marker.kind,
              indent: marker.indent,
              start: marker.kind === 'ol' ? marker.start : 1,
              hasTask: marker.task,
              items: [makeListItem(marker)]
            };
            parentItem.parts.push({ type: 'list', list: childList });
            stack.push(childList);
          }
        } else if (marker.indent === top.indent && marker.kind === top.kind) {
          if (marker.task) top.hasTask = true;
          top.items.push(makeListItem(marker));
        } else {
          stack.pop();
          const parentList = stack[stack.length - 1];
          const parentItem = parentList.items[parentList.items.length - 1];
          const childList = {
            kind: marker.kind,
            indent: marker.indent,
            start: marker.kind === 'ol' ? marker.start : 1,
            hasTask: marker.task,
            items: [makeListItem(marker)]
          };
          parentItem.parts.push({ type: 'list', list: childList });
          stack.push(childList);
        }

        i++;
        continue;
      }

      if (isBlockInterruptLine(lines, j)) {
        break;
      }

      const { indent, pos } = measureIndent(line);
      if (indent <= rootList.indent) {
        break;
      }

      while (stack.length > 1 && stack[stack.length - 1].indent >= indent) {
        stack.pop();
      }
      const targetList = stack[stack.length - 1];
      const targetItem = targetList.items[targetList.items.length - 1];
      const contText = line.slice(pos);
      const lastPart = targetItem.parts[targetItem.parts.length - 1];
      if (!sawBlank && lastPart && lastPart.type === 'text') {
        lastPart.lines.push(contText);
      } else {
        targetItem.parts.push({ type: 'text', lines: [contText] });
      }
      i = j + 1;
    }

    return { node: rootList, nextIdx: i };
  }

  function renderListNode(listNode, opts) {
    const itemsHTML = listNode.items.map((item) => {
      const partHTML = item.parts.map((part, idx) => {
        if (part.type === 'list') {
          return renderListNode(part.list, opts);
        }
        const inline = renderInlineMarkdown(part.lines.join(' '), opts);
        if (idx === 0) {
          return inline;
        }
        return `<div class="md-list-cont">${inline}</div>`;
      }).join('');

      if (item.task) {
        const checkMark = item.checked ? (ico('check', 14) || '✓') : '';
        return `<li class="md-task-item"><span class="md-task-box${item.checked ? ' checked' : ''}" aria-hidden="true">${checkMark}</span><div class="md-task-body">${partHTML}</div></li>`;
      }
      return `<li>${partHTML}</li>`;
    }).join('');

    if (listNode.kind === 'ol') {
      const startAttr = listNode.start !== 1 ? ` start="${listNode.start}"` : '';
      return `<ol class="md-list"${startAttr}>${itemsHTML}</ol>`;
    }
    return `<ul class="md-list${listNode.hasTask ? ' md-task-list' : ''}">${itemsHTML}</ul>`;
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
    let lastBlockKind = '';
    let safeLineIdx = 0;
    let safeOutLen = out.length;

    while (i < lines.length) {
      const line = lines[i];
      if (!line.trim()) {
        if (isStreaming && i > 0 && i < lastNonBlankIdx && lastBlockKind !== 'list') {
          safeLineIdx = i + 1;
          safeOutLen = out.length;
        }
        i++;
        continue;
      }

      // Fenced code blocks (auto-closed when streaming or truncated)
      const fence = parseFenceLine(line);
      if (fence) {
        i++;
        const buf = [];
        let closed = false;
        while (i < lines.length) {
          if (isFenceCloseLine(lines[i], fence.delimCode, fence.minLen)) {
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
        lastBlockKind = 'code';
        const streamTag = isOpenStream ? `<span class="md-code-stream-tag">streaming…</span>` : '';
        out.push(`<div class="md-code" data-ctx="code"><div class="md-code-head"><span class="md-code-lang"><span>${esc(fence.lang)}</span>${streamTag}</span><button type="button" class="md-code-copy" data-action="copy-code">${ico('copy', 16)}<span>${esc(tr('markdown.copy', 'Copy', 'コピー'))}</span></button></div><pre><code>${renderCodeLines(fence.lang, rawCode)}</code></pre></div>`);
        continue;
      }

      lastWasOpenFence = false;

      // Headings
      const heading = line.match(/^(#{1,6})\s+(.+)$/);
      if (heading) {
        const level = heading[1].length;
        out.push(`<h${level} class="md-h${level}">${renderInlineMarkdown(heading[2], opts)}</h${level}>`);
        lastBlockKind = 'heading';
        i++;
        continue;
      }

      // Horizontal rule
      if (isHorizontalRule(line)) {
        out.push('<hr class="md-hr" />');
        lastBlockKind = 'hr';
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
        lastBlockKind = 'quote';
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
        lastBlockKind = 'table';
        continue;
      }

      // Indent-aware nested Ordered / Unordered / GFM Task list
      const listBlock = parseListBlock(lines, i);
      if (listBlock) {
        out.push(renderListNode(listBlock.node, opts));
        lastBlockKind = 'list';
        i = listBlock.nextIdx;
        continue;
      }

      // Paragraph
      const pLines = [];
      while (
        i < lines.length &&
        lines[i].trim() !== '' &&
        !parseFenceLine(lines[i]) &&
        !/^#{1,6}\s/.test(lines[i]) &&
        !parseListMarker(lines[i]) &&
        !/^\s*>\s?/.test(lines[i]) &&
        !isHorizontalRule(lines[i]) &&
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
      lastBlockKind = 'para';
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
            target.innerHTML = `${ico('check', 16)}<span>${esc(tr('markdown.copied', 'Copied', 'コピー済み'))}</span>`;
            target.classList.add('copied');
            setTimeout(() => {
              target.innerHTML = `${ico('copy', 16)}<span>${esc(tr('markdown.copy', 'Copy', 'コピー'))}</span>`;
              target.classList.remove('copied');
            }, 1400);
          })
          .catch(() => showToast(tr('markdown.copy_failed', 'Copy unavailable', 'コピーできません'), true));
      } else {
        showToast(tr('markdown.clipboard_unavailable', 'Clipboard unavailable', 'クリップボードを使えません'), true);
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
