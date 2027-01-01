package swarm

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/ship"
)

const (
	maxVerifyFileBytes = 2 << 20 // 2 MiB mechanical verification read bound
	verifyLineWindow   = 5
)

var (
	seqRefRe = regexp.MustCompile(`(?i)(?:^|[^a-zA-Z0-9_])(?:seq\s*:\s*|#)(\d+)\b`)
	// Leading structured verdict in title, optionally preceded by a seq/finding reference and delimiter.
	titleLeadingVerdictRe = regexp.MustCompile(
		`(?i)^\s*(?:[\[\(]\s*)?(?:(?:(?:finding|entry)\s+)?(?:seq\s*:\s*|#)\d+\s*[-–—:|,)\]\(\[]*\s*)?(confirmed|confirm|refuted|refute|false[\s_-]+positive|dismissed)\b`,
	)
	// Explicit "verdict: <label>" marker anywhere in title or detail.
	explicitVerdictRe = regexp.MustCompile(
		`(?i)\bverdict\s*:\s*(confirmed|confirm|refuted|refute|false[\s_-]+positive|dismissed)\b`,
	)
	// Negated refutation phrases stripped before unanchored fallback keyword matching.
	negatedRefutePhraseRe = regexp.MustCompile(
		`(?i)\bnot\s+(?:a\s+)?(?:false[\s_-]+positive|refuted|refute|invalid|rejected|dismissed)\b`,
	)
	refuteSignals = []string{
		"refuted",
		"false positive",
		"false_positive",
		"false-positive",
		"dismissed",
		"not a bug",
	}
)

type parsedGoFile struct {
	fset *token.FileSet
	file *ast.File
}

type cachedDiskFile struct {
	content   string
	lines     []string
	truncated bool
	goAST     *parsedGoFile
	parsed    bool
}

type verifiedFinding struct {
	entry        mcp.SwarmBoardEntry
	normPath     string
	symbolBucket string
	displaySym   string
	normCat      string
	verifyStatus string
	anchorVerd   string
	adjSeq       int64
}

// SynthesizeDigest mechanically verifies findings against workspace files on disk,
// clusters duplicate findings using go/parser symbol buckets, applies anchor adjudications,
// detects workspace drift, and computes run-level telemetry and summary metrics.
// It returns the synthesized Digest and a map from finding entry seq to verification_status.
func SynthesizeDigest(
	ctx context.Context,
	run RunRow,
	members []MemberRow,
	entries []mcp.SwarmBoardEntry,
	preSctx SharedContext,
) (Digest, map[int64]string) {
	return SynthesizeDigestWithPolicy(ctx, run, members, entries, preSctx, nil)
}

// SynthesizeDigestWithPolicy behaves like SynthesizeDigest while consulting allowRead
// before opening any workspace file on disk. Denied files remain VerifyUnverified
// without being opened or leaking content-match verification results.
func SynthesizeDigestWithPolicy(
	ctx context.Context,
	run RunRow,
	members []MemberRow,
	entries []mcp.SwarmBoardEntry,
	preSctx SharedContext,
	allowRead func(absPath string) bool,
) (Digest, map[int64]string) {
	return SynthesizeDigestWithOptions(ctx, run, members, entries, preSctx, SynthesizeOptions{AllowRead: allowRead})
}

// SynthesizeOptions carries optional zero-cost accelerators for SynthesizeDigestWithOptions.
type SynthesizeOptions struct {
	// AllowRead, when non-nil, gates every workspace file open.
	AllowRead func(absPath string) bool
	// DeltaSnapshot optionally supplies a pre-captured ship.WorktreeDeltaSnapshot so Go
	// enclosing-symbol lookup reuses its bounded AST symbol cache instead of re-parsing each
	// .go file, and drift detection reuses its HEAD SHA instead of re-running git rev-parse.
	DeltaSnapshot *ship.WorktreeDeltaSnapshot
	// PreSnapshotFingerprint is the DeltaSnapshot.WorkspaceFingerprint captured before the
	// swarm run. When set, drift detection compares it against the current snapshot fingerprint
	// with zero git subprocesses.
	PreSnapshotFingerprint string
}

