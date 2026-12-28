# Repository Facts

## Verified Facts (Auto-Appended)

- [cue: internal/edit/**] [kind: invariant] [conf: high] In ace-lab ACP sessions with acp_native/fuzzy_4stage + block_shell_file_mutation=true, ace_edit can only edit existing files (no file create/delete); place new code into existing files and run go test -race via nix shell nixpkgs#go nixpkgs#gcc nixpkgs#git.
- [cue: internal/mcp/tools_fs_exec.go] [kind: invariant] [conf: high] Keep each Flow DAG agent node scoped to at most 3 distinct edited files (strictly below require_plan_above_files=4) so single-turn flow workers never hit the 4-file plan gate.
- [cue: internal/knowledge/**] [ev: 2fede9c4fa047e905c7457419cbaa6c2ee85016f] [kind: review_lesson] [conf: high] Forward configDir and LinterOptions into validateStagedKnowledgeMutation via WriteSkillWithOptions/DeleteSkillWithOptions so stale_terms and grandfathered_skills are never bypassed or broken on real workspaces.
- [cue: internal/web/static/**] [ev: 2fede9c4fa047e905c7457419cbaa6c2ee85016f] [kind: review_lesson] [conf: high] Keep app.js VALID_KNOWLEDGE_SUBTABS and parseBootViewFromHash regex in lockstep whenever adding new Knowledge subtabs in view_flow_ops.js, and route settings patches through AceLab.dispatchSettingsPatch.
- [ev: 01MAY8BCBQDCWZ268CPGQFYE9Y] [kind: invariant] [conf: high] [ev: tool_failure:run_command:608702efb53d5b0f] [kind: invariant] [conf: high] Do not use native run_command, edit_file, write_file, or ace_shell redirection/heredocs; run commands via MCP ace_exec/ace_shell and create or edit files via ace_edit.
- [ev: 01MAY8BDBNHNEGV6DSEP3TMKW8] [kind: invariant] [conf: high] When shell file mutation is blocked (such as in Flow agent or repair nodes with block_shell_file_mutation), do not write/redirect files or run worktree-mutating git commands (e.g. git checkout, git cherry-pick, git reset) via ace_shell or ace_exec; inspect commits with read-only git show/diff and apply all file changes via ace_edit.
