package db

// CurrentSchemaVersion is the latest SQLite schema migration version.
const CurrentSchemaVersion = 16

// schemaV1SQL matches docs/spec.md §8.1 verbatim (all 12 core tables, events_fts trigram,
// events_ad trigger, and all 4 indexes).
const schemaV1SQL = `
CREATE TABLE projects (
    id              TEXT PRIMARY KEY,
    monogram        TEXT NOT NULL UNIQUE,
    category_glyph  TEXT NOT NULL,
    display_name    TEXT NOT NULL,
    root_path       TEXT NOT NULL,
    capability_tags TEXT NOT NULL DEFAULT '[]',
    accent_token    TEXT NOT NULL,
    pinned_rank     INTEGER,
    plan_swarm_review_rounds INTEGER,
    impl_swarm_review_rounds INTEGER,
    created_at      INTEGER NOT NULL
);

CREATE TABLE sessions (
    id                        TEXT PRIMARY KEY,
    primary_project_id        TEXT REFERENCES projects(id) ON DELETE SET NULL,
    linked_project_ids        TEXT NOT NULL DEFAULT '[]',
    parent_session_id         TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    active_flow_run_id        TEXT,
    flow_node_id              TEXT,
    title                     TEXT NOT NULL,
    source                    TEXT NOT NULL,
    task_kind                 TEXT NOT NULL DEFAULT 'general',
    mode                      TEXT NOT NULL DEFAULT 'act',
    unattended_mode           INTEGER NOT NULL DEFAULT 0,
    worktree_path             TEXT NOT NULL,
    git_branch                TEXT,
    role_id                   TEXT NOT NULL DEFAULT 'implementer',
    engine_id                 TEXT NOT NULL,
    model_id                  TEXT NOT NULL,
    effort                    TEXT NOT NULL DEFAULT '',
    behavior_profile_id       TEXT NOT NULL,
    acp_session_ref           TEXT,
    frozen_prefix_sha256      TEXT,
    user_turn_epoch           INTEGER NOT NULL DEFAULT 0,
    pruned_up_to_turn         INTEGER NOT NULL DEFAULT 0,
    attention_state           TEXT NOT NULL DEFAULT 'running',
    attention_summary         TEXT,
    execution_lease_id        TEXT,
    consecutive_gate_failures INTEGER NOT NULL DEFAULT 0,
    repro_evidence_ref        TEXT,
    pinned_at                 INTEGER,
    plan_swarm_review_rounds  INTEGER,
    impl_swarm_review_rounds  INTEGER,
    turn_count                INTEGER NOT NULL DEFAULT 0,
    context_usage_pct         INTEGER NOT NULL DEFAULT 0,
    last_event_seq            INTEGER NOT NULL DEFAULT 0,
    updated_at                INTEGER NOT NULL
);

CREATE TABLE attachments (
    sha256              TEXT PRIMARY KEY,
    mime_type           TEXT NOT NULL,
    byte_size           INTEGER NOT NULL,
    compression         TEXT NOT NULL DEFAULT 'none',
    storage_rel_path    TEXT NOT NULL,
    created_at          INTEGER NOT NULL
);

CREATE TABLE checkpoints (
    session_id                   TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    turn_seq                     INTEGER NOT NULL,
    user_prompt_raw              TEXT NOT NULL,
    pre_tree_sha                 TEXT,
    post_tree_sha                TEXT,
    agent_created_untracked_json TEXT NOT NULL DEFAULT '[]',
    skipped_paths_json           TEXT NOT NULL DEFAULT '[]',
    changed_files_text           TEXT NOT NULL DEFAULT '',
    verification_status          TEXT NOT NULL DEFAULT 'none',
    review_verdict_json          TEXT,
    autonomous_decisions_json    TEXT NOT NULL DEFAULT '[]',
    visual_manifest_sha256       TEXT REFERENCES attachments(sha256),
    evidence_blob_hashes_json    TEXT NOT NULL DEFAULT '[]',
    created_at                   INTEGER NOT NULL,
    PRIMARY KEY (session_id, turn_seq)
);

CREATE TABLE handoff_cards (
    id          TEXT PRIMARY KEY,
    session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    status      TEXT NOT NULL CHECK(status IN ('pending','answered','expired','canceled')),
    card_json   TEXT NOT NULL,
    created_at  INTEGER NOT NULL,
    resolved_at INTEGER
);
CREATE INDEX idx_handoff_cards_session_status ON handoff_cards(session_id, status);

CREATE TABLE events (
    seq                  INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id           TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    turn_seq             INTEGER NOT NULL,
    layer                INTEGER NOT NULL,
    kind                 TEXT NOT NULL,
    summary_text         TEXT NOT NULL,
    error_or_cmd_excerpt TEXT NOT NULL DEFAULT '',
    payload_json         TEXT,
    payload_blob_sha256  TEXT REFERENCES attachments(sha256),
    created_at           INTEGER NOT NULL
);
CREATE INDEX idx_events_session_turn ON events(session_id, turn_seq);
CREATE VIRTUAL TABLE events_fts USING fts5(
    session_id UNINDEXED, project_tokens, title, summary_text, error_or_cmd_excerpt, changed_files_text,
    tokenize = 'trigram'
);
CREATE TRIGGER events_ad AFTER DELETE ON events BEGIN
    DELETE FROM events_fts WHERE rowid = OLD.seq;
END;

CREATE TABLE prompt_queue (
    id                  TEXT PRIMARY KEY,
    session_id          TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    mode                TEXT NOT NULL,
    content             TEXT NOT NULL,
    attachment_hashes   TEXT NOT NULL DEFAULT '[]',
    position            INTEGER NOT NULL,
    created_at          INTEGER NOT NULL
);

CREATE TABLE flow_runs (
    id                   TEXT PRIMARY KEY,
    primary_project_id   TEXT REFERENCES projects(id) ON DELETE SET NULL,
    linked_project_ids   TEXT NOT NULL DEFAULT '[]',
    origin_session_id    TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    title                TEXT NOT NULL,
    max_peer_round_trips INTEGER NOT NULL DEFAULT 0,
    current_wave         INTEGER NOT NULL DEFAULT 1,
    total_waves          INTEGER NOT NULL DEFAULT 1,
    status               TEXT NOT NULL,
    created_at           INTEGER NOT NULL,
    finished_at          INTEGER
);

CREATE TABLE flow_nodes (
    id                        TEXT PRIMARY KEY,
    run_id                    TEXT NOT NULL REFERENCES flow_runs(id) ON DELETE CASCADE,
    wave_index                INTEGER NOT NULL DEFAULT 1,
    node_kind                 TEXT NOT NULL DEFAULT 'agent',
    project_id                TEXT REFERENCES projects(id) ON DELETE SET NULL,
    repo_path                 TEXT,
    worktree_path             TEXT,
    lock_class                TEXT NOT NULL DEFAULT 'light',
    resource_lock             TEXT,
    title                     TEXT NOT NULL,
    prompt_spec               TEXT NOT NULL DEFAULT '',
    worker_session_id         TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    status                    TEXT NOT NULL,
    resolution_state          TEXT NOT NULL DEFAULT 'unresolved',
    consecutive_gate_failures INTEGER NOT NULL DEFAULT 0,
    review_verdict_json       TEXT,
    visual_manifest_sha256    TEXT REFERENCES attachments(sha256),
    completed_order           INTEGER,
    error_summary             TEXT,
    updated_at                INTEGER NOT NULL
);
CREATE INDEX idx_flow_nodes_run_status ON flow_nodes(run_id, status);

CREATE TABLE flow_edges (
    run_id              TEXT NOT NULL REFERENCES flow_runs(id) ON DELETE CASCADE,
    from_node_id        TEXT NOT NULL REFERENCES flow_nodes(id) ON DELETE CASCADE,
    to_node_id          TEXT NOT NULL REFERENCES flow_nodes(id) ON DELETE CASCADE,
    PRIMARY KEY (run_id, from_node_id, to_node_id)
);

CREATE TABLE outbox_notifications (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    event_dedup_key     TEXT NOT NULL UNIQUE,
    external_upsert_key TEXT NOT NULL,
    tier                INTEGER NOT NULL,
    session_id          TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    payload_json        TEXT NOT NULL,
    delivered_mask      INTEGER NOT NULL DEFAULT 0,
    resolved_at         INTEGER
);
CREATE INDEX idx_outbox_upsert_unresolved ON outbox_notifications(external_upsert_key, resolved_at);

CREATE TABLE incident_fingerprints (
    job_id              TEXT PRIMARY KEY,
    last_fingerprint    TEXT,
    last_severity       INTEGER NOT NULL DEFAULT 0,
    cooldown_sec        INTEGER NOT NULL DEFAULT 14400,
    last_alerted_at     INTEGER,
    rolling_session_id  TEXT REFERENCES sessions(id) ON DELETE SET NULL
);
`

