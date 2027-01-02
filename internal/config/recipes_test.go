package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestLoadAndMaterializeRecipePositive(t *testing.T) {
	dir := t.TempDir()
	recipePath := writeTempFile(t, dir, "feature-flow.toml", `
name = "feature-flow_01"
description = "Standard multi-wave implementation recipe"
plan_swarm_preset = "plan"
max_peer_round_trips = 2
required_macros = ["gate:lint", "inspect_file"]
required_gates = ["unit", "lint.fast"]

[params.target]
description = "Go package path"
required = true
pattern = '^\./[a-z0-9/_.-]+$'

[params.focus]
description = "Optional area label"
default = "core"
pattern = '^[a-z0-9_-]+$'

[[nodes]]
id = "w3-verify"
title = "Verify {{focus}} tests"
kind = "exec"
argv = ["go", "test", "-count=1", "{{target}}"]
depends_on = ["w2-select"]
backend = "offload"
lock_class = "heavy"

[[nodes]]
id = "w2-select"
title = "Select {{focus}} candidate"
kind = "select"
prompt_spec = "Compare {{focus}} candidates for {{target}}."
depends_on = ["w1-b", "w1-a"]

[[nodes]]
id = "w1-b"
title = "Draft {{focus}} B"
kind = "agent"
prompt_spec = "Implement B in {{target}} with JSON {\"ok\": {\"v\": 1}}."
depends_on = ["w0-prep"]
engine = "primary"
model = "generic-model"
effort = "high"

[[nodes]]
id = "w1-a"
title = "Draft {{focus}} A"
kind = "agent"
prompt_spec = "Implement A in {{target}}."
depends_on = ["w0-prep"]
backend = "default"
lock_class = "device:usb-01"

[[nodes]]
id = "w0-prep"
title = "Static precheck"
kind = "exec"
prompt_spec = "git status --short"
backend = "local"
lock_class = "light"

[[edges]]
from = "w0-prep"
to = "w3-verify"
`)

	rc, err := LoadRecipeFile(recipePath)
	if err != nil {
		t.Fatalf("LoadRecipeFile valid: %v", err)
	}
	if rc.Name != "feature-flow_01" || rc.SourcePath != recipePath {
		t.Fatalf("loaded recipe identity mismatch: name=%q source=%q", rc.Name, rc.SourcePath)
	}
	if rc.PlanSwarmPreset != "plan" || rc.MaxPeerRoundTrips != 2 {
		t.Fatalf("preset/roundtrips mismatch: %q / %d", rc.PlanSwarmPreset, rc.MaxPeerRoundTrips)
	}
	if !slices.Equal(rc.RequiredMacros, []string{"gate:lint", "inspect_file"}) {
		t.Fatalf("RequiredMacros = %v", rc.RequiredMacros)
	}
	if !slices.Equal(rc.RequiredGates, []string{"unit", "lint.fast"}) {
		t.Fatalf("RequiredGates = %v", rc.RequiredGates)
	}

	plan, err := MaterializeRecipe(rc, map[string]string{
		"target": "./internal/config",
	})
	if err != nil {
		t.Fatalf("MaterializeRecipe valid: %v", err)
	}
	if plan.RecipeName != "feature-flow_01" || plan.PlanSwarmPreset != "plan" || plan.MaxPeerRoundTrips != 2 {
		t.Fatalf("plan header mismatch: %+v", plan)
	}
	if plan.ResolvedParams["target"] != "./internal/config" || plan.ResolvedParams["focus"] != "core" {
		t.Fatalf("ResolvedParams = %v", plan.ResolvedParams)
	}
	if len(plan.Waves) != 4 {
		t.Fatalf("wave count = %d, want 4", len(plan.Waves))
	}
	// Wave 0: w0-prep
	if len(plan.Waves[0]) != 1 || plan.Waves[0][0].ID != "w0-prep" || plan.Waves[0][0].PromptSpec != "git status --short" {
		t.Fatalf("wave 0 mismatch: %+v", plan.Waves[0])
	}
	// Wave 1: w1-a, w1-b sorted deterministically by ID
	if len(plan.Waves[1]) != 2 || plan.Waves[1][0].ID != "w1-a" || plan.Waves[1][1].ID != "w1-b" {
		t.Fatalf("wave 1 order mismatch: %+v", plan.Waves[1])
	}
	if plan.Waves[1][0].Title != "Draft core A" || plan.Waves[1][0].PromptSpec != "Implement A in ./internal/config." {
		t.Fatalf("wave 1[0] substitution mismatch: %+v", plan.Waves[1][0])
	}
	if plan.Waves[1][1].PromptSpec != `Implement B in ./internal/config with JSON {"ok": {"v": 1}}.` {
		t.Fatalf("wave 1[1] prompt mismatch: %q", plan.Waves[1][1].PromptSpec)
	}
	// Wave 2: w2-select
	if len(plan.Waves[2]) != 1 || plan.Waves[2][0].ID != "w2-select" ||
		plan.Waves[2][0].PromptSpec != "Compare core candidates for ./internal/config." {
		t.Fatalf("wave 2 mismatch: %+v", plan.Waves[2])
	}
	// Wave 3: w3-verify (uneven path w0-prep->w3-verify must still land in wave 3 after w2-select)
	if len(plan.Waves[3]) != 1 || plan.Waves[3][0].ID != "w3-verify" ||
		!slices.Equal(plan.Waves[3][0].Argv, []string{"go", "test", "-count=1", "./internal/config"}) {
		t.Fatalf("wave 3 mismatch: %+v", plan.Waves[3])
	}

	wantEdges := []RecipeEdgeSpec{
		{From: "w0-prep", To: "w1-a"},
		{From: "w0-prep", To: "w1-b"},
		{From: "w0-prep", To: "w3-verify"},
		{From: "w1-a", To: "w2-select"},
		{From: "w1-b", To: "w2-select"},
		{From: "w2-select", To: "w3-verify"},
	}
	if !slices.Equal(plan.Edges, wantEdges) {
		t.Fatalf("plan.Edges = %+v, want %+v", plan.Edges, wantEdges)
	}

	// Verify JSON serialization is deterministic and does not mutate original RecipeConfig.
	if rc.Nodes[0].Title != "Verify {{focus}} tests" {
		t.Fatalf("MaterializeRecipe mutated input rc.Nodes[0].Title = %q", rc.Nodes[0].Title)
	}
	jsonA, err := json.Marshal(plan)
	if err != nil {
		t.Fatalf("json.Marshal(plan): %v", err)
	}
	plan2, err := MaterializeRecipe(rc, map[string]string{"target": "./internal/config"})
	if err != nil {
		t.Fatalf("MaterializeRecipe second call: %v", err)
	}
	jsonB, err := json.Marshal(plan2)
	if err != nil {
		t.Fatalf("json.Marshal(plan2): %v", err)
	}
	if string(jsonA) != string(jsonB) {
		t.Fatalf("non-deterministic JSON plan output:\nA=%s\nB=%s", jsonA, jsonB)
	}
}

