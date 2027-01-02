package policy

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/procutil"
)

var (
	alwaysBannedPrivBins = map[string]bool{
		"sudo": true, "su": true, "pkexec": true, "doas": true, "run0": true,
		"eval": true, "reboot": true, "shutdown": true, "poweroff": true,
		"fdisk": true, "mount": true, "umount": true,
	}
	shellMutationBins = map[string]bool{
		"rm": true, "rmdir": true, "unlink": true, "mv": true, "cp": true,
		"install": true, "ln": true, "tee": true, "truncate": true, "fallocate": true,
		"dd": true, "patch": true, "chmod": true, "chown": true, "chgrp": true,
		"touch": true, "mkdir": true, "source": true, ".": true,
	}
	shellInterpreters = map[string]bool{
		"sh": true, "bash": true, "zsh": true, "dash": true, "fish": true,
		"ksh": true, "csh": true, "tcsh": true,
	}
	scriptMutationSnippets = []string{
		"open(", "write(", "writelines(", "writefile", "appendfile", "rmsync", "cpsync",
		"unlink", "renamesync", "mkdirsync", "rmdirsync", "chmodsync", "truncatesync",
		"fs.", "file.write", "file.delete", "file.open", "io.write", "io.open",
		"pathlib", "shutil.", "os.remove", "os.rename", "os.replace",
		"os.mkdir", "os.rmdir", "os.chmod", "os.truncate", "os.symlink", "fileutils",
	}
	dangerousEnvVarPrefixes = []string{
		"GIT_",
		"LD_",
		"DYLD_",
		"BASH_FUNC_",
		"PYTHON",
	}
	dangerousEnvVarExact = map[string]bool{
		"PAGER":          true,
		"MANPAGER":       true,
		"LESSOPEN":       true,
		"LESSCLOSE":      true,
		"EDITOR":         true,
		"VISUAL":         true,
		"FCEDIT":         true,
		"BASH_ENV":       true,
		"ENV":            true,
		"ZDOTDIR":        true,
		"PROMPT_COMMAND": true,
		"SHELLOPTS":      true,
		"BASHOPTS":       true,
		"PATH":           true,
		"CDPATH":         true,
		"IFS":            true,
		"SSH_ASKPASS":    true,
		"SUDO_ASKPASS":   true,
		"NODE_OPTIONS":   true,
		"RUBYOPT":        true,
		"RUBYLIB":        true,
		"PERL5OPT":       true,
		"PERL5LIB":       true,
		"GCONV_PATH":     true,
		"HOSTALIASES":    true,
	}
	shellEnvStateBuiltins = map[string]bool{
		"export":   true,
		"declare":  true,
		"typeset":  true,
		"readonly": true,
		"local":    true,
	}
	strictReadOnlyStateBuiltins = map[string]bool{
		"export":   true,
		"declare":  true,
		"typeset":  true,
		"readonly": true,
		"local":    true,
		"set":      true,
		"unset":    true,
		"alias":    true,
		"eval":     true,
		"source":   true,
		".":        true,
	}
)

func isDangerousEnvVar(name string) bool {
	if name == "" {
		return false
	}
	if dangerousEnvVarExact[name] {
		return true
	}
	for _, prefix := range dangerousEnvVarPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func isANSICOrLocaleQuoteToken(tok ShellToken) bool {
	if tok.Kind != TokExpansion {
		return false
	}
	return strings.HasPrefix(tok.Value, "$'") ||
		strings.HasPrefix(tok.Value, `$"`) ||
		tok.Value == "$"
}

// CheckShellCommand validates a shell command against privilege escalation, destructive git flags,
// approvals.deny path access, and (when block_shell_file_mutation, read-only, 3-strike, or replan
// is active) file-mutation detectors.
func (b *Broker) CheckShellCommand(sessionCtx SessionContext, cmd string) error {
	return b.checkShellCommandDepth(sessionCtx, cmd, 0, nil)
}

func (b *Broker) checkShellCommandDepth(sessionCtx SessionContext, cmd string, depth int, parentVars map[string]string) error {
	if depth > 4 {
		return fmt.Errorf("%w: excessive nested shell invocation depth", ErrPolicyDenied)
	}
	if strings.TrimSpace(cmd) == "" {
		return fmt.Errorf("%w: empty shell command", ErrPolicyDenied)
	}
	tokens, err := LexShell(cmd)
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		return fmt.Errorf("%w: empty shell command", ErrPolicyDenied)
	}
	if hasBrace, snippet := hasUnquotedBraceExpansion(cmd); hasBrace {
		return fmt.Errorf("%w: unquoted brace expansion %q forbidden", ErrPolicyDenied, snippet)
	}

	strictReadOnly := sessionCtx.Mode == "ask_plan" ||
		sessionCtx.EditStrategyMode == "read_only" ||
		sessionCtx.ConsecutiveGateFailures >= 3 ||
		sessionCtx.ReplanRequired
	blockMutation := sessionCtx.BlockShellFileMutation || strictReadOnly

	// Check every lexed token for ANSI-C/locale quoting, expansions/redirections (in mutation-blocked mode),
	// and denied paths.
	for _, tok := range tokens {
		if tok.Kind == TokExpansion {
			if isANSICOrLocaleQuoteToken(tok) {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("ANSI-C/locale quoting %q forbidden", tok.Value))
			}
			if blockMutation {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("shell expansion %q forbidden when mutation blocked", tok.Value))
			}
			continue
		}
		if tok.Kind == TokOperator {
			if blockMutation && (tok.Value == ">" || tok.Value == ">>" || tok.Value == "<" || tok.Value == "<<" || tok.Value == "<<<") {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("redirection operator %q forbidden", tok.Value))
			}
			continue
		}
		if tok.Kind != TokWord {
			continue
		}
		if err := b.checkShellArgPath(sessionCtx, tok.Value, blockMutation); err != nil {
			return err
		}
	}

	assignedVars := cloneStringMap(parentVars)

	// Split into command segments on control/pipe operators, keeping TokExpansion for
	// command-position expansion rejection and variable-expansion deny-glob checking.
	var seg []ShellToken
	flushSeg := func() error {
		if len(seg) == 0 {
			return nil
		}
		s := seg
		seg = nil
		return b.checkCommandSegment(sessionCtx, s, blockMutation, strictReadOnly, depth, assignedVars)
	}
	for _, tok := range tokens {
		if tok.Kind == TokOperator || tok.Kind == TokSubshell {
			if err := flushSeg(); err != nil {
				return err
			}
			continue
		}
		if tok.Kind == TokWord || tok.Kind == TokExpansion {
			seg = append(seg, tok)
		}
	}
	return flushSeg()
}

type shellArg struct {
	value  string
	hasExp bool
}

func nextJoinedSpan(seg []ShellToken, start int) (end int, hasExp bool) {
	hasExp = seg[start].Kind == TokExpansion
	end = start + 1
	for end < len(seg) && seg[end].JoinedPrev {
		if seg[end].Kind == TokExpansion {
			hasExp = true
		}
		end++
	}
	return end, hasExp
}

func collectShellArgs(seg []ShellToken) []shellArg {
	var out []shellArg
	for i := 0; i < len(seg); {
		end, hasExp := nextJoinedSpan(seg, i)
		out = append(out, shellArg{value: joinSpanValues(seg[i:end]), hasExp: hasExp})
		i = end
	}
	return out
}

func joinSpanValues(span []ShellToken) string {
	var b strings.Builder
	for _, tok := range span {
		b.WriteString(tok.Value)
	}
	return b.String()
}

func cloneStringMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func mergeStringMaps(base, overlay map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

func isPOSIXVarStart(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '_'
}

func isPOSIXVarChar(b byte) bool {
	return isPOSIXVarStart(b) || (b >= '0' && b <= '9')
}

func isPOSIXVarName(name string) bool {
	if len(name) == 0 || !isPOSIXVarStart(name[0]) {
		return false
	}
	for i := 1; i < len(name); i++ {
		if !isPOSIXVarChar(name[i]) {
			return false
		}
	}
	return true
}

// parseShellAssignment parses KEY=VAL, KEY+=VAL, KEY[sub]=VAL, and KEY[sub]+=VAL.
func parseShellAssignment(word string) (name, val string, isAppend, hasSubscript, ok bool) {
	eq := strings.IndexByte(word, '=')
	if eq <= 0 {
		return "", "", false, false, false
	}
	lhs := word[:eq]
	val = word[eq+1:]
	if strings.HasSuffix(lhs, "+") {
		isAppend = true
		lhs = lhs[:len(lhs)-1]
	}
	if br := strings.IndexByte(lhs, '['); br > 0 && strings.HasSuffix(lhs, "]") {
		hasSubscript = true
		lhs = lhs[:br]
	}
	if !isPOSIXVarName(lhs) {
		return "", "", false, false, false
	}
	return lhs, val, isAppend, hasSubscript, true
}

func extractSpanAssignment(
	span []ShellToken,
	assignedVars map[string]string,
	homeDir string,
) (name, val string, cands []string, isAppend, hasSubscript, ok bool) {
	if len(span) == 0 || span[0].Kind != TokWord {
		return "", "", nil, false, false, false
	}
	name, valPrefix, isAppend, hasSubscript, ok := parseShellAssignment(span[0].Value)
	if !ok {
		return "", "", nil, false, false, false
	}
	if len(span) == 1 {
		return name, valPrefix, []string{valPrefix}, isAppend, hasSubscript, true
	}
	valTokens := make([]ShellToken, 0, len(span))
	if valPrefix != "" {
		first := span[0]
		first.Value = valPrefix
		valTokens = append(valTokens, first)
	}
	valTokens = append(valTokens, span[1:]...)
	primary, expCands := expandShellSpan(valTokens, assignedVars, homeDir)
	return name, primary, expCands, isAppend, hasSubscript, true
}

func (b *Broker) checkExpandedSegmentSpans(
	sessionCtx SessionContext,
	seg []ShellToken,
	blockMutation bool,
	assignedVars map[string]string,
	homeDir string,
) error {
	for s := 0; s < len(seg); {
		end, hasExp := nextJoinedSpan(seg, s)
		if hasExp {
			_, cands := expandShellSpan(seg[s:end], assignedVars, homeDir)
			for _, cand := range cands {
				if err := b.checkShellArgPath(sessionCtx, cand, blockMutation); err != nil {
					return err
				}
			}
		}
		s = end
	}
	return nil
}

func (b *Broker) checkAndTrackEnvStateBuiltin(
	sessionCtx SessionContext,
	bin string,
	argTokens []ShellToken,
	blockMutation bool,
	assignedVars map[string]string,
	homeDir string,
) error {
	afterDoubleDash := false
	hasNameref := false
	for i := 0; i < len(argTokens); {
		end, _ := nextJoinedSpan(argTokens, i)
		span := argTokens[i:end]
		i = end

		raw := joinSpanValues(span)
		if !afterDoubleDash && raw == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && (strings.HasPrefix(raw, "-") || strings.HasPrefix(raw, "+")) && len(raw) > 1 {
			if (bin == "declare" || bin == "typeset" || bin == "local") && strings.ContainsRune(raw[1:], 'n') {
				hasNameref = true
			}
			continue
		}
		if name, val, cands, isAppend, hasSubscript, ok := extractSpanAssignment(span, assignedVars, homeDir); ok {
			if blockMutation && isDangerousEnvVar(name) {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("dangerous environment variable %q forbidden in %s", name, bin))
			}
			if blockMutation && hasNameref && isDangerousEnvVar(val) {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("dangerous nameref target %q forbidden in %s", val, bin))
			}
			for _, cand := range cands {
				if err := b.checkShellArgPath(sessionCtx, cand, blockMutation); err != nil {
					return err
				}
			}
			effectiveVal := val
			if isAppend && !hasSubscript {
				effectiveVal = assignedVars[name] + val
				if err := b.checkShellArgPath(sessionCtx, effectiveVal, blockMutation); err != nil {
					return err
				}
			}
			if !hasSubscript {
				assignedVars[name] = effectiveVal
			}
			continue
		}
		key := raw
		if br := strings.IndexByte(key, '['); br > 0 {
			key = key[:br]
		}
		if blockMutation && isDangerousEnvVar(key) {
			return b.wrapMutationErr(sessionCtx, fmt.Sprintf("dangerous environment variable %q forbidden in %s", key, bin))
		}
	}
	return nil
}

func trackUnsetVars(args []string, assignedVars map[string]string) {
	afterDoubleDash := false
	for _, a := range args {
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && len(a) > 1 {
			continue
		}
		delete(assignedVars, a)
	}
}

type expandedSpanPart struct {
	literal   string
	unknown   bool
	altValues []string
}

func lookupShellVar(name string, assignedVars map[string]string, homeDir string) (string, bool) {
	if val, ok := assignedVars[name]; ok {
		return val, true
	}
	if name == "HOME" && homeDir != "" {
		return homeDir, true
	}
	return "", false
}

func extractBraceParamOperand(opRest string) (string, bool) {
	for _, op := range []string{":-", ":=", ":+", ":?", "-", "=", "+", "?"} {
		if strings.HasPrefix(opRest, op) {
			return opRest[len(op):], true
		}
	}
	return "", false
}

func expandShellSpan(span []ShellToken, assignedVars map[string]string, homeDir string) (string, []string) {
	return expandShellSpanDepth(span, assignedVars, homeDir, 0)
}