// SynthesizeDigestWithOptions behaves like SynthesizeDigestWithPolicy while optionally reusing
// a shared ship.WorktreeDeltaSnapshot for Go AST symbol lookup and workspace drift detection.
// Without a snapshot the behavior is identical to SynthesizeDigestWithPolicy.
func SynthesizeDigestWithOptions(
	ctx context.Context,
	run RunRow,
	members []MemberRow,
	entries []mcp.SwarmBoardEntry,
	preSctx SharedContext,
	opts SynthesizeOptions,
) (Digest, map[int64]string) {
	if ctx == nil {
		ctx = context.Background()
	}
	allowRead := opts.AllowRead
	worktreePath := strings.TrimSpace(run.WorktreePath)
	if worktreePath == "" {
		worktreePath = strings.TrimSpace(preSctx.WorktreePath)
	}
	// symbolSource resolves Go enclosing symbols, preferring the shared snapshot AST cache.
	symbolSource := newGoSymbolSource(opts.DeltaSnapshot, worktreePath)

	anchorMembers := make(map[string]bool)
	var (
		doneCount         int
		failedCount       int
		totalInputTokens  int64
		totalCachedTokens int64
		memberCostSum     float64
	)
	for _, m := range members {
		if m.RoleKind == RoleAnchor {
			anchorMembers[m.MemberID] = true
		}
		switch m.Status {
		case MemberDone:
			doneCount++
		case MemberFailed, MemberTimedOut, MemberCanceled:
			failedCount++
		}
		if m.InputTokens > 0 {
			totalInputTokens += m.InputTokens
		}
		if m.CachedInputTokens > 0 {
			totalCachedTokens += m.CachedInputTokens
		}
		if m.EstCostUSD > 0 {
			memberCostSum += m.EstCostUSD
		}
	}

	estCost := memberCostSum
	if estCost == 0 && run.EstCostUSD > 0 {
		estCost = run.EstCostUSD
	}
	var cacheHitRatio float64
	if totalInputTokens > 0 {
		cacheHitRatio = float64(totalCachedTokens) / float64(totalInputTokens)
		if cacheHitRatio < 0 {
			cacheHitRatio = 0
		} else if cacheHitRatio > 1 {
			cacheHitRatio = 1
		}
	}

	fileCache := make(map[string]*cachedDiskFile)
	verStatuses := make(map[int64]string)
	findings := make([]*verifiedFinding, 0)
	findingBySeq := make(map[int64]*verifiedFinding)
	var adjudications []mcp.SwarmBoardEntry

	for _, e := range entries {
		switch e.EntryKind {
		case EntryFinding:
			vf := verifyFindingEntry(worktreePath, e, run.DiffRef, fileCache, allowRead, symbolSource)
			findings = append(findings, vf)
			findingBySeq[e.Seq] = vf
			verStatuses[e.Seq] = vf.verifyStatus
		case EntryAdjudication:
			adjudications = append(adjudications, e)
		}
	}

	sawAnchorAdj := applyAdjudications(worktreePath, adjudications, anchorMembers, findings, findingBySeq, fileCache, allowRead, symbolSource)
	for _, vf := range findings {
		verStatuses[vf.entry.Seq] = vf.verifyStatus
	}

	consensus, rejected := clusterFindings(findings)
	notes, openQuestions := collectNotesAndQuestions(entries, worktreePath)

	var drifted bool
	var driftWarning string
	if worktreePath != "" && (strings.TrimSpace(preSctx.BaseHeadSHA) != "" || strings.TrimSpace(preSctx.DirtyFingerprint) != "") {
		curHead, curDirty := currentWorkspaceFingerprint(ctx, worktreePath, preSctx, opts)
		headChanged := strings.TrimSpace(preSctx.BaseHeadSHA) != "" && curHead != strings.TrimSpace(preSctx.BaseHeadSHA)
		dirtyChanged := strings.TrimSpace(preSctx.DirtyFingerprint) != "" && curDirty != strings.TrimSpace(preSctx.DirtyFingerprint)
		if headChanged || dirtyChanged {
			drifted = true
			switch {
			case headChanged && dirtyChanged:
				driftWarning = fmt.Sprintf("workspace drifted during swarm run: HEAD changed (%s -> %s) and working-tree fingerprint changed", preSctx.BaseHeadSHA, curHead)
			case headChanged:
				driftWarning = fmt.Sprintf("workspace drifted during swarm run: HEAD changed (%s -> %s)", preSctx.BaseHeadSHA, curHead)
			default:
				driftWarning = "workspace drifted during swarm run: working-tree files modified after pre-hydration snapshot"
			}
		}
	}

	anchorAdjudicated := run.AnchorAdjudicated || sawAnchorAdj
	digest := Digest{
		Status:            run.Status,
		MemberCount:       len(members),
		DoneCount:         doneCount,
		FailedCount:       failedCount,
		Quorum:            run.Quorum,
		AnchorAdjudicated: anchorAdjudicated,
		WorkspaceDrifted:  drifted,
		DriftWarning:      driftWarning,
		CacheHitRatio:     cacheHitRatio,
		EstCostUSD:        estCost,
		ConsensusFindings: consensus,
		RejectedFindings:  rejected,
		Notes:             notes,
		OpenQuestions:     openQuestions,
	}
	digest.Summary = buildDigestSummary(digest)
	// Only a non-drifted run may publish a workspace fingerprint: stamping a post-run
	// fingerprint onto a drifted swarm would let a downstream gate dedup against a
	// workspace state that no member ever reviewed.
	if worktreePath != "" && !drifted {
		// Best-effort post-run workspace fingerprint so downstream gates can compare it
		// against their own delta snapshot and skip duplicate review swarms.
		if snap, serr := ship.CaptureWorktreeDeltaSnapshot(ctx, worktreePath, ""); serr == nil && snap != nil {
			digest.WorkspaceFingerprint = snap.WorkspaceFingerprint
		}
	}
	return digest, verStatuses
}

func isReadAllowed(allowRead func(absPath string) bool, absPath, logicalPath string) bool {
	if allowRead == nil {
		return true
	}
	if !allowRead(absPath) {
		return false
	}
	if logicalPath != "" && logicalPath != absPath && !allowRead(logicalPath) {
		return false
	}
	return true
}

// extractDiffTargetRef derives the git tree-ish whose file contents are used for zero-token
// finding verification when a swarm run was configured with a diff_ref range such as
// "base..head" or "base...head". Unsafe or malformed refs yield "".
func extractDiffTargetRef(diffRef string) string {
	ref := strings.TrimSpace(diffRef)
	if ref == "" || !isSafeDiffRef(ref) {
		return ""
	}
	target := ref
	if idx := strings.LastIndex(ref, "..."); idx >= 0 {
		target = ref[idx+len("..."):]
	} else if idx := strings.LastIndex(ref, ".."); idx >= 0 {
		target = ref[idx+len(".."):]
	}
	target = strings.TrimSpace(target)
	if target == "" || strings.HasPrefix(target, "-") || strings.Contains(target, ":") ||
		diffRefHasControlChar(target) || !isSafeDiffRef(target) {
		return ""
	}
	return target
}

func diffRefHasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// isGitInternalPath reports whether a worktree-relative path addresses git internals.
func isGitInternalPath(normRel string) bool {
	for _, seg := range strings.Split(normRel, "/") {
		if strings.EqualFold(seg, ".git") {
			return true
		}
	}
	return false
}

