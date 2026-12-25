package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/AttODao/ace-lab/internal/config"
)

func TestAudit8DConfigValidationsAndPluginGroupMapDefault(t *testing.T) {
	// Duplicate allow_probe_commands rejected in ValidateDaemonConfig.
	d := validMinimalDaemonConfig(t)
	d.Approvals.AllowProbeCommands = []config.ProbeCommandRule{
		{Binary: "ls"},
		{Binary: "ls"},
	}
	if err := config.ValidateDaemonConfig(&d); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("duplicate allow_probe_commands err = %v, want ErrInvalidConfig", err)
	}

	// Blank Quota.GroupMap key/value rejected.
	d2 := validMinimalDaemonConfig(t)
	d2.Quota.GroupMap = map[string]string{" ": "b1"}
	if err := config.ValidateDaemonConfig(&d2); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("blank group_map key err = %v, want ErrInvalidConfig", err)
	}
	d2.Quota.GroupMap = map[string]string{"k1": " "}
	if err := config.ValidateDaemonConfig(&d2); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("blank group_map value err = %v, want ErrInvalidConfig", err)
	}

	// Blank BucketModelGlobs key/glob rejected.
	d3 := validMinimalDaemonConfig(t)
	d3.Quota.BucketModelGlobs = map[string][]string{" ": {"*"}}
	if err := config.ValidateDaemonConfig(&d3); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("blank bucket_model_globs key err = %v, want ErrInvalidConfig", err)
	}
	d3.Quota.BucketModelGlobs = map[string][]string{"b1": {"  "}}
	if err := config.ValidateDaemonConfig(&d3); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("blank bucket_model_globs glob err = %v, want ErrInvalidConfig", err)
	}

	// Whitespace-only or NUL APIKeyFile rejected in ValidateEnginesConfig.
	ec := config.EnginesConfig{
		Engines: map[string]config.EngineSpec{
			"e1": {Kind: "acp_stdio", Command: "echo", APIKeyFile: "   "},
		},
	}
	if err := config.ValidateEnginesConfig(&ec); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("whitespace api_key_file err = %v, want ErrInvalidConfig", err)
	}
	ec.Engines["e1"] = config.EngineSpec{Kind: "acp_stdio", Command: "echo", APIKeyFile: "/tmp/k\x00ey"}
	if err := config.ValidateEnginesConfig(&ec); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("NUL api_key_file err = %v, want ErrInvalidConfig", err)
	}

	// Plugin defining quota_group_map must not get core defaults merged on top.
	cfgDir := t.TempDir()
	writeMinimalBundle(t, cfgDir)
	plugDir := filepath.Join(cfgDir, "plugins", "custom-quota")
	if err := os.MkdirAll(plugDir, 0o700); err != nil {
		t.Fatalf("mkdir plugDir: %v", err)
	}
	manifest := `id = "custom-quota"
version = "1.0.0"

[quota_group_map]
"Custom Pool" = "custom:pool"
`
	if err := os.WriteFile(filepath.Join(plugDir, "plugin.toml"), []byte(manifest), 0o600); err != nil {
		t.Fatalf("write plugin.toml: %v", err)
	}
	bundle, err := config.LoadConfigBundle(cfgDir)
	if err != nil {
		t.Fatalf("LoadConfigBundle with plugin quota_group_map: %v", err)
	}
	if len(bundle.Daemon.Quota.GroupMap) != 1 || bundle.Daemon.Quota.GroupMap["Custom Pool"] != "custom:pool" {
		t.Fatalf("GroupMap = %v, want only Custom Pool -> custom:pool", bundle.Daemon.Quota.GroupMap)
	}

	// Duplicate allow_probe_commands across plugins rejected.
	plugDir2 := filepath.Join(cfgDir, "plugins", "dup-probe-1")
	plugDir3 := filepath.Join(cfgDir, "plugins", "dup-probe-2")
	for _, p := range []struct{ dir, id string }{{plugDir2, "dup-probe-1"}, {plugDir3, "dup-probe-2"}} {
		if err := os.MkdirAll(p.dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", p.dir, err)
		}
		m := "id = \"" + p.id + "\"\nversion = \"1.0.0\"\n[[allow_probe_commands]]\nbinary = \"customprobe\"\n"
		if err := os.WriteFile(filepath.Join(p.dir, "plugin.toml"), []byte(m), 0o600); err != nil {
			t.Fatalf("write %s plugin.toml: %v", p.id, err)
		}
	}
	if _, err := config.LoadConfigBundle(cfgDir); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("duplicate plugin allow_probe_commands err = %v, want ErrInvalidConfig", err)
	}
}

func validMinimalDaemonConfig(t *testing.T) config.DaemonConfig {
	t.Helper()
	return config.DaemonConfig{
		MaxWarmWorkers: 2,
		IdleTTLSec:     60,
		GraceSeconds:   10,
		Execution: config.ExecutionConfig{
			LightConcurrency:   2,
			HeavyConcurrency:   1,
			QueueWaitTimeoutS:  30,
			SyncExecTimeoutS:   60,
			ActivityTimeoutS:   60,
			OffloadCommand:     "offload run",
			OffloadLeaseTTLSec: 60,
			OffloadWoLGraceSec: 30,
		},
		Quota: config.QuotaConfig{
			Mode:               "unlimited",
			MinRemainingRatio:  0.05,
			WarnRemainingRatio: 0.30,
			CircuitBreaker429S: 60,
			ProbeTimeoutS:      10,
			ProbeCacheTTLS:     30,
		},
		Ship: config.ShipConfig{
			Policy:                  "local_commit",
			CheckpointMaxTurns:      10,
			CheckpointRetentionDays: 7,
		},
	}
}

func writeMinimalBundle(t *testing.T, cfgDir string) {
	t.Helper()
	modelsDir := filepath.Join(cfgDir, "models")
	if err := os.MkdirAll(modelsDir, 0o700); err != nil {
		t.Fatalf("mkdir models: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("max_warm_workers = 2\n"), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	engines := "[engines.e1]\nkind = \"  acp_stdio  \"\ncommand = \"echo\"\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "engines.toml"), []byte(engines), 0o600); err != nil {
		t.Fatalf("write engines.toml: %v", err)
	}
	routing := `[roles.architect]
engine = "e1"
model = "m1"
behavior_profile = "base"

[roles.implementer]
engine = "e1"
model = "m1"
behavior_profile = "base"

[roles.reviewer]
engine = "e1"
model = "m1"
behavior_profile = "base"

[roles.fast]
engine = "e1"
model = "m1"
behavior_profile = "base"
`
	if err := os.WriteFile(filepath.Join(cfgDir, "routing.toml"), []byte(routing), 0o600); err != nil {
		t.Fatalf("write routing.toml: %v", err)
	}
	prof := `profile_id = "base"

[edit_strategy]
mode = "fuzzy_4stage"
max_single_edit_lines = 100

[tool_preset]
preset = "standard"
tool_output_max_lines = 200

[context_policy]
prune_after_turns = 5
handoff_threshold_pct = 70
max_active_skills = 3

[engine_passthrough]
reasoning_trace_mode = "none"
cache_hint_mode = "implicit_prefix"

[workflow_policy]
require_plan_above_files = 3
max_same_error_before_replan = 3
review_strictness = "standard"
`
	if err := os.WriteFile(filepath.Join(modelsDir, "base.toml"), []byte(prof), 0o600); err != nil {
		t.Fatalf("write base.toml: %v", err)
	}
}
