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
- **Draft-reply deletion tombstones & non-resurrection sync**: clearing `#chat-in` (an edit that
  leaves the composer empty) or discarding a prompt draft records a monotonic local tombstone —
  persisted in `localStorage` under `ace_lab_session_input_tombstones_v1` (session reply inputs)
  or `ace_lab_prompt_draft_tombstones_v1` (new-session prompt drafts) — whose timestamp is strictly
  ahead of the cleared draft (delete wins on equal milliseconds) and survives reloads. In both
  `clearSessionComposerInput` and `deleteNewDraft` the monotonic `deleteTs` is computed **before**
  the local entry is deleted, so the pre-deletion draft timestamp is always observed and the
  tombstone is guaranteed strictly ahead of the draft being removed. The clear
  dispatches an immediate `DELETE` (`/api/v1/drafts/sessions/{id}?updated_at=<ms>` /
  `/api/v1/drafts/prompts/{id}?updated_at=<ms>` and `source_client_id`) with **no 350ms debounce**;
  clears issued before bootstrap hydration (`state.hydrated === false`) are queued and replayed once
  hydration completes, and pending draft syncs/deletes (including queued pre-hydration clears) are
  flushed with `keepalive: true` on `beforeunload`, `pagehide`, and `visibilitychange` when the
  document becomes hidden — including a pre-hydration keepalive flush that never drops non-keepalive
  queued ops (pending entries are only removed once a request is actually issued). A locally dirty
  flag is cleared only after a confirmed 2xx, non-stale PUT response, and is preserved across failed
  or non-2xx PUTs so the next bootstrap merge re-pushes the entry instead of dropping it as
  non-dirty. `mergeServerDrafts` and `applyRemoteDraftEvent` consult these tombstones (and remote
  delete frames refresh them) so a stale bootstrap `session_inputs` / `prompt_drafts` snapshot or
  WS upsert whose revision is at or behind a tombstone can never resurrect a cleared/discarded
  draft, re-populate `#chat-in`, re-light the `Draft` / `書きかけ` badge, or re-promote the row in
  sidebar ordering, and a stale pre-hydration pending-delete entry is cleaned up when a strictly
  newer server draft arrives so the queued delete cannot remove that newer draft; local recording
  of a send-clear follows the same rule so a sent reply is never
  restored. On bootstrap merge, cached `localStorage` entries that are **not dirty** (no local
  edits pending) and are missing from the server payload are dropped from state/storage instead of
  being re-PUT to the server, preventing a draft deleted in another tab from being resurrected on
  reload while still pushing locally dirtied newer entries. Composer sync binds `compositionend`
  as well as `input`, so IME composition completions immediately update/tombstone draft state.
  Prompt-draft discard is symmetric (same tombstone + immediate DELETE + stale-merge suppression),
  preserving the separate consumed-draft non-resurrection guard on `POST /api/v1/sessions`.
- **Pre-session draft session-settings persistence & settings-only auto-save**: pre-session prompt
  drafts preserve not only prompt text and attachments, but also all draft session settings
  (`plan_swarm_review_rounds`, `impl_swarm_review_rounds`, `mode`, `unattended_mode`,
  `model_id`/`engine_id`/`behavior_profile_id`, `effort`, `linked_project_ids`,
  `user_overridden_controls`) across `localStorage`, `PUT /api/v1/drafts/prompts/{id}`, session
  switching, reload restoration, and live WS `drafts_updated` sync. Discrete setting mutations sync
  immediately (`immediate: true`) rather than waiting for the 350ms typing debounce. Settings-only
  drafts auto-save as soon as any setting deviates from defaults (or explicit review rounds / linked
  repos are configured), and auto-remove when reverted back to defaults with empty prompt text, zero
  attachments, and `!explicitly_saved`. Sidebar `DRAFTS` rows render a concise localized settings
  summary when prompt text and attachments are empty. `applyResolvedSettings` snapshots prior
  customization before updating resolved defaults so untouched blank drafts follow live default
  changes while customized drafts are never clobbered. Multi-tab sync preserves active draft state
  and popover consistency: remote prompt-draft deletion (`drafts_updated` `op="delete"` or
  server-missing bootstrap resync) preserves the active draft's `primary_project_id` and refreshes
  any open `session-rounds` popover; remote consumption closes any open `session-rounds` popover
  (with a fail-closed guard in `applySessionRoundsValue` when `state.draft` is absent); remote
  prompt upserts cancel superseded pending debounced `PUT`s; and non-persistable local drafts
  dropped during `mergeServerDrafts` clear their pending and dirty sync state.
- The two invariants of section 11 are preserved: rows still come from the single
  `buildSessionRowHTML(s, isAttnSection)` builder written to both `#sidebar-sections` and
  `#phone-sessions-host`, and every new control is `data-action="..."` markup with zero inline
  `onclick=` handlers.

## 13. Chat Lock Card & Unlock Lifecycle Contract

- **Placement**: `#lock-banner` (`role="alert"`, `.lock-banner`) lives **inside `#chat-doc` at
  its bottom**, immediately after `#waiting-banner` (i.e. after `#unattended-card`,
  `#timeline-host`, `#live-turn-node`, `#inline-flow-card`, `#inline-swarm-card`, `#ev-card`,
  `#handoff-card`, and `#waiting-banner`) and directly above the floating composer
  `.composer-wrap`. It is never rendered above the timeline. `docs/mock/ace-lab-v8.html` keeps
  the identical DOM order so the visual mock cannot drift from `index.html`.
