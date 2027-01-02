package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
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
		if serr := db.SyncBlobRefsTx(ctx, tx, db.BlobRefOwnerHandoffCard, cardID, []string{cardJSON}, nowUnix); serr != nil {
			return rollback(fmt.Errorf("sync handoff_card blob refs: %w", serr))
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

	// Enqueue the committed card into the daemon notification outbox so humans are notified
	// even when no UI session is subscribed. Enqueue failures never fail the tool call.
	if s.handoffOutbox != nil {
		projectID := ""
		if pctx.PrimaryProjectID != nil {
			projectID = strings.TrimSpace(*pctx.PrimaryProjectID)
		}
		if oerr := s.handoffOutbox(ctx, pctx.SessionID, cardID, projectID, card); oerr != nil {
			log.Printf("mcp: enqueue handoff outbox session=%s card=%s: %v", pctx.SessionID, cardID, oerr)
		}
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
		var nerr error
		meta, nerr = normalizeFactMetadataForAppend(args.Entry, meta)
		if nerr != nil {
			return fmt.Sprintf("ace_fact_append: %v", nerr), true
		}
		id, err := knowledge.AppendStructuredGlobalFact(ctx, kdir, args.Entry, meta, kopts)
		if err != nil {
			return fmt.Sprintf("ace_fact_append: %v", err), true
		}
		s.recordAppendedFactKnowledgeItem(ctx, "global", nil, args.Entry, meta, knowledge.GlobalFactsFileName)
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
	var nerr error
	meta, nerr = normalizeFactMetadataForAppend(args.Entry, meta)
	if nerr != nil {
		return fmt.Sprintf("ace_fact_append: %v", nerr), true
	}
	sha, err := knowledge.AppendStructuredFact(ctx, pctx.WorktreePath, args.Entry, meta, kopts)
	if err != nil {
		return fmt.Sprintf("ace_fact_append: %v", err), true
	}
	pid := strings.TrimSpace(*pctx.PrimaryProjectID)
	s.recordAppendedFactKnowledgeItem(ctx, "project:"+pid, &pid, args.Entry, meta, knowledge.FactsFileRelPath)
	b, merr := json.Marshal(map[string]string{
		"commit_sha": sha,
		"path":       knowledge.FactsFileRelPath,
	})
	if merr != nil {
		return fmt.Sprintf("ace_fact_append: marshal result: %v", merr), true
	}
	return string(b), false
}

func normalizeFactMetadataForAppend(entry string, meta knowledge.FactMetadata) (knowledge.FactMetadata, error) {
	meta.Cue = strings.TrimSpace(meta.Cue)
	if meta.Cue != "" && strings.ContainsAny(meta.Cue, "*/") && !knowledge.IsPathGatedFactCue(meta.Cue) {
		if _, err := knowledge.FormatStructuredFact(entry, meta); err != nil {
			return knowledge.FactMetadata{}, err
		}
		meta.Cue = ""
	}
	return meta, nil
}

func (s *Server) recordAppendedFactKnowledgeItem(
	ctx context.Context,
	scope string,
	projectID *string,
	entry string,
	meta knowledge.FactMetadata,
	storageRef string,
) {
	if s.db == nil || ctx.Err() != nil {
		return
	}
	cue := strings.TrimSpace(meta.Cue)
	if cue != "" && strings.ContainsAny(cue, "*/") && !knowledge.IsPathGatedFactCue(cue) {
		cue = ""
		meta.Cue = ""
	} else {
		meta.Cue = cue
	}
	formatted, err := knowledge.FormatStructuredFact(entry, meta)
	if err != nil {
		log.Printf("mcp: format fact for knowledge_items tracking (%s): %v", scope, err)
		return
	}
	canonicalLine := "- " + formatted
	sum := sha256.Sum256([]byte(canonicalLine))
	contentSHA := hex.EncodeToString(sum[:])
	itemID := "fact:" + contentSHA[:16]

	itemKind := "always_on_fact"
	cueOrPathsJSON := "[]"
	if cue != "" {
		if knowledge.IsPathGatedFactCue(cue) {
			itemKind = "path_gated_fact"
		}
		cueBytes, merr := json.Marshal([]string{cue})
		if merr != nil {
			log.Printf("mcp: marshal cue_or_paths_json for %s: %v", itemID, merr)
			return
		}
		cueOrPathsJSON = string(cueBytes)
	}

	anchorSrc := strings.TrimSpace(entry)
	if cue != "" {
		anchorSrc += " " + cue
	}
	anchors := knowledge.ExtractAnchorTokens(anchorSrc)
	if anchors == nil {
		anchors = []string{}
	}
	anchorBytes, merr := json.Marshal(anchors)
	if merr != nil {
		log.Printf("mcp: marshal anchor_tokens_json for %s: %v", itemID, merr)
		return
	}

	curEpoch, eerr := s.db.GetActivityEpoch(ctx, scope)
	if eerr != nil {
		if !errors.Is(eerr, context.Canceled) && !errors.Is(eerr, context.DeadlineExceeded) {
			log.Printf("mcp: get activity epoch for fact %s (%s): %v", itemID, scope, eerr)
		}
		curEpoch = 0
	}

	nowUnix := s.clock.Now().Unix()
	item := db.KnowledgeItem{
		ID:               itemID,
		Scope:            scope,
		ProjectID:        projectID,
		ItemKind:         itemKind,
		Origin:           "manual",
		StorageRef:       storageRef,
		ContentSHA256:    contentSHA,
		Title:            procutil.TruncateUTF8Bytes(strings.TrimSpace(entry), 120),
		Content:          canonicalLine,
		CueOrPathsJSON:   cueOrPathsJSON,
		AnchorTokensJSON: string(anchorBytes),
		Pinned:           false,
		Status:           "active",
		CreatedEpoch:     curEpoch,
		CreatedAt:        nowUnix,
		UpdatedAt:        nowUnix,
	}
	if uerr := s.db.UpsertKnowledgeItem(ctx, item); uerr != nil {
		if !errors.Is(uerr, context.Canceled) && !errors.Is(uerr, context.DeadlineExceeded) {
			log.Printf("mcp: upsert knowledge_item for fact %s (%s): %v", itemID, scope, uerr)
		}
	}
}

// SettingsPatchRequest carries an ace_settings_update request to WorkspaceAdminController.
type SettingsPatchRequest struct {
	Theme                         *string                                 `json:"theme,omitempty"`
	UILanguage                    *string                                 `json:"ui_language,omitempty"`
	AgentLanguage                 *string                                 `json:"agent_language,omitempty"`
	DefaultMode                   *string                                 `json:"default_mode,omitempty"`
	DefaultUnattended             *bool                                   `json:"default_unattended,omitempty"`
	SendKey                       *string                                 `json:"send_key,omitempty"`
	ThinkingDisplay               *string                                 `json:"thinking_display,omitempty"`
	FontScale                     *string                                 `json:"font_scale,omitempty"`
	CodeWrap                      *bool                                   `json:"code_wrap,omitempty"`
	HideFlowSessions              *bool                                   `json:"hide_flow_sessions,omitempty"`
	NotifyBrowser                 *bool                                   `json:"notify_browser,omitempty"`
	NotifySound                   *bool                                   `json:"notify_sound,omitempty"`
	NotifyLevel                   *string                                 `json:"notify_level,omitempty"`
	NotifyDetail                  *string                                 `json:"notify_detail,omitempty"`
	MaxWarmWorkers                *int                                    `json:"max_warm_workers,omitempty"`
	LightConcurrency              *int                                    `json:"light_concurrency,omitempty"`
	HeavyConcurrency              *int                                    `json:"heavy_concurrency,omitempty"`
	FlowSessionRetentionHours     *int                                    `json:"flow_session_retention_hours,omitempty"`
	FlowNodeRetentionHours        *int                                    `json:"flow_node_retention_hours,omitempty"`
	FlowNodeAutoDismissHours      *int                                    `json:"flow_node_auto_dismiss_hours,omitempty"`
	SessionAutoArchiveHours       *int                                    `json:"session_auto_archive_hours,omitempty"`
	ArchivedSessionRetentionHours *int                                    `json:"archived_session_retention_hours,omitempty"`
	SwarmRetentionHours           *int                                    `json:"swarm_retention_hours,omitempty"`
	SwarmMaxRetainedRuns          *int                                    `json:"swarm_max_retained_runs,omitempty"`
	BlobGCGraceHours              *int                                    `json:"blob_gc_grace_hours,omitempty"`
	CheckpointRetentionHours      *int                                    `json:"checkpoint_retention_hours,omitempty"`
	CacheRetentionHours           *int                                    `json:"cache_retention_hours,omitempty"`
	AutoAdjudicate                *bool                                   `json:"auto_adjudicate,omitempty"`
	FullAutoConsolidate           *bool                                   `json:"full_auto_consolidate,omitempty"`
	AutoMacroSynthesis            *bool                                   `json:"auto_macro_synthesis,omitempty"`
	PruneIdleEpochs               *int                                    `json:"prune_idle_epochs,omitempty"`
	ReviewSwarmEnabled            *bool                                   `json:"review_swarm_enabled,omitempty"`
	PlanSwarmReviewRounds         *int                                    `json:"plan_swarm_review_rounds,omitempty"`
	ImplSwarmReviewRounds         *int                                    `json:"impl_swarm_review_rounds,omitempty"`
	AutoTitleInterval             *int                                    `json:"auto_title_interval,omitempty"`
	PluginEnabled                 map[string]*bool                        `json:"plugin_enabled,omitempty"`
	FeatureModels                 map[string]*config.FeatureModelOverride `json:"feature_models,omitempty"`
	Reset                         bool                                    `json:"reset,omitempty"`
}

// ProjectUpsertRequest carries an ace_project_upsert request to WorkspaceAdminController.
// Pointer slices distinguish omitted fields (nil) from explicit empty slices ([]).
type ProjectUpsertRequest struct {
	ID                      string    `json:"id"`
	Monogram                string    `json:"monogram,omitempty"`
	CategoryGlyph           string    `json:"category_glyph,omitempty"`
	DisplayName             string    `json:"display_name,omitempty"`
	RootPath                string    `json:"root_path,omitempty"`
	AccentToken             string    `json:"accent_token,omitempty"`
	CapabilityTags          *[]string `json:"capability_tags,omitempty"`
	PinnedRank              *int      `json:"pinned_rank,omitempty"`
	DefaultLinkedProjectIDs *[]string `json:"default_linked_project_ids,omitempty"`
}

// ProjectConfigSetRequest carries an ace_project_config_set request to WorkspaceAdminController.
type ProjectConfigSetRequest struct {
	ProjectID string                    `json:"project_id"`
	RawTOML   *string                   `json:"raw_toml,omitempty"`
	Config    *config.ProjectRepoConfig `json:"config,omitempty"`
}

// SessionProjectsSetRequest carries an ace_session_projects_set request to WorkspaceAdminController.
type SessionProjectsSetRequest struct {
	CallerSessionID  string   `json:"caller_session_id,omitempty"`
	TargetSessionID  string   `json:"target_session_id,omitempty"`
	PrimaryProjectID *string  `json:"primary_project_id,omitempty"`
	HasPrimary       bool     `json:"has_primary,omitempty"`
	LinkedProjectIDs []string `json:"linked_project_ids,omitempty"`
	HasLinked        bool     `json:"has_linked,omitempty"`
}

// WorkspaceAdminController is the consumer-defined interface allowing internal/mcp to expose
// workspace settings, project registry, .ace/project.toml, and session-project controls
// without importing internal/server or internal/flow.
type WorkspaceAdminController interface {
	GetSettings(ctx context.Context) (any, error)
	UpdateSettings(ctx context.Context, req SettingsPatchRequest) (any, error)
	ListProjects(ctx context.Context) (any, error)
	UpsertProject(ctx context.Context, req ProjectUpsertRequest) (any, error)
	DeleteProject(ctx context.Context, projectID string) (any, error)
	GetProjectConfig(ctx context.Context, projectID string) (any, error)
	SetProjectConfig(ctx context.Context, req ProjectConfigSetRequest) (any, error)
	SetSessionProjects(ctx context.Context, req SessionProjectsSetRequest) (any, error)
}

type optionalJSON struct {
	set bool
	raw json.RawMessage
}

func (o *optionalJSON) UnmarshalJSON(data []byte) error {
	o.set = true
	o.raw = append(o.raw[:0], data...)
	return nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

type projectRepoConfigWire struct {
	Policy          repoPolicyConfigWire     `json:"policy"`
	SubsystemGlobs  map[string][]string      `json:"subsystem_globs"`
	Gates           []gateSpecWire           `json:"gates"`
	VisualChecks    []visualCheckSpecWire    `json:"visual_checks"`
	PostApplyProbes []postApplyProbeSpecWire `json:"post_apply_probes"`
}

type repoPolicyConfigWire struct {
	MaxSubsystemsPerWave int      `json:"max_subsystems_per_wave"`
	ReproduceBeforeFix   bool     `json:"reproduce_before_fix"`
	SensitiveGlobs       []string `json:"sensitive_globs"`
}

type gateSpecWire struct {
	Name      string `json:"name"`
	Cmd       string `json:"cmd"`
	Backend   string `json:"backend"`
	LockClass string `json:"lock_class"`
}

type visualCheckSpecWire struct {
	Name              string                `json:"name"`
	CaptureKind       string                `json:"capture_kind"`
	Backend           string                `json:"backend"`
	LockClass         string                `json:"lock_class"`
	Target            string                `json:"target"`
	TriggerGlobs      []string              `json:"trigger_globs"`
	Viewports         []string              `json:"viewports"`
	PresentationMode  string                `json:"presentation_mode"`
	BaselinePolicy    string                `json:"baseline_policy"`
	MaxPixelDiffRatio float64               `json:"max_pixel_diff_ratio"`
	OnInfraError      string                `json:"on_infra_error"`
	DOMInvariants     domInvariantsSpecWire `json:"dom_invariants"`
	VLMSelfInspect    bool                  `json:"vlm_self_inspect"`
	MaxVLMImages      int                   `json:"max_vlm_images"`
	VLMMaxDimensionPx int                   `json:"vlm_max_dimension_px"`
}

type domInvariantsSpecWire struct {
	NoHorizontalOverflow bool    `json:"no_horizontal_overflow"`
	MinTouchTargetPx     int     `json:"min_touch_target_px"`
	MinInlineControlPx   int     `json:"min_inline_control_px"`
	CheckClippedZeroSize bool    `json:"check_clipped_zero_size"`
	OSKNoOcclusion       bool    `json:"osk_no_occlusion"`
	MinWCAGContrast      float64 `json:"min_wcag_contrast"`
}

type postApplyProbeSpecWire struct {
	Name          string `json:"name"`
	PreCaptureCmd string `json:"pre_capture_cmd"`
	ApplyCmd      string `json:"apply_cmd"`
	ProbeCmd      string `json:"probe_cmd"`
	RollbackCmd   string `json:"rollback_cmd"`
	TimeoutSec    int    `json:"timeout_sec"`
}

func (w projectRepoConfigWire) toConfig() config.ProjectRepoConfig {
	out := config.ProjectRepoConfig{
		Policy: config.RepoPolicyConfig{
			MaxSubsystemsPerWave: w.Policy.MaxSubsystemsPerWave,
			ReproduceBeforeFix:   w.Policy.ReproduceBeforeFix,
			SensitiveGlobs:       w.Policy.SensitiveGlobs,
		},
		SubsystemGlobs: w.SubsystemGlobs,
	}
	if w.Gates != nil {
		out.Gates = make([]config.GateSpec, len(w.Gates))
		for i, g := range w.Gates {
			out.Gates[i] = config.GateSpec{
				Name:      g.Name,
				Cmd:       g.Cmd,
				Backend:   g.Backend,
				LockClass: g.LockClass,
			}
		}
	}
	if w.VisualChecks != nil {
		out.VisualChecks = make([]config.VisualCheckSpec, len(w.VisualChecks))
		for i, vc := range w.VisualChecks {
			out.VisualChecks[i] = config.VisualCheckSpec{
				Name:              vc.Name,
				CaptureKind:       vc.CaptureKind,
				Backend:           vc.Backend,
				LockClass:         vc.LockClass,
				Target:            vc.Target,
				TriggerGlobs:      vc.TriggerGlobs,
				Viewports:         vc.Viewports,
				PresentationMode:  vc.PresentationMode,
				BaselinePolicy:    vc.BaselinePolicy,
				MaxPixelDiffRatio: vc.MaxPixelDiffRatio,
				OnInfraError:      vc.OnInfraError,
				DOMInvariants: config.DOMInvariantsSpec{
					NoHorizontalOverflow: vc.DOMInvariants.NoHorizontalOverflow,
					MinTouchTargetPx:     vc.DOMInvariants.MinTouchTargetPx,
					MinInlineControlPx:   vc.DOMInvariants.MinInlineControlPx,
					CheckClippedZeroSize: vc.DOMInvariants.CheckClippedZeroSize,
					OSKNoOcclusion:       vc.DOMInvariants.OSKNoOcclusion,
					MinWCAGContrast:      vc.DOMInvariants.MinWCAGContrast,
				},
				VLMSelfInspect:    vc.VLMSelfInspect,
				MaxVLMImages:      vc.MaxVLMImages,
				VLMMaxDimensionPx: vc.VLMMaxDimensionPx,
			}
		}
	}
	if w.PostApplyProbes != nil {
		out.PostApplyProbes = make([]config.PostApplyProbeSpec, len(w.PostApplyProbes))
		for i, p := range w.PostApplyProbes {
			out.PostApplyProbes[i] = config.PostApplyProbeSpec{
				Name:          p.Name,
				PreCaptureCmd: p.PreCaptureCmd,
				ApplyCmd:      p.ApplyCmd,
				ProbeCmd:      p.ProbeCmd,
				RollbackCmd:   p.RollbackCmd,
				TimeoutSec:    p.TimeoutSec,
			}
		}
	}
	return out
}

func projectConfigObjectSchema() map[string]any {
	return map[string]any{
		"type":        "object",
		"description": "Structured ProjectRepoConfig object for .ace/project.toml (mutually exclusive with raw_toml).",
		"properties": map[string]any{
			"policy": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"max_subsystems_per_wave": map[string]any{"type": "integer", "minimum": 0},
					"reproduce_before_fix":    map[string]any{"type": "boolean"},
					"sensitive_globs":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				},
			},
			"subsystem_globs": map[string]any{
				"type":                 "object",
				"additionalProperties": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
			"gates": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name":       map[string]any{"type": "string"},
						"cmd":        map[string]any{"type": "string"},
						"backend":    map[string]any{"type": "string", "enum": []string{"default", "local", "offload"}},
						"lock_class": map[string]any{"type": "string"},
					},
					"required": []string{"name", "cmd"},
				},
			},
			"visual_checks": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name":                 map[string]any{"type": "string"},
						"capture_kind":         map[string]any{"type": "string", "enum": []string{"playwright", "wayland_sway", "android_avd", "headless_3d", "pdf_pages"}},
						"backend":              map[string]any{"type": "string", "enum": []string{"default", "local", "offload"}},
						"lock_class":           map[string]any{"type": "string"},
						"target":               map[string]any{"type": "string"},
						"trigger_globs":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"viewports":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"presentation_mode":    map[string]any{"type": "string", "enum": []string{"before_after", "gallery_pages", "sweep_matrix", "gate_summary_only"}},
						"baseline_policy":      map[string]any{"type": "string", "enum": []string{"base_sha_or_last_green", "none"}},
						"max_pixel_diff_ratio": map[string]any{"type": "number", "minimum": 0, "maximum": 1},
						"on_infra_error":       map[string]any{"type": "string", "enum": []string{"block_no_strike", "fail_with_strike"}},
						"dom_invariants": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"no_horizontal_overflow":  map[string]any{"type": "boolean"},
								"min_touch_target_px":     map[string]any{"type": "integer", "minimum": 0},
								"min_inline_control_px":   map[string]any{"type": "integer", "minimum": 0},
								"check_clipped_zero_size": map[string]any{"type": "boolean"},
								"osk_no_occlusion":        map[string]any{"type": "boolean"},
								"min_wcag_contrast":       map[string]any{"type": "number", "minimum": 0},
							},
						},
						"vlm_self_inspect":     map[string]any{"type": "boolean"},
						"max_vlm_images":       map[string]any{"type": "integer", "minimum": 0},
						"vlm_max_dimension_px": map[string]any{"type": "integer", "minimum": 0},
					},
					"required": []string{"name", "capture_kind", "target"},
				},
			},
			"post_apply_probes": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name":            map[string]any{"type": "string"},
						"pre_capture_cmd": map[string]any{"type": "string"},
						"apply_cmd":       map[string]any{"type": "string"},
						"probe_cmd":       map[string]any{"type": "string"},
						"rollback_cmd":    map[string]any{"type": "string"},
						"timeout_sec":     map[string]any{"type": "integer", "minimum": 1},
					},
					"required": []string{"name", "pre_capture_cmd", "apply_cmd", "probe_cmd", "rollback_cmd", "timeout_sec"},
				},
			},
		},
	}
}

