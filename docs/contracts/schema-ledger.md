# Tier-1 Contract — Schema Ledger (`core.db` and `archive.db`)

Status: normative single source of truth (SSOT). Machine-verified.

## CurrentSchemaVersion

```
CurrentSchemaVersion = 16
```

Declared once, in `internal/db/schema.go` (`const CurrentSchemaVersion = 16`). Every change to
`core.db` DDL must append a new migration and bump this constant in the same change.

## Migration Ledger (`v1`..`v16`)

Applied in order by `applyMigrations` (`internal/db/db.go`), each inside one transaction, each
recorded in `schema_migrations(version, applied_at)`. A migration whose `version` row already
exists is skipped, so migrations must be idempotent on replay.

| Version | Migration Name | Summary |
| --- | --- | --- |
| v1 | `0001_v5_core` | Creates the 12 core tables (`projects`, `sessions`, `attachments`, `checkpoints`, `handoff_cards`, `events`, `prompt_queue`, `flow_runs`, `flow_nodes`, `flow_edges`, `outbox_notifications`, `incident_fingerprints`), the `events_fts` FTS5 trigram virtual table, the `events_ad` delete trigger, and the v1 indexes. |
| v2 | `0002_sessions_effort` | Adds `sessions.effort TEXT NOT NULL DEFAULT ''` when absent. |
| v3 | `0003_knowledge_proposals` | Creates `knowledge_proposals` plus `idx_knowledge_proposals_status`. |
| v4 | `0004_app_settings` | Creates `app_settings` (key/value JSON settings ledger). |
| v5 | `0005_knowledge_proposals_sources` | Rebuilds `knowledge_proposals` via a staging table so foreign keys (`project_id`, `session_id`) are sanitized and the status index is recreated. |
| v6 | `0006_projects_default_links` | Adds `projects.default_linked_project_ids TEXT NOT NULL DEFAULT '[]'`. |
| v7 | `0007_learning_loop` | Creates `activity_epochs`, `knowledge_items`, `tool_macros`, `tool_command_log` and their indexes. |
| v8 | `0008_swarm_and_quota` | Creates `quota_usage_hourly`, `swarm_runs`, `swarm_members`, `swarm_entries` and their indexes; adds engine/model/effort/fallback columns to `flow_nodes`. |
| v9 | `0009_flow_nodes_composite_pk` | Rebuilds `flow_nodes` with `PRIMARY KEY (run_id, id)` and `flow_edges` with composite foreign keys so distinct runs may reuse node IDs; rebuilds `flow_node_meta` only when it already exists. |
| v10 | `0010_passkeys_and_shared_drafts` | Creates `webauthn_credentials`, `prompt_drafts`, `session_draft_inputs` plus `idx_prompt_drafts_created`. |
| v11 | `0011_session_create_idempotency` | Creates `session_create_idempotency` with `idx_session_create_idempotency_session` and `idx_session_create_idempotency_hash_created`. |
| v12 | `0012_blob_refs_ops_runs_and_fts_norm` | Creates `blob_refs` (normalized CAS reference ledger), `session_project_tokens` (relational project ownership), and `event_short_tokens` (1-2 rune search tokens) with their indexes and maintenance triggers; backfills all three from existing rows, blanks the denormalized `events_fts.title` and `events_fts.project_tokens` columns, and records one migration row. |
| v13 | `0013_session_pin` | Adds the nullable `sessions.pinned_at INTEGER` column (Unix seconds, `NULL` = unpinned) guarded by `hasTableColumnTx`, so replayed runs are no-ops and every existing session row stays unpinned. |
| v14 | `0014_swarm_review_rounds` | Idempotently adds nullable `projects.plan_swarm_review_rounds INTEGER`, `projects.impl_swarm_review_rounds INTEGER`, `sessions.plan_swarm_review_rounds INTEGER`, and `sessions.impl_swarm_review_rounds INTEGER` (each guarded by `hasTableColumnTx`, `NULL` = inherit parent scope, `0` = disabled, `-1` = unlimited, `1..50` = finite cap), so replayed runs are no-ops and every existing row stays `NULL` = inherit. |
| v15 | `v15_auth_tokens_and_share_links` | Creates `api_tokens` (scoped API tokens storing SHA-256 `token_hash`, `scopes_json`, optional `session_id`, `expires_at`, `revoked_at`, `created_at`, `last_used_at`) and `share_links` (signed read-only guest share links referencing `sessions(id) ON DELETE CASCADE` with `secret_hash`, `label`, `expires_at`, `revoked_at`, `created_at`) plus `idx_api_tokens_hash_revoked` and `idx_share_links_session_id`. |
| v16 | `v16_flow_peer_mailbox` | Creates `flow_mailbox_messages` (bounded peer-to-peer Flow worker mailbox with composite foreign keys to `flow_runs(id)` and `flow_nodes(run_id, id)` `ON DELETE CASCADE`, `CHECK(round_trip >= 1)`, and `CHECK(verdict IN ('', 'GO', 'CONDITIONAL_GO', 'NO_GO'))`) plus `idx_flow_mailbox_run_to` and `idx_flow_mailbox_pair`; idempotently adds `flow_runs.max_peer_round_trips INTEGER NOT NULL DEFAULT 0` (guarded by `hasTableColumnTx`; `0` = default `3`, range `0..50`). |

