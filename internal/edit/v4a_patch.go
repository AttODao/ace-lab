package edit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type v4aPatchStrategy struct{}

func (v4aPatchStrategy) Mode() string { return ModeV4AApplyPatch }

func (v4aPatchStrategy) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"patch": map[string]any{"type": "string"},
		},
		"required": []string{"patch"},
	}
}

func (v4aPatchStrategy) TargetPaths(req EditRequest) ([]string, error) {
	return ExtractV4APatchPaths(req.Patch)
}

func (v4aPatchStrategy) Apply(req EditRequest) (EditResult, error) {
	touched, err := ApplyV4APatch(req.WorktreeDir, req.Patch, req.MaxSingleEditLines, req.Authorize)
	if err != nil {
		return EditResult{}, err
	}
	return EditResult{
		TouchedPaths: touched,
		Summary:      fmt.Sprintf("applied v4a patch to %d file(s): %s", len(touched), strings.Join(touched, ", ")),
	}, nil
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

func trimPatchEnvelope(patch string) ([]string, error) {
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
	return lines[1 : len(lines)-1], nil
}

func parseV4AUpdateHunk(body []string, i int, rawPath string) (V4AHunk, int, error) {
	line := body[i]
	if line != "@@" && !strings.HasPrefix(line, "@@ ") {
		return V4AHunk{}, i, fmt.Errorf("%w: Update File %q expected '@@' hunk header, got %q", ErrInvalidEdit, rawPath, line)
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
			return V4AHunk{}, i, fmt.Errorf("%w: Update File %q invalid hunk line prefix in %q", ErrInvalidEdit, rawPath, hline)
		}
		i++
	}
	if len(hunk.OldLines) == 0 && len(hunk.NewLines) == 0 {
		return V4AHunk{}, i, fmt.Errorf("%w: Update File %q has empty hunk", ErrInvalidEdit, rawPath)
	}
	if len(hunk.OldLines) == 0 {
		return V4AHunk{}, i, fmt.Errorf("%w: Update File %q hunk requires context or removed lines", ErrInvalidEdit, rawPath)
	}
	return hunk, i, nil
}

func parseV4AFileOp(body []string, i int, seenPaths map[string]bool) (V4APatchOp, int, error) {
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
		return V4APatchOp{}, i, fmt.Errorf("%w: unexpected patch directive %q", ErrInvalidEdit, hdr)
	}

	if rawPath == "" || strings.ContainsRune(rawPath, 0) {
		return V4APatchOp{}, i, fmt.Errorf("%w: invalid file path %q in patch", ErrInvalidEdit, rawPath)
	}
	normKey := filepath.ToSlash(filepath.Clean(rawPath))
	if seenPaths[normKey] {
		return V4APatchOp{}, i, fmt.Errorf("%w: duplicate target path %q in patch", ErrInvalidEdit, rawPath)
	}
	seenPaths[normKey] = true

	op := V4APatchOp{Kind: kind, Path: rawPath}
	switch kind {
	case V4AAddFile:
		for i < len(body) && !strings.HasPrefix(body[i], "*** ") {
			line := body[i]
			if !strings.HasPrefix(line, "+") {
				return V4APatchOp{}, i, fmt.Errorf("%w: Add File %q line must start with '+': %q", ErrInvalidEdit, rawPath, line)
			}
			op.AddedLines = append(op.AddedLines, line[1:])
			i++
		}
	case V4ADeleteFile:
		if i < len(body) && !strings.HasPrefix(body[i], "*** ") {
			return V4APatchOp{}, i, fmt.Errorf("%w: Delete File %q must not have body lines", ErrInvalidEdit, rawPath)
		}
	case V4AUpdateFile:
		for i < len(body) && !strings.HasPrefix(body[i], "*** ") {
			hunk, nextIdx, err := parseV4AUpdateHunk(body, i, rawPath)
			if err != nil {
				return V4APatchOp{}, nextIdx, err
			}
			op.Hunks = append(op.Hunks, hunk)
			i = nextIdx
		}
		if len(op.Hunks) == 0 {
			return V4APatchOp{}, i, fmt.Errorf("%w: Update File %q has zero hunks", ErrInvalidEdit, rawPath)
		}
	}
	return op, i, nil
}

