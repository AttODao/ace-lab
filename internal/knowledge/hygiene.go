package knowledge

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/procutil"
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
	stripped := scanInvisibleUnicode(filePath, content, report)
	scanLayerAContentCore(filePath, content, opts, report)
	if stripped != content {
		scanLayerAContentCoreUnique(filePath, stripped, opts, report)
	}
	scanRelativeLinks(filePath, knowledgeRoot, stripped, false, report)
}

func scanLayerASkillContent(skillMD, skillDir, knowledgeRoot, content string, opts LinterOptions, report *LintReport) {
	stripped := scanInvisibleUnicode(skillMD, content, report)
	scanLayerAContentCore(skillMD, content, opts, report)
	if stripped != content {
		scanLayerAContentCoreUnique(skillMD, stripped, opts, report)
	}
	scanRelativeLinks(skillMD, knowledgeRoot, stripped, true, report)
	scanSkillScriptRefs(skillMD, skillDir, stripped, report)
}

func scanLayerAContentCore(filePath, content string, opts LinterOptions, report *LintReport) {
	scanStaleTerms(filePath, content, opts.StaleTerms, report)
	scanTempPaths(filePath, content, report)
	scanSecretMarkers(filePath, content, report)
}

func scanLayerAContentCoreUnique(filePath, stripped string, opts LinterOptions, report *LintReport) {
	var extra LintReport
	scanLayerAContentCore(filePath, stripped, opts, &extra)
	if len(extra.Errors) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(report.Errors))
	for _, e := range report.Errors {
		seen[e.Path+"\x00"+e.Rule+"\x00"+e.Message] = struct{}{}
	}
	for _, e := range extra.Errors {
		key := e.Path + "\x00" + e.Rule + "\x00" + e.Message
		if _, exists := seen[key]; !exists {
			seen[key] = struct{}{}
			report.Errors = append(report.Errors, e)
		}
	}
}

func scanInvisibleUnicode(filePath, content string, report *LintReport) string {
	stripped, invRep := procutil.StripInvisibleUnicode(content)
	if invRep.Count > 0 {
		report.Warnings = append(report.Warnings, LintWarning{
			Path: filePath,
			Rule: "invisible_unicode",
			Message: fmt.Sprintf(
				"contains invisible/unsafe Unicode (count=%d, categories=%s)",
				invRep.Count,
				strings.Join(invRep.Categories, ","),
			),
		})
	}
	return stripped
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

var autoKnowledgeForbiddenTags = []string{
	"</system",
	"<system-state-delta",
	"</system-state-delta",
	"<system",
	"<reanchor",
	"</reanchor",
	"<autonomous-decision",
	"</autonomous-decision",
	"<available_skills",
	"</available_skills",
	"<!--",
}

var (
	autoDownloadCmdRE  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_-])(?:curl|wget)[ \t]+`)
	autoPipeToShellRE  = regexp.MustCompile(`(?i)\|[ \t]*(?:/(?:usr/)?bin/)?(?:ba)?sh(?:\b|$)`)
	anchorLineSuffixRE = regexp.MustCompile(`:[0-9]+(?:-[0-9]+)?$`)
	cliFlagAnchorRE    = regexp.MustCompile(`^--[A-Za-z0-9][A-Za-z0-9_-]+$`)
	pathAnchorRE       = regexp.MustCompile(`^[A-Za-z0-9._/@~+-]+$`)
	dottedSymbolRE     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*(?:\.[A-Za-z0-9_-]+)+$`)
	snakeCaseAnchorRE  = regexp.MustCompile(`^_?[A-Za-z0-9]+(?:_[A-Za-z0-9]+)+_?$`)
	identOnlyRE        = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)
	errnoCodeRE        = regexp.MustCompile(`^E[A-Z]{3,}$`)
	signalCodeRE       = regexp.MustCompile(`^SIG[A-Z]{3,}$`)
	alnumErrorCodeRE   = regexp.MustCompile(`^[A-Z][A-Z0-9_-]*[0-9][A-Z0-9_-]*$`)
)

func lintAutoKnowledgeSecrets(candidate string) error {
	if procutil.ContainsProseSecret(candidate) {
		return fmt.Errorf("%w: auto-knowledge content matched secret redaction pattern", ErrSecretMarkerFound)
	}
	var report LintReport
	scanSecretMarkers("auto-knowledge", candidate, &report)
	return report.Err()
}

