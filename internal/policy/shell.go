package policy

import (
	"fmt"
	"path/filepath"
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

	blockMutation := sessionCtx.BlockShellFileMutation ||
		sessionCtx.Mode == "ask_plan" ||
		sessionCtx.EditStrategyMode == "read_only" ||
		sessionCtx.ConsecutiveGateFailures >= 3 ||
		sessionCtx.ReplanRequired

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
		return b.checkCommandSegment(sessionCtx, s, blockMutation, depth)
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

func (b *Broker) checkCommandSegment(sessionCtx SessionContext, seg []ShellToken, blockMutation bool, depth int) error {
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

	var err error
	idx, err = peelShellWrappers(seg, idx)
	if err != nil {
		return err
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

	// Recursively inspect inline shells (sh -c "..." and attached sh -c"...").
	if shellInterpreters[bin] {
		if handled, rerr := b.checkInlineShellRecursion(sessionCtx, bin, sargs, depth); handled {
			return rerr
		}
	}

	// Inspect git subcommands (skipping global flags).
	if bin == "git" {
		return b.checkGitSegment(sessionCtx, args, blockMutation)
	}

	if !blockMutation {
		return nil
	}

	if shellMutationBins[bin] {
		return b.wrapMutationErr(sessionCtx, fmt.Sprintf("mutating command %q forbidden", bin))
	}
	return b.checkMutatingToolFlags(sessionCtx, bin, args)
}

func (b *Broker) checkInlineShellRecursion(sessionCtx SessionContext, bin string, sargs []shellArg, depth int) (bool, error) {
	for i := 0; i < len(sargs); i++ {
		a := sargs[i].value
		if a == "-c" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'c')) {
			if cPos := strings.IndexByte(a, 'c'); strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && cPos >= 1 && cPos+1 < len(a) {
				if sargs[i].hasExp {
					return true, fmt.Errorf("%w: shell expansion in inline %s -c command forbidden", ErrPolicyDenied, bin)
				}
				return true, b.checkShellCommandDepth(sessionCtx, a[cPos+1:], depth+1)
			}
			if i+1 < len(sargs) {
				if sargs[i+1].hasExp {
					return true, fmt.Errorf("%w: shell expansion in inline %s -c command forbidden", ErrPolicyDenied, bin)
				}
				return true, b.checkShellCommandDepth(sessionCtx, sargs[i+1].value, depth+1)
			}
		}
	}
	return false, nil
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

func (b *Broker) checkGitSegment(sessionCtx SessionContext, args []string, blockMutation bool) error {
	sub := ""
	subIdx := -1
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-C" || a == "-c" || a == "--config-env" || a == "--git-dir" || a == "--work-tree" || a == "--exec-path" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		sub = a
		subIdx = i
		break
	}
	if sub == "" {
		return nil
	}
	rest := args[subIdx+1:]
	if sub == "push" {
		for _, a := range rest {
			if isGitForcePushFlag(a) {
				return fmt.Errorf("%w: git push --force/-f forbidden", ErrPolicyDenied)
			}
		}
	}
	if !blockMutation {
		return nil
	}
	switch sub {
	case "apply", "rm", "mv", "clean", "am", "cherry-pick",
		"checkout", "restore", "reset", "switch", "stash", "revert", "merge", "rebase", "pull":
		return b.wrapMutationErr(sessionCtx, fmt.Sprintf("git %s forbidden when mutation blocked", sub))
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