// schemaV3KnowledgeProposalsSQL defines the Phase 1.5 knowledge_proposals table and status index.
const schemaV3KnowledgeProposalsSQL = `
CREATE TABLE IF NOT EXISTS knowledge_proposals (
    id               TEXT PRIMARY KEY,
    project_id       TEXT REFERENCES projects(id) ON DELETE SET NULL,
    session_id       TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    source_kind      TEXT NOT NULL CHECK(source_kind IN ('gate_recovery','review_finding','three_strike','manual_reflect','tool_failure','human_unlock','visual_failure','handoff_error','flow_repair','post_apply_rollback')),
    source_dedup_key TEXT NOT NULL UNIQUE,
    dimension        TEXT NOT NULL CHECK(dimension IN ('INV','DOM')),
    target_kind      TEXT NOT NULL CHECK(target_kind IN ('gate','model_profile','rule','skill','fact')),
    target_path      TEXT NOT NULL,
    title            TEXT NOT NULL,
    cue              TEXT NOT NULL DEFAULT '',
    lesson           TEXT NOT NULL,
    evidence_json    TEXT NOT NULL DEFAULT '{}',
    confidence       TEXT NOT NULL DEFAULT 'medium' CHECK(confidence IN ('high','medium','low')),
    proposed_content TEXT NOT NULL,
    lint_status      TEXT NOT NULL DEFAULT 'pending' CHECK(lint_status IN ('pending','passed','failed')),
    lint_report      TEXT NOT NULL DEFAULT '',
    critic_verdict   TEXT NOT NULL DEFAULT 'pending' CHECK(critic_verdict IN ('pending','pass','fail','skipped')),
    critic_notes     TEXT NOT NULL DEFAULT '',
    status           TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','approved','rejected','applied')),
    applied_ref      TEXT,
    created_at       INTEGER NOT NULL,
    resolved_at      INTEGER
);
CREATE INDEX IF NOT EXISTS idx_knowledge_proposals_status ON knowledge_proposals(status, created_at DESC);
`

// schemaV4AppSettingsSQL defines the app_settings key-value table for persisted application settings.
const schemaV4AppSettingsSQL = `
CREATE TABLE IF NOT EXISTS app_settings (
    key        TEXT PRIMARY KEY,
    value_json TEXT NOT NULL,
    updated_at INTEGER NOT NULL
);
`

// schemaV5KnowledgeProposalsSourcesSQL atomically rebuilds knowledge_proposals to allow
// all 10 multi-signal learning source_kind values while preserving PRAGMA foreign_keys = 1.
const schemaV5KnowledgeProposalsSourcesSQL = `
DROP TABLE IF EXISTS knowledge_proposals_v5_new;
CREATE TABLE knowledge_proposals_v5_new (
    id               TEXT PRIMARY KEY,
    project_id       TEXT REFERENCES projects(id) ON DELETE SET NULL,
    session_id       TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    source_kind      TEXT NOT NULL CHECK(source_kind IN ('gate_recovery','review_finding','three_strike','manual_reflect','tool_failure','human_unlock','visual_failure','handoff_error','flow_repair','post_apply_rollback')),
    source_dedup_key TEXT NOT NULL UNIQUE,
    dimension        TEXT NOT NULL CHECK(dimension IN ('INV','DOM')),
    target_kind      TEXT NOT NULL CHECK(target_kind IN ('gate','model_profile','rule','skill','fact')),
    target_path      TEXT NOT NULL,
    title            TEXT NOT NULL,
    cue              TEXT NOT NULL DEFAULT '',
    lesson           TEXT NOT NULL,
    evidence_json    TEXT NOT NULL DEFAULT '{}',
    confidence       TEXT NOT NULL DEFAULT 'medium' CHECK(confidence IN ('high','medium','low')),
    proposed_content TEXT NOT NULL,
    lint_status      TEXT NOT NULL DEFAULT 'pending' CHECK(lint_status IN ('pending','passed','failed')),
    lint_report      TEXT NOT NULL DEFAULT '',
    critic_verdict   TEXT NOT NULL DEFAULT 'pending' CHECK(critic_verdict IN ('pending','pass','fail','skipped')),
    critic_notes     TEXT NOT NULL DEFAULT '',
    status           TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','approved','rejected','applied')),
    applied_ref      TEXT,
    created_at       INTEGER NOT NULL,
    resolved_at      INTEGER
);
INSERT INTO knowledge_proposals_v5_new (
    id, project_id, session_id, source_kind, source_dedup_key,
    dimension, target_kind, target_path, title, cue, lesson,
    evidence_json, confidence, proposed_content,
    lint_status, lint_report, critic_verdict, critic_notes,
    status, applied_ref, created_at, resolved_at
)
SELECT
    kp.id,
    CASE WHEN kp.project_id IS NOT NULL AND EXISTS (SELECT 1 FROM projects p WHERE p.id = kp.project_id) THEN kp.project_id ELSE NULL END,
    CASE WHEN kp.session_id IS NOT NULL AND EXISTS (SELECT 1 FROM sessions s WHERE s.id = kp.session_id) THEN kp.session_id ELSE NULL END,
    kp.source_kind, kp.source_dedup_key,
    kp.dimension, kp.target_kind, kp.target_path, kp.title, kp.cue, kp.lesson,
    kp.evidence_json, kp.confidence, kp.proposed_content,
    kp.lint_status, kp.lint_report, kp.critic_verdict, kp.critic_notes,
    kp.status, kp.applied_ref, kp.created_at, kp.resolved_at
FROM knowledge_proposals kp;
DROP TABLE knowledge_proposals;
ALTER TABLE knowledge_proposals_v5_new RENAME TO knowledge_proposals;
CREATE INDEX IF NOT EXISTS idx_knowledge_proposals_status ON knowledge_proposals(status, created_at DESC);
`

// schemaV6ProjectsDefaultLinksSQL adds default_linked_project_ids to projects for migration v6.
const schemaV6ProjectsDefaultLinksSQL = `ALTER TABLE projects ADD COLUMN default_linked_project_ids TEXT NOT NULL DEFAULT '[]';`

