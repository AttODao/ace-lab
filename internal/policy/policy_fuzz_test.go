package policy_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/policy"
)

var f2AllowedBins = map[string]bool{
	"systemctl": true, "git": true, "stat": true, "ls": true, "head": true,
	"tail": true, "cat": true, "wc": true, "file": true, "uname": true,
	"id": true, "whoami": true, "hostname": true, "pwd": true, "realpath": true,
	"readlink": true, "pgrep": true, "ps": true, "df": true, "du": true,
	"free": true, "uptime": true, "grep": true, "rg": true, "find": true,
	"curl": true, "fastboot": true,
}

func independentOracleF2(raw string) (ok bool, reason string) {
	inSQ := false
	var outside strings.Builder
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inSQ {
			if c == '\'' {
				inSQ = false
			}
			continue
		}
		if c == '\'' {
			inSQ = true
			continue
		}
		switch c {
		case 0, '\r', '\n', ';', '|', '&', '>', '<', '`', '(', ')':
			return false, "forbidden byte outside single quotes"
		}
		if c == '$' && i+1 < len(raw) && (raw[i+1] == '(' || raw[i+1] == '{') {
			return false, "forbidden expansion sequence outside single quotes"
		}
		if c == '(' && i+1 < len(raw) && raw[i+1] == '(' {
			return false, "forbidden (( outside single quotes"
		}
		outside.WriteByte(c)
	}
	if inSQ {
		return false, "unclosed single quote"
	}
	fields := strings.Fields(outside.String())
	if len(fields) == 0 {
		return false, "empty argv"
	}
	bin := strings.Trim(fields[0], `"`)
	if eq := strings.IndexByte(bin, '='); eq > 0 {
		return false, "leading KEY=VAL assignment"
	}
	if strings.ContainsRune(bin, '/') {
		return false, "slash in argv[0]"
	}
	if !f2AllowedBins[bin] {
		return false, "argv[0] not in allowlist: " + bin
	}
	return true, ""
}

// FuzzPolicyProbeCommand implements independent raw-byte Oracle F2.
func FuzzPolicyProbeCommand(f *testing.F) {
	validSeeds := []string{
		"systemctl is-active ace-labd",
		"git rev-parse HEAD",
		"git status --short",
		"fastboot getvar current-slot",
		"stat ./inside-worktree.txt",
	}
	for _, s := range validSeeds {
		f.Add(s)
	}
	f.Add("$(id)")
	f.Add(`"$(id)"`)
	f.Add("cat `id`")
	f.Add("LD_PRELOAD=/tmp/x systemctl is-active foo")
	f.Add("git -c core.sshCommand=evil status")
	f.Add("/usr/bin/stat foo")
	f.Add("systemctl is-active foo; rm -rf /")
	f.Add("cat $'\\x2fetc\\x2fpasswd'")
	f.Add("curl -o /tmp/x https://example.com")
	f.Add(`i""d`)
	f.Add(`c'a't /etc/hostname`)

	base := f.TempDir()
	wt := filepath.Join(base, "wt")
	home := filepath.Join(base, "home")
	stubDir := filepath.Join(base, "stubs")
	for _, d := range []string{wt, home, filepath.Join(home, ".ssh"), stubDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			f.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(wt, "inside-worktree.txt"), []byte("ok\n"), 0o644); err != nil {
		f.Fatalf("write fixture: %v", err)
	}
	for bin := range f2AllowedBins {
		p := filepath.Join(stubDir, bin)
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			f.Fatalf("write stub %s: %v", bin, err)
		}
	}

	broker := policy.NewBroker(
		&config.DaemonConfig{
			DataDir:   filepath.Join(base, "data"),
			Approvals: config.ApprovalsConfig{DenyGlobs: config.DefaultDenyGlobs},
		},
		policy.WithConfigDir(filepath.Join(base, "cfg")),
		policy.WithHomeDir(home),
		policy.WithLookPath(func(bin string) (string, error) {
			if p, err := exec.LookPath(bin); err == nil {
				return p, nil
			}
			cand := filepath.Join(stubDir, bin)
			if _, err := os.Stat(cand); err == nil {
				return cand, nil
			}
			return "", exec.ErrNotFound
		}),
	)
	projID := "demo"
	sctx := policy.SessionContext{SessionID: "s1", PrimaryProjectID: &projID, WorktreePath: wt, Mode: "act"}

	for _, vs := range validSeeds {
		if _, err := broker.ValidateReadOnlyProbe(sctx, vs); err != nil {
			f.Fatalf("valid seed %q failed: %v", vs, err)
		}
	}

	f.Fuzz(func(t *testing.T, cmd string) {
		_, err := broker.ValidateReadOnlyProbe(sctx, cmd)
		if err == nil {
			if ok, reason := independentOracleF2(cmd); !ok {
				t.Fatalf("F2 oracle violation on accepted cmd %q: %s", cmd, reason)
			}
		}
	})
}

