package edit

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

type fuzzyStrategy struct {
	mode string
}

func (s fuzzyStrategy) Mode() string { return s.mode }

func (fuzzyStrategy) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":     map[string]any{"type": "string"},
			"action":   map[string]any{"type": "string", "enum": []string{"edit", "create", "delete"}, "description": "Optional file operation: 'edit' (default) applies old_text/new_text; 'create' writes a new file from content (or new_text/replacement); 'delete' removes the file."},
			"content":  map[string]any{"type": "string", "description": "Full file content for action='create'."},
			"old_text": map[string]any{"type": "string"},
			"new_text": map[string]any{"type": "string"},
		},
		"required": []string{"path"},
	}
}

func (fuzzyStrategy) TargetPaths(req EditRequest) ([]string, error) {
	p := req.ResolvedPath
	if p == "" {
		p = req.DisplayPath
	}
	if p == "" {
		return nil, fmt.Errorf("%w: missing path", ErrInvalidEdit)
	}
	return []string{p}, nil
}

func (s fuzzyStrategy) Apply(req EditRequest) (EditResult, error) {
	target := req.ResolvedPath
	if target == "" {
		target = req.DisplayPath
	}
	_, stage, err := ApplyFuzzy4StageFile(target, req.OldText, req.NewText, req.MaxSingleEditLines, req.Authorize)
	if err != nil {
		return EditResult{MatchStage: stage}, err
	}
	display := req.DisplayPath
	if display == "" {
		display = target
	}
	return EditResult{
		TouchedPaths: []string{display},
		Summary:      fmt.Sprintf("edited %s (%s stage %d)", display, s.mode, stage),
		MatchStage:   stage,
	}, nil
}

// ApplyFuzzy4Stage applies the 4-stage matcher:
// Stage 1: Exact, Stage 2: Line-Trimmed, Stage 3: Relative-IndentNormalized,
// Stage 4: Block-Anchor + rune Levenshtein >= 0.85 (requiring >= 2 lines).
// Any stage matching more than 1 candidate immediately returns ErrAmbiguousMatch.
func ApplyFuzzy4Stage(content, oldText, newText string, maxSingleEditLines int) (string, int, error) {
	if oldText == "" {
		return "", 0, fmt.Errorf("%w: old_text must be non-empty", ErrInvalidEdit)
	}
	if !utf8.ValidString(content) || !utf8.ValidString(oldText) || !utf8.ValidString(newText) {
		return "", 0, fmt.Errorf("%w: invalid UTF-8 input", ErrInvalidEdit)
	}

	doc := parseDocLines(content)
	oldLines := splitReplacementLines(oldText)
	if len(oldLines) == 0 {
		return "", 0, fmt.Errorf("%w: old_text has zero lines", ErrInvalidEdit)
	}
	newLines := splitReplacementLines(newText)
	if err := checkLineLimit(len(oldLines), len(newLines), maxSingleEditLines); err != nil {
		return "", 0, err
	}
	if doc.empty || len(oldLines) > len(doc.lines) {
		return "", 0, fmt.Errorf("%w: block not found", ErrNoFuzzyMatch)
	}

	// Stage 1: Exact line match.
	if idx, count := findExactMatches(doc.lines, oldLines); count > 1 {
		return "", 1, fmt.Errorf("%w: stage 1 exact found %d matches", ErrAmbiguousMatch, count)
	} else if count == 1 {
		formatted, ferr := doc.formatChecked(spliceLines(doc.lines, idx, len(oldLines), newLines))
		return formatted, 1, ferr
	}

	// Stage 3: Relative-indent normalized match (multi-line blocks).
	// Evaluated before line-trimmed because uniform base-indent shifts are strictly tighter
	// than arbitrary per-line whitespace stripping, keeping Stage 3 reachable and preferring
	// exact relative nesting when multiple whitespace-equivalent blocks exist.
	if len(oldLines) >= 2 {
		if idx, count := findRelativeIndentMatches(doc.lines, oldLines); count > 1 {
			return "", 3, fmt.Errorf("%w: stage 3 relative-indent found %d matches", ErrAmbiguousMatch, count)
		} else if count == 1 {
			reindented := reindentRelative(doc.lines[idx:idx+len(oldLines)], oldLines, newLines)
			formatted, ferr := doc.formatChecked(spliceLines(doc.lines, idx, len(oldLines), reindented))
			return formatted, 3, ferr
		}
	}

	// Stage 2: Line-trimmed match with base-indent re-indentation.
	if idx, count := findTrimmedMatches(doc.lines, oldLines); count > 1 {
		return "", 2, fmt.Errorf("%w: stage 2 line-trimmed found %d matches", ErrAmbiguousMatch, count)
	} else if count == 1 {
		reindented := reindentByFirstNonEmpty(doc.lines[idx:idx+len(oldLines)], oldLines, newLines)
		formatted, ferr := doc.formatChecked(spliceLines(doc.lines, idx, len(oldLines), reindented))
		return formatted, 2, ferr
	}

	// Stage 4: Block-anchor + rune-level Levenshtein >= 0.85 (requires >= 2 lines).
	if len(oldLines) < 2 {
		return "", 0, fmt.Errorf("%w: stage 4 requires at least 2 lines", ErrNoFuzzyMatch)
	}
	if idx, count := findBlockAnchorMatches(doc.lines, oldLines, 0.85); count > 1 {
		return "", 4, fmt.Errorf("%w: stage 4 block-anchor found %d matches", ErrAmbiguousMatch, count)
	} else if count == 1 {
		reindented := reindentByFirstNonEmpty(doc.lines[idx:idx+len(oldLines)], oldLines, newLines)
		formatted, ferr := doc.formatChecked(spliceLines(doc.lines, idx, len(oldLines), reindented))
		return formatted, 4, ferr
	}

	return "", 0, fmt.Errorf("%w: no match across all 4 stages", ErrNoFuzzyMatch)
}

