# `ace-lab` Go Implementation Architecture (`design.md`)

- **Revision**: v6 (Synchronized with current implementation — SQLite migrations `v1..v10` with composite `flow_nodes` primary key and v10 `webauthn_credentials`/`prompt_drafts`/`session_draft_inputs`, `Ace Lab` branding & playing-card Ace of Spades logo/favicon/manifest, pure-Go WebAuthn Passkey login, staged notification filters (`notify_level`/`notify_detail`), cross-browser shared drafts with stable ordering, monochrome project monograms, concise `Stop` labels, Pure-Go `openai_http` engine driver with memoized `reasoning_effort` 400 step-down, per-bucket `CompositeGuard` & `quota_usage_hourly`, dedicated read-only `SwarmEngine` (`L6`) with policy-gated `git show` finding verification, Flow per-node model/fallback routing, two-tier `strictReadOnly` shell hardening, managed project worktree read allowlist & `EphemeralNoSessionRow` isolation, non-waking offload fallback, `procutil` pressure & `GOCACHE` pruning, 29-tool MCP server over isolated `ace` / `ace-swarm` server names, autonomous v7 learning loop & sleep-time consolidation, ACP reasoning quality upgrades, modular v8+ SPA, drop-in plugins, `NodeKindSelect` Flow DAG, NixOS module)
- **Authoritative Spec**: `docs/spec.md` (Part I Generic Core + Part II `profiles/attodao/`) & `docs/mock/ace-lab-v8.html` (current v8+ borderless reference; legacy `docs/mock/ace-lab-v7.html` preserved)
- **Toolchain & Targets**: Go `1.27` (`nixpkgs#go`), `x86_64-linux` (Incus guest, Pure NixOS `no nix-ld`, resident RSS ~35 MiB / peak ≤ 100 MiB), `aarch64-linux`, and macOS (`!linux` portable build tags in `internal/procutil/`)
- **Production Build**: Single static-friendly binary (`CGO_ENABLED=0`, `subPackages = [ "cmd/ace-lab" ]`) embedding the SPA via `//go:embed`; CI/dev race gate runs `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...`

---

## 1. Go Module, Package Layout & Strict Acyclic Layering

### 1.1 External Dependencies (`go.mod` — Strictly 5 Pure-Go Modules)

`go.mod` declares `module github.com/AttODao/ace-lab` and `go 1.27`, importing **only** these 5 external pure-Go root modules (zero CGO required in production):

1. `modernc.org/sqlite` — Pure-Go SQLite3 (`database/sql` driver name `"sqlite"`) with WAL, FK enforcement, and FTS5 `trigram` tokenizer
2. `github.com/BurntSushi/toml` — TOML v1.0 parser with `MetaData.Undecoded()` & `MetaData.IsDefined()`
3. `github.com/coder/websocket` — Context-native RFC 6455 WebSocket server/client
4. `github.com/klauspost/compress/zstd` — Pure-Go zstd encoder/decoder for `> 16 KiB` CAS blobs
5. `github.com/oklog/ulid/v2` — Monotonic ULIDs for `sessions`, `handoff_cards`, `flow_runs`, `flow_nodes`, `swarm_runs`, `prompt_queue`, `knowledge_proposals`, and global facts

### 1.2 Repository & Package Tree (`L0` → `L7` Strict Acyclic DAG)

```text
ace-lab/
├── flake.nix                  # packages.default, nixosModules.default, devShells.default, checks.{test,vet,fmt,check-config,static}
├── package.nix                # CGO_ENABLED=0 buildGoModule (subPackages=["cmd/ace-lab"], symlinks ace-ctl & ace-migrate)
├── nix/
│   └── module.nix             # NixOS services.ace-lab hardened systemd module (ace-labd)
├── go.mod
├── go.sum
├── cmd/
│   ├── ace-lab/               # L7: Single production binary (init, daemon, ctl, migrate, check-config, serve --fixture)
│   │   ├── main.go            #     Dispatches by argv[0] basename: "ace-ctl" -> ctl, "ace-migrate" -> migrate
│   │   ├── cli_config.go      #     init, check-config, repeatable --base-models-dir / --plugin-dir flags
│   │   ├── cmd_daemon.go      #     Leader lock, crash recovery (sessions/flows/swarms), 15m sweeps (retention, swarm prune, quota prune, idle consolidation), 6h GC, 3-phase SIGTERM shutdown
│   │   ├── cmd_ctl.go         #     status, flow, fts rebuild, gc (+ GOCACHE pruning), reflect, consolidate, engine-audit, mcp-stdio, hook subcommands
│   │   ├── cmd_ctl_acp.go     #     ctl acp-run one-shot / archived ACP execution
│   │   ├── cmd_serve.go       #     serve --fixture dynamic full-stack preview server
│   │   ├── runtime_adapters.go#     Cross-layer wiring (CompositeGuard, SwarmEngine, FlowController & per-node model/fallback routing, WorkspaceAdminController, VLM/Reviewer/Selector, ProposalAdjudicator, Flow OnRunTerminal)
│   │   └── templates.go       #     Starter TOML template generation for `ace-lab init`
│   └── ace-fake-acp/          # Test-only stdio ACP JSON-RPC 2.0 + .agents/hooks.json harness (never in prod $out/bin)
│       └── main.go
├── internal/
│   ├── glob/                  # L0: glob.go — Pure-Go O(P*S) MatchGlobstar (**, *, ?, [...]) & ValidateGlob (0 internal imports)
│   ├── procutil/              # L0: fs.go (WriteFileAtomic, SyncDir, SystemPressure, PruneGoBuildCache), pgid_{linux,other}.go, pressure_{linux,other}.go, reap.go, ring.go, text.go (0 internal imports)
│   ├── gitlock/               # L0: gitlock.go, git.go — WithWorktreeLock & WithRepoRefLock (ace-refs.lock Flock)
│   ├── blobs/                 # L0: blobs.go — Bare 64-hex SHA-256 CAS store, >16 KiB zstd, atomic link+unlink
│   ├── config/                # L0: types.go, load.go, plugins.go, validate_{daemon,profiles,project}.go, clock.go
│   ├── web/                   # L0: embed.go (ScriptLoadOrder, FaviconSVG, WebManifestJSON), static/{index.html,app.css,app.js}, static/js/{core,icons,markdown,menus,
│   │                          #     file_viewer,stream_sync,sidebar_sessions,view_chat,cards_evidence_handoff,
│   │                          #     view_flow_ops,view_swarm,modals,view_settings}.js (v8+ modular SPA, zero npm build)
│   ├── db/                    # L1: db.go, schema.go (v1..v10), sessions_flow.go, blobs_gc.go, events_fts.go
│   ├── edit/                  # L1: edit.go (EditStrategy + Registry), hashline.go, fuzzy.go, v4a_patch.go
│   ├── knowledge/             # L1: linter.go, hygiene.go, facts.go, loader.go, session_trial.go
│   ├── quota/                 # L1: guard.go, probe.go, composite.go — QuotaGuard, CompositeGuard, BudgetRateGuard, CommandQuotaGuard, EstimateCostUSD, WaitUntilAvailable
│   ├── policy/                # L2: broker.go, lexer.go, path.go, probe.go, probe_allowlist.go, shell.go (two-tier strictReadOnly), shell_wrappers.go
│   ├── notify/                # L2: bus.go (persistent + ephemeral), outbox.go, sinks.go, webpush.go
│   ├── migrate/               # L2: migrate.go, sqlite_ro.go, state_reader.go, aux_readers.go, archive_writer.go
│   ├── mcp/                   # L3: server.go (CallToolInProcess), registry.go (ToolVisibilityContext), transport.go, tools_fs_exec.go, tools_handoff_facts.go, tools_flow.go, tools_swarm.go
│   ├── ship/                  # L3: checkpoint.go, shadow_tree.go, rewind.go, shipper.go, promote_fs.go
│   ├── visual/                # L3: types.go, raster_diff.go, dom_wcag.go, vlm.go, evaluator.go
│   ├── acp/                   # L4: protocol.go, driver.go, worker.go, worker_rpc.go, openai_http.go, manager.go (2-tier subprocess semaphore, PinSessionDriver),
│   │                          #     pool.go, turn.go, stream_trace.go, hooks.go, steer.go, delivery.go, context.go, middleware.go
│   ├── gate/                  # L5: backend.go (NoWake fallback), local_exec.go, offload_broker.go (HOST_OFFLINE_NO_WAKE), probes.go, reviewer.go (Ephemeral/SubprocessDepth=1), runner.go
│   ├── flow/                  # L6: dag.go, store.go, executor.go, mutate.go, node_executors.go, recovery.go
│   ├── swarm/                 # L6: types.go, store.go, prehydrate.go, synthesize.go, engine.go (strictly read-only; zero internal/flow import)
│   └── server/                # L7: server.go, http_helpers.go, session_queries.go, stream_ws.go, fixture.go,
│                              #     routes_{blobs,credentials,flows,swarms,ops_incidents,webhooks}.go,
│                              #     routes_sessions_{crud,files,handoff_probe,project_model,rewind_evidence,turns}.go
├── docs/
│   ├── spec.md
│   ├── design.md
│   ├── test-plan.md
│   ├── mock/{ace-lab-v8.html,ace-lab-v7.html}
│   └── plans/v8-ui-redesign.md
├── examples/                  # Generic Part I templates copied by `ace-lab init` (0 host/fleet-specific strings)
│   ├── config.toml
│   ├── engines.toml
│   ├── routing.toml
│   └── models/{gemini,deepseek,claude,gpt-codex,local-small}.toml
├── profiles/
│   └── attodao/               # Part II Reference Deployment Profile (core TOMLs + drop-in plugins/ + host-specific ext-plugins/)
│       ├── config.toml        # core daemon/execution/ship/notifications/swarm scalars, generic [quota] defaults, empty [learning] adjudicator (inherits reviewer role)
│       ├── engines.toml       # minimal [engines] table (all engines are contributed by plugins/)
│       ├── routing.toml       # disallow_models = ["claude-opus-*"]
│       ├── models/.gitkeep    # catalog models live in each plugin's models/ directory
│       ├── plugins/           # drop-in plugin directories (each owns its plugin.toml + models/)
│       │   ├── agy-acp/       # category = "acp_adapter": engines.agy-acp (+ acp_dialect), 4 roles, 7 [[models]], quota_override, quota_group_map, quota_bucket_model_globs, quota-governor job, models/{gemini-4,gemini-4-fast,gemini-4-reviewer,claude-sonnet-5-5}.toml
│       │   ├── opencode-acp/  # category = "acp_adapter": engines.opencode-acp, optional_profiles.claude_sonnet, 1 model, models/claude-sonnet-4-6.toml
│       │   ├── routerplus/    # category = "provider": engines.routerplus (supports_reasoning_effort = true), optional_profiles.deepseek_v4, 1 model, quota_buckets."routerplus:pass", swarm_presets.{explore,review,final_review}, models/deepseek-v4.toml
│       │   └── attodao-workspace/  # category = "environment": owner_profile_file = "${PLUGIN_DIR}/OWNER_PROFILE.md", OWNER_PROFILE.md, stale_terms, grandfathered_skills, 15 [[projects]], sessions-maint job
│       └── ext-plugins/       # host-specific addons, each declaring an explicit category
│           ├── forgejo-ops/plugin.toml   # category = "ops"
│           ├── hypermonitor/plugin.toml  # category = "ops"
│           ├── offload-rig/plugin.toml   # category = "environment"
│           └── strata/{README.md,plugin.toml,models/strata-local.toml,scripts/{ensure-strata.sh,plamo-bridge.sh}}  # category = "provider"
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
     - `L6`: `flow` $\to \{config, gitlock, procutil, db, notify, ship, acp, gate\}$; `swarm` $\to \{config, glob, procutil, db, quota, policy, notify, mcp, acp\}$ (completely separate from `flow`, zero cross-`L6` imports).
     - `L7`: `server` $\to L0..L6$ (`StaticFS fs.FS` injected from `internal/web`); `cmd/ace-lab` $\to L0..L7$.
2. **Consumer-Defined Interfaces & Injectable `Clock`**:
   - `internal/mcp` defines `ExecSubmitter` (implemented by `internal/gate`), `EventPublisher` (implemented by `internal/notify.EventBus`), `FlowController` (implemented by `cmd/ace-lab/runtime_adapters.go` over `internal/flow`), `SwarmController` (implemented directly by `internal/swarm.SwarmEngine`), and `WorkspaceAdminController` (implemented by `internal/server` / `cmd/ace-lab`), keeping `L3` cleanly decoupled from `L5`–`L7`.
   - `internal/quota` defines `UsageStore` (adapted over `internal/db.Store` in `cmd/ace-lab/runtime_adapters.go`), `BucketPolicyInspector`, `DetailedUsageRecorder`, `TTLRatelimitRecorder`, and `TelemetrySnapshotter`, keeping `L1` decoupled from `internal/db`.
   - `internal/visual` defines `VLMInspector` (implemented by `internal/gate.ACPVLMInspector` via clean-context `reviewer` session in `internal/acp`); `internal/gate` defines `Selector` (implemented by `internal/gate.ACPAnonymousSelector` for `flow` `select` nodes) and `SwarmReviewRunner` (implemented by `cmd/ace-lab` `daemonSwarmReviewAdapter` over `internal/swarm.SwarmEngine`, keeping `L5 internal/gate` free of `L6 internal/swarm` imports); `internal/acp` defines `EngineDriver` / `DriverFactory` (pre-registering both `acp_stdio` and `openai_http`) so custom drivers plug in without changing `Manager`.
   - `internal/db.PromoteSessionProjectTx` performs **only** the atomic SQLite + `events_fts` transaction; git worktree creation and symlink-safe `scratch/` import live in `internal/ship` / `internal/server`.
   - Time-sensitive loops (`acp` reaper/watchdog/`openai_http` RPM pacer & retry backoff, `gate` WoL poll & lease heartbeat, `quota` cache/circuit breaker/billing cycle/rolling 24h windows, `flow` configurable auto-dismiss/node-retention sweeps, `swarm` member/anchor/phase-2 timeouts & retention sweeps, `db` configurable flow-session purge, idle session auto-archive & 14d blob GC) accept an injectable `Clock` (`Now()`, `After(d)`, `NewTicker(d)`) and `PollInterval` (defaulting to real monotonic wall clock) for deterministic zero-`time.Sleep` tests.
3. **Part I Purity Invariant (`internal/config/purity_test.go`)**:
   - `TestPartIZeroPartIILeakageASTAndTextScan` walks **all** of `cmd/`, `internal/`, `examples/`, `nix/`, `docs/mock/`, `flake.nix`, `package.nix`, and `README.md` — checking all walked paths and scanning file bodies via both Go AST string-literal decoding and line-by-line text scanning (excluding `*_test.go` bodies under `cmd/` and `internal/`, consistent with `docs/test-plan.md` §1.1 `S8` / §2.7) — enforcing **zero** occurrences of Part II deployment tokens (`attos`, `attopad`, `attodesk`, `attofort`, `attodao`, `attobox`, `attolap`, `attotube`, `erumaru`, `headscale`, `strata`, `plamo`, `forgejo-ops`, `pale-flint`, `hypermonitor`, `/var/lib/hermes`, `1600x1068`, `1600×1068`, `gemini-4-`, `gemini-helium-`, `claude-opus-`, `10.250.0.`, `10.88.0.`).
   - The legacy importer token `hermes` MUST have **zero** occurrences across all scanned Part I files **except** inside `internal/migrate/` (excluding `/var/lib/hermes`), `cmd/ace-lab/main.go`'s exact `import-hermes` CLI dispatch, and `internal/server/server.go`'s `json:"can_update_hermes"` struct tag on the optional compat status endpoint.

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

// Canonical effort levels supported across engines ("low", "medium", "high", "xhigh", "max").
var ValidEffortLevels = map[string]struct{}{
    "low": {}, "medium": {}, "high": {}, "xhigh": {}, "max": {},
}

type DaemonConfig struct {
    ListenAddr                string               `toml:"listen_addr"`                 // default "127.0.0.1:8790"
    CompatStatusListen        string               `toml:"compat_status_listen"`        // optional (e.g. "127.0.0.1:9119")
    DataDir                   string               `toml:"data_dir"`                    // default "$XDG_DATA_HOME/ace-lab"
    ArchiveDBPath             string               `toml:"archive_db_path"`             // optional RO frozen archive SQLite path
    KnowledgeDir              string               `toml:"knowledge_dir"`               // default "<data_dir>/knowledge"
    VendorSkillsDir           string               `toml:"vendor_skills_dir"`           // default "<knowledge_dir>/vendor-skills"
    RuntimeDir                string               `toml:"runtime_dir"`                 // default "$XDG_RUNTIME_DIR/ace-lab"
    MaxWarmWorkers            int                  `toml:"max_warm_workers"`            // default 3 (>= 1)
    MaxConcurrentSubprocesses int                  `toml:"max_concurrent_subprocesses"` // >= 0; 0 defaults to max(max_warm_workers+2, 5) (acp_stdio only)
    IdleTTLSec                int                  `toml:"idle_ttl_sec"`                // default 600 (>= 10)
    GraceSeconds              int                  `toml:"grace_seconds"`               // default 30 (1..300)
    AuthTokenFile             string               `toml:"auth_token_file"`             // optional bearer/cookie auth token file
    AllowedOrigins            []string             `toml:"allowed_origins"`             // optional CSWSH/CSRF allowed origins
    ForgejoWebhookSecretFile  string               `toml:"forgejo_webhook_secret_file"` // optional HMAC secret file for /webhooks/forgejo
    ForgejoReproCommand       []string             `toml:"forgejo_repro_command"`       // optional CI failure repro command
    OwnerProfileFile          string               `toml:"owner_profile_file" json:"owner_profile_file,omitempty"` // optional plugin/config fallback OWNER_PROFILE.md (non-symlink regular file)
    PluginsDirs               []string             `toml:"plugins_dirs"`                // optional extra drop-in plugin directories
    StaleTerms                []string             `toml:"stale_terms"`                 // configurable banned knowledge terms
    GrandfatheredSkills       []string             `toml:"grandfathered_skills"`        // >150L Layer A skill IDs (0 net growth)
    Approvals                 ApprovalsConfig      `toml:"approvals"`
    Execution                 ExecutionConfig      `toml:"execution"`
    Quota                     QuotaConfig          `toml:"quota"`
    Ship                      ShipConfig           `toml:"ship"`
    Notifications             NotificationsConfig  `toml:"notifications"`
    Learning                  LearningConfig       `toml:"learning"`
    Swarm                     SwarmConfig          `toml:"swarm"`
    Middleware                []MiddlewareSpec     `toml:"middleware"`
    Projects                  []ProjectConfig      `toml:"projects"`
    ScheduledJobs             []ScheduledJobConfig `toml:"scheduled_jobs"`
}

// SwarmConfig configures multi-agent read-only swarm limits, retention, and named presets.
type SwarmConfig struct {
    MaxWorkersPerSwarm  int                          `toml:"max_workers_per_swarm"`  // default 6 (valid 0..16)
    MaxReviewWorkers    int                          `toml:"max_review_workers"`     // default 5 (hard cap 0..5)
    DefaultTimeoutS     int                          `toml:"default_timeout_s"`      // default 180 (>= 0)
    AnchorTimeoutS      int                          `toml:"anchor_timeout_s"`       // default 300 (>= 0)
    Phase2TimeoutSec    int                          `toml:"phase2_timeout_s"`       // default 120 (>= 0)
    DefaultMaxToolSteps int                          `toml:"default_max_tool_steps"` // default 25 (>= 0)
    DefaultMaxCostUSD   float64                      `toml:"default_max_cost_usd"`   // default 2.50 (>= 0)
    RetentionHours      int                          `toml:"retention_hours"`        // default 168 (>= 0)
    Presets             map[string]SwarmPresetConfig `toml:"presets"`
}

type SwarmPresetConfig struct {
    Kind               string                `toml:"kind"`                 // "explore"|"plan"|"review"|"custom"
    IsolationMode      string                `toml:"isolation_mode"`       // ""|"blind"|"shared_board"
    AnchorAdjudicates  bool                  `toml:"anchor_adjudicates"`
    DefaultWorkerCount int                   `toml:"default_worker_count"` // <= MaxReviewWorkers for review
    MaxWorkers         int                   `toml:"max_workers"`          // <= MaxReviewWorkers for review
    Quorum             int                   `toml:"quorum"`
    FallbackMaxWorkers int                   `toml:"fallback_max_workers"` // collapsed quota fallback count (default 2)
    TimeoutS           int                   `toml:"timeout_s"`
    MaxCostUSD         float64               `toml:"max_cost_usd"`
    Anchor             *SwarmMemberTemplate  `toml:"anchor"`
    Lenses             []SwarmMemberTemplate `toml:"lenses"`
}

type SwarmMemberTemplate struct {
    ID              string `toml:"id"`
    Title           string `toml:"title"`
    Role            RoleID `toml:"role"`
    Engine          string `toml:"engine"`
    Model           string `toml:"model"`
    Effort          string `toml:"effort"`
    BehaviorProfile string `toml:"behavior_profile"`
    PromptFocus     string `toml:"prompt_focus"`
    MaxToolSteps    int    `toml:"max_tool_steps"`
}

// LearningConfig controls the v7 autonomous learning loop, macro synthesis, and ACP reasoning upgrades.
type LearningConfig struct {
    AutoAdjudicate            bool   `toml:"auto_adjudicate"`               // default true
    FullAutoConsolidate       bool   `toml:"full_auto_consolidate"`         // default false; requires auto_adjudicate
    AutoApproveMinScore       int    `toml:"auto_approve_min_score"`        // default 80 (valid 50..100)
    PruneIdleEpochs           int    `toml:"prune_idle_epochs"`             // default 50 (valid 0 or 10..1000)
    GlobalPruneIdleEpochs     int    `toml:"global_prune_idle_epochs"`      // default 80 (valid 0 or 10..2000)
    AutoMacroSynthesis        bool   `toml:"auto_macro_synthesis"`          // default true
    MacroMinOccurrences       int    `toml:"macro_min_occurrences"`         // default 3 (valid 2..50)
    MaxActiveMacrosPerProject int    `toml:"max_active_macros_per_project"` // default 15 (valid 1..64)
    AdaptiveEffortEscalation  bool   `toml:"adaptive_effort_escalation"`    // default true
    StopVerifyNudgeEnabled    bool   `toml:"stop_verify_nudge_enabled"`     // default true
    AdjudicatorEngine         string `toml:"adjudicator_engine"`            // optional; defaults to [roles.reviewer].engine
    AdjudicatorModel          string `toml:"adjudicator_model"`             // optional; defaults to [roles.reviewer].model (checked against disallow_models)
    AdjudicatorEffort         string `toml:"adjudicator_effort"`            // optional; "low"|"medium"|"high"|"xhigh" (honored verbatim; EscalateEffortLevel fallback when unset)
}

type ScheduledJobConfig struct {
    ID          string   `toml:"id"`
    Kind        string   `toml:"kind"`        // "script" | "agent" | "webhook"
    Schedule    string   `toml:"schedule"`    // 5-field cron expression (validated via ValidateCronSchedule)
    Trigger     string   `toml:"trigger"`     // optional event trigger (e.g. webhook event)
    Role        RoleID   `toml:"role"`        // role for kind=="agent"
    Command     []string `toml:"command"`     // argv for kind=="script"
    Description string   `toml:"description"`
    Enabled     bool     `toml:"enabled"`
}

// Runtime overrides and execution history for scheduled jobs are persisted in app_settings
// as ScheduledJobOverride (enabled/schedule/description) and ScheduledJobRunRecord.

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
    OffloadBrokerURL   string `toml:"offload_broker_url"`   // optional HTTP offload-broker base URL
    OffloadCommand     string `toml:"offload_command"`      // default "offload run" (invoked via direct argv + "-- sh -lc <cmd>")
    OffloadLeaseTTLSec int    `toml:"offload_lease_ttl_s"`  // default 120 (>= 15; heartbeated every ttl/3)
    OffloadWoLGraceSec int    `toml:"offload_wol_grace_s"`  // default 600 (>= 5)
}

type QuotaConfig struct {
    Mode                string                       `toml:"mode"`                  // "budget_rate" (default) | "command" | "unlimited"
    MinRemainingRatio   float64                      `toml:"min_remaining_ratio"`   // default 0.0; inclusive <= exhaustion check (0.0 <= r <= 0.5)
    WarnRemainingRatio  float64                      `toml:"warn_remaining_ratio"`  // default 0.30 (min_remaining_ratio <= w <= 1.0)
    DailyTokenLimit     int64                        `toml:"daily_token_limit"`     // default 0 (unlimited)
    MonthlyTokenLimit   int64                        `toml:"monthly_token_limit"`   // default 0 (unlimited)
    DailyCostUSDLimit   float64                      `toml:"daily_cost_usd_limit"`  // default 0 (unlimited)
    MonthlyCostUSDLimit float64                      `toml:"monthly_cost_usd_limit"`// default 0 (unlimited)
    CircuitBreaker429S  int                          `toml:"circuit_breaker_429_s"` // default 120
    ProbeCommand        []string                     `toml:"probe_command"`         // required when mode=="command"
    ProbeTimeoutS       int                          `toml:"probe_timeout_s"`       // default 10
    ProbeCacheTTLS      int                          `toml:"probe_cache_ttl_s"`     // default 30
    WaitOnExhaustion    bool                         `toml:"wait_on_exhaustion"`    // TOML default true: auto-wait on ErrQuotaExhausted / ErrRateLimitCooldown
    WaitPollIntervalS   int                          `toml:"wait_poll_interval_s"`  // default 60 (0..3600): fallback poll interval when ResetAt is absent/elapsed
    MaxWaitS            int                          `toml:"max_wait_s"`            // default 0 (>= 0): optional recovery wait cap (0 = wait indefinitely)
    GroupMap            map[string]string            `toml:"group_map"`             // default {"Gemini Models":"agy:gemini","Claude and GPT models":"agy:claude"}
    BucketModelGlobs    map[string][]string          `toml:"bucket_model_globs"`    // e.g. {"agy:gemini":["*gemini*"],"agy:claude":["*claude*","*gpt*"]}
    Buckets             map[string]QuotaBucketConfig `toml:"buckets"`               // per-bucket CompositeGuard overrides (hourly SQLite ledger + soft fallback + pricing)
}

type QuotaBucketConfig struct {
    Mode                   string  `toml:"mode"`                      // "" (-> "budget_rate") | "budget_rate" | "command" | "unlimited"
    DailyTokenLimit        int64   `toml:"daily_token_limit"`
    MonthlyTokenLimit      int64   `toml:"monthly_token_limit"`
    DailyCostUSDLimit      float64 `toml:"daily_cost_usd_limit"`
    Rolling24hCostUSDLimit float64 `toml:"rolling_24h_cost_usd_limit"`
    MonthlyCostUSDLimit    float64 `toml:"monthly_cost_usd_limit"`
    SoftDailyLimit         bool    `toml:"soft_daily_limit"`
    OnSoftDailyLimit       string  `toml:"on_soft_daily_limit"`       // "" (-> "fallback" when soft_daily_limit=true) | "fallback" | "warn"
    WaitOnExhaustion       *bool   `toml:"wait_on_exhaustion"`        // optional per-bucket override of QuotaConfig.WaitOnExhaustion
    WarnRemainingRatio     float64 `toml:"warn_remaining_ratio"`      // [0.0, 1.0]
    BillingCycleDay        int     `toml:"billing_cycle_day"`         // 0..31 (0 = calendar month 1st; clamped to month length)
    BillingTimezone        string  `toml:"billing_timezone"`          // IANA timezone name (default "UTC")
    FallbackEngine         string  `toml:"fallback_engine"`
    FallbackModel          string  `toml:"fallback_model"`
    FallbackEffort         string  `toml:"fallback_effort"`           // "" | "low"|"medium"|"high"|"xhigh"|"max"
    PricingInputPerM       float64 `toml:"pricing_input_per_m"`       // USD per 1M uncached input tokens
    PricingCachedInputPerM float64 `toml:"pricing_cached_input_per_m"`// USD per 1M cached input tokens
    PricingOutputPerM      float64 `toml:"pricing_output_per_m"`      // USD per 1M output + reasoning tokens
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

// ACPDialectConfig configures ACP subprocess dialect conventions (resolved via EngineSpec.EffectiveACPDialect).
type ACPDialectConfig struct {
    SystemPromptMetaNamespace string `toml:"system_prompt_meta_namespace,omitempty"` // default "antigravity"
    AddDirFlag                string `toml:"add_dir_flag,omitempty"`                 // default "--add-dir"; "none" disables --add-dir
    HooksRelPath              string `toml:"hooks_rel_path,omitempty"`               // default ".agents/hooks.json"
    SkillsRelDir              string `toml:"skills_rel_dir,omitempty"`               // default ".agents/skills"
}

type EngineSpec struct {
    Kind                       string            `toml:"kind"`                      // default "acp_stdio" | "openai_http" (extensible via DriverFactory)
    Command                    string            `toml:"command"`                   // required when kind=="acp_stdio"
    Endpoint                   string            `toml:"endpoint"`                  // required HTTP(S) base URL when kind=="openai_http"
    APIKeyFile                 string            `toml:"api_key_file"`              // optional secret path for HTTP drivers (mtime+size cached; overridden by managed <data_dir>/credentials/<id>.key)
    Args                       []string          `toml:"args"`
    Env                        map[string]string `toml:"env"`
    QuotaBucket                string            `toml:"quota_bucket"`              // optional explicit quota bucket (takes precedence in CompositeGuard)
    UnlimitedQuota             bool              `toml:"unlimited_quota"`           // true for local engines
    RequestPermission          bool              `toml:"request_permission"`
    NativeShellDenyFatal       bool              `toml:"native_shell_deny_fatal"`
    SupportsMidTurnSteer       bool              `toml:"supports_mid_turn_steer"`
    SupportsSessionLoad        bool              `toml:"supports_session_load"`
    SupportsSessionFork        bool              `toml:"supports_session_fork"`
    SupportsSystemPromptAppend bool              `toml:"supports_system_prompt_append"`
    SupportsPreToolUseHook     bool              `toml:"supports_pre_tool_use_hook"`
    SupportsNativeToolDisable  bool              `toml:"supports_native_tool_disable"`
    PassthroughConfigPath      string            `toml:"passthrough_config_path"`
    PreTurnCommand             []string          `toml:"pre_turn_command"`          // fail-closed hook executed before spawn/prompt
    PreTurnTimeoutS            int               `toml:"pre_turn_timeout_s"`        // default 30
    HealthCommand              []string          `toml:"health_command"`            // optional engine health probe command
    HealthTimeoutS             int               `toml:"health_timeout_s"`          // default 10
    ActivityTimeoutS           int               `toml:"activity_timeout_s"`        // optional per-engine watchdog override (openai_http default 300s)
    MaxConcurrentRequests      int               `toml:"max_concurrent_requests"`   // openai_http default 8 (in-flight HTTP/SSE calls only)
    MaxRPM                     int               `toml:"max_rpm"`                   // openai_http default 0 (unthrottled)
    DefaultMaxTokens           int               `toml:"default_max_tokens"`        // openai_http default 32768
    ReadOnlyMaxTokens          int               `toml:"read_only_max_tokens"`      // openai_http default 16384
    SessionIDHeader            string            `toml:"session_id_header"`         // optional sticky-cache header (rejects auth/host/framing headers)
    ExtraHeaders               map[string]string `toml:"extra_headers"`             // optional static headers (rejects auth/host/framing/CR/LF/NUL)
    SupportsReasoningEffort    bool              `toml:"supports_reasoning_effort"` // emits reasoning_effort in openai_http payloads
    ACPDialect                 *ACPDialectConfig `toml:"acp_dialect,omitempty"`     // optional per-engine ACP dialect overrides
}

type RoutingConfig struct {
    DisallowModels   []string               `toml:"disallow_models"`
    Roles            map[RoleID]RoleBinding `toml:"roles"`
    OptionalProfiles map[string]RoleBinding `toml:"optional_profiles"`
    Models           []ModelCatalogEntry    `toml:"models" json:"models,omitempty"` // explicit UI/CLI interactive model catalog
}

type RoleBinding struct {
    Engine          string `toml:"engine"`
    Model           string `toml:"model"`
    DefaultEffort   string `toml:"default_effort" json:"default_effort,omitempty"`
    BehaviorProfile string `toml:"behavior_profile"`
    Vision          bool   `toml:"vision"`
}

type ModelCatalogEntry struct {
    Model           string   `toml:"model" json:"model"`
    DisplayName     string   `toml:"display_name,omitempty" json:"display_name,omitempty"`
    Engine          string   `toml:"engine" json:"engine"`
    BehaviorProfile string   `toml:"behavior_profile" json:"behavior_profile"`
    Efforts         []string `toml:"efforts,omitempty" json:"efforts,omitempty"`
    DefaultEffort   string   `toml:"default_effort,omitempty" json:"default_effort,omitempty"`
    Vision          *bool    `toml:"vision,omitempty" json:"vision,omitempty"`
}
```

