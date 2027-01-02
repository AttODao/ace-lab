# Tier-1 Contract — REST API Surface and MCP Tool Registry

Status: normative single source of truth (SSOT). Machine-verified against
`internal/server/` route registrations and `internal/mcp/` tool specs.

## Part A — REST API Surface

All domain routes are registered on the primary `http.ServeMux` with Go 1.22 method+pattern
syntax (`"<METHOD> /api/v1/..."`). Exactly **115** `/api/v1/...` routes exist. Unknown `/api/`
paths return a uniform JSON 404 (`not_found`) instead of the SPA fallback.

| Method | Path | Handler / Area |
| --- | --- | --- |
| POST | `/api/v1/auth/logout` | `handleAuthLogout` (Auth) |
| GET | `/api/v1/auth/passkeys` | `handleListPasskeys` (Auth / passkeys) |
| POST | `/api/v1/auth/passkeys/login/finish` | `handlePasskeyLoginFinish` (Auth / passkeys) |
| POST | `/api/v1/auth/passkeys/login/options` | `handlePasskeyLoginOptions` (Auth / passkeys) |
| POST | `/api/v1/auth/passkeys/register/finish` | `handlePasskeyRegisterFinish` (Auth / passkeys) |
| POST | `/api/v1/auth/passkeys/register/options` | `handlePasskeyRegisterOptions` (Auth / passkeys) |
| DELETE | `/api/v1/auth/passkeys/{id}` | `handleDeletePasskey` (Auth / passkeys) |
| PATCH | `/api/v1/auth/passkeys/{id}` | `handleRenamePasskey` (Auth / passkeys) |
| POST | `/api/v1/auth/session` | `handleAuthSession` (Auth) |
| GET | `/api/v1/auth/status` | `handleAuthStatus` (Auth) |
| GET | `/api/v1/auth/tokens` | `handleListAPITokens` (Auth / scoped API tokens) |
| POST | `/api/v1/auth/tokens` | `handleCreateAPIToken` (Auth / scoped API tokens) |
| DELETE | `/api/v1/auth/tokens/{id}` | `handleDeleteAPIToken` (Auth / scoped API tokens) |
| POST | `/api/v1/auth/ws-ticket` | `handleCreateWSTicket` (Auth / single-use WebSocket ticket) |
| POST | `/api/v1/blobs` | `handleUploadBlob` (Blobs / CAS) |
| GET | `/api/v1/blobs/{sha256}` | `handleGetBlob` (Blobs / CAS) |
| GET | `/api/v1/bootstrap` | `handleBootstrap` (Bootstrap) |
| GET | `/api/v1/drafts` | `handleGetDrafts` (Drafts) |
| DELETE | `/api/v1/drafts/prompts/{id}` | `handleDeletePromptDraft` (Drafts) |
| PUT | `/api/v1/drafts/prompts/{id}` | `handlePutPromptDraft` (Drafts) |
| DELETE | `/api/v1/drafts/sessions/{id}` | `handleDeleteSessionDraftInput` (Drafts) |
| PUT | `/api/v1/drafts/sessions/{id}` | `handlePutSessionDraftInput` (Drafts) |
| POST | `/api/v1/facts/{sha}/undo` | `handleUndoFact` (Knowledge / reversible facts) |
| GET | `/api/v1/flows` | `handleListFlows` (Flow DAG) |
| POST | `/api/v1/flows` | `handleCreateFlow` (Flow DAG) |
| DELETE | `/api/v1/flows/{run_id}` | `handleDeleteFlow` (Flow DAG) |
| GET | `/api/v1/flows/{run_id}` | `handleGetFlow` (Flow DAG) |
| POST | `/api/v1/flows/{run_id}/cancel` | `handleCancelFlow` (Flow DAG) |
| POST | `/api/v1/flows/{run_id}/nodes` | `handleAddFlowNodes` (Flow DAG) |
| GET | `/api/v1/flows/{run_id}/nodes/{node_id}` | `handleGetFlowNodeDetail` (Flow DAG) |
| POST | `/api/v1/flows/{run_id}/nodes/{node_id}/ack` | `handleAckFlowNode` (Flow DAG, delegates to `ExecuteNodeAction`) |
| POST | `/api/v1/flows/{run_id}/nodes/{node_id}/action` | `ExecuteNodeAction` (Flow DAG, unified node action: `steer` / `ack` / `retry` / `skip` / `cancel`) |
| POST | `/api/v1/flows/{run_id}/nodes/{node_id}/cancel` | `ExecuteNodeAction` (Flow DAG, legacy alias for action `cancel`) |
| POST | `/api/v1/flows/{run_id}/nodes/{node_id}/retry` | `ExecuteNodeAction` (Flow DAG, legacy alias for action `retry`) |
| POST | `/api/v1/flows/{run_id}/nodes/{node_id}/skip` | `ExecuteNodeAction` (Flow DAG, legacy alias for action `skip`) |
| POST | `/api/v1/flows/{run_id}/nodes/{node_id}/steer` | `handleSteerFlowNode` (Flow DAG, delegates to `ExecuteNodeAction`) |
| POST | `/api/v1/incidents/ingest` | `handleIngestIncident` (Incidents) |
| POST | `/api/v1/incidents/{job_id}/resolve` | `handleResolveIncident` (Incidents) |
| GET | `/api/v1/knowledge` | `handleGetKnowledge` (Knowledge) |
| POST | `/api/v1/knowledge/facts` | `handlePostKnowledgeFact` (Knowledge) |
| DELETE | `/api/v1/knowledge/global-facts/{id}` | `handleDeleteGlobalFact` (Knowledge) |
| PUT | `/api/v1/knowledge/owner-profile` | `handlePutOwnerProfile` (Knowledge) |
| DELETE | `/api/v1/knowledge/rules/{name}` | `handleDeleteKnowledgeRule` (Knowledge) |
| PUT | `/api/v1/knowledge/rules/{name}` | `handlePutKnowledgeRule` (Knowledge) |
| GET | `/api/v1/ops` | `handleGetOps` (Ops) |
| POST | `/api/v1/ops/consolidate` | `handleOpsConsolidate` (Ops / consolidation) |
| GET | `/api/v1/ops/consolidate/status` | `handleOpsConsolidateStatus` (Ops / consolidation) |
| POST | `/api/v1/ops/gc` | `handleOpsGC` (Ops / GC) |
| GET | `/api/v1/ops/knowledge-items` | `handleListKnowledgeItems` (Ops / knowledge items) |
| POST | `/api/v1/ops/knowledge-items/{id}/archive` | `handleArchiveKnowledgeItem` (Ops / knowledge items) |
| POST | `/api/v1/ops/knowledge-items/{id}/pin` | `handlePinKnowledgeItem` (Ops / knowledge items) |
| POST | `/api/v1/ops/knowledge-items/{id}/restore` | `handleRestoreKnowledgeItem` (Ops / knowledge items) |
| GET | `/api/v1/ops/macros` | `handleListMacros` (Ops / macros) |
| POST | `/api/v1/ops/macros/{id}/archive` | `handleArchiveMacro` (Ops / macros) |
| POST | `/api/v1/ops/macros/{id}/pin` | `handlePinMacro` (Ops / macros) |
| POST | `/api/v1/ops/macros/{id}/restore` | `handleRestoreMacro` (Ops / macros) |
| POST | `/api/v1/ops/reflect` | `handleOpsReflect` (Ops / reflection) |
| GET | `/api/v1/profiles` | `handleListProfiles` (Profiles) |
| PATCH | `/api/v1/profiles/{id}` | `handlePatchProfile` (Profiles) |
| DELETE | `/api/v1/profiles/{id}/override` | `handleDeleteProfileOverride` (Profiles) |
| GET | `/api/v1/projects` | `handleListProjects` (Projects) |
| POST | `/api/v1/projects` | `handleCreateProject` (Projects) |
| DELETE | `/api/v1/projects/{id}` | `handleDeleteProject` (Projects) |
| PATCH | `/api/v1/projects/{id}` | `handlePatchProject` (Projects) |
| GET | `/api/v1/projects/{id}/config` | `handleGetProjectConfig` (Projects / config) |
| PUT | `/api/v1/projects/{id}/config` | `handlePutProjectConfig` (Projects / config) |
| PATCH | `/api/v1/proposals/{id}` | `handlePatchProposal` (Knowledge proposals) |
| POST | `/api/v1/proposals/{id}/approve` | `handleApproveProposal` (Knowledge proposals) |
| POST | `/api/v1/proposals/{id}/reject` | `handleRejectProposal` (Knowledge proposals) |
| GET | `/api/v1/sessions` | `handleListSessions` (Sessions) |
| POST | `/api/v1/sessions` | `handleCreateSession` (Sessions) |
| DELETE | `/api/v1/sessions/{id}` | `handleDeleteSession` (Sessions) |
| GET | `/api/v1/sessions/{id}` | `handleGetSession` (Sessions) |
| PATCH | `/api/v1/sessions/{id}` | `handlePatchSession` (Sessions) |
| POST | `/api/v1/sessions/{id}/compact` | `handleCompactSession` (Sessions / compaction) |
| GET | `/api/v1/sessions/{id}/evidence` | `handleGetEvidence` (Sessions / evidence) |
| GET | `/api/v1/sessions/{id}/file` | `handleGetSessionFile` (Sessions / workspace files) |
| GET | `/api/v1/sessions/{id}/file/raw` | `handleGetSessionFileRaw` (Sessions / workspace files) |
| GET | `/api/v1/sessions/{id}/files` | `handleListSessionFiles` (Sessions / workspace files) |
| POST | `/api/v1/sessions/{id}/handoff` | `handleHandoffSession` (Sessions / handoff) |
| POST | `/api/v1/sessions/{id}/handoff-reply` | `handleHandoffReply` (Sessions / handoff) |
| POST | `/api/v1/sessions/{id}/messages` | `handlePostMessage` (Sessions / turns) |
| PATCH | `/api/v1/sessions/{id}/model` | `handlePatchSessionModel` (Sessions / model) |
| PATCH | `/api/v1/sessions/{id}/project` | `handlePatchSessionProject` (Sessions / project binding) |
| DELETE | `/api/v1/sessions/{id}/queue/{queue_id}` | `handleDeletePromptQueueItem` (Sessions / prompt queue) |
| POST | `/api/v1/sessions/{id}/review` | `handleSessionReview` (Sessions / review) |
| POST | `/api/v1/sessions/{id}/rewind` | `handleRewindSession` (Sessions / rewind) |
| GET | `/api/v1/sessions/{id}/share-links` | `handleListShareLinks` (Sessions / guest share links) |
| POST | `/api/v1/sessions/{id}/share-links` | `handleCreateShareLink` (Sessions / guest share links) |
| DELETE | `/api/v1/sessions/{id}/share-links/{link_id}` | `handleDeleteShareLink` (Sessions / guest share links) |
| DELETE | `/api/v1/sessions/{id}/side-session` | `handleDeleteSideSession` (Sessions / side session) |
| GET | `/api/v1/sessions/{id}/side-session` | `handleGetSideSession` (Sessions / side session) |
| POST | `/api/v1/sessions/{id}/side-session` | `handleCreateOrGetSideSession` (Sessions / side session) |
| POST | `/api/v1/sessions/{id}/stop` | `handleStopSession` (Sessions) |
| POST | `/api/v1/sessions/{id}/unlock` | `handleUnlockSession` (Sessions) |
| DELETE | `/api/v1/settings` | `handleDeleteSettings` (Settings) |
| GET | `/api/v1/settings` | `handleGetSettings` (Settings) |
| PATCH | `/api/v1/settings` | `handlePatchSettings` (Settings) |
| DELETE | `/api/v1/settings/credentials/{engineID}` | `handleDeleteEngineCredential` (Settings / credentials) |
| PUT | `/api/v1/settings/credentials/{engineID}` | `handlePutEngineCredential` (Settings / credentials) |
| POST | `/api/v1/settings/credentials/{engineID}/test` | `handleTestEngineCredential` (Settings / credentials) |
| GET | `/api/v1/share/{token}` | `handleGetSharedSession` (Public read-only guest share view) |
| GET | `/api/v1/share/{token}/blobs/{hash}` | `handleGetSharedBlob` (Public read-only guest share evidence blob) |
| POST | `/api/v1/skills/trial` | `handleMountTrialSkill` (Skills) |
| GET | `/api/v1/stream` | `handleStreamWS` (WebSocket stream) |
| GET | `/api/v1/swarms` | `handleListSwarms` (Swarm) |
| POST | `/api/v1/swarms` | `handleStartSwarm` (Swarm) |
| DELETE | `/api/v1/swarms/{id}` | `handleDeleteSwarm` (Swarm) |
| GET | `/api/v1/swarms/{id}` | `handleGetSwarm` (Swarm) |
| POST | `/api/v1/swarms/{id}/control` | `handleControlSwarm` (Swarm) |
| GET | `/api/v1/tasks` | `handleListTasks` (Scheduled tasks) |
| PATCH | `/api/v1/tasks/{id}` | `handlePatchTask` (Scheduled tasks) |
| DELETE | `/api/v1/tasks/{id}/override` | `handleDeleteTaskOverride` (Scheduled tasks) |
| POST | `/api/v1/tasks/{id}/run` | `handleRunTask` (Scheduled tasks) |
| POST | `/api/v1/webhooks/{provider}` | `handleWebhook` (Webhooks) |
| POST | `/api/v1/workers/stop-all` | `handleStopAllWorkers` (Workers) |

### Session Compaction Contract

`POST /api/v1/sessions/{id}/compact` (`handleCompactSession`) runs **in-place Stage 2 context
compaction** on the existing session rather than creating a successor session (contrast
`POST /api/v1/sessions/{id}/handoff`, which summarizes into a new `source = 'handoff'` session).
An empty JSON body `{}` is required. The response body is
`{session_id, compacted_through_turn, before_context_pct, after_context_pct, pruned_turns,
summarizer_used, already_compacted, summary, trigger}` (`trigger` is `manual` for this endpoint,
`auto_threshold` for threshold-triggered Stage 2 compaction, and `auto_stage1` for the 0-LLM-token
Stage 1 Pre-Compaction Gate).

Status codes:

