'use strict';

(() => {
  /** @type {AceLabTypes.AceLabNamespace} */
  const AceLab = (window.AceLab = window.AceLab || /** @type {any} */ ({}));

  const ICON_PATHS = {
    'chat': '<path d="M2.5 3.8A1.8 1.8 0 0 1 4.3 2h7.4a1.8 1.8 0 0 1 1.8 1.8v6.1a1.8 1.8 0 0 1-1.8 1.8H6.4L3 14.2v-2.5H4.3" /><path d="M4.3 11.7A1.8 1.8 0 0 1 2.5 9.9V3.8" />',
    'flow': '<circle cx="4" cy="4" r="1.8"/><circle cx="12" cy="4" r="1.8"/><circle cx="12" cy="12" r="1.8"/><path d="M5.8 4h4.4M4 5.8v2.4A2.2 2.2 0 0 0 6.2 10.4h4"/>',
    'ops': '<path d="M1.8 8.2h2.7l1.8-4.5 3.1 8.6 1.9-4.1h2.9"/>',
    'sessions': '<path d="M2.5 4h11M2.5 8h11M2.5 12h7.5"/>',
    'search': '<circle cx="7.2" cy="7.2" r="4.7"/><path d="M10.7 10.7 14 14"/>',
    'plus': '<path d="M8 3.2v9.6M3.2 8h9.6"/>',
    'chevron-down': '<path d="m4.2 6.2 3.8 3.8 3.8-3.8"/>',
    'chevron-right': '<path d="m6.2 4.2 3.8 3.8-3.8 3.8"/>',
    'chevron-left': '<path d="m9.8 4.2-3.8 3.8 3.8 3.8"/>',
    'more': '<circle cx="3.5" cy="8" r="1.15" fill="currentColor" stroke="none"/><circle cx="8" cy="8" r="1.15" fill="currentColor" stroke="none"/><circle cx="12.5" cy="8" r="1.15" fill="currentColor" stroke="none"/>',
    'close': '<path d="M3.8 3.8 12.2 12.2M12.2 3.8 3.8 12.2" stroke-width="1.8"/>',
    'close-sm': '<path d="M4.5 4.5 11.5 11.5M11.5 4.5 4.5 11.5" stroke-width="1.8"/>',
    'arrow-down': '<path d="M8 3v10M4.2 9.2 8 13l3.8-3.8"/>',
    'paperclip': '<path d="m11.6 6.8-4.8 4.8a2.2 2.2 0 0 1-3.1-3.1l5.4-5.4a1.5 1.5 0 0 1 2.1 2.1L6 10.4a.8.8 0 0 1-1.1-1.1l4.4-4.4"/>',
    'moon': '<path d="M12.7 9.8A5.4 5.4 0 0 1 6.2 3.3a5.5 5.5 0 1 0 6.5 6.5Z"/>',
    'send': '<path d="M8 12.5V3.5M4.2 7.2 8 3.4l3.8 3.8"/>',
    'zap': '<path d="M8.8 2 3.5 9h4.1l-.4 5 5.3-7H8.4l.4-5Z"/>',
    'stop': '<rect x="4" y="4" width="8" height="8" rx="1.6" fill="currentColor" stroke="none"/>',
    'copy': '<rect x="5.5" y="5.5" width="7.8" height="7.8" rx="1.5"/><path d="M10.5 5.5V4.2A1.5 1.5 0 0 0 9 2.7H4.2A1.5 1.5 0 0 0 2.7 4.2V9a1.5 1.5 0 0 0 1.5 1.5h1.3"/>',
    'check': '<path d="m3.3 8.4 3.1 3.1 6.3-6.7"/>',
    'rewind': '<path d="M3.2 7.5A4.9 4.9 0 1 1 4.6 11"/><path d="M3.2 4v3.6h3.6"/>',
    'retry': '<path d="M12.8 7.6A4.9 4.9 0 1 1 11.3 4.2"/><path d="M12.8 3.6v3.7H9.1"/>',
    'edit': '<path d="M10.8 2.8a1.7 1.7 0 0 1 2.4 2.4L6.2 12.2l-3.2.8.8-3.2 7-7Z"/>',
    'archive': '<rect x="2.3" y="3" width="11.4" height="3" rx="1"/><path d="M3.4 6v6.2A1.3 1.3 0 0 0 4.7 13.5h6.6a1.3 1.3 0 0 0 1.3-1.3V6M6.5 9h3"/>',
    'trash': '<path d="M2.8 4.4h10.4M6 4.4V3.2a1 1 0 0 1 1-1h2a1 1 0 0 1 1 1v1.2M4.3 4.4l.6 8.3a1.3 1.3 0 0 0 1.3 1.2h3.6a1.3 1.3 0 0 0 1.3-1.2l.6-8.3"/>',
    'sparkles': '<path d="M8 2.2 9.3 6 13.2 7.3 9.3 8.6 8 12.5 6.7 8.6 2.8 7.3 6.7 6 8 2.2Z"/><path d="M12.7 11.2 13.2 12.6 14.6 13.1 13.2 13.6 12.7 15 12.2 13.6 10.8 13.1 12.2 12.6 12.7 11.2Z"/>',
    'file-text': '<path d="M4.2 2.3h5.2l2.9 2.9v8.5a1 1 0 0 1-1 1H4.2a1 1 0 0 1-1-1V3.3a1 1 0 0 1 1-1Z"/><path d="M9.3 2.3v3h3M5.5 8h5M5.5 10.8h3.5"/>',
    'file-search': '<circle cx="6.8" cy="6.8" r="3.8"/><path d="m9.6 9.6 3.5 3.5M5.2 6.8h3.2"/>',
    'folder': '<path d="M2.3 4.3a1.3 1.3 0 0 1 1.3-1.3h2.9l1.3 1.5h4.6a1.3 1.3 0 0 1 1.3 1.3v6.1a1.3 1.3 0 0 1-1.3 1.3H3.6a1.3 1.3 0 0 1-1.3-1.3V4.3Z"/>',
    'terminal': '<path d="m3 4.5 3.5 3.5L3 11.5M8 11.5h5"/>',
    'spinner': '<circle cx="8" cy="8" r="5.5" stroke-opacity="0.22"/><path d="M13.5 8A5.5 5.5 0 0 0 8 2.5"/>',
    'quote': '<path d="M3.5 6.5h3.2v3.5H4.8L3.5 12V6.5ZM9.5 6.5h3.2v3.5h-1.9L9.5 12V6.5Z"/>',
    'external': '<path d="M9.5 2.5h4v4M13.3 2.7 7.6 8.4M11.8 9.2v3a1.3 1.3 0 0 1-1.3 1.3H3.8a1.3 1.3 0 0 1-1.3-1.3V5.5a1.3 1.3 0 0 1 1.3-1.3h3"/>',
    'expand': '<path d="M9.8 2.5h3.7v3.7M13.3 2.7 9 7M6.2 13.5H2.5V9.8M2.7 13.3 7 9"/>',
    'camera': '<path d="M2.5 5.6A1.3 1.3 0 0 1 3.8 4.3h1.6l.9-1.4h3.4l.9 1.4h1.6a1.3 1.3 0 0 1 1.3 1.3v6.2a1.3 1.3 0 0 1-1.3 1.3H3.8a1.3 1.3 0 0 1-1.3-1.3V5.6Z"/><circle cx="8" cy="8.5" r="2.2"/>',
    'export': '<path d="M8 2.8v7.4M4.8 5.8 8 2.6l3.2 3.2M3 10.6v1.7A1.3 1.3 0 0 0 4.3 13.6h7.4a1.3 1.3 0 0 0 1.3-1.3v-1.7"/>',
    'link': '<path d="M6.7 9.3a3 3 0 0 0 4.2 0l1.8-1.8a3 3 0 0 0-4.2-4.2L7.4 4.4M9.3 6.7a3 3 0 0 0-4.2 0L3.3 8.5a3 3 0 0 0 4.2 4.2l1.1-1.1"/>',
    'target': '<circle cx="8" cy="8" r="5"/><circle cx="8" cy="8" r="1.5"/><path d="M8 1.5v2M8 12.5v2M1.5 8h2M12.5 8h2"/>',
    'alert': '<path d="M8 2.6 13.8 13H2.2L8 2.6Z"/><path d="M8 6.4v3.2M8 11.4h.01"/>',
    'settings': '<circle cx="8" cy="8" r="2.3"/><path d="M13.2 8a5.3 5.3 0 0 0-.1-1l1.4-1.1-1.3-2.2-1.7.6a5.1 5.1 0 0 0-1.7-1L9.5 1.6H6.5l-.3 1.7a5.1 5.1 0 0 0-1.7 1l-1.7-.6-1.3 2.2L2.9 7a5.3 5.3 0 0 0 0 2l-1.4 1.1 1.3 2.2 1.7-.6a5.1 5.1 0 0 0 1.7 1l.3 1.7h3l.3-1.7a5.1 5.1 0 0 0 1.7-1l1.7.6 1.3-2.2L13.1 9a5.3 5.3 0 0 0 .1-1Z"/>',
    'palette': '<path d="M8 2.2a5.8 5.8 0 0 0 0 11.6h1a1.5 1.5 0 0 0 1.2-2.4 1.4 1.4 0 0 1 1.1-2.2h1.3a2.4 2.4 0 0 0 2.4-2.4c0-2.6-3-4.6-7-4.6Z"/><circle cx="5.2" cy="7.2" r=".75" fill="currentColor" stroke="none"/><circle cx="7.4" cy="4.9" r=".75" fill="currentColor" stroke="none"/><circle cx="10.4" cy="5.5" r=".75" fill="currentColor" stroke="none"/>',
    'globe': '<circle cx="8" cy="8" r="5.8"/><path d="M2.4 8h11.2M8 2.2a8.8 8.8 0 0 1 2.4 5.8A8.8 8.8 0 0 1 8 13.8a8.8 8.8 0 0 1-2.4-5.8A8.8 8.8 0 0 1 8 2.2Z"/>',
    'sliders': '<path d="M2.5 4.2h1.6M6.9 4.2h6.6M2.5 8h6.6M11.9 8h1.6M2.5 11.8h2.8M8.1 11.8h5.4"/><circle cx="5.5" cy="4.2" r="1.4"/><circle cx="10.5" cy="8" r="1.4"/><circle cx="6.7" cy="11.8" r="1.4"/>',
    'bell': '<path d="M12.2 10.6H3.8l1-1.5V6.8a3.2 3.2 0 1 1 6.4 0v2.3l1 1.5Z"/><path d="M6.6 12.6a1.5 1.5 0 0 0 2.8 0"/>',
    'cpu': '<rect x="4.5" y="4.5" width="7" height="7" rx="1.2"/><rect x="6.7" y="6.7" width="2.6" height="2.6" rx=".4"/><path d="M6.4 2.2v2.3M9.6 2.2v2.3M6.4 11.5v2.3M9.6 11.5v2.3M2.2 6.4h2.3M2.2 9.6h2.3M11.5 6.4h2.3M11.5 9.6h2.3"/>',
    'sun': '<circle cx="8" cy="8" r="2.7"/><path d="M8 2v1.6M8 12.4V14M2 8h1.6M12.4 8H14M3.8 3.8l1.1 1.1M11.1 11.1l1.1 1.1M12.2 3.8l-1.1 1.1M4.9 11.1l-1.1 1.1"/>',
    'volume': '<path d="M2.5 6.3h2.4l3.1-2.6v8.6L4.9 9.7H2.5a.7.7 0 0 1-.7-.7V7a.7.7 0 0 1 .7-.7Z"/><path d="M10.7 5.7a3.3 3.3 0 0 1 0 4.6M12.6 4a5.6 5.6 0 0 1 0 8"/>',
    'dock-bottom': '<rect x="2" y="2.5" width="12" height="11" rx="1.6"/><path d="M2 9.5h12"/>',
    'dock-right': '<rect x="2" y="2.5" width="12" height="11" rx="1.6"/><path d="M9.5 2.5v11"/>',
    'git-branch': '<circle cx="4.5" cy="3.8" r="1.6"/><circle cx="11.5" cy="5.5" r="1.6"/><circle cx="4.5" cy="12.2" r="1.6"/><path d="M4.5 5.4v5.2M11.5 7.1a4 4 0 0 1-4 3.5H4.5"/>',
    'clock': '<circle cx="8" cy="8" r="5.6"/><path d="M8 4.8V8l2.4 1.6"/>',
    'book': '<path d="M8 4.4C7.3 3.3 6.3 2.8 5 2.8H2.2v9.2H5c1.3 0 2.3.5 3 1.6"/><path d="M8 4.4c.7-1.1 1.7-1.6 3-1.6h2.8v9.2H11c-1.3 0-2.3.5-3 1.6"/><path d="M8 4.4v9.2"/>',
    'layers': '<path d="M8 2.4 13.8 5.6 8 8.8 2.2 5.6 8 2.4Z"/><path d="M2.2 8.6 8 11.8l5.8-3.2"/><path d="M2.2 11.4 8 14.2l5.8-2.8"/>',
    'play': '<path d="M4.8 3.2 12.8 8l-8 4.8V3.2Z"/>',
    'shield': '<path d="M8 2.1 13.1 4v3.8c0 3-2.1 5.3-5.1 6.2-3-.9-5.1-3.2-5.1-6.2V4L8 2.1Z"/><path d="m5.7 8.1 1.6 1.6 3.1-3.3"/>',
    'grid': '<rect x="2.5" y="2.5" width="4.5" height="4.5" rx="1.1"/><rect x="9" y="2.5" width="4.5" height="4.5" rx="1.1"/><rect x="2.5" y="9" width="4.5" height="4.5" rx="1.1"/><rect x="9" y="9" width="4.5" height="4.5" rx="1.1"/>',
    'refresh': '<path d="M3 6.5a5.2 5.2 0 0 1 10 0"/><path d="M13 3.4v3.1H9.9"/><path d="M13 9.5a5.2 5.2 0 0 1-10 0"/><path d="M3 12.6V9.5h3.1"/>',
    'save': '<path d="M3.7 2.5h7.2l2.6 2.6v7.2a1.2 1.2 0 0 1-1.2 1.2H3.7a1.2 1.2 0 0 1-1.2-1.2V3.7a1.2 1.2 0 0 1 1.2-1.2Z"/><path d="M5.2 2.5v3.2h5V2.5"/><path d="M5 13.5V9.3h6v4.2"/>',
    'key': '<circle cx="5.4" cy="8" r="2.9"/><path d="M8.3 8h5.5M11.6 8v2.2M13.6 8v1.7"/>',
    'pin': '<path d="M5.2 2.4h5.6v1.4h-.9V6c0 .7.6 1.2 1.5 1.6v1.4H4.6V7.6C5.5 7.2 6.1 6.7 6.1 6V3.8h-.9V2.4Z"/><path d="M8 9v5.2"/>',
    'pin-filled': '<path d="M5.2 2.4h5.6v1.4h-.9V6c0 .7.6 1.2 1.5 1.6v1.4H4.6V7.6C5.5 7.2 6.1 6.7 6.1 6V3.8h-.9V2.4Z" fill="currentColor" stroke="none"/><path d="M8 9v5.2"/>',
    'ace-logo': '<rect x="2.2" y="1.4" width="11.6" height="13.2" rx="2.1" stroke-width="1.35"/><path d="M4.2 5.4 5 3.2 5.8 5.4M4.45 4.8h1.1" stroke-width="1.05"/><path d="M8 5.3C8 5.3 4.8 8.1 4.8 10.0c0 1.22.92 1.95 1.9 1.95.54 0 .98-.27 1.22-.66-.1.8-.44 1.44-1.12 1.88h2.4c-.68-.44-1.02-1.08-1.12-1.88.24.39.68.66 1.22.66.98 0 1.9-.73 1.9-1.95C11.2 8.1 8 5.3 8 5.3Z" fill="currentColor" stroke="none"/>'
  };

  const MIN_ICON_PX = 14;

  /**
   * Render an inline SVG icon by name.
   * @param {string} name
   * @param {number} [size]
   * @param {string} [extraClass]
   * @returns {string}
   */
  function icon(name, size, extraClass) {
    const raw = Number(size || 16);
    // Readable web floor: never render a sub-14px glyph on 1x or HiDPI screens.
    const px = Math.max(MIN_ICON_PX, Math.round(Number.isFinite(raw) && raw > 0 ? raw : 16));
    // Adaptive crisp stroke: 14-16px glyphs get a slightly heavier hairline.
    const strokeWidth = px <= 16 ? '1.75' : '1.65';
    const body = ICON_PATHS[name] || '';
    const cls = extraClass ? `ico ${extraClass}` : 'ico';
    return `<svg class="${cls}" width="${px}" height="${px}" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="${strokeWidth}" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${body}</svg>`;
  }

  /**
   * Hydrate static `[data-ico]` placeholder elements in the DOM.
   * @returns {void}
   */
  function hydrateStaticIcons() {
    if (typeof document.querySelectorAll !== 'function') return;
    const nodes = document.querySelectorAll('[data-ico]');
    for (let i = 0; i < nodes.length; i++) {
      /** @type {HTMLElement} */
      const node = /** @type {any} */ (nodes[i]);
      if (!node || !node.dataset) continue;
      node.innerHTML = icon(node.dataset.ico || '', Number(node.dataset.size || 16));
    }
  }

  Object.assign(AceLab, {
    ICON_PATHS,
    icon,
    hydrateStaticIcons
  });
})();
