package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
)

const (
	// maxSearchFileBytes bounds the size of a single file ace_search will scan.
	maxSearchFileBytes = 2 * 1024 * 1024
	// defaultSearchMaxResults is the default cap on emitted result lines.
	defaultSearchMaxResults = 50
	// maxSearchMaxResults caps the caller-supplied max_results parameter.
	maxSearchMaxResults = 200
	// maxSearchContextLines caps the caller-supplied context_lines parameter.
	maxSearchContextLines = 3
	// maxSearchScannedFiles bounds how many candidate files a single ace_search call
	// visits so an unbounded worktree can never pin the request goroutine.
	maxSearchScannedFiles = 20000
)

// searchSkipDirs are directory names ace_search never descends into.
var searchSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"target":       true,
	"result":       true,
}

type searchArgs struct {
	Pattern        string `json:"pattern"`
	Path           string `json:"path"`
	Glob           string `json:"glob"`
	Regexp         bool   `json:"regexp"`
	CaseSensitive  *bool  `json:"case_sensitive"`
	ContextLines   int    `json:"context_lines"`
	MaxResults     int    `json:"max_results"`
	Mode           string `json:"mode"`
	FileType       string `json:"file_type"`
	IncludeIgnored bool   `json:"include_ignored"`
}

// searchFileTypeRe validates caller-supplied ripgrep --type names before they reach argv.
var searchFileTypeRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,32}$`)

// searchFileTypeExts maps common rg file types to extensions for the pure-Go fallback.
var searchFileTypeExts = map[string][]string{
	"go":   {".go"},
	"nix":  {".nix"},
	"rust": {".rs"},
	"rs":   {".rs"},
	"js":   {".js", ".jsx", ".mjs", ".cjs"},
	"ts":   {".ts", ".tsx", ".mts", ".cts"},
	"py":   {".py"},
	"md":   {".md", ".markdown"},
	"json": {".json"},
	"toml": {".toml"},
	"yaml": {".yaml", ".yml"},
	"sh":   {".sh", ".bash", ".zsh"},
	"html": {".html", ".htm"},
	"css":  {".css"},
	"java": {".java"},
	"c":    {".c", ".h"},
	"cpp":  {".cpp", ".cc", ".cxx", ".hpp", ".hh", ".hxx"},
	"sql":  {".sql"},
}

// toolSearch implements the built-in read-only ace_search tool: a pure-Go, zero-dependency
// worktree scanner that never follows symlinks and authorizes every candidate file through
// Policy Broker before reading it or including its path in the output. It honors ctx
// cancellation (checked before any work and at the top of every walked entry) and caps the
// number of visited files at maxSearchScannedFiles.
func (s *Server) toolSearch(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	if cerr := searchContextErr(ctx); cerr != nil {
		return fmt.Sprintf("ace_search: cancelled: %v", cerr), true
	}
	var args searchArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}
	mode := args.Mode
	switch mode {
	case "":
		mode = "matches"
	case "matches", "files", "count":
	default:
		return fmt.Sprintf("ace_search: invalid mode %q (want matches, files, or count)", args.Mode), true
	}
	fileType := strings.TrimSpace(args.FileType)
	if fileType != "" && !searchFileTypeRe.MatchString(fileType) {
		return fmt.Sprintf("ace_search: invalid file_type %q", args.FileType), true
	}
	pattern := args.Pattern
	globPat := strings.TrimSpace(args.Glob)
	if pattern == "" && globPat == "" {
		return "ace_search: pattern or glob is required", true
	}
	if globPat != "" {
		if err := glob.ValidateGlob(globPat); err != nil {
			return fmt.Sprintf("ace_search: invalid glob %q: %v", globPat, err), true
		}
	}
	if args.ContextLines < 0 || args.ContextLines > maxSearchContextLines {
		return fmt.Sprintf("ace_search: context_lines must be in 0..%d (got %d)", maxSearchContextLines, args.ContextLines), true
	}
	maxResults := args.MaxResults
	if maxResults == 0 {
		maxResults = defaultSearchMaxResults
	}
	if maxResults < 1 || maxResults > maxSearchMaxResults {
		return fmt.Sprintf("ace_search: max_results must be in 1..%d (got %d)", maxSearchMaxResults, args.MaxResults), true
	}
	caseSensitive := true
	if args.CaseSensitive != nil {
		caseSensitive = *args.CaseSensitive
	}
	matcher, merr := newSearchMatcher(pattern, args.Regexp, caseSensitive)
	if merr != nil {
		return merr.Error(), true
	}

	state.mu.Lock()
	pctx := state.Policy
	state.mu.Unlock()

	if strings.TrimSpace(pctx.WorktreePath) == "" {
		return "ace_search: session worktree path is unavailable", true
	}
	relRoot := strings.TrimSpace(args.Path)
	if relRoot == "" {
		relRoot = "."
	}
	if err := s.policy.CheckPathAccess(pctx, relRoot, policy.AccessRead); err != nil {
		return err.Error(), true
	}
	canonWT, err := s.policy.ResolveCanonicalPath("", pctx.WorktreePath)
	if err != nil {
		return fmt.Sprintf("ace_search: %v", err), true
	}
	canonRoot, err := s.policy.ResolveCanonicalPath(pctx.WorktreePath, relRoot)
	if err != nil {
		return fmt.Sprintf("ace_search: %v", err), true
	}
	relToWT, rerr := filepath.Rel(canonWT, canonRoot)
	if rerr != nil || relToWT == ".." || strings.HasPrefix(relToWT, ".."+string(filepath.Separator)) || filepath.IsAbs(relToWT) {
		return fmt.Sprintf("ace_search: path %q is outside the session worktree", relRoot), true
	}
	info, serr := os.Lstat(canonRoot)
	if serr != nil {
		return fmt.Sprintf("ace_search: %v", serr), true
	}
	if !info.IsDir() {
		return fmt.Sprintf("ace_search: %q is not a directory", relRoot), true
	}

	if rgBin := s.resolveRGBin(); rgBin != "" {
		return s.searchWithRG(ctx, pctx, rgBin, searchRGRequest{
			pattern:        pattern,
			mode:           mode,
			fileType:       fileType,
			globPat:        globPat,
			useRegexp:      args.Regexp,
			caseSensitive:  caseSensitive,
			contextLines:   args.ContextLines,
			maxResults:     maxResults,
			includeIgnored: args.IncludeIgnored,
			canonWT:        canonWT,
			relToWT:        filepath.ToSlash(relToWT),
		})
	}

	var allowedExts []string
	if fileType != "" {
		exts, ok := searchFileTypeExts[fileType]
		if !ok {
			return fmt.Sprintf("ace_search: unsupported file_type %q", fileType), true
		}
		allowedExts = exts
	}

	results := make([]string, 0, maxResults)
	truncated := false
	scanned := 0
	scanCapped := false
	var cancelErr error
	appendResult := func(line string) bool {
		if len(results) >= maxResults {
			return false
		}
		results = append(results, line)
		return true
	}

	walkErr := filepath.WalkDir(canonRoot, func(p string, d fs.DirEntry, werr error) error {
		if cerr := searchContextErr(ctx); cerr != nil {
			cancelErr = cerr
			return fs.SkipAll
		}
		if werr != nil {
			return nil
		}
		if d.IsDir() {
			if p != canonRoot && searchSkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		// Symlinks are never followed: an escaping link can neither be read nor leak its path.
		if d.Type()&os.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		relPath, perr := filepath.Rel(canonWT, p)
		if perr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(relPath)
		if relSlash == "." || relSlash == ".." || strings.HasPrefix(relSlash, "../") {
			return nil
		}
		scanned++
		if scanned > maxSearchScannedFiles {
			scanCapped = true
			return fs.SkipAll
		}
		if s.policy.CheckPathAccess(pctx, relSlash, policy.AccessRead) != nil {
			return nil
		}
		if globPat != "" {
			ok, gerr := glob.MatchGlobstar(globPat, relSlash)
			if gerr != nil || !ok {
				return nil
			}
		}
		if len(allowedExts) > 0 && !hasSearchExt(relSlash, allowedExts) {
			return nil
		}
		if pattern == "" {
			if !appendResult(relSlash) {
				truncated = true
				return fs.SkipAll
			}
			return nil
		}
		fi, ierr := d.Info()
		if ierr != nil || fi.Size() > maxSearchFileBytes {
			return nil
		}
		data, derr := os.ReadFile(p)
		if derr != nil {
			return nil
		}
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			return nil
		}
		lines := splitSearchLines(string(data))
		hits := matcher.matchLines(lines)
		if len(hits) == 0 {
			return nil
		}
		if mode == "files" {
			if !appendResult(relSlash) {
				truncated = true
				return fs.SkipAll
			}
			return nil
		}
		if mode == "count" {
			cnt := matcher.countMatches(lines)
			if cnt <= 0 {
				return nil
			}
			if !appendResult(fmt.Sprintf("%s:%d", relSlash, cnt)) {
				truncated = true
				return fs.SkipAll
			}
			return nil
		}
		if emitSearchHits(appendResult, relSlash, lines, hits, args.ContextLines) {
			truncated = true
			return fs.SkipAll
		}
		return nil
	})
	if walkErr != nil {
		return fmt.Sprintf("ace_search: %v", walkErr), true
	}
	if cancelErr != nil {
		return fmt.Sprintf("ace_search: cancelled: %v", cancelErr), true
	}

	if len(results) == 0 {
		if scanCapped {
			return fmt.Sprintf("ace_search: 0 results (scanned file cap %d reached)", maxSearchScannedFiles), false
		}
		return "ace_search: 0 results", false
	}
	if truncated {
		results = append(results, fmt.Sprintf("[truncated: reached max_results=%d]", maxResults))
	}
	if scanCapped {
		results = append(results, fmt.Sprintf("[truncated: reached scanned file cap %d]", maxSearchScannedFiles))
	}
	return strings.Join(results, "\n"), false
}

// searchContextErr reports the cancellation state of ctx without dereferencing a nil context.
func searchContextErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

// hasSearchExt reports whether relSlash ends with one of the mapped file-type extensions.
func hasSearchExt(relSlash string, exts []string) bool {
	lower := strings.ToLower(relSlash)
	for _, ext := range exts {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

// emitSearchHits appends "relpath:line: text" rows for every hit plus its deduplicated
// context window. It reports true when appendResult refused a row because the cap was reached.
func emitSearchHits(appendResult func(string) bool, relSlash string, lines []string, hits []int, contextLines int) bool {
	want := make(map[int]bool, len(hits)*(2*contextLines+1))
	for _, h := range hits {
		lo := h - contextLines
		if lo < 1 {
			lo = 1
		}
		hi := h + contextLines
		if hi > len(lines) {
			hi = len(lines)
		}
		for ln := lo; ln <= hi; ln++ {
			want[ln] = true
		}
	}
	nums := make([]int, 0, len(want))
	for ln := range want {
		nums = append(nums, ln)
	}
	sort.Ints(nums)
	prev := 0
	for _, ln := range nums {
		if contextLines > 0 && prev != 0 && ln != prev+1 {
			if !appendResult("--") {
				return true
			}
		}
		if !appendResult(fmt.Sprintf("%s:%d: %s", relSlash, ln, lines[ln-1])) {
			return true
		}
		prev = ln
	}
	return false
}

// splitSearchLines splits content into 1-based searchable lines with CRLF normalized away.
func splitSearchLines(content string) []string {
	if content == "" {
		return nil
	}
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// searchMatcher matches a single line either literally or as a compiled regular expression.
type searchMatcher struct {
	pattern       string
	lowerPattern  string
	re            *regexp.Regexp
	caseSensitive bool
}

func newSearchMatcher(pattern string, useRegexp, caseSensitive bool) (*searchMatcher, error) {
	if pattern == "" {
		return nil, nil
	}
	m := &searchMatcher{pattern: pattern, caseSensitive: caseSensitive}
	if useRegexp {
		expr := pattern
		if !caseSensitive {
			expr = "(?i)" + pattern
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, fmt.Errorf("ace_search: invalid regexp %q: %v", pattern, err)
		}
		m.re = re
		return m, nil
	}
	if !caseSensitive {
		m.lowerPattern = strings.ToLower(pattern)
	}
	return m, nil
}

func (m *searchMatcher) matches(line string) bool {
	if m == nil {
		return false
	}
	if m.re != nil {
		return m.re.MatchString(line)
	}
	if !m.caseSensitive {
		return strings.Contains(strings.ToLower(line), m.lowerPattern)
	}
	return strings.Contains(line, m.pattern)
}

func (m *searchMatcher) matchLines(lines []string) []int {
	hits := make([]int, 0, 8)
	for i, line := range lines {
		if m.matches(line) {
			hits = append(hits, i+1)
		}
	}
	return hits
}

// countInLine counts every individual match on a single line (parity with rg --count-matches).
func (m *searchMatcher) countInLine(line string) int {
	if m == nil {
		return 0
	}
	if m.re != nil {
		return len(m.re.FindAllStringIndex(line, -1))
	}
	if m.pattern == "" {
		return 0
	}
	if !m.caseSensitive {
		return strings.Count(strings.ToLower(line), m.lowerPattern)
	}
	return strings.Count(line, m.pattern)
}

// countMatches totals individual matches across all lines of a file.
func (m *searchMatcher) countMatches(lines []string) int {
	total := 0
	for _, line := range lines {
		total += m.countInLine(line)
	}
	return total
}

// resolveRGBin returns the ripgrep binary to use for ace_search. A pinned path (even an
// empty one) always wins so tests stay hermetic; otherwise rg is discovered on PATH and
// an empty result forces the pure-Go fallback.
func (s *Server) resolveRGBin() string {
	if s.rgBinSet {
		return s.rgBin
	}
	bin, err := exec.LookPath("rg")
	if err != nil {
		return ""
	}
	return bin
}

// searchRGRequest carries the validated ace_search parameters handed to the rg backend.
type searchRGRequest struct {
	pattern        string
	mode           string
	fileType       string
	globPat        string
	useRegexp      bool
	caseSensitive  bool
	contextLines   int
	maxResults     int
	includeIgnored bool
	// canonWT is the canonical session worktree root. rg always runs with this as its
	// working directory so relative globs and emitted paths are worktree-relative, matching
	// the pure-Go fallback exactly even when the search path is a subdirectory.
	canonWT string
	// relToWT is the worktree-relative search target ("." for the worktree root).
	relToWT string
}

// rgJSONEvent is the subset of a ripgrep --json message ace_search consumes.
type rgJSONEvent struct {
	Type string `json:"type"`
	Data struct {
		Path struct {
			Text string `json:"text"`
		} `json:"path"`
		Lines struct {
			Text string `json:"text"`
		} `json:"lines"`
		LineNumber int `json:"line_number"`
	} `json:"data"`
}

// searchWithRG runs ripgrep under the same policy envelope as the pure-Go fallback:
// every emitted path is Lstat-verified as a regular file (never a symlink) and authorized
// through Policy Broker before any line or count is emitted. Hitting max_results cancels
// the run context so the rg process group is killed immediately.
func (s *Server) searchWithRG(ctx context.Context, pctx policy.SessionContext, rgBin string, req searchRGRequest) (string, bool) {
	// --no-require-git makes .gitignore rules apply even in worktrees without a .git marker
	// so ignore semantics do not silently depend on whether the directory is a repo.
	// --hidden keeps hidden files (.ace/facts.md, .github/**) visible just like the pure-Go
	// fallback, while the trailing --glob exclusions keep .git internals out of every search.
	args := []string{"--no-follow", "--no-config", "--color", "never", "--max-filesize", "2M", "--sort", "path", "--no-require-git", "--hidden"}
	if req.includeIgnored {
		args = append(args, "--no-ignore")
	}
	if req.fileType != "" {
		args = append(args, "--type", req.fileType)
	}
	if req.globPat != "" {
		args = append(args, "--glob", req.globPat)
	}
	// .git exclusions are appended after any caller glob so they always take precedence.
	args = append(args, "--glob", "!.git", "--glob", "!.git/**")
	// rg runs from the worktree root, so the target must be given worktree-relative; globs
	// are therefore always evaluated against worktree-relative paths.
	searchPath := req.relToWT
	if searchPath == "" {
		searchPath = "."
	}
	listing := req.pattern == ""
	if listing {
		args = append(args, "--files")
	} else {
		if !req.useRegexp {
			args = append(args, "--fixed-strings")
		}
		if req.caseSensitive {
			args = append(args, "--case-sensitive")
		} else {
			args = append(args, "--ignore-case")
		}
		switch req.mode {
		case "files":
			args = append(args, "--files-with-matches")
		case "count":
			args = append(args, "--count-matches")
		default:
			args = append(args, "--json")
			if req.contextLines > 0 {
				args = append(args, "-C", fmt.Sprintf("%d", req.contextLines))
			}
		}
		args = append(args, "--", req.pattern, searchPath)
	}
	if listing {
		args = append(args, "--", searchPath)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(runCtx, rgBin, args...)
	cmd.Dir = req.canonWT
	procutil.ConfigureCmdPGID(cmd, 500*time.Millisecond)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Sprintf("ace_search: %v", err), true
	}
	stderrBuf := procutil.NewCappedBuffer(4096)
	cmd.Stderr = stderrBuf
	if err := cmd.Start(); err != nil {
		return fmt.Sprintf("ace_search: %v", err), true
	}

	authCache := make(map[string]string)
	authorize := func(rgPath string) (string, bool) {
		if v, ok := authCache[rgPath]; ok {
			return v, v != ""
		}
		relSlash, ok := authorizeRGFile(s.policy, pctx, req.canonWT, rgPath)
		if ok {
			authCache[rgPath] = relSlash
		} else {
			authCache[rgPath] = ""
		}
		return relSlash, ok
	}

	results := make([]string, 0, req.maxResults)
	truncated := false
	addResult := func(line string) bool {
		if len(results) >= req.maxResults {
			truncated = true
			cancel()
			return false
		}
		results = append(results, line)
		return true
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	stop := false
	curFile := ""
	prevLine := 0
	for scanner.Scan() {
		if cerr := searchContextErr(ctx); cerr != nil {
			stop = true
			cancel()
			break
		}
		line := scanner.Text()
		switch {
		case listing || req.mode == "files":
			relSlash, ok := authorize(line)
			if !ok {
				continue
			}
			if !addResult(relSlash) {
				stop = true
			}
		case req.mode == "count":
			idx := strings.LastIndex(line, ":")
			if idx <= 0 || idx == len(line)-1 {
				continue
			}
			relSlash, ok := authorize(line[:idx])
			if !ok {
				continue
			}
			if !addResult(fmt.Sprintf("%s:%s", relSlash, line[idx+1:])) {
				stop = true
			}
		default:
			var ev rgJSONEvent
			if jerr := json.Unmarshal([]byte(line), &ev); jerr != nil {
				continue
			}
			if ev.Type != "match" && ev.Type != "context" {
				continue
			}
			if ev.Data.Path.Text == "" {
				continue
			}
			relSlash, ok := authorize(ev.Data.Path.Text)
			if !ok {
				continue
			}
			if relSlash != curFile {
				curFile = relSlash
				prevLine = 0
			}
			ln := ev.Data.LineNumber
			if req.contextLines > 0 && prevLine != 0 && ln != prevLine+1 {
				if !addResult("--") {
					stop = true
				}
			}
			if !stop {
				text := strings.TrimRight(ev.Data.Lines.Text, "\r\n")
				if addResult(fmt.Sprintf("%s:%d: %s", relSlash, ln, text)) {
					prevLine = ln
				} else {
					stop = true
				}
			}
		}
		if stop {
			break
		}
	}
	scanErr := scanner.Err()
	if stop || scanErr != nil {
		cancel()
	}
	waitErr := cmd.Wait()

	if ctxErr := searchContextErr(ctx); ctxErr != nil {
		return fmt.Sprintf("ace_search: cancelled: %v", ctxErr), true
	}
	if scanErr != nil && !truncated {
		return fmt.Sprintf("ace_search: %v", scanErr), true
	}
	if waitErr != nil && !truncated {
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) {
			return fmt.Sprintf("ace_search: %v", waitErr), true
		}
		if code := exitErr.ExitCode(); code != 0 && code != 1 {
			if len(results) == 0 {
				if msg := strings.TrimSpace(stderrBuf.String()); msg != "" {
					return fmt.Sprintf("ace_search: %s", msg), true
				}
				return fmt.Sprintf("ace_search: %v", waitErr), true
			}
		}
	}

	if len(results) == 0 {
		return "ace_search: 0 results", false
	}
	if truncated {
		results = append(results, fmt.Sprintf("[truncated: reached max_results=%d]", req.maxResults))
	}
	return strings.Join(results, "\n"), false
}

// authorizeRGFile converts a ripgrep-emitted path into a worktree-relative slash path and
// authorizes it. rg always runs from the worktree root, so its emitted paths are already
// worktree-relative. It refuses symlinks, non-regular files, traversal, and policy-denied paths.
func authorizeRGFile(broker *policy.Broker, pctx policy.SessionContext, canonWT, rgPath string) (string, bool) {
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(rgPath)))
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", false
	}
	abs := filepath.Join(canonWT, filepath.FromSlash(clean))
	info, err := os.Lstat(abs)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	relSlash := clean
	if broker.CheckPathAccess(pctx, relSlash, policy.AccessRead) != nil {
		return "", false
	}
	return relSlash, true
}