func TestLoadRecipesDirBehavior(t *testing.T) {
	// Missing dir returns (nil, nil).
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	got, err := LoadRecipesDir(missing)
	if err != nil || got != nil {
		t.Fatalf("LoadRecipesDir(missing) = (%v, %v), want (nil, nil)", got, err)
	}

	// Populated dir loads *.toml in sorted order, skipping subdirs and non-toml files.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "subdir.toml"), 0o700); err != nil {
		t.Fatalf("mkdir subdir.toml: %v", err)
	}
	writeTempFile(t, dir, "README.md", "ignored\n")
	writeTempFile(t, dir, "b-second.toml", `
name = "recipe-b"
[[nodes]]
id = "n1"
title = "Run B"
kind = "agent"
prompt_spec = "Do B"
`)
	writeTempFile(t, dir, "a-first.toml", `
name = "recipe-a"
[[nodes]]
id = "n1"
title = "Run A"
kind = "agent"
prompt_spec = "Do A"
`)

	list, err := LoadRecipesDir(dir)
	if err != nil {
		t.Fatalf("LoadRecipesDir valid: %v", err)
	}
	if len(list) != 2 || list[0].Name != "recipe-a" || list[1].Name != "recipe-b" {
		t.Fatalf("LoadRecipesDir order/names = %+v", list)
	}

	// Duplicate recipe names across distinct files are rejected fail-closed.
	writeTempFile(t, dir, "c-dup.toml", `
name = "recipe-a"
[[nodes]]
id = "n1"
title = "Dup"
kind = "agent"
prompt_spec = "Dup"
`)
	if _, err := LoadRecipesDir(dir); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "duplicate recipe name") {
		t.Fatalf("duplicate recipe err = %v, want ErrInvalidConfig(duplicate recipe name)", err)
	}

	// Symlink *.toml inside dir is rejected fail-closed via ReadFileNoFollow.
	symDir := t.TempDir()
	realFile := writeTempFile(t, t.TempDir(), "real.toml", `
name = "real"
[[nodes]]
id = "n1"
title = "Real"
kind = "agent"
prompt_spec = "Do real"
`)
	if err := os.Symlink(realFile, filepath.Join(symDir, "linked.toml")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := LoadRecipesDir(symDir); err == nil {
		t.Fatal("LoadRecipesDir accepted symlink *.toml, want error")
	}
}

