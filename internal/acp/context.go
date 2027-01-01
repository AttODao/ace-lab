package acp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/procutil"
)

// FormatSystemStateDelta wraps one or more append-only state transition entries.
func FormatSystemStateDelta(items ...string) string {
	var clean []string
	for _, it := range items {
		t := strings.TrimSpace(it)
		if t != "" {
			clean = append(clean, t)
		}
	}
	if len(clean) == 0 {
		return ""
	}
	return "<system-state-delta>\n" + strings.Join(clean, "\n") + "\n</system-state-delta>"
}

// UnattendedDeltaBlock returns the append-only system-state-delta instructing unattended mode behavior.
func UnattendedDeltaBlock() string {
	return `<system-state-delta mode="unattended">
For reversible, non-destructive ambiguities, proceed without halting and emit <autonomous-decision>{"topic":"...","decision":"...","rationale":"...","impact":"low|medium"}</autonomous-decision>. For privileged, destructive, or 2FA boundaries, you MUST still call ace_request_handoff.
</system-state-delta>`
}

// HistoryTurn is one rendered turn of a session's prompt history. Content holds the
// exact text that was sent to (or will be replayed into) the engine, including any
// tail <system-state-delta> blocks appended to that turn.
type HistoryTurn struct {
	TurnSeq int
	Content string
}

const (
	stateDeltaOpenPrefix = "<system-state-delta"
	stateDeltaCloseTag   = "</system-state-delta>"
)

// stateDeltaBlock is a parsed <system-state-delta>...</system-state-delta> span.
type stateDeltaBlock struct {
	openTag string   // verbatim opening tag, e.g. `<system-state-delta>` or `<system-state-delta mode="unattended">`
	entries []string // logical entries in source order
	opaque  bool     // true for kind="replay" snapshots that must never be rewritten
}

// stateDeltaSegment is either plain text (block == nil) or one delta block.
type stateDeltaSegment struct {
	block *stateDeltaBlock
	text  string
}

// isStateDeltaEntryStart reports whether line begins a new logical entry inside a
// <system-state-delta> block. Rule/fact injections start with a `## Rule:` heading and
// absorb following non-entry lines as their body; mode toggles, replan notices and
// context-pressure advisories are single-line entries.
func isStateDeltaEntryStart(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return false
	}
	if strings.HasPrefix(t, "## ") {
		return true
	}
	low := strings.ToLower(t)
	return strings.HasPrefix(low, "mode switched to") ||
		strings.HasPrefix(low, "mode=") ||
		strings.HasPrefix(low, "mode:") ||
		strings.HasPrefix(low, "identical error fingerprint") ||
		strings.HasPrefix(low, "context_pressure:")
}

// isModeToggleStateDeltaEntry reports whether entry is a mode-switch notice
// (for example `mode=ask`, `mode=act`, or `Mode switched to ...`) that supersedes
// every earlier mode toggle in the same history.
func isModeToggleStateDeltaEntry(entry string) bool {
	low := strings.ToLower(strings.TrimSpace(entry))
	return strings.HasPrefix(low, "mode switched to") ||
		strings.HasPrefix(low, "mode=") ||
		strings.HasPrefix(low, "mode:")
}

