package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDaemonConfigTrustedProxiesLoadAndValidation(t *testing.T) {
	isolateXDGEnv(t)

	t.Run("positive_valid_ips_and_cidrs", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "config.toml")
		rawTOML := `
listen_addr = "127.0.0.1:8790"
trusted_proxies = ["192.0.2.1", "10.0.0.0/8", "198.51.100.0/24", "::1", "2001:db8::1", "2001:db8::/32", "::ffff:10.0.0.0/104"]
`
		if err := os.WriteFile(cfgPath, []byte(rawTOML), 0o600); err != nil {
			t.Fatalf("write config.toml: %v", err)
		}
		cfg, err := LoadDaemonConfig(cfgPath)
		if err != nil {
			t.Fatalf("LoadDaemonConfig valid trusted_proxies: %v", err)
		}
		want := []string{"192.0.2.1", "10.0.0.0/8", "198.51.100.0/24", "::1", "2001:db8::1", "2001:db8::/32", "::ffff:10.0.0.0/104"}
		if !reflect.DeepEqual(cfg.TrustedProxies, want) {
			t.Fatalf("TrustedProxies = %v, want %v", cfg.TrustedProxies, want)
		}
	})

	t.Run("omitted_defaults_to_loopback_cidrs", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("listen_addr = \"127.0.0.1:8790\"\n"), 0o600); err != nil {
			t.Fatalf("write config.toml: %v", err)
		}
		cfg, err := LoadDaemonConfig(cfgPath)
		if err != nil {
			t.Fatalf("LoadDaemonConfig omitted trusted_proxies: %v", err)
		}
		want := []string{"127.0.0.0/8", "::1/128"}
		if !reflect.DeepEqual(cfg.TrustedProxies, want) {
			t.Fatalf("TrustedProxies (omitted) = %#v, want %#v", cfg.TrustedProxies, want)
		}
	})

	t.Run("explicit_empty_slice_trusts_no_proxies", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "config.toml")
		rawTOML := "listen_addr = \"127.0.0.1:8790\"\ntrusted_proxies = []\n"
		if err := os.WriteFile(cfgPath, []byte(rawTOML), 0o600); err != nil {
			t.Fatalf("write config.toml: %v", err)
		}
		cfg, err := LoadDaemonConfig(cfgPath)
		if err != nil {
			t.Fatalf("LoadDaemonConfig explicit empty trusted_proxies: %v", err)
		}
		if cfg.TrustedProxies == nil {
			t.Fatal("TrustedProxies (explicit []) = nil, want non-nil empty slice []string{}")
		}
		if len(cfg.TrustedProxies) != 0 {
			t.Fatalf("TrustedProxies (explicit []) = %#v, want empty slice", cfg.TrustedProxies)
		}
	})

	t.Run("negative_invalid_entries", func(t *testing.T) {
		cases := []struct {
			name  string
			entry string
		}{
			{"empty", ""},
			{"leading_space", " 192.0.2.1"},
			{"trailing_space", "192.0.2.1 "},
			{"hostname", "proxy.example.test"},
			{"bad_ipv4", "999.0.0.1"},
			{"bad_ipv4_cidr", "192.0.2.0/33"},
			{"bad_ipv6_cidr", "2001:db8::/129"},
			{"ipv6_zone", "fe80::1%eth0"},
			{"ipv4_mapped_cidr_lt_96", "::ffff:10.0.0.0/64"},
			{"ipv4_mapped_cidr_95", "::ffff:10.0.0.0/95"},
			{"control_char", "192.0.2.1\n"},
			{"slash_only", "/24"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				d, _, _ := minimalValidBundle(t)
				d.TrustedProxies = []string{tc.entry}
				err := ValidateDaemonConfig(&d)
				if !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("ValidateDaemonConfig(trusted_proxies=%q) err = %v, want ErrInvalidConfig", tc.entry, err)
				}
				if !strings.Contains(err.Error(), "trusted_proxies") {
					t.Fatalf("err = %q, want mention of trusted_proxies", err.Error())
				}
			})
		}
	})
}