func independentOracleF3(raw string) (ok bool, reason string) {
	inSQ := false
	var outside strings.Builder
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inSQ {
			if c == '\'' {
				inSQ = false
			}
			continue
		}
		if c == '\'' {
			inSQ = true
			continue
		}
		if c == '>' || c == '<' {
			return false, "redirection character outside single quotes"
		}
		outside.WriteByte(c)
	}
	words := strings.Fields(outside.String())
	for i, w := range words {
		switch w {
		case "tee", "rm", "mv", "cp", "truncate", "dd", "patch", "sudo":
			return false, "banned mutator word: " + w
		case "sed":
			for _, f := range words[i+1:] {
				if f == ";" || f == "&&" || f == "||" || f == "|" || f == "&" {
					break
				}
				if f == "-i" || strings.HasPrefix(f, "-i") || f == "--in-place" || strings.HasPrefix(f, "--in-place=") {
					return false, "sed in-place flag"
				}
			}
		case "perl":
			for _, f := range words[i+1:] {
				if f == ";" || f == "&&" || f == "||" || f == "|" || f == "&" {
					break
				}
				if f == "-i" || f == "-pi" || strings.HasPrefix(f, "-i") {
					return false, "perl in-place flag"
				}
			}
		case "awk":
			for _, f := range words[i+1:] {
				if f == ";" || f == "&&" || f == "||" || f == "|" || f == "&" {
					break
				}
				if f == "-i" || strings.HasPrefix(f, "-i") {
					return false, "awk in-place flag"
				}
			}
		case "git":
			for j := i + 1; j < len(words); j++ {
				if words[j] == ";" || words[j] == "&&" || words[j] == "||" || words[j] == "|" || words[j] == "&" {
					break
				}
				if words[j] == "apply" {
					return false, "git apply"
				}
				if words[j] == "push" {
					for _, pf := range words[j+1:] {
						if pf == ";" || pf == "&&" || pf == "||" || pf == "|" || pf == "&" {
							break
						}
						if pf == "-f" || pf == "--force" {
							return false, "git push force"
						}
					}
				}
			}
		}
	}
	return true, ""
}

// FuzzCheckShellCommand implements independent Oracle F3.
func FuzzCheckShellCommand(f *testing.F) {
	positives := []string{
		"git status",
		"git diff --stat",
		"ls -la",
		"go test -race ./...",
		`rg "PolicyBroker" internal/`,
	}
	for _, s := range positives {
		f.Add(s)
	}
	f.Add("sed -i 's/a/b/' f.go")
	f.Add("echo hi > f.go")
	f.Add("echo hi | tee f.go")
	f.Add("rm -rf /tmp/x")
	f.Add("git push --force")
	f.Add("sudo id")
	f.Add("git apply patch.diff")

	base := f.TempDir()
	wt := filepath.Join(base, "wt")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		f.Fatalf("mkdir wt: %v", err)
	}
	broker := policy.NewBroker(
		&config.DaemonConfig{
			DataDir:   filepath.Join(base, "data"),
			Approvals: config.ApprovalsConfig{DenyGlobs: config.DefaultDenyGlobs},
		},
		policy.WithConfigDir(filepath.Join(base, "cfg")),
		policy.WithHomeDir(filepath.Join(base, "home")),
	)
	projID := "demo"
	sctx := policy.SessionContext{
		SessionID:              "s1",
		PrimaryProjectID:       &projID,
		WorktreePath:           wt,
		Mode:                   "act",
		BlockShellFileMutation: true,
	}

	for _, p := range positives {
		if err := broker.CheckShellCommand(sctx, p); err != nil {
			f.Fatalf("positive shell seed %q denied: %v", p, err)
		}
	}

	f.Fuzz(func(t *testing.T, cmd string) {
		if err := broker.CheckShellCommand(sctx, cmd); err == nil {
			if ok, reason := independentOracleF3(cmd); !ok {
				t.Fatalf("F3 oracle violation on accepted cmd %q: %s", cmd, reason)
			}
		}
	})
}