- **Structure**: `#lock-banner-title` (`.lock-banner-title`), `#lock-banner-desc`
  (`.lock-banner-desc`), and a `.handoff-free.open.lock-free-row` row holding `#unlock-in`
  (`data-i18n-placeholder="chat.lock.input_placeholder"`,
  `data-i18n-aria="chat.lock.input_aria"`) plus `#unlock-btn`
  (`data-i18n="chat.lock.unlock_btn"`). The title and description deliberately carry **no**
  `data-i18n` hook: their text is mode-dependent and is written only by
  `AceLab.renderLockAndUnattended()`.
- **Visibility** (`renderLockAndUnattended`, `view_chat.js`): the banner is shown only when the
  active session exists, is **not** archived (`archived` flag or `attention_state === 'archived'`),
  is **not** a flow worker (`source = 'flow'` or a non-empty `flow_node_id`), is **not** `running`
  or `waiting_exec`, and satisfies `consecutive_gate_failures >= 3` **or**
  `attention_state === 'blocked'`. It therefore stays `hidden` for archived, flow worker,
    `running`, and `waiting_exec` sessions — `archived`, `running`, and `waiting_exec` are refused
    by `POST /api/v1/sessions/{id}/unlock`, and flow worker rows are additionally suppressed in the
    UI because their strikes are flow-engine owned — and for unlocked sessions below the 3-strike
    threshold.
- **Dual-mode localized copy** (every key resolves through `tr(key, en, ja)` and exists 1:1 in
  both `AceLab.I18N.en` and `AceLab.I18N.ja`):
  - **3-strike hard lock** (`consecutive_gate_failures >= 3`): title
    `chat.lock.three_strike_title` (`3-STRIKE EDIT HARD LOCK`, mirroring the sidebar
    `3-strike locked` status label); description `chat.lock.desc_with_summary`
    (`{summary} (strikes: {strikes}). Provide guidance to unlock.`) when `attention_summary` is
    non-empty, otherwise `chat.lock.desc_default` (`Editing is locked after consecutive gate
    failures (strikes: {strikes}). Provide guidance to unlock.`).
  - **Non-3-strike blocked state** (e.g. a failed `verify_probe`): title
    `chat.lock.blocked_title` (`SESSION LOCKED`); description
    `chat.lock.desc_blocked_with_summary` (`{summary} Provide guidance to unlock.`) when
    `attention_summary` is non-empty, otherwise `chat.lock.desc_blocked_default`
    (`Session is locked. Provide guidance to unlock.`). This copy never mentions strikes.
- **Language switch preservation**: `applyLanguageToDOM()` re-runs
  `AceLab.renderLockAndUnattended()` (and `AceLab.renderSidebar()`) after translating the
  attribute-driven `data-i18n*` nodes, so the dynamic banner copy and the sidebar status labels
  follow the new locale while the non-3-strike blocked title is never overwritten by the 3-strike
  title (or vice versa).
- **Submission**: pressing `Enter` in `#unlock-in` submits the same request as clicking
  `#unlock-btn` (`POST /api/v1/sessions/{id}/unlock` with `{guidance}`). The key handler is
  IME-safe — it returns early for `evt.isComposing`, `evt.keyCode === 229`, any
  `evt.key !== 'Enter'`, and `evt.shiftKey`, and only then calls `preventDefault()` and submits.
  Blank or whitespace-only guidance (or a missing active session) posts nothing, surfaces the
  localized `chat.lock.enter_guidance_toast` error toast, and re-focuses `#unlock-in`.
- **In-flight disable & session-switch race guard**: while the unlock request is pending the
  module-level `unlockInFlight` flag swallows further submits, both `#unlock-btn` and `#unlock-in`
  are `disabled`, and the button label switches to `chat.lock.unlocking_btn` (`Unlocking…`).
  `finally` always restores the flag, both `disabled` states, and the `chat.lock.unlock_btn`
  label on success **and** on failure. The target session id is captured before the request: on
  success the input is cleared and `AceLab.selectSession(targetSessionId)` is re-run **only**
  while `state.currentSessionId === targetSessionId`, so switching sessions mid-flight never
  clears the new session's composer text and never hijacks navigation. The success toast is
  chosen from the strike count captured before the request —
  `chat.lock.cleared_three_strike_toast` (`3-Strike lock cleared`) when
  `consecutive_gate_failures >= 3`, otherwise `chat.lock.cleared_toast`
  (`Session lock cleared`) — and the follow-up `AceLab.loadBootstrap(true)` refreshes the session
  rows.
- **Reveal scroll behavior**: `renderLockAndUnattended()` records `wasHidden` before revealing the
  banner and calls `scrollChatToBottom(#chat-scroll)` **only** on a hidden $\to$ visible transition
  while the chat is pinned to the bottom (`state.pinnedToBottom !== false`); a reveal in an
  unpinned chat leaves the scroll position untouched, and a banner that stays hidden never
  scrolls. Revealing the banner does **not** move focus.
- **`409 session_locked` send rejection**: when `AceLab.sendComposerMessage` receives `409` with
  `code: "session_locked"`, it re-runs `AceLab.renderLockAndUnattended()`, forces
  `#lock-banner.hidden = false`, calls `#lock-banner.scrollIntoView({block: 'nearest'})` and
  `scrollChatToBottom(#chat-scroll)`, focuses `#unlock-in`, and kicks off
  `AceLab.loadBootstrap(true)` so the banner copy and the sidebar lock badge are not stale; the
  toast is the server's `err.message`.
- **Response handling**: a `200` response emits the localized cleared toast described above and
  refreshes through `loadBootstrap(true)` + `selectSession`. A `409` unlock rejection maps
  `session_busy` $\to$ `chat.lock.err_busy`, `session_archived` $\to$ `chat.lock.err_archived`,
  and `session_not_blocked` $\to$ `chat.lock.err_not_blocked` (any other code falls back to
  `err.message`) into an error toast, preserves the typed guidance, and never optimistically
  clears the banner; `session_not_blocked` additionally refreshes `loadBootstrap(true)` to drop the
  stale lock UI. An incoming ephemeral `session_updated` frame triggers `loadBootstrap(true)` plus
  a current-session sync/re-render (`renderChatView` $\to$ `renderLockAndUnattended`), so the
  banner hides once the refreshed row is no longer locked — the `unlocked` frame and every other
  refresh reason behave identically.
