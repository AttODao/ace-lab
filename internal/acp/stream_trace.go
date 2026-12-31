package acp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/procutil"
)

const (
	// TurnTraceVersion is the schema version stored in TurnTrace.V.
	TurnTraceVersion = 1
	// MaxToolPreviewBytes caps TurnToolTrace.InputPreview and OutputPreview at 4 KiB UTF-8.
	MaxToolPreviewBytes = 4096
	// MaxToolDiffPatchBytes caps TurnToolTrace.DiffPatch at 8 KiB UTF-8.
	MaxToolDiffPatchBytes = 8192
)

// TurnToolTrace records one tool invocation observed during a turn (ACP native or built-in MCP).
type TurnToolTrace struct {
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	Title         string         `json:"title,omitempty"`
	Kind          string         `json:"kind"`   // "read"|"search"|"edit"|"execute"|"think"|"other"
	Status        string         `json:"status"` // "in_progress"|"completed"|"failed"
	StartedAtMS   int64          `json:"started_at_ms"`
	DurationMS    int64          `json:"duration_ms,omitempty"`
	Locations     []ToolLocation `json:"locations,omitempty"`
	InputPreview  string         `json:"input_preview,omitempty"`
	OutputPreview string         `json:"output_preview,omitempty"`
	DiffPath      string         `json:"diff_path,omitempty"`
	DiffAdded     int            `json:"diff_added,omitempty"`
	DiffRemoved   int            `json:"diff_removed,omitempty"`
	DiffPatch     string         `json:"diff_patch,omitempty"`
}

// TurnUsage aliases SessionPromptUsage for turn-level token usage telemetry (including CachedReadTokens).
type TurnUsage = SessionPromptUsage

// TurnStepTrace records one interleaved thinking, tool, text, or mid-turn steer step in chronological order.
type TurnStepTrace struct {
	Kind       string `json:"kind"`                  // "thinking" | "tool" | "text" | "steer"
	ID         string `json:"id"`                    // "th-1", "th-2", ..., "tx-1", ..., "st-1", ..., or TurnToolTrace.ID
	Text       string `json:"text,omitempty"`        // populated when Kind == "thinking" or "steer"
	ThinkingMS int64  `json:"thinking_ms,omitempty"` // duration of this thinking segment
	TextOffset int    `json:"text_offset,omitempty"` // UTF-16 code unit offset in accumulated assistant text
	TextLen    int    `json:"text_len,omitempty"`    // UTF-16 code unit length when Kind == "text"
}

// TurnTrace captures structured reasoning, tool calls, timing, and token usage for a turn.
type TurnTrace struct {
	V           int                 `json:"v"`
	TurnSeq     int                 `json:"turn_seq"`
	UpdateSeq   int64               `json:"update_seq"`
	Phase       string              `json:"phase"` // "starting"|"thinking"|"tool"|"streaming"|"done"
	StartedAtMS int64               `json:"started_at_ms"`
	ThinkingMS  int64               `json:"thinking_ms,omitempty"`
	DurationMS  int64               `json:"duration_ms,omitempty"`
	Reasoning   string              `json:"reasoning,omitempty"`
	Text        string              `json:"text,omitempty"`
	ToolCalls   []TurnToolTrace     `json:"tool_calls,omitempty"`
	Steps       []TurnStepTrace     `json:"steps,omitempty"`
	Usage       *SessionPromptUsage `json:"usage,omitempty"`
	ContextPct  int                 `json:"context_pct,omitempty"`
	ThinkCalls  int                 `json:"think_calls,omitempty"`
}