// normalizeStateDeltaEntry returns the exact dedupe key for a delta entry: trailing
// horizontal whitespace is stripped per line and surrounding blank lines are trimmed.
func normalizeStateDeltaEntry(entry string) string {
	lines := splitLinesNoTrailingEmpty(entry)
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// parseStateDeltaEntries splits a delta block body into logical entries.
func parseStateDeltaEntries(body string) []string {
	lines := splitLinesNoTrailingEmpty(body)
	var entries []string
	var cur []string
	curIsHeading := false
	flush := func() {
		if len(cur) == 0 {
			return
		}
		entries = append(entries, strings.TrimRight(strings.Join(cur, "\n"), "\n"))
		cur = nil
		curIsHeading = false
	}
	for _, raw := range lines {
		line := strings.TrimRight(raw, " \t")
		if strings.TrimSpace(line) == "" {
			if curIsHeading {
				cur = append(cur, "")
			}
			continue
		}
		if isStateDeltaEntryStart(line) {
			flush()
			cur = append(cur, line)
			curIsHeading = strings.HasPrefix(strings.TrimSpace(line), "## ")
			continue
		}
		if curIsHeading {
			cur = append(cur, line)
			continue
		}
		flush()
		cur = append(cur, line)
	}
	flush()
	return entries
}

// splitStateDeltaSegments splits content into alternating plain-text and delta-block
// segments. Unclosed or truncated tags are left as plain text.
func splitStateDeltaSegments(content string) []stateDeltaSegment {
	var segs []stateDeltaSegment
	rest := content
	for {
		openIdx := strings.Index(rest, stateDeltaOpenPrefix)
		if openIdx < 0 {
			break
		}
		tagEnd := strings.IndexByte(rest[openIdx:], '>')
		if tagEnd < 0 {
			break
		}
		openTag := rest[openIdx : openIdx+tagEnd+1]
		bodyStart := openIdx + tagEnd + 1
		closeIdx := strings.Index(rest[bodyStart:], stateDeltaCloseTag)
		if closeIdx < 0 {
			break
		}
		if openIdx > 0 {
			segs = append(segs, stateDeltaSegment{text: rest[:openIdx]})
		}
		segs = append(segs, stateDeltaSegment{block: parseStateDeltaBlock(openTag, rest[bodyStart:bodyStart+closeIdx])})
		rest = rest[bodyStart+closeIdx+len(stateDeltaCloseTag):]
	}
	if rest != "" {
		segs = append(segs, stateDeltaSegment{text: rest})
	}
	return segs
}

func parseStateDeltaBlock(openTag, body string) *stateDeltaBlock {
	blk := &stateDeltaBlock{openTag: openTag}
	if strings.Contains(openTag, `kind="replay"`) {
		blk.opaque = true
		blk.entries = []string{strings.Trim(body, "\n")}
		return blk
	}
	blk.entries = parseStateDeltaEntries(body)
	return blk
}

func rebuildStateDeltaBlock(openTag string, entries []string) string {
	return openTag + "\n" + strings.Join(entries, "\n") + "\n" + stateDeltaCloseTag
}

// CompactTailSystemStateDeltas returns a KV-cache-safe copy of history in which
// superseded <system-state-delta> entries in older turns are coalesced:
//
//   - The last verbatimRecentTurns turns are returned 100% verbatim (never rewritten).
//   - Mode-toggle entries (`mode=ask` / `mode=act` / `Mode switched to ...`) are
//     superseded: every older toggle is dropped while the latest effective state survives.
//   - Exact duplicate rule/fact (and any other identical) entries are deduplicated, keeping
//     the latest occurrence and removing redundant earlier copies.
//   - A block whose every entry was dropped is stripped together with its wrapper and the
//     blank-line separator that surrounded it.
//   - Opaque kind="replay" snapshots are never rewritten.
//
// The input slice is never mutated and StaticPrefix / frozen_prefix_sha256 are untouched,
// so the KV-cache prefix stays byte-for-byte identical across Ask <-> Act switches.
func CompactTailSystemStateDeltas(history []HistoryTurn, verbatimRecentTurns int) []HistoryTurn {
	out := make([]HistoryTurn, len(history))
	copy(out, history)
	if verbatimRecentTurns < 0 {
		verbatimRecentTurns = 0
	}
	olderCount := len(out) - verbatimRecentTurns
	if olderCount <= 0 {
		return out
	}

	type deltaEntryRef struct {
		turn  int
		seg   int
		entry int
	}
	lastModeToggle := deltaEntryRef{turn: -1}
	lastByKey := make(map[string]deltaEntryRef)
	parsed := make([][]stateDeltaSegment, olderCount)

	for t := 0; t < olderCount; t++ {
		segs := splitStateDeltaSegments(out[t].Content)
		parsed[t] = segs
		for si := range segs {
			blk := segs[si].block
			if blk == nil || blk.opaque {
				continue
			}
			for ei, entry := range blk.entries {
				ref := deltaEntryRef{turn: t, seg: si, entry: ei}
				if isModeToggleStateDeltaEntry(entry) {
					lastModeToggle = ref
					continue
				}
				lastByKey[normalizeStateDeltaEntry(entry)] = ref
			}
		}
	}

	for t := 0; t < olderCount; t++ {
		changed := false
		var b strings.Builder
		prevDropped := false
		for si, seg := range parsed[t] {
			if seg.block == nil {
				text := seg.text
				if prevDropped {
					text = strings.TrimLeft(text, "\n")
				}
				b.WriteString(text)
				prevDropped = false
				continue
			}
			blk := seg.block
			if blk.opaque {
				b.WriteString(rebuildStateDeltaBlock(blk.openTag, blk.entries))
				prevDropped = false
				continue
			}
			kept := make([]string, 0, len(blk.entries))
			for ei, entry := range blk.entries {
				ref := deltaEntryRef{turn: t, seg: si, entry: ei}
				keep := true
				if isModeToggleStateDeltaEntry(entry) {
					keep = ref == lastModeToggle
				} else {
					keep = lastByKey[normalizeStateDeltaEntry(entry)] == ref
				}
				if keep {
					kept = append(kept, entry)
				} else {
					changed = true
				}
			}
			if len(kept) == 0 {
				prevDropped = true
				continue
			}
			b.WriteString(rebuildStateDeltaBlock(blk.openTag, kept))
			prevDropped = false
		}
		if !changed {
			continue
		}
		rebuilt := b.String()
		if prevDropped {
			rebuilt = strings.TrimRight(rebuilt, "\n")
		}
		out[t].Content = rebuilt
	}
	return out
}

// compactTurnRecordStateDeltas coalesces superseded <system-state-delta> entries in the
// prune-eligible older turns (TurnSeq < cutoff) while leaving every turn at or after
// cutoff byte-for-byte verbatim.
func compactTurnRecordStateDeltas(turns []TurnRecord, cutoff int) {
	var idx []int
	var older []HistoryTurn
	for i := range turns {
		if turns[i].TurnSeq < cutoff && strings.Contains(turns[i].UserPrompt, stateDeltaOpenPrefix) {
			idx = append(idx, i)
			older = append(older, HistoryTurn{TurnSeq: turns[i].TurnSeq, Content: turns[i].UserPrompt})
		}
	}
	if len(older) == 0 {
		return
	}
	compacted := CompactTailSystemStateDeltas(older, 0)
	for k, i := range idx {
		turns[i].UserPrompt = compacted[k].Content
	}
}

var (
	reanchorOpenTagRE  = regexp.MustCompile(`(?i)^<reanchor(?:\s+[^>]*)?>`)
	reanchorCloseTagRE = regexp.MustCompile(`(?i)</reanchor>$`)
	defaultReanchorMap = map[string]string{
		"project_monograms": "GN",
		"worktree_path":     "none",
		"target_paths":      "none",
		"gate_names":        "none",
		"remaining_strikes": "3",
	}
)

// FormatReanchor renders a dynamic tail reanchor template using allowlisted {var} substitutions,
// applying safe defaults for omitted placeholders and normalizing merged <reanchor> blocks into a single tag.
func FormatReanchor(tmpl string, vars map[string]string) string {
	t := strings.TrimSpace(tmpl)
	if t == "" {
		return ""
	}
	effective := make(map[string]string, len(defaultReanchorMap)+len(vars))
	for k, v := range defaultReanchorMap {
		effective[k] = v
	}
	for k, v := range vars {
		if strings.TrimSpace(v) != "" {
			effective[k] = v
		}
	}
	rendered := t
	keys := make([]string, 0, len(effective))
	for k := range effective {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		rendered = strings.ReplaceAll(rendered, "{"+k+"}", effective[k])
	}
	trimmedRendered := strings.TrimSpace(rendered)
	lower := strings.ToLower(trimmedRendered)
	if reanchorOpenTagRE.MatchString(trimmedRendered) &&
		reanchorCloseTagRE.MatchString(trimmedRendered) &&
		strings.Count(lower, "<reanchor") == 1 &&
		strings.Count(lower, "</reanchor>") == 1 {
		return trimmedRendered
	}
	if strings.Contains(lower, "<reanchor") || strings.Contains(lower, "</reanchor>") {
		rawLines := strings.Split(strings.ReplaceAll(trimmedRendered, "\r\n", "\n"), "\n")
		var clean []string
		for _, ln := range rawLines {
			s := strings.TrimSpace(ln)
			s = reanchorOpenTagRE.ReplaceAllString(s, "")
			s = reanchorCloseTagRE.ReplaceAllString(s, "")
			s = strings.TrimSpace(s)
			if s != "" {
				clean = append(clean, s)
			}
		}
		if len(clean) == 0 {
			return ""
		}
		return "<reanchor>\n" + strings.Join(clean, "\n") + "\n</reanchor>"
	}
	return "<reanchor>\n" + rendered + "\n</reanchor>"
}

// AutonomousDecision represents a validated <autonomous-decision> ledger record.
type AutonomousDecision struct {
	Topic     string `json:"topic"`
	Decision  string `json:"decision"`
	Rationale string `json:"rationale"`
	Impact    string `json:"impact"`
}

var autonomousDecisionRE = regexp.MustCompile(`(?s)<autonomous-decision>\s*(.*?)\s*</autonomous-decision>`)

// ParseAutonomousDecisions extracts and validates all <autonomous-decision> blocks from text.
func ParseAutonomousDecisions(text string) ([]AutonomousDecision, []string) {
	matches := autonomousDecisionRE.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil, nil
	}
	var decisions []AutonomousDecision
	var errs []string
	for i, m := range matches {
		var d AutonomousDecision
		dec := json.NewDecoder(strings.NewReader(m[1]))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&d); err != nil {
			errs = append(errs, fmt.Sprintf("autonomous-decision[%d]: invalid JSON: %v", i, err))
			continue
		}
		if strings.TrimSpace(d.Topic) == "" || strings.TrimSpace(d.Decision) == "" || strings.TrimSpace(d.Rationale) == "" {
			errs = append(errs, fmt.Sprintf("autonomous-decision[%d]: topic, decision, and rationale are required", i))
			continue
		}
		if d.Impact != "low" && d.Impact != "medium" {
			errs = append(errs, fmt.Sprintf("autonomous-decision[%d]: impact %q must be low or medium", i, d.Impact))
			continue
		}
		decisions = append(decisions, d)
	}
	return decisions, errs
}