- **Sidebar parity**: `isAttentionNeeded(s)` — shared by the `NEEDS ATTENTION` section, its badge,
  and row highlighting — excludes flow workers, archived sessions, `running`, and `waiting_exec`,
  returns `true` for `handoff` / `blocked` / `errored`, and otherwise returns `true` when
  `consecutive_gate_failures >= 3`, so idle 3-strike sessions are promoted out of `RECENT` into
  `NEEDS ATTENTION`. `sessionSubText(s)` renders `sidebar.status.three_strike_locked`
  (`3-strike locked`) for non-flow sessions at `>= 3` strikes in the `blocked`, `errored`, and
  default branches, and `sessionStatusDotHTML(s)` returns a red `.sdot` for non-flow, non-archived
  `>= 3` strike rows even while `attention_state` is still `idle`.

## 13. Swarm History Dropdown, i18n Parity, Routing & Icon/Responsive Floors (v8.2)

### 13.1 Custom borderless Swarm History Dropdown

The Swarm view ships **no** `<details data-swarm-details="runs">` switcher and **no** in-body run
pill row. Run selection lives in a single anchored borderless dropdown:

- **Trigger**: `#swarm-history-btn` (`.filter-dropdown-btn.swarm-history-trigger`) inside
  `.page-head-actions`, with `data-action="open-swarm-history-menu"`, `aria-haspopup="menu"`,
  `aria-expanded`, and a localized `aria-label` (`swarm.history_label`). It is `hidden` while no
  runs exist and carries, in order: `[data-swarm-slot="runs-selected-dot"]` (`.sdot` + tone +
  `.pulse` while active), `[data-swarm-slot="runs-selected-title"]`,
  `[data-swarm-slot="runs-selected-progress"]`, `[data-swarm-slot="runs-count"]`, and
  `.swarm-history-chevron` wrapping the `chevron-down` icon.
- **Menu**: `openSwarmHistoryMenu(anchorEl)` calls
  `AceLab.openPopover('swarm-history', buildSwarmHistoryMenuHTML(s), { anchorEl, placement: 'bottom-start', width: 420, role: 'menu' })`,
  rendering into `#popover-host` (`role="menu"`, host additionally carries `.swarm-history-menu`)
  and flipping the trigger to `aria-expanded="true"`. Every run row is
  `<button class="menu-item swarm-history-item" role="menuitemradio" aria-checked="true|false"
  data-action="swarm-select-run" data-run-id="<id>">` with
  `[data-history-slot="dot|title|kind|progress|check"]` slots; the selected row adds the check
  icon. The dropdown uses **zero** native `<select>` elements or markup (Tier-1 §6 applies).
- **Live no-flicker**: `swarm_member_delta` frames patch `#swarm-host` in place (`patchSwarmDOM`):
  the trigger node identity is preserved, its markup is never rewritten (`_innerHTMLWrites === 0`),
  and its dot/title/progress/count slots update through `setClassIfChanged` /
  `setTextIfChanged` / `setHiddenIfChanged`. While the dropdown is open,
  `refreshSwarmHistoryMenuIfOpen()` re-renders the menu items **in place without closing the
  popover and without stealing focus** (focus returns to the row with the same `data-run-id` when
  focus was inside the menu).
- **Selection**: `swarm-select-run` closes the popover (`aria-expanded="false"`), sets
  `state.currentSwarmId`/`state.currentSwarm`, pushes the `#swarm/<runId>` history entry, patches
  the view in place, and hydrates the run detail.
- **Taste Skill 2.6 badge, label & trigger invariants**: `.ops-badge` is non-wrapping and
  non-shrinking (`white-space: nowrap; flex-shrink: 0;`) so status, preset/kind, model, wave, and
  lock badges never wrap mid-token or get squeezed inside flex rows. Preset/kind labels are
  **non-redundant** through `localizedPresetKind(preset, kind)` (`js/view_swarm.js`): the kind text
  is dropped when the preset already implies it (`preset === kind`, a `_`-separated prefix/suffix
  match such as `final_review` + `review`, or the localized preset string containing the localized
  kind string), so a `final_review` run with review kind renders **one** label — `'final_review'`
  in EN (the literal `AceLab.I18N.en['swarm.preset.final_review']` value) and `'最終レビュー'` in JA
  — instead of repeating the kind text, while other presets keep their `preset · kind` pair. The
  guard is **symmetric**: a preset-only row and a kind-only row each render their single localized
  token with no stray `·` separator and no duplicated text. Every `.swarm-history-item` centers its
  row (`align-items: center`) and the selected row is highlighted through
  `[aria-checked="true"]` (not only the check glyph). On desktop the trigger is auto-width
  (`width: auto`) and sits on one row aligned with the `swarm-refresh` Refresh button inside
  `.page-head-actions`, and the desktop history popover is `420px` wide (mobile keeps the
  `calc(100vw - 16px)` cap).

### 13.2 i18n strict parity across HTML and JS

- `AceLab.I18N.en` and `AceLab.I18N.ja` are strict 1:1 — identical key sets, zero empty strings.
- Every static element in `index.html` carrying `aria-label`, `title`, or `placeholder` also
  carries the matching `data-i18n-aria`, `data-i18n-title`, or `data-i18n-placeholder` hook, and
  every `data-i18n*` key resolves in **both** locales.
- Every `tr('key', …)` call site in `app.js` and every `js/*.js` module must reference a key that
  exists in both locales.
