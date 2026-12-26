# `ace-lab` v8 UI/UX Review, Redesign Architecture & Implementation Plan

> Reviewed and architected with **Carbon** (`Gemini Carbon (High)`), benchmarked against **`pbakaus/impeccable`** (`/critique`, `/distill`, `/polish`), **`vercel-labs/agent-skills`** (`web-design-guidelines`), and modern coding-agent harnesses (**OpenCode Web/Desktop**, **Zed Agent Panel**, **Claude Code**, **Cline**, **Codex**).
>
> Interactive HTML Mock: [ace-lab-v8.html](docs/mock/ace-lab-v8.html)

---

## 1. Prioritized Critique of Current `ace-lab` UI/UX

### P0 — Core Agent Ergonomics & Real-Time Feedback
1. **P0-1 · Zero Markdown Rendering**: `internal/web/static/js/view_chat.js` previously rendered plain escaped text (`white-space: pre-wrap`). Fenced code blocks, diffs, tables, headings, lists, blockquotes, and clickable file links were unreadable. *(Being addressed now in Phase A alongside the File Viewer!)*
2. **P0-2 · Complete Dead-Air During Agent Execution (4-Stage Streaming Gap)**:
   - `internal/acp/protocol.go` parses `agent_thought_chunk`, `agent_message_chunk`, `tool_call`, `tool_call_update`, and `usage_update`, but drops `title` when `name != ""`, drops `kind`, and ignores `rawInput`, `rawOutput`, `locations`, and `content` diff blocks.
   - `internal/acp/pool.go` captures a static Turn-1 callback, only forwards `ev.Text` as `Seq: 0, Kind: "delta"`, drops reasoning/tool/usage updates, and has no retry-reset signal.
   - `internal/web/static/js/stream_sync.js` unconditionally discards every `seq <= wsSnapshotFloorSeq` frame (`seq === 0` is 100% dropped).
   - `internal/server/routes_sessions_turns.go` persists only `SummaryText: res.AssistantText` (`PayloadJSON: nil`), permanently losing reasoning and tool-call history on refresh.
3. **P0-3 · Multi-RTT Blocking Send (No Optimistic UI)**: `view_chat.js` clears the textarea and waits for 3–4 serial round-trips (`POST` -> `loadBootstrap` -> `selectSession`) before displaying the user's message.

### P1 — Visual Clutter, Border Noise & Modal Overuse
4. **P1-1 · Heavy Wireframe Border Pollution**: Nearly every button, card, input, and modal carries `1px solid var(--border-ctrl)` or `1.5px solid var(--ef-aqua)`, creating concentric box-in-box nesting instead of calm Everforest tonal elevation.
5. **P1-2 · Broken Close Button Affordance**: Modal close buttons are tiny `11.5px` monospace `✕` characters inside bordered `.btn` boxes identical to action buttons. Flow `#node-inspector` has no close button at all.
6. **P1-3 · Centered Full-Screen Modals & Native `<select>` for Lightweight Menus**: `⋯`, `+ New`, `[GN] General ▾`, `model ▾`, `● 0/0 ▾`, and Phone `+` all trigger full-screen darkened modals. Sidebar project filter and Flow run selector use unstyled native `<select>`.
7. **P1-4 · Missing Right-Click Context Menus & Hidden Backend Features**: Zero `contextmenu` handlers exist, even though the backend already supports session rename (`PATCH /sessions/{id}` `{title}`), session archive (`attention_state: "archived"`), and arbitrary per-turn rewind (`turn_seq`).

### P2 — Iconography, Semantics & Scroll Hygiene
8. **P2-1 · Mixed Color Emojis & Crude Unicode Glyphs** (`💬`, `📎`, `🌙`, `⎇`, `⏱`, `✕`).
9. **P2-2 · Accessibility & UX Polish**: `<div role="button">` instead of native `<button>`, no focus restoration on modal/menu close, missing `tabular-nums` on live counters, and forced scroll-to-bottom hijacking when reading older messages.

---

## 2. Target v8 Visual & Interaction Architecture

### 2.1 Borderless Tonal Surface System (100% of 28 Everforest Tokens Preserved)
- **Zero borders on all buttons**: Every button uses `border: none` with tonal elevation (`--ef-bg-dim` -> `--ef-bg-sub` -> `--ef-bg0` -> `--ef-bg1` -> `--ef-bg2` -> `--ef-bg3`) and opaque semantic tints (`--ef-tint-*`), preserving all WCAG 2.1 AA/AAA contrast ratios.
- **Crisp Monoline Inline SVG Icons (`js/icons.js`)**: Replaces all emojis and Unicode glyphs with uniform `16px`/`18px` SVGs (`stroke-width: 1.65`).
- **Dedicated Close / Dismiss Buttons (`.close-btn` & `.close-btn.sm`)**:
  - Primary `.close-btn`: `32x32px` borderless ghost button (`border-radius: 8px`), crisp `18x18px` SVG `×` (`stroke-width: 1.75`).
  - Compact `.close-btn.sm`: `24x24px` circular hit target (`14x14px` SVG `×`) for search clear, attachment chips, `#unatt-pill`, and error toast dismiss.

