package policy

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/procutil"
)

// hasForbiddenRawProbeBytes enforces that raw bytes outside single quotes '...' (including inside
// double quotes "...", without mis-parsing apostrophes inside double quotes) contain zero
// metacharacters, expansion sequences, or backslash-escaped quotes/metacharacters.
func hasForbiddenRawProbeBytes(cmd string) error {
	state := stateNormal
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch state {
		case stateSingleQuote:
			if c == '\'' {
				state = stateNormal
			}
			continue
		case stateDoubleQuote:
			switch c {
			case '"':
				state = stateNormal
			case 0, '\r', '\n', ';', '|', '&', '>', '<', '`', '(', ')':
				return fmt.Errorf("%w: forbidden character %q inside double quotes", ErrPolicyDenied, c)
			case '$':
				if i+1 < len(cmd) && isForbiddenProbeDollarNext(cmd[i+1]) {
					return fmt.Errorf("%w: forbidden expansion sequence inside double quotes", ErrPolicyDenied)
				}
			case '\\':
				if i+1 >= len(cmd) {
					return fmt.Errorf("%w: trailing backslash", ErrPolicyDenied)
				}
				next := cmd[i+1]
				if isEscapedMeta(next) {
					return fmt.Errorf("%w: escaped metacharacter inside double quotes forbidden", ErrPolicyDenied)
				}
				i++
			}
		case stateNormal:
			switch c {
			case '\'':
				state = stateSingleQuote
			case '"':
				state = stateDoubleQuote
			case 0, '\r', '\n', ';', '|', '&', '>', '<', '`', '(', ')':
				return fmt.Errorf("%w: forbidden character %q outside single quotes", ErrPolicyDenied, c)
			case '$':
				if i+1 < len(cmd) && isForbiddenProbeDollarNext(cmd[i+1]) {
					return fmt.Errorf("%w: forbidden expansion sequence outside single quotes", ErrPolicyDenied)
				}
			case '\\':
				if i+1 >= len(cmd) {
					return fmt.Errorf("%w: trailing backslash", ErrPolicyDenied)
				}
				next := cmd[i+1]
				if isEscapedMeta(next) {
					return fmt.Errorf("%w: escaped metacharacter outside single quotes forbidden", ErrPolicyDenied)
				}
				i++
			}
		}
	}
	if state == stateSingleQuote {
		return fmt.Errorf("%w: unclosed single quote", ErrPolicyDenied)
	}
	if state == stateDoubleQuote {
		return fmt.Errorf("%w: unclosed double quote", ErrPolicyDenied)
	}
	return nil
}

func isForbiddenProbeDollarNext(next byte) bool {
	return next == '\'' || next == '"' || next == '(' || next == '{' || isVarStart(next)
}

func isEscapedMeta(next byte) bool {
	return next == '\'' || next == '"' || next == ';' || next == '|' || next == '&' ||
		next == '>' || next == '<' || next == '`' || next == '(' || next == ')' || next == '$'
}

func extractProbePathCandidates(arg string) []string {
	candidates := []string{arg}
	if strings.HasPrefix(arg, "-") {
		if _, val, ok := strings.Cut(arg, "="); ok && val != "" {
			candidates = append(candidates, val)
			if strings.HasPrefix(val, "@") && len(val) > 1 {
				candidates = append(candidates, val[1:])
			}
		}
	}
	if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && len(arg) > 2 {
		attached := arg[2:]
		candidates = append(candidates, attached)
		if strings.HasPrefix(attached, "@") && len(attached) > 1 {
			candidates = append(candidates, attached[1:])
		}
		for k := 2; k < len(arg); k++ {
			if arg[k] == '/' || arg[k] == '~' || arg[k] == '@' {
				sub := arg[k:]
				candidates = append(candidates, sub)
				if arg[k] == '@' && len(sub) > 1 {
					candidates = append(candidates, sub[1:])
				}
				break
			}
		}
	} else if strings.HasPrefix(arg, "@") && len(arg) > 1 {
		candidates = append(candidates, arg[1:])
	}
	return candidates
}