`Bundle.ResolvedModelCatalog()` returns the deterministic interactive model catalog (explicit `Routing.Models` plus non-`read_only` `OptionalProfiles`, or deduplicated fallback across `Roles` + `OptionalProfiles`), and `Bundle.FindModelCatalogEntry(engine, model)` resolves effort bounds and vision flags.

**Drop-In Plugin System (`internal/config/plugins.go`, `load.go`)**:
- Discovered automatically from `<configDir>/plugins`, `daemon.plugins_dirs`, and repeatable CLI `--plugin-dir <path>` flags (each plugin directory contains `<dir>/plugin.toml`, decoded strictly into `PluginManifest` with `id` matching `^[a-z0-9][a-z0-9._-]*$`, optional `version`, `description`, `enabled`, and `category` validated by `IsValidPluginCategory` against `""` [normalized to `"extension"`] | `"acp_adapter"` | `"provider"` | `"models"` | `"workflow"` | `"environment"` | `"ops"` | `"extension"`).
- `${PLUGIN_DIR}` placeholders in command argv, env values, and paths (including `owner_profile_file`, `projects[].root_path`, `quota_override.probe_command`, and `approvals_deny`) expand to the canonicalized plugin directory.
- `PluginManifest` contributes `engines`, `roles`, `optional_profiles`, `models`, `middleware`, `notifications.webhooks`, `scheduled_jobs`, `allow_probe_commands`, `quota_group_map`, `quota_bucket_model_globs`, `quota_buckets`, `swarm_presets`, `projects`, additive deduplicated `approvals_deny` / `stale_terms` / `grandfathered_skills`, and `<pluginDir>/models/*.toml` (supporting both single-profile files and multi-profile `[[profiles]]` files).
- Supports conflict-checked single-owner overrides: `owner_profile_file`, `quota_override` (`PluginQuotaOverride`: `mode`, `probe_command`, `probe_timeout_s`, `probe_cache_ttl_s`, `min_remaining_ratio`, `warn_remaining_ratio`), `execution_override` (`offload_*`), `ship_override` (`policy`, `pr_command`, `merge_command`, `post_ship_hook`), and `server_override` (`compat_status_listen`, `auth_token_file`, `allowed_origins`, `forgejo_webhook_secret_file`, `forgejo_repro_command`); conflicting overrides or duplicate `roles`/`quota_buckets`/`swarm_presets`/`projects` from enabled plugins fail validation.
- **`LoadConfigBundleWithPluginOverrides(configDir, baseModelsDirs, extraPluginDirs, pluginOverrides map[string]bool)`** applies persisted per-plugin enable/disable overrides before merging and cross-validating the bundle (used for both daemon Phase B boot and `PATCH /api/v1/settings` dry-run validation). Discovered metadata is exposed on `Bundle.Plugins []LoadedPlugin` (`ID`, `Version`, `Category`, `Dir`, `Enabled`, `ManifestEnabled`, `Description`, `ProvidedEngines`, `ProvidedModelsCount`, `ProvidedBucketsCount`, `ProvidedPresetsCount`, `ProvidedJobsCount`, `HasCredentials` [true if any provided engine uses `openai_http`]).

**Persisted `UserSettings` (`app_settings` key `user_settings_v1`)**:
- Managed at runtime without daemon restart via `GET|PATCH|DELETE /api/v1/settings`, MCP `ace_settings_get` / `ace_settings_update`, and Settings UI `#settings-sec-runtime` (legacy `#settings-sec-system` / `system` section aliases to `runtime`; out-of-range numeric inputs fail with HTTP `422 invalid_setting`; `GET /api/v1/settings` returns matching `default_*` and `effective_*` hours in `system_info`):
  - `theme` (`everforest-dark` | `everforest-light` | `catppuccin-mocha` | `tokyo-night` | `gruvbox-dark` | `system`), `ui_language` (`auto` | `en` | `ja`), `agent_language` (`default` | `en` | `ja`), `default_mode` (`act` | `ask_plan`), `default_unattended`, `send_key` (`enter` | `ctrl_enter`), `thinking_display` (`collapse_on_reply` | `always_expanded` | `always_collapsed`), `font_scale` (`compact` | `default` | `comfortable`), `code_wrap`, `hide_flow_sessions` (default `true`), `notify_browser`, `notify_sound`.
  - **Frontend Trace Folding (`view_chat.js`, `stream_sync.js`)**: `thinking_display` governs reasoning, tool call, and intermediate output trace display. Completed turns fold thinking blocks, tool calls/outputs, and intermediate prose outputs into one `.trace-summary-block` above the final reply (only the final prose stays expanded; post-reply trailing tool traces collapse separately). Mid-inference folding inside `#live-turn-node` honors the user's pinned state (`live.traceCollapsed` / `live.traceUserPinned`) and preserves per-segment keys across `stream_delta` frames and `hydrateActiveTurn` (`hydrateLiveTurnFromSnapshot`) re-syncs, while individual intermediate outputs toggle independently (`state.collapsedOutputs`, `toggle-trace-output`).
  - Live concurrency overrides (`0` = inherit from `config.toml`): `max_warm_workers` (`<= 16`), `light_concurrency` (`<= 16`), `heavy_concurrency` (`<= 4`).
  - Live learning-loop overrides (default `auto_adjudicate = true`, `full_auto_consolidate = false`, `auto_macro_synthesis = true`, `prune_idle_epochs = 0` = inherit `config.Learning.PruneIdleEpochs`, else `10..1000` validated via `IsValidPruneIdleEpochs`): effective adjudication is `config.Learning.AutoAdjudicate && settings.AutoAdjudicate`; effective full-auto consolidation is `effective.AutoAdjudicate && (config.Learning.FullAutoConsolidate || settings.FullAutoConsolidate)` (so full-auto can never be active while adjudication is off); effective macro synthesis is `config.Learning.AutoMacroSynthesis && settings.AutoMacroSynthesis`. Legacy JSON payloads omitting these keys decode cleanly with defaults (`true`, `false`, `true`, `0`).
  - `review_swarm_enabled` (`ReviewSwarmEnabled`, default `true`): toggles the concurrent lens-only review swarm launched alongside Stage 1 of the 2-stage adversarial review gate (`internal/gate`).
  - `plugin_enabled` (`PluginEnabled map[string]bool`): persisted per-plugin enable/disable overrides (pruned to valid plugin IDs in `NormalizeUserSettings`, dry-run validated via `LoadConfigBundleWithPluginOverrides` on `PATCH /api/v1/settings`, and applied at next daemon restart).
  - `feature_models` across all **5 `AllFeatureSlots`** (`chat`, `flow_agent`, `architect`, `review`, `swarm_lens`), validated against `Bundle` via `ResolveFeatureBinding` with automatic fallback to baseline roles (`ResolveFeatureSlotBaseline`: `chat`/`flow_agent` $\to$ `implementer`, `architect` $\to$ `architect`, `review` $\to$ `reviewer`, `swarm_lens` $\to$ `presets["review"].lenses[0]` $\to$ `presets["explore"].lenses[0]` $\to$ `fast`). `FeatureSlotAllowsReadOnly` permits `read_only` behavior profiles strictly on `review` and `swarm_lens`.
  - Configurable retention, auto-dismiss, and session auto-archive integer-hour fields (validated via `IsValid*` / `NormalizeUserSettings`, converted to seconds via `Effective*Sec`):

| JSON Field | `0` Meaning (Default) | Allowed Override Range | Effective Behavior |
|---|---|---|---|
| `flow_session_retention_hours` | `72h` (3d; `DefaultFlowSessionRetentionHours`) | `1..2160` hours | Auto-deletes inactive flow-created sessions (`source='flow'` or non-empty `flow_node_id`) whose parent flow runs are not `queued`/`running`; cleans scratch dirs, trial skills, and checkpoint git refs (`CheckpointManager.DeleteSessionRefs`), resolves outbox notifications, stops/evicts idle warm ACP workers, and broadcasts WS `session_updated` (`seq: 0`) refresh events. |
| `flow_node_retention_hours` | `168h` (7d; `DefaultFlowNodeRetentionHours`) | `1..2160` hours | Auto-deletes inactive `flow_nodes` and 0-node ghost `flow_runs` whose parent run is not `queued`/`running` (and not active in-memory), removes orphaned managed worktrees/branches under `WithRepoRefLock`, resolves outbox notifications, and broadcasts WS `flow_progress` refresh events. |
| `flow_node_auto_dismiss_hours` | `24h` (1d; `DefaultFlowNodeAutoDismissHours`) | `1..720` hours | Transitions unresolved `failed`/`infra_error`/`skipped` flow nodes to `resolution_state = 'auto_dismissed'` **without overwriting `updated_at`**, resolves matching outbox notifications, and broadcasts WS `flow_progress` refresh events. |
| `session_auto_archive_hours` | `0` (disabled; `DefaultSessionAutoArchiveHours`) | `1..8760` hours | Auto-archives inactive `idle` non-flow user sessions **without overwriting `updated_at`** (excluding sessions with pending `prompt_queue` rows or active `queued`/`running` flow runs linked via `active_flow_run_id` or `origin_session_id`), resolves outbox notifications, stops idle warm ACP workers, and broadcasts WS `session_updated` (`seq: 0`) refresh events. |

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
5. Validate all enums, `mode == "read_only"` (`MaxSingleEditLines` forced to `0`), all globs via `glob.ValidateGlob`, `ValidateEnginesConfig` (`kind` in `acp_stdio|openai_http`; `command` required for `acp_stdio`; HTTP(S) `endpoint` required for `openai_http`; non-negative `max_concurrent_requests`/`max_rpm`/`default_max_tokens`/`read_only_max_tokens`/`activity_timeout_s`; `session_id_header` rejects `authorization`/`x-api-key`/`host`/`content-length`/`content-type`/`transfer-encoding`; `extra_headers` rejects `authorization`/`x-api-key`/`host`/`content-length`/`transfer-encoding` and CR/LF/NUL values), `routing.toml` (`disallow_models` checked via `glob.MatchGlobstar` against every role and optional profile $\to$ `ErrDisallowedModel`; all 4 roles `architect`, `implementer`, `reviewer`, `fast` present; every referenced `engine` in `EnginesConfig.Engines`, `behavior_profile`, and `middleware` ID in `DaemonConfig.Middleware` exists), `LearningConfig` (`validateLearningConfig` + `validateLearningBundleRefs`: optional `adjudicator_engine` and `adjudicator_model` reject control characters/newlines/leading-trailing whitespace, `adjudicator_engine` must reference a defined engine in `EnginesConfig.Engines` [`ErrInvalidConfig`], `adjudicator_model` is checked against `routing.disallow_models` via `glob.MatchGlobstar` [`ErrDisallowedModel`], and optional `adjudicator_effort` is trimmed/lowercased and validated against `low|medium|high|xhigh` [`ErrInvalidConfig`]), `QuotaConfig` (`min_remaining_ratio` in `[0.0, 0.5]`, `warn_remaining_ratio` in `[min_remaining_ratio, 1.0]`, `wait_poll_interval_s` in `0..3600`, `max_wait_s >= 0`, `mode == "command"` requires non-empty `probe_command`, and every `[quota.buckets.<name>]` validates mode, finite non-negative token/cost/pricing limits, `on_soft_daily_limit` in `""|"warn"|"fallback"`, `billing_cycle_day` `0..31`, IANA `billing_timezone`, `fallback_effort` in canonical effort levels, and cross-checks `fallback_engine`/`fallback_model` against defined engines and `disallow_models`), `SwarmConfig` (`max_workers_per_swarm` `0..16`, `max_review_workers` hard cap `0..5` total workers including Anchor, non-negative timeouts/steps/cost/retention, preset `kind` in `explore|plan|review|custom`, `isolation_mode` in `""|blind|shared_board`, review presets strictly `<= max_review_workers` total members [lenses + anchor], member engine/profile/effort/`disallow_models` cross-checks), `max_concurrent_subprocesses >= 0`, `ApprovalsConfig.AllowProbeCommands` (rejects any Hard-Banned binary from §4.1), and `Projects` (unique `id` and `monogram`; `"GN"` rejected as reserved for Projectless General).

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

`ace-lab check-config --config-dir <dir> [--base-models-dir <dir>]... [--plugin-dir <dir>]... [--project-toml <file>...]` validates all TOML files (including drop-in `plugin.toml` manifests, single- and multi-profile `[[profiles]]` `models/*.toml`, and `OWNER_PROFILE.md` budget/stale-term checks threading `DaemonConfig.OwnerProfileFile` into `LinterOptions.OwnerProfileFile` whenever `<dir>/OWNER_PROFILE.md` or a plugin-provided `owner_profile_file` is present), printing a summary on stdout (`exit 0`) or exact file/field error diagnostics on stderr (`exit 1`).

---

## 3. Storage, FTS5 Trigram Safety, Archive Pool & CAS Blobs (`internal/db`, `internal/blobs`)

### 3.1 `modernc.org/sqlite` Driver (`"sqlite"`), Migrations `v1`..`v10` (`CurrentSchemaVersion = 10`) & 3-Pool Concurrency

`internal/db` imports `_ "modernc.org/sqlite"` and opens SQLite databases using the exact driver name **`"sqlite"`** (`sql.Open("sqlite", dsn)` — never `"sqlite3"`), strictly adhering to `file:` URI syntax:

1. **`writer *sql.DB` (Opened FIRST to establish WAL & run migrations)**:
   - DSN: `"file:" + coreDBPath + "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate"`
   - `writer.SetMaxOpenConns(1)` and `writer.SetMaxIdleConns(1)`: serializes all write transactions in Go before entering SQLite, eliminating `SQLITE_BUSY` lock-upgrade deadlocks under 20+ concurrent goroutines.
   - Executes `PRAGMA journal_mode;` (asserts `"wal"`), `PRAGMA foreign_keys;` (asserts `1`), and applies versioned idempotent migrations tracked in `schema_migrations` (`CurrentSchemaVersion = 9`) *before* `reader` opens:
     - **v1 (`0001_v5_core`)**: 12 core tables (`projects`, `sessions`, `attachments`, `checkpoints`, `handoff_cards`, `events`, `events_fts` trigram virtual table + `events_ad` delete trigger, `prompt_queue`, `flow_runs`, `flow_nodes`, `flow_edges`, `outbox_notifications`, `incident_fingerprints`) and secondary indexes.
     - **v2 (`0002_sessions_effort`)**: adds `sessions.effort TEXT NOT NULL DEFAULT ''`.
     - **v3 (`0003_knowledge_proposals`)**: creates `knowledge_proposals` and `idx_knowledge_proposals_status`.
     - **v4 (`0004_app_settings`)**: creates `app_settings(key TEXT PRIMARY KEY, value_json TEXT NOT NULL, updated_at INTEGER NOT NULL)` (persisting `user_settings_v1`, `deleted_project_ids_v1`, `profile_overrides_v1`, `scheduled_job_overrides_v1`, `scheduled_job_runs_v1`, and `sleep_time_consolidation_state_v1`).
     - **v5 (`0005_knowledge_proposals_sources`)**: rebuilds `knowledge_proposals` supporting all 10 `source_kind` values (`gate_recovery`, `review_finding`, `three_strike`, `manual_reflect`, `tool_failure`, `human_unlock`, `visual_failure`, `handoff_error`, `flow_repair`, `post_apply_rollback`), `dimension` (`INV` | `DOM`), `target_kind` (`gate` | `model_profile` | `rule` | `skill` | `fact`), `lint_status`, `critic_verdict` (`CHECK(critic_verdict IN ('pending','pass','fail','skipped'))`), and `status` (`CHECK(status IN ('pending','approved','rejected','applied'))`). Snapshots and restores v7 adjudication columns if already present.
     - **v6 (`0006_projects_default_links`)**: adds `projects.default_linked_project_ids TEXT NOT NULL DEFAULT '[]'`.
     - **v7 (`0007_learning_loop`, `applyMigrationV7LearningLoop`)**:
       - Idempotently adds 3 columns to `knowledge_proposals` via `ALTER TABLE` (`ensureKnowledgeProposalsV7Columns`), **preserving** the existing `critic_verdict` and `status` `CHECK` constraints verbatim: `adjudicated_by TEXT NOT NULL DEFAULT ''`, `adjudicated_at INTEGER`, `adjudication_json TEXT NOT NULL DEFAULT '{}'`.
       - Creates **`activity_epochs`** `(scope TEXT PRIMARY KEY, epoch INTEGER NOT NULL DEFAULT 0 CHECK (epoch >= 0), updated_at INTEGER NOT NULL)` tracking monotonically advancing activity epochs for `"global"` and `"project:<id>"`.
       - Creates **`knowledge_items`** `(id, scope, project_id REFERENCES projects(id) ON DELETE CASCADE, item_kind CHECK IN ('always_on_fact','path_gated_fact','always_on_rule','path_gated_rule','skill','tool_macro'), origin CHECK IN ('manual','config','human_approved','auto_adjudicated','auto_macro'), source_proposal_id REFERENCES knowledge_proposals(id) ON DELETE SET NULL, storage_ref, content_sha256, title, content, cue_or_paths_json, anchor_tokens_json, pinned CHECK (0,1), status CHECK IN ('active','archived'), created_epoch, last_injected_epoch, last_hit_epoch, opportunity_count, last_hit_opportunity, inject_count, hit_count, helpful_count, harmful_count, archive_reason, created_at, updated_at, archived_at)` + `idx_knowledge_items_scope_status(scope, status, item_kind)`.
       - Creates **`tool_macros`** `(id, scope, project_id REFERENCES projects(id) ON DELETE CASCADE, name, description, runner CHECK IN ('shell','exec'), read_only CHECK (0,1), params_schema_json, steps_json, fingerprint_sha256, status CHECK IN ('active','archived'), pinned CHECK (0,1), created_epoch, last_used_epoch, run_count, success_count, fail_count, created_at, updated_at, UNIQUE(scope, name))` + `idx_tool_macros_scope_status(scope, status)`.
       - Creates **`tool_command_log`** `(id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, project_id REFERENCES projects(id) ON DELETE CASCADE, turn_seq, runner CHECK IN ('shell','exec'), command_text, structural_fp, is_error CHECK (0,1), mined_at, created_at)` + `idx_tool_command_log_proj_mined(project_id, mined_at, id)`. Intentionally omits an FK from `session_id` to `sessions` so command telemetry survives flow-session deletion and retention purges.
     - **v8 (`0008_swarm_and_quota`, `applyMigrationV8SwarmAndQuota`)**:
       - Idempotently adds 6 per-node model/fallback routing columns to `flow_nodes` via `ALTER TABLE` (`ensureFlowNodesV8Columns`): `engine_id`, `model_id`, `effort`, `fallback_engine_id`, `fallback_model_id`, `fallback_effort` (`TEXT NOT NULL DEFAULT ''`).
       - Creates **`quota_usage_hourly`** `(bucket, hour_unix, requests, uncached_input_tokens, cached_input_tokens, output_tokens, reasoning_tokens, estimated_usd, updated_at, PRIMARY KEY (bucket, hour_unix))` + `idx_quota_usage_hourly_hour(hour_unix)` (backed by `RecordQuotaUsageHourly`, `SumQuotaUsageHourlyRange`, `PruneQuotaUsageHourly` [95-day retention]).
       - Creates **`swarm_runs`** `(id, origin_session_id REFERENCES sessions(id) ON DELETE SET NULL, primary_project_id REFERENCES projects(id) ON DELETE SET NULL, kind CHECK IN ('explore','plan','review','custom'), preset, isolation_mode CHECK IN ('blind','shared_board'), title, goal, worktree_path, base_head_sha, diff_ref, status CHECK IN ('queued','running','adjudicating','synthesizing','done','partial_done','failed','canceled'), quorum, max_cost_usd, est_cost_usd, anchor_adjudicated CHECK (0,1), digest_json, error_summary, created_at, started_at, finished_at)` + `idx_swarm_runs_origin_status` + `idx_swarm_runs_status_created`.
       - Creates **`swarm_members`** `(run_id REFERENCES swarm_runs(id) ON DELETE CASCADE, member_id, title, role_kind CHECK IN ('lens','anchor'), engine_id, model_id, effort, behavior_profile_id, prompt_focus, status CHECK IN ('queued','running','adjudicating','done','failed','canceled','timed_out'), phase, tool_calls, input_tokens, cached_input_tokens, output_tokens, est_cost_usd, summary_text, error_summary, spilled_blob_hashes_json, started_at, finished_at, PRIMARY KEY (run_id, member_id))` + `idx_swarm_members_run_status`.
       - Creates **`swarm_entries`** `(seq INTEGER PRIMARY KEY AUTOINCREMENT, run_id REFERENCES swarm_runs(id) ON DELETE CASCADE, member_id, entry_kind CHECK IN ('finding','note','question','answer','claim','adjudication'), severity CHECK IN ('','P0','P1','P2','info'), category, file_path, line_start, line_end, symbol, title, detail, evidence_snippet, suggested_fix, confidence CHECK IN ('high','medium','low'), verification_status CHECK IN ('unverified','verified','snippet_mismatch','file_missing','refuted','confirmed'), payload_blob_sha256 REFERENCES attachments(sha256), created_at)` + `idx_swarm_entries_run_seq`.
     - **v9 (`0009_flow_nodes_composite_pk`, `applyMigrationV9FlowNodesCompositePK`)**:
       - Rebuilds **`flow_nodes`** with a composite **`PRIMARY KEY (run_id, id)`** so distinct flow runs may reuse identical node IDs: stages `flow_nodes_v9_new` / `flow_edges_v9_new`, copies all v8 rows, drops the legacy tables child-first (`flow_node_meta` $\to$ `flow_edges` $\to$ `flow_nodes`), renames the staging tables into place, and recreates `idx_flow_nodes_run_status(run_id, status)`.
       - Keeps **`PRAGMA foreign_keys = ON`** for the whole migration (the pragma is never toggled — it cannot change inside a transaction) and finishes with **`PRAGMA foreign_key_check`** (`foreignKeyViolationsTx`), aborting the migration when any violation remains.
       - Rewrites **`flow_edges`** with composite `FOREIGN KEY (run_id, from_node_id|to_node_id) REFERENCES flow_nodes(run_id, id) ON DELETE CASCADE`, copying only rows whose both endpoints resolve to a node inside the same run.
       - Rebuilds **`flow_node_meta`** with `PRIMARY KEY (run_id, node_id)` + composite `FOREIGN KEY (run_id, node_id) REFERENCES flow_nodes(run_id, id) ON DELETE CASCADE` **conditionally, only when the legacy table exists** (`flow_node_meta` is created lazily by `flow.NewFlowEngine` and must stay absent on FlowEngine-less databases); `NewFlowEngine` now creates it with the composite FK.
       - All flow node/edge/meta reads, mutations, and cleanup are `run_id`-scoped (`internal/db/sessions_flow.go`, `internal/flow/{mutate,recovery,store}.go`) so identical node IDs across runs never collide.
       - **v10 (`0010_passkeys_and_shared_drafts`, `schemaV10PasskeysAndDraftsSQL`)**:
       - Creates **`webauthn_credentials`** `(id TEXT PRIMARY KEY, name, public_key_cose BLOB, alg, aaguid, transports_json, sign_count, created_at, last_used_at)` for pure-Go WebAuthn Passkey authentication.
       - Creates **`prompt_drafts`** `(id TEXT PRIMARY KEY, primary_project_id, payload_json, created_at, updated_at)` + `idx_prompt_drafts_created(created_at DESC, id ASC)` preserving original `created_at` and deterministic draft list ordering across browsers.
       - Creates **`session_draft_inputs`** `(session_id TEXT PRIMARY KEY, text, attachments_json, updated_at)` for cross-browser shared unsent session reply buffers.
2. **`reader *sql.DB` (Opened SECOND against live WAL DB)**:
   - DSN: `"file:" + coreDBPath + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=query_only(1)"` (no `journal_mode(WAL)` pragma on read-only connections).
   - `reader.SetMaxOpenConns(max(4, runtime.GOMAXPROCS(0)))`; startup self-check asserts `PRAGMA foreign_keys == 1` and `PRAGMA query_only == 1`.
3. **`archiveReader *sql.DB` (Optional Dedicated Read-Only Archive Pool — NEVER Pool-Level `ATTACH`!)**:
   - SQLite `ATTACH DATABASE` is connection-scoped and breaks across multi-connection `database/sql` pools. Instead, when `cfg.ArchiveDBPath` is configured and exists on disk (`0444` frozen archive), `OpenReadOnlyArchive` opens an independent pool:
     `"file:" + archivePath + "?mode=ro&immutable=1&_pragma=foreign_keys(1)&_pragma=query_only(1)"` (`SetMaxOpenConns(2)`) and asserts both `PRAGMA foreign_keys == 1` and `PRAGMA query_only == 1`.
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
- Whenever a project monogram filter is active, `SearchEvents` additionally applies an exact whitespace-delimited token boundary predicate `instr(' ' || f.project_tokens || ' ', ' proj:' || mono || ' ') > 0` so trigram prefix collisions (e.g. `proj:PF` matching `proj:PFA`) never leak across projects.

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

### 3.4 Atomic `handoff_cards` CAS, `events_fts` Sync & Clean Deletion / Retention / Auto-Archive Sweeps

- **`ConsumeHandoffCard(ctx, sessionID, cardID, nowUnix)`**:
  Executes `UPDATE handoff_cards SET status = 'answered', resolved_at = ? WHERE id = ? AND session_id = ? AND status = 'pending'` on `writer`. If `RowsAffected() == 1`, resolves `outbox_notifications` for `"session:" + sessionID` in the same tx and commits. If `0`, distinguishes `ErrHandoffNotFound` (`404`) from `ErrHandoffAlreadyConsumed` (`409 Conflict`).
- **Transactional `events` + `events_fts` Sync**: `InsertEventTx` enforces `len(summaryText) <= 16384` (returning **`ErrEventSummaryTooLarge`** on overflow with 0 rows committed), inserts `events`, and inserts `events_fts(rowid, ...)` in one transaction; session title `PATCH` and checkpoint `changed_files_text` updates synchronize `events_fts` in the same transaction; `RebuildFTS` runs `DELETE` + `INSERT ... SELECT` + `optimize`.
- **Clean Deletion, Configurable Flow-Session Purge & Idle Session Auto-Archive Sweeps**:
  - `DeleteSession` relies on SQLite FK `ON DELETE CASCADE` (`checkpoints`, `handoff_cards`, `events` $\to$ `events_ad` trigger $\to$ `events_fts`, `prompt_queue`) and `ON DELETE SET NULL` (`sessions.parent_session_id`, `flow_runs.origin_session_id`, `flow_nodes.worker_session_id`, `outbox_notifications.session_id`, `incident_fingerprints.rolling_session_id`). `DeleteFlowRun` transactionally clears `sessions.active_flow_run_id = NULL, flow_node_id = NULL` before deleting `flow_runs`.
  - **`PurgeExpiredFlowSessions(ctx, nowUnix, retentionSec)`** (default `72h` / `FlowSessionRetentionSec = 3 * 86400`; configurable via `UserSettings.FlowSessionRetentionHours` `1..2160`): transactionally deletes inactive flow-created sessions (`source = 'flow'` or non-empty `flow_node_id`, `attention_state NOT IN ('running', 'waiting_exec')`) whose `updated_at <= nowUnix - retentionSec` and whose parent flow runs (referenced via `active_flow_run_id`, `flow_nodes.worker_session_id`, or `flow_nodes.id = sessions.flow_node_id`) are not `queued`/`running`, resolving matching `outbox_notifications` (`session:<id>`) in the same tx and returning `[]ExpiredFlowSession` for post-commit ACP worker eviction, `CheckpointManager.DeleteSessionRefs`, scratch/trial-skill cleanup, and WS `session_updated` broadcast. Normal user sessions are never matched.
  - **`AutoArchiveExpiredSessions(ctx, nowUnix, retentionSec)`** (disabled when `retentionSec <= 0`; configurable via `UserSettings.SessionAutoArchiveHours` `1..8760`): transactionally transitions inactive `idle` non-flow user sessions (`source != 'flow'` and NULL/empty `flow_node_id`, `updated_at <= nowUnix - retentionSec`) to `attention_state = 'archived'` **without overwriting `updated_at`**, strictly excluding sessions with pending `prompt_queue` rows or active `queued`/`running` flow runs linked via `active_flow_run_id` or `origin_session_id`, and resolves matching `outbox_notifications` in the same tx (post-commit daemon sweep stops idle warm ACP workers and broadcasts WS `session_updated`).

### 3.5 Canonical Bare 64-Hex SHA-256 CAS Blobs & 14-Day GC (`internal/blobs`, `internal/db`)

- **Canonical Bare 64-Hex Invariant**: Every SHA-256 persisted in SQLite (`attachments.sha256`, `events.payload_blob_sha256`, `checkpoints.visual_manifest_sha256`, `checkpoints.evidence_blob_hashes_json`, `flow_nodes.visual_manifest_sha256`, `prompt_queue.attachment_hashes`, `sessions.frozen_prefix_sha256`, `swarm_entries.payload_blob_sha256`, `swarm_members.spilled_blob_hashes_json`) MUST be **bare 64-character lowercase hex** (`^[0-9a-f]{64}$`). `NormalizeSHA256Hex(raw string)` strips `"sha256:"` / `"cas:sha256:"` prefixes strictly at external JSON/API boundaries (`evidence.json` `before_blob`/`after_blob`/`diff_blob`/`metrics_blob`) before DB storage, guaranteeing `json_each` GC joins never miss live Visual Evidence or Swarm spilled blobs!
- **`blobs.Store.Put`, Streaming Reads & Startup Hygiene**: `Put` streams uncompressed `crypto/sha256`; compresses payloads `> 16384` bytes with `zstd` (`compression = "zstd"`, `.zst` suffix) except pre-compressed rasters (`image/png`, `image/jpeg`, `image/webp`); writes `<blobs_dir>/tmp/upload-<ulid>`, `Sync()`s the temp file, publishes to `<blobs_dir>/sha256/<hex[:2]>/<hex>.<ext>` via atomic `os.Link` + bucket directory `fsync` (`syncDir`) + `os.Remove` (portable `RENAME_NOREPLACE` no-overwrite semantics), followed by `INSERT INTO attachments ... ON CONFLICT(sha256) DO NOTHING`. On startup, `NewStore` invokes `SweepStaleUploads(DefaultStaleUploadMaxAge, now)` (`1h`) to purge abandoned `tmp/upload-*` files. Reads expose streaming `OpenReader(relPath, compression)` (transparently decompressing `zstd`) and bounded `GetLimited(relPath, compression, maxBytes)` (`Get` defaults to `DefaultMaxInMemoryBlobBytes = 32 MiB`, returning `ErrBlobTooLarge` if uncompressed output exceeds the cap).
- **`GCUnreferencedBlobs(ctx, nowUnix, graceSec)`**: deletes `attachments` older than `14 days` (`DefaultBlobGCGraceSec = 14 * 86400 = 1209600s`) whose bare 64-hex `sha256` is absent from `events.payload_blob_sha256`, `json_each(events.payload_json, '$.attachment_hashes')`, `checkpoints.visual_manifest_sha256`, `json_each(checkpoints.evidence_blob_hashes_json)`, `flow_nodes.visual_manifest_sha256`, `json_each(prompt_queue.attachment_hashes)`, `swarm_entries.payload_blob_sha256`, and `json_each(swarm_members.spilled_blob_hashes_json)`, then unlinks the files on disk.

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
     - Resolves `ResolveCanonicalPath(sessionCtx.WorktreePath, candidate)` not only for path-like strings (`/`, `~`, `.`) **but also for bare relative filenames** (`cat innocent_link` or `cat secret.age` in `WorktreePath`), rejecting any resolved path matching `approvals.deny` via `glob.MatchGlobstar`, OR matching `**/.git/config`, `**/.git/hooks/**`, the daemon's own config/DB/credentials directories (`cfg.ConfigDir`, `filepath.Join(cfg.DataDir, "db")`, `filepath.Join(cfg.DataDir, "credentials")`), or any path registered via `WithProtectedPaths`.
   - **Step E (Direct Non-Shell Execution Contract)**:
     - Validated probes MUST be executed via `exec.CommandContext(ctx, resolvedArgv[0], resolvedArgv[1:]...)` — **NEVER** `/bin/sh -c`!
