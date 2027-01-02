# Tier-1 Contract — Timeout Catalog, Offload Routing & Flow `exec` Skip Policy

Status: normative single source of truth (SSOT). Machine-verified against
`internal/acp/`, `internal/mcp/`, `internal/gate/`, `internal/flow/`, `internal/server/`,
`internal/config/`, and `cmd/ace-lab/`.

Every timer in `ace-lab` belongs to exactly one of the three classes below. A new timeout must be
classified before it is introduced, and a class-(a) bound must never be relaxed, derived from user
input, or normalized to `0`. Unbounded-by-default is only safe because every execution path stays
bounded by caller cancellation, PGID reap, and the per-turn / per-run budgets (`max_tool_steps`,
`max_cost_usd`, engine liveness).

## Part A — Timeout Classification Contract

### A.1 Required Liveness, Protocol & Safety Bounds (MUST remain bounded)

These bounds protect process hygiene, protocol interop, and liveness. They are never `0`, never
"disabled", and never configurable to unbounded.

| Group | Bound | Value | Role |
| --- | --- | --- | --- |
| Stop SLA & PGID reap | `acp.DefaultCancelGrace` | `200ms` | Deadline for the best-effort `session/cancel` notification before signalling. |
| Stop SLA & PGID reap | `acp.DefaultSIGTERMGrace` | `1.8s` | `SIGTERM` grace on the worker PGID before `SIGKILL` escalation. |
| Stop SLA & PGID reap | `acp.DefaultStopSLA` | `2.5s` | Whole `StopSession` budget (cancel + signal + reap); the server's `stopSessionSLATimeout` aliases this constant so the two budgets cannot drift. |
| Stop SLA & PGID reap | `gate.DefaultExecCancelGrace` | `500ms` | `SIGTERM` grace for `exec` jobs (local and offload) before PGID `SIGKILL`. |
| 3-phase shutdown | `grace_seconds` | `30s` default (`<= 0` normalizes to `30s`) | Phase 1 drain: reject new HTTP work, broadcast the WS reconnect hint, shut the HTTP listener down. |
| 3-phase shutdown | database teardown | `15s` | Phase 3 bounded context that closes the store after IPC/compat listeners stop. |
| Offload lease protocol | `execution.offload_lease_ttl_s` | `120s` | Broker lease TTL requested in `POST /v1/leases`. |
| Offload lease protocol | lease heartbeat interval | `ttl_sec / 3` (`40s` at the `120s` default) | Background `POST /v1/leases/{id}/heartbeat` keepalive. |
| Offload lease protocol | `execution.offload_wol_grace_s` | `600s` | Wake-on-LAN polling grace while the remote host is offline. |
| Offload lease protocol | broker HTTP client | `15s` | Per-request budget for broker lease/status calls. |
| Offload lease protocol | lease `DELETE` | `5s` | Fresh cleanup context releasing the lease on exit, error, stop, or shutdown. |
| Offload lease protocol | dirty-worktree probe | `10s` | Bounded read-only `git status --porcelain` probe before any broker call. |
| Transport & fast probes | HTTP `ReadHeaderTimeout` | `10s` | Primary, IPC, and compat listeners. |
| Transport & fast probes | `DialTimeout` | `30s` | Outbound `openai_http` dial (keepalive `30s`). |
| Transport & fast probes | `TLSHandshakeTimeout` | `15s` | Outbound `openai_http` TLS handshake. |
| Transport & fast probes | `server.DefaultStreamWriteTimeout` | `5s` | WebSocket frame write deadline. |
| Transport & fast probes | `quota.probe_timeout_s` | `10s` | Quota probe command budget. |
| Transport & fast probes | `credentialProbeTimeout` | `10s` | Managed-credential connectivity probe. |
| Transport & fast probes | `notify` webhook delivery | `10s` | Outbound notification sink request. |
| Transport & fast probes | `steer` IPC | `1-2s` | Steer enqueue / steer-drain IPC round trips. |
| Transport & fast probes | `post_apply_probes.timeout_sec` | `30s` | Single post-apply probe before timeout rollback. |
| Transport & fast probes | `engines.<id>.pre_turn_timeout_s` | `30s` | Pre-turn command budget. |
| Transport & fast probes | `engines.<id>.health_timeout_s` | `10s` | Engine health command budget. |
| Transport & fast probes | `middleware.timeout_s` | `15s` | Per-middleware command budget (fail-open when configured). |
| Transport & fast probes | `reviewSwarmJoinTimeout` | `30s` (fail-open) | Stage 2 join wait for the concurrent read-only review swarm; a missed join never blocks the gate. |
| Transport & fast probes | `autoTitleTimeout` | `60s` | Background session auto-title turn. |
| Transport & fast probes | `openai_http` `ResponseHeaderTimeout` | `clamp(activity_timeout_s, 180s, 300s)`, default `180s` | Bounds the wait for response headers so a silent proxy/provider hang fails fast and is retried instead of burning the turn. |

