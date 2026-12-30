package edit

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// StaleHashlineError wraps ErrStaleHashline and exposes refreshed +/-8 line context.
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

type hashlineStrategy struct{}

func (hashlineStrategy) Mode() string { return ModeHashline }

func (hashlineStrategy) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":        map[string]any{"type": "string"},
			"action":      map[string]any{"type": "string", "enum": []string{"edit", "create", "delete"}, "description": "Optional file operation: 'edit' (default) applies start_ref/end_ref/replacement or the edits array; 'create' writes a new file from content (or replacement); 'delete' removes the file."},
			"content":     map[string]any{"type": "string", "description": "Full file content for action='create'."},
			"start_ref":   map[string]any{"type": "string"},
			"end_ref":     map[string]any{"type": "string"},
			"replacement": map[string]any{"type": "string"},
			"anchor_ref":  map[string]any{"type": "string", "description": "Optional interior \"<line>:<hash4>\" guard within start_ref..end_ref, verified against the original document. Recommended for ranges of 3+ lines so boilerplate lines such as a lone '}' cannot satisfy a shifted range."},
			"edits": map[string]any{
				"type":        "array",
				"description": "Optional atomic multi-hunk edit list. Every hunk is validated against the original file before any write and applied bottom-up (descending start line) so earlier line numbers never shift mid-call. Overlapping hunks, any stale ref, or any line-limit violation reject the whole call with zero bytes written.",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"start_ref":   map[string]any{"type": "string"},
						"end_ref":     map[string]any{"type": "string"},
						"replacement": map[string]any{"type": "string"},
						"anchor_ref":  map[string]any{"type": "string", "description": "Optional interior \"<line>:<hash4>\" guard within start_ref..end_ref."},
					},
					"required": []string{"start_ref", "end_ref"},
				},
			},
		},
		"required": []string{"path"},
	}
}

func (hashlineStrategy) TargetPaths(req EditRequest) ([]string, error) {
	p := req.ResolvedPath
	if p == "" {
		p = req.DisplayPath
	}
	if p == "" {
		return nil, fmt.Errorf("%w: missing path", ErrInvalidEdit)
	}
	return []string{p}, nil
}

