package policy

import (
	"fmt"
	"strings"

	"github.com/AttODao/ace-lab/internal/config"
)

// simpleAllowlistedProbes contains bare read-only utility binaries permitted in ValidateReadOnlyProbe.
var simpleAllowlistedProbes = map[string]bool{
	"stat":     true,
	"ls":       true,
	"head":     true,
	"tail":     true,
	"cat":      true,
	"wc":       true,
	"file":     true,
	"uname":    true,
	"id":       true,
	"whoami":   true,
	"hostname": true,
	"pwd":      true,
	"realpath": true,
	"readlink": true,
	"pgrep":    true,
	"ps":       true,
	"df":       true,
	"du":       true,
	"free":     true,
	"uptime":   true,
}

var systemctlAllowedFlags = map[string]bool{
	"--user":     true,
	"--system":   true,
	"--no-pager": true,
	"--plain":    true,
	"--quiet":    true,
	"-q":         true,
}

var systemctlAllowedSubcmds = map[string]bool{
	"is-active":   true,
	"is-enabled":  true,
	"is-failed":   true,
	"status":      true,
	"show":        true,
	"list-units":  true,
	"list-timers": true,
}

var gitAllowedProbeSubcmds = map[string]bool{
	"status":    true,
	"rev-parse": true,
	"diff":      true,
	"log":       true,
	"show":      true,
	"ls-files":  true,
}

var findDeniedFlags = map[string]bool{
	"-exec":         true,
	"-execdir":      true,
	"-ok":           true,
	"-okdir":        true,
	"-delete":       true,
	"-fls":          true,
	"-fprint":       true,
	"-fprint0":      true,
	"-fprintf":      true,
	"-L":            true,
	"-H":            true,
	"-follow":       true,
	"-files0-from":  true,
	"--files0-from": true,
}

var builtinProbeValidators = map[string]func(args []string) error{
	"systemctl": validateSystemctlProbeArgs,
	"git":       validateGitProbeArgs,
	"file":      validateFileProbeArgs,
	"grep":      func(args []string) error { return validateGrepProbeArgs("grep", args) },
	"rg":        func(args []string) error { return validateGrepProbeArgs("rg", args) },
	"find":      validateFindProbeArgs,
	"fastboot":  validateFastbootProbeArgs,
}

func validateSystemctlProbeArgs(args []string) error {
	subcmd := ""
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			if !systemctlAllowedFlags[a] {
				return fmt.Errorf("%w: systemctl flag %q denied", ErrPolicyDenied, a)
			}
			continue
		}
		if subcmd == "" {
			subcmd = a
		}
	}
	if !systemctlAllowedSubcmds[subcmd] {
		return fmt.Errorf("%w: systemctl subcommand %q denied", ErrPolicyDenied, subcmd)
	}
	return nil
}

func validateGitProbeArgs(args []string) error {
	if len(args) == 0 || !gitAllowedProbeSubcmds[args[0]] {
		return fmt.Errorf("%w: git probe subcommand denied", ErrPolicyDenied)
	}
	for _, a := range args[1:] {
		if a == "--output" || strings.HasPrefix(a, "--output=") ||
			a == "--ext-diff" || a == "--textconv" ||
			a == "--no-index" || strings.HasPrefix(a, "--no-index=") ||
			a == "--paginate" || strings.HasPrefix(a, "--paginate=") ||
			strings.HasPrefix(a, "-c") || strings.HasPrefix(a, "-C") ||
			a == "--config-env" || strings.HasPrefix(a, "--config-env=") ||
			a == "--git-dir" || strings.HasPrefix(a, "--git-dir=") ||
			a == "--work-tree" || strings.HasPrefix(a, "--work-tree=") ||
			a == "--exec-path" || strings.HasPrefix(a, "--exec-path=") ||
			a == "--exec" || strings.HasPrefix(a, "--exec=") ||
			a == "--upload-pack" || strings.HasPrefix(a, "--upload-pack=") ||
			a == "--open-files-in-pager" || strings.HasPrefix(a, "--open-files-in-pager=") {
			return fmt.Errorf("%w: git flag %q denied in probe", ErrPolicyDenied, a)
		}
	}
	return nil
}

func validateFileProbeArgs(args []string) error {
	for _, a := range args {
		if isDeniedShortOrLongFileFlag(a, 'm', 'F') {
			return fmt.Errorf("%w: file flag %q denied", ErrPolicyDenied, a)
		}
	}
	return nil
}

