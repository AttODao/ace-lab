# ace-lab — AGENTS.md (Tier-0 Fast Router)

Pure-Go, headless, evidence-first multi-project orchestrator for Bring-Your-Own-ACP engines (`GPL-3.0-or-later`).

This file is the **Tier-0 entry point only**. Before editing code, load the Tier-1 contract and the Tier-2 specification section named in the routing table below. Keep this file at **<= 150 lines**; all detail belongs in `docs/contracts/*.md`, `docs/spec.md`, `docs/design.md`, and `docs/test-plan.md`.

## 1. Core Engineering Invariants (non-negotiable)

- **Module & toolchain**: `github.com/AttODao/ace-lab`, `go 1.27`. Invoke tooling via `nix shell nixpkgs#go nixpkgs#gcc nixpkgs#git nixpkgs#nodejs nixpkgs#typescript nixpkgs#golangci-lint`.
- **Dependency ceiling**: strictly 5 external pure-Go root modules — `modernc.org/sqlite`, `github.com/BurntSushi/toml`, `github.com/coder/websocket`, `github.com/klauspost/compress`, `github.com/oklog/ulid/v2`. A 6th root module is a breaking architecture change.
- **SQLite contract**: always driver name `"sqlite"` (never `"sqlite3"`); `PRAGMA foreign_keys = ON` on the writer, reader, and archive pools; `PRAGMA query_only = 1` on the reader and archive pools; never pool-level `ATTACH`; `CurrentSchemaVersion = 16` in `internal/db/schema.go`, with migrations `v1..v16`.
- **Strict acyclic layering (`L0` -> `L8`)**: every package in layer N imports only packages in layers < N; zero upward or cross-layer imports.
  - `L0`: `blobs`, `edit`, `glob`, `procutil`, `web`
  - `L1`: `config`, `gitlock`, `migrate`
  - `L2`: `db`, `knowledge`, `policy`, `quota`
  - `L3`: `mcp`, `notify`, `ship`, `visual`
  - `L4`: `acp`
  - `L5`: `gate`, `swarm`, `cmd/ace-fake-acp`
  - `L6`: `flow`
  - `L7`: `server`
  - `L8`: `cmd/ace-lab`
  - `cmd/ace-fake-acp` is a test-only stdio harness; `docs/contracts/architecture-layers.md` is authoritative for every layer assignment.
  - `internal/swarm` stays strictly read-only and never imports `internal/flow` or `internal/gate`.
