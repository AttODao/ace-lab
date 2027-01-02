package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
)

const maxToolCommandLogBytes = 2048

const (
	// maxReadBatchPaths is the maximum number of files ace_read accepts in one paths[] batch.
	maxReadBatchPaths = 20
	// maxReadBatchLines caps the aggregate rendered line count of a batch ace_read response.
	maxReadBatchLines = 1200
	// maxReadBatchBytes caps the aggregate rendered byte size of a batch ace_read response.
	maxReadBatchBytes = 65536
)

func (s *Server) toolRead(state *SessionState, rawArgs json.RawMessage) (string, bool) {
	return s.toolReadWithContext(context.Background(), state, rawArgs)
}

func (s *Server) toolReadWithContext(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Path      string   `json:"path"`
		Paths     []string `json:"paths"`
		Mode      string   `json:"mode"`
		StartLine int      `json:"start_line"`
		EndLine   int      `json:"end_line"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}
	singlePath := strings.TrimSpace(args.Path) != ""
	if singlePath && len(args.Paths) > 0 {
		return "ace_read: provide exactly one of path or paths", true
	}
	if !singlePath && len(args.Paths) == 0 {
		return "ace_read: exactly one of path or paths is required", true
	}
	if len(args.Paths) > maxReadBatchPaths {
		return fmt.Sprintf("ace_read: paths accepts at most %d files (got %d)", maxReadBatchPaths, len(args.Paths)), true
	}
	for i, p := range args.Paths {
		if strings.TrimSpace(p) == "" {
			return fmt.Sprintf("ace_read: paths[%d] must be non-empty", i), true
		}
	}
	switch args.Mode {
	case "", "raw", "hashline", "outline":
	default:
		return fmt.Sprintf("ace_read: invalid mode %q (want raw, hashline, or outline)", args.Mode), true
	}
	if args.StartLine < 0 || args.EndLine < 0 {
		return fmt.Sprintf("ace_read: start_line and end_line must be >= 1 (got start_line=%d end_line=%d)", args.StartLine, args.EndLine), true
	}
	if args.EndLine > 0 && args.StartLine > args.EndLine {
		return fmt.Sprintf("ace_read: inverted line range start_line=%d > end_line=%d", args.StartLine, args.EndLine), true
	}
	if args.StartLine == 0 && args.EndLine > 0 {
		args.StartLine = 1
	}
	state.mu.Lock()
	pctx := state.Policy
	editMode := state.Profile.EditStrategy.Mode
	state.mu.Unlock()

	mode := args.Mode
	if mode == "" && editMode == edit.ModeHashline {
		mode = "hashline"
	}
	if singlePath {
		_, content, slug, errMsg := s.readAuthorizedFileContent(pctx, args.Path)
		if errMsg != "" {
			return errMsg, true
		}
		rendered, rerr := renderReadContent(args.Path, content, mode, args.StartLine, args.EndLine)
		if rerr != "" {
			return rerr, true
		}
		s.fireSkillHitHook(ctx, pctx, slug)
		return rendered, false
	}
	// Batch mode: authorize, validate, and load every path before emitting anything so a
	// denied or invalid entry fails closed without leaking the earlier files' content or
	// crediting a partial skill hit.
	contents := make([]string, len(args.Paths))
	slugs := make([]string, len(args.Paths))
	for i, p := range args.Paths {
		_, content, slug, errMsg := s.readAuthorizedFileContent(pctx, p)
		if errMsg != "" {
			return errMsg, true
		}
		contents[i] = content
		slugs[i] = slug
	}
	var sb strings.Builder
	blocks := make([]string, 0, len(args.Paths))
	totalLines, totalBytes := 0, 0
	for i, p := range args.Paths {
		rendered, rerr := renderReadContent(p, contents[i], mode, args.StartLine, args.EndLine)
		if rerr != "" {
			return rerr, true
		}
		block := "=== " + p + " ===\n" + rendered
		if i > 0 {
			block = "\n\n" + block
		}
		blocks = append(blocks, block)
		totalLines += contentLineCount(block)
		totalBytes += len(block)
	}
	// Reserve the truncation footer (plus its blank separator) up front whenever the whole
	// batch cannot fit, so the emitted body and the footer always stay inside the caps.
	reserveLines, reserveBytes := 0, 0
	if totalLines > maxReadBatchLines || totalBytes > maxReadBatchBytes {
		footer := readBatchTruncationFooter()
		reserveLines = contentLineCount(footer) + 2
		reserveBytes = len(footer) + 2
	}
	usedLines, usedBytes := 0, 0
	truncated := false
	emitted := 0
	for i, block := range blocks {
		if usedLines+contentLineCount(block)+reserveLines > maxReadBatchLines || usedBytes+len(block)+reserveBytes > maxReadBatchBytes {
			truncated = true
			// Emit as much of this file as the remaining budget allows so a large leading
			// file still returns usable content instead of an empty body.
			remLines := maxReadBatchLines - usedLines - reserveLines
			remBytes := maxReadBatchBytes - usedBytes - reserveBytes
			if prefix := truncateReadBatchBlock(block, remLines, remBytes); prefix != "" {
				sb.WriteString(prefix)
				usedLines += contentLineCount(prefix)
				usedBytes += len(prefix)
				emitted = i + 1
			}
			break
		}
		sb.WriteString(block)
		usedLines += contentLineCount(block)
		usedBytes += len(block)
		emitted = i + 1
	}
	if truncated {
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(readBatchTruncationFooter())
	}
	for i := 0; i < emitted; i++ {
		s.fireSkillHitHook(ctx, pctx, slugs[i])
	}
	return sb.String(), false
}

// readBatchTruncationFooter renders the aggregate-cap footer for truncated batches.
func readBatchTruncationFooter() string {
	return fmt.Sprintf("[ace_read] batch truncated: aggregate cap reached (%d lines / %d bytes); request the remaining files in a follow-up call", maxReadBatchLines, maxReadBatchBytes)
}

// truncateReadBatchBlock returns the longest UTF-8 safe prefix of block that fits within
// maxLines rendered lines and maxBytes bytes, preferring whole-line boundaries. It returns ""
// when not even the block header fits, so the caller can skip the file entirely.
func truncateReadBatchBlock(block string, maxLines, maxBytes int) string {
	if block == "" || maxLines <= 0 || maxBytes <= 0 {
		return ""
	}
	var (
		out      strings.Builder
		lines    int
		consumed int
	)
	for consumed < len(block) {
		lineEnd := len(block)
		if nl := strings.IndexByte(block[consumed:], '\n'); nl >= 0 {
			lineEnd = consumed + nl + 1
		}
		line := block[consumed:lineEnd]
		if lines+1 > maxLines || out.Len()+len(line) > maxBytes {
			break
		}
		out.WriteString(line)
		lines++
		consumed = lineEnd
	}
	if out.Len() > 0 {
		return out.String()
	}
	// No whole line fits (for example a single very long line): fall back to a byte-bounded,
	// rune-boundary-safe prefix of the block head.
	cut := maxBytes
	if cut > len(block) {
		cut = len(block)
	}
	for cut > 0 && cut < len(block) && !utf8.RuneStart(block[cut]) {
		cut--
	}
	return block[:cut]
}

// fireSkillHitHook attributes one ace_read of a skill file to the session's skill stats. It is
// called only after the whole ace_read request passed every fail-closed validation step.
func (s *Server) fireSkillHitHook(ctx context.Context, pctx policy.SessionContext, slug string) {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return
	}
	hook := s.getSkillHitHook()
	if hook == nil {
		return
	}
	projectID := ""
	if pctx.PrimaryProjectID != nil {
		projectID = strings.TrimSpace(*pctx.PrimaryProjectID)
	}
	hook(ctx, pctx.SessionID, projectID, slug)
}

// readAuthorizedFileContent runs the fail-closed read pipeline for one path: policy access
// check, canonical resolution, regular-file lstat, O_NOFOLLOW open, post-open inode identity
// verification, and UTF-8/non-binary rejection. It returns the detected skill slug instead of
// firing the skill-hit hook itself so batch callers can defer attribution until every requested
// path validated. It returns "" as errMsg on success.
func (s *Server) readAuthorizedFileContent(pctx policy.SessionContext, path string) (canon, content, skillSlug, errMsg string) {
	return s.readAuthorizedFileContentWithBeforeOpen(pctx, path, nil)
}

func (s *Server) readAuthorizedFileContentWithBeforeOpen(pctx policy.SessionContext, path string, beforeOpen func(canon string)) (canon, content, skillSlug, errMsg string) {
	if err := s.policy.CheckPathAccess(pctx, path, policy.AccessRead); err != nil {
		return "", "", "", err.Error()
	}
	canon, err := s.policy.ResolveCanonicalPath(pctx.WorktreePath, path)
	if err != nil {
		return "", "", "", err.Error()
	}
	expectedInfo, err := os.Lstat(canon)
	if err != nil {
		return "", "", "", fmt.Sprintf("ace_read: %v", err)
	}
	if !expectedInfo.Mode().IsRegular() {
		return "", "", "", fmt.Sprintf("ace_read: %q is not a regular file", path)
	}
	if beforeOpen != nil {
		beforeOpen(canon)
	}
	f, err := procutil.OpenFileNoFollowReadOnly(canon)
	if err != nil {
		return "", "", "", fmt.Sprintf("ace_read: %v", err)
	}
	actualInfo, serr := f.Stat()
	if serr != nil {
		if cerr := f.Close(); cerr != nil {
			serr = errors.Join(serr, cerr)
		}
		return "", "", "", fmt.Sprintf("ace_read: %v", serr)
	}
	if !actualInfo.Mode().IsRegular() {
		if cerr := f.Close(); cerr != nil {
			return "", "", "", fmt.Sprintf("ace_read: %q is not a regular file (close: %v)", path, cerr)
		}
		return "", "", "", fmt.Sprintf("ace_read: %q is not a regular file", path)
	}
	if ierr := procutil.VerifySameFileIdentity(expectedInfo, actualInfo); ierr != nil {
		if cerr := f.Close(); cerr != nil {
			ierr = errors.Join(ierr, cerr)
		}
		return "", "", "", fmt.Sprintf("ace_read: %v", ierr)
	}
	data, rerr := io.ReadAll(f)
	cerr := f.Close()
	if rerr != nil || cerr != nil {
		return "", "", "", fmt.Sprintf("ace_read: %v", errors.Join(rerr, cerr))
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", "", "", fmt.Sprintf("ace_read: binary or invalid UTF-8 file %q rejected", path)
	}
	if s.getSkillHitHook() != nil {
		if slug, ok := s.detectSkillReadSlug(pctx, canon); ok {
			return canon, string(data), slug, ""
		}
	}
	return canon, string(data), "", ""
}

// renderReadContent applies mode/start_line/end_line rendering to one file's content.
func renderReadContent(path, content, mode string, startLine, endLine int) (string, string) {
	if mode == "outline" {
		outline, oerr := buildOutline(path, content)
		if oerr != nil {
			return "", oerr.Error()
		}
		return outline, ""
	}
	if startLine > 0 || endLine > 0 {
		start := startLine
		if start == 0 {
			start = 1
		}
		end := endLine
		if end == 0 {
			end = contentLineCount(content)
		}
		var (
			rendered string
			rerr     error
		)
		if mode == "hashline" {
			rendered, rerr = edit.FormatHashlinesRange(content, start, end)
		} else {
			rendered, rerr = edit.FormatRawRange(content, start, end)
		}
		if rerr != nil {
			return "", fmt.Sprintf("ace_read: %v", rerr)
		}
		return rendered, ""
	}
	if mode == "hashline" {
		return edit.FormatHashlines(content), ""
	}
	return content, ""
}

func (s *Server) detectSkillReadSlug(pctx policy.SessionContext, canonPath string) (string, bool) {
	if s.policy == nil || strings.TrimSpace(canonPath) == "" {
		return "", false
	}
	roots := make([]string, 0, 3)
	if mount := strings.TrimSpace(pctx.SkillsMountDir); mount != "" {
		roots = append(roots, mount)
	}
	kdir := strings.TrimSpace(s.knowledgeDir)
	if kdir != "" {
		roots = append(roots, filepath.Join(kdir, "skills"))
	}
	vdir := strings.TrimSpace(s.vendorSkillsDir)
	if vdir != "" {
		roots = append(roots, vdir)
	} else if kdir != "" {
		roots = append(roots, filepath.Join(kdir, "vendor-skills"))
	}

	for _, root := range roots {
		cleaned := filepath.Clean(root)
		if cleaned == "" || cleaned == "." || cleaned == string(filepath.Separator) {
			continue
		}
		canonRoot, err := s.policy.ResolveCanonicalPath("", cleaned)
		if err != nil || canonRoot == "" || canonRoot == string(filepath.Separator) {
			continue
		}
		if slug, ok := extractSkillSlugFromRoot(canonPath, canonRoot); ok {
			return slug, true
		}
	}
	return "", false
}

func extractSkillSlugFromRoot(canonPath, canonRoot string) (string, bool) {
	rel, err := filepath.Rel(canonRoot, canonPath)
	if err != nil {
		return "", false
	}
	relSlash := filepath.ToSlash(rel)
	if relSlash == "." || relSlash == ".." || strings.HasPrefix(relSlash, "../") || filepath.IsAbs(rel) {
		return "", false
	}
	parts := strings.Split(relSlash, "/")
	if len(parts) < 2 {
		return "", false
	}
	slug := parts[0]
	if slug == "" || slug == "." || slug == ".." || slug == "scripts" || strings.HasPrefix(slug, ".") {
		return "", false
	}
	if len(parts) == 2 && parts[1] == "SKILL.md" {
		return slug, true
	}
	if len(parts) >= 3 && parts[1] == "references" && parts[len(parts)-1] != "" {
		return slug, true
	}
	return "", false
}

// reviewScopeMatchesEditedPathLocked reports whether an edited canonical file path falls
// within rs's worktree, its owning FlowScope's worktree/repo paths, or (when rs has no
// recorded WorktreePath or FlowScope paths) the session's canonical worktree path.
// Callers must hold state.mu.
func reviewScopeMatchesEditedPathLocked(state *SessionState, rs *ReviewScopeState, canonFile, canonSessionWT string) bool {
	if rs == nil || strings.TrimSpace(canonFile) == "" {
		return false
	}
	if wt := resolveGitWorktreeRoot(rs.WorktreePath); wt != "" {
		if pathHasDirPrefix(canonFile, wt) {
			return true
		}
	}
	hasFlowPaths := false
	if fid := strings.TrimSpace(rs.FlowRunID); fid != "" && state != nil {
		if fs := state.FlowScopes[fid]; fs != nil {
			for wt := range fs.WorktreePaths {
				hasFlowPaths = true
				if pathHasDirPrefix(canonFile, resolveGitWorktreeRoot(wt)) {
					return true
				}
			}
			for rp := range fs.RepoPaths {
				hasFlowPaths = true
				if pathHasDirPrefix(canonFile, resolveGitWorktreeRoot(rp)) {
					return true
				}
			}
		}
	}
	if strings.TrimSpace(rs.WorktreePath) == "" && !hasFlowPaths {
		if swt := resolveGitWorktreeRoot(canonSessionWT); swt != "" {
			return pathHasDirPrefix(canonFile, swt)
		}
	}
	return false
}

func (s *Server) toolEdit(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Path        string `json:"path"`
		Action      string `json:"action"`
		Content     string `json:"content"`
		StartRef    string `json:"start_ref"`
		EndRef      string `json:"end_ref"`
		AnchorRef   string `json:"anchor_ref"`
		Replacement string `json:"replacement"`
		OldText     string `json:"old_text"`
		NewText     string `json:"new_text"`
		Patch       string `json:"patch"`
		Edits       []struct {
			StartRef    string `json:"start_ref"`
			EndRef      string `json:"end_ref"`
			Replacement string `json:"replacement"`
			AnchorRef   string `json:"anchor_ref"`
		} `json:"edits"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}

	// Serialize plan-gate check, disk mutation, and EditedFiles update per session.
	state.editMu.Lock()
	defer state.editMu.Unlock()

	state.mu.Lock()
	pctx := state.Policy
	prof := rsProfileCopy(state.Profile)
	planRecorded := state.PlanRecorded
	existingEdited := make(map[string]bool, len(state.EditedFiles))
	for k, v := range state.EditedFiles {
		existingEdited[k] = v
	}
	state.mu.Unlock()

	if prof.EditStrategy.Mode == edit.ModeReadOnly {
		return edit.ApplyReadOnly().Error(), true
	}
	if pctx.ConsecutiveGateFailures >= 3 {
		return fmt.Errorf("%w: %w", policy.ErrPolicyDenied, policy.ErrEditHardLocked).Error(), true
	}
	if pctx.Mode == "ask_plan" {
		return fmt.Errorf("%w: %w", policy.ErrPolicyDenied, policy.ErrReadOnlyMode).Error(), true
	}
	if pctx.ReplanRequired {
		return fmt.Errorf("%w: %w: output a revised <plan> before editing", policy.ErrPolicyDenied, policy.ErrReplanRequired).Error(), true
	}

	threshold := prof.WorkflowPolicy.RequirePlanAboveFiles
	maxLines := prof.EditStrategy.MaxSingleEditLines
	auth := func(p string) error {
		return s.policy.CheckPathAccess(pctx, p, policy.AccessWrite)
	}

	checkPlanGate := func(targets []string) error {
		if threshold <= 0 || planRecorded {
			return nil
		}
		projected := len(existingEdited)
		seen := make(map[string]bool, len(targets))
		for _, t := range targets {
			canon, err := s.policy.ResolveCanonicalPath(pctx.WorktreePath, t)
			if err != nil {
				return err
			}
			if !existingEdited[canon] && !seen[canon] {
				seen[canon] = true
				projected++
			}
		}
		if projected >= threshold {
			return fmt.Errorf("plan required: editing %d distinct files reaches require_plan_above_files=%d; emit a concise <plan> first", projected, threshold)
		}
		return nil
	}

	recordEdited := func(targets []string) {
		canonTargets := make([]string, 0, len(targets))
		for _, t := range targets {
			canon, err := s.policy.ResolveCanonicalPath(pctx.WorktreePath, t)
			if err != nil {
				continue
			}
			canonTargets = append(canonTargets, canon)
		}
		canonSessionWT := resolveGitWorktreeRoot(s.canonicalizeScopePath("", pctx.WorktreePath))
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.EditedFiles == nil {
			state.EditedFiles = make(map[string]bool)
		}
		for _, canon := range canonTargets {
			state.EditedFiles[canon] = true
			// A post-review edit invalidates Clean ONLY on matching ReviewScopes,
			// preserving RoundsCompleted and leaving unrelated scopes untouched.
			for _, rs := range state.ReviewScopes {
				if rs == nil || !rs.Clean {
					continue
				}
				if reviewScopeMatchesEditedPathLocked(state, rs, canon, canonSessionWT) {
					rs.Clean = false
				}
			}
		}
	}

	withLock := func(fn func() error) error {
		if pctx.WorktreePath != "" {
			return gitlock.WithWorktreeLock(ctx, pctx.WorktreePath, fn)
		}
		return fn()
	}

	action := strings.ToLower(strings.TrimSpace(args.Action))
	if action == "" {
		action = "edit"
	}
	switch action {
	case "edit", "create", "delete":
	default:
		return fmt.Sprintf("ace_edit: invalid action %q (want edit, create, or delete)", args.Action), true
	}

	if action == "create" || action == "delete" {
		target := strings.TrimSpace(args.Path)
		if target == "" {
			return "ace_edit: path is required", true
		}
		if err := checkPlanGate([]string{target}); err != nil {
			return err.Error(), true
		}
		canon, err := s.policy.ResolveCanonicalPath(pctx.WorktreePath, target)
		if err != nil {
			return err.Error(), true
		}
		if action == "delete" {
			if err := withLock(func() error { return edit.DeleteFile(canon, auth) }); err != nil {
				return err.Error(), true
			}
			recordEdited([]string{target})
			return fmt.Sprintf("deleted %s", target), false
		}
		content := args.Content
		if content == "" {
			content = args.NewText
		}
		if content == "" {
			content = args.Replacement
		}
		if err := withLock(func() error { return edit.CreateFile(canon, content, auth) }); err != nil {
			return err.Error(), true
		}
		recordEdited([]string{target})
		summary := fmt.Sprintf("created %s (%d bytes)", target, len(content))
		if diagBlock := s.formatPostEditLSPDiagnostics(ctx, pctx, []string{target}); diagBlock != "" {
			summary += diagBlock
		}
		return summary, false
	}

	strat := resolveEditStrategy(prof.EditStrategy.Mode)
	if strat == nil {
		return fmt.Sprintf("ace_edit: unsupported edit strategy %q", prof.EditStrategy.Mode), true
	}

	var hunks []edit.HashlineHunk
	if len(args.Edits) > 0 {
		if prof.EditStrategy.Mode != edit.ModeHashline {
			return fmt.Sprintf("ace_edit: edits array requires the hashline edit strategy (mode=%q)", prof.EditStrategy.Mode), true
		}
		hunks = make([]edit.HashlineHunk, 0, len(args.Edits))
		for i, h := range args.Edits {
			if strings.TrimSpace(h.StartRef) == "" || strings.TrimSpace(h.EndRef) == "" {
				return fmt.Sprintf("ace_edit: edits[%d] requires both start_ref and end_ref", i), true
			}
			hunks = append(hunks, edit.HashlineHunk{
				StartRef:    h.StartRef,
				EndRef:      h.EndRef,
				Replacement: h.Replacement,
				AnchorRef:   h.AnchorRef,
			})
		}
	}

	displayPath := args.Path
	if strings.TrimSpace(displayPath) == "" {
		displayPath = ""
	}
	req := edit.EditRequest{
		WorktreeDir:        pctx.WorktreePath,
		DisplayPath:        displayPath,
		StartRef:           args.StartRef,
		EndRef:             args.EndRef,
		AnchorRef:          args.AnchorRef,
		Replacement:        args.Replacement,
		OldText:            args.OldText,
		NewText:            args.NewText,
		Patch:              args.Patch,
		Edits:              hunks,
		MaxSingleEditLines: maxLines,
		Authorize:          auth,
	}
	if len(hunks) > 0 && maxLines > 0 {
		// Without a recorded <plan> the aggregate budget equals one hunk budget; a recorded
		// <plan> raises the whole-call budget to 3x while every hunk stays individually capped.
		req.MaxAggregateEditLines = maxLines
		if planRecorded {
			req.MaxAggregateEditLines = 3 * maxLines
		}
	}

	targets, err := strat.TargetPaths(req)
	if err != nil {
		return err.Error(), true
	}
	if err := checkPlanGate(targets); err != nil {
		return err.Error(), true
	}
	if displayPath != "" {
		canon, rerr := s.policy.ResolveCanonicalPath(pctx.WorktreePath, displayPath)
		if rerr != nil {
			return rerr.Error(), true
		}
		req.ResolvedPath = canon
	}

	var res edit.EditResult
	if err := withLock(func() error {
		var eerr error
		res, eerr = strat.Apply(req)
		return eerr
	}); err != nil {
		return err.Error(), true
	}
	recordEdited(res.TouchedPaths)
	summary := res.Summary
	if diagBlock := s.formatPostEditLSPDiagnostics(ctx, pctx, res.TouchedPaths); diagBlock != "" {
		summary += diagBlock
	}
	return summary, false
}

