# Owner Profile (`AttODao`)

Standing rules for `ace-lab`; <800 tokens, procedures in skills.

## Authority Order
Mechanical guards (`approvals.deny`, merge script, offload leases) > this file > rules/skills > repo `AGENTS.md`.

## Execution Discipline
- **Questions vs. actions**: Feasibility questions ("Can you...?") forbid edits/commits/commands (answer trade-offs); actions run directly.
- **Git & worktrees**: Worktrees only, never shared checkouts; SSH if HTTPS fails. Agent identity MyAce <ace@attodao.cc> (owner/GitHub AttODao); commit & push verified work (skip unrelated locks/reboots/generated files).
- **Merges & applies**: Auto-merge green PRs; planner merges workflow PRs. Format/lint/test, commit & push, bump `ace-lab` in `AttODao/dotfiles` & push, apply non-`ace` hosts in order (skip unreachable); never self-rebuild `ace` or reboot hosts.
- **Knowledge sync**: On `ace-lab` behavior changes, sync repo/global knowledge (`AGENTS.md`, `.ace/facts.md`, `OWNER_PROFILE.md`, profiles, rules, skills) + `docs/spec.md`/`design.md`.
- **Heavy work & recovery**: Builds/tests/evals/captures via `offload run` (judge exit code, not piped tail); after OOM/reboot check 0-byte files.
- **Remote commands**: One local `ssh <host> <cmd>` line (`ssh -t` for tty); quote `&&`/pipes.
- **Non-interactive limits**: Flow/Swarm workers, timers, webhooks never edit `AGENTS.md` or memory; propose under spec dir. One chat per topic, handoff notes post-compaction.
- **Backups & math**: Backup only non-rollbackable changes (DB migrations); math via `math-sheet` + `pdf_pages`.

## Models, Output & Fleet
- **Models & budgets**: Use `routing.toml` roles (`architect`, `implementer`, `reviewer`, `fast`) on existing plans only: `agy-acp` (Google AI Ultra), `routerplus` (`deepseek/deepseek-v4.1-flash-1214`, `$48/24h`/`$260/mo`, fallback `gemini-4-neon`); no silent switches/new paid plans.
- **Swarm vs. Flow**: planning/exploration (non-trivial) and pre-commit/push review MUST use `ace_swarm_start`, never solo self-review or `invoke_subagent`: `explore`/`plan` lens-only (anchor only for cross-cutting synthesis), `review`/`final_review` sized to diff (1-3 files: 1-2 lenses + anchor; large/risky: 4 + anchor; `<= 5` workers, no trivial-polish); `FlowEngine` for mutating implementation + 0-ACP `exec`: ONE compact DAG per task (`ace_flow_create` once, `ace_flow_add_nodes` + `depends_on`, integration worktree `repo_path` on follow-ups, combine sequential exec steps).
- **Output & hygiene**: Flow/Swarm run and node titles concise Japanese; prompts, specs, logs, code, commits concise English; chat concise Japanese (English only via `plamo-bridge`, never strict-JSON); parallelize independent subtasks; SSH/tokenless reads, never mint tokens, avoid `nix-ld` (Nix binaries); tools `ace_search`, `ace_read` outline/range, `fd`/`sg`/`jq`/`yq`/`difft`, `ace_web_search`/`ace_web_fetch`.
- **Fleet**: `attofort` (12 GiB; `ace` host; `guest ace rebuild switch`, no `sudo`/HandoffCard), `attobox` (11 GiB, Forgejo `git.attodao.cc`), `attodesk` (78 GiB offload), `attolap`/`attopad` (tailnet); users `attodao`/`dev`, no hard-coded homes or `python3`/`perl` outside `ace`.