func TestLoadRecipeFileSecurity(t *testing.T) {
	dir := t.TempDir()
	validBody := `
name = "safe-recipe"
[[nodes]]
id = "n1"
title = "Step 1"
kind = "agent"
prompt_spec = "Inspect code"
`
	realPath := writeTempFile(t, dir, "real.toml", validBody)

	t.Run("symlink rejected", func(t *testing.T) {
		linkPath := filepath.Join(dir, "link.toml")
		if err := os.Symlink(realPath, linkPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := LoadRecipeFile(linkPath); err == nil {
			t.Fatal("LoadRecipeFile(symlink) succeeded, want error")
		}
	})

	t.Run("fifo rejected without blocking", func(t *testing.T) {
		fifoPath := filepath.Join(dir, "pipe.toml")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		if _, err := LoadRecipeFile(fifoPath); err == nil {
			t.Fatal("LoadRecipeFile(fifo) succeeded, want error")
		}
	})

	t.Run("directory rejected", func(t *testing.T) {
		if _, err := LoadRecipeFile(dir); err == nil {
			t.Fatal("LoadRecipeFile(dir) succeeded, want error")
		}
	})

	t.Run("file size 1MiB boundary", func(t *testing.T) {
		prefix := "name = \"exact-size\"\n[[nodes]]\nid = \"n1\"\ntitle = \"T\"\nkind = \"agent\"\nprompt_spec = \"ok\"\n# "
		exactPad := int(MaxRecipeFileBytes) - len(prefix)
		if exactPad < 0 {
			t.Fatalf("unexpected prefix length %d", len(prefix))
		}
		exactPath := writeTempFile(t, dir, "exact-1mib.toml", prefix+strings.Repeat("a", exactPad))
		if _, err := LoadRecipeFile(exactPath); err != nil {
			t.Fatalf("LoadRecipeFile(exact 1MiB) err = %v, want nil", err)
		}
		overPath := writeTempFile(t, dir, "over-1mib.toml", prefix+strings.Repeat("a", exactPad+1))
		if _, err := LoadRecipeFile(overPath); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("LoadRecipeFile(1MiB+1) err = %v, want ErrInvalidConfig", err)
		}
	})

	t.Run("invalid UTF-8 rejected fail-closed", func(t *testing.T) {
		badUTF8 := filepath.Join(dir, "bad-utf8.toml")
		raw := append([]byte(validBody), 0xff, 0xfe)
		if err := os.WriteFile(badUTF8, raw, 0o600); err != nil {
			t.Fatalf("write bad-utf8: %v", err)
		}
		_, err := LoadRecipeFile(badUTF8)
		if !errors.Is(err, ErrRecipeInvalidUnicode) || !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("invalid UTF-8 err = %v, want ErrRecipeInvalidUnicode + ErrInvalidConfig", err)
		}
	})

	t.Run("invisible Unicode raw and TOML-escaped rejected fail-closed", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{"raw zero-width space", "name = \"zwsp\"\n[[nodes]]\nid = \"n1\"\ntitle = \"T\"\nkind = \"agent\"\nprompt_spec = \"hi\u200Bthere\"\n"},
			{"raw bidi RLO", "name = \"bidi\"\n[[nodes]]\nid = \"n1\"\ntitle = \"T\"\nkind = \"agent\"\nprompt_spec = \"hi\u202Ethere\"\n"},
			{"raw unicode tag", "name = \"tag\"\n[[nodes]]\nid = \"n1\"\ntitle = \"T\"\nkind = \"agent\"\nprompt_spec = \"hi\U000E0041there\"\n"},
			{"raw C0 control bell", "name = \"ctrl\"\n[[nodes]]\nid = \"n1\"\ntitle = \"T\"\nkind = \"agent\"\nprompt_spec = \"hi\x07there\"\n"},
			{"TOML escaped zero-width", "name = \"esc-zwsp\"\n[[nodes]]\nid = \"n1\"\ntitle = \"T\"\nkind = \"agent\"\nprompt_spec = \"hi\\u200Bthere\"\n"},
			{"TOML escaped bidi RLO", "name = \"esc-bidi\"\n[[nodes]]\nid = \"n1\"\ntitle = \"T\"\nkind = \"agent\"\nprompt_spec = \"hi\\u202Ethere\"\n"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := writeTempFile(t, dir, strings.ReplaceAll(tc.name, " ", "_")+".toml", tc.body)
				_, err := LoadRecipeFile(p)
				if !errors.Is(err, ErrRecipeInvalidUnicode) || !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("%s err = %v, want ErrRecipeInvalidUnicode + ErrInvalidConfig", tc.name, err)
				}
			})
		}
	})

	t.Run("strict unknown TOML keys rejected", func(t *testing.T) {
		cases := []struct {
			name    string
			body    string
			wantKey string
		}{
			{
				name:    "top-level typo",
				body:    "name = \"typo\"\nplan_swarm = \"plan\"\n[[nodes]]\nid = \"n1\"\ntitle = \"T\"\nkind = \"agent\"\nprompt_spec = \"ok\"\n",
				wantKey: "plan_swarm",
			},
			{
				name:    "param typo",
				body:    "name = \"typo-p\"\n[params.p]\nregex = \".*\"\n[[nodes]]\nid = \"n1\"\ntitle = \"T\"\nkind = \"agent\"\nprompt_spec = \"ok\"\n",
				wantKey: "params.p.regex",
			},
			{
				name:    "node typo",
				body:    "name = \"typo-n\"\n[[nodes]]\nid = \"n1\"\ntitle = \"T\"\nkind = \"agent\"\nprompt_spec = \"ok\"\ncommand = \"echo\"\n",
				wantKey: "nodes.command",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := writeTempFile(t, dir, strings.ReplaceAll(tc.name, " ", "_")+".toml", tc.body)
				_, err := LoadRecipeFile(p)
				if !errors.Is(err, ErrUnknownTOMLKeys) || !strings.Contains(err.Error(), tc.wantKey) {
					t.Fatalf("%s err = %v, want ErrUnknownTOMLKeys mentioning %q", tc.name, err, tc.wantKey)
				}
			})
		}
	})
}

