package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/oklog/ulid/v2"
)

// HandoffCommand describes a human-run instruction inside ace_request_handoff.
type HandoffCommand struct {
	Cmd       string `json:"cmd"`
	HostHint  string `json:"host_hint,omitempty"`
	Copyable  bool   `json:"copyable"`
	RiskBadge string `json:"risk_badge"`
}

// VerifyProbe describes an optional Read-Only probe attached to a HandoffCard.
type VerifyProbe struct {
	Cmd        string `json:"cmd"`
	Backend    string `json:"backend,omitempty"`
	LockClass  string `json:"lock_class,omitempty"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
}

// QuickReply describes one context-specific button inside ace_request_handoff.
type QuickReply struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	ReplyText      string `json:"reply_text"`
	Intent         string `json:"intent"`
	ActionMode     string `json:"action_mode"`
	RunVerifyProbe bool   `json:"run_verify_probe"`
}

// HandoffCardPayload is the validated schema stored in handoff_cards.card_json.
type HandoffCardPayload struct {
	CardID       string           `json:"card_id"`
	Title        string           `json:"title"`
	Reason       string           `json:"reason"`
	Commands     []HandoffCommand `json:"commands,omitempty"`
	VerifyProbe  *VerifyProbe     `json:"verify_probe,omitempty"`
	QuickReplies []QuickReply     `json:"quick_replies"`
}

func handoffInputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"title":  map[string]any{"type": "string", "maxLength": MaxHandoffTitleRunes},
			"reason": map[string]any{"type": "string"},
			"commands": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"cmd":        map[string]any{"type": "string"},
						"host_hint":  map[string]any{"type": "string"},
						"copyable":   map[string]any{"type": "boolean"},
						"risk_badge": map[string]any{"type": "string", "enum": []string{"privileged_or_destructive", "standard"}},
					},
					"required": []string{"cmd"},
				},
			},
			"verify_probe": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"cmd":         map[string]any{"type": "string"},
					"backend":     map[string]any{"type": "string", "enum": []string{"default", "local", "offload"}},
					"lock_class":  map[string]any{"type": "string"},
					"timeout_sec": map[string]any{"type": "integer", "minimum": 1},
				},
				"required": []string{"cmd"},
			},
			"quick_replies": map[string]any{
				"type":     "array",
				"minItems": 2,
				"maxItems": 4,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":               map[string]any{"type": "string"},
						"label":            map[string]any{"type": "string", "maxLength": MaxQuickReplyLabelRunes},
						"reply_text":       map[string]any{"type": "string"},
						"intent":           map[string]any{"type": "string", "enum": []string{"confirm", "error", "defer", "branch"}},
						"action_mode":      map[string]any{"type": "string", "enum": []string{"send", "prefill_input"}},
						"run_verify_probe": map[string]any{"type": "boolean"},
					},
					"required": []string{"id", "label", "reply_text", "intent", "action_mode"},
				},
			},
		},
		"required": []string{"title", "reason", "quick_replies"},
	}
}

// ClassifyCommandRisk server-side classifies a human-facing handoff command.
// Any client-supplied risk_badge is always ignored.
func ClassifyCommandRisk(cmd string) string {
	lower := strings.ToLower(cmd)
	if strings.Contains(lower, "| sh") || strings.Contains(lower, "| bash") ||
		strings.Contains(lower, "| zsh") || strings.Contains(lower, "| dash") ||
		strings.Contains(lower, "| sudo") || strings.Contains(lower, "|sh") ||
		strings.Contains(lower, "|bash") || strings.Contains(lower, "|zsh") ||
		strings.Contains(lower, "|dash") || strings.Contains(lower, "|sudo") {
		return "privileged_or_destructive"
	}
	for _, tok := range strings.Fields(lower) {
		clean := strings.Trim(tok, ";&|()\"'")
		if idx := strings.LastIndexByte(clean, '/'); idx >= 0 {
			clean = clean[idx+1:]
		}
		switch clean {
		case "sudo", "su", "pkexec", "doas", "run0", "rm", "rmdir", "dd",
			"reboot", "shutdown", "poweroff", "systemctl", "chmod", "chown", "mount", "umount":
			return "privileged_or_destructive"
		default:
			if strings.HasPrefix(clean, "mkfs") {
				return "privileged_or_destructive"
			}
		}
	}
	return "standard"
}

func (s *Server) toolRequestHandoff(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Title        string           `json:"title"`
		Reason       string           `json:"reason"`
		Commands     []HandoffCommand `json:"commands"`
		VerifyProbe  *VerifyProbe     `json:"verify_probe"`
		QuickReplies []QuickReply     `json:"quick_replies"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}

	title := strings.TrimSpace(args.Title)
	if title == "" {
		return "ace_request_handoff: title is required", true
	}
	if utf8.RuneCountInString(title) > MaxHandoffTitleRunes {
		return fmt.Sprintf("ace_request_handoff: title exceeds %d runes", MaxHandoffTitleRunes), true
	}
	if strings.TrimSpace(args.Reason) == "" {
		return "ace_request_handoff: reason is required", true
	}
	if len(args.QuickReplies) < 2 || len(args.QuickReplies) > 4 {
		return fmt.Sprintf("ace_request_handoff: quick_replies count must be 2..4, got %d", len(args.QuickReplies)), true
	}

	seenReplyID := make(map[string]bool, len(args.QuickReplies))
	for i, qr := range args.QuickReplies {
		if strings.TrimSpace(qr.ID) == "" {
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].id is empty", i), true
		}
		if seenReplyID[qr.ID] {
			return fmt.Sprintf("ace_request_handoff: duplicate quick_replies id %q", qr.ID), true
		}
		seenReplyID[qr.ID] = true

		if strings.TrimSpace(qr.Label) == "" {
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].label must not be blank", i), true
		}
		labelLen := utf8.RuneCountInString(qr.Label)
		if labelLen < 1 || labelLen > MaxQuickReplyLabelRunes {
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].label length %d must be 1..%d runes", i, labelLen, MaxQuickReplyLabelRunes), true
		}
		if strings.TrimSpace(qr.ReplyText) == "" {
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].reply_text is empty", i), true
		}
		switch qr.Intent {
		case "confirm", "error", "defer", "branch":
		default:
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].intent %q invalid", i, qr.Intent), true
		}
		switch qr.ActionMode {
		case "send", "prefill_input":
		default:
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].action_mode %q invalid", i, qr.ActionMode), true
		}
		if qr.RunVerifyProbe && (qr.Intent != "confirm" || qr.ActionMode != "send") {
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].run_verify_probe allowed only when intent==\"confirm\" and action_mode==\"send\"", i), true
		}
		if qr.RunVerifyProbe && args.VerifyProbe == nil {
			return fmt.Sprintf("ace_request_handoff: quick_replies[%d].run_verify_probe requires verify_probe", i), true
		}
	}

	// Validate commands non-empty and always overwrite risk_badge server-side.
	commands := make([]HandoffCommand, len(args.Commands))
	for i, c := range args.Commands {
		if strings.TrimSpace(c.Cmd) == "" {
			return fmt.Sprintf("ace_request_handoff: commands[%d].cmd is required", i), true
		}
		c.RiskBadge = ClassifyCommandRisk(c.Cmd)
		commands[i] = c
	}

	state.mu.Lock()
	pctx := state.Policy
	turnSeq := state.TurnSeq
	state.mu.Unlock()

	// Policy Broker Check #1: validate verify_probe fields and cmd BEFORE inserting any handoff_cards row.
	if args.VerifyProbe != nil {
		if strings.TrimSpace(args.VerifyProbe.Cmd) == "" {
			return "ace_request_handoff: verify_probe.cmd is required", true
		}
		if _, _, verr := validateBackendAndLockClass(args.VerifyProbe.Backend, args.VerifyProbe.LockClass); verr != nil {
			return "ace_request_handoff: verify_probe " + verr.Error(), true
		}
		if args.VerifyProbe.TimeoutSec <= 0 {
			return "ace_request_handoff: verify_probe.timeout_sec must be > 0", true
		}
		if _, err := s.policy.ValidateReadOnlyProbe(pctx, args.VerifyProbe.Cmd); err != nil {
			return fmt.Sprintf("ace_request_handoff: verify_probe rejected by policy: %v", err), true
		}
	}

	cardID := ulid.Make().String()
	card := HandoffCardPayload{
		CardID:       cardID,
		Title:        title,
		Reason:       args.Reason,
		Commands:     commands,
		VerifyProbe:  args.VerifyProbe,
		QuickReplies: args.QuickReplies,
	}
	cardJSONBytes, err := json.Marshal(card)
	if err != nil {
		return fmt.Sprintf("ace_request_handoff: marshal card: %v", err), true
	}
	cardJSON := string(cardJSONBytes)
	nowUnix := s.clock.Now().Unix()

	var seq int64
	if s.db != nil {
		tx, err := s.db.Writer().BeginTx(ctx, nil)
		if err != nil {
			return fmt.Sprintf("ace_request_handoff: begin tx: %v", err), true
		}
		rollback := func(primary error) (string, bool) {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				return fmt.Sprintf("ace_request_handoff: %v (rollback: %v)", primary, rerr), true
			}
			return fmt.Sprintf("ace_request_handoff: %v", primary), true
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE handoff_cards
			SET status = 'expired', resolved_at = ?
			WHERE session_id = ? AND status = 'pending';`,
			nowUnix, pctx.SessionID,
		); err != nil {
			return rollback(fmt.Errorf("expire prior handoff_cards: %w", err))
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO handoff_cards(id, session_id, status, card_json, created_at)
			VALUES (?, ?, 'pending', ?, ?);`,
			cardID, pctx.SessionID, cardJSON, nowUnix,
		); err != nil {
			return rollback(fmt.Errorf("insert handoff_card: %w", err))
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET attention_state = 'handoff', attention_summary = ?, updated_at = ?
			WHERE id = ?;`,
			title, nowUnix, pctx.SessionID,
		); err != nil {
			return rollback(fmt.Errorf("update session attention_state: %w", err))
		}
		seq, err = s.db.InsertEventTx(ctx, tx, db.EventRecord{
			SessionID:   pctx.SessionID,
			TurnSeq:     turnSeq,
			Layer:       1,
			Kind:        "handoff_card",
			SummaryText: title,
			PayloadJSON: &cardJSON,
			CreatedAt:   nowUnix,
		})
		if err != nil {
			return rollback(fmt.Errorf("insert event: %w", err))
		}
		if err := tx.Commit(); err != nil {
			return fmt.Sprintf("ace_request_handoff: commit tx: %v", err), true
		}
	}

	if s.events != nil {
		s.events.Publish(EventNotification{
			Seq:       seq,
			SessionID: pctx.SessionID,
			TurnSeq:   turnSeq,
			Kind:      "handoff_card",
			Summary:   title,
			Payload:   cardJSON,
		})
	}

	respBytes, err := json.Marshal(map[string]any{
		"card_id":  cardID,
		"status":   "pending",
		"commands": commands,
	})
	if err != nil {
		return fmt.Sprintf("ace_request_handoff: marshal response: %v", err), true
	}
	return string(respBytes), false
}

func (s *Server) toolFactAppend(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Entry       string `json:"entry"`
		Scope       string `json:"scope,omitempty"`
		Cue         string `json:"cue,omitempty"`
		EvidenceRef string `json:"evidence_ref,omitempty"`
		Kind        string `json:"kind,omitempty"`
		Confidence  string `json:"confidence,omitempty"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}
	scope := strings.ToLower(strings.TrimSpace(args.Scope))
	switch scope {
	case "", "project", "global":
	default:
		return fmt.Sprintf("ace_fact_append: invalid scope %q (must be \"project\" or \"global\")", args.Scope), true
	}

	state.mu.Lock()
	pctx := state.Policy
	interactive := state.Interactive
	state.mu.Unlock()

	kopts := s.knowledgeOpts
	if kopts.Clock == nil {
		kopts.Clock = s.clock
	}
	meta := knowledge.FactMetadata{
		Cue:         args.Cue,
		EvidenceRef: args.EvidenceRef,
		Kind:        args.Kind,
		Confidence:  args.Confidence,
	}

	if scope == "global" {
		if !interactive {
			return "ace_fact_append: scope=global is only permitted in interactive sessions", true
		}
		kdir := strings.TrimSpace(s.knowledgeDir)
		if kdir == "" {
			return "ace_fact_append: global knowledge directory is not configured", true
		}
		id, err := knowledge.AppendStructuredGlobalFact(ctx, kdir, args.Entry, meta, kopts)
		if err != nil {
			return fmt.Sprintf("ace_fact_append: %v", err), true
		}
		b, merr := json.Marshal(map[string]string{
			"fact_id": id,
			"scope":   "global",
			"path":    knowledge.GlobalFactsFileName,
		})
		if merr != nil {
			return fmt.Sprintf("ace_fact_append: marshal result: %v", merr), true
		}
		return string(b), false
	}

	if pctx.PrimaryProjectID == nil || *pctx.PrimaryProjectID == "" {
		return "ace_fact_append: refused on Projectless General session (no git repository)", true
	}
	sha, err := knowledge.AppendStructuredFact(ctx, pctx.WorktreePath, args.Entry, meta, kopts)
	if err != nil {
		return fmt.Sprintf("ace_fact_append: %v", err), true
	}
	b, merr := json.Marshal(map[string]string{
		"commit_sha": sha,
		"path":       knowledge.FactsFileRelPath,
	})
	if merr != nil {
		return fmt.Sprintf("ace_fact_append: marshal result: %v", merr), true
	}
	return string(b), false
}
