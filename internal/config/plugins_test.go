package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeFileStrict(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeMinimalCoreConfig(t *testing.T, dir string, extraDaemonTOML string) {
	t.Helper()
	cfg := `listen_addr = "127.0.0.1:8790"
max_warm_workers = 2
idle_ttl_sec = 60
grace_seconds = 10
` + extraDaemonTOML + `
[execution]
light_concurrency = 2
heavy_concurrency = 1

[quota]
mode = "unlimited"

[ship]
policy = "local_commit"

[[scheduled_jobs]]
id = "core-maint"
kind = "script"
schedule = "0 3 * * *"
trigger = "timer"
command = ["true"]
enabled = true
`
	eng := `[engines.core-acp]
command = "true"
args = ["acp"]
unlimited_quota = true
`
	routing := `disallow_models = ["disallowed-model-*"]

[roles.architect]
engine = "core-acp"
model = "base-model"
behavior_profile = "base-prof"

[roles.implementer]
engine = "core-acp"
model = "base-model"
behavior_profile = "base-prof"

[roles.reviewer]
engine = "core-acp"
model = "base-model"
behavior_profile = "base-prof"

[roles.fast]
engine = "core-acp"
model = "base-model"
behavior_profile = "base-prof"
`
	model := `profile_id = "base-prof"
inherits = ""
match_patterns = ["*base*"]

[edit_strategy]
mode = "fuzzy_4stage"
max_single_edit_lines = 100
block_shell_file_mutation = true

[tool_preset]
preset = "standard"
tool_output_max_lines = 100

[context_policy]
prune_after_turns = 5
handoff_threshold_pct = 70
max_active_skills = 2

[engine_passthrough]
reasoning_trace_mode = "none"
cache_hint_mode = "implicit_prefix"

[workflow_policy]
require_plan_above_files = 3
max_same_error_before_replan = 2
review_strictness = "standard"
middleware = []
`
	writeFileStrict(t, filepath.Join(dir, "config.toml"), cfg)
	writeFileStrict(t, filepath.Join(dir, "engines.toml"), eng)
	writeFileStrict(t, filepath.Join(dir, "routing.toml"), routing)
	writeFileStrict(t, filepath.Join(dir, "models", "base-prof.toml"), model)
}

func TestPluginDiscoveryExpansionAndDisabledIsolation(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", filepath.Join(tmp, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg-cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "xdg-data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "xdg-run"))

	cfgDir := filepath.Join(tmp, "cfg")
	writeMinimalCoreConfig(t, cfgDir, `plugins_dirs = ["rel-plugins"]`+"\n")

	// Container dir with lexicographical order: b-plugin, a-plugin, .hidden-ignored, disabled-plugin.
	relContainer := filepath.Join(cfgDir, "rel-plugins")
	writeFileStrict(t, filepath.Join(relContainer, ".hidden", "plugin.toml"), `id = "should-not-load"`)

	writeFileStrict(t, filepath.Join(relContainer, "b-plugin", "plugin.toml"), `id = "beta-plugin"
version = "2.0.0"
description = "Second lexicographically"

[server_override]
compat_status_listen = "127.0.0.1:9199"
forgejo_webhook_secret_file = "${PLUGIN_DIR}/secrets/forgejo.hmac"

[[notifications.webhooks]]
name = "beta-hook"
url = "http://127.0.0.1:9200/hook"
hmac_secret_file = "${PLUGIN_DIR}/secrets/webhook.hmac"
`)

	writeFileStrict(t, filepath.Join(relContainer, "a-plugin", "plugin.toml"), `id = "alpha-plugin"
version = "1.0.0"
description = "First lexicographically"

[engines.alpha-acp]
command = "${PLUGIN_DIR}/bin/alpha-acp"
args = ["--config", "${PLUGIN_DIR}/acp.json"]
passthrough_config_path = "${PLUGIN_DIR}/pass.json"
pre_turn_command = ["${PLUGIN_DIR}/bin/pre.sh", "--dir", "${PLUGIN_DIR}"]
health_command = ["${PLUGIN_DIR}/bin/health.sh"]
unlimited_quota = true

[engines.alpha-acp.env]
ALPHA_ROOT = "${PLUGIN_DIR}/data"

[optional_profiles.alpha_opt]
engine = "alpha-acp"
model = "alpha-model"
behavior_profile = "alpha-prof"

[[middleware]]
id = "alpha-mw"
kind = "command_stdio"
command = ["${PLUGIN_DIR}/bin/mw.sh"]
stage = "both"

[[scheduled_jobs]]
id = "alpha-job"
kind = "script"
schedule = "0 * * * *"
trigger = "timer"
command = ["${PLUGIN_DIR}/bin/job.sh"]
enabled = true

[ship_override]
policy = "pr_review"
pr_command = ["${PLUGIN_DIR}/bin/pr.sh"]
merge_command = ["${PLUGIN_DIR}/bin/merge.sh"]
post_ship_hook = ["${PLUGIN_DIR}/bin/post.sh"]
`)
	writeFileStrict(t, filepath.Join(relContainer, "a-plugin", "models", "alpha-prof.toml"), `profile_id = "alpha-prof"
inherits = "base-prof"
match_patterns = ["alpha-*"]

[workflow_policy]
middleware = ["alpha-mw"]
`)

	writeFileStrict(t, filepath.Join(relContainer, "c-disabled", "plugin.toml"), `id = "gamma-disabled"
version = "0.1.0"
enabled = false
description = "Disabled plugin must not merge anything"

[engines.disabled-acp]
command = "true"

[optional_profiles.disabled_opt]
engine = "disabled-acp"
model = "disallowed-model-99"
behavior_profile = "disabled-prof"

[[middleware]]
id = "disabled-mw"
kind = "command_stdio"
command = ["true"]

[[notifications.webhooks]]
name = "disabled-hook"
url = "http://127.0.0.1:9201/hook"

[[scheduled_jobs]]
id = "disabled-job"
kind = "script"
command = ["true"]
enabled = true

[execution_override]
offload_broker_url = "http://127.0.0.1:9999"

[ship_override]
policy = "auto_merge"

[server_override]
compat_status_listen = "127.0.0.1:9998"
`)
	writeFileStrict(t, filepath.Join(relContainer, "c-disabled", "models", "disabled-prof.toml"), `profile_id = "disabled-prof"
inherits = "base-prof"
`)

	// Single external plugin dir via extraPluginDirs (--plugin-dir).
	singleDir := filepath.Join(tmp, "ext-offload")
	writeFileStrict(t, filepath.Join(singleDir, "plugin.toml"), `id = "ext-offload"
version = "1.2.3"

[execution_override]
offload_broker_url = "http://127.0.0.1:8781"
offload_command = "${PLUGIN_DIR}/bin/offload run"
offload_lease_ttl_s = 90
offload_wol_grace_s = 300
`)

	// Passing the same singleDir twice must deduplicate cleanly.
	bundle, err := LoadConfigBundleWithPlugins(cfgDir, nil, []string{singleDir, singleDir})
	if err != nil {
		t.Fatalf("LoadConfigBundleWithPlugins: %v", err)
	}

	wantOrder := []string{"alpha-plugin", "beta-plugin", "gamma-disabled", "ext-offload"}
	if len(bundle.Plugins) != len(wantOrder) {
		t.Fatalf("len(bundle.Plugins) = %d, want %d (%+v)", len(bundle.Plugins), len(wantOrder), bundle.Plugins)
	}
	for i, wantID := range wantOrder {
		if bundle.Plugins[i].ID != wantID {
			t.Fatalf("bundle.Plugins[%d].ID = %q, want %q", i, bundle.Plugins[i].ID, wantID)
		}
	}
	if bundle.Plugins[2].Enabled {
		t.Fatalf("gamma-disabled should have Enabled=false")
	}

	// Verify disabled plugin merged NOTHING.
	if _, exists := bundle.Engines.Engines["disabled-acp"]; exists {
		t.Fatalf("disabled plugin engine was merged")
	}
	if _, exists := bundle.Routing.OptionalProfiles["disabled_opt"]; exists {
		t.Fatalf("disabled plugin optional_profile was merged")
	}
	if _, exists := bundle.Profiles["disabled-prof"]; exists {
		t.Fatalf("disabled plugin model profile was merged")
	}

	// Verify ${PLUGIN_DIR} expansion and default timeouts.
	alphaCanon, err := canonicalPluginDir(filepath.Join(relContainer, "a-plugin"))
	if err != nil {
		t.Fatalf("canonicalPluginDir: %v", err)
	}
	eng := bundle.Engines.Engines["alpha-acp"]
	if eng.Command != filepath.Join(alphaCanon, "bin", "alpha-acp") {
		t.Fatalf("eng.Command = %q, want %q", eng.Command, filepath.Join(alphaCanon, "bin", "alpha-acp"))
	}
	if !reflect.DeepEqual(eng.Args, []string{"--config", filepath.Join(alphaCanon, "acp.json")}) {
		t.Fatalf("eng.Args = %v", eng.Args)
	}
	if eng.PassthroughConfigPath != filepath.Join(alphaCanon, "pass.json") {
		t.Fatalf("eng.PassthroughConfigPath = %q", eng.PassthroughConfigPath)
	}
	if eng.Env["ALPHA_ROOT"] != filepath.Join(alphaCanon, "data") {
		t.Fatalf("eng.Env[ALPHA_ROOT] = %q", eng.Env["ALPHA_ROOT"])
	}
	if !reflect.DeepEqual(eng.PreTurnCommand, []string{filepath.Join(alphaCanon, "bin", "pre.sh"), "--dir", alphaCanon}) {
		t.Fatalf("eng.PreTurnCommand = %v", eng.PreTurnCommand)
	}
	if eng.PreTurnTimeoutS != 30 {
		t.Fatalf("eng.PreTurnTimeoutS = %d, want default 30", eng.PreTurnTimeoutS)
	}
	if !reflect.DeepEqual(eng.HealthCommand, []string{filepath.Join(alphaCanon, "bin", "health.sh")}) {
		t.Fatalf("eng.HealthCommand = %v", eng.HealthCommand)
	}
	if eng.HealthTimeoutS != 10 {
		t.Fatalf("eng.HealthTimeoutS = %d, want default 10", eng.HealthTimeoutS)
	}
	if len(bundle.Daemon.Middleware) != 1 || bundle.Daemon.Middleware[0].Command[0] != filepath.Join(alphaCanon, "bin", "mw.sh") {
		t.Fatalf("middleware expansion failed: %+v", bundle.Daemon.Middleware)
	}
	if bundle.Daemon.Middleware[0].TimeoutS != 15 || !bundle.Daemon.Middleware[0].FailOpen {
		t.Fatalf("middleware defaults not applied: %+v", bundle.Daemon.Middleware[0])
	}
	if len(bundle.Daemon.ScheduledJobs) != 2 || bundle.Daemon.ScheduledJobs[1].Command[0] != filepath.Join(alphaCanon, "bin", "job.sh") {
		t.Fatalf("scheduled job expansion failed: %+v", bundle.Daemon.ScheduledJobs)
	}
	if bundle.Daemon.Ship.Policy != "pr_review" ||
		bundle.Daemon.Ship.PRCommand[0] != filepath.Join(alphaCanon, "bin", "pr.sh") ||
		bundle.Daemon.Ship.MergeCommand[0] != filepath.Join(alphaCanon, "bin", "merge.sh") ||
		bundle.Daemon.Ship.PostShipHook[0] != filepath.Join(alphaCanon, "bin", "post.sh") {
		t.Fatalf("ship override expansion failed: %+v", bundle.Daemon.Ship)
	}
	betaCanon, err := canonicalPluginDir(filepath.Join(relContainer, "b-plugin"))
	if err != nil {
		t.Fatalf("canonicalPluginDir(b-plugin): %v", err)
	}
	offloadCanon, err := canonicalPluginDir(singleDir)
	if err != nil {
		t.Fatalf("canonicalPluginDir(ext-offload): %v", err)
	}
	if bundle.Daemon.CompatStatusListen != "127.0.0.1:9199" {
		t.Fatalf("server_override.compat_status_listen = %q", bundle.Daemon.CompatStatusListen)
	}
	if bundle.Daemon.ForgejoWebhookSecretFile != filepath.Join(betaCanon, "secrets", "forgejo.hmac") {
		t.Fatalf("server_override.forgejo_webhook_secret_file = %q, want %q", bundle.Daemon.ForgejoWebhookSecretFile, filepath.Join(betaCanon, "secrets", "forgejo.hmac"))
	}
	if len(bundle.Daemon.Notifications.Webhooks) != 1 || bundle.Daemon.Notifications.Webhooks[0].TimeoutS != 10 || !bundle.Daemon.Notifications.Webhooks[0].UpsertCapable {
		t.Fatalf("webhook defaults failed: %+v", bundle.Daemon.Notifications.Webhooks)
	}
	if bundle.Daemon.Notifications.Webhooks[0].HMACSecretFile != filepath.Join(betaCanon, "secrets", "webhook.hmac") {
		t.Fatalf("webhook hmac_secret_file = %q, want %q", bundle.Daemon.Notifications.Webhooks[0].HMACSecretFile, filepath.Join(betaCanon, "secrets", "webhook.hmac"))
	}
	if bundle.Daemon.Execution.OffloadBrokerURL != "http://127.0.0.1:8781" ||
		bundle.Daemon.Execution.OffloadCommand != filepath.Join(offloadCanon, "bin", "offload")+" run" ||
		bundle.Daemon.Execution.OffloadLeaseTTLSec != 90 || bundle.Daemon.Execution.OffloadWoLGraceSec != 300 {
		t.Fatalf("execution_override failed: %+v", bundle.Daemon.Execution)
	}
}