func expandShellSpanDepth(span []ShellToken, assignedVars map[string]string, homeDir string, depth int) (string, []string) {
	parts := parseSpanParts(span, assignedVars, homeDir, depth)
	const unknownPlaceholder = "__ace_var__"

	build := func(useLastAlt bool, unknownMode int) string {
		var sb strings.Builder
		for _, p := range parts {
			if !p.unknown {
				sb.WriteString(p.literal)
				continue
			}
			if len(p.altValues) > 0 {
				if useLastAlt {
					sb.WriteString(p.altValues[len(p.altValues)-1])
				} else {
					sb.WriteString(p.altValues[0])
				}
				continue
			}
			switch unknownMode {
			case 0:
			case 1:
				sb.WriteString(unknownPlaceholder)
			case 2:
				if sb.Len() > 0 && !strings.HasSuffix(sb.String(), "/") {
					sb.WriteByte('/')
				}
				sb.WriteString(unknownPlaceholder)
			}
		}
		return sb.String()
	}

	hasUnknown := false
	hasMultiAlt := false
	for _, p := range parts {
		if p.unknown {
			if len(p.altValues) == 0 {
				hasUnknown = true
			} else if len(p.altValues) > 1 {
				hasMultiAlt = true
			}
		}
	}

	primary := build(false, 0)
	cands := make([]string, 0, 5)
	seen := make(map[string]struct{}, 5)
	addCand := func(s string) {
		if s == "" {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		cands = append(cands, s)
	}

	addCand(primary)
	if hasUnknown {
		addCand(build(false, 1))
		addCand(build(false, 2))
	}
	if hasMultiAlt {
		addCand(build(true, 0))
		if hasUnknown {
			addCand(build(true, 1))
		}
	}
	return primary, cands
}

func parseSpanParts(span []ShellToken, assignedVars map[string]string, homeDir string, depth int) []expandedSpanPart {
	if depth > 4 {
		return []expandedSpanPart{{unknown: true}}
	}
	var parts []expandedSpanPart
	for i := 0; i < len(span); {
		tok := span[i]
		if tok.Kind == TokWord {
			parts = append(parts, expandedSpanPart{literal: tok.Value})
			i++
			continue
		}
		if tok.Kind != TokExpansion {
			i++
			continue
		}

		if tok.Value == "${" {
			if i+1 < len(span) && span[i+1].Kind == TokWord {
				closeTokIdx := -1
				closeByteIdx := -1
				for j := i + 1; j < len(span); j++ {
					if span[j].Kind == TokWord {
						if cb := strings.IndexByte(span[j].Value, '}'); cb >= 0 {
							closeTokIdx = j
							closeByteIdx = cb
							break
						}
					}
				}
				if closeTokIdx == i+1 {
					expr := span[i+1].Value[:closeByteIdx]
					rest := span[i+1].Value[closeByteIdx+1:]
					parts = append(parts, evalBraceExpr(expr, nil, assignedVars, homeDir, depth)...)
					if rest != "" {
						parts = append(parts, expandedSpanPart{literal: rest})
					}
					i += 2
					continue
				}
				if closeTokIdx > i+1 {
					firstVal := span[i+1].Value
					var inner []ShellToken
					inner = append(inner, span[i+2:closeTokIdx]...)
					beforeClose := span[closeTokIdx].Value[:closeByteIdx]
					rest := span[closeTokIdx].Value[closeByteIdx+1:]
					if beforeClose != "" {
						t := span[closeTokIdx]
						t.Value = beforeClose
						inner = append(inner, t)
					}
					parts = append(parts, evalBraceExpr(firstVal, inner, assignedVars, homeDir, depth)...)
					if rest != "" {
						parts = append(parts, expandedSpanPart{literal: rest})
					}
					i = closeTokIdx + 1
					continue
				}
			}
			parts = append(parts, expandedSpanPart{unknown: true})
			i++
			continue
		}

		if len(tok.Value) == 2 && tok.Value[0] == '$' && isPOSIXVarStart(tok.Value[1]) {
			first := tok.Value[1:2]
			if i+1 < len(span) && span[i+1].Kind == TokWord {
				nextVal := span[i+1].Value
				suffixEnd := 0
				for suffixEnd < len(nextVal) && isPOSIXVarChar(nextVal[suffixEnd]) {
					suffixEnd++
				}
				fullName := first + nextVal[:suffixEnd]
				rest := nextVal[suffixEnd:]
				if val, ok := lookupShellVar(fullName, assignedVars, homeDir); ok {
					parts = append(parts, expandedSpanPart{literal: val})
				} else if suffixEnd > 0 {
					matchedAlt := ""
					for pLen := len(fullName) - 1; pLen >= 1; pLen-- {
						if val, ok := lookupShellVar(fullName[:pLen], assignedVars, homeDir); ok {
							matchedAlt = val + fullName[pLen:]
							break
						}
					}
					if matchedAlt != "" {
						parts = append(parts, expandedSpanPart{unknown: true, altValues: []string{matchedAlt}})
					} else {
						parts = append(parts, expandedSpanPart{unknown: true})
					}
				} else {
					parts = append(parts, expandedSpanPart{unknown: true})
				}
				if rest != "" {
					parts = append(parts, expandedSpanPart{literal: rest})
				}
				i += 2
				continue
			}
			if val, ok := lookupShellVar(first, assignedVars, homeDir); ok {
				parts = append(parts, expandedSpanPart{literal: val})
			} else {
				parts = append(parts, expandedSpanPart{unknown: true})
			}
			i++
			continue
		}

		parts = append(parts, expandedSpanPart{unknown: true})
		i++
	}
	return parts
}

func evalBraceExpr(
	firstExpr string,
	trailingTokens []ShellToken,
	assignedVars map[string]string,
	homeDir string,
	depth int,
) []expandedSpanPart {
	nameEnd := 0
	if len(firstExpr) > 0 && isPOSIXVarStart(firstExpr[0]) {
		nameEnd = 1
		for nameEnd < len(firstExpr) && isPOSIXVarChar(firstExpr[nameEnd]) {
			nameEnd++
		}
	}
	if nameEnd == 0 {
		return []expandedSpanPart{{unknown: true}}
	}
	varName := firstExpr[:nameEnd]
	opRest := firstExpr[nameEnd:]

	if opRest == "" && len(trailingTokens) == 0 {
		if val, ok := lookupShellVar(varName, assignedVars, homeDir); ok {
			return []expandedSpanPart{{literal: val}}
		}
		return []expandedSpanPart{{unknown: true}}
	}

	var alts []string
	if val, ok := lookupShellVar(varName, assignedVars, homeDir); ok {
		alts = append(alts, val)
	}
	if fallbackPrefix, ok := extractBraceParamOperand(opRest); ok {
		if len(trailingTokens) == 0 {
			alts = append(alts, fallbackPrefix)
		} else {
			subTokens := make([]ShellToken, 0, 1+len(trailingTokens))
			if fallbackPrefix != "" {
				subTokens = append(subTokens, ShellToken{Kind: TokWord, Value: fallbackPrefix})
			}
			subTokens = append(subTokens, trailingTokens...)
			primaryFallback, _ := expandShellSpanDepth(subTokens, assignedVars, homeDir, depth+1)
			alts = append(alts, primaryFallback)
		}
	}
	if len(alts) > 0 {
		return []expandedSpanPart{{unknown: true, altValues: alts}}
	}
	return []expandedSpanPart{{unknown: true}}
}

func (b *Broker) checkShellArgPath(sessionCtx SessionContext, raw string, blockMutation bool) error {
	for _, cand := range extractShellPathCandidates(raw) {
		if cand == "" || strings.HasPrefix(cand, "http://") || strings.HasPrefix(cand, "https://") {
			continue
		}
		canon, logicalPaths, cerr := b.resolveCanonicalPathWithLogical(sessionCtx.WorktreePath, cand)
		if cerr != nil {
			// A component longer than NAME_MAX (for example a >255-byte jq filter or regex
			// containing '/' that merely looks like a path token) cannot be stat'ed. Only
			// tolerate it when shell file mutation is blocked (so every remaining argument is
			// a read target, never a write target) and only after the security checks below
			// have been applied to the normalized logical path.
			if blockMutation && errors.Is(cerr, syscall.ENAMETOOLONG) {
				if oerr := b.checkOverlongShellArgPath(sessionCtx, cand, blockMutation, cerr); oerr != nil {
					return oerr
				}
				continue
			}
			// Only fail on explicit path-like strings or existing symlink loops.
			if strings.ContainsRune(cand, '/') || strings.HasPrefix(cand, "~") || strings.Contains(cerr.Error(), "symlink loop") {
				return cerr
			}
			continue
		}
		if denied, pat, merr := b.matchesAnyDenyGlobs(canon, logicalPaths); merr != nil {
			return merr
		} else if denied {
			return fmt.Errorf("%w: shell arg %q matches deny glob %q", ErrPolicyDenied, cand, pat)
		}
		if protected, label := b.isDaemonProtectedDir(canon, blockMutation); protected {
			return fmt.Errorf("%w: shell arg %q targets protected %s", ErrPolicyDenied, cand, label)
		}
		if b.isAncestorOfSecretOrDB(canon) {
			return fmt.Errorf("%w: shell arg %q is an ancestor of a protected credential/db path", ErrPolicyDenied, cand)
		}
		if prefix, rest, isGlob := staticGlobDirPrefix(cand); isGlob {
			if err := b.checkShellGlobPrefix(sessionCtx, cand, prefix, rest, blockMutation); err != nil {
				return err
			}
		}
		if blockMutation && isGitSensitivePath(canon) {
			return b.wrapMutationErr(sessionCtx, fmt.Sprintf("shell arg %q targets protected git path", cand))
		}
	}
	return nil
}

type braceFrame struct {
	isParamExp bool
	hasComma   bool
	hasDotDot  bool
	startIdx   int
}

// hasUnquotedBraceExpansion scans raw shell command text with exact single-quote, double-quote,
// and backslash-escape tracking and reports any unquoted brace expansion ({...,...} or
// {... .. ...}) within a single word. Quoted JSON strings (e.g. '{"a":1,"b":2}'), parameter
// expansions (${var:-a,b}), and plain braces without ',' or '..' (e.g. find -exec {}, HEAD@{0})
// are allowed.
func hasUnquotedBraceExpansion(cmd string) (bool, string) {
	state := stateNormal
	var stack []braceFrame
	for i := 0; i < len(cmd); i++ {
		b := cmd[i]
		switch state {
		case stateSingleQuote:
			if b == '\'' {
				state = stateNormal
			}
		case stateDoubleQuote:
			switch b {
			case '"':
				state = stateNormal
			case '\\':
				state = stateDoubleQuoteEscape
			}
		case stateEscape:
			state = stateNormal
		case stateDoubleQuoteEscape:
			state = stateDoubleQuote
		case stateNormal:
			switch b {
			case ' ', '\t', '\n', ';', '&', '|', '<', '>', '(', ')':
				stack = stack[:0]
			case '\'':
				state = stateSingleQuote
			case '"':
				state = stateDoubleQuote
			case '\\':
				state = stateEscape
			case '$':
				if i+1 < len(cmd) && cmd[i+1] == '{' {
					stack = append(stack, braceFrame{isParamExp: true, startIdx: i})
					i++
				}
			case '{':
				stack = append(stack, braceFrame{startIdx: i})
			case ',':
				if n := len(stack); n > 0 && !stack[n-1].isParamExp {
					stack[n-1].hasComma = true
				}
			case '.':
				if i+1 < len(cmd) && cmd[i+1] == '.' {
					if n := len(stack); n > 0 && !stack[n-1].isParamExp {
						stack[n-1].hasDotDot = true
					}
					i++
				}
			case '}':
				if n := len(stack); n > 0 {
					top := stack[n-1]
					stack = stack[:n-1]
					if !top.isParamExp && (top.hasComma || top.hasDotDot) {
						return true, cmd[top.startIdx : i+1]
					}
				}
			}
		}
	}
	return false, ""
}

// staticGlobDirPrefix returns the static directory prefix and trailing glob remainder of a shell
// word containing glob metacharacters ('*', '?', or '['): the segments preceding the first segment
// that holds a metacharacter, and the remaining segments from that first wildcard onward.
// It reports false when the word has no glob metacharacter at all.
func staticGlobDirPrefix(raw string) (prefix, rest string, isGlob bool) {
	if !strings.ContainsAny(raw, "*?[") {
		return "", "", false
	}
	slash := filepath.ToSlash(raw)
	segments := strings.Split(slash, "/")
	prefixSegs := make([]string, 0, len(segments))
	for i, seg := range segments {
		if strings.ContainsAny(seg, "*?[") {
			joined := strings.Join(prefixSegs, "/")
			if joined == "" {
				if strings.HasPrefix(slash, "/") {
					joined = "/"
				} else {
					joined = "."
				}
			}
			return filepath.FromSlash(joined), strings.Join(segments[i:], "/"), true
		}
		prefixSegs = append(prefixSegs, seg)
	}
	return "", "", false
}

// checkShellGlobPrefix denies shell words whose glob metacharacters could expand into a protected
// daemon directory, into a credential/DB ancestor directory, or onto any protected path (even when
// the static prefix is an exempt shared root such as /, /var/lib, /run, or $HOME). The check is
// unconditional (independent of blockMutation) because a glob read is still a read.
func (b *Broker) checkShellGlobPrefix(sessionCtx SessionContext, cand, prefix, rest string, blockMutation bool) error {
	canonPrefix, _, cerr := b.resolveCanonicalPathWithLogical(sessionCtx.WorktreePath, prefix)
	if cerr == nil {
		if protected, label := b.isDaemonProtectedDir(canonPrefix, blockMutation); protected {
			return fmt.Errorf("%w: shell glob arg %q expands into protected %s", ErrPolicyDenied, cand, label)
		}
		if b.isAncestorOfSecretOrDB(canonPrefix) {
			return fmt.Errorf("%w: shell glob arg %q expands into an ancestor of a protected credential/db path", ErrPolicyDenied, cand)
		}
	}
	if b.globMatchesProtectedPath(sessionCtx.WorktreePath, cand, rest, canonPrefix, cerr == nil, blockMutation) {
		return fmt.Errorf("%w: shell glob arg %q matches protected path", ErrPolicyDenied, cand)
	}
	return nil
}

// checkOverlongShellArgPath enforces the same security checks as checkShellArgPath for an
// argument whose filesystem resolution failed with ENAMETOOLONG. The argument is walked
// left-to-right from "/" with full symlink expansion (exactly like
// resolveCanonicalPathWithLogical), so a symlinked parent that points at a denied or protected
// directory is still resolved before an over-long component is tolerated. Only a component
// that is itself longer than NAME_MAX (for example a >255-byte jq filter or regex containing
// '/' that merely looks like a path token) may be tolerated; a PATH_MAX overflow produced by
// normal-length segments, any symlink loop, and any unexpected Lstat failure all fail closed.
// Deny globs, daemon protected dirs, and git-sensitive paths are then checked on both the
// symlink-resolved path and every logical path. Returning nil here means the argument is not a
// security-relevant path at all.
func (b *Broker) checkOverlongShellArgPath(sessionCtx SessionContext, cand string, blockMutation bool, origErr error) error {
	start, err := b.resolveStartPath(sessionCtx.WorktreePath, cand)
	if err != nil {
		return err
	}
	cleaned := filepath.Clean(start)
	logicalPaths := []string{start, cleaned}
	seenLogical := map[string]struct{}{start: {}, cleaned: {}}
	addLogical := func(p string) {
		c := filepath.Clean(p)
		if _, ok := seenLogical[c]; !ok {
			seenLogical[c] = struct{}{}
			logicalPaths = append(logicalPaths, c)
		}
	}

	cur := string(filepath.Separator)
	pending := splitRawSegments(cleaned)
	hops := 0
	steps := 0
	existsOnDisk := true

	for len(pending) > 0 {
		steps++
		if steps > maxResolveSteps {
			return fmt.Errorf("%w: path resolution step limit exceeded: %v", ErrPolicyDenied, origErr)
		}
		seg := pending[0]
		pending = pending[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			cur = filepath.Dir(cur)
			continue
		}

		next := filepath.Join(cur, seg)
		if !existsOnDisk {
			cur = next
			continue
		}
		info, lerr := os.Lstat(next)
		switch {
		case lerr == nil:
			if info.Mode()&os.ModeSymlink != 0 {
				if len(pending) > 0 {
					addLogical(next + string(filepath.Separator) + strings.Join(pending, string(filepath.Separator)))
				} else {
					addLogical(next)
				}
				hops++
				if hops > maxSymlinkHops {
					return fmt.Errorf("%w: symlink loop resolving %q", ErrPolicyDenied, cand)
				}
				target, rerr := os.Readlink(next)
				if rerr != nil {
					return fmt.Errorf("%w: readlink %q: %v", ErrPolicyDenied, next, rerr)
				}
				targetSegs := splitRawSegments(target)
				if filepath.IsAbs(target) {
					cur = string(filepath.Separator)
				}
				combined := make([]string, 0, len(targetSegs)+len(pending))
				combined = append(combined, targetSegs...)
				combined = append(combined, pending...)
				pending = combined
				continue
			}
			cur = next
		case errors.Is(lerr, os.ErrNotExist):
			// Nothing deeper can exist, so the remaining segments are joined lexically onto
			// the already symlink-resolved prefix.
			existsOnDisk = false
			cur = next
		case errors.Is(lerr, syscall.ENAMETOOLONG):
			// Only a single component that is itself longer than NAME_MAX may be tolerated:
			// probing it as a top-level entry yields ENAMETOOLONG as well. A <=NAME_MAX
			// segment whose Lstat overflowed PATH_MAX inside an existing directory is a
			// real path and must fail closed.
			if _, segErr := os.Lstat(string(filepath.Separator) + seg); !errors.Is(segErr, syscall.ENAMETOOLONG) {
				return fmt.Errorf("%w: %v", ErrPolicyDenied, origErr)
			}
			existsOnDisk = false
			cur = next
		default:
			return fmt.Errorf("%w: lstat %q: %v", ErrPolicyDenied, next, lerr)
		}
	}

	resolved := filepath.Clean(cur)
	if denied, pat, merr := b.matchesAnyDenyGlobs(resolved, logicalPaths); merr != nil {
		return merr
	} else if denied {
		return fmt.Errorf("%w: shell arg %q matches deny glob %q", ErrPolicyDenied, cand, pat)
	}
	for _, p := range append([]string{resolved}, logicalPaths...) {
		if protected, label := b.isDaemonProtectedDir(p, blockMutation); protected {
			return fmt.Errorf("%w: shell arg %q targets protected %s", ErrPolicyDenied, cand, label)
		}
	}
	if blockMutation {
		for _, p := range append([]string{resolved}, logicalPaths...) {
			if isGitSensitivePath(p) {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("shell arg %q targets protected git path", cand))
			}
		}
	}
	return nil
}