// resolveWorktreeLogicalRelPath resolves rawPath relative to worktreePath without requiring
// the file to exist on disk, so findings about files that only exist in another git revision
// can still be verified. Empty paths, NUL bytes, parent traversal, escapes out of the
// worktree, and .git internals are rejected.
func resolveWorktreeLogicalRelPath(worktreePath, rawPath string) (logicalPath, normRel string, ok bool) {
	wt := strings.TrimSpace(worktreePath)
	raw := strings.TrimSpace(rawPath)
	if wt == "" || raw == "" || strings.ContainsRune(wt, 0) || strings.ContainsRune(raw, 0) {
		return "", "", false
	}
	if hasParentTraversalSegment(raw) {
		return "", "", false
	}
	absWT, err := filepath.Abs(wt)
	if err != nil {
		return "", "", false
	}
	root := absWT
	if canonWT, cerr := filepath.EvalSymlinks(absWT); cerr == nil {
		root = canonWT
	}

	var candidate string
	if filepath.IsAbs(raw) {
		cleaned := filepath.Clean(raw)
		if rel, inRoot := strictRelPath(root, cleaned); inRoot {
			candidate = filepath.Join(root, rel)
		} else if rel, inAbs := strictRelPath(absWT, cleaned); inAbs {
			candidate = filepath.Join(root, rel)
		} else {
			return "", "", false
		}
	} else {
		cleanedRel := filepath.Clean(raw)
		if cleanedRel == "." || cleanedRel == ".." || strings.HasPrefix(cleanedRel, ".."+string(filepath.Separator)) {
			return "", "", false
		}
		candidate = filepath.Join(root, cleanedRel)
	}

	rel, inside := strictRelPath(root, candidate)
	if !inside {
		return "", "", false
	}
	normRel = filepath.ToSlash(rel)
	if normRel == "" || isGitInternalPath(normRel) {
		return "", "", false
	}
	return candidate, normRel, true
}

// loadGitShowFile reads a file's bytes as of targetRef from git history for zero-token
// verification. The allowRead policy boundary is enforced BEFORE any git command runs so
// denied files (approvals.deny globs, secret material) can never be read out of history.
// Results are cached per (targetRef, normRel) including negative lookups.
func loadGitShowFile(
	worktreePath, targetRef, rawPath, absPath, logicalPath, normRel string,
	cache map[string]*cachedDiskFile,
	allowRead func(absPath string) bool,
) (cf *cachedDiskFile, gitNormRel string, allowed bool, ok bool) {
	if targetRef == "" || strings.TrimSpace(worktreePath) == "" {
		return nil, "", false, false
	}
	if logicalPath == "" || normRel == "" {
		logical, rel, resolved := resolveWorktreeLogicalRelPath(worktreePath, rawPath)
		if !resolved {
			return nil, "", false, false
		}
		logicalPath, normRel = logical, rel
	}
	if !isReadAllowed(allowRead, logicalPath, logicalPath) {
		return nil, normRel, false, false
	}
	if absPath != "" && !isReadAllowed(allowRead, absPath, logicalPath) {
		return nil, normRel, false, false
	}

	key := "git:" + targetRef + "\x00" + normRel
	if cached, seen := cache[key]; seen {
		if cached == nil {
			return nil, normRel, true, false
		}
		return cached, normRel, true, true
	}
	out, overflow, err := runBoundedGit(context.Background(), worktreePath, maxVerifyFileBytes, "show", targetRef+":"+normRel)
	if err != nil {
		cache[key] = nil
		return nil, normRel, true, false
	}
	loaded := &cachedDiskFile{
		content:   out,
		lines:     splitFileLines(out),
		truncated: overflow,
	}
	cache[key] = loaded
	return loaded, normRel, true, true
}

// applyCachedFileVerification derives verification status and enclosing-symbol bucket from a
// loaded file snapshot (working tree or git history).
func applyCachedFileVerification(vf *verifiedFinding, cf *cachedDiskFile, entry mcp.SwarmBoardEntry, symbols *goSymbolSource) {
	if cf.truncated && max(entry.LineStart, entry.LineEnd) > len(cf.lines) {
		vf.verifyStatus = VerifyUnverified
	} else {
		vf.verifyStatus = verifySnippetAndLines(cf, entry.LineStart, entry.LineEnd, entry.EvidenceSnippet)
	}
	goSym := symbols.enclosingSymbol(cf, vf.normPath, entry.LineStart)
	if goSym != "" {
		vf.displaySym = goSym
		vf.symbolBucket = goSym
	} else {
		vf.displaySym = strings.TrimSpace(entry.Symbol)
		vf.symbolBucket = resolveSymbolBucket(symbols, vf.normPath, cf, entry.LineStart, entry.Symbol)
	}
}

// verifyFindingViaGitShow retries verification against the diff_ref target revision when the
// working tree could not confirm the finding. Denied paths become VerifyUnverified without
// ever invoking git, so file contents cannot leak through a content-match oracle.
func verifyFindingViaGitShow(
	vf *verifiedFinding,
	worktreePath, diffRef, rawPath, absPath, logicalPath, normRel string,
	cache map[string]*cachedDiskFile,
	allowRead func(absPath string) bool,
	entry mcp.SwarmBoardEntry,
	symbols *goSymbolSource,
) {
	diskStatus := vf.verifyStatus
	if diskStatus != VerifyFileMissing && diskStatus != VerifySnippetMismatch {
		return
	}
	targetRef := extractDiffTargetRef(diffRef)
	if targetRef == "" {
		return
	}
	gitCF, gitNormRel, allowed, ok := loadGitShowFile(worktreePath, targetRef, rawPath, absPath, logicalPath, normRel, cache, allowRead)
	if !allowed {
		vf.verifyStatus = VerifyUnverified
		return
	}
	if !ok {
		return
	}
	probe := &verifiedFinding{
		entry:        entry,
		normPath:     gitNormRel,
		normCat:      vf.normCat,
		verifyStatus: VerifyUnverified,
	}
	applyCachedFileVerification(probe, gitCF, entry, symbols)
	switch {
	case probe.verifyStatus == VerifyVerified:
		vf.verifyStatus = VerifyVerified
		vf.normPath = gitNormRel
		vf.displaySym = probe.displaySym
		vf.symbolBucket = probe.symbolBucket
	case probe.verifyStatus == VerifyUnverified && diskStatus == VerifyFileMissing:
		// Truncated git blob: the path exists in the target revision but cannot be confirmed.
		vf.verifyStatus = VerifyUnverified
		vf.normPath = gitNormRel
	}
}