// ParseV4APatch parses a strict "*** Begin Patch" ... "*** End Patch" payload.
func ParseV4APatch(patch string) ([]V4APatchOp, error) {
	body, err := trimPatchEnvelope(patch)
	if err != nil {
		return nil, err
	}
	var ops []V4APatchOp
	seenPaths := make(map[string]bool)
	for i := 0; i < len(body); {
		op, nextIdx, oerr := parseV4AFileOp(body, i, seenPaths)
		if oerr != nil {
			return nil, oerr
		}
		ops = append(ops, op)
		i = nextIdx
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

func planV4APatchChanges(absWT string, ops []V4APatchOp, maxSingleEditLines int, auth PathAuthorizer) ([]plannedFileChange, []string, error) {
	plans := make([]plannedFileChange, 0, len(ops))
	touched := make([]string, 0, len(ops))
	seenAbs := make(map[string]bool, len(ops))

	for _, op := range ops {
		if auth != nil {
			if err := auth(op.Path); err != nil {
				return nil, nil, err
			}
		}
		absTarget, err := resolveWorktreeTarget(absWT, op.Path)
		if err != nil {
			return nil, nil, err
		}
		if seenAbs[absTarget] {
			return nil, nil, fmt.Errorf("%w: duplicate resolved target %q", ErrInvalidEdit, op.Path)
		}
		sep := string(filepath.Separator)
		for prev := range seenAbs {
			if strings.HasPrefix(absTarget, prev+sep) || strings.HasPrefix(prev, absTarget+sep) {
				return nil, nil, fmt.Errorf("%w: conflicting file/directory paths %q and %q", ErrInvalidEdit, prev, absTarget)
			}
		}
		seenAbs[absTarget] = true

		switch op.Kind {
		case V4AAddFile:
			if err := checkLineLimit(0, len(op.AddedLines), maxSingleEditLines); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", op.Path, err)
			}
			if _, serr := os.Lstat(absTarget); serr == nil {
				return nil, nil, fmt.Errorf("%w: Add File %q already exists", ErrInvalidEdit, op.Path)
			} else if !errors.Is(serr, os.ErrNotExist) {
				return nil, nil, fmt.Errorf("%w: stat %q: %v", ErrInvalidEdit, op.Path, serr)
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
				return nil, nil, rerr
			}
			doc := parseDocLines(string(data))
			if err := checkLineLimit(len(doc.lines), 0, maxSingleEditLines); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", op.Path, err)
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
				return nil, nil, rerr
			}
			updated, uerr := applyV4AHunks(string(data), op.Hunks, maxSingleEditLines)
			if uerr != nil {
				return nil, nil, fmt.Errorf("%s: %w", op.Path, uerr)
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
	return plans, touched, nil
}

func commitPlannedChangesAtomically(plans []plannedFileChange) error {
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
			return errors.Join(derr, cleanupTmp(), removeCreatedDirs())
		}
		tmpPath, terr := stageTempFile(dir, plans[i].newData, plans[i].newPerm)
		if terr != nil {
			return errors.Join(terr, cleanupTmp(), removeCreatedDirs())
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
			return errors.Join(
				fmt.Errorf("edit: commit %s: %w", p.absPath, opErr),
				rollbackErr,
				cleanupTmp(),
				removeCreatedDirs(),
			)
		}
		applied = append(applied, p)
	}
	return nil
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
	plans, touched, err := planV4APatchChanges(absWT, ops, maxSingleEditLines, auth)
	if err != nil {
		return nil, err
	}
	if err := commitPlannedChangesAtomically(plans); err != nil {
		return nil, err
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