func TestValidateNonLoopbackAuthAndDaemonFailClosed(t *testing.T) {
	isolateXDGEnv(t)

	tmp := t.TempDir()
	regToken := filepath.Join(tmp, "auth.token")
	if err := os.WriteFile(regToken, []byte("secret-token\n"), 0o600); err != nil {
		t.Fatalf("write auth token file: %v", err)
	}
	symToken := filepath.Join(tmp, "auth-symlink.token")
	if err := os.Symlink(regToken, symToken); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	danglingSym := filepath.Join(tmp, "auth-dangling.token")
	if err := os.Symlink(filepath.Join(tmp, "does-not-exist"), danglingSym); err != nil {
		t.Fatalf("create dangling symlink: %v", err)
	}
	dirToken := filepath.Join(tmp, "token-dir")
	if err := os.Mkdir(dirToken, 0o700); err != nil {
		t.Fatalf("mkdir token-dir: %v", err)
	}
	missingToken := filepath.Join(tmp, "future-auth.token")

	t.Run("positive_loopback_allows_empty_auth_and_origins", func(t *testing.T) {
		for _, addr := range []string{
			"",
			"127.0.0.1:8790",
			"[::1]:8790",
			"localhost:8790",
			"LOCALHOST:8790",
			"127.0.0.1",
			"::1",
			"[::1]",
		} {
			if err := ValidateNonLoopbackAuth(addr, "", nil); err != nil {
				t.Fatalf("ValidateNonLoopbackAuth(%q, empty) = %v, want nil", addr, err)
			}
		}
	})

	t.Run("positive_non_loopback_with_regular_token_and_origins", func(t *testing.T) {
		origins := []string{"https://console.example.test", "http://192.0.2.20:8790"}
		for _, addr := range []string{
			"0.0.0.0:8790",
			"[::]:8790",
			":8790",
			"192.0.2.10:8790",
			"10.0.0.1:8790",
		} {
			if err := ValidateNonLoopbackAuth(addr, regToken, origins); err != nil {
				t.Fatalf("ValidateNonLoopbackAuth(%q, regular) = %v, want nil", addr, err)
			}
			// Not-yet-created token path is permitted until runtime provisioning.
			if err := ValidateNonLoopbackAuth(addr, missingToken, origins); err != nil {
				t.Fatalf("ValidateNonLoopbackAuth(%q, missing) = %v, want nil", addr, err)
			}
		}
	})

	t.Run("negative_non_loopback_fail_closed", func(t *testing.T) {
		cases := []struct {
			name    string
			addr    string
			token   string
			origins []string
			wantSub string
		}{
			{"missing_token", "0.0.0.0:8790", "", []string{"https://console.example.test"}, "auth_token_file"},
			{"missing_origins", "0.0.0.0:8790", regToken, nil, "allowed_origins"},
			{"wildcard_port_only", ":8790", "", nil, "auth_token_file"},
			{"ipv6_any_missing_origins", "[::]:8790", regToken, []string{}, "allowed_origins"},
			{"rfc5737_missing_token", "192.0.2.10:8790", "", []string{"https://console.example.test"}, "auth_token_file"},
			{"rfc1918_missing_origins", "10.0.0.1:8790", regToken, nil, "allowed_origins"},
			{"wildcard_origin_rejected", "192.0.2.10:8790", regToken, []string{"*"}, "allowed_origins"},
			{"blank_origin_rejected", "192.0.2.10:8790", regToken, []string{""}, "allowed_origins"},
			{"whitespace_token", "192.0.2.10:8790", "   ", []string{"https://console.example.test"}, "auth_token_file"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := ValidateNonLoopbackAuth(tc.addr, tc.token, tc.origins)
				if !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("ValidateNonLoopbackAuth(%q) err = %v, want ErrInvalidConfig", tc.addr, err)
				}
				if !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantSub)
				}
			})
		}
	})

	t.Run("negative_lstat_rejects_symlinks_and_directories", func(t *testing.T) {
		origins := []string{"https://console.example.test"}
		for _, addr := range []string{"127.0.0.1:8790", "192.0.2.10:8790"} {
			for _, tc := range []struct {
				name    string
				path    string
				wantSub string
			}{
				{"symlink", symToken, "symlink"},
				{"dangling_symlink", danglingSym, "symlink"},
				{"directory", dirToken, "regular file"},
			} {
				t.Run(addr+"/"+tc.name, func(t *testing.T) {
					err := ValidateNonLoopbackAuth(addr, tc.path, origins)
					if !errors.Is(err, ErrInvalidConfig) {
						t.Fatalf("err = %v, want ErrInvalidConfig", err)
					}
					if !strings.Contains(err.Error(), tc.wantSub) {
						t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantSub)
					}
				})
			}
		}
	})

	t.Run("daemon_config_load_integrates_non_loopback_validation", func(t *testing.T) {
		badPath := filepath.Join(tmp, "bad-nonloopback.toml")
		if err := os.WriteFile(badPath, []byte(`listen_addr = "192.0.2.10:8790"`+"\n"), 0o600); err != nil {
			t.Fatalf("write bad config: %v", err)
		}
		if _, err := LoadDaemonConfig(badPath); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("LoadDaemonConfig non-loopback without auth err = %v, want ErrInvalidConfig", err)
		}

		goodPath := filepath.Join(tmp, "good-nonloopback.toml")
		goodTOML := `
listen_addr = "192.0.2.10:8790"
auth_token_file = ` + `"` + filepath.ToSlash(regToken) + `"` + `
allowed_origins = ["https://console.example.test"]
trusted_proxies = ["10.0.0.1", "192.0.2.0/24"]
`
		if err := os.WriteFile(goodPath, []byte(goodTOML), 0o600); err != nil {
			t.Fatalf("write good config: %v", err)
		}
		cfg, err := LoadDaemonConfig(goodPath)
		if err != nil {
			t.Fatalf("LoadDaemonConfig valid non-loopback: %v", err)
		}
		if cfg.ListenAddr != "192.0.2.10:8790" || len(cfg.TrustedProxies) != 2 {
			t.Fatalf("unexpected loaded cfg: listen=%q proxies=%v", cfg.ListenAddr, cfg.TrustedProxies)
		}
	})
}