- **`200`** — compaction committed, persisted as an `events` row with `kind = 'state_delta'` whose
  `payload_json` contains `"kind":"context_compaction"` (the summary lives in `summary_text`,
  capped at `<= 16 KiB`), clearing `acp_session_ref` / `frozen_prefix_sha256` and resetting
  `context_usage_pct` to `after_context_pct`.
  - **`already_compacted: true`** is the idempotent no-op (still `200`): a checkpoint already
    covers `compacted_through_turn`, or the session has no uncompacted turn events at all. No
    event is written on this path.
  - **Stage 1 fail-open**: when the resolved `handoff` feature-slot model is unavailable or the
    summarizer errors, the endpoint still returns `200` with `summarizer_used: false` and the
    truncated Stage 1 digest as the summary.
  - **Stage 1 Pre-Compaction Gate (`trigger: "auto_stage1"`)**: automatic compaction runs the
    zero-LLM-token Stage 1 pruning pass first. When pruning alone drops estimated usage to
    `<= handoff_threshold_pct - CompactionHysteresisMarginPct` (`10`), Stage 2 LLM summarization is
    skipped entirely and the checkpoint is persisted with `trigger: "auto_stage1"` and
    `summarizer_used: false` (0 summarizer tokens spent). The gate commits the Stage 1 digest
    **only when the rendered digest already fits the summary cap**
    (`len(stage1Input) <= maxCompactionSummaryBytes`, `16 KiB`); a larger digest **falls through to
    Stage 2 LLM summarization**, so recent turns are never silently truncated away by a Stage 1
    commit.
  - **Auto-compaction cooldown (`MinTurnsBetweenAutoCompactions = 2`)**: consecutive automatic
    compactions are separated by at least 2 turns; the cooldown is bypassed only at the emergency
    level `min(handoff_threshold_pct + 10, 95)`.
  - **Prune window normalization**: `prune_after_turns <= 0` normalizes to
    `acp.DefaultPruneAfterTurns` (`8`) on every path (ACP replay and server compaction alike), so a
    zero or negative value can never diverge into split pruning behavior between the two.
  - **Stage 2 summarizer isolation & dedicated compaction lane (`SubprocessLaneCompaction`)**: Stage 2
    summarization binds the short-lived `handoff-compact-*` session with `DisableAllTools: true`
    (no MCP servers; every tool denied) on the isolated 1-slot `acp.SubprocessLaneCompaction` lane
    (outside `max_concurrent_subprocesses`), preserving the configured `handoff` model and effort
    verbatim so main-lane saturation can never starve compaction.
  - **Post-idle background auto-compaction & single publish**: when an interactive turn finishes
    with an **empty `prompt_queue`**, the turn transitions `running -> idle` and publishes
    `assistant_message` + `session_updated` (`reason: "turn_idle"`) immediately, then schedules
    automatic compaction asynchronously in the background (tracked on the server shutdown wait
    group, canceled on Stop, Archive (`PATCH /api/v1/sessions/{id}` -> `archived`), Delete,
    Rewind, manual `/compact`, or the next user turn, and committing safely under
    `LockSessionMutationContext` with a `curTurnCount == throughTurn` CAS; background
    auto-compaction publishes `state_delta` + `session_updated` (`reason: "compacted"`) with
    commit-time `updated_at` before releasing `LockSessionMutationContext`).
    When `prompt_queue` is **non-empty**, auto-compaction still runs on `SubprocessLaneCompaction`
    before dequeuing Turn `N+1`. By default (`execution.compaction_timeout_s = 0`), Stage 2
    auto-compaction imposes no artificial wall-clock deadline (user Stop / lifecycle interrupts /
    daemon drain cancel it; the engine `activity_timeout_s` watchdog bounds liveness), and its
    deferred `state_delta` publish is `sync.Once`-guarded so the compaction event is published
    exactly once after the turn's `assistant_message` event.
  - **Detached post-commit reset**: after commit, `ResetSessionForReplay` runs on a detached
    `context.WithoutCancel` `10s` context, unconditionally clears persisted `acp_session_ref` /
    `frozen_prefix_sha256` plus in-memory session and context-pressure state, and joins failures
    without masking a prior `StopSession` or DB error with `ErrSessionNotFound` (a committed
    checkpoint is never turned into a failed request).
  - **Event-byte context estimation**: `estimateContextPctFromEventBytes` measures exact UTF-8
    bytes (`LENGTH(CAST(... AS BLOB))`), counts spilled `> 16 KiB` text CAS blobs and
    `payload_json["full_text"]` once (no summary-preview double count), and excludes binary
    non-`text/*` user attachments (e.g. PNG/PDF).
- **`404` `not_found`** — unknown session id.
- **`409` `session_busy`** — the session has an active turn (`running` / `waiting_exec`), or
  `turn_count` advanced while the summary was being generated (the transaction rolls back with
  zero compaction events).
- **`409` `session_archived`** — the session is archived.
- **`422` `side_session_read_only`** — side sessions are strictly read-only.

### Session Handoff Contract

`POST /api/v1/sessions/{id}/handoff` (`handleHandoffSession`) summarizes the session into a **new
successor session** (`source = 'handoff'`, `parent_session_id` linked) rather than compacting in
place (contrast `POST /api/v1/sessions/{id}/compact`). The body is decoded with
`decodeStrictJSON(w, r, &req, true)` where `req` is an empty struct: an empty JSON object `{}` or
an empty body is accepted, and any unknown field is rejected with `400` `bad_request`. The response
body is `{parent_session_id, successor_session_id, pruned_turns, summary}`.

- **Structured Turn 0 checkpoint**: the successor's Turn 0 `events` row is persisted as
  `kind = 'state_delta'` with `payload_json`
  `{"kind":"handoff_summary","parent_session_id":"<parent id>","pruned_turns":<int>}` — the same
  structured-payload convention used by `context_compaction` — and the identical payload is
  published on the EventBus for that row.
- **`summary_text` stays the replay seed**: the summary continues to live in `summary_text` and is
  injected once as the successor's Turn 1 replay seed; it is intentionally **not** rendered as a
  chat timeline card (the chat UI suppresses `handoff_summary` `state_delta` records).
- **Errors**: `404` `not_found` (unknown session id), `409` `session_busy` (session `running` /
  `waiting_exec`), `422` `side_session_read_only` (side sessions cannot hand off).

### Unified Flow Node Action Contract

`POST /api/v1/flows/{run_id}/nodes/{node_id}/action` accepts
`{"action": "steer" | "ack" | "retry" | "skip" | "cancel", "text": "..."}` (`text` is required for
`steer`; `ack` accepts an empty body) and dispatches through the single server-side
`ExecuteNodeAction` entry point, which owns all validation, secret redaction, and error mapping
(`404 not_found` for an unknown run/node, `409 invalid_node_state` / `flow_already_running` for
illegal node states, `503 draining` when retrying while the server drains, `503 unavailable` when no
Flow engine is configured, `400 bad_request` for an unknown or incomplete action). The legacy
sub-routes `/steer` (carrying `action` + `text`, defaulting to `steer` when `action` is empty),
`/ack`, `/retry`, `/skip`, and `/cancel` are thin adapters that delegate to the same
`ExecuteNodeAction` implementation, so all six paths share identical side effects: `steer` enqueues
or injects mid-turn text, `retry` re-queues a node (and resumes the run when it completes),
`skip` marks the node skipped and resumes the run, `cancel` stops the node worker, and `ack`
resolves a failed node (`resolution_state: "acked"`).

### Session Pinning Contract (`PATCH /api/v1/sessions/{id}`)

`PATCH /api/v1/sessions/{id}` accepts an optional `pinned` boolean alongside the existing
`title` / `mode` / `unattended_mode` / `repro_evidence_ref` / `attention_state` fields:

- `pinned: true` sets `pinned_at = COALESCE(pinned_at, now)` (an already pinned session keeps its
  original timestamp), `pinned: false` clears `pinned_at = NULL`, and neither path modifies
  `updated_at`. Omitting `pinned` leaves `pinned_at` untouched.
- Archiving a session (`attention_state = "archived"`) clears `pinned_at`; pinning an archived
  session or a side session (`source = "side_session"`) returns `422`. Automatic expiry archiving
  (`AutoArchiveExpiredSessions`) skips pinned sessions (`pinned_at IS NULL OR pinned_at <= 0`), so a
  pinned session is never silently archived while manual/API archiving still clears `pinned_at`.
- Every session payload — `GET /api/v1/bootstrap` (`sessions` buckets), `GET /api/v1/sessions`,
  `GET /api/v1/sessions/{id}`, and `PATCH /api/v1/sessions/{id}` — carries `pinned` (bool) and
  `pinned_at` (optional `int64` Unix seconds, omitted or `null` when unpinned).
- When the effective pin state actually changes (pin, unpin, or archiving a pinned session), the
  server broadcasts an ephemeral `seq == 0` WS `session_updated` event with `reason: "pinned"`; a
  no-op re-pin or re-unpin publishes nothing. The frame carries no session payload, so receiving
  clients re-synchronize through `loadBootstrap(true)` rather than trusting the frame.
- The pin `UPDATE` carries the archive / side-session guard in its `WHERE` clause, so a concurrent
  `PATCH {"attention_state":"archived"}` and `PATCH {"pinned":true}` can never leave a row that is
  both archived and pinned; the losing request still answers `422`.

### Session Unlock Contract (`POST /api/v1/sessions/{id}/unlock`)

`POST /api/v1/sessions/{id}/unlock` accepts `{"guidance": "..."}` (strict single-object JSON,
unknown fields rejected):

- **`400` `bad_request`** — `guidance` is blank after `TrimSpace` (zero side effects, row
  untouched).
- **`404` `not_found`** — unknown session id.
- **`200`** — the session is hard-locked: a **single transactional CAS** (`BEGIN` on the writer
  connection) runs `UPDATE sessions SET consecutive_gate_failures = 0, attention_state = CASE
  WHEN attention_state = 'handoff' THEN 'handoff' ELSE 'idle' END, attention_summary = CASE WHEN
  attention_state = 'handoff' THEN attention_summary ELSE NULL END, updated_at = ? WHERE id = ?
  AND attention_state NOT IN ('running', 'waiting_exec', 'archived') AND (attention_state =
  'blocked' OR consecutive_gate_failures >= 3)` and commits only when it matched a row, so the
  symmetric `attention_state = 'blocked'` **or** `consecutive_gate_failures >= 3` predicate (the
  same one the Policy Broker uses to hard-lock) is decided atomically. `attention_state` is
  normalized back to `'idle'` with `attention_summary = NULL` **except** for a session still
  waiting on a handoff card (`attention_state = 'handoff'`): its `'handoff'` state and
  `attention_summary` survive so an unanswered `pending` handoff card is never orphaned while the
  strike counter still clears. On success the request also resets the in-memory policy context
  (`consecutive_gate_failures = 0`, `replan_required = false`), appends the
  `<system-state-delta>` unlock guidance notice whose wording is **mode-specific** — `3-Strike
  lock cleared by user. Guidance: <guidance>` when the pre-unlock strike count was `>= 3`,
  otherwise `Session lock cleared by user. Guidance: <guidance>` — after rewriting every embedded
  `</system-state-delta>` (case-insensitive) to `<\/system-state-delta>` so guidance can never
  break out of the wrapper, records a `state_delta` event whose `payload_json` is
  `{"kind":"human_unlock","guidance":...,"prior_strikes":...,"prior_summary":...}` (raw guidance
  for audit fidelity), resolves the `session:<id>` outbox row, and publishes an ephemeral
  `seq == 0` WS `session_updated` frame with `reason: "unlocked"` on the `EventBus` (in addition
  to the persisted `human_unlock` state delta) so every client refreshes the lock card. Response
  body: `{unlocked: true, session_id, consecutive_gate_failures: 0, state_delta}`.
- **`409`** — the guarded `UPDATE` matched no row and the session's `attention_state` is re-read
  and classified **inside the same writer transaction** (no TOCTOU window between the CAS and the
  classification), always with **zero side effects** (no `state_delta` / `human_unlock` event, no
  policy or ACP mutation, no `session_updated` frame):
  - **`409` `session_busy`** — the session is `running` or `waiting_exec`.
  - **`409` `session_archived`** — the session is archived.
  - **`409` `session_not_blocked`** — the session is neither `blocked` nor at `>= 3` strikes
    (e.g. an already unlocked `idle` session); the current `attention_state` is echoed in the
    message.

Related session-lifecycle behavior on the same channel and on the send path:

- **Send symmetry**: `POST /api/v1/sessions/{id}/messages` rejects a non-archived, non-`blocked`,
  non-flow-worker session with `consecutive_gate_failures >= 3` using `409 session_locked`
  (`session is locked after 3 consecutive gate failures; unlock via POST
  /api/v1/sessions/{id}/unlock`) — enforced both in the pre-transaction validation and inside
  `claimSendTurnTx`, so an idle row that never moved to `'blocked'` cannot be chatted past while
  flow worker sessions (whose strikes are flow-engine owned) keep their send path.
- A failed handoff `verify_probe` (`recordHandoffProbeFailure`) transitions the session to
  `attention_state = 'blocked'` (`attention_summary = "verify_probe failed (exit N)"`) only when
  its narrowed `UPDATE ... WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec',
  'archived')` actually changed a row (`RowsAffected() > 0`); only that real blocked transition
  publishes `session_updated` with `reason: "probe_blocked"`.
- A fixture-mode / worker-less `verify_probe` pass that returns the session to `idle` publishes
  `session_updated` with `reason: "handoff_resolved"` when its `UPDATE` matched a row.
- Returning flow worker sessions (`source = 'flow'` or non-empty `flow_node_id`) to `idle` —
  both `finalizeFlowSessionIdle` (per-node completion, one `UPDATE ... WHERE id = ? AND
  attention_state IN ('running', 'waiting_exec', 'errored', 'blocked', 'handoff')`) and
  `recoverInterruptedSessions` (daemon startup) — resets `consecutive_gate_failures = 0`
  alongside clearing `attention_state`/`attention_summary`, so a flow worker never carries stale
  strikes into a later node or a retried run. `recoverInterruptedSessions` additionally sweeps
  legacy flow worker rows already parked in `'idle'` with leftover strikes and zeroes their
  counter, while interactive sessions keep their strike count across the daemon restart.
