package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/BurntSushi/toml"
)

const (
	// MaxRecipeFileBytes caps declarative recipe TOML files at 1 MiB.
	MaxRecipeFileBytes int64 = 1 << 20
	// MaxRecipeNodes caps the number of nodes in a single recipe DAG.
	MaxRecipeNodes = 64
	// MaxRecipeParams caps the number of declared parameters in a single recipe.
	MaxRecipeParams = 32
	// MaxRecipeParamPatternBytes caps optional parameter regex patterns at 256 bytes.
	MaxRecipeParamPatternBytes = 256
	// MaxRecipeParamValueBytes caps parameter default and override values at 4 KiB.
	MaxRecipeParamValueBytes = 4096
	// MaxRecipePeerRoundTrips caps per-recipe peer mailbox round-trip overrides (0 means default 3).
	MaxRecipePeerRoundTrips = 50
)

var (
	// ErrRecipeInvalidUnicode is returned when a recipe file, field, or override
	// contains invalid UTF-8 or invisible/bidi/tag/control Unicode codepoints.
	ErrRecipeInvalidUnicode = errors.New("config: invalid UTF-8 or invisible Unicode in recipe")
	// ErrRecipeCycle is returned when a recipe DAG contains a dependency cycle.
	ErrRecipeCycle = errors.New("config: recipe DAG cycle detected")
	// ErrRecipeExecShellParam is returned when a kind="exec" node embeds {{...}}
	// placeholders in its raw shell prompt_spec instead of using argv[].
	ErrRecipeExecShellParam = errors.New("config: recipe exec node forbids placeholders in prompt_spec; use argv")
)

var (
	recipeNameRE      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	recipeNodeIDRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	recipeParamNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,63}$`)
	recipeRefIDRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$`)
)

// RecipeConfig is the declarative TOML schema for an ACE workflow recipe.
type RecipeConfig struct {
	Name              string                     `toml:"name" json:"name"`
	Description       string                     `toml:"description" json:"description,omitempty"`
	PlanSwarmPreset   string                     `toml:"plan_swarm_preset" json:"plan_swarm_preset,omitempty"`
	MaxPeerRoundTrips int                        `toml:"max_peer_round_trips" json:"max_peer_round_trips,omitempty"`
	RequiredMacros    []string                   `toml:"required_macros" json:"required_macros,omitempty"`
	RequiredGates     []string                   `toml:"required_gates" json:"required_gates,omitempty"`
	Params            map[string]RecipeParamSpec `toml:"params" json:"params,omitempty"`
	Nodes             []RecipeNodeSpec           `toml:"nodes" json:"nodes"`
	Edges             []RecipeEdgeSpec           `toml:"edges" json:"edges,omitempty"`
	SourcePath        string                     `toml:"-" json:"source_path,omitempty"`
}

// RecipeParamSpec defines one declarative parameter accepted by a recipe.
type RecipeParamSpec struct {
	Description string `toml:"description" json:"description,omitempty"`
	Default     string `toml:"default" json:"default,omitempty"`
	Required    bool   `toml:"required" json:"required,omitempty"`
	Pattern     string `toml:"pattern" json:"pattern,omitempty"`
}

// RecipeNodeSpec defines one Flow DAG node inside a recipe.
type RecipeNodeSpec struct {
	ID         string   `toml:"id" json:"id"`
	Title      string   `toml:"title" json:"title"`
	Kind       string   `toml:"kind" json:"kind"`
	PromptSpec string   `toml:"prompt_spec" json:"prompt_spec,omitempty"`
	Argv       []string `toml:"argv" json:"argv,omitempty"`
	DependsOn  []string `toml:"depends_on" json:"depends_on,omitempty"`
	Backend    string   `toml:"backend" json:"backend,omitempty"`
	LockClass  string   `toml:"lock_class" json:"lock_class,omitempty"`
	Engine     string   `toml:"engine" json:"engine,omitempty"`
	Model      string   `toml:"model" json:"model,omitempty"`
	Effort     string   `toml:"effort" json:"effort,omitempty"`
}