func TestPluginConflictAndValidationRejections(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(t *testing.T, tmp, cfgDir string) []string
		wantErr error
		substr  string
	}{
		{
			name: "duplicate plugin id even when disabled",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				p2 := filepath.Join(tmp, "p2")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), `id = "dup-id"`)
				writeFileStrict(t, filepath.Join(p2, "plugin.toml"), "id = \"dup-id\"\nenabled = false\n")
				return []string{p1, p2}
			},
			wantErr: ErrInvalidConfig,
			substr:  "duplicate plugin id",
		},
		{
			name: "duplicate engine key",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), "id = \"eng-dup\"\n[engines.core-acp]\ncommand = \"true\"\n")
				return []string{p1}
			},
			wantErr: ErrInvalidConfig,
			substr:  "duplicate engine",
		},
		{
			name: "duplicate optional_profile",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				p2 := filepath.Join(tmp, "p2")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), "id = \"opt1\"\n[optional_profiles.shared]\nengine = \"core-acp\"\nmodel = \"m1\"\nbehavior_profile = \"base-prof\"\n")
				writeFileStrict(t, filepath.Join(p2, "plugin.toml"), "id = \"opt2\"\n[optional_profiles.shared]\nengine = \"core-acp\"\nmodel = \"m2\"\nbehavior_profile = \"base-prof\"\n")
				return []string{p1, p2}
			},
			wantErr: ErrInvalidConfig,
			substr:  "duplicate optional_profile",
		},
		{
			name: "duplicate middleware id",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				p2 := filepath.Join(tmp, "p2")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), "id = \"mw1\"\n[[middleware]]\nid = \"dup-mw\"\nkind = \"command_stdio\"\ncommand = [\"true\"]\n")
				writeFileStrict(t, filepath.Join(p2, "plugin.toml"), "id = \"mw2\"\n[[middleware]]\nid = \"dup-mw\"\nkind = \"command_stdio\"\ncommand = [\"true\"]\n")
				return []string{p1, p2}
			},
			wantErr: ErrInvalidConfig,
			substr:  "duplicate middleware id",
		},
		{
			name: "duplicate webhook name",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				p2 := filepath.Join(tmp, "p2")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), "id = \"wh1\"\n[[notifications.webhooks]]\nname = \"dup-wh\"\nurl = \"http://127.0.0.1:9001/a\"\n")
				writeFileStrict(t, filepath.Join(p2, "plugin.toml"), "id = \"wh2\"\n[[notifications.webhooks]]\nname = \"dup-wh\"\nurl = \"http://127.0.0.1:9002/b\"\n")
				return []string{p1, p2}
			},
			wantErr: ErrInvalidConfig,
			substr:  "duplicate webhook name",
		},
		{
			name: "duplicate scheduled_job id",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), "id = \"j1\"\n[[scheduled_jobs]]\nid = \"core-maint\"\nkind = \"script\"\ncommand = [\"true\"]\nenabled = true\n")
				return []string{p1}
			},
			wantErr: ErrInvalidConfig,
			substr:  "duplicate scheduled_job id",
		},
		{
			name: "duplicate model profile_id",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), `id = "m1"`)
				writeFileStrict(t, filepath.Join(p1, "models", "dup.toml"), "profile_id = \"base-prof\"\ninherits = \"\"\n")
				return []string{p1}
			},
			wantErr: ErrInvalidConfig,
			substr:  "duplicate profile_id",
		},
		{
			name: "conflicting execution_override",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				p2 := filepath.Join(tmp, "p2")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), "id = \"ex1\"\n[execution_override]\noffload_broker_url = \"http://127.0.0.1:8781\"\n")
				writeFileStrict(t, filepath.Join(p2, "plugin.toml"), "id = \"ex2\"\n[execution_override]\noffload_broker_url = \"http://127.0.0.1:8782\"\n")
				return []string{p1, p2}
			},
			wantErr: ErrInvalidConfig,
			substr:  "execution_override.offload_broker_url",
		},
		{
			name: "conflicting ship_override",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				p2 := filepath.Join(tmp, "p2")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), "id = \"sh1\"\n[ship_override]\npolicy = \"pr_review\"\n")
				writeFileStrict(t, filepath.Join(p2, "plugin.toml"), "id = \"sh2\"\n[ship_override]\npolicy = \"auto_merge\"\n")
				return []string{p1, p2}
			},
			wantErr: ErrInvalidConfig,
			substr:  "ship_override.policy",
		},
		{
			name: "conflicting server_override",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				p2 := filepath.Join(tmp, "p2")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), "id = \"sv1\"\n[server_override]\ncompat_status_listen = \"127.0.0.1:9111\"\n")
				writeFileStrict(t, filepath.Join(p2, "plugin.toml"), "id = \"sv2\"\n[server_override]\ncompat_status_listen = \"127.0.0.1:9112\"\n")
				return []string{p1, p2}
			},
			wantErr: ErrInvalidConfig,
			substr:  "server_override.compat_status_listen",
		},
		{
			name: "duplicate project id across plugins",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				p2 := filepath.Join(tmp, "p2")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), "id = \"proj-a\"\n[[projects]]\nid = \"dup-proj\"\nmonogram = \"DA\"\ncategory_glyph = \"app\"\ndisplay_name = \"Dup A\"\nroot_path = \"/tmp/dup-a\"\naccent_token = \"aqua\"\n")
				writeFileStrict(t, filepath.Join(p2, "plugin.toml"), "id = \"proj-b\"\n[[projects]]\nid = \"dup-proj\"\nmonogram = \"DB\"\ncategory_glyph = \"app\"\ndisplay_name = \"Dup B\"\nroot_path = \"/tmp/dup-b\"\naccent_token = \"blue\"\n")
				return []string{p1, p2}
			},
			wantErr: ErrInvalidConfig,
			substr:  "duplicate project id",
		},
		{
			name: "duplicate project monogram across plugins",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				p2 := filepath.Join(tmp, "p2")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), "id = \"mono-a\"\n[[projects]]\nid = \"mono-proj-a\"\nmonogram = \"DM\"\ncategory_glyph = \"app\"\ndisplay_name = \"Mono A\"\nroot_path = \"/tmp/mono-a\"\naccent_token = \"aqua\"\n")
				writeFileStrict(t, filepath.Join(p2, "plugin.toml"), "id = \"mono-b\"\n[[projects]]\nid = \"mono-proj-b\"\nmonogram = \"DM\"\ncategory_glyph = \"app\"\ndisplay_name = \"Mono B\"\nroot_path = \"/tmp/mono-b\"\naccent_token = \"blue\"\n")
				return []string{p1, p2}
			},
			wantErr: ErrInvalidConfig,
			substr:  "duplicate project monogram",
		},
		{
			name: "conflicting owner_profile_file",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				p2 := filepath.Join(tmp, "p2")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), "id = \"op1\"\nowner_profile_file = \"${PLUGIN_DIR}/owner.md\"\n")
				writeFileStrict(t, filepath.Join(p2, "plugin.toml"), "id = \"op2\"\nowner_profile_file = \"${PLUGIN_DIR}/other-owner.md\"\n")
				return []string{p1, p2}
			},
			wantErr: ErrInvalidConfig,
			substr:  "owner_profile_file",
		},
		{
			name: "duplicate role key",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), "id = \"role-dup\"\n[roles.fast]\nengine = \"core-acp\"\nmodel = \"base-model\"\nbehavior_profile = \"base-prof\"\n")
				return []string{p1}
			},
			wantErr: ErrInvalidConfig,
			substr:  "duplicate role",
		},
		{
			name: "invalid plugin category",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), "id = \"bad-cat\"\ncategory = \"bogus\"\n")
				return []string{p1}
			},
			wantErr: ErrInvalidConfig,
			substr:  "plugin category",
		},
		{
			name: "disallowed model declared inside plugin",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), "id = \"bad-model\"\n[optional_profiles.forbidden]\nengine = \"core-acp\"\nmodel = \"disallowed-model-5\"\nbehavior_profile = \"base-prof\"\n")
				return []string{p1}
			},
			wantErr: ErrDisallowedModel,
			substr:  "disallowed-model-5",
		},
		{
			name: "missing explicit plugin dir fails closed",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				return []string{filepath.Join(tmp, "does-not-exist")}
			},
			wantErr: ErrInvalidConfig,
			substr:  "does-not-exist",
		},
		{
			name: "empty explicit plugin dir fails closed",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				empty := filepath.Join(tmp, "empty-plugins")
				if err := os.MkdirAll(empty, 0o700); err != nil {
					t.Fatalf("mkdir empty: %v", err)
				}
				return []string{empty}
			},
			wantErr: ErrInvalidConfig,
			substr:  "contains no plugin.toml",
		},
		{
			name: "unknown TOML key in plugin.toml",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "p1")
				writeFileStrict(t, filepath.Join(p1, "plugin.toml"), "id = \"bad-key\"\nunknown_bogus_field = 123\n")
				return []string{p1}
			},
			wantErr: ErrUnknownTOMLKeys,
			substr:  "unknown_bogus_field",
		},
		{
			name: "dangling child plugin directory symlink fails closed",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				container := filepath.Join(tmp, "container-dangling")
				if err := os.MkdirAll(container, 0o700); err != nil {
					t.Fatalf("mkdir container: %v", err)
				}
				writeFileStrict(t, filepath.Join(container, "good", "plugin.toml"), `id = "good-p"`)
				if err := os.Symlink(filepath.Join(tmp, "nonexistent-target"), filepath.Join(container, "broken-link")); err != nil {
					t.Fatalf("symlink broken-link: %v", err)
				}
				return []string{container}
			},
			wantErr: ErrInvalidConfig,
			substr:  "dangling symlink",
		},
		{
			name: "dangling plugin.toml symlink fails closed",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "dangling-manifest")
				if err := os.MkdirAll(p1, 0o700); err != nil {
					t.Fatalf("mkdir p1: %v", err)
				}
				if err := os.Symlink(filepath.Join(tmp, "missing-plugin.toml"), filepath.Join(p1, "plugin.toml")); err != nil {
					t.Fatalf("symlink plugin.toml: %v", err)
				}
				return []string{p1}
			},
			wantErr: ErrInvalidConfig,
			substr:  "dangling symlink",
		},
		{
			name: "directory named plugin.toml fails closed",
			setup: func(t *testing.T, tmp, cfgDir string) []string {
				p1 := filepath.Join(tmp, "dir-manifest")
				if err := os.MkdirAll(filepath.Join(p1, "plugin.toml"), 0o700); err != nil {
					t.Fatalf("mkdir plugin.toml dir: %v", err)
				}
				return []string{p1}
			},
			wantErr: ErrInvalidConfig,
			substr:  "is a directory",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			cfgDir := filepath.Join(tmp, "cfg")
			writeMinimalCoreConfig(t, cfgDir, "")
			extra := tc.setup(t, tmp, cfgDir)
			_, err := LoadConfigBundleWithPlugins(cfgDir, nil, extra)
			if err == nil {
				t.Fatalf("expected error %v, got nil", tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want errors.Is(_, %v)", err, tc.wantErr)
			}
			if tc.substr != "" && !strings.Contains(err.Error(), tc.substr) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.substr)
			}
		})
	}
}

