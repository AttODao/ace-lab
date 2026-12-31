// Package edit implements pure-Go, atomic file editing strategies (hashline, fuzzy_4stage,
// v4a_apply_patch, and read_only) with zero internal package dependencies.
package edit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// EditRequest carries normalized parameters for EditStrategy dispatch.
type EditRequest struct {
	WorktreeDir           string
	ResolvedPath          string // canonical path for single-file strategies
	DisplayPath           string // user-facing relative/raw path
	StartRef, EndRef      string
	AnchorRef             string // optional interior "<line>:<hash4>" guard for the single-hunk hashline path
	Replacement           string
	OldText, NewText      string
	Patch                 string
	Edits                 []HashlineHunk // optional atomic multi-hunk hashline edit list
	MaxSingleEditLines    int
	MaxAggregateEditLines int // optional cap on the summed per-hunk changed lines of a multi-hunk edit
	Authorize             PathAuthorizer
}

// EditResult summarizes the outcome of an EditStrategy.Apply call.
type EditResult struct {
	TouchedPaths []string
	Summary      string
	MatchStage   int
}

// EditStrategy encapsulates schema declaration, target path discovery, and atomic
// execution for a single edit strategy mode.
type EditStrategy interface {
	Mode() string
	InputSchema() map[string]any
	TargetPaths(req EditRequest) ([]string, error)
	Apply(req EditRequest) (EditResult, error)
}

// Registry maps edit strategy mode names to EditStrategy implementations.
type Registry struct {
	strategies map[string]EditStrategy
}

// NewRegistry returns a Registry seeded with the built-in strategies plus any extra overrides.
func NewRegistry(extra ...EditStrategy) *Registry {
	m := make(map[string]EditStrategy, len(defaultStrategies)+len(extra))
	for k, v := range defaultStrategies {
		m[k] = v
	}
	for _, s := range extra {
		if s != nil && s.Mode() != "" {
			m[s.Mode()] = s
		}
	}
	return &Registry{strategies: m}
}

// Lookup returns the EditStrategy registered for mode, if any.
func (r *Registry) Lookup(mode string) (EditStrategy, bool) {
	if r == nil {
		return nil, false
	}
	s, ok := r.strategies[mode]
	return s, ok
}

// LookupStrategy looks up a built-in EditStrategy by mode name.
func LookupStrategy(mode string) (EditStrategy, bool) {
	s, ok := defaultStrategies[mode]
	return s, ok
}

var defaultStrategies = map[string]EditStrategy{
	ModeHashline:      hashlineStrategy{},
	ModeFuzzy4Stage:   fuzzyStrategy{mode: ModeFuzzy4Stage},
	ModeACPNative:     fuzzyStrategy{mode: ModeACPNative},
	ModeV4AApplyPatch: v4aPatchStrategy{},
	"v4a_patch":       v4aPatchStrategy{},
	ModeReadOnly:      readOnlyStrategy{},
}

type readOnlyStrategy struct{}

func (readOnlyStrategy) Mode() string { return ModeReadOnly }

func (readOnlyStrategy) InputSchema() map[string]any { return nil }

func (readOnlyStrategy) TargetPaths(EditRequest) ([]string, error) {
	return nil, ErrReadOnlyEditRejected
}

func (readOnlyStrategy) Apply(EditRequest) (EditResult, error) {
	return EditResult{}, ApplyReadOnly()
}

// ApplyReadOnly unconditionally rejects edit attempts in read_only mode.
func ApplyReadOnly() error {
	return ErrReadOnlyEditRejected
}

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

func spliceLines(lines []string, start, count int, repl []string) []string {
	out := make([]string, 0, len(lines)-count+len(repl))
	out = append(out, lines[:start]...)
	out = append(out, repl...)
	out = append(out, lines[start+count:]...)
	return out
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

// CreateFile atomically creates a new regular file with the given UTF-8 content.
// Missing parent directories are created and rolled back if the write fails.
// Unlike in-place edits, create is not subject to max_single_edit_lines.
func CreateFile(path, content string, auth PathAuthorizer) error {
	if !utf8.ValidString(content) {
		return fmt.Errorf("%w: content is not valid UTF-8", ErrInvalidEdit)
	}
	if auth != nil {
		if err := auth(path); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%w: %q already exists", ErrInvalidEdit, path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("edit: lstat %s: %w", path, err)
	}
	created, err := mkdirAllTrack(filepath.Dir(path))
	if err != nil {
		return err
	}
	if err := atomicWriteFile(path, []byte(content), 0o644); err != nil {
		for i := len(created) - 1; i >= 0; i-- {
			if rerr := os.Remove(created[i]); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("edit: rollback dir %s: %w", created[i], rerr))
			}
		}
		return err
	}
	return nil
}

// DeleteFile removes an existing regular file. Non-regular targets (directories,
// symlinks) are rejected so a delete can never traverse outside the authorized path.
func DeleteFile(path string, auth PathAuthorizer) error {
	if auth != nil {
		if err := auth(path); err != nil {
			return err
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %q is not a regular file", ErrInvalidEdit, path)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("edit: remove %s: %w", path, err)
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