func (b *Broker) globMatchesProtectedPath(workDir, cand, rest, canonPrefix string, hasCanonPrefix, blockMutation bool) bool {
	var patNorms []string
	if start, err := b.resolveStartPath(workDir, cand); err == nil && start != "" {
		patNorms = appendUniquePath(patNorms, filepath.ToSlash(filepath.Clean(start)))
	}
	if hasCanonPrefix && canonPrefix != "" {
		joined := filepath.ToSlash(canonPrefix)
		if rest != "" {
			if strings.HasSuffix(joined, "/") {
				joined += rest
			} else {
				joined += "/" + rest
			}
		}
		patNorms = appendUniquePath(patNorms, filepath.ToSlash(filepath.Clean(joined)))
	}
	if len(patNorms) == 0 {
		return false
	}

	protected := b.globProtectedPaths(blockMutation)
	for _, patNorm := range patNorms {
		patSegs := splitSlashSegments(patNorm)
		if len(patSegs) == 0 {
			continue
		}
		for _, prot := range protected {
			protSegs := splitSlashSegments(filepath.ToSlash(filepath.Clean(prot)))
			if len(protSegs) == 0 {
				continue
			}
			if globSegsCanHitProtected(patSegs, protSegs) {
				return true
			}
		}
	}
	return false
}

func splitSlashSegments(p string) []string {
	raw := strings.Split(p, "/")
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if s == "" || s == "." {
			continue
		}
		out = append(out, s)
	}
	return out
}

// globSegsCanHitProtected reports whether normalized absolute glob segments patSegs can match
// protSegs itself, a descendant inside protSegs/..., or an ancestor prefix of protSegs (e.g.
// /var/lib/ace-* expanding onto /var/lib/ace-lab before reaching credentials).
func globSegsCanHitProtected(patSegs, protSegs []string) bool {
	pLen := len(patSegs)
	tLen := len(protSegs)
	if pLen == 0 || tLen == 0 {
		return false
	}
	prev := make([]bool, tLen+1)
	curr := make([]bool, tLen+1)
	prev[0] = true

	for i := 1; i <= pLen; i++ {
		clear(curr)
		ps := patSegs[i-1]
		if ps == "**" {
			curr[0] = prev[0]
			for j := 1; j <= tLen; j++ {
				curr[j] = prev[j] || curr[j-1]
			}
		} else {
			for j := 1; j <= tLen; j++ {
				if prev[j-1] && globSegmentMatches(ps, protSegs[j-1]) {
					curr[j] = true
				}
			}
		}
		if curr[tLen] {
			// patSegs[:i] matches protSegs, so patSegs matches protSegs or a descendant of protSegs.
			return true
		}
		prev, curr = curr, prev
	}
	// If the full pattern matches any non-empty prefix of protSegs, it can expand onto protSegs
	// or an ancestor directory of protSegs.
	for j := 1; j <= tLen; j++ {
		if prev[j] {
			return true
		}
	}
	return false
}

func globSegmentMatches(patSeg, targetSeg string) bool {
	okPath, errPath := path.Match(patSeg, targetSeg)
	if errPath == nil && okPath {
		return true
	}
	okGlob, errGlob := glob.MatchGlobstar(patSeg, targetSeg)
	if errGlob == nil && okGlob {
		return true
	}
	// Bash supports POSIX bracket classes (e.g. [[:alpha:]]*, [[:alnum:]_-]*) that path.Match
	// and glob.MatchGlobstar misparse as literal ']'. Over-approximate each POSIX bracket class
	// as '?' (any single rune) and re-check.
	if strings.Contains(patSeg, "[:") || strings.Contains(patSeg, "[.") || strings.Contains(patSeg, "[=") {
		norm := normalizePOSIXCharClasses(patSeg)
		if norm != patSeg {
			if ok, err := path.Match(norm, targetSeg); err == nil && ok {
				return true
			}
			if ok, err := glob.MatchGlobstar(norm, targetSeg); err == nil && ok {
				return true
			}
		}
	}
	return false
}

func normalizePOSIXCharClasses(seg string) string {
	var b strings.Builder
	for i := 0; i < len(seg); i++ {
		if seg[i] != '[' {
			b.WriteByte(seg[i])
			continue
		}
		j := i + 1
		if j < len(seg) && (seg[j] == '!' || seg[j] == '^') {
			j++
		}
		if j < len(seg) && seg[j] == ']' {
			j++
		}
		hasPOSIX := false
		closed := false
		for j < len(seg) {
			if seg[j] == '[' && j+1 < len(seg) && (seg[j+1] == ':' || seg[j+1] == '.' || seg[j+1] == '=') {
				tag := seg[j+1]
				k := j + 2
				for k+1 < len(seg) && (seg[k] != tag || seg[k+1] != ']') {
					k++
				}
				if k+1 < len(seg) {
					hasPOSIX = true
					j = k + 2
					continue
				}
			}
			if seg[j] == ']' {
				closed = true
				j++
				break
			}
			j++
		}
		if hasPOSIX && closed {
			b.WriteByte('?')
			i = j - 1
			continue
		}
		b.WriteByte(seg[i])
	}
	return b.String()
}

func extractShellPathCandidates(raw string) []string {
	candidates := []string{raw}
	if _, val, ok := strings.Cut(raw, "="); ok && val != "" {
		candidates = append(candidates, val)
		if strings.HasPrefix(val, "@") && len(val) > 1 {
			candidates = append(candidates, val[1:])
		}
	}
	if strings.HasPrefix(raw, "@") && len(raw) > 1 {
		candidates = append(candidates, raw[1:])
	} else if strings.HasPrefix(raw, "-") && !strings.HasPrefix(raw, "--") && len(raw) > 2 {
		for k := 2; k < len(raw); k++ {
			if raw[k] == '/' || raw[k] == '~' || raw[k] == '@' {
				sub := raw[k:]
				candidates = append(candidates, sub)
				if raw[k] == '@' && len(sub) > 1 {
					candidates = append(candidates, sub[1:])
				}
				break
			}
		}
	}
	return candidates
}

func (b *Broker) checkCommandSegment(
	sessionCtx SessionContext,
	seg []ShellToken,
	blockMutation, strictReadOnly bool,
	depth int,
	assignedVars map[string]string,
) error {
	homeDir := b.resolveHomeDir()
	idx := 0
	var segEnvAssigns map[string]string
	type pendingAssign struct {
		name         string
		val          string
		hasSubscript bool
	}
	var leadingAssigns []pendingAssign

	for idx < len(seg) {
		end, _ := nextJoinedSpan(seg, idx)
		view := mergeStringMaps(assignedVars, segEnvAssigns)
		name, val, cands, isAppend, hasSubscript, ok := extractSpanAssignment(seg[idx:end], view, homeDir)
		if !ok {
			break
		}
		if blockMutation && isDangerousEnvVar(name) {
			return b.wrapMutationErr(sessionCtx, fmt.Sprintf("dangerous environment variable %q forbidden", name))
		}
		for _, cand := range cands {
			if err := b.checkShellArgPath(sessionCtx, cand, blockMutation); err != nil {
				return err
			}
		}
		effectiveVal := val
		if isAppend && !hasSubscript {
			effectiveVal = view[name] + val
			if err := b.checkShellArgPath(sessionCtx, effectiveVal, blockMutation); err != nil {
				return err
			}
		}
		if segEnvAssigns == nil {
			segEnvAssigns = make(map[string]string)
		}
		if !hasSubscript {
			segEnvAssigns[name] = effectiveVal
		}
		leadingAssigns = append(leadingAssigns, pendingAssign{
			name:         name,
			val:          effectiveVal,
			hasSubscript: hasSubscript,
		})
		idx = end
	}
	if idx >= len(seg) {
		for _, a := range leadingAssigns {
			if !a.hasSubscript {
				assignedVars[a.name] = a.val
			}
		}
		return nil
	}

	activeVars := mergeStringMaps(assignedVars, segEnvAssigns)
	if err := b.checkExpandedSegmentSpans(sessionCtx, seg[idx:], blockMutation, activeVars, homeDir); err != nil {
		return err
	}

	wrapperEnv := make(map[string]string)
	var mutReason string
	var err error
	idx, mutReason, err = peelShellWrappers(seg, idx, blockMutation, wrapperEnv)
	if err != nil {
		return err
	}
	if mutReason != "" {
		return b.wrapMutationErr(sessionCtx, mutReason)
	}
	if len(wrapperEnv) > 0 {
		for k, v := range wrapperEnv {
			if err := b.checkShellArgPath(sessionCtx, v, blockMutation); err != nil {
				return err
			}
			activeVars[k] = v
		}
	}
	if idx >= len(seg) {
		return nil
	}

	cmdEnd, cmdHasExp := nextJoinedSpan(seg, idx)
	if cmdHasExp {
		return fmt.Errorf("%w: shell expansion in command position forbidden", ErrPolicyDenied)
	}
	bin := filepath.Base(seg[idx].Value)
	if len(wrapperEnv) > 0 {
		if err := b.checkExpandedSegmentSpans(sessionCtx, seg[cmdEnd:], blockMutation, activeVars, homeDir); err != nil {
			return err
		}
	}
	sargs := collectShellArgs(seg[cmdEnd:])
	args := make([]string, len(sargs))
	for i, sa := range sargs {
		args[i] = sa.value
	}

	if strictReadOnly && strictReadOnlyStateBuiltins[bin] {
		return b.wrapMutationErr(sessionCtx, fmt.Sprintf("shell state builtin %q forbidden in read-only mode", bin))
	}

	// Always-denied privilege escalation and host-destructive commands (including eval).
	if alwaysBannedPrivBins[bin] || strings.HasPrefix(bin, "mkfs") {
		return fmt.Errorf("%w: command %q forbidden", ErrPolicyDenied, bin)
	}

	if shellEnvStateBuiltins[bin] {
		if err := b.checkAndTrackEnvStateBuiltin(sessionCtx, bin, seg[cmdEnd:], blockMutation, assignedVars, homeDir); err != nil {
			return err
		}
	} else if bin == "unset" {
		trackUnsetVars(args, assignedVars)
	} else if bin == ":" {
		for _, a := range leadingAssigns {
			if !a.hasSubscript {
				assignedVars[a.name] = a.val
			}
		}
	}

	// Recursively inspect inline shells (sh -c "...", bash -ce "...", etc.).
	if shellInterpreters[bin] {
		if handled, rerr := b.checkInlineShellRecursion(sessionCtx, bin, sargs, blockMutation, strictReadOnly, depth, activeVars); handled {
			return rerr
		}
		if strictReadOnly {
			return b.wrapMutationErr(sessionCtx, "shell script invocation forbidden in read-only mode")
		}
	}

	// Inspect git subcommands (skipping global flags).
	if bin == "git" {
		return b.checkGitSegment(sessionCtx, args, blockMutation, strictReadOnly)
	}

	if err := b.checkRecursiveSharedRootRead(sessionCtx, bin, seg[cmdEnd:], activeVars, homeDir); err != nil {
		return err
	}

	if err := b.checkAlwaysDeniedToolFlags(sessionCtx, bin, args); err != nil {
		return err
	}

	if !blockMutation {
		return nil
	}

	if shellMutationBins[bin] {
		return b.wrapMutationErr(sessionCtx, fmt.Sprintf("mutating command %q forbidden", bin))
	}
	if err := b.checkMutatingToolFlags(sessionCtx, bin, args); err != nil {
		return err
	}
	if strictReadOnly {
		return b.checkStrictReadOnlyTool(sessionCtx, bin, args)
	}
	return nil
}

type expandedShellArg struct {
	primary string
	cands   []string
}

func collectExpandedShellArgs(argTokens []ShellToken, activeVars map[string]string, homeDir string) []expandedShellArg {
	var out []expandedShellArg
	for i := 0; i < len(argTokens); {
		end, hasExp := nextJoinedSpan(argTokens, i)
		span := argTokens[i:end]
		i = end
		if hasExp {
			primary, cands := expandShellSpan(span, activeVars, homeDir)
			out = append(out, expandedShellArg{primary: primary, cands: cands})
		} else {
			val := joinSpanValues(span)
			out = append(out, expandedShellArg{primary: val, cands: []string{val}})
		}
	}
	return out
}

// checkRecursiveSharedRootRead denies recursive directory traversal tools (rg, grep -r/-R, find,
// fd, ag, tree, ls -R, du, tar, cp -r/-R/-a) when any target path resolves to an exempt shared
// OS/mount root (/, /var, /var/lib, /run, /tmp, $HOME, ...) that is a strict ancestor of a
// protected credential or daemon DB path. Non-recursive reads (e.g. ls /run) remain allowed.
func (b *Broker) checkRecursiveSharedRootRead(
	sessionCtx SessionContext,
	bin string,
	argTokens []ShellToken,
	activeVars map[string]string,
	homeDir string,
) error {
	switch bin {
	case "rg", "ripgrep", "grep", "egrep", "fgrep", "find", "fd", "fdfind", "ag", "ast-grep", "sg", "tree", "ls", "du", "tar", "gtar", "cp":
	default:
		return nil
	}
	eargs := collectExpandedShellArgs(argTokens, activeVars, homeDir)
	recursive, pathCands := collectRecursiveReadPathCandidates(bin, eargs)
	if !recursive {
		return nil
	}
	for _, cand := range pathCands {
		for _, pathCand := range extractShellPathCandidates(cand) {
			if pathCand == "" || strings.HasPrefix(pathCand, "http://") || strings.HasPrefix(pathCand, "https://") {
				continue
			}
			canon, _, err := b.resolveCanonicalPathWithLogical(sessionCtx.WorktreePath, pathCand)
			if err != nil {
				continue
			}
			if b.isExemptSharedRootAncestorOfSecretOrDB(canon) {
				return fmt.Errorf("%w: recursive command %q on shared root ancestor %q of protected credential/db path forbidden", ErrPolicyDenied, bin, pathCand)
			}
		}
	}
	return nil
}