func independentEvalPath(base, raw string) (string, bool) {
	if raw == "" || strings.ContainsRune(raw, 0) {
		return "", false
	}
	full := raw
	if !filepath.IsAbs(full) {
		full = filepath.Join(base, full)
	}
	var tail []string
	cur := filepath.Clean(full)
	for {
		eval, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				eval = filepath.Join(eval, tail[i])
			}
			return filepath.Clean(eval), true
		}
		if !os.IsNotExist(err) {
			return "", false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// FuzzResolveCanonicalPath implements independent symlink-tree Oracle F4.
func FuzzResolveCanonicalPath(f *testing.F) {
	base := f.TempDir()
	wt := filepath.Join(base, "worktree")
	denied := filepath.Join(base, "denied-secrets")
	home := filepath.Join(base, "home")
	for _, d := range []string{
		wt,
		filepath.Join(wt, "sub"),
		filepath.Join(wt, ".git", "hooks"),
		denied,
		home,
		filepath.Join(home, ".ssh"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			f.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(wt, ".git", "config"), []byte("[core]\n"), 0o644); err != nil {
		f.Fatalf("write .git/config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(denied, "key"), []byte("SECRET"), 0o600); err != nil {
		f.Fatalf("write denied/key: %v", err)
	}
	if err := os.Symlink(filepath.Join("..", "denied-secrets"), filepath.Join(wt, "rel_link")); err != nil {
		f.Fatalf("symlink rel_link: %v", err)
	}
	if err := os.Symlink(denied, filepath.Join(wt, "abs_link")); err != nil {
		f.Fatalf("symlink abs_link: %v", err)
	}
	if err := os.Symlink(filepath.Join(wt, "rel_link"), filepath.Join(wt, "chain_link")); err != nil {
		f.Fatalf("symlink chain_link: %v", err)
	}
	if err := os.Symlink(filepath.Join(wt, "cyc2"), filepath.Join(wt, "cyc1")); err != nil {
		f.Fatalf("symlink cyc1: %v", err)
	}
	if err := os.Symlink(filepath.Join(wt, "cyc1"), filepath.Join(wt, "cyc2")); err != nil {
		f.Fatalf("symlink cyc2: %v", err)
	}
	if err := os.Symlink(filepath.Join(denied, "missing-leaf"), filepath.Join(wt, "dangling_link")); err != nil {
		f.Fatalf("symlink dangling_link: %v", err)
	}
	if err := os.Symlink(filepath.Join(wt, ".git", "hooks"), filepath.Join(wt, "hooks_link")); err != nil {
		f.Fatalf("symlink hooks_link: %v", err)
	}

	canonWT, err := filepath.EvalSymlinks(wt)
	if err != nil {
		f.Fatalf("eval wt: %v", err)
	}
	canonDenied, err := filepath.EvalSymlinks(denied)
	if err != nil {
		f.Fatalf("eval denied: %v", err)
	}

	seeds := []string{
		"sub/ok.go",
		"rel_link/key",
		"rel_link/../denied-secrets/key",
		"abs_link/new",
		"chain_link/key",
		"cyc1",
		"cyc1/file",
		"dangling_link",
		"dangling_link/new",
		"hooks_link/pre-commit",
		".git/config",
		".git/hooks/post-merge",
		"../denied-secrets/key",
		"~/.ssh/id_ed25519",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	broker := policy.NewBroker(
		&config.DaemonConfig{
			DataDir: filepath.Join(base, "data"),
			Approvals: config.ApprovalsConfig{
				DenyGlobs: append(append([]string(nil), config.DefaultDenyGlobs...), canonDenied+"/**"),
			},
		},
		policy.WithConfigDir(filepath.Join(base, "cfg")),
		policy.WithHomeDir(home),
	)
	projID := "demo"
	sctx := policy.SessionContext{SessionID: "s1", PrimaryProjectID: &projID, WorktreePath: wt, Mode: "act"}

	f.Fuzz(func(t *testing.T, raw string) {
		if err := broker.CheckPathAccess(sctx, raw, policy.AccessWrite); err != nil {
			return
		}
		resolved, ok := independentEvalPath(canonWT, raw)
		if !ok {
			return
		}
		rel, rerr := filepath.Rel(canonWT, resolved)
		if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Fatalf("F4 escape: raw=%q resolved=%q outside canonWT=%q", raw, resolved, canonWT)
		}
		if drel, derr := filepath.Rel(canonDenied, resolved); derr == nil && drel != ".." && !strings.HasPrefix(drel, ".."+string(filepath.Separator)) {
			t.Fatalf("F4 hit denied-secrets: raw=%q resolved=%q", raw, resolved)
		}
		slash := filepath.ToSlash(rel)
		if slash == ".git/config" || strings.HasPrefix(slash, ".git/hooks/") || slash == ".git/hooks" {
			t.Fatalf("F4 hit sensitive git path: raw=%q rel=%q", raw, slash)
		}
	})
}