## `core.db` Table Ledger

Every table observable in `sqlite_master` on a fully migrated database. FTS5 internal shadow
tables (`events_fts_data`, `events_fts_idx`, `events_fts_content`, `events_fts_docsize`,
`events_fts_config`) are intentionally omitted: they are owned by SQLite, not by this schema.

| Table | Introduced | Notes |
| --- | --- | --- |
| `schema_migrations` | pre-v1 | Bookkeeping table created by `applyMigrations` before any migration runs; `version INTEGER PRIMARY KEY`, `applied_at INTEGER NOT NULL`. Not a domain table. |
| `projects` | v1 | Project registry; `monogram` unique, `root_path`, `capability_tags` JSON, `accent_token`, `pinned_rank`. v6 adds `default_linked_project_ids`. v14 adds nullable `plan_swarm_review_rounds INTEGER` and `impl_swarm_review_rounds INTEGER` (`NULL` = inherit global scope, `0` = disabled, `-1` = unlimited, `1..50` = finite cap). |
| `sessions` | v1 | Session ledger with attention state, worktree path, project binding; v2 adds `effort`; v13 adds nullable `pinned_at INTEGER` (Unix seconds, `NULL` = unpinned; archiving a session clears it; auto-archiving skips pinned rows via `pinned_at IS NULL OR pinned_at <= 0`); v14 adds nullable `plan_swarm_review_rounds INTEGER` and `impl_swarm_review_rounds INTEGER` per-session overrides (`NULL` = inherit project/global scope, `0` = disabled, `-1` = unlimited, `1..50` = finite cap). |
| `attachments` | v1 | CAS blob metadata: `sha256` primary key, `mime_type`, `byte_size`, `compression`, `storage_rel_path`, `created_at`. |
| `checkpoints` | v1 | Per-turn workspace checkpoints, `PRIMARY KEY (session_id, turn_seq)`; carries `visual_manifest_sha256` and `evidence_blob_hashes_json`. |
| `handoff_cards` | v1 | Human-intervention cards with status constrained to `pending`, `answered`, `expired`, or `canceled`; index `idx_handoff_cards_session_status`. |
| `events` | v1 | Append-only event log, `seq INTEGER PRIMARY KEY AUTOINCREMENT`; index `idx_events_session_turn`; `payload_blob_sha256` references `attachments`. |
| `events_fts` | v1 | FTS5 virtual table (`tokenize = 'trigram'`) over `session_id` (unindexed), `project_tokens`, `title`, `summary_text`, `error_or_cmd_excerpt`, `changed_files_text`. Maintained by the `events_ad` delete trigger plus explicit upserts. Since v12 the `title` and `project_tokens` columns are always blank: title matching reads live `sessions.title` and project filtering reads `session_project_tokens`, so session renames and project promotion never rewrite historical FTS rows. |
| `prompt_queue` | v1 | Queued composer prompts per session with `attachment_hashes` JSON and monotonic `position`. |
| `flow_runs` | v1 | Flow DAG run header bound to a primary project; v16 adds `max_peer_round_trips INTEGER NOT NULL DEFAULT 0` (per-run peer mailbox round-trip cap; `0` = default `3`, valid `0..50`). |
| `flow_nodes` | v1 | Flow node rows; v8 adds engine/model/effort/fallback columns; v9 rebuilds with `PRIMARY KEY (run_id, id)` and composite FKs. Index `idx_flow_nodes_run_status`. |
| `flow_edges` | v1 | Flow DAG edges; v9 rebuilds with composite FK to `flow_nodes(run_id, id)`. |
| `outbox_notifications` | v1 | Outbox for external notification delivery with `external_upsert_key`; index `idx_outbox_upsert_unresolved`. |
| `incident_fingerprints` | v1 | Deduplication ledger for ingested incidents. |
| `knowledge_proposals` | v3 | Knowledge proposals; v5 rebuilds the table (sanitized FKs, recreated index). Constrained `source_kind`, `dimension`, `target_kind`, `confidence`, `lint_status`, `critic_verdict`, `status`. |
| `app_settings` | v4 | Key/value JSON settings ledger (`user_settings_v1`, `deleted_project_ids_v1`, and other keys). |
| `activity_epochs` | v7 | Idle-activity epochs used to prune stale knowledge items. |
| `knowledge_items` | v7 | Auto-generated knowledge items; index `idx_knowledge_items_scope_status`. |
| `tool_macros` | v7 | Curated reusable tool macros; index `idx_tool_macros_scope_status`. |
| `tool_command_log` | v7 | Mined shell command log for macro synthesis; index `idx_tool_command_log_proj_mined`. |
| `quota_usage_hourly` | v8 | Hourly quota accounting buckets; index `idx_quota_usage_hourly_hour`. |
| `swarm_runs` | v8 | Swarm run header (origin session, isolation mode, status); two indexes. |
| `swarm_members` | v8 | Swarm member rows (`role_kind` constrained to `lens` or `anchor`), token/cost counters, `spilled_blob_hashes_json`; `PRIMARY KEY (run_id, member_id)`. |
| `swarm_entries` | v8 | Swarm board entries (`entry_kind` constrained to `finding`, `note`, `question`, `answer`, `claim`, or `adjudication`), `payload_blob_sha256` references `attachments`; index `idx_swarm_entries_run_seq`. |
| `webauthn_credentials` | v10 | Passkey credentials (COSE public key, alg, AAGUID, transports, sign count). |
| `prompt_drafts` | v10 | Cross-browser shared composer drafts; index `idx_prompt_drafts_created`. |
| `session_draft_inputs` | v10 | Unsent reply buffer per session (`PRIMARY KEY (session_id)`). |
| `session_create_idempotency` | v11 | Idempotency ledger mapping client keys (including synthetic `session:<id>` / `draft:<id>`) to the created session; two indexes. |
| `blob_refs` | v12 | Normalized CAS reference ledger, `PRIMARY KEY (owner_kind, owner_id, sha256)` with `sha256` referencing `attachments(sha256) ON DELETE CASCADE` and `idx_blob_refs_sha256`. `owner_kind` is one of `event`, `checkpoint`, `flow_node`, `prompt_queue`, `swarm_entry`, `swarm_member`, `prompt_draft`, `handoff_card`, `knowledge_proposal`. Eight of the nine owner kinds are maintained by full per-table `*_blob_refs_ai`/`_au`/`_ad` trigger sets; `knowledge_proposals` has only an `AFTER DELETE` trigger (`knowledge_proposals_blob_refs_ad`) because its inserts and updates are registered transactionally from Go by `db.SyncBlobRefsTx`. |
| `session_project_tokens` | v12 | Relational project-ownership index, `PRIMARY KEY (project_mono, session_id)` with `session_id` referencing `sessions(id) ON DELETE CASCADE` and `idx_session_project_tokens_session`. Mirrors `sessions.primary_project_id` (falling back to `GENERAL`) plus `sessions.linked_project_ids`, kept in lockstep by the `sessions_project_tokens_ai`/`_au`, `projects_project_tokens_au`, and `projects_project_tokens_ad` triggers. |
| `event_short_tokens` | v12 | Indexed 1-2 rune search tokens, `PRIMARY KEY (token, event_seq)` with `event_seq` referencing `events(seq) ON DELETE CASCADE` and `idx_event_short_tokens_event_seq`. Populated by `InsertEventTx`/`RebuildFTS` from `summary_text`, `error_or_cmd_excerpt`, and `checkpoints.changed_files_text`. |
| `api_tokens` | v15 | Scoped API token ledger (`id`, `name`, unique SHA-256 `token_hash`, `scopes_json`, optional `session_id` binding, nullable `expires_at`, `revoked_at`, `created_at`, `last_used_at`); index `idx_api_tokens_hash_revoked`. Raw secrets are returned once at creation and never stored. |
| `share_links` | v15 | Read-only guest share link ledger (`id`, `session_id` referencing `sessions(id) ON DELETE CASCADE`, `secret_hash`, `label`, nullable `expires_at`, `revoked_at`, `created_at`); index `idx_share_links_session_id`. |
| `flow_mailbox_messages` | v16 | Bounded peer-to-peer Flow worker mailbox (`id`, `run_id`, `from_node_id`, `to_node_id`, `round_trip >= 1`, `verdict` in `''`/`GO`/`CONDITIONAL_GO`/`NO_GO`, scrubbed `body` `<= 16 KiB`, `created_at`) with cascading composite FKs to `flow_runs(id)` and `flow_nodes(run_id, id)`; indexes `idx_flow_mailbox_run_to` and `idx_flow_mailbox_pair`. |
| `flow_node_meta` | lazy (not a migration) | Execution metadata per node (`PRIMARY KEY (run_id, node_id)`). Created on demand by `internal/flow` when a Flow engine is initialized, so FlowEngine-less databases legitimately lack it. Rebuilt by v9 only if already present. |

