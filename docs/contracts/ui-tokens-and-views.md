# Tier-1 Contract — v8 UI Tokens, Themes, Views, and Rewind

Status: normative single source of truth (SSOT). Machine-verified by `internal/web/web_test.go`
against the embedded assets in `internal/web/static/`.

- Design reference: `docs/mock/ace-lab-v8.html` **only**; no earlier mock revision may be cited
  or used as a visual baseline.
- Implementation: `internal/web/static/app.css`, `internal/web/static/index.html`,
  `internal/web/static/app.js`, and the modules in `internal/web/static/js/`.
- The SPA is zero-build: classic `<script>` tags sharing `window.AceLab`, no bundler, no
  framework, no native form controls.

## 1. `:root` Tokens (exactly 28, Everforest Dark Hard)

`:root` defines exactly 28 custom properties. The test fails on any missing token and on any
extra property other than `--font-ui` and `--font-mono`.

| Token | Value |
| --- | --- |
| `--ef-outer` | `#111517` |
| `--ef-bg-dim` | `#171c1f` |
| `--ef-bg-sub` | `#1d2327` |
| `--ef-bg0` | `#232a2e` |
| `--ef-bg1` | `#2d363b` |
| `--ef-bg2` | `#374248` |
| `--ef-bg3` | `#435057` |
| `--ef-fg` | `#f0e6ce` |
| `--ef-fg-dim` | `#c8d4c4` |
| `--ef-fg-mute` | `#a8b6a8` |
| `--ef-fg-on-accent` | `#171c1f` |
| `--ef-green` | `#b8d68d` |
| `--ef-aqua` | `#92d6a4` |
| `--ef-blue` | `#8bd1c9` |
| `--ef-yellow` | `#f0d592` |
| `--ef-orange` | `#f5aa84` |
| `--ef-red` | `#fa9b9d` |
| `--ef-purple` | `#e8acc9` |
| `--ef-tint-green` | `#293b30` |
| `--ef-tint-aqua` | `#243a35` |
| `--ef-tint-blue` | `#24383d` |
| `--ef-tint-yellow` | `#3b3523` |
| `--ef-tint-orange` | `#3f2e25` |
| `--ef-tint-red` | `#42282d` |
| `--ef-tint-purple` | `#3a2b38` |
| `--ef-tint-neutral` | `#333d42` |
| `--hairline` | `rgba(200, 212, 196, 0.16)` |
| `--border-ctrl` | `#75857d` |

Non-color, non-counted typography properties: `--font-ui` (sans stack) and `--font-mono`
(monospace stack).

Borderless rule: every button is `border: none`; surface hierarchy is expressed only by the
`--ef-bg-dim` → `--ef-bg-sub` → `--ef-bg0` → `--ef-bg1` → `--ef-bg2` → `--ef-bg3` ladder and the
opaque `--ef-tint-*` fills. The single documented exception is `.dag-node.queued`, which keeps
`opacity: 1; border-style: dashed;`.

## 2. Themes (6)

| Theme id | Selector | Notes |
| --- | --- | --- |
| `everforest-dark` | `:root` (no `data-theme` attribute) | Default. Everforest Dark Hard, the 28 tokens above. |
| `everforest-light` | `html[data-theme="everforest-light"]` | Light palette, `color-scheme: light`. |
| `catppuccin-mocha` | `html[data-theme="catppuccin-mocha"]` | Dark palette. |
| `tokyo-night` | `html[data-theme="tokyo-night"]` | Dark palette. |
| `gruvbox-dark` | `html[data-theme="gruvbox-dark"]` | Dark palette. |
| `system` | `@media (prefers-color-scheme: light) { html[data-theme="system"] { ... } }` | Resolves to the light palette when the OS prefers light. |

Every theme must define exactly the same 28 token names — no additions, no omissions — and every
theme must pass the full WCAG matrix in section 7. The persisted UI preference lives in
`localStorage` under `ace_lab_ui_prefs_v1` and is mirrored through `PATCH /api/v1/settings`.

## 3. Views

Each view is a `<section class="view">` element toggled by the `active` class, registered through
`AceLab.registerView(name, spec)`.