// StreamDeltaPayload is the JSON payload serialized into ephemeral stream_delta EventBus events.
type StreamDeltaPayload struct {
	UpdateSeq        int64          `json:"update_seq"`
	DeltaKind        string         `json:"delta_kind"` // "turn_start"|"turn_reset"|"thought_delta"|"text_delta"|"tool_upsert"|"steer_inject"|"usage"
	Phase            string         `json:"phase"`
	Text             string         `json:"text,omitempty"`
	Tool             *TurnToolTrace `json:"tool,omitempty"`
	ThinkingMS       int64          `json:"thinking_ms,omitempty"`
	StepID           string         `json:"step_id,omitempty"`
	StepThinkingMS   int64          `json:"step_thinking_ms,omitempty"`
	TextOffset       int            `json:"text_offset,omitempty"`
	ContextPct       int            `json:"context_pct,omitempty"`
	CachedReadTokens int64          `json:"cached_read_tokens,omitempty"`
	TSMS             int64          `json:"ts_ms"`
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// utf16OffsetToByteOffset converts a UTF-16 code unit offset (the unit carried by
// TurnStepTrace.TextOffset) into a valid UTF-8 byte index in s, clamped to [0, len(s)].
// An offset that lands inside a surrogate pair rounds up to the next rune boundary.
func utf16OffsetToByteOffset(s string, utf16Off int) int {
	if utf16Off <= 0 {
		return 0
	}
	units := 0
	for i, r := range s {
		if units >= utf16Off {
			return i
		}
		if r > 0xFFFF {
			units += 2
		} else {
			units++
		}
	}
	return len(s)
}

func isSteerWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func needsSteerTextSeparator(prev, next string) bool {
	if prev == "" || next == "" {
		return false
	}
	lastR, _ := utf8.DecodeLastRuneInString(prev)
	firstR, _ := utf8.DecodeRuneInString(next)
	if lastR == utf8.RuneError || firstR == utf8.RuneError {
		return false
	}
	if unicode.IsSpace(lastR) || unicode.IsSpace(firstR) {
		return false
	}
	return (isSteerWordRune(lastR) || unicode.IsPunct(lastR)) && isSteerWordRune(firstR)
}

func clampUTF16Offset(s string, minOff, rawOff int) int {
	total := utf16Len(s)
	if minOff < 0 {
		minOff = 0
	}
	if minOff > total {
		minOff = total
	}
	off := rawOff
	if off < minOff {
		off = minOff
	}
	if off > total {
		off = total
	}
	pos := 0
	for _, r := range s {
		step := 1
		if r > 0xFFFF {
			step = 2
		}
		if off > pos && off < pos+step {
			off = pos + step
			break
		}
		pos += step
		if pos >= off {
			break
		}
	}
	return off
}

func normalizeStepOffsets(text string, steps []TurnStepTrace) []TurnStepTrace {
	if len(steps) == 0 {
		return steps
	}
	cursor := 0
	out := make([]TurnStepTrace, 0, len(steps))
	for _, st := range steps {
		switch st.Kind {
		case "steer":
			off := clampUTF16Offset(text, cursor, st.TextOffset)
			st.TextOffset = off
			st.TextLen = 0
			cursor = off
			out = append(out, st)
		case "text":
			start := clampUTF16Offset(text, cursor, st.TextOffset)
			rawEnd := st.TextOffset + st.TextLen
			if st.TextLen < 0 {
				rawEnd = start
			}
			end := clampUTF16Offset(text, start, rawEnd)
			if end <= start {
				continue
			}
			st.TextOffset = start
			st.TextLen = end - start
			cursor = end
			out = append(out, st)
		default:
			out = append(out, st)
		}
	}
	return out
}

type liveTurnState struct {
	turnSeq              int
	updateSeq            int64
	phase                string
	startedAtMS          int64
	thinkingAccMS        int64
	thinkingSpanStartMS  int64
	reasoning            strings.Builder
	text                 strings.Builder
	rawText              strings.Builder
	needSteerTextSep     bool
	tools                []TurnToolTrace
	toolIndex            map[string]int
	autoToolSeq          int
	steps                []TurnStepTrace
	thoughtStepSeq       int
	textStepSeq          int
	steerStepSeq         int
	activeThoughtIdx     int
	activeThoughtStartMS int64
	usage                *SessionPromptUsage
	contextPct           int
	contextWindowTokens  int64
	// sawContextUsage records that the engine reported a live context-occupancy frame
	// (usage_update with a positive numerator/denominator) during this turn, even when the
	// rounded percentage is 0. It suppresses the cumulative-usage finalize fallback, which
	// would otherwise overwrite a truthful 0% with a multi-step cumulative token count.
	sawContextUsage bool
	thinkCalls      int
	thinkToolIDs    map[string]struct{}
	// planRecorded marks that a live <plan>...</plan> block was already observed and
	// reported to WorkerManager.planRecorder during this turn.
	planRecorded bool
}

func newLiveTurnState(turnSeq int, nowMS int64) *liveTurnState {
	return &liveTurnState{
		turnSeq:          turnSeq,
		updateSeq:        1,
		phase:            "starting",
		startedAtMS:      nowMS,
		toolIndex:        make(map[string]int),
		thinkToolIDs:     make(map[string]struct{}),
		activeThoughtIdx: -1,
	}
}

func (s *liveTurnState) reset(nowMS int64) int64 {
	s.updateSeq++
	s.phase = "starting"
	s.startedAtMS = nowMS
	s.thinkingAccMS = 0
	s.thinkingSpanStartMS = 0
	s.reasoning.Reset()
	s.text.Reset()
	s.rawText.Reset()
	s.needSteerTextSep = false
	s.tools = nil
	s.toolIndex = make(map[string]int)
	s.autoToolSeq = 0
	s.steps = nil
	s.thoughtStepSeq = 0
	s.textStepSeq = 0
	s.steerStepSeq = 0
	s.activeThoughtIdx = -1
	s.activeThoughtStartMS = 0
	s.usage = nil
	s.contextPct = 0
	s.sawContextUsage = false
	s.thinkCalls = 0
	s.thinkToolIDs = make(map[string]struct{})
	// Reset the plan marker so a mid-turn retry attempt can record a fresh <plan> block.
	s.planRecorded = false
	return s.updateSeq
}

func (s *liveTurnState) closeThinkingSpan(nowMS int64) {
	if s.thinkingSpanStartMS > 0 {
		if delta := nowMS - s.thinkingSpanStartMS; delta > 0 {
			s.thinkingAccMS += delta
		}
		s.thinkingSpanStartMS = 0
	}
	if s.activeThoughtIdx >= 0 && s.activeThoughtIdx < len(s.steps) {
		if delta := nowMS - s.activeThoughtStartMS; delta > s.steps[s.activeThoughtIdx].ThinkingMS {
			s.steps[s.activeThoughtIdx].ThinkingMS = delta
		}
	}
	s.activeThoughtIdx = -1
	s.activeThoughtStartMS = 0
}

func (s *liveTurnState) currentThinkingMS(nowMS int64) int64 {
	total := s.thinkingAccMS
	if s.thinkingSpanStartMS > 0 {
		if delta := nowMS - s.thinkingSpanStartMS; delta > 0 {
			total += delta
		}
	}
	return total
}

func cloneTurnToolTrace(t TurnToolTrace) TurnToolTrace {
	cp := t
	if len(t.Locations) > 0 {
		cp.Locations = append([]ToolLocation(nil), t.Locations...)
	}
	return cp
}

func (s *liveTurnState) snapshot(nowMS int64, includeText bool) *TurnTrace {
	dur := nowMS - s.startedAtMS
	if dur < 0 {
		dur = 0
	}
	var tools []TurnToolTrace
	if len(s.tools) > 0 {
		tools = make([]TurnToolTrace, len(s.tools))
		for i, tc := range s.tools {
			tools[i] = cloneTurnToolTrace(tc)
		}
	}
	var steps []TurnStepTrace
	if len(s.steps) > 0 {
		steps = make([]TurnStepTrace, len(s.steps))
		copy(steps, s.steps)
		if s.activeThoughtIdx >= 0 && s.activeThoughtIdx < len(steps) {
			if delta := nowMS - s.activeThoughtStartMS; delta > steps[s.activeThoughtIdx].ThinkingMS {
				steps[s.activeThoughtIdx].ThinkingMS = delta
			}
		}
	}
	var usageCopy *SessionPromptUsage
	if s.usage != nil {
		u := *s.usage
		usageCopy = &u
	}
	var text string
	if includeText {
		text = s.text.String()
	}
	return &TurnTrace{
		V:           TurnTraceVersion,
		TurnSeq:     s.turnSeq,
		UpdateSeq:   s.updateSeq,
		Phase:       s.phase,
		StartedAtMS: s.startedAtMS,
		ThinkingMS:  s.currentThinkingMS(nowMS),
		DurationMS:  dur,
		Reasoning:   s.reasoning.String(),
		Text:        text,
		ToolCalls:   tools,
		Steps:       steps,
		Usage:       usageCopy,
		ContextPct:  s.contextPct,
		ThinkCalls:  s.thinkCalls,
	}
}

func normalizeToolKind(kind, name string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "read":
		return "read"
	case "search", "grep", "find", "list":
		return "search"
	case "edit", "write", "delete", "move":
		return "edit"
	case "execute", "shell", "command", "bash", "terminal":
		return "execute"
	case "think":
		return "think"
	}
	ln := strings.ToLower(strings.TrimSpace(name))
	switch {
	case ln == "ace_read" || strings.Contains(ln, "read") || strings.Contains(ln, "view") || strings.Contains(ln, "cat"):
		return "read"
	case strings.Contains(ln, "search") || strings.Contains(ln, "grep") || strings.Contains(ln, "find") || strings.Contains(ln, "glob") || strings.Contains(ln, "list"):
		return "search"
	case ln == "ace_edit" || strings.Contains(ln, "edit") || strings.Contains(ln, "write") || strings.Contains(ln, "patch") || strings.Contains(ln, "replace") || strings.Contains(ln, "delete"):
		return "edit"
	case ln == "ace_shell" || ln == "ace_exec" || strings.Contains(ln, "exec") || strings.Contains(ln, "shell") || strings.Contains(ln, "bash") || strings.Contains(ln, "cmd") || strings.Contains(ln, "terminal") || strings.Contains(ln, "run_command"):
		return "execute"
	default:
		return "other"
	}
}

func normalizeToolStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "complete", "success", "succeeded", "done", "ok":
		return "completed"
	case "failed", "error", "errored", "denied", "cancelled", "canceled", "rejected":
		return "failed"
	default:
		return "in_progress"
	}
}

func formatRawJSONPreview(raw json.RawMessage, maxBytes int) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return procutil.TruncateUTF8Bytes(s, maxBytes)
		}
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err == nil {
		return procutil.TruncateUTF8Bytes(compact.String(), maxBytes)
	}
	return procutil.TruncateUTF8Bytes(string(trimmed), maxBytes)
}

func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	norm := strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func buildUnifiedDiffSummary(path, oldText, newText string) (added, removed int, patch string) {
	oldLines := splitDiffLines(oldText)
	newLines := splitDiffLines(newText)

	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(oldLines)-prefix && suffix < len(newLines)-prefix &&
		oldLines[len(oldLines)-1-suffix] == newLines[len(newLines)-1-suffix] {
		suffix++
	}

	oldMid := oldLines[prefix : len(oldLines)-suffix]
	newMid := newLines[prefix : len(newLines)-suffix]
	removed = len(oldMid)
	added = len(newMid)

	var sb strings.Builder
	displayPath := path
	if displayPath == "" {
		displayPath = "file"
	}
	sb.WriteString("--- a/")
	sb.WriteString(displayPath)
	sb.WriteString("\n+++ b/")
	sb.WriteString(displayPath)
	sb.WriteString("\n")
	if removed > 0 || added > 0 {
		fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", prefix+1, removed, prefix+1, added)
		for _, ln := range oldMid {
			sb.WriteByte('-')
			sb.WriteString(ln)
			sb.WriteByte('\n')
		}
		for _, ln := range newMid {
			sb.WriteByte('+')
			sb.WriteString(ln)
			sb.WriteByte('\n')
		}
	}
	return added, removed, procutil.TruncateUTF8Bytes(sb.String(), MaxToolDiffPatchBytes)
}

func applyToolBlocksToTrace(tc *TurnToolTrace, blocks []ToolContentBlock) {
	var textParts []string
	for _, blk := range blocks {
		if blk.Type == "diff" {
			added, removed, patch := buildUnifiedDiffSummary(blk.Path, blk.OldText, blk.NewText)
			if blk.Path != "" {
				tc.DiffPath = blk.Path
			}
			tc.DiffAdded = added
			tc.DiffRemoved = removed
			tc.DiffPatch = patch
		} else if blk.Text != "" {
			textParts = append(textParts, blk.Text)
		}
	}
	if len(textParts) > 0 && tc.OutputPreview == "" {
		tc.OutputPreview = procutil.TruncateUTF8Bytes(strings.Join(textParts, "\n"), MaxToolPreviewBytes)
	}
}

func (s *liveTurnState) appendThought(reasoning string, nowMS int64) StreamDeltaPayload {
	if s.thinkingSpanStartMS == 0 {
		s.thinkingSpanStartMS = nowMS
	}
	if s.activeThoughtIdx < 0 {
		s.thoughtStepSeq++
		s.steps = append(s.steps, TurnStepTrace{
			Kind: "thinking",
			ID:   fmt.Sprintf("th-%d", s.thoughtStepSeq),
			Text: reasoning,
		})
		s.activeThoughtIdx = len(s.steps) - 1
		s.activeThoughtStartMS = nowMS
	} else {
		step := &s.steps[s.activeThoughtIdx]
		step.Text += reasoning
		if dur := nowMS - s.activeThoughtStartMS; dur > 0 {
			step.ThinkingMS = dur
		}
	}
	activeStep := s.steps[s.activeThoughtIdx]
	s.phase = "thinking"
	s.reasoning.WriteString(reasoning)
	s.updateSeq++
	return StreamDeltaPayload{
		UpdateSeq:      s.updateSeq,
		DeltaKind:      "thought_delta",
		Phase:          s.phase,
		Text:           reasoning,
		ThinkingMS:     s.currentThinkingMS(nowMS),
		StepID:         activeStep.ID,
		StepThinkingMS: activeStep.ThinkingMS,
		TSMS:           nowMS,
	}
}