func minimalValidRecipe() *RecipeConfig {
	return &RecipeConfig{
		Name: "valid-recipe",
		Nodes: []RecipeNodeSpec{
			{ID: "n1", Title: "Run step", Kind: "agent", PromptSpec: "Do work"},
		},
	}
}

func TestValidateRecipeBoundariesAndNegatives(t *testing.T) {
	t.Run("nil recipe rejected", func(t *testing.T) {
		if err := ValidateRecipe(nil); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("ValidateRecipe(nil) = %v, want ErrInvalidConfig", err)
		}
		if _, err := PlanRecipeWaves(nil); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("PlanRecipeWaves(nil) = %v, want ErrInvalidConfig", err)
		}
	})

	t.Run("recipe name allowlist boundaries", func(t *testing.T) {
		for _, okName := range []string{"a", "0", "a-b_1", "a" + strings.Repeat("b", 63)} {
			rc := minimalValidRecipe()
			rc.Name = okName
			if err := ValidateRecipe(rc); err != nil {
				t.Fatalf("valid name %q rejected: %v", okName, err)
			}
		}
		badNames := []string{
			"",
			"a" + strings.Repeat("b", 64),
			"Upper",
			"../escape",
			"a..b",
			"a/b",
			`a\b`,
			"a b",
			"-lead",
			"_lead",
		}
		for _, bad := range badNames {
			rc := minimalValidRecipe()
			rc.Name = bad
			if err := ValidateRecipe(rc); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("bad name %q err = %v, want ErrInvalidConfig", bad, err)
			}
		}
	})

	t.Run("preset roundtrips macros gates", func(t *testing.T) {
		for _, preset := range []string{"", "plan", "explore", "review", "final_review"} {
			rc := minimalValidRecipe()
			rc.PlanSwarmPreset = preset
			if err := ValidateRecipe(rc); err != nil {
				t.Fatalf("valid preset %q rejected: %v", preset, err)
			}
		}
		rc := minimalValidRecipe()
		rc.PlanSwarmPreset = "PLAN"
		if err := ValidateRecipe(rc); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("invalid preset err = %v", err)
		}
		for _, validRT := range []int{0, 1, MaxRecipePeerRoundTrips} {
			rc = minimalValidRecipe()
			rc.MaxPeerRoundTrips = validRT
			if err := ValidateRecipe(rc); err != nil {
				t.Fatalf("valid max_peer_round_trips=%d rejected: %v", validRT, err)
			}
		}
		for _, badRT := range []int{-1, MaxRecipePeerRoundTrips + 1} {
			rc = minimalValidRecipe()
			rc.MaxPeerRoundTrips = badRT
			if err := ValidateRecipe(rc); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("invalid max_peer_round_trips=%d err = %v, want ErrInvalidConfig", badRT, err)
			}
		}
		for _, badRef := range []string{"", "../evil", "a/b", "a;id", "bad name"} {
			rc = minimalValidRecipe()
			rc.RequiredMacros = []string{badRef}
			if err := ValidateRecipe(rc); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("bad macro %q err = %v", badRef, err)
			}
			rc = minimalValidRecipe()
			rc.RequiredGates = []string{badRef}
			if err := ValidateRecipe(rc); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("bad gate %q err = %v", badRef, err)
			}
		}
		rc = minimalValidRecipe()
		rc.RequiredGates = []string{"unit", "unit"}
		if err := ValidateRecipe(rc); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("duplicate gate err = %v", err)
		}
	})

	t.Run("params count pattern and default bounds", func(t *testing.T) {
		rc := minimalValidRecipe()
		rc.Params = make(map[string]RecipeParamSpec, MaxRecipeParams)
		for i := 0; i < MaxRecipeParams; i++ {
			rc.Params[fmt.Sprintf("p%02d", i)] = RecipeParamSpec{Default: "ok"}
		}
		if err := ValidateRecipe(rc); err != nil {
			t.Fatalf("32 params rejected: %v", err)
		}
		rc.Params["p33"] = RecipeParamSpec{Default: "ok"}
		if err := ValidateRecipe(rc); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("33 params err = %v, want ErrInvalidConfig", err)
		}

		// Pattern 256 bytes valid, 257 rejected, malformed regex rejected, default mismatch rejected.
		rc = minimalValidRecipe()
		rc.Params = map[string]RecipeParamSpec{"p": {Pattern: strings.Repeat("a", MaxRecipeParamPatternBytes)}}
		if err := ValidateRecipe(rc); err != nil {
			t.Fatalf("256-byte pattern rejected: %v", err)
		}
		rc.Params["p"] = RecipeParamSpec{Pattern: strings.Repeat("a", MaxRecipeParamPatternBytes+1)}
		if err := ValidateRecipe(rc); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("257-byte pattern err = %v", err)
		}
		rc.Params["p"] = RecipeParamSpec{Pattern: "[unclosed"}
		if err := ValidateRecipe(rc); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("invalid regex err = %v", err)
		}
		rc.Params["p"] = RecipeParamSpec{Pattern: "^[0-9]+$", Default: "abc"}
		if err := ValidateRecipe(rc); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("default mismatching pattern err = %v", err)
		}
		rc.Params["p"] = RecipeParamSpec{Default: strings.Repeat("x", MaxRecipeParamValueBytes)}
		if err := ValidateRecipe(rc); err != nil {
			t.Fatalf("4096-byte default rejected: %v", err)
		}
		rc.Params["p"] = RecipeParamSpec{Default: strings.Repeat("x", MaxRecipeParamValueBytes+1)}
		if err := ValidateRecipe(rc); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("4097-byte default err = %v", err)
		}
	})

	t.Run("node count bounds and node field validation", func(t *testing.T) {
		rc := &RecipeConfig{Name: "empty-nodes"}
		if err := ValidateRecipe(rc); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("0 nodes err = %v, want ErrInvalidConfig", err)
		}
		rc64 := &RecipeConfig{Name: "max-nodes", Nodes: make([]RecipeNodeSpec, MaxRecipeNodes)}
		for i := range rc64.Nodes {
			rc64.Nodes[i] = RecipeNodeSpec{ID: fmt.Sprintf("n%02d", i), Title: "T", Kind: "agent", PromptSpec: "ok"}
		}
		if err := ValidateRecipe(rc64); err != nil {
			t.Fatalf("64 nodes rejected: %v", err)
		}
		rc64.Nodes = append(rc64.Nodes, RecipeNodeSpec{ID: "n65", Title: "T", Kind: "agent", PromptSpec: "ok"})
		if err := ValidateRecipe(rc64); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("65 nodes err = %v, want ErrInvalidConfig", err)
		}

		badNodes := []struct {
			name  string
			nodes []RecipeNodeSpec
		}{
			{"duplicate id", []RecipeNodeSpec{{ID: "a", Title: "A", Kind: "agent", PromptSpec: "x"}, {ID: "a", Title: "B", Kind: "agent", PromptSpec: "y"}}},
			{"unsafe id traversal", []RecipeNodeSpec{{ID: "../a", Title: "A", Kind: "agent", PromptSpec: "x"}}},
			{"empty title", []RecipeNodeSpec{{ID: "a", Title: "  ", Kind: "agent", PromptSpec: "x"}}},
			{"invalid kind", []RecipeNodeSpec{{ID: "a", Title: "A", Kind: "shell", PromptSpec: "x"}}},
			{"invalid backend", []RecipeNodeSpec{{ID: "a", Title: "A", Kind: "agent", PromptSpec: "x", Backend: "cloud"}}},
			{"invalid lock_class", []RecipeNodeSpec{{ID: "a", Title: "A", Kind: "agent", PromptSpec: "x", LockClass: "device:"}}},
			{"invalid lock_class traversal", []RecipeNodeSpec{{ID: "a", Title: "A", Kind: "agent", PromptSpec: "x", LockClass: "device:../x"}}},
			{"invalid effort", []RecipeNodeSpec{{ID: "a", Title: "A", Kind: "agent", PromptSpec: "x", Effort: "ultra"}}},
			{"agent empty prompt", []RecipeNodeSpec{{ID: "a", Title: "A", Kind: "agent"}}},
			{"agent with argv", []RecipeNodeSpec{{ID: "a", Title: "A", Kind: "agent", PromptSpec: "x", Argv: []string{"echo"}}}},
			{"select with argv", []RecipeNodeSpec{{ID: "a", Title: "A", Kind: "select", Argv: []string{"echo"}}}},
			{"exec neither prompt nor argv", []RecipeNodeSpec{{ID: "a", Title: "A", Kind: "exec"}}},
			{"exec both prompt and argv", []RecipeNodeSpec{{ID: "a", Title: "A", Kind: "exec", PromptSpec: "echo ok", Argv: []string{"echo", "ok"}}}},
			{"exec empty argv0", []RecipeNodeSpec{{ID: "a", Title: "A", Kind: "exec", Argv: []string{" ", "arg"}}}},
			{"unknown depends_on", []RecipeNodeSpec{{ID: "a", Title: "A", Kind: "agent", PromptSpec: "x", DependsOn: []string{"missing"}}}},
		}
		for _, tc := range badNodes {
			t.Run(tc.name, func(t *testing.T) {
				bad := &RecipeConfig{Name: "bad", Nodes: tc.nodes}
				if err := ValidateRecipe(bad); !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("%s err = %v, want ErrInvalidConfig", tc.name, err)
				}
			})
		}
	})

	t.Run("DAG cycles and unknown edge endpoints", func(t *testing.T) {
		cycleCases := []struct {
			name  string
			nodes []RecipeNodeSpec
			edges []RecipeEdgeSpec
		}{
			{
				name:  "self-loop via depends_on",
				nodes: []RecipeNodeSpec{{ID: "a", Title: "A", Kind: "agent", PromptSpec: "x", DependsOn: []string{"a"}}},
			},
			{
				name:  "self-loop via edges",
				nodes: []RecipeNodeSpec{{ID: "a", Title: "A", Kind: "agent", PromptSpec: "x"}},
				edges: []RecipeEdgeSpec{{From: "a", To: "a"}},
			},
			{
				name: "2-node cycle",
				nodes: []RecipeNodeSpec{
					{ID: "a", Title: "A", Kind: "agent", PromptSpec: "x", DependsOn: []string{"b"}},
					{ID: "b", Title: "B", Kind: "agent", PromptSpec: "y", DependsOn: []string{"a"}},
				},
			},
			{
				name: "3-node mixed depends_on and edges cycle with valid root",
				nodes: []RecipeNodeSpec{
					{ID: "root", Title: "Root", Kind: "agent", PromptSpec: "r"},
					{ID: "a", Title: "A", Kind: "agent", PromptSpec: "a", DependsOn: []string{"root", "c"}},
					{ID: "b", Title: "B", Kind: "agent", PromptSpec: "b", DependsOn: []string{"a"}},
					{ID: "c", Title: "C", Kind: "agent", PromptSpec: "c"},
				},
				edges: []RecipeEdgeSpec{{From: "b", To: "c"}},
			},
		}
		for _, tc := range cycleCases {
			t.Run(tc.name, func(t *testing.T) {
				rc := &RecipeConfig{Name: "cyclic", Nodes: tc.nodes, Edges: tc.edges}
				err := ValidateRecipe(rc)
				if !errors.Is(err, ErrRecipeCycle) || !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("%s err = %v, want ErrRecipeCycle + ErrInvalidConfig", tc.name, err)
				}
			})
		}

		unknownEdge := minimalValidRecipe()
		unknownEdge.Edges = []RecipeEdgeSpec{{From: "n1", To: "ghost"}}
		if err := ValidateRecipe(unknownEdge); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("unknown edge target err = %v, want ErrInvalidConfig", err)
		}
	})
}