func verifyFindingEntry(worktreePath string, entry mcp.SwarmBoardEntry, diffRef string, cache map[string]*cachedDiskFile, allowRead func(absPath string) bool, symbols *goSymbolSource) *verifiedFinding {
	rawPath := strings.TrimSpace(entry.FilePath)
	vf := &verifiedFinding{
		entry:        entry,
		normCat:      normalizeCategory(entry.Category),
		verifyStatus: VerifyUnverified,
	}
	if rawPath == "" {
		vf.displaySym = strings.TrimSpace(entry.Symbol)
		vf.symbolBucket = resolveSymbolBucket(symbols, "", nil, entry.LineStart, entry.Symbol)
		return vf
	}
	if strings.TrimSpace(worktreePath) == "" {
		vf.normPath = normalizeFallbackPath(rawPath)
		vf.verifyStatus = VerifyUnverified
		vf.displaySym = strings.TrimSpace(entry.Symbol)
		vf.symbolBucket = resolveSymbolBucket(symbols, vf.normPath, nil, entry.LineStart, entry.Symbol)
		return vf
	}

	absPath, logicalPath, normRel, ok := resolveWorktreeFile(worktreePath, rawPath)
	if !ok {
		vf.normPath = normalizeFallbackPath(rawPath)
		vf.verifyStatus = VerifyFileMissing
		vf.displaySym = strings.TrimSpace(entry.Symbol)
		vf.symbolBucket = resolveSymbolBucket(symbols, vf.normPath, nil, entry.LineStart, entry.Symbol)
		verifyFindingViaGitShow(vf, worktreePath, diffRef, rawPath, "", "", "", cache, allowRead, entry, symbols)
		return vf
	}
	vf.normPath = normRel

	if !isReadAllowed(allowRead, absPath, logicalPath) {
		vf.verifyStatus = VerifyUnverified
		vf.displaySym = strings.TrimSpace(entry.Symbol)
		vf.symbolBucket = resolveSymbolBucket(symbols, vf.normPath, nil, entry.LineStart, entry.Symbol)
		return vf
	}

	cf, err := loadCachedDiskFile(absPath, cache)
	if err != nil {
		vf.verifyStatus = VerifyFileMissing
		vf.displaySym = strings.TrimSpace(entry.Symbol)
		vf.symbolBucket = resolveSymbolBucket(symbols, vf.normPath, nil, entry.LineStart, entry.Symbol)
		verifyFindingViaGitShow(vf, worktreePath, diffRef, rawPath, absPath, logicalPath, normRel, cache, allowRead, entry, symbols)
		return vf
	}

	applyCachedFileVerification(vf, cf, entry, symbols)
	if vf.verifyStatus == VerifySnippetMismatch {
		verifyFindingViaGitShow(vf, worktreePath, diffRef, rawPath, absPath, logicalPath, normRel, cache, allowRead, entry, symbols)
	}
	return vf
}

func verifySnippetAndLines(cf *cachedDiskFile, lineStart, lineEnd int, snippet string) string {
	maxLine := max(lineStart, lineEnd)
	if cf.truncated && maxLine > len(cf.lines) {
		return VerifyUnverified
	}
	if lineStart > len(cf.lines) {
		return VerifySnippetMismatch
	}
	trimmedSnippet := strings.TrimSpace(snippet)
	if trimmedSnippet == "" {
		return VerifyVerified
	}
	needle := normalizeWS(trimmedSnippet)
	if needle == "" {
		return VerifyVerified
	}

	var window string
	if lineStart <= 0 {
		window = cf.content
	} else {
		end := lineEnd
		if end < lineStart {
			end = lineStart
		}
		lo := lineStart - verifyLineWindow
		if lo < 1 {
			lo = 1
		}
		hi := end + verifyLineWindow
		if hi > len(cf.lines) {
			hi = len(cf.lines)
		}
		if lo > hi || lo < 1 || hi > len(cf.lines) {
			return VerifySnippetMismatch
		}
		window = strings.Join(cf.lines[lo-1:hi], "\n")
	}
	if strings.Contains(normalizeWS(window), needle) {
		return VerifyVerified
	}
	if cf.truncated && (lineStart <= 0 || maxLine >= len(cf.lines)) {
		return VerifyUnverified
	}
	return VerifySnippetMismatch
}

func hasParentTraversalSegment(p string) bool {
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
}

func strictRelPath(root, target string) (string, bool) {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return "", false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

func resolveWorktreeFile(worktreePath, rawPath string) (absPath, logicalPath, normRel string, ok bool) {
	wt := strings.TrimSpace(worktreePath)
	raw := strings.TrimSpace(rawPath)
	if wt == "" || raw == "" || strings.ContainsRune(wt, 0) || strings.ContainsRune(raw, 0) {
		return "", "", "", false
	}
	if hasParentTraversalSegment(raw) {
		return "", "", "", false
	}
	absWT, err := filepath.Abs(wt)
	if err != nil {
		return "", "", "", false
	}
	canonWT, err := filepath.EvalSymlinks(absWT)
	if err != nil {
		return "", "", "", false
	}

	var candidate string
	if filepath.IsAbs(raw) {
		cleaned := filepath.Clean(raw)
		if rel, inCanon := strictRelPath(canonWT, cleaned); inCanon {
			candidate = filepath.Join(canonWT, rel)
		} else if rel, inAbs := strictRelPath(absWT, cleaned); inAbs {
			candidate = filepath.Join(canonWT, rel)
		} else {
			return "", "", "", false
		}
	} else {
		cleanedRel := filepath.Clean(raw)
		if cleanedRel == "." || cleanedRel == ".." || strings.HasPrefix(cleanedRel, ".."+string(filepath.Separator)) {
			return "", "", "", false
		}
		candidate = filepath.Join(canonWT, cleanedRel)
	}

	canonTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", "", "", false
	}
	rel, inside := strictRelPath(canonWT, canonTarget)
	if !inside {
		return "", "", "", false
	}
	info, err := os.Stat(canonTarget)
	if err != nil || !info.Mode().IsRegular() {
		return "", "", "", false
	}
	return canonTarget, candidate, filepath.ToSlash(rel), true
}

func loadCachedDiskFile(absPath string, cache map[string]*cachedDiskFile) (*cachedDiskFile, error) {
	if cf, ok := cache[absPath]; ok {
		return cf, nil
	}
	data, truncated, err := readBoundedFile(absPath)
	if err != nil {
		return nil, err
	}
	content := string(data)
	cf := &cachedDiskFile{
		content:   content,
		lines:     splitFileLines(content),
		truncated: truncated,
	}
	cache[absPath] = cf
	return cf, nil
}

