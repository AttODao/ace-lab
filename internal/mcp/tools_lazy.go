package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/AttODao/ace-lab/internal/config"
)

const (
	lazyDescribeToolName = "ace_tool_describe"
	lazyInvokeToolName   = "ace_tool_invoke"

	baseLazyDescribeDescription = "Inspect deferred MCP tool schemas on demand. Omit name for a compact 1-line-per-tool catalog of authorized deferred tools, or pass name to retrieve the full JSON schema before calling ace_tool_invoke."
	lazyInvokeDescription       = "Invoke an authorized deferred (non-core) MCP tool by name with its JSON arguments object. Inspect the tool's schema via ace_tool_describe first; core tools and recursive ace_tool_invoke calls are rejected."
	maxLazyCatalogSummaryRunes  = 120
)

// lazyCoreToolNames defines the frozen top-level core tool subset exposed directly when
// profile.LazyMCPSchemas is true (filtered by session visibility and profile preset).
var lazyCoreToolNames = map[string]bool{
	"ace_read":        true,
	"ace_edit":        true,
	"ace_search":      true,
	"ace_shell":       true,
	"ace_exec":        true,
	"ace_web_search":  true,
	"ace_web_fetch":   true,
	"ace_swarm_start": true,
	"ace_flow_create": true,
}

type lazyInvokeDepthCtxKey struct{}

func isLazyCoreTool(name string) bool {
	return lazyCoreToolNames[name]
}

func isLazyMetaTool(name string) bool {
	return name == lazyDescribeToolName || name == lazyInvokeToolName
}

func lazyToolSpecs() []ToolSpec {
	return []ToolSpec{
		{
			Name: lazyDescribeToolName,
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !profile.LazyMCPSchemas {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        lazyDescribeToolName,
					Description: baseLazyDescribeDescription,
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"name": map[string]any{
								"type":        "string",
								"description": "Optional deferred tool name. Omit to list the compact 1-line catalog of all authorized deferred tools; provide a name to inspect its full JSON inputSchema and description.",
							},
						},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolLazyDescribe(ctx, state, rawArgs)
			},
		},
		{
			Name: lazyInvokeToolName,
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !profile.LazyMCPSchemas {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        lazyInvokeToolName,
					Description: lazyInvokeDescription,
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"name": map[string]any{
								"type":        "string",
								"description": "Name of the authorized deferred (non-core) MCP tool to invoke.",
							},
							"arguments": map[string]any{
								"type":        "object",
								"description": "JSON arguments object matching the deferred tool's inputSchema.",
							},
						},
						"required": []string{"name", "arguments"},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolLazyInvoke(ctx, state, rawArgs)
			},
		},
	}
}