- Live language switching (`settings_updated` with `ui_language`) re-applies translations without a
  reload across the static `data-i18n*` DOM, the sidebar, the chat lock banner, the Swarm history
  dropdown trigger, the active view, and the Swarm history dropdown menu when it is open.

### 13.3 URL hash/query routing, Back/Forward and Reload

| Route | Meaning |
| --- | --- |
| `#sessions` | Phone only; normalized to `#chat` on desktop (`isPhoneViewport()` = `innerWidth <= 640`) |
| `#chat`, `#chat/<sessionId>` | Chat view and selected session |
| `#flow`, `#flow/<runId>`, `#flow/<runId>/<nodeId>?filter=active\|failed` | Flow canvas |
| `#swarm`, `#swarm/<runId>` | Swarm view and selected run |
| `#tasks`, `#tasks/<subtab>` (`all`/`enabled`/`disabled`/`cron`/`webhook`/`incidents`); legacy `#ops` normalizes to `#tasks` | Scheduled tasks |
| `#knowledge/<subtab>` (`proposals`/`facts`/`macros`/`rules`); unknown subtabs fall back to the default chat route | Knowledge |
| `#profiles`, `#profiles/<profileId>[?tab=plugins]` | Profiles |
| `#settings`, `#settings/<section>` (`models`/`providers`/`plugins`/`behavior`/`appearance`/`runtime`); legacy `system` normalizes to `runtime` | Settings |
| Query overlays on any route | `?file=<path>`, `?side=1`, `?modal=<safeKind>` (`projects`/`shortcuts`/`search`/`rewind`/`flow-create`/`new-session`) |

History contract:

- **Structured `history.state` entries**: every SPA write goes through `buildHistoryEntry(hash, opts)`,
  storing `{ aceRoute: true, id, hash, overlayKind, modalKind, ephemeral, baseHash }` — `aceRoute`
  marks SPA-owned entries, `id` is a monotonic `historyEntrySeq` counter (`entryFromEventState`
  preserves a valid existing `id` and mints a fresh one for foreign entries), `overlayKind` is one of
  `modal` / `file` / `side` / `inspector` / `popover`, `modalKind` records the opened modal or
  popover kind, `ephemeral` marks throwaway overlay entries, and `baseHash` holds the address-bar
  hash the overlay was pushed from.
- **History writes and dedup**: user navigation uses `history.pushState`; boot/hash normalization,
  fallback recovery, and post-restore cleanup use `history.replaceState` only. `syncRoute` skips the
  write when the built hash, the address-bar hash, and `lastAppliedHash` already agree, so
  consecutive identical hashes are never pushed twice (boot normalization still writes an entry
  while `lastAppliedHash` is empty). `popstate` and `hashchange` share the single `handlePopState`
  handler that restores the route under an `isApplyingHistoryNav` guard, so restoration never pushes
  a new entry; an empty-hash or duplicate event pair whose raw hash and `history.state.id` match the
  last applied entry dedupes to a single apply (`replaceState` only when canonicalization is needed).
- **Overlay open/close semantics**: `pushOverlayRoute(kind, opts)` writes exactly one entry for a
  modal (`?modal=<kind>`), file drawer (`?file=<path>`), side session (`?side=1`), Flow node
  inspector (`#flow/<runId>/<nodeId>`), or ephemeral popover, tagging the entry with `overlayKind`,
  `modalKind`, `ephemeral`, and `baseHash`. **Same-kind overlays replace in place**: when the
  current entry is itself an overlay of the same `overlayKind` and its recorded `hash` still equals
  the address-bar hash (palette $\to$ projects, `A.md` $\to$ `B.md`, `node-1` $\to$ `node-2`,
  popover $\to$ popover), the write is a `replaceState` that **preserves the original non-overlay
  `baseHash`** — so consecutive switching never stacks a second entry, never pollutes `baseHash`
  with the previous overlay URL, and leaves no stale `?modal=` / `?file=` / node segment after
  close. `closeOverlayRoute(kind, opts)` **pops** a pushed overlay via `history.back()` only when
  all of: `replaceOnly` is not set, the entry's `overlayKind` matches `kind`, its stored `baseHash`
  **equals the post-close canonical clean hash** (`cleanHash === baseHash` from
  `buildRouteHash(routeFromState())`, so the pop is guaranteed to land on the exact clean URL and
  never on a stale overlay URL), `history.back` exists, and `history.length !== 1`. Otherwise it
  reconciles with `replaceState` (never `pushState`, also for deep-link boot / `replaceOnly` /
  while a history restore is being applied), so URL and state can never diverge. The absorbed `popstate` is tracked by
  `pendingOverlayPop` (no `applyRoute` re-run, no duplicate `[base, base]` ghost entry): a
  `120ms` fallback timer clears the flag and reconciles via `replaceState` when `history.back()`
  emits no `popstate`, and **any fresh `pushState` / `replaceState` cancels a pending overlay pop**
  (and its timer) so a stale `popstate` can never swallow a newer navigation. Closing with
  `{ deferNav: true }` immediately before a navigation sets `replaceNextRoutePush` so the next
  write (a route push **or** an ephemeral overlay push, which then also strips any lingering
  `?modal=`) replaces the overlay entry instead of stacking a second entry; a monotonic
  `deferNavSeq` microtask guard clears the flag and reconciles via `replaceState` if no follow-up
  navigation consumes it, and restores + pops an unconsumed ephemeral deferred entry
  (`ephemeral: true` with `baseHash === buildRouteHash(routeFromState())`) via
  `closeOverlayRoute` / `history.back()` instead of leaving a ghost base entry, so
  `replaceNextRoutePush` can never stick and `?modal=` can never linger. `deferNav` is passed only
  by callers that really navigate — `palette-select-session` / `flow-open-session` /
  `ctx-open-session` when the target session or view differs, `flow-create` create-mode submit,
  palette route jumps, `Ctrl+,` when not already on Settings, phone `more-nav-select` to a
  different view, and the **mobile popover outside-click** — and only for clicks that genuinely
  change route or open another tracked overlay: a `.rail-btn` / `.bnav-btn` whose `data-view`
  differs from `state.view`, a `.sess-row` outside `#inline-rename-in` whose `data-sid` differs
  from the active session (or while off chat / drafting), or a `[data-action]` in the explicit
  `NAVIGATING_CLICK_ACTIONS` set (`more-nav-select`, `open-flow`, `open-swarm-view`,
  `flow-open-session`, `palette-select-session`, `ctx-open-session`, `open-projects-modal`,
  `open-flow-create`, `open-rewind`, `toggle-files`, `toggle-side-session`, `open-lightbox`,
  `swarm-select-run`, `open-session-file`, `inspect-flow-node`) — while non-navigating controls
  (copy / stop / send / same-view nav) close normally and pop the ephemeral entry via
  `history.back()` (so no async `history.back()` races the synchronous `switchView` /
  `selectSession`). Same-view / same-session "already on target" paths (`palette-cmd` to the active
  view or settings section, `Ctrl+,` while already on Settings, `palette-select-session` /
  `flow-open-session` / `ctx-open-session` for the active session while not drafting) close with a
  plain `closeModal()` and pass `{ skipHash: true }` to `switchView` / `{ skipHistory: true }` to
  `selectSession` so the in-flight `history.back()` never races a synchronous `pushState`;
  `run-handoff` closes with a plain `closeModal()` (never `deferNav` across the awaited
  `loadBootstrap` fetch) before selecting the successor; no-navigation paths (`flow-create`
  `add-nodes` submit, `run-handoff` without a successor, selecting the already-active
  view/session) close normally and pop instead.