// schemaV7LearningLoopSQL creates the v7 learning-loop tables and indexes.
const schemaV7LearningLoopSQL = `
CREATE TABLE IF NOT EXISTS activity_epochs (
    scope      TEXT PRIMARY KEY,
    epoch      INTEGER NOT NULL DEFAULT 0 CHECK (epoch >= 0),
    updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS knowledge_items (
    id                   TEXT PRIMARY KEY,
    scope                TEXT NOT NULL,
    project_id           TEXT REFERENCES projects(id) ON DELETE CASCADE,
    item_kind            TEXT NOT NULL CHECK (item_kind IN ('always_on_fact','path_gated_fact','always_on_rule','path_gated_rule','skill','tool_macro')),
    origin               TEXT NOT NULL CHECK (origin IN ('manual','config','human_approved','auto_adjudicated','auto_macro')),
    source_proposal_id   TEXT REFERENCES knowledge_proposals(id) ON DELETE SET NULL,
    storage_ref          TEXT NOT NULL DEFAULT '',
    content_sha256       TEXT NOT NULL,
    title                TEXT NOT NULL DEFAULT '',
    content              TEXT NOT NULL,
    cue_or_paths_json    TEXT NOT NULL DEFAULT '[]',
    anchor_tokens_json   TEXT NOT NULL DEFAULT '[]',
    pinned               INTEGER NOT NULL DEFAULT 0 CHECK (pinned IN (0, 1)),
    status               TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','archived')),
    created_epoch        INTEGER NOT NULL DEFAULT 0,
    last_injected_epoch  INTEGER NOT NULL DEFAULT 0,
    last_hit_epoch       INTEGER NOT NULL DEFAULT 0,
    opportunity_count    INTEGER NOT NULL DEFAULT 0,
    last_hit_opportunity INTEGER NOT NULL DEFAULT 0,
    inject_count         INTEGER NOT NULL DEFAULT 0,
    hit_count            INTEGER NOT NULL DEFAULT 0,
    helpful_count        INTEGER NOT NULL DEFAULT 0,
    harmful_count        INTEGER NOT NULL DEFAULT 0,
    archive_reason       TEXT NOT NULL DEFAULT '',
    created_at           INTEGER NOT NULL,
    updated_at           INTEGER NOT NULL,
    archived_at          INTEGER
);
CREATE INDEX IF NOT EXISTS idx_knowledge_items_scope_status ON knowledge_items(scope, status, item_kind);

CREATE TABLE IF NOT EXISTS tool_macros (
    id                 TEXT PRIMARY KEY,
    scope              TEXT NOT NULL,
    project_id         TEXT REFERENCES projects(id) ON DELETE CASCADE,
    name               TEXT NOT NULL,
    description        TEXT NOT NULL,
    runner             TEXT NOT NULL CHECK (runner IN ('shell','exec')),
    read_only          INTEGER NOT NULL DEFAULT 1 CHECK (read_only IN (0, 1)),
    params_schema_json TEXT NOT NULL DEFAULT '[]',
    steps_json         TEXT NOT NULL,
    fingerprint_sha256 TEXT NOT NULL,
    status             TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','archived')),
    pinned             INTEGER NOT NULL DEFAULT 0 CHECK (pinned IN (0, 1)),
    created_epoch      INTEGER NOT NULL DEFAULT 0,
    last_used_epoch    INTEGER NOT NULL DEFAULT 0,
    run_count          INTEGER NOT NULL DEFAULT 0,
    success_count      INTEGER NOT NULL DEFAULT 0,
    fail_count         INTEGER NOT NULL DEFAULT 0,
    created_at         INTEGER NOT NULL,
    updated_at         INTEGER NOT NULL,
    UNIQUE(scope, name)
);
CREATE INDEX IF NOT EXISTS idx_tool_macros_scope_status ON tool_macros(scope, status);

CREATE TABLE IF NOT EXISTS tool_command_log (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id    TEXT NOT NULL,
    project_id    TEXT REFERENCES projects(id) ON DELETE CASCADE,
    turn_seq      INTEGER NOT NULL DEFAULT 0,
    runner        TEXT NOT NULL CHECK (runner IN ('shell','exec')),
    command_text  TEXT NOT NULL,
    structural_fp TEXT NOT NULL,
    is_error      INTEGER NOT NULL DEFAULT 0 CHECK (is_error IN (0, 1)),
    mined_at      INTEGER,
    created_at    INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_tool_command_log_proj_mined ON tool_command_log(project_id, mined_at, id);
`

// schemaV8SwarmAndQuotaSQL creates the v8 hourly quota usage and swarm tables and indexes.
const schemaV8SwarmAndQuotaSQL = `
CREATE TABLE IF NOT EXISTS quota_usage_hourly (
    bucket                TEXT NOT NULL,
    hour_unix             INTEGER NOT NULL,
    requests              INTEGER NOT NULL DEFAULT 0,
    uncached_input_tokens INTEGER NOT NULL DEFAULT 0,
    cached_input_tokens   INTEGER NOT NULL DEFAULT 0,
    output_tokens         INTEGER NOT NULL DEFAULT 0,
    reasoning_tokens      INTEGER NOT NULL DEFAULT 0,
    estimated_usd         REAL NOT NULL DEFAULT 0.0,
    updated_at            INTEGER NOT NULL,
    PRIMARY KEY (bucket, hour_unix)
);
CREATE INDEX IF NOT EXISTS idx_quota_usage_hourly_hour ON quota_usage_hourly(hour_unix);

CREATE TABLE IF NOT EXISTS swarm_runs (
    id                 TEXT PRIMARY KEY,
    origin_session_id  TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    primary_project_id TEXT REFERENCES projects(id) ON DELETE SET NULL,
    kind               TEXT NOT NULL CHECK (kind IN ('explore','plan','review','custom')),
    preset             TEXT NOT NULL DEFAULT '',
    isolation_mode     TEXT NOT NULL DEFAULT 'blind' CHECK (isolation_mode IN ('blind','shared_board')),
    title              TEXT NOT NULL,
    goal               TEXT NOT NULL,
    worktree_path      TEXT NOT NULL DEFAULT '',
    base_head_sha      TEXT NOT NULL DEFAULT '',
    diff_ref           TEXT NOT NULL DEFAULT '',
    status             TEXT NOT NULL CHECK (status IN ('queued','running','adjudicating','synthesizing','done','partial_done','failed','canceled')),
    quorum             INTEGER NOT NULL DEFAULT 1,
    max_cost_usd       REAL NOT NULL DEFAULT 0.0,
    est_cost_usd       REAL NOT NULL DEFAULT 0.0,
    anchor_adjudicated INTEGER NOT NULL DEFAULT 0 CHECK (anchor_adjudicated IN (0, 1)),
    digest_json        TEXT NOT NULL DEFAULT '{}',
    error_summary      TEXT NOT NULL DEFAULT '',
    created_at         INTEGER NOT NULL,
    started_at         INTEGER,
    finished_at        INTEGER
);
CREATE INDEX IF NOT EXISTS idx_swarm_runs_origin_status ON swarm_runs(origin_session_id, status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_swarm_runs_status_created ON swarm_runs(status, created_at DESC);

CREATE TABLE IF NOT EXISTS swarm_members (
    run_id                   TEXT NOT NULL REFERENCES swarm_runs(id) ON DELETE CASCADE,
    member_id                TEXT NOT NULL,
    title                    TEXT NOT NULL,
    role_kind                TEXT NOT NULL CHECK (role_kind IN ('lens','anchor')),
    engine_id                TEXT NOT NULL,
    model_id                 TEXT NOT NULL,
    effort                   TEXT NOT NULL DEFAULT '',
    behavior_profile_id      TEXT NOT NULL DEFAULT '',
    prompt_focus             TEXT NOT NULL DEFAULT '',
    status                   TEXT NOT NULL CHECK (status IN ('queued','running','adjudicating','done','failed','canceled','timed_out')),
    phase                    TEXT NOT NULL DEFAULT 'phase1',
    tool_calls               INTEGER NOT NULL DEFAULT 0,
    input_tokens             INTEGER NOT NULL DEFAULT 0,
    cached_input_tokens      INTEGER NOT NULL DEFAULT 0,
    output_tokens            INTEGER NOT NULL DEFAULT 0,
    est_cost_usd             REAL NOT NULL DEFAULT 0.0,
    summary_text             TEXT NOT NULL DEFAULT '',
    error_summary            TEXT NOT NULL DEFAULT '',
    spilled_blob_hashes_json TEXT NOT NULL DEFAULT '[]',
    started_at               INTEGER,
    finished_at              INTEGER,
    PRIMARY KEY (run_id, member_id)
);
CREATE INDEX IF NOT EXISTS idx_swarm_members_run_status ON swarm_members(run_id, status);

CREATE TABLE IF NOT EXISTS swarm_entries (
    seq                 INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id              TEXT NOT NULL REFERENCES swarm_runs(id) ON DELETE CASCADE,
    member_id           TEXT NOT NULL,
    entry_kind          TEXT NOT NULL CHECK (entry_kind IN ('finding','note','question','answer','claim','adjudication')),
    severity            TEXT NOT NULL DEFAULT '' CHECK (severity IN ('','P0','P1','P2','info')),
    category            TEXT NOT NULL DEFAULT '',
    file_path           TEXT NOT NULL DEFAULT '',
    line_start          INTEGER NOT NULL DEFAULT 0,
    line_end            INTEGER NOT NULL DEFAULT 0,
    symbol              TEXT NOT NULL DEFAULT '',
    title               TEXT NOT NULL DEFAULT '',
    detail              TEXT NOT NULL DEFAULT '',
    evidence_snippet    TEXT NOT NULL DEFAULT '',
    suggested_fix       TEXT NOT NULL DEFAULT '',
    confidence          TEXT NOT NULL DEFAULT 'medium' CHECK (confidence IN ('high','medium','low')),
    verification_status TEXT NOT NULL DEFAULT 'unverified' CHECK (verification_status IN ('unverified','verified','snippet_mismatch','file_missing','refuted','confirmed')),
    payload_blob_sha256 TEXT REFERENCES attachments(sha256),
    created_at          INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_swarm_entries_run_seq ON swarm_entries(run_id, seq);
`

