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

## 6. Zero Native `<select>` Invariant

`index.html` must contain zero native `<select>` elements (case-insensitive match on `<select`).
Every selector is a custom anchor-positioned dropdown or popover rendered by `js/menus.js`:
project filter, header project switcher, session menu, composer model popover, workers/quota
popover, Flow run selector, and the phone composer sheet. The only `<select>` allowed anywhere in
the asset tree is the programmatically generated rewind turn picker inside the rewind modal
markup; it must never be moved into `index.html`.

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
- With more than one checkpoint, the modal renders a turn picker (`#rewind-turn-select`) and
  re-runs `preview` for the selected turn; with a single checkpoint the picker is omitted.
- With no checkpoints the modal renders an empty state ("No checkpoints recorded for this
  session.") and no action buttons.
- Rewind is refused server-side for archived (`session_archived`) and busy (`session_busy`)
  sessions; the UI surfaces the error as a toast.
- The four mode identifiers above are the complete set: no additional mode may be introduced
  without updating this contract, the modal, and the server validation.