- `GateRunner.setSessionAttention` writes with the NULL-safe guard
  `WHERE id = ? AND COALESCE(attention_state, '') != 'archived' AND COALESCE(source, '') != 'flow'
  AND TRIM(COALESCE(flow_node_id, '')) = ''`, so archived sessions stay terminal and flow workers
  stay flow-engine owned.

### Runtime Attention-State Reconciliation Contract

To prevent sessions from remaining stranded in `running` or `waiting_exec` after transient DB
contention, crashed sub-operations, or missed cleanup paths, the server runs a periodic runtime
reconciler (`StartAttentionReconciler` invoking `ReconcileStaleRunningSessions` every **30s**
with a **15s** grace window past `updated_at`):

- **4-plane liveness verification**: a candidate `running` / `waiting_exec` row older than the
  grace window is healed **only** when all four runtime owners confirm the session is inactive:
  1. `SessionCoordinator.ActiveDispatch` reports no active dispatch handle,
  2. `WorkerManager.HasActiveTurn` reports no in-flight ACP turn,
  3. the optional `HasActiveSessionExec(sessionID, leaseID string) bool` capability (implemented by
     `LocalExecutor`, `HttpOffloadBroker`, and `*gate.ExecutionRouter` and inspected via
     `sessionExecInspector` / `backendUnwrapper` — not a mandatory method on `gate.ExecutionBackend`)
     reports no active/queued exec lease (falling back to a session-wide active-job scan when
     `leaseID != ""` misses), and
  4. SQLite reports no active (`queued` / `running`) Flow node bound to the session.
- **5-tuple CAS & notification**: healing executes an atomic 5-tuple compare-and-swap on
  `(id, attention_state, turn_count, updated_at, COALESCE(execution_lease_id, ''))`
  (`running`/`waiting_exec` -> `idle`) that clears `execution_lease_id = NULL`,
  `acp_session_ref = NULL`, and `frozen_prefix_sha256 = NULL` so a concurrent newly dispatched turn,
  state change, or same-second lease rotation can never be clobbered. On a matched row
  (`RowsAffected() > 0`), the reconciler publishes an ephemeral `seq == 0` WS `session_updated`
  frame with `reason: "reconciled_idle"` and triggers queued-prompt drain for any pending
  `prompt_queue` items on that session.

### Draft Input Tombstone & Non-Resurrection Contract (`GET /api/v1/drafts`, `PUT/DELETE /api/v1/drafts/sessions/{id}`, `PUT/DELETE /api/v1/drafts/prompts/{id}`)

Shared unsent session reply buffers in `session_draft_inputs` use empty-row tombstones instead of
row deletion so a cleared draft can never be resurrected by a stale hydration or WS upsert. No
schema migration is required (`CurrentSchemaVersion` stays `14`): a tombstone is the existing row
with `text = ''`, `attachments_json = '[]'`, and `updated_at` set to the effective deletion
millisecond timestamp. `ListSessionDraftInputs` (serving `GET /api/v1/drafts` and `/api/v1/bootstrap`
`session_inputs`) excludes empty rows (`WHERE trim(text) != '' OR (trim(attachments_json) != '' AND
trim(attachments_json) != '[]')`).

- **`updated_at` bounds (`MaxDraftUpdatedAtMs = 4102444800000`, `2100-01-01T00:00:00Z`)** —
  query-parameter `updated_at` values (`?updated_at=` on `DELETE /api/v1/drafts/sessions/{id}` and
  `DELETE /api/v1/drafts/prompts/{id}`) must fall in `1..MaxDraftUpdatedAtMs`; JSON-body
  `updated_at` values (`PUT /api/v1/drafts/sessions/{id}` and `PUT /api/v1/drafts/prompts/{id}`)
  must fall in `0..MaxDraftUpdatedAtMs` (`0` = unset / server-assigned). Malformed, non-integer,
  exponent, overflowing, negative, zero (query), or above-maximum values return **`400`
  `bad_request`** (`invalid updated_at`) with zero side effects and zero WS broadcasts.
- **`DELETE /api/v1/drafts/sessions/{id}`** — optionally accepts `?updated_at=<int64>` (Unix
  milliseconds in `1..MaxDraftUpdatedAtMs`; malformed or out-of-range values return **`400`
  `bad_request`** with zero side effects). When supplied, the
  tombstone is written only when the session has no stored row or
  `updated_at >= existing.updated_at` (**delete wins on equal milliseconds**); a strictly older
  `updated_at` leaves the row untouched and reports `stale: true`. When `updated_at` is omitted the
  server forces an overflow-safe monotonic tombstone timestamp
  (`max(nowMs, existing.updated_at + 1)`, saturating at `MaxDraftUpdatedAtMs` so a stored maximum
  timestamp can never wrap int64), so an unconditional clear always wins. Response:
  `200 {"deleted": <bool>, "session_id": "...",
  "updated_at": <effective int64 ms>, "stale": <bool>}`, where `deleted` reports whether a
  previously non-empty draft was cleared and `updated_at` is the effective stored tombstone
  timestamp (echoing the existing row timestamp when stale). A `drafts_updated` event (`seq == 0`,
  `scope: "session_input"`, `op: "delete"`, `session_id`, `updated_at`, `source_client_id`) is
  broadcast **only when the tombstone was applied**; stale or no-op clears broadcast nothing.
- **`PUT /api/v1/drafts/sessions/{id}`** — JSON-body `updated_at` must fall in
  `0..MaxDraftUpdatedAtMs` (`> MaxDraftUpdatedAtMs` or negative returns **`400` `bad_request`** with
  zero side effects). An empty `text` (blank after `TrimSpace`) with zero
  `attachments` delegates to the exact same guarded tombstone path as `DELETE` (honoring
  `updated_at` stale rejection, the overflow-safe forced monotonic timestamp when `updated_at` is
  omitted, the delete-style `{session_id, deleted, updated_at[, stale]}` response payload, and the
  `drafts_updated` delete broadcast only when applied); `deleted` matches `DELETE` semantics
  (`true` when a previously non-empty draft existed, `false` when no stored draft existed or the
  row was already an empty tombstone). A non-empty upsert is applied only when
  `updated_at` is newer than the stored row, or equal to a stored **live** (non-empty) row; it is
  rejected as stale when `updated_at < existing.updated_at` or when
  `updated_at == existing.updated_at` against an empty tombstone row (**delete wins on equal
  milliseconds**). Stale non-empty writes return `200 {"session_id": "...", "stale": true}`
  without modifying SQLite and without broadcasting `drafts_updated`; applied upserts return
  `200 {"session_id": "...", "input": {...}}` and broadcast `drafts_updated` (`scope:
  "session_input"`, `op: "upsert"`, `session_id`, `input`, `source_client_id`).
- **`DELETE /api/v1/drafts/prompts/{id}`** — optionally accepts `?updated_at=<int64>` (Unix
  milliseconds in `1..MaxDraftUpdatedAtMs`; malformed or out-of-range values return **`400`
  `bad_request`** with zero side effects). When supplied, the row is deleted only when it does not
  exist or `updated_at >= existing.updated_at`; a strictly older `updated_at` leaves the draft
  untouched and returns `200 {"deleted": false, "id": "...", "updated_at": <stored ms>, "stale":
  true}` with **zero** WS events. Applied deletes return `200 {"deleted": <bool>, "id": "...",
  "updated_at": <effective ms>, "stale": false}` (omitted `updated_at` forces an overflow-safe
  monotonic deletion timestamp) and broadcast `drafts_updated` (`seq == 0`, `scope: "prompt"`,
  `op: "delete"`, `id`, `updated_at`, `source_client_id`), with `updated_at` present in both the
  JSON response and the WS broadcast.
- **`PUT /api/v1/drafts/prompts/{id}`** — JSON-body `updated_at` must fall in
  `0..MaxDraftUpdatedAtMs` (out of range returns **`400` `bad_request`** with zero side effects);
  the consumed-draft guard still returns `200 {"consumed": true, "session_id": "..."}` without
  writing or broadcasting. Stale upserts (`updated_at < stored`) update `0` rows via
  `Store.UpsertPromptDraftIfNotConsumed`, skip `SyncBlobRefsTx` (preserving newer `blob_refs`),
  emit `0` `drafts_updated` WS frames, and return `200 {"draft": ..., "stale": true}`; applied
  upserts return `200 {"draft": ...}` and broadcast `drafts_updated` (`scope: "prompt"`,
  `op: "upsert"`). `sharedPromptDraftView` (persisted in `prompt_drafts.payload_json` with
  no schema bump beyond v15 and returned by `PUT /api/v1/drafts/prompts/{id}`, `GET /api/v1/drafts`,
  `GET /api/v1/bootstrap` `prompt_drafts`, and WS `drafts_updated` `scope: "prompt"`) carries
  nullable `plan_swarm_review_rounds` and `impl_swarm_review_rounds` (`null` = inherit, `-1` =
  unlimited, `0..50` = finite cap) alongside pre-session draft settings (`mode`, `unattended_mode`,
  `model_id`/`engine_id`/`behavior_profile_id`, `effort`, `linked_project_ids`,
  `user_overridden_controls`). Non-nil `plan_swarm_review_rounds` and `impl_swarm_review_rounds`
  values are validated with `config.IsValidSwarmReviewRounds`; invalid values return **`422`
  `invalid_review_rounds`** with zero SQLite or `EventBus` side effects. Legacy
  `prompt_drafts.payload_json` rows lacking those keys remain backward-compatible and decode as
  `null`.
- **`POST /api/v1/sessions/{id}/messages` send-clear** — the endpoint rejects a blank trimmed
  `content` with **`400` `bad_request`** (`content must not be empty`), so attachment-only sends
  never reach the send path and there is **no** attachments-only draft clear. After accepting any
  delivery branch (`send`, `steer`, or `queue`), the server calls `ClearMatchingSessionDraftInput`,
  which runs atomically inside a **single SQLite write transaction** and clears the stored
  `session_draft_inputs` row only when its trimmed text is non-empty and matches the submitted
  non-empty trimmed text, so a concurrent `PUT` carrying different text can never be clobbered.
  When applied, the tombstone advances through the overflow-safe forced monotonic path and
  `drafts_updated` is broadcast (`scope: "session_input"`, `op: "delete"`, `session_id`,
  `updated_at`, empty `source_client_id`); a non-matching or empty stored draft is left untouched
  with no broadcast, and lookup/clear errors are reported via `reportErr` without failing the
  message request.
- **Non-resurrection on read/merge** — tombstone rows are excluded from `GET /api/v1/drafts` and
  `GET /api/v1/bootstrap` `session_inputs`; clients keep persisted local tombstones
  (`ace_lab_session_input_tombstones_v1` / `ace_lab_prompt_draft_tombstones_v1`) and ignore stale
  `mergeServerDrafts` / `applyRemoteDraftEvent` upserts whose `updated_at` is at or behind the
  tombstone, so cleared drafts never reappear and never re-light the sidebar `Draft` /
  `書きかけ` badge.

### Swarm Review Rounds Contract (Settings / Projects / Sessions)

Planning and implementation Swarm review rounds are governed by one shared value domain and one
resolution precedence (**`session > target project > global`**):

- **Value domain** — `-1` = unlimited (review rounds repeat until `0` actionable findings remain,
  guarded by the gate's cumulative finding-signature stagnation guard and `MaxSwarmReviewRounds`
  circuit breaker), `0` = disabled (no auxiliary review swarm is launched or reused; for
  `impl_swarm_review_rounds` the clean-context 2-stage reviewer still runs with the default `2`
  auto-return repair rounds when triggered by `review_strictness` / diff threshold), `1..50` =
  finite cap on review rounds with a **mandatory early stop** as soon as `0` actionable findings
  remain. Any other value (e.g. `-2`, `51`) is invalid.