func (s *liveTurnState) appendText(text string, nowMS int64) StreamDeltaPayload {
	s.closeThinkingSpan(nowMS)
	s.phase = "streaming"
	s.rawText.WriteString(text)
	outText := text
	if s.needSteerTextSep {
		s.needSteerTextSep = false
		if needsSteerTextSeparator(s.text.String(), text) {
			outText = "\n\n" + text
		}
	}
	outStart := utf16Len(s.text.String())
	s.text.WriteString(outText)
	outDelta := utf16Len(outText)
	if len(s.steps) == 0 || s.steps[len(s.steps)-1].Kind != "text" {
		s.textStepSeq++
		stepID := fmt.Sprintf("tx-%d", s.textStepSeq)
		s.steps = append(s.steps, TurnStepTrace{
			Kind:       "text",
			ID:         stepID,
			TextOffset: outStart,
			TextLen:    outDelta,
		})
	} else {
		s.steps[len(s.steps)-1].TextLen += outDelta
	}
	activeStep := s.steps[len(s.steps)-1]
	s.updateSeq++
	return StreamDeltaPayload{
		UpdateSeq:  s.updateSeq,
		DeltaKind:  "text_delta",
		Phase:      s.phase,
		Text:       outText,
		ThinkingMS: s.currentThinkingMS(nowMS),
		StepID:     activeStep.ID,
		TextOffset: activeStep.TextOffset,
		TSMS:       nowMS,
	}
}

func (s *liveTurnState) appendSeparator(sep string) (string, int) {
	if sep == "" {
		return "", utf16Len(s.text.String())
	}
	outStart := utf16Len(s.text.String())
	s.text.WriteString(sep)
	if len(s.steps) == 0 && s.textStepSeq == 0 {
		return "", outStart
	}
	outDelta := utf16Len(sep)
	if len(s.steps) == 0 || s.steps[len(s.steps)-1].Kind != "text" {
		s.textStepSeq++
		stepID := fmt.Sprintf("tx-%d", s.textStepSeq)
		s.steps = append(s.steps, TurnStepTrace{
			Kind:       "text",
			ID:         stepID,
			TextOffset: outStart,
			TextLen:    outDelta,
		})
	} else {
		s.steps[len(s.steps)-1].TextLen += outDelta
	}
	activeStep := s.steps[len(s.steps)-1]
	return activeStep.ID, activeStep.TextOffset
}

func (s *liveTurnState) rollbackSeparator(sep string) bool {
	if sep == "" {
		return false
	}
	cur := s.text.String()
	if !strings.HasSuffix(cur, sep) {
		return false
	}
	prevLenUTF16 := utf16Len(cur)
	trimmed := cur[:len(cur)-len(sep)]
	s.text.Reset()
	s.text.WriteString(trimmed)
	newLenUTF16 := utf16Len(trimmed)
	sepDelta := prevLenUTF16 - newLenUTF16
	for i := len(s.steps) - 1; i >= 0; i-- {
		if s.steps[i].Kind != "text" {
			continue
		}
		if s.steps[i].TextOffset+s.steps[i].TextLen > newLenUTF16 {
			s.steps[i].TextLen -= sepDelta
			if s.steps[i].TextOffset+s.steps[i].TextLen > newLenUTF16 {
				s.steps[i].TextLen = newLenUTF16 - s.steps[i].TextOffset
			}
			if s.steps[i].TextLen <= 0 {
				poppedID := s.steps[i].ID
				s.steps = append(s.steps[:i], s.steps[i+1:]...)
				if s.activeThoughtIdx > i {
					s.activeThoughtIdx--
				}
				if poppedID == fmt.Sprintf("tx-%d", s.textStepSeq) && s.textStepSeq > 0 {
					s.textStepSeq--
				}
			}
		}
		break
	}
	for i := range s.steps {
		if s.steps[i].Kind == "steer" && s.steps[i].TextOffset > newLenUTF16 {
			s.steps[i].TextOffset = newLenUTF16
		}
	}
	return true
}

// postToolTextSuffix returns the assistant text produced strictly after the last tool step
// of the active turn, the byte offset where that suffix starts, and whether the turn
// recorded any tool step at all. When the last tool step is the final step of the turn the
// suffix is empty and byteStart is the current end of the accumulated assistant text.
func (s *liveTurnState) postToolTextSuffix() (suffix string, byteStart int, hasTool bool) {
	if s == nil {
		return "", 0, false
	}
	fullText := s.text.String()
	lastToolIdx := -1
	for i, st := range s.steps {
		if st.Kind == "tool" {
			lastToolIdx = i
		}
	}
	if lastToolIdx < 0 {
		return "", 0, false
	}
	for i := lastToolIdx + 1; i < len(s.steps); i++ {
		if s.steps[i].Kind != "text" {
			continue
		}
		off := utf16OffsetToByteOffset(fullText, s.steps[i].TextOffset)
		if off < 0 {
			off = 0
		}
		if off > len(fullText) {
			off = len(fullText)
		}
		return fullText[off:], off, true
	}
	return "", len(fullText), true
}

// rollbackPostToolText truncates the active turn's accumulated assistant text back to
// byteStart, dropping every text step that starts at or after that boundary and trimming a
// partially overlapping one. Tool, thinking, and pre-boundary text steps are preserved.
// rawText is reset to the truncated text so the later rawText/text comparison in turn.go
// cannot re-inject the stripped banner.
func (s *liveTurnState) rollbackPostToolText(byteStart int) bool {
	if s == nil {
		return false
	}
	fullText := s.text.String()
	if byteStart < 0 || byteStart > len(fullText) {
		return false
	}
	truncated := fullText[:byteStart]
	newLenUTF16 := utf16Len(truncated)
	s.text.Reset()
	s.text.WriteString(truncated)
	s.rawText.Reset()
	s.rawText.WriteString(truncated)
	s.trimTextStepsTo(newLenUTF16)
	return true
}

// truncateTextTo rolls the active turn's accumulated assistant text back to target and
// keeps rawText, the text steps, textStepSeq, activeThoughtIdx, and the steer offsets in
// sync. When target is a prefix of the current accumulated text the generic rollback path is
// reused; otherwise the text is replaced outright (the streamed text drifted from the
// driver-reported text) and the step bookkeeping is trimmed to the same boundary.
func (s *liveTurnState) truncateTextTo(target string) bool {
	if s == nil {
		return false
	}
	full := s.text.String()
	if full == target {
		return true
	}
	if strings.HasPrefix(full, target) {
		return s.rollbackPostToolText(len(target))
	}
	s.text.Reset()
	s.text.WriteString(target)
	s.rawText.Reset()
	s.rawText.WriteString(target)
	s.trimTextStepsTo(utf16Len(target))
	return true
}

