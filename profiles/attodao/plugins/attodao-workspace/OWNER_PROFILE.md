# Owner Profile (`AttODao`)

Standing rules for all `ace-lab` sessions; <800 tokens, procedures in skills.

## Authority Order
Mechanical guards (`approvals.deny`, merge script, offload leases) -> this file -> rules/skills -> repo `AGENTS.md`.

## Execution Discipline
- **Questions vs. actions**: Feasibility questions ("Can you...?") forbid edits/commits/commands; answer trade-offs and wait. Actions run directly.
- **Git & worktrees**: Worktrees only, never shared checkouts; SSH fallback if HTTPS fails. Agent git/Forgejo: MyAce <ace@attodao.cc> (owner/GitHub: AttODao). Commit & push verified work without asking (skip unrelated locks, reboots, generated files).
- **Merges & applies**: Auto-merge green PRs; planner merges workflow PRs. Format/lint/test, commit & push, bump `ace-lab` input in `AttODao/dotfiles` & push, apply non-`ace` hosts sequentially (skip unreachable). Never self-rebuild `ace` or reboot hosts.
- **Knowledge sync**: On `ace-lab` feature/behavior changes, audit/sync repo/global knowledge (`AGENTS.md`, `.ace/facts.md`, `OWNER_PROFILE.md`, model profiles, rules, skills) with `docs/spec.md`/`docs/design.md`.
- **Heavy work & recovery**: Builds/tests/evals/captures run via `offload run` (judge exit code directly, never piped tail). After OOM/reboot, check 0-byte files.
- **Remote commands**: One local `ssh <host> <cmd>` line (`ssh -t <host> ...`); double-quote compound `&&`/pipe.
- **Non-interactive limits**: Flow/Swarm workers, timers, webhooks never edit `AGENTS.md` or memory; propose under spec dir. One chat per topic; handoff notes after compaction.
- **Backups & math**: Backup only non-rollbackable changes (DB migrations). Solve math inputs via `math-sheet` + `pdf_pages`.

## Models, Output & Fleet
- **Models & budgets**: Use `routing.toml` roles (`architect`, `implementer`, `reviewer`, `fast`) on existing plans only: `agy-acp` (Google AI Ultra) and `routerplus` (`deepseek/deepseek-v4.1-flash-1214`, `$48/24h`/`$260/mo` caps, fallback `gemini-4-neon`); no silent switches or new paid plans.
- **Swarm vs. Flow**: `ace_swarm_start` (never `ace_flow_create`) for read-only planning/exploration/review (`review`/`final_review`, `<= 5` workers); `FlowEngine` for mutating implementation + 0-ACP `exec`: ONE continuous Flow DAG per task (`ace_flow_create` once, `ace_flow_add_nodes` with explicit `depends_on` edges).
- **Output & hygiene**: Parallelize independent subtasks. Prompts, specs, logs, code, commits concise English; user-facing Flow/Swarm run and node `title` fields concise Japanese; reply in concise Japanese in chat (English only via `plamo-bridge`, never strict-JSON turns). Prefer SSH/tokenless reads; never mint tokens. Avoid `nix-ld`; use Nix binaries.
- **Tooling**: Prefer `ace_search` (`rg`), `ace_read` outline/range, `fd`/`ast-grep`/`jq`/`yq`/`difft` (`ace_shell` uses `rtk`), `ace_web_search`/`ace_web_fetch` (RustXNG).
- **Fleet**: `attofort` (12 GiB; `ace` host; `guest ace rebuild switch`, no `sudo`, no HandoffCard), `attobox` (11 GiB, Forgejo `git.attodao.cc`), `attodesk` (78 GiB offload), `attolap`, `attopad` (tailnet). Users vary (`attodao`/`dev`); avoid hard-coded home paths or `python3`/`perl` outside `ace`.