- **Defaults** — global `plan_swarm_review_rounds = 1` and `impl_swarm_review_rounds = 2`.
- **Inheritance & multi-project target resolution** — each lower scope stores a nullable override:
  `null` (or omission on `PATCH`) inherits from the parent scope, so an explicit target-project
  override wins over the global setting and an explicit session override wins over both. When an
  interactive session targets a linked project via `ace_swarm_start(primary_project_id=...)` or
  `ace_flow_create` / `ace_flow_add_nodes`, `SwarmReviewPolicyProvider(sessionID, targetProjectID)`
  resolves overrides using `session override > target project override > global` (falling back to
  the session's `primary_project_id` when `targetProjectID` is omitted). Bound-project
  authorization (`primary + linked`) applies fail-closed to **all** explicit `project_id` fields
  across **all** node kinds (`agent`, `exec`, `select`), `linked_project_ids`
  (`args.LinkedProjectIDs`), and top-level `primary_project_id` on `ace_swarm_start`,
  `ace_flow_create`, and `ace_flow_add_nodes` **before** policy resolution and gate/budget checks,
  failing closed with zero side effects. An explicit `0` is a real value (disable), never an
  inherit sentinel.
- **Legacy compatibility** — `review_swarm_enabled = false` keeps its historical effect by zeroing
  the global implementation-scope baseline (review Swarm disabled), while explicit target-project
  or session `impl_swarm_review_rounds` overrides still take precedence.
- **Per-scope runtime isolation & schema stability** — planning and implementation Swarm round
  budgets, clean early-stop flags, committed credits, pre-`StartRun` reservations
  (`PendingSwarmStarts`), and carry-forward state are tracked per server-derived structural scope
  in in-memory `SessionState` (`PlanScopes`, `ReviewScopes`, `FlowScopes`, `SwarmRunScopes`,
  `PendingSwarmStarts`), never as single session-wide scalars. No new SQLite schema migration is
  required (the v14 `plan_swarm_review_rounds` / `impl_swarm_review_rounds` columns remain
  unchanged under `CurrentSchemaVersion = 15`, `v1..v15`).
- **Dynamic `<swarm-review-policy>` tail & worktree-scoped Gate reuse** — the ACP dynamic
  `<swarm-review-policy>` tail keeps the exact single-project format when no linked project
  differs, and appends deterministically sorted `; per-scope overrides: <pid>(plan=...,impl=...)`
  when linked projects resolve to different effective policies (preserving Layer A prefix cache
  invariance). `swarm.RunSummary` and `mcp.SwarmRunSummary` carry `worktree_path`, and
  `completedReviewSwarmReuse(ctx, sessionID, worktreePath)` canonicalizes worktree paths to their
  Git worktree top-level root (or clean canonical path), evaluates only the newest
  `review`/`final_review` run matching the target canonical worktree (scanning up to 200 runs),
  fails closed when `worktreePath != ""` and a candidate run has empty `WorktreePath` (skipping
  runs whose summary and `GetRun` `info.WorktreePath` are both empty, and rejecting empty
  `info.WorktreePath` after `GetRun`), fails closed when that newest matching run is non-`done`,
  and verifies `info.WorktreePath == wantWT` before returning `(run_id, fingerprint)`.

Per-endpoint surface:

- **`GET/PATCH/DELETE /api/v1/settings`** (and MCP **`ace_settings_update`**) — persist and return
  `plan_swarm_review_rounds` and `impl_swarm_review_rounds` (defaults `1` / `2`, domain `-1` or
  `0..50`). Out-of-range or non-integer input is rejected with **`422`** and zero side effects;
  `DELETE` (Factory Reset) restores the defaults.
- **`GET/POST/PATCH /api/v1/projects`** — every project payload carries nullable
  `plan_swarm_review_rounds` and `impl_swarm_review_rounds` (`null` = inherit global, `-1` or
  `0..50` = explicit override). `POST` and `PATCH` reject invalid values with **`422`** and zero
  side effects.
- **`GET/POST/PATCH /api/v1/sessions`** — every session payload carries the nullable overrides
  `plan_swarm_review_rounds` and `impl_swarm_review_rounds` (`null` = inherit project/global) plus
  the resolved **`effective_plan_swarm_review_rounds`** and
  **`effective_impl_swarm_review_rounds`**. `POST` and `PATCH` accept the override fields, reject
  invalid values with **`422`** and zero side effects, and reject any attempt to set them on a
  side session with **`422`**. The `POST /api/v1/sessions` idempotency request hash includes both
  `plan_swarm_review_rounds` and `impl_swarm_review_rounds`, so two otherwise-identical create
  requests that differ only in review rounds never collide as duplicates.
- **`GET /api/v1/drafts`, `PUT /api/v1/drafts/prompts/{id}`, `GET /api/v1/bootstrap` (`prompt_drafts`), and WS `drafts_updated` (`scope: "prompt"`)** —
  `sharedPromptDraftView` persists nullable `plan_swarm_review_rounds` and
  `impl_swarm_review_rounds` (`null` = inherit, `-1` = unlimited, `0..50` = finite cap) inside
  `prompt_drafts.payload_json` (no schema bump beyond v15). `PUT /api/v1/drafts/prompts/{id}`
  validates non-nil values via `config.IsValidSwarmReviewRounds`, returning **`422`
  `invalid_review_rounds`** with zero DB or `EventBus` side effects, and legacy
  `prompt_drafts.payload_json` rows lacking those keys decode cleanly as `null`.

`skip` provenance and guards (see `docs/contracts/timeouts.md` Part C): an MCP-initiated skip
(`ace_flow_node_action` with `action = "skip"`) requires a non-empty `reason`, tags the node
`[mcp_skip]`, and is refused (`409 invalid_node_state`) while the target is a `running` `exec`
node. Operator skips from the Web UI stay allowed without a reason and tag `[ui_skip]`; automatic
downstream skips on a failed upstream are applied by the Flow engine with the tag `[auto_cascade]`.

### Phase 2.1 Auth Scopes, WS Tickets, Guest Share Links, Strict Origin & IPC Session Binding

- **Fail-closed non-loopback startup (`config.ValidateNonLoopbackAuth`)** — whenever the effective
  `listen_addr` or non-empty `compat_status_listen` (including `--listen` / `--compat-listen` CLI
  overrides in both `ace-lab check-config` and `ace-lab daemon`) binds outside loopback (`127.0.0.1`,
  `::1`, `localhost`), startup fails closed with `ErrInvalidConfig` and zero side effects (before
  acquiring `leader.lock` / `gc.lock` or opening `blobs/` / `core.db`) unless both a regular
  non-symlink `auth_token_file` and explicit `allowed_origins` are configured.
- **Scoped API tokens (`POST/GET /api/v1/auth/tokens`, `DELETE /api/v1/auth/tokens/{id}`)** —
  tokens carry prefix `acelab_tok_`, store only their SHA-256 hash in `api_tokens` (schema v15),
  and authorize strictly against canonical scopes: `admin`, `session:read`, `session:steer`,
  `session:unlock`, `session:write`, `flow:write`, `config:write`, and `ops:write`. All
  `/api/v1/auth/tokens` CRUD endpoints (including `POST /api/v1/auth/tokens`) require `admin` scope
  (or the master token), while `handleCreateAPIToken` continues to enforce narrowing-only expiry and
  scope checks for expiring `admin` tokens (clamping omitted expiry to the caller's `ExpiresAt`,
  rejecting expiry escalation with `403 expiry_escalation`, and rejecting global scopes on
  session-bound tokens). Optional `session_id` binding enforces fail-closed isolation: session-bound
  tokens are restricted strictly to matching session endpoints (`/api/v1/sessions/{id}...`),
  `/api/v1/stream`, and `/api/v1/auth/ws-ticket`, and global scopes (`admin`, `flow:write`,
  `config:write`, `ops:write`) are disallowed on session-bound tokens. TTL overflow is rejected
  fail-closed at creation; `TouchAPITokenLastUsed` updates are throttled (`>= 60s` interval) to
  avoid write amplification; revoking a token immediately invalidates any pending WebSocket tickets
  minted by that token; revoked or expired tokens fail closed with `401` (`token_revoked` /
  `token_expired`), and missing scope fails closed with `403`.
- **Single-use WebSocket ticket exchange (`POST /api/v1/auth/ws-ticket`)** — exchanges an
  authenticated master or scoped credential for a short-lived (`DefaultWSTicketTTL = 30s`, capped
  at `MaxWSTickets = 4096`) single-use `?ticket=` token consumed by `GET /api/v1/stream`, avoiding
  raw bearer tokens in WebSocket query strings while preserving scope and session binding. Pending
  tickets are immediately invalidated when their issuing API token is revoked.
- **Signed read-only guest share links (`POST/GET /api/v1/sessions/{id}/share-links`,
  `DELETE /api/v1/sessions/{id}/share-links/{link_id}`, `GET /api/v1/share/{token}`,
  `GET /api/v1/share/{token}/blobs/{hash}`)** — tokens are `<link_id>.<hmac_sha256>` signed with
  `Options.ShareSigningKey` (derived deterministically via HMAC from `authToken` when set, or
  loaded/provisioned at `<data_dir>/credentials/share_signing_key` `0600` with symlink refusal on
  loopback). When an expiring API token creates a share link, omitted expiry defaults to the
  caller's `ExpiresAt` and any requested expiry beyond the caller's `ExpiresAt` fails closed with
  `403 expiry_escalation`. Public `GET /api/v1/share/{token}` requires no operator auth (and
  exempts empty-`Origin` `Sec-Fetch-Site: cross-site` GET navigations so external links work in
  browsers, while still enforcing `Origin` checks whenever `Origin` is non-empty), returns a
  sanitized read-only session view + visual manifest (omitting `worktree_path` and private
  internals), and `GET /api/v1/share/{token}/blobs/{hash}` strictly exposes **visual evidence blobs
  referenced by `EvidenceManifestV2` only** (no arbitrary event-JSON hex scanning). Revoked,
  expired, or tampered links fail closed with `401`; non-GET methods fail closed.
- **Strict Origin, CSWSH, and `trusted_proxies`** — mutating browser requests and WebSocket
  upgrades enforce strict `Origin` matching against `allowed_origins` (rejecting wildcards and
  cross-origin CSWSH); when `allowed_origins` is explicitly configured (non-empty), it is strictly
  enforced with **no same-`Host` fallback**. `X-Forwarded-Proto` / `X-Forwarded-For` are honored
  **only** when the peer remote IP matches `Options.TrustedProxies` (`trusted_proxies` IPs/CIDRs in
  `config.toml`, rejecting IPv4-mapped IPv6 CIDRs with prefix `< /96`), and an explicit
  `trusted_proxies = []` disables default loopback proxy trust so spoofed forwarding headers from
  untrusted peers can never forge `Secure` cookies or origin checks.
- **IPC session binding (`/internal/ipc/*`)** — `/internal/ipc/mcp`, `<pre-tool-use path>`,
  `<steer-drained path>`, and `<stop-check path>` require the session's bearer IPC token bound to
  the exact `session_id`, rejecting cross-session token reuse or missing tokens fail-closed.
  `wrapIPCSessionBinding` scans every non-empty JSON body using streaming `json.NewDecoder` token
  traversal across all nesting depths (up to depth 16, fail-closed `400 bad_request` on parse
  error, trailing tokens, or excessive depth) matching `session_id` / `sessionId` /
  `conversation_id` / `conversationId` case-insensitively without duplicate-key collapsing so
  nested or duplicate arguments cannot smuggle or target another session.

### Phase 3 Multi-Event Inbound Webhooks, Peer Mailbox & ACE Recipes CLI

- **Multi-provider inbound webhooks (`POST /api/v1/webhooks/{provider}`)** — supports `forgejo`
  (pre-registered), `github`, `gitlab`, and `generic` via the shared `InboundEventAdapter`
  abstraction. During daemon startup (`cmd/ace-lab`), `github`, `gitlab`, and `generic` providers
  are automatically registered whenever `github_webhook_secret_file`, `gitlab_webhook_secret_file`,
  or `generic_webhook_secret_file` is configured in `config.toml` (missing secret files leave that
  provider unmounted with `404`). Webhook secret files support leading `~/` expansion and are read
  fail-closed via `procutil.ReadFileNoFollow` (`O_NOFOLLOW`) with a `64 KiB` cap. Each provider
  verifies request signatures/tokens before delivery deduplication (`X-Forgejo-Signature` /
  `X-Gitea-Signature`, `X-Hub-Signature-256`, `X-Gitlab-Token` / `X-Gitlab-Signature-256`,
  `X-Ace-Signature-256`), reserves delivery IDs atomically in-flight (preventing concurrent
  duplicate TOCTOU replays), normalizes payloads into `InboundEvent` with sanitized
  identifiers/URLs/summaries, and namespaces incident job IDs and fingerprints by the route-matched
  provider with `:`-escaped segments (`forgejo:<repo>:<wf>` or `<provider>:<escRepo>:<escWF>`,
  preventing colon-separator collisions). All four webhook secret files
  (`DaemonConfig.InboundWebhookSecretFiles()`) are protected fail-closed by both the Policy Broker
  (`WithProtectedPaths`) and OS Sandbox (`SandboxPolicy.DeniedReadPaths`), and project root
  validation refuses roots overlapping any of those secret files.
- **Flow Creation & Bounded Peer Mailbox (`POST /api/v1/flows`, `ace_peer_send`, `ace_peer_inbox`)** —
  `POST /api/v1/flows` accepts optional `max_peer_round_trips` (`0..50`; `0` = default `3`,
  out-of-range rejected fail-closed), persisted on `flow_runs.max_peer_round_trips` (schema v16).
  `(*daemonFlowAgentRunner).RunAgentNode` invokes `req.BeforeTurn` right after committing the flow
  worker `sessions` row and before MCP session registration and ACP turn execution so
  `flow_nodes.worker_session_id` is persisted in SQLite prior to any in-turn `ace_peer_send` or
  `ace_peer_inbox` call. Peer sends generate monotonic ULIDs inside the SQLite writer transaction,
  atomically insert both the `flow_mailbox_messages` row and the `peer_mailbox_message` audit event,
  and reject terminal/non-active runs or nodes fail-closed with zero DB writes.
- **ACE Recipes CLI (`ace-lab check-config` & `ace-ctl flow run --recipe`)** —
  `ace-lab check-config` accepts repeatable `--recipes-dir <dir>` and automatically validates any
  adjacent `.ace/recipes/*.toml` directory next to each `--project-toml`, failing closed with exit
  `1` on any invalid recipe (unknown TOML keys, invisible Unicode, symlink/FIFO, DAG cycle,
  `max_peer_round_trips` outside `0..50`, or `{{param}}` interpolation inside `exec` shell
  `prompt_spec`). `ace-ctl flow run --recipe <name> [--recipes-dir <dir>] [--param k=v ...]
  [--explain] [--json] [--project <id>] [--addr <url>] [--token-file <path>]` validates `<name>`
  strictly (`^[a-z0-9][a-z0-9_-]{0,63}$`), resolves `<recipes-dir>/<name>.toml` via `filepath.Rel`
  containment (supporting `--recipes-dir .`, `./`, and `/` while rejecting symlinks/traversal),
  loads via `config.LoadRecipeFile`, and materializes single-pass non-recursive `{{param}}`
  substitutions via `config.MaterializeRecipe`. `--explain` emits a deterministic 0-ACP execution
  plan (human-readable text or `--json`) with 0 DB writes and 0 network/ACP calls; without
  `--explain`, `buildRecipeFlowPayload` submits the materialized Flow DAG (`start: true`, including
  `max_peer_round_trips` when `> 0`) to `POST /api/v1/flows` for headless CI execution.

### Non-`/api/v1` Surface

| Mux | Pattern | Behavior |
| --- | --- | --- |
| primary | `/api/` | Uniform JSON 404 (`not_found`, "API endpoint not found"). |
| primary | `/` | `handleStatic` — embedded SPA static assets with SPA fallback. |
| compat | `GET /api/status` | `handleCompatStatus` legacy status probe. |
| compat | `/` | JSON 404 (`not_found`, "endpoint not found"). |
| IPC | `POST /internal/ipc/mcp` | MCP JSON-RPC over IPC for spawned engine processes (bearer IPC token strictly bound to `session_id`). |
| IPC | `POST <pre-tool-use path>` | Policy Broker pre-tool-use hook (session-bound IPC auth). |
| IPC | `POST <steer-drained path>` | Steer-drain notification hook (session-bound IPC auth). |
| IPC | `POST <stop-check path>` | `handleIPCStopCheck` cooperative stop check (session-bound IPC auth). Default `Options.StopCheckFailClosed = false` preserves fail-open behavior; when `StopCheckFailClosed = true` (`SetStopCheckFailClosed(true)`), timeouts, context errors, unavailable ACP runtime, or stop-check hook errors return HTTP `503` with `{"decision":"deny",...}`. |
| IPC | `/` | JSON 404 (`not_found`, "IPC endpoint not found"). |

## Part B — MCP Tool Registry

Exactly **33** MCP tools are registered unconditionally, and names are listed in strict
lexicographical order below. Two further tools (`ace_web_search`, `ace_web_fetch`) are registered in
the default registry but stay `cond` — neither listed nor dispatchable until
`[web_search].endpoint` is configured — so the registry holds **35** tools in total; see
[Conditional Web Tools](#conditional-web-tools-cond) below the main table.

Legend: `yes` = returned by `tools/list` and dispatchable in that context; `no` = filtered out;
`cond` = conditionally available (see the notes below the table).

| Tool Name | minimal | standard | orchestrator | side_session | flow_worker | swarm_worker | ephemeral | critic |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `ace_edit` | yes | yes | yes | no | yes | no | yes | no |
| `ace_exec` | yes | yes | yes | no | yes | no | yes | no |
| `ace_fact_append` | no | yes | yes | no | yes | no | no | no |
| `ace_flow_add_nodes` | no | yes | yes | no | yes | no | yes | no |
| `ace_flow_cancel` | no | yes | yes | no | yes | no | yes | no |
| `ace_flow_create` | no | yes | yes | no | yes | no | yes | no |
| `ace_flow_get` | no | yes | yes | yes | yes | no | yes | no |
| `ace_flow_list` | no | yes | yes | yes | yes | no | yes | no |
| `ace_flow_node_action` | no | yes | yes | no | yes | no | yes | no |
| `ace_flow_wait` | no | yes | yes | no | yes | no | yes | no |
| `ace_macro` | no | yes | yes | no | yes | yes | yes | no |
| `ace_parent_context` | no | no | no | yes | no | no | no | no |
| `ace_peer_inbox` | no | no | no | no | yes | no | no | no |
| `ace_peer_send` | no | no | no | no | yes | no | no | no |
| `ace_project_config_get` | no | yes | no | no | yes | no | yes | no |
| `ace_project_config_set` | no | yes | no | no | yes | no | yes | no |
| `ace_project_delete` | no | yes | no | no | yes | no | yes | no |
| `ace_project_list` | no | yes | no | no | yes | no | yes | no |
| `ace_project_upsert` | no | yes | no | no | yes | no | yes | no |
| `ace_read` | yes | yes | yes | yes | yes | yes | yes | no |
| `ace_request_handoff` | yes | yes | yes | no | yes | no | no | no |
| `ace_search` | yes | yes | yes | yes | yes | yes | yes | no |
| `ace_session_projects_set` | no | yes | yes | no | no | no | no | no |
| `ace_settings_get` | no | yes | no | no | yes | no | yes | no |
| `ace_settings_update` | no | yes | no | no | yes | no | yes | no |
| `ace_shell` | yes | yes | yes | yes | yes | yes | yes | no |
| `ace_swarm_board` | no | no | no | no | no | cond | no | no |
| `ace_swarm_control` | no | yes | yes | no | no | no | no | no |
| `ace_swarm_get` | no | yes | yes | yes | no | no | no | no |
| `ace_swarm_list` | no | yes | yes | yes | no | no | no | no |
| `ace_swarm_post` | no | no | no | no | no | yes | no | no |
| `ace_swarm_start` | no | yes | yes | no | no | no | no | no |
| `ace_swarm_wait` | no | yes | yes | no | no | no | no | no |

### Column Semantics

- **minimal** — interactive session with `ToolPreset.Preset = "minimal"`, writable edit strategy.
  Only the six core tools (`ace_edit`, `ace_exec`, `ace_read`, `ace_request_handoff`,
  `ace_search`, `ace_shell`) are listed; every `isOrchestratorPreset`-gated tool (the 7 Flow tools,
  the 5 coordinator Swarm tools, and session-scoped `ace_session_projects_set`) and every
  `isWorkspaceAdminPreset`-gated tool is absent.
- **standard** — interactive session with `ToolPreset.Preset = "standard"`, writable edit
  strategy. `ace_swarm_post` / `ace_swarm_board` stay absent because they are swarm-member-only,
  `ace_peer_inbox` / `ace_peer_send` stay absent because they are flow-worker-only, and
  `ace_parent_context` stays absent because it is side-session-only.
- **orchestrator** — interactive session with `ToolPreset.Preset = "orchestrator"`, writable edit
  strategy. It is the **`standard` column minus the 7 workspace admin tools**
  (`ace_project_config_get`, `ace_project_config_set`, `ace_project_delete`, `ace_project_list`,
  `ace_project_upsert`, `ace_settings_get`, `ace_settings_update`, gated on
  `isWorkspaceAdminPreset`), so it keeps every core tool, the 7 `ace_flow_*` tools, the 5
  coordinator `ace_swarm_*` tools, and session-scoped `ace_session_projects_set` (all gated on
  `isOrchestratorPreset`; `ace_session_projects_set` stays omitted in `read_only`, `flow_worker`,
  `swarm_worker`, `side_session`, and `ephemeral` contexts, and is refused at runtime in `ask_plan`,
  non-interactive, 3-strike hard-locked, or `ReplanRequired` sessions as well as on cross-session
  IDOR attempts). Member-only (`ace_swarm_post`, `ace_swarm_board`), flow-worker-only
  (`ace_peer_inbox`, `ace_peer_send`), and side-session-only (`ace_parent_context`) entries stay
  absent exactly as in `standard`.
- **side_session** — `effectiveProfileForContext` forces preset `standard` and forces
  `EditStrategy.Mode = read_only` with `BlockShellFileMutation = true`. The allowlist is exactly
  `ace_read`, `ace_search`, `ace_shell`, `ace_parent_context`, `ace_flow_list`, `ace_flow_get`,
  `ace_swarm_list`, `ace_swarm_get`.
- **flow_worker** — the node profile preset is inherited (normally `standard`). The visibility
  guard removes `ace_swarm_start`, `ace_swarm_wait`, `ace_swarm_get`, `ace_swarm_list`,
  `ace_swarm_control`, and `ace_session_projects_set`, and exclusively exposes `ace_peer_send` and
  `ace_peer_inbox` (whose sender / recipient node identity `(session_id, flow_run_id, flow_node_id)`
  is derived strictly from the authenticated `SessionState` and verified against
  `flow_nodes.worker_session_id`); all other standard tools remain (mutating workspace-admin tools
  are still refused at runtime by `checkWorkspaceAdminMutation`).
- **swarm_worker** — `effectiveProfileForContext` forces preset `standard`, and the allowlist is
  exactly `ace_read`, `ace_search`, `ace_shell`, `ace_macro`, `ace_swarm_post`, plus
  `ace_swarm_board` only when `SwarmIsolationMode == "shared_board"` or `SwarmBoardReadable` is
  true (hence `cond`). `blind` isolation hides the board entirely while `ace_read` / `ace_search`
  stay available in both isolation modes.
- **ephemeral** — a session with `EphemeralNoSessionRow = true` (for example a clean-room
  verification session). It loses the five `ace_swarm_*` control tools plus `ace_fact_append`,
  `ace_request_handoff`, and `ace_session_projects_set`, which require a real session row; all
  other standard tools remain (mutating workspace-admin tools are still refused at runtime by
  `checkWorkspaceAdminMutation`).
- **critic** — `DisableAllTools = true` (adjudicator/reviewer configuration): no MCP server is
  exposed to the engine at all, so the tool list is empty.

### Conditional Web Tools (`cond`)

`ace_web_search` and `ace_web_fetch` are registered in `mcp.DefaultRegistry()` but gated by
`ToolVisibilityContext.WebSearchEnabled`, which `mcp.Server` derives from its own
`[web_search].endpoint` configuration. They are therefore **absent** from the table above (which is
verified against visibility contexts with no web backend configured) and appear only after an
operator configures a backend:

| Tool Name | minimal | standard | orchestrator | side_session | flow_worker | swarm_worker | ephemeral | critic |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `ace_web_fetch` | cond | cond | cond | cond | cond | cond | cond | no |
| `ace_web_search` | cond | cond | cond | cond | cond | cond | cond | no |

- **`cond`** — listed and dispatchable only while `[web_search].endpoint` is non-empty
  (`mcp.Server.webSearchEnabled()`); otherwise `tools/list` omits both tools and a direct call fails
  with `tool "ace_web_search" is disabled because web search is not configured`. Both tools are
  additionally in the Swarm-worker and Side-session read-only allowlists, so enabling the backend
  exposes them in those contexts too.
- **`no`** for `critic` — `DisableAllTools = true` exposes no MCP server at all, so no tool is
  listed regardless of web configuration.
- Both tools are read-only and parallel-safe, prefix every result with the
  `[untrusted external web content]` banner, scrub ANSI escapes, invisible/zero-width/bidi/tag/control
  Unicode (`procutil.StripInvisibleUnicode`, logged/counted before token redaction so ZWSP-smuggled
  secrets are still redacted), and credential-shaped tokens, and cap the backend response at `4 MiB`.
  `ace_web_fetch` validates target URLs pre-dispatch (scheme, literal IP, and DNS resolution via
  `WithWebDNSLookup`, rejecting loopback, private, link-local, CGNAT, NAT64, 6to4, Teredo,
  unspecified, multicast, and reserved ranges after unmapping IPv4-mapped IPv6), refuses backend
  `3xx` redirects (`defaultWebHTTPClient` returns `http.ErrUseLastResponse`), re-validates both
  upstream `final_url` and `url` before rendering any content, and exposes
  `NewSSRFGuardedHTTPClient` guarding direct connections, redirects, and DNS rebinding.
- **Read-only probe allowlist (`ValidateReadOnlyProbe`, Check #1 in `ace_request_handoff` / Check #2
  in `handoff-reply`)**: `curl` is removed from the built-in read-only probe allowlist (default-deny).
  Exact built-in rules: `systemctl` permits only flags `--user`, `--system`, `--no-pager`,
  `--plain`, `--quiet`, `-q` and subcommands `is-active`, `is-enabled`, `is-failed`, `status`,
  `show`, `list-units`, `list-timers`; `git` permits only `status`, `rev-parse`, `diff`, `log`,
  `show`, `ls-files` and denies `--output*`, `--ext-diff`, `--textconv`, `--no-index*`,
  `--paginate*`, `-c*`, `-C*`, `--config-env*`, `--git-dir*`, `--work-tree*`, `--exec-path*`,
  `--exec*`, `--upload-pack*`, `--open-files-in-pager*`; `find` denies `-exec*`, `-ok*`, `-delete`,
  `-fls`, `-fprint*`, `-L`, `-H`, bundled `-H`/`-L` symlink flags, `-follow`, `-files0-from`, and
  `--files0-from`; `grep` and `rg` deny `--pre*`, `--pre-glob*`, `-f` (and bundled short flags
  containing `'f'`), `--file*`, `--files-from*`, `--dereference-recursive*`, `--follow*`,
  `--ignore-file*`, `--exclude-from*`, and `--include-from*`, plus `grep -R` (and bundled short
  flags containing `'R'`) and `rg -L` (and bundled short flags containing `'L'`); custom
  `allow_probe_commands[].denied_flags` single-character short flags (`-x`) match across all
  characters of bundled short flags (e.g., `-ni` matches denied `-i`) without matching `--*` long
  flags.
- When a backend is configured, `WebSearchConfig.EffectiveDenyNativeSearch()` (default `true`,
  overridable via `[web_search].deny_native_search = false`) makes the ACP `PreToolUse` hook deny the
  engine-native `search_web` tool with a redirect to `ace_web_search` / `ace_web_fetch`.

- **`DisableNativeTools = true` step-spill read exception** — with native tools disabled (Swarm workers and
  other strictly MCP-routed sessions), the `PreToolUse` hook denies every native tool except one narrow read:
  `read_file` / `view_file` whose arguments carry **exactly one** path-like key among the 14 recognized
  names (`path`, `file_path`, `filepath`, `absolute_path`, `absolutepath`, `target_file`, `targetfile`,
  `file`, `filename`, `uri`, `target_path`, `targetpath`, `source_path`, `sourcepath`, matched
  case-insensitively per `extractSingleStrictSpillPath` in `internal/acp/hooks.go`) with a string value —
  objects with 0 or >= 2 path-like keys, or a non-string path value, are rejected so a second key can never
  smuggle a different path, while non-path read options (`StartLine`, `EndLine`, `ByteOffset`) are
  permitted — and whose raw value is rejected when it contains a control character or leading/trailing
  whitespace (no `TrimSpace` normalization) and which
  satisfies `isEngineStepSpillOutputPath` — an absolute, traversal-free, `filepath.Clean`-normalized path
  matching `^/<dir>/.system_generated/steps/<digits>/output.txt$`. The candidate must additionally be
  verified as a regular file via `os.Lstat` (symlinks and missing files rejected), re-validated after
  `filepath.EvalSymlinks` against the same spill pattern, and be rejected when it lies inside the session
  `WorktreePath`. Engines that spill oversized MCP tool output into
  `<brain-dir>/.system_generated/steps/<N>/output.txt` can therefore read it back instead of deadlocking.
  The exception still passes through `allowWithBudget` (per-turn step/time budgets apply), records no
  skill-hit side effect, and leaves every other path and tool denied.

### Conditional Lazy Schema Meta-Tools (`cond`)

`ace_tool_describe` and `ace_tool_invoke` are registered in `mcp.DefaultRegistry()` (`35` tools
total including conditional web and lazy meta-tools) and exposed **only** when the effective
`ModelBehaviorProfile.LazyMCPSchemas` is `true` (default `false`; forced `false` for
`swarm_worker` and `side_session` contexts). When `LazyMCPSchemas = true`, `tools/list` and
`WorkerManager` expose only the frozen core subset (`ace_read`, `ace_edit`, `ace_search`,
`ace_shell`, `ace_exec`, `ace_web_search`, `ace_web_fetch`, `ace_swarm_start`, `ace_flow_create`,
filtered by session visibility and preset) plus:

- **`ace_tool_describe`** — embeds a static 1-line-per-tool catalog of authorized deferred tools in
  its description; calling with no `name` returns the catalog, and calling with `name` returns the
  full JSON `inputSchema` and description for that authorized deferred tool.
- **`ace_tool_invoke`** — invokes an authorized deferred (non-core) MCP tool by `{name, arguments}`,
  rejecting core tools, unauthorized tools, unknown tools, non-object arguments, and recursive
  `ace_tool_invoke` calls fail-closed with zero side effects.
- **KV-cache stability**: `tools/list` and `frozen_prefix_sha256` remain byte-identical across
  turns before and after `ace_tool_describe` / `ace_tool_invoke` calls.

### Multi-Language `ace_read(mode="outline")` & Post-Edit `ace_edit` LSP Diagnostics

- **`ace_read(mode="outline")`** — renders compact 1-based `start..end` structural outlines in Pure
  Go across `.go` (`go/parser` + `go/ast`), Markdown (`.md`, `.markdown`), TypeScript/JavaScript
  (`.ts`, `.tsx`, `.js`, `.jsx`, `.mjs`, `.cjs`), Rust (`.rs`), Python (`.py`), C/C++ (`.c`, `.h`,
  `.cc`, `.cpp`, `.cxx`, `.hpp`, `.hh`), Nix (`.nix`), TOML (`.toml`), SQL (`.sql`), and a generic
  top-level structural fallback for other UTF-8 text files.
- **`ace_edit` LSP diagnostics (`WithLSPServers` / `WithLSPManager`)** — immediately after
  `ace_edit` succeeds (`create`, `hashline`, `fuzzy_4stage`, `v4a_apply_patch`), when the MCP server
  has an operator-configured, project-scoped `LSPManager` matching the touched file extension
  (populated **strictly** from operator daemon `config.toml` `[projects.*.lsp]` /
  `ProjectConfig.LSP`; repo-local `<project>/.ace/project.toml` `[lsp.*]` is **NOT** auto-executed
  for host RCE defense), the server calls `LSPManager.DiagnosticsAfterEdit` over on-demand stdio
  JSON-RPC 2.0 (skipping files `> 4 MiB`) and appends `FormatLSPDiagnostics` to the tool output.
  `LSPManager` runs a background idle reaper and a bounded non-blocking `Close()`; LSP timeouts,
  crashes, or closed-manager errors never fail an already-succeeded edit, and `mcp.Server.Close()`
  (invoked inside `executionStack.Close()` on daemon shutdown) reaps all managed LSP server process
  groups.

### Swarm Coordinator Tool Contract (`ace_swarm_start`) & Interactive Native Subagent Policy

- **`ace_swarm_start` presets & per-worker delta briefs (`extra` / `worker_extras`)** — the coordinator starts a strictly read-only Swarm run (listed and
  dispatchable in `ask_plan` and `act`, refused for Flow/Swarm workers, side sessions, and
  ephemeral sessions) and resolves named presets from `[swarm.presets.<name>]` (core daemon config
  or plugin `swarm_presets`):
  - `lenses[].extra` and top-level `worker_extras[]` (`{id, title?, role?, extra}`) append
    lightweight per-worker delta instructions onto each worker's focus after the shared `goal`
    without duplicating the shared goal; duplicate `worker_extras` IDs and review swarms exceeding
    `5` total workers (including any anchor) fail closed with zero side effects.
  - `preset="explore"` and `preset="plan"` — pre-plan investigation and validation; **lens-only by
    default** (`include_anchor = false`, `anchor_adjudicates = false`), so no anchor member runs
    unless the caller opts in with `include_anchor=true` or an explicit `anchor` spec.
  - `preset="review"` and `preset="final_review"` — adversarial review before commit/ship; the
    preset anchor runs and adjudicates lens findings by default (workers still capped at `<= 5`
    total including the anchor, i.e. at most 4 lenses alongside an enabled anchor).
  - Omitting `engine` / `model` / `effort` on `lenses` and the review `anchor` lets the configured
    feature slots apply; the `ace_swarm_start` schema description advertises the explore/plan
    (lens-only, pre-plan) and review/final_review (adversarial review before commit/ship) preset
    intents.
- **Swarm review rounds enforcement, per-scope isolation & `review_round_status`** — explicit
  `primary_project_id` arguments on `ace_swarm_start` are authorized against the session's bound
  projects (primary + linked) **before** policy resolution and budget checks, failing closed with
  zero side effects. The MCP server then resolves the effective `SwarmReviewPolicy` through
  `SwarmReviewPolicyProvider(sessionID, targetProjectID)` (`session > target project > global`,
  falling back to the session's `primary_project_id` when `targetProjectID` is omitted, and
  clamping the global implementation baseline to `0` when `review_swarm_enabled = false` unless
  overridden by the target project or session) and applies `plan_swarm_review_rounds` to planning
  Swarm runs and `impl_swarm_review_rounds` to implementation/review Swarm runs:
  - `0` disables review rounds for that scope (no review round is launched or required; for
    `impl_swarm_review_rounds` the clean-context 2-stage reviewer still runs when triggered by
    `review_strictness` / diff threshold with the default `2` auto-return repair rounds).
  - `N` (`1..50`) caps review rounds at `N` with a **mandatory early stop** the moment a round
    reports `0` actionable findings.
  - `-1` repeats review rounds until a round reports `0` actionable findings (bounded by the
    gate's unlimited-mode cumulative finding-signature stagnation guard and the hard
    `MaxSwarmReviewRounds` (`50`) circuit-breaker cap).
  - **Server-derived canonical scope keys** — budgets, `Clean` early-stop flags, committed credits,
    pre-`StartRun` reservations (`PendingSwarmStarts`), and carry-forward state are tracked per
    structural scope in in-memory `SessionState` (`PlanScopes`, `ReviewScopes`, `FlowScopes`,
    `SwarmRunScopes`, `PendingSwarmStarts`), never as single session-wide scalars and never from
    caller-supplied arbitrary scope strings:
    - **Git worktree top-level root canonicalization** — worktree paths are canonicalized to their
      Git worktree top-level root (anti-subdirectory scope-splitting bypass), so pointing a Swarm
      or Flow target at a subdirectory of a worktree cannot split planning/review scopes or evade
      round limits.
    - Planning scopes: `plan:<project_id>:<canon_worktree>` when targeting a non-root worktree, or
      `plan:<project_id>` at the project root / default worktree. Conflicting `preset`/`kind`
      combinations of `explore` + `plan` are rejected fail-closed; pure `explore` remains allowed
      under `plan_rounds = 0` (without booking plan credits) and participates in `PlanScopes`
      budget, early-stop, and in-flight checks when `plan_rounds != 0`.
    - Implementation review scopes: `flow:<project_id>:<flow_run_id>` whenever the target worktree
      matches a Flow node worktree (exact canonical path or `<flow_run_id>-<node_id>` managed
      worktree of a session Flow) **or** uniquely matches a non-root `repo_path` of a single
      non-canceled session Flow for that project; otherwise `wt:<project_id>:<canon_worktree>` (or
      `wt:<project_id>`). `reviewScopeBelongsToFlow` strictly enforces the project boundary and
      existing Flow node worktrees/repos (no unconditional project-root wildcard). Distinct
      projects and distinct Flows/worktrees get independent budgets and early-stop flags, while
      Flow fix-wave worktree churn (`<flow_run_id>-impl` -> `<flow_run_id>-fix_r1`) and an
      integration worktree uniquely owned by that Flow unify into one review scope so
      `impl_swarm_review_rounds` cannot be bypassed.
  - **Anti-TOCTOU / `wait=false` concurrency guard & scoped clean invalidation** — pre-`StartRun`
    reservations (`PendingSwarmStarts`) are separated from committed `PlanScopes`/`ReviewScopes`
    credits: `ace_swarm_start` atomically checks `RoundsCompleted + len(InFlightRunIDs) +
    pendingStarts >= configured_max_rounds` and reserves a `PendingSwarmStarts` slot under
    `state.mu` before invoking `StartRun` (promoting to committed `InFlightRunIDs` on success, or
    releasing only that pending slot on `StartRun` failure). Starting a new planning cycle on a
    `Consumed` plan scope always resets `RoundsCompleted`, `Clean`, and `LastActionableCount`.
    `revokeSwarmPlanCredit` (failed/canceled wait or `ace_swarm_control(action="cancel")`)
    releases only the single bound scope's reservation idempotently — preserving `Gen` and
    remaining `InFlightRunIDs` when other runs remain in-flight — while burning failed/canceled
    run IDs in session-wide `CreditedSwarmRunIDs`. Post-review mutations (`ace_edit`,
    `ace_flow_add_nodes` with `kind = "agent"`) invalidate `Clean = false` **only** on the
    affected scope(s), leaving unrelated scopes clean and never resetting `RoundsCompleted`.
  - **`ace_swarm_start` / `ace_swarm_wait` responses** include a `review_round_status` object on
    terminal (`done` / `partial_done`) `plan` / `explore` / `review` / `final_review` runs
    carrying **`scope_key`**, `phase` (`plan` | `impl`), `configured_max_rounds`,
    `round_completed`, `actionable_findings`, `should_continue`, and a `stop_reason` enum of
    `zero_actionable_findings`, `max_rounds`, `disabled`, or `continue_findings_remain`, so the
    coordinator can inspect per-scope review progress and stop conditions.
- **Interactive native `invoke_subagent` denial (`PreToolUse` Case E)** — in interactive sessions
  the ACP `PreToolUse` hook denies the engine-native `invoke_subagent` fail-closed: every
  non-`image-generator` call — `research`, `self`, an empty/missing `TypeName`, or malformed/absent
  arguments — is denied with the Swarm/Flow redirect reason and **zero budget side effects** (the
  deny returns before `allowWithBudget`, consuming no per-turn tool-step/time budget and firing no
  skill-hit callback). Only `image-generator` is permitted, and only in `act` sessions whose edit
  strategy is not `read_only`; `image-generator` is denied in `ask_plan` and `read_only` sessions
  (as are `Workspace = "branch"` / `"share"`). Flow and Swarm worker sessions keep the
  unconditional `DenySubagent` denial, evaluated before the interactive type rules. Read-only
  parallel investigation and review therefore route through `ace_swarm_start`
  (`preset="explore"` / `"plan"` before planning, `preset="review"` / `"final_review"` before
  commit/ship) and mutating implementation through `ace_flow_create`.
  - **Strict single-key argument token scanning (Wave 2 hardening)** — Case E does not resolve the
    arguments through a lenient key lookup; it scans the raw `tool_input` JSON token stream with a
    strict single-key, duplicate-key-rejecting scanner. A call parses successfully only when the
    logical `TypeName` argument — matched case-insensitively across the aliases `typename` /
    `type_name` / `type-name` — appears **exactly once** and the optional `Workspace` argument —
    matched across the aliases `workspace` / `workspace_mode` / `workspacemode` — appears **0 or 1
    times**; any **duplicate top-level JSON key** (exact or differing only in case, for any key, not
    just the subagent arguments) is rejected outright. The call is denied when the raw object repeats
    a key, when more than one spelling of the same logical argument is present (multi-alias
    collisions across `TypeName` / `typeName` / `type_name` / `type-name`, or `Workspace` /
    `workspace` / `workspace_mode` / `workspacemode`), when the value is not a JSON string, or when
    the decoded string contains a control character or leading/trailing whitespace (no `TrimSpace`
    normalization, so a padded value can never normalize into the allowlisted type). Unknown
    non-subagent keys are ignored. Every rejection is fail-closed and returns the
    deny reason with zero budget side effects, exactly like a non-`image-generator` type.
- **`define_subagent` denied by default (Wave 2 hardening)** — the engine-native `define_subagent`
  tool is no longer part of the safe orchestration allowlist; it is denied by default with the
  native-tool redirect reason, so an interactive session cannot register a custom subagent
  definition that shadows the built-in `image-generator` type or otherwise widens the subagent
  surface beyond the single allowlisted type.
- **`AllowedToolPrefixes` never bypasses native denied tools (Wave 2 hardening)** — the prefix
  allowlist applies only to non-native custom/plugin MCP tool names: the denied native tools
  (`shell` and the native shell family, `write` and the native write family, `invoke_subagent`,
  `define_subagent`, `swarm`, `schedule`, and `run_workflow`) are gated **before** prefix matching,
  so no configured prefix can re-enable them.

### Per-Turn Mechanical Plan-Swarm Gate (`ace_flow_create` / `ace_flow_add_nodes`)

`ace_flow_create` and `ace_flow_add_nodes` launch implementation waves only when the session holds
**fresh `explore`/`plan` Swarm credit for the current turn generation**. The gate is mechanical
(enforced inside `internal/mcp` before any `FlowController` call) — never advisory, and never a
schema change: it registers, renames, or hides no tool, so the **31 / 33 registered tool counts and
the visibility matrix above are unchanged**.

- **Scope** — the gate engages only when all three conditions hold: a `SwarmController` is wired on
  the MCP server (so `ace_swarm_start` / `ace_swarm_wait` are dispatchable), the session is
  **non-ephemeral** (`EphemeralNoSessionRow = false`), and the session profile preset exposes the
  orchestration surface — **`isOrchestratorPreset`, i.e. `standard` or `orchestrator`** (an empty or
  unknown preset resolves to `standard`). `minimal` and `coding` sessions are never gated. Sessions
  with no wired `SwarmController` (`SwarmController == nil`) and ephemeral clean-room sessions bypass
  the gate entirely and keep their pre-existing behavior.
- **Authorization, `run_id` resolution & trigger condition (normalized nodes)** — bound-project
  authorization (`primary + linked`) applies fail-closed to **all** explicit `project_id` fields
  across **all** node kinds (`agent`, `exec`, `select`), `linked_project_ids`
  (`args.LinkedProjectIDs`), and top-level `primary_project_id` on `ace_flow_create` and
  `ace_flow_add_nodes` **before** policy resolution and gate/budget checks, failing closed with
  zero side effects. Explicit `worktree_path` on `ace_swarm_start` and explicit node `repo_path` on
  `ace_flow_create` / `ace_flow_add_nodes` are validated against a strictly **project-scoped**
  `policy.SessionContext` (`WorktreePath = targetProjectRoot`, `PrimaryProjectID = &targetProjectID`,
  `LinkedProjectPaths = nil`), allowing only the target project's own root and its managed
  worktrees (`<DataDir>/worktrees/<targetProjectID>/...`) and rejecting cross-project path
  mismatches fail-closed with zero side effects. `toolFlowAddNodes` resolves `run_id` **before**
  `checkPlanSwarmGate`; explicit `run_id` on mutating Flow tools (`ace_flow_add_nodes`,
  `ace_flow_node_action`, `ace_flow_cancel`) verifies `OriginSessionID` ownership **fail-closed on
  nil, empty, or mismatched `OriginSessionID`**, `ListRuns` / `GetRun` errors fail closed instead
  of falling back, and when **`>= 2` active Flow runs** coexist for the same session, omitting
  `run_id` on any mutating Flow tool fails closed with an explicit error requiring `run_id`. The
  gate runs **after** `normalizeAndValidateFlowNode` has normalized every submitted node, so a node
  whose `kind` is omitted or blank is normalized to `agent`. It engages when the normalized node
  list contains **`>= 1` node with `kind = "agent"`**; `exec`-only and `select`-only waves are
  **exempt** and pass through (still paying their ordinary bound-project authorization, policy, and
  budget checks). Pre-existing refusals keep precedence — flow-worker refusal, read-only /
  `ask_plan` refusal, the 3-strike edit hard lock, bound-project authorization, `OriginSessionID`
  ownership and ambiguous `run_id` refusals, and argument validation all short-circuit before the
  gate is evaluated, so an already-invalid request never consumes or reports gate state.
- **Per-scope validation & atomic `Consumed` / pointer-bound `PendingConsumeCount` latching** —
  `checkPlanSwarmGate` on `ace_flow_create` validates **every** target `(project_id, repo_path)`
  (canonicalized to its Git worktree top-level root) of `kind = "agent"` nodes against an
  **unconsumed** matching planning scope in `SessionState.PlanScopes` (exact
  `plan:<proj>:<repo_path>` or project-wide `plan:<proj>`). To prevent TOCTOU double-spend across
  concurrent `ace_flow_create` calls and across concurrent turns/rewinds, `toolFlowCreate` (and
  `toolFlowAddNodes`) atomically latches **`PendingConsumeCount`** bound directly to the exact
  **`*PlanScopeState` pointer** alongside a snapshot of its active `RunID` / `InFlightRunIDs` and
  `RewindEpoch` under `state.mu` before calling `CreateRun`/`AddNodes`, releasing the latch on the
  exact pointer on failure and committing `Consumed = true` only when `RewindEpoch` is unchanged.
  Consumption **never deletes active runs from `InFlightRunIDs`**: pre-consume `wait=false` runs
  stay counted in `InFlightRunIDs` until terminal/revoked (preserving concurrency caps) and are
  recorded in `ConsumedRunIDs` so their later `ace_swarm_wait` terminal completion releases and
  burns them without resurrecting `PlanScopeState.Consumed = false` (and for `ReviewScopeState`,
  still counts `RoundsCompleted++` / `Clean` / `ReviewRoundStatus` while keeping `Consumed = true`).
  Once a plan scope is consumed by a Flow, starting a brand-new planning cycle via a fresh
  `ace_swarm_start(preset="plan")` on that scope resets `RoundsCompleted`, `Clean`, and
  `LastActionableCount` for the subsequent task. `ace_flow_add_nodes` invalidates
  `ReviewScopes.Clean = false` using the **post-merge** Flow worktrees/repos so newly targeted
  worktrees also have stale `Clean` flags cleared.
- **Per-Flow tracking (`FlowScopes[flow_run_id]`)** — each Flow run tracks its own
  `HasLaunchedAgent`, per-target **`AuthorizedTargets`** (plus summary `AgentFlowGen`), node
  worktrees/`repoPath`s, and `ActiveTargetPaths` independently under
  `SessionState.FlowScopes[flow_run_id]`. Tracking per-target `AuthorizedTargets` prevents
  `plan_rounds = 0` linked-project escalation, empty-project wildcards, and cross-worktree pivots
  while permitting legitimate multi-project Flow same-turn waves. Creating Flow B never wipes Flow
  A's `ActiveTargetPaths`, Flow B `ace_flow_add_nodes` cannot borrow Flow A's targets, and the node
  worktrees/`repoPath`s recorded here drive canonical `flow:<project_id>:<flow_run_id>`
  implementation review-scope unification under `reviewScopeBelongsToFlow` (which strictly enforces
  the project boundary and existing Flow node worktrees/repos with no unconditional project-root
  wildcard).
- **Denial shape** — a denied call returns a tool error (`isError = true`) naming the missing credit
  and the required `ace_swarm_start` preset, with **zero `FlowController` side effects**: no
  `CreateRun` / `AddNodes` call, no flow run or node rows, no worktree, and no node spawn.
- **Credit classification** — credit is derived only from the **normalized** run metadata the
  coordinator returns, never from raw caller arguments:
  - `SwarmRunInfo.Kind` (`explore` / `plan` / `review` / …) and `SwarmRunInfo.Preset` are classified
    from `StartRun`'s normalized `info.Kind` / `info.Preset`, and from **`ace_swarm_wait` results
    whose `Status` is allowlisted** (a wait that completes a plan/explore run grants credit for the
    current turn generation even when the run was started in an earlier turn).
  - **Allowlisted statuses** — statuses are matched against an explicit allowlist, never a
    blocklist: `ace_swarm_start` grants credit only for **`done` / `partial_done` / `running` /
    `queued`**, while `ace_swarm_wait` grants credit only for the terminal **`done` /
    `partial_done`** pair. Any other status (`failed`, `canceled`, `adjudicating`, `synthesizing`,
    or an unknown value) grants **exactly `0` credit** — a crashed, canceled, or still-adjudicating
    swarm can never unlock a flow launch. A `running` / `queued` start credit is **provisional**:
    it is *not* burned in the run-ID ledger until the run reaches a terminal status, is consumed by
    a Flow, or is revoked, so a `wait=false` swarm that finishes later can still promote once.
  - **`ace_swarm_wait` fail-closed verification** — a wait snapshot grants credit only when **all
    four** hold: it reports a **non-empty `run_id`**, the calling session has a **non-empty
    `SessionID`**, the snapshot's `OriginSessionID` is **non-nil and exactly equal** to that calling
    session's `SessionID`, and its `Status` is the allowlisted **`done` / `partial_done`** pair.
    Verification is fail-closed: a snapshot with a `nil` `OriginSessionID` (for example a standalone
    REST-launched run that carries no session provenance) and any empty run ID or empty caller
    session ID grants **`0` credit** instead of being treated as a match.
  - **Run-ID burn (`CreditedSwarmRunIDs`)** — a run ID is recorded as **spent** so it can never
    credit again in exactly three situations: **terminal completion** (a `done` / `partial_done`
    snapshot credits the run), **Flow agent consumption** (an `agent`-bearing `ace_flow_create` /
    `ace_flow_add_nodes` that spends the credit), and **revocation** (below). A non-terminal
    `running` / `queued` start credit is therefore never burned prematurely: a `wait=false` swarm
    started in one turn stays unburned while it runs, **promotes exactly once** when a later
    `ace_swarm_wait` observes `done` / `partial_done` for it (even in a later turn), and can never
    be replayed afterwards — neither a replayed wait for a terminal-burned run, nor a wait for a
    run whose credit was consumed by a Flow, nor one for a revoked run adds credit again.
  - **Credit revocation** — credit and in-flight reservations issued by a run are **revoked**
    when a later `ace_swarm_wait` reports that run **`failed` or `canceled`**, and when the model
    cancels it via `ace_swarm_control(action="cancel")`: `revokeSwarmPlanCredit` releases **only**
    the single bound scope's reservation and provisional generation credit idempotently —
    preserving `Gen` and remaining `InFlightRunIDs` when other runs remain in-flight on that scope
    (and leaving unrelated scopes untouched) — and burns the run ID in session-wide
    `CreditedSwarmRunIDs`, so a replayed wait can never re-grant the credit.
  - **Rewind reset (`ResetSessionAfterRewind`)** — every **non-preview** rewind
    (`mode = "both"`, `"code_only"`, and `"context_only"`) resets the in-memory guard state through
    `ResetSessionAfterRewind`: it increments `RewindEpoch` (guarding concurrent `StartRun`,
    `WaitRun`, and Flow mutations so no in-flight pre-rewind call can write post-rewind credits),
    burns **all** active, bound, and `InFlightRunIDs` / `ConsumedRunIDs` entries across
    `SwarmRunScopes`, `PlanScopes`, and `ReviewScopes` into `CreditedSwarmRunIDs` **before**
    clearing them, advances `TurnGen`, re-seats `TurnSeq` / `LastTurnSeq` at the rewind target (so
    a later advance to a turn number used before the rewind is not swallowed as a duplicate), and
    clears all in-memory scope maps (`PlanScopes`, `ReviewScopes`, `FlowScopes`, `SwarmRunScopes`,
    `PendingSwarmStarts`), together with the per-turn counters and the per-turn soft-deadline state
    (`TurnDeadline` / `TurnWarnMargin` / `TurnWrapUpMargin`, exactly as `AdvanceTurnWithMode`
    clears them). Because `CreditedSwarmRunIDs` is preserved and populated with all pre-rewind run
    IDs, neither a pre-rewind `wait=false` run nor a concurrent `StartRun` can ever replay or leak
    credit across a rewind; with no active credit the rewound session is fail-closed and must
    satisfy the gate with a fresh swarm instead of inheriting pre-rewind credit.
  - `explore` / `plan` credit authorizes **both** `ace_flow_create` and `ace_flow_add_nodes` for
    its matching scope; `review` / `final_review` credit authorizes **only** `ace_flow_add_nodes`
    (fix waves) for its matching scope and never authorizes `ace_flow_create`.
- **Zero-wasted-swarm carry-forward rules (applied per scope)** — `AdvanceTurnWithMode` applies
  `ask_plan` → `act` hand-off and 1-hop carry-forward **independently per scope** and prunes
  expired scopes, preserving active **`InFlightRunIDs`** (and `ConsumedRunIDs`) across turn
  boundaries without bumping `PlanScopeState.LastRunGen` so a granting or in-flight swarm never
  has to be re-run merely because a turn or mode boundary intervened, while carried-forward
  `Clean` / `RoundsCompleted` state never locks out a fresh `ace_swarm_start(preset="plan"|"explore")`
  in subsequent turns (`toolSwarmStart` enforces `Clean` early-stop and `RoundsCompleted` caps
  only when `LastRunGen == TurnGen`, while always counting active `InFlightRunIDs` + pending
  starts):
  1. **`ask_plan` → `act` via `PlanScopeState.FromAskPlan`** — an `explore` / `plan` swarm started
     while the session is in `ask_plan` is recorded with `PlanScopeState.FromAskPlan = true` on its
     planning scope; when the session mode later switches to `act` — including a UI `PATCH` with
     `mode = "act"`, which does not itself start a new turn — that scope's credit carries forward
     and satisfies the first `act` turn's gate with no second swarm. That hand-off sets
     **`PlanScopeState.CarriedOnce = true`** and clears `FromAskPlan = false` on that scope (and
     later `ace_swarm_wait` promotion preserves `CarriedOnce = true` and `FromAskPlan = false`),
     so the `ask_plan`-derived credit funds the first `act` turn only and can never leak onward
     across a second `act` → `act` boundary (no 2-hop carry).
  2. **One-turn `act` carry-forward (consistent for `explore` and `plan`)** — an explicit
     `act`-mode `explore` / `plan` swarm that went unused (`Consumed == false`) in the turn in
     which it was started carries forward on its scope into the **immediately following** turn
     only — preserving **`RoundsCompleted`**, **`LastActionableCount`**, **`Clean`**, and active
     **`InFlightRunIDs`** (without bumping `LastRunGen`) across the 1-hop `act` → `act` boundary —
     with identical semantics for the `plan` and `explore` kinds; a later `ace_swarm_wait`
     promotion preserves `CarriedOnce = true` so a second `act` → `act` boundary with no fresh
     swarm drops and prunes that scope's credit (while still retaining any scope with active
     `InFlightRunIDs`, and clearing `InFlightRunIDs` cleanly even if `plan_rounds` was dynamically
     toggled to `0`).
  3. **One-turn unconsumed `review` carry-forward** — a `review` / `final_review` swarm that was not
     consumed by a fix wave carries forward on its review scope for `ace_flow_add_nodes` in the
     immediately following turn only (`ace_swarm_wait` promotion preserves `CarriedOnce = true` so
     it can never hop twice).
  4. **Same-turn fix waves** — within one turn generation, a `review` / `final_review` (or
     `explore` / `plan`) swarm authorizes any number of `ace_flow_add_nodes` fix waves for its
     matching Flow/scope; consuming the credit for one wave never invalidates a later fix wave on
     that Flow in the same generation.
  5. **`exec` / `select`-only exemption** — waves whose normalized nodes contain no `kind = "agent"`
     node require no credit in any turn generation.
  6. **Same-`TurnSeq` idempotence** — `AdvanceTurnWithMode` is idempotent for a repeated `turnSeq`:
     a duplicate advance with an already-recorded `TurnSeq` neither bumps the turn generation
     (`TurnGen`) nor discards carried-forward scope credit, so a double dispatch of the same turn
     can never re-close the gate.
  7. **In-memory, fail-closed on daemon restart** — the per-scope ledger lives only in the daemon's
     in-memory per-session `SessionState` and is never persisted. After a daemon restart (or any
     session re-registration) all scope maps are empty and the gate is **fail-closed**: an
     `agent`-bearing `ace_flow_create` / `ace_flow_add_nodes` is refused until a fresh
     `explore` / `plan` swarm re-grants credit, so restarting the daemon can never unlock a flow
     launch.
  8. **Opt-in bounded follow-up exemption (`WorkflowPolicy.plan_swarm_exempt_max_files`)** — a
     profile may set `plan_swarm_exempt_max_files` (default **`0`**, range `0..10`). With the
     default `0` the strict fail-closed gate above is unchanged. With a value `> 0`, a single
     `ace_flow_add_nodes` wave that contains **exactly one** `kind = "agent"` node carrying the
     optional Flow node field `target_paths[]` is **deterministically exempt** from re-requiring a
     fresh `explore` / `plan` Swarm credit when (a) the number of distinct `target_paths[]` entries
     is `>= 1` and `<= plan_swarm_exempt_max_files`, (b) every one of those canonical paths stays
     strictly inside the target node's worktree boundary (verified by both `pathHasDirPrefix`
     against the canonical worktree root and a project-scoped `PolicyBroker.CheckPathAccess` write
     check, preventing cross-project/cross-worktree path escapes) and is already recorded in
     **`FlowScopes[flow_run_id].ActiveTargetPaths`** for that specific target Flow run, and (c)
     that target Flow scope proves a prior Plan-Swarm-authorized agent launch via
     **`FlowScopeState.HasLaunchedAgent` / `AuthorizedTargets`**, so a Flow that never launched
     agent nodes can never use the exemption. Each Flow's `ActiveTargetPaths` set is fed **only**
     by `target_paths[]` declared on `kind = "agent"` nodes of that Flow — `exec` / `select` node
     paths are never recorded — and session `EditedFiles` are **never merged** into it, so a file
     the model merely edited by hand can never widen the exemption. Because `FlowScopes` is keyed
     by `flow_run_id`, creating Flow B never wipes Flow A's `ActiveTargetPaths`, and Flow B
     `ace_flow_add_nodes` cannot borrow Flow A's targets. An exempted wave also **never arms
     per-turn agent-flow credit** (`FlowScopeState.AuthorizedTargets` and `HasLaunchedAgent` are
     left unchanged), so one bounded exempt `ace_flow_add_nodes` in turn N can never escalate the
     rest of turn N: a second `ace_flow_add_nodes` in the same turn that touches an untouched file
     or carries two `agent` nodes is denied again. Every other shape stays gated: multiple `agent`
     nodes, a fresh `ace_flow_create`, an omitted or empty `target_paths[]`, any path outside the
     target node's worktree or not in the target Flow's recorded agent target-path set, or a path
     count above the cap.

