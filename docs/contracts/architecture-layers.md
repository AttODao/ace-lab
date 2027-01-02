# Tier-1 Contract — Architecture Layers (L0..L8)

Status: normative single source of truth (SSOT). Machine-verified.

- Module path: `github.com/AttODao/ace-lab`
- Non-test Go packages covered: **23** (every package reported by `go list ./...`)
- Layer rule (invariant): for every internal import edge `importer -> imported`,
  `layer(importer) > layer(imported)`. Same-layer and upward imports are forbidden.
  The graph is therefore strictly acyclic by construction.
- Standard library and third-party imports are unrestricted and are not listed below.

## Layer Table

`Allowed Imports` lists the internal (`github.com/AttODao/ace-lab/...`) packages that the
package imports today, with the layer of each dependency in parentheses.

| Layer | Package | Responsibility | Allowed Imports |
| --- | --- | --- | --- |
| L0 | `internal/blobs` | Content-addressed blob store: SHA-256 addressing, optional zstd compression, relative storage paths, blob file removal | none |
| L0 | `internal/edit` | Edit-strategy registry: fuzzy multi-stage matching, hashline rendering, strategy input schemas | none |
| L0 | `internal/glob` | Glob pattern compilation, normalization, and match helpers | none |
| L0 | `internal/procutil` | Process-group execution, timeouts, output truncation, sanitization helpers | none |
| L0 | `internal/web` | Embedded zero-build SPA assets, `ScriptLoadOrder`, favicon/manifest constants | none |
| L1 | `internal/config` | TOML configuration, model behavior profiles, injectable clock, feature model slots, declarative ACE recipes | `internal/glob` (L0), `internal/procutil` (L0) |
| L1 | `internal/gitlock` | Repository lock acquisition and git worktree/commit plumbing | `internal/procutil` (L0) |
| L1 | `internal/migrate` | Read-only legacy state readers, archive writer, auxiliary table readers | `internal/procutil` (L0) |
| L2 | `internal/db` | SQLite three-pool storage, migrations v1..v16, FTS5 search, CAS blob GC | `internal/blobs` (L0), `internal/config` (L1) |
| L2 | `internal/knowledge` | Knowledge ledger, facts/rules/skills, proposal synthesis and linting | `internal/glob` (L0), `internal/procutil` (L0), `internal/config` (L1), `internal/gitlock` (L1) |
| L2 | `internal/policy` | Policy Broker: approvals/deny matching, shell mutation guards, command classification | `internal/glob` (L0), `internal/procutil` (L0), `internal/config` (L1) |
| L2 | `internal/quota` | Quota and usage-window accounting, engine invocation guards | `internal/glob` (L0), `internal/procutil` (L0), `internal/config` (L1) |
| L3 | `internal/mcp` | MCP server, tool registry, per-context tool visibility, output spilling | `internal/blobs` (L0), `internal/edit` (L0), `internal/glob` (L0), `internal/procutil` (L0), `internal/config` (L1), `internal/gitlock` (L1), `internal/db` (L2), `internal/knowledge` (L2), `internal/policy` (L2) |
| L3 | `internal/notify` | Event bus, subscriber fan-out, outbox/webhook delivery | `internal/procutil` (L0), `internal/config` (L1), `internal/db` (L2) |
| L3 | `internal/ship` | Ship pipeline: checkpoint refs, commit/push, apply-ready preparation, policy-guarded `.worktreeinclude` copying | `internal/glob` (L0), `internal/procutil` (L0), `internal/config` (L1), `internal/gitlock` (L1), `internal/db` (L2) |
| L3 | `internal/visual` | Visual capture manifests, image metrics, pixel-diff accounting | `internal/blobs` (L0), `internal/glob` (L0), `internal/config` (L1), `internal/db` (L2) |
| L4 | `internal/acp` | ACP engine manager/pool/driver, turn traces, tool hooks, IPC endpoints | `internal/blobs` (L0), `internal/procutil` (L0), `internal/config` (L1), `internal/gitlock` (L1), `internal/db` (L2), `internal/knowledge` (L2), `internal/policy` (L2), `internal/quota` (L2), `internal/mcp` (L3), `internal/notify` (L3) |
| L5 | `internal/gate` | Verification gate runner and adversarial reviewer orchestration | `internal/blobs` (L0), `internal/glob` (L0), `internal/procutil` (L0), `internal/config` (L1), `internal/gitlock` (L1), `internal/db` (L2), `internal/knowledge` (L2), `internal/policy` (L2), `internal/mcp` (L3), `internal/notify` (L3), `internal/ship` (L3), `internal/visual` (L3), `internal/acp` (L4) |
| L5 | `internal/swarm` | Swarm run engine: lens/anchor members, isolation modes, adjudication | `internal/blobs` (L0), `internal/glob` (L0), `internal/procutil` (L0), `internal/config` (L1), `internal/db` (L2), `internal/policy` (L2), `internal/quota` (L2), `internal/mcp` (L3), `internal/notify` (L3), `internal/ship` (L3), `internal/acp` (L4) |
| L5 | `cmd/ace-fake-acp` | Deterministic fake ACP engine used by tests and fixtures | `internal/mcp` (L3), `internal/acp` (L4) |
| L6 | `internal/flow` | Flow DAG engine: waves, node lifecycle, worktree chaining, node metadata | `internal/procutil` (L0), `internal/config` (L1), `internal/gitlock` (L1), `internal/db` (L2), `internal/notify` (L3), `internal/ship` (L3), `internal/acp` (L4), `internal/gate` (L5) |
| L7 | `internal/server` | REST API, WebSocket stream, IPC mux, embedded SPA static serving | `internal/blobs` (L0), `internal/glob` (L0), `internal/procutil` (L0), `internal/web` (L0), `internal/config` (L1), `internal/gitlock` (L1), `internal/db` (L2), `internal/knowledge` (L2), `internal/policy` (L2), `internal/quota` (L2), `internal/mcp` (L3), `internal/notify` (L3), `internal/ship` (L3), `internal/visual` (L3), `internal/acp` (L4), `internal/gate` (L5), `internal/swarm` (L5), `internal/flow` (L6) |
| L8 | `cmd/ace-lab` | Daemon/CLI entrypoint: flag parsing, dependency wiring, lifecycle supervision | `internal/blobs` (L0), `internal/glob` (L0), `internal/procutil` (L0), `internal/web` (L0), `internal/config` (L1), `internal/gitlock` (L1), `internal/migrate` (L1), `internal/db` (L2), `internal/knowledge` (L2), `internal/policy` (L2), `internal/quota` (L2), `internal/mcp` (L3), `internal/notify` (L3), `internal/ship` (L3), `internal/acp` (L4), `internal/gate` (L5), `internal/swarm` (L5), `internal/flow` (L6), `internal/server` (L7) |

