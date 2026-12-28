# `ace-lab` Go Implementation Architecture (`design.md`)

- **Revision**: v2 (Zero-P0 Final — All Round 1 Architecture Review P0/P1/P2 items 100% resolved)
- **Authoritative Spec**: `spec.md` (v5, Part I Generic Core + Part II `profiles/attodao/`) & `mock/ace-lab-v7.html`
- **Toolchain & Targets**: Go `1.27` (`nixpkgs#go` `1.27.4`), `x86_64-linux` (Incus 8 GiB guest, Pure NixOS `no nix-ld`, resident RSS ~35 MiB / peak ≤ 100 MiB), `aarch64-linux`, and macOS (`!linux` portable build tags)
- **Production Build**: Single static-friendly binary (`CGO_ENABLED=0`, `subPackages = [ "cmd/ace-lab" ]`) embedding the SPA via `//go:embed`; CI/dev race gate runs `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...`

---

## 1. Go Module, Package Layout & Strict Acyclic Layering

### 1.1 External Dependencies (`go.mod` — Strictly 5 Pure-Go Modules)

`go.mod` declares `module github.com/AttODao/ace-lab` and `go 1.27`, importing **only** these 5 external pure-Go root modules (zero CGO required in production):

1. `modernc.org/sqlite` — Pure-Go SQLite3 (`database/sql` driver name `"sqlite"`) with WAL, FK enforcement, and FTS5 `trigram` tokenizer
2. `github.com/BurntSushi/toml` — TOML v1.0 parser with `MetaData.Undecoded()` & `MetaData.IsDefined()`
3. `github.com/coder/websocket` — Context-native RFC 6455 WebSocket server/client
4. `github.com/klauspost/compress/zstd` — Pure-Go zstd encoder/decoder for `> 16 KiB` CAS blobs
5. `github.com/oklog/ulid/v2` — Monotonic ULIDs for `sessions`, `handoff_cards`, `flow_runs`, `flow_nodes`, `prompt_queue`

### 1.2 Repository & Package Tree (`L0` → `L7` Strict Acyclic DAG)

```text
ace-lab/
├── flake.nix
├── package.nix
├── go.mod
├── go.sum
├── cmd/
│   ├── ace-lab/               # L7: Single production binary (init, daemon, ctl, migrate, check-config, serve --fixture)
│   │   └── main.go            #     Dispatches by argv[0] basename: "ace-ctl" -> ctl, "ace-migrate" -> migrate
│   └── ace-fake-acp/          # Test-only stdio ACP JSON-RPC 2.0 + .agents/hooks.json harness (never in prod $out/bin)
│       └── main.go
├── internal/
│   ├── glob/                  # L0: Pure-Go O(P*S) MatchGlobstar (**, *, ?, [...]) & ValidateGlob (0 internal imports)
│   ├── procutil/              # L0: PGID/reaper, Ring64K/CappedBuffer, UTF-8/secret scrubbing, atomic fs writes (0 internal imports)
│   ├── gitlock/               # L0: WithWorktreeLock & WithRepoRefLock (<git-common-dir>/ace-refs.lock Flock)
│   ├── blobs/                 # L0: Bare 64-hex SHA-256 CAS store, >16 KiB zstd compression, atomic RENAME_NOREPLACE
│   ├── config/                # L0: Complete TOML schemas, Undecoded() check, ModelBehaviorProfile inherits, .ace/project.toml
│   ├── web/                   # L0: //go:embed static/{index.html,app.css,app.js} (v7 Everforest SPA, zero npm build)
│   ├── db/                    # L1: modernc.org/sqlite ("sqlite") writer/reader/archive pools, FTS5 safe query, CAS, GC
│   ├── edit/                  # L1: hashline (line:hash4), fuzzy_4stage, v4a_apply_patch (PathAuthorizer cb), read_only
│   ├── knowledge/             # L1: Stale-Term & 3-Layer Budget Linter (A <=150L, B refs warn, C 0444), .ace/facts.md Undo
│   ├── quota/                 # L1: QuotaGuard, BudgetRateGuard, CommandQuotaGuard (nested agy usage --json + flat JSON)
│   ├── policy/                # L2: Shell lexer, default-deny ValidateReadOnlyProbe allowlist, EvalSymlinks, 3-Strike
│   ├── notify/                # L2: In-process EventBus + OutboxWorker + NotificationSink (Webhook HMAC, WebPush, Desktop)
│   ├── migrate/               # L2: import-hermes (real state.db/runs.db/kanban.db RO reader -> 0444 archive.db + FTS5)
│   ├── mcp/                   # L3: Built-in "ace" MCP tools (ace_edit/exec/fact_append/read/request_handoff/shell)
│   ├── ship/                  # L3: ACE_SHADOW_INDEX + refs/ace/cp/ checkpoints, 3-mode Rewind, ShipPolicy, scratch import
│   ├── visual/                # L3: evidence.json v2, trigger_globs, B1 PNG/JPEG diff, B2 typed DOM/WCAG, B3 VLM builder
│   ├── acp/                   # L4: Real ACP JSON-RPC client, --add-dir hooks.json, .queue.lock steer, Middleware, PGID reaper
│   ├── gate/                  # L5: LocalExecutor (3-class semaphores), real HttpOffloadBroker + offload CLI, Tier 4 GateRunner
│   ├── flow/                  # L6: Native FlowEngine DAG waves, agent/exec 0-ACP split, auto-detach, resolution_state sync
│   └── server/                # L7: net/http /api/v1/* + WS /api/v1/stream + ipc.sock + :9119 compat /api/status + fixture
├── examples/                  # Generic Part I templates copied by `ace-lab init` (0 host/fleet-specific strings)
│   ├── config.toml
│   ├── engines.toml
│   ├── routing.toml
│   └── models/{gemini,deepseek,claude,gpt-codex,local-small}.toml
├── profiles/
│   └── attodao/               # Part II Reference Deployment Profile (declarative TOML + OWNER_PROFILE.md + ext-plugins/)
│       ├── config.toml
│       ├── engines.toml
│       ├── routing.toml
│       ├── OWNER_PROFILE.md
│       ├── models/{gemini-4,gemini-4-reviewer,gemini-4-fast,deepseek-v4,claude-sonnet}.toml
│       └── ext-plugins/{forgejo-ops,hypermonitor,offload-rig,strata}/plugin.toml
└── tests/
    └── config-invalid/        # Negative TOML fixtures verified by `ace-lab check-config` & `nix flake check`
```

### 1.3 Strict Acyclic Dependency & Part I Purity Rules

1. **Strict `L0` → `L7` Acyclic Package DAG (Zero Upward or Cross-Wave Imports)**:
   - Within `L0`, `glob`, `procutil`, `blobs`, and `web` have **zero** `internal/*` imports; `config` imports only `internal/glob`, and `gitlock` imports only `internal/procutil`.
   - Every package in Layer $N \ge 1$ imports **only** packages in Layers $< N$:
     - `L1`: `db` $\to \{config, blobs\}$; `edit` $\to \varnothing$ (receives `type PathAuthorizer func(path string) error` callback so it never imports `internal/policy`); `knowledge` $\to \{config, glob, gitlock, procutil\}$; `quota` $\to \{config, glob, procutil\}$.
     - `L2`: `policy` $\to \{config, glob, procutil\}$; `notify` $\to \{config, db, procutil\}$; `migrate` $\to \{config, procutil\}$.
     - `L3`: `mcp` $\to \{config, blobs, gitlock, procutil, db, edit, knowledge, policy\}$; `ship` $\to \{config, gitlock, procutil, db\}$; `visual` $\to \{config, glob, blobs, db\}$.
     - `L4`: `acp` $\to \{config, glob, blobs, gitlock, procutil, db, knowledge, quota, policy, notify, mcp\}$.
     - `L5`: `gate` $\to \{config, glob, blobs, procutil, db, knowledge, policy, notify, mcp, ship, visual, acp\}$.
     - `L6`: `flow` $\to \{config, gitlock, procutil, db, notify, ship, acp, gate\}$.
     - `L7`: `server` $\to L0..L6$ (`StaticFS fs.FS` injected from `internal/web`); `cmd/ace-lab` $\to L0..L7$.
2. **Consumer-Defined Interfaces & Injectable `Clock`**:
   - `internal/mcp` defines `ExecSubmitter` (implemented by `internal/gate`) and `EventPublisher` (implemented by `internal/notify.EventBus`), enabling Wave 2 compilation and testing with zero dependency on Wave 3/4 packages.
   - `internal/visual` defines `VLMInspector` (implemented by `internal/gate` via clean-context `reviewer` session in `internal/acp`).
   - `internal/db.PromoteSessionProjectTx` performs **only** the atomic SQLite + `events_fts` transaction; git worktree creation and symlink-safe `scratch/` import live in `internal/ship` / `internal/server`.
   - Time-sensitive loops (`acp` reaper/watchdog, `gate` WoL poll & lease heartbeat, `quota` cache/circuit breaker, `flow` retention/auto-dismiss sweeps, `db` GC/auto-archive) accept an injectable `Clock` (`Now()`, `After(d)`, `NewTicker(d)`) and `PollInterval` (defaulting to real monotonic wall clock) for deterministic zero-`time.Sleep` tests.
3. **Part I Purity Invariant**:
   - Across **all** of `cmd/`, `internal/`, and `examples/`, there MUST be **zero** occurrences of Part II deployment hostnames, paths, viewports, project names, or model pins (`attos`, `attopad`, `attodesk`, `attofort`, `attodao`, `/var/lib/hermes`, `1600x1068`, `gemini-4-`, `claude-opus-`, `pale-flint`, `HyperMonitor`).
   - The legacy importer token `hermes` MUST have **zero** occurrences in `examples/` and across `cmd/` and `internal/` **except** inside `internal/migrate/` (the legacy importer implementation) and `cmd/ace-lab/`'s `import-hermes` CLI subcommand dispatch (plus the legacy JSON field `"can_update_hermes"` on the optional `:9119` compatibility endpoint).

---

## 2. Globstar Foundation & Strict Configuration Loading (`internal/glob`, `internal/config`)

### 2.1 Pure-Go `MatchGlobstar` (`internal/glob`)

Go's `filepath.Match` does not support `**` (globstar). `internal/glob` provides a single authoritative, non-backtracking $O(P \times S)$ dynamic-programming matcher used uniformly across Policy (`approvals.deny`), Routing (`disallow_models`, `match_patterns`), Quota (`bucket_model_globs`), Knowledge (`paths:`), Gate (`sensitive_globs`, `subsystem_globs`), and Visual (`trigger_globs`):