### Preset Profiles (`minimal` / `coding` / `orchestrator` / `standard`)

`ToolPreset.Preset` selects the static schema surface injected into Layer A, so an unrecognized or
empty preset value falls back to `standard` via `normalizedToolPreset`; presets only filter the
interactive listing, so the Part B **33 / 35 registered tool counts are unchanged** and the only
preset-specific matrix column is the `orchestrator` one (Flow/Swarm tools and session-scoped
`ace_session_projects_set` gated on `isOrchestratorPreset`, remaining 7 workspace admin tools gated
on `isWorkspaceAdminPreset`):

- **`minimal`** — 6 core tools (see above), used by the smallest local models.
- **`coding`** — exactly 8 tools for coding-focused turns that never orchestrate flows, swarms, or
  workspace administration: `ace_read`, `ace_search`, `ace_edit`, `ace_shell`, `ace_exec`,
  `ace_macro`, `ace_fact_append`, and `ace_request_handoff`. It is the MCP schema token diet
  profile: it keeps every file/search/shell/macro/fact/handoff capability of `standard` while
  dropping the 7 flow tools, the 5 coordinator swarm tools, session-scoped
  `ace_session_projects_set`, and the 7 workspace admin tools, so the frozen Layer A schema block
  stays small enough for tight context budgets.
