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
	"-exec":    true,
	"-execdir": true,
	"-ok":      true,
	"-okdir":   true,
	"-delete":  true,
	"-fls":     true,
	"-fprint":  true,
	"-fprint0": true,
	"-fprintf": true,
}

var builtinProbeValidators = map[string]func(args []string) error{
	"systemctl": validateSystemctlProbeArgs,
	"git":       validateGitProbeArgs,
	"file":      validateFileProbeArgs,
	"grep":      func(args []string) error { return validateGrepProbeArgs("grep", args) },
	"rg":        func(args []string) error { return validateGrepProbeArgs("rg", args) },
	"find":      validateFindProbeArgs,
	"curl":      validateCurlProbeArgs,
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
			a == "-c" || a == "-C" ||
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
		if a == "--pre" || strings.HasPrefix(a, "--pre=") ||
			a == "--pre-glob" || strings.HasPrefix(a, "--pre-glob=") ||
			isDeniedShortOrLongFileFlag(a, 'e', 'g') {
			return fmt.Errorf("%w: %s flag %q denied", ErrPolicyDenied, bin, a)
		}
	}
	return nil
}

func validateFindProbeArgs(args []string) error {
	for _, a := range args {
		flag, _, _ := strings.Cut(a, "=")
		if findDeniedFlags[flag] || strings.HasPrefix(flag, "-exec") ||
			strings.HasPrefix(flag, "-ok") || strings.HasPrefix(flag, "-fprint") {
			return fmt.Errorf("%w: find flag %q denied", ErrPolicyDenied, a)
		}
	}
	return nil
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
	if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
		for i := 1; i < len(a); i++ {
			c := a[i]
			if c == 'f' {
				return true
			}
			for _, sf := range stopFlags {
				if c == sf {
					return false
				}
			}
		}
	}
	return false
}

func validateCurlProbeArgs(args []string) error {
	hasHTTPURL := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--next" {
			return fmt.Errorf("%w: curl --next denied", ErrPolicyDenied)
		}
		if a == "-X" || a == "--request" {
			if i+1 >= len(args) {
				return fmt.Errorf("%w: curl missing method after %s", ErrPolicyDenied, a)
			}
			m := strings.ToUpper(args[i+1])
			if m != "GET" && m != "HEAD" {
				return fmt.Errorf("%w: curl method %q denied", ErrPolicyDenied, args[i+1])
			}
			i++
			continue
		}
		if rest, ok := strings.CutPrefix(a, "--request="); ok {
			m := strings.ToUpper(rest)
			if m != "GET" && m != "HEAD" {
				return fmt.Errorf("%w: curl method %q denied", ErrPolicyDenied, rest)
			}
			continue
		}
		if strings.HasPrefix(a, "-X") && len(a) > 2 {
			m := strings.ToUpper(a[2:])
			if m != "GET" && m != "HEAD" {
				return fmt.Errorf("%w: curl method %q denied", ErrPolicyDenied, a[2:])
			}
			continue
		}
		if a == "-H" || a == "--header" {
			if i+1 >= len(args) {
				return fmt.Errorf("%w: curl missing header value after %s", ErrPolicyDenied, a)
			}
			if strings.HasPrefix(strings.TrimSpace(args[i+1]), "@") {
				return fmt.Errorf("%w: curl header @file syntax denied", ErrPolicyDenied)
			}
			i++
			continue
		}
		if rest, ok := strings.CutPrefix(a, "--header="); ok {
			if strings.HasPrefix(strings.TrimSpace(rest), "@") {
				return fmt.Errorf("%w: curl header @file syntax denied", ErrPolicyDenied)
			}
			continue
		}
		if matchesCurlDeniedFlag(a) {
			return fmt.Errorf("%w: curl flag %q denied", ErrPolicyDenied, a)
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 2 {
			if hasH, val, consumedNext, herr := checkCurlBundledHeader(a, args, i); herr != nil {
				return herr
			} else if hasH {
				if strings.HasPrefix(strings.TrimSpace(val), "@") {
					return fmt.Errorf("%w: curl header @file syntax denied", ErrPolicyDenied)
				}
				if consumedNext {
					i++
				}
				continue
			}
		}
		if strings.HasPrefix(a, "@") {
			return fmt.Errorf("%w: curl @file syntax denied", ErrPolicyDenied)
		}
		if strings.Contains(a, "://") {
			if !strings.HasPrefix(a, "http://") && !strings.HasPrefix(a, "https://") {
				return fmt.Errorf("%w: curl non-http(s) URL %q denied", ErrPolicyDenied, a)
			}
			hasHTTPURL = true
		}
	}
	if !hasHTTPURL {
		return fmt.Errorf("%w: curl probe requires an http:// or https:// URL", ErrPolicyDenied)
	}
	return nil
}

func checkCurlBundledHeader(a string, args []string, idx int) (hasH bool, val string, consumedNext bool, err error) {
	for k := 1; k < len(a); k++ {
		switch a[k] {
		case 'H':
			if k+1 < len(a) {
				return true, a[k+1:], false, nil
			}
			if idx+1 >= len(args) {
				return true, "", false, fmt.Errorf("%w: curl missing header value after %s", ErrPolicyDenied, a)
			}
			return true, args[idx+1], true, nil
		case 'A', 'e', 'u', 'w', 'm':
			return false, "", false, nil
		}
	}
	return false, "", false, nil
}

func matchesCurlDeniedFlag(a string) bool {
	longDenied := []string{
		"--unix-socket", "--config", "--output", "--remote-name", "--remote-name-all",
		"--dump-header", "--cookie", "--cookie-jar", "--netrc", "--netrc-file", "--netrc-optional",
		"--url-query", "--upload-file", "--data", "--data-raw", "--data-binary",
		"--data-urlencode", "--data-ascii", "--form", "--form-string", "--json",
	}
	for _, lf := range longDenied {
		if a == lf || strings.HasPrefix(a, lf+"=") {
			return true
		}
	}
	if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) >= 2 {
		// Inspect bundled short flags until an option taking a value ends the bundle.
		for i := 1; i < len(a); i++ {
			switch a[i] {
			case 'K', 'o', 'O', 'D', 'c', 'b', 'n', 'T', 'd', 'F':
				return true
			case 'H', 'A', 'e', 'u', 'w', 'm':
				// Option takes remainder of token as argument.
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
		return arg == denied || strings.HasPrefix(arg, denied)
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