const maxPostEditLSPBytes = 4 << 20

// formatPostEditLSPDiagnostics queries any configured LSP server for touched files after an
// already-succeeded edit and formats diagnostics to append to the ace_edit response. Errors or
// timeouts from LSP never fail the edit.
func (s *Server) formatPostEditLSPDiagnostics(ctx context.Context, pctx policy.SessionContext, touched []string) string {
	if s == nil || s.lspManager == nil || len(touched) == 0 {
		return ""
	}
	var projectID string
	if pctx.PrimaryProjectID != nil {
		projectID = strings.TrimSpace(*pctx.PrimaryProjectID)
	}
	if projectID == "" {
		return ""
	}
	seen := make(map[string]bool, len(touched))
	var blocks []string
	for _, rawPath := range touched {
		display := strings.TrimSpace(rawPath)
		if display == "" {
			continue
		}
		canon, err := s.policy.ResolveCanonicalPath(pctx.WorktreePath, display)
		if err != nil {
			continue
		}
		if seen[canon] || !s.lspManager.HandlesPath(projectID, canon) {
			continue
		}
		seen[canon] = true
		if err := s.policy.CheckPathAccess(pctx, canon, policy.AccessRead); err != nil {
			continue
		}
		f, err := procutil.OpenFileNoFollowReadOnly(canon)
		if err != nil {
			continue
		}
		raw, rerr := io.ReadAll(io.LimitReader(f, maxPostEditLSPBytes+1))
		cerr := f.Close()
		if rerr != nil || cerr != nil || len(raw) > maxPostEditLSPBytes {
			continue
		}
		wsRoot := strings.TrimSpace(pctx.WorktreePath)
		if wsRoot == "" {
			wsRoot = filepath.Dir(canon)
		}
		diags, derr := s.lspManager.DiagnosticsAfterEdit(ctx, projectID, wsRoot, canon, string(raw))
		if derr != nil || len(diags) == 0 {
			continue
		}
		if block := FormatLSPDiagnostics(display, diags, 0); block != "" {
			blocks = append(blocks, block)
		}
	}
	if len(blocks) == 0 {
		return ""
	}
	return "\n\n" + strings.Join(blocks, "\n")
}

