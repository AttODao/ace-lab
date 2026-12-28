# ace-lab

Pure-Go, headless, evidence-first multi-project orchestrator for Bring-Your-Own-ACP engines (`GPL-3.0-or-later`).

## Authoritative Docs
- `docs/spec.md`: Product and UX specification (Part I generic core + Part II reference profile, kept synchronized with current implementation).
- `docs/design.md`: Acyclic Go architecture (`L0` -> `L7`), schemas, security contracts, MCP/ACP/Flow/Knowledge runtime, and verification contract.
- `docs/test-plan.md`: Adversarial test plan, anti-slop rules (`S1`-`S9`), and independent fuzz oracles (`F1`-`F7`).
- `docs/mock/ace-lab-v8.html`: Current v8+ borderless visual reference mock (supersedes `docs/mock/ace-lab-v7.html`, kept for legacy reference).

## Engineering Rules
- Go module: `github.com/AttODao/ace-lab` (`go 1.27`). Invoke tools via `nix shell nixpkgs#go nixpkgs#gcc nixpkgs#git nixpkgs#nodejs nixpkgs#golangci-lint`.
- External dependencies are restricted strictly to 5 pure-Go root modules: `modernc.org/sqlite`, `github.com/BurntSushi/toml`, `github.com/coder/websocket`, `github.com/klauspost/compress`, `github.com/oklog/ulid/v2`.
- Use driver name `"sqlite"` (never `"sqlite3"`). Always enforce `PRAGMA foreign_keys = ON` on both writer and reader pools and `PRAGMA query_only = 1` on reader/archive pools.
- Respect strict acyclic layering (`L0` -> `L7`); zero upward or cross-wave imports.
- Keep Part I (`cmd/`, `internal/`, `examples/`, `nix/`, `docs/mock/`, `flake.nix`, `package.nix`, `README.md`) free of deployment-specific hostnames, paths, viewports, project names, and model pins.
- Whenever features or behavioral changes are implemented, update `docs/spec.md` and `docs/design.md` in text so the documentation accurately describes actual software behavior before completing the task.
- Follow anti-slop test rules (`S1`-`S9`): exact assertions and independent fuzz oracles, real `modernc.org/sqlite` files, tri-modal coverage, zero swallowed errors (no `_ = fn()`), zero `time.Sleep` in `*_test.go`, no unconditional `t.Skip()`, isolated temp XDG dirs, and side-effect counters asserted equal to `0` on rejection/rollback paths.
- After verified implementation work, complete apply-ready preparation by default (`gofmt`, tests, `golangci-lint`, commit, push, downstream flake input update if applicable, and a HandoffCard when host apply requires human execution).
- Keep all code, comments, commit messages, and documentation in English.