func readBoundedFile(absPath string) (data []byte, truncated bool, retErr error) {
	f, err := os.Open(absPath)
	if err != nil {
		return nil, false, err
	}
	fi, serr := f.Stat()
	if serr != nil {
		cerr := f.Close()
		return nil, false, errors.Join(serr, cerr)
	}
	if !fi.Mode().IsRegular() {
		cerr := f.Close()
		return nil, false, errors.Join(errors.New("swarm: non-regular file"), cerr)
	}
	raw, rerr := io.ReadAll(io.LimitReader(f, maxVerifyFileBytes+1))
	cerr := f.Close()
	if rerr != nil {
		return nil, false, errors.Join(rerr, cerr)
	}
	if cerr != nil {
		return nil, false, cerr
	}
	if len(raw) > maxVerifyFileBytes {
		truncated = true
		raw = raw[:maxVerifyFileBytes]
	}
	return raw, truncated, nil
}

func splitFileLines(content string) []string {
	if content == "" {
		return nil
	}
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	return strings.Split(norm, "\n")
}

func normalizeWS(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func normalizeFallbackPath(rawPath string) string {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return ""
	}
	p = strings.ReplaceAll(p, "\\", "/")
	cleaned := path.Clean(p)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func normalizeCategory(cat string) string {
	return strings.ToLower(strings.TrimSpace(cat))
}

func normalizeTitleKey(title string) string {
	return strings.ToLower(normalizeWS(title))
}

func resolveSymbolBucket(symbols *goSymbolSource, normPath string, cf *cachedDiskFile, lineStart int, rawSymbol string) string {
	if cf != nil && normPath != "" {
		if goSym := symbols.enclosingSymbol(cf, normPath, lineStart); goSym != "" {
			return goSym
		}
	}
	if sym := strings.TrimSpace(rawSymbol); sym != "" {
		return sym
	}
	if lineStart < 0 {
		lineStart = 0
	}
	return fmt.Sprintf("L%d", (lineStart/10)*10)
}

// goSymbolSource resolves the enclosing Go declaration name for a line. When a
// ship.WorktreeDeltaSnapshot is supplied its bounded, per-file cached AST symbol table answers
// the lookup so repeated synthesis passes never re-parse the same .go file; when the snapshot
// is absent, was captured for a different root, or does not cover the file, the historical
// go/parser lookup runs unchanged.
type goSymbolSource struct {
	snap *ship.WorktreeDeltaSnapshot
	root string
}

// newGoSymbolSource builds a snapshot-backed symbol source. It returns nil (which degrades to
// the go/parser path) when no snapshot is supplied, no worktree path is known, or the snapshot
// was captured for a different worktree root.
func newGoSymbolSource(snap *ship.WorktreeDeltaSnapshot, worktreePath string) *goSymbolSource {
	if snap == nil {
		return nil
	}
	snapRoot := strings.TrimSpace(snap.WorktreePath)
	wt := strings.TrimSpace(worktreePath)
	if snapRoot == "" || wt == "" {
		return nil
	}
	if filepath.Clean(snapRoot) != filepath.Clean(wt) {
		return nil
	}
	return &goSymbolSource{snap: snap, root: filepath.Clean(wt)}
}

// enclosingSymbol returns the enclosing Go declaration name for lineStart in normPath,
// preferring the snapshot symbol cache and falling back to go/parser parsing.
func (s *goSymbolSource) enclosingSymbol(cf *cachedDiskFile, normPath string, lineStart int) string {
	if s != nil && s.snap != nil && cf != nil && lineStart > 0 {
		if sym := s.snapshotSymbol(normPath, lineStart); sym != "" {
			return sym
		}
	}
	return extractGoEnclosingSymbol(cf, normPath, lineStart)
}

// snapshotSymbol maps normPath onto a snapshot-relative path and returns the name of the Go
// declaration covering lineStart. Any snapshot rejection (unsafe path, non-Go file, missing or
// oversized file, parse failure) returns "" so the caller falls back to go/parser.
func (s *goSymbolSource) snapshotSymbol(normPath string, lineStart int) string {
	rel, ok := s.relativePath(normPath)
	if !ok {
		return ""
	}
	syms, err := s.snap.SymbolsForGoFile(rel)
	if err != nil {
		return ""
	}
	for _, sym := range syms {
		if lineStart >= sym.StartLine && lineStart <= sym.EndLine {
			return sym.Name
		}
	}
	return ""
}

// relativePath converts a workspace-relative (or worktree-absolute) path into the slash path
// the snapshot expects. Paths escaping the worktree root are rejected.
func (s *goSymbolSource) relativePath(normPath string) (string, bool) {
	p := strings.TrimSpace(normPath)
	if p == "" {
		return "", false
	}
	if filepath.IsAbs(p) {
		rel, err := filepath.Rel(s.root, p)
		if err != nil {
			return "", false
		}
		p = rel
	}
	p = filepath.ToSlash(filepath.Clean(filepath.FromSlash(p)))
	p = strings.TrimPrefix(p, "./")
	if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return "", false
	}
	return p, true
}

// currentWorkspaceFingerprint returns the HEAD SHA and dirty fingerprint used for post-run
// drift detection. With a DeltaSnapshot the snapshot HEAD replaces the git rev-parse
// subprocess, and a pre-run snapshot fingerprint replaces the legacy status/diff digest with
// zero git calls; every other combination falls back to ComputeWorkspaceFingerprint so drift
// detection stays byte-identical to the legacy behavior.
func currentWorkspaceFingerprint(ctx context.Context, worktreePath string, preSctx SharedContext, opts SynthesizeOptions) (string, string) {
	if opts.DeltaSnapshot != nil {
		head := strings.TrimSpace(opts.DeltaSnapshot.HeadSHA)
		if strings.TrimSpace(opts.PreSnapshotFingerprint) != "" {
			return head, strings.TrimSpace(opts.DeltaSnapshot.WorkspaceFingerprint)
		}
		if strings.TrimSpace(preSctx.DirtyFingerprint) == "" {
			return head, ""
		}
		_, dirty := ComputeWorkspaceFingerprint(ctx, worktreePath)
		return head, dirty
	}
	return ComputeWorkspaceFingerprint(ctx, worktreePath)
}