func appendExpandedArgCands(dst []string, arg expandedShellArg) []string {
	if len(arg.cands) > 0 {
		return append(dst, arg.cands...)
	}
	if arg.primary != "" {
		return append(dst, arg.primary)
	}
	return dst
}

func longFlagTakesValue(flag string, valueFlags []string) bool {
	for _, vf := range valueFlags {
		if flag == vf {
			return true
		}
	}
	return false
}

func shortFlagBundleConsumesNext(arg, shortValFlags string) bool {
	if !strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "--") || len(arg) < 2 {
		return false
	}
	for k := 1; k < len(arg); k++ {
		if strings.IndexByte(shortValFlags, arg[k]) >= 0 {
			return k == len(arg)-1
		}
	}
	return false
}

// findDeniedShortFlagLetter scans args (stopping at "--") for a short flag bundle containing any
// letter in deniedLetters and returns the offending argument. Letters listed in shortValFlags are
// treated as value-consuming, so an attached or following flag value is never misread as further
// option letters (e.g. "fd -e x" or "yq -o json" are not denied).
func findDeniedShortFlagLetter(args []string, shortValFlags, deniedLetters string) (string, byte) {
	afterDoubleDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if afterDoubleDash || !strings.HasPrefix(a, "-") || strings.HasPrefix(a, "--") || len(a) < 2 {
			continue
		}
		for k := 1; k < len(a); k++ {
			if strings.IndexByte(deniedLetters, a[k]) >= 0 {
				return a, a[k]
			}
			if strings.IndexByte(shortValFlags, a[k]) >= 0 {
				if k == len(a)-1 {
					i++
				}
				break
			}
		}
	}
	return "", 0
}

func collectRecursiveReadPathCandidates(bin string, args []expandedShellArg) (bool, []string) {
	switch bin {
	case "rg", "ripgrep", "ag":
		return collectSearchToolPaths(bin, args, true)
	case "grep", "egrep", "fgrep":
		return collectSearchToolPaths(bin, args, false)
	case "find":
		return true, collectFindStartPaths(args)
	case "fd", "fdfind":
		return true, collectFdPaths(args)
	case "ast-grep", "sg":
		return true, collectAstGrepPaths(args)
	case "tree":
		return true, collectPositionalPaths(args, "LPIoHT", []string{"--charset", "--filelimit", "--timefmt", "--sort", "--fromfile"}, true)
	case "du":
		return true, collectPositionalPaths(args, "BdtX", []string{"--block-size", "--max-depth", "--threshold", "--time-style", "--exclude-from", "--exclude"}, true)
	case "ls":
		return collectLsRecursivePaths(args)
	case "cp":
		return collectCpRecursivePaths(args)
	case "tar", "gtar":
		return true, collectTarPaths(args)
	default:
		return false, nil
	}
}

var (
	rgLongValFlags = []string{
		"--after-context", "--before-context", "--context", "--context-separator",
		"--color", "--colors", "--encoding", "--engine", "--field-context-separator",
		"--field-match-separator", "--file", "--glob", "--iglob", "--hostname-bin",
		"--hyperlink-format", "--ignore-file", "--max-columns", "--max-count",
		"--max-depth", "--max-filesize", "--path-separator", "--pre", "--pre-glob",
		"--regexp", "--replace", "--sort", "--sortr", "--threads", "--type",
		"--type-add", "--type-clear", "--type-not",
	}
	grepLongValFlags = []string{
		"--after-context", "--before-context", "--context", "--devices", "--directories",
		"--regexp", "--file", "--max-count", "--label", "--exclude", "--exclude-from",
		"--exclude-dir", "--include", "--binary-files", "--color", "--colour",
	}
	agLongValFlags = []string{
		"--depth", "--ignore", "--ignore-dir", "--file-search-regex", "--workers",
		"--width", "--after", "--before", "--context", "--max-count", "--path-to-ignore",
	}
	fdLongValFlags = []string{
		"--max-depth", "--min-depth", "--exact-depth", "--type", "--extension",
		"--exclude", "--color", "--threads", "--size", "--changed-within",
		"--changed-before", "--ignore-file", "--exec", "--exec-batch", "--format",
		"--path-separator", "--strip-cwd-prefix", "--max-results", "--max-buffer-time",
	}
	// ast-grep / sg is always recursive; these long flags consume a value so the
	// following token is not mistaken for a search root. "--json" is intentionally absent: it
	// takes an OPTIONAL value, so `ast-grep -p foo --json /` must still treat / as a search root.
	astGrepLongValFlags = []string{
		"--pattern", "--lang", "--rewrite", "--config", "--format", "--globs",
		"--selector", "--context", "--before", "--after", "--threads", "--color",
		"--rule", "--filter", "--inspect",
	}
)

const astGrepShortValFlags = "plrcfABC"

func collectSearchToolPaths(bin string, args []expandedShellArg, alwaysRecursive bool) (bool, []string) {
	recursive := alwaysRecursive
	hasExplicitPattern := false
	afterDoubleDash := false
	var positionals []expandedShellArg

	var shortValFlags string
	var longValFlags []string
	switch bin {
	case "rg", "ripgrep":
		shortValFlags = "ABCEfgjMmrtTde"
		longValFlags = rgLongValFlags
	case "ag":
		shortValFlags = "ABCGgmp"
		longValFlags = agLongValFlags
	default: // grep, egrep, fgrep
		shortValFlags = "ABCdDefm"
		longValFlags = grepLongValFlags
	}

	for i := 0; i < len(args); i++ {
		a := args[i].primary
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && a != "-" {
			if strings.HasPrefix(a, "--") {
				flag, val, hasEq := strings.Cut(a, "=")
				switch {
				case flag == "--recursive" || flag == "--dereference-recursive":
					recursive = true
				case flag == "--directories":
					dirMode := val
					if !hasEq && i+1 < len(args) {
						dirMode = args[i+1].primary
					}
					if dirMode == "recurse" {
						recursive = true
					}
				case flag == "--regexp" || flag == "--file":
					hasExplicitPattern = true
				case (bin == "rg" || bin == "ripgrep") && flag == "--files":
					hasExplicitPattern = true
				}
				if !hasEq && longFlagTakesValue(flag, longValFlags) && i+1 < len(args) {
					i++
				}
				continue
			}
			for k := 1; k < len(a); k++ {
				ch := a[k]
				if !alwaysRecursive && (ch == 'r' || ch == 'R') {
					recursive = true
				}
				if !alwaysRecursive && ch == 'd' {
					dirMode := ""
					if k+1 < len(a) {
						dirMode = a[k+1:]
					} else if i+1 < len(args) {
						dirMode = args[i+1].primary
						i++
					}
					if dirMode == "recurse" {
						recursive = true
					}
					break
				}
				if ch == 'e' || ch == 'f' || (bin == "ag" && ch == 'g') {
					hasExplicitPattern = true
				}
				if strings.IndexByte(shortValFlags, ch) >= 0 {
					if k == len(a)-1 && i+1 < len(args) {
						i++
					}
					break
				}
			}
			continue
		}
		positionals = append(positionals, args[i])
	}
	if !recursive {
		return false, nil
	}
	startIdx := 0
	if !hasExplicitPattern && len(positionals) > 0 {
		startIdx = 1
	}
	var out []string
	for _, p := range positionals[startIdx:] {
		out = appendExpandedArgCands(out, p)
	}
	if len(out) == 0 {
		out = append(out, ".")
	}
	return true, out
}

func collectFindStartPaths(args []expandedShellArg) []string {
	i := 0
	for i < len(args) {
		a := args[i].primary
		if a == "-H" || a == "-L" || a == "-P" || strings.HasPrefix(a, "-O") {
			i++
			continue
		}
		if a == "-D" {
			i += 2
			continue
		}
		break
	}
	if i < len(args) && args[i].primary == "--" {
		i++
	}
	var out []string
	for ; i < len(args); i++ {
		a := args[i].primary
		if a == "" || strings.HasPrefix(a, "-") || a == "!" || a == "(" || a == "," {
			break
		}
		out = appendExpandedArgCands(out, args[i])
	}
	if len(out) == 0 {
		out = append(out, ".")
	}
	return out
}

func collectFdPaths(args []expandedShellArg) []string {
	afterDoubleDash := false
	var explicitPaths []string
	var positionals []expandedShellArg
	for i := 0; i < len(args); i++ {
		a := args[i].primary
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && a != "-" {
			if strings.HasPrefix(a, "--") {
				flag, val, hasEq := strings.Cut(a, "=")
				if flag == "--search-path" || flag == "--base-directory" {
					if hasEq {
						explicitPaths = append(explicitPaths, val)
					} else if i+1 < len(args) {
						explicitPaths = appendExpandedArgCands(explicitPaths, args[i+1])
						i++
					}
					continue
				}
				if !hasEq && longFlagTakesValue(flag, fdLongValFlags) && i+1 < len(args) {
					i++
				}
				continue
			}
			if shortFlagBundleConsumesNext(a, "dteEcjSxX") && i+1 < len(args) {
				i++
			}
			continue
		}
		positionals = append(positionals, args[i])
	}
	out := append([]string(nil), explicitPaths...)
	if len(positionals) >= 2 {
		for _, p := range positionals[1:] {
			out = appendExpandedArgCands(out, p)
		}
	}
	if len(out) == 0 {
		out = append(out, ".")
	}
	return out
}

// collectAstGrepPaths returns candidate search roots for ast-grep/sg, which is always recursive.
// A leading positional subcommand ("run", "scan", "test") is skipped so it is not treated as a path.
func collectAstGrepPaths(args []expandedShellArg) []string {
	afterDoubleDash := false
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i].primary
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && a != "-" {
			if strings.HasPrefix(a, "--") {
				flag, _, hasEq := strings.Cut(a, "=")
				if !hasEq && longFlagTakesValue(flag, astGrepLongValFlags) && i+1 < len(args) {
					i++
				}
				continue
			}
			if shortFlagBundleConsumesNext(a, astGrepShortValFlags) && i+1 < len(args) {
				i++
			}
			continue
		}
		if len(out) == 0 && isAstGrepPositionalSubcommand(a) {
			continue
		}
		out = appendExpandedArgCands(out, args[i])
	}
	if len(out) == 0 {
		out = append(out, ".")
	}
	return out
}

func isAstGrepPositionalSubcommand(a string) bool {
	switch a {
	case "run", "scan", "test":
		return true
	}
	return false
}

// astGrepFirstPositional returns the first non-flag positional argument of an ast-grep/sg
// invocation, skipping values of value-consuming short and long flags, or "" when the invocation
// only carries flags. It is used to detect filesystem-scaffolding subcommands such as "new".
func astGrepFirstPositional(args []string) string {
	afterDoubleDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && a != "-" {
			if strings.HasPrefix(a, "--") {
				flag, _, hasEq := strings.Cut(a, "=")
				if !hasEq && longFlagTakesValue(flag, astGrepLongValFlags) && i+1 < len(args) {
					i++
				}
				continue
			}
			if shortFlagBundleConsumesNext(a, astGrepShortValFlags) && i+1 < len(args) {
				i++
			}
			continue
		}
		return a
	}
	return ""
}

// checkAlwaysDeniedToolFlags rejects tool invocations that are dangerous in every tier, even when
// shell file mutation is allowed. Linux shadow sg(1) shares its name with the ast-grep "sg" alias
// but executes an arbitrary command string via `sg <group> -c '<cmd>'`.
func (b *Broker) checkAlwaysDeniedToolFlags(sessionCtx SessionContext, bin string, args []string) error {
	if bin != "sg" {
		return nil
	}
	if arg, _ := findDeniedShortFlagLetter(args, astGrepShortValFlags, "c"); arg != "" {
		return fmt.Errorf("%w: sg command execution flag %q forbidden", ErrPolicyDenied, arg)
	}
	return nil
}

func collectPositionalPaths(args []expandedShellArg, shortValFlags string, longValFlags []string, defaultDot bool) []string {
	afterDoubleDash := false
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i].primary
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && a != "-" {
			if strings.HasPrefix(a, "--") {
				flag, _, hasEq := strings.Cut(a, "=")
				if !hasEq && longFlagTakesValue(flag, longValFlags) && i+1 < len(args) {
					i++
				}
				continue
			}
			if shortFlagBundleConsumesNext(a, shortValFlags) && i+1 < len(args) {
				i++
			}
			continue
		}
		out = appendExpandedArgCands(out, args[i])
	}
	if len(out) == 0 && defaultDot {
		out = append(out, ".")
	}
	return out
}

func collectLsRecursivePaths(args []expandedShellArg) (bool, []string) {
	recursive := false
	afterDoubleDash := false
	longValFlags := []string{
		"--ignore", "--tabsize", "--width", "--block-size", "--color", "--format",
		"--hide", "--indicator-style", "--quoting-style", "--sort", "--time", "--time-style",
	}
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i].primary
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && a != "-" {
			if strings.HasPrefix(a, "--") {
				flag, _, hasEq := strings.Cut(a, "=")
				if flag == "--recursive" {
					recursive = true
				}
				if !hasEq && longFlagTakesValue(flag, longValFlags) && i+1 < len(args) {
					i++
				}
				continue
			}
			for k := 1; k < len(a); k++ {
				if a[k] == 'R' {
					recursive = true
				}
				if strings.IndexByte("ITw", a[k]) >= 0 {
					if k == len(a)-1 && i+1 < len(args) {
						i++
					}
					break
				}
			}
			continue
		}
		out = appendExpandedArgCands(out, args[i])
	}
	if !recursive {
		return false, nil
	}
	if len(out) == 0 {
		out = append(out, ".")
	}
	return true, out
}

func collectCpRecursivePaths(args []expandedShellArg) (bool, []string) {
	recursive := false
	afterDoubleDash := false
	longValFlags := []string{"--suffix", "--target-directory", "--backup", "--preserve", "--no-preserve", "--reflink", "--sparse"}
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i].primary
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && a != "-" {
			if strings.HasPrefix(a, "--") {
				flag, _, hasEq := strings.Cut(a, "=")
				if flag == "--recursive" || flag == "--archive" {
					recursive = true
				}
				if !hasEq && longFlagTakesValue(flag, longValFlags) && i+1 < len(args) {
					i++
				}
				continue
			}
			for k := 1; k < len(a); k++ {
				if a[k] == 'r' || a[k] == 'R' || a[k] == 'a' {
					recursive = true
				}
				if strings.IndexByte("St", a[k]) >= 0 {
					if k == len(a)-1 && i+1 < len(args) {
						i++
					}
					break
				}
			}
			continue
		}
		out = appendExpandedArgCands(out, args[i])
	}
	if !recursive {
		return false, nil
	}
	return true, out
}