func (hashlineStrategy) Apply(req EditRequest) (EditResult, error) {
	target := req.ResolvedPath
	if target == "" {
		target = req.DisplayPath
	}
	multi := len(req.Edits) > 0
	hunks := req.Edits
	if !multi {
		hunks = []HashlineHunk{{
			StartRef:    req.StartRef,
			EndRef:      req.EndRef,
			Replacement: req.Replacement,
			AnchorRef:   req.AnchorRef,
		}}
	}
	if _, err := ApplyHashlineMultiHunkFile(target, hunks, req.MaxSingleEditLines, req.MaxAggregateEditLines, req.Authorize); err != nil {
		return EditResult{}, err
	}
	display := req.DisplayPath
	if display == "" {
		display = target
	}
	summary := fmt.Sprintf("edited %s (hashline %s..%s)", display, req.StartRef, req.EndRef)
	if multi {
		summary = fmt.Sprintf("edited %s (hashline %d hunks)", display, len(hunks))
	}
	return EditResult{
		TouchedPaths: []string{display},
		Summary:      summary,
	}, nil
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

// resolveLineRange clamps a 1-based inclusive line slice against a document of total lines.
// startLine must fall inside 1..total; endLine is clamped down to total.
func resolveLineRange(total, startLine, endLine int) (int, int, error) {
	if total == 0 {
		return 0, 0, fmt.Errorf("%w: empty document has no lines", ErrInvalidEdit)
	}
	if startLine < 1 || startLine > total {
		return 0, 0, fmt.Errorf("%w: start line %d out of range 1..%d", ErrInvalidEdit, startLine, total)
	}
	if endLine > total {
		endLine = total
	}
	if endLine < startLine {
		return 0, 0, fmt.Errorf("%w: end line %d < start line %d", ErrInvalidEdit, endLine, startLine)
	}
	return startLine, endLine, nil
}

// FormatHashlinesRange renders the 1-based inclusive slice startLine..endLine with
// authoritative global line numbers ("N:hash4| line") so a caller can build hashline refs for
// a window without reading the whole file. endLine is clamped to the document length; the
// document's trailing newline is preserved only when the slice reaches the final line.
func FormatHashlinesRange(content string, startLine, endLine int) (string, error) {
	if !utf8.ValidString(content) {
		return "", fmt.Errorf("%w: invalid UTF-8 input", ErrInvalidEdit)
	}
	doc := parseDocLines(content)
	lo, hi, err := resolveLineRange(len(doc.lines), startLine, endLine)
	if err != nil {
		return "", err
	}
	out := make([]string, 0, hi-lo+1)
	for ln := lo; ln <= hi; ln++ {
		out = append(out, fmt.Sprintf("%d:%s| %s", ln, Hash4(doc.lines[ln-1]), doc.lines[ln-1]))
	}
	rendered := strings.Join(out, doc.eol)
	if doc.trailingNewline && hi == len(doc.lines) {
		rendered += doc.eol
	}
	return rendered, nil
}

// FormatRawRange renders the 1-based inclusive slice startLine..endLine without hashline
// prefixes, using the document's own line ending. endLine is clamped to the document length
// and the trailing newline is preserved only when the slice reaches the final line.
func FormatRawRange(content string, startLine, endLine int) (string, error) {
	if !utf8.ValidString(content) {
		return "", fmt.Errorf("%w: invalid UTF-8 input", ErrInvalidEdit)
	}
	doc := parseDocLines(content)
	lo, hi, err := resolveLineRange(len(doc.lines), startLine, endLine)
	if err != nil {
		return "", err
	}
	rendered := strings.Join(doc.lines[lo-1:hi], doc.eol)
	if doc.trailingNewline && hi == len(doc.lines) {
		rendered += doc.eol
	}
	return rendered, nil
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

// formatHashlineContext renders the refreshed +/-8 line window around startLine..endLine so a
// caller can retry immediately without an extra read turn.
func formatHashlineContext(lines []string, startLine, endLine int) string {
	if len(lines) == 0 {
		return ""
	}
	lo := max(1, startLine-8)
	hi := min(len(lines), endLine+8)
	var b strings.Builder
	for ln := lo; ln <= hi; ln++ {
		if ln > lo {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%d:%s| %s", ln, Hash4(lines[ln-1]), lines[ln-1])
	}
	return b.String()
}

// HashlineHunk describes one inclusive line-range replacement inside an atomic hashline edit.
// AnchorRef is an optional "<line>:<hash4>" interior guard that must fall within
// StartRef..EndRef: verifying it catches boilerplate collisions (for example a lone "}" that
// satisfies a shifted range's start or end hash).
type HashlineHunk struct {
	StartRef    string
	EndRef      string
	Replacement string
	AnchorRef   string
}

// parsedHunk is a HashlineHunk with refs parsed and the replacement split into lines.
type parsedHunk struct {
	startLine  int
	endLine    int
	startHash  string
	endHash    string
	anchorLine int
	anchorHash string
	replLines  []string
	deleted    int
	inserted   int
}

func parseHashlineHunk(h HashlineHunk) (parsedHunk, error) {
	startLine, startHash, err := ParseHashRef(h.StartRef)
	if err != nil {
		return parsedHunk{}, err
	}
	endLine, endHash, err := ParseHashRef(h.EndRef)
	if err != nil {
		return parsedHunk{}, err
	}
	if endLine < startLine {
		return parsedHunk{}, fmt.Errorf("%w: end line %d < start line %d", ErrInvalidEdit, endLine, startLine)
	}
	if !utf8.ValidString(h.Replacement) {
		return parsedHunk{}, fmt.Errorf("%w: invalid UTF-8 replacement", ErrInvalidEdit)
	}
	replLines := splitReplacementLines(h.Replacement)
	p := parsedHunk{
		startLine: startLine,
		endLine:   endLine,
		startHash: startHash,
		endHash:   endHash,
		replLines: replLines,
		deleted:   endLine - startLine + 1,
		inserted:  len(replLines),
	}
	if h.AnchorRef != "" {
		anchorLine, anchorHash, aerr := ParseHashRef(h.AnchorRef)
		if aerr != nil {
			return parsedHunk{}, aerr
		}
		if anchorLine < startLine || anchorLine > endLine {
			return parsedHunk{}, fmt.Errorf("%w: anchor %q outside range %d..%d", ErrInvalidEdit, h.AnchorRef, startLine, endLine)
		}
		p.anchorLine = anchorLine
		p.anchorHash = anchorHash
	}
	return p, nil
}

// verifyHashes checks the start, end, and optional anchor hashes against the ORIGINAL lines.
// Any mismatch returns *StaleHashlineError wrapping ErrStaleHashline with +/-8 context lines.
func (p parsedHunk) verifyHashes(lines []string) error {
	actualStart := Hash4(lines[p.startLine-1])
	actualEnd := Hash4(lines[p.endLine-1])
	if actualStart != p.startHash || actualEnd != p.endHash {
		return &StaleHashlineError{
			Message: fmt.Sprintf("expected %d:%s..%d:%s, got %d:%s..%d:%s", p.startLine, p.startHash, p.endLine, p.endHash, p.startLine, actualStart, p.endLine, actualEnd),
			Context: formatHashlineContext(lines, p.startLine, p.endLine),
		}
	}
	if p.anchorLine > 0 {
		actualAnchor := Hash4(lines[p.anchorLine-1])
		if actualAnchor != p.anchorHash {
			return &StaleHashlineError{
				Message: fmt.Sprintf("anchor mismatch: expected %d:%s, got %d:%s", p.anchorLine, p.anchorHash, p.anchorLine, actualAnchor),
				Context: formatHashlineContext(lines, p.startLine, p.endLine),
			}
		}
	}
	return nil
}

// hunkError prefixes the hunk index only for multi-hunk calls so single-hunk messages stay unchanged.
func hunkError(index, total int, err error) error {
	if total <= 1 {
		return err
	}
	return fmt.Errorf("hunk %d: %w", index, err)
}

// ApplyHashlineMultiHunk validates every hunk against content and applies them atomically
// bottom-up (descending start line) so earlier line numbers never shift mid-call.
//
// The whole call is rejected with zero mutation when hunks are empty, any ref is malformed or
// out of bounds, any two hunks overlap or are duplicated, any start/end/anchor hash disagrees
// with the original document (*StaleHashlineError), or the per-hunk / aggregate line limits
// are exceeded.
func ApplyHashlineMultiHunk(content string, hunks []HashlineHunk, maxSingleEditLines, maxAggregateLines int) (string, error) {
	if len(hunks) == 0 {
		return "", fmt.Errorf("%w: no hashline hunks provided", ErrInvalidEdit)
	}
	if !utf8.ValidString(content) {
		return "", fmt.Errorf("%w: invalid UTF-8 input", ErrInvalidEdit)
	}
	doc := parseDocLines(content)

	parsed := make([]parsedHunk, 0, len(hunks))
	for i, h := range hunks {
		p, err := parseHashlineHunk(h)
		if err != nil {
			return "", hunkError(i, len(hunks), err)
		}
		if p.endLine > len(doc.lines) {
			return "", hunkError(i, len(hunks), fmt.Errorf("%w: range %d..%d out of bounds (total %d lines)", ErrInvalidEdit, p.startLine, p.endLine, len(doc.lines)))
		}
		parsed = append(parsed, p)
	}

	sort.SliceStable(parsed, func(i, j int) bool { return parsed[i].startLine < parsed[j].startLine })
	for i := 1; i < len(parsed); i++ {
		if parsed[i].startLine <= parsed[i-1].endLine {
			return "", fmt.Errorf("%w: overlapping hashline hunks %d..%d and %d..%d", ErrInvalidEdit,
				parsed[i-1].startLine, parsed[i-1].endLine, parsed[i].startLine, parsed[i].endLine)
		}
	}

	for _, p := range parsed {
		if err := p.verifyHashes(doc.lines); err != nil {
			return "", err
		}
	}

	aggregate := 0
	for _, p := range parsed {
		if err := checkLineLimit(p.deleted, p.inserted, maxSingleEditLines); err != nil {
			return "", err
		}
		aggregate += max(p.deleted, p.inserted)
	}
	if maxAggregateLines > 0 && aggregate > maxAggregateLines {
		return "", fmt.Errorf("%w: aggregate changed lines=%d limit=%d", ErrEditExceedsLineLimit, aggregate, maxAggregateLines)
	}

	out := append([]string(nil), doc.lines...)
	for i := len(parsed) - 1; i >= 0; i-- {
		p := parsed[i]
		out = spliceLines(out, p.startLine-1, p.endLine-p.startLine+1, p.replLines)
	}
	return doc.formatChecked(out)
}

// ApplyHashlineMultiHunkFile reads path, applies ApplyHashlineMultiHunk, and writes atomically
// preserving file permissions. Nothing is written unless every hunk validated and applied.
func ApplyHashlineMultiHunkFile(path string, hunks []HashlineHunk, maxSingleEditLines, maxAggregateLines int, auth PathAuthorizer) (string, error) {
	if auth != nil {
		if err := auth(path); err != nil {
			return "", err
		}
	}
	data, perm, err := readRegularFile(path)
	if err != nil {
		return "", err
	}
	updated, err := ApplyHashlineMultiHunk(string(data), hunks, maxSingleEditLines, maxAggregateLines)
	if err != nil {
		return "", err
	}
	if err := atomicWriteFile(path, []byte(updated), perm); err != nil {
		return "", err
	}
	return updated, nil
}

// ApplyHashline verifies startRef and endRef against content and replaces that inclusive range.
// On hash mismatch it returns *StaleHashlineError wrapping ErrStaleHashline with +/-8 refreshed context lines.
func ApplyHashline(content, startRef, endRef, replacement string, maxSingleEditLines int) (string, error) {
	return ApplyHashlineMultiHunk(content, []HashlineHunk{{
		StartRef:    startRef,
		EndRef:      endRef,
		Replacement: replacement,
	}}, maxSingleEditLines, 0)
}

// ApplyHashlineFile reads path, applies ApplyHashline, and writes atomically preserving permissions.
func ApplyHashlineFile(path, startRef, endRef, replacement string, maxSingleEditLines int, auth PathAuthorizer) (string, error) {
	return ApplyHashlineMultiHunkFile(path, []HashlineHunk{{
		StartRef:    startRef,
		EndRef:      endRef,
		Replacement: replacement,
	}}, maxSingleEditLines, 0, auth)
}
