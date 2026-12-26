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
	mdLinkRE         = regexp.MustCompile(`\[[^\]]*\]\(([^)]+)\)`)
	urlSchemeRE      = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)
	skillScriptRefRE = regexp.MustCompile(`(?:\./)?scripts/([A-Za-z0-9._-]+(?:/[A-Za-z0-9._-]+)*)`)
)

func scanLayerAContent(filePath, knowledgeRoot, content string, opts LinterOptions, report *LintReport) {
	scanStaleTerms(filePath, content, opts.StaleTerms, report)
	scanTempPaths(filePath, content, report)
	scanSecretMarkers(filePath, content, report)
	scanRelativeLinks(filePath, knowledgeRoot, content, false, report)
}

func scanLayerASkillContent(skillMD, skillDir, knowledgeRoot, content string, opts LinterOptions, report *LintReport) {
	scanStaleTerms(skillMD, content, opts.StaleTerms, report)
	scanTempPaths(skillMD, content, report)
	scanSecretMarkers(skillMD, content, report)
	scanRelativeLinks(skillMD, knowledgeRoot, content, true, report)
	scanSkillScriptRefs(skillMD, skillDir, content, report)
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

func scanRelativeLinks(filePath, knowledgeRoot, content string, skipMissingSkillScripts bool, report *LintReport) {
	dir := filepath.Dir(filePath)
	absRoot := filepath.Clean(knowledgeRoot)
	evalRoot, rootEvalErr := filepath.EvalSymlinks(absRoot)
	stripped := stripMarkdownCodeSpans(content)
	matches := mdLinkRE.FindAllStringSubmatch(stripped, -1)
	for _, m := range matches {
		rawTarget := normalizeMarkdownLinkTarget(m[1])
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
			if skipMissingSkillScripts {
				if relScript, ok := trimScriptPrefix(rawTarget); ok && isConcreteScriptRelPath(relScript) {
					continue
				}
			}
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

func normalizeMarkdownLinkTarget(raw string) string {
	target := strings.TrimSpace(raw)
	if idx := strings.IndexAny(target, " \t"); idx >= 0 {
		target = target[:idx]
	}
	return strings.Trim(target, "<>")
}

func scanSkillTriggerCue(skillMD, skillID, content string, report *LintReport) {
	if hasSkillTriggerCue(content) {
		return
	}
	report.Warnings = append(report.Warnings, LintWarning{
		Path:    skillMD,
		Rule:    "skill_missing_trigger",
		Message: fmt.Sprintf("skill %q lacks a trigger/description cue (add frontmatter description:/trigger:/triggers:, a ## Trigger heading, or a 'When ' cue within the first 20 non-frontmatter lines)", skillID),
	})
}

func hasSkillTriggerCue(content string) bool {
	front, body, hasFront := splitYAMLFrontmatter(content)
	if hasFront && frontmatterHasTriggerCue(front) {
		return true
	}
	return bodyHasTriggerCue(body)
}

func splitYAMLFrontmatter(raw string) (front string, body string, ok bool) {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	if !strings.HasPrefix(norm, "---\n") {
		return "", norm, false
	}
	rest := norm[len("---\n"):]
	if strings.HasPrefix(rest, "---\n") {
		return "", rest[len("---\n"):], true
	}
	if rest == "---" {
		return "", "", true
	}
	if endIdx := strings.Index(rest, "\n---\n"); endIdx >= 0 {
		return rest[:endIdx], rest[endIdx+len("\n---\n"):], true
	}
	if strings.HasSuffix(rest, "\n---") {
		return rest[:len(rest)-len("\n---")], "", true
	}
	return "", norm, false
}

func frontmatterHasTriggerCue(front string) bool {
	lines := strings.Split(front, "\n")
	for i := range lines {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.TrimLeft(line, " \t") != line {
			continue
		}
		colonIdx := strings.IndexByte(trimmed, ':')
		if colonIdx <= 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(trimmed[:colonIdx]))
		if key != "description" && key != "trigger" && key != "triggers" {
			continue
		}
		val := strings.TrimSpace(trimmed[colonIdx+1:])
		if val == "" || isYAMLBlockScalarIndicator(val) {
			for j := i + 1; j < len(lines); j++ {
				next := lines[j]
				nextTrim := strings.TrimSpace(next)
				if nextTrim == "" || strings.HasPrefix(nextTrim, "#") {
					continue
				}
				isIndented := strings.TrimLeft(next, " \t") != next
				if strings.HasPrefix(nextTrim, "- ") {
					item := strings.Trim(strings.TrimSpace(strings.TrimPrefix(nextTrim, "- ")), `"'`)
					if item != "" {
						return true
					}
					continue
				}
				if !isIndented {
					break
				}
				if strings.Trim(nextTrim, `"'`) != "" {
					return true
				}
			}
			continue
		}
		if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
			inner := strings.TrimSpace(val[1 : len(val)-1])
			if inner == "" {
				continue
			}
			for _, part := range strings.Split(inner, ",") {
				item := strings.Trim(strings.TrimSpace(part), `"'`)
				if item != "" {
					return true
				}
			}
			continue
		}
		cleaned := strings.Trim(val, `"'`)
		if cleaned != "" && cleaned != "null" && cleaned != "~" {
			return true
		}
	}
	return false
}

func isYAMLBlockScalarIndicator(val string) bool {
	if len(val) == 0 || (val[0] != '|' && val[0] != '>') {
		return false
	}
	for i := 1; i < len(val); i++ {
		c := val[i]
		if c == '+' || c == '-' || (c >= '0' && c <= '9') {
			continue
		}
		if c == ' ' || c == '\t' {
			rest := strings.TrimSpace(val[i:])
			return rest == "" || strings.HasPrefix(rest, "#")
		}
		return false
	}
	return true
}

func bodyHasTriggerCue(body string) bool {
	lines := strings.Split(body, "\n")
	limit := min(20, len(lines))
	for i := range limit {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" {
			continue
		}
		if isTriggerHeading(trimmed) || isWhenCueLine(trimmed) {
			return true
		}
	}
	return false
}