### 2.2 Anchored Dropdown Menus & Popovers (`js/menus.js`)
8 anchored, viewport-clamped, keyboard-navigable (`ArrowUp/Down`, `Enter`, `Escape`, click-outside, focus restoration) dropdowns replace centered modals and native `<select>`:
1. `+ New ▾` — 1-click General or MRU project lazy draft creation.
2. `All projects ▾` — Custom borderless listbox with colored `.monogram` badges, attention dots, counts, and `Alt+1..9` hints.
3. `[AL] ace-lab +1 ▾` — Project info (branch/worktree copy), General->Project promotion, and Linked Repos checkboxes.
4. `⋯` Session menu — Rename, Unattended toggle, Rewind modal, Context Handoff, Export Markdown, Archive, Delete (2-tap safety).
5. `model ▾` (upward-anchored above composer) — Active `KV active` badge vs candidate `Rebuild prefix` warning.
6. `● 2/3 ▾` Workers & Quota popover — Live warm workers, Quota bar with 5% red guard line, Offload leases, scoped `Stop <MONO>`, 2-step `Stop All`.
7. Flow run picker — Custom borderless listbox with status dots and wave progress.
8. Phone `+` compose popover — Compact upward sheet for attach, `[Ask|Act]`, model, unattended, and `+ Queue`.

**Centered modals retained strictly for focused tasks**: `Lightbox`, `Ctrl+K Command Palette`, `Rewind Checkpoint Preview` (supporting any `turn_seq`), and `Auth`.

### 2.3 Right-Click Context Menus & Decluttering
- **Sidebar Session Row**: `Open`, `Rename...` (inline edit), `Toggle Unattended`, `Promote / Link projects...`, `Handoff`, `Stop`, `Archive / Unarchive`, `Delete` (2-tap).
- **Chat Turn / Code Block**: `Copy code block`, `Copy Markdown`, `Copy plain text`, `Quote to composer`, `Rewind to Turn #N...`, `Export thread as Markdown`.
- **Flow DAG Node**: `Inspect logs`, `Open agent chat`, `Steer...`, `Retry`, `Acknowledge`, `Skip / Cancel`.
- **Decluttered Chrome**: 2-line sidebar rows, 1-line collapsible Unattended disclosure, zero permanent multi-button bars beneath every chat bubble, and collapsible Flow `#node-inspector`.

---

## 3. Reasoning Process (Thinking) & Tool Call UX

- **Reasoning Process (Thinking) Block**:
  - Active streaming: borderless tonal header with animated sparkles icon, `Thinking...`, live `tabular-nums` timer, and single-line preview (click to pin open).
  - Completed / once answer starts: auto-collapses to quiet `Thought for X.Xs ▸` disclosure, expandable anytime.
- **Inline Tool Calls & Smart Read/Search Grouping**:
  - Consecutive `read`/`search` calls (`>= 2`, 0 errors) automatically group into a single expandable summary (`Explored 3 files ✓ 0.2s ▸`).
  - `edit` (with syntax-colored unified diff drawer), `execute` (with command & output drawer), and `mcp/handoff` calls remain first-class inline rows with live spinner -> checkmark / red error state + duration.

---

## 4. End-to-End Streaming & Optimistic UI Architecture

### Backend (`internal/acp`, `internal/notify`, `internal/server`, `cmd/ace-lab`)
1. **Enrich `acp.UpdateEvent`** (`internal/acp/protocol.go`): Add `ToolTitle`, `ToolKind`, `RawInput`, `RawOutput`, `Locations`, `ToolBlocks` (100% backward-compatible with `real_acp_wire_test.go`).
2. **Per-Turn `TurnTrace` Accumulator & Dynamic Dispatch** (`manager.go`, `pool.go`, `turn.go`): Route driver updates dynamically via `m.handleDriverUpdate`, emit `turn_reset` on retry attempt `> 0`, bridge built-in `"ace"` MCP tool calls, and expose `ActiveTurnSnapshot(sessionID)` for mid-turn reloads.
3. **Drop-Safe Ephemeral Bus** (`internal/notify/bus.go`): Add `PublishEphemeral(ev)` (drops ephemeral deltas when subscriber fill `>= 75%` instead of evicting slow WS clients) and bump `DefaultStreamBufferSize` to `2048`.
4. **WS Protocol & Persistence** (`stream_ws.go`, `routes_sessions_turns.go`, `routes_sessions_crud.go`):
   - Emit live updates as `{ "type": "stream_delta", "seq": 0, "session_id": "...", "turn_seq": N, "payload": "{...}" }` — leaving `type: "event"` gapless `Seq > 0` replay untouched.
   - Persist finalized `TurnTrace` (`<= 64 KiB`, omitting duplicated text) into `assistant_message.payload_json` (zero SQLite DDL migration, zero LLM context replay bloat) and update `sessions.context_usage_pct`.
   - Return `active_turn` in `GET /api/v1/sessions/{id}` and accept optional `client_id` in `POST /api/v1/sessions/{id}/messages`.

### Frontend (`internal/web/static/*`)
- **Immediate T+0ms Optimistic Send**: Appends `.turn-user.is-sending` + pulsing starting indicator synchronously on Enter/Send; deduplicates cleanly when WS `user_message` or HTTP `202` arrives; handles failure with inline `Retry` / `Dismiss` without clobbering new composer text.
- **RAF-Batched Streaming**: `type === 'stream_delta'` updates `state.liveTurns[sessionId]` and patches only `#live-turn-node` on `requestAnimationFrame` (**zero** `/api/v1/bootstrap` calls per token); smart auto-scroll pauses when the user scrolls up and displays a borderless `↓ Jump to live output` pill.

---

## 5. Interactive Mock Preview

Open [ace-lab-v8.html](docs/mock/ace-lab-v8.html) in the built-in File Viewer (`Preview` tab or `Open in New Tab ↗`) to test all v8 redesign features interactively before we implement Waves 1 & 2.
