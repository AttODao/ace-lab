package policy

import (
	"fmt"
	"path/filepath"
	"strings"
)

var shellWrappers = map[string]bool{
	"env": true, "command": true, "builtin": true, "exec": true,
	"nice": true, "ionice": true, "nohup": true, "stdbuf": true,
	"setsid": true, "timeout": true, "time": true, "xargs": true,
	"chrt": true, "taskset": true,
}

type wrapperSpec struct {
	shortValFlags       string
	longValFlags        []string
	longOptArgFlags     []string
	positionalKind      string // "", "duration", "digits", "hexmask"
	valueFlagPositional bool
}

var wrapperOptionSpecs = map[string]wrapperSpec{
	"env": {
		shortValFlags: "uCPa",
		longValFlags:  []string{"--unset", "--chdir", "--altpath", "--argv0", "--env0-from"},
	},
	"nice": {
		shortValFlags: "n",
		longValFlags:  []string{"--adjustment"},
	},
	"ionice": {
		shortValFlags: "cnpPu",
		longValFlags:  []string{"--class", "--classdata", "--pid", "--pgid", "--uid"},
	},
	"stdbuf": {
		shortValFlags: "ioe",
		longValFlags:  []string{"--input", "--output", "--error"},
	},
	"timeout": {
		shortValFlags:  "sk",
		longValFlags:   []string{"--signal", "--kill-after"},
		positionalKind: "duration",
	},
	"chrt": {
		shortValFlags:  "TPD",
		longValFlags:   []string{"--sched-runtime", "--sched-period", "--sched-deadline"},
		positionalKind: "digits",
	},
	"taskset": {
		shortValFlags:       "c",
		longValFlags:        []string{"--cpu-list"},
		positionalKind:      "hexmask",
		valueFlagPositional: true,
	},
	"exec": {
		shortValFlags: "a",
	},
	"xargs": {
		shortValFlags:   "aIdnPLEs",
		longValFlags:    []string{"--arg-file", "--max-args", "--max-procs", "--delimiter", "--max-chars", "--process-slot-var"},
		longOptArgFlags: []string{"--max-lines", "--replace", "--eof"},
	},
	"time": {
		shortValFlags: "fo",
		longValFlags:  []string{"--format", "--output"},
	},
}

// peelShellWrappers advances idx past leading command wrappers (env, xargs, timeout, nice, etc.),
// rejects any shell expansion in command/wrapper position, records env wrapper assignments when
// envAssigns is non-nil, and reports mutating/dangerous wrapper flags or env assignments
// (such as time -o/--output, env -P/--altpath, or dangerous env vars) when blockMutation is true.
func peelShellWrappers(seg []ShellToken, idx int, blockMutation bool, envAssigns map[string]string) (int, string, error) {
	for idx < len(seg) {
		end, hasExp := nextJoinedSpan(seg, idx)
		if hasExp {
			return idx, "", fmt.Errorf("%w: shell expansion in command position forbidden", ErrPolicyDenied)
		}
		bin := filepath.Base(seg[idx].Value)
		if !shellWrappers[bin] {
			break
		}
		spec := wrapperOptionSpecs[bin]
		consumedPositional := false
		optionsEnded := false
		idx = end
		for idx < len(seg) {
			aend, ahasExp := nextJoinedSpan(seg, idx)
			if ahasExp {
				return idx, "", fmt.Errorf("%w: shell expansion in wrapper command position forbidden", ErrPolicyDenied)
			}
			cur := seg[idx].Value
			if !optionsEnded && cur == "--" {
				idx = aend
				if bin == "env" {
					optionsEnded = true
					continue
				}
				break
			}
			if !optionsEnded && strings.HasPrefix(cur, "-") {
				if bin == "env" && hasEnvSplitStringFlag(cur) {
					return idx, "", fmt.Errorf("%w: env split-string flag %q forbidden", ErrPolicyDenied, cur)
				}
				if blockMutation && bin == "env" && hasEnvAltPathFlag(cur) {
					return idx, fmt.Sprintf("env altpath flag %q forbidden", cur), nil
				}
				if blockMutation && bin == "time" && hasTimeOutputFlag(cur) {
					return idx, fmt.Sprintf("time output flag %q forbidden", cur), nil
				}
				idx = aend
				consumesNext := false
				matchedValFlag := false
				if shortMatched, shortNext := parseShortWrapperFlag(cur, spec.shortValFlags); shortMatched {
					matchedValFlag = true
					consumesNext = shortNext
				} else if longMatched, longNext := parseLongWrapperFlag(cur, spec.longValFlags); longMatched {
					matchedValFlag = true
					consumesNext = longNext
				} else if containsStr(spec.longOptArgFlags, cur) && idx < len(seg) {
					skipEnd, skipHasExp := nextJoinedSpan(seg, idx)
					nextVal := seg[idx].Value
					if !skipHasExp && !strings.HasPrefix(nextVal, "-") && !isShellInspectedCmd(filepath.Base(nextVal)) {
						idx = skipEnd
					}
					continue
				}
				if matchedValFlag && spec.valueFlagPositional {
					consumedPositional = true
				}
				if consumesNext && idx < len(seg) {
					skipEnd, _ := nextJoinedSpan(seg, idx)
					idx = skipEnd
				}
				continue
			}
			if bin == "env" && isEnvWrapperAssignment(cur) {
				key, val, _ := strings.Cut(cur, "=")
				if blockMutation && isDangerousEnvVar(key) {
					return idx, fmt.Sprintf("dangerous environment variable %q forbidden", key), nil
				}
				if envAssigns != nil {
					envAssigns[key] = val
				}
				idx = aend
				continue
			}
			if !optionsEnded && !consumedPositional && matchesWrapperPositional(spec.positionalKind, cur) {
				consumedPositional = true
				idx = aend
				continue
			}
			break
		}
	}
	return idx, "", nil
}