| View | Element id | Rail entry |
| --- | --- | --- |
| `sessions` | `#view-sessions` | Sidebar surface (not a rail button). |
| `chat` | `#view-chat` | Rail button `data-view="chat"`, active by default. |
| `flow` | `#view-flow` | Rail button `data-view="flow"`. |
| `swarm` | `#view-swarm` | Rail button `data-view="swarm"`. |
| `tasks` | `#view-tasks` | Rail button `data-view="tasks"`. |
| `knowledge` | `#view-knowledge` | Rail button `data-view="knowledge"`. |
| `profiles` | `#view-profiles` | Rail button `data-view="profiles"`. |
| `settings` | `#view-settings` | Rail button `data-view="settings"` (bottom-anchored, `Ctrl+,`). |

A legacy `ops` view id is still registered and always remapped to `tasks`; it has no DOM
section of its own. Settings contains six sections in fixed order: `models`, `providers`,
`plugins`, `behavior`, `appearance`, `runtime`, and exposes 13 feature model slots in fixed
order: `chat`, `flow_agent`, `architect`, `review`, `swarm_lens`, `swarm_anchor`,
`visual_inspect`, `flow_selector`, `handoff`, `adjudicator`, `reflect`, `side_session`,
`auto_title`.

## 4. Phone Bottom Nav (exactly 5 slots)

`<nav class="bottom-nav">` contains **exactly 5** `<button>` elements, in this order:

| Slot | Selector | Destination |
| --- | --- | --- |
| 1 | `data-view="sessions"` | `#view-sessions` |
| 2 | `data-view="chat"` | `#view-chat` |
| 3 | `data-view="flow"` | `#view-flow` |
| 4 | `data-view="tasks"` | `#view-tasks` |
| 5 | `#bnav-more-btn` (`data-action="open-more-nav"`) | Overflow sheet for the remaining views |

Phone layout rules inside `@media (max-width: 640px)`: `.bottom-nav` must declare
`grid-template-columns: repeat(5, minmax(0, 1fr))`, and `.bnav-btn` must declare
`min-height: 44px`. The 44px touch-target selector must cover `#view-settings` as well.

## 5. `ScriptLoadOrder`

`web.ScriptLoadOrder` is the single source of truth for classic script execution order. It must
match the embedded `.js` files in `StaticFS()` 1:1 and the `<script src="/...">` tags in
`index.html` verbatim, in order:

1. `js/core.js`
2. `js/icons.js`
3. `js/markdown.js`
4. `js/menus.js`
5. `js/file_viewer.js`
6. `js/side_session.js`
7. `js/stream_sync.js`
8. `js/sidebar_sessions.js`
9. `js/view_chat.js`
10. `js/cards_evidence_handoff.js`
11. `js/view_flow_ops.js`
12. `js/view_swarm.js`
13. `js/modals.js`
14. `js/view_settings.js`
15. `app.js`

Adding a module requires appending it to `ScriptLoadOrder`, to `index.html`, and to the embedded
`static/js/` directory in the same change.

## 6. Zero Native `<select>` Invariant (whole asset tree)

The entire embedded asset tree (`index.html`, `app.css`, `app.js`, and every `js/*.js` module)
contains **zero** native `<select>` markup: a case-insensitive search for `<select` across all
`.html` and `.js` files returns no match, and no code path creates a `select` element at runtime.
Every selector is a custom borderless control:

- Anchor-positioned dropdowns / popovers rendered by `js/menus.js`: project filter, header
  project switcher, session menu, composer model popover, workers/quota popover, and the phone
  composer sheet.
- Segmented `role="radiogroup"` button groups rendered by `js/modals.js`: the Rewind turn picker
  (`.seg-group.rewind-turn-group` + `.seg-btn`, `data-action="rewind-select-turn"`) and the
  Projects accent / category pickers (`PROJECT_ACCENT_OPTIONS` / `PROJECT_CATEGORY_OPTIONS` via
  `projectSegButtonsHTML`, `data-action="modal-seg-select"`, `data-seg-for` groups synchronized
  by `syncModalSegGroup`).

There is no exception to this rule: the Rewind turn picker is a button group, never a `<select>`.

## 7. WCAG 2.1 Rules