// schemaV9FlowNodesCompositePKSQL creates the v9 staging tables used to rebuild flow_nodes
// with PRIMARY KEY (run_id, id) so that distinct flow runs may reuse identical node IDs.
// Every v8 flow_nodes column is preserved verbatim, and flow_edges_v9_new carries composite
// foreign keys against flow_nodes_v9_new(run_id, id).
const schemaV9FlowNodesCompositePKSQL = `
CREATE TABLE flow_nodes_v9_new (
    id                        TEXT NOT NULL,
    run_id                    TEXT NOT NULL REFERENCES flow_runs(id) ON DELETE CASCADE,
    wave_index                INTEGER NOT NULL DEFAULT 1,
    node_kind                 TEXT NOT NULL DEFAULT 'agent',
    project_id                TEXT REFERENCES projects(id) ON DELETE SET NULL,
    repo_path                 TEXT,
    worktree_path             TEXT,
    lock_class                TEXT NOT NULL DEFAULT 'light',
    resource_lock             TEXT,
    title                     TEXT NOT NULL,
    prompt_spec               TEXT NOT NULL DEFAULT '',
    worker_session_id         TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    status                    TEXT NOT NULL,
    resolution_state          TEXT NOT NULL DEFAULT 'unresolved',
    consecutive_gate_failures INTEGER NOT NULL DEFAULT 0,
    review_verdict_json       TEXT,
    visual_manifest_sha256    TEXT REFERENCES attachments(sha256),
    completed_order           INTEGER,
    error_summary             TEXT,
    updated_at                INTEGER NOT NULL,
    engine_id                 TEXT NOT NULL DEFAULT '',
    model_id                  TEXT NOT NULL DEFAULT '',
    effort                    TEXT NOT NULL DEFAULT '',
    fallback_engine_id        TEXT NOT NULL DEFAULT '',
    fallback_model_id         TEXT NOT NULL DEFAULT '',
    fallback_effort           TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (run_id, id)
);

CREATE TABLE flow_edges_v9_new (
    run_id              TEXT NOT NULL REFERENCES flow_runs(id) ON DELETE CASCADE,
    from_node_id        TEXT NOT NULL,
    to_node_id          TEXT NOT NULL,
    PRIMARY KEY (run_id, from_node_id, to_node_id),
    FOREIGN KEY (run_id, from_node_id) REFERENCES flow_nodes_v9_new(run_id, id) ON DELETE CASCADE,
    FOREIGN KEY (run_id, to_node_id) REFERENCES flow_nodes_v9_new(run_id, id) ON DELETE CASCADE
);
`

// schemaV9FlowNodesCopySQL copies every v8 flow_nodes row into the v9 staging table. Legacy rows
// whose run_id no longer resolves are dropped, and dangling nullable foreign keys (project_id,
// worker_session_id, visual_manifest_sha256) are sanitized to NULL so the rebuild cannot fail on
// pre-existing orphans, mirroring schemaV5KnowledgeProposalsSourcesSQL.
const schemaV9FlowNodesCopySQL = `
INSERT INTO flow_nodes_v9_new (
    id, run_id, wave_index, node_kind, project_id, repo_path, worktree_path, lock_class,
    resource_lock, title, prompt_spec, worker_session_id, status, resolution_state,
    consecutive_gate_failures, review_verdict_json, visual_manifest_sha256, completed_order,
    error_summary, updated_at, engine_id, model_id, effort, fallback_engine_id,
    fallback_model_id, fallback_effort
)
SELECT
    fn.id, fn.run_id, fn.wave_index, fn.node_kind,
    CASE WHEN fn.project_id IS NOT NULL AND EXISTS (SELECT 1 FROM projects p WHERE p.id = fn.project_id) THEN fn.project_id ELSE NULL END,
    fn.repo_path, fn.worktree_path, fn.lock_class,
    fn.resource_lock, fn.title, fn.prompt_spec,
    CASE WHEN fn.worker_session_id IS NOT NULL AND EXISTS (SELECT 1 FROM sessions s WHERE s.id = fn.worker_session_id) THEN fn.worker_session_id ELSE NULL END,
    fn.status, fn.resolution_state,
    fn.consecutive_gate_failures, fn.review_verdict_json,
    CASE WHEN fn.visual_manifest_sha256 IS NOT NULL AND EXISTS (SELECT 1 FROM attachments a WHERE a.sha256 = fn.visual_manifest_sha256) THEN fn.visual_manifest_sha256 ELSE NULL END,
    fn.completed_order,
    fn.error_summary, fn.updated_at, fn.engine_id, fn.model_id, fn.effort, fn.fallback_engine_id,
    fn.fallback_model_id, fn.fallback_effort
FROM flow_nodes fn
WHERE EXISTS (SELECT 1 FROM flow_runs r WHERE r.id = fn.run_id);
`

