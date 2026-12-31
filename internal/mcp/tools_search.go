package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/policy"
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
	Pattern       string `json:"pattern"`
	Path          string `json:"path"`
	Glob          string `json:"glob"`
	Regexp        bool   `json:"regexp"`
	CaseSensitive *bool  `json:"case_sensitive"`
	ContextLines  int    `json:"context_lines"`
	MaxResults    int    `json:"max_results"`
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
