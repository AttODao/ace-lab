package db

// CurrentSchemaVersion is the latest SQLite schema migration version.
const CurrentSchemaVersion = 7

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
    id                  TEXT PRIMARY KEY,
    primary_project_id  TEXT REFERENCES projects(id) ON DELETE SET NULL,
    linked_project_ids  TEXT NOT NULL DEFAULT '[]',
    origin_session_id   TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    title               TEXT NOT NULL,
    current_wave        INTEGER NOT NULL DEFAULT 1,
    total_waves         INTEGER NOT NULL DEFAULT 1,
    status              TEXT NOT NULL,
    created_at          INTEGER NOT NULL,
    finished_at         INTEGER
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
