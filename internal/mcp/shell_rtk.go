package mcp

import (
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/AttODao/ace-lab/internal/policy"
)

// resolveRTKBin returns the rtk binary used for transparent ace_shell output compression.
// A pinned path (even an empty one) always wins so tests stay hermetic; otherwise rtk is
// discovered on PATH and an empty result disables compression entirely.
func (s *Server) resolveRTKBin() string {
	if s.rtkBinSet {
		return s.rtkBin
	}
	bin, err := exec.LookPath("rtk")
	if err != nil {
		return ""
	}
	return bin
}

// maybeBuildRTKArgv reports whether cmd is a single simple command that rtk may safely wrap,
// returning the already-split argv so the caller can exec it directly without any extra
// shell re-parsing. Commands with pipes, redirections, chaining, subshells, expansions,
// unquoted glob/tilde words, or leading environment assignments are always rejected, as are
// binaries outside the strict allowlist and invocations requesting machine-readable or
// security-sensitive output.
func maybeBuildRTKArgv(cmd string) ([]string, bool) {
	tokens, err := policy.LexShell(cmd)
	if err != nil || len(tokens) == 0 {
		return nil, false
	}
	argv := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if tok.Kind != policy.TokWord {
			return nil, false
		}
		// An unquoted glob or leading tilde must reach a real shell: rtk receives argv
		// directly, so `ls *.go`, `git diff internal/mcp/*.go`, `pytest tests/test_*.py`
		// and `ls ~/tmp` would otherwise hand the literal pattern to the binary.
		if !tok.Quoted && rtkNeedsShellExpansion(tok.Value) {
			return nil, false
		}
		if tok.JoinedPrev && len(argv) > 0 {
			argv[len(argv)-1] += tok.Value
			continue
		}
		argv = append(argv, tok.Value)
	}
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return nil, false
	}
	if isRTKEnvAssignment(argv[0]) {
		return nil, false
	}
	if strings.Contains(argv[0], "/") {
		return nil, false
	}
	bin := filepath.Base(argv[0])
	switch bin {
	case "", "rtk", "command", "env":
		return nil, false
	case "git":
		if len(argv) < 2 {
			return nil, false
		}
		rest := argv[2:]
		switch argv[1] {
		case "status":
			if rtkHasFlag(rest, "--porcelain") || rtkHasFlagPrefix(rest, "--porcelain=") ||
				rtkHasShortFlag(rest, "z") {
				return nil, false
			}
		case "log":
			if rtkHasFlag(rest, "--format", "--pretty", "--oneline", "--name-only", "--name-status") ||
				rtkHasFlagPrefix(rest, "--format=", "--format:", "--pretty=", "--pretty:") ||
				rtkHasShortFlag(rest, "z") {
				return nil, false
			}
		case "diff":
			if rtkHasFlag(rest, "--binary", "--patch", "--raw", "--name-only", "--name-status",
				"--quiet", "--exit-code", "--format", "--pretty", "--numstat", "--shortstat") ||
				rtkHasFlagPrefix(rest, "--format=", "--format:", "--pretty=", "--pretty:") ||
				rtkHasShortFlag(rest, "pqz") {
				return nil, false
			}
		default:
			return nil, false
		}
	case "ls", "tree":
		if rtkHasFlag(argv[1:], "--zero") || rtkHasShortFlag(argv[1:], "10") {
			return nil, false
		}
	case "go":
		if len(argv) < 2 || argv[1] != "test" {
			return nil, false
		}
		rest := argv[2:]
		if rtkHasFlag(rest, "-json") || rtkHasFlagPrefix(rest, "-json=") {
			return nil, false
		}
	case "cargo":
		if len(argv) < 2 || (argv[1] != "test" && argv[1] != "clippy") {
			return nil, false
		}
		rest := argv[2:]
		if rtkHasFlag(rest, "--message-format") || rtkHasFlagPrefix(rest, "--message-format=") {
			return nil, false
		}
	case "golangci-lint":
		if len(argv) < 2 || argv[1] != "run" {
			return nil, false
		}
		rest := argv[2:]
		if rtkHasFlag(rest, "--out-format", "--output.json") ||
			rtkHasFlagPrefix(rest, "--out-format=", "--output.json.") {
			return nil, false
		}
	case "pytest":
		rest := argv[1:]
		if rtkHasFlag(rest, "--json", "--json-report", "--quiet", "--tb=no") ||
			rtkHasFlagPrefix(rest, "--json-report=") || rtkHasShortFlag(rest, "q") {
			return nil, false
		}
	default:
		return nil, false
	}
	return argv, true
}

// isRTKEnvAssignment reports whether tok is a shell KEY=VALUE environment assignment.
func isRTKEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	name := tok[:eq]
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

// rtkHasFlag reports whether any argv element exactly equals one of flags.
func rtkHasFlag(argv []string, flags ...string) bool {
	for _, a := range argv {
		for _, f := range flags {
			if a == f {
				return true
			}
		}
	}
	return false
}

// rtkHasShortFlag reports whether any positional argument before a "--" terminator is a
// single-dash short-flag bundle (e.g. -la1, -pq, -uz) carrying any character from shortChars.
// Exact-flag matching misses bundled short flags such as `pytest -vq`, so every short flag
// opt-out goes through this helper instead.
func rtkHasShortFlag(argv []string, shortChars string) bool {
	if shortChars == "" {
		return false
	}
	for _, a := range argv {
		if a == "--" {
			return false
		}
		if len(a) < 2 || !strings.HasPrefix(a, "-") || strings.HasPrefix(a, "--") {
			continue
		}
		if strings.ContainsAny(a[1:], shortChars) {
			return true
		}
	}
	return false
}

// rtkNeedsShellExpansion reports whether a word requires the shell to expand it: a glob
// metacharacter anywhere in the word, or a leading tilde.
func rtkNeedsShellExpansion(word string) bool {
	if word == "" {
		return false
	}
	if strings.HasPrefix(word, "~") {
		return true
	}
	return strings.ContainsAny(word, "*?[")
}

// rtkHasFlagPrefix reports whether any argv element starts with one of prefixes.
func rtkHasFlagPrefix(argv []string, prefixes ...string) bool {
	for _, a := range argv {
		for _, p := range prefixes {
			if strings.HasPrefix(a, p) {
				return true
			}
		}
	}
	return false
}