func (s *Server) runLocalProcess(ctx context.Context, worktreePath, bin string, argv []string) (string, error) {
	exe := bin
	execArgs := argv
	var extraEnv map[string]string
	if sbPolicy, active := s.effectiveSandboxPolicy(worktreePath); active {
		prepared, err := procutil.PrepareSandboxedCommand(*sbPolicy, exe, execArgs)
		if err != nil {
			return "", err
		}
		exe = prepared.Exe
		execArgs = prepared.Args
		extraEnv = prepared.ExtraEnv
	}

	runCtx := ctx
	if s.shellTimeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, s.shellTimeout)
		defer cancel()
	}

	proc := exec.CommandContext(runCtx, exe, execArgs...)
	proc.Dir = worktreePath
	if len(extraEnv) > 0 {
		baseEnv := os.Environ()
		env := make([]string, 0, len(baseEnv)+len(extraEnv))
		for _, kv := range baseEnv {
			if eq := strings.IndexByte(kv, '='); eq > 0 {
				if _, override := extraEnv[kv[:eq]]; override {
					continue
				}
			}
			env = append(env, kv)
		}
		keys := make([]string, 0, len(extraEnv))
		for k := range extraEnv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			env = append(env, k+"="+extraEnv[k])
		}
		proc.Env = env
	}
	procutil.ConfigureCmdPGID(proc, 500*time.Millisecond)

	var combined bytes.Buffer
	proc.Stdout = &combined
	proc.Stderr = &combined
	runErr := proc.Run()
	return combined.String(), runErr
}