- Font-size floor: no computed `font-size` below `11.5px` anywhere in `app.css`.
- `:focus-visible` must use `outline: 1.5px solid var(--ef-aqua)`; pure white (`#fff`,
  `#ffffff`) focus outlines are forbidden.
- `--ef-fg-mute` must never be used as a text color on `--ef-bg3`.
- Contrast matrix (minimum ratios enforced per theme, `--ef-*` foreground on `--ef-*` background):
  - `--ef-fg` on `bg0` ≥ 11.7, `bg1` ≥ 9.9, `bg2` ≥ 8.3, `bg3` ≥ 6.65.
  - `--ef-fg-dim` on `bg0` ≥ 9.4, `bg1` ≥ 8.0, `bg2` ≥ 6.7, `bg3` ≥ 5.4.
  - `--ef-fg-mute` on `bg0` ≥ 6.85, `bg1` ≥ 5.8, `bg2` ≥ 4.85.
  - `--ef-fg-on-accent` on `--ef-green` ≥ 10.6.
  - Each of the 7 semantic accents on `bg0` ≥ 7.05, `bg1` ≥ 6.0, `bg2` ≥ 5.0.
  - Each of the 8 tint pairs: `--ef-green`/`tint-green` ≥ 7.35, `--ef-aqua`/`tint-aqua` ≥ 7.1,
    `--ef-blue`/`tint-blue` ≥ 7.0, `--ef-yellow`/`tint-yellow` ≥ 8.45, `--ef-fg`/`tint-yellow`
    ≥ 9.8, `--ef-fg-dim`/`tint-yellow` ≥ 7.9, `--ef-orange`/`tint-orange` ≥ 6.7,
    `--ef-red`/`tint-red` ≥ 6.45, `--ef-purple`/`tint-purple` ≥ 7.0, `--ef-fg`/`tint-neutral`
    ≥ 8.9.
  - `--border-ctrl` on `bg0` ≥ 3.7, `bg1` ≥ 3.15.
- Additional themes are verified against the relaxed AA floors (`--ef-fg` on `bg0` ≥ 7.0,
  most other pairs ≥ 4.5, `--border-ctrl` ≥ 3.0) in `TestEmbeddedSPAAdditionalThemesWCAG`.

## 8. i18n Parity (`en` / `ja`)

- Every `data-i18n`, `data-i18n-placeholder`, `data-i18n-aria`, and `data-i18n-title` key in
  `index.html` must resolve in **both** `AceLab.I18N.en` and `AceLab.I18N.ja`.
- Parity is strict 1:1: an empty key, a key present in only one locale, or a missing key fails
  the build. Keys are lowercase dot-separated namespaces (`nav.chat`, `settings.section.models`).
- Runtime strings rendered from JS use the `tr(key, en, ja)` helper, which requires both locale
  values at the call site.
- Switching `settings.ui_language` to `ja` must re-apply translations across the DOM without a
  reload.

## 9. Rewind UI Contract (4 modes)

`POST /api/v1/sessions/{id}/rewind` accepts `{ "turn_seq": <int>, "mode": <mode> }` with exactly
four modes. The centered `rewind` modal is the only UI entry point.

| Mode | Trigger | Behavior |
| --- | --- | --- |
| `preview` | Automatic on modal open | Read-only dry run; returns `skipped_paths` so the modal can render the "Skipped paths (not restored)" warning box. Never mutates workspace or context. |
| `code_only` | "Code Only" button (`data-mode="code_only"`) | Restores workspace files from the checkpoint only; conversation context is untouched. |
| `both` | "Restore Both" button (`data-mode="both"`) | Stops the active worker, restores files, and replays pruned turns into a fresh session. Emits the `rewind_both` stream reason so clients reset local buffers. |
| `context_only` | "Context Only" button (`data-mode="context_only"`) | Rewinds conversation context only; workspace files are untouched. |

Modal invariants:

- Opened through `AceLab.openModal('rewind', { turnSeq })`; reachable from the session menu, the
  chat timeline header, and the message context menu.