func validateGrepProbeArgs(bin string, args []string) error {
	for _, a := range args {
		flag, _, _ := strings.Cut(a, "=")
		switch flag {
		case "--pre", "--pre-glob", "--dereference-recursive", "--follow",
			"--ignore-file", "--exclude-from", "--include-from":
			return fmt.Errorf("%w: %s flag %q denied", ErrPolicyDenied, bin, a)
		}
		if bin == "grep" {
			if isDeniedShortOrLongFileFlag(a, 'e') || hasShortFlag(a, 'R', 'e') {
				return fmt.Errorf("%w: %s flag %q denied", ErrPolicyDenied, bin, a)
			}
		} else {
			if isDeniedShortOrLongFileFlag(a, 'e', 'g') || hasShortFlag(a, 'L', 'e', 'g') {
				return fmt.Errorf("%w: %s flag %q denied", ErrPolicyDenied, bin, a)
			}
		}
	}
	return nil
}

func validateFindProbeArgs(args []string) error {
	for _, a := range args {
		flag, _, _ := strings.Cut(a, "=")
		if findDeniedFlags[flag] || strings.HasPrefix(flag, "-exec") ||
			strings.HasPrefix(flag, "-ok") || strings.HasPrefix(flag, "-fprint") ||
			isBundledFindSymlinkFlag(flag) {
			return fmt.Errorf("%w: find flag %q denied", ErrPolicyDenied, a)
		}
	}
	return nil
}

func isBundledFindSymlinkFlag(flag string) bool {
	if !strings.HasPrefix(flag, "-") || strings.HasPrefix(flag, "--") || len(flag) < 2 {
		return false
	}
	hasDenied := false
	for i := 1; i < len(flag); i++ {
		switch flag[i] {
		case 'H', 'L':
			hasDenied = true
		case 'P':
		default:
			return false
		}
	}
	return hasDenied
}

func validateFastbootProbeArgs(args []string) error {
	if len(args) == 0 || (args[0] != "devices" && args[0] != "getvar") {
		return fmt.Errorf("%w: fastboot probe allows only devices/getvar", ErrPolicyDenied)
	}
	return nil
}

func (b *Broker) validateProbeAllowlist(bin string, args []string) error {
	if fn, ok := builtinProbeValidators[bin]; ok {
		if err := fn(args); err != nil {
			return err
		}
		for _, rule := range b.cfg.Approvals.AllowProbeCommands {
			if rule.Binary == bin {
				return validateCustomProbeRule(bin, args, rule)
			}
		}
		return nil
	}
	for _, rule := range b.cfg.Approvals.AllowProbeCommands {
		if rule.Binary == bin {
			return validateCustomProbeRule(bin, args, rule)
		}
	}
	if simpleAllowlistedProbes[bin] {
		return nil
	}
	return fmt.Errorf("%w: binary %q not in read-only probe allowlist", ErrPolicyDenied, bin)
}

func validateCustomProbeRule(bin string, args []string, rule config.ProbeCommandRule) error {
	if config.IsHardBannedProbeBinary(rule.Binary) {
		return fmt.Errorf("%w: configured probe binary %q is hard-banned", ErrPolicyDenied, bin)
	}
	if len(rule.AllowedSubcommands) > 0 {
		if len(args) == 0 || !containsStr(rule.AllowedSubcommands, args[0]) {
			return fmt.Errorf("%w: %s subcommand not in allowed_subcommands", ErrPolicyDenied, bin)
		}
	}
	for _, a := range args {
		if strings.HasPrefix(a, "--output") ||
			(strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'o')) {
			return fmt.Errorf("%w: %s output flag %q denied", ErrPolicyDenied, bin, a)
		}
		for _, df := range rule.DeniedFlags {
			if matchesDeniedFlag(a, df) {
				return fmt.Errorf("%w: %s denied flag %q", ErrPolicyDenied, bin, a)
			}
		}
	}
	return nil
}

func isDeniedShortOrLongFileFlag(a string, stopFlags ...byte) bool {
	if a == "-f" || a == "--file" || strings.HasPrefix(a, "--file=") ||
		a == "--files-from" || strings.HasPrefix(a, "--files-from=") {
		return true
	}
	return hasShortFlag(a, 'f', stopFlags...)
}

func hasShortFlag(a string, target byte, stopFlags ...byte) bool {
	if !strings.HasPrefix(a, "-") || strings.HasPrefix(a, "--") || len(a) <= 1 {
		return false
	}
	for i := 1; i < len(a); i++ {
		c := a[i]
		if c == target {
			return true
		}
		for _, sf := range stopFlags {
			if c == sf {
				return false
			}
		}
	}
	return false
}

func matchesDeniedFlag(arg, denied string) bool {
	if denied == "" {
		return false
	}
	if strings.HasPrefix(denied, "--") {
		return arg == denied || strings.HasPrefix(arg, denied+"=")
	}
	if strings.HasPrefix(denied, "-") && len(denied) == 2 {
		return strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.IndexByte(arg[1:], denied[1]) >= 0
	}
	return arg == denied || strings.HasPrefix(arg, denied+"=")
}

func containsStr(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}
