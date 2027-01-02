# ace-lab

Pure-Go, headless, evidence-first, multi-project orchestration daemon for Bring-Your-Own-ACP engines (`GPL-3.0-or-later`).

## Overview

`ace-lab` is a single static-friendly Go binary (`CGO_ENABLED=0` in production) that orchestrates multiple repositories and Bring-Your-Own-ACP coding engines behind a unified SQLite/FTS5 store, a hardened Policy Broker, an embedded zero-build web UI, and a built-in multi-wave Flow DAG engine.

## Key Features

- **Bring-Your-Own-ACP Engines & Adaptive Model Profiles**: Speaks standard stdio ACP JSON-RPC 2.0 via an extensible `EngineDriver` interface, with a declarative model catalog, per-model effort levels (`low`/`medium`/`high`/`xhigh`), 2-level `inherits` `ModelBehaviorProfile` resolution, live streaming `TurnTrace` deltas, race-free mid-turn steer hooks, pre-turn hooks, and `QuotaGuard` enforcement.
- **Native Multi-Wave Flow DAG**: Built-in `FlowEngine` supporting `agent`, `exec` (0-ACP slot occupancy), and `select` (0-token single-winner fast path or quota-guarded anonymized multi-candidate selection with a worktree selection barrier) nodes, dynamic node injection (`AddNodes`), live `skip`/`retry`/`steer`/`ack`, isolated git worktrees and repo-less `_scratch` workspaces, and automated expiry/GC sweeps.
- **Mechanical Verification Gates & Visual Evidence**: Isolated `LocalExecutor` semaphore classes (`light`, `heavy`, `device:<name>`) plus an optional HTTP lease-based offload broker, Tier 4 `GateRunner`, 3-stage `VisualEvidence` (PNG/JPEG pixel diff, typed DOM/WCAG contrast checks, and bounded VLM self-inspection short-circuited on B1/B2 failures), `post_apply_probes` with automatic rollback, and shadow-index git checkpoints with 3-mode `Rewind` and configurable `ShipPolicy`.
- **Built-in `ace` MCP Server & Policy Broker**: Exposes 31 lexicographically sorted MCP tools (9 core/context tools including read-only `ace_search`, static `ace_macro`, and side-session `ace_parent_context`, 7 Flow DAG tools, 7 read-only Swarm tools, and 8 Workspace Admin tools) over `<runtime_dir>/ipc.sock` (`0600`), guarded by a deterministic shell lexer, default-deny read-only probe allowlist, symlink-safe path boundary checks, 3-strike hard locks, and double-checked `HandoffCard` verification probes.
- **3-Layer Knowledge & Proposals**: Always-on token-budgeted `OWNER_PROFILE.md` and `rules/*.md` (including path-glob gated rules), `skills/*/SKILL.md` hygiene linting, read-only `vendor-skills/`, structured global and per-project facts (with 7-day git-revert undo), and a `knowledge_proposals` review/approval lifecycle.
- **Drop-In Plugin System & NixOS Integration**: Declarative `plugin.toml` drop-ins (`--plugin-dir` or `daemon.plugins_dirs`) contributing engines, model catalogs, middleware, notification webhooks, scheduled jobs, probe allowlist rules, and overrides, plus a hardened NixOS module (`nixosModules.default` in [nix/module.nix](nix/module.nix)).
- **Embedded Zero-Build Web UI (v8+ Borderless SPA)**: Served directly via `//go:embed` with zero npm build step; includes 6 themes, `en`/`ja` i18n, live reasoning/tool traces, resizable Workspace Files drawer, and dedicated **Chat**, **Flow**, **Tasks**, **Knowledge**, **Profiles**, and **Settings** views.

## Architecture

- Single Go binary (`ace-lab`, plus `ace-ctl` and `ace-migrate` argv[0] symlinks) with pure-Go SQLite/FTS5 (`modernc.org/sqlite`, driver name `"sqlite"`), zstd-backed SHA-256 CAS blob storage, and strict acyclic package layering (`L0` -> `L8`):
  - `L0`: `blobs`, `edit`, `glob`, `procutil`, `web`
  - `L1`: `config`, `gitlock`, `migrate`
  - `L2`: `db`, `knowledge`, `policy`, `quota`
  - `L3`: `mcp`, `notify`, `ship`, `visual`
  - `L4`: `acp`
  - `L5`: `gate`, `swarm`, `cmd/ace-fake-acp`
  - `L6`: `flow`
  - `L7`: `server`
  - `L8`: `cmd/ace-lab`
- Detailed architecture, schemas, and API contracts: [docs/design.md](docs/design.md).
- Machine-verified Tier-1 contracts (single sources of truth): [architecture-layers.md](docs/contracts/architecture-layers.md), [schema-ledger.md](docs/contracts/schema-ledger.md), [api-and-mcp.md](docs/contracts/api-and-mcp.md), [ui-tokens-and-views.md](docs/contracts/ui-tokens-and-views.md).
- Product and UX specification: [docs/spec.md](docs/spec.md); visual reference mock: [docs/mock/ace-lab-v8.html](docs/mock/ace-lab-v8.html).
- Adversarial verification and anti-slop test contract: [docs/test-plan.md](docs/test-plan.md).

## Dependencies

Strictly 5 external pure-Go root modules:

- `modernc.org/sqlite` (driver name `"sqlite"`)
- `github.com/BurntSushi/toml`
- `github.com/coder/websocket`
- `github.com/klauspost/compress`
- `github.com/oklog/ulid/v2`

## Quickstart

### Initialize, Validate, and Run

```bash
# Build the static-friendly binary (or use `nix build`)
nix build

# Initialize starter configuration templates, core.db, blobs/, and knowledge/
./result/bin/ace-lab init

# Validate TOML configs, profile inheritance, globs, and knowledge budgets
./result/bin/ace-lab check-config

# Preview the embedded web UI immediately with seeded fixture data (zero ACP credentials required)
./result/bin/ace-lab serve --fixture --listen 127.0.0.1:8790

# Run the resident daemon (HTTP/WS, ipc.sock, optional compat listener)
./result/bin/ace-lab daemon
```

### Development & Verification Toolchain

Run formatting, static analysis, race-enabled tests, JS syntax checks, and fuzzers via Nix:

```bash
nix shell nixpkgs#go nixpkgs#gcc nixpkgs#git nixpkgs#nodejs nixpkgs#golangci-lint -c bash -euo pipefail -c '
  test -z "$(gofmt -l .)"
  go vet ./...
  golangci-lint run --enable-only=errcheck ./...
  for js in internal/web/static/js/*.js internal/web/static/app.js; do node --check "$js"; done
  CGO_ENABLED=1 go test -race -count=1 -shuffle=on -timeout=300s ./...
  go test -fuzz="^FuzzGlobstarMatch$" -fuzztime=5s ./internal/glob
'

# Or run all offline-sandboxed flake checks (test, vet, fmt, check-config, static)
nix flake check -L
```

## License

`GPL-3.0-or-later`. See [LICENSE](LICENSE).