func workspaceAdminToolSpecs() []ToolSpec {
	return []ToolSpec{
		{
			Name: "ace_settings_get",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isWorkspaceAdminPreset(profile) {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_settings_get",
					Description: "Inspect current user settings, feature model slots, available models, effective concurrency, and system info.",
					InputSchema: map[string]any{
						"type":       "object",
						"properties": map[string]any{},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolSettingsGet(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_settings_update",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isWorkspaceAdminPreset(profile) || profile.EditStrategy.Mode == edit.ModeReadOnly {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_settings_update",
					Description: "Update user settings (theme, ui_language, agent_language, default_mode, default_unattended, send_key, thinking_display, font_scale, code_wrap, hide_flow_sessions, notify_browser, notify_sound, notify_level, notify_detail, max_warm_workers, light_concurrency, heavy_concurrency, flow_session_retention_hours, flow_node_retention_hours, flow_node_auto_dismiss_hours, session_auto_archive_hours, archived_session_retention_hours, swarm_retention_hours, swarm_max_retained_runs, blob_gc_grace_hours, checkpoint_retention_hours, cache_retention_hours, auto_adjudicate, full_auto_consolidate, auto_macro_synthesis, prune_idle_epochs, review_swarm_enabled, plan_swarm_review_rounds, impl_swarm_review_rounds, auto_title_interval, plugin_enabled, feature_models) or reset all settings with reset=true.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"theme":              map[string]any{"type": "string", "enum": []string{"everforest-dark", "everforest-light", "catppuccin-mocha", "tokyo-night", "gruvbox-dark", "system"}},
							"ui_language":        map[string]any{"type": "string", "enum": []string{"auto", "en", "ja"}},
							"agent_language":     map[string]any{"type": "string", "enum": []string{"default", "en", "ja"}},
							"default_mode":       map[string]any{"type": "string", "enum": []string{"act", "ask_plan"}},
							"default_unattended": map[string]any{"type": "boolean"},
							"send_key":           map[string]any{"type": "string", "enum": []string{"enter", "ctrl_enter"}},
							"thinking_display":   map[string]any{"type": "string", "enum": []string{"collapse_on_reply", "always_expanded", "always_collapsed"}},
							"font_scale":         map[string]any{"type": "string", "enum": []string{"compact", "default", "comfortable"}},
							"code_wrap":          map[string]any{"type": "boolean"},
							"hide_flow_sessions": map[string]any{"type": "boolean"},
							"notify_browser":     map[string]any{"type": "boolean"},
							"notify_sound":       map[string]any{"type": "boolean"},
							"notify_level":       map[string]any{"type": "string", "enum": []string{"all", "attention", "critical"}},
							"notify_detail":      map[string]any{"type": "string", "enum": []string{"full", "summary", "minimal"}},
							"max_warm_workers":   map[string]any{"type": "integer", "minimum": 0},
							"light_concurrency":  map[string]any{"type": "integer", "minimum": 0},
							"heavy_concurrency":  map[string]any{"type": "integer", "minimum": 0},
							"flow_session_retention_hours": map[string]any{
								"type":        "integer",
								"minimum":     0,
								"maximum":     config.MaxUserFlowSessionRetentionHours,
								"description": "Hours to retain inactive flow worker sessions before purging (0 = default 72h).",
							},
							"flow_node_retention_hours": map[string]any{
								"type":        "integer",
								"minimum":     0,
								"maximum":     config.MaxUserFlowNodeRetentionHours,
								"description": "Hours to retain terminal flow nodes before purging (0 = default 168h).",
							},
							"flow_node_auto_dismiss_hours": map[string]any{
								"type":        "integer",
								"minimum":     0,
								"maximum":     config.MaxUserFlowNodeAutoDismissHours,
								"description": "Hours before unresolved failed/skipped flow nodes are auto-dismissed (0 = default 24h).",
							},
							"session_auto_archive_hours": map[string]any{
								"type":        "integer",
								"minimum":     0,
								"maximum":     config.MaxUserSessionAutoArchiveHours,
								"description": "Hours of inactivity before idle user sessions are auto-archived (0 = disabled).",
							},
							"archived_session_retention_hours": map[string]any{
								"type":        "integer",
								"minimum":     0,
								"maximum":     config.MaxUserArchivedSessionRetentionHours,
								"description": "Hours to retain archived sessions before auto-deleting them and their worktrees/scratch/blobs (0 = disabled).",
							},
							"swarm_retention_hours": map[string]any{
								"type":        "integer",
								"minimum":     0,
								"maximum":     config.MaxUserSwarmRetentionHours,
								"description": "Hours to retain terminal swarm runs before purging (0 = inherit config.toml [swarm].retention_hours, default 168h).",
							},
							"swarm_max_retained_runs": map[string]any{
								"type":        "integer",
								"minimum":     0,
								"maximum":     config.MaxUserSwarmMaxRetainedRuns,
								"description": "Maximum number of newest swarm runs to retain (0 inherits config.toml [swarm].max_retained_runs default 10; 1..500 deletes older finished runs).",
							},
							"blob_gc_grace_hours": map[string]any{
								"type":        "integer",
								"minimum":     0,
								"maximum":     config.MaxUserBlobGCGraceHours,
								"description": "Hours before unreferenced CAS blobs and orphaned blob files are garbage-collected (0 = default 336h / 14d).",
							},
							"checkpoint_retention_hours": map[string]any{
								"type":        "integer",
								"minimum":     0,
								"maximum":     config.MaxUserCheckpointRetentionHours,
								"description": "Hours to retain git checkpoint refs before GC (0 = inherit config.toml [ship].checkpoint_retention_days, default 168h / 7d).",
							},
							"cache_retention_hours": map[string]any{
								"type":        "integer",
								"minimum":     0,
								"maximum":     config.MaxUserCacheRetentionHours,
								"description": "Hours to retain build caches (Go cache, configured cache_prune_dirs) and orphaned scratch/runtime directories before pruning (0 = default 168h / 7d).",
							},
							"auto_adjudicate": map[string]any{
								"type":        "boolean",
								"description": "Enable automatic critic adjudication of pending knowledge proposals.",
							},
							"full_auto_consolidate": map[string]any{
								"type":        "boolean",
								"description": "Let the agent autonomously adjudicate and apply or reject all knowledge proposals without deferring to manual human confirmation, while keeping hard safety lints enforced.",
							},
							"auto_macro_synthesis": map[string]any{
								"type":        "boolean",
								"description": "Enable automatic synthesis of reusable tool macros from repeated commands.",
							},
							"prune_idle_epochs": map[string]any{
								"type":        "integer",
								"minimum":     0,
								"maximum":     1000,
								"description": "Idle activity epochs before archiving stale auto-generated knowledge items (0 = inherit config.toml; otherwise 10..1000).",
							},
							"review_swarm_enabled": map[string]any{
								"type":        "boolean",
								"description": "Enable multi-lens review swarms for review gates.",
							},
							"plan_swarm_review_rounds": map[string]any{
								"type":        "integer",
								"minimum":     config.SwarmReviewRoundsUnlimited,
								"maximum":     config.MaxSwarmReviewRounds,
								"description": "Planning Swarm review rounds (0 = skip plan review, 1..50 = max rounds, -1 = unlimited until 0 actionable findings remain; always stops early on 0 actionable findings).",
							},
							"impl_swarm_review_rounds": map[string]any{
								"type":        "integer",
								"minimum":     config.SwarmReviewRoundsUnlimited,
								"maximum":     config.MaxSwarmReviewRounds,
								"description": "Implementation review Swarm rounds (0 = skip review swarm, 1..50 = max rounds, -1 = unlimited until 0 actionable findings remain; always stops early on 0 actionable findings).",
							},
							"auto_title_interval": map[string]any{
								"type":        "integer",
								"minimum":     0,
								"maximum":     50,
								"description": "Interval of chat sends between automatic session title updates (0 disables auto-titling; N >= 1 updates the title on the 1st chat send and every N sends thereafter).",
							},
							"plugin_enabled": map[string]any{
								"type":        "object",
								"description": "Per-plugin enabled overrides keyed by plugin ID; pass true/false to override or null to clear.",
								"additionalProperties": map[string]any{
									"type": []string{"boolean", "null"},
								},
							},
							"feature_models": map[string]any{
								"type":        "object",
								"description": "Per-feature model override map keyed by slot ('chat', 'flow_agent', 'architect', 'review', 'swarm_lens', 'swarm_anchor', 'visual_inspect', 'flow_selector', 'handoff', 'adjudicator', 'reflect', 'side_session', 'auto_title'); pass null to reset a slot. Each slot supports primary model/effort, no_fallback (disable fallback), and up to 2 ordered fallbacks.",
								"additionalProperties": map[string]any{
									"type": []string{"object", "null"},
									"properties": map[string]any{
										"engine":           map[string]any{"type": "string"},
										"model":            map[string]any{"type": "string"},
										"behavior_profile": map[string]any{"type": "string"},
										"effort":           map[string]any{"type": "string", "description": "Effort level (low, medium, high, xhigh, max; empty string clears override)."},
										"no_fallback":      map[string]any{"type": "boolean", "description": "Explicitly disable all model fallbacks for this slot."},
										"fallbacks": map[string]any{
											"type":        "array",
											"maxItems":    config.MaxFeatureModelFallbacks,
											"description": "Up to 2 ordered fallback targets tried when the primary model fails or is quota-blocked.",
											"items": map[string]any{
												"type": "object",
												"properties": map[string]any{
													"engine":           map[string]any{"type": "string"},
													"model":            map[string]any{"type": "string"},
													"behavior_profile": map[string]any{"type": "string"},
													"effort":           map[string]any{"type": "string", "description": "Effort level (low, medium, high, xhigh, max; empty string clears override)."},
												},
											},
										},
									},
								},
							},
							"reset": map[string]any{"type": "boolean", "description": "Reset all user settings to defaults."},
						},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolSettingsUpdate(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_project_list",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isWorkspaceAdminPreset(profile) {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_project_list",
					Description: "List all registered projects including their root_path, monogram, accent_token, capability_tags, and default_linked_project_ids.",
					InputSchema: map[string]any{
						"type":       "object",
						"properties": map[string]any{},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolProjectList(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_project_upsert",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isWorkspaceAdminPreset(profile) || profile.EditStrategy.Mode == edit.ModeReadOnly {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_project_upsert",
					Description: "Create or update a registered project (including its default_linked_project_ids, capability_tags, display_name, root_path, monogram, accent_token, category_glyph, and pinned_rank).",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id":                         map[string]any{"type": "string", "description": "Unique project identifier."},
							"monogram":                   map[string]any{"type": "string"},
							"category_glyph":             map[string]any{"type": "string"},
							"display_name":               map[string]any{"type": "string"},
							"root_path":                  map[string]any{"type": "string"},
							"accent_token":               map[string]any{"type": "string"},
							"capability_tags":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"pinned_rank":                map[string]any{"type": "integer"},
							"default_linked_project_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						},
						"required": []string{"id"},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolProjectUpsert(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_project_delete",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isWorkspaceAdminPreset(profile) || profile.EditStrategy.Mode == edit.ModeReadOnly {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_project_delete",
					Description: "Delete a registered project by id.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id": map[string]any{"type": "string", "description": "Registered project ID to delete."},
						},
						"required": []string{"id"},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolProjectDelete(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_project_config_get",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isWorkspaceAdminPreset(profile) {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_project_config_get",
					Description: "Read <project.root_path>/.ace/project.toml (gates, visual_checks, subsystem_globs, policy, post_apply_probes).",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"project_id": map[string]any{"type": "string", "description": "Registered project ID."},
						},
						"required": []string{"project_id"},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolProjectConfigGet(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_project_config_set",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isWorkspaceAdminPreset(profile) || profile.EditStrategy.Mode == edit.ModeReadOnly {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_project_config_set",
					Description: "Validate and write <project.root_path>/.ace/project.toml via raw_toml or structured config object.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"project_id": map[string]any{"type": "string", "description": "Registered project ID."},
							"raw_toml":   map[string]any{"type": "string", "description": "Full TOML document for .ace/project.toml (mutually exclusive with config)."},
							"config":     projectConfigObjectSchema(),
						},
						"required": []string{"project_id"},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolProjectConfigSet(ctx, state, rawArgs)
			},
		},
		{
			Name: "ace_session_projects_set",
			BuildDefinition: func(profile config.ModelBehaviorProfile) (ToolDefinition, bool) {
				if !isOrchestratorPreset(profile) || profile.EditStrategy.Mode == edit.ModeReadOnly {
					return ToolDefinition{}, false
				}
				return ToolDefinition{
					Name:        "ace_session_projects_set",
					Description: "Update linked_project_ids (read-only linked projects, works live mid-turn) and/or promote primary_project_id for the caller's current session.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"session_id":         map[string]any{"type": "string", "description": "Optional; operates only on the caller's current session (must match the current session ID if provided)."},
							"primary_project_id": map[string]any{"type": []string{"string", "null"}, "description": "Promote a projectless session to this primary project ID."},
							"linked_project_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Replace read-only linked project IDs (pass [] to clear)."},
						},
					},
				}, true
			},
			Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
				return s.toolSessionProjectsSet(ctx, state, rawArgs)
			},
		},
	}
}