var (
	ansiRE     = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	tempPathRE = regexp.MustCompile(`(?:/tmp|/var/tmp|/var/folders)/[^\s:'"]+`)
	isoTSRE    = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`)
	hexPrefRE  = regexp.MustCompile(`(?i)\b0x[0-9a-f]+\b`)
	hexHashRE  = regexp.MustCompile(`(?i)\b[0-9a-f]{12,64}\b`)
	lineColRE  = regexp.MustCompile(`:\d+(?::\d+)?\b`)
	lineNumRE  = regexp.MustCompile(`(?i)\bline\s+\d+\b`)
	wsRE       = regexp.MustCompile(`\s+`)
)

// NormalizeErrorFingerprint normalizes raw error text (first 4 KiB, backed off to a valid UTF-8
// rune boundary) by stripping ANSI escapes, configured and ephemeral temp paths, timestamps,
// hex addresses/hashes, and line/column numbers, returning a deterministic 16-char lowercase hex
// SHA-256 prefix.
func NormalizeErrorFingerprint(raw string, pathsToStrip ...string) string {
	raw = procutil.TruncateUTF8Bytes(raw, 4096)
	s := ansiRE.ReplaceAllString(raw, "")
	if len(pathsToStrip) > 0 {
		sorted := append([]string(nil), pathsToStrip...)
		sort.Slice(sorted, func(i, j int) bool {
			return len(sorted[i]) > len(sorted[j])
		})
		for _, p := range sorted {
			if p != "" {
				s = strings.ReplaceAll(s, p, "<PATH>")
			}
		}
	}
	s = tempPathRE.ReplaceAllString(s, "<PATH>")
	s = isoTSRE.ReplaceAllString(s, "<TS>")
	s = hexPrefRE.ReplaceAllString(s, "<HEX>")
	s = hexHashRE.ReplaceAllString(s, "<HEX>")
	s = lineColRE.ReplaceAllString(s, ":<LINE>")
	s = lineNumRE.ReplaceAllString(s, ":<LINE>")
	s = strings.ToLower(strings.TrimSpace(wsRE.ReplaceAllString(s, " ")))
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// ReplanTracker tracks consecutive identical normalized error fingerprints and emits a
// replan <system-state-delta> when max_same_error_before_replan is reached.
type ReplanTracker struct {
	mu      sync.Mutex
	lastFP  string
	count   int
	maxSame int
}

// NewReplanTracker constructs a ReplanTracker with threshold maxSameErrorBeforeReplan.
func NewReplanTracker(maxSameErrorBeforeReplan int) *ReplanTracker {
	return &ReplanTracker{maxSame: maxSameErrorBeforeReplan}
}

// RecordFailure records an error string and returns (true, fp, delta) when consecutive repeats
// reach max_same_error_before_replan.
func (t *ReplanTracker) RecordFailure(raw string, pathsToStrip ...string) (trigger bool, fp string, delta string) {
	fp = NormalizeErrorFingerprint(raw, pathsToStrip...)
	t.mu.Lock()
	defer t.mu.Unlock()
	if fp == t.lastFP {
		t.count++
	} else {
		t.lastFP = fp
		t.count = 1
	}
	if t.maxSame > 0 && t.count >= t.maxSame {
		return true, fp, FormatSystemStateDelta(fmt.Sprintf(
			"Identical error fingerprint %s repeated %d times. Output a revised <plan> with a new root-cause hypothesis before editing.",
			fp, t.count,
		))
	}
	return false, fp, ""
}

// Reset clears the consecutive error tracking state after a green step or plan revision.
func (t *ReplanTracker) Reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lastFP = ""
	t.count = 0
}

var inlineAPIErrorTokens = []string{
	"api error:",
	"upstream api error",
	"overloaded_error",
	"rate_limit_error",
	"resource_exhausted",
	"invalid_request_error",
	"\"type\":\"api_error\"",
	"\"type\": \"api_error\"",
	"internal_server_error",
}

var inlineAPIErrorPrefixes = []string{
	"api error:",
	"error:",
	"upstream ",
	"provider error",
	"rpc error",
	"request failed",
	"http 4",
	"http 5",
	"status 4",
	"status 5",
	"failed:",
	"400 ",
	"429 ",
	"500 ",
	"502 ",
	"503 ",
	"529 ",
	"overloaded_error",
	"rate_limit_error",
	"resource_exhausted",
	"invalid_request_error",
	"internal_server_error",
}

func matchInlineAPIErrorToken(lower string) (string, bool) {
	for _, tok := range inlineAPIErrorTokens {
		if strings.Contains(lower, tok) {
			return tok, true
		}
	}
	return "", false
}

func isMarkdownHeadingLine(trimmedLine string) bool {
	i := 0
	for i < len(trimmedLine) && trimmedLine[i] == '#' {
		i++
	}
	return i > 0 && i < len(trimmedLine) && trimmedLine[i] == ' '
}

func hasMarkdownFormatting(lines []string) bool {
	for _, raw := range lines {
		ln := strings.TrimSpace(raw)
		if ln == "" {
			continue
		}
		if isMarkdownHeadingLine(ln) ||
			strings.HasPrefix(ln, "- ") ||
			strings.HasPrefix(ln, "* ") ||
			strings.HasPrefix(ln, "+ ") ||
			strings.HasPrefix(ln, "> ") ||
			strings.Contains(ln, "**") ||
			strings.Contains(ln, "__") ||
			strings.Contains(ln, "](") {
			return true
		}
		i := 0
		for i < len(ln) && ln[i] >= '0' && ln[i] <= '9' {
			i++
		}
		if i > 0 && i+1 < len(ln) && (ln[i] == '.' || ln[i] == ')') && ln[i+1] == ' ' {
			return true
		}
	}
	return false
}

// DetectInlineAPIError checks whether assistant text is a standalone inline upstream API error payload.
func DetectInlineAPIError(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || len(trimmed) > 1024 {
		return "", false
	}
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") && json.Valid([]byte(trimmed)) {
		return matchInlineAPIErrorToken(strings.ToLower(trimmed))
	}
	if len(trimmed) > 512 {
		return "", false
	}
	norm := strings.ReplaceAll(trimmed, "\r\n", "\n")
	if strings.Contains(norm, "```") || strings.Contains(norm, "`") {
		return "", false
	}
	rawLines := strings.Split(norm, "\n")
	nonEmpty := make([]string, 0, len(rawLines))
	for _, ln := range rawLines {
		t := strings.TrimSpace(ln)
		if t == "" {
			return "", false
		}
		if isMarkdownHeadingLine(t) {
			return "", false
		}
		nonEmpty = append(nonEmpty, t)
	}
	if len(nonEmpty) == 0 || len(nonEmpty) > 6 {
		return "", false
	}
	firstLower := strings.ToLower(nonEmpty[0])
	hasPrefix := false
	for _, p := range inlineAPIErrorPrefixes {
		if strings.HasPrefix(firstLower, p) {
			hasPrefix = true
			break
		}
	}
	if !hasPrefix || hasMarkdownFormatting(nonEmpty) {
		return "", false
	}
	return matchInlineAPIErrorToken(strings.ToLower(norm))
}

// ToolOutput represents one historical tool output inside a TurnRecord.
type ToolOutput struct {
	ToolName  string
	Content   string
	CASSHA256 string // optional bare 64-hex digest if already spilled to CAS
	Pruned    bool   // true once replaced with a Stage 1 pruned stub
}

// TurnRecord represents a single historical turn used for Stage 1 pruning and replay/handoff prep.
type TurnRecord struct {
	TurnSeq     int
	UserPrompt  string
	Assistant   string
	ToolOutputs []ToolOutput
}

var prunedToolOutputStubRE = regexp.MustCompile(`^\[Pruned Turn \d+: \d+ lines, cas:sha256:[0-9a-f]{64}; head/tail 10 lines\]$`)

func isPrunedToolOutputStub(content string) bool {
	lines := splitLinesNoTrailingEmpty(content)
	if len(lines) != 22 {
		return false
	}
	return prunedToolOutputStubRE.MatchString(lines[0]) && lines[11] == "..."
}

// Stage 1 pruning normalization and Layer 7 compaction hysteresis constants.
const (
	// DefaultPruneAfterTurns is the canonical prune_after_turns default: a
	// configured 0 deterministically means "use the default" everywhere.
	DefaultPruneAfterTurns = 8
	// CompactionHysteresisMarginPct is the percentage headroom below the handoff
	// threshold that keeps Stage 1 pruning from triggering a Stage 2 LLM summary.
	CompactionHysteresisMarginPct = 10
	// MinTurnsBetweenAutoCompactions is the cooldown (in turns) that prevents
	// back-to-back thrashing auto-compactions unless the emergency margin is crossed.
	MinTurnsBetweenAutoCompactions = 2
)

// PruneHistoryStage1 applies zero-LLM Stage 1 pruning strictly to turns where
// turn.TurnSeq < currentTurn - pruneAfterTurns and tool output line count > 20.
// Larger tool outputs are spilled to CAS (when blobStore != nil and not already spilled)
// and replaced with "[Pruned Turn K: N lines, cas:sha256:<64hex>; head/tail 10 lines]".
func PruneHistoryStage1(
	ctx context.Context,
	turns []TurnRecord,
	currentTurn, pruneAfterTurns int,
	blobStore *blobs.Store,
	dbStore *db.Store,
	nowUnix int64,
) ([]TurnRecord, error) {
	if pruneAfterTurns <= 0 {
		pruneAfterTurns = DefaultPruneAfterTurns
	}
	cutoff := currentTurn - pruneAfterTurns
	out := make([]TurnRecord, len(turns))
	for i, tr := range turns {
		cp := TurnRecord{
			TurnSeq:     tr.TurnSeq,
			UserPrompt:  tr.UserPrompt,
			Assistant:   tr.Assistant,
			ToolOutputs: make([]ToolOutput, len(tr.ToolOutputs)),
		}
		for j, to := range tr.ToolOutputs {
			if to.Pruned || isPrunedToolOutputStub(to.Content) {
				to.Pruned = true
				cp.ToolOutputs[j] = to
				continue
			}
			if tr.TurnSeq >= cutoff {
				cp.ToolOutputs[j] = to
				continue
			}
			lines := splitLinesNoTrailingEmpty(to.Content)
			if len(lines) <= 20 {
				cp.ToolOutputs[j] = to
				continue
			}
			bareSHA := to.CASSHA256
			if bareSHA != "" {
				norm, err := blobs.NormalizeSHA256Hex(bareSHA)
				if err != nil {
					return nil, fmt.Errorf("acp: invalid tool output sha256: %w", err)
				}
				bareSHA = norm
			} else if blobStore != nil {
				rec, err := blobStore.PutBytes(ctx, []byte(to.Content), "text/plain")
				if err != nil {
					return nil, fmt.Errorf("acp: spill pruned tool output turn %d: %w", tr.TurnSeq, err)
				}
				if dbStore != nil {
					if err := dbStore.RecordAttachment(ctx, rec, nowUnix); err != nil {
						return nil, fmt.Errorf("acp: record pruned tool attachment turn %d: %w", tr.TurnSeq, err)
					}
				}
				bareSHA = rec.SHA256
			} else {
				sum := sha256.Sum256([]byte(to.Content))
				bareSHA = hex.EncodeToString(sum[:])
			}
			head := strings.Join(lines[:10], "\n")
			tail := strings.Join(lines[len(lines)-10:], "\n")
			cp.ToolOutputs[j] = ToolOutput{
				ToolName:  to.ToolName,
				CASSHA256: bareSHA,
				Pruned:    true,
				Content: fmt.Sprintf(
					"[Pruned Turn %d: %d lines, cas:sha256:%s; head/tail 10 lines]\n%s\n...\n%s",
					tr.TurnSeq, len(lines), bareSHA, head, tail,
				),
			}
		}
		out[i] = cp
	}
	compactTurnRecordStateDeltas(out, cutoff)
	return out, nil
}

func splitLinesNoTrailingEmpty(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// FormatReplayContext renders Stage 1 pruned history plus optional git status/diff summary
// for retry recovery or session replay.
func FormatReplayContext(turns []TurnRecord, gitStatus, gitDiffStat string) string {
	var b strings.Builder
	b.WriteString("<system-state-delta kind=\"replay\">\n")
	for _, tr := range turns {
		if tr.UserPrompt != "" {
			fmt.Fprintf(&b, "[Turn %d User]: %s\n", tr.TurnSeq, tr.UserPrompt)
		}
		for _, to := range tr.ToolOutputs {
			fmt.Fprintf(&b, "[Turn %d Tool %s]:\n%s\n", tr.TurnSeq, to.ToolName, to.Content)
		}
		if tr.Assistant != "" {
			fmt.Fprintf(&b, "[Turn %d Assistant]: %s\n", tr.TurnSeq, tr.Assistant)
		}
	}
	if strings.TrimSpace(gitStatus) != "" {
		fmt.Fprintf(&b, "[git status --short]:\n%s\n", strings.TrimSpace(gitStatus))
	}
	if strings.TrimSpace(gitDiffStat) != "" {
		fmt.Fprintf(&b, "[git diff --stat]:\n%s\n", strings.TrimSpace(gitDiffStat))
	}
	b.WriteString("</system-state-delta>")
	return b.String()
}

// neutralizeSystemStateDeltaCloseTag rewrites every embedded `</system-state-delta>` closing
// tag (case-insensitive) so untrusted summary text can never break out of its
// `<system-state-delta>` wrapper and spoof additional system-state instructions.
func neutralizeSystemStateDeltaCloseTag(s string) string {
	if len(s) < len(stateDeltaCloseTag) {
		return s
	}
	var b strings.Builder
	last := 0
	for i := 0; i <= len(s)-len(stateDeltaCloseTag); {
		if s[i] == '<' && strings.EqualFold(s[i:i+len(stateDeltaCloseTag)], stateDeltaCloseTag) {
			if b.Len() == 0 {
				b.Grow(len(s) + 8)
			}
			b.WriteString(s[last:i])
			b.WriteString(`<\/system-state-delta>`)
			i += len(stateDeltaCloseTag)
			last = i
			continue
		}
		i++
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// FormatCompactionContext renders a post-compaction summary block for fresh-session replay
// together with the current git status/diff summary. It returns "" when summary is blank.
func FormatCompactionContext(summary, gitStatus, gitDiffStat string) string {
	trimmed := strings.TrimSpace(summary)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("<system-state-delta kind=\"compaction\">\n")
	b.WriteString(neutralizeSystemStateDeltaCloseTag(trimmed))
	b.WriteString("\n")
	if strings.TrimSpace(gitStatus) != "" {
		fmt.Fprintf(&b, "[git status --short]:\n%s\n", strings.TrimSpace(gitStatus))
	}
	if strings.TrimSpace(gitDiffStat) != "" {
		fmt.Fprintf(&b, "[git diff --stat]:\n%s\n", strings.TrimSpace(gitDiffStat))
	}
	b.WriteString("</system-state-delta>")
	return b.String()
}