func extractGoEnclosingSymbol(cf *cachedDiskFile, normPath string, lineStart int) string {
	if cf == nil || lineStart <= 0 || !strings.HasSuffix(strings.ToLower(normPath), ".go") {
		return ""
	}
	if !cf.parsed {
		cf.parsed = true
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, normPath, cf.content, 0)
		if err == nil && file != nil {
			cf.goAST = &parsedGoFile{fset: fset, file: file}
		}
	}
	if cf.goAST == nil {
		return ""
	}
	fset := cf.goAST.fset
	for _, decl := range cf.goAST.file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			start := fset.Position(d.Pos()).Line
			end := fset.Position(d.End()).Line
			if lineStart >= start && lineStart <= end {
				if d.Recv != nil && len(d.Recv.List) > 0 {
					recv := formatReceiverType(d.Recv.List[0].Type)
					if recv != "" {
						return recv + "." + d.Name.Name
					}
				}
				return d.Name.Name
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch sp := spec.(type) {
				case *ast.TypeSpec:
					start := fset.Position(sp.Pos()).Line
					end := fset.Position(sp.End()).Line
					if lineStart >= start && lineStart <= end {
						return sp.Name.Name
					}
				case *ast.ValueSpec:
					start := fset.Position(sp.Pos()).Line
					end := fset.Position(sp.End()).Line
					if lineStart >= start && lineStart <= end && len(sp.Names) > 0 {
						return sp.Names[0].Name
					}
				}
			}
			if len(d.Specs) == 1 {
				start := fset.Position(d.Pos()).Line
				end := fset.Position(d.End()).Line
				if lineStart >= start && lineStart <= end {
					switch sp := d.Specs[0].(type) {
					case *ast.TypeSpec:
						return sp.Name.Name
					case *ast.ValueSpec:
						if len(sp.Names) > 0 {
							return sp.Names[0].Name
						}
					}
				}
			}
		}
	}
	return ""
}

func formatReceiverType(expr ast.Expr) string {
	if star, ok := expr.(*ast.StarExpr); ok {
		if base := baseTypeName(star.X); base != "" {
			return "(*" + base + ")"
		}
		return ""
	}
	return baseTypeName(expr)
}

func baseTypeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.IndexExpr:
		return baseTypeName(e.X)
	case *ast.IndexListExpr:
		return baseTypeName(e.X)
	case *ast.SelectorExpr:
		return e.Sel.Name
	default:
		return ""
	}
}

func applyAdjudications(
	worktreePath string,
	adjudications []mcp.SwarmBoardEntry,
	anchorMembers map[string]bool,
	findings []*verifiedFinding,
	findingBySeq map[int64]*verifiedFinding,
	fileCache map[string]*cachedDiskFile,
	allowRead func(absPath string) bool,
	symbols *goSymbolSource,
) bool {
	if len(adjudications) == 0 {
		return false
	}
	ordered := make([]mcp.SwarmBoardEntry, 0, len(adjudications))
	sawAnchorAdj := false
	for _, adj := range adjudications {
		if !anchorMembers[adj.MemberID] {
			ordered = append(ordered, adj)
		}
	}
	for _, adj := range adjudications {
		if anchorMembers[adj.MemberID] {
			sawAnchorAdj = true
			ordered = append(ordered, adj)
		}
	}

	for _, adj := range ordered {
		verdict := classifyAdjudicationVerdict(adj.Title, adj.Detail)
		targetStatus := VerifyConfirmed
		if verdict == "refuted" {
			targetStatus = VerifyRefuted
		}

		matched := make([]*verifiedFinding, 0)
		seenMatched := make(map[int64]bool)
		addMatch := func(vf *verifiedFinding) {
			if vf == nil || seenMatched[vf.entry.Seq] {
				return
			}
			seenMatched[vf.entry.Seq] = true
			matched = append(matched, vf)
		}

		for _, refSeq := range extractExplicitSeqRefs(adj.Title + "\n" + adj.Detail) {
			if vf, ok := findingBySeq[refSeq]; ok {
				addMatch(vf)
			}
		}

		if len(matched) == 0 && strings.TrimSpace(adj.FilePath) != "" {
			adjNormPath := normalizeFallbackPath(adj.FilePath)
			var cf *cachedDiskFile
			if absPath, logicalPath, normRel, ok := resolveWorktreeFile(worktreePath, adj.FilePath); ok {
				adjNormPath = normRel
				if isReadAllowed(allowRead, absPath, logicalPath) {
					if loaded, lerr := loadCachedDiskFile(absPath, fileCache); lerr == nil {
						cf = loaded
					}
				}
			}
			adjSym := resolveSymbolBucket(symbols, adjNormPath, cf, adj.LineStart, adj.Symbol)
			adjCat := normalizeCategory(adj.Category)

			for _, vf := range findings {
				if vf.normPath != adjNormPath {
					continue
				}
				if vf.symbolBucket != adjSym {
					continue
				}
				if adjCat != "" && vf.normCat != adjCat {
					continue
				}
				addMatch(vf)
			}

			if len(matched) == 0 && adj.LineStart > 0 {
				for _, vf := range findings {
					if vf.normPath != adjNormPath || vf.entry.LineStart <= 0 {
						continue
					}
					if absInt(vf.entry.LineStart-adj.LineStart) <= verifyLineWindow {
						addMatch(vf)
					}
				}
			}
		}

		for _, vf := range matched {
			vf.anchorVerd = verdict
			vf.verifyStatus = targetStatus
			vf.adjSeq = adj.Seq
		}
	}
	return sawAnchorAdj
}