func isEnvWrapperAssignment(cur string) bool {
	return isEnvAssignment(cur) || strings.IndexByte(cur, '=') > 0
}

func hasTimeOutputFlag(cur string) bool {
	if cur == "--output" || strings.HasPrefix(cur, "--output=") {
		return true
	}
	if strings.HasPrefix(cur, "-") && !strings.HasPrefix(cur, "--") && len(cur) > 1 {
		for i := 1; i < len(cur); i++ {
			switch cur[i] {
			case 'o':
				return true
			case 'f':
				return false
			}
		}
	}
	return false
}

func hasEnvSplitStringFlag(cur string) bool {
	if cur == "--split-string" || strings.HasPrefix(cur, "--split-string=") {
		return true
	}
	if strings.HasPrefix(cur, "-") && !strings.HasPrefix(cur, "--") && len(cur) > 1 {
		for i := 1; i < len(cur); i++ {
			switch cur[i] {
			case 'S':
				return true
			case 'u', 'C', 'P', 'a':
				return false
			}
		}
	}
	return false
}

func hasEnvAltPathFlag(cur string) bool {
	if cur == "--altpath" || strings.HasPrefix(cur, "--altpath=") {
		return true
	}
	if strings.HasPrefix(cur, "-") && !strings.HasPrefix(cur, "--") && len(cur) > 1 {
		for i := 1; i < len(cur); i++ {
			switch cur[i] {
			case 'P':
				return true
			case 'u', 'C', 'S', 'a':
				return false
			}
		}
	}
	return false
}

func parseShortWrapperFlag(cur, shortValFlags string) (matched, consumesNext bool) {
	if shortValFlags == "" || !strings.HasPrefix(cur, "-") || strings.HasPrefix(cur, "--") || len(cur) < 2 {
		return false, false
	}
	for i := 1; i < len(cur); i++ {
		if strings.IndexByte(shortValFlags, cur[i]) >= 0 {
			return true, i == len(cur)-1
		}
	}
	return false, false
}

func parseLongWrapperFlag(cur string, longValFlags []string) (matched, consumesNext bool) {
	for _, lf := range longValFlags {
		if cur == lf {
			return true, true
		}
		if strings.HasPrefix(cur, lf+"=") {
			return true, false
		}
	}
	return false, false
}

func isShellInspectedCmd(bin string) bool {
	if alwaysBannedPrivBins[bin] || shellMutationBins[bin] || shellWrappers[bin] ||
		shellInterpreters[bin] || strictReadOnlyBlockedBins[bin] ||
		shellEnvStateBuiltins[bin] || strictReadOnlyStateBuiltins[bin] {
		return true
	}
	if strings.HasPrefix(bin, "mkfs") || strings.HasPrefix(bin, "python") {
		return true
	}
	switch bin {
	case "git", "sed", "perl", "awk", "gawk", "mawk", "nawk", "find",
		"node", "nodejs", "deno", "bun", "ruby", "php", "lua",
		"rg", "ripgrep", "grep", "curl", "wget":
		return true
	}
	return false
}

func matchesWrapperPositional(kind, cur string) bool {
	switch kind {
	case "duration":
		return isDurationLike(cur)
	case "digits":
		return isAllDigits(cur)
	case "hexmask":
		return isHexMask(cur)
	default:
		return false
	}
}

func isDurationLike(s string) bool {
	if s == "" {
		return false
	}
	if s == "infinity" {
		return true
	}
	if last := s[len(s)-1]; last == 's' || last == 'm' || last == 'h' || last == 'd' {
		s = s[:len(s)-1]
	}
	if s == "" {
		return false
	}
	digits := 0
	dots := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
		} else if c == '.' && dots == 0 {
			dots++
		} else {
			return false
		}
	}
	return digits > 0
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isHexMask(s string) bool {
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		s = s[2:]
	}
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}