// trimTextStepsTo drops or trims every text step that no longer fits inside newLenUTF16
// UTF-16 code units, clamps steer offsets to the same boundary, remaps activeThoughtIdx onto
// the surviving step list, and returns the popped trailing tx-N ids to textStepSeq.
func (s *liveTurnState) trimTextStepsTo(newLenUTF16 int) {
	kept := make([]TurnStepTrace, 0, len(s.steps))
	activeThoughtIdx := -1
	for i, st := range s.steps {
		switch st.Kind {
		case "text":
			if st.TextOffset >= newLenUTF16 {
				continue
			}
			if st.TextOffset+st.TextLen > newLenUTF16 {
				st.TextLen = newLenUTF16 - st.TextOffset
			}
			if st.TextLen <= 0 {
				continue
			}
		case "steer":
			if st.TextOffset > newLenUTF16 {
				st.TextOffset = newLenUTF16
			}
		}
		if i == s.activeThoughtIdx {
			activeThoughtIdx = len(kept)
		}
		kept = append(kept, st)
	}
	removed := len(s.steps) - len(kept)
	s.steps = kept
	if s.activeThoughtIdx >= 0 {
		if activeThoughtIdx >= 0 {
			s.activeThoughtIdx = activeThoughtIdx
		} else {
			s.activeThoughtIdx = -1
			s.activeThoughtStartMS = 0
		}
	}
	// Only text steps can be popped here (steer and thinking steps always survive), so the
	// popped count matches the trailing tx-N ids that must be returned to the sequence.
	for i := 0; i < removed && s.textStepSeq > 0; i++ {
		s.textStepSeq--
	}
}

func (s *liveTurnState) recordThinkToolCall(toolID string) {
	if s.thinkToolIDs == nil {
		s.thinkToolIDs = make(map[string]struct{})
	}
	if _, already := s.thinkToolIDs[toolID]; already {
		return
	}
	s.thinkToolIDs[toolID] = struct{}{}
	s.thinkCalls++
}

func extractUsageUpdateCachedReadTokens(raw json.RawMessage) (int64, bool) {
	root, ok := parsePreToolUseArgsMap(raw)
	if !ok {
		return 0, false
	}
	extractObj := func(obj map[string]json.RawMessage) (int64, bool) {
		if len(obj) == 0 {
			return 0, false
		}
		sawZero := false
		for _, key := range []string{"cachedReadTokens", "cache_read_input_tokens", "cached_read_tokens"} {
			vRaw, exists := obj[key]
			if !exists {
				continue
			}
			var n int64
			if err := json.Unmarshal(vRaw, &n); err == nil && n >= 0 {
				if n > 0 {
					return n, true
				}
				sawZero = true
			}
		}
		if sawZero {
			return 0, true
		}
		return 0, false
	}

	candidates := make([]map[string]json.RawMessage, 0, 4)
	candidates = append(candidates, root)
	if uObj, ok := parsePreToolUseArgsMap(root["usage"]); ok {
		candidates = append(candidates, uObj)
	}
	if updObj, ok := parsePreToolUseArgsMap(root["update"]); ok {
		candidates = append(candidates, updObj)
		if uObj, ok := parsePreToolUseArgsMap(updObj["usage"]); ok {
			candidates = append(candidates, uObj)
		}
	}

	sawZero := false
	for _, obj := range candidates {
		val, found := extractObj(obj)
		if !found {
			continue
		}
		if val > 0 {
			return val, true
		}
		sawZero = true
	}
	if sawZero {
		return 0, true
	}
	return 0, false
}