// ApplyFuzzy4StageFile reads path, applies ApplyFuzzy4Stage, and writes atomically preserving permissions.
func ApplyFuzzy4StageFile(path, oldText, newText string, maxSingleEditLines int, auth PathAuthorizer) (string, int, error) {
	if auth != nil {
		if err := auth(path); err != nil {
			return "", 0, err
		}
	}
	data, perm, err := readRegularFile(path)
	if err != nil {
		return "", 0, err
	}
	updated, stage, err := ApplyFuzzy4Stage(string(data), oldText, newText, maxSingleEditLines)
	if err != nil {
		return "", stage, err
	}
	if err := atomicWriteFile(path, []byte(updated), perm); err != nil {
		return "", stage, err
	}
	return updated, stage, nil
}

func findExactMatches(doc, needle []string) (firstIdx, count int) {
	limit := len(doc) - len(needle)
	for i := 0; i <= limit; i++ {
		ok := true
		for k := range needle {
			if doc[i+k] != needle[k] {
				ok = false
				break
			}
		}
		if ok {
			if count == 0 {
				firstIdx = i
			}
			count++
		}
	}
	return firstIdx, count
}

func findTrimmedMatches(doc, needle []string) (firstIdx, count int) {
	trimmedNeedle := make([]string, len(needle))
	for k, l := range needle {
		trimmedNeedle[k] = strings.TrimSpace(l)
	}
	limit := len(doc) - len(needle)
	for i := 0; i <= limit; i++ {
		ok := true
		for k := range trimmedNeedle {
			if strings.TrimSpace(doc[i+k]) != trimmedNeedle[k] {
				ok = false
				break
			}
		}
		if ok {
			if count == 0 {
				firstIdx = i
			}
			count++
		}
	}
	return firstIdx, count
}

func leadingWS(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] != ' ' && s[i] != '\t' {
			return s[:i]
		}
	}
	return s
}

func commonLeadingWS(lines []string) string {
	first := true
	common := ""
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		ws := leadingWS(l)
		if first {
			common = ws
			first = false
			continue
		}
		n := min(len(common), len(ws))
		j := 0
		for j < n && common[j] == ws[j] {
			j++
		}
		common = common[:j]
	}
	return common
}