func (s *Server) registerWorkspaceAdminTools() error {
	for _, spec := range workspaceAdminToolSpecs() {
		if _, exists := s.registry.Lookup(spec.Name); exists {
			continue
		}
		if err := s.registry.Register(spec); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) getWorkspaceAdmin() WorkspaceAdminController {
	s.mu.RLock()
	admin := s.admin
	s.mu.RUnlock()
	return admin
}

func checkWorkspaceAdminMutation(state *SessionState) error {
	if state == nil {
		return errors.New("workspace admin mutations require an interactive session")
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.IsFlowWorker {
		return errors.New("workspace admin mutations are denied for flow worker sessions")
	}
	if state.IsSwarmWorker {
		return errors.New("workspace admin mutations are denied for swarm worker sessions")
	}
	if state.IsSideSession {
		return errors.New("workspace admin mutations are denied for read-only side sessions")
	}
	if state.EphemeralNoSessionRow {
		return errors.New("workspace admin mutations are denied for ephemeral sessions")
	}
	if !state.Interactive {
		return errors.New("workspace admin mutations require an interactive session")
	}
	if state.Profile.EditStrategy.Mode == edit.ModeReadOnly || state.Policy.EditStrategyMode == edit.ModeReadOnly {
		return policy.ErrReadOnlyMode
	}
	if state.Policy.Mode == "ask_plan" {
		return policy.ErrReadOnlyMode
	}
	if state.Policy.ConsecutiveGateFailures >= 3 {
		return policy.ErrEditHardLocked
	}
	if state.Policy.ReplanRequired {
		return policy.ErrReplanRequired
	}
	return nil
}

func marshalWorkspaceAdminResult(toolName string, res any) (string, bool) {
	if res == nil {
		return "{}", false
	}
	out, err := json.Marshal(res)
	if err != nil {
		return fmt.Sprintf("%s: marshal result: %v", toolName, err), true
	}
	return string(out), false
}

func (s *Server) toolSettingsGet(ctx context.Context, _ *SessionState, rawArgs json.RawMessage) (string, bool) {
	admin := s.getWorkspaceAdmin()
	if admin == nil {
		return "ace_settings_get: workspace admin controller not configured", true
	}
	var args struct{}
	if err := decodeOptionalStrictArgs(rawArgs, &args); err != nil {
		return "ace_settings_get: " + err.Error(), true
	}
	res, err := admin.GetSettings(ctx)
	if err != nil {
		return fmt.Sprintf("ace_settings_get: %v", err), true
	}
	return marshalWorkspaceAdminResult("ace_settings_get", res)
}

func (s *Server) toolSettingsUpdate(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	if err := checkWorkspaceAdminMutation(state); err != nil {
		return fmt.Sprintf("ace_settings_update: %v", err), true
	}
	admin := s.getWorkspaceAdmin()
	if admin == nil {
		return "ace_settings_update: workspace admin controller not configured", true
	}
	var req SettingsPatchRequest
	if err := decodeStrictArgs(rawArgs, &req); err != nil {
		return "ace_settings_update: " + err.Error(), true
	}
	if req.PruneIdleEpochs != nil && !config.IsValidPruneIdleEpochs(*req.PruneIdleEpochs) {
		return fmt.Sprintf("ace_settings_update: invalid prune_idle_epochs %d (must be 0 or 10..1000)", *req.PruneIdleEpochs), true
	}
	if req.AutoTitleInterval != nil && (*req.AutoTitleInterval < 0 || *req.AutoTitleInterval > 50) {
		return fmt.Sprintf("ace_settings_update: invalid auto_title_interval %d (must be 0..50)", *req.AutoTitleInterval), true
	}
	if req.PlanSwarmReviewRounds != nil && !config.IsValidSwarmReviewRounds(*req.PlanSwarmReviewRounds) {
		return fmt.Sprintf("ace_settings_update: invalid plan_swarm_review_rounds %d (must be -1 or 0..%d)", *req.PlanSwarmReviewRounds, config.MaxSwarmReviewRounds), true
	}
	if req.ImplSwarmReviewRounds != nil && !config.IsValidSwarmReviewRounds(*req.ImplSwarmReviewRounds) {
		return fmt.Sprintf("ace_settings_update: invalid impl_swarm_review_rounds %d (must be -1 or 0..%d)", *req.ImplSwarmReviewRounds, config.MaxSwarmReviewRounds), true
	}
	res, err := admin.UpdateSettings(ctx, req)
	if err != nil {
		return fmt.Sprintf("ace_settings_update: %v", err), true
	}
	return marshalWorkspaceAdminResult("ace_settings_update", res)
}

func (s *Server) toolProjectList(ctx context.Context, _ *SessionState, rawArgs json.RawMessage) (string, bool) {
	admin := s.getWorkspaceAdmin()
	if admin == nil {
		return "ace_project_list: workspace admin controller not configured", true
	}
	var args struct{}
	if err := decodeOptionalStrictArgs(rawArgs, &args); err != nil {
		return "ace_project_list: " + err.Error(), true
	}
	res, err := admin.ListProjects(ctx)
	if err != nil {
		return fmt.Sprintf("ace_project_list: %v", err), true
	}
	return marshalWorkspaceAdminResult("ace_project_list", res)
}

func (s *Server) toolProjectUpsert(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	if err := checkWorkspaceAdminMutation(state); err != nil {
		return fmt.Sprintf("ace_project_upsert: %v", err), true
	}
	admin := s.getWorkspaceAdmin()
	if admin == nil {
		return "ace_project_upsert: workspace admin controller not configured", true
	}
	var req ProjectUpsertRequest
	if err := decodeStrictArgs(rawArgs, &req); err != nil {
		return "ace_project_upsert: " + err.Error(), true
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID == "" {
		return "ace_project_upsert: id is required", true
	}
	req.Monogram = strings.TrimSpace(req.Monogram)
	req.CategoryGlyph = strings.TrimSpace(req.CategoryGlyph)
	req.DisplayName = strings.TrimSpace(req.DisplayName)
	req.RootPath = strings.TrimSpace(req.RootPath)
	req.AccentToken = strings.TrimSpace(req.AccentToken)

	res, err := admin.UpsertProject(ctx, req)
	if err != nil {
		return fmt.Sprintf("ace_project_upsert: %v", err), true
	}
	return marshalWorkspaceAdminResult("ace_project_upsert", res)
}

func (s *Server) toolProjectDelete(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	if err := checkWorkspaceAdminMutation(state); err != nil {
		return fmt.Sprintf("ace_project_delete: %v", err), true
	}
	admin := s.getWorkspaceAdmin()
	if admin == nil {
		return "ace_project_delete: workspace admin controller not configured", true
	}
	var args struct {
		ID string `json:"id"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return "ace_project_delete: " + err.Error(), true
	}
	id := strings.TrimSpace(args.ID)
	if id == "" {
		return "ace_project_delete: id is required", true
	}
	res, err := admin.DeleteProject(ctx, id)
	if err != nil {
		return fmt.Sprintf("ace_project_delete: %v", err), true
	}
	return marshalWorkspaceAdminResult("ace_project_delete", res)
}

func (s *Server) toolProjectConfigGet(ctx context.Context, _ *SessionState, rawArgs json.RawMessage) (string, bool) {
	admin := s.getWorkspaceAdmin()
	if admin == nil {
		return "ace_project_config_get: workspace admin controller not configured", true
	}
	var args struct {
		ProjectID string `json:"project_id"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return "ace_project_config_get: " + err.Error(), true
	}
	projectID := strings.TrimSpace(args.ProjectID)
	if projectID == "" {
		return "ace_project_config_get: project_id is required", true
	}
	res, err := admin.GetProjectConfig(ctx, projectID)
	if err != nil {
		return fmt.Sprintf("ace_project_config_get: %v", err), true
	}
	return marshalWorkspaceAdminResult("ace_project_config_get", res)
}

func (s *Server) toolProjectConfigSet(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	if err := checkWorkspaceAdminMutation(state); err != nil {
		return fmt.Sprintf("ace_project_config_set: %v", err), true
	}
	admin := s.getWorkspaceAdmin()
	if admin == nil {
		return "ace_project_config_set: workspace admin controller not configured", true
	}
	var args struct {
		ProjectID string       `json:"project_id"`
		RawTOML   *string      `json:"raw_toml"`
		Config    optionalJSON `json:"config"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return "ace_project_config_set: " + err.Error(), true
	}
	projectID := strings.TrimSpace(args.ProjectID)
	if projectID == "" {
		return "ace_project_config_set: project_id is required", true
	}
	var cfg *config.ProjectRepoConfig
	if args.Config.set && !isJSONNull(args.Config.raw) {
		var wire projectRepoConfigWire
		if err := decodeStrictArgs(args.Config.raw, &wire); err != nil {
			return "ace_project_config_set: config: " + err.Error(), true
		}
		converted := wire.toConfig()
		cfg = &converted
	}
	if args.RawTOML == nil && cfg == nil {
		return "ace_project_config_set: either raw_toml or config is required", true
	}
	if args.RawTOML != nil && cfg != nil {
		return "ace_project_config_set: specify either raw_toml or config, not both", true
	}
	res, err := admin.SetProjectConfig(ctx, ProjectConfigSetRequest{
		ProjectID: projectID,
		RawTOML:   args.RawTOML,
		Config:    cfg,
	})
	if err != nil {
		return fmt.Sprintf("ace_project_config_set: %v", err), true
	}
	return marshalWorkspaceAdminResult("ace_project_config_set", res)
}

func (s *Server) toolSessionProjectsSet(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	if err := checkWorkspaceAdminMutation(state); err != nil {
		return fmt.Sprintf("ace_session_projects_set: %v", err), true
	}
	admin := s.getWorkspaceAdmin()
	if admin == nil {
		return "ace_session_projects_set: workspace admin controller not configured", true
	}
	state.mu.Lock()
	callerSessionID := state.Policy.SessionID
	state.mu.Unlock()

	var args struct {
		SessionID        string       `json:"session_id"`
		PrimaryProjectID optionalJSON `json:"primary_project_id"`
		LinkedProjectIDs optionalJSON `json:"linked_project_ids"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return "ace_session_projects_set: " + err.Error(), true
	}
	if requestedSessionID := strings.TrimSpace(args.SessionID); requestedSessionID != "" && requestedSessionID != callerSessionID {
		return "ace_session_projects_set: cannot modify another session's projects", true
	}
	if !args.PrimaryProjectID.set && !args.LinkedProjectIDs.set {
		return "ace_session_projects_set: at least one of primary_project_id or linked_project_ids is required", true
	}

	var primaryPtr *string
	if args.PrimaryProjectID.set && !isJSONNull(args.PrimaryProjectID.raw) {
		var pid string
		if err := json.Unmarshal(args.PrimaryProjectID.raw, &pid); err != nil {
			return fmt.Sprintf("ace_session_projects_set: invalid primary_project_id: %v", err), true
		}
		if trimmed := strings.TrimSpace(pid); trimmed != "" {
			primaryPtr = &trimmed
		}
	}

	var linked []string
	if args.LinkedProjectIDs.set {
		if isJSONNull(args.LinkedProjectIDs.raw) {
			linked = []string{}
		} else {
			if err := json.Unmarshal(args.LinkedProjectIDs.raw, &linked); err != nil {
				return fmt.Sprintf("ace_session_projects_set: invalid linked_project_ids: %v", err), true
			}
			if linked == nil {
				linked = []string{}
			}
		}
	}

	res, err := admin.SetSessionProjects(ctx, SessionProjectsSetRequest{
		CallerSessionID:  callerSessionID,
		TargetSessionID:  callerSessionID,
		PrimaryProjectID: primaryPtr,
		HasPrimary:       args.PrimaryProjectID.set,
		LinkedProjectIDs: linked,
		HasLinked:        args.LinkedProjectIDs.set,
	})
	if err != nil {
		return fmt.Sprintf("ace_session_projects_set: %v", err), true
	}
	return marshalWorkspaceAdminResult("ace_session_projects_set", res)
}
