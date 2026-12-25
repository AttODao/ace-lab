// Package edit implements pure-Go, atomic file editing strategies (hashline, fuzzy_4stage,
// v4a_apply_patch, and read_only) with zero internal package dependencies.
package edit

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Strategy mode constants matching ModelBehaviorProfile.EditStrategy.Mode.
const (
	ModeACPNative     = "acp_native"
	ModeFuzzy4Stage   = "fuzzy_4stage"
	ModeHashline      = "hashline"
	ModeV4AApplyPatch = "v4a_apply_patch"
	ModeReadOnly      = "read_only"
)

// Sentinel errors returned by editing operations.
var (
	ErrEditExceedsLineLimit = errors.New("edit: exceeds max_single_edit_lines")
	ErrInvalidEdit          = errors.New("edit: invalid edit")
	ErrStaleHashline        = errors.New("edit: stale hashline reference")
	ErrAmbiguousMatch       = errors.New("edit: ambiguous match")
	ErrNoFuzzyMatch         = errors.New("edit: no matching block found")
	ErrReadOnlyEditRejected = errors.New("edit: rejected in read_only mode")
)

// PathAuthorizer authorizes a file path before any read or write mutation.
// PolicyBroker.CheckPathAccess satisfies this callback without creating an import edge.
type PathAuthorizer func(relOrAbsPath string) error

// StaleHashlineError wraps ErrStaleHashline and exposes refreshed +/-3 line context.
type StaleHashlineError struct {
	Message string
	Context string
}

func (e *StaleHashlineError) Error() string {
	if e.Context == "" {
		return fmt.Sprintf("%s: %s", ErrStaleHashline, e.Message)
	}
	return fmt.Sprintf("%s: %s\n%s", ErrStaleHashline, e.Message, e.Context)
}

func (e *StaleHashlineError) Unwrap() error { return ErrStaleHashline }

var hashRefRE = regexp.MustCompile(`^([1-9][0-9]*):([0-9a-f]{4})$`)

type docLines struct {
	lines           []string
	eol             string
	trailingNewline bool
	empty           bool
}

func parseDocLines(content string) docLines {
	if content == "" {
		return docLines{
			lines:           nil,
			eol:             "\n",
			trailingNewline: false,
			empty:           true,
		}
	}
	eol := detectEOL(content)
	trailing := strings.HasSuffix(content, "\n")
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	if trailing {
		norm = strings.TrimSuffix(norm, "\n")
	}
	return docLines{
		lines:           strings.Split(norm, "\n"),
		eol:             eol,
		trailingNewline: trailing,
		empty:           false,
	}
}

func detectEOL(content string) string {
	idx := strings.IndexByte(content, '\n')
	if idx > 0 && content[idx-1] == '\r' {
		return "\r\n"
	}
	return "\n"
}

func (d docLines) format(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	out := strings.Join(lines, d.eol)
	if d.trailingNewline {
		out += d.eol
	}
	return out
}

// formatChecked rejects outputs that cannot preserve trailingNewline and line count on re-read
// (specifically, a trailing empty line in a file without a trailing newline).
func (d docLines) formatChecked(lines []string) (string, error) {
	if len(lines) == 0 {
		return "", nil
	}
	if !d.trailingNewline && lines[len(lines)-1] == "" {
		return "", fmt.Errorf("%w: cannot represent trailing blank line without trailing newline", ErrInvalidEdit)
	}
	return d.format(lines), nil
}

func splitReplacementLines(repl string) []string {
	if repl == "" {
		return nil
	}
	norm := strings.ReplaceAll(repl, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	return strings.Split(norm, "\n")
}

func checkLineLimit(deletedLines, insertedLines, maxSingleEditLines int) error {
	if maxSingleEditLines <= 0 {
		return nil
	}
	changed := max(deletedLines, insertedLines)
	if changed > maxSingleEditLines {
		return fmt.Errorf("%w: deleted=%d inserted=%d limit=%d", ErrEditExceedsLineLimit, deletedLines, insertedLines, maxSingleEditLines)
	}
	return nil
}

// Hash4 computes the authoritative 16-bit 4-lowercase-hex hash of a trimmed line.
func Hash4(line string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(line)))
	return fmt.Sprintf("%04x", binary.BigEndian.Uint16(sum[:2]))
}