3. **Symlink-Safe Path, `WithProtectedPaths`, `SkillsMountDir` Read-Only Root & Scratch/Worktree Boundary Checker (`CheckPathAccess`)**:
   - `ResolveCanonicalPath(baseDir, rawPath)` expands `~`, joins relative paths against `baseDir`, walks upward to the deepest existing ancestor via `os.Lstat`, runs `filepath.EvalSymlinks(existingAncestor)`, and re-attaches remaining non-existent leaf segments (`filepath.Clean`). Thus writing `/worktree/evil_link/new_key` where `evil_link -> ~/.ssh` resolves to `/home/u/.ssh/new_key` and is **blocked**!
   - **`WithProtectedPaths(paths ...string)` & Protected Daemon Directories**: `isDaemonProtectedDir` unconditionally protects `<configDir>`, `<dataDir>/db/`, `<dataDir>/credentials/`, and every path registered through `WithProtectedPaths` (storing both the cleaned path and its `EvalSymlinks` target so logical and symlink-resolved forms are both denied on reads, writes, and shell arguments).
   - Enforces `approvals.deny` (`glob.MatchGlobstar`), 3-Strike lock (`ConsecutiveGateFailures >= 3` $\to$ `ErrEditHardLocked`), replan pause (`ReplanRequired` $\to$ `ErrReplanRequired`), Read-Only mode (`ask_plan` / `read_only` $\to$ `ErrReadOnlyMode`), Projectless boundary (`PrimaryProjectID == nil` $\to$ writes strictly inside `canonical(scratch/<session_id>)`, else `ErrOutsideScratchBoundary`), and Project worktree boundary (writes strictly inside `canonical(worktreePath)` excluding `.git/hooks/**` and `.git/config`).
   - **`SessionContext.SkillsMountDir` Read-Only Isolation**: `isAllowedReadRoot` authorizes `AccessRead` inside canonicalized `SkillsMountDir` (`canonicalSkillsMountDir`, rejecting `.` and `/`), while `CheckPathAccess` unconditionally denies `AccessWrite` on `SkillsMountDir`. Sibling files outside `SkillsMountDir` (such as `<driverDir>/passthrough.json` and `<driverDir>/.agents/hooks.json`) are outside the mount root and remain denied.
   - **Managed Project Worktree Read Allowlist**: `isAllowedReadRoot` additionally authorizes `AccessRead` inside the canonicalized **`<DataDir>/worktrees/<primary_project_id>/`** (`canonicalPrimaryProjectWorktreeDir`), derived only from the session's own `PrimaryProjectID` after `isSafePathSegment` rejects empty, `.`, `..`, separator, `..`-containing, and control-character segments. Linked projects and other projects' managed worktrees stay denied, and `AccessWrite` is never widened by this root (deny globs and the project worktree boundary still apply).
