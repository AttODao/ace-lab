package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func writeTempDaemonConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	return p
}

func TestSandboxAndCompactionConfigDefaults(t *testing.T) {
	path := writeTempDaemonConfig(t, `
listen_addr = "127.0.0.1:8790"
`)
	cfg, err := LoadDaemonConfig(path)
	if err != nil {
		t.Fatalf("LoadDaemonConfig minimal: %v", err)
	}
	if cfg.Execution.CompactionTimeoutS != 0 {
		t.Fatalf("CompactionTimeoutS = %d, want 0 (disabled default)", cfg.Execution.CompactionTimeoutS)
	}
	sb := cfg.Execution.Sandbox
	if sb.Mode != "off" || sb.EffectiveMode() != "off" {
		t.Fatalf("Sandbox.Mode = %q (effective %q), want off", sb.Mode, sb.EffectiveMode())
	}
	if sb.Backend != "auto" || sb.EffectiveBackend() != "auto" {
		t.Fatalf("Sandbox.Backend = %q (effective %q), want auto", sb.Backend, sb.EffectiveBackend())
	}
	if sb.FailIfUnavailable == nil || !*sb.FailIfUnavailable || !sb.EffectiveFailIfUnavailable() {
		t.Fatalf("Sandbox.FailIfUnavailable = %v, want true default", sb.FailIfUnavailable)
	}
	if sb.AllowNetwork == nil || *sb.AllowNetwork || sb.EffectiveAllowNetwork() {
		t.Fatalf("Sandbox.AllowNetwork = %v, want false default", sb.AllowNetwork)
	}
	if len(sb.DeniedReadPaths) != 0 || len(sb.CredentialMasks) != 0 {
		t.Fatalf("expected empty DeniedReadPaths/CredentialMasks by default, got %#v", sb)
	}
}

func TestSandboxAndCompactionConfigValidVariants(t *testing.T) {
	t.Run("workspace_write_with_allow_network_and_credential_masks", func(t *testing.T) {
		path := writeTempDaemonConfig(t, `
[execution]
compaction_timeout_s = 120

[execution.sandbox]
mode = "workspace_write"
backend = "landlock"
fail_if_unavailable = false
allow_network = true
denied_read_paths = ["/etc/secrets/token", "/home/user/.ssh"]

[[execution.sandbox.credential_masks]]
env_var = "FORGE_TOKEN"
allowed_hosts = ["git.example.com", "api.example.com"]
secret_file = "/run/secrets/forge_token"
`)
		cfg, err := LoadDaemonConfig(path)
		if err != nil {
			t.Fatalf("LoadDaemonConfig valid: %v", err)
		}
		if cfg.Execution.CompactionTimeoutS != 120 {
			t.Fatalf("CompactionTimeoutS = %d, want 120", cfg.Execution.CompactionTimeoutS)
		}
		sb := cfg.Execution.Sandbox
		if sb.Mode != "workspace_write" || sb.Backend != "landlock" {
			t.Fatalf("unexpected mode/backend: %#v", sb)
		}
		if sb.EffectiveFailIfUnavailable() {
			t.Fatal("expected fail_if_unavailable = false")
		}
		if !sb.EffectiveAllowNetwork() {
			t.Fatal("expected allow_network = true")
		}
		wantDenied := []string{"/etc/secrets/token", "/home/user/.ssh"}
		if !reflect.DeepEqual(sb.DeniedReadPaths, wantDenied) {
			t.Fatalf("DeniedReadPaths = %#v, want %#v", sb.DeniedReadPaths, wantDenied)
		}
		if len(sb.CredentialMasks) != 1 || sb.CredentialMasks[0].EnvVar != "FORGE_TOKEN" {
			t.Fatalf("CredentialMasks = %#v", sb.CredentialMasks)
		}
	})

	t.Run("credential_masks_allowed_with_no_network_when_unix_socket_bridge_configured", func(t *testing.T) {
		path := writeTempDaemonConfig(t, `
[execution.sandbox]
mode = "workspace_write"
backend = "bwrap"
allow_network = false
sentinel_unix_socket = "/run/ace-lab/sentinel.sock"

[[execution.sandbox.credential_masks]]
env_var = "API_KEY"
allowed_hosts = ["api.example.com"]
secret_file = "/run/secrets/api_key"
`)
		cfg, err := LoadDaemonConfig(path)
		if err != nil {
			t.Fatalf("expected unix socket bridge config to validate, got: %v", err)
		}
		if cfg.Execution.Sandbox.SentinelUnixSocket != "/run/ace-lab/sentinel.sock" {
			t.Fatalf("SentinelUnixSocket = %q", cfg.Execution.Sandbox.SentinelUnixSocket)
		}
	})

	t.Run("credential_masks_allowed_when_sandbox_mode_off", func(t *testing.T) {
		path := writeTempDaemonConfig(t, `
[execution.sandbox]
mode = "off"
allow_network = false

[[execution.sandbox.credential_masks]]
env_var = "API_KEY"
allowed_hosts = ["api.example.com"]
secret_file = "/run/secrets/api_key"
`)
		if _, err := LoadDaemonConfig(path); err != nil {
			t.Fatalf("expected mode=off with credential_masks to validate, got: %v", err)
		}
	})

	t.Run("all_valid_modes_and_backends", func(t *testing.T) {
		for _, mode := range []string{"", "off", "read_only", "workspace_write"} {
			for _, backend := range []string{"", "auto", "landlock", "bwrap", "seatbelt"} {
				ex := ExecutionConfig{
					LightConcurrency:   1,
					HeavyConcurrency:   1,
					OffloadCommand:     "offload run",
					OffloadLeaseTTLSec: 60,
					OffloadWoLGraceSec: 60,
					Sandbox: SandboxConfig{
						Mode:    mode,
						Backend: backend,
					},
				}
				if err := validateExecutionConfig(ex); err != nil {
					t.Errorf("mode=%q backend=%q: unexpected error %v", mode, backend, err)
				}
			}
		}
	})
}