// ValidateReadOnlyProbe enforces the default-deny allowlist and returns the resolved argv
// for direct non-shell execution via exec.CommandContext(ctx, argv[0], argv[1:]...).
func (b *Broker) ValidateReadOnlyProbe(sessionCtx SessionContext, cmd string) ([]string, error) {
	if strings.TrimSpace(cmd) == "" {
		return nil, fmt.Errorf("%w: empty probe command", ErrPolicyDenied)
	}
	// Step A: zero metacharacters outside single quotes, clean single-pass lex, zero leading env assignment.
	if err := hasForbiddenRawProbeBytes(cmd); err != nil {
		return nil, err
	}
	tokens, err := LexShell(cmd)
	if err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, fmt.Errorf("%w: empty probe command", ErrPolicyDenied)
	}
	argv := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if tok.Kind != TokWord {
			return nil, fmt.Errorf("%w: shell metacharacter/expansion %q forbidden in probe", ErrPolicyDenied, tok.Value)
		}
		argv = append(argv, tok.Value)
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, fmt.Errorf("%w: empty probe binary", ErrPolicyDenied)
	}
	if tokens[0].Quoted {
		return nil, fmt.Errorf("%w: quoted probe binary forbidden", ErrPolicyDenied)
	}
	if isEnvAssignment(argv[0]) || strings.ContainsRune(argv[0], '=') {
		return nil, fmt.Errorf("%w: leading environment assignment %q forbidden", ErrPolicyDenied, argv[0])
	}

	// Step C (path check first) & Step B (hard-banned binaries never overridable).
	bin := argv[0]
	if strings.ContainsRune(bin, '/') {
		return nil, fmt.Errorf("%w: probe binary %q must be a bare basename without '/'", ErrPolicyDenied, bin)
	}
	// Require raw unquoted binary basename (blocks obfuscation like i""d or c\at).
	rawFirst := strings.Fields(strings.TrimLeft(cmd, " \t"))
	if len(rawFirst) == 0 || rawFirst[0] != bin {
		return nil, fmt.Errorf("%w: obfuscated probe binary token forbidden", ErrPolicyDenied)
	}
	for i := 0; i < len(bin); i++ {
		c := bin[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '+' || c == '-'
		if !ok {
			return nil, fmt.Errorf("%w: invalid character %q in probe binary %q", ErrPolicyDenied, c, bin)
		}
	}
	if bin == "." || bin == ".." || config.IsHardBannedProbeBinary(bin) {
		return nil, fmt.Errorf("%w: probe binary %q is hard-banned", ErrPolicyDenied, bin)
	}

	// Step C: strict default-deny binary/subcommand/flag allowlist.
	if err := b.validateProbeAllowlist(bin, argv[1:]); err != nil {
		return nil, err
	}

	// Step D: full argument, --flag=VALUE, attached short-flag, and bare-filename read-boundary checks.
	for _, arg := range argv[1:] {
		for _, cand := range extractProbePathCandidates(arg) {
			if cand == "" {
				continue
			}
			if bin == "curl" && (strings.HasPrefix(cand, "http://") || strings.HasPrefix(cand, "https://")) {
				continue
			}
			if err := b.CheckPathAccess(sessionCtx, cand, AccessRead); err != nil {
				return nil, fmt.Errorf("%w: probe arg %q: %v", ErrPolicyDenied, cand, err)
			}
		}
	}

	resolvedBin, lerr := b.lookPath(bin)
	if lerr != nil {
		return nil, fmt.Errorf("%w: cannot resolve probe binary %q: %v", ErrPolicyDenied, bin, lerr)
	}
	resolved := make([]string, len(argv))
	resolved[0] = resolvedBin
	copy(resolved[1:], argv[1:])
	return resolved, nil
}

// ProbeResult holds the output of a direct non-shell verified probe execution.
type ProbeResult struct {
	Argv     []string
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// RunVerifiedProbe validates cmd via ValidateReadOnlyProbe and executes resolvedArgv directly
// via exec.CommandContext (never invoking /bin/sh -c).
func (b *Broker) RunVerifiedProbe(ctx context.Context, sessionCtx SessionContext, cmd string, timeout time.Duration) (ProbeResult, error) {
	resolvedArgv, err := b.ValidateReadOnlyProbe(sessionCtx, cmd)
	if err != nil {
		return ProbeResult{}, err
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	proc := exec.CommandContext(runCtx, resolvedArgv[0], resolvedArgv[1:]...)
	if sessionCtx.WorktreePath != "" {
		proc.Dir = sessionCtx.WorktreePath
	}
	procutil.ConfigureCmdPGID(proc, 500*time.Millisecond)
	stdoutBuf := procutil.NewCappedBuffer(1 << 20)
	stderrBuf := procutil.NewCappedBuffer(256 << 10)
	proc.Stdout = stdoutBuf
	proc.Stderr = stderrBuf

	runErr := proc.Run()
	res := ProbeResult{
		Argv:   resolvedArgv,
		Stdout: stdoutBuf.Bytes(),
		Stderr: stderrBuf.Bytes(),
	}
	if err := runCtx.Err(); err != nil {
		return res, fmt.Errorf("policy: verified probe %q: %w", resolvedArgv[0], err)
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		return res, fmt.Errorf("policy: execute verified probe %q: %w", resolvedArgv[0], runErr)
	}
	return res, nil
}