- **Ephemeral overlays**: `lightbox`, `file-preview`, and the phone (`<= 640px`) `more-nav` /
  `phone-compose` popovers push an ephemeral `history.state` entry (`ephemeral: true`,
  `baseHash` = current hash) **without modifying the URL hash**, so Back dismisses them cleanly while
  Reload never re-opens an empty overlay. Non-persisted modal kinds (`isPersistedModalRoute` false)
  are ephemeral; `openPopover` pushes only for `phone-compose` / `more-nav` / `mobile-more` kinds
  (`isEphemeralPopoverKind`) on phone viewports, and reuses an already-open ephemeral popover's
  entry via `closePopover(false, { skipHistory: true })` **only** when both the previous and next
  kinds are ephemeral on a phone viewport, so the following `pushOverlayRoute('popover', …)` reuses
  that entry (preserving `baseHash`, zero ghost base entry); switching from an ephemeral popover to
  a non-ephemeral popover (workers / session / model menus) pops normally so the ephemeral entry
  is never orphaned; `closePopover` closes the matching ephemeral entry.
- **Flow node inspector**: `inspectFlowNode` pushes `#flow/<runId>/<nodeId>` with
  `overlayKind: 'inspector'`; `closeFlowInspector` / `close-inspector` clears `selectedNodeId` and
  `selectedRunId` while **preserving `focusedRunId`**, and pops/replaces back to `#flow/<runId>`
  (never pushes), so Back never reopens the inspector.
- **Pre-bootstrap anti-flicker & deferred session hydration**: `init()` parses the deep link before
  the bootstrap fetch, activates the boot view's `.view` / nav `active` classes and sets
  `document.title` synchronously (before `loadBootstrap(false)` resolves), and seeds route state
  (settings section, knowledge/tasks subtab, profile id, swarm run id, `routeSessionId`). On a
  non-chat deep-link boot (`#flow…` / `#swarm…` / `#settings…` without `?file=` / `?side=1`) no
  `/api/v1/sessions/<id>` fetch is issued: `currentSessionId` / `currentSession` are seeded in memory
  from the last chat target (or first visible session) so `#inline-swarm-card` renders, and
  `state.deferredSessionHydrateId` defers hydration until the first `chat` entry
  (`selectSession(id, { fromBoot: true, skipHistory: true })`).
- **Dynamic `document.title` & `theme-color`**: `syncDocumentTitle()` keeps `<label> · Ace Lab` in
  sync — chat uses the active session title (or `chat.new_draft` / `nav.chat`), flow
  `<run title> · Flow DAG`, swarm `<run title> · Swarm`, profiles `<profile name> · Profiles`, plus
  localized tasks/knowledge/settings labels — and runs on `switchView`, `syncRoute`,
  `handlePopState`, session/swarm selection, and language switches. `applySettingsToDOM` mirrors the
  resolved theme into `<meta name="theme-color">` (`THEME_COLOR_META`, default `everforest-dark`)
  looked up via a `document.getElementsByTagName('meta')` scan with
  `document.head.querySelector('meta[name="theme-color"]')` as fallback.
- **Reload state restoration**: `projectFilter` persists in `localStorage`
  (`ace_lab_project_filter_v1`) via `loadProjectFilterFromStorage` / `saveProjectFilterToStorage`
  and is validated against loaded projects (an unknown monogram resets to `ALL`); the last active
  chat session/draft persists in `sessionStorage` (`ace_lab_last_chat_target_v1`,
  `{ kind: 'session' | 'draft', id }` via `saveLastChatTarget` / `loadLastChatTarget`) and is applied
  on a bare `/` reload with no explicit session hash when the target session is visible (or the
  draft still exists). `selectSession` persists the `session` target **only after** its
  `GET /api/v1/sessions/{id}` succeeds and the load sequence/draft/session guards still match, so
  booting a missing `#chat/<id>` (404) never overwrites a valid prior target before the fallback
  runs. Per-session chat scroll and per-view scroll positions persist in
  `sessionStorage` (`ace_lab_scroll_state_v1`, `state.scrollPositions`, keys
  `chat:<sessionId|draft>` / `view:<view>`, capped at 32 entries, `history.scrollRestoration =
  'manual'`) and restore on `fromPopState` / `fromBoot` when the saved position is unpinned and
  non-zero.