// schemaV9FlowEdgesCopySQL copies flow_edges rows whose both endpoints resolve to a node
// inside the same run, which is what the new composite foreign keys require.
const schemaV9FlowEdgesCopySQL = `
INSERT INTO flow_edges_v9_new (run_id, from_node_id, to_node_id)
SELECT e.run_id, e.from_node_id, e.to_node_id
FROM flow_edges e
WHERE EXISTS (
        SELECT 1 FROM flow_nodes_v9_new n
        WHERE n.run_id = e.run_id AND n.id = e.from_node_id
    )
    AND EXISTS (
        SELECT 1 FROM flow_nodes_v9_new n
        WHERE n.run_id = e.run_id AND n.id = e.to_node_id
    );
`

// schemaV9FlowNodeMetaStagingSQL creates the v9 staging table for flow_node_meta. It is only
// executed when a legacy flow_node_meta table already exists, because flow_node_meta is created
// lazily by flow.NewFlowEngine and must stay absent on FlowEngine-less databases.
const schemaV9FlowNodeMetaStagingSQL = `
CREATE TABLE flow_node_meta_v9_new (
    run_id         TEXT NOT NULL REFERENCES flow_runs(id) ON DELETE CASCADE,
    node_id        TEXT NOT NULL,
    backend        TEXT NOT NULL DEFAULT '',
    argv_json      TEXT NOT NULL DEFAULT '',
    env_json       TEXT NOT NULL DEFAULT '',
    started_at     INTEGER NOT NULL DEFAULT 0,
    finished_at    INTEGER NOT NULL DEFAULT 0,
    exit_code      INTEGER,
    output_excerpt TEXT NOT NULL DEFAULT '',
    git_branch     TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (run_id, node_id),
    FOREIGN KEY (run_id, node_id) REFERENCES flow_nodes_v9_new(run_id, id) ON DELETE CASCADE
);
`

// schemaV10PasskeysAndDraftsSQL creates the v10 WebAuthn passkey credentials and
// cross-browser shared prompt draft / unsent reply tables.
const schemaV10PasskeysAndDraftsSQL = `
CREATE TABLE IF NOT EXISTS webauthn_credentials (
    id              TEXT PRIMARY KEY,
    name            TEXT NOT NULL,
    public_key_cose BLOB NOT NULL,
    alg             INTEGER NOT NULL,
    aaguid          TEXT NOT NULL DEFAULT '',
    transports_json TEXT NOT NULL DEFAULT '[]',
    sign_count      INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    last_used_at    INTEGER
);

CREATE TABLE IF NOT EXISTS prompt_drafts (
    id                 TEXT PRIMARY KEY,
    primary_project_id TEXT,
    payload_json       TEXT NOT NULL,
    created_at         INTEGER NOT NULL,
    updated_at         INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_prompt_drafts_created ON prompt_drafts(created_at DESC, id ASC);

CREATE TABLE IF NOT EXISTS session_draft_inputs (
    session_id       TEXT PRIMARY KEY,
    text             TEXT NOT NULL DEFAULT '',
    attachments_json TEXT NOT NULL DEFAULT '[]',
    updated_at       INTEGER NOT NULL
);
`

// schemaV11SessionCreateIdempotencySQL creates the v11 session-creation idempotency ledger.
// It maps client-supplied idempotency keys (including synthetic "session:<id>" and "draft:<id>"
// keys) onto the session that was created for them, so retries resolve to the same session and
// already-consumed prompt drafts cannot be resurrected. Rows die with their session via cascade.
const schemaV11SessionCreateIdempotencySQL = `
CREATE TABLE IF NOT EXISTS session_create_idempotency (
    idempotency_key TEXT PRIMARY KEY,
    session_id      TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    draft_id        TEXT NOT NULL DEFAULT '',
    request_hash    TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_session_create_idempotency_session ON session_create_idempotency(session_id);
CREATE INDEX IF NOT EXISTS idx_session_create_idempotency_hash_created ON session_create_idempotency(request_hash, created_at DESC);
`

// schemaV12TablesSQL creates the three v12 tables: the normalized CAS blob reference ledger
// (blob_refs), the relational project-ownership index for sessions (session_project_tokens),
// and the indexed auxiliary lookup for 1-2 rune search terms (event_short_tokens).
const schemaV12TablesSQL = `
CREATE TABLE IF NOT EXISTS blob_refs (
    sha256     TEXT NOT NULL REFERENCES attachments(sha256) ON DELETE CASCADE,
    owner_kind TEXT NOT NULL,
    owner_id   TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (owner_kind, owner_id, sha256)
);
CREATE INDEX IF NOT EXISTS idx_blob_refs_sha256 ON blob_refs(sha256);

CREATE TABLE IF NOT EXISTS session_project_tokens (
    session_id   TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    project_mono TEXT NOT NULL,
    PRIMARY KEY (project_mono, session_id)
);
CREATE INDEX IF NOT EXISTS idx_session_project_tokens_session ON session_project_tokens(session_id);

CREATE TABLE IF NOT EXISTS event_short_tokens (
    token     TEXT NOT NULL,
    event_seq INTEGER NOT NULL REFERENCES events(seq) ON DELETE CASCADE,
    PRIMARY KEY (token, event_seq)
);
CREATE INDEX IF NOT EXISTS idx_event_short_tokens_event_seq ON event_short_tokens(event_seq);
`

// schemaV12SessionProjectTokenTriggersSQL keeps session_project_tokens in lockstep with
// sessions.primary_project_id, sessions.linked_project_ids, projects.monogram, and project
// deletion for every insert, update, and delete, so raw-SQL session or project writers and
// ON DELETE SET NULL foreign key actions can never leave stale project ownership behind.
const schemaV12SessionProjectTokenTriggersSQL = `
CREATE TRIGGER IF NOT EXISTS sessions_project_tokens_ai AFTER INSERT ON sessions
BEGIN
    INSERT OR IGNORE INTO session_project_tokens(session_id, project_mono)
    SELECT NEW.id, COALESCE((SELECT p.monogram FROM projects p WHERE p.id = NEW.primary_project_id), 'GENERAL');
    INSERT OR IGNORE INTO session_project_tokens(session_id, project_mono)
    SELECT NEW.id, p.monogram
    FROM json_each(CASE WHEN NEW.linked_project_ids IS NOT NULL
                             AND json_valid(NEW.linked_project_ids)
                             AND json_type(NEW.linked_project_ids) = 'array'
                        THEN NEW.linked_project_ids ELSE '[]' END) j
    JOIN projects p ON p.id = j.value;
END;

CREATE TRIGGER IF NOT EXISTS sessions_project_tokens_au AFTER UPDATE OF primary_project_id, linked_project_ids ON sessions
WHEN NEW.primary_project_id IS NOT OLD.primary_project_id
  OR NEW.linked_project_ids IS NOT OLD.linked_project_ids
BEGIN
    DELETE FROM session_project_tokens WHERE session_id = NEW.id;
    INSERT OR IGNORE INTO session_project_tokens(session_id, project_mono)
    SELECT NEW.id, COALESCE((SELECT p.monogram FROM projects p WHERE p.id = NEW.primary_project_id), 'GENERAL');
    INSERT OR IGNORE INTO session_project_tokens(session_id, project_mono)
    SELECT NEW.id, p.monogram
    FROM json_each(CASE WHEN NEW.linked_project_ids IS NOT NULL
                             AND json_valid(NEW.linked_project_ids)
                             AND json_type(NEW.linked_project_ids) = 'array'
                        THEN NEW.linked_project_ids ELSE '[]' END) j
    JOIN projects p ON p.id = j.value;
END;

CREATE TRIGGER IF NOT EXISTS projects_project_tokens_au AFTER UPDATE OF monogram ON projects
WHEN NEW.monogram IS NOT OLD.monogram
BEGIN
    DELETE FROM session_project_tokens WHERE project_mono = OLD.monogram;
    -- A project renamed away from the reserved GENERAL monogram would otherwise strip the
    -- GENERAL tokens of unassigned sessions, so re-seed them exactly like
    -- projects_project_tokens_ad does before writing the renamed project's own tokens.
    INSERT OR IGNORE INTO session_project_tokens(session_id, project_mono)
    SELECT id, 'GENERAL' FROM sessions WHERE primary_project_id IS NULL;
    INSERT OR IGNORE INTO session_project_tokens(session_id, project_mono)
    SELECT s.id, NEW.monogram
    FROM sessions s
    WHERE s.primary_project_id = NEW.id
       OR EXISTS (
           SELECT 1
           FROM json_each(CASE WHEN s.linked_project_ids IS NOT NULL
                                    AND json_valid(s.linked_project_ids)
                                    AND json_type(s.linked_project_ids) = 'array'
                               THEN s.linked_project_ids ELSE '[]' END) j
           WHERE j.value = NEW.id
       );
END;

CREATE TRIGGER IF NOT EXISTS projects_project_tokens_ad AFTER DELETE ON projects
BEGIN
    DELETE FROM session_project_tokens WHERE project_mono = OLD.monogram;
    INSERT OR IGNORE INTO session_project_tokens(session_id, project_mono)
    SELECT id, 'GENERAL' FROM sessions WHERE primary_project_id IS NULL;
END;
`