func TestPluginExtensionsAndEngineKind(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	writeMinimalCoreConfig(t, cfgDir, "")

	pDir := filepath.Join(tmp, "ext-http")
	writeFileStrict(t, filepath.Join(pDir, "plugin.toml"), `
id = "ext-http"
version = "1.0.0"

[engines.direct-http]
kind = "openai_http"
endpoint = "http://127.0.0.1:8080/v1"
api_key_file = "${PLUGIN_DIR}/api.key"

[[middleware]]
id = "mw-http-expanded"
kind = "http_json"
endpoint = "http://127.0.0.1:9090/hook?dir=${PLUGIN_DIR}"
stage = "pre_prompt"

[[allow_probe_commands]]
binary = "uname"
allowed_subcommands = ["-a"]

[quota_group_map]
"Custom Provider" = "custom:tier1"

[quota_bucket_model_globs]
"custom:tier1" = ["custom-model-*"]
`)

	bundle, err := LoadConfigBundleWithPlugins(cfgDir, nil, []string{pDir})
	if err != nil {
		t.Fatalf("LoadConfigBundleWithPlugins: %v", err)
	}
	canonPDir, err := filepath.EvalSymlinks(pDir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	coreEng := bundle.Engines.Engines["core-acp"]
	if coreEng.Kind != "acp_stdio" {
		t.Fatalf("core-acp kind = %q, want acp_stdio", coreEng.Kind)
	}
	httpEng, ok := bundle.Engines.Engines["direct-http"]
	if !ok {
		t.Fatal("missing direct-http engine")
	}
	if httpEng.Kind != "openai_http" || httpEng.Endpoint != "http://127.0.0.1:8080/v1" {
		t.Fatalf("direct-http = %+v", httpEng)
	}
	wantKeyFile := filepath.Join(canonPDir, "api.key")
	if httpEng.APIKeyFile != wantKeyFile {
		t.Fatalf("direct-http.APIKeyFile = %q, want %q", httpEng.APIKeyFile, wantKeyFile)
	}

	foundMW := false
	for _, mw := range bundle.Daemon.Middleware {
		if mw.ID == "mw-http-expanded" {
			foundMW = true
			wantEP := "http://127.0.0.1:9090/hook?dir=" + canonPDir
			if mw.Endpoint != wantEP {
				t.Fatalf("middleware endpoint = %q, want %q", mw.Endpoint, wantEP)
			}
		}
	}
	if !foundMW {
		t.Fatal("missing mw-http-expanded")
	}

	if got := bundle.Daemon.Quota.GroupMap["Custom Provider"]; got != "custom:tier1" {
		t.Fatalf("quota.group_map[Custom Provider] = %q, want custom:tier1", got)
	}
	if globs := bundle.Daemon.Quota.BucketModelGlobs["custom:tier1"]; len(globs) != 1 || globs[0] != "custom-model-*" {
		t.Fatalf("quota.bucket_model_globs[custom:tier1] = %v", globs)
	}
	foundProbe := false
	for _, rule := range bundle.Daemon.Approvals.AllowProbeCommands {
		if rule.Binary == "uname" {
			foundProbe = true
		}
	}
	if !foundProbe {
		t.Fatal("missing merged allow_probe_commands rule for uname")
	}

	// Negative 1: duplicate quota_group_map key rejected.
	pDupGM := filepath.Join(tmp, "dup-gm")
	writeFileStrict(t, filepath.Join(pDupGM, "plugin.toml"), `
id = "dup-gm"
[quota_group_map]
"Custom Provider" = "other:tier"
`)
	if _, err := LoadConfigBundleWithPlugins(cfgDir, nil, []string{pDir, pDupGM}); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "duplicate quota_group_map") {
		t.Fatalf("expected duplicate quota_group_map error, got %v", err)
	}

	// Negative 2: duplicate quota_bucket_model_globs key rejected.
	pDupBG := filepath.Join(tmp, "dup-bg")
	writeFileStrict(t, filepath.Join(pDupBG, "plugin.toml"), `
id = "dup-bg"
[quota_bucket_model_globs]
"custom:tier1" = ["other-*"]
`)
	if _, err := LoadConfigBundleWithPlugins(cfgDir, nil, []string{pDir, pDupBG}); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "duplicate quota_bucket_model_globs") {
		t.Fatalf("expected duplicate quota_bucket_model_globs error, got %v", err)
	}

	// Negative 3: non-stdio engine without valid HTTP(S) endpoint rejected.
	pBadEP := filepath.Join(tmp, "bad-ep")
	writeFileStrict(t, filepath.Join(pBadEP, "plugin.toml"), `
id = "bad-ep"
[engines.broken-http]
kind = "openai_http"
endpoint = "not-a-url"
`)
	if _, err := LoadConfigBundleWithPlugins(cfgDir, nil, []string{pBadEP}); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "engines.broken-http.endpoint") {
		t.Fatalf("expected invalid endpoint error, got %v", err)
	}
}