- **Missing deep-link fallbacks**: vanished targets toast a dedicated 1:1 EN/JA key and recover with
  `replaceState` only (zero push) — `route.session_missing_toast`, `route.swarm_missing_toast`,
  `route.flow_missing_toast`, `route.profile_missing_toast`, `route.file_missing_toast`, plus
  `route.hydrate_failed` when the bootstrap fetch itself fails. A missing `?file=` deep link closes
  the drawer and strips `?file=`; a missing profile falls back to the default profile.
- **Auth gate & viewport normalization**: the 401 auth gate keeps `pendingBootRoute` (including
  `?file=`, `?side=1`, `?modal=`) pending and fails closed in `applyRouteOverlays` /
  `handlePopState`; the auth modal closes after login with `closeModal({ skipHistory: true })` so
  history is untouched and the wrapped `loadBootstrap` replays the route intact. Crossing to a
  desktop viewport (`> 640px`) while on `#sessions` normalizes to `#chat` via `replaceState` (zero
  push). `installOverlayRouteHooks()` installs the bootstrap wrapper and the `popstate` /
  `hashchange` listeners exactly once.

### 13.4 Web icon size floor and nav icon sizes

- `js/icons.js` clamps every glyph to `MIN_ICON_PX = 14` (`Math.max(14, …)`) with an adaptive
  stroke width (`1.75` at `<= 16px`, otherwise `1.65`).
- `index.html` contains **zero** `data-size` values below `14`, and every `.rail-btn` and
  `.bnav-btn` icon uses `data-size="20"` or larger.
- `app.js` and every `js/*.js` module contain **zero** `ico(..., 11|12|13)` call sites.

### 13.5 Taste Skill responsive refinements (Tier-1 invariants preserved)

Three explicit refinement blocks sit alongside the existing breakpoints in `app.css`:

- Desktop `@media (min-width: 1025px)`: page/chat padding and gap rhythm, `.chat-doc` max-width
  `820px`, metric strip spacing, `.swarm-members-grid` gap, settings nav padding.
- Web/Tablet `@media (min-width: 641px) and (max-width: 1024px)`: wrapped `.chat-header` /
  `.hdr-right`, auto-fit `.swarm-members-grid`, `.swarm-history-menu` height cap, settings pane
  padding.
- Mobile `@media (max-width: 640px)`: full-width `.swarm-history-trigger` / `.swarm-history-bar`,
  width-capped `.swarm-history-menu`, 44px touch targets, single-column page head and metric
  strips.

All of these coexist with the Tier-1 invariants verified by `internal/web/web_test.go`: exactly 28
`:root` tokens, 6 themes, the full WCAG contrast and font-size floors, the 5-slot bottom nav, zero
native `<select>`, zero inline `onclick=`, and zero `cloneNode` calls.

## 14. Swarm Review Rounds Controls (Global Settings / Projects Modal / Chat Session Popover)

Planning and implementation Swarm review rounds are editable from three surfaces, each backed by
the same value domain (`-1` = unlimited, `0` = skip/disabled, `1..50` = finite cap with mandatory
early stop on `0` actionable findings) and inheritance chain (`session > project > global`). All
three controls obey the borderless and zero-native-`<select>` invariants: they are
`role="radiogroup"` segmented button groups rendered by
`AceLab.renderSwarmReviewRoundsControlHTML` (`.seg-group.swarm-rounds-seg` +
`role="radio"` `.seg-btn`, `data-action="..."`, `data-val="..."`) with a compact
`<input type="number" min="0" max="50">` (`.swarm-rounds-custom`) revealed for custom values,
and zero inline `onclick=` handlers, never a native `<select>`.

- **Global Settings (`#view-settings`, behavior section)** — two controls, one for
  `plan_swarm_review_rounds` (default `1`) and one for `impl_swarm_review_rounds` (default `2`),
  rendered alongside the `review_swarm_enabled` switch. Segmented options: `0`, `1`, `2`, `3`,
  `Custom` (revealing the numeric input accepting `0..50`), and `∞` (`Unlimited`, `-1`).
  Selecting a preset issues `PATCH /api/v1/settings` with the integer value; committing the custom
  input (`change` / `Enter`) does the same; a `422` response surfaces an error toast and leaves
  the persisted value untouched.
- **Projects modal** — per-project overrides for both fields rendered next to the accent / category
  segmented pickers. Each control adds an **`Inherit`** option (the default, persisted as `null`),
  followed by `0`, `1`, `2`, `3`, `Custom` (`0..50`), and `∞` (`Unlimited`, `-1`). Segmented
  selection is wired through `data-action="project-rounds-seg"`; `Save rounds` persists via
  `PATCH /api/v1/projects/{id}` with `null` for `Inherit` or the integer value, and the modal
  reflects the server-returned project payload after save.
