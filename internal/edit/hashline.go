package edit

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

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

type hashlineStrategy struct{}

func (hashlineStrategy) Mode() string { return ModeHashline }

func (hashlineStrategy) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":        map[string]any{"type": "string"},
			"action":      map[string]any{"type": "string", "enum": []string{"edit", "create", "delete"}, "description": "Optional file operation: 'edit' (default) applies start_ref/end_ref/replacement; 'create' writes a new file from content (or replacement); 'delete' removes the file."},
			"content":     map[string]any{"type": "string", "description": "Full file content for action='create'."},
			"start_ref":   map[string]any{"type": "string"},
			"end_ref":     map[string]any{"type": "string"},
			"replacement": map[string]any{"type": "string"},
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
	if _, err := ApplyHashlineFile(target, req.StartRef, req.EndRef, req.Replacement, req.MaxSingleEditLines, req.Authorize); err != nil {
		return EditResult{}, err
	}
	display := req.DisplayPath
	if display == "" {
		display = target
	}
	return EditResult{
		TouchedPaths: []string{display},
		Summary:      fmt.Sprintf("edited %s (hashline %s..%s)", display, req.StartRef, req.EndRef),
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