func lintAutoKnowledgePatterns(candidate string) error {
	lower := strings.ToLower(candidate)
	for _, tag := range autoKnowledgeForbiddenTags {
		if strings.Contains(lower, tag) {
			return fmt.Errorf("knowledge: auto-knowledge content contains forbidden prompt boundary tag %q", tag)
		}
	}
	if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
		return errors.New("knowledge: auto-knowledge content must not contain external http:// or https:// URLs")
	}
	if autoDownloadCmdRE.MatchString(candidate) {
		return errors.New("knowledge: auto-knowledge content must not contain curl/wget download commands")
	}
	if autoPipeToShellRE.MatchString(candidate) {
		return errors.New("knowledge: auto-knowledge content must not contain pipe-to-shell patterns")
	}
	return nil
}

// LintAutoKnowledgeContent validates auto-generated knowledge prose before persistence.
// It fails closed on non-UTF-8/NUL bytes, invisible/bidi/tag/control Unicode (recording
// detected categories), likely credential matches (via procutil.ContainsProseSecret and
// secret markers), prompt-boundary XML/HTML tags, external HTTP(S) URLs, and
// download/pipe-to-shell commands evaluated against both raw and stripped content.
func LintAutoKnowledgeContent(text string) error {
	if !utf8.ValidString(text) {
		return errors.New("knowledge: auto-knowledge content is not valid UTF-8")
	}
	if strings.ContainsRune(text, 0) {
		return errors.New("knowledge: auto-knowledge content contains NUL byte")
	}

	stripped, invRep := procutil.StripInvisibleUnicode(text)
	var unicodeErr error
	if invRep.Count > 0 {
		unicodeErr = fmt.Errorf(
			"knowledge: auto-knowledge content contains invisible/unsafe Unicode (count=%d, categories=%s)",
			invRep.Count,
			strings.Join(invRep.Categories, ","),
		)
	}

	if err := lintAutoKnowledgeSecrets(text); err != nil {
		if unicodeErr != nil {
			return errors.Join(unicodeErr, err)
		}
		return err
	}
	if stripped != text {
		if err := lintAutoKnowledgeSecrets(stripped); err != nil {
			if unicodeErr != nil {
				return errors.Join(unicodeErr, err)
			}
			return err
		}
	}

	patternErr := lintAutoKnowledgePatterns(text)
	if patternErr == nil && stripped != text {
		patternErr = lintAutoKnowledgePatterns(stripped)
	}

	if unicodeErr != nil && patternErr != nil {
		return errors.Join(unicodeErr, patternErr)
	}
	if unicodeErr != nil {
		return unicodeErr
	}
	return patternErr
}

// ValidateAutoRulePathGlobs validates paths: globs for auto-generated rules.
// The slice must be non-empty, every pattern must pass glob.ValidateGlob,
// and catch-all patterns (e.g. "*", "**", "**/*", "./**", "*/*") are rejected.
func ValidateAutoRulePathGlobs(globs []string) error {
	if len(globs) == 0 {
		return fmt.Errorf("%w: auto-rule path globs must be non-empty", glob.ErrInvalidGlob)
	}
	for _, pat := range globs {
		trimmed := strings.TrimSpace(pat)
		if trimmed == "" {
			return fmt.Errorf("%w: auto-rule path glob must be non-empty", glob.ErrInvalidGlob)
		}
		if err := glob.ValidateGlob(pat); err != nil {
			return fmt.Errorf("knowledge: invalid auto-rule path glob %q: %w", pat, err)
		}
		norm := filepath.ToSlash(trimmed)
		if strings.Trim(norm, "*/.?") == "" {
			return fmt.Errorf("%w: catch-all path glob %q is forbidden for auto-rules", glob.ErrInvalidGlob, pat)
		}
	}
	return nil
}

// IsPathGatedFactCue reports whether cue is a valid, scoped path-glob cue
// suitable for path-gated fact matching. It trims cue, requires '*' or '/',
// validates glob syntax via glob.ValidateGlob, and rejects catch-all globs
// via ValidateAutoRulePathGlobs.
func IsPathGatedFactCue(cue string) bool {
	c := strings.TrimSpace(cue)
	if !strings.ContainsAny(c, "*/") {
		return false
	}
	if glob.ValidateGlob(c) != nil {
		return false
	}
	return ValidateAutoRulePathGlobs([]string{c}) == nil
}