func (s *Server) runShellCommand(ctx context.Context, worktreePath, cmd string) (string, error) {
	return s.runLocalProcess(ctx, worktreePath, "sh", []string{"-c", cmd})
}

func (s *Server) runDirectCommand(ctx context.Context, worktreePath, bin string, argv []string) (string, error) {
	return s.runLocalProcess(ctx, worktreePath, bin, argv)
}

func (s *Server) toolShell(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Cmd string `json:"cmd"`
		Raw bool   `json:"raw"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}
	state.mu.Lock()
	pctx := state.Policy
	shellRTKCompress := state.Profile.ToolPreset.ShellRTKCompress
	state.mu.Unlock()

	if err := s.policy.CheckShellCommand(pctx, args.Cmd); err != nil {
		return err.Error(), true
	}

	// Heavy commands that match auto_offload_patterns transparently delegate to the shared
	// execution backend so builds/tests leave the interactive host.
	if s.exec != nil && s.autoOffloadEnabled && config.MatchAutoOffloadCommand(args.Cmd, s.autoOffloadPatterns) {
		return s.runShellViaOffload(ctx, state, pctx, args.Cmd)
	}

	var out string
	var runErr error
	wrapped := false
	if !args.Raw && shellRTKCompress {
		if rtkPath := s.resolveRTKBin(); rtkPath != "" {
			if rtkArgv, ok := maybeBuildRTKArgv(args.Cmd); ok {
				out, runErr = s.runDirectCommand(ctx, pctx.WorktreePath, rtkPath, rtkArgv)
				wrapped = true
			}
		}
	}
	if !wrapped {
		out, runErr = s.runShellCommand(ctx, pctx.WorktreePath, args.Cmd)
	}
	s.recordToolCommandLog(ctx, state, "shell", args.Cmd, runErr != nil)
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			return fmt.Sprintf("[exit %d]\n%s", exitErr.ExitCode(), out), true
		}
		return fmt.Sprintf("ace_shell: %v\n%s", runErr, out), true
	}
	return out, false
}

// runShellViaOffload delegates an auto-offload-matched ace_shell command to the shared
// execution backend so heavy builds and tests leave the interactive host.
func (s *Server) runShellViaOffload(ctx context.Context, state *SessionState, pctx policy.SessionContext, cmd string) (string, bool) {
	sbPolicy, _ := s.effectiveSandboxPolicy(pctx.WorktreePath)
	res, err := s.exec.SubmitOrRun(ctx, ExecRequest{
		SessionID:    pctx.SessionID,
		WorktreePath: pctx.WorktreePath,
		Cmd:          cmd,
		Backend:      "offload",
		LockClass:    "heavy",
		Sandbox:      sbPolicy,
	})
	failed := err != nil || (res.Status != "passed" && res.Status != "detached_queued" && res.Status != "detached_running")
	s.recordToolCommandLog(ctx, state, "shell", cmd, failed)
	if err != nil {
		if strings.TrimSpace(res.Output) != "" {
			return fmt.Sprintf("ace_shell (offload): %v\n%s", err, res.Output), true
		}
		return fmt.Sprintf("ace_shell (offload): %v", err), true
	}
	if res.Status == "detached_queued" || res.Status == "detached_running" {
		b, merr := json.Marshal(map[string]string{
			"status":           res.Status,
			"job_id":           res.JobID,
			"executed_backend": res.ExecutedBackend,
			"routing_reason":   res.RoutingReason,
		})
		if merr != nil {
			return fmt.Sprintf("ace_shell (offload): marshal detached result: %v", merr), true
		}
		return string(b), false
	}
	if res.Status == "passed" {
		return res.Output, false
	}
	if res.Status == "infra_error" {
		return fmt.Sprintf("ace_shell (offload): %s\n%s", res.Status, res.Output), true
	}
	return fmt.Sprintf("[exit %d]\n%s", res.ExitCode, res.Output), true
}

func validateBackendAndLockClass(backend, lockClass string) (string, string, error) {
	b := backend
	if b == "" {
		b = "default"
	}
	switch b {
	case "default", "local", "offload":
	default:
		return "", "", fmt.Errorf("invalid backend %q (want default, local, or offload)", backend)
	}
	lc := lockClass
	if lc == "" {
		lc = "light"
	}
	switch lc {
	case "light", "heavy":
	default:
		if dev, ok := strings.CutPrefix(lc, "device:"); !ok || strings.TrimSpace(dev) == "" {
			return "", "", fmt.Errorf("invalid lock_class %q (want light, heavy, or device:<name>)", lockClass)
		}
	}
	return b, lc, nil
}

func (s *Server) toolExec(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Cmd       string `json:"cmd"`
		Backend   string `json:"backend"`
		LockClass string `json:"lock_class"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}
	if strings.TrimSpace(args.Cmd) == "" {
		return "ace_exec: cmd is required", true
	}
	backend, lockClass, verr := validateBackendAndLockClass(args.Backend, args.LockClass)
	if verr != nil {
		return "ace_exec: " + verr.Error(), true
	}

	state.mu.Lock()
	pctx := state.Policy
	state.mu.Unlock()

	if err := s.policy.CheckShellCommand(pctx, args.Cmd); err != nil {
		return err.Error(), true
	}
	if s.exec == nil {
		return "ace_exec: execution backend unavailable", true
	}

	sbPolicy, _ := s.effectiveSandboxPolicy(pctx.WorktreePath)
	res, err := s.exec.SubmitOrRun(ctx, ExecRequest{
		SessionID:    pctx.SessionID,
		WorktreePath: pctx.WorktreePath,
		Cmd:          args.Cmd,
		Backend:      backend,
		LockClass:    lockClass,
		Sandbox:      sbPolicy,
	})
	if err != nil {
		if strings.TrimSpace(res.Output) != "" {
			return fmt.Sprintf("ace_exec: %v\n%s", err, res.Output), true
		}
		return fmt.Sprintf("ace_exec: %v", err), true
	}
	if res.Status == "passed" || res.Status == "failed" {
		s.recordToolCommandLog(ctx, state, "exec", args.Cmd, res.Status != "passed")
	}
	if res.Status == "detached_queued" || res.Status == "detached_running" {
		payload := map[string]string{
			"status": res.Status,
			"job_id": res.JobID,
		}
		if res.ExecutedBackend != "" {
			payload["executed_backend"] = res.ExecutedBackend
		}
		if res.RoutingReason != "" {
			payload["routing_reason"] = res.RoutingReason
		}
		b, merr := json.Marshal(payload)
		if merr != nil {
			return fmt.Sprintf("ace_exec: marshal detached result: %v", merr), true
		}
		return string(b), false
	}
	if res.Status != "passed" {
		if res.Output == "" {
			return fmt.Sprintf("[status %s exit %d]", res.Status, res.ExitCode), true
		}
		return res.Output, true
	}
	return res.Output, false
}