func TestRecipeExecShellParamInjectionRejected(t *testing.T) {
	// Reject {{...}} or unclosed {{ inside kind="exec" prompt_spec.
	for _, badCmd := range []string{"go test {{pkg}}", "go test {{ pkg }}", "echo {{unclosed"} {
		rc := &RecipeConfig{
			Name:   "exec-shell-param",
			Params: map[string]RecipeParamSpec{"pkg": {Default: "./..."}},
			Nodes: []RecipeNodeSpec{
				{ID: "run", Title: "Run tests", Kind: "exec", PromptSpec: badCmd},
			},
		}
		err := ValidateRecipe(rc)
		if !errors.Is(err, ErrRecipeExecShellParam) || !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("exec prompt_spec=%q err = %v, want ErrRecipeExecShellParam + ErrInvalidConfig", badCmd, err)
		}
		if _, merr := MaterializeRecipe(rc, map[string]string{"pkg": "./..."}); !errors.Is(merr, ErrRecipeExecShellParam) {
			t.Fatalf("MaterializeRecipe exec prompt_spec=%q err = %v, want ErrRecipeExecShellParam", badCmd, merr)
		}
	}

	// Positive control: exec argv[] safely preserves shell metacharacters as discrete tokens.
	rcArgv := &RecipeConfig{
		Name:   "exec-argv-safe",
		Params: map[string]RecipeParamSpec{"pkg": {Required: true}},
		Nodes: []RecipeNodeSpec{
			{ID: "run", Title: "Test {{pkg}}", Kind: "exec", Argv: []string{"go", "test", "{{pkg}}"}},
		},
	}
	plan, err := MaterializeRecipe(rcArgv, map[string]string{"pkg": "./...; rm -rf / && $(id)"})
	if err != nil {
		t.Fatalf("MaterializeRecipe argv safe: %v", err)
	}
	gotArgv := plan.Waves[0][0].Argv
	wantArgv := []string{"go", "test", "./...; rm -rf / && $(id)"}
	if !slices.Equal(gotArgv, wantArgv) || plan.Waves[0][0].PromptSpec != "" {
		t.Fatalf("argv=%q prompt=%q, want argv=%q prompt=\"\"", gotArgv, plan.Waves[0][0].PromptSpec, wantArgv)
	}
}

