package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/procutil"
)

// ToolDefinition describes a single MCP tool returned in tools/list.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// ContentBlock represents a single MCP content item.
type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// CallToolResult is the MCP tools/call result payload.
type CallToolResult struct {
	Content []ContentBlock `json:"content"`
	IsError bool           `json:"isError,omitempty"`
}

// ToolHandler executes a registered MCP tool for a session.
type ToolHandler func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (out string, isErr bool)

// ToolSpec declares an MCP tool's dynamic schema builder and execution handler.
type ToolSpec struct {
	Name            string
	BuildDefinition func(profile config.ModelBehaviorProfile) (def ToolDefinition, enabled bool)
	Handler         ToolHandler
}

// ToolRegistry holds a concurrency-safe map of registered MCP tools.
type ToolRegistry struct {
	mu    sync.RWMutex
	tools map[string]ToolSpec
}

// NewToolRegistry creates an empty ToolRegistry.
func NewToolRegistry() *ToolRegistry {
	return &ToolRegistry{tools: make(map[string]ToolSpec)}
}

// Register adds a ToolSpec in the registry, rejecting duplicate tool names.
func (r *ToolRegistry) Register(spec ToolSpec) error {
	if r == nil {
		return errors.New("mcp: nil tool registry")
	}
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		return errors.New("mcp: tool spec name is required")
	}
	if spec.BuildDefinition == nil {
		return fmt.Errorf("mcp: tool %q requires BuildDefinition", name)
	}
	if spec.Handler == nil {
		return fmt.Errorf("mcp: tool %q requires Handler", name)
	}
	spec.Name = name
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tools == nil {
		r.tools = make(map[string]ToolSpec)
	}
	if _, exists := r.tools[name]; exists {
		return fmt.Errorf("mcp: duplicate tool %q", name)
	}
	r.tools[name] = spec
	return nil
}