## `archive.db` Table Ledger

`archive.db` is a separate, frozen, read-only SQLite database attached through
`db.WithArchiveDBPath` and produced by `internal/migrate`. It is never migrated by
`applyMigrations` and is not versioned by `schema_migrations`.

| Table | Notes |
| --- | --- |
| `archived_sessions` | Frozen session headers removed from the live database. |
| `archived_messages` | Frozen user/assistant message rows for archived sessions. |
| `archived_events_fts` | FTS5 virtual table over archived events; shadow tables are SQLite-owned and omitted here. |
| `archived_flow_runs` | Frozen flow run headers. |
| `archived_flow_nodes` | Frozen flow node rows. |
| `archived_flow_edges` | Frozen flow DAG edges. |
| `archived_flow_events` | Frozen flow event stream. |
| `archived_kanban_tasks` | Frozen scheduled-task rows. |

## Index Ledger

Explicit (non-automatic) indexes on `core.db`. SQLite's implicit `sqlite_autoindex_*` entries
for primary keys and unique constraints are omitted.

| Index | Table | Columns | Introduced |
| --- | --- | --- | --- |
| `idx_handoff_cards_session_status` | `handoff_cards` | `(session_id, status)` | v1 |
| `idx_events_session_turn` | `events` | `(session_id, turn_seq)` | v1 |
| `idx_flow_nodes_run_status` | `flow_nodes` | `(run_id, status)` | v1, recreated v9 |
| `idx_outbox_upsert_unresolved` | `outbox_notifications` | `(external_upsert_key, resolved_at)` | v1 |
| `idx_knowledge_proposals_status` | `knowledge_proposals` | `(status, created_at DESC)` | v3, recreated v5 |
| `idx_knowledge_items_scope_status` | `knowledge_items` | `(scope, status, item_kind)` | v7 |
| `idx_tool_macros_scope_status` | `tool_macros` | `(scope, status)` | v7 |
| `idx_tool_command_log_proj_mined` | `tool_command_log` | `(project_id, mined_at, id)` | v7 |
| `idx_quota_usage_hourly_hour` | `quota_usage_hourly` | `(hour_unix)` | v8 |
| `idx_swarm_runs_origin_status` | `swarm_runs` | `(origin_session_id, status, created_at DESC)` | v8 |
| `idx_swarm_runs_status_created` | `swarm_runs` | `(status, created_at DESC)` | v8 |
| `idx_swarm_members_run_status` | `swarm_members` | `(run_id, status)` | v8 |
| `idx_swarm_entries_run_seq` | `swarm_entries` | `(run_id, seq)` | v8 |
| `idx_prompt_drafts_created` | `prompt_drafts` | `(created_at DESC, id ASC)` | v10 |
| `idx_session_create_idempotency_session` | `session_create_idempotency` | `(session_id)` | v11 |
| `idx_session_create_idempotency_hash_created` | `session_create_idempotency` | `(request_hash, created_at DESC)` | v11 |
| `idx_blob_refs_sha256` | `blob_refs` | `(sha256)` | v12 |
| `idx_session_project_tokens_session` | `session_project_tokens` | `(session_id)` | v12 |
| `idx_event_short_tokens_event_seq` | `event_short_tokens` | `(event_seq)` | v12 |
| `idx_api_tokens_hash_revoked` | `api_tokens` | `(token_hash, revoked_at)` | v15 |
| `idx_share_links_session_id` | `share_links` | `(session_id)` | v15 |
| `idx_flow_mailbox_run_to` | `flow_mailbox_messages` | `(run_id, to_node_id, id)` | v16 |
| `idx_flow_mailbox_pair` | `flow_mailbox_messages` | `(run_id, from_node_id, to_node_id)` | v16 |