// RecipeEdgeSpec defines an explicit directed edge from -> to in a recipe DAG.
type RecipeEdgeSpec struct {
	From string `toml:"from" json:"from"`
	To   string `toml:"to" json:"to"`
}

// RecipeExecutionPlan is the deterministic, JSON-serializable materialized DAG plan
// produced by MaterializeRecipe.
type RecipeExecutionPlan struct {
	RecipeName        string             `json:"recipe_name"`
	Description       string             `json:"description,omitempty"`
	PlanSwarmPreset   string             `json:"plan_swarm_preset,omitempty"`
	MaxPeerRoundTrips int                `json:"max_peer_round_trips,omitempty"`
	ResolvedParams    map[string]string  `json:"resolved_params"`
	RequiredMacros    []string           `json:"required_macros,omitempty"`
	RequiredGates     []string           `json:"required_gates,omitempty"`
	Waves             [][]RecipeNodeSpec `json:"waves"`
	Edges             []RecipeEdgeSpec   `json:"edges,omitempty"`
}

// IsValidRecipeName reports whether name satisfies the strict recipe name allowlist.
func IsValidRecipeName(name string) bool {
	return recipeNameRE.MatchString(name)
}

// LoadRecipeFile reads path without following symlinks/FIFOs (capped at 1 MiB),
// fails closed on invalid UTF-8 or invisible Unicode, decodes TOML strictly
// rejecting unknown keys, and validates the resulting RecipeConfig.
func LoadRecipeFile(path string) (*RecipeConfig, error) {
	data, truncated, err := procutil.ReadFileNoFollow(path, MaxRecipeFileBytes)
	if err != nil {
		return nil, fmt.Errorf("%s: read recipe: %w", path, err)
	}
	if truncated {
		return nil, fmt.Errorf("%s: %w: recipe file exceeds maximum size of %d bytes", path, ErrInvalidConfig, MaxRecipeFileBytes)
	}
	raw := string(data)
	if !utf8.ValidString(raw) {
		return nil, fmt.Errorf("%s: %w: %w: invalid UTF-8 byte sequence", path, ErrInvalidConfig, ErrRecipeInvalidUnicode)
	}
	if rep := procutil.InspectInvisibleUnicode(raw); rep.Count > 0 {
		return nil, fmt.Errorf("%s: %w: %w: detected %d invisible/control Unicode codepoint(s) (%s)",
			path, ErrInvalidConfig, ErrRecipeInvalidUnicode, rep.Count, strings.Join(rep.Categories, ","))
	}

	var rc RecipeConfig
	md, err := toml.Decode(raw, &rc)
	if err != nil {
		return nil, fmt.Errorf("%s: toml decode: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("%s: %w: %s", path, ErrUnknownTOMLKeys, strings.Join(keys, ", "))
	}
	rc.SourcePath = path
	if err := ValidateRecipe(&rc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &rc, nil
}

// LoadRecipesDir loads all *.toml recipe files from dir in sorted filename order.
// If dir does not exist, it returns (nil, nil). Duplicate recipe names or any invalid
// recipe file causes an immediate fail-closed error.
func LoadRecipesDir(dir string) ([]*RecipeConfig, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("config: read recipes dir %s: %w", dir, err)
	}
	var files []string
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".toml") {
			continue
		}
		files = append(files, filepath.Join(dir, ent.Name()))
	}
	sort.Strings(files)

	recipes := make([]*RecipeConfig, 0, len(files))
	seen := make(map[string]string, len(files))
	for _, fp := range files {
		rc, lerr := LoadRecipeFile(fp)
		if lerr != nil {
			return nil, lerr
		}
		if prev, dup := seen[rc.Name]; dup {
			return nil, fmt.Errorf("%w: duplicate recipe name %q (%s and %s)", ErrInvalidConfig, rc.Name, prev, fp)
		}
		seen[rc.Name] = fp
		recipes = append(recipes, rc)
	}
	return recipes, nil
}