func TestProjectConfigAndRepoConfigLSPAndWorktreeInclude(t *testing.T) {
	isolateXDGEnv(t)
	tmp := t.TempDir()

	t.Run("positive_load_both_project_config_and_repo_config", func(t *testing.T) {
		daemonPath := filepath.Join(tmp, "daemon-projects.toml")
		daemonTOML := `
listen_addr = "127.0.0.1:8790"

[[projects]]
id = "demo"
monogram = "DM"
category_glyph = "app"
display_name = "Demo Project"
root_path = "/srv/repos/demo"
accent_token = "blue"
worktree_include = [".env.local", "config/**/*.toml", "assets/*.bin"]

[projects.lsp.gopls]
command = ["gopls", "serve"]
extensions = [".go"]
idle_timeout_s = 300
diag_timeout_ms = 2500

[projects.lsp.ts]
command = ["typescript-language-server", "--stdio"]
extensions = [".ts", ".d.ts"]
idle_timeout_s = 0
diag_timeout_ms = 0
`
		if err := os.WriteFile(daemonPath, []byte(daemonTOML), 0o600); err != nil {
			t.Fatalf("write daemon-projects.toml: %v", err)
		}
		dcfg, err := LoadDaemonConfig(daemonPath)
		if err != nil {
			t.Fatalf("LoadDaemonConfig with project LSP/worktree_include: %v", err)
		}
		if len(dcfg.Projects) != 1 {
			t.Fatalf("len(Projects) = %d, want 1", len(dcfg.Projects))
		}
		proj := dcfg.Projects[0]
		wantInclude := []string{".env.local", "config/**/*.toml", "assets/*.bin"}
		if !reflect.DeepEqual(proj.WorktreeInclude, wantInclude) {
			t.Fatalf("ProjectConfig.WorktreeInclude = %v, want %v", proj.WorktreeInclude, wantInclude)
		}
		gopls := proj.LSP["gopls"]
		if !reflect.DeepEqual(gopls.Command, []string{"gopls", "serve"}) || !reflect.DeepEqual(gopls.Extensions, []string{".go"}) || gopls.IdleTimeoutS != 300 || gopls.DiagTimeoutMS != 2500 {
			t.Fatalf("unexpected ProjectConfig.LSP[gopls]: %+v", gopls)
		}

		repoPath := filepath.Join(tmp, "project.toml")
		repoTOML := `
worktree_include = [".env.local", "config/**/*.toml"]

[lsp.gopls]
command = ["gopls"]
extensions = [".go"]
idle_timeout_s = 120
diag_timeout_ms = 1500
`
		if err := os.WriteFile(repoPath, []byte(repoTOML), 0o600); err != nil {
			t.Fatalf("write project.toml: %v", err)
		}
		rcfg, err := LoadProjectRepoConfig(repoPath)
		if err != nil {
			t.Fatalf("LoadProjectRepoConfig with LSP/worktree_include: %v", err)
		}
		if !reflect.DeepEqual(rcfg.WorktreeInclude, []string{".env.local", "config/**/*.toml"}) {
			t.Fatalf("ProjectRepoConfig.WorktreeInclude = %v", rcfg.WorktreeInclude)
		}
		if !reflect.DeepEqual(rcfg.LSP["gopls"].Command, []string{"gopls"}) || rcfg.LSP["gopls"].IdleTimeoutS != 120 || rcfg.LSP["gopls"].DiagTimeoutMS != 1500 {
			t.Fatalf("unexpected ProjectRepoConfig.LSP[gopls]: %+v", rcfg.LSP["gopls"])
		}
	})

	t.Run("negative_invalid_lsp_rejected_on_both_paths", func(t *testing.T) {
		cases := []struct {
			name string
			lsp  map[string]LSPServerConfig
		}{
			{"empty_command", map[string]LSPServerConfig{"gopls": {Extensions: []string{".go"}}}},
			{"blank_command0", map[string]LSPServerConfig{"gopls": {Command: []string{"  "}, Extensions: []string{".go"}}}},
			{"control_char_arg", map[string]LSPServerConfig{"gopls": {Command: []string{"gopls", "bad\x00arg"}, Extensions: []string{".go"}}}},
			{"empty_extensions", map[string]LSPServerConfig{"gopls": {Command: []string{"gopls"}}}},
			{"missing_dot_ext", map[string]LSPServerConfig{"gopls": {Command: []string{"gopls"}, Extensions: []string{"go"}}}},
			{"dot_only_ext", map[string]LSPServerConfig{"gopls": {Command: []string{"gopls"}, Extensions: []string{"."}}}},
			{"trailing_dot_ext", map[string]LSPServerConfig{"gopls": {Command: []string{"gopls"}, Extensions: []string{".go."}}}},
			{"double_dot_ext", map[string]LSPServerConfig{"gopls": {Command: []string{"gopls"}, Extensions: []string{"..go"}}}},
			{"slash_in_ext", map[string]LSPServerConfig{"gopls": {Command: []string{"gopls"}, Extensions: []string{".go/x"}}}},
			{"glob_in_ext", map[string]LSPServerConfig{"gopls": {Command: []string{"gopls"}, Extensions: []string{".*"}}}},
			{"negative_idle_timeout", map[string]LSPServerConfig{"gopls": {Command: []string{"gopls"}, Extensions: []string{".go"}, IdleTimeoutS: -1}}},
			{"negative_diag_timeout", map[string]LSPServerConfig{"gopls": {Command: []string{"gopls"}, Extensions: []string{".go"}, DiagTimeoutMS: -1}}},
			{"blank_server_key", map[string]LSPServerConfig{" ": {Command: []string{"gopls"}, Extensions: []string{".go"}}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				d, _, _ := minimalValidBundle(t)
				d.Projects = []ProjectConfig{{
					ID:            "p1",
					Monogram:      "P1",
					CategoryGlyph: "app",
					DisplayName:   "P1",
					RootPath:      "/srv/p1",
					AccentToken:   "blue",
					LSP:           tc.lsp,
				}}
				// Use valid monogram matching ^[A-Z]{2,3}$.
				d.Projects[0].Monogram = "PA"
				if err := ValidateDaemonConfig(&d); !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("ValidateDaemonConfig(%s) err = %v, want ErrInvalidConfig", tc.name, err)
				}
				rc := ProjectRepoConfig{LSP: tc.lsp}
				if err := ValidateProjectRepoConfig(&rc); !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("ValidateProjectRepoConfig(%s) err = %v, want ErrInvalidConfig", tc.name, err)
				}
			})
		}
	})

	t.Run("negative_invalid_worktree_include_rejected_on_both_paths", func(t *testing.T) {
		badPatterns := []struct {
			name string
			pat  string
		}{
			{"empty", ""},
			{"leading_space", " .env"},
			{"absolute_path", "/etc/passwd"},
			{"tilde_path", "~/secret"},
			{"parent_escape", "../outside"},
			{"nested_parent_escape", "a/../../outside"},
			{"repo_root_dot", "."},
			{"backslash", `dir\file`},
			{"invalid_glob", "[unclosed"},
			{"control_char", ".env\x00"},
		}
		for _, tc := range badPatterns {
			t.Run(tc.name, func(t *testing.T) {
				d, _, _ := minimalValidBundle(t)
				d.Projects = []ProjectConfig{{
					ID:              "p1",
					Monogram:        "PA",
					CategoryGlyph:   "app",
					DisplayName:     "P1",
					RootPath:        "/srv/p1",
					AccentToken:     "blue",
					WorktreeInclude: []string{tc.pat},
				}}
				if err := ValidateDaemonConfig(&d); !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("ValidateDaemonConfig(worktree_include=%q) err = %v, want ErrInvalidConfig", tc.pat, err)
				}
				rc := ProjectRepoConfig{WorktreeInclude: []string{tc.pat}}
				if err := ValidateProjectRepoConfig(&rc); !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("ValidateProjectRepoConfig(worktree_include=%q) err = %v, want ErrInvalidConfig", tc.pat, err)
				}
			})
		}
	})
}

