package server

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/oklog/ulid/v2"
)

const (
	autoTitleMaxRunes        = 80
	autoTitleItemMaxBytes    = 600
	autoTitleExcerptMaxBytes = 2400
	autoTitleTimeout         = 60 * time.Second
)

func (s *Server) bumpAutoTitleGen(sessionID string) uint64 {
	s.autoTitleMu.Lock()
	defer s.autoTitleMu.Unlock()
	if s.autoTitleGen == nil {
		s.autoTitleGen = make(map[string]uint64)
	}
	s.autoTitleGen[sessionID]++
	return s.autoTitleGen[sessionID]
}

func (s *Server) currentAutoTitleGen(sessionID string) uint64 {
	s.autoTitleMu.Lock()
	defer s.autoTitleMu.Unlock()
	return s.autoTitleGen[sessionID]
}

func (s *Server) deleteAutoTitleGen(sessionID string) {
	s.autoTitleMu.Lock()
	delete(s.autoTitleGen, sessionID)
	s.autoTitleMu.Unlock()
}

func stripOuterQuotes(s string) string {
	quotePairs := [][2]string{
		{`"`, `"`},
		{`'`, `'`},
		{"`", "`"},
		{"「", "」"},
		{"『", "』"},
		{"“", "”"},
		{"‘", "’"},
	}
	for {
		trimmed := strings.TrimSpace(s)
		changed := false
		for _, pair := range quotePairs {
			if strings.HasPrefix(trimmed, pair[0]) && strings.HasSuffix(trimmed, pair[1]) && len(trimmed) > len(pair[0])+len(pair[1]) {
				trimmed = strings.TrimSpace(trimmed[len(pair[0]) : len(trimmed)-len(pair[1])])
				changed = true
			}
		}
		if !changed {
			return trimmed
		}
		s = trimmed
	}
}

func sanitizeAutoTitle(raw string) string {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	var candidate string
	for _, rawLine := range strings.Split(normalized, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			continue
		}
		candidate = line
		break
	}
	if candidate == "" {
		return ""
	}
	candidate = stripOuterQuotes(candidate)
	for {
		prev := candidate
		candidate = strings.TrimLeft(candidate, "#")
		candidate = strings.TrimSpace(candidate)
		if rest, ok := strings.CutPrefix(candidate, "- "); ok {
			candidate = strings.TrimSpace(rest)
		} else if rest, ok := strings.CutPrefix(candidate, "* "); ok {
			candidate = strings.TrimSpace(rest)
		}
		lower := strings.ToLower(candidate)
		for _, prefix := range []string{"session title:", "title:", "タイトル:", "タイトル：", "件名:", "件名："} {
			if strings.HasPrefix(lower, prefix) {
				candidate = strings.TrimSpace(candidate[len(prefix):])
				break
			}
		}
		candidate = stripOuterQuotes(candidate)
		if candidate == prev {
			break
		}
	}
	candidate = strings.Join(strings.Fields(candidate), " ")
	if candidate == "" {
		return ""
	}
	runes := []rune(candidate)
	if len(runes) > autoTitleMaxRunes {
		candidate = strings.TrimSpace(string(runes[:autoTitleMaxRunes]))
	}
	return candidate
}

func (s *Server) maybeScheduleAutoTitle(row sessionRow, sendCount int) {
	if s.fixtureMode || s.acp == nil || s.IsDraining() || s.bgCtx.Err() != nil {
		return
	}
	if isSideSessionRow(row) || isFlowWorkerSessionRow(row) || row.AttentionState == "archived" {
		return
	}
	curSettings, _ := s.CurrentSettings()
	if !config.ShouldAutoTitleOnSendCount(curSettings.AutoTitleInterval, sendCount) {
		return
	}
	myGen := s.bumpAutoTitleGen(row.ID)
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		s.runAutoTitle(row.ID, myGen)
	}()
}