// schemaV12BlobRefsDeleteTriggersSQL keeps blob_refs free of stale rows for every blob-bearing
// table, covering explicit row deletes as well as ON DELETE CASCADE session/run/event removals.
const schemaV12BlobRefsDeleteTriggersSQL = `
CREATE TRIGGER IF NOT EXISTS events_blob_refs_ad AFTER DELETE ON events
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'event' AND owner_id = CAST(OLD.seq AS TEXT);
END;

CREATE TRIGGER IF NOT EXISTS checkpoints_blob_refs_ad AFTER DELETE ON checkpoints
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'checkpoint' AND owner_id = OLD.session_id || '#' || OLD.turn_seq;
END;

CREATE TRIGGER IF NOT EXISTS flow_nodes_blob_refs_ad AFTER DELETE ON flow_nodes
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'flow_node' AND owner_id = OLD.run_id || '#' || OLD.id;
END;

CREATE TRIGGER IF NOT EXISTS prompt_queue_blob_refs_ad AFTER DELETE ON prompt_queue
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'prompt_queue' AND owner_id = OLD.id;
END;

CREATE TRIGGER IF NOT EXISTS swarm_entries_blob_refs_ad AFTER DELETE ON swarm_entries
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'swarm_entry' AND owner_id = CAST(OLD.seq AS TEXT);
END;

CREATE TRIGGER IF NOT EXISTS swarm_members_blob_refs_ad AFTER DELETE ON swarm_members
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'swarm_member' AND owner_id = OLD.run_id || '#' || OLD.member_id;
END;

CREATE TRIGGER IF NOT EXISTS prompt_drafts_blob_refs_ad AFTER DELETE ON prompt_drafts
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'prompt_draft' AND owner_id = OLD.id;
END;

CREATE TRIGGER IF NOT EXISTS handoff_cards_blob_refs_ad AFTER DELETE ON handoff_cards
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'handoff_card' AND owner_id = OLD.id;
END;

CREATE TRIGGER IF NOT EXISTS knowledge_proposals_blob_refs_ad AFTER DELETE ON knowledge_proposals
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'knowledge_proposal' AND owner_id = OLD.id;
END;
`