func isTriggerHeading(trimmed string) bool {
	rest, ok := strings.CutPrefix(trimmed, "##")
	if !ok || len(rest) == 0 || (rest[0] != ' ' && rest[0] != '\t') {
		return false
	}
	heading := strings.ToLower(strings.TrimSpace(rest))
	return heading == "trigger" || strings.HasPrefix(heading, "trigger ") ||
		strings.HasPrefix(heading, "trigger:") || strings.HasPrefix(heading, "triggers")
}

func isWhenCueLine(trimmed string) bool {
	cue := trimmed
	for {
		switch {
		case strings.HasPrefix(cue, "- "):
			cue = strings.TrimSpace(cue[2:])
		case strings.HasPrefix(cue, "* "):
			cue = strings.TrimSpace(cue[2:])
		case strings.HasPrefix(cue, "> "):
			cue = strings.TrimSpace(cue[2:])
		case strings.HasPrefix(cue, "**"):
			cue = strings.TrimPrefix(cue, "**")
		default:
			return strings.HasPrefix(cue, "When ") || strings.HasPrefix(cue, "When**")
		}
	}
}

type skillScriptRef struct {
	rel            string
	isMarkdownLink bool
}

func scanSkillScriptRefs(skillMD, skillDir, content string, report *LintReport) {
	refs := extractSkillScriptRefs(content)
	if len(refs) == 0 {
		return
	}
	scriptsRoot := filepath.Join(skillDir, "scripts")
	for _, ref := range refs {
		resolved := filepath.Clean(filepath.Join(scriptsRoot, filepath.FromSlash(ref.rel)))
		relToScripts, rerr := filepath.Rel(scriptsRoot, resolved)
		if rerr != nil || relToScripts == "." || relToScripts == ".." || strings.HasPrefix(relToScripts, ".."+string(filepath.Separator)) {
			report.Errors = append(report.Errors, LintError{
				Path:     skillMD,
				Rule:     "missing_skill_script",
				Message:  fmt.Sprintf("referenced local helper script %q escapes %s", "scripts/"+ref.rel, scriptsRoot),
				Sentinel: ErrBrokenMarkdownLink,
			})
			continue
		}
		info, serr := os.Stat(resolved)
		if serr != nil {
			if ref.isMarkdownLink {
				report.Errors = append(report.Errors, LintError{
					Path:     skillMD,
					Rule:     "missing_skill_script",
					Message:  fmt.Sprintf("referenced local helper script %q does not exist at %s", "scripts/"+ref.rel, resolved),
					Sentinel: ErrBrokenMarkdownLink,
				})
			} else {
				report.Warnings = append(report.Warnings, LintWarning{
					Path:    skillMD,
					Rule:    "missing_skill_script",
					Message: fmt.Sprintf("code span references %q which does not exist at %s (ignore if referring to a project repository path)", "scripts/"+ref.rel, resolved),
				})
			}
			continue
		}
		if info.IsDir() {
			if ref.isMarkdownLink {
				report.Errors = append(report.Errors, LintError{
					Path:     skillMD,
					Rule:     "missing_skill_script",
					Message:  fmt.Sprintf("referenced local helper script %q at %s is a directory, not a file", "scripts/"+ref.rel, resolved),
					Sentinel: ErrBrokenMarkdownLink,
				})
			} else {
				report.Warnings = append(report.Warnings, LintWarning{
					Path:    skillMD,
					Rule:    "missing_skill_script",
					Message: fmt.Sprintf("code span references %q at %s which is a directory, not a file", "scripts/"+ref.rel, resolved),
				})
			}
		}
	}
}