- **`orchestrator`** — **21 tools (23 with the conditional web tools)**: the 8 interactive core
  tools, the 7 flow tools, the 5 coordinator swarm tools, and session-scoped
  `ace_session_projects_set`, omitting the 7 remaining workspace admin tools (`ace_project_*`,
  `ace_settings_*`) while keeping full Flow DAG, Swarm coordination, and live session project
  linking (`ace_session_projects_set` stays hidden in `read_only`, `flow_worker`, `swarm_worker`,
  `side_session`, and `ephemeral` contexts, and is refused at runtime in `ask_plan` or
  non-interactive sessions). Sessions on this preset stay orchestration-capable, so the per-turn
  Plan-Swarm Gate above keeps applying, and the smaller frozen Layer A schema block keeps the
  static prefix compatible with long-lived Layer A Frozen Prefix sessions.
- **`standard`** — the full daemon surface: **28 tools (30 with the conditional web tools)** — 8
  core tools plus 7 flow tools, 5 coordinator swarm tools, session-scoped
  `ace_session_projects_set`, and the 7 workspace admin tools, minus the member-only,
  flow-worker-only, and side-session-only entries.

### `ace_read`, `ace_search`, `ace_shell` and Multi-Hunk `ace_edit` Contract (Wave 3)

- **`ace_read`** — arguments `path`, optional `mode` (`raw` \| `hashline` \| `outline`), optional
  `start_line` / `end_line` (1-based, inclusive). The range pair narrows the returned window to
  that slice (`hashline` mode keeps the document's original 1-based line numbers in each
  `<line>:<hash4>| ` prefix so refs remain valid for `ace_edit`); `mode="outline"` returns a
  structural skeleton instead of the full body — `go/parser`-derived package, imports, type, func,
  and method declarations for `.go` files, and headings plus top-level declarations (class, func,
  def, struct, enum, interface, and similar) for text formats. `ace_read` always enforces
  `policy.Broker` `AccessRead` on the canonical path and still rejects binary/NUL/invalid-UTF-8
  files. `ace_read` opens the canonical target with `procutil.OpenFileNoFollow` (`O_NOFOLLOW`) and
  verifies `Lstat` vs `Fstat` device/inode identity before reading, failing closed with zero skill-hit
  side effects on symlink-swap or inode-swap TOCTOU races; `procutil.ReadFileNoFollow` additionally
  opens with `O_NONBLOCK` so a FIFO-swap TOCTOU between `Lstat` and open cannot block indefinitely
  before `f.Stat` rejects non-regular files and verifies inode identity. An optional batch `paths[]` (mutually exclusive with `path`, at most `20` paths) reads
  several files in one call: every path independently passes its own `policy.Broker` `AccessRead`
  authorization plus the regular-file and UTF-8 check (so a denied, binary, or non-regular entry
  fails on its own without leaking content), and the combined per-path windows are capped
  aggregate at **`1200` lines / `64 KiB`**. The batch path **defers `skillHitHook` until every path
  has passed validation**, so a rejected batch records **zero** skill-hit side effects, and an
  oversized **first** file still returns a **bounded truncated** window instead of an empty
  truncation notice (the aggregate cap trims the emitted content, never the whole response).