// FormatHashlines prefixes each line with "<1-based line>:<hash4>| ".
func FormatHashlines(content string) string {
	if content == "" {
		return ""
	}
	doc := parseDocLines(content)
	out := make([]string, len(doc.lines))
	for i, line := range doc.lines {
		out[i] = fmt.Sprintf("%d:%s| %s", i+1, Hash4(line), line)
	}
	return doc.format(out)
}

// ParseHashRef parses a strict "<line>:<hash4>" reference (1-based line, 4 lowercase hex digits).
func ParseHashRef(ref string) (line int, hash4 string, err error) {
	m := hashRefRE.FindStringSubmatch(ref)
	if m == nil {
		return 0, "", fmt.Errorf("%w: malformed hashline ref %q (want <1-based line>:<4 lowercase hex>)", ErrInvalidEdit, ref)
	}
	n, convErr := strconv.Atoi(m[1])
	if convErr != nil || n < 1 {
		return 0, "", fmt.Errorf("%w: invalid hashline line number in %q", ErrInvalidEdit, ref)
	}
	return n, m[2], nil
}

func formatHashlineContext(lines []string, startLine, endLine int) string {
	if len(lines) == 0 {
		return ""
	}
	lo := max(1, startLine-3)
	hi := min(len(lines), endLine+3)
	var b strings.Builder
	for ln := lo; ln <= hi; ln++ {
		if ln > lo {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%d:%s| %s", ln, Hash4(lines[ln-1]), lines[ln-1])
	}
	return b.String()
}

// ApplyHashline verifies startRef and endRef against content and replaces that inclusive range.
// On hash mismatch it returns *StaleHashlineError wrapping ErrStaleHashline with +/-3 refreshed context lines.
func ApplyHashline(content, startRef, endRef, replacement string, maxSingleEditLines int) (string, error) {
	startLine, startHash, err := ParseHashRef(startRef)
	if err != nil {
		return "", err
	}
	endLine, endHash, err := ParseHashRef(endRef)
	if err != nil {
		return "", err
	}
	if endLine < startLine {
		return "", fmt.Errorf("%w: end line %d < start line %d", ErrInvalidEdit, endLine, startLine)
	}
	if !utf8.ValidString(content) || !utf8.ValidString(replacement) {
		return "", fmt.Errorf("%w: invalid UTF-8 input", ErrInvalidEdit)
	}

	doc := parseDocLines(content)
	if startLine > len(doc.lines) || endLine > len(doc.lines) {
		return "", fmt.Errorf("%w: range %d..%d out of bounds (total %d lines)", ErrInvalidEdit, startLine, endLine, len(doc.lines))
	}

	actualStart := Hash4(doc.lines[startLine-1])
	actualEnd := Hash4(doc.lines[endLine-1])
	if actualStart != startHash || actualEnd != endHash {
		return "", &StaleHashlineError{
			Message: fmt.Sprintf("expected %s..%s, got %d:%s..%d:%s", startRef, endRef, startLine, actualStart, endLine, actualEnd),
			Context: formatHashlineContext(doc.lines, startLine, endLine),
		}
	}

	replLines := splitReplacementLines(replacement)
	deletedLines := endLine - startLine + 1
	insertedLines := len(replLines)
	if err := checkLineLimit(deletedLines, insertedLines, maxSingleEditLines); err != nil {
		return "", err
	}

	out := make([]string, 0, len(doc.lines)-deletedLines+insertedLines)
	out = append(out, doc.lines[:startLine-1]...)
	out = append(out, replLines...)
	out = append(out, doc.lines[endLine:]...)
	return doc.formatChecked(out)
}

// ApplyHashlineFile reads path, applies ApplyHashline, and writes atomically preserving permissions.
func ApplyHashlineFile(path, startRef, endRef, replacement string, maxSingleEditLines int, auth PathAuthorizer) (string, error) {
	if auth != nil {
		if err := auth(path); err != nil {
			return "", err
		}
	}
	data, perm, err := readRegularFile(path)
	if err != nil {
		return "", err
	}
	updated, err := ApplyHashline(string(data), startRef, endRef, replacement, maxSingleEditLines)
	if err != nil {
		return "", err
	}
	if err := atomicWriteFile(path, []byte(updated), perm); err != nil {
		return "", err
	}
	return updated, nil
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

// ApplyReadOnly unconditionally rejects edit attempts in read_only mode.
func ApplyReadOnly() error {
	return ErrReadOnlyEditRejected
}

func spliceLines(lines []string, start, count int, repl []string) []string {
	out := make([]string, 0, len(lines)-count+len(repl))
	out = append(out, lines[:start]...)
	out = append(out, repl...)
	out = append(out, lines[start+count:]...)
	return out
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

// V4APatchOpKind enumerates supported V4A patch file operations.
type V4APatchOpKind uint8

const (
	V4AAddFile V4APatchOpKind = iota
	V4AUpdateFile
	V4ADeleteFile
)

// V4AHunk represents a single @@ hunk inside an Update File patch operation.
type V4AHunk struct {
	OldLines []string
	NewLines []string
	Deleted  int
	Inserted int
}

// V4APatchOp represents one file operation in a parsed V4A patch.
type V4APatchOp struct {
	Kind       V4APatchOpKind
	Path       string
	AddedLines []string
	Hunks      []V4AHunk
}

// ExtractV4APatchPaths parses patch and returns the ordered list of target file paths.
func ExtractV4APatchPaths(patch string) ([]string, error) {
	ops, err := ParseV4APatch(patch)
	if err != nil {
		return nil, err
	}
	paths := make([]string, len(ops))
	for i, op := range ops {
		paths[i] = op.Path
	}
	return paths, nil
}

// ParseV4APatch parses a strict "*** Begin Patch" ... "*** End Patch" payload.
func ParseV4APatch(patch string) ([]V4APatchOp, error) {
	norm := strings.ReplaceAll(patch, "\r\n", "\n")
	lines := strings.Split(strings.TrimSuffix(norm, "\n"), "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) < 2 || lines[0] != "*** Begin Patch" {
		return nil, fmt.Errorf("%w: patch must start with '*** Begin Patch'", ErrInvalidEdit)
	}
	if lines[len(lines)-1] != "*** End Patch" {
		return nil, fmt.Errorf("%w: patch must end with '*** End Patch'", ErrInvalidEdit)
	}

	body := lines[1 : len(lines)-1]
	var ops []V4APatchOp
	seenPaths := make(map[string]bool)
	i := 0
	for i < len(body) {
		hdr := body[i]
		i++
		var kind V4APatchOpKind
		var rawPath string
		switch {
		case strings.HasPrefix(hdr, "*** Add File: "):
			kind = V4AAddFile
			rawPath = strings.TrimPrefix(hdr, "*** Add File: ")
		case strings.HasPrefix(hdr, "*** Update File: "):
			kind = V4AUpdateFile
			rawPath = strings.TrimPrefix(hdr, "*** Update File: ")
		case strings.HasPrefix(hdr, "*** Delete File: "):
			kind = V4ADeleteFile
			rawPath = strings.TrimPrefix(hdr, "*** Delete File: ")
		default:
			return nil, fmt.Errorf("%w: unexpected patch directive %q", ErrInvalidEdit, hdr)
		}

		if rawPath == "" || strings.ContainsRune(rawPath, 0) {
			return nil, fmt.Errorf("%w: invalid file path %q in patch", ErrInvalidEdit, rawPath)
		}
		normKey := filepath.ToSlash(filepath.Clean(rawPath))
		if seenPaths[normKey] {
			return nil, fmt.Errorf("%w: duplicate target path %q in patch", ErrInvalidEdit, rawPath)
		}
		seenPaths[normKey] = true

		op := V4APatchOp{Kind: kind, Path: rawPath}
		switch kind {
		case V4AAddFile:
			for i < len(body) && !strings.HasPrefix(body[i], "*** ") {
				line := body[i]
				if !strings.HasPrefix(line, "+") {
					return nil, fmt.Errorf("%w: Add File %q line must start with '+': %q", ErrInvalidEdit, rawPath, line)
				}
				op.AddedLines = append(op.AddedLines, line[1:])
				i++
			}
		case V4ADeleteFile:
			if i < len(body) && !strings.HasPrefix(body[i], "*** ") {
				return nil, fmt.Errorf("%w: Delete File %q must not have body lines", ErrInvalidEdit, rawPath)
			}
		case V4AUpdateFile:
			for i < len(body) && !strings.HasPrefix(body[i], "*** ") {
				line := body[i]
				if line != "@@" && !strings.HasPrefix(line, "@@ ") {
					return nil, fmt.Errorf("%w: Update File %q expected '@@' hunk header, got %q", ErrInvalidEdit, rawPath, line)
				}
				i++
				var hunk V4AHunk
				for i < len(body) {
					hline := body[i]
					if hline == "*** End of File" {
						i++
						break
					}
					if hline == "@@" || strings.HasPrefix(hline, "@@ ") || strings.HasPrefix(hline, "*** ") {
						break
					}
					if hline == "" {
						hunk.OldLines = append(hunk.OldLines, "")
						hunk.NewLines = append(hunk.NewLines, "")
						i++
						continue
					}
					switch hline[0] {
					case ' ':
						text := hline[1:]
						hunk.OldLines = append(hunk.OldLines, text)
						hunk.NewLines = append(hunk.NewLines, text)
					case '-':
						hunk.OldLines = append(hunk.OldLines, hline[1:])
						hunk.Deleted++
					case '+':
						hunk.NewLines = append(hunk.NewLines, hline[1:])
						hunk.Inserted++
					default:
						return nil, fmt.Errorf("%w: Update File %q invalid hunk line prefix in %q", ErrInvalidEdit, rawPath, hline)
					}
					i++
				}
				if len(hunk.OldLines) == 0 && len(hunk.NewLines) == 0 {
					return nil, fmt.Errorf("%w: Update File %q has empty hunk", ErrInvalidEdit, rawPath)
				}
				if len(hunk.OldLines) == 0 {
					return nil, fmt.Errorf("%w: Update File %q hunk requires context or removed lines", ErrInvalidEdit, rawPath)
				}
				op.Hunks = append(op.Hunks, hunk)
			}
			if len(op.Hunks) == 0 {
				return nil, fmt.Errorf("%w: Update File %q has zero hunks", ErrInvalidEdit, rawPath)
			}
		}
		ops = append(ops, op)
	}
	if len(ops) == 0 {
		return nil, fmt.Errorf("%w: patch contains zero file operations", ErrInvalidEdit)
	}
	return ops, nil
}

type plannedFileChange struct {
	kind       V4APatchOpKind
	absPath    string
	origExists bool
	origData   []byte
	origPerm   os.FileMode
	newData    []byte
	newPerm    os.FileMode
	tmpPath    string
}

// ApplyV4APatch validates, authorizes, stages, and transactionally commits a multi-file V4A patch.
// On any failure, all files are left byte-for-byte unchanged with zero leftover temporary files.
func ApplyV4APatch(worktreeDir, patch string, maxSingleEditLines int, auth PathAuthorizer) (touched []string, retErr error) {
	if strings.TrimSpace(worktreeDir) == "" {
		return nil, fmt.Errorf("%w: empty worktree directory", ErrInvalidEdit)
	}
	absWT, err := filepath.Abs(worktreeDir)
	if err != nil {
		return nil, fmt.Errorf("%w: abs worktree: %v", ErrInvalidEdit, err)
	}
	if resolvedWT, rerr := filepath.EvalSymlinks(absWT); rerr == nil {
		absWT = resolvedWT
	}

	ops, err := ParseV4APatch(patch)
	if err != nil {
		return nil, err
	}

	// Phase 1: authorize every file and compute every transformed file in memory.
	plans := make([]plannedFileChange, 0, len(ops))
	touched = make([]string, 0, len(ops))
	seenAbs := make(map[string]bool, len(ops))

	for _, op := range ops {
		if auth != nil {
			if err := auth(op.Path); err != nil {
				return nil, err
			}
		}
		absTarget, err := resolveWorktreeTarget(absWT, op.Path)
		if err != nil {
			return nil, err
		}
		if seenAbs[absTarget] {
			return nil, fmt.Errorf("%w: duplicate resolved target %q", ErrInvalidEdit, op.Path)
		}
		sep := string(filepath.Separator)
		for prev := range seenAbs {
			if strings.HasPrefix(absTarget, prev+sep) || strings.HasPrefix(prev, absTarget+sep) {
				return nil, fmt.Errorf("%w: conflicting file/directory paths %q and %q", ErrInvalidEdit, prev, absTarget)
			}
		}
		seenAbs[absTarget] = true

		switch op.Kind {
		case V4AAddFile:
			if err := checkLineLimit(0, len(op.AddedLines), maxSingleEditLines); err != nil {
				return nil, fmt.Errorf("%s: %w", op.Path, err)
			}
			if _, serr := os.Lstat(absTarget); serr == nil {
				return nil, fmt.Errorf("%w: Add File %q already exists", ErrInvalidEdit, op.Path)
			} else if !errors.Is(serr, os.ErrNotExist) {
				return nil, fmt.Errorf("%w: stat %q: %v", ErrInvalidEdit, op.Path, serr)
			}
			content := ""
			if len(op.AddedLines) > 0 {
				content = strings.Join(op.AddedLines, "\n") + "\n"
			}
			plans = append(plans, plannedFileChange{
				kind:       V4AAddFile,
				absPath:    absTarget,
				origExists: false,
				newData:    []byte(content),
				newPerm:    0o644,
			})
		case V4ADeleteFile:
			data, perm, rerr := readRegularFile(absTarget)
			if rerr != nil {
				return nil, rerr
			}
			doc := parseDocLines(string(data))
			if err := checkLineLimit(len(doc.lines), 0, maxSingleEditLines); err != nil {
				return nil, fmt.Errorf("%s: %w", op.Path, err)
			}
			plans = append(plans, plannedFileChange{
				kind:       V4ADeleteFile,
				absPath:    absTarget,
				origExists: true,
				origData:   data,
				origPerm:   perm,
			})
		case V4AUpdateFile:
			data, perm, rerr := readRegularFile(absTarget)
			if rerr != nil {
				return nil, rerr
			}
			updated, uerr := applyV4AHunks(string(data), op.Hunks, maxSingleEditLines)
			if uerr != nil {
				return nil, fmt.Errorf("%s: %w", op.Path, uerr)
			}
			plans = append(plans, plannedFileChange{
				kind:       V4AUpdateFile,
				absPath:    absTarget,
				origExists: true,
				origData:   data,
				origPerm:   perm,
				newData:    []byte(updated),
				newPerm:    perm,
			})
		}
		touched = append(touched, op.Path)
	}

	// Phase 2: create needed parent dirs, stage temp files, commit, and roll back on any failure.
	var createdDirs []string
	cleanupTmp := func() error {
		var errs []error
		for i := range plans {
			if plans[i].tmpPath == "" {
				continue
			}
			if rerr := os.Remove(plans[i].tmpPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				errs = append(errs, rerr)
			}
			plans[i].tmpPath = ""
		}
		return errors.Join(errs...)
	}
	removeCreatedDirs := func() error {
		var errs []error
		for i := len(createdDirs) - 1; i >= 0; i-- {
			if rerr := os.Remove(createdDirs[i]); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				errs = append(errs, rerr)
			}
		}
		return errors.Join(errs...)
	}

	for i := range plans {
		if plans[i].kind == V4ADeleteFile {
			continue
		}
		dir := filepath.Dir(plans[i].absPath)
		newDirs, derr := mkdirAllTrack(dir)
		createdDirs = append(createdDirs, newDirs...)
		if derr != nil {
			return nil, errors.Join(derr, cleanupTmp(), removeCreatedDirs())
		}
		tmpPath, terr := stageTempFile(dir, plans[i].newData, plans[i].newPerm)
		if terr != nil {
			return nil, errors.Join(terr, cleanupTmp(), removeCreatedDirs())
		}
		plans[i].tmpPath = tmpPath
	}

	var applied []plannedFileChange
	for i := range plans {
		p := plans[i]
		var opErr error
		switch p.kind {
		case V4AAddFile, V4AUpdateFile:
			opErr = os.Rename(p.tmpPath, p.absPath)
			if opErr == nil {
				plans[i].tmpPath = ""
			}
		case V4ADeleteFile:
			opErr = os.Remove(p.absPath)
		}
		if opErr != nil {
			rollbackErr := rollbackApplied(applied)
			return nil, errors.Join(
				fmt.Errorf("edit: commit %s: %w", p.absPath, opErr),
				rollbackErr,
				cleanupTmp(),
				removeCreatedDirs(),
			)
		}
		applied = append(applied, p)
	}
	return touched, nil
}

func resolveWorktreeTarget(absWT, rawPath string) (string, error) {
	if rawPath == "" || strings.ContainsRune(rawPath, 0) {
		return "", fmt.Errorf("%w: invalid path %q", ErrInvalidEdit, rawPath)
	}
	if filepath.IsAbs(rawPath) {
		return "", fmt.Errorf("%w: absolute path %q forbidden in V4A patch", ErrInvalidEdit, rawPath)
	}
	joined := filepath.Clean(filepath.Join(absWT, rawPath))
	rel, err := filepath.Rel(absWT, joined)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: path %q escapes worktree", ErrInvalidEdit, rawPath)
	}
	// Reject any symlink component inside the worktree target path even if auth is nil.
	parts := strings.Split(rel, string(filepath.Separator))
	cur := absWT
	for _, part := range parts {
		cur = filepath.Join(cur, part)
		info, lerr := os.Lstat(cur)
		if errors.Is(lerr, os.ErrNotExist) {
			break
		}
		if lerr != nil {
			return "", fmt.Errorf("%w: lstat %q: %v", ErrInvalidEdit, rawPath, lerr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: symlink path %q forbidden in V4A patch", ErrInvalidEdit, rawPath)
		}
	}
	return joined, nil
}

func applyV4AHunks(content string, hunks []V4AHunk, maxSingleEditLines int) (string, error) {
	doc := parseDocLines(content)
	totalDel := 0
	totalIns := 0
	for _, h := range hunks {
		totalDel += h.Deleted
		totalIns += h.Inserted
		if err := checkLineLimit(h.Deleted, h.Inserted, maxSingleEditLines); err != nil {
			return "", err
		}
	}
	if err := checkLineLimit(totalDel, totalIns, maxSingleEditLines); err != nil {
		return "", err
	}

	type matchedHunk struct {
		start int
		end   int
		repl  []string
	}
	matched := make([]matchedHunk, 0, len(hunks))
	for hi, h := range hunks {
		idx, count := findExactMatches(doc.lines, h.OldLines)
		if count == 0 {
			return "", fmt.Errorf("%w: hunk %d context not found", ErrNoFuzzyMatch, hi)
		}
		if count > 1 {
			return "", fmt.Errorf("%w: hunk %d matched %d locations", ErrAmbiguousMatch, hi, count)
		}
		matched = append(matched, matchedHunk{
			start: idx,
			end:   idx + len(h.OldLines),
			repl:  h.NewLines,
		})
	}

	sort.Slice(matched, func(i, j int) bool {
		if matched[i].start != matched[j].start {
			return matched[i].start < matched[j].start
		}
		return matched[i].end < matched[j].end
	})
	for i := 1; i < len(matched); i++ {
		if matched[i].start < matched[i-1].end {
			return "", fmt.Errorf("%w: overlapping or duplicate hunks at lines %d..%d and %d..%d",
				ErrInvalidEdit, matched[i-1].start+1, matched[i-1].end, matched[i].start+1, matched[i].end)
		}
	}

	lines := append([]string(nil), doc.lines...)
	for i := len(matched) - 1; i >= 0; i-- {
		m := matched[i]
		lines = spliceLines(lines, m.start, m.end-m.start, m.repl)
	}
	return doc.formatChecked(lines)
}

func readRegularFile(path string) ([]byte, os.FileMode, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%w: %q is not a regular file", ErrInvalidEdit, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	return data, info.Mode().Perm(), nil
}

func stageTempFile(dir string, data []byte, perm os.FileMode) (tmpPath string, retErr error) {
	f, err := os.CreateTemp(dir, ".ace-edit-*.tmp")
	if err != nil {
		return "", fmt.Errorf("edit: create temp file: %w", err)
	}
	tmpPath = f.Name()
	closed := false
	committed := false
	defer func() {
		if !closed {
			if cerr := f.Close(); cerr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("edit: close temp file: %w", cerr))
			}
		}
		if !committed {
			if rerr := os.Remove(tmpPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				retErr = errors.Join(retErr, fmt.Errorf("edit: remove temp file: %w", rerr))
			}
		}
	}()

	if _, err := f.Write(data); err != nil {
		return "", fmt.Errorf("edit: write temp file: %w", err)
	}
	if err := f.Chmod(perm); err != nil {
		return "", fmt.Errorf("edit: chmod temp file: %w", err)
	}
	if err := f.Sync(); err != nil {
		return "", fmt.Errorf("edit: sync temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		closed = true
		return "", fmt.Errorf("edit: close temp file: %w", err)
	}
	closed = true
	committed = true
	return tmpPath, nil
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmpPath, err := stageTempFile(dir, data, perm)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		rerr := os.Remove(tmpPath)
		if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return errors.Join(fmt.Errorf("edit: rename %s: %w", path, err), rerr)
		}
		return fmt.Errorf("edit: rename %s: %w", path, err)
	}
	return nil
}

func mkdirAllTrack(dir string) ([]string, error) {
	var missing []string
	cur := filepath.Clean(dir)
	for {
		if _, err := os.Lstat(cur); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("edit: lstat dir %s: %w", cur, err)
		}
		missing = append(missing, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	var created []string
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], 0o755); err != nil {
			return created, fmt.Errorf("edit: mkdir %s: %w", missing[i], err)
		}
		created = append(created, missing[i])
	}
	return created, nil
}

func rollbackApplied(applied []plannedFileChange) error {
	var errs []error
	for i := len(applied) - 1; i >= 0; i-- {
		p := applied[i]
		switch p.kind {
		case V4AAddFile:
			if err := os.Remove(p.absPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("edit: rollback remove %s: %w", p.absPath, err))
			}
		case V4AUpdateFile, V4ADeleteFile:
			if err := atomicWriteFile(p.absPath, p.origData, p.origPerm); err != nil {
				errs = append(errs, fmt.Errorf("edit: rollback restore %s: %w", p.absPath, err))
			}
		}
	}
	return errors.Join(errs...)
}
