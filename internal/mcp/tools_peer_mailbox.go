package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
)

// PeerMailboxProvider is the consumer-defined interface allowing internal/mcp to dispatch
// peer mailbox sends and inbox reads without importing internal/flow.
type PeerMailboxProvider interface {
	SendPeerMessage(ctx context.Context, callerSessionID, runID, fromNodeID, toNodeID, verdict, body string, maxRoundTrips int) (db.PeerMailboxMessage, error)
	ReadPeerMailbox(ctx context.Context, callerSessionID, runID, nodeID, sinceID string, limit int) ([]db.PeerMailboxMessage, error)
}

// PeerInboxResponse is the serialized JSON response returned by ace_peer_inbox.
type PeerInboxResponse struct {
	Messages    []db.PeerMailboxMessage `json:"messages"`
	NextSinceID string                  `json:"next_since_id"`
}

func (s *Server) registerPeerMailboxTools() error {
	specs := []ToolSpec{
		{
			Name: "ace_peer_send",
			BuildDefinition: func(_ config.ModelBehaviorProfile) (ToolDefinition, bool) {
				return ToolDefinition{
					Name:        "ace_peer_send",
					Description: "Send a bounded peer mailbox message to another node in the same Flow run. Sender identity (run_id, from_node_id) is derived solely from the authenticated session.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"to_node_id": map[string]any{
								"type":        "string",
								"description": "Target peer node ID within the same Flow run.",
							},
							"body": map[string]any{
								"type":        "string",
								"description": "Non-empty UTF-8 message body (<= 16 KiB, no invisible Unicode control characters).",
							},
							"verdict": map[string]any{
								"type":        "string",
								"enum":        []string{"GO", "CONDITIONAL_GO", "NO_GO"},
								"description": "Optional structured review verdict; omit when sending a regular message.",
							},
						},
						"required":             []string{"to_node_id", "body"},
						"additionalProperties": false,
					},
				}, true
			},
			Handler: func(ctx context.Context, srv *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return srv.toolPeerSend(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_peer_inbox",
			BuildDefinition: func(_ config.ModelBehaviorProfile) (ToolDefinition, bool) {
				return ToolDefinition{
					Name:        "ace_peer_inbox",
					Description: "Read incoming peer mailbox messages addressed to this Flow worker node in ascending ID order. Node identity is derived solely from the authenticated session.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"since_id": map[string]any{
								"type":        "string",
								"description": "Optional exclusive cursor returning only messages with id > since_id.",
							},
							"limit": map[string]any{
								"type":        "integer",
								"minimum":     1,
								"maximum":     db.MaxPeerMailboxListLimit,
								"description": "Maximum number of messages to return (default 50, max 200).",
							},
						},
						"additionalProperties": false,
					},
				}, true
			},
			Handler: func(ctx context.Context, srv *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return srv.toolPeerInbox(ctx, state, rawArgs)
			},
		},
	}
	for _, spec := range specs {
		if _, exists := s.registry.Lookup(spec.Name); exists {
			continue
		}
		if err := s.registry.Register(spec); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) toolPeerSend(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	provider := s.peerMailboxProvider()
	if provider == nil {
		return "ace_peer_send: peer mailbox provider is not configured", true
	}
	state.mu.Lock()
	callerSessionID := strings.TrimSpace(state.Policy.SessionID)
	runID := strings.TrimSpace(state.FlowRunID)
	fromNodeID := strings.TrimSpace(state.FlowNodeID)
	state.mu.Unlock()
	if callerSessionID == "" || runID == "" || fromNodeID == "" {
		return "ace_peer_send: authenticated flow worker identity (session_id, flow_run_id, flow_node_id) is required", true
	}

	var args struct {
		ToNodeID string `json:"to_node_id"`
		Body     string `json:"body"`
		Verdict  string `json:"verdict,omitempty"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return fmt.Sprintf("ace_peer_send: %v", err), true
	}
	toNodeID := strings.TrimSpace(args.ToNodeID)
	if toNodeID == "" {
		return "ace_peer_send: to_node_id is required", true
	}
	if toNodeID == fromNodeID {
		return "ace_peer_send: cannot send peer message to self", true
	}
	if !utf8.ValidString(args.Body) {
		return "ace_peer_send: body must be valid UTF-8", true
	}
	if strings.TrimSpace(args.Body) == "" {
		return "ace_peer_send: body must be non-empty", true
	}
	if len(args.Body) > db.MaxPeerMailboxBodyBytes {
		return fmt.Sprintf("ace_peer_send: body exceeds %d bytes", db.MaxPeerMailboxBodyBytes), true
	}
	verdict := strings.ToUpper(strings.TrimSpace(args.Verdict))
	if !db.IsValidPeerMailboxVerdict(verdict) {
		return fmt.Sprintf("ace_peer_send: invalid verdict %q (must be GO, CONDITIONAL_GO, or NO_GO)", args.Verdict), true
	}

	msg, err := provider.SendPeerMessage(ctx, callerSessionID, runID, fromNodeID, toNodeID, verdict, args.Body, 0)
	if err != nil {
		return fmt.Sprintf("ace_peer_send: %v", err), true
	}
	out, merr := json.Marshal(msg)
	if merr != nil {
		return fmt.Sprintf("ace_peer_send: marshal result: %v", merr), true
	}
	return string(out), false
}

func (s *Server) toolPeerInbox(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	provider := s.peerMailboxProvider()
	if provider == nil {
		return "ace_peer_inbox: peer mailbox provider is not configured", true
	}
	state.mu.Lock()
	callerSessionID := strings.TrimSpace(state.Policy.SessionID)
	runID := strings.TrimSpace(state.FlowRunID)
	nodeID := strings.TrimSpace(state.FlowNodeID)
	state.mu.Unlock()
	if callerSessionID == "" || runID == "" || nodeID == "" {
		return "ace_peer_inbox: authenticated flow worker identity (session_id, flow_run_id, flow_node_id) is required", true
	}

	var args struct {
		SinceID string `json:"since_id,omitempty"`
		Limit   int    `json:"limit,omitempty"`
	}
	if len(bytes.TrimSpace(rawArgs)) > 0 {
		if err := decodeStrictArgs(rawArgs, &args); err != nil {
			return fmt.Sprintf("ace_peer_inbox: %v", err), true
		}
	}
	if args.Limit < 0 {
		return "ace_peer_inbox: limit must be >= 1", true
	}
	sinceID := strings.TrimSpace(args.SinceID)
	msgs, err := provider.ReadPeerMailbox(ctx, callerSessionID, runID, nodeID, sinceID, args.Limit)
	if err != nil {
		return fmt.Sprintf("ace_peer_inbox: %v", err), true
	}
	if msgs == nil {
		msgs = make([]db.PeerMailboxMessage, 0)
	}
	nextSince := sinceID
	if len(msgs) > 0 {
		nextSince = msgs[len(msgs)-1].ID
	}
	out, merr := json.Marshal(PeerInboxResponse{
		Messages:    msgs,
		NextSinceID: nextSince,
	})
	if merr != nil {
		return fmt.Sprintf("ace_peer_inbox: marshal result: %v", merr), true
	}
	return string(out), false
}