- **Chat session popover** — per-session overrides for both fields in the session popover
  (`js/menus.js`) next to the session actions, using the same `Inherit` (`null`) + `0` + `1` + `2`
  + `3` + `Custom` (`0..50`) + `∞` (`Unlimited`) segmented option set
  (`data-action="session-rounds-seg"`). For materialized sessions, selecting a preset calls
  `PATCH /api/v1/sessions/{id}` with `plan_swarm_review_rounds` / `impl_swarm_review_rounds`;
  committing the custom input (`change` / `Enter`) does the same; the popover displays the resolved
  `effective_plan_swarm_review_rounds` / `effective_impl_swarm_review_rounds` from the session
  payload and shows `Inherit` when the stored override is `null`. For pre-session drafts, the same
  controls persist `plan_swarm_review_rounds` / `impl_swarm_review_rounds` (alongside `mode`,
  `unattended_mode`, `model_id`/`engine_id`/`behavior_profile_id`, `effort`, `linked_project_ids`,
  and `user_overridden_controls`) immediately (`immediate: true`, no 350ms typing debounce) through
  `localStorage` and `PUT /api/v1/drafts/prompts/{id}`, survive session switching, reload
  restoration, and live WS `drafts_updated` sync, auto-save settings-only drafts (and auto-remove
  when reverted to defaults with empty text/attachments and `!explicitly_saved`), render a concise
  localized settings summary in sidebar `DRAFTS` rows when text/attachments are empty, and are
  protected from default clobbering by `applyResolvedSettings` snapshotting prior customization
  before updating defaults. Remote prompt-draft deletion (`drafts_updated` `op="delete"` or
  server-missing bootstrap resync) preserves the active draft's `primary_project_id` and refreshes
  any open `session-rounds` popover, while remote consumption closes any open `session-rounds`
  popover (with a fail-closed guard in `applySessionRoundsValue` when `state.draft` is absent).
  Side sessions hide these controls (the server rejects side-session overrides with `422`).
- **i18n parity (`en` / `ja`)** — every label, option (`Inherit`, `Custom`, `Unlimited`,
  `0`/`1`/`2`/`3`/`∞`), helper description, validation message, and resolved effective-value
  suffix exists 1:1 in both `AceLab.I18N.en` and `AceLab.I18N.ja`; runtime-rendered strings use
  `tr(key, en, ja)` so switching `ui_language` re-localizes all three surfaces without a reload.

## 15. Chat Timeline Internal `state_delta` Suppression (`isSuppressedTimelineEvent`)

`isSuppressedTimelineEvent` (`js/view_chat.js`) is the single gate deciding whether a persisted
event is allowed to render in the chat timeline; it is consulted for both the top-level
`.event-delta` card list and the folded mid-turn trace rows (`isFoldableMidTurnEvent` rejects a
suppressed event before folding), so a suppressed record never appears as a top-level card **or**
as a `.trace-event-row.is-delta` row.

- **Internal structured summaries**: a `kind = 'state_delta'` event whose payload — read from
  `ev.payload_json`, falling back to `ev.payload` whenever `payload_json` is absent or empty, and
  accepted either as a JSON string or as an already-parsed plain object (arrays and primitives are
  rejected) — has `kind` in `{"context_compaction", "handoff_summary"}` is suppressed.
  `context_compaction` is the in-place `/compact` checkpoint and `handoff_summary` is the successor
  session's Turn 0 `/handoff` checkpoint; both are machine bookkeeping, not conversation content.
  The `ev.payload` fallback is purely defensive for un-normalized event objects: `stream_sync.js`
  `ingestEvent` normalizes every live WS frame payload into `payload_json` before storing it in
  `state.events`, so live frames are suppressed via `payload_json`.
- **Legacy handoff summaries**: `source === 'handoff'` sessions created before the structured
  payload carry their Turn 0 summary only in `summary_text`, with both `payload_json` and
  `payload` absent or empty (`isEmptyEventPayload(payloadJSON) && isEmptyEventPayload(ev.payload)`).
  Such a Turn 0 `state_delta` is treated as a legacy handoff summary — and suppressed — when its
  summary text is multi-line, starts with a Markdown heading, or starts with `[Turn `; all three
  checks run against `trimmed = String(ev.summary_text || '').trim()`:
  `/[\r\n]/.test(trimmed)`, `/^#{1,6}\s/.test(trimmed)`, and `trimmed.startsWith('[Turn ')`.
  Because the newline check inspects the trimmed text, a single-line Turn 0 operational notice
  with a trailing newline (e.g. `"Mode switched to ask_plan\n"`) is NOT suppressed, while embedded
  newlines still are.
- **Preserved operational notices**: no other `state_delta` is affected. Legitimate user-visible
  notices such as `Mode switched …`, `Model switched …`, `Background execution completed`, and
  `human_unlock`, as well as malformed payloads (non-JSON text, missing or unrelated `kind`, or a
  single-line non-heading Turn 0 summary), keep rendering exactly as before.
- **Persistence and WS state untouched**: suppression is render-time only — the SQLite row and its
  CAS blobs remain available for blob GC, Stage-1 rewind replay, and (for `handoff_summary`) the
  Turn 1 replay seed — and live WS handling still runs `syncCurrentSessionStateAndRefresh` on a
  `state_delta` broadcast, so `context_usage_pct` and the session cards/status stay fresh even when
  the corresponding card is suppressed.

## 16. Manage Projects Modal, Existing-Project Settings Editor & Modal Layout Invariants

- **Flexbox non-shrinking scroll containers**: inside a column-flex modal body, `.proj-mgr-list`,
  `.flow-builder-list`, and `.flow-builder-nodes` stay scrollable but non-shrinking
  (`flex: 0 0 auto; flex-shrink: 0;` alongside their own `overflow-y: auto`), so a tall sibling
  form (Add Project form, Flow JSON editor, inspector form) can never compress, collapse, or clip
  the rows of the list; the list scrolls within the modal's bounded height instead of being
  squeezed by its siblings. `.ops-badge` follows the same non-shrinking rule
  (`white-space: nowrap; flex-shrink: 0`).