func (s *liveTurnState) applyUpdate(ev UpdateEvent, nowMS int64) (StreamDeltaPayload, bool) {
	switch ev.Kind {
	case "agent_thought_chunk":
		if ev.Reasoning == "" {
			return StreamDeltaPayload{}, false
		}
		return s.appendThought(ev.Reasoning, nowMS), true

	case "agent_message_chunk", "text_delta", "assistant_delta", "delta":
		if ev.Text == "" {
			return StreamDeltaPayload{}, false
		}
		return s.appendText(ev.Text, nowMS), true

	case "tool_call", "tool_call_update":
		s.closeThinkingSpan(nowMS)
		s.phase = "tool"
		isThinkEvent := strings.EqualFold(strings.TrimSpace(ev.ToolKind), "think")
		id := strings.TrimSpace(ev.ToolCallID)
		idx := -1
		if id != "" {
			if existing, ok := s.toolIndex[id]; ok {
				idx = existing
			}
		} else if ev.Kind == "tool_call_update" && len(s.tools) > 0 {
			idx = len(s.tools) - 1
			id = s.tools[idx].ID
		}
		if idx < 0 {
			if id == "" {
				s.autoToolSeq++
				id = fmt.Sprintf("tc-%d", s.autoToolSeq)
			}
			name := ev.ToolName
			if name == "" {
				name = ev.ToolTitle
			}
			tc := TurnToolTrace{
				ID:            id,
				Name:          name,
				Title:         ev.ToolTitle,
				Kind:          normalizeToolKind(ev.ToolKind, name),
				Status:        normalizeToolStatus(ev.Status),
				StartedAtMS:   nowMS,
				InputPreview:  formatRawJSONPreview(ev.RawInput, MaxToolPreviewBytes),
				OutputPreview: formatRawJSONPreview(ev.RawOutput, MaxToolPreviewBytes),
			}
			if len(ev.Locations) > 0 {
				tc.Locations = append([]ToolLocation(nil), ev.Locations...)
			}
			if len(ev.ToolBlocks) > 0 {
				applyToolBlocksToTrace(&tc, ev.ToolBlocks)
			}
			idx = len(s.tools)
			s.tools = append(s.tools, tc)
			s.toolIndex[id] = idx
			s.steps = append(s.steps, TurnStepTrace{Kind: "tool", ID: tc.ID})
			if isThinkEvent {
				s.recordThinkToolCall(tc.ID)
			}
		} else {
			tc := &s.tools[idx]
			// Preserve original tool name when a tool_call_update only carries a title fallback.
			if tc.Name == "" && ev.ToolName != "" {
				tc.Name = ev.ToolName
			} else if ev.ToolName != "" && ev.ToolName != ev.ToolTitle {
				tc.Name = ev.ToolName
			}
			if ev.ToolTitle != "" {
				tc.Title = ev.ToolTitle
			}
			if ev.ToolKind != "" {
				tc.Kind = normalizeToolKind(ev.ToolKind, tc.Name)
			} else if tc.Kind == "" || tc.Kind == "other" {
				tc.Kind = normalizeToolKind("", tc.Name)
			}
			if ev.Status != "" {
				tc.Status = normalizeToolStatus(ev.Status)
			}
			if (tc.Status == "completed" || tc.Status == "failed") && tc.StartedAtMS > 0 {
				dur := nowMS - tc.StartedAtMS
				if dur < 0 {
					dur = 0
				}
				tc.DurationMS = dur
			}
			if len(ev.Locations) > 0 {
				tc.Locations = append([]ToolLocation(nil), ev.Locations...)
			}
			if inPrev := formatRawJSONPreview(ev.RawInput, MaxToolPreviewBytes); inPrev != "" {
				tc.InputPreview = inPrev
			}
			if outPrev := formatRawJSONPreview(ev.RawOutput, MaxToolPreviewBytes); outPrev != "" {
				tc.OutputPreview = outPrev
			}
			if len(ev.ToolBlocks) > 0 {
				applyToolBlocksToTrace(tc, ev.ToolBlocks)
			}
			if isThinkEvent {
				s.recordThinkToolCall(tc.ID)
			}
		}
		s.updateSeq++
		toolCopy := cloneTurnToolTrace(s.tools[idx])
		return StreamDeltaPayload{
			UpdateSeq:  s.updateSeq,
			DeltaKind:  "tool_upsert",
			Phase:      s.phase,
			Tool:       &toolCopy,
			ThinkingMS: s.currentThinkingMS(nowMS),
			TSMS:       nowMS,
		}, true

	case "usage_update":
		used := ev.UsageUsed
		if used <= 0 && ev.Usage != nil && ev.Usage.InputTokens > 0 {
			used = ev.Usage.InputTokens
		}
		denom := ev.UsageSize
		if s.contextWindowTokens > 0 && (denom <= 0 || s.contextWindowTokens < denom) {
			denom = s.contextWindowTokens
		}
		if denom > 0 {
			pct := 0
			if used > 0 {
				pct = int((used*100 + denom/2) / denom)
				if pct > 100 {
					pct = 100
				}
				if pct < 0 {
					pct = 0
				}
				// Mark observed occupancy even when the rounded percentage is 0 so the
				// finalize fallback never overwrites it with cumulative input tokens.
				s.sawContextUsage = true
			}
			s.contextPct = pct
		}
		if cachedRead, ok := extractUsageUpdateCachedReadTokens(ev.Raw); ok && cachedRead > 0 {
			if s.usage == nil {
				s.usage = &SessionPromptUsage{}
			}
			s.usage.CachedReadTokens = cachedRead
		}
		if ev.Usage != nil {
			u := *ev.Usage
			if u.CachedReadTokens == 0 && s.usage != nil && s.usage.CachedReadTokens > 0 {
				u.CachedReadTokens = s.usage.CachedReadTokens
			}
			s.usage = &u
		}
		var cachedReadOut int64
		if s.usage != nil {
			cachedReadOut = s.usage.CachedReadTokens
		}
		s.updateSeq++
		return StreamDeltaPayload{
			UpdateSeq:        s.updateSeq,
			DeltaKind:        "usage",
			Phase:            s.phase,
			ThinkingMS:       s.currentThinkingMS(nowMS),
			ContextPct:       s.contextPct,
			CachedReadTokens: cachedReadOut,
			TSMS:             nowMS,
		}, true

	default:
		if ev.Reasoning != "" {
			return s.appendThought(ev.Reasoning, nowMS), true
		}
		if ev.Text != "" {
			return s.appendText(ev.Text, nowMS), true
		}
		return StreamDeltaPayload{}, false
	}
}

func (m *WorkerManager) publishStreamDelta(sessionID string, turnSeq int, payload StreamDeltaPayload) {
	if m == nil {
		return
	}
	_, ephemeral := m.ephemeralSessions.Load(sessionID)
	m.publishStreamDeltaChecked(sessionID, turnSeq, ephemeral, payload)
}