func extractSkillScriptRefs(content string) []skillScriptRef {
	var refs []skillScriptRef
	seen := make(map[string]int)
	add := func(rel string, isMarkdownLink bool) {
		rel = strings.TrimRight(rel, ".")
		if !isConcreteScriptRelPath(rel) {
			return
		}
		if idx, ok := seen[rel]; ok {
			if isMarkdownLink {
				refs[idx].isMarkdownLink = true
			}
			return
		}
		seen[rel] = len(refs)
		refs = append(refs, skillScriptRef{rel: rel, isMarkdownLink: isMarkdownLink})
	}

	stripped := stripMarkdownCodeSpans(content)
	for _, m := range mdLinkRE.FindAllStringSubmatch(stripped, -1) {
		rawTarget := normalizeMarkdownLinkTarget(m[1])
		if fragIdx := strings.IndexByte(rawTarget, '#'); fragIdx >= 0 {
			rawTarget = rawTarget[:fragIdx]
		}
		if qIdx := strings.IndexByte(rawTarget, '?'); qIdx >= 0 {
			rawTarget = rawTarget[:qIdx]
		}
		if rel, ok := trimScriptPrefix(rawTarget); ok {
			add(rel, true)
		}
	}

	for _, span := range extractMarkdownCodeSpans(content) {
		for _, loc := range skillScriptRefRE.FindAllStringSubmatchIndex(span, -1) {
			if loc[0] > 0 && isScriptPrefixBoundaryDisallowed(span[loc[0]-1]) {
				continue
			}
			if loc[1] < len(span) && isScriptSuffixBoundaryDisallowed(span[loc[1]]) {
				continue
			}
			add(span[loc[2]:loc[3]], false)
		}
	}

	return refs
}

func trimScriptPrefix(target string) (string, bool) {
	if after, ok := strings.CutPrefix(target, "./scripts/"); ok {
		return after, true
	}
	if after, ok := strings.CutPrefix(target, "scripts/"); ok {
		return after, true
	}
	return "", false
}

func isConcreteScriptRelPath(rel string) bool {
	if rel == "" || strings.HasSuffix(rel, "/") {
		return false
	}
	return !strings.ContainsAny(rel, "*?<>${}")
}

func isScriptPrefixBoundaryDisallowed(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
		b == '_' || b == '.' || b == '/' || b == '-'
}

func isScriptSuffixBoundaryDisallowed(b byte) bool {
	return b == '/' || b == '*' || b == '<' || b == '>' || b == '$' || b == '{' || b == '}' || b == '?'
}

func extractMarkdownCodeSpans(content string) []string {
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	var spans []string
	inFence := false
	var fenceChar byte
	fenceLen := 0
	var fenceBuf strings.Builder

	for _, line := range lines {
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
					if fenceBuf.Len() > 0 {
						spans = append(spans, fenceBuf.String())
						fenceBuf.Reset()
					}
					continue
				}
			}
			if fenceBuf.Len() > 0 {
				fenceBuf.WriteByte('\n')
			}
			fenceBuf.WriteString(line)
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
		spans = append(spans, extractInlineCodeSpans(line)...)
	}
	if inFence && fenceBuf.Len() > 0 {
		spans = append(spans, fenceBuf.String())
	}
	return spans
}

func extractInlineCodeSpans(line string) []string {
	var spans []string
	for i := 0; i < len(line); {
		if line[i] != '`' {
			i++
			continue
		}
		runEnd := i
		for runEnd < len(line) && line[runEnd] == '`' {
			runEnd++
		}
		runLen := runEnd - i
		found := -1
		contentEnd := -1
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
				contentEnd = j
				break
			}
			j = closeEnd
		}
		if found < 0 {
			i = runEnd
			continue
		}
		spans = append(spans, line[runEnd:contentEnd])
		i = found
	}
	return spans
}