## Migration Application Contract

- `applyMigrations` opens a single writer transaction, creates `schema_migrations` if absent,
  then walks `dbMigrations` in ascending `version` order.
- For each entry it counts rows in `schema_migrations` for that `version`. A non-zero count
  skips the migration body entirely; a zero count runs `apply`, then inserts
  `(version, nowUnix)`.
- Any error rolls the whole transaction back, so a partially applied version can never be
  recorded as applied.
- Column additions are guarded by `hasTableColumnTx` so a replayed migration is a no-op.
- Table rebuilds (v5, v9) follow the staging pattern: create `<table>_vN_new`, copy rows with
  orphan foreign keys sanitized to `NULL`, drop the legacy table, rename the staging table, and
  recreate indexes.
- v9 rebuilds `flow_node_meta` only when the table already exists, because `flow_node_meta` is
  created lazily by the Flow engine and must remain absent on FlowEngine-less databases.
- Post-migration integrity is checked with `PRAGMA foreign_key_check`; violations are reported
  as `<table>(rowid=N) references <parent>(fkid=M)`.

## Schema Evolution Rules

1. Never edit an applied migration; append a new one and bump `CurrentSchemaVersion`.
2. Never drop a table or column without first archiving its rows into `archive.db`.
3. Any new blob-bearing column or table must be registered in the v12 `blob_refs` maintenance
   path in the same change: add the extraction trigger (or `db.SyncBlobRefsTx` call on the write
   path) so `blob_refs` keeps covering every reference source (see the CAS section below).