4. **Shell Command Guard (`CheckShellCommand`, Scoped Secret/DB Ancestor & Glob Prefix Checks, Two-Tier `strictReadOnly` Hardening) & Hardened `RenderAndValidateMacroStep` (`shell.go`)**:
   - **Scoped Secret/DB Ancestor & Unquoted Glob Static-Prefix Checks (`isAncestorOfSecretOrDB`, `staticGlobDirPrefix`, `checkShellGlobPrefix`)**: On every shell argument candidate, `CheckShellCommand` denies any canonical path that is a strict ancestor of `<dataDir>/credentials/`, `<dataDir>/db/`, or a `WithProtectedPaths` entry (`isAncestorOfSecretOrDB` blocks recursive enumeration of `<dataDir>` or secret parent dirs while `isSharedRootExemptPath` exempts shared OS/mount roots `/`, `/tmp`, `/private/tmp`, `/var/tmp`, `/var`, `/var/lib`, `/home`, `/Users`, `/nix`, `/nix/store`, `/etc`, and `$HOME`, and leaves sibling worktrees such as `<dataDir>/worktrees/<sid>` allowed). When a shell word contains unquoted glob metacharacters (`*`, `?`, `[`), `staticGlobDirPrefix` extracts the static directory prefix before the first wildcard segment and `checkShellGlobPrefix` unconditionally denies it (independent of `blockMutation`) if that canonical prefix falls inside a protected daemon directory or is an ancestor of a protected credential/DB path.
   - **Tier 1 (`block_shell_file_mutation`)**: `CheckShellCommand` always blocks `git push --force` / `-f`, `sudo`/`su`/`pkexec`, host-destructive commands, and any argument resolving into `approvals.deny`. When `block_shell_file_mutation` (or read-only/locked mode) is active, it rejects redirections (`>`, `>>`, `<<`), `tee`, `sed -i`/`--in-place`, `perl -i`/`-pi`, `awk -i inplace`, `patch`, `git apply`, `rm`, `mv`, `cp`, `truncate`, `dd`, and inline script file writes (`python* -c`, `node -e`, `ruby -e` containing mutation primitives).
   - **Tier 2 (`strictReadOnly`: `Mode == "ask_plan" || EditStrategyMode == "read_only" || ConsecutiveGateFailures >= 3 || ReplanRequired`)**: Activated automatically for `ask_plan`, `read_only`, 3-Strike, Replan, and **all Swarm workers**. In addition to Tier 1, it blocks non-`-c` shell script invocations (`sh script.sh` / `bash ...`), blocks script interpreters (`python*`, `node`, `nodejs`, `deno`, `bun`, `ruby`, `php`, `lua`, `perl`, permitting only `--version`/`-V`/`-v`), restricts `curl` strictly to `GET`/`HEAD` (rejecting `-X`/`--request` outside `GET`/`HEAD`, `-d`/`--data*`, `-F`/`--form*`, `--json`, `-T`, `-o`/`--output*`, `-O`, `-K`/`--config`, `--unix-socket`, `file://`), restricts `wget` strictly to `--spider` or `-O -`/`--output-document=-` (`GET`/`HEAD` only), and enforces a strict read-only `git` subcommand allowlist (plus read-only `branch`/`tag`/`remote`/`config` inspection, blocking `-o`/`--output*`).
   - **Over-Long Shell Argument (`ENAMETOOLONG`) Tolerance (`checkShellArgPath`)**: `resolveCanonicalPathWithLogical` wraps `os.Lstat` failures with `%w` so `errors.Is(err, syscall.ENAMETOOLONG)` survives. When a path component exceeds `NAME_MAX` (e.g. a `> 255`-byte `jq` filter or regex that merely looks like a path token), `checkShellArgPath` tolerates the failed `stat` **only** when shell file mutation is blocked (so every remaining argument is a read target, never a write target) and **only after** `checkOverlongShellArgPath` re-applies the security checks to the normalized logical path: `approvals.deny` globs, daemon protected dirs, and git-sensitive paths are still denied strictly, and mutation-capable modes still fail closed.
   - **Hardened `ValidateMacroTemplateStep` & `RenderAndValidateMacroStep`** (sentinel errors `ErrMacroFlagInjection`, `ErrMacroTemplateInvalid`, `ErrMacroMutatingInReadOnlyMode`; `MacroParamSpec` kinds `"ident" | "int" | "rel_path" | "pkg_glob"`):
     1. **Quote-State Template Scanner (`scanMacroTemplateTokens`)**: rejects `{{`/`}}` inside `'...'` or `"..."`, mixed quotes/escapes on placeholder tokens, unclosed quotes, trailing `\`, undeclared placeholders, and raw shell expansions (`TokExpansion`) via dummy render + `LexShell`.
     2. **Flag Prefix Allow/Denylist**: placeholders must appear standalone (`{{name}}`) or as `--flag={{name}}` matching `^--[a-z0-9][a-z0-9-]*=$`, explicitly denying `deniedMacroFlagPrefixes`: `--exec=`, `--exec-path=`, `--eval=`, `--pre=`, `--output=`, `--out=`, `--git-dir=`, `--work-tree=`, `--config-env=`, `--upload-pack=`, `--receive-pack=`.
     3. **Typed Arg Validation & Pre-Render `CheckPathAccess`**: rejects unknown/missing-required args, NUL/`\r`/`\n`, leading `-` (`ErrMacroFlagInjection`), and syntax violations per kind (`pkg_glob` must start with `./` with no `..`); runs `CheckPathAccess` pre-render on `pkg_glob` base dirs (`AccessRead`) and `rel_path` (`AccessRead` if effective read-only else `AccessWrite`).
     4. **Unconditional POSIX Single-Quoting (`quotePOSIXSingle`)**: wraps every substituted parameter value in `'...'` (escaping `'` as `'\''`).
     5. **Post-Render `LexShell` Gate**: rejects empty commands and any `TokExpansion`.
     6. **Read-Only Mode Hardening (`macroReadOnly || sessionReadOnly`)**: mutating macros in `ask_plan`/`read_only` sessions immediately fail with `ErrMacroMutatingInReadOnlyMode`; `checkReadOnlyMacroTokens` peels env assignments and wrappers (`peelShellWrappers`) and blocks interpreters (`sh`/`bash`/etc., `python*`, `node`, `nodejs`, `ruby`, `perl`, `awk`/`gawk`/`mawk`/`nawk`, `sed`) and 23 mutating `git` subcommands (`commit`, `add`, `rm`, `mv`, `tag`, `branch`, `push`, `fetch`, `reset`, `checkout`, `switch`, `merge`, `rebase`, `cherry-pick`, `revert`, `am`, `apply`, `clean`, `stash`, `worktree`, `submodule`, `restore`, `pull`).
     7. **Final `CheckShellCommand`**: runs `broker.CheckShellCommand(effectiveCtx, rendered)` with `BlockShellFileMutation = true` whenever read-only is active.
5. **`PreToolUse` Worker Guard Policy (`internal/acp/hooks.go`, `PreToolUsePolicy`)**:
   - `DenySubagent bool` denies `invoke_subagent` inside Flow/Swarm worker sessions (evaluated after `DisableAllTools` and before the `ask_plan`/`read_only` subagent rules) so nested engine subagents cannot bypass parent orchestration or the tool budget.
   - `CheckToolStepBudget func(toolName string) (allowed bool, reason string)` is consulted for every would-be-allowed tool call (`allowWithBudget`) so a worker can be stopped once its per-turn `MaxToolSteps` budget is spent.
   - `isBuiltInACEMCPServer` accepts both `DefaultMCPServerName` (`"ace"`) and `SwarmMCPServerName` (`"ace-swarm"`) case-insensitively when unwrapping `call_mcp_tool` / `mcp_tool` / `use_mcp_tool` against the built-in `ace_*` allowlists.

### 4.2 Edit Engine (`internal/edit`)

Pure Layer 1 package (zero dependency on `internal/policy`; accepts `type PathAuthorizer func(relOrAbsPath string) error`; sentinel errors `ErrEditExceedsLineLimit`, `ErrInvalidEdit`, `ErrStaleHashline`, `ErrAmbiguousMatch`, `ErrNoFuzzyMatch`, `ErrReadOnlyEditRejected`). Implements an extensible `EditStrategy` interface and `Registry` (`internal/edit/edit.go`) with built-in strategies below. Validates `max(deletedLines, insertedLines) <= maxSingleEditLines` (`ErrEditExceedsLineLimit`), preserves trailing newline style and file mode (`0755`), and writes atomically via same-dir temp file + `fsync` + `os.Rename`:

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

### 4.3 Built-in `ace` MCP Server, In-Process Dispatch & Unix Socket IPC (`internal/mcp`)

- **Transport, In-Process Dispatch & Subprocess IPC**:
  - `acp_stdio` workers spawn the built-in MCP server as stdio command `ace-lab ctl mcp-stdio --session <id>` over Unix domain socket **`<runtime_dir>/ipc.sock`** (`0600` inside `0700` `<runtime_dir>`, `len(sockPath) <= 104` for `SUN_LEN`). Regular and Flow sessions register it as **`"ace"`** (`DefaultMCPServerName`); Swarm worker sessions register the identical server under **`"ace-swarm"`** (`SwarmMCPServerName`) through `BuildBuiltinMCPServerNamed` / `buildCanonicalMCPServers` so concurrent workers never clobber the shared `<appDataDir>/mcp/ace/*.json` server definition file. `openai_http` workers bypass `mcp-stdio` and invoke `Server.CallToolInProcess(ctx, sessionID, toolName, argsJSON)` directly in memory while preserving identical Policy Broker, truncation, CAS spill, and audit guarantees.
  - `mcp-stdio` (`ProxyStdioToUnixIPC`) authenticates to the daemon over `ipc.sock` (`POST http://unix/internal/ipc/mcp`) using environment variables `ACE_LAB_IPC_SOCK`, `ACE_LAB_IPC_TOKEN` (256-bit `crypto/rand` hex capability token), `ACE_LAB_SESSION_ID`, and `ACE_LAB_STEER_DIR`, with bounded concurrent dispatch (`maxProxyConcurrency = 16`). All IPC handlers verify the session Bearer token (`mcp.ExtractIPCSessionID` + `Authenticate`) **before** recording session activity or inspecting request bodies, and deterministically reject request bodies exceeding `MaxIPCBodyBytes` (`1 MiB`) with HTTP `413 Request Entity Too Large`.
  - `WithActivityHook` emits periodic keepalive heartbeats while long-running MCP tool calls execute so the ACP/SSE activity watchdog never false-triggers.
  - **Ephemeral Swarm Isolation (`SessionRuntime.EphemeralNoSessionRow` + `OnBlobSpilled`)**: Swarm workers register ephemeral MCP sessions with `EphemeralNoSessionRow = true`, preventing any DB writes to `sessions`, `events`, or `tool_command_log`, refusing `ace_fact_append` and `ace_request_handoff`, and routing `> 16 KiB` CAS spill hashes through `OnBlobSpilled` into `swarm_members.spilled_blob_hashes_json` so CAS GC preserves spilled tool outputs for active/retained swarms.
  - **Per-Turn MCP Tool-Step Budget (`EnforceMaxToolSteps`, `MaxToolSteps`, `SetSessionToolStepLimit`)**: When `SessionState.EnforceMaxToolSteps == true` and `MaxToolSteps > 0`, `enforceToolStepBudget` counts non-exempt tool calls per turn (resetting `ToolStepsUsed` and `SwarmPostCount` on `AdvanceTurn`, and allowing mid-session tightening via `SetSessionToolStepLimit(sessionID, maxSteps)` such as Swarm Anchor Phase 2's cap of `6` (`anchorPhase2MaxToolSteps`)). `ace_swarm_board` is exempt from `MaxToolSteps` and never increments `ToolStepsUsed`; `ace_swarm_post` is exempt from `MaxToolSteps` but subject to its own runaway cap of **`32` calls per turn** (`maxSwarmPostsPerTurn = 32`); once `ToolStepsUsed` reaches the **80% threshold** (`(maxSteps * 4) / 5`, strictly below `maxSteps`), `toolStepBudgetWarning` appends a concise `[tool-step budget: N/M used; R read step(s) remaining before wrap-up]` notice, and once exhausted (`ToolStepsUsed >= MaxToolSteps`), further counted calls fail closed with wrap-up instructions while still permitting `ace_swarm_post` and `ace_swarm_board`.
  - **Per-Turn MCP Soft Time Budget (`TurnDeadline`, `TurnWarnMargin`, `TurnWrapUpMargin`, `SetSessionTurnDeadline`)**: `SessionState` additionally carries the per-turn soft wall-clock `TurnDeadline` plus `TurnWarnMargin` / `TurnWrapUpMargin` — all three reset to their zero values on `AdvanceTurn` — installed per session via `Server.SetSessionTurnDeadline(sessionID, deadline, warnMargin, wrapUpMargin)` (a zero deadline disables time-budget enforcement, and Swarm members install their per-turn soft deadline via `SetSessionTurnDeadline` immediately after `AdvanceTurn` (because `AdvanceTurn` clears the per-turn fields)). `enforceToolStepBudget` now returns a `toolBudgetSnapshot` (`stepsUsed`, `maxSteps`, `rem`, `warnMargin`, `wrapUpMargin`, `warnTime`) and evaluates the **time-budget wrap-up first — before any `ToolStepsUsed` increment** — denying non-exempt tools fail-closed with `time budget wrap-up (Ns remaining before deadline): stop reading files now, post any remaining findings via ace_swarm_post, and output your concise final summary immediately` whenever `!TurnDeadline.IsZero() && TurnWrapUpMargin > 0 && rem <= TurnWrapUpMargin`. Because that check precedes the step-budget branch, it **also applies when `MaxToolSteps <= 0`** as long as `EnforceMaxToolSteps == true`. `ace_swarm_board` and `ace_swarm_post` stay exempt from both the step budget and the time-budget wrap-up (the post tool still enforcing its `maxSwarmPostsPerTurn = 32` runaway cap), and a non-exempt call that executes while `rem <= warnMargin && rem > wrapUpMargin` appends `toolTimeBudgetWarning` (`[time budget: Ns remaining before deadline; finish reads soon and post verified findings via ace_swarm_post]`) to the tool output.
- **Extensible `ToolRegistry` & 29 Lexicographically Sorted Built-in Daemon Tools (`registry.go`, `tools_*.go`)**:
  - `ToolRegistry.ListToolsForContext(profile, ToolVisibilityContext)` gates tool exposure deterministically: Swarm workers (`IsSwarmWorker = true`) see ONLY `ace_read`, `ace_shell` (under `strictReadOnly`), `ace_macro` (read-only macros only), `ace_swarm_post`, and — when `SwarmIsolationMode == "shared_board"` or `ToolVisibilityContext.SwarmBoardReadable == true` (synced from `SessionState.SwarmBoardReadable`, enabling Anchor Phase 2 `adjudicating` board reads even in `blind` mode) — `ace_swarm_board`.
  - **Core 7 tools** (`minimal` preset exposes 5 tools omitting `ace_fact_append` and `ace_macro`; `read_only` edit mode omits `ace_edit`):
    - `ace_read`: `CheckPathAccess(..., AccessRead)` (including read-only `SkillsMountDir`) $\to$ returns UTF-8 text (prefixed with `line:hash4| ` when `mode == "hashline"`), invoking `WithSkillHitHook` whenever `SKILL.md` or `references/*` under `SkillsMountDir`, `<knowledgeDir>/skills`, or `vendorSkillsDir` is read.
    - `ace_edit`: checks `require_plan_above_files` and `replanRequired` (`isError: true` guiding `<plan>` output if missing), delegates path authorization via `PathAuthorizer` $\to$ `CheckPathAccess(..., AccessWrite)`, runs `internal/edit`.
    - `ace_shell`: checks `CheckShellCommand` (including two-tier `strictReadOnly` hardening), runs in `session.WorktreePath` (`Setpgid: true`, 30s timeout), and records secret-free normalized command telemetry into `tool_command_log` (`recordToolCommandLog`, skipped when `EphemeralNoSessionRow`).
    - `ace_exec`: calls `ExecSubmitter.SubmitOrRun` (`cmd`, `backend`, `lock_class`), returning synchronous output or `{status: "detached_queued"|"detached_running", job_id}` on auto-detach, and logs secret-free `passed`/`failed` commands into `tool_command_log`. `mcpExecAdapter.SubmitOrRun` propagates cancellations (`ExecStatusCanceled`) and infrastructure/transport errors (`ExecStatusInfraError` or non-`*exec.ExitError`) to the caller, while returning `(ExecResult{Status: "failed", ExitCode, Output}, nil)` on normal non-zero command exits (`*exec.ExitError`) so `ace_exec` preserves captured stdout/stderr.
    - `ace_request_handoff`: validates `title` ($\le 120$ runes), `reason`, `2 <= len(quick_replies) <= 4`, unique reply `id`, `1 <= runeCount(label) <= 18`, `intent`, `action_mode`, restricts `run_verify_probe: true` strictly to `intent == "confirm" && action_mode == "send"`, auto-computes `commands[i].risk_badge`, runs **Policy Broker Check #1** (`ValidateReadOnlyProbe`) returning non-fatal `isError: true` on violation, inserts `handoff_cards` (`pending`), publishes via `EventPublisher`, and optionally invokes `WithHandoffOutboxEnqueuer` (`newDaemonHandoffOutboxEnqueuer`, non-fatal on enqueue error) to enqueue a self-describing Tier 1 `type: "handoff", kind: "question"` outbox envelope (matching `GateRunner.emitProbeHandoffCard`).
    - `ace_fact_append` (`standard` preset): supports `scope: "project" | "global"` plus optional structured tags (`cue`, `evidence_ref`, `kind`, `confidence`); project scope is rejected on Projectless sessions, lints via `knowledge.LintFactEntry`, appends under `## Verified Facts (Auto-Appended)` in `<worktree>/.ace/facts.md`, commits under `gitlock.WithWorktreeLock` + `gitlock.WithRepoRefLock`, and upserts a `manual` `knowledge_items` row; global scope appends a ULID-tagged entry to `<knowledge_dir>/facts.md` and upserts a `manual` `knowledge_items` row.
    - **`ace_macro`** (`standard` preset / Swarm worker read-only; **static schema $\to$ zero KV-prefix thrashing**): supports `action: "list" | "inspect" | "run"` (`name`, `args: map[string]string`). Precedence order: (1) deterministic pinned `gate:<name>` shortcuts seeded from `<worktree>/.ace/project.toml` `[[gates]]` (or `WithProjectGatesLoader`; `origin = "config"`, `pinned = true`, `read_only = false`, `runner = "exec"` when `lock_class` is `"heavy"`/`device:*` or `backend == "offload"`, else `"shell"`), (2) active `tool_macros` in `project:<id>`, (3) active `tool_macros` in `global`. `run` validates every step via `policy.RenderAndValidateMacroStep` before executing through shell or `ExecSubmitter`, updates `RecordToolMacroRun` and `RecordKnowledgeItemUsage` on `macro:<id>`, and on success clears `lastToolFailed` for the `Stop` verification nudge (whereas read-only `list`/`inspect` preserve `lastToolFailed`).
  - **7 Flow tools** (`standard` preset, registered via `WithFlowController` / `SetFlowController`; omitted/refused for Swarm workers):
    - Read: `ace_flow_list`, `ace_flow_get`, `ace_flow_wait` (blocks up to 300s, default 120s, returning updated flow run snapshot).
    - Mutating (omitted in `read_only`; refused inside `IsFlowWorker`, `IsSwarmWorker`, `ask_plan`/`read_only` mode, or 3-strike hard lock): `ace_flow_create` (accepts per-node optional `engine`, `model`, `effort`, `fallback_engine`, `fallback_model`, `fallback_effort`; tool and schema descriptions for `title`, `nodes[].title`, and `depends_on` instruct starting **one continuous Flow DAG per implementation task/session**, wiring all nodes through explicit `depends_on`/`edges` without orphans, reusing the run via `ace_flow_add_nodes` for follow-up waves, and writing user-facing titles in the user's configured or conversation language), `ace_flow_add_nodes` (same per-node routing fields; schema instructs preferring it over a second `ace_flow_create` for follow-up/review-fix/verification waves, linking new nodes to prior-wave leaf nodes via `depends_on`, and writing configured-language node titles), `ace_flow_node_action` (`steer` | `retry` | `skip` | `cancel` | `ack`), `ace_flow_cancel`.
  - **7 Swarm tools** (`tools_swarm.go`, registered via `WithSwarmController` / `SetSwarmController`):
    - Coordinator (`standard` preset, allowed in both `ask_plan` and `act`; refused for `IsFlowWorker`, `IsSwarmWorker`, and `EphemeralNoSessionRow`): `ace_swarm_start` (`preset`, `kind`, `title`, `goal`, `primary_project_id`, `worktree_path`, `diff_ref`, `isolation_mode`, `worker_count` [hard cap `<= 5` total workers including Anchor for review, e.g., 4 lenses + 1 concurrent anchor], `include_anchor`, `anchor_adjudicates`, `lenses`, `anchor`, `timeout_sec`, `max_cost_usd`, `quorum`, `wait` [default `true`], `wait_timeout_sec` [default `180`, range `1..300`]; `title` and member `lenses[].title`/`anchor.title` schemas instruct writing concise human-readable titles in the user's configured or conversation language; authorizes `primary_project_id` via `authorizeSwarmProject` against the caller's primary/linked projects and validates/canonicalizes `worktree_path` via `Policy.CheckPathAccess(..., AccessRead)` + `ResolveCanonicalPath` / `ValidateWorktreePath`), `ace_swarm_wait` (default `120s`, max `300s`), `ace_swarm_get` (`include_entries`, `since_seq`, `limit`), `ace_swarm_list`, `ace_swarm_control` (`steer` | `add_member` | `cancel_member` | `cancel`).
    - Member-only (`IsSwarmWorker == true`): `ace_swarm_post` (structured `finding|note|question|answer|claim|adjudication` entry with severity, location, symbol, snippet, fix, confidence), `ace_swarm_board` (`since_seq`, `limit` default `50`, `1..200`; permitted when `SwarmIsolationMode == "shared_board"` or `SessionState.SwarmBoardReadable` / `ToolVisibilityContext.SwarmBoardReadable` is enabled for Anchor Phase 2 `adjudicating` in `blind` mode, strictly refused for non-anchor `blind` members).
  - **8 Workspace Admin tools** (`standard` preset, registered via `WithWorkspaceAdminController` / `SetWorkspaceAdminController`; omitted/refused for Swarm workers):
    - Read: `ace_settings_get`, `ace_project_list`, `ace_project_config_get`.
    - Mutating (omitted in `read_only`; enforced by `checkWorkspaceAdminMutation`: interactive session only — refused for flow/swarm workers, `ask_plan`/`read_only`, 3-strike hard lock, or `ReplanRequired`): `ace_settings_update` (forwarding learning fields `auto_adjudicate`, `full_auto_consolidate`, `auto_macro_synthesis`, `prune_idle_epochs` alongside concurrency/retention/feature_models; `full_auto_consolidate` is accepted as an optional pointer so omitted keys never clear it), `ace_project_upsert`, `ace_project_delete`, `ace_project_config_set`, `ace_session_projects_set` (strictly scoped to the caller's own session).
- **Tool Outcome & Command Telemetry, Skill Hits & Immediate Truncation / `> 16 KiB` CAS Spill**:
  - `recordToolOutcome` emits `tool_failure` (capped at 5 per category per turn, secret- and path-scrubbed) and `tool_recovery` events to feed `knowledge_proposals` reflection; `recordToolCommandLog` captures secret-free commands (`procutil.ScrubSecrets(raw) == raw`) with normalized `structural_fp` into `tool_command_log` for `MineToolMacros` (both skipped when `EphemeralNoSessionRow`). `persistTurnToolOutcomes` and `gate.ReflectFromHistory` skip raw MCP wrapper tool names (`call_mcp_tool`, `mcp_tool`, `use_mcp_tool`, case-insensitive) so wrapper rows never seed duplicate `tool_failure` proposals alongside the inner `ace_*` failure.
  - Every MCP tool result `> 16384` bytes spills full UTF-8 to `blobs.Store` (bare 64-hex stored in `events.payload_blob_sha256` or forwarded via `OnBlobSpilled`) and truncates to `tool_output_max_lines` (`head maxL/2` + `tail`) with a **single truncation banner** between the kept regions: `truncateOutput` slices head/tail from the raw output (never from text that already contains a banner), emits `[Truncated <N> lines (<B> bytes); full output stored in cas:sha256:<hex>]` for line truncation, and caps the joined result to the `16 KiB` inline budget (`splitTruncationBudget`) so the banner is always emitted verbatim once and never cut or duplicated.

---

## 5. ACP Wire Protocol, Drivers, Streaming `TurnTrace`, Hooks & `QuotaGuard` (`internal/acp`, `internal/quota`, `cmd/ace-fake-acp`)

### 5.1 `EngineDriver` Interface, Real ACP Wire Format, Pure-Go `openai_http` Driver & Two-Tier Subprocess Semaphore (`internal/acp`)

`internal/acp.Manager` talks to engines through the extensible `EngineDriver` interface (`driver.go`, with built-in `"acp_stdio"` and Pure-Go `"openai_http"` drivers plus custom registration via `WithDriverFactory`; optional interfaces `EffortUpdater`, `UnattendedSetter`, `InProcessHTTPMarker` [`IsInProcessHTTP() bool`], and `SteerDriver`).

- **Two-Tier Deadlock-Free Subprocess Semaphore (`max_concurrent_subprocesses`, `acp_stdio` only, `manager.go`)**:
  - `DaemonConfig.MaxConcurrentSubprocesses` (`>= 0`; `0` defaults to `max(max_warm_workers+2, 5)`) bounds concurrent `acp_stdio` worker subprocesses.
  - When `cap >= 2`, reserves `reserved = min(cap/2, 2)` permits exclusively for `SubprocessDepth >= 1` nested workers (Swarm members, clean-context reviewers, anonymous selectors, proposal adjudicators), capping `depth == 0` top-level sessions at `cap - reserved` via `acquireSubprocessPermitHandle(ctx, depth)` so a parent turn waiting on a nested child cannot deadlock the subprocess pool. The `SubprocessDepth <= 0 -> 1` normalization is applied by the caller (`SpawnReviewerSession` and the other nested spawners), **not** inside `wrapSubprocessFactory`, so depth `0` genuinely denotes a top-level session.
  - In-process `openai_http` drivers (`IsInProcessHTTP() == true`, `PID() == 0`) bypass the subprocess semaphore completely and are excluded from `ActiveWarmWorkers()` LRU eviction.
- **Session Driver Pinning & Ephemeral Isolation (`PinSessionDriver`, `SessionConfig.PinOnTurnEnd`, `SessionConfig.Ephemeral`)**:
  - `WorkerManager.PinSessionDriver(sessionID string) (unpin func(), ok bool)` pins `sessionID`'s active warm driver against LRU eviction and idle reaping until the idempotent `unpin` closure is called; when `SessionConfig.PinOnTurnEnd = true`, `WorkerManager` atomically pins the driver (and retains its subprocess permit) at turn completion and `PinSessionDriver` adopts that pin without double-pinning so multi-turn orchestration (e.g., Swarm Anchor Phase 1 $\to$ Phase 2 adjudication) executes Turn 2 on the exact warm session/context without spawning a duplicate worker. `SessionConfig.Ephemeral = true` skips persistent `sessions` table lookups/writes.
- **Pure-Go `openai_http` Driver (`internal/acp/openai_http.go`)**:
  - **Shared Per-Engine HTTP/2 Client & Limiter (`openAIHTTPEngineLimiter`)**: Shares a pooled HTTP/2 `*http.Client` (`MaxIdleConnsPerHost = max(maxConc*2, 16)`) and per-engine concurrency semaphore (`max_concurrent_requests`, default `8`) + RPM pacer (`time.Minute / max_rpm` when `max_rpm > 0`). Crucially, the concurrency semaphore is acquired **only** around the upstream HTTP/SSE call and **released before executing MCP tools**, preventing tool waits from starving sibling LLM streams.
  - **Managed Credentials, `api_key_file` Caching & Header Hygiene**: `WithManagedCredentialsDir(dir)` configures `<data_dir>/credentials` on `WorkerManager`; `ResolveManagedCredentialPath(credentialsDir, engineID)` validates `engineID` against `^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$` and returns `<dir>/<engineID>.key`, while `ResolveEffectiveAPIKeyFile` prefers an existing regular non-symlink non-empty managed key file over `EngineSpec.APIKeyFile`. `openAIHTTPEngineLimiter` caches bearer tokens keyed by `(keyCacheGen, path, mtime, size)` (invalidating on read error, empty content, or explicit `WorkerManager.InvalidateAPIKeyCache(engineID)` — bumping `keyCacheGen` so credentials updated/deleted via Settings take effect immediately); resolves `<endpoint>` auto-appending `/chat/completions`; honors optional `session_id_header` and `extra_headers` (pre-validated against reserved auth/host/framing headers).
  - **SSE Streaming, Reasoning Trace & Partial-Stream Cost Estimation**: Sends `stream: true` and `stream_options: {include_usage: true}` (plus `reasoning_effort` when `supports_reasoning_effort = true`; `max_tokens` defaulting to `read_only_max_tokens` [`16384`] for read-only/Swarm turns or `default_max_tokens` [`32768`] otherwise), scans up to `4 MiB` SSE lines (`openAIMaxSSELineBytes`) under an activity watchdog (`activity_timeout_s`, default `300s` $\to$ `ErrActivityTimeout`), streams `delta.reasoning_content` (`agent_thought_chunk`) and `delta.content` (`agent_message_chunk`), preserves `reasoning_content` across tool steps inside a turn while purging prior turns' `reasoning_content` on new user turns when `reasoning_trace_mode == "purge_on_user_turn"` (omitting completely when `"none"`), and parses `prompt_tokens_details.cached_tokens` / `prompt_cache_hit_tokens` & `completion_tokens_details.reasoning_tokens`. If a stream aborts/times out without a usage frame, records conservative output estimates (`outputBytes/4` or `rawSSEDataBytes/4`) via `quota.EstimateCostUSD`.
  - **`reasoning_effort` Pre-Stream HTTP `400` Step-Down Fallback**: When `supports_reasoning_effort = true` and the upstream rejects the requested effort before any SSE frame arrives, `fallbackOpenAIReasoningEffort` steps the outgoing effort down (`max`/`xhigh` $\to$ `high`; `high`/`medium`/`low` $\to$ omit) and re-issues the request, bounded to **2 fallback steps per streaming step** (the retry loop index is decremented with `attempt--`, so an effort step-down never consumes a retry slot but also never resets previously consumed transient retry budget; a single streaming step therefore performs at most 2 effort step-downs — 3 HTTP attempts when no retryable errors occur, and up to `1 + openAIMaxRetries + 2 = 6` HTTP attempts with interleaved `429`/`5xx` retries). The fallback triggers **only** when the HTTP `400` body mentions `reasoning_effort` / `reasoning effort`, so unrelated `400` errors fail fast without any retry or effort change. Rejected `(model, requested_effort)` pairs are memoized on the driver so later steps go straight to the working effort (or omit it) without paying a doomed request first, and the fallback never mutates `CurrentEffort()` / `d.effort`, leaving the user-visible/requested effort intact for subsequent steps and traces.
  - **In-Process MCP Tool Loop, Safe Parallel RO Batching, Guards, Steer & Retries**: Freezes lexicographically sorted MCP tool schemas at `NewSession` (via `mcpSrv.ListToolsForContext`, respecting `DisableAllTools` and `force_tool_choice_auto`), dispatches tools directly via `mcpSrv.CallToolInProcess`, executes batches of `> 1` calls in parallel (up to `openAIMaxParallelTools = 4`) **strictly when every tool is read-only** (`ace_read`, `ace_swarm_post`, or `ace_shell` under `strictReadOnly`), enforces a 12-call loop guard (warn at 3 identical calls, tool-free final synthesis `StopReason: "loop_guard"` at 4), step cap (`40` writable / `25` read-only default; overridable via `MaxToolSteps`/`MaxToolStepsOverride`; warn at `max-1`, tool-free synthesis `StopReason: "max_tool_steps"` at `max`), pre-step budget & quota aborts (`turnCostUSD >= effectiveMaxCostUSD` $\to$ `"max_cost_usd"`; `quota.CheckBeforeTurn` $\to$ `"quota_exceeded"`), 1-shot stop verification nudge on writable non-ephemeral sessions, atomic in-memory `Steer()` (`sess.pendingSteers`, drained up to `openAIMaxSteerFollowups = 5` follow-up cycles), and up to `openAIMaxRetries = 3` retries on HTTP `429`/`502`/`503`/`504` honoring `Retry-After` (`1s..60s`) or `2s/4s/8s` backoff (tripping `Record429WithTTL`/`Record429` if `429` retries exhaust).

  - **Built-in MCP Bridge Wait Budgets & Target-Project Read Scope**: `DefaultSwarmWaitTimeoutSec = 120` is the default `wait_timeout_sec` for `ace_swarm_start` / `ace_swarm_wait` so a blocking swarm wait always returns **below the 180s ACP MCP tool-call timeout** (`<= 150s` recommended when callers override it, `300s` hard schema maximum); `toolSwarmStart` additionally derives a **read-scoped policy context** (`readCtx`) for the resolved target project/worktree so worktree validation and pre-hydration reads authorize against the target project rather than the caller's own project scope.
  - **Soft-Deadline Wrap-Up Wiring, Live Telemetry & Partial-Result Preservation (`manager.go`, `protocol.go`, `turn.go`, `stream_trace.go`)**: `UpdateEvent.Usage` (`*SessionPromptUsage`) carries structured usage streamed live by `session/update` `usage_update` frames, and `liveTurnState.applyUpdate` adopts it while preserving any previously observed `CachedReadTokens` when the incoming frame reports `0`, so live deltas and the finalized `TurnTrace` agree. `SessionConfig.WrapUpMargin` and `TurnRequest.WrapUpMarginOverride` configure the soft-deadline wrap-up window per session and per turn (`managedSession.turnDeadline` + `turnWrapUpMargin`, derived from `turnCtx.Deadline()` at turn start with the per-turn override winning over the session config, and pushed to drivers implementing `SetTurnWrapUpMargin(time.Duration)`). `PreToolUsePolicyLookup` builds a `CheckToolStepBudget` gate for Swarm worker sessions whenever a step budget **or** a wrap-up margin is in effect: it exempts `ace_swarm_post` / `ace_swarm_board` (including `__`-suffixed server-qualified names) **without consuming `turnToolSteps`**, denies fail-closed with `time budget wrap-up (Ns remaining); post verified findings via ace_swarm_post and conclude now.` once `rem <= margin`, and only then applies the `max_tool_steps` check and increments `turnToolSteps`. `RecordMCPToolCall` mirrors each recorded built-in MCP invocation into the live `UpdateEvent` stream as a `tool_call` frame **only for `openai_http` engines** (which emit no native ACP `tool_call` frames), keeping tool-call counts streaming live without duplicating the canonical `activeTurn.tools` trace entry. `openai_http.Prompt` exposes `partialResult(stopReason)` and `WorkerManager.RunTurn` returns terminal failures through `buildErrResult(r)` so deadline/cancel/error paths after `drv.Prompt` preserve spent `ToolCalls`, `AssistantText`, and a finalized `Trace` (including `Trace.Usage`) instead of an empty `TurnResult`.
  - **`openai_http` Soft-Deadline Wrap-Up (`deadline_wrapup`), Live `usage_update` & `runSwarmWrapUp`**: `openai_http` emits live `usage_update` `UpdateEvent`s (`UsageUsed` + `Usage`) whenever the running turn usage changes (after each upstream usage frame and each abort estimate) so the UI shows live token consumption before the turn ends. Once the remaining turn budget drops to or below the wrap-up margin, the driver calls `runSwarmWrapUp("deadline_wrapup", …)` between HTTP steps and after each tool batch (a one-shot `Time budget notice` is also appended when `rem <= 2*wrapUpMargin && rem > wrapUpMargin`). For Swarm workers (`Visibility.IsSwarmWorker`), `runSwarmWrapUp` (also triggered by `max_tool_steps`) performs a **single `ace_swarm_post`-only wrap-up streaming step** — `swarmPostOnlyTools` overrides the frozen tool list via `buildChatRequestBody(…, overrideTools)`, non-post calls receive an explanatory `tool` message so the assistant turn stays valid, and only the allowed posts are counted in `totalToolCalls` — followed by a toolless final synthesis (`runFinalSynthesis(forcedStopReason)`); non-swarm sessions get the plain wrap-up notice and tool-free synthesis.

`internal/acp.Worker` (`acp_stdio`) speaks newline-delimited JSON-RPC 2.0 over subprocess `stdin`/`stdout` matching real `agy acp` / `opencode acp` wire schemas (zero fictional `session/close` RPC):

1. **`initialize` (Request) & Dynamic `EffectiveACPDialect()` Negotiation**:
   - Params: `{"protocolVersion": 1, "clientCapabilities": {}, "clientInfo": {"name": "ace-lab", "version": "0.1.0"}}`.
   - `InitializeResult.AgentCapabilities.Meta` decodes `_meta` dynamically as `map[string]json.RawMessage` (no hardcoded single-vendor struct). Using `cfg.EngineSpec.EffectiveACPDialect()`, `SupportsSystemPromptAppend(namespace)` / `ParsedCapabilitiesForNamespace(namespace)` probes `_meta.<system_prompt_meta_namespace>.systemPrompt.append` (default `"antigravity"`) alongside `result.agentCapabilities.promptCapabilities.{image, audio, embeddedContext}`, and `BuildSystemPromptMetaWithNamespace` serializes the matching `_meta.<namespace>` block on `session/new` / `session/load`. Likewise, `newACPStdioDriver` and `writeAddDirHooksInDir` honor `dialect.AddDirFlag` (default `"--add-dir"`, omitted when `"none"`), `dialect.HooksRelPath` (default `".agents/hooks.json"`), and `dialect.SkillsRelDir` (default `".agents/skills"`).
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
   - `session/load` includes `"sessionId": "<acp_session_id>"`. Response `"sessionId"` is saved in `sessions.acp_session_ref`, and `frozen_prefix_sha256` (bare 64-hex SHA-256 of `staticPrefix + "\x00" + canonicalToolAndServerNamesJSON`; `toolNames` omitted when `DisableAllTools == true`) is saved in `sessions.frozen_prefix_sha256`. When `SessionConfig.DisableAllTools == true` (used by `ProposalAdjudicator`), `buildCanonicalMCPServers` returns `nil`, `SkillsAddDir` is skipped, `PreToolUse` denies every tool (`"tools disabled for isolated critic/adjudicator session"`), and Stop verification nudges are disabled.
   - **Quiet `session/load` Recovery**: when `session/load` fails with a stale/missing provider session — detected by `isSessionLoadNotFoundErr`, which matches only session-scoped phrasing (`session not found`, `no such session`, `unknown session`, `session does not exist`, `session expired`, or `openai_http session ... not found`) and treats JSON-RPC `-32002`/`-32004` as not-found only when the message is empty, session-scoped, `not found`, or `resource not found` (so generic provider errors such as `model not found` or `token expired` are never misclassified and still surface a user-facing `warning`) — the manager transparently runs `session/new` and, on success, logs only a clean line (`acp: session/load not found for session=... provider_sid=...; recovered via session/new`) without publishing a WS `warning` frame. Any other (non-not-found) `session/load` failure that falls back to `session/new` still publishes the ephemeral `type: "warning"` frame (`session/load failed ...; falling back to session/new`), and a failed fallback surfaces the joined error. Stale provider refs are also cleared proactively: in `registerSessionLocked`, when a detached (driver-less) session is re-registered with a different non-empty `EngineID`, the stale `acpSessionID` and `frozenPrefixSHA256` are reset so the next turn starts a fresh `session/new` on the new engine instead of resuming a foreign provider session. Client-side, `stream_sync.js` suppresses WS `warning` frames scoped to a non-empty `session_id` while in draft view, while no session is active, or when the frame belongs to a session other than `activeSessionId`, so background-session warnings never raise global error toasts.
3. **Model, Mode, Clamped Adaptive Effort & Lazy `baselineEffort` Restore (`session/set_model`, `session/set_mode`, `session/set_config_option`)**:
   - `Worker.SessionSetModel` (`session/set_model`) selects the configured model ID on session setup and live model switch, snapshotting cached `configOptions` identity before the RPC and clearing stale cached `CurrentValue` on `configOptions` whenever a model switch completes without an intervening `config_option_update` notification, after which `syncSessionModelAndMode` refreshes cached session metadata (`cacheSessionMeta`); `session/set_mode` synchronizes `ask_plan` / `act`, and `acpStdioDriver.syncSessionModelAndMode` **skips the `session/set_mode("plan")` RPC entirely whenever `DisableAllTools || Ephemeral`** (toolless critic/adjudicator and ephemeral Swarm member sessions) so isolated sessions never mutate engine-side mode state.
   - `EscalateEffortLevel` steps `low -> medium -> high -> xhigh -> max` (unknown defaults to `high`). `clampEffortToSession` maps any target strictly onto an effort value advertised by the live session's `configOptions` (`thought_level` / `reasoning_effort` / `effort`) or `<baseModel>-<level>` `availableModels`, stepping down the ladder so unadvertised levels are never transmitted. If `SessionSetConfigOption` returns JSON-RPC `-32602` on a canonical effort rung (e.g., stale pre-switch `xhigh` rejected by a model that only offers up to `high`), `SetEffort` automatically re-reads the latest config options, steps down the canonical effort ladder (`max -> xhigh -> high -> medium -> low`), and prunes rejected rungs from cached `sessConfigs` (avoiding repeat `-32602` round-trips on warm turns) until accepted or already at `CurrentValue`; when all canonical rungs fail `-32602` on a fixed-effort model, `SetEffort` no-ops and syncs `d.effort` to `curOpt.CurrentValue` (`""`), while still failing closed on non-canonical invalid effort strings.
   - Immediately after `session/new` or `session/load` (before Turn 1's `EffortOverride`), the manager lazily captures `baselineEffort` from `EffortInspector.CurrentEffort` and restores it on subsequent turns whenever `TurnRequest.EffortOverride == ""` via `firstNonEmpty(override, cfg.Effort, baselineEffort)`.
4. **`session/fork` (Request)**:
   - Params: `{"sessionId": "<parent_acp_sid>", "cwd": "<worktree>", "mcpServers": [...]}` (both `cwd` and `mcpServers` mandatory). Used for same-model Read-Only subtasks (`edit_strategy = "read_only"` enforced by Policy Broker); `reviewer` and `ProposalAdjudicator` sessions NEVER use `session/fork` and always run a fresh `session/new`.
5. **`session/prompt` (Request)**:
   - Params: `{"sessionId": "<acp_sid>", "prompt": [{"type": "text", "text": "..."}, {"type": "image", "data": "<base64>", "mimeType": "image/png"}]}` (content-block array; `image` blocks also carry downscaled PNG/JPEGs for Stage B3 `VLMInspector`).
   - When `engine.PreTurnCommand` is configured, `Manager` executes it fail-closed (with `PreTurnTimeoutS`, default 30s) before spawning/prompting the engine (e.g., to wake or verify a local GPU inference service). `WorkerManager.ActiveTurnCount()` tracks live in-flight turns so daemon idle consolidation defers while any turn is active.
6. **`session/cancel` (JSON-RPC Notification — NO `id` field!)**:
   - Wire frame: `{"jsonrpc": "2.0", "method": "session/cancel", "params": {"sessionId": "<acp_sid>"}}`.
7. **Engine $\to$ Client Callbacks, Live `TurnTrace` (`think`, `CachedReadTokens`) & 85% `ContextPct` Pressure Delta (`stream_trace.go`, `turn.go`)**:
   - `session/update` (Notification): streaming text/thought deltas, tool calls, and token usage. `stream_trace.go` accumulates a structured `TurnTrace` (`v=1`, `Phase`, `ThinkingMS`, `DurationMS`, `Reasoning`, `Text`, `ThinkCalls`, `ToolCalls []TurnToolTrace` [including `Kind == "think"`], `Steps []TurnStepTrace` interleaving `thinking` | `tool` | `steer` | `text` with UTF-16 `TextOffset` and `TextLen` on `"text"` steps `tx-N`, `Usage` [including `CachedReadTokens`], `ContextPct`) persisted on turn completion (normalized via `normalizeStepOffsets`; `stripTextSteps` strips stale pre-middleware `"text"` steps if `PostResponse` rewrites text) and broadcast live via `EventBus.PublishEphemeral` as `stream_delta` events (`turn_start` | `turn_reset` | `thought_delta` | `text_delta` | `tool_upsert` | `steer_inject` | `usage` carrying `CachedReadTokens`).
   - **85% `ContextPct` Pressure Delta (`recordTurnContextPressure`, backed by `weak.Pointer[managedSession]` cleanup)**: once per ACP session (resetting on ACP session ID change or when `ContextPct` drops below `85%`), queues `<system-state-delta>context_pressure: 85% window used — prefer ace_macro/targeted ace_read and prepare clean checkpoint or /handoff summary</system-state-delta>` onto the next prompt.
   - `session/request_permission` (Request): replies `{"outcome": {"outcome": "selected", "optionId": "<chosen_option_id>"}}`.
   - `session/questions` (Request): replies `{"answers": {"<qid>": "<answer>"}}`.

### 5.2 Append-Only `<system-state-delta>`, `Unattended` Ledger, `Middleware` & Error-Fingerprint Replan

1. **Append-Only `<system-state-delta>`, `<reanchor>`, `AgentLanguage` & `UILanguage`**:
   - After `session/new`, `StaticPrefix` (`frozen_prefix_sha256`) and `mcpServers` never mutate. Mode switches (`ask_plan` $\leftrightarrow$ `act` — where `WorkerManager.SetSessionMode(..., "act")` appends a delta instructing one continuous Flow DAG per task via `ace_flow_create` + `ace_flow_add_nodes` with explicit `depends_on` edges, user-configured-language flow/node titles, and `ace_flow_wait`), newly matched `paths:` Tier 1 rules, Tier 2 skills (capped at `max_active_skills`), 3-Strike unlock guidance, `code_only` rewind notices, and Projectless promotions append `<system-state-delta>...</system-state-delta>` (`events.kind = 'state_delta'`) + expanded `<reanchor>...</reanchor>` to the outgoing `session/prompt` text block.
   - `Server.buildACPSessionConfig` propagates both `UserSettings.AgentLanguage` (`""` | `"default"` | `"en"` | `"ja"`) and `UserSettings.UILanguage` (`""` | `"auto"` | `"en"` | `"ja"`) into `acp.SessionConfig.AgentLanguage` and `acp.SessionConfig.UILanguage`. During `WorkerManager.RunTurn`, `formatResponseLanguageBlockWithUI(cfg.AgentLanguage, cfg.UILanguage)` appends a prefix-preserving `<response-language>` tail block without modifying `StaticPrefix` or `frozen_prefix_sha256`: when `AgentLanguage` is `"ja"` or `"en"`, it directs final user-facing responses and Flow/Swarm run/node `title` fields (`ace_flow_create`, `ace_flow_add_nodes`, `ace_swarm_start`) into that language (keeping code, IDs, `prompt_spec`, logs, and commit messages in English); when `AgentLanguage` is `""`/`"default"` and `UILanguage` is `"ja"` or `"en"`, it emits a title-only `<response-language>` block for Flow/Swarm titles. When a previously set `AgentLanguage` (or `UILanguage` under default `AgentLanguage`) is cleared on an active/resumable session, `registerSessionLocked` preserves `StaticPrefix` and appends a clean state-delta reset notice (`"Agent response language preference cleared..."` / `"UI title language preference cleared..."`).
2. **`Unattended` Mode & `autonomous_decisions_json` Contract**:
   - Enabling `unattended_mode = true` injects `<system-state-delta mode="unattended">`: for reversible, non-destructive ambiguities, proceed without halting and emit `<autonomous-decision>{"topic":"...","decision":"...","rationale":"...","impact":"low|medium"}</autonomous-decision>` (or auto-select safe defaults on `session/questions`); privileged/destructive/2FA boundaries MUST still call `ace_request_handoff`.
   - Turn completion parses and validates all `<autonomous-decision>` blocks and persists them via `Store.UpsertCheckpointAutonomousDecisions` (`checkpoints.autonomous_decisions_json`, `[{"topic":...,"decision":...,"rationale":...,"impact":...}]`); subsequent `UpsertCheckpoint` / `UpsertTurnCheckpoint` calls preserve existing `autonomous_decisions_json` unless replacement decisions are explicitly supplied, and completion events include them so the SPA renders the `🌙 Unattended` decision list + `[↺ Rewind]` header.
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

### 5.3 Isolated Driver Dir & Skills Mount (`--add-dir`), Sidecar-Locked Steer, Full `Stop` Hook & 1-Retry Recovery

1. **Zero-Worktree-Pollution Driver Dir (`<runtime_dir>/drivers/<ulid>`) & Session Skills Mount (`<runtime_dir>/add-dirs/<safeSID>/.agents/skills/`)**:
   - For each worker instance, `ace-lab` creates an isolated directory **`<runtime_dir>/drivers/<ulid>`** (`0700`) containing `.agents/hooks.json` (`0600`) and `passthrough.json` (when `engine_passthrough` options are configured), passes `--add-dir <runtime_dir>/drivers/<ulid>` to the ACP subprocess (**zero** files written into the git worktree), AND injects `ACE_LAB_IPC_SOCK`, `ACE_LAB_IPC_TOKEN`, `ACE_LAB_SESSION_ID`, and `ACE_LAB_STEER_DIR` into the **ACP worker subprocess's own `cmd.Env`** (in addition to `mcpServers[0].env`).
   - When `!DisableAllTools`, `SessionSkillsAddDir(runtimeDir, sessionID)` stages regular UTF-8 `SKILL.md`, `references/*.md`, and synthesized `ace-macros/SKILL.md` read-only (`0444` files / `0555` dirs) into **`<runtime_dir>/add-dirs/<safeSID>/.agents/skills/`** via `knowledge.StageDriverSkillsDirBestEffort` (isolating individual malformed skills as logged warnings so healthy skills and `ace-macros/SKILL.md` remain mounted and session/Flow startup is never aborted by a single bad skill), passing `--add-dir <addDir>` **only** when `.agents/skills` exists, preserving `PolicyContext.SkillsMountDir` across session CRUD/respawns, recording skill hits via `RecordSkillReadHit` on both MCP `ace_read` and native read tool events, and cleaning up staged dirs on session stop/delete (`stagedSkillsDirs`).
     - `PreToolUse` $\to$ `ace-lab ctl pre-tool-use-hook`: queries `<runtime_dir>/ipc.sock` (`POST /internal/ipc/pre-tool-use`), unwraps `call_mcp_tool`, denies all tools when `DisableAllTools`, default-denies native write/shell tools while permitting safe read-only/orchestration tools unless `disable_native_tools` is active, denies `invoke_subagent` inside Flow/Swarm workers (`DenySubagent`), enforces the per-turn `MaxToolSteps` budget on `acp_stdio` Swarm workers via `CheckToolStepBudget` (always allowing `ace_swarm_post` / `ace_swarm_board` so a worker can still publish findings), and outputs `{"decision":"allow"}` or `{"decision":"deny","reason":"..."}` on `stdout`, preventing fatal `native_shell_deny_fatal` aborts.
     - `PreInvocation` $\to$ `ace-lab ctl pre-invocation-hook`: reads `{"conversationId":"<acp_session_id>"}` from `stdin` for mid-turn steer injection and reports drained steers via `POST /internal/ipc/steer-drained` so live `TurnTrace` records `steer_inject` steps.
     - `PostInvocation` $\to$ `ace-lab ctl post-invocation-hook`: drains mid-turn steer queues with `terminationBehavior: "force_continue"`.
     - **`Stop` $\to$ `ace-lab ctl stop-hook` (`RunStopHook` + `POST /internal/ipc/stop-check`)**: Step 1 drains any queued mid-turn steers (unless `terminationReason == "USER_CANCELED"`). Step 2 queries `POST /internal/ipc/stop-check` (constant-time session Bearer auth, `1.5s` timeout, fail-open) **strictly when** `terminationReason` is `""` or `"NO_TOOL_CALL"`, `!continuationActive`, `executionNum == 0`, `fullyIdle` (`nil` or `true`), and `error == ""`. Daemon `WorkerManager.ShouldNudgeStopVerification` checks `cfg.Learning.StopVerifyNudgeEnabled`, `mode == "act"`, non-`read_only`, `!DisableAllTools`, modified files (`dirtyEditedPaths` or edit tool calls), AND (`lastToolFailed || ReplanRequired`), firing atomically **at most once per turn** (`ms.stopNudgeFiredTurn == curTurnSeq`) and returning `{"decision":"continue","reason":"..."}`. `lastToolFailed` is cleared on successful `ace_exec`, `ace_shell`, or `ace_macro` (`action="run"` only via `isMacroRunAction` / `shouldClearLastToolFailedOnStreamComplete`; read-only `ace_macro` `list`/`inspect` preserve `lastToolFailed`).
2. **Race-Free Mid-Turn Steer Keyed by `acp_session_id` (`.queue` + Separate `.queue.lock`)**:
   - Because `PreInvocation` receives only `conversationId` (`acp_session_id`), steer queues live at **`<runtime_dir>/steer/<safe_acp_sid>.queue`** (`safe_acp_sid` sanitizes non-`[A-Za-z0-9._-]` bytes) and synchronize via `syscall.Flock(lockFd, syscall.LOCK_EX)` on a **separate persistent lockfile `<runtime_dir>/steer/<safe_acp_sid>.queue.lock`** (eliminating the `flock` + `unlink` inode race!).
   - Producer (`delivery == "steer"` while `running` and `acp_session_ref != ""` and `SupportsMidTurnSteer`): acquires `LOCK_EX` on `.queue.lock`, appends `{"text":"..."}\n` to `.queue`, `Sync()`, unlocks. (If `!SupportsMidTurnSteer` or `acp_session_ref == ""`, stores in `prompt_queue` with `mode = "queue"` for automatic next-turn dequeue.)
   - Consumer (`ace-lab ctl pre-invocation-hook`): acquires `LOCK_EX` on `.queue.lock`, reads all `{"text":"..."}` lines from `.queue`, unlinks `.queue` while holding `.queue.lock`, releases `LOCK_EX`, notifies `/internal/ipc/steer-drained`, and writes `{"injectSteps":[{"systemMessage":{"systemMessage":"[User mid-turn steer]: <text>"}}],"terminationBehavior":""}` to `stdout` (or `{}` if no steer queued).
3. **1-Retry Crash/Empty-`SUCCESS` Recovery & Idempotent Stage 1 Pruning**:
   - On JSON-RPC `-32603`, inline upstream API error poison, or empty `SUCCESS` (0 assistant text & 0 tool calls), `ace-lab` reaps the poisoned worker PGID, preserves worktree edits, builds Stage 1 pruned history via `PruneHistoryStage1` (`turns < currentTurn - prune_after_turns` replace `> 20`-line tool outputs with `[Pruned Turn K: N lines, cas:sha256:<hex>; head/tail 10 lines]`, strictly idempotent via `ToolOutput.Pruned` plus a stub header regex guard so already-pruned outputs are never double-spilled or double-wrapped) + `git status --short` / `git diff --stat`, and retries **at most once** in a fresh `session/new` (`2nd` failure $\to$ `attention_state = "errored"`).
4. **Mid-Turn Runtime `429` / `resource_exhausted` Auto-Recovery Replay**:
   - When an in-flight turn encounters a runtime HTTP `429` or `resource_exhausted` error while `wait_on_exhaustion = true`, `WorkerManager.RunTurn` invalidates cached quota probes (`InvalidateCache()`), trips the per-bucket 429 cooldown (`Record429`) if the quota probe lags behind the upstream rate limit, releases the worker while waiting for recovery via `WaitUntilAvailable` (see §5.5), and cleanly replays/retries the turn (up to **5 quota-wait retries per turn**) without ever silently downgrading models.

### 5.4 Cross-Platform PGID Hygiene (`internal/procutil` & `KillWorkerGroup` $\le 2.0\text{s}$), `stderr` Ring & 3-Phase Shutdown

- **Build-Tagged `SysProcAttr` & Resource Hygiene in L0 `internal/procutil/` (Linux + macOS Portability)**:
  - `internal/procutil/pgid_linux.go` (`//go:build linux`): `NewSysProcAttr()` returns `&syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}`; `ConfigureCmdPGID(cmd)` applies it.
  - `internal/procutil/pgid_other.go` (`//go:build !linux`): `NewSysProcAttr()` returns `&syscall.SysProcAttr{Setpgid: true}`.
  - `internal/procutil/pressure_linux.go` / `pressure_other.go`: `ReadSystemPressure(diskPath)` samples `/proc/meminfo` (`MemAvailableBytes` with `MemFree` fallback), `/proc/loadavg` (`LoadAvg1`), `syscall.Statfs` (`DiskFreeBytes = Bavail * Bsize`), and `runtime.NumCPU()` (`CPUs`) for runtime pressure inspection.
  - `internal/procutil/fs.go`: `WriteFileAtomic`, `SyncDir`, and **`PruneGoBuildCache(cacheDir, maxAge, now)`** — safely walks only 2-hex-digit cache buckets via `os.Lstat`, skips symlinks and non-regular files, deletes regular files older than `maxAge` (`7 * 24h`), and returns `(prunedFiles, prunedBytes, err)`.
  - Shared helpers in `internal/procutil/`: `KillProcessGroup` & `PGIDAlive` (`reap.go`), `Ring64K` & `CappedBuffer` (`ring.go`), `ScrubSecrets`, `ContainsProseSecret`, `FormatOutputExcerpt`, `TruncateUTF8Bytes`, `SuffixUTF8Bytes`, `TruncateUTF8Preview`, `TruncateRunes` (`text.go`).
- **64 KiB `stderr` Drain & Activity Watchdog**: Dedicated goroutine drains child `stderr` into `procutil.Ring64K`; watchdog resets `activity_timeout` (default 180s, `300s` for `openai_http`, overridable per engine via `EngineSpec.ActivityTimeoutS`) on every ACP/SSE frame or MCP keepalive heartbeat.
- **`KillWorkerGroup` ($\le 2.0\text{s}$ Budget, Inside `2.5s` SLA)**:
  1. Under `sync.Once`, best-effort writes `session/cancel` JSON-RPC Notification (no `id`) with a **`200ms` deadline** and closes `stdin`.
  2. Sends `syscall.Kill(-pgid, syscall.SIGTERM)`.
  3. Waits on `waitDone` up to **`1.8s`** (`Clock.After(1800 * time.Millisecond)`); on timeout escalates to `syscall.Kill(-pgid, syscall.SIGKILL)` and awaits `<-waitDone`. Total teardown is bounded to **`<= 2.0s`**, leaving zero orphan grandchildren (`syscall.ESRCH`).
- **Leader Lock, LRU Reaper & 3-Phase Graceful Shutdown**:
  - Acquires `LOCK_EX|LOCK_NB` on `<runtime_dir>/leader.lock`. Evicts idle (`> idle_ttl_sec`) or LRU warm `acp_stdio` workers (`>= max_warm_workers`, dynamically adjustable via `UserSettings.MaxWarmWorkers`), skipping any worker with an active turn (`ms.running`) or an in-flight MCP IPC request (`ms.activeMCPCalls > 0`, reference-counted inside `wrapMCPActivityKeepalive` around `POST /internal/ipc/mcp`) across LRU eviction, idle reaping, and idle pinned preemption.
  - On `SIGTERM`/`SIGINT`: Phase 1 stops dequeuing (rejecting new Swarm/consolidation launches with `503`), broadcasts WS `{"type":"reconnect_hint","retry_ms":1500}`, waits up to `grace_seconds` (`30s`); Phase 2 cancels active `SwarmEngine` runs **before** ACP teardown, writes shadow git checkpoints, preserves `prompt_queue`, and runs parallel `KillWorkerGroup` ($\le 2.0\text{s}$) + offload lease `DELETE`; Phase 3 closes HTTP/WS/IPC listeners and SQLite pools cleanly inside `TimeoutStopSec=40s`.

### 5.5 `QuotaGuard`, Per-Bucket `CompositeGuard`, `reset_time` Parsing & Automatic Recovery Waiting (`internal/quota`)

```go
type nestedUsageEnvelope struct {
    Command *struct {
        Data *struct {
            Groups []struct {
                Name    string `json:"name"`
                Buckets []struct {
                    Window            string   `json:"window"`             // e.g. "5h", "weekly"
                    RemainingFraction *float64 `json:"remaining_fraction"` // 0.0..1.0+
                    ResetTime         string   `json:"reset_time"`         // optional RFC3339 / RFC3339Nano
                } `json:"buckets"`
            } `json:"groups"`
        } `json:"data"`
    } `json:"command"`
    Buckets    map[string]*float64 `json:"buckets"`     // schema 2 pre-normalized ratios
    ResetTimes map[string]string   `json:"reset_times"` // schema 2 optional RFC3339 reset timestamps
}

type Status struct {
    Allowed        bool       `json:"allowed"`
    Bucket         string     `json:"bucket"`
    RemainingRatio float64    `json:"remaining_ratio"`
    QuotaWarning   bool       `json:"quota_warning"`
    Reason         string     `json:"reason,omitempty"`
    ResetAt        *time.Time `json:"reset_at,omitempty"`
}
```

- `ValidateAndNormalizeRatio(raw, minRatio float64)`: rejects `NaN`, `±Inf`, or `< 0.0` (`ErrInvalidQuotaRatio`); clamps `> 1.0` to `1.0`; marks exhausted inclusively on **`raw <= minRatio`** (valid `min_remaining_ratio` range `[0.0, 0.5]`, default `0.0` — uses the full quota down to 0% instead of stopping early at 5% $\to$ `ErrQuotaExhausted`).
- `ParseQuotaProbeDetails(data []byte, groupMap map[string]string, minRatio float64) (map[string]BucketSnapshot, error)` (with `ParseQuotaProbeJSON` as the ratio-only wrapper):
  - **Schema 1 (`command.data.groups[].buckets[]`)**: maps group names via `groupMap` (`"Gemini Models"` $\to$ `"agy:gemini"`, `"Claude and GPT models"` $\to$ `"agy:claude"`), validates every window bucket (`5h`, `weekly`, etc.; empty `buckets` $\to$ `ErrInvalidQuotaRatio`), computes the **minimum `remaining_fraction`** across all buckets in that group, and parses RFC3339 / RFC3339Nano `reset_time` into UTC `*time.Time` (empty or malformed `reset_time` values are ignored without failing valid ratio parsing). **Multi-window `ResetAt` rule**: when one or more windows in a group are exhausted (`<= minRatio`), selects the **latest** valid `ResetAt` among all exhausted windows in the group; when no window is exhausted, tracks the lowest-remaining window and breaks ties by earliest `ResetAt`.
  - **Schema 2 (`{"buckets": {...}, "reset_times": {...}}`)**: parses pre-normalized bucket ratios and optional RFC3339 `reset_times` per bucket.
  - **Schema 3 (flat `{"<bucket>": <ratio>}`)**: generic/test fallback.
- **`CommandQuotaGuard`, `BudgetRateGuard` & Per-Bucket `CompositeGuard` (`internal/quota/composite.go`)**:
  - `CommandQuotaGuard.CheckBeforeTurn(ctx, engineID, modelID)` matches `cfg.Quota.BucketModelGlobs` (`glob.MatchGlobstar`) or `engineSpec.QuotaBucket`, caches both ratios and `ResetAt` per bucket for `probe_cache_ttl_s`, populates `Status.ResetAt` on `CheckBeforeTurn` and `Snapshot()`, and implements `CacheInvalidator` (`InvalidateCache()`) to force fresh re-probes within the cache TTL.
  - `BudgetRateGuard` populates `Status.ResetAt` with next UTC midnight (`00:00:00Z`) for daily token/cost caps, 1st of next UTC month (`00:00:00Z`) for monthly token/cost caps, and the 429 cooldown expiry (`until.UTC()`) for `ErrRateLimitCooldown`.
  - **Per-Bucket `CompositeGuard` (`NewCompositeGuard`, auto-selected when `len(cfg.Quota.Buckets) > 0`)**:
    - **Explicit `QuotaBucket` Precedence**: `resolveBucket` checks `engineSpec.QuotaBucket` against configured `cfg.Quota.Buckets` **before** falling back to `ResolveBucket` (`BucketModelGlobs` $\to$ `QuotaBucket`), allowing engines with an explicit `quota_bucket` to route cleanly to their hourly ledger even when model names match generic globs. Unconfigured and `mode == "command"` buckets delegate seamlessly to `defaultGuard`.
    - **SQLite Hourly Ledger (`quota_usage_hourly`) & Billing Cycle Clamping**: Persists per-hour token and USD counters via `HourlyUsageStore` (pruned `> 95 days` in the 15m daemon sweep). Computes billing cycle boundaries using integer `(year, month)` math clamped to each month's actual day count in `billing_timezone` (default `UTC`), and sums rolling 24h usage across `[nowHour - 23h, nowHour + 1h)`.
    - **Evaluation Order & `ErrSoftQuotaFallback`**: Evaluates hard caps first (`monthly_cost_usd_limit` $\to$ `monthly_token_limit` $\to$ `rolling_24h_cost_usd_limit`), then daily cost/token caps. When `soft_daily_limit = true` and `on_soft_daily_limit` is `""` or `"fallback"`, breaching the daily limit returns **`ErrSoftQuotaFallback`** — which deliberately does **not** wrap `ErrQuotaExhausted`, ensuring **`IsWaitableExhaustion(ErrSoftQuotaFallback) == false`** so Flow routing and Swarm collapse switch immediately to `fallback_engine`/`fallback_model`/`fallback_effort` instead of sleeping! When `on_soft_daily_limit == "warn"`, returns `Allowed: true, QuotaWarning: true`.
    - **Per-Bucket `wait_on_exhaustion`, `EstimateCostUSD` & Telemetry**: Exposes `BucketPolicyInspector.InspectBucketPolicy` (honored by `WorkerManager.buildQuotaWaitOptionsFor`), `Record429WithTTL` for `Retry-After`-aware cooldowns, `EstimateCostUSD(promptTokens, cachedPromptTokens, completionTokens, totalTokens int64, pricingInputPerM, pricingCachedPerM, pricingOutputPerM float64) (DetailedUsage, float64)` (clamping `cached <= prompt` and billing `max(0, total - prompt - completion)` reasoning tokens at `pricing_output_per_m`), and `TelemetrySnapshotter.BucketTelemetrySnapshot(ctx)` surfacing daily/rolling-24h/monthly USD, billing cycle boundaries, `cache_hit_ratio_24h`, and fallback policy to `/api/v1/bootstrap` and `/api/v1/ops`.
- **`WaitUntilAvailable` & Runtime Recovery Wiring (`WorkerManager.RunTurn`, `internal/server`, `cmd/ace-lab`, `NodeKindSelect`)**:
  - `WaitUntilAvailable(ctx, guard, engineID, modelID, WaitOptions)` checks quota via `CheckBeforeTurn`. When effective `wait_on_exhaustion = true` (per-bucket override or global TOML default) and the error is waitable (`IsWaitableExhaustion`: `ErrQuotaExhausted` or `ErrRateLimitCooldown`; never `ErrSoftQuotaFallback`), it sleeps in bounded chunks of `min(ResetAt + 2s, 5m)` (falling back to `wait_poll_interval_s`, default `60s`, when `ResetAt` is absent or already elapsed), calls `InvalidateCache()` before each re-probe so early resets are detected promptly, honors `max_wait_s` (`0` = wait indefinitely until recovery or cancellation/stop), tolerates up to 5 consecutive transient `ErrQuotaProbeFailed` errors during recovery polling before failing closed, and interrupts immediately on `ctx.Done()`. Non-exhaustion errors (unknown engine, invalid ratio, initial probe failure) still **fail closed immediately** without waiting.
  - **Zero-Worker Pre-Turn Wait & Live Status**: `WorkerManager.RunTurn`, `internal/server`, and `cmd/ace-lab` perform pre-turn recovery waiting **before** spawning or acquiring an ACP worker (`0` ACP worker processes held while waiting), interrupt immediately on Stop / Cancel (`ctx.Done()`), and emit wait status updates via `OnWait` to `sessions.attention_summary`, `flow_nodes.error_summary`, and Layer-1 status events.
  - **Mid-Turn Runtime `429` / `resource_exhausted` Retry**: on mid-turn `429` / `resource_exhausted` errors, invalidates cached probe state, trips per-bucket 429 cooldown if the probe lags behind the upstream error, waits via `WaitUntilAvailable`, and replays/retries cleanly (up to **5 quota-wait retries per turn**).
  - **`NodeKindSelect` Quota Wait**: `NodeKindSelect`'s pre-selector quota check also waits for recovery when `wait_on_exhaustion = true`.

### 5.6 `cmd/ace-fake-acp` Real-Protocol & Hook-Executing Test Subprocess

Standalone Go binary speaking the exact §5.1 wire schema and executing `--add-dir` `.agents/hooks.json`:
- Spawns stdio `mcpServers` entries with `{name, value}` env pairs so `[FAKE:CALL_MCP:<tool>:<json_args>]` exercises `ace-lab ctl mcp-stdio` $\to$ `ipc.sock` $\to$ `internal/mcp`.
- `[FAKE:WAIT_STEER]`: immediately emits `session/update` readiness frame **`{"kind":"fake_ready","ready":"wait_steer"}`**, then invokes the `.agents/hooks.json` `PreInvocation` command passing `{"conversationId":"<acp_sid>"}` on `stdin` until `injectSteps[0].systemMessage.systemMessage` arrives, echoing the injected steer text in `session/update`.
- `[FAKE:SPAWN_GRANDCHILD_SLEEP:<pidfile>]` and `[FAKE:SPAWN_SIGIGN_GRANDCHILD:<pidfile>]`: spawns child (and for `SIGIGN`, grandchild + great-grandchild after registering `signal.Ignore(syscall.SIGTERM)`), flushes PID(s) with `fsync` to `<pidfile>`, and emits `session/update` **`{"kind":"fake_ready","ready":"grandchild_armed"}`** for zero-sleep PGID `SIGTERM` / `SIGKILL` escalation tests.
- `[FAKE:HANG_STDOUT:<pidfile>]` (writes PID, emits `{"kind":"fake_ready","ready":"hang_stdout"}`, then blocks silently until killed by Activity Watchdog), `[FAKE:HEARTBEAT_STREAM]` (streams periodic `session/update` heartbeats), `[FAKE:STDERR_FLOOD_256K]` (writes 262,144 bytes to `stderr` before returning JSON-RPC result), `[FAKE:MID_JSON_EXIT_137]` (dirties worktree file, writes truncated JSON without `\n`, exits `137`), `[FAKE:INLINE_API_ERROR_ONCE]`, `[FAKE:PRE_TOOL_NATIVE_SHELL]` (runs `.agents/hooks.json` `PreToolUse` command and honors `{"decision":"deny"}`), `[FAKE:ERROR_-32603_ONCE]`, `[FAKE:EMPTY_SUCCESS_ONCE]`.

---

## 6. Execution Backends, Flow DAG, Read-Only `SwarmEngine`, Tier 4 Gate, Visual Evidence & Knowledge (`internal/gate`, `internal/flow`, `internal/swarm`, `internal/visual`, `internal/ship`, `internal/knowledge`)

### 6.1 `ExecutionRouter`, `LocalExecutor` & Real `HttpOffloadBroker` (`internal/gate`)

1. **`ExecutionRouter` (`backend.go`)**:
   - Routes `ExecRequest` across `"local"`, `"offload"`, `"default"`, and custom registered backends, supporting live concurrency adjustments via `SetConcurrencyLimits(light, heavy)` when `UserSettings` changes.
   - **Non-Waking Offload Fallback (`ExecRequest.NoWake`)**: Callers that prefer immediate local execution over Wake-on-LAN latency set `ExecRequest.NoWake = true`. When `HttpOffloadBroker` returns `ExecStatusInfraError` with `HOST_OFFLINE_NO_WAKE`, the router/adapter falls back immediately to `LocalExecutor` without waiting for remote boot.
2. **`LocalExecutor` (3 Isolated Semaphore Classes, 0 ACP Slots Held)**:
   - `lightSem` (default cap `4`), `heavySem` (default cap `1`), and per-device `deviceSems["device:<name>"]` (cap `1`). Acquiring `heavySem` never blocks `lightSem` or unrelated devices.
   - Auto-detach timers (`Clock`-driven): `queue_wait_timeout_s` (`60s` $\to$ `detached_queued`) and `sync_exec_timeout_s` (`180s` $\to$ `detached_running`) transition interactive sessions to `waiting_exec`, release the ACP worker slot, and resume via `EventBus` on job completion; `activity_timeout_s` (`180s` silent hang) kills the job PGID.
3. **`HttpOffloadBroker` (Lease API + `offload` Subprocess)**:
   - **Broker HTTP Contract** (`cfg.Execution.OffloadBrokerURL` manages WoL & leases ONLY):
     1. **`POST /v1/leases`** with JSON body:
        `{"lease_id": "<ulid>", "kind": "flow"|"offload", "owner": "ace-lab:<id>", "ttl_sec": 120, "wake": !req.NoWake, "metadata": {...}}` (`ttl_sec = cfg.Execution.OffloadLeaseTTLSec`, default `120`).
        - **`423 Locked`** (`PAUSED_BY_HUMAN`): immediately returns `ExecOutcome{Status: ExecStatusInfraError}` (`block_no_strike`, `0` strikes added!).
        - **`503 Service Unavailable`**: if `req.NoWake == true`, immediately returns `ExecOutcome{Status: ExecStatusInfraError}` with code **`HOST_OFFLINE_NO_WAKE`** (skipping WoL polling for instant local fallback); if body/code indicates `DRAINING_HUMAN` or `DRAINING_AUTO`, returns `ExecStatusInfraError` immediately; otherwise on `HOST_OFFLINE` (waking via WoL), polls **`GET /v1/status`** and retries `POST /v1/leases` via injectable `Clock`/`PollInterval` up to `offload_wol_grace_s` (`600s`), returning `ExecStatusInfraError` if grace expires.
     2. **Background Lease Heartbeat**: spawns a goroutine ticking at **`ttl_sec / 3`** (`40s` for `120s` TTL) sending **`POST /v1/leases/{url.PathEscape(leaseID)}/heartbeat`** with body `{"ttl_sec": 120}`.
     3. **Guaranteed Lease Release**: `defer`s **`DELETE /v1/leases/{url.PathEscape(leaseID)}`** (using a fresh `5s` cleanup context) on job exit, error, `StopSession` ($\le 500\text{ms}$), or daemon shutdown.
   - **Remote Command Execution (`offload_command`)**:
     - While the lease is active, tokenizes `cfg.Execution.OffloadCommand` (default `"offload run"`) and spawns `exec.CommandContext` directly with `append(baseArgv, "--", "sh", "-lc", req.Cmd)` (`Setpgid: true`), streaming stdout/stderr to the activity watchdog.
     - **Exit Code Classification**:
       - `0`: `ExecStatusPassed`.
       - **`75`** (broker paused/draining/busy), **`78`** (remote host offline), **`255`** (SSH transport failure): **ALL** classified as **`ExecStatusInfraError`** (`infra_error` / `block_no_strike` $\to$ blocks completion with **`0` increment** on `consecutive_gate_failures`).
       - `2` (usage error) or other non-zero exit codes: `ExecStatusFailed` (code/gate failure).

### 6.2 `FlowEngine` Multi-Wave DAG Scheduler & Per-Node Model/Fallback Routing (`internal/flow`)

- **Auxiliary Metadata Table & Extensible `NodeExecutor`**: persists execution details (`backend`, `argv_json`, `env_json`, `started_at`, `finished_at`, `exit_code`, `output_excerpt`, `git_branch`) in `flow_node_meta`, and stores optional per-node routing overrides in the 6 v8 `flow_nodes` columns (`engine_id`, `model_id`, `effort`, `fallback_engine_id`, `fallback_model_id`, `fallback_effort`). Supports built-in node kinds **`agent`**, **`exec`**, and **`select`**, plus custom executors via `WithNodeExecutor`.
- **DAG Validation & Unified MPSC Scheduler Loop (`dag.go`, `executor.go`)**:
  - Validates acyclic graph via Kahn's algorithm (`ErrFlowCycleDetected` $\to$ `422`) and assigns topological `wave_index`.
  - Active runs (`activeRun`) coordinate through a mutex-guarded MPSC queue (`doneQueue` for worker completions, `pendingAdds` for live `AddNodes` batches, `stateTransitions` for live `SkipNode` updates) signaling a buffered `wakeCh` (cap `1`).
- **`agent` vs `exec` Zero-ACP Split, Per-Node Model/Fallback Routing, Auto-Repair Inheritance & `_scratch` Workspaces**:
  - Git-backed nodes allocate `<worktreesRoot>/<project>/<run_id>-<node_id>` on branch `ace/flow-<run_id>-<node_id>` under `WithRepoRefLock`; repo-less nodes allocate `<worktreesRoot>/_scratch/<run_id>-<node_id>`.
  - `agent` nodes run the turn, checkpoint, and **immediately release the worker** before `exec` nodes run on `ExecutionBackend` (`0` ACP workers occupied). `ACPAgentNodeRunner.RunAgentNode` sets `EffortOverride = acp.EscalateEffortLevel(scfg.Effort)` whenever `req.Attempt > 0 || req.Strikes > 0`.
  - **Per-Node Model/Fallback Resolution (`resolveNodeBindingSnapshot`)**: resolves effective `(engine, model, effort, behavior_profile)` per node in strict order: (1) baseline `feature_models.flow_agent` / `[roles.implementer]`, (2) per-node `engine`/`model`/`effort` override (inferring missing engine or model from the catalog/roles and rejecting `disallow_models` and `read_only` profiles), (3) **Strike-2 escalation (`Strikes >= 2`)** switching to the node's `fallback_*` binding or `[roles.architect]`, and (4) **Soft-quota / exhaustion fallback** probing `QuotaGuard.CheckBeforeTurn` and switching on `ErrSoftQuotaFallback` or exhaustion to the node's `fallback_*` binding or the bucket's `BucketPolicy.Fallback*`.
  - **Auto-Repair Routing Inheritance (`node_executors.go`)**: When a failed `exec` node (`consecutive_gate_failures < 3`) spawns/activates a repair `agent` carrying the error excerpt and strike count, repair routing inherits from the `exec` node's spec/row if set, otherwise traverses upstream to inherit the nearest upstream `agent` node's persisted/in-memory routing fields (`engine_id`, `model_id`, `effort`, `fallback_*`); successful repairs emit `flow_repair` telemetry (`recordFlowRepairTelemetry`) and mark the repair checkpoint `passed`.
- **`NodeKindSelect` (Multi-Candidate Selection & Worktree Barrier)**:
  - Requires `>= 2` upstream edges. If exactly 1 upstream candidate passed, uses a **0-token fast path** (`SelectionResult{ZeroToken: true}`); otherwise invokes `gate.Selector` (`ACPAnonymousSelector` with `EvidenceDataBoundaryPrompt` and `POOL_FINALS_SELECT`) subject to a quota guard (`DefaultSelectMinQuotaRatio = 0.30`; waits for recovery via `WaitUntilAvailable` when `wait_on_exhaustion = true`), storing `SelectionResult` in `review_verdict_json`.
  - Automatically skips downstream nodes on failed probe branches feeding a `select` node, auto-supersedes losing failed/skipped upstream branches when `select` completes, and acts as a **worktree selection barrier** in `resolveExecWorktree` (BFS traverses **only** `ChosenID`, never unselected/losing branches).
- **Dynamic Mutations, `OnRunTerminal` Epoch Hook & Lifecycle Sweeps (`mutate.go`, `executor.go`, `recovery.go`)**:
  - `AddNodes` live-injects new nodes/edges into active runs or reopens completed/unblocked-failed runs; `SkipNode` applies live transitions or post-skip reconciliation; `RetryNode` performs an atomic SQLite CAS on `failed | infra_error | canceled | skipped` (superseding prior failed state on green); `StopNode`, `CancelRun`, `ResumeRun`, and `RecoverInterruptedRuns` handle teardown and restart recovery.
  - **`FlowEngine.OnRunTerminal` (`WithOnRunTerminal` / `SetOnRunTerminal`)**: fires **at most once per `flow_run`** when a run transitions from a non-terminal state to `"completed"` or `"failed"` AND `store.CountExecutedFlowNodes(ctx, runID) >= 1` (`done | failed | infra_error`). `newDaemonFlowRunTerminalHook` aggregates touched/edited paths, executed commands (`tool_command_log` + exec nodes), assistant summaries, and 3-strike/rollback flags into `gate.AdvanceActivityEpochAndUsage`.
  - **2-Zone `completed_order`, `resolution_state`, Tiered Failure Outbox & Configurable Retention Sweeps**: `recordNodeFailure` enqueues a secret-scrubbed self-describing `flow_failed` outbox payload (`type: "error"`, `kind: "flow_failed"`, `source`, `title`, `summary`, `body`, `run_id`, `node_id`, `status`, `error`, `run_title`, `node_title`, `project_id`, `node_kind`, `strikes`) linked to `origin_session_id`, keeping retriable failures (`strikes < 3` and `status != "infra_error"`) at `Tier 2` and escalating to `Tier 1` on `strikes >= 3` or `status == "infra_error"`. Assigns monotonic `completed_order` on `done` (Zone 0 history), transitions `unresolved` $\to$ `superseded` / `acked` / `auto_dismissed` (on parent run completion — which also runs `autoDismissPriorFailedRunNodes` across earlier `failed` runs sharing `origin_session_id` — on `CancelRun`, or via `SweepExpiredNodesWithTTL(ctx, autoDismissSec)` — default `24h` / `AutoDismissAfterSec = 86400s`, configurable `1..720h` via `UserSettings.FlowNodeAutoDismissHours`, preserving `flow_nodes.updated_at` so sibling nodes share consistent retention expiry), resolving `outbox_notifications` (`flow_node:<node_id>`) and publishing `flow_progress` on `EventBus`. `PurgeExpiredNodesWithTTL(ctx, retentionSec)` (default `168h` / `FlowNodeRetentionSec = 604800s`, configurable `1..2160h` via `UserSettings.FlowNodeRetentionHours`) transactionally deletes inactive `flow_nodes` whose parent `flow_runs.status NOT IN ('queued', 'running')` and not active in-memory, clears `sessions.flow_node_id`/`active_flow_run_id`, prunes 0-node ghost `flow_runs`, resolves `outbox_notifications`, removes orphaned managed git worktrees and `ace/flow-*` branches under `WithRepoRefLock` (with symlink-escape refusal), and publishes `flow_progress`.

  - **Blocking-Only Failure Semantics & `AutoDismissSessionFailedNodes(ctx, sessionID)`**: unresolved `failed`/`infra_error` nodes only surface as warnings while work cannot continue — either a standalone `failed` run or a session-owned `failed` run/swarm whose origin session is in `blocked` or `errored` state. `FlowEngine.AutoDismissSessionFailedNodes(ctx, sessionID)` runs on normal interactive turn completion (`running` $\to$ `idle` in `routes_sessions_turns.go`) and transitions handled unresolved `failed`/`infra_error`/`skipped` nodes on inactive `failed` flows owned by that session to `resolution_state = 'auto_dismissed'`, resolving matching `outbox_notifications` (`flow_node:<node_id>`) and publishing `flow_progress` on `EventBus`.

### 6.3 Tier 4 `GateRunner`, 3-Stage `VisualEvidence`, Adversarial Review & `ShipPolicy` (`internal/gate`, `internal/visual`, `internal/ship`)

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
     - When B1 & B2 pass and `vlm_self_inspect == true`: if `reviewer.Vision == false`, sets `verdict = "vlm_skipped_no_vision"`; else selects up to `max_vlm_images` (`6`), downscales longest edge to `<= vlm_max_dimension_px` (`1280px`) in pure Go, and calls clean-context `reviewer` (`ACPVLMInspector`) via `session/prompt` image blocks (auto-returning findings to `implementer` up to 2 rounds). When `BundleProvider` is wired on `ACPVLMInspector`, `resolveFeatureSlotReview` applies live `FeatureSlotReview` overrides strictly with **`requireVision = true`** (`applyFeatureSlotReviewBinding(..., true)`), rejecting any override whose resolved binding has `Vision == false` so visual inspection always retains a vision-capable `RoleReviewer` / `BaseCfg`.
3. **2-Stage Adversarial `reviewer`, Concurrent Lens-Only Review Swarm (`SwarmReviewRunner`), `ACPAnonymousSelector`, `ProposalAdjudicator`, `MineToolMacros`, 4-Phase `RunSleepTimeConsolidation` & `post_apply_probes` Rollback**:
   - `ACPReviewer`, `ACPVLMInspector`, `ProposalAdjudicator`, and `ACPAnonymousSelector` all prepend `EvidenceDataBoundaryPrompt` to treat inspected diffs, logs, proposals, and screenshots strictly as untrusted data.
   - Daemon adapters (`newDaemonReviewerBaseConfigWithProfile`, `daemonReviewer`, `daemonFlowSelector`, `daemonFlowAgentRunner`) load session knowledge fail-closed via `knowledge.LoadSessionKnowledge` / `LoadSessionKnowledgeForProject` (threading `knowledge.LoadOptions{OwnerProfileFile: bundle.Daemon.OwnerProfileFile}`), returning an error rather than silently falling back to empty knowledge on read/parse failures.
   - **Dynamic `FeatureSlotReview` & Concurrent Lens-Only Review Swarm (`SwarmReviewRunner`, `WithSwarmReviewer`, `WithSettingsProvider`)**:
     - Clean-context Read-Only `reviewer` runs on `changedLines >= 150`, `sensitive_globs` hit, or `review_strictness == "mandatory"`, escalating Stage 2 `EffortOverride` via `acp.EscalateEffortLevel` when `AdaptiveEffortEscalation` is enabled. `ACPReviewer` dynamically resolves `config.FeatureSlotReview` via optional `BundleProvider` / `SettingsProvider` (`applyFeatureSlotReviewBinding(..., false)`), falling back cleanly to `[roles.reviewer]` / `BaseCfg` when unset or unresolvable.
     - `ACPAnonymousSelector` (`daemonFlowSelector` in `cmd/ace-lab`) resolves live `FeatureSlotReview` on every `Select` via `resolveFeatureSlotReview(&cfg)`: when `BundleProvider` is wired it applies `applyFeatureSlotReviewBinding(&cfg, bundle, settings, requireVision = false, StaticPrefixBuilder)` with `SettingsProvider` (defaulting to `config.DefaultUserSettings()`) and a `StaticPrefixBuilder` rebuilding `StaticPrefix` via `knowledge.BuildKnowledgeStaticPrefix`, so the resolved engine/model/profile and effort take effect per selection while remaining a no-op without `BundleProvider` (preserving `RoleReviewer` / `BaseCfg`).
     - The `ace_swarm_start` schema descriptions advise omitting `engine`, `model`, and `effort` on `lenses` and on review `anchor` specs so the configured `swarm_lens` and `review` feature slots apply.
     - `internal/gate` defines the pure data contract `SwarmReviewRunner` (`RunReviewSwarm(ctx, SwarmReviewRequest) (SwarmReviewResult, error)`) injected via `WithSwarmReviewer` alongside `WithSettingsProvider` (keeping `L5 internal/gate` free of `L6 internal/swarm` imports).
     - Inside `runTwoStageReview` / `runReviewRound`, when `swarmReviewer != nil` and `settings.ReviewSwarmEnabled` is true (default `true` when no `settingsProvider` is wired), a lens-only review swarm (`Preset: "review"`) launches concurrently with Stage 1. A deferred `swarm.join()` guarantees the swarm goroutine is **canceled and joined on every exit path** (including Stage 1 fail/error) **before `AutoReturnFn` runs or `runReviewRound` returns**, eliminating worktree races.
     - Once Stage 1 passes, `swarm.wait(ctx, 30s)` (`reviewSwarmJoinTimeout = 30 * time.Second`) performs a bounded pre-Stage-2 join. Mechanically verified (`verified` | `confirmed`) `P0`/`P1` findings (capped at `12`, line-normalized, and stripped of prompt-control tags via `sanitizeSwarmCandidateField`) are wrapped in **`<untrusted-swarm-candidates>...</untrusted-swarm-candidates>`** preceded by `EvidenceDataBoundaryPrompt` and appended to the Stage 2 prompt for independent adjudication (recording `SwarmRunID` and `SwarmSummary` on `ReviewVerdictRecord`). The integration is strictly **fail-open**: swarm errors, timeouts, or cancellations never fail a review round closed.
   - **`ProposalAdjudicator` (`internal/gate/reviewer.go`)**: spawns an isolated toolless critic (`adj-<ulid>`, defaulting engine/model/effort to `[roles.reviewer]` while honoring optional `[learning]` overrides `adjudicator_engine`, `adjudicator_model`, and `adjudicator_effort`; always enforcing `mode = "ask_plan"`, `edit_strategy.mode = "read_only"`, `MaxSingleEditLines = 0`, and `DisableAllTools = true`; when `adjudicator_effort` is explicitly set to `low|medium|high|xhigh`, honors it verbatim, otherwise falls back to `EffortOverride = acp.EscalateEffortLevel(cfg.Effort)`; `DefaultMaxAdjudicateBatch = 10`) against unadjudicated proposals (and `defer_dirty_worktree` retries once `retry_after_unix <= now`), extracting JSON via `parseAdjudicationDecisions` from direct bare JSON (Tier 1), embedded markdown fenced blocks (Tier 2: ```` ```json ... ``` ```` / ```` ``` ... ``` ````, including single-line prefixed fences; failing closed on unclosed or empty explicit `json` fences, on decision payloads hidden inside non-JSON or header-prefixed unlabeled fences — while still allowing benign non-JSON code/diff fences alongside a single valid decision block — and on conflicting, malformed, or truncated decision payloads in non-fenced text), or outermost balanced JSON `{...}` / `[...]` spans surrounded by brief prose (Tier 3) with strict `DisallowUnknownFields` + EOF decoding and fail-closed multi-candidate validation (accepting empty `[]` only as the sole response/fence, requiring non-empty `proposal_id` per element in bare `[...]` arrays, applying the trailing-garbage guard at any offset, and failing closed with `ErrInvalidAdjudicationResponse` — including a scrubbed truncated preview — on malformed decision-like candidates, truncated payloads, or ambiguous `>1` valid decision blocks), prompting `confidence_score` as an integer `0..100` and decoding it strictly within `[0, 100]` — normalizing `(0, 1)` decimal probabilities (e.g. `0.97 -> 97`) and rounding `[1, 100]` floats while never escalating `1`/`1.0` to `100` and failing closed on out-of-range (`< 0` / `> 100`) or non-numeric values — and enforcing deterministic Go post-critic guards: rejects `LintAutoKnowledgeContent` / `lint_status == "failed"`; enforces `defer_human` (never auto-applying) for `skill`/`gate`/`model_profile`; enforces symmetric clean-worktree preflight on project `.ace/facts.md` (`ErrDirtyWorktreeForAutoFact` $\to$ `outcome: "defer_dirty_worktree"`, `retry_after_unix = now + 900`, `0` commits); enforces `confidence == "high"` + `[GN][INV|DOM]` prefix on global facts; enforces score `>= max(minScore, 85)`, `project_id`, `ValidateAutoRulePathGlobs`, and `<= 60` lines on `rules/auto-<proj>-<slug>-<hash6>.md`; stamps critic-omitted proposals as `defer_human` (`missing_critic_decision` / `empty_critic_response`, `adjudicated_at = now`, incrementing `OmittedByCritic`) so omitted items never re-trigger batches or 15m sweeps; revives matching archived items via `findMatchingArchivedItem` + `RestoreKnowledgeItem`; and cleanly archives/removes disk artifacts on `supersede`.
   - **Fully Autonomous Consolidation (`[learning] full_auto_consolidate` / `UserSettings.FullAutoConsolidate`)**: when effective full-auto is on (gated on effective `AutoAdjudicate`), `ProposalAdjudicator` runs in autonomous mode — `buildAdjudicationPrompt` drops `defer_human` from the verdict enum and demands a decisive `approve`/`reject`/`supersede` for every proposal, the batch query `Store.ListUnadjudicatedProposalsWithOptions(ctx, projectID, limit, nowUnix, includeDeferredHuman = true)` re-adjudicates pending proposals previously parked as `defer_human` (still excluding resolved rows and future `defer_dirty_worktree` backoff rows), and every guard that would escalate instead rejects with one of the concrete guard reasons actually emitted by `internal/gate/reviewer.go`: `critic_deferred_human_full_auto`, `unknown_critic_verdict_full_auto`, `missing_critic_decision_full_auto`, `empty_critic_response_full_auto`, `unsupported_auto_target_kind`, `fact_below_auto_approve_score`, `rule_below_auto_approve_score`, `skill_below_auto_approve_score`, `knowledge_dir_unset`, `apply_failed: ...`, `apply_rule_failed: ...`, and `apply_skill_failed: ...` (plus `skill_auto_lint: ...` and `skill_missing_title_or_lesson` inside `adjudicateSkillProposal`). All fail-closed safety linters (`LintAutoKnowledgeContent`, catch-all glob rejection, `MaxRuleLines`) stay enforced, `defer_dirty_worktree` backoff (`retry_after_unix = now + 900`) is preserved, unscoped auto-rules (no `paths:`) become allowed while explicit globs are still validated via `ValidateAutoRulePathGlobs`, and `skill` proposals are applied autonomously by `adjudicateSkillProposal` at `max(minScore, 85)` (rejecting on `skill_below_auto_approve_score`, `knowledge_dir_unset`, `skill_auto_lint: ...`, or `apply_skill_failed: ...`) instead of deferring to a human.
   - **Daemon Idle Consolidation & `defer_human` Revisit**: `maybeRunIdleConsolidation` computes `fullAutoEnabled = effective AutoAdjudicate && (settings.FullAutoConsolidate || daemon.Learning.FullAutoConsolidate)` and probes `Store.ListUnadjudicatedProposalsWithOptions(ctx, "", 1, nowUnix, fullAutoEnabled)`, so a fully autonomous daemon re-triggers sleep-time consolidation for `defer_human`-parked proposals that would otherwise never be revisited.
   - **`MineToolMacros`, `AdvanceActivityEpochAndUsage` & 4-Phase `RunSleepTimeConsolidation` (`internal/gate/runner.go`)**:
     - `MineToolMacros` mines up to 500 unmined `tool_command_log` rows per project (filtering `< 24B`, trivial binaries, secrets, expansions, redirects, denied flag prefixes; requiring `>= MacroMinOccurrences` across `>= 2` distinct turns and `>= 80%` success rate; generalizing into typed placeholders; dry-running `policy.RenderAndValidateMacroStep`; capping at `MaxActiveMacrosPerProject`; pruning `14d` / `5000` rows).
     - `AdvanceActivityEpochAndUsage` increments `"global"` / `"project:<id>"` `+1` per substantive interactive turn or terminal `flow_run` (`0` wall-clock decay), updating exact-glob `opportunity_count` for `path_gated_*` items, lexical anchor hits for `always_on_fact`, and `harmful_count` on 3-strike/rollback turns.
     - `RunSleepTimeConsolidation` runs 4 phases with optional `ConsolidationDeps.OnProgress` callbacks reporting phase transitions and per-batch progress (`batchIdx/maxBatches` and outcome counts) for live job status tracking and WS `consolidation_updated` broadcasts — **(1) Orient** (idempotently runs `SyncDiskKnowledgeToLedger` when `!DryRun` using `os.OpenRoot`/`os.Lstat` symlink refusal to backfill pre-existing on-disk global `facts.md`, `rules/*.md` [`origin = "config"` for `<configDir>/rules`, deduplicated via `sameDiskDir`], `skills/*/SKILL.md` [skipping `scripts`/`.agents`], and registered projects' `.ace/facts.md` into `knowledge_items` [`SyncedDiskItems`], skipping unregistered `project:` rules/skills, strictly isolating project-scoped consolidation from `"global"`, deduplicating by ID and per-scope `content_sha256` without clobbering active counters or archived tombstones, and refreshing active path-keyed `rule:*`/`skill:*` content/globs/anchors on in-place disk edits while preserving provenance and counters; then reads epochs & counts), **(2) Gather Signal** (`ReflectFromHistory` + `MineToolMacros`), **(3) Consolidate** (bounded multi-batch `ProposalAdjudicator.Adjudicate` drain honoring `ConsolidationRequest.MaxAdjudicateBatches` [default `maxConsolidationAdjudicateBatches = 5` batches / 50 proposals per pass when `0`; `POST /api/v1/ops/consolidate` accepts `0..20`], reporting per-batch adjudication progress via `ConsolidationDeps.OnProgress` and logs [`batchIdx/maxBatches` and outcome counts] and breaking early on partial batch, 0 progress, or `OmittedByCritic >= Inspected`), **(4) Prune & Index** (hard-GC expired archived tombstones at `2 * idleEpochs` *before* soft-archiving newly stale/net-harmful/`CheckFactPathGrounding` dead-path unpinned auto items [skipping dirty worktrees into `SkippedDirtyArchivalIDs`] and stale/net-harmful unpinned auto `tool_macros`). Non-dry-run runs enforce single-flight exclusion via `gate.ErrConsolidationInProgress` (synchronous `async: false` API callers return `409 Conflict` `consolidate_in_progress`, async callers idempotently return the existing `202 Accepted` running job, and periodic daemon sweeps skip quietly). `DryRun = true` performs `0` disk/git/DB/ACP mutations.
   - `post_apply_probes`: captures `pre_apply_ref`, runs `apply_cmd` $\to$ `probe_cmd`; on failure substitutes safe single-token `{pre_apply_ref}` into `rollback_cmd` (`0` exit $\to$ `rolled_back` + strike; non-zero rollback exit $\to$ urgent Tier 1 `HandoffCard` with `pre_apply_ref`).
   4. **2-Tier Checkpoints (`ACE_SHADOW_INDEX`, `refs/ace/cp/`, `ace-refs.lock`), Rewind & `ShipPolicy` (`internal/ship`)**:
   - Under `gitlock.WithWorktreeLock`, builds temporary index `GIT_INDEX_FILE=<runtime_dir>/ACE_SHADOW_INDEX-<ulid>`, skips `> 2 MiB` files, build outputs (`target/`, `build/`, `.gradle/`, `node_modules/`, `*.apk`, `*.img`), `result` symlinks, and submodules (logging `skipped_paths_json` and `agent_created_untracked_json`), runs `git write-tree`, then acquires `gitlock.WithRepoRefLock` (`<git-common-dir>/ace-refs.lock`) for `git update-ref refs/ace/cp/<session_id>/<turn_seq> <tree_sha>` and 20-turn / 7-day ref GC. On flow-session purge, `CheckpointManager.DeleteSessionRefs(ctx, worktreePath, sessionID)` acquires `WithRepoRefLock` to delete all `refs/ace/cp/<sanitized_session_id>/*` refs (returning cleanly if the path is absent or not a git repository).
   - Implements `preview` + 3 Rewind modes (`code_only`, `both`, `context_only`) and `ShipPolicy` (`NoopShipper` on Projectless; `local_commit`, `pr_review`, `auto_merge`).

   ### 6.4 3-Layer Knowledge Linter, Clean-Worktree Preflight, Structured Facts & Skills Staging (`internal/knowledge`)

   - **Layer A (`OWNER_PROFILE.md`, `rules/*.md`, `skills/*/SKILL.md`)**:
   - `OWNER_PROFILE.md` resolves with strict **3-tier precedence** across `LoadSessionKnowledge*` / `ReadKnowledgeInventory` (`LoadOptions.OwnerProfileFile`): (1) `<knowledgeDir>/OWNER_PROFILE.md` (user-edited copy wins), (2) plugin/config `OwnerProfileFile` (`DaemonConfig.OwnerProfileFile`), (3) `<configDir>/OWNER_PROFILE.md`. `LintKnowledgeDir` threads `LinterOptions.OwnerProfileFile` (populated by `LinterOptionsFromConfig`): when `<dir>/OWNER_PROFILE.md` is absent and `opts.OwnerProfileFile` is set, `lintOwnerProfile` rejects symlinks (`ErrSymlinkRejected`) and lints the fallback file relative to its own directory against the `<= 800` estimated token cap and the **joint always-on budget** (`OWNER_PROFILE.md + unconditional rules <= 2400` tokens). `rules/*.md` enforces `<= 60` lines (`ParseRuleFrontmatter` parses `project:` and `paths:` YAML frontmatter).
   - `skills/*/SKILL.md` enforces `<= 150` lines (`WriteSkillWithOptions` / `DeleteSkillWithOptions` — with `WriteSkill` / `DeleteSkill` as zero-option wrappers — handle human-approved skill curation, proposal approval, and archive/restore under `.knowledge.lock`, checking prose secrets via `procutil.ContainsProseSecret` and forwarding `configDir` and `LinterOptions` into staged `LintKnowledgeDir` validation so `cfg.GrandfatheredSkills`, `cfg.StaleTerms`, and relative Markdown links from `<configDir>/OWNER_PROFILE.md` or `<configDir>/rules/*.md` are enforced with 0 disk writes on failure; `cfg.GrandfatheredSkills` enforces `<= baseline` zero net growth), blocks `cfg.StaleTerms`, persistent `/tmp/` paths, secret markers (`AGE-SECRET-KEY-1`, `-----BEGIN`, `/run/secrets/`, `.ssh/id_`), and broken relative links, plus hygiene warnings (`hygiene.go`) for missing trigger cues or unreferenced scripts.
   - **Autonomous Learning Hygiene (`hygiene.go`)**: `LintAutoKnowledgeContent` rejects invalid UTF-8/NUL, `procutil.ContainsProseSecret` hits, secret markers, prompt-boundary tags (`</system`, `<system-state-delta`, `<reanchor`, `<autonomous-decision`, `<available_skills`, `<!--`), `http://`/`https://` URLs, `curl`/`wget`, and `| sh`/`| bash`. `ValidateAutoRulePathGlobs` rejects empty or catch-all globs (`*`, `**`, `**/*`, `./**`, `*/*`). Canonical `knowledge.IsPathGatedFactCue` classifies scoped path-glob fact cues (trimming whitespace, requiring `*` or `/`, passing `glob.ValidateGlob`, and passing `ValidateAutoRulePathGlobs` to reject catch-all globs), shared consistently across `ParsePathGatedFacts`, `ace_fact_append`, `ProposalAdjudicator`, proposal approval, and `AdvanceActivityEpochAndUsage`. `ExtractAnchorTokens` extracts deterministic sorted technical tokens (`>= 4` chars, excluding stopwords). `CheckFactPathGrounding` verifies each glob's concrete literal non-glob prefix (`extractLiteralGlobPrefix`) still exists on disk under `repoRoot` (`os.Stat`).
   - **Layer B (`skills/*/references/*.md`, Global `<knowledge_dir>/facts.md` & `<repo>/.ace/facts.md`)**:
   - `references/*.md` are preserved untruncated; single file `> 400` lines or skill total `> 1,200` lines emits a **non-blocking `LintWarning`** only.
   - Both global facts (`<knowledge_dir>/facts.md`, ULID-tagged `global:<ulid>`, max 200 entries / 32 KiB, `FormatGlobalFactText` for `[GN][INV|DOM]`, `RemoveGlobalFactLine`) and project `.ace/facts.md` support structured metadata tags (`[cue: ...] [ev: ...] [kind: ...] [conf: ...]`); facts whose `cue:` tag satisfies canonical `knowledge.IsPathGatedFactCue` are compiled into dynamic `PathGatedRules` injected only when matching files are touched.
   - **Symmetric Clean-Worktree Preflight (`CheckCleanRepoForFactCommit` $\to$ `ErrDirtyWorktreeForAutoFact`)**: enforced under `WithWorktreeLock` + `WithRepoRefLock` for **both** `AppendStructuredFact` (`opts.RequireCleanWorktree`) and `RemoveProjectFactLine` (`requireClean = true`), verifying (1) attached `HEAD` (`git symbolic-ref -q HEAD`), (2) zero git sequencer markers (`MERGE_HEAD`, `CHERRY_PICK_HEAD`, `REVERT_HEAD`, `rebase-merge`, `rebase-apply`), (3) clean `.ace/facts.md`, and (4) clean staged index (`git diff --cached --quiet`).
   - `UndoFactCommit` verifies commit age `< 7 days` (`Clock.Now()`) touching only `.ace/facts.md` and runs `git revert --no-edit <sha>` under `WithWorktreeLock` + `WithRepoRefLock` (`git revert --abort` + `ErrFactUndoConflict` / `409 Conflict` on conflict).
   - **Layer C (`vendor-skills/**`, Ephemeral Trial Lane & `StageDriverSkillsDir` / `StageDriverSkillsDirBestEffort`)**:
   - `vendor-skills/` is exempt from the 150-line cap, verified Read-Only (`mode.Perm() & 0222 == 0`, i.e. `0444`, zero symlinks) and scanned for secret markers. `POST /api/v1/skills/trial` validates prose `SKILL.md` via `validateStagedSkillProse` (including `procutil.ContainsProseSecret`) before mounting `0444` into `<runtime_dir>/ephemeral/<session_id>/<skill>/SKILL.md` and purging on session close.
   - `StageDriverSkillsDir` recreates `<skillsMountDir>` with `0444` files and `0555` dirs (bottom-up), copying only regular UTF-8 `SKILL.md` and `references/*.md` matching `primaryProjectID` (rejecting symlinks, NUL, `#!` shebangs, and `procutil.ContainsProseSecret` hits; omitting `scripts/` and `.agents/`; deleting shadowed vendor slugs when a knowledge override is project-scoped or invalid; and removing stale `<skillsMountDir>` on fatal staging errors), and synthesizing `ace-macros/SKILL.md` when active macros exist. Interactive and Flow session mounts call `StageDriverSkillsDirBestEffort`, which isolates per-skill validation errors into non-fatal warnings so healthy skills and `ace-macros/SKILL.md` remain mounted.
- **Inventory & Staged Atomic Writes (`loader.go`)**:
  - `ReadKnowledgeInventory` inspects owner profile, rules, skills, global/project facts, token budgets, and lint findings for `GET /api/v1/knowledge`. `WriteOwnerProfile`, rule write/delete operations, and `WriteSkillWithOptions` / `DeleteSkillWithOptions` acquire `<knowledge_dir>/.knowledge.lock`, lint the staged state (forwarding `configDir` fallbacks and `LinterOptions`) against the joint always-on budget, and commit atomically.

### 6.5 Dedicated Read-Only `SwarmEngine` (`internal/swarm`, `L6`)

`internal/swarm` is a standalone `L6` orchestration engine physically decoupled from `internal/flow` (zero import of `internal/flow`) dedicated strictly to parallel read-only exploration, planning, and adversarial review:

1. **Persistence & Ephemeral Member Isolation (`types.go`, `store.go`, `engine.go`)**:
   - Persists runs in `swarm_runs`, member snapshots/usage/CAS spill hashes in `swarm_members` (`spilled_blob_hashes_json`), and board entries in `swarm_entries`.
   - Every member runs on an ephemeral read-only session (`EphemeralNoSessionRow = true`, `edit_strategy.mode = "read_only"`, `MaxSingleEditLines = 0`, `BlockShellFileMutation = true`, `strictReadOnly` shell hardening, `0` rows inserted into `sessions`, `events`, or `tool_command_log`, and `OnBlobSpilled` appending bare 64-hex spill hashes onto `swarm_members.spilled_blob_hashes_json`). Cloned Swarm member profiles unconditionally force **`prof.EnginePassthrough.DisableNativeTools = true`** so Swarm workers route all tools strictly through MCP (never native engine tools). MCP session registration sets **`EnforceMaxToolSteps = (engineSpec.Kind != "openai_http")`** and `MaxToolSteps = plan.maxSteps` so `acp_stdio` Swarm workers are bounded at the MCP layer while `openai_http` workers enforce their step cap inside the in-process tool loop.
2. **Zero-Token Pre-Hydration & Shared KV Prefix (`prehydrate.go`)**:
   - Before launching workers, gathers workspace context via 5s-bounded read-only git commands (`rev-parse`, `status --short`, `diff --stat`, `32 KiB`-capped diff excerpt, focus path listing) and emits a byte-identical shared static prefix (`BuildSharedStaticPrefix`) across all members for provider KV-cache reuse.
   - The member-specific tail prompt is rendered by `BuildMemberAssignmentPromptWithTimeout(member, roleKind, isolationMode, maxToolSteps, timeout)`, which advertises the member's wall-clock budget as `timeout_sec: <n>` (alongside `max_tool_steps: <n>`) so workers pace themselves and post findings before the soft deadline; `BuildMemberAssignmentPrompt` delegates with `timeout = 0` (omitting the time budget). Every member prompt also carries incremental posting guidance — batch related reads into fewer, denser tool calls to stay within `max_tool_steps`/`timeout_sec`, and post each verified finding via `ace_swarm_post` immediately upon confirmation instead of holding all posts until the end (a confirmed finding that is never posted is lost). Anchor prompts in `blind` isolation additionally scope Phase 1 to a focused independent audit of the highest-risk changes that leaves headroom for the Phase 2 adjudication turn.
3. **Flexible Concurrency, Live Feature-Slot/Profile Providers, Review Cap `<= 5` & Collapsed Quota Fallback (`engine.go`)**:
   - Optional `Options.SettingsProvider` and `Options.ProfileProvider` supply live `UserSettings` and `ModelBehaviorProfile` maps at run launch, and `SwarmEngine` threads `isReview := IsReviewSwarm(...)` into `resolveMemberPlans` / `resolveSingleMember` / `featureSlotForMember(roleKind, isReview)` in both `StartRun` and `controlAddMember` (reading live profile overrides via `ProfileProvider`). Slot precedence: **`FeatureSlotReview`** applies to every review-swarm anchor (`roleKind == "anchor" && isReview`, regardless of preset or `kind`) and, when the user has explicitly overridden the slot (`config.ResolveFeatureBinding` reporting `overridden`), takes precedence over preset anchor defaults **and** over caller-supplied anchor engine/model/effort so the configured review model always adjudicates; **`FeatureSlotSwarmLens`** applies to lens members (`roleKind == "lens"`) only when the member spec omits explicit engine/model overrides, and a review lens that instead resolves to the overridden `RoleReviewer` **baseline** (matching the baseline `Model`, and baseline `Engine` when non-empty) is remapped onto the `FeatureSlotReview` binding while distinct lens models stay untouched. `resolveSlotEffort` additionally consults `bundle.FindReviewModelCatalogEntry(model, engine)` for read-only-capable slots (`config.FeatureSlotAllowsReadOnly`) so review/lens effort validity is checked against the review model catalog.
   - Resolves presets (`[swarm.presets.<name>]`) or ad-hoc `lenses`/`anchor` member specs subject to `swarm.max_workers_per_swarm` (default `6`, max `16`) and the hard review cap `<= swarm.max_review_workers` (`<= 5` total workers including Anchor, e.g., 4 lenses + 1 concurrent anchor, when `IsReviewSwarm`). Validates target `worktree_path` via `ValidateWorktreePath` / `Policy.CheckPathAccess(..., AccessRead)` across `ace_swarm_start` and `POST /api/v1/swarms`.
   - Checks quota per member before launch; when lens members hit `ErrSoftQuotaFallback` or exhaustion, collapses the swarm to `fallback_max_workers` (default `2`) using fallback engine/model bindings while always retaining the Anchor member. The cap is a **strict total**: once any bucket collapses, healthy lenses and rerouted lenses share the single `fallback_max_workers` budget, exhausted buckets with no configured fallback are dropped rather than silently kept, and a run whose buckets are all exhausted with no fallback fails fast with `quota.ErrQuotaExhausted`. `IsReviewSwarm` scopes the review hard cap to preset `review`/`final_review`, `kind == "review"`, a non-empty `diff_ref`, `anchor_adjudicates == true`, or `isolation_mode == "blind"`.
   - Coordinates live control actions (`Steer`, `AddMember`, `CancelMember`, `Cancel`, `CancelByOriginSession`) and throttles per-member output streaming to WebSocket `swarm_member_delta` (`Seq: 0`, `120ms` interval) alongside `swarm_updated` and `swarm_entry` (`Seq: 0`).
4. **`blind` vs `shared_board` Isolation & Warm Anchor Phase 1 $\to$ Phase 2 Adjudication**:
   - `blind` mode sets `ToolVisibilityContext.SwarmBoardReadable = false` / `SessionState.SwarmBoardReadable = false` during Phase 1 for lens workers and the Anchor so independent reviewers cannot anchor on each other; `shared_board` exposes `ace_swarm_board` throughout.
   - When `anchor_adjudicates = true`, the Anchor runs Phase 1 concurrently with lenses using `SessionConfig.PinOnTurnEnd = true` (adopted via `PinSessionDriver(sessionID string) (unpin func(), ok bool)`), then flips `SessionState.SwarmBoardReadable` / `ToolVisibilityContext.SwarmBoardReadable` to `true`, advances MCP turn 2 and tightens the MCP budget via **`SetSessionToolStepLimit(anchorSID, 6)`** (`anchorPhase2MaxToolSteps = 6`), and transitions to Phase 2 (`status = 'adjudicating'`, `TurnSeq = 2`, `MaxToolStepsOverride = 6`, timeout `Phase2TimeoutSec` (defaults to **`120s`**) **on the exact same warm session** with `ace_swarm_board` read access (even in `blind` mode) to confirm, refute, and deduplicate cross-member findings before `unpin()` and driver teardown. The Phase 2 turn also installs the soft-deadline budget (`SetSessionTurnDeadline(anchorSID, now + Phase2TimeoutSec, p2WarnMargin, p2WrapUpMargin)` and `TurnRequest.WrapUpMarginOverride = p2WrapUpMargin`), and a one-shot mid-turn wrap-up steer fires shortly before the Phase 2 deadline.
5. **Soft-Deadline Margins, Mid-Turn Wrap-Up Steer, Per-Stage Teardown Persistence & Monotonic Usage Reconciliation (`engine.go`)**:
   - `swarmDeadlineMargins(d)` derives the `(warnMargin, wrapUpMargin)` pair from a turn timeout `d`: `d < 10s` yields `0/0` (no soft margins — the turn is already inside any meaningful window), `d < 60s` yields `d/2` and `d/4`, and `d >= 60s` clamps to absolute windows (`wrapUp = clamp(d/5, 30s, 60s)`, `warn = clamp(d/3, 50s, 100s)`, forced strictly above `wrapUp`). Member turns seed `SessionState.TurnDeadline`/`TurnWarnMargin`/`TurnWrapUpMargin` and `SessionConfig.WrapUpMargin` from these margins, so the MCP layer warns before the deadline and fails closed inside the wrap-up margin.
   - `startSoftDeadlineSteer(engineSpec, turnCtx, sessionID, expectedTurnSeq, turnTimeout, wrapUpMargin)` launches one cancellable goroutine that sends **exactly one** mid-turn wrap-up steer via non-queueing `WorkerManager.SteerActiveTurn` (which never falls back to `ephemeralSteerQueue` or `prompt_queue` so a late Phase 1 steer cannot leak into Phase 2) when the wrap-up window opens (timer registered before the turn starts, using a stoppable `*time.Timer` on `RealClock`), returning a stop function that marks the turn ended, cancels the steer context, closes the done channel, and joins the goroutine so neither goroutines nor timers leak. Engines without `SupportsMidTurnSteer` — and `openai_http` engines, which do their own in-process wrap-up — get a no-op stop function.
   - **`newTeardownDBCtx` per-stage teardown contexts**: every short persistence stage allocates a **fresh** `teardownDBTimeout` (`15s`) context — pre-Phase-2 (status `adjudicating`, Phase 1 entry listing and verification persistence), Phase-2 pre-turn anchor progress write, Phase-2 post-turn anchor progress write, and the final synthesizing/synthesis/persist writes — so a Phase 2 adjudication turn outliving an earlier stage's context can never fail later SQLite persistence (a single shared context would expire and silently drop every subsequent write).
   - **Monotonic cached/output usage reconciliation**: `activeMember` tracks per-turn high-water marks `turnStreamedCachedTokens` and `turnStreamedOutputTokens` alongside `turnStreamedInputTokens` / `turnStreamedCostUSD`. Live `usage_update` frames (now carrying structured `UpdateEvent.Usage`) add only the positive delta above each high-water mark, and turn-end reconciliation adds only `max(0, final - streamed)` for input, cached-read, and output tokens plus the remaining cost, so streamed and finalized telemetry are never double-counted even when the driver also emits live usage frames.
6. **0-Token Disk Verifier, `go/parser` AST Symbol Bucketing & Drift Detection (`synthesize.go`)**:
   - `SynthesizeDigest` / `SynthesizeDigestWithPolicy` verifies each finding at 0 tokens by symlink-safe bounded reads (`2 MiB` max) guarded by `policy.Broker` path authorization (`CheckPathAccess(..., AccessRead)` blocking `approvals.deny` and out-of-worktree paths) and an `IsRegular()` mode check (blocking FIFOs/named pipes, sockets, and device nodes), followed by whitespace-normalized `±5`-line snippet matching (`verified` | `snippet_mismatch` | `file_missing` | `confirmed` | `refuted`). When a finding's file is missing on disk or the snippet mismatches, `verifyFindingEntry` extracts the target tree-ish from `run.DiffRef` (`base..head` / `base...head` $\to$ `head`, rejecting unsafe, control-character, `:`-bearing, or leading-`-` refs) and retries verification against a **policy-gated, bounded `git show <target_ref>:<path>`** blob, so findings about files only present in another revision still resolve instead of degrading to `file_missing`.
   - Deduplicates/groups findings across members using `go/parser` AST enclosing symbol resolution (`FuncDecl`, `TypeSpec`, `ValueSpec` for `.go` files; declared `symbol` or 10-line `L<n>` bucket otherwise) to compute agreement counts and compact `SwarmDigest` JSON.
   - Compares `ComputeWorkspaceFingerprint` between run start and synthesis to flag `workspace_drifted` if files changed mid-swarm.
7. **Recovery, Shutdown, Idle-Consolidation Gate & Retention**:
   - `RecoverInterrupted` marks lingering active swarms `failed` on daemon startup; Phase 2 `SIGTERM` shutdown calls `SwarmEngine.Shutdown` before ACP teardown; daemon idle consolidation checks `SwarmEngine.ActiveRunCount() == 0`; and the 15m daemon sweep calls `SweepExpiredRuns` (`swarm.retention_hours`, default `168h`).

---

## 7. HTTP/WS/Compat Server, Embedded v8+ SPA, CLI, `internal/migrate`, Nix & Part II Profile

### 7.1 HTTP/1.1, WebSocket, IPC & `:9119` Compatibility API Contract (`internal/server`)

All JSON endpoints enforce `http.MaxBytesReader` (16 MiB blobs, 1 MiB JSON), `json.Decoder.DisallowUnknownFields()`, uniform JSON 404 responses under `/api/`, ETag caching on static assets, CSWSH/CSRF origin verification (`allowed_origins`), optional constant-time Bearer token or `ace_lab_auth` cookie authentication (`auth_token_file`), and return `{"error":{"code":"...","message":"..."}}`.

| Method & Pattern | Success | Error Codes | Behavior & Exact Security / State Contract |
|---|---|---|---|
| `GET /api/v1/auth/status` / `POST /api/v1/auth/{session,logout}` | `200` | `400, 401` | Reports auth/authenticated/passkey availability; exchanges bearer token for `HttpOnly` `ace_lab_auth` cookie or clears it on logout. |
| `GET /api/v1/auth/passkeys`, `POST .../register/{options,finish}`, `PATCH/DELETE .../passkeys/{id}`, `POST .../login/{options,finish}` | `200` / `201` | `400, 401, 404, 409` | Pure-Go WebAuthn Passkey registration, management, and unauthenticated login (minimal RFC 8949 CBOR + COSE ES256/EdDSA/RS256 verification, 5m single-use challenges, RP ID/Origin checks, sign-count clone guard, issuing `HttpOnly` `ace_lab_auth` cookie). |
| `GET /api/v1/drafts`, `PUT/DELETE /api/v1/drafts/prompts/{id}`, `PUT/DELETE /api/v1/drafts/sessions/{id}` | `200` | `400` | Persists shared prompt drafts and unsent per-session composer inputs in SQLite, hydrated in `/api/v1/bootstrap` and synced live via `seq == 0` WS `drafts_updated` events. |
| `GET /api/v1/bootstrap` | `200` | `400` | `?after_seq=N`. 1-RTT hydration: `{ projects, general_bucket, workers_summary: { warm, max_warm, running, active_swarms }, quota, quota_buckets, offload_leases, sessions: { needs_attention, active_now, recent }, active_flows, swarms, available_models, settings, settings_revision, default_chat_model, prompt_drafts, session_inputs, events_delta, has_more, latest_seq }`. `active_flows` includes `queued`/`running` runs plus blocking `failed` runs that have unresolved `failed`/`infra_error` nodes (`has_unresolved_failed`, set only when the run is standalone or its origin session is `blocked`/`errored`; `origin_session_attention_state` carries that joined session state); `quota_buckets` carries per-bucket daily/rolling-24h/monthly USD, billing cycle boundaries, 24h cache-hit ratio, and soft-fallback metadata. |
| `GET /api/v1/stream` | `101 WS` | `400, 403` | `?after_seq=N`. Replays SQLite `events` (`seq > N`) in monotonic order while buffering live `EventBus` (including ephemeral `stream_delta` and `swarm_member_delta` frames), then switches seamlessly with 0 gaps and 0 duplicates. Unnumbered ephemeral (`seq == 0`) `type: "event"` live sync frames include `flow_progress`, `workers_updated` (`{warm, max_warm}`, driven by `acp_stdio` warm worker lifecycle transitions plus driver `Alive()` / subprocess `OnExit` liveness tracking), `session_updated` (`{reason}` and session state refresh updates), `settings_updated` (carrying live `warm_workers` alongside effective `max_warm_workers`), `consolidation_updated`, `swarm_updated`, and `swarm_entry`. Member output streams emit `type: "swarm_member_delta"` (`Seq: 0`, 120ms throttle). Unnumbered (`Seq: 0`) runtime warnings are published via `EventBus.PublishEphemeral` (dropping under slow-consumer pressure without evicting subscribers) and isolated on the wire as WS `type: "warning"` frames distinct from persisted `type: "event"` frames. |
| `GET / PATCH / DELETE /api/v1/settings` | `200` | `400, 422` | Reads, updates, or resets persisted `UserSettings` (`app_settings` `user_settings_v1`), returning `settingsResponse` extended with `review_available_models` (catalog including read-only models for `review`/`swarm_lens`), `engine_credentials` (masked views for `openai_http` engines), `plugins` (`pluginView` with `enabled`/`manifest_enabled`/`saved_enabled`/`pending_restart`), and optional `plugin_boot_fallback_error`. Applies live concurrency limits (`max_warm_workers`, `light_concurrency`, `heavy_concurrency`), validates the 4 retention/auto-dismiss/auto-archive hour fields (`422` out of range; `default_*`/`effective_*` in `system_info`), validates learning controls (`auto_adjudicate`, `full_auto_consolidate` — an optional `*bool` so omitted keys never clear it, forced off by `effectiveLearningConfig()` whenever effective `auto_adjudicate` is disabled — `auto_macro_synthesis`, `prune_idle_epochs`), `review_swarm_enabled`, all 5 `feature_models` slots (`chat`/`flow_agent`/`architect`/`review`/`swarm_lens`), and `plugin_enabled` (rejecting unknown IDs with `422 invalid_plugin` and dry-running `LoadConfigBundleWithPluginOverrides` before persisting so dependency/conflict failures reject the whole patch with `422 plugin_dependency_violation` and zero side effects), broadcasting unnumbered (`seq == 0`) ephemeral `settings_updated` frames. |
| `PUT / DELETE /api/v1/settings/credentials/{engineID}` & `POST .../credentials/{engineID}/test` | `200` | `400, 404, 409, 422, 500` | `routes_credentials.go`: manages API keys for `openai_http` engines (`404 engine_not_found`, `422 engine_not_http`). `PUT`: validates `api_key` ($\le 8192$ bytes, zero control chars), prepares `0700` `<data_dir>/credentials` (refusing symlinks $\to$ `409 credentials_path_unsafe`), atomically writes `0600` temp+`fsync`+rename to `<engineID>.key`, calls `acp.InvalidateAPIKeyCache(engineID)`, broadcasts `settings_updated` (never publishing key material), and returns masked `engineCredentialView` (revealing at most last 4 runes when $\ge 12$ runes). `DELETE`: removes managed file (falling back to external `api_key_file` if configured), invalidates cache, and broadcasts update. `POST .../test`: probes `<endpoint>/models` (`GET`, `10s` timeout, `64 KiB` body drain) using a zero-redirect client (`CheckRedirect` returns `http.ErrUseLastResponse` so keys never leak off-host) with candidate or stored key, scrubbing literal key, query-escaped key, and `procutil.ScrubSecrets` patterns from all response messages. |
| `GET / POST /api/v1/projects` | `200` / `201` | `400, 409, 422` | Lists configured/managed projects or creates a new project entry (persisting tombstones in `deleted_project_ids_v1` on delete). |
| `PATCH / DELETE /api/v1/projects/{id}` | `200` | `400, 404, 422` | Updates project metadata (`display_name`, `monogram`, `accent_token`, `default_linked_project_ids`, etc.) or deletes a project. |
| `GET / PUT /api/v1/projects/{id}/config` | `200` | `400, 404, 422` | Reads or strictly validates and atomically writes `<repo>/.ace/project.toml`. |
| `GET / POST /api/v1/sessions` | `200` / `201` | `400, 422, 429` | `GET`: `?project=ALL|GENERAL|<MONO>`, `?q=<query>` (`BuildFTS5MatchQuery` + `<3` rune fallback + exact project boundary), `?include_archive=true`, `?exclude_flow=true|false` (`exclude_flow=true` drops Flow-owned sessions — rows carrying `active_flow_run_id` / `flow_node_id` — so the Chat sidebar lists only interactive sessions; `exclude_flow=false` keeps them). `POST`: creates `[GN] General` (`primary_project_id: null`) or project-scoped session. |
| `GET / PATCH / DELETE /api/v1/sessions/{id}` | `200` | `400, 404, 422` | `GET`: session detail, `events` (`?after_seq=N`), `checkpoints`, pending `handoff_card`, `prompt_queue`. `PATCH`: updates `title` (syncing `events_fts`), `mode`, `unattended_mode`, `repro_evidence_ref`, `attention_state`. `DELETE`: stops worker/leases ($\le 2.0\text{s}$), runs `DeleteSession`, prunes worktree/scratch. |
| `POST /api/v1/sessions/{id}/messages` | `200` / `202` | `400, 403, 404, 429` | `{ content, delivery: "send"|"steer"|"queue", mode?, unattended_mode?, attachment_hashes? }`. Normalizes bare 64-hex hashes; writes `.queue` under `.queue.lock` or queues. |
| `DELETE /api/v1/sessions/{id}/queue/{queue_id}` | `200` | `404` | Removes a pending item from `prompt_queue`. |
| `POST /api/v1/sessions/{id}/handoff-reply` | `200` | `400, 404, 409, 422` | **Exact 5-Step Order**: (1) Load `handoff_cards` scoped to `{id}` (IDOR $\to$ `404`; non-pending $\to$ `409`). (2) Validate `{card_id, reply_id}` or `{card_id, free_text}` (`run_verify_probe` rules). (3) **BEFORE CAS**, run Check #2 (`EvalSymlinks` + `ValidateReadOnlyProbe`) $\to$ `422` leaving card `pending` & `0` execs. (4) Atomic SQLite CAS (`pending -> answered`; `409` on replay). (5) Direct non-shell `exec.CommandContext(ctx, argv[0], argv[1:]...)`; block completion if `exit_code != 0`. |
| `POST /api/v1/sessions/{id}/stop` | `200` | `404` | Scoped stop ($\le 2.0\text{s}$, SLA $\le 2.5\text{s}$): `session/cancel` + `-pgid` kill + `DELETE /v1/leases/{id}` + `SwarmEngine.CancelByOriginSession` + freeze `prompt_queue`. Sibling sessions untouched. |
| `POST /api/v1/workers/stop-all` | `200` / `202` | `400, 403` | `{ arm: true }` $\to$ `202` `{ confirm_token, expires_in_sec: 30, active_workers, active_swarms }`; `{ confirm_token }` verifies single-use token (missing/invalid/replayed $\to$ **`403`**) & stops all workers and active swarms. |
| `POST /api/v1/sessions/{id}/unlock` | `200` | `400, 404` | `{ guidance }` (`400` if blank). Resets `consecutive_gate_failures = 0` & `replanRequired = false`, appends `<system-state-delta>`, unblocks session, and records `human_unlock` event. |
| `PATCH /api/v1/sessions/{id}/model` | `200` | `400, 404, 422` | `{ model_id, engine_id?, behavior_profile_id?, effort?, dry_run? }`. Preserves KV when identical (`kv_preserved: true`) or live-updates effort; else reaps PGID (`prefix_rebuilt: true`). Rejects `disallow_models` (`422`). |
| `PATCH /api/v1/sessions/{id}/project` | `200` | `400, 404, 409, 422` | **`409`** if `running`/`waiting_exec`; **`422`** on `P -> NULL` or `P1 -> P2`; allows `NULL -> P` (`ace/<id>` branch, symlink-skipping `.ace-scratch-imported/`, atomic `events_fts` rewrite) and `linked_project_ids` updates. |
| `POST /api/v1/sessions/{id}/{rewind,handoff,review}` | `200` | `400, 404` | `rewind`: `{ turn_seq, mode: "preview"|"code_only"|"both"|"context_only" }`. `handoff`: Stage 1 pruning + Stage 2 `architect` structured successor session. `review`: on-demand clean-context `reviewer` turn. |
| `GET /api/v1/sessions/{id}/{evidence,files,file,file/raw}` | `200` | `400, 403, 404` | `evidence`: latest (or `?turn_seq=N`) `EvidenceManifestV2`. `files`/`file`/`file/raw`: Policy-Broker-checked workspace file tree listing, UTF-8 preview, and raw download (rejecting symlinks/deny globs) for the Workspace Files drawer. |
| `POST /api/v1/blobs` / `GET /api/v1/blobs/{sha256}` | `201` / `200` | `400, 404, 415` | **`GET` Hardening & Streaming**: validates `{sha256}` against **`^[0-9a-f]{64}$`** (`400` otherwise); streams directly via `blobs.Store.OpenReader` (sniffing only the leading header bytes for MIME/active-markup checks before streaming the remainder); sets `X-Content-Type-Options: nosniff` + `Content-Security-Policy: default-src 'none'; sandbox`; serves `image/svg+xml`, HTML, JS, or unknown MIME strictly with `Content-Disposition: attachment; filename="<sha256>.<ext>"`. |
| `GET / POST /api/v1/flows` | `200` / `201` | `400, 422` | `GET` lists flow summaries (`listFlowSummariesByOriginSession`) or full graphs (`?include_graph=1`, `listFlowsWithGraph`), supporting optional `?origin_session_id=<id>` filtering and populating `origin_session_title` via `LEFT JOIN sessions`; `flowSummaryView` carries blocking-only `has_unresolved_failed` (an unresolved `failed`/`infra_error` node counts only for a standalone run or when the joined `origin_session_attention_state` is `blocked`/`errored`); `POST` starts a multi-wave Flow Run (nodes accept optional `engine`, `model`, `effort`, `fallback_engine`, `fallback_model`, `fallback_effort`; `422` on DAG cycle, disallowed/read-only model, or invalid `select` node). |
| `GET / DELETE /api/v1/flows/{run_id}` | `200` | `404` | `GET` returns run (`flowRunJSON`, including best-effort `origin_session_title` and `origin_session_attention_state` lookups from `sessions` plus the same blocking-only `has_unresolved_failed` semantics) + 2-zone nodes (with routing fields) + edges; `DELETE` cancels active nodes/leases, clears `sessions.active_flow_run_id`/`flow_node_id`, cascades delete. |
| `POST /api/v1/flows/{run_id}/{cancel,nodes}` | `200` / `201` | `400, 404, 422` | `cancel`: cancels active run; `nodes`: dynamically injects new nodes (with optional per-node model/fallback routing) / edges (`AddNodes`) into active or reopenable runs. |
| `GET /api/v1/flows/{run_id}/nodes/{node_id}` & `POST .../nodes/{node_id}/{steer,ack}` | `200` | `400, 404, 409` | Inspects node detail/meta/routing/output; `steer` steers running `agent` or runs `action: "retry"|"skip"|"cancel"`; `ack` marks `resolution_state = 'acked'` and resolves `outbox_notifications`. |
| `GET / POST /api/v1/swarms` | `200` / `201` | `400, 403, 422, 503` | Lists Swarm runs (`?active_only=1&origin_session_id=&limit=`) or starts a read-only Swarm run (`503` while draining; enforces `ValidateWorktreePath` / `Policy.CheckPathAccess` and review cap `<= 5` total workers including Anchor). |
| `GET / DELETE /api/v1/swarms/{id}` & `POST /api/v1/swarms/{id}/control` | `200` | `400, 404, 409, 422` | `GET`: run snapshot, members, `SwarmDigest`, optional `?include_entries=1&since_seq=&limit=`; `control`: `{ action: "steer"|"add_member"|"cancel_member"|"cancel", member_id?, text?, member? }`; `DELETE`: cancels if active and cascades delete across `swarm_members`/`swarm_entries`. |
| `GET /api/v1/ops` & `POST /api/v1/ops/{gc,reflect,consolidate}` | `200` / `202` | `400, 409, 500, 503` | `GET`: `{ incidents, reversible_facts, engine_inspector, proposals, quota_buckets }`; `gc`: runs manual 14d CAS blob GC, flow cleanup, and 7d Go build cache pruning (`procutil.PruneGoBuildCache`, returning `gocache_pruned_files` & `gocache_pruned_bytes`); `reflect`: runs manual knowledge reflection generating `knowledge_proposals`; **`consolidate`**: `{ project_id?, dry_run?, max_batches?, async? }` (`max_batches` `0..20`; `0` defaults to `5`, out-of-range returns `400 bad_request`, forwarded to `ConsolidationRequest.MaxAdjudicateBatches`) executes 4-phase `RunSleepTimeConsolidation` (`dry_run: true` guarantees 0 mutations) **without holding `server.knowledgeMu` across LLM turns** and logs consolidation errors via `s.reportErr`. With `async: true`, launches a tracked server-background job on `s.bgCtx` (unaffected by client HTTP disconnect or page reload) and returns `202 Accepted` with the job snapshot (idempotently returning the existing running job if already active, or `503` while draining). Synchronous `async: false` non-dry-run requests return `409 Conflict` (`consolidate_in_progress`) if a consolidation is already active. Broadcasts WS `consolidation_updated` (`seq: 0`) on start, `ConsolidationDeps.OnProgress` phase/batch progress, and completion/failure. |
| `GET /api/v1/ops/consolidate/status` | `200` | — | Reports the tracked consolidation job state (`idle` \| `running` \| `completed` \| `failed`), live phase/batch progress, and final consolidation report or error (hydrating Web UI on view reload). |
| `GET /api/v1/ops/knowledge-items` & `POST /api/v1/ops/knowledge-items/{id}/{pin,archive,restore}` | `200` | `400, 404, 409, 422` | Lists active/archived `knowledge_items` (`?project_id=&status=active|archived&limit=`) with current epoch; pins/unpins (`{pinned}`), archives (`{reason?}`, cleanly removing disk artifacts under `knowledgeMu`), or 1-click restores (resetting `harmful_count = 0`, refreshing epoch/opportunity baseline, re-syncing disk artifacts). |
| `GET /api/v1/ops/macros` & `POST /api/v1/ops/macros/{id}/{pin,archive,restore}` | `200` | `400, 404, 409` | Lists active/archived macros (`?project_id=&status=active|archived`) merging deterministic `.ace/project.toml` `gate:*` macros with DB `tool_macros`; pins, archives, or restores DB macros (config-managed `gate:*` IDs reject pin/archive/restore with `409 config_managed_macro`). |
| `PATCH /api/v1/proposals/{id}` & `POST /api/v1/proposals/{id}/{approve,reject}` | `200` | `400, 404, 409` | Edits, approves (linting & applying facts, rules, or skills atomically to disk), or rejects a `knowledge_proposals` record. |
| `GET /api/v1/knowledge`, `POST .../facts`, `DELETE .../global-facts/{id}`, `PUT .../owner-profile`, `PUT / DELETE .../rules/{name}` | `200` / `201` | `400, 404, 422` | Full Knowledge Inventory API backed by `internal/knowledge` (`ReadKnowledgeInventory`, global/project fact creation/deletion, `.knowledge.lock`-guarded atomic `OWNER_PROFILE.md` and `rules/*.md` edits). |
| `GET /api/v1/profiles`, `PATCH /api/v1/profiles/{id}`, `DELETE /api/v1/profiles/{id}/override` | `200` | `400, 404, 422` | Lists resolved `ModelBehaviorProfile`s and manages persisted runtime overrides (`app_settings` `profile_overrides_v1`). |
| `GET /api/v1/tasks`, `PATCH /api/v1/tasks/{id}`, `DELETE /api/v1/tasks/{id}/override`, `POST /api/v1/tasks/{id}/run` | `200` | `400, 404, 422` | Lists `scheduled_jobs` + run history, applies runtime overrides (`scheduled_job_overrides_v1`), or triggers an immediate manual job run. |
| `POST /api/v1/incidents/ingest` & `POST /api/v1/incidents/{job_id}/resolve` | `200` | `400, 404` | Deduplicates alerts by `incident_fingerprints` + `cooldown_sec` (14400s), enqueuing a secret-scrubbed structured outbox payload (`type: "warn"\|"error"`, `kind` via `incidentNotificationKind`, `source`, 120-rune `title`, `body`, optional `project_id`, plus `job_id`/`fingerprint`/`severity`/`summary`); `severity == 0` or explicit `resolve` clears `job:<job_id>` outbox notification. |
| `POST /api/v1/facts/{sha}/undo` & `POST /api/v1/skills/trial` | `200` / `201` | `400, 404, 409, 422` | Reverts `< 7d` `.ace/facts.md` auto-commit (`409` on git conflict); mounts `0444` prose-only `SKILL.md` in `<runtime_dir>/ephemeral/<session_id>/`. |
| `POST /api/v1/webhooks/{provider}` | `200` / `202` | `400, 401, 404` | Extensible provider registry (`WebhookProviders`, pre-registered `forgejo`): verifies optional HMAC-SHA256 signature (`401`), deduplicates CI failures via `incident_fingerprints`, triggers repro Flow or auto-resolves on green. |
| **`GET /api/status`** *(on `compat_status_listen` ONLY, e.g. `:9119`)* | `200` | — | Hardware status deck compatibility JSON: `{ "overall", "gateway_state", "gateway_busy", "active_agents", "active_sessions", "gateway_platforms", "memory", "can_update_hermes" }`. |
| **Unix IPC (`<runtime_dir>/ipc.sock`, `0600`)** | `200` | `401, 403, 413` | Registered via `acp.RegisterIPCRoutes` + `server.handleIPCStopCheck`: `POST /internal/ipc/mcp`, `POST /internal/ipc/pre-tool-use`, `POST /internal/ipc/steer-drained`, and **`POST /internal/ipc/stop-check`** (1-shot Stop verification nudge gated by `cfg.Learning.StopVerifyNudgeEnabled`). Enforces pre-activity Bearer authentication (`mcp.ExtractIPCSessionID` + `Authenticate`) before touching session activity or parsing bodies, and deterministically rejects bodies exceeding `MaxIPCBodyBytes` (`1 MiB`) with HTTP `413`. |

- **Server Lock Discipline (`server.knowledgeMu`)**: `server.knowledgeMu` serializes **only** short local on-disk knowledge reads/mutations (`handleGetKnowledge`, `handlePostKnowledgeFact`, `handleDeleteGlobalFact`, `handlePutOwnerProfile`, `handlePutKnowledgeRule`, `handleDeleteKnowledgeRule`, `handlePatchProposal`, `handleArchiveKnowledgeItem`, `handleRestoreKnowledgeItem`) and is **NEVER held across `RunConsolidation`, offline reflection, or ACP `ProposalAdjudicator` LLM turns** so UI/API knowledge reads never stall during consolidation.

### 7.2 Embedded v8+ Borderless SPA (`internal/web`, `//go:embed static`) & `serve --fixture`

- **Zero npm build, Modular Classic Scripts**: `internal/web` embeds `static/` (`index.html`, `app.css`, `app.js`, and 13 feature modules in `static/js/` including `js/view_swarm.js` and extracted `js/view_settings.js`), with `embed.go` `ScriptLoadOrder` and `index.html` loading `js/core.js` $\to$ `js/icons.js` $\to$ `js/markdown.js` $\to$ `js/menus.js` $\to$ `js/file_viewer.js` $\to$ `js/stream_sync.js` $\to$ `js/sidebar_sessions.js` $\to$ `js/view_chat.js` $\to$ `js/cards_evidence_handoff.js` $\to$ `js/view_flow_ops.js` $\to$ `js/view_swarm.js` $\to$ `js/modals.js` $\to$ `js/view_settings.js` $\to$ `app.js` (sharing `window.AceLab`, each syntax-checked via `node --check` in `flake.nix` `checks.static`). Zero new `:root` CSS custom-property tokens are added beyond the v8+ palette. `stream_sync.js` handles the unnumbered WS `type: "warning"` frames by surfacing `frame.summary || frame.message` through `showToast(..., true)` without touching the persisted event stream.
- **Warning Scoping, Popover Scroll Stability & Focus-Preserving `HandoffCard`**: `stream_sync.js` scopes unnumbered WS `type: "warning"` frames to the active session — a frame whose `session_id` is non-empty and differs from `activeSessionId` is dropped, while global (no `session_id`) and active-session warnings still surface via `showToast(..., true)`, so background-session warnings never raise global error toasts. In `app.js`, the capture-phase document `scroll` listener closes an open popover only when the scroll target is the document/root or an ancestor of `state.popover.anchorEl` (`targetInsideAnchor` / `target.contains(anchorEl)`), and ignores programmatic chat streaming auto-scroll via `state.lastAutoChatScrollAt` (stamped by `scrollChatToBottom` in `view_chat.js`, `250ms` window), so streaming turns no longer dismiss the Workers / Scope Picker popovers. In `cards_evidence_handoff.js`, `renderHandoffCard` computes a deterministic `renderKey` fingerprint of the card's non-input state (`id`, `status`, `consumed`, `submitting`, error text, probe target, payload) and skips DOM replacement entirely when `state.renderedHandoffCardKey === renderKey` and the live input is still attached, preserving focus, caret, and IME composition across `renderChatView()`/WS sync ticks; when a same-card re-render is genuinely required (error text or probe countdown change), the previously focused free-text input is re-focused (`preventScroll`) with its `selectionStart`/`selectionEnd`/`selectionDirection` restored.
- **Non-Shifting `HandoffCard` Reply Preview**: `#ho-reply-preview` (`aria-live="polite"`) is rendered strictly **below** `.btn-row` inside `.handoff-card`, and `.handoff-card` sets `overflow-anchor: none` (`app.css`) so expanding the reply preview, countdown, or error line can never let browser scroll anchoring shift the quick-reply button row. Preview visibility is gated to fine-pointer mouse hover and keyboard `:focus-visible` focus: `app.js` binds `pointerover`/`pointerout` (plus `pointerdown`/`pointerup`/`pointercancel` $\to$ `markHandoffPointerDown`/`clearHandoffPointerDown`) when `PointerEvent` is available, falling back to `mouseover`/`mouseout`/`mousedown`/`mouseup`. `showHandoffReplyPreview` ignores non-`mouse` `pointerType` (touch/pen), ignores synthesized `mouseover` when `matchMedia('(hover: none)')` matches, ignores events while a pointer is pressed, and on `focusin` requires `btn.matches(':focus-visible')`; `handleHandoffButton` also clears the pressed flag and removes `.show` before acting, so quick-reply buttons never shift and execute on the first click/tap.
- **v8+ Borderless Design (`docs/mock/ace-lab-v8.html` + `docs/plans/v8-ui-redesign.md`)**:
  - Default **Everforest Dark Hard** theme plus 5 additional themes (`everforest-light`, `catppuccin-mocha`, `tokyo-night`, `gruvbox-dark`, `system`), `Ace Lab` app branding with playing-card Ace of Spades logo (`/favicon.svg`, `/manifest.webmanifest`, `ace-logo` SVG icon), `en` / `ja` i18n with strict 1:1 key parity, zero native `<select>` elements, 3 font scales (`compact`, `default`, `comfortable`), high-contrast WCAG 2.1 tokens, monochrome neutral `.monogram` project badges across all tones, `1.5px solid var(--ef-aqua)` `:focus-visible`, and `visualViewport` OSK adaptation on mobile.
  - **Navigation & Views**: Left navigation rail (plus mobile Sessions drawer and **strictly 5-slot Phone Bottom Nav** `Sessions`/`Chat`/`Flow`/`Tasks`/`More`, with `More` aggregating `Swarm`/`Knowledge`/`Profiles`/`Settings`) switching between:
    1. **Chat (`#chat`)**: Lazy `[+ New]` (`[GN] General` + project-scoped), cross-browser synced drafts & unsent replies with stable `created_at DESC` draft ordering (opening a draft never reorders the sidebar), `Project: ALL ▾` MRU filter (`Alt+1..9`, `Ctrl+K`), live streaming reasoning/tool trace (`TurnTrace` + `stream_delta`), **`#inline-swarm-card`** live status/digest card linking to `#swarm` when the session owns an active or recent Swarm run, inline effort pill (`low`/`medium`/`high`/`xhigh`/`max`), interactive model picker, top-bar **Workers Popover** displaying warm workers, active swarms, and `QUOTA BUCKETS` telemetry, project manager modal, resizable **Workspace Files** drawer (`file_viewer.js`), input-gated `[⚡ Steer ▾]` / `[+ Queue]`, concise scoped `[■ Stop]`, 4-mode `Visual Evidence Card` + Lightbox, and `HandoffCard` (2.5s cancellable probe bar + `409` single-consumption). Completed turns unify thinking, tool, and intermediate-output traces into one `.trace-summary-block` above the final reply, the mid-inference live trace folds through `.trace-summary-btn.is-live` / `toggle-live-trace` while preserving `live.traceCollapsed` / `live.traceUserPinned` and per-segment keys across `stream_delta` frames and `hydrateActiveTurn` (`hydrateLiveTurnFromSnapshot`) re-syncs, and individual intermediate outputs toggle via `state.collapsedOutputs` / `toggle-trace-output`.
    2. **Flow (`#flow`)**: 2-Zone `NOW` Flow DAG (`view_flow_ops.js`, `modals.js`, `sidebar_sessions.js`, `stream_sync.js`):
       - **Two-Zone `NOW` Orientation**: Desktop (`> 640px`) flows **Left $\to$ Right** (**Zone 0** left of vertical `NOW`, **Zone 1** right of `NOW`); **Mobile (`<= 640px`, compact) flows Bottom $\to$ Top** (**Zone 1** active/upcoming **above** horizontal `NOW`, **Zone 0** finished/terminal/failed/blocked **below** horizontal `NOW`, with every arrow pointing upward `s.y > d.bottom` and monotonic upward skip paths — zero downward inversions across `NOW`).
       - **Zone Classification**: **Zone 0** holds all finished/terminal nodes (`done`, `canceled`/`cancelled`, `skipped`, **`failed`**, **`infra_error`** regardless of `resolution_state`) **and** dead-branch blocked `queued`/`pending` downstream nodes (preserving `select` branch viability: dead only when all parents are dead). **Zone 1** holds genuinely active/upcoming nodes (`running` and unblocked `queued`/`pending`) plus forward topological closure from Zone 1 so every explicit and inferred edge satisfies `s.zone <= d.zone`.
       - **Clean Toolbar (Removed Run Picker)**: Top-left run picker (`#flow-run-btn` / `openFlowRunDropdown`) is removed; `#flow-toolbar` renders `All | Active | Failed` filter (`#flow-filter-group`), localized workflow/node progress summary (`#flow-run-meta`), focused-run actions (`#flow-toolbar-run-actions`), and `New Flow`.
       - **Unified Session Workflow Grouping, Hasse Inferred Arrows & Bundled Buses**: `buildWorkflowTracks` merges runs sharing a non-empty `origin_session_id` into one labeled Workflow Track (`.flow-track-band` + `.flow-track-header` displaying project monogram, `origin_session_title` from `GET /api/v1/flows` `LEFT JOIN sessions`, `done/total` progress pill, multi-run badge, and `Origin Chat` button; standalone runs stay distinct). `inferWorkflowComponentTransitions` connects disconnected runs/components/stages within the same workflow via transitive-reduced (Hasse diagram) inferred sequence arrows (`.flow-edge-intra.inferred`, strictly enforcing `a.maxZone <= b.minZone`). Complete bipartite many-to-many inferred transitions (`> 1` sources to `> 1` targets) render via `routeBundledBus` as clean **bundled merge-fork buses** (`.flow-edge-bus`: collectors $\to$ short shared trunk $\to$ distributors with arrowheads, falling back to individual edges on obstacle collision). Connected-chain selection highlights across both explicit and inferred/bundled edges.
       - **True Topological Layering & Obstacle-Aware Routing**: `assignTrackColumnsAndRows` performs true topological layering with **zero artificial sibling column/row wrapping** (parallel siblings share one column on desktop / one row on mobile), **2-pass barycenter crossing minimization** (forward by parents, backward by children), and **isotonic neighbor-aligned secondary-axis centering** (`solveColumnPositions`). Cards use 2-line clamped titles (`-webkit-line-clamp: 2`; `NODE_W=228/NODE_H=96` desktop, `172x94` compact) and render `.node-model-badge` for per-node routing. `routeTrackEdges` spreads fan-in arrival ports by source coordinate and routes skip edges in 3 obstacle-aware tiers (`routeIntraFlowEdge`, avoiding all nodes, track headers, and `.now-tag`): (1) 16-step sampled direct cubic Bezier $\to$ (2) `findOpenCorridors` internal corridor $\to$ (3) dedicated non-overlapping outer gutter lanes.
       - **Inspector, Quick Bar & Localized Modal Presets**: Failed nodes in Zone 0 retain red failed styling (`.dag-node.failed` when `resolution_state == 'unresolved'`), collapsible state-gated Node Inspector `Retry`/`Skip`/`Ack` controls (plus model/effort badge, `select` candidate verdicts, and live `AddNodes`/`steer`), and `Failed` track filter visibility; `Active` filter shows only Zone-1 tracks (`hasZone1`); `#rail-flow-dot` (red vs purple) and `bootstrap.active_flows` (`has_unresolved_failed`, tracked in `computeActiveFlowsSig`) distinguish blocking unresolved failures from active `queued`/`running` runs, so the dot shows purple only for active runs and hides when idle. `New Flow` / `Add Nodes` modal presets and default node titles (`modals.js` + `core.js`) localize via `ui_language` (`en`/`ja`), alongside the bottom quick-launch bar and `IntersectionObserver` `[⌖ NOW]`.
       - **Blocking-Only Failure Warning Gating (`core.js`)**: `AceLab.isSessionUnableToContinue(sessOrState)` (`attention_state` in `blocked`/`errored`) and `AceLab.isFlowBlockingFailure(flow)` (a `failed` run that is standalone, or whose `origin_session_attention_state` / cached session state is `blocked`/`errored`, and that still has an unresolved `failed`/`infra_error` node, falling back to `has_unresolved_failed`) gate every warning affordance — `#rail-flow-dot`, `#inline-flow-card.has-fail` (with inline `Retry`/`Ack`), `.event-flow-chip.is-fail` (alert icon), `#inline-swarm-card.has-fail` and warning pills, and `flow_node_done` browser failure notifications. While work continues (`queued`/`running` flows, `running`/`waiting_exec` sessions) or after normal completion (`idle`/`archived`/`handoff`), `#inline-flow-card` hides once inactive (purple progress while active), `.event-flow-chip` stays calm neutral, `#inline-swarm-card` renders as a muted pill, and no failure notification fires.
    3. **Swarm (`#swarm`, `view_swarm.js`)**: Live read-only Swarm monitor & control surface (Desktop Left Rail + Mobile `More` menu, paired with `#inline-swarm-card` in `#chat`) rendering active/recent run selector pills, run summary metrics (members/quorum, est. cost, cache-hit ratio, workspace-drift banner, `Origin Chat`), live member delta cards (`swarm_member_delta` streaming previews, token/cache/cost/tool stats, per-member `Cancel Member`), severity-grouped 0-token verified `SwarmDigest` consensus findings (`P0`/`P1`/`P2`/`info`), collapsible Rejected Findings / `swarm_entries` Board Entries / Notes & Open Questions sections, and live controls (`Steer`, `Cancel Member`, `Cancel`, `Delete`; dynamic `add_member` is supported via MCP `ace_swarm_control` and REST `POST /api/v1/swarms/{id}/control`).
    4. **Tasks (`#tasks`)**: Scheduled jobs list with cron/trigger metadata, run history, runtime overrides, immediate manual `Run`, deduplicated incidents panel, plus **`#ops-epoch-pill`** and **`Consolidate Now`** action (`POST /api/v1/ops/consolidate` with `async: true`, live phase/batch progress driven by WS `consolidation_updated`, and status hydration via `GET /api/v1/ops/consolidate/status` on view reload).
    5. **Knowledge (`#knowledge/{proposals|facts|rules|macros}`)**: Borderless Scope Picker popover, **`#knowledge-epoch-pill` (`Epoch #N`)**, and **`Consolidate Now`** (`POST /api/v1/ops/consolidate` with `async: true`, displaying live batch progress via WS `consolidation_updated`, hydrating status via `GET /api/v1/ops/consolidate/status` on view reload, and refreshing knowledge/proposals on completion); `Proposals` review/edit/approve/reject queue with XSS-escaped adjudication badges (`Auto-Applied`, `Critic Pass`, `Deferred (Dirty Repo)`, `Auto-Rejected`), scores, rationales, and guard reasons; `Facts` browser (with 7-day git-revert undo, Active Knowledge Items hit/opportunity/helpful/harmful stats + Pin/Archive, and collapsible Archived Knowledge drawer with 1-click Restore); live `OWNER_PROFILE.md` / `rules/*.md` editors with token budget readouts; and `Macros` (`#knowledge/macros`) subtab showing active/archived config `Gate` (`gate:*`) vs `Auto-Mined` macros with runner/run counts, Pin/Archive, and 1-click Restore.
    6. **Profiles (`#profiles`)**: Resolved `ModelBehaviorProfile` and engine inspector with runtime override editing and reset.
    7. **Settings (`#settings`, `Ctrl+,`, extracted `internal/web/static/js/view_settings.js`)**: Organized into **6 sections** (`models`, `providers`, `plugins`, `behavior`, `appearance`, `runtime`, with `normalizeSettingsSection` aliasing legacy `system` $\to$ `runtime` for deep links and hash navigation) using zero new `:root` CSS tokens:
       - `models` (`#settings-sec-models`): **Execution slots** (`chat`, `flow_agent`, `architect` — writable models only) and **Review & analysis slots** (`review`, `swarm_lens` — backed by `review_available_models`) as separate groups with per-slot effort pills and reset controls, plus the `review_swarm_enabled` switch.
       - `providers` (`#settings-sec-providers`): **Managed API Credentials** cards (`.settings-cred-card` — source badge [`Managed here` / `External environment` / `Not configured`], masked hint, plugin badge, show/hide toggle, `Save key` = `PUT /api/v1/settings/credentials/{engineID}`, `Test key` = `POST /api/v1/settings/credentials/{engineID}/test` with zero redirects and inline status/latency feedback, `Clear key` = `DELETE /api/v1/settings/credentials/{engineID}`) for `openai_http` engines, followed by the **Quota** group `#settings-quota-buckets-group` rendering per-bucket daily/rolling-24h/monthly USD spend, billing cycle window, soft-fallback target, and 24h cache-hit ratio with `.settings-quota-bar` spend progress bars. Unsaved key inputs live exclusively in memory-only `state.credentialDrafts`, are cleared on save/delete, and are never persisted to `localStorage` or emitted into the HTML `value` attribute.
       - `plugins` (`#settings-sec-plugins`): installed plugins grouped by canonical backend `category` (`provider`, `acp_adapter`, `models`, `workflow`, `environment`, `ops`, `extension`) with version/description, capability chips (`Engines`, `Models`, `Quota`, `Presets`, `Jobs`, `Credentials`), per-plugin enable/disable toggle (`plugin_enabled`, validated via server-side dry-run) with a `Restart required` badge, a `pending_restart` info banner whenever `saved_enabled != enabled`, and a `plugin_boot_fallback_error` warning banner when boot fell back to the built-in catalog.
       - `behavior` (`#settings-sec-behavior`): `default_mode` (`Ask`/`Act`), `default_unattended`, `send_key`, `thinking_display`, `hide_flow_sessions`, browser/sound notifications (`notify_browser` with permission badge + `Test`, `notify_sound` + `Test`), and staged notification controls (`notify_level`: `all`/`attention`/`critical`; `notify_detail`: `full`/`summary`/`minimal`).
       - `appearance` (`#settings-sec-appearance`): theme swatches (`theme`), `font_scale`, `code_wrap`, `ui_language`, and `agent_language`.
       - `runtime` (`#settings-sec-runtime`, with legacy `#settings/system` $\to$ `runtime` alias): concurrency steppers (`max_warm_workers`, `light_concurrency`, `heavy_concurrency`), the 4 **Retention & Auto-Cleanup** hour inputs (`flow_session_retention_hours`/`flow_node_retention_hours`/`flow_node_auto_dismiss_hours`/`session_auto_archive_hours` with default/overridden provenance, reset buttons, and mobile `44px` touch targets), **`#settings-learning-group`** (`auto_adjudicate`, `auto_macro_synthesis`, `prune_idle_epochs` with client-side range guard), the System info grid, Operations links (`Open Model Profiles`, `Open Scheduled Tasks`), and the two-step Factory Reset (explicitly preserving server-side managed provider credentials).
- **`ace-lab serve --fixture`**: boots an isolated temp `core.db` + CAS `blobs/` reading `config.toml` projects dynamically, seeding `[GN] General`, `handoff`, 2-zone Flow DAG, and generated PNG `Visual Evidence` blobs with zero external ACP credentials.

### 7.3 CLI Subcommands (`cmd/ace-lab`)

- `ace-lab init [--config-dir ...] [--data-dir ...]`: writes `examples/{config,engines,routing}.toml` + 5 `models/*.toml`, initializes `core.db` + `blobs/` + `knowledge/`.
- `ace-lab daemon [--config-dir ...] [--data-dir ...] [--runtime-dir ...] [--base-models-dir ...]... [--plugin-dir ...]... [--listen ...] [--compat-listen ...] [--auth-token-file ...]`:
  - **Two-Phase Plugin Bootstrap & CLI Override Re-Application**: **Phase A** loads raw `config.toml` (skipping drop-in plugins so a broken plugin can never block startup), applies CLI flag overrides (`--data-dir`, `--runtime-dir`, `--listen`, `--compat-listen`, `--auth-token-file`), acquires `leader.lock`, opens `blobs/` and `core.db`, and reads persisted `UserSettings` (including `plugin_enabled`, fail-open on read error). **Phase B** calls `loadDaemonBundleWithPluginOverrides` (`LoadConfigBundleWithPluginOverrides`) honoring persisted `plugin_enabled` overrides; if Phase B fails, the daemon logs the error and **fails open** to default `LoadConfigBundleWithPlugins`, forwarding `PluginBootFallbackError` to `Server` for UI surfacing (`plugin_boot_fallback_error`), and **re-applies all CLI overrides** on both normal and fallback paths before linting knowledge dirs (`lintKnowledgeDirs` with `OwnerProfileFile`).
  - **Runtime Wiring (`runtime_adapters.go`, `cmd_daemon.go`)**: configures `acp.WithManagedCredentialsDir(<data_dir>/credentials)` and `policy.WithProtectedPaths`, threads `bundle.Daemon.OwnerProfileFile` across all session/flow/reviewer/swarm/ctl/server knowledge loaders and `SyncDiskKnowledgeToLedger`, auto-selects `quota.NewCompositeGuard` when `len(cfg.Quota.Buckets) > 0`, instantiates `swarm.NewEngine` with live `SettingsProvider`/`ProfileProvider` alongside `flow.NewEngine`, and wires `gate.WithSwarmReviewer(&daemonSwarmReviewAdapter{...})` + `gate.WithSettingsProvider(liveSettings)` onto `GateRunner`. `daemonSwarmReviewAdapter.RunReviewSwarm` runs lens-only review swarms (`IncludeAnchor = false`, `Wait = true`), capping `WorkerCount = 1` whenever the resolved lens engine kind is `""` or `"acp_stdio"` to prevent subprocess fan-out, and forwards all consensus/rejected digest findings with their verification statuses for `internal/gate` to filter independently.
  - **Recovery, Sweeps & Listeners**: recovers interrupted turns, Flow runs (`RecoverInterruptedRuns`), and Swarms (`SwarmEngine.RecoverInterrupted`), resolves the proposal adjudicator dynamically via `Server.buildDefaultProposalAdjudicator` (honoring live profile overrides and `[learning]` overrides, and checking `DisallowModels` / `optional_profiles` / `match_patterns`), syncs projects, idempotently backfills pre-existing on-disk knowledge into `knowledge_items` via `gate.SyncDiskKnowledgeToLedger` (non-fatal warning on error), then runs a startup sweep plus a **`15m` ticker** (`runDaemonFlowSweeps`, with periodic sweeps canceled immediately on drain) reading live `UserSettings` in order: (1) flow-session purge (`flow_session_retention_hours`, default `72h`, before node purge so `sessions.flow_node_id` stays intact — cleaning scratch dirs, trial skills, and `CheckpointManager.DeleteSessionRefs`), (2) idle user session auto-archive (`session_auto_archive_hours`, default disabled, preserving `updated_at`), (3) flow-node auto-dismiss (`flow_node_auto_dismiss_hours`, default `24h`, preserving `updated_at`), (4) inactive flow-node & 0-node ghost-run/worktree purge (`flow_node_retention_hours`, default `168h`), (5) Swarm retention sweep (`SwarmEngine.SweepExpiredRuns`, `swarm.retention_hours`, default `168h`) and `Store.PruneQuotaUsageHourly` (95-day retention), and **(6) guarded idle sleep-time consolidation (`maybeRunIdleConsolidation`, skipped on startup sweep; on 15m ticker requires `!srv.IsDraining()`, `pool.ActiveTurnCount() == 0`, `swarmEngine.ActiveRunCount() == 0`, `pool.ActiveWarmWorkers() < pool.MaxWarmWorkers()`, healthy adjudicator quota via `isAdjudicatorQuotaHealthyWithSettings` — resolving `resolveAdjudicatorQuotaTargetWithSettings` against live `UserSettings` read through the optional `daemonSettingsGetter` capability (`CurrentSettings()`), where explicit `[learning]` `adjudicator_*` overrides win and otherwise the live `FeatureSlotReview` binding is preferred over the static `[roles.reviewer]` routing binding — AND `globalEpoch - lastGlobalEpoch >= 5` [`minConsolidationEpochDelta`] OR (effective `AutoAdjudicate` enabled AND unadjudicated proposals exist); skips quietly on `gate.ErrConsolidationInProgress` when a consolidation is already active; persists state in `app_settings.sleep_time_consolidation_state_v1`)**, stopping/evicting idle warm ACP workers on archive/purge and broadcasting WebSocket refresh events (`session_updated` / `flow_progress`) alongside 6h blob/checkpoint GC; binds `<runtime_dir>/ipc.sock` (`0600`), HTTP/WS listener, and optional `compat_status_listen`.
- `ace-lab ctl` (symlink `ace-ctl`): `status`, `acp-run --role <role> [--archive]` (threading `OwnerProfileFile` into `knowledge.LoadSessionKnowledge`), `flow list|run|ack|steer`, `fts rebuild`, `gc` (online `POST /api/v1/ops/gc` or offline DB/blob/checkpoint GC + safe 7-day Go build cache pruning via `procutil.PruneGoBuildCache` resolving `$GOCACHE` [skipping `"off"`] $\to$ `$XDG_CACHE_HOME/go-build` $\to$ `$HOME/.cache/go-build`, returning `gocache_pruned_files` & `gocache_pruned_bytes`), `reflect`, **`consolidate [--project <id>] [--dry-run] [--async] [--max-batches <0..20>] [--timeout <dur>]`** (`POST /api/v1/ops/consolidate`, default `30m` timeout, `--async` submits `async: true` and returns the `202 Accepted` tracked background job status immediately, `--max-batches` validated `0..20` both client-side and server-side with `0` = server default `5`), `engine-audit` (including `openai_http` endpoint checks), `mcp-stdio --session <id>`, `pre-tool-use-hook`, `pre-invocation-hook`, `post-invocation-hook`, `stop-hook`.
- `ace-lab check-config [--config-dir ...] [--base-models-dir ...]... [--plugin-dir ...]... [--project-toml ...]`: static strict TOML + plugin + inheritance + glob + knowledge validator (threading `DaemonConfig.OwnerProfileFile` into `lintKnowledgeDirs` / `LinterOptions.OwnerProfileFile`).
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

### 7.5 Offline-Sandboxed Nix Flake (`package.nix`, `flake.nix`, `nix/module.nix`)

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
- **`nix/module.nix` (`nixosModules.default`)**:
  - Declares `services.ace-lab` (`enable`, `package`, `user`, `group`, `configDir`, `dataDir`, `runtimeDir`, `baseModelsDirs`, `plugins`, `listenAddr`, `compatListenAddr`, `authTokenFile`, `extraArgs`, etc.).
  - Runs `ace-lab check-config` in `ExecStartPre`, launches `ace-lab daemon` as hardened `ace-labd` (`KillMode=mixed`, `TimeoutStopSec=40s`, `MemoryHigh=3584M`, `MemoryMax=4096M`, `ProtectSystem=strict`, `RuntimeDirectoryMode=0700`).
- **`flake.nix`** (`forAllSystems = nixpkgs.lib.genAttrs [ "x86_64-linux" "aarch64-linux" ]`, zero external flake dependencies beyond `nixpkgs`):
  - `nixosModules.default`: `import ./nix/module.nix`.
  - `packages.default`: `pkgs.callPackage ./package.nix {}`.
  - `devShells.default`: `go`, `gcc`, `git`, `sqlite`, `nodejs`, `gopls`, `golangci-lint`.
  - `checks.${system}` (100% networkless Nix sandbox safe by reusing `aceLab.overrideAttrs` with `buildPhase = "true"` + explicit `checkPhase`):
    1. **`test`**: `CGO_ENABLED=1`, `ACE_REQUIRE_NODE=1`, `nativeCheckInputs += [ git nodejs python3 curl ]`, runs `go test -race -count=1 -shuffle=on -timeout=180s ./...`.
    2. **`vet`**: runs `go vet ./...`.
    3. **`fmt`**: verifies `gofmt -l .` is empty.
    4. **`check-config`**: validates `examples/` (`exit 0`), every directory under `profiles/*` with `--base-models-dir examples/models` plus its `ext-plugins/` directory and each individual `ext-plugins/*/plugin.toml` (`exit 0`), and asserts every invalid fixture in `tests/config-invalid/*` exits `1` with non-empty stderr.
    5. **`static`**: verifies `${aceLab}/bin/ace-lab` is executable and statically linked (zero ELF `INTERP` or `NEEDED` entries via `readelf`), confirms `ace-fake-acp` is absent and `ace-ctl`/`ace-migrate` symlinks exist, runs `node --check` on every `internal/web/static/js/*.js` and `internal/web/static/app.js`, and executes `go test -count=1 -run 'TestEmbeddedSPAStaticIntegrityWCAGAndZeroHostLeakage|TestPartIZeroPartIILeakageASTAndTextScan|TestNoSwallowedErrorsAST' ./internal/web ./internal/config`.

### 7.6 Part II Reference Deployment Profile (`profiles/attodao/`)

All deployment-specific configuration lives strictly outside Part I under `profiles/attodao/`, decomposed into a thin core (`config.toml` / `engines.toml` / `routing.toml`), drop-in `plugins/` that own their own engines, roles, catalogs and jobs, and host-specific `ext-plugins/`:
- `config.toml`: core daemon/execution/ship/notifications/swarm scalars (`max_concurrent_subprocesses = 6`, `max_warm_workers = 3`, `[execution]`, `[ship]`, `[notifications]`, `[swarm]`, `auth_token_file`, `allowed_origins`, `approvals`, `plugins_dirs = []`), the **generic** `[quota]` defaults (`mode = "unlimited"`), and an empty `[learning]` adjudicator (`adjudicator_engine`/`adjudicator_model`/`adjudicator_effort` all `""`, inheriting `[roles.reviewer]` unless overridden). It intentionally declares **no** projects, quota buckets, swarm presets or scheduled jobs — those are contributed by the plugins below.
- `engines.toml`: minimal `[engines]` table; every concrete engine (`agy-acp`, `opencode-acp`, `routerplus`, `strata-acp`) is contributed by a plugin.
- `routing.toml`: single-line `disallow_models = ["claude-opus-*"]`; roles, `optional_profiles` and the `[[models]]` catalog are plugin-owned.
- `models/.gitkeep`: placeholder only — the standalone 1:1 catalog model TOML files live inside each plugin's `models/` directory.
- `plugins/` (4 drop-in plugin directories, auto-discovered from `<config_dir>/plugins`, validated as part of the profile by `flake.nix` `checks.check-config`):
  - `agy-acp/` — `category = "acp_adapter"`: `[engines.agy-acp]` (`kind = "acp_stdio"`, `command = "agy"`, `args = ["acp"]`) with `[engines.agy-acp.acp_dialect]` (`system_prompt_meta_namespace = "antigravity.google"`, `add_dir_flag`, `hooks_rel_path`, `skills_rel_dir`); all 4 roles (`architect` = `gemini-4-carbon`, `implementer` = `gemini-4-neon`, `reviewer` = `gemini-4-carbon` with `vision = true` for cross-model code review / VLM / selection, `fast` = `gemini-helium`); 7 `[[models]]` catalog entries (4 Gemini tiers, `claude-sonnet-5-5`, and 2 orchestrator models); `[quota_override]` (`mode = "command"`, `probe_command = ["agy", "usage", "--json"]`), `[quota_group_map]` (`agy:gemini`, `agy:claude`), `[quota_bucket_model_globs]`, and the `quota-governor` `[[scheduled_jobs]]` entry (`*/15 * * * *`, `trigger = "pre-run"`, `ace-ops-quota-governor`); plus `models/{gemini-4,gemini-4-reviewer,claude-sonnet-5-5}.toml` (`standard`-preset standalone 1:1 profiles enforcing continuous Flow DAG continuity and Japanese user-facing Flow/Swarm titles alongside English code/IDs/`prompt_spec`/logs/commits) and `models/gemini-4-fast.toml` (`minimal` preset, `reasoning_trace_mode = "none"`, lightweight `fast`-role profile without the Flow DAG / Japanese title directives).
  - `opencode-acp/` — `category = "acp_adapter"`: `[engines.opencode-acp]` (`kind = "acp_stdio"`, `unlimited_quota = true`, `supports_native_tool_disable = true`), `[optional_profiles.claude_sonnet]` (`anthropic/claude-sonnet-4-6`), 1 `[[models]]` entry, and `models/claude-sonnet-4-6.toml` (`standard`-preset standalone 1:1 profile with continuous Flow DAG & Japanese title directives).
  - `routerplus/` — `category = "provider"`: `[engines.routerplus]` (`kind = "openai_http"`, `endpoint = "https://api.routerplus.com/v1"`, `api_key_file`, `quota_bucket = "routerplus:pass"`, `max_concurrent_requests = 8`, `max_rpm = 110`, `supports_reasoning_effort = true`), `[optional_profiles.deepseek_v4]` (`deepseek/deepseek-v4.1-flash-1214`), 1 `[[models]]` entry, `[quota_buckets."routerplus:pass"]` (`mode = "budget_rate"`, `billing_cycle_day = 29`, `billing_timezone = "Asia/Tokyo"`, `soft_daily_limit = true` with `on_soft_daily_limit = "fallback"` to `agy-acp` / `gemini-4-neon` `high`, `wait_on_exhaustion = false`, pricing), `[swarm_presets.{explore,review,final_review}]` (anchor + lens definitions), and `models/deepseek-v4.toml` (`standard`-preset standalone 1:1 profile with continuous Flow DAG & Japanese title directives).
  - `attodao-workspace/` — `category = "environment"`: `owner_profile_file = "${PLUGIN_DIR}/OWNER_PROFILE.md"`, the co-located `OWNER_PROFILE.md` (single continuous Flow DAG per task via `ace_flow_create` + `ace_flow_add_nodes` with explicit `depends_on` edges, concise Japanese user-facing Flow/Swarm titles alongside English code/specs/logs/commits), `stale_terms` (Hermes-era term hygiene) + `grandfathered_skills`, all 15 `[[projects]]` catalog entries, and the `sessions-maint` `[[scheduled_jobs]]` entry (`40 4 * * *`, `trigger = "timer"`, `ace-ctl gc`).
- 4 host-specific `ext-plugins/` addons, each declaring an explicit `category` and validated independently and together in `flake.nix` `checks.check-config`:
  - `forgejo-ops/plugin.toml` (`category = "ops"`): Forgejo webhook/PR/merge overrides and CI repro integration.
  - `hypermonitor/plugin.toml` (`category = "ops"`): hardware status deck `compat_status_listen` override and probe rules.
  - `offload-rig/plugin.toml` (`category = "environment"`): `execution_override` (`offload_broker_url`, `offload_command`, lease/WoL timeouts).
  - `strata/` (`category = "provider"`): `plugin.toml`, `README.md`, `models/strata-local.toml`, and `scripts/{ensure-strata.sh,plamo-bridge.sh}` (local GPU inference engine with `pre_turn_command` and `plamo-bridge` translation middleware).

---

## 8. Implementation Waves & Verification Gates (All Waves Delivered)

Every layer compiles cleanly with zero upward or cross-wave imports and passes all cumulative gates. The repository maintains **7 synchronized native Go Fuzz targets**: `FuzzGlobstarMatch` (`./internal/glob`), `FuzzPolicyProbeCommand`, `FuzzCheckShellCommand`, `FuzzResolveCanonicalPath` (`./internal/policy`), `FuzzHashlineEdit`, `FuzzFuzzy4StageEdit`, and `FuzzV4APatch` (`./internal/edit`).

| Wave | Owned Packages & Files | Inter-Wave Contract Delivered | Mandatory Wave Acceptance Commands |
|---|---|---|---|
| **Wave 1: Glob, ProcUtil, GitLock, Config, DB & CAS Foundation** | `go.mod`, `internal/glob`, `internal/procutil`, `internal/gitlock`, `internal/config`, `internal/blobs`, `internal/db`, `examples/**`, `tests/config-invalid/**` | $O(P \times S)$ `MatchGlobstar`; cross-platform PGID/reaper/ring/scrubbing + `ReadSystemPressure` & `PruneGoBuildCache` in `procutil`; `WithWorktreeLock` & `WithRepoRefLock` (`ace-refs.lock`); strict TOML schemas (`max_concurrent_subprocesses`, `[quota.buckets.*]`, `[swarm]`/`[swarm.presets.*]`, `openai_http` `EngineSpec` fields & header guards, `[learning]` + `UserSettings`) + drop-in `plugins.go` + `inherits`; `"sqlite"` writer/reader/RO-archive pools with migrations `v1..v9` (`quota_usage_hourly`, `swarm_runs`, `swarm_members`, `swarm_entries`, 6 `flow_nodes` routing columns, `v9` composite `PRIMARY KEY (run_id, id)` on `flow_nodes`); `BuildFTS5MatchQuery`; `PromoteSessionProjectTx`; `handoff_cards` CAS; configurable flow-session purge & idle session auto-archive + bare 64-hex zstd CAS + 14d GC (protecting `swarm_entries` & `swarm_members.spilled_blob_hashes_json`). | `test -z "$(gofmt -l .)"` && `go vet ./...` && `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...` && `go test -fuzz=FuzzGlobstarMatch -fuzztime=5s ./internal/glob` |
| **Wave 2: Policy Broker, Edit Engine, Knowledge & MCP** | `internal/policy`, `internal/edit`, `internal/knowledge`, `internal/mcp` | Shell lexer + default-deny `ValidateReadOnlyProbe` allowlist + bare/flag `EvalSymlinks` + `SkillsMountDir` read-only isolation + two-tier `strictReadOnly` shell hardening + hardened `RenderAndValidateMacroStep` + scratch boundary + 3-Strike; `EditStrategy` Registry (`hashline`, `fuzzy_4stage`, `v4a_apply_patch`, `read_only`); 3-layer Knowledge Linter; 29-tool `"ace"` MCP server (7 core incl. static `ace_macro` + 7 flow [with per-node model/fallback routing] + 7 swarm + 8 workspace admin) with `ToolVisibilityContext`, `CallToolInProcess`, `EphemeralNoSessionRow`/`OnBlobSpilled`, skill-hit hook, `tool_command_log` telemetry, keepalive & `>16 KiB` CAS spill. | `test -z "$(gofmt -l .)"` && `go vet ./...` && `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...` && `go test -fuzz=FuzzPolicyProbeCommand -fuzztime=5s ./internal/policy` && `go test -fuzz=FuzzCheckShellCommand -fuzztime=5s ./internal/policy` && `go test -fuzz=FuzzResolveCanonicalPath -fuzztime=5s ./internal/policy` && `go test -fuzz=FuzzHashlineEdit -fuzztime=5s ./internal/edit` && `go test -fuzz=FuzzFuzzy4StageEdit -fuzztime=5s ./internal/edit` && `go test -fuzz=FuzzV4APatch -fuzztime=5s ./internal/edit` |
| **Wave 3: Notify, Quota, Real ACP & `openai_http` Runtime & `ace-fake-acp`** | `internal/notify`, `internal/quota`, `internal/acp`, `cmd/ace-fake-acp` | `EventBus` (persistent + ephemeral) + `OutboxWorker` + `NotificationSink`; `QuotaGuard`, `CompositeGuard` (`quota_usage_hourly`, billing-cycle/rolling-24h/soft-daily `ErrSoftQuotaFallback`, `!IsWaitableExhaustion`, per-bucket `wait_on_exhaustion`, `EstimateCostUSD`, explicit `QuotaBucket` precedence) + nested usage probe parser + `WaitUntilAvailable`; `EngineDriver` (`acp_stdio` + zero-subprocess Pure-Go `openai_http` SSE driver with `api_key_file` cache, semaphore released during tools, RPM pacer, `reasoning_content` purge, parallel RO tool batching, atomic in-memory `Steer()`, `429 Retry-After` backoff, mid-stream budget abort), two-tier deadlock-free `max_concurrent_subprocesses` semaphore, `PinSessionDriver`, `TurnTrace` + `stream_delta`, `<runtime_dir>/drivers/<ulid>` hooks, `.queue.lock` steer, `KillWorkerGroup` ($\le 2.0\text{s}$); hook-executing `ace-fake-acp`. | `test -z "$(gofmt -l .)"` && `go vet ./...` && `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...` && `CGO_ENABLED=0 go build ./cmd/ace-fake-acp` |
| **Wave 4: Ship, Visual Evidence, Tier 4 Gate, Learning Loop, Flow DAG & Read-Only `SwarmEngine`** | `internal/ship`, `internal/visual`, `internal/gate`, `internal/flow`, `internal/swarm` | `ACE_SHADOW_INDEX` + `refs/ace/cp/` + `ace-refs.lock` checkpoints (`DeleteSessionRefs`), Rewind, `ShipPolicy`, symlink-safe `.ace-scratch-imported/` worktree prep; `evidence.json` v2 (B1/B2/B3); `ExecutionRouter` + `LocalExecutor` + real `HttpOffloadBroker` (`ExecRequest.NoWake` / `HOST_OFFLINE_NO_WAKE` instant local fallback); `EvidenceDataBoundaryPrompt` across `ACPReviewer`, `ACPVLMInspector`, `ACPAnonymousSelector`, & `ProposalAdjudicator`; `MineToolMacros`, `AdvanceActivityEpochAndUsage`, 4-phase `RunSleepTimeConsolidation`; `FlowEngine` MPSC DAG (`agent`/`exec`/`select` + per-node model/fallback routing + Strike-2 escalation + soft-quota fallback + auto-repair inheritance + `OnRunTerminal` + retention sweeps); dedicated read-only `SwarmEngine` (separate from `FlowEngine`: zero-token pre-hydration KV sharing, review cap `<= 5`, collapsed fallback, `blind`/`shared_board`, warm Anchor Phase 1 $\to$ 2 pinned adjudication, 0-token disk/snippet verifier, `go/parser` AST symbol bucketing, workspace drift detection, recovery & retention). | `test -z "$(gofmt -l .)"` && `go vet ./...` && `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...` |
| **Wave 5A: HTTP/WS/IPC/Compat Server & `ace-lab` CLI** | `internal/server`, `cmd/ace-lab` | Complete `/api/v1/*` (auth, settings, projects, sessions, workspace files, 5-step `handoff-reply`, flows [per-node model/fallback routing], 5 `/api/v1/swarms*` routes, `bootstrap`/`ops` `quota_buckets` telemetry, `ops/gc` GOCACHE pruning, `ops/consolidate`, proposals, knowledge, profiles, tasks, incidents, webhooks, hardened `/blobs/{sha256}`), gapless WS `/api/v1/stream` (incl. `swarm_member_delta`, `swarm_updated`, `swarm_entry`, `consolidation_updated`), `<runtime_dir>/ipc.sock` (`0600`), compat `GET /api/status`, `serve --fixture`, and `cmd/ace-lab` (`init`, `daemon` with `CompositeGuard`, `SwarmEngine` recovery/shutdown/15m retention + `PruneQuotaUsageHourly` + `ActiveRunCount() == 0` idle-consolidation gate, `ctl` incl. `gc` GOCACHE pruning & `consolidate --async`, `check-config`, `serve`, `migrate`). | `test -z "$(gofmt -l .)"` && `go vet ./...` && `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...` && `CGO_ENABLED=0 go build ./cmd/ace-lab` |
| **Wave 5B: Embedded v8+ Borderless SPA & WCAG/Fixture UI** | `internal/web` (`embed.go`, `static/{index.html,app.css,app.js}`, `static/js/*.js`), static wiring in `cmd/ace-lab` | Zero-npm `//go:embed` modular v8+ SPA (13 `js/*.js` modules incl. `view_swarm.js` and `view_settings.js` registered in `ScriptLoadOrder` and `index.html`): 6 themes, 1:1 `en`/`ja` i18n, zero native `<select>`, zero new `:root` CSS tokens, live `TurnTrace` streaming, `#inline-swarm-card`, `#swarm` view (keeping Phone Bottom Nav strictly at 5 slots), Flow `.node-model-badge`, Top-Bar Workers Popover & Settings 6-section (`models`/`providers`/`plugins`/`behavior`/`appearance`/`runtime`, `system -> runtime` alias, memory-only `credentialDrafts`, `#settings-quota-buckets-group` telemetry), Workspace Files drawer, Chat/Flow/Swarm/Tasks/Knowledge/Profiles/Settings views; `node --check` on all 14 JS files + Go WCAG 2.1 contrast & zero-host-leakage static suite + fixture DOM verification. | `test -z "$(gofmt -l .)"` && `go vet ./...` && `for js in internal/web/static/js/*.js internal/web/static/app.js; do node --check "$js"; done` && `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...` && `CGO_ENABLED=0 go build ./cmd/ace-lab` |
| **Wave 6: `internal/migrate`, `profiles/attodao/`, NixOS Module & Flake** | `internal/migrate`, `profiles/attodao/**`, `nix/module.nix`, `package.nix`, `flake.nix` | `import-hermes` over real `state.db`/`runs.db`/`kanban.db` schemas (non-destructive filter, 3-tier withheld rescue + `migration-unrecovered.jsonl`, `0444` `archive.db` + FTS5); decomposed `profiles/attodao/` (core `config.toml`/`engines.toml`/`routing.toml` + `models/.gitkeep` + 4 drop-in `plugins/` [`agy-acp`, `opencode-acp`, `routerplus`, `attodao-workspace`] owning their engines, roles, catalogs, quota buckets, swarm presets, jobs and co-located `OWNER_PROFILE.md` + 4 host-specific `ext-plugins/`); `nix/module.nix` (`services.ace-lab`); offline-sandboxed `package.nix` & `flake.nix` (all 5 checks). | `CGO_ENABLED=1 go test -race -count=1 -shuffle=on ./...` && `nix flake check -L` |
| **Wave 7: Static Binary Live E2E & RSS Gate** | Full compiled binary live verification (0 new feature packages) | Boot `nix build` `CGO_ENABLED=0` `ace-lab daemon` wired to `ace-fake-acp`: verify static ELF, `leader.lock`, full REST + WS + `ipc.sock` MCP + `PreInvocation` steer + Handoff `409`/`422` CAS + Visual Gate + Flow DAG + Projectless promotion + compat `/api/status` + 3-phase `SIGTERM` shutdown, `/proc/<pid>/status` `VmRSS <= 100 MiB`, and `0` leaked child PGIDs. | `nix build -L` && `nix flake check -L` && live E2E binary smoke suite |