func (s *Server) recordToolCommandLog(ctx context.Context, state *SessionState, runner, rawCmd string, isError bool) {
	if s.db == nil || state == nil || ctx.Err() != nil {
		return
	}
	trimmed := strings.TrimSpace(rawCmd)
	if trimmed == "" || procutil.ScrubSecrets(rawCmd) != rawCmd {
		return
	}

	state.mu.Lock()
	if state.EphemeralNoSessionRow {
		state.mu.Unlock()
		return
	}
	sessionID := strings.TrimSpace(state.Policy.SessionID)
	turnSeq := state.TurnSeq
	var projectID *string
	if state.Policy.PrimaryProjectID != nil {
		if pid := strings.TrimSpace(*state.Policy.PrimaryProjectID); pid != "" {
			projectID = &pid
		}
	}
	state.mu.Unlock()

	if sessionID == "" {
		return
	}
	if turnSeq < 0 {
		turnSeq = 0
	}

	safeCmd := trimmed
	if !utf8.ValidString(safeCmd) {
		safeCmd = strings.ToValidUTF8(safeCmd, "\uFFFD")
	}
	cmdText := procutil.TruncateUTF8Bytes(safeCmd, maxToolCommandLogBytes)
	if strings.TrimSpace(cmdText) == "" {
		return
	}
	fp := computeStructuralFingerprint(runner, safeCmd)
	if err := s.db.AppendToolCommandLog(ctx, db.ToolCommandLogEntry{
		SessionID:    sessionID,
		ProjectID:    projectID,
		TurnSeq:      turnSeq,
		Runner:       runner,
		CommandText:  cmdText,
		StructuralFP: fp,
		IsError:      isError,
		CreatedAt:    s.clock.Now().Unix(),
	}); err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			log.Printf("mcp: append tool_command_log for session %s runner %s: %v", sessionID, runner, err)
		}
	}
}