// Lookup returns the ToolSpec registered under name.
func (r *ToolRegistry) Lookup(name string) (ToolSpec, bool) {
	if r == nil {
		return ToolSpec{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	spec, ok := r.tools[name]
	return spec, ok
}

// ListTools collects all enabled tool definitions for profile sorted lexicographically by Name.
func (r *ToolRegistry) ListTools(profile config.ModelBehaviorProfile) []ToolDefinition {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	specs := make([]ToolSpec, 0, len(r.tools))
	for _, spec := range r.tools {
		specs = append(specs, spec)
	}
	r.mu.RUnlock()

	tools := make([]ToolDefinition, 0, len(specs))
	for _, spec := range specs {
		def, enabled := spec.BuildDefinition(profile)
		if !enabled {
			continue
		}
		if def.Name == "" {
			def.Name = spec.Name
		}
		tools = append(tools, def)
	}
	sort.Slice(tools, func(i, j int) bool {
		return tools[i].Name < tools[j].Name
	})
	return tools
}

// DefaultRegistry returns a fresh ToolRegistry populated with the 6 built-in ace_* tools.
func DefaultRegistry() *ToolRegistry {
	reg := NewToolRegistry()
	for _, spec := range builtinToolSpecs() {
		if err := reg.Register(spec); err != nil {
			panic(err)
		}
	}
	return reg
}

var defaultRegistry = DefaultRegistry()

// ListTools returns the lexicographically sorted built-in tool schemas matching profile's
// preset and edit strategy.
func ListTools(profile config.ModelBehaviorProfile) []ToolDefinition {
	return defaultRegistry.ListTools(profile)
}

func resolveEditStrategy(mode string) edit.EditStrategy {
	if strat, ok := edit.LookupStrategy(mode); ok {
		return strat
	}
	if strat, ok := edit.LookupStrategy(edit.ModeFuzzy4Stage); ok {
		return strat
	}
	return nil
}

func builtinToolSpecs() []ToolSpec {
	return []ToolSpec{
		{
			Name: "ace_exec",
			BuildDefinition: func(_ config.ModelBehaviorProfile) (ToolDefinition, bool) {
				return ToolDefinition{
					Name:        "ace_exec",
					Description: "Submit a build/test/capture command to ExecutionBackend without holding an ACP slot on detach.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"cmd":        map[string]any{"type": "string"},
							"backend":    map[string]any{"type": "string", "enum": []string{"default", "local", "offload"}},
							"lock_class": map[string]any{"type": "string"},
						},
						"required": []string{"cmd"},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolExec(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_read",
			BuildDefinition: func(_ config.ModelBehaviorProfile) (ToolDefinition, bool) {
				return ToolDefinition{
					Name:        "ace_read",
					Description: "Read a file authorized by Policy Broker (optionally formatted with line:hash4 prefixes).",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"path": map[string]any{"type": "string"},
							"mode": map[string]any{"type": "string", "enum": []string{"raw", "hashline"}},
						},
						"required": []string{"path"},
					},
				}, true
			},
			Handler: func(_ context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolRead(state, rawArgs)
			},
		},
		{
			Name: "ace_request_handoff",
			BuildDefinition: func(_ config.ModelBehaviorProfile) (ToolDefinition, bool) {
				return ToolDefinition{
					Name:        "ace_request_handoff",
					Description: "Request human intervention with 2-4 context-specific quick replies and an optional Read-Only verify probe.",
					InputSchema: handoffInputSchema(),
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolRequestHandoff(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_shell",
			BuildDefinition: func(_ config.ModelBehaviorProfile) (ToolDefinition, bool) {
				return ToolDefinition{
					Name:        "ace_shell",
					Description: "Run a Policy-Broker-checked shell command in the session worktree.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"cmd": map[string]any{"type": "string"},
						},
						"required": []string{"cmd"},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolShell(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_edit",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if profile.EditStrategy.Mode == edit.ModeReadOnly {
					return ToolDefinition{}, false
				}
				strat := resolveEditStrategy(profile.EditStrategy.Mode)
				if strat == nil {
					return ToolDefinition{}, false
				}
				schema := strat.InputSchema()
				if schema == nil {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_edit",
					Description: "Edit file(s) using the profile's configured edit strategy with atomic writes and Policy Broker checks.",
					InputSchema: schema,
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolEdit(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_fact_append",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				preset := profile.ToolPreset.Preset
				if preset == "" {
					preset = "standard"
				}
				if preset != "standard" {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_fact_append",
					Description: "Append a linted single-line verified fact to repository .ace/facts.md (scope=\"project\") or global <knowledge_dir>/facts.md (scope=\"global\", interactive sessions only).",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"entry": map[string]any{
								"type":        "string",
								"description": "Concise single-line operational fact without newlines, secrets, or /tmp/ paths.",
							},
							"scope": map[string]any{
								"type":        "string",
								"enum":        []string{"project", "global"},
								"description": "Target ledger: \"project\" (default) appends to repository .ace/facts.md and commits under repo locks; \"global\" appends to <knowledge_dir>/facts.md (interactive sessions only).",
							},
							"cue": map[string]any{
								"type":        "string",
								"description": "Trigger situation or path glob (e.g. internal/db/**) indicating when this fact applies.",
							},
							"evidence_ref": map[string]any{
								"type":        "string",
								"description": "Optional commit SHA, gate name, or review round reference backing this fact.",
							},
							"kind": map[string]any{
								"type": "string",
								"enum": []string{"invariant", "hypothesis", "review_lesson"},
							},
							"confidence": map[string]any{
								"type": "string",
								"enum": []string{"high", "medium", "low"},
							},
						},
						"required": []string{"entry"},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolFactAppend(ctx, state, rawArgs)
			},
		},
	}
}

func (s *Server) callTool(ctx context.Context, state *SessionState, name string, rawArgs json.RawMessage) CallToolResult {
	state.mu.Lock()
	sessionID := state.Policy.SessionID
	state.mu.Unlock()

	if hook, interval := s.getActivityHook(); hook != nil && strings.TrimSpace(sessionID) != "" {
		hook(sessionID)
		ticker := s.clock.NewTicker(interval)
		stopCh := make(chan struct{})
		doneCh := make(chan struct{})
		go func() {
			defer close(doneCh)
			defer ticker.Stop()
			for {
				select {
				case <-stopCh:
					return
				case <-ctx.Done():
					return
				case <-ticker.C():
					hook(sessionID)
				}
			}
		}()
		defer func() {
			close(stopCh)
			<-doneCh
			hook(sessionID)
		}()
	}

	var rawOutput string
	var isErr bool

	if spec, ok := s.registry.Lookup(name); ok {
		state.mu.Lock()
		prof := rsProfileCopy(state.Profile)
		state.mu.Unlock()
		if _, enabled := spec.BuildDefinition(prof); !enabled {
			return CallToolResult{
				Content: []ContentBlock{{Type: "text", Text: fmt.Sprintf("tool %q is disabled for this session profile", name)}},
				IsError: true,
			}
		}
		rawOutput, isErr = spec.Handler(ctx, s, state, rawArgs)
	} else {
		rawOutput, isErr = fmt.Sprintf("unknown tool %q", name), true
	}

	finalText, spillErr := s.spillAndTruncate(ctx, state, name, rawOutput)
	if spillErr != nil {
		return CallToolResult{
			Content: []ContentBlock{{Type: "text", Text: fmt.Sprintf("output persistence failed: %v", spillErr)}},
			IsError: true,
		}
	}
	return CallToolResult{
		Content: []ContentBlock{{Type: "text", Text: finalText}},
		IsError: isErr,
	}
}

func (s *Server) spillAndTruncate(ctx context.Context, state *SessionState, toolName, rawOut string) (string, error) {
	state.mu.Lock()
	sessionID := state.Policy.SessionID
	turnSeq := state.TurnSeq
	maxLines := state.Profile.ToolPreset.ToolOutputMaxLines
	state.mu.Unlock()

	var blobSHA string
	nowUnix := s.clock.Now().Unix()
	if len(rawOut) > blobs.ZstdThresholdBytes {
		if s.blobs == nil {
			return "", errors.New("mcp: blob store required to spill tool output > 16 KiB")
		}
		rec, err := s.blobs.PutBytes(ctx, []byte(rawOut), "text/plain")
		if err != nil {
			return "", fmt.Errorf("spill blob: %w", err)
		}
		if s.db != nil {
			if err := s.db.RecordAttachment(ctx, rec, nowUnix); err != nil {
				return "", fmt.Errorf("record attachment: %w", err)
			}
		}
		blobSHA = rec.SHA256
	}

	result := truncateOutput(rawOut, maxLines, blobSHA)

	if s.db != nil && blobSHA != "" {
		summary := procutil.TruncateUTF8Bytes(fmt.Sprintf("%s output (%d bytes)", toolName, len(rawOut)), db.MaxEventSummaryBytes)
		shaCopy := blobSHA
		if _, err := s.db.InsertEvent(ctx, db.EventRecord{
			SessionID:         sessionID,
			TurnSeq:           turnSeq,
			Layer:             2,
			Kind:              "tool_group",
			SummaryText:       summary,
			PayloadBlobSHA256: &shaCopy,
			CreatedAt:         nowUnix,
		}); err != nil {
			return "", fmt.Errorf("insert tool spill event: %w", err)
		}
	}
	return result, nil
}

func truncateOutput(rawOut string, maxLines int, blobSHA string) string {
	if rawOut == "" {
		return ""
	}
	lines := strings.Split(rawOut, "\n")
	if strings.HasSuffix(rawOut, "\n") && len(lines) > 0 {
		lines = lines[:len(lines)-1]
	}
	omitted := 0
	joined := rawOut
	if maxLines > 0 && len(lines) > maxLines {
		headCount := maxLines / 2
		tailCount := maxLines - headCount
		omitted = len(lines) - headCount - tailCount
		banner := formatTruncationBanner(omitted, len(rawOut), blobSHA)
		out := make([]string, 0, headCount+1+tailCount)
		out = append(out, lines[:headCount]...)
		out = append(out, banner)
		out = append(out, lines[len(lines)-tailCount:]...)
		joined = strings.Join(out, "\n")
	}
	if len(joined) > blobs.ZstdThresholdBytes {
		banner := formatTruncationBanner(omitted, len(rawOut), blobSHA)
		budget := blobs.ZstdThresholdBytes - len(banner) - 2
		if budget < 0 {
			budget = 0
		}
		headBudget := budget / 2
		tailBudget := budget - headBudget
		head := procutil.TruncateUTF8Bytes(joined, headBudget)
		tail := procutil.SuffixUTF8Bytes(joined, tailBudget)
		return head + "\n" + banner + "\n" + tail
	}
	return joined
}

func formatTruncationBanner(omittedLines, totalBytes int, blobSHA string) string {
	if blobSHA != "" {
		return fmt.Sprintf("[Truncated %d lines (%d bytes); full output stored in cas:sha256:%s]", omittedLines, totalBytes, blobSHA)
	}
	return fmt.Sprintf("[Truncated %d lines (%d bytes)]", omittedLines, totalBytes)
}

func decodeStrictArgs(raw json.RawMessage, dst any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("missing tool arguments")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid tool arguments: %w", err)
	}
	return nil
}

func rsProfileCopy(p config.ModelBehaviorProfile) config.ModelBehaviorProfile {
	return p
}