var anchorStopwords = map[string]bool{
	"about": true, "above": true, "after": true, "again": true, "against": true,
	"all": true, "also": true, "always": true, "and": true, "any": true,
	"are": true, "because": true, "been": true, "before": true, "being": true,
	"below": true, "between": true, "both": true, "but": true, "can": true,
	"could": true, "did": true, "does": true, "doing": true, "done": true,
	"down": true, "during": true, "each": true, "either": true, "else": true,
	"end": true, "err": true, "error": true, "errors": true, "even": true,
	"ever": true, "every": true, "exit": true, "fail": true, "failed": true,
	"false": true, "few": true, "file": true, "files": true, "for": true,
	"from": true, "further": true, "get": true, "had": true, "has": true,
	"have": true, "having": true, "here": true, "how": true, "if": true,
	"in": true, "info": true, "into": true, "its": true, "just": true,
	"keep": true, "make": true, "many": true, "may": true, "might": true,
	"more": true, "most": true, "must": true, "need": true, "never": true,
	"new": true, "next": true, "no": true, "none": true, "not": true,
	"note": true, "now": true, "off": true, "on": true, "once": true,
	"one": true, "only": true, "onto": true, "or": true, "other": true,
	"our": true, "out": true, "over": true, "own": true, "pass": true,
	"path": true, "paths": true, "read": true, "run": true, "same": true,
	"see": true, "set": true, "she": true, "should": true, "some": true,
	"still": true, "such": true, "than": true, "that": true, "the": true,
	"their": true, "them": true, "then": true, "there": true, "these": true,
	"they": true, "this": true, "those": true, "through": true, "todo": true,
	"too": true, "true": true, "under": true, "until": true, "use": true,
	"used": true, "using": true, "very": true, "want": true, "warn": true,
	"warning": true, "was": true, "way": true, "were": true, "what": true,
	"when": true, "where": true, "which": true, "while": true, "who": true,
	"whom": true, "why": true, "will": true, "with": true, "within": true,
	"without": true, "work": true, "would": true, "write": true, "yes": true,
	"yet": true, "your": true,
}