type collapsedShellWord struct {
	value  string
	quoted bool
	hasExp bool
}

func computeStructuralFingerprint(runner, cmd string) string {
	var shape []string
	tokens, err := policy.LexShell(cmd)
	if err != nil {
		for i, field := range strings.Fields(cmd) {
			if i == 0 {
				shape = append(shape, filepath.Base(field))
			} else {
				shape = append(shape, classifyShellArgShape(field, false, i == 1))
			}
		}
	} else {
		var seg []collapsedShellWord
		flushSeg := func() {
			if len(seg) == 0 {
				return
			}
			shape = append(shape, normalizeSegmentShape(seg)...)
			seg = nil
		}
		for _, tok := range tokens {
			switch tok.Kind {
			case policy.TokOperator, policy.TokSubshell:
				flushSeg()
				shape = append(shape, "OP:"+tok.Value)
			case policy.TokWord:
				if tok.JoinedPrev && len(seg) > 0 {
					last := &seg[len(seg)-1]
					last.value += tok.Value
					last.quoted = last.quoted || tok.Quoted
				} else {
					seg = append(seg, collapsedShellWord{value: tok.Value, quoted: tok.Quoted})
				}
			case policy.TokExpansion:
				if tok.JoinedPrev && len(seg) > 0 {
					last := &seg[len(seg)-1]
					last.hasExp = true
				} else {
					seg = append(seg, collapsedShellWord{hasExp: true})
				}
			}
		}
		flushSeg()
	}
	payload := runner + "\x00" + strings.Join(shape, "\x1f")
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

func normalizeSegmentShape(seg []collapsedShellWord) []string {
	out := make([]string, 0, len(seg))
	idx := 0
	for idx < len(seg) {
		w := seg[idx]
		if !w.hasExp && !w.quoted {
			if key, ok := splitEnvAssignmentKey(w.value); ok {
				out = append(out, "ENV:"+key+"=<v>")
				idx++
				continue
			}
		}
		break
	}
	if idx >= len(seg) {
		return out
	}
	head := seg[idx]
	if head.hasExp {
		out = append(out, "<exp>")
	} else {
		out = append(out, filepath.Base(head.value))
	}
	for pos, w := range seg[idx+1:] {
		if w.hasExp {
			out = append(out, "<exp>")
			continue
		}
		out = append(out, classifyShellArgShape(w.value, w.quoted, pos == 0))
	}
	return out
}

func classifyShellArgShape(val string, quoted, isFirstArg bool) string {
	if strings.HasPrefix(val, "-") && len(val) > 1 {
		if eq := strings.IndexByte(val, '='); eq > 1 {
			return val[:eq] + "=<arg>"
		}
		return val
	}
	if isFirstArg && !quoted && isLowerSubcommandToken(val) {
		return val
	}
	if strings.Contains(val, "/") || strings.HasPrefix(val, ".") {
		return "<path>"
	}
	if isAllDigits(val) {
		return "<int>"
	}
	return "<arg>"
}

func splitEnvAssignmentKey(word string) (string, bool) {
	eq := strings.IndexByte(word, '=')
	if eq <= 0 {
		return "", false
	}
	key := word[:eq]
	c0 := key[0]
	if (c0 < 'A' || c0 > 'Z') && (c0 < 'a' || c0 > 'z') && c0 != '_' {
		return "", false
	}
	for i := 1; i < len(key); i++ {
		c := key[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return "", false
		}
	}
	return key, true
}

func isLowerSubcommandToken(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	if s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// MacroToolSpec returns the ToolSpec for the built-in ace_macro tool.
func MacroToolSpec() ToolSpec {
	return ToolSpec{
		Name: "ace_macro",
		BuildDefinition: func(_ config.ModelBehaviorProfile) (ToolDefinition, bool) {
			return ToolDefinition{
				Name:        "ace_macro",
				Description: "List, inspect, or execute active curated tool macros and project verification gate shortcuts (gate:<name>).",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"action": map[string]any{
							"type":        "string",
							"enum":        []string{"list", "inspect", "run"},
							"description": "Operation to perform: list active macros, inspect a macro definition/stats, or run a macro.",
						},
						"name": map[string]any{
							"type":        "string",
							"description": "Macro name (required for inspect and run).",
						},
						"args": map[string]any{
							"type":                 "object",
							"additionalProperties": map[string]any{"type": "string"},
							"description":          "Typed placeholder argument values for run.",
						},
					},
					"required": []string{"action"},
				},
			}, true
		},
		Handler: func(ctx context.Context, s *Server, state *SessionState, rawArgs json.RawMessage) (string, bool) {
			return s.toolMacro(ctx, state, rawArgs)
		},
	}
}

type resolvedMacro struct {
	ID            string
	Scope         string
	Name          string
	Description   string
	Runner        string
	ReadOnly      bool
	Origin        string
	Pinned        bool
	Params        []policy.MacroParamSpec
	Steps         []string
	RunCount      int64
	SuccessCount  int64
	FailCount     int64
	LastUsedEpoch int64
	IsConfigGate  bool
	GateBackend   string
	GateLockClass string
	parseErr      error
}

type macroListItem struct {
	Name        string                  `json:"name"`
	Description string                  `json:"description"`
	Runner      string                  `json:"runner"`
	ReadOnly    bool                    `json:"read_only"`
	Origin      string                  `json:"origin"`
	Pinned      bool                    `json:"pinned"`
	Params      []policy.MacroParamSpec `json:"params"`
	RunCount    int64                   `json:"run_count"`
}

type macroInspectResult struct {
	ID            string                  `json:"id,omitempty"`
	Scope         string                  `json:"scope,omitempty"`
	Name          string                  `json:"name"`
	Description   string                  `json:"description"`
	Runner        string                  `json:"runner"`
	ReadOnly      bool                    `json:"read_only"`
	Origin        string                  `json:"origin"`
	Pinned        bool                    `json:"pinned"`
	Params        []policy.MacroParamSpec `json:"params"`
	Steps         []string                `json:"steps"`
	RunCount      int64                   `json:"run_count"`
	SuccessCount  int64                   `json:"success_count"`
	FailCount     int64                   `json:"fail_count"`
	LastUsedEpoch int64                   `json:"last_used_epoch"`
}

func gateIsHeavyOrExec(g config.GateSpec) bool {
	lc := strings.TrimSpace(g.LockClass)
	be := strings.TrimSpace(g.Backend)
	return lc == "heavy" || strings.HasPrefix(lc, "device:") || be == "offload"
}