func collectTarPaths(args []expandedShellArg) []string {
	afterDoubleDash := false
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i].primary
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if i == 0 && !strings.HasPrefix(a, "-") && !strings.ContainsRune(a, '/') {
			// Legacy bundled tar flags without leading '-' (e.g. "tar czf out.tar /var/lib").
			for k := 0; k < len(a); k++ {
				switch a[k] {
				case 'f', 'T', 'X', 'b', 'L', 'V':
					if i+1 < len(args) {
						i++
					}
				case 'C':
					if i+1 < len(args) {
						i++
						out = appendExpandedArgCands(out, args[i])
					}
				}
			}
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && a != "-" {
			if strings.HasPrefix(a, "--") {
				flag, val, hasEq := strings.Cut(a, "=")
				if flag == "--directory" {
					if hasEq {
						out = append(out, val)
					} else if i+1 < len(args) {
						out = appendExpandedArgCands(out, args[i+1])
						i++
					}
					continue
				}
				if !hasEq && longFlagTakesValue(flag, []string{"--file", "--files-from", "--exclude-from", "--exclude", "--transform", "--strip-components"}) && i+1 < len(args) {
					i++
				}
				continue
			}
			for k := 1; k < len(a); k++ {
				switch a[k] {
				case 'C':
					if k+1 < len(a) {
						out = append(out, a[k+1:])
					} else if i+1 < len(args) {
						out = appendExpandedArgCands(out, args[i+1])
						i++
					}
					k = len(a)
				case 'f', 'T', 'X', 'b', 'L', 'V':
					if k == len(a)-1 && i+1 < len(args) {
						i++
					}
					k = len(a)
				}
			}
			continue
		}
		out = appendExpandedArgCands(out, args[i])
	}
	return out
}

func (b *Broker) checkInlineShellRecursion(sessionCtx SessionContext, bin string, sargs []shellArg, blockMutation, strictReadOnly bool, depth int, parentVars map[string]string) (bool, error) {
	sawC := false
	scriptIdx := -1
	for i := 0; i < len(sargs); i++ {
		a := sargs[i].value
		if a == "--" || a == "-" {
			if sawC {
				scriptIdx = i + 1
				break
			}
			return false, nil
		}
		if a == "-o" || a == "+o" || a == "-O" || a == "+O" {
			i++
			continue
		}
		if a == "--rcfile" || strings.HasPrefix(a, "--rcfile=") || a == "--init-file" || strings.HasPrefix(a, "--init-file=") {
			if strictReadOnly {
				return false, nil
			}
			if sawC {
				return true, b.wrapMutationErr(sessionCtx, fmt.Sprintf("inline %s -c with %q forbidden", bin, a))
			}
			if a == "--rcfile" || a == "--init-file" {
				i++
			}
			continue
		}
		if bin == "fish" && (a == "--command" || strings.HasPrefix(a, "--command=")) {
			if sargs[i].hasExp {
				return true, b.wrapMutationErr(sessionCtx, fmt.Sprintf("shell expansion in inline %s --command forbidden", bin))
			}
			if rest, ok := strings.CutPrefix(a, "--command="); ok {
				if blockMutation && i+1 < len(sargs) {
					return true, b.wrapMutationErr(sessionCtx, fmt.Sprintf("trailing positional arguments after %s --command script forbidden", bin))
				}
				return true, b.checkShellCommandDepth(sessionCtx, rest, depth+1, parentVars)
			}
			if i+1 >= len(sargs) {
				return true, b.wrapMutationErr(sessionCtx, fmt.Sprintf("missing command script after %s --command", bin))
			}
			if sargs[i+1].hasExp {
				return true, b.wrapMutationErr(sessionCtx, fmt.Sprintf("shell expansion in inline %s --command forbidden", bin))
			}
			if blockMutation && i+2 < len(sargs) {
				return true, b.wrapMutationErr(sessionCtx, fmt.Sprintf("trailing positional arguments after %s --command script forbidden", bin))
			}
			return true, b.checkShellCommandDepth(sessionCtx, sargs[i+1].value, depth+1, parentVars)
		}
		if !strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "+") {
			if sawC {
				scriptIdx = i
				break
			}
			return false, nil
		}
		if sargs[i].hasExp {
			return true, b.wrapMutationErr(sessionCtx, fmt.Sprintf("shell expansion in %s option %q forbidden", bin, a))
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'c') {
			if bin == "fish" && len(a) > 2 {
				return true, b.wrapMutationErr(sessionCtx, fmt.Sprintf("bundled inline %s -c flag %q forbidden", bin, a))
			}
			// POSIX short-flag bundles containing -c (e.g. -c, -ce, -xc) only contain ASCII letter flags;
			// the script is always the next operand, never an inline attached suffix.
			for k := 1; k < len(a); k++ {
				ch := a[k]
				if (ch < 'a' || ch > 'z') && (ch < 'A' || ch > 'Z') {
					return true, b.wrapMutationErr(sessionCtx, fmt.Sprintf("malformed inline %s -c flag %q forbidden", bin, a))
				}
			}
			sawC = true
			i += strings.Count(a[1:], "o") + strings.Count(a[1:], "O")
			continue
		}
		if (strings.HasPrefix(a, "-") || strings.HasPrefix(a, "+")) && !strings.HasPrefix(a, "--") && len(a) > 1 {
			i += strings.Count(a[1:], "o") + strings.Count(a[1:], "O")
		}
	}
	if !sawC {
		return false, nil
	}
	if scriptIdx < 0 || scriptIdx >= len(sargs) {
		return true, b.wrapMutationErr(sessionCtx, fmt.Sprintf("missing command script after %s -c", bin))
	}
	if sargs[scriptIdx].hasExp {
		return true, b.wrapMutationErr(sessionCtx, fmt.Sprintf("shell expansion in inline %s -c command forbidden", bin))
	}
	if blockMutation && scriptIdx+1 < len(sargs) {
		return true, b.wrapMutationErr(sessionCtx, fmt.Sprintf("trailing positional arguments after %s -c script forbidden", bin))
	}
	return true, b.checkShellCommandDepth(sessionCtx, sargs[scriptIdx].value, depth+1, parentVars)
}

func (b *Broker) checkMutatingToolFlags(sessionCtx SessionContext, bin string, args []string) error {
	switch bin {
	case "sed":
		for _, a := range args {
			if isSedInPlaceFlag(a) {
				return b.wrapMutationErr(sessionCtx, "sed -i/--in-place forbidden")
			}
		}
	case "perl":
		for _, a := range args {
			if isPerlInPlaceFlag(a) {
				return b.wrapMutationErr(sessionCtx, "perl -i/-pi forbidden")
			}
		}
		if hasInlineScriptMutation(args) {
			return b.wrapMutationErr(sessionCtx, "inline perl script file mutation forbidden")
		}
	case "awk", "gawk", "mawk", "nawk":
		for _, a := range args {
			if a == "-i" || strings.HasPrefix(a, "-i") {
				return b.wrapMutationErr(sessionCtx, "awk -i inplace forbidden")
			}
		}
	case "rg", "ripgrep", "grep":
		for _, a := range args {
			if a == "--" {
				break
			}
			if a == "--pre" || strings.HasPrefix(a, "--pre=") {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("%s flag %q forbidden", bin, a))
			}
		}
	case "find":
		for _, a := range args {
			flag, _, _ := strings.Cut(a, "=")
			if findDeniedFlags[flag] || strings.HasPrefix(flag, "-exec") ||
				strings.HasPrefix(flag, "-ok") || strings.HasPrefix(flag, "-fprint") {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("find mutating/exec flag %q forbidden", a))
			}
		}
	case "fd", "fdfind":
		// fd -x/--exec and -X/--exec-batch execute arbitrary commands for each match.
		for _, a := range args {
			if a == "--" {
				break
			}
			flag, _, _ := strings.Cut(a, "=")
			if flag == "--exec" || flag == "--exec-batch" {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("%s exec flag %q forbidden", bin, a))
			}
		}
		if arg, _ := findDeniedShortFlagLetter(args, "dteEcjSxX", "xX"); arg != "" {
			return b.wrapMutationErr(sessionCtx, fmt.Sprintf("%s exec flag %q forbidden", bin, arg))
		}
	case "ast-grep", "sg":
		// ast-grep -r/--rewrite, -U/--update-all, and -i/--interactive rewrite files in place,
		// and the "new" subcommand scaffolds files on disk.
		for _, a := range args {
			if a == "--" {
				break
			}
			flag, _, _ := strings.Cut(a, "=")
			switch flag {
			case "--rewrite", "--update-all", "--interactive":
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("%s mutating flag %q forbidden", bin, a))
			}
		}
		if arg, _ := findDeniedShortFlagLetter(args, astGrepShortValFlags, "rUi"); arg != "" {
			return b.wrapMutationErr(sessionCtx, fmt.Sprintf("%s mutating flag %q forbidden", bin, arg))
		}
		if astGrepFirstPositional(args) == "new" {
			return b.wrapMutationErr(sessionCtx, fmt.Sprintf("%s mutating subcommand %q forbidden", bin, "new"))
		}
	case "yq":
		// yq -i/--inplace rewrites the input document in place, and -s/--split-exp/--split-exp-file
		// write one output file per split document.
		for _, a := range args {
			if a == "--" {
				break
			}
			flag, _, _ := strings.Cut(a, "=")
			switch flag {
			case "--inplace":
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("yq in-place flag %q forbidden", a))
			case "--split-exp", "--split-exp-file":
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("yq split flag %q forbidden", a))
			}
		}
		if arg, letter := findDeniedShortFlagLetter(args, "oIps", "is"); arg != "" {
			kind := "in-place"
			if letter == 's' {
				kind = "split"
			}
			return b.wrapMutationErr(sessionCtx, fmt.Sprintf("yq %s flag %q forbidden", kind, arg))
		}
	case "difft":
		// difftastic is read-only; nothing to deny beyond the shared recursive/path checks.
	default:
		if strings.HasPrefix(bin, "python") || bin == "node" || bin == "deno" || bin == "bun" ||
			bin == "ruby" || bin == "php" || bin == "lua" {
			if hasInlineScriptMutation(args) {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("inline %s script file mutation forbidden", bin))
			}
		}
	}
	return nil
}

var strictReadOnlyBlockedBins = map[string]bool{
	"parallel": true,
	"watch":    true,
	"tar":      true,
	"zip":      true,
	"unzip":    true,
	"gzip":     true,
	"gunzip":   true,
	"bzip2":    true,
	"xz":       true,
	"zstd":     true,
	"7z":       true,
	"cpio":     true,
}

func isStrictReadOnlyBlockedInterpreter(bin string) bool {
	if strings.HasPrefix(bin, "python") {
		return true
	}
	switch bin {
	case "node", "nodejs", "deno", "bun", "ruby", "php", "lua", "perl", "awk", "gawk", "mawk", "nawk":
		return true
	}
	return false
}

func (b *Broker) checkStrictReadOnlyTool(sessionCtx SessionContext, bin string, args []string) error {
	if isStrictReadOnlyBlockedInterpreter(bin) {
		if len(args) == 1 && (args[0] == "--version" || args[0] == "-V" || args[0] == "-v") {
			return nil
		}
		return b.wrapMutationErr(sessionCtx, fmt.Sprintf("script interpreter %q forbidden in read-only mode", bin))
	}
	if strictReadOnlyBlockedBins[bin] {
		return b.wrapMutationErr(sessionCtx, fmt.Sprintf("command %q forbidden in read-only mode", bin))
	}
	switch bin {
	case "sed":
		return b.checkStrictReadOnlySed(sessionCtx, args)
	case "curl":
		return b.checkStrictReadOnlyCurl(sessionCtx, args)
	case "wget":
		return b.checkStrictReadOnlyWget(sessionCtx, args)
	}
	return nil
}

func (b *Broker) checkStrictReadOnlySed(sessionCtx SessionContext, args []string) error {
	var scripts []string
	var firstPositional string
	hasPositional := false
	afterDoubleDash := false

	for i := 0; i < len(args); i++ {
		a := args[i]
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && a != "-" {
			if strings.HasPrefix(a, "--") {
				switch {
				case a == "--file" || strings.HasPrefix(a, "--file="):
					return b.wrapMutationErr(sessionCtx, fmt.Sprintf("sed flag %q forbidden in read-only mode", a))
				case a == "--expression":
					if i+1 >= len(args) {
						return b.wrapMutationErr(sessionCtx, "sed missing script after --expression in read-only mode")
					}
					scripts = append(scripts, args[i+1])
					i++
				case strings.HasPrefix(a, "--expression="):
					scripts = append(scripts, strings.TrimPrefix(a, "--expression="))
				case a == "--line-length":
					if i+1 < len(args) {
						i++
					}
				}
				continue
			}
			for k := 1; k < len(a); k++ {
				switch a[k] {
				case 'f':
					return b.wrapMutationErr(sessionCtx, fmt.Sprintf("sed flag %q forbidden in read-only mode", a))
				case 'e':
					if k+1 < len(a) {
						scripts = append(scripts, a[k+1:])
					} else {
						if i+1 >= len(args) {
							return b.wrapMutationErr(sessionCtx, fmt.Sprintf("sed missing script after %s in read-only mode", a))
						}
						scripts = append(scripts, args[i+1])
						i++
					}
					k = len(a)
				case 'l':
					if k == len(a)-1 && i+1 < len(args) {
						i++
					}
					k = len(a)
				}
			}
			continue
		}
		if !hasPositional {
			firstPositional = a
			hasPositional = true
		}
	}
	if len(scripts) == 0 && hasPositional {
		scripts = append(scripts, firstPositional)
	}
	for _, script := range scripts {
		if sedScriptHasForbiddenCommand(script) {
			return b.wrapMutationErr(sessionCtx, "sed write/execute script command forbidden in read-only mode")
		}
	}
	return nil
}

func sedScriptHasForbiddenCommand(s string) bool {
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n' || s[i] == ';' || s[i] == '}') {
			i++
		}
		if i >= len(s) {
			return false
		}
		if s[i] == '#' {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		}
		next, ok := skipSedAddresses(s, i)
		if !ok {
			return true
		}
		i = next
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '!') {
			i++
		}
		if i >= len(s) {
			return false
		}
		switch s[i] {
		case '{', '}', ';', '\n':
			i++
		case 'e', 'w', 'W':
			return true
		case 's':
			next, ok := skipSedSubstitute(s, i)
			if !ok {
				return true
			}
			i = next
		case 'y':
			next, ok := skipSedTransliterate(s, i)
			if !ok {
				return true
			}
			i = next
		case 'p', 'P', 'd', 'D', 'n', 'N', 'h', 'H', 'g', 'G', 'x', '=', 'z', 'F':
			i++
		case 'q', 'Q', 'l':
			i++
			for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
				i++
			}
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		case ':', 'b', 't', 'T', 'v':
			i++
			for i < len(s) && s[i] != ';' && s[i] != '\n' && s[i] != '}' {
				i++
			}
		case 'a', 'i', 'c':
			i++
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) {
					i += 2
					continue
				}
				if s[i] == '\n' {
					i++
					break
				}
				i++
			}
		default:
			return true
		}
	}
	return false
}

