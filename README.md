# ace-lab

Headless, evidence-first, multi-project orchestration daemon for Bring-Your-Own-ACP engines (`GPL-3.0-or-later`).

## Architecture

- Single Go binary (`ace-lab`) with an embedded web UI (`//go:embed`), pure-Go SQLite/FTS5 (`modernc.org/sqlite`), built-in multi-wave Flow DAG, mechanical verification gates, and adaptive model behavior profiles.
- Strict acyclic package layering (`L0` -> `L7`) documented in [docs/design.md](docs/design.md).
- Product specification in [docs/spec.md](docs/spec.md); verification and anti-slop test contract in [docs/test-plan.md](docs/test-plan.md).

## Dependencies

Strictly 5 external pure-Go root modules:

- `modernc.org/sqlite` (driver name `"sqlite"`)
- `github.com/BurntSushi/toml`
- `github.com/coder/websocket`
- `github.com/klauspost/compress`
- `github.com/oklog/ulid/v2`

## Quickstart (Wave 1 Development)

Run the toolchain via Nix:

```bash
nix shell nixpkgs#go nixpkgs#gcc nixpkgs#git nixpkgs#nodejs nixpkgs#golangci-lint -c bash -euo pipefail -c '
  test -z "$(gofmt -l .)"
  go vet ./...
  golangci-lint run --enable-only=errcheck ./...
  CGO_ENABLED=1 go test -race -count=1 -shuffle=on -timeout=180s ./...
  go test -fuzz="^FuzzGlobstarMatch$" -fuzztime=5s ./internal/glob
'
```

## License

`GPL-3.0-or-later`. See [LICENSE](LICENSE).