func extractExplicitSeqRefs(text string) []int64 {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	matches := seqRefRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]int64, 0, len(matches))
	seen := make(map[int64]bool, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		v, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil || v <= 0 || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func classifyVerdictToken(tok string) string {
	switch strings.ToLower(normalizeWS(tok)) {
	case "confirmed", "confirm":
		return "confirmed"
	default:
		return "refuted"
	}
}

func classifyAdjudicationVerdict(title, detail string) string {
	if m := titleLeadingVerdictRe.FindStringSubmatch(title); len(m) >= 2 {
		return classifyVerdictToken(m[1])
	}
	if m := explicitVerdictRe.FindStringSubmatch(title); len(m) >= 2 {
		return classifyVerdictToken(m[1])
	}
	if m := explicitVerdictRe.FindStringSubmatch(detail); len(m) >= 2 {
		return classifyVerdictToken(m[1])
	}
	combined := strings.ToLower(normalizeWS(title + " " + detail))
	sanitized := normalizeWS(negatedRefutePhraseRe.ReplaceAllString(combined, " "))
	for _, sig := range refuteSignals {
		if strings.Contains(sanitized, sig) {
			return "refuted"
		}
	}
	return "confirmed"
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

type findingClusterKey struct {
	filePath     string
	symbolOrName string
	category     string
}

func severityRank(sev string) int {
	switch strings.TrimSpace(sev) {
	case "P0":
		return 4
	case "P1":
		return 3
	case "P2":
		return 2
	case "info":
		return 1
	default:
		return 0
	}
}

func confidenceRank(conf string) int {
	switch strings.ToLower(strings.TrimSpace(conf)) {
	case "high":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	default:
		return 0
	}
}

func verifyStatusRank(st string) int {
	switch st {
	case VerifyConfirmed:
		return 5
	case VerifyVerified:
		return 4
	case VerifyUnverified:
		return 3
	case VerifySnippetMismatch:
		return 2
	case VerifyFileMissing:
		return 1
	case VerifyRefuted:
		return 0
	default:
		return 0
	}
}

func clusterFindings(findings []*verifiedFinding) (consensus []ConsensusFinding, rejected []ConsensusFinding) {
	consensus = make([]ConsensusFinding, 0)
	if len(findings) == 0 {
		return consensus, nil
	}

	type clusterAcc struct {
		items []*verifiedFinding
	}
	byKey := make(map[findingClusterKey]*clusterAcc)
	order := make([]findingClusterKey, 0)

	for _, vf := range findings {
		var key findingClusterKey
		if vf.normPath != "" {
			key = findingClusterKey{
				filePath:     vf.normPath,
				symbolOrName: vf.symbolBucket,
				category:     vf.normCat,
			}
		} else {
			key = findingClusterKey{
				filePath:     "",
				symbolOrName: normalizeTitleKey(vf.entry.Title),
				category:     vf.normCat,
			}
		}
		acc, ok := byKey[key]
		if !ok {
			acc = &clusterAcc{}
			byKey[key] = acc
			order = append(order, key)
		}
		acc.items = append(acc.items, vf)
	}

	for _, key := range order {
		acc := byKey[key]
		cf := buildConsensusFinding(acc.items)
		isRejected := cf.AnchorVerdict == "refuted" ||
			(cf.AnchorVerdict != "confirmed" &&
				(cf.VerificationStatus == VerifyFileMissing || cf.VerificationStatus == VerifySnippetMismatch))
		if isRejected {
			rejected = append(rejected, cf)
		} else {
			consensus = append(consensus, cf)
		}
	}

	sortConsensusFindings(consensus)
	sortConsensusFindings(rejected)
	return consensus, rejected
}

func buildConsensusFinding(items []*verifiedFinding) ConsensusFinding {
	memberSet := make(map[string]bool, len(items))
	memberIDs := make([]string, 0, len(items))
	seqs := make([]int64, 0, len(items))

	var (
		bestSev        string
		bestCat        string
		bestFile       string
		bestLineStart  int
		bestLineEnd    int
		bestSymbol     string
		bestTitle      string
		bestDetail     string
		bestDetailRank int
		bestFix        string
		bestFixRank    int
		bestConf       string
		anchorVerdict  string
		latestAdjSeq   int64
		bestMechStatus string
		bestMechRank   = -1
	)

	for _, vf := range items {
		e := vf.entry
		if mid := strings.TrimSpace(e.MemberID); mid != "" && !memberSet[mid] {
			memberSet[mid] = true
			memberIDs = append(memberIDs, mid)
		}
		seqs = append(seqs, e.Seq)

		if severityRank(e.Severity) > severityRank(bestSev) {
			bestSev = strings.TrimSpace(e.Severity)
		}
		if bestCat == "" && strings.TrimSpace(e.Category) != "" {
			bestCat = strings.TrimSpace(e.Category)
		}
		if bestFile == "" && vf.normPath != "" {
			bestFile = vf.normPath
		}
		if e.LineStart > 0 && (bestLineStart == 0 || e.LineStart < bestLineStart) {
			bestLineStart = e.LineStart
		}
		if e.LineEnd > bestLineEnd {
			bestLineEnd = e.LineEnd
		}
		if bestSymbol == "" && vf.displaySym != "" {
			bestSymbol = vf.displaySym
		}
		if confidenceRank(e.Confidence) > confidenceRank(bestConf) {
			bestConf = strings.ToLower(strings.TrimSpace(e.Confidence))
		}
		if bestTitle == "" && strings.TrimSpace(e.Title) != "" {
			bestTitle = strings.TrimSpace(e.Title)
		}

		entryRank := confidenceRank(e.Confidence)*10 + verifyStatusRank(vf.verifyStatus)
		if det := strings.TrimSpace(e.Detail); det != "" {
			if bestDetail == "" || entryRank > bestDetailRank || (entryRank == bestDetailRank && len(det) > len(bestDetail)) {
				bestDetail = det
				bestDetailRank = entryRank
				if t := strings.TrimSpace(e.Title); t != "" {
					bestTitle = t
				}
			}
		}
		if fix := strings.TrimSpace(e.SuggestedFix); fix != "" {
			if bestFix == "" || entryRank > bestFixRank || (entryRank == bestFixRank && len(fix) > len(bestFix)) {
				bestFix = fix
				bestFixRank = entryRank
			}
		}

		if vf.anchorVerd != "" {
			if anchorVerdict == "" || vf.adjSeq >= latestAdjSeq {
				anchorVerdict = vf.anchorVerd
				latestAdjSeq = vf.adjSeq
			}
		}
		if r := verifyStatusRank(vf.verifyStatus); r > bestMechRank {
			bestMechRank = r
			bestMechStatus = vf.verifyStatus
		}
	}

	sort.Strings(memberIDs)
	slices.Sort(seqs)
	if bestLineEnd > 0 && bestLineEnd < bestLineStart {
		bestLineEnd = bestLineStart
	}
	if bestTitle == "" && bestDetail != "" {
		bestTitle = bestDetail
	}

	finalVerStatus := bestMechStatus
	switch anchorVerdict {
	case "refuted":
		finalVerStatus = VerifyRefuted
	case "confirmed":
		finalVerStatus = VerifyConfirmed
	}
	if finalVerStatus == "" {
		finalVerStatus = VerifyUnverified
	}

	return ConsensusFinding{
		Severity:           bestSev,
		Category:           bestCat,
		FilePath:           bestFile,
		LineStart:          bestLineStart,
		LineEnd:            bestLineEnd,
		Symbol:             bestSymbol,
		Title:              bestTitle,
		Detail:             bestDetail,
		SuggestedFix:       bestFix,
		Confidence:         bestConf,
		VerificationStatus: finalVerStatus,
		AnchorVerdict:      anchorVerdict,
		MemberIDs:          memberIDs,
		EntrySeqs:          seqs,
		AgreementCount:     len(memberIDs),
	}
}

func sortConsensusFindings(list []ConsensusFinding) {
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if ra, rb := severityRank(a.Severity), severityRank(b.Severity); ra != rb {
			return ra > rb
		}
		aConf := a.AnchorVerdict == "confirmed"
		bConf := b.AnchorVerdict == "confirmed"
		if aConf != bConf {
			return aConf
		}
		if a.AgreementCount != b.AgreementCount {
			return a.AgreementCount > b.AgreementCount
		}
		if a.FilePath != b.FilePath {
			return a.FilePath < b.FilePath
		}
		if a.LineStart != b.LineStart {
			return a.LineStart < b.LineStart
		}
		if a.Symbol != b.Symbol {
			return a.Symbol < b.Symbol
		}
		return a.Title < b.Title
	})
}