- **Part I generic cleanliness**: `cmd/`, `internal/`, `examples/`, `nix/`, `docs/mock/`, `flake.nix`, `package.nix`, `README.md` (and Part I of `docs/spec.md`) stay free of deployment hostnames, operator paths, viewports, project names, and model pins. Deployment specifics live only under `profiles/`.
- **English only**: code, comments, commit messages, and documentation are written in English.
- **Anti-Slop test rules (`S1`-`S9`)** — full text in `docs/test-plan.md` §1.1: exact assertions and independent fuzz oracles (`S1`), real `modernc.org/sqlite` files with FK pragmas (`S2`), tri-modal positive/negative/boundary coverage (`S3`), zero swallowed errors — no `_ = fn()` (`S4`), zero `time.Sleep` in `*_test.go` via injectable `Clock` (`S5`), no unconditional `t.Skip()` and always `-race -count=1 -shuffle=on` (`S6`), real subprocess ACP/offload hygiene (`S7`), zero host-path or Part II leakage in Part I (`S8`), side-effect counters asserted `0` on rejection and rollback paths (`S9`).
- **Mandatory doc sync & knowledge audit**: any feature or behavioral change MUST update `docs/spec.md`, `docs/design.md`, the affected `docs/contracts/*.md`, and `docs/test-plan.md` in text so documentation matches shipped behavior before the task is complete; also audit and synchronize the affected repository and global knowledge (`AGENTS.md`, `.ace/facts.md`, `OWNER_PROFILE.md`, model profiles, and impacted skills/rules) so no stale instruction survives.
- **Apply-ready preparation**: after verified work, finish by default with `gofmt`, `go vet`, `golangci-lint`, race tests, commit, push, and downstream flake input updates where applicable; state any owner-only rebuild or host-apply command verbatim in the final report, and emit a `HandoffCard` only when a human must intervene elsewhere (never for a self-hosted guest rebuild of the agent's own sandbox).

## 2. Task-to-Doc Routing Table

The Tier-1 contracts in `docs/contracts/` are the machine-verified single sources of truth; the Tier-2 sections give the narrative rationale.

| If your task touches ... | Read first (Tier-1 contract) | Then (Tier-2 spec section) |
|---|---|---|
| Layers, package tree, import DAG, Part I purity | `docs/contracts/architecture-layers.md` | `docs/design.md` §1.1-§1.3 |
| SQLite schema, migrations `v1..v16`, FTS5, CAS blobs, GC & retention | `docs/contracts/schema-ledger.md` | `docs/design.md` §3.1-§3.5; `docs/spec.md` §8.1 |
| REST/WS/IPC API, `:9119` compatibility, MCP tool registry & security | `docs/contracts/api-and-mcp.md` | `docs/design.md` §4.3, §7.1; `docs/spec.md` §2.4, §8.2 |
| Web UI, SPA views, theme tokens, i18n, Rewind/evidence UI | `docs/contracts/ui-tokens-and-views.md` | `docs/design.md` §7.2; `docs/spec.md` §5.1-§5.4; `docs/mock/ace-lab-v8.html` |
| ACP wire protocol, drivers, turns, sessions, hooks, quota | — | `docs/design.md` §5.1-§5.6; `docs/spec.md` §2.2, §3.3-§3.4 |
| Policy Broker, edit strategies, shell hardening | — | `docs/design.md` §4.1-§4.2; `docs/spec.md` §2.1 |
| Gates, Visual Evidence, review swarms, Flow DAG, `SwarmEngine` | — | `docs/design.md` §6.1-§6.5; `docs/spec.md` §3.1, §3.6, §4.1-§4.2 |
| Timeout classes, stop SLA, offload routing, Flow `exec` skip/retry policy | `docs/contracts/timeouts.md` | `docs/design.md` §5.4, §5.7, §6.1; `docs/spec.md` §3.1-§3.2 |
| Config schemas, model profiles, drop-in plugins, knowledge loop | — | `docs/design.md` §2.3-§2.5; `docs/spec.md` §6.1-§6.3, §7.1-§7.4 |
| Testing, anti-slop rules, fuzz oracles, verification gates | — | `docs/test-plan.md` §1.1-§1.3, §2.1-§2.9 |

## 3. Verification Command Pipeline

Every change must exit `0` on the full pipeline below (heavy builds may be offloaded, but the same commands must run):

```bash
test -z "$(gofmt -l .)"
go vet ./...
golangci-lint run --enable-only=errcheck ./...
for js in internal/web/static/js/*.js internal/web/static/app.js; do node --check "$js"; done
tsc --project internal/web/tsconfig.json --noEmit
CGO_ENABLED=1 go test -race -count=1 -shuffle=on -timeout=180s ./...
nix flake check -L
```

## 4. Authoritative Documentation Map

- **Tier-1 contracts**: `docs/contracts/architecture-layers.md`, `docs/contracts/schema-ledger.md`, `docs/contracts/api-and-mcp.md`, `docs/contracts/timeouts.md`, `docs/contracts/ui-tokens-and-views.md`
- **Tier-2 specification**: `docs/spec.md` (Part I generic core + Part II `profiles/attodao/`)
- **Tier-2 design**: `docs/design.md` (acyclic `L0` -> `L8` architecture, schemas, security and verification contracts)
- **Tier-2 tests**: `docs/test-plan.md` (anti-slop rules `S1`-`S9` and independent fuzz oracles)
- **Visual reference**: `docs/mock/ace-lab-v8.html` (current v8+ borderless visual mock)