func dedentLines(lines []string, base string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			out[i] = ""
			continue
		}
		trimmed := strings.TrimRight(l, " \t")
		out[i] = strings.TrimPrefix(trimmed, base)
	}
	return out
}

func findRelativeIndentMatches(doc, needle []string) (firstIdx, count int) {
	oldBase := commonLeadingWS(needle)
	normNeedle := dedentLines(needle, oldBase)
	limit := len(doc) - len(needle)
	for i := 0; i <= limit; i++ {
		cand := doc[i : i+len(needle)]
		candBase := commonLeadingWS(cand)
		normCand := dedentLines(cand, candBase)
		ok := true
		for k := range normNeedle {
			if normCand[k] != normNeedle[k] {
				ok = false
				break
			}
		}
		if ok {
			if count == 0 {
				firstIdx = i
			}
			count++
		}
	}
	return firstIdx, count
}

func reindentByFirstNonEmpty(cand, oldLines, newLines []string) []string {
	if len(newLines) == 0 {
		return nil
	}
	oldBase := ""
	candBase := ""
	for k := range oldLines {
		if strings.TrimSpace(oldLines[k]) != "" {
			oldBase = leadingWS(oldLines[k])
			candBase = leadingWS(cand[k])
			break
		}
	}
	if oldBase == candBase {
		return append([]string(nil), newLines...)
	}
	return applyBaseIndentShift(oldBase, candBase, newLines)
}

func reindentRelative(cand, oldLines, newLines []string) []string {
	if len(newLines) == 0 {
		return nil
	}
	oldBase := commonLeadingWS(oldLines)
	candBase := commonLeadingWS(cand)
	if oldBase == candBase {
		return append([]string(nil), newLines...)
	}
	return applyBaseIndentShift(oldBase, candBase, newLines)
}

func applyBaseIndentShift(oldBase, candBase string, newLines []string) []string {
	out := make([]string, len(newLines))
	for i, l := range newLines {
		if strings.TrimSpace(l) == "" {
			out[i] = ""
			continue
		}
		if oldBase != "" && strings.HasPrefix(l, oldBase) {
			out[i] = candBase + l[len(oldBase):]
			continue
		}
		if oldBase == "" {
			out[i] = candBase + l
			continue
		}
		// Fallback when a replacement line has a shallower indent than oldBase.
		ws := leadingWS(l)
		rest := l[len(ws):]
		if len(ws) >= len(oldBase) {
			out[i] = candBase + ws[len(oldBase):] + rest
		} else {
			out[i] = candBase + rest
		}
	}
	return out
}

func findBlockAnchorMatches(doc, needle []string, threshold float64) (firstIdx, count int) {
	m := len(needle)
	head := strings.TrimSpace(needle[0])
	tail := strings.TrimSpace(needle[m-1])
	interiorRunes := make([][]rune, m-2)
	for k := 1; k < m-1; k++ {
		interiorRunes[k-1] = []rune(strings.TrimSpace(needle[k]))
	}
	limit := len(doc) - m
	for i := 0; i <= limit; i++ {
		if strings.TrimSpace(doc[i]) != head || strings.TrimSpace(doc[i+m-1]) != tail {
			continue
		}
		if m == 2 {
			if count == 0 {
				firstIdx = i
			}
			count++
			continue
		}
		sum := 0.0
		for k := 1; k < m-1; k++ {
			candRunes := []rune(strings.TrimSpace(doc[i+k]))
			targetRunes := interiorRunes[k-1]
			maxLen := max(len(candRunes), len(targetRunes))
			if maxLen == 0 {
				sum += 1.0
				continue
			}
			dist := runeLevenshtein(candRunes, targetRunes)
			sum += 1.0 - float64(dist)/float64(maxLen)
		}
		if sum/float64(m-2) >= threshold {
			if count == 0 {
				firstIdx = i
			}
			count++
		}
	}
	return firstIdx, count
}

func runeLevenshtein(a, b []rune) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	if len(a) < len(b) {
		a, b = b, a
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 0
			if a[i-1] != b[j-1] {
				cost = 1
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			curr[j] = min(del, min(ins, sub))
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}
