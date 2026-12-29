package policy

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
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
)

// CheckShellCommand validates a shell command against privilege escalation, destructive git flags,
// approvals.deny path access, and (when block_shell_file_mutation, read-only, 3-strike, or replan
// is active) file-mutation detectors.
func (b *Broker) CheckShellCommand(sessionCtx SessionContext, cmd string) error {
	return b.checkShellCommandDepth(sessionCtx, cmd, 0)
}

func (b *Broker) checkShellCommandDepth(sessionCtx SessionContext, cmd string, depth int) error {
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

	strictReadOnly := sessionCtx.Mode == "ask_plan" ||
		sessionCtx.EditStrategyMode == "read_only" ||
		sessionCtx.ConsecutiveGateFailures >= 3 ||
		sessionCtx.ReplanRequired
	blockMutation := sessionCtx.BlockShellFileMutation || strictReadOnly

	// Check every lexed token for substitutions/redirections (in mutation-blocked mode) and denied paths.
	for _, tok := range tokens {
		if tok.Kind == TokExpansion {
			if blockMutation && (tok.Value == "$(" || tok.Value == "`" || tok.Value == "<(" || tok.Value == ">(") {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("command/process substitution %q forbidden", tok.Value))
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
		// Reject denied path targets in shell arguments (including --flag=VAL, KEY=VAL, and if=PATH).
		candidates := []string{tok.Value}
		if _, val, ok := strings.Cut(tok.Value, "="); ok && val != "" {
			candidates = append(candidates, val)
		}
		for _, cand := range candidates {
			if cand == "" || strings.HasPrefix(cand, "http://") || strings.HasPrefix(cand, "https://") {
				continue
			}
			canon, logicalPaths, cerr := b.resolveCanonicalPathWithLogical(sessionCtx.WorktreePath, cand)
			if cerr != nil {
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
			if blockMutation && isGitSensitivePath(canon) {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("shell arg %q targets protected git path", cand))
			}
		}
	}

	// Split into command segments on control/pipe operators, keeping TokExpansion for
	// command-position expansion rejection.
	var seg []ShellToken
	flushSeg := func() error {
		if len(seg) == 0 {
			return nil
		}
		s := seg
		seg = nil
		return b.checkCommandSegment(sessionCtx, s, blockMutation, strictReadOnly, depth)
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
		var b strings.Builder
		for _, tok := range seg[i:end] {
			b.WriteString(tok.Value)
		}
		out = append(out, shellArg{value: b.String(), hasExp: hasExp})
		i = end
	}
	return out
}

func (b *Broker) checkCommandSegment(sessionCtx SessionContext, seg []ShellToken, blockMutation, strictReadOnly bool, depth int) error {
	idx := 0
	for idx < len(seg) {
		end, _ := nextJoinedSpan(seg, idx)
		if seg[idx].Kind != TokWord || !isEnvAssignment(seg[idx].Value) {
			break
		}
		idx = end
	}
	if idx >= len(seg) {
		return nil
	}

	var mutReason string
	var err error
	idx, mutReason, err = peelShellWrappers(seg, idx, blockMutation)
	if err != nil {
		return err
	}
	if mutReason != "" {
		return b.wrapMutationErr(sessionCtx, mutReason)
	}
	if idx >= len(seg) {
		return nil
	}

	cmdEnd, cmdHasExp := nextJoinedSpan(seg, idx)
	if cmdHasExp {
		return fmt.Errorf("%w: shell expansion in command position forbidden", ErrPolicyDenied)
	}
	bin := filepath.Base(seg[idx].Value)
	sargs := collectShellArgs(seg[cmdEnd:])
	args := make([]string, len(sargs))
	for i, sa := range sargs {
		args[i] = sa.value
	}

	// Always-denied privilege escalation and host-destructive commands (including eval).
	if alwaysBannedPrivBins[bin] || strings.HasPrefix(bin, "mkfs") {
		return fmt.Errorf("%w: command %q forbidden", ErrPolicyDenied, bin)
	}

	// Recursively inspect inline shells (sh -c "...", bash -ce "...", etc.).
	if shellInterpreters[bin] {
		if handled, rerr := b.checkInlineShellRecursion(sessionCtx, bin, sargs, blockMutation, strictReadOnly, depth); handled {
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

func (b *Broker) checkInlineShellRecursion(sessionCtx SessionContext, bin string, sargs []shellArg, blockMutation, strictReadOnly bool, depth int) (bool, error) {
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
				return true, b.checkShellCommandDepth(sessionCtx, rest, depth+1)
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
			return true, b.checkShellCommandDepth(sessionCtx, sargs[i+1].value, depth+1)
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
				if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')) {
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
	return true, b.checkShellCommandDepth(sessionCtx, sargs[scriptIdx].value, depth+1)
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
				for i+1 < len(s) && !(s[i] == tag && s[i+1] == ']') {
					i++
				}
				if i+1 < len(s) {
					i += 2
					continue
				}
				return i, false
			}
			if c == ']' && (i > classStart && !(i == classStart+1 && s[classStart] == '^')) {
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
		if seg[idx].Kind != TokWord || !isEnvAssignment(seg[idx].Value) {
			break
		}
		idx = end
	}
	if idx >= len(seg) {
		return nil
	}
	var mutReason string
	var err error
	idx, mutReason, err = peelShellWrappers(seg, idx, true)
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