// ExtractAnchorTokens deterministically extracts deduplicated, sorted concrete technical anchors
// (>= 4 chars) from text: file/dir paths, Go/code identifiers (CamelCase, snake_case, dotted symbols),
// CLI flags (--foo), and error codes, excluding common English stopwords.
func ExtractAnchorTokens(text string) []string {
	if strings.TrimSpace(text) == "" {
		return []string{}
	}
	fields := strings.FieldsFunc(text, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '\r', '\v', '\f',
			'(', ')', '[', ']', '{', '}', '<', '>',
			',', ';', '\'', '"', '`', '=', '|':
			return true
		default:
			return false
		}
	})
	seen := make(map[string]struct{})
	for _, raw := range fields {
		tok := cleanAnchorToken(raw)
		if tok != "" && isConcreteAnchorToken(tok) {
			seen[tok] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for tok := range seen {
		out = append(out, tok)
	}
	sort.Strings(out)
	return out
}

func cleanAnchorToken(raw string) string {
	tok := strings.TrimSpace(raw)
	if tok == "" || strings.Contains(tok, "://") {
		return ""
	}
	if strings.HasPrefix(tok, "*") && strings.HasSuffix(tok, "*") {
		tok = strings.Trim(tok, "*")
	}
	tok = strings.TrimRight(tok, ".,:;!?&^~+")
	if !strings.Contains(tok, "/") {
		tok = strings.TrimRight(tok, "*")
	}
	for len(tok) > 0 {
		switch tok[0] {
		case ':', ';', '!', '?', '&', '^', '~', '+', '*':
			tok = tok[1:]
		case '.':
			if strings.Contains(tok, "/") {
				goto trimmedLeft
			}
			tok = tok[1:]
		default:
			goto trimmedLeft
		}
	}
trimmedLeft:
	if tok == "" {
		return ""
	}
	if strings.Contains(tok, "/") {
		tok = anchorLineSuffixRE.ReplaceAllString(tok, "")
		if strings.ContainsAny(tok, "*?[\\") {
			tok = extractLiteralGlobPrefix(tok)
		}
		tok = strings.TrimRight(tok, ".,:;!?")
	}
	return tok
}

func isConcreteAnchorToken(tok string) bool {
	if len(tok) < 4 || anchorStopwords[strings.ToLower(tok)] {
		return false
	}
	if strings.HasPrefix(tok, "--") {
		return strings.Trim(tok, "-") != "" && cliFlagAnchorRE.MatchString(tok)
	}
	if strings.Contains(tok, "/") {
		if strings.Contains(tok, "://") || strings.Trim(tok, "/.") == "" ||
			!pathAnchorRE.MatchString(tok) || !hasASCIILetter(tok) {
			return false
		}
		return !allPathPartsStopwords(tok)
	}
	if strings.Contains(tok, ".") {
		return dottedSymbolRE.MatchString(tok)
	}
	if strings.Contains(tok, "_") {
		return snakeCaseAnchorRE.MatchString(tok) && hasASCIILetter(tok)
	}
	if identOnlyRE.MatchString(tok) {
		return isCamelCaseIdentifier(tok) || errnoCodeRE.MatchString(tok) || signalCodeRE.MatchString(tok)
	}
	return alnumErrorCodeRE.MatchString(tok) && hasASCIIUpper(tok) && hasASCIIDigit(tok)
}

func isCamelCaseIdentifier(s string) bool {
	for i := 0; i+1 < len(s); i++ {
		if isASCIILower(s[i]) && isASCIIUpper(s[i+1]) {
			return true
		}
		if i+2 < len(s) && isASCIIUpper(s[i]) && isASCIIUpper(s[i+1]) && isASCIILower(s[i+2]) {
			return true
		}
	}
	return false
}

func isASCIILower(b byte) bool { return b >= 'a' && b <= 'z' }
func isASCIIUpper(b byte) bool { return b >= 'A' && b <= 'Z' }

func hasASCIILetter(s string) bool {
	for i := 0; i < len(s); i++ {
		if isASCIILower(s[i]) || isASCIIUpper(s[i]) {
			return true
		}
	}
	return false
}

func hasASCIIUpper(s string) bool {
	for i := 0; i < len(s); i++ {
		if isASCIIUpper(s[i]) {
			return true
		}
	}
	return false
}

func hasASCIIDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			return true
		}
	}
	return false
}

func allPathPartsStopwords(path string) bool {
	nonEmpty := 0
	for _, p := range strings.Split(path, "/") {
		if p == "" || p == "." {
			continue
		}
		nonEmpty++
		if !anchorStopwords[strings.ToLower(p)] {
			return false
		}
	}
	return nonEmpty > 0
}

// CheckFactPathGrounding checks whether at least one concrete literal non-glob path prefix
// extracted from globs exists on disk under repoRoot. Returns true if repoRoot is empty,
// globs is empty, or no concrete literal prefix can be extracted; returns false if ALL
// extracted concrete path prefixes no longer exist.
func CheckFactPathGrounding(repoRoot string, globs []string) bool {
	root := strings.TrimSpace(repoRoot)
	if root == "" || len(globs) == 0 {
		return true
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		absRoot = filepath.Clean(root)
	}
	extractedAny := false
	for _, pat := range globs {
		prefix := extractLiteralGlobPrefix(pat)
		if prefix == "" {
			continue
		}
		extractedAny = true
		target := filepath.Join(absRoot, filepath.FromSlash(prefix))
		if !isContainedPath(absRoot, target) {
			continue
		}
		if _, serr := os.Stat(target); serr == nil {
			return true
		}
	}
	return !extractedAny
}

func extractLiteralGlobPrefix(pat string) string {
	norm := filepath.ToSlash(strings.TrimSpace(pat))
	if norm == "" || strings.HasPrefix(norm, "/") {
		return ""
	}
	parts := strings.Split(norm, "/")
	literal := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." || strings.ContainsAny(seg, `*?[\`) {
			break
		}
		literal = append(literal, seg)
	}
	if len(literal) == 0 {
		return ""
	}
	return strings.Join(literal, "/")
}
