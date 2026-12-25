package knowledge

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var secretMarkers = []string{
	"AGE-SECRET-KEY-1",
	"-----BEGIN",
	"/run/secrets/",
	".ssh/id_",
}

var (
	mdLinkRE    = regexp.MustCompile(`\[[^\]]*\]\(([^)]+)\)`)
	urlSchemeRE = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)
)

func scanLayerAContent(filePath, knowledgeRoot, content string, opts LinterOptions, report *LintReport) {
	scanStaleTerms(filePath, content, opts.StaleTerms, report)
	scanTempPaths(filePath, content, report)
	scanSecretMarkers(filePath, content, report)
	scanRelativeLinks(filePath, knowledgeRoot, content, report)
}

func scanStaleTerms(filePath, content string, staleTerms []string, report *LintReport) {
	lower := strings.ToLower(content)
	for _, term := range staleTerms {
		t := strings.TrimSpace(term)
		if t == "" {
			continue
		}
		if strings.Contains(lower, strings.ToLower(t)) {
			report.Errors = append(report.Errors, LintError{
				Path:     filePath,
				Rule:     "stale_term",
				Message:  fmt.Sprintf("contains forbidden stale term %q", t),
				Sentinel: ErrStaleTermFound,
			})
		}
	}
}

func scanTempPaths(filePath, content string, report *LintReport) {
	if strings.Contains(content, "/tmp/") {
		report.Errors = append(report.Errors, LintError{
			Path:     filePath,
			Rule:     "tmp_path",
			Message:  "contains forbidden persistent /tmp/ path reference",
			Sentinel: ErrTempPathFound,
		})
	}
}

func scanSecretMarkers(filePath, content string, report *LintReport) {
	for _, marker := range secretMarkers {
		if strings.Contains(content, marker) {
			report.Errors = append(report.Errors, LintError{
				Path:     filePath,
				Rule:     "secret_marker",
				Message:  fmt.Sprintf("contains forbidden secret marker %q", marker),
				Sentinel: ErrSecretMarkerFound,
			})
		}
	}
}

func stripMarkdownCodeSpans(content string) string {
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	var out strings.Builder
	inFence := false
	var fenceChar byte
	fenceLen := 0

	for i, line := range lines {
		if i > 0 {
			out.WriteByte('\n')
		}
		trimmedLeft := strings.TrimLeft(line, " ")
		indent := len(line) - len(trimmedLeft)
		if inFence {
			if indent <= 3 && len(trimmedLeft) >= fenceLen {
				n := 0
				for n < len(trimmedLeft) && trimmedLeft[n] == fenceChar {
					n++
				}
				if n >= fenceLen && strings.TrimSpace(trimmedLeft[n:]) == "" {
					inFence = false
				}
			}
			continue
		}
		if indent <= 3 && len(trimmedLeft) >= 3 && (trimmedLeft[0] == '`' || trimmedLeft[0] == '~') {
			ch := trimmedLeft[0]
			n := 0
			for n < len(trimmedLeft) && trimmedLeft[n] == ch {
				n++
			}
			if n >= 3 && (ch == '~' || !strings.ContainsRune(trimmedLeft[n:], '`')) {
				inFence = true
				fenceChar = ch
				fenceLen = n
				continue
			}
		}
		out.WriteString(stripInlineCodeSpans(line))
	}
	return out.String()
}

func stripInlineCodeSpans(line string) string {
	var b strings.Builder
	for i := 0; i < len(line); {
		if line[i] != '`' {
			b.WriteByte(line[i])
			i++
			continue
		}
		runEnd := i
		for runEnd < len(line) && line[runEnd] == '`' {
			runEnd++
		}
		runLen := runEnd - i
		found := -1
		for j := runEnd; j < len(line); {
			if line[j] != '`' {
				j++
				continue
			}
			closeEnd := j
			for closeEnd < len(line) && line[closeEnd] == '`' {
				closeEnd++
			}
			if closeEnd-j == runLen {
				found = closeEnd
				break
			}
			j = closeEnd
		}
		if found < 0 {
			b.WriteString(line[i:runEnd])
			i = runEnd
			continue
		}
		i = found
	}
	return b.String()
}

func scanRelativeLinks(filePath, knowledgeRoot, content string, report *LintReport) {
	dir := filepath.Dir(filePath)
	absRoot := filepath.Clean(knowledgeRoot)
	evalRoot, rootEvalErr := filepath.EvalSymlinks(absRoot)
	stripped := stripMarkdownCodeSpans(content)
	matches := mdLinkRE.FindAllStringSubmatch(stripped, -1)
	for _, m := range matches {
		rawTarget := strings.TrimSpace(m[1])
		// Strip optional markdown link title.
		if idx := strings.IndexAny(rawTarget, " \t"); idx >= 0 {
			rawTarget = rawTarget[:idx]
		}
		rawTarget = strings.Trim(rawTarget, "<>")
		if rawTarget == "" || strings.HasPrefix(rawTarget, "#") {
			continue
		}
		if strings.HasPrefix(rawTarget, "mailto:") || urlSchemeRE.MatchString(rawTarget) {
			continue
		}
		if filepath.IsAbs(rawTarget) {
			continue
		}
		if fragIdx := strings.IndexByte(rawTarget, '#'); fragIdx >= 0 {
			rawTarget = rawTarget[:fragIdx]
		}
		if qIdx := strings.IndexByte(rawTarget, '?'); qIdx >= 0 {
			rawTarget = rawTarget[:qIdx]
		}
		if rawTarget == "" {
			continue
		}
		resolved := filepath.Clean(filepath.Join(dir, filepath.FromSlash(rawTarget)))
		rel, rerr := filepath.Rel(absRoot, resolved)
		if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			report.Errors = append(report.Errors, LintError{
				Path:     filePath,
				Rule:     "link_escape",
				Message:  fmt.Sprintf("relative link %q escapes knowledge dir", m[1]),
				Sentinel: ErrBrokenMarkdownLink,
			})
			continue
		}
		if _, err := os.Stat(resolved); err != nil {
			report.Errors = append(report.Errors, LintError{
				Path:     filePath,
				Rule:     "broken_link",
				Message:  fmt.Sprintf("broken relative link %q: %v", m[1], err),
				Sentinel: ErrBrokenMarkdownLink,
			})
			continue
		}
		if rootEvalErr == nil {
			evalTarget, eerr := filepath.EvalSymlinks(resolved)
			if eerr != nil {
				report.Errors = append(report.Errors, LintError{
					Path:     filePath,
					Rule:     "broken_link",
					Message:  fmt.Sprintf("cannot resolve relative link %q: %v", m[1], eerr),
					Sentinel: ErrBrokenMarkdownLink,
				})
				continue
			}
			erel, erelErr := filepath.Rel(evalRoot, evalTarget)
			if erelErr != nil || erel == ".." || strings.HasPrefix(erel, ".."+string(filepath.Separator)) {
				report.Errors = append(report.Errors, LintError{
					Path:     filePath,
					Rule:     "link_escape",
					Message:  fmt.Sprintf("relative link %q resolves outside knowledge dir", m[1]),
					Sentinel: ErrBrokenMarkdownLink,
				})
			}
		}
	}
}