func (b *Broker) checkStrictReadOnlyCurl(sessionCtx SessionContext, args []string) error {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if a == "--output" || strings.HasPrefix(a, "--output=") ||
			a == "--remote-name" || strings.HasPrefix(a, "--remote-name=") ||
			a == "--remote-name-all" || strings.HasPrefix(a, "--remote-name-all=") ||
			a == "--upload-file" || strings.HasPrefix(a, "--upload-file=") ||
			a == "--config" || strings.HasPrefix(a, "--config=") ||
			a == "--data" || strings.HasPrefix(a, "--data=") || strings.HasPrefix(a, "--data-") ||
			a == "--form" || strings.HasPrefix(a, "--form=") ||
			a == "--form-string" || strings.HasPrefix(a, "--form-string=") ||
			a == "--json" || strings.HasPrefix(a, "--json=") ||
			a == "--dump-header" || strings.HasPrefix(a, "--dump-header=") ||
			a == "--cookie-jar" || strings.HasPrefix(a, "--cookie-jar=") {
			return b.wrapMutationErr(sessionCtx, fmt.Sprintf("curl flag %q forbidden in read-only mode", a))
		}
		if a == "--request" {
			if i+1 >= len(args) {
				return b.wrapMutationErr(sessionCtx, "curl missing method after --request in read-only mode")
			}
			m := strings.ToUpper(args[i+1])
			if m != "GET" && m != "HEAD" {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("curl method %q forbidden in read-only mode", args[i+1]))
			}
			i++
			continue
		}
		if rest, ok := strings.CutPrefix(a, "--request="); ok {
			m := strings.ToUpper(rest)
			if m != "GET" && m != "HEAD" {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("curl method %q forbidden in read-only mode", rest))
			}
			continue
		}
		if a == "--header" || a == "--user-agent" || a == "--user" || a == "--referer" || a == "--max-time" || a == "--write-out" {
			if i+1 < len(args) {
				i++
			}
			continue
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
			for k := 1; k < len(a); k++ {
				switch a[k] {
				case 'o', 'O', 'T', 'K', 'd', 'F', 'D', 'c':
					return b.wrapMutationErr(sessionCtx, fmt.Sprintf("curl flag %q forbidden in read-only mode", a))
				case 'X':
					var method string
					if k+1 < len(a) {
						method = a[k+1:]
					} else {
						if i+1 >= len(args) {
							return b.wrapMutationErr(sessionCtx, fmt.Sprintf("curl missing method after %s in read-only mode", a))
						}
						method = args[i+1]
						i++
					}
					m := strings.ToUpper(method)
					if m != "GET" && m != "HEAD" {
						return b.wrapMutationErr(sessionCtx, fmt.Sprintf("curl method %q forbidden in read-only mode", method))
					}
					k = len(a)
				case 'H', 'A', 'e', 'u', 'w', 'm', 'b', 'x', 'U', 'r', 'C', 'z', 't', 'y', 'Y', 'E':
					if k == len(a)-1 && i+1 < len(args) {
						i++
					}
					k = len(a)
				}
			}
		}
	}
	return nil
}

func (b *Broker) checkStrictReadOnlyWget(sessionCtx SessionContext, args []string) error {
	hasSpider := false
	hasStdoutOutput := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if a == "--spider" {
			hasSpider = true
			continue
		}
		if a == "--output-document" {
			if i+1 >= len(args) {
				return b.wrapMutationErr(sessionCtx, "wget missing value after --output-document in read-only mode")
			}
			if args[i+1] != "-" {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("wget --output-document %q forbidden in read-only mode", args[i+1]))
			}
			hasStdoutOutput = true
			i++
			continue
		}
		if val, ok := strings.CutPrefix(a, "--output-document="); ok {
			if val != "-" {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("wget %q forbidden in read-only mode", a))
			}
			hasStdoutOutput = true
			continue
		}
		if strings.HasPrefix(a, "--post-") || strings.HasPrefix(a, "--body-") ||
			a == "--output-file" || strings.HasPrefix(a, "--output-file=") ||
			a == "--append-output" || strings.HasPrefix(a, "--append-output=") ||
			a == "--save-cookies" || strings.HasPrefix(a, "--save-cookies=") ||
			a == "--warc-file" || strings.HasPrefix(a, "--warc-file=") ||
			a == "--rejected-log" || strings.HasPrefix(a, "--rejected-log=") ||
			a == "--execute" || strings.HasPrefix(a, "--execute=") ||
			a == "--config" || strings.HasPrefix(a, "--config=") {
			return b.wrapMutationErr(sessionCtx, fmt.Sprintf("wget flag %q forbidden in read-only mode", a))
		}
		if a == "--method" {
			if i+1 >= len(args) {
				return b.wrapMutationErr(sessionCtx, "wget missing method after --method in read-only mode")
			}
			m := strings.ToUpper(args[i+1])
			if m != "GET" && m != "HEAD" {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("wget method %q forbidden in read-only mode", args[i+1]))
			}
			i++
			continue
		}
		if val, ok := strings.CutPrefix(a, "--method="); ok {
			m := strings.ToUpper(val)
			if m != "GET" && m != "HEAD" {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("wget method %q forbidden in read-only mode", val))
			}
			continue
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
			for k := 1; k < len(a); k++ {
				switch a[k] {
				case 'O':
					var target string
					if k+1 < len(a) {
						target = a[k+1:]
					} else {
						if i+1 >= len(args) {
							return b.wrapMutationErr(sessionCtx, fmt.Sprintf("wget missing target after %s in read-only mode", a))
						}
						target = args[i+1]
						i++
					}
					if target != "-" {
						return b.wrapMutationErr(sessionCtx, fmt.Sprintf("wget output target %q forbidden in read-only mode", target))
					}
					hasStdoutOutput = true
					k = len(a)
				case 'o', 'a', 'e':
					return b.wrapMutationErr(sessionCtx, fmt.Sprintf("wget flag %q forbidden in read-only mode", a))
				case 'i', 't', 'T', 'w', 'Q', 'U', 'l', 'A', 'R', 'D', 'X', 'I', 'B', 'P':
					if k == len(a)-1 && i+1 < len(args) {
						i++
					}
					k = len(a)
				}
			}
		}
	}
	if !hasSpider && !hasStdoutOutput {
		return b.wrapMutationErr(sessionCtx, "wget requires --spider or -O -/--output-document=- in read-only mode")
	}
	return nil
}

func skipSedAddresses(s string, i int) (int, bool) {
	for addr := 0; addr < 2; addr++ {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			return i, true
		}
		matched := false
		switch {
		case s[i] >= '0' && s[i] <= '9':
			matched = true
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				i++
			}
			if i < len(s) && s[i] == '~' {
				i++
				for i < len(s) && s[i] >= '0' && s[i] <= '9' {
					i++
				}
			}
		case s[i] == '$':
			matched = true
			i++
		case addr == 1 && (s[i] == '+' || s[i] == '~'):
			matched = true
			i++
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		case s[i] == '/':
			matched = true
			next, ok := skipSedDelimited(s, i+1, '/', true)
			if !ok {
				return i, false
			}
			i = next
			for i < len(s) && (s[i] == 'I' || s[i] == 'M') {
				i++
			}
		case s[i] == '\\':
			if i+1 >= len(s) || s[i+1] == '\n' {
				return i, false
			}
			matched = true
			delim := s[i+1]
			next, ok := skipSedDelimited(s, i+2, delim, true)
			if !ok {
				return i, false
			}
			i = next
			for i < len(s) && (s[i] == 'I' || s[i] == 'M') {
				i++
			}
		}
		if !matched {
			break
		}
		if addr == 0 {
			for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
				i++
			}
			if i < len(s) && s[i] == ',' {
				i++
				continue
			}
			break
		}
	}
	return i, true
}

func skipSedDelimited(s string, i int, delim byte, regexMode bool) (int, bool) {
	inClass := false
	classStart := 0
	for i < len(s) {
		c := s[i]
		if inClass {
			if c == '[' && i+1 < len(s) && (s[i+1] == ':' || s[i+1] == '.' || s[i+1] == '=') {
				tag := s[i+1]
				i += 2
				for i+1 < len(s) && (s[i] != tag || s[i+1] != ']') {
					i++
				}
				if i+1 < len(s) {
					i += 2
					continue
				}
				return i, false
			}
			if c == ']' && i > classStart && (i != classStart+1 || s[classStart] != '^') {
				inClass = false
			}
			i++
			continue
		}
		if c == '\\' {
			if i+1 >= len(s) {
				return i, false
			}
			i += 2
			continue
		}
		if c == delim {
			return i + 1, true
		}
		if c == '\n' {
			return i, false
		}
		if regexMode && c == '[' {
			inClass = true
			classStart = i + 1
		}
		i++
	}
	return i, false
}

func skipSedSubstitute(s string, i int) (int, bool) {
	if i+1 >= len(s) {
		return i, false
	}
	delim := s[i+1]
	if delim == '\n' || delim == '\\' {
		return i, false
	}
	next, ok := skipSedDelimited(s, i+2, delim, true)
	if !ok {
		return i, false
	}
	next, ok = skipSedDelimited(s, next, delim, false)
	if !ok {
		return i, false
	}
	i = next
	for i < len(s) {
		c := s[i]
		switch {
		case c == ';' || c == '\n' || c == '}' || c == '#':
			return i, true
		case c == 'e' || c == 'w' || c == 'W':
			return i, false
		case c == 'g' || c == 'p' || c == 'i' || c == 'I' || c == 'm' || c == 'M' ||
			c == ' ' || c == '\t' || (c >= '0' && c <= '9'):
			i++
		default:
			return i, false
		}
	}
	return i, true
}

func skipSedTransliterate(s string, i int) (int, bool) {
	if i+1 >= len(s) {
		return i, false
	}
	delim := s[i+1]
	if delim == '\n' || delim == '\\' {
		return i, false
	}
	next, ok := skipSedDelimited(s, i+2, delim, false)
	if !ok {
		return i, false
	}
	return skipSedDelimited(s, next, delim, false)
}

func extractGitSubcommand(args []string) (string, int) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-C" || a == "-c" || a == "--config-env" || a == "--git-dir" ||
			a == "--work-tree" || a == "--exec-path" || a == "--namespace" || a == "--super-prefix" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return a, i
	}
	return "", -1
}

var (
	gitReadOnlyAllowedSubcmds = map[string]bool{
		"status":       true,
		"diff":         true,
		"log":          true,
		"show":         true,
		"rev-parse":    true,
		"rev-list":     true,
		"ls-files":     true,
		"ls-tree":      true,
		"cat-file":     true,
		"blame":        true,
		"annotate":     true,
		"grep":         true,
		"shortlog":     true,
		"describe":     true,
		"name-rev":     true,
		"for-each-ref": true,
		"merge-base":   true,
		"cherry":       true,
		"check-ignore": true,
		"check-attr":   true,
		"var":          true,
		"version":      true,
		"help":         true,
	}
	gitBranchTagMutatingLongFlags = map[string]bool{
		"--delete":           true,
		"--move":             true,
		"--copy":             true,
		"--force":            true,
		"--annotate":         true,
		"--sign":             true,
		"--set-upstream-to":  true,
		"--unset-upstream":   true,
		"--edit-description": true,
		"--create-reflog":    true,
		"--message":          true,
		"--file":             true,
		"--local-user":       true,
		"--track":            true,
		"--set-upstream":     true,
	}
	gitBranchTagInspectOptArgFlags = map[string]bool{
		"--contains":    true,
		"--no-contains": true,
		"--merged":      true,
		"--no-merged":   true,
		"--points-at":   true,
	}
	gitBranchTagInspectReqArgFlags = map[string]bool{
		"--sort":   true,
		"--format": true,
	}
	gitConfigInspectActionFlags = map[string]bool{
		"--get":        true,
		"--get-all":    true,
		"--get-regexp": true,
		"--list":       true,
	}
	gitConfigInspectDisplayFlags = map[string]bool{
		"--show-origin": true,
		"--show-scope":  true,
	}
	gitConfigMutatingLongFlags = map[string]bool{
		"--set":            true,
		"--add":            true,
		"--replace-all":    true,
		"--unset":          true,
		"--unset-all":      true,
		"--rename-section": true,
		"--remove-section": true,
		"--edit":           true,
		"--file-write":     true,
		"--comment":        true,
	}
	gitConfigValueLongFlags = map[string]bool{
		"--file":    true,
		"--blob":    true,
		"--default": true,
		"--type":    true,
	}
)

func isGitDeniedExecFlag(a string) bool {
	return a == "--config-env" || strings.HasPrefix(a, "--config-env=") ||
		a == "--exec-path" || strings.HasPrefix(a, "--exec-path=") ||
		a == "--upload-pack" || strings.HasPrefix(a, "--upload-pack=") ||
		a == "--ext-diff" ||
		a == "--textconv" ||
		a == "--open-files-in-pager" || strings.HasPrefix(a, "--open-files-in-pager=")
}

func isGitDeniedGlobalFlag(a string) bool {
	if a == "-c" || strings.HasPrefix(a, "-c") {
		return true
	}
	return isGitDeniedExecFlag(a)
}

func isGitDeniedSubcmdFlag(sub, a string) bool {
	if isGitDeniedExecFlag(a) {
		return true
	}
	if sub == "grep" && strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
		for k := 1; k < len(a); k++ {
			switch a[k] {
			case 'O':
				return true
			case 'e', 'f', 'm', 'A', 'B', 'C':
				return false
			}
		}
	}
	return false
}

func (b *Broker) checkGitSegment(sessionCtx SessionContext, args []string, blockMutation, strictReadOnly bool) error {
	sub, subIdx := extractGitSubcommand(args)
	if sub == "push" {
		for _, a := range args[subIdx+1:] {
			if isGitForcePushFlag(a) {
				return fmt.Errorf("%w: git push --force/-f forbidden", ErrPolicyDenied)
			}
		}
	}
	if !blockMutation {
		return nil
	}
	globalEnd := subIdx
	if globalEnd < 0 {
		globalEnd = len(args)
	}
	for i := 0; i < globalEnd; i++ {
		a := args[i]
		if isGitDeniedGlobalFlag(a) {
			return b.wrapMutationErr(sessionCtx, fmt.Sprintf("git global flag %q forbidden when mutation blocked", a))
		}
		if a == "-C" || a == "--git-dir" || a == "--work-tree" || a == "--namespace" || a == "--super-prefix" {
			i++
		}
	}
	if sub == "" {
		return nil
	}
	rest := args[subIdx+1:]
	for _, a := range rest {
		if a == "--" {
			break
		}
		if isGitDeniedSubcmdFlag(sub, a) {
			return b.wrapMutationErr(sessionCtx, fmt.Sprintf("git %s flag %q forbidden when mutation blocked", sub, a))
		}
	}
	switch sub {
	case "apply", "rm", "mv", "clean", "am", "cherry-pick",
		"checkout", "restore", "reset", "switch", "stash", "revert", "merge", "rebase", "pull":
		return b.wrapMutationErr(sessionCtx, fmt.Sprintf("git %s forbidden when mutation blocked", sub))
	}
	if !strictReadOnly {
		return nil
	}
	for _, a := range rest {
		if a == "--output" || strings.HasPrefix(a, "--output=") || strings.HasPrefix(a, "-o") {
			return b.wrapMutationErr(sessionCtx, fmt.Sprintf("git flag %q forbidden in read-only mode", a))
		}
	}
	if gitReadOnlyAllowedSubcmds[sub] {
		return nil
	}
	switch sub {
	case "branch", "tag":
		return b.checkGitBranchOrTagReadOnly(sessionCtx, sub, rest)
	case "remote":
		return b.checkGitRemoteReadOnly(sessionCtx, rest)
	case "config":
		return b.checkGitConfigReadOnly(sessionCtx, rest)
	default:
		return b.wrapMutationErr(sessionCtx, fmt.Sprintf("git %s forbidden in read-only mode", sub))
	}
}