func TestMaterializeRecipeSubstitutionAndOverrides(t *testing.T) {
	t.Run("single-pass non-recursive substitution", func(t *testing.T) {
		rc := &RecipeConfig{
			Name: "non-recursive",
			Params: map[string]RecipeParamSpec{
				"a": {Required: true},
				"b": {Default: "REAL_VALUE"},
			},
			Nodes: []RecipeNodeSpec{
				{
					ID:         "n1",
					Title:      "Title {{a}} / {{b}}",
					Kind:       "agent",
					PromptSpec: "First={{a}} Second={{b}}",
				},
				{
					ID:        "n2",
					Title:     "Exec {{a}}",
					Kind:      "exec",
					Argv:      []string{"printf", "%s", "{{a}}", "{{b}}"},
					DependsOn: []string{"n1"},
				},
			},
		}
		// Override a with "{{b}}" must NEVER expand a second time into "REAL_VALUE".
		plan, err := MaterializeRecipe(rc, map[string]string{"a": "{{b}}"})
		if err != nil {
			t.Fatalf("MaterializeRecipe non-recursive: %v", err)
		}
		n1 := plan.Waves[0][0]
		if n1.Title != "Title {{b}} / REAL_VALUE" || n1.PromptSpec != "First={{b}} Second=REAL_VALUE" {
			t.Fatalf("n1 expanded recursively: title=%q prompt=%q", n1.Title, n1.PromptSpec)
		}
		n2 := plan.Waves[1][0]
		if !slices.Equal(n2.Argv, []string{"printf", "%s", "{{b}}", "REAL_VALUE"}) {
			t.Fatalf("n2.Argv expanded recursively: %q", n2.Argv)
		}

		// Override value containing an undefined placeholder "{{never_defined}}" stays literal without error.
		plan2, err := MaterializeRecipe(rc, map[string]string{"a": "{{never_defined}}"})
		if err != nil {
			t.Fatalf("MaterializeRecipe literal undefined value: %v", err)
		}
		if plan2.Waves[0][0].PromptSpec != "First={{never_defined}} Second=REAL_VALUE" {
			t.Fatalf("n1 prompt = %q", plan2.Waves[0][0].PromptSpec)
		}
	})

	t.Run("undefined and malformed placeholders rejected", func(t *testing.T) {
		for _, badTmpl := range []string{"use {{missing}}", "use {{a", "use {{}}", "use {{ a }}", "use {{a{{b}}}}", "use {{{a}}}"} {
			rc := &RecipeConfig{
				Name:   "bad-tmpl",
				Params: map[string]RecipeParamSpec{"a": {Default: "1"}, "b": {Default: "2"}},
				Nodes: []RecipeNodeSpec{
					{ID: "n1", Title: "T", Kind: "agent", PromptSpec: badTmpl},
				},
			}
			err := ValidateRecipe(rc)
			if !errors.Is(err, ErrInvalidPromptPlaceholder) || !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("template %q err = %v, want ErrInvalidPromptPlaceholder + ErrInvalidConfig", badTmpl, err)
			}
		}
	})

	t.Run("override validation unicode unknown required pattern length", func(t *testing.T) {
		rc := &RecipeConfig{
			Name: "override-checks",
			Params: map[string]RecipeParamSpec{
				"req": {Required: true, Pattern: `^[a-z0-9_-]+$`},
				"opt": {Default: "ok"},
			},
			Nodes: []RecipeNodeSpec{
				{ID: "n1", Title: "Task {{req}}", Kind: "agent", PromptSpec: "Work on {{req}} ({{opt}})"},
			},
		}

		// Missing required param.
		if _, err := MaterializeRecipe(rc, nil); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("missing required err = %v, want ErrInvalidConfig", err)
		}
		// Empty required override.
		if _, err := MaterializeRecipe(rc, map[string]string{"req": ""}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("empty required err = %v, want ErrInvalidConfig", err)
		}
		// Unknown override key.
		if _, err := MaterializeRecipe(rc, map[string]string{"req": "good", "extra": "1"}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("unknown override err = %v, want ErrInvalidConfig", err)
		}
		// Pattern mismatch.
		if _, err := MaterializeRecipe(rc, map[string]string{"req": "BAD!"}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("pattern mismatch err = %v, want ErrInvalidConfig", err)
		}
		// Invalid UTF-8 in override value and key.
		if _, err := MaterializeRecipe(rc, map[string]string{"req": "good", "opt": string([]byte{0xff, 0xfe})}); !errors.Is(err, ErrRecipeInvalidUnicode) {
			t.Fatalf("invalid UTF-8 override value err = %v, want ErrRecipeInvalidUnicode", err)
		}
		if _, err := MaterializeRecipe(rc, map[string]string{"req": "good", string([]byte{0xff}): "x"}); !errors.Is(err, ErrRecipeInvalidUnicode) {
			t.Fatalf("invalid UTF-8 override key err = %v, want ErrRecipeInvalidUnicode", err)
		}
		// Invisible Unicode in override value (zero-width, bidi, NUL).
		for _, badVal := range []string{"ok\u200B", "ok\u202E", "ok\x00"} {
			if _, err := MaterializeRecipe(rc, map[string]string{"req": "good", "opt": badVal}); !errors.Is(err, ErrRecipeInvalidUnicode) {
				t.Fatalf("invisible override %q err = %v, want ErrRecipeInvalidUnicode", badVal, err)
			}
		}
		// Length boundary: 4096 accepted, 4097 rejected.
		if _, err := MaterializeRecipe(rc, map[string]string{"req": "good", "opt": strings.Repeat("a", MaxRecipeParamValueBytes)}); err != nil {
			t.Fatalf("4096-byte override rejected: %v", err)
		}
		if _, err := MaterializeRecipe(rc, map[string]string{"req": "good", "opt": strings.Repeat("a", MaxRecipeParamValueBytes+1)}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("4097-byte override err = %v, want ErrInvalidConfig", err)
		}
	})

	t.Run("empty post-substitution fields rejected", func(t *testing.T) {
		rcTitle := &RecipeConfig{
			Name:   "empty-title",
			Params: map[string]RecipeParamSpec{"t": {}},
			Nodes:  []RecipeNodeSpec{{ID: "n1", Title: "{{t}}", Kind: "agent", PromptSpec: "ok"}},
		}
		if _, err := MaterializeRecipe(rcTitle, map[string]string{"t": "   "}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("blank substituted title err = %v, want ErrInvalidConfig", err)
		}
		rcArgv0 := &RecipeConfig{
			Name:   "empty-argv0",
			Params: map[string]RecipeParamSpec{"bin": {}},
			Nodes:  []RecipeNodeSpec{{ID: "n1", Title: "T", Kind: "exec", Argv: []string{"{{bin}}", "--help"}}},
		}
		if _, err := MaterializeRecipe(rcArgv0, map[string]string{"bin": "   "}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("blank substituted argv[0] err = %v, want ErrInvalidConfig", err)
		}
	})
}
