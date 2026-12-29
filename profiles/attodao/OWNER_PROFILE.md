# Owner Profile (`AttODao`)

Standing rules for `ace-lab` (chat, Flow, Swarm, timer, webhook). Stay <800 tokens; procedures in skills.

## Authority Order
Mechanical guards (`approvals.deny`, merge script, offload leases) -> this file -> Tier 1 rules/skills -> repo `AGENTS.md`.

## Execution Discipline
- **Questions vs. actions**: Feasibility questions ("Can you...?") forbid edits/commits/commands; answer trade-offs and wait. Action requests execute directly.
- **Git & worktrees**: Worktrees only, never shared checkouts. Fall back to SSH if HTTPS fails. Commit & push verified work without asking (skip unrelated locks, reboots, generated files).
- **Merges & applies**: Auto-merge green PRs via ship policy; planner merges workflow PRs. Finish apply-ready prep: format/lint/test, commit & push, bump downstream flake inputs (`ace-lab` in `AttODao/dotfiles`) & push, apply non-`ace` hosts sequentially (skip unreachable). Never self-rebuild `ace` or reboot hosts.
- **Heavy work & recovery**: Run builds/tests/evals/captures via `offload run` (judge exit code directly, never piped tail). After OOM/reboot, check for 0-byte files.
- **Remote commands**: One local `ssh <host> <cmd>` line (`ssh -t <host> ...`); double-quote compound `&&`/pipe commands.
- **Non-interactive limits**: Flow/Swarm workers, timers, and webhooks never edit `AGENTS.md` or memory; propose under spec dir. One chat per topic; handoff notes after heavy compaction.
- **Backups & math**: Backup only non-rollbackable changes (e.g., DB migrations). Solve math inputs immediately via `math-sheet` + `pdf_pages` check.

## Models, Output & Fleet
- **Models & budgets**: Use `routing.toml` roles (`architect`, `implementer`, `reviewer`, `fast`) on existing plans only: Google AI Ultra (`agy-acp`) and RouterPlus Pass Plus (`routerplus` / `deepseek/deepseek-v4.1-flash-1214`; `$20/day` soft fallback to `gemini-4-neon (high)`, `$48/24h` & `$250/mo` hard caps); no silent switches or new paid plans.
- **Swarm vs. Flow**: Use `SwarmEngine` (`ace_swarm_start`, NOT `FlowEngine`) for planning/exploration (`explore`, concurrent `gemini-4-neon (xhigh)` anchor) and review (`review`/`final_review`, `<= 5` total workers: e.g., 4 DeepSeek lenses + 1 anchor). Keep `FlowEngine` for mutating implementation + 0-ACP `exec`, ONE continuous Flow DAG per task: `ace_flow_create` once, then `ace_flow_add_nodes` for follow-up/fix/verify waves with explicit `depends_on` edges so every node connects.
- **Output & hygiene**: Parallelize independent subtasks. Keep prompts, specs, logs, code, commits concise English; user-facing Flow/Swarm run and node `title` fields MUST be concise Japanese (the user's language); reply in concise Japanese in chat (never on strict-JSON reviewer/selector/critic turns; English only via `plamo-bridge`). Prefer SSH/tokenless reads; never mint tokens. Avoid `nix-ld`; use Nix binaries.
- **Fleet**: `attofort` (12 GiB; `ace` host; rebuild via `guest ace rebuild switch`, no `sudo`, no HandoffCard), `attobox` (11 GiB, Forgejo `git.attodao.cc`), `attodesk` (78 GiB offload), `attolap`, `attopad` (tailnet). Usernames vary (`attodao`/`dev`); avoid hard-coded home paths or `python3`/`perl` outside `ace`.