func (s *Server) loadProjectGates(projectID, worktreePath string) []config.GateSpec {
	pid := strings.TrimSpace(projectID)
	if pid == "" {
		return nil
	}
	if loader := s.getProjectGatesLoader(); loader != nil {
		return loader(pid)
	}
	wt := strings.TrimSpace(worktreePath)
	if wt == "" {
		return nil
	}
	cfgPath := filepath.Join(wt, ".ace", "project.toml")
	cfg, err := config.LoadProjectRepoConfig(cfgPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("mcp: load project gates from %s: %v", cfgPath, err)
		}
		return nil
	}
	return cfg.Gates
}

func parseMacroParamsJSON(raw string) ([]policy.MacroParamSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return []policy.MacroParamSpec{}, nil
	}
	var params []policy.MacroParamSpec
	if err := json.Unmarshal([]byte(trimmed), &params); err != nil {
		return nil, fmt.Errorf("invalid params_schema_json: %w", err)
	}
	if params == nil {
		params = []policy.MacroParamSpec{}
	}
	return params, nil
}

func parseMacroStepsJSON(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("empty steps_json")
	}
	var rawElems []json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &rawElems); err != nil {
		return nil, fmt.Errorf("invalid steps_json: %w", err)
	}
	steps := make([]string, 0, len(rawElems))
	for i, elem := range rawElems {
		var s string
		if err := json.Unmarshal(elem, &s); err == nil {
			steps = append(steps, s)
			continue
		}
		var obj struct {
			Cmd string `json:"cmd"`
		}
		dec := json.NewDecoder(bytes.NewReader(elem))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&obj); err != nil {
			return nil, fmt.Errorf("invalid steps_json[%d]: %w", i, err)
		}
		steps = append(steps, obj.Cmd)
	}
	return steps, nil
}

func (s *Server) lookupMacroOrigin(ctx context.Context, macroID string) string {
	if s.db == nil || strings.TrimSpace(macroID) == "" {
		return "auto_macro"
	}
	item, err := s.db.GetKnowledgeItem(ctx, "macro:"+macroID)
	if err != nil {
		if !errors.Is(err, db.ErrKnowledgeItemNotFound) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			log.Printf("mcp: lookup knowledge_item origin for macro:%s: %v", macroID, err)
		}
		return "auto_macro"
	}
	if strings.TrimSpace(item.Origin) != "" {
		return item.Origin
	}
	return "auto_macro"
}