4. `events_fts` is maintained by the `events_ad` delete trigger plus explicit upserts on
   `events` insert and on `checkpoints.changed_files_text` updates; a new indexed field requires
   updating both the virtual table definition and the trigger path. `events_fts.title` and
   `events_fts.project_tokens` stay blank on purpose — never reintroduce denormalized session
   metadata there, and index 1-2 rune search terms through `event_short_tokens` instead.
5. FTS5 shadow tables (`events_fts_data`, `events_fts_idx`, `events_fts_content`,
   `events_fts_docsize`, `events_fts_config`) must never be referenced directly by application
   code.
6. Migrations must not import `internal/db` (see `docs/contracts/architecture-layers.md`); the
   legacy migration readers in `internal/migrate` use the sqlite driver directly.

## CAS Blob Reference Sources

A CAS blob row in `attachments` is live while `blob_refs` still holds a row for its `sha256`.
Since v12 the nine blob-bearing tables are normalized into
`blob_refs(sha256, owner_kind, owner_id, created_at)`, which `GCUnreferencedBlobs` treats as the
single source of truth: `attachments` rows older than the grace window with no matching
`blob_refs` row are deleted.

| # | Owner kind | Source table | Reference shape |
| --- | --- | --- | --- |
| 1 | `event` | `events` | `payload_blob_sha256` scalar plus `payload_json` text values walked by `json_tree` (e.g. `$.attachment_hashes[]`). |
| 2 | `checkpoint` | `checkpoints` | `visual_manifest_sha256` scalar plus `evidence_blob_hashes_json[]`. |
| 3 | `flow_node` | `flow_nodes` | `visual_manifest_sha256` scalar. |
| 4 | `prompt_queue` | `prompt_queue` | `attachment_hashes[]`. |
| 5 | `swarm_entry` | `swarm_entries` | `payload_blob_sha256` scalar. |
| 6 | `swarm_member` | `swarm_members` | `spilled_blob_hashes_json[]`. |
| 7 | `prompt_draft` | `prompt_drafts` | `payload_json` document walked by `json_tree`. |
| 8 | `handoff_card` | `handoff_cards` | `card_json` document walked by `json_tree`. |
| 9 | `knowledge_proposal` | `knowledge_proposals` | `title`, `cue`, `lesson`, `evidence_json`, `proposed_content`, `target_path`, `lint_report`, `critic_notes`, `adjudication_json` (registered by `SyncBlobRefsTx` on the proposal write paths; row deletes are covered by the `knowledge_proposals_blob_refs_ad` `AFTER DELETE` trigger). |

