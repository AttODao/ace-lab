package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPhase3InboundWebhookConfigLoadAndSecretFilesOrder(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "run"))

	secDir := filepath.Join(tmp, "secrets")
	if err := os.MkdirAll(secDir, 0o700); err != nil {
		t.Fatalf("mkdir secrets: %v", err)
	}
	fjSec := filepath.Join(secDir, "forgejo.hmac")
	ghSec := filepath.Join(secDir, "github.hmac")
	glSec := filepath.Join(secDir, "gitlab.tok")
	genSec := filepath.Join(secDir, "generic.hmac")
	for _, p := range []string{fjSec, ghSec, glSec, genSec} {
		if err := os.WriteFile(p, []byte("secret-value\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	cfgPath := filepath.Join(tmp, "config.toml")
	raw := `
listen_addr = "127.0.0.1:8790"
forgejo_webhook_secret_file = "` + fjSec + `"
github_webhook_secret_file = "` + ghSec + `"
github_repro_enabled = true
github_repro_command = "/usr/local/bin/repro-github"
gitlab_webhook_secret_file = "` + glSec + `"
gitlab_repro_enabled = true
gitlab_repro_command = "/usr/local/bin/repro-gitlab"
generic_webhook_secret_file = "` + genSec + `"
generic_repro_enabled = true
generic_repro_command = "/usr/local/bin/repro-generic"
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	cfg, err := LoadDaemonConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadDaemonConfig: %v", err)
	}
	if cfg.GitHubWebhookSecretFile != ghSec || !cfg.GitHubReproEnabled || cfg.GitHubReproCommand != "/usr/local/bin/repro-github" {
		t.Fatalf("unexpected github config: %+v", cfg)
	}
	if cfg.GitLabWebhookSecretFile != glSec || !cfg.GitLabReproEnabled || cfg.GitLabReproCommand != "/usr/local/bin/repro-gitlab" {
		t.Fatalf("unexpected gitlab config: %+v", cfg)
	}
	if cfg.GenericWebhookSecretFile != genSec || !cfg.GenericReproEnabled || cfg.GenericReproCommand != "/usr/local/bin/repro-generic" {
		t.Fatalf("unexpected generic config: %+v", cfg)
	}

	wantOrder := []string{fjSec, ghSec, glSec, genSec}
	if got := cfg.InboundWebhookSecretFiles(); !slices.Equal(got, wantOrder) {
		t.Fatalf("InboundWebhookSecretFiles() = %v, want %v", got, wantOrder)
	}

	partial := &DaemonConfig{
		GitHubWebhookSecretFile:  " " + ghSec + " ",
		GenericWebhookSecretFile: genSec,
	}
	if got := partial.InboundWebhookSecretFiles(); !slices.Equal(got, []string{ghSec, genSec}) {
		t.Fatalf("partial InboundWebhookSecretFiles() = %v, want [%s %s]", got, ghSec, genSec)
	}
	var nilCfg *DaemonConfig
	if got := nilCfg.InboundWebhookSecretFiles(); got != nil {
		t.Fatalf("nil InboundWebhookSecretFiles() = %v, want nil", got)
	}
}

func TestPhase3InboundWebhookSecretFileValidation(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "run"))

	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`listen_addr = "127.0.0.1:8790"`+"\n"), 0o600); err != nil {
		t.Fatalf("write base config: %v", err)
	}
	baseCfg, err := LoadDaemonConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadDaemonConfig base: %v", err)
	}

	realFile := filepath.Join(tmp, "real.hmac")
	if err := os.WriteFile(realFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatalf("write realFile: %v", err)
	}
	symFile := filepath.Join(tmp, "sym.hmac")
	if err := os.Symlink(realFile, symFile); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	dirPath := filepath.Join(tmp, "dir.hmac")
	if err := os.MkdirAll(dirPath, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	homeSecretsDir := filepath.Join(tmp, "secrets")
	if err := os.MkdirAll(homeSecretsDir, 0o700); err != nil {
		t.Fatalf("mkdir home secrets: %v", err)
	}
	homeReal := filepath.Join(homeSecretsDir, "real.hmac")
	if err := os.WriteFile(homeReal, []byte("secret\n"), 0o600); err != nil {
		t.Fatalf("write homeReal: %v", err)
	}
	homeSym := filepath.Join(homeSecretsDir, "sym.hmac")
	if err := os.Symlink(homeReal, homeSym); err != nil {
		t.Fatalf("symlink homeSym: %v", err)
	}
	homeDirEntry := filepath.Join(homeSecretsDir, "dir.hmac")
	if err := os.MkdirAll(homeDirEntry, 0o700); err != nil {
		t.Fatalf("mkdir homeDirEntry: %v", err)
	}
	exactFile := filepath.Join(tmp, "exact.hmac")
	if err := os.WriteFile(exactFile, bytes.Repeat([]byte("k"), MaxWebhookSecretFileBytes), 0o600); err != nil {
		t.Fatalf("write exactFile: %v", err)
	}
	oversizedFile := filepath.Join(tmp, "oversized.hmac")
	if err := os.WriteFile(oversizedFile, bytes.Repeat([]byte("k"), MaxWebhookSecretFileBytes+1), 0o600); err != nil {
		t.Fatalf("write oversizedFile: %v", err)
	}
	homeExact := filepath.Join(homeSecretsDir, "exact.hmac")
	if err := os.WriteFile(homeExact, bytes.Repeat([]byte("k"), MaxWebhookSecretFileBytes), 0o600); err != nil {
		t.Fatalf("write homeExact: %v", err)
	}
	homeOversized := filepath.Join(homeSecretsDir, "oversized.hmac")
	if err := os.WriteFile(homeOversized, bytes.Repeat([]byte("k"), MaxWebhookSecretFileBytes+1), 0o600); err != nil {
		t.Fatalf("write homeOversized: %v", err)
	}

	setters := []struct {
		name string
		set  func(*DaemonConfig, string)
	}{
		{"forgejo", func(c *DaemonConfig, v string) { c.ForgejoWebhookSecretFile = v }},
		{"github", func(c *DaemonConfig, v string) { c.GitHubWebhookSecretFile = v }},
		{"gitlab", func(c *DaemonConfig, v string) { c.GitLabWebhookSecretFile = v }},
		{"generic", func(c *DaemonConfig, v string) { c.GenericWebhookSecretFile = v }},
	}

	badValues := []string{
		"   \t  ",
		" " + realFile,
		realFile + " ",
		"inline-secret-token",
		"sha256=deadbeef",
		"relative/secret.hmac",
		filepath.Join(tmp, "bad\nfile"),
		filepath.Join(tmp, "bad\x00file"),
		symFile,
		dirPath,
		"~/",
		"~/secrets/sym.hmac",
		"~/secrets/dir.hmac",
	}

	for _, s := range setters {
		for _, bad := range badValues {
			c := baseCfg
			s.set(&c, bad)
			if verr := ValidateDaemonConfig(&c); !errors.Is(verr, ErrInvalidConfig) {
				t.Fatalf("%s secret_file=%q: ValidateDaemonConfig = %v, want ErrInvalidConfig", s.name, bad, verr)
			}
		}
		// Boundary: oversized (> MaxWebhookSecretFileBytes) regular files must fail with ErrInvalidConfig.
		for _, oversized := range []string{oversizedFile, "~/secrets/oversized.hmac"} {
			c := baseCfg
			s.set(&c, oversized)
			verr := ValidateDaemonConfig(&c)
			if !errors.Is(verr, ErrInvalidConfig) || !strings.Contains(verr.Error(), "exceeds maximum size") {
				t.Fatalf("%s secret_file=%q: ValidateDaemonConfig = %v, want ErrInvalidConfig with size limit error", s.name, oversized, verr)
			}
		}
		// Valid paths: existing regular file (including exact MaxWebhookSecretFileBytes), non-existent absolute path,
		// existing ~/ regular file (including exact MaxWebhookSecretFileBytes), and non-existent ~/ path.
		for _, good := range []string{
			realFile,
			exactFile,
			filepath.Join(tmp, "future.hmac"),
			"~/secrets/real.hmac",
			"~/secrets/exact.hmac",
			"~/secrets/webhook.hmac",
		} {
			c := baseCfg
			s.set(&c, good)
			if verr := ValidateDaemonConfig(&c); verr != nil {
				t.Fatalf("%s secret_file=%q: unexpected error: %v", s.name, good, verr)
			}
		}
	}

	// InboundWebhookSecretFiles expands leading ~/ so Policy Broker and OS Sandbox protect the resolved file.
	tildeCfg := &DaemonConfig{
		ForgejoWebhookSecretFile: "~/secrets/real.hmac",
		GitHubWebhookSecretFile:  "~/secrets/webhook.hmac",
		GitLabWebhookSecretFile:  realFile,
	}
	wantExpanded := []string{
		filepath.Join(tmp, "secrets", "real.hmac"),
		filepath.Join(tmp, "secrets", "webhook.hmac"),
		realFile,
	}
	if got := tildeCfg.InboundWebhookSecretFiles(); !slices.Equal(got, wantExpanded) {
		t.Fatalf("tilde InboundWebhookSecretFiles() = %v, want %v", got, wantExpanded)
	}

	// Unresolvable HOME must fail closed on ~/ secret paths.
	t.Setenv("HOME", "")
	for _, s := range setters {
		c := baseCfg
		s.set(&c, "~/secrets/real.hmac")
		if verr := ValidateDaemonConfig(&c); !errors.Is(verr, ErrInvalidConfig) {
			t.Fatalf("%s secret_file with empty HOME: ValidateDaemonConfig = %v, want ErrInvalidConfig", s.name, verr)
		}
	}

	// Repro command validation for github, gitlab, generic.
	reproSetters := []struct {
		name string
		set  func(*DaemonConfig, string)
	}{
		{"github_repro_command", func(c *DaemonConfig, v string) { c.GitHubReproCommand = v }},
		{"gitlab_repro_command", func(c *DaemonConfig, v string) { c.GitLabReproCommand = v }},
		{"generic_repro_command", func(c *DaemonConfig, v string) { c.GenericReproCommand = v }},
	}
	for _, rs := range reproSetters {
		for _, bad := range []string{"   ", "\t", "echo\x00hi", "echo\nhi"} {
			c := baseCfg
			rs.set(&c, bad)
			if verr := ValidateDaemonConfig(&c); !errors.Is(verr, ErrInvalidConfig) {
				t.Fatalf("%s=%q: ValidateDaemonConfig = %v, want ErrInvalidConfig", rs.name, bad, verr)
			}
		}
	}
}

func TestPhase3PluginServerOverrideInboundWebhooks(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "run"))

	cfgDir := filepath.Join(tmp, "conf")
	pluginDir := filepath.Join(cfgDir, "plugins", "inbound-ext")
	if err := os.MkdirAll(filepath.Join(pluginDir, "secrets"), 0o700); err != nil {
		t.Fatalf("mkdir plugin secrets: %v", err)
	}
	for _, f := range []string{"gh.hmac", "gl.tok", "gen.hmac"} {
		if err := os.WriteFile(filepath.Join(pluginDir, "secrets", f), []byte("tok\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(`listen_addr = "127.0.0.1:8790"`+"\n"), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	pluginTOML := `
id = "inbound-ext"
version = "1.0.0"

[server_override]
github_webhook_secret_file = "${PLUGIN_DIR}/secrets/gh.hmac"
github_repro_enabled = true
github_repro_command = "${PLUGIN_DIR}/repro-gh.sh"
gitlab_webhook_secret_file = "${PLUGIN_DIR}/secrets/gl.tok"
gitlab_repro_enabled = false
gitlab_repro_command = "${PLUGIN_DIR}/repro-gl.sh"
generic_webhook_secret_file = "${PLUGIN_DIR}/secrets/gen.hmac"
generic_repro_enabled = true
generic_repro_command = "${PLUGIN_DIR}/repro-gen.sh"
`
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.toml"), []byte(pluginTOML), 0o600); err != nil {
		t.Fatalf("write plugin.toml: %v", err)
	}

	dcfg, err := ResolveDaemonConfigWithPlugins(cfgDir, nil)
	if err != nil {
		t.Fatalf("ResolveDaemonConfigWithPlugins: %v", err)
	}
	canonPlugin, err := filepath.EvalSymlinks(pluginDir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	if dcfg.GitHubWebhookSecretFile != filepath.Join(canonPlugin, "secrets", "gh.hmac") ||
		!dcfg.GitHubReproEnabled ||
		dcfg.GitHubReproCommand != filepath.Join(canonPlugin, "repro-gh.sh") {
		t.Fatalf("unexpected github plugin override: %+v", dcfg)
	}
	if dcfg.GitLabWebhookSecretFile != filepath.Join(canonPlugin, "secrets", "gl.tok") ||
		dcfg.GitLabReproEnabled ||
		dcfg.GitLabReproCommand != filepath.Join(canonPlugin, "repro-gl.sh") {
		t.Fatalf("unexpected gitlab plugin override: %+v", dcfg)
	}
	if dcfg.GenericWebhookSecretFile != filepath.Join(canonPlugin, "secrets", "gen.hmac") ||
		!dcfg.GenericReproEnabled ||
		dcfg.GenericReproCommand != filepath.Join(canonPlugin, "repro-gen.sh") {
		t.Fatalf("unexpected generic plugin override: %+v", dcfg)
	}
}