- **`ace_search`** — read-only, bounded UTF-8 search backed by **ripgrep** when an `rg` binary
  resolves (pure-Go fallback otherwise): glob + literal/regex matching over the worktree with a hard
  result cap, returning `path:line: text` hits. `mode` (`matches` default \| `files` \| `count`),
  `file_type` (validated `rg --type` name such as `go` / `nix` / `rust` / `md`), and
  `include_ignored` (default `false`, so `.gitignore` rules are respected via `--no-require-git`)
  drive the `rg` invocation (`--no-follow --no-config --color never --max-filesize 2M --sort path`,
  `--files` for glob-only listing, `--fixed-strings` for literal patterns, `--json` for
  `matches`). Every emitted path is `Lstat`-verified as a regular file (never a symlink) and
  authorized through the per-file `policy.Broker` path check before any line or count is printed, so
  denied paths are never opened; hitting `max_results` cancels the run context and kills the `rg`
  process group immediately.
- **`ace_shell`** — `cmd` plus optional `raw` (`false` default). While the session profile sets
  `ToolPreset.shell_rtk_compress = true`, `rtk` is resolved from `PATH` and a **single simple
  command** (no pipes, redirections, chaining, subshells, expansions, env assignments, or `bin`
  containing `/`) from a strict allowlist — `git status|log|diff`, `ls`, `tree`, `go test`,
  `cargo test|clippy`, `golangci-lint run`, `pytest` — is executed directly as
  `rtk <argv...>` with no extra shell re-parsing, so verbose output reaches the model compressed.
  Output is never wrapped when `raw=true`, when compression is disabled, when the command requests
  machine-readable or security-sensitive output (`--porcelain`, `-z`, `--format`/`--pretty`,
  `--binary`/`--patch`/`--numstat`/`--shortstat`, `-1`/`-0`, `-json`, `--message-format`,
  `--out-format`, `--json-report`, `-q`, `--tb=no`, …), or when `rtk` is absent.