- **Rewind modal borderless Everforest styling**: the centered `rewind` modal (§9) keeps zero
  borders and expresses hierarchy only through the `--ef-bg-*` surface ladder and `--ef-tint-*`
  fills (`.rewind-turn-picker`, `.seg-group.rewind-turn-group`, `.rewind-mode-btn`, and the
  Affected / Untracked / Skipped sections), with `1.5px solid var(--ef-aqua)` `:focus-visible`
  outlines and no native form controls.
- **Unified existing-project settings editor (`.proj-mgr-editor`)**: the Manage Projects modal
  renders one editing surface for the selected existing project, mounted as a **sibling outside**
  `.proj-mgr-list` (never nested inside the scrolling rows). It edits `display_name`, `root_path`,
  `monogram`, `accent_token`, `category_glyph`, `capability_tags`, `pinned_rank`,
  `default_linked_project_ids`, and the per-project `plan_swarm_review_rounds` /
  `impl_swarm_review_rounds` overrides (the same `Inherit` (`null`) / `0` / `1..50` / `∞` domains
  as §14), persisting via `PATCH /api/v1/projects/{id}`.
  - `root_path` is **dirty-only**: it is included in the `PATCH` body only when the user actually
    changed it, so editing metadata never sends an unchanged root path and never trips a
    `409 project_busy` (active sessions or managed worktrees). A real `root_path` change that is
    refused surfaces the server error and preserves the typed form draft.
  - **Client-side validation before any request**: `display_name` and `root_path` must be
    non-empty, `monogram` must be a valid 2–3 uppercase-letter code and must not be the reserved
    `GN`, `pinned_rank` must be a whole number inside the safe `int32` range, and review-round
    inputs must be `-1` (unlimited) or `0..50`. Every rejection renders the localized inline error,
    issues **zero** `PATCH` requests, and keeps the editor open with the draft intact.
  - **Stale-switch guard on save**: saves are tracked per project id (`savingProjectEdits`), and a
    settling save only updates editor state while that same project is still the selected one — so
    switching the editor from project A to project B while A's `PATCH` is in flight never
    re-renders, resets, or clobbers B's in-progress draft, and never re-opens A. `409
    project_busy` and `409 monogram_conflict` map to localized inline errors plus error toasts
    with no optimistic state mutation.
  - `.ace/project.toml` editing is **lazy-loaded**: the config section is fetched on demand with
    `GET /api/v1/projects/{id}/config` (`exists`, `path`, `raw_toml`, `config`) and saved with
    `PUT /api/v1/projects/{id}/config` (`raw_toml` for the raw TOML editor) — never fetched when the
    modal opens, and never fetched for a project that is not the currently edited one. Every load
    and every save bumps a monotonic sequence token (`projectConfigLoadSeq`), and a resolving `GET`
    is discarded unless its token, project id, and selected editor all still match, so a late
    response for a previously selected project — or a `GET` issued before a config save — can never
    overwrite the active editor or re-populate a stale TOML draft.
  - **Draft preservation**: a `Reload config` keeps the typed TOML draft in the editor while the
    request is in flight, and any failed reload or save (`422 invalid_project_config`, transport
    error) surfaces the localized inline error while preserving the typed draft verbatim.
- The modal stays zero-native-`<select>` and zero inline `onclick=` (Tier-1 §6 / §11): accent,
  category, and review-rounds pickers are segmented `role="radiogroup"` button groups.

## 17. Zero-Build Type Checking (`tsc --checkJs`) & Batch Review Pin-Comment Steer UI

### 17.1 Zero-Build `tsc --checkJs` Gate

- The SPA remains strictly zero-build (classic `<script>` tags, no transpilation or bundler).
- Type checking runs out-of-band via `tsc --project internal/web/tsconfig.json --noEmit` (with
  `allowJs: true`, `checkJs: true`, `noEmit: true`, `target: "ES2022"`).
- Shared type declarations live at `internal/web/types.d.ts` — deliberately **outside**
  `internal/web/static/` so neither `tsconfig.json` nor `types.d.ts` is embedded in the production
  Go binary via `//go:embed static`.
- `internal/web/web_test.go` (`TestWebSPACheckJSZeroErrors`) and `nix flake check` enforce zero
  `tsc` diagnostics across `static/app.js` and `static/js/*.js` alongside `node --check`.

### 17.2 Diff & Visual Evidence Batch Pin-Comment Steer UI

- Operators can pin review comments onto diff/file lines (`file_viewer.js`, `kind: "diff_line"`,
  `path`, `lineStart..lineEnd`, `lineText`, `comment`) and visual evidence items/screenshots
  (`cards_evidence_handoff.js`, `kind: "visual_evidence"`, `artifactId`, `viewport`, `selector`,
  `violationRule`, `issue`, `screenshotHash`, `comment`) directly into `state.reviewPins` via
  `AceLab.addReviewPin` / `removeReviewPin` / `clearReviewPins`.
- Queue limits are enforced fail-closed in `js/core.js`: maximum `MAX_REVIEW_PINS = 50` pins and
  maximum `MAX_BATCH_STEER_BYTES = 262144` (256 KiB) formatted/serialized payload size; empty
  comments and missing targets are rejected without mutating the queue.
- Queued pins are rendered in a borderless composer pin tray (`renderReviewPinTray`) with zero
  inline `onclick=` handlers (`data-action` delegation only) and 1:1 EN/JA i18n keys under
  `review_pins.*`.
- `AceLab.sendBatchSteerPins` formats all queued pins deterministically via
  `AceLab.formatBatchSteerMessage` (attaching normalized evidence `screenshotHash` values as
  `attachment_hashes`) and submits **one** structured Steer request to
  `POST /api/v1/sessions/{id}/messages` (`delivery: "steer"`). On any non-2xx or network failure,
  all queued pins are **retained** intact with an error banner (`state.reviewPinError`); pins are
  removed only after a confirmed 2xx response.