func TestSandboxAndCompactionConfigInvalidRejected(t *testing.T) {
	cases := []struct {
		name    string
		toml    string
		wantErr error
	}{
		{
			name: "negative_compaction_timeout_s",
			toml: `
[execution]
compaction_timeout_s = -1
`,
			wantErr: ErrInvalidConfig,
		},
		{
			name: "invalid_sandbox_mode",
			toml: `
[execution.sandbox]
mode = "container"
`,
			wantErr: ErrInvalidConfig,
		},
		{
			name: "invalid_sandbox_backend",
			toml: `
[execution.sandbox]
backend = "firejail"
`,
			wantErr: ErrInvalidConfig,
		},
		{
			name: "unknown_sandbox_toml_key",
			toml: `
[execution.sandbox]
mode = "off"
nonexistent_flag = true
`,
			wantErr: ErrUnknownTOMLKeys,
		},
		{
			name: "credential_mask_missing_env_var",
			toml: `
[execution.sandbox]
mode = "off"
[[execution.sandbox.credential_masks]]
allowed_hosts = ["api.example.com"]
secret_file = "/run/secrets/key"
`,
			wantErr: ErrInvalidConfig,
		},
		{
			name: "credential_mask_env_var_with_equals",
			toml: `
[execution.sandbox]
mode = "off"
[[execution.sandbox.credential_masks]]
env_var = "KEY=VAL"
allowed_hosts = ["api.example.com"]
secret_file = "/run/secrets/key"
`,
			wantErr: ErrInvalidConfig,
		},
		{
			name: "credential_mask_duplicate_env_var",
			toml: `
[execution.sandbox]
mode = "off"
[[execution.sandbox.credential_masks]]
env_var = "API_KEY"
allowed_hosts = ["a.example.com"]
secret_file = "/run/secrets/a"
[[execution.sandbox.credential_masks]]
env_var = "API_KEY"
allowed_hosts = ["b.example.com"]
secret_file = "/run/secrets/b"
`,
			wantErr: ErrInvalidConfig,
		},
		{
			name: "credential_mask_empty_allowed_hosts",
			toml: `
[execution.sandbox]
mode = "off"
[[execution.sandbox.credential_masks]]
env_var = "API_KEY"
allowed_hosts = []
secret_file = "/run/secrets/key"
`,
			wantErr: ErrInvalidConfig,
		},
		{
			name: "credential_mask_blank_host_entry",
			toml: `
[execution.sandbox]
mode = "off"
[[execution.sandbox.credential_masks]]
env_var = "API_KEY"
allowed_hosts = ["   "]
secret_file = "/run/secrets/key"
`,
			wantErr: ErrInvalidConfig,
		},
		{
			name: "credential_mask_missing_secret_file",
			toml: `
[execution.sandbox]
mode = "off"
[[execution.sandbox.credential_masks]]
env_var = "API_KEY"
allowed_hosts = ["api.example.com"]
`,
			wantErr: ErrInvalidConfig,
		},
		{
			name: "credential_masks_forbidden_when_sandbox_active_and_no_network_default",
			toml: `
[execution.sandbox]
mode = "workspace_write"
[[execution.sandbox.credential_masks]]
env_var = "API_KEY"
allowed_hosts = ["api.example.com"]
secret_file = "/run/secrets/key"
`,
			wantErr: ErrInvalidConfig,
		},
		{
			name: "credential_masks_forbidden_when_read_only_and_allow_network_false",
			toml: `
[execution.sandbox]
mode = "read_only"
allow_network = false
[[execution.sandbox.credential_masks]]
env_var = "API_KEY"
allowed_hosts = ["api.example.com"]
secret_file = "/run/secrets/key"
`,
			wantErr: ErrInvalidConfig,
		},
		{
			name: "blank_denied_read_path",
			toml: `
[execution.sandbox]
mode = "read_only"
denied_read_paths = ["  "]
`,
			wantErr: ErrInvalidConfig,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTempDaemonConfig(t, tc.toml)
			_, err := LoadDaemonConfig(path)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("LoadDaemonConfig(%s) err = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}
}