Invariants:

1. `DefaultCancelGrace <= DefaultSIGTERMGrace < DefaultStopSLA` with `>= 200ms` slack, so
   `SIGKILL` escalation always lands inside the stop SLA.
2. Broker HTTP, lease `DELETE`, and the dirty-worktree probe must stay bounded even while
   `execution.activity_timeout_s = 0` (see A.2): lease hygiene never depends on an opt-in cap.
3. Fast probes stay sub-minute; raising any A.1 value is a contract change and requires an update
   to this table, `docs/design.md`, and `docs/spec.md`.

### A.2 Opt-in Wall-Clock Caps (default `0` = disabled)

These caps are operator ergonomics, not liveness guarantees. With the value at `0` the path is
still bounded by caller cancellation, PGID reap (`A.1`), the per-turn tool-step budget
(`max_tool_steps`), the per-run cost budget (`max_cost_usd`), and engine liveness.

| Cap | Default | Behavior at `0` | Behavior when `> 0` |
| --- | --- | --- | --- |
| `mcp.DefaultShellTimeout` | `0` | `ace_shell` runs under the caller context only. | Hard wall-clock cap on one `ace_shell` call. |
| `execution.activity_timeout_s` | `0` | No silent-job watchdog; the caller's cancellation and PGID reap govern the job. | A silent `exec` job is killed and classified `ExecStatusInfraError`; fully decoupled from the ACP worker activity timeout (`engines.<id>.activity_timeout_s`), so an `exec` cap can never re-bound an ACP turn. |
| `execution.compaction_timeout_s` | `0` | Stage 2 auto-compaction runs on the isolated 1-slot `SubprocessLaneCompaction` lane (scheduled asynchronously post-idle when `prompt_queue` is empty, or pre-dequeue when non-empty) with no artificial wall-clock cap (bounded by Stop/Delete/Rewind/next-turn/shutdown cancellation and engine `activity_timeout_s`). | Opt-in wall-clock cap on Stage 2 LLM summarization inside `autoCompactTurn` / background auto-compaction on `SubprocessLaneCompaction` (wired to `server.Options.CompactionTimeout`); DB commit and detached `ResetSessionForReplay` stay unaffected. |
| `execution.sync_exec_timeout_s` | `180s` | `0` disables the running-job auto-detach timer. | Interactive sessions auto-detach to `detached_running` (`waiting_exec`) after the slice and resume on completion. |
| `execution.queue_wait_timeout_s` | `60s` | `0` disables the queue auto-detach timer. | Interactive sessions auto-detach to `detached_queued` after the slice and resume on completion. |
| `swarm.default_timeout_s`, `swarm.anchor_timeout_s`, `swarm.phase2_timeout_s`, `preset.timeout_s` | `0` | Swarm members stop on completion, cancellation, engine liveness, and the tool-step/cost budgets. | Soft per-member / anchor / phase-2 wall-clock deadline with wrap-up. |
| `ship.command_timeout_s` | `0` | Ship commands run under the ship context only. | Wall-clock cap per ship command. |
| `scheduled_jobs[].timeout_s` | `0` | Scheduled jobs run until completion or engine liveness. | Wall-clock cap per scheduled job run. |
| `ctl reflect --timeout` | `0` | Reflection request relies on the server-side context. | Client-side deadline for the reflection request. |

### A.3 Bounded Wait Slices

`ace_flow_wait` and `ace_swarm_wait` are long-poll slices, not timeouts: they never fail a run and
never mutate run state.