func (m *WorkerManager) publishStreamDeltaChecked(sessionID string, turnSeq int, ephemeral bool, payload StreamDeltaPayload) {
	if m == nil || m.bus == nil || ephemeral {
		return
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	m.bus.PublishEphemeral(notify.Event{
		Seq:       0,
		SessionID: sessionID,
		TurnSeq:   turnSeq,
		Layer:     1,
		Kind:      "stream_delta",
		Payload:   string(b),
		CreatedAt: m.clock.Now().Unix(),
	})
}

func (m *WorkerManager) beginTurnTrace(ms *managedSession, sessionID string, turnSeq int) {
	nowMS := m.clock.Now().UnixMilli()
	ms.mu.Lock()
	ms.activeTurn = newLiveTurnState(turnSeq, nowMS)
	ms.activeTurn.contextWindowTokens = int64(ms.cfg.Profile.ContextPolicy.ContextWindowTokens)
	updateSeq := ms.activeTurn.updateSeq
	m.publishStreamDeltaChecked(sessionID, turnSeq, ms.cfg.Ephemeral, StreamDeltaPayload{
		UpdateSeq: updateSeq,
		DeltaKind: "turn_start",
		Phase:     "starting",
		TSMS:      nowMS,
	})
	ms.mu.Unlock()
}

func (m *WorkerManager) resetTurnTrace(ms *managedSession, sessionID string) {
	nowMS := m.clock.Now().UnixMilli()
	ms.mu.Lock()
	if ms.activeTurn == nil {
		ms.mu.Unlock()
		return
	}
	turnSeq := ms.activeTurn.turnSeq
	updateSeq := ms.activeTurn.reset(nowMS)
	m.publishStreamDeltaChecked(sessionID, turnSeq, ms.cfg.Ephemeral, StreamDeltaPayload{
		UpdateSeq: updateSeq,
		DeltaKind: "turn_reset",
		Phase:     "starting",
		TSMS:      nowMS,
	})
	ms.mu.Unlock()
}

func stripTextSteps(steps []TurnStepTrace) []TurnStepTrace {
	if len(steps) == 0 {
		return steps
	}
	kept := make([]TurnStepTrace, 0, len(steps))
	for _, step := range steps {
		if step.Kind == "text" {
			continue
		}
		kept = append(kept, step)
	}
	return kept
}

func (m *WorkerManager) finalizeTurnTrace(ms *managedSession, assistantText string, usage *SessionPromptUsage, rewritten ...bool) *TurnTrace {
	nowMS := m.clock.Now().UnixMilli()
	ms.mu.Lock()
	defer ms.mu.Unlock()
	st := ms.activeTurn
	if st == nil {
		return nil
	}
	st.closeThinkingSpan(nowMS)
	st.phase = "done"
	if usage != nil {
		u := *usage
		if u.CachedReadTokens == 0 && st.usage != nil && st.usage.CachedReadTokens > 0 {
			u.CachedReadTokens = st.usage.CachedReadTokens
		}
		st.usage = &u
	}
	if !st.sawContextUsage && st.contextPct == 0 && st.contextWindowTokens > 0 &&
		st.usage != nil && st.usage.InputTokens > 0 && len(st.tools) == 0 {
		// Single-step fallback only: without live usage frames and without any tool call the
		// turn's input tokens are exactly one prompt. Multi-step turns (len(st.tools) > 0)
		// accumulate per-step input tokens, so a cumulative value would overcount wildly —
		// they keep ContextPct == 0 and let Layer 7's event-byte estimator measure it.
		pct := int((st.usage.InputTokens*100 + st.contextWindowTokens/2) / st.contextWindowTokens)
		if pct > 100 {
			pct = 100
		}
		if pct < 0 {
			pct = 0
		}
		st.contextPct = pct
	}
	isRewritten := len(rewritten) > 0 && rewritten[0]
	rawStreamText := st.rawText.String()
	snap := st.snapshot(nowMS, true)
	if isRewritten {
		// PostResponse middleware rewrote the assistant text: unconditionally update snap.Text
		// (even when empty or matching rawStreamText) and strip pre-middleware "text" steps
		// so rewritten text is never sliced at stale offsets.
		snap.Text = assistantText
		snap.Steps = stripTextSteps(snap.Steps)
	} else if assistantText != "" {
		if snap.Text == "" {
			snap.Text = assistantText
		} else if assistantText != snap.Text && assistantText != rawStreamText {
			snap.Text = assistantText
			snap.Steps = stripTextSteps(snap.Steps)
		}
	}
	snap.Steps = normalizeStepOffsets(snap.Text, snap.Steps)
	ms.activeTurn = nil
	return snap
}

func (m *WorkerManager) resolveSessionForUpdate(primarySessionID string, ev UpdateEvent) (*managedSession, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ms := m.sessions[primarySessionID]
	if ev.SessionID != "" && ms != nil {
		ms.mu.Lock()
		matchPrimary := ms.acpSessionID == "" || ms.acpSessionID == ev.SessionID
		ms.mu.Unlock()
		if !matchPrimary {
			for sid, cand := range m.sessions {
				cand.mu.Lock()
				matched := cand.acpSessionID == ev.SessionID
				cand.mu.Unlock()
				if matched {
					return cand, sid
				}
			}
		}
	}
	return ms, primarySessionID
}

func (m *WorkerManager) handleDriverUpdate(sessionID string, ev UpdateEvent) {
	ms, targetSID := m.resolveSessionForUpdate(sessionID, ev)
	var origUpdate func(UpdateEvent)
	if ms != nil {
		ms.mu.Lock()
		origUpdate = ms.cfg.Callbacks.OnUpdate
		ms.mu.Unlock()
	}
	if origUpdate != nil {
		origUpdate(ev)
	}
	if ev.Kind == "fake_ready" {
		if m.bus != nil {
			m.bus.Publish(notify.Event{
				SessionID: targetSID,
				Kind:      "fake_ready",
				Summary:   ev.Ready,
				CreatedAt: m.clock.Now().Unix(),
			})
		}
		return
	}
	if ms == nil {
		return
	}
	nowMS := m.clock.Now().UnixMilli()
	var planRec PlanRecorder
	ms.mu.Lock()
	if !ms.loadingSession && len(ev.Locations) > 0 {
		for _, loc := range ev.Locations {
			if rel, ok := normalizeWorktreeRelPath(ms.cfg.WorktreePath, loc.Path); ok {
				if ms.pendingTouchedPaths == nil {
					ms.pendingTouchedPaths = make(map[string]struct{})
				}
				ms.pendingTouchedPaths[rel] = struct{}{}
			}
		}
	}
	if ms.activeTurn != nil && !ms.loadingSession {
		turnSeq := ms.activeTurn.turnSeq
		prevTextLen := ms.activeTurn.text.Len()
		if delta, hasDelta := ms.activeTurn.applyUpdate(ev, nowMS); hasDelta {
			m.publishStreamDeltaChecked(targetSID, turnSeq, ms.cfg.Ephemeral, delta)
		}
		if !ms.activeTurn.planRecorded && ms.activeTurn.text.Len() > prevTextLen {
			// strings.Builder.String() returns the underlying buffer without copying, so
			// only the newly appended tail (plus the len("</plan>")-byte overlap needed to
			// catch a close tag split across chunks) has to be scanned. That keeps plan
			// detection O(len(ev.Text)) instead of O(full turn text) on every delta.
			full := ms.activeTurn.text.String()
			tailStart := prevTextLen - len("</plan>")
			if tailStart < 0 {
				tailStart = 0
			}
			if strings.Contains(strings.ToLower(full[tailStart:]), "</plan>") && containsPlanBlock(full) {
				ms.activeTurn.planRecorded = true
				ms.cfg.PolicyContext.ReplanRequired = false
				planRec = m.planRecorder
			}
		}
	}
	ms.mu.Unlock()
	// The plan recorder runs external callbacks, so it must never be invoked while
	// holding ms.mu.
	if planRec != nil {
		planRec(targetSID)
	}
}

// ActiveTurnSnapshot returns a deep copy of the live TurnTrace for sessionID (including
// accumulated Text and UpdateSeq) when a turn is currently running.
func (m *WorkerManager) ActiveTurnSnapshot(sessionID string) (*TurnTrace, bool) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return nil, false
	}
	m.mu.Lock()
	ms, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok || ms == nil {
		return nil, false
	}
	nowMS := m.clock.Now().UnixMilli()
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.activeTurn == nil {
		return nil, false
	}
	return ms.activeTurn.snapshot(nowMS, true), true
}