- **`preview` is fetched automatically on open**, never through a button: the modal renders from
  the checkpoint's cached `changed_files_text` / `agent_created_untracked` / `skipped_paths`
  first, then awaits `POST .../rewind { mode: "preview" }` and replaces the lists with the
  server's `affected_files` (falling back to `deleted_files`), `agent_created_untracked`, and
  `skipped_paths`. A failed preview surfaces the error as a toast and leaves the cached lists in
  place.
- The modal body renders three escaped preview sections — **Affected files**, **Agent-created
  untracked files to remove**, and **Skipped paths (not restored: >2 MiB, build outputs, result
  symlinks, submodules)** — plus a non-interactive **preserved untracked** note stating that
  pre-existing untracked files (e.g. `.env`) are left untouched. Empty lists render the localized
  `rewind.none` placeholder instead of an empty `<ul>`.
- With more than one checkpoint, the modal renders a custom borderless turn picker
  (`.rewind-turn-picker` + `.seg-group.rewind-turn-group` of `.seg-btn` buttons,
  `data-action="rewind-select-turn"`) and re-opens/re-runs `preview` for the selected turn; with a
  single checkpoint the picker is omitted.
- With no checkpoints the modal renders an empty state ("No checkpoints recorded for this
  session.") and no action buttons.
- **Execution controls** are exactly three custom borderless mode buttons
  (`.rewind-mode-btn` with `.rewind-mode-code` / `.rewind-mode-both` /
  `.rewind-mode-context`, `data-action="do-rewind"`, `data-mode`, `data-turn`), each showing a
  localized title and one-line description: `code_only`, `both`, `context_only`. `both` also
  renders the `rewind.both_hint` line explaining that it stops the active ACP worker and replays
  pruned turns into a fresh session.
- **Read-only side sessions disable the modal**: when the active session is a side session
  (`source`/`task_kind == "side_session"`, `isSideSession`, or the open side-session drawer
  targets it), the modal renders only `.rewind-readonly-note` and a Close button — no preview
  fetch, no turn picker, and no mode buttons. The server independently rejects side-session
  rewind with `422 side_session_read_only`.
- Rewind is refused server-side for archived (`session_archived`) and busy (`session_busy`)
  sessions; the UI surfaces the error as a toast.
- **i18n**: every rewind label resolves through `tr(key, fallback, vars)` against the `rewind.*`
  namespace, and the `rewind.*` entries present in `AceLab.I18N.en` and `AceLab.I18N.ja` are
  strict 1:1 (`title`, `title_turn`, `no_checkpoints`, `side_session_disabled`, `turn_label`,
  `turn_item`, `preview_heading`, `preview_loading`, `preview_error`, `affected_files`,
  `agent_untracked`, `preserved_untracked`, `skipped_paths`, `none`, `mode_heading`,
  `mode_code_only`, `mode_code_only_desc`, `mode_both`, `mode_both_desc`, `mode_context_only`,
  `mode_context_only_desc`, `run_btn`).
- The four mode identifiers above are the complete set: no additional mode may be introduced
  without updating this contract, the modal, and the server validation.

## 10. Safe DOM Construction, URL Sanitization & Event Delegation

The SPA is zero-build (no bundler, no framework, no template engine), so every DOM write goes
through primitives exported on `window.AceLab` from `js/core.js`.

- **`AceLab.el(tag, props, ...children)`** (internal `buildEl`) — safe element builder.
  - String and number children always become **text nodes** (auto-escaped, never parsed as HTML).
  - `on*` props must be **functions** and are attached with `addEventListener`; inline handler
    strings are dropped, and `setSafeAttr` refuses any attribute whose name starts with `on`.
  - `href`, `src`, `action`, `formaction`, `poster`, `xlink:href`, and `data` are routed through
    `sanitizeHref`, and the attribute is removed when the URL is unsafe. `style` strings
    containing `javascript:` or `expression(` are rejected.
  - Structured props: `className`/`class`, `text`/`textContent`, `dataset`, `attrs`, and an
    object `style`.
  - Legacy compatibility: `AceLab.el('modal-box')` (one non-tag string, no props, no children)
    resolves `document.getElementById('modal-box')`.
- **`AceLab.sanitizeHref(rawURL, opts)`** — entity-aware URL scheme sanitizer. It decodes HTML
  entities **twice** (numeric decimal/hex plus a named-entity table), strips ASCII control
  characters and invisible Unicode spacing/format characters, and re-checks a percent-decoded
  probe. Allowlist: `https:`, `http:`, `mailto:`, in-page `#` anchors, and internal
  `/api/v1/blobs/<64 hex>` URLs. Every other scheme (`javascript:`, `vbscript:`, `data:`,
  `file:`, `blob:`), protocol-relative `//host`, and bare relative path returns `''`.
  `{ allowDataImage: true }` additionally permits inline PNG data URLs and is used only for `img`
  `src`.
- **`AceLab.delegateEvent(root, eventType, selector, handler)`** — safe delegation helper: it
  resolves `ev.target.closest(selector)`, verifies the match lives inside `root`, then calls
  `handler(ev, matchedElement)`; it returns an unsubscribe function.
- **`js/markdown.js`** applies the same hardening independently for rendered Markdown:
  `decodeHrefEntities` (two passes, so double-encoded payloads such as `&amp;#106;avascript:` are
  caught) plus `HREF_STRIP_RE` control/invisible-character stripping run **before** the scheme
  check in both `sanitizeExternalHref` (strict `http`/`https`/`mailto` + `#` + internal blob
  allowlist) and `parseFileLinkTarget` (rejects any explicit scheme, protocol-relative `//`, and
  empty targets while still resolving `file://` and workspace-relative paths).

## 11. Zero Inline Handlers & Single-Source Rendering

- **Zero inline `onclick=` (or any other `on*`) attributes**: a search for `onclick=` across the
  whole embedded asset tree returns no match. Interaction is declared as `data-action="..."`
  markup and dispatched through `AceLab.actions` (registered with `AceLab.registerActions`) by
  the delegated click handler in `app.js`.
- **Single-source session rendering, zero DOM cloning**: session rows are produced by exactly one
  builder, `buildSessionRowHTML(s, isAttnSection)` in `js/sidebar_sessions.js`, and the resulting
  HTML is written to both the desktop `#sidebar-sections` host and the phone
  `#phone-sessions-host` (through `setHTMLIfChanged` for idempotent writes). The asset tree
  contains **zero** `cloneNode` calls: no code path duplicates a live DOM subtree to render a
  second surface.

## 12. Sidebar Session Sections, Pinning & Draft-Reply Prioritization

- **Section order**: `js/sidebar_sessions.js` renders the sidebar sections in a fixed order —
  `PINNED` (above everything else), then `NEEDS ATTENTION`, `ACTIVE NOW`, and `RECENT`. The
  `PINNED` section is rendered only when at least one listed session is pinned
  (`sessions.pinned_at != null`), and pinned sessions move out of their attention/active/recent
  bucket into it.
- **Inline pin toggle**: every non-archived session row carries an inline pin/unpin button
  (`data-action="toggle-pin-session"`, `data-sid`) rendered by the single-source
  `buildSessionRowHTML` builder. Pin/unpin is also reachable from both the session context menu
  (`openSessionContextMenu`) and the chat header session menu (`openSessionMenuDropdown`) in
  `js/menus.js`; all three entry points call `PATCH /api/v1/sessions/{id}` with `{"pinned": bool}`.
  Archived rows omit the inline pin control.
- **Unsent draft-reply prioritization**: sessions whose composer holds unsent text or attachments
  (`state.sessionInputs`, hydrated from `GET /api/v1/drafts` / `/api/v1/bootstrap`
  `session_inputs` and kept live by WS `drafts_updated`) sort to the top of their sidebar section
  — ahead of non-draft peers in `PINNED`, `NEEDS ATTENTION`, `ACTIVE NOW`, `RECENT`, and search
  results — ordered by draft `updated_at DESC`, and render a subtle `Draft` / `書きかけ` badge
  rendered from the `en`/`ja` i18n tables. A draft is non-empty when its trimmed text or
  attachment list is non-empty.
- The two invariants of section 11 are preserved: rows still come from the single
  `buildSessionRowHTML(s, isAttnSection)` builder written to both `#sidebar-sections` and
  `#phone-sessions-host`, and every new control is `data-action="..."` markup with zero inline
  `onclick=` handlers.