// ValidateRecipe validates every security, schema, parameter, template, and DAG
// invariant on rc fail-closed.
func ValidateRecipe(rc *RecipeConfig) error {
	if rc == nil {
		return fmt.Errorf("%w: recipe config is nil", ErrInvalidConfig)
	}
	if err := checkRecipeUnicode(rc); err != nil {
		return err
	}
	if !IsValidRecipeName(rc.Name) {
		return fmt.Errorf("%w: invalid recipe name %q (must match %s)", ErrInvalidConfig, rc.Name, recipeNameRE.String())
	}
	switch rc.PlanSwarmPreset {
	case "", "plan", "explore", "review", "final_review":
	default:
		return fmt.Errorf("%w: invalid plan_swarm_preset %q", ErrInvalidConfig, rc.PlanSwarmPreset)
	}
	if rc.MaxPeerRoundTrips < 0 || rc.MaxPeerRoundTrips > MaxRecipePeerRoundTrips {
		return fmt.Errorf("%w: max_peer_round_trips must be in 0..%d, got %d", ErrInvalidConfig, MaxRecipePeerRoundTrips, rc.MaxPeerRoundTrips)
	}
	if err := validateRecipeRefList("required_macros", rc.RequiredMacros); err != nil {
		return err
	}
	if err := validateRecipeRefList("required_gates", rc.RequiredGates); err != nil {
		return err
	}
	if len(rc.Params) > MaxRecipeParams {
		return fmt.Errorf("%w: recipe declares %d params, exceeding limit of %d", ErrInvalidConfig, len(rc.Params), MaxRecipeParams)
	}

	paramNames := sortedParamNames(rc.Params)
	declaredParams := make(map[string]string, len(rc.Params))
	for _, name := range paramNames {
		if !recipeParamNameRE.MatchString(name) {
			return fmt.Errorf("%w: invalid param name %q (must match %s)", ErrInvalidConfig, name, recipeParamNameRE.String())
		}
		spec := rc.Params[name]
		if len(spec.Default) > MaxRecipeParamValueBytes {
			return fmt.Errorf("%w: param %q default exceeds maximum length of %d bytes", ErrInvalidConfig, name, MaxRecipeParamValueBytes)
		}
		if spec.Pattern != "" {
			if len(spec.Pattern) > MaxRecipeParamPatternBytes {
				return fmt.Errorf("%w: param %q pattern exceeds maximum length of %d bytes", ErrInvalidConfig, name, MaxRecipeParamPatternBytes)
			}
			re, err := regexp.Compile(spec.Pattern)
			if err != nil {
				return fmt.Errorf("%w: param %q invalid pattern %q: %v", ErrInvalidConfig, name, spec.Pattern, err)
			}
			if spec.Default != "" && !re.MatchString(spec.Default) {
				return fmt.Errorf("%w: param %q default %q does not match pattern %q", ErrInvalidConfig, name, spec.Default, spec.Pattern)
			}
		}
		declaredParams[name] = ""
	}

	if len(rc.Nodes) == 0 {
		return fmt.Errorf("%w: recipe must define at least one node", ErrInvalidConfig)
	}
	if len(rc.Nodes) > MaxRecipeNodes {
		return fmt.Errorf("%w: recipe defines %d nodes, exceeding limit of %d", ErrInvalidConfig, len(rc.Nodes), MaxRecipeNodes)
	}

	nodeSeen := make(map[string]bool, len(rc.Nodes))
	for i, n := range rc.Nodes {
		if !recipeNodeIDRE.MatchString(n.ID) {
			return fmt.Errorf("%w: nodes[%d].id %q is invalid (must match %s)", ErrInvalidConfig, i, n.ID, recipeNodeIDRE.String())
		}
		if nodeSeen[n.ID] {
			return fmt.Errorf("%w: duplicate node id %q", ErrInvalidConfig, n.ID)
		}
		nodeSeen[n.ID] = true

		if strings.TrimSpace(n.Title) == "" {
			return fmt.Errorf("%w: node %q title must be non-empty", ErrInvalidConfig, n.ID)
		}
		if _, err := substituteRecipeTemplate(fmt.Sprintf("nodes[%s].title", n.ID), n.Title, declaredParams); err != nil {
			return err
		}

		switch n.Backend {
		case "", "default", "local", "offload":
		default:
			return fmt.Errorf("%w: node %q has invalid backend %q", ErrInvalidConfig, n.ID, n.Backend)
		}
		if n.LockClass != "" && !isValidRecipeLockClass(n.LockClass) {
			return fmt.Errorf("%w: node %q has invalid lock_class %q", ErrInvalidConfig, n.ID, n.LockClass)
		}
		if n.Effort != "" && !IsValidEffortLevel(n.Effort) {
			return fmt.Errorf("%w: node %q has invalid effort %q", ErrInvalidConfig, n.ID, n.Effort)
		}
		if n.Engine != "" && strings.TrimSpace(n.Engine) != n.Engine {
			return fmt.Errorf("%w: node %q engine must not have surrounding whitespace", ErrInvalidConfig, n.ID)
		}
		if n.Model != "" && strings.TrimSpace(n.Model) != n.Model {
			return fmt.Errorf("%w: node %q model must not have surrounding whitespace", ErrInvalidConfig, n.ID)
		}

		switch n.Kind {
		case "agent":
			if strings.TrimSpace(n.PromptSpec) == "" {
				return fmt.Errorf("%w: agent node %q requires non-empty prompt_spec", ErrInvalidConfig, n.ID)
			}
			if len(n.Argv) > 0 {
				return fmt.Errorf("%w: agent node %q must not specify argv", ErrInvalidConfig, n.ID)
			}
			if _, err := substituteRecipeTemplate(fmt.Sprintf("nodes[%s].prompt_spec", n.ID), n.PromptSpec, declaredParams); err != nil {
				return err
			}
		case "exec":
			if strings.Contains(n.PromptSpec, "{{") {
				return fmt.Errorf("%w: %w: node %q prompt_spec contains template placeholder", ErrInvalidConfig, ErrRecipeExecShellParam, n.ID)
			}
			hasPrompt := strings.TrimSpace(n.PromptSpec) != ""
			hasArgv := len(n.Argv) > 0
			if !hasPrompt && !hasArgv {
				return fmt.Errorf("%w: exec node %q requires either prompt_spec or argv", ErrInvalidConfig, n.ID)
			}
			if hasPrompt && hasArgv {
				return fmt.Errorf("%w: exec node %q cannot specify both prompt_spec and argv", ErrInvalidConfig, n.ID)
			}
			if hasArgv {
				if strings.TrimSpace(n.Argv[0]) == "" {
					return fmt.Errorf("%w: exec node %q argv[0] must be non-empty", ErrInvalidConfig, n.ID)
				}
				for j, arg := range n.Argv {
					if _, err := substituteRecipeTemplate(fmt.Sprintf("nodes[%s].argv[%d]", n.ID, j), arg, declaredParams); err != nil {
						return err
					}
				}
			}
		case "select":
			if len(n.Argv) > 0 {
				return fmt.Errorf("%w: select node %q must not specify argv", ErrInvalidConfig, n.ID)
			}
			if n.PromptSpec != "" {
				if _, err := substituteRecipeTemplate(fmt.Sprintf("nodes[%s].prompt_spec", n.ID), n.PromptSpec, declaredParams); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("%w: node %q has invalid kind %q (want agent, exec, or select)", ErrInvalidConfig, n.ID, n.Kind)
		}
	}

	if _, err := PlanRecipeWaves(rc); err != nil {
		return err
	}
	return nil
}

// PlanRecipeWaves computes deterministic parallel execution waves for rc using
// Kahn's topological sort, rejecting unknown edge endpoints and any cycle.
func PlanRecipeWaves(rc *RecipeConfig) ([][]RecipeNodeSpec, error) {
	if rc == nil {
		return nil, fmt.Errorf("%w: recipe config is nil", ErrInvalidConfig)
	}
	waves, _, err := planRecipeGraph(rc.Nodes, rc.Edges)
	if err != nil {
		return nil, err
	}
	return waves, nil
}

// MaterializeRecipe validates rc and overrides fail-closed, resolves all parameters,
// applies single-pass non-recursive {{param}} substitution to node titles, agent/select
// prompt specs, and exec argv elements, and returns a deterministic wave-ordered plan.
func MaterializeRecipe(rc *RecipeConfig, overrides map[string]string) (*RecipeExecutionPlan, error) {
	if err := ValidateRecipe(rc); err != nil {
		return nil, err
	}

	overrideKeys := make([]string, 0, len(overrides))
	for k := range overrides {
		overrideKeys = append(overrideKeys, k)
	}
	sort.Strings(overrideKeys)
	for _, k := range overrideKeys {
		if err := checkRecipeText("override key", k); err != nil {
			return nil, err
		}
		if _, ok := rc.Params[k]; !ok {
			return nil, fmt.Errorf("%w: unknown recipe parameter override %q", ErrInvalidConfig, k)
		}
		v := overrides[k]
		if err := checkRecipeText(fmt.Sprintf("param %q", k), v); err != nil {
			return nil, err
		}
		if len(v) > MaxRecipeParamValueBytes {
			return nil, fmt.Errorf("%w: param %q exceeds maximum length of %d bytes", ErrInvalidConfig, k, MaxRecipeParamValueBytes)
		}
	}

	paramNames := sortedParamNames(rc.Params)
	resolved := make(map[string]string, len(rc.Params))
	for _, name := range paramNames {
		spec := rc.Params[name]
		val, overridden := overrides[name]
		if !overridden {
			val = spec.Default
		}
		if spec.Required && val == "" {
			return nil, fmt.Errorf("%w: required recipe parameter %q is missing", ErrInvalidConfig, name)
		}
		if spec.Pattern != "" && (overridden || val != "") {
			re, err := regexp.Compile(spec.Pattern)
			if err != nil {
				return nil, fmt.Errorf("%w: param %q invalid pattern %q: %v", ErrInvalidConfig, name, spec.Pattern, err)
			}
			if !re.MatchString(val) {
				return nil, fmt.Errorf("%w: param %q value %q does not match pattern %q", ErrInvalidConfig, name, val, spec.Pattern)
			}
		}
		resolved[name] = val
	}

	matNodes := make([]RecipeNodeSpec, len(rc.Nodes))
	for i, orig := range rc.Nodes {
		n := cloneRecipeNode(orig)
		var err error
		n.Title, err = substituteRecipeTemplate(fmt.Sprintf("nodes[%s].title", n.ID), n.Title, resolved)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(n.Title) == "" {
			return nil, fmt.Errorf("%w: node %q title became empty after parameter substitution", ErrInvalidConfig, n.ID)
		}
		switch n.Kind {
		case "agent":
			n.PromptSpec, err = substituteRecipeTemplate(fmt.Sprintf("nodes[%s].prompt_spec", n.ID), n.PromptSpec, resolved)
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(n.PromptSpec) == "" {
				return nil, fmt.Errorf("%w: agent node %q prompt_spec became empty after parameter substitution", ErrInvalidConfig, n.ID)
			}
		case "select":
			if n.PromptSpec != "" {
				n.PromptSpec, err = substituteRecipeTemplate(fmt.Sprintf("nodes[%s].prompt_spec", n.ID), n.PromptSpec, resolved)
				if err != nil {
					return nil, err
				}
			}
		case "exec":
			if len(n.Argv) > 0 {
				for j, arg := range n.Argv {
					n.Argv[j], err = substituteRecipeTemplate(fmt.Sprintf("nodes[%s].argv[%d]", n.ID, j), arg, resolved)
					if err != nil {
						return nil, err
					}
				}
				if strings.TrimSpace(n.Argv[0]) == "" {
					return nil, fmt.Errorf("%w: exec node %q argv[0] became empty after parameter substitution", ErrInvalidConfig, n.ID)
				}
			}
		}
		matNodes[i] = n
	}

	waves, edges, err := planRecipeGraph(matNodes, rc.Edges)
	if err != nil {
		return nil, err
	}

	var reqMacros []string
	if len(rc.RequiredMacros) > 0 {
		reqMacros = append([]string(nil), rc.RequiredMacros...)
	}
	var reqGates []string
	if len(rc.RequiredGates) > 0 {
		reqGates = append([]string(nil), rc.RequiredGates...)
	}

	return &RecipeExecutionPlan{
		RecipeName:        rc.Name,
		Description:       rc.Description,
		PlanSwarmPreset:   rc.PlanSwarmPreset,
		MaxPeerRoundTrips: rc.MaxPeerRoundTrips,
		ResolvedParams:    resolved,
		RequiredMacros:    reqMacros,
		RequiredGates:     reqGates,
		Waves:             waves,
		Edges:             edges,
	}, nil
}

func planRecipeGraph(nodes []RecipeNodeSpec, extraEdges []RecipeEdgeSpec) ([][]RecipeNodeSpec, []RecipeEdgeSpec, error) {
	if len(nodes) == 0 {
		return nil, nil, fmt.Errorf("%w: recipe must define at least one node", ErrInvalidConfig)
	}
	nodeByID := make(map[string]RecipeNodeSpec, len(nodes))
	inDeg := make(map[string]int, len(nodes))
	adj := make(map[string][]string, len(nodes))
	for i, n := range nodes {
		if !recipeNodeIDRE.MatchString(n.ID) {
			return nil, nil, fmt.Errorf("%w: nodes[%d].id %q is invalid", ErrInvalidConfig, i, n.ID)
		}
		if _, dup := nodeByID[n.ID]; dup {
			return nil, nil, fmt.Errorf("%w: duplicate node id %q", ErrInvalidConfig, n.ID)
		}
		nodeByID[n.ID] = cloneRecipeNode(n)
		inDeg[n.ID] = 0
	}

	edgeSeen := make(map[RecipeEdgeSpec]bool)
	var normalizedEdges []RecipeEdgeSpec
	addEdge := func(from, to string) error {
		if _, ok := nodeByID[from]; !ok {
			return fmt.Errorf("%w: edge %q -> %q references unknown source node %q", ErrInvalidConfig, from, to, from)
		}
		if _, ok := nodeByID[to]; !ok {
			return fmt.Errorf("%w: edge %q -> %q references unknown target node %q", ErrInvalidConfig, from, to, to)
		}
		if from == to {
			return fmt.Errorf("%w: %w: self-loop on node %q", ErrInvalidConfig, ErrRecipeCycle, from)
		}
		e := RecipeEdgeSpec{From: from, To: to}
		if edgeSeen[e] {
			return nil
		}
		edgeSeen[e] = true
		normalizedEdges = append(normalizedEdges, e)
		adj[from] = append(adj[from], to)
		inDeg[to]++
		return nil
	}

	for _, n := range nodes {
		for _, dep := range n.DependsOn {
			if err := addEdge(dep, n.ID); err != nil {
				return nil, nil, err
			}
		}
	}
	for _, e := range extraEdges {
		if err := addEdge(e.From, e.To); err != nil {
			return nil, nil, err
		}
	}

	sort.Slice(normalizedEdges, func(i, j int) bool {
		if normalizedEdges[i].From != normalizedEdges[j].From {
			return normalizedEdges[i].From < normalizedEdges[j].From
		}
		return normalizedEdges[i].To < normalizedEdges[j].To
	})

	waveOf := make(map[string]int, len(nodes))
	var queue []string
	for id := range nodeByID {
		sort.Strings(adj[id])
		if inDeg[id] == 0 {
			queue = append(queue, id)
			waveOf[id] = 0
		}
	}
	sort.Strings(queue)

	processed := 0
	maxWave := 0
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		processed++
		if waveOf[u] > maxWave {
			maxWave = waveOf[u]
		}
		for _, v := range adj[u] {
			if waveOf[u]+1 > waveOf[v] {
				waveOf[v] = waveOf[u] + 1
			}
			inDeg[v]--
			if inDeg[v] == 0 {
				queue = append(queue, v)
				sort.Strings(queue)
			}
		}
	}

	if processed != len(nodes) {
		var blocked []string
		for id, deg := range inDeg {
			if deg > 0 {
				blocked = append(blocked, id)
			}
		}
		sort.Strings(blocked)
		return nil, nil, fmt.Errorf("%w: %w: resolved %d of %d nodes (blocked: %s)",
			ErrInvalidConfig, ErrRecipeCycle, processed, len(nodes), strings.Join(blocked, ", "))
	}

	waves := make([][]RecipeNodeSpec, maxWave+1)
	allIDs := make([]string, 0, len(nodeByID))
	for id := range nodeByID {
		allIDs = append(allIDs, id)
	}
	sort.Strings(allIDs)
	for _, id := range allIDs {
		w := waveOf[id]
		waves[w] = append(waves[w], cloneRecipeNode(nodeByID[id]))
	}
	return waves, normalizedEdges, nil
}

