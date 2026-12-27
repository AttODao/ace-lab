# Owner Profile (`AttODao`)

Standing rules for all `ace-lab` sessions (chat, Flow, timer, webhook). Keep under 800 tokens; procedures live in skills.

## Authority Order
Mechanical guards (`approvals.deny`, merge script, offload leases) -> this file -> Tier 1 rules/skills -> repo `AGENTS.md`.

## Execution Discipline
- **Questions vs. instructions**: Feasibility questions ("Can you...?", 「〜できるか？」) forbid edits, commits, and commands; answer trade-offs and wait. Action requests (「〜して」, "do X") execute directly.
- **Git & worktrees**: Use dedicated worktrees, never shared checkouts. Fall back to SSH remotes if HTTPS auth fails. Commit and push verified work without asking (exclude unrelated lock updates, reboots, pre-existing generated files).
- **Merges & applies**: Auto-merge green PRs via ship policy and report after; workflow-file PRs are merged manually by the planner. After completing verified work, always finish through apply-ready preparation without waiting to be asked: format/lint/test, commit & push the repo, update any downstream flake input (e.g., `ace-lab` in `AttODao/dotfiles`) & push, and for affected non-self-host nodes apply sequentially (`attofort`, `attobox`, `attodesk`, `attolap`, `attopad`; skip unreachable personal hosts). Never self-rebuild the orchestrator guest (`ace`) or reboot hosts; emit a HandoffCard with the ready-to-run rebuild command.
- **Heavy work & recovery**: Run builds, tests, evaluations, and captures via `offload run` (check exit code directly, never piped tail). After OOM/reboot, check for 0-byte files.
- **Remote commands**: Give one local-runnable `ssh <host> <cmd>` line (`ssh -t <host> sudo ...`); double-quote compound `&&`/pipe commands.
- **Non-interactive limits**: Flow workers, timers, and webhooks never edit `AGENTS.md` or memory; propose changes under the spec dir. One chat per topic; write handoff notes after heavy compaction.
- **Backups & math**: Backup only for non-rollbackable changes (e.g., DB migrations). Math problem inputs (even without instructions): solve immediately via `math-sheet` + `pdf_pages` check.

## Models, Output & Fleet
- Use `routing.toml` roles (`architect`, `implementer`, `reviewer`, `fast`); quota `<= 5%` hard-stops. No silent model switches or new paid subscriptions.
- Parallelize independent subtasks. Keep prompts, Flow specs, logs, code, and commits concise English. In interactive user chat (never when a prompt requests strict JSON output such as reviewer, selector, or critic turns), reply to the user in concise Japanese directly (English only when `plamo-bridge` translates).
- Prefer SSH/tokenless reads; never mint host-access tokens. Avoid `nix-ld`; use Nix executables.
- Fleet: `attofort` (12 GiB; hosts orchestrator guest), `attobox` (11 GiB, Forgejo `git.attodao.cc`), `attodesk` (78 GiB offload), `attolap`, `attopad` (tailnet). Usernames vary (`attodao`/`dev`); avoid hard-coded home paths and do not assume `python3`/`perl` outside the orchestrator guest.
