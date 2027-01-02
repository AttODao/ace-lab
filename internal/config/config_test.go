package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func isolateXDGEnv(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	runDir := filepath.Join(base, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatalf("mkdir runDir: %v", err)
	}
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "data"))
	t.Setenv("XDG_RUNTIME_DIR", runDir)
	return base
}

func writeTempFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }

func TestLoadValidExamplesDefaultsAndCompleteSubSchemas(t *testing.T) {
	base := isolateXDGEnv(t)
	examplesDir := filepath.Join(repoRootDir(t), "examples")

	bundle, err := LoadConfigBundle(examplesDir)
	if err != nil {
		t.Fatalf("LoadConfigBundle(examples): %v", err)
	}
	for _, role := range AllRequiredRoles {
		binding, ok := bundle.Routing.Roles[role]
		if !ok {
			t.Fatalf("missing required role %q", role)
		}
		if _, ok := bundle.Engines.Engines[binding.Engine]; !ok {
			t.Fatalf("role %q engine %q not found", role, binding.Engine)
		}
		if _, ok := bundle.Profiles[binding.BehaviorProfile]; !ok {
			t.Fatalf("role %q profile %q not found", role, binding.BehaviorProfile)
		}
	}
	if len(bundle.Profiles) != 5 {
		t.Fatalf("loaded %d example profiles, want 5", len(bundle.Profiles))
	}

	// Minimal config.toml verifies exact default values from test-plan.md §2.1.
	minPath := writeTempFile(t, base, "min-config.toml", "")
	defCfg, err := LoadDaemonConfig(minPath)
	if err != nil {
		t.Fatalf("LoadDaemonConfig minimal: %v", err)
	}
	if defCfg.ListenAddr != "127.0.0.1:8790" {
		t.Fatalf("ListenAddr = %q, want 127.0.0.1:8790", defCfg.ListenAddr)
	}
	if defCfg.MaxWarmWorkers != 3 || defCfg.IdleTTLSec != 600 || defCfg.GraceSeconds != 30 {
		t.Fatalf("worker defaults mismatch: max=%d idle=%d grace=%d", defCfg.MaxWarmWorkers, defCfg.IdleTTLSec, defCfg.GraceSeconds)
	}
	if defCfg.Execution.LightConcurrency != 4 || defCfg.Execution.HeavyConcurrency != 1 ||
		defCfg.Execution.QueueWaitTimeoutS != 60 || defCfg.Execution.SyncExecTimeoutS != 180 ||
		defCfg.Execution.ActivityTimeoutS != 0 || defCfg.Execution.OffloadCommand != "offload run" ||
		defCfg.Execution.OffloadLeaseTTLSec != 120 || defCfg.Execution.OffloadWoLGraceSec != 600 {
		t.Fatalf("execution defaults mismatch: %+v", defCfg.Execution)
	}
	if !slices.Equal(defCfg.Approvals.DenyGlobs, DefaultDenyGlobs) {
		t.Fatalf("default approvals.deny = %v, want %v", defCfg.Approvals.DenyGlobs, DefaultDenyGlobs)
	}
	wantDataDir := filepath.Join(base, "data", "ace-lab")
	if defCfg.DataDir != wantDataDir {
		t.Fatalf("DataDir = %q, want %q", defCfg.DataDir, wantDataDir)
	}
	if defCfg.RuntimeDir != filepath.Join(base, "run", "ace-lab") {
		t.Fatalf("RuntimeDir = %q", defCfg.RuntimeDir)
	}

	// Fully populated config round-trip including explicit false booleans.
	fullPath := writeTempFile(t, base, "full-config.toml", `
listen_addr = "127.0.0.1:9000"
compat_status_listen = "127.0.0.1:9119"
max_warm_workers = 5
idle_ttl_sec = 300
grace_seconds = 20
stale_terms = ["old-term"]
grandfathered_skills = ["legacy-skill"]

[approvals]
deny = ["/secret/**"]
readonly_store_paths = ["/nix/store"]

[[approvals.allow_probe_commands]]
binary = "ip"
allowed_subcommands = ["addr", "route"]
denied_flags = ["-f"]

[execution]
light_concurrency = 6
heavy_concurrency = 2
queue_wait_timeout_s = 30
sync_exec_timeout_s = 90
activity_timeout_s = 120
offload_broker_url = "http://127.0.0.1:8781"
offload_command = "custom-offload run"
offload_lease_ttl_s = 60
offload_wol_grace_s = 120

[quota]
mode = "command"
min_remaining_ratio = 0.1
warn_remaining_ratio = 0.4
daily_token_limit = 100000
monthly_token_limit = 3000000
daily_cost_usd_limit = 5.5
monthly_cost_usd_limit = 100.0
circuit_breaker_429_s = 60
probe_command = ["my-quota", "--json"]
probe_timeout_s = 15
probe_cache_ttl_s = 45

[quota.group_map]
"Group A" = "bucket:a"

[quota.bucket_model_globs]
"bucket:a" = ["*model-a*"]

[ship]
policy = "pr_review"
pr_command = ["gh", "pr", "create"]
merge_command = ["gh", "pr", "merge"]
post_ship_hook = ["./scripts/post.sh"]
self_host_handoff_projects = ["self"]
checkpoint_max_turns = 10
checkpoint_retention_days = 14

[notifications]
desktop_enabled = true
desktop_command = "notify-send"
webpush_vapid_public_key = "pub"
webpush_vapid_private_key_file = "/tmp/vapid.key"
webpush_subject = "mailto:ops@example.com"

[[notifications.webhooks]]
name = "alerts"
url = "https://example.com/hook"
hmac_secret_file = "/tmp/hmac"
upsert_capable = false
timeout_s = 7

[[middleware]]
id = "bridge-http"
kind = "http_json"
endpoint = "http://127.0.0.1:8080/transform"
stage = "pre_prompt"
timeout_s = 12
fail_open = false

[[middleware]]
id = "bridge-stdio"
kind = "command_stdio"
command = ["cat"]

[[projects]]
id = "self"
monogram = "SLF"
category_glyph = "os"
display_name = "self-proj"
root_path = "/srv/self"
capability_tags = ["go"]
accent_token = "green"
pinned_rank = 1
`)
	fullCfg, err := LoadDaemonConfig(fullPath)
	if err != nil {
		t.Fatalf("LoadDaemonConfig full: %v", err)
	}
	if fullCfg.Quota.Mode != "command" || fullCfg.Quota.MinRemainingRatio != 0.1 || fullCfg.Quota.WarnRemainingRatio != 0.4 {
		t.Fatalf("quota round-trip mismatch: %+v", fullCfg.Quota)
	}
	if fullCfg.Ship.Policy != "pr_review" || fullCfg.Ship.CheckpointMaxTurns != 10 || fullCfg.Ship.CheckpointRetentionDays != 14 {
		t.Fatalf("ship round-trip mismatch: %+v", fullCfg.Ship)
	}
	if len(fullCfg.Notifications.Webhooks) != 1 || fullCfg.Notifications.Webhooks[0].UpsertCapable {
		t.Fatalf("expected explicit webhook upsert_capable=false, got %+v", fullCfg.Notifications.Webhooks)
	}
	if len(fullCfg.Middleware) != 2 || fullCfg.Middleware[0].FailOpen || !fullCfg.Middleware[1].FailOpen || fullCfg.Middleware[1].Stage != "both" || fullCfg.Middleware[1].TimeoutS != 15 {
		t.Fatalf("middleware round-trip mismatch: %+v", fullCfg.Middleware)
	}
	if fullCfg.Approvals.AllowProbeCommands[0].Binary != "ip" {
		t.Fatalf("allow_probe_commands mismatch: %+v", fullCfg.Approvals.AllowProbeCommands)
	}
}

func TestRejectUnknownTOMLKeysViaUndecoded(t *testing.T) {
	dir := isolateXDGEnv(t)
	cases := []struct {
		name    string
		content string
		wantKey string
		load    func(string) error
	}{
		{
			name:    "config top-level typo",
			content: "listen_adrr = \"127.0.0.1:8790\"\n",
			wantKey: "listen_adrr",
			load:    func(p string) error { _, err := LoadDaemonConfig(p); return err },
		},
		{
			name:    "quota typo",
			content: "[quota]\nmax_ratio = 1.0\n",
			wantKey: "quota.max_ratio",
			load:    func(p string) error { _, err := LoadDaemonConfig(p); return err },
		},
		{
			name:    "ship typo",
			content: "[ship]\nauto_tag = true\n",
			wantKey: "ship.auto_tag",
			load:    func(p string) error { _, err := LoadDaemonConfig(p); return err },
		},
		{
			name:    "notifications typo",
			content: "[notifications]\nslack_webhook = \"https://example.com\"\n",
			wantKey: "notifications.slack_webhook",
			load:    func(p string) error { _, err := LoadDaemonConfig(p); return err },
		},
		{
			name:    "middleware typo",
			content: "[[middleware]]\nid = \"m\"\nkind = \"http_json\"\nendpoint = \"http://127.0.0.1:1\"\nretry = 2\n",
			wantKey: "middleware.retry",
			load:    func(p string) error { _, err := LoadDaemonConfig(p); return err },
		},
		{
			name:    "execution typo",
			content: "[execution]\nworkers = 4\n",
			wantKey: "execution.workers",
			load:    func(p string) error { _, err := LoadDaemonConfig(p); return err },
		},
		{
			name:    "learning typo",
			content: "[learning]\nauto_adjudication = true\n",
			wantKey: "learning.auto_adjudication",
			load:    func(p string) error { _, err := LoadDaemonConfig(p); return err },
		},
		{
			name:    "engines typo",
			content: "[engines.e1]\ncommand = \"acp\"\nfast_mode = true\n",
			wantKey: "engines.e1.fast_mode",
			load:    func(p string) error { _, err := LoadEnginesConfig(p); return err },
		},
		{
			name:    "routing typo",
			content: "disallowed_models = []\n",
			wantKey: "disallowed_models",
			load:    func(p string) error { _, err := LoadRoutingConfig(p); return err },
		},
		{
			name:    "model typo",
			content: "profile_id = \"p\"\n[edit_strategy]\nmax_single_edit_line = 50\n",
			wantKey: "edit_strategy.max_single_edit_line",
			load:    func(p string) error { _, err := LoadRawProfile(p); return err },
		},
		{
			name:    "project toml typo",
			content: "[[visual_checks]]\nname = \"v\"\nmax_diff = 0.1\n",
			wantKey: "visual_checks.max_diff",
			load:    func(p string) error { _, err := LoadProjectRepoConfig(p); return err },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTempFile(t, dir, strings.ReplaceAll(tc.name, " ", "_")+".toml", tc.content)
			err := tc.load(p)
			if !errors.Is(err, ErrUnknownTOMLKeys) {
				t.Fatalf("err = %v, want ErrUnknownTOMLKeys", err)
			}
			if !strings.Contains(err.Error(), tc.wantKey) {
				t.Fatalf("err = %q, missing offending key %q", err.Error(), tc.wantKey)
			}
		})
	}
}

func minimalValidBundle(t *testing.T) (DaemonConfig, EnginesConfig, RoutingConfig) {
	t.Helper()
	isolateXDGEnv(t)
	d := DaemonConfig{
		ListenAddr:     "127.0.0.1:8790",
		MaxWarmWorkers: 3,
		IdleTTLSec:     600,
		GraceSeconds:   30,
		Execution: ExecutionConfig{
			LightConcurrency:   4,
			HeavyConcurrency:   1,
			QueueWaitTimeoutS:  60,
			SyncExecTimeoutS:   180,
			ActivityTimeoutS:   180,
			OffloadCommand:     "offload run",
			OffloadLeaseTTLSec: 120,
			OffloadWoLGraceSec: 600,
		},
		Quota: QuotaConfig{
			Mode:               "budget_rate",
			MinRemainingRatio:  0.05,
			WarnRemainingRatio: 0.30,
			CircuitBreaker429S: 120,
			ProbeTimeoutS:      10,
			ProbeCacheTTLS:     30,
		},
		Ship: ShipConfig{
			Policy:                  "local_commit",
			CheckpointMaxTurns:      20,
			CheckpointRetentionDays: 7,
		},
		Middleware: []MiddlewareSpec{
			{ID: "bridge-mw", Kind: "command_stdio", Command: []string{"cat"}, Stage: "both", TimeoutS: 10, FailOpen: true},
		},
	}
	e := EnginesConfig{
		Engines: map[string]EngineSpec{
			"eng": {Command: "acp"},
		},
	}
	r := RoutingConfig{
		Roles: map[RoleID]RoleBinding{
			RoleArchitect:   {Engine: "eng", Model: "m1", BehaviorProfile: "base"},
			RoleImplementer: {Engine: "eng", Model: "m1", BehaviorProfile: "base"},
			RoleReviewer:    {Engine: "eng", Model: "m1", BehaviorProfile: "base"},
			RoleFast:        {Engine: "eng", Model: "m1", BehaviorProfile: "base"},
		},
	}
	return d, e, r
}

func baseRawProfile(id string) RawModelBehaviorProfile {
	return RawModelBehaviorProfile{
		ProfileID:     strPtr(id),
		MatchPatterns: &[]string{"*parent*"},
		PromptOverlay: rawPromptOverlayConfig{
			StaticPrefixAddendum: strPtr("Base prefix."),
			DynamicTailReanchor:  strPtr("<reanchor>{worktree_path}</reanchor>"),
		},
		EditStrategy: rawEditStrategyConfig{
			Mode:                   strPtr("fuzzy_4stage"),
			MaxSingleEditLines:     intPtr(200),
			BlockShellFileMutation: func() *bool { b := true; return &b }(),
		},
		ToolPreset: rawToolPresetConfig{
			Preset:             strPtr("standard"),
			ToolOutputMaxLines: intPtr(200),
		},
		ContextPolicy: rawContextPolicyConfig{
			PruneAfterTurns:     intPtr(6),
			HandoffThresholdPct: intPtr(70),
			MaxActiveSkills:     intPtr(3),
		},
		EnginePassthrough: rawEnginePassthroughConfig{
			ReasoningTraceMode: strPtr("preserve_all"),
			CacheHintMode:      strPtr("implicit_prefix"),
		},
		WorkflowPolicy: rawWorkflowPolicyConfig{
			RequirePlanAboveFiles:    intPtr(3),
			MaxSameErrorBeforeReplan: intPtr(2),
			ReviewStrictness:         strPtr("standard"),
			Middleware:               &[]string{"bridge-mw"},
		},
	}
}

func TestProfileInheritsResolutionArraysAndExplicitEmptyClear(t *testing.T) {
	dir := t.TempDir()
	d, e, r := minimalValidBundle(t)

	// Load raw profiles from actual TOML files to verify BurntSushi/toml slice distinction.
	basePath := writeTempFile(t, dir, "base.toml", `
profile_id = "base"
match_patterns = ["*parent*"]

[prompt_overlay]
static_prefix_addendum = "Line base."
dynamic_tail_reanchor = "Reanchor {worktree_path}"

[edit_strategy]
mode = "fuzzy_4stage"
max_single_edit_lines = 200
block_shell_file_mutation = true

[tool_preset]
preset = "standard"
tool_output_max_lines = 200

[context_policy]
prune_after_turns = 6
handoff_threshold_pct = 75
max_active_skills = 3

[engine_passthrough]
reasoning_trace_mode = "preserve_all"
cache_hint_mode = "implicit_prefix"

[workflow_policy]
require_plan_above_files = 3
max_same_error_before_replan = 2
review_strictness = "standard"
middleware = ["bridge-mw"]
`)
	childPath := writeTempFile(t, dir, "child.toml", `
profile_id = "child"
inherits = "base"

[prompt_overlay]
static_prefix_addendum = "Line child."

[context_policy]
handoff_threshold_pct = 65
`)
	grandPath := writeTempFile(t, dir, "grand.toml", `
profile_id = "grand"
inherits = "child"

[prompt_overlay]
dynamic_tail_reanchor = ""

[edit_strategy]
mode = "read_only"
max_single_edit_lines = 123

[workflow_policy]
middleware = []
`)

	rawBase, err := LoadRawProfile(basePath)
	if err != nil {
		t.Fatalf("LoadRawProfile base: %v", err)
	}
	rawChild, err := LoadRawProfile(childPath)
	if err != nil {
		t.Fatalf("LoadRawProfile child: %v", err)
	}
	rawGrand, err := LoadRawProfile(grandPath)
	if err != nil {
		t.Fatalf("LoadRawProfile grand: %v", err)
	}

	resolved, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{rawBase, rawChild, rawGrand})
	if err != nil {
		t.Fatalf("ResolveAndValidateAll: %v", err)
	}

	child := resolved["child"]
	if child.PromptOverlay.StaticPrefixAddendum != "Line base.\nLine child." {
		t.Fatalf("child static prefix = %q", child.PromptOverlay.StaticPrefixAddendum)
	}
	if child.PromptOverlay.DynamicTailReanchor != "Reanchor {worktree_path}" {
		t.Fatalf("child dynamic tail = %q", child.PromptOverlay.DynamicTailReanchor)
	}
	if child.ContextPolicy.HandoffThresholdPct != 65 {
		t.Fatalf("child handoff_threshold_pct = %d, want 65", child.ContextPolicy.HandoffThresholdPct)
	}
	if !slices.Equal(child.WorkflowPolicy.Middleware, []string{"bridge-mw"}) {
		t.Fatalf("child omitted middleware did not inherit: %v", child.WorkflowPolicy.Middleware)
	}
	if !slices.Equal(child.MatchPatterns, []string{"*parent*"}) {
		t.Fatalf("child omitted match_patterns did not inherit: %v", child.MatchPatterns)
	}

	grand := resolved["grand"]
	if grand.PromptOverlay.StaticPrefixAddendum != "Line base.\nLine child." {
		t.Fatalf("grand omitted static prefix = %q", grand.PromptOverlay.StaticPrefixAddendum)
	}
	if grand.PromptOverlay.DynamicTailReanchor != "" {
		t.Fatalf("grand explicit empty clear failed: %q", grand.PromptOverlay.DynamicTailReanchor)
	}
	if grand.EditStrategy.Mode != "read_only" || grand.EditStrategy.MaxSingleEditLines != 0 {
		t.Fatalf("read_only must force MaxSingleEditLines=0, got %+v", grand.EditStrategy)
	}
	if len(grand.WorkflowPolicy.Middleware) != 0 {
		t.Fatalf("grand explicit middleware=[] did not clear parent: %v", grand.WorkflowPolicy.Middleware)
	}
}

func TestConfigAndProfileAdversarialBoundaryRejections(t *testing.T) {
	t.Run("inheritance cycles", func(t *testing.T) {
		cases := []struct {
			name     string
			profiles []RawModelBehaviorProfile
		}{
			{
				name:     "self cycle",
				profiles: []RawModelBehaviorProfile{{ProfileID: strPtr("a"), Inherits: strPtr("a")}},
			},
			{
				name: "2-node cycle",
				profiles: []RawModelBehaviorProfile{
					{ProfileID: strPtr("a"), Inherits: strPtr("b")},
					{ProfileID: strPtr("b"), Inherits: strPtr("a")},
				},
			},
			{
				name: "3-node cycle",
				profiles: []RawModelBehaviorProfile{
					{ProfileID: strPtr("a"), Inherits: strPtr("b")},
					{ProfileID: strPtr("b"), Inherits: strPtr("c")},
					{ProfileID: strPtr("c"), Inherits: strPtr("a")},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				d, e, r := minimalValidBundle(t)
				_, err := ResolveAndValidateAll(&d, &e, &r, tc.profiles)
				if !errors.Is(err, ErrProfileInheritanceCycle) {
					t.Fatalf("err = %v, want ErrProfileInheritanceCycle", err)
				}
			})
		}
	})

	t.Run("depth 3 rejected and missing parent rejected", func(t *testing.T) {
		d, e, r := minimalValidBundle(t)
		pA := baseRawProfile("a")
		pB := RawModelBehaviorProfile{ProfileID: strPtr("b"), Inherits: strPtr("a")}
		pC := RawModelBehaviorProfile{ProfileID: strPtr("c"), Inherits: strPtr("b")}
		pD := RawModelBehaviorProfile{ProfileID: strPtr("d"), Inherits: strPtr("c")}
		r.Roles[RoleArchitect] = RoleBinding{Engine: "eng", Model: "m1", BehaviorProfile: "a"}
		r.Roles[RoleImplementer] = RoleBinding{Engine: "eng", Model: "m1", BehaviorProfile: "a"}
		r.Roles[RoleReviewer] = RoleBinding{Engine: "eng", Model: "m1", BehaviorProfile: "a"}
		r.Roles[RoleFast] = RoleBinding{Engine: "eng", Model: "m1", BehaviorProfile: "a"}
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{pA, pB, pC, pD}); !errors.Is(err, ErrProfileInheritanceDepthExceeded) {
			t.Fatalf("depth 3 err = %v, want ErrProfileInheritanceDepthExceeded", err)
		}

		missing := RawModelBehaviorProfile{ProfileID: strPtr("x"), Inherits: strPtr("nonexistent")}
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{missing}); !errors.Is(err, ErrUnknownParentProfile) {
			t.Fatalf("missing parent err = %v, want ErrUnknownParentProfile", err)
		}
	})

	t.Run("duplicates and invalid monograms", func(t *testing.T) {
		d, e, r := minimalValidBundle(t)
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base"), baseRawProfile("base")}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("duplicate profile_id err = %v, want ErrInvalidConfig", err)
		}

		badMonograms := []string{"A", "ABCD", "pf", "P!", "GN", ""}
		for _, mono := range badMonograms {
			dc, ec, rc := minimalValidBundle(t)
			dc.Projects = []ProjectConfig{{ID: "p1", Monogram: mono, CategoryGlyph: "app", DisplayName: "p1", RootPath: "/p1", AccentToken: "blue"}}
			if _, err := ResolveAndValidateAll(&dc, &ec, &rc, []RawModelBehaviorProfile{baseRawProfile("base")}); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("monogram %q err = %v, want ErrInvalidConfig", mono, err)
			}
		}

		dc, _, _ := minimalValidBundle(t)
		dc.Projects = []ProjectConfig{
			{ID: "dup", Monogram: "AA", CategoryGlyph: "app", DisplayName: "a", RootPath: "/a", AccentToken: "blue"},
			{ID: "dup", Monogram: "BB", CategoryGlyph: "app", DisplayName: "b", RootPath: "/b", AccentToken: "blue"},
		}
		if err := ValidateDaemonConfig(&dc); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("duplicate project id err = %v", err)
		}
		dc.Projects[1].ID = "other"
		dc.Projects[1].Monogram = "AA"
		if err := ValidateDaemonConfig(&dc); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("duplicate project monogram err = %v", err)
		}
	})

	t.Run("missing roles, unknown roles, and dangling references", func(t *testing.T) {
		for _, role := range AllRequiredRoles {
			d, e, r := minimalValidBundle(t)
			delete(r.Roles, role)
			if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("missing role %q err = %v, want ErrInvalidConfig", role, err)
			}
		}
		// Unknown role key (e.g. typo [roles.implementor]) must fail with ErrInvalidConfig.
		d, e, r := minimalValidBundle(t)
		r.Roles[RoleID("implementor")] = RoleBinding{Engine: "eng", Model: "m1", BehaviorProfile: "base"}
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "implementor") {
			t.Fatalf("unknown role implementor err = %v, want ErrInvalidConfig mentioning implementor", err)
		}
		badRolePath := writeTempFile(t, t.TempDir(), "routing-unknown-role.toml", `
[roles.architect]
engine = "eng"
model = "m1"
behavior_profile = "base"

[roles.implementer]
engine = "eng"
model = "m1"
behavior_profile = "base"

[roles.implementor]
engine = "eng"
model = "m1"
behavior_profile = "base"

[roles.reviewer]
engine = "eng"
model = "m1"
behavior_profile = "base"

[roles.fast]
engine = "eng"
model = "m1"
behavior_profile = "base"
`)
		if _, err := LoadRoutingConfig(badRolePath); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "implementor") {
			t.Fatalf("LoadRoutingConfig unknown role err = %v, want ErrInvalidConfig mentioning implementor", err)
		}

		d, e, r = minimalValidBundle(t)
		r.Roles[RoleFast] = RoleBinding{Engine: "missing-eng", Model: "m1", BehaviorProfile: "base"}
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("dangling engine err = %v", err)
		}
		r.Roles[RoleFast] = RoleBinding{Engine: "eng", Model: "m1", BehaviorProfile: "missing-prof"}
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("dangling profile err = %v", err)
		}
		r.Roles[RoleFast] = RoleBinding{Engine: "eng", Model: "m1", BehaviorProfile: "base"}
		p := baseRawProfile("base")
		p.WorkflowPolicy.Middleware = &[]string{"undefined-mw"}
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{p}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("dangling middleware err = %v", err)
		}
	})

	t.Run("handoff_threshold_pct exact bounds", func(t *testing.T) {
		for _, pct := range []int{-5, 0, 100, 150} {
			d, e, r := minimalValidBundle(t)
			p := baseRawProfile("base")
			p.ContextPolicy.HandoffThresholdPct = intPtr(pct)
			if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{p}); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("handoff_threshold_pct=%d err = %v, want ErrInvalidConfig", pct, err)
			}
		}
		for _, pct := range []int{1, 99} {
			d, e, r := minimalValidBundle(t)
			p := baseRawProfile("base")
			p.ContextPolicy.HandoffThresholdPct = intPtr(pct)
			if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{p}); err != nil {
				t.Fatalf("handoff_threshold_pct=%d unexpected err: %v", pct, err)
			}
		}
	})

	t.Run("placeholders, disallowed models, enums, and hard-banned probes", func(t *testing.T) {
		badPlaceholders := []string{"{secret_env}", "{{worktree_path}}", "{worktree_path", "bad}"}
		for _, tmpl := range badPlaceholders {
			d, e, r := minimalValidBundle(t)
			p := baseRawProfile("base")
			p.PromptOverlay.DynamicTailReanchor = strPtr(tmpl)
			if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{p}); !errors.Is(err, ErrInvalidPromptPlaceholder) {
				t.Fatalf("placeholder %q err = %v, want ErrInvalidPromptPlaceholder", tmpl, err)
			}
		}

		// Disallowed model checked on both roles and optional_profiles.
		d, e, r := minimalValidBundle(t)
		r.DisallowModels = []string{"claude-opus-5-5-*"}
		r.Roles[RoleArchitect] = RoleBinding{Engine: "eng", Model: "claude-opus-5-5-preview", BehaviorProfile: "base"}
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); !errors.Is(err, ErrDisallowedModel) {
			t.Fatalf("disallowed role model err = %v, want ErrDisallowedModel", err)
		}
		r.Roles[RoleArchitect] = RoleBinding{Engine: "eng", Model: "ok-model", BehaviorProfile: "base"}
		r.OptionalProfiles = map[string]RoleBinding{
			"opt": {Engine: "eng", Model: "claude-opus-5-5-x", BehaviorProfile: "base"},
		}
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); !errors.Is(err, ErrDisallowedModel) {
			t.Fatalf("disallowed optional model err = %v, want ErrDisallowedModel", err)
		}

		// Invalid enums.
		d, e, r = minimalValidBundle(t)
		p := baseRawProfile("base")
		p.EditStrategy.Mode = strPtr("regex")
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{p}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("invalid edit mode err = %v", err)
		}
		p = baseRawProfile("base")
		p.WorkflowPolicy.ReviewStrictness = strPtr("none")
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{p}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("invalid review_strictness err = %v", err)
		}

		// Hard-banned binaries and slash-qualified binaries in allow_probe_commands.
		for _, bin := range []string{"bash", "sudo", "env", "sh", "ssh", "python3", "python3.12", "mkfs.ext4", "/usr/bin/stat", "./stat"} {
			dc, _, _ := minimalValidBundle(t)
			dc.Approvals.AllowProbeCommands = []ProbeCommandRule{{Binary: bin}}
			if err := ValidateDaemonConfig(&dc); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("allow_probe_commands binary=%q err = %v, want ErrInvalidConfig", bin, err)
			}
		}

		// Quota mode=command requires probe_command.
		dc, _, _ := minimalValidBundle(t)
		dc.Quota.Mode = "command"
		if err := ValidateDaemonConfig(&dc); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("quota mode=command without probe_command err = %v", err)
		}
	})
}

func TestProjectRepoTOMLCompleteSchema(t *testing.T) {
	dir := t.TempDir()
	validPath := writeTempFile(t, dir, "project.toml", `
[policy]
max_subsystems_per_wave = 1
reproduce_before_fix = true
sensitive_globs = ["**/auth/**", "**/ipc/**"]

[subsystem_globs]
audio = ["**/audio/**"]
input = ["**/input/**"]

[[gates]]
name = "unit"
cmd = "go test ./..."
backend = "local"
lock_class = "light"

[[visual_checks]]
name = "shell-ui"
capture_kind = "playwright"
backend = "default"
lock_class = "heavy"
target = "http://127.0.0.1:4173"
trigger_globs = ["web/**"]
viewports = ["1280x800", "412x915"]
presentation_mode = "before_after"
baseline_policy = "base_sha_or_last_green"
max_pixel_diff_ratio = 0.02
on_infra_error = "block_no_strike"
dom_invariants = { no_horizontal_overflow = true, min_touch_target_px = 40, min_inline_control_px = 30, check_clipped_zero_size = true, osk_no_occlusion = true, min_wcag_contrast = 4.5 }
vlm_self_inspect = true
max_vlm_images = 6
vlm_max_dimension_px = 1280

[[visual_checks]]
name = "device-check"
capture_kind = "android_avd"
backend = "offload"
lock_class = "device:usb-01"
target = "app"
trigger_globs = ["android/**"]
viewports = ["1080x2400"]
presentation_mode = "gallery_pages"
baseline_policy = "none"
max_pixel_diff_ratio = 0.0
on_infra_error = "fail_with_strike"

[[post_apply_probes]]
name = "health"
pre_capture_cmd = "git rev-parse HEAD~1"
apply_cmd = "./apply.sh"
probe_cmd = "./probe.sh"
rollback_cmd = "./rollback.sh {pre_apply_ref}"
timeout_sec = 45
`)
	cfg, err := LoadProjectRepoConfig(validPath)
	if err != nil {
		t.Fatalf("LoadProjectRepoConfig valid: %v", err)
	}
	if len(cfg.Gates) != 1 || len(cfg.VisualChecks) != 2 || len(cfg.PostApplyProbes) != 1 {
		t.Fatalf("unexpected counts: gates=%d visual=%d probes=%d", len(cfg.Gates), len(cfg.VisualChecks), len(cfg.PostApplyProbes))
	}

	// Malformed viewports.
	for _, vp := range []string{"1280x0", "0x800", "-100x200", "wide", "1280x800x2"} {
		bad := cfg
		bad.VisualChecks = append([]VisualCheckSpec{}, cfg.VisualChecks...)
		bad.VisualChecks[0].Viewports = []string{vp}
		if err := ValidateProjectRepoConfig(&bad); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("viewport %q err = %v, want ErrInvalidConfig", vp, err)
		}
	}
	// Pixel diff ratio bounds.
	for _, ratio := range []float64{-0.01, 1.01} {
		bad := cfg
		bad.VisualChecks = append([]VisualCheckSpec{}, cfg.VisualChecks...)
		bad.VisualChecks[0].MaxPixelDiffRatio = ratio
		if err := ValidateProjectRepoConfig(&bad); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("max_pixel_diff_ratio=%v err = %v", ratio, err)
		}
	}
	// Invalid on_infra_error enum.
	badInfra := cfg
	badInfra.VisualChecks = append([]VisualCheckSpec{}, cfg.VisualChecks...)
	badInfra.VisualChecks[0].OnInfraError = "ignore"
	if err := ValidateProjectRepoConfig(&badInfra); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("on_infra_error=ignore err = %v", err)
	}
	// Timeout <= 0.
	badProbe := cfg
	badProbe.PostApplyProbes = append([]PostApplyProbeSpec{}, cfg.PostApplyProbes...)
	badProbe.PostApplyProbes[0].TimeoutSec = 0
	if err := ValidateProjectRepoConfig(&badProbe); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("timeout_sec=0 err = %v", err)
	}
}

func TestFakeClockDeterministicTimersAndTickers(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	fc := NewFakeClock(t0)

	afterCh := fc.After(10 * time.Second)
	tk := fc.NewTicker(5 * time.Second)
	defer tk.Stop()

	fc.Advance(4 * time.Second)
	select {
	case <-afterCh:
		t.Fatal("after fired early")
	case <-tk.C():
		t.Fatal("ticker fired early")
	default:
	}

	fc.Advance(1 * time.Second)
	select {
	case ts := <-tk.C():
		if !ts.Equal(t0.Add(5 * time.Second)) {
			t.Fatalf("ticker ts = %v", ts)
		}
	default:
		t.Fatal("ticker did not fire at 5s")
	}

	fc.Advance(5 * time.Second)
	select {
	case ts := <-afterCh:
		if !ts.Equal(t0.Add(10 * time.Second)) {
			t.Fatalf("after ts = %v", ts)
		}
	default:
		t.Fatal("after did not fire at 10s")
	}
	if !fc.Now().Equal(t0.Add(10 * time.Second)) {
		t.Fatalf("Now = %v", fc.Now())
	}
}

func copyFileForTest(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(dst), err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func copyExamplesBundle(t *testing.T, examplesDir, dstDir string) {
	t.Helper()
	for _, name := range []string{"config.toml", "engines.toml", "routing.toml"} {
		copyFileForTest(t, filepath.Join(examplesDir, name), filepath.Join(dstDir, name))
	}
	if err := os.MkdirAll(filepath.Join(dstDir, "models"), 0o700); err != nil {
		t.Fatalf("mkdir models: %v", err)
	}
}

func TestConfigInvalidFixturesExhaustive(t *testing.T) {
	isolateXDGEnv(t)
	root := repoRootDir(t)
	invalidDir := filepath.Join(root, "tests", "config-invalid")
	examplesDir := filepath.Join(root, "examples")
	examplesModelsDir := filepath.Join(examplesDir, "models")

	type fixtureExpect struct {
		wantErr    error
		wantSubstr string
		load       func(t *testing.T, fixturePath string) error
	}

	loadWithModel := func(t *testing.T, fixturePath string) error {
		cfgDir := t.TempDir()
		copyExamplesBundle(t, examplesDir, cfgDir)
		copyFileForTest(t, fixturePath, filepath.Join(cfgDir, "models", filepath.Base(fixturePath)))
		_, err := LoadConfigBundle(cfgDir, examplesModelsDir)
		return err
	}
	loadWithModelDir := func(t *testing.T, fixtureDir string) error {
		cfgDir := t.TempDir()
		copyExamplesBundle(t, examplesDir, cfgDir)
		entries, err := os.ReadDir(fixtureDir)
		if err != nil {
			t.Fatalf("readdir %s: %v", fixtureDir, err)
		}
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".toml") {
				t.Fatalf("unexpected entry %s in %s", ent.Name(), fixtureDir)
			}
			copyFileForTest(t, filepath.Join(fixtureDir, ent.Name()), filepath.Join(cfgDir, "models", ent.Name()))
		}
		_, err = LoadConfigBundle(cfgDir, examplesModelsDir)
		return err
	}
	loadWithDaemonConfig := func(t *testing.T, fixturePath string) error {
		cfgDir := t.TempDir()
		copyExamplesBundle(t, examplesDir, cfgDir)
		copyFileForTest(t, fixturePath, filepath.Join(cfgDir, "config.toml"))
		_, err := LoadConfigBundle(cfgDir, examplesModelsDir)
		return err
	}
	loadWithRoutingConfig := func(t *testing.T, fixturePath string) error {
		cfgDir := t.TempDir()
		copyExamplesBundle(t, examplesDir, cfgDir)
		copyFileForTest(t, fixturePath, filepath.Join(cfgDir, "routing.toml"))
		_, err := LoadConfigBundle(cfgDir, examplesModelsDir)
		return err
	}
	loadProject := func(_ *testing.T, fixturePath string) error {
		_, err := LoadProjectRepoConfig(fixturePath)
		return err
	}
	loadRecipe := func(_ *testing.T, fixturePath string) error {
		_, err := LoadRecipeFile(fixturePath)
		return err
	}

	expected := map[string]fixtureExpect{
		"bad-cycle-recipe.toml": {
			wantErr:    ErrRecipeCycle,
			wantSubstr: "cycle",
			load:       loadRecipe,
		},
		"bad-exec-shell-param-recipe.toml": {
			wantErr:    ErrRecipeExecShellParam,
			wantSubstr: "argv",
			load:       loadRecipe,
		},
		"bad-unicode-recipe.toml": {
			wantErr:    ErrRecipeInvalidUnicode,
			wantSubstr: "invisible",
			load:       loadRecipe,
		},
		"cycle-model.toml": {
			wantErr:    ErrProfileInheritanceCycle,
			wantSubstr: "cycle-a",
			load:       loadWithModel,
		},
		"depth3-model": {
			wantErr:    ErrProfileInheritanceDepthExceeded,
			wantSubstr: "depth-3",
			load:       loadWithModelDir,
		},
		"disallowed-model-routing.toml": {
			wantErr:    ErrDisallowedModel,
			wantSubstr: "restricted-v1",
			load:       loadWithRoutingConfig,
		},
		"hard-banned-probe-config.toml": {
			wantErr:    ErrInvalidConfig,
			wantSubstr: "hard-banned",
			load:       loadWithDaemonConfig,
		},
		"invalid-enum-model.toml": {
			wantErr:    ErrInvalidConfig,
			wantSubstr: "edit_strategy.mode",
			load:       loadWithModel,
		},
		"invalid-viewport-project.toml": {
			wantErr:    ErrInvalidConfig,
			wantSubstr: "1280x0",
			load:       loadProject,
		},
		"reserved-monogram-config.toml": {
			wantErr:    ErrInvalidConfig,
			wantSubstr: "GN",
			load:       loadWithDaemonConfig,
		},
		"unknown-key-config.toml": {
			wantErr:    ErrUnknownTOMLKeys,
			wantSubstr: "unknown_top_level_key",
			load:       loadWithDaemonConfig,
		},
	}

	// Track every file on disk under tests/config-invalid/ so no fixture can go untested.
	covered := make(map[string]bool, len(expected))
	var walkedFiles []string
	if err := filepath.WalkDir(invalidDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(invalidDir, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		walkedFiles = append(walkedFiles, relSlash)
		top, _, _ := strings.Cut(relSlash, "/")
		if _, ok := expected[top]; !ok {
			t.Fatalf("unregistered invalid config fixture on disk: tests/config-invalid/%s", relSlash)
		}
		covered[top] = true
		return nil
	}); err != nil {
		t.Fatalf("walk %s: %v", invalidDir, err)
	}
	if len(walkedFiles) == 0 {
		t.Fatalf("no fixtures found under %s", invalidDir)
	}
	for name := range expected {
		if !covered[name] {
			t.Fatalf("expected invalid config fixture missing on disk: tests/config-invalid/%s", name)
		}
	}

	names := make([]string, 0, len(expected))
	for name := range expected {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		tc := expected[name]
		t.Run(name, func(t *testing.T) {
			err := tc.load(t, filepath.Join(invalidDir, name))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("fixture %s: err = %v, want %v", name, err, tc.wantErr)
			}
			if tc.wantSubstr != "" && !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("fixture %s: err = %q, missing %q", name, err.Error(), tc.wantSubstr)
			}
		})
	}
}

func TestEngineActivityTimeoutValidation(t *testing.T) {
	dir := t.TempDir()
	validPath := writeTempFile(t, dir, "engines-valid.toml", `
[engines.primary]
command = "echo"
args = ["acp"]
activity_timeout_s = 900
`)
	cfg, err := LoadEnginesConfig(validPath)
	if err != nil {
		t.Fatalf("LoadEnginesConfig valid: %v", err)
	}
	if cfg.Engines["primary"].ActivityTimeoutS != 900 {
		t.Fatalf("ActivityTimeoutS = %d, want 900", cfg.Engines["primary"].ActivityTimeoutS)
	}

	invalidPath := writeTempFile(t, dir, "engines-invalid.toml", `
[engines.primary]
command = "echo"
activity_timeout_s = -1
`)
	if _, err := LoadEnginesConfig(invalidPath); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("negative activity_timeout_s err = %v, want ErrInvalidConfig", err)
	}
}

func boolPtr(b bool) *bool { return &b }

func TestModelCatalogValidationNormalizationAndLookup(t *testing.T) {
	t.Run("normalization and valid catalog with roles", func(t *testing.T) {
		d, e, r := minimalValidBundle(t)
		e.Engines["eng2"] = EngineSpec{Command: "acp2"}
		r.Roles[RoleArchitect] = RoleBinding{Engine: "eng", Model: "m-high", DefaultEffort: "high", BehaviorProfile: "base"}
		r.Roles[RoleImplementer] = RoleBinding{Engine: "eng", Model: "m-high", DefaultEffort: "medium", BehaviorProfile: "base"}
		r.Roles[RoleReviewer] = RoleBinding{Engine: "eng", Model: "m-high", DefaultEffort: "high", BehaviorProfile: "rev", Vision: true}
		r.Roles[RoleFast] = RoleBinding{Engine: "eng", Model: "m-low", DefaultEffort: "low", BehaviorProfile: "base"}
		r.Models = []ModelCatalogEntry{
			{
				Model:           "m-high",
				DisplayName:     "Model High",
				Engine:          "eng",
				BehaviorProfile: "base",
				Efforts:         []string{"low", "medium", "high", "xhigh"},
				// Empty DefaultEffort must normalize to "high" when "high" is present.
				Vision: boolPtr(true),
			},
			{
				Model:           "m-low",
				DisplayName:     "Model Low",
				Engine:          "eng",
				BehaviorProfile: "base",
				Efforts:         []string{"low", "medium"},
				// Empty DefaultEffort must normalize to Efforts[0] ("low") when "high" is absent.
			},
			{
				Model:           "m-none",
				DisplayName:     "Model Effortless",
				Engine:          "eng2",
				BehaviorProfile: "base",
				Efforts:         []string{},
			},
		}

		revProf := baseRawProfile("rev")
		revProf.EditStrategy.Mode = strPtr("read_only")

		profiles, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base"), revProf})
		if err != nil {
			t.Fatalf("ResolveAndValidateAll valid catalog: %v", err)
		}
		if r.Models[0].DefaultEffort != "high" {
			t.Fatalf("Models[0].DefaultEffort = %q, want high", r.Models[0].DefaultEffort)
		}
		if r.Models[1].DefaultEffort != "low" {
			t.Fatalf("Models[1].DefaultEffort = %q, want low", r.Models[1].DefaultEffort)
		}
		if r.Models[2].DefaultEffort != "" {
			t.Fatalf("Models[2].DefaultEffort = %q, want empty", r.Models[2].DefaultEffort)
		}

		// Verify IsValidEffortLevel bounds.
		for _, okLevel := range []string{"low", "medium", "high", "xhigh", "max"} {
			if !IsValidEffortLevel(okLevel) {
				t.Fatalf("IsValidEffortLevel(%q) = false, want true", okLevel)
			}
		}
		for _, badLevel := range []string{"", "LOW", "ultra", "extreme"} {
			if IsValidEffortLevel(badLevel) {
				t.Fatalf("IsValidEffortLevel(%q) = true, want false", badLevel)
			}
		}

		// ResolvedModelCatalog with explicit Models + extra OptionalProfiles (sorted, ignoring read_only and duplicates).
		r.OptionalProfiles = map[string]RoleBinding{
			"z_opt":   {Engine: "eng2", Model: "m-opt-z", BehaviorProfile: "base"},
			"a_opt":   {Engine: "eng2", Model: "m-opt-a", DefaultEffort: "medium", BehaviorProfile: "base", Vision: true},
			"dup_opt": {Engine: "eng2", Model: "m-none", BehaviorProfile: "base"},
			"ro_opt":  {Engine: "eng2", Model: "m-opt-ro", BehaviorProfile: "rev"},
		}
		bundle := Bundle{Daemon: d, Engines: e, Routing: r, Profiles: profiles}
		cat := bundle.ResolvedModelCatalog()
		wantOrder := []string{"m-high", "m-low", "m-none", "m-opt-a", "m-opt-z"}
		if len(cat) != len(wantOrder) {
			t.Fatalf("catalog len = %d (%+v), want %d", len(cat), cat, len(wantOrder))
		}
		for i, wantModel := range wantOrder {
			if cat[i].Model != wantModel {
				t.Fatalf("catalog[%d].Model = %q, want %q", i, cat[i].Model, wantModel)
			}
		}
		if cat[3].DefaultEffort != "medium" || cat[3].Vision == nil || !*cat[3].Vision {
			t.Fatalf("optional profile a_opt did not propagate effort/vision: %+v", cat[3])
		}
		// Mutating returned Efforts slice must not affect Bundle.Routing.Models.
		cat[0].Efforts[0] = "mutated"
		if bundle.Routing.Models[0].Efforts[0] != "low" {
			t.Fatalf("ResolvedModelCatalog did not clone Efforts slice: %v", bundle.Routing.Models[0].Efforts)
		}

		// FindModelCatalogEntry exact engine vs empty engine lookup.
		if got, ok := bundle.FindModelCatalogEntry("eng2", "m-none"); !ok || got.Engine != "eng2" || got.Model != "m-none" {
			t.Fatalf("FindModelCatalogEntry(eng2, m-none) = (%+v, %v)", got, ok)
		}
		if _, ok := bundle.FindModelCatalogEntry("eng", "m-none"); ok {
			t.Fatal("FindModelCatalogEntry(eng, m-none) matched wrong engine")
		}
		if got, ok := bundle.FindModelCatalogEntry("", "m-none"); !ok || got.Engine != "eng2" {
			t.Fatalf("FindModelCatalogEntry('', m-none) = (%+v, %v)", got, ok)
		}
		if _, ok := bundle.FindModelCatalogEntry("", "nonexistent"); ok {
			t.Fatal("FindModelCatalogEntry('', nonexistent) unexpectedly matched")
		}
	})

	t.Run("validation rejections", func(t *testing.T) {
		revProf := baseRawProfile("rev")
		revProf.EditStrategy.Mode = strPtr("read_only")

		cases := []struct {
			name    string
			mutate  func(e *EnginesConfig, r *RoutingConfig)
			wantErr error
			substr  string
		}{
			{
				name: "invalid effort level",
				mutate: func(_ *EnginesConfig, r *RoutingConfig) {
					r.Models = []ModelCatalogEntry{{Engine: "eng", Model: "m1", BehaviorProfile: "base", Efforts: []string{"low", "turbo"}}}
				},
				wantErr: ErrInvalidConfig,
				substr:  "turbo",
			},
			{
				name: "duplicate effort level",
				mutate: func(_ *EnginesConfig, r *RoutingConfig) {
					r.Models = []ModelCatalogEntry{{Engine: "eng", Model: "m1", BehaviorProfile: "base", Efforts: []string{"low", "low"}}}
				},
				wantErr: ErrInvalidConfig,
				substr:  "duplicate effort",
			},
			{
				name: "default_effort outside efforts",
				mutate: func(_ *EnginesConfig, r *RoutingConfig) {
					r.Models = []ModelCatalogEntry{{Engine: "eng", Model: "m1", BehaviorProfile: "base", Efforts: []string{"low", "medium"}, DefaultEffort: "xhigh"}}
				},
				wantErr: ErrInvalidConfig,
				substr:  "default_effort",
			},
			{
				name: "default_effort on effortless model",
				mutate: func(_ *EnginesConfig, r *RoutingConfig) {
					r.Models = []ModelCatalogEntry{{Engine: "eng", Model: "m1", BehaviorProfile: "base", Efforts: []string{}, DefaultEffort: "high"}}
				},
				wantErr: ErrInvalidConfig,
				substr:  "efforts is empty",
			},
			{
				name: "duplicate engine model pair",
				mutate: func(_ *EnginesConfig, r *RoutingConfig) {
					r.Models = []ModelCatalogEntry{
						{Engine: "eng", Model: "m1", BehaviorProfile: "base"},
						{Engine: "eng", Model: "m1", BehaviorProfile: "base"},
					}
				},
				wantErr: ErrInvalidConfig,
				substr:  "duplicate model",
			},
			{
				name: "disallowed model in catalog",
				mutate: func(_ *EnginesConfig, r *RoutingConfig) {
					r.DisallowModels = []string{"banned-*"}
					r.Models = []ModelCatalogEntry{{Engine: "eng", Model: "banned-v1", BehaviorProfile: "base"}}
				},
				wantErr: ErrDisallowedModel,
				substr:  "banned-v1",
			},
			{
				name: "read_only profile in interactive catalog",
				mutate: func(_ *EnginesConfig, r *RoutingConfig) {
					r.Models = []ModelCatalogEntry{{Engine: "eng", Model: "m1", BehaviorProfile: "rev"}}
				},
				wantErr: ErrInvalidConfig,
				substr:  "read_only",
			},
			{
				name: "undefined engine in catalog",
				mutate: func(_ *EnginesConfig, r *RoutingConfig) {
					r.Models = []ModelCatalogEntry{{Engine: "ghost", Model: "m1", BehaviorProfile: "base"}}
				},
				wantErr: ErrInvalidConfig,
				substr:  "undefined engine",
			},
			{
				name: "undefined behavior_profile in catalog",
				mutate: func(_ *EnginesConfig, r *RoutingConfig) {
					r.Models = []ModelCatalogEntry{{Engine: "eng", Model: "m1", BehaviorProfile: "ghost"}}
				},
				wantErr: ErrInvalidConfig,
				substr:  "undefined behavior_profile",
			},
			{
				name: "invalid role default_effort",
				mutate: func(_ *EnginesConfig, r *RoutingConfig) {
					b := r.Roles[RoleFast]
					b.DefaultEffort = "extreme"
					r.Roles[RoleFast] = b
				},
				wantErr: ErrInvalidConfig,
				substr:  "roles.fast.default_effort",
			},
			{
				name: "role default_effort on effortless catalog model",
				mutate: func(_ *EnginesConfig, r *RoutingConfig) {
					r.Models = []ModelCatalogEntry{{Engine: "eng", Model: "m1", BehaviorProfile: "base", Efforts: []string{}}}
					b := r.Roles[RoleImplementer]
					b.DefaultEffort = "high"
					r.Roles[RoleImplementer] = b
				},
				wantErr: ErrInvalidConfig,
				substr:  "effortless catalog model",
			},
			{
				name: "role default_effort outside catalog efforts",
				mutate: func(_ *EnginesConfig, r *RoutingConfig) {
					r.Models = []ModelCatalogEntry{{Engine: "eng", Model: "m1", BehaviorProfile: "base", Efforts: []string{"low", "medium"}}}
					b := r.Roles[RoleArchitect]
					b.DefaultEffort = "xhigh"
					r.Roles[RoleArchitect] = b
				},
				wantErr: ErrInvalidConfig,
				substr:  "not in catalog efforts",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				d, e, r := minimalValidBundle(t)
				tc.mutate(&e, &r)
				_, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base"), revProf})
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if tc.substr != "" && !strings.Contains(err.Error(), tc.substr) {
					t.Fatalf("err = %q, missing %q", err.Error(), tc.substr)
				}
			})
		}
	})

	t.Run("ResolvedModelCatalog fallback when Models is empty", func(t *testing.T) {
		d, e, r := minimalValidBundle(t)
		e.Engines["eng2"] = EngineSpec{Command: "acp2"}
		r.Roles = map[RoleID]RoleBinding{
			RoleImplementer: {Engine: "eng", Model: "m-impl", DefaultEffort: "high", BehaviorProfile: "base"},
			RoleArchitect:   {Engine: "eng", Model: "m-arch", DefaultEffort: "medium", BehaviorProfile: "base"},
			RoleFast:        {Engine: "eng", Model: "m-fast", DefaultEffort: "low", BehaviorProfile: "base"},
			RoleReviewer:    {Engine: "eng", Model: "m-arch", DefaultEffort: "high", BehaviorProfile: "rev", Vision: true},
		}
		r.OptionalProfiles = map[string]RoleBinding{
			"opt_b":       {Engine: "eng2", Model: "m-b", BehaviorProfile: "base"},
			"opt_a":       {Engine: "eng2", Model: "m-a", BehaviorProfile: "base"},
			"opt_ro_only": {Engine: "eng2", Model: "m-ro-only", BehaviorProfile: "rev", Vision: true},
		}
		revProf := baseRawProfile("rev")
		revProf.EditStrategy.Mode = strPtr("read_only")

		profiles, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base"), revProf})
		if err != nil {
			t.Fatalf("ResolveAndValidateAll fallback: %v", err)
		}
		bundle := Bundle{Daemon: d, Engines: e, Routing: r, Profiles: profiles}
		cat := bundle.ResolvedModelCatalog()
		// Expected order: implementer (m-impl), architect (m-arch, with vision propagated from reviewer while keeping base profile),
		// fast (m-fast), optional sorted (m-a, m-b), then deferred read_only-only (m-ro-only).
		wantModels := []string{"m-impl", "m-arch", "m-fast", "m-a", "m-b", "m-ro-only"}
		if len(cat) != len(wantModels) {
			t.Fatalf("fallback catalog len = %d (%+v), want %d", len(cat), cat, len(wantModels))
		}
		for i, wm := range wantModels {
			if cat[i].Model != wm {
				t.Fatalf("fallback[%d].Model = %q, want %q", i, cat[i].Model, wm)
			}
		}
		// m-arch must keep non-read_only profile "base" and propagate Vision=true from reviewer.
		if cat[1].BehaviorProfile != "base" || cat[1].DefaultEffort != "medium" || cat[1].Vision == nil || !*cat[1].Vision {
			t.Fatalf("m-arch entry = %+v, want profile=base default_effort=medium vision=true", cat[1])
		}
		// m-ro-only has no non-read_only entry so it is preserved.
		if cat[5].BehaviorProfile != "rev" || cat[5].Vision == nil || !*cat[5].Vision {
			t.Fatalf("m-ro-only entry = %+v, want profile=rev vision=true", cat[5])
		}
	})

	// Regression for Track A P1-3 / P2-5a: when routing.models is populated, dedicated
	// read_only reviewer models (from roles.reviewer and read_only optional_profiles) must
	// stay reachable for review slots even though they are absent from routing.models.
	t.Run("ResolvedReviewModelCatalog keeps dedicated read_only reviewer models with vision when Models is populated", func(t *testing.T) {
		d, e, r := minimalValidBundle(t)
		e.Engines["eng-alt"] = EngineSpec{Command: "acp-alt"}
		r.Roles = map[RoleID]RoleBinding{
			RoleImplementer: {Engine: "eng", Model: "m-impl", DefaultEffort: "medium", BehaviorProfile: "base"},
			RoleArchitect:   {Engine: "eng", Model: "m-arch", DefaultEffort: "high", BehaviorProfile: "base"},
			RoleFast:        {Engine: "eng", Model: "m-fast", DefaultEffort: "low", BehaviorProfile: "base"},
			// Dedicated read_only reviewer model, intentionally NOT listed in routing.models.
			RoleReviewer: {Engine: "eng-alt", Model: "m-rev-ro", DefaultEffort: "high", BehaviorProfile: "ro", Vision: true},
		}
		r.OptionalProfiles = map[string]RoleBinding{
			"opt_ro": {Engine: "eng-alt", Model: "m-opt-ro", DefaultEffort: "low", BehaviorProfile: "ro", Vision: true},
		}
		r.Models = []ModelCatalogEntry{
			{Engine: "eng", Model: "m-impl", BehaviorProfile: "base", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
			{Engine: "eng", Model: "m-arch", BehaviorProfile: "base", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "high"},
		}
		roProf := baseRawProfile("ro")
		roProf.EditStrategy.Mode = strPtr("read_only")
		profiles, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base"), roProf})
		if err != nil {
			t.Fatalf("ResolveAndValidateAll: %v", err)
		}
		bundle := &Bundle{Daemon: d, Engines: e, Routing: r, Profiles: profiles}

		// ResolvedReviewModelCatalog starts from ResolvedModelCatalog() (routing.models) and then
		// appends the missing reviewer role binding followed by read_only optional profiles (sorted).
		reviewCat := bundle.ResolvedReviewModelCatalog()
		wantReviewModels := []string{"m-impl", "m-arch", "m-rev-ro", "m-opt-ro"}
		if len(reviewCat) != len(wantReviewModels) {
			t.Fatalf("review catalog len = %d (%+v), want %d", len(reviewCat), reviewCat, len(wantReviewModels))
		}
		for i, wm := range wantReviewModels {
			if reviewCat[i].Model != wm {
				t.Fatalf("reviewCat[%d].Model = %q, want %q (full=%+v)", i, reviewCat[i].Model, wm, reviewCat)
			}
		}
		for i, wantEngine := range []string{"eng", "eng", "eng-alt", "eng-alt"} {
			if reviewCat[i].Engine != wantEngine {
				t.Fatalf("reviewCat[%d].Engine = %q, want %q", i, reviewCat[i].Engine, wantEngine)
			}
		}
		// The dedicated read_only reviewer entries keep profile=ro and Vision=true.
		for i, wantEffort := range map[int]string{2: "high", 3: "low"} {
			if reviewCat[i].BehaviorProfile != "ro" {
				t.Fatalf("reviewCat[%d].BehaviorProfile = %q, want ro", i, reviewCat[i].BehaviorProfile)
			}
			if reviewCat[i].Vision == nil || !*reviewCat[i].Vision {
				t.Fatalf("reviewCat[%d] = %+v, want vision=true", i, reviewCat[i])
			}
			if reviewCat[i].DefaultEffort != wantEffort {
				t.Fatalf("reviewCat[%d].DefaultEffort = %q, want %q", i, reviewCat[i].DefaultEffort, wantEffort)
			}
		}

		// ResolvedModelCatalog (chat/flow catalog) must NOT expose the read_only-only models.
		chatCat := bundle.ResolvedModelCatalog()
		chatModels := make([]string, 0, len(chatCat))
		for _, entry := range chatCat {
			chatModels = append(chatModels, entry.Model)
		}
		if !slices.Equal(chatModels, []string{"m-impl", "m-arch"}) {
			t.Fatalf("chat catalog models = %v, want [m-impl m-arch]", chatModels)
		}
		if _, ok := bundle.FindModelCatalogEntry("eng-alt", "m-rev-ro"); ok {
			t.Fatal("FindModelCatalogEntry(m-rev-ro) ok = true, want false (read_only-only reviewer model)")
		}
		if _, ok := bundle.FindReviewModelCatalogEntry("m-rev-ro", "eng-alt"); !ok {
			t.Fatal("FindReviewModelCatalogEntry(m-rev-ro) ok = false, want true")
		}

		// ResolveFeatureBinding on the review slot must preserve Vision=true for that model.
		settings := DefaultUserSettings()
		settings.FeatureModels[FeatureSlotReview] = FeatureModelOverride{Engine: "eng-alt", Model: "m-rev-ro"}
		wantReview := RoleBinding{Engine: "eng-alt", Model: "m-rev-ro", DefaultEffort: "high", BehaviorProfile: "ro", Vision: true}
		eff, base, overridden, stale, ok := ResolveFeatureBinding(bundle, settings, FeatureSlotReview)
		if !ok || !overridden || stale != "" {
			t.Fatalf("review binding = (ok=%v overridden=%v stale=%q), want ok=true overridden=true stale=\"\"", ok, overridden, stale)
		}
		if eff != wantReview {
			t.Fatalf("review binding eff = %+v, want %+v", eff, wantReview)
		}
		if !eff.Vision {
			t.Fatalf("review binding Vision = false, want true (eff=%+v)", eff)
		}
		if base != r.Roles[RoleReviewer] {
			t.Fatalf("review binding base = %+v, want reviewer role %+v", base, r.Roles[RoleReviewer])
		}

		// The same override must stay rejected on a non-review slot (chat).
		chatSettings := DefaultUserSettings()
		chatSettings.FeatureModels[FeatureSlotChat] = FeatureModelOverride{Engine: "eng-alt", Model: "m-rev-ro"}
		chatEff, chatBase, chatOverridden, chatStale, chatOK := ResolveFeatureBinding(bundle, chatSettings, FeatureSlotChat)
		if !chatOK || chatOverridden {
			t.Fatalf("chat binding = (ok=%v overridden=%v stale=%q), want ok=true overridden=false", chatOK, chatOverridden, chatStale)
		}
		if chatEff != chatBase {
			t.Fatalf("chat binding eff = %+v, want baseline %+v", chatEff, chatBase)
		}
		if chatStale == "" {
			t.Fatal("chat binding staleReason = \"\", want rejection reason for read_only reviewer model")
		}
	})
}

func assertUserSettingsEqual(t *testing.T, got, want UserSettings) {
	t.Helper()
	if got.Theme != want.Theme ||
		got.UILanguage != want.UILanguage ||
		got.AgentLanguage != want.AgentLanguage ||
		got.DefaultMode != want.DefaultMode ||
		got.DefaultUnattended != want.DefaultUnattended ||
		got.SendKey != want.SendKey ||
		got.ThinkingDisplay != want.ThinkingDisplay ||
		got.FontScale != want.FontScale ||
		got.CodeWrap != want.CodeWrap ||
		got.HideFlowSessions != want.HideFlowSessions ||
		got.NotifyBrowser != want.NotifyBrowser ||
		got.NotifySound != want.NotifySound ||
		got.NotifyLevel != want.NotifyLevel ||
		got.NotifyDetail != want.NotifyDetail ||
		got.MaxWarmWorkers != want.MaxWarmWorkers ||
		got.LightConcurrency != want.LightConcurrency ||
		got.HeavyConcurrency != want.HeavyConcurrency ||
		got.FlowSessionRetentionHours != want.FlowSessionRetentionHours ||
		got.FlowNodeRetentionHours != want.FlowNodeRetentionHours ||
		got.FlowNodeAutoDismissHours != want.FlowNodeAutoDismissHours ||
		got.SessionAutoArchiveHours != want.SessionAutoArchiveHours ||
		got.AutoAdjudicate != want.AutoAdjudicate ||
		got.FullAutoConsolidate != want.FullAutoConsolidate ||
		got.AutoMacroSynthesis != want.AutoMacroSynthesis ||
		got.ReviewSwarmEnabled != want.ReviewSwarmEnabled ||
		got.PlanSwarmReviewRounds != want.PlanSwarmReviewRounds ||
		got.ImplSwarmReviewRounds != want.ImplSwarmReviewRounds ||
		got.AutoTitleInterval != want.AutoTitleInterval ||
		got.PruneIdleEpochs != want.PruneIdleEpochs {
		t.Fatalf("UserSettings scalar mismatch:\n got=%+v\nwant=%+v", got, want)
	}
	if got.PluginEnabled == nil {
		t.Fatal("PluginEnabled is nil, want non-nil map")
	}
	if len(got.PluginEnabled) != len(want.PluginEnabled) {
		t.Fatalf("PluginEnabled len = %d (%+v), want %d (%+v)", len(got.PluginEnabled), got.PluginEnabled, len(want.PluginEnabled), want.PluginEnabled)
	}
	for k, wv := range want.PluginEnabled {
		gv, ok := got.PluginEnabled[k]
		if !ok || gv != wv {
			t.Fatalf("PluginEnabled[%q] = (%v, %v), want (%v, true)", k, gv, ok, wv)
		}
	}
	if got.FeatureModels == nil {
		t.Fatal("FeatureModels is nil, want non-nil map")
	}
	if len(got.FeatureModels) != len(want.FeatureModels) {
		t.Fatalf("FeatureModels len = %d (%+v), want %d (%+v)", len(got.FeatureModels), got.FeatureModels, len(want.FeatureModels), want.FeatureModels)
	}
	for k, wv := range want.FeatureModels {
		gv, ok := got.FeatureModels[k]
		if !ok || !gv.Equal(wv) {
			t.Fatalf("FeatureModels[%q] = (%+v, %v), want (%+v, true)", k, gv, ok, wv)
		}
	}
}

func TestUserSettingsDefaultsValidatorsNormalizeAndClone(t *testing.T) {
	t.Run("DefaultUserSettings exact defaults", func(t *testing.T) {
		got := DefaultUserSettings()
		want := UserSettings{
			Theme:                 "everforest-dark",
			UILanguage:            "auto",
			AgentLanguage:         "default",
			DefaultMode:           "act",
			DefaultUnattended:     false,
			SendKey:               "enter",
			ThinkingDisplay:       "collapse_on_reply",
			FontScale:             "default",
			CodeWrap:              false,
			HideFlowSessions:      true,
			NotifyBrowser:         false,
			NotifySound:           false,
			NotifyLevel:           "all",
			NotifyDetail:          "full",
			AutoAdjudicate:        true,
			AutoMacroSynthesis:    true,
			PruneIdleEpochs:       0,
			ReviewSwarmEnabled:    true,
			PlanSwarmReviewRounds: DefaultPlanSwarmReviewRounds,
			ImplSwarmReviewRounds: DefaultImplSwarmReviewRounds,
			AutoTitleInterval:     DefaultAutoTitleInterval,
			FeatureModels:         map[string]FeatureModelOverride{},
			PluginEnabled:         map[string]bool{},
		}
		assertUserSettingsEqual(t, got, want)
		if !got.HideFlowSessions {
			t.Fatal("DefaultUserSettings().HideFlowSessions = false, want true")
		}
		if !got.ReviewSwarmEnabled {
			t.Fatal("DefaultUserSettings().ReviewSwarmEnabled = false, want true")
		}
		if got.AutoTitleInterval != 2 {
			t.Fatalf("DefaultUserSettings().AutoTitleInterval = %d, want 2", got.AutoTitleInterval)
		}
		if got.PluginEnabled == nil || len(got.PluginEnabled) != 0 {
			t.Fatalf("DefaultUserSettings().PluginEnabled = %#v, want non-nil empty map", got.PluginEnabled)
		}
		wantAllSlots := []string{
			FeatureSlotChat, FeatureSlotFlowAgent, FeatureSlotArchitect,
			FeatureSlotReview, FeatureSlotSwarmLens, FeatureSlotSwarmAnchor,
			FeatureSlotVisualInspect, FeatureSlotFlowSelector,
			FeatureSlotHandoff, FeatureSlotAdjudicator, FeatureSlotReflect,
			FeatureSlotSideSession, FeatureSlotAutoTitle,
		}
		if len(AllFeatureSlots) != 13 || !slices.Equal(AllFeatureSlots, wantAllSlots) {
			t.Fatalf("AllFeatureSlots = %v (len=%d), want %v (len=13)", AllFeatureSlots, len(AllFeatureSlots), wantAllSlots)
		}
	})

	t.Run("validators valid and invalid inputs", func(t *testing.T) {
		boolCases := []struct {
			name    string
			fn      func(string) bool
			valid   []string
			invalid []string
		}{
			{"IsValidTheme", IsValidTheme, []string{"everforest-dark", "everforest-light", "catppuccin-mocha", "tokyo-night", "gruvbox-dark", "system"}, []string{"", "dark", "everforest", "EVERFOREST-DARK", " everforest-dark "}},
			{"IsValidUILanguage", IsValidUILanguage, []string{"auto", "en", "ja"}, []string{"", "default", "fr", "EN", "ja-JP"}},
			{"IsValidAgentLanguage", IsValidAgentLanguage, []string{"default", "en", "ja"}, []string{"", "auto", "de", "JA", "en-US"}},
			{"IsValidDefaultMode", IsValidDefaultMode, []string{"act", "ask_plan"}, []string{"", "plan", "ask", "ACT", "act "}},
			{"IsValidSendKey", IsValidSendKey, []string{"enter", "ctrl_enter"}, []string{"", "cmd_enter", "shift_enter", "Enter"}},
			{"IsValidThinkingDisplay", IsValidThinkingDisplay, []string{"collapse_on_reply", "always_expanded", "always_collapsed"}, []string{"", "hidden", "expanded", "collapse"}},
			{"IsValidFontScale", IsValidFontScale, []string{"compact", "default", "comfortable"}, []string{"", "small", "large", "DEFAULT"}},
			{"IsValidFeatureSlot", IsValidFeatureSlot, AllFeatureSlots, []string{"", "reviewer", "fast", "implementer", "CHAT", "review ", "SwarmLens", "side-session", "auto-title"}},
		}
		for _, tc := range boolCases {
			t.Run(tc.name, func(t *testing.T) {
				for _, v := range tc.valid {
					if !tc.fn(v) {
						t.Fatalf("%s(%q) = false, want true", tc.name, v)
					}
				}
				for _, inv := range tc.invalid {
					if tc.fn(inv) {
						t.Fatalf("%s(%q) = true, want false", tc.name, inv)
					}
				}
			})
		}

		roleCases := []struct {
			slot     string
			wantRole RoleID
			wantOK   bool
		}{
			{FeatureSlotChat, RoleImplementer, true},
			{FeatureSlotFlowAgent, RoleImplementer, true},
			{FeatureSlotArchitect, RoleArchitect, true},
			{FeatureSlotReview, RoleReviewer, true},
			{FeatureSlotSwarmLens, RoleFast, true},
			{FeatureSlotSwarmAnchor, RoleArchitect, true},
			{FeatureSlotVisualInspect, RoleReviewer, true},
			{FeatureSlotFlowSelector, RoleReviewer, true},
			{FeatureSlotHandoff, RoleArchitect, true},
			{FeatureSlotAdjudicator, RoleReviewer, true},
			{FeatureSlotReflect, RoleReviewer, true},
			{FeatureSlotSideSession, RoleImplementer, true},
			{FeatureSlotAutoTitle, RoleFast, true},
			{"", "", false},
			{"reviewer", "", false},
			{"fast", "", false},
			{"implementer", "", false},
			{"unknown", "", false},
		}
		for _, tc := range roleCases {
			role, ok := BaselineRoleForFeatureSlot(tc.slot)
			if role != tc.wantRole || ok != tc.wantOK {
				t.Fatalf("BaselineRoleForFeatureSlot(%q) = (%q, %v), want (%q, %v)", tc.slot, role, ok, tc.wantRole, tc.wantOK)
			}
		}
	})

	t.Run("NormalizeUserSettings", func(t *testing.T) {
		inInvalid := UserSettings{
			Theme:                 "invalid-theme",
			UILanguage:            "",
			AgentLanguage:         "auto",
			DefaultMode:           "plan",
			DefaultUnattended:     true,
			SendKey:               "cmd_enter",
			ThinkingDisplay:       "",
			FontScale:             "huge",
			CodeWrap:              true,
			HideFlowSessions:      false,
			NotifyBrowser:         true,
			NotifySound:           true,
			AutoTitleInterval:     -1,
			PlanSwarmReviewRounds: -2,
			ImplSwarmReviewRounds: 51,
			FeatureModels:         nil,
		}
		gotInvalid := NormalizeUserSettings(inInvalid)
		wantInvalid := DefaultUserSettings()
		wantInvalid.DefaultUnattended = true
		wantInvalid.CodeWrap = true
		wantInvalid.HideFlowSessions = false
		wantInvalid.NotifyBrowser = true
		wantInvalid.NotifySound = true
		wantInvalid.AutoAdjudicate = false
		wantInvalid.AutoMacroSynthesis = false
		wantInvalid.ReviewSwarmEnabled = false
		assertUserSettingsEqual(t, gotInvalid, wantInvalid)

		rawOverrides := map[string]FeatureModelOverride{
			FeatureSlotChat:      {Engine: " eng-main ", Model: " model-a ", BehaviorProfile: " prof-a ", Effort: " high "},
			FeatureSlotFlowAgent: {Engine: "eng-main", Model: "   "},
			FeatureSlotArchitect: {Model: ""},
			"unknown_slot":       {Engine: "eng-main", Model: "model-b"},
		}
		inValid := UserSettings{
			Theme:           "tokyo-night",
			UILanguage:      "ja",
			AgentLanguage:   "en",
			DefaultMode:     "ask_plan",
			SendKey:         "ctrl_enter",
			ThinkingDisplay: "always_expanded",
			FontScale:       "comfortable",
			NotifyLevel:     "attention",
			NotifyDetail:    "summary",
			FeatureModels:   rawOverrides,
		}
		gotValid := NormalizeUserSettings(inValid)
		wantValid := UserSettings{
			Theme:           "tokyo-night",
			UILanguage:      "ja",
			AgentLanguage:   "en",
			DefaultMode:     "ask_plan",
			SendKey:         "ctrl_enter",
			ThinkingDisplay: "always_expanded",
			FontScale:       "comfortable",
			NotifyLevel:     "attention",
			NotifyDetail:    "summary",
			FeatureModels: map[string]FeatureModelOverride{
				FeatureSlotChat: {Engine: "eng-main", Model: "model-a", BehaviorProfile: "prof-a", Effort: "high"},
			},
		}
		assertUserSettingsEqual(t, gotValid, wantValid)
		if _, ok := rawOverrides["unknown_slot"]; !ok {
			t.Fatal("NormalizeUserSettings mutated caller input map")
		}
	})

	t.Run("CloneUserSettings", func(t *testing.T) {
		orig := DefaultUserSettings()
		orig.Theme = "gruvbox-dark"
		orig.HideFlowSessions = false
		orig.FeatureModels[FeatureSlotChat] = FeatureModelOverride{Engine: "eng", Model: "model-x", BehaviorProfile: "base", Effort: "medium"}

		cloned := CloneUserSettings(orig)
		assertUserSettingsEqual(t, cloned, orig)

		cloned.Theme = "system"
		cloned.HideFlowSessions = true
		cloned.FeatureModels[FeatureSlotChat] = FeatureModelOverride{Model: "mutated"}
		cloned.FeatureModels[FeatureSlotArchitect] = FeatureModelOverride{Model: "added"}
		delete(cloned.FeatureModels, FeatureSlotFlowAgent)

		if orig.Theme != "gruvbox-dark" || orig.HideFlowSessions {
			t.Fatalf("mutating clone affected original scalars: %+v", orig)
		}
		if len(orig.FeatureModels) != 1 || orig.FeatureModels[FeatureSlotChat].Model != "model-x" {
			t.Fatalf("mutating clone affected original FeatureModels: %+v", orig.FeatureModels)
		}

		nilOrig := UserSettings{Theme: "system", FeatureModels: nil}
		nilClone := CloneUserSettings(nilOrig)
		if nilClone.FeatureModels == nil || len(nilClone.FeatureModels) != 0 {
			t.Fatalf("CloneUserSettings(nil map) = %#v, want non-nil empty map", nilClone.FeatureModels)
		}
		nilClone.FeatureModels[FeatureSlotChat] = FeatureModelOverride{Model: "m1"}
		if nilOrig.FeatureModels != nil {
			t.Fatalf("mutating nilClone affected nilOrig: %#v", nilOrig.FeatureModels)
		}
	})
}

func TestUserSettingsReviewSwarmAndPluginEnabledNormalizeClone(t *testing.T) {
	t.Run("NormalizeUserSettings prunes invalid plugin IDs and preserves review flag", func(t *testing.T) {
		in := DefaultUserSettings()
		in.ReviewSwarmEnabled = false
		in.PluginEnabled = map[string]bool{
			"good-plugin":   true,
			"good.plugin_2": false,
			"Bad_Upper":     true,
			"-leading-dash": true,
			"":              true,
			"with space":    true,
		}
		got := NormalizeUserSettings(in)
		if got.ReviewSwarmEnabled {
			t.Fatal("NormalizeUserSettings reset ReviewSwarmEnabled to true, want explicit false preserved")
		}
		wantPlugins := map[string]bool{"good-plugin": true, "good.plugin_2": false}
		if len(got.PluginEnabled) != len(wantPlugins) {
			t.Fatalf("PluginEnabled = %+v, want %+v", got.PluginEnabled, wantPlugins)
		}
		for id, wantEnabled := range wantPlugins {
			gotEnabled, ok := got.PluginEnabled[id]
			if !ok || gotEnabled != wantEnabled {
				t.Fatalf("PluginEnabled[%q] = (%v, %v), want (%v, true)", id, gotEnabled, ok, wantEnabled)
			}
		}
		if len(in.PluginEnabled) != 6 {
			t.Fatalf("NormalizeUserSettings mutated caller PluginEnabled map: %+v", in.PluginEnabled)
		}
	})

	t.Run("CloneUserSettings deep copies PluginEnabled", func(t *testing.T) {
		orig := DefaultUserSettings()
		orig.ReviewSwarmEnabled = false
		orig.PluginEnabled["alpha-plugin"] = true

		cloned := CloneUserSettings(orig)
		if cloned.ReviewSwarmEnabled {
			t.Fatal("clone lost ReviewSwarmEnabled=false")
		}
		if !cloned.PluginEnabled["alpha-plugin"] {
			t.Fatalf("clone PluginEnabled = %+v, want alpha-plugin=true", cloned.PluginEnabled)
		}
		cloned.PluginEnabled["alpha-plugin"] = false
		cloned.PluginEnabled["beta-plugin"] = true
		if !orig.PluginEnabled["alpha-plugin"] || len(orig.PluginEnabled) != 1 {
			t.Fatalf("mutating clone affected original PluginEnabled: %+v", orig.PluginEnabled)
		}

		nilOrig := UserSettings{Theme: "system"}
		nilClone := CloneUserSettings(nilOrig)
		if nilClone.PluginEnabled == nil || len(nilClone.PluginEnabled) != 0 {
			t.Fatalf("CloneUserSettings(nil PluginEnabled) = %#v, want non-nil empty map", nilClone.PluginEnabled)
		}
		nilClone.PluginEnabled["gamma-plugin"] = true
		if nilOrig.PluginEnabled != nil {
			t.Fatalf("mutating nilClone affected nilOrig: %#v", nilOrig.PluginEnabled)
		}
	})
}

func TestUserSettingsConcurrencyValidation(t *testing.T) {
	t.Run("DefaultUserSettings concurrency defaults are zero", func(t *testing.T) {
		got := DefaultUserSettings()
		if got.MaxWarmWorkers != 0 || got.LightConcurrency != 0 || got.HeavyConcurrency != 0 {
			t.Fatalf("DefaultUserSettings concurrency = (%d, %d, %d), want (0, 0, 0)",
				got.MaxWarmWorkers, got.LightConcurrency, got.HeavyConcurrency)
		}
		if MaxUserWarmWorkers != 16 || MaxUserLightConcurrency != 16 || MaxUserHeavyConcurrency != 4 {
			t.Fatalf("concurrency max bounds = (%d, %d, %d), want (16, 16, 4)",
				MaxUserWarmWorkers, MaxUserLightConcurrency, MaxUserHeavyConcurrency)
		}
	})

	t.Run("validators exact boundary values", func(t *testing.T) {
		validators := []struct {
			name string
			fn   func(int) bool
			max  int
		}{
			{"IsValidMaxWarmWorkers", IsValidMaxWarmWorkers, MaxUserWarmWorkers},
			{"IsValidLightConcurrency", IsValidLightConcurrency, MaxUserLightConcurrency},
			{"IsValidHeavyConcurrency", IsValidHeavyConcurrency, MaxUserHeavyConcurrency},
		}
		for _, v := range validators {
			t.Run(v.name, func(t *testing.T) {
				cases := []struct {
					in   int
					want bool
				}{
					{-100, false},
					{-1, false},
					{0, true},
					{1, true},
					{v.max - 1, true},
					{v.max, true},
					{v.max + 1, false},
					{v.max + 100, false},
				}
				for _, tc := range cases {
					if got := v.fn(tc.in); got != tc.want {
						t.Fatalf("%s(%d) = %v, want %v", v.name, tc.in, got, tc.want)
					}
				}
			})
		}
	})

	t.Run("NormalizeUserSettings resets out-of-range and preserves valid values", func(t *testing.T) {
		cases := []struct {
			name      string
			inWarm    int
			inLight   int
			inHeavy   int
			wantWarm  int
			wantLight int
			wantHeavy int
		}{
			{"all zeros inherited", 0, 0, 0, 0, 0, 0},
			{"all min positive preserved", 1, 1, 1, 1, 1, 1},
			{"all max bounds preserved", MaxUserWarmWorkers, MaxUserLightConcurrency, MaxUserHeavyConcurrency, MaxUserWarmWorkers, MaxUserLightConcurrency, MaxUserHeavyConcurrency},
			{"all negative reset to zero", -1, -5, -1, 0, 0, 0},
			{"all above max reset to zero", MaxUserWarmWorkers + 1, MaxUserLightConcurrency + 1, MaxUserHeavyConcurrency + 1, 0, 0, 0},
			{"mixed valid warm with invalid light and heavy", MaxUserWarmWorkers, MaxUserLightConcurrency + 1, -1, MaxUserWarmWorkers, 0, 0},
			{"mixed invalid warm with valid light and heavy", -1, 6, MaxUserHeavyConcurrency, 0, 6, MaxUserHeavyConcurrency},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				in := DefaultUserSettings()
				in.Theme = "tokyo-night"
				in.MaxWarmWorkers = tc.inWarm
				in.LightConcurrency = tc.inLight
				in.HeavyConcurrency = tc.inHeavy

				got := NormalizeUserSettings(in)
				want := DefaultUserSettings()
				want.Theme = "tokyo-night"
				want.MaxWarmWorkers = tc.wantWarm
				want.LightConcurrency = tc.wantLight
				want.HeavyConcurrency = tc.wantHeavy
				assertUserSettingsEqual(t, got, want)
			})
		}

		orig := DefaultUserSettings()
		orig.MaxWarmWorkers = 5
		orig.LightConcurrency = 8
		orig.HeavyConcurrency = 2
		assertUserSettingsEqual(t, CloneUserSettings(orig), orig)
	})
}

func TestUserSettingsRetentionValidationAndEffectiveTTL(t *testing.T) {
	t.Run("DefaultUserSettings retention defaults are zero and constants match spec", func(t *testing.T) {
		got := DefaultUserSettings()
		if got.FlowSessionRetentionHours != 0 ||
			got.FlowNodeRetentionHours != 0 ||
			got.FlowNodeAutoDismissHours != 0 ||
			got.SessionAutoArchiveHours != 0 {
			t.Fatalf("DefaultUserSettings retention = (%d, %d, %d, %d), want (0, 0, 0, 0)",
				got.FlowSessionRetentionHours, got.FlowNodeRetentionHours,
				got.FlowNodeAutoDismissHours, got.SessionAutoArchiveHours)
		}
		if DefaultFlowSessionRetentionHours != 72 || MaxUserFlowSessionRetentionHours != 2160 ||
			DefaultFlowNodeRetentionHours != 168 || MaxUserFlowNodeRetentionHours != 2160 ||
			DefaultFlowNodeAutoDismissHours != 24 || MaxUserFlowNodeAutoDismissHours != 720 ||
			DefaultSessionAutoArchiveHours != 0 || MaxUserSessionAutoArchiveHours != 8760 {
			t.Fatalf("retention constants mismatch: flowSess=(%d,%d) flowNode=(%d,%d) autoDismiss=(%d,%d) autoArchive=(%d,%d)",
				DefaultFlowSessionRetentionHours, MaxUserFlowSessionRetentionHours,
				DefaultFlowNodeRetentionHours, MaxUserFlowNodeRetentionHours,
				DefaultFlowNodeAutoDismissHours, MaxUserFlowNodeAutoDismissHours,
				DefaultSessionAutoArchiveHours, MaxUserSessionAutoArchiveHours)
		}
	})

	t.Run("validators exact boundary values", func(t *testing.T) {
		validators := []struct {
			name string
			fn   func(int) bool
			max  int
		}{
			{"IsValidFlowSessionRetentionHours", IsValidFlowSessionRetentionHours, MaxUserFlowSessionRetentionHours},
			{"IsValidFlowNodeRetentionHours", IsValidFlowNodeRetentionHours, MaxUserFlowNodeRetentionHours},
			{"IsValidFlowNodeAutoDismissHours", IsValidFlowNodeAutoDismissHours, MaxUserFlowNodeAutoDismissHours},
			{"IsValidSessionAutoArchiveHours", IsValidSessionAutoArchiveHours, MaxUserSessionAutoArchiveHours},
		}
		for _, v := range validators {
			t.Run(v.name, func(t *testing.T) {
				cases := []struct {
					in   int
					want bool
				}{
					{-100, false},
					{-1, false},
					{0, true},
					{1, true},
					{v.max - 1, true},
					{v.max, true},
					{v.max + 1, false},
					{v.max + 100, false},
				}
				for _, tc := range cases {
					if got := v.fn(tc.in); got != tc.want {
						t.Fatalf("%s(%d) = %v, want %v", v.name, tc.in, got, tc.want)
					}
				}
			})
		}
	})

	t.Run("NormalizeUserSettings resets out-of-range and preserves valid retention values", func(t *testing.T) {
		cases := []struct {
			name          string
			inFlowSess    int
			inFlowNode    int
			inAutoDismiss int
			inAutoArchive int
			wantFlowSess  int
			wantFlowNode  int
			wantDismiss   int
			wantArchive   int
		}{
			{"all zeros", 0, 0, 0, 0, 0, 0, 0, 0},
			{"all min positive", 1, 1, 1, 1, 1, 1, 1, 1},
			{
				"all exact max bounds",
				MaxUserFlowSessionRetentionHours, MaxUserFlowNodeRetentionHours, MaxUserFlowNodeAutoDismissHours, MaxUserSessionAutoArchiveHours,
				MaxUserFlowSessionRetentionHours, MaxUserFlowNodeRetentionHours, MaxUserFlowNodeAutoDismissHours, MaxUserSessionAutoArchiveHours,
			},
			{"all negative reset to zero", -1, -24, -1, -100, 0, 0, 0, 0},
			{
				"all above max reset to zero",
				MaxUserFlowSessionRetentionHours + 1, MaxUserFlowNodeRetentionHours + 1, MaxUserFlowNodeAutoDismissHours + 1, MaxUserSessionAutoArchiveHours + 1,
				0, 0, 0, 0,
			},
			{
				"mixed valid and invalid",
				48, MaxUserFlowNodeRetentionHours + 1, -1, 720,
				48, 0, 0, 720,
			},
			{
				"mixed invalid and valid",
				-1, 336, MaxUserFlowNodeAutoDismissHours, MaxUserSessionAutoArchiveHours + 1,
				0, 336, MaxUserFlowNodeAutoDismissHours, 0,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				in := DefaultUserSettings()
				in.Theme = "tokyo-night"
				in.FlowSessionRetentionHours = tc.inFlowSess
				in.FlowNodeRetentionHours = tc.inFlowNode
				in.FlowNodeAutoDismissHours = tc.inAutoDismiss
				in.SessionAutoArchiveHours = tc.inAutoArchive

				got := NormalizeUserSettings(in)
				want := DefaultUserSettings()
				want.Theme = "tokyo-night"
				want.FlowSessionRetentionHours = tc.wantFlowSess
				want.FlowNodeRetentionHours = tc.wantFlowNode
				want.FlowNodeAutoDismissHours = tc.wantDismiss
				want.SessionAutoArchiveHours = tc.wantArchive
				assertUserSettingsEqual(t, got, want)
			})
		}
	})

	t.Run("CloneUserSettings preserves all 4 retention fields independently", func(t *testing.T) {
		orig := DefaultUserSettings()
		orig.FlowSessionRetentionHours = 96
		orig.FlowNodeRetentionHours = 240
		orig.FlowNodeAutoDismissHours = 12
		orig.SessionAutoArchiveHours = 360

		cloned := CloneUserSettings(orig)
		assertUserSettingsEqual(t, cloned, orig)

		cloned.FlowSessionRetentionHours = 1
		cloned.FlowNodeRetentionHours = 2
		cloned.FlowNodeAutoDismissHours = 3
		cloned.SessionAutoArchiveHours = 4
		if orig.FlowSessionRetentionHours != 96 ||
			orig.FlowNodeRetentionHours != 240 ||
			orig.FlowNodeAutoDismissHours != 12 ||
			orig.SessionAutoArchiveHours != 360 {
			t.Fatalf("mutating clone affected original retention fields: %+v", orig)
		}
	})

	t.Run("Effective retention TTL helpers", func(t *testing.T) {
		def := DefaultUserSettings()
		if got := EffectiveFlowSessionRetentionSec(def); got != 72*3600 {
			t.Fatalf("EffectiveFlowSessionRetentionSec(default) = %d, want %d", got, 72*3600)
		}
		if got := EffectiveFlowNodeRetentionSec(def); got != 168*3600 {
			t.Fatalf("EffectiveFlowNodeRetentionSec(default) = %d, want %d", got, 168*3600)
		}
		if got := EffectiveFlowNodeAutoDismissSec(def); got != 24*3600 {
			t.Fatalf("EffectiveFlowNodeAutoDismissSec(default) = %d, want %d", got, 24*3600)
		}
		if got := EffectiveSessionAutoArchiveSec(def); got != 0 {
			t.Fatalf("EffectiveSessionAutoArchiveSec(default) = %d, want 0", got)
		}

		// Negative values also fall back to defaults.
		neg := UserSettings{
			FlowSessionRetentionHours: -1,
			FlowNodeRetentionHours:    -5,
			FlowNodeAutoDismissHours:  -10,
			SessionAutoArchiveHours:   -20,
		}
		if got := EffectiveFlowSessionRetentionSec(neg); got != 72*3600 {
			t.Fatalf("EffectiveFlowSessionRetentionSec(-1) = %d, want %d", got, 72*3600)
		}
		if got := EffectiveFlowNodeRetentionSec(neg); got != 168*3600 {
			t.Fatalf("EffectiveFlowNodeRetentionSec(-5) = %d, want %d", got, 168*3600)
		}
		if got := EffectiveFlowNodeAutoDismissSec(neg); got != 24*3600 {
			t.Fatalf("EffectiveFlowNodeAutoDismissSec(-10) = %d, want %d", got, 24*3600)
		}
		if got := EffectiveSessionAutoArchiveSec(neg); got != 0 {
			t.Fatalf("EffectiveSessionAutoArchiveSec(-20) = %d, want 0", got)
		}

		// Positive values return exact N * 3600.
		for _, hours := range []int{1, 12, 48, 168, 720} {
			s := UserSettings{
				FlowSessionRetentionHours: hours,
				FlowNodeRetentionHours:    hours,
				FlowNodeAutoDismissHours:  hours,
				SessionAutoArchiveHours:   hours,
			}
			want := int64(hours) * 3600
			if got := EffectiveFlowSessionRetentionSec(s); got != want {
				t.Fatalf("EffectiveFlowSessionRetentionSec(%d) = %d, want %d", hours, got, want)
			}
			if got := EffectiveFlowNodeRetentionSec(s); got != want {
				t.Fatalf("EffectiveFlowNodeRetentionSec(%d) = %d, want %d", hours, got, want)
			}
			if got := EffectiveFlowNodeAutoDismissSec(s); got != want {
				t.Fatalf("EffectiveFlowNodeAutoDismissSec(%d) = %d, want %d", hours, got, want)
			}
			if got := EffectiveSessionAutoArchiveSec(s); got != want {
				t.Fatalf("EffectiveSessionAutoArchiveSec(%d) = %d, want %d", hours, got, want)
			}
		}
		maxSettings := UserSettings{
			FlowSessionRetentionHours: MaxUserFlowSessionRetentionHours,
			FlowNodeRetentionHours:    MaxUserFlowNodeRetentionHours,
			FlowNodeAutoDismissHours:  MaxUserFlowNodeAutoDismissHours,
			SessionAutoArchiveHours:   MaxUserSessionAutoArchiveHours,
		}
		if got := EffectiveFlowSessionRetentionSec(maxSettings); got != int64(MaxUserFlowSessionRetentionHours)*3600 {
			t.Fatalf("EffectiveFlowSessionRetentionSec(max) = %d, want %d", got, int64(MaxUserFlowSessionRetentionHours)*3600)
		}
		if got := EffectiveFlowNodeRetentionSec(maxSettings); got != int64(MaxUserFlowNodeRetentionHours)*3600 {
			t.Fatalf("EffectiveFlowNodeRetentionSec(max) = %d, want %d", got, int64(MaxUserFlowNodeRetentionHours)*3600)
		}
		if got := EffectiveFlowNodeAutoDismissSec(maxSettings); got != int64(MaxUserFlowNodeAutoDismissHours)*3600 {
			t.Fatalf("EffectiveFlowNodeAutoDismissSec(max) = %d, want %d", got, int64(MaxUserFlowNodeAutoDismissHours)*3600)
		}
		if got := EffectiveSessionAutoArchiveSec(maxSettings); got != int64(MaxUserSessionAutoArchiveHours)*3600 {
			t.Fatalf("EffectiveSessionAutoArchiveSec(max) = %d, want %d", got, int64(MaxUserSessionAutoArchiveHours)*3600)
		}
	})
}

func newFeatureBindingTestBundle(t *testing.T) *Bundle {
	t.Helper()
	d, e, r := minimalValidBundle(t)
	e.Engines["eng-alt"] = EngineSpec{Command: "acp-alt"}
	visionTrue := true
	r.DisallowModels = []string{"banned-*", "vendor/**/legacy-*"}
	r.Roles = map[RoleID]RoleBinding{
		RoleImplementer: {Engine: "eng", Model: "m-impl", DefaultEffort: "medium", BehaviorProfile: "base"},
		RoleArchitect:   {Engine: "eng", Model: "m-arch", DefaultEffort: "high", BehaviorProfile: "base"},
		RoleReviewer:    {Engine: "eng", Model: "m-rev", DefaultEffort: "high", BehaviorProfile: "ro"},
		RoleFast:        {Engine: "eng", Model: "m-fast", DefaultEffort: "low", BehaviorProfile: "base"},
	}
	r.Models = []ModelCatalogEntry{
		{Engine: "eng", Model: "m-impl", BehaviorProfile: "base", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
		{Engine: "eng-alt", Model: "m-cat", BehaviorProfile: "alt", Efforts: []string{"low", "medium"}, DefaultEffort: "low", Vision: &visionTrue},
		{Engine: "eng-alt", Model: "m-effortless", BehaviorProfile: "alt", Efforts: []string{}},
	}
	altProf := baseRawProfile("alt")
	roProf := baseRawProfile("ro")
	roProf.EditStrategy.Mode = strPtr("read_only")
	profiles, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base"), altProf, roProf})
	if err != nil {
		t.Fatalf("ResolveAndValidateAll: %v", err)
	}
	return &Bundle{Daemon: d, Engines: e, Routing: r, Profiles: profiles}
}

func TestResolveFeatureBinding(t *testing.T) {
	t.Run("nil bundle, invalid slot, and missing baseline role return ok=false", func(t *testing.T) {
		eff, base, overridden, stale, ok := ResolveFeatureBinding(nil, DefaultUserSettings(), FeatureSlotChat)
		if ok || overridden || stale != "" || eff != (RoleBinding{}) || base != (RoleBinding{}) {
			t.Fatalf("nil bundle = (%+v, %+v, %v, %q, %v), want zero and ok=false", eff, base, overridden, stale, ok)
		}
		b := newFeatureBindingTestBundle(t)
		eff, base, overridden, stale, ok = ResolveFeatureBinding(b, DefaultUserSettings(), "unknown_slot")
		if ok || overridden || stale != "" || eff != (RoleBinding{}) || base != (RoleBinding{}) {
			t.Fatalf("invalid slot = (%+v, %+v, %v, %q, %v), want zero and ok=false", eff, base, overridden, stale, ok)
		}
		delete(b.Routing.Roles, RoleArchitect)
		eff, base, overridden, stale, ok = ResolveFeatureBinding(b, DefaultUserSettings(), FeatureSlotArchitect)
		if ok || overridden || stale != "" || eff != (RoleBinding{}) || base != (RoleBinding{}) {
			t.Fatalf("missing architect role = (%+v, %+v, %v, %q, %v), want ok=false", eff, base, overridden, stale, ok)
		}
		delete(b.Routing.Roles, RoleImplementer)
		eff, base, overridden, stale, ok = ResolveFeatureBinding(b, DefaultUserSettings(), FeatureSlotChat)
		if ok || overridden || stale != "" || eff != (RoleBinding{}) || base != (RoleBinding{}) {
			t.Fatalf("missing implementer role = (%+v, %+v, %v, %q, %v), want ok=false", eff, base, overridden, stale, ok)
		}
	})

	t.Run("no override or empty model returns baseline", func(t *testing.T) {
		b := newFeatureBindingTestBundle(t)
		settings := DefaultUserSettings()
		settings.FeatureModels[FeatureSlotFlowAgent] = FeatureModelOverride{Engine: "eng-alt", Model: "   "}

		for _, tc := range []struct {
			slot     string
			wantBase RoleBinding
		}{
			{FeatureSlotChat, b.Routing.Roles[RoleImplementer]},
			{FeatureSlotFlowAgent, b.Routing.Roles[RoleImplementer]},
			{FeatureSlotArchitect, b.Routing.Roles[RoleArchitect]},
		} {
			eff, base, overridden, stale, ok := ResolveFeatureBinding(b, settings, tc.slot)
			if !ok || overridden || stale != "" || eff != tc.wantBase || base != tc.wantBase {
				t.Fatalf("slot %s = (%+v, %+v, %v, %q, %v), want baseline %+v", tc.slot, eff, base, overridden, stale, ok, tc.wantBase)
			}
		}
	})

	t.Run("valid explicit override", func(t *testing.T) {
		b := newFeatureBindingTestBundle(t)
		settings := DefaultUserSettings()
		settings.FeatureModels[FeatureSlotChat] = FeatureModelOverride{
			Engine: "eng-alt", Model: "m-cat", BehaviorProfile: "base", Effort: "medium",
		}
		eff, base, overridden, stale, ok := ResolveFeatureBinding(b, settings, FeatureSlotChat)
		wantEff := RoleBinding{Engine: "eng-alt", Model: "m-cat", DefaultEffort: "medium", BehaviorProfile: "base", Vision: true}
		if !ok || !overridden || stale != "" || eff != wantEff || base != b.Routing.Roles[RoleImplementer] {
			t.Fatalf("explicit catalog override = (%+v, %+v, %v, %q, %v), want eff=%+v", eff, base, overridden, stale, ok, wantEff)
		}

		// Explicit override for non-catalog model succeeds when engine and profile are configured.
		settings.FeatureModels[FeatureSlotArchitect] = FeatureModelOverride{
			Engine: "eng-alt", Model: "m-custom", BehaviorProfile: "alt", Effort: "xhigh",
		}
		eff, base, overridden, stale, ok = ResolveFeatureBinding(b, settings, FeatureSlotArchitect)
		wantArch := RoleBinding{Engine: "eng-alt", Model: "m-custom", DefaultEffort: "xhigh", BehaviorProfile: "alt", Vision: false}
		if !ok || !overridden || stale != "" || eff != wantArch || base != b.Routing.Roles[RoleArchitect] {
			t.Fatalf("explicit non-catalog override = (%+v, %+v, %v, %q, %v), want eff=%+v", eff, base, overridden, stale, ok, wantArch)
		}
	})

	t.Run("engine and profile inferred from model catalog", func(t *testing.T) {
		b := newFeatureBindingTestBundle(t)
		settings := DefaultUserSettings()
		settings.FeatureModels[FeatureSlotFlowAgent] = FeatureModelOverride{Model: "m-cat"}
		eff, base, overridden, stale, ok := ResolveFeatureBinding(b, settings, FeatureSlotFlowAgent)
		wantEff := RoleBinding{Engine: "eng-alt", Model: "m-cat", DefaultEffort: "low", BehaviorProfile: "alt", Vision: true}
		if !ok || !overridden || stale != "" || eff != wantEff || base != b.Routing.Roles[RoleImplementer] {
			t.Fatalf("catalog inference = (%+v, %+v, %v, %q, %v), want eff=%+v", eff, base, overridden, stale, ok, wantEff)
		}
	})
}

func TestResolveFeatureBindingFallbacks(t *testing.T) {
	t.Run("disallow_models globstar rejection falls back to baseline", func(t *testing.T) {
		for _, model := range []string{"banned-v1", "vendor/a/b/legacy-v2"} {
			b := newFeatureBindingTestBundle(t)
			settings := DefaultUserSettings()
			settings.FeatureModels[FeatureSlotChat] = FeatureModelOverride{
				Engine: "eng", Model: model, BehaviorProfile: "base",
			}
			eff, base, overridden, stale, ok := ResolveFeatureBinding(b, settings, FeatureSlotChat)
			wantBase := b.Routing.Roles[RoleImplementer]
			if !ok || overridden || eff != wantBase || base != wantBase || !strings.Contains(stale, "disallowed") {
				t.Fatalf("disallow model %q = (%+v, %+v, %v, %q, %v), want fallback with disallowed staleReason", model, eff, base, overridden, stale, ok)
			}
		}

		// Invalid disallow glob pattern fails closed to baseline with non-empty staleReason.
		b := newFeatureBindingTestBundle(t)
		b.Routing.DisallowModels = []string{"[unclosed"}
		settings := DefaultUserSettings()
		settings.FeatureModels[FeatureSlotChat] = FeatureModelOverride{
			Engine: "eng", Model: "m-impl", BehaviorProfile: "base",
		}
		eff, base, overridden, stale, ok := ResolveFeatureBinding(b, settings, FeatureSlotChat)
		wantBase := b.Routing.Roles[RoleImplementer]
		if !ok || overridden || eff != wantBase || base != wantBase || stale == "" {
			t.Fatalf("invalid disallow glob = (%+v, %+v, %v, %q, %v), want fallback with staleReason", eff, base, overridden, stale, ok)
		}
	})

	t.Run("missing engine, missing profile, read_only profile, and invalid/unsupported effort", func(t *testing.T) {
		cases := []struct {
			name       string
			mutate     func(*Bundle)
			override   FeatureModelOverride
			wantSubstr string
		}{
			{
				name:       "unresolvable engine for non-catalog model",
				override:   FeatureModelOverride{Model: "m-unlisted", BehaviorProfile: "base"},
				wantSubstr: "engine could not be resolved",
			},
			{
				name:       "unconfigured engine",
				override:   FeatureModelOverride{Engine: "ghost-engine", Model: "m-unlisted", BehaviorProfile: "base"},
				wantSubstr: `engine "ghost-engine" is not configured`,
			},
			{
				name:       "unresolvable behavior profile for non-catalog model",
				override:   FeatureModelOverride{Engine: "eng", Model: "m-unlisted"},
				wantSubstr: "behavior profile could not be resolved",
			},
			{
				name:       "unconfigured behavior profile",
				override:   FeatureModelOverride{Engine: "eng", Model: "m-unlisted", BehaviorProfile: "ghost-profile"},
				wantSubstr: `behavior profile "ghost-profile" is not configured`,
			},
			{
				name:       "read_only explicit profile rejected",
				override:   FeatureModelOverride{Engine: "eng", Model: "m-impl", BehaviorProfile: "ro"},
				wantSubstr: "read_only",
			},
			{
				name: "read_only catalog-inferred profile rejected",
				mutate: func(b *Bundle) {
					b.Routing.Models = append(b.Routing.Models, ModelCatalogEntry{
						Engine: "eng", Model: "m-ro-only", BehaviorProfile: "ro",
					})
				},
				override:   FeatureModelOverride{Model: "m-ro-only"},
				wantSubstr: "read_only",
			},
			{
				name:       "invalid effort enum rejected",
				override:   FeatureModelOverride{Engine: "eng", Model: "m-impl", BehaviorProfile: "base", Effort: "turbo"},
				wantSubstr: `effort "turbo" is invalid`,
			},
			{
				name:       "effort unsupported by catalog model",
				override:   FeatureModelOverride{Engine: "eng-alt", Model: "m-cat", BehaviorProfile: "alt", Effort: "xhigh"},
				wantSubstr: `effort "xhigh" is not supported`,
			},
			{
				name:       "effort specified on effortless catalog model",
				override:   FeatureModelOverride{Engine: "eng-alt", Model: "m-effortless", BehaviorProfile: "alt", Effort: "high"},
				wantSubstr: `effort "high" is not supported`,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				b := newFeatureBindingTestBundle(t)
				if tc.mutate != nil {
					tc.mutate(b)
				}
				settings := DefaultUserSettings()
				settings.FeatureModels[FeatureSlotChat] = tc.override

				eff, base, overridden, stale, ok := ResolveFeatureBinding(b, settings, FeatureSlotChat)
				wantBase := b.Routing.Roles[RoleImplementer]
				if !ok {
					t.Fatalf("ok = false, want true")
				}
				if overridden {
					t.Fatalf("overridden = true, want false (eff=%+v)", eff)
				}
				if eff != wantBase || base != wantBase {
					t.Fatalf("eff=%+v base=%+v, want both equal to baseline %+v", eff, base, wantBase)
				}
				if stale == "" || !strings.Contains(stale, tc.wantSubstr) {
					t.Fatalf("staleReason = %q, want substring %q", stale, tc.wantSubstr)
				}
			})
		}
	})
}

func TestMaxEffortLevelRoutingAndFeatureBinding(t *testing.T) {
	t.Run("ValidateRoutingStandalone accepts max effort in roles, optional_profiles, and model catalog", func(t *testing.T) {
		_, _, r := minimalValidBundle(t)
		r.Roles[RoleArchitect] = RoleBinding{
			Engine:          "eng",
			Model:           "m-max",
			DefaultEffort:   "max",
			BehaviorProfile: "base",
		}
		r.Roles[RoleImplementer] = RoleBinding{
			Engine:          "eng",
			Model:           "m-max",
			DefaultEffort:   "xhigh",
			BehaviorProfile: "base",
		}
		r.OptionalProfiles = map[string]RoleBinding{
			"deep_think": {
				Engine:          "eng",
				Model:           "m-max",
				DefaultEffort:   "max",
				BehaviorProfile: "base",
			},
		}
		r.Models = []ModelCatalogEntry{
			{
				Model:           "m-max",
				DisplayName:     "Model Max",
				Engine:          "eng",
				BehaviorProfile: "base",
				Efforts:         []string{"low", "medium", "high", "xhigh", "max"},
				DefaultEffort:   "max",
			},
			{
				Model:           "m-max-only",
				DisplayName:     "Model Max Only",
				Engine:          "eng",
				BehaviorProfile: "base",
				Efforts:         []string{"max"},
			},
		}

		if err := ValidateRoutingStandalone(&r); err != nil {
			t.Fatalf("ValidateRoutingStandalone with max effort: %v", err)
		}
		if r.Models[0].DefaultEffort != "max" {
			t.Fatalf("Models[0].DefaultEffort = %q, want max", r.Models[0].DefaultEffort)
		}
		wantEfforts := []string{"low", "medium", "high", "xhigh", "max"}
		if !slices.Equal(r.Models[0].Efforts, wantEfforts) {
			t.Fatalf("Models[0].Efforts = %v, want %v", r.Models[0].Efforts, wantEfforts)
		}
		if r.Models[1].DefaultEffort != "max" {
			t.Fatalf("Models[1].DefaultEffort = %q, want max normalized from Efforts[0]", r.Models[1].DefaultEffort)
		}
	})

	t.Run("ValidateRoutingStandalone rejects unsupported max and lists valid levels on invalid effort", func(t *testing.T) {
		_, _, rUnsupported := minimalValidBundle(t)
		rUnsupported.Roles[RoleArchitect] = RoleBinding{
			Engine:          "eng",
			Model:           "m-no-max",
			DefaultEffort:   "max",
			BehaviorProfile: "base",
		}
		rUnsupported.Models = []ModelCatalogEntry{
			{
				Model:           "m-no-max",
				Engine:          "eng",
				BehaviorProfile: "base",
				Efforts:         []string{"low", "medium", "high", "xhigh"},
			},
		}
		err := ValidateRoutingStandalone(&rUnsupported)
		if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "not in catalog efforts") {
			t.Fatalf("unsupported max role err = %v, want ErrInvalidConfig with not in catalog efforts", err)
		}

		_, _, rBadRole := minimalValidBundle(t)
		b := rBadRole.Roles[RoleFast]
		b.DefaultEffort = "extreme"
		rBadRole.Roles[RoleFast] = b
		err = ValidateRoutingStandalone(&rBadRole)
		if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "low|medium|high|xhigh|max") {
			t.Fatalf("invalid role default_effort err = %v, want ErrInvalidConfig listing low|medium|high|xhigh|max", err)
		}

		_, _, rBadCat := minimalValidBundle(t)
		rBadCat.Models = []ModelCatalogEntry{
			{
				Model:           "m-bad",
				Engine:          "eng",
				BehaviorProfile: "base",
				Efforts:         []string{"low", "extreme"},
			},
		}
		err = ValidateRoutingStandalone(&rBadCat)
		if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "low|medium|high|xhigh|max") {
			t.Fatalf("invalid catalog effort err = %v, want ErrInvalidConfig listing low|medium|high|xhigh|max", err)
		}
	})

	t.Run("ResolveFeatureBinding accepts max effort for catalog and non-catalog overrides", func(t *testing.T) {
		b := newFeatureBindingTestBundle(t)
		visionTrue := true
		b.Routing.Models = append(b.Routing.Models, ModelCatalogEntry{
			Engine:          "eng-alt",
			Model:           "m-max",
			BehaviorProfile: "alt",
			Efforts:         []string{"low", "medium", "high", "xhigh", "max"},
			DefaultEffort:   "max",
			Vision:          &visionTrue,
		})

		settings := DefaultUserSettings()
		settings.FeatureModels[FeatureSlotChat] = FeatureModelOverride{
			Engine:          "eng-alt",
			Model:           "m-max",
			BehaviorProfile: "base",
			Effort:          "max",
		}
		eff, base, overridden, stale, ok := ResolveFeatureBinding(b, settings, FeatureSlotChat)
		wantChat := RoleBinding{
			Engine:          "eng-alt",
			Model:           "m-max",
			DefaultEffort:   "max",
			BehaviorProfile: "base",
			Vision:          true,
		}
		if !ok || !overridden || stale != "" || eff != wantChat || base != b.Routing.Roles[RoleImplementer] {
			t.Fatalf("explicit catalog max override = (%+v, %+v, %v, %q, %v), want eff=%+v", eff, base, overridden, stale, ok, wantChat)
		}

		// Catalog-inferred override inherits DefaultEffort="max".
		settings.FeatureModels[FeatureSlotFlowAgent] = FeatureModelOverride{Model: "m-max"}
		eff, base, overridden, stale, ok = ResolveFeatureBinding(b, settings, FeatureSlotFlowAgent)
		wantFlow := RoleBinding{
			Engine:          "eng-alt",
			Model:           "m-max",
			DefaultEffort:   "max",
			BehaviorProfile: "alt",
			Vision:          true,
		}
		if !ok || !overridden || stale != "" || eff != wantFlow || base != b.Routing.Roles[RoleImplementer] {
			t.Fatalf("inferred catalog max override = (%+v, %+v, %v, %q, %v), want eff=%+v", eff, base, overridden, stale, ok, wantFlow)
		}

		// Non-catalog model accepts explicit Effort="max".
		settings.FeatureModels[FeatureSlotArchitect] = FeatureModelOverride{
			Engine:          "eng-alt",
			Model:           "m-custom-max",
			BehaviorProfile: "alt",
			Effort:          "max",
		}
		eff, base, overridden, stale, ok = ResolveFeatureBinding(b, settings, FeatureSlotArchitect)
		wantArch := RoleBinding{
			Engine:          "eng-alt",
			Model:           "m-custom-max",
			DefaultEffort:   "max",
			BehaviorProfile: "alt",
			Vision:          false,
		}
		if !ok || !overridden || stale != "" || eff != wantArch || base != b.Routing.Roles[RoleArchitect] {
			t.Fatalf("non-catalog max override = (%+v, %+v, %v, %q, %v), want eff=%+v", eff, base, overridden, stale, ok, wantArch)
		}

		// Catalog model omitting max rejects Effort="max" cleanly with fallback to baseline.
		settings.FeatureModels[FeatureSlotChat] = FeatureModelOverride{
			Engine:          "eng-alt",
			Model:           "m-cat",
			BehaviorProfile: "alt",
			Effort:          "max",
		}
		eff, base, overridden, stale, ok = ResolveFeatureBinding(b, settings, FeatureSlotChat)
		wantBase := b.Routing.Roles[RoleImplementer]
		if !ok || overridden || eff != wantBase || base != wantBase || !strings.Contains(stale, `effort "max" is not supported`) {
			t.Fatalf("unsupported catalog max fallback = (%+v, %+v, %v, %q, %v), want baseline fallback", eff, base, overridden, stale, ok)
		}

		// Invalid effort reports updated valid effort list including max.
		settings.FeatureModels[FeatureSlotChat] = FeatureModelOverride{
			Engine:          "eng-alt",
			Model:           "m-max",
			BehaviorProfile: "alt",
			Effort:          "extreme",
		}
		eff, base, overridden, stale, ok = ResolveFeatureBinding(b, settings, FeatureSlotChat)
		if !ok || overridden || eff != wantBase || base != wantBase || !strings.Contains(stale, `effort "extreme" is invalid`) || !strings.Contains(stale, "low|medium|high|xhigh|max") {
			t.Fatalf("invalid effort fallback = (%+v, %+v, %v, %q, %v), want baseline fallback listing valid efforts", eff, base, overridden, stale, ok)
		}
	})
}

func TestLoadRawProfiles(t *testing.T) {
	dir := isolateXDGEnv(t)

	t.Run("valid multi-profile [[profiles]] file", func(t *testing.T) {
		p := writeTempFile(t, dir, "multi.toml", `
[[profiles]]
profile_id = "multi-base"
match_patterns = ["*base*"]

[profiles.prompt_overlay]
static_prefix_addendum = "Base rules."
dynamic_tail_reanchor = "Path: {worktree_path}"

[profiles.edit_strategy]
mode = "fuzzy_4stage"
max_single_edit_lines = 120
block_shell_file_mutation = true

[profiles.tool_preset]
preset = "standard"
tool_output_max_lines = 200

[profiles.context_policy]
prune_after_turns = 6
handoff_threshold_pct = 75
max_active_skills = 3

[profiles.engine_passthrough]
reasoning_trace_mode = "preserve_all"
cache_hint_mode = "implicit_prefix"

[profiles.workflow_policy]
require_plan_above_files = 3
max_same_error_before_replan = 2
review_strictness = "standard"
middleware = ["bridge-mw"]

[[profiles]]
profile_id = "multi-child"
inherits = "multi-base"

[profiles.edit_strategy]
mode = "read_only"
max_single_edit_lines = 50
`)
		got, err := LoadRawProfiles(p)
		if err != nil {
			t.Fatalf("LoadRawProfiles multi: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("len(got) = %d, want 2", len(got))
		}
		if got[0].ProfileID == nil || *got[0].ProfileID != "multi-base" || got[0].SourcePath != p {
			t.Fatalf("got[0] = %+v, want profile_id=multi-base source=%q", got[0], p)
		}
		if got[1].ProfileID == nil || *got[1].ProfileID != "multi-child" || got[1].Inherits == nil || *got[1].Inherits != "multi-base" || got[1].SourcePath != p {
			t.Fatalf("got[1] = %+v, want profile_id=multi-child inherits=multi-base source=%q", got[1], p)
		}

		d, e, r := minimalValidBundle(t)
		for _, role := range AllRequiredRoles {
			r.Roles[role] = RoleBinding{Engine: "eng", Model: "m1", BehaviorProfile: "multi-base"}
		}
		resolved, err := ResolveAndValidateAll(&d, &e, &r, got)
		if err != nil {
			t.Fatalf("ResolveAndValidateAll multi-profile file: %v", err)
		}
		child := resolved["multi-child"]
		if child.EditStrategy.Mode != "read_only" || child.EditStrategy.MaxSingleEditLines != 0 {
			t.Fatalf("multi-child edit_strategy = %+v, want read_only with MaxSingleEditLines=0", child.EditStrategy)
		}
		if !slices.Equal(child.WorkflowPolicy.Middleware, []string{"bridge-mw"}) {
			t.Fatalf("multi-child inherited middleware = %v, want [bridge-mw]", child.WorkflowPolicy.Middleware)
		}
	})

	t.Run("mixed top-level and [[profiles]] rejected", func(t *testing.T) {
		cases := []struct {
			name    string
			content string
			wantKey string
		}{
			{
				name:    "top-level profile_id with [[profiles]]",
				content: "profile_id = \"top\"\n\n[[profiles]]\nprofile_id = \"nested\"\n",
				wantKey: "profile_id",
			},
			{
				name:    "top-level section with [[profiles]]",
				content: "[edit_strategy]\nmode = \"fuzzy_4stage\"\n\n[[profiles]]\nprofile_id = \"nested\"\n",
				wantKey: "edit_strategy",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := writeTempFile(t, dir, strings.ReplaceAll(tc.name, " ", "_")+".toml", tc.content)
				_, err := LoadRawProfiles(p)
				if !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("err = %v, want ErrInvalidConfig", err)
				}
				if !strings.Contains(err.Error(), "cannot mix") || !strings.Contains(err.Error(), tc.wantKey) {
					t.Fatalf("err = %q, want cannot mix and %q", err.Error(), tc.wantKey)
				}
			})
		}
	})

	t.Run("empty [[profiles]] rejected", func(t *testing.T) {
		p := writeTempFile(t, dir, "empty_profiles.toml", "profiles = []\n")
		_, err := LoadRawProfiles(p)
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("err = %v, want ErrInvalidConfig", err)
		}
		if !strings.Contains(err.Error(), "non-empty") {
			t.Fatalf("err = %q, want non-empty message", err.Error())
		}
	})

	t.Run("missing or blank profile_id in [[profiles]] rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			content string
		}{
			{"missing", "[[profiles]]\ninherits = \"base\"\n"},
			{"blank", "[[profiles]]\nprofile_id = \"   \"\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := writeTempFile(t, dir, "missing_id_"+tc.name+".toml", tc.content)
				_, err := LoadRawProfiles(p)
				if !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("err = %v, want ErrInvalidConfig", err)
				}
				if !strings.Contains(err.Error(), "profile_id") {
					t.Fatalf("err = %q, want profile_id mention", err.Error())
				}
			})
		}
	})

	t.Run("unknown key in [[profiles]] rejected", func(t *testing.T) {
		cases := []struct {
			name    string
			content string
			wantKey string
		}{
			{
				name:    "unknown item key",
				content: "[[profiles]]\nprofile_id = \"p1\"\nunknown_flag = true\n",
				wantKey: "profiles.unknown_flag",
			},
			{
				name:    "unknown nested key",
				content: "[[profiles]]\nprofile_id = \"p1\"\n[profiles.edit_strategy]\nmax_edit_typo = 10\n",
				wantKey: "profiles.edit_strategy.max_edit_typo",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := writeTempFile(t, dir, strings.ReplaceAll(tc.name, " ", "_")+".toml", tc.content)
				_, err := LoadRawProfiles(p)
				if !errors.Is(err, ErrUnknownTOMLKeys) {
					t.Fatalf("err = %v, want ErrUnknownTOMLKeys", err)
				}
				if !strings.Contains(err.Error(), tc.wantKey) {
					t.Fatalf("err = %q, missing offending key %q", err.Error(), tc.wantKey)
				}
			})
		}
	})
}

func validResolvedProfile(id string) ModelBehaviorProfile {
	return ModelBehaviorProfile{
		ProfileID:     id,
		MatchPatterns: []string{"*default*"},
		PromptOverlay: PromptOverlayConfig{
			StaticPrefixAddendum: "Follow strict verification.",
			DynamicTailReanchor:  "Worktree {worktree_path} targets {target_paths} gates {gate_names} strikes {remaining_strikes} proj {project_monograms}",
		},
		EditStrategy: EditStrategyConfig{
			Mode:                   "fuzzy_4stage",
			MaxSingleEditLines:     200,
			BlockShellFileMutation: true,
		},
		ToolPreset: ToolPresetConfig{
			Preset:             "standard",
			ToolOutputMaxLines: 200,
		},
		ContextPolicy: ContextPolicyConfig{
			PruneAfterTurns:     6,
			HandoffThresholdPct: 75,
			MaxActiveSkills:     3,
		},
		EnginePassthrough: EnginePassthroughConfig{
			ReasoningTraceMode: "preserve_all",
			CacheHintMode:      "implicit_prefix",
		},
		WorkflowPolicy: WorkflowPolicyConfig{
			RequirePlanAboveFiles:    3,
			MaxSameErrorBeforeReplan: 2,
			ReviewStrictness:         "standard",
			Middleware:               []string{"bridge-mw"},
		},
	}
}

func TestValidateProfile(t *testing.T) {
	mwIDs := map[string]bool{"bridge-mw": true}

	t.Run("valid profile passes without clamping", func(t *testing.T) {
		p := validResolvedProfile("valid-p")
		if err := ValidateProfile(&p, mwIDs); err != nil {
			t.Fatalf("ValidateProfile valid: %v", err)
		}
		if p.EditStrategy.MaxSingleEditLines != 200 {
			t.Fatalf("MaxSingleEditLines = %d, want 200", p.EditStrategy.MaxSingleEditLines)
		}
	})

	t.Run("read_only clamps MaxSingleEditLines to zero", func(t *testing.T) {
		p := validResolvedProfile("ro-p")
		p.EditStrategy.Mode = "read_only"
		p.EditStrategy.MaxSingleEditLines = 250
		if err := ValidateProfile(&p, mwIDs); err != nil {
			t.Fatalf("ValidateProfile read_only: %v", err)
		}
		if p.EditStrategy.MaxSingleEditLines != 0 {
			t.Fatalf("read_only MaxSingleEditLines = %d, want 0", p.EditStrategy.MaxSingleEditLines)
		}
	})

	t.Run("nil and blank profile_id rejected", func(t *testing.T) {
		if err := ValidateProfile(nil, mwIDs); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("nil profile err = %v, want ErrInvalidConfig", err)
		}
		p := validResolvedProfile("   ")
		if err := ValidateProfile(&p, mwIDs); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("blank profile_id err = %v, want ErrInvalidConfig", err)
		}
	})

	t.Run("invalid placeholders rejected", func(t *testing.T) {
		cases := []struct {
			name   string
			mutate func(*ModelBehaviorProfile)
		}{
			{"unknown static placeholder", func(p *ModelBehaviorProfile) { p.PromptOverlay.StaticPrefixAddendum = "bad {secret}" }},
			{"double brace static", func(p *ModelBehaviorProfile) { p.PromptOverlay.StaticPrefixAddendum = "{{worktree_path}}" }},
			{"unclosed dynamic placeholder", func(p *ModelBehaviorProfile) { p.PromptOverlay.DynamicTailReanchor = "{worktree_path" }},
			{"stray closing brace dynamic", func(p *ModelBehaviorProfile) { p.PromptOverlay.DynamicTailReanchor = "bad}" }},
			{"double closing brace dynamic", func(p *ModelBehaviorProfile) { p.PromptOverlay.DynamicTailReanchor = "bad}}" }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := validResolvedProfile("ph-p")
				tc.mutate(&p)
				if err := ValidateProfile(&p, mwIDs); !errors.Is(err, ErrInvalidPromptPlaceholder) {
					t.Fatalf("err = %v, want ErrInvalidPromptPlaceholder", err)
				}
			})
		}
	})

	t.Run("invalid enum, range, glob, and unknown middleware rejected", func(t *testing.T) {
		cases := []struct {
			name       string
			mw         map[string]bool
			mutate     func(*ModelBehaviorProfile)
			wantSubstr string
		}{
			{"invalid match_patterns glob", mwIDs, func(p *ModelBehaviorProfile) { p.MatchPatterns = []string{"[unclosed"} }, "match_patterns"},
			{"invalid edit_strategy.mode", mwIDs, func(p *ModelBehaviorProfile) { p.EditStrategy.Mode = "sed" }, "edit_strategy.mode"},
			{"negative max_single_edit_lines", mwIDs, func(p *ModelBehaviorProfile) { p.EditStrategy.MaxSingleEditLines = -1 }, "max_single_edit_lines"},
			{"invalid tool_preset.preset", mwIDs, func(p *ModelBehaviorProfile) { p.ToolPreset.Preset = "full" }, "tool_preset.preset"},
			{"negative tool_output_max_lines", mwIDs, func(p *ModelBehaviorProfile) { p.ToolPreset.ToolOutputMaxLines = -1 }, "tool_output_max_lines"},
			{"negative prune_after_turns", mwIDs, func(p *ModelBehaviorProfile) { p.ContextPolicy.PruneAfterTurns = -1 }, "prune_after_turns"},
			{"handoff_threshold_pct zero", mwIDs, func(p *ModelBehaviorProfile) { p.ContextPolicy.HandoffThresholdPct = 0 }, "handoff_threshold_pct"},
			{"handoff_threshold_pct 100", mwIDs, func(p *ModelBehaviorProfile) { p.ContextPolicy.HandoffThresholdPct = 100 }, "handoff_threshold_pct"},
			{"negative max_active_skills", mwIDs, func(p *ModelBehaviorProfile) { p.ContextPolicy.MaxActiveSkills = -1 }, "max_active_skills"},
			{"invalid reasoning_trace_mode", mwIDs, func(p *ModelBehaviorProfile) { p.EnginePassthrough.ReasoningTraceMode = "drop" }, "reasoning_trace_mode"},
			{"invalid cache_hint_mode", mwIDs, func(p *ModelBehaviorProfile) { p.EnginePassthrough.CacheHintMode = "disabled" }, "cache_hint_mode"},
			{"negative require_plan_above_files", mwIDs, func(p *ModelBehaviorProfile) { p.WorkflowPolicy.RequirePlanAboveFiles = -1 }, "require_plan_above_files"},
			{"negative max_same_error_before_replan", mwIDs, func(p *ModelBehaviorProfile) { p.WorkflowPolicy.MaxSameErrorBeforeReplan = -1 }, "max_same_error_before_replan"},
			{"invalid review_strictness", mwIDs, func(p *ModelBehaviorProfile) { p.WorkflowPolicy.ReviewStrictness = "none" }, "review_strictness"},
			{"unknown middleware", mwIDs, func(p *ModelBehaviorProfile) { p.WorkflowPolicy.Middleware = []string{"ghost-mw"} }, "ghost-mw"},
			{"unknown middleware with nil map", nil, func(p *ModelBehaviorProfile) { p.WorkflowPolicy.Middleware = []string{"bridge-mw"} }, "bridge-mw"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := validResolvedProfile("bad-p")
				tc.mutate(&p)
				err := ValidateProfile(&p, tc.mw)
				if !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("err = %v, want ErrInvalidConfig", err)
				}
				if tc.wantSubstr != "" && !strings.Contains(err.Error(), tc.wantSubstr) {
					t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantSubstr)
				}
			})
		}
	})
}

func TestValidateCronSchedule(t *testing.T) {
	t.Run("valid expressions", func(t *testing.T) {
		valid := []string{
			"40 4 * * *",
			"*/15 * * * *",
			"0 8,20 * * *",
			"0 9-17/2 1-15 1,6 0-7",
			"* * * * *",
			"0 0 1 1 0",
			"59 23 31 12 7",
			"5-5 0-0 1-1 12-12 7-7",
			"0,15,30,45 */4 1-10,20-31/2 1,3-5,12 */2",
			"00 04 01 06 00",
			"  40   4   *   *   *  ",
		}
		for _, expr := range valid {
			if err := ValidateCronSchedule(expr); err != nil {
				t.Fatalf("ValidateCronSchedule(%q) unexpected err: %v", expr, err)
			}
		}
	})

	t.Run("invalid expressions", func(t *testing.T) {
		invalid := []struct {
			name string
			expr string
		}{
			{"empty", ""},
			{"whitespace only", "   "},
			{"4 fields", "0 4 * *"},
			{"6 fields", "0 4 * * * *"},
			{"minute out of range", "60 * * * *"},
			{"hour out of range", "* 24 * * *"},
			{"dom zero out of range", "* * 0 * *"},
			{"dom 32 out of range", "* * 32 * *"},
			{"month zero out of range", "* * * 0 *"},
			{"month 13 out of range", "* * * 13 *"},
			{"dow 8 out of range", "* * * * 8"},
			{"zero step on star", "*/0 * * * *"},
			{"negative step on star", "*/-1 * * * *"},
			{"zero step on range", "1-5/0 * * * *"},
			{"negative step on range", "1-5/-2 * * * *"},
			{"empty step", "*/ * * * *"},
			{"step on scalar", "5/15 * * * *"},
			{"double slash", "*/2/3 * * * *"},
			{"reversed range", "5-2 * * * *"},
			{"range end out of bounds", "0-60/5 * * * *"},
			{"hour range end out of bounds", "0 10-24 * * *"},
			{"dom range start zero", "0 0 0-5 * *"},
			{"triple hyphen", "1-2-3 * * * *"},
			{"missing range end", "5- * * * *"},
			{"negative number", "-5 * * * *"},
			{"plus sign number", "+5 * * * *"},
			{"macro @daily", "@daily"},
			{"alpha month", "0 4 * JAN *"},
			{"alpha dow", "0 4 * * MON"},
			{"empty comma middle", "1,,2 * * * *"},
			{"leading comma", ",1 * * * *"},
			{"trailing comma", "1, * * * *"},
			{"NUL character", "0 4 * * *\x00"},
			{"newline control char", "0 4 * * *\n"},
			{"carriage return control char", "0 4 * * *\r"},
			{"tab control char", "0\t4 * * *"},
			{"escape control char", "0 4 * * *\x1b"},
			{"DEL control char", "0 4 * * *\x7f"},
			{"unicode NBSP", "0\u00a04 * * *"},
			{"integer overflow", "0 4 * * 999999999999999999999999"},
		}
		for _, tc := range invalid {
			t.Run(tc.name, func(t *testing.T) {
				err := ValidateCronSchedule(tc.expr)
				if !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("ValidateCronSchedule(%q) err = %v, want ErrInvalidConfig", tc.expr, err)
				}
			})
		}
	})

	t.Run("ValidateDaemonConfig enforces scheduled_jobs schedule", func(t *testing.T) {
		dc, _, _ := minimalValidBundle(t)
		dc.ScheduledJobs = []ScheduledJobConfig{
			{ID: "job-valid", Kind: "script", Schedule: "40 4 * * *", Command: []string{"true"}},
			{ID: "job-webhook", Kind: "webhook", Schedule: ""},
		}
		if err := ValidateDaemonConfig(&dc); err != nil {
			t.Fatalf("ValidateDaemonConfig valid scheduled_jobs: %v", err)
		}

		dc.ScheduledJobs = []ScheduledJobConfig{
			{ID: "job-bad", Kind: "script", Schedule: "60 * * * *", Command: []string{"true"}},
		}
		if err := ValidateDaemonConfig(&dc); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("ValidateDaemonConfig invalid schedule err = %v, want ErrInvalidConfig", err)
		}
	})
}

func TestValidateDaemonConfigRejectsWebhookWithSchedule(t *testing.T) {
	dir := isolateXDGEnv(t)

	// Positive control: webhook with empty schedule and script with cron schedule are both accepted.
	dc, _, _ := minimalValidBundle(t)
	dc.ScheduledJobs = []ScheduledJobConfig{
		{ID: "job-webhook-ok", Kind: "webhook", Schedule: "", Trigger: "forgejo:push"},
		{ID: "job-script-ok", Kind: "script", Schedule: "*/5 * * * *", Command: []string{"true"}},
	}
	if err := ValidateDaemonConfig(&dc); err != nil {
		t.Fatalf("ValidateDaemonConfig positive control err = %v, want nil", err)
	}

	// Negative [P2-1]: ValidateDaemonConfig rejects kind="webhook" with non-empty schedule.
	dcBad, _, _ := minimalValidBundle(t)
	dcBad.ScheduledJobs = []ScheduledJobConfig{
		{ID: "job-webhook-cron", Kind: "webhook", Schedule: "*/5 * * * *", Trigger: "forgejo:push"},
	}
	err := ValidateDaemonConfig(&dcBad)
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("ValidateDaemonConfig webhook with schedule err = %v, want ErrInvalidConfig", err)
	}
	if !strings.Contains(err.Error(), "webhook tasks cannot have a cron schedule") || !strings.Contains(err.Error(), "job-webhook-cron") {
		t.Fatalf("ValidateDaemonConfig webhook with schedule err = %q, want webhook schedule error mentioning job-webhook-cron", err.Error())
	}

	// Boundary: LoadDaemonConfig on TOML [[scheduled_jobs]] with kind="webhook" and schedule="*/5 * * * *" also rejects.
	badTOMLPath := writeTempFile(t, dir, "webhook-schedule.toml", `
[[scheduled_jobs]]
id = "job-webhook-toml"
kind = "webhook"
schedule = "*/5 * * * *"
trigger = "forgejo:push"
`)
	_, loadErr := LoadDaemonConfig(badTOMLPath)
	if !errors.Is(loadErr, ErrInvalidConfig) {
		t.Fatalf("LoadDaemonConfig webhook with schedule err = %v, want ErrInvalidConfig", loadErr)
	}
	if !strings.Contains(loadErr.Error(), "webhook tasks cannot have a cron schedule") || !strings.Contains(loadErr.Error(), "job-webhook-toml") {
		t.Fatalf("LoadDaemonConfig webhook with schedule err = %q, want webhook schedule error mentioning job-webhook-toml", loadErr.Error())
	}

	// Boundary: whitespace-only schedule on webhook is also rejected.
	dcSpace, _, _ := minimalValidBundle(t)
	dcSpace.ScheduledJobs = []ScheduledJobConfig{
		{ID: "job-webhook-ws", Kind: "webhook", Schedule: "   "},
	}
	if wsErr := ValidateDaemonConfig(&dcSpace); !errors.Is(wsErr, ErrInvalidConfig) {
		t.Fatalf("ValidateDaemonConfig webhook whitespace schedule err = %v, want ErrInvalidConfig", wsErr)
	}
}

func TestQuotaFloorAndWaitOnExhaustionConfig(t *testing.T) {
	dir := isolateXDGEnv(t)

	t.Run("TOML defaults when quota fields are omitted", func(t *testing.T) {
		cases := []struct {
			name    string
			content string
		}{
			{
				name:    "empty config omits quota table",
				content: "",
			},
			{
				name:    "quota table present with fields omitted",
				content: "[quota]\nmode = \"budget_rate\"\n",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := writeTempFile(t, dir, strings.ReplaceAll(tc.name, " ", "_")+".toml", tc.content)
				cfg, err := LoadDaemonConfig(p)
				if err != nil {
					t.Fatalf("LoadDaemonConfig(%s): %v", tc.name, err)
				}
				if cfg.Quota.MinRemainingRatio != 0.0 {
					t.Fatalf("MinRemainingRatio = %v, want 0.0", cfg.Quota.MinRemainingRatio)
				}
				if !cfg.Quota.WaitOnExhaustion {
					t.Fatalf("WaitOnExhaustion = %v, want true", cfg.Quota.WaitOnExhaustion)
				}
				if cfg.Quota.WaitPollIntervalS != 60 {
					t.Fatalf("WaitPollIntervalS = %d, want 60", cfg.Quota.WaitPollIntervalS)
				}
				if cfg.Quota.MaxWaitS != 0 {
					t.Fatalf("MaxWaitS = %d, want 0", cfg.Quota.MaxWaitS)
				}
			})
		}
	})

	t.Run("explicit wait_on_exhaustion false and valid boundary values in TOML", func(t *testing.T) {
		p := writeTempFile(t, dir, "quota-explicit-false.toml", `
[quota]
mode = "budget_rate"
min_remaining_ratio = 0.0
wait_on_exhaustion = false
wait_poll_interval_s = 0
max_wait_s = 0
`)
		cfg, err := LoadDaemonConfig(p)
		if err != nil {
			t.Fatalf("LoadDaemonConfig explicit false: %v", err)
		}
		if cfg.Quota.MinRemainingRatio != 0.0 {
			t.Fatalf("MinRemainingRatio = %v, want 0.0", cfg.Quota.MinRemainingRatio)
		}
		if cfg.Quota.WaitOnExhaustion {
			t.Fatalf("WaitOnExhaustion = true, want false")
		}
		if cfg.Quota.WaitPollIntervalS != 0 {
			t.Fatalf("WaitPollIntervalS = %d, want 0", cfg.Quota.WaitPollIntervalS)
		}
		if cfg.Quota.MaxWaitS != 0 {
			t.Fatalf("MaxWaitS = %d, want 0", cfg.Quota.MaxWaitS)
		}

		pMax := writeTempFile(t, dir, "quota-max-poll.toml", `
[quota]
mode = "budget_rate"
min_remaining_ratio = 0.0
wait_on_exhaustion = true
wait_poll_interval_s = 3600
max_wait_s = 7200
`)
		cfgMax, err := LoadDaemonConfig(pMax)
		if err != nil {
			t.Fatalf("LoadDaemonConfig upper poll bound: %v", err)
		}
		if cfgMax.Quota.WaitPollIntervalS != 3600 || cfgMax.Quota.MaxWaitS != 7200 || !cfgMax.Quota.WaitOnExhaustion {
			t.Fatalf("upper bound quota mismatch: %+v", cfgMax.Quota)
		}
	})

	t.Run("min_remaining_ratio accepts 0.0 and rejects negative", func(t *testing.T) {
		dc, _, _ := minimalValidBundle(t)
		dc.Quota.MinRemainingRatio = 0.0
		if err := ValidateDaemonConfig(&dc); err != nil {
			t.Fatalf("ValidateDaemonConfig(min_remaining_ratio=0.0) err = %v, want nil", err)
		}

		dcNeg, _, _ := minimalValidBundle(t)
		dcNeg.Quota.MinRemainingRatio = -0.01
		err := ValidateDaemonConfig(&dcNeg)
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("ValidateDaemonConfig(min_remaining_ratio=-0.01) err = %v, want ErrInvalidConfig", err)
		}
		if !strings.Contains(err.Error(), "min_remaining_ratio") {
			t.Fatalf("err = %q, want mention of min_remaining_ratio", err.Error())
		}

		pNeg := writeTempFile(t, dir, "quota-neg-ratio.toml", "[quota]\nmin_remaining_ratio = -0.01\n")
		_, loadErr := LoadDaemonConfig(pNeg)
		if !errors.Is(loadErr, ErrInvalidConfig) {
			t.Fatalf("LoadDaemonConfig(min_remaining_ratio=-0.01) err = %v, want ErrInvalidConfig", loadErr)
		}
		if !strings.Contains(loadErr.Error(), "min_remaining_ratio") {
			t.Fatalf("loadErr = %q, want mention of min_remaining_ratio", loadErr.Error())
		}
	})

	t.Run("validation rejects out-of-range wait_poll_interval_s and max_wait_s", func(t *testing.T) {
		cases := []struct {
			name       string
			tomlBody   string
			mutate     func(*DaemonConfig)
			wantSubstr string
		}{
			{
				name:       "wait_poll_interval_s negative",
				tomlBody:   "[quota]\nwait_poll_interval_s = -1\n",
				mutate:     func(d *DaemonConfig) { d.Quota.WaitPollIntervalS = -1 },
				wantSubstr: "wait_poll_interval_s",
			},
			{
				name:       "wait_poll_interval_s above 3600",
				tomlBody:   "[quota]\nwait_poll_interval_s = 3601\n",
				mutate:     func(d *DaemonConfig) { d.Quota.WaitPollIntervalS = 3601 },
				wantSubstr: "wait_poll_interval_s",
			},
			{
				name:       "max_wait_s negative",
				tomlBody:   "[quota]\nmax_wait_s = -1\n",
				mutate:     func(d *DaemonConfig) { d.Quota.MaxWaitS = -1 },
				wantSubstr: "max_wait_s",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dc, _, _ := minimalValidBundle(t)
				tc.mutate(&dc)
				err := ValidateDaemonConfig(&dc)
				if !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("ValidateDaemonConfig(%s) err = %v, want ErrInvalidConfig", tc.name, err)
				}
				if !strings.Contains(err.Error(), tc.wantSubstr) {
					t.Fatalf("ValidateDaemonConfig(%s) err = %q, want substring %q", tc.name, err.Error(), tc.wantSubstr)
				}

				p := writeTempFile(t, dir, strings.ReplaceAll(tc.name, " ", "_")+".toml", tc.tomlBody)
				_, loadErr := LoadDaemonConfig(p)
				if !errors.Is(loadErr, ErrInvalidConfig) {
					t.Fatalf("LoadDaemonConfig(%s) err = %v, want ErrInvalidConfig", tc.name, loadErr)
				}
				if !strings.Contains(loadErr.Error(), tc.wantSubstr) {
					t.Fatalf("LoadDaemonConfig(%s) err = %q, want substring %q", tc.name, loadErr.Error(), tc.wantSubstr)
				}
			})
		}
	})
}

func TestLearningConfigDefaultsPartialAndValidation(t *testing.T) {
	dir := isolateXDGEnv(t)
	examplesDir := filepath.Join(repoRootDir(t), "examples")
	examplesModelsDir := filepath.Join(examplesDir, "models")

	wantDef := LearningConfig{
		AutoAdjudicate:            true,
		AutoApproveMinScore:       80,
		PruneIdleEpochs:           50,
		GlobalPruneIdleEpochs:     80,
		AutoMacroSynthesis:        true,
		MacroMinOccurrences:       3,
		MaxActiveMacrosPerProject: 15,
		AdaptiveEffortEscalation:  true,
		StopVerifyNudgeEnabled:    true,
	}

	t.Run("default config when learning section omitted or empty", func(t *testing.T) {
		if got := DefaultLearningConfig(); got != wantDef {
			t.Fatalf("DefaultLearningConfig() = %+v, want %+v", got, wantDef)
		}

		cases := []struct {
			name    string
			content string
		}{
			{name: "empty config omits learning section", content: ""},
			{name: "other sections only omits learning", content: "[ship]\npolicy = \"local_commit\"\n"},
			{name: "empty learning header preserves defaults", content: "[learning]\n"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := writeTempFile(t, dir, "learning-def-"+strings.ReplaceAll(tc.name, " ", "_")+".toml", tc.content)
				cfg, err := LoadDaemonConfig(p)
				if err != nil {
					t.Fatalf("LoadDaemonConfig(%s): %v", tc.name, err)
				}
				if cfg.Learning != wantDef {
					t.Fatalf("cfg.Learning = %+v, want %+v", cfg.Learning, wantDef)
				}
			})
		}

		bundle, err := LoadConfigBundle(examplesDir)
		if err != nil {
			t.Fatalf("LoadConfigBundle(examples): %v", err)
		}
		if bundle.Daemon.Learning != wantDef {
			t.Fatalf("examples bundle Learning = %+v, want %+v", bundle.Daemon.Learning, wantDef)
		}
	})

	t.Run("partial learning section preserves omitted defaults", func(t *testing.T) {
		cases := []struct {
			name    string
			content string
			mutate  func(*LearningConfig)
		}{
			{
				name:    "only prune_idle_epochs set",
				content: "[learning]\nprune_idle_epochs = 30\n",
				mutate:  func(l *LearningConfig) { l.PruneIdleEpochs = 30 },
			},
			{
				name:    "only auto_adjudicate false",
				content: "[learning]\nauto_adjudicate = false\n",
				mutate:  func(l *LearningConfig) { l.AutoAdjudicate = false },
			},
			{
				name:    "only auto_macro_synthesis false",
				content: "[learning]\nauto_macro_synthesis = false\n",
				mutate:  func(l *LearningConfig) { l.AutoMacroSynthesis = false },
			},
			{
				name:    "only adaptive_effort_escalation false",
				content: "[learning]\nadaptive_effort_escalation = false\n",
				mutate:  func(l *LearningConfig) { l.AdaptiveEffortEscalation = false },
			},
			{
				name:    "only stop_verify_nudge_enabled false",
				content: "[learning]\nstop_verify_nudge_enabled = false\n",
				mutate:  func(l *LearningConfig) { l.StopVerifyNudgeEnabled = false },
			},
			{
				name:    "only auto_approve_min_score set",
				content: "[learning]\nauto_approve_min_score = 92\n",
				mutate:  func(l *LearningConfig) { l.AutoApproveMinScore = 92 },
			},
			{
				name: "all learning fields explicitly overridden",
				content: `
[learning]
auto_adjudicate = false
auto_approve_min_score = 75
prune_idle_epochs = 25
global_prune_idle_epochs = 120
auto_macro_synthesis = false
macro_min_occurrences = 5
max_active_macros_per_project = 32
adaptive_effort_escalation = false
stop_verify_nudge_enabled = false
`,
				mutate: func(l *LearningConfig) {
					*l = LearningConfig{
						AutoAdjudicate:            false,
						AutoApproveMinScore:       75,
						PruneIdleEpochs:           25,
						GlobalPruneIdleEpochs:     120,
						AutoMacroSynthesis:        false,
						MacroMinOccurrences:       5,
						MaxActiveMacrosPerProject: 32,
						AdaptiveEffortEscalation:  false,
						StopVerifyNudgeEnabled:    false,
					}
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := writeTempFile(t, dir, "learning-partial-"+strings.ReplaceAll(tc.name, " ", "_")+".toml", tc.content)
				cfg, err := LoadDaemonConfig(p)
				if err != nil {
					t.Fatalf("LoadDaemonConfig(%s): %v", tc.name, err)
				}
				want := DefaultLearningConfig()
				tc.mutate(&want)
				if cfg.Learning != want {
					t.Fatalf("cfg.Learning = %+v, want %+v", cfg.Learning, want)
				}
			})
		}

		// Verify partial [learning] also preserves defaults via LoadConfigBundle.
		cfgDir := t.TempDir()
		copyExamplesBundle(t, examplesDir, cfgDir)
		writeTempFile(t, cfgDir, "config.toml", "[learning]\nauto_adjudicate = false\nprune_idle_epochs = 30\n")
		bundle, err := LoadConfigBundle(cfgDir, examplesModelsDir)
		if err != nil {
			t.Fatalf("LoadConfigBundle partial learning: %v", err)
		}
		wantBundle := DefaultLearningConfig()
		wantBundle.AutoAdjudicate = false
		wantBundle.PruneIdleEpochs = 30
		if bundle.Daemon.Learning != wantBundle {
			t.Fatalf("bundle.Daemon.Learning = %+v, want %+v", bundle.Daemon.Learning, wantBundle)
		}
	})

	t.Run("explicit zero prune thresholds and exact valid bounds accepted", func(t *testing.T) {
		cases := []struct {
			name    string
			content string
			want    LearningConfig
		}{
			{
				name:    "prune_idle_epochs zero disables pruning",
				content: "[learning]\nprune_idle_epochs = 0\n",
				want: func() LearningConfig {
					l := DefaultLearningConfig()
					l.PruneIdleEpochs = 0
					return l
				}(),
			},
			{
				name:    "global_prune_idle_epochs zero disables global pruning",
				content: "[learning]\nglobal_prune_idle_epochs = 0\n",
				want: func() LearningConfig {
					l := DefaultLearningConfig()
					l.GlobalPruneIdleEpochs = 0
					return l
				}(),
			},
			{
				name:    "both prune thresholds zero disable pruning",
				content: "[learning]\nprune_idle_epochs = 0\nglobal_prune_idle_epochs = 0\n",
				want: func() LearningConfig {
					l := DefaultLearningConfig()
					l.PruneIdleEpochs = 0
					l.GlobalPruneIdleEpochs = 0
					return l
				}(),
			},
			{
				name: "exact minimum non-zero bounds",
				content: `
[learning]
auto_approve_min_score = 50
prune_idle_epochs = 10
global_prune_idle_epochs = 10
macro_min_occurrences = 2
max_active_macros_per_project = 1
`,
				want: LearningConfig{
					AutoAdjudicate:            true,
					AutoApproveMinScore:       50,
					PruneIdleEpochs:           10,
					GlobalPruneIdleEpochs:     10,
					AutoMacroSynthesis:        true,
					MacroMinOccurrences:       2,
					MaxActiveMacrosPerProject: 1,
					AdaptiveEffortEscalation:  true,
					StopVerifyNudgeEnabled:    true,
				},
			},
			{
				name: "exact maximum bounds",
				content: `
[learning]
auto_approve_min_score = 100
prune_idle_epochs = 1000
global_prune_idle_epochs = 2000
macro_min_occurrences = 50
max_active_macros_per_project = 64
`,
				want: LearningConfig{
					AutoAdjudicate:            true,
					AutoApproveMinScore:       100,
					PruneIdleEpochs:           1000,
					GlobalPruneIdleEpochs:     2000,
					AutoMacroSynthesis:        true,
					MacroMinOccurrences:       50,
					MaxActiveMacrosPerProject: 64,
					AdaptiveEffortEscalation:  true,
					StopVerifyNudgeEnabled:    true,
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := writeTempFile(t, dir, "learning-valid-"+strings.ReplaceAll(tc.name, " ", "_")+".toml", tc.content)
				cfg, err := LoadDaemonConfig(p)
				if err != nil {
					t.Fatalf("LoadDaemonConfig(%s): %v", tc.name, err)
				}
				if cfg.Learning != tc.want {
					t.Fatalf("cfg.Learning = %+v, want %+v", cfg.Learning, tc.want)
				}
				dc, _, _ := minimalValidBundle(t)
				dc.Learning = tc.want
				if err := ValidateDaemonConfig(&dc); err != nil {
					t.Fatalf("ValidateDaemonConfig(%s): %v", tc.name, err)
				}
			})
		}
	})

	t.Run("unknown key inside learning rejected", func(t *testing.T) {
		cases := []struct {
			name    string
			content string
			wantKey string
		}{
			{
				name:    "unknown scalar key",
				content: "[learning]\nunknown_toggle = true\n",
				wantKey: "learning.unknown_toggle",
			},
			{
				name:    "typo on auto_adjudicate",
				content: "[learning]\nauto_adjudication = false\n",
				wantKey: "learning.auto_adjudication",
			},
			{
				name:    "unknown nested table",
				content: "[learning.extra]\nfoo = 1\n",
				wantKey: "learning.extra",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := writeTempFile(t, dir, "learning-unknown-"+strings.ReplaceAll(tc.name, " ", "_")+".toml", tc.content)
				_, err := LoadDaemonConfig(p)
				if !errors.Is(err, ErrUnknownTOMLKeys) {
					t.Fatalf("LoadDaemonConfig(%s) err = %v, want ErrUnknownTOMLKeys", tc.name, err)
				}
				if !strings.Contains(err.Error(), tc.wantKey) {
					t.Fatalf("LoadDaemonConfig(%s) err = %q, missing %q", tc.name, err.Error(), tc.wantKey)
				}
			})
		}

		// Verify LoadConfigBundle also rejects unknown keys inside [learning].
		cfgDir := t.TempDir()
		copyExamplesBundle(t, examplesDir, cfgDir)
		writeTempFile(t, cfgDir, "config.toml", "[learning]\nprune_epochs = 20\n")
		_, err := LoadConfigBundle(cfgDir, examplesModelsDir)
		if !errors.Is(err, ErrUnknownTOMLKeys) {
			t.Fatalf("LoadConfigBundle unknown learning key err = %v, want ErrUnknownTOMLKeys", err)
		}
		if !strings.Contains(err.Error(), "learning.prune_epochs") {
			t.Fatalf("LoadConfigBundle err = %q, missing learning.prune_epochs", err.Error())
		}
	})

	t.Run("invalid learning bounds rejected", func(t *testing.T) {
		fieldCases := []struct {
			key        string
			invalid    []int
			mutate     func(*LearningConfig, int)
			wantSubstr string
		}{
			{
				key:        "auto_approve_min_score",
				invalid:    []int{-10, -1, 0, 49, 101, 1000},
				mutate:     func(l *LearningConfig, v int) { l.AutoApproveMinScore = v },
				wantSubstr: "learning.auto_approve_min_score",
			},
			{
				key:        "prune_idle_epochs",
				invalid:    []int{-10, -1, 1, 2, 3, 4, 5, 6, 7, 8, 9, 1001, 5000},
				mutate:     func(l *LearningConfig, v int) { l.PruneIdleEpochs = v },
				wantSubstr: "learning.prune_idle_epochs",
			},
			{
				key:        "global_prune_idle_epochs",
				invalid:    []int{-10, -1, 1, 2, 3, 4, 5, 6, 7, 8, 9, 2001, 10000},
				mutate:     func(l *LearningConfig, v int) { l.GlobalPruneIdleEpochs = v },
				wantSubstr: "learning.global_prune_idle_epochs",
			},
			{
				key:        "macro_min_occurrences",
				invalid:    []int{-1, 0, 1, 51, 500},
				mutate:     func(l *LearningConfig, v int) { l.MacroMinOccurrences = v },
				wantSubstr: "learning.macro_min_occurrences",
			},
			{
				key:        "max_active_macros_per_project",
				invalid:    []int{-1, 0, 65, 256},
				mutate:     func(l *LearningConfig, v int) { l.MaxActiveMacrosPerProject = v },
				wantSubstr: "learning.max_active_macros_per_project",
			},
		}

		for _, fc := range fieldCases {
			for _, val := range fc.invalid {
				name := fmt.Sprintf("%s=%d", fc.key, val)
				t.Run(name, func(t *testing.T) {
					p := writeTempFile(t, dir, fmt.Sprintf("learning-bad-%s-%d.toml", fc.key, val), fmt.Sprintf("[learning]\n%s = %d\n", fc.key, val))
					_, loadErr := LoadDaemonConfig(p)
					if !errors.Is(loadErr, ErrInvalidConfig) {
						t.Fatalf("LoadDaemonConfig(%s) err = %v, want ErrInvalidConfig", name, loadErr)
					}
					if !strings.Contains(loadErr.Error(), fc.wantSubstr) {
						t.Fatalf("LoadDaemonConfig(%s) err = %q, want substring %q", name, loadErr.Error(), fc.wantSubstr)
					}

					dc, _, _ := minimalValidBundle(t)
					dc.Learning = DefaultLearningConfig()
					fc.mutate(&dc.Learning, val)
					valErr := ValidateDaemonConfig(&dc)
					if !errors.Is(valErr, ErrInvalidConfig) {
						t.Fatalf("ValidateDaemonConfig(%s) err = %v, want ErrInvalidConfig", name, valErr)
					}
					if !strings.Contains(valErr.Error(), fc.wantSubstr) {
						t.Fatalf("ValidateDaemonConfig(%s) err = %q, want substring %q", name, valErr.Error(), fc.wantSubstr)
					}
				})
			}
		}

		// Explicitly zeroed [learning] table (structurally equal to zero LearningConfig{}) must
		// still be rejected by both LoadDaemonConfig and LoadConfigBundle.
		allZeroTOML := `
[learning]
auto_adjudicate = false
auto_approve_min_score = 0
prune_idle_epochs = 0
global_prune_idle_epochs = 0
auto_macro_synthesis = false
macro_min_occurrences = 0
max_active_macros_per_project = 0
adaptive_effort_escalation = false
stop_verify_nudge_enabled = false
`
		pZero := writeTempFile(t, dir, "learning-all-zero.toml", allZeroTOML)
		if _, err := LoadDaemonConfig(pZero); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("LoadDaemonConfig(all-zero learning) err = %v, want ErrInvalidConfig", err)
		}

		cfgDirZero := t.TempDir()
		copyExamplesBundle(t, examplesDir, cfgDirZero)
		writeTempFile(t, cfgDirZero, "config.toml", allZeroTOML)
		if _, err := LoadConfigBundle(cfgDirZero, examplesModelsDir); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("LoadConfigBundle(all-zero learning) err = %v, want ErrInvalidConfig", err)
		}

		// LoadConfigBundle also rejects single invalid learning bound.
		cfgDirBad := t.TempDir()
		copyExamplesBundle(t, examplesDir, cfgDirBad)
		writeTempFile(t, cfgDirBad, "config.toml", "[learning]\nprune_idle_epochs = 5\n")
		_, err := LoadConfigBundle(cfgDirBad, examplesModelsDir)
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("LoadConfigBundle(prune_idle_epochs=5) err = %v, want ErrInvalidConfig", err)
		}
		if !strings.Contains(err.Error(), "learning.prune_idle_epochs") {
			t.Fatalf("LoadConfigBundle(prune_idle_epochs=5) err = %q, missing learning.prune_idle_epochs", err.Error())
		}
	})
}

func TestLearningAdjudicatorOverridesAndValidation(t *testing.T) {
	dir := isolateXDGEnv(t)
	examplesDir := filepath.Join(repoRootDir(t), "examples")
	examplesModelsDir := filepath.Join(examplesDir, "models")

	t.Run("partial merge trimming and case-insensitive effort normalization", func(t *testing.T) {
		cases := []struct {
			name    string
			content string
			mutate  func(*LearningConfig)
		}{
			{"only engine trimmed", "[learning]\nadjudicator_engine = \"  opencode-acp \t \"\n", func(l *LearningConfig) { l.AdjudicatorEngine = "opencode-acp" }},
			{"only model trimmed", "[learning]\nadjudicator_model = \" \t synth-judge-v2  \"\n", func(l *LearningConfig) { l.AdjudicatorModel = "synth-judge-v2" }},
			{"effort XHIGH normalized", "[learning]\nadjudicator_effort = \"  XHIGH  \"\n", func(l *LearningConfig) { l.AdjudicatorEffort = "xhigh" }},
			{"effort LoW normalized", "[learning]\nadjudicator_effort = \"\tLoW\t\"\n", func(l *LearningConfig) { l.AdjudicatorEffort = "low" }},
			{"effort Medium normalized", "[learning]\nadjudicator_effort = \" Medium \"\n", func(l *LearningConfig) { l.AdjudicatorEffort = "medium" }},
			{"effort HiGh normalized", "[learning]\nadjudicator_effort = \"HiGh\"\n", func(l *LearningConfig) { l.AdjudicatorEffort = "high" }},
			{"whitespace-only clears to empty", "[learning]\nadjudicator_engine = \"  \t \"\nadjudicator_model = \"   \"\nadjudicator_effort = \"\t \"\n", func(_ *LearningConfig) {}},
			{
				"all adjudicator overrides with partial scalar",
				"[learning]\nauto_approve_min_score = 90\nadjudicator_engine = \" agy-acp \"\nadjudicator_model = \" synth-judge-v3 \"\nadjudicator_effort = \" XHIGH \"\n",
				func(l *LearningConfig) {
					l.AutoApproveMinScore = 90
					l.AdjudicatorEngine = "agy-acp"
					l.AdjudicatorModel = "synth-judge-v3"
					l.AdjudicatorEffort = "xhigh"
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := writeTempFile(t, dir, "adj-partial-"+strings.ReplaceAll(tc.name, " ", "_")+".toml", tc.content)
				cfg, err := LoadDaemonConfig(p)
				if err != nil {
					t.Fatalf("LoadDaemonConfig(%s): %v", tc.name, err)
				}
				want := DefaultLearningConfig()
				tc.mutate(&want)
				if cfg.Learning != want {
					t.Fatalf("cfg.Learning = %+v, want %+v", cfg.Learning, want)
				}
			})
		}

		cfgDir := t.TempDir()
		copyExamplesBundle(t, examplesDir, cfgDir)
		writeTempFile(t, cfgDir, "config.toml", "[learning]\nadjudicator_engine = \" opencode-acp \"\nadjudicator_model = \" synth-judge-v1 \"\nadjudicator_effort = \" XHIGH \"\n")
		bundle, err := LoadConfigBundle(cfgDir, examplesModelsDir)
		if err != nil {
			t.Fatalf("LoadConfigBundle valid adjudicator overrides: %v", err)
		}
		wantBundle := DefaultLearningConfig()
		wantBundle.AdjudicatorEngine = "opencode-acp"
		wantBundle.AdjudicatorModel = "synth-judge-v1"
		wantBundle.AdjudicatorEffort = "xhigh"
		if bundle.Daemon.Learning != wantBundle {
			t.Fatalf("bundle.Daemon.Learning = %+v, want %+v", bundle.Daemon.Learning, wantBundle)
		}
		if rev := bundle.Routing.Roles[RoleReviewer]; rev.Engine != "agy-acp" || rev.Model != "gemini-2.5-pro" {
			t.Fatalf("reviewer binding unexpectedly modified: %+v", rev)
		}
	})

	t.Run("invalid adjudicator_effort rejected", func(t *testing.T) {
		badEfforts := []struct {
			name    string
			val     string
			tomlLit string
		}{
			{"ultra", "ultra", `"ultra"`},
			{"max", "max", `"max"`},
			{"none", "none", `"none"`},
			{"x-high", "x-high", `"x-high"`},
			{"trailing LF", "xhigh\n", `"xhigh\n"`},
			{"CR", "high\r", `"high\r"`},
			{"NUL", "low\x00", `"low\u0000"`},
			{"u2028", "medium\u2028", `"medium\u2028"`},
			{"u2029", "high\u2029", `"high\u2029"`},
			{"ESC", "high\x1b", `"high\u001b"`},
		}
		for _, tc := range badEfforts {
			t.Run(tc.name, func(t *testing.T) {
				p := writeTempFile(t, dir, "adj-bad-effort-"+strings.ReplaceAll(tc.name, " ", "_")+".toml",
					fmt.Sprintf("[learning]\nadjudicator_effort = %s\n", tc.tomlLit))
				if _, err := LoadDaemonConfig(p); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "learning.adjudicator_effort") {
					t.Fatalf("LoadDaemonConfig(%s) err = %v, want ErrInvalidConfig mentioning learning.adjudicator_effort", tc.name, err)
				}
				dc, _, _ := minimalValidBundle(t)
				dc.Learning = DefaultLearningConfig()
				dc.Learning.AdjudicatorEffort = tc.val
				if err := ValidateDaemonConfig(&dc); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "learning.adjudicator_effort") {
					t.Fatalf("ValidateDaemonConfig(%s) err = %v, want ErrInvalidConfig mentioning learning.adjudicator_effort", tc.name, err)
				}
			})
		}

		cfgDir := t.TempDir()
		copyExamplesBundle(t, examplesDir, cfgDir)
		writeTempFile(t, cfgDir, "config.toml", "[learning]\nadjudicator_effort = \"ultra\"\n")
		if _, err := LoadConfigBundle(cfgDir, examplesModelsDir); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "learning.adjudicator_effort") {
			t.Fatalf("LoadConfigBundle(adjudicator_effort=ultra) err = %v, want ErrInvalidConfig mentioning learning.adjudicator_effort", err)
		}
	})

	t.Run("control characters and newlines in adjudicator_engine and adjudicator_model rejected", func(t *testing.T) {
		badValues := []struct {
			name    string
			val     string
			tomlLit string
		}{
			{"LF", "synth\nval", `"synth\nval"`},
			{"trailing LF", "synth-val\n", `"synth-val\n"`},
			{"CR", "synth\rval", `"synth\rval"`},
			{"NUL", "synth\x00val", `"synth\u0000val"`},
			{"BEL", "synth\x07val", `"synth\u0007val"`},
			{"ESC", "synth\x1bval", `"synth\u001bval"`},
			{"embedded tab", "synth\tval", `"synth\tval"`},
			{"u2028", "synth\u2028val", `"synth\u2028val"`},
			{"u2029", "synth\u2029val", `"synth\u2029val"`},
		}
		fields := []struct {
			tomlKey    string
			wantSubstr string
			set        func(*LearningConfig, string)
		}{
			{"adjudicator_engine", "learning.adjudicator_engine", func(l *LearningConfig, v string) { l.AdjudicatorEngine = v }},
			{"adjudicator_model", "learning.adjudicator_model", func(l *LearningConfig, v string) { l.AdjudicatorModel = v }},
		}
		for _, field := range fields {
			for _, tc := range badValues {
				name := field.tomlKey + "/" + tc.name
				t.Run(name, func(t *testing.T) {
					p := writeTempFile(t, dir, "adj-ctrl-"+field.tomlKey+"-"+strings.ReplaceAll(tc.name, " ", "_")+".toml",
						fmt.Sprintf("[learning]\n%s = %s\n", field.tomlKey, tc.tomlLit))
					if _, err := LoadDaemonConfig(p); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), field.wantSubstr) {
						t.Fatalf("LoadDaemonConfig(%s) err = %v, want ErrInvalidConfig mentioning %s", name, err, field.wantSubstr)
					}
					dc, _, _ := minimalValidBundle(t)
					dc.Learning = DefaultLearningConfig()
					field.set(&dc.Learning, tc.val)
					if err := ValidateDaemonConfig(&dc); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), field.wantSubstr) {
						t.Fatalf("ValidateDaemonConfig(%s) err = %v, want ErrInvalidConfig mentioning %s", name, err, field.wantSubstr)
					}
				})
			}
			t.Run(field.tomlKey+"/untrimmed whitespace in ValidateDaemonConfig", func(t *testing.T) {
				dc, _, _ := minimalValidBundle(t)
				dc.Learning = DefaultLearningConfig()
				field.set(&dc.Learning, " synth-untrimmed ")
				if err := ValidateDaemonConfig(&dc); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), field.wantSubstr) {
					t.Fatalf("ValidateDaemonConfig(%s untrimmed) err = %v, want ErrInvalidConfig mentioning %s", field.tomlKey, err, field.wantSubstr)
				}
			})
		}
	})

	t.Run("LoadConfigBundle rejects unknown adjudicator_engine", func(t *testing.T) {
		cfgDir := t.TempDir()
		copyExamplesBundle(t, examplesDir, cfgDir)
		writeTempFile(t, cfgDir, "config.toml", "[learning]\nadjudicator_engine = \"nonexistent-acp\"\nadjudicator_model = \"synth-judge-v1\"\nadjudicator_effort = \"high\"\n")
		_, err := LoadConfigBundle(cfgDir, examplesModelsDir)
		if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "learning.adjudicator_engine") || !strings.Contains(err.Error(), "nonexistent-acp") {
			t.Fatalf("LoadConfigBundle(unknown adjudicator_engine) err = %v, want ErrInvalidConfig mentioning learning.adjudicator_engine and nonexistent-acp", err)
		}
	})

	t.Run("LoadConfigBundle rejects adjudicator_model matching disallow_models", func(t *testing.T) {
		cases := []struct {
			name     string
			disallow string
			model    string
		}{
			{"prefix glob match", `["restricted-*"]`, "restricted-judge-v1"},
			{"slash globstar match", `["vendor/**/blocked-*"]`, "vendor/tier2/blocked-large"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfgDir := t.TempDir()
				copyExamplesBundle(t, examplesDir, cfgDir)
				writeTempFile(t, cfgDir, "config.toml", fmt.Sprintf("[learning]\nadjudicator_engine = \"agy-acp\"\nadjudicator_model = %q\nadjudicator_effort = \"xhigh\"\n", tc.model))
				routingBytes, err := os.ReadFile(filepath.Join(cfgDir, "routing.toml"))
				if err != nil {
					t.Fatalf("read routing.toml: %v", err)
				}
				updatedRouting := strings.Replace(string(routingBytes), "disallow_models = []", "disallow_models = "+tc.disallow, 1)
				if updatedRouting == string(routingBytes) {
					t.Fatal("failed to replace disallow_models in examples routing.toml")
				}
				writeTempFile(t, cfgDir, "routing.toml", updatedRouting)
				_, err = LoadConfigBundle(cfgDir, examplesModelsDir)
				if !errors.Is(err, ErrDisallowedModel) || !strings.Contains(err.Error(), "learning.adjudicator_model") || !strings.Contains(err.Error(), tc.model) {
					t.Fatalf("LoadConfigBundle(%s) err = %v, want ErrDisallowedModel mentioning learning.adjudicator_model and %q", tc.name, err, tc.model)
				}
			})
		}

		// Positive control: non-matching adjudicator_model under disallow_models succeeds.
		cfgDir := t.TempDir()
		copyExamplesBundle(t, examplesDir, cfgDir)
		writeTempFile(t, cfgDir, "config.toml", "[learning]\nadjudicator_engine = \"agy-acp\"\nadjudicator_model = \"allowed-judge-v1\"\nadjudicator_effort = \"xhigh\"\n")
		routingBytes, err := os.ReadFile(filepath.Join(cfgDir, "routing.toml"))
		if err != nil {
			t.Fatalf("read routing.toml: %v", err)
		}
		updatedRouting := strings.Replace(string(routingBytes), "disallow_models = []", `disallow_models = ["restricted-*"]`, 1)
		if updatedRouting == string(routingBytes) {
			t.Fatal("failed to replace disallow_models in examples routing.toml")
		}
		writeTempFile(t, cfgDir, "routing.toml", updatedRouting)
		bundle, err := LoadConfigBundle(cfgDir, examplesModelsDir)
		if err != nil {
			t.Fatalf("LoadConfigBundle(allowed adjudicator_model): %v", err)
		}
		if bundle.Daemon.Learning.AdjudicatorModel != "allowed-judge-v1" || bundle.Daemon.Learning.AdjudicatorEffort != "xhigh" {
			t.Fatalf("unexpected bundle learning config: %+v", bundle.Daemon.Learning)
		}
	})

	t.Run("ResolveAndValidateAll enforces learning adjudicator refs", func(t *testing.T) {
		t.Run("rejects unknown adjudicator_engine", func(t *testing.T) {
			d, e, r := minimalValidBundle(t)
			d.Learning = DefaultLearningConfig()
			d.Learning.AdjudicatorEngine = "missing-judge-eng"
			d.Learning.AdjudicatorModel = "allowed-judge-v1"
			d.Learning.AdjudicatorEffort = "high"

			profiles, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")})
			if profiles != nil {
				t.Fatalf("ResolveAndValidateAll(unknown adjudicator_engine) profiles = %+v, want nil", profiles)
			}
			if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "learning.adjudicator_engine") || !strings.Contains(err.Error(), "missing-judge-eng") {
				t.Fatalf("ResolveAndValidateAll(unknown adjudicator_engine) err = %v, want ErrInvalidConfig mentioning learning.adjudicator_engine and missing-judge-eng", err)
			}
		})

		t.Run("rejects disallowed adjudicator_model", func(t *testing.T) {
			cases := []struct {
				name     string
				disallow []string
				engine   string
				model    string
			}{
				{"prefix glob with engine", []string{"restricted-*"}, "eng", "restricted-judge-v1"},
				{"globstar without engine", []string{"vendor/**/blocked-*"}, "", "vendor/tier2/blocked-large"},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					d, e, r := minimalValidBundle(t)
					d.Learning = DefaultLearningConfig()
					d.Learning.AdjudicatorEngine = tc.engine
					d.Learning.AdjudicatorModel = tc.model
					d.Learning.AdjudicatorEffort = "xhigh"
					r.DisallowModels = tc.disallow

					profiles, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")})
					if profiles != nil {
						t.Fatalf("ResolveAndValidateAll(%s) profiles = %+v, want nil", tc.name, profiles)
					}
					if !errors.Is(err, ErrDisallowedModel) || !strings.Contains(err.Error(), "learning.adjudicator_model") || !strings.Contains(err.Error(), tc.model) {
						t.Fatalf("ResolveAndValidateAll(%s) err = %v, want ErrDisallowedModel mentioning learning.adjudicator_model and %q", tc.name, err, tc.model)
					}
				})
			}
		})

		t.Run("accepts valid adjudicator overrides", func(t *testing.T) {
			cases := []struct {
				name   string
				engine string
				model  string
				effort string
			}{
				{"engine model and effort", "eng", "allowed-judge-v1", "xhigh"},
				{"model only", "", "allowed-judge-v1", "medium"},
				{"engine only", "eng", "", "low"},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					d, e, r := minimalValidBundle(t)
					d.Learning = DefaultLearningConfig()
					d.Learning.AdjudicatorEngine = tc.engine
					d.Learning.AdjudicatorModel = tc.model
					d.Learning.AdjudicatorEffort = tc.effort
					r.DisallowModels = []string{"restricted-*"}

					profiles, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")})
					if err != nil {
						t.Fatalf("ResolveAndValidateAll(%s): %v", tc.name, err)
					}
					if len(profiles) != 1 || profiles["base"].ProfileID != "base" {
						t.Fatalf("ResolveAndValidateAll(%s) profiles = %+v, want single base profile", tc.name, profiles)
					}
				})
			}
		})
	})
}

func TestUserSettingsLearningDefaultsAndLegacyJSON(t *testing.T) {
	t.Run("DefaultUserSettings sets learning defaults", func(t *testing.T) {
		got := DefaultUserSettings()
		if !got.AutoAdjudicate {
			t.Fatal("DefaultUserSettings().AutoAdjudicate = false, want true")
		}
		if !got.AutoMacroSynthesis {
			t.Fatal("DefaultUserSettings().AutoMacroSynthesis = false, want true")
		}
		if got.PruneIdleEpochs != 0 {
			t.Fatalf("DefaultUserSettings().PruneIdleEpochs = %d, want 0", got.PruneIdleEpochs)
		}
	})

	t.Run("IsValidPruneIdleEpochs exact boundary values", func(t *testing.T) {
		cases := []struct {
			in   int
			want bool
		}{
			{-100, false},
			{-1, false},
			{0, true},
			{1, false},
			{2, false},
			{5, false},
			{8, false},
			{9, false},
			{10, true},
			{11, true},
			{50, true},
			{999, true},
			{1000, true},
			{1001, false},
			{2000, false},
			{10000, false},
		}
		for _, tc := range cases {
			if got := IsValidPruneIdleEpochs(tc.in); got != tc.want {
				t.Fatalf("IsValidPruneIdleEpochs(%d) = %v, want %v", tc.in, got, tc.want)
			}
		}
	})

	t.Run("legacy JSON without learning keys preserves defaults on DefaultUserSettings", func(t *testing.T) {
		// Empty JSON object preserves all learning defaults.
		emptyTarget := DefaultUserSettings()
		if err := json.Unmarshal([]byte(`{}`), &emptyTarget); err != nil {
			t.Fatalf("json.Unmarshal empty object: %v", err)
		}
		assertUserSettingsEqual(t, emptyTarget, DefaultUserSettings())

		// Realistic legacy blob without auto_adjudicate, auto_macro_synthesis, or prune_idle_epochs.
		legacyBlob := `{
			"theme": "tokyo-night",
			"ui_language": "ja",
			"agent_language": "en",
			"default_mode": "ask_plan",
			"default_unattended": true,
			"send_key": "ctrl_enter",
			"thinking_display": "always_expanded",
			"font_scale": "comfortable",
			"code_wrap": true,
			"hide_flow_sessions": false,
			"notify_browser": true,
			"notify_sound": false,
			"max_warm_workers": 4,
			"light_concurrency": 6,
			"heavy_concurrency": 2,
			"flow_session_retention_hours": 48,
			"flow_node_retention_hours": 120,
			"flow_node_auto_dismiss_hours": 12,
			"session_auto_archive_hours": 24,
			"feature_models": {
				"chat": {"engine": "eng", "model": "m1", "behavior_profile": "base", "effort": "medium"}
			}
		}`
		got := DefaultUserSettings()
		if err := json.Unmarshal([]byte(legacyBlob), &got); err != nil {
			t.Fatalf("json.Unmarshal legacy blob: %v", err)
		}
		if !got.AutoAdjudicate || !got.AutoMacroSynthesis || got.PruneIdleEpochs != 0 {
			t.Fatalf("legacy unmarshal clobbered learning defaults: auto_adjudicate=%v auto_macro_synthesis=%v prune_idle_epochs=%d",
				got.AutoAdjudicate, got.AutoMacroSynthesis, got.PruneIdleEpochs)
		}
		want := UserSettings{
			Theme:                     "tokyo-night",
			UILanguage:                "ja",
			AgentLanguage:             "en",
			DefaultMode:               "ask_plan",
			DefaultUnattended:         true,
			SendKey:                   "ctrl_enter",
			ThinkingDisplay:           "always_expanded",
			FontScale:                 "comfortable",
			CodeWrap:                  true,
			HideFlowSessions:          false,
			NotifyBrowser:             true,
			NotifySound:               false,
			NotifyLevel:               "all",
			NotifyDetail:              "full",
			MaxWarmWorkers:            4,
			LightConcurrency:          6,
			HeavyConcurrency:          2,
			FlowSessionRetentionHours: 48,
			FlowNodeRetentionHours:    120,
			FlowNodeAutoDismissHours:  12,
			SessionAutoArchiveHours:   24,
			AutoAdjudicate:            true,
			AutoMacroSynthesis:        true,
			ReviewSwarmEnabled:        true,
			PlanSwarmReviewRounds:     DefaultPlanSwarmReviewRounds,
			ImplSwarmReviewRounds:     DefaultImplSwarmReviewRounds,
			AutoTitleInterval:         DefaultAutoTitleInterval,
			PruneIdleEpochs:           0,
			FeatureModels: map[string]FeatureModelOverride{
				FeatureSlotChat: {Engine: "eng", Model: "m1", BehaviorProfile: "base", Effort: "medium"},
			},
		}
		assertUserSettingsEqual(t, got, want)
		assertUserSettingsEqual(t, NormalizeUserSettings(got), want)
	})

	t.Run("explicit JSON false and prune_idle_epochs override DefaultUserSettings", func(t *testing.T) {
		cases := []struct {
			name        string
			rawJSON     string
			wantAdj     bool
			wantMacro   bool
			wantPruneEp int
		}{
			{
				name:        "only auto_adjudicate false",
				rawJSON:     `{"auto_adjudicate":false}`,
				wantAdj:     false,
				wantMacro:   true,
				wantPruneEp: 0,
			},
			{
				name:        "only auto_macro_synthesis false",
				rawJSON:     `{"auto_macro_synthesis":false}`,
				wantAdj:     true,
				wantMacro:   false,
				wantPruneEp: 0,
			},
			{
				name:        "both false and explicit prune_idle_epochs",
				rawJSON:     `{"auto_adjudicate":false,"auto_macro_synthesis":false,"prune_idle_epochs":45}`,
				wantAdj:     false,
				wantMacro:   false,
				wantPruneEp: 45,
			},
			{
				name:        "both false and explicit prune_idle_epochs zero",
				rawJSON:     `{"auto_adjudicate":false,"auto_macro_synthesis":false,"prune_idle_epochs":0}`,
				wantAdj:     false,
				wantMacro:   false,
				wantPruneEp: 0,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := DefaultUserSettings()
				if err := json.Unmarshal([]byte(tc.rawJSON), &got); err != nil {
					t.Fatalf("json.Unmarshal(%s): %v", tc.name, err)
				}
				want := DefaultUserSettings()
				want.AutoAdjudicate = tc.wantAdj
				want.AutoMacroSynthesis = tc.wantMacro
				want.PruneIdleEpochs = tc.wantPruneEp
				assertUserSettingsEqual(t, got, want)
			})
		}

		// Marshal -> Unmarshal round-trip preserves exact JSON keys and false/non-zero values.
		orig := DefaultUserSettings()
		orig.AutoAdjudicate = false
		orig.AutoMacroSynthesis = false
		orig.PruneIdleEpochs = 75
		encoded, err := json.Marshal(orig)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		encStr := string(encoded)
		for _, tok := range []string{`"auto_adjudicate":false`, `"auto_macro_synthesis":false`, `"prune_idle_epochs":75`} {
			if !strings.Contains(encStr, tok) {
				t.Fatalf("marshaled JSON %s missing %s", encStr, tok)
			}
		}
		roundTrip := DefaultUserSettings()
		if err := json.Unmarshal(encoded, &roundTrip); err != nil {
			t.Fatalf("json.Unmarshal round-trip: %v", err)
		}
		assertUserSettingsEqual(t, roundTrip, orig)
	})

	t.Run("NormalizeUserSettings and CloneUserSettings handle learning fields", func(t *testing.T) {
		normCases := []struct {
			name        string
			inAdj       bool
			inMacro     bool
			inPrune     int
			wantPruneEp int
		}{
			{"zero preserved with defaults", true, true, 0, 0},
			{"exact lower bound 10 preserved with false flags", false, false, 10, 10},
			{"mid value preserved", false, true, 50, 50},
			{"exact upper bound 1000 preserved", true, false, 1000, 1000},
			{"negative reset to zero", false, true, -1, 0},
			{"gap lower 1 reset to zero", true, false, 1, 0},
			{"gap upper 9 reset to zero", false, false, 9, 0},
			{"above max 1001 reset to zero", true, true, 1001, 0},
		}
		for _, tc := range normCases {
			t.Run(tc.name, func(t *testing.T) {
				in := DefaultUserSettings()
				in.AutoAdjudicate = tc.inAdj
				in.AutoMacroSynthesis = tc.inMacro
				in.PruneIdleEpochs = tc.inPrune

				got := NormalizeUserSettings(in)
				want := DefaultUserSettings()
				want.AutoAdjudicate = tc.inAdj
				want.AutoMacroSynthesis = tc.inMacro
				want.PruneIdleEpochs = tc.wantPruneEp
				assertUserSettingsEqual(t, got, want)
			})
		}

		orig := DefaultUserSettings()
		orig.AutoAdjudicate = false
		orig.AutoMacroSynthesis = false
		orig.PruneIdleEpochs = 40
		cloned := CloneUserSettings(orig)
		assertUserSettingsEqual(t, cloned, orig)

		cloned.AutoAdjudicate = true
		cloned.AutoMacroSynthesis = true
		cloned.PruneIdleEpochs = 100
		if orig.AutoAdjudicate || orig.AutoMacroSynthesis || orig.PruneIdleEpochs != 40 {
			t.Fatalf("mutating clone affected original learning fields: %+v", orig)
		}
	})
}

func TestFullAutoConsolidateConfigAndUserSettings(t *testing.T) {
	dir := isolateXDGEnv(t)

	t.Run("defaults are false", func(t *testing.T) {
		if got := DefaultLearningConfig().FullAutoConsolidate; got {
			t.Fatalf("DefaultLearningConfig().FullAutoConsolidate = %v, want false", got)
		}
		if got := DefaultUserSettings().FullAutoConsolidate; got {
			t.Fatalf("DefaultUserSettings().FullAutoConsolidate = %v, want false", got)
		}
	})

	t.Run("toml full_auto_consolidate sets and defaults", func(t *testing.T) {
		enabledPath := writeTempFile(t, dir, "fac-enabled.toml", "[learning]\nfull_auto_consolidate = true\n")
		cfg, err := LoadDaemonConfig(enabledPath)
		if err != nil {
			t.Fatalf("LoadDaemonConfig(full_auto_consolidate = true): %v", err)
		}
		if !cfg.Learning.FullAutoConsolidate {
			t.Fatal("cfg.Learning.FullAutoConsolidate = false, want true")
		}
		if !cfg.Learning.AutoAdjudicate {
			t.Fatal("cfg.Learning.AutoAdjudicate = false, want true (sibling learning default must be preserved)")
		}

		omittedPath := writeTempFile(t, dir, "fac-omitted.toml", "[learning]\nprune_idle_epochs = 30\n")
		cfgOmitted, err := LoadDaemonConfig(omittedPath)
		if err != nil {
			t.Fatalf("LoadDaemonConfig(omitted full_auto_consolidate): %v", err)
		}
		if cfgOmitted.Learning.FullAutoConsolidate {
			t.Fatal("cfg.Learning.FullAutoConsolidate = true, want false when key omitted")
		}
		if cfgOmitted.Learning.PruneIdleEpochs != 30 {
			t.Fatalf("cfg.Learning.PruneIdleEpochs = %d, want 30", cfgOmitted.Learning.PruneIdleEpochs)
		}

		explicitFalsePath := writeTempFile(t, dir, "fac-false.toml", "[learning]\nfull_auto_consolidate = false\n")
		cfgFalse, err := LoadDaemonConfig(explicitFalsePath)
		if err != nil {
			t.Fatalf("LoadDaemonConfig(full_auto_consolidate = false): %v", err)
		}
		if cfgFalse.Learning.FullAutoConsolidate {
			t.Fatal("cfg.Learning.FullAutoConsolidate = true, want false when explicitly false")
		}
	})

	t.Run("NormalizeUserSettings preserves full_auto_consolidate", func(t *testing.T) {
		in := DefaultUserSettings()
		in.FullAutoConsolidate = true
		got := NormalizeUserSettings(in)
		if !got.FullAutoConsolidate {
			t.Fatal("NormalizeUserSettings reset FullAutoConsolidate = true to false")
		}
		want := DefaultUserSettings()
		want.FullAutoConsolidate = true
		assertUserSettingsEqual(t, got, want)

		off := DefaultUserSettings()
		off.FullAutoConsolidate = false
		assertUserSettingsEqual(t, NormalizeUserSettings(off), DefaultUserSettings())
	})

	t.Run("CloneUserSettings preserves full_auto_consolidate independently", func(t *testing.T) {
		orig := DefaultUserSettings()
		orig.FullAutoConsolidate = true
		cloned := CloneUserSettings(orig)
		assertUserSettingsEqual(t, cloned, orig)
		if !cloned.FullAutoConsolidate {
			t.Fatal("CloneUserSettings dropped FullAutoConsolidate = true")
		}
		cloned.FullAutoConsolidate = false
		if !orig.FullAutoConsolidate {
			t.Fatal("mutating clone affected original FullAutoConsolidate")
		}
	})

	t.Run("equality distinguishes full_auto_consolidate and json round-trips", func(t *testing.T) {
		off := DefaultUserSettings()
		on := DefaultUserSettings()
		on.FullAutoConsolidate = true
		if off.FullAutoConsolidate == on.FullAutoConsolidate {
			t.Fatal("FullAutoConsolidate did not differ between constructed settings")
		}
		offJSON, err := json.Marshal(off)
		if err != nil {
			t.Fatalf("json.Marshal(off): %v", err)
		}
		onJSON, err := json.Marshal(on)
		if err != nil {
			t.Fatalf("json.Marshal(on): %v", err)
		}
		if string(offJSON) == string(onJSON) {
			t.Fatal("UserSettings differing only in FullAutoConsolidate serialized identically")
		}
		if !strings.Contains(string(onJSON), `"full_auto_consolidate":true`) {
			t.Fatalf("onJSON missing full_auto_consolidate tag: %s", onJSON)
		}

		roundTrip := DefaultUserSettings()
		if err := json.Unmarshal([]byte(`{"full_auto_consolidate":true}`), &roundTrip); err != nil {
			t.Fatalf("json.Unmarshal full_auto_consolidate: %v", err)
		}
		assertUserSettingsEqual(t, roundTrip, on)

		legacy := DefaultUserSettings()
		if err := json.Unmarshal([]byte(`{"theme":"tokyo-night"}`), &legacy); err != nil {
			t.Fatalf("json.Unmarshal legacy blob: %v", err)
		}
		if legacy.FullAutoConsolidate {
			t.Fatal("legacy JSON without full_auto_consolidate yielded true, want false")
		}
	})
}

func TestOpenAIHTTPEngineSpecDefaultsAndValidation(t *testing.T) {
	dir := isolateXDGEnv(t)

	t.Run("valid openai_http defaults and explicit headers", func(t *testing.T) {
		p := writeTempFile(t, dir, "engines-openai-valid.toml", `
[engines.provider-http]
kind = "openai_http"
endpoint = "https://api.example.invalid/v1"
max_rpm = 120
session_id_header = "X-Session-ID"
supports_reasoning_effort = true

[engines.provider-http.extra_headers]
X-Tenant = "team-alpha"
Content-Type = "application/json"
`)
		cfg, err := LoadEnginesConfig(p)
		if err != nil {
			t.Fatalf("LoadEnginesConfig valid openai_http: %v", err)
		}
		spec, ok := cfg.Engines["provider-http"]
		if !ok {
			t.Fatal("missing provider-http engine")
		}
		if spec.Kind != "openai_http" {
			t.Fatalf("Kind = %q, want openai_http", spec.Kind)
		}
		if spec.MaxConcurrentRequests != 8 || spec.DefaultMaxTokens != 32768 || spec.ReadOnlyMaxTokens != 16384 || spec.ActivityTimeoutS != 300 {
			t.Fatalf("openai_http defaults mismatch: conc=%d defTok=%d roTok=%d actTimeout=%d",
				spec.MaxConcurrentRequests, spec.DefaultMaxTokens, spec.ReadOnlyMaxTokens, spec.ActivityTimeoutS)
		}
		if spec.MaxRPM != 120 || spec.SessionIDHeader != "X-Session-ID" || !spec.SupportsReasoningEffort {
			t.Fatalf("explicit fields mismatch: %+v", spec)
		}
		if spec.ExtraHeaders["X-Tenant"] != "team-alpha" || spec.ExtraHeaders["Content-Type"] != "application/json" {
			t.Fatalf("extra_headers mismatch: %+v", spec.ExtraHeaders)
		}
	})

	t.Run("unknown kind rejected", func(t *testing.T) {
		for _, kind := range []string{"anthropic_http", "grpc", "http_json", "   "} {
			ec := EnginesConfig{
				Engines: map[string]EngineSpec{
					"provider-http": {Kind: kind, Endpoint: "https://api.example.invalid/v1", Command: "mock-acp"},
				},
			}
			if err := ValidateEnginesConfig(&ec); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("kind %q err = %v, want ErrInvalidConfig", kind, err)
			}
		}
	})

	t.Run("negative numeric limits rejected", func(t *testing.T) {
		cases := []struct {
			name   string
			mutate func(*EngineSpec)
		}{
			{"max_concurrent_requests", func(s *EngineSpec) { s.MaxConcurrentRequests = -1 }},
			{"max_rpm", func(s *EngineSpec) { s.MaxRPM = -1 }},
			{"default_max_tokens", func(s *EngineSpec) { s.DefaultMaxTokens = -1 }},
			{"read_only_max_tokens", func(s *EngineSpec) { s.ReadOnlyMaxTokens = -1 }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				spec := EngineSpec{Kind: "openai_http", Endpoint: "https://api.example.invalid/v1"}
				tc.mutate(&spec)
				ec := EnginesConfig{Engines: map[string]EngineSpec{"provider-http": spec}}
				if err := ValidateEnginesConfig(&ec); !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("%s err = %v, want ErrInvalidConfig", tc.name, err)
				}
			})
		}
	})

	t.Run("bad session_id_header rejected", func(t *testing.T) {
		badHeaders := []string{
			"   ",
			"X Session",
			"X-Session\tID",
			"X-Session\r\n",
			"X-Session\nInjected",
			"X-Session\x00ID",
			"Authorization",
			"authorization",
			"X-API-Key",
			"x-api-key",
			"Host",
			"Content-Length",
			"Content-Type",
			"Transfer-Encoding",
		}
		for _, hdr := range badHeaders {
			ec := EnginesConfig{
				Engines: map[string]EngineSpec{
					"provider-http": {
						Kind:            "openai_http",
						Endpoint:        "https://api.example.invalid/v1",
						SessionIDHeader: hdr,
					},
				},
			}
			if err := ValidateEnginesConfig(&ec); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("session_id_header %q err = %v, want ErrInvalidConfig", hdr, err)
			}
		}
	})

	t.Run("bad extra_headers rejected", func(t *testing.T) {
		badCases := []struct {
			name string
			k, v string
		}{
			{"empty key", "", "val"},
			{"blank key", "   ", "val"},
			{"space in key", "X Bad", "val"},
			{"cr in key", "X-Bad\r", "val"},
			{"lf in key", "X-Bad\n", "val"},
			{"control in key", "X-Bad\x07", "val"},
			{"cr in value", "X-Ok", "bad\rval"},
			{"lf in value", "X-Ok", "bad\nval"},
			{"nul in value", "X-Ok", "bad\x00val"},
			{"reserved Authorization", "Authorization", "Bearer tok"},
			{"reserved X-API-Key", "X-Api-Key", "tok"},
			{"reserved Host", "Host", "evil.invalid"},
			{"reserved Content-Length", "Content-Length", "99"},
			{"reserved Transfer-Encoding", "Transfer-Encoding", "chunked"},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				ec := EnginesConfig{
					Engines: map[string]EngineSpec{
						"provider-http": {
							Kind:         "openai_http",
							Endpoint:     "https://api.example.invalid/v1",
							ExtraHeaders: map[string]string{tc.k: tc.v},
						},
					},
				}
				if err := ValidateEnginesConfig(&ec); !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("extra_headers[%q]=%q err = %v, want ErrInvalidConfig", tc.k, tc.v, err)
				}
			})
		}
	})
}

func TestSwarmConfigAndMaxConcurrentSubprocessesValidation(t *testing.T) {
	t.Run("max_concurrent_subprocesses bounds", func(t *testing.T) {
		d, _, _ := minimalValidBundle(t)
		for _, valid := range []int{0, 2, 4} {
			d.MaxConcurrentSubprocesses = valid
			if err := ValidateDaemonConfig(&d); err != nil {
				t.Fatalf("max_concurrent_subprocesses=%d unexpected err: %v", valid, err)
			}
		}
		for _, invalid := range []int{-1, 1} {
			d.MaxConcurrentSubprocesses = invalid
			if err := ValidateDaemonConfig(&d); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("max_concurrent_subprocesses=%d err = %v, want ErrInvalidConfig", invalid, err)
			}
		}
	})

	t.Run("swarm top-level bounds and valid review preset", func(t *testing.T) {
		d, e, r := minimalValidBundle(t)
		d.Swarm = DefaultSwarmConfig()
		d.Swarm.Presets = map[string]SwarmPresetConfig{
			"code-review": {
				Kind:               "review",
				IsolationMode:      "blind",
				AnchorAdjudicates:  true,
				DefaultWorkerCount: 4,
				MaxWorkers:         5,
				Quorum:             2,
				FallbackMaxWorkers: 2,
				TimeoutS:           120,
				MaxCostUSD:         1.5,
				Anchor: &SwarmMemberTemplate{
					ID:              "anchor-main",
					Role:            RoleReviewer,
					Engine:          "eng",
					Model:           "model-a",
					Effort:          "high",
					BehaviorProfile: "base",
					MaxToolSteps:    10,
				},
				Lenses: []SwarmMemberTemplate{
					{ID: "lens-sec", Role: RoleReviewer, Engine: "eng", Model: "model-b", Effort: "xhigh", BehaviorProfile: "base", MaxToolSteps: 15},
					{ID: "lens-perf", Role: RoleFast, Effort: "low"},
					{ID: "lens-logic", Role: RoleReviewer, Effort: "medium"},
					{ID: "lens-spec", Role: RoleReviewer, Effort: "high"},
				},
			},
		}
		if err := ValidateDaemonConfig(&d); err != nil {
			t.Fatalf("ValidateDaemonConfig valid swarm: %v", err)
		}
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); err != nil {
			t.Fatalf("ResolveAndValidateAll valid swarm: %v", err)
		}

		badScalars := []struct {
			name   string
			mutate func(*SwarmConfig)
		}{
			{"negative max_workers_per_swarm", func(s *SwarmConfig) { s.MaxWorkersPerSwarm = -1 }},
			{"max_workers_per_swarm > 16", func(s *SwarmConfig) { s.MaxWorkersPerSwarm = 17 }},
			{"negative max_review_workers", func(s *SwarmConfig) { s.MaxReviewWorkers = -1 }},
			{"max_review_workers > 5", func(s *SwarmConfig) { s.MaxReviewWorkers = 6 }},
			{"negative default_timeout_s", func(s *SwarmConfig) { s.DefaultTimeoutS = -1 }},
			{"negative anchor_timeout_s", func(s *SwarmConfig) { s.AnchorTimeoutS = -1 }},
			{"negative default_max_tool_steps", func(s *SwarmConfig) { s.DefaultMaxToolSteps = -1 }},
			{"negative retention_hours", func(s *SwarmConfig) { s.RetentionHours = -1 }},
			{"negative default_max_cost_usd", func(s *SwarmConfig) { s.DefaultMaxCostUSD = -0.01 }},
			{"NaN default_max_cost_usd", func(s *SwarmConfig) { s.DefaultMaxCostUSD = math.NaN() }},
			{"Inf default_max_cost_usd", func(s *SwarmConfig) { s.DefaultMaxCostUSD = math.Inf(1) }},
		}
		for _, tc := range badScalars {
			t.Run(tc.name, func(t *testing.T) {
				dc, _, _ := minimalValidBundle(t)
				dc.Swarm = DefaultSwarmConfig()
				tc.mutate(&dc.Swarm)
				if err := ValidateDaemonConfig(&dc); !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("%s err = %v, want ErrInvalidConfig", tc.name, err)
				}
			})
		}
	})

	t.Run("preset bounds, review cap, duplicate lens IDs, and invalid fields", func(t *testing.T) {
		cases := []struct {
			name   string
			mutate func(*SwarmConfig)
		}{
			{
				name:   "blank preset name",
				mutate: func(s *SwarmConfig) { s.Presets = map[string]SwarmPresetConfig{"   ": {Kind: "explore"}} },
			},
			{
				name:   "invalid kind",
				mutate: func(s *SwarmConfig) { s.Presets = map[string]SwarmPresetConfig{"p1": {Kind: "debate"}} },
			},
			{
				name:   "empty kind",
				mutate: func(s *SwarmConfig) { s.Presets = map[string]SwarmPresetConfig{"p1": {Kind: ""}} },
			},
			{
				name: "invalid isolation_mode",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"p1": {Kind: "explore", IsolationMode: "isolated"}}
				},
			},
			{
				name: "review preset max_workers > 5",
				mutate: func(s *SwarmConfig) {
					s.MaxWorkersPerSwarm = 10
					s.Presets = map[string]SwarmPresetConfig{"rev": {Kind: "review", MaxWorkers: 6}}
				},
			},
			{
				name: "review preset default_worker_count > custom review cap",
				mutate: func(s *SwarmConfig) {
					s.MaxReviewWorkers = 3
					s.Presets = map[string]SwarmPresetConfig{"rev": {Kind: "review", DefaultWorkerCount: 4}}
				},
			},
			{
				name: "review preset with 8 lenses and omitted max_workers",
				mutate: func(s *SwarmConfig) {
					s.MaxWorkersPerSwarm = 16
					s.Presets = map[string]SwarmPresetConfig{
						"rev": {
							Kind: "review",
							Lenses: []SwarmMemberTemplate{
								{ID: "l1"}, {ID: "l2"}, {ID: "l3"}, {ID: "l4"},
								{ID: "l5"}, {ID: "l6"}, {ID: "l7"}, {ID: "l8"},
							},
						},
					}
				},
			},
			{
				name: "review preset with 5 lenses plus 1 anchor exceeds review cap",
				mutate: func(s *SwarmConfig) {
					s.MaxWorkersPerSwarm = 10
					s.Presets = map[string]SwarmPresetConfig{
						"rev": {
							Kind:       "review",
							MaxWorkers: 5,
							Anchor:     &SwarmMemberTemplate{ID: "anchor"},
							Lenses: []SwarmMemberTemplate{
								{ID: "l1"}, {ID: "l2"}, {ID: "l3"}, {ID: "l4"}, {ID: "l5"},
							},
						},
					}
				},
			},
			{
				name: "custom kind blind preset max_workers > review cap",
				mutate: func(s *SwarmConfig) {
					s.MaxWorkersPerSwarm = 10
					s.Presets = map[string]SwarmPresetConfig{
						"blind-custom": {Kind: "custom", IsolationMode: "blind", MaxWorkers: 6},
					}
				},
			},
			{
				name: "custom kind anchor_adjudicates preset max_workers > review cap",
				mutate: func(s *SwarmConfig) {
					s.MaxWorkersPerSwarm = 10
					s.Presets = map[string]SwarmPresetConfig{
						"adj-custom": {Kind: "custom", AnchorAdjudicates: true, MaxWorkers: 6},
					}
				},
			},
			{
				name: "review named custom preset max_workers > review cap",
				mutate: func(s *SwarmConfig) {
					s.MaxWorkersPerSwarm = 10
					s.Presets = map[string]SwarmPresetConfig{
						"review": {Kind: "custom", MaxWorkers: 6},
					}
				},
			},
			{
				name: "final_review named custom preset max_workers > review cap",
				mutate: func(s *SwarmConfig) {
					s.MaxWorkersPerSwarm = 10
					s.Presets = map[string]SwarmPresetConfig{
						"FINAL_REVIEW": {Kind: "custom", MaxWorkers: 6},
					}
				},
			},
			{
				name: "explore lenses exceed effective swarm cap",
				mutate: func(s *SwarmConfig) {
					s.MaxWorkersPerSwarm = 6
					s.Presets = map[string]SwarmPresetConfig{
						"exp": {
							Kind: "explore",
							Lenses: []SwarmMemberTemplate{
								{ID: "l1"}, {ID: "l2"}, {ID: "l3"}, {ID: "l4"},
								{ID: "l5"}, {ID: "l6"}, {ID: "l7"},
							},
						},
					}
				},
			},
			{
				name: "explore lenses plus anchor exceed effective swarm cap",
				mutate: func(s *SwarmConfig) {
					s.MaxWorkersPerSwarm = 6
					s.Presets = map[string]SwarmPresetConfig{
						"exp": {
							Kind:   "explore",
							Anchor: &SwarmMemberTemplate{ID: "anchor"},
							Lenses: []SwarmMemberTemplate{
								{ID: "l1"}, {ID: "l2"}, {ID: "l3"}, {ID: "l4"},
								{ID: "l5"}, {ID: "l6"},
							},
						},
					}
				},
			},
			{
				name: "explore lenses exceed preset max_workers",
				mutate: func(s *SwarmConfig) {
					s.MaxWorkersPerSwarm = 10
					s.Presets = map[string]SwarmPresetConfig{
						"exp": {
							Kind:       "explore",
							MaxWorkers: 3,
							Lenses: []SwarmMemberTemplate{
								{ID: "l1"}, {ID: "l2"}, {ID: "l3"}, {ID: "l4"},
							},
						},
					}
				},
			},
			{
				name: "default_worker_count > max_workers",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"exp": {Kind: "explore", MaxWorkers: 3, DefaultWorkerCount: 4}}
				},
			},
			{
				name: "explore max_workers exceeds effective swarm cap",
				mutate: func(s *SwarmConfig) {
					s.MaxWorkersPerSwarm = 0 // effective default 6
					s.Presets = map[string]SwarmPresetConfig{"exp": {Kind: "explore", MaxWorkers: 7}}
				},
			},
			{
				name: "negative preset max_cost_usd",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"exp": {Kind: "explore", MaxCostUSD: -1.0}}
				},
			},
			{
				name: "NaN preset max_cost_usd",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"exp": {Kind: "explore", MaxCostUSD: math.NaN()}}
				},
			},
			{
				name: "negative preset default_worker_count",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"exp": {Kind: "explore", DefaultWorkerCount: -1}}
				},
			},
			{
				name: "negative preset max_workers",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"exp": {Kind: "explore", MaxWorkers: -1}}
				},
			},
			{
				name: "negative preset quorum",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"exp": {Kind: "explore", Quorum: -1}}
				},
			},
			{
				name: "negative preset fallback_max_workers",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"exp": {Kind: "explore", FallbackMaxWorkers: -1}}
				},
			},
			{
				name: "negative preset timeout_s",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"exp": {Kind: "explore", TimeoutS: -1}}
				},
			},
			{
				name: "blank anchor ID",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"p1": {Kind: "review", Anchor: &SwarmMemberTemplate{ID: ""}}}
				},
			},
			{
				name: "control char in anchor engine",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"p1": {Kind: "review", Anchor: &SwarmMemberTemplate{ID: "a1", Engine: "eng\r\n"}}}
				},
			},
			{
				name: "duplicate lens ID",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{
						"p1": {Kind: "explore", Lenses: []SwarmMemberTemplate{{ID: "lens-a"}, {ID: "lens-a"}}},
					}
				},
			},
			{
				name: "lens ID duplicates anchor ID",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{
						"p1": {Kind: "review", Anchor: &SwarmMemberTemplate{ID: "same-id"}, Lenses: []SwarmMemberTemplate{{ID: "same-id"}}},
					}
				},
			},
			{
				name: "blank lens ID",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"p1": {Kind: "plan", Lenses: []SwarmMemberTemplate{{ID: "  "}}}}
				},
			},
			{
				name: "invalid member effort",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"p1": {Kind: "custom", Lenses: []SwarmMemberTemplate{{ID: "l1", Effort: "ultra"}}}}
				},
			},
			{
				name: "invalid member role",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"p1": {Kind: "custom", Lenses: []SwarmMemberTemplate{{ID: "l1", Role: RoleID("critic")}}}}
				},
			},
			{
				name: "negative member max_tool_steps",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"p1": {Kind: "custom", Lenses: []SwarmMemberTemplate{{ID: "l1", MaxToolSteps: -1}}}}
				},
			},
			{
				name: "control char in member model",
				mutate: func(s *SwarmConfig) {
					s.Presets = map[string]SwarmPresetConfig{"p1": {Kind: "custom", Lenses: []SwarmMemberTemplate{{ID: "l1", Model: "model-a\ninjected"}}}}
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dc, _, _ := minimalValidBundle(t)
				dc.Swarm = DefaultSwarmConfig()
				tc.mutate(&dc.Swarm)
				if err := ValidateDaemonConfig(&dc); !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("%s err = %v, want ErrInvalidConfig", tc.name, err)
				}
			})
		}
	})

	t.Run("cross-file swarm refs checked in ResolveAndValidateAll only", func(t *testing.T) {
		d, e, r := minimalValidBundle(t)
		r.DisallowModels = []string{"blocked-*"}
		d.Swarm = DefaultSwarmConfig()
		d.Swarm.Presets = map[string]SwarmPresetConfig{
			"rev": {
				Kind:   "review",
				Anchor: &SwarmMemberTemplate{ID: "anchor-1", Engine: "missing-engine", Model: "blocked-v1", BehaviorProfile: "missing-prof"},
				Lenses: []SwarmMemberTemplate{{ID: "lens-1", Engine: "eng", Model: "model-a", BehaviorProfile: "base"}},
			},
		}
		// Standalone ValidateDaemonConfig MUST pass without engines/profiles/routing.
		if err := ValidateDaemonConfig(&d); err != nil {
			t.Fatalf("ValidateDaemonConfig alone should not enforce cross-file refs, got %v", err)
		}
		// Undefined engine on anchor rejected.
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("undefined anchor engine err = %v, want ErrInvalidConfig", err)
		}
		// Undefined behavior_profile on anchor rejected.
		d.Swarm.Presets["rev"].Anchor.Engine = "eng"
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("undefined anchor behavior_profile err = %v, want ErrInvalidConfig", err)
		}
		// Disallowed model on anchor rejected with ErrDisallowedModel.
		d.Swarm.Presets["rev"].Anchor.BehaviorProfile = "base"
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); !errors.Is(err, ErrDisallowedModel) {
			t.Fatalf("disallowed anchor model err = %v, want ErrDisallowedModel", err)
		}
		// Disallowed model on lens rejected with ErrDisallowedModel.
		d.Swarm.Presets["rev"].Anchor.Model = "model-a"
		d.Swarm.Presets["rev"].Lenses[0].Model = "blocked-lens"
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); !errors.Is(err, ErrDisallowedModel) {
			t.Fatalf("disallowed lens model err = %v, want ErrDisallowedModel", err)
		}
		// Undefined engine on lens rejected.
		d.Swarm.Presets["rev"].Lenses[0].Model = "model-b"
		d.Swarm.Presets["rev"].Lenses[0].Engine = "unknown-eng"
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("undefined lens engine err = %v, want ErrInvalidConfig", err)
		}
		// Undefined behavior_profile on lens rejected.
		d.Swarm.Presets["rev"].Lenses[0].Engine = "eng"
		d.Swarm.Presets["rev"].Lenses[0].BehaviorProfile = "missing-lens-prof"
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("undefined lens behavior_profile err = %v, want ErrInvalidConfig", err)
		}
	})
}

func TestQuotaBucketConfigDefaultsAndValidation(t *testing.T) {
	dir := isolateXDGEnv(t)

	t.Run("TOML round-trip preserves wait_on_exhaustion=false and defaults", func(t *testing.T) {
		p := writeTempFile(t, dir, "quota-buckets-valid.toml", `
[quota.buckets.api-primary]
daily_token_limit = 500000
daily_cost_usd_limit = 10.0
rolling_24h_cost_usd_limit = 15.0
monthly_cost_usd_limit = 200.0
soft_daily_limit = true
wait_on_exhaustion = false
billing_cycle_day = 15
billing_timezone = "UTC"
fallback_engine = "mock-engine"
fallback_model = "model-b"
fallback_effort = "medium"
pricing_input_per_m = 1.25
pricing_cached_input_per_m = 0.25
pricing_output_per_m = 5.0

[quota.buckets.api-defaults]
monthly_token_limit = 1000000
`)
		cfg, err := LoadDaemonConfig(p)
		if err != nil {
			t.Fatalf("LoadDaemonConfig valid quota buckets: %v", err)
		}
		primary, ok := cfg.Quota.Buckets["api-primary"]
		if !ok {
			t.Fatal("missing api-primary bucket")
		}
		if primary.WaitOnExhaustion == nil || *primary.WaitOnExhaustion {
			t.Fatalf("api-primary.WaitOnExhaustion = %v, want non-nil false", primary.WaitOnExhaustion)
		}
		if primary.Mode != "budget_rate" || primary.OnSoftDailyLimit != "fallback" || primary.BillingCycleDay != 15 || primary.BillingTimezone != "UTC" {
			t.Fatalf("api-primary fields mismatch: %+v", primary)
		}
		if primary.WarnRemainingRatio != 0.30 || primary.PricingInputPerM != 1.25 || primary.PricingCachedInputPerM != 0.25 || primary.PricingOutputPerM != 5.0 {
			t.Fatalf("api-primary numeric fields mismatch: %+v", primary)
		}
		defB, ok := cfg.Quota.Buckets["api-defaults"]
		if !ok {
			t.Fatal("missing api-defaults bucket")
		}
		if defB.WaitOnExhaustion != nil {
			t.Fatalf("api-defaults.WaitOnExhaustion = %v, want nil", *defB.WaitOnExhaustion)
		}
		if defB.Mode != "budget_rate" || defB.OnSoftDailyLimit != "warn" || defB.BillingCycleDay != 1 || defB.BillingTimezone != "UTC" {
			t.Fatalf("api-defaults defaults mismatch: %+v", defB)
		}
	})

	t.Run("standalone bucket validation bounds and invalid fields", func(t *testing.T) {
		validDays := []int{0, 1, 31}
		for _, day := range validDays {
			d, _, _ := minimalValidBundle(t)
			d.Quota.Buckets = map[string]QuotaBucketConfig{
				"b1": {BillingCycleDay: day, BillingTimezone: "UTC", WarnRemainingRatio: 0.5},
			}
			if err := ValidateDaemonConfig(&d); err != nil {
				t.Fatalf("billing_cycle_day=%d unexpected err: %v", day, err)
			}
		}

		cases := []struct {
			name    string
			buckets map[string]QuotaBucketConfig
		}{
			{"blank bucket key", map[string]QuotaBucketConfig{"   ": {}}},
			{"invalid mode", map[string]QuotaBucketConfig{"b1": {Mode: "fixed"}}},
			{"command mode without top-level probe_command", map[string]QuotaBucketConfig{"b1": {Mode: "command"}}},
			{"negative daily_token_limit", map[string]QuotaBucketConfig{"b1": {DailyTokenLimit: -1}}},
			{"negative monthly_token_limit", map[string]QuotaBucketConfig{"b1": {MonthlyTokenLimit: -1}}},
			{"negative daily_cost_usd_limit", map[string]QuotaBucketConfig{"b1": {DailyCostUSDLimit: -0.1}}},
			{"NaN rolling_24h_cost_usd_limit", map[string]QuotaBucketConfig{"b1": {Rolling24hCostUSDLimit: math.NaN()}}},
			{"Inf monthly_cost_usd_limit", map[string]QuotaBucketConfig{"b1": {MonthlyCostUSDLimit: math.Inf(1)}}},
			{"negative pricing_input_per_m", map[string]QuotaBucketConfig{"b1": {PricingInputPerM: -1}}},
			{"negative pricing_cached_input_per_m", map[string]QuotaBucketConfig{"b1": {PricingCachedInputPerM: -1}}},
			{"Inf pricing_output_per_m", map[string]QuotaBucketConfig{"b1": {PricingOutputPerM: math.Inf(-1)}}},
			{"warn_remaining_ratio < 0", map[string]QuotaBucketConfig{"b1": {WarnRemainingRatio: -0.01}}},
			{"warn_remaining_ratio > 1", map[string]QuotaBucketConfig{"b1": {WarnRemainingRatio: 1.01}}},
			{"warn_remaining_ratio NaN", map[string]QuotaBucketConfig{"b1": {WarnRemainingRatio: math.NaN()}}},
			{"invalid on_soft_daily_limit", map[string]QuotaBucketConfig{"b1": {OnSoftDailyLimit: "block"}}},
			{"billing_cycle_day -1", map[string]QuotaBucketConfig{"b1": {BillingCycleDay: -1}}},
			{"billing_cycle_day 32", map[string]QuotaBucketConfig{"b1": {BillingCycleDay: 32}}},
			{"invalid billing_timezone", map[string]QuotaBucketConfig{"b1": {BillingTimezone: "Mars/Olympus"}}},
			{"whitespace billing_timezone", map[string]QuotaBucketConfig{"b1": {BillingTimezone: "   "}}},
			{"invalid fallback_effort", map[string]QuotaBucketConfig{"b1": {FallbackEffort: "turbo"}}},
			{"newline in fallback_engine", map[string]QuotaBucketConfig{"b1": {FallbackEngine: "eng\nbad"}}},
			{"control char in fallback_model", map[string]QuotaBucketConfig{"b1": {FallbackModel: "model-a\x00"}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				d, _, _ := minimalValidBundle(t)
				d.Quota.Buckets = tc.buckets
				if err := ValidateDaemonConfig(&d); !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("%s err = %v, want ErrInvalidConfig", tc.name, err)
				}
			})
		}
	})

	t.Run("per-bucket command mode requires quota.probe_command even when top-level mode is budget_rate", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			probeCmd []string
			wantErr  bool
		}{
			{"empty probe_command rejected", nil, true},
			{"whitespace probe_command rejected", []string{"   "}, true},
			{"valid probe_command accepted", []string{"my-quota", "--json"}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				d, _, _ := minimalValidBundle(t)
				d.Quota.Mode = "budget_rate"
				d.Quota.ProbeCommand = tc.probeCmd
				d.Quota.Buckets = map[string]QuotaBucketConfig{
					"cmd-bucket": {Mode: "command"},
				}
				err := ValidateDaemonConfig(&d)
				if tc.wantErr {
					if !errors.Is(err, ErrInvalidConfig) {
						t.Fatalf("err = %v, want ErrInvalidConfig", err)
					}
					if !strings.Contains(err.Error(), "probe_command") {
						t.Fatalf("err = %q, want mention of probe_command", err.Error())
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
			})
		}
	})

	t.Run("cross-file fallback_engine and disallowed fallback_model in ResolveAndValidateAll", func(t *testing.T) {
		d, e, r := minimalValidBundle(t)
		r.DisallowModels = []string{"blocked-*"}
		d.Quota.Buckets = map[string]QuotaBucketConfig{
			"api-primary": {
				Mode:               "budget_rate",
				WarnRemainingRatio: 0.3,
				BillingCycleDay:    1,
				BillingTimezone:    "UTC",
				FallbackEngine:     "missing-fallback-eng",
				FallbackModel:      "blocked-fallback",
				FallbackEffort:     "high",
			},
		}
		// Standalone ValidateDaemonConfig MUST pass without engines/routing.
		if err := ValidateDaemonConfig(&d); err != nil {
			t.Fatalf("ValidateDaemonConfig alone should not enforce cross-file bucket refs, got %v", err)
		}
		// Undefined fallback_engine rejected.
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("undefined fallback_engine err = %v, want ErrInvalidConfig", err)
		}
		// Disallowed fallback_model rejected with ErrDisallowedModel.
		b := d.Quota.Buckets["api-primary"]
		b.FallbackEngine = "eng"
		d.Quota.Buckets["api-primary"] = b
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); !errors.Is(err, ErrDisallowedModel) {
			t.Fatalf("disallowed fallback_model err = %v, want ErrDisallowedModel", err)
		}
		// Valid fallback_engine and allowed fallback_model accepted.
		b.FallbackModel = "model-b"
		d.Quota.Buckets["api-primary"] = b
		if _, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{baseRawProfile("base")}); err != nil {
			t.Fatalf("valid fallback refs unexpected err: %v", err)
		}
	})
}

func TestFeatureSlotReadOnlyBaselineResolution(t *testing.T) {
	t.Run("FeatureSlotAllowsReadOnly", func(t *testing.T) {
		readOnlySlots := []string{
			FeatureSlotReview,
			FeatureSlotSwarmLens,
			FeatureSlotSwarmAnchor,
			FeatureSlotVisualInspect,
			FeatureSlotFlowSelector,
			FeatureSlotHandoff,
			FeatureSlotAdjudicator,
			FeatureSlotReflect,
			FeatureSlotSideSession,
			FeatureSlotAutoTitle,
		}
		for _, slot := range readOnlySlots {
			if !FeatureSlotAllowsReadOnly(slot) {
				t.Fatalf("FeatureSlotAllowsReadOnly(%q) = false, want true", slot)
			}
		}
		nonReadOnlySlots := []string{FeatureSlotChat, FeatureSlotFlowAgent, FeatureSlotArchitect}
		for _, slot := range append(append([]string(nil), nonReadOnlySlots...), "", "unknown_slot") {
			if FeatureSlotAllowsReadOnly(slot) {
				t.Fatalf("FeatureSlotAllowsReadOnly(%q) = true, want false", slot)
			}
		}
		if len(readOnlySlots)+len(nonReadOnlySlots) != len(AllFeatureSlots) {
			t.Fatalf("readOnly (%d) + nonReadOnly (%d) != len(AllFeatureSlots) (%d)", len(readOnlySlots), len(nonReadOnlySlots), len(AllFeatureSlots))
		}
	})

	t.Run("ResolveFeatureSlotBaseline non-swarm slots", func(t *testing.T) {
		if _, ok := ResolveFeatureSlotBaseline(nil, FeatureSlotChat); ok {
			t.Fatal("nil bundle ok = true, want false")
		}
		b := newFeatureBindingTestBundle(t)
		if _, ok := ResolveFeatureSlotBaseline(b, "unknown_slot"); ok {
			t.Fatal("unknown slot ok = true, want false")
		}
		cases := []struct {
			slot     string
			wantRole RoleID
		}{
			{FeatureSlotChat, RoleImplementer},
			{FeatureSlotFlowAgent, RoleImplementer},
			{FeatureSlotArchitect, RoleArchitect},
			{FeatureSlotReview, RoleReviewer},
			{FeatureSlotFlowSelector, RoleReviewer},
			{FeatureSlotHandoff, RoleArchitect},
			{FeatureSlotReflect, RoleReviewer},
			{FeatureSlotSideSession, RoleImplementer},
			{FeatureSlotAutoTitle, RoleFast},
		}
		for _, tc := range cases {
			got, ok := ResolveFeatureSlotBaseline(b, tc.slot)
			if !ok || got != b.Routing.Roles[tc.wantRole] {
				t.Fatalf("ResolveFeatureSlotBaseline(%q) = (%+v, %v), want role %q binding", tc.slot, got, ok, tc.wantRole)
			}
		}
		delete(b.Routing.Roles, RoleReviewer)
		if _, ok := ResolveFeatureSlotBaseline(b, FeatureSlotReview); ok {
			t.Fatal("missing reviewer role ok = true, want false")
		}
	})

	t.Run("ResolveFeatureSlotBaseline swarm_lens preset precedence", func(t *testing.T) {
		b := newFeatureBindingTestBundle(t)
		b.Daemon.Swarm.Presets = nil
		got, ok := ResolveFeatureSlotBaseline(b, FeatureSlotSwarmLens)
		if !ok || got != b.Routing.Roles[RoleFast] {
			t.Fatalf("no-preset swarm_lens = (%+v, %v), want RoleFast binding %+v", got, ok, b.Routing.Roles[RoleFast])
		}

		b.Daemon.Swarm.Presets = map[string]SwarmPresetConfig{
			"explore": {
				Kind:   "explore",
				Lenses: []SwarmMemberTemplate{{ID: "lens-explore", Engine: "eng-alt", Model: "m-cat", Effort: "low", BehaviorProfile: "alt"}},
			},
		}
		wantExplore := RoleBinding{Engine: "eng-alt", Model: "m-cat", DefaultEffort: "low", BehaviorProfile: "alt", Vision: true}
		got, ok = ResolveFeatureSlotBaseline(b, FeatureSlotSwarmLens)
		if !ok || got != wantExplore {
			t.Fatalf("explore-preset swarm_lens = (%+v, %v), want %+v", got, ok, wantExplore)
		}

		b.Daemon.Swarm.Presets["review"] = SwarmPresetConfig{
			Kind:   "review",
			Lenses: []SwarmMemberTemplate{{ID: "lens-review", Role: RoleReviewer}},
		}
		wantReview := RoleBinding{Engine: "eng", Model: "m-rev", DefaultEffort: "high", BehaviorProfile: "ro"}
		got, ok = ResolveFeatureSlotBaseline(b, FeatureSlotSwarmLens)
		if !ok || got != wantReview {
			t.Fatalf("review-preset swarm_lens = (%+v, %v), want %+v", got, ok, wantReview)
		}

		delete(b.Routing.Roles, RoleFast)
		if _, ok := ResolveFeatureSlotBaseline(b, FeatureSlotSwarmLens); !ok {
			t.Fatal("swarm_lens with review preset but no fast role ok = false, want true")
		}
	})

	t.Run("ResolveFeatureBinding read_only profile allowed only on read-only slots", func(t *testing.T) {
		b := newFeatureBindingTestBundle(t)
		readOnlyOverride := FeatureModelOverride{Engine: "eng", Model: "m-impl", BehaviorProfile: "ro"}
		wantEff := RoleBinding{Engine: "eng", Model: "m-impl", DefaultEffort: "medium", BehaviorProfile: "ro"}
		allowed := []struct {
			slot     string
			wantBase RoleBinding
		}{
			{FeatureSlotReview, b.Routing.Roles[RoleReviewer]},
			{FeatureSlotSwarmLens, b.Routing.Roles[RoleFast]},
			{FeatureSlotSwarmAnchor, b.Routing.Roles[RoleArchitect]},
			{FeatureSlotFlowSelector, b.Routing.Roles[RoleReviewer]},
			{FeatureSlotHandoff, b.Routing.Roles[RoleArchitect]},
			{FeatureSlotAdjudicator, b.Routing.Roles[RoleReviewer]},
			{FeatureSlotReflect, b.Routing.Roles[RoleReviewer]},
			{FeatureSlotSideSession, b.Routing.Roles[RoleImplementer]},
			{FeatureSlotAutoTitle, b.Routing.Roles[RoleFast]},
		}
		for _, tc := range allowed {
			settings := DefaultUserSettings()
			settings.FeatureModels[tc.slot] = readOnlyOverride
			eff, base, overridden, stale, ok := ResolveFeatureBinding(b, settings, tc.slot)
			if !ok || !overridden || stale != "" || eff != wantEff || base != tc.wantBase {
				t.Fatalf("slot %s read_only override = (%+v, %+v, %v, %q, %v), want eff=%+v base=%+v", tc.slot, eff, base, overridden, stale, ok, wantEff, tc.wantBase)
			}
		}
		for _, slot := range []string{FeatureSlotChat, FeatureSlotFlowAgent, FeatureSlotArchitect} {
			settings := DefaultUserSettings()
			settings.FeatureModels[slot] = readOnlyOverride
			wantBase, found := ResolveFeatureSlotBaseline(b, slot)
			if !found {
				t.Fatalf("ResolveFeatureSlotBaseline(%q) not found", slot)
			}
			eff, base, overridden, stale, ok := ResolveFeatureBinding(b, settings, slot)
			if !ok || overridden || eff != wantBase || base != wantBase {
				t.Fatalf("slot %s read_only override = (%+v, %+v, %v, %q, %v), want baseline %+v", slot, eff, base, overridden, stale, ok, wantBase)
			}
			if !strings.Contains(stale, "read_only") {
				t.Fatalf("slot %s staleReason = %q, want read_only rejection", slot, stale)
			}
		}
	})
}

func TestEffectiveACPDialectDefaultsAndOverrides(t *testing.T) {
	wantDefault := ACPDialectConfig{
		SystemPromptMetaNamespace: "antigravity",
		AddDirFlag:                "--add-dir",
		HooksRelPath:              ".agents/hooks.json",
		SkillsRelDir:              ".agents/skills",
	}

	t.Run("nil and blank dialect use canonical defaults", func(t *testing.T) {
		if got := (EngineSpec{}).EffectiveACPDialect(); got != wantDefault {
			t.Fatalf("nil dialect = %+v, want %+v", got, wantDefault)
		}
		blank := EngineSpec{ACPDialect: &ACPDialectConfig{SystemPromptMetaNamespace: "   ", AddDirFlag: " ", HooksRelPath: "", SkillsRelDir: "\t"}}
		if got := blank.EffectiveACPDialect(); got != wantDefault {
			t.Fatalf("blank dialect = %+v, want %+v", got, wantDefault)
		}
	})

	t.Run("add_dir_flag none disables the flag", func(t *testing.T) {
		spec := EngineSpec{ACPDialect: &ACPDialectConfig{AddDirFlag: " none "}}
		want := wantDefault
		want.AddDirFlag = ""
		if got := spec.EffectiveACPDialect(); got != want {
			t.Fatalf("add_dir_flag none dialect = %+v, want %+v", got, want)
		}
	})

	t.Run("explicit overrides win and are trimmed", func(t *testing.T) {
		spec := EngineSpec{ACPDialect: &ACPDialectConfig{
			SystemPromptMetaNamespace: " custom-ns ",
			AddDirFlag:                "--context-dir",
			HooksRelPath:              ".hooks/hooks.json",
			SkillsRelDir:              ".custom-skills",
		}}
		want := ACPDialectConfig{
			SystemPromptMetaNamespace: "custom-ns",
			AddDirFlag:                "--context-dir",
			HooksRelPath:              ".hooks/hooks.json",
			SkillsRelDir:              ".custom-skills",
		}
		if got := spec.EffectiveACPDialect(); got != want {
			t.Fatalf("override dialect = %+v, want %+v", got, want)
		}
	})
}

func TestUserSettingsStorageRetentionValidationAndEffectiveTTL(t *testing.T) {
	def := DefaultUserSettings()
	if def.ArchivedSessionRetentionHours != 0 ||
		def.SwarmRetentionHours != 0 ||
		def.SwarmMaxRetainedRuns != 0 ||
		def.BlobGCGraceHours != 0 ||
		def.CheckpointRetentionHours != 0 ||
		def.CacheRetentionHours != 0 {
		t.Fatalf("DefaultUserSettings storage retention = (%d, %d, %d, %d, %d, %d), want all 0",
			def.ArchivedSessionRetentionHours, def.SwarmRetentionHours, def.SwarmMaxRetainedRuns,
			def.BlobGCGraceHours, def.CheckpointRetentionHours, def.CacheRetentionHours)
	}
	if defSwarm := DefaultSwarmConfig(); defSwarm.MaxRetainedRuns != DefaultSwarmMaxRetainedRuns || DefaultSwarmMaxRetainedRuns != 10 {
		t.Fatalf("DefaultSwarmConfig().MaxRetainedRuns = %d (const %d), want 10", defSwarm.MaxRetainedRuns, DefaultSwarmMaxRetainedRuns)
	}
	if MaxUserSwarmMaxRetainedRuns != 500 {
		t.Fatalf("MaxUserSwarmMaxRetainedRuns = %d, want 500", MaxUserSwarmMaxRetainedRuns)
	}

	validators := []struct {
		name string
		fn   func(int) bool
		max  int
	}{
		{"ArchivedSession", IsValidArchivedSessionRetentionHours, MaxUserArchivedSessionRetentionHours},
		{"Swarm", IsValidSwarmRetentionHours, MaxUserSwarmRetentionHours},
		{"SwarmMaxRetainedRuns", IsValidSwarmMaxRetainedRuns, MaxUserSwarmMaxRetainedRuns},
		{"BlobGC", IsValidBlobGCGraceHours, MaxUserBlobGCGraceHours},
		{"Checkpoint", IsValidCheckpointRetentionHours, MaxUserCheckpointRetentionHours},
		{"Cache", IsValidCacheRetentionHours, MaxUserCacheRetentionHours},
	}
	for _, v := range validators {
		if v.fn(-1) || !v.fn(0) || !v.fn(1) || !v.fn(v.max) || v.fn(v.max+1) {
			t.Fatalf("%s validator boundary failed (max=%d)", v.name, v.max)
		}
	}

	// Normalize resets out-of-range fields to 0 while keeping valid values.
	in := DefaultUserSettings()
	in.ArchivedSessionRetentionHours = -5
	in.SwarmRetentionHours = 48
	in.SwarmMaxRetainedRuns = 25
	in.BlobGCGraceHours = MaxUserBlobGCGraceHours + 1
	in.CheckpointRetentionHours = 72
	in.CacheRetentionHours = -1
	norm := NormalizeUserSettings(in)
	if norm.ArchivedSessionRetentionHours != 0 || norm.SwarmRetentionHours != 48 ||
		norm.SwarmMaxRetainedRuns != 25 ||
		norm.BlobGCGraceHours != 0 || norm.CheckpointRetentionHours != 72 || norm.CacheRetentionHours != 0 {
		t.Fatalf("NormalizeUserSettings storage retention = %+v", norm)
	}
	for _, invalidRuns := range []int{-1, MaxUserSwarmMaxRetainedRuns + 1} {
		bad := DefaultUserSettings()
		bad.SwarmMaxRetainedRuns = invalidRuns
		if got := NormalizeUserSettings(bad).SwarmMaxRetainedRuns; got != 0 {
			t.Fatalf("NormalizeUserSettings(SwarmMaxRetainedRuns=%d) = %d, want 0", invalidRuns, got)
		}
	}

	// Effective TTL and retained-run count calculations with config baselines vs explicit overrides.
	swarmCfg := SwarmConfig{RetentionHours: 96, MaxRetainedRuns: 20}
	shipCfg := ShipConfig{CheckpointRetentionDays: 10}
	if DefaultSwarmRetentionHoursFor(SwarmConfig{}) != DefaultSwarmRetentionHours || DefaultSwarmRetentionHoursFor(swarmCfg) != 96 {
		t.Fatalf("DefaultSwarmRetentionHoursFor mismatch")
	}
	if DefaultSwarmMaxRetainedRunsFor(SwarmConfig{}) != DefaultSwarmMaxRetainedRuns || DefaultSwarmMaxRetainedRunsFor(swarmCfg) != 20 {
		t.Fatalf("DefaultSwarmMaxRetainedRunsFor mismatch")
	}
	if DefaultCheckpointRetentionHoursFor(ShipConfig{}) != DefaultCheckpointRetentionHours || DefaultCheckpointRetentionHoursFor(shipCfg) != 240 {
		t.Fatalf("DefaultCheckpointRetentionHoursFor mismatch")
	}

	base := DefaultUserSettings()
	if EffectiveArchivedSessionRetentionSec(base) != 0 ||
		EffectiveSwarmRetentionSec(base, swarmCfg) != 96*3600 ||
		EffectiveSwarmMaxRetainedRuns(base, SwarmConfig{}) != DefaultSwarmMaxRetainedRuns ||
		EffectiveSwarmMaxRetainedRuns(base, swarmCfg) != 20 ||
		EffectiveBlobGCGraceSec(base) != int64(DefaultBlobGCGraceHours)*3600 ||
		EffectiveCheckpointRetentionSec(base, shipCfg) != 240*3600 ||
		EffectiveCacheRetentionSec(base) != int64(DefaultCacheRetentionHours)*3600 {
		t.Fatalf("baseline Effective*Sec / EffectiveSwarmMaxRetainedRuns mismatch")
	}
	ovr := DefaultUserSettings()
	ovr.ArchivedSessionRetentionHours = 720
	ovr.SwarmRetentionHours = 24
	ovr.SwarmMaxRetainedRuns = 25
	ovr.BlobGCGraceHours = 48
	ovr.CheckpointRetentionHours = 36
	ovr.CacheRetentionHours = 12
	if EffectiveArchivedSessionRetentionSec(ovr) != 720*3600 ||
		EffectiveSwarmRetentionSec(ovr, swarmCfg) != 24*3600 ||
		EffectiveSwarmMaxRetainedRuns(ovr, swarmCfg) != 25 ||
		EffectiveBlobGCGraceSec(ovr) != 48*3600 ||
		EffectiveCheckpointRetentionSec(ovr, shipCfg) != 36*3600 ||
		EffectiveCacheRetentionSec(ovr) != 12*3600 {
		t.Fatalf("override Effective*Sec / EffectiveSwarmMaxRetainedRuns mismatch")
	}
}

func TestSwarmMaxRetainedRunsLoadAndValidation(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	runDir := filepath.Join(dir, "run")
	knowDir := filepath.Join(dir, "knowledge")
	baseHeader := fmt.Sprintf("data_dir = %q\nruntime_dir = %q\nknowledge_dir = %q\n", dataDir, runDir, knowDir)

	// Omitted [swarm].max_retained_runs uses DefaultSwarmMaxRetainedRuns (10).
	omittedPath := writeTempFile(t, dir, "omitted.toml", baseHeader)
	cfgOmitted, err := LoadDaemonConfig(omittedPath)
	if err != nil {
		t.Fatalf("LoadDaemonConfig(omitted): %v", err)
	}
	if cfgOmitted.Swarm.MaxRetainedRuns != DefaultSwarmMaxRetainedRuns {
		t.Fatalf("omitted max_retained_runs = %d, want %d", cfgOmitted.Swarm.MaxRetainedRuns, DefaultSwarmMaxRetainedRuns)
	}

	// Explicit valid boundary and mid-range values load and validate cleanly.
	for _, tc := range []struct {
		name string
		val  int
	}{
		{"zero", 0},
		{"one", 1},
		{"mid", 25},
		{"max", MaxUserSwarmMaxRetainedRuns},
	} {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			p := writeTempFile(t, dir, "valid-"+tc.name+".toml", fmt.Sprintf("%s\n[swarm]\nmax_retained_runs = %d\n", baseHeader, tc.val))
			cfg, lerr := LoadDaemonConfig(p)
			if lerr != nil {
				t.Fatalf("LoadDaemonConfig(%d): %v", tc.val, lerr)
			}
			if cfg.Swarm.MaxRetainedRuns != tc.val {
				t.Fatalf("LoadDaemonConfig(%d).Swarm.MaxRetainedRuns = %d, want %d", tc.val, cfg.Swarm.MaxRetainedRuns, tc.val)
			}
			if verr := ValidateDaemonConfig(&cfg); verr != nil {
				t.Fatalf("ValidateDaemonConfig(%d): %v", tc.val, verr)
			}
		})
	}

	// Out-of-range values are rejected by both LoadDaemonConfig and ValidateDaemonConfig.
	for _, tc := range []struct {
		name string
		val  int
	}{
		{"negative", -1},
		{"above_max", MaxUserSwarmMaxRetainedRuns + 1},
	} {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			p := writeTempFile(t, dir, "invalid-"+tc.name+".toml", fmt.Sprintf("%s\n[swarm]\nmax_retained_runs = %d\n", baseHeader, tc.val))
			if _, lerr := LoadDaemonConfig(p); !errors.Is(lerr, ErrInvalidConfig) || !strings.Contains(lerr.Error(), "swarm.max_retained_runs") {
				t.Fatalf("LoadDaemonConfig(%d) err = %v, want ErrInvalidConfig mentioning swarm.max_retained_runs", tc.val, lerr)
			}
			dc, _, _ := minimalValidBundle(t)
			dc.Swarm = DefaultSwarmConfig()
			dc.Swarm.MaxRetainedRuns = tc.val
			if verr := ValidateDaemonConfig(&dc); !errors.Is(verr, ErrInvalidConfig) || !strings.Contains(verr.Error(), "swarm.max_retained_runs") {
				t.Fatalf("ValidateDaemonConfig(%d) err = %v, want ErrInvalidConfig mentioning swarm.max_retained_runs", tc.val, verr)
			}
		})
	}
}

func TestCachePruneDirsLoadPluginMergeAndValidation(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	runDir := filepath.Join(tmp, "run")
	knowDir := filepath.Join(tmp, "knowledge")
	plugDir := filepath.Join(tmp, "plugins", "cache-plug")
	for _, d := range []string{homeDir, cfgDir, dataDir, runDir, knowDir, plugDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)

	writeFile := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	writeFile(filepath.Join(cfgDir, "engines.toml"), "[engines.e1]\ncommand = \"true\"\n")
	writeFile(filepath.Join(cfgDir, "routing.toml"), `
[roles.implementer]
engine = "e1"
model = "m1"
behavior_profile = "p1"
[roles.architect]
engine = "e1"
model = "m1"
behavior_profile = "p1"
[roles.reviewer]
engine = "e1"
model = "m1"
behavior_profile = "p1"
[roles.fast]
engine = "e1"
model = "m1"
behavior_profile = "p1"
`)
	if err := os.MkdirAll(filepath.Join(cfgDir, "models"), 0o700); err != nil {
		t.Fatalf("mkdir models: %v", err)
	}
	writeFile(filepath.Join(cfgDir, "models", "p1.toml"), `
profile_id = "p1"
match_patterns = ["m1"]
[edit_strategy]
mode = "fuzzy_4stage"
max_single_edit_lines = 200
[tool_preset]
preset = "standard"
tool_output_max_lines = 200
[context_policy]
prune_after_turns = 8
handoff_threshold_pct = 75
max_active_skills = 3
[engine_passthrough]
reasoning_trace_mode = "preserve_all"
cache_hint_mode = "implicit_prefix"
[workflow_policy]
require_plan_above_files = 3
max_same_error_before_replan = 3
review_strictness = "standard"
`)
	writeFile(filepath.Join(plugDir, "plugin.toml"), `
id = "cache-plug"
version = "1.0.0"
description = "Cache Plug"
cache_prune_dirs = ["~/.cache", "${PLUGIN_DIR}/tmp-cache"]
`)
	writeFile(filepath.Join(cfgDir, "config.toml"), fmt.Sprintf(`
data_dir = %q
runtime_dir = %q
knowledge_dir = %q
plugins_dirs = [%q]
cache_prune_dirs = ["~/.cache", %q]
`, dataDir, runDir, knowDir, filepath.Dir(plugDir), filepath.Join(tmp, "extra-cache")))

	bundle, err := LoadConfigBundle(cfgDir)
	if err != nil {
		t.Fatalf("LoadConfigBundle valid cache_prune_dirs: %v", err)
	}
	wantDirs := []string{
		"~/.cache",
		filepath.Join(tmp, "extra-cache"),
		filepath.Join(plugDir, "tmp-cache"),
	}
	if !slices.Equal(bundle.Daemon.CachePruneDirs, wantDirs) {
		t.Fatalf("CachePruneDirs = %v, want %v", bundle.Daemon.CachePruneDirs, wantDirs)
	}

	// Reject relative, unsafe, and daemon-protected cache_prune_dirs.
	badCases := []string{
		"relative/cache",
		"/",
		"/etc",
		homeDir,
		dataDir,
		filepath.Join(dataDir, "blobs"),
		filepath.Join(dataDir, "db"),
		knowDir,
	}
	for _, bad := range badCases {
		dcfg := bundle.Daemon
		dcfg.CachePruneDirs = []string{bad}
		if verr := validateCachePruneDirs(&dcfg); verr == nil {
			t.Fatalf("validateCachePruneDirs(%q) = nil, want error", bad)
		}
	}
}

func TestResolveFeatureSlotFallbacksAndAll13Slots(t *testing.T) {
	visionTrue := true
	visionFalse := false
	bundle := &Bundle{
		Daemon: DaemonConfig{
			Learning: LearningConfig{
				AdjudicatorEngine: "eng-b",
				AdjudicatorModel:  "m-adj",
			},
			Swarm: SwarmConfig{
				Presets: map[string]SwarmPresetConfig{
					"explore": {
						Anchor: &SwarmMemberTemplate{Engine: "eng-b", Model: "m-adj", Effort: "medium", BehaviorProfile: "ro"},
					},
				},
			},
		},
		Engines: EnginesConfig{Engines: map[string]EngineSpec{
			"eng-a": {Kind: "acp_stdio", Command: "acp-a", QuotaBucket: "b-a"},
			"eng-b": {Kind: "acp_stdio", Command: "acp-b", QuotaBucket: "b-b"},
			"eng-c": {Kind: "openai_http", Endpoint: "http://127.0.0.1:18080/v1", QuotaBucket: "b-c"},
		}},
		Routing: RoutingConfig{
			Roles: map[RoleID]RoleBinding{
				RoleImplementer: {Engine: "eng-a", Model: "m-impl", BehaviorProfile: "rw", DefaultEffort: "medium"},
				RoleArchitect:   {Engine: "eng-a", Model: "m-arch", BehaviorProfile: "rw", DefaultEffort: "high"},
				RoleReviewer:    {Engine: "eng-a", Model: "m-rev", BehaviorProfile: "ro", DefaultEffort: "high"},
				RoleFast:        {Engine: "eng-b", Model: "m-fast", BehaviorProfile: "ro", DefaultEffort: "low"},
			},
			Models: []ModelCatalogEntry{
				{Engine: "eng-a", Model: "m-impl", BehaviorProfile: "rw", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
				{Engine: "eng-a", Model: "m-arch", BehaviorProfile: "rw", Efforts: []string{"medium", "high"}, DefaultEffort: "high"},
				{Engine: "eng-a", Model: "m-rev", BehaviorProfile: "ro", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "high", Vision: &visionFalse},
				{Engine: "eng-b", Model: "m-fast", BehaviorProfile: "ro", Efforts: []string{"low", "medium"}, DefaultEffort: "low"},
				{Engine: "eng-b", Model: "m-adj", BehaviorProfile: "ro", Efforts: []string{"medium", "high"}, DefaultEffort: "high"},
				{Engine: "eng-b", Model: "m-vision-1", BehaviorProfile: "ro", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium", Vision: &visionTrue},
				{Engine: "eng-c", Model: "m-vision-2", BehaviorProfile: "rw", Efforts: []string{"low", "high"}, DefaultEffort: "low", Vision: &visionTrue},
				{Engine: "eng-c", Model: "m-backup", BehaviorProfile: "rw", Efforts: []string{"low", "high"}, DefaultEffort: "high"},
			},
		},
		Profiles: map[string]ModelBehaviorProfile{
			"rw": {ProfileID: "rw", EditStrategy: EditStrategyConfig{Mode: "fuzzy_4stage"}},
			"ro": {ProfileID: "ro", EditStrategy: EditStrategyConfig{Mode: "read_only"}},
		},
	}

	// Verify all 13 feature slots resolve cleanly and check specialized baselines.
	if len(AllFeatureSlots) != 13 {
		t.Fatalf("len(AllFeatureSlots) = %d, want 13", len(AllFeatureSlots))
	}
	for _, slot := range AllFeatureSlots {
		r, ok := ResolveFeatureSlot(bundle, DefaultUserSettings(), slot)
		if !ok {
			t.Fatalf("ResolveFeatureSlot(%q) = false, want true", slot)
		}
		wantVision := slot == FeatureSlotVisualInspect
		if FeatureSlotRequiresVision(slot) != wantVision {
			t.Fatalf("FeatureSlotRequiresVision(%q) = %v, want %v", slot, FeatureSlotRequiresVision(slot), wantVision)
		}
		if r.Effective != r.Baseline || r.Overridden || r.PrimaryOverridden || r.StaleReason != "" {
			t.Fatalf("default ResolveFeatureSlot(%q) = %+v, want un-overridden baseline", slot, r)
		}
	}
	if r, ok := ResolveFeatureSlot(bundle, DefaultUserSettings(), FeatureSlotSwarmAnchor); !ok || r.Baseline.Engine != "eng-b" || r.Baseline.Model != "m-adj" || r.Baseline.DefaultEffort != "medium" {
		t.Fatalf("swarm_anchor baseline = (ok=%v, %+v), want explore preset anchor eng-b/m-adj@medium", ok, r.Baseline)
	}
	if r, ok := ResolveFeatureSlot(bundle, DefaultUserSettings(), FeatureSlotAdjudicator); !ok || r.Baseline.Engine != "eng-b" || r.Baseline.Model != "m-adj" {
		t.Fatalf("adjudicator baseline = (ok=%v, %+v), want learning adjudicator eng-b/m-adj", ok, r.Baseline)
	}
	if r, ok := ResolveFeatureSlot(bundle, DefaultUserSettings(), FeatureSlotVisualInspect); !ok || r.Baseline.Model != "m-vision-1" {
		t.Fatalf("visual_inspect baseline = (ok=%v, %+v), want first vision catalog model m-vision-1 when reviewer lacks vision", ok, r.Baseline)
	}
	if r, ok := ResolveFeatureSlot(bundle, DefaultUserSettings(), FeatureSlotSideSession); !ok || r.BaselineRole != RoleImplementer || r.Baseline != bundle.Routing.Roles[RoleImplementer] {
		t.Fatalf("side_session baseline = (ok=%v, %+v), want RoleImplementer %+v", ok, r, bundle.Routing.Roles[RoleImplementer])
	}
	if r, ok := ResolveFeatureSlot(bundle, DefaultUserSettings(), FeatureSlotAutoTitle); !ok || r.BaselineRole != RoleFast || r.Baseline != bundle.Routing.Roles[RoleFast] {
		t.Fatalf("auto_title baseline = (ok=%v, %+v), want RoleFast %+v", ok, r, bundle.Routing.Roles[RoleFast])
	}

	// Side session and auto_title both permit read_only primary and fallback bindings.
	roSlotSettings := DefaultUserSettings()
	roSlotSettings.FeatureModels[FeatureSlotSideSession] = FeatureModelOverride{
		Engine: "eng-a", Model: "m-rev", Effort: "low",
		Fallbacks: []FallbackTarget{{Engine: "eng-b", Model: "m-fast", Effort: "low"}},
	}
	roSlotSettings.FeatureModels[FeatureSlotAutoTitle] = FeatureModelOverride{
		Engine: "eng-b", Model: "m-adj", Effort: "medium",
		Fallbacks: []FallbackTarget{{Engine: "eng-a", Model: "m-rev", Effort: "low"}},
	}
	if sr, ok := ResolveFeatureSlot(bundle, roSlotSettings, FeatureSlotSideSession); !ok || !sr.PrimaryOverridden || sr.StaleReason != "" ||
		sr.Effective.Model != "m-rev" || sr.Effective.BehaviorProfile != "ro" || sr.Effective.DefaultEffort != "low" ||
		len(sr.ValidFallbacks()) != 1 || sr.ValidFallbacks()[0].Model != "m-fast" {
		t.Fatalf("side_session read_only override = (ok=%v, %+v), want m-rev@low + fallback m-fast", ok, sr)
	}
	if tr, ok := ResolveFeatureSlot(bundle, roSlotSettings, FeatureSlotAutoTitle); !ok || !tr.PrimaryOverridden || tr.StaleReason != "" ||
		tr.Effective.Model != "m-adj" || tr.Effective.BehaviorProfile != "ro" || tr.Effective.DefaultEffort != "medium" ||
		len(tr.ValidFallbacks()) != 1 || tr.ValidFallbacks()[0].Model != "m-rev" {
		t.Fatalf("auto_title read_only override = (ok=%v, %+v), want m-adj@medium + fallback m-rev", ok, tr)
	}

	// Primary untouched + 2 valid fallbacks + custom efforts must preserve baseline primary while resolving fallbacks.
	s := DefaultUserSettings()
	s.FeatureModels[FeatureSlotChat] = FeatureModelOverride{
		Fallbacks: []FallbackTarget{
			{Engine: "eng-a", Model: "m-arch", Effort: "medium"},
			{Engine: "eng-c", Model: "m-backup", Effort: "low"},
		},
	}
	resolved, ok := ResolveFeatureSlot(bundle, s, FeatureSlotChat)
	if !ok || !resolved.Overridden || resolved.PrimaryOverridden || resolved.NoFallback {
		t.Fatalf("fallback-only slot = (ok=%v, %+v), want ok=true Overridden=true PrimaryOverridden=false NoFallback=false", ok, resolved)
	}
	if resolved.Effective.Model != "m-impl" || resolved.Effective.DefaultEffort != "medium" {
		t.Fatalf("fallback-only effective = %+v, want baseline m-impl@medium", resolved.Effective)
	}
	validFB := resolved.ValidFallbacks()
	if len(validFB) != 2 || validFB[0].Model != "m-arch" || validFB[0].DefaultEffort != "medium" ||
		validFB[1].Model != "m-backup" || validFB[1].DefaultEffort != "low" {
		t.Fatalf("valid fallbacks = %+v, want [m-arch@medium, m-backup@low]", validFB)
	}

	// NoFallback with no primary override must be preserved by NormalizeUserSettings and suppress fallbacks.
	raw := DefaultUserSettings()
	raw.FeatureModels[FeatureSlotFlowAgent] = FeatureModelOverride{
		NoFallback: true,
		Fallbacks: []FallbackTarget{
			{Engine: "eng-a", Model: "m-arch"},
		},
	}
	raw.FeatureModels[FeatureSlotReview] = FeatureModelOverride{
		Fallbacks: []FallbackTarget{
			{Engine: "eng-b", Model: "m-fast", Effort: "low"},
			{Engine: "eng-c", Model: "m-backup", Effort: "high"},
			{Engine: "eng-a", Model: "m-arch", Effort: "high"}, // 3rd must be capped
		},
	}
	norm := NormalizeUserSettings(raw)
	faOv, hasFA := norm.FeatureModels[FeatureSlotFlowAgent]
	if !hasFA || !faOv.NoFallback || len(faOv.Fallbacks) != 0 {
		t.Fatalf("normalized flow_agent = (present=%v, %+v), want NoFallback=true with cleared fallbacks", hasFA, faOv)
	}
	revOv := norm.FeatureModels[FeatureSlotReview]
	if len(revOv.Fallbacks) != MaxFeatureModelFallbacks || revOv.Fallbacks[0].Model != "m-fast" || revOv.Fallbacks[1].Model != "m-backup" {
		t.Fatalf("normalized review fallbacks = %+v, want capped at 2", revOv.Fallbacks)
	}
	cloned := CloneUserSettings(norm)
	cloned.FeatureModels[FeatureSlotReview].Fallbacks[0].Model = "mutated"
	if norm.FeatureModels[FeatureSlotReview].Fallbacks[0].Model != "m-fast" {
		t.Fatalf("CloneUserSettings did not deep-copy Fallbacks slice")
	}

	// Visual inspect rejects non-vision primary and non-vision/duplicate fallbacks.
	vs := DefaultUserSettings()
	vs.FeatureModels[FeatureSlotVisualInspect] = FeatureModelOverride{
		Engine: "eng-a", Model: "m-rev", // Vision=false -> stale primary
		Fallbacks: []FallbackTarget{
			{Engine: "eng-c", Model: "m-vision-2", Effort: "high"},
			{Engine: "eng-b", Model: "m-fast", Effort: "low"}, // Vision=false -> stale fallback
		},
	}
	vres, vok := ResolveFeatureSlot(bundle, vs, FeatureSlotVisualInspect)
	if !vok || vres.PrimaryOverridden || !vres.Overridden || !strings.Contains(vres.StaleReason, "vision") {
		t.Fatalf("visual_inspect non-vision primary = (ok=%v, %+v), want PrimaryOverridden=false Overridden=true stale vision reason", vok, vres)
	}
	if len(vres.Fallbacks) != 2 || !vres.Fallbacks[0].Valid || vres.Fallbacks[1].Valid || !strings.Contains(vres.Fallbacks[1].StaleReason, "vision") {
		t.Fatalf("visual_inspect fallbacks = %+v, want [valid m-vision-2, invalid m-fast vision]", vres.Fallbacks)
	}
}

// newCachePruneRegressionFixture builds an isolated daemon layout (data_dir, runtime_dir,
// knowledge_dir, HOME) whose protected state subtrees exist on disk so that symlink
// resolution tests exercise real filesystem state.
func newCachePruneRegressionFixture(t *testing.T) (*DaemonConfig, string, string, string, string) {
	t.Helper()
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	dataDir := filepath.Join(tmp, "data")
	runtimeDir := filepath.Join(tmp, "run")
	knowledgeDir := filepath.Join(tmp, "knowledge")
	for _, d := range []string{
		homeDir,
		dataDir,
		runtimeDir,
		knowledgeDir,
		filepath.Join(dataDir, ".cache"),
		filepath.Join(dataDir, "db"),
		filepath.Join(dataDir, "blobs", "sha256"),
		filepath.Join(dataDir, "credentials", "sub"),
		filepath.Join(dataDir, "scratch", "s1"),
		filepath.Join(dataDir, "knowledge", "skills"),
		filepath.Join(runtimeDir, "sub"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	cfg := &DaemonConfig{DataDir: dataDir, RuntimeDir: runtimeDir, KnowledgeDir: knowledgeDir}
	return cfg, homeDir, dataDir, runtimeDir, knowledgeDir
}

// assertCachePrunePathBlocked checks both the pure predicate and the config validator.
func assertCachePrunePathBlocked(t *testing.T, cfg *DaemonConfig, path string) {
	t.Helper()
	blocked, reason := IsProtectedCachePrunePath(cfg, path)
	if !blocked {
		t.Errorf("IsProtectedCachePrunePath(%q) = allowed, want blocked", path)
	} else if reason == "" {
		t.Errorf("IsProtectedCachePrunePath(%q) = blocked with empty reason", path)
	}
	dcfg := *cfg
	dcfg.CachePruneDirs = []string{path}
	err := validateCachePruneDirs(&dcfg)
	if err == nil {
		t.Errorf("validateCachePruneDirs([%q]) = nil, want error", path)
		return
	}
	if !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("validateCachePruneDirs([%q]) error = %v, want ErrInvalidConfig", path, err)
	}
}

func assertCachePrunePathAllowed(t *testing.T, cfg *DaemonConfig, path string) {
	t.Helper()
	if blocked, reason := IsProtectedCachePrunePath(cfg, path); blocked {
		t.Errorf("IsProtectedCachePrunePath(%q) = blocked (%s), want allowed", path, reason)
	}
}

// S1-S9 regression: descendants of protected state subtrees must never be prunable.
func TestIsProtectedCachePrunePathRejectsProtectedStateDescendants(t *testing.T) {
	cfg, _, dataDir, runtimeDir, _ := newCachePruneRegressionFixture(t)
	for _, path := range []string{
		filepath.Join(dataDir, "blobs", "sha256"),
		filepath.Join(dataDir, "credentials", "sub"),
		filepath.Join(dataDir, "scratch", "s1"),
		filepath.Join(dataDir, "knowledge", "skills"),
		filepath.Join(runtimeDir, "sub"),
		filepath.Join(cfg.KnowledgeDir, "skills", "deeper"),
		"/etc/ace-lab",
		"/etc/ace-lab/cache",
		"/etc",
	} {
		assertCachePrunePathBlocked(t, cfg, path)
	}
}

// S1-S9 regression: ancestors of data_dir / knowledge_dir / runtime_dir / HOME are rejected,
// so cache GC can never widen its scope to the container itself.
func TestIsProtectedCachePrunePathRejectsContainerAncestors(t *testing.T) {
	cfg, homeDir, dataDir, runtimeDir, knowledgeDir := newCachePruneRegressionFixture(t)
	for _, path := range []string{
		filepath.Dir(dataDir),
		filepath.Dir(knowledgeDir),
		filepath.Dir(runtimeDir),
		filepath.Dir(homeDir),
		dataDir,
		knowledgeDir,
		runtimeDir,
		homeDir,
		"/etc",
		"/run",
		"/var/lib",
		"/nix",
		"/home",
		"/tmp",
	} {
		assertCachePrunePathBlocked(t, cfg, path)
	}
}

// S1-S9 regression: symlinks pointing into a protected subtree (or at data_dir itself)
// are rejected even though the lexical link path looks harmless.
func TestIsProtectedCachePrunePathRejectsSymlinksIntoProtectedSubtrees(t *testing.T) {
	cfg, _, dataDir, _, _ := newCachePruneRegressionFixture(t)
	tmp := filepath.Dir(dataDir)
	link := func(name, target string) string {
		t.Helper()
		p := filepath.Join(tmp, name)
		if err := os.Symlink(target, p); err != nil {
			t.Fatalf("symlink %s -> %s: %v", p, target, err)
		}
		return p
	}
	blobsLink := link("sym-blobs", filepath.Join(dataDir, "blobs", "sha256"))
	credLink := link("sym-creds", filepath.Join(dataDir, "credentials", "sub"))
	dataLink := link("sym-datadir", dataDir)
	cacheLink := link("sym-cache", filepath.Join(dataDir, ".cache"))

	for _, path := range []string{
		blobsLink,
		credLink,
		dataLink,
		filepath.Join(blobsLink, "nested"),
		filepath.Join(dataLink, "blobs", "sha256"),
		filepath.Join(dataLink, "db"),
		filepath.Join(dataLink, "knowledge", "skills"),
	} {
		assertCachePrunePathBlocked(t, cfg, path)
	}
	// A symlink to the allowed <data_dir>/.cache stays allowed.
	assertCachePrunePathAllowed(t, cfg, cacheLink)
}

// S1-S9 regression: the reference profile layout has data_dir == HOME, and ~/.cache
// (== <data_dir>/.cache) must stay prunable while the container itself stays protected.
func TestIsProtectedCachePrunePathAllowsCacheUnderDataDirAndHome(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	runDir := filepath.Join(tmp, "run")
	for _, d := range []string{dataDir, filepath.Join(dataDir, ".cache"), filepath.Join(dataDir, "db"), runDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	// Reference profile layout: data_dir is also HOME.
	t.Setenv("HOME", dataDir)
	cfg := &DaemonConfig{
		DataDir:      dataDir,
		RuntimeDir:   runDir,
		KnowledgeDir: filepath.Join(dataDir, "knowledge"),
	}

	allowed := []string{
		"~/.cache",
		filepath.Join(dataDir, ".cache"),
		filepath.Join(dataDir, ".cache", "go-build"),
	}
	for _, path := range allowed {
		assertCachePrunePathAllowed(t, cfg, path)
	}
	dcfg := *cfg
	dcfg.CachePruneDirs = allowed
	if err := validateCachePruneDirs(&dcfg); err != nil {
		t.Errorf("validateCachePruneDirs(%v) = %v, want nil", allowed, err)
	}

	// The container itself and its protected subtrees remain blocked under HOME == data_dir.
	for _, path := range []string{
		"~",
		"~/",
		"~/.ssh",
		dataDir,
		filepath.Join(dataDir, "db"),
		filepath.Join(dataDir, "knowledge"),
		filepath.Join(dataDir, "knowledge", "skills"),
		filepath.Join(dataDir, "blobs", "sha256"),
	} {
		assertCachePrunePathBlocked(t, cfg, path)
	}
}

func TestUserSettingsAutoTitleIntervalAndTriggerSchedule(t *testing.T) {
	t.Run("defaults and constants", func(t *testing.T) {
		if DefaultAutoTitleInterval != 2 {
			t.Fatalf("DefaultAutoTitleInterval = %d, want 2", DefaultAutoTitleInterval)
		}
		if MaxUserAutoTitleInterval != 50 {
			t.Fatalf("MaxUserAutoTitleInterval = %d, want 50", MaxUserAutoTitleInterval)
		}
		def := DefaultUserSettings()
		if def.AutoTitleInterval != 2 {
			t.Fatalf("DefaultUserSettings().AutoTitleInterval = %d, want 2", def.AutoTitleInterval)
		}
	})

	t.Run("IsValidAutoTitleInterval bounds", func(t *testing.T) {
		cases := []struct {
			in   int
			want bool
		}{
			{-100, false},
			{-1, false},
			{0, true},
			{1, true},
			{2, true},
			{25, true},
			{50, true},
			{51, false},
			{100, false},
		}
		for _, tc := range cases {
			if got := IsValidAutoTitleInterval(tc.in); got != tc.want {
				t.Fatalf("IsValidAutoTitleInterval(%d) = %v, want %v", tc.in, got, tc.want)
			}
		}
	})

	t.Run("legacy partial JSON preserves default and explicit values round-trip", func(t *testing.T) {
		emptyTarget := DefaultUserSettings()
		if err := json.Unmarshal([]byte(`{}`), &emptyTarget); err != nil {
			t.Fatalf("json.Unmarshal empty: %v", err)
		}
		if emptyTarget.AutoTitleInterval != 2 {
			t.Fatalf("empty JSON AutoTitleInterval = %d, want 2", emptyTarget.AutoTitleInterval)
		}

		partialTarget := DefaultUserSettings()
		if err := json.Unmarshal([]byte(`{"theme":"tokyo-night","send_key":"ctrl_enter"}`), &partialTarget); err != nil {
			t.Fatalf("json.Unmarshal partial: %v", err)
		}
		if partialTarget.AutoTitleInterval != 2 {
			t.Fatalf("partial JSON without auto_title_interval = %d, want 2", partialTarget.AutoTitleInterval)
		}
		if norm := NormalizeUserSettings(partialTarget); norm.AutoTitleInterval != 2 {
			t.Fatalf("NormalizeUserSettings(partial).AutoTitleInterval = %d, want 2", norm.AutoTitleInterval)
		}

		disabledTarget := DefaultUserSettings()
		if err := json.Unmarshal([]byte(`{"auto_title_interval":0}`), &disabledTarget); err != nil {
			t.Fatalf("json.Unmarshal zero: %v", err)
		}
		if disabledTarget.AutoTitleInterval != 0 {
			t.Fatalf("explicit 0 AutoTitleInterval = %d, want 0", disabledTarget.AutoTitleInterval)
		}
		if norm := NormalizeUserSettings(disabledTarget); norm.AutoTitleInterval != 0 {
			t.Fatalf("NormalizeUserSettings(0).AutoTitleInterval = %d, want 0", norm.AutoTitleInterval)
		}

		orig := DefaultUserSettings()
		orig.AutoTitleInterval = 7
		raw, err := json.Marshal(orig)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		roundTrip := DefaultUserSettings()
		if err := json.Unmarshal(raw, &roundTrip); err != nil {
			t.Fatalf("json.Unmarshal round-trip: %v", err)
		}
		assertUserSettingsEqual(t, roundTrip, orig)
	})

	t.Run("NormalizeUserSettings and CloneUserSettings bounds", func(t *testing.T) {
		cases := []struct {
			in   int
			want int
		}{
			{-100, DefaultAutoTitleInterval},
			{-1, DefaultAutoTitleInterval},
			{0, 0},
			{1, 1},
			{2, 2},
			{15, 15},
			{50, 50},
			{51, DefaultAutoTitleInterval},
			{1000, DefaultAutoTitleInterval},
		}
		for _, tc := range cases {
			in := DefaultUserSettings()
			in.AutoTitleInterval = tc.in
			got := NormalizeUserSettings(in)
			if got.AutoTitleInterval != tc.want {
				t.Fatalf("NormalizeUserSettings(AutoTitleInterval=%d) = %d, want %d", tc.in, got.AutoTitleInterval, tc.want)
			}
			want := DefaultUserSettings()
			want.AutoTitleInterval = tc.want
			assertUserSettingsEqual(t, got, want)
		}

		orig := DefaultUserSettings()
		orig.AutoTitleInterval = 12
		cloned := CloneUserSettings(orig)
		assertUserSettingsEqual(t, cloned, orig)
		cloned.AutoTitleInterval = 0
		if orig.AutoTitleInterval != 12 {
			t.Fatalf("mutating clone changed orig.AutoTitleInterval to %d, want 12", orig.AutoTitleInterval)
		}
	})

	t.Run("ShouldAutoTitleOnSendCount exact truth table", func(t *testing.T) {
		cases := []struct {
			interval  int
			sendCount int
			want      bool
		}{
			// Disabled (interval <= 0) never triggers.
			{0, -1, false},
			{0, 0, false},
			{0, 1, false},
			{0, 2, false},
			{0, 3, false},
			{-1, 1, false},
			{-2, 3, false},
			// Non-positive send counts never trigger.
			{1, -1, false},
			{1, 0, false},
			{2, -1, false},
			{2, 0, false},
			// interval=1 triggers on every send >= 1.
			{1, 1, true},
			{1, 2, true},
			{1, 3, true},
			{1, 4, true},
			// interval=2 triggers on 1, 3, 5, 7...
			{2, 1, true},
			{2, 2, false},
			{2, 3, true},
			{2, 4, false},
			{2, 5, true},
			{2, 6, false},
			{2, 7, true},
			// interval=3 triggers on 1, 4, 7, 10...
			{3, 1, true},
			{3, 2, false},
			{3, 3, false},
			{3, 4, true},
			{3, 5, false},
			{3, 6, false},
			{3, 7, true},
			{3, 10, true},
			// interval=50 triggers on 1, 51, 101...
			{50, 1, true},
			{50, 2, false},
			{50, 50, false},
			{50, 51, true},
			{50, 52, false},
			{50, 101, true},
		}
		for _, tc := range cases {
			if got := ShouldAutoTitleOnSendCount(tc.interval, tc.sendCount); got != tc.want {
				t.Fatalf("ShouldAutoTitleOnSendCount(%d, %d) = %v, want %v", tc.interval, tc.sendCount, got, tc.want)
			}
		}
	})
}

// writeQuarantineCoreBundle writes a self-contained core config dir whose four routing roles resolve
// against the core "core-acp" engine, plus optional slots that reference a plugin-provided engine.
func writeQuarantineCoreBundle(t *testing.T, dir string, withPluginRefs bool) {
	t.Helper()
	extraDaemon := ""
	optProfile := ""
	modelEntry := ""
	if withPluginRefs {
		extraDaemon = `[learning]
adjudicator_engine = "opt-acp"
adjudicator_model = "opt-model"

[quota.buckets.opt-bucket]
monthly_token_limit = 1000
fallback_engine = "opt-acp"
`
		optProfile = `
[optional_profiles.opt_peer]
engine = "opt-acp"
model = "opt-model"
behavior_profile = "base-prof"
`
		modelEntry = `
[[models]]
engine = "opt-acp"
model = "opt-model"
behavior_profile = "base-prof"
`
	}
	writeMinimalCoreConfig(t, dir, extraDaemon)
	// Append plugin-referencing routing sections after the minimal core routing.toml.
	if withPluginRefs {
		base, err := os.ReadFile(filepath.Join(dir, "routing.toml"))
		if err != nil {
			t.Fatalf("read routing.toml: %v", err)
		}
		writeFileStrict(t, filepath.Join(dir, "routing.toml"), string(base)+optProfile+modelEntry)
	}
}

func writeQuarantineOptPlugin(t *testing.T, cfgDir string) {
	t.Helper()
	writeFileStrict(t, filepath.Join(cfgDir, "plugins", "opt-plugin", "plugin.toml"), `id = "opt-plugin"
version = "1.0.0"
description = "Provides the opt-acp engine referenced by optional core slots"

[engines.opt-acp]
command = "${PLUGIN_DIR}/bin/opt-acp"
args = ["acp"]
unlimited_quota = true
`)
}

func TestLoadConfigBundleWithPluginQuarantineKeepsDisabledPluginOff(t *testing.T) {
	isolateXDGEnv(t)
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	writeQuarantineCoreBundle(t, cfgDir, true)
	writeQuarantineOptPlugin(t, cfgDir)

	overrides := map[string]bool{"opt-plugin": false}

	// The strict loader must reject the bundle: routing still references the disabled plugin's engine.
	if _, err := LoadConfigBundleWithPluginOverrides(cfgDir, nil, nil, overrides); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("strict load with opt-plugin disabled = %v, want ErrInvalidConfig", err)
	}

	bundle, diag, err := LoadConfigBundleWithPluginQuarantine(cfgDir, nil, nil, overrides)
	if err != nil {
		t.Fatalf("LoadConfigBundleWithPluginQuarantine = %v, want nil", err)
	}
	if diag == "" {
		t.Fatalf("quarantine diagnostic = empty, want the strict failure plus quarantined slots")
	}
	if !strings.Contains(diag, "opt-acp") {
		t.Fatalf("quarantine diagnostic = %q, want it to mention opt-acp", diag)
	}

	// The operator-disabled plugin stays off and contributes no engine.
	if _, present := bundle.Engines.Engines["opt-acp"]; present {
		t.Fatalf("quarantine bundle registered opt-acp from a disabled plugin")
	}
	var optState *LoadedPlugin
	for i := range bundle.Plugins {
		if bundle.Plugins[i].ID == "opt-plugin" {
			optState = &bundle.Plugins[i]
		}
	}
	if optState == nil {
		t.Fatalf("quarantine bundle dropped opt-plugin metadata: %+v", bundle.Plugins)
	}
	if optState.Enabled {
		t.Fatalf("quarantine bundle re-enabled opt-plugin (Enabled=true, want false)")
	}
	if optState.ProvidedEngines != nil && !slices.Contains(optState.ProvidedEngines, "opt-acp") {
		t.Fatalf("opt-plugin ProvidedEngines = %v, want it to still advertise opt-acp", optState.ProvidedEngines)
	}

	// Only the slots that reference the disabled engine are isolated; every other slot keeps working.
	wantSlots := []string{
		"learning.adjudicator_engine",
		"models.opt-acp/opt-model",
		"optional_profiles.opt_peer",
		"quota.buckets.opt-bucket.fallback_engine",
	}
	gotSlots := bundle.QuarantinedSlotNames()
	if !slices.Equal(gotSlots, wantSlots) {
		t.Fatalf("QuarantinedSlotNames() = %v, want %v", gotSlots, wantSlots)
	}
	for _, slot := range wantSlots {
		if !strings.Contains(diag, slot) {
			t.Fatalf("quarantine diagnostic = %q, want it to list quarantined slot %q", diag, slot)
		}
		if strings.TrimSpace(bundle.QuarantinedSlots[slot]) == "" {
			t.Fatalf("QuarantinedSlots[%q] = empty, want a diagnostic reason", slot)
		}
	}
	if _, ok := bundle.Engines.Engines["core-acp"]; !ok {
		t.Fatalf("quarantine bundle lost the core-acp engine")
	}
	if len(bundle.Routing.Roles) != len(AllRequiredRoles) {
		t.Fatalf("quarantine bundle role count = %d, want %d (roles resolve to core-acp and must stay intact)", len(bundle.Routing.Roles), len(AllRequiredRoles))
	}
	if _, ok := bundle.Routing.OptionalProfiles["opt_peer"]; ok {
		t.Fatalf("quarantine bundle kept optional_profiles.opt_peer bound to a disabled plugin engine")
	}
	if len(bundle.Routing.Models) != 0 {
		t.Fatalf("quarantine bundle kept %d model catalog entries bound to a disabled plugin engine", len(bundle.Routing.Models))
	}
	if bundle.Daemon.Learning.AdjudicatorEngine != "" {
		t.Fatalf("quarantine bundle kept learning.adjudicator_engine = %q, want cleared", bundle.Daemon.Learning.AdjudicatorEngine)
	}
	if got := bundle.Daemon.Quota.Buckets["opt-bucket"].FallbackEngine; got != "" {
		t.Fatalf("quarantine bundle kept quota.buckets.opt-bucket.fallback_engine = %q, want cleared", got)
	}
	if got := bundle.Daemon.Quota.Buckets["opt-bucket"].MonthlyTokenLimit; got != 1000 {
		t.Fatalf("quarantine bundle dropped the quota bucket itself (monthly_token_limit = %d, want 1000)", got)
	}
}

func TestLoadConfigBundleWithPluginQuarantineIsolatesEveryAffectedRole(t *testing.T) {
	isolateXDGEnv(t)
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	writeQuarantineCoreBundle(t, cfgDir, false)
	// req-plugin provides the engine every core routing role binds to.
	writeFileStrict(t, filepath.Join(cfgDir, "plugins", "req-plugin", "plugin.toml"), `id = "req-plugin"
version = "1.0.0"
description = "Provides the engine every core routing role binds to"

[engines.req-acp]
command = "true"
args = ["acp"]
unlimited_quota = true
`)
	writeQuarantineOptPlugin(t, cfgDir)
	base, err := os.ReadFile(filepath.Join(cfgDir, "routing.toml"))
	if err != nil {
		t.Fatalf("read routing.toml: %v", err)
	}
	writeFileStrict(t, filepath.Join(cfgDir, "routing.toml"), strings.ReplaceAll(string(base), `engine = "core-acp"`, `engine = "req-acp"`))

	bundle, diag, err := LoadConfigBundleWithPluginQuarantine(cfgDir, nil, nil, map[string]bool{"req-plugin": false})
	if err != nil {
		t.Fatalf("LoadConfigBundleWithPluginQuarantine = %v, want nil", err)
	}
	if diag == "" {
		t.Fatalf("quarantine diagnostic = empty, want the strict failure plus quarantined roles")
	}
	wantSlots := []string{"roles.architect", "roles.fast", "roles.implementer", "roles.reviewer"}
	if got := bundle.QuarantinedSlotNames(); !slices.Equal(got, wantSlots) {
		t.Fatalf("QuarantinedSlotNames() = %v, want %v", got, wantSlots)
	}
	if len(bundle.Routing.Roles) != 0 {
		t.Fatalf("quarantine bundle kept %d roles bound to a disabled plugin engine", len(bundle.Routing.Roles))
	}
	if _, present := bundle.Engines.Engines["req-acp"]; present {
		t.Fatalf("quarantine bundle registered req-acp from a disabled plugin")
	}
	// The independently enabled plugin still works.
	if _, ok := bundle.Engines.Engines["opt-acp"]; !ok {
		t.Fatalf("quarantine bundle lost the independently enabled opt-acp engine")
	}
	if catalog := bundle.ResolvedModelCatalog(); len(catalog) != 0 {
		t.Fatalf("quarantine model catalog = %+v, want empty when every role is isolated", catalog)
	}
}

func TestLoadConfigBundleWithPluginQuarantineStrictPathAndNoOverride(t *testing.T) {
	isolateXDGEnv(t)
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	writeQuarantineCoreBundle(t, cfgDir, true)
	writeQuarantineOptPlugin(t, cfgDir)

	t.Run("clean bundle returns no diagnostic", func(t *testing.T) {
		bundle, diag, err := LoadConfigBundleWithPluginQuarantine(cfgDir, nil, nil, map[string]bool{"opt-plugin": true})
		if err != nil {
			t.Fatalf("LoadConfigBundleWithPluginQuarantine = %v, want nil", err)
		}
		if diag != "" {
			t.Fatalf("diagnostic = %q, want empty on a strictly valid bundle", diag)
		}
		if len(bundle.QuarantinedSlots) != 0 {
			t.Fatalf("QuarantinedSlots = %+v, want empty", bundle.QuarantinedSlots)
		}
		if _, ok := bundle.Engines.Engines["opt-acp"]; !ok {
			t.Fatalf("strict bundle is missing opt-acp")
		}
	})

	t.Run("no operator override never quarantines", func(t *testing.T) {
		// Break routing by dropping a required role, then verify quarantine is not applied without overrides.
		base, rerr := os.ReadFile(filepath.Join(cfgDir, "routing.toml"))
		if rerr != nil {
			t.Fatalf("read routing.toml: %v", rerr)
		}
		broken := strings.Replace(string(base), "[roles.fast]", "[roles.fast-disabled]", 1)
		writeFileStrict(t, filepath.Join(cfgDir, "routing.toml"), broken)
		bundle, diag, err := LoadConfigBundleWithPluginQuarantine(cfgDir, nil, nil, nil)
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("quarantine without overrides = %v, want ErrInvalidConfig", err)
		}
		if diag != "" {
			t.Fatalf("diagnostic = %q, want empty on failure", diag)
		}
		if len(bundle.QuarantinedSlots) != 0 {
			t.Fatalf("QuarantinedSlots = %+v, want empty on failure", bundle.QuarantinedSlots)
		}
	})
}

func TestLoadConfigBundleWithPluginQuarantineIsolatesBrokenEnabledPlugin(t *testing.T) {
	isolateXDGEnv(t)
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	writeQuarantineCoreBundle(t, cfgDir, false)
	writeQuarantineOptPlugin(t, cfgDir)
	// broken-plugin is toggled on by the operator but its manifest is not valid TOML.
	writeFileStrict(t, filepath.Join(cfgDir, "plugins", "broken-plugin", "plugin.toml"), "id = \"broken-plugin\"\nthis is not toml [[[\n")

	overrides := map[string]bool{"broken-plugin": true, "opt-plugin": false}
	if _, err := LoadConfigBundleWithPluginOverrides(cfgDir, nil, nil, overrides); err == nil {
		t.Fatalf("strict load with a broken plugin manifest = nil, want error")
	}

	bundle, diag, err := LoadConfigBundleWithPluginQuarantine(cfgDir, nil, nil, overrides)
	if err != nil {
		t.Fatalf("LoadConfigBundleWithPluginQuarantine = %v, want nil", err)
	}
	if diag == "" {
		t.Fatalf("quarantine diagnostic = empty, want the broken plugin manifest failure")
	}
	brokenDir := filepath.Join(cfgDir, "plugins", "broken-plugin")
	if _, ok := bundle.QuarantinedSlots["plugins."+brokenDir]; !ok {
		t.Fatalf("QuarantinedSlots = %+v, want an entry for the broken plugin dir %s", bundle.QuarantinedSlots, brokenDir)
	}
	// The explicitly disabled plugin is still never re-enabled.
	if _, present := bundle.Engines.Engines["opt-acp"]; present {
		t.Fatalf("quarantine bundle registered opt-acp although opt-plugin is disabled")
	}
	for _, p := range bundle.Plugins {
		if p.ID == "opt-plugin" && p.Enabled {
			t.Fatalf("quarantine bundle re-enabled opt-plugin")
		}
		if p.ID == "broken-plugin" {
			t.Fatalf("quarantine bundle registered broken-plugin although its manifest failed to parse")
		}
	}
	// Core roles bound to the core engine still resolve.
	if len(bundle.Routing.Roles) != len(AllRequiredRoles) {
		t.Fatalf("quarantine bundle role count = %d, want %d", len(bundle.Routing.Roles), len(AllRequiredRoles))
	}
	if _, ok := bundle.Engines.Engines["core-acp"]; !ok {
		t.Fatalf("quarantine bundle lost the core-acp engine")
	}
}

func TestVisualCheckZeroDiffPolicyAndExcludeGlobsValidation(t *testing.T) {
	dir := t.TempDir()
	baseTOML := `
[[visual_checks]]
name = "shell-ui"
capture_kind = "playwright"
target = "http://127.0.0.1:4173"
trigger_globs = ["web/**"]
viewports = ["1280x800"]
presentation_mode = "before_after"
baseline_policy = "base_sha_or_last_green"
max_pixel_diff_ratio = 0.02
on_infra_error = "block_no_strike"
`

	// (1) Omitted keys: zero_diff_policy stays "" and resolves to backward-compatible
	// "require_diff"; exclude_globs stays empty.
	defCfg, err := LoadProjectRepoConfig(writeTempFile(t, dir, "default.toml", baseTOML))
	if err != nil {
		t.Fatalf("LoadProjectRepoConfig default: %v", err)
	}
	if len(defCfg.VisualChecks) != 1 {
		t.Fatalf("default visual_checks len = %d, want 1", len(defCfg.VisualChecks))
	}
	if defCfg.VisualChecks[0].ZeroDiffPolicy != "" {
		t.Fatalf("default zero_diff_policy = %q, want empty", defCfg.VisualChecks[0].ZeroDiffPolicy)
	}
	if got := defCfg.VisualChecks[0].EffectiveZeroDiffPolicy(); got != ZeroDiffPolicyRequireDiff {
		t.Fatalf("default EffectiveZeroDiffPolicy = %q, want %q", got, ZeroDiffPolicyRequireDiff)
	}
	if len(defCfg.VisualChecks[0].ExcludeGlobs) != 0 {
		t.Fatalf("default exclude_globs = %v, want empty", defCfg.VisualChecks[0].ExcludeGlobs)
	}

	// (2) Both new keys round-trip through strict TOML decoding.
	allowedTOML := baseTOML + `zero_diff_policy = "allow_if_b2_passes"
exclude_globs = ["web/**/*.test.js", "web/internal/**"]
`
	allowedCfg, err := LoadProjectRepoConfig(writeTempFile(t, dir, "allowed.toml", allowedTOML))
	if err != nil {
		t.Fatalf("LoadProjectRepoConfig allowed: %v", err)
	}
	vc := allowedCfg.VisualChecks[0]
	if vc.ZeroDiffPolicy != ZeroDiffPolicyAllowIfB2Passes {
		t.Fatalf("zero_diff_policy = %q, want %q", vc.ZeroDiffPolicy, ZeroDiffPolicyAllowIfB2Passes)
	}
	if got := vc.EffectiveZeroDiffPolicy(); got != ZeroDiffPolicyAllowIfB2Passes {
		t.Fatalf("EffectiveZeroDiffPolicy = %q, want %q", got, ZeroDiffPolicyAllowIfB2Passes)
	}
	wantExcludes := []string{"web/**/*.test.js", "web/internal/**"}
	if !slices.Equal(vc.ExcludeGlobs, wantExcludes) {
		t.Fatalf("exclude_globs = %v, want %v", vc.ExcludeGlobs, wantExcludes)
	}

	// (3) Every allowed zero_diff_policy value passes validation (positive controls).
	for _, policy := range []string{"", ZeroDiffPolicyRequireDiff, ZeroDiffPolicyAllowIfB2Passes} {
		cfg := allowedCfg
		cfg.VisualChecks = append([]VisualCheckSpec{}, allowedCfg.VisualChecks...)
		cfg.VisualChecks[0].ZeroDiffPolicy = policy
		if err := ValidateProjectRepoConfig(&cfg); err != nil {
			t.Fatalf("zero_diff_policy=%q err = %v, want nil", policy, err)
		}
	}

	// (4) Unknown zero_diff_policy values are rejected with ErrInvalidConfig.
	for _, policy := range []string{"allow", "ALLOW_IF_B2_PASSES", "require_diff ", "zero_diff", "b2"} {
		cfg := allowedCfg
		cfg.VisualChecks = append([]VisualCheckSpec{}, allowedCfg.VisualChecks...)
		cfg.VisualChecks[0].ZeroDiffPolicy = policy
		perr := ValidateProjectRepoConfig(&cfg)
		if !errors.Is(perr, ErrInvalidConfig) {
			t.Fatalf("zero_diff_policy=%q err = %v, want ErrInvalidConfig", policy, perr)
		}
		if !strings.Contains(perr.Error(), "zero_diff_policy") {
			t.Fatalf("zero_diff_policy=%q err = %q, want zero_diff_policy mention", policy, perr.Error())
		}
	}

	// (5) Malformed exclude_globs patterns are rejected by the same glob rules as trigger_globs.
	for _, pattern := range []string{"", "web/[abc", "web/[]", "web/[z-a]", "web/\\"} {
		cfg := allowedCfg
		cfg.VisualChecks = append([]VisualCheckSpec{}, allowedCfg.VisualChecks...)
		cfg.VisualChecks[0].ExcludeGlobs = []string{pattern}
		perr := ValidateProjectRepoConfig(&cfg)
		if !errors.Is(perr, ErrInvalidConfig) {
			t.Fatalf("exclude_globs %q err = %v, want ErrInvalidConfig", pattern, perr)
		}
		if !strings.Contains(perr.Error(), "exclude_globs") {
			t.Fatalf("exclude_globs %q err = %q, want exclude_globs mention", pattern, perr.Error())
		}
	}
}

func TestExecutionOffloadDirtyWorktreePolicyValidation(t *testing.T) {
	isolateXDGEnv(t)
	dir := t.TempDir()

	// (1) Default: empty value resolves to "external_sync".
	d, _, _ := minimalValidBundle(t)
	if d.Execution.OffloadDirtyWorktreePolicy != "" {
		t.Fatalf("default dirty_worktree_policy = %q, want empty", d.Execution.OffloadDirtyWorktreePolicy)
	}
	if got := d.Execution.EffectiveOffloadDirtyWorktreePolicy(); got != OffloadDirtyWorktreePolicyExternalSync {
		t.Fatalf("default EffectiveOffloadDirtyWorktreePolicy = %q, want %q", got, OffloadDirtyWorktreePolicyExternalSync)
	}
	if err := ValidateDaemonConfig(&d); err != nil {
		t.Fatalf("ValidateDaemonConfig default dirty_worktree_policy err = %v, want nil", err)
	}

	// (2) Every allowed value passes validation and resolves through Effective*.
	for _, policy := range []string{
		OffloadDirtyWorktreePolicyExternalSync,
		OffloadDirtyWorktreePolicyFallbackLocal,
		OffloadDirtyWorktreePolicyReject,
	} {
		dc, _, _ := minimalValidBundle(t)
		dc.Execution.OffloadDirtyWorktreePolicy = policy
		if err := ValidateDaemonConfig(&dc); err != nil {
			t.Fatalf("dirty_worktree_policy=%q err = %v, want nil", policy, err)
		}
		if got := dc.Execution.EffectiveOffloadDirtyWorktreePolicy(); got != policy {
			t.Fatalf("EffectiveOffloadDirtyWorktreePolicy = %q, want %q", got, policy)
		}
	}

	// (3) Unknown values are rejected with ErrInvalidConfig.
	for _, policy := range []string{"sync", "EXTERNAL_SYNC", "fallback_local ", "local", "skip"} {
		dc, _, _ := minimalValidBundle(t)
		dc.Execution.OffloadDirtyWorktreePolicy = policy
		err := ValidateDaemonConfig(&dc)
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("dirty_worktree_policy=%q err = %v, want ErrInvalidConfig", policy, err)
		}
		if !strings.Contains(err.Error(), "dirty_worktree_policy") {
			t.Fatalf("dirty_worktree_policy=%q err = %q, want dirty_worktree_policy mention", policy, err.Error())
		}
	}

	// (4) Strict TOML round-trip through [execution].
	cfgPath := writeTempFile(t, dir, "config.toml", "[execution]\ndirty_worktree_policy = \"reject\"\n")
	loaded, err := LoadDaemonConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadDaemonConfig dirty_worktree_policy: %v", err)
	}
	if loaded.Execution.OffloadDirtyWorktreePolicy != OffloadDirtyWorktreePolicyReject {
		t.Fatalf("loaded dirty_worktree_policy = %q, want %q", loaded.Execution.OffloadDirtyWorktreePolicy, OffloadDirtyWorktreePolicyReject)
	}

	// (5) An unknown value fails strict loading too.
	badPath := writeTempFile(t, dir, "bad-config.toml", "[execution]\ndirty_worktree_policy = \"nope\"\n")
	if _, err := LoadDaemonConfig(badPath); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("LoadDaemonConfig dirty_worktree_policy=nope err = %v, want ErrInvalidConfig", err)
	}
}

func TestWebSearchConfigTriModal(t *testing.T) {
	const validEndpoint = "http://127.0.0.1:8081/"

	// ---- Positive: empty endpoint stays inert so the daemon exposes no web search tooling. ----
	t.Run("empty endpoint stays disabled", func(t *testing.T) {
		cfg, _, _ := minimalValidBundle(t)
		if err := ValidateDaemonConfig(&cfg); err != nil {
			t.Fatalf("ValidateDaemonConfig(default) err = %v, want nil", err)
		}
		if cfg.WebSearch != (WebSearchConfig{}) {
			t.Fatalf("default web_search = %+v, want zero value", cfg.WebSearch)
		}
		if cfg.WebSearch.Endpoint != "" {
			t.Fatalf("default endpoint = %q, want empty", cfg.WebSearch.Endpoint)
		}
		if cfg.WebSearch.EffectiveDenyNativeSearch() {
			t.Fatalf("EffectiveDenyNativeSearch() = true without endpoint, want false")
		}

		// deny_native_search=true must stay inert while no endpoint is configured.
		cfgDeny, _, _ := minimalValidBundle(t)
		cfgDeny.WebSearch = WebSearchConfig{DenyNativeSearch: boolPtr(true)}
		if err := ValidateDaemonConfig(&cfgDeny); err != nil {
			t.Fatalf("ValidateDaemonConfig(deny_native_search only) err = %v, want nil", err)
		}
		if cfgDeny.WebSearch.EffectiveDenyNativeSearch() {
			t.Fatalf("EffectiveDenyNativeSearch() = true without endpoint, want false")
		}
	})

	// ---- Positive: valid endpoint is normalized and omitted fields take their defaults. ----
	t.Run("valid endpoint strips trailing slash and populates defaults", func(t *testing.T) {
		cfg, _, _ := minimalValidBundle(t)
		cfg.WebSearch = WebSearchConfig{Endpoint: validEndpoint}
		if err := ValidateDaemonConfig(&cfg); err != nil {
			t.Fatalf("ValidateDaemonConfig(valid endpoint) err = %v, want nil", err)
		}
		ws := cfg.WebSearch
		if ws.Endpoint != "http://127.0.0.1:8081" {
			t.Fatalf("endpoint = %q, want trailing slash stripped", ws.Endpoint)
		}
		if ws.TimeoutS != 20 {
			t.Fatalf("timeout_s = %d, want 20", ws.TimeoutS)
		}
		if ws.DefaultMaxResults != 5 {
			t.Fatalf("default_max_results = %d, want 5", ws.DefaultMaxResults)
		}
		if ws.MaxResultsCap != 20 {
			t.Fatalf("max_results_cap = %d, want 20", ws.MaxResultsCap)
		}
		if ws.DefaultFetchChars != 8000 {
			t.Fatalf("default_fetch_chars = %d, want 8000", ws.DefaultFetchChars)
		}
		if ws.MaxFetchChars != 24000 {
			t.Fatalf("max_fetch_chars = %d, want 24000", ws.MaxFetchChars)
		}
		want := DefaultWebSearchConfig()
		want.Endpoint = "http://127.0.0.1:8081"
		if ws != want {
			t.Fatalf("web_search = %+v, want %+v", ws, want)
		}
		// deny_native_search omitted resolves to deny (default-on).
		if !ws.EffectiveDenyNativeSearch() {
			t.Fatalf("EffectiveDenyNativeSearch() = false with omitted deny_native_search, want true")
		}

		// Explicit true stays true.
		cfgTrue, _, _ := minimalValidBundle(t)
		cfgTrue.WebSearch = WebSearchConfig{Endpoint: validEndpoint, DenyNativeSearch: boolPtr(true)}
		if err := ValidateDaemonConfig(&cfgTrue); err != nil {
			t.Fatalf("ValidateDaemonConfig(deny_native_search=true) err = %v, want nil", err)
		}
		if !cfgTrue.WebSearch.EffectiveDenyNativeSearch() {
			t.Fatalf("EffectiveDenyNativeSearch() = false with deny_native_search=true, want true")
		}

		// Explicit false lets engine-native search survive.
		cfgFalse, _, _ := minimalValidBundle(t)
		cfgFalse.WebSearch = WebSearchConfig{Endpoint: validEndpoint, DenyNativeSearch: boolPtr(false)}
		if err := ValidateDaemonConfig(&cfgFalse); err != nil {
			t.Fatalf("ValidateDaemonConfig(deny_native_search=false) err = %v, want nil", err)
		}
		if cfgFalse.WebSearch.EffectiveDenyNativeSearch() {
			t.Fatalf("EffectiveDenyNativeSearch() = true with deny_native_search=false, want false")
		}
	})

	// ---- Positive: explicit in-range values survive while Endpoint/Language get trimmed. ----
	t.Run("explicit in-range values are preserved", func(t *testing.T) {
		cfg, _, _ := minimalValidBundle(t)
		cfg.WebSearch = WebSearchConfig{
			Endpoint:          " https://search.local:8443/api/ ",
			TimeoutS:          45,
			DefaultMaxResults: 8,
			MaxResultsCap:     30,
			DefaultFetchChars: 4096,
			MaxFetchChars:     32000,
			DefaultLanguage:   "  ja  ",
		}
		if err := ValidateDaemonConfig(&cfg); err != nil {
			t.Fatalf("ValidateDaemonConfig(explicit values) err = %v, want nil", err)
		}
		ws := cfg.WebSearch
		if ws.Endpoint != "https://search.local:8443/api" {
			t.Fatalf("endpoint = %q, want trimmed without trailing slash", ws.Endpoint)
		}
		if ws.DefaultLanguage != "ja" {
			t.Fatalf("default_language = %q, want ja", ws.DefaultLanguage)
		}
		if ws.TimeoutS != 45 || ws.DefaultMaxResults != 8 || ws.MaxResultsCap != 30 {
			t.Fatalf("results fields = (%d,%d,%d), want (45,8,30)", ws.TimeoutS, ws.DefaultMaxResults, ws.MaxResultsCap)
		}
		if ws.DefaultFetchChars != 4096 || ws.MaxFetchChars != 32000 {
			t.Fatalf("fetch fields = (%d,%d), want (4096,32000)", ws.DefaultFetchChars, ws.MaxFetchChars)
		}
	})

	// ---- Negative: negative numbers are rejected even while the endpoint is empty. ----
	t.Run("negative numeric fields rejected with empty endpoint", func(t *testing.T) {
		cases := []struct {
			field string
			set   func(w *WebSearchConfig)
		}{
			{"timeout_s", func(w *WebSearchConfig) { w.TimeoutS = -1 }},
			{"default_max_results", func(w *WebSearchConfig) { w.DefaultMaxResults = -1 }},
			{"max_results_cap", func(w *WebSearchConfig) { w.MaxResultsCap = -1 }},
			{"default_fetch_chars", func(w *WebSearchConfig) { w.DefaultFetchChars = -1 }},
			{"max_fetch_chars", func(w *WebSearchConfig) { w.MaxFetchChars = -1 }},
		}
		for _, tc := range cases {
			cfg, _, _ := minimalValidBundle(t)
			tc.set(&cfg.WebSearch)
			if cfg.WebSearch.Endpoint != "" {
				t.Fatalf("%s: setup endpoint must stay empty", tc.field)
			}
			err := ValidateDaemonConfig(&cfg)
			if !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("web_search.%s=-1 err = %v, want ErrInvalidConfig", tc.field, err)
			}
			if !strings.Contains(err.Error(), "web_search."+tc.field) || !strings.Contains(err.Error(), "negative") {
				t.Fatalf("web_search.%s=-1 err = %q, want web_search.%s negative mention", tc.field, err.Error(), tc.field)
			}
		}
	})

	// ---- Negative: bad endpoint shapes are rejected once an endpoint is set. ----
	t.Run("invalid endpoints are rejected", func(t *testing.T) {
		cases := []struct {
			name     string
			endpoint string
			want     string
		}{
			{"ftp scheme", "ftp://127.0.0.1:8081", "must use http or https scheme"},
			{"missing host", "http:///search", "must include a host"},
			{"userinfo", "http://user:pass@127.0.0.1:8081", "must not contain userinfo"},
			{"fragment", "http://127.0.0.1:8081/search#frag", "must not contain a fragment"},
		}
		for _, tc := range cases {
			cfg, _, _ := minimalValidBundle(t)
			cfg.WebSearch = WebSearchConfig{Endpoint: tc.endpoint}
			err := ValidateDaemonConfig(&cfg)
			if !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("%s: err = %v, want ErrInvalidConfig", tc.name, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s: err = %q, want mention of %q", tc.name, err.Error(), tc.want)
			}
		}
	})

	// ---- Boundary: inclusive limits accept the edges and reject one step beyond. ----
	t.Run("numeric range boundaries", func(t *testing.T) {
		allowed := []struct {
			name string
			ws   WebSearchConfig
		}{
			{"timeout_s lower bound 1", WebSearchConfig{Endpoint: validEndpoint, TimeoutS: 1}},
			{"timeout_s upper bound 120", WebSearchConfig{Endpoint: validEndpoint, TimeoutS: 120}},
			{"default_max_results lower bound 1", WebSearchConfig{Endpoint: validEndpoint, DefaultMaxResults: 1, MaxResultsCap: 1}},
			{"default_max_results upper bound 50", WebSearchConfig{Endpoint: validEndpoint, DefaultMaxResults: 50, MaxResultsCap: 50}},
			{"default_max_results equal to cap", WebSearchConfig{Endpoint: validEndpoint, DefaultMaxResults: 20, MaxResultsCap: 20}},
			{"default_fetch_chars lower bound 256", WebSearchConfig{Endpoint: validEndpoint, DefaultFetchChars: 256, MaxFetchChars: 256}},
			{"default_fetch_chars upper bound 64000", WebSearchConfig{Endpoint: validEndpoint, DefaultFetchChars: 64000, MaxFetchChars: 64000}},
			{"default_fetch_chars equal to max", WebSearchConfig{Endpoint: validEndpoint, DefaultFetchChars: 8000, MaxFetchChars: 8000}},
		}
		for _, tc := range allowed {
			cfg, _, _ := minimalValidBundle(t)
			cfg.WebSearch = tc.ws
			if err := ValidateDaemonConfig(&cfg); err != nil {
				t.Fatalf("%s: err = %v, want nil", tc.name, err)
			}
		}

		rejected := []struct {
			name string
			ws   WebSearchConfig
			want string
		}{
			{"timeout_s above 120", WebSearchConfig{Endpoint: validEndpoint, TimeoutS: 121}, "web_search.timeout_s must be in 1..120"},
			{"default_max_results above 50", WebSearchConfig{Endpoint: validEndpoint, DefaultMaxResults: 51, MaxResultsCap: 50}, "web_search.default_max_results must be in 1..50"},
			{"max_results_cap above 50", WebSearchConfig{Endpoint: validEndpoint, MaxResultsCap: 51, DefaultMaxResults: 5}, "web_search.max_results_cap must be in 1..50"},
			{"default_max_results exceeds cap", WebSearchConfig{Endpoint: validEndpoint, DefaultMaxResults: 10, MaxResultsCap: 5}, "must not exceed max_results_cap"},
			{"default_fetch_chars below 256", WebSearchConfig{Endpoint: validEndpoint, DefaultFetchChars: 255}, "web_search.default_fetch_chars must be in 256..64000"},
			{"max_fetch_chars above 64000", WebSearchConfig{Endpoint: validEndpoint, MaxFetchChars: 64001, DefaultFetchChars: 8000}, "web_search.max_fetch_chars must be in 256..64000"},
			{"default_fetch_chars exceeds max", WebSearchConfig{Endpoint: validEndpoint, DefaultFetchChars: 9000, MaxFetchChars: 8000}, "must not exceed max_fetch_chars"},
		}
		for _, tc := range rejected {
			cfg, _, _ := minimalValidBundle(t)
			cfg.WebSearch = tc.ws
			err := ValidateDaemonConfig(&cfg)
			if !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("%s: err = %v, want ErrInvalidConfig", tc.name, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s: err = %q, want mention of %q", tc.name, err.Error(), tc.want)
			}
		}
	})
}

func TestToolPresetShellRTKCompressTOMLAndInheritance(t *testing.T) {
	d, e, r := minimalValidBundle(t)
	dir := t.TempDir()

	basePath := writeTempFile(t, dir, "base.toml", `
profile_id = "base"
match_patterns = ["*parent*"]

[prompt_overlay]
static_prefix_addendum = "Line base."
dynamic_tail_reanchor = "Reanchor {worktree_path}"

[edit_strategy]
mode = "fuzzy_4stage"
max_single_edit_lines = 200
block_shell_file_mutation = true

[tool_preset]
preset = "standard"
tool_output_max_lines = 200
native_shell_deny_fatal = true
shell_rtk_compress = true

[context_policy]
prune_after_turns = 6
handoff_threshold_pct = 75
max_active_skills = 3

[engine_passthrough]
reasoning_trace_mode = "preserve_all"
cache_hint_mode = "implicit_prefix"

[workflow_policy]
require_plan_above_files = 3
max_same_error_before_replan = 2
review_strictness = "standard"
middleware = ["bridge-mw"]
`)
	inheritPath := writeTempFile(t, dir, "inherit.toml", `
profile_id = "rtk-inherit"
inherits = "base"
`)
	overridePath := writeTempFile(t, dir, "override.toml", `
profile_id = "rtk-override"
inherits = "base"

[tool_preset]
shell_rtk_compress = false
`)
	// Standalone profile whose [tool_preset] omits shell_rtk_compress entirely.
	omittedPath := writeTempFile(t, dir, "omitted.toml", `
profile_id = "rtk-omitted"
match_patterns = ["*omitted*"]

[prompt_overlay]
static_prefix_addendum = "Line omitted."
dynamic_tail_reanchor = "Reanchor {worktree_path}"

[edit_strategy]
mode = "fuzzy_4stage"
max_single_edit_lines = 200
block_shell_file_mutation = true

[tool_preset]
preset = "standard"
tool_output_max_lines = 200

[context_policy]
prune_after_turns = 6
handoff_threshold_pct = 75
max_active_skills = 3

[engine_passthrough]
reasoning_trace_mode = "preserve_all"
cache_hint_mode = "implicit_prefix"

[workflow_policy]
require_plan_above_files = 3
max_same_error_before_replan = 2
review_strictness = "standard"
middleware = ["bridge-mw"]
`)

	loadRaw := func(name, path string) RawModelBehaviorProfile {
		t.Helper()
		raw, err := LoadRawProfile(path)
		if err != nil {
			t.Fatalf("LoadRawProfile %s: %v", name, err)
		}
		return raw
	}
	rawBase := loadRaw("base", basePath)
	rawInherit := loadRaw("rtk-inherit", inheritPath)
	rawOverride := loadRaw("rtk-override", overridePath)
	rawOmitted := loadRaw("rtk-omitted", omittedPath)

	// (1) TOML decoding records key presence through the raw pointer.
	if rawBase.ToolPreset.ShellRTKCompress == nil || !*rawBase.ToolPreset.ShellRTKCompress {
		t.Fatalf("raw base shell_rtk_compress = %v, want true", rawBase.ToolPreset.ShellRTKCompress)
	}
	if rawOmitted.ToolPreset.ShellRTKCompress != nil {
		t.Fatalf("raw omitted shell_rtk_compress = %v, want nil (key absent)", *rawOmitted.ToolPreset.ShellRTKCompress)
	}
	if rawOverride.ToolPreset.ShellRTKCompress == nil || *rawOverride.ToolPreset.ShellRTKCompress {
		t.Fatalf("raw override shell_rtk_compress = %v, want false", rawOverride.ToolPreset.ShellRTKCompress)
	}

	resolved, err := ResolveAndValidateAll(&d, &e, &r, []RawModelBehaviorProfile{rawBase, rawInherit, rawOverride, rawOmitted})
	if err != nil {
		t.Fatalf("ResolveAndValidateAll: %v", err)
	}

	// (2) The parent's shell_rtk_compress=true loads into the resolved profile.
	if !resolved["base"].ToolPreset.ShellRTKCompress {
		t.Fatalf("resolved base shell_rtk_compress = false, want true")
	}
	// (3) A child that omits the key inherits the parent's true.
	if !resolved["rtk-inherit"].ToolPreset.ShellRTKCompress {
		t.Fatalf("resolved rtk-inherit shell_rtk_compress = false, want inherited true")
	}
	// (4) A child that sets false overrides the parent's true.
	if resolved["rtk-override"].ToolPreset.ShellRTKCompress {
		t.Fatalf("resolved rtk-override shell_rtk_compress = true, want explicit false override")
	}
	// (5) A standalone profile omitting the key keeps the zero value (false).
	if resolved["rtk-omitted"].ToolPreset.ShellRTKCompress {
		t.Fatalf("resolved rtk-omitted shell_rtk_compress = true, want false")
	}

	// (6) The resolved value survives the JSON shape used by the profile override PATCH API.
	body, merr := json.Marshal(resolved["rtk-inherit"].ToolPreset)
	if merr != nil {
		t.Fatalf("json.Marshal tool_preset: %v", merr)
	}
	if !strings.Contains(string(body), `"shell_rtk_compress":true`) {
		t.Fatalf("tool_preset JSON = %s, want shell_rtk_compress:true", body)
	}
}

func TestSwarmPresetIncludeAnchor(t *testing.T) {
	dir := t.TempDir()
	baseHeader := fmt.Sprintf("data_dir = %q\nruntime_dir = %q\nknowledge_dir = %q\n",
		filepath.Join(dir, "data"), filepath.Join(dir, "run"), filepath.Join(dir, "knowledge"))

	// explorePresetTOML renders a [swarm.presets.explore] block plus an optional
	// include_anchor line, always declaring lenses and an anchor template.
	explorePresetTOML := func(includeAnchorLine string) string {
		return baseHeader + "\n[swarm.presets.explore]\nkind = \"explore\"\n" + includeAnchorLine + `
[[swarm.presets.explore.lenses]]
id = "lens-a"
title = "Lens A"

[swarm.presets.explore.anchor]
id = "anchor"
title = "Anchor"
`
	}
	// loadExplorePreset loads a daemon config whose [swarm.presets.explore] uses the
	// given include_anchor line (empty = key omitted) and returns that preset.
	loadExplorePreset := func(t *testing.T, file, includeAnchorLine string) SwarmPresetConfig {
		t.Helper()
		path := writeTempFile(t, dir, file, explorePresetTOML(includeAnchorLine))
		cfg, err := LoadDaemonConfig(path)
		if err != nil {
			t.Fatalf("LoadDaemonConfig(%s): %v", file, err)
		}
		preset, ok := cfg.Swarm.Presets["explore"]
		if !ok {
			t.Fatalf("LoadDaemonConfig(%s): preset explore missing", file)
		}
		if preset.Anchor == nil || preset.Anchor.ID != "anchor" {
			t.Fatalf("LoadDaemonConfig(%s): anchor = %+v, want preserved anchor template", file, preset.Anchor)
		}
		if len(preset.Lenses) != 1 {
			t.Fatalf("LoadDaemonConfig(%s): lenses = %d, want 1", file, len(preset.Lenses))
		}
		return preset
	}

	// S1: explicit include_anchor = false parses into a non-nil false pointer.
	t.Run("S1_daemon_include_anchor_false", func(t *testing.T) {
		preset := loadExplorePreset(t, "explore-false.toml", "include_anchor = false\n")
		if preset.IncludeAnchor == nil || *preset.IncludeAnchor {
			t.Fatalf("IncludeAnchor = %v, want explicit false", preset.IncludeAnchor)
		}
		if preset.AnchorAdjudicates {
			t.Fatalf("AnchorAdjudicates = true, want false for explore preset")
		}
	})

	// S2: explicit include_anchor = true parses into a non-nil true pointer.
	t.Run("S2_daemon_include_anchor_true", func(t *testing.T) {
		preset := loadExplorePreset(t, "explore-true.toml", "include_anchor = true\n")
		if preset.IncludeAnchor == nil || !*preset.IncludeAnchor {
			t.Fatalf("IncludeAnchor = %v, want explicit true", preset.IncludeAnchor)
		}
	})

	// S3: omitted key stays nil so presets keep legacy behavior (Anchor != nil decides).
	t.Run("S3_daemon_include_anchor_omitted", func(t *testing.T) {
		preset := loadExplorePreset(t, "explore-omitted.toml", "")
		if preset.IncludeAnchor != nil {
			t.Fatalf("IncludeAnchor = %v, want nil when key omitted", *preset.IncludeAnchor)
		}
		if preset.Anchor == nil {
			t.Fatalf("Anchor = nil, want preserved anchor template for legacy behavior")
		}
	})

	// S4: conversion clones the *bool so callers cannot mutate shared state.
	t.Run("S4_raw_to_config_pointer_isolation", func(t *testing.T) {
		raw := rawSwarmPresetConfig{
			Kind:          "explore",
			IncludeAnchor: boolPtr(false),
			Anchor:        &SwarmMemberTemplate{ID: "anchor"},
			Lenses:        []SwarmMemberTemplate{{ID: "lens-a"}},
		}
		cfg := raw.toSwarmPresetConfig()
		if cfg.IncludeAnchor == nil || *cfg.IncludeAnchor {
			t.Fatalf("IncludeAnchor = %v, want false", cfg.IncludeAnchor)
		}
		if cfg.IncludeAnchor == raw.IncludeAnchor {
			t.Fatalf("IncludeAnchor aliases the raw pointer, want cloned copy")
		}
		*raw.IncludeAnchor = true
		if *cfg.IncludeAnchor {
			t.Fatalf("mutating raw IncludeAnchor mutated the converted config")
		}
		other := (rawSwarmPresetConfig{Kind: "explore", IncludeAnchor: boolPtr(false)}).toSwarmPresetConfig()
		if other.IncludeAnchor == nil || *other.IncludeAnchor {
			t.Fatalf("second conversion IncludeAnchor = %v, want false", other.IncludeAnchor)
		}
	})

	// S5: implicit review anchor adjudication must not resurrect a disabled anchor.
	t.Run("S5_anchor_adjudicates_default_with_include_anchor", func(t *testing.T) {
		convert := func(includeAnchor, anchorAdjudicates *bool) SwarmPresetConfig {
			return rawSwarmPresetConfig{
				Kind:              "review",
				IncludeAnchor:     includeAnchor,
				AnchorAdjudicates: anchorAdjudicates,
				Anchor:            &SwarmMemberTemplate{ID: "anchor"},
				Lenses:            []SwarmMemberTemplate{{ID: "lens-a"}},
			}.toSwarmPresetConfig()
		}
		if got := convert(nil, nil).AnchorAdjudicates; !got {
			t.Fatalf("omitted include_anchor review+anchor AnchorAdjudicates = false, want legacy true")
		}
		if got := convert(boolPtr(true), nil).AnchorAdjudicates; !got {
			t.Fatalf("include_anchor=true review+anchor AnchorAdjudicates = false, want true")
		}
		if got := convert(boolPtr(false), nil).AnchorAdjudicates; got {
			t.Fatalf("include_anchor=false review+anchor AnchorAdjudicates = true, want false")
		}
		if got := convert(boolPtr(false), boolPtr(true)).AnchorAdjudicates; !got {
			t.Fatalf("explicit anchor_adjudicates=true was lost under include_anchor=false")
		}
		if got := convert(boolPtr(false), boolPtr(false)).AnchorAdjudicates; got {
			t.Fatalf("explicit anchor_adjudicates=false became true")
		}
	})

	// writePresetPlugin writes a plugin manifest declaring swarm_presets blocks.
	writePresetPlugin := func(t *testing.T, pluginDir, presetsTOML string) string {
		t.Helper()
		writeFileStrict(t, filepath.Join(pluginDir, "plugin.toml"), `id = "preset-plugin"
version = "1.0.0"
description = "Declares swarm presets for include_anchor tests"
`+presetsTOML)
		return pluginDir
	}
	explorePresetBlock := func(includeAnchorLine string) string {
		return `[swarm_presets.explore]
kind = "explore"
` + includeAnchorLine + `
[[swarm_presets.explore.lenses]]
id = "lens-a"
title = "Lens A"

[swarm_presets.explore.anchor]
id = "anchor"
title = "Anchor"
`
	}

	// S6: plugin manifest swarm_presets honour include_anchor = false.
	t.Run("S6_plugin_manifest_include_anchor_false", func(t *testing.T) {
		pluginDir := writePresetPlugin(t, filepath.Join(dir, "plugin-false", "preset-plugin"), explorePresetBlock("include_anchor = false\n"))
		m, err := LoadPluginManifest(pluginDir)
		if err != nil {
			t.Fatalf("LoadPluginManifest: %v", err)
		}
		preset, ok := m.SwarmPresets["explore"]
		if !ok {
			t.Fatalf("plugin manifest swarm_presets explore missing")
		}
		if preset.IncludeAnchor == nil || *preset.IncludeAnchor {
			t.Fatalf("plugin IncludeAnchor = %v, want explicit false", preset.IncludeAnchor)
		}
		if preset.Anchor == nil || preset.Anchor.ID != "anchor" {
			t.Fatalf("plugin Anchor = %+v, want preserved anchor template", preset.Anchor)
		}
	})

	// S7: plugin manifest parses include_anchor = true and keeps omitted keys nil.
	t.Run("S7_plugin_manifest_include_anchor_true_and_omitted", func(t *testing.T) {
		presets := explorePresetBlock("include_anchor = true\n") + `
[swarm_presets.plan]
kind = "plan"

[[swarm_presets.plan.lenses]]
id = "plan-lens"
title = "Plan Lens"
`
		pluginDir := writePresetPlugin(t, filepath.Join(dir, "plugin-mixed", "preset-plugin"), presets)
		m, err := LoadPluginManifest(pluginDir)
		if err != nil {
			t.Fatalf("LoadPluginManifest: %v", err)
		}
		explore, ok := m.SwarmPresets["explore"]
		if !ok {
			t.Fatalf("plugin manifest swarm_presets explore missing")
		}
		if explore.IncludeAnchor == nil || !*explore.IncludeAnchor {
			t.Fatalf("plugin explore IncludeAnchor = %v, want explicit true", explore.IncludeAnchor)
		}
		plan, ok := m.SwarmPresets["plan"]
		if !ok {
			t.Fatalf("plugin manifest swarm_presets plan missing")
		}
		if plan.IncludeAnchor != nil {
			t.Fatalf("plugin plan IncludeAnchor = %v, want nil when key omitted", *plan.IncludeAnchor)
		}
	})

	// S8: plugin swarm_presets merged into the bundle keep IncludeAnchor intact.
	t.Run("S8_bundle_merge_preserves_plugin_include_anchor", func(t *testing.T) {
		isolateXDGEnv(t)
		cfgDir := filepath.Join(t.TempDir(), "cfg")
		writeMinimalCoreConfig(t, cfgDir, "")
		writePresetPlugin(t, filepath.Join(cfgDir, "plugins", "preset-plugin"), explorePresetBlock("include_anchor = false\n"))
		bundle, err := LoadConfigBundle(cfgDir)
		if err != nil {
			t.Fatalf("LoadConfigBundle: %v", err)
		}
		preset, ok := bundle.Daemon.Swarm.Presets["explore"]
		if !ok {
			t.Fatalf("bundle swarm.presets explore missing")
		}
		if preset.IncludeAnchor == nil || *preset.IncludeAnchor {
			t.Fatalf("bundle IncludeAnchor = %v, want explicit false", preset.IncludeAnchor)
		}
		if preset.Anchor == nil {
			t.Fatalf("bundle anchor template dropped")
		}
	})

	// S9: JSON shape stays backward compatible and lens-only presets still validate.
	t.Run("S9_json_shape_and_backward_compat", func(t *testing.T) {
		omitted := loadExplorePreset(t, "explore-json-omitted.toml", "")
		omittedBody, err := json.Marshal(omitted)
		if err != nil {
			t.Fatalf("json.Marshal omitted preset: %v", err)
		}
		if strings.Contains(string(omittedBody), "include_anchor") {
			t.Fatalf("omitted preset JSON = %s, want no include_anchor key", omittedBody)
		}
		explicit := loadExplorePreset(t, "explore-json-false.toml", "include_anchor = false\n")
		explicitBody, err := json.Marshal(explicit)
		if err != nil {
			t.Fatalf("json.Marshal explicit preset: %v", err)
		}
		if !strings.Contains(string(explicitBody), `"include_anchor":false`) {
			t.Fatalf("explicit false preset JSON = %s, want include_anchor:false", explicitBody)
		}
		d, _, _ := minimalValidBundle(t)
		d.Swarm = DefaultSwarmConfig()
		d.Swarm.Presets = map[string]SwarmPresetConfig{
			"explore": {
				Kind:          "explore",
				IncludeAnchor: boolPtr(false),
				Anchor:        &SwarmMemberTemplate{ID: "anchor"},
				Lenses:        []SwarmMemberTemplate{{ID: "lens-a"}},
			},
		}
		if err := ValidateDaemonConfig(&d); err != nil {
			t.Fatalf("ValidateDaemonConfig(include_anchor=false preset): %v", err)
		}
	})
}

// TestSwarmPresetPlanManifest verifies the shipped-shape [swarm_presets.plan] block
// declared by a plugin manifest parses into a lens-only planning preset with 4 lenses,
// its anchor template preserved, and that the merged bundle passes validation.
func TestSwarmPresetPlanManifest(t *testing.T) {
	isolateXDGEnv(t)
	planPresetTOML := `id = "plan-preset-plugin"
version = "1.0.0"
description = "Declares the plan swarm preset"

[swarm_presets.plan]
kind = "plan"
isolation_mode = "shared_board"
anchor_adjudicates = false
include_anchor = false
default_worker_count = 3
max_workers = 5
quorum = 2
fallback_max_workers = 2
timeout_s = 240
max_cost_usd = 2.00

[swarm_presets.plan.anchor]
id = "anchor-plan"
title = "Planning Anchor"
role = "architect"
engine = "core-acp"
model = "base-model"
effort = "high"
max_tool_steps = 18
behavior_profile = "base-prof"
prompt_focus = "Verify cross-cutting architecture invariants and design trade-offs in workspace files."

[[swarm_presets.plan.lenses]]
id = "scope-architecture"
title = "Scope & Architecture Map"
role = "fast"
engine = "core-acp"
model = "base-model"
effort = "low"
behavior_profile = "base-prof"
prompt_focus = "Map impacted modules, layer DAG, config/plugin wiring, and Part I/II boundaries."

[[swarm_presets.plan.lenses]]
id = "risks-invariants"
title = "Risks & Invariants"
role = "fast"
engine = "core-acp"
model = "base-model"
effort = "high"
behavior_profile = "base-prof"
prompt_focus = "Identify breaking assertions, concurrency risks, fail-closed edges, and migration invariants."

[[swarm_presets.plan.lenses]]
id = "test-spec-impact"
title = "Tests & Spec Impact"
role = "fast"
engine = "core-acp"
model = "base-model"
effort = "medium"
behavior_profile = "base-prof"
prompt_focus = "Audit affected tests, docs/spec/design sync surfaces, and verification gates."

[[swarm_presets.plan.lenses]]
id = "alternatives-scope"
title = "Alternatives & Scope Challenge"
role = "fast"
engine = "core-acp"
model = "base-model"
effort = "low"
behavior_profile = "base-prof"
prompt_focus = "Challenge unnecessary complexity and propose minimal high-leverage alternatives."
`
	pluginDir := filepath.Join(t.TempDir(), "plan-preset-plugin")
	writeFileStrict(t, filepath.Join(pluginDir, "plugin.toml"), planPresetTOML)

	// (1) Manifest parsing keeps the preset tri-state and worker limits.
	m, err := LoadPluginManifest(pluginDir)
	if err != nil {
		t.Fatalf("LoadPluginManifest: %v", err)
	}
	preset, ok := m.SwarmPresets["plan"]
	if !ok {
		t.Fatalf("plugin manifest swarm_presets.plan missing")
	}
	if preset.Kind != "plan" {
		t.Fatalf("plan kind = %q, want plan", preset.Kind)
	}
	if preset.IncludeAnchor == nil || *preset.IncludeAnchor {
		t.Fatalf("plan IncludeAnchor = %v, want explicit false", preset.IncludeAnchor)
	}
	if preset.AnchorAdjudicates {
		t.Fatalf("plan AnchorAdjudicates = true, want false")
	}
	if preset.DefaultWorkerCount != 3 {
		t.Fatalf("plan default_worker_count = %d, want 3", preset.DefaultWorkerCount)
	}
	if preset.MaxWorkers != 5 {
		t.Fatalf("plan max_workers = %d, want 5", preset.MaxWorkers)
	}
	if len(preset.Lenses) != 4 {
		t.Fatalf("plan lenses = %d, want 4", len(preset.Lenses))
	}
	if preset.Anchor == nil || preset.Anchor.ID != "anchor-plan" {
		t.Fatalf("plan Anchor = %+v, want preserved anchor-plan template", preset.Anchor)
	}

	// (2) Bundle merge keeps the parsed values and validates as lens-only.
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	writeMinimalCoreConfig(t, cfgDir, "")
	writeFileStrict(t, filepath.Join(cfgDir, "plugins", "plan-preset-plugin", "plugin.toml"), planPresetTOML)
	bundle, err := LoadConfigBundle(cfgDir)
	if err != nil {
		t.Fatalf("LoadConfigBundle: %v", err)
	}
	merged, ok := bundle.Daemon.Swarm.Presets["plan"]
	if !ok {
		t.Fatalf("bundle swarm.presets.plan missing")
	}
	if merged.Kind != "plan" {
		t.Fatalf("bundle plan kind = %q, want plan", merged.Kind)
	}
	if merged.IsolationMode != "shared_board" {
		t.Fatalf("bundle plan isolation_mode = %q, want shared_board", merged.IsolationMode)
	}
	if merged.AnchorAdjudicates {
		t.Fatalf("bundle plan AnchorAdjudicates = true, want false")
	}
	if merged.IncludeAnchor == nil || *merged.IncludeAnchor {
		t.Fatalf("bundle plan IncludeAnchor = %v, want explicit false", merged.IncludeAnchor)
	}
	if merged.DefaultWorkerCount != 3 || merged.MaxWorkers != 5 {
		t.Fatalf("bundle plan counts = (%d, %d), want (3, 5)", merged.DefaultWorkerCount, merged.MaxWorkers)
	}
	if len(merged.Lenses) != 4 {
		t.Fatalf("bundle plan lenses = %d, want 4", len(merged.Lenses))
	}
	if merged.Anchor == nil {
		t.Fatalf("bundle plan anchor template dropped")
	}
	if err := ValidateDaemonConfig(&bundle.Daemon); err != nil {
		t.Fatalf("ValidateDaemonConfig(plan preset bundle): %v", err)
	}
}

func TestProfileContextWindowTokens(t *testing.T) {
	dir := t.TempDir()
	d, e, r := minimalValidBundle(t)

	basePath := writeTempFile(t, dir, "cwt_base.toml", `
profile_id = "base"
match_patterns = ["*parent*"]

[prompt_overlay]
static_prefix_addendum = "Base prefix."
dynamic_tail_reanchor = "<reanchor>{worktree_path}</reanchor>"

[edit_strategy]
mode = "fuzzy_4stage"
max_single_edit_lines = 200
block_shell_file_mutation = true

[tool_preset]
preset = "standard"
tool_output_max_lines = 200

[context_policy]
prune_after_turns = 6
handoff_threshold_pct = 70
context_window_tokens = 200000
max_active_skills = 3

[engine_passthrough]
reasoning_trace_mode = "preserve_all"
cache_hint_mode = "implicit_prefix"

[workflow_policy]
require_plan_above_files = 3
max_same_error_before_replan = 2
review_strictness = "standard"
middleware = []
`)
	inheritPath := writeTempFile(t, dir, "cwt_inherit.toml", `
profile_id = "inherit"
inherits = "base"

[context_policy]
handoff_threshold_pct = 65
`)
	overridePath := writeTempFile(t, dir, "cwt_override.toml", `
profile_id = "override"
inherits = "base"

[context_policy]
context_window_tokens = 128000
`)
	zeroPath := writeTempFile(t, dir, "cwt_zero.toml", `
profile_id = "zero"
inherits = "base"

[context_policy]
context_window_tokens = 0
`)

	raws := make([]RawModelBehaviorProfile, 0, 4)
	for _, p := range []string{basePath, inheritPath, overridePath, zeroPath} {
		raw, err := LoadRawProfile(p)
		if err != nil {
			t.Fatalf("LoadRawProfile %s: %v", p, err)
		}
		raws = append(raws, raw)
	}
	resolved, err := ResolveAndValidateAll(&d, &e, &r, raws)
	if err != nil {
		t.Fatalf("ResolveAndValidateAll: %v", err)
	}
	if got := resolved["base"].ContextPolicy.ContextWindowTokens; got != 200000 {
		t.Fatalf("base context_window_tokens = %d, want 200000", got)
	}
	if got := resolved["inherit"].ContextPolicy.ContextWindowTokens; got != 200000 {
		t.Fatalf("inherit context_window_tokens = %d, want inherited 200000", got)
	}
	if got := resolved["override"].ContextPolicy.ContextWindowTokens; got != 128000 {
		t.Fatalf("override context_window_tokens = %d, want 128000", got)
	}
	if got := resolved["zero"].ContextPolicy.ContextWindowTokens; got != 0 {
		t.Fatalf("zero context_window_tokens = %d, want explicit 0 override", got)
	}

	// Direct validation boundaries: 0 (unset) and positive are accepted, negative rejected.
	mwIDs := map[string]bool{"bridge-mw": true}
	for _, tokens := range []int{0, 1, 200000} {
		p := validResolvedProfile("cwt-valid")
		p.ContextPolicy.ContextWindowTokens = tokens
		if err := ValidateProfile(&p, mwIDs); err != nil {
			t.Fatalf("ValidateProfile context_window_tokens=%d err = %v, want nil", tokens, err)
		}
	}
	neg := validResolvedProfile("cwt-negative")
	neg.ContextPolicy.ContextWindowTokens = -1
	if err := ValidateProfile(&neg, mwIDs); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("ValidateProfile context_window_tokens=-1 err = %v, want ErrInvalidConfig", err)
	}
}

func TestValidateProfileOrchestratorPresetAndPlanSwarmExemptMaxFiles(t *testing.T) {
	mwIDs := map[string]bool{"bridge-mw": true}

	// "orchestrator" is a first-class tool preset alongside minimal/coding/standard.
	for _, preset := range []string{"minimal", "coding", "standard", "orchestrator"} {
		p := validResolvedProfile("preset-" + preset)
		p.ToolPreset.Preset = preset
		if err := ValidateProfile(&p, mwIDs); err != nil {
			t.Fatalf("ValidateProfile tool_preset.preset=%q err = %v, want nil", preset, err)
		}
	}
	for _, preset := range []string{"", "full", "Orchestrator", "orchestrator ", "minimal-plus"} {
		p := validResolvedProfile("preset-bad")
		p.ToolPreset.Preset = preset
		err := ValidateProfile(&p, mwIDs)
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("ValidateProfile tool_preset.preset=%q err = %v, want ErrInvalidConfig", preset, err)
		}
		if !strings.Contains(err.Error(), "tool_preset.preset") {
			t.Fatalf("ValidateProfile tool_preset.preset=%q err = %q, want substring tool_preset.preset", preset, err.Error())
		}
	}

	// plan_swarm_exempt_max_files defaults to 0 and accepts 0..10 inclusive.
	if got := validResolvedProfile("exempt-default").WorkflowPolicy.PlanSwarmExemptMaxFiles; got != 0 {
		t.Fatalf("default plan_swarm_exempt_max_files = %d, want 0", got)
	}
	for _, n := range []int{0, 1, 5, 10} {
		p := validResolvedProfile("exempt-ok")
		p.WorkflowPolicy.PlanSwarmExemptMaxFiles = n
		if err := ValidateProfile(&p, mwIDs); err != nil {
			t.Fatalf("ValidateProfile plan_swarm_exempt_max_files=%d err = %v, want nil", n, err)
		}
	}
	for _, n := range []int{-1, -10, 11, 100} {
		p := validResolvedProfile("exempt-bad")
		p.WorkflowPolicy.PlanSwarmExemptMaxFiles = n
		err := ValidateProfile(&p, mwIDs)
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("ValidateProfile plan_swarm_exempt_max_files=%d err = %v, want ErrInvalidConfig", n, err)
		}
		if !strings.Contains(err.Error(), "plan_swarm_exempt_max_files") {
			t.Fatalf("ValidateProfile plan_swarm_exempt_max_files=%d err = %q, want substring plan_swarm_exempt_max_files", n, err.Error())
		}
	}

	// TOML round trip: the field resolves through inheritance and validates the 0..10 bounds.
	dir := isolateXDGEnv(t)
	d, e, r := minimalValidBundle(t)
	multi := writeTempFile(t, dir, "exempt.toml", `
[[profiles]]
profile_id = "orchestrator-base"
match_patterns = ["*orbase*"]

[profiles.prompt_overlay]
static_prefix_addendum = "Base prefix."
dynamic_tail_reanchor = "Worktree {worktree_path}"

[profiles.edit_strategy]
mode = "fuzzy_4stage"
max_single_edit_lines = 200
block_shell_file_mutation = true

[profiles.tool_preset]
preset = "orchestrator"
tool_output_max_lines = 200

[profiles.context_policy]
prune_after_turns = 6
handoff_threshold_pct = 75
max_active_skills = 3

[profiles.engine_passthrough]
reasoning_trace_mode = "preserve_all"
cache_hint_mode = "implicit_prefix"

[profiles.workflow_policy]
require_plan_above_files = 3
max_same_error_before_replan = 2
review_strictness = "standard"
middleware = ["bridge-mw"]
plan_swarm_exempt_max_files = 10

[[profiles]]
profile_id = "orchestrator-child"
inherits = "orchestrator-base"
match_patterns = ["*orchild*"]
`)
	rawProfiles, err := LoadRawProfiles(multi)
	if err != nil {
		t.Fatalf("LoadRawProfiles exempt: %v", err)
	}
	for _, role := range AllRequiredRoles {
		r.Roles[role] = RoleBinding{Engine: "eng", Model: "m1", BehaviorProfile: "orchestrator-base"}
	}
	resolved, err := ResolveAndValidateAll(&d, &e, &r, rawProfiles)
	if err != nil {
		t.Fatalf("ResolveAndValidateAll orchestrator profiles: %v", err)
	}
	child := resolved["orchestrator-child"]
	if child.ToolPreset.Preset != "orchestrator" {
		t.Fatalf("child tool_preset.preset = %q, want orchestrator", child.ToolPreset.Preset)
	}
	if child.WorkflowPolicy.PlanSwarmExemptMaxFiles != 10 {
		t.Fatalf("child plan_swarm_exempt_max_files = %d, want inherited 10", child.WorkflowPolicy.PlanSwarmExemptMaxFiles)
	}

	bad := writeTempFile(t, dir, "exempt_bad.toml", `
[[profiles]]
profile_id = "exempt-bad"
match_patterns = ["*exbad*"]

[profiles.prompt_overlay]
static_prefix_addendum = "Base prefix."
dynamic_tail_reanchor = "Worktree {worktree_path}"

[profiles.edit_strategy]
mode = "fuzzy_4stage"
max_single_edit_lines = 200
block_shell_file_mutation = true

[profiles.tool_preset]
preset = "standard"
tool_output_max_lines = 200

[profiles.context_policy]
prune_after_turns = 6
handoff_threshold_pct = 75
max_active_skills = 3

[profiles.engine_passthrough]
reasoning_trace_mode = "preserve_all"
cache_hint_mode = "implicit_prefix"

[profiles.workflow_policy]
require_plan_above_files = 3
max_same_error_before_replan = 2
review_strictness = "standard"
middleware = ["bridge-mw"]
plan_swarm_exempt_max_files = 11
`)
	rawBad, err := LoadRawProfiles(bad)
	if err != nil {
		t.Fatalf("LoadRawProfiles exempt_bad: %v", err)
	}
	if _, err := ResolveAndValidateAll(&d, &e, &r, rawBad); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("ResolveAndValidateAll plan_swarm_exempt_max_files=11 err = %v, want ErrInvalidConfig", err)
	}
}

func TestIsValidSwarmReviewRoundsAndFormat(t *testing.T) {
	cases := []struct {
		v          int
		wantValid  bool
		wantFormat string
	}{
		{-2, false, "-2"},
		{-1, true, "unlimited"},
		{0, true, "0"},
		{1, true, "1"},
		{50, true, "50"},
		{51, false, "51"},
	}
	for _, tc := range cases {
		if got := IsValidSwarmReviewRounds(tc.v); got != tc.wantValid {
			t.Fatalf("IsValidSwarmReviewRounds(%d) = %v, want %v", tc.v, got, tc.wantValid)
		}
		if got := FormatSwarmReviewRounds(tc.v); got != tc.wantFormat {
			t.Fatalf("FormatSwarmReviewRounds(%d) = %q, want %q", tc.v, got, tc.wantFormat)
		}
	}
}

func TestExecutionTimeoutZeroAllowedAndNegativeRejected(t *testing.T) {
	fields := []struct {
		name string
		set  func(*ExecutionConfig, int)
	}{
		{"queue_wait_timeout_s", func(e *ExecutionConfig, v int) { e.QueueWaitTimeoutS = v }},
		{"sync_exec_timeout_s", func(e *ExecutionConfig, v int) { e.SyncExecTimeoutS = v }},
		{"activity_timeout_s", func(e *ExecutionConfig, v int) { e.ActivityTimeoutS = v }},
	}
	for _, f := range fields {
		// 0 is the "unbounded / defer to backend defaults" sentinel; positive values stay valid.
		for _, valid := range []int{0, 1, 86400} {
			dc, _, _ := minimalValidBundle(t)
			f.set(&dc.Execution, valid)
			if err := ValidateDaemonConfig(&dc); err != nil {
				t.Fatalf("%s=%d err = %v, want nil", f.name, valid, err)
			}
		}
		// Boundary: -1 and math.MinInt are rejected with a field-specific message.
		for _, invalid := range []int{-1, math.MinInt} {
			dc, _, _ := minimalValidBundle(t)
			f.set(&dc.Execution, invalid)
			err := ValidateDaemonConfig(&dc)
			if !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("%s=%d err = %v, want ErrInvalidConfig", f.name, invalid, err)
			}
			if !strings.Contains(err.Error(), f.name) {
				t.Fatalf("%s=%d err = %q, want %s mention", f.name, invalid, err.Error(), f.name)
			}
		}
	}

	dir := isolateXDGEnv(t)
	zeroPath := writeTempFile(t, dir, "zero-timeouts.toml",
		"[execution]\nqueue_wait_timeout_s = 0\nsync_exec_timeout_s = 0\nactivity_timeout_s = 0\n")
	zeroCfg, err := LoadDaemonConfig(zeroPath)
	if err != nil {
		t.Fatalf("LoadDaemonConfig zero execution timeouts: %v", err)
	}
	if zeroCfg.Execution.QueueWaitTimeoutS != 0 || zeroCfg.Execution.SyncExecTimeoutS != 0 || zeroCfg.Execution.ActivityTimeoutS != 0 {
		t.Fatalf("zero execution timeouts round-trip = (%d,%d,%d), want all 0",
			zeroCfg.Execution.QueueWaitTimeoutS, zeroCfg.Execution.SyncExecTimeoutS, zeroCfg.Execution.ActivityTimeoutS)
	}
	negPath := writeTempFile(t, dir, "negative-timeouts.toml", "[execution]\nactivity_timeout_s = -1\n")
	if _, err := LoadDaemonConfig(negPath); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "activity_timeout_s") {
		t.Fatalf("LoadDaemonConfig negative activity_timeout_s err = %v, want ErrInvalidConfig mentioning activity_timeout_s", err)
	}
}

func TestDefaultSwarmTimeoutZerosAndPhase2Validation(t *testing.T) {
	def := DefaultSwarmConfig()
	if def.DefaultTimeoutS != 0 || def.AnchorTimeoutS != 0 || def.Phase2TimeoutSec != 0 {
		t.Fatalf("DefaultSwarmConfig timeouts = (%d,%d,%d), want all 0",
			def.DefaultTimeoutS, def.AnchorTimeoutS, def.Phase2TimeoutSec)
	}
	if err := validateSwarmConfig(&def); err != nil {
		t.Fatalf("validateSwarmConfig defaults err = %v, want nil", err)
	}
	if def.Phase2TimeoutSec != 0 {
		t.Fatalf("validateSwarmConfig mutated Phase2TimeoutSec to %d, want 0", def.Phase2TimeoutSec)
	}

	// Zero swarm timeouts pass full validation and survive TOML loading.
	dc, _, _ := minimalValidBundle(t)
	dc.Swarm = DefaultSwarmConfig()
	if err := ValidateDaemonConfig(&dc); err != nil {
		t.Fatalf("ValidateDaemonConfig default swarm err = %v, want nil", err)
	}
	dir := isolateXDGEnv(t)
	loaded, err := LoadDaemonConfig(writeTempFile(t, dir, "swarm-default-timeouts.toml", ""))
	if err != nil {
		t.Fatalf("LoadDaemonConfig default swarm: %v", err)
	}
	if loaded.Swarm.DefaultTimeoutS != 0 || loaded.Swarm.AnchorTimeoutS != 0 || loaded.Swarm.Phase2TimeoutSec != 0 {
		t.Fatalf("loaded swarm timeouts = (%d,%d,%d), want all 0",
			loaded.Swarm.DefaultTimeoutS, loaded.Swarm.AnchorTimeoutS, loaded.Swarm.Phase2TimeoutSec)
	}

	// Phase2TimeoutSec boundary: 0 and 3600 valid and preserved; -1 and 3601 rejected.
	for _, valid := range []int{0, 3600} {
		s := DefaultSwarmConfig()
		s.Phase2TimeoutSec = valid
		if err := validateSwarmConfig(&s); err != nil {
			t.Fatalf("Phase2TimeoutSec=%d err = %v, want nil", valid, err)
		}
		if s.Phase2TimeoutSec != valid {
			t.Fatalf("validateSwarmConfig mutated Phase2TimeoutSec=%d to %d", valid, s.Phase2TimeoutSec)
		}
	}
	for _, invalid := range []int{-1, 3601} {
		s := DefaultSwarmConfig()
		s.Phase2TimeoutSec = invalid
		err := validateSwarmConfig(&s)
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("Phase2TimeoutSec=%d err = %v, want ErrInvalidConfig", invalid, err)
		}
		if !strings.Contains(err.Error(), "phase2_timeout_s") {
			t.Fatalf("Phase2TimeoutSec=%d err = %q, want phase2_timeout_s mention", invalid, err.Error())
		}
	}
}

func TestNormalizeUserSettingsSwarmReviewRounds(t *testing.T) {
	cases := []struct {
		name               string
		inPlan, inImpl     int
		wantPlan, wantImpl int
	}{
		{"preserve explicit 0", 0, 0, 0, 0},
		{"preserve unlimited -1", -1, -1, -1, -1},
		{"preserve bounds 50 and 1", 50, 1, 50, 1},
		{"reset invalid -2 and 51", -2, 51, DefaultPlanSwarmReviewRounds, DefaultImplSwarmReviewRounds},
		{"reset invalid plan only", 0, -2, 0, DefaultImplSwarmReviewRounds},
		{"reset invalid impl only", 51, -1, DefaultPlanSwarmReviewRounds, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := DefaultUserSettings()
			in.PlanSwarmReviewRounds = tc.inPlan
			in.ImplSwarmReviewRounds = tc.inImpl
			got := NormalizeUserSettings(in)
			if got.PlanSwarmReviewRounds != tc.wantPlan || got.ImplSwarmReviewRounds != tc.wantImpl {
				t.Fatalf("NormalizeUserSettings rounds = (%d, %d), want (%d, %d)",
					got.PlanSwarmReviewRounds, got.ImplSwarmReviewRounds, tc.wantPlan, tc.wantImpl)
			}
		})
	}
}

func TestResolveSwarmReviewPolicy(t *testing.T) {
	withGlobal := func(plan, impl int) UserSettings {
		s := DefaultUserSettings()
		s.PlanSwarmReviewRounds = plan
		s.ImplSwarmReviewRounds = impl
		return s
	}
	disabledImpl := withGlobal(DefaultPlanSwarmReviewRounds, DefaultImplSwarmReviewRounds)
	disabledImpl.ReviewSwarmEnabled = false

	cases := []struct {
		name        string
		global      UserSettings
		projectPlan *int
		projectImpl *int
		sessionPlan *int
		sessionImpl *int
		wantPlan    int
		wantImpl    int
	}{
		{"global defaults", DefaultUserSettings(), nil, nil, nil, nil, 1, 2},
		{"global custom values", withGlobal(5, 4), nil, nil, nil, nil, 5, 4},
		{"global zero preserved", withGlobal(0, 0), nil, nil, nil, nil, 0, 0},
		{"global unlimited preserved", withGlobal(-1, -1), nil, nil, nil, nil, -1, -1},
		{"global invalid falls back to defaults", withGlobal(-2, 51), nil, nil, nil, nil, 1, 2},
		{"legacy ReviewSwarmEnabled=false zeroes impl baseline", disabledImpl, nil, nil, nil, nil, 1, 0},
		{"legacy disabled impl overridden by project", disabledImpl, nil, intPtr(3), nil, nil, 1, 3},
		{"legacy disabled impl overridden by session -1", disabledImpl, nil, nil, nil, intPtr(-1), 1, -1},
		{"legacy disabled impl overridden by session 0", disabledImpl, nil, intPtr(4), nil, intPtr(0), 1, 0},
		{"project overrides global", withGlobal(1, 2), intPtr(3), intPtr(4), nil, nil, 3, 4},
		{"project explicit 0 and -1", withGlobal(5, 5), intPtr(0), intPtr(-1), nil, nil, 0, -1},
		{"invalid project values ignored", withGlobal(5, 4), intPtr(51), intPtr(-2), nil, nil, 5, 4},
		{"session overrides project", withGlobal(1, 2), intPtr(3), intPtr(4), intPtr(0), intPtr(-1), 0, -1},
		{"nil session inherits project", withGlobal(1, 2), intPtr(7), intPtr(6), nil, nil, 7, 6},
		{"invalid session values inherit project", withGlobal(1, 2), intPtr(7), intPtr(6), intPtr(51), intPtr(-2), 7, 6},
		{"session explicit 0 overrides non-zero parent", withGlobal(4, 4), intPtr(5), intPtr(5), intPtr(0), intPtr(0), 0, 0},
		{"nil projects inherit global", withGlobal(5, 4), nil, nil, intPtr(2), intPtr(8), 2, 8},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveSwarmReviewPolicy(tc.global, tc.projectPlan, tc.projectImpl, tc.sessionPlan, tc.sessionImpl)
			want := SwarmReviewPolicy{PlanRounds: tc.wantPlan, ImplRounds: tc.wantImpl}
			if got != want {
				t.Fatalf("ResolveSwarmReviewPolicy = %+v, want %+v", got, want)
			}
		})
	}
}

func TestProjectConfigSwarmReviewRoundsLoadValidateAndClone(t *testing.T) {
	base := isolateXDGEnv(t)

	t.Run("TOML load keeps explicit values and leaves omitted fields nil", func(t *testing.T) {
		path := writeTempFile(t, base, "rounds-config.toml", `
[[projects]]
id = "prj-a"
monogram = "PRA"
category_glyph = "app"
display_name = "Project A"
root_path = "/tmp/prj-a"
accent_token = "aqua"
plan_swarm_review_rounds = 0
impl_swarm_review_rounds = -1

[[projects]]
id = "prj-b"
monogram = "PRB"
category_glyph = "app"
display_name = "Project B"
root_path = "/tmp/prj-b"
accent_token = "blue"
`)
		cfg, err := LoadDaemonConfig(path)
		if err != nil {
			t.Fatalf("LoadDaemonConfig: %v", err)
		}
		if len(cfg.Projects) != 2 {
			t.Fatalf("len(Projects) = %d, want 2", len(cfg.Projects))
		}
		a := cfg.Projects[0]
		if a.PlanSwarmReviewRounds == nil || *a.PlanSwarmReviewRounds != 0 {
			t.Fatalf("prj-a plan_swarm_review_rounds = %v, want 0", a.PlanSwarmReviewRounds)
		}
		if a.ImplSwarmReviewRounds == nil || *a.ImplSwarmReviewRounds != -1 {
			t.Fatalf("prj-a impl_swarm_review_rounds = %v, want -1", a.ImplSwarmReviewRounds)
		}
		b := cfg.Projects[1]
		if b.PlanSwarmReviewRounds != nil || b.ImplSwarmReviewRounds != nil {
			t.Fatalf("prj-b rounds = (%v, %v), want (nil, nil)", b.PlanSwarmReviewRounds, b.ImplSwarmReviewRounds)
		}
	})

	t.Run("ValidateDaemonConfig rejects out-of-range rounds", func(t *testing.T) {
		cases := []struct {
			name  string
			field string
			value int
		}{
			{"plan below range", "plan_swarm_review_rounds", -2},
			{"plan above max", "plan_swarm_review_rounds", 51},
			{"impl below range", "impl_swarm_review_rounds", -2},
			{"impl above max", "impl_swarm_review_rounds", 51},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				path := writeTempFile(t, base, "bad-rounds-"+strings.ReplaceAll(tc.name, " ", "-")+".toml", fmt.Sprintf(`
[[projects]]
id = "prj-bad"
monogram = "PRD"
category_glyph = "app"
display_name = "Project Bad"
root_path = "/tmp/prj-bad"
accent_token = "red"
%s = %d
`, tc.field, tc.value))
				if _, err := LoadDaemonConfig(path); !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("LoadDaemonConfig(%s=%d) err = %v, want ErrInvalidConfig", tc.field, tc.value, err)
				}
			})
		}
	})

	t.Run("plugin manifest clone deep copies round pointers", func(t *testing.T) {
		raw := rawPluginManifest{
			ID: "rounds-plugin",
			Projects: []ProjectConfig{
				{
					ID:                    "prj-clone",
					Monogram:              "PRC",
					CategoryGlyph:         "app",
					DisplayName:           "Project Clone",
					RootPath:              "/tmp/prj-clone",
					AccentToken:           "green",
					PlanSwarmReviewRounds: intPtr(0),
					ImplSwarmReviewRounds: intPtr(-1),
				},
				{
					ID:            "prj-clone-nil",
					Monogram:      "PRN",
					CategoryGlyph: "app",
					DisplayName:   "Project Clone Nil",
					RootPath:      "/tmp/prj-clone-nil",
					AccentToken:   "neutral",
				},
			},
		}
		manifest := raw.toPluginManifest()
		if len(manifest.Projects) != 2 {
			t.Fatalf("len(manifest.Projects) = %d, want 2", len(manifest.Projects))
		}
		cp := manifest.Projects[0]
		if cp.PlanSwarmReviewRounds == nil || *cp.PlanSwarmReviewRounds != 0 {
			t.Fatalf("cloned plan_swarm_review_rounds = %v, want 0", cp.PlanSwarmReviewRounds)
		}
		if cp.ImplSwarmReviewRounds == nil || *cp.ImplSwarmReviewRounds != -1 {
			t.Fatalf("cloned impl_swarm_review_rounds = %v, want -1", cp.ImplSwarmReviewRounds)
		}
		if cp.PlanSwarmReviewRounds == raw.Projects[0].PlanSwarmReviewRounds ||
			cp.ImplSwarmReviewRounds == raw.Projects[0].ImplSwarmReviewRounds {
			t.Fatal("clone reused source round pointers, want deep copies")
		}
		if manifest.Projects[1].PlanSwarmReviewRounds != nil || manifest.Projects[1].ImplSwarmReviewRounds != nil {
			t.Fatalf("cloned nil rounds = (%v, %v), want (nil, nil)",
				manifest.Projects[1].PlanSwarmReviewRounds, manifest.Projects[1].ImplSwarmReviewRounds)
		}

		*raw.Projects[0].PlanSwarmReviewRounds = 5
		*raw.Projects[0].ImplSwarmReviewRounds = 5
		if *manifest.Projects[0].PlanSwarmReviewRounds != 0 || *manifest.Projects[0].ImplSwarmReviewRounds != -1 {
			t.Fatalf("mutating source project rounds changed clone to (%d, %d), want (0, -1)",
				*manifest.Projects[0].PlanSwarmReviewRounds, *manifest.Projects[0].ImplSwarmReviewRounds)
		}
	})
}

func TestEffectiveAutoOffloadPatternsDefaultEmptyAndCustom(t *testing.T) {
	// nil slice falls back to canonical defaults and returns a detached clone.
	cfg := ExecutionConfig{}
	gotDefault := cfg.EffectiveAutoOffloadPatterns()
	if !slices.Equal(gotDefault, DefaultAutoOffloadPatterns()) {
		t.Fatalf("default EffectiveAutoOffloadPatterns = %v, want %v", gotDefault, DefaultAutoOffloadPatterns())
	}
	gotDefault[0] = "mutated"
	if !slices.Equal(cfg.EffectiveAutoOffloadPatterns(), DefaultAutoOffloadPatterns()) {
		t.Fatalf("EffectiveAutoOffloadPatterns leaked caller mutation: %v", cfg.EffectiveAutoOffloadPatterns())
	}

	// Explicit empty slice disables pattern matching instead of falling back to defaults.
	empty := ExecutionConfig{AutoOffloadPatterns: []string{}}
	if got := empty.EffectiveAutoOffloadPatterns(); len(got) != 0 {
		t.Fatalf("explicit empty EffectiveAutoOffloadPatterns = %v, want empty", got)
	}

	// Custom slice round-trips as a clone.
	custom := ExecutionConfig{AutoOffloadPatterns: []string{"make test", "bazel build"}}
	gotCustom := custom.EffectiveAutoOffloadPatterns()
	if !slices.Equal(gotCustom, []string{"make test", "bazel build"}) {
		t.Fatalf("custom EffectiveAutoOffloadPatterns = %v, want [make test bazel build]", gotCustom)
	}
	gotCustom[0] = "mutated"
	if !slices.Equal(custom.EffectiveAutoOffloadPatterns(), []string{"make test", "bazel build"}) {
		t.Fatalf("custom EffectiveAutoOffloadPatterns leaked caller mutation: %v", custom.EffectiveAutoOffloadPatterns())
	}

	dir := isolateXDGEnv(t)
	unset, err := LoadDaemonConfig(writeTempFile(t, dir, "unset-patterns.toml", ""))
	if err != nil {
		t.Fatalf("LoadDaemonConfig unset auto_offload_patterns: %v", err)
	}
	if unset.Execution.AutoOffloadPatterns != nil {
		t.Fatalf("unset auto_offload_patterns = %v, want nil", unset.Execution.AutoOffloadPatterns)
	}
	if !slices.Equal(unset.Execution.EffectiveAutoOffloadPatterns(), DefaultAutoOffloadPatterns()) {
		t.Fatalf("unset EffectiveAutoOffloadPatterns = %v, want defaults", unset.Execution.EffectiveAutoOffloadPatterns())
	}

	emptyLoaded, err := LoadDaemonConfig(writeTempFile(t, dir, "empty-patterns.toml", "[execution]\nauto_offload_patterns = []\n"))
	if err != nil {
		t.Fatalf("LoadDaemonConfig empty auto_offload_patterns: %v", err)
	}
	if emptyLoaded.Execution.AutoOffloadPatterns == nil {
		t.Fatalf("explicit empty auto_offload_patterns loaded nil, want non-nil empty")
	}
	if got := emptyLoaded.Execution.EffectiveAutoOffloadPatterns(); len(got) != 0 {
		t.Fatalf("explicit empty EffectiveAutoOffloadPatterns = %v, want empty", got)
	}

	customLoaded, err := LoadDaemonConfig(writeTempFile(t, dir, "custom-patterns.toml",
		"[execution]\nauto_offload_patterns = [\"make test\", \"bazel build\"]\n"))
	if err != nil {
		t.Fatalf("LoadDaemonConfig custom auto_offload_patterns: %v", err)
	}
	if !slices.Equal(customLoaded.Execution.EffectiveAutoOffloadPatterns(), []string{"make test", "bazel build"}) {
		t.Fatalf("custom EffectiveAutoOffloadPatterns = %v, want [make test bazel build]", customLoaded.Execution.EffectiveAutoOffloadPatterns())
	}
}

func TestMatchAutoOffloadCommandCases(t *testing.T) {
	patterns := DefaultAutoOffloadPatterns()
	positives := []string{
		"nix flake check -L",
		"CGO_ENABLED=1 go test ./...",
		"nix shell nixpkgs#go -c go test ./...",
		"test -z \"$(gofmt -l .)\" && nix flake check",
		"cd sub && go test ./internal/config/...",
		"env FOO=bar go test ./...",
		"  go test ./...  ",
		"GO TEST ./...",
		"echo hi; cargo test",
		"echo hi || cargo build",
		"echo hi | gradle build",
		"echo hi\nnix build",
		"echo \"ok\" && nix flake check -L",
		"gofmt -l . && CGO_ENABLED=1 go test ./...",
	}
	for _, cmd := range positives {
		if !MatchAutoOffloadCommand(cmd, patterns) {
			t.Fatalf("MatchAutoOffloadCommand(%q, defaults) = false, want true", cmd)
		}
	}
	negatives := []string{
		"git commit -m \"go test\"",
		"gofmt -l .",
		"echo hello",
		"go testing ./...",
		"",
		"   ",
		"git status && echo done",
		"echo \"foo; go test\"",
		"git commit -m 'fix && nix flake check'",
		"echo foo\\; go test",
	}
	for _, cmd := range negatives {
		if MatchAutoOffloadCommand(cmd, patterns) {
			t.Fatalf("MatchAutoOffloadCommand(%q, defaults) = true, want false", cmd)
		}
	}

	// Empty, nil, or blank-only pattern lists never match.
	for _, pats := range [][]string{nil, {}, {"", "   "}} {
		if MatchAutoOffloadCommand("go test ./...", pats) {
			t.Fatalf("MatchAutoOffloadCommand with patterns %v = true, want false", pats)
		}
	}

	// Custom patterns match on token boundaries and normalize whitespace/case.
	custom := []string{"make test"}
	customPositives := []string{"make test", "make test ./pkg", "cd x && make test"}
	for _, cmd := range customPositives {
		if !MatchAutoOffloadCommand(cmd, custom) {
			t.Fatalf("MatchAutoOffloadCommand(%q, %v) = false, want true", cmd, custom)
		}
	}
	customNegatives := []string{"make testing", "make test-unit", "echo make test"}
	for _, cmd := range customNegatives {
		if MatchAutoOffloadCommand(cmd, custom) {
			t.Fatalf("MatchAutoOffloadCommand(%q, %v) = true, want false", cmd, custom)
		}
	}
	if !MatchAutoOffloadCommand("go test ./...", []string{"  GO   TEST "}) {
		t.Fatalf("MatchAutoOffloadCommand did not normalize whitespace/case in pattern")
	}
}

func TestShipAndScheduledJobTimeoutDefaultsAndValidation(t *testing.T) {
	dir := isolateXDGEnv(t)

	// Defaults: command and scheduled job timeouts load as 0.
	defCfg, err := LoadDaemonConfig(writeTempFile(t, dir, "min-timeouts.toml", ""))
	if err != nil {
		t.Fatalf("LoadDaemonConfig minimal: %v", err)
	}
	if defCfg.Ship.CommandTimeoutS != 0 {
		t.Fatalf("default Ship.CommandTimeoutS = %d, want 0", defCfg.Ship.CommandTimeoutS)
	}
	jobDefaultTOML := "[[scheduled_jobs]]\nid = \"job-default\"\nkind = \"script\"\nschedule = \"*/5 * * * *\"\ncommand = [\"true\"]\n"
	defJobCfg, err := LoadDaemonConfig(writeTempFile(t, dir, "job-default-timeout.toml", jobDefaultTOML))
	if err != nil {
		t.Fatalf("LoadDaemonConfig default job timeout: %v", err)
	}
	if len(defJobCfg.ScheduledJobs) != 1 || defJobCfg.ScheduledJobs[0].TimeoutS != 0 {
		t.Fatalf("default scheduled job timeouts = %+v, want single job with TimeoutS 0", defJobCfg.ScheduledJobs)
	}

	// Positive values load and validate.
	positiveTOML := "[ship]\ncommand_timeout_s = 60\n\n[[scheduled_jobs]]\nid = \"job-positive\"\nkind = \"script\"\nschedule = \"*/5 * * * *\"\ncommand = [\"true\"]\ntimeout_s = 30\n"
	posCfg, err := LoadDaemonConfig(writeTempFile(t, dir, "job-positive-timeout.toml", positiveTOML))
	if err != nil {
		t.Fatalf("LoadDaemonConfig positive timeouts: %v", err)
	}
	if posCfg.Ship.CommandTimeoutS != 60 || len(posCfg.ScheduledJobs) != 1 || posCfg.ScheduledJobs[0].TimeoutS != 30 {
		t.Fatalf("positive timeouts = ship %d jobs %+v, want ship 60 and job TimeoutS 30", posCfg.Ship.CommandTimeoutS, posCfg.ScheduledJobs)
	}

	// Boundary: 0 and 1 are both accepted for ship and scheduled job timeouts.
	for _, valid := range []int{0, 1} {
		dc, _, _ := minimalValidBundle(t)
		dc.Ship.CommandTimeoutS = valid
		dc.ScheduledJobs = []ScheduledJobConfig{
			{ID: "job-boundary", Kind: "script", Schedule: "*/5 * * * *", Command: []string{"true"}, TimeoutS: valid},
		}
		if err := ValidateDaemonConfig(&dc); err != nil {
			t.Fatalf("timeout=%d err = %v, want nil", valid, err)
		}
	}

	// Negative values are rejected with a timeout_s-specific error.
	for _, tc := range []struct {
		name   string
		mutate func(*DaemonConfig)
	}{
		{"ship", func(dc *DaemonConfig) { dc.Ship.CommandTimeoutS = -1 }},
		{"scheduled_job", func(dc *DaemonConfig) {
			dc.ScheduledJobs = []ScheduledJobConfig{
				{ID: "job-negative", Kind: "script", Schedule: "*/5 * * * *", Command: []string{"true"}, TimeoutS: -1},
			}
		}},
	} {
		dc, _, _ := minimalValidBundle(t)
		tc.mutate(&dc)
		err := ValidateDaemonConfig(&dc)
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("%s timeout=-1 err = %v, want ErrInvalidConfig", tc.name, err)
		}
		if !strings.Contains(err.Error(), "timeout_s") {
			t.Fatalf("%s timeout=-1 err = %q, want timeout_s mention", tc.name, err.Error())
		}
	}

	// Strict TOML loading also rejects negative values.
	badShipPath := writeTempFile(t, dir, "bad-ship-timeout.toml", "[ship]\ncommand_timeout_s = -1\n")
	if _, err := LoadDaemonConfig(badShipPath); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "command_timeout_s") {
		t.Fatalf("LoadDaemonConfig ship.command_timeout_s=-1 err = %v, want ErrInvalidConfig mentioning command_timeout_s", err)
	}
	badJobPath := writeTempFile(t, dir, "bad-job-timeout.toml",
		"[[scheduled_jobs]]\nid = \"job-bad\"\nkind = \"script\"\nschedule = \"*/5 * * * *\"\ncommand = [\"true\"]\ntimeout_s = -1\n")
	if _, err := LoadDaemonConfig(badJobPath); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "timeout_s") {
		t.Fatalf("LoadDaemonConfig scheduled job timeout_s=-1 err = %v, want ErrInvalidConfig mentioning timeout_s", err)
	}
}