Reference extraction (`db.ExtractNormalizedSHA256Refs`, and the equivalent SQL prefix stripping in
the triggers) accepts bare 64-hex digests plus `sha256:<hex>` and `cas:sha256:<hex>` forms and
stores only the normalized bare lowercase digest, so JSON payloads that embed prefixed digests
still protect their blobs. Every insert is guarded by an `attachments` existence check, which
keeps the `blob_refs.sha256` foreign key satisfiable.

Maintenance: per-table `*_blob_refs_ai`/`_au`/`_ad` triggers keep `blob_refs` in lockstep with
each row's current references (an update clears the owner's rows before re-inserting them, and
row deletion — direct or via `ON DELETE CASCADE` — clears them) for the eight owner kinds whose
references are fully trigger-covered (`event`, `checkpoint`, `flow_node`, `prompt_queue`,
`swarm_entry`, `swarm_member`, `prompt_draft`, `handoff_card`). `knowledge_proposals` is the one
exception: it carries only the `knowledge_proposals_blob_refs_ad` `AFTER DELETE` trigger, while
its insert and update reference registration is performed transactionally from Go by
`db.SyncBlobRefsTx` on every proposal write path. New blob-bearing tables should prefer the
trigger-covered shape; when a table's references are only reachable from Go, it must still ship
an `AFTER DELETE` trigger so cascade deletes never leave stale rows.

GC invariants:

- `GCUnreferencedBlobs(ctx, nowUnix, graceSec)` deletes `attachments` rows older than `graceSec`
  (`DefaultBlobGCGraceSec = 14 * 86400`) that are absent from `blob_refs`, then unlinks the CAS
  files. Once a blob has no `blob_refs` row left, the next GC after the grace window reclaims it.
- `GCOrphanedBlobFiles` removes unreferenced CAS files from disk and re-checks
  `isBlobHashReferenced` (which consults `attachments`, `blob_refs`, and the raw blob-bearing
  columns/JSON documents) immediately before each unlink to close the race with a concurrent
  reference insert.
- `RecordAttachment` / `PutAndRecordBlob` insert blob metadata idempotently; hash lists written
  through `NormalizeHashListJSON` are normalized to bare 64-char lowercase hex.