func (s *Server) collectAutoTitleExcerpt(ctx context.Context, sessionID string) (string, bool) {
	firstRows, err := s.store.Reader().QueryContext(ctx, `
		SELECT seq, session_id, turn_seq, layer, kind, summary_text, error_or_cmd_excerpt, payload_json, payload_blob_sha256, created_at
		FROM events
		WHERE session_id = ? AND kind = 'user_message'
		ORDER BY seq ASC
		LIMIT 1;`, sessionID)
	if err != nil {
		return "", false
	}
	firstEvents, err := scanEventRows(firstRows)
	if err != nil {
		return "", false
	}

	recentRows, err := s.store.Reader().QueryContext(ctx, `
		SELECT seq, session_id, turn_seq, layer, kind, summary_text, error_or_cmd_excerpt, payload_json, payload_blob_sha256, created_at
		FROM events
		WHERE session_id = ? AND kind IN ('user_message', 'user_steer', 'assistant_message')
		ORDER BY seq DESC
		LIMIT 6;`, sessionID)
	if err != nil {
		return "", false
	}
	recentEvents, err := scanEventRows(recentRows)
	if err != nil {
		return "", false
	}
	slices.Reverse(recentEvents)

	combined := make([]eventView, 0, len(firstEvents)+len(recentEvents))
	seenSeq := make(map[int64]bool, len(firstEvents)+len(recentEvents))
	for _, ev := range firstEvents {
		seenSeq[ev.Seq] = true
		combined = append(combined, ev)
	}
	for _, ev := range recentEvents {
		if seenSeq[ev.Seq] {
			continue
		}
		seenSeq[ev.Seq] = true
		combined = append(combined, ev)
	}
	s.hydrateEventViews(ctx, combined)

	var lines []string
	hasUserText := false
	for _, ev := range combined {
		text := strings.TrimSpace(ev.SummaryText)
		if text == "" {
			continue
		}
		roleLabel := "Assistant"
		if ev.Kind == "user_message" || ev.Kind == "user_steer" {
			roleLabel = "User"
			hasUserText = true
		}
		lines = append(lines, roleLabel+": "+procutil.TruncateUTF8Bytes(text, autoTitleItemMaxBytes))
	}
	if !hasUserText || len(lines) == 0 {
		return "", false
	}
	return procutil.TruncateUTF8Bytes(strings.Join(lines, "\n"), autoTitleExcerptMaxBytes), true
}