// schemaV12BlobRefsScalarTriggersSQL maintains blob_refs for tables whose blob references live
// in scalar columns plus optional JSON payloads. Every inserted digest is prefix-normalized and
// guarded by an attachments existence check so PRAGMA foreign_keys = ON never fails on dangling
// references written by legacy fixtures or partially applied writes.
const schemaV12BlobRefsScalarTriggersSQL = `
CREATE TRIGGER IF NOT EXISTS events_blob_refs_ai AFTER INSERT ON events
BEGIN
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT h, 'event', CAST(NEW.seq AS TEXT), NEW.created_at
    FROM (
        SELECT lower(CASE WHEN NEW.payload_blob_sha256 LIKE 'cas:sha256:%' THEN substr(NEW.payload_blob_sha256, 12)
                          WHEN NEW.payload_blob_sha256 LIKE 'sha256:%' THEN substr(NEW.payload_blob_sha256, 8)
                          ELSE NEW.payload_blob_sha256 END) AS h
        WHERE NEW.payload_blob_sha256 IS NOT NULL
        UNION
        SELECT lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                          WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                          ELSE j.value END) AS h
        FROM json_tree(CASE WHEN NEW.payload_json IS NOT NULL AND json_valid(NEW.payload_json)
                            THEN NEW.payload_json ELSE '{}' END) j
        WHERE j.type = 'text'
    )
    WHERE h IS NOT NULL AND EXISTS (SELECT 1 FROM attachments a WHERE a.sha256 = h);
END;

CREATE TRIGGER IF NOT EXISTS events_blob_refs_au AFTER UPDATE OF payload_blob_sha256, payload_json ON events
WHEN NEW.payload_blob_sha256 IS NOT OLD.payload_blob_sha256 OR NEW.payload_json IS NOT OLD.payload_json
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'event' AND owner_id = CAST(NEW.seq AS TEXT);
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT h, 'event', CAST(NEW.seq AS TEXT), NEW.created_at
    FROM (
        SELECT lower(CASE WHEN NEW.payload_blob_sha256 LIKE 'cas:sha256:%' THEN substr(NEW.payload_blob_sha256, 12)
                          WHEN NEW.payload_blob_sha256 LIKE 'sha256:%' THEN substr(NEW.payload_blob_sha256, 8)
                          ELSE NEW.payload_blob_sha256 END) AS h
        WHERE NEW.payload_blob_sha256 IS NOT NULL
        UNION
        SELECT lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                          WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                          ELSE j.value END) AS h
        FROM json_tree(CASE WHEN NEW.payload_json IS NOT NULL AND json_valid(NEW.payload_json)
                            THEN NEW.payload_json ELSE '{}' END) j
        WHERE j.type = 'text'
    )
    WHERE h IS NOT NULL AND EXISTS (SELECT 1 FROM attachments a WHERE a.sha256 = h);
END;

CREATE TRIGGER IF NOT EXISTS checkpoints_blob_refs_ai AFTER INSERT ON checkpoints
BEGIN
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT h, 'checkpoint', NEW.session_id || '#' || NEW.turn_seq, NEW.created_at
    FROM (
        SELECT lower(CASE WHEN NEW.visual_manifest_sha256 LIKE 'cas:sha256:%' THEN substr(NEW.visual_manifest_sha256, 12)
                          WHEN NEW.visual_manifest_sha256 LIKE 'sha256:%' THEN substr(NEW.visual_manifest_sha256, 8)
                          ELSE NEW.visual_manifest_sha256 END) AS h
        WHERE NEW.visual_manifest_sha256 IS NOT NULL
        UNION
        SELECT lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                          WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                          ELSE j.value END) AS h
        FROM json_tree(CASE WHEN NEW.evidence_blob_hashes_json IS NOT NULL AND json_valid(NEW.evidence_blob_hashes_json)
                            THEN NEW.evidence_blob_hashes_json ELSE '[]' END) j
        WHERE j.type = 'text'
    )
    WHERE h IS NOT NULL AND EXISTS (SELECT 1 FROM attachments a WHERE a.sha256 = h);
END;

CREATE TRIGGER IF NOT EXISTS checkpoints_blob_refs_au AFTER UPDATE OF visual_manifest_sha256, evidence_blob_hashes_json ON checkpoints
WHEN NEW.visual_manifest_sha256 IS NOT OLD.visual_manifest_sha256
  OR NEW.evidence_blob_hashes_json IS NOT OLD.evidence_blob_hashes_json
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'checkpoint' AND owner_id = NEW.session_id || '#' || NEW.turn_seq;
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT h, 'checkpoint', NEW.session_id || '#' || NEW.turn_seq, NEW.created_at
    FROM (
        SELECT lower(CASE WHEN NEW.visual_manifest_sha256 LIKE 'cas:sha256:%' THEN substr(NEW.visual_manifest_sha256, 12)
                          WHEN NEW.visual_manifest_sha256 LIKE 'sha256:%' THEN substr(NEW.visual_manifest_sha256, 8)
                          ELSE NEW.visual_manifest_sha256 END) AS h
        WHERE NEW.visual_manifest_sha256 IS NOT NULL
        UNION
        SELECT lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                          WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                          ELSE j.value END) AS h
        FROM json_tree(CASE WHEN NEW.evidence_blob_hashes_json IS NOT NULL AND json_valid(NEW.evidence_blob_hashes_json)
                            THEN NEW.evidence_blob_hashes_json ELSE '[]' END) j
        WHERE j.type = 'text'
    )
    WHERE h IS NOT NULL AND EXISTS (SELECT 1 FROM attachments a WHERE a.sha256 = h);
END;

CREATE TRIGGER IF NOT EXISTS flow_nodes_blob_refs_ai AFTER INSERT ON flow_nodes
BEGIN
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT lower(CASE WHEN NEW.visual_manifest_sha256 LIKE 'cas:sha256:%' THEN substr(NEW.visual_manifest_sha256, 12)
                      WHEN NEW.visual_manifest_sha256 LIKE 'sha256:%' THEN substr(NEW.visual_manifest_sha256, 8)
                      ELSE NEW.visual_manifest_sha256 END),
           'flow_node', NEW.run_id || '#' || NEW.id, NEW.updated_at
    WHERE NEW.visual_manifest_sha256 IS NOT NULL
      AND EXISTS (
          SELECT 1 FROM attachments a
          WHERE a.sha256 = lower(CASE WHEN NEW.visual_manifest_sha256 LIKE 'cas:sha256:%' THEN substr(NEW.visual_manifest_sha256, 12)
                                      WHEN NEW.visual_manifest_sha256 LIKE 'sha256:%' THEN substr(NEW.visual_manifest_sha256, 8)
                                      ELSE NEW.visual_manifest_sha256 END)
      );
END;

CREATE TRIGGER IF NOT EXISTS flow_nodes_blob_refs_au AFTER UPDATE OF visual_manifest_sha256 ON flow_nodes
WHEN NEW.visual_manifest_sha256 IS NOT OLD.visual_manifest_sha256
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'flow_node' AND owner_id = NEW.run_id || '#' || NEW.id;
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT lower(CASE WHEN NEW.visual_manifest_sha256 LIKE 'cas:sha256:%' THEN substr(NEW.visual_manifest_sha256, 12)
                      WHEN NEW.visual_manifest_sha256 LIKE 'sha256:%' THEN substr(NEW.visual_manifest_sha256, 8)
                      ELSE NEW.visual_manifest_sha256 END),
           'flow_node', NEW.run_id || '#' || NEW.id, NEW.updated_at
    WHERE NEW.visual_manifest_sha256 IS NOT NULL
      AND EXISTS (
          SELECT 1 FROM attachments a
          WHERE a.sha256 = lower(CASE WHEN NEW.visual_manifest_sha256 LIKE 'cas:sha256:%' THEN substr(NEW.visual_manifest_sha256, 12)
                                      WHEN NEW.visual_manifest_sha256 LIKE 'sha256:%' THEN substr(NEW.visual_manifest_sha256, 8)
                                      ELSE NEW.visual_manifest_sha256 END)
      );
END;

CREATE TRIGGER IF NOT EXISTS swarm_entries_blob_refs_ai AFTER INSERT ON swarm_entries
BEGIN
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT lower(CASE WHEN NEW.payload_blob_sha256 LIKE 'cas:sha256:%' THEN substr(NEW.payload_blob_sha256, 12)
                      WHEN NEW.payload_blob_sha256 LIKE 'sha256:%' THEN substr(NEW.payload_blob_sha256, 8)
                      ELSE NEW.payload_blob_sha256 END),
           'swarm_entry', CAST(NEW.seq AS TEXT), NEW.created_at
    WHERE NEW.payload_blob_sha256 IS NOT NULL
      AND EXISTS (
          SELECT 1 FROM attachments a
          WHERE a.sha256 = lower(CASE WHEN NEW.payload_blob_sha256 LIKE 'cas:sha256:%' THEN substr(NEW.payload_blob_sha256, 12)
                                      WHEN NEW.payload_blob_sha256 LIKE 'sha256:%' THEN substr(NEW.payload_blob_sha256, 8)
                                      ELSE NEW.payload_blob_sha256 END)
      );
END;

CREATE TRIGGER IF NOT EXISTS swarm_entries_blob_refs_au AFTER UPDATE OF payload_blob_sha256 ON swarm_entries
WHEN NEW.payload_blob_sha256 IS NOT OLD.payload_blob_sha256
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'swarm_entry' AND owner_id = CAST(NEW.seq AS TEXT);
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT lower(CASE WHEN NEW.payload_blob_sha256 LIKE 'cas:sha256:%' THEN substr(NEW.payload_blob_sha256, 12)
                      WHEN NEW.payload_blob_sha256 LIKE 'sha256:%' THEN substr(NEW.payload_blob_sha256, 8)
                      ELSE NEW.payload_blob_sha256 END),
           'swarm_entry', CAST(NEW.seq AS TEXT), NEW.created_at
    WHERE NEW.payload_blob_sha256 IS NOT NULL
      AND EXISTS (
          SELECT 1 FROM attachments a
          WHERE a.sha256 = lower(CASE WHEN NEW.payload_blob_sha256 LIKE 'cas:sha256:%' THEN substr(NEW.payload_blob_sha256, 12)
                                      WHEN NEW.payload_blob_sha256 LIKE 'sha256:%' THEN substr(NEW.payload_blob_sha256, 8)
                                      ELSE NEW.payload_blob_sha256 END)
      );
END;
`