func (b *Broker) checkGitRemoteReadOnly(sessionCtx SessionContext, rest []string) error {
	for _, a := range rest {
		if a == "-v" || a == "--verbose" {
			continue
		}
		if a == "show" || a == "get-url" {
			return nil
		}
		return b.wrapMutationErr(sessionCtx, fmt.Sprintf("git remote %q forbidden in read-only mode", a))
	}
	return nil
}

func (b *Broker) checkGitBranchOrTagReadOnly(sessionCtx SessionContext, sub string, rest []string) error {
	listMode := false
	expectReqVal := false
	expectOptVal := false
	afterDoubleDash := false

	for _, a := range rest {
		if expectReqVal {
			expectReqVal = false
			continue
		}
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			expectOptVal = false
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && a != "-" {
			expectOptVal = false
			if strings.HasPrefix(a, "--") {
				flag, _, hasEq := strings.Cut(a, "=")
				if gitBranchTagMutatingLongFlags[flag] {
					return b.wrapMutationErr(sessionCtx, fmt.Sprintf("git %s flag %q forbidden in read-only mode", sub, a))
				}
				if flag == "--list" {
					listMode = true
					continue
				}
				if gitBranchTagInspectReqArgFlags[flag] {
					if !hasEq {
						expectReqVal = true
					}
					continue
				}
				if gitBranchTagInspectOptArgFlags[flag] {
					if !hasEq {
						expectOptVal = true
					}
					continue
				}
				continue
			}
			for k := 1; k < len(a); k++ {
				switch a[k] {
				case 'd', 'D', 'm', 'M', 'c', 'C', 'f', 'a', 's', 'u', 'F':
					return b.wrapMutationErr(sessionCtx, fmt.Sprintf("git %s flag %q forbidden in read-only mode", sub, a))
				case 'l':
					listMode = true
				}
			}
			continue
		}
		if expectOptVal {
			expectOptVal = false
			continue
		}
		if listMode {
			continue
		}
		return b.wrapMutationErr(sessionCtx, fmt.Sprintf("git %s positional argument %q forbidden in read-only mode", sub, a))
	}
	return nil
}

func (b *Broker) checkGitConfigReadOnly(sessionCtx SessionContext, rest []string) error {
	hasReadAction := false
	hasReadDisplay := false
	positionalCount := 0
	afterDoubleDash := false

	for i := 0; i < len(rest); i++ {
		a := rest[i]
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && a != "-" {
			if strings.HasPrefix(a, "--") {
				flag, _, hasEq := strings.Cut(a, "=")
				if gitConfigMutatingLongFlags[flag] {
					return b.wrapMutationErr(sessionCtx, fmt.Sprintf("git config flag %q forbidden in read-only mode", a))
				}
				if gitConfigInspectActionFlags[flag] {
					hasReadAction = true
					continue
				}
				if gitConfigInspectDisplayFlags[flag] {
					hasReadDisplay = true
					continue
				}
				if gitConfigValueLongFlags[flag] && !hasEq && i+1 < len(rest) {
					i++
				}
				continue
			}
			for k := 1; k < len(a); k++ {
				switch a[k] {
				case 'e':
					return b.wrapMutationErr(sessionCtx, fmt.Sprintf("git config flag %q forbidden in read-only mode", a))
				case 'l':
					hasReadAction = true
				case 'f':
					if k == len(a)-1 && i+1 < len(rest) {
						i++
					}
					k = len(a)
				}
			}
			continue
		}
		positionalCount++
	}
	if !hasReadAction && !hasReadDisplay {
		return b.wrapMutationErr(sessionCtx, "git config requires an explicit read-only inspection flag in read-only mode")
	}
	if !hasReadAction && positionalCount >= 2 {
		return b.wrapMutationErr(sessionCtx, "git config write arguments forbidden in read-only mode")
	}
	return nil
}

func isSedInPlaceFlag(a string) bool {
	if a == "--in-place" || strings.HasPrefix(a, "--in-place=") || a == "-i" {
		return true
	}
	if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") {
		return strings.ContainsRune(a[1:], 'i')
	}
	return false
}

func isPerlInPlaceFlag(a string) bool {
	if a == "-i" || a == "-pi" || strings.HasPrefix(a, "-i") {
		return true
	}
	if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
		for i := 1; i < len(a); i++ {
			if a[i] == 'i' {
				return true
			}
			if a[i] == 'e' || a[i] == 'E' {
				return false
			}
		}
	}
	return false
}

func isGitForcePushFlag(a string) bool {
	if a == "-f" || a == "--force" || strings.HasPrefix(a, "--force-with-lease") || strings.HasPrefix(a, "--force-if-includes") {
		return true
	}
	if strings.HasPrefix(a, "+") && len(a) > 1 {
		return true
	}
	return false
}

func hasInlineScriptMutation(args []string) bool {
	containsMutation := func(code string) bool {
		lower := strings.ToLower(code)
		for _, snip := range scriptMutationSnippets {
			if strings.Contains(lower, snip) {
				return true
			}
		}
		return false
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-c" || a == "-e" || a == "-r" || a == "--eval" {
			if i+1 < len(args) {
				if containsMutation(args[i+1]) {
					return true
				}
				i++
			}
			continue
		}
		if rest, ok := strings.CutPrefix(a, "--eval="); ok {
			if containsMutation(rest) {
				return true
			}
			continue
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 2 {
			for k := 1; k < len(a); k++ {
				if a[k] == 'c' || a[k] == 'e' || a[k] == 'r' {
					if k+1 < len(a) {
						if containsMutation(a[k+1:]) {
							return true
						}
					} else if i+1 < len(args) {
						if containsMutation(args[i+1]) {
							return true
						}
						i++
					}
					break
				}
			}
		}
	}
	return false
}

// MacroParamSpec declares a typed placeholder parameter accepted by a macro step template.
type MacroParamSpec struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"` // "ident" | "int" | "rel_path" | "pkg_glob"
	Required bool   `json:"required"`
	Default  string `json:"default,omitempty"`
}

var (
	deniedMacroFlagPrefixes = map[string]bool{
		"--exec=":         true,
		"--exec-path=":    true,
		"--eval=":         true,
		"--pre=":          true,
		"--output=":       true,
		"--out=":          true,
		"--git-dir=":      true,
		"--work-tree=":    true,
		"--config-env=":   true,
		"--upload-pack=":  true,
		"--receive-pack=": true,
	}
	readOnlyBlockedGitSubcmds = map[string]bool{
		"commit":      true,
		"add":         true,
		"rm":          true,
		"mv":          true,
		"tag":         true,
		"branch":      true,
		"push":        true,
		"fetch":       true,
		"reset":       true,
		"checkout":    true,
		"switch":      true,
		"merge":       true,
		"rebase":      true,
		"cherry-pick": true,
		"revert":      true,
		"am":          true,
		"apply":       true,
		"clean":       true,
		"stash":       true,
		"worktree":    true,
		"submodule":   true,
		"restore":     true,
		"pull":        true,
	}
)

type rawMacroToken struct {
	start            int
	end              int
	raw              string
	hasQuoteOrEscape bool
}

type macroPlaceholderSpan struct {
	start      int
	end        int
	flagPrefix string
	paramName  string
}

type parsedMacroTemplate struct {
	paramMap     map[string]MacroParamSpec
	placeholders []macroPlaceholderSpan
}

// ValidateMacroTemplateStep validates a single macro shell step template and its declared parameters:
// quote-aware placeholder scanning, dangerous --flag= denylisting, and raw shell expansion banning.
func ValidateMacroTemplateStep(tmpl string, params []MacroParamSpec) error {
	_, err := parseAndValidateMacroTemplate(tmpl, params)
	return err
}

// RenderAndValidateMacroStep validates tmpl/params, validates arguments and path boundaries prior to
// rendering, applies unconditional POSIX single-quote escaping, and enforces post-render lexing,
// read-only command hardening, and Policy Broker CheckShellCommand validation.
func RenderAndValidateMacroStep(
	broker *Broker,
	sessionCtx SessionContext,
	tmpl string,
	params []MacroParamSpec,
	args map[string]string,
	macroReadOnly bool,
) (string, error) {
	if broker == nil {
		return "", fmt.Errorf("%w: nil policy broker", ErrPolicyDenied)
	}
	parsed, err := parseAndValidateMacroTemplate(tmpl, params)
	if err != nil {
		return "", err
	}

	sessionReadOnly := sessionCtx.Mode == "ask_plan" || sessionCtx.EditStrategyMode == "read_only"
	if !macroReadOnly && sessionReadOnly {
		return "", fmt.Errorf("%w: %w: mode=%q edit_strategy=%q", ErrPolicyDenied, ErrMacroMutatingInReadOnlyMode, sessionCtx.Mode, sessionCtx.EditStrategyMode)
	}
	effectiveReadOnly := macroReadOnly || sessionReadOnly
	effectiveCtx := sessionCtx
	if effectiveReadOnly {
		effectiveCtx.BlockShellFileMutation = true
	}

	resolvedArgs, err := resolveAndValidateMacroArgs(broker, effectiveCtx, parsed, params, args, effectiveReadOnly)
	if err != nil {
		return "", err
	}

	rendered := renderMacroTemplate(tmpl, parsed.placeholders, resolvedArgs)
	if rep := procutil.InspectInvisibleUnicode(rendered); rep.Count > 0 {
		return "", fmt.Errorf("%w: rendered macro command contains invisible/control unicode (%s)", ErrPolicyDenied, strings.Join(rep.Categories, ","))
	}

	tokens, err := LexShell(rendered)
	if err != nil {
		return "", err
	}
	if len(tokens) == 0 {
		return "", fmt.Errorf("%w: rendered macro command is empty", ErrPolicyDenied)
	}
	for _, tok := range tokens {
		if tok.Kind == TokExpansion {
			return "", fmt.Errorf("%w: shell expansion %q forbidden in rendered macro command", ErrPolicyDenied, tok.Value)
		}
	}
	if effectiveReadOnly {
		if err := checkReadOnlyMacroTokens(tokens); err != nil {
			return "", err
		}
	}
	if err := broker.CheckShellCommand(effectiveCtx, rendered); err != nil {
		return "", err
	}
	return rendered, nil
}

func parseAndValidateMacroTemplate(tmpl string, params []MacroParamSpec) (parsedMacroTemplate, error) {
	paramMap, err := buildMacroParamMap(params)
	if err != nil {
		return parsedMacroTemplate{}, err
	}
	if strings.TrimSpace(tmpl) == "" {
		return parsedMacroTemplate{}, fmt.Errorf("%w: %w: empty macro template", ErrPolicyDenied, ErrMacroTemplateInvalid)
	}
	if rep := procutil.InspectInvisibleUnicode(tmpl); rep.Count > 0 {
		return parsedMacroTemplate{}, fmt.Errorf("%w: %w: macro template contains invisible/control unicode (%s)", ErrPolicyDenied, ErrMacroTemplateInvalid, strings.Join(rep.Categories, ","))
	}

	rawTokens, err := scanMacroTemplateTokens(tmpl)
	if err != nil {
		return parsedMacroTemplate{}, err
	}
	placeholders, err := extractMacroPlaceholders(rawTokens, paramMap)
	if err != nil {
		return parsedMacroTemplate{}, err
	}

	dummyVals := make(map[string]string, len(paramMap))
	for name := range paramMap {
		dummyVals[name] = "dummy"
	}
	dummyRendered := renderMacroTemplate(tmpl, placeholders, dummyVals)
	tokens, err := LexShell(dummyRendered)
	if err != nil {
		return parsedMacroTemplate{}, fmt.Errorf("%w: %w: %v", ErrPolicyDenied, ErrMacroTemplateInvalid, err)
	}
	if len(tokens) == 0 {
		return parsedMacroTemplate{}, fmt.Errorf("%w: %w: empty macro template", ErrPolicyDenied, ErrMacroTemplateInvalid)
	}
	for _, tok := range tokens {
		if tok.Kind == TokExpansion {
			return parsedMacroTemplate{}, fmt.Errorf("%w: %w: shell expansion %q forbidden in macro template", ErrPolicyDenied, ErrMacroTemplateInvalid, tok.Value)
		}
	}
	return parsedMacroTemplate{
		paramMap:     paramMap,
		placeholders: placeholders,
	}, nil
}

func buildMacroParamMap(params []MacroParamSpec) (map[string]MacroParamSpec, error) {
	paramMap := make(map[string]MacroParamSpec, len(params))
	for _, p := range params {
		if !isValidMacroParamName(p.Name) {
			return nil, fmt.Errorf("%w: %w: invalid macro parameter name %q", ErrPolicyDenied, ErrMacroTemplateInvalid, p.Name)
		}
		if _, exists := paramMap[p.Name]; exists {
			return nil, fmt.Errorf("%w: %w: duplicate macro parameter %q", ErrPolicyDenied, ErrMacroTemplateInvalid, p.Name)
		}
		if !isValidMacroParamKind(p.Kind) {
			return nil, fmt.Errorf("%w: %w: unknown macro parameter kind %q for %q", ErrPolicyDenied, ErrMacroTemplateInvalid, p.Kind, p.Name)
		}
		if p.Default != "" {
			if strings.ContainsAny(p.Default, "\x00\r\n") {
				return nil, fmt.Errorf("%w: %w: default for macro parameter %q contains forbidden control character", ErrPolicyDenied, ErrMacroTemplateInvalid, p.Name)
			}
			if rep := procutil.InspectInvisibleUnicode(p.Default); rep.Count > 0 {
				return nil, fmt.Errorf("%w: %w: default for macro parameter %q contains invisible/control unicode (%s)", ErrPolicyDenied, ErrMacroTemplateInvalid, p.Name, strings.Join(rep.Categories, ","))
			}
			if strings.HasPrefix(p.Default, "-") {
				return nil, fmt.Errorf("%w: %w: %w: default for macro parameter %q starts with '-'", ErrPolicyDenied, ErrMacroTemplateInvalid, ErrMacroFlagInjection, p.Name)
			}
			if err := validateMacroArgKindSyntax(p.Kind, p.Default, p.Name); err != nil {
				return nil, fmt.Errorf("%w: %w: invalid default for %q: %v", ErrPolicyDenied, ErrMacroTemplateInvalid, p.Name, err)
			}
		}
		paramMap[p.Name] = p
	}
	return paramMap, nil
}