func normalizeQuestionTitle(raw string) string {
	s := strings.ToLower(normalizeWS(raw))
	for {
		trimmed := s
		for _, pfx := range []string{"re:", "answer:", "ans:", "a:"} {
			if strings.HasPrefix(trimmed, pfx) {
				trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, pfx))
			}
		}
		if trimmed == s {
			break
		}
		s = trimmed
	}
	return s
}

func formatBoardSummaryLine(e mcp.SwarmBoardEntry) string {
	title := strings.TrimSpace(e.Title)
	detail := strings.TrimSpace(e.Detail)
	var body string
	switch {
	case title != "" && detail != "" && title != detail:
		body = title + ": " + detail
	case title != "":
		body = title
	default:
		body = detail
	}
	if body == "" {
		return ""
	}
	if mid := strings.TrimSpace(e.MemberID); mid != "" {
		return fmt.Sprintf("[%s] %s", mid, body)
	}
	return body
}

func collectNotesAndQuestions(entries []mcp.SwarmBoardEntry, worktreePath string) (notes []string, openQuestions []string) {
	var (
		questions []mcp.SwarmBoardEntry
		answers   []mcp.SwarmBoardEntry
		seenNotes = make(map[string]bool)
	)
	for _, e := range entries {
		switch e.EntryKind {
		case EntryNote:
			line := formatBoardSummaryLine(e)
			if line != "" && !seenNotes[line] {
				seenNotes[line] = true
				notes = append(notes, line)
			}
		case EntryQuestion:
			questions = append(questions, e)
		case EntryAnswer:
			answers = append(answers, e)
		}
	}
	if len(questions) == 0 {
		return notes, nil
	}

	normEntryPath := func(raw string) string {
		if _, _, rel, ok := resolveWorktreeFile(worktreePath, raw); ok {
			return rel
		}
		return normalizeFallbackPath(raw)
	}

	answered := make(map[int64]bool, len(questions))
	for _, ans := range answers {
		matchedExplicit := false
		for _, refSeq := range extractExplicitSeqRefs(ans.Title + "\n" + ans.Detail) {
			for _, q := range questions {
				if q.Seq == refSeq {
					answered[q.Seq] = true
					matchedExplicit = true
				}
			}
		}
		if matchedExplicit {
			continue
		}
		ansTitle := normalizeQuestionTitle(ans.Title)
		ansPath := normEntryPath(ans.FilePath)
		for _, q := range questions {
			if answered[q.Seq] {
				continue
			}
			qTitle := normalizeQuestionTitle(q.Title)
			if ansTitle != "" && qTitle != "" && ansTitle == qTitle {
				answered[q.Seq] = true
				continue
			}
			qPath := normEntryPath(q.FilePath)
			if ansPath != "" && qPath != "" && ansPath == qPath && ans.Seq > q.Seq {
				if ans.LineStart <= 0 || q.LineStart <= 0 || absInt(ans.LineStart-q.LineStart) <= verifyLineWindow {
					answered[q.Seq] = true
				}
			}
		}
	}

	seenQ := make(map[string]bool)
	for _, q := range questions {
		if answered[q.Seq] {
			continue
		}
		line := formatBoardSummaryLine(q)
		if line != "" && !seenQ[line] {
			seenQ[line] = true
			openQuestions = append(openQuestions, line)
		}
	}
	return notes, openQuestions
}

func buildDigestSummary(d Digest) string {
	var p0, p1 int
	for _, f := range d.ConsensusFindings {
		switch f.Severity {
		case "P0":
			p0++
		case "P1":
			p1++
		}
	}
	var parts []string
	parts = append(parts, fmt.Sprintf("Swarm completed %d/%d members (quorum %d)", d.DoneCount, d.MemberCount, d.Quorum))
	if len(d.ConsensusFindings) > 0 {
		parts = append(parts, fmt.Sprintf("%d consensus findings (P0=%d, P1=%d)", len(d.ConsensusFindings), p0, p1))
	} else {
		parts = append(parts, "0 consensus findings")
	}
	if len(d.RejectedFindings) > 0 {
		parts = append(parts, fmt.Sprintf("%d rejected", len(d.RejectedFindings)))
	}
	if d.AnchorAdjudicated {
		parts = append(parts, "anchor adjudicated")
	}
	if skip := strings.TrimSpace(d.AnchorSkipReason); skip != "" {
		parts = append(parts, skip)
	}
	if d.WorkspaceDrifted {
		parts = append(parts, "workspace drift detected")
	}
	return strings.Join(parts, "; ") + "."
}