// applyLazyToolFilter narrows a lexicographically sorted, context-authorized tool list
// down to the frozen core tool subset plus ace_tool_describe (with the compact 1-line
// deferred catalog embedded in its description) and ace_tool_invoke.
func applyLazyToolFilter(allAllowed []ToolDefinition) []ToolDefinition {
	core := make([]ToolDefinition, 0, len(lazyCoreToolNames))
	deferredNames := make([]string, 0, len(allAllowed))
	var describeDef, invokeDef ToolDefinition
	hasDescribe := false
	hasInvoke := false

	for _, def := range allAllowed {
		switch {
		case def.Name == lazyDescribeToolName:
			describeDef = def
			hasDescribe = true
		case def.Name == lazyInvokeToolName:
			invokeDef = def
			hasInvoke = true
		case isLazyCoreTool(def.Name):
			core = append(core, def)
		default:
			deferredNames = append(deferredNames, def.Name)
		}
	}

	out := make([]ToolDefinition, 0, len(core)+2)
	out = append(out, core...)
	if hasDescribe {
		if len(deferredNames) > 0 {
			describeDef.Description = describeDef.Description + " Deferred tools: " + strings.Join(deferredNames, ", ")
		} else {
			describeDef.Description = describeDef.Description + " Deferred tools: (none)"
		}
		out = append(out, describeDef)
	}
	if hasInvoke {
		out = append(out, invokeDef)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

func compactToolSummaryLine(name, description string) string {
	clean := strings.Join(strings.Fields(description), " ")
	if idx := strings.Index(clean, ". "); idx > 0 && idx < maxLazyCatalogSummaryRunes {
		clean = clean[:idx+1]
	}
	runes := []rune(clean)
	if len(runes) > maxLazyCatalogSummaryRunes {
		clean = strings.TrimSpace(string(runes[:maxLazyCatalogSummaryRunes-3])) + "..."
	}
	if clean == "" {
		return name
	}
	return name + ": " + clean
}

func (s *Server) collectDeferredTools(state *SessionState) ([]ToolDefinition, string) {
	if s == nil || s.registry == nil {
		return nil, "mcp server registry not configured"
	}
	if state == nil {
		return nil, "missing session state"
	}
	vctx := state.visibilityContext()
	vctx.WebSearchEnabled = s.webSearchEnabled()
	buildProf := effectiveProfileForContext(vctx)
	if !buildProf.LazyMCPSchemas {
		return nil, "lazy MCP schemas are disabled for this session"
	}

	s.registry.mu.RLock()
	specs := make([]ToolSpec, 0, len(s.registry.tools))
	for _, spec := range s.registry.tools {
		specs = append(specs, spec)
	}
	s.registry.mu.RUnlock()

	deferred := make([]ToolDefinition, 0, len(specs))
	for _, spec := range specs {
		def, enabled := spec.BuildDefinition(buildProf)
		if !enabled {
			continue
		}
		if def.Name == "" {
			def.Name = spec.Name
		}
		if isLazyCoreTool(def.Name) || isLazyMetaTool(def.Name) {
			continue
		}
		if allowed, _ := isToolAllowedInContext(def.Name, vctx); !allowed {
			continue
		}
		deferred = append(deferred, def)
	}
	sort.Slice(deferred, func(i, j int) bool {
		return deferred[i].Name < deferred[j].Name
	})
	return deferred, ""
}

func (s *Server) toolLazyDescribe(_ context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Name string `json:"name"`
	}
	if err := decodeOptionalStrictArgs(rawArgs, &args); err != nil {
		return "ace_tool_describe: " + err.Error(), true
	}
	deferred, errMsg := s.collectDeferredTools(state)
	if errMsg != "" {
		return "ace_tool_describe: " + errMsg, true
	}

	name := strings.TrimSpace(args.Name)
	if name == "" {
		if len(deferred) == 0 {
			return "No deferred tools available for this session.", false
		}
		lines := make([]string, len(deferred))
		for i, def := range deferred {
			lines[i] = compactToolSummaryLine(def.Name, def.Description)
		}
		return strings.Join(lines, "\n"), false
	}

	for _, def := range deferred {
		if def.Name == name {
			out, err := json.Marshal(def)
			if err != nil {
				return fmt.Sprintf("ace_tool_describe: marshal definition for %q: %v", name, err), true
			}
			return string(out), false
		}
	}

	if isLazyMetaTool(name) {
		return fmt.Sprintf("ace_tool_describe: tool %q is a lazy meta-tool, not a deferred tool", name), true
	}
	if isLazyCoreTool(name) {
		return fmt.Sprintf("ace_tool_describe: tool %q is a core tool already present in tools/list", name), true
	}
	return fmt.Sprintf("ace_tool_describe: tool %q is unknown or not authorized for this session", name), true
}

func (s *Server) toolLazyInvoke(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	if s == nil || s.registry == nil {
		return "ace_tool_invoke: mcp server registry not configured", true
	}
	if state == nil {
		return "ace_tool_invoke: missing session state", true
	}
	if ctx.Value(lazyInvokeDepthCtxKey{}) != nil {
		return "ace_tool_invoke: recursive ace_tool_invoke is forbidden", true
	}

	var args struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return "ace_tool_invoke: " + err.Error(), true
	}

	targetName := strings.TrimSpace(args.Name)
	if targetName == "" {
		return "ace_tool_invoke: name is required", true
	}
	if isLazyMetaTool(targetName) {
		return fmt.Sprintf("ace_tool_invoke: recursive or meta-tool invocation of %q is forbidden", targetName), true
	}
	if isLazyCoreTool(targetName) {
		return fmt.Sprintf("ace_tool_invoke: %q is a core tool; call it directly", targetName), true
	}

	trimmedArgs := bytes.TrimSpace(args.Arguments)
	targetArgs := json.RawMessage("{}")
	if len(trimmedArgs) > 0 && !bytes.Equal(trimmedArgs, []byte("null")) {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmedArgs, &obj); err != nil || obj == nil {
			return "ace_tool_invoke: arguments must be a JSON object", true
		}
		targetArgs = trimmedArgs
	}

	vctx := state.visibilityContext()
	vctx.WebSearchEnabled = s.webSearchEnabled()
	buildProf := effectiveProfileForContext(vctx)
	if !buildProf.LazyMCPSchemas {
		return "ace_tool_invoke: lazy MCP schemas are disabled for this session", true
	}

	spec, ok := s.registry.Lookup(targetName)
	if !ok {
		return fmt.Sprintf("ace_tool_invoke: unknown tool %q", targetName), true
	}
	if allowed, denyMsg := isToolAllowedInContext(targetName, vctx); !allowed {
		return "ace_tool_invoke: " + denyMsg, true
	}
	if _, enabled := spec.BuildDefinition(buildProf); !enabled {
		return fmt.Sprintf("ace_tool_invoke: tool %q is disabled for this session profile", targetName), true
	}

	invokeCtx := context.WithValue(ctx, lazyInvokeDepthCtxKey{}, true)
	return spec.Handler(invokeCtx, s, state, targetArgs)
}