func TestPluginModelsCatalogMergeAndCollision(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	writeMinimalCoreConfig(t, cfgDir, "")
	// Add a base [[models]] entry to routing.toml.
	routingPath := filepath.Join(cfgDir, "routing.toml")
	existingRouting, err := os.ReadFile(routingPath)
	if err != nil {
		t.Fatalf("read routing.toml: %v", err)
	}
	baseWithModels := string(existingRouting) + `
[[models]]
model = "base-model"
display_name = "Base Model"
engine = "core-acp"
behavior_profile = "base-prof"
efforts = ["low", "high"]
default_effort = "high"
`
	writeFileStrict(t, routingPath, baseWithModels)

	// Enabled plugin contributing a new model + omitted default_effort (should normalize to "high").
	pGood := filepath.Join(tmp, "p-good")
	writeFileStrict(t, filepath.Join(pGood, "plugin.toml"), `
id = "good-models"
version = "1.0.0"

[engines.extra-acp]
command = "true"
args = ["acp"]

[[models]]
model = "extra-model-1"
display_name = "Extra Model 1"
engine = "extra-acp"
behavior_profile = "base-prof"
efforts = ["low", "medium", "high"]

[[models]]
model = "extra-model-2"
display_name = "Extra Model 2"
engine = "extra-acp"
behavior_profile = "base-prof"
efforts = []
`)

	// Disabled plugin with colliding model must be ignored.
	pDisabled := filepath.Join(tmp, "p-disabled")
	writeFileStrict(t, filepath.Join(pDisabled, "plugin.toml"), `
id = "disabled-models"
enabled = false

[[models]]
model = "base-model"
engine = "core-acp"
behavior_profile = "base-prof"
`)

	bundle, err := LoadConfigBundleWithPlugins(cfgDir, nil, []string{pGood, pDisabled})
	if err != nil {
		t.Fatalf("LoadConfigBundleWithPlugins valid models: %v", err)
	}
	if len(bundle.Routing.Models) != 3 {
		t.Fatalf("len(Routing.Models) = %d, want 3 (%+v)", len(bundle.Routing.Models), bundle.Routing.Models)
	}
	got, ok := bundle.FindModelCatalogEntry("extra-acp", "extra-model-1")
	if !ok {
		t.Fatal("missing merged plugin model extra-model-1")
	}
	if got.DefaultEffort != "high" || got.DisplayName != "Extra Model 1" {
		t.Fatalf("merged model = %+v, want DefaultEffort=high DisplayName='Extra Model 1'", got)
	}

	// Collision with base routing.toml [[models]] must fail with ErrInvalidConfig.
	pDupBase := filepath.Join(tmp, "p-dup-base")
	writeFileStrict(t, filepath.Join(pDupBase, "plugin.toml"), `
id = "dup-base-model"

[[models]]
model = "base-model"
engine = "core-acp"
behavior_profile = "base-prof"
`)
	if _, err := LoadConfigBundleWithPlugins(cfgDir, nil, []string{pDupBase}); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "duplicate model") {
		t.Fatalf("base collision err = %v, want ErrInvalidConfig with duplicate model", err)
	}

	// Collision between two enabled plugins must fail with ErrInvalidConfig.
	pDupPeer := filepath.Join(tmp, "p-dup-peer")
	writeFileStrict(t, filepath.Join(pDupPeer, "plugin.toml"), `
id = "dup-peer-model"

[[models]]
model = "extra-model-1"
engine = "extra-acp"
behavior_profile = "base-prof"
`)
	if _, err := LoadConfigBundleWithPlugins(cfgDir, nil, []string{pGood, pDupPeer}); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "duplicate model") {
		t.Fatalf("peer collision err = %v, want ErrInvalidConfig with duplicate model", err)
	}

	// Disallowed model in plugin [[models]] must fail with ErrDisallowedModel.
	pDisallowed := filepath.Join(tmp, "p-disallowed")
	writeFileStrict(t, filepath.Join(pDisallowed, "plugin.toml"), `
id = "disallowed-model-plugin"

[[models]]
model = "disallowed-model-9"
engine = "core-acp"
behavior_profile = "base-prof"
`)
	if _, err := LoadConfigBundleWithPlugins(cfgDir, nil, []string{pDisallowed}); !errors.Is(err, ErrDisallowedModel) {
		t.Fatalf("disallowed plugin model err = %v, want ErrDisallowedModel", err)
	}
}
