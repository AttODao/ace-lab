package main

// defaultTemplates stores the generic Part I configuration templates written by `ace-lab init`.
// Kept strictly free of deployment-specific hostnames, paths, projects, or model pins.
var defaultTemplates = map[string]string{
	"config.toml": `listen_addr = "127.0.0.1:8790"
max_warm_workers = 3
idle_ttl_sec = 600
grace_seconds = 30
stale_terms = ["legacy-task-board", "deprecated-sync"]
grandfathered_skills = []

[approvals]
deny = ["~/.ssh/**", "/run/secrets/**", "**/*.age", "**/*keystore*"]
readonly_store_paths = ["/nix/store"]

[execution]
light_concurrency = 4
heavy_concurrency = 1
queue_wait_timeout_s = 60
sync_exec_timeout_s = 180
activity_timeout_s = 180
offload_command = "offload run"
offload_lease_ttl_s = 120
offload_wol_grace_s = 600

[quota]
mode = "budget_rate"
min_remaining_ratio = 0.0
warn_remaining_ratio = 0.30
daily_token_limit = 0
monthly_token_limit = 0
daily_cost_usd_limit = 0.0
monthly_cost_usd_limit = 0.0
circuit_breaker_429_s = 120
probe_timeout_s = 10
probe_cache_ttl_s = 30
wait_on_exhaustion = true
wait_poll_interval_s = 60
max_wait_s = 0

[quota.group_map]
"Gemini Models" = "agy:gemini"
"Claude and GPT models" = "agy:claude"

[quota.bucket_model_globs]
"agy:gemini" = ["*gemini*"]
"agy:claude" = ["*claude*", "*gpt*"]

[ship]
policy = "local_commit"
checkpoint_max_turns = 20
checkpoint_retention_days = 7

[notifications]
desktop_enabled = false
desktop_command = "notify-send"

[[projects]]
id = "core-api"
monogram = "API"
category_glyph = "app"
display_name = "core-api"
root_path = "./workspace/core-api"
capability_tags = ["go", "backend"]
accent_token = "blue"
pinned_rank = 1

[[projects]]
id = "web-app"
monogram = "WEB"
category_glyph = "app"
display_name = "web-app"
root_path = "./workspace/web-app"
capability_tags = ["web", "ui"]
accent_token = "aqua"
pinned_rank = 2
`,
	"engines.toml": `[engines.opencode-acp]
command = "opencode"
args = ["acp"]
unlimited_quota = false
request_permission = true
native_shell_deny_fatal = false
supports_mid_turn_steer = false
supports_session_load = false
supports_session_fork = false
supports_system_prompt_append = false
supports_pre_tool_use_hook = false
supports_native_tool_disable = false

[engines.agy-acp]
command = "agy"
args = ["acp"]
quota_bucket = "agy:gemini"
unlimited_quota = false
request_permission = true
native_shell_deny_fatal = true
supports_mid_turn_steer = true
supports_session_load = true
supports_session_fork = true
supports_system_prompt_append = true
supports_pre_tool_use_hook = true
supports_native_tool_disable = false

[engines.local-acp]
command = "opencode"
args = ["acp"]
unlimited_quota = true
request_permission = true
native_shell_deny_fatal = false
supports_mid_turn_steer = false
supports_session_load = false
supports_session_fork = false
supports_system_prompt_append = false
supports_pre_tool_use_hook = false
supports_native_tool_disable = true
`,
	"routing.toml": `disallow_models = []

[roles.architect]
engine = "agy-acp"
model = "gemini-2.5-pro"
default_effort = "high"
behavior_profile = "gemini"

[roles.implementer]
engine = "agy-acp"
model = "gemini-2.5-pro"
default_effort = "high"
behavior_profile = "gemini"

[roles.reviewer]
engine = "agy-acp"
model = "gemini-2.5-pro"
default_effort = "high"
behavior_profile = "gemini"
vision = true

[roles.fast]
engine = "agy-acp"
model = "gemini-2.5-flash"
default_effort = "low"
behavior_profile = "gemini"

[optional_profiles.deepseek]
engine = "opencode-acp"
model = "deepseek/deepseek-chat"
behavior_profile = "deepseek"

[optional_profiles.claude]
engine = "opencode-acp"
model = "anthropic/claude-sonnet-4"
behavior_profile = "claude"

[optional_profiles.gpt_codex]
engine = "opencode-acp"
model = "openai/codex-mini"
behavior_profile = "gpt-codex"

[optional_profiles.local_small]
engine = "local-acp"
model = "local/qwen3-coder-32b"
behavior_profile = "local-small"

[[models]]
model = "gemini-2.5-pro"
display_name = "Gemini 2.5 Pro"
engine = "agy-acp"
behavior_profile = "gemini"
efforts = ["low", "medium", "high"]
default_effort = "high"
vision = true

[[models]]
model = "gemini-2.5-flash"
display_name = "Gemini 2.5 Flash"
engine = "agy-acp"
behavior_profile = "gemini"
efforts = ["low", "medium", "high"]
default_effort = "low"
vision = true

[[models]]
model = "deepseek/deepseek-chat"
display_name = "DeepSeek Chat"
engine = "opencode-acp"
behavior_profile = "deepseek"
efforts = []

[[models]]
model = "anthropic/claude-sonnet-4"
display_name = "Claude Sonnet 4"
engine = "opencode-acp"
behavior_profile = "claude"
efforts = ["low", "medium", "high"]
default_effort = "high"

[[models]]
model = "openai/codex-mini"
display_name = "GPT Codex Mini"
engine = "opencode-acp"
behavior_profile = "gpt-codex"
efforts = ["low", "medium", "high"]
default_effort = "medium"

[[models]]
model = "local/qwen3-coder-32b"
display_name = "Qwen3 Coder 32B (Local)"
engine = "local-acp"
behavior_profile = "local-small"
efforts = []
`,
	"models/gemini.toml": `profile_id = "gemini"
inherits = ""
match_patterns = ["*gemini*"]

[prompt_overlay]
static_prefix_addendum = """
Verify referenced file paths outside code fences before reporting completion.
For pure Q&A or discussion, reply directly in chat. For non-trivial codebase investigation, planning, or pre-plan verification (when not inside a flow/swarm worker), run a read-only swarm via ace_swarm_start (preset="plan" or preset="explore", lens-only by default) BEFORE starting kind="agent" implementation nodes via ace_flow_create, and again before new-request follow-up ace_flow_add_nodes waves after follow-up user replies requesting fixes, changes, or additions.
For implementation, multi-file edits, builds, or test verification in act mode (when not inside a flow worker), keep one continuous Flow DAG per task via ace_flow_create and ace_flow_add_nodes with explicit depends_on edges (agent implementation nodes + 0-ACP exec verification nodes) and monitor via ace_flow_wait; before committing or shipping non-trivial diffs, run a cross-model review swarm via ace_swarm_start (preset="review" or preset="final_review", sized to diff scope, omitting engine/model/effort).
Write user-facing Flow/Swarm run and node title fields in the user's configured language.
"""
dynamic_tail_reanchor = """
<reanchor>Projects: {project_monograms} ({worktree_path}) | Targets: {target_paths} | Gates: {gate_names} | Strikes left: {remaining_strikes}</reanchor>
"""

[edit_strategy]
mode = "fuzzy_4stage"
max_single_edit_lines = 200
block_shell_file_mutation = true

[tool_preset]
preset = "standard"
tool_output_max_lines = 250
native_shell_deny_fatal = false

[context_policy]
prune_after_turns = 8
handoff_threshold_pct = 75
context_window_tokens = 200000
max_active_skills = 3
subtask_prefix_sharing = true

[engine_passthrough]
reasoning_trace_mode = "preserve_all"
cache_hint_mode = "implicit_prefix"
force_tool_choice_auto = false
disable_native_tools = false

[workflow_policy]
require_plan_above_files = 3
max_same_error_before_replan = 3
review_strictness = "strict"
middleware = []
`,
	"models/deepseek.toml": `profile_id = "deepseek"
inherits = ""
match_patterns = ["*deepseek*"]

[prompt_overlay]
static_prefix_addendum = """
Keep changes minimal and verifiable. Never repeat identical failing commands without changing your hypothesis.
For pure Q&A or discussion, reply directly in chat. For non-trivial codebase investigation, planning, or pre-plan verification (when not inside a flow/swarm worker), run a read-only swarm via ace_swarm_start (preset="plan" or preset="explore", lens-only by default) BEFORE starting kind="agent" implementation nodes via ace_flow_create, and again before new-request follow-up ace_flow_add_nodes waves after follow-up user replies requesting fixes, changes, or additions.
For implementation, multi-file edits, builds, or test verification in act mode (when not inside a flow worker), keep one continuous Flow DAG per task via ace_flow_create and ace_flow_add_nodes with explicit depends_on edges (agent implementation nodes + 0-ACP exec verification nodes) and monitor via ace_flow_wait; before committing or shipping non-trivial diffs, run a cross-model review swarm via ace_swarm_start (preset="review" or preset="final_review", sized to diff scope, omitting engine/model/effort).
Write user-facing Flow/Swarm run and node title fields in the user's configured language.
"""
dynamic_tail_reanchor = """
<reanchor>Projects: {project_monograms} ({worktree_path}) | Targets: {target_paths} | Gates: {gate_names} | Strikes left: {remaining_strikes}</reanchor>
"""

[edit_strategy]
mode = "hashline"
max_single_edit_lines = 120
block_shell_file_mutation = true

[tool_preset]
preset = "standard"
tool_output_max_lines = 200
native_shell_deny_fatal = false

[context_policy]
prune_after_turns = 6
handoff_threshold_pct = 70
context_window_tokens = 128000
max_active_skills = 3
subtask_prefix_sharing = true

[engine_passthrough]
reasoning_trace_mode = "purge_on_user_turn"
cache_hint_mode = "implicit_prefix"
force_tool_choice_auto = true
disable_native_tools = false

[workflow_policy]
require_plan_above_files = 3
max_same_error_before_replan = 2
review_strictness = "standard"
middleware = []
`,
	"models/claude.toml": `profile_id = "claude"
inherits = ""
match_patterns = ["*claude*"]

[prompt_overlay]
static_prefix_addendum = """
Stay strictly scoped to requested files and functions; avoid unrelated refactors or extra abstractions.
For pure Q&A or discussion, reply directly in chat. For non-trivial codebase investigation, planning, or pre-plan verification (when not inside a flow/swarm worker), run a read-only swarm via ace_swarm_start (preset="plan" or preset="explore", lens-only by default) BEFORE starting kind="agent" implementation nodes via ace_flow_create, and again before new-request follow-up ace_flow_add_nodes waves after follow-up user replies requesting fixes, changes, or additions.
For implementation, multi-file edits, builds, or test verification in act mode (when not inside a flow worker), keep one continuous Flow DAG per task via ace_flow_create and ace_flow_add_nodes with explicit depends_on edges (agent implementation nodes + 0-ACP exec verification nodes) and monitor via ace_flow_wait; before committing or shipping non-trivial diffs, run a cross-model review swarm via ace_swarm_start (preset="review" or preset="final_review", sized to diff scope, omitting engine/model/effort).
Write user-facing Flow/Swarm run and node title fields in the user's configured language.
"""
dynamic_tail_reanchor = """
<reanchor>Projects: {project_monograms} ({worktree_path}) | Targets: {target_paths} | Gates: {gate_names} | Strikes left: {remaining_strikes}</reanchor>
"""

[edit_strategy]
mode = "fuzzy_4stage"
max_single_edit_lines = 200
block_shell_file_mutation = true

[tool_preset]
preset = "standard"
tool_output_max_lines = 200
native_shell_deny_fatal = false

[context_policy]
prune_after_turns = 6
handoff_threshold_pct = 70
context_window_tokens = 200000
max_active_skills = 3
subtask_prefix_sharing = true

[engine_passthrough]
reasoning_trace_mode = "preserve_all"
cache_hint_mode = "explicit_breakpoints"
force_tool_choice_auto = false
disable_native_tools = false

[workflow_policy]
require_plan_above_files = 3
max_same_error_before_replan = 2
review_strictness = "strict"
middleware = []
`,
	"models/gpt-codex.toml": `profile_id = "gpt-codex"
inherits = ""
match_patterns = ["*codex*", "*gpt*"]

[prompt_overlay]
static_prefix_addendum = """
Complete repository exploration before editing. Do not mutate source files via shell commands.
For pure Q&A or discussion, reply directly in chat. For non-trivial codebase investigation, planning, or pre-plan verification (when not inside a flow/swarm worker), run a read-only swarm via ace_swarm_start (preset="plan" or preset="explore", lens-only by default) BEFORE starting kind="agent" implementation nodes via ace_flow_create, and again before new-request follow-up ace_flow_add_nodes waves after follow-up user replies requesting fixes, changes, or additions.
For implementation, multi-file edits, builds, or test verification in act mode (when not inside a flow worker), keep one continuous Flow DAG per task via ace_flow_create and ace_flow_add_nodes with explicit depends_on edges (agent implementation nodes + 0-ACP exec verification nodes) and monitor via ace_flow_wait; before committing or shipping non-trivial diffs, run a cross-model review swarm via ace_swarm_start (preset="review" or preset="final_review", sized to diff scope, omitting engine/model/effort).
Write user-facing Flow/Swarm run and node title fields in the user's configured language.
"""
dynamic_tail_reanchor = """
<reanchor>Projects: {project_monograms} ({worktree_path}) | Targets: {target_paths} | Gates: {gate_names} | Strikes left: {remaining_strikes}</reanchor>
"""

[edit_strategy]
mode = "v4a_apply_patch"
max_single_edit_lines = 200
block_shell_file_mutation = true

[tool_preset]
preset = "standard"
tool_output_max_lines = 200
native_shell_deny_fatal = false

[context_policy]
prune_after_turns = 6
handoff_threshold_pct = 70
context_window_tokens = 200000
max_active_skills = 3
subtask_prefix_sharing = true

[engine_passthrough]
reasoning_trace_mode = "none"
cache_hint_mode = "implicit_prefix"
force_tool_choice_auto = false
disable_native_tools = false

[workflow_policy]
require_plan_above_files = 3
max_same_error_before_replan = 2
review_strictness = "standard"
middleware = []
`,
	"models/local-small.toml": `profile_id = "local-small"
inherits = ""
match_patterns = ["*local*", "*qwen*", "*llama*"]

[prompt_overlay]
static_prefix_addendum = """
Output a concise <plan> of at most 5 lines before editing any file.
"""
dynamic_tail_reanchor = """
<reanchor>Projects: {project_monograms} ({worktree_path}) | Targets: {target_paths} | Gates: {gate_names} | Strikes left: {remaining_strikes}</reanchor>
"""

[edit_strategy]
mode = "hashline"
max_single_edit_lines = 50
block_shell_file_mutation = true

[tool_preset]
preset = "minimal"
tool_output_max_lines = 40
native_shell_deny_fatal = false

[context_policy]
prune_after_turns = 3
handoff_threshold_pct = 60
context_window_tokens = 32768
max_active_skills = 1
subtask_prefix_sharing = false

[engine_passthrough]
reasoning_trace_mode = "none"
cache_hint_mode = "implicit_prefix"
force_tool_choice_auto = false
disable_native_tools = true

[workflow_policy]
require_plan_above_files = 1
max_same_error_before_replan = 2
review_strictness = "mandatory"
middleware = []
`,
}