func TestModelBehaviorProfileLazyMCPSchemasInheritanceAndExample(t *testing.T) {
	isolateXDGEnv(t)
	d, e, r := minimalValidBundle(t)

	rawBase := baseRawProfile("base")
	lazyTrue := true
	lazyFalse := false
	rawBase.LazyMCPSchemas = &lazyTrue

	rawChild := RawModelBehaviorProfile{
		ProfileID: strPtr("child-inherit"),
		Inherits:  strPtr("base"),
	}
	rawGrand := RawModelBehaviorProfile{
		ProfileID:      strPtr("grand-disable"),
		Inherits:       strPtr("child-inherit"),
		LazyMCPSchemas: &lazyFalse,
	}
	rawDefault := baseRawProfile("default-off")

	resolved, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{rawBase, rawChild, rawGrand, rawDefault})
	if err != nil {
		t.Fatalf("ResolveAndValidateAll: %v", err)
	}
	if !resolved["base"].LazyMCPSchemas {
		t.Fatalf("base.LazyMCPSchemas = false, want true")
	}
	if !resolved["child-inherit"].LazyMCPSchemas {
		t.Fatalf("child-inherit.LazyMCPSchemas = false, want inherited true")
	}
	if resolved["grand-disable"].LazyMCPSchemas {
		t.Fatalf("grand-disable.LazyMCPSchemas = true, want explicit false override")
	}
	if resolved["default-off"].LazyMCPSchemas {
		t.Fatalf("default-off.LazyMCPSchemas = true, want default false")
	}

	// Verify examples/models/local-small.toml decodes strictly with lazy_mcp_schemas = true.
	examplePath := filepath.Join("..", "..", "examples", "models", "local-small.toml")
	rawExample, err := LoadRawProfile(examplePath)
	if err != nil {
		t.Fatalf("LoadRawProfile(%s): %v", examplePath, err)
	}
	if rawExample.LazyMCPSchemas == nil || !*rawExample.LazyMCPSchemas {
		t.Fatalf("local-small.toml raw LazyMCPSchemas = %v, want true", rawExample.LazyMCPSchemas)
	}
	resolvedEx, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{rawBase, rawExample})
	if err != nil {
		t.Fatalf("ResolveAndValidateAll with local-small.toml: %v", err)
	}
	if !resolvedEx["local-small"].LazyMCPSchemas {
		t.Fatalf("resolved local-small.LazyMCPSchemas = false, want true")
	}
}
