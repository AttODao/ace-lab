package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestPhase0AuthTokenOriginsAndForgejoReproConfig(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "run"))

	cfgPath := filepath.Join(tmp, "config.toml")
	validTOML := `
listen_addr = "127.0.0.1:8790"
auth_token_file = "/run/secrets/test-auth-token"
allowed_origins = ["https://ace.example.com", "http://localhost:8790"]
forgejo_repro_command = ["ace-ops-repro", "--strict"]
`
	if err := os.WriteFile(cfgPath, []byte(validTOML), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	cfg, err := LoadDaemonConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadDaemonConfig valid: %v", err)
	}
	if cfg.AuthTokenFile != "/run/secrets/test-auth-token" {
		t.Fatalf("AuthTokenFile = %q, want /run/secrets/test-auth-token", cfg.AuthTokenFile)
	}
	wantOrigins := []string{"https://ace.example.com", "http://localhost:8790"}
	if !slices.Equal(cfg.AllowedOrigins, wantOrigins) {
		t.Fatalf("AllowedOrigins = %v, want %v", cfg.AllowedOrigins, wantOrigins)
	}
	wantRepro := []string{"ace-ops-repro", "--strict"}
	if !slices.Equal(cfg.ForgejoReproCommand, wantRepro) {
		t.Fatalf("ForgejoReproCommand = %v, want %v", cfg.ForgejoReproCommand, wantRepro)
	}

	// Adversarial negatives for allowed_origins, auth_token_file, allow_probe_commands, and forgejo_repro_command.
	invalidOrigins := []string{
		"ftp://example.com",
		"https://example.com/with/path",
		"https://example.com?q=1",
		"https://example.com?",
		"https://example.com#frag",
		"https://user:pass@example.com",
		"https://*.example.com",
		"https://a?b.example.com",
		"https://[a].example.com",
		"https://example.com\\foo",
		" https://example.com",
		"https://example.com ",
		"https://:8080",
		"example.com",
		"",
	}
	for _, bad := range invalidOrigins {
		badCfg := cfg
		badCfg.AllowedOrigins = []string{bad}
		if verr := ValidateDaemonConfig(&badCfg); !errors.Is(verr, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for allowed_origins=%q, got %v", bad, verr)
		}
	}

	wsAuthCfg := cfg
	wsAuthCfg.AuthTokenFile = "   \t "
	if verr := ValidateDaemonConfig(&wsAuthCfg); !errors.Is(verr, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for whitespace-only auth_token_file, got %v", verr)
	}

	for _, badBin := range []string{" stat", "stat ", "stat;id", "stat/bin", "stat*"} {
		badProbeCfg := cfg
		badProbeCfg.Approvals.AllowProbeCommands = []ProbeCommandRule{{Binary: badBin}}
		if verr := ValidateDaemonConfig(&badProbeCfg); !errors.Is(verr, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for allow_probe_commands binary=%q, got %v", badBin, verr)
		}
	}

	blankRepro := cfg
	blankRepro.ForgejoReproCommand = []string{"   "}
	if verr := ValidateDaemonConfig(&blankRepro); !errors.Is(verr, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for blank forgejo_repro_command[0], got %v", verr)
	}
}

func TestPhase0PluginServerOverrideExpansionAndConflicts(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "run"))

	cfgDir := filepath.Join(tmp, "conf")
	modelsDir := filepath.Join(cfgDir, "models")
	if err := os.MkdirAll(modelsDir, 0o700); err != nil {
		t.Fatalf("mkdir models: %v", err)
	}
	writeFileStrict(t, filepath.Join(cfgDir, "config.toml"), `listen_addr = "127.0.0.1:8790"`)
	writeFileStrict(t, filepath.Join(cfgDir, "engines.toml"), `
[engines.local-acp]
command = "true"
`)
	writeFileStrict(t, filepath.Join(cfgDir, "routing.toml"), `
[roles.architect]
engine = "local-acp"
model = "m1"
behavior_profile = "base"

[roles.implementer]
engine = "local-acp"
model = "m1"
behavior_profile = "base"

[roles.reviewer]
engine = "local-acp"
model = "m1"
behavior_profile = "base"

[roles.fast]
engine = "local-acp"
model = "m1"
behavior_profile = "base"
`)
	writeFileStrict(t, filepath.Join(modelsDir, "base.toml"), `
profile_id = "base"
match_patterns = ["*"]

[edit_strategy]
mode = "fuzzy_4stage"
max_single_edit_lines = 80

[tool_preset]
preset = "standard"
tool_output_max_lines = 200

[context_policy]
prune_after_turns = 6
handoff_threshold_pct = 75
max_active_skills = 5

[engine_passthrough]
reasoning_trace_mode = "preserve_all"
cache_hint_mode = "implicit_prefix"

[workflow_policy]
require_plan_above_files = 5
max_same_error_before_replan = 3
review_strictness = "standard"
`)

	plug1 := filepath.Join(tmp, "plug1")
	if err := os.MkdirAll(plug1, 0o700); err != nil {
		t.Fatalf("mkdir plug1: %v", err)
	}
	writeFileStrict(t, filepath.Join(plug1, "plugin.toml"), `
id = "p1"
version = "1.0.0"

[server_override]
auth_token_file = "${PLUGIN_DIR}/token.txt"
allowed_origins = ["https://embed.example.com"]
forgejo_repro_command = ["${PLUGIN_DIR}/repro.sh", "--ci"]
`)

	bundle, err := LoadConfigBundleWithPlugins(cfgDir, nil, []string{plug1})
	if err != nil {
		t.Fatalf("LoadConfigBundleWithPlugins: %v", err)
	}
	canonP1, err := filepath.EvalSymlinks(plug1)
	if err != nil {
		t.Fatalf("eval symlinks plug1: %v", err)
	}
	if bundle.Daemon.AuthTokenFile != filepath.Join(canonP1, "token.txt") {
		t.Fatalf("AuthTokenFile = %q, want %q", bundle.Daemon.AuthTokenFile, filepath.Join(canonP1, "token.txt"))
	}
	if !slices.Equal(bundle.Daemon.AllowedOrigins, []string{"https://embed.example.com"}) {
		t.Fatalf("AllowedOrigins = %v, want [https://embed.example.com]", bundle.Daemon.AllowedOrigins)
	}
	wantCmd := []string{filepath.Join(canonP1, "repro.sh"), "--ci"}
	if !slices.Equal(bundle.Daemon.ForgejoReproCommand, wantCmd) {
		t.Fatalf("ForgejoReproCommand = %v, want %v", bundle.Daemon.ForgejoReproCommand, wantCmd)
	}

	// Second plugin overriding the same server_override field must fail with conflict.
	plug2 := filepath.Join(tmp, "plug2")
	if err := os.MkdirAll(plug2, 0o700); err != nil {
		t.Fatalf("mkdir plug2: %v", err)
	}
	writeFileStrict(t, filepath.Join(plug2, "plugin.toml"), `
id = "p2"
version = "1.0.0"

[server_override]
forgejo_repro_command = ["other-repro"]
`)
	if _, err := LoadConfigBundleWithPlugins(cfgDir, nil, []string{plug1, plug2}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected override conflict ErrInvalidConfig, got %v", err)
	}
}