- `ValidateGlob(pattern string) error`: normalizes slashes (`filepath.ToSlash`), rejects NUL bytes, empty patterns, unclosed `[...]` classes, or trailing escape `\`.
- `MatchGlobstar(pattern, candidate string) (bool, error)`:
  - Splits normalized pattern and candidate on `/`.
  - Segment `"**"` matches **zero or more** path segments (so `~/.ssh/**` after `~` expansion matches `/home/u/.ssh/id_ed25519` and `/home/u/.ssh/sub/key`; `**/auth/**` matches `auth/jwt.go` and `internal/auth/v2/jwt.go`; `**/*.age` matches `secrets.age` and `hosts/db/key.age`).
  - Within a single segment, `*` matches zero or more non-`/` UTF-8 runes, `?` matches one non-`/` rune, and `[abc]` / `[a-z]` / `[!a-z]` matches character classes via non-exponential rune DP.

### 2.2 Strict TOML Decoding (`Undecoded()` Rejection)

Every TOML file (`config.toml`, `engines.toml`, `routing.toml`, `models/*.toml`, `.ace/project.toml`) is decoded through a single strict generic helper:

```go
func DecodeStrictTOML[T any](path string, dst *T) (toml.MetaData, error) {
    meta, err := toml.DecodeFile(path, dst)
    if err != nil {
        return meta, fmt.Errorf("%s: toml decode: %w", path, err)
    }
    if undecoded := meta.Undecoded(); len(undecoded) > 0 {
        keys := make([]string, len(undecoded))
        for i, k := range undecoded {
            keys[i] = k.String()
        }
        sort.Strings(keys)
        return meta, fmt.Errorf("%s: %w: %s", path, ErrUnknownTOMLKeys, strings.Join(keys, ", "))
    }
    return meta, nil
}
```

### 2.3 Complete Configuration Structs (`config.toml`, `engines.toml`, `routing.toml`)

Every struct referenced by `DaemonConfig`, `EnginesConfig`, and `RoutingConfig` is explicitly typed so `meta.Undecoded()` enforces 100% of TOML keys:

```go
type RoleID string

const (
    RoleArchitect   RoleID = "architect"
    RoleImplementer RoleID = "implementer"
    RoleReviewer    RoleID = "reviewer"
    RoleFast        RoleID = "fast"
)

type DaemonConfig struct {
    ListenAddr               string              `toml:"listen_addr"`                 // default "127.0.0.1:8790"
    CompatStatusListen       string              `toml:"compat_status_listen"`        // optional (e.g. "127.0.0.1:9119")
    DataDir                  string              `toml:"data_dir"`                    // default "$XDG_DATA_HOME/ace-lab"
    ArchiveDBPath            string              `toml:"archive_db_path"`             // optional RO frozen archive SQLite path
    KnowledgeDir             string              `toml:"knowledge_dir"`               // default "<data_dir>/knowledge"
    VendorSkillsDir          string              `toml:"vendor_skills_dir"`           // default "<knowledge_dir>/vendor-skills"
    RuntimeDir               string              `toml:"runtime_dir"`                 // default "$XDG_RUNTIME_DIR/ace-lab"
    MaxWarmWorkers           int                 `toml:"max_warm_workers"`            // default 3 (>= 1)
    IdleTTLSec               int                 `toml:"idle_ttl_sec"`                // default 600 (>= 10)
    GraceSeconds             int                 `toml:"grace_seconds"`               // default 30 (1..300)
    ForgejoWebhookSecretFile string              `toml:"forgejo_webhook_secret_file"` // optional HMAC secret file for /webhooks/forgejo
    StaleTerms               []string            `toml:"stale_terms"`                 // configurable banned knowledge terms
    GrandfatheredSkills      []string            `toml:"grandfathered_skills"`        // >150L Layer A skill IDs (0 net growth)
    Approvals                ApprovalsConfig     `toml:"approvals"`
    Execution                ExecutionConfig     `toml:"execution"`
    Quota                    QuotaConfig         `toml:"quota"`
    Ship                     ShipConfig          `toml:"ship"`
    Notifications            NotificationsConfig `toml:"notifications"`
    Middleware               []MiddlewareSpec    `toml:"middleware"`
    Projects                 []ProjectConfig     `toml:"projects"`
}

type ProjectConfig struct {
    ID             string   `toml:"id"`
    Monogram       string   `toml:"monogram"`       // 2-3 uppercase ASCII; "GN" reserved for Projectless General
    CategoryGlyph  string   `toml:"category_glyph"` // "os"|"app"|"hw"|"game"|"personal"
    DisplayName    string   `toml:"display_name"`
    RootPath       string   `toml:"root_path"`
    CapabilityTags []string `toml:"capability_tags"`
    AccentToken    string   `toml:"accent_token"`   // "aqua"|"yellow"|"blue"|"orange"|"green"|"purple"|"red"|"neutral"
    PinnedRank     *int     `toml:"pinned_rank"`
}

type ApprovalsConfig struct {
    DenyGlobs          []string           `toml:"deny"`                 // default includes ~/.ssh/**, /run/secrets/**, **/*.age, **/*keystore*
    ReadOnlyStorePaths []string           `toml:"readonly_store_paths"` // e.g. ["/nix/store"]
    AllowProbeCommands []ProbeCommandRule `toml:"allow_probe_commands"` // declarative extensions to ValidateReadOnlyProbe allowlist
}

type ProbeCommandRule struct {
    Binary             string   `toml:"binary"`              // bare binary basename only (no '/'; resolved via exec.LookPath); cannot override Hard-Banned list
    AllowedSubcommands []string `toml:"allowed_subcommands"` // required argv[1] allowlist when non-empty
    DeniedFlags        []string `toml:"denied_flags"`        // rejected flag prefixes (e.g. ["--write", "-o"])
}

type ExecutionConfig struct {
    LightConcurrency   int    `toml:"light_concurrency"`    // default 4 (>= 1)
    HeavyConcurrency   int    `toml:"heavy_concurrency"`    // default 1 (1..2)
    QueueWaitTimeoutS  int    `toml:"queue_wait_timeout_s"` // default 60 (>= 1)
    SyncExecTimeoutS   int    `toml:"sync_exec_timeout_s"`  // default 180 (>= 1)
    ActivityTimeoutS   int    `toml:"activity_timeout_s"`   // default 180 (>= 1)
    OffloadBrokerURL   string `toml:"offload_broker_url"`   // optional strata-wake / offload-broker base URL
    OffloadCommand     string `toml:"offload_command"`      // default "offload run" (invoked via direct argv + "-- sh -lc <cmd>")
    OffloadLeaseTTLSec int    `toml:"offload_lease_ttl_s"`  // default 120 (>= 15; heartbeated every ttl/3)
    OffloadWoLGraceSec int    `toml:"offload_wol_grace_s"`  // default 600 (>= 5)
}

type QuotaConfig struct {
    Mode                string              `toml:"mode"`                  // "budget_rate" (default) | "command" | "unlimited"
    MinRemainingRatio   float64             `toml:"min_remaining_ratio"`   // default 0.05; inclusive <= stop! (0.0 < r <= 0.5)
    WarnRemainingRatio  float64             `toml:"warn_remaining_ratio"`  // default 0.30 (min_remaining_ratio <= w <= 1.0)
    DailyTokenLimit     int64               `toml:"daily_token_limit"`     // default 0 (unlimited)
    MonthlyTokenLimit   int64               `toml:"monthly_token_limit"`   // default 0 (unlimited)
    DailyCostUSDLimit   float64             `toml:"daily_cost_usd_limit"`  // default 0 (unlimited)
    MonthlyCostUSDLimit float64             `toml:"monthly_cost_usd_limit"`// default 0 (unlimited)
    CircuitBreaker429S  int                 `toml:"circuit_breaker_429_s"` // default 120
    ProbeCommand        []string            `toml:"probe_command"`         // required when mode=="command", e.g. ["agy","usage","--json"]
    ProbeTimeoutS       int                 `toml:"probe_timeout_s"`       // default 10
    ProbeCacheTTLS      int                 `toml:"probe_cache_ttl_s"`     // default 30
    GroupMap            map[string]string   `toml:"group_map"`             // default {"Gemini Models":"agy:gemini","Claude and GPT models":"agy:claude"}
    BucketModelGlobs    map[string][]string `toml:"bucket_model_globs"`    // e.g. {"agy:gemini":["*gemini*"],"agy:claude":["*claude*","*gpt*"]}
}

type ShipConfig struct {
    Policy                  string   `toml:"policy"`                     // "local_commit" (default) | "pr_review" | "auto_merge"
    PRCommand               []string `toml:"pr_command"`                 // optional CLI for pr_review
    MergeCommand            []string `toml:"merge_command"`              // optional CLI for auto_merge
    PostShipHook            []string `toml:"post_ship_hook"`             // optional post-merge hook
    SelfHostHandoffProjects []string `toml:"self_host_handoff_projects"` // projects emitting HandoffCard instead of self-rebuild
    CheckpointMaxTurns      int      `toml:"checkpoint_max_turns"`       // default 20
    CheckpointRetentionDays int      `toml:"checkpoint_retention_days"`  // default 7
}

type NotificationsConfig struct {
    DesktopEnabled             bool                `toml:"desktop_enabled"`                // default false
    DesktopCommand             string              `toml:"desktop_command"`                // default "notify-send"
    WebPushVAPIDPublicKey      string              `toml:"webpush_vapid_public_key"`
    WebPushVAPIDPrivateKeyFile string              `toml:"webpush_vapid_private_key_file"`
    WebPushSubject             string              `toml:"webpush_subject"`
    Webhooks                   []WebhookSinkConfig `toml:"webhooks"`
}

type WebhookSinkConfig struct {
    Name           string `toml:"name"`
    URL            string `toml:"url"`              // validated http:// or https://
    HMACSecretFile string `toml:"hmac_secret_file"` // optional HMAC-SHA256 signing secret path
    UpsertCapable  bool   `toml:"upsert_capable"`   // default true
    TimeoutS       int    `toml:"timeout_s"`        // default 10
}

type MiddlewareSpec struct {
    ID       string   `toml:"id"`        // unique non-empty ID referenced by workflow_policy.middleware
    Kind     string   `toml:"kind"`      // "http_json" | "command_stdio"
    Endpoint string   `toml:"endpoint"`  // required when kind=="http_json"
    Command  []string `toml:"command"`   // required when kind=="command_stdio"
    Stage    string   `toml:"stage"`     // "pre_prompt" | "post_response" | "both" (default "both")
    TimeoutS int      `toml:"timeout_s"` // default 15 (1..120)
    FailOpen bool     `toml:"fail_open"` // default true (logs warning event & passes original text on transport failure)
}

// EnginesConfig is the root schema of engines.toml.
type EnginesConfig struct {
    Engines map[string]EngineSpec `toml:"engines"` // non-empty map keyed by engine_id
}

type EngineSpec struct {
    Command                    string            `toml:"command"`
    Args                       []string          `toml:"args"`
    Env                        map[string]string `toml:"env"`
    QuotaBucket                string            `toml:"quota_bucket"`    // optional explicit quota bucket override
    UnlimitedQuota             bool              `toml:"unlimited_quota"` // true for local engines
    RequestPermission          bool              `toml:"request_permission"`
    NativeShellDenyFatal       bool              `toml:"native_shell_deny_fatal"`
    SupportsMidTurnSteer       bool              `toml:"supports_mid_turn_steer"`
    SupportsSessionLoad        bool              `toml:"supports_session_load"`
    SupportsSessionFork        bool              `toml:"supports_session_fork"`
    SupportsSystemPromptAppend bool              `toml:"supports_system_prompt_append"`
    SupportsPreToolUseHook     bool              `toml:"supports_pre_tool_use_hook"`
    SupportsNativeToolDisable  bool              `toml:"supports_native_tool_disable"`
    PassthroughConfigPath      string            `toml:"passthrough_config_path"`
}

type RoutingConfig struct {
    DisallowModels   []string               `toml:"disallow_models"`
    Roles            map[RoleID]RoleBinding `toml:"roles"`
    OptionalProfiles map[string]RoleBinding `toml:"optional_profiles"`
}

type RoleBinding struct {
    Engine          string `toml:"engine"`
    Model           string `toml:"model"`
    BehaviorProfile string `toml:"behavior_profile"`
    Vision          bool   `toml:"vision"`
}
```

#### Persisted Runtime Preferences (`UserSettings` in SQLite `app_settings`)

Runtime user preferences (`config.UserSettings`) are stored as JSON in SQLite `app_settings` (`key = 'user_settings_v1'`), editable at runtime without daemon restart via `PATCH /api/v1/settings`, MCP `ace_settings_update`, and Settings UI `#settings-sec-system`. In addition to UI/concurrency/feature-model preferences, `UserSettings` exposes 4 integer-hour retention, auto-dismiss, and session auto-archive overrides (with `0` meaning default/disabled, and `GET /api/v1/settings` returning matching `default_*` and `effective_*` hours in `system_info`):

| JSON Field | `0` Meaning (Default) | Allowed Override Range | Effective Behavior |
|---|---|---|---|
| `flow_session_retention_hours` | `72h` (3d) | `1..2160` hours | Auto-deletes inactive flow-created sessions (`source='flow'` or non-empty `flow_node_id`) whose parent flow runs are not `queued`/`running`; cleans scratch dirs, trial skills, and checkpoint refs, resolves outbox notifications, stops idle warm ACP workers, and broadcasts WS refresh events. |
| `flow_node_retention_hours` | `168h` (7d) | `1..2160` hours | Auto-deletes inactive `flow_nodes` and resulting 0-node ghost `flow_runs` whose parent run is not `queued`/`running`; removes orphaned managed worktrees/branches, resolves outbox notifications, and broadcasts WS refresh events. |
| `flow_node_auto_dismiss_hours` | `24h` (1d) | `1..720` hours | Transitions unresolved `failed`/`infra_error`/`skipped` flow nodes to `resolution_state = 'auto_dismissed'` **without overwriting `updated_at`**, resolves matching outbox notifications, and broadcasts WS refresh events. |
| `session_auto_archive_hours` | `0` (disabled) | `1..8760` hours | Auto-archives inactive `idle` non-flow user sessions **without overwriting `updated_at`** (excluding sessions with pending `prompt_queue` rows or active `queued`/`running` flow runs linked via `active_flow_run_id` or `origin_session_id`), resolves outbox notifications, stops idle warm ACP workers, and broadcasts WS refresh events. |

### 2.4 `ModelBehaviorProfile` & Deterministic `inherits` Resolution

To distinguish **omitted keys** (inherit from parent) from **explicit zero/empty values** (such as `dynamic_tail_reanchor = ""` or `max_single_edit_lines = 0` in `read_only` profiles), TOML files decode into pointer-backed `rawModelBehaviorProfile` before resolving into value struct `ModelBehaviorProfile`:

```go
type ModelBehaviorProfile struct {
    ProfileID     string   `toml:"profile_id"`
    Inherits      string   `toml:"inherits"`
    MatchPatterns []string `toml:"match_patterns"`
    PromptOverlay struct {
        StaticPrefixAddendum string `toml:"static_prefix_addendum"`
        DynamicTailReanchor  string `toml:"dynamic_tail_reanchor"`
    } `toml:"prompt_overlay"`
    EditStrategy struct {
        Mode                   string `toml:"mode"` // "acp_native"|"fuzzy_4stage"|"hashline"|"v4a_apply_patch"|"read_only"
        MaxSingleEditLines     int    `toml:"max_single_edit_lines"`
        BlockShellFileMutation bool   `toml:"block_shell_file_mutation"`
    } `toml:"edit_strategy"`
    ToolPreset struct {
        Preset               string `toml:"preset"` // "minimal"|"standard"
        ToolOutputMaxLines   int    `toml:"tool_output_max_lines"`
        NativeShellDenyFatal bool   `toml:"native_shell_deny_fatal"`
    } `toml:"tool_preset"`
    ContextPolicy struct {
        PruneAfterTurns      int  `toml:"prune_after_turns"`
        HandoffThresholdPct  int  `toml:"handoff_threshold_pct"` // 1..99
        MaxActiveSkills      int  `toml:"max_active_skills"`
        SubtaskPrefixSharing bool `toml:"subtask_prefix_sharing"`
    } `toml:"context_policy"`
    EnginePassthrough struct {
        ReasoningTraceMode  string `toml:"reasoning_trace_mode"` // "preserve_all"|"purge_on_user_turn"|"none"
        CacheHintMode       string `toml:"cache_hint_mode"`      // "implicit_prefix"|"explicit_breakpoints"
        ForceToolChoiceAuto bool   `toml:"force_tool_choice_auto"`
        DisableNativeTools  bool   `toml:"disable_native_tools"`
    } `toml:"engine_passthrough"`
    WorkflowPolicy struct {
        RequirePlanAboveFiles    int      `toml:"require_plan_above_files"`
        MaxSameErrorBeforeReplan int      `toml:"max_same_error_before_replan"`
        ReviewStrictness         string   `toml:"review_strictness"` // "standard"|"strict"|"mandatory"
        Middleware               []string `toml:"middleware"`
    } `toml:"workflow_policy"`
}
```

**Deterministic Resolution & Cross-Config Validation (`ResolveAndValidateAll`)**:
1. Build `rawByID[profile_id]`, rejecting empty or duplicate `profile_id`.
2. Walk `inherits` chain tracking `visited` set and `hops`:
   - Missing parent $\to$ `ErrUnknownParentProfile`.
   - Parent in `visited` $\to$ `ErrProfileInheritanceCycle`.
   - `hops > 2` (max depth 2: `grandchild -> child -> base` allowed; 3+ hops rejected) $\to$ `ErrProfileInheritanceDepthExceeded`.
3. Merge from root ancestor down to leaf:
   - Scalars/booleans: overwrite when child pointer `!= nil`.
   - `prompt_overlay.static_prefix_addendum` & `dynamic_tail_reanchor`: `nil` keeps parent; `*child == ""` **explicitly clears to `""`**; non-empty `*child` joins as `strings.TrimRight(parent, "\n") + "\n" + *child` (or `*child` if parent is empty).
   - Slices (`match_patterns`, `workflow_policy.middleware`): non-nil child slice (even explicit `[]`) replaces parent slice.
4. Validate `{var}` placeholders in `prompt_overlay` (reject `{{`, `}}`, or unclosed `{`; every `{var}` MUST belong to `{project_monograms}`, `{worktree_path}`, `{target_paths}`, `{gate_names}`, `{remaining_strikes}` $\to$ `ErrInvalidPromptPlaceholder`).
5. Validate all enums, `mode == "read_only"` (`MaxSingleEditLines` forced to `0`), all globs via `glob.ValidateGlob`, `routing.toml` (`disallow_models` checked via `glob.MatchGlobstar` against every role and optional profile $\to$ `ErrDisallowedModel`; all 4 roles `architect`, `implementer`, `reviewer`, `fast` present; every referenced `engine` in `EnginesConfig.Engines`, `behavior_profile`, and `middleware` ID in `DaemonConfig.Middleware` exists), `QuotaConfig` (`mode == "command"` requires non-empty `probe_command`), `ApprovalsConfig.AllowProbeCommands` (rejects any Hard-Banned binary from §4.1), and `Projects` (unique `id` and `monogram`; `"GN"` rejected as reserved for Projectless General).

### 2.5 `.ace/project.toml` Schema (`ProjectRepoConfig`) & `ace-lab check-config`

Matches `spec.md` §4.1 100%:

```go
type ProjectRepoConfig struct {
    Policy          RepoPolicyConfig     `toml:"policy"`
    SubsystemGlobs  map[string][]string  `toml:"subsystem_globs"`
    Gates           []GateSpec           `toml:"gates"`
    VisualChecks    []VisualCheckSpec    `toml:"visual_checks"`
    PostApplyProbes []PostApplyProbeSpec `toml:"post_apply_probes"`
}

type RepoPolicyConfig struct {
    MaxSubsystemsPerWave int      `toml:"max_subsystems_per_wave"`
    ReproduceBeforeFix   bool     `toml:"reproduce_before_fix"`
    SensitiveGlobs       []string `toml:"sensitive_globs"`
}

type GateSpec struct {
    Name      string `toml:"name"`
    Cmd       string `toml:"cmd"`
    Backend   string `toml:"backend"`    // "default"|"local"|"offload"
    LockClass string `toml:"lock_class"` // "light"|"heavy"|"device:<name>"
}

type VisualCheckSpec struct {
    Name              string            `toml:"name"`
    CaptureKind       string            `toml:"capture_kind"`       // "playwright"|"wayland_sway"|"android_avd"|"headless_3d"|"pdf_pages"
    Backend           string            `toml:"backend"`            // "default"|"local"|"offload"
    LockClass         string            `toml:"lock_class"`
    Target            string            `toml:"target"`
    TriggerGlobs      []string          `toml:"trigger_globs"`
    Viewports         []string          `toml:"viewports"`          // "<W>x<H>" positive integers > 0
    PresentationMode  string            `toml:"presentation_mode"`  // "before_after"|"gallery_pages"|"sweep_matrix"|"gate_summary_only"
    BaselinePolicy    string            `toml:"baseline_policy"`    // "base_sha_or_last_green"|"none"
    MaxPixelDiffRatio float64           `toml:"max_pixel_diff_ratio"` // 0.0 <= r <= 1.0
    OnInfraError      string            `toml:"on_infra_error"`     // "block_no_strike" (default) | "fail_with_strike"
    DOMInvariants     DOMInvariantsSpec `toml:"dom_invariants"`
    VLMSelfInspect    bool              `toml:"vlm_self_inspect"`
    MaxVLMImages      int               `toml:"max_vlm_images"`
    VLMMaxDimensionPx int               `toml:"vlm_max_dimension_px"`
}

type DOMInvariantsSpec struct {
    NoHorizontalOverflow bool    `toml:"no_horizontal_overflow"`
    MinTouchTargetPx     int     `toml:"min_touch_target_px"`
    MinInlineControlPx   int     `toml:"min_inline_control_px"`
    CheckClippedZeroSize bool    `toml:"check_clipped_zero_size"`
    OSKNoOcclusion       bool    `toml:"osk_no_occlusion"`
    MinWCAGContrast      float64 `toml:"min_wcag_contrast"`
}

type PostApplyProbeSpec struct {
    Name          string `toml:"name"`
    PreCaptureCmd string `toml:"pre_capture_cmd"`
    ApplyCmd      string `toml:"apply_cmd"`
    ProbeCmd      string `toml:"probe_cmd"`
    RollbackCmd   string `toml:"rollback_cmd"` // supports "{pre_apply_ref}"
    TimeoutSec    int    `toml:"timeout_sec"`
}
```

`ace-lab check-config --config-dir <dir> [--base-models-dir <dir>] [--project-toml <file>...]` validates all TOML files (plus `OWNER_PROFILE.md` budget/stale-term check if present in `<dir>`), printing a summary on stdout (`exit 0`) or exact file/field error diagnostics on stderr (`exit 1`).

---

## 3. Storage, FTS5 Trigram Safety, Archive Pool & CAS Blobs (`internal/db`, `internal/blobs`)

### 3.1 `modernc.org/sqlite` Driver (`"sqlite"`) & 3-Pool Concurrency Architecture

`internal/db` imports `_ "modernc.org/sqlite"` and opens SQLite databases using the exact driver name **`"sqlite"`** (`sql.Open("sqlite", dsn)` — never `"sqlite3"`), strictly adhering to `file:` URI syntax:

1. **`writer *sql.DB` (Opened FIRST to establish WAL & run migrations)**:
   - DSN: `"file:" + coreDBPath + "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate"`
   - `writer.SetMaxOpenConns(1)` and `writer.SetMaxIdleConns(1)`: serializes all write transactions in Go before entering SQLite, eliminating `SQLITE_BUSY` lock-upgrade deadlocks under 20+ concurrent goroutines.
   - Executes `PRAGMA journal_mode;` (asserts `"wal"`), `PRAGMA foreign_keys;` (asserts `1`), and applies `0001_v5_core.sql` (`spec.md` §8.1 verbatim + `schema_migrations`) *before* `reader` opens.
2. **`reader *sql.DB` (Opened SECOND against live WAL DB)**:
   - DSN: `"file:" + coreDBPath + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=query_only(1)"` (no `journal_mode(WAL)` pragma on read-only connections).
   - `reader.SetMaxOpenConns(max(4, runtime.GOMAXPROCS(0)))`; startup self-check asserts `PRAGMA foreign_keys == 1` and `PRAGMA query_only == 1`.
3. **`archiveReader *sql.DB` (Optional Dedicated Read-Only Archive Pool — NEVER Pool-Level `ATTACH`!)**:
   - SQLite `ATTACH DATABASE` is connection-scoped and breaks across multi-connection `database/sql` pools. Instead, when `cfg.ArchiveDBPath` is configured and exists on disk (`0444` frozen archive), `Store` opens an independent pool:
     `"file:" + archivePath + "?mode=ro&immutable=1&_pragma=query_only(1)"` (`SetMaxOpenConns(2)`).
   - When `GET /api/v1/sessions?include_archive=true` runs, `Store` queries `reader` (`core.db`) and `archiveReader` (`archive.db`) independently and merges results in Go sorted by `updated_at DESC`.

### 3.2 FTS5 `trigram` Safe Query Builder & `< 3` Rune Fallback

Unquoted `proj:GENERAL` in `events_fts MATCH` crashes SQLite FTS5 with `no such column: proj` (interpreting `proj:` as an FTS5 column filter), and `tokenize = 'trigram'` yields 0 tokens for 1–2 rune search terms (e.g. `"充電"`, `"UI"`). All FTS5 queries in both `core.db` and `archive.db` MUST go through `BuildFTS5MatchQuery`:

```go
func quoteFTS5Phrase(s string) string {
    clean := strings.ReplaceAll(s, "\x00", "")
    return `"` + strings.ReplaceAll(clean, `"`, `""`) + `"`
}

// BuildFTS5MatchQuery returns an injection-safe FTS5 MATCH expression and any <3-rune
// terms requiring parameterized instr(lower(...), lower(?)) > 0 filtering.
func BuildFTS5MatchQuery(projectMono, userQuery string) (ftsExpr string, shortTerms []string) {
    var clauses []string
    if projectMono != "" && projectMono != "ALL" {
        // Explicit column filter + quoted phrase: project_tokens:"proj:GENERAL" (>= 7 chars >= 3 trigrams)
        clauses = append(clauses, "project_tokens:"+quoteFTS5Phrase("proj:"+projectMono))
    }
    for _, term := range strings.Fields(userQuery) {
        clean := strings.ReplaceAll(term, "\x00", "")
        if clean == "" {
            continue
        }
        if utf8.RuneCountInString(clean) >= 3 {
            clauses = append(clauses, quoteFTS5Phrase(clean))
        } else {
            shortTerms = append(shortTerms, clean)
        }
    }
    return strings.Join(clauses, " AND "), shortTerms
}
```

- When `ftsExpr != ""` and `len(shortTerms) == 0`: executes `events_fts MATCH ?`.
- When `ftsExpr != ""` and `len(shortTerms) > 0`: executes `events_fts MATCH ?` joined with `AND instr(lower(s.title || ' ' || e.summary_text || ' ' || e.error_or_cmd_excerpt || ' ' || COALESCE(cp.changed_files_text, '')), lower(?)) > 0` for each `shortTerm`.
- When `ftsExpr == ""` and `len(shortTerms) > 0` (`project=ALL` with a 1–2 rune query): executes the bounded parameterized `instr(lower(...), lower(?)) > 0` query directly without invoking `MATCH ''`.

### 3.3 Lazy Session Materialization & Projectless (`[GN] General`) Promotion Safety

1. **Lazy Materialization**: `[+ New]` in the SPA opens a client-side draft (`0` DB rows, `0` directories) until the first message or explicit `POST /api/v1/sessions` arrives.
2. **Projectless ("General") Sessions (`primary_project_id IS NULL`)**:
   - Stored with `primary_project_id = NULL`, `git_branch = NULL`, `linked_project_ids = '[]'`, `worktree_path = filepath.Join(cfg.DataDir, "scratch", sessionID)` (`0700`), and `events_fts.project_tokens = "proj:GENERAL"`.
   - UI renders Monogram `[GN]`, display name `General`, CSS selector `.monogram[data-tone="neutral"]` (`--ef-tint-neutral`), filterable via `?project=GENERAL`.
   - Turn checkpoints store `pre_tree_sha = NULL, post_tree_sha = NULL`, and `ShipPolicy` binds to `NoopShipper`.
3. **Safe Live Promotion (`PATCH /api/v1/sessions/{id}/project`)**:
   - **Active Turn Guard**: If `session.AttentionState == "running"` or `"waiting_exec"`, returns **`409 Conflict`** (`ErrSessionBusyCannotPromote`) so a live worker's CWD is never invalidated mid-turn. Any idle warm worker for `{id}` is reaped via `KillWorkerGroup` before promotion.
   - **Transition Rules**:
     - `NULL -> P` (promoting `[GN] General` to configured project `P`, plus optional `linked_project_ids`): **Allowed (`200 OK`)**.
     - `P -> P` or `NULL -> NULL` (updating `linked_project_ids` without changing `primary_project_id`): **Allowed (`200 OK`)**.
     - `P -> NULL` or `P1 -> P2` (`P1 != P2`): **Rejected with `422 Unprocessable Entity`** (`ErrInvalidProjectTransition`).
   - **Symlink-Safe Scratch Import & Split Layer Execution (`NULL -> P`)**:
     1. `internal/ship.PreparePromotedWorktree` allocates `$XDG_DATA_HOME/ace-lab/worktrees/<P.id>/<session_id>` on branch **`ace/<session_id>`** under `gitlock.WithRepoRefLock`.
     2. Walks `scratch/<session_id>/` using `os.Lstat` (**never** following symlinks): any `os.ModeSymlink` or non-regular file is **skipped and recorded in `skippedSymlinks`** (preventing symlink escape into host files!), while regular files copy into `<worktree>/.ace-scratch-imported/<relPath>`.
     3. `internal/db.PromoteSessionProjectTx` executes **one `writer` transaction** updating `sessions` (`primary_project_id`, `linked_project_ids`, `worktree_path`, `git_branch`), rewriting all historical `events_fts` rows (`UPDATE events_fts SET project_tokens = ? WHERE rowid IN (SELECT seq FROM events WHERE session_id = ?)` so `project_tokens:"proj:GENERAL"` immediately yields 0 hits and `project_tokens:"proj:<MONO>"` matches all past + new events), and inserting the `state_delta` event.
     4. Post-commit removes `scratch/<session_id>/`.

### 3.4 Atomic `handoff_cards` CAS, `events_fts` Sync, `app_settings` & Clean Retention/Auto-Archive Sweeps

- **`ConsumeHandoffCard(ctx, sessionID, cardID, nowUnix)`**:
  Executes `UPDATE handoff_cards SET status = 'answered', resolved_at = ? WHERE id = ? AND session_id = ? AND status = 'pending'` on `writer`. If `RowsAffected() == 1`, resolves `outbox_notifications` for `"session:" + sessionID` in the same tx and commits. If `0`, distinguishes `ErrHandoffNotFound` (`404`) from `ErrHandoffAlreadyConsumed` (`409 Conflict`).
- **Transactional `events` + `events_fts` Sync**: `InsertEventTx` enforces `len(summaryText) <= 16384` (returning **`ErrEventSummaryTooLarge`** on overflow with 0 rows committed), inserts `events`, and inserts `events_fts(rowid, ...)` in one transaction; session title `PATCH` and checkpoint `changed_files_text` updates synchronize `events_fts` in the same transaction; `RebuildFTS` runs `DELETE` + `INSERT ... SELECT` + `optimize`.
- **`app_settings` Key-Value Persistence**: Stores runtime `UserSettings` JSON (`key = 'user_settings_v1'`) in `app_settings(key TEXT PRIMARY KEY, value_json TEXT NOT NULL, updated_at INTEGER NOT NULL)` with atomic writer upserts/deletes and reader-pool `query_only = 1` enforcement.
- **Clean Deletion, Retention & Auto-Archive Sweeps**:
  - `DeleteSession` relies on SQLite FK `ON DELETE CASCADE` (`checkpoints`, `handoff_cards`, `events` $\to$ `events_ad` trigger $\to$ `events_fts`, `prompt_queue`) and `ON DELETE SET NULL` (`sessions.parent_session_id`, `flow_runs.origin_session_id`, `flow_nodes.worker_session_id`, `outbox_notifications.session_id`, `incident_fingerprints.rolling_session_id`). `DeleteFlowRun` transactionally clears `sessions.active_flow_run_id = NULL, flow_node_id = NULL` before deleting `flow_runs`.
  - **`PurgeExpiredFlowSessions(ctx, nowUnix, retentionSec)`** (default `72h` / `flow_session_retention_hours` `1..2160`): deletes inactive flow-created sessions (`source='flow'` or non-empty `flow_node_id`) whose parent flow runs are not `queued`/`running` and whose `updated_at <= nowUnix - retentionSec`, resolving `"session:" + id` in `outbox_notifications` in the same transaction. Daemon post-commit removes managed scratch dirs, trial skills, and checkpoint refs, stops idle warm ACP workers, and broadcasts WS refresh events.
  - **`AutoArchiveExpiredSessions(ctx, nowUnix, retentionSec)`** (`0` = disabled; `session_auto_archive_hours` `1..8760`): transitions inactive `idle` non-flow user sessions (`source != 'flow'` and empty/`NULL` `flow_node_id`) with `updated_at <= nowUnix - retentionSec` to `attention_state = 'archived'` **without overwriting `updated_at`**, excluding any session with pending `prompt_queue` rows or active `queued`/`running` flow runs linked via `active_flow_run_id` or `origin_session_id`, and resolves `"session:" + id` in `outbox_notifications` in the same transaction. Daemon post-commit stops idle warm ACP workers and broadcasts WS refresh events.

### 3.5 Canonical Bare 64-Hex SHA-256 CAS Blobs & 14-Day GC (`internal/blobs`, `internal/db`)

- **Canonical Bare 64-Hex Invariant**: Every SHA-256 persisted in SQLite (`attachments.sha256`, `events.payload_blob_sha256`, `checkpoints.visual_manifest_sha256`, `checkpoints.evidence_blob_hashes_json`, `flow_nodes.visual_manifest_sha256`, `prompt_queue.attachment_hashes`, `sessions.frozen_prefix_sha256`) MUST be **bare 64-character lowercase hex** (`^[0-9a-f]{64}$`). `NormalizeSHA256Hex(raw string)` strips `"sha256:"` / `"cas:sha256:"` prefixes strictly at external JSON/API boundaries (`evidence.json` `before_blob`/`after_blob`/`diff_blob`/`metrics_blob`) before DB storage, guaranteeing `json_each` GC joins never miss live Visual Evidence blobs!
- **`blobs.Store.Put`**: streams uncompressed `crypto/sha256`; compresses payloads `> 16384` bytes with `zstd` (`compression = "zstd"`, `.zst` suffix) except pre-compressed rasters (`image/png`, `image/jpeg`, `image/webp`); writes `<blobs_dir>/tmp/upload-<ulid>`, `Sync()`, and publishes to `<blobs_dir>/sha256/<hex[:2]>/<hex>.<ext>` via atomic `os.Link` + `os.Remove` (portable `RENAME_NOREPLACE` no-overwrite semantics), followed by `INSERT INTO attachments ... ON CONFLICT(sha256) DO NOTHING`.
- **`GCUnreferencedBlobs(ctx, nowUnix, graceSec)`**: deletes `attachments` older than `14 days` (`1209600s`) whose bare 64-hex `sha256` is absent from `events.payload_blob_sha256`, `checkpoints.visual_manifest_sha256`, `json_each(checkpoints.evidence_blob_hashes_json)`, `flow_nodes.visual_manifest_sha256`, and `json_each(prompt_queue.attachment_hashes)`, then unlinks the files on disk.

---

## 4. Hardened Policy Broker, Edit Engine & Built-in `ace` MCP Server (`internal/policy`, `internal/edit`, `internal/mcp`)

### 4.1 Hardened Policy Broker (`internal/policy`)

1. **Deterministic Shell Lexer (`LexShell`)**:
   - Single-pass byte state machine (`StateNormal`, `StateSingleQuote`, `StateDoubleQuote`, `StateEscape`, `StateDoubleQuoteEscape`) rejecting `\x00`, control bytes (`< 0x20` except `\t`, `\n`), unclosed quotes, and trailing `\`.
   - Emits `TokWord`, `TokOperator` (`;`, `&&`, `||`, `|`, `&`, `>`, `>>`, `<`, `<<`, `<<<`, `\n`), `TokExpansion` (`$(`, `` ` ``, `${`, `<(`, `>(`, bare `$VAR` where `$` precedes `[A-Za-z_0-9@*?#!-]`, and ANSI-C `$'...'` — **in both `StateNormal` and `StateDoubleQuote`**, while keeping `$USER $(id)` inside `StateSingleQuote` `'...'` as literal `TokWord`!), and `TokSubshell` (`(`, `)`).
2. **Default-Deny Allowlist `ValidateReadOnlyProbe(sessionCtx, cmd) (resolvedArgv []string, err error)`**:
   - Executed **twice**: Check #1 inside `ace_request_handoff` before inserting `handoff_cards`, and Check #2 inside `POST /api/v1/sessions/{id}/handoff-reply` **before** the SQLite CAS transition.
   - **Step A (Zero Shell Metacharacters / Env Assignments)**: Rejects empty strings, any `TokOperator`, `TokExpansion`, or `TokSubshell`, and any leading `KEY=VALUE` environment assignment (`LD_PRELOAD=...`, `PATH=...`, `GIT_SSH_COMMAND=...`).
   - **Step B (Hard-Banned Binaries — Never Overridable)**:
     Unconditionally denies shells, wrappers, schedulers, privilege escalators, remote/archive tools, DB CLIs, package builders, interpreters, and mutators:
     `sh`, `bash`, `zsh`, `dash`, `fish`, `ksh`, `csh`, `tcsh`, `eval`, `exec`, `source`, `.`, `env`, `timeout`, `nice`, `ionice`, `nohup`, `stdbuf`, `setsid`, `chrt`, `taskset`, `xargs`, `parallel`, `watch`, `sudo`, `su`, `pkexec`, `doas`, `run0`, `nsenter`, `unshare`, `chroot`, `ssh`, `scp`, `sftp`, `rsync`, `tar`, `zip`, `unzip`, `gzip`, `zstd`, `sqlite3`, `psql`, `mysql`, `nix`, `nix-shell`, `nix-build`, `nixos-rebuild`, `python*`, `node`, `deno`, `bun`, `perl`, `ruby`, `php`, `lua`, `awk`, `gawk`, `mawk`, `nawk`, `sed`, `patch`, `rm`, `rmdir`, `unlink`, `mv`, `cp`, `install`, `ln`, `dd`, `mkfs*`, `fdisk`, `mount`, `umount`, `chmod`, `chown`, `chgrp`, `truncate`, `fallocate`, `tee`, `kill`, `pkill`, `killall`, `reboot`, `shutdown`, `poweroff`.
   - **Step C (Default-Deny Binary & Subcommand/Flag Allowlist)**:
     - Rejects ANY `/` in input `argv[0]` (both relative `./evil.sh` and absolute `/bin/sh` or `/usr/bin/stat` — probe commands MUST pass a bare binary name resolved exclusively via `exec.LookPath`, matching `FuzzPolicyProbeCommand` oracle F2).
     - **ONLY** the following binaries pass:
       1. `systemctl`: global flags restricted to `--user`, `--system`, `--no-pager`, `--plain`, `--quiet`, `-q` (rejects `-H`/`--host`/`-M`/`--machine`); first non-flag subcommand MUST be in `{"is-active", "is-enabled", "is-failed", "status", "show", "list-units", "list-timers"}`.
       2. `git`: rejects global flags `-c`, `--config-env`, `-C`, `--git-dir`, `--work-tree`, `--exec-path`; `argv[1]` MUST be in `{"status", "rev-parse", "diff", "log", "show", "ls-files"}`; rejects `--output`, `--output=*`, `--ext-diff`, `--textconv`.
       3. `stat`, `ls`, `head`, `tail`, `cat`, `wc`, `file`, `uname`, `id`, `whoami`, `hostname`, `pwd`, `realpath`, `readlink`, `pgrep`, `ps`, `df`, `du`, `free`, `uptime`.
       4. `grep`, `rg`: rejects `--pre`, `--pre-glob`.
       5. `find`: rejects `-exec`, `-execdir`, `-ok`, `-okdir`, `-delete`, `-fls`, `-fprint`, `-fprint0`, `-fprintf`.
       6. `curl`: allows ONLY `http://` or `https://` URLs with `GET`/`HEAD`; rejects `file://`, `--unix-socket`, `-K`/`--config`, `-o`/`--output*`, `-O`/`--remote-name*`, `-D`, `-c`, `-T`, `-d`/`--data*`, `-F`/`--form*`, `--json`, and `-X`/`--request` outside `GET`/`HEAD`.
       7. `fastboot`: `argv[1]` MUST be `"devices"` or `"getvar"`.
       8. Configured `approvals.allow_probe_commands` rules (`Binary` not in Hard-Banned list, `argv[1]` in `AllowedSubcommands`, no arg matching `DeniedFlags` or `-o`/`--output*`).
       - Everything else returns **`ErrPolicyDenied`**!
   - **Step D (Full Argument & `--flag=PATH` Symlink Canonicalization)**:
     - For every `arg` in `argv[1:]`, inspects `arg` AND any `VALUE` after `=` in `-f=VALUE` / `--flag=VALUE`.
     - Resolves `ResolveCanonicalPath(sessionCtx.WorktreePath, candidate)` not only for path-like strings (`/`, `~`, `.`) **but also for bare relative filenames** (`cat innocent_link` or `cat secret.age` in `WorktreePath`), rejecting any resolved path matching `approvals.deny` via `glob.MatchGlobstar`, OR matching `**/.git/config`, `**/.git/hooks/**`, or the daemon's own config/DB directories (`cfg.ConfigDir`, `filepath.Join(cfg.DataDir, "db")`).
   - **Step E (Direct Non-Shell Execution Contract)**:
     - Validated probes MUST be executed via `exec.CommandContext(ctx, resolvedArgv[0], resolvedArgv[1:]...)` — **NEVER** `/bin/sh -c`!
3. **Symlink-Safe Path & Scratch/Worktree Boundary Checker (`CheckPathAccess`)**:
   - `ResolveCanonicalPath(baseDir, rawPath)` expands `~`, joins relative paths against `baseDir`, walks upward to the deepest existing ancestor via `os.Lstat`, runs `filepath.EvalSymlinks(existingAncestor)`, and re-attaches remaining non-existent leaf segments (`filepath.Clean`). Thus writing `/worktree/evil_link/new_key` where `evil_link -> ~/.ssh` resolves to `/home/u/.ssh/new_key` and is **blocked**!
   - Enforces `approvals.deny` (`glob.MatchGlobstar`), 3-Strike lock (`ConsecutiveGateFailures >= 3` $\to$ `ErrEditHardLocked`), replan pause (`ReplanRequired` $\to$ `ErrReplanRequired`), Read-Only mode (`ask_plan` / `read_only` $\to$ `ErrReadOnlyMode`), Projectless boundary (`PrimaryProjectID == nil` $\to$ writes strictly inside `canonical(scratch/<session_id>)`, else `ErrOutsideScratchBoundary`), and Project worktree boundary (writes strictly inside `canonical(worktreePath)` excluding `.git/hooks/**` and `.git/config`).
4. **Shell Command Guard (`CheckShellCommand`)**:
   - Blocks `git push --force` / `-f`, `sudo`/`su`/`pkexec`, host-destructive commands, and any argument resolving into `approvals.deny`.
   - When `block_shell_file_mutation` (or `ask_plan` / `read_only` / 3-Strike lock) is active, rejects redirections (`>`, `>>`, `<<`), `tee`, `sed -i`/`--in-place`, `perl -i`/`-pi`, `awk -i inplace`, `patch`, `git apply`, `rm`, `mv`, `cp`, `truncate`, `dd`, and inline script file writes (`python* -c`, `node -e`, `ruby -e` containing mutation primitives).

### 4.2 Edit Engine (`internal/edit`)

Pure Layer 1 package (zero dependency on `internal/policy`; accepts `type PathAuthorizer func(relOrAbsPath string) error`; sentinel errors `ErrEditExceedsLineLimit`, `ErrInvalidEdit`, `ErrStaleHashline`, `ErrAmbiguousMatch`, `ErrNoFuzzyMatch`, `ErrReadOnlyEditRejected`). Validates `max(deletedLines, insertedLines) <= maxSingleEditLines` (`ErrEditExceedsLineLimit`), preserves trailing newline style and file mode (`0755`), and writes atomically via same-dir temp file + `fsync` + `os.Rename`:

1. **`hashline` (16-bit 4-hex `line:hash4`, e.g. `11:a3f4`)**:
   - Aligned 100% with `spec.md` §6.3: `Hash4(line string) string` computes `sum := sha256.Sum256([]byte(strings.TrimSpace(line)))` and returns `fmt.Sprintf("%04x", binary.BigEndian.Uint16(sum[:2]))`.
   - `FormatHashlines` renders `<1-based line>:<hash4>| <raw line>`.
   - `ApplyHashline(content, startRef, endRef, replacement)` verifies both `start_ref` (`"11:a3f4"`) and `end_ref` (`"19:f40b"`); on mismatch returns `ErrStaleHashline` with refreshed `±3` line `line:hash4| ` context without touching disk.
2. **`fuzzy_4stage`** *(Note: matches `spec.md` §6.3's 4-stage pipeline including Stage 3 Relative-IndentNormalized as a strict superset handling uniform block re-indentation before fuzzy anchoring)*:
   - **Stage 1 (Exact)**: unique match replaces; `> 1` occurrences immediately returns `ErrAmbiguousMatch`.
   - **Stage 2 (Line-Trimmed)**: `strings.TrimSpace` window match (`> 1` $\to$ `ErrAmbiguousMatch`); re-indents `newText` by first non-empty line delta.
   - **Stage 3 (Relative-IndentNormalized)**: strips minimum common leading whitespace from `oldLines` and each candidate window (`> 1` $\to$ `ErrAmbiguousMatch`); applies candidate window's base indent to dedented `newText`.
   - **Stage 4 (Block-Anchor + Rune Levenshtein `>= 0.85`)**: requires `len(oldLines) >= 2`, exact trimmed first & last anchor lines, and mean normalized interior rune similarity `>= 0.85` (`0` hits $\to$ `ErrNoFuzzyMatch`, `> 1` hits $\to$ `ErrAmbiguousMatch`, `1` hit $\to$ re-indented replace).
3. **`v4a_apply_patch`**: parses `*** Begin Patch` ... `*** End Patch` (`Add File`, `Update File`, `Delete File`, `@@` hunks), invokes injected `PathAuthorizer(path)` and line-cap check on every file before committing all touched files transactionally.
4. **`read_only`**: unconditionally returns `ErrReadOnlyEditRejected`.

### 4.3 Built-in `ace` MCP Server & Unix Socket IPC (`internal/mcp`)

- **Transport & Subprocess IPC**:
  - ACP workers spawn the built-in MCP server named **`"ace"`** as stdio command `ace-lab ctl mcp-stdio --session <id>`.
  - Daemon listens on Unix domain socket **`<runtime_dir>/ipc.sock`** created with mode **`0600`** inside `0700` `<runtime_dir>` (verifying `len(sockPath) <= 104` for `SUN_LEN` safety).
  - `mcp-stdio` authenticates to the daemon over `ipc.sock` (`POST http://unix/internal/ipc/mcp`) using environment variables `ACE_LAB_IPC_SOCK`, `ACE_LAB_IPC_TOKEN` (256-bit `crypto/rand` hex capability token), `ACE_LAB_SESSION_ID`, and `ACE_LAB_STEER_DIR`.
- **Lexicographically Sorted Tool Schemas**:
  - `minimal` preset (5 tools): **`ace_edit`**, **`ace_exec`**, **`ace_read`**, **`ace_request_handoff`**, **`ace_shell`** (`ace_edit` omitted when `edit_strategy.mode == "read_only"`).
  - `standard` preset (6 tools): **`ace_edit`**, **`ace_exec`**, **`ace_fact_append`**, **`ace_read`**, **`ace_request_handoff`**, **`ace_shell`**.
- **Tool Contracts**:
  - `ace_read`: `CheckPathAccess(..., AccessRead)` $\to$ returns UTF-8 text (prefixed with `line:hash4| ` when `mode == "hashline"`).
  - `ace_edit`: checks `require_plan_above_files` and `replanRequired` (`isError: true` guiding `<plan>` output if missing), delegates path authorization via `PathAuthorizer` $\to$ `CheckPathAccess(..., AccessWrite)`, runs `internal/edit`.
  - `ace_shell`: checks `CheckShellCommand`, runs in `session.WorktreePath` (`Setpgid: true`, 30s timeout).
  - `ace_exec`: calls `ExecSubmitter.SubmitOrRun` (`cmd`, `backend`, `lock_class`), returning synchronous output or `{status: "detached_queued"|"detached_running", job_id}` on auto-detach.
  - `ace_request_handoff`: validates `title` ($\le 120$ runes), `reason`, `2 <= len(quick_replies) <= 4`, unique reply `id`, `1 <= runeCount(label) <= 18`, `intent`, `action_mode`, restricts `run_verify_probe: true` strictly to `intent == "confirm" && action_mode == "send"`, auto-computes `commands[i].risk_badge`, runs **Policy Broker Check #1** (`ValidateReadOnlyProbe`) returning non-fatal `isError: true` on violation, inserts `handoff_cards` (`pending`), and publishes via `EventPublisher`.
  - `ace_fact_append`: rejected on Projectless sessions; runs `knowledge.LintFactEntry`, appends under `## Verified Facts (Auto-Appended)` in `<worktree>/.ace/facts.md`, and commits under `gitlock.WithWorktreeLock` + `gitlock.WithRepoRefLock`.
  - `ace_settings_get` / `ace_settings_update`: workspace-admin tools reading and patching persisted `UserSettings` (including `flow_session_retention_hours`, `flow_node_retention_hours`, `flow_node_auto_dismiss_hours`, and `session_auto_archive_hours`, plus `reset: true`), delegating to the exact same validation and `app_settings` persistence pipeline as `PATCH /api/v1/settings`.
- **Immediate Truncation & `> 16 KiB` CAS Spill**: Every MCP tool result `> 16384` bytes spills full UTF-8 to `blobs.Store` (bare 64-hex stored in `events.payload_blob_sha256`) and truncates to `tool_output_max_lines` (`head maxL/2` + `[Truncated <N> lines (<B> bytes); full output stored in cas:sha256:<hex>]` + `tail`).

---

## 5. ACP Wire Protocol, `--add-dir` Hooks, Middleware, PGID Hygiene & QuotaGuard (`internal/acp`, `internal/quota`, `cmd/ace-fake-acp`)

### 5.1 Real ACP JSON-RPC 2.0 Wire Format (`internal/acp`)

`internal/acp.Worker` speaks newline-delimited JSON-RPC 2.0 over subprocess `stdin`/`stdout` matching real `agy acp` / `opencode acp` wire schemas (zero fictional `session/close` RPC):

1. **`initialize` (Request)**:
   - Params: `{"protocolVersion": 1, "clientCapabilities": {}, "clientInfo": {"name": "ace-lab", "version": "0.1.0"}}`.
   - Parses `result.agentCapabilities._meta.antigravity.systemPrompt.append` and `result.agentCapabilities.promptCapabilities.{image, audio, embeddedContext}`.
2. **`session/new` & `session/load` (Request)**:
   - `mcpServers` is serialized in **stdio command format** (never HTTP URLs), sorted lexicographically by `name`, with `env` serialized as a deterministic **`[{name, value}]` array** sorted by `name`:
     ```json
     {
       "cwd": "/abs/worktree_or_scratch",
       "mcpServers": [
         {
           "name": "ace",
           "command": "/abs/path/to/ace-lab",
           "args": ["ctl", "mcp-stdio", "--session", "<ace_session_id>"],
           "env": [
             { "name": "ACE_LAB_IPC_SOCK", "value": "<runtime_dir>/ipc.sock" },
             { "name": "ACE_LAB_IPC_TOKEN", "value": "<token>" },
             { "name": "ACE_LAB_SESSION_ID", "value": "<ace_session_id>" },
             { "name": "ACE_LAB_STEER_DIR", "value": "<runtime_dir>/steer" }
           ]
         }
       ],
       "_meta": {
         "antigravity": { "systemPrompt": { "append": "<Frozen Static Prefix>" } }
       }
     }
     ```
   - `session/load` includes `"sessionId": "<acp_session_id>"`. Response `"sessionId"` is saved in `sessions.acp_session_ref`, and `frozen_prefix_sha256` (bare 64-hex SHA-256 of `staticPrefix + "\x00" + canonicalToolAndServerNamesJSON`) is saved in `sessions.frozen_prefix_sha256`.
3. **`session/fork` (Request)**:
   - Params: `{"sessionId": "<parent_acp_sid>", "cwd": "<worktree>", "mcpServers": [...]}` (both `cwd` and `mcpServers` mandatory). Used for same-model Read-Only subtasks (`edit_strategy = "read_only"` enforced by Policy Broker); `reviewer` sessions NEVER use `session/fork` and always run a fresh `session/new`.
4. **`session/prompt` (Request)**:
   - Params: `{"sessionId": "<acp_sid>", "prompt": [{"type": "text", "text": "..."}, {"type": "image", "data": "<base64>", "mimeType": "image/png"}]}` (content-block array; `image` blocks also carry downscaled PNG/JPEGs for Stage B3 `VLMInspector`).
5. **`session/cancel` (JSON-RPC Notification — NO `id` field!)**:
   - Wire frame: `{"jsonrpc": "2.0", "method": "session/cancel", "params": {"sessionId": "<acp_sid>"}}`.
6. **Engine $\to$ Client Callbacks**:
   - `session/update` (Notification): streaming text deltas, tool metadata, reasoning audit metadata.
   - `session/request_permission` (Request): replies `{"outcome": {"outcome": "selected", "optionId": "<chosen_option_id>"}}`.
   - `session/questions` (Request): replies `{"answers": {"<qid>": "<answer>"}}`.

### 5.2 Append-Only `<system-state-delta>`, `Unattended` Ledger, `Middleware` & Error-Fingerprint Replan

1. **Append-Only `<system-state-delta>` & `<reanchor>`**:
   - After `session/new`, system instructions and `mcpServers` never mutate. Mode switches (`ask_plan` $\leftrightarrow$ `act`), newly matched `paths:` Tier 1 rules, Tier 2 skills (capped at `max_active_skills`), 3-Strike unlock guidance, `code_only` rewind notices, and Projectless promotions append `<system-state-delta>...</system-state-delta>` (`events.kind = 'state_delta'`) + expanded `<reanchor>...</reanchor>` to the outgoing `session/prompt` text block.
2. **`Unattended` Mode & `autonomous_decisions_json` Contract**:
   - Enabling `unattended_mode = true` injects `<system-state-delta mode="unattended">`: for reversible, non-destructive ambiguities, proceed without halting and emit `<autonomous-decision>{"topic":"...","decision":"...","rationale":"...","impact":"low|medium"}</autonomous-decision>` (or auto-select safe defaults on `session/questions`); privileged/destructive/2FA boundaries MUST still call `ace_request_handoff`.
   - Turn completion parses and validates all `<autonomous-decision>` blocks into `checkpoints.autonomous_decisions_json` (`[{"topic":...,"decision":...,"rationale":...,"impact":...}]`) and includes them in the completion event payload so the SPA renders the `🌙 Unattended` decision list + `[↺ Rewind]` header.
3. **`workflow_policy.middleware` Interface**:
   ```go
   type Middleware interface {
       ID() string
       PrePrompt(ctx context.Context, mctx MiddlewareContext, prompt string) (string, error)
       PostResponse(ctx context.Context, mctx MiddlewareContext, response string) (string, error)
   }
   ```
   - `DaemonConfig.Middleware` instantiates `http_json` (`POST` `{session_id, stage, text}` $\to$ `{text}`) and `command_stdio` adapters. Only middlewares listed in `profile.WorkflowPolicy.Middleware` execute around user text (`PrePrompt`) and final assistant summary (`PostResponse`); `fast` profiles with `middleware = []` incur zero middleware calls.
4. **`max_same_error_before_replan` Deterministic Error-Fingerprint Normalization**:
   - `NormalizeErrorFingerprint(raw string, pathsToStrip ...string) string`: takes first 4 KiB, strips ANSI escapes, normalizes ISO-8601 timestamps $\to$ `<TS>`, hex addresses/hashes (`0x[0-9a-f]+`, `\b[0-9a-f]{12,64}\b`) $\to$ `<HEX>`, `:line(:col)` / `line N` $\to$ `:<LINE>`, and worktree/runtime paths $\to$ `<PATH>`, collapses whitespace, lowercases, and returns `hex.EncodeToString(sha256[:8])` (16 hex chars).
   - When the same fingerprint repeats `>= profile.WorkflowPolicy.MaxSameErrorBeforeReplan` consecutively, Policy Broker sets `replanRequired = true` (pausing `ace_edit` until a new `<plan>` is emitted) and injects `<system-state-delta>Identical error fingerprint <fp> repeated <N> times. Output a revised <plan> with a new root-cause hypothesis before editing.</system-state-delta>`.

### 5.3 `--add-dir` `.agents/hooks.json`, Sidecar-Locked `PreInvocation` Steer & 1-Retry Recovery

1. **Zero-Worktree-Pollution `--add-dir` Hooks**:
   - When `engine.SupportsPreToolUseHook || engine.SupportsMidTurnSteer`, `ace-lab` writes **`<runtime_dir>/add-dirs/<ace_session_id>/.agents/hooks.json`** (`0600`), passes `--add-dir <runtime_dir>/add-dirs/<ace_session_id>` to the ACP subprocess (**zero** files written into the git worktree), AND injects `ACE_LAB_IPC_SOCK`, `ACE_LAB_IPC_TOKEN`, `ACE_LAB_SESSION_ID`, and `ACE_LAB_STEER_DIR` into the **ACP worker subprocess's own `cmd.Env`** (in addition to `mcpServers[0].env`) so hooks launched directly by the ACP engine inherit them:
     - `PreToolUse` $\to$ `ace-lab ctl pre-tool-use-hook`: queries `<runtime_dir>/ipc.sock` (`/internal/ipc/pre-tool-use`) and outputs `{"decision":"allow"}` or `{"decision":"deny","reason":"Use MCP ace_shell / ace_exec / ace_edit."}` on `stdout`, preventing fatal `native_shell_deny_fatal` aborts.
     - `PreInvocation` $\to$ `ace-lab ctl pre-invocation-hook`: reads `{"conversationId":"<acp_session_id>"}` from `stdin` for mid-turn steer injection.
2. **Race-Free Mid-Turn Steer Keyed by `acp_session_id` (`.queue` + Separate `.queue.lock`)**:
   - Because `PreInvocation` receives only `conversationId` (`acp_session_id`), steer queues live at **`<runtime_dir>/steer/<safe_acp_sid>.queue`** (`safe_acp_sid` sanitizes non-`[A-Za-z0-9._-]` bytes) and synchronize via `syscall.Flock(lockFd, syscall.LOCK_EX)` on a **separate persistent lockfile `<runtime_dir>/steer/<safe_acp_sid>.queue.lock`** (eliminating the `flock` + `unlink` inode race!).
   - Producer (`delivery == "steer"` while `running` and `acp_session_ref != ""` and `SupportsMidTurnSteer`): acquires `LOCK_EX` on `.queue.lock`, appends `{"text":"..."}\n` to `.queue`, `Sync()`, unlocks. (If `!SupportsMidTurnSteer` or `acp_session_ref == ""`, stores in `prompt_queue` with `mode = "queue"` for automatic next-turn dequeue.)
   - Consumer (`ace-lab ctl pre-invocation-hook`): acquires `LOCK_EX` on `.queue.lock`, reads all `{"text":"..."}` lines from `.queue`, unlinks `.queue` while holding `.queue.lock`, releases `LOCK_EX`, and writes `{"injectSteps":[{"systemMessage":{"systemMessage":"[User mid-turn steer]: <text>"}}],"terminationBehavior":""}` to `stdout` (or `{}` if no steer queued).
3. **1-Retry Crash/Empty-`SUCCESS` Recovery**:
   - On JSON-RPC `-32603`, inline upstream API error poison, or empty `SUCCESS` (0 assistant text & 0 tool calls), `ace-lab` reaps the poisoned worker PGID, preserves worktree edits, builds Stage 1 pruned history (`turns < currentTurn - prune_after_turns` replace `> 20`-line tool outputs with `[Pruned Turn K: N lines, cas:sha256:<hex>; head/tail 10 lines]`) + `git status --short` / `git diff --stat`, and retries **at most once** in a fresh `session/new` (`2nd` failure $\to$ `attention_state = "errored"`).

### 5.4 Cross-Platform PGID Hygiene (`KillWorkerGroup` $\le 2.0\text{s}$), `stderr` Ring & 3-Phase Shutdown

- **Build-Tagged `SysProcAttr` (Linux + macOS Portability)**:
  - `internal/acp/pgid_linux.go` (`//go:build linux`): `&syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}`
  - `internal/acp/pgid_other.go` (`//go:build !linux`): `&syscall.SysProcAttr{Setpgid: true}`
- **64 KiB `stderr` Drain & Activity Watchdog**: Dedicated goroutine drains child `stderr` into a 64 KiB ring buffer; watchdog resets `activity_timeout` (180s) on every ACP frame or MCP heartbeat.
- **`KillWorkerGroup` ($\le 2.0\text{s}$ Budget, Inside `2.5s` SLA)**:
  1. Under `sync.Once`, best-effort writes `session/cancel` JSON-RPC Notification (no `id`) with a **`200ms` deadline** and closes `stdin`.
  2. Sends `syscall.Kill(-pgid, syscall.SIGTERM)`.
  3. Waits on `waitDone` up to **`1.8s`** (`Clock.After(1800 * time.Millisecond)`); on timeout escalates to `syscall.Kill(-pgid, syscall.SIGKILL)` and awaits `<-waitDone`. Total teardown is bounded to **`<= 2.0s`**, leaving zero orphan grandchildren (`syscall.ESRCH`).
- **Leader Lock, LRU Reaper & 3-Phase Graceful Shutdown**:
  - Acquires `LOCK_EX|LOCK_NB` on `<runtime_dir>/leader.lock`. Evicts idle (`> idle_ttl_sec`) or LRU warm workers (`>= max_warm_workers`).
  - On `SIGTERM`/`SIGINT`: Phase 1 stops dequeuing, broadcasts WS `{"type":"reconnect_hint","retry_ms":1500}`, waits up to `grace_seconds` (`30s`); Phase 2 writes shadow git checkpoints, preserves `prompt_queue`, and runs parallel `KillWorkerGroup` ($\le 2.0\text{s}$) + offload lease `DELETE`; Phase 3 closes HTTP/WS/IPC listeners and SQLite pools cleanly inside `TimeoutStopSec=40s`.

### 5.5 `QuotaGuard` & Real Nested `agy usage --json` Parser (`internal/quota`)

```go
type agyUsageResponse struct {
    Command *struct {
        Data struct {
            Groups []struct {
                Name    string `json:"name"`
                Buckets []struct {
                    Window            string  `json:"window"`             // e.g. "5h", "weekly"
                    RemainingFraction float64 `json:"remaining_fraction"` // 0.0..1.0+
                } `json:"buckets"`
            } `json:"groups"`
        } `json:"data"`
    } `json:"command"`
    Buckets map[string]float64 `json:"buckets"` // pre-normalized flat test fallback
}
```

- `ValidateAndNormalizeRatio(raw, minRatio float64)`: rejects `NaN`, `±Inf`, or `< 0.0` (`ErrInvalidQuotaRatio`); clamps `> 1.0` to `1.0`; hard-stops on **`raw <= minRatio`** (inclusive `<= 0.05` $\to$ `ErrQuotaExhausted`).
- `ParseQuotaProbeJSON(data []byte, groupMap map[string]string, minRatio float64)`:
  - When `command.data.groups` is present: maps group names via `groupMap` (`"Gemini Models"` $\to$ `"agy:gemini"`, `"Claude and GPT models"` $\to$ `"agy:claude"`), validates every window bucket (`5h`, `weekly`, etc.), and computes the **minimum `remaining_fraction` across all buckets in that group** (empty `buckets` $\to$ `ErrInvalidQuotaRatio`). If *either* `5h` or `weekly` is `<= 0.05`, the bucket hard-stops!
  - Also accepts pre-normalized `{"buckets":{"agy:gemini":0.8}}` or flat `{"agy:gemini":0.8}` JSON for generic/test probes, running every value through `ValidateAndNormalizeRatio`.
- `CommandQuotaGuard.CheckBeforeTurn(ctx, engineID, modelID)` matches `engineSpec.QuotaBucket` or `cfg.Quota.BucketModelGlobs` (`glob.MatchGlobstar`) and blocks turn start on `ErrQuotaExhausted` / `ErrInvalidQuotaRatio` without ever silently downgrading models.

### 5.6 `cmd/ace-fake-acp` Real-Protocol & Hook-Executing Test Subprocess

Standalone Go binary speaking the exact §5.1 wire schema and executing `--add-dir` `.agents/hooks.json`:
- Spawns stdio `mcpServers` entries with `{name, value}` env pairs so `[FAKE:CALL_MCP:<tool>:<json_args>]` exercises `ace-lab ctl mcp-stdio` $\to$ `ipc.sock` $\to$ `internal/mcp`.
- `[FAKE:WAIT_STEER]`: immediately emits `session/update` readiness frame **`{"kind":"fake_ready","ready":"wait_steer"}`**, then invokes the `.agents/hooks.json` `PreInvocation` command passing `{"conversationId":"<acp_sid>"}` on `stdin` until `injectSteps[0].systemMessage.systemMessage` arrives, echoing the injected steer text in `session/update`.
- `[FAKE:SPAWN_GRANDCHILD_SLEEP:<pidfile>]` and `[FAKE:SPAWN_SIGIGN_GRANDCHILD:<pidfile>]`: spawns child (and for `SIGIGN`, grandchild + great-grandchild after registering `signal.Ignore(syscall.SIGTERM)`), flushes PID(s) with `fsync` to `<pidfile>`, and emits `session/update` **`{"kind":"fake_ready","ready":"grandchild_armed"}`** for zero-sleep PGID `SIGTERM` / `SIGKILL` escalation tests.
- `[FAKE:HANG_STDOUT:<pidfile>]` (writes PID, emits `{"kind":"fake_ready","ready":"hang_stdout"}`, then blocks silently until killed by Activity Watchdog), `[FAKE:HEARTBEAT_STREAM]` (streams periodic `session/update` heartbeats), `[FAKE:STDERR_FLOOD_256K]` (writes 262,144 bytes to `stderr` before returning JSON-RPC result), `[FAKE:MID_JSON_EXIT_137]` (dirties worktree file, writes truncated JSON without `\n`, exits `137`), `[FAKE:INLINE_API_ERROR_ONCE]`, `[FAKE:PRE_TOOL_NATIVE_SHELL]` (runs `.agents/hooks.json` `PreToolUse` command and honors `{"decision":"deny"}`), `[FAKE:ERROR_-32603_ONCE]`, `[FAKE:EMPTY_SUCCESS_ONCE]`.

---

## 6. Execution Backends, Flow DAG, Tier 4 Gate, Visual Evidence & Knowledge (`internal/gate`, `internal/flow`, `internal/visual`, `internal/ship`, `internal/knowledge`)

### 6.1 `LocalExecutor` & Real `HttpOffloadBroker` (`strata-wake` + `offload` CLI) (`internal/gate`)

1. **`LocalExecutor` (3 Isolated Semaphore Classes, 0 ACP Slots Held)**:
   - `lightSem` (cap `4`), `heavySem` (cap `1`), and per-device `deviceSems["device:<name>"]` (cap `1`). Acquiring `heavySem` never blocks `lightSem` or unrelated devices.
   - Auto-detach timers (`Clock`-driven): `queue_wait_timeout_s` (`60s` $\to$ `detached_queued`) and `sync_exec_timeout_s` (`180s` $\to$ `detached_running`) transition interactive sessions to `waiting_exec`, release the ACP worker slot, and resume via `EventBus` on job completion; `activity_timeout_s` (`180s` silent hang) kills the job PGID.
2. **`HttpOffloadBroker` (Exact Real `strata-wake` Lease API + `offload` Subprocess)**:
   - **Broker HTTP Contract** (`cfg.Execution.OffloadBrokerURL` manages WoL & leases ONLY):
     1. **`POST /v1/leases`** with JSON body:
        `{"lease_id": "<ulid>", "kind": "flow"|"offload", "owner": "ace-lab:<id>", "ttl_sec": 120, "wake": true, "metadata": {...}}` (`ttl_sec = cfg.Execution.OffloadLeaseTTLSec`, default `120`).
        - **`423 Locked`** (`PAUSED_BY_HUMAN`): immediately returns `ExecOutcome{Status: ExecStatusInfraError}` (`block_no_strike`, `0` strikes added!).
        - **`503 Service Unavailable`**: if body/code indicates `DRAINING_HUMAN` or `DRAINING_AUTO`, returns `ExecStatusInfraError` immediately; if `HOST_OFFLINE` (waking via WoL), polls **`GET /v1/status`** and retries `POST /v1/leases` via injectable `Clock`/`PollInterval` up to `offload_wol_grace_s` (`600s`), returning `ExecStatusInfraError` if grace expires.
     2. **Background Lease Heartbeat**: spawns a goroutine ticking at **`ttl_sec / 3`** (`40s` for `120s` TTL) sending **`POST /v1/leases/{url.PathEscape(leaseID)}/heartbeat`** with body `{"ttl_sec": 120}`.
     3. **Guaranteed Lease Release**: `defer`s **`DELETE /v1/leases/{url.PathEscape(leaseID)}`** (using a fresh `5s` cleanup context) on job exit, error, `StopSession` ($\le 500\text{ms}$), or daemon shutdown.
   - **Remote Command Execution (`offload_command`)**:
     - While the lease is active, tokenizes `cfg.Execution.OffloadCommand` (default `"offload run"`) and spawns `exec.CommandContext` directly with `append(baseArgv, "--", "sh", "-lc", req.Cmd)` (`Setpgid: true`), streaming stdout/stderr to the activity watchdog.
     - **Exit Code Classification**:
       - `0`: `ExecStatusPassed`.
       - **`75`** (broker paused/draining/busy), **`78`** (remote host offline), **`255`** (SSH transport failure): **ALL** classified as **`ExecStatusInfraError`** (`infra_error` / `block_no_strike` $\to$ blocks completion with **`0` increment** on `consecutive_gate_failures`).
       - `2` (usage error) or other non-zero exit codes: `ExecStatusFailed` (code/gate failure).

### 6.2 `FlowEngine` Multi-Wave DAG Scheduler (`internal/flow`)

- Validates acyclic graph on `POST /api/v1/flows` via Kahn's algorithm (`ErrFlowCycleDetected` $\to$ `422`) and assigns topological `wave_index`.
- **`agent` vs `exec` Zero-ACP Split**: `agent` nodes allocate `$XDG_DATA_HOME/ace-lab/worktrees/<project>/<run_id>-<node_id>`, run the ACP turn, checkpoint, and **immediately release the ACP worker** before `exec` nodes run on `ExecutionBackend` (`0` ACP workers occupied). Failed `exec` nodes (`consecutive_gate_failures < 3`) spawn/activate a repair `agent` node carrying the error excerpt and strike count.
- **2-Zone `NOW` Layout, `completed_order` & `resolution_state` Sync**:
  - Assigns monotonic `completed_order` on `done` and supports the strict 2-zone `NOW` graph classification: **Zone 0** (left of `NOW` on desktop / above `NOW` on mobile) holds finished/terminal nodes (`done`, `canceled`/`cancelled`, `skipped`, **`failed`**, **`infra_error`** regardless of `resolution_state`) plus blocked `queued`/`pending` downstream nodes whose upstream branch is dead (preserving `select` branch viability: a `select` branch is dead only when all of its parents are dead); **Zone 1** (right of `NOW` on desktop / below `NOW` on mobile) holds genuinely active/upcoming nodes (`running` and unblocked `queued`/`pending`) plus forward topological closure from Zone 1 so every edge strictly satisfies `s.zone <= d.zone` (zero right-to-left inversions across `NOW`).
  - Transitions `resolution_state` from `unresolved` $\to$ `superseded` (on green retry), `acked` (`POST .../ack`), or `auto_dismissed` (parent run `completed`, or configurable `flow_node_auto_dismiss_hours` elapsed via `SweepExpiredNodesWithTTL(ctx, autoDismissSec)` — default `24h`, range `1..720h` — **without overwriting `updated_at`**), atomically setting `outbox_notifications.resolved_at` for `'flow_node:' || node_id` and calling `NotificationSink.Resolve`.
- **Configurable Node & Ghost-Run Purge (`PurgeExpiredNodesWithTTL`)**:
  - `PurgeExpiredNodesWithTTL(ctx, retentionSec)` (default `168h` / 7d, configurable via `flow_node_retention_hours` `1..2160h`) deletes inactive `flow_nodes` and resulting 0-node ghost `flow_runs` whose parent run is not `queued`/`running` (and not active in-memory), removes orphaned managed worktrees/branches, and resolves matching `outbox_notifications`.

### 6.3 Tier 4 `GateRunner`, 3-Stage `VisualEvidence` & `ShipPolicy` (`internal/gate`, `internal/visual`, `internal/ship`)

1. **Pre-Gate Policy & `gates[]`**: enforces `max_subsystems_per_wave` (`glob.MatchGlobstar` over `subsystem_globs`), `reproduce_before_fix` (`bugfix` requires non-empty `repro_evidence_ref`), and executes `[[gates]]`.
2. **Turn-Unified `evidence.json` (Schema v2) & 3-Stage Visual Inspection (`internal/visual`)**:
   - Aggregates all `[[visual_checks]]` into `EvidenceManifestV2` (`checks[]`), normalizes all blob refs to **bare 64-hex** in `checkpoints.evidence_blob_hashes_json`, and stores `"sha256:<64hex>"` strings in the serialized `evidence.json` manifest blob (`checkpoints.visual_manifest_sha256`).
   - **`trigger_globs` Skip**: non-matching diffs emit `status: "skipped", skip_reason: "not_applicable", presentation_mode: "gate_summary_only"` (`0` captures, `0` VLM calls).
   - **Infra Error Isolation**: capture crashes, `offload` exit `75`/`78`/`255`, or missing artifacts set `status: "infra_error"`, `verification_status: "infra_error"`, block completion, and add **`0`** strikes under `on_infra_error = "block_no_strike"`.
   - **Stage B1 (Pure-Go PNG/JPEG Pixel Diff & Multi-Viewport Rule)**:
     - All capture adapters emit **PNG (`image/png`) or JPEG (`image/jpeg`)** decoded via Go stdlib `image/png` & `image/jpeg` (zero `webp` decode dependency).
     - `baseline_policy == "none"` or missing `before_blob` sets `baseline_status = "new_surface"`.
     - For viewports with an existing baseline (`baseline_status == "matched"`), computes per-pixel RGBA diff (`|Δc| > 4`), writes highlight `diff_blob` PNG to CAS, fails Stage B1 if **ANY** matched viewport has `pixel_diff_ratio > max_pixel_diff_ratio`, and fails with `"zero_visual_change"` ONLY when **ALL** matched viewports have `pixel_diff_ratio == 0.0` (so single-viewport responsive fixes never false-fail!).
   - **Stage B2 (Typed `dom-metrics.json` & Per-`kind` WCAG Contrast)**:
     - Schema: `{ viewport_w, viewport_h, scroll_w, osk_rect?, elements: [{ selector, kind: "text"|"primary_control"|"inline_control"|"border"|"focused_input", rect: {x,y,w,h}, neighbor_gap_px, fg_hex, bg_hex, clipped }] }`.
     - Checks `scroll_w > viewport_w`, `w <= 0 || h <= 0 || clipped`, `primary_control` `< min_touch_target_px` (`40px`), `inline_control` `< min_inline_control_px` (`30px`) or `< 24px` or `neighbor_gap_px < 6.0`, `focused_input` intersecting `osk_rect`, and W3C relative luminance contrast: **`>= min_wcag_contrast` (`4.5:1`)** for `"text"|"primary_control"|"inline_control"|"focused_input"`, and **`>= 3.0:1` (WCAG 1.4.11)** for `kind == "border"` (so `--border-ctrl` `#75857d` on `bg1` `3.18:1` passes accurately).
   - **Stage B1/B2 Short-Circuit $\to$ Stage B3 (Bounded VLM)**:
     - **Hard Rule**: If Stage B1 OR Stage B2 fails, Stage B3 **MUST NOT run (`0` `VLMInspector` calls)**.
     - When B1 & B2 pass and `vlm_self_inspect == true`: if `reviewer.Vision == false`, sets `verdict = "vlm_skipped_no_vision"`; else selects up to `max_vlm_images` (`6`), downscales longest edge to `<= vlm_max_dimension_px` (`1280px`) in pure Go, and calls clean-context `reviewer` via `session/prompt` image blocks (auto-returning findings to `implementer` up to 2 rounds).
3. **2-Stage Adversarial `reviewer` & `post_apply_probes` Rollback**:
   - Runs clean-context Read-Only `reviewer` on `changedLines >= 150`, `sensitive_globs` hit, or `review_strictness == "mandatory"`.
   - `post_apply_probes`: captures `pre_apply_ref`, runs `apply_cmd` $\to$ `probe_cmd`; on failure substitutes safe single-token `{pre_apply_ref}` into `rollback_cmd` (`0` exit $\to$ `rolled_back` + strike; non-zero rollback exit $\to$ urgent Tier 1 `HandoffCard` with `pre_apply_ref`).
4. **2-Tier Checkpoints (`ACE_SHADOW_INDEX`, `refs/ace/cp/`, `ace-refs.lock`), Rewind & `ShipPolicy` (`internal/ship`)**:
   - Under `gitlock.WithWorktreeLock`, builds temporary index `GIT_INDEX_FILE=<runtime_dir>/ACE_SHADOW_INDEX-<ulid>`, skips `> 2 MiB` files, build outputs (`target/`, `build/`, `.gradle/`, `node_modules/`, `*.apk`, `*.img`), `result` symlinks, and submodules (logging `skipped_paths_json` and `agent_created_untracked_json`), runs `git write-tree`, then acquires `gitlock.WithRepoRefLock` (`<git-common-dir>/ace-refs.lock`) for `git update-ref refs/ace/cp/<session_id>/<turn_seq> <tree_sha>` and 20-turn / 7-day ref GC.
   - Implements `preview` + 3 Rewind modes (`code_only`, `both`, `context_only`) and `ShipPolicy` (`NoopShipper` on Projectless; `local_commit`, `pr_review`, `auto_merge`).

### 6.4 3-Layer Knowledge Linter & `.ace/facts.md` 7-Day Undo (`internal/knowledge`)

- **Layer A (`skills/*/SKILL.md`)**: enforces `<= 150` lines (unless in `cfg.GrandfatheredSkills` with `<= baseline` zero net growth), blocks `cfg.StaleTerms`, persistent `/tmp/` paths, secret markers (`AGE-SECRET-KEY-1`, `-----BEGIN`, `/run/secrets/`, `.ssh/id_`), and broken relative links. (`OWNER_PROFILE.md` additionally enforces `<= 800` estimated tokens; `rules/*.md` `<= 60` lines.)
- **Layer B (`skills/*/references/*.md` & `<repo>/.ace/facts.md`)**: `references/*.md` are preserved untruncated; single file `> 400` lines or skill total `> 1,200` lines emits a **non-blocking `LintWarning`** only. `UndoFactCommit` verifies commit age `< 7 days` (`Clock.Now()`) touching only `.ace/facts.md` and runs `git revert --no-edit <sha>` under `WithWorktreeLock` + `WithRepoRefLock` (`git revert --abort` + `ErrFactUndoConflict` / `409 Conflict` on conflict).
- **Layer C (`vendor-skills/**` & Ephemeral Trial Lane)**: `vendor-skills/` is exempt from the 150-line cap, verified Read-Only (`mode.Perm() & 0222 == 0`, i.e. `0444`; writable vendor files rejected) and scanned for secret markers. `POST /api/v1/skills/trial` extracts prose-only `SKILL.md` (`0444`) into `<runtime_dir>/ephemeral/<session_id>/<skill>/SKILL.md` and purges on session close.

---

## 7. HTTP/WS/Compat Server, Embedded v7 SPA, CLI, `internal/migrate` & Nix Flake

### 7.1 HTTP/1.1, WebSocket & `:9119` Compatibility API Contract (`internal/server`)

All JSON endpoints enforce `http.MaxBytesReader` (16 MiB blobs, 1 MiB JSON), `json.Decoder.DisallowUnknownFields()`, and return `{"error":{"code":"...","message":"..."}}`.

| Method & Pattern | Success | Error Codes | Behavior & Exact Security / State Contract |
|---|---|---|---|
| `GET /api/v1/bootstrap` | `200` | `400` | `?after_seq=N`. 1-RTT hydration: `{ projects, general_bucket, workers_summary, quota, offload_leases, sessions: { needs_attention, active_now, recent }, active_flows, settings, settings_revision, events_delta, latest_seq }`. `active_flows` distinguishes unresolved failed runs (`has_unresolved_failed`) from active `queued`/`running` runs. |
| `GET / PATCH / DELETE /api/v1/settings` | `200` | `400, 422` | Reads, partially patches, or resets persisted `UserSettings` in SQLite `app_settings` (including `flow_session_retention_hours` `0..2160`, `flow_node_retention_hours` `0..2160`, `flow_node_auto_dismiss_hours` `0..720`, and `session_auto_archive_hours` `0..8760`; out-of-range returns `422`), returning `system_info` (`default_*` / `effective_*` hours) and broadcasting `settings_updated` over WS. |
| `GET /api/v1/stream` | `101 WS` | `400` | `?after_seq=N`. Replays SQLite `events` (`seq > N`) in monotonic order while buffering live `EventBus`, then switches seamlessly with 0 gaps and 0 duplicates. |
| `GET /api/v1/sessions` | `200` | `400` | `?project=ALL|GENERAL|<MONO>`, `?q=<query>` (`BuildFTS5MatchQuery` + `<3` rune fallback), `?include_archive=true` (merges independent RO `archiveReader` pool). |
| `POST /api/v1/sessions` | `201` | `400, 422, 429` | `{ primary_project_id: string|null, linked_project_ids, title, mode, unattended_mode, task_kind?, role_id, initial_message? }`. `null` creates `[GN] General` (`scratch/<id>`). |
| `GET /api/v1/sessions/{id}` | `200` | `404` | Returns session detail, recent `events` (`?after_seq=N`), `checkpoints`, pending `handoff_card`, and `prompt_queue`. |
| `PATCH /api/v1/sessions/{id}` | `200` | `400, 404, 422` | Updates `title` (syncing `events_fts`), `mode` (`ask_plan`\|`act`), `unattended_mode`, `repro_evidence_ref`, or `attention_state` (`archived`\|`idle`). |
| `DELETE /api/v1/sessions/{id}` | `200` | `404` | Stops active worker PGID/leases ($\le 2.0\text{s}$), runs `DeleteSession` (`CASCADE` + `SET NULL`), removes `scratch/<id>` or prunes session worktree. |
| `POST /api/v1/sessions/{id}/messages` | `200` / `202` | `400, 403, 404, 429` | `{ content, delivery: "send"|"steer"|"queue", mode?, unattended_mode?, attachment_hashes? }`. Normalizes bare 64-hex hashes; writes `.queue` under `.queue.lock` or queues. |
| `POST /api/v1/sessions/{id}/handoff-reply` | `200` | `400, 404, 409, 422` | **Exact 5-Step Order**: (1) Load `handoff_cards` scoped to `{id}` (IDOR $\to$ `404`; non-pending $\to$ `409`). (2) Accept either `{card_id, reply_id}` (validated against server-stored `quick_replies[]`; reject any `run_verify_probe: true` unless `intent=="confirm" && action_mode=="send" && qr.run_verify_probe==true` with `400`, and reject probe bypass on confirm with `400`) OR `{card_id, free_text}` (`run_verify_probe` MUST be `false`/omitted; `true` returns `400`). (3) **BEFORE CAS**, run Check #2 (`EvalSymlinks` + `ValidateReadOnlyProbe`) $\to$ on failure return **`422`** leaving card `pending` & `0` execs! (4) Atomic SQLite CAS (`pending -> answered`; **`409 Conflict`** on replay with `0` execs). (5) Direct non-shell `exec.CommandContext(ctx, argv[0], argv[1:]...)`; block completion if `exit_code != 0`. |
| `POST /api/v1/sessions/{id}/stop` | `200` | `404` | Scoped stop ($\le 2.0\text{s}$, SLA $\le 2.5\text{s}$): `session/cancel` notification + `-pgid` kill + `DELETE /v1/leases/{id}` + freeze `prompt_queue`. Sibling sessions untouched. |
| `POST /api/v1/workers/stop-all` | `200` / `202` | `400, 403` | `{ arm: true }` $\to$ `202` `{ confirm_token, expires_in_sec: 30, active_workers }`; `{ confirm_token }` verifies single-use token (missing/invalid/replayed $\to$ **`403`**) & stops all. |
| `POST /api/v1/sessions/{id}/unlock` | `200` | `400, 404` | `{ guidance }` (`400` if blank). Resets `consecutive_gate_failures = 0` & `replanRequired = false`, appends `<system-state-delta>`, unblocks session. |
| `PATCH /api/v1/sessions/{id}/model` | `200` | `400, 404, 422` | `{ model_id, engine_id?, behavior_profile_id?, dry_run? }`. Preserves KV if identical (`kv_preserved: true`), else reaps PGID (`prefix_rebuilt: true`). Rejects `disallow_models` (`422`). |
| `PATCH /api/v1/sessions/{id}/project` | `200` | `400, 404, 409, 422` | **`409`** if `running`/`waiting_exec`; **`422`** on `P -> NULL` or `P1 -> P2`; allows `NULL -> P` (`ace/<id>` branch, symlink-skipping `.ace-scratch-imported/`, atomic `events_fts` rewrite) and `linked_project_ids` updates. |
| `POST /api/v1/sessions/{id}/rewind` | `200` | `400, 404` | `{ turn_seq, mode: "preview"|"code_only"|"both"|"context_only" }`. `"preview"` returns `skipped_paths_json`. |
| `POST /api/v1/sessions/{id}/handoff` | `200` | `404` | Stage 1 pruning + Stage 2 `architect` structured `/handoff` into successor session. |
| `GET /api/v1/sessions/{id}/evidence` | `200` | `404` | Latest (or `?turn_seq=N`) `EvidenceManifestV2` (`checks[]`) + diff summary. |
| `POST /api/v1/blobs` / `GET /api/v1/blobs/{sha256}` | `201` / `200` | `400, 404, 415` | **`GET` Hardening**: validates `{sha256}` against **`^[0-9a-f]{64}$`** (`400` otherwise); sets `X-Content-Type-Options: nosniff` + `Content-Security-Policy: default-src 'none'; sandbox`; serves `image/svg+xml`, HTML, JS, or unknown MIME strictly with `Content-Disposition: attachment; filename="<sha256>.<ext>"` to block stored XSS. |
| `GET /api/v1/flows` / `POST /api/v1/flows` | `200` / `201` | `400, 422` | Lists or starts multi-wave Flow Run (`422` on DAG cycle). |
| `GET /api/v1/flows/{run_id}` / `DELETE /api/v1/flows/{run_id}` | `200` | `404` | `GET` returns run + 2-zone nodes + edges; `DELETE` cancels active nodes/leases, clears `sessions.active_flow_run_id`/`flow_node_id`, cascades delete. |
| `POST /api/v1/flows/{run_id}/nodes/{node_id}/steer` | `200` | `400, 404, 409` | Steers running `agent` node or executes `action: "retry"|"skip"|"cancel"`. |
| `POST /api/v1/flows/{run_id}/nodes/{node_id}/ack` | `200` | `404` | Sets `resolution_state = 'acked'` and resolves `outbox_notifications` (`flow_node:<node_id>`). |
| `GET /api/v1/ops` | `200` | — | Returns `{ incidents, reversible_facts, engine_inspector }` for the `[Ops]` view. |
| `POST /api/v1/incidents/ingest` | `200` | `400` | Deduplicates by `incident_fingerprints` + `cooldown_sec` (14400s); `severity == 0` auto-resolves `job:<job_id>` outbox notification. |
| `POST /api/v1/webhooks/forgejo` | `200` / `202` | `400, 401` | Verifies optional HMAC-SHA256 signature (`401` on mismatch), deduplicates CI failures via `incident_fingerprints` (`forgejo:<repo>:<wf>`), triggers `offload`/`local` Flow repro or auto-resolves on green. |
| `POST /api/v1/facts/{sha}/undo` | `200` | `400, 404, 409` | Reverts `< 7d` `.ace/facts.md` auto-commit (`409` on git conflict). |
| `POST /api/v1/skills/trial` | `201` | `400, 422` | Mounts `0444` prose-only `SKILL.md` in `<runtime_dir>/ephemeral/<session_id>/`. |
| **`GET /api/status`** *(on `compat_status_listen` ONLY, e.g. `:9119`)* | `200` | — | Hardware status deck compatibility JSON: `{ "overall": "healthy"|"degraded"|"critical", "gateway_state": "running"|"draining", "gateway_busy": bool, "active_agents": int, "active_sessions": int, "gateway_platforms": {"web":{"state":"connected"}}, "memory": {"gateway_rss_mb": float64, "pressure": "normal"|"elevated"|"high"}, "can_update_hermes": bool }`. |

### 7.2 Embedded v7 SPA (`internal/web`, `//go:embed static`) & `serve --fixture`

- **Zero npm build**: `internal/web` embeds `static/{index.html,app.css,app.js}` and exports `StaticFS() fs.FS` injected into `internal/server`.
- **Exact `spec.md` §5 & `ace-lab-v7.html` Parity**:
  - `app.css` defines all **28** High-Contrast Everforest Dark Hard custom properties (`--ef-outer: #111517` .. `--border-ctrl: #75857d`), opaque `.monogram[data-tone="aqua"|"yellow"|"blue"|"orange"|"green"|"purple"|"red"|"neutral"]` (using `.monogram[data-tone="neutral"]` for `[GN] General`), `>= 11.5px` minimum font size (`14px` body), `1.5px solid var(--ef-aqua)` `:focus-visible`, `40–44px` primary rows / `30–34px` (`gap >= 6px`) inline buttons, and `.dag-node.queued` (`opacity: 1; border-style: dashed`).
  - `app.js` (and `static/js/*.js` modules) hydrates strictly from `GET /api/v1/bootstrap` + `WS /api/v1/stream?after_seq=` (zero hardcoded project lists), implementing Lazy `[+ New]` (`[GN] General` + project-scoped), `Project: ALL ▾` MRU filter (`Alt+1..9`, `Ctrl+K`), 1-row `~48px` Phone composer (`.phone-meta-strip` hidden in default state, `visualViewport` OSK listener), input-gated `[⚡ Steer ▾]` / `[+ Queue]` + scoped `[■ Stop <MONO>]`, 4-mode `Visual Evidence Card` + Lightbox (`Side-by-Side`, `⇄ Slider`, `Diff Highlight`), `HandoffCard` (`<details>` probe, `reply_text` preview, 2.5s cancellable probe bar, state-expanded free-text fallback, `409` single-consumption), 2-Zone Flow DAG (**Zone 0** left on desktop / above on mobile for finished/terminal `done`/`canceled`/`cancelled`/`skipped`/`failed`/`infra_error` regardless of `resolution_state` + blocked `queued`/`pending` downstream nodes with dead upstream respecting `select` branch viability; **Zone 1** right on desktop / below on mobile for `running` + unblocked `queued`/`pending` + forward topological closure enforcing `s.zone <= d.zone` with zero right-to-left inversions across `NOW`; failed nodes in Zone 0 retain red failed styling when unresolved, Node Inspector `Retry`/`Skip`/`Ack` controls, and `Failed` track filter visibility; `Active` track filter shows only tracks with Zone 1 nodes; `#rail-flow-dot` / `bootstrap.active_flows` distinguish unresolved failed runs via `has_unresolved_failed` from active `queued`/`running` runs; `IntersectionObserver` `[⌖ NOW]`), live `[Ops]` tab (`GET /api/v1/ops`), and Settings UI `#settings-sec-system` exposing the 4 `UserSettings` retention/auto-dismiss/auto-archive hour controls with default/effective hints and reset-to-default buttons.
- **`ace-lab serve --fixture`**: boots an isolated temp `core.db` + CAS `blobs/` reading `config.toml` projects dynamically, seeding `[GN] General`, `handoff`, 2-zone Flow DAG, and generated PNG `Visual Evidence` blobs with zero external ACP credentials.

### 7.3 CLI Subcommands (`cmd/ace-lab`)

- `ace-lab init [--config-dir ...] [--data-dir ...]`: writes `examples/{config,engines,routing}.toml` + 5 `models/*.toml`, initializes `core.db` + `blobs/`.
- `ace-lab daemon [--config-dir ...]`: acquires `leader.lock`, validates config + 3-layer knowledge linter, recovers interrupted turns/runs, runs a startup retention/auto-archive/auto-dismiss sweep after project and `UserSettings` initialization, binds `<runtime_dir>/ipc.sock` (`0600`), `:8790` HTTP/WS, and optional `compat_status_listen`, and runs a **`15m` periodic sweep ticker** reading live `UserSettings` (`Server.CurrentSettings()`) to execute flow session purge (before flow node purge so `sessions.flow_node_id` remains intact), idle non-flow session auto-archive, flow node auto-dismiss, and inactive flow node / 0-node ghost run purge — stopping idle warm ACP workers on archive/purge and broadcasting WebSocket refresh events to connected clients.
- `ace-lab ctl` (symlink `ace-ctl`): `status`, `acp-run --role <role> [--archive]`, `flow run|list|ack|steer`, `fts rebuild`, `engine-audit`, `mcp-stdio --session <id>`, `pre-tool-use-hook`, `pre-invocation-hook`.
- `ace-lab check-config`: static strict TOML + inheritance + glob + knowledge validator.
- `ace-lab serve --fixture`: deterministic full-stack fixture server.
- `ace-lab migrate import-hermes` (symlink `ace-migrate`).

### 7.4 `ace-lab migrate import-hermes` (`internal/migrate`)

```text
ace-lab migrate import-hermes \
  --hermes-state-db <path/to/state.db> \
  [--hermes-runs-db <path/to/runs.db>] \
  [--hermes-kanban-db <path/to/kanban.db>] \
  --out-data-dir <path/to/ace-lab-data> \
  [--out-archive-db <path/to/ace-lab-data/db/hermes-archive.db>]
```

1. **Read-Only Source URI**: Opens source DBs via `sql.Open("sqlite", "file:"+srcPath+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)")` (if the parent directory is read-only e.g. `0555` and opening a WAL source returns `SQLITE_READONLY`/`SQLITE_CANTOPEN`, falls back to `file:<srcPath>?mode=ro&immutable=1&_pragma=query_only(1)`; zero bytes ever written to source paths).
2. **Exact Real Source Schemas Handled**:
   - `state.db`: `sessions(id TEXT, source TEXT, model TEXT, title TEXT NULL, started_at REAL, ended_at REAL NULL, end_reason TEXT NULL, message_count INTEGER, last_activity_at REAL NULL)` and `messages(id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT, role TEXT, content TEXT NULL, tool_calls TEXT NULL, tool_call_id TEXT NULL, timestamp REAL, display_metadata TEXT NULL, active INTEGER, compacted INTEGER)` (scans `messages.id` as `int64`, timestamps as `float64`, and `content`/`display_metadata` via `sql.NullString`).
   - `runs.db`: `runs(run_id, session_id, project, title, repo_path, base_ref, status, created_at REAL, updated_at REAL, finished_at REAL)`, `nodes(node_id, run_id, project, title, kind, adapter, model_hint, status, started_at REAL, finished_at REAL, updated_at REAL, meta_json)`, `edges(src_node_id, dst_node_id, run_id, edge_kind)`, `events(event_id, ts REAL, ...)`, `steers`, `notifications`.
   - `kanban.db`: `tasks(id, title, body, assignee, status, created_at INTEGER, ...)`, `task_runs`, `task_comments`, `task_events`, `task_links`, `task_attachments`.
3. **Non-Destructive Empty-Stub Filter**:
   - Computes `actualMsgCount` (rows in `messages` for `session_id`) and `substantiveTurns` (rows in `messages` where `role == 'assistant'` with non-empty rescued content/tool_calls, or multi-turn user+assistant dialogue).
   - **Excludes ONLY** sessions where `actualMsgCount == 0` **OR** `(source == "kanban" && (end_reason == "ws_orphan_reap" || end_reason == "startup_orphan_reap") && substantiveTurns == 0)`. All real `kanban` work sessions with substantive turns are **100% preserved**.
4. **Deterministic 3-Tier `[Message withheld:%` Rescue**:
   - Safely handles `content IS NULL`. When `strings.HasPrefix(content.String, "[Message withheld:")`:
     - **Tier 1**: valid JSON `display_metadata` with non-blank `withheld_prompt` $\to$ restores `withheld_prompt` (takes precedence even when `display_text` coexists).
     - **Tier 2**: else non-blank `display_text` $\to$ restores `display_text`.
     - **Tier 3**: else (`NULL`, `'{}'`, or both blank) $\to$ writes `{"message_id": msgIDInt64, "session_id": sid, "timestamp": tsFloat, "raw_content": raw, "raw_metadata": metaPtr}` into a same-directory temp JSONL file (`migration-unrecovered.jsonl.tmp-<ulid>`) and inserts `[UNRECOVERED_WITHHELD_MESSAGE id=<msgID> logged=migration-unrecovered.jsonl]` (**0 silent drops**).
5. **Output `hermes-archive.db` Authoritative DDL, `0444` Freeze & 2× Idempotent Atomic Replace**:
   - Builds the entire archive into a same-directory temporary SQLite file (`<outArchivePath>.tmp-<ulid>`) containing `archived_sessions(id TEXT PRIMARY KEY, source TEXT, model TEXT, title TEXT, project_tokens TEXT NOT NULL DEFAULT 'proj:GENERAL', started_at REAL, ended_at REAL, end_reason TEXT, message_count INTEGER, updated_at INTEGER NOT NULL)`, `archived_messages(id INTEGER PRIMARY KEY, session_id TEXT NOT NULL REFERENCES archived_sessions(id), role TEXT NOT NULL, content TEXT NOT NULL, tool_calls TEXT, timestamp REAL NOT NULL, active INTEGER NOT NULL, compacted INTEGER NOT NULL, rescued_tier INTEGER NOT NULL DEFAULT 0)`, `CREATE VIRTUAL TABLE archived_events_fts USING fts5(session_id UNINDEXED, project_tokens, title, summary_text, error_or_cmd_excerpt, changed_files_text, tokenize = 'trigram')`, `archived_flow_runs`, `archived_flow_nodes`, `archived_flow_edges`, `archived_flow_events`, and `archived_kanban_tasks` (+ JSON-aggregated comments/runs/links/attachments).
   - Runs `INSERT INTO archived_events_fts(archived_events_fts) VALUES('optimize')`, `VACUUM`, closes the temp DB, `os.Chmod(tmpArchivePath, 0444)`, and atomically replaces `<outArchivePath>` via `os.Rename(tmpArchivePath, outArchivePath)` (POSIX `rename(2)` atomically replaces an existing `0444` file in a writable parent directory without `EACCES`!). Similarly `Sync()`s and atomically `os.Rename`s `migration-unrecovered.jsonl.tmp-<ulid>` to `migration-unrecovered.jsonl`, guaranteeing 2× reruns produce **0 `EACCES` errors** and **0 duplicate JSONL lines**.

### 7.5 Offline-Sandboxed Nix Flake (`package.nix` + `flake.nix`)

- **`package.nix`**:
  ```nix
  { lib, buildGoModule }:
  buildGoModule {
    pname = "ace-lab";
    version = "0.1.0";
    src = lib.cleanSource ./.;
    vendorHash = "<fixed-output-sha256>";
    subPackages = [ "cmd/ace-lab" ]; # never ships test-only cmd/ace-fake-acp in $out/bin
    env.CGO_ENABLED = "0";
    ldflags = [ "-s" "-w" ];
    doCheck = false; # race-enabled test suite runs in flake checks.test
    postInstall = ''
      ln -s ace-lab $out/bin/ace-ctl
      ln -s ace-lab $out/bin/ace-migrate
    '';
  }
  ```
- **`flake.nix`** (`forAllSystems = nixpkgs.lib.genAttrs [ "x86_64-linux" "aarch64-linux" ]`, `pkgs.go` `1.27.4`, zero external flake dependencies):
  - `packages.default`: `pkgs.callPackage ./package.nix {}`.
  - `devShells.default`: `go`, `git`, `sqlite`, `nodejs`, `gopls`, `golangci-lint`.
  - `checks.${system}` (100% networkless Nix sandbox safe by **reusing `aceLab.overrideAttrs` with `buildPhase = "true"` + explicit `checkPhase`** so `buildGoModule` never silently skips tests via `subPackages = [ "." ]` or crashes on `dontBuild`):
    1. **`test`**:
       ```nix
       test = aceLab.overrideAttrs (old: {
         pname = "ace-lab-check-test";
         env = (old.env or { }) // { CGO_ENABLED = "1"; ACE_REQUIRE_NODE = "1"; };
         nativeCheckInputs = (old.nativeCheckInputs or [ ]) ++ [ pkgs.git pkgs.nodejs ];
         buildPhase = "true";
         doCheck = true;
         checkPhase = ''
           runHook preCheck
           export HOME="$(mktemp -d)" GOCACHE="$(mktemp -d)" XDG_CONFIG_HOME="$HOME/cfg" XDG_DATA_HOME="$HOME/data" XDG_RUNTIME_DIR="$HOME/run"
           mkdir -p "$XDG_RUNTIME_DIR" && chmod 0700 "$XDG_RUNTIME_DIR"
           git config --global user.email "ci@ace-lab.local"
           git config --global user.name "ace-lab-ci"
           export GOFLAGS="${GOFLAGS//-trimpath/}"
           go test -race -count=1 -shuffle=on -timeout=180s ./...
           runHook postCheck
         '';
         installPhase = "touch $out";
       });
       ```
    2. **`vet`**: `aceLab.overrideAttrs (old: { pname = "ace-lab-check-vet"; buildPhase = "true"; doCheck = true; checkPhase = ''export HOME="$(mktemp -d)" GOCACHE="$(mktemp -d)"; go vet ./...''; installPhase = "touch $out"; })`.
    3. **`fmt`**: `pkgs.runCommand "ace-lab-check-fmt" { nativeBuildInputs = [ pkgs.go ]; } ''cd ${self} && test -z "$(gofmt -l .)" && touch $out''`.
    4. **`check-config`**: runs `${aceLab}/bin/ace-lab check-config` on `examples/` (`exit 0`), on `profiles/attodao/` (and its `ext-plugins/`) with `--base-models-dir examples/models` (`exit 0`), and verifies every invalid fixture in `tests/config-invalid/*` exits non-zero (`exit 1`).
    5. **`static`**: `aceLab.overrideAttrs (old: { pname = "ace-lab-check-static"; env = (old.env or { }) // { ACE_REQUIRE_NODE = "1"; }; nativeCheckInputs = (old.nativeCheckInputs or [ ]) ++ [ pkgs.nodejs ]; buildPhase = "true"; doCheck = true; checkPhase = ''export HOME="$(mktemp -d)" GOCACHE="$(mktemp -d)"; node --check internal/web/static/app.js && go test -count=1 -run 'TestEmbeddedSPAStaticIntegrityWCAGAndZeroHostLeakage|TestPartIZeroPartIILeakageASTAndTextScan|TestNoSwallowedErrorsAST' ./internal/web ./internal/config''; installPhase = "touch $out"; })`.

---

## 8. Wave Execution Plan (7 Implementation Waves + Final Static Binary E2E Wave)

Every wave MUST compile cleanly in `< 3s`, introduce zero forward-wave imports, and pass all cumulative gates before advancing. The repository maintains **7 synchronized native Go Fuzz targets**: `FuzzGlobstarMatch` (`./internal/glob`), `FuzzPolicyProbeCommand`, `FuzzCheckShellCommand`, `FuzzResolveCanonicalPath` (`./internal/policy`), `FuzzHashlineEdit`, `FuzzFuzzy4StageEdit`, and `FuzzV4APatch` (`./internal/edit`).

| Wave | Owned Packages & Files | Inter-Wave Contract Delivered | Mandatory Wave Acceptance Commands |
|---|---|---|---|
| **Wave 1: Glob, GitLock, Config, DB & CAS Foundation** | `go.mod`, `internal/glob`, `internal/gitlock`, `internal/config`, `internal/blobs`, `internal/db`, `examples/**`, `tests/config-invalid/**` | $O(P \times S)$ `MatchGlobstar`; `WithWorktreeLock` & `WithRepoRefLock` (`ace-refs.lock`); complete strict TOML schemas + `inherits`; `"sqlite"` writer/reader/RO-archive pools; `BuildFTS5MatchQuery` (`project_tokens:"proj:..."` + `<3` rune fallback); DB-only `PromoteSessionProjectTx`; `handoff_cards` CAS; bare 64-hex zstd CAS + 14d GC. | `test -z "$(gofmt -l .)"` && `go vet ./...` && `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...` && `go test -fuzz=FuzzGlobstarMatch -fuzztime=5s ./internal/glob` |
| **Wave 2: Policy Broker, Edit Engine, Knowledge & MCP** | `internal/policy`, `internal/edit`, `internal/knowledge`, `internal/mcp` | Shell lexer + default-deny `ValidateReadOnlyProbe` allowlist + bare/flag `EvalSymlinks` + scratch boundary + 3-Strike; `hashline` (`line:hash4`), `fuzzy_4stage`, `v4a_apply_patch` (`PathAuthorizer` cb), `read_only`; 3-layer Knowledge Linter (A `<=150L`, B `references/` warn, C `vendor-skills/` `0444`) + 7d facts Undo; `"ace"` MCP server (`ace_read`..`ace_shell`) with `>16 KiB` CAS spill. | `test -z "$(gofmt -l .)"` && `go vet ./...` && `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...` && `go test -fuzz=FuzzPolicyProbeCommand -fuzztime=5s ./internal/policy` && `go test -fuzz=FuzzCheckShellCommand -fuzztime=5s ./internal/policy` && `go test -fuzz=FuzzResolveCanonicalPath -fuzztime=5s ./internal/policy` && `go test -fuzz=FuzzHashlineEdit -fuzztime=5s ./internal/edit` && `go test -fuzz=FuzzFuzzy4StageEdit -fuzztime=5s ./internal/edit` && `go test -fuzz=FuzzV4APatch -fuzztime=5s ./internal/edit` |
| **Wave 3: Notify, Quota, Real ACP Runtime & `ace-fake-acp`** | `internal/notify`, `internal/quota`, `internal/acp` (`pgid_linux.go`, `pgid_other.go`), `cmd/ace-fake-acp` | `EventBus` + `OutboxWorker` + `NotificationSink`; `QuotaGuard` + nested `agy usage --json` `min(5h, weekly)` parser; real ACP JSON-RPC wire client, `--add-dir` `.agents/hooks.json` (`PreToolUse` + `PreInvocation`), `<safe_acp_sid>.queue` + `.queue.lock` steer, `Unattended` decisions, `Middleware` + error-fingerprint replan, `KillWorkerGroup` ($\le 2.0\text{s}$); hook-executing `ace-fake-acp` with `fake_ready` notifications. | `test -z "$(gofmt -l .)"` && `go vet ./...` && `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...` && `CGO_ENABLED=0 go build ./cmd/ace-fake-acp` |
| **Wave 4: Ship, Visual Evidence, Tier 4 Gate & Flow DAG** | `internal/ship`, `internal/visual`, `internal/gate`, `internal/flow` | `ACE_SHADOW_INDEX` + `refs/ace/cp/` + `ace-refs.lock` checkpoints, Rewind, `ShipPolicy`, symlink-safe `.ace-scratch-imported/` worktree prep; `evidence.json` v2 (B1 PNG/JPEG multi-VP diff, B2 typed `kind` + `neighbor_gap_px` WCAG, B1/B2 short-circuiting B3 VLM); `LocalExecutor` + real `HttpOffloadBroker` (`/v1/leases` + `heartbeat` + `DELETE` + `offload` exit `75`/`78`/`255` `block_no_strike`); `FlowEngine` waves + `0`-ACP `exec` + outbox auto-clear. | `test -z "$(gofmt -l .)"` && `go vet ./...` && `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...` |
| **Wave 5A: HTTP/WS/IPC/Compat Server & `ace-lab` CLI** | `internal/server`, `cmd/ace-lab` | Complete `/api/v1/*` (including 5-step `handoff-reply`, `GET/PATCH/DELETE` sessions/flows, `/ops`, `/webhooks/forgejo`, hardened `/blobs/{sha256}`), gapless WS `/api/v1/stream`, `<runtime_dir>/ipc.sock` (`0600`), `:9119` compat `GET /api/status`, `serve --fixture` backend, and `cmd/ace-lab` (`init`, `daemon`, `ctl`, `check-config`, `serve`). | `test -z "$(gofmt -l .)"` && `go vet ./...` && `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...` && `CGO_ENABLED=0 go build ./cmd/ace-lab` |
| **Wave 5B: Embedded Everforest v7 SPA & WCAG/Fixture UI** | `internal/web` (`embed.go`, `static/{index.html,app.css,app.js}`), static wiring in `cmd/ace-lab` | Zero-npm `//go:embed` v7 SPA: 28 Everforest tokens, `.monogram[data-tone="neutral"]` `[GN] General`, Phone 1-row `~48px` composer, Lightbox, 2.5s `HandoffCard`, 2-Zone Flow Canvas, `[Ops]` view; `node --check` + Go WCAG 2.1 contrast & zero-host-leakage static suite + fixture DOM integration verification. | `test -z "$(gofmt -l .)"` && `go vet ./...` && `node --check internal/web/static/app.js` && `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...` && `CGO_ENABLED=0 go build ./cmd/ace-lab` |
| **Wave 6: `internal/migrate`, `profiles/attodao/` & Nix Flake** | `internal/migrate`, `profiles/attodao/**`, `package.nix`, `flake.nix` | `import-hermes` over real `state.db`/`runs.db`/`kanban.db` schemas (non-destructive filter, 3-tier withheld rescue + `migration-unrecovered.jsonl`, `0444` `archive.db` + FTS5); complete `profiles/attodao/` TOMLs + `OWNER_PROFILE.md` + `ext-plugins/`; offline-sandboxed `package.nix` (`subPackages = [ "cmd/ace-lab" ]`) & `flake.nix` (all 5 checks). | `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...` && `nix flake check -L` |
| **Wave 7: Final Static Binary Live E2E & RSS Gate** | Full compiled binary live verification (0 new feature packages) | Boot `nix build` `CGO_ENABLED=0` `ace-lab daemon` wired to `ace-fake-acp`: verify `leader.lock`, full REST + WS + `ipc.sock` MCP + `PreInvocation` steer + Handoff `409`/`422` CAS + Visual Gate + Flow DAG + Projectless promotion + `:9119` `/api/status` + 3-phase `SIGTERM` shutdown, `/proc/<pid>/status` `VmRSS <= 100 MiB`, and `0` leaked child PGIDs. | `nix build -L` && `nix flake check -L` && live E2E binary smoke suite |