## Layer Summary

| Layer | Packages |
| --- | --- |
| L0 | `internal/blobs`, `internal/edit`, `internal/glob`, `internal/procutil`, `internal/web` |
| L1 | `internal/config`, `internal/gitlock`, `internal/migrate` |
| L2 | `internal/db`, `internal/knowledge`, `internal/policy`, `internal/quota` |
| L3 | `internal/mcp`, `internal/notify`, `internal/ship`, `internal/visual` |
| L4 | `internal/acp` |
| L5 | `internal/gate`, `internal/swarm`, `cmd/ace-fake-acp` |
| L6 | `internal/flow` |
| L7 | `internal/server` |
| L8 | `cmd/ace-lab` |

## Verification Procedure

1. Enumerate the true package graph and imports:

   ```
   CGO_ENABLED=0 go list -f '{{.ImportPath}} => {{.Imports}}' ./...
   ```

2. Assert the package count is exactly 23 and that every `github.com/AttODao/ace-lab/...`
   import in the output maps to a layer strictly lower than the importer's layer.
3. Assert zero same-layer edges and zero upward edges. Any violation means this document
   and the code have diverged; fix the import, not the layer table.
4. Adding a package requires (a) a new row in the Layer Table, (b) a layer assignment that
   keeps the graph acyclic, and (c) re-running step 1.

## Notes

- `internal/web` sits at L0 because it depends only on `embed`, `fmt`, and `io/fs`.
- `cmd/ace-fake-acp` is a `main` package but participates in the layering contract; it is
  placed at L5 because it imports `internal/acp` (L4).
- `internal/migrate` sits at L1 (not L2) because it reads legacy SQLite files directly via
  the sqlite driver without importing `internal/db`.
- `internal/server` is the only package allowed to import `internal/flow` (L6) other than
  `cmd/ace-lab`, which is intentional: the DAG engine must never depend on the HTTP surface.
- `internal/gate` (L5) and `internal/swarm` (L5) both import `internal/ship` (L3) so they can
  consume the single post-turn, git-locked `ship.WorktreeDeltaSnapshot` (sorted changed paths,
  diff line counts, deterministic workspace fingerprint, bounded lazy `go/ast` symbol cache)
  instead of each re-walking the worktree. The edge flows strictly downward (`L5 -> L3`).
- `internal/visual` sits at the same layer as `internal/ship` (`L3`), so it must never import
  `internal/ship`; it receives the snapshot's changed paths and per-check evidence as plain
  values threaded through `internal/gate`.