// substituteRecipeTemplate performs single-pass non-recursive {{param}} replacement
// over tmpl, rejecting malformed or undefined placeholders fail-closed.
func substituteRecipeTemplate(field, tmpl string, params map[string]string) (string, error) {
	if !strings.Contains(tmpl, "{{") {
		return tmpl, nil
	}
	var b strings.Builder
	b.Grow(len(tmpl))
	i := 0
	for i < len(tmpl) {
		openRel := strings.Index(tmpl[i:], "{{")
		if openRel < 0 {
			b.WriteString(tmpl[i:])
			break
		}
		b.WriteString(tmpl[i : i+openRel])
		exprStart := i + openRel + 2
		closeRel := strings.Index(tmpl[exprStart:], "}}")
		if closeRel < 0 {
			return "", fmt.Errorf("%w: %w: %s has unclosed template placeholder", ErrInvalidConfig, ErrInvalidPromptPlaceholder, field)
		}
		rawName := tmpl[exprStart : exprStart+closeRel]
		if strings.Contains(rawName, "{{") {
			return "", fmt.Errorf("%w: %w: %s has nested template placeholder %q", ErrInvalidConfig, ErrInvalidPromptPlaceholder, field, rawName)
		}
		if !recipeParamNameRE.MatchString(rawName) {
			return "", fmt.Errorf("%w: %w: %s has invalid template placeholder %q", ErrInvalidConfig, ErrInvalidPromptPlaceholder, field, rawName)
		}
		val, ok := params[rawName]
		if !ok {
			return "", fmt.Errorf("%w: %w: %s references undefined param %q", ErrInvalidConfig, ErrInvalidPromptPlaceholder, field, rawName)
		}
		b.WriteString(val)
		i = exprStart + closeRel + 2
	}
	return b.String(), nil
}