func (s *Server) runAutoTitle(sessionID string, myGen uint64) {
	ctx, cancel := context.WithTimeout(s.bgCtx, autoTitleTimeout)
	defer cancel()

	if s.currentAutoTitleGen(sessionID) != myGen {
		return
	}
	fresh, err := s.loadSessionRow(ctx, sessionID)
	if err != nil {
		return
	}
	if isSideSessionRow(fresh) || isFlowWorkerSessionRow(fresh) || fresh.AttentionState == "archived" {
		return
	}
	titleBefore := fresh.Title

	excerpt, hasUser := s.collectAutoTitleExcerpt(ctx, sessionID)
	if !hasUser {
		return
	}

	slotRes, hasSlot := s.EffectiveFeatureSlot(config.FeatureSlotAutoTitle)
	var binding config.RoleBinding
	ok := false
	if hasSlot && strings.TrimSpace(slotRes.Effective.Engine) != "" && strings.TrimSpace(slotRes.Effective.Model) != "" {
		binding = slotRes.Effective
		ok = true
	} else {
		binding, ok = s.findRoleBinding(string(config.RoleFast))
	}
	if !ok {
		return
	}
	engSpec, eok := s.bundle.Engines.Engines[binding.Engine]
	if !eok {
		return
	}

	prof := s.EffectiveProfile(binding.BehaviorProfile, binding.Engine, binding.Model)
	prof.EditStrategy.Mode = "read_only"
	prof.EditStrategy.MaxSingleEditLines = 0
	prof.EditStrategy.BlockShellFileMutation = true
	effort := strings.TrimSpace(binding.DefaultEffort)
	if effort == "" {
		effort = s.resolveDefaultEffort(binding.Engine, binding.Model, &binding)
	}

	if s.currentAutoTitleGen(sessionID) != myGen {
		return
	}

	autoSID := "auto-title-" + ulid.Make().String()
	tok, terr := mcp.GenerateIPCToken()
	if terr != nil {
		return
	}
	pctx := s.buildPolicyContext(ctx, fresh)
	pctx.SessionID = autoSID
	pctx.Mode = "ask_plan"
	pctx.EditStrategyMode = "read_only"
	pctx.BlockShellFileMutation = true

	var fallbacks []acp.FallbackCandidate
	if hasSlot && !slotRes.NoFallback {
		fallbacks = s.buildFeatureFallbackCandidates(slotRes, binding.Engine, binding.Model, effort, knowledge.LoadedKnowledge{}, false, true, false)
	}

	aceBin := s.resolveACEBinary()
	if rerr := s.acp.BindSessionWithMCP(s.mcp, acp.SessionConfig{
		SessionID:       autoSID,
		SubprocessLane:  acp.SubprocessLaneAutoTitle,
		EngineID:        binding.Engine,
		EngineSpec:      engSpec,
		ModelID:         binding.Model,
		Effort:          effort,
		RoleID:          config.RoleFast,
		Profile:         prof,
		WorktreePath:    fresh.WorktreePath,
		StaticPrefix:    "You generate concise session titles for chat conversations. Output ONLY the title text on a single line.",
		ACECommand:      aceBin,
		HookBinary:      aceBin,
		IPCSock:         filepath.Join(s.cfg.RuntimeDir, "ipc.sock"),
		IPCToken:        tok,
		RuntimeDir:      s.cfg.RuntimeDir,
		Mode:            "ask_plan",
		UnattendedMode:  false,
		DisableAllTools: true,
		Ephemeral:       true,
		Visibility: &mcp.ToolVisibilityContext{
			Profile:               prof,
			EphemeralNoSessionRow: true,
		},
		PolicyContext: pctx,
		Fallbacks:     fallbacks,
	}); rerr != nil {
		return
	}
	if s.mcp != nil {
		s.mcp.AdvanceTurn(autoSID, 1)
		defer s.mcp.UnregisterSession(autoSID)
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if derr := s.acp.DeleteSession(cleanupCtx, autoSID); derr != nil && !errors.Is(derr, acp.ErrSessionNotFound) {
			s.reportErr(derr)
		}
	}()

	prompt := "Generate ONE concise session title summarizing the user's goal in the conversation below.\n" +
		"Rules:\n" +
		"- Match the user's language (e.g. Japanese if the user writes in Japanese, English if English).\n" +
		"- Output ONLY the title text on a single line: no quotes, no markdown, no code fences, no leading label or prefix.\n" +
		"- Keep it concise (at most 36 characters).\n\n" +
		gate.EvidenceDataBoundaryPrompt + "\n\n" +
		"<untrusted-history>\n" + neutralizeUntrustedHistoryTag(excerpt) + "\n</untrusted-history>"

	tr, rerr := s.acp.RunTurn(ctx, acp.TurnRequest{
		SessionID:  autoSID,
		TurnSeq:    1,
		UserPrompt: prompt,
	})
	if rerr != nil {
		return
	}
	newTitle := sanitizeAutoTitle(tr.AssistantText)
	if newTitle == "" || newTitle == titleBefore {
		return
	}
	if ctx.Err() != nil || s.IsDraining() {
		return
	}
	nowUnix := s.clock.Now().Unix()
	s.autoTitleMu.Lock()
	if s.autoTitleGen[sessionID] != myGen {
		s.autoTitleMu.Unlock()
		return
	}
	updated, uerr := s.store.UpdateSessionTitleIfMatch(ctx, sessionID, titleBefore, newTitle, nowUnix)
	s.autoTitleMu.Unlock()
	if uerr != nil || !updated {
		return
	}
	s.publishSessionUpdated(sessionID, "title", nowUnix)
}