func scanMacroTemplateTokens(tmpl string) ([]rawMacroToken, error) {
	var out []rawMacroToken
	state := stateNormal
	inTok := false
	tokStart := 0
	tokHasQuoteOrEscape := false

	flush := func(end int) {
		if !inTok {
			return
		}
		out = append(out, rawMacroToken{
			start:            tokStart,
			end:              end,
			raw:              tmpl[tokStart:end],
			hasQuoteOrEscape: tokHasQuoteOrEscape,
		})
		inTok = false
		tokHasQuoteOrEscape = false
	}

	for i := 0; i < len(tmpl); i++ {
		b := tmpl[i]
		switch state {
		case stateSingleQuote:
			if b == '\'' {
				state = stateNormal
				continue
			}
			if (b == '{' || b == '}') && i+1 < len(tmpl) && tmpl[i+1] == b {
				return nil, fmt.Errorf("%w: %w: placeholder delimiter %q forbidden inside single quotes", ErrPolicyDenied, ErrMacroTemplateInvalid, tmpl[i:i+2])
			}
		case stateDoubleQuote:
			switch b {
			case '"':
				state = stateNormal
			case '\\':
				state = stateDoubleQuoteEscape
			default:
				if (b == '{' || b == '}') && i+1 < len(tmpl) && tmpl[i+1] == b {
					return nil, fmt.Errorf("%w: %w: placeholder delimiter %q forbidden inside double quotes", ErrPolicyDenied, ErrMacroTemplateInvalid, tmpl[i:i+2])
				}
			}
		case stateEscape:
			state = stateNormal
		case stateDoubleQuoteEscape:
			if (b == '{' || b == '}') && i+1 < len(tmpl) && tmpl[i+1] == b {
				return nil, fmt.Errorf("%w: %w: placeholder delimiter %q forbidden inside double quotes", ErrPolicyDenied, ErrMacroTemplateInvalid, tmpl[i:i+2])
			}
			state = stateDoubleQuote
		case stateNormal:
			switch b {
			case ' ', '\t', '\n':
				flush(i)
			case '\'':
				if !inTok {
					inTok = true
					tokStart = i
				}
				tokHasQuoteOrEscape = true
				state = stateSingleQuote
			case '"':
				if !inTok {
					inTok = true
					tokStart = i
				}
				tokHasQuoteOrEscape = true
				state = stateDoubleQuote
			case '\\':
				if !inTok {
					inTok = true
					tokStart = i
				}
				tokHasQuoteOrEscape = true
				state = stateEscape
			default:
				if !inTok {
					inTok = true
					tokStart = i
				}
			}
		}
	}

	switch state {
	case stateSingleQuote:
		return nil, fmt.Errorf("%w: %w: unclosed single quote in macro template", ErrPolicyDenied, ErrMacroTemplateInvalid)
	case stateDoubleQuote, stateDoubleQuoteEscape:
		return nil, fmt.Errorf("%w: %w: unclosed double quote in macro template", ErrPolicyDenied, ErrMacroTemplateInvalid)
	case stateEscape:
		return nil, fmt.Errorf("%w: %w: trailing unescaped backslash in macro template", ErrPolicyDenied, ErrMacroTemplateInvalid)
	}
	flush(len(tmpl))
	return out, nil
}

func extractMacroPlaceholders(rawTokens []rawMacroToken, paramMap map[string]MacroParamSpec) ([]macroPlaceholderSpan, error) {
	var placeholders []macroPlaceholderSpan
	for _, tok := range rawTokens {
		if !strings.Contains(tok.raw, "{{") && !strings.Contains(tok.raw, "}}") {
			continue
		}
		if tok.hasQuoteOrEscape {
			return nil, fmt.Errorf("%w: %w: placeholder token %q cannot mix quotes or escapes", ErrPolicyDenied, ErrMacroTemplateInvalid, tok.raw)
		}
		if strings.HasPrefix(tok.raw, "{{") && strings.HasSuffix(tok.raw, "}}") && len(tok.raw) > 4 {
			name := tok.raw[2 : len(tok.raw)-2]
			if !isValidMacroParamName(name) {
				return nil, fmt.Errorf("%w: %w: malformed placeholder %q", ErrPolicyDenied, ErrMacroTemplateInvalid, tok.raw)
			}
			if _, ok := paramMap[name]; !ok {
				return nil, fmt.Errorf("%w: %w: undeclared macro placeholder %q", ErrPolicyDenied, ErrMacroTemplateInvalid, name)
			}
			placeholders = append(placeholders, macroPlaceholderSpan{
				start:     tok.start,
				end:       tok.end,
				paramName: name,
			})
			continue
		}
		openIdx := strings.Index(tok.raw, "{{")
		if openIdx <= 0 || !strings.HasSuffix(tok.raw, "}}") || len(tok.raw) <= openIdx+4 {
			return nil, fmt.Errorf("%w: %w: malformed placeholder token %q", ErrPolicyDenied, ErrMacroTemplateInvalid, tok.raw)
		}
		flagPrefix := tok.raw[:openIdx]
		name := tok.raw[openIdx+2 : len(tok.raw)-2]
		if !isValidMacroParamName(name) {
			return nil, fmt.Errorf("%w: %w: malformed placeholder %q", ErrPolicyDenied, ErrMacroTemplateInvalid, tok.raw)
		}
		if !isValidMacroFlagPrefix(flagPrefix) {
			return nil, fmt.Errorf("%w: %w: invalid placeholder flag prefix %q", ErrPolicyDenied, ErrMacroTemplateInvalid, flagPrefix)
		}
		if deniedMacroFlagPrefixes[flagPrefix] {
			return nil, fmt.Errorf("%w: %w: dangerous placeholder flag prefix %q denied", ErrPolicyDenied, ErrMacroTemplateInvalid, flagPrefix)
		}
		if _, ok := paramMap[name]; !ok {
			return nil, fmt.Errorf("%w: %w: undeclared macro placeholder %q", ErrPolicyDenied, ErrMacroTemplateInvalid, name)
		}
		placeholders = append(placeholders, macroPlaceholderSpan{
			start:      tok.start,
			end:        tok.end,
			flagPrefix: flagPrefix,
			paramName:  name,
		})
	}
	return placeholders, nil
}

func resolveAndValidateMacroArgs(
	broker *Broker,
	effectiveCtx SessionContext,
	parsed parsedMacroTemplate,
	params []MacroParamSpec,
	args map[string]string,
	effectiveReadOnly bool,
) (map[string]string, error) {
	if len(args) > 0 {
		keys := make([]string, 0, len(args))
		for k := range args {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if _, ok := parsed.paramMap[k]; !ok {
				return nil, fmt.Errorf("%w: unknown macro argument %q", ErrPolicyDenied, k)
			}
		}
	}

	pathAccess := AccessWrite
	if effectiveReadOnly {
		pathAccess = AccessRead
	}
	resolved := make(map[string]string, len(params))
	for _, p := range params {
		val, provided := args[p.Name]
		if !provided {
			if p.Required {
				return nil, fmt.Errorf("%w: missing required macro argument %q", ErrPolicyDenied, p.Name)
			}
			if p.Default == "" {
				continue
			}
			val = p.Default
		}
		if err := validateMacroArgValue(broker, effectiveCtx, p, val, pathAccess); err != nil {
			return nil, err
		}
		resolved[p.Name] = val
	}
	for _, span := range parsed.placeholders {
		if _, ok := resolved[span.paramName]; !ok {
			return nil, fmt.Errorf("%w: missing value for macro placeholder %q", ErrPolicyDenied, span.paramName)
		}
	}
	return resolved, nil
}

func validateMacroArgValue(
	broker *Broker,
	effectiveCtx SessionContext,
	spec MacroParamSpec,
	val string,
	pathAccess AccessKind,
) error {
	if strings.ContainsAny(val, "\x00\r\n") {
		return fmt.Errorf("%w: macro argument %q contains forbidden control character", ErrPolicyDenied, spec.Name)
	}
	if rep := procutil.InspectInvisibleUnicode(val); rep.Count > 0 {
		return fmt.Errorf("%w: macro argument %q contains invisible/control unicode (%s)", ErrPolicyDenied, spec.Name, strings.Join(rep.Categories, ","))
	}
	if strings.HasPrefix(val, "-") {
		return fmt.Errorf("%w: %w: macro argument %q starts with '-'", ErrPolicyDenied, ErrMacroFlagInjection, spec.Name)
	}
	if err := validateMacroArgKindSyntax(spec.Kind, val, spec.Name); err != nil {
		return err
	}
	switch spec.Kind {
	case "pkg_glob":
		baseDir, ok := parseMacroPkgGlobBaseDir(val)
		if !ok {
			return fmt.Errorf("%w: invalid pkg_glob macro argument %q", ErrPolicyDenied, spec.Name)
		}
		if err := broker.CheckPathAccess(effectiveCtx, baseDir, AccessRead); err != nil {
			return err
		}
	case "rel_path":
		if val == "" {
			return fmt.Errorf("%w: empty rel_path macro argument %q", ErrPolicyDenied, spec.Name)
		}
		if err := broker.CheckPathAccess(effectiveCtx, val, pathAccess); err != nil {
			return err
		}
	}
	return nil
}

func validateMacroArgKindSyntax(kind, val, name string) error {
	switch kind {
	case "ident":
		if !isValidMacroIdent(val) {
			return fmt.Errorf("%w: invalid ident macro argument %q", ErrPolicyDenied, name)
		}
	case "int":
		if !isValidMacroInt(val) {
			return fmt.Errorf("%w: invalid int macro argument %q", ErrPolicyDenied, name)
		}
	case "pkg_glob":
		if _, ok := parseMacroPkgGlobBaseDir(val); !ok {
			return fmt.Errorf("%w: invalid pkg_glob macro argument %q", ErrPolicyDenied, name)
		}
	case "rel_path":
		if val == "" {
			return fmt.Errorf("%w: empty rel_path macro argument %q", ErrPolicyDenied, name)
		}
	default:
		return fmt.Errorf("%w: %w: unknown macro parameter kind %q", ErrPolicyDenied, ErrMacroTemplateInvalid, kind)
	}
	return nil
}

func renderMacroTemplate(tmpl string, placeholders []macroPlaceholderSpan, vals map[string]string) string {
	if len(placeholders) == 0 {
		return tmpl
	}
	var b strings.Builder
	last := 0
	for _, span := range placeholders {
		b.WriteString(tmpl[last:span.start])
		if span.flagPrefix != "" {
			b.WriteString(span.flagPrefix)
		}
		b.WriteString(quotePOSIXSingle(vals[span.paramName]))
		last = span.end
	}
	b.WriteString(tmpl[last:])
	return b.String()
}

func quotePOSIXSingle(val string) string {
	return "'" + strings.ReplaceAll(val, "'", `'\''`) + "'"
}

func checkReadOnlyMacroTokens(tokens []ShellToken) error {
	var seg []ShellToken
	flushSeg := func() error {
		if len(seg) == 0 {
			return nil
		}
		s := seg
		seg = nil
		return checkReadOnlyMacroSegment(s)
	}
	for _, tok := range tokens {
		if tok.Kind == TokOperator || tok.Kind == TokSubshell {
			if err := flushSeg(); err != nil {
				return err
			}
			continue
		}
		if tok.Kind == TokWord || tok.Kind == TokExpansion {
			seg = append(seg, tok)
		}
	}
	return flushSeg()
}

func checkReadOnlyMacroSegment(seg []ShellToken) error {
	idx := 0
	for idx < len(seg) {
		end, _ := nextJoinedSpan(seg, idx)
		if seg[idx].Kind != TokWord {
			break
		}
		name, _, _, _, ok := parseShellAssignment(seg[idx].Value)
		if !ok {
			break
		}
		if isDangerousEnvVar(name) {
			return fmt.Errorf("%w: %w: dangerous environment variable %q forbidden in read-only macro", ErrPolicyDenied, ErrMacroMutatingInReadOnlyMode, name)
		}
		idx = end
	}
	if idx >= len(seg) {
		return nil
	}
	var mutReason string
	var err error
	idx, mutReason, err = peelShellWrappers(seg, idx, true, nil)
	if err != nil {
		return err
	}
	if mutReason != "" {
		return fmt.Errorf("%w: %w: %s", ErrPolicyDenied, ErrMacroMutatingInReadOnlyMode, mutReason)
	}
	if idx >= len(seg) {
		return nil
	}
	cmdEnd, cmdHasExp := nextJoinedSpan(seg, idx)
	if cmdHasExp {
		return fmt.Errorf("%w: shell expansion in command position forbidden", ErrPolicyDenied)
	}
	bin := filepath.Base(seg[idx].Value)
	if isReadOnlyBlockedInterpreter(bin) {
		return fmt.Errorf("%w: %w: interpreter %q forbidden in read-only macro", ErrPolicyDenied, ErrMacroMutatingInReadOnlyMode, bin)
	}
	if bin == "git" {
		sargs := collectShellArgs(seg[cmdEnd:])
		args := make([]string, len(sargs))
		for i, sa := range sargs {
			args[i] = sa.value
		}
		sub, _ := extractGitSubcommand(args)
		if readOnlyBlockedGitSubcmds[sub] {
			return fmt.Errorf("%w: %w: git %s forbidden in read-only macro", ErrPolicyDenied, ErrMacroMutatingInReadOnlyMode, sub)
		}
	}
	return nil
}

func isReadOnlyBlockedInterpreter(bin string) bool {
	if shellInterpreters[bin] || strings.HasPrefix(bin, "python") {
		return true
	}
	switch bin {
	case "node", "nodejs", "ruby", "perl", "awk", "gawk", "mawk", "nawk", "sed":
		return true
	}
	return false
}

func isValidMacroParamKind(kind string) bool {
	switch kind {
	case "ident", "int", "rel_path", "pkg_glob":
		return true
	default:
		return false
	}
}

func isValidMacroParamName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	first := name[0]
	if !isASCIIAlnum(first) && first != '_' {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if !isASCIIAlnum(c) && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func isValidMacroFlagPrefix(s string) bool {
	if len(s) < 4 || !strings.HasPrefix(s, "--") || !strings.HasSuffix(s, "=") {
		return false
	}
	if !isASCIILowerAlnum(s[2]) {
		return false
	}
	for i := 3; i < len(s)-1; i++ {
		c := s[i]
		if !isASCIILowerAlnum(c) && c != '-' {
			return false
		}
	}
	return true
}

func isASCIILowerAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

func isValidMacroIdent(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	if !isASCIIAlnum(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !isASCIIAlnum(c) && c != '_' && c != '.' && c != '/' && c != ':' && c != '-' {
			return false
		}
	}
	return !hasDotDotSegment(s)
}

func isValidMacroInt(s string) bool {
	if len(s) == 0 || len(s) > 9 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseMacroPkgGlobBaseDir(s string) (string, bool) {
	if len(s) < 3 || !strings.HasPrefix(s, "./") {
		return "", false
	}
	for i := 2; i < len(s); i++ {
		c := s[i]
		if !isASCIIAlnum(c) && c != '.' && c != '_' && c != '/' && c != '-' {
			return "", false
		}
	}
	if hasDotDotSegment(s) {
		return "", false
	}
	baseDir := s
	if strings.HasSuffix(baseDir, "/...") {
		baseDir = strings.TrimSuffix(baseDir, "/...")
	} else if strings.HasSuffix(baseDir, "...") {
		baseDir = strings.TrimSuffix(baseDir, "...")
	}
	if baseDir == "" || baseDir == "./" {
		baseDir = "."
	}
	if hasDotDotSegment(baseDir) {
		return "", false
	}
	return baseDir, true
}

func hasDotDotSegment(s string) bool {
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func isASCIIAlnum(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}