func checkRecipeText(field, val string) error {
	if !utf8.ValidString(val) {
		return fmt.Errorf("%w: %w: %s contains invalid UTF-8", ErrInvalidConfig, ErrRecipeInvalidUnicode, field)
	}
	if rep := procutil.InspectInvisibleUnicode(val); rep.Count > 0 {
		return fmt.Errorf("%w: %w: %s contains %d invisible/control Unicode codepoint(s) (%s)",
			ErrInvalidConfig, ErrRecipeInvalidUnicode, field, rep.Count, strings.Join(rep.Categories, ","))
	}
	return nil
}

func checkRecipeUnicode(rc *RecipeConfig) error {
	topFields := []struct{ name, val string }{
		{"name", rc.Name},
		{"description", rc.Description},
		{"plan_swarm_preset", rc.PlanSwarmPreset},
	}
	for _, f := range topFields {
		if err := checkRecipeText(f.name, f.val); err != nil {
			return err
		}
	}
	for i, m := range rc.RequiredMacros {
		if err := checkRecipeText(fmt.Sprintf("required_macros[%d]", i), m); err != nil {
			return err
		}
	}
	for i, g := range rc.RequiredGates {
		if err := checkRecipeText(fmt.Sprintf("required_gates[%d]", i), g); err != nil {
			return err
		}
	}
	for _, k := range sortedParamNames(rc.Params) {
		if err := checkRecipeText("params key", k); err != nil {
			return err
		}
		spec := rc.Params[k]
		if err := checkRecipeText(fmt.Sprintf("params.%s.description", k), spec.Description); err != nil {
			return err
		}
		if err := checkRecipeText(fmt.Sprintf("params.%s.default", k), spec.Default); err != nil {
			return err
		}
		if err := checkRecipeText(fmt.Sprintf("params.%s.pattern", k), spec.Pattern); err != nil {
			return err
		}
	}
	for i, n := range rc.Nodes {
		prefix := fmt.Sprintf("nodes[%d]", i)
		nodeFields := []struct{ name, val string }{
			{prefix + ".id", n.ID},
			{prefix + ".title", n.Title},
			{prefix + ".kind", n.Kind},
			{prefix + ".prompt_spec", n.PromptSpec},
			{prefix + ".backend", n.Backend},
			{prefix + ".lock_class", n.LockClass},
			{prefix + ".engine", n.Engine},
			{prefix + ".model", n.Model},
			{prefix + ".effort", n.Effort},
		}
		for _, f := range nodeFields {
			if err := checkRecipeText(f.name, f.val); err != nil {
				return err
			}
		}
		for j, arg := range n.Argv {
			if err := checkRecipeText(fmt.Sprintf("%s.argv[%d]", prefix, j), arg); err != nil {
				return err
			}
		}
		for j, dep := range n.DependsOn {
			if err := checkRecipeText(fmt.Sprintf("%s.depends_on[%d]", prefix, j), dep); err != nil {
				return err
			}
		}
	}
	for i, e := range rc.Edges {
		if err := checkRecipeText(fmt.Sprintf("edges[%d].from", i), e.From); err != nil {
			return err
		}
		if err := checkRecipeText(fmt.Sprintf("edges[%d].to", i), e.To); err != nil {
			return err
		}
	}
	return nil
}