- Default slice `120s`, maximum `300s`; callers behind an ACP client that enforces a `180s` MCP
  tool-call timeout should pass `<= 150s`.
- On slice expiry the tool returns the current snapshot as a normal (non-error) result with
  `wait_elapsed: true`, `still_running: true`, and a `hint` telling the caller to re-wait, so a
  slice expiry is never mistaken for run failure.

## Part B — Default Offload Routing Policy

1. **Router rule (`gate.ExecutionRouter`)**: `backend = ""` and `backend = "default"` route to the
   offload backend when `execution.offload_broker_url != ""` **and** either `lock_class == "heavy"`
   or the command matches `execution.auto_offload_patterns`; every other command runs locally.
   Explicit `backend = "local"` / `"offload"` (and custom registered backends) always win.
2. **Standalone cleanliness**: with `execution.offload_broker_url == ""` no offload backend is
   registered and the same requests fall back cleanly to `LocalExecutor` — a standalone deployment
   never surfaces an `offload backend not configured` error for a default-routed command.
3. **Transparent `ace_shell` delegation**: when offload is configured, `ace_shell` transparently
   delegates a heavy command matching `auto_offload_patterns` to the router instead of forcing it
   through the local shell path, so shell and `ace_exec` observe the same policy.
4. **Non-waking fallback**: `ExecRequest.NoWake` requests fall back to `LocalExecutor` on
   `ExecStatusInfraError` with `HOST_OFFLINE_NO_WAKE` instead of waiting out the WoL grace.
5. **No double-wrapping**: `HttpOffloadBroker` never wraps a command that is already prefixed with
   `execution.offload_command`, so a pre-wrapped offload invocation is spawned once, not nested.
6. **Result attribution**: `ace_exec` reports `executed_backend` (the backend that actually ran the
   command) and `routing_reason` (why the route was chosen) so a caller can distinguish a default
   offload route, a default local route, and an explicit backend request.

## Part C — Flow `exec` Skip Policy

1. **Timeout classification**: an execution timeout (opt-in `execution.activity_timeout_s`,
   broker/transport failure, host offline, paused/draining, dirty-worktree rejection) classifies as
   `ExecStatusInfraError` — a Flow `exec` node ends in `infra_error` with `0` strikes added on
   `consecutive_gate_failures`, never a code strike and never an auto-repair agent turn.
2. **Transient `infra_error` auto-retry**: `infra_error` node outcomes retry automatically while the
   retry budget lasts, except for the deliberate non-transient classes `PAUSED_BY_HUMAN`,
   `DRAINING_*`, `HOST_OFFLINE_NO_WAKE`, an unconfigured execution backend, and a rejected dirty
   worktree — those page immediately instead of burning retries.
3. **Auto-cascade skip**: when an upstream node ends `failed`, exclusively-owned `select`-branch
   nodes are auto-skipped with a CAS update (`WHERE status = 'queued'`) and the provenance tag
   `[auto_cascade]`. Auto-cascade never triggers on upstream `infra_error` (an `infra_error`
   upstream only satisfies `select` edges, so a surviving branch stays launchable and queued
   non-select dependents are never skipped), and it never touches a node that is no longer
   `queued`. On an upstream retry success, `restoreAutoCascadeSkippedDownstream` auto-restores to
   `queued` only those downstream auto-cascade-skipped nodes — matching `[auto_cascade]%` or the
   legacy untagged summary `upstream probe failed` — that are not reachable from any other
   unresolved `failed`/`infra_error` upstream (blocked-branch propagation stops at `select`
   nodes, which absorb failed branches) and whose auto-cascade-skipped parents have already been
   restored. The requeue carries a strict SQL `WHERE` guard on the persisted row, so a manual
   `[mcp_skip]`/`[ui_skip]` skip is never overwritten and restoration never propagates through
   such a row.
4. **MCP skip**: `ace_flow_node_action(action="skip")` requires a non-empty `reason`, tags the skip
   `[mcp_skip]`, and refuses to skip a `running` `exec` node (the caller must cancel or wait, so a
   long build is never silently abandoned mid-PGID). Skipping `running` `agent` nodes stays allowed
   and stops the node worker first.
5. **Operator skip**: skips issued from the Web UI remain allowed without a reason and are tagged
   `[ui_skip]`, so no legitimate operator action depends on the MCP guard.