func (s *Server) resolveActiveMacros(ctx context.Context, pctx policy.SessionContext) ([]resolvedMacro, error) {
	projectID := ""
	if pctx.PrimaryProjectID != nil {
		projectID = strings.TrimSpace(*pctx.PrimaryProjectID)
	}

	byName := make(map[string]resolvedMacro)

	// 1. Deterministic pinned config gates (gate:<name>) take highest precedence.
	for _, g := range s.loadProjectGates(projectID, pctx.WorktreePath) {
		gName := strings.TrimSpace(g.Name)
		gCmd := strings.TrimSpace(g.Cmd)
		if gName == "" || gCmd == "" {
			continue
		}
		fullName := "gate:" + gName
		if _, exists := byName[fullName]; exists {
			continue
		}
		runner := "shell"
		if gateIsHeavyOrExec(g) {
			runner = "exec"
		}
		backend := strings.TrimSpace(g.Backend)
		if backend == "" {
			backend = "default"
		}
		lockClass := strings.TrimSpace(g.LockClass)
		if lockClass == "" {
			lockClass = "light"
		}
		byName[fullName] = resolvedMacro{
			Scope:         "project:" + projectID,
			Name:          fullName,
			Description:   fmt.Sprintf("Project verification gate %q (%s)", gName, gCmd),
			Runner:        runner,
			ReadOnly:      false,
			Origin:        "config",
			Pinned:        true,
			Params:        []policy.MacroParamSpec{},
			Steps:         []string{gCmd},
			IsConfigGate:  true,
			GateBackend:   backend,
			GateLockClass: lockClass,
		}
	}

	// 2. Active DB macros: project scope first, then global fallback.
	if s.db != nil {
		scopes := make([]string, 0, 2)
		if projectID != "" {
			scopes = append(scopes, "project:"+projectID)
		}
		scopes = append(scopes, "global")
		for _, sc := range scopes {
			rows, err := s.db.ListToolMacros(ctx, sc, "active")
			if err != nil {
				return nil, err
			}
			for _, m := range rows {
				if _, exists := byName[m.Name]; exists {
					continue
				}
				params, perr := parseMacroParamsJSON(m.ParamsSchemaJSON)
				steps, serr := parseMacroStepsJSON(m.StepsJSON)
				parseErr := errors.Join(perr, serr)
				if params == nil {
					params = []policy.MacroParamSpec{}
				}
				if steps == nil {
					steps = []string{}
				}
				byName[m.Name] = resolvedMacro{
					ID:            m.ID,
					Scope:         m.Scope,
					Name:          m.Name,
					Description:   m.Description,
					Runner:        m.Runner,
					ReadOnly:      m.ReadOnly,
					Origin:        s.lookupMacroOrigin(ctx, m.ID),
					Pinned:        m.Pinned,
					Params:        params,
					Steps:         steps,
					RunCount:      m.RunCount,
					SuccessCount:  m.SuccessCount,
					FailCount:     m.FailCount,
					LastUsedEpoch: m.LastUsedEpoch,
					parseErr:      parseErr,
				}
			}
		}
	}

	out := make([]resolvedMacro, 0, len(byName))
	for _, m := range byName {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Pinned != out[j].Pinned {
			return out[i].Pinned
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func (s *Server) recordMacroRunUsage(ctx context.Context, m resolvedMacro, allSucceeded bool) {
	if m.IsConfigGate || s.db == nil || strings.TrimSpace(m.ID) == "" || ctx.Err() != nil {
		return
	}
	epochScope := strings.TrimSpace(m.Scope)
	if epochScope == "" {
		epochScope = "global"
	}
	curEpoch, eerr := s.db.GetActivityEpoch(ctx, epochScope)
	if eerr != nil {
		if !errors.Is(eerr, context.Canceled) && !errors.Is(eerr, context.DeadlineExceeded) {
			log.Printf("mcp: get activity epoch for macro %s (%s): %v", m.ID, epochScope, eerr)
		}
		curEpoch = 0
	}
	nowUnix := s.clock.Now().Unix()
	if rerr := s.db.RecordToolMacroRun(ctx, m.ID, curEpoch, allSucceeded, nowUnix); rerr != nil {
		if !errors.Is(rerr, context.Canceled) && !errors.Is(rerr, context.DeadlineExceeded) {
			log.Printf("mcp: record tool_macro run %s: %v", m.ID, rerr)
		}
	}
	if uerr := s.db.RecordKnowledgeItemUsage(ctx, "macro:"+m.ID, curEpoch, false, false, true, allSucceeded, !allSucceeded, nowUnix); uerr != nil {
		if !errors.Is(uerr, db.ErrKnowledgeItemNotFound) && !errors.Is(uerr, context.Canceled) && !errors.Is(uerr, context.DeadlineExceeded) {
			log.Printf("mcp: record knowledge_item usage for macro:%s: %v", m.ID, uerr)
		}
	}
}

func (s *Server) toolMacro(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	var args struct {
		Action string            `json:"action"`
		Name   string            `json:"name,omitempty"`
		Args   map[string]string `json:"args,omitempty"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return "ace_macro: " + err.Error(), true
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	switch action {
	case "list", "inspect", "run":
	default:
		return fmt.Sprintf("ace_macro: invalid action %q (want list, inspect, or run)", args.Action), true
	}

	state.mu.Lock()
	pctx := state.Policy
	isSwarm := state.IsSwarmWorker
	profileEditMode := state.Profile.EditStrategy.Mode
	state.mu.Unlock()

	strictReadOnly := isSwarm ||
		pctx.Mode == "ask_plan" ||
		pctx.EditStrategyMode == edit.ModeReadOnly ||
		profileEditMode == edit.ModeReadOnly ||
		pctx.ConsecutiveGateFailures >= 3 ||
		pctx.ReplanRequired

	macros, err := s.resolveActiveMacros(ctx, pctx)
	if err != nil {
		return fmt.Sprintf("ace_macro: load macros: %v", err), true
	}

	if action == "list" {
		items := make([]macroListItem, 0, len(macros))
		for _, m := range macros {
			if strictReadOnly && !m.ReadOnly {
				continue
			}
			params := m.Params
			if params == nil {
				params = []policy.MacroParamSpec{}
			}
			items = append(items, macroListItem{
				Name:        m.Name,
				Description: m.Description,
				Runner:      m.Runner,
				ReadOnly:    m.ReadOnly,
				Origin:      m.Origin,
				Pinned:      m.Pinned,
				Params:      params,
				RunCount:    m.RunCount,
			})
		}
		b, merr := json.Marshal(map[string]any{"macros": items})
		if merr != nil {
			return fmt.Sprintf("ace_macro: marshal list: %v", merr), true
		}
		return string(b), false
	}

	name := strings.TrimSpace(args.Name)
	if name == "" {
		return fmt.Sprintf("ace_macro: name is required for %s", action), true
	}
	var target resolvedMacro
	found := false
	for _, m := range macros {
		if m.Name == name {
			target = m
			found = true
			break
		}
	}
	if !found {
		return fmt.Sprintf("ace_macro: macro %q not found", name), true
	}
	if target.parseErr != nil {
		return fmt.Sprintf("ace_macro: macro %q has invalid definition: %v", name, target.parseErr), true
	}

	if action == "inspect" {
		params := target.Params
		if params == nil {
			params = []policy.MacroParamSpec{}
		}
		steps := target.Steps
		if steps == nil {
			steps = []string{}
		}
		b, merr := json.Marshal(macroInspectResult{
			ID:            target.ID,
			Scope:         target.Scope,
			Name:          target.Name,
			Description:   target.Description,
			Runner:        target.Runner,
			ReadOnly:      target.ReadOnly,
			Origin:        target.Origin,
			Pinned:        target.Pinned,
			Params:        params,
			Steps:         steps,
			RunCount:      target.RunCount,
			SuccessCount:  target.SuccessCount,
			FailCount:     target.FailCount,
			LastUsedEpoch: target.LastUsedEpoch,
		})
		if merr != nil {
			return fmt.Sprintf("ace_macro: marshal inspect: %v", merr), true
		}
		return string(b), false
	}

	// action == "run"
	if strictReadOnly && !target.ReadOnly {
		return fmt.Sprintf("ace_macro: mutating macro %q is forbidden in read-only/swarm mode", target.Name), true
	}
	if len(target.Steps) == 0 {
		return fmt.Sprintf("ace_macro: macro %q has no steps", target.Name), true
	}
	switch target.Runner {
	case "shell":
	case "exec":
		if s.exec == nil {
			return "ace_macro: execution backend unavailable", true
		}
	default:
		return fmt.Sprintf("ace_macro: unsupported runner %q for macro %q", target.Runner, target.Name), true
	}

	// Validate and render every step BEFORE executing any step (0 executions on any rejection).
	renderCtx := pctx
	if isSwarm || profileEditMode == edit.ModeReadOnly {
		renderCtx.EditStrategyMode = edit.ModeReadOnly
	}
	renderedSteps := make([]string, len(target.Steps))
	for i, step := range target.Steps {
		rendered, verr := policy.RenderAndValidateMacroStep(s.policy, renderCtx, step, target.Params, args.Args, target.ReadOnly)
		if verr != nil {
			return fmt.Sprintf("ace_macro: step %d rejected: %v", i, verr), true
		}
		renderedSteps[i] = rendered
	}

	outputs := make([]string, 0, len(renderedSteps))
	allSucceeded := true
	recordStats := true

	for i, cmd := range renderedSteps {
		var stepOut string
		var stepErr bool
		switch target.Runner {
		case "shell":
			out, runErr := s.runShellCommand(ctx, pctx.WorktreePath, cmd)
			if runErr != nil {
				stepErr = true
				var exitErr *exec.ExitError
				if errors.As(runErr, &exitErr) {
					stepOut = fmt.Sprintf("[exit %d]\n%s", exitErr.ExitCode(), out)
				} else {
					stepOut = fmt.Sprintf("ace_macro: %v\n%s", runErr, out)
				}
			} else {
				stepOut = out
			}
		case "exec":
			backend := "default"
			lockClass := "light"
			if target.IsConfigGate {
				if target.GateBackend != "" {
					backend = target.GateBackend
				}
				if target.GateLockClass != "" {
					lockClass = target.GateLockClass
				}
			}
			sbPolicy, _ := s.effectiveSandboxPolicy(pctx.WorktreePath)
			res, rerr := s.exec.SubmitOrRun(ctx, ExecRequest{
				SessionID:    pctx.SessionID,
				WorktreePath: pctx.WorktreePath,
				Cmd:          cmd,
				Backend:      backend,
				LockClass:    lockClass,
				Sandbox:      sbPolicy,
			})
			if rerr != nil {
				recordStats = false
				allSucceeded = false
				stepErr = true
				if strings.TrimSpace(res.Output) != "" {
					stepOut = fmt.Sprintf("ace_macro: %v\n%s", rerr, res.Output)
				} else {
					stepOut = fmt.Sprintf("ace_macro: %v", rerr)
				}
			} else if res.Status == "detached_queued" || res.Status == "detached_running" {
				b, merr := json.Marshal(map[string]any{
					"status": res.Status,
					"job_id": res.JobID,
					"macro":  target.Name,
					"step":   i,
				})
				if merr != nil {
					return fmt.Sprintf("ace_macro: marshal detached result: %v", merr), true
				}
				return string(b), false
			} else if res.Status != "passed" {
				if res.Status != "failed" {
					recordStats = false
				}
				stepErr = true
				if res.Output == "" {
					stepOut = fmt.Sprintf("[status %s exit %d]", res.Status, res.ExitCode)
				} else {
					stepOut = res.Output
				}
			} else {
				stepOut = res.Output
			}
		}

		if len(renderedSteps) == 1 {
			outputs = append(outputs, stepOut)
		} else {
			outputs = append(outputs, fmt.Sprintf("[step %d/%d]\n%s", i+1, len(renderedSteps), stepOut))
		}
		if stepErr {
			allSucceeded = false
			break
		}
	}

	if recordStats {
		s.recordMacroRunUsage(ctx, target, allSucceeded)
	}
	return strings.Join(outputs, "\n"), !allSucceeded
}