func validateRecipeRefList(field string, items []string) error {
	seen := make(map[string]bool, len(items))
	for i, item := range items {
		if !recipeRefIDRE.MatchString(item) || strings.Contains(item, "..") {
			return fmt.Errorf("%w: %s[%d] %q is not a valid safe identifier", ErrInvalidConfig, field, i, item)
		}
		if seen[item] {
			return fmt.Errorf("%w: duplicate entry %q in %s", ErrInvalidConfig, item, field)
		}
		seen[item] = true
	}
	return nil
}

func isValidRecipeLockClass(lc string) bool {
	if lc == "light" || lc == "heavy" {
		return true
	}
	rest, ok := strings.CutPrefix(lc, "device:")
	if !ok {
		return false
	}
	return recipeRefIDRE.MatchString(rest) && !strings.Contains(rest, "..")
}

func sortedParamNames(params map[string]RecipeParamSpec) []string {
	names := make([]string, 0, len(params))
	for k := range params {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func cloneRecipeNode(n RecipeNodeSpec) RecipeNodeSpec {
	cp := n
	if n.Argv != nil {
		cp.Argv = append([]string(nil), n.Argv...)
	}
	if n.DependsOn != nil {
		cp.DependsOn = append([]string(nil), n.DependsOn...)
	}
	return cp
}