- **Multi-hunk `ace_edit`** — `edits[]` (each `{start_ref, end_ref, replacement, anchor_ref?}`)
  applies an atomic multi-hunk edit: every hunk is validated against the *original* document before
  any byte is written, hunks are applied **bottom-up** (descending start line) so earlier line
  numbers never shift mid-call, and overlapping hunks, any stale ref, or any line-limit violation
  reject the whole call with zero bytes written. Per-hunk changed lines stay bounded by
  `max_single_edit_lines`, while the aggregate across hunks is capped at
  `3 * max_single_edit_lines` only when a `<plan>` has been recorded for the turn. `anchor_ref`
  adds an optional interior `<line>:<hash4>` guard inside `start_ref..end_ref`. Any stale
  start/end/anchor hash returns `ErrStaleHashline` with a refreshed `+/- 8` line `line:hash4| `
  window around the requested range and without touching disk.

### Shell, Exec, Offload Routing and Wait-Slice Contract

Full catalog in `docs/contracts/timeouts.md`; the MCP-visible behavior is:

- **`ace_shell`** — `mcp.DefaultShellTimeout` is `0`, so a shell call is bounded by caller
  cancellation and PGID reap (`SIGTERM` grace `500ms` before `SIGKILL`) rather than a hard
  wall-clock cap. When offload is configured, a heavy command matching
  `execution.auto_offload_patterns` is transparently delegated to the execution router. When
  `execution.sandbox.mode != "off"` (`WithSandboxPolicy`), local `ace_shell` (both direct and
  RTK-wrapped) and local `ace_macro` shell steps execute through `procutil.PrepareSandboxedCommand`
  and fail closed on `procutil.ErrSandboxUnavailable` with `0` spawns when `fail_if_unavailable` is
  `true`.
- **`ace_exec` / `ace_macro` (`action="run"`)** — `backend` `""`/`"default"` routes through
  `gate.ExecutionRouter` to the offload backend when `execution.offload_broker_url != ""` and the
  request is `lock_class == "heavy"` or matches `execution.auto_offload_patterns`; everything else
  runs locally, and a standalone setup (`offload_broker_url == ""`) falls back cleanly to local.
  Active `SandboxPolicy` is forwarded on `ExecRequest.Sandbox` (and wired as the `LocalExecutor`
  default with daemon secret paths in `DeniedReadPaths` and `os.Executable()` `__sandbox-exec` as
  the Linux Landlock trampoline). `policy.RenderAndValidateMacroStep` additionally rejects any macro
  template, parameter default, argument, or rendered command containing invisible, bidi, Unicode
  Tag, or dangerous C0/C1 control runes (`procutil.InspectInvisibleUnicode`).
  Explicit `backend = "local"` / `"offload"` always wins. Detached results
  (`detached_queued` / `detached_running`) carry a JSON payload that includes
  `executed_backend` (the backend that actually ran the command) and `routing_reason` (why that
  route was chosen) when set; a synchronous `passed` result returns the raw command output
  unchanged for caller compatibility.
- **`ace_flow_wait` / `ace_swarm_wait`** — bounded wait slices: default `120s`, max `300s`
  (`MaxFlowWaitTimeoutSec` / `MaxSwarmWaitTimeoutSec`); pass `<= 150s` behind an ACP client whose
  MCP tool-call timeout is `180s`. On slice expiry the call is a success (never a tool error) and
  returns the current snapshot with `wait_elapsed: true`, `still_running: true`, and a re-wait
  `hint`.
- **`ace_flow_node_action(action="skip")`** — requires a non-empty `reason`, tags the node
  `[mcp_skip]`, and refuses to skip a `running` `exec` node; a `running` `agent` node is stopped
  first and skipped. The `reason` is scrubbed via `procutil.ScrubSecrets` before it is checked for
  emptiness and persisted, so secret-bearing text is never stored on the node.

### Additional Visibility Rules

1. `ace_edit` is dropped whenever `EditStrategy.Mode == read_only` or the configured strategy
   cannot be resolved.
2. `ace_fact_append` and `ace_request_handoff` are dropped in read-only sessions in addition to
   the ephemeral rule above.
3. `ListTools(profile)` (no context) always excludes `ace_swarm_post`, `ace_swarm_board`, and
   `ace_parent_context`.
4. `ace_swarm_board` and `ace_swarm_post` are exempt from the per-turn `MaxToolSteps` budget. `ace_swarm_board` responses are additionally byte-bounded: multi-entry pages of `SwarmBoardResponse{entries, next_seq, has_more?}` are capped at **`DefaultSwarmBoardMaxBytes = 6144`** serialized JSON bytes, so a large board returns only a leading prefix with `has_more: true` and `next_seq` set to the last included entry's `seq`, and calling again with `since_seq: next_seq` continues with no gaps or duplicates. Pagination always returns at least **1** entry for forward progress, so a single entry whose serialized form exceeds 6144 bytes is still returned in full as a one-entry page.
5. Per-turn `ace_swarm_post` calls are capped at 32.
6. Registration is idempotent: `ace_parent_context` and `ace_macro` are only registered when a
   provider/controller is attached and are skipped if already present.
7. `ace_web_search` and `ace_web_fetch` are dropped from every listing and refused on dispatch
   whenever `[web_search].endpoint` is empty, regardless of preset or session class (see
   [Conditional Web Tools](#conditional-web-tools-cond)).

### Names That Must Never Appear as Registered Tools

The following names are legacy, renamed, or never existed. Their presence in the registry — or
in this table — is a contract violation:

- `ace_flow_show`, `ace_swarm_show` — superseded by `ace_flow_get` / `ace_swarm_get`.
- `ace_flow_ack` — superseded by `ace_flow_node_action`.
- `ace_admin_*` — no administrative MCP tools exist; workspace administration uses
  `ace_settings_*` and `ace_project_*`.
- `ace_swarm_stop`, `ace_flow_stop`, `ace_session_*` other than `ace_session_projects_set`.