// schemaV12BlobRefsJSONTriggersSQL maintains blob_refs for tables whose blob references live
// inside JSON documents. json_tree walks every nested text value, so array payloads
// (attachment_hashes, spilled_blob_hashes_json) and object payloads (prompt_drafts,
// handoff_cards) share one extraction shape; the attachments existence check keeps the ledger
// foreign-key safe.
const schemaV12BlobRefsJSONTriggersSQL = `
CREATE TRIGGER IF NOT EXISTS prompt_queue_blob_refs_ai AFTER INSERT ON prompt_queue
BEGIN
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                      ELSE j.value END),
           'prompt_queue', NEW.id, NEW.created_at
    FROM json_tree(CASE WHEN NEW.attachment_hashes IS NOT NULL AND json_valid(NEW.attachment_hashes)
                        THEN NEW.attachment_hashes ELSE '[]' END) j
    WHERE j.type = 'text'
      AND EXISTS (
          SELECT 1 FROM attachments a
          WHERE a.sha256 = lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                                      ELSE j.value END)
      );
END;

CREATE TRIGGER IF NOT EXISTS prompt_queue_blob_refs_au AFTER UPDATE OF attachment_hashes ON prompt_queue
WHEN NEW.attachment_hashes IS NOT OLD.attachment_hashes
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'prompt_queue' AND owner_id = NEW.id;
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                      ELSE j.value END),
           'prompt_queue', NEW.id, NEW.created_at
    FROM json_tree(CASE WHEN NEW.attachment_hashes IS NOT NULL AND json_valid(NEW.attachment_hashes)
                        THEN NEW.attachment_hashes ELSE '[]' END) j
    WHERE j.type = 'text'
      AND EXISTS (
          SELECT 1 FROM attachments a
          WHERE a.sha256 = lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                                      ELSE j.value END)
      );
END;

CREATE TRIGGER IF NOT EXISTS swarm_members_blob_refs_ai AFTER INSERT ON swarm_members
BEGIN
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                      ELSE j.value END),
           'swarm_member', NEW.run_id || '#' || NEW.member_id, COALESCE(NEW.started_at, 0)
    FROM json_tree(CASE WHEN NEW.spilled_blob_hashes_json IS NOT NULL AND json_valid(NEW.spilled_blob_hashes_json)
                        THEN NEW.spilled_blob_hashes_json ELSE '[]' END) j
    WHERE j.type = 'text'
      AND EXISTS (
          SELECT 1 FROM attachments a
          WHERE a.sha256 = lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                                      ELSE j.value END)
      );
END;

CREATE TRIGGER IF NOT EXISTS swarm_members_blob_refs_au AFTER UPDATE OF spilled_blob_hashes_json ON swarm_members
WHEN NEW.spilled_blob_hashes_json IS NOT OLD.spilled_blob_hashes_json
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'swarm_member' AND owner_id = NEW.run_id || '#' || NEW.member_id;
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                      ELSE j.value END),
           'swarm_member', NEW.run_id || '#' || NEW.member_id, COALESCE(NEW.started_at, 0)
    FROM json_tree(CASE WHEN NEW.spilled_blob_hashes_json IS NOT NULL AND json_valid(NEW.spilled_blob_hashes_json)
                        THEN NEW.spilled_blob_hashes_json ELSE '[]' END) j
    WHERE j.type = 'text'
      AND EXISTS (
          SELECT 1 FROM attachments a
          WHERE a.sha256 = lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                                      ELSE j.value END)
      );
END;

CREATE TRIGGER IF NOT EXISTS prompt_drafts_blob_refs_ai AFTER INSERT ON prompt_drafts
BEGIN
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                      ELSE j.value END),
           'prompt_draft', NEW.id, NEW.created_at
    FROM json_tree(CASE WHEN NEW.payload_json IS NOT NULL AND json_valid(NEW.payload_json)
                        THEN NEW.payload_json ELSE '{}' END) j
    WHERE j.type = 'text'
      AND EXISTS (
          SELECT 1 FROM attachments a
          WHERE a.sha256 = lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                                      ELSE j.value END)
      );
END;

CREATE TRIGGER IF NOT EXISTS prompt_drafts_blob_refs_au AFTER UPDATE OF payload_json ON prompt_drafts
WHEN NEW.payload_json IS NOT OLD.payload_json
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'prompt_draft' AND owner_id = NEW.id;
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                      ELSE j.value END),
           'prompt_draft', NEW.id, NEW.created_at
    FROM json_tree(CASE WHEN NEW.payload_json IS NOT NULL AND json_valid(NEW.payload_json)
                        THEN NEW.payload_json ELSE '{}' END) j
    WHERE j.type = 'text'
      AND EXISTS (
          SELECT 1 FROM attachments a
          WHERE a.sha256 = lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                                      ELSE j.value END)
      );
END;

CREATE TRIGGER IF NOT EXISTS handoff_cards_blob_refs_ai AFTER INSERT ON handoff_cards
BEGIN
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                      ELSE j.value END),
           'handoff_card', NEW.id, NEW.created_at
    FROM json_tree(CASE WHEN NEW.card_json IS NOT NULL AND json_valid(NEW.card_json)
                        THEN NEW.card_json ELSE '{}' END) j
    WHERE j.type = 'text'
      AND EXISTS (
          SELECT 1 FROM attachments a
          WHERE a.sha256 = lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                                      ELSE j.value END)
      );
END;

CREATE TRIGGER IF NOT EXISTS handoff_cards_blob_refs_au AFTER UPDATE OF card_json ON handoff_cards
WHEN NEW.card_json IS NOT OLD.card_json
BEGIN
    DELETE FROM blob_refs WHERE owner_kind = 'handoff_card' AND owner_id = NEW.id;
    INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
    SELECT lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                      ELSE j.value END),
           'handoff_card', NEW.id, NEW.created_at
    FROM json_tree(CASE WHEN NEW.card_json IS NOT NULL AND json_valid(NEW.card_json)
                        THEN NEW.card_json ELSE '{}' END) j
    WHERE j.type = 'text'
      AND EXISTS (
          SELECT 1 FROM attachments a
          WHERE a.sha256 = lower(CASE WHEN j.value LIKE 'cas:sha256:%' THEN substr(j.value, 12)
                                      WHEN j.value LIKE 'sha256:%' THEN substr(j.value, 8)
                                      ELSE j.value END)
      );
END;
`

const schemaV15AuthTokensAndShareLinksSQL = `
CREATE TABLE IF NOT EXISTS api_tokens (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL,
    token_hash   TEXT NOT NULL UNIQUE,
    scopes_json  TEXT NOT NULL,
    session_id   TEXT,
    expires_at   INTEGER,
    revoked_at   INTEGER,
    created_at   INTEGER NOT NULL,
    last_used_at INTEGER
);
CREATE INDEX IF NOT EXISTS idx_api_tokens_hash_revoked ON api_tokens(token_hash, revoked_at);

CREATE TABLE IF NOT EXISTS share_links (
    id           TEXT PRIMARY KEY,
    session_id   TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    secret_hash  TEXT NOT NULL,
    label        TEXT NOT NULL DEFAULT '',
    expires_at   INTEGER,
    revoked_at   INTEGER,
    created_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_share_links_session_id ON share_links(session_id);
`

const schemaV16FlowPeerMailboxSQL = `
CREATE TABLE IF NOT EXISTS flow_mailbox_messages (
    id           TEXT PRIMARY KEY,
    run_id       TEXT NOT NULL,
    from_node_id TEXT NOT NULL,
    to_node_id   TEXT NOT NULL,
    round_trip   INTEGER NOT NULL CHECK(round_trip >= 1),
    verdict      TEXT NOT NULL DEFAULT '' CHECK(verdict IN ('', 'GO', 'CONDITIONAL_GO', 'NO_GO')),
    body         TEXT NOT NULL,
    created_at   INTEGER NOT NULL,
    FOREIGN KEY(run_id) REFERENCES flow_runs(id) ON DELETE CASCADE,
    FOREIGN KEY(run_id, from_node_id) REFERENCES flow_nodes(run_id, id) ON DELETE CASCADE,
    FOREIGN KEY(run_id, to_node_id) REFERENCES flow_nodes(run_id, id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_flow_mailbox_run_to ON flow_mailbox_messages(run_id, to_node_id, id);
CREATE INDEX IF NOT EXISTS idx_flow_mailbox_pair ON flow_mailbox_messages(run_id, from_node_id, to_node_id);
`