// HasActiveTurn reports whether sessionID currently has an in-flight ACP turn
// (including interactive sessions and flow worker sessions).
func (m *WorkerManager) HasActiveTurn(sessionID string) bool {
	if m == nil || sessionID == "" {
		return false
	}
	m.mu.Lock()
	ms := m.sessions[sessionID]
	m.mu.Unlock()
	if ms == nil {
		return false
	}
	ms.mu.Lock()
	active := ms.activeTurn != nil
	ms.mu.Unlock()
	return active
}

// RecordMCPToolCall records a built-in MCP tool invocation onto the active turn trace
// and broadcasts an ephemeral tool_upsert stream_delta frame.
func (m *WorkerManager) RecordMCPToolCall(sessionID, toolName, inputPreview, outputPreview string, isErr bool, startedAtMS, durationMS int64) {
	if m == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(toolName) == "" {
		return
	}
	m.mu.Lock()
	ms, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok || ms == nil {
		return
	}
	nowMS := m.clock.Now().UnixMilli()
	if startedAtMS <= 0 {
		startedAtMS = nowMS
	}
	if durationMS < 0 {
		durationMS = 0
	}
	status := "completed"
	if isErr {
		status = "failed"
	}

	ms.mu.Lock()
	onUpdate := ms.cfg.Callbacks.OnUpdate
	isOpenAI := strings.TrimSpace(ms.cfg.EngineSpec.Kind) == OpenAIHTTPDriverKind
	st := ms.activeTurn
	if st == nil {
		ms.mu.Unlock()
		return
	}
	st.closeThinkingSpan(nowMS)
	st.phase = "tool"
	st.autoToolSeq++
	id := fmt.Sprintf("mcp-%d", st.autoToolSeq)
	tc := TurnToolTrace{
		ID:            id,
		Name:          toolName,
		Title:         toolName,
		Kind:          normalizeToolKind("", toolName),
		Status:        status,
		StartedAtMS:   startedAtMS,
		DurationMS:    durationMS,
		InputPreview:  procutil.TruncateUTF8Bytes(inputPreview, MaxToolPreviewBytes),
		OutputPreview: procutil.TruncateUTF8Bytes(outputPreview, MaxToolPreviewBytes),
	}
	idx := len(st.tools)
	st.tools = append(st.tools, tc)
	st.toolIndex[id] = idx
	st.steps = append(st.steps, TurnStepTrace{Kind: "tool", ID: tc.ID})
	st.updateSeq++
	toolCopy := cloneTurnToolTrace(tc)
	delta := StreamDeltaPayload{
		UpdateSeq:  st.updateSeq,
		DeltaKind:  "tool_upsert",
		Phase:      st.phase,
		Tool:       &toolCopy,
		ThinkingMS: st.currentThinkingMS(nowMS),
		TSMS:       nowMS,
	}
	turnSeq := st.turnSeq
	m.publishStreamDeltaChecked(sessionID, turnSeq, ms.cfg.Ephemeral, delta)
	ms.mu.Unlock()

	// openai_http workers do not emit native ACP tool_call frames, so mirror the recorded
	// built-in MCP invocation into the live UpdateEvent stream (counts only; the canonical
	// trace entry lives in activeTurn.tools) to keep tool_call counts streaming live.
	if isOpenAI && onUpdate != nil {
		onUpdate(UpdateEvent{
			SessionID:  sessionID,
			Kind:       "tool_call",
			ToolCallID: id,
			ToolName:   toolName,
			Status:     status,
		})
	}
}

// RecordMidTurnSteer records one or more drained mid-turn steer messages onto the
// active turn trace and publishes ephemeral steer_inject stream_delta frames.
func (m *WorkerManager) RecordMidTurnSteer(sessionID string, texts ...string) {
	if m == nil || strings.TrimSpace(sessionID) == "" || len(texts) == 0 {
		return
	}
	m.mu.Lock()
	ms, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok || ms == nil {
		return
	}

	nowMS := m.clock.Now().UnixMilli()

	ms.mu.Lock()
	st := ms.activeTurn
	if st == nil {
		ms.mu.Unlock()
		return
	}
	turnSeq := st.turnSeq
	ephemeral := ms.cfg.Ephemeral
	for _, raw := range texts {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		st.closeThinkingSpan(nowMS)
		st.steerStepSeq++
		stepID := fmt.Sprintf("st-%d", st.steerStepSeq)
		curText := st.text.String()
		off := utf16Len(curText)
		if len(curText) > 0 && !strings.HasSuffix(curText, "\n\n") {
			st.needSteerTextSep = true
		}
		st.steps = append(st.steps, TurnStepTrace{
			Kind:       "steer",
			ID:         stepID,
			Text:       t,
			TextOffset: off,
		})
		st.updateSeq++
		m.publishStreamDeltaChecked(sessionID, turnSeq, ephemeral, StreamDeltaPayload{
			UpdateSeq:  st.updateSeq,
			DeltaKind:  "steer_inject",
			Phase:      st.phase,
			Text:       t,
			StepID:     stepID,
			TextOffset: off,
			ThinkingMS: st.currentThinkingMS(nowMS),
			TSMS:       nowMS,
		})
	}
	ms.mu.Unlock()
}
